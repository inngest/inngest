package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// loseColdSegment moves the buffered jobs to a sealed segment, then deletes the
// segment and leaves its index rows.
func loseColdSegment(t *testing.T, r *testReplica) {
	t.Helper()
	ctx := context.Background()
	if err := r.cstore.FlushAndSeal(ctx); err != nil {
		t.Fatalf("FlushAndSeal: %v", err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	segs := r.clog.ListSegments()
	if len(segs) == 0 {
		t.Fatal("no segment to delete")
	}
	for _, seg := range segs {
		if ok, err := r.clog.MarkEligibleForRecycle(seg.SegmentID); err != nil || !ok {
			t.Fatalf("MarkEligibleForRecycle(%d) = %v, %v", seg.SegmentID, ok, err)
		}
	}
}

func newMissingSegmentReplica(t *testing.T, seed int64) (*testReplica, *sim.SimClock, queue.PointerKey, func(id string, delayMS int64) queue.ItemKey) {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, seed, clk, 85, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	ptr := streamA3Ptr(85, 1)
	base := clk.NowMS()
	enqueue := func(id string, delayMS int64) queue.ItemKey {
		t.Helper()
		res, err := r.part.Enqueue(context.Background(), queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			AtMS:    base + delayMS,
			Payload: []byte(id),
		})
		if err != nil {
			t.Fatalf("Enqueue(%s): %v", id, err)
		}
		return res.ItemKey
	}
	return r, clk, ptr, enqueue
}

func TestClaimBatchDeliversJobsBehindMissingSegment(t *testing.T) {
	for _, provisional := range []bool{false, true} {
		t.Run(fmt.Sprintf("provisional=%v", provisional), func(t *testing.T) {
			ctx := context.Background()
			r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8501)
			defer r.close()

			const lost = 40
			for i := range lost {
				enqueue(fmt.Sprintf("lost-%d", i), 10_000+int64(i))
			}
			loseColdSegment(t, r)
			want := []queue.ItemKey{
				enqueue("live-0", 20_000),
				enqueue("live-1", 20_001),
				enqueue("live-2", 20_002),
			}
			if err := r.cstore.FlushAndSync(ctx); err != nil {
				t.Fatal(err)
			}
			clk.Advance(30 * time.Second)

			req := ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    2,
				LeaseTTLMS:  60_000,
				ClientID:    "c1",
				Provisional: provisional,
			}
			var got []queue.ItemKey
			for range 2 {
				resp, err := r.part.ClaimBatch(ctx, req)
				if err != nil {
					t.Fatalf("ClaimBatch: %v", err)
				}
				for _, it := range resp.Items {
					got = append(got, it.ItemKey)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("claimed %v, want %v", got, want)
			}

			// the lost jobs stay visible.  an empty answer would report the
			// pointer as drained.
			before := r.part.ColdSegmentMissingCount()
			if _, err := r.part.ClaimBatch(ctx, req); !errors.Is(err, ErrColdSegmentMissing) {
				t.Fatalf("ClaimBatch with only lost jobs = %v, want ErrColdSegmentMissing", err)
			}
			if r.part.ColdSegmentMissingCount() <= before {
				t.Fatal("a claim that skipped jobs did not count them")
			}
			rem, _, _, _, _ := r.part.pointerRemainingAndNextAt(ctx, ptr)
			if rem < lost {
				t.Fatalf("remaining = %d, want at least the %d lost jobs", rem, lost)
			}
		})
	}
}

func TestClaimBatchSequentialPointerStopsAtMissingSegment(t *testing.T) {
	ctx := context.Background()
	r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8502)
	defer r.close()
	enqueue("lost", 10_000)
	loseColdSegment(t, r)
	enqueue("later", 20_000)
	clk.Advance(30 * time.Second)

	for range 2 {
		resp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 60_000,
			ClientID:   "c1",
			Sequential: true,
		})
		if !errors.Is(err, ErrColdSegmentMissing) {
			t.Fatalf("ClaimBatch = %d items, %v, want ErrColdSegmentMissing", len(resp.Items), err)
		}
	}
}

// movedRowIndex returns order rows that name a removed segment for the first
// scans, as a scan that starts just before a relocation does.  each scan names
// a different segment, then the index answers with the real row.
type movedRowIndex struct {
	coldstore.IndexBackend
	stale atomic.Int64
	scans atomic.Int64
}

type movedRowIter struct {
	coldstore.IndexIter
	segID uint64
}

func (m *movedRowIndex) NewIter(lower, upper []byte) (coldstore.IndexIter, error) {
	it, err := m.IndexBackend.NewIter(lower, upper)
	if err != nil || len(lower) == 0 || lower[0] != pebblepool.QueueOrderFamily || m.stale.Add(-1) < 0 {
		return it, err
	}
	return &movedRowIter{
		IndexIter: it,
		segID:     1_000_000 + uint64(m.scans.Add(1)),
	}, nil
}

func (m *movedRowIter) Value() []byte {
	ov, err := coldstore.DecodeOrderVal(m.IndexIter.Value())
	if err != nil {
		return m.IndexIter.Value()
	}
	ov.Ref.SegmentID = m.segID
	var buf [coldstore.OrderValLen]byte
	return coldstore.EncodeOrderVal(&buf, ov)
}

func TestClaimBatchDeliversJobMovedDuringScan(t *testing.T) {
	ctx := context.Background()
	for stale := int64(1); stale <= 6; stale++ {
		r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8510+stale)
		want := enqueue("moved", 10_000)
		if err := r.cstore.FlushAndSeal(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
			t.Fatal(err)
		}
		clk.Advance(30 * time.Second)
		idx := &movedRowIndex{IndexBackend: r.idxSpy.inner}
		idx.stale.Store(stale)
		r.idxSpy.inner = idx
		resp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 60_000,
			ClientID:   "c1",
		})
		if err != nil || len(resp.Items) != 1 || resp.Items[0].ItemKey != want {
			t.Fatalf("stale scans=%d: ClaimBatch = %+v, %v, want the moved job", stale, resp.Items, err)
		}
		if idx.scans.Load() != stale {
			t.Fatalf("claim used %d stale scans, want %d", idx.scans.Load(), stale)
		}
		if n := r.part.missingColdRefCount.Load(); n != 0 {
			t.Fatalf("%d jobs recorded as missing after a move", n)
		}
		r.close()
	}
}

// claims race with relocation of every segment while some jobs are lost for
// good.  only the lost jobs may be recorded, and every other job is delivered.
func TestClaimBatchRecordsOnlyLostJobsDuringRelocation(t *testing.T) {
	ctx := context.Background()
	r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8520)
	defer r.close()
	lost := make(map[queue.ItemKey]struct{})
	for i := range 20 {
		lost[enqueue(fmt.Sprintf("lost-%d", i), 10_000+int64(i*10))] = struct{}{}
	}
	loseColdSegment(t, r)
	live := make(map[queue.ItemKey]struct{})
	for i := range 200 {
		live[enqueue(fmt.Sprintf("live-%d", i), 10_001+int64(i))] = struct{}{}
		if i%10 == 9 {
			if err := r.cstore.FlushAndSeal(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Advance(30 * time.Second)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var moves atomic.Int64
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, seg := range r.clog.ListSegments() {
				if _, err := r.cstore.RelocateSegment(ctx, seg.SegmentID); err == nil {
					moves.Add(1)
				}
			}
			_ = r.cstore.FlushAndSeal(ctx)
		}
	})
	req := ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    16,
		LeaseTTLMS:  600_000,
		ClientID:    "c1",
		Provisional: true,
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		var workers sync.WaitGroup
		for range 4 {
			workers.Go(func() {
				resp, err := r.part.ClaimBatch(ctx, req)
				if err != nil {
					t.Errorf("ClaimBatch: %v", err)
					return
				}
				for _, it := range resp.Items {
					if _, ok := live[it.ItemKey]; !ok {
						t.Errorf("claimed job %x that has no payload", it.ItemKey)
					}
				}
				release := make([]queue.ClaimedItem, 0, len(resp.Items))
				for _, it := range resp.Items {
					release = append(release, queue.ClaimedItem{
						ItemIDHash: it.ItemKey,
						LeaseToken: it.Token.Token,
					})
				}
				r.part.ReleaseVolatileTokens(release)
			})
		}
		workers.Wait()
	}
	close(stop)
	wg.Wait()
	if moves.Load() == 0 {
		t.Fatal("no segment was relocated")
	}

	_, d, ok := r.part.stripes[ptr.StripeIndex()].store.LookupByPointer(ptr)
	if !ok {
		t.Fatal("the pointer is gone")
	}
	rows, err := r.cstore.ScanDueOrder(ctx, d.QueueID(), 1<<62, 10_000)
	if err != nil || len(rows) != len(lost)+len(live) {
		t.Fatalf("index has %d rows, %v, want %d", len(rows), err, len(lost)+len(live))
	}
	recorded := 0
	for _, row := range rows {
		_, missing := r.part.missingColdRefs[row.Ref]
		if _, isLost := lost[row.ItemKey]; missing && !isLost {
			t.Errorf("job %x is recorded as missing but its payload exists", row.ItemKey)
		}
		if missing {
			recorded++
		}
	}
	if int64(recorded) != r.part.missingColdRefCount.Load() {
		t.Fatalf("%d recorded refs, but only %d belong to lost jobs", r.part.missingColdRefCount.Load(), recorded)
	}
	t.Logf("relocations=%d recorded=%d", moves.Load(), recorded)

	for len(live) > 0 {
		resp, err := r.part.ClaimBatch(ctx, req)
		if err != nil {
			t.Fatalf("%d live jobs left: %v", len(live), err)
		}
		if len(resp.Items) == 0 {
			t.Fatalf("%d live jobs left and the claim is empty", len(live))
		}
		for _, it := range resp.Items {
			delete(live, it.ItemKey)
		}
	}
}

// the primary passes over a job that it cannot read.  the log that it writes
// must leave the job queued on a follower, which delivers it after promotion.
func TestJobMissingOnPrimaryIsDeliveredByPromotedFollower(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	var log []partition.MutationEnvelope
	primary := newTestReplica(t, 8530, clk, 85, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			log = append(log, env)
			return nil
		}
	})
	follower := newTestReplica(t, 8531, clk, 85, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	ptr := streamA3Ptr(85, 1)
	base := clk.NowMS()
	enqueue := func(id string, delayMS int64) queue.ItemKey {
		res, err := primary.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			AtMS:    base + delayMS,
			Payload: []byte(id),
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.ItemKey
	}
	lost := enqueue("lost", 10_000)
	loseColdSegment(t, primary)
	later := enqueue("later", 20_000)
	clk.Advance(30 * time.Second)

	claim, err := primary.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   2,
		LeaseTTLMS: 60_000,
		ClientID:   "c1",
	})
	if err != nil || len(claim.Items) != 1 || claim.Items[0].ItemKey != later {
		t.Fatalf("primary claim = %+v, %v, want only the later job", claim.Items, err)
	}
	ack, err := primary.part.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{
		Items: []queue.AckLeaseReq{{
			ItemIDHash: later,
			LeaseToken: claim.Items[0].Token.Token,
		}},
	})
	if err != nil || ack.Results[0].Err != nil {
		t.Fatalf("ack = %+v, %v", ack, err)
	}
	for _, env := range log {
		if err := follower.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatal(err)
		}
	}
	ps, fs := primary.part.Stats(), follower.part.Stats()
	if ps.ColdItems != fs.ColdItems || ps.InProgItems != fs.InProgItems || ps.AppliedSeq != fs.AppliedSeq {
		t.Fatalf("primary %+v and follower %+v differ", ps, fs)
	}
	follower.part.SetRole(RolePrimary)
	got, err := follower.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    2,
		LeaseTTLMS:  60_000,
		ClientID:    "c1",
		Provisional: true,
	})
	if err != nil || len(got.Items) != 1 || got.Items[0].ItemKey != lost || string(got.Items[0].Payload) != "lost" {
		t.Fatalf("promoted follower claim = %+v, %v, want the lost job", got.Items, err)
	}
}

func TestClaimBatchDeliversRecordedJobWhenSegmentIsBack(t *testing.T) {
	ctx := context.Background()
	r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8540)
	defer r.close()
	want := enqueue("back", 10_000)
	if err := r.cstore.FlushAndSeal(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Advance(30 * time.Second)
	_, d, ok := r.part.stripes[ptr.StripeIndex()].store.LookupByPointer(ptr)
	if !ok {
		t.Fatal("the pointer is gone")
	}
	rows, err := r.cstore.ScanDueOrder(ctx, d.QueueID(), 1<<62, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("index has %d rows, %v, want 1", len(rows), err)
	}
	r.part.missingColdRefs = map[coldlog.PayloadRef]missingColdRow{
		rows[0].Ref: {},
	}
	r.part.missingColdRefCount.Store(1)
	resp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 60_000,
		ClientID:   "c1",
	})
	if err != nil || len(resp.Items) != 1 || resp.Items[0].ItemKey != want {
		t.Fatalf("ClaimBatch = %+v, %v, want the job", resp.Items, err)
	}
	if n := r.part.missingColdRefCount.Load(); n != 0 {
		t.Fatalf("%d refs are recorded after the segment came back", n)
	}
}
