package queuev2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func claimProvisional(t *testing.T, r *testReplica, ptr queue.PointerKey, n int) []ClaimedItem {
	t.Helper()
	resp, err := r.part.ClaimBatch(context.Background(), ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    n,
		LeaseTTLMS:  600_000,
		ClientID:    "c1",
		Provisional: true,
	})
	if err != nil {
		t.Fatalf("ClaimBatch: %v", err)
	}
	return resp.Items
}

// runIDAt returns a run ID whose first six bytes contain the time.
func runIDAt(ms int64, n int) [16]byte {
	var id [16]byte
	for i := range 6 {
		id[i] = byte(ms >> (40 - 8*i))
	}
	id[14], id[15] = byte(n>>8), byte(n)
	return id
}

func TestClaimBatchPassesMissingSegmentBehindManyLeasedJobs(t *testing.T) {
	ctx := context.Background()
	r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8601)
	defer r.close()
	lost := enqueue("lost", 20_000)
	loseColdSegment(t, r)
	const leased = missingColdScanRows + 200
	for i := range leased {
		enqueue(fmt.Sprintf("leased-%d", i), 10_000)
	}
	live := enqueue("live", 20_001)
	if err := r.cstore.FlushAndSync(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Advance(15 * time.Second)
	for got := 0; got < leased; {
		resp, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   200,
			LeaseTTLMS: 600_000,
			ClientID:   "c1",
		})
		if err != nil || len(resp.Items) == 0 {
			t.Fatalf("claim %d of %d jobs: %d items, %v", got, leased, len(resp.Items), err)
		}
		got += len(resp.Items)
	}
	clk.Advance(15 * time.Second)
	items := claimProvisional(t, r, ptr, 1)
	if len(items) != 1 || items[0].ItemKey != live {
		t.Fatalf("claimed %+v, want the live job and not %x", items, lost)
	}
}

func TestClaimBatchPassesMissingSegmentBehindManyCanceledJobs(t *testing.T) {
	ctx := context.Background()
	r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8602)
	defer r.close()
	// the window is compared with the run time in the payload, so the scan
	// returns these rows and the claim reads each one.
	base := clk.NowMS()
	for i := range missingColdScanRows + 200 {
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("canceled-%d", i)),
			GroupID: runIDAt(base, i),
			AtMS:    base + 10_000,
			Payload: []byte("x"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.cstore.FlushAndSync(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Second)
	if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptr.Scope.L4,
		StartMS:    base - 60_000,
		EndMS:      base + 500,
	}); err != nil {
		t.Fatal(err)
	}
	have := make(map[uint64]bool)
	if err := r.cstore.FlushAndSeal(ctx); err != nil {
		t.Fatal(err)
	}
	for _, seg := range r.clog.ListSegments() {
		have[seg.SegmentID] = true
	}
	enqueue("lost", 20_000)
	if err := r.cstore.FlushAndSeal(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}
	for _, seg := range r.clog.ListSegments() {
		if have[seg.SegmentID] {
			continue
		}
		if ok, err := r.clog.MarkEligibleForRecycle(seg.SegmentID); err != nil || !ok {
			t.Fatalf("MarkEligibleForRecycle = %v, %v", ok, err)
		}
	}
	live := enqueue("live", 20_001)
	if err := r.cstore.FlushAndSync(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Advance(30 * time.Second)
	items := claimProvisional(t, r, ptr, 1)
	if len(items) != 1 || items[0].ItemKey != live {
		t.Fatalf("claimed %+v, want the live job", items)
	}
}

func TestRecordedRefsAreDroppedWhenTheirJobsLeave(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"group canceled", "pointer canceled", "bulk canceled"} {
		t.Run(how, func(t *testing.T) {
			r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8603)
			defer r.close()
			group := [16]byte{7}
			for i := range 5 {
				_, err := r.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("lost-%d", i)),
					GroupID: group,
					AtMS:    clk.NowMS() + 10_000,
					Payload: []byte("x"),
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			loseColdSegment(t, r)
			enqueue("live", 20_000)
			clk.Advance(30 * time.Second)
			if items := claimProvisional(t, r, ptr, 1); len(items) != 1 {
				t.Fatalf("claimed %d jobs, want 1", len(items))
			}
			if n := r.part.missingColdRefCount.Load(); n != 5 {
				t.Fatalf("%d recorded jobs, want 5", n)
			}
			var err error
			switch how {
			case "group canceled":
				err = r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: group, GroupScope: ptr.Scope.L4})
			case "pointer canceled":
				err = r.part.CancelPointer(ctx, ptr)
			case "bulk canceled":
				err = r.part.BulkCancel(ctx, queue.BulkCancelReq{
					GroupScope: ptr.Scope.L4,
					EndMS:      math.MaxInt64,
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			// a cold job of another pointer keeps the store from being empty.
			other := ptr
			other.KeyHash++
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: other,
				ItemID:  []byte("other"),
				AtMS:    clk.NowMS() + 60_000,
				Payload: []byte("x"),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.part.Checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
			if n := r.part.missingColdRefCount.Load(); n != 0 {
				t.Fatalf("%d refs are recorded after their jobs left", n)
			}
		})
	}
}

// the other replica leases, then acks or requeues jobs that this replica
// recorded as missing while it was primary.
func TestRecordedRefsFollowReplicatedLeases(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"acked", "requeued"} {
		t.Run(how, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			var log []partition.MutationEnvelope
			a := newTestReplica(t, 8610, clk, 85, 1, RolePrimary, func(c *Config) {
				c.DirectColdLeadMS = 1_000
				c.OnEnvelope = func(env partition.MutationEnvelope) error {
					log = append(log, env)
					return nil
				}
			})
			b := newTestReplica(t, 8611, clk, 85, 1, RoleFollower, func(c *Config) {
				c.DirectColdLeadMS = 1_000
			})
			replicate := func() {
				t.Helper()
				for _, env := range log {
					if err := b.part.ApplyEnvelope(ctx, env); err != nil {
						t.Fatal(err)
					}
				}
				log = nil
			}
			ptr := streamA3Ptr(85, 1)
			enqueue := func(id string, delayMS int64) {
				t.Helper()
				if _, err := a.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(id),
					AtMS:    clk.NowMS() + delayMS,
					Payload: []byte(id),
				}); err != nil {
					t.Fatal(err)
				}
			}
			enqueue("lost", 10_000)
			replicate()
			loseColdSegment(t, b)
			enqueue("later", 3600_000)
			replicate()
			clk.Advance(30 * time.Second)

			req := ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   1,
				LeaseTTLMS: 600_000,
				ClientID:   "c1",
			}
			b.part.SetRole(RolePrimary)
			if _, err := b.part.ClaimBatch(ctx, req); !errors.Is(err, ErrColdSegmentMissing) {
				t.Fatalf("ClaimBatch = %v, want ErrColdSegmentMissing", err)
			}
			if n := b.part.missingColdRefCount.Load(); n != 1 {
				t.Fatalf("%d recorded jobs, want 1", n)
			}
			b.part.SetRole(RoleFollower)

			claim, err := a.part.ClaimBatch(ctx, req)
			if err != nil || len(claim.Items) != 1 {
				t.Fatalf("ClaimBatch = %+v, %v", claim.Items, err)
			}
			replicate()
			// a leased job is not due.  the pointer has no missing job to report.
			b.part.SetRole(RolePrimary)
			if resp, err := b.part.ClaimBatch(ctx, req); err != nil || len(resp.Items) != 0 {
				t.Fatalf("claim behind a leased job = %d items, %v, want none", len(resp.Items), err)
			}
			b.part.SetRole(RoleFollower)

			lease := claim.Items[0]
			if how == "acked" {
				err = a.part.AckLease(ctx, AckLeaseReq{
					ItemKey: lease.ItemKey,
					Token:   lease.Token,
				})
			} else {
				err = a.part.Requeue(ctx, RequeueReq{
					ItemKey: lease.ItemKey,
					Token:   lease.Token,
					NewAtMS: clk.NowMS() + 7200_000,
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			replicate()
			if _, err := b.part.Checkpoint(ctx); err != nil {
				t.Fatal(err)
			}
			_, d, ok := b.part.stripes[ptr.StripeIndex()].store.LookupByPointer(ptr)
			if !ok {
				t.Fatal("the pointer is gone")
			}
			rows, err := b.cstore.ScanDueOrder(ctx, d.QueueID(), math.MaxInt64, 10)
			if err != nil {
				t.Fatal(err)
			}
			for ref := range b.part.missingColdRefs {
				named := false
				for _, row := range rows {
					named = named || row.Ref == ref
				}
				if !named {
					t.Errorf("ref %+v is recorded but no row names it", ref)
				}
			}
			t.Logf("rows=%d recorded=%d", len(rows), b.part.missingColdRefCount.Load())
		})
	}
}

func fillMissingColdRefs(p *Partition, n int) {
	p.missingColdRefs = make(map[coldlog.PayloadRef]missingColdRow, n)
	for i := range n {
		p.missingColdRefs[coldlog.PayloadRef{SegmentID: uint64(1_000_000 + i)}] = missingColdRow{
			queueID: 9_999,
		}
	}
	p.missingColdRefCount.Store(int64(n))
}

func TestMissingRefRecordsStopAtTheLimit(t *testing.T) {
	ctx := context.Background()
	r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8604)
	defer r.close()
	for i := range 5 {
		enqueue(fmt.Sprintf("lost-%d", i), 10_000)
	}
	loseColdSegment(t, r)
	live := enqueue("live", 20_000)
	clk.Advance(30 * time.Second)
	fillMissingColdRefs(r.part, maxMissingColdRefs-2)
	req := ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  600_000,
		ClientID:    "c1",
		Provisional: true,
	}
	if _, err := r.part.ClaimBatch(ctx, req); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("ClaimBatch with full records = %v, want ErrColdSegmentMissing", err)
	}
	if n := len(r.part.missingColdRefs); n != maxMissingColdRefs || r.part.missingColdRefCount.Load() != maxMissingColdRefs {
		t.Fatalf("%d records and count %d, want %d", n, r.part.missingColdRefCount.Load(), maxMissingColdRefs)
	}
	// a checkpoint drops the records without a row, so claims make progress.
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatal(err)
	}
	items := claimProvisional(t, r, ptr, 1)
	if len(items) != 1 || items[0].ItemKey != live {
		t.Fatalf("claimed %+v, want the live job", items)
	}
	if n := r.part.missingColdRefCount.Load(); n != 5 {
		t.Fatalf("%d recorded jobs, want the 5 lost jobs", n)
	}
}

func TestRestoreClearsMissingRefRecords(t *testing.T) {
	ctx := context.Background()
	r, _, _, enqueue := newMissingSegmentReplica(t, 8605)
	defer r.close()
	enqueue("job", 10_000)
	info, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fillMissingColdRefs(r.part, 3)
	if err := r.part.RestoreFromCheckpoint(ctx, info.Data); err != nil {
		t.Fatal(err)
	}
	if n := r.part.missingColdRefCount.Load(); n != 0 || len(r.part.missingColdRefs) != 0 {
		t.Fatalf("%d records after a restore, want none", n)
	}
}

func TestMissingRefFilterDoesNotAllocateForHealthyJobs(t *testing.T) {
	r, _, _, _ := newMissingSegmentReplica(t, 8606)
	defer r.close()
	items := make([]coldstore.ColdItem, 64)
	for i := range items {
		items[i].Ref = coldlog.PayloadRef{SegmentID: 1, Offset: uint32(i)}
	}
	for _, records := range []int{0, 100} {
		fillMissingColdRefs(r.part, records)
		if n := testing.AllocsPerRun(100, func() {
			if kept, skipped := r.part.dropMissingColdRefs(items); len(kept) != len(items) || skipped {
				t.Fatal("a healthy job was removed")
			}
		}); n != 0 {
			t.Fatalf("%v allocations with %d records, want 0", n, records)
		}
	}
}

func TestSequentialClaimStopsAtRecordedJob(t *testing.T) {
	r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8607)
	defer r.close()
	enqueue("lost", 10_000)
	loseColdSegment(t, r)
	enqueue("live-0", 20_000)
	enqueue("live-1", 20_001)
	clk.Advance(30 * time.Second)
	items := claimProvisional(t, r, ptr, 1)
	if len(items) != 1 || r.part.missingColdRefCount.Load() != 1 {
		t.Fatalf("claimed %d jobs with %d records, want 1 and 1", len(items), r.part.missingColdRefCount.Load())
	}
	r.part.ReleaseVolatileTokens([]queue.ClaimedItem{{
		ItemIDHash: items[0].ItemKey,
		LeaseToken: items[0].Token.Token,
	}})
	resp, err := r.part.ClaimBatch(context.Background(), ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 60_000,
		ClientID:   "c1",
		Sequential: true,
	})
	if !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("sequential claim = %d items, %v, want ErrColdSegmentMissing", len(resp.Items), err)
	}
}

func TestOnlyClaimableJobsAreRecordedAsMissing(t *testing.T) {
	r, clk, ptr, enqueue := newMissingSegmentReplica(t, 8608)
	defer r.close()
	acked := enqueue("acked", 10_000)
	enqueue("lost", 10_001)
	_, d, ok := r.part.stripes[ptr.StripeIndex()].store.LookupByPointer(ptr)
	if !ok {
		t.Fatal("the pointer is gone")
	}
	loseColdSegment(t, r)
	rows, err := r.cstore.ScanDueOrder(context.Background(), d.QueueID(), math.MaxInt64, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("index has %d rows, %v, want 2", len(rows), err)
	}
	live := enqueue("live", 20_000)
	clk.Advance(30 * time.Second)
	// the cancel is in the tracker and its row is still in the index.
	for _, row := range rows {
		if row.ItemKey == acked {
			r.part.tracker.addItemCancel(row.ItemKey, row.EnqueueSeq+1)
		}
	}
	items := claimProvisional(t, r, ptr, 1)
	if len(items) != 1 || items[0].ItemKey != live {
		t.Fatalf("claimed %+v, want the live job", items)
	}
	if n := r.part.missingColdRefCount.Load(); n != 1 {
		t.Fatalf("%d recorded jobs, want only the lost job", n)
	}
}

func TestLeasedJobsAreNotRecordedAsMissing(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	var log []partition.MutationEnvelope
	a := newTestReplica(t, 8620, clk, 85, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			log = append(log, env)
			return nil
		}
	})
	b := newTestReplica(t, 8621, clk, 85, 1, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 1_000
	})
	ptr := streamA3Ptr(85, 1)
	for _, id := range []string{"leased", "queued"} {
		if _, err := a.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte(id),
		}); err != nil {
			t.Fatal(err)
		}
	}
	clk.Advance(30 * time.Second)
	req := ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 600_000,
		ClientID:   "c1",
	}
	if resp, err := a.part.ClaimBatch(ctx, req); err != nil || len(resp.Items) != 1 {
		t.Fatalf("ClaimBatch = %d items, %v", len(resp.Items), err)
	}
	for _, env := range log {
		if err := b.part.ApplyEnvelope(ctx, env); err != nil {
			t.Fatal(err)
		}
	}
	loseColdSegment(t, b)
	b.part.SetRole(RolePrimary)
	if _, err := b.part.ClaimBatch(ctx, req); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("ClaimBatch = %v, want ErrColdSegmentMissing", err)
	}
	if n := b.part.missingColdRefCount.Load(); n != 1 {
		t.Fatalf("%d recorded jobs, want only the queued job", n)
	}
}
