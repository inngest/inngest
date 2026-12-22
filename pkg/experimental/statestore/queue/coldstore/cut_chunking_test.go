package coldstore

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// chunkTestBackend wraps IndexBackend to count mutating Apply calls, inject
// deterministic mid-chunk Apply failures, and synchronize concurrent callers
// between chunks.
type chunkTestBackend struct {
	IndexBackend

	mu             sync.Mutex
	applyCalls     int
	writeCalls     int
	failOnCall     int // 1-indexed; 0 = disabled
	failErr        error
	beforeCallHook map[int]func()
}

type countingIndexWriter struct {
	IndexWriter
	mutated bool
}

func (c *countingIndexWriter) Set(key, value []byte) error {
	c.mutated = true
	return c.IndexWriter.Set(key, value)
}

func (c *countingIndexWriter) Delete(key []byte) error {
	c.mutated = true
	return c.IndexWriter.Delete(key)
}

func newChunkTestBackend(inner IndexBackend) *chunkTestBackend {
	return &chunkTestBackend{
		IndexBackend:   inner,
		beforeCallHook: make(map[int]func()),
	}
}

func (b *chunkTestBackend) Apply(fn func(w IndexWriter) error, lsn uint64) error {
	b.mu.Lock()
	b.applyCalls++
	call := b.applyCalls
	shouldFail := b.failOnCall > 0 && call == b.failOnCall
	failErr := b.failErr
	beforeHook := b.beforeCallHook[call]
	b.mu.Unlock()

	if beforeHook != nil {
		beforeHook()
	}

	var cw countingIndexWriter
	err := b.IndexBackend.Apply(func(w IndexWriter) error {
		cw.IndexWriter = w
		if ferr := fn(&cw); ferr != nil {
			return ferr
		}
		if shouldFail {
			return failErr
		}
		return nil
	}, lsn)
	if err == nil && cw.mutated {
		b.mu.Lock()
		b.writeCalls++
		b.mu.Unlock()
	}
	return err
}

func (b *chunkTestBackend) calls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.writeCalls
}

func (b *chunkTestBackend) totalCalls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.applyCalls
}

func (b *chunkTestBackend) resetCalls() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.applyCalls = 0
	b.writeCalls = 0
}

func (b *chunkTestBackend) setFailOnCall(call int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failOnCall = call
	b.failErr = err
}

func (b *chunkTestBackend) setBeforeCallHook(call int, fn func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if fn == nil {
		delete(b.beforeCallHook, call)
	} else {
		b.beforeCallHook[call] = fn
	}
}

// seedColdItems writes count items across SpillBatch + FlushAndSync + FlushPendingSST
// so they land durably in coldlog and Pebble.
func seedColdItems(t *testing.T, ctx context.Context, s *Store, entries []SpillEntry) {
	t.Helper()
	const batchSz = 256
	for i := 0; i < len(entries); i += batchSz {
		end := min(i+batchSz, len(entries))
		if err := s.Spill(ctx, entries[i:end]...); err != nil {
			t.Fatalf("Spill[%d:%d]: %v", i, end, err)
		}
	}
	if err := s.FlushAndSync(ctx); err != nil {
		t.Fatalf("FlushAndSync: %v", err)
	}
	if _, err := s.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if err := s.FlushIndex(ctx); err != nil {
		t.Fatalf("FlushIndex: %v", err)
	}
}

func TestCutChunking_FastPathSingleApplySmallCuts(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
		q2 uint64 = 2
	)
	gSmall := makeTestGroupID(0x1001)
	gLarge := makeTestGroupID(0x1002)

	// 1. Seed 100 items for small delete test + 100 items for small group-cancel test.
	var entries []SpillEntry
	seq := uint64(1)
	for i := 0; i < 100; i++ {
		entries = append(entries, SpillEntry{
			QueueID:    q1,
			AtMS:       1000 + int64(i),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			Payload:    makePayload(seq, 128),
		})
		seq++
	}
	for i := 0; i < 100; i++ {
		entries = append(entries, SpillEntry{
			QueueID:    q2,
			AtMS:       2000 + int64(i),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    gSmall,
			Payload:    makePayload(seq, 128),
		})
		seq++
	}
	seedColdItems(t, ctx, h.store, entries)

	h.store.EnableSingleCut(seq - 1)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: seq - 1, CutGen: 1}); err != nil {
		t.Fatalf("initial CommitCheckpointCut: %v", err)
	}

	wrapped := newChunkTestBackend(h.store.index)
	h.store.index = wrapped

	// 2. Small cut with 100 deletes -> MUST execute in ONE single Apply call!
	for i := 0; i < 100; i++ {
		e := entries[i]
		if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
			t.Fatalf("DeleteItemWithWALSeq(%d): %v", i, err)
		}
		seq++
	}
	cutSmallDel := mustBeginCut(t, h.store, seq)
	wrapped.resetCalls()
	if err := h.store.CommitCheckpointCut(ctx, cutSmallDel); err != nil {
		t.Fatalf("CommitCheckpointCut(small deletes): %v", err)
	}
	if got := wrapped.calls(); got != 1 {
		t.Fatalf("small delete cut Apply calls = %d, want 1", got)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "after-small-deletes")

	// 3. Small cut with 100-row GroupCancel -> MUST execute in ONE single Apply call!
	if err := h.store.CancelGroup(ctx, 0, gSmall, seq); err != nil {
		t.Fatalf("CancelGroup(gSmall): %v", err)
	}
	seq++
	cutSmallGrp := mustBeginCut(t, h.store, seq)
	wrapped.resetCalls()
	if err := h.store.CommitCheckpointCut(ctx, cutSmallGrp); err != nil {
		t.Fatalf("CommitCheckpointCut(small group cancel): %v", err)
	}
	if got := wrapped.calls(); got != 1 {
		t.Fatalf("small group cancel cut Apply calls = %d, want 1", got)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "after-small-group-cancel")

	// 4. Large cut with 2,000 deletes -> MUST chunk into 4 Apply calls (3x512 + 1x464).
	largeDelEntries := make([]SpillEntry, 0, 2000)
	for i := 0; i < 2000; i++ {
		largeDelEntries = append(largeDelEntries, SpillEntry{
			QueueID:    q1,
			AtMS:       3000 + int64(i%50),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			Payload:    makePayload(seq, 128),
		})
		seq++
	}
	seedColdItems(t, ctx, h.store, largeDelEntries)
	cutSeedDel := mustBeginCut(t, h.store, seq)
	if err := h.store.CommitCheckpointCut(ctx, cutSeedDel); err != nil {
		t.Fatalf("CommitCheckpointCut(seed large deletes): %v", err)
	}
	for _, e := range largeDelEntries {
		if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
			t.Fatalf("DeleteItemWithWALSeq(large): %v", err)
		}
		seq++
	}
	cutLargeDel := mustBeginCut(t, h.store, seq)
	wrapped.resetCalls()
	if err := h.store.CommitCheckpointCut(ctx, cutLargeDel); err != nil {
		t.Fatalf("CommitCheckpointCut(large deletes): %v", err)
	}
	if got := wrapped.calls(); got != 4 {
		t.Fatalf("large delete cut (2000) Apply calls = %d, want 4", got)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "after-large-deletes")

	// 5. Large cut with 2,000 GroupCancel rows -> MUST chunk into 5 Apply calls (4 Phase-2 + 1 Phase-3).
	largeGrpEntries := make([]SpillEntry, 0, 2000)
	for i := 0; i < 2000; i++ {
		largeGrpEntries = append(largeGrpEntries, SpillEntry{
			QueueID:    q2,
			AtMS:       4000 + int64(i%50),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    gLarge,
			Payload:    makePayload(seq, 128),
		})
		seq++
	}
	seedColdItems(t, ctx, h.store, largeGrpEntries)
	cutSeedGrp := mustBeginCut(t, h.store, seq)
	if err := h.store.CommitCheckpointCut(ctx, cutSeedGrp); err != nil {
		t.Fatalf("CommitCheckpointCut(seed large group): %v", err)
	}
	if err := h.store.CancelGroup(ctx, 0, gLarge, seq); err != nil {
		t.Fatalf("CancelGroup(gLarge): %v", err)
	}
	seq++
	cutLargeGrp := mustBeginCut(t, h.store, seq)
	wrapped.resetCalls()
	if err := h.store.CommitCheckpointCut(ctx, cutLargeGrp); err != nil {
		t.Fatalf("CommitCheckpointCut(large group cancel): %v", err)
	}
	if got := wrapped.calls(); got != 5 {
		t.Fatalf("large group cancel cut (2000) Apply calls = %d, want 5", got)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "after-large-group-cancel")
}

func TestCutChunking_MidChunkFailureAndLiveRetry(t *testing.T) {
	errInjected := errors.New("injected mid-chunk Apply failure")

	t.Run("Deletes", func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		const (
			q1           uint64 = 1
			q2           uint64 = 2
			delCount            = 2100
			survCount           = 100
			rewriteCount        = 20
		)
		var (
			entries     []SpillEntry
			toDelete    []SpillEntry
			toRewrite   []SpillEntry
			seq         uint64 = 1
		)
		for i := 0; i < delCount; i++ {
			qID := q1
			if i%2 == 1 {
				qID = q2
			}
			e := SpillEntry{
				QueueID:    qID,
				AtMS:       1000 + int64(i%40),
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				Payload:    makePayload(seq, 192),
			}
			entries = append(entries, e)
			toDelete = append(toDelete, e)
			if i < rewriteCount {
				toRewrite = append(toRewrite, e)
			}
			seq++
		}
		for i := 0; i < survCount; i++ {
			entries = append(entries, SpillEntry{
				QueueID:    q1,
				AtMS:       5000 + int64(i%10),
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				Payload:    makePayload(seq, 192),
			})
			seq++
		}
		seedColdItems(t, ctx, h.store, entries)
		baseCutSeq := seq - 1
		h.store.EnableSingleCut(baseCutSeq)
		if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: baseCutSeq, CutGen: 1}); err != nil {
			t.Fatalf("initial CommitCheckpointCut: %v", err)
		}

		// Defer 2,100 deletes + 20 reschedules (delete oldAtMS + rewrite newAtMS for same exactKey).
		for _, e := range toDelete {
			if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
				t.Fatalf("DeleteItemWithWALSeq: %v", err)
			}
			seq++
		}
		for _, e := range toRewrite {
			rw := e
			rw.AtMS = 9000 + int64(e.EnqueueSeq%10)
			rw.WALSeq = seq
			rw.Payload = makePayload(seq, 256)
			if _, err := h.store.PutDirectCold(ctx, rw); err != nil {
				t.Fatalf("PutDirectCold(rewrite): %v", err)
			}
			seq++
		}

		cut := mustBeginCut(t, h.store, seq)
		if len(cut.Deletes) != delCount || len(cut.Rewrites) != rewriteCount {
			t.Fatalf("cut sizes: deletes=%d rewrites=%d, want %d/%d", len(cut.Deletes), len(cut.Rewrites), delCount, rewriteCount)
		}

		// Fail on Apply Call #3 (after Chunks 1 & 2 committed 1,024 deletes to Pebble!).
		wrapped := newChunkTestBackend(h.store.index)
		wrapped.setFailOnCall(3, errInjected)
		h.store.index = wrapped

		err := h.store.CommitCheckpointCut(ctx, cut)
		if !errors.Is(err, errInjected) {
			t.Fatalf("CommitCheckpointCut mid-chunk failure: got %v, want %v", err, errInjected)
		}

		// Verify mid-cut state: AppliedCutSeq unchanged, inFlightCut still pinned with
		// exact remaining deletes (2100 - 1024 = 1076), and 4-family Pebble bijection exact!
		if got := h.store.AppliedCutSeq(); got != baseCutSeq {
			t.Fatalf("AppliedCutSeq after mid-chunk failure = %d, want %d", got, baseCutSeq)
		}
		if !h.store.HasInFlightCut() {
			t.Fatalf("HasInFlightCut() = false after mid-chunk failure, want true")
		}
		pendingCut, ok := h.store.InFlightCut()
		if !ok {
			t.Fatalf("InFlightCut() returned ok=false after mid-chunk failure")
		}
		wantRemDeletes := delCount - 2*cutApplyChunkSize
		if len(pendingCut.Deletes) != wantRemDeletes {
			t.Fatalf("InFlightCut remaining deletes = %d, want %d", len(pendingCut.Deletes), wantRemDeletes)
		}
		if len(pendingCut.Rewrites) != rewriteCount {
			t.Fatalf("InFlightCut rewrites = %d, want %d", len(pendingCut.Rewrites), rewriteCount)
		}
		assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "deletes-mid-chunk-interrupted")

		// Verify logical reads in interrupted mid-cut state see ONLY survivors + rewrites!
		itemsQ1, err := h.store.ScanDueOrder(ctx, q1, 100000, 5000)
		if err != nil {
			t.Fatalf("ScanDueOrder(q1) mid-cut: %v", err)
		}
		itemsQ2, err := h.store.ScanDueOrder(ctx, q2, 100000, 5000)
		if err != nil {
			t.Fatalf("ScanDueOrder(q2) mid-cut: %v", err)
		}
		if len(itemsQ1)+len(itemsQ2) != survCount+rewriteCount {
			t.Fatalf("mid-cut visible items = %d (q1=%d q2=%d), want %d", len(itemsQ1)+len(itemsQ2), len(itemsQ1), len(itemsQ2), survCount+rewriteCount)
		}

		// Clear fault and live-retry with InFlightCut() snapshot!
		wrapped.setFailOnCall(0, nil)
		if err := h.store.CommitCheckpointCut(ctx, pendingCut); err != nil {
			t.Fatalf("live retry CommitCheckpointCut: %v", err)
		}
		if got := h.store.AppliedCutSeq(); got != cut.CutSeq {
			t.Fatalf("AppliedCutSeq after retry = %d, want %d", got, cut.CutSeq)
		}
		if h.store.HasInFlightCut() {
			t.Fatalf("HasInFlightCut() = true after retry commit")
		}
		assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "deletes-after-live-retry")

		itemsQ1, err = h.store.ScanDueOrder(ctx, q1, 100000, 5000)
		if err != nil {
			t.Fatalf("ScanDueOrder(q1) post-retry: %v", err)
		}
		itemsQ2, err = h.store.ScanDueOrder(ctx, q2, 100000, 5000)
		if err != nil {
			t.Fatalf("ScanDueOrder(q2) post-retry: %v", err)
		}
		if len(itemsQ1)+len(itemsQ2) != survCount+rewriteCount {
			t.Fatalf("post-retry visible items = %d, want %d", len(itemsQ1)+len(itemsQ2), survCount+rewriteCount)
		}
	})

	t.Run("GroupCancels", func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		const (
			q1          uint64 = 1
			cancelCount        = 2100
			survCount          = 100
		)
		gCancel := makeTestGroupID(0x2001)
		gSurv := makeTestGroupID(0x2002)

		var entries []SpillEntry
		seq := uint64(1)
		for i := 0; i < cancelCount; i++ {
			entries = append(entries, SpillEntry{
				QueueID:    q1,
				AtMS:       1000 + int64(i%30),
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				GroupID:    gCancel,
				Payload:    makePayload(seq, 192),
			})
			seq++
		}
		for i := 0; i < survCount; i++ {
			entries = append(entries, SpillEntry{
				QueueID:    q1,
				AtMS:       2000 + int64(i%10),
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				GroupID:    gSurv,
				Payload:    makePayload(seq, 192),
			})
			seq++
		}
		seedColdItems(t, ctx, h.store, entries)
		baseCutSeq := seq - 1
		h.store.EnableSingleCut(baseCutSeq)
		if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: baseCutSeq, CutGen: 1}); err != nil {
			t.Fatalf("initial CommitCheckpointCut: %v", err)
		}

		if err := h.store.CancelGroup(ctx, 0, gCancel, seq); err != nil {
			t.Fatalf("CancelGroup: %v", err)
		}
		seq++
		cut := mustBeginCut(t, h.store, seq)

		wrapped := newChunkTestBackend(h.store.index)
		wrapped.setFailOnCall(3, errInjected)
		h.store.index = wrapped

		err := h.store.CommitCheckpointCut(ctx, cut)
		if !errors.Is(err, errInjected) {
			t.Fatalf("CommitCheckpointCut(GroupCancel) mid-chunk failure: got %v, want %v", err, errInjected)
		}
		if got := h.store.AppliedCutSeq(); got != baseCutSeq {
			t.Fatalf("AppliedCutSeq after GroupCancel mid-chunk failure = %d, want %d", got, baseCutSeq)
		}
		if !h.store.HasInFlightCut() {
			t.Fatalf("HasInFlightCut() = false after GroupCancel mid-chunk failure")
		}
		assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "group-cancel-mid-chunk-interrupted")

		// Verify readers still see ONLY the 100 gSurv items (zero flicker!).
		visible, err := h.store.ScanDueOrder(ctx, q1, 100000, 5000)
		if err != nil {
			t.Fatalf("ScanDueOrder mid-chunk: %v", err)
		}
		if len(visible) != survCount {
			t.Fatalf("mid-chunk visible items = %d, want %d", len(visible), survCount)
		}

		// Live retry with InFlightCut() completes cleanly.
		pendingCut, ok := h.store.InFlightCut()
		if !ok {
			t.Fatalf("InFlightCut() ok=false")
		}
		wrapped.setFailOnCall(0, nil)
		if err := h.store.CommitCheckpointCut(ctx, pendingCut); err != nil {
			t.Fatalf("live retry CommitCheckpointCut(GroupCancel): %v", err)
		}
		if got := h.store.AppliedCutSeq(); got != cut.CutSeq {
			t.Fatalf("AppliedCutSeq after retry = %d, want %d", got, cut.CutSeq)
		}
		if h.store.HasInFlightCut() {
			t.Fatalf("HasInFlightCut() = true after retry")
		}
		assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "group-cancel-after-live-retry")

		if n78 := countFamilyKeys(t, h.store, FamilyGroup); n78 != survCount {
			t.Fatalf("raw 0x78 count = %d, want %d", n78, survCount)
		}
	})
}

func TestCutChunking_MidChunkCrashReopenIdempotentRecovery(t *testing.T) {
	errCrashAfterChunk2 := errors.New("simulated crash on chunk 3")

	for _, mode := range []string{"Deletes", "GroupCancels"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
			})
			defer h.close()

			const (
				q1          uint64 = 1
				targetCount        = 2200
				survCount          = 50
			)
			gCancel := makeTestGroupID(0x3001)
			gSurv := makeTestGroupID(0x3002)

			var (
				entries []SpillEntry
				targets []SpillEntry
				seq     uint64 = 1
			)
			for i := 0; i < targetCount; i++ {
				e := SpillEntry{
					QueueID:    q1,
					AtMS:       1000 + int64(i%25),
					ItemKey:    makeTestItemKey(seq),
					EnqueueSeq: seq,
					WALSeq:     seq,
					GroupID:    gCancel,
					Payload:    makePayload(seq, 192),
				}
				entries = append(entries, e)
				targets = append(targets, e)
				seq++
			}
			for i := 0; i < survCount; i++ {
				entries = append(entries, SpillEntry{
					QueueID:    q1,
					AtMS:       3000 + int64(i%10),
					ItemKey:    makeTestItemKey(seq),
					EnqueueSeq: seq,
					WALSeq:     seq,
					GroupID:    gSurv,
					Payload:    makePayload(seq, 192),
				})
				seq++
			}
			seedColdItems(t, ctx, h.store, entries)
			baseCutSeq := seq - 1
			h.store.EnableSingleCut(baseCutSeq)
			if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: baseCutSeq, CutGen: 1}); err != nil {
				t.Fatalf("initial CommitCheckpointCut: %v", err)
			}

			if mode == "Deletes" {
				for _, e := range targets {
					if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
						t.Fatalf("DeleteItemWithWALSeq: %v", err)
					}
					seq++
				}
			} else {
				if err := h.store.CancelGroup(ctx, 0, gCancel, seq); err != nil {
					t.Fatalf("CancelGroup: %v", err)
				}
				seq++
			}
			fullOriginalCut := mustBeginCut(t, h.store, seq)

			// Commit Chunks 1 & 2 to Pebble, then simulate crash before Chunk 3 & Phase 3!
			wrapped := newChunkTestBackend(h.store.index)
			wrapped.setFailOnCall(3, errCrashAfterChunk2)
			h.store.index = wrapped

			if err := h.store.CommitCheckpointCut(ctx, fullOriginalCut); !errors.Is(err, errCrashAfterChunk2) {
				t.Fatalf("expected crash error on chunk 3, got %v", err)
			}
			// Persist Chunks 1 & 2 into Pebble SSTs so they survive reopen while AppliedCutSeq is still baseCutSeq.
			if err := h.store.FlushIndex(ctx); err != nil {
				t.Fatalf("FlushIndex before reopen: %v", err)
			}
			if err := h.store.Close(); err != nil {
				t.Fatalf("store.Close: %v", err)
			}
			h.store = nil
			if err := h.clog.Close(); err != nil {
				t.Fatalf("clog.Close: %v", err)
			}
			h.clog = nil

			// Reopen coldlog + coldstore on the SAME Pebble partition (Chunks 1 & 2 persisted, AppliedCutSeq == baseCutSeq).
			clog2, err := coldlog.Open(coldlog.Config{
				FS:                 h.fs,
				Clock:              h.clk,
				IOPool:             h.ioPool,
				ReadPool:           h.readPool,
				PartitionID:        1,
				Epoch:              1,
				SegmentTargetBytes: 256 << 10,
				FlushThreshold:     64 << 10,
			})
			if err != nil {
				t.Fatalf("reopen coldlog: %v", err)
			}
			h.clog = clog2

			store2, err := Open(Config{
				ColdLog:             h.clog,
				Pebble:              h.pebPart,
				Clock:               h.clk,
				DisableAutoSSTFlush: true,
				SingleCut:           true,
			})
			if err != nil {
				t.Fatalf("reopen coldstore: %v", err)
			}
			h.store = store2
			if got := h.store.AppliedCutSeq(); got != baseCutSeq {
				t.Fatalf("reopened AppliedCutSeq = %d, want %d", got, baseCutSeq)
			}
			assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, mode+"-reopened-pre-recovery-commit")

			// Recovery re-runs CommitCheckpointCut with the FULL original cut from checkpoint.bin!
			h.store.EnableSingleCut(fullOriginalCut.CutSeq)
			if err := h.store.CommitCheckpointCut(ctx, fullOriginalCut); err != nil {
				t.Fatalf("recovery CommitCheckpointCut(fullOriginalCut): %v", err)
			}
			if got := h.store.AppliedCutSeq(); got != fullOriginalCut.CutSeq {
				t.Fatalf("post-recovery AppliedCutSeq = %d, want %d", got, fullOriginalCut.CutSeq)
			}
			assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, mode+"-post-recovery-commit")

			// Second idempotent CommitCheckpointCut(fullOriginalCut) is a clean no-op.
			if err := h.store.CommitCheckpointCut(ctx, fullOriginalCut); err != nil {
				t.Fatalf("idempotent second CommitCheckpointCut: %v", err)
			}
			if n7B := countFamilyKeys(t, h.store, FamilyExactItem); n7B != survCount {
				t.Fatalf("post-recovery 0x7B count = %d, want %d", n7B, survCount)
			}
			visible, err := h.store.ScanDueOrder(ctx, q1, 100000, 5000)
			if err != nil {
				t.Fatalf("ScanDueOrder post-recovery: %v", err)
			}
			if len(visible) != survCount {
				t.Fatalf("post-recovery visible = %d, want %d", len(visible), survCount)
			}
		})
	}
}

func TestCutChunking_ConcurrentPostCutAckInterleavesDuringLargeCut(t *testing.T) {
	for _, mode := range []string{"Deletes_5000", "GroupCancels_5000"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, true, 512<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
			})
			defer h.close()

			const (
				qPre        uint64 = 1
				qPost       uint64 = 2
				preCount           = 5000
				postCount          = 60
				postSurvive        = 10
			)
			gCancel := makeTestGroupID(0x4001)

			// 1. Seed 5,000 pre-cut cold items.
			preEntries := make([]SpillEntry, 0, preCount)
			seq := uint64(1)
			for i := 0; i < preCount; i++ {
				preEntries = append(preEntries, SpillEntry{
					QueueID:    qPre,
					AtMS:       1000 + int64(i%100),
					ItemKey:    makeTestItemKey(seq),
					EnqueueSeq: seq,
					WALSeq:     seq,
					GroupID:    gCancel,
					Payload:    makePayload(seq, 128),
				})
				seq++
			}
			seedColdItems(t, ctx, h.store, preEntries)
			baseCutSeq := seq - 1
			h.store.EnableSingleCut(baseCutSeq)
			if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: baseCutSeq, CutGen: 1}); err != nil {
				t.Fatalf("initial CommitCheckpointCut: %v", err)
			}

			// 2. Stage 5,000 deferred deletes OR 5,000-row CancelGroup into activeCut,
			// then BeginCheckpointCut at cutSeq.
			if mode == "Deletes_5000" {
				for _, e := range preEntries {
					if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
						t.Fatalf("DeleteItemWithWALSeq(pre): %v", err)
					}
					seq++
				}
			} else {
				if err := h.store.CancelGroup(ctx, 0, gCancel, seq); err != nil {
					t.Fatalf("CancelGroup: %v", err)
				}
				seq++
			}
			cut := mustBeginCut(t, h.store, seq)
			seq++

			// 3. Seed 60 post-cut (EnqueueSeq > cut.CutSeq) cold items directly into Pebble
			// so DeleteItemWithWALSeq hits deleteItemDirectWithWALSeq -> s.applyIndex!
			postEntries := make([]SpillEntry, 0, postCount)
			for i := 0; i < postCount; i++ {
				postEntries = append(postEntries, SpillEntry{
					QueueID:    qPost,
					AtMS:       2000 + int64(i),
					ItemKey:    makeTestItemKey(seq),
					EnqueueSeq: seq,
					WALSeq:     seq,
					Payload:    makePayload(seq, 128),
				})
				seq++
			}
			seedColdItems(t, ctx, h.store, postEntries)

			// 4. Prove DETERMINISTICALLY that a post-cut DeleteItemWithWALSeq AND
			// concurrent readers complete STRICTLY WHILE CommitCheckpointCut is in progress!
			chunk2Released := make(chan struct{})
			interleavedDone := make(chan struct{})
			var cutFinished atomic.Bool

			wrapped := newChunkTestBackend(h.store.index)
			wrapped.setBeforeCallHook(3, func() {
				// Chunks 1 & 2 of CommitCheckpointCut have BOTH released applyMu AND
				// completed their post-commit metaMu updates (closing cutApplyDone).
				// Pause right before Chunk 3 enters Apply and let concurrent post-cut
				// DeleteItemWithWALSeq + ScanDueOrder + ScanDueEligibility complete!
				// If CommitCheckpointCut held applyMu across chunks, Call #3 would
				// never be reached or concurrent ops would immediately deadlock.
				close(chunk2Released)
				select {
				case <-interleavedDone:
				case <-time.After(10 * time.Second):
					panic("timed out waiting for interleaved post-cut DeleteItemWithWALSeq between chunks")
				}
			})
			h.store.index = wrapped

			commitErrCh := make(chan error, 1)
			go func() {
				err := h.store.CommitCheckpointCut(ctx, cut)
				cutFinished.Store(true)
				commitErrCh <- err
			}()

			// Wait until Chunk 2 of CommitCheckpointCut has released applyMu.
			select {
			case <-chunk2Released:
			case err := <-commitErrCh:
				t.Fatalf("CommitCheckpointCut exited before Chunk 2 hook: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for CommitCheckpointCut Chunk 2")
			}

			if cutFinished.Load() {
				t.Fatalf("CommitCheckpointCut already finished before interleaved post-cut ack ran")
			}

			// Execute 10 post-cut direct deletes while CommitCheckpointCut is paused mid-cut!
			for i := 0; i < 10; i++ {
				e := postEntries[i]
				if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
					close(interleavedDone)
					t.Fatalf("interleaved post-cut DeleteItemWithWALSeq(%d): %v", i, err)
				}
				seq++
			}
			// Also verify concurrent ScanDueOrder + ScanDueEligibility succeed immediately mid-cut!
			midPostItems, err := h.store.ScanDueOrder(ctx, qPost, 100000, 1000)
			if err != nil {
				close(interleavedDone)
				t.Fatalf("interleaved ScanDueOrder(qPost): %v", err)
			}
			if len(midPostItems) != postCount-10 {
				close(interleavedDone)
				t.Fatalf("interleaved ScanDueOrder(qPost) = %d, want %d", len(midPostItems), postCount-10)
			}
			if _, err := h.store.ScanDueEligibility(ctx, 100000, 1000); err != nil {
				close(interleavedDone)
				t.Fatalf("interleaved ScanDueEligibility: %v", err)
			}

			// Release CommitCheckpointCut and race the remaining 40 post-cut deletes + readers under -race!
			close(interleavedDone)

			var wg sync.WaitGroup
			errCh := make(chan error, 3)

			// Goroutine A: remaining 40 post-cut DeleteItemWithWALSeq calls racing with Chunks 3..10.
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 10; i < postCount-postSurvive; i++ {
					e := postEntries[i]
					if derr := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq+uint64(i)); derr != nil {
						errCh <- derr
						return
					}
				}
			}()

			// Goroutine B: concurrent readers hammering ScanDueOrder + ScanDueEligibility during remaining chunks.
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 30; i++ {
					preVisible, serr := h.store.ScanDueOrder(ctx, qPre, 100000, 100)
					if serr != nil {
						errCh <- serr
						return
					}
					if len(preVisible) != 0 {
						errCh <- errors.New("saw resurrected pre-cut item during concurrent chunked commit")
						return
					}
					if _, eerr := h.store.ScanDueEligibility(ctx, 100000, 100); eerr != nil {
						errCh <- eerr
						return
					}
				}
			}()

			if err := <-commitErrCh; err != nil {
				t.Fatalf("CommitCheckpointCut(5000): %v", err)
			}
			wg.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("concurrent goroutine error: %v", err)
			}

			// Assert exact final state: 0 pre-cut items, exact 10 surviving post-cut items,
			// and 100% raw 4-family bijection + accounting!
			assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, mode+"-final")
			if n7B := countFamilyKeys(t, h.store, FamilyExactItem); n7B != postSurvive {
				t.Fatalf("final 0x7B count = %d, want %d", n7B, postSurvive)
			}
			finalPost, err := h.store.ScanDueOrder(ctx, qPost, 100000, 1000)
			if err != nil {
				t.Fatalf("final ScanDueOrder(qPost): %v", err)
			}
			if len(finalPost) != postSurvive {
				t.Fatalf("final qPost count = %d, want %d", len(finalPost), postSurvive)
			}
		})
	}
}

func TestCutChunking_GroupCancelWithInterspersedFinalizePostCancelAndCollidingRewrites(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1 uint64 = 1
		q2 uint64 = 2
	)
	g1 := makeTestGroupID(0x5001)

	// Build 1,800 0x78 rows in g1:
	// - First 600 items (seq 1..600) are ItemFlagFinalize (strictly > cutApplyChunkSize so
	//   Chunk 1 scans 512 Finalize rows with ZERO deletes and must advance cursor cleanly!).
	// - Next 600 items (seq 601..1200) are normal items <= cancelSeq (MUST be deleted!).
	//   Interleave extra Finalize items inside 601..1200 too.
	// - Next 600 items (seq 1201..1800) have enqSeq > cancelSeq (MUST survive!).
	var (
		entries          []SpillEntry
		normalPreCancel  []SpillEntry
		finalizeEntries  []SpillEntry
		postCancelEntry  []SpillEntry
		seq              uint64 = 1
	)

	// 550 contiguous Finalize items (ordered keys with low hi so they sort FIRST in 0x78!).
	for i := 0; i < 550; i++ {
		e := SpillEntry{
			QueueID:    q1,
			AtMS:       1000 + int64(i%20),
			ItemKey:    makeOrderedItemKey(0, seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			Flags:      queue.ItemFlagFinalize,
			GroupID:    g1,
			Payload:    makePayload(seq, 128),
		}
		entries = append(entries, e)
		finalizeEntries = append(finalizeEntries, e)
		seq++
	}
	// 600 normal pre-cancel items + 50 interspersed Finalize items across q1 and q2.
	for i := 0; i < 650; i++ {
		qID := q1
		if i%3 == 0 {
			qID = q2
		}
		isFin := i%13 == 0 // 50 finalize items interspersed
		var flags uint16
		if isFin {
			flags = queue.ItemFlagFinalize
		}
		e := SpillEntry{
			QueueID:    qID,
			AtMS:       2000 + int64(i%30),
			ItemKey:    makeOrderedItemKey(1, seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			Flags:      flags,
			GroupID:    g1,
			Payload:    makePayload(seq, 128),
		}
		entries = append(entries, e)
		if isFin {
			finalizeEntries = append(finalizeEntries, e)
		} else {
			normalPreCancel = append(normalPreCancel, e)
		}
		seq++
	}
	cancelSeq := seq - 1

	// 600 post-cancel items (EnqueueSeq > cancelSeq) in the SAME group g1!
	for i := 0; i < 600; i++ {
		e := SpillEntry{
			QueueID:    q2,
			AtMS:       3000 + int64(i%20),
			ItemKey:    makeOrderedItemKey(2, seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    g1,
			Payload:    makePayload(seq, 128),
		}
		entries = append(entries, e)
		postCancelEntry = append(postCancelEntry, e)
		seq++
	}

	seedColdItems(t, ctx, h.store, entries)
	baseCutSeq := seq - 1
	h.store.EnableSingleCut(baseCutSeq)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: baseCutSeq, CutGen: 1}); err != nil {
		t.Fatalf("initial CommitCheckpointCut: %v", err)
	}

	// Issue CancelGroup(g1, cancelSeq).
	if err := h.store.CancelGroup(ctx, 0, g1, cancelSeq); err != nil {
		t.Fatalf("CancelGroup(g1): %v", err)
	}

	// Add 10 colliding rewrites at the EXACT SAME (QueueID, AtMS, ItemKey) as 10
	// canceled pre-cancel items, with higher EnqueueSeq > cancelSeq!
	const collidingRewrites = 10
	for i := 0; i < collidingRewrites; i++ {
		orig := normalPreCancel[i]
		rw := SpillEntry{
			QueueID:    orig.QueueID,
			AtMS:       orig.AtMS, // exact same AtMS + ItemKey + QueueID!
			ItemKey:    orig.ItemKey,
			EnqueueSeq: seq, // > cancelSeq -> must survive in g1!
			WALSeq:     seq,
			GroupID:    g1,
			Payload:    makePayload(seq, 200),
		}
		if _, err := h.store.PutDirectCold(ctx, rw); err != nil {
			t.Fatalf("PutDirectCold(colliding rewrite %d): %v", i, err)
		}
		seq++
	}

	// Also reschedule one Finalize item to a new AtMS (tests Finalize rewrite alongside chunked GroupCancel).
	finRW := finalizeEntries[0]
	if err := h.store.DeleteItemWithWALSeq(ctx, finRW.QueueID, finRW.AtMS, finRW.ItemKey, finRW.EnqueueSeq, seq); err != nil {
		t.Fatalf("DeleteItemWithWALSeq(finalize rewrite): %v", err)
	}
	seq++
	finRW.AtMS = 9999
	finRW.WALSeq = seq
	finRW.Payload = makePayload(seq, 200)
	if _, err := h.store.PutDirectCold(ctx, finRW); err != nil {
		t.Fatalf("PutDirectCold(finalize rewrite): %v", err)
	}
	seq++

	cut := mustBeginCut(t, h.store, seq)
	wrapped := newChunkTestBackend(h.store.index)
	h.store.index = wrapped

	if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
		t.Fatalf("CommitCheckpointCut(mixed finalize + post-cancel + collisions): %v", err)
	}
	// Must have executed >= 4 Phase-2 chunks (1800 / 512 = 4 chunks, including 0-delete
	// Finalize/post-cancel chunks!) + 1 Phase-3 batch = >= 5 Apply calls!
	if got := wrapped.totalCalls(); got < 5 {
		t.Fatalf("expected >= 5 chunked Apply calls for 1800 0x78 rows, got %d", got)
	}

	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "after-mixed-group-cancel")

	wantSurvivors := len(finalizeEntries) + len(postCancelEntry) + collidingRewrites
	if n7B := countFamilyKeys(t, h.store, FamilyExactItem); n7B != wantSurvivors {
		t.Fatalf("raw 0x7B count = %d, want %d (finalize=%d postCancel=%d collidingRW=%d)",
			n7B, wantSurvivors, len(finalizeEntries), len(postCancelEntry), collidingRewrites)
	}
	if n78 := countFamilyKeys(t, h.store, FamilyGroup); n78 != wantSurvivors {
		t.Fatalf("raw 0x78 count = %d, want %d", n78, wantSurvivors)
	}

	// Verify rescheduled Finalize item is at new AtMS=9999 and old AtMS is gone!
	gotFin, found, err := h.store.LookupExactItem(ctx, finRW.QueueID, finRW.ItemKey, finRW.EnqueueSeq)
	if err != nil || !found || gotFin.AtMS != 9999 {
		t.Fatalf("LookupExactItem(rescheduled finalize): found=%v item=%+v err=%v", found, gotFin, err)
	}

	// Verify none of the normalPreCancel rows survived under their old EnqueueSeq.
	for i, orig := range normalPreCancel {
		if _, exists := mustRawExactExists(t, h.store.index, orig.QueueID, orig.ItemKey, orig.EnqueueSeq); exists {
			t.Fatalf("canceled normal item %d (seq=%d) survived in 0x7B!", i, orig.EnqueueSeq)
		}
	}

	// Drain ALL remaining survivors, commit final cut, run GC, and assert zero raw keys!
	allQ1, err := h.store.ScanDueOrder(ctx, q1, 100000, 5000)
	if err != nil {
		t.Fatalf("ScanDueOrder(q1): %v", err)
	}
	allQ2, err := h.store.ScanDueOrder(ctx, q2, 100000, 5000)
	if err != nil {
		t.Fatalf("ScanDueOrder(q2): %v", err)
	}
	if len(allQ1)+len(allQ2) != wantSurvivors {
		t.Fatalf("visible survivors = %d, want %d", len(allQ1)+len(allQ2), wantSurvivors)
	}
	for _, it := range append(allQ1, allQ2...) {
		if err := h.store.DeleteItemWithWALSeq(ctx, it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq, seq); err != nil {
			t.Fatalf("drain DeleteItemWithWALSeq: %v", err)
		}
		seq++
	}
	drainCut := mustBeginCut(t, h.store, seq)
	if err := h.store.CommitCheckpointCut(ctx, drainCut); err != nil {
		t.Fatalf("drain CommitCheckpointCut: %v", err)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "after-full-drain")
	for _, fam := range []byte{FamilyGroup, FamilyOrder, FamilyEligibility, FamilyExactItem} {
		if n := countFamilyKeys(t, h.store, fam); n != 0 {
			t.Fatalf("post-drain family 0x%02x still has %d keys, want 0", fam, n)
		}
	}
}

// TestCutChunking_BeginSnapshotRace verifies that BeginCheckpointCut's off-lock
// frozen.snapshot(...) synchronizes cleanly via snapDone against concurrent
// InFlightCut()+CommitCheckpointCut and DeleteDirectForRestore under -race.
func TestCutChunking_BeginSnapshotRace(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1        uint64 = 1
		itemCount        = 1200
	)
	var entries []SpillEntry
	seq := uint64(1)
	for i := 0; i < itemCount; i++ {
		entries = append(entries, SpillEntry{
			QueueID:    q1,
			AtMS:       1000 + int64(i%20),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    makeTestGroupID(seq%5 + 1),
			Payload:    makePayload(seq, 128),
		})
		seq++
	}
	seedColdItems(t, ctx, h.store, entries)
	baseCutSeq := seq - 1
	h.store.EnableSingleCut(baseCutSeq)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: baseCutSeq, CutGen: 1}); err != nil {
		t.Fatalf("initial CommitCheckpointCut: %v", err)
	}

	for _, e := range entries {
		if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
			t.Fatalf("DeleteItemWithWALSeq: %v", err)
		}
		seq++
	}

	var (
		wg       sync.WaitGroup
		beginCut CheckpointCut
		beginErr error
		raceErr  atomic.Pointer[error]
	)
	start := make(chan struct{})
	wg.Add(3)
	go func() {
		defer wg.Done()
		<-start
		beginCut, beginErr = h.store.BeginCheckpointCut(seq)
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 64; i++ {
			if cut, ok := h.store.InFlightCut(); ok {
				if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
					raceErr.Store(&err)
				}
				return
			}
			runtime.Gosched()
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		e := entries[0]
		if err := h.store.DeleteDirectForRestore(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq); err != nil {
			raceErr.Store(&err)
		}
	}()
	close(start)
	wg.Wait()

	if beginErr != nil {
		t.Fatalf("BeginCheckpointCut: %v", beginErr)
	}
	if ep := raceErr.Load(); ep != nil {
		t.Fatalf("concurrent committer/restore error: %v", *ep)
	}
	// Ensure final cut is committed idempotently regardless of which goroutine won.
	if err := h.store.CommitCheckpointCut(ctx, beginCut); err != nil {
		t.Fatalf("final idempotent CommitCheckpointCut: %v", err)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "after-begin-snapshot-race")
	for _, fam := range []byte{FamilyGroup, FamilyOrder, FamilyEligibility, FamilyExactItem} {
		if n := countFamilyKeys(t, h.store, fam); n != 0 {
			t.Fatalf("post-race family 0x%02x still has %d keys, want 0", fam, n)
		}
	}
}

// TestCutChunking_MidChunkFailureWithCollidingPostCutIngest verifies that when
// Chunk 1 commits and Chunk 2 fails (releasing cutCommitActive), a post-cut
// item (enqSeq > cutSeq) spilled and FlushPendingSST-ingested at the EXACT same
// (QueueID, AtMS, ItemKey) as a Chunk-1-deleted item survives both live retry
// with InFlightCut() and idempotent replay of the original full cut.
func TestCutChunking_MidChunkFailureWithCollidingPostCutIngest(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	const (
		q1       uint64 = 1
		delCount        = 1200
	)
	var entries []SpillEntry
	seq := uint64(1)
	for i := 0; i < delCount; i++ {
		entries = append(entries, SpillEntry{
			QueueID:    q1,
			AtMS:       1000 + int64(i%10),
			ItemKey:    makeTestItemKey(seq),
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    makeTestGroupID(0x5001),
			Payload:    makePayload(seq, 192),
		})
		seq++
	}
	seedColdItems(t, ctx, h.store, entries)
	baseCutSeq := seq - 1
	h.store.EnableSingleCut(baseCutSeq)
	if err := h.store.CommitCheckpointCut(ctx, CheckpointCut{CutSeq: baseCutSeq, CutGen: 1}); err != nil {
		t.Fatalf("initial CommitCheckpointCut: %v", err)
	}

	for _, e := range entries {
		if err := h.store.DeleteItemWithWALSeq(ctx, e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, seq); err != nil {
			t.Fatalf("DeleteItemWithWALSeq: %v", err)
		}
		seq++
	}
	cut := mustBeginCut(t, h.store, seq)
	seq++

	// Fail on Apply call #2 (after Chunk 1 committed the first 512 deletes).
	errInjected := errors.New("injected chunk 2 error")
	wrapped := newChunkTestBackend(h.store.index)
	wrapped.setFailOnCall(2, errInjected)
	h.store.index = wrapped

	if err := h.store.CommitCheckpointCut(ctx, cut); !errors.Is(err, errInjected) {
		t.Fatalf("CommitCheckpointCut: got %v, want %v", err, errInjected)
	}

	// Pick the very first delete in cut.Deletes (already committed by Chunk 1)
	// and ingest a brand-new post-cut item (enqSeq > cut.CutSeq) at the EXACT
	// same (QueueID, AtMS, ItemKey) via PutDirectCold + FlushPendingSST!
	wrapped.setFailOnCall(0, nil)
	d0 := cut.Deletes[0]
	newSeq := seq
	seq++
	postCutEntry := SpillEntry{
		QueueID:    d0.QueueID,
		AtMS:       d0.AtMS,
		ItemKey:    d0.ItemKey,
		EnqueueSeq: newSeq,
		WALSeq:     newSeq,
		GroupID:    makeTestGroupID(0x5002),
		Payload:    makePayload(newSeq, 256),
	}
	if _, err := h.store.PutDirectCold(ctx, postCutEntry); err != nil {
		t.Fatalf("PutDirectCold(colliding post-cut): %v", err)
	}
	if err := h.store.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers(colliding post-cut): %v", err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST(colliding post-cut): %v", err)
	}

	// Live retry using the FULL original cut (which still contains d0 with old
	// EnqueueSeq!) must NOT touch postCutEntry (newSeq != d0.EnqueueSeq).
	if err := h.store.CommitCheckpointCut(ctx, cut); err != nil {
		t.Fatalf("live retry CommitCheckpointCut(full cut): %v", err)
	}
	assertRawColdstoreBijectionAndAccounting(t, h.store, h.clog, "after-colliding-post-cut-retry")

	got, found, err := h.store.LookupExactItem(ctx, postCutEntry.QueueID, postCutEntry.ItemKey, postCutEntry.EnqueueSeq)
	if err != nil || !found {
		t.Fatalf("post-cut colliding item missing after retry: found=%v err=%v", found, err)
	}
	if got.AtMS != postCutEntry.AtMS || got.EnqueueSeq != postCutEntry.EnqueueSeq {
		t.Fatalf("post-cut colliding item mismatch: got=%+v", got)
	}
	if n7B := countFamilyKeys(t, h.store, FamilyExactItem); n7B != 1 {
		t.Fatalf("raw 0x7B count = %d, want 1 (only colliding post-cut item)", n7B)
	}
}

func assertCutDeleteAccumulatorsEqual(t *testing.T, label string, got, want cutDeleteAccumulator) {
	t.Helper()
	if got.bloomDelCount != want.bloomDelCount {
		t.Fatalf("%s: bloomDelCount=%d, want %d", label, got.bloomDelCount, want.bloomDelCount)
	}
	if !maps.Equal(got.deletedExact, want.deletedExact) {
		t.Fatalf("%s: deletedExact mismatch: len=%d vs %d", label, len(got.deletedExact), len(want.deletedExact))
	}
	if !maps.Equal(got.deletedPhysExact, want.deletedPhysExact) {
		t.Fatalf("%s: deletedPhysExact mismatch: len=%d vs %d", label, len(got.deletedPhysExact), len(want.deletedPhysExact))
	}
	if !maps.Equal(got.deletedOrder, want.deletedOrder) {
		t.Fatalf("%s: deletedOrder mismatch: len=%d vs %d", label, len(got.deletedOrder), len(want.deletedOrder))
	}
	if !maps.Equal(got.eligDec, want.eligDec) {
		t.Fatalf("%s: eligDec mismatch: got=%v want=%v", label, got.eligDec, want.eligDec)
	}

	sortItemSeq := func(in []itemSeqKey) []itemSeqKey {
		out := slices.Clone(in)
		slices.SortFunc(out, func(a, b itemSeqKey) int {
			if c := bytes.Compare(a.itemKey[:], b.itemKey[:]); c != 0 {
				return c
			}
			return cmp.Compare(a.enqueueSeq, b.enqueueSeq)
		})
		return out
	}
	if !slices.Equal(sortItemSeq(got.exactDelList), sortItemSeq(want.exactDelList)) {
		t.Fatalf("%s: exactDelList mismatch: got=%v want=%v", label, got.exactDelList, want.exactDelList)
	}

	sortGroup := func(in []groupKey) []groupKey {
		out := slices.Clone(in)
		slices.SortFunc(out, func(a, b groupKey) int {
			if c := bytes.Compare(a.groupID[:], b.groupID[:]); c != 0 {
				return c
			}
			if c := cmp.Compare(a.queueID, b.queueID); c != 0 {
				return c
			}
			if c := bytes.Compare(a.itemKey[:], b.itemKey[:]); c != 0 {
				return c
			}
			return cmp.Compare(a.enqueueSeq, b.enqueueSeq)
		})
		return out
	}
	if !slices.Equal(sortGroup(got.groupDelList), sortGroup(want.groupDelList)) {
		t.Fatalf("%s: groupDelList mismatch: got=%v want=%v", label, got.groupDelList, want.groupDelList)
	}

	sortOrder := func(in []orderKey) []orderKey {
		out := slices.Clone(in)
		slices.SortFunc(out, func(a, b orderKey) int {
			if c := cmp.Compare(a.queueID, b.queueID); c != 0 {
				return c
			}
			if c := cmp.Compare(a.atMS, b.atMS); c != 0 {
				return c
			}
			return bytes.Compare(a.itemKey[:], b.itemKey[:])
		})
		return out
	}
	if !slices.Equal(sortOrder(got.orderDelList), sortOrder(want.orderDelList)) {
		t.Fatalf("%s: orderDelList mismatch: got=%v want=%v", label, got.orderDelList, want.orderDelList)
	}

	sortDBRows := func(in []cutDeletedDBRow) []cutDeletedDBRow {
		out := slices.Clone(in)
		slices.SortFunc(out, func(a, b cutDeletedDBRow) int {
			if c := cmp.Compare(a.queueID, b.queueID); c != 0 {
				return c
			}
			if c := cmp.Compare(a.segID, b.segID); c != 0 {
				return c
			}
			return cmp.Compare(a.encodedLen, b.encodedLen)
		})
		return out
	}
	if !slices.Equal(sortDBRows(got.delDBRows), sortDBRows(want.delDBRows)) {
		t.Fatalf("%s: delDBRows mismatch: got=%+v want=%+v", label, got.delDBRows, want.delDBRows)
	}
}

type failIterBackend struct {
	IndexBackend
	newIterErr error
	closeErr   error
}

type failCloseIter struct {
	IndexIter
	closeErr error
}

func (f *failCloseIter) Close() error {
	_ = f.IndexIter.Close()
	return f.closeErr
}

func (f *failIterBackend) NewIter(lo, hi []byte) (IndexIter, error) {
	if f.newIterErr != nil {
		return nil, f.newIterErr
	}
	it, err := f.IndexBackend.NewIter(lo, hi)
	if err != nil {
		return nil, err
	}
	if f.closeErr != nil {
		return &failCloseIter{IndexIter: it, closeErr: f.closeErr}, nil
	}
	return it, nil
}

// TestCutChunking_CollectDeletesEquivalence verifies that collectDeletesSortedIter
// (used when len(deletes) >= collectDeletesIterThreshold) produces 100% identical
// accumulator state to collectDeletesPointGet across out-of-order deletes, missing
// keys, extreme/negative timestamps, all-0xFF keys, rescheduled items (ev.AtMS != d.AtMS),
// colliding (queueID, atMS, itemKey) with multiple EnqueueSeqs, colliding (itemKey,
// enqueueSeq) across different QueueIDs, and duplicate deletes in the same batch.
func TestCutChunking_CollectDeletesEquivalence(t *testing.T) {
	for _, useRealPebble := range []bool{false, true} {
		name := "MemPool"
		if useRealPebble {
			name = "Pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, useRealPebble, 256<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
			})
			defer h.close()

			const (
				q1 uint64 = 1
				q2 uint64 = 2
				q3 uint64 = 3
			)
			gA := makeTestGroupID(0xA001)
			gB := makeTestGroupID(0xB002)

			var allFFKey queue.ItemKey
			for i := range allFFKey {
				allFFKey[i] = 0xFF
			}

			var (
				entries []SpillEntry
				seq     uint64 = 10
			)
			// 1. Normal items across queues, with/without GroupID, and extreme/negative AtMS.
			atSamples := []int64{math.MinInt64, -5000, -1, 0, 1, 1000, 2000, 5000, math.MaxInt64}
			for i, at := range atSamples {
				gid := [16]byte{}
				if i%2 == 0 {
					gid = gA
				}
				entries = append(entries, SpillEntry{
					QueueID:    q1 + uint64(i%3),
					AtMS:       at,
					ItemKey:    makeTestItemKey(seq),
					EnqueueSeq: seq,
					WALSeq:     seq,
					GroupID:    gid,
					Payload:    makePayload(seq, 128),
				})
				seq++
			}

			// 2. All-0xFF ItemKey with MaxUint64 EnqueueSeq (exercises nextKeyBytes non-overflow).
			allFFEntry := SpillEntry{
				QueueID:    q3,
				AtMS:       math.MaxInt64,
				ItemKey:    allFFKey,
				EnqueueSeq: math.MaxUint64,
				WALSeq:     seq,
				GroupID:    gB,
				Payload:    makePayload(seq, 160),
			}
			entries = append(entries, allFFEntry)
			seq++

			// 3. Rescheduled items: seeded at newAtMS in Pebble, deleted with stale oldAtMS.
			resched1 := SpillEntry{
				QueueID:    q1,
				AtMS:       9000,
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				GroupID:    gA,
				Payload:    makePayload(seq, 144),
			}
			entries = append(entries, resched1)
			seq++
			resched2 := SpillEntry{
				QueueID:    q2,
				AtMS:       -9000,
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				Payload:    makePayload(seq, 144),
			}
			entries = append(entries, resched2)
			seq++

			// 4. Colliding (queueID, atMS, itemKey) where Pebble holds EnqueueSeq=liveSeq
			//    and the delete batch contains staleSeq < liveSeq, liveSeq, and futureSeq > liveSeq.
			collideKey1 := makeTestItemKey(5001)
			collideLiveSeq1 := seq + 5
			collideEntry1 := SpillEntry{
				QueueID:    q1,
				AtMS:       3333,
				ItemKey:    collideKey1,
				EnqueueSeq: collideLiveSeq1,
				WALSeq:     collideLiveSeq1,
				GroupID:    gB,
				Payload:    makePayload(collideLiveSeq1, 128),
			}
			entries = append(entries, collideEntry1)

			// Second colliding orderKey where liveSeq is tested with stale entries both before and after.
			collideKey2 := makeTestItemKey(5002)
			collideLiveSeq2 := seq + 20
			collideEntry2 := SpillEntry{
				QueueID:    q2,
				AtMS:       4444,
				ItemKey:    collideKey2,
				EnqueueSeq: collideLiveSeq2,
				WALSeq:     collideLiveSeq2,
				Payload:    makePayload(collideLiveSeq2, 128),
			}
			entries = append(entries, collideEntry2)
			seq = collideLiveSeq2 + 10

			// 5. Survivor items that stay in Pebble between sought keys.
			for i := 0; i < 12; i++ {
				entries = append(entries, SpillEntry{
					QueueID:    q1 + uint64(i%3),
					AtMS:       1500 + int64(i*7),
					ItemKey:    makeTestItemKey(seq),
					EnqueueSeq: seq,
					WALSeq:     seq,
					Payload:    makePayload(seq, 128),
				})
				seq++
			}

			seedColdItems(t, ctx, h.store, entries)

			// Build an adversarial, intentionally out-of-order delete slice!
			deletes := []DeferredDelete{
				// Missing keys smaller than, between, and larger than seeded keys.
				{QueueID: q1, AtMS: math.MinInt64, ItemKey: makeTestItemKey(1), EnqueueSeq: 1},
				{QueueID: q2, AtMS: 7777, ItemKey: makeTestItemKey(999999), EnqueueSeq: 999999},
				// All-0xFF key.
				{QueueID: allFFEntry.QueueID, AtMS: allFFEntry.AtMS, ItemKey: allFFEntry.ItemKey, EnqueueSeq: allFFEntry.EnqueueSeq},
				// Rescheduled items with stale d.AtMS != ev.AtMS (both positive and negative).
				{QueueID: resched1.QueueID, AtMS: 1111, ItemKey: resched1.ItemKey, EnqueueSeq: resched1.EnqueueSeq},
				{QueueID: resched2.QueueID, AtMS: 2222, ItemKey: resched2.ItemKey, EnqueueSeq: resched2.EnqueueSeq},
				// Colliding (queueID, atMS, itemKey) #1: stale BEFORE matching, plus higher stale AFTER.
				{QueueID: q1, AtMS: 3333, ItemKey: collideKey1, EnqueueSeq: collideLiveSeq1 - 2},
				{QueueID: q1, AtMS: 3333, ItemKey: collideKey1, EnqueueSeq: collideLiveSeq1},
				{QueueID: q1, AtMS: 3333, ItemKey: collideKey1, EnqueueSeq: collideLiveSeq1 + 3},
				// Colliding (queueID, atMS, itemKey) #2: higher stale, then matching, then lower stale.
				{QueueID: q2, AtMS: 4444, ItemKey: collideKey2, EnqueueSeq: collideLiveSeq2 + 5},
				{QueueID: q2, AtMS: 4444, ItemKey: collideKey2, EnqueueSeq: collideLiveSeq2},
				{QueueID: q2, AtMS: 4444, ItemKey: collideKey2, EnqueueSeq: collideLiveSeq2 - 4},
				// Duplicate ek with DIFFERENT AtMS (second must be ignored by deletedExact!).
				{QueueID: entries[0].QueueID, AtMS: entries[0].AtMS, ItemKey: entries[0].ItemKey, EnqueueSeq: entries[0].EnqueueSeq},
				{QueueID: entries[0].QueueID, AtMS: 123456, ItemKey: entries[0].ItemKey, EnqueueSeq: entries[0].EnqueueSeq},
				// Exact duplicate ek.
				{QueueID: entries[3].QueueID, AtMS: entries[3].AtMS, ItemKey: entries[3].ItemKey, EnqueueSeq: entries[3].EnqueueSeq},
				{QueueID: entries[3].QueueID, AtMS: entries[3].AtMS, ItemKey: entries[3].ItemKey, EnqueueSeq: entries[3].EnqueueSeq},
				// Colliding (itemKey, enqueueSeq) with WRONG QueueID before and after the REAL QueueID!
				{QueueID: q3, AtMS: entries[1].AtMS, ItemKey: entries[1].ItemKey, EnqueueSeq: entries[1].EnqueueSeq},
				{QueueID: entries[1].QueueID, AtMS: entries[1].AtMS, ItemKey: entries[1].ItemKey, EnqueueSeq: entries[1].EnqueueSeq},
				{QueueID: q1, AtMS: entries[1].AtMS, ItemKey: entries[1].ItemKey, EnqueueSeq: entries[1].EnqueueSeq},
			}
			// Append remaining normal entries in reverse order.
			for i := len(atSamples) - 1; i >= 0; i-- {
				e := entries[i]
				deletes = append(deletes, DeferredDelete{
					QueueID:    e.QueueID,
					AtMS:       e.AtMS,
					ItemKey:    e.ItemKey,
					EnqueueSeq: e.EnqueueSeq,
				})
			}

			accPoint := newCutDeleteAccumulator(len(deletes))
			if err := accPoint.collectDeletesPointGet(h.store, deletes); err != nil {
				t.Fatalf("collectDeletesPointGet: %v", err)
			}

			accIter := newCutDeleteAccumulator(len(deletes))
			if err := accIter.collectDeletesSortedIter(h.store, deletes); err != nil {
				t.Fatalf("collectDeletesSortedIter: %v", err)
			}
			assertCutDeleteAccumulatorsEqual(t, "point-vs-iter", accIter, accPoint)

			// Sanity-check that colliding order keys and rescheduled items were actually matched!
			if _, ok := accIter.deletedOrder[orderKey{queueID: q1, atMS: 3333, itemKey: collideKey1}]; !ok {
				t.Fatalf("expected colliding orderKey #1 to be matched")
			}
			if _, ok := accIter.deletedOrder[orderKey{queueID: q2, atMS: 4444, itemKey: collideKey2}]; !ok {
				t.Fatalf("expected colliding orderKey #2 to be matched")
			}
			if _, ok := accIter.deletedOrder[orderKey{queueID: resched1.QueueID, atMS: resched1.AtMS, itemKey: resched1.ItemKey}]; !ok {
				t.Fatalf("expected rescheduled #1 ev.AtMS orderKey to be matched")
			}
			if _, ok := accIter.deletedOrder[orderKey{queueID: resched2.QueueID, atMS: resched2.AtMS, itemKey: resched2.ItemKey}]; !ok {
				t.Fatalf("expected rescheduled #2 ev.AtMS orderKey to be matched")
			}
			if _, ok := accIter.deletedPhysExact[itemSeqKey{itemKey: allFFEntry.ItemKey, enqueueSeq: allFFEntry.EnqueueSeq}]; !ok {
				t.Fatalf("expected all-0xFF exactKey to be matched")
			}

			// Verify collectDeletes dispatch matches both for full slice (>= 8) and small slice (< 8).
			accDispatchLarge := newCutDeleteAccumulator(len(deletes))
			if err := accDispatchLarge.collectDeletes(h.store, deletes); err != nil {
				t.Fatalf("collectDeletes(large): %v", err)
			}
			assertCutDeleteAccumulatorsEqual(t, "dispatch-large", accDispatchLarge, accPoint)

			small := deletes[:collectDeletesIterThreshold-1]
			accSmallPoint := newCutDeleteAccumulator(len(small))
			accSmallIter := newCutDeleteAccumulator(len(small))
			if err := accSmallPoint.collectDeletes(h.store, small); err != nil {
				t.Fatalf("collectDeletes(small): %v", err)
			}
			if err := accSmallIter.collectDeletesSortedIter(h.store, small); err != nil {
				t.Fatalf("collectDeletesSortedIter(small): %v", err)
			}
			assertCutDeleteAccumulatorsEqual(t, "small-vs-iter", accSmallIter, accSmallPoint)

			// Verify pre-populated accumulator state (e.g. second call on same accumulator).
			accPrePoint := newCutDeleteAccumulator(len(deletes))
			accPreIter := newCutDeleteAccumulator(len(deletes))
			preISK := itemSeqKey{itemKey: entries[2].ItemKey, enqueueSeq: entries[2].EnqueueSeq}
			preOK := orderKey{queueID: entries[4].QueueID, atMS: entries[4].AtMS, itemKey: entries[4].ItemKey}
			accPrePoint.deletedPhysExact[preISK] = struct{}{}
			accPreIter.deletedPhysExact[preISK] = struct{}{}
			accPrePoint.deletedOrder[preOK] = struct{}{}
			accPreIter.deletedOrder[preOK] = struct{}{}
			if err := accPrePoint.collectDeletesPointGet(h.store, deletes); err != nil {
				t.Fatalf("pre-populated point: %v", err)
			}
			if err := accPreIter.collectDeletesSortedIter(h.store, deletes); err != nil {
				t.Fatalf("pre-populated iter: %v", err)
			}
			assertCutDeleteAccumulatorsEqual(t, "pre-populated", accPreIter, accPrePoint)

			// Verify NewIter and Close errors are surfaced cleanly.
			errNewIter := errors.New("injected NewIter failure")
			errCloseIter := errors.New("injected iter.Close failure")
			origIdx := h.store.index
			defer func() { h.store.index = origIdx }()

			h.store.index = &failIterBackend{IndexBackend: origIdx, newIterErr: errNewIter}
			accErr := newCutDeleteAccumulator(len(deletes))
			if err := accErr.collectDeletesSortedIter(h.store, deletes); !errors.Is(err, errNewIter) {
				t.Fatalf("NewIter error = %v, want %v", err, errNewIter)
			}

			h.store.index = &failIterBackend{IndexBackend: origIdx, closeErr: errCloseIter}
			accErr = newCutDeleteAccumulator(len(deletes))
			if err := accErr.collectDeletesSortedIter(h.store, deletes); !errors.Is(err, errCloseIter) {
				t.Fatalf("Close error = %v, want %v", err, errCloseIter)
			}
		})
	}
}

func BenchmarkCollectDeletes(b *testing.B) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(42))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	ioPool := sys.NewIOPool(0, true)
	defer ioPool.Close()

	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fs,
		Clock:              clk,
		IOPool:             ioPool,
		PartitionID:        1,
		Epoch:              1,
		SegmentTargetBytes: 4 << 20,
		FlushThreshold:     256 << 10,
	})
	if err != nil {
		b.Fatalf("coldlog.Open: %v", err)
	}
	defer func() { _ = clog.Close() }()

	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:                "/coldstore-bench",
		FS:                 vfs.NewMem(),
		Class:              pebblepool.ClassQueue,
		NumDBs:             1,
		DisableAutoReclaim: true,
		Clock:              clk,
	})
	if err != nil {
		b.Fatalf("pebblepool.Open: %v", err)
	}
	defer func() { _ = pool.Close() }()

	part, err := pool.CreatePartition(ctx, 1, partition.PartitionID(1), 1)
	if err != nil {
		b.Fatalf("CreatePartition: %v", err)
	}
	store, err := Open(Config{
		ColdLog:             clog,
		Pebble:              part,
		Clock:               clk,
		DisableAutoSSTFlush: true,
	})
	if err != nil {
		b.Fatalf("coldstore.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	// Seed 10,000 items across 4 queues and 5 flushed SST batches.
	const (
		totalItems = 10000
		sstBatch   = 2000
		chunkLen   = cutApplyChunkSize // 512
	)
	allEntries := make([]SpillEntry, 0, totalItems)
	seq := uint64(1)
	for batch := 0; batch < totalItems/sstBatch; batch++ {
		entries := make([]SpillEntry, 0, sstBatch)
		for i := 0; i < sstBatch; i++ {
			e := SpillEntry{
				QueueID:    1 + uint64(seq%4),
				AtMS:       1_700_000_000_000 + int64(seq),
				ItemKey:    makeTestItemKey(seq),
				EnqueueSeq: seq,
				WALSeq:     seq,
				Payload:    makePayload(seq, 128),
			}
			entries = append(entries, e)
			allEntries = append(allEntries, e)
			seq++
		}
		for i := 0; i < len(entries); i += 256 {
			end := min(i+256, len(entries))
			if err := store.Spill(ctx, entries[i:end]...); err != nil {
				b.Fatalf("Spill: %v", err)
			}
		}
		if err := store.FlushAndSync(ctx); err != nil {
			b.Fatalf("FlushAndSync: %v", err)
		}
		if _, err := store.FlushPendingSST(ctx); err != nil {
			b.Fatalf("FlushPendingSST: %v", err)
		}
		if err := store.FlushIndex(ctx); err != nil {
			b.Fatalf("FlushIndex: %v", err)
		}
	}

	// Build contiguous drain chunk (512 sequential items, matching cron drain)
	// and scattered chunk (512 items strided across all 5 SSTs).
	contiguous := make([]DeferredDelete, 0, chunkLen)
	for i := 0; i < chunkLen; i++ {
		e := allEntries[2000+i]
		contiguous = append(contiguous, DeferredDelete{
			QueueID:    e.QueueID,
			AtMS:       e.AtMS,
			ItemKey:    e.ItemKey,
			EnqueueSeq: e.EnqueueSeq,
		})
	}
	scattered := make([]DeferredDelete, 0, chunkLen)
	stride := totalItems / chunkLen
	for i := 0; i < chunkLen; i++ {
		e := allEntries[(i*stride)%totalItems]
		scattered = append(scattered, DeferredDelete{
			QueueID:    e.QueueID,
			AtMS:       e.AtMS,
			ItemKey:    e.ItemKey,
			EnqueueSeq: e.EnqueueSeq,
		})
	}

	b.Run("Contiguous512/PointGet", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			acc := newCutDeleteAccumulator(len(contiguous))
			if err := acc.collectDeletesPointGet(store, contiguous); err != nil {
				b.Fatalf("collectDeletesPointGet: %v", err)
			}
		}
	})
	b.Run("Contiguous512/SortedIter", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			acc := newCutDeleteAccumulator(len(contiguous))
			if err := acc.collectDeletesSortedIter(store, contiguous); err != nil {
				b.Fatalf("collectDeletesSortedIter: %v", err)
			}
		}
	})
	b.Run("Scattered512/PointGet", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			acc := newCutDeleteAccumulator(len(scattered))
			if err := acc.collectDeletesPointGet(store, scattered); err != nil {
				b.Fatalf("collectDeletesPointGet: %v", err)
			}
		}
	})
	b.Run("Scattered512/SortedIter", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			acc := newCutDeleteAccumulator(len(scattered))
			if err := acc.collectDeletesSortedIter(store, scattered); err != nil {
				b.Fatalf("collectDeletesSortedIter: %v", err)
			}
		}
	})
}
