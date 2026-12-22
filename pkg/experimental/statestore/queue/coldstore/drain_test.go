package coldstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

func TestBloomProbeDistribution(t *testing.T) {
	for name, key := range map[string]func(uint64) queue.ItemKey{
		"hashed":       makeTestItemKey,
		"fixed suffix": func(i uint64) queue.ItemKey { return makeOrderedItemKey(i, 0) },
		"fixed prefix": func(i uint64) queue.ItemKey { return makeOrderedItemKey(0, i) },
	} {
		t.Run(name, func(t *testing.T) {
			const n = 65536
			b := newColdItemBloom(DefaultBloomBits)
			for i := range uint64(n) {
				b.Add(key(i))
			}
			fp := 0
			for i := range uint64(n) {
				if !b.MayContain(key(i)) {
					t.Fatalf("missing key %d", i)
				}
				if b.MayContain(key(i + n)) {
					fp++
				}
			}
			t.Logf("%d/%d false positives (%.3f%%)", fp, n, 100*float64(fp)/n)
			if fp > n/200 {
				t.Error("false positive rate exceeds 0.5% at 16 bits per key")
			}
		})
	}
}

func TestLookupByItemKeyFlushesOnlyMatchingBuffer(t *testing.T) {
	h := newTestHarness(t, false, 0, coldlog.ReadBufferPoolConfig{}, nil)
	defer h.close()
	ctx := context.Background()
	key := makeTestItemKey(1)
	for _, seq := range []uint64{1, 2, 3} {
		if err := h.store.Spill(ctx, SpillEntry{QueueID: 1, AtMS: h.clk.NowMS(), ItemKey: key, EnqueueSeq: seq, WALSeq: seq, EncodedLen: 64, Payload: makePayload(seq, 64)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.store.DeleteItem(ctx, 1, h.clk.NowMS(), key, 2); err != nil {
		t.Fatal(err)
	}
	miss := makeTestItemKey(2)
	h.store.bloom.Load().Add(miss)
	if _, ok, err := h.store.LookupByItemKey(ctx, 1, miss); err != nil || ok {
		t.Fatalf("miss found=%v err=%v", ok, err)
	}
	if h.store.Stats().SpillFlushes != 0 {
		t.Error("unrelated lookup flushed buffered items")
	}
	if it, ok, err := h.store.LookupByItemKey(ctx, 1, key); err != nil || !ok || it.EnqueueSeq != 3 || it.Ref.SegmentID == 0 {
		t.Fatalf("lookup got %+v found=%v err=%v", it, ok, err)
	}
}

func TestSparseSegmentWaitsForDrain(t *testing.T) {
	for _, finish := range []bool{false, true} {
		t.Run(fmt.Sprint(finish), func(t *testing.T) {
			h := newTestHarness(t, false, 0, coldlog.ReadBufferPoolConfig{}, nil)
			defer h.close()
			ctx := context.Background()
			for seq := uint64(1); seq <= 12; seq++ {
				if err := h.store.Spill(ctx, SpillEntry{QueueID: 1, AtMS: 1, ItemKey: makeTestItemKey(seq), EnqueueSeq: seq, WALSeq: seq, Payload: makePayload(seq, 1536)}); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.store.FlushAndSeal(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				t.Fatal(err)
			}
			remove := func(seq uint64) {
				t.Helper()
				if err := h.store.DeleteItem(ctx, 1, 1, makeTestItemKey(seq), seq); err != nil {
					t.Fatal(err)
				}
			}
			gc := func(want int) MaintenanceGCStats {
				t.Helper()
				st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
				if err != nil || st.RelocatedSegments != want {
					t.Fatalf("expected %d relocations, got %+v err %v", want, st, err)
				}
				return st
			}
			for i := uint64(1); i <= 10; i++ {
				remove(i)
			}
			gc(0)
			h.clk.Advance(11 * time.Second)
			remove(11)
			gc(0)
			h.clk.Advance(9 * time.Second)
			gc(0)
			if finish {
				remove(12)
				if st := gc(0); st.RecycledSegments != 1 {
					t.Fatalf("expected immediate recycle %+v", st)
				}
			} else {
				h.clk.Advance(time.Second)
				gc(1)
				if _, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(12), 12); !ok || err != nil {
					t.Fatalf("lost survivor %v", err)
				}
			}
		})
	}
}

type observeSSTIndex struct {
	IndexBackend
	snapshot chan struct{}
}

func (b *observeSSTIndex) NewIter(lo, hi []byte) (IndexIter, error) {
	it, err := b.IndexBackend.NewIter(lo, hi)
	if len(lo) == 1 && lo[0] == FamilyOrder && len(hi) == 1 && hi[0] == FamilyEligibility+1 {
		select {
		case b.snapshot <- struct{}{}:
		default:
		}
	}
	return it, err
}

func TestIndexedAckConcurrentSST(t *testing.T) {
	for _, pebble := range []bool{true, false} {
		t.Run(fmt.Sprint(pebble), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			h := newTestHarness(t, pebble, 0, coldlog.ReadBufferPoolConfig{}, nil)
			defer h.close()
			put := func(seq uint64) {
				t.Helper()
				if err := h.store.Spill(ctx, SpillEntry{QueueID: 1, AtMS: 1, ItemKey: makeTestItemKey(seq), EnqueueSeq: seq, WALSeq: seq, Payload: makePayload(seq, 128)}); err != nil {
					t.Fatal(err)
				}
			}
			put(1)
			put(2)
			put(3)
			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				t.Fatal(err)
			}
			items, err := h.store.ScanDueOrder(ctx, 1, 1, 3)
			if err != nil || len(items) != 3 {
				t.Fatalf("items %v err %v", items, err)
			}
			put(4)
			probe := &observeSSTIndex{IndexBackend: h.store.index, snapshot: make(chan struct{}, 1)}
			h.store.index = probe
			flushed := make(chan error, 1)
			// open the SST iterator after the ACK staged its deletes but
			// before they reach the index.  its snapshot still counts all three.
			ok, err := h.store.TryDeleteIndexedBatch(ctx, items[:2], 10, func(w IndexWriter) error {
				go func() { _, err := h.store.FlushPendingSST(ctx); flushed <- err }()
				select {
				case <-probe.snapshot:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if err != nil || !ok {
				t.Fatalf("batch %v err %v", ok, err)
			}
			if err := <-flushed; err != nil {
				t.Fatal(err)
			}
			got, err := h.store.ScanDueEligibility(ctx, 1, 10)
			if err != nil || len(got) != 1 || got[0].Count != 2 {
				t.Fatalf("eligibility %+v err %v", got, err)
			}
			if len(h.store.indexedAcks) > 0 {
				t.Fatal("ACK remained registered")
			}
			if ok, err := h.store.TryDeleteIndexedBatch(ctx, items[:2], 10, func(IndexWriter) error { t.Fatal("duplicate ACK wrote tombstones"); return nil }); ok || err != nil {
				t.Fatalf("duplicate ACK %v err %v", ok, err)
			}
		})
	}
}

func TestSpillPoolAccountsForIdleChunks(t *testing.T) {
	pool := newSpillPool(32, 4)
	for _, size := range []int{4, 16, 8, 8, 4, 16} {
		var held [][]byte
		for range 32 / size {
			b, ok := pool.acquire(size)
			if !ok || len(b) != size || cap(b) != size {
				t.Fatalf("failed to acquire %d bytes", size)
			}
			held = append(held, b)
			var cached int64
			for _, chunks := range pool.free {
				for _, buf := range chunks {
					cached += int64(cap(buf))
				}
			}
			if cached != pool.cachedBytes || cached+pool.inUseBytes > pool.maxTotalBytes {
				t.Fatalf("retained %d cached, %d active", cached, pool.inUseBytes)
			}
		}
		if _, ok := pool.acquire(4); ok {
			t.Fatal("exceeded spill pool limit")
		}
		for _, b := range held {
			pool.release(b)
		}
	}
}

// TestColdStormDuplicateChecksAndDrain probes each item before enqueue.
// flushing the stream on a false positive splits one sorted run into many reads.
func TestColdStormDuplicateChecksAndDrain(t *testing.T) {
	if testing.Short() {
		t.Skip("drains 72 MiB of cold payloads")
	}
	const (
		total       = 65536
		queues      = 16
		payloadSize = 1152
		batchSize   = 32
	)
	h := newTestHarness(t, true, 4<<20, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 32 << 20, MaxTenantBytes: 16 << 20}, func(c *Config) { c.DisableAutoSSTFlush = true })
	defer h.close()
	ctx := context.Background()
	at := h.clk.NowMS() + 120000
	for seq := uint64(1); seq <= total; seq++ {
		q := 1 + (seq-1)%queues
		key := makeTestItemKey(seq)
		if _, found, err := h.store.LookupByItemKey(ctx, q, key); err != nil || found {
			t.Fatalf("lookup before enqueue %d found=%t err=%v", seq, found, err)
		}
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: q, AtMS: at, ItemKey: key, EnqueueSeq: seq, WALSeq: seq,
			EncodedLen: payloadSize, Payload: makePayload(seq, payloadSize),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}
	stats := h.store.Stats()
	var reads coldlog.ReadCounter
	ctx = coldlog.WithRangeReadCounter(ctx, &reads)
	for q := uint64(1); q <= queues; q++ {
		items, err := h.store.ScanDueOrder(ctx, q, at, total/queues+1)
		if err != nil || len(items) != total/queues {
			t.Fatalf("queue %d has %d items, err=%v", q, len(items), err)
		}
		for start := 0; start < len(items); start += batchSize {
			var refs [batchSize]coldlog.PayloadRef
			for i := range refs {
				refs[i] = items[start+i].Ref
			}
			lease, err := h.store.ReadPayloadBatch(ctx, 1, refs[:])
			if err != nil {
				t.Fatal(err)
			}
			func() {
				defer lease.Release()
				if lease.Len() != batchSize {
					t.Fatalf("read %d items", lease.Len())
				}
				for i := range refs {
					seq := items[start+i].EnqueueSeq
					if !bytes.Equal(lease.Payload(i), makePayload(seq, payloadSize)) {
						t.Fatalf("wrong payload for sequence %d", seq)
					}
				}
			}()
		}
	}
	calls, n := reads.Calls.Load(), reads.Bytes.Load()
	t.Logf("bloom hits=%d flushes=%d preads=%d aligned=%d logical=%d", stats.BloomHits, stats.SpillFlushes, calls, n, total*payloadSize)
	if stats.BloomHits > total/200 || stats.SpillFlushes > total/256 || calls == 0 || calls > 12*(total/batchSize) || n < total*payloadSize || n > 3*total*payloadSize {
		t.Error("cold runs fragmented or read counters missed payloads")
	}
}

func TestSparseSegmentTrickleDrainBoundedWait(t *testing.T) {
	setupNearlyEmpty := func(t *testing.T, liveKeep uint64) (*testHarness, uint64) {
		t.Helper()
		h := newTestHarness(t, false, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		ctx := context.Background()
		for seq := uint64(1); seq <= 100; seq++ {
			if err := h.store.Spill(ctx, SpillEntry{
				QueueID: 1, AtMS: 1, ItemKey: makeTestItemKey(seq),
				EnqueueSeq: seq, WALSeq: seq, Payload: makePayload(seq, 512),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}
		for seq := uint64(1); seq <= 100-liveKeep; seq++ {
			if err := h.store.DeleteItem(ctx, 1, 1, makeTestItemKey(seq), seq); err != nil {
				t.Fatal(err)
			}
		}
		segs := h.clog.ListSegments()
		if len(segs) != 1 || !segs[0].Sealed {
			t.Fatalf("expected 1 sealed segment, got %+v", segs)
		}
		m, ok := h.store.SegmentManifest(segs[0].SegmentID)
		if !ok {
			t.Fatalf("missing manifest for segment %d", segs[0].SegmentID)
		}
		ratio := float64(m.LiveBytes) / float64(segs[0].FileSize)
		if ratio >= 0.05 {
			t.Fatalf("expected live ratio < 0.05, got %.4f", ratio)
		}
		return h, segs[0].SegmentID
	}

	t.Run("nearly_empty_respects_relocate_idle_age", func(t *testing.T) {
		h, _ := setupNearlyEmpty(t, 2)
		defer h.close()
		ctx := context.Background()

		// < 5%-live segment must still wait for RelocateIdleAge when > 0.
		st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
		if err != nil || st.RelocatedSegments != 0 || st.DeferredRelocations != 1 {
			t.Fatalf("expected initial deferral for <5%%-live segment, got %+v err %v", st, err)
		}
		h.clk.Advance(9 * time.Second)
		st, err = h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
		if err != nil || st.RelocatedSegments != 0 || st.DeferredRelocations != 1 {
			t.Fatalf("expected deferral before RelocateIdleAge elapsed, got %+v err %v", st, err)
		}
		h.clk.Advance(time.Second)
		st, err = h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
		if err != nil || st.RelocatedSegments != 1 || st.DeferredRelocations != 0 {
			t.Fatalf("expected relocation once RelocateIdleAge elapsed, got %+v err %v", st, err)
		}
		for _, seq := range []uint64{99, 100} {
			if _, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(seq), seq); err != nil || !ok {
				t.Fatalf("lost survivor %d: ok=%v err=%v", seq, ok, err)
			}
		}
	})

	t.Run("nearly_empty_draining_recycles_without_relocation", func(t *testing.T) {
		h, _ := setupNearlyEmpty(t, 3)
		defer h.close()
		ctx := context.Background()

		st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
		if err != nil || st.RelocatedSegments != 0 || st.DeferredRelocations != 1 {
			t.Fatalf("initial tick expected deferral, got %+v err %v", st, err)
		}
		for _, seq := range []uint64{98, 99} {
			h.clk.Advance(5 * time.Second)
			if err := h.store.DeleteItem(ctx, 1, 1, makeTestItemKey(seq), seq); err != nil {
				t.Fatal(err)
			}
			st, err = h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
			if err != nil || st.RelocatedSegments != 0 || st.DeferredRelocations != 1 {
				t.Fatalf("draining <5%%-live segment should defer without relocating (seq=%d), got %+v err %v", seq, st, err)
			}
		}
		h.clk.Advance(5 * time.Second)
		if err := h.store.DeleteItem(ctx, 1, 1, makeTestItemKey(100), 100); err != nil {
			t.Fatal(err)
		}
		st, err = h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
		if err != nil || st.RelocatedSegments != 0 || st.RecycledSegments != 1 || st.DeferredRelocations != 0 {
			t.Fatalf("drained <5%%-live segment should recycle for free with 0 relocations, got %+v err %v", st, err)
		}
		if ds := h.store.DiskStats(); ds.TotalSegmentBytes != 0 {
			t.Fatalf("expected 0 segment bytes after recycle, got %+v", ds)
		}
	})

	t.Run("nearly_empty_relocates_immediately_when_idle_age_zero", func(t *testing.T) {
		h, _ := setupNearlyEmpty(t, 2)
		defer h.close()
		ctx := context.Background()

		// Under space pressure (RelocateIdleAge == 0), < 5%-live segment relocates immediately.
		st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 0})
		if err != nil || st.RelocatedSegments != 1 || st.DeferredRelocations != 0 {
			t.Fatalf("expected immediate relocation when RelocateIdleAge==0, got %+v err %v", st, err)
		}
		for _, seq := range []uint64{99, 100} {
			if _, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(seq), seq); err != nil || !ok {
				t.Fatalf("lost survivor %d: ok=%v err=%v", seq, ok, err)
			}
		}
	})

	t.Run("trickle_drain_hits_max_wait_cap", func(t *testing.T) {
		h := newTestHarness(t, false, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()
		ctx := context.Background()
		for seq := uint64(1); seq <= 40; seq++ {
			if err := h.store.Spill(ctx, SpillEntry{
				QueueID: 1, AtMS: 1, ItemKey: makeTestItemKey(seq),
				EnqueueSeq: seq, WALSeq: seq, Payload: makePayload(seq, 1536),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}
		for seq := uint64(1); seq <= 32; seq++ {
			if err := h.store.DeleteItem(ctx, 1, 1, makeTestItemKey(seq), seq); err != nil {
				t.Fatal(err)
			}
		}
		// First sample records firstSeen at T=0 with 8/40 live items (~20% live ratio < 25%).
		st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
		if err != nil || st.RelocatedSegments != 0 || st.DeferredRelocations != 1 {
			t.Fatalf("initial tick expected wait, got %+v err %v", st, err)
		}
		// Trickle-delete 1 item every 9s (< RelocateIdleAge=10s) so since keeps resetting.
		relocated := false
		for i := uint64(33); i <= 39; i++ {
			h.clk.Advance(9 * time.Second)
			if err := h.store.DeleteItem(ctx, 1, 1, makeTestItemKey(i), i); err != nil {
				t.Fatal(err)
			}
			st, err = h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			if st.RelocatedSegments == 1 {
				relocated = true
				break
			}
		}
		if !relocated {
			t.Fatal("trickle-draining sparse segment starved past 6*RelocateIdleAge")
		}
		if _, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(40), 40); err != nil || !ok {
			t.Fatalf("lost survivor 40: ok=%v err=%v", ok, err)
		}
		if err := h.store.Close(); err != nil {
			t.Fatal(err)
		}
		h.store.metaMu.Lock()
		remaining := len(h.store.sparseSegments)
		h.store.metaMu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected sparseSegments cleared on Close, got %d", remaining)
		}
	})
}

func TestIndexedAckRejectsLazyCanceledItems(t *testing.T) {
	makeULIDGroup := func(tsMS int64, low uint64) [16]byte {
		var g [16]byte
		u := uint64(tsMS)
		g[0] = byte(u >> 40)
		g[1] = byte(u >> 32)
		g[2] = byte(u >> 24)
		g[3] = byte(u >> 16)
		g[4] = byte(u >> 8)
		g[5] = byte(u)
		g[15] = byte(low)
		return g
	}
	const ts101 int64 = 1_700_000_101_000
	const ts202 int64 = 1_700_000_202_000

	for _, cancelMode := range []string{"windowed_bulk", "bulk"} {
		t.Run(cancelMode, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
			})
			defer h.close()

			for seq := uint64(1); seq <= 4; seq++ {
				groupID := makeULIDGroup(ts101, 101)
				if seq >= 3 {
					groupID = makeULIDGroup(ts202, 202)
				}
				if _, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(seq),
					EnqueueSeq: seq, WALSeq: seq, GroupID: groupID,
					EncodedLen: 128, Payload: makePayload(seq, 128),
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.store.FlushAndSeal(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.FlushPendingSST(ctx); err != nil {
				t.Fatal(err)
			}
			if cancelMode == "windowed_bulk" {
				if err := h.store.BulkCancelWindow(ctx, 1, ts101, ts101, 2); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := h.store.BulkCancel(ctx, 1, 2); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.store.FlushIndex(ctx); err != nil {
				t.Fatal(err)
			}
			if err := h.store.Close(); err != nil {
				t.Fatal(err)
			}
			h.store = nil

			// recovery counts canceled items 1 and 2 until GC sweeps their rows.
			s, err := Open(Config{ColdLog: h.clog, Mem: h.memPart, Clock: h.clk, DisableAutoSSTFlush: true})
			if err != nil {
				t.Fatal(err)
			}
			h.store = s

			segs := h.clog.ListSegments()
			if len(segs) != 1 {
				t.Fatalf("expected 1 segment, got %d", len(segs))
			}
			segID := segs[0].SegmentID
			man, ok := s.SegmentManifest(segID)
			if !ok || man.LiveCount != 4 {
				t.Fatalf("expected LiveCount=4 after reopen, got %+v ok=%v", man, ok)
			}

			canceledBatch := []ColdItem{
				{QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(1), EnqueueSeq: 1},
				{QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(2), EnqueueSeq: 2},
			}
			mixedBatch := []ColdItem{
				{QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(1), EnqueueSeq: 1},
				{QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(3), EnqueueSeq: 3},
			}
			for _, batch := range [][]ColdItem{canceledBatch, mixedBatch} {
				applied, err := s.TryDeleteIndexedBatch(ctx, batch, 10, func(IndexWriter) error {
					t.Fatal("tombstones callback must not run for lazy-canceled batch")
					return nil
				})
				if err != nil || applied {
					t.Fatalf("expected (false, nil) for lazy-canceled batch, got (%v, %v)", applied, err)
				}
			}
			manAfter, ok := s.SegmentManifest(segID)
			if !ok || manAfter.LiveCount != 4 || manAfter.LiveBytes != man.LiveBytes {
				t.Fatalf("LiveCount changed after rejected canceled batch: got %+v want %+v", manAfter, man)
			}

			// Live items 3 and 4 still succeed even with nil tombstones callback.
			liveBatch := []ColdItem{
				{QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(3), EnqueueSeq: 3},
				{QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(4), EnqueueSeq: 4},
			}
			applied, err := s.TryDeleteIndexedBatch(ctx, liveBatch, 11, nil)
			if err != nil || !applied {
				t.Fatalf("expected live batch applied, got (%v, %v)", applied, err)
			}
			manFinal, ok := s.SegmentManifest(segID)
			if !ok || manFinal.LiveCount != 2 {
				t.Fatalf("expected LiveCount=2 after live batch, got %+v ok=%v", manFinal, ok)
			}
		})
	}
}

type hookIndexBackend struct {
	IndexBackend
	mu        sync.Mutex
	onApply   func(call int, fn func(IndexWriter) error, lsn uint64) error
	onGet     func(key []byte)
	applyCall int
}

func (b *hookIndexBackend) Apply(fn func(IndexWriter) error, lsn uint64) error {
	b.mu.Lock()
	b.applyCall++
	call := b.applyCall
	hook := b.onApply
	b.mu.Unlock()
	if hook != nil {
		return hook(call, fn, lsn)
	}
	return b.IndexBackend.Apply(fn, lsn)
}

func (b *hookIndexBackend) Get(key []byte) ([]byte, bool, error) {
	b.mu.Lock()
	hook := b.onGet
	b.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	return b.IndexBackend.Get(key)
}

func readManifestFromBackend(t *testing.T, idx IndexBackend, segID uint64) SegmentManifest {
	t.Helper()
	var mk [SegmentManifestKeyL]byte
	raw, ok, err := idx.Get(EncodeSegmentManifestKey(&mk, segID))
	if err != nil || !ok {
		t.Fatalf("manifest %d lookup ok=%v err=%v", segID, ok, err)
	}
	m, err := DecodeSegmentManifestVal(segID, raw)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

type noopIndexWriter struct{}

func (noopIndexWriter) Set([]byte, []byte) error         { return nil }
func (noopIndexWriter) Delete([]byte) error              { return nil }
func (noopIndexWriter) DeleteRange([]byte, []byte) error { return nil }

func TestIndexedAckConcurrentDeleteRollbackAndRelocate(t *testing.T) {
	t.Run("delete_commit_and_rollback_preserve_live_count", func(t *testing.T) {
		for _, failDelete := range []bool{false, true} {
			name := "commit"
			if failDelete {
				name = "rollback"
			}
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
					c.DisableAutoSSTFlush = true
				})
				defer h.close()

				for seq := uint64(1); seq <= 6; seq++ {
					if _, err := h.store.PutDirectCold(ctx, SpillEntry{
						QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(seq),
						EnqueueSeq: seq, WALSeq: seq, EncodedLen: 100, Payload: makePayload(seq, 100),
					}); err != nil {
						t.Fatal(err)
					}
				}
				if err := h.store.FlushAndSeal(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					t.Fatal(err)
				}
				segID := h.clog.ListSegments()[0].SegmentID

				base := h.store.index
				ackCommitted := make(chan struct{})
				releaseAck := make(chan struct{})
				ackFinished := make(chan struct{})
				delDone := make(chan error, 1)
				injectErr := errors.New("injected apply commit failure")

				hook := &hookIndexBackend{
					IndexBackend: base,
					onApply: func(call int, fn func(IndexWriter) error, lsn uint64) error {
						switch call {
						case 1:
							// TryDeleteIndexedBatch commits in Pebble, then pauses before ack.go updates s.manifests.
							if err := base.Apply(fn, lsn); err != nil {
								return err
							}
							close(ackCommitted)
							<-releaseAck
							return nil
						case 2:
							if !failDelete {
								return base.Apply(fn, lsn)
							}
							// Run callback (mutating s.manifests), let TryDeleteIndexedBatch finish its
							// metaMu decrement first, then return an error so DeleteItemWithWALSeq rolls back.
							if err := fn(noopIndexWriter{}); err != nil {
								return err
							}
							close(releaseAck)
							<-ackFinished
							return injectErr
						default:
							return base.Apply(fn, lsn)
						}
					},
				}
				h.store.index = hook

				ackItems := []ColdItem{
					{QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(1), EnqueueSeq: 1},
					{QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(2), EnqueueSeq: 2},
				}
				ackErrCh := make(chan error, 1)
				go func() {
					ok, err := h.store.TryDeleteIndexedBatch(ctx, ackItems, 20, nil)
					close(ackFinished)
					if err != nil {
						ackErrCh <- err
						return
					}
					if !ok {
						ackErrCh <- errors.New("TryDeleteIndexedBatch returned false")
						return
					}
					ackErrCh <- nil
				}()

				<-ackCommitted
				go func() {
					delDone <- h.store.DeleteItemWithWALSeq(ctx, 1, 100, makeTestItemKey(3), 3, 21)
				}()

				if !failDelete {
					if err := <-delDone; err != nil {
						t.Fatalf("DeleteItemWithWALSeq failed: %v", err)
					}
					// While TryDeleteIndexedBatch is still paused, Pebble must already reflect both deletes (6 - 2 - 1 = 3).
					pebMan := readManifestFromBackend(t, base, segID)
					if pebMan.LiveCount != 3 || pebMan.LiveBytes != 300 || pebMan.DeadCount != 3 {
						t.Fatalf("Pebble manifest while ACK paused = %+v, want LiveCount=3 LiveBytes=300 DeadCount=3", pebMan)
					}
					close(releaseAck)
					if err := <-ackErrCh; err != nil {
						t.Fatal(err)
					}
					memMan, ok := h.store.SegmentManifest(segID)
					if !ok || memMan.LiveCount != 3 || memMan.LiveBytes != 300 || memMan.DeadCount != 3 {
						t.Fatalf("in-memory manifest = %+v (ok=%v), want LiveCount=3 LiveBytes=300 DeadCount=3", memMan, ok)
					}
				} else {
					if err := <-delDone; !errors.Is(err, injectErr) {
						t.Fatalf("expected injected error, got %v", err)
					}
					if err := <-ackErrCh; err != nil {
						t.Fatal(err)
					}
					// Rollback must preserve TryDeleteIndexedBatch's decrement (6 - 2 = 4).
					memMan, ok := h.store.SegmentManifest(segID)
					pebMan := readManifestFromBackend(t, base, segID)
					if !ok || memMan.LiveCount != 4 || memMan.LiveBytes != 400 || memMan.DeadCount != 2 {
						t.Fatalf("in-memory manifest after rollback = %+v (ok=%v), want LiveCount=4 LiveBytes=400 DeadCount=2", memMan, ok)
					}
					if pebMan.LiveCount != 4 || pebMan.LiveBytes != 400 || pebMan.DeadCount != 2 {
						t.Fatalf("Pebble manifest after rollback = %+v, want LiveCount=4 LiveBytes=400 DeadCount=2", pebMan)
					}
				}
			})
		}
	})

	t.Run("relocate_shared_dst_seg_commit_and_rollback", func(t *testing.T) {
		for _, failReloc := range []bool{false, true} {
			name := "commit"
			if failReloc {
				name = "rollback"
			}
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
					c.DisableAutoSSTFlush = true
				})
				defer h.close()

				// Create seg1 with 2 live items that will be relocated.
				for seq := uint64(1); seq <= 2; seq++ {
					if _, err := h.store.PutDirectCold(ctx, SpillEntry{
						QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(seq),
						EnqueueSeq: seq, WALSeq: seq, EncodedLen: 100, Payload: makePayload(seq, 100),
					}); err != nil {
						t.Fatal(err)
					}
				}
				if err := h.store.FlushAndSeal(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					t.Fatal(err)
				}
				srcSegID := h.clog.ListSegments()[0].SegmentID

				base := h.store.index
				var spilledOnce sync.Once
				var getCount int
				ackCommitted := make(chan struct{})
				releaseAck := make(chan struct{})
				ackFinished := make(chan struct{})
				ackErrCh := make(chan error, 1)
				injectErr := errors.New("injected relocate apply failure")
				var interceptApply bool
				var applyPhase int
				var hook *hookIndexBackend

				hook = &hookIndexBackend{
					IndexBackend: base,
					onGet: func(key []byte) {
						// When RelocateSegment reads the 2nd item of srcSeg, dstSeg is open and has item 1.
						// Spill 3 more items into the same open dstSeg so dstSeg is shared.
						if len(key) > 0 && key[0] == FamilyExactItem {
							hook.mu.Lock()
							getCount++
							n := getCount
							hook.mu.Unlock()
							if n == 2 {
								spilledOnce.Do(func() {
									for seq := uint64(10); seq <= 12; seq++ {
										if err := h.store.Spill(ctx, SpillEntry{
											QueueID: 2, AtMS: 100, ItemKey: makeTestItemKey(seq),
											EnqueueSeq: seq, WALSeq: seq, EncodedLen: 100, Payload: makePayload(seq, 100),
										}); err != nil {
											t.Errorf("concurrent Spill: %v", err)
										}
									}
									if err := h.store.FlushSpillBuffers(ctx); err != nil {
										t.Errorf("FlushSpillBuffers: %v", err)
									}
								})
							}
						}
					},
					onApply: func(_ int, fn func(IndexWriter) error, lsn uint64) error {
						hook.mu.Lock()
						active := interceptApply
						var phase int
						if active {
							applyPhase++
							phase = applyPhase
						}
						hook.mu.Unlock()
						if !active {
							return base.Apply(fn, lsn)
						}
						switch phase {
						case 1:
							// TryDeleteIndexedBatch on shared dstSeg commits in Pebble, then pauses before ack.go:216.
							if err := base.Apply(fn, lsn); err != nil {
								return err
							}
							close(ackCommitted)
							<-releaseAck
							return nil
						case 2:
							// RelocateSegment Step 4 Apply.
							if !failReloc {
								return base.Apply(fn, lsn)
							}
							if err := fn(noopIndexWriter{}); err != nil {
								return err
							}
							close(releaseAck)
							<-ackFinished
							return injectErr
						default:
							return base.Apply(fn, lsn)
						}
					},
				}
				h.store.index = hook

				var dstSegID uint64
				h.store.metaMu.Lock()
				h.store.beforeRelocApplyHook = func(ctx context.Context, _ uint64, dstSegIDs []uint64) error {
					if len(dstSegIDs) != 1 {
						return fmt.Errorf("expected 1 dstSeg, got %v", dstSegIDs)
					}
					dstSegID = dstSegIDs[0]
					// Index the 3 concurrently spilled items on dstSeg so dstSeg has LiveCount=3 in Pebble.
					if _, err := h.store.FlushPendingSST(ctx); err != nil {
						return err
					}
					// Activate interception for TryDeleteIndexedBatch + RelocateSegment Apply.
					hook.mu.Lock()
					interceptApply = true
					hook.mu.Unlock()

					ackItems := []ColdItem{
						{QueueID: 2, AtMS: 100, ItemKey: makeTestItemKey(10), EnqueueSeq: 10},
						{QueueID: 2, AtMS: 100, ItemKey: makeTestItemKey(11), EnqueueSeq: 11},
					}
					go func() {
						ok, err := h.store.TryDeleteIndexedBatch(ctx, ackItems, 30, nil)
						close(ackFinished)
						if err != nil {
							ackErrCh <- err
							return
						}
						if !ok {
							ackErrCh <- errors.New("TryDeleteIndexedBatch on shared dstSeg returned false")
							return
						}
						ackErrCh <- nil
					}()
					<-ackCommitted
					return nil
				}
				h.store.metaMu.Unlock()

				_, relocErr := h.store.RelocateSegment(ctx, srcSegID)
				if !failReloc {
					if relocErr != nil {
						t.Fatalf("RelocateSegment failed: %v", relocErr)
					}
					// While TryDeleteIndexedBatch is paused, Pebble dstSeg must have 3 + 2 - 2 = 3 live items.
					pebMan := readManifestFromBackend(t, base, dstSegID)
					if pebMan.LiveCount != 3 || pebMan.LiveBytes != 300 || pebMan.DeadCount != 2 {
						t.Fatalf("Pebble dstSeg manifest while ACK paused = %+v, want LiveCount=3 LiveBytes=300 DeadCount=2", pebMan)
					}
					close(releaseAck)
					if err := <-ackErrCh; err != nil {
						t.Fatal(err)
					}
					memMan, ok := h.store.SegmentManifest(dstSegID)
					if !ok || memMan.LiveCount != 3 || memMan.LiveBytes != 300 || memMan.DeadCount != 2 {
						t.Fatalf("in-memory dstSeg manifest = %+v (ok=%v), want LiveCount=3 LiveBytes=300 DeadCount=2", memMan, ok)
					}
				} else {
					if !errors.Is(relocErr, injectErr) {
						t.Fatalf("expected injected relocate error, got %v", relocErr)
					}
					if err := <-ackErrCh; err != nil {
						t.Fatal(err)
					}
					// Rollback of dstSeg must keep TryDeleteIndexedBatch's decrement (3 - 2 = 1).
					memMan, ok := h.store.SegmentManifest(dstSegID)
					pebMan := readManifestFromBackend(t, base, dstSegID)
					if !ok || memMan.LiveCount != 1 || memMan.LiveBytes != 100 || memMan.DeadCount != 2 {
						t.Fatalf("in-memory dstSeg manifest after rollback = %+v (ok=%v), want LiveCount=1 LiveBytes=100 DeadCount=2", memMan, ok)
					}
					if pebMan.LiveCount != 1 || pebMan.LiveBytes != 100 || pebMan.DeadCount != 2 {
						t.Fatalf("Pebble dstSeg manifest after rollback = %+v, want LiveCount=1 LiveBytes=100 DeadCount=2", pebMan)
					}
				}
			})
		}
	})
}

type countingIterBackend struct {
	IndexBackend
	mu     sync.Mutex
	seeks  int
	nexts  int
	last   []byte
	nonAsc bool
}

func (b *countingIterBackend) NewIter(lo, hi []byte) (IndexIter, error) {
	it, err := b.IndexBackend.NewIter(lo, hi)
	if err != nil {
		return nil, err
	}
	return &countingIter{IndexIter: it, parent: b}, nil
}

func (b *countingIterBackend) counts() (seeks, nexts int, nonAsc bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seeks, b.nexts, b.nonAsc
}

func (b *countingIterBackend) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seeks = 0
	b.nexts = 0
	b.last = nil
	b.nonAsc = false
}

type countingIter struct {
	IndexIter
	parent *countingIterBackend
}

func (it *countingIter) SeekGE(key []byte) bool {
	it.parent.mu.Lock()
	it.parent.seeks++
	if it.parent.last != nil && bytes.Compare(key, it.parent.last) <= 0 {
		it.parent.nonAsc = true
	}
	it.parent.last = append(it.parent.last[:0], key...)
	it.parent.mu.Unlock()
	return it.IndexIter.SeekGE(key)
}

func (it *countingIter) Next() bool {
	it.parent.mu.Lock()
	it.parent.nexts++
	it.parent.mu.Unlock()
	ok := it.IndexIter.Next()
	if ok {
		k := it.IndexIter.LogicalKey()
		it.parent.mu.Lock()
		it.parent.last = append(it.parent.last[:0], k...)
		it.parent.mu.Unlock()
	}
	return ok
}

func TestTryDeleteIndexedBatchOrderedPass(t *testing.T) {
	t.Run("unsorted_multi_queue_multi_atms", func(t *testing.T) {
		for _, usePebble := range []bool{true, false} {
			name := "mem"
			if usePebble {
				name = "pebble"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				h := newTestHarness(t, usePebble, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
					c.DisableAutoSSTFlush = true
				})
				defer h.close()

				// Seed items across 3 queues and negative/positive AtMS values,
				// keeping extra survivor items so both decrement and delete
				// eligibility transitions are exercised.
				type seedSpec struct {
					q     uint64
					atMS  int64
					seq   uint64
					group uint64
					ack   bool
				}
				specs := []seedSpec{
					{q: 3, atMS: 500, seq: 1, group: 11, ack: true},
					{q: 1, atMS: -100, seq: 2, group: 12, ack: true},
					{q: 2, atMS: 200, seq: 3, group: 13, ack: true},
					{q: 1, atMS: 200, seq: 4, group: 12, ack: true},
					{q: 3, atMS: -100, seq: 5, group: 11, ack: true},
					{q: 2, atMS: 500, seq: 6, group: 13, ack: true},
					{q: 1, atMS: -100, seq: 7, group: 12, ack: true},
					// Survivors sharing eligibility buckets with acked items.
					{q: 1, atMS: -100, seq: 8, group: 12, ack: false},
					{q: 2, atMS: 500, seq: 9, group: 13, ack: false},
				}
				var ackBatch []ColdItem
				for _, sp := range specs {
					key := makeTestItemKey(sp.seq)
					if _, err := h.store.PutDirectCold(ctx, SpillEntry{
						QueueID: sp.q, AtMS: sp.atMS, ItemKey: key,
						EnqueueSeq: sp.seq, WALSeq: sp.seq, GroupID: makeTestGroupID(sp.group),
						EncodedLen: 128, Payload: makePayload(sp.seq, 128),
					}); err != nil {
						t.Fatal(err)
					}
					if sp.ack {
						ackBatch = append(ackBatch, ColdItem{
							QueueID: sp.q, AtMS: sp.atMS, ItemKey: key, EnqueueSeq: sp.seq,
						})
					}
				}
				if err := h.store.FlushAndSeal(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					t.Fatal(err)
				}

				var counter *countingIterBackend
				if usePebble {
					counter = &countingIterBackend{IndexBackend: h.store.index}
					h.store.index = counter
				}

				tombstoneCalled := false
				ok, err := h.store.TryDeleteIndexedBatch(ctx, ackBatch, 100, func(IndexWriter) error {
					tombstoneCalled = true
					return nil
				})
				if err != nil || !ok || !tombstoneCalled {
					t.Fatalf("TryDeleteIndexedBatch = (%v, %v), tombstoneCalled=%v", ok, err, tombstoneCalled)
				}
				if counter != nil {
					seeks, _, nonAsc := counter.counts()
					if nonAsc {
						t.Fatal("iterator SeekGE keys were not strictly ascending")
					}
					if seeks == 0 {
						t.Fatal("expected iterator to be used on Pebble backend")
					}
				}

				// Acked items are gone; survivors remain intact.
				for _, sp := range specs {
					_, found, err := h.store.LookupExactItem(ctx, sp.q, makeTestItemKey(sp.seq), sp.seq)
					if err != nil {
						t.Fatal(err)
					}
					if sp.ack && found {
						t.Fatalf("acked item seq=%d still present", sp.seq)
					}
					if !sp.ack && !found {
						t.Fatalf("survivor item seq=%d missing", sp.seq)
					}
				}

				// Eligibility should contain only the two survivor buckets with count=1.
				eligs, err := h.store.ScanDueEligibility(ctx, 1000, 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(eligs) != 2 {
					t.Fatalf("expected 2 remaining eligibility entries, got %+v", eligs)
				}
				if eligs[0].AtMS != -100 || eligs[0].QueueID != 1 || eligs[0].Count != 1 {
					t.Fatalf("unexpected eligibility[0]: %+v", eligs[0])
				}
				if eligs[1].AtMS != 500 || eligs[1].QueueID != 2 || eligs[1].Count != 1 {
					t.Fatalf("unexpected eligibility[1]: %+v", eligs[1])
				}

				// Verify manifest and DB counts reflect 2 remaining survivors.
				segID := h.clog.ListSegments()[0].SegmentID
				man, hasMan := h.store.SegmentManifest(segID)
				if !hasMan || man.LiveCount != 2 || man.DeadCount != 7 || man.LiveBytes != 256 {
					t.Fatalf("manifest = %+v (ok=%v), want LiveCount=2 DeadCount=7 LiveBytes=256", man, hasMan)
				}
				h.store.metaMu.Lock()
				q1, q2, q3 := h.store.dbQueueCount[1], h.store.dbQueueCount[2], h.store.dbQueueCount[3]
				b1, b2, b3 := h.store.queueBacklogBytes[1], h.store.queueBacklogBytes[2], h.store.queueBacklogBytes[3]
				h.store.metaMu.Unlock()
				if q1 != 1 || q2 != 1 || q3 != 0 || b1 != 128 || b2 != 128 || b3 != 0 {
					t.Fatalf("counts mismatch: q=(%d,%d,%d) backlog=(%d,%d,%d)", q1, q2, q3, b1, b2, b3)
				}
			})
		}
	})

	t.Run("intervening_keys_exceeding_maxNextSteps_falls_back_to_SeekGE", func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, true, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		// Insert 30 ordered items in one queue/AtMS so item 1 and item 25 have
		// 23 (> maxNextSteps=8) intervening keys between them in both 0x79 and 0x7B.
		const total = 30
		for seq := uint64(1); seq <= total; seq++ {
			key := makeOrderedItemKey(0, seq)
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: 1, AtMS: 1000, ItemKey: key,
				EnqueueSeq: seq, WALSeq: seq, EncodedLen: 128, Payload: makePayload(seq, 128),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}

		counter := &countingIterBackend{IndexBackend: h.store.index}
		h.store.index = counter

		ackBatch := []ColdItem{
			{QueueID: 1, AtMS: 1000, ItemKey: makeOrderedItemKey(0, 1), EnqueueSeq: 1},
			{QueueID: 1, AtMS: 1000, ItemKey: makeOrderedItemKey(0, 25), EnqueueSeq: 25},
		}
		ok, err := h.store.TryDeleteIndexedBatch(ctx, ackBatch, 200, nil)
		if err != nil || !ok {
			t.Fatalf("TryDeleteIndexedBatch = (%v, %v), want (true, nil)", ok, err)
		}
		seeks, nexts, nonAsc := counter.counts()
		if nonAsc {
			t.Fatal("SeekGE keys were not strictly ascending")
		}
		// Pass 1: initial SeekGE(order 1), 8 Nexts + SeekGE(order 25).
		// Pass 2: 5 remaining order keys + 1 Next lands on 0x7A (0 seeks).
		// Pass 3: 1 Next lands on exact 1, then 8 Nexts + SeekGE(exact 25).
		// Total: 3 seeks (initial + 2 fallbacks) and 23 Nexts.
		if seeks != 3 || nexts != 23 {
			t.Fatalf("expected 3 seeks and 23 nexts (2 SeekGE fallbacks), got seeks=%d nexts=%d", seeks, nexts)
		}

		// Intervening keys 2..24 and 26..30 must remain intact.
		for seq := uint64(1); seq <= total; seq++ {
			_, found, err := h.store.LookupExactItem(ctx, 1, makeOrderedItemKey(0, seq), seq)
			if err != nil {
				t.Fatal(err)
			}
			want := seq != 1 && seq != 25
			if found != want {
				t.Fatalf("seq=%d found=%v want=%v", seq, found, want)
			}
		}
		eligs, err := h.store.ScanDueEligibility(ctx, 1000, 10)
		if err != nil || len(eligs) != 1 || eligs[0].Count != total-2 {
			t.Fatalf("eligibility = %+v err=%v, want count=%d", eligs, err, total-2)
		}
	})

	t.Run("missing_key_overshoot_returns_false_with_zero_partial_writes", func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, true, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		// Seed keys 1, 2, 4, 5 (key 3 is absent so Next() from key 2 lands on key 4 > key 3).
		present := []uint64{1, 2, 4, 5}
		for _, seq := range present {
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: 1, AtMS: 1000, ItemKey: makeOrderedItemKey(0, seq),
				EnqueueSeq: seq, WALSeq: seq, GroupID: makeTestGroupID(77),
				EncodedLen: 128, Payload: makePayload(seq, 128),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}
		segID := h.clog.ListSegments()[0].SegmentID
		manBefore, _ := h.store.SegmentManifest(segID)

		counter := &countingIterBackend{IndexBackend: h.store.index}
		h.store.index = counter

		batch := []ColdItem{
			{QueueID: 1, AtMS: 1000, ItemKey: makeOrderedItemKey(0, 1), EnqueueSeq: 1},
			{QueueID: 1, AtMS: 1000, ItemKey: makeOrderedItemKey(0, 2), EnqueueSeq: 2},
			{QueueID: 1, AtMS: 1000, ItemKey: makeOrderedItemKey(0, 3), EnqueueSeq: 3}, // missing
			{QueueID: 1, AtMS: 1000, ItemKey: makeOrderedItemKey(0, 4), EnqueueSeq: 4},
		}
		ok, err := h.store.TryDeleteIndexedBatch(ctx, batch, 300, func(IndexWriter) error {
			t.Fatal("tombstones callback must not run when a key is missing")
			return nil
		})
		if err != nil || ok {
			t.Fatalf("TryDeleteIndexedBatch = (%v, %v), want (false, nil)", ok, err)
		}
		seeks, nexts, nonAsc := counter.counts()
		if nonAsc {
			t.Fatal("SeekGE keys were not strictly ascending")
		}
		// Only 1 initial SeekGE for key 1, then Next() to key 2, then Next() overshoots to key 4 (> key 3) with zero extra SeekGE.
		if seeks != 1 || nexts != 2 {
			t.Fatalf("expected 1 SeekGE and 2 Nexts on overshoot, got seeks=%d nexts=%d", seeks, nexts)
		}

		// Verify zero partial writes across 0x79, 0x7A, 0x7B, manifest, and counters.
		orderItems, err := h.store.ScanDueOrder(ctx, 1, 1000, 10)
		if err != nil || len(orderItems) != len(present) {
			t.Fatalf("order items after rejected batch = %d err=%v, want %d", len(orderItems), err, len(present))
		}
		for _, seq := range present {
			if _, found, err := h.store.LookupExactItem(ctx, 1, makeOrderedItemKey(0, seq), seq); err != nil || !found {
				t.Fatalf("present item seq=%d lost after rejected batch: found=%v err=%v", seq, found, err)
			}
		}
		eligs, err := h.store.ScanDueEligibility(ctx, 1000, 10)
		if err != nil || len(eligs) != 1 || eligs[0].Count != uint32(len(present)) {
			t.Fatalf("eligibility changed after rejected batch: %+v err=%v", eligs, err)
		}
		manAfter, _ := h.store.SegmentManifest(segID)
		if manAfter != manBefore {
			t.Fatalf("manifest changed after rejected batch: got %+v want %+v", manAfter, manBefore)
		}
	})

	t.Run("cross_queue_duplicate_item_key_rejected", func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, true, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		dupKey := makeTestItemKey(42)
		otherKey := makeTestItemKey(99)
		entries := []SpillEntry{
			{QueueID: 1, AtMS: 100, ItemKey: dupKey, EnqueueSeq: 1, WALSeq: 1, EncodedLen: 128, Payload: makePayload(1, 128)},
			{QueueID: 2, AtMS: 200, ItemKey: dupKey, EnqueueSeq: 2, WALSeq: 2, EncodedLen: 128, Payload: makePayload(2, 128)},
			{QueueID: 3, AtMS: 300, ItemKey: otherKey, EnqueueSeq: 3, WALSeq: 3, EncodedLen: 128, Payload: makePayload(3, 128)},
		}
		for _, e := range entries {
			if _, err := h.store.PutDirectCold(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}

		// Test both non-adjacent and adjacent cross-queue duplicate ItemKeys.
		batches := [][]ColdItem{
			{
				{QueueID: 1, AtMS: 100, ItemKey: dupKey, EnqueueSeq: 1},
				{QueueID: 3, AtMS: 300, ItemKey: otherKey, EnqueueSeq: 3},
				{QueueID: 2, AtMS: 200, ItemKey: dupKey, EnqueueSeq: 2},
			},
			{
				{QueueID: 1, AtMS: 100, ItemKey: dupKey, EnqueueSeq: 1},
				{QueueID: 2, AtMS: 200, ItemKey: dupKey, EnqueueSeq: 2},
			},
		}
		for i, batch := range batches {
			ok, err := h.store.TryDeleteIndexedBatch(ctx, batch, 400+uint64(i), func(IndexWriter) error {
				t.Fatal("tombstones callback must not run on duplicate ItemKey")
				return nil
			})
			if err != nil || ok {
				t.Fatalf("case %d: TryDeleteIndexedBatch = (%v, %v), want (false, nil)", i, ok, err)
			}
		}

		// All 3 items must remain indexed.
		for _, e := range entries {
			if _, found, err := h.store.LookupExactItem(ctx, e.QueueID, e.ItemKey, e.EnqueueSeq); err != nil || !found {
				t.Fatalf("item q=%d seq=%d lost: found=%v err=%v", e.QueueID, e.EnqueueSeq, found, err)
			}
		}
	})

	t.Run("batch_exceeding_stack_cap_heap_fallback", func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, true, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()

		const total = ackStackCap + 12
		batch := make([]ColdItem, 0, total)
		for seq := uint64(1); seq <= total; seq++ {
			q := 1 + (seq % 3)
			at := int64(1000 + (seq%4)*10)
			key := makeTestItemKey(seq)
			if _, err := h.store.PutDirectCold(ctx, SpillEntry{
				QueueID: q, AtMS: at, ItemKey: key,
				EnqueueSeq: seq, WALSeq: seq, EncodedLen: 128, Payload: makePayload(seq, 128),
			}); err != nil {
				t.Fatal(err)
			}
			batch = append(batch, ColdItem{QueueID: q, AtMS: at, ItemKey: key, EnqueueSeq: seq})
		}
		if err := h.store.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := h.store.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}

		ok, err := h.store.TryDeleteIndexedBatch(ctx, batch, 500, nil)
		if err != nil || !ok {
			t.Fatalf("TryDeleteIndexedBatch(%d items) = (%v, %v), want (true, nil)", total, ok, err)
		}
		eligs, err := h.store.ScanDueEligibility(ctx, 2000, 100)
		if err != nil || len(eligs) != 0 {
			t.Fatalf("expected all eligibility entries drained, got %+v err=%v", eligs, err)
		}
	})
}

func TestSeekForwardEdgeCases(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	for _, seq := range []uint64{1, 3, 20} {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: 100, ItemKey: makeOrderedItemKey(0, seq),
			EnqueueSeq: seq, WALSeq: seq, EncodedLen: 64, Payload: makePayload(seq, 64),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.store.FlushAndSeal(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}

	counter := &countingIterBackend{IndexBackend: h.store.index}
	it, err := counter.NewIter([]byte{FamilyOrder}, []byte{FamilyExactItem + 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = it.Close() }()

	positioned := false
	var kbuf [OrderKeyLen]byte

	// Initial SeekGE hits seq=1.
	if _, err := seekForward(it, &positioned, EncodeOrderKey(&kbuf, 1, 100, makeOrderedItemKey(0, 1))); err != nil {
		t.Fatalf("seekForward(1): %v", err)
	}
	// Exact hit when already positioned on target (cmp == 0): zero SeekGE, zero Next.
	counter.reset()
	if _, err := seekForward(it, &positioned, EncodeOrderKey(&kbuf, 1, 100, makeOrderedItemKey(0, 1))); err != nil {
		t.Fatalf("seekForward(1 repeat): %v", err)
	}
	if seeks, nexts, _ := counter.counts(); seeks != 0 || nexts != 0 {
		t.Fatalf("cmp==0 expected 0 seeks, 0 nexts; got seeks=%d nexts=%d", seeks, nexts)
	}

	// Next() steps to seq=3, overshooting missing seq=2 (returns errNotIndexed, positioned stays on seq=3).
	counter.reset()
	if _, err := seekForward(it, &positioned, EncodeOrderKey(&kbuf, 1, 100, makeOrderedItemKey(0, 2))); !errors.Is(err, errNotIndexed) {
		t.Fatalf("seekForward(2) = %v, want errNotIndexed", err)
	}
	if seeks, nexts, _ := counter.counts(); seeks != 0 || nexts != 1 {
		t.Fatalf("overshoot expected 0 seeks, 1 next; got seeks=%d nexts=%d", seeks, nexts)
	}

	// Asking for seq=2 again while already at seq=3 hits cmp > 0 immediately (0 seeks, 0 nexts).
	counter.reset()
	if _, err := seekForward(it, &positioned, EncodeOrderKey(&kbuf, 1, 100, makeOrderedItemKey(0, 2))); !errors.Is(err, errNotIndexed) {
		t.Fatalf("seekForward(2 cmp>0) = %v, want errNotIndexed", err)
	}
	if seeks, nexts, _ := counter.counts(); seeks != 0 || nexts != 0 {
		t.Fatalf("cmp>0 expected 0 seeks, 0 nexts; got seeks=%d nexts=%d", seeks, nexts)
	}

	// Asking for seq=3 hits cmp == 0 directly with 0 seeks, 0 nexts.
	counter.reset()
	if _, err := seekForward(it, &positioned, EncodeOrderKey(&kbuf, 1, 100, makeOrderedItemKey(0, 3))); err != nil {
		t.Fatalf("seekForward(3): %v", err)
	}
	if seeks, nexts, _ := counter.counts(); seeks != 0 || nexts != 0 {
		t.Fatalf("seq=3 hit expected 0 seeks, 0 nexts; got seeks=%d nexts=%d", seeks, nexts)
	}
}

func BenchmarkTryDeleteIndexedBatch32(b *testing.B) {
	const (
		batchSize   = 32
		poolBatches = 64
		poolItems   = batchSize * poolBatches
	)
	for _, tc := range []struct {
		name       string
		multiQueue bool
	}{
		{name: "same_queue_same_atms", multiQueue: false},
		{name: "multi_queue_unsorted", multiQueue: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := context.Background()
			h := newBenchHarness(b)
			defer h.close()

			var nextSeq uint64 = 1
			var walSeq uint64 = 100_000_000
			var batches [][]ColdItem

			refill := func() {
				batches = batches[:0]
				if !tc.multiQueue {
					const qID uint64 = 1
					atMS := int64(1000 + nextSeq)
					for range poolItems {
						seq := nextSeq
						nextSeq++
						key := makeOrderedItemKey(0, seq)
						if _, err := h.store.PutDirectCold(ctx, SpillEntry{
							QueueID: qID, AtMS: atMS, ItemKey: key,
							EnqueueSeq: seq, WALSeq: seq, EncodedLen: 128, Payload: makePayload(seq, 128),
						}); err != nil {
							b.Fatalf("PutDirectCold: %v", err)
						}
					}
					if err := h.store.FlushAndSync(ctx); err != nil {
						b.Fatalf("FlushAndSync: %v", err)
					}
					if _, err := h.store.FlushPendingSST(ctx); err != nil {
						b.Fatalf("FlushPendingSST: %v", err)
					}
					scanned, err := h.store.ScanDueOrder(ctx, qID, atMS, poolItems)
					if err != nil || len(scanned) != poolItems {
						b.Fatalf("ScanDueOrder got %d err=%v", len(scanned), err)
					}
					for start := 0; start < len(scanned); start += batchSize {
						batches = append(batches, scanned[start:start+batchSize])
					}
					return
				}

				// Multi-queue, multi-AtMS unsorted batches.
				const queues = 4
				baseAt := int64(1000 + nextSeq)
				all := make([]ColdItem, 0, poolItems)
				for i := range poolItems {
					seq := nextSeq
					nextSeq++
					q := 1 + uint64(i%queues)
					atMS := baseAt + int64((i/queues)%4)*10
					key := makeTestItemKey(seq)
					if _, err := h.store.PutDirectCold(ctx, SpillEntry{
						QueueID: q, AtMS: atMS, ItemKey: key,
						EnqueueSeq: seq, WALSeq: seq, EncodedLen: 128, Payload: makePayload(seq, 128),
					}); err != nil {
						b.Fatalf("PutDirectCold: %v", err)
					}
					all = append(all, ColdItem{QueueID: q, AtMS: atMS, ItemKey: key, EnqueueSeq: seq})
				}
				if err := h.store.FlushAndSync(ctx); err != nil {
					b.Fatalf("FlushAndSync: %v", err)
				}
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					b.Fatalf("FlushPendingSST: %v", err)
				}
				for start := 0; start < len(all); start += batchSize {
					batches = append(batches, all[start:start+batchSize])
				}
			}

			refill()
			idx := 0
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if idx >= len(batches) {
					b.StopTimer()
					refill()
					idx = 0
					b.StartTimer()
				}
				walSeq++
				ok, err := h.store.TryDeleteIndexedBatch(ctx, batches[idx], walSeq, nil)
				if err != nil || !ok {
					b.Fatalf("TryDeleteIndexedBatch = (%v, %v)", ok, err)
				}
				idx++
			}
		})
	}
}
