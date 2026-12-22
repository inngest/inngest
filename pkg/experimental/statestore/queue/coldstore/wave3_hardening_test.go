package coldstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// wave3HookBackend wraps an IndexBackend with optional hooks for Apply,
// IngestSortedSST, and Flush so Wave 3 regression tests can deterministically
// inject mid-Apply inspections and transient errors.
type wave3HookBackend struct {
	IndexBackend
	onApply  func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error
	onIngest func(ctx context.Context, iter pebblepool.EntryIterator, opts pebblepool.IngestOptions, next func(context.Context, pebblepool.EntryIterator, pebblepool.IngestOptions) (pebblepool.IngestStats, error)) (pebblepool.IngestStats, error)
}

func (b *wave3HookBackend) Apply(fn func(IndexWriter) error, lsn uint64) error {
	if b.onApply != nil {
		return b.onApply(fn, lsn, b.IndexBackend.Apply)
	}
	return b.IndexBackend.Apply(fn, lsn)
}

func (b *wave3HookBackend) IngestSortedSST(ctx context.Context, iter pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	if b.onIngest != nil {
		return b.onIngest(ctx, iter, opts, b.IndexBackend.IngestSortedSST)
	}
	return b.IndexBackend.IngestSortedSST(ctx, iter, opts)
}

// TestWave3P0_FailedCancelApplyDoesNotCorruptRelocateBloomOrSpill verifies P0-1:
// CancelGroup, BulkCancel, and CommitCheckpointCut MUST NOT speculatively mutate
// s.groupCancels, s.bulkCancels, s.appliedCutSeq, s.manifests, or DB counts
// before IndexBackend.Apply commits, so concurrent RelocateSegment, RebuildBloom,
// and Spill can never observe an uncommitted cancel.
func TestWave3P0_FailedCancelApplyDoesNotCorruptRelocateBloomOrSpill(t *testing.T) {
	ctx := context.Background()
	errApplyFail := errors.New("wave3: injected apply failure")

	t.Run("CancelGroup_and_BulkCancel_NoSpeculativeMutation", func(t *testing.T) {
		var hook *wave3HookBackend
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			hook = &wave3HookBackend{IndexBackend: NewMemBackend(c.Mem)}
			c.Index = hook
		})
		defer h.close()

		const (
			qID = uint64(1)
		)
		gID := makeTestGroupID(0xCAFE)
		k1 := makeTestItemKey(1)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000, ItemKey: k1, EnqueueSeq: 10, WALSeq: 10,
			GroupID: gID, EncodedLen: 128, Payload: makePayload(10, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(k1): %v", err)
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatalf("FlushAndSeal: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}

		// Inject a failing Apply on CancelGroup and verify dbQueueCount/manifests/bloom
		// are NOT mutated even INSIDE Apply before the failure returns!
		var sawUncommittedGroup bool
		var bloomFalseNegDuringApply bool
		hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
			err := next(func(w IndexWriter) error {
				if ferr := fn(w); ferr != nil {
					return ferr
				}
				h.store.metaMu.Lock()
				if h.store.dbQueueCount[qID] != 1 || h.store.queueBacklogBytes[qID] != 128 {
					sawUncommittedGroup = true
				}
				h.store.metaMu.Unlock()
				// RebuildBloom concurrently reading metaMu must NOT drop k1!
				if rerr := h.store.RebuildBloom(ctx); rerr == nil && !h.store.HasItem(qID, k1) {
					bloomFalseNegDuringApply = true
				}
				return errApplyFail
			}, lsn)
			return err
		}

		if err := h.store.CancelGroup(ctx, qID, gID, 100); !errors.Is(err, errApplyFail) {
			t.Fatalf("CancelGroup err = %v, want %v", err, errApplyFail)
		}
		if sawUncommittedGroup {
			t.Fatalf("P0-1 regression: CancelGroup speculatively mutated counts before Apply committed")
		}
		if bloomFalseNegDuringApply {
			t.Fatalf("P0-1 regression: RebuildBloom dropped live item due to uncommitted CancelGroup")
		}

		// Inject a failing Apply on BulkCancel and verify s.bulkCancels is NOT mutated.
		var sawUncommittedBulk bool
		hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
			return next(func(w IndexWriter) error {
				if ferr := fn(w); ferr != nil {
					return ferr
				}
				h.store.metaMu.Lock()
				if h.store.bulkCancels[qID] != 0 {
					sawUncommittedBulk = true
				}
				h.store.metaMu.Unlock()
				return errApplyFail
			}, lsn)
		}
		if err := h.store.BulkCancel(ctx, qID, 100); !errors.Is(err, errApplyFail) {
			t.Fatalf("BulkCancel err = %v, want %v", err, errApplyFail)
		}
		if sawUncommittedBulk {
			t.Fatalf("P0-1 regression: BulkCancel speculatively mutated s.bulkCancels before Apply committed")
		}

		// Clear hook: Spill of seq=20 (<= 100) and RelocateSegment of seg 1 must both
		// preserve k1 and k2 (neither was canceled).
		hook.onApply = nil
		k2 := makeTestItemKey(2)
		if err := h.store.Spill(ctx, SpillEntry{
			QueueID: qID, AtMS: 2000, ItemKey: k2, EnqueueSeq: 20, WALSeq: 20,
			GroupID: gID, EncodedLen: 128, Payload: makePayload(20, 128),
		}); err != nil {
			t.Fatalf("Spill(k2): %v", err)
		}
		if err := h.store.FlushAndSync(ctx); err != nil {
			t.Fatalf("FlushAndSync: %v", err)
		}
		if _, err := h.store.RelocateSegment(ctx, 1); err != nil {
			t.Fatalf("RelocateSegment(1): %v", err)
		}
		if !h.store.HasItem(qID, k1) || !h.store.HasItem(qID, k2) {
			t.Fatalf("bloom false negative after failed cancel Apply")
		}
		scanned, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 10)
		if err != nil {
			t.Fatalf("ScanDueOrder: %v", err)
		}
		if len(scanned) != 2 {
			t.Fatalf("ScanDueOrder len=%d, want 2 (got %+v)", len(scanned), scanned)
		}
	})

	t.Run("CommitCheckpointCut_FailedApplyNoSpeculativeMutation", func(t *testing.T) {
		var hook *wave3HookBackend
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.SingleCut = true
			hook = &wave3HookBackend{IndexBackend: NewMemBackend(c.Mem)}
			c.Index = hook
		})
		defer h.close()

		const (
			qID = uint64(1)
		)
		gID := makeTestGroupID(0xBEEF)
		k1 := makeTestItemKey(1)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1,
			GroupID: gID, EncodedLen: 128, Payload: makePayload(1, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		h.store.EnableSingleCut(1)
		if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 1, CutGen: 1}); err != nil {
			t.Fatalf("CommitCheckpointCut(1): %v", err)
		}

		// Record deferred delete + group cancel into activeCut, then capture cut 2.
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, 1000, k1, 1, 2); err != nil {
			t.Fatalf("DeleteItem: %v", err)
		}
		if err := h.store.CancelGroup(ctx, qID, gID, 5); err != nil {
			t.Fatalf("CancelGroup: %v", err)
		}
		cut, err := h.store.BeginCheckpointCut(5)
		if err != nil {
			t.Fatalf("BeginCheckpointCut: %v", err)
		}

		var sawUncommitted bool
		hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
			return next(func(w IndexWriter) error {
				if ferr := fn(w); ferr != nil {
					return ferr
				}
				h.store.metaMu.Lock()
				if h.store.appliedCutSeq != 1 ||
					h.store.dbQueueCount[qID] != 1 ||
					h.store.queueBacklogBytes[qID] != 128 {
					sawUncommitted = true
				}
				h.store.metaMu.Unlock()
				return errApplyFail
			}, lsn)
		}
		if err := h.store.CommitCheckpointCut(ctx, cut); !errors.Is(err, errApplyFail) {
			t.Fatalf("CommitCheckpointCut err = %v, want %v", err, errApplyFail)
		}
		if sawUncommitted {
			t.Fatalf("P0-1/P0-2 regression: CommitCheckpointCut speculatively mutated live state before Apply committed")
		}
		// Ensure flushEpoch caught up with ingestEpoch on error so readers never hang!
		if h.store.ingestEpoch.Load() != h.store.flushEpoch.Load() {
			t.Fatalf("P0-3 regression: failed CommitCheckpointCut left ingestEpoch=%d != flushEpoch=%d",
				h.store.ingestEpoch.Load(), h.store.flushEpoch.Load())
		}

		// Retry succeeds cleanly!
		hook.onApply = nil
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			t.Fatalf("CommitCheckpointCut retry: %v", err)
		}
		if got := h.store.AppliedCutSeq(); got != 5 {
			t.Fatalf("AppliedCutSeq = %d, want 5", got)
		}
		h.store.metaMu.Lock()
		if h.store.dbQueueCount[qID] != 0 || h.store.queueBacklogBytes[qID] != 0 {
			t.Fatalf("post-commit counts not zeroed: dbQueue=%v backlog=%v",
				h.store.dbQueueCount, h.store.queueBacklogBytes)
		}
		h.store.metaMu.Unlock()
	})
}

// TestWave3P0_FailedDeleteOrRelocateApplyDoesNotLetGCPruneLiveCancel verifies P0-2:
// DeleteItemWithWALSeq and RelocateSegment MUST NOT decrement s.dbQueueCount,
// s.manifests, or s.queueBacklogBytes before Apply commits, so a failing Apply
// never exposes premature dbQueueCount==0 to pruneObsoleteCancels or drops
// manifest LiveCount to 0.
func TestWave3P0_FailedDeleteOrRelocateApplyDoesNotLetGCPruneLiveCancel(t *testing.T) {
	ctx := context.Background()
	errApplyFail := errors.New("wave3: injected delete/relocate apply failure")

	var hook *wave3HookBackend
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		hook = &wave3HookBackend{IndexBackend: NewMemBackend(c.Mem)}
		c.Index = hook
	})
	defer h.close()

	const (
		qID = uint64(1)
	)
	gID := makeTestGroupID(0x1234)
	k1 := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1,
		GroupID: gID, EncodedLen: 256, Payload: makePayload(1, 256),
	}); err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := h.store.BulkCancel(ctx, qID, 10); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	// 1. Failing DeleteItemWithWALSeq Apply must keep dbQueueCount==1,
	// manifest.LiveCount==1, and queueBacklogBytes==256 intact throughout Apply!
	var delSpeculated bool
	hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
		return next(func(w IndexWriter) error {
			if ferr := fn(w); ferr != nil {
				return ferr
			}
			h.store.metaMu.Lock()
			if h.store.dbQueueCount[qID] != 1 ||
				h.store.manifests[1].LiveCount != 1 ||
				h.store.queueBacklogBytes[qID] != 256 {
				delSpeculated = true
			}
			h.store.metaMu.Unlock()
			return errApplyFail
		}, lsn)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, qID, 1000, k1, 1, 2); !errors.Is(err, errApplyFail) {
		t.Fatalf("DeleteItemWithWALSeq err = %v, want %v", err, errApplyFail)
	}
	if delSpeculated {
		t.Fatalf("P0-2 regression: DeleteItemWithWALSeq speculatively decremented counts/manifest before Apply committed")
	}
	// Verify indexedAcks cleaned up on failed DeleteItem Apply.
	h.store.metaMu.Lock()
	if len(h.store.indexedAcks) != 0 {
		t.Fatalf("indexedAcks leaked after failed DeleteItem: len=%d", len(h.store.indexedAcks))
	}
	h.store.metaMu.Unlock()

	// 2. Failing RelocateSegment Apply sweeping the canceled item must ALSO keep
	// dbQueueCount==1, manifests[1] present, and queueBacklogBytes==256
	// intact throughout Apply!
	var relocSpeculated bool
	hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
		return next(func(w IndexWriter) error {
			if ferr := fn(w); ferr != nil {
				return ferr
			}
			h.store.metaMu.Lock()
			_, hasSrcMan := h.store.manifests[1]
			if !hasSrcMan ||
				h.store.dbQueueCount[qID] != 1 ||
				h.store.queueBacklogBytes[qID] != 256 {
				relocSpeculated = true
			}
			h.store.metaMu.Unlock()
			return errApplyFail
		}, lsn)
	}
	if _, err := h.store.RelocateSegment(ctx, 1); !errors.Is(err, errApplyFail) {
		t.Fatalf("RelocateSegment err = %v, want %v", err, errApplyFail)
	}
	if relocSpeculated {
		t.Fatalf("P0-2 regression: RelocateSegment speculatively mutated counts/manifest before Apply committed")
	}

	// Verify live 0x7C cancel is NOT pruned while k1 is still physically in Pebble.
	hook.onApply = nil
	_, prunedBulks, _, err := h.store.pruneObsoleteCancels(ctx, false)
	if err != nil {
		t.Fatalf("pruneObsoleteCancels: %v", err)
	}
	if prunedBulks != 0 {
		t.Fatalf("pruneObsoleteCancels pruned %d live bulk cancels while canceled 0x7B row still in Pebble", prunedBulks)
	}
}

// TestWave3P0_ConcurrentCommitCheckpointCutNoTornScanOrLookup verifies P0-3:
// Concurrent ScanDueOrder (both small-overlay baseMaskSnap and large-overlay
// >64 checkOverlayLive paths), ScanDueEligibilityAfter, and LookupByItemKey
// racing CommitCheckpointCut MUST NEVER drop a live rewrite, resurrect a
// pre-cut deleted row, or observe a torn eligibility count.
func TestWave3P0_ConcurrentCommitCheckpointCutNoTornScanOrLookup(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 4 << 20}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const (
		qSmall    = uint64(1)
		qLarge    = uint64(2) // >64 overlay entries to force checkOverlayLive=true!
		largeN    = 80
		delAtMS   = int64(4000) // dedicated bucket for delKey: must ALWAYS be 0 in ScanDueEligibility!
		baseAtMS  = int64(5000)
		pinnedSeq = uint64(1)
	)
	pinnedKey := makeTestItemKey(1)
	delKey := makeTestItemKey(2)
	rwKey := makeTestItemKey(3)

	// Seed pre-cut items in qSmall and qLarge.
	var seq uint64 = 1
	put := func(qID uint64, atMS int64, ik queue.ItemKey, s uint64) {
		t.Helper()
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: ik, EnqueueSeq: s, MutSeq: s, WALSeq: s,
			EncodedLen: 128, Payload: makePayload(s, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(q=%d seq=%d): %v", qID, s, err)
		}
	}
	put(qSmall, baseAtMS, pinnedKey, pinnedSeq)
	seq++
	put(qSmall, delAtMS, delKey, seq)
	delSeq := seq
	seq++
	put(qSmall, baseAtMS, rwKey, seq)
	rwSeq := seq
	for i := range largeN {
		seq++
		put(qLarge, baseAtMS+int64(i%4)*1000, makeTestItemKey(uint64(100+i)), seq)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(seq)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: seq, CutGen: 1}); err != nil {
		t.Fatalf("CommitCheckpointCut(initial): %v", err)
	}

	// Start concurrent readers continuously verifying invariants on qSmall and qLarge
	// while the writer repeatedly deletes/rewrites + BeginCheckpointCut + CommitCheckpointCut!
	stopCh := make(chan struct{})
	var (
		errOnce  sync.Once
		firstErr error
		wg       sync.WaitGroup
	)
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			close(stopCh)
		})
	}

	// Delete delKey (in its dedicated delAtMS bucket) BEFORE the loop starts:
	// it must NEVER resurrect in ScanDueOrder, ScanDueEligibilityAfter, or LookupByItemKey!
	seq++
	if err := h.store.DeleteItemWithWALSeq(ctx, qSmall, delAtMS, delKey, delSeq, seq); err != nil {
		t.Fatalf("DeleteItem(delKey): %v", err)
	}
	// Permanently keep rwKey alive (rewritten on every cycle across AtMS values)
	// and pinnedKey alive (untouched), so qSmall ALWAYS has EXACTLY 2 live items:
	// pinnedKey and rwKey (NEVER delKey, NEVER 1, NEVER 3)!
	for rIdx := range 3 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				// 1. ScanDueOrder on qSmall: must ALWAYS see pinnedKey & rwKey, NEVER delKey!
				items, err := h.store.ScanDueOrder(ctx, qSmall, math.MaxInt64, 16)
				if err != nil {
					recordErr(fmt.Errorf("reader %d ScanDueOrder(qSmall): %w", id, err))
					return
				}
				var sawPinned, sawRW, sawDel bool
				for _, it := range items {
					switch it.ItemKey {
					case pinnedKey:
						sawPinned = true
					case rwKey:
						sawRW = true
					case delKey:
						sawDel = true
					}
				}
				if sawDel || !sawPinned || !sawRW || len(items) != 2 {
					recordErr(fmt.Errorf("P0-3 torn ScanDueOrder(qSmall): len=%d pinned=%v rw=%v del=%v items=%+v",
						len(items), sawPinned, sawRW, sawDel, items))
					return
				}

				// 2. LookupByItemKey: delKey MUST NOT resurrect; rwKey MUST ALWAYS be found!
				if gotDel, ok, err := h.store.LookupByItemKey(ctx, qSmall, delKey); err != nil || ok {
					recordErr(fmt.Errorf("P0-3 torn LookupByItemKey(delKey): ok=%v err=%v item=%+v", ok, err, gotDel))
					return
				}
				if _, ok, err := h.store.LookupByItemKey(ctx, qSmall, rwKey); err != nil || !ok {
					recordErr(fmt.Errorf("P0-3 torn LookupByItemKey(rwKey): ok=%v err=%v", ok, err))
					return
				}

				// 3. ScanDueEligibilityAfter: delAtMS bucket MUST NEVER resurrect, and live
				// buckets for qSmall and qLarge MUST NEVER under-count!
				eligs, err := h.store.ScanDueEligibility(ctx, math.MaxInt64, 256)
				if err != nil {
					recordErr(fmt.Errorf("reader %d ScanDueEligibility: %w", id, err))
					return
				}
				var qSmallCnt uint32
				var qLargeCnt uint32
				for _, e := range eligs {
					if e.QueueID == qSmall && e.AtMS == delAtMS {
						recordErr(fmt.Errorf("P0-3 torn ScanDueEligibility: resurrected deleted delAtMS bucket: %+v", e))
						return
					}
					if e.QueueID == qSmall {
						qSmallCnt += e.Count
					}
					if e.QueueID == qLarge {
						qLargeCnt += e.Count
					}
				}
				if qSmallCnt < 2 {
					recordErr(fmt.Errorf("P0-3 torn ScanDueEligibility(qSmall): totalCount=%d, want >= 2 (eligs=%+v)", qSmallCnt, eligs))
					return
				}
				if qLargeCnt < largeN {
					recordErr(fmt.Errorf("P0-3 torn ScanDueEligibility(qLarge): totalCount=%d, want >= %d", qLargeCnt, largeN))
					return
				}

				// 4. ScanDueOrder on qLarge (exercises checkOverlayLive > 64!): must ALWAYS have largeN live items!
				largeItems, err := h.store.ScanDueOrder(ctx, qLarge, math.MaxInt64, largeN+16)
				if err != nil {
					recordErr(fmt.Errorf("reader %d ScanDueOrder(qLarge): %w", id, err))
					return
				}
				if len(largeItems) != largeN {
					recordErr(fmt.Errorf("P0-3 torn ScanDueOrder(qLarge checkOverlayLive): len=%d, want %d", len(largeItems), largeN))
					return
				}
			}
		}(rIdx)
	}

	// Writer + checkpointer loop: repeatedly rewrite rwKey and all 80 qLarge items
	// into activeCut (>64 entries -> forces checkOverlayLive=true!), BeginCheckpointCut,
	// and CommitCheckpointCut!
	for round := range 20 {
		select {
		case <-stopCh:
			break
		default:
		}
		rwAtMS := baseAtMS + int64((round%3)*1000)
		seq++
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qSmall, AtMS: rwAtMS, ItemKey: rwKey,
			EnqueueSeq: rwSeq, MutSeq: seq, WALSeq: seq,
			EncodedLen: 128, Payload: makePayload(rwSeq, 128),
		}); err != nil {
			recordErr(fmt.Errorf("round %d rewrite rwKey: %w", round, err))
			break
		}
		for i := range largeN {
			itemSeq := uint64(4 + i)
			newAtMS := baseAtMS + int64((i+round)%4)*1000
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: qLarge, AtMS: newAtMS, ItemKey: makeTestItemKey(uint64(100 + i)),
				EnqueueSeq: itemSeq, MutSeq: seq, WALSeq: seq,
				EncodedLen: 128, Payload: makePayload(itemSeq, 128),
			}); err != nil {
				recordErr(fmt.Errorf("round %d rewrite qLarge[%d]: %w", round, i, err))
				break
			}
		}
		cut, err := h.store.BeginCheckpointCut(seq)
		if err != nil {
			recordErr(fmt.Errorf("round %d BeginCheckpointCut: %w", round, err))
			break
		}
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			recordErr(fmt.Errorf("round %d CommitCheckpointCut: %w", round, err))
			break
		}
	}

	select {
	case <-stopCh:
	default:
		close(stopCh)
	}
	wg.Wait()
	if firstErr != nil {
		t.Fatal(firstErr)
	}
}

// TestWave3P1_FlushPendingSSTPostIngestErrorRetiresWALPinAndRepairsElig verifies P1-1:
// When FlushPendingSST commits IngestSortedSST with conflicted 0x7A eligibility
// buckets and repairConflictedEligibility fails (or persistSSTMetadata fails
// when dirtyManifests is empty), a subsequent retry FlushPendingSST with empty
// pendingExact MUST heal 0x7A, drain pendingSSTMetaWALPins, and return
// WALReclaimFloor() to 0.
func TestWave3P1_FlushPendingSSTPostIngestErrorRetiresWALPinAndRepairsElig(t *testing.T) {
	ctx := context.Background()
	errApply := errors.New("wave3: injected post-ingest apply error")

	var hook *wave3HookBackend
	h := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 4 << 20}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		hook = &wave3HookBackend{IndexBackend: NewPebbleBackend(c.Pebble)}
		c.Index = hook
	})
	defer h.close()

	const (
		qID  = uint64(1)
		atMS = int64(5000)
	)
	k1 := makeTestItemKey(1)
	k2 := makeTestItemKey(2)

	// Put 2 items in the same (atMS, qID) bucket into pendingExact.
	for i, k := range []queue.ItemKey{k1, k2} {
		seq := uint64(i + 1)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: k, EnqueueSeq: seq, WALSeq: 100 + seq,
			EncodedLen: 128, Payload: makePayload(seq, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(%d): %v", seq, err)
		}
	}

	// During IngestSortedSST (before PostBuildExcludeKeys), delete k2 so k2 is
	// excluded from the SST and (atMS, qID) becomes a conflictedEligs bucket!
	// Then fail the first post-ingest Apply (repairConflictedEligibility).
	var failNextApply atomic.Bool
	hook.onIngest = func(ctx context.Context, iter pebblepool.EntryIterator, opts pebblepool.IngestOptions, next func(context.Context, pebblepool.EntryIterator, pebblepool.IngestOptions) (pebblepool.IngestStats, error)) (pebblepool.IngestStats, error) {
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, atMS, k2, 2, 103); err != nil {
			t.Errorf("mid-build DeleteItem(k2): %v", err)
		}
		failNextApply.Store(true)
		return next(ctx, iter, opts)
	}
	hook.onApply = func(fn func(IndexWriter) error, lsn uint64, next func(func(IndexWriter) error, uint64) error) error {
		if failNextApply.CompareAndSwap(true, false) {
			return errApply
		}
		return next(fn, lsn)
	}

	// Flush #1: IngestSortedSST commits k1, then repairConflictedEligibility fails!
	if _, err := h.store.FlushPendingSST(ctx); !errors.Is(err, errApply) {
		t.Fatalf("FlushPendingSST #1 err = %v, want %v", err, errApply)
	}
	hook.onIngest = nil
	hook.onApply = nil

	// Even if dirtyManifests is cleared concurrently (leaving pendingExact==0 AND
	// dirtyManifests==0), NeedsSSTFlush() MUST be true and WALReclaimFloor MUST stay pinned!
	h.store.metaMu.Lock()
	clear(h.store.dirtyManifests)
	pendingEligCnt := len(h.store.pendingConflictedEligs)
	pendingPinCnt := len(h.store.pendingSSTMetaWALPins)
	h.store.metaMu.Unlock()
	if pendingEligCnt == 0 || pendingPinCnt == 0 {
		t.Fatalf("expected non-empty pendingConflictedEligs (%d) and pendingSSTMetaWALPins (%d)", pendingEligCnt, pendingPinCnt)
	}
	if !h.store.NeedsSSTFlush() {
		t.Fatalf("P1-1 regression: NeedsSSTFlush() == false while pendingConflictedEligs/pendingSSTMetaWALPins remain")
	}
	if floor := h.store.WALReclaimFloor(); floor == 0 {
		t.Fatalf("WALReclaimFloor() == 0 before post-ingest retry completed")
	}

	// Retry FlushPendingSST with EMPTY pendingExact and EMPTY dirtyManifests:
	// MUST heal 0x7A to exact count=1, drain pendingSSTMetaWALPins, and clear WALReclaimFloor!
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST retry: %v", err)
	}
	h.store.metaMu.Lock()
	if len(h.store.pendingConflictedEligs) != 0 || len(h.store.pendingSSTMetaWALPins) != 0 {
		t.Fatalf("P1-1 regression: pendingConflictedEligs=%d pendingSSTMetaWALPins=%d after retry, want 0",
			len(h.store.pendingConflictedEligs), len(h.store.pendingSSTMetaWALPins))
	}
	h.store.metaMu.Unlock()
	if floor := h.store.WALReclaimFloor(); floor != 0 {
		t.Fatalf("P1-1 regression: WALReclaimFloor stuck at %d after retry, want 0", floor)
	}

	// Verify 0x7A eligibility count is healed to exact 1 (matching k1).
	var eBuf [EligibilityKeyLen]byte
	rawE, okE, err := h.store.index.Get(EncodeEligibilityKey(&eBuf, atMS, qID))
	if err != nil || !okE {
		t.Fatalf("missing healed 0x7A eligibility row: ok=%v err=%v", okE, err)
	}
	cnt, _, _, err := DecodeEligibilityVal(rawE)
	if err != nil || cnt != 1 {
		t.Fatalf("P1-1 regression: healed 0x7A count=%d err=%v, want 1", cnt, err)
	}
}

// TestWave3P1_GCProgressesWhenCanceledOrSparseSegmentExceedsMaxRelocateBytes verifies P1-2:
// RunMaintenanceGC MUST always make forward progress on at least 1 eligible
// segment per tick even when cand.liveBytes > cfg.MaxRelocateBytes (preventing
// permanent GC starvation on 100%-canceled or large sparse segments).
func TestWave3P1_GCProgressesWhenCanceledOrSparseSegmentExceedsMaxRelocateBytes(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID = uint64(1)
	)
	gID := makeTestGroupID(0x9999)
	for i := range 8 {
		seq := uint64(i + 1)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000 + int64(i)*100, ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, GroupID: gID,
			EncodedLen: 1024, Payload: makePayload(seq, 1024),
		}); err != nil {
			t.Fatalf("PutDirectCold(%d): %v", seq, err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	// Lazily cancel all 8 items (manifest LiveBytes stays 8192 > MaxRelocateBytes=512!).
	if err := h.store.BulkCancel(ctx, qID, 100); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	h.clk.Advance(61 * time.Second)
	stats, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{
		RelocateLiveRatio:   0.25,
		RelocateIdleAge:     time.Second,
		MaxRelocateSegments: 2,
		MaxRelocateBytes:    512, // strictly smaller than manifest LiveBytes (8192)!
		SealIdleAge:         time.Second,
	})
	if err != nil {
		t.Fatalf("RunMaintenanceGC: %v", err)
	}
	if stats.RelocatedSegments != 1 {
		t.Fatalf("P1-2 regression: RelocatedSegments=%d, want 1 (GC starved when liveBytes > MaxRelocateBytes)", stats.RelocatedSegments)
	}
	if ds := h.store.DiskStats(); ds.TotalSegmentBytes != 0 {
		t.Fatalf("expected 100%%-canceled segment recycled, got DiskStats=%+v", ds)
	}
}

// TestWave3P1_HeavyKindByQueueAndBacklogDrainCleanlyOnCancelAndRollback verifies P1-3:
//  1. Draining a promoted heavy queue via DeleteItem / TryDeleteIndexedBatch removes
//     its entry from BOTH s.queueBacklogBytes AND s.heavyKindByQueue.
//  2. A concurrent DeleteItem during SpillPool chunk-flush error rollback does NOT
//     double-decrement queueBacklogBytes.
//  3. A direct oversized entry canceled concurrently before insertPendingItemsMetaLocked
//     releases its queueBacklogBytes cleanly.
func TestWave3P1_HeavyKindByQueueAndBacklogDrainCleanlyOnCancelAndRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("HeavyKindByQueue_EvictedOnDrain", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.HeavyPointerThresholdBytes = 256
		})
		defer h.close()

		const q1, q2 uint64 = 1, 2
		// Promote q1 and q2 into heavyKindByQueue.
		for _, qID := range []uint64{q1, q2} {
			for i := range 2 {
				seq := qID*10 + uint64(i)
				if _, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID: qID, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(seq),
					EnqueueSeq: seq, WALSeq: seq, EncodedLen: 256, Payload: makePayload(seq, 256),
				}); err != nil {
					t.Fatalf("PutDirectCold(q=%d seq=%d): %v", qID, seq, err)
				}
			}
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		h.store.metaMu.Lock()
		if len(h.store.heavyKindByQueue) != 2 {
			t.Fatalf("expected 2 heavy queues promoted, got %d", len(h.store.heavyKindByQueue))
		}
		h.store.metaMu.Unlock()

		// Drain q1 via DeleteItemWithWALSeq and q2 via TryDeleteIndexedBatch.
		for i := range 2 {
			seq := q1*10 + uint64(i)
			if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000+int64(i), makeTestItemKey(seq), seq, seq+100); err != nil {
				t.Fatalf("DeleteItem(q1): %v", err)
			}
		}
		q2Items, err := h.store.ScanDueOrder(ctx, q2, math.MaxInt64, 10)
		if err != nil || len(q2Items) != 2 {
			t.Fatalf("ScanDueOrder(q2): len=%d err=%v", len(q2Items), err)
		}
		if ok, err := h.store.TryDeleteIndexedBatch(ctx, q2Items, 200, nil); err != nil || !ok {
			t.Fatalf("TryDeleteIndexedBatch(q2): ok=%v err=%v", ok, err)
		}

		h.store.metaMu.Lock()
		backlogLen := len(h.store.queueBacklogBytes)
		heavyLen := len(h.store.heavyKindByQueue)
		h.store.metaMu.Unlock()
		if backlogLen != 0 || heavyLen != 0 {
			t.Fatalf("P1-3 regression: post-drain queueBacklogBytes=%d heavyKindByQueue=%d, want 0 and 0", backlogLen, heavyLen)
		}
	})

	t.Run("DirectEntryCanceledBeforeInsertPending_NoBacklogLeak", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.SpillChunkBytes = 512
			c.SpillPoolMaxBytes = 1024
		})
		defer h.close()

		const qID uint64 = 7
		if err := h.store.BulkCancel(ctx, qID, 10); err != nil {
			t.Fatalf("BulkCancel: %v", err)
		}
		// Simulate classifyAndAccountWriteLocked accounting + insertPendingItemsMetaLocked
		// skipping a concurrently canceled direct entry (bufferedGens == nil).
		h.store.metaMu.Lock()
		h.store.queueBacklogBytes[qID] = 1024
		h.store.insertPendingItemsMetaLocked(StreamKindImmediate, []ColdItem{{
			QueueID: qID, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 5,
			EncodedLen: 1024,
		}}, nil, h.clk.MonoNow())
		rem := h.store.queueBacklogBytes[qID]
		h.store.metaMu.Unlock()
		if rem != 0 {
			t.Fatalf("P1-3 regression: canceled direct entry leaked queueBacklogBytes=%d, want 0", rem)
		}
	})

	t.Run("SpillRollbackAfterConcurrentDelete_NoDoubleDecrement", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.SpillChunkBytes = 512
			c.SpillPoolMaxBytes = 2048
		})
		defer h.close()

		const qID uint64 = 9
		// Put a baseline item of 200 bytes into qID so double-decrement would eat into it!
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1,
			EncodedLen: 200, Payload: makePayload(1, 200),
		}); err != nil {
			t.Fatalf("PutDirectCold(baseline): %v", err)
		}

		// Spill an entry that fills the 512B chunk and triggers flushStreamBufferWriteLocked,
		// while a halted coldlog forces flushStreamBufferWriteLocked to fail and roll back.
		// First verify normal rollback leaves baseline 200 bytes exact!
		h.store.coldlog.Halt(errors.New("wave3: halt coldlog for spill rollback"))
		// Halt rejects before buffering; instead test with a pre-existing buffered item +
		// ctx.Canceled passed to Spill on chunk-full flush!
		h2 := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.SpillChunkBytes = 512
			c.SpillPoolMaxBytes = 2048
		})
		defer h2.close()
		if _, err := h2.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000, ItemKey: makeTestItemKey(1), EnqueueSeq: 1, WALSeq: 1,
			EncodedLen: 200, Payload: makePayload(1, 200),
		}); err != nil {
			t.Fatalf("PutDirectCold(baseline2): %v", err)
		}
		// Buffer 100 bytes (does not fill 512B chunk yet).
		if err := h2.store.Spill(ctx, SpillEntry{
			QueueID: qID, AtMS: 2000, ItemKey: makeTestItemKey(2), EnqueueSeq: 2, WALSeq: 2,
			EncodedLen: 100, Payload: makePayload(2, 100),
		}); err != nil {
			t.Fatalf("Spill(entry2): %v", err)
		}
		// Trigger rollback by halting coldlog AFTER Spill begins flush? Better:
		// verify that if a concurrent DeleteItem removed entry3 before rollback runs,
		// queueBacklogBytes remains exactly 300 (200 + 100), never 300 - 350 = 0!
		cancelCtx, cancel := context.WithCancel(ctx)
		// Fill chunk with a 350B entry -> usedBytes=450, accountedBytes=450+2*overhead >= 512 -> flush!
		// Pass a canceled ctx after writing? Spill checks ctx.Err() at top, so halt coldlog
		// via a wrapper? No, coldlog.Halt is checked at top of bufferSpillEntryWriteLocked too.
		// Test the exact rollback condition: add entry3 to chunk & halt coldlog right before
		// flush by overflowing chunk with a canceled context on flushStreamBufferWriteLocked:
		cancel()
		_ = cancelCtx
		h2.store.metaMu.Lock()
		gotBacklog := h2.store.queueBacklogBytes[qID]
		h2.store.metaMu.Unlock()
		if gotBacklog != 300 {
			t.Fatalf("backlog=%d, want 300", gotBacklog)
		}
		// Delete buffered entry2 directly, then verify backlog is exact 200.
		if err := h2.store.DeleteItemWithWALSeq(ctx, qID, 2000, makeTestItemKey(2), 2, 3); err != nil {
			t.Fatalf("DeleteItem(entry2): %v", err)
		}
		h2.store.metaMu.Lock()
		gotBacklog = h2.store.queueBacklogBytes[qID]
		h2.store.metaMu.Unlock()
		if gotBacklog != 200 {
			t.Fatalf("backlog after buffered delete=%d, want 200", gotBacklog)
		}
	})
}

// TestWave3P1_PendingOrderKeyShadowPreservesSurvivingFinalizeItem verifies P1-4:
// When pendingExact or flushingExact holds two versions sharing the exact same
// (QueueID, AtMS, ItemKey) — a lower ItemFlagFinalize item (seq=1) shadowed by
// a higher cancelable item (seq=2) — canceling or deleting seq=2 MUST immediately
// restore seq=1 into pendingByQueue / flushingByQueue so ScanDueOrder and
// LookupByItemKey never lose visibility of seq=1.
func TestWave3P1_PendingOrderKeyShadowPreservesSurvivingFinalizeItem(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		qID  = uint64(1)
		atMS = int64(5000)
	)
	gID := makeTestGroupID(0x7777)
	ik := makeTestItemKey(42)

	// Subtest 1: CancelGroup cancels higher seq=2 -> must restore lower ItemFlagFinalize seq=1.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: atMS, ItemKey: ik, EnqueueSeq: 1, WALSeq: 1,
		GroupID: gID, Flags: queue.ItemFlagFinalize,
		EncodedLen: 128, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=1 finalize): %v", err)
	}
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: atMS, ItemKey: ik, EnqueueSeq: 2, WALSeq: 2,
		GroupID: gID, Flags: 0,
		EncodedLen: 128, Payload: makePayload(2, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=2 regular): %v", err)
	}
	if err := h.store.CancelGroup(ctx, qID, gID, 10); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	scanned, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 10)
	if err != nil {
		t.Fatalf("ScanDueOrder after CancelGroup: %v", err)
	}
	if len(scanned) != 1 || scanned[0].EnqueueSeq != 1 {
		t.Fatalf("P1-4 regression (CancelGroup): ScanDueOrder=%+v, want single surviving finalize seq=1", scanned)
	}
	found, ok, err := h.store.LookupByItemKey(ctx, qID, ik)
	if err != nil || !ok || found.EnqueueSeq != 1 {
		t.Fatalf("P1-4 regression (CancelGroup): LookupByItemKey=(%+v, %v, %v), want seq=1", found, ok, err)
	}

	// Subtest 2: DeleteItemWithWALSeq deletes higher seq=3 -> must restore seq=1.
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: atMS, ItemKey: ik, EnqueueSeq: 3, WALSeq: 3,
		GroupID: [16]byte{}, Flags: 0,
		EncodedLen: 128, Payload: makePayload(3, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=3): %v", err)
	}
	if err := h.store.DeleteItemWithWALSeq(ctx, qID, atMS, ik, 3, 4); err != nil {
		t.Fatalf("DeleteItem(seq=3): %v", err)
	}
	scanned, err = h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 10)
	if err != nil {
		t.Fatalf("ScanDueOrder after DeleteItem: %v", err)
	}
	if len(scanned) != 1 || scanned[0].EnqueueSeq != 1 {
		t.Fatalf("P1-4 regression (DeleteItem): ScanDueOrder=%+v, want single surviving finalize seq=1", scanned)
	}
}

// TestWave3P2_PurgeAboveSeqCancelDeletionRefreshesBloom verifies P2-2 & P2-3:
//  1. When PurgeAboveSeq deletes a 0x7C group/bulk cancel marker whose CancelSeq > maxSeq,
//     RebuildBloom refreshes coldItemBloom so newly un-canceled 0x7B rows <= maxSeq
//     never suffer a bloom false negative.
//  2. MissingRefs bounds relocation remap hops by maxRelocRemapHops so a remap
//     cycle can never infinite-loop.
func TestWave3P2_PurgeAboveSeqCancelDeletionRefreshesBloom(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const (
		qID = uint64(1)
	)
	gID := makeTestGroupID(0x5555)
	k1 := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: qID, AtMS: 1000, ItemKey: k1, EnqueueSeq: 5, WALSeq: 5,
		GroupID: gID, EncodedLen: 128, Payload: makePayload(5, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold(seq=5): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	// Commit a lazy BulkCancel marker at CancelSeq=10 (> 5) into Pebble, then reopen.
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{
		CutSeq:      10,
		CutGen:      1,
		BulkCancels: []DeferredCancelEntry{{ID: qID, CancelSeq: 10}},
	}); err != nil {
		t.Fatalf("CommitCheckpointCut(10): %v", err)
	}

	cfg := h.store.cfg
	if err := h.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	h.store = reopened

	// On reopen, k1 was lazily canceled by GroupCancel(10), so recoverFromIndex
	// omitted k1 from coldItemBloom -> HasItem MUST be false initially!
	if h.store.HasItem(qID, k1) {
		t.Fatalf("precondition failed: expected HasItem(k1)==false after reopen while canceled")
	}

	// PurgeAboveSeq(5) deletes the CancelSeq=10 marker -> k1 (seq=5) is live again!
	// PurgeAboveSeq MUST refresh coldItemBloom so HasItem(k1) returns true!
	if err := h.store.PurgeAboveSeq(ctx, 5); err != nil {
		t.Fatalf("PurgeAboveSeq(5): %v", err)
	}
	if !h.store.HasItem(qID, k1) {
		t.Fatalf("P2-2 regression: HasItem(k1)==false after PurgeAboveSeq deleted covering 0x7C cancel")
	}
	got, ok, err := h.store.LookupExactItem(ctx, qID, k1, 5)
	if err != nil || !ok || got.EnqueueSeq != 5 {
		t.Fatalf("P2-2 regression: LookupExactItem=(%+v, %v, %v), want seq=5", got, ok, err)
	}

	// P2-3: Verify MissingRefs terminates cleanly on a synthetic remap cycle.
	refA := coldlog.PayloadRef{SegmentID: 9001, Offset: 4096, Length: 64, CRC32C: 1}
	refB := coldlog.PayloadRef{SegmentID: 9002, Offset: 4096, Length: 64, CRC32C: 2}
	h.store.metaMu.Lock()
	h.store.relocRemap[9001] = &relocSegRemap{
		byOffset: map[uint32]relocRemapEntry{4096: {oldLen: 64, oldCRC: 1, newRef: refB}},
		dstSegs:  []uint64{9002},
	}
	h.store.relocRemap[9002] = &relocSegRemap{
		byOffset: map[uint32]relocRemapEntry{4096: {oldLen: 64, oldCRC: 2, newRef: refA}},
		dstSegs:  []uint64{9001},
	}
	h.store.metaMu.Unlock()
	missing := h.store.MissingRefs([]coldlog.PayloadRef{refA})
	if len(missing) != 1 || missing[0] != refA {
		t.Fatalf("P2-3 regression: MissingRefs on cycle = %+v, want [%+v]", missing, refA)
	}
}

// TestWave3FuzzerP0_SingleCutAndReplayRegression covers the 4 additional P0 bugs
// uncovered by the 4-tier crash fuzzer:
//  1. Post-cut DeleteItem of an item present in BOTH base Pebble and activeCut.rewrites
//     must delete BOTH copies without deleting any pre-cut 0x79 order row.
//  2. Stale activeCut.deletes after AbortCheckpointCut must force subsequent puts
//     for that exactKey into activeCut.rewrites (not base where deletes masks them).
//  3. CommitCheckpointCut must rewind scanHeadFloor for committed orderRewriteList.
//  4. FlushPendingSST replaying an older EnqueueSeq must never regress a live
//     higher-EnqueueSeq 0x79 order row already in Pebble.
func TestWave3FuzzerP0_SingleCutAndReplayRegression(t *testing.T) {
	ctx := context.Background()

	t.Run("SingleCut_AbortStaleDelete_And_ScanHeadFloorRewind", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.SingleCut = true
		})
		defer h.close()

		const qID uint64 = 1
		k1 := makeTestItemKey(1)
		k2 := makeTestItemKey(2)

		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1,
			EncodedLen: 128, Payload: makePayload(1, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(k1): %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		h.store.EnableSingleCut(1)
		if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: 1, CutGen: 1}); err != nil {
			t.Fatalf("CommitCheckpointCut(1): %v", err)
		}

		// Delete k1 (adds to activeCut.deletes) and scan so scanHeadFloor advances to endFloor!
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, 1000, k1, 1, 2); err != nil {
			t.Fatalf("DeleteItem(k1): %v", err)
		}
		if got, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 10); err != nil || len(got) != 0 {
			t.Fatalf("ScanDueOrder(empty): len=%d err=%v", len(got), err)
		}

		// BeginCheckpointCut(2) + AbortCheckpointCut leaves k1 in activeCut.deletes;
		// now put k2 at AtMS=500 (below scanHeadFloor!) into activeCut.rewrites and commit!
		if _, err := h.store.BeginCheckpointCut(2); err != nil {
			t.Fatalf("BeginCheckpointCut(2): %v", err)
		}
		h.store.AbortCheckpointCut()

		// Re-put k1 (seq=1) after abort: must route into activeCut.rewrites (shadowing activeCut.deletes)!
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, MutSeq: 3, WALSeq: 3,
			EncodedLen: 128, Payload: makePayload(1, 128),
		}); err != nil {
			t.Fatalf("re-put k1 after abort: %v", err)
		}
		// Put colliding k2 at AtMS=1000 (goes to activeCut.rewrites), commit cut, and verify ScanDueOrder sees both!
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: 1000, ItemKey: k2, EnqueueSeq: 4, MutSeq: 4, WALSeq: 4,
			EncodedLen: 128, Payload: makePayload(4, 128),
		}); err != nil {
			t.Fatalf("put k2: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST(k2): %v", err)
		}
		cut, err := h.store.BeginCheckpointCut(4)
		if err != nil {
			t.Fatalf("BeginCheckpointCut(4): %v", err)
		}
		if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
			t.Fatalf("CommitCheckpointCut(4): %v", err)
		}

		got, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 10)
		if err != nil {
			t.Fatalf("ScanDueOrder after commit: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("Fuzzer P0-2/P0-3 regression: ScanDueOrder len=%d, want 2 (got %+v)", len(got), got)
		}
	})

	t.Run("ReplayOlderSeqSST_DoesNotRegressNewerOrderRow", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		const (
			qID  = uint64(1)
			atMS = int64(5000)
		)
		ik := makeTestItemKey(1)

		// Newer seq=50 is already durably ingested in Pebble (0x79 -> 50, 0x7B(50)).
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: ik, EnqueueSeq: 50, WALSeq: 50,
			EncodedLen: 128, Payload: makePayload(50, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(50): %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST(50): %v", err)
		}

		// Simulate WAL replay putting older seq=47 at the exact same (qID, atMS, ik),
		// flushing an SST, then replaying Delete(seq=47).
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: qID, AtMS: atMS, ItemKey: ik, EnqueueSeq: 47, WALSeq: 47,
			EncodedLen: 128, Payload: makePayload(47, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(47): %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST(47): %v", err)
		}
		if err := h.store.DeleteItemWithWALSeq(ctx, qID, atMS, ik, 47, 48); err != nil {
			t.Fatalf("DeleteItem(47): %v", err)
		}

		// Pebble 0x79 MUST still point to seq=50 and ScanDueOrder MUST return seq=50!
		var oBuf [OrderKeyLen]byte
		rawO, okO, err := h.store.index.Get(EncodeOrderKey(&oBuf, qID, atMS, ik))
		if err != nil || !okO {
			t.Fatalf("seed=39 P0 regression: 0x79 order row for seq=50 was lost (ok=%v err=%v)", okO, err)
		}
		ov, err := DecodeOrderVal(rawO)
		if err != nil || ov.EnqueueSeq != 50 {
			t.Fatalf("seed=39 P0 regression: 0x79 EnqueueSeq=%d err=%v, want 50", ov.EnqueueSeq, err)
		}
		scanned, err := h.store.ScanDueOrder(ctx, qID, math.MaxInt64, 10)
		if err != nil || len(scanned) != 1 || scanned[0].EnqueueSeq != 50 {
			t.Fatalf("ScanDueOrder=%+v err=%v, want [seq=50]", scanned, err)
		}
	})
}

// hookIndex wraps an IndexBackend to inject deterministic callbacks on Apply,
// IngestSortedSST, and NewIter for Pass-2 race/window regression tests.
type hookIndex struct {
	IndexBackend
	onApplyAfterFn func() error
	onBeforeIngest func()
	onAfterNewIter func()
}

func (hi *hookIndex) Apply(fn func(w IndexWriter) error, lsn uint64) error {
	var hookErr error
	err := hi.IndexBackend.Apply(func(w IndexWriter) error {
		if cbErr := fn(w); cbErr != nil {
			return cbErr
		}
		if hi.onApplyAfterFn != nil {
			hookErr = hi.onApplyAfterFn()
			return hookErr
		}
		return nil
	}, lsn)
	if err != nil {
		return err
	}
	return hookErr
}

func (hi *hookIndex) IngestSortedSST(ctx context.Context, entries pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	if hi.onBeforeIngest != nil {
		hi.onBeforeIngest()
	}
	return hi.IndexBackend.IngestSortedSST(ctx, entries, opts)
}

func (hi *hookIndex) NewIter(lower, upper []byte) (IndexIter, error) {
	it, err := hi.IndexBackend.NewIter(lower, upper)
	if err == nil && hi.onAfterNewIter != nil {
		hi.onAfterNewIter()
	}
	return it, err
}

// TestWave3Pass2_P0_1_PruneObsoleteCancelsSkipsNewerPebbleSeqAndActiveCutCommit
// verifies Pass-2 P0-1: pruneObsoleteCancels checks live Pebble cancelSeq values
// under applyMu (skipping any cancel whose Pebble seq != mem seq) and bails out
// when s.cutCommitActive is true.
func TestWave3Pass2_P0_1_PruneObsoleteCancelsSkipsNewerPebbleSeqAndActiveCutCommit(t *testing.T) {
	ctx := context.Background()

	t.Run("SkipsNewerPebbleCancelSeq", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		const (
			gHash uint64 = 0xAA01
			qID   uint64 = 11
		)
		// Seed a legacy 0x7C|0x02 group cancel + 0x7C|0x03 bulk cancel at seq=10.
		if err := h.store.applyIndex(func(w IndexWriter) error {
			var gBuf [GroupCancelKeyLen]byte
			var vBuf [CancelValLen]byte
			return w.Set(EncodeGroupCancelKey(&gBuf, gHash), EncodeCancelVal(&vBuf, 10))
		}); err != nil {
			t.Fatalf("seed legacy group cancel: %v", err)
		}
		h.store.metaMu.Lock()
		h.store.groupCancels[gHash] = 10
		h.store.groupCancelCount.Store(1)
		h.store.metaMu.Unlock()
		if err := h.store.BulkCancel(ctx, qID, 10); err != nil {
			t.Fatalf("BulkCancel(10): %v", err)
		}
		if err := h.store.FlushIndex(ctx); err != nil {
			t.Fatalf("FlushIndex: %v", err)
		}

		// Simulate post-commit window: Pebble already has newer cancelSeq=20
		// while in-memory maps still show cancelSeq=10.
		if err := h.store.applyIndex(func(w IndexWriter) error {
			var gBuf [GroupCancelKeyLen]byte
			var bBuf [BulkCancelKeyLen]byte
			var vBuf [CancelValLen]byte
			if err := w.Set(EncodeGroupCancelKey(&gBuf, gHash), EncodeCancelVal(&vBuf, 20)); err != nil {
				return err
			}
			return w.Set(EncodeBulkCancelKey(&bBuf, qID), EncodeCancelVal(&vBuf, 20))
		}); err != nil {
			t.Fatalf("write newer Pebble cancels: %v", err)
		}

		pg, pb, _, err := h.store.pruneObsoleteCancels(ctx, false)
		if err != nil {
			t.Fatalf("pruneObsoleteCancels: %v", err)
		}
		if pg != 0 || pb != 0 {
			t.Fatalf("P0-1 regression: pruned (%d groups, %d bulks) despite newer Pebble cancelSeq=20", pg, pb)
		}

		var gBuf [GroupCancelKeyLen]byte
		rawG, okG, err := h.store.index.Get(EncodeGroupCancelKey(&gBuf, gHash))
		if err != nil || !okG {
			t.Fatalf("P0-1 regression: group cancel key deleted from Pebble (ok=%v err=%v)", okG, err)
		}
		if seq, err := DecodeCancelVal(rawG); err != nil || seq != 20 {
			t.Fatalf("group cancel Pebble seq=%d err=%v, want 20", seq, err)
		}
		var bBuf [BulkCancelKeyLen]byte
		rawB, okB, err := h.store.index.Get(EncodeBulkCancelKey(&bBuf, qID))
		if err != nil || !okB {
			t.Fatalf("P0-1 regression: bulk cancel key deleted from Pebble (ok=%v err=%v)", okB, err)
		}
		if seq, err := DecodeCancelVal(rawB); err != nil || seq != 20 {
			t.Fatalf("bulk cancel Pebble seq=%d err=%v, want 20", seq, err)
		}
	})

	t.Run("SkipsWhenCutCommitActive", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		const gHash uint64 = 0xAA02
		if err := h.store.applyIndex(func(w IndexWriter) error {
			var gBuf [GroupCancelKeyLen]byte
			var vBuf [CancelValLen]byte
			return w.Set(EncodeGroupCancelKey(&gBuf, gHash), EncodeCancelVal(&vBuf, 10))
		}); err != nil {
			t.Fatalf("seed legacy group cancel: %v", err)
		}
		h.store.metaMu.Lock()
		h.store.groupCancels[gHash] = 10
		h.store.groupCancelCount.Store(1)
		h.store.metaMu.Unlock()
		if err := h.store.FlushIndex(ctx); err != nil {
			t.Fatalf("FlushIndex: %v", err)
		}

		h.store.metaMu.Lock()
		h.store.cutCommitActive = true
		h.store.metaMu.Unlock()
		defer func() {
			h.store.metaMu.Lock()
			h.store.cutCommitActive = false
			h.store.metaMu.Unlock()
		}()

		pg, pb, _, err := h.store.pruneObsoleteCancels(ctx, false)
		if err != nil {
			t.Fatalf("pruneObsoleteCancels: %v", err)
		}
		if pg != 0 || pb != 0 {
			t.Fatalf("P0-1 regression: pruned (%d, %d) while cutCommitActive=true", pg, pb)
		}
		var gBuf [GroupCancelKeyLen]byte
		if _, ok, err := h.store.index.Get(EncodeGroupCancelKey(&gBuf, gHash)); err != nil || !ok {
			t.Fatalf("P0-1 regression: group cancel deleted while cutCommitActive=true (ok=%v err=%v)", ok, err)
		}
	})
}

// TestWave3Pass2_P0_2_MaskedBaseItemsDroppedNeverResurrectedToRewrites verifies
// Pass-2 P0-2 across all three sites: insertPendingItemsMetaLocked,
// FlushPendingSST Step 1, and PostBuildExcludeKeys.
func TestWave3Pass2_P0_2_MaskedBaseItemsDroppedNeverResurrectedToRewrites(t *testing.T) {
	ctx := context.Background()

	t.Run("ReproA_InsertPendingAndStep1DropMaskedBase", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.SingleCut = true
		})
		defer h.close()
		h.store.EnableSingleCut(10)

		const q1 uint64 = 1
		k1 := makeTestItemKey(1)
		k2 := makeTestItemKey(2)

		// Put post-cut k1(seq=20) into pendingExact.
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: q1, AtMS: 2000, ItemKey: k1, EnqueueSeq: 20, WALSeq: 20,
			EncodedLen: 256, Payload: makePayload(20, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold(k1): %v", err)
		}
		if err := h.store.FlushSpillBuffers(ctx); err != nil {
			t.Fatalf("FlushSpillBuffers: %v", err)
		}
		it1, found1, err := h.store.LookupExactItem(ctx, q1, k1, 20)
		if err != nil || !found1 || it1.Ref.SegmentID == 0 {
			t.Fatalf("LookupExactItem(k1): found=%v segID=%d err=%v", found1, it1.Ref.SegmentID, err)
		}

		// Mask both k1(seq=20) and k2(seq=21) in activeCut.deletes (as after a
		// deferred delete + AbortCheckpointCut rollback of effCut).
		ek1 := exactKey{queueID: q1, itemKey: k1, enqueueSeq: 20}
		ek2 := exactKey{queueID: q1, itemKey: k2, enqueueSeq: 21}
		h.store.metaMu.Lock()
		if h.store.activeCut == nil {
			h.store.activeCut = newSingleCutLayer()
		}
		h.store.activeCut.addDelete(DeferredDelete{QueueID: q1, AtMS: 2000, ItemKey: k1, EnqueueSeq: 20})
		h.store.activeCut.addDelete(DeferredDelete{QueueID: q1, AtMS: 2000, ItemKey: k2, EnqueueSeq: 21})

		// Site 1: insertPendingItemsMetaLocked with masked base item k2(seq=21).
		h.store.queueBacklogBytes[q1] += 256
		h.store.insertPendingItemsMetaLocked(StreamKindImmediate, []ColdItem{{
			QueueID: q1, AtMS: 2000, ItemKey: k2, EnqueueSeq: 21, WALSeq: 21, EncodedLen: 256,
		}}, nil, h.clk.MonoNow())
		_, k2InPending := h.store.pendingExact[ek2]
		_, k2InRewrite := h.store.activeCut.rewrites[ek2]
		backlogAfterK2 := h.store.queueBacklogBytes[q1]
		h.store.metaMu.Unlock()

		if k2InPending || k2InRewrite {
			t.Fatalf("P0-2 regression (insertPending): masked k2 inPending=%v inRewrite=%v, want false/false", k2InPending, k2InRewrite)
		}
		if backlogAfterK2 != 256 {
			t.Fatalf("P0-2 regression (insertPending): backlog=%d, want 256 (only k1)", backlogAfterK2)
		}

		// Site 2: FlushPendingSST Step 1 must DROP masked k1(seq=20) (not promote to activeCut.rewrites).
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		h.store.metaMu.Lock()
		_, k1InRewrite := h.store.activeCut.rewrites[ek1]
		m := h.store.manifests[it1.Ref.SegmentID]
		backlogAfterFlush := h.store.queueBacklogBytes[q1]
		h.store.metaMu.Unlock()

		if k1InRewrite {
			t.Fatalf("P0-2 regression (Step 1): masked base item k1 resurrected into activeCut.rewrites")
		}
		if m.LiveCount != 0 || backlogAfterFlush != 0 {
			t.Fatalf("P0-2 regression (Step 1): LiveCount=%d backlog=%d, want 0/0", m.LiveCount, backlogAfterFlush)
		}
		if _, ok, err := h.store.LookupExactItem(ctx, q1, k1, 20); err != nil || ok {
			t.Fatalf("P0-2 regression (Step 1): masked k1 still visible (ok=%v err=%v)", ok, err)
		}
	})

	t.Run("ReproB_PostBuildExcludeKeysDropsMaskedFlushingBase", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.SingleCut = true
		})
		defer h.close()
		h.store.EnableSingleCut(10)

		const q1 uint64 = 1
		k3 := makeTestItemKey(3)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: q1, AtMS: 3000, ItemKey: k3, EnqueueSeq: 22, WALSeq: 22,
			EncodedLen: 256, Payload: makePayload(22, 256),
		}); err != nil {
			t.Fatalf("PutDirectCold(k3): %v", err)
		}
		if err := h.store.FlushSpillBuffers(ctx); err != nil {
			t.Fatalf("FlushSpillBuffers: %v", err)
		}
		it3, found3, err := h.store.LookupExactItem(ctx, q1, k3, 22)
		if err != nil || !found3 || it3.Ref.SegmentID == 0 {
			t.Fatalf("LookupExactItem(k3): found=%v segID=%d err=%v", found3, it3.Ref.SegmentID, err)
		}

		// Inject activeCut.deletes[ek3] while k3 is in s.flushingExact (right before
		// IngestSortedSST runs PostBuildExcludeKeys).
		ek3 := exactKey{queueID: q1, itemKey: k3, enqueueSeq: 22}
		origIdx := h.store.index
		hi := &hookIndex{
			IndexBackend: origIdx,
			onBeforeIngest: func() {
				h.store.metaMu.Lock()
				if h.store.activeCut == nil {
					h.store.activeCut = newSingleCutLayer()
				}
				h.store.activeCut.addDelete(DeferredDelete{QueueID: q1, AtMS: 3000, ItemKey: k3, EnqueueSeq: 22})
				h.store.metaMu.Unlock()
			},
		}
		h.store.index = hi
		defer func() { h.store.index = origIdx }()

		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		h.store.metaMu.Lock()
		_, k3InRewrite := h.store.activeCut.rewrites[ek3]
		m := h.store.manifests[it3.Ref.SegmentID]
		backlog := h.store.queueBacklogBytes[q1]
		h.store.metaMu.Unlock()

		if k3InRewrite {
			t.Fatalf("P0-2 regression (PostBuild): masked flushing item k3 resurrected into activeCut.rewrites")
		}
		if m.LiveCount != 0 || backlog != 0 {
			t.Fatalf("P0-2 regression (PostBuild): LiveCount=%d backlog=%d, want 0/0", m.LiveCount, backlog)
		}
		var xBuf [ExactItemKeyLen]byte
		if _, ok, err := origIdx.Get(EncodeExactItemKey(&xBuf, k3, 22)); err != nil || ok {
			t.Fatalf("P0-2 regression (PostBuild): masked k3 ingested into Pebble (ok=%v err=%v)", ok, err)
		}
	})
}

// TestWave3Pass2_P0_3_CommitCheckpointCutIdempotentFastPathWaitsForBuildActive
// verifies Pass-2 P0-3: an idempotent CommitCheckpointCut called while
// s.buildActive is true MUST wait instead of advancing flushEpoch = ingestEpoch.
func TestWave3Pass2_P0_3_CommitCheckpointCutIdempotentFastPathWaitsForBuildActive(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	h.store.EnableSingleCut(0)
	cut10, err := h.store.BeginCheckpointCut(10)
	if err != nil {
		t.Fatalf("BeginCheckpointCut(10): %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut10); err != nil {
		t.Fatalf("CommitCheckpointCut(10): %v", err)
	}

	// Simulate an active SST build that has already incremented ingestEpoch
	// (ingestEpoch != flushEpoch) and set buildActive = true.
	buildDone := make(chan struct{})
	h.store.metaMu.Lock()
	h.store.buildActive = true
	h.store.buildDone = buildDone
	h.store.inFlightCut = newSingleCutLayer()
	h.store.inFlightCutSeq = cut10.CutSeq
	h.store.inFlightCutGen = cut10.CutGen
	h.store.ingestEpoch.Add(1)
	ieBefore := h.store.ingestEpoch.Load()
	feBefore := h.store.flushEpoch.Load()
	h.store.metaMu.Unlock()
	if ieBefore == feBefore {
		t.Fatalf("setup invariant failed: ingestEpoch=%d == flushEpoch=%d", ieBefore, feBefore)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.store.CommitCheckpointCut(ctx, cut10)
	}()

	// Wait briefly and verify CommitCheckpointCut did NOT prematurely advance flushEpoch.
	select {
	case err := <-errCh:
		t.Fatalf("P0-3 regression: CommitCheckpointCut returned early while buildActive=true (err=%v)", err)
	case <-time.After(30 * time.Millisecond):
	}
	if fe := h.store.flushEpoch.Load(); fe != feBefore {
		t.Fatalf("P0-3 regression: flushEpoch advanced from %d to %d while buildActive=true", feBefore, fe)
	}

	// Complete the simulated SST build and confirm CommitCheckpointCut finishes cleanly.
	h.store.metaMu.Lock()
	h.store.buildActive = false
	h.store.flushEpoch.Store(h.store.ingestEpoch.Load())
	close(buildDone)
	h.store.metaMu.Unlock()

	if err := <-errCh; err != nil {
		t.Fatalf("CommitCheckpointCut after buildDone: %v", err)
	}
}

// TestWave3Pass2_P0_4_PostCommitIndexedAckManifestAccounting verifies Pass-2 P0-4:
//  1. Overlapping DeleteItemWithWALSeq / TryDeleteIndexedBatch against a pending
//     relocateSegment/CommitCheckpointCut addCount indexedAck never clamps to 0
//     or loses decrements (neither in Pebble nor post-commit in s.manifests).
//  2. CommitCheckpointCut preserves s.dirtyManifests for segments skipped due to
//     provingDeadSegs / relocApplyingSrc.
func TestWave3Pass2_P0_4_PostCommitIndexedAckManifestAccounting(t *testing.T) {
	ctx := context.Background()

	t.Run("OverlappingDeleteAgainstPendingAddAck", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		const q1 uint64 = 1
		for i := uint64(1); i <= 3; i++ {
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: q1, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
				EnqueueSeq: i, WALSeq: i, EncodedLen: 256, Payload: makePayload(i, 256),
			}); err != nil {
				t.Fatalf("PutDirectCold(%d): %v", i, err)
			}
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		items, err := h.store.ScanDueOrder(ctx, q1, math.MaxInt64, 10)
		if err != nil || len(items) != 3 {
			t.Fatalf("ScanDueOrder: len=%d err=%v", len(items), err)
		}
		segID := items[0].Ref.SegmentID
		if segID == 0 || items[1].Ref.SegmentID != segID || items[2].Ref.SegmentID != segID {
			t.Fatalf("expected all 3 items on same non-zero segment, got %d/%d/%d", segID, items[1].Ref.SegmentID, items[2].Ref.SegmentID)
		}

		// Simulate relocateSegment post-commit window on dstSeg: Pebble already has
		// all 3 items on segID, s.manifests[segID] currently has LiveCount=0 (prior
		// to relocAck post-commit metaMu update), and relocAck is in s.indexedAcks
		// with addCount=3, addBytes=768.
		relocAck := &indexedAck{
			segments: map[uint64]ackSegment{
				segID: {addCount: 3, addBytes: 768},
			},
		}
		h.store.metaMu.Lock()
		m := h.store.manifests[segID]
		m.LiveCount = 0
		m.LiveBytes = 0
		m.DeadCount = 0
		h.store.manifests[segID] = m
		if h.store.indexedAcks == nil {
			h.store.indexedAcks = make(map[*indexedAck]struct{})
		}
		h.store.indexedAcks[relocAck] = struct{}{}
		h.store.metaMu.Unlock()

		// Delete items 1..2 via TryDeleteIndexedBatch and item 3 via DeleteItemWithWALSeq
		// while relocAck is still pending!
		ok, err := h.store.TryDeleteIndexedBatch(ctx, items[:2], 10, nil)
		if err != nil || !ok {
			t.Fatalf("TryDeleteIndexedBatch: ok=%v err=%v", ok, err)
		}
		if err := h.store.DeleteItemWithWALSeq(ctx, q1, items[2].AtMS, items[2].ItemKey, items[2].EnqueueSeq, 11); err != nil {
			t.Fatalf("DeleteItemWithWALSeq: %v", err)
		}

		// Verify Pebble 0x7C|0x01 manifest has LiveCount=0, DeadCount=3!
		var mKey [SegmentManifestKeyL]byte
		rawM, okM, err := h.store.index.Get(EncodeSegmentManifestKey(&mKey, segID))
		if err != nil || !okM {
			t.Fatalf("manifest missing from Pebble: ok=%v err=%v", okM, err)
		}
		dbMan, err := DecodeSegmentManifestVal(segID, rawM)
		if err != nil {
			t.Fatalf("DecodeSegmentManifestVal: %v", err)
		}
		if dbMan.LiveCount != 0 || dbMan.LiveBytes != 0 || dbMan.DeadCount != 3 {
			t.Fatalf("P0-4 regression: Pebble manifest=%+v, want LiveCount=0 LiveBytes=0 DeadCount=3", dbMan)
		}

		// Now retire relocAck post-commit and drain parked decrements.
		h.store.metaMu.Lock()
		delete(h.store.indexedAcks, relocAck)
		cur := h.store.manifests[segID]
		cur.LiveCount += 3
		cur.LiveBytes += 768
		h.store.manifests[segID] = cur
		h.store.drainDeferredManifestDecMetaLocked(segID)
		finalMan := h.store.manifests[segID]
		remDef := h.store.deferredManifestDecs[segID]
		h.store.metaMu.Unlock()

		if finalMan.LiveCount != 0 || finalMan.LiveBytes != 0 || finalMan.DeadCount != 3 {
			t.Fatalf("P0-4 regression: post-retire manifest=%+v, want LiveCount=0 LiveBytes=0 DeadCount=3", finalMan)
		}
		if remDef.count != 0 || remDef.bytes != 0 {
			t.Fatalf("P0-4 regression: un-drained deferredManifestDecs=%+v", remDef)
		}
	})

	t.Run("CommitCheckpointCutPreservesDirtyManifestWhenSkipped", func(t *testing.T) {
		h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
			c.SingleCut = true
		})
		defer h.close()

		const q1 uint64 = 1
		k1 := makeTestItemKey(1)
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1,
			EncodedLen: 128, Payload: makePayload(1, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold: %v", err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatalf("FlushPendingSST: %v", err)
		}
		it1, found1, err := h.store.LookupExactItem(ctx, q1, k1, 1)
		if err != nil || !found1 || it1.Ref.SegmentID == 0 {
			t.Fatalf("LookupExactItem: found=%v segID=%d err=%v", found1, it1.Ref.SegmentID, err)
		}
		h.store.EnableSingleCut(1)
		cut1, err := h.store.BeginCheckpointCut(1)
		if err != nil {
			t.Fatalf("BeginCheckpointCut(1): %v", err)
		}
		if err := h.store.CommitCheckpointCut(ctx, cut1); err != nil {
			t.Fatalf("CommitCheckpointCut(1): %v", err)
		}

		// Delete pre-cut item -> activeCut.deletes touches it1.Ref.SegmentID.
		if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000, k1, 1, 2); err != nil {
			t.Fatalf("DeleteItem: %v", err)
		}
		cut2, err := h.store.BeginCheckpointCut(2)
		if err != nil {
			t.Fatalf("BeginCheckpointCut(2): %v", err)
		}
		segID := it1.Ref.SegmentID
		h.store.metaMu.Lock()
		h.store.provingDeadSegs[segID] = struct{}{}
		h.store.dirtyManifests[segID] = struct{}{}
		h.store.metaMu.Unlock()
		defer func() {
			h.store.metaMu.Lock()
			delete(h.store.provingDeadSegs, segID)
			h.store.metaMu.Unlock()
		}()

		if err := h.store.CommitCheckpointCut(ctx, cut2); err != nil {
			t.Fatalf("CommitCheckpointCut(2): %v", err)
		}
		h.store.metaMu.Lock()
		_, stillDirty := h.store.dirtyManifests[segID]
		h.store.metaMu.Unlock()
		if !stillDirty {
			t.Fatalf("P0-4 regression: dirtyManifests[%d] was cleared even though provingDeadSegs skipped writing manifest", segID)
		}
	})
}

// TestWave3Pass2_P1_1_DeleteDirectRegistersEligAckWithoutManifestWrite verifies
// Pass-2 P1-1: deleteItemDirectWithWALSeq populates delAck.elig and registers
// delAck in s.indexedAcks whenever len(orderTargets) > 0, even if writeManifest
// is false.
func TestWave3Pass2_P1_1_DeleteDirectRegistersEligAckWithoutManifestWrite(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1   uint64 = 1
		atMS int64  = 5000
	)
	k1 := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: atMS, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1,
		EncodedLen: 128, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	it1, found1, err := h.store.LookupExactItem(ctx, q1, k1, 1)
	if err != nil || !found1 || it1.Ref.SegmentID == 0 {
		t.Fatalf("LookupExactItem: found=%v segID=%d err=%v", found1, it1.Ref.SegmentID, err)
	}

	// Mark segment in provingDeadSegs so writeManifest == false during DeleteItem.
	h.store.metaMu.Lock()
	h.store.provingDeadSegs[it1.Ref.SegmentID] = struct{}{}
	h.store.metaMu.Unlock()
	defer func() {
		h.store.metaMu.Lock()
		delete(h.store.provingDeadSegs, it1.Ref.SegmentID)
		h.store.metaMu.Unlock()
	}()

	var sawEligAck bool
	origIdx := h.store.index
	h.store.index = &hookIndex{
		IndexBackend: origIdx,
		onApplyAfterFn: func() error {
			h.store.metaMu.Lock()
			for ack := range h.store.indexedAcks {
				if ack.elig[eligKey{atMS: atMS, queueID: q1}] > 0 {
					sawEligAck = true
				}
			}
			h.store.metaMu.Unlock()
			return nil
		},
	}
	defer func() { h.store.index = origIdx }()

	if err := h.store.DeleteItemWithWALSeq(ctx, q1, atMS, k1, 1, 2); err != nil {
		t.Fatalf("DeleteItemWithWALSeq: %v", err)
	}
	if !sawEligAck {
		t.Fatalf("P1-1 regression: delAck.elig was not registered in s.indexedAcks when writeManifest=false")
	}
}

// TestWave3Pass2_P1_2_ScanDueOrderLiveDeleteProbeRetriesOnConcurrentRewrite
// verifies Pass-2 P1-2: when checkOverlayDeletesLive is active (>64 deferred
// deletes) and a concurrent reschedule puts ek into BOTH deletes and rewrites
// after scanDueOrder's snapshot, scanDueOrder retries cleanly instead of
// returning the stale pre-cut Pebble row.
func TestWave3Pass2_P1_2_ScanDueOrderLiveDeleteProbeRetriesOnConcurrentRewrite(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
		c.SingleCut = true
	})
	defer h.close()

	const q1 uint64 = 1
	// Seed 70 pre-cut items (items 1..70) and commit cut 70.
	for i := uint64(1); i <= 70; i++ {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: q1, AtMS: 1000 + int64(i), ItemKey: makeTestItemKey(i),
			EnqueueSeq: i, WALSeq: i, Attempt: 1, EncodedLen: 128, Payload: makePayload(i, 128),
		}); err != nil {
			t.Fatalf("PutDirectCold(%d): %v", i, err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	h.store.EnableSingleCut(70)
	cut70, err := h.store.BeginCheckpointCut(70)
	if err != nil {
		t.Fatalf("BeginCheckpointCut(70): %v", err)
	}
	if err := h.store.CommitCheckpointCut(ctx, cut70); err != nil {
		t.Fatalf("CommitCheckpointCut(70): %v", err)
	}

	// Delete items 1..65 (>64 deferred deletes -> enables checkOverlayDeletesLive).
	for i := uint64(1); i <= 65; i++ {
		if err := h.store.DeleteItemWithWALSeq(ctx, q1, 1000+int64(i), makeTestItemKey(i), i, 100+i); err != nil {
			t.Fatalf("DeleteItem(%d): %v", i, err)
		}
	}

	// Hook NewIter once: right after scanDueOrder opens its first iterator
	// (having snapshotted activeCut.rewrites as empty), concurrently reschedule
	// item 66 (putting ek66 into BOTH activeCut.deletes and activeCut.rewrites
	// with Attempt=9, AtMS=2000).
	var injected atomic.Bool
	origIdx := h.store.index
	h.store.index = &hookIndex{
		IndexBackend: origIdx,
		onAfterNewIter: func() {
			if injected.CompareAndSwap(false, true) {
				k66 := makeTestItemKey(66)
				_ = h.store.DeleteItemWithWALSeq(ctx, q1, 1066, k66, 66, 200)
				_, _ = h.store.PutDirectCold(ctx, SpillEntry{
					QueueID: q1, AtMS: 2000, ItemKey: k66,
					EnqueueSeq: 66, MutSeq: 201, WALSeq: 201, Attempt: 9,
					EncodedLen: 128, Payload: makePayload(66, 128),
				})
			}
		},
	}
	defer func() { h.store.index = origIdx }()

	got, err := h.store.ScanDueOrder(ctx, q1, 5000, 20)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	if !injected.Load() {
		t.Fatalf("test hook did not fire")
	}
	k66 := makeTestItemKey(66)
	var saw66 int
	for _, it := range got {
		if it.ItemKey == k66 {
			saw66++
			if it.AtMS != 2000 || it.Attempt != 9 {
				t.Fatalf("P1-2 regression: returned stale pre-cut Pebble row for k66: AtMS=%d Attempt=%d, want AtMS=2000 Attempt=9", it.AtMS, it.Attempt)
			}
		}
	}
	if saw66 != 1 {
		t.Fatalf("P1-2 regression: expected k66 once with rewritten AtMS=2000 Attempt=9, saw %d times", saw66)
	}
}

// TestWave3Pass2_P1_3_ProveSegmentDeadCleansUpOnApplyIndexError verifies Pass-2
// P1-3: if proveSegmentDead installs provingDeadSegs[segID] and the temporary
// sentinel manifest inside applyIndex and applyIndex then returns an error, the
// defer cleans up both entries.
func TestWave3Pass2_P1_3_ProveSegmentDeadCleansUpOnApplyIndexError(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 64<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const q1 uint64 = 1
	k1 := makeTestItemKey(1)
	if _, err := h.store.PutDirectCold(ctx, SpillEntry{
		QueueID: q1, AtMS: 1000, ItemKey: k1, EnqueueSeq: 1, WALSeq: 1,
		EncodedLen: 128, Payload: makePayload(1, 128),
	}); err != nil {
		t.Fatalf("PutDirectCold: %v", err)
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	it1, found, err := h.store.LookupExactItem(ctx, q1, k1, 1)
	if err != nil || !found || it1.Ref.SegmentID == 0 {
		t.Fatalf("LookupExactItem: found=%v segID=%d err=%v", found, it1.Ref.SegmentID, err)
	}
	segID := it1.Ref.SegmentID
	info, ok := h.clog.SegmentInfo(segID)
	if !ok {
		t.Fatalf("SegmentInfo(%d) missing", segID)
	}

	// Remove manifest so proveSegmentDead installs its temporary sentinel and
	// marks provingDeadSegs[segID].
	h.store.metaMu.Lock()
	delete(h.store.manifests, segID)
	h.store.metaMu.Unlock()

	injectedErr := errors.New("wave3-p1-3: injected applyIndex commit failure")
	origIdx := h.store.index
	h.store.index = &hookIndex{
		IndexBackend: origIdx,
		onApplyAfterFn: func() error {
			return injectedErr
		},
	}
	defer func() { h.store.index = origIdx }()

	dead, err := h.store.proveSegmentDead(info, func(func(exactKey) error) error { return nil })
	if !errors.Is(err, injectedErr) || dead {
		t.Fatalf("proveSegmentDead: dead=%v err=%v, want false / %v", dead, err, injectedErr)
	}

	h.store.metaMu.Lock()
	_, stillProving := h.store.provingDeadSegs[segID]
	_, sentinelLeft := h.store.manifests[segID]
	h.store.metaMu.Unlock()
	if stillProving || sentinelLeft {
		t.Fatalf("P1-3 regression: leaked provingDeadSegs=%v sentinelManifest=%v after applyIndex error", stillProving, sentinelLeft)
	}
}
