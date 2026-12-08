package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ============================================================================
// 5. Unleased MutateItemByID across Hot, L0, Cold, InProg + WAL Replay
// ============================================================================

func TestMutateItemByID_AllTiersAndReplay(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	ptr := makeScopedPtr(1, 2, 3, 4, 1, 55)
	gid := makeGroupIDWithTS(now, 1)

	// Missing item -> ErrNotFound.
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: queue.HashItemID([]byte("nope")),
		Delete:     true,
	}); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("MutateItemByID(missing) err = %v, want ErrNotFound", err)
	}

	// 1. Hot item: bump attempt via Claim+Requeue, then MutateItemByID(SetAtMS->L0, ResetAttempt, ReplacePayload).
	rHot, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("m-hot"),
		GroupID: gid,
		AtMS:    now,
		Payload: []byte("hot-old"),
	})
	if err != nil {
		t.Fatalf("Enqueue m-hot: %v", err)
	}
	cHot, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cHot.Items) != 1 {
		t.Fatalf("ClaimBatch m-hot: %v", err)
	}
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: rHot.ItemIDHash,
		LeaseToken: cHot.Items[0].LeaseToken,
		NewAtMS:    now,
	}); err != nil {
		t.Fatalf("Requeue m-hot: %v", err)
	}
	if it, err := tbl.GetItem(ctx, rHot.ItemIDHash); err != nil || it.Attempt != 1 {
		t.Fatalf("m-hot before mutate: it=%+v err=%v", it, err)
	}

	// Mutate m-hot: push to L0 (now+25s) and reset attempt to 0!
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   rHot.ItemIDHash,
		HasAtMS:      true,
		NewAtMS:      now + 25_000,
		ResetAttempt: true,
	}); err != nil {
		t.Fatalf("MutateItemByID(hot->L0): %v", err)
	}
	itHotMoved, err := tbl.GetItem(ctx, rHot.ItemIDHash)
	if err != nil {
		t.Fatalf("GetItem(m-hot after mutate): %v", err)
	}
	if itHotMoved.Location != queue.ItemLocL0 || itHotMoved.AtMS != now+25_000 || itHotMoved.Attempt != 0 ||
		!bytes.Equal(itHotMoved.Payload, []byte("hot-old")) {
		t.Fatalf("m-hot after mutate = %+v", itHotMoved)
	}

	// 2. L0 item -> promote back to Hot via MutateItemByID(NewAtMS = now).
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: rHot.ItemIDHash,
		HasAtMS:    true,
		NewAtMS:    now,
	}); err != nil {
		t.Fatalf("MutateItemByID(L0->hot): %v", err)
	}
	itBackHot, err := tbl.GetItem(ctx, rHot.ItemIDHash)
	if err != nil {
		t.Fatalf("GetItem(back-in-hot): %v", err)
	}
	if itBackHot.Location != queue.ItemLocHot || itBackHot.AtMS != now ||
		!bytes.Equal(itBackHot.Payload, []byte("hot-old")) {
		t.Fatalf("m-hot back in hot = %+v", itBackHot)
	}

	// 3. InProg item: replace payload via leased Requeue, in-place ResetAttempt, then reschedule with HasAtMS!
	cHot2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cHot2.Items) != 1 {
		t.Fatalf("ClaimBatch m-hot 2: %v", err)
	}
	// Requeue once with ReplacePayload to get Attempt=1, then claim again so InProg has Attempt=1.
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash:     rHot.ItemIDHash,
		LeaseToken:     cHot2.Items[0].LeaseToken,
		NewAtMS:        now,
		ReplacePayload: true,
		Payload:        []byte("inprog-updated"),
	}); err != nil {
		t.Fatalf("Requeue m-hot 2: %v", err)
	}
	cHot3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	if err != nil || len(cHot3.Items) != 1 || cHot3.Items[0].Attempt != 1 {
		t.Fatalf("ClaimBatch m-hot 3: items=%+v err=%v", cHot3.Items, err)
	}
	// In-place ResetAttempt while InProg (no HasAtMS).
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   rHot.ItemIDHash,
		ResetAttempt: true,
	}); err != nil {
		t.Fatalf("MutateItemByID(InProg in-place): %v", err)
	}
	itIP, err := tbl.GetItem(ctx, rHot.ItemIDHash)
	if err != nil || itIP.Location != queue.ItemLocInProg || !itIP.InProgress ||
		itIP.Attempt != 0 || !bytes.Equal(itIP.Payload, []byte("inprog-updated")) {
		t.Fatalf("InProg after in-place mutate: it=%+v err=%v", itIP, err)
	}
	// Reschedule InProg item with HasAtMS!
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: rHot.ItemIDHash,
		HasAtMS:    true,
		NewAtMS:    now + 50,
	}); err != nil {
		t.Fatalf("MutateItemByID(InProg reschedule): %v", err)
	}
	itResched, err := tbl.GetItem(ctx, rHot.ItemIDHash)
	if err != nil || itResched.Location != queue.ItemLocHot || itResched.InProgress || itResched.AtMS != now+50 {
		t.Fatalf("InProg after reschedule: it=%+v err=%v", itResched, err)
	}
	// Delete m-hot cleanly.
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: rHot.ItemIDHash, Delete: true}); err != nil {
		t.Fatalf("MutateItemByID(delete hot): %v", err)
	}
	if _, err := tbl.GetItem(ctx, rHot.ItemIDHash); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("deleted hot item still found: err=%v", err)
	}

	// 4. Cold item: spill items to cold, mutate one (SetAtMS) and delete another!
	var coldHashes [4]queue.ItemKey
	for i := 0; i < 4; i++ {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("m-cold-%d", i)),
			GroupID: gid,
			AtMS:    now + int64(i*100),
			Payload: []byte(fmt.Sprintf("cold-orig-%d", i)),
		})
		if err != nil {
			t.Fatalf("Enqueue m-cold-%d: %v", i, err)
		}
		coldHashes[i] = r.ItemIDHash
	}
	tbl.SetPersistedCommitLSN(log.LastLSN())
	if _, _, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN()); err != nil {
		t.Fatalf("SpillAndCheckpoint: %v", err)
	}
	// Verify m-cold-2 and m-cold-3 are in Cold.
	if it2, err := tbl.GetItem(ctx, coldHashes[2]); err != nil || it2.Location != queue.ItemLocCold {
		t.Fatalf("expected m-cold-2 in Cold: it=%+v err=%v", it2, err)
	}
	if it3, err := tbl.GetItem(ctx, coldHashes[3]); err != nil || it3.Location != queue.ItemLocCold {
		t.Fatalf("expected m-cold-3 in Cold: it=%+v err=%v", it3, err)
	}

	// Mutate cold item m-cold-2: move AtMS to now-10 (earliest!) while preserving payload.
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: coldHashes[2],
		HasAtMS:    true,
		NewAtMS:    now - 10,
	}); err != nil {
		t.Fatalf("MutateItemByID(cold mutate): %v", err)
	}
	// Delete cold item m-cold-3.
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash: coldHashes[3],
		Delete:     true,
	}); err != nil {
		t.Fatalf("MutateItemByID(cold delete): %v", err)
	}

	// Advance clock and claim ALL remaining items -> MUST get m-cold-2, m-cold-0, m-cold-1,
	// and NEVER the stale cold copy of m-cold-2 or deleted m-cold-3!
	clk.Advance(1 * time.Second)
	var claimedIDs []string
	var claimedPayloads []string
	for {
		c, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 10})
		if err != nil {
			t.Fatalf("ClaimBatch drain: %v", err)
		}
		if len(c.Items) == 0 {
			break
		}
		for _, it := range c.Items {
			claimedIDs = append(claimedIDs, string(it.ItemID))
			claimedPayloads = append(claimedPayloads, string(it.Payload))
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}); err != nil {
				t.Fatalf("AckLease drain: %v", err)
			}
		}
	}
	wantIDs := []string{"m-cold-2", "m-cold-0", "m-cold-1"}
	wantPLs := []string{"cold-orig-2", "cold-orig-0", "cold-orig-1"}
	if len(claimedIDs) != len(wantIDs) {
		t.Fatalf("claimedIDs = %v, want %v", claimedIDs, wantIDs)
	}
	for i := range wantIDs {
		if claimedIDs[i] != wantIDs[i] || claimedPayloads[i] != wantPLs[i] {
			t.Fatalf("claimed[%d] = (%s, %s), want (%s, %s)", i, claimedIDs[i], claimedPayloads[i], wantIDs[i], wantPLs[i])
		}
	}

	// Verify exact resource conservation (0 leaks!).
	st := tbl.Stats()
	if st.BacklogSize != 0 || st.InProgCount != 0 || st.HotItemCount != 0 || st.L0ItemCount != 0 ||
		st.ColdItemCount != 0 || st.AllocatedHotChunks != 0 {
		t.Fatalf("conservation failed after MutateItemByID drain: %+v", st)
	}

	// 5. Verify 100% deterministic WAL replay from LSN 0 produces identical empty conserved state!
	replayTbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.MaxKHot = 2
		o.MinKHot = 2
	})
	defer func() { _ = replayTbl.Close() }()
	for _, rec := range log.RecordsAfter(0) {
		if err := replayTbl.AddReplicated(rec.LSN, rec.Payload); err != nil {
			t.Fatalf("replay AddReplicated(%d): %v", rec.LSN, err)
		}
		if err := replayTbl.Commit(rec.LSN); err != nil {
			t.Fatalf("replay Commit(%d): %v", rec.LSN, err)
		}
		replayTbl.SetPersistedCommitLSN(rec.LSN)
	}
	rst := replayTbl.Stats()
	if rst.BacklogSize != 0 || rst.InProgCount != 0 || rst.HotItemCount != 0 || rst.L0ItemCount != 0 ||
		rst.ColdItemCount != 0 || rst.AllocatedHotChunks != 0 {
		t.Fatalf("WAL replay conservation failed: %+v", rst)
	}
}

// TestMutateItemByID_UnleasedOnlyRejectsActiveLease verifies that
// MutateItemByID with UnleasedOnly=true atomically rejects leased items with
// ErrItemLeased without revoking their lease token, while allowing unleased mutations.
func TestMutateItemByID_UnleasedOnlyRejectsActiveLease(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(10, 20, 30)
	r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("leased-item"),
		GroupID: makeGroupIDWithTS(clk.NowMS(), 1),
		AtMS:    clk.NowMS(),
		Payload: []byte("p1"),
	})
	if err != nil {
		t.Fatalf("Enqueue r1: %v", err)
	}
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, ClientID: "exec-1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: err=%v len=%d", err, len(cl.Items))
	}
	tok := cl.Items[0].LeaseToken

	// 1. Reschedule with UnleasedOnly=true on leased item -> ErrItemLeased.
	err = tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   r1.ItemIDHash,
		HasAtMS:      true,
		NewAtMS:      clk.NowMS() + 50_000,
		UnleasedOnly: true,
	})
	if !errors.Is(err, queue.ErrItemLeased) {
		t.Fatalf("MutateItemByID(HasAtMS, UnleasedOnly) on leased item = %v, want ErrItemLeased", err)
	}

	// 2. Delete with UnleasedOnly=true on leased item -> ErrItemLeased.
	err = tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   r1.ItemIDHash,
		Delete:       true,
		UnleasedOnly: true,
	})
	if !errors.Is(err, queue.ErrItemLeased) {
		t.Fatalf("MutateItemByID(Delete, UnleasedOnly) on leased item = %v, want ErrItemLeased", err)
	}

	// 3. Also test atomic apply-level guard directly via WAL record (zero TOCTOU).
	walMut := Mutation{
		Op:                 OpMutateItemByID,
		ItemIDHash:         r1.ItemIDHash,
		NowMS:              clk.NowMS(),
		MutateHasAtMS:      true,
		AtMS:               clk.NowMS() + 99_000,
		MutateUnleasedOnly: true,
	}
	encoded := AppendMutation(nil, &walMut)
	dec, err := DecodeMutations(nil, encoded)
	if err != nil || len(dec) != 1 || !dec[0].MutateUnleasedOnly {
		t.Fatalf("MutateUnleasedOnly codec round-trip failed: err=%v dec=%+v", err, dec)
	}
	s, err := log.Stage(encoded)
	if err != nil {
		t.Fatalf("log.Stage(UnleasedOnly): %v", err)
	}
	if err := log.Finish(ctx, s); err != nil {
		t.Fatalf("log.Finish(UnleasedOnly): %v", err)
	}

	// Lease token must still be 100% intact!
	if err := tbl.ExtendLease(ctx, queue.ExtendLeaseReq{
		ItemIDHash:    r1.ItemIDHash,
		LeaseToken:    tok,
		NewLeaseTTLMS: 30_000,
		ClientID:      "exec-1",
	}); err != nil {
		t.Fatalf("ExtendLease after rejected UnleasedOnly mutations failed: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: r1.ItemIDHash,
		LeaseToken: tok,
		ClientID:   "exec-1",
	}); err != nil {
		t.Fatalf("AckLease after rejected UnleasedOnly mutations failed: %v", err)
	}

	// 4. Unleased item with UnleasedOnly=true succeeds.
	r2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("unleased-item"),
		GroupID: makeGroupIDWithTS(clk.NowMS(), 2),
		AtMS:    clk.NowMS(),
		Payload: []byte("p2"),
	})
	if err != nil {
		t.Fatalf("Enqueue r2: %v", err)
	}
	newAt := clk.NowMS() + 20_000
	if err := tbl.MutateItemByID(ctx, queue.MutateItemByIDReq{
		ItemIDHash:   r2.ItemIDHash,
		HasAtMS:      true,
		NewAtMS:      newAt,
		UnleasedOnly: true,
	}); err != nil {
		t.Fatalf("MutateItemByID(UnleasedOnly) on unleased item failed: %v", err)
	}
	got, err := tbl.GetItem(ctx, r2.ItemIDHash)
	if err != nil || got.AtMS != newAt {
		t.Fatalf("GetItem after UnleasedOnly mutate: err=%v AtMS=%d want %d", err, got.AtMS, newAt)
	}
}
