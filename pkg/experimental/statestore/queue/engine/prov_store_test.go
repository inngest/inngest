package engine

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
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
