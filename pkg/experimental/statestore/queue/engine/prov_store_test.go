package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestVolatileLeaseTokenLayoutAndTermTag(t *testing.T) {
	prefix := queue.LeaseTokenPrefixForShard(42)
	ps := newProvStore(prefix, 7)

	ptr := makePtr(1, 2, 3)
	k1 := queue.HashItemID([]byte("item-1"))
	tok1, ok := ps.Reserve(provEntry{Pointer: ptr, ItemIDHash: k1, LeaseExpiresAtMS: 1000})
	if !ok {
		t.Fatal("Reserve(k1) failed")
	}
	if !queue.IsVolatileLeaseToken(tok1) {
		t.Fatalf("expected volatile bit set on %x", tok1)
	}
	if got := queue.ShardIDFromLeaseToken(tok1); got != 42 {
		t.Fatalf("ShardIDFromLeaseToken = %d, want 42", got)
	}
	tag1 := queue.TermTagFromVolatileLeaseToken(tok1)
	if tag1 != 7 {
		t.Fatalf("TermTagFromVolatileLeaseToken = %d, want 7", tag1)
	}
	// Duplicate reserve for the same item must be rejected.
	if _, dup := ps.Reserve(provEntry{Pointer: ptr, ItemIDHash: k1, LeaseExpiresAtMS: 2000}); dup {
		t.Fatal("expected duplicate Reserve to fail")
	}

	ps.SetTerm(8)
	k2 := queue.HashItemID([]byte("item-2"))
	tok2, ok := ps.Reserve(provEntry{Pointer: ptr, ItemIDHash: k2, LeaseExpiresAtMS: 2000})
	if !ok {
		t.Fatal("Reserve(k2) failed")
	}
	if tag2 := queue.TermTagFromVolatileLeaseToken(tok2); tag2 == tag1 || tag2 != 8 {
		t.Fatalf("expected new termTag 8 != %d, got %d", tag1, tag2)
	}

	if got := ps.CountForPointer(ptr); got != 2 {
		t.Fatalf("CountForPointer = %d, want 2", got)
	}
	if got := ps.MaxExpiryForPointer(ptr); got != 2000 {
		t.Fatalf("MaxExpiryForPointer = %d, want 2000", got)
	}
	if exp := ps.CollectExpired(1500, 10); len(exp) != 1 || exp[0].ItemIDHash != k1 {
		t.Fatalf("CollectExpired(1500) = %+v, want [k1]", exp)
	}
	if _, deleted := ps.DeleteIfExpired(k1, tok1, 999); deleted {
		t.Fatal("DeleteIfExpired should reject unexpired entry")
	}
	if _, deleted := ps.DeleteIfExpired(k1, tok1, 1000); !deleted {
		t.Fatal("DeleteIfExpired should delete expired entry")
	}
	if _, deleted := ps.DeleteIfToken(k2, tok1); deleted {
		t.Fatal("DeleteIfToken should reject wrong token")
	}
	if _, deleted := ps.DeleteIfToken(k2, tok2); !deleted {
		t.Fatal("DeleteIfToken should delete matching token")
	}
	if ps.Len() != 0 {
		t.Fatalf("provStore Len = %d, want 0", ps.Len())
	}
}

func TestHeadWindowHelpersSkipVolatileReservations(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:           1,
		Log:              log,
		Clock:            clk,
		LeaseTokenPrefix: queue.LeaseTokenPrefixForShard(9),
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	// Replicated tokens must stay strictly below LeaseTokenVolatileBit.
	repTok := tbl.allocLeaseToken()
	if queue.IsVolatileLeaseToken(repTok) {
		t.Fatalf("allocLeaseToken returned volatile token %x", repTok)
	}
	if got := queue.ShardIDFromLeaseToken(repTok); got != 9 {
		t.Fatalf("ShardIDFromLeaseToken(repTok) = %d, want 9", got)
	}

	ptr := makePtr(10, 20, 30)
	now := clk.NowMS()
	k1 := queue.HashItemID([]byte("h1"))
	k2 := queue.HashItemID([]byte("h2"))
	for i, id := range []string{"h1", "h2"} {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			AtMS:    now + int64(i*100),
		}); err != nil {
			t.Fatalf("Enqueue(%s): %v", id, err)
		}
	}

	// Simulate a volatile reservation on h1 while h1 remains physically in ps.hw.
	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	tok, ok := tbl.prov.Reserve(provEntry{
		Pointer:          ptr,
		ItemIDHash:       k1,
		AtMS:             now,
		LeaseExpiresAtMS: now + 2000,
	})
	if !ok {
		st.mu.Unlock()
		t.Fatal("Reserve(k1) failed")
	}
	ps.addProvisionalLocked(now + 2000)
	if got := tbl.unreservedHotLenLocked(ps); got != 1 {
		st.mu.Unlock()
		t.Fatalf("unreservedHotLenLocked = %d, want 1", got)
	}
	if minE, hasMin := tbl.peekMinUnreservedLocked(ps); !hasMin || minE.ItemIDHash != k2 {
		st.mu.Unlock()
		t.Fatalf("peekMinUnreservedLocked = (%+v, %v), want h2", minE, hasMin)
	}
	// PopEvictableTailFiltered must skip reserved h1 even when popping everything.
	popped := ps.hw.PopEvictableTailFiltered(10, tbl.AppliedLSN(), tbl.prov.Has, nil)
	if len(popped) != 1 || popped[0].ItemIDHash != k2 {
		st.mu.Unlock()
		t.Fatalf("PopEvictableTailFiltered = %+v, want only h2", popped)
	}
	ps.hw.Insert(popped[0])
	st.mu.Unlock()

	// GetItem projects volatile reservation as ItemLocInProg + Provisional: true.
	got, err := tbl.GetItem(ctx, k1)
	if err != nil {
		t.Fatalf("GetItem(k1): %v", err)
	}
	if got.Location != queue.ItemLocInProg || !got.Provisional || got.LeaseToken != tok {
		t.Fatalf("GetItem(k1) = loc:%v prov:%v tok:%x, want InProg/true/%x", got.Location, got.Provisional, got.LeaseToken, tok)
	}

	// PeekPointer, ScopeStats, ListPointers, DepthStats, and Watchdog all see
	// h1 as provisionally in-progress and h2 as queued.
	peeked, err := tbl.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptr, MaxItems: 10})
	if err != nil || len(peeked) != 1 || peeked[0].ItemIDHash != k2 {
		t.Fatalf("PeekPointer = %+v, err=%v, want [h2]", peeked, err)
	}
	ss := tbl.ScopeStats(ptr.Scope, queue.ScopeLevelL4)
	if ss.InProgCount != 1 || ss.ReadyCount+ss.FutureCount != 1 {
		t.Fatalf("ScopeStats = %+v, want InProg=1, Ready+Future=1", ss)
	}
	ds := tbl.DepthStats()
	if ds.Backlog != 1 || ds.Hot != 1 || ds.InProgress != 1 {
		t.Fatalf("DepthStats = %+v, want Backlog=1 Hot=1 InProgress=1", ds)
	}
	if viols := tbl.VerifyWatchdogInvariants(now); len(viols) != 0 {
		t.Fatalf("VerifyWatchdogInvariants violations: %+v", viols)
	}

	// Canceling h1 must clean up its volatile reservation without leaking provCount.
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{ItemIDHash: k1}); err != nil {
		t.Fatalf("CancelItem(k1): %v", err)
	}
	if tbl.prov.Len() != 0 {
		t.Fatalf("prov.Len() = %d after CancelItem, want 0", tbl.prov.Len())
	}
	if viols := tbl.VerifyWatchdogInvariants(now); len(viols) != 0 {
		t.Fatalf("VerifyWatchdogInvariants after cancel: %+v", viols)
	}
}

func TestClearVolatileProvisionals_FenceAndPromotionRotatesTermTag(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	walFS := sim.NewSimFS(sim.NewRand(7701))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     5,
		VShard:      5,
		WAL:         w,
		Clock:       clk,
		Term:        1,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	tbl := sh.Table()
	ptr := makePtr(10, 20, 30)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("fence-item-1"),
		AtMS:    clk.NowMS(),
		Payload: []byte("p"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "w1",
	})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("ClaimBatch term 1: len=%d err=%v", len(cl1.Items), err)
	}
	tok1 := cl1.Items[0].LeaseToken
	if got := queue.TermTagFromVolatileLeaseToken(tok1); got != 1 {
		t.Fatalf("term 1 volatile tag = %d, want 1", got)
	}
	if tbl.prov.Len() != 1 {
		t.Fatalf("prov.Len() = %d, want 1", tbl.prov.Len())
	}

	// Fencing the shard runtime must clear all volatile provisional reservations via LifecycleObserver.
	if _, _, _, err := sh.Runtime().Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if tbl.prov.Len() != 0 {
		t.Fatalf("prov.Len() after Fence = %d, want 0", tbl.prov.Len())
	}
	if lp := sh.ListPointers(ptr.Scope, queue.ScopeLevelL4); len(lp) != 1 || lp[0].ProvisionalCount != 0 || lp[0].AwaitingConfirm {
		t.Fatalf("ListPointers after Fence = %+v, want ProvisionalCount=0 AwaitingConfirm=false", lp)
	}
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("VerifyWatchdogInvariants after Fence: %+v", viols)
	}

	// Unfencing at term 2 rotates the volatile term tag so re-claiming issues a distinct token.
	if err := sh.Runtime().Unfence(2); err != nil {
		t.Fatalf("Unfence(2): %v", err)
	}
	cl2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "w2",
	})
	if err != nil || len(cl2.Items) != 1 {
		t.Fatalf("ClaimBatch term 2: len=%d err=%v", len(cl2.Items), err)
	}
	tok2 := cl2.Items[0].LeaseToken
	if tok2 == tok1 {
		t.Fatalf("re-claimed token %#x collided with term 1 token %#x", tok2, tok1)
	}
	if got := queue.TermTagFromVolatileLeaseToken(tok2); got == 0 || got == queue.TermTagFromVolatileLeaseToken(tok1) {
		t.Fatalf("term 2 volatile tag = %d, want non-zero and distinct from term 1 tag %d", got, queue.TermTagFromVolatileLeaseToken(tok1))
	}
	// Stale term 1 token must fail ConfirmLease; term 2 token succeeds.
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: cl1.Items[0].ItemIDHash,
		LeaseToken: tok1,
		LeaseTTLMS: 30_000,
		ClientID:   "w1",
	}); !errors.Is(err, queue.ErrInvalidLease) {
		t.Fatalf("ConfirmLease stale term 1 token: got %v, want ErrInvalidLease", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: cl2.Items[0].ItemIDHash,
		LeaseToken: tok2,
		LeaseTTLMS: 30_000,
		ClientID:   "w2",
	}); err != nil {
		t.Fatalf("ConfirmLease term 2 token: %v", err)
	}
}

func TestReleaseVolatileTokens_OnlyRemovesMatchingTokens(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk, InitTerm: 3})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(1, 2, 99)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("rel-1"),
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: true,
	})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(cl.Items), err)
	}

	// Calling ReleaseVolatileTokens with a mismatched token must leave the active reservation intact.
	wrong := cl.Items[0]
	wrong.LeaseToken++
	tbl.ReleaseVolatileTokens(ptr, []queue.ClaimedItem{wrong})
	if tbl.prov.Len() != 1 {
		t.Fatalf("mismatched ReleaseVolatileTokens dropped active reservation")
	}

	// Calling with the exact token drops it cleanly with 0 WAL advance.
	lsn0 := tbl.AppliedLSN()
	tbl.ReleaseVolatileTokens(ptr, cl.Items)
	if tbl.prov.Len() != 0 {
		t.Fatalf("matching ReleaseVolatileTokens left %d entries", tbl.prov.Len())
	}
	if got := tbl.AppliedLSN(); got != lsn0 {
		t.Fatalf("ReleaseVolatileTokens wrote WAL: %d -> %d", lsn0, got)
	}
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("VerifyWatchdogInvariants: %+v", viols)
	}
}

func TestProvStore_SetTermMod256AvoidsCollision(t *testing.T) {
	prefix := queue.LeaseTokenPrefixForShard(7)
	ps := newProvStore(prefix, 1)
	ptr := makePtr(1, 2, 3)

	k1 := queue.HashItemID([]byte("mod256-1"))
	tok1, ok := ps.Reserve(provEntry{Pointer: ptr, ItemIDHash: k1, LeaseExpiresAtMS: 1000})
	if !ok {
		t.Fatal("Reserve(k1) failed")
	}
	tag1 := queue.TermTagFromVolatileLeaseToken(tok1)
	if tag1 != 1 {
		t.Fatalf("term 1 tag = %d, want 1", tag1)
	}

	// Term 256 has low byte 0, which clamps to 1 and collides with tag1=1 unless
	// SetTerm clamps before comparing against s.termTag.
	ps.SetTerm(256)
	k2 := queue.HashItemID([]byte("mod256-2"))
	tok2, ok := ps.Reserve(provEntry{Pointer: ptr, ItemIDHash: k2, LeaseExpiresAtMS: 2000})
	if !ok {
		t.Fatal("Reserve(k2) failed")
	}
	tag2 := queue.TermTagFromVolatileLeaseToken(tok2)
	if tag2 == tag1 {
		t.Fatalf("SetTerm(256) collided with term 1 tag %d", tag1)
	}

	// Term 0 (e.g. fence/checkpoint restore) must also rotate away from current tag.
	ps.SetTerm(0)
	k3 := queue.HashItemID([]byte("mod256-3"))
	tok3, ok := ps.Reserve(provEntry{Pointer: ptr, ItemIDHash: k3, LeaseExpiresAtMS: 3000})
	if !ok {
		t.Fatal("Reserve(k3) failed")
	}
	tag3 := queue.TermTagFromVolatileLeaseToken(tok3)
	if tag3 == tag2 {
		t.Fatalf("SetTerm(0) did not rotate away from tag %d", tag2)
	}
}

func TestSetFencedClearsVolatileProvisionalsAndGatesOps(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	walFS := sim.NewSimFS(sim.NewRand(7702))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     6,
		VShard:      6,
		WAL:         w,
		Clock:       clk,
		Term:        1,
		AutoPersist: true,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()

	tbl := sh.Table()
	ptr := makePtr(11, 21, 31)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("setfenced-1"),
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  10_000,
		Provisional: true,
	})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(cl.Items), err)
	}
	if tbl.prov.Len() != 1 {
		t.Fatalf("prov.Len() = %d, want 1", tbl.prov.Len())
	}

	// SetFenced(true) must fire LifecycleObserver.OnFenced() and clear volatile provisionals.
	sh.Runtime().SetFenced(true)
	if tbl.prov.Len() != 0 {
		t.Fatalf("prov.Len() after SetFenced(true) = %d, want 0", tbl.prov.Len())
	}

	// All zero-WAL primary operations must reject with ErrFenced while fenced.
	if _, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  10_000,
		Provisional: true,
	}); !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("fenced ClaimBatch(Provisional:true) err = %v, want ErrFenced", err)
	}
	if err := tbl.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr,
		Items:   []queue.AckLeaseReq{{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}},
	}); !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("fenced UnclaimAndPark err = %v, want ErrFenced", err)
	}
	if _, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10}); !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("fenced Scavenge err = %v, want ErrFenced", err)
	}
	if _, err := tbl.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken, LeaseTTLMS: 30_000}},
	}); !errors.Is(err, queue.ErrFenced) {
		t.Fatalf("fenced ConfirmLeaseBatch err = %v, want ErrFenced", err)
	}
}

func TestRejectedConfirmDoesNotDeleteActiveProvisionalOrCorruptCount(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk, InitTerm: 1})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptr := makePtr(3, 4, 5)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("c1-race"),
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Worker 1 claims provisionally, then loses its reservation and Worker 2 claims with a new token.
	cl1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || len(cl1.Items) != 1 {
		t.Fatalf("ClaimBatch 1: len=%d err=%v", len(cl1.Items), err)
	}
	tok1 := cl1.Items[0].LeaseToken
	k1 := cl1.Items[0].ItemIDHash
	tbl.ReleaseVolatileTokens(ptr, cl1.Items)

	cl2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, Provisional: true})
	if err != nil || len(cl2.Items) != 1 {
		t.Fatalf("ClaimBatch 2: len=%d err=%v", len(cl2.Items), err)
	}
	tok2 := cl2.Items[0].LeaseToken
	if tok2 == tok1 {
		t.Fatalf("expected distinct tokens, got %#x", tok1)
	}

	// Pause the scope so a stale in-flight OpClaim(Confirm:true, tok1) from Worker 1
	// hits rejectConfirmLocked in applyClaim.
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: ptr.Scope.L4}); err != nil {
		t.Fatalf("PauseScope: %v", err)
	}
	rec, err := tbl.prepareOverlayRec([]Mutation{{
		Op:             OpClaim,
		Pointer:        ptr,
		ItemIDHash:     k1,
		LeaseToken:     tok1,
		LeaseExpiresAt: clk.NowMS() + 30_000,
		NowMS:          clk.NowMS(),
		Confirm:        true,
	}}, true)
	if err != nil {
		t.Fatalf("prepareOverlayRec: %v", err)
	}
	s, err := tbl.stagePreparedBypassLocked(rec)
	if err != nil {
		tbl.releaseOverlayRec(rec)
		t.Fatalf("stagePreparedBypassLocked: %v", err)
	}
	if err := log.Finish(ctx, s); err != nil {
		tbl.releaseOverlayRec(rec)
		t.Fatalf("log.Finish: %v", err)
	}
	_ = tbl.waitOverlayOutcome(s.LSN, rec)
	tbl.releaseOverlayRec(rec)

	// Worker 2's live reservation and ps.provisionalCount must remain completely intact.
	pe, ok := tbl.prov.Get(k1)
	if !ok || pe.LeaseToken != tok2 {
		t.Fatalf("prov.Get(k1) = (%+v, %v), want live tok2=%#x", pe, ok, tok2)
	}
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("VerifyWatchdogInvariants after rejected stale confirm: %+v", viols)
	}

	// Unpause and confirm with Worker 2's token: must succeed cleanly.
	if err := tbl.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: ptr.Scope.L4}); err != nil {
		t.Fatalf("UnpauseScope: %v", err)
	}
	if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: k1, LeaseToken: tok2, LeaseTTLMS: 30_000}); err != nil {
		t.Fatalf("ConfirmLease(tok2) after unpause: %v", err)
	}
}
