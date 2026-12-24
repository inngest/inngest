package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

type overdraftWarnCapture struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *overdraftWarnCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *overdraftWarnCapture) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *overdraftWarnCapture) WithGroup(string) slog.Handler            { return h }

func (h *overdraftWarnCapture) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "run index budget exceeded during recovery/replay") ||
		strings.Contains(r.Message, "follower replicated apply took run index budget above the limit") {
		h.mu.Lock()
		h.recs = append(h.recs, r.Clone())
		h.mu.Unlock()
	}
	return nil
}

func (h *overdraftWarnCapture) snapshot() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]slog.Record, len(h.recs))
	copy(out, h.recs)
	return out
}

func (h *overdraftWarnCapture) reset() {
	h.mu.Lock()
	h.recs = nil
	h.mu.Unlock()
}

func captureOverdraftWarns(t *testing.T) *overdraftWarnCapture {
	t.Helper()
	cap := &overdraftWarnCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(cap))
	t.Cleanup(func() {
		slog.SetDefault(prev)
	})
	return cap
}

func recordAttrsMap(r slog.Record) map[string]any {
	m := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		m[a.Key] = a.Value.Any()
		return true
	})
	return m
}

func nextIDForSprig(idx *RunIndex, seq *uint64, targetSprig int) ulid.ULID {
	for {
		*seq++
		id := makeDeterministicULID(*seq)
		if idx.SprigFor(id) == targetSprig {
			return id
		}
	}
}

func fillSprigUntilSoftReject(
	t *testing.T,
	ctx context.Context,
	eng *Engine,
	seq *uint64,
	targetSprig int,
	prefix string,
) []ulid.ULID {
	t.Helper()
	var created []ulid.ULID
	for attempt := 0; attempt < 2048; attempt++ {
		id := nextIDForSprig(eng.index, seq, targetSprig)
		_, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("%s-%d", prefix, *seq)))
		if err != nil {
			if !errors.Is(err, ErrIndexBudgetSoftLimit) {
				t.Fatalf("CreateRecord on sprig %d under soft pressure = %v, want ErrIndexBudgetSoftLimit", targetSprig, err)
			}
			return created
		}
		created = append(created, id)
	}
	t.Fatalf("sprig %d never hit ErrIndexBudgetSoftLimit", targetSprig)
	return nil
}

func TestRunIndexBudgetReserveAllowOverdraftUnit(t *testing.T) {
	// Nil safety.
	var nilB *RunIndexBudget
	if got := nilB.ReserveAllowOverdraft(4096); got != 0 {
		t.Fatalf("nil.ReserveAllowOverdraft = %d, want 0", got)
	}
	nilB.RecordReplayOverdraft(4096)
	if nilB.ReplayOverdrafts() != 0 || nilB.OverdraftBytes() != 0 || nilB.PeakOverdraftBytes() != 0 {
		t.Fatalf("nil RunIndexBudget returned non-zero overdraft stats")
	}

	// Unlimited budget never records overdraft.
	unlim := NewRunIndexBudget(0)
	if got := unlim.ReserveAllowOverdraft(8192); got != 0 {
		t.Fatalf("unlimited ReserveAllowOverdraft = %d, want 0", got)
	}
	if unlim.UsedBytes() != 8192 || unlim.ReplayOverdrafts() != 0 || unlim.OverdraftBytes() != 0 || unlim.PeakOverdraftBytes() != 0 {
		t.Fatalf("unlimited budget overdraft state unexpected: used=%d count=%d cur=%d peak=%d",
			unlim.UsedBytes(), unlim.ReplayOverdrafts(), unlim.OverdraftBytes(), unlim.PeakOverdraftBytes())
	}

	// Bounded budget: within limit -> crossing limit -> further overdraft -> release -> overflow clamp.
	b := NewRunIndexBudget(1000)
	if got := b.ReserveAllowOverdraft(800); got != 0 {
		t.Fatalf("ReserveAllowOverdraft(800/1000) = %d, want 0", got)
	}
	if b.UsedBytes() != 800 || b.ReplayOverdrafts() != 0 || b.OverdraftBytes() != 0 || b.SoftPressure() {
		t.Fatalf("within-limit state unexpected: used=%d count=%d over=%d soft=%v",
			b.UsedBytes(), b.ReplayOverdrafts(), b.OverdraftBytes(), b.SoftPressure())
	}

	if got := b.ReserveAllowOverdraft(350); got != 150 {
		t.Fatalf("ReserveAllowOverdraft(+350 over 1000) = %d, want 150", got)
	}
	if b.UsedBytes() != 1150 || b.ReplayOverdrafts() != 1 || b.OverdraftBytes() != 150 || b.PeakOverdraftBytes() != 150 {
		t.Fatalf("first overdraft state unexpected: used=%d count=%d over=%d peak=%d",
			b.UsedBytes(), b.ReplayOverdrafts(), b.OverdraftBytes(), b.PeakOverdraftBytes())
	}
	if !b.SoftPressure() {
		t.Fatalf("SoftPressure() = false while in overdraft")
	}
	if b.FillRatio() <= 1.0 {
		t.Fatalf("FillRatio() = %v, want > 1.0", b.FillRatio())
	}
	if b.Reserve(1) {
		t.Fatalf("normal Reserve(1) succeeded while in overdraft")
	}

	if got := b.ReserveAllowOverdraft(250); got != 400 {
		t.Fatalf("ReserveAllowOverdraft(+250) = %d, want 400", got)
	}
	if b.UsedBytes() != 1400 || b.ReplayOverdrafts() != 2 || b.OverdraftBytes() != 400 || b.PeakOverdraftBytes() != 400 {
		t.Fatalf("second overdraft state unexpected: used=%d count=%d over=%d peak=%d",
			b.UsedBytes(), b.ReplayOverdrafts(), b.OverdraftBytes(), b.PeakOverdraftBytes())
	}

	// Rate-limited warning emission and reset after draining back under limit.
	logs := captureOverdraftWarns(t)
	b.warnReplayOverdraft(nil, 10*time.Second, "wal_replay", 7, 350, 150)
	b.warnReplayOverdraft(nil, 11*time.Second, "wal_replay", 7, 250, 400) // suppressed (< 5s)
	if got := len(logs.snapshot()); got != 1 {
		t.Fatalf("expected 1 warning within rate-limit window, got %d", got)
	}
	b.warnReplayOverdraft(nil, 16*time.Second, "wal_replay", 7, 250, 400) // emitted with suppressed=1
	recs := logs.snapshot()
	if len(recs) != 2 {
		t.Fatalf("expected 2 warnings after rate-limit interval, got %d", len(recs))
	}
	attrs := recordAttrsMap(recs[1])
	if attrs["suppressed"] != int64(1) || attrs["source"] != "wal_replay" || attrs["shard_id"] != uint64(7) {
		t.Fatalf("second warning attrs = %v, want suppressed=1 source=wal_replay shard_id=7", attrs)
	}

	// Partial release reduces OverdraftBytes while preserving PeakOverdraftBytes.
	b.Release(400)
	if b.UsedBytes() != 1000 || b.OverdraftBytes() != 0 || b.PeakOverdraftBytes() != 400 || !b.SoftPressure() {
		t.Fatalf("after releasing overdraft: used=%d over=%d peak=%d soft=%v",
			b.UsedBytes(), b.OverdraftBytes(), b.PeakOverdraftBytes(), b.SoftPressure())
	}
	// Because Release brought used <= limit, a new overdraft warning emits immediately even < 5s later.
	b.warnReplayOverdraft(nil, 17*time.Second, "cold_recovery", 7, 100, 100)
	if got := len(logs.snapshot()); got != 3 {
		t.Fatalf("expected immediate warning after recovering from prior overdraft streak, got %d", got)
	}

	// Release remainder returns UsedBytes to exact 0 and clears SoftPressure.
	b.Release(1000)
	if b.UsedBytes() != 0 || b.SoftPressure() || b.OverdraftBytes() != 0 {
		t.Fatalf("after full release: used=%d soft=%v over=%d", b.UsedBytes(), b.SoftPressure(), b.OverdraftBytes())
	}

	// Overflow clamping against math.MaxInt64.
	b.ReserveAllowOverdraft(100)
	over := b.ReserveAllowOverdraft(math.MaxInt64)
	if b.UsedBytes() != math.MaxInt64 || over != math.MaxInt64-1000 {
		t.Fatalf("overflow clamp failed: used=%d over=%d", b.UsedBytes(), over)
	}
}

// TestWALReplayTransientPeakOverdraft checks recovery when replay briefly
// exceeds the index budget.  writes grow sprig A, deletes and shrink release
// its budget, and writes to sprig B fill the budget again.  after a crash,
// reopening with the same budget hits a
// transient peak (sprig A grows again before its deletes, then sprig B grows),
// succeeds via overdraft with warning + metric, preserves all committed runs,
// enforces SoftPressure shedding on new client creates, and drains cleanly back
// under budget with exact accounting on Close().
func TestWALReplayTransientPeakOverdraft(t *testing.T) {
	ctx := context.Background()

	t.Run("ExpiredTransientBloatReclaimedOnRecovery", func(t *testing.T) {
		logs := captureOverdraftWarns(t)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		walFS, coldFS := newTieredSimFS(sim.NewRand(0xC0DE01))

		// 2 sprigs * 64 initial slots = 8 KiB initial.
		// Doubling a sprig: 64(4 KiB) -> 128(8 KiB) -> 256(12 KiB).
		// With budget = 16 KiB:
		//   initial = 8 KiB (50%)
		//   one sprig at 256 slots + other at 64 slots = 16 KiB (100%)
		//   both sprigs at 256 slots during WAL replay peak = 24 KiB (+8 KiB overdraft!).
		const budgetLimit = 16 << 10
		openEng := func(b *RunIndexBudget) *Engine {
			eng, err := New(
				WithClock(clk),
				WithArenaBytes(16<<20),
				WithInitialMaxRuns(128),
				WithNumSprigs(2),
				WithRunIndexBudget(b),
				WithTombstoneTTL(4*time.Second),
				WithKeyTTL(testDefaultKeyTTL),
				WithWALStore(walFS),
				WithColdStore(coldFS),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			eng.stopMaintenance()
			return eng
		}

		budget1 := NewRunIndexBudget(budgetLimit)
		eng := openEng(budget1)

		var seq uint64 = 10_000
		// fill sprig 0 past 128 runs so sprig 0 grows 64 -> 128 -> 256 (12 KiB; total 16 KiB).
		sprig0IDs := make([]ulid.ULID, 0, 130)
		for i := 0; i < 130; i++ {
			id := nextIDForSprig(eng.index, &seq, 0)
			if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("s0-%d", i))); err != nil {
				t.Fatalf("CreateRecord sprig 0 [%d]: %v", i, err)
			}
			sprig0IDs = append(sprig0IDs, id)
		}
		if got := budget1.UsedBytes(); got != budgetLimit {
			t.Fatalf("after sprig 0 burst: budget used = %d, want %d", got, budgetLimit)
		}

		// delete all runs in sprig 0, expire tombstones, and shrink sprig 0 back to 64 slots.
		clk.Advance(time.Second)
		for _, id := range sprig0IDs {
			if err := engDelete(ctx, eng, id); err != nil {
				t.Fatalf("Delete sprig 0: %v", err)
			}
		}
		clk.Advance(10 * time.Second)
		for round := 0; round < 4; round++ {
			shrunk, _ := eng.ShrinkIdleSprigs()
			if shrunk == 0 {
				break
			}
		}
		if got := budget1.UsedBytes(); got != 8<<10 {
			t.Fatalf("after shrinking sprig 0: budget used = %d, want %d", got, 8<<10)
		}

		// fill sprig 1 with 130 runs so sprig 1 grows 64 -> 128 -> 256 (12 KiB; total 16 KiB).
		sprig1IDs := make([]ulid.ULID, 0, 130)
		for i := 0; i < 130; i++ {
			id := nextIDForSprig(eng.index, &seq, 1)
			if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("s1-%d", i))); err != nil {
				t.Fatalf("CreateRecord sprig 1 [%d]: %v", i, err)
			}
			sprig1IDs = append(sprig1IDs, id)
		}
		if got := budget1.UsedBytes(); got != budgetLimit {
			t.Fatalf("after sprig 1 burst: budget used = %d, want %d", got, budgetLimit)
		}
		if err := eng.FlushWAL(); err != nil {
			t.Fatalf("FlushWAL: %v", err)
		}

		// crash & reopen with the SAME 16 KiB budget.
		hardCrash(t, eng, nil, walFS, coldFS, sim.PowerLossDropAll)

		budget2 := NewRunIndexBudget(budgetLimit)
		eng2 := openEng(budget2)
		defer func() {
			if err := eng2.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}()

		// Overdraft metric & structured warning MUST have fired during replay transient peak.
		if budget2.ReplayOverdrafts() == 0 {
			t.Fatalf("ReplayOverdrafts = 0, want > 0 during transient WAL replay peak")
		}
		if budget2.PeakOverdraftBytes() != 8<<10 {
			t.Fatalf("PeakOverdraftBytes = %d, want %d", budget2.PeakOverdraftBytes(), 8<<10)
		}
		warnRecs := logs.snapshot()
		if len(warnRecs) == 0 {
			t.Fatalf("expected at least one overdraft slog.Warn during WAL replay")
		}
		if attrs := recordAttrsMap(warnRecs[0]); attrs["source"] != "wal_replay" {
			t.Fatalf("warning source = %v, want wal_replay", attrs["source"])
		}

		// Post-recovery shrink in New() immediately reclaimed sprig 0's expired transient bloat.
		if got := budget2.UsedBytes(); got != budgetLimit {
			t.Fatalf("UsedBytes after post-recovery shrink = %d, want %d (transient sprig 0 bloat reclaimed)", got, budgetLimit)
		}
		if !budget2.SoftPressure() {
			t.Fatalf("SoftPressure() = false after reopen at 100%% budget")
		}

		// All 130 committed sprig 1 runs present; deleted sprig 0 runs absent.
		for i, id := range sprig1IDs {
			ent, ok := eng2.IndexLookup(id)
			if !ok || !ent.IsLive() {
				t.Fatalf("committed sprig 1 run %d missing after replay (found=%v)", i, ok)
			}
		}
		for i, id := range sprig0IDs {
			if ent, ok := eng2.IndexLookup(id); ok && ent.IsLive() {
				t.Fatalf("deleted sprig 0 run %d resurrected after replay", i)
			}
		}

		// Fill remaining free slots in sprig 1 and verify new client create is shed with ErrIndexBudgetSoftLimit.
		beforeRejects := budget2.SoftRejects()
		extraIDs := fillSprigUntilSoftReject(t, ctx, eng2, &seq, 1, "post-reopen")
		if budget2.SoftRejects() != beforeRejects+1 {
			t.Fatalf("SoftRejects = %d, want %d", budget2.SoftRejects(), beforeRejects+1)
		}
		if got := budget2.UsedBytes(); got != budgetLimit {
			t.Fatalf("client create moved UsedBytes from %d to %d under soft pressure", budgetLimit, got)
		}

		// delete all live runs in sprig 1, advance TTL, shrink back below budget & soft watermark.
		for _, id := range append(sprig1IDs, extraIDs...) {
			if err := engDelete(ctx, eng2, id); err != nil {
				t.Fatalf("Delete sprig 1 after reopen: %v", err)
			}
		}
		clk.Advance(10 * time.Second)
		for round := 0; round < 4; round++ {
			shrunk, _ := eng2.ShrinkIdleSprigs()
			if shrunk == 0 {
				break
			}
		}
		if got := budget2.UsedBytes(); got != 8<<10 {
			t.Fatalf("UsedBytes after drain+shrink = %d, want %d", got, 8<<10)
		}
		if budget2.SoftPressure() {
			t.Fatalf("SoftPressure() = true after drain+shrink (used=%d limit=%d)", budget2.UsedBytes(), budget2.LimitBytes())
		}
		// New client create resumes cleanly.
		resumedID := nextIDForSprig(eng2.index, &seq, 1)
		if _, err := eng2.CreateRecord(ctx, testSimpleCreateReq(resumedID, "resumed")); err != nil {
			t.Fatalf("CreateRecord after shrinking below soft watermark: %v", err)
		}

		verifyRunIndexInvariants(t, eng2.index)
		if err := eng2.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := budget2.UsedBytes(); got != 0 {
			t.Fatalf("budget.UsedBytes after Close = %d, want 0", got)
		}
	})

	t.Run("PinnedTransientBloatRemainsOverdraftUntilLaterShrink", func(t *testing.T) {
		logs := captureOverdraftWarns(t)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		walFS, coldFS := newTieredSimFS(sim.NewRand(0xC0DE02))
		const budgetLimit = 16 << 10

		budget1 := NewRunIndexBudget(budgetLimit)
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(16<<20),
			WithInitialMaxRuns(128),
			WithNumSprigs(2),
			WithRunIndexBudget(budget1),
			WithTombstoneTTL(4*time.Second),
			WithKeyTTL(testDefaultKeyTTL),
			WithWALStore(walFS),
			WithColdStore(coldFS),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		eng.stopMaintenance()

		var seq uint64 = 20_000
		sprig0IDs := make([]ulid.ULID, 0, 130)
		for i := 0; i < 130; i++ {
			id := nextIDForSprig(eng.index, &seq, 0)
			if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("p0-%d", i))); err != nil {
				t.Fatalf("CreateRecord sprig 0: %v", err)
			}
			sprig0IDs = append(sprig0IDs, id)
		}
		clk.Advance(time.Second)
		for _, id := range sprig0IDs {
			if err := engDelete(ctx, eng, id); err != nil {
				t.Fatalf("Delete sprig 0: %v", err)
			}
		}
		clk.Advance(10 * time.Second)
		for round := 0; round < 4; round++ {
			if shrunk, _ := eng.ShrinkIdleSprigs(); shrunk == 0 {
				break
			}
		}
		sprig1IDs := make([]ulid.ULID, 0, 130)
		for i := 0; i < 130; i++ {
			id := nextIDForSprig(eng.index, &seq, 1)
			if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("p1-%d", i))); err != nil {
				t.Fatalf("CreateRecord sprig 1: %v", err)
			}
			sprig1IDs = append(sprig1IDs, id)
		}
		if err := eng.FlushWAL(); err != nil {
			t.Fatalf("FlushWAL: %v", err)
		}
		hardCrash(t, eng, nil, walFS, coldFS, sim.PowerLossDropAll)

		// Reopen with a longer TombstoneTTL (60s > 10s elapsed) so sprig 0's tombstones
		// are NOT yet expired during recoverFromDisk and post-recovery shrink must not
		// drop them; budget stays strictly above limit until TTL elapses + ShrinkIdleSprigs.
		budget2 := NewRunIndexBudget(budgetLimit)
		eng2, err := New(
			WithClock(clk),
			WithArenaBytes(16<<20),
			WithInitialMaxRuns(128),
			WithNumSprigs(2),
			WithRunIndexBudget(budget2),
			WithTombstoneTTL(60*time.Second),
			WithKeyTTL(testDefaultKeyTTL),
			WithWALStore(walFS),
			WithColdStore(coldFS),
		)
		if err != nil {
			t.Fatalf("New reopen: %v", err)
		}
		eng2.stopMaintenance()

		if budget2.UsedBytes() <= budget2.LimitBytes() {
			t.Fatalf("expected UsedBytes (%d) > LimitBytes (%d) while tombstones are within TTL", budget2.UsedBytes(), budget2.LimitBytes())
		}
		if budget2.OverdraftBytes() != 8<<10 || budget2.ReplayOverdrafts() == 0 || len(logs.snapshot()) == 0 {
			t.Fatalf("overdraft telemetry missing: over=%d count=%d warns=%d", budget2.OverdraftBytes(), budget2.ReplayOverdrafts(), len(logs.snapshot()))
		}
		if !budget2.SoftPressure() {
			t.Fatalf("SoftPressure() = false while in overdraft")
		}
		for i, id := range sprig1IDs {
			if ent, ok := eng2.IndexLookup(id); !ok || !ent.IsLive() {
				t.Fatalf("committed sprig 1 run %d missing after reopen (found=%v)", i, ok)
			}
		}

		// Client creates into full sprig 1 shed while in overdraft.
		usedBeforeShed := budget2.UsedBytes()
		_ = fillSprigUntilSoftReject(t, ctx, eng2, &seq, 1, "overdraft-shed")
		if budget2.UsedBytes() != usedBeforeShed {
			t.Fatalf("UsedBytes changed during client shed: %d -> %d", usedBeforeShed, budget2.UsedBytes())
		}

		// Advance past 60s TTL and shrink sprig 0 -> brings UsedBytes back to <= LimitBytes.
		clk.Advance(65 * time.Second)
		for round := 0; round < 4; round++ {
			if shrunk, _ := eng2.ShrinkIdleSprigs(); shrunk == 0 {
				break
			}
		}
		if budget2.UsedBytes() > budget2.LimitBytes() || budget2.OverdraftBytes() != 0 {
			t.Fatalf("expected shrink to clear overdraft: used=%d limit=%d over=%d",
				budget2.UsedBytes(), budget2.LimitBytes(), budget2.OverdraftBytes())
		}

		verifyRunIndexInvariants(t, eng2.index)
		if err := eng2.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := budget2.UsedBytes(); got != 0 {
			t.Fatalf("budget.UsedBytes after Close = %d, want 0", got)
		}
	})
}

// TestReopenWithLoweredRunIndexBudget checks that reopening committed runs
// under a lower RunIndexBudget (smaller than the committed run footprint
// and even smaller than the initial index footprint,
// plus multi-shard restart where shard 1's replay overdrafts before shard 2 opens)
// succeeds cleanly under soft pressure, preserves all committed runs, sheds new
// creates, and releases exact bytes on Close().
func TestReopenWithLoweredRunIndexBudget(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, loweredLimit int64, wantInitialOverdraft bool) {
		logs := captureOverdraftWarns(t)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		walFS, coldFS := newTieredSimFS(sim.NewRand(uint64(0xC0DE10 + loweredLimit)))

		// Initial open with generous 64 KiB budget; 2 sprigs * 64 initial slots = 8 KiB.
		budget1 := NewRunIndexBudget(64 << 10)
		eng1, err := New(
			WithClock(clk),
			WithArenaBytes(16<<20),
			WithInitialMaxRuns(128),
			WithNumSprigs(2),
			WithRunIndexBudget(budget1),
			WithTombstoneTTL(4*time.Second),
			WithKeyTTL(testDefaultKeyTTL),
			WithWALStore(walFS),
			WithColdStore(coldFS),
		)
		if err != nil {
			t.Fatalf("New(initial): %v", err)
		}
		eng1.stopMaintenance()

		// Create 130 runs in each sprig (260 total -> 2 * 12 KiB = 24 KiB index).
		var seq uint64 = 30_000
		committed := make([]ulid.ULID, 0, 260)
		for si := 0; si < 2; si++ {
			for i := 0; i < 130; i++ {
				id := nextIDForSprig(eng1.index, &seq, si)
				if _, err := eng1.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("low-%d-%d", si, i))); err != nil {
					t.Fatalf("CreateRecord(%d,%d): %v", si, i, err)
				}
				committed = append(committed, id)
			}
		}
		wantCommittedBytes := budget1.UsedBytes()
		if wantCommittedBytes <= loweredLimit {
			t.Fatalf("setup error: committed bytes %d <= loweredLimit %d", wantCommittedBytes, loweredLimit)
		}
		if err := eng1.Close(); err != nil {
			t.Fatalf("Close(initial): %v", err)
		}
		if budget1.UsedBytes() != 0 {
			t.Fatalf("budget1.UsedBytes after Close = %d, want 0", budget1.UsedBytes())
		}

		// Reopen with lowered budget.
		budget2 := NewRunIndexBudget(loweredLimit)
		eng2, err := New(
			WithClock(clk),
			WithArenaBytes(16<<20),
			WithInitialMaxRuns(128),
			WithNumSprigs(2),
			WithRunIndexBudget(budget2),
			WithTombstoneTTL(4*time.Second),
			WithKeyTTL(testDefaultKeyTTL),
			WithWALStore(walFS),
			WithColdStore(coldFS),
		)
		if err != nil {
			t.Fatalf("New(reopen lowered=%d): %v", loweredLimit, err)
		}
		eng2.stopMaintenance()

		if budget2.UsedBytes() != wantCommittedBytes {
			t.Fatalf("reopen UsedBytes = %d, want %d", budget2.UsedBytes(), wantCommittedBytes)
		}
		if !budget2.SoftPressure() {
			t.Fatalf("SoftPressure() = false after reopening over lowered budget")
		}
		if budget2.OverdraftBytes() != wantCommittedBytes-loweredLimit {
			t.Fatalf("OverdraftBytes = %d, want %d", budget2.OverdraftBytes(), wantCommittedBytes-loweredLimit)
		}
		if budget2.ReplayOverdrafts() == 0 {
			t.Fatalf("ReplayOverdrafts = 0, want > 0")
		}
		warnRecs := logs.snapshot()
		if len(warnRecs) == 0 {
			t.Fatalf("expected overdraft slog.Warn on lowered-budget reopen")
		}
		if wantInitialOverdraft {
			attrs := recordAttrsMap(warnRecs[0])
			if attrs["source"] != "initial_reopen" {
				t.Fatalf("first warning source = %v, want initial_reopen", attrs["source"])
			}
		}

		// All committed runs preserved and readable.
		for i, id := range committed {
			exists, err := eng2.RecordExists(ctx, id)
			if err != nil || !exists {
				t.Fatalf("committed run %d missing after lowered-budget reopen: exists=%v err=%v", i, exists, err)
			}
		}

		// New client creates on a full sprig MUST be shed with ErrIndexBudgetSoftLimit.
		beforeRejects := budget2.SoftRejects()
		_ = fillSprigUntilSoftReject(t, ctx, eng2, &seq, 0, "lowered-shed")
		if budget2.SoftRejects() != beforeRejects+1 {
			t.Fatalf("SoftRejects = %d, want %d", budget2.SoftRejects(), beforeRejects+1)
		}
		if budget2.UsedBytes() != wantCommittedBytes {
			t.Fatalf("UsedBytes changed under lowered-budget shedding: %d -> %d", wantCommittedBytes, budget2.UsedBytes())
		}

		verifyRunIndexInvariants(t, eng2.index)
		if err := eng2.Close(); err != nil {
			t.Fatalf("Close(reopen): %v", err)
		}
		if budget2.UsedBytes() != 0 || budget2.OverdraftBytes() != 0 {
			t.Fatalf("budget2 after Close: used=%d over=%d, want 0/0", budget2.UsedBytes(), budget2.OverdraftBytes())
		}
	}

	t.Run("LoweredBelowCommittedRuns", func(t *testing.T) {
		runCase(t, 12<<10, false)
	})

	t.Run("LoweredBelowInitialFootprint", func(t *testing.T) {
		runCase(t, 4<<10, true)
	})

	t.Run("MultiShardRestartAfterPeerOverdraft", func(t *testing.T) {
		_ = captureOverdraftWarns(t)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		walFS1, coldFS1 := newTieredSimFS(sim.NewRand(0xC0DE21))
		walFS2, coldFS2 := newTieredSimFS(sim.NewRand(0xC0DE22))
		walFS3, coldFS3 := newTieredSimFS(sim.NewRand(0xC0DE23))

		// Populate shard 1 (24 KiB) and shard 2 (12 KiB); shard 3 has no persisted runs yet.
		initBudget := NewRunIndexBudget(128 << 10)
		mkEng := func(shardID uint32, wfs, cfs sysFileStorePair, b *RunIndexBudget, extra ...Option) *Engine {
			opts := []Option{
				WithShardID(shardID),
				WithClock(clk),
				WithArenaBytes(16 << 20),
				WithInitialMaxRuns(128),
				WithNumSprigs(2),
				WithRunIndexBudget(b),
				WithTombstoneTTL(4 * time.Second),
				WithKeyTTL(testDefaultKeyTTL),
				WithWALStore(wfs.wal),
				WithColdStore(cfs.cold),
			}
			eng, err := New(append(opts, extra...)...)
			if err != nil {
				t.Fatalf("New(shard=%d): %v", shardID, err)
			}
			eng.stopMaintenance()
			return eng
		}
		p1 := sysFileStorePair{wal: walFS1, cold: coldFS1}
		p2 := sysFileStorePair{wal: walFS2, cold: coldFS2}
		p3 := sysFileStorePair{wal: walFS3, cold: coldFS3}

		e1 := mkEng(1, p1, p1, initBudget)
		e2 := mkEng(2, p2, p2, initBudget)
		var seq uint64 = 40_000
		var ids1, ids2 []ulid.ULID
		for si := 0; si < 2; si++ {
			for i := 0; i < 130; i++ {
				id := nextIDForSprig(e1.index, &seq, si)
				if _, err := e1.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("ms1-%d-%d", si, i))); err != nil {
					t.Fatalf("CreateRecord(s1): %v", err)
				}
				ids1 = append(ids1, id)
			}
		}
		for i := 0; i < 70; i++ {
			id := nextIDForSprig(e2.index, &seq, 0)
			if _, err := e2.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("ms2-%d", i))); err != nil {
				t.Fatalf("CreateRecord(s2): %v", err)
			}
			ids2 = append(ids2, id)
		}
		if err := e1.Close(); err != nil {
			t.Fatalf("Close(e1): %v", err)
		}
		if err := e2.Close(); err != nil {
			t.Fatalf("Close(e2): %v", err)
		}

		// the node reserves the 8 KiB initial index of the new shard 3 before
		// the mount starts.  shard 1 then reopens on the tight 20 KiB budget
		// and needs 24 KiB, and shard 2 reopens with its persisted state.
		restartBudget := NewRunIndexBudget(20 << 10)
		if !restartBudget.Reserve(8 << 10) {
			t.Fatalf("pre-reserve for shard 3 failed")
		}
		r1 := mkEng(1, p1, p1, restartBudget)
		if restartBudget.UsedBytes() <= restartBudget.LimitBytes() {
			t.Fatalf("expected shard 1 replay to push shared budget into overdraft: used=%d limit=%d",
				restartBudget.UsedBytes(), restartBudget.LimitBytes())
		}
		r2 := mkEng(2, p2, p2, restartBudget)
		r3 := mkEng(3, p3, p3, restartBudget, WithPreReservedRunIndexBytes(8<<10, func() {}))

		for _, id := range ids1 {
			if ok, err := r1.RecordExists(ctx, id); err != nil || !ok {
				t.Fatalf("shard 1 run missing after multi-shard restart")
			}
		}
		for _, id := range ids2 {
			if ok, err := r2.RecordExists(ctx, id); err != nil || !ok {
				t.Fatalf("shard 2 run missing after multi-shard restart")
			}
		}

		if err := r1.Close(); err != nil {
			t.Fatalf("Close(r1): %v", err)
		}
		if err := r2.Close(); err != nil {
			t.Fatalf("Close(r2): %v", err)
		}
		if err := r3.Close(); err != nil {
			t.Fatalf("Close(r3): %v", err)
		}
		if got := restartBudget.UsedBytes(); got != 0 {
			t.Fatalf("restartBudget.UsedBytes after closing all 3 shards = %d, want 0", got)
		}
	})
}

type sysFileStorePair struct {
	wal  *sim.SimFS
	cold *sim.SimFS
}

// TestResetFromColdSnapshotUnderTightBudget checks a snapshot with more live
// runs than fit in RunIndexBudget.  recovery emits the overdraft metric and
// warning, preserves the cold runs, and rejects new creates.  Close releases
// all accounted bytes.
func TestResetFromColdSnapshotUnderTightBudget(t *testing.T) {
	ctx := context.Background()
	logs := captureOverdraftWarns(t)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	srcWALFS, sharedColdFS := newTieredSimFS(sim.NewRand(0xC0DE30))

	// Populate source engine and flush 260 runs (130 per sprig -> 24 KiB index) to cold blocks.
	srcBudget := NewRunIndexBudget(64 << 10)
	src, err := New(
		WithShardID(5),
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(srcBudget),
		WithFlushAge(2*time.Second),
		WithTombstoneTTL(4*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(srcWALFS),
		WithColdStore(sharedColdFS),
	)
	if err != nil {
		t.Fatalf("New(src): %v", err)
	}
	src.stopMaintenance()

	var seq uint64 = 50_000
	coldIDs := make([]ulid.ULID, 0, 260)
	for si := 0; si < 2; si++ {
		for i := 0; i < 130; i++ {
			id := nextIDForSprig(src.index, &seq, si)
			if _, err := src.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("cold-%d-%d", si, i))); err != nil {
				t.Fatalf("CreateRecord(src %d,%d): %v", si, i, err)
			}
			coldIDs = append(coldIDs, id)
		}
	}
	clk.Advance(10 * time.Second)
	flushed, err := src.FlushAgedRuns()
	if err != nil {
		t.Fatalf("FlushAgedRuns: %v", err)
	}
	if flushed != len(coldIDs) {
		t.Fatalf("FlushAgedRuns = %d, want %d", flushed, len(coldIDs))
	}
	snapLSN := src.WALStats().DurableLSN
	if err := src.FlushDirtyForSnapshot(ctx, snapLSN, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	if err := src.Close(); err != nil {
		t.Fatalf("Close(src): %v", err)
	}

	// Open follower with a tight 12 KiB budget (initial 8 KiB fits, but 260 cold runs need 24 KiB!).
	// Start follower with an empty coldFS, then copy cold snapshot files or open directly with install marker.
	// Using a fresh WAL and copying the cold files into follColdFS simulates a snapshot install followed by ResetFromColdSnapshot.
	follWALFS, follColdFS := newTieredSimFS(sim.NewRand(0xC0DE31))
	follBudget := NewRunIndexBudget(12 << 10)
	foll, err := New(
		WithShardID(5),
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(follBudget),
		WithFlushAge(2*time.Second),
		WithTombstoneTTL(4*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(follWALFS),
		WithColdStore(follColdFS),
	)
	if err != nil {
		t.Fatalf("New(foll): %v", err)
	}
	foll.stopMaintenance()

	// Begin snapshot install before copying cold block files into follColdFS.
	if err := foll.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("foll.WipeColdAndAuxForInstall: %v", err)
	}

	// Copy cold block files from sharedColdFS into follColdFS (simulating cold snapshot transfer).
	names, err := sharedColdFS.List()
	if err != nil {
		t.Fatalf("sharedColdFS.List: %v", err)
	}
	copiedBlocks := 0
	for _, name := range names {
		if !cold.IsBlockFileName(name) {
			continue
		}
		srcFile, err := sharedColdFS.Open(name)
		if err != nil {
			t.Fatalf("open src %s: %v", name, err)
		}
		sz, err := srcFile.Size()
		if err != nil {
			_ = srcFile.Close()
			t.Fatalf("size src %s: %v", name, err)
		}
		buf := make([]byte, sz)
		if _, err := srcFile.Pread(buf, 0); err != nil {
			_ = srcFile.Close()
			t.Fatalf("read src %s: %v", name, err)
		}
		_ = srcFile.Close()

		dstFile, err := follColdFS.Open(name)
		if err != nil {
			t.Fatalf("open dst %s: %v", name, err)
		}
		if _, err := dstFile.Pwrite(buf, 0); err != nil {
			_ = dstFile.Close()
			t.Fatalf("write dst %s: %v", name, err)
		}
		if err := dstFile.Fdatasync(); err != nil {
			_ = dstFile.Close()
			t.Fatalf("sync dst %s: %v", name, err)
		}
		_ = dstFile.Close()
		copiedBlocks++
	}
	if copiedBlocks == 0 {
		t.Fatalf("expected at least one cold block file to copy")
	}
	logs.reset()

	// ResetFromColdSnapshot MUST succeed cleanly despite tight 12 KiB budget (24 KiB needed).
	foll.WriteRunCutForTest(t, snapLSN, ^uint64(0))
	if err := foll.ResetFromColdSnapshot(1, snapLSN, 0x1234); err != nil {
		t.Fatalf("ResetFromColdSnapshot under tight budget: %v", err)
	}
	foll.Unfence(1)

	if follBudget.UsedBytes() <= follBudget.LimitBytes() {
		t.Fatalf("expected follBudget overdraft: used=%d limit=%d", follBudget.UsedBytes(), follBudget.LimitBytes())
	}
	if follBudget.ReplayOverdrafts() == 0 {
		t.Fatalf("ReplayOverdrafts = 0 after ResetFromColdSnapshot overdraft")
	}
	if !follBudget.SoftPressure() {
		t.Fatalf("SoftPressure() = false after ResetFromColdSnapshot overdraft")
	}
	warnRecs := logs.snapshot()
	if len(warnRecs) == 0 {
		t.Fatalf("expected overdraft slog.Warn during ResetFromColdSnapshot")
	}
	if attrs := recordAttrsMap(warnRecs[0]); attrs["source"] != "cold_recovery" {
		t.Fatalf("warning source = %v, want cold_recovery", attrs["source"])
	}

	for i, id := range coldIDs {
		ent, ok := foll.IndexLookup(id)
		if !ok || ent.TierState() != TierCold {
			t.Fatalf("cold snapshot run %d missing or wrong tier: found=%v tier=%d", i, ok, ent.TierState())
		}
	}

	// Client creates on a full sprig MUST be shed with ErrIndexBudgetSoftLimit.
	usedAfterReset := follBudget.UsedBytes()
	_ = fillSprigUntilSoftReject(t, ctx, foll, &seq, 0, "cold-reset-shed")
	if follBudget.UsedBytes() != usedAfterReset {
		t.Fatalf("client create changed UsedBytes from %d to %d after ResetFromColdSnapshot", usedAfterReset, follBudget.UsedBytes())
	}

	verifyRunIndexInvariants(t, foll.index)
	if err := foll.Close(); err != nil {
		t.Fatalf("Close(foll): %v", err)
	}
	if got := follBudget.UsedBytes(); got != 0 {
		t.Fatalf("follBudget.UsedBytes after Close = %d, want 0", got)
	}
}

// TestRebuildFromWALUnderTightBudget verifies that RebuildFromWALAll / RebuildFromWAL
// succeeds cleanly when a peer shard uses the remaining shared budget, recording
// overdraft telemetry and preserving exact byte accounting on Close().
func TestRebuildFromWALUnderTightBudget(t *testing.T) {
	ctx := context.Background()
	logs := captureOverdraftWarns(t)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS, coldFS := newTieredSimFS(sim.NewRand(0xC0DE40))

	budget := NewRunIndexBudget(32 << 10)
	eng, err := New(
		WithShardID(9),
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(budget),
		WithTombstoneTTL(4*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(walFS),
		WithColdStore(coldFS),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	eng.stopMaintenance()

	var seq uint64 = 60_000
	ids := make([]ulid.ULID, 0, 130)
	for i := 0; i < 130; i++ {
		id := nextIDForSprig(eng.index, &seq, 0)
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("rb-%d", i))); err != nil {
			t.Fatalf("CreateRecord(%d): %v", i, err)
		}
		ids = append(ids, id)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	// Simulate another shard consuming the remaining 16 KiB so budget is at 32/32 KiB.
	// During RebuildFromWALAll, eng.index.Reset() releases 8 KiB (to 24/32 KiB), then
	// suppose peer fills another 8 KiB right before RebuildFromWALAll -> only 0 room!
	peerReservedBytes := budget.LimitBytes() - eng.index.allocatedBytes.Load()
	if !budget.Reserve(peerReservedBytes) {
		t.Fatalf("peer Reserve(%d) failed", peerReservedBytes)
	}
	// Add an additional peer reservation via ReserveAllowOverdraft to make budget strictly tight
	// even after Reset() drops eng back to 8 KiB.
	extraPeer := int64(8 << 10)
	budget.ReserveAllowOverdraft(extraPeer)
	totalPeer := peerReservedBytes + extraPeer
	logs.reset()
	beforeOverdrafts := budget.ReplayOverdrafts()

	if err := eng.RebuildFromWALAll(); err != nil {
		t.Fatalf("RebuildFromWALAll under tight budget: %v", err)
	}
	if budget.ReplayOverdrafts() <= beforeOverdrafts {
		t.Fatalf("expected RebuildFromWALAll to record replay overdraft")
	}
	if len(logs.snapshot()) == 0 {
		t.Fatalf("expected overdraft slog.Warn during RebuildFromWALAll")
	}
	for i, id := range ids {
		if ok, err := eng.RecordExists(ctx, id); err != nil || !ok {
			t.Fatalf("run %d missing after RebuildFromWALAll: ok=%v err=%v", i, ok, err)
		}
	}

	verifyRunIndexInvariants(t, eng.index)
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	budget.Release(totalPeer)
	if got := budget.UsedBytes(); got != 0 {
		t.Fatalf("budget.UsedBytes after Close+peer release = %d, want 0", got)
	}
}

// TestFreshEngineAndClientWritesStrictlyObeyBudget verifies that our replay
// overdraft support does NOT weaken initial admission for fresh engines or
// normal client CreateRecord / ReplaceIfExists (rc == nil) calls.
func TestFreshEngineAndClientWritesStrictlyObeyBudget(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	// 1. Fresh empty-disk engine whose initial footprint (8 KiB) exceeds budget (4 KiB)
	// MUST still fail with ErrIndexFull and leave 0 bytes reserved.
	walFS, coldFS := newTieredSimFS(sim.NewRand(0xC0DE50))
	tinyBudget := NewRunIndexBudget(4 << 10)
	if _, err := New(
		WithClock(clk),
		WithArenaBytes(8<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(tinyBudget),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(walFS),
		WithColdStore(coldFS),
	); !errors.Is(err, ErrIndexFull) {
		t.Fatalf("fresh engine over tiny budget = %v, want ErrIndexFull", err)
	}
	if tinyBudget.UsedBytes() != 0 || tinyBudget.ReplayOverdrafts() != 0 {
		t.Fatalf("tinyBudget after rejected fresh open: used=%d overdrafts=%d, want 0/0",
			tinyBudget.UsedBytes(), tinyBudget.ReplayOverdrafts())
	}

	// 2. Normal client CreateRecord and ReplaceIfExists (rc == nil) MUST NEVER overdraft
	// past 100% hard cap.
	exactBudget := NewRunIndexBudget(8 << 10) // exact initial footprint of 2 sprigs * 64 slots
	eng, err := New(
		WithClock(clk),
		WithArenaBytes(8<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(exactBudget),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New(exactBudget): %v", err)
	}
	defer func() { _ = eng.Close() }()

	var seq uint64 = 70_000
	for i := 0; i < 64; i++ {
		id := nextIDForSprig(eng.index, &seq, 0)
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("c-%d", i))); err != nil {
			t.Fatalf("CreateRecord into empty slot %d: %v", i, err)
		}
	}
	// 65th plain create MUST fail with ErrIndexBudgetSoftLimit.
	id65 := nextIDForSprig(eng.index, &seq, 0)
	if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id65, "c-65")); !errors.Is(err, ErrIndexBudgetSoftLimit) {
		t.Fatalf("65th plain CreateRecord = %v, want ErrIndexBudgetSoftLimit", err)
	}
	// 65th ReplaceIfExists create (migrateInternal, rc == nil) MUST fail with ErrIndexFull (never overdraft).
	migReq := testSimpleCreateReq(id65, "c-65-mig")
	migReq.ReplaceIfExists = true
	if _, err := eng.CreateRecord(ctx, migReq); !errors.Is(err, ErrIndexFull) {
		t.Fatalf("65th ReplaceIfExists CreateRecord = %v, want ErrIndexFull", err)
	}
	if exactBudget.UsedBytes() != exactBudget.LimitBytes() || exactBudget.ReplayOverdrafts() != 0 {
		t.Fatalf("client writes overdrafted budget: used=%d limit=%d overdrafts=%d",
			exactBudget.UsedBytes(), exactBudget.LimitBytes(), exactBudget.ReplayOverdrafts())
	}
}

func makeReplicatedMigrateWALRecord(eng *Engine, id ulid.ULID, lsn uint64) (wal.Record, error) {
	nowMS := eng.clock.Now().UTC().UnixMilli()
	req := testSimpleCreateReq(id, fmt.Sprintf("rep-mig-%s", id))
	req.ReplaceIfExists = true
	metaAux, err := encodeMetaAux(req.Meta.Body, metaAuxKeys{
		LocalKeys:       req.Keys.LocalKeys,
		GlobalKey:       req.Keys.GlobalKey,
		IdemExpiresAtMS: nowMS + testDefaultKeyTTL.Milliseconds(),
	})
	if err != nil {
		return wal.Record{}, err
	}
	evBytes, err := encodeEvents(req.Events)
	if err != nil {
		return wal.Record{}, err
	}
	payload, err := encodeWALMigrateRun(nowMS, req, metaAux, evBytes, nil, hdrFlagHasLiveIdem, 1)
	if err != nil {
		return wal.Record{}, err
	}
	return wal.Record{
		LSN:     lsn,
		Term:    eng.Term(),
		ShardID: eng.shardID,
		Type:    wal.RecRunOp,
		Payload: payload,
	}, nil
}

// TestApplyReplicatedAndFlushPendingOverdraftUnderTightBudget verifies that ALL
// rc != nil paths (ApplyReplicatedWithCommit for CreateRecord and
// FlushPendingReplicated for migrateInternal) are allowed to overdraft a tight
// RunIndexBudget rather than stalling follower replication with ErrIndexFull,
// and emit warnings tagged with source="replicated_apply".
func TestApplyReplicatedAndFlushPendingOverdraftUnderTightBudget(t *testing.T) {
	ctx := context.Background()
	logs := captureOverdraftWarns(t)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS, coldFS := newTieredSimFS(sim.NewRand(0xC0DE60))

	// Exact initial footprint: 2 sprigs * 64 slots = 8 KiB. Any sprig growth
	// past 64 slots exceeds the 100% hard cap.
	budget := NewRunIndexBudget(8 << 10)
	foll, err := New(
		WithShardID(11),
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(budget),
		WithCommitTracking(true),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(walFS),
		WithColdStore(coldFS),
	)
	if err != nil {
		t.Fatalf("New(foll): %v", err)
	}
	foll.stopMaintenance()

	var seq uint64 = 80_000
	// ApplyReplicatedWithCommit applies 70 RecCreateRun records into
	// sprig 0, forcing sprig 0 to double 64 -> 128 (+4 KiB overdraft).
	createIDs := make([]ulid.ULID, 0, 70)
	createRecs := make([]wal.Record, 0, 70)
	var nextLSN uint64 = 1
	_, _, _, prevHash := foll.WALState()
	for i := 0; i < 70; i++ {
		id := nextIDForSprig(foll.index, &seq, 0)
		rec, err := makeReplicatedCreateWALRecord(foll, id, nextLSN)
		if err != nil {
			t.Fatalf("makeReplicatedCreateWALRecord: %v", err)
		}
		rec.PrefixHash = wal.NextPrefixHash(prevHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
		prevHash = rec.PrefixHash
		createIDs = append(createIDs, id)
		createRecs = append(createRecs, rec)
		nextLSN++
	}
	committedAfterCreate := nextLSN - 1
	if err := foll.ApplyReplicatedWithCommit(createRecs, committedAfterCreate); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(create) under tight budget: %v", err)
	}
	if budget.OverdraftBytes() != 4<<10 || budget.ReplayOverdrafts() == 0 {
		t.Fatalf("after ApplyReplicatedWithCommit(create): over=%d count=%d, want 4096 / >0",
			budget.OverdraftBytes(), budget.ReplayOverdrafts())
	}
	recs := logs.snapshot()
	if len(recs) == 0 {
		t.Fatalf("expected overdraft slog.Warn during ApplyReplicatedWithCommit")
	}
	if attrs := recordAttrsMap(recs[0]); attrs["source"] != "replicated_apply" {
		t.Fatalf("ApplyReplicatedWithCommit warning source = %v, want replicated_apply", attrs["source"])
	}
	for i, id := range createIDs {
		if ok, err := foll.RecordExists(ctx, id); err != nil || !ok {
			t.Fatalf("replicated create run %d missing: ok=%v err=%v", i, ok, err)
		}
	}

	// buffer 70 RecMigrateRun records for sprig 1 above
	// leaderCommittedLSN so they remain in pendingReplicated, then drain them
	// via FlushPendingReplicated() (forcing sprig 1 to double 64 -> 128 via
	// migrateInternal with rc != nil -> +4 KiB additional overdraft).
	migIDs := make([]ulid.ULID, 0, 70)
	migRecs := make([]wal.Record, 0, 70)
	_, _, _, prevHash = foll.WALState()
	for i := 0; i < 70; i++ {
		id := nextIDForSprig(foll.index, &seq, 1)
		rec, err := makeReplicatedMigrateWALRecord(foll, id, nextLSN)
		if err != nil {
			t.Fatalf("makeReplicatedMigrateWALRecord: %v", err)
		}
		rec.PrefixHash = wal.NextPrefixHash(prevHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
		prevHash = rec.PrefixHash
		migIDs = append(migIDs, id)
		migRecs = append(migRecs, rec)
		nextLSN++
	}
	if err := foll.ApplyReplicatedWithCommit(migRecs, committedAfterCreate); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(buffer pending): %v", err)
	}
	if budget.OverdraftBytes() != 4<<10 {
		t.Fatalf("pending migrate records unexpectedly applied before commit/flush: over=%d", budget.OverdraftBytes())
	}
	// Advance clock past warning rate-limit window to verify FlushPendingReplicated warning tag.
	clk.Advance(10 * time.Second)
	logs.reset()
	// FlushPendingReplicated applies only committed records.
	foll.SetCommittedLSN(migRecs[len(migRecs)-1].LSN)
	if err := foll.FlushPendingReplicated(); err != nil {
		t.Fatalf("FlushPendingReplicated(migrate) under tight budget: %v", err)
	}
	if budget.OverdraftBytes() != 8<<10 {
		t.Fatalf("after FlushPendingReplicated(migrate): over=%d, want %d", budget.OverdraftBytes(), 8<<10)
	}
	recs = logs.snapshot()
	if len(recs) == 0 {
		t.Fatalf("expected overdraft slog.Warn during FlushPendingReplicated")
	}
	if attrs := recordAttrsMap(recs[0]); attrs["source"] != "replicated_apply" {
		t.Fatalf("FlushPendingReplicated warning source = %v, want replicated_apply", attrs["source"])
	}
	for i, id := range migIDs {
		if ent, ok := foll.IndexLookup(id); !ok || !ent.IsLive() {
			t.Fatalf("flushed migrate run %d missing: found=%v", i, ok)
		}
	}

	verifyRunIndexInvariants(t, foll.index)
	if err := foll.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := budget.UsedBytes(); got != 0 {
		t.Fatalf("budget.UsedBytes after Close = %d, want 0", got)
	}
}

// TestBrandNewShardRejectedAfterTransientOverdraftCleared verifies that once a
// prior transient replay overdraft has drained back to OverdraftBytes() == 0,
// the monotonic ReplayOverdrafts() > 0 counter does NOT weaken hard budget
// admission for future brand-new shards without persisted state.
func TestBrandNewShardRejectedAfterTransientOverdraftCleared(t *testing.T) {
	ctx := context.Background()
	_ = captureOverdraftWarns(t)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS1, coldFS1 := newTieredSimFS(sim.NewRand(0xC0DE70))
	walFS2, coldFS2 := newTieredSimFS(sim.NewRand(0xC0DE71))

	// Populate shard 1 with a transient burst (grow sprig 0 to 12 KiB, then
	// delete + expire so post-recovery shrink brings shard 1 back to 8 KiB).
	setupBudget := NewRunIndexBudget(64 << 10)
	e1, err := New(
		WithShardID(1),
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(setupBudget),
		WithTombstoneTTL(4*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(walFS1),
		WithColdStore(coldFS1),
	)
	if err != nil {
		t.Fatalf("New(setup): %v", err)
	}
	e1.stopMaintenance()

	var seq uint64 = 90_000
	var ids []ulid.ULID
	for i := 0; i < 130; i++ {
		id := nextIDForSprig(e1.index, &seq, 0)
		if _, err := e1.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("tr-%d", i))); err != nil {
			t.Fatalf("CreateRecord(%d): %v", i, err)
		}
		ids = append(ids, id)
	}
	clk.Advance(time.Second)
	for _, id := range ids {
		if err := engDelete(ctx, e1, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	clk.Advance(10 * time.Second)
	if err := e1.Close(); err != nil {
		t.Fatalf("Close(setup): %v", err)
	}

	// Reopen shard 1 on a 12 KiB budget: during WAL replay sprig 0 peaks at
	// 12 KiB (total 16 KiB > 12 KiB -> ReplayOverdrafts() > 0), then New()'s
	// post-recovery shrink reclaims it back to 8 KiB (OverdraftBytes() == 0).
	budget := NewRunIndexBudget(12 << 10)
	r1, err := New(
		WithShardID(1),
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(budget),
		WithTombstoneTTL(4*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(walFS1),
		WithColdStore(coldFS1),
	)
	if err != nil {
		t.Fatalf("New(reopen shard 1): %v", err)
	}
	r1.stopMaintenance()
	defer func() { _ = r1.Close() }()

	if budget.ReplayOverdrafts() == 0 {
		t.Fatalf("setup error: expected ReplayOverdrafts() > 0 after transient replay peak")
	}
	if budget.OverdraftBytes() != 0 || budget.UsedBytes() != 8<<10 {
		t.Fatalf("expected transient overdraft cleared: used=%d over=%d, want 8192/0",
			budget.UsedBytes(), budget.OverdraftBytes())
	}

	// Brand-new shard 2 (empty WAL/cold, initial footprint 8 KiB) exceeds the
	// 4 KiB remaining budget and MUST be rejected with ErrIndexFull.
	if _, err := New(
		WithShardID(2),
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(budget),
		WithTombstoneTTL(4*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
		WithWALStore(walFS2),
		WithColdStore(coldFS2),
	); !errors.Is(err, ErrIndexFull) {
		t.Fatalf("brand-new shard 2 after cleared transient overdraft = %v, want ErrIndexFull", err)
	}
	if budget.UsedBytes() != 8<<10 || budget.OverdraftBytes() != 0 {
		t.Fatalf("rejected brand-new shard mutated budget: used=%d over=%d", budget.UsedBytes(), budget.OverdraftBytes())
	}
}

// TestPreReservedRunIndexBytesHandoffAndRollback verifies atomic ownership
// handoff, delta/surplus adjustment, zero TOCTOU, and zero byte leaks across
// pre-adoption and post-adoption failure paths for WithPreReservedRunIndexBytes.
func TestPreReservedRunIndexBytesHandoffAndRollback(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	makePreReserve := func(t *testing.T, b *RunIndexBudget, bytes int64) (disarm func(), release func(), disarmed *bool) {
		t.Helper()
		if !b.Reserve(bytes) {
			t.Fatalf("Reserve(%d) failed", bytes)
		}
		var once sync.Once
		var isDisarmed bool
		disarm = func() {
			once.Do(func() {
				isDisarmed = true
			})
		}
		release = func() {
			once.Do(func() {
				b.Release(bytes)
			})
		}
		return disarm, release, &isDisarmed
	}

	t.Run("ExactMatchZeroTOCTOU", func(t *testing.T) {
		budget := NewRunIndexBudget(8 << 10) // exact 2 sprigs * 64 slots
		disarm, release, disarmed := makePreReserve(t, budget, 8<<10)
		defer release()

		// Budget is 100% full from the pre-reservation; peers cannot steal bytes.
		if budget.Reserve(1) {
			t.Fatalf("peer Reserve(1) unexpectedly succeeded while full")
		}
		eng, err := New(
			WithClock(clk),
			WithArenaBytes(8<<20),
			WithInitialMaxRuns(128),
			WithNumSprigs(2),
			WithRunIndexBudget(budget),
			WithPreReservedRunIndexBytes(8<<10, disarm),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New with exact pre-reserved bytes: %v", err)
		}
		if !*disarmed {
			t.Fatalf("expected disarm to be invoked on ownership transfer")
		}
		if eng.initCfg.preReservedRunIndexBytes != 0 || eng.initCfg.disarmPreReservedRunIndex != nil {
			t.Fatalf("expected one-shot pre-reserved fields cleared from Engine.initCfg")
		}
		// Calling release() after disarm must be a no-op.
		release()
		if got := budget.UsedBytes(); got != 8<<10 {
			t.Fatalf("UsedBytes after disarmed release = %d, want %d", got, 8<<10)
		}
		if err := eng.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := budget.UsedBytes(); got != 0 {
			t.Fatalf("UsedBytes after Close = %d, want 0", got)
		}
	})

	t.Run("PreReservedLessThanInitDeltaAndFailureBeforeAdoption", func(t *testing.T) {
		budget := NewRunIndexBudget(8 << 10)
		disarm, release, disarmed := makePreReserve(t, budget, 4<<10)
		// peer reserves the remaining 4 KiB so the 4 KiB delta cannot fit.
		if !budget.Reserve(4 << 10) {
			t.Fatalf("peer Reserve failed")
		}
		_, err := NewRunIndexWithConfig(RunIndexConfig{
			InitialRuns:       128,
			NumSprigs:         2,
			Budget:            budget,
			PreReservedBytes:  4 << 10,
			DisarmPreReserved: disarm,
		})
		if !errors.Is(err, ErrIndexFull) {
			t.Fatalf("NewRunIndexWithConfig with insufficient remaining delta = %v, want ErrIndexFull", err)
		}
		if *disarmed {
			t.Fatalf("disarm must NOT be called when reservation fails before adoption")
		}
		// Caller rollback releases its 4 KiB cleanly.
		release()
		if got := budget.UsedBytes(); got != 4<<10 {
			t.Fatalf("UsedBytes after caller rollback = %d, want %d (peer reservation only)", got, 4<<10)
		}

		// Free peer reservation and verify delta reservation + adoption succeeds.
		budget.Release(4 << 10)
		disarm2, release2, disarmed2 := makePreReserve(t, budget, 4<<10)
		defer release2()
		idx, err := NewRunIndexWithConfig(RunIndexConfig{
			InitialRuns:       128,
			NumSprigs:         2,
			Budget:            budget,
			PreReservedBytes:  4 << 10,
			DisarmPreReserved: disarm2,
		})
		if err != nil {
			t.Fatalf("NewRunIndexWithConfig(delta fits): %v", err)
		}
		if !*disarmed2 || budget.UsedBytes() != 8<<10 {
			t.Fatalf("after delta adoption: disarmed=%v used=%d, want true/8192", *disarmed2, budget.UsedBytes())
		}
		if err := idx.Close(); err != nil {
			t.Fatalf("idx.Close: %v", err)
		}
		if got := budget.UsedBytes(); got != 0 {
			t.Fatalf("UsedBytes after Close = %d, want 0", got)
		}
	})

	t.Run("PreReservedGreaterThanInitReleasesSurplus", func(t *testing.T) {
		budget := NewRunIndexBudget(16 << 10)
		disarm, release, disarmed := makePreReserve(t, budget, 12<<10)
		defer release()

		idx, err := NewRunIndexWithConfig(RunIndexConfig{
			InitialRuns:       128,
			NumSprigs:         2,
			Budget:            budget,
			PreReservedBytes:  12 << 10,
			DisarmPreReserved: disarm,
		})
		if err != nil {
			t.Fatalf("NewRunIndexWithConfig(surplus): %v", err)
		}
		if !*disarmed {
			t.Fatalf("expected disarm to be invoked on surplus adoption")
		}
		if got := budget.UsedBytes(); got != 8<<10 {
			t.Fatalf("UsedBytes after releasing 4 KiB surplus = %d, want %d", got, 8<<10)
		}
		if err := idx.Close(); err != nil {
			t.Fatalf("idx.Close: %v", err)
		}
		if got := budget.UsedBytes(); got != 0 {
			t.Fatalf("UsedBytes after Close = %d, want 0", got)
		}
	})

	t.Run("EngineFailBeforeIndexKeepsDisarmArmed", func(t *testing.T) {
		budget := NewRunIndexBudget(8 << 10)
		disarm, release, disarmed := makePreReserve(t, budget, 8<<10)
		// Missing/invalid KeyTTL fails before newRunIndexForConfig runs.
		if _, err := New(
			WithClock(clk),
			WithArenaBytes(8<<20),
			WithInitialMaxRuns(128),
			WithNumSprigs(2),
			WithRunIndexBudget(budget),
			WithPreReservedRunIndexBytes(8<<10, disarm),
		); err == nil {
			t.Fatalf("expected New without KeyTTL to fail")
		}
		if *disarmed {
			t.Fatalf("disarm must NOT be called when Engine.New fails before index creation")
		}
		release()
		if got := budget.UsedBytes(); got != 0 {
			t.Fatalf("UsedBytes after caller rollback = %d, want 0", got)
		}
	})

	t.Run("MmapFailAfterAdoptionReleasesFullBytes", func(t *testing.T) {
		budget := NewRunIndexBudget(8 << 10)
		disarm, release, disarmed := makePreReserve(t, budget, 8<<10)
		defer release()

		origMmap := runIndexMmapFn
		calls := 0
		mmapErr := errors.New("injected mmap failure")
		runIndexMmapFn = func(size int) ([]byte, error) {
			calls++
			if calls == 2 {
				return nil, mmapErr
			}
			return origMmap(size)
		}
		t.Cleanup(func() {
			runIndexMmapFn = origMmap
		})

		_, err := NewRunIndexWithConfig(RunIndexConfig{
			InitialRuns:       128,
			NumSprigs:         2,
			Budget:            budget,
			PreReservedBytes:  8 << 10,
			DisarmPreReserved: disarm,
		})
		if !errors.Is(err, mmapErr) {
			t.Fatalf("NewRunIndexWithConfig(mmap fail) = %v, want %v", err, mmapErr)
		}
		if !*disarmed {
			t.Fatalf("expected disarm to have been invoked before mmap")
		}
		// NewRunIndexWithConfig itself must have released all adopted bytes.
		if got := budget.UsedBytes(); got != 0 {
			t.Fatalf("UsedBytes after post-adoption mmap failure = %d, want 0", got)
		}
		release()
		if got := budget.UsedBytes(); got != 0 {
			t.Fatalf("UsedBytes after no-op caller release = %d, want 0", got)
		}
	})
}

// TestHasPersistedShardStateSharedNonPerShardLSNWAL verifies that a brand-new
// sibling shard sharing a non-PerShardLSN WAL with an already-active shard is
// NOT falsely treated as having persisted state (and therefore still obeys hard
// RunIndexBudget admission).
func TestHasPersistedShardStateSharedNonPerShardLSNWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS, coldFS1 := newTieredSimFS(sim.NewRand(0xC0DE80))
	_, coldFS2 := newTieredSimFS(sim.NewRand(0xC0DE81))

	// Open a shared WAL with PerShardLSN == false (default).
	sharedW, err := wal.Open(walFS, wal.WithClock(clk))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	if sharedW.PerShardLSN() {
		t.Fatalf("expected default wal.Open to have PerShardLSN() == false")
	}
	coord := wal.NewNodeWALCoordinator(sharedW, clk)
	defer func() { _ = coord.Close() }()

	budget := NewRunIndexBudget(12 << 10) // fits shard 1 (8 KiB), NOT shard 2 (+8 KiB = 16 KiB)
	e1, err := New(
		WithShardID(1),
		WithClock(clk),
		WithArenaBytes(8<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(budget),
		WithKeyTTL(testDefaultKeyTTL),
		WithSharedWAL(coord),
		WithColdStore(coldFS1),
	)
	if err != nil {
		t.Fatalf("New(shard 1): %v", err)
	}
	e1.stopMaintenance()
	defer func() { _ = e1.Close() }()

	id := makeDeterministicULID(100_001)
	if _, err := e1.CreateRecord(ctx, testSimpleCreateReq(id, "shared-wal-s1")); err != nil {
		t.Fatalf("CreateRecord(shard 1): %v", err)
	}
	if sharedW.DurableLSN() == 0 {
		t.Fatalf("expected shared WAL DurableLSN > 0 after shard 1 write")
	}

	if !hasPersistedShardState(1, sharedW, coldFS1) {
		t.Fatalf("hasPersistedShardState(shard 1) = false, want true")
	}
	if hasPersistedShardState(2, sharedW, coldFS2) {
		t.Fatalf("hasPersistedShardState(brand-new shard 2) = true on shared non-PerShardLSN WAL, want false")
	}
	// Legacy standalone shard 0 fallback remains true when !PerShardLSN && DurableLSN > 0.
	if !hasPersistedShardState(0, sharedW, nil) {
		t.Fatalf("hasPersistedShardState(legacy shard 0) = false, want true")
	}

	// Opening brand-new shard 2 on the same shared WAL and 12 KiB budget MUST
	// fail with ErrIndexFull (no false initial overdraft).
	if _, err := New(
		WithShardID(2),
		WithClock(clk),
		WithArenaBytes(8<<20),
		WithInitialMaxRuns(128),
		WithNumSprigs(2),
		WithRunIndexBudget(budget),
		WithKeyTTL(testDefaultKeyTTL),
		WithSharedWAL(coord),
		WithColdStore(coldFS2),
	); !errors.Is(err, ErrIndexFull) {
		t.Fatalf("New(brand-new shard 2 on shared non-PerShardLSN WAL) = %v, want ErrIndexFull", err)
	}
	if budget.UsedBytes() != 8<<10 || budget.ReplayOverdrafts() != 0 {
		t.Fatalf("rejected shard 2 mutated budget: used=%d overdrafts=%d, want 8192/0",
			budget.UsedBytes(), budget.ReplayOverdrafts())
	}
}
