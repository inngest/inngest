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
				b.Add(1, key(i))
			}
			fp := 0
			for i := range uint64(n) {
				if !b.MayContain(1, key(i)) {
					t.Fatalf("missing key %d", i)
				}
				if b.MayContain(1, key(i+n)) {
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
	h.store.bloom.Load().Add(1, miss)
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
	t.Run("nearly_empty_compacts_immediately", func(t *testing.T) {
		h := newTestHarness(t, false, 1<<20, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
			c.DisableAutoSSTFlush = true
		})
		defer h.close()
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
		for seq := uint64(1); seq <= 98; seq++ {
			if err := h.store.DeleteItem(ctx, 1, 1, makeTestItemKey(seq), seq); err != nil {
				t.Fatal(err)
			}
		}
		// 98%-dead segment (< 5% live ratio) compacts without waiting for RelocateIdleAge.
		st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
		if err != nil || st.RelocatedSegments != 1 {
			t.Fatalf("expected 98%%-dead segment compacted, got %+v err %v", st, err)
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
		for seq := uint64(1); seq <= 20; seq++ {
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
		for seq := uint64(1); seq <= 12; seq++ {
			if err := h.store.DeleteItem(ctx, 1, 1, makeTestItemKey(seq), seq); err != nil {
				t.Fatal(err)
			}
		}
		// First sample records firstSeen at T=0 with 8 live items (~20% live ratio).
		st, err := h.store.RunMaintenanceGC(ctx, MaintenanceGCConfig{RelocateIdleAge: 10 * time.Second})
		if err != nil || st.RelocatedSegments != 0 {
			t.Fatalf("initial tick expected wait, got %+v err %v", st, err)
		}
		// Trickle-delete 1 item every 9s (< RelocateIdleAge=10s) so since keeps resetting.
		relocated := false
		for i := uint64(13); i <= 19; i++ {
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
		if _, ok, err := h.store.LookupExactItem(ctx, 1, makeTestItemKey(20), 20); err != nil || !ok {
			t.Fatalf("lost survivor 20: ok=%v err=%v", ok, err)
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
	for _, cancelMode := range []string{"group", "bulk"} {
		t.Run(cancelMode, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
			})
			defer h.close()

			for seq := uint64(1); seq <= 4; seq++ {
				groupHash := uint64(101)
				if seq >= 3 {
					groupHash = 202
				}
				if _, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(seq),
					EnqueueSeq: seq, WALSeq: seq, GroupIDHash: groupHash,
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
			if cancelMode == "group" {
				if err := h.store.CancelGroup(ctx, 1, 101, 2); err != nil {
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

			// Reopen so recoverFromIndex sets LiveCount=2 (excluding canceled items 1 and 2).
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
			if !ok || man.LiveCount != 2 {
				t.Fatalf("expected LiveCount=2 after reopen, got %+v ok=%v", man, ok)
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
			if !ok || manAfter.LiveCount != 2 || manAfter.LiveBytes != man.LiveBytes {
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
			if !ok || manFinal.LiveCount != 0 {
				t.Fatalf("expected LiveCount=0 after live batch, got %+v ok=%v", manFinal, ok)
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
