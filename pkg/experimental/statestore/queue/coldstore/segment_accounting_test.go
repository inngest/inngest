package coldstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

// ingestHookBackend runs hooks at fixed points of an SST ingest.
type ingestHookBackend struct {
	IndexBackend
	// before runs after the SST build and before the ingest filter.
	before func()
	// started runs after the ingest filter chose the rows.
	started func()
	// after replaces the result of the ingest.
	after func(error) error
}

func (b *ingestHookBackend) IngestSortedSST(ctx context.Context, it pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	if f := b.before; f != nil {
		b.before = nil
		f()
	}
	if f := b.started; f != nil {
		b.started = nil
		exclude := opts.PostBuildExcludeKeys
		opts.PostBuildExcludeKeys = func() [][]byte {
			keys := exclude()
			f()
			return keys
		}
	}
	stats, err := b.IndexBackend.IngestSortedSST(ctx, it, opts)
	if f := b.after; f != nil {
		b.after = nil
		err = f(err)
	}
	return stats, err
}

type accountingHarness struct {
	*testHarness
	t    *testing.T
	hook *ingestHookBackend
}

func newAccountingHarness(t *testing.T) *accountingHarness {
	t.Helper()
	hook := &ingestHookBackend{}
	h := newTestHarness(t, true, 64<<10, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 8 << 20}, func(c *Config) {
		c.DeferAutoSSTFlush = true
		hook.IndexBackend = NewPebbleBackend(c.Pebble)
		c.Index = hook
	})
	t.Cleanup(h.close)
	return &accountingHarness{
		testHarness: h,
		t:           t,
		hook:        hook,
	}
}

func (h *accountingHarness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

const accountingGroup = 7

// put writes item id in queue 1.  a later call for the same id writes a new
// copy of the same item, as a replay does.
func (h *accountingHarness) put(id, group uint64) {
	h.t.Helper()
	_, err := h.store.PutDirectCold(context.Background(), SpillEntry{
		QueueID:    1,
		AtMS:       5000,
		ItemKey:    makeTestItemKey(id),
		EnqueueSeq: id,
		WALSeq:     id,
		GroupID:    makeTestGroupID(group),
		Payload:    makePayload(id, 700),
	})
	h.must(err)
}

// seal publishes buffered items and closes their segments, so the next put
// lands in a new segment.
func (h *accountingHarness) seal() {
	h.t.Helper()
	h.must(h.store.FlushAndSeal(context.Background()))
}

func (h *accountingHarness) flush() {
	h.t.Helper()
	_, err := h.store.FlushPendingSST(context.Background())
	h.must(err)
}

func (h *accountingHarness) del(id uint64) {
	h.t.Helper()
	h.must(h.store.DeleteItem(context.Background(), 1, 5000, makeTestItemKey(id), id))
}

func (h *accountingHarness) reopen() {
	h.t.Helper()
	h.must(h.store.FlushIndex(context.Background()))
	cfg := h.store.cfg
	h.must(h.store.Close())
	st, err := Open(cfg)
	h.must(err)
	h.store = st
}

// requireExact compares LiveCount, LiveBytes, and the queue backlog with the
// copies that exist in memory and in Pebble.
func (h *accountingHarness) requireExact(where string) {
	h.t.Helper()
	requireExactAccounting(h.t, h.store, where)
}

func requireExactAccounting(t *testing.T, s *Store, where string) {
	t.Helper()
	type total struct {
		count uint32
		bytes uint64
	}
	segs := make(map[uint64]total)
	backlog := make(map[uint64]int64)
	add := func(qID, segID uint64, encLen uint32) {
		backlog[qID] += int64(encLen)
		if segID != 0 {
			cur := segs[segID]
			segs[segID] = total{
				count: cur.count + 1,
				bytes: cur.bytes + uint64(encLen),
			}
		}
	}
	low, up := familyBounds(FamilyExactItem)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		if _, _, err := DecodeExactItemKey(k); err != nil {
			return err
		}
		ev, err := DecodeExactItemVal(v)
		if err != nil {
			return err
		}
		add(ev.QueueID, ev.Ref.SegmentID, ev.EncodedLen)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	for _, items := range []map[exactKey]*ColdItem{s.bufferedItems, s.pendingExact, s.flushingExact} {
		for _, it := range items {
			add(it.QueueID, it.Ref.SegmentID, it.EncodedLen)
		}
	}
	for segID, want := range segs {
		m := s.manifests[segID]
		if m.LiveCount < want.count {
			t.Errorf("%s: segment %d LiveCount=%d is below its %d copies", where, segID, m.LiveCount, want.count)
		}
	}
	for segID, m := range s.manifests {
		want := segs[segID]
		if m.LiveCount != want.count || m.LiveBytes != want.bytes {
			t.Errorf("%s: segment %d LiveCount=%d LiveBytes=%d, want %d and %d", where, segID, m.LiveCount, m.LiveBytes, want.count, want.bytes)
		}
	}
	if got, want := fmt.Sprint(s.queueBacklogBytes), fmt.Sprint(backlog); got != want {
		t.Errorf("%s: queue backlog %s, want %s", where, got, want)
	}
}

func (h *accountingHarness) gc(ticks int) {
	h.t.Helper()
	for range ticks {
		h.clk.Advance(61 * time.Second)
		_, err := h.store.RunMaintenanceGC(context.Background(), MaintenanceGCConfig{
			SealIdleAge:     time.Second,
			RelocateIdleAge: 10 * time.Second,
		})
		h.must(err)
	}
}

// requireDrained runs GC and requires that no segment file remains.
func (h *accountingHarness) requireDrained() {
	h.t.Helper()
	h.requireExact("before gc")
	h.gc(8)
	if ds := h.store.DiskStats(); ds.TotalSegmentBytes != 0 {
		h.t.Errorf("segments remain after gc: %+v manifests=%+v", ds, h.store.ListSegmentManifests())
	}
	h.requireExact("after gc")
}

// requireReadable runs GC and requires that the payload of item id is intact.
func (h *accountingHarness) requireReadable(id uint64) {
	h.t.Helper()
	ctx := context.Background()
	h.flush()
	h.gc(8)
	h.requireExact("after gc")
	it, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(id), id)
	if err != nil || !ok {
		h.t.Fatalf("lookup item %d: found=%v err=%v", id, ok, err)
	}
	lease, err := h.store.ReadPayloadBatch(ctx, 1, []coldlog.PayloadRef{it.Ref})
	h.must(err)
	defer lease.Release()
	if string(lease.Payload(0)) != string(makePayload(id, 700)) {
		h.t.Fatalf("item %d payload changed", id)
	}
}

func TestCancelDuringSSTBuildReleasesSegments(t *testing.T) {
	ctx := context.Background()
	for _, bulk := range []bool{false, true} {
		cancel := func(h *accountingHarness) error {
			if bulk {
				return h.store.BulkCancel(ctx, 1, 100)
			}
			return h.store.CancelGroup(ctx, 0, makeTestGroupID(accountingGroup), 100)
		}
		t.Run(fmt.Sprintf("bulk=%v", bulk), func(t *testing.T) {
			t.Run("before ingest", func(t *testing.T) {
				h := newAccountingHarness(t)
				for id := uint64(1); id <= 100; id++ {
					h.put(id, accountingGroup)
				}
				h.hook.before = func() { h.must(cancel(h)) }
				h.flush()
				h.requireDrained()
			})
			// the tombstone commits, and the cancel stops before it prunes the
			// maps.
			tombstone := func(h *accountingHarness) {
				h.store.metaMu.Lock()
				defer h.store.metaMu.Unlock()
				if bulk {
					h.store.bulkCancels[1] = 100
				} else {
					h.store.groupCancels[GroupIDHash64(makeTestGroupID(accountingGroup))] = 100
				}
			}
			prune := func(h *accountingHarness) {
				h.store.metaMu.Lock()
				defer h.store.metaMu.Unlock()
				if bulk {
					h.store.pruneCanceledBulkMetaLocked(1, 100)
				} else {
					h.store.pruneCanceledGroupMetaLocked(makeTestGroupID(accountingGroup), 100)
				}
			}
			t.Run("tombstone before ingest and prune after", func(t *testing.T) {
				h := newAccountingHarness(t)
				for id := uint64(1); id <= 100; id++ {
					h.put(id, accountingGroup)
				}
				h.hook.before = func() { tombstone(h) }
				h.hook.started = func() { prune(h) }
				h.flush()
				h.requireDrained()
			})
			t.Run("tombstone before a failed build and prune after", func(t *testing.T) {
				h := newAccountingHarness(t)
				for id := uint64(1); id <= 100; id++ {
					h.put(id, accountingGroup)
				}
				buildCtx, stop := context.WithCancel(ctx)
				h.hook.before = func() {
					tombstone(h)
					stop()
				}
				if _, err := h.store.FlushPendingSST(buildCtx); !errors.Is(err, context.Canceled) {
					t.Fatalf("flush error %v, want context.Canceled", err)
				}
				prune(h)
				h.requireDrained()
			})
			t.Run("after ingest", func(t *testing.T) {
				h := newAccountingHarness(t)
				for id := uint64(1); id <= 100; id++ {
					h.put(id, accountingGroup)
				}
				h.put(101, 0)
				h.hook.after = func(err error) error {
					h.must(cancel(h))
					return err
				}
				h.flush()
				h.requireExact("after cancel")
				h.requireReadable(101)
				h.del(101)
				h.requireDrained()
			})
			t.Run("during a build that fails", func(t *testing.T) {
				h := newAccountingHarness(t)
				for id := uint64(1); id <= 100; id++ {
					h.put(id, accountingGroup)
				}
				h.put(101, 0)
				buildCtx, stop := context.WithCancel(ctx)
				h.hook.before = func() {
					h.must(cancel(h))
					stop()
				}
				if _, err := h.store.FlushPendingSST(buildCtx); !errors.Is(err, context.Canceled) {
					t.Fatalf("flush error %v, want context.Canceled", err)
				}
				h.requireExact("after failed build")
				h.requireReadable(101)
				h.del(101)
				h.requireDrained()
			})
			t.Run("then deleted", func(t *testing.T) {
				h := newAccountingHarness(t)
				for id := uint64(1); id <= 100; id++ {
					h.put(id, accountingGroup)
				}
				h.put(101, 0)
				h.hook.before = func() {
					h.del(1)
					h.must(cancel(h))
					h.del(1)
					h.del(2)
				}
				h.flush()
				h.del(2)
				h.del(3)
				h.requireReadable(101)
			})
		})
	}
}

func TestRewrittenItemReleasesEarlierSegments(t *testing.T) {
	t.Run("copy in Pebble", func(t *testing.T) {
		h := newAccountingHarness(t)
		h.put(1, 0)
		h.flush()
		h.seal()
		h.put(1, 0)
		h.flush()
		h.requireExact("after rewrite")
		h.requireReadable(1)
		h.del(1)
		h.requireDrained()
	})
	t.Run("copy in Pebble and delete before the next build", func(t *testing.T) {
		h := newAccountingHarness(t)
		h.put(1, 0)
		h.flush()
		h.seal()
		h.put(1, 0)
		h.seal()
		h.put(1, 0)
		h.del(1)
		h.requireDrained()
	})
	t.Run("copy in an active build", func(t *testing.T) {
		h := newAccountingHarness(t)
		h.put(1, 0)
		h.hook.before = func() {
			h.seal()
			h.put(1, 0)
			h.seal()
			h.requireExact("during build")
		}
		h.flush()
		h.requireReadable(1)
		h.del(1)
		h.requireDrained()
	})
	t.Run("copy in an active build and delete", func(t *testing.T) {
		h := newAccountingHarness(t)
		h.put(1, 0)
		h.flush()
		h.seal()
		h.put(1, 0)
		h.hook.before = func() {
			h.seal()
			h.put(1, 0)
			h.seal()
			h.del(1)
			h.requireExact("during build")
		}
		h.flush()
		h.requireDrained()
	})
	t.Run("copy in a build that fails", func(t *testing.T) {
		h := newAccountingHarness(t)
		h.put(1, 0)
		h.flush()
		h.seal()
		h.put(1, 0)
		ctx, stop := context.WithCancel(context.Background())
		h.hook.before = func() {
			h.seal()
			h.put(1, 0)
			h.seal()
			stop()
		}
		if _, err := h.store.FlushPendingSST(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("flush error %v, want context.Canceled", err)
		}
		h.requireExact("after failed build")
		h.requireReadable(1)
		h.del(1)
		h.requireDrained()
	})
	t.Run("across a reopen", func(t *testing.T) {
		h := newAccountingHarness(t)
		h.put(1, 0)
		h.put(2, 0)
		h.flush()
		h.seal()
		h.reopen()
		h.put(1, 0)
		h.flush()
		h.requireExact("after replay")
		h.requireReadable(2)
		h.requireReadable(1)
		h.del(1)
		h.del(2)
		h.requireDrained()
	})
}

// an ingest that commits and then reports an error leaves rows in Pebble.  a
// second count change for those rows would let GC unlink a live segment.
func TestIngestErrorAfterCommitKeepsLiveSegments(t *testing.T) {
	flushErr := errors.New("flush failed")
	for _, rewrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("rewrite=%v", rewrite), func(t *testing.T) {
			h := newAccountingHarness(t)
			h.put(1, 0)
			h.put(2, 0)
			h.hook.after = func(err error) error {
				h.must(err)
				return flushErr
			}
			_, err := h.store.FlushPendingSST(context.Background())
			if err != nil && !errors.Is(err, flushErr) {
				t.Fatal(err)
			}
			h.requireExact("after ingest error")
			h.seal()
			if rewrite {
				h.put(1, 0)
				h.flush()
			} else {
				h.del(1)
			}
			h.requireReadable(2)
			h.del(1)
			h.del(2)
			h.requireDrained()
		})
	}
}

// a canceled row remains until GC sweeps it.  a delete of that row must not
// lower the count of a live item in the same segment.
func TestDeleteCanceledRowAfterReopenKeepsLiveNeighbor(t *testing.T) {
	ctx := context.Background()
	h := newAccountingHarness(t)
	h.put(1, accountingGroup)
	h.put(2, 0)
	h.flush()
	h.seal()
	h.must(h.store.CancelGroup(ctx, 0, makeTestGroupID(accountingGroup), 1))
	h.reopen()
	h.requireExact("after reopen")
	h.del(1)
	h.requireExact("after delete")
	h.requireReadable(2)
}

// a crash can keep the manifest of an open segment and lose its rows.
func TestReopenClearsCountOfOpenSegmentWithoutRows(t *testing.T) {
	h := newAccountingHarness(t)
	h.put(1, 0)
	h.must(h.store.FlushSpillBuffers(context.Background()))
	var key [SegmentManifestKeyL]byte
	var val [SegmentManifestValL]byte
	h.must(h.store.ApplyMetaBatch(context.Background(), 1, func(w IndexWriter) error {
		m := h.store.ListSegmentManifests()[0]
		return w.Set(EncodeSegmentManifestKey(&key, m.SegmentID), EncodeSegmentManifestVal(&val, m))
	}))
	h.reopen()
	h.requireExact("after reopen")
	h.put(1, 0)
	h.requireReadable(1)
	h.del(1)
	h.requireDrained()
}

func TestGCKeepsSegmentCreatedAfterListing(t *testing.T) {
	h := newAccountingHarness(t)
	h.store.afterGCListHook = func() {
		h.store.afterGCListHook = nil
		h.put(1, 0)
		h.flush()
		h.seal()
	}
	h.gc(1)
	h.requireExact("after first tick")
	h.requireReadable(1)
}

func TestSweptCanceledItemsReduceQueueBacklog(t *testing.T) {
	ctx := context.Background()
	h := newAccountingHarness(t)
	for id := uint64(1); id <= 20; id++ {
		h.put(id, accountingGroup)
	}
	h.flush()
	h.must(h.store.CancelGroup(ctx, 0, makeTestGroupID(accountingGroup), 20))
	h.requireDrained()
	if n := h.store.queueBacklogBytes[1]; n != 0 {
		t.Fatalf("backlog of a swept queue is %d bytes", n)
	}
}

func TestPendingDeltaIsBoundedDuringStalledIngest(t *testing.T) {
	h := newAccountingHarness(t)
	put := func(ctx context.Context, id uint64) error {
		_, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    1 + id%8,
			AtMS:       5000,
			ItemKey:    makeTestItemKey(id),
			EnqueueSeq: id,
			WALSeq:     id,
			Payload:    []byte("x"),
		})
		return err
	}
	ctx := context.Background()
	h.must(put(ctx, 1))
	reached, stall := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	defer release()
	h.hook.before = func() {
		close(reached)
		<-stall
	}
	flushed := make(chan error, 1)
	go func() {
		_, err := h.store.FlushPendingSST(ctx)
		flushed <- err
	}()
	<-reached

	hardCap := uint64(DefaultHardPendingDeltaEntries)
	total := uint64(1)
	// each put stores its item and returns no error.  the first put past the
	// bound waits until its context ends.
	for waited := false; !waited; {
		if total == 4*hardCap {
			t.Fatalf("no put waited with %d pending entries", h.store.Stats().PendingDeltaEntries)
		}
		total++
		short, stop := context.WithTimeout(ctx, time.Second)
		h.must(put(short, total))
		waited = short.Err() != nil && h.store.Stats().PendingDeltaEntries >= 2*hardCap
		stop()
	}
	total++
	// this put waits until the build ends.
	done := make(chan error, 1)
	go func() { done <- put(ctx, total) }()
	release()
	h.must(<-flushed)
	h.must(<-done)
	h.flush()
	var got uint64
	for q := uint64(1); q <= 8; q++ {
		items, err := h.store.ScanDueOrder(ctx, q, math.MaxInt64, int(total)+1)
		h.must(err)
		got += uint64(len(items))
	}
	if got != total {
		t.Fatalf("scan found %d items, want %d", got, total)
	}
}
