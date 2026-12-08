package engine

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func TestRunIndexEntrySizeExact32Bytes(t *testing.T) {
	if sz := unsafe.Sizeof(RunIndexEntry{}); sz != 32 {
		t.Fatalf("unsafe.Sizeof(RunIndexEntry{}) = %d, want 32", sz)
	}
	if sz := unsafe.Sizeof(indexSprig{}); sz != 192 || sz%64 != 0 {
		t.Fatalf("unsafe.Sizeof(indexSprig{}) = %d, want 192 (multiple of 64)", sz)
	}
}

func TestRunIndexHashCollisionsTombstonesAndRecycling(t *testing.T) {
	// Single sprig + small capacity (16 slots) to guarantee heavy hash-chain
	// collisions and tombstone recycling.
	idx, err := NewRunIndex(16, 1, 60)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	rng := sim.NewRand(77)
	var ids []ulid.ULID
	for i := 0; i < 16; i++ {
		id := rng.NewULID(uint64(1_700_000_000_000 + i*1000))
		ids = append(ids, id)
		sp, bi := idx.lockSprig(id)
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("allocSlot %d: %v", i, err)
		}
		sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, uint64(i+1), 1, TierHot, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		sp.mu.Unlock()
	}

	if idx.LiveRuns() != 16 {
		t.Fatalf("LiveRuns = %d, want 16", idx.LiveRuns())
	}

	// All 16 live -> 17th insert must return ErrIndexFull.
	extraID := rng.NewULID(1_700_000_100_000)
	sp, _ := idx.lockSprig(extraID)
	if _, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false); err != ErrIndexFull {
		sp.mu.Unlock()
		t.Fatalf("allocSlot when full err = %v, want ErrIndexFull", err)
	}
	sp.mu.Unlock()

	// Delete half the runs -> TierTombstone with bumped Generation.
	for i := 0; i < 8; i++ {
		oldH, gen, wasLive := idx.Delete(ids[i], 1010)
		if !wasLive || oldH != SlabHandle(i+1) || gen != 2 {
			t.Fatalf("Delete(%d) = (%x, %d, %v), want (%x, 2, true)", i, oldH, gen, wasLive, i+1)
		}
		ent, ok := idx.Lookup(ids[i])
		if !ok || ent.TierState() != TierTombstone || ent.HotHandle() != 0 || ent.Generation != 2 {
			t.Fatalf("post-Delete Lookup(%d) = (%+v, %v)", i, ent, ok)
		}
	}
	if idx.LiveRuns() != 8 {
		t.Fatalf("LiveRuns after deleting 8 = %d, want 8", idx.LiveRuns())
	}

	// Advance past tombstone TTL (1010 + 60 = 1070) -> inserting 8 new runs reclaims tombstones cleanly.
	for i := 0; i < 8; i++ {
		nid := rng.NewULID(uint64(1_700_000_200_000 + i*1000))
		sp, bi := idx.lockSprig(nid)
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(1075, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("allocSlot after TTL %d: %v", i, err)
		}
		sp.insertNewLocked(bi, slot, makeRunIndexEntry(nid, uint64(100+i), 1, TierHot, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		sp.mu.Unlock()
	}
	if idx.LiveRuns() != 16 {
		t.Fatalf("LiveRuns after recycling = %d, want 16", idx.LiveRuns())
	}

	// Verify all surviving original runs (ids[8..15]) are still intact across chains.
	for i := 8; i < 16; i++ {
		ent, ok := idx.Lookup(ids[i])
		if !ok || !ent.IsLive() || ent.HotHandle() != uint64(i+1) {
			t.Fatalf("surviving run %d corrupted: %+v ok=%v", i, ent, ok)
		}
	}
}

func TestDeferredReclaimHookAndNoResurrection(t *testing.T) {
	clock := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(99)

	var (
		deferredRelease func()
		deferredGen     uint32
		hookCalls       atomic.Int32
	)
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(16<<20),
		WithPoisonOnFree(true),
		WithReclaimHook(func(_ ulid.ULID, gen uint32, release func()) {
			hookCalls.Add(1)
			deferredGen = gen
			deferredRelease = release
		}),

		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	id := rng.NewULID(uint64(clock.NowMS()))
	_, err = eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"test"}`)))
	if err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, err := engAppendItem(ctx, eng, id, "s1", []byte(`{"ok":true}`), 0); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}
	chunksBeforeDelete := eng.ResourceStats().AllocatedHotChunks
	if chunksBeforeDelete == 0 {
		t.Fatalf("expected live chunks before Delete")
	}

	// Delete transitions entry to Tombstone and invokes deferred reclaim hook.
	if err := engDelete(ctx, eng, id); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	if hookCalls.Load() != 1 || deferredRelease == nil || deferredGen < 2 {
		t.Fatalf("reclaim hook not invoked properly: calls=%d gen=%d", hookCalls.Load(), deferredGen)
	}
	if st := eng.ResourceStats(); st.LiveRuns != 0 || st.AllocatedHotChunks != chunksBeforeDelete {
		t.Fatalf("before deferred release: stats=%+v, want LiveRuns=0 AllocatedHotChunks=%d", st, chunksBeforeDelete)
	}

	// Late mutations against Tombstone MUST return ErrNotFound with ZERO allocations.
	if _, err := engAppendItem(ctx, eng, id, "late", []byte(`{"x":1}`), 0); !errors.Is(err, statestore.ErrNotFound) {
		t.Fatalf("late AppendItem err = %v, want ErrNotFound", err)
	}
	if err := eng.UpdateRecordMeta(ctx, id, testMetaPatch(0, time.Time{}, false, true)); !errors.Is(err, statestore.ErrNotFound) {
		t.Fatalf("late UpdateRecordMeta err = %v, want ErrNotFound", err)
	}
	if err := eng.IncrementMetaSize(ctx, id, 10); !errors.Is(err, statestore.ErrNotFound) {
		t.Fatalf("late IncrementMetaSize err = %v, want ErrNotFound", err)
	}
	if _, err := eng.SaveMailboxItem(ctx, id, record.MailboxAppendReq{ItemID: "m1", Mailbox: "i1", Value: []byte(`{}`)}); !errors.Is(err, statestore.ErrNotFound) {
		t.Fatalf("late SaveMailboxItem err = %v, want ErrNotFound", err)
	}
	if _, err := eng.RecordMailboxWait(ctx, id, record.MailboxWait{WaitID: "w1", Mailbox: "i1"}); !errors.Is(err, statestore.ErrNotFound) {
		t.Fatalf("late RecordMailboxWait err = %v, want ErrNotFound", err)
	}
	if eng.ResourceStats().AllocatedHotChunks != chunksBeforeDelete {
		t.Fatalf("late mutations allocated chunks: got %d, want %d", eng.ResourceStats().AllocatedHotChunks, chunksBeforeDelete)
	}

	// Now commit completes -> call deferred release (twice to verify idempotency).
	deferredRelease()
	deferredRelease()

	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation after deferred release: %v", err)
	}
}

func TestRunIndexSparseMetaPackedTombLinksAndFootprint(t *testing.T) {
	t.Run("sparse-tombMeta-lifecycle", func(t *testing.T) {
		idx, err := NewRunIndex(8, 1, 60)
		if err != nil {
			t.Fatalf("NewRunIndex: %v", err)
		}

		rng := sim.NewRand(123)
		id1 := rng.NewULID(1_700_000_000_000)
		id2 := rng.NewULID(1_700_000_001_000)

		insert := func(id ulid.ULID, handle uint64) uint32 {
			sp, bi, ok := idx.tryLockSprig(id)
			if !ok {
				t.Fatalf("tryLockSprig failed")
			}
			defer sp.mu.Unlock()
			slot, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
			if err != nil {
				t.Fatalf("allocSlotLocked: %v", err)
			}
			sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, handle, 1, TierHot, false))
			sp.liveCount.Store(sp.liveCount.Load() + 1)
			return slot
		}

		slot1 := insert(id1, 1)
		slot2 := insert(id2, 2)

		// Live slots should not allocate tombMeta.
		sp, _, ok := idx.tryLockSprig(id1)
		if !ok {
			t.Fatalf("tryLockSprig failed")
		}
		if sp.tombMeta != nil {
			sp.mu.Unlock()
			t.Fatalf("expected nil tombMeta while only live runs exist, got len=%d", len(sp.tombMeta))
		}
		if got := sp.tombMetaLocked(slot1); got != (tombSlotMeta{}) {
			sp.mu.Unlock()
			t.Fatalf("tombMetaLocked on empty map = %+v, want zero", got)
		}
		sp.mu.Unlock()

		// Delete both runs -> tombMeta lazily allocated and LastTouchSec populated.
		if _, _, wasLive := idx.Delete(id1, 1020); !wasLive {
			t.Fatalf("Delete(id1) returned wasLive=false")
		}
		if _, _, wasLive := idx.Delete(id2, 1010); !wasLive {
			t.Fatalf("Delete(id2) returned wasLive=false")
		}

		sp, _, ok = idx.tryLockSprig(id1)
		if !ok {
			t.Fatalf("tryLockSprig failed")
		}
		wantMeta1 := tombSlotMeta{
			LastTouchSec:      1005,
			ColdBlockVer:      7,
			DeleteLSN:         88,
			FirstUnflushedLSN: 42,
			LastMutLSN:        99,
			InFlightLSN:       101,
		}
		sp.setTombMetaLocked(slot1, wantMeta1)
		if got := sp.tombMetaLocked(slot1); got != wantMeta1 {
			sp.mu.Unlock()
			t.Fatalf("tombMetaLocked(slot1) = %+v, want %+v", got, wantMeta1)
		}
		if got := sp.tombLastTouchSecLocked(slot1); got != 1005 {
			sp.mu.Unlock()
			t.Fatalf("tombLastTouchSecLocked(slot1) = %d, want 1005", got)
		}

		// repositionTombstoneLocked moves slot1 ahead of slot2 (1005 < 1010) and preserves tombMeta.
		sp.repositionTombstoneLocked(slot1)
		if sp.tombHead != slot1 || sp.tombTail != slot2 {
			sp.mu.Unlock()
			t.Fatalf("after reposition: head=%d tail=%d, want head=%d tail=%d", sp.tombHead, sp.tombTail, slot1, slot2)
		}
		if got := sp.tombMetaLocked(slot1); got != wantMeta1 {
			sp.mu.Unlock()
			t.Fatalf("tombMeta not preserved across repositionTombstoneLocked: got %+v, want %+v", got, wantMeta1)
		}

		// Reclaiming expired tombstone via allocSlotLocked clears tombMeta.
		// At t=1066, slot1 (1005 + 60 = 1065) is expired, slot2 (1010 + 60 = 1070) is not.
		recycled, _, _, err := sp.allocSlotLockedWithOverdraft(1066, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("allocSlotLocked: %v", err)
		}
		if recycled != slot1 {
			sp.mu.Unlock()
			t.Fatalf("expected recycled slot %d, got %d", slot1, recycled)
		}
		if got := sp.tombMetaLocked(slot1); got != (tombSlotMeta{}) {
			sp.mu.Unlock()
			t.Fatalf("tombMeta not cleared on reclaim/allocSlotLocked: %+v", got)
		}
		if _, exists := sp.tombMeta[slot1]; exists {
			sp.mu.Unlock()
			t.Fatalf("slot1 key still present in sp.tombMeta after reclaim")
		}

		// pushFreeSlotLocked also clears tombMeta directly.
		sp.setTombMetaLocked(slot1, wantMeta1)
		sp.pushFreeSlotLocked(slot1)
		if _, exists := sp.tombMeta[slot1]; exists {
			sp.mu.Unlock()
			t.Fatalf("slot1 key still present in sp.tombMeta after pushFreeSlotLocked")
		}
		// Keep slot2's tombMeta populated to verify Close clears it.
		if _, exists := sp.tombMeta[slot2]; !exists {
			sp.mu.Unlock()
			t.Fatalf("expected slot2 in sp.tombMeta before Close")
		}
		sp.mu.Unlock()

		if err := idx.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if sp.tombMeta != nil {
			t.Fatalf("sp.tombMeta not nil after Close")
		}
	})

	t.Run("sparse-coldVer-override-lifecycle", func(t *testing.T) {
		idx, err := NewRunIndex(8, 1, 60)
		if err != nil {
			t.Fatalf("NewRunIndex: %v", err)
		}

		rng := sim.NewRand(124)
		id1 := rng.NewULID(1_700_000_000_000)
		id2 := rng.NewULID(1_700_000_001_000)

		sp, bi1, ok := idx.tryLockSprig(id1)
		if !ok {
			t.Fatalf("tryLockSprig failed")
		}
		slot1, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("allocSlotLocked: %v", err)
		}
		e1 := sp.insertNewLocked(bi1, slot1, makeRunIndexEntry(id1, 0x1234, 5, TierCold, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)

		// Setting coldBlockVer == Generation (or 0) must NOT allocate sp.coldVer or set ColdVerOverride bit.
		sp.setColdVerOverrideLocked(slot1, e1, 5)
		sp.setColdVerOverrideLocked(slot1, e1, 0)
		if sp.coldVer != nil || e1.HasColdVerOverride() || sp.coldVerOverrideLocked(slot1, e1) != 0 {
			sp.mu.Unlock()
			t.Fatalf("unexpected coldVer allocation when ver==Generation: map=%v flag=%v val=%d", sp.coldVer, e1.HasColdVerOverride(), sp.coldVerOverrideLocked(slot1, e1))
		}

		// Setting coldBlockVer != Generation allocates override and sets bit.
		sp.setColdVerOverrideLocked(slot1, e1, 3)
		if !e1.HasColdVerOverride() || sp.coldVerOverrideLocked(slot1, e1) != 3 {
			sp.mu.Unlock()
			t.Fatalf("expected coldVer override=3, flag=%v val=%d", e1.HasColdVerOverride(), sp.coldVerOverrideLocked(slot1, e1))
		}

		// Transitioning back to ver == Generation clears bit and deletes map key.
		sp.setColdVerOverrideLocked(slot1, e1, 5)
		if e1.HasColdVerOverride() || sp.coldVerOverrideLocked(slot1, e1) != 0 {
			sp.mu.Unlock()
			t.Fatalf("expected coldVer override cleared when ver==Generation")
		}
		if _, exists := sp.coldVer[slot1]; exists {
			sp.mu.Unlock()
			t.Fatalf("slot1 still present in sp.coldVer after clearing")
		}

		// Re-set override, then transition to Tombstone via markTombstoneLocked -> must clear coldVer.
		sp.setColdVerOverrideLocked(slot1, e1, 2)
		sp.markTombstoneLocked(slot1, 1005)
		if e1.HasColdVerOverride() {
			sp.mu.Unlock()
			t.Fatalf("ColdVerOverride bit not cleared on markTombstoneLocked")
		}
		if _, exists := sp.coldVer[slot1]; exists {
			sp.mu.Unlock()
			t.Fatalf("slot1 still present in sp.coldVer after markTombstoneLocked")
		}

		// Insert a second cold run with override and test pushFreeSlotLocked + Close cleanup.
		slot2, _, _, err := sp.allocSlotLockedWithOverdraft(1005, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("allocSlotLocked slot2: %v", err)
		}
		e2 := sp.insertNewLocked(0, slot2, makeRunIndexEntry(id2, 0x5678, 9, TierCold, false))
		sp.setColdVerOverrideLocked(slot2, e2, 4)
		sp.pushFreeSlotLocked(slot2)
		if _, exists := sp.coldVer[slot2]; exists {
			sp.mu.Unlock()
			t.Fatalf("slot2 still present in sp.coldVer after pushFreeSlotLocked")
		}

		// Leave an entry in sp.coldVer and verify Close clears sp.coldVer.
		sp.setColdVerOverrideLocked(slot2, e2, 11)
		sp.mu.Unlock()

		if err := idx.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if sp.coldVer != nil {
			t.Fatalf("sp.coldVer not nil after Close")
		}
	})

	t.Run("packed-tombstone-links-in-Loc", func(t *testing.T) {
		idx, err := NewRunIndex(8, 1, 60)
		if err != nil {
			t.Fatalf("NewRunIndex: %v", err)
		}
		defer func() { _ = idx.Close() }()

		rng := sim.NewRand(125)
		ids := make([]ulid.ULID, 5)
		slots := make([]uint32, 5)
		for i := range ids {
			ids[i] = rng.NewULID(uint64(1_700_000_000_000 + i*1000))
			sp, bi, ok := idx.tryLockSprig(ids[i])
			if !ok {
				t.Fatalf("tryLockSprig failed")
			}
			slot, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
			if err != nil {
				sp.mu.Unlock()
				t.Fatalf("allocSlotLocked: %v", err)
			}
			sp.insertNewLocked(bi, slot, makeRunIndexEntry(ids[i], uint64(i+100), 1, TierHot, false))
			sp.liveCount.Store(sp.liveCount.Load() + 1)
			slots[i] = slot
			sp.mu.Unlock()
		}

		// Delete 0..4 in FIFO order at t=100,110,120,130,140.
		for i := range ids {
			if _, _, wasLive := idx.Delete(ids[i], uint32(100+i*10)); !wasLive {
				t.Fatalf("Delete(%d) wasLive=false", i)
			}
		}

		sp, _, ok := idx.tryLockSprig(ids[0])
		if !ok {
			t.Fatalf("tryLockSprig failed")
		}
		defer sp.mu.Unlock()

		walkForward := func() []uint32 {
			var out []uint32
			cur := sp.tombHead
			for cur != NilSlot {
				out = append(out, cur)
				nextEnc := sp.entries[cur].tombNext()
				if nextEnc == 0 {
					break
				}
				cur = nextEnc - 1
			}
			return out
		}
		walkBackward := func() []uint32 {
			var out []uint32
			cur := sp.tombTail
			for cur != NilSlot {
				out = append(out, cur)
				prevEnc := sp.entries[cur].tombPrev()
				if prevEnc == 0 {
					break
				}
				cur = prevEnc - 1
			}
			return out
		}
		assertOrder := func(want []uint32) {
			t.Helper()
			fwd := walkForward()
			if len(fwd) != len(want) {
				t.Fatalf("forward list = %v, want %v", fwd, want)
			}
			for i := range want {
				if fwd[i] != want[i] {
					t.Fatalf("forward[%d] = %d, want %d (full=%v)", i, fwd[i], want[i], fwd)
				}
			}
			bwd := walkBackward()
			if len(bwd) != len(want) {
				t.Fatalf("backward list = %v, want %v", bwd, want)
			}
			for i := range want {
				if bwd[i] != want[len(want)-1-i] {
					t.Fatalf("backward[%d] = %d, want %d (full=%v)", i, bwd[i], want[len(want)-1-i], bwd)
				}
			}
			if int(sp.tombCount.Load()) != len(want) {
				t.Fatalf("tombCount = %d, want %d", sp.tombCount.Load(), len(want))
			}
		}

		assertOrder([]uint32{slots[0], slots[1], slots[2], slots[3], slots[4]})

		// Unlink middle (slots[2]): Loc must be zeroed and neighbors re-linked.
		if !sp.unlinkTombstoneLocked(slots[2]) {
			t.Fatalf("unlink middle returned false")
		}
		if sp.entries[slots[2]].Loc != 0 {
			t.Fatalf("Loc not zeroed after unlink middle: %#x", sp.entries[slots[2]].Loc)
		}
		assertOrder([]uint32{slots[0], slots[1], slots[3], slots[4]})

		// Unlink head (slots[0]): Loc zeroed, head advances to slots[1].
		if !sp.unlinkTombstoneLocked(slots[0]) {
			t.Fatalf("unlink head returned false")
		}
		if sp.entries[slots[0]].Loc != 0 {
			t.Fatalf("Loc not zeroed after unlink head: %#x", sp.entries[slots[0]].Loc)
		}
		assertOrder([]uint32{slots[1], slots[3], slots[4]})

		// Unlink tail (slots[4]): Loc zeroed, tail moves back to slots[3].
		if !sp.unlinkTombstoneLocked(slots[4]) {
			t.Fatalf("unlink tail returned false")
		}
		if sp.entries[slots[4]].Loc != 0 {
			t.Fatalf("Loc not zeroed after unlink tail: %#x", sp.entries[slots[4]].Loc)
		}
		assertOrder([]uint32{slots[1], slots[3]})

		// Reposition slots[3] (130 -> 105, before slots[1]=110) -> becomes new head.
		m3 := sp.tombMetaLocked(slots[3])
		m3.LastTouchSec = 105
		sp.setTombMetaLocked(slots[3], m3)
		sp.repositionTombstoneLocked(slots[3])
		assertOrder([]uint32{slots[3], slots[1]})

		// Reposition slots[2] (120) back into list -> becomes new tail.
		sp.repositionTombstoneLocked(slots[2])
		assertOrder([]uint32{slots[3], slots[1], slots[2]})

		// Reposition slots[0] (108) -> inserted in the middle between slots[3](105) and slots[1](110).
		m0 := sp.tombMetaLocked(slots[0])
		m0.LastTouchSec = 108
		sp.setTombMetaLocked(slots[0], m0)
		sp.repositionTombstoneLocked(slots[0])
		assertOrder([]uint32{slots[3], slots[0], slots[1], slots[2]})

		// Unlink all remaining -> head and tail become NilSlot, Loc zeroed.
		for _, s := range []uint32{slots[3], slots[0], slots[1], slots[2]} {
			if !sp.unlinkTombstoneLocked(s) {
				t.Fatalf("unlink %d returned false", s)
			}
			if sp.entries[s].Loc != 0 {
				t.Fatalf("Loc not zeroed for slot %d: %#x", s, sp.entries[s].Loc)
			}
		}
		if sp.tombHead != NilSlot || sp.tombTail != NilSlot || sp.tombCount.Load() != 0 {
			t.Fatalf("expected empty tombstone list, got head=%d tail=%d count=%d", sp.tombHead, sp.tombTail, sp.tombCount.Load())
		}
	})

	t.Run("default-footprint-estimate-matches-allocated", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			maxRuns    int
			numSprigs  int
			wantSprigs int
			maxBytes   int64
		}{
			{
				name:       "16K-auto",
				maxRuns:    16384,
				numSprigs:  0,
				wantSprigs: 4,
				maxBytes:   1 << 20, // ~0.63 MiB
			},
			{
				name:       "128K-auto",
				maxRuns:    DefaultMaxRuns,
				numSprigs:  0,
				wantSprigs: 32,
				maxBytes:   (5 << 20) + (512 << 10), // < 5.5 MiB (~5.01 MiB)
			},
			{
				name:       "128K-explicit-128-sprigs",
				maxRuns:    DefaultMaxRuns,
				numSprigs:  DefaultIndexSprigs,
				wantSprigs: DefaultIndexSprigs,
				maxBytes:   6 << 20, // ~5.33 MiB with 1.25x Lemire buckets
			},
			{
				name:       "1M-auto",
				maxRuns:    1_000_000,
				numSprigs:  0,
				wantSprigs: DefaultIndexSprigs,
				maxBytes:   42 << 20, // < 42 MiB (~37.36 MiB / ~39.2 MB)
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				est, err := EstimateRunIndexBytes(tc.maxRuns, tc.numSprigs)
				if err != nil {
					t.Fatalf("EstimateRunIndexBytes(%d, %d): %v", tc.maxRuns, tc.numSprigs, err)
				}
				idx, err := NewRunIndex(tc.maxRuns, tc.numSprigs, DefaultTombstoneTTLSec)
				if err != nil {
					t.Fatalf("NewRunIndex(%d, %d): %v", tc.maxRuns, tc.numSprigs, err)
				}
				defer func() { _ = idx.Close() }()

				st := idx.Stats()
				if st.NumSprigs != tc.wantSprigs {
					t.Fatalf("NumSprigs = %d, want %d", st.NumSprigs, tc.wantSprigs)
				}
				if st.AllocatedBytes != est {
					t.Fatalf("AllocatedBytes = %d, want EstimateRunIndexBytes = %d", st.AllocatedBytes, est)
				}
				if st.AllocatedBytes >= tc.maxBytes {
					t.Fatalf("AllocatedBytes = %d (%.2f MiB), want < %d (%.2f MiB)",
						st.AllocatedBytes, float64(st.AllocatedBytes)/(1<<20),
						tc.maxBytes, float64(tc.maxBytes)/(1<<20))
				}
			})
		}
	})
}

func TestRunIndexNextPow2AndConstructorOverflow(t *testing.T) {
	if got := nextPow2(0); got != 1 {
		t.Fatalf("nextPow2(0) = %d, want 1", got)
	}
	if got := nextPow2(1); got != 1 {
		t.Fatalf("nextPow2(1) = %d, want 1", got)
	}
	if got := nextPow2(3); got != 4 {
		t.Fatalf("nextPow2(3) = %d, want 4", got)
	}
	if got := nextPow2(128); got != 128 {
		t.Fatalf("nextPow2(128) = %d, want 128", got)
	}
	// Must return 0 without hanging on signed int overflow.
	if got := nextPow2(math.MaxInt); got != 0 {
		t.Fatalf("nextPow2(MaxInt) = %d, want 0", got)
	}
	if got := nextPow2((1 << 62) + 1); got != 0 {
		t.Fatalf("nextPow2((1<<62)+1) = %d, want 0", got)
	}
	if got := nextPow2(1 << 62); got != 1<<62 {
		t.Fatalf("nextPow2(1<<62) = %d, want %d", got, 1<<62)
	}

	if _, err := NewRunIndex(-1, 1, 60); err == nil {
		t.Fatalf("NewRunIndex(maxRuns=-1) expected error")
	}
	if _, err := NewRunIndex(16, -1, 60); err == nil {
		t.Fatalf("NewRunIndex(numSprigs=-1) expected error")
	}
	if _, err := NewRunIndex(math.MaxInt, 1, 60); err == nil {
		t.Fatalf("NewRunIndex(maxRuns=MaxInt) expected error")
	}
	if _, err := NewRunIndex(16, math.MaxInt, 60); err == nil {
		t.Fatalf("NewRunIndex(numSprigs=MaxInt) expected error")
	}
}

func TestRunIndexFIFOTombstoneAndCanReclaimHook(t *testing.T) {
	// Single sprig with 8 slots, TTL = 50s.
	idx, err := NewRunIndex(8, 1, 50)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}
	defer func() { _ = idx.Close() }()

	var allowReclaim atomic.Bool
	allowReclaim.Store(true)
	var pinnedRun ulid.ULID
	idx.CanReclaimTombstone = func(_ uint32, ent *RunIndexEntry) bool {
		if !allowReclaim.Load() {
			return false
		}
		if pinnedRun != (ulid.ULID{}) && ent.RunID == pinnedRun {
			return false
		}
		return true
	}

	rng := sim.NewRand(404)
	insert := func(id ulid.ULID, nowSec uint32) (uint32, error) {
		sp, bi, ok := idx.tryLockSprig(id)
		if !ok {
			return NilSlot, ErrIndexClosed
		}
		defer sp.mu.Unlock()
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(nowSec, idx.tombstoneTTLSec, false)
		if err != nil {
			return NilSlot, err
		}
		sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, 1, 1, TierHot, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		return slot, nil
	}

	ids := make([]ulid.ULID, 8)
	for i := range ids {
		ids[i] = rng.NewULID(uint64(1_700_000_000_000 + i*1000))
		if _, err := insert(ids[i], 100); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	// Delete ids[0] at t=100, ids[1] at t=120, ids[2] at t=140.
	idx.Delete(ids[0], 100)
	idx.Delete(ids[1], 120)
	idx.Delete(ids[2], 140)

	// Pin ids[0] (oldest tombstone) via CanReclaimTombstone; even past TTL (t=175),
	// ids[0] must NOT be reclaimed, while ids[1] (175-120 >= 50) IS reclaimed!
	pinnedRun = ids[0]
	nid1 := rng.NewULID(1_700_001_000_000)
	if _, err := insert(nid1, 175); err != nil {
		t.Fatalf("insert nid1 with pinned head: %v", err)
	}
	if ent, ok := idx.Lookup(ids[0]); !ok || ent.TierState() != TierTombstone {
		t.Fatalf("pinned expired tombstone ids[0] was wrongly reclaimed: %+v ok=%v", ent, ok)
	}
	if _, ok := idx.Lookup(ids[1]); ok {
		t.Fatalf("expired unpinned tombstone ids[1] should have been reclaimed")
	}
	if ent, ok := idx.Lookup(ids[2]); !ok || ent.TierState() != TierTombstone {
		t.Fatalf("within-TTL tombstone ids[2] should still be present: %+v ok=%v", ent, ok)
	}

	// block all reclamation, as an uncommitted DeleteLSN does, so the sprig is
	// full with 6 live runs and 2 pinned tombstones.  allocSlotLocked must
	// return ErrIndexFull and keep the pinned tombstones.
	allowReclaim.Store(false)
	nidBlocked := rng.NewULID(1_700_002_000_000)
	if _, err := insert(nidBlocked, 500); err != ErrIndexFull {
		t.Fatalf("insert when all tombstones blocked by CanReclaimTombstone: err = %v, want ErrIndexFull", err)
	}

	// Unblock reclamation and unpin ids[0]: within-TTL/expired tombstones become reclaimable again.
	pinnedRun = ulid.ULID{}
	allowReclaim.Store(true)

	// Test Migrate-style unlinkTombstoneLocked on ids[2]: transitions tombstone back to live cleanly.
	sp, bi, ok := idx.tryLockSprig(ids[2])
	if !ok {
		t.Fatalf("tryLockSprig(ids[2]) failed")
	}
	slot2, ent2, found := sp.findLocked(bi, ids[2])
	if !found || ent2.TierState() != TierTombstone {
		sp.mu.Unlock()
		t.Fatalf("expected ids[2] tombstone before unlink")
	}
	if !sp.unlinkTombstoneLocked(slot2) {
		sp.mu.Unlock()
		t.Fatalf("unlinkTombstoneLocked(slot2) returned false")
	}
	sp.clearTombMetaLocked(slot2)
	ent2.SetTierState(TierHot)
	ent2.SetHotHandle(99)
	sp.liveCount.Store(sp.liveCount.Load() + 1)
	sp.mu.Unlock()

	// Only ids[0] remains as a tombstone -> inserting 1 new run reclaims ids[0].
	nid2 := rng.NewULID(1_700_003_000_000)
	if _, err := insert(nid2, 500); err != nil {
		t.Fatalf("insert nid2 after unpinning: %v", err)
	}
	if _, ok := idx.Lookup(ids[0]); ok {
		t.Fatalf("ids[0] should have been reclaimed")
	}
	if ent, ok := idx.Lookup(ids[2]); !ok || !ent.IsLive() || ent.HotHandle() != 99 {
		t.Fatalf("unlinked live ids[2] corrupted: %+v ok=%v", ent, ok)
	}
	if idx.LiveRuns() != 8 {
		t.Fatalf("LiveRuns = %d, want 8", idx.LiveRuns())
	}

	// Verify bounded last-resort eviction of within-TTL tombstone ONLY when completely full.
	idx.Delete(ids[3], 500)
	idx.Delete(ids[4], 505)
	// Within TTL (t=510, ttl=50): sprig is full (6 live + 2 within-TTL tombstones),
	// so last-resort eviction reclaims the oldest tombstone (ids[3]) first!
	nid3 := rng.NewULID(1_700_004_000_000)
	if _, err := insert(nid3, 510); err != nil {
		t.Fatalf("last-resort eviction insert failed: %v", err)
	}
	if _, ok := idx.Lookup(ids[3]); ok {
		t.Fatalf("oldest within-TTL tombstone ids[3] should have been evicted first")
	}
}

func TestRunIndexConcurrentCloseLifecycleSafety(t *testing.T) {
	idx, err := NewRunIndex(256, 8, 60)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}

	rng := sim.NewRand(555)
	ids := make([]ulid.ULID, 64)
	for i := range ids {
		ids[i] = rng.NewULID(uint64(1_700_000_000_000 + i*100))
		sp, bi, ok := idx.tryLockSprig(ids[i])
		if !ok {
			t.Fatalf("setup tryLockSprig failed")
		}
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("setup allocSlotLocked: %v", err)
		}
		sp.insertNewLocked(bi, slot, makeRunIndexEntry(ids[i], uint64(i+1), 1, TierHot, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		sp.mu.Unlock()
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				id := ids[(worker*7+i)%len(ids)]
				_, _ = idx.Lookup(id)
				_ = idx.Stats()
				if sp, _, ok := idx.tryLockSprig(id); ok {
					_ = sp.tombMetaLocked(0)
					sp.mu.Unlock()
				}
				if i%5 == 0 {
					idx.Delete(id, 1010)
				}
			}
		}(w)
	}

	var closeWg sync.WaitGroup
	for i := 0; i < 3; i++ {
		closeWg.Add(1)
		go func() {
			defer closeWg.Done()
			_ = idx.Close()
		}()
	}
	closeWg.Wait()
	stop.Store(true)
	wg.Wait()

	if _, ok := idx.Lookup(ids[0]); ok {
		t.Fatalf("Lookup after Close must return false")
	}
	if _, _, ok := idx.tryLockSprig(ids[0]); ok {
		t.Fatalf("tryLockSprig after Close must return false")
	}
	if _, _, ok := idx.tryRLockSprig(ids[0]); ok {
		t.Fatalf("tryRLockSprig after Close must return false")
	}
}

func TestRunIndexFullMaxRunsCapacity(t *testing.T) {
	const (
		maxRuns   = 16384
		numSprigs = 128
	)
	idx, err := NewRunIndex(maxRuns, numSprigs, 60)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	rng := sim.NewRand(2026)
	ids := make([]ulid.ULID, maxRuns)
	for i := 0; i < maxRuns; i++ {
		id := rng.NewULID(uint64(1_700_000_000_000 + i))
		ids[i] = id
		sp, bi, ok := idx.tryLockSprig(id)
		if !ok {
			t.Fatalf("tryLockSprig(%d) returned false", i)
		}
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("insert %d/%d hit unexpected error (hash skew headroom insufficient): %v", i, maxRuns, err)
		}
		sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, uint64(i+1), 1, TierHot, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		sp.mu.Unlock()
	}

	if got := idx.LiveRuns(); got != maxRuns {
		t.Fatalf("LiveRuns = %d, want %d", got, maxRuns)
	}

	// Spot-check lookups across the entire table.
	for i := 0; i < maxRuns; i += 37 {
		ent, ok := idx.Lookup(ids[i])
		if !ok || !ent.IsLive() || ent.HotHandle() != uint64(i+1) {
			t.Fatalf("Lookup(%d) = (%+v, %v), want live handle %d", i, ent, ok, i+1)
		}
	}
}

func TestRunIndexPinnedHeadScanTombCountAndGenWrap(t *testing.T) {
	t.Run("scan-past-pinned-head-entries", func(t *testing.T) {
		// Single sprig with 32 slots, TTL = 50s.
		idx, err := NewRunIndex(32, 1, 50)
		if err != nil {
			t.Fatalf("NewRunIndex: %v", err)
		}
		defer func() { _ = idx.Close() }()

		pinned := make(map[ulid.ULID]bool)
		idx.CanReclaimTombstone = func(_ uint32, ent *RunIndexEntry) bool {
			return !pinned[ent.RunID]
		}

		rng := sim.NewRand(777)
		insert := func(id ulid.ULID, nowSec uint32) error {
			sp, bi, ok := idx.tryLockSprig(id)
			if !ok {
				return ErrIndexClosed
			}
			defer sp.mu.Unlock()
			slot, _, _, err := sp.allocSlotLockedWithOverdraft(nowSec, idx.tombstoneTTLSec, false)
			if err != nil {
				return err
			}
			sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, 1, 1, TierHot, false))
			sp.liveCount.Store(sp.liveCount.Load() + 1)
			return nil
		}

		ids := make([]ulid.ULID, 32)
		for i := range ids {
			ids[i] = rng.NewULID(uint64(1_700_000_000_000 + i*1000))
			if err := insert(ids[i], 100); err != nil {
				t.Fatalf("insert %d: %v", i, err)
			}
		}

		// Delete 16 runs and pin ALL 16 at the head of the FIFO tombstone list
		// (> maxTombReclaimPerAlloc = 8), then delete 4 unpinned runs behind them.
		for i := 0; i < 16; i++ {
			pinned[ids[i]] = true
			idx.Delete(ids[i], 100)
		}
		for i := 16; i < 20; i++ {
			idx.Delete(ids[i], 110)
		}

		// At t=200 (all 20 expired), inserting 4 new runs must scan past all 16
		// pinned head tombstones (within maxTombScan=64) and reclaim ids[16..19].
		for i := 0; i < 4; i++ {
			nid := rng.NewULID(uint64(1_700_005_000_000 + i*1000))
			if err := insert(nid, 200); err != nil {
				t.Fatalf("insert past 16 pinned head tombstones #%d: %v", i, err)
			}
		}
		for i := 0; i < 16; i++ {
			if ent, ok := idx.Lookup(ids[i]); !ok || ent.TierState() != TierTombstone {
				t.Fatalf("pinned tombstone ids[%d] was wrongly reclaimed: %+v ok=%v", i, ent, ok)
			}
		}
		for i := 16; i < 20; i++ {
			if _, ok := idx.Lookup(ids[i]); ok {
				t.Fatalf("unpinned expired tombstone ids[%d] should have been reclaimed", i)
			}
		}
		if got := idx.LiveRuns(); got != 16 {
			t.Fatalf("LiveRuns = %d, want 16", got)
		}
	})

	t.Run("stale-non-tombstone-decrements-tombCount", func(t *testing.T) {
		idx, err := NewRunIndex(8, 1, 50)
		if err != nil {
			t.Fatalf("NewRunIndex: %v", err)
		}
		defer func() { _ = idx.Close() }()

		rng := sim.NewRand(888)
		ids := make([]ulid.ULID, 4)
		for i := range ids {
			ids[i] = rng.NewULID(uint64(1_700_000_000_000 + i*1000))
			sp, bi, ok := idx.tryLockSprig(ids[i])
			if !ok {
				t.Fatalf("tryLockSprig failed")
			}
			slot, _, _, err := sp.allocSlotLockedWithOverdraft(100, idx.tombstoneTTLSec, false)
			if err != nil {
				sp.mu.Unlock()
				t.Fatalf("allocSlotLocked: %v", err)
			}
			sp.insertNewLocked(bi, slot, makeRunIndexEntry(ids[i], 1, 1, TierHot, false))
			sp.liveCount.Store(sp.liveCount.Load() + 1)
			sp.mu.Unlock()
		}

		idx.Delete(ids[0], 100)
		idx.Delete(ids[1], 105)

		sp, _, ok := idx.tryLockSprig(ids[0])
		if !ok {
			t.Fatalf("tryLockSprig failed")
		}
		if sp.tombCount.Load() != 2 {
			sp.mu.Unlock()
			t.Fatalf("tombCount before stale overwrite = %d, want 2", sp.tombCount.Load())
		}

		// Simulate stale non-tombstone link at head; reclaimExpiredLocked must
		// unlink it AND decrement sp.tombCount.
		head0 := sp.tombHead
		sp.entries[head0].SetTierState(TierHot)
		sp.reclaimExpiredLocked(120, idx.tombstoneTTLSec, maxTombReclaimPerAlloc, false)
		if sp.tombCount.Load() != 1 {
			sp.mu.Unlock()
			t.Fatalf("tombCount after reclaimExpiredLocked stale cleanup = %d, want 1", sp.tombCount.Load())
		}

		// Simulate stale non-tombstone link on the second entry; evictWithinTTLLocked
		// must unlink it AND decrement sp.tombCount to 0.
		head1 := sp.tombHead
		sp.entries[head1].SetTierState(TierHot)
		sp.evictWithinTTLLocked(maxTombForceEvict, false)
		if sp.tombCount.Load() != 0 || sp.tombHead != NilSlot {
			sp.mu.Unlock()
			t.Fatalf("after evictWithinTTLLocked stale cleanup: tombCount=%d tombHead=%d, want 0 and NilSlot", sp.tombCount.Load(), sp.tombHead)
		}
		sp.mu.Unlock()
	})

	t.Run("generation-wrap-skips-zero", func(t *testing.T) {
		idx, err := NewRunIndex(8, 1, 50)
		if err != nil {
			t.Fatalf("NewRunIndex: %v", err)
		}
		defer func() { _ = idx.Close() }()

		rng := sim.NewRand(999)
		id := rng.NewULID(1_700_000_000_000)
		sp, bi, ok := idx.tryLockSprig(id)
		if !ok {
			t.Fatalf("tryLockSprig failed")
		}
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(100, idx.tombstoneTTLSec, false)
		if err != nil {
			sp.mu.Unlock()
			t.Fatalf("allocSlotLocked: %v", err)
		}
		sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, 7, math.MaxUint32, TierHot, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		sp.mu.Unlock()

		oldH, gen, wasLive := idx.Delete(id, 105)
		if !wasLive || oldH != 7 || gen != 1 {
			t.Fatalf("Delete on MaxUint32 gen = (%x, %d, %v), want (7, 1, true)", oldH, gen, wasLive)
		}
		ent, ok := idx.Lookup(id)
		if !ok || ent.TierState() != TierTombstone || ent.Generation != 1 {
			t.Fatalf("Lookup after gen wrap = (%+v, %v), want Tombstone with Generation=1", ent, ok)
		}
	})
}

func TestRunIndexReclaimsExpiredBehindMoreThan64PinnedTombstones(t *testing.T) {
	// Single sprig with 80 slots, TTL = 50s.
	const (
		totalSlots  = 80
		pinnedCount = 70 // > maxTombScan (64)
	)
	idx, err := NewRunIndex(totalSlots, 1, 50)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}
	defer func() { _ = idx.Close() }()

	pinned := make(map[ulid.ULID]bool, pinnedCount)
	idx.CanReclaimTombstone = func(_ uint32, ent *RunIndexEntry) bool {
		return !pinned[ent.RunID]
	}

	rng := sim.NewRand(20261201)
	insert := func(id ulid.ULID, nowSec uint32) error {
		sp, bi, ok := idx.tryLockSprig(id)
		if !ok {
			return ErrIndexClosed
		}
		defer sp.mu.Unlock()
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(nowSec, idx.tombstoneTTLSec, false)
		if err != nil {
			return err
		}
		sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, 1, 1, TierHot, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		return nil
	}

	ids := make([]ulid.ULID, totalSlots)
	for i := range ids {
		ids[i] = rng.NewULID(uint64(1_700_000_000_000 + i*1000))
		if err := insert(ids[i], 100); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	// Place 70 pinned tombstones at FIFO head (> maxTombScan = 64), followed by
	// 1 unpinned tombstone behind them (slot 70), leaving 9 runs live so the
	// sprig is completely full (freeHead == NilSlot && bumpSlot == totalSlots).
	for i := 0; i < pinnedCount; i++ {
		pinned[ids[i]] = true
		idx.Delete(ids[i], 100)
	}
	unpinnedID := ids[pinnedCount]
	idx.Delete(unpinnedID, 110)

	// At t=200 (all 71 tombstones expired), a new Insert on the full sprig must
	// perform a full scan past all 70 pinned tombstones and reclaim unpinnedID.
	newID := rng.NewULID(1_700_010_000_000)
	if err := insert(newID, 200); err != nil {
		t.Fatalf("insert behind %d pinned tombstones failed: %v", pinnedCount, err)
	}

	// Verify unpinnedID was reclaimed, newID is live, and all 70 pinned tombstones remain intact.
	if _, ok := idx.Lookup(unpinnedID); ok {
		t.Fatalf("expired unpinned tombstone behind %d pinned entries was not reclaimed", pinnedCount)
	}
	if ent, ok := idx.Lookup(newID); !ok || !ent.IsLive() {
		t.Fatalf("newly inserted run missing or not live: %+v ok=%v", ent, ok)
	}
	for i := 0; i < pinnedCount; i++ {
		if ent, ok := idx.Lookup(ids[i]); !ok || ent.TierState() != TierTombstone {
			t.Fatalf("pinned tombstone ids[%d] was wrongly reclaimed: %+v ok=%v", i, ent, ok)
		}
	}

	// With zero remaining unpinned tombstones and 10 live runs + 70 pinned tombstones,
	// the next insert must return ErrIndexFull rather than evicting any pinned tombstone.
	overflowID := rng.NewULID(1_700_011_000_000)
	if err := insert(overflowID, 300); err != ErrIndexFull {
		t.Fatalf("insert when only pinned tombstones remain err = %v, want ErrIndexFull", err)
	}
}

func TestRunIndexPreFaultLifecycle(t *testing.T) {
	idx, err := NewRunIndex(256, 8, 60)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}

	rng := sim.NewRand(20261202)
	id := rng.NewULID(1_700_000_000_000)
	sp, bi, ok := idx.tryLockSprig(id)
	if !ok {
		t.Fatalf("tryLockSprig failed")
	}
	slot, _, _, err := sp.allocSlotLockedWithOverdraft(1000, idx.tombstoneTTLSec, false)
	if err != nil {
		sp.mu.Unlock()
		t.Fatalf("allocSlotLocked: %v", err)
	}
	sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, 42, 3, TierHot, false))
	sp.liveCount.Store(sp.liveCount.Load() + 1)
	sp.mu.Unlock()

	// PreFault on a live RunIndex must succeed and preserve existing entry.
	idx.PreFault()

	ent, ok := idx.Lookup(id)
	if !ok || ent.HotHandle() != 42 || ent.Generation != 3 || !ent.IsLive() {
		t.Fatalf("entry corrupted after PreFault: (%+v, %v)", ent, ok)
	}

	// Concurrent PreFault + Close must be race-free.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		idx.PreFault()
	}()
	go func() {
		defer wg.Done()
		if err := idx.Close(); err != nil {
			t.Errorf("idx.Close: %v", err)
		}
	}()
	wg.Wait()

	// Post-close PreFault must be a safe no-op.
	idx.PreFault()
}

func TestRunIndexStatsAndEarlyTombEvictions(t *testing.T) {
	// Single sprig with exact capacity of 8 slots, TTL = 300s.
	const capSlots = 8
	estBytes, err := EstimateRunIndexBytes(capSlots, 1)
	if err != nil {
		t.Fatalf("EstimateRunIndexBytes: %v", err)
	}
	idx, err := NewRunIndex(capSlots, 1, 300)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}

	st := idx.Stats()
	if st.LiveRuns != 0 || st.Tombstones != 0 || st.Capacity != capSlots || st.NumSprigs != 1 || st.MaxSprigCapacity != capSlots || st.MaxSprigUsed != 0 || st.MaxSprigFillRatio != 0 || st.EarlyTombEvictions != 0 {
		t.Fatalf("initial Stats = %+v, unexpected", st)
	}
	if st.AllocatedBytes != estBytes || st.AllocatedBytes <= 0 {
		t.Fatalf("AllocatedBytes = %d, want exact EstimateRunIndexBytes %d (> 0)", st.AllocatedBytes, estBytes)
	}

	rng := sim.NewRand(20261205)
	insert := func(id ulid.ULID, nowSec uint32) error {
		sp, bi, ok := idx.tryLockSprig(id)
		if !ok {
			return ErrIndexClosed
		}
		defer sp.mu.Unlock()
		slot, _, _, err := sp.allocSlotLockedWithOverdraft(nowSec, idx.tombstoneTTLSec, false)
		if err != nil {
			return err
		}
		sp.insertNewLocked(bi, slot, makeRunIndexEntry(id, 1, 1, TierHot, false))
		sp.liveCount.Store(sp.liveCount.Load() + 1)
		return nil
	}

	ids := make([]ulid.ULID, capSlots)
	for i := range ids {
		ids[i] = rng.NewULID(uint64(1_700_000_000_000 + i*1000))
		if err := insert(ids[i], 100); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}

	st = idx.Stats()
	if st.LiveRuns != capSlots || st.Tombstones != 0 || st.MaxSprigUsed != capSlots || st.MaxSprigFillRatio != 1.0 {
		t.Fatalf("full-live Stats = %+v", st)
	}

	// Delete 3 runs within TTL -> 5 live + 3 tombstones, still 100% sprig fill.
	for i := 0; i < 3; i++ {
		idx.Delete(ids[i], 110+uint32(i))
	}
	st = idx.Stats()
	if st.LiveRuns != 5 || st.Tombstones != 3 || st.MaxSprigUsed != 8 || st.MaxSprigFillRatio != 1.0 || st.EarlyTombEvictions != 0 {
		t.Fatalf("after 3 deletes Stats = %+v", st)
	}

	// Inserting a new run at t=120 (< TTL) must trigger early within-TTL
	// tombstone eviction of all 3 reclaimable tombstones (maxTombForceEvict=8).
	extraID := rng.NewULID(1_700_001_000_000)
	if err := insert(extraID, 120); err != nil {
		t.Fatalf("insert triggering early eviction: %v", err)
	}
	st = idx.Stats()
	if st.LiveRuns != 6 || st.Tombstones != 0 || st.MaxSprigUsed != 6 || st.MaxSprigFillRatio != 0.75 || st.EarlyTombEvictions != 3 {
		t.Fatalf("after early eviction Stats = %+v, want Live=6 Tomb=0 Used=6 Ratio=0.75 EarlyEvict=3", st)
	}

	// Closing must zero Stats() cleanly without racing.
	if err := idx.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if closedStats := idx.Stats(); closedStats != (RunIndexStats{}) {
		t.Fatalf("post-close Stats = %+v, want zero", closedStats)
	}
}

func TestEngineIndexStatsAndMaintenanceReleaseIdleSlabs(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	rng := sim.NewRand(20261206)

	// 8 slabs (32 MiB) so keepFree = max(8/4, 4) = 4, leaving 4 idle slabs eligible for release.
	eng, err := New(
		WithClock(clk),
		WithArenaBytes(8*SlabSize),
		WithMaxRuns(64),
		WithNumSprigs(4),
		WithKeyTTL(time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id1 := rng.NewULID(uint64(clk.NowMS()))
	id2 := rng.NewULID(uint64(clk.NowMS()) + 1)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id1, "k1")); err != nil {
		t.Fatalf("CreateRecord id1: %v", err)
	}
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id2, "k2")); err != nil {
		t.Fatalf("CreateRecord id2: %v", err)
	}
	if err := engDelete(ctx, eng, id2); err != nil {
		t.Fatalf("Delete id2: %v", err)
	}

	ist := eng.IndexStats()
	if ist.LiveRuns != 1 || ist.Tombstones != 1 || ist.NumSprigs != 4 || ist.Capacity < 64 || ist.AllocatedBytes <= 0 {
		t.Fatalf("Engine.IndexStats = %+v", ist)
	}
	if ist.MaxSprigFillRatio <= 0 || ist.MaxSprigFillRatio > 1 {
		t.Fatalf("MaxSprigFillRatio = %v, want in (0, 1]", ist.MaxSprigFillRatio)
	}

	// Delete id1 so all slabs become free, then verify runMaintenanceOnce releases
	// excess idle slabs both when unfenced and when fenced (follower mode).
	if err := engDelete(ctx, eng, id1); err != nil {
		t.Fatalf("Delete id1: %v", err)
	}
	if _, _, _, err := eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	eng.runMaintenanceOnce()
	ss := eng.SlabStats()
	if ss.ReleasedSlabs == 0 {
		t.Fatalf("expected fenced runMaintenanceOnce to release excess idle slabs (TotalSlabs=%d FreeSlabs=%d ReleasedSlabs=%d)",
			ss.TotalSlabs, ss.FreeSlabs, ss.ReleasedSlabs)
	}
}

func TestRunIndexAutoScaleNumSprigs(t *testing.T) {
	cases := []struct {
		maxRuns    int
		wantSprigs int
	}{
		{maxRuns: 1, wantSprigs: 1},
		{maxRuns: 100, wantSprigs: 1},
		{maxRuns: 4096, wantSprigs: 1},
		{maxRuns: 4097, wantSprigs: 2},
		{maxRuns: 8192, wantSprigs: 2},
		{maxRuns: 8193, wantSprigs: 4},
		{maxRuns: 16384, wantSprigs: 4},
		{maxRuns: DefaultMaxRuns, wantSprigs: 32},
		{maxRuns: 524288, wantSprigs: 128},
		{maxRuns: 1_000_000, wantSprigs: 128},
	}

	for _, tc := range cases {
		if got := defaultNumSprigsFor(tc.maxRuns); got != tc.wantSprigs {
			t.Errorf("defaultNumSprigsFor(%d) = %d, want %d", tc.maxRuns, got, tc.wantSprigs)
		}
		layout, err := computeRunIndexLayout(tc.maxRuns, 0)
		if err != nil {
			t.Fatalf("computeRunIndexLayout(%d, 0): %v", tc.maxRuns, err)
		}
		if layout.numSprigs != tc.wantSprigs {
			t.Errorf("computeRunIndexLayout(%d, 0).numSprigs = %d, want %d", tc.maxRuns, layout.numSprigs, tc.wantSprigs)
		}
	}

	// Explicit numSprigs > 0 must still be honored (rounded up to power of 2).
	for _, tc := range []struct {
		maxRuns    int
		explicit   int
		wantSprigs int
	}{
		{maxRuns: 4096, explicit: 8, wantSprigs: 8},
		{maxRuns: 4096, explicit: 3, wantSprigs: 4},
		{maxRuns: DefaultMaxRuns, explicit: 1, wantSprigs: 1},
		{maxRuns: DefaultMaxRuns, explicit: DefaultIndexSprigs, wantSprigs: DefaultIndexSprigs},
	} {
		layout, err := computeRunIndexLayout(tc.maxRuns, tc.explicit)
		if err != nil {
			t.Fatalf("computeRunIndexLayout(%d, %d): %v", tc.maxRuns, tc.explicit, err)
		}
		if layout.numSprigs != tc.wantSprigs {
			t.Errorf("computeRunIndexLayout(%d, %d).numSprigs = %d, want %d", tc.maxRuns, tc.explicit, layout.numSprigs, tc.wantSprigs)
		}
	}

	// Verify ResolveRunSizing and Engine default to numSprigs == 0 (auto-scaled).
	maxRuns, numSprigs, _ := ResolveRunSizing(WithMaxRuns(16384))
	if maxRuns != 16384 || numSprigs != 0 {
		t.Fatalf("ResolveRunSizing(WithMaxRuns(16384)) = (%d, %d), want (16384, 0)", maxRuns, numSprigs)
	}
	est16K, err := EstimateRunIndexBytes(maxRuns, numSprigs)
	if err != nil {
		t.Fatalf("EstimateRunIndexBytes: %v", err)
	}
	eng, err := New(
		WithArenaBytes(4<<20),
		WithMaxRuns(16384),
		WithKeyTTL(time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()
	ist := eng.IndexStats()
	if ist.NumSprigs != 4 || ist.AllocatedBytes != est16K {
		t.Fatalf("Engine(WithMaxRuns(16384)) IndexStats = (NumSprigs=%d, AllocatedBytes=%d), want (4, %d)",
			ist.NumSprigs, ist.AllocatedBytes, est16K)
	}
}

func TestRunIndexLemireNonPowerOfTwoBucketsAndUnlink(t *testing.T) {
	// Single sprig with 200 slots -> 250 buckets (not a power of 2).
	const capSlots = 200
	idx, err := NewRunIndex(capSlots, 1, 30)
	if err != nil {
		t.Fatalf("NewRunIndex: %v", err)
	}
	defer func() { _ = idx.Close() }()

	spPtr := idx.sprigs.Load()
	sp := &(*spPtr)[0]
	if sp.numBuckets != 250 {
		t.Fatalf("numBuckets = %d, want 250 (1.25x of 200)", sp.numBuckets)
	}
	if sp.numBuckets&(sp.numBuckets-1) == 0 {
		t.Fatalf("expected non-power-of-2 numBuckets, got %d", sp.numBuckets)
	}

	rng := sim.NewRand(20261207)
	ids := make([]ulid.ULID, capSlots)
	bucketCounts := make([]int, sp.numBuckets)

	for i := 0; i < capSlots; i++ {
		id := rng.NewULID(uint64(1_700_000_000_000 + i*100))
		ids[i] = id
		s, bi, ok := idx.tryLockSprig(id)
		if !ok {
			t.Fatalf("tryLockSprig(%d) failed", i)
		}
		if bi >= s.numBuckets {
			s.mu.Unlock()
			t.Fatalf("bucketIndex %d out of range [0, %d)", bi, s.numBuckets)
		}
		bucketCounts[bi]++
		slot, _, _, err := s.allocSlotLockedWithOverdraft(100, idx.tombstoneTTLSec, false)
		if err != nil {
			s.mu.Unlock()
			t.Fatalf("allocSlotLockedWithOverdraft(%d): %v", i, err)
		}
		s.insertNewLocked(bi, slot, makeRunIndexEntry(id, uint64(i+1), 1, TierHot, false))
		s.liveCount.Store(s.liveCount.Load() + 1)
		s.mu.Unlock()
	}

	// Verify reasonable distribution across non-pow2 buckets and that collisions
	// actually occur (so chain traversal and unlinkHashLocked are exercised).
	nonEmpty := 0
	withCollisions := 0
	for _, c := range bucketCounts {
		if c > 0 {
			nonEmpty++
		}
		if c >= 2 {
			withCollisions++
		}
	}
	if nonEmpty < 100 {
		t.Fatalf("poor Lemire bucket distribution: only %d/%d buckets populated for %d keys", nonEmpty, sp.numBuckets, capSlots)
	}
	if withCollisions == 0 {
		t.Fatalf("expected at least some hash collisions in %d keys across %d buckets", capSlots, sp.numBuckets)
	}

	// Every inserted key must be found with exact handle.
	for i, id := range ids {
		ent, ok := idx.Lookup(id)
		if !ok || !ent.IsLive() || ent.HotHandle() != uint64(i+1) {
			t.Fatalf("Lookup(%d) = (%+v, %v), want live handle %d", i, ent, ok, i+1)
		}
	}

	// Delete all keys -> tombstones, then reclaim all via new inserts after TTL
	// to exercise unlinkHashLocked across head, middle, and tail of every chain.
	for i, id := range ids {
		oldH, gen, wasLive := idx.Delete(id, 100+uint32(i%10))
		if !wasLive || oldH != SlabHandle(i+1) || gen != 2 {
			t.Fatalf("Delete(%d) = (%d, %d, %v), want (%d, 2, true)", i, oldH, gen, wasLive, i+1)
		}
	}

	newIDs := make([]ulid.ULID, capSlots)
	for i := 0; i < capSlots; i++ {
		nid := rng.NewULID(uint64(1_700_010_000_000 + i*100))
		newIDs[i] = nid
		s, bi, ok := idx.tryLockSprig(nid)
		if !ok {
			t.Fatalf("tryLockSprig(new %d) failed", i)
		}
		slot, _, _, err := s.allocSlotLockedWithOverdraft(500, idx.tombstoneTTLSec, false)
		if err != nil {
			s.mu.Unlock()
			t.Fatalf("allocSlotLockedWithOverdraft(new %d): %v", i, err)
		}
		s.insertNewLocked(bi, slot, makeRunIndexEntry(nid, uint64(1000+i), 1, TierHot, false))
		s.liveCount.Store(s.liveCount.Load() + 1)
		s.mu.Unlock()
	}

	// All original keys must be cleanly unlinked and gone; all new keys must be found.
	for i, id := range ids {
		if ent, ok := idx.Lookup(id); ok {
			t.Fatalf("old key %d still present after unlink/reclaim: %+v", i, ent)
		}
	}
	for i, nid := range newIDs {
		ent, ok := idx.Lookup(nid)
		if !ok || !ent.IsLive() || ent.HotHandle() != uint64(1000+i) {
			t.Fatalf("Lookup(new %d) = (%+v, %v), want live handle %d", i, ent, ok, 1000+i)
		}
	}

	// Delete and explicitly unlink all new keys, then verify every bucket head is 0.
	for _, nid := range newIDs {
		idx.Delete(nid, 600)
	}
	sp.mu.Lock()
	reclaimed := sp.reclaimExpiredLocked(700, idx.tombstoneTTLSec, capSlots, true)
	if reclaimed != capSlots {
		sp.mu.Unlock()
		t.Fatalf("reclaimExpiredLocked = %d, want %d", reclaimed, capSlots)
	}
	for bi, head := range sp.buckets {
		if head != 0 {
			sp.mu.Unlock()
			t.Fatalf("bucket[%d] = %d after reclaiming all entries, want 0", bi, head)
		}
	}
	sp.mu.Unlock()
}
