package coldstore

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

type eligibilityProbe struct {
	IndexBackend
	beforeIngest func()
	afterIngest  error
	failure      error
	applies      int
}

func (b *eligibilityProbe) IngestSortedSST(ctx context.Context, it pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	b.beforeIngest()
	stats, err := b.IndexBackend.IngestSortedSST(ctx, it, opts)
	if err == nil {
		b.failure = b.afterIngest
	}
	return stats, err
}

func (b *eligibilityProbe) Apply(fn func(IndexWriter) error, lsn uint64) error {
	b.applies++
	if b.failure != nil {
		return b.failure
	}
	return b.IndexBackend.Apply(fn, lsn)
}

func TestRecoverEligibilityAfterAckOverlapsSST(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()
	put := func(qid, seq uint64) ColdItem {
		it := ColdItem{QueueID: qid, AtMS: 100, ItemKey: makeTestItemKey(seq), EnqueueSeq: seq}
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{QueueID: qid, AtMS: it.AtMS, ItemKey: it.ItemKey,
			EnqueueSeq: seq, WALSeq: seq, EncodedLen: 80, Payload: makePayload(seq, 80)}); err != nil {
			t.Fatal(err)
		}
		return it
	}
	ack := []ColdItem{put(1, 1), put(2, 2)}
	put(2, 3)
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}
	put(1, 4)
	put(2, 5)
	put(3, 6)

	// the ACK removes one eligibility key and decrements the other
	// after both counts have already been included in the SST.
	stop := errors.New("stop before eligibility repair")
	h.store.index = &eligibilityProbe{IndexBackend: h.store.index, beforeIngest: func() {
		ok, err := h.store.TryDeleteIndexedBatch(ctx, ack, 7, func(IndexWriter) error { return nil })
		if err != nil || !ok {
			t.Fatalf("indexed ACK %v %v", ok, err)
		}
		if err := h.store.FlushIndex(ctx); err != nil {
			t.Fatal(err)
		}
	}, afterIngest: stop}
	if _, err := h.store.FlushPendingSST(ctx); !errors.Is(err, stop) {
		t.Fatalf("expected interrupted repair, got %v", err)
	}
	want := []EligibilityEntry{
		{QueueID: 1, AtMS: 100, Count: 1, MinEnqueueSeq: 4, MaxEnqueueSeq: 4},
		{QueueID: 2, AtMS: 100, Count: 2, MinEnqueueSeq: 3, MaxEnqueueSeq: 5},
		{QueueID: 3, AtMS: 100, Count: 1, MinEnqueueSeq: 6, MaxEnqueueSeq: 6},
	}
	for i := range 2 {
		h.fs.Crash(sim.PowerLossDropAll)
		if err := h.memPool.DBForGroup(1).Crash(); err != nil {
			t.Fatal(err)
		}
		cl, err := coldlog.Open(coldlog.Config{FS: h.fs, Clock: h.clk, IOPool: h.ioPool,
			PartitionID: 1, Epoch: uint64(2 + i), SegmentTargetBytes: 128 << 10})
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		part, err := h.memPool.OpenPartition(1, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer part.Close()
		before := part.Meta()
		probe := &eligibilityProbe{IndexBackend: NewMemBackend(part)}
		cfg := Config{ColdLog: cl, Mem: part, Index: probe, Clock: h.clk}
		if i == 0 {
			var k [EligibilityKeyLen]byte
			if _, ok, err := probe.Get(EncodeEligibilityKey(&k, 100, 1)); err != nil || ok {
				t.Fatalf("expected missing eligibility, found %v %v", ok, err)
			}
			probe.failure = stop
			if _, err := Open(cfg); !errors.Is(err, stop) {
				t.Fatalf("open with failed repair %v", err)
			}
			probe.failure = nil
		}
		s, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if part.Meta() != before || (i == 1 && probe.applies != 0) {
			t.Fatalf("restart %d changed metadata or repeated repair, applies %d", i, probe.applies)
		}
		if got, err := s.ScanDueEligibility(ctx, 100, 10); err != nil || !slices.Equal(got, want) {
			t.Fatalf("restart %d eligibility %+v %v", i, got, err)
		}
		for _, el := range want {
			got, err := s.ScanDueOrder(ctx, el.QueueID, 100, 10)
			if err != nil || len(got) != int(el.Count) {
				t.Fatalf("order %+v %v", got, err)
			}
			for _, item := range got {
				if item.EnqueueSeq <= 2 {
					t.Fatalf("ACKed item returned %+v", item)
				}
			}
		}
	}
}

func TestRecoverEligibilitySharedOrderAndFrozen(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 0, coldlog.ReadBufferPoolConfig{}, nil)
	defer h.close()
	for _, seq := range []uint64{1, 2} {
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{QueueID: 1, AtMS: 0, ItemKey: makeTestItemKey(1),
			EnqueueSeq: seq, WALSeq: seq, EncodedLen: 64, Payload: makePayload(seq, 64)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}
	for _, frozen := range []bool{false, true} {
		if err := h.store.Close(); err != nil {
			t.Fatal(err)
		}
		if frozen {
			if err := h.pebPart.ApplyControlMeta(pebblepool.PartitionMeta{State: pebblepool.StateFrozen,
				AppliedPartitionSeq: 2, FrozenAtSeq: 2, FrozenEpoch: 1}, 2); err != nil {
				t.Fatal(err)
			}
		}
		probe := &eligibilityProbe{IndexBackend: NewPebbleBackend(h.pebPart)}
		s, err := Open(Config{ColdLog: h.clog, Pebble: h.pebPart, Index: probe, Clock: h.clk})
		if err != nil {
			t.Fatal(err)
		}
		h.store = s
		if got, err := s.ScanDueEligibility(ctx, 100, 10); err != nil || len(got) != 1 || got[0].Count != 1 || probe.applies != 0 {
			t.Fatalf("frozen %v, applies %d eligibility %+v %v", frozen, probe.applies, got, err)
		}
	}
}

func TestRecoverEligibilityMultiAtMSMissingAndOvercount(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	put := func(atMS int64, seq uint64) {
		t.Helper()
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: atMS, ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, EncodedLen: 80, Payload: makePayload(seq, 80),
		}); err != nil {
			t.Fatal(err)
		}
	}
	put(100, 1)
	put(200, 2)
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}

	// Corrupt 0x7A so AtMS=100 is missing while AtMS=200 is overcounted to 2.
	// Per-queue totals still match (0 + 2 == 2), so only per-bucket recovery detects it.
	if err := h.store.applyIndex(func(w IndexWriter) error {
		var k100, k200 [EligibilityKeyLen]byte
		var v200 [EligibilityValLen]byte
		if err := w.Delete(EncodeEligibilityKey(&k100, 100, 1)); err != nil {
			return err
		}
		return w.Set(EncodeEligibilityKey(&k200, 200, 1), EncodeEligibilityVal(&v200, 2, 2, 2))
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.index.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	want := []EligibilityEntry{
		{QueueID: 1, AtMS: 100, Count: 1, MinEnqueueSeq: 1, MaxEnqueueSeq: 1},
		{QueueID: 1, AtMS: 200, Count: 1, MinEnqueueSeq: 2, MaxEnqueueSeq: 2},
	}
	for i := range 2 {
		h.fs.Crash(sim.PowerLossDropAll)
		if err := h.memPool.DBForGroup(1).Crash(); err != nil {
			t.Fatal(err)
		}
		cl, err := coldlog.Open(coldlog.Config{
			FS: h.fs, Clock: h.clk, IOPool: h.ioPool,
			PartitionID: 1, Epoch: uint64(2 + i), SegmentTargetBytes: 128 << 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		part, err := h.memPool.OpenPartition(1, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer part.Close()
		probe := &eligibilityProbe{IndexBackend: NewMemBackend(part)}
		if i == 0 {
			var k100 [EligibilityKeyLen]byte
			if _, ok, err := probe.Get(EncodeEligibilityKey(&k100, 100, 1)); err != nil || ok {
				t.Fatalf("expected missing 0x7A(100, 1) before reopen, ok=%v err=%v", ok, err)
			}
		}
		s, err := Open(Config{ColdLog: cl, Mem: part, Index: probe, Clock: h.clk})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if i == 0 && probe.applies == 0 {
			t.Fatalf("expected eligibility repair on first reopen")
		}
		if i == 1 && probe.applies != 0 {
			t.Fatalf("expected zero applies on second reopen, got %d", probe.applies)
		}
		got, err := s.ScanDueEligibility(ctx, 200, 10)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("restart %d got %+v want %+v err %v", i, got, want, err)
		}
	}
}

func TestRecoverEligibilityMultiAtMSStaleMaxSeqUnderBulkCancel(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
		c.DisableAutoSSTFlush = true
	})
	defer h.close()

	put := func(atMS int64, seq uint64) {
		t.Helper()
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID: 1, AtMS: atMS, ItemKey: makeTestItemKey(seq),
			EnqueueSeq: seq, WALSeq: seq, EncodedLen: 80, Payload: makePayload(seq, 80),
		}); err != nil {
			t.Fatal(err)
		}
	}
	put(100, 1)
	put(100, 5)
	put(200, 10)
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.store.BulkCancel(ctx, 1, 3); err != nil {
		t.Fatal(err)
	}

	// Corrupt 0x7A(100, 1) to have stale MaxEnqueueSeq=1 (below bulkSeq=3)
	// while 0x7A(200, 1) keeps MaxEnqueueSeq=10.
	if err := h.store.applyIndex(func(w IndexWriter) error {
		var k100 [EligibilityKeyLen]byte
		var v100 [EligibilityValLen]byte
		return w.Set(EncodeEligibilityKey(&k100, 100, 1), EncodeEligibilityVal(&v100, 2, 1, 1))
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.index.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// Confirm the corrupted bucket is hidden before reopen.
	pre, err := h.store.ScanDueEligibility(ctx, 200, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pre) != 1 || pre[0].AtMS != 200 {
		t.Fatalf("expected corrupted AtMS=100 bucket hidden before reopen, got %+v", pre)
	}

	want := []EligibilityEntry{
		{QueueID: 1, AtMS: 100, Count: 2, MinEnqueueSeq: 1, MaxEnqueueSeq: 5},
		{QueueID: 1, AtMS: 200, Count: 1, MinEnqueueSeq: 10, MaxEnqueueSeq: 10},
	}
	for i := range 2 {
		h.fs.Crash(sim.PowerLossDropAll)
		if err := h.memPool.DBForGroup(1).Crash(); err != nil {
			t.Fatal(err)
		}
		cl, err := coldlog.Open(coldlog.Config{
			FS: h.fs, Clock: h.clk, IOPool: h.ioPool,
			PartitionID: 1, Epoch: uint64(2 + i), SegmentTargetBytes: 128 << 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		part, err := h.memPool.OpenPartition(1, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer part.Close()
		probe := &eligibilityProbe{IndexBackend: NewMemBackend(part)}
		s, err := Open(Config{ColdLog: cl, Mem: part, Index: probe, Clock: h.clk})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if i == 0 && probe.applies == 0 {
			t.Fatalf("expected eligibility repair on first reopen")
		}
		if i == 1 && probe.applies != 0 {
			t.Fatalf("expected zero applies on second reopen, got %d", probe.applies)
		}
		got, err := s.ScanDueEligibility(ctx, 200, 10)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("restart %d got %+v want %+v err %v", i, got, want, err)
		}
		items, err := s.ScanDueOrder(ctx, 1, 100, 10)
		if err != nil || len(items) != 1 || items[0].EnqueueSeq != 5 {
			t.Fatalf("restart %d live order item at AtMS=100 got %+v err %v", i, items, err)
		}
	}
}

func TestRecoverEligibilityDeletesPhantomKey(t *testing.T) {
	for _, withLive := range []bool{false, true} {
		name := "empty"
		if withLive {
			name = "with_live"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h := newTestHarness(t, false, 128<<10, coldlog.ReadBufferPoolConfig{}, func(c *Config) {
				c.DisableAutoSSTFlush = true
			})
			defer h.close()

			if withLive {
				if _, err := h.store.PutDirectCold(ctx, SpillEntry{
					QueueID: 1, AtMS: 100, ItemKey: makeTestItemKey(1),
					EnqueueSeq: 1, WALSeq: 1, EncodedLen: 80, Payload: makePayload(1, 80),
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := h.store.FlushPendingSST(ctx); err != nil {
					t.Fatal(err)
				}
			}

			// Inject a phantom 0x7A key with zero corresponding 0x79 entries.
			if err := h.store.applyIndex(func(w IndexWriter) error {
				var k [EligibilityKeyLen]byte
				var v [EligibilityValLen]byte
				return w.Set(EncodeEligibilityKey(&k, 300, 99), EncodeEligibilityVal(&v, 3, 1, 3))
			}); err != nil {
				t.Fatal(err)
			}
			if err := h.store.index.Flush(ctx); err != nil {
				t.Fatal(err)
			}

			for i := range 2 {
				h.fs.Crash(sim.PowerLossDropAll)
				if err := h.memPool.DBForGroup(1).Crash(); err != nil {
					t.Fatal(err)
				}
				cl, err := coldlog.Open(coldlog.Config{
					FS: h.fs, Clock: h.clk, IOPool: h.ioPool,
					PartitionID: 1, Epoch: uint64(2 + i), SegmentTargetBytes: 128 << 10,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer cl.Close()
				part, err := h.memPool.OpenPartition(1, 1)
				if err != nil {
					t.Fatal(err)
				}
				defer part.Close()
				probe := &eligibilityProbe{IndexBackend: NewMemBackend(part)}
				if i == 0 {
					var phantomKey [EligibilityKeyLen]byte
					if _, ok, err := probe.Get(EncodeEligibilityKey(&phantomKey, 300, 99)); err != nil || !ok {
						t.Fatalf("expected phantom 0x7A present before reopen, ok=%v err=%v", ok, err)
					}
				}
				s, err := Open(Config{ColdLog: cl, Mem: part, Index: probe, Clock: h.clk})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if i == 0 && probe.applies == 0 {
					t.Fatalf("expected phantom removal on first reopen")
				}
				if i == 1 && probe.applies != 0 {
					t.Fatalf("expected zero applies on second reopen, got %d", probe.applies)
				}
				var phantomKey [EligibilityKeyLen]byte
				if _, ok, err := probe.Get(EncodeEligibilityKey(&phantomKey, 300, 99)); err != nil || ok {
					t.Fatalf("restart %d expected phantom 0x7A deleted, ok=%v err=%v", i, ok, err)
				}
				got, err := s.ScanDueEligibility(ctx, 500, 10)
				if err != nil {
					t.Fatal(err)
				}
				if withLive {
					want := []EligibilityEntry{{QueueID: 1, AtMS: 100, Count: 1, MinEnqueueSeq: 1, MaxEnqueueSeq: 1}}
					if !slices.Equal(got, want) {
						t.Fatalf("restart %d got %+v want %+v", i, got, want)
					}
				} else if len(got) != 0 {
					t.Fatalf("restart %d expected empty eligibility, got %+v", i, got)
				}
			}
		})
	}
}
