package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ============================================================================
// ConfirmLease / ExtendLease vs Scavenge (BOTH WAL orders via hook),
// and Fresh ParkBucket vs expired ClaimBatch / UnparkExpired (BOTH WAL
// orders via hook)!
// ============================================================================

func TestRenewalVsScavenge_And_FreshParkVsExpiredUnparkClaim(t *testing.T) {
	ctx := context.Background()

	t.Run("extend_lease_before_scavenge_fences_stale_scavenge_even_with_same_expiry", func(t *testing.T) {
		env := openRealEnv(t, 1010, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(8, 0, 8001)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("conf-1"), GroupID: gid, AtMS: now, Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: 1000, ClientID: "w1",
		})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("ClaimBatch: %v", err)
		}
		le := clm.Items[0]
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
			ItemIDHash: le.ItemIDHash,
			LeaseToken: le.LeaseToken,
			LeaseTTLMS: 1000,
			ClientID:   "w1",
		}); err != nil {
			t.Fatalf("ConfirmLease: %v", err)
		}

		// Advance clock to expiry; confirmed Scavenge detects expiry and pauses
		// at queue.scavenge.before_stage where ExtendLease commits FIRST!
		env.clk.Advance(1000 * time.Millisecond)
		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.scavenge.before_stage" && hookFired.CompareAndSwap(false, true) {
				if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
					ItemIDHash:    le.ItemIDHash,
					LeaseToken:    le.LeaseToken,
					NewLeaseTTLMS: 5000,
					ClientID:      "w1",
				}); err != nil {
					t.Errorf("ExtendLease during scavenge.before_stage: %v", err)
				}
			}
		})
		scavResp, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("Scavenge: %v", err)
		}
		if !hookFired.Load() {
			t.Fatalf("expected scavenge hook to fire")
		}
		if scavResp.Requeued != 0 || scavResp.ConfirmedRequeued != 0 {
			t.Fatalf("stale Scavenge evicted extended lease! resp=%+v", scavResp)
		}
		// Lease MUST still be active & confirmed, and AckLease MUST succeed!
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: le.ItemIDHash, LeaseToken: le.LeaseToken}); err != nil {
			t.Fatalf("AckLease after fenced Scavenge: %v", err)
		}
	})

	t.Run("scavenge_before_confirm_rejects_stale_confirm", func(t *testing.T) {
		env := openRealEnv(t, 1011, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(8, 0, 8002)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("prov-2"), GroupID: gid, AtMS: now, Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, Provisional: true, LeaseTTLMS: 1000, ClientID: "w1",
		})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("ClaimBatch: %v", err)
		}
		le := clm.Items[0]

		env.clk.Advance(1500 * time.Millisecond)
		scavResp, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		if err != nil || scavResp.ProvisionalRequeued != 1 {
			t.Fatalf("Scavenge: resp=%+v err=%v", scavResp, err)
		}
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
			ItemIDHash: le.ItemIDHash,
			LeaseToken: le.LeaseToken,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
		}); !errors.Is(err, queue.ErrInvalidLease) {
			t.Fatalf("expected ErrInvalidLease after Scavenge won, got %v", err)
		}
	})

	t.Run("fresh_park_before_expired_claim_unpark_preserves_fresh_park", func(t *testing.T) {
		env := openRealEnv(t, 1012, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(8, 0, 8003)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("parked-1"), GroupID: gid, AtMS: now, Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 1000}); err != nil {
			t.Fatalf("ParkBucket initial: %v", err)
		}

		// Advance clock past initial park (1000ms). ClaimBatch observes expired park,
		// builds [OpUnparkBucket(ConditionalOnExpiry:true, NowMS:now+1000), OpClaim],
		// and pauses at queue.claim.before_stage while a FRESH ParkBucket(+4000ms) commits!
		env.clk.Advance(1000 * time.Millisecond)
		freshWake := env.clk.NowMS() + 4000
		var hookFired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && hookFired.CompareAndSwap(false, true) {
				if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, WakeAtMS: freshWake}); err != nil {
					t.Errorf("fresh ParkBucket during claim.before_stage: %v", err)
				}
			}
		})
		resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if !hookFired.Load() {
			t.Fatalf("expected claim.before_stage hook to fire")
		}
		if len(resp.Items) != 0 || !resp.Parked || resp.WakeAtMS != freshWake {
			t.Fatalf("expired ClaimBatch wiped out fresh ParkBucket! resp=%+v want Parked=true WakeAtMS=%d", resp, freshWake)
		}

		// Also verify UnparkExpired with stale nowMS does NOT wipe out the fresh park!
		if _, err := tbl.UnparkExpired(ctx, env.clk.NowMS()); err != nil {
			t.Fatalf("UnparkExpired: %v", err)
		}
		resp2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp2.Items) != 0 || !resp2.Parked || resp2.WakeAtMS != freshWake {
			t.Fatalf("fresh park did not survive: resp2=%+v err=%v", resp2, err)
		}

		// Once clock reaches freshWake, ClaimBatch succeeds cleanly!
		env.clk.Advance(4000 * time.Millisecond)
		resp3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp3.Items) != 1 || string(resp3.Items[0].ItemID) != "parked-1" {
			t.Fatalf("ClaimBatch after freshWake: resp=%+v err=%v", resp3, err)
		}
	})

	t.Run("expired_claim_before_fresh_park_claims_then_parks", func(t *testing.T) {
		env := openRealEnv(t, 1013, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(8, 0, 8004)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 4)

		for i := 1; i <= 2; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(fmt.Sprintf("pk2-%d", i)), GroupID: gid, AtMS: now + int64(i), Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
		}
		if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 1000}); err != nil {
			t.Fatalf("ParkBucket: %v", err)
		}
		env.clk.Advance(1000 * time.Millisecond)

		// Order 2: ClaimBatch(1) commits first -> claims pk2-1, then fresh ParkBucket parks pk2-2.
		resp1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp1.Items) != 1 || string(resp1.Items[0].ItemID) != "pk2-1" {
			t.Fatalf("ClaimBatch first: %+v err=%v", resp1, err)
		}
		if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 4000}); err != nil {
			t.Fatalf("fresh ParkBucket second: %v", err)
		}
		resp2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
		if err != nil || len(resp2.Items) != 0 || !resp2.Parked {
			t.Fatalf("expected pointer parked for pk2-2: resp=%+v err=%v", resp2, err)
		}
	})
}

// ============================================================================
// Stale claim validation:
// (a) Requeue 6s into future with new payload "v2" before claim applies
// (b) Move job to another pointer / L0 before claim applies
// (c) Sequential pointer: enqueue earlier item at=5 before staged claim
//     for at=10 applies
// ============================================================================

func TestStaleClaimCannotLeaseEarlyOldPayloadMovedToL0OrSkipSequentialHead(t *testing.T) {
	ctx := context.Background()

	t.Run("requeue_future_with_new_payload_v2", func(t *testing.T) {
		env := openRealEnv(t, 2401, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(1, 0, 2401)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("r2-4a-job"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("v1"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		jobKey := queue.HashItemID([]byte("r2-4a-job"))
		var fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && fired.CompareAndSwap(false, true) {
				// Simulate a competing claim that raced before pendingClaims was visible
				// (e.g. pre-Phase-1A window or cross-replica failover) so c2 can lease
				// and requeue the job before c1's already-prepared OpClaim stages.
				st := tbl.stripeOf(ptr)
				st.mu.Lock()
				delete(st.pendingClaims, jobKey)
				st.mu.Unlock()
				// Competing worker claims the job and requeues it 6s into the
				// future (moving it into L0) with updated payload "v2".
				c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w2"})
				if err != nil || len(c2.Items) != 1 {
					t.Errorf("competing ClaimBatch: items=%+v err=%v", c2.Items, err)
					return
				}
				if err := tbl.Requeue(ctx, queue.RequeueReq{
					ItemIDHash:     c2.Items[0].ItemIDHash,
					LeaseToken:     c2.Items[0].LeaseToken,
					NewAtMS:        now + 6000,
					ReplacePayload: true,
					Payload:        []byte("v2"),
					ClientID:       "w2",
				}); err != nil {
					t.Errorf("competing Requeue: %v", err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("stale ClaimBatch: %v", err)
		}
		if !fired.Load() {
			t.Fatalf("expected queue.claim.before_stage hook to fire")
		}
		if len(c1.Items) != 0 {
			t.Fatalf("stale claim MUST NOT lease requeued future job or return old v1 payload, got %+v", c1.Items)
		}
		if st := tbl.Stats(); st.InProgCount != 0 || st.BacklogSize != 1 {
			t.Fatalf("expected InProgCount=0 BacklogSize=1, got %+v", st)
		}

		// Advance 6s -> job becomes due and MUST return live payload "v2".
		env.clk.Advance(6 * time.Second)
		c3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w3"})
		if err != nil || len(c3.Items) != 1 {
			t.Fatalf("future ClaimBatch: items=%+v err=%v", c3.Items, err)
		}
		if string(c3.Items[0].Payload) != "v2" {
			t.Fatalf("expected live payload v2, got %q", c3.Items[0].Payload)
		}
	})

	t.Run("move_to_another_pointer_and_l0", func(t *testing.T) {
		env := openRealEnv(t, 2402, nil, nil)
		tbl := env.sh.Table()
		ptrA := makePtr(1, 0, 2402)
		ptrB := makePtr(2, 0, 2402)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("r2-4b-job"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("move-me"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}

		jobKey := queue.HashItemID([]byte("r2-4b-job"))
		var fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && fired.CompareAndSwap(false, true) {
				st := tbl.stripeOf(ptrA)
				st.mu.Lock()
				delete(st.pendingClaims, jobKey)
				st.mu.Unlock()
				c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1, ClientID: "w2"})
				if err != nil || len(c2.Items) != 1 {
					t.Errorf("competing ClaimBatch: items=%+v err=%v", c2.Items, err)
					return
				}
				if err := tbl.Requeue(ctx, queue.RequeueReq{
					ItemIDHash: c2.Items[0].ItemIDHash,
					LeaseToken: c2.Items[0].LeaseToken,
					NewPointer: &ptrB,
					NewAtMS:    now + 6000, // moves to ptrB AND into L0
					ClientID:   "w2",
				}); err != nil {
					t.Errorf("competing move Requeue: %v", err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1, ClientID: "w1"})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("stale ClaimBatch on ptrA: %v", err)
		}
		if !fired.Load() {
			t.Fatalf("expected queue.claim.before_stage hook to fire")
		}
		if len(c1.Items) != 0 {
			t.Fatalf("stale claim on ptrA MUST NOT steal job moved to ptrB/L0, got %+v", c1.Items)
		}

		// Advance 6s and claim on ptrB -> job MUST be intact and claimable on ptrB!
		env.clk.Advance(6 * time.Second)
		cB, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrB, MaxItems: 1, ClientID: "wb"})
		if err != nil || len(cB.Items) != 1 || string(cB.Items[0].ItemID) != "r2-4b-job" || cB.Items[0].Pointer != ptrB {
			t.Fatalf("expected job claimable on ptrB, got %+v err=%v", cB.Items, err)
		}
	})

	t.Run("sequential_pointer_cannot_skip_earlier_head", func(t *testing.T) {
		env := openRealEnv(t, 2403, nil, nil)
		tbl := env.sh.Table()
		ptrSeq := makePtr(3, 0, 2403)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 3)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptrSeq,
			ItemID:     []byte("seq-at-10"),
			GroupID:    gid,
			AtMS:       now + 10,
			Payload:    []byte("p10"),
			Sequential: true,
		}); err != nil {
			t.Fatalf("Enqueue at=10: %v", err)
		}
		env.clk.Advance(20 * time.Millisecond)

		var fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.claim.before_stage" && fired.CompareAndSwap(false, true) {
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer:    ptrSeq,
					ItemID:     []byte("seq-at-5"),
					GroupID:    gid,
					AtMS:       now + 5,
					Payload:    []byte("p5"),
					Sequential: true,
				}); err != nil {
					t.Errorf("concurrent Enqueue at=5: %v", err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptrSeq,
			MaxItems:   1,
			Sequential: true,
			ClientID:   "w1",
		})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("stale sequential ClaimBatch: %v", err)
		}
		if !fired.Load() {
			t.Fatalf("expected queue.claim.before_stage hook to fire")
		}
		if len(c1.Items) != 0 {
			t.Fatalf("staged claim for at=10 MUST NOT skip newly arrived earlier item at=5, got %+v", c1.Items)
		}

		// Next claim MUST lease at=5 first, then after ack lease at=10.
		cFirst, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrSeq, MaxItems: 1, Sequential: true, ClientID: "w2"})
		if err != nil || len(cFirst.Items) != 1 || string(cFirst.Items[0].ItemID) != "seq-at-5" {
			t.Fatalf("expected seq-at-5 first, got %+v err=%v", cFirst.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cFirst.Items[0].ItemIDHash,
			LeaseToken: cFirst.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack seq-at-5: %v", err)
		}
		cSecond, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrSeq, MaxItems: 1, Sequential: true, ClientID: "w2"})
		if err != nil || len(cSecond.Items) != 1 || string(cSecond.Items[0].ItemID) != "seq-at-10" {
			t.Fatalf("expected seq-at-10 second, got %+v err=%v", cSecond.Items, err)
		}
	})
}

// ============================================================================
// Two cold refill edge cases.
//   - Dual-lane cold merge with canceled head in LaneNormal + earlier item in
//     LanePriority AND ClaimBatch refill when min(wm0, wm1) < head.AtMS.
//   - Scavenge batch containing ONLY canceled-while-in-flight OpAckLease
//     succeeds cleanly with Requeued=0, DroppedCanceled=0 when CancelItem
//     already removed the lease before ApplyScavenge.
// ============================================================================

func TestDualLaneOrderAndScavengeCanceledAck(t *testing.T) {
	ctx := context.Background()

	t.Run("dual_lane_canceled_head_never_skips_earlier_priority_item", func(t *testing.T) {
		env := openRealEnv(t, 2701, nil, func(o *ShardOptions) {
			o.MaxKHot = 1
			o.MinKHot = 1
			o.AutoPersist = true
		})
		tbl := env.sh.Table()
		ptr := makePtr(1, 0, 2701)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 1)

		// Build state where:
		//  - LaneNormal has [at+20 (will be canceled), at+40 (live)]
		//  - LanePriority has [at+30 (live), at+35 (live)]
		//  - HeadWindow has [at+50 (live)] (hw.Len() == kHot == 1, head.AtMS = now+50!)
		for _, spec := range []struct {
			id string
			at int64
		}{
			{"hot-temp-0", now + 5},
			{"norm-20-cancel", now + 20},
			{"norm-40", now + 40},
			{"prio-30", now + 30},
			{"prio-35", now + 35},
		} {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(spec.id),
				GroupID: gid,
				AtMS:    spec.at,
				Payload: []byte(spec.id),
			}); err != nil {
				t.Fatalf("Enqueue %s: %v", spec.id, err)
			}
		}
		// Claim & ack hot-temp-0 (MaxItems: 1, no refill triggered since at+5 < min(wm0, wm1))
		// so HeadWindow is empty, then enqueue hot-50 (hw.Len()==1, head.AtMS=now+50 > min(wm0, wm1)!).
		env.clk.Advance(time.Second)
		cTmp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "wt"})
		if err != nil || len(cTmp.Items) != 1 || string(cTmp.Items[0].ItemID) != "hot-temp-0" {
			t.Fatalf("Claim hot-temp-0: items=%+v err=%v", cTmp.Items, err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: cTmp.Items[0].ItemIDHash,
			LeaseToken: cTmp.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("Ack hot-temp-0: %v", err)
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("hot-50"),
			GroupID: gid,
			AtMS:    now + 50,
			Payload: []byte("hot-50"),
		}); err != nil {
			t.Fatalf("Enqueue hot-50: %v", err)
		}
		// Verify exact dual-lane + hot layout before canceling norm-20-cancel.
		ptrHash := ptr.PointerHash()
		wm0 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LanePriority)
		wm1 := env.cold.ColdWatermarkMS(env.shOpts.VShard, ptrHash, coldqueue.LaneNormal)
		if wm0 != now+30 || wm1 != now+20 || tbl.Stats().HotItemCount != 1 {
			t.Fatalf("expected wm0=%d wm1=%d hot=1, got wm0=%d wm1=%d stats=%+v",
				now+30, now+20, wm0, wm1, tbl.Stats())
		}
		// Cancel norm-20-cancel in LaneNormal.
		if err := tbl.CancelItem(ctx, queue.CancelItemReq{
			Pointer:    ptr,
			ItemIDHash: queue.HashItemID([]byte("norm-20-cancel")),
			GroupID:    gid,
		}); err != nil {
			t.Fatalf("CancelItem norm-20-cancel: %v", err)
		}

		// Claim 1 item at a time: MUST observe exact global order prio-30 -> prio-35 -> norm-40 -> hot-50!
		wantOrder := []string{"prio-30", "prio-35", "norm-40", "hot-50"}
		for i, want := range wantOrder {
			clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "w1"})
			if err != nil || len(clm.Items) != 1 {
				t.Fatalf("claim %d (%s): items=%+v err=%v", i, want, clm.Items, err)
			}
			if string(clm.Items[0].ItemID) != want {
				t.Fatalf("claim %d order violation: got %s want %s", i, clm.Items[0].ItemID, want)
			}
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: clm.Items[0].ItemIDHash,
				LeaseToken: clm.Items[0].LeaseToken,
			}); err != nil {
				t.Fatalf("Ack %s: %v", want, err)
			}
		}
	})

	t.Run("scavenge_only_canceled_ack_lease_succeeds_cleanly", func(t *testing.T) {
		env := openRealEnv(t, 2702, nil, nil)
		tbl := env.sh.Table()
		ptr := makePtr(1, 0, 2702)
		now := env.clk.NowMS()
		gid := makeGroupIDWithTS(now, 2)

		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("scav-cancel-1"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("p"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 1000,
			ClientID:   "w1",
		})
		if err != nil || len(c1.Items) != 1 {
			t.Fatalf("ClaimBatch: items=%+v err=%v", c1.Items, err)
		}
		// Expire the lease.
		env.clk.Advance(2 * time.Second)

		// During queue.scavenge.before_stage, cancel the item so its tombstone
		// is installed AND its lease is removed from inProg BEFORE Scavenge
		// builds/stages its OpAckLease{IsScavenge: true} batch!
		var fired atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.scavenge.before_stage" && fired.CompareAndSwap(false, true) {
				if err := tbl.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: c1.Items[0].ItemIDHash,
					GroupID:    gid,
				}); err != nil {
					t.Errorf("CancelItem during scavenge.before_stage: %v", err)
				}
			}
		})
		defer sim.SetPointHook(nil)

		resp, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
		sim.SetPointHook(nil)
		if err != nil {
			t.Fatalf("Scavenge with canceled-while-in-flight OpAckLease MUST succeed cleanly, got err=%v", err)
		}
		if !fired.Load() {
			t.Fatalf("expected queue.scavenge.before_stage hook to fire")
		}
		if resp.Requeued != 0 || resp.DroppedCanceled != 0 {
			t.Fatalf("expected Requeued=0 DroppedCanceled=0, got %+v", resp)
		}
	})
}

func TestInProgMinHeapCorrectnessAndFastPath(t *testing.T) {
	ip := newInProgStore()
	ptr := perfTestPtr(1, 1, 1, 4, 4)

	if got := ip.DetectExpiredLeases(1000, 10); len(got) != 0 {
		t.Fatalf("empty store returned %d expired", len(got))
	}

	// Insert 100 leases expiring at 5000..5099.
	for i := 0; i < 100; i++ {
		ip.Put(&InProgEntry{
			Pointer:          ptr,
			ItemIDHash:       coldqueue.ItemKeyFromUint64(uint64(i + 1)),
			LeaseToken:       uint64(i + 1),
			LeaseExpiresAtMS: 5000 + int64(i),
		})
	}
	if got := ip.DetectExpiredLeases(4999, 10); len(got) != 0 {
		t.Fatalf("expected 0 expired before min expiry, got %d", len(got))
	}

	// Extend earliest lease (id=1, 5000 -> 6000); new min must immediately be 5001!
	if found, matched, _ := ip.Extend(coldqueue.ItemKeyFromUint64(1), 1, 6000, 10); !found || !matched {
		t.Fatalf("Extend(1) failed: found=%v matched=%v", found, matched)
	}
	if got := ip.DetectExpiredLeases(5000, 10); len(got) != 0 {
		t.Fatalf("expected 0 expired at 5000 after extending id=1, got %d", len(got))
	}

	// Remove id=2 (5001); new min must immediately be 5002!
	if _, found, matched := ip.Remove(coldqueue.ItemKeyFromUint64(2), 2, true); !found || !matched {
		t.Fatalf("Remove(2) failed")
	}
	if got := ip.DetectExpiredLeases(5001, 10); len(got) != 0 {
		t.Fatalf("expected 0 expired at 5001 after removing id=2, got %d", len(got))
	}

	// At 5005, ids 3,4,5,6 (expiries 5002,5003,5004,5005) must all be detected.
	got := ip.DetectExpiredLeases(5005, 10)
	if len(got) != 4 {
		t.Fatalf("expected 4 expired at 5005, got %d", len(got))
	}
	// Cap maxItems=2 must return exactly 2.
	if got2 := ip.DetectExpiredLeases(5005, 2); len(got2) != 2 {
		t.Fatalf("expected 2 expired with maxItems=2, got %d", len(got2))
	}
}

func TestClaimBatchPreCapsWireLen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:        1,
		Log:           log,
		Clock:         clk,
		ArenaMaxBytes: 64 << 20,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	ptr := perfTestPtr(1, 1, 1, 88, 88)
	gid := makeGroupIDWithTS(now, 1)
	bigPayload := bytes.Repeat([]byte("P"), 3<<20)
	for i := 0; i < 8; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("big-%d", i)),
			AtMS:    now,
			Payload: bigPayload,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
	}

	log.mu.Lock()
	recsBefore := len(log.records)
	log.mu.Unlock()

	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 8, LeaseTTLMS: 10_000})
	if err != nil {
		t.Fatalf("ClaimBatch failed: %v", err)
	}
	// With Always-Lean OpClaim, payloads are omitted from the WAL record
	// (~200 B/claim -> <4 KiB total), while ClaimBatch still caps cumulative
	// response payload bytes at overlayMaxPayload/2 (16 MiB) so ClaimBatchResp /
	// ClaimWorkResp never exceeds bulk RPC frame limits (5 x 3 MiB = 15 MiB).
	if len(resp.Items) != 5 {
		t.Fatalf("expected 5 claimed 3 MiB items (15 MiB <= 16 MiB response cap), got %d", len(resp.Items))
	}
	if resp.RemainingCount != 3 {
		t.Fatalf("expected RemainingCount=3, got %d", resp.RemainingCount)
	}
	for i, it := range resp.Items {
		if len(it.Payload) != len(bigPayload) {
			t.Fatalf("claimed item %d payload len=%d, want %d", i, len(it.Payload), len(bigPayload))
		}
	}
	log.mu.Lock()
	claimRecLen := len(log.records[recsBefore].Payload)
	log.mu.Unlock()
	if claimRecLen >= 4<<10 {
		t.Fatalf("lean 5-item ClaimBatch WAL record len=%d, want <4 KiB", claimRecLen)
	}
}
