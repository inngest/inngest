package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// ============================================================================
// 2. Replicated scopePriority + PriorityHint + PauseScope / UnpauseScope
// ============================================================================

func TestScopePriority_HierarchyPrecedenceDedupAndPause(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, obs := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptrA := makeScopedPtr(1, 2, 3, 4, 1, 100)
	ptrB := makeScopedPtr(1, 2, 3, 5, 1, 200) // same L1/L2/L3, different L4

	// Default priority = 100.
	if p := tbl.ResolvePriority(ptrA); p != queue.DefaultScopePriority {
		t.Fatalf("default priority = %d, want %d", p, queue.DefaultScopePriority)
	}

	// Hierarchy: Pointer > L4 > L3 > L2 > L1 > Default.
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{Level: queue.ScopeLevelL1, ScopeID: makeScopeID(1), Priority: 110, Explicit: true}); err != nil {
		t.Fatalf("set L1: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 110 {
		t.Fatalf("L1 priority = %d, want 110", p)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{Level: queue.ScopeLevelL2, ScopeID: makeScopeID(2), Priority: 120, Explicit: true}); err != nil {
		t.Fatalf("set L2: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 120 {
		t.Fatalf("L2 priority = %d, want 120", p)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{Level: queue.ScopeLevelL3, ScopeID: makeScopeID(3), Priority: 130, Explicit: true}); err != nil {
		t.Fatalf("set L3: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 130 {
		t.Fatalf("L3 priority = %d, want 130", p)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{Level: queue.ScopeLevelL4, ScopeID: makeScopeID(4), Priority: 140, Explicit: true}); err != nil {
		t.Fatalf("set L4: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 140 {
		t.Fatalf("L4 priority = %d, want 140", p)
	}
	if p := tbl.ResolvePriority(ptrB); p != 130 {
		t.Fatalf("ptrB should inherit L3=130, got %d", p)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{Level: queue.ScopeLevelPointer, Pointer: ptrA, Priority: 150, Explicit: true}); err != nil {
		t.Fatalf("set Pointer: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 150 {
		t.Fatalf("Pointer priority = %d, want 150", p)
	}
	// Clear Pointer override (Priority == 0) -> falls back to L4 (140).
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{Level: queue.ScopeLevelPointer, Pointer: ptrA, Priority: 0, Explicit: true}); err != nil {
		t.Fatalf("clear Pointer: %v", err)
	}
	if p := tbl.ResolvePriority(ptrA); p != 140 {
		t.Fatalf("after clear Pointer, priority = %d, want 140", p)
	}

	// Pre-stage deduplication + Explicit precedence on EnqueueReq.PriorityHint!
	// ptrB currently has NO L4 entry (inherits L3=130).
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	r1, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:      ptrB,
		ItemID:       []byte("b-1"),
		GroupID:      gid,
		AtMS:         clk.NowMS(),
		PriorityHint: 250,
	})
	if err != nil {
		t.Fatalf("Enqueue b-1: %v", err)
	}
	if p := tbl.ResolvePriority(ptrB); p != 250 {
		t.Fatalf("ptrB after first hint = %d, want 250", p)
	}
	// Inspect WAL record for r1: MUST have 2 mutations ([OpSetScopePriority, OpEnqueue]).
	recs := log.RecordsAfter(r1.LSN - 1)
	if len(recs) != 1 {
		t.Fatalf("expected 1 WAL record for r1, got %d", len(recs))
	}
	muts1, err := DecodeMutations(nil, recs[0].Payload)
	if err != nil || len(muts1) != 2 || muts1[0].Op != OpSetScopePriority || muts1[1].Op != OpEnqueue {
		t.Fatalf("r1 WAL muts = %+v, err=%v, want [OpSetScopePriority, OpEnqueue]", muts1, err)
	}

	// Second Enqueue with identical PriorityHint=250 MUST emit 0 extra WAL mutations!
	r2, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:      ptrB,
		ItemID:       []byte("b-2"),
		GroupID:      gid,
		AtMS:         clk.NowMS(),
		PriorityHint: 250,
	})
	if err != nil {
		t.Fatalf("Enqueue b-2: %v", err)
	}
	recs2 := log.RecordsAfter(r2.LSN - 1)
	muts2, err := DecodeMutations(nil, recs2[0].Payload)
	if err != nil || len(muts2) != 1 || muts2[0].Op != OpEnqueue {
		t.Fatalf("deduplicated Enqueue WAL muts = %+v, err=%v, want ONLY [OpEnqueue]", muts2, err)
	}

	// Explicit override with Version=10 blocks lower/equal version PriorityHint (0 extra WAL mutations!).
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  makeScopeID(5),
		Priority: 500,
		Version:  10,
		Explicit: true,
	}); err != nil {
		t.Fatalf("explicit SetScopePriority: %v", err)
	}
	r3, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrB,
		ItemID:          []byte("b-3"),
		GroupID:         gid,
		AtMS:            clk.NowMS(),
		PriorityHint:    300,
		PriorityVersion: 10, // equal to explicit version -> superseded!
	})
	if err != nil {
		t.Fatalf("Enqueue b-3: %v", err)
	}
	if p := tbl.ResolvePriority(ptrB); p != 500 {
		t.Fatalf("explicit priority should remain 500, got %d", p)
	}
	muts3, err := DecodeMutations(nil, log.RecordsAfter(r3.LSN - 1)[0].Payload)
	if err != nil || len(muts3) != 1 || muts3[0].Op != OpEnqueue {
		t.Fatalf("superseded hint should emit 0 extra WAL muts, got %+v", muts3)
	}

	// Higher PriorityVersion (11 > 10) supersedes explicit override!
	r4, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrB,
		ItemID:          []byte("b-4"),
		GroupID:         gid,
		AtMS:            clk.NowMS(),
		PriorityHint:    350,
		PriorityVersion: 11,
	})
	if err != nil {
		t.Fatalf("Enqueue b-4: %v", err)
	}
	if p := tbl.ResolvePriority(ptrB); p != 350 {
		t.Fatalf("higher version hint should set 350, got %d", p)
	}
	muts4, err := DecodeMutations(nil, log.RecordsAfter(r4.LSN - 1)[0].Payload)
	if err != nil || len(muts4) != 2 {
		t.Fatalf("higher version hint should piggyback OpSetScopePriority, got %d muts", len(muts4))
	}

	// PauseScope / UnpauseScope: enqueue on ptrA so both ptrA & ptrB are ready.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("a-1"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue a-1: %v", err)
	}
	if ready := tbl.ReadyPointers(); len(ready) != 2 {
		t.Fatalf("ReadyPointers before pause = %d, want 2", len(ready))
	}

	// Pause L4 of ptrA -> emits single O(1) ReadyEventScopePaused for L4, ptrB remains ready!
	obs.Drain()
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: makeScopeID(4)}); err != nil {
		t.Fatalf("PauseScope L4: %v", err)
	}
	if !tbl.IsScopePaused(queue.ScopeLevelL4, makeScopeID(4)) {
		t.Fatalf("IsScopePaused(L4, 4) = false, want true")
	}
	evs := obs.Drain()
	if len(evs) != 1 || evs[0].Kind != queue.ReadyEventScopePaused || evs[0].ScopeLevel != queue.ScopeLevelL4 || evs[0].ScopeID != makeScopeID(4) {
		t.Fatalf("PauseScope events = %+v, want 1 ReadyEventScopePaused for L4(4)", evs)
	}
	if ready := tbl.ReadyPointers(); len(ready) != 1 || ready[0].Pointer != ptrB {
		t.Fatalf("ReadyPointers after L4 pause = %+v, want only ptrB", ready)
	}
	if got := tbl.Stats().ReadyPointerCount; got != 1 {
		t.Fatalf("Stats().ReadyPointerCount after L4 pause = %d, want 1", got)
	}
	// Watchdog must NOT flag paused pointers as violations.
	if viols := tbl.VerifyWatchdogInvariants(clk.NowMS()); len(viols) != 0 {
		t.Fatalf("VerifyWatchdogInvariants flagged paused pointer: %+v", viols)
	}

	// Enqueuing a new item on paused ptrA MUST NOT emit ReadyEventReady!
	obs.Drain()
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("a-2"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue a-2 on paused scope: %v", err)
	}
	if evs := obs.Drain(); len(evs) != 0 {
		t.Fatalf("Enqueue on paused scope emitted events: %+v", evs)
	}

	// Also pause ancestor L1 -> ptrB becomes paused too!
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL1, ScopeID: makeScopeID(1)}); err != nil {
		t.Fatalf("PauseScope L1: %v", err)
	}
	if ready := tbl.ReadyPointers(); len(ready) != 0 {
		t.Fatalf("ReadyPointers after L1 pause = %d, want 0", len(ready))
	}
	if got := tbl.Stats().ReadyPointerCount; got != 0 {
		t.Fatalf("Stats().ReadyPointerCount after L1 pause = %d, want 0", got)
	}

	// Unpause L4 while L1 is STILL paused -> emits O(1) ReadyEventScopeUnpaused for L4,
	// while ptrA stays suppressed because ancestor L1 is still paused!
	obs.Drain()
	if err := tbl.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: makeScopeID(4)}); err != nil {
		t.Fatalf("UnpauseScope L4: %v", err)
	}
	if evs := obs.Drain(); len(evs) != 1 || evs[0].Kind != queue.ReadyEventScopeUnpaused || evs[0].ScopeLevel != queue.ScopeLevelL4 || evs[0].ScopeID != makeScopeID(4) {
		t.Fatalf("UnpauseScope L4 events = %+v, want 1 ReadyEventScopeUnpaused for L4(4)", evs)
	}
	if ready := tbl.ReadyPointers(); len(ready) != 0 {
		t.Fatalf("ReadyPointers after L4 unpause while L1 still paused = %d, want 0", len(ready))
	}

	// Checkpoint & Restore while L1 is paused: priorities + paused state MUST survive!
	tbl.SetPersistedCommitLSN(log.LastLSN())
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}
	tbl2, _, _, _, obs2 := newTestTable(t)
	defer func() { _ = tbl2.Close() }()
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if !tbl2.IsScopePaused(queue.ScopeLevelL1, makeScopeID(1)) {
		t.Fatalf("restored table lost L1 pause")
	}
	if p := tbl2.ResolvePriority(ptrA); p != 140 {
		t.Fatalf("restored ptrA priority = %d, want 140", p)
	}
	if p := tbl2.ResolvePriority(ptrB); p != 350 {
		t.Fatalf("restored ptrB priority = %d, want 350", p)
	}
	if ready := tbl2.ReadyPointers(); len(ready) != 0 {
		t.Fatalf("restored table should have 0 ready pointers while L1 paused, got %d", len(ready))
	}

	// Unpause L1 on restored table -> emits single O(1) ReadyEventScopeUnpaused for L1,
	// and ReadyPointers immediately returns both ptrA and ptrB!
	obs2.Drain()
	if err := tbl2.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL1, ScopeID: makeScopeID(1)}); err != nil {
		t.Fatalf("UnpauseScope L1 on restored table: %v", err)
	}
	if evs := obs2.Drain(); len(evs) != 1 || evs[0].Kind != queue.ReadyEventScopeUnpaused || evs[0].ScopeLevel != queue.ScopeLevelL1 || evs[0].ScopeID != makeScopeID(1) {
		t.Fatalf("UnpauseScope L1 events = %+v, want 1 ReadyEventScopeUnpaused for L1(1)", evs)
	}
	readyAfter := tbl2.ReadyPointers()
	if len(readyAfter) != 2 {
		t.Fatalf("ReadyPointers after L1 unpause = %d, want 2", len(readyAfter))
	}
	prioByPtr := make(map[queue.PointerKey]uint16)
	for _, ev := range readyAfter {
		prioByPtr[ev.Pointer] = ev.Priority
	}
	if prioByPtr[ptrA] != 140 || prioByPtr[ptrB] != 350 {
		t.Fatalf("ReadyPointers priorities = %+v, want ptrA=140 ptrB=350", prioByPtr)
	}
}

// TestScopeControl_ZeroScopeIDGuard verifies that zero ScopeID is rejected
// for L1..L4 in SetScopePriority, ignored in Enqueue PriorityHint / Restore,
// and never matched in ResolvePriority.
func TestScopeControl_ZeroScopeIDGuard(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	var zero [16]byte
	for _, lvl := range []uint8{queue.ScopeLevelL1, queue.ScopeLevelL2, queue.ScopeLevelL3, queue.ScopeLevelL4} {
		err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
			Level:    lvl,
			ScopeID:  zero,
			Priority: 500,
			Version:  1,
			Explicit: true,
		})
		if !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("SetScopePriority(level=%d, zero ScopeID) = %v, want ErrInvalidArg", lvl, err)
		}
	}

	// Enqueue with PriorityHint on pointer whose L4 is zero must ignore the hint.
	ptrZeroL4 := queue.PointerKey{
		Scope:   queue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}},
		KeyHash: 11,
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:            ptrZeroL4,
		ItemID:             []byte("zero-l4-hint"),
		GroupID:            makeGroupIDWithTS(clk.NowMS(), 1),
		AtMS:               clk.NowMS(),
		PriorityHint:       900,
		PriorityVersion:    1,
		PriorityScopeLevel: queue.ScopeLevelL4,
	}); err != nil {
		t.Fatalf("Enqueue with zero L4 PriorityHint: %v", err)
	}
	if got := tbl.scopeCtrl.ResolvePriority(ptrZeroL4); got != queue.DefaultScopePriority {
		t.Fatalf("ResolvePriority(ptrZeroL4) = %d, want DefaultScopePriority (%d)", got, queue.DefaultScopePriority)
	}

	// Restore must drop any zero-ScopeID entry and ResolvePriority must guard zero scopes.
	sc := newScopeControl()
	sc.Restore([]ckptScopePriority{
		{Level: queue.ScopeLevelL4, ScopeID: zero, Priority: 777, Version: 1, Explicit: true},
	}, nil)
	if got := sc.ResolvePriority(ptrZeroL4); got != queue.DefaultScopePriority {
		t.Fatalf("ResolvePriority after Restore(zero ScopeID) = %d, want %d", got, queue.DefaultScopePriority)
	}
}

// ============================================================================
// 6. ScopeControl stale version rejection, zero ScopeID guard, & failed Enqueue
// ============================================================================

func TestScopeControl_StalePriorityVersionAndZeroScopePause(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	// 1. Stale non-explicit priority hint (version < cur.Version) MUST be rejected.
	sc := newScopeControl()
	sid := makeScopeID(42)
	if !sc.ApplySetPriority(queue.ScopeLevelL4, sid, queue.PointerKey{}, 500, 10, false) {
		t.Fatalf("initial non-explicit priority should succeed")
	}
	if sc.ApplySetPriority(queue.ScopeLevelL4, sid, queue.PointerKey{}, 100, 5, false) {
		t.Fatalf("stale non-explicit priority (ver 5 < cur 10) must be rejected")
	}
	ptr := queue.PointerKey{Scope: queue.ScopePath{L1: makeScopeID(1), L2: makeScopeID(2), L4: sid}}
	if got := sc.ResolvePriority(ptr); got != 500 {
		t.Fatalf("ResolvePriority = %d, want 500", got)
	}

	// 2. Zero ScopeID rejected in PauseScope / UnpauseScope.
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL3, ScopeID: [16]byte{}}); err == nil {
		t.Fatalf("PauseScope with zero ScopeID must fail")
	}
	if err := tbl.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL3, ScopeID: [16]byte{}}); err == nil {
		t.Fatalf("UnpauseScope with zero ScopeID must fail")
	}
	// IsPointerPaused skips zero ScopeIDs.
	if sc.IsPointerPaused(queue.PointerKey{}) {
		t.Fatalf("zero pointer must not be paused")
	}

	// 3. Failed Enqueue (ErrDuplicateItem) MUST NOT apply piggybacked PriorityHint!
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("dup-prio"),
		GroupID:            gid,
		AtMS:               clk.NowMS(),
		PriorityHint:       100,
		PriorityVersion:    1,
		PriorityScopeLevel: queue.ScopeLevelL4,
	}); err != nil {
		t.Fatalf("first Enqueue: %v", err)
	}
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("dup-prio"),
		GroupID:            gid,
		AtMS:               clk.NowMS(),
		PriorityHint:       999,
		PriorityVersion:    2,
		PriorityScopeLevel: queue.ScopeLevelL4,
	}); !errors.Is(err, queue.ErrDuplicateItem) {
		t.Fatalf("duplicate Enqueue err = %v, want ErrDuplicateItem", err)
	}
	if got := tbl.ResolvePriority(ptr); got != 100 {
		t.Fatalf("ResolvePriority after failed Enqueue = %d, want 100 (piggyback leaked!)", got)
	}
}

func TestScopeControl_ExplicitPriorityLWWAndClearTombstoneAcrossCheckpoint(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	l1 := makeScopeID(10)
	l4 := makeScopeID(40)
	ptr := makeScopedPtr(10, 20, 30, 40, 1, 777)

	// Set L1 base priority = 150 (unversioned).
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL1,
		ScopeID:  l1,
		Priority: 150,
		Explicit: true,
	}); err != nil {
		t.Fatalf("set L1: %v", err)
	}

	// 1. Explicit LWW: Version 5 sets L4=500; stale explicit Version 3 MUST be ignored.
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  l4,
		Priority: 500,
		Version:  5,
		Explicit: true,
	}); err != nil {
		t.Fatalf("set L4 v5: %v", err)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  l4,
		Priority: 999,
		Version:  3,
		Explicit: true,
	}); err != nil {
		t.Fatalf("set L4 stale v3: %v", err)
	}
	if got := tbl.ResolvePriority(ptr); got != 500 {
		t.Fatalf("ResolvePriority after stale explicit v3 = %d, want 500", got)
	}

	// 2. Explicit clear with Version 6 retains tombstone and falls back to L1=150.
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  l4,
		Priority: 0,
		Version:  6,
		Explicit: true,
	}); err != nil {
		t.Fatalf("clear L4 v6: %v", err)
	}
	if got := tbl.ResolvePriority(ptr); got != 150 {
		t.Fatalf("ResolvePriority after explicit clear v6 = %d, want L1 fallback 150", got)
	}

	// Also set & clear a Pointer-level explicit priority with Version 2.
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelPointer,
		Pointer:  ptr,
		Priority: 800,
		Version:  1,
		Explicit: true,
	}); err != nil {
		t.Fatalf("set ptr v1: %v", err)
	}
	if err := tbl.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelPointer,
		Pointer:  ptr,
		Priority: 0,
		Version:  2,
		Explicit: true,
	}); err != nil {
		t.Fatalf("clear ptr v2: %v", err)
	}
	if got := tbl.ResolvePriority(ptr); got != 150 {
		t.Fatalf("ResolvePriority after ptr clear v2 = %d, want 150", got)
	}

	// 3. PauseScope(v2) -> UnpauseScope(v3) -> stale PauseScope(v1) MUST NOT re-pause.
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: 2}); err != nil {
		t.Fatalf("PauseScope v2: %v", err)
	}
	if !tbl.IsScopePaused(queue.ScopeLevelL4, l4) {
		t.Fatalf("expected L4 paused at v2")
	}
	if err := tbl.UnpauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: 3}); err != nil {
		t.Fatalf("UnpauseScope v3: %v", err)
	}
	if tbl.IsScopePaused(queue.ScopeLevelL4, l4) {
		t.Fatalf("expected L4 unpaused at v3")
	}
	if err := tbl.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: 1}); err != nil {
		t.Fatalf("stale PauseScope v1: %v", err)
	}
	if tbl.IsScopePaused(queue.ScopeLevelL4, l4) {
		t.Fatalf("stale PauseScope v1 resurrected paused state after UnpauseScope v3")
	}

	// 4. Checkpoint & Restore MUST preserve both cleared explicit priority tombstones AND pause versions.
	tbl.SetPersistedCommitLSN(log.LastLSN())
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, log.LastLSN())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	tbl2, _, _, _, _ := newTestTable(t)
	defer func() { _ = tbl2.Close() }()
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}

	// Delayed stale explicit retry (L4 v5 < v6, ptr v1 < v2) MUST NOT resurrect priority!
	if err := tbl2.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  l4,
		Priority: 500,
		Version:  5,
		Explicit: true,
	}); err != nil {
		t.Fatalf("delayed L4 v5 after restore: %v", err)
	}
	if err := tbl2.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelPointer,
		Pointer:  ptr,
		Priority: 800,
		Version:  1,
		Explicit: true,
	}); err != nil {
		t.Fatalf("delayed ptr v1 after restore: %v", err)
	}
	// Delayed non-explicit PriorityHint (v6 <= cleared explicit v6) MUST NOT resurrect priority!
	if _, err := tbl2.Enqueue(ctx, queue.EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("stale-hint-after-clear"),
		GroupID:            makeGroupIDWithTS(clk.NowMS(), 1),
		AtMS:               clk.NowMS(),
		PriorityHint:       600,
		PriorityVersion:    6,
		PriorityScopeLevel: queue.ScopeLevelL4,
	}); err != nil {
		t.Fatalf("Enqueue with stale hint v6: %v", err)
	}
	if got := tbl2.ResolvePriority(ptr); got != 150 {
		t.Fatalf("ResolvePriority after stale retries post-restore = %d, want 150", got)
	}

	// Delayed stale PauseScope(v2 < v3) after restore MUST NOT re-pause L4!
	if err := tbl2.PauseScope(ctx, queue.PauseScopeReq{Level: queue.ScopeLevelL4, ScopeID: l4, Version: 2}); err != nil {
		t.Fatalf("delayed PauseScope v2 after restore: %v", err)
	}
	if tbl2.IsScopePaused(queue.ScopeLevelL4, l4) {
		t.Fatalf("stale PauseScope v2 after restore resurrected pause state")
	}

	// Newer explicit Version 7 succeeds cleanly!
	if err := tbl2.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  l4,
		Priority: 700,
		Version:  7,
		Explicit: true,
	}); err != nil {
		t.Fatalf("new L4 v7 after restore: %v", err)
	}
	if got := tbl2.ResolvePriority(ptr); got != 700 {
		t.Fatalf("ResolvePriority after new L4 v7 = %d, want 700", got)
	}
}

func TestScopeControl_PriorityHintRejectsSharedScopeLevels(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(11, 22, 33, 44, 1, 900)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// 1. Enqueue MUST reject PriorityHint > 0 targeting L1, L2, or L3.
	for _, lvl := range []uint8{queue.ScopeLevelL1, queue.ScopeLevelL2, queue.ScopeLevelL3} {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:            ptr,
			ItemID:             []byte("reject-enq"),
			GroupID:            gid,
			AtMS:               clk.NowMS(),
			PriorityHint:       500,
			PriorityVersion:    1,
			PriorityScopeLevel: lvl,
		})
		if !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("Enqueue(PriorityScopeLevel=%d) err = %v, want ErrInvalidArg", lvl, err)
		}
		if got := tbl.ResolvePriority(ptr); got != queue.DefaultScopePriority {
			t.Fatalf("Enqueue(PriorityScopeLevel=%d) leaked priority = %d", lvl, got)
		}
	}

	// 2. Enqueue MUST accept PriorityScopeLevel == 0 (default L4), L4, and Pointer.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("accept-default-l4"),
		GroupID:            gid,
		AtMS:               clk.NowMS(),
		PriorityHint:       210,
		PriorityVersion:    1,
		PriorityScopeLevel: 0,
	}); err != nil {
		t.Fatalf("Enqueue(default L4): %v", err)
	}
	if got := tbl.ResolvePriority(ptr); got != 210 {
		t.Fatalf("ResolvePriority after default L4 hint = %d, want 210", got)
	}

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("accept-explicit-l4"),
		GroupID:            gid,
		AtMS:               clk.NowMS(),
		PriorityHint:       220,
		PriorityVersion:    2,
		PriorityScopeLevel: queue.ScopeLevelL4,
	}); err != nil {
		t.Fatalf("Enqueue(ScopeLevelL4): %v", err)
	}
	if got := tbl.ResolvePriority(ptr); got != 220 {
		t.Fatalf("ResolvePriority after ScopeLevelL4 hint = %d, want 220", got)
	}

	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("accept-pointer"),
		GroupID:            gid,
		AtMS:               clk.NowMS(),
		PriorityHint:       230,
		PriorityVersion:    3,
		PriorityScopeLevel: queue.ScopeLevelPointer,
	}); err != nil {
		t.Fatalf("Enqueue(ScopeLevelPointer): %v", err)
	}
	if got := tbl.ResolvePriority(ptr); got != 230 {
		t.Fatalf("ResolvePriority after ScopeLevelPointer hint = %d, want 230", got)
	}

	// 3. CommitLease MUST reject PriorityHint > 0 targeting L1, L2, or L3 on Next items.
	ptr2 := makeScopedPtr(11, 22, 33, 45, 1, 901)
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr2,
		ItemID:  []byte("seed-commit"),
		GroupID: gid,
		AtMS:    clk.NowMS(),
	}); err != nil {
		t.Fatalf("Enqueue seed-commit: %v", err)
	}
	cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("ClaimBatch seed-commit: len=%d err=%v", len(cl.Items), err)
	}
	for _, lvl := range []uint8{queue.ScopeLevelL1, queue.ScopeLevelL2, queue.ScopeLevelL3} {
		_, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: cl.Items[0].ItemIDHash,
				LeaseToken: cl.Items[0].LeaseToken,
			},
			Next: []queue.EnqueueReq{{
				Pointer:            ptr2,
				ItemID:             []byte("reject-commit-next"),
				GroupID:            gid,
				AtMS:               clk.NowMS(),
				PriorityHint:       600,
				PriorityVersion:    1,
				PriorityScopeLevel: lvl,
			}},
		})
		if !errors.Is(err, queue.ErrInvalidArg) {
			t.Fatalf("CommitLease(PriorityScopeLevel=%d) err = %v, want ErrInvalidArg", lvl, err)
		}
		if got := tbl.ResolvePriority(ptr2); got != queue.DefaultScopePriority {
			t.Fatalf("CommitLease(PriorityScopeLevel=%d) leaked priority = %d", lvl, got)
		}
	}

	// 4. CommitLease MUST accept PriorityScopeLevel == 0 (default L4), L4, and Pointer.
	type acceptCase struct {
		itemID   string
		level    uint8
		hint     uint16
		version  uint64
		wantPrio uint16
	}
	cases := []acceptCase{
		{itemID: "commit-default-l4", level: 0, hint: 310, version: 1, wantPrio: 310},
		{itemID: "commit-explicit-l4", level: queue.ScopeLevelL4, hint: 320, version: 2, wantPrio: 320},
		{itemID: "commit-pointer", level: queue.ScopeLevelPointer, hint: 330, version: 3, wantPrio: 330},
	}
	curClaim := cl.Items[0]
	for i, tc := range cases {
		if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: curClaim.ItemIDHash,
				LeaseToken: curClaim.LeaseToken,
			},
			Next: []queue.EnqueueReq{{
				Pointer:            ptr2,
				ItemID:             []byte(tc.itemID),
				GroupID:            gid,
				AtMS:               clk.NowMS(),
				PriorityHint:       tc.hint,
				PriorityVersion:    tc.version,
				PriorityScopeLevel: tc.level,
			}},
		}); err != nil {
			t.Fatalf("CommitLease(%s, level=%d): %v", tc.itemID, tc.level, err)
		}
		if got := tbl.ResolvePriority(ptr2); got != tc.wantPrio {
			t.Fatalf("ResolvePriority after CommitLease(%s) = %d, want %d", tc.itemID, got, tc.wantPrio)
		}
		if i+1 < len(cases) {
			nextCl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, LeaseTTLMS: 10_000})
			if err != nil || len(nextCl.Items) != 1 {
				t.Fatalf("ClaimBatch(%s): len=%d err=%v", tc.itemID, len(nextCl.Items), err)
			}
			curClaim = nextCl.Items[0]
		}
	}
}
