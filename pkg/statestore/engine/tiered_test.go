package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func newTieredSimFS(rng *sim.Rand) (walFS, coldFS *sim.SimFS) {
	walFS = sim.NewSimFS(rng.Derive("wal"))
	coldFS = sim.NewSimFS(rng.Derive("cold"))
	coldFS.SetRequireAlignedIO(cold.PageSize)
	return walFS, coldFS
}

// processClock wraps a shared *sim.SimClock for a single simulated OS process
// so Kill() cancels all pending timers (such as WAL's T_wal flush timer) upon
// power loss while keeping the shared global SimClock advancing cleanly.
type processClock struct {
	parent *sim.SimClock
	mu     sync.Mutex
	killed bool
	timers []sys.Timer
}

func newProcessClock(parent *sim.SimClock) *processClock {
	return &processClock{parent: parent}
}

func (c *processClock) Now() time.Time         { return c.parent.Now() }
func (c *processClock) NowMS() int64           { return c.parent.NowMS() }
func (c *processClock) MonoNow() time.Duration { return c.parent.MonoNow() }

func (c *processClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	c.mu.Lock()
	if c.killed {
		c.mu.Unlock()
		return noopSimTimer{}
	}
	t := c.parent.AfterFunc(d, func() {
		c.mu.Lock()
		dead := c.killed
		c.mu.Unlock()
		if dead {
			return
		}
		fn()
	})
	c.timers = append(c.timers, t)
	c.mu.Unlock()
	return t
}

func (c *processClock) Kill() {
	c.mu.Lock()
	c.killed = true
	timers := c.timers
	c.timers = nil
	c.mu.Unlock()
	for _, t := range timers {
		t.Stop()
	}
}

type noopSimTimer struct{}

func (noopSimTimer) Stop() bool               { return false }
func (noopSimTimer) Reset(time.Duration) bool { return false }

// hardCrash simulates true abrupt power loss: stops all process timers, drops /
// reorders / tears unflushed SimFS buffers, and abandons the Engine's mmap
// arenas WITHOUT calling Close() (asserting zero post-crash writes to disk).
// it stops the background workers first, so no flusher pass writes across the
// crash.
func hardCrash(t *testing.T, eng *Engine, pclk *processClock, walFS, coldFS *sim.SimFS, mode sim.PowerLossMode) {
	t.Helper()
	if pclk != nil {
		pclk.Kill()
	}
	eng.stopMaintenance()
	walFS.Crash(mode)
	var coldBefore int64
	if coldFS != nil {
		coldFS.Crash(mode)
		coldBefore = coldFS.Stats().BytesWritten
	}
	walBefore := walFS.Stats().BytesWritten
	eng.AbandonAfterCrash()
	var coldAfter int64
	if coldFS != nil {
		coldAfter = coldFS.Stats().BytesWritten
	}
	if walFS.Stats().BytesWritten != walBefore || coldAfter != coldBefore {
		t.Fatalf("AbandonAfterCrash wrote after power loss: wal +%d B, cold +%d B",
			walFS.Stats().BytesWritten-walBefore,
			coldAfter-coldBefore)
	}
}

func makeTieredID(rng *sim.Rand, clock *sim.SimClock, acct, env, app, fn uuid.UUID) statev2.ID {
	return statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: fn,
		Tenant: statev2.Tenant{
			AppID:     app,
			EnvID:     env,
			AccountID: acct,
		},
	}
}

func makeJSONString(size int, fill byte) []byte {
	if size < 2 {
		size = 2
	}
	b := make([]byte, size)
	b[0] = '"'
	b[size-1] = '"'
	for i := 1; i < size-1; i++ {
		b[i] = fill + byte(i%26)
	}
	return b
}

func makeIncompressibleJSONString(rng *sim.Rand, size int) []byte {
	const hexChars = "0123456789abcdef"
	if size < 2 {
		size = 2
	}
	b := make([]byte, size)
	b[0] = '"'
	b[size-1] = '"'
	for i := 1; i < size-1; i++ {
		b[i] = hexChars[rng.IntN(len(hexChars))]
	}
	return b
}

func normalizeInboxWaitSet(ws statev2.InboxWaitSet) statev2.InboxWaitSet {
	if len(ws.Waits) == 0 {
		ws.Waits = nil
	}
	if len(ws.Closed) == 0 {
		ws.Closed = nil
	}
	if len(ws.Answered) == 0 {
		ws.Answered = nil
	}
	return ws
}

func drainColdDefrag(t *testing.T, eng *Engine) (int, int) {
	t.Helper()
	blocks := 0
	deltas := 0
	for i := 0; i < 128; i++ {
		res, err := eng.DefragStep()
		if errors.Is(err, cold.ErrNoEligibleBlock) {
			return blocks, deltas
		}
		if err != nil {
			t.Fatalf("DefragStep(%d): %v", i, err)
		}
		blocks++
		deltas += res.DeltasRelocated
	}
	t.Fatalf("drainColdDefrag did not converge after 128 steps")
	return blocks, deltas
}

func quiesceAndVerifyConservation(t *testing.T, eng *Engine) {
	t.Helper()
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	drainColdDefrag(t, eng)
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		eng.tombMu.Lock()
		unp := len(eng.unpersistedColdDeletes)
		eng.tombMu.Unlock()
		t.Fatalf("VerifyConservation: %v (cpLSN=%d unpersistedColdDeletes=%d cold=%+v wal=%+v)", err, eng.CheckpointLSN(), unp, eng.ColdStats(), eng.WALStats())
	}
}

// TestTieredConformanceWithWALAndCold runs the full deterministic v2.RunService
// conformance suite against a WAL+Cold-backed Engine (with strict 4 KiB
// O_DIRECT alignment enforced on coldFS) and verifies exact resource
// conservation at quiescence.
func TestTieredConformanceWithWALAndCold(t *testing.T) {
	factory := func(t *testing.T, clock *sim.SimClock, rng *sim.Rand, pd sim.PauseDeleteRecorder) statev2.RunService {
		t.Helper()
		walFS, coldFS := newTieredSimFS(rng)
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithMaxRuns(4096),
			WithPoisonOnFree(true),
			WithPauseDeleter(pd),
			WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		t.Cleanup(func() {
			if err := eng.Close(); err != nil {
				t.Errorf("engine.Close: %v", err)
			}
		})
		return eng
	}
	sim.RunConformance(t, factory)

	t.Run("QuiescenceConservationAfterColdLifecycle", func(t *testing.T) {
		ctx := context.Background()
		clock := sim.NewSimClock(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(7701)
		walFS, coldFS := newTieredSimFS(rng)
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
		var ids []statev2.ID
		for i := 0; i < 12; i++ {
			id := makeTieredID(rng, clock, acct, env, app, fn)
			if _, err := eng.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     id,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("conf-%d", i)}),
				},
				Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"e","i":%d}`, i))},
			}); err != nil {
				t.Fatalf("Create %d: %v", i, err)
			}
			if _, err := eng.SaveStep(ctx, id, "s1", makeJSONString(8<<10, 'a')); err != nil {
				t.Fatalf("SaveStep %d: %v", i, err)
			}
			if i%2 == 0 {
				if err := eng.FlushRun(id.RunID); err != nil {
					t.Fatalf("FlushRun %d: %v", i, err)
				}
			}
			if i%4 == 0 {
				// Wakeup cold run into TierColdWithHotDelta.
				if _, err := eng.SaveStep(ctx, id, "s2", makeJSONString(4<<10, 'b')); err != nil {
					t.Fatalf("SaveStep wakeup %d: %v", i, err)
				}
			}
			ids = append(ids, id)
		}
		for _, id := range ids {
			if err := eng.Delete(ctx, id); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}
		quiesceAndVerifyConservation(t, eng)
	})
}

// TestTieredHotFlushColdOnePreadWakeupDeltaDefragDelete exercises the full
// normal-run tiered lifecycle:
//   - Create with Events, Steps, StepInputs, Pending, Defers, Inbox
//   - FlushRun -> AllocatedHotChunks == 0
//   - Cold LoadMetadata -> exact 1 x 4 KiB Pread (BytesRead == 4096)
//   - Wakeup SaveStep -> TierColdWithHotDelta
//   - Idempotent (ErrIdempotentResponse) & Duplicate (ErrDuplicateResponse)
//     against a step residing in the immutable cold base
//   - SetDeferStatus(Aborted) -> FlushRun delta back to cold -> DefragStep
//   - Delete -> FlushTombstones -> Defrag -> VerifyConservation == 0 leaks
func TestTieredHotFlushColdOnePreadWakeupDeltaDefragDelete(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7702)
	walFS, coldFS := newTieredSimFS(rng)

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(32<<20),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	id := makeTieredID(rng, clock, acct, env, app, fn)

	s1Data := []byte(`{"result":"step-one"}`)
	s2Data := []byte(`{"result":"step-two"}`)
	in1Data := []byte(`{"arg":123}`)
	evtData := json.RawMessage(`{"name":"order/created","data":{"id":42}}`)

	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 3,
				RequestVersion:  1,
				Idempotency:     "norm-lifecycle-idem",
				HasAI:           true,
			}),
		},
		Events: []json.RawMessage{evtData},
		Steps: []state.MemoizedStep{
			{ID: "s1", Data: json.RawMessage(s1Data)},
		},
		StepInputs: []state.MemoizedStep{
			{ID: "in1", Data: json.RawMessage(in1Data)},
		},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := eng.SaveStep(ctx, id, "s2", s2Data); err != nil {
		t.Fatalf("SaveStep s2: %v", err)
	}
	if err := eng.SavePending(ctx, id, []string{"p1", "p2"}); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	if err := eng.SaveDefer(ctx, id, statev2.Defer{
		FnSlug:         "app-fn-defer",
		HashedID:       "d1",
		ScheduleStatus: enums.DeferStatusAfterRun,
		Input:          json.RawMessage(`{"x":1}`),
		Meta:           json.RawMessage(`{"k":"v"}`),
	}); err != nil {
		t.Fatalf("SaveDefer d1: %v", err)
	}
	if err := eng.SaveDefer(ctx, id, statev2.Defer{
		FnSlug:         "app-fn-defer2",
		HashedID:       "d2",
		ScheduleStatus: enums.DeferStatusScheduled,
		Input:          json.RawMessage(`{"x":2}`),
	}); err != nil {
		t.Fatalf("SaveDefer d2: %v", err)
	}
	if _, err := eng.RecordInboxWait(ctx, id, statev2.InboxWait{
		ID:    "w1",
		Inbox: "orders",
	}); err != nil {
		t.Fatalf("RecordInboxWait: %v", err)
	}
	if _, err := eng.SaveInboxMessage(ctx, id, statev2.InboxMessage{
		Inbox:  "orders",
		StepID: "m1",
		Value:  []byte(`{"inngest/inbox":"orders","msg":"hi"}`),
	}); err != nil {
		t.Fatalf("SaveInboxMessage: %v", err)
	}

	preFlushState, err := eng.LoadState(ctx, id)
	if err != nil {
		t.Fatalf("LoadState pre-flush: %v", err)
	}
	preFlushPending, err := eng.LoadPending(ctx, id)
	if err != nil {
		t.Fatalf("LoadPending pre-flush: %v", err)
	}
	preFlushDefers, err := eng.LoadDefers(ctx, id)
	if err != nil {
		t.Fatalf("LoadDefers pre-flush: %v", err)
	}
	preFlushInbox, err := eng.LoadInboxWaits(ctx, id)
	if err != nil {
		t.Fatalf("LoadInboxWaits pre-flush: %v", err)
	}

	// FlushRun to cold and verify 0 hot chunks remain.
	if err := eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	ent, ok := eng.IndexLookup(id.RunID)
	if !ok || ent.TierState != TierCold {
		t.Fatalf("after FlushRun: ok=%v TierState=%d, want TierCold", ok, ent.TierState)
	}
	if rs := eng.ResourceStats(); rs.AllocatedHotChunks != 0 {
		t.Fatalf("after FlushRun: AllocatedHotChunks=%d, want 0", rs.AllocatedHotChunks)
	}

	// Verify Cold LoadMetadata executes EXACTLY 1 x 4 KiB Pread!
	fsBefore := coldFS.Stats()
	csBefore := eng.ColdStats()
	coldMD, err := eng.LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("cold LoadMetadata: %v", err)
	}
	fsAfter := coldFS.Stats()
	csAfter := eng.ColdStats()
	if gotBytes := fsAfter.BytesRead - fsBefore.BytesRead; gotBytes != cold.PageSize {
		t.Fatalf("cold LoadMetadata BytesRead=%d, want exact 1 x 4 KiB (%d)", gotBytes, cold.PageSize)
	}
	if gotPreads := csAfter.PreadCount - csBefore.PreadCount; gotPreads != 1 {
		t.Fatalf("cold LoadMetadata PreadCount=%d, want 1", gotPreads)
	}
	if !reflect.DeepEqual(coldMD, preFlushState.Metadata) {
		t.Fatalf("cold LoadMetadata mismatch:\ngot:  %+v\nwant: %+v", coldMD, preFlushState.Metadata)
	}

	// Verify all cold read APIs match pre-flush state exactly.
	coldSt, err := eng.LoadState(ctx, id)
	if err != nil {
		t.Fatalf("cold LoadState: %v", err)
	}
	if !reflect.DeepEqual(coldSt, preFlushState) {
		t.Fatalf("cold LoadState mismatch:\ngot:  %+v\nwant: %+v", coldSt, preFlushState)
	}
	if gotP, err := eng.LoadPending(ctx, id); err != nil || !reflect.DeepEqual(gotP, preFlushPending) {
		t.Fatalf("cold LoadPending = (%v, %v), want %v", gotP, err, preFlushPending)
	}
	if gotD, err := eng.LoadDefers(ctx, id); err != nil || !reflect.DeepEqual(gotD, preFlushDefers) {
		t.Fatalf("cold LoadDefers = (%v, %v), want %v", gotD, err, preFlushDefers)
	}
	if gotI, err := eng.LoadInboxWaits(ctx, id); err != nil || !reflect.DeepEqual(gotI, preFlushInbox) {
		t.Fatalf("cold LoadInboxWaits = (%+v, %v), want %+v", gotI, err, preFlushInbox)
	}

	// Wakeup via SaveStep -> TierColdWithHotDelta.
	s3Data := []byte(`{"result":"step-three-wakeup"}`)
	hasPend, err := eng.SaveStep(ctx, id, "p1", s3Data)
	if err != nil || !hasPend {
		t.Fatalf("wakeup SaveStep(p1) = (%v, %v), want (true, nil)", hasPend, err)
	}
	ent, ok = eng.IndexLookup(id.RunID)
	if !ok || ent.TierState != TierColdWithHotDelta {
		t.Fatalf("after wakeup: ok=%v TierState=%d, want TierColdWithHotDelta", ok, ent.TierState)
	}

	// Verify idempotent & duplicate SaveStep against step "s1" stored ONLY in cold base!
	hasPend, err = eng.SaveStep(ctx, id, "s1", s1Data)
	if !errors.Is(err, statev2.ErrIdempotentResponse) || !hasPend {
		t.Fatalf("idempotent SaveStep(s1 in cold base) = (%v, %v), want (true, ErrIdempotentResponse)", hasPend, err)
	}
	hasPend, err = eng.SaveStep(ctx, id, "s1", []byte(`{"result":"CONFLICT"}`))
	if !errors.Is(err, statev2.ErrDuplicateResponse) || hasPend {
		t.Fatalf("duplicate SaveStep(s1 in cold base) = (%v, %v), want (false, ErrDuplicateResponse)", hasPend, err)
	}

	// Verify SaveStep replacing a StepInput ("in1") residing in cold base adjusts StateSize accurately.
	mdBeforeIn1, err := eng.LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("LoadMetadata before in1 output: %v", err)
	}
	in1Out := []byte(`{"output":"replaced-step-input-output"}`)
	if _, err := eng.SaveStep(ctx, id, "in1", in1Out); err != nil {
		t.Fatalf("SaveStep(in1): %v", err)
	}
	mdAfterIn1, err := eng.LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("LoadMetadata after in1 output: %v", err)
	}
	wantStateSize := mdBeforeIn1.Metrics.StateSize + len(in1Out) - len(in1Data)
	if mdAfterIn1.Metrics.StateSize != wantStateSize {
		t.Fatalf("StateSize after replacing cold StepInput = %d, want %d", mdAfterIn1.Metrics.StateSize, wantStateSize)
	}

	// SetDeferStatus(Aborted) on cold-materialized defer.
	if err := eng.SetDeferStatus(ctx, id, "d1", enums.DeferStatusAborted); err != nil {
		t.Fatalf("SetDeferStatus: %v", err)
	}

	// Flush delta back to cold and verify 0 hot chunks again.
	if err := eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun delta: %v", err)
	}
	ent, ok = eng.IndexLookup(id.RunID)
	if !ok || ent.TierState != TierCold {
		t.Fatalf("after delta FlushRun: ok=%v TierState=%d, want TierCold", ok, ent.TierState)
	}
	if rs := eng.ResourceStats(); rs.AllocatedHotChunks != 0 {
		t.Fatalf("after delta FlushRun: AllocatedHotChunks=%d, want 0", rs.AllocatedHotChunks)
	}

	// Seal active block and defrag to relocate live cold run.
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	res, err := eng.DefragStep()
	if err != nil {
		t.Fatalf("DefragStep: %v", err)
	}
	if res.RecordsRelocated < 1 {
		t.Fatalf("expected live run relocated by DefragStep, got %+v", res)
	}

	// Verify state after delta flush + defrag.
	afterDefragSt, err := eng.LoadState(ctx, id)
	if err != nil {
		t.Fatalf("LoadState after defrag: %v", err)
	}
	if string(afterDefragSt.Steps["s1"]) != string(s1Data) ||
		string(afterDefragSt.Steps["s2"]) != string(s2Data) ||
		string(afterDefragSt.Steps["p1"]) != string(s3Data) ||
		string(afterDefragSt.Steps["in1"]) != string(in1Out) {
		t.Fatalf("steps mismatch after defrag: %+v", afterDefragSt.Steps)
	}
	afterDefragDefers, err := eng.LoadDefers(ctx, id)
	if err != nil {
		t.Fatalf("LoadDefers after defrag: %v", err)
	}
	if afterDefragDefers["d1"].ScheduleStatus != enums.DeferStatusAborted {
		t.Fatalf("d1 status = %v, want Aborted", afterDefragDefers["d1"].ScheduleStatus)
	}
	if afterDefragDefers["d2"].ScheduleStatus != enums.DeferStatusScheduled {
		t.Fatalf("d2 status = %v, want Scheduled", afterDefragDefers["d2"].ScheduleStatus)
	}
	afterDefragPend, err := eng.LoadPending(ctx, id)
	if err != nil || !reflect.DeepEqual(afterDefragPend, []string{"p2"}) {
		t.Fatalf("LoadPending after defrag = (%v, %v), want [p2]", afterDefragPend, err)
	}

	// Delete -> FlushTombstones -> Defrag -> VerifyConservation (0 leaks).
	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	quiesceAndVerifyConservation(t, eng)
}

// TestTieredLargeRunSpannedJumboWakeupDefragConservation verifies Plan §10 #2:
//   - Large run with a 5 MiB spanned step -> FlushRun to cold (Jumbo blocks + Manifest)
//   - Cold LoadMetadata = exact 1 x 4 KiB Pread
//   - Wakeup & append 32 KB step -> FlushRun delta (Jumbo blocks NOT rewritten!)
//   - Fill/seal delta block + delete filler runs -> DefragStep relocates
//     DeltaSegment & updates Manifest
//   - LoadState, LoadSteps, LoadStepsWithIDs 100% bit-identical
//   - Delete -> defrag -> AllocatedJumboBlocks == 0, AllocatedHotChunks == 0
func TestTieredLargeRunSpannedJumboWakeupDefragConservation(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 5, 3, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7703)
	walFS, coldFS := newTieredSimFS(rng)

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(64<<20),
		WithMaxOverflowBytes(0),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(4<<20)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	id := makeTieredID(rng, clock, acct, env, app, fn)

	bigStep := makeJSONString(5<<20, 'A') // 5 MiB spanned step -> spans 2 Jumbo 4 MiB blocks
	smallStep := []byte(`{"small":"init"}`)
	deltaStep := makeJSONString(32<<10, 'D') // 32 KiB delta step

	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 9, Idempotency: "jumbo-5m"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"jumbo/start"}`)},
		Steps:  []state.MemoizedStep{{ID: "init", Data: json.RawMessage(smallStep)}},
	}); err != nil {
		t.Fatalf("Create large run: %v", err)
	}
	if _, err := eng.SaveStep(ctx, id, "big-5m", bigStep); err != nil {
		t.Fatalf("SaveStep big-5m: %v", err)
	}

	// FlushRun -> Manifest + Jumbo blocks.
	if err := eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun large run: %v", err)
	}
	ent, ok := eng.IndexLookup(id.RunID)
	if !ok || ent.TierState != TierCold {
		t.Fatalf("expected TierCold, got ok=%v state=%d", ok, ent.TierState)
	}
	if !cold.ColdLoc(ent.ColdLoc).IsManifest() {
		t.Fatalf("expected Manifest ColdLoc for 5 MiB run, got %x", ent.ColdLoc)
	}
	rs := eng.ResourceStats()
	if rs.AllocatedHotChunks != 0 {
		t.Fatalf("AllocatedHotChunks=%d after flush, want 0", rs.AllocatedHotChunks)
	}
	if rs.AllocatedJumboBlocks < 2 {
		t.Fatalf("AllocatedJumboBlocks=%d for 5 MiB step, want >= 2", rs.AllocatedJumboBlocks)
	}
	initialJumbos := rs.AllocatedJumboBlocks

	// Cold LoadMetadata = exact 1 x 4 KiB Pread!
	fsBefore := coldFS.Stats()
	mdCold, err := eng.LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("cold LoadMetadata large run: %v", err)
	}
	if got := coldFS.Stats().BytesRead - fsBefore.BytesRead; got != cold.PageSize {
		t.Fatalf("cold LoadMetadata large run BytesRead=%d, want %d", got, cold.PageSize)
	}
	if mdCold.Metrics.StepCount != 2 {
		t.Fatalf("cold LoadMetadata StepCount=%d, want 2", mdCold.Metrics.StepCount)
	}

	// Wakeup & append 32 KiB step -> FlushRun delta -> verify Jumbo blocks NOT rewritten!
	if _, err := eng.SaveStep(ctx, id, "delta-32k", deltaStep); err != nil {
		t.Fatalf("wakeup SaveStep delta-32k: %v", err)
	}
	fsWriteBefore := coldFS.Stats().BytesWritten
	if err := eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun delta: %v", err)
	}
	deltaBytesWritten := coldFS.Stats().BytesWritten - fsWriteBefore
	if deltaBytesWritten >= 256<<10 {
		t.Fatalf("delta FlushRun wrote %d bytes; expected < 256 KiB (Jumbo blocks must NOT be rewritten!)", deltaBytesWritten)
	}
	if gotJumbos := eng.ResourceStats().AllocatedJumboBlocks; gotJumbos != initialJumbos {
		t.Fatalf("AllocatedJumboBlocks changed across delta flush: %d -> %d", initialJumbos, gotJumbos)
	}

	// Add filler runs into the same standard block as the DeltaSegment, flush,
	// seal, and delete filler runs so the delta block becomes sparse (< 50% live).
	var fillers []statev2.ID
	fillerPayload := makeJSONString(64<<10, 'F')
	for i := 0; i < 6; i++ {
		fid := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     fid,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"filler"}`)},
		}); err != nil {
			t.Fatalf("Create filler %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, fid, "f", fillerPayload); err != nil {
			t.Fatalf("SaveStep filler %d: %v", i, err)
		}
		if err := eng.FlushRun(fid.RunID); err != nil {
			t.Fatalf("FlushRun filler %d: %v", i, err)
		}
		fillers = append(fillers, fid)
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	for _, fid := range fillers {
		if err := eng.Delete(ctx, fid); err != nil {
			t.Fatalf("Delete filler: %v", err)
		}
	}
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}

	// DefragStep relocates DeltaSegment & updates Manifest!
	defraggedBlocks, deltasRelocated := drainColdDefrag(t, eng)
	if defraggedBlocks == 0 || deltasRelocated < 1 {
		t.Fatalf("expected DeltaSegment relocation during defrag, got blocks=%d deltas=%d", defraggedBlocks, deltasRelocated)
	}

	// Verify LoadState, LoadSteps, LoadStepsWithIDs are 100% bit-identical!
	st, err := eng.LoadState(ctx, id)
	if err != nil {
		t.Fatalf("LoadState after defrag: %v", err)
	}
	if !bytes.Equal(st.Steps["init"], smallStep) ||
		!bytes.Equal(st.Steps["big-5m"], bigStep) ||
		!bytes.Equal(st.Steps["delta-32k"], deltaStep) {
		t.Fatalf("LoadState step mismatch after DeltaSegment defrag")
	}
	if !reflect.DeepEqual(st.Metadata.Stack, []string{"init", "big-5m", "delta-32k"}) {
		t.Fatalf("Stack mismatch after defrag: %v", st.Metadata.Stack)
	}

	stepsAll, err := eng.LoadSteps(ctx, id)
	if err != nil {
		t.Fatalf("LoadSteps after defrag: %v", err)
	}
	if !bytes.Equal(stepsAll["big-5m"], bigStep) || !bytes.Equal(stepsAll["delta-32k"], deltaStep) {
		t.Fatalf("LoadSteps mismatch after defrag")
	}

	stepsSubset, err := eng.LoadStepsWithIDs(ctx, id, []string{"big-5m", "delta-32k", "missing"})
	if err != nil {
		t.Fatalf("LoadStepsWithIDs after defrag: %v", err)
	}
	if len(stepsSubset) != 2 || !bytes.Equal(stepsSubset["big-5m"], bigStep) || !bytes.Equal(stepsSubset["delta-32k"], deltaStep) {
		t.Fatalf("LoadStepsWithIDs mismatch after defrag: len=%d", len(stepsSubset))
	}

	// Cold LoadMetadata STILL 1 x 4 KiB Pread after defrag!
	fsBefore = coldFS.Stats()
	if _, err := eng.LoadMetadata(ctx, id); err != nil {
		t.Fatalf("LoadMetadata after defrag: %v", err)
	}
	if got := coldFS.Stats().BytesRead - fsBefore.BytesRead; got != cold.PageSize {
		t.Fatalf("LoadMetadata after defrag BytesRead=%d, want %d", got, cold.PageSize)
	}

	// Delete large run -> defrag -> 0 Jumbo blocks, 0 hot chunks, 0 cold blocks!
	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete large run: %v", err)
	}
	quiesceAndVerifyConservation(t, eng)
	if rs := eng.ResourceStats(); rs.AllocatedJumboBlocks != 0 || rs.AllocatedHotChunks != 0 || rs.AllocatedColdBlocks != 0 {
		t.Fatalf("leaked resources after large run delete: %+v", rs)
	}
}

// TestTieredWALCrashRecoveryFuzz runs 5 deterministic seeds x 260 ops
// interleaving ALL v2.RunService mutations, FlushAgedRuns, DefragStep,
// ReclaimWAL, and repeated SimFS.Crash across PowerLossDropAll,
// PowerLossReorderSubset, and PowerLossTornPage + full Engine reopen/recovery,
// asserting 100% exact parity against sim.Oracle on every acknowledged
// operation and 0 resource leaks at quiescence.
func TestTieredWALCrashRecoveryFuzz(t *testing.T) {
	seeds := []uint64{101, 2026, 4242, 9001, 0xBEEF5}
	crashModes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}

	sameErr := func(a, b error) bool {
		if a == nil && b == nil {
			return true
		}
		if a == nil || b == nil {
			return false
		}
		for _, target := range []error{
			statev2.ErrRunNotFound,
			state.ErrEventNotFound,
			state.ErrIdentifierExists,
			state.ErrIdentifierTombstone,
			statev2.ErrDuplicateResponse,
			statev2.ErrIdempotentResponse,
			statev2.ErrDeferLimitExceeded,
			statev2.ErrDeferInputAggregateExceeded,
			statev2.ErrInboxClosed,
			statev2.ErrInboxStepsFull,
			statev2.ErrInboxStateFull,
		} {
			if errors.Is(a, target) || errors.Is(b, target) {
				return errors.Is(a, target) && errors.Is(b, target)
			}
		}
		return a.Error() == b.Error()
	}

	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			ctx := context.Background()
			rng := sim.NewRand(seed)
			clock := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
			walFS, coldFS := newTieredSimFS(rng)
			oracle := sim.NewOracle(clock, nil)

			var curPClk *processClock
			openEngine := func() *Engine {
				curPClk = newProcessClock(clock)
				eng, err := New(
					WithClock(curPClk),
					WithArenaBytes(32<<20),
					WithMaxRuns(2048),
					WithPoisonOnFree(true),
					WithFlushAge(20*time.Second),
					WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
					WithColdStore(coldFS, cold.WithSyncIO(true)),
				)
				if err != nil {
					t.Fatalf("seed=%d New/Recover: %v", seed, err)
				}
				return eng
			}

			eng := openEngine()
			defer func() {
				if eng != nil {
					_ = eng.Close()
				}
			}()

			acct := rng.NewUUID()
			env := rng.NewUUID()
			app := rng.NewUUID()
			fn1 := rng.NewUUID()
			fn2 := rng.NewUUID()

			type trackedRun struct {
				id       statev2.ID
				idemKey  string
				live     bool
				stepIDs  []string
				deferIDs []string
				waitIDs  []string
			}
			var runs []*trackedRun
			type activeClaim struct {
				o statev2.FinalizationClaim
				e statev2.FinalizationClaim
			}
			var claims []activeClaim

			assertRunParity := func(step int, label string, id statev2.ID, idemKey string, stepIDs []string) {
				t.Helper()
				oEx, oErr := oracle.Exists(ctx, id)
				eEx, eErr := eng.Exists(ctx, id)
				if !sameErr(oErr, eErr) || oEx != eEx {
					t.Fatalf("seed=%d op=%d [%s] Exists(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oEx, oErr, eEx, eErr)
				}

				oMD, oErr := oracle.LoadMetadata(ctx, id)
				eMD, eErr := eng.LoadMetadata(ctx, id)
				if !sameErr(oErr, eErr) || (oErr == nil && !reflect.DeepEqual(oMD, eMD)) {
					t.Fatalf("seed=%d op=%d [%s] LoadMetadata(%s):\noracle=(%+v,%v)\nengine=(%+v,%v)",
						seed, step, label, id.RunID, oMD, oErr, eMD, eErr)
				}

				oSt, oErr := oracle.LoadState(ctx, id)
				eSt, eErr := eng.LoadState(ctx, id)
				if !sameErr(oErr, eErr) || (oErr == nil && !reflect.DeepEqual(oSt, eSt)) {
					t.Fatalf("seed=%d op=%d [%s] LoadState(%s):\noracle=(%+v,%v)\nengine=(%+v,%v)",
						seed, step, label, id.RunID, oSt, oErr, eSt, eErr)
				}

				oEv, oErr := oracle.LoadEvents(ctx, id)
				eEv, eErr := eng.LoadEvents(ctx, id)
				if !sameErr(oErr, eErr) || (oErr == nil && !reflect.DeepEqual(oEv, eEv)) {
					t.Fatalf("seed=%d op=%d [%s] LoadEvents(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oEv, oErr, eEv, eErr)
				}

				oSteps, oErr := oracle.LoadSteps(ctx, id)
				eSteps, eErr := eng.LoadSteps(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oSteps, eSteps) {
					t.Fatalf("seed=%d op=%d [%s] LoadSteps(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oSteps, oErr, eSteps, eErr)
				}

				if len(stepIDs) > 0 {
					q := append([]string(nil), stepIDs...)
					q = append(q, "nonexistent")
					oSub, oErr := oracle.LoadStepsWithIDs(ctx, id, q)
					eSub, eErr := eng.LoadStepsWithIDs(ctx, id, q)
					if !sameErr(oErr, eErr) || !reflect.DeepEqual(oSub, eSub) {
						t.Fatalf("seed=%d op=%d [%s] LoadStepsWithIDs(%s): oracle=(%v,%v) engine=(%v,%v)",
							seed, step, label, id.RunID, oSub, oErr, eSub, eErr)
					}
				}

				oIn, oErr := oracle.LoadStepInputs(ctx, id)
				eIn, eErr := eng.LoadStepInputs(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oIn, eIn) {
					t.Fatalf("seed=%d op=%d [%s] LoadStepInputs(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oIn, oErr, eIn, eErr)
				}

				oStack, oErr := oracle.LoadStack(ctx, id)
				eStack, eErr := eng.LoadStack(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oStack, eStack) {
					t.Fatalf("seed=%d op=%d [%s] LoadStack(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oStack, oErr, eStack, eErr)
				}

				oPend, oErr := oracle.LoadPending(ctx, id)
				ePend, eErr := eng.LoadPending(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oPend, ePend) {
					t.Fatalf("seed=%d op=%d [%s] LoadPending(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oPend, oErr, ePend, eErr)
				}

				oDef, oErr := oracle.LoadDefers(ctx, id)
				eDef, eErr := eng.LoadDefers(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oDef, eDef) {
					t.Fatalf("seed=%d op=%d [%s] LoadDefers(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oDef, oErr, eDef, eErr)
				}

				oDM, oErr := oracle.LoadDefersMeta(ctx, id)
				eDM, eErr := eng.LoadDefersMeta(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(oDM, eDM) {
					t.Fatalf("seed=%d op=%d [%s] LoadDefersMeta(%s): oracle=(%v,%v) engine=(%v,%v)",
						seed, step, label, id.RunID, oDM, oErr, eDM, eErr)
				}

				oIW, oErr := oracle.LoadInboxWaits(ctx, id)
				eIW, eErr := eng.LoadInboxWaits(ctx, id)
				if !sameErr(oErr, eErr) || !reflect.DeepEqual(normalizeInboxWaitSet(oIW), normalizeInboxWaitSet(eIW)) {
					t.Fatalf("seed=%d op=%d [%s] LoadInboxWaits(%s): oracle=(%+v,%v) engine=(%+v,%v)",
						seed, step, label, id.RunID, oIW, oErr, eIW, eErr)
				}

				if idemKey != "" {
					oI, oErr := oracle.LookupIdempotency(ctx, id, idemKey)
					eI, eErr := eng.LookupIdempotency(ctx, id, idemKey)
					if !sameErr(oErr, eErr) || !reflect.DeepEqual(oI, eI) {
						t.Fatalf("seed=%d op=%d [%s] LookupIdempotency(%s,%q): oracle=(%+v,%v) engine=(%+v,%v)",
							seed, step, label, id.RunID, idemKey, oI, oErr, eI, eErr)
					}
				}
			}

			crashAndRecover := func(op int, mode sim.PowerLossMode) {
				// Simulate true abrupt power loss without calling Close() (so
				// unflushed buffers are dropped/reordered/torn, never flushed).
				hardCrash(t, eng, curPClk, walFS, coldFS, mode)
				eng = openEngine()
				// Drop in-memory claim handles pointing at the crashed Engine;
				// underlying claims themselves survive WAL replay!
				claims = nil

				for _, r := range runs {
					assertRunParity(op, fmt.Sprintf("post-crash(mode=%d)", mode), r.id, r.idemKey, r.stepIDs)
				}
			}

			seq := 0
			const totalOps = 260
			for op := 0; op < totalOps; op++ {
				if op%7 == 0 {
					clock.Advance(time.Duration(1+rng.IntN(10)) * time.Second)
				}

				// Trigger periodic crashes across all 3 PowerLossModes.
				if op > 0 && op%43 == 0 {
					mode := crashModes[(op/43+int(seed))%len(crashModes)]
					crashAndRecover(op, mode)
					continue
				}

				// Periodic cold tiering / defrag / WAL reclaim housekeeping.
				if op > 0 && op%19 == 0 {
					switch (op / 19) % 4 {
					case 0:
						if _, err := eng.FlushAgedRuns(); err != nil {
							t.Fatalf("seed=%d op=%d FlushAgedRuns: %v", seed, op, err)
						}
					case 1:
						for _, r := range runs {
							if r.live && rng.Chance(0.5) {
								if err := eng.FlushRun(r.id.RunID); err != nil {
									t.Fatalf("seed=%d op=%d FlushRun: %v", seed, op, err)
								}
							}
						}
					case 2:
						if err := eng.SealActiveColdBlock(); err != nil {
							t.Fatalf("seed=%d op=%d SealActiveColdBlock: %v", seed, op, err)
						}
						if _, err := eng.DefragStep(); err != nil && !errors.Is(err, cold.ErrNoEligibleBlock) {
							t.Fatalf("seed=%d op=%d DefragStep: %v", seed, op, err)
						}
					case 3:
						if _, err := eng.ReclaimWAL(0); err != nil {
							t.Fatalf("seed=%d op=%d ReclaimWAL: %v", seed, op, err)
						}
					}
				}

				// Ensure we have live runs to operate on.
				liveCount := 0
				for _, r := range runs {
					if r.live {
						liveCount++
					}
				}
				roll := rng.IntN(100)
				if liveCount < 3 || (roll < 12 && len(runs) < 28) {
					// Create
					seq++
					fn := fn1
					if rng.Chance(0.3) {
						fn = fn2
					}
					id := makeTieredID(rng, clock, acct, env, app, fn)
					idemKey := fmt.Sprintf("k-%d-%d", seed, seq)
					if rng.Chance(0.25) {
						idemKey = ""
					}
					var initSteps []state.MemoizedStep
					var stepIDs []string
					if rng.Chance(0.4) {
						sid := fmt.Sprintf("init-%d", seq)
						initSteps = []state.MemoizedStep{{ID: sid, Data: json.RawMessage(fmt.Sprintf(`{"init":%d}`, seq))}}
						stepIDs = append(stepIDs, sid)
					}
					var stepInputs []state.MemoizedStep
					if rng.Chance(0.35) {
						stepInputs = []state.MemoizedStep{{ID: fmt.Sprintf("in-%d", seq), Data: json.RawMessage(`{"in":1}`)}}
					}
					cs := statev2.CreateState{
						Metadata: statev2.Metadata{
							ID: id,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion: 1 + rng.IntN(4),
								RequestVersion:  rng.IntN(3),
								Idempotency:     idemKey,
								HasAI:           rng.Chance(0.3),
								ForceStepPlan:   rng.Chance(0.2),
								ScheduledAt:     clock.Now(),
							}),
						},
						Events:     []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"ev","seq":%d}`, seq))},
						Steps:      initSteps,
						StepInputs: stepInputs,
					}
					_, oErr := oracle.Create(ctx, cs)
					_, eErr := eng.Create(ctx, cs)
					if !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d Create: oracle=%v engine=%v", seed, op, oErr, eErr)
					}
					if oErr == nil {
						runs = append(runs, &trackedRun{id: id, idemKey: idemKey, live: true, stepIDs: stepIDs})
					}
					continue
				}

				r := runs[rng.IntN(len(runs))]
				switch {
				case roll < 28:
					// SaveStep (including occasional duplicate/idempotent & larger payload)
					seq++
					sid := fmt.Sprintf("st-%d", seq)
					payload := []byte(fmt.Sprintf(`{"op":%d,"seq":%d}`, op, seq))
					if rng.Chance(0.15) {
						payload = makeJSONString(8<<10, 's')
					}
					if len(r.stepIDs) > 0 && rng.Chance(0.25) {
						sid = r.stepIDs[rng.IntN(len(r.stepIDs))]
					}
					sctx := ctx
					if rng.Chance(0.3) {
						sctx = state.WithMetadataSizeDelta(ctx, 17)
					}
					oHP, oErr := oracle.SaveStep(sctx, r.id, sid, payload)
					eHP, eErr := eng.SaveStep(sctx, r.id, sid, payload)
					if !sameErr(oErr, eErr) || oHP != eHP {
						t.Fatalf("seed=%d op=%d SaveStep(%s): oracle=(%v,%v) engine=(%v,%v)",
							seed, op, sid, oHP, oErr, eHP, eErr)
					}
					if oErr == nil {
						r.stepIDs = append(r.stepIDs, sid)
					}

				case roll < 35:
					// SavePending
					pend := []string{fmt.Sprintf("p-%d-a", op), fmt.Sprintf("p-%d-b", op)}
					if rng.Chance(0.25) {
						pend = nil
					}
					if oErr, eErr := oracle.SavePending(ctx, r.id, pend), eng.SavePending(ctx, r.id, pend); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d SavePending: oracle=%v engine=%v", seed, op, oErr, eErr)
					}

				case roll < 42:
					// UpdateMetadata
					mc := statev2.MutableConfig{
						RequestVersion: 1 + rng.IntN(5),
						ForceStepPlan:  rng.Chance(0.5),
						HasAI:          rng.Chance(0.5),
					}
					if rng.Chance(0.5) {
						mc.StartedAt = clock.Now()
					}
					if oErr, eErr := oracle.UpdateMetadata(ctx, r.id, mc), eng.UpdateMetadata(ctx, r.id, mc); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d UpdateMetadata: oracle=%v engine=%v", seed, op, oErr, eErr)
					}

				case roll < 47:
					// IncrementMetadataSize
					delta := 1 + rng.IntN(256)
					if oErr, eErr := oracle.IncrementMetadataSize(ctx, r.id, delta), eng.IncrementMetadataSize(ctx, r.id, delta); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d IncrementMetadataSize: oracle=%v engine=%v", seed, op, oErr, eErr)
					}

				case roll < 54:
					// ConsumePause
					seq++
					p := state.Pause{
						Identifier: state.PauseIdentifier{
							RunID:      r.id.RunID,
							FunctionID: r.id.FunctionID,
							AccountID:  r.id.Tenant.AccountID,
						},
						WorkspaceID: r.id.Tenant.EnvID,
						DataKey:     fmt.Sprintf("pause-%d", seq),
					}
					if len(r.stepIDs) > 0 && rng.Chance(0.2) {
						p.DataKey = r.stepIDs[rng.IntN(len(r.stepIDs))]
					}
					opts := state.ConsumePauseOpts{Data: map[string]any{"resumed": seq}}
					oRes, oErr := oracle.ConsumePause(ctx, p, opts)
					eRes, eErr := eng.ConsumePause(ctx, p, opts)
					if !sameErr(oErr, eErr) || oRes != eRes {
						t.Fatalf("seed=%d op=%d ConsumePause: oracle=(%+v,%v) engine=(%+v,%v)",
							seed, op, oRes, oErr, eRes, eErr)
					}
					if oErr == nil && oRes.DidConsume {
						r.stepIDs = append(r.stepIDs, p.DataKey)
					}

				case roll < 68:
					// Defers: SaveDefer / SetDeferStatus / SaveRejectedDefer
					switch rng.IntN(3) {
					case 0:
						hid := fmt.Sprintf("def-%d", rng.IntN(6))
						d := statev2.Defer{
							FnSlug:         "app-def",
							HashedID:       hid,
							ScheduleStatus: enums.DeferStatusAfterRun,
							Input:          json.RawMessage(fmt.Sprintf(`{"op":%d}`, op)),
							Meta:           json.RawMessage(`{"m":true}`),
						}
						oErr := oracle.SaveDefer(ctx, r.id, d)
						eErr := eng.SaveDefer(ctx, r.id, d)
						if !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d SaveDefer: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
						if oErr == nil {
							r.deferIDs = append(r.deferIDs, hid)
						}
					case 1:
						hid := fmt.Sprintf("def-%d", rng.IntN(6))
						if len(r.deferIDs) > 0 {
							hid = r.deferIDs[rng.IntN(len(r.deferIDs))]
						}
						st := enums.DeferStatusScheduled
						if rng.Chance(0.5) {
							st = enums.DeferStatusAborted
						}
						if oErr, eErr := oracle.SetDeferStatus(ctx, r.id, hid, st), eng.SetDeferStatus(ctx, r.id, hid, st); !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d SetDeferStatus: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
					default:
						hid := fmt.Sprintf("rej-%d", rng.IntN(4))
						if oErr, eErr := oracle.SaveRejectedDefer(ctx, r.id, "app-rej", hid), eng.SaveRejectedDefer(ctx, r.id, "app-rej", hid); !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d SaveRejectedDefer: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
					}

				case roll < 86:
					// Inbox ops: SaveInboxMessage, RecordInboxWait, TimeoutInboxWait, CloseInbox, DeleteInboxWait
					inbox := fmt.Sprintf("ibx-%d", rng.IntN(2))
					switch rng.IntN(5) {
					case 0:
						seq++
						sid := fmt.Sprintf("im-%d", seq)
						msg := statev2.InboxMessage{
							Inbox:  inbox,
							StepID: sid,
							Value:  []byte(fmt.Sprintf(`{"inngest/inbox":%q,"seq":%d}`, inbox, seq)),
						}
						oW, oErr := oracle.SaveInboxMessage(ctx, r.id, msg)
						eW, eErr := eng.SaveInboxMessage(ctx, r.id, msg)
						if !sameErr(oErr, eErr) || !reflect.DeepEqual(oW, eW) {
							t.Fatalf("seed=%d op=%d SaveInboxMessage: oracle=(%+v,%v) engine=(%+v,%v)",
								seed, op, oW, oErr, eW, eErr)
						}
						if oErr == nil {
							r.stepIDs = append(r.stepIDs, sid)
						}
					case 1:
						seq++
						wid := fmt.Sprintf("iw-%d", seq)
						w := statev2.InboxWait{ID: wid, Inbox: inbox}
						if rng.Chance(0.4) {
							m := 1 + rng.IntN(2)
							w.Batch = &statev2.InboxBatch{Max: &m, Drain: rng.Chance(0.3), Unread: rng.Chance(0.3)}
						}
						oW, oErr := oracle.RecordInboxWait(ctx, r.id, w)
						eW, eErr := eng.RecordInboxWait(ctx, r.id, w)
						if !sameErr(oErr, eErr) || !reflect.DeepEqual(oW, eW) {
							t.Fatalf("seed=%d op=%d RecordInboxWait: oracle=(%+v,%v) engine=(%+v,%v)",
								seed, op, oW, oErr, eW, eErr)
						}
						if oErr == nil {
							r.waitIDs = append(r.waitIDs, wid)
						}
					case 2:
						wid := fmt.Sprintf("iw-to-%d", op)
						if len(r.waitIDs) > 0 {
							wid = r.waitIDs[rng.IntN(len(r.waitIDs))]
						}
						data := []byte(`{"timeout":true}`)
						oW, oErr := oracle.TimeoutInboxWait(ctx, r.id, inbox, wid, data)
						eW, eErr := eng.TimeoutInboxWait(ctx, r.id, inbox, wid, data)
						if !sameErr(oErr, eErr) || !reflect.DeepEqual(oW, eW) {
							t.Fatalf("seed=%d op=%d TimeoutInboxWait: oracle=(%+v,%v) engine=(%+v,%v)",
								seed, op, oW, oErr, eW, eErr)
						}
					case 3:
						seq++
						csid := fmt.Sprintf("ic-%d", seq)
						oW, oHP, oErr := oracle.CloseInbox(ctx, r.id, statev2.InboxClose{Inbox: inbox, StepID: csid})
						eW, eHP, eErr := eng.CloseInbox(ctx, r.id, statev2.InboxClose{Inbox: inbox, StepID: csid})
						if !sameErr(oErr, eErr) || oHP != eHP || !reflect.DeepEqual(oW, eW) {
							t.Fatalf("seed=%d op=%d CloseInbox: oracle=(%+v,%v,%v) engine=(%+v,%v,%v)",
								seed, op, oW, oHP, oErr, eW, eHP, eErr)
						}
					default:
						wid := "iw-none"
						if len(r.waitIDs) > 0 {
							wid = r.waitIDs[rng.IntN(len(r.waitIDs))]
						}
						if oErr, eErr := oracle.DeleteInboxWait(ctx, r.id, inbox, wid), eng.DeleteInboxWait(ctx, r.id, inbox, wid); !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d DeleteInboxWait: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
					}

				case roll < 91:
					// ClaimFinalization / Release
					if len(claims) > 0 && rng.Chance(0.45) {
						idx := rng.IntN(len(claims))
						c := claims[idx]
						if oErr, eErr := c.o.Release(ctx), c.e.Release(ctx); !sameErr(oErr, eErr) {
							t.Fatalf("seed=%d op=%d ReleaseClaim: oracle=%v engine=%v", seed, op, oErr, eErr)
						}
						claims = append(claims[:idx], claims[idx+1:]...)
					} else {
						md := statev2.Metadata{ID: r.id, Config: statev2.Config{Idempotency: r.idemKey}}
						oC, _, oErr := statev2.TryClaimFinalization(ctx, oracle, md)
						eC, _, eErr := statev2.TryClaimFinalization(ctx, eng, md)
						if !sameErr(oErr, eErr) || oC.Claimed() != eC.Claimed() {
							t.Fatalf("seed=%d op=%d ClaimFinalization: oracle=(%v,%v) engine=(%v,%v)",
								seed, op, oC.Claimed(), oErr, eC.Claimed(), eErr)
						}
						if oErr == nil && oC.Claimed() {
							claims = append(claims, activeClaim{o: oC, e: eC})
						}
					}

				case roll < 95:
					// Migrate (either fresh RunID or overwriting existing run)
					if !r.live {
						continue
					}
					srcSt, err := oracle.LoadState(ctx, r.id)
					if err != nil {
						t.Fatalf("oracle.LoadState for Migrate: %v", err)
					}
					srcStack, _ := oracle.LoadStack(ctx, r.id)
					srcPend, _ := oracle.LoadPending(ctx, r.id)
					srcDefs, _ := oracle.LoadDefers(ctx, r.id)
					srcIW, _ := oracle.LoadInboxWaits(ctx, r.id)

					var dstID statev2.ID
					overwrite := rng.Chance(0.35)
					if overwrite {
						dstID = r.id
					} else {
						dstID = makeTieredID(rng, clock, acct, env, app, r.id.FunctionID)
					}
					dstMD := srcSt.Metadata
					dstMD.ID = dstID
					if !overwrite {
						dstMD.Config.Idempotency = ""
					}
					mig := statev2.MigrateState{
						Metadata:     dstMD,
						Events:       srcSt.Events,
						Steps:        srcSt.Steps,
						Stack:        srcStack,
						PendingSteps: srcPend,
						Defers:       srcDefs,
						InboxWaits:   srcIW,
					}
					if oErr, eErr := oracle.Migrate(ctx, mig), eng.Migrate(ctx, mig); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d Migrate(overwrite=%v): oracle=%v engine=%v",
							seed, op, overwrite, oErr, eErr)
					}
					if !overwrite {
						runs = append(runs, &trackedRun{id: dstID, live: true, stepIDs: append([]string(nil), r.stepIDs...)})
					}

				default:
					// Delete
					var opts []statev2.DeleteOption
					if rng.Chance(0.2) {
						opts = append(opts, statev2.WithIsMigration())
					}
					if oErr, eErr := oracle.Delete(ctx, r.id, opts...), eng.Delete(ctx, r.id, opts...); !sameErr(oErr, eErr) {
						t.Fatalf("seed=%d op=%d Delete: oracle=%v engine=%v", seed, op, oErr, eErr)
					}
					r.live = false
				}

				if op%20 == 0 {
					assertRunParity(op, "periodic", r.id, r.idemKey, r.stepIDs)
				}
			}

			// Final crash + recovery + full parity check across every run.
			crashAndRecover(totalOps, sim.PowerLossTornPage)

			// Quiesce: delete all runs and assert 0 leaks across hot/cold/jumbo/WAL.
			for _, r := range runs {
				if err := eng.Delete(ctx, r.id); err != nil {
					t.Fatalf("seed=%d cleanup Delete: %v", seed, err)
				}
			}
			quiesceAndVerifyConservation(t, eng)
		})
	}
}

// TestTieredFsyncgateHaltsWritesAndRecoversAckedData verifies that an Fdatasync
// error on walFS immediately latches wal.ErrWALHalted, rejects subsequent
// mutators, and after crash+reopen 100% of previously acknowledged runs survive
// intact while the unacknowledged write is rolled back.
func TestTieredFsyncgateHaltsWritesAndRecoversAckedData(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7705)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func() *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	ackedIDs := make([]statev2.ID, 4)
	for i := range ackedIDs {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		ackedIDs[i] = id
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: i + 1, Idempotency: fmt.Sprintf("fsync-%d", i)}),
			},
			Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"acked","i":%d}`, i))},
		}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"ok":%d}`, i))); err != nil {
			t.Fatalf("SaveStep %d: %v", i, err)
		}
	}
	// Flush half to cold, leave half hot in WAL only.
	if err := eng.FlushRun(ackedIDs[0].RunID); err != nil {
		t.Fatalf("FlushRun(0): %v", err)
	}
	if err := eng.FlushRun(ackedIDs[1].RunID); err != nil {
		t.Fatalf("FlushRun(1): %v", err)
	}

	// Inject Fdatasync failure on walFS!
	walFS.InjectSyncError(sim.ErrInjectedIO, 1)

	// Next mutator MUST fail with wal.ErrWALHalted and leave DRAM rolled back.
	if _, err := eng.SaveStep(ctx, ackedIDs[2], "unacked-step", []byte(`{"should":"not-commit"}`)); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("SaveStep under sync error = %v, want wal.ErrWALHalted", err)
	}

	// Subsequent writes MUST stay halted (fsyncgate latch) even though sync error count was 1!
	unackedID := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     unackedID,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"rejected"}`)},
	}); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent Create while halted = %v, want wal.ErrWALHalted", err)
	}
	if err := eng.UpdateMetadata(ctx, ackedIDs[2], statev2.MutableConfig{RequestVersion: 99}); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent UpdateMetadata while halted = %v, want wal.ErrWALHalted", err)
	}
	if err := eng.Delete(ctx, ackedIDs[0]); !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("subsequent Delete while halted = %v, want wal.ErrWALHalted", err)
	}

	// Crash & reopen.
	hardCrash(t, eng, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	// Verify 100% of previously acked runs survive intact.
	for i, id := range ackedIDs {
		st, err := eng2.LoadState(ctx, id)
		if err != nil {
			t.Fatalf("recovered LoadState(%d): %v", i, err)
		}
		wantStep := fmt.Sprintf(`{"ok":%d}`, i)
		if string(st.Steps["s1"]) != wantStep {
			t.Fatalf("recovered run %d step s1 = %q, want %q", i, string(st.Steps["s1"]), wantStep)
		}
		if _, leaked := st.Steps["unacked-step"]; leaked {
			t.Fatalf("unacked-step leaked after fsyncgate halt & crash")
		}
	}
	if ex, err := eng2.Exists(ctx, unackedID); err != nil || ex {
		t.Fatalf("unacked Create should not exist after recovery: (%v, %v)", ex, err)
	}
}

// TestTieredWALCheckpointReclaimAnd14DaySleeperTombstoneGC verifies:
//  1. WAL segments stay pinned while any hot run has FirstUnflushedLSN inside
//     them, and reclaim cleanly once flushed to cold via ReclaimWAL.
//  2. Deleted cold-run tombstones stay pinned in RunIndex until their specific
//     target block is recycled, including 14-day sleeper force-defrag when
//     long-lived sleepers keep block occupancy between 50% and 95%.
func TestTieredWALCheckpointReclaimAnd14DaySleeperTombstoneGC(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7706)
	walFS, coldFS := newTieredSimFS(rng)

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(32<<20),
		WithPoisonOnFree(true),
		WithTombstoneTTL(5*time.Minute),
		WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// --- Part 1: WAL Checkpoint & Reclamation ---
	hotPinID := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     hotPinID,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"wal/pin"}`)},
	}); err != nil {
		t.Fatalf("Create hotPinID: %v", err)
	}
	pinLSN := eng.CheckpointLSN()
	if pinLSN == 0 {
		t.Fatalf("expected non-zero CheckpointLSN for unflushed hot run")
	}

	// Write enough incompressible data across other runs (and flush them to cold)
	// to roll multiple WAL segments even with LZ4 WAL compression enabled.
	var rolledIDs []statev2.ID
	noise := makeIncompressibleJSONString(rng, 8<<10)
	for i := 0; i < 12; i++ {
		rid := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     rid,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"wal/roll"}`)},
		}); err != nil {
			t.Fatalf("Create rolled %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, rid, "w1", noise); err != nil {
			t.Fatalf("SaveStep rolled %d: %v", i, err)
		}
		if err := eng.FlushRun(rid.RunID); err != nil {
			t.Fatalf("FlushRun rolled %d: %v", i, err)
		}
		rolledIDs = append(rolledIDs, rid)
	}

	if segs := eng.WALStats().Segments; segs < 3 {
		t.Fatalf("expected >= 3 WAL segments rolled, got %d", segs)
	}
	if gotCP := eng.CheckpointLSN(); gotCP != pinLSN {
		t.Fatalf("CheckpointLSN=%d while hotPinID is still hot, want pinned %d", gotCP, pinLSN)
	}
	reclaimedBefore, err := eng.ReclaimWAL(0)
	if err != nil {
		t.Fatalf("ReclaimWAL while pinned: %v", err)
	}
	if reclaimedBefore != 0 {
		t.Fatalf("expected 0 WAL segments reclaimed while hotPinID pins segment 1, got %d", reclaimedBefore)
	}
	if eng.ResourceStats().PinnedWALSegments == 0 {
		t.Fatalf("expected PinnedWALSegments > 0 while hotPinID pins old WAL segment")
	}

	// Flush hotPinID to cold -> WAL checkpoint advances and sealed segments reclaim!
	if err := eng.FlushRun(hotPinID.RunID); err != nil {
		t.Fatalf("FlushRun hotPinID: %v", err)
	}
	if eng.CheckpointLSN() <= pinLSN {
		t.Fatalf("CheckpointLSN=%d did not advance past pinLSN=%d after flushing hotPinID", eng.CheckpointLSN(), pinLSN)
	}
	reclaimedAfter, err := eng.ReclaimWAL(0)
	if err != nil {
		t.Fatalf("ReclaimWAL after flush: %v", err)
	}
	if reclaimedAfter == 0 {
		t.Fatalf("expected > 0 WAL segments reclaimed after flushing hotPinID")
	}
	if eng.ResourceStats().PinnedWALSegments != 0 {
		t.Fatalf("PinnedWALSegments=%d after reclaim, want 0", eng.ResourceStats().PinnedWALSegments)
	}

	// Clean up Part 1 runs before Part 2.
	if err := eng.Delete(ctx, hotPinID); err != nil {
		t.Fatalf("Delete hotPinID: %v", err)
	}
	for _, rid := range rolledIDs {
		if err := eng.Delete(ctx, rid); err != nil {
			t.Fatalf("Delete rolled: %v", err)
		}
	}
	quiesceAndVerifyConservation(t, eng)

	// --- Part 2: 14-Day Sleeper Force-Defrag & Per-Block Tombstone GC ---
	// Pack 12 normal-sized sleepers (~200 KiB each < 256 KiB NormalRunMaxBytes ->
	// ~2.4 MiB = ~60% of 4 MiB standard block) + 1 victim (~200 KiB) into a
	// single cold block and seal it.
	sleeperPayload := makeJSONString(200<<10, 'S')
	var sleepers []statev2.ID
	for i := 0; i < 12; i++ {
		sid := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     sid,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"sleeper"}`)},
		}); err != nil {
			t.Fatalf("Create sleeper %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, sid, "big", sleeperPayload); err != nil {
			t.Fatalf("SaveStep sleeper %d: %v", i, err)
		}
		if err := eng.FlushRun(sid.RunID); err != nil {
			t.Fatalf("FlushRun sleeper %d: %v", i, err)
		}
		sleepers = append(sleepers, sid)
	}

	victimID := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     victimID,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"victim"}`)},
	}); err != nil {
		t.Fatalf("Create victim: %v", err)
	}
	if _, err := eng.SaveStep(ctx, victimID, "big", sleeperPayload); err != nil {
		t.Fatalf("SaveStep victim: %v", err)
	}
	if err := eng.FlushRun(victimID.RunID); err != nil {
		t.Fatalf("FlushRun victim: %v", err)
	}
	victimEnt, ok := eng.IndexLookup(victimID.RunID)
	if !ok {
		t.Fatalf("victim missing from index")
	}
	victimBlockID := cold.ColdLoc(victimEnt.ColdLoc).BlockID()
	for i, sid := range sleepers {
		se, ok := eng.IndexLookup(sid.RunID)
		if !ok || cold.ColdLoc(se.ColdLoc).BlockID() != victimBlockID {
			t.Fatalf("expected sleeper %d to share block %d with victim, got block %d",
				i, victimBlockID, cold.ColdLoc(se.ColdLoc).BlockID())
		}
	}

	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock sleeper block: %v", err)
	}
	if err := eng.Delete(ctx, victimID); err != nil {
		t.Fatalf("Delete victim: %v", err)
	}
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones victim: %v", err)
	}
	// Roll WAL past victim's DeleteLSN so only the cold target block pins the tombstone.
	rollPadID := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     rollPadID,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
	}); err != nil {
		t.Fatalf("Create pad: %v", err)
	}
	for i := 0; i < 4; i++ {
		if _, err := eng.SaveStep(ctx, rollPadID, fmt.Sprintf("p%d", i), noise); err != nil {
			t.Fatalf("SaveStep pad: %v", err)
		}
	}
	if err := eng.Delete(ctx, rollPadID); err != nil {
		t.Fatalf("Delete pad: %v", err)
	}
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL after victim delete: %v", err)
	}

	// Advance clock by 10 minutes (> 5m TombstoneTTL, < 14 days).
	clock.Advance(10 * time.Minute)
	if _, err := eng.DefragStep(); !errors.Is(err, cold.ErrNoEligibleBlock) {
		t.Fatalf("DefragStep before 14 days = %v, want cold.ErrNoEligibleBlock (block is ~65%% live)", err)
	}

	// Verify cold.Store tracks victimID's on-disk block until force-defrag recycles it!
	if !eng.cold.HasOnDiskBlocks(victimID.RunID) {
		t.Fatalf("expected HasOnDiskBlocks(victimID)==true BEFORE target block %d was defragged/recycled", victimBlockID)
	}

	// Advance clock by 15 days -> 14-day sleeper force-defrag activates!
	clock.Advance(15 * 24 * time.Hour)
	res, err := eng.DefragStep()
	if err != nil {
		t.Fatalf("DefragStep after 15 days: %v", err)
	}
	if res.BlockID != victimBlockID || res.NewEpoch <= res.OldEpoch || res.RecordsRelocated < len(sleepers) {
		t.Fatalf("unexpected 14-day sleeper force-defrag result: %+v (want block=%d relocated>=%d)", res, victimBlockID, len(sleepers))
	}

	// Now victim's target block is recycled -> HasOnDiskBlocks drops to false!
	if eng.cold.HasOnDiskBlocks(victimID.RunID) {
		t.Fatalf("expected HasOnDiskBlocks(victimID)==false AFTER target block %d was recycled via 14-day force-defrag", victimBlockID)
	}

	// Verify all 5 relocated sleepers remain 100% readable & intact.
	for i, sid := range sleepers {
		st, err := eng.LoadState(ctx, sid)
		if err != nil {
			t.Fatalf("LoadState sleeper %d after force-defrag: %v", i, err)
		}
		if !bytes.Equal(st.Steps["big"], sleeperPayload) {
			t.Fatalf("sleeper %d payload corrupted after force-defrag", i)
		}
	}

	// Delete all sleepers and verify 0 leaks at quiescence.
	for _, sid := range sleepers {
		if err := eng.Delete(ctx, sid); err != nil {
			t.Fatalf("Delete sleeper: %v", err)
		}
	}
	quiesceAndVerifyConservation(t, eng)
}

// TestTieredOSFileStoreRestartSmoke verifies real OS filesystem persistence and
// recovery using separate WithDataDir and WithWALDir on t.TempDir().
func TestTieredOSFileStoreRestartSmoke(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "cold")
	walDir := filepath.Join(tmp, "wal")

	rng := sim.NewRand(7707)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	nowMS := uint64(time.Now().UnixMilli())
	makeID := func(offset uint64) statev2.ID {
		return statev2.ID{
			RunID:      rng.NewULID(nowMS + offset),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
	}

	rHot := makeID(1)
	rCold := makeID(2)
	rDelta := makeID(3)
	rDel := makeID(4)

	eng1, err := New(
		WithDataDir(dataDir),
		WithWALDir(walDir),
		WithArenaBytes(16<<20),
		WithPoisonOnFree(true),
	)
	if err != nil {
		t.Fatalf("New(1): %v", err)
	}

	createRun := func(id statev2.ID, tag string) {
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "os-" + tag}),
			},
			Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"os/%s"}`, tag))},
		}); err != nil {
			t.Fatalf("Create %s: %v", tag, err)
		}
		if _, err := eng1.SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"tag":%q}`, tag))); err != nil {
			t.Fatalf("SaveStep %s: %v", tag, err)
		}
	}

	createRun(rHot, "hot")
	createRun(rCold, "cold")
	createRun(rDelta, "delta")
	createRun(rDel, "deleted")

	// Flush rCold, rDelta, rDel to cold; wake rDelta; delete rDel.
	for _, id := range []statev2.ID{rCold, rDelta, rDel} {
		if err := eng1.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
	}
	if _, err := eng1.SaveStep(ctx, rDelta, "s2", []byte(`{"delta":true}`)); err != nil {
		t.Fatalf("SaveStep rDelta wakeup: %v", err)
	}
	if err := eng1.SaveDefer(ctx, rDelta, statev2.Defer{
		FnSlug:         "os-defer",
		HashedID:       "d-os",
		ScheduleStatus: enums.DeferStatusAfterRun,
		Input:          json.RawMessage(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("SaveDefer rDelta: %v", err)
	}
	if err := eng1.Delete(ctx, rDel); err != nil {
		t.Fatalf("Delete rDel: %v", err)
	}

	if err := eng1.Close(); err != nil {
		t.Fatalf("Close(1): %v", err)
	}

	// Verify separate cold and WAL directories actually hold their respective files.
	coldEntries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir(dataDir): %v", err)
	}
	walEntries, err := os.ReadDir(walDir)
	if err != nil {
		t.Fatalf("ReadDir(walDir): %v", err)
	}
	hasColdBlk := false
	for _, de := range coldEntries {
		if strings.HasPrefix(de.Name(), "blk-") {
			hasColdBlk = true
		}
	}
	hasWALSeg := false
	for _, de := range walEntries {
		if strings.HasPrefix(de.Name(), "wal-") {
			hasWALSeg = true
		}
	}
	if !hasColdBlk || !hasWALSeg {
		t.Fatalf("expected isolated blk-* in dataDir (%v) and wal-* in walDir (%v)", hasColdBlk, hasWALSeg)
	}

	// Reopen from real OS filesystem and verify every run's exact state.
	eng2, err := New(
		WithDataDir(dataDir),
		WithWALDir(walDir),
		WithArenaBytes(16<<20),
		WithPoisonOnFree(true),
	)
	if err != nil {
		t.Fatalf("New(2) reopen: %v", err)
	}
	defer func() {
		if err := eng2.Close(); err != nil {
			t.Errorf("Close(2): %v", err)
		}
	}()

	for _, tc := range []struct {
		id    statev2.ID
		tag   string
		steps map[string]string
	}{
		{rHot, "hot", map[string]string{"s1": `{"tag":"hot"}`}},
		{rCold, "cold", map[string]string{"s1": `{"tag":"cold"}`}},
		{rDelta, "delta", map[string]string{"s1": `{"tag":"delta"}`, "s2": `{"delta":true}`}},
	} {
		st, err := eng2.LoadState(ctx, tc.id)
		if err != nil {
			t.Fatalf("reopen LoadState(%s): %v", tc.tag, err)
		}
		gotKeys := make([]string, 0, len(st.Steps))
		for k := range st.Steps {
			gotKeys = append(gotKeys, k)
		}
		sort.Strings(gotKeys)
		if len(st.Steps) != len(tc.steps) {
			t.Fatalf("reopen %s steps=%v, want %v", tc.tag, gotKeys, tc.steps)
		}
		for k, want := range tc.steps {
			if string(st.Steps[k]) != want {
				t.Fatalf("reopen %s step %s = %q, want %q", tc.tag, k, string(st.Steps[k]), want)
			}
		}
	}

	defs, err := eng2.LoadDefers(ctx, rDelta)
	if err != nil || len(defs) != 1 || defs["d-os"].FnSlug != "os-defer" {
		t.Fatalf("reopen LoadDefers(rDelta) = (%+v, %v), want d-os", defs, err)
	}

	// Deleted cold run MUST NOT resurrect.
	if ex, err := eng2.Exists(ctx, rDel); err != nil || ex {
		t.Fatalf("reopen Exists(rDel) = (%v, %v), want (false, nil)", ex, err)
	}
	if _, err := eng2.LoadMetadata(ctx, rDel); !statev2.IsRunNotFound(err) {
		t.Fatalf("reopen LoadMetadata(rDel) = %v, want ErrRunNotFound", err)
	}
	if idem, err := eng2.LookupIdempotency(ctx, rDel, "os-deleted"); err != nil || idem == nil || !idem.IsTombstone {
		t.Fatalf("reopen LookupIdempotency(rDel) = (%+v, %v), want IsTombstone=true", idem, err)
	}
}

// TestTieredConcurrentFlushDefragSaveStepDeleteMigrate hammers Create, SaveStep,
// LoadMetadata, LoadSteps, LoadState, Delete, Migrate, FlushRun, FlushAgedRuns,
// DefragStep, and ReclaimWAL across 8 concurrent goroutines with cold.WithIOWorkers(4)
// under -race, asserting zero races, zero livelocks, zero panics, and 0 resource
// leaks at quiescence.
func TestTieredConcurrentFlushDefragSaveStepDeleteMigrate(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8801)
	walFS, coldFS := newTieredSimFS(rng)

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(64<<20),
		WithMaxRuns(4096),
		WithFlushAge(2*time.Second),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
		WithColdStore(coldFS, cold.WithIOWorkers(4)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		if err := eng.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Seed a shared pool of runs (including some >256 KiB Manifest/Jumbo runs
	// and normal runs) so all 8 workers contend on the same RunIDs & cold blocks.
	const poolSize = 24
	pool := make([]statev2.ID, poolSize)
	for i := 0; i < poolSize; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		pool[i] = id
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("conc-init-%d", i)}),
			},
			Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"conc","i":%d}`, i))},
		}); err != nil {
			t.Fatalf("seed Create %d: %v", i, err)
		}
		stepSize := 4 << 10
		if i%6 == 0 {
			// Exceed NormalRunMaxBytes (256 KiB) to exercise Manifest + Jumbo + DeltaSegment!
			stepSize = 300 << 10
		}
		if _, err := eng.SaveStep(ctx, id, "seed", makeJSONString(stepSize, 'A'+byte(i%26))); err != nil {
			t.Fatalf("seed SaveStep %d: %v", i, err)
		}
		if i%2 == 0 {
			if err := eng.FlushRun(id.RunID); err != nil {
				t.Fatalf("seed FlushRun %d: %v", i, err)
			}
		}
	}

	var (
		wg        sync.WaitGroup
		errMu     sync.Mutex
		firstErr  error
		stepSeq   atomic.Uint64
		allMu     sync.Mutex
		allRunIDs = append([]statev2.ID(nil), pool...)
	)
	recordErr := func(format string, args ...any) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = fmt.Errorf(format, args...)
		}
		errMu.Unlock()
	}

	const numWorkers = 8
	const itersPerWorker = 120

	for w := 0; w < numWorkers; w++ {
		w := w
		wRng := rng.Derive(fmt.Sprintf("worker-%d", w))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < itersPerWorker; i++ {
				id := pool[wRng.IntN(len(pool))]
				switch w {
				case 0, 1:
					// Mutators: SaveStep, Create, Delete
					roll := wRng.IntN(10)
					switch {
					case roll < 6:
						n := stepSeq.Add(1)
						_, err := eng.SaveStep(ctx, id, fmt.Sprintf("s-%d-%d", w, n), makeJSONString(2<<10, 's'))
						if err != nil && !statev2.IsRunNotFound(err) &&
							!errors.Is(err, statev2.ErrDuplicateResponse) &&
							!errors.Is(err, statev2.ErrIdempotentResponse) {
							recordErr("worker %d SaveStep: %v", w, err)
							return
						}
					case roll < 8:
						newID := makeTieredID(wRng, clock, acct, env, app, fn)
						_, err := eng.Create(ctx, statev2.CreateState{
							Metadata: statev2.Metadata{
								ID:     newID,
								Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("w%d-%d", w, i)}),
							},
							Events: []json.RawMessage{json.RawMessage(`{"name":"dyn"}`)},
						})
						if err != nil && !errors.Is(err, state.ErrIdentifierExists) && !errors.Is(err, state.ErrIdentifierTombstone) {
							recordErr("worker %d Create: %v", w, err)
							return
						}
						if err == nil {
							allMu.Lock()
							allRunIDs = append(allRunIDs, newID)
							allMu.Unlock()
						}
					default:
						if err := eng.Delete(ctx, id); err != nil {
							recordErr("worker %d Delete: %v", w, err)
							return
						}
					}

				case 2, 3:
					// Readers: LoadMetadata, LoadSteps, LoadState
					switch i % 3 {
					case 0:
						if _, err := eng.LoadMetadata(ctx, id); err != nil && !statev2.IsRunNotFound(err) {
							recordErr("worker %d LoadMetadata: %v", w, err)
							return
						}
					case 1:
						if _, err := eng.LoadSteps(ctx, id); err != nil {
							recordErr("worker %d LoadSteps: %v", w, err)
							return
						}
					default:
						if _, err := eng.LoadState(ctx, id); err != nil && !statev2.IsRunNotFound(err) {
							recordErr("worker %d LoadState: %v", w, err)
							return
						}
					}

				case 4:
					// Migrate overwrites (hot/cold/tombstone)
					n := stepSeq.Add(1)
					mig := statev2.MigrateState{
						Metadata: statev2.Metadata{
							ID: id,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion: 2,
								Idempotency:     fmt.Sprintf("mig-%d", n),
							}),
						},
						Events: []json.RawMessage{json.RawMessage(`{"name":"mig"}`)},
						Steps: map[string]json.RawMessage{
							"m1": json.RawMessage(makeJSONString(4<<10, 'M')),
						},
						Stack: []string{"m1"},
					}
					if err := eng.Migrate(ctx, mig); err != nil {
						recordErr("worker %d Migrate: %v", w, err)
						return
					}

				case 5:
					// FlushRun & FlushAgedRuns
					if i%4 == 0 {
						clock.Advance(3 * time.Second)
						if _, err := eng.FlushAgedRuns(); err != nil {
							recordErr("worker %d FlushAgedRuns: %v", w, err)
							return
						}
					} else {
						if err := eng.FlushRun(id.RunID); err != nil && !statev2.IsRunNotFound(err) {
							recordErr("worker %d FlushRun: %v", w, err)
							return
						}
					}

				case 6:
					// SealActiveColdBlock + DefragStep
					if i%5 == 0 {
						if err := eng.SealActiveColdBlock(); err != nil {
							recordErr("worker %d SealActiveColdBlock: %v", w, err)
							return
						}
					}
					if _, err := eng.DefragStep(); err != nil &&
						!errors.Is(err, cold.ErrNoEligibleBlock) &&
						!errors.Is(err, cold.ErrDefragAborted) {
						recordErr("worker %d DefragStep: %v", w, err)
						return
					}

				case 7:
					// ReclaimWAL & FlushTombstones
					if i%3 == 0 {
						if err := eng.FlushTombstones(); err != nil {
							recordErr("worker %d FlushTombstones: %v", w, err)
							return
						}
					}
					if _, err := eng.ReclaimWAL(0); err != nil {
						recordErr("worker %d ReclaimWAL: %v", w, err)
						return
					}
				}
			}
		}()
	}

	wg.Wait()
	if firstErr != nil {
		t.Fatalf("concurrent worker error: %v", firstErr)
	}

	// Delete every created/seeded run and verify 0 resource leaks at quiescence.
	for _, id := range allRunIDs {
		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("cleanup Delete(%s): %v", id.RunID, err)
		}
	}
	quiesceAndVerifyConservation(t, eng)
}

// TestTieredWALDelayCrashAndLiveSwitch verifies C6:
// WithWALDelay(100ms) -> Create(R1) -> SetWALDelay(0) -> FlushRun(R1) -> Crash
// -> reopen -> SaveStep(R1, "s_new") -> Crash -> reopen -> assert "s_new" SURVIVED!
func TestTieredWALDelayCrashAndLiveSwitch(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8802)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func(delay time.Duration) *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),
			WithWALDelay(delay),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New(delay=%v): %v", delay, err)
		}
		return eng
	}

	eng1 := openEng(100 * time.Millisecond)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	id := makeTieredID(rng, clock, acct, env, app, fn)

	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "wal-delay-c6"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"c6"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Switch T_wal -> 0 live (must flush buffered WAL records immediately) and
	// flush R1 to cold (FlushedLSN MUST NOT overtake DurableLSN!).
	eng1.SetWALDelay(0)
	if err := eng1.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	// Crash & reopen #1.
	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng(0)
	if _, err := eng2.SaveStep(ctx, id, "s_new", []byte(`{"survived":true}`)); err != nil {
		t.Fatalf("SaveStep(s_new) after crash #1: %v", err)
	}

	// Crash & reopen #2.
	hardCrash(t, eng2, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng3 := openEng(0)
	defer func() { _ = eng3.Close() }()

	st, err := eng3.LoadState(ctx, id)
	if err != nil {
		t.Fatalf("LoadState after crash #2: %v", err)
	}
	if string(st.Steps["s_new"]) != `{"survived":true}` {
		t.Fatalf("step s_new after crash #2 = %q, want {\"survived\":true}", string(st.Steps["s_new"]))
	}
}

// TestTieredClaimAndIdemTombstoneSurviveWALReclaimAndCrash verifies C4:
// Create(R1, "K1") + ClaimFinalization(R1) + Delete(R1) -> rotate WAL &
// ReclaimWAL(0) -> Crash -> reopen -> assert "K1" STILL returns
// ErrIdentifierTombstone AND ClaimFinalization(R1) STILL returns Claimed()==false!
func TestTieredClaimAndIdemTombstoneSurviveWALReclaimAndCrash(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8803)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	id1 := makeTieredID(rng, clock, acct, env, app, fn)

	md1 := statev2.Metadata{
		ID:     id1,
		Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K1"}),
	}
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: md1,
		Events:   []json.RawMessage{json.RawMessage(`{"name":"c4"}`)},
	}); err != nil {
		t.Fatalf("Create(R1, K1): %v", err)
	}
	claim1, err := eng1.ClaimFinalization(ctx, md1)
	if err != nil || !claim1.Claimed() {
		t.Fatalf("ClaimFinalization(R1) = (%v, %v), want Claimed=true", claim1.Claimed(), err)
	}
	if err := eng1.Delete(ctx, id1); err != nil {
		t.Fatalf("Delete(R1): %v", err)
	}

	// Rotate multiple WAL segments using other runs flushed to cold, then reclaim.
	noise := makeIncompressibleJSONString(rng, 8<<10)
	for i := 0; i < 8; i++ {
		rid := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     rid,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
		}); err != nil {
			t.Fatalf("Create pad %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, rid, "n", noise); err != nil {
			t.Fatalf("SaveStep pad %d: %v", i, err)
		}
		if err := eng1.FlushRun(rid.RunID); err != nil {
			t.Fatalf("FlushRun pad %d: %v", i, err)
		}
	}

	reclaimed, err := eng1.ReclaimWAL(0)
	if err != nil {
		t.Fatalf("ReclaimWAL(0): %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected > 0 WAL segments reclaimed so original Create/Claim/Delete segment is gone")
	}

	// Crash & reopen.
	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	// "K1" MUST still return ErrIdentifierTombstone!
	id2 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng2.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K1"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"dup-k1"}`)},
	}); !errors.Is(err, state.ErrIdentifierTombstone) {
		t.Fatalf("Create(R2, K1) after ReclaimWAL+Crash = %v, want ErrIdentifierTombstone", err)
	}

	// ClaimFinalization(R1) MUST still return Claimed() == false!
	claim2, err := eng2.ClaimFinalization(ctx, md1)
	if err != nil {
		t.Fatalf("ClaimFinalization(R1) after ReclaimWAL+Crash: %v", err)
	}
	if claim2.Claimed() {
		t.Fatalf("ClaimFinalization(R1) after ReclaimWAL+Crash returned Claimed=true, want false")
	}
}

// TestTieredColdTombstoneSurvivesDefragAndRestart verifies C7:
// A deleted run sitting in a 70%-live sleeper Block 1 whose tombstone lives in a
// sparse Block 2 MUST have its tombstone preserved when Block 2 is defragged,
// even after ReclaimWAL(0), Crash, reopen, AND a second defrag + Crash + reopen.
func TestTieredColdTombstoneSurvivesDefragAndRestart(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8804)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Pack 13 sleepers (~200 KiB each -> ~2.6 MiB = ~65% live) + 1 victim (~200 KiB)
	// into Block 1 and seal Block 1 so it is NOT eligible for sparse (<50%) defrag.
	payload := makeJSONString(200<<10, 'S')
	for i := 0; i < 13; i++ {
		sid := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     sid,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"sleeper"}`)},
		}); err != nil {
			t.Fatalf("Create sleeper %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, sid, "big", payload); err != nil {
			t.Fatalf("SaveStep sleeper %d: %v", i, err)
		}
		if err := eng1.FlushRun(sid.RunID); err != nil {
			t.Fatalf("FlushRun sleeper %d: %v", i, err)
		}
	}

	victimID := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     victimID,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "c7-victim"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"victim"}`)},
	}); err != nil {
		t.Fatalf("Create victim: %v", err)
	}
	if _, err := eng1.SaveStep(ctx, victimID, "big", payload); err != nil {
		t.Fatalf("SaveStep victim: %v", err)
	}
	if err := eng1.FlushRun(victimID.RunID); err != nil {
		t.Fatalf("FlushRun victim: %v", err)
	}
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock Block 1: %v", err)
	}

	// Delete victim and flush its tombstone into sparse Block 2, then seal Block 2.
	if err := eng1.Delete(ctx, victimID); err != nil {
		t.Fatalf("Delete victim: %v", err)
	}
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones into Block 2: %v", err)
	}
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock Block 2: %v", err)
	}

	// Roll WAL and reclaim all sealed segments so RecDeleteRun(victim) is gone from WAL.
	noise := makeIncompressibleJSONString(rng, 8<<10)
	for i := 0; i < 4; i++ {
		pid := makeTieredID(rng, clock, acct, env, app, fn)
		_, _ = eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"roll"}`)},
		})
		_, _ = eng1.SaveStep(ctx, pid, "n", noise)
		_ = eng1.Delete(ctx, pid)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL(0): %v", err)
	}

	// Defrag Block 2 -> MUST preserve victim's tombstone because Block 1 is not recycled!
	dRes, err := eng1.DefragStep()
	if err != nil {
		t.Fatalf("DefragStep Block 2: %v", err)
	}
	if dRes.TombstonesPreserved < 1 {
		t.Fatalf("expected TombstonesPreserved >= 1 when defragging Block 2, got %+v", dRes)
	}

	// Crash & reopen #1.
	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	if ex, err := eng2.Exists(ctx, victimID); err != nil || ex {
		t.Fatalf("after defrag #1 + restart: Exists(victim) = (%v, %v), want (false, nil)", ex, err)
	}

	// Seal the new block holding the preserved tombstone and defrag AGAIN after
	// recovery to verify cold.HasOnDiskBlocks(victimID) survives restart!
	if err := eng2.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock Block 3: %v", err)
	}
	dRes2, err := eng2.DefragStep()
	if err != nil {
		t.Fatalf("DefragStep Block 3 after restart: %v", err)
	}
	if dRes2.TombstonesPreserved < 1 {
		t.Fatalf("expected TombstonesPreserved >= 1 after restart (cold.HasOnDiskBlocks restored), got %+v", dRes2)
	}

	// Crash & reopen #2.
	hardCrash(t, eng2, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng3 := openEng()
	defer func() { _ = eng3.Close() }()
	if ex, err := eng3.Exists(ctx, victimID); err != nil || ex {
		t.Fatalf("after defrag #2 + restart: Exists(victim) = (%v, %v), want (false, nil)", ex, err)
	}
}

// TestTieredMigrateOverwriteReflushRecoveryNoDuplicateSlot verifies C5 & H4:
//  1. Create(R, "K1") -> FlushRun -> Migrate(R, "K2") -> FlushTombstones ->
//     FlushRun -> ReclaimWAL(0) -> Crash -> reopen -> assert Exists(R)==true,
//     single live slot, and Delete(R) tombstones BOTH "K1" and "K2".
//  2. Create(R2, "K3") -> FlushRun -> Migrate(R2, "K4") -> FlushTombstones ->
//     Crash (without reflushing R2, via WAL replay) -> reopen -> assert
//     Delete(R2) tombstones BOTH "K3" and "K4".
func TestTieredMigrateOverwriteReflushRecoveryNoDuplicateSlot(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8805)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Case 1 (C5): cold reflush + WAL reclaim + crash + reopen.
	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K1"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"c5-1"}`)},
	}); err != nil {
		t.Fatalf("Create(r1, K1): %v", err)
	}
	if err := eng1.FlushRun(r1.RunID); err != nil {
		t.Fatalf("FlushRun(r1) #1: %v", err)
	}
	if err := eng1.Migrate(ctx, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K2"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"c5-1-mig"}`)},
		Steps:  map[string]json.RawMessage{"s1": json.RawMessage(`{"v":2}`)},
		Stack:  []string{"s1"},
	}); err != nil {
		t.Fatalf("Migrate(r1, K2): %v", err)
	}
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := eng1.FlushRun(r1.RunID); err != nil {
		t.Fatalf("FlushRun(r1) #2: %v", err)
	}

	// Roll WAL and reclaim so r1 recovers purely from cold (having both tombstone gen=1 and live gen=2).
	noise := makeIncompressibleJSONString(rng, 8<<10)
	for i := 0; i < 4; i++ {
		pid := makeTieredID(rng, clock, acct, env, app, fn)
		_, _ = eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
		})
		_, _ = eng1.SaveStep(ctx, pid, "n", noise)
		_ = eng1.Delete(ctx, pid)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL(0): %v", err)
	}

	// Case 2 (H4): cold -> Migrate(r2, "K4") -> FlushTombstones -> crash BEFORE reflushing r2!
	r2 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K3"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"h4-2"}`)},
	}); err != nil {
		t.Fatalf("Create(r2, K3): %v", err)
	}
	if err := eng1.FlushRun(r2.RunID); err != nil {
		t.Fatalf("FlushRun(r2): %v", err)
	}
	if err := eng1.Migrate(ctx, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     r2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K4"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"h4-2-mig"}`)},
		Steps:  map[string]json.RawMessage{"s1": json.RawMessage(`{"v":4}`)},
		Stack:  []string{"s1"},
	}); err != nil {
		t.Fatalf("Migrate(r2, K4): %v", err)
	}
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones r2: %v", err)
	}

	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	// Verify r1 exists with a single live slot in its sprig (no duplicate TierTombstone!).
	if ex, err := eng2.Exists(ctx, r1); err != nil || !ex {
		t.Fatalf("Exists(r1) after recovery = (%v, %v), want (true, nil)", ex, err)
	}
	sp, bi, ok := eng2.index.tryRLockSprig(r1.RunID)
	if !ok {
		t.Fatalf("tryRLockSprig failed")
	}
	matches := 0
	cur := sp.buckets[bi]
	for cur != 0 {
		slot := cur - 1
		e := &sp.entries[slot]
		if e.RunID == r1.RunID {
			matches++
		}
		if e.NextSlot == NilSlot {
			break
		}
		cur = e.NextSlot + 1
	}
	sp.mu.RUnlock()
	if matches != 1 {
		t.Fatalf("RunIndex hash chain for r1 has %d entries, want exact 1", matches)
	}

	// Delete(r1) MUST tombstone BOTH "K1" and "K2"!
	if err := eng2.Delete(ctx, r1); err != nil {
		t.Fatalf("Delete(r1): %v", err)
	}
	for _, k := range []string{"K1", "K2"} {
		ie, err := eng2.LookupIdempotency(ctx, r1, k)
		if err != nil || ie == nil || !ie.IsTombstone {
			t.Fatalf("LookupIdempotency(r1, %q) after Delete = (%+v, %v), want IsTombstone=true", k, ie, err)
		}
	}

	// Delete(r2) MUST tombstone BOTH "K3" and "K4" (recovered via RecMigrateRun WAL replay)!
	if err := eng2.Delete(ctx, r2); err != nil {
		t.Fatalf("Delete(r2): %v", err)
	}
	for _, k := range []string{"K3", "K4"} {
		ie, err := eng2.LookupIdempotency(ctx, r2, k)
		if err != nil || ie == nil || !ie.IsTombstone {
			t.Fatalf("LookupIdempotency(r2, %q) after Delete = (%+v, %v), want IsTombstone=true", k, ie, err)
		}
	}
}

// TestTieredFlushForPressure fills a small arena past 50% (WithHighWaterMark(0.5)),
// calls FlushForPressure(), and asserts hot usage drops below 50% while all runs
// remain readable.
func TestTieredFlushForPressure(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8806)
	walFS, coldFS := newTieredSimFS(rng)

	const arenaBytes = 8 << 20 // 8 MiB
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(arenaBytes),
		WithHighWaterMark(0.5),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	stepPayload := makeJSONString(128<<10, 'P')
	threshold := int64(float64(eng.alloc.ArenaBytes()) * 0.5)

	var ids []statev2.ID
	for i := 0; i < 48 && eng.SlabStats().AllocatedBytes <= threshold; i++ {
		clock.Advance(time.Second)
		id := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"press","i":%d}`, i))},
		}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, id, "s1", stepPayload); err != nil {
			t.Fatalf("SaveStep %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	if before := eng.SlabStats().AllocatedBytes; before <= threshold {
		t.Fatalf("expected AllocatedBytes=%d > threshold=%d before FlushForPressure", before, threshold)
	}

	flushed, err := eng.FlushForPressure()
	if err != nil {
		t.Fatalf("FlushForPressure: %v", err)
	}
	if flushed == 0 {
		t.Fatalf("expected FlushForPressure to flush > 0 runs")
	}
	if after := eng.SlabStats().AllocatedBytes; after > threshold {
		t.Fatalf("after FlushForPressure: AllocatedBytes=%d still > threshold=%d", after, threshold)
	}

	// Verify every run remains readable across hot and cold tiers.
	for i, id := range ids {
		st, err := eng.LoadState(ctx, id)
		if err != nil {
			t.Fatalf("LoadState(%d) after FlushForPressure: %v", i, err)
		}
		if !bytes.Equal(st.Steps["s1"], stepPayload) {
			t.Fatalf("run %d step payload mismatch after FlushForPressure", i)
		}
	}
}

// TestTieredAppendTermBarrierRecovery starts term 5 directly after the last
// record of the shard, crashes and reopens.  the barrier LSN and term 5 must
// survive, and a barrier that does not raise the term must fail.
func TestTieredAppendTermBarrierRecovery(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8807)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithShardID(7),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	id := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"term"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	prevLSN := eng1.DurableLSN()
	if prevLSN == 0 {
		t.Fatalf("expected non-zero DurableLSN after Create")
	}

	barrierLSN, err := eng1.AppendTermBarrier(5)
	if err != nil {
		t.Fatalf("AppendTermBarrier: %v", err)
	}
	if barrierLSN <= prevLSN {
		t.Fatalf("barrierLSN=%d <= prevLSN=%d", barrierLSN, prevLSN)
	}
	if got := eng1.DurableLSN(); got < barrierLSN {
		t.Fatalf("DurableLSN=%d < barrierLSN=%d", got, barrierLSN)
	}

	// Crash & reopen.
	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	if got := eng2.DurableLSN(); got != barrierLSN {
		t.Fatalf("recovered DurableLSN=%d, want %d", got, barrierLSN)
	}
	if gotTerm := eng2.term.Load(); gotTerm != 5 {
		t.Fatalf("recovered term=%d, want 5", gotTerm)
	}
	if ex, err := eng2.Exists(ctx, id); err != nil || !ex {
		t.Fatalf("recovered Exists(id) = (%v, %v), want (true, nil)", ex, err)
	}
	if _, err := eng2.AppendTermBarrier(5); !errors.Is(err, wal.ErrInvalidTermBarrier) {
		t.Fatalf("AppendTermBarrier(5) again err = %v, want ErrInvalidTermBarrier", err)
	}
	if _, err := eng2.AppendTermBarrier(6); err != nil {
		t.Fatalf("AppendTermBarrier(6): %v", err)
	}
}

// TestTieredRound2_DefragPartialRelocateAbortPreservesTombstone verifies
// Critical #1: when DefragStep relocates r1 from block A to block B and then
// aborts (ErrDefragAborted) on a later record in block A, block A is recorded
// in supersededColdBlocks[r1] so deleting r1 + defragging block B and the
// tombstone block does NOT drop r1's tombstone while block A remains on disk.
func TestTieredRound2_DefragPartialRelocateAbortPreservesTombstone(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9101)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Create r1, r2, and filler runs in Block A so Block A becomes sparse (<50% live)
	// once the filler runs are deleted.
	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	r2 := makeTieredID(rng, clock, acct, env, app, fn)
	createAndFlush := func(id statev2.ID, stepBytes int) {
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"c1"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := eng1.SaveStep(ctx, id, "s1", makeIncompressibleJSONString(rng, stepBytes)); err != nil {
			t.Fatalf("SaveStep: %v", err)
		}
		if err := eng1.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
	}

	createAndFlush(r1, 8<<10)
	createAndFlush(r2, 8<<10)
	var fillers []statev2.ID
	for i := 0; i < 4; i++ {
		fid := makeTieredID(rng, clock, acct, env, app, fn)
		createAndFlush(fid, 24<<10)
		fillers = append(fillers, fid)
	}

	ent1Before, ok := eng1.IndexLookup(r1.RunID)
	if !ok {
		t.Fatalf("IndexLookup(r1) missing")
	}
	blockA := cold.ColdLoc(ent1Before.ColdLoc).BlockID()
	ent2Before, ok := eng1.IndexLookup(r2.RunID)
	if !ok || cold.ColdLoc(ent2Before.ColdLoc).BlockID() != blockA {
		t.Fatalf("expected r1 and r2 in same block %d, got r2 block %d", blockA, cold.ColdLoc(ent2Before.ColdLoc).BlockID())
	}

	// Seal Block A, then delete filler runs (tombstones go into Block B, leaving
	// Block A sparse with only r1 and r2 live).
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock(A): %v", err)
	}
	for _, fid := range fillers {
		if err := eng1.Delete(ctx, fid); err != nil {
			t.Fatalf("Delete(filler): %v", err)
		}
	}
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(fillers): %v", err)
	}

	// Temporarily mark r2 as TierFlushing so DefragStep relocates r1 from Block A
	// to Block B, then hits r2 where IsLive=true & Relocate=false -> ErrDefragAborted.
	sp2, bi2, ok := eng1.index.tryLockSprig(r2.RunID)
	if !ok {
		t.Fatalf("tryLockSprig(r2) failed")
	}
	_, e2, found2 := sp2.findLocked(bi2, r2.RunID)
	if !found2 {
		sp2.mu.Unlock()
		t.Fatalf("r2 missing")
	}
	e2.TierState = TierFlushing
	sp2.mu.Unlock()

	_, defragErr := eng1.DefragStep()

	sp2, bi2, _ = eng1.index.tryLockSprig(r2.RunID)
	_, e2, _ = sp2.findLocked(bi2, r2.RunID)
	e2.TierState = TierCold
	sp2.mu.Unlock()

	if !errors.Is(defragErr, cold.ErrDefragAborted) {
		t.Fatalf("DefragStep error = %v, want ErrDefragAborted", defragErr)
	}

	// Verify r1 relocated off Block A AND Block A is recorded in supersededColdBlocks[r1].
	ent1After, ok := eng1.IndexLookup(r1.RunID)
	if !ok {
		t.Fatalf("IndexLookup(r1) after partial defrag missing")
	}
	blockB := cold.ColdLoc(ent1After.ColdLoc).BlockID()
	if blockB == blockA {
		t.Fatalf("expected r1 to relocate off Block A (%d), still on %d", blockA, blockB)
	}

	// Seal Block B so Block B has only r1 (and filler tombstones), then Delete(r1)
	// and flush r1's tombstone into Block C.
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock(B): %v", err)
	}
	if err := eng1.Delete(ctx, r1); err != nil {
		t.Fatalf("Delete(r1): %v", err)
	}
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(r1): %v", err)
	}
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock(C): %v", err)
	}

	// Block B (0% live) and Block C (0% live, holds r1's tombstone) are sparsest
	// and will be defragged before Block A (which still holds live r2).
	// Run two DefragSteps to recycle Block B and defrag Block C while Block A
	// remains unrecycled!
	for step := 0; step < 2; step++ {
		res, err := eng1.DefragStep()
		if err != nil {
			t.Fatalf("DefragStep(%d): %v", step, err)
		}
		if res.BlockID == blockA {
			t.Fatalf("unexpectedly recycled Block A on step %d", step)
		}
	}
	if bm, ok := eng1.cold.BlockMetaCopy(blockA); !ok || bm.State != cold.BlockSealed {
		t.Fatalf("expected Block A (%d) to remain sealed on disk, got ok=%v state=%v", blockA, ok, bm.State)
	}

	// Roll WAL and reclaim all sealed segments so r1's RecDeleteRun is gone from WAL;
	// recovery now depends solely on r1's cold tombstone surviving Block C's defrag.
	noise := makeIncompressibleJSONString(rng, 20<<10)
	for i := 0; i < 6; i++ {
		pid := makeTieredID(rng, clock, acct, env, app, fn)
		_, _ = eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
		})
		_, _ = eng1.SaveStep(ctx, pid, "n", noise)
		_ = eng1.Delete(ctx, pid)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL(0): %v", err)
	}

	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	if ex, err := eng2.Exists(ctx, r1); err != nil || ex {
		t.Fatalf("Exists(r1) after crash recovery = (%v, %v), want (false, nil) (deleted run resurrected!)", ex, err)
	}
	if ex, err := eng2.Exists(ctx, r2); err != nil || !ex {
		t.Fatalf("Exists(r2) after crash recovery = (%v, %v), want (true, nil)", ex, err)
	}
}

// TestTieredRound2_GenerationMonotonicAboveColdTombstone verifies Critical #2:
// when a run's RunIndex tombstone slot is reclaimed after 5m while its cold
// tombstone remains on disk in an unrecycled >50%-live block, both Migrate and
// post-24h Create install a Generation strictly greater than the on-disk cold
// tombstone so reflushing + crash recovery never silently discards the live run.
func TestTieredRound2_GenerationMonotonicAboveColdTombstone(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, useCreateAfter24h bool) {
		clock := sim.NewSimClock(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9102)
		if useCreateAfter24h {
			rng = sim.NewRand(9103)
		}
		walFS, coldFS := newTieredSimFS(rng)

		openEng := func() *Engine {
			eng, err := New(
				WithClock(clock),
				WithArenaBytes(32<<20),
				WithMaxRuns(512),
				WithPoisonOnFree(true),
				WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
				WithColdStore(coldFS, cold.WithSyncIO(true)),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			return eng
		}

		eng1 := openEng()
		acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
		r1 := makeTieredID(rng, clock, acct, env, app, fn)

		// Bump generation via multiple steps before flushing to Block 1.
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     r1,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"c2"}`)},
		}); err != nil {
			t.Fatalf("Create(r1): %v", err)
		}
		if _, err := eng1.SaveStep(ctx, r1, "s1", []byte(`{"v":1}`)); err != nil {
			t.Fatalf("SaveStep s1: %v", err)
		}
		if _, err := eng1.SaveStep(ctx, r1, "s2", []byte(`{"v":2}`)); err != nil {
			t.Fatalf("SaveStep s2: %v", err)
		}
		if err := eng1.FlushRun(r1.RunID); err != nil {
			t.Fatalf("FlushRun(r1): %v", err)
		}
		// Seal Block 1 so r1's old data block can be recycled alone.
		if err := eng1.SealActiveColdBlock(); err != nil {
			t.Fatalf("SealActiveColdBlock(1): %v", err)
		}

		// Delete r1 (gen >= 4) and flush tombstone into Block 2 alongside a large
		// live anchor run so Block 2 stays >50% live and unrecycled!
		if err := eng1.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete(r1): %v", err)
		}
		if err := eng1.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}
		anchor := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     anchor,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"anchor"}`)},
		}); err != nil {
			t.Fatalf("Create(anchor): %v", err)
		}
		if _, err := eng1.SaveStep(ctx, anchor, "big", makeIncompressibleJSONString(rng, 80<<10)); err != nil {
			t.Fatalf("SaveStep(anchor): %v", err)
		}
		if err := eng1.FlushRun(anchor.RunID); err != nil {
			t.Fatalf("FlushRun(anchor): %v", err)
		}

		// Defrag & recycle Block 1 (r1's old data block, 0% live).
		if _, err := eng1.DefragStep(); err != nil {
			t.Fatalf("DefragStep(Block 1): %v", err)
		}

		// Roll WAL and reclaim so DeleteLSN < OldestRetainedLSN.
		noise := makeIncompressibleJSONString(rng, 20<<10)
		for i := 0; i < 6; i++ {
			pid := makeTieredID(rng, clock, acct, env, app, fn)
			_, _ = eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
				Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
			})
			_, _ = eng1.SaveStep(ctx, pid, "n", noise)
			_ = eng1.Delete(ctx, pid)
		}
		if _, err := eng1.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL(0): %v", err)
		}

		tombGen := eng1.cold.MaxTombstoneGen(r1.RunID)
		if tombGen < 4 {
			t.Fatalf("expected cold MaxTombstoneGen(r1) >= 4, got %d", tombGen)
		}

		// Advance past 5m tombstone TTL (or 25h for Create case) and force r1's
		// RunIndex tombstone slot to be reclaimed by allocating a slot in r1's sprig.
		if useCreateAfter24h {
			clock.Advance(25 * time.Hour)
		} else {
			clock.Advance(10 * time.Minute)
		}
		sp, _, ok := eng1.index.tryLockSprig(r1.RunID)
		if !ok {
			t.Fatalf("tryLockSprig failed")
		}
		sp.reclaimExpiredLocked(eng1.nowSec(), eng1.index.tombstoneTTLSec, 16, true)
		sp.mu.Unlock()
		if _, stillThere := eng1.IndexLookup(r1.RunID); stillThere {
			t.Fatalf("expected r1 RunIndex tombstone slot to be reclaimed")
		}

		// Revive r1 via Migrate (or post-24h Create).
		if useCreateAfter24h {
			if _, err := eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     r1,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"recreated"}`)},
				Steps:  []state.MemoizedStep{{ID: "revived", Data: json.RawMessage(`{"ok":"create"}`)}},
			}); err != nil {
				t.Fatalf("post-24h Create(r1): %v", err)
			}
		} else {
			if err := eng1.Migrate(ctx, statev2.MigrateState{
				Metadata: statev2.Metadata{
					ID:     r1,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"migrated"}`)},
				Steps:  map[string]json.RawMessage{"revived": json.RawMessage(`{"ok":"migrate"}`)},
				Stack:  []string{"revived"},
			}); err != nil {
				t.Fatalf("Migrate(r1): %v", err)
			}
		}

		entRev, ok := eng1.IndexLookup(r1.RunID)
		if !ok || entRev.Generation <= tombGen {
			t.Fatalf("revived Generation=%d, want > cold tombGen=%d", entRev.Generation, tombGen)
		}

		// Flush revived r1 to cold, roll & reclaim WAL so recovery reads ONLY cold.
		if err := eng1.FlushRun(r1.RunID); err != nil {
			t.Fatalf("FlushRun(revived r1): %v", err)
		}
		for i := 0; i < 6; i++ {
			pid := makeTieredID(rng, clock, acct, env, app, fn)
			_, _ = eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
				Events:   []json.RawMessage{json.RawMessage(`{"name":"pad2"}`)},
			})
			_, _ = eng1.SaveStep(ctx, pid, "n", noise)
			_ = eng1.Delete(ctx, pid)
		}
		if _, err := eng1.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL(0) #2: %v", err)
		}

		hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

		eng2 := openEng()
		defer func() { _ = eng2.Close() }()

		st, err := eng2.LoadState(ctx, r1)
		if err != nil {
			t.Fatalf("LoadState(r1) after crash recovery: %v", err)
		}
		if _, ok := st.Steps["revived"]; !ok {
			t.Fatalf("missing revived step after recovery: %+v", st.Steps)
		}
	}

	t.Run("Migrate", func(t *testing.T) { runCase(t, false) })
	t.Run("CreateAfter24h", func(t *testing.T) { runCase(t, true) })
}

// TestTieredRound2_CreateReuseTombstoneAfter24hCrashRecovery verifies Critical #3
// and Medium #9: reusing a >24h cold-tombstoned RunID via Create + SaveStep
// survives a crash before FlushRun, AND a subsequent Delete + FlushTombstones +
// crash does NOT resurrect the run.
func TestTieredRound2_CreateReuseTombstoneAfter24hCrashRecovery(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9104)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	anchor := makeTieredID(rng, clock, acct, env, app, fn)

	// Flush r1 + anchor into Block 1 so Block 1 remains unrecycled.
	for _, id := range []statev2.ID{r1, anchor} {
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"orig"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := eng1.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
	}

	// Delete r1 and flush cold tombstone.
	if err := eng1.Delete(ctx, r1); err != nil {
		t.Fatalf("Delete(r1): %v", err)
	}
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}

	// Advance clock 25h (>24h), recreate r1 reusing its TierTombstone slot,
	// save a step, and CRASH BEFORE FlushRun(r1).
	clock.Advance(25 * time.Hour)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"recreated-25h"}`)},
	}); err != nil {
		t.Fatalf("post-24h Create(r1): %v", err)
	}
	stepPayload := []byte(`{"recreated":true}`)
	if _, err := eng1.SaveStep(ctx, r1, "s-new", stepPayload); err != nil {
		t.Fatalf("SaveStep(r1, s-new): %v", err)
	}

	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	// Reopen: r1 and its step MUST survive!
	eng2 := openEng()
	st, err := eng2.LoadState(ctx, r1)
	if err != nil {
		_ = eng2.Close()
		t.Fatalf("LoadState(r1) after crash before FlushRun: %v", err)
	}
	if !bytes.Equal(st.Steps["s-new"], stepPayload) {
		_ = eng2.Close()
		t.Fatalf("recovered step s-new = %s, want %s", st.Steps["s-new"], stepPayload)
	}

	// Now Delete(r1) a second time, FlushRun? No, flush first then delete & flush tombstones,
	// and crash before WAL reclaim: r1 MUST NOT resurrect!
	if err := eng2.FlushRun(r1.RunID); err != nil {
		_ = eng2.Close()
		t.Fatalf("FlushRun(r1) on eng2: %v", err)
	}
	if err := eng2.Delete(ctx, r1); err != nil {
		_ = eng2.Close()
		t.Fatalf("second Delete(r1): %v", err)
	}
	if err := eng2.FlushTombstones(); err != nil {
		_ = eng2.Close()
		t.Fatalf("second FlushTombstones: %v", err)
	}

	hardCrash(t, eng2, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng3 := openEng()
	defer func() { _ = eng3.Close() }()

	if ex, err := eng3.Exists(ctx, r1); err != nil || ex {
		t.Fatalf("Exists(r1) after second Delete+FlushTombstones+Crash = (%v, %v), want (false, nil)", ex, err)
	}
}

// TestTieredRound2_ConcurrentClaimFinalizationAndReclaimWAL verifies High #4:
// concurrent ClaimFinalization + ReclaimWAL under -race never loses an active
// finalization claim across crash recovery.
func TestTieredRound2_ConcurrentClaimFinalizationAndReclaimWAL(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9105)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	const numWorkers = 4
	const claimsPerWorker = 40
	var heldMu sync.Mutex
	var heldMDs []statev2.Metadata

	stopReclaim := make(chan struct{})
	var reclaimWG sync.WaitGroup
	reclaimWG.Add(1)
	go func() {
		defer reclaimWG.Done()
		for {
			select {
			case <-stopReclaim:
				return
			default:
				_, _ = eng1.ReclaimWAL(0)
			}
		}
	}()

	var workerWG sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		workerWG.Add(1)
		wRng := rng.Derive(fmt.Sprintf("w-%d", w))
		go func(workerID int, r *sim.Rand) {
			defer workerWG.Done()
			pad := makeIncompressibleJSONString(r, 4<<10)
			for i := 0; i < claimsPerWorker; i++ {
				id := makeTieredID(r, clock, acct, env, app, fn)
				md := statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						FunctionVersion: 1,
						Idempotency:     fmt.Sprintf("claim-race-%d-%d", workerID, i),
					}),
				}
				cl, err := eng1.ClaimFinalization(ctx, md)
				if err != nil {
					t.Errorf("ClaimFinalization(%d,%d): %v", workerID, i, err)
					return
				}
				if !cl.Claimed() {
					t.Errorf("expected Claimed=true for (%d,%d)", workerID, i)
					return
				}
				if i%3 == 0 {
					if err := cl.Release(ctx); err != nil {
						t.Errorf("Release(%d,%d): %v", workerID, i, err)
						return
					}
				} else {
					heldMu.Lock()
					heldMDs = append(heldMDs, md)
					heldMu.Unlock()
				}
				// Write & delete a padded run to force frequent WAL segment rotations.
				pid := makeTieredID(r, clock, acct, env, app, fn)
				_, _ = eng1.Create(ctx, statev2.CreateState{
					Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
					Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
				})
				_, _ = eng1.SaveStep(ctx, pid, "p", pad)
				_ = eng1.Delete(ctx, pid)
			}
		}(w, wRng)
	}
	workerWG.Wait()
	close(stopReclaim)
	reclaimWG.Wait()

	if err := eng1.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("final ReclaimWAL: %v", err)
	}

	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	if len(heldMDs) == 0 {
		t.Fatalf("expected non-empty heldMDs")
	}
	for i, md := range heldMDs {
		cl, err := eng2.ClaimFinalization(ctx, md)
		if err != nil {
			t.Fatalf("recovered ClaimFinalization[%d]: %v", i, err)
		}
		if cl.Claimed() {
			t.Fatalf("lost active finalization claim %q after concurrent ClaimFinalization+ReclaimWAL+crash", md.Config.Idempotency)
		}
	}
}

// TestTieredRound2_ConcurrentDeletePrevIdemKeysAndReclaimWAL verifies High #5:
// concurrent Delete (with prevIdemKeys and deletedRunIdemKey) + ReclaimWAL under
// -race never loses prevIdemKeys tombstones or deletedRunIdemKey across crash recovery.
func TestTieredRound2_ConcurrentDeletePrevIdemKeysAndReclaimWAL(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9106)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	type targetRun struct {
		id      statev2.ID
		origKey string
		migKey  string
	}
	const totalRuns = 80
	targets := make([]targetRun, totalRuns)
	for i := 0; i < totalRuns; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		origKey := fmt.Sprintf("del-orig-%d", i)
		migKey := fmt.Sprintf("del-mig-%d", i)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: origKey}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"del-race"}`)},
		}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if err := eng1.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: migKey}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"del-race-mig"}`)},
		}); err != nil {
			t.Fatalf("Migrate %d: %v", i, err)
		}
		targets[i] = targetRun{id: id, origKey: origKey, migKey: migKey}
	}

	stopReclaim := make(chan struct{})
	var reclaimWG sync.WaitGroup
	reclaimWG.Add(1)
	go func() {
		defer reclaimWG.Done()
		for {
			select {
			case <-stopReclaim:
				return
			default:
				_, _ = eng1.ReclaimWAL(0)
			}
		}
	}()

	const numWorkers = 4
	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		wRng := rng.Derive(fmt.Sprintf("dw-%d", w))
		go func(workerID int, r *sim.Rand) {
			defer wg.Done()
			pad := makeIncompressibleJSONString(r, 4<<10)
			for i := workerID; i < totalRuns; i += numWorkers {
				if err := eng1.Delete(ctx, targets[i].id); err != nil {
					t.Errorf("Delete %d: %v", i, err)
					return
				}
				// Force WAL rotations interleaved with Deletes.
				pid := makeTieredID(r, clock, acct, env, app, fn)
				_, _ = eng1.Create(ctx, statev2.CreateState{
					Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
					Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
				})
				_, _ = eng1.SaveStep(ctx, pid, "p", pad)
				_ = eng1.Delete(ctx, pid)
			}
		}(w, wRng)
	}
	wg.Wait()
	close(stopReclaim)
	reclaimWG.Wait()

	if err := eng1.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("final ReclaimWAL: %v", err)
	}

	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	for i, tr := range targets {
		for _, k := range []string{tr.origKey, tr.migKey} {
			ie, err := eng2.LookupIdempotency(ctx, tr.id, k)
			if err != nil || ie == nil || !ie.IsTombstone {
				t.Fatalf("target[%d] LookupIdempotency(%q) = (%+v, %v), want IsTombstone=true", i, k, ie, err)
			}
			other := makeTieredID(rng, clock, acct, env, app, fn)
			if _, err := eng2.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     other,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: k}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"dup-check"}`)},
			}); !errors.Is(err, state.ErrIdentifierTombstone) {
				t.Fatalf("target[%d] Create(%q) = %v, want ErrIdentifierTombstone", i, k, err)
			}
		}
	}
}

// TestTieredRound2_ReclaimWALSealedMaxLSNTOCTOU verifies High #6:
// (a) when SealedSegments == 0, ReclaimWAL returns (0, nil) without writing
// spurious checkpoints; and (b) under T_wal > 0 with concurrent writers sealing
// new WAL segments, clamping reclaimCutoff to SealedMaxLSN+1 guarantees no newly
// sealed segment is reclaimed before its 24h claims/tombstones are checkpointed.
func TestTieredRound2_ReclaimWALSealedMaxLSNTOCTOU(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9107)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func(delay time.Duration) *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(16<<10), wal.WithWALDelay(delay)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng(2 * time.Millisecond)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Part A: with SealedSegments == 0, ReclaimWAL must be a no-op.
	id0 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id0,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "no-sealed"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"ns"}`)},
	}); err != nil {
		t.Fatalf("Create(id0): %v", err)
	}
	if err := eng1.Delete(ctx, id0); err != nil {
		t.Fatalf("Delete(id0): %v", err)
	}
	if err := eng1.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	stBefore := eng1.WALStats()
	if stBefore.SealedSegments != 0 {
		t.Fatalf("expected SealedSegments == 0, got %d", stBefore.SealedSegments)
	}
	reclaimed, err := eng1.ReclaimWAL(0)
	if err != nil || reclaimed != 0 {
		t.Fatalf("ReclaimWAL(0) with 0 sealed = (%d, %v), want (0, nil)", reclaimed, err)
	}
	if stAfter := eng1.WALStats(); stAfter.RecordsWritten != stBefore.RecordsWritten {
		t.Fatalf("ReclaimWAL with 0 sealed wrote %d unexpected records", stAfter.RecordsWritten-stBefore.RecordsWritten)
	}

	// Part B: concurrent writers rotating segments under T_wal > 0 while ReclaimWAL runs.
	var heldMu sync.Mutex
	var heldClaims []statev2.Metadata
	var tombKeys []struct {
		id  statev2.ID
		key string
	}

	stopReclaim := make(chan struct{})
	var rWG sync.WaitGroup
	rWG.Add(1)
	go func() {
		defer rWG.Done()
		for {
			select {
			case <-stopReclaim:
				return
			default:
				_, _ = eng1.ReclaimWAL(0)
			}
		}
	}()

	var wWG sync.WaitGroup
	for w := 0; w < 3; w++ {
		wWG.Add(1)
		wRng := rng.Derive(fmt.Sprintf("toctou-%d", w))
		go func(workerID int, r *sim.Rand) {
			defer wWG.Done()
			pad := makeIncompressibleJSONString(r, 5<<10)
			for i := 0; i < 25; i++ {
				// Active claim.
				cid := makeTieredID(r, clock, acct, env, app, fn)
				md := statev2.Metadata{
					ID:     cid,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("twal-cl-%d-%d", workerID, i)}),
				}
				cl, err := eng1.ClaimFinalization(ctx, md)
				if err != nil || !cl.Claimed() {
					t.Errorf("ClaimFinalization: (%v, %v)", cl.Claimed(), err)
					return
				}
				heldMu.Lock()
				heldClaims = append(heldClaims, md)
				heldMu.Unlock()

				// Create + padded step + Delete to seal WAL segments under T_wal > 0.
				did := makeTieredID(r, clock, acct, env, app, fn)
				dk := fmt.Sprintf("twal-del-%d-%d", workerID, i)
				if _, err := eng1.Create(ctx, statev2.CreateState{
					Metadata: statev2.Metadata{
						ID:     did,
						Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: dk}),
					},
					Events: []json.RawMessage{json.RawMessage(`{"name":"twal"}`)},
				}); err != nil {
					t.Errorf("Create: %v", err)
					return
				}
				_, _ = eng1.SaveStep(ctx, did, "p", pad)
				if err := eng1.Delete(ctx, did); err != nil {
					t.Errorf("Delete: %v", err)
					return
				}
				heldMu.Lock()
				tombKeys = append(tombKeys, struct {
					id  statev2.ID
					key string
				}{id: did, key: dk})
				heldMu.Unlock()
			}
		}(w, wRng)
	}
	wWG.Wait()
	close(stopReclaim)
	rWG.Wait()

	if err := eng1.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("final ReclaimWAL: %v", err)
	}

	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng(0)
	defer func() { _ = eng2.Close() }()

	for i, md := range heldClaims {
		cl, err := eng2.ClaimFinalization(ctx, md)
		if err != nil || cl.Claimed() {
			t.Fatalf("claim[%d] (%s) lost under T_wal>0 ReclaimWAL: claimed=%v err=%v", i, md.Config.Idempotency, cl.Claimed(), err)
		}
	}
	for i, tk := range tombKeys {
		ie, err := eng2.LookupIdempotency(ctx, tk.id, tk.key)
		if err != nil || ie == nil || !ie.IsTombstone {
			t.Fatalf("tombKey[%d] (%s) lost under T_wal>0 ReclaimWAL: ie=%+v err=%v", i, tk.key, ie, err)
		}
	}
}

// TestTieredRound2_ReplayAfterDeleteMigrateFlush verifies High #7a & #7b:
// (7a) Delete -> ReclaimWAL (RecCheckpoint) -> Migrate -> FlushRun -> Crash/Reopen
// does NOT leave a stale deletedRunIdemKey(r1) in idemStore;
// (7b) Create(r1, K1) -> Migrate(r1, K1b) -> Delete(r1) -> Migrate(r1, K2) ->
// FlushRun -> Crash/Reopen preserves tombstones on K1 and K1b while keeping r1 live.
func TestTieredRound2_ReplayAfterDeleteMigrateFlush(t *testing.T) {
	ctx := context.Background()

	t.Run("7a_CheckpointDoesNotStaleDeleteRevivedRun", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9108)
		walFS, coldFS := newTieredSimFS(rng)

		openEng := func() *Engine {
			eng, err := New(
				WithClock(clock),
				WithArenaBytes(32<<20),
				WithPoisonOnFree(true),
				WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
				WithColdStore(coldFS, cold.WithSyncIO(true)),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			return eng
		}

		eng1 := openEng()
		acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
		r1 := makeTieredID(rng, clock, acct, env, app, fn)

		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     r1,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K7a-1"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"7a"}`)},
		}); err != nil {
			t.Fatalf("Create(r1): %v", err)
		}
		if err := eng1.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete(r1): %v", err)
		}

		// Rotate WAL and ReclaimWAL so deletedRunIdemKey(r1) is written into RecCheckpoint.
		noise := makeIncompressibleJSONString(rng, 8<<10)
		for i := 0; i < 4; i++ {
			pid := makeTieredID(rng, clock, acct, env, app, fn)
			_, _ = eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
				Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
			})
			_, _ = eng1.SaveStep(ctx, pid, "n", noise)
			_ = eng1.Delete(ctx, pid)
		}
		if reclaimed, err := eng1.ReclaimWAL(0); err != nil || reclaimed == 0 {
			t.Fatalf("ReclaimWAL(0) = (%d, %v), want > 0", reclaimed, err)
		}

		// Revive r1 via Migrate and FlushRun to cold (recording FlushedLSN > RecCheckpoint.LSN).
		if err := eng1.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     r1,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K7a-2"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"7a-mig"}`)},
		}); err != nil {
			t.Fatalf("Migrate(r1): %v", err)
		}
		if err := eng1.FlushRun(r1.RunID); err != nil {
			t.Fatalf("FlushRun(r1): %v", err)
		}

		hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

		eng2 := openEng()
		defer func() { _ = eng2.Close() }()

		if ex, err := eng2.Exists(ctx, r1); err != nil || !ex {
			t.Fatalf("Exists(r1) = (%v, %v), want (true, nil)", ex, err)
		}
		if eng2.idem.isRunDeleted(r1.RunID, clock.NowMS()) {
			t.Fatalf("expected isRunDeleted(r1) == false after Delete -> ReclaimWAL -> Migrate -> FlushRun -> Crash")
		}
	})

	t.Run("7b_RecDeleteRunPreservesKeyTombstonesWhenRunRevived", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 10, 7, 1, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9109)
		walFS, coldFS := newTieredSimFS(rng)

		openEng := func() *Engine {
			eng, err := New(
				WithClock(clock),
				WithArenaBytes(32<<20),
				WithPoisonOnFree(true),
				WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
				WithColdStore(coldFS, cold.WithSyncIO(true)),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			return eng
		}

		eng1 := openEng()
		acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
		r1 := makeTieredID(rng, clock, acct, env, app, fn)

		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     r1,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K1"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"7b"}`)},
		}); err != nil {
			t.Fatalf("Create(r1, K1): %v", err)
		}
		// Migrate to K1b so K1 becomes a prevIdemKey before Delete.
		if err := eng1.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     r1,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K1b"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"7b-k1b"}`)},
		}); err != nil {
			t.Fatalf("Migrate(r1, K1b): %v", err)
		}
		if err := eng1.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete(r1): %v", err)
		}
		// Revive r1 with K2 and flush to cold (RecDeleteRun remains in WAL with LSN <= FlushedLSN).
		if err := eng1.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     r1,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 3, Idempotency: "K2"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"7b-k2"}`)},
		}); err != nil {
			t.Fatalf("Migrate(r1, K2): %v", err)
		}
		if err := eng1.FlushRun(r1.RunID); err != nil {
			t.Fatalf("FlushRun(r1): %v", err)
		}

		hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

		eng2 := openEng()
		defer func() { _ = eng2.Close() }()

		if ex, err := eng2.Exists(ctx, r1); err != nil || !ex {
			t.Fatalf("Exists(r1) = (%v, %v), want (true, nil)", ex, err)
		}
		if eng2.idem.isRunDeleted(r1.RunID, clock.NowMS()) {
			t.Fatalf("expected isRunDeleted(r1) == false")
		}
		for _, k := range []string{"K1", "K1b"} {
			rOther := makeTieredID(rng, clock, acct, env, app, fn)
			_, err := eng2.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     rOther,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: k}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"dup"}`)},
			})
			if !errors.Is(err, state.ErrIdentifierTombstone) {
				t.Fatalf("Create(rOther, %q) err = %v, want ErrIdentifierTombstone", k, err)
			}
		}
	})
}

// TestTieredRound2_CanReclaimTombstoneChecksSupersededColdBlocks verifies Medium #8:
// after FlushRun -> Migrate(hot) -> Delete(hot), canReclaimTombstone MUST return
// false while the superseded cold block is unrecycled, and MUST return true and
// clean up supersededColdBlocks[runID] once the block is recycled.
func TestTieredRound2_CanReclaimTombstoneChecksSupersededColdBlocks(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9110)
	walFS, coldFS := newTieredSimFS(rng)

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(32<<20),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(32<<10)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	anchor := makeTieredID(rng, clock, acct, env, app, fn)

	for _, id := range []statev2.ID{r1, anchor} {
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"m8"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := eng.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
	}

	// Migrate(r1) moves r1 back to hot (ColdLoc == 0) and records Block 1 in supersededColdBlocks[r1].
	if err := eng.Migrate(ctx, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"m8-mig"}`)},
	}); err != nil {
		t.Fatalf("Migrate(r1): %v", err)
	}

	// Hot Delete(r1): oldColdLoc is zero so tombTargetBlocks[r1] is empty, while
	// supersededColdBlocks[r1] still holds Block 1!
	if err := eng.Delete(ctx, r1); err != nil {
		t.Fatalf("Delete(r1): %v", err)
	}
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}

	// Roll WAL and reclaim so DeleteLSN < OldestRetainedLSN.
	noise := makeIncompressibleJSONString(rng, 12<<10)
	for i := 0; i < 6; i++ {
		pid := makeTieredID(rng, clock, acct, env, app, fn)
		_, _ = eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
		})
		_, _ = eng.SaveStep(ctx, pid, "n", noise)
		_ = eng.Delete(ctx, pid)
	}
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL(0): %v", err)
	}

	// Advance past 5m tombstone TTL.
	clock.Advance(10 * time.Minute)

	// While Block 1 (holding anchor and superseded r1) is NOT recycled,
	// cold.HasOnDiskBlocks(r1) MUST remain true so cold defrag preserves r1's
	// tombstone, while RunIndex's slot stays unpinned.
	if !eng.cold.HasOnDiskBlocks(r1.RunID) {
		t.Fatalf("expected cold.HasOnDiskBlocks(r1) == true while superseded cold block was still unrecycled")
	}

	// Delete anchor, flush tombstones, seal, and defrag so Block 1 IS recycled.
	if err := eng.Delete(ctx, anchor); err != nil {
		t.Fatalf("Delete(anchor): %v", err)
	}
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(anchor): %v", err)
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	drainColdDefrag(t, eng)

	// Now cold.HasOnDiskBlocks(r1) MUST be false.
	if eng.cold.HasOnDiskBlocks(r1.RunID) {
		t.Fatalf("expected cold.HasOnDiskBlocks(r1) == false after Block 1 was recycled")
	}
}

// TestTieredRound2_RestartDoesNotExtendDeletedRunTTL verifies Medium #9:
// restarting with a cold tombstone still on disk does NOT reset deletedRunIdemKey
// to a fresh 24h TTL; within 24h the original expiry is enforced, and past 24h
// deletedRunIdemKey is expired and Create(r1) is allowed.
func TestTieredRound2_RestartDoesNotExtendDeletedRunTTL(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9111)
	walFS, coldFS := newTieredSimFS(rng)

	openEng := func() *Engine {
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(32<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	anchor := makeTieredID(rng, clock, acct, env, app, fn)

	for _, id := range []statev2.ID{r1, anchor} {
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"m9"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := eng1.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
	}

	// Delete r1 at T=0, flush cold tombstone, and roll+reclaim WAL so only
	// RecCheckpoint retains deletedRunIdemKey(r1) with original expiry T=24h.
	if err := eng1.Delete(ctx, r1); err != nil {
		t.Fatalf("Delete(r1): %v", err)
	}
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	noise := makeIncompressibleJSONString(rng, 12<<10)
	for i := 0; i < 6; i++ {
		pid := makeTieredID(rng, clock, acct, env, app, fn)
		_, _ = eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
		})
		_, _ = eng1.SaveStep(ctx, pid, "n", noise)
		_ = eng1.Delete(ctx, pid)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL(0): %v", err)
	}

	// Restart 1 at T=12h: still within original 24h TTL -> Create(r1, "") must return ErrIdentifierTombstone.
	clock.Advance(12 * time.Hour)
	hardCrash(t, eng1, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	if _, err := eng2.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"m9-blocked-12h"}`)},
	}); !errors.Is(err, state.ErrIdentifierTombstone) {
		_ = eng2.Close()
		t.Fatalf("at T=12h Create(r1, '') = %v, want ErrIdentifierTombstone", err)
	}

	// Restart 2 at T=25h (13h later, > original 24h TTL, while cold tombstone is STILL
	// on disk): original empty-key tombstone MUST have expired (NOT extended to T=36h
	// or T=49h!) and Create(r1, "") must succeed.
	clock.Advance(13 * time.Hour)
	hardCrash(t, eng2, nil, walFS, coldFS, sim.PowerLossDropAll)

	eng3 := openEng()
	defer func() { _ = eng3.Close() }()

	if _, err := eng3.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"m9-recreated"}`)},
	}); err != nil {
		t.Fatalf("at T=25h Create(r1) err = %v, want nil", err)
	}
}

// preadHookFS wraps a sys.FileStore to intercept Pread calls on a target file
// and offset so deterministic tests can inject an operation in the exact window
// between DefragOneBlock's IsLive+readRecordFrame and Relocate.
type preadHookFS struct {
	sys.FileStore
	mu          sync.Mutex
	targetName  string
	targetOff   int64
	afterPread  func()
	hookFired   bool
}

func (fs *preadHookFS) Open(name string) (sys.File, error) {
	f, err := fs.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &preadHookFile{File: f, fs: fs, name: name}, nil
}

type preadHookFile struct {
	sys.File
	fs   *preadHookFS
	name string
}

func (f *preadHookFile) Pread(p []byte, off int64) (int, error) {
	n, err := f.File.Pread(p, off)
	if err != nil {
		return n, err
	}
	f.fs.mu.Lock()
	var fn func()
	if f.fs.afterPread != nil && !f.fs.hookFired && f.name == f.fs.targetName && off == f.fs.targetOff {
		f.fs.hookFired = true
		fn = f.fs.afterPread
	}
	f.fs.mu.Unlock()
	if fn != nil {
		fn()
	}
	return n, nil
}

// TestTieredHardCrash_DefragDeleteRaceNoResurrection verifies Resurrection Path #1:
// when DefragStep copies live r1 from Block 1 into Block 2 while racing with
// Delete(r1) (so Relocate returns false and Block 1 is recycled while Block 2
// still holds the orphaned copy of r1), IsTombstoneNeeded and canReclaimTombstone
// MUST consult cold.HasOnDiskBlocks(r1) so defragging the tombstone block
// preserves r1's tombstone and r1 NEVER resurrects across a hardCrash + reopen.
func TestTieredHardCrash_DefragDeleteRaceNoResurrection(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9201)
	walFS, coldFS := newTieredSimFS(rng)
	hookFS := &preadHookFS{FileStore: coldFS}

	var curPClk *processClock
	openEng := func(useHook bool) *Engine {
		curPClk = newProcessClock(clock)
		var cfs sys.FileStore = coldFS
		if useHook {
			cfs = hookFS
		}
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(32<<10)),
			WithColdStore(cfs, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng(true)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "race-r1"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"race-r1"}`)},
	}); err != nil {
		t.Fatalf("Create(r1): %v", err)
	}
	if _, err := eng1.SaveStep(ctx, r1, "s1", makeIncompressibleJSONString(rng, 16<<10)); err != nil {
		t.Fatalf("SaveStep(r1): %v", err)
	}
	if err := eng1.FlushRun(r1.RunID); err != nil {
		t.Fatalf("FlushRun(r1): %v", err)
	}

	// Add filler runs into Block 1 so deleting them makes Block 1 sparse (<50% live).
	var fillers []statev2.ID
	for i := 0; i < 4; i++ {
		fid := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: fid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"filler"}`)},
		}); err != nil {
			t.Fatalf("Create filler %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, fid, "f", makeIncompressibleJSONString(rng, 24<<10)); err != nil {
			t.Fatalf("SaveStep filler %d: %v", i, err)
		}
		if err := eng1.FlushRun(fid.RunID); err != nil {
			t.Fatalf("FlushRun filler %d: %v", i, err)
		}
		fillers = append(fillers, fid)
	}

	ent1, ok := eng1.IndexLookup(r1.RunID)
	if !ok {
		t.Fatalf("IndexLookup(r1) missing")
	}
	r1BlockID, r1PageOff, _, _, _ := cold.DecodeColdLoc(cold.ColdLoc(ent1.ColdLoc))

	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock(Block 1): %v", err)
	}
	for _, fid := range fillers {
		if err := eng1.Delete(ctx, fid); err != nil {
			t.Fatalf("Delete(filler): %v", err)
		}
	}
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(fillers): %v", err)
	}

	// Arm one-shot hook: right after DefragOneBlock confirms IsLive(r1)==true and
	// reads r1 from Block 1, Delete(r1) runs BEFORE DefragOneBlock writes the
	// orphaned copy into Block 2 and calls Relocate(r1).
	var deleteErr error
	hookFS.mu.Lock()
	hookFS.targetName = fmt.Sprintf("blk-%06d.dat", r1BlockID)
	hookFS.targetOff = int64(r1PageOff) * cold.PageSize
	hookFS.afterPread = func() {
		deleteErr = eng1.Delete(ctx, r1)
	}
	hookFS.mu.Unlock()

	defragRes, err := eng1.DefragStep()
	if err != nil {
		t.Fatalf("DefragStep(Block 1): %v", err)
	}
	if deleteErr != nil {
		t.Fatalf("racing Delete(r1): %v", deleteErr)
	}
	hookFS.mu.Lock()
	fired := hookFS.hookFired
	hookFS.mu.Unlock()
	if !fired {
		t.Fatalf("expected Defrag-vs-Delete race hook to fire on %s off=%d", hookFS.targetName, hookFS.targetOff)
	}
	if defragRes.BlockID != r1BlockID {
		t.Fatalf("DefragStep recycled block %d, want Block 1 (%d)", defragRes.BlockID, r1BlockID)
	}

	// Block 1 is now recycled, YET Block 2 holds the orphaned copy of r1!
	if !eng1.cold.HasOnDiskBlocks(r1.RunID) {
		t.Fatalf("expected cold.HasOnDiskBlocks(r1) == true for orphaned copy in Block 2")
	}
	block2Refs := eng1.cold.RunBlockRefs(r1.RunID)
	if len(block2Refs) != 1 {
		t.Fatalf("expected exactly 1 on-disk block (Block 2) for orphaned r1, got %+v", block2Refs)
	}
	block2ID := block2Refs[0].BlockID

	// Fill Block 2 with live sleepers until Block 2 auto-seals (~95% live,
	// ineligible for sparse defrag) WITHOUT calling SealActiveColdBlock yet,
	// so r1's buffered tombstone flushes into the new Block 3!
	sleeperPayload := makeJSONString(200<<10, 'R')
	var block3Sleeper statev2.ID
	for i := 0; i < 24; i++ {
		sid := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: sid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"sleeper"}`)},
		}); err != nil {
			t.Fatalf("Create sleeper %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, sid, "big", sleeperPayload); err != nil {
			t.Fatalf("SaveStep sleeper %d: %v", i, err)
		}
		if err := eng1.FlushRun(sid.RunID); err != nil {
			t.Fatalf("FlushRun sleeper %d: %v", i, err)
		}
		se, _ := eng1.IndexLookup(sid.RunID)
		if cold.ColdLoc(se.ColdLoc).BlockID() != block2ID {
			block3Sleeper = sid
			break
		}
	}
	if block3Sleeper.RunID.IsZero() {
		t.Fatalf("expected sleepers to fill and auto-seal Block 2 (%d)", block2ID)
	}
	// Delete the single sleeper that landed in Block 3 so Block 3 becomes 0% live
	// once sealed, holding r1's tombstone.
	if err := eng1.Delete(ctx, block3Sleeper); err != nil {
		t.Fatalf("Delete(block3Sleeper): %v", err)
	}

	// Flush r1's tombstone into sparse Block 3 and seal Block 3.
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(r1): %v", err)
	}
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock(Block 3): %v", err)
	}

	// Roll & reclaim WAL so RecDeleteRun(r1) is gone from WAL.
	noise := makeIncompressibleJSONString(rng, 16<<10)
	for i := 0; i < 6; i++ {
		pid := makeTieredID(rng, clock, acct, env, app, fn)
		_, _ = eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
		})
		_, _ = eng1.SaveStep(ctx, pid, "n", noise)
		_ = eng1.Delete(ctx, pid)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL(0): %v", err)
	}

	// Defrag Block 3 (tombstone block): MUST preserve r1's tombstone because
	// Block 2 still holds the orphaned copy of r1!
	tombDefrag, err := eng1.DefragStep()
	if err != nil {
		t.Fatalf("DefragStep(Block 3): %v", err)
	}
	if tombDefrag.TombstonesPreserved < 1 {
		t.Fatalf("expected TombstonesPreserved >= 1 for orphaned copy of r1, got %+v", tombDefrag)
	}

	// Advance clock > 5m tombstone TTL: cold.HasOnDiskBlocks(r1) MUST still be true!
	clock.Advance(10 * time.Minute)
	if !eng1.cold.HasOnDiskBlocks(r1.RunID) {
		t.Fatalf("expected cold.HasOnDiskBlocks(r1)==true while Block 2 still holds orphaned copy")
	}

	// Hard crash and reopen: r1 MUST NOT resurrect!
	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng(false)
	defer func() { _ = eng2.Close() }()

	if ex, err := eng2.Exists(ctx, r1); err != nil || ex {
		t.Fatalf("Exists(r1) after hardCrash = (%v, %v), want (false, nil) (Path #1 resurrection!)", ex, err)
	}
	if _, err := eng2.LoadMetadata(ctx, r1); !statev2.IsRunNotFound(err) {
		t.Fatalf("LoadMetadata(r1) after hardCrash = %v, want ErrRunNotFound", err)
	}
}

// TestTieredHardCrash_SupersededGenSurvivesRestartAndDelete verifies Resurrection Path #2:
// flush r1 gen=1 into >50%-live Block 1 (seal) -> update r1 -> flush gen=2 into
// Block 2 (seal) -> hardCrash/restart -> Delete(r1) -> FlushTombstones (Block 3) ->
// defrag Block 2 -> defrag Block 3 -> hardCrash/restart -> r1 (gen=1 in Block 1)
// MUST NOT resurrect!
func TestTieredHardCrash_SupersededGenSurvivesRestartAndDelete(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9202)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func() *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(32<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(32<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Pack 13 x 200 KiB sleepers (~65% live) + r1 gen=1 into Block 1 and seal Block 1.
	sleeperPayload := makeJSONString(200<<10, 'P')
	for i := 0; i < 13; i++ {
		sid := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: sid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"sleeper"}`)},
		}); err != nil {
			t.Fatalf("Create sleeper %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, sid, "big", sleeperPayload); err != nil {
			t.Fatalf("SaveStep sleeper %d: %v", i, err)
		}
		if err := eng1.FlushRun(sid.RunID); err != nil {
			t.Fatalf("FlushRun sleeper %d: %v", i, err)
		}
	}

	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "path2-r1"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"path2"}`)},
	}); err != nil {
		t.Fatalf("Create(r1): %v", err)
	}
	if _, err := eng1.SaveStep(ctx, r1, "s1", []byte(`{"gen":1}`)); err != nil {
		t.Fatalf("SaveStep(r1, s1): %v", err)
	}
	if err := eng1.FlushRun(r1.RunID); err != nil {
		t.Fatalf("FlushRun(r1) gen=1: %v", err)
	}
	entGen1, ok := eng1.IndexLookup(r1.RunID)
	if !ok {
		t.Fatalf("IndexLookup(r1) gen=1 missing")
	}
	block1ID := cold.ColdLoc(entGen1.ColdLoc).BlockID()
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock(Block 1): %v", err)
	}

	// Update r1 (wakeup to TierColdWithHotDelta) and flush gen=2 into Block 2, then seal Block 2.
	if _, err := eng1.SaveStep(ctx, r1, "s2", []byte(`{"gen":2}`)); err != nil {
		t.Fatalf("SaveStep(r1, s2): %v", err)
	}
	if err := eng1.FlushRun(r1.RunID); err != nil {
		t.Fatalf("FlushRun(r1) gen=2: %v", err)
	}
	entGen2, ok := eng1.IndexLookup(r1.RunID)
	if !ok {
		t.Fatalf("IndexLookup(r1) gen=2 missing")
	}
	block2ID := cold.ColdLoc(entGen2.ColdLoc).BlockID()
	if block2ID == block1ID {
		t.Fatalf("expected gen=2 in distinct Block 2, got same block %d", block1ID)
	}
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock(Block 2): %v", err)
	}

	// Restart #1: cold.Recover() MUST rediscover BOTH Block 1 (superseded gen=1)
	// and Block 2 (live gen=2) in runBlocks[r1]!
	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	if refs := eng2.cold.RunBlockRefs(r1.RunID); len(refs) < 2 {
		_ = eng2.Close()
		t.Fatalf("after restart #1 expected >= 2 on-disk blocks for r1 (Block 1 + Block 2), got %+v", refs)
	}

	// Delete(r1) -> FlushTombstones into Block 3 -> seal Block 3.
	if err := eng2.Delete(ctx, r1); err != nil {
		_ = eng2.Close()
		t.Fatalf("Delete(r1): %v", err)
	}
	if err := eng2.FlushTombstones(); err != nil {
		_ = eng2.Close()
		t.Fatalf("FlushTombstones(r1): %v", err)
	}
	if err := eng2.SealActiveColdBlock(); err != nil {
		_ = eng2.Close()
		t.Fatalf("SealActiveColdBlock(Block 3): %v", err)
	}

	// Roll & reclaim WAL so RecDeleteRun(r1) is gone from WAL.
	noise := makeIncompressibleJSONString(rng, 16<<10)
	for i := 0; i < 6; i++ {
		pid := makeTieredID(rng, clock, acct, env, app, fn)
		_, _ = eng2.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
		})
		_, _ = eng2.SaveStep(ctx, pid, "n", noise)
		_ = eng2.Delete(ctx, pid)
	}
	if _, err := eng2.ReclaimWAL(0); err != nil {
		_ = eng2.Close()
		t.Fatalf("ReclaimWAL(0): %v", err)
	}

	// Defrag Block 2 (gen=2, 0% live) and Block 3 (tombstone, 0% live) while Block 1
	// (~65% live with superseded gen=1) stays unrecycled.
	preserved := 0
	for step := 0; step < 2; step++ {
		res, err := eng2.DefragStep()
		if err != nil {
			_ = eng2.Close()
			t.Fatalf("DefragStep(%d): %v", step, err)
		}
		if res.BlockID == block1ID {
			_ = eng2.Close()
			t.Fatalf("unexpectedly recycled Block 1 on step %d", step)
		}
		preserved += res.TombstonesPreserved
	}
	if preserved < 1 {
		_ = eng2.Close()
		t.Fatalf("expected r1's tombstone preserved when defragging Block 3 while Block 1 holds gen=1, got preserved=%d", preserved)
	}
	if !eng2.cold.HasOnDiskBlocks(r1.RunID) {
		_ = eng2.Close()
		t.Fatalf("expected HasOnDiskBlocks(r1)==true for Block 1 gen=1")
	}

	// Advance clock > 5m tombstone TTL: cold.HasOnDiskBlocks(r1) MUST still be true!
	clock.Advance(10 * time.Minute)
	if !eng2.cold.HasOnDiskBlocks(r1.RunID) {
		_ = eng2.Close()
		t.Fatalf("expected cold.HasOnDiskBlocks(r1)==true while superseded gen=1 still sits in Block 1")
	}

	// Restart #2: r1 (gen=1 in Block 1) MUST NOT resurrect!
	hardCrash(t, eng2, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng3 := openEng()
	defer func() { _ = eng3.Close() }()

	if ex, err := eng3.Exists(ctx, r1); err != nil || ex {
		t.Fatalf("Exists(r1) after restart #2 = (%v, %v), want (false, nil) (Path #2 resurrection!)", ex, err)
	}
	if _, err := eng3.LoadMetadata(ctx, r1); !statev2.IsRunNotFound(err) {
		t.Fatalf("LoadMetadata(r1) after restart #2 = %v, want ErrRunNotFound", err)
	}
}

// TestTieredHardCrash_Path3HotDeleteReclaimRestartCreateNewKey verifies hot
// delete -> WAL reclaim -> hardCrash -> reopen idempotency and Redis/Oracle
// recreate parity:
//   - Create(r1, "K1") -> Delete(r1) -> ReclaimWAL -> crash -> reopen ->
//     Create(r1, "K1") MUST return state.ErrIdentifierTombstone;
//   - Create(rEmpty, "") -> Delete(rEmpty) -> ReclaimWAL -> crash -> reopen ->
//     Create(rEmpty, "") MUST return state.ErrIdentifierTombstone;
//   - Create(r1, "K2") (brand-new key on same r1) cleanly creates a fresh run
//     with higher Generation (matching Redis & sim.Oracle).
func TestTieredHardCrash_Path3HotDeleteReclaimRestartCreateNewKey(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, fillSprig bool) {
		clock := sim.NewSimClock(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9203)
		if fillSprig {
			rng = sim.NewRand(9204)
		}
		walFS, coldFS := newTieredSimFS(rng)

		var curPClk *processClock
		openEng := func(tinySprig bool) *Engine {
			curPClk = newProcessClock(clock)
			opts := []Option{
				WithClock(curPClk),
				WithArenaBytes(16 << 20),
				WithPoisonOnFree(true),
				WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
				WithColdStore(coldFS, cold.WithSyncIO(true)),
			}
			if tinySprig {
				opts = append(opts, WithMaxRuns(4), WithNumSprigs(1))
			}
			eng, err := New(opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			return eng
		}

		eng1 := openEng(false)
		acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

		// Hot Create(r1, "K1") and empty-key Create(rEmpty, ""), then Delete both.
		r1 := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     r1,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K1"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"path3"}`)},
		}); err != nil {
			t.Fatalf("Create(r1, K1): %v", err)
		}
		if err := eng1.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete(r1): %v", err)
		}
		rEmpty := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     rEmpty,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"path3-empty"}`)},
		}); err != nil {
			t.Fatalf("Create(rEmpty, ''): %v", err)
		}
		if err := eng1.Delete(ctx, rEmpty); err != nil {
			t.Fatalf("Delete(rEmpty): %v", err)
		}

		// Roll WAL and ReclaimWAL(0) so RecCreateRun and RecDeleteRun are gone and
		// RecCheckpoint is the ONLY record left for r1 and rEmpty.
		noise := makeIncompressibleJSONString(rng, 8<<10)
		for i := 0; i < 6; i++ {
			pid := makeTieredID(rng, clock, acct, env, app, fn)
			if _, err := eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
				Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
			}); err != nil {
				t.Fatalf("Create pad %d: %v", i, err)
			}
			if _, err := eng1.SaveStep(ctx, pid, "n", noise); err != nil {
				t.Fatalf("SaveStep pad %d: %v", i, err)
			}
			if err := eng1.Delete(ctx, pid); err != nil {
				t.Fatalf("Delete pad %d: %v", i, err)
			}
		}
		if reclaimed, err := eng1.ReclaimWAL(0); err != nil || reclaimed == 0 {
			t.Fatalf("ReclaimWAL(0) = (%d, %v), want > 0", reclaimed, err)
		}

		if fillSprig {
			for i := 0; i < 4; i++ {
				lid := makeTieredID(rng, clock, acct, env, app, fn)
				if _, err := eng1.Create(ctx, statev2.CreateState{
					Metadata: statev2.Metadata{ID: lid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
					Events:   []json.RawMessage{json.RawMessage(`{"name":"live-fill"}`)},
				}); err != nil {
					t.Fatalf("Create live filler %d: %v", i, err)
				}
				if err := eng1.FlushRun(lid.RunID); err != nil {
					t.Fatalf("FlushRun live filler %d: %v", i, err)
				}
			}
		}

		hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

		eng2 := openEng(fillSprig)
		defer func() { _ = eng2.Close() }()

		// 1. Re-using tombstoned explicit key "K1" MUST return ErrIdentifierTombstone!
		if _, err := eng2.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     r1,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K1"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"resurrect-k1"}`)},
		}); !errors.Is(err, state.ErrIdentifierTombstone) {
			t.Fatalf("Create(r1, K1) after RecCheckpoint replay = %v, want ErrIdentifierTombstone", err)
		}

		// 2. Re-using tombstoned empty key "" for rEmpty MUST return ErrIdentifierTombstone!
		if _, err := eng2.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     rEmpty,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"resurrect-empty"}`)},
		}); !errors.Is(err, state.ErrIdentifierTombstone) {
			t.Fatalf("Create(rEmpty, '') after RecCheckpoint replay = %v, want ErrIdentifierTombstone", err)
		}

		if !fillSprig {
			// 3. Recreating r1 with a brand-new key "K2" cleanly creates a fresh
			// run with a valid Generation (matching Redis & sim.Oracle).
			if _, err := eng2.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     r1,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K2"}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"recreate-k2"}`)},
			}); err != nil {
				t.Fatalf("Create(r1, K2) after RecCheckpoint replay = %v, want nil", err)
			}
			ent, found := eng2.IndexLookup(r1.RunID)
			if !found || !ent.IsLive() || ent.Generation == 0 {
				t.Fatalf("expected live recreated r1 with Generation > 0, found=%v ent=%+v", found, ent)
			}
		}
	}

	t.Run("NormalSprig", func(t *testing.T) { runCase(t, false) })
	t.Run("FullSprig", func(t *testing.T) { runCase(t, true) })
}

// TestTieredHardCrash_IdleShardWALTimer verifies that under T_wal = 10ms, a
// single Create + SaveStep on an otherwise idle shard is durably flushed by
// WAL's background AfterFunc timer once SimClock advances 15ms (NO second write,
// NO FlushWAL, NO Close), surviving a true hardCrash + reopen.
func TestTieredHardCrash_IdleShardWALTimer(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9205)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func(delay time.Duration) *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),
			WithWALDelay(delay),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng(10 * time.Millisecond)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	stepData := []byte(`{"idle_timer":"flushed"}`)

	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "idle-wal-timer"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"idle-timer"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := eng1.SaveStep(ctx, r1, "s1", stepData); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}
	if st := eng1.WALStats(); st.DurableLSN >= st.StagedLSN {
		t.Fatalf("expected buffered WAL records before timer fires: durable=%d staged=%d", st.DurableLSN, st.StagedLSN)
	}

	// Advance virtual time 15ms (> 10ms T_wal) with NO second write and NO FlushWAL.
	clock.Advance(15 * time.Millisecond)
	if st := eng1.WALStats(); st.DurableLSN != st.StagedLSN {
		t.Fatalf("expected background WAL timer to flush idle shard: durable=%d staged=%d", st.DurableLSN, st.StagedLSN)
	}

	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng(10 * time.Millisecond)
	defer func() { _ = eng2.Close() }()

	got, err := eng2.LoadState(ctx, r1)
	if err != nil {
		t.Fatalf("LoadState(r1) after idle-timer hardCrash: %v", err)
	}
	if !bytes.Equal(got.Steps["s1"], stepData) {
		t.Fatalf("step s1 = %q, want %q", string(got.Steps["s1"]), string(stepData))
	}
}

// TestTieredHardCrash_SetWALDelayDropIdleShard verifies that under T_wal = 10s,
// a single Create followed by SetWALDelay(0) immediately flushes the idle shard
// (NO second write, NO FlushWAL, NO Close) and survives a true hardCrash + reopen.
func TestTieredHardCrash_SetWALDelayDropIdleShard(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9206)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func(delay time.Duration) *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),
			WithWALDelay(delay),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng(10 * time.Second)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	r1 := makeTieredID(rng, clock, acct, env, app, fn)

	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "drop-delay-idle"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"drop-delay"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if st := eng1.WALStats(); st.DurableLSN >= st.StagedLSN {
		t.Fatalf("expected Create buffered under T_wal=10s: durable=%d staged=%d", st.DurableLSN, st.StagedLSN)
	}

	// Drop T_wal to 0 on idle shard with NO second write and NO FlushWAL.
	eng1.SetWALDelay(0)
	if st := eng1.WALStats(); st.DurableLSN != st.StagedLSN {
		t.Fatalf("expected SetWALDelay(0) to immediately flush idle shard: durable=%d staged=%d", st.DurableLSN, st.StagedLSN)
	}

	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng(0)
	defer func() { _ = eng2.Close() }()

	got, err := eng2.LoadState(ctx, r1)
	if err != nil {
		t.Fatalf("LoadState(r1) after SetWALDelay(0) hardCrash: %v", err)
	}
	if got.Metadata.ID.RunID != r1.RunID {
		t.Fatalf("recovered RunID = %s, want %s", got.Metadata.ID.RunID, r1.RunID)
	}
}

// TestTieredHardCrash_MidOpFuzzWithWALDelay runs a deterministic randomized
// workload under T_wal = 2ms interleaving Create, SaveStep, UpdateMetadata,
// Delete, Migrate, FlushRun, FlushTombstones, DefragStep, and ReclaimWAL with
// SimClock advances and true hardCrash power loss BOTH right after the T_wal
// timer fires AND while uncommitted writes are still staged. Verifies 0 lost
// durable writes, 0 resurrected deletes, 0 corrupt reads, and 0 leaks at quiescence.
func TestTieredHardCrash_MidOpFuzzWithWALDelay(t *testing.T) {
	seeds := []uint64{9301, 9302, 9303}
	crashModes := []sim.PowerLossMode{
		sim.PowerLossDropAll,
		sim.PowerLossReorderSubset,
		sim.PowerLossTornPage,
	}

	type runState struct {
		id      statev2.ID
		live    bool
		deleted bool
		reqVer  int
		steps   map[string][]byte
	}
	type stagedMutation struct {
		lsn     uint64
		kind    string // "create", "step", "meta", "migrate", "delete"
		id      statev2.ID
		stepID  string
		stepVal []byte
		reqVer  int
	}

	cloneRunMap := func(src map[ulid.ULID]*runState) map[ulid.ULID]*runState {
		out := make(map[ulid.ULID]*runState, len(src))
		for k, v := range src {
			cp := &runState{
				id:      v.id,
				live:    v.live,
				deleted: v.deleted,
				reqVer:  v.reqVer,
				steps:   make(map[string][]byte, len(v.steps)),
			}
			for sk, sv := range v.steps {
				cp.steps[sk] = append([]byte(nil), sv...)
			}
			out[k] = cp
		}
		return out
	}
	applyMut := func(m map[ulid.ULID]*runState, op stagedMutation) {
		switch op.kind {
		case "create":
			m[op.id.RunID] = &runState{
				id:     op.id,
				live:   true,
				reqVer: op.reqVer,
				steps:  make(map[string][]byte),
			}
		case "step":
			if rs, ok := m[op.id.RunID]; ok && rs.live {
				rs.steps[op.stepID] = append([]byte(nil), op.stepVal...)
			}
		case "meta":
			if rs, ok := m[op.id.RunID]; ok && rs.live {
				rs.reqVer = op.reqVer
			}
		case "migrate":
			steps := make(map[string][]byte)
			if op.stepID != "" {
				steps[op.stepID] = append([]byte(nil), op.stepVal...)
			}
			m[op.id.RunID] = &runState{
				id:     op.id,
				live:   true,
				reqVer: op.reqVer,
				steps:  steps,
			}
		case "delete":
			if rs, ok := m[op.id.RunID]; ok {
				rs.live = false
				rs.deleted = true
				rs.steps = nil
			}
		}
	}

	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			ctx := context.Background()
			rng := sim.NewRand(seed)
			clock := sim.NewSimClock(time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))
			walFS, coldFS := newTieredSimFS(rng)

			var curPClk *processClock
			openEng := func() *Engine {
				curPClk = newProcessClock(clock)
				eng, err := New(
					WithClock(curPClk),
					WithArenaBytes(32<<20),
					WithMaxRuns(1024),
					WithPoisonOnFree(true),
					WithWALDelay(2*time.Millisecond),
					WithWALStore(walFS, wal.WithSegmentBytes(32<<10)),
					WithColdStore(coldFS, cold.WithSyncIO(true)),
				)
				if err != nil {
					t.Fatalf("seed=%d New/Recover: %v", seed, err)
				}
				return eng
			}

			eng := openEng()
			defer func() {
				if eng != nil {
					_ = eng.Close()
				}
			}()

			acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
			durable := make(map[ulid.ULID]*runState)
			var staged []stagedMutation
			var knownIDs []statev2.ID

			syncDurable := func() {
				dLSN := eng.DurableLSN()
				keep := staged[:0]
				for _, m := range staged {
					if m.lsn <= dLSN {
						applyMut(durable, m)
					} else {
						keep = append(keep, m)
					}
				}
				staged = keep
			}

			verifyRecovered := func(op int, label string) {
				t.Helper()
				// Build every valid prefix of staged mutations on top of durable.
				// Crash recovery MUST match some prefix k in [0..len(staged)]
				// (actually exact recovered DurableLSN prefix, so all ops <= recLSN
				// are present and all ops > recLSN are absent!).
				recLSN := eng.DurableLSN()
				expected := cloneRunMap(durable)
				for _, m := range staged {
					if m.lsn <= recLSN {
						applyMut(expected, m)
					}
				}

				// 1. Every durably committed mutation must never be lost (recLSN >= max durable LSN).
				for _, id := range knownIDs {
					exp := expected[id.RunID]
					ex, err := eng.Exists(ctx, id)
					if err != nil {
						t.Fatalf("seed=%d op=%d [%s] Exists(%s): %v", seed, op, label, id.RunID, err)
					}
					wantLive := exp != nil && exp.live
					if ex != wantLive {
						t.Fatalf("seed=%d op=%d [%s] Exists(%s) = %v, want %v (recLSN=%d)",
							seed, op, label, id.RunID, ex, wantLive, recLSN)
					}
					if !wantLive {
						if _, err := eng.LoadMetadata(ctx, id); !statev2.IsRunNotFound(err) {
							t.Fatalf("seed=%d op=%d [%s] LoadMetadata(deleted/absent %s) = %v, want ErrRunNotFound",
								seed, op, label, id.RunID, err)
						}
						continue
					}
					st, err := eng.LoadState(ctx, id)
					if err != nil {
						t.Fatalf("seed=%d op=%d [%s] LoadState(%s): %v", seed, op, label, id.RunID, err)
					}
					if st.Metadata.Config.RequestVersion != exp.reqVer {
						t.Fatalf("seed=%d op=%d [%s] RequestVersion(%s) = %d, want %d",
							seed, op, label, id.RunID, st.Metadata.Config.RequestVersion, exp.reqVer)
					}
					if len(st.Steps) != len(exp.steps) {
						t.Fatalf("seed=%d op=%d [%s] len(Steps)(%s) = %d, want %d",
							seed, op, label, id.RunID, len(st.Steps), len(exp.steps))
					}
					for sk, wantV := range exp.steps {
						if !bytes.Equal(st.Steps[sk], wantV) {
							t.Fatalf("seed=%d op=%d [%s] step %s/%s mismatch: got %q want %q",
								seed, op, label, id.RunID, sk, string(st.Steps[sk]), string(wantV))
						}
					}
				}

				// Advance model to the exact recovered prefix.
				durable = expected
				staged = nil
			}

			seq := 0
			for op := 0; op < 180; op++ {
				// Alternate small sub-T_wal advances (leaving writes staged) and
				// >= T_wal advances (firing the background WAL timer).
				if op%5 == 0 {
					clock.Advance(3 * time.Millisecond)
					syncDurable()
				} else {
					clock.Advance(400 * time.Microsecond)
				}

				// Periodic mid-op hardCrash: alternate crashing right after T_wal
				// timer fires vs crashing while uncommitted writes are still staged!
				if op > 0 && op%29 == 0 {
					crashAfterTimer := (op/29)%2 == 0
					label := "crash-mid-staged"
					if crashAfterTimer {
						clock.Advance(3 * time.Millisecond)
						syncDurable()
						label = "crash-post-timer"
					} else {
						syncDurable()
					}
					mode := crashModes[(op/29+int(seed))%len(crashModes)]
					hardCrash(t, eng, curPClk, walFS, coldFS, mode)
					eng = openEng()
					verifyRecovered(op, label)
					continue
				}

				// Compute live runs from durable + staged view.
				curView := cloneRunMap(durable)
				for _, m := range staged {
					applyMut(curView, m)
				}
				var liveIDs []statev2.ID
				for _, id := range knownIDs {
					if rs := curView[id.RunID]; rs != nil && rs.live {
						liveIDs = append(liveIDs, id)
					}
				}

				roll := rng.IntN(100)
				switch {
				case len(liveIDs) < 3 || (roll < 20 && len(knownIDs) < 24):
					seq++
					id := makeTieredID(rng, clock, acct, env, app, fn)
					reqVer := 1 + rng.IntN(4)
					if _, err := eng.Create(ctx, statev2.CreateState{
						Metadata: statev2.Metadata{
							ID: id,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion: 1,
								RequestVersion:  reqVer,
								Idempotency:     fmt.Sprintf("fuzz-%d-%d", seed, seq),
							}),
						},
						Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"fz","seq":%d}`, seq))},
					}); err != nil {
						t.Fatalf("seed=%d op=%d Create: %v", seed, op, err)
					}
					lsn := eng.WALStats().StagedLSN
					knownIDs = append(knownIDs, id)
					staged = append(staged, stagedMutation{lsn: lsn, kind: "create", id: id, reqVer: reqVer})

				case roll < 48:
					target := liveIDs[rng.IntN(len(liveIDs))]
					seq++
					sid := fmt.Sprintf("st-%d", seq)
					val := []byte(fmt.Sprintf(`{"seed":%d,"seq":%d}`, seed, seq))
					if rng.Chance(0.2) {
						val = makeIncompressibleJSONString(rng, 4<<10)
					}
					if _, err := eng.SaveStep(ctx, target, sid, val); err != nil {
						t.Fatalf("seed=%d op=%d SaveStep: %v", seed, op, err)
					}
					lsn := eng.WALStats().StagedLSN
					staged = append(staged, stagedMutation{lsn: lsn, kind: "step", id: target, stepID: sid, stepVal: val})

				case roll < 58:
					target := liveIDs[rng.IntN(len(liveIDs))]
					newVer := 1 + rng.IntN(10)
					if err := eng.UpdateMetadata(ctx, target, statev2.MutableConfig{RequestVersion: newVer}); err != nil {
						t.Fatalf("seed=%d op=%d UpdateMetadata: %v", seed, op, err)
					}
					lsn := eng.WALStats().StagedLSN
					staged = append(staged, stagedMutation{lsn: lsn, kind: "meta", id: target, reqVer: newVer})

				case roll < 68:
					target := liveIDs[rng.IntN(len(liveIDs))]
					seq++
					sid := fmt.Sprintf("mig-%d", seq)
					val := []byte(fmt.Sprintf(`{"migrated":%d}`, seq))
					reqVer := 10 + rng.IntN(5)
					if err := eng.Migrate(ctx, statev2.MigrateState{
						Metadata: statev2.Metadata{
							ID: target,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion: 2,
								RequestVersion:  reqVer,
								Idempotency:     fmt.Sprintf("mig-k-%d-%d", seed, seq),
							}),
						},
						Events: []json.RawMessage{json.RawMessage(`{"name":"mig"}`)},
						Steps:  map[string]json.RawMessage{sid: val},
						Stack:  []string{sid},
					}); err != nil {
						t.Fatalf("seed=%d op=%d Migrate: %v", seed, op, err)
					}
					lsn := eng.WALStats().StagedLSN
					staged = append(staged, stagedMutation{lsn: lsn, kind: "migrate", id: target, stepID: sid, stepVal: val, reqVer: reqVer})

				case roll < 78:
					target := liveIDs[rng.IntN(len(liveIDs))]
					if err := eng.Delete(ctx, target); err != nil {
						t.Fatalf("seed=%d op=%d Delete: %v", seed, op, err)
					}
					lsn := eng.WALStats().StagedLSN
					staged = append(staged, stagedMutation{lsn: lsn, kind: "delete", id: target})

				case roll < 86:
					target := liveIDs[rng.IntN(len(liveIDs))]
					if err := eng.FlushRun(target.RunID); err != nil {
						t.Fatalf("seed=%d op=%d FlushRun: %v", seed, op, err)
					}
					syncDurable()

				case roll < 92:
					if err := eng.FlushTombstones(); err != nil {
						t.Fatalf("seed=%d op=%d FlushTombstones: %v", seed, op, err)
					}
					syncDurable()

				case roll < 96:
					if err := eng.SealActiveColdBlock(); err != nil {
						t.Fatalf("seed=%d op=%d SealActiveColdBlock: %v", seed, op, err)
					}
					if _, err := eng.DefragStep(); err != nil && !errors.Is(err, cold.ErrNoEligibleBlock) {
						t.Fatalf("seed=%d op=%d DefragStep: %v", seed, op, err)
					}
					syncDurable()

				default:
					if _, err := eng.ReclaimWAL(0); err != nil {
						t.Fatalf("seed=%d op=%d ReclaimWAL: %v", seed, op, err)
					}
					syncDurable()
				}
			}

			// Final crash after timer flush and full verification + quiescence check.
			clock.Advance(5 * time.Millisecond)
			syncDurable()
			hardCrash(t, eng, curPClk, walFS, coldFS, sim.PowerLossTornPage)
			eng = openEng()
			verifyRecovered(180, "final")

			for _, id := range knownIDs {
				if err := eng.Delete(ctx, id); err != nil {
					t.Fatalf("seed=%d cleanup Delete: %v", seed, err)
				}
			}
			clock.Advance(5 * time.Millisecond)
			quiesceAndVerifyConservation(t, eng)
		})
	}
}

// TestTieredColdRestartIdempotencyUsesCreateTimeNotULIDTime verifies that
// ColdMeta persists the run's actual Create-time IdemExpiresAtMS rather than
// deriving idempotency expiration from the ULID's embedded timestamp:
//   - Mint r1 with ULID timestamp = now - 20h.
//   - Create(r1, "K-old-ulid") at T=0, FlushRun, reclaim WAL, hardCrash, reopen.
//   - At T=+6h (26h after ULID time, only 6h after Create time):
//     Create(r2, "K-old-ulid") MUST return ErrIdentifierExists (original r1)!
//   - Wake up r1 (SaveStep -> TierColdWithHotDelta), re-flush to cold, hardCrash,
//     reopen: Create(r2, "K-old-ulid") STILL returns ErrIdentifierExists!
//   - At T=+25h (25h after Create time): Create(r2, "K-old-ulid") succeeds!
func TestTieredColdRestartIdempotencyUsesCreateTimeNotULIDTime(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9207)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func() *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Mint r1 with a ULID timestamp 20 hours BEFORE Create time (T=0).
	oldULIDTimeMS := uint64(clock.Now().Add(-20 * time.Hour).UnixMilli())
	r1 := statev2.ID{
		RunID:      rng.NewULID(oldULIDTimeMS),
		FunctionID: fn,
		Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
	}

	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K-old-ulid"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"old-ulid"}`)},
	}); err != nil {
		t.Fatalf("Create(r1, K-old-ulid): %v", err)
	}
	if err := eng1.FlushRun(r1.RunID); err != nil {
		t.Fatalf("FlushRun(r1): %v", err)
	}

	// Roll & reclaim WAL so RecCreateRun(r1) is gone and recovery relies ONLY on ColdMeta!
	noise := makeIncompressibleJSONString(rng, 8<<10)
	for i := 0; i < 6; i++ {
		pid := makeTieredID(rng, clock, acct, env, app, fn)
		_, _ = eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
		})
		_, _ = eng1.SaveStep(ctx, pid, "n", noise)
		_ = eng1.Delete(ctx, pid)
	}
	if reclaimed, err := eng1.ReclaimWAL(0); err != nil || reclaimed == 0 {
		t.Fatalf("ReclaimWAL(0) = (%d, %v), want > 0", reclaimed, err)
	}

	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	// Reopen and advance clock +6h (26h past ULID time, only 6h past Create time).
	eng2 := openEng()
	clock.Advance(6 * time.Hour)

	r2 := makeTieredID(rng, clock, acct, env, app, fn)
	existing, err := eng2.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K-old-ulid"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"dup-attempt"}`)},
	})
	if !errors.Is(err, state.ErrIdentifierExists) {
		_ = eng2.Close()
		t.Fatalf("at T=+6h Create(r2, K-old-ulid) err = %v, want state.ErrIdentifierExists", err)
	}
	if existing.Metadata.ID.RunID != r1.RunID {
		_ = eng2.Close()
		t.Fatalf("ErrIdentifierExists returned RunID=%s, want original %s", existing.Metadata.ID.RunID, r1.RunID)
	}

	// Also verify IdemExpiresAtMS survives wakeup (TierColdWithHotDelta) + delta re-flush + crash!
	if _, err := eng2.SaveStep(ctx, r1, "s-delta", []byte(`{"delta":1}`)); err != nil {
		_ = eng2.Close()
		t.Fatalf("SaveStep(r1, s-delta): %v", err)
	}
	if err := eng2.FlushRun(r1.RunID); err != nil {
		_ = eng2.Close()
		t.Fatalf("FlushRun(r1) delta: %v", err)
	}
	hardCrash(t, eng2, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng3 := openEng()
	defer func() { _ = eng3.Close() }()

	existing2, err := eng3.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K-old-ulid"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"dup-after-delta"}`)},
	})
	if !errors.Is(err, state.ErrIdentifierExists) || existing2.Metadata.ID.RunID != r1.RunID {
		t.Fatalf("after delta reflush + crash at T=+6h: got (%s, %v), want (%s, ErrIdentifierExists)",
			existing2.Metadata.ID.RunID, err, r1.RunID)
	}

	// Advance +19h (T=+25h > 24h after Create time): Create(r2, "K-old-ulid") MUST succeed!
	clock.Advance(19 * time.Hour)
	created, err := eng3.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K-old-ulid"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"after-25h"}`)},
	})
	if err != nil {
		t.Fatalf("at T=+25h Create(r2, K-old-ulid) err = %v, want nil", err)
	}
	if created.Metadata.ID.RunID != r2.RunID {
		t.Fatalf("at T=+25h created RunID=%s, want %s", created.Metadata.ID.RunID, r2.RunID)
	}
}

// TestTieredStripedWALHardCrashAndReclaim exercises an 8-stripe WAL with
// T_wal = 2ms under concurrent Create, SaveStep, Delete, Migrate, and
// ClaimFinalization, followed by FlushAgedRuns, ReclaimWAL, a second hot wave,
// SetWALDelay(0) drain across all 8 stripes, true hardCrash(PowerLossDropAll),
// and reopen (including auto-detection without WithWALStripes).
func TestTieredStripedWALHardCrashAndReclaim(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9876)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func(stripes int, delay time.Duration) *Engine {
		curPClk = newProcessClock(clock)
		opts := []Option{
			WithClock(curPClk),
			WithArenaBytes(32 << 20),
			WithMaxRuns(65536),
			WithFlushAge(2 * time.Second),
			WithTombstoneTTL(5 * time.Second),
			WithPoisonOnFree(true),
			WithShardID(3),
			WithWALDelay(delay),
			WithWALStore(walFS, wal.WithSegmentBytes(1<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		}
		if stripes > 0 {
			opts = append(opts, WithWALStripes(stripes))
		}
		eng, err := New(opts...)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng(8, 2*time.Millisecond)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	type expectedRun struct {
		id    statev2.ID
		steps map[string][]byte
	}
	type expectedDeleted struct {
		id      statev2.ID
		idemKey string
	}
	var (
		mu             sync.Mutex
		expectedLive   = make(map[ulid.ULID]*expectedRun)
		expectedDel    = make(map[ulid.ULID]expectedDeleted)
		expectedClaims = make([]statev2.Metadata, 0)
	)

	// Wave 1: 8 concurrent workers exercising Create, SaveStep, Delete, Migrate, ClaimFinalization.
	const (
		workers  = 8
		perGroup = 12
	)
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			wrng := sim.NewRand(1000 + uint64(w))
			for i := 0; i < perGroup; i++ {
				id := makeTieredID(wrng, clock, acct, env, app, fn)
				stepPayload := []byte(fmt.Sprintf(`{"worker":%d,"iter":%d,"pad":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, w, i))

				if i%4 == 3 {
					// Migrate path (with pre-populated step)
					ms := statev2.MigrateState{
						Metadata: statev2.Metadata{
							ID: id,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion: 1,
								RequestVersion:  2,
								Idempotency:     fmt.Sprintf("mig-%d-%d", w, i),
							}),
						},
						Events: []json.RawMessage{json.RawMessage(`{"name":"striped/migrate"}`)},
						Steps: map[string]json.RawMessage{
							"mig-s1": json.RawMessage(stepPayload),
						},
					}
					if err := eng1.Migrate(ctx, ms); err != nil {
						errCh <- fmt.Errorf("Migrate w=%d i=%d: %w", w, i, err)
						return
					}
					mu.Lock()
					expectedLive[id.RunID] = &expectedRun{
						id:    id,
						steps: map[string][]byte{"mig-s1": stepPayload},
					}
					mu.Unlock()
					continue
				}

				md := statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						FunctionVersion: 1,
						RequestVersion:  2,
						Idempotency:     fmt.Sprintf("striped-%d-%d", w, i),
					}),
				}
				if _, err := eng1.Create(ctx, statev2.CreateState{
					Metadata: md,
					Events:   []json.RawMessage{json.RawMessage(`{"name":"striped/create"}`)},
				}); err != nil {
					errCh <- fmt.Errorf("Create w=%d i=%d: %w", w, i, err)
					return
				}
				if _, err := eng1.SaveStep(ctx, id, "s1", stepPayload); err != nil {
					errCh <- fmt.Errorf("SaveStep w=%d i=%d: %w", w, i, err)
					return
				}

				switch i % 4 {
				case 0:
					// Keep live & acquire active finalization claim
					claim, err := eng1.ClaimFinalization(ctx, md)
					if err != nil || !claim.Claimed() {
						errCh <- fmt.Errorf("ClaimFinalization w=%d i=%d: claimed=%v err=%v", w, i, claim.Claimed(), err)
						return
					}
					mu.Lock()
					expectedLive[id.RunID] = &expectedRun{
						id:    id,
						steps: map[string][]byte{"s1": stepPayload},
					}
					expectedClaims = append(expectedClaims, md)
					mu.Unlock()
				case 1:
					// Delete this run (must never resurrect after ReclaimWAL + hardCrash!)
					if err := eng1.Delete(ctx, id); err != nil {
						errCh <- fmt.Errorf("Delete w=%d i=%d: %w", w, i, err)
						return
					}
					mu.Lock()
					expectedDel[id.RunID] = expectedDeleted{id: id, idemKey: md.Config.Idempotency}
					mu.Unlock()
				case 2:
					// Keep live with 2 steps
					step2 := []byte(fmt.Sprintf(`{"worker":%d,"iter":%d,"step":2}`, w, i))
					if _, err := eng1.SaveStep(ctx, id, "s2", step2); err != nil {
						errCh <- fmt.Errorf("SaveStep2 w=%d i=%d: %w", w, i, err)
						return
					}
					mu.Lock()
					expectedLive[id.RunID] = &expectedRun{
						id:    id,
						steps: map[string][]byte{"s1": stepPayload, "s2": step2},
					}
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("wave 1 worker failed: %v", err)
	}

	if err := eng1.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}

	// Verify unified WAL segment files exist on disk (WithWALStripes is now a
	// backwards-compatible no-op over the unified single-stream WAL).
	walNames, err := walFS.List()
	if err != nil {
		t.Fatalf("walFS.List: %v", err)
	}
	if len(walNames) == 0 {
		t.Fatalf("expected WAL segment files on disk, got none")
	}
	segCount := 0
	for _, n := range walNames {
		if n == "wal.lock" {
			continue
		}
		if !strings.HasPrefix(n, "wal-") {
			t.Fatalf("expected wal-* filename, got %q", n)
		}
		segCount++
	}
	if segCount == 0 {
		t.Fatalf("expected WAL segment files on disk, got %v", walNames)
	}

	// Age Wave 1 runs, flush them to cold, and reclaim sealed WAL segments across all stripes!
	clock.Advance(5 * time.Second)
	flushed, err := eng1.FlushAgedRuns()
	if err != nil {
		t.Fatalf("FlushAgedRuns: %v", err)
	}
	if flushed != len(expectedLive) {
		t.Fatalf("FlushAgedRuns = %d, want %d", flushed, len(expectedLive))
	}
	reclaimed, err := eng1.ReclaimWAL(0)
	if err != nil {
		t.Fatalf("ReclaimWAL(0): %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected ReclaimWAL(0) to reclaim sealed striped segments, got 0 (stats=%+v)", eng1.WALStats())
	}

	// Wave 2: hot mutations + cold-delta wakeups + hot deletes under T_wal=2ms,
	// drained via SetWALDelay(0) right before hardCrash.
	for i := 0; i < 16; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		stepPayload := []byte(fmt.Sprintf(`{"wave":2,"iter":%d}`, i))
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					RequestVersion:  2,
					Idempotency:     fmt.Sprintf("wave2-%d", i),
				}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"striped/wave2"}`)},
		}); err != nil {
			t.Fatalf("wave 2 Create %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, id, "w2-s1", stepPayload); err != nil {
			t.Fatalf("wave 2 SaveStep %d: %v", i, err)
		}
		if i%3 == 0 {
			if err := eng1.Delete(ctx, id); err != nil {
				t.Fatalf("wave 2 Delete %d: %v", i, err)
			}
			expectedDel[id.RunID] = expectedDeleted{id: id, idemKey: fmt.Sprintf("wave2-%d", i)}
		} else {
			expectedLive[id.RunID] = &expectedRun{
				id:    id,
				steps: map[string][]byte{"w2-s1": stepPayload},
			}
		}
	}

	// Also wake up 4 cold runs with a hot delta step.
	woken := 0
	for runID, exp := range expectedLive {
		if woken >= 4 {
			break
		}
		if _, hasS1 := exp.steps["s1"]; !hasS1 {
			continue
		}
		deltaData := []byte(fmt.Sprintf(`{"delta":"wakeup-%s"}`, runID.String()))
		if _, err := eng1.SaveStep(ctx, exp.id, "delta-s", deltaData); err != nil {
			t.Fatalf("cold delta SaveStep %s: %v", runID, err)
		}
		exp.steps["delta-s"] = deltaData
		woken++
	}

	// Drain all buffered striped WAL records via SetWALDelay(0), then simulate power loss.
	eng1.SetWALDelay(0)
	if st := eng1.WALStats(); st.DurableLSN != st.StagedLSN || st.PendingRecords != 0 {
		t.Fatalf("expected all stripes durable after SetWALDelay(0): %+v", st)
	}

	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	// Reopen WITHOUT WithWALStripes (0 -> omitted): must auto-detect all stripes
	// and replay every stripe in global LSN order for shard 3!
	eng2 := openEng(0, 2*time.Millisecond)
	defer func() { _ = eng2.Close() }()

	if eng2.wal.Stripes() != 1 {
		t.Fatalf("expected unified single-stream WAL on reopen, got stripes=%d", eng2.wal.Stripes())
	}

	// Verify 100% of live runs and all their steps survived intact.
	for runID, exp := range expectedLive {
		st, err := eng2.LoadState(ctx, exp.id)
		if err != nil {
			t.Fatalf("LoadState(%s) after striped WAL hardCrash: %v", runID, err)
		}
		if len(st.Steps) != len(exp.steps) {
			t.Fatalf("run %s step count=%d, want %d", runID, len(st.Steps), len(exp.steps))
		}
		for sid, wantBytes := range exp.steps {
			if !bytes.Equal(st.Steps[sid], wantBytes) {
				t.Fatalf("run %s step %s = %q, want %q", runID, sid, st.Steps[sid], wantBytes)
			}
		}
	}

	// Verify ZERO deleted runs resurrected and recreating with their original key fails with ErrIdentifierTombstone.
	for runID, del := range expectedDel {
		ex, err := eng2.Exists(ctx, del.id)
		if err != nil || ex {
			t.Fatalf("deleted run %s resurrected after striped WAL hardCrash: exists=%v err=%v", runID, ex, err)
		}
		_, err = eng2.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     del.id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: del.idemKey}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"resurrect-check"}`)},
		})
		if !errors.Is(err, state.ErrIdentifierTombstone) {
			t.Fatalf("recreating deleted run %s (key=%q) returned %v, want state.ErrIdentifierTombstone", runID, del.idemKey, err)
		}
	}

	// Verify active 24h finalization claims survived ReclaimWAL (RecCheckpoint) + hardCrash!
	for _, md := range expectedClaims {
		claim, err := eng2.ClaimFinalization(ctx, md)
		if err != nil {
			t.Fatalf("ClaimFinalization(%s) after reopen: %v", md.ID.RunID, err)
		}
		if claim.Claimed() {
			t.Fatalf("expected existing claim for %s to remain held after ReclaimWAL + hardCrash", md.ID.RunID)
		}
	}
}

// TestTieredHardCrash_DeleteMigrateRecreateReplayPreservesCreate verifies Bug #5:
// live and replayed generations stay identical across Create, Delete, and Migrate,
// and WAL replay never drops an acknowledged post-24h Create after Delete+Recreate.
func TestTieredHardCrash_DeleteMigrateRecreateReplayPreservesCreate(t *testing.T) {
	ctx := context.Background()

	runScenario := func(t *testing.T, name string, seed uint64, scenario func(t *testing.T, eng *Engine, clock *sim.SimClock, r1 statev2.ID)) {
		t.Run(name, func(t *testing.T) {
			clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			rng := sim.NewRand(seed)
			walFS, coldFS := newTieredSimFS(rng)

			var curPClk *processClock
			openEng := func() *Engine {
				curPClk = newProcessClock(clock)
				eng, err := New(
					WithClock(curPClk),
					WithArenaBytes(16<<20),
					WithMaxRuns(4096),
					WithTombstoneTTL(5*time.Minute),
					WithPoisonOnFree(true),
					WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
					WithColdStore(coldFS, cold.WithSyncIO(true)),
				)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return eng
			}

			eng1 := openEng()
			acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
			r1 := makeTieredID(rng, clock, acct, env, app, fn)

			scenario(t, eng1, clock, r1)

			// Verify r1 is live with step "recreated-step" before crash.
			beforeSt, err := eng1.LoadState(ctx, r1)
			if err != nil {
				t.Fatalf("LoadState before crash: %v", err)
			}
			wantStep := []byte(`{"recreated":true,"ok":1}`)
			if !bytes.Equal(beforeSt.Steps["recreated-step"], wantStep) {
				t.Fatalf("before crash step = %q, want %q", beforeSt.Steps["recreated-step"], wantStep)
			}
			beforeEnt, ok := eng1.IndexLookup(r1.RunID)
			if !ok || !beforeEnt.IsLive() {
				t.Fatalf("before crash IndexLookup missing or not live: ok=%v ent=%+v", ok, beforeEnt)
			}

			hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

			eng2 := openEng()
			defer func() { _ = eng2.Close() }()

			afterSt, err := eng2.LoadState(ctx, r1)
			if err != nil {
				t.Fatalf("LoadState after hardCrash: %v (recreated Create was dropped during WAL replay!)", err)
			}
			if !bytes.Equal(afterSt.Steps["recreated-step"], wantStep) {
				t.Fatalf("after crash step = %q, want %q", afterSt.Steps["recreated-step"], wantStep)
			}
			afterEnt, ok := eng2.IndexLookup(r1.RunID)
			if !ok || !afterEnt.IsLive() {
				t.Fatalf("after crash IndexLookup missing or not live: ok=%v ent=%+v", ok, afterEnt)
			}
			if afterEnt.Generation != beforeEnt.Generation {
				t.Fatalf("generation drift on replay: got %d, want %d", afterEnt.Generation, beforeEnt.Generation)
			}
		})
	}

	recreatedPayload := []byte(`{"recreated":true,"ok":1}`)

	// Case 1: Create -> Migrate -> Delete -> >24h -> Create -> SaveStep -> hardCrash
	runScenario(t, "Create_Migrate_Delete_Recreate", 9501, func(t *testing.T, eng *Engine, clock *sim.SimClock, r1 statev2.ID) {
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: r1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "k1"})},
			Events:   []json.RawMessage{json.RawMessage(`{"v":1}`)},
		}); err != nil {
			t.Fatalf("Create 1: %v", err)
		}
		if err := eng.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{ID: r1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "k2"})},
			Events:   []json.RawMessage{json.RawMessage(`{"v":2}`)},
		}); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		if err := eng.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		clock.Advance(25 * time.Hour)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: r1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 3, Idempotency: "k3"})},
			Events:   []json.RawMessage{json.RawMessage(`{"v":3}`)},
		}); err != nil {
			t.Fatalf("Create 2 (>24h): %v", err)
		}
		if _, err := eng.SaveStep(ctx, r1, "recreated-step", recreatedPayload); err != nil {
			t.Fatalf("SaveStep: %v", err)
		}
	})

	// Case 2: Create -> FlushRun -> Delete -> FlushTombstones -> >24h -> Create -> SaveStep -> hardCrash
	runScenario(t, "Create_Flush_Delete_FlushTomb_Recreate", 9502, func(t *testing.T, eng *Engine, clock *sim.SimClock, r1 statev2.ID) {
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: r1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "cf-k1"})},
			Events:   []json.RawMessage{json.RawMessage(`{"v":1}`)},
		}); err != nil {
			t.Fatalf("Create 1: %v", err)
		}
		if err := eng.FlushRun(r1.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}
		if err := eng.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := eng.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}
		clock.Advance(25 * time.Hour)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: r1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "cf-k2"})},
			Events:   []json.RawMessage{json.RawMessage(`{"v":2}`)},
		}); err != nil {
			t.Fatalf("Create 2 (>24h): %v", err)
		}
		if _, err := eng.SaveStep(ctx, r1, "recreated-step", recreatedPayload); err != nil {
			t.Fatalf("SaveStep: %v", err)
		}
	})

	// Case 3: Create -> Delete -> Migrate -> Delete -> >24h -> Create -> SaveStep -> hardCrash
	runScenario(t, "Create_Delete_Migrate_Delete_Recreate", 9503, func(t *testing.T, eng *Engine, clock *sim.SimClock, r1 statev2.ID) {
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: r1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "cdmd-1"})},
			Events:   []json.RawMessage{json.RawMessage(`{"v":1}`)},
		}); err != nil {
			t.Fatalf("Create 1: %v", err)
		}
		if err := eng.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete 1: %v", err)
		}
		if err := eng.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{ID: r1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "cdmd-2"})},
			Events:   []json.RawMessage{json.RawMessage(`{"v":2}`)},
		}); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		if err := eng.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete 2: %v", err)
		}
		clock.Advance(25 * time.Hour)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: r1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 3, Idempotency: "cdmd-3"})},
			Events:   []json.RawMessage{json.RawMessage(`{"v":3}`)},
		}); err != nil {
			t.Fatalf("Create 2 (>24h): %v", err)
		}
		if _, err := eng.SaveStep(ctx, r1, "recreated-step", recreatedPayload); err != nil {
			t.Fatalf("SaveStep: %v", err)
		}
	})
}

// TestTieredHardCrash_ReopenWithSameMaxRunsAndManyColdTombstones verifies Bug #3:
// flushing and deleting 2x WithMaxRuns runs across cold blocks, then filling
// RunIndex to 90% with live runs and hard-crashing MUST reopen cleanly with the
// exact same WithMaxRuns (zero ErrIndexFull / sprig full errors), with all live
// runs intact and deleted runs within 24h still rejected with ErrIdentifierTombstone.
func TestTieredHardCrash_ReopenWithSameMaxRunsAndManyColdTombstones(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9510)
	walFS, coldFS := newTieredSimFS(rng)

	const (
		maxRuns   = 64
		numSprigs = 1 // single sprig so capacity is exact (64 slots, zero headroom slack)
	)

	var curPClk *processClock
	openEng := func() *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(32<<20),
			WithMaxRuns(maxRuns),
			WithNumSprigs(numSprigs),
			WithAuxMaxEntries(16384),
			WithTombstoneTTL(5*time.Second),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New(maxRuns=%d): %v", maxRuns, err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Create, flush to cold, and delete 2x maxRuns = 128 runs across cold blocks
	// across 4 waves (reopening between waves with the exact same WithMaxRuns=64
	// while keeping 1 live anchor per wave so all 128 cold tombstones remain
	// live on disk across multiple cold blocks).
	var deletedIDs []statev2.ID
	var liveIDs []statev2.ID
	for wave := 0; wave < 4; wave++ {
		var waveIDs []statev2.ID
		for i := 0; i < 32; i++ {
			id := makeTieredID(rng, clock, acct, env, app, fn)
			if _, err := eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     id,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"cold-tomb-churn"}`)},
			}); err != nil {
				t.Fatalf("wave %d Create %d: %v", wave, i, err)
			}
			waveIDs = append(waveIDs, id)
		}
		for _, id := range waveIDs {
			if err := eng1.FlushRun(id.RunID); err != nil {
				t.Fatalf("wave %d FlushRun: %v", wave, err)
			}
		}
		for _, id := range waveIDs {
			if err := eng1.Delete(ctx, id); err != nil {
				t.Fatalf("wave %d Delete: %v", wave, err)
			}
			deletedIDs = append(deletedIDs, id)
		}
		if err := eng1.FlushTombstones(); err != nil {
			t.Fatalf("wave %d FlushTombstones: %v", wave, err)
		}
		if err := eng1.SealActiveColdBlock(); err != nil {
			t.Fatalf("wave %d SealActiveColdBlock: %v", wave, err)
		}
		if err := eng1.FlushWAL(); err != nil {
			t.Fatalf("wave %d FlushWAL: %v", wave, err)
		}
		// Restart between waves with the exact same WithMaxRuns(64) so cold
		// tombstones accumulate to 2x maxRuns (128) on disk across 4 cold blocks!
		hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)
		eng1 = openEng()
	}

	// Verify 128 cold tombstones are actually persisted on disk.
	if rec, err := eng1.cold.Recover(); err != nil {
		t.Fatalf("cold.Recover inspect: %v", err)
	} else if len(rec.Tombstones) < 2*maxRuns {
		t.Fatalf("expected >= %d cold tombstones on disk, got %d", 2*maxRuns, len(rec.Tombstones))
	}

	// Fill RunIndex to 90% (58 of 64 exact slots) with live runs (half cold, half hot).
	const liveTarget = 58
	liveIDs = make([]statev2.ID, 0, liveTarget)
	for i := 0; i < liveTarget; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("live-%d", i)}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"live-90pct"}`)},
		}); err != nil {
			t.Fatalf("live Create %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatalf("live SaveStep %d: %v", i, err)
		}
		if i%2 == 0 {
			if err := eng1.FlushRun(id.RunID); err != nil {
				t.Fatalf("live FlushRun %d: %v", i, err)
			}
		}
		liveIDs = append(liveIDs, id)
	}
	if err := eng1.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}

	// Hard crash and reopen with the EXACT SAME WithMaxRuns(64) and WithNumSprigs(1)!
	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	if got := eng2.ResourceStats().LiveRuns; got != liveTarget {
		t.Fatalf("reopened LiveRuns = %d, want %d", got, liveTarget)
	}
	for i, id := range liveIDs {
		st, err := eng2.LoadState(ctx, id)
		if err != nil {
			t.Fatalf("reopened LoadState(live %d): %v", i, err)
		}
		want := []byte(fmt.Sprintf(`{"i":%d}`, i))
		if !bytes.Equal(st.Steps["s1"], want) {
			t.Fatalf("live %d step = %q, want %q", i, st.Steps["s1"], want)
		}
	}

	// Verify deleted empty-key runs (still within 24h) are rejected with ErrIdentifierTombstone!
	for i, id := range deletedIDs {
		if i%8 != 0 {
			continue
		}
		_, err := eng2.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"resurrect-check"}`)},
		})
		if !errors.Is(err, state.ErrIdentifierTombstone) {
			t.Fatalf("deleted run %d Create after reopen = %v, want ErrIdentifierTombstone", i, err)
		}
	}
}

// TestTieredHardCrash_MigratedDeletedKeyPreservesOrigExpiry verifies Bug #12:
// Create(r1, K1) at T=0 -> advance 12h -> Migrate(r1, K2) -> Delete(r1) ->
// hardCrash -> reopen -> advance 13h (T=25h, only 13h after Delete) ->
// Create(r2, K1) MUST succeed (NOT return ErrIdentifierTombstone).
func TestTieredHardCrash_MigratedDeletedKeyPreservesOrigExpiry(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, name string, seed uint64, migKey string, flushAndReclaim bool) {
		t.Run(name, func(t *testing.T) {
			clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			rng := sim.NewRand(seed)
			walFS, coldFS := newTieredSimFS(rng)

			var curPClk *processClock
			openEng := func() *Engine {
				curPClk = newProcessClock(clock)
				eng, err := New(
					WithClock(curPClk),
					WithArenaBytes(16<<20),
					WithMaxRuns(4096),
					WithPoisonOnFree(true),
					WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
					WithColdStore(coldFS, cold.WithSyncIO(true)),
				)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return eng
			}

			eng1 := openEng()
			acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
			r1 := makeTieredID(rng, clock, acct, env, app, fn)

			// T=0: Create(r1, K1)
			if _, err := eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     r1,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K1"}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"bug12"}`)},
			}); err != nil {
				t.Fatalf("Create(r1, K1): %v", err)
			}

			// T=12h: Migrate(r1, migKey) -> Delete(r1)
			clock.Advance(12 * time.Hour)
			if err := eng1.Migrate(ctx, statev2.MigrateState{
				Metadata: statev2.Metadata{
					ID:     r1,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: migKey}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"bug12-mig"}`)},
			}); err != nil {
				t.Fatalf("Migrate(r1, %s): %v", migKey, err)
			}
			if flushAndReclaim {
				if err := eng1.FlushRun(r1.RunID); err != nil {
					t.Fatalf("FlushRun: %v", err)
				}
				// Roll & reclaim WAL past RecCreateRun + RecMigrateRun before Delete.
				noise := makeIncompressibleJSONString(rng, 8<<10)
				for i := 0; i < 6; i++ {
					pid := makeTieredID(rng, clock, acct, env, app, fn)
					_, _ = eng1.Create(ctx, statev2.CreateState{
						Metadata: statev2.Metadata{ID: pid, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
						Events:   []json.RawMessage{json.RawMessage(`{"name":"pad"}`)},
					})
					_, _ = eng1.SaveStep(ctx, pid, "n", noise)
					_ = eng1.Delete(ctx, pid)
				}
				if _, err := eng1.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL: %v", err)
				}
			}
			if err := eng1.Delete(ctx, r1); err != nil {
				t.Fatalf("Delete(r1): %v", err)
			}
			if flushAndReclaim {
				if err := eng1.FlushTombstones(); err != nil {
					t.Fatalf("FlushTombstones: %v", err)
				}
			}

			hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

			eng2 := openEng()
			defer func() { _ = eng2.Close() }()

			// At T=12h (immediately after reopen), K1 must still be tombstoned.
			rCheck := makeTieredID(rng, clock, acct, env, app, fn)
			if _, err := eng2.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     rCheck,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K1"}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"still-tomb"}`)},
			}); !errors.Is(err, state.ErrIdentifierTombstone) {
				t.Fatalf("at T=12h Create(rCheck, K1) = %v, want ErrIdentifierTombstone", err)
			}

			// Advance 13h -> T=25h (past original 24h TTL from T=0, only 13h after Delete!).
			// K1 MUST now be expired and Create(r2, K1) MUST succeed!
			clock.Advance(13 * time.Hour)
			r2 := makeTieredID(rng, clock, acct, env, app, fn)
			if _, err := eng2.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     r2,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K1"}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"bug12-reused"}`)},
			}); err != nil {
				t.Fatalf("at T=25h Create(r2, K1) = %v, want nil (migrated+deleted key TTL was extended past 24h!)", err)
			}
		})
	}

	runCase(t, "ChangeKey_K1_to_K2_WALOnly", 9521, "K2", false)
	runCase(t, "ChangeKey_K1_to_K2_ColdReclaimed", 9522, "K2", true)
	runCase(t, "SameKey_K1_ColdReclaimed", 9523, "K1", true)
}

// TestTieredBackgroundMaintenanceReclaimsRunsAndWAL verifies Bug #9:
// with WithBackgroundMaintenance(10ms) enabled under sustained churn, runs
// flush automatically to cold, tombstones flush, WAL segments reclaim, and
// sparse sealed cold blocks defrag without manual Flush/Reclaim/Defrag calls.
func TestTieredBackgroundMaintenanceReclaimsRunsAndWAL(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	walFS, err := sys.NewOSFileStore(filepath.Join(root, "wal"))
	if err != nil {
		t.Fatalf("NewOSFileStore(wal): %v", err)
	}
	coldFS, err := sys.NewOSFileStore(filepath.Join(root, "cold"))
	if err != nil {
		t.Fatalf("NewOSFileStore(cold): %v", err)
	}

	// Small 12 MiB arena with 0.20 highWaterMark so FlushForPressure +
	// FlushAgedRuns + FlushTombstones + ReclaimWAL + DefragStep all trigger
	// automatically under background maintenance!
	eng, err := New(
		WithClock(sys.NewRealClock()),
		WithArenaBytes(12<<20),
		WithMaxRuns(4096),
		WithHighWaterMark(0.20),
		WithFlushAge(1*time.Second),
		WithTombstoneTTL(1*time.Second),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithWALDelay(1*time.Millisecond),
		WithBackgroundMaintenance(10*time.Millisecond),
		WithWALKeepReplayBytes(0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	rng := sim.NewRand(9530)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	payload := makeIncompressibleJSONString(rng, 48<<10)

	// Sustained churn: create enough runs (~5 MiB total) to exceed 20% of 12 MiB
	// and roll multiple 64 KiB WAL segments and 1+ 4 MiB cold blocks, deleting
	// most runs so cold blocks become sparse and eligible for automatic defrag.
	var liveIDs []statev2.ID
	for i := 0; i < 110; i++ {
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(time.Now().UnixMilli())),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"bg-maint"}`)},
		}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, id, "big", payload); err != nil {
			t.Fatalf("SaveStep %d: %v", i, err)
		}
		liveIDs = append(liveIDs, id)
	}

	// Wait for background maintenance to automatically flush runs to cold and reclaim WAL.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cst := eng.ColdStats()
		wst := eng.WALStats()
		if cst.BytesWritten > 0 && wst.ReclaimedSegments > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if cst := eng.ColdStats(); cst.BytesWritten == 0 {
		t.Fatalf("expected background maintenance to flush runs to cold, got ColdStats=%+v", cst)
	}
	if wst := eng.WALStats(); wst.ReclaimedSegments == 0 {
		t.Fatalf("expected background maintenance to reclaim WAL segments, got WALStats=%+v", wst)
	}

	// Delete 90% of runs so sealed cold block(s) become sparse (< 50% live);
	// background maintenance must automatically flush tombstones and defrag!
	for i := 0; i < len(liveIDs)-10; i++ {
		if err := eng.Delete(ctx, liveIDs[i]); err != nil {
			t.Fatalf("Delete %d: %v", i, err)
		}
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if eng.ColdStats().DefraggedBlocks > 0 && !eng.hasUnpersistedColdDeletes() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if eng.hasUnpersistedColdDeletes() {
		t.Fatalf("expected background maintenance to flush cold tombstones")
	}
	if cst := eng.ColdStats(); cst.DefraggedBlocks == 0 {
		t.Fatalf("expected background maintenance to defrag sparse cold block, got ColdStats=%+v", cst)
	}

	// Verify the 10 surviving runs are still intact and readable!
	for i := len(liveIDs) - 10; i < len(liveIDs); i++ {
		st, err := eng.LoadState(ctx, liveIDs[i])
		if err != nil {
			t.Fatalf("LoadState surviving %d: %v", i, err)
		}
		if !bytes.Equal(st.Steps["big"], payload) {
			t.Fatalf("surviving %d payload mismatch", i)
		}
	}
}

type slowFdatasyncFS struct {
	sys.FileStore
	delay     atomic.Int64 // nanoseconds
	enteredCh chan struct{}
	enterOnce sync.Once
}

func (s *slowFdatasyncFS) Open(name string) (sys.File, error) {
	f, err := s.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &slowFdatasyncFile{File: f, parent: s}, nil
}

type slowFdatasyncFile struct {
	sys.File
	parent *slowFdatasyncFS
}

func (f *slowFdatasyncFile) Fdatasync() error {
	if d := time.Duration(f.parent.delay.Load()); d > 0 {
		f.parent.enterOnce.Do(func() {
			close(f.parent.enteredCh)
		})
		time.Sleep(d)
	}
	return f.File.Fdatasync()
}

// TestTieredReadsUnblockedDuringSlowWALFdatasync verifies PERF #7:
// WAL WaitDurable runs completely off sp.mu so a 50ms WAL Fdatasync stall
// during SaveStep on run R1 NEVER blocks LoadMetadata on another run R2 in the
// EXACT SAME sprig S (LoadMetadata completes in < 5ms while SaveStep is blocked).
func TestTieredReadsUnblockedDuringSlowWALFdatasync(t *testing.T) {
	ctx := context.Background()
	rng := sim.NewRand(9540)
	baseWALFS, coldFS := newTieredSimFS(rng)
	slowWALFS := &slowFdatasyncFS{
		FileStore: baseWALFS,
		enteredCh: make(chan struct{}),
	}

	eng, err := New(
		WithClock(sys.NewRealClock()),
		WithArenaBytes(16<<20),
		WithMaxRuns(4096),
		WithWALDelay(0), // T_wal = 0: every mutation leads Fdatasync immediately
		WithWALStore(slowWALFS, wal.WithSegmentBytes(256<<10)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	nowMS := uint64(time.Now().UnixMilli())
	r1 := statev2.ID{
		RunID:      rng.NewULID(nowMS),
		FunctionID: fn,
		Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
	}
	targetSprig := eng.index.SprigFor(r1.RunID)

	// Find r2 hashing to the EXACT SAME sprig S!
	var r2 statev2.ID
	for {
		cand := rng.NewULID(nowMS)
		if cand != r1.RunID && eng.index.SprigFor(cand) == targetSprig {
			r2 = statev2.ID{
				RunID:      cand,
				FunctionID: fn,
				Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
			}
			break
		}
	}

	for _, id := range []statev2.ID{r1, r2} {
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"off-lock-wal"}`)},
		}); err != nil {
			t.Fatalf("Create %s: %v", id.RunID, err)
		}
	}

	// Inject 50ms WAL Fdatasync pause and launch SaveStep on r1.
	slowWALFS.delay.Store(int64(50 * time.Millisecond))

	saveDone := make(chan error, 1)
	go func() {
		_, err := eng.SaveStep(ctx, r1, "slow-step", []byte(`{"slow":true}`))
		saveDone <- err
	}()

	// Wait until SaveStep is actively blocked inside WAL Fdatasync.
	select {
	case <-slowWALFS.enteredCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SaveStep to enter WAL Fdatasync")
	}

	// Read r2 in the EXACT SAME sprig while SaveStep is blocked in 50ms Fdatasync.
	readStart := time.Now()
	md, err := eng.LoadMetadata(ctx, r2)
	readElapsed := time.Since(readStart)
	if err != nil {
		t.Fatalf("LoadMetadata(r2) during slow Fdatasync: %v", err)
	}
	if md.ID.RunID != r2.RunID {
		t.Fatalf("LoadMetadata returned wrong run %s", md.ID.RunID)
	}
	if readElapsed >= 5*time.Millisecond {
		t.Fatalf("LoadMetadata(r2) on same sprig %d took %v (want < 5ms; sp.mu held across WAL Fdatasync!)", targetSprig, readElapsed)
	}

	// Ensure SaveStep is STILL blocked in Fdatasync (i.e. read finished before sync finished).
	select {
	case err := <-saveDone:
		t.Fatalf("SaveStep finished too early (err=%v); expected it to still be in 50ms Fdatasync", err)
	default:
	}

	// Wait for SaveStep to complete cleanly.
	if err := <-saveDone; err != nil {
		t.Fatalf("SaveStep failed: %v", err)
	}
}

// TestTieredHardCrash_TornBatchRecycleAndJumboFuzz verifies Gate #8:
// across 20 deterministic seeds under PowerLossReorderSubset and PowerLossTornPage,
// exercises FlushAgedRuns (WriteRunsBatch), DefragStep (block recycle), and
// >256 KiB Manifest+Jumbo runs with unsynced WAL & cold writes in flight,
// asserting 100% clean reopen, 0 lost durable writes, and 0 resurrected deletes.
func TestTieredHardCrash_TornBatchRecycleAndJumboFuzz(t *testing.T) {
	ctx := context.Background()
	modes := []sim.PowerLossMode{sim.PowerLossReorderSubset, sim.PowerLossTornPage}

	for seedIdx := 0; seedIdx < 20; seedIdx++ {
		seedIdx := seedIdx
		mode := modes[seedIdx%len(modes)]
		t.Run(fmt.Sprintf("seed_%02d_mode_%d", seedIdx, mode), func(t *testing.T) {
			clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			rng := sim.NewRand(9600 + uint64(seedIdx))
			walFS, coldFS := newTieredSimFS(rng)

			var curPClk *processClock
			openEng := func(delay time.Duration) *Engine {
				curPClk = newProcessClock(clock)
				eng, err := New(
					WithClock(curPClk),
					WithArenaBytes(32<<20),
					WithMaxRuns(4096),
					WithFlushAge(2*time.Second),
					WithTombstoneTTL(5*time.Second),
					WithPoisonOnFree(true),
					WithWALDelay(delay),
					WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
					WithColdStore(coldFS, cold.WithSyncIO(true)),
				)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return eng
			}

			eng1 := openEng(0) // T_wal=0 for durable baseline phase
			acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

			type trackedRun struct {
				id    statev2.ID
				steps map[string][]byte
			}
			durableLive := make(map[ulid.ULID]*trackedRun)
			durableDel := make(map[ulid.ULID]statev2.ID)
			unsyncedCreated := make(map[ulid.ULID]statev2.ID)
			unsyncedDeleted := make(map[ulid.ULID]struct{})

			// Phase 1: Create normal runs + >256 KiB Jumbo runs, flush via FlushAgedRuns
			// (WriteRunsBatch), delete enough to make blocks sparse, Seal + DefragStep (block recycle).
			var phase1IDs []statev2.ID
			for i := 0; i < 18; i++ {
				id := makeTieredID(rng, clock, acct, env, app, fn)
				if _, err := eng1.Create(ctx, statev2.CreateState{
					Metadata: statev2.Metadata{
						ID:     id,
						Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("fz-%d-%d", seedIdx, i)}),
					},
					Events: []json.RawMessage{json.RawMessage(`{"name":"fuzz-p1"}`)},
				}); err != nil {
					t.Fatalf("Create p1 %d: %v", i, err)
				}
				sz := 8 << 10
				if i%5 == 0 {
					// >256 KiB triggers Manifest + Jumbo block allocation!
					sz = 300 << 10
				}
				payload := makeJSONString(sz, 'a'+byte((seedIdx+i)%26))
				if _, err := eng1.SaveStep(ctx, id, "s1", payload); err != nil {
					t.Fatalf("SaveStep p1 %d: %v", i, err)
				}
				durableLive[id.RunID] = &trackedRun{
					id:    id,
					steps: map[string][]byte{"s1": payload},
				}
				phase1IDs = append(phase1IDs, id)
			}

			// Batch flush all 18 runs via FlushAgedRuns (WriteRunsBatch + Jumbo).
			clock.Advance(5 * time.Second)
			if n, err := eng1.FlushAgedRuns(); err != nil || n != len(phase1IDs) {
				t.Fatalf("FlushAgedRuns = (%d, %v), want %d", n, err, len(phase1IDs))
			}

			// Delete ~65% of runs (including some Jumbo runs), flush tombstones,
			// seal active block, and run DefragStep to exercise block recycling!
			for i, id := range phase1IDs {
				if i%3 == 0 {
					continue
				}
				if err := eng1.Delete(ctx, id); err != nil {
					t.Fatalf("Delete p1 %d: %v", i, err)
				}
				delete(durableLive, id.RunID)
				durableDel[id.RunID] = id
			}
			if err := eng1.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}
			if err := eng1.SealActiveColdBlock(); err != nil {
				t.Fatalf("SealActiveColdBlock: %v", err)
			}
			if _, err := eng1.DefragStep(); err != nil && !errors.Is(err, cold.ErrNoEligibleBlock) {
				t.Fatalf("DefragStep: %v", err)
			}

			// Phase 2: Wake up surviving cold runs with a durable delta step, then flush
			// one more batch and leave unsynced WAL + cold writes in flight right before crash!
			for _, tr := range durableLive {
				delta := makeJSONString(4<<10, 'd')
				if _, err := eng1.SaveStep(ctx, tr.id, "s-delta", delta); err != nil {
					t.Fatalf("SaveStep delta: %v", err)
				}
				tr.steps["s-delta"] = delta
			}

			// Ensure all Phase 1 & Phase 2 mutations are 100% durable before starting unsynced writes.
			if err := eng1.FlushWAL(); err != nil {
				t.Fatalf("FlushWAL baseline: %v", err)
			}

			// Phase 3: Switch to T_wal = 500ms so subsequent writes are buffered/in-flight
			// AND also inject unsynced cold Pwrites (simulating mid-op torn writes on coldFS
			// & walFS during power loss).
			eng1.SetWALDelay(500 * time.Millisecond)
			for i := 0; i < 6; i++ {
				uid := makeTieredID(rng, clock, acct, env, app, fn)
				if _, err := eng1.Create(ctx, statev2.CreateState{
					Metadata: statev2.Metadata{
						ID:     uid,
						Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("unsynced-%d-%d", seedIdx, i)}),
					},
					Events: []json.RawMessage{json.RawMessage(`{"name":"unsynced"}`)},
				}); err != nil {
					t.Fatalf("unsynced Create %d: %v", i, err)
				}
				unsyncedCreated[uid.RunID] = uid
				if i%2 == 0 {
					if _, err := eng1.SaveStep(ctx, uid, "u1", makeJSONString(16<<10, 'u')); err != nil {
						t.Fatalf("unsynced SaveStep %d: %v", i, err)
					}
				}
				if i == 5 {
					if err := eng1.Delete(ctx, uid); err != nil {
						t.Fatalf("unsynced Delete: %v", err)
					}
					unsyncedDeleted[uid.RunID] = struct{}{}
				}
			}

			// Also leave an unsynced trailing Pwrite on the active WAL file and an
			// active cold block file (never Fdatasync'd!) so PowerLossReorderSubset
			// and PowerLossTornPage actively exercise torn-tail recovery on BOTH stores!
			if walNames, err := walFS.List(); err == nil && len(walNames) > 0 {
				sort.Strings(walNames)
				if wf, err := walFS.Open(walNames[len(walNames)-1]); err == nil {
					if sz, err := wf.Size(); err == nil {
						garbage := make([]byte, 8192)
						rng.FillBytes(garbage)
						_, _ = wf.Pwrite(garbage, sz)
					}
					_ = wf.Close()
				}
			}
			if coldNames, err := coldFS.List(); err == nil {
				for _, cn := range coldNames {
					if strings.HasPrefix(cn, "blk_") {
						if cf, err := coldFS.Open(cn); err == nil {
							if sz, err := cf.Size(); err == nil && sz > 0 && sz < int64(cold.BlockSize) {
								garbage := make([]byte, 4096)
								rng.FillBytes(garbage)
								_, _ = cf.Pwrite(garbage, sz)
							}
							_ = cf.Close()
						}
						break
					}
				}
			}

			// Power loss crash with PowerLossReorderSubset or PowerLossTornPage!
			hardCrash(t, eng1, curPClk, walFS, coldFS, mode)

			// 100% clean reopen!
			eng2 := openEng(0)
			defer func() { _ = eng2.Close() }()

			// Verify 0 lost durable writes (normal + Jumbo + delta)!
			for runID, exp := range durableLive {
				st, err := eng2.LoadState(ctx, exp.id)
				if err != nil {
					t.Fatalf("durable live run %s lost after %v crash: %v", runID, mode, err)
				}
				for sid, want := range exp.steps {
					if !bytes.Equal(st.Steps[sid], want) {
						t.Fatalf("durable run %s step %s corrupted after %v crash (got len=%d want len=%d)", runID, sid, mode, len(st.Steps[sid]), len(want))
					}
				}
			}

			// Verify 0 resurrected deletes!
			for runID, id := range durableDel {
				ex, err := eng2.Exists(ctx, id)
				if err != nil || ex {
					t.Fatalf("durable deleted run %s resurrected after %v crash: exists=%v err=%v", runID, mode, ex, err)
				}
			}

			// Verify any unsynced runs that happen to survive are internally consistent (readable without error).
			for runID, id := range unsyncedCreated {
				ex, err := eng2.Exists(ctx, id)
				if err != nil {
					t.Fatalf("Exists(unsynced %s): %v", runID, err)
				}
				if ex {
					if _, err := eng2.LoadState(ctx, id); err != nil {
						t.Fatalf("surviving unsynced run %s unreadable: %v", runID, err)
					}
				}
			}
			_ = unsyncedDeleted
		})
	}
}

// TestTieredAuxSpillAgeConfigurableAndSurvivesHardCrash verifies Pillar C
// wiring + Finding #11:
//   - WithAuxSpillAge(15 * time.Minute) spills aged hot idempotency and claim
//     entries to NVMe auxSpillStore on SpillAux(), dropping hot LiveCount() to 0.
//   - Duplicates, tombstones, LookupIdempotency, active claims, and releasing a
//     spilled >15m claim all work cleanly both before and after hardCrash.
//   - Deleting a run whose live key was previously spilled shadows it with a
//     tombstone that survives hardCrash.
//   - Past 24h, SpillAux() O(1)-prunes expired spill segment files and allows
//     recreation and re-claiming.
func TestTieredAuxSpillAgeConfigurableAndSurvivesHardCrash(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9401)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func() *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(16<<20),
			WithMaxRuns(4096),
			WithPoisonOnFree(true),
			WithAuxSpillAge(15*time.Minute),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	rLive := makeTieredID(rng, clock, acct, env, app, fn)
	rDelExp := makeTieredID(rng, clock, acct, env, app, fn)
	rDelEmpty := makeTieredID(rng, clock, acct, env, app, fn)
	rDelAfterSpill := makeTieredID(rng, clock, acct, env, app, fn)
	rClaimHeld := makeTieredID(rng, clock, acct, env, app, fn)
	rClaimRelease := makeTieredID(rng, clock, acct, env, app, fn)

	makeCS := func(id statev2.ID, key string) statev2.CreateState {
		return statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"aux-spill-test"}`)},
		}
	}

	if _, err := eng1.Create(ctx, makeCS(rLive, "K-live")); err != nil {
		t.Fatalf("Create rLive: %v", err)
	}
	if _, err := eng1.Create(ctx, makeCS(rDelExp, "K-del")); err != nil {
		t.Fatalf("Create rDelExp: %v", err)
	}
	if err := eng1.Delete(ctx, rDelExp); err != nil {
		t.Fatalf("Delete rDelExp: %v", err)
	}
	if _, err := eng1.Create(ctx, makeCS(rDelEmpty, "")); err != nil {
		t.Fatalf("Create rDelEmpty: %v", err)
	}
	if err := eng1.Delete(ctx, rDelEmpty); err != nil {
		t.Fatalf("Delete rDelEmpty: %v", err)
	}
	if _, err := eng1.Create(ctx, makeCS(rDelAfterSpill, "K-del-after-spill")); err != nil {
		t.Fatalf("Create rDelAfterSpill: %v", err)
	}

	mdClaimHeld := statev2.Metadata{
		ID:     rClaimHeld,
		Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "C-held"}),
	}
	claimHeld, err := eng1.ClaimFinalization(ctx, mdClaimHeld)
	if err != nil || !claimHeld.Claimed() {
		t.Fatalf("ClaimFinalization(held) = (%v, %v)", claimHeld.Claimed(), err)
	}
	mdClaimRelease := statev2.Metadata{
		ID:     rClaimRelease,
		Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "C-release"}),
	}
	claimRel, err := eng1.ClaimFinalization(ctx, mdClaimRelease)
	if err != nil || !claimRel.Claimed() {
		t.Fatalf("ClaimFinalization(release) = (%v, %v)", claimRel.Claimed(), err)
	}

	// At +10m (< 15m auxSpillAge), SpillAux() must spill 0 entries.
	clock.Advance(10 * time.Minute)
	if iSp, cSp, err := eng1.SpillAux(); err != nil || iSp != 0 || cSp != 0 {
		t.Fatalf("SpillAux at +10m = (%d, %d, %v), want (0, 0, nil)", iSp, cSp, err)
	}
	if eng1.idem.LiveCount() != 4 || eng1.claims.LiveCount() != 2 {
		t.Fatalf("expected hot counts (4, 2) before 15m, got (%d, %d)", eng1.idem.LiveCount(), eng1.claims.LiveCount())
	}

	// Advance another 6m (total +16m >= 15m): SpillAux() spills ALL hot entries to NVMe!
	clock.Advance(6 * time.Minute)
	iSp, cSp, err := eng1.SpillAux()
	if err != nil {
		t.Fatalf("SpillAux at +16m: %v", err)
	}
	if iSp != 4 || cSp != 2 {
		t.Fatalf("SpillAux at +16m = (%d, %d), want (4, 2)", iSp, cSp)
	}
	if eng1.idem.LiveCount() != 0 || eng1.claims.LiveCount() != 0 {
		t.Fatalf("expected hot LiveCount (0, 0) after SpillAux, got (%d, %d)", eng1.idem.LiveCount(), eng1.claims.LiveCount())
	}
	st := eng1.AuxSpillStats()
	if st.IdemSegments == 0 || st.ClaimSegments == 0 || st.IdemEntries != 4 || st.ClaimEntries != 2 {
		t.Fatalf("unexpected AuxSpillStats after spill: %+v", st)
	}

	// Verify enforcement BEFORE hardCrash via auxSpillStore.
	if dupSt, err := eng1.Create(ctx, makeCS(makeTieredID(rng, clock, acct, env, app, fn), "K-live")); !errors.Is(err, state.ErrIdentifierExists) || dupSt.Metadata.ID.RunID != rLive.RunID {
		t.Fatalf("Create(K-live) after spill = (%v, %v), want (%v, ErrIdentifierExists)", dupSt.Metadata.ID.RunID, err, rLive.RunID)
	}
	if _, err := eng1.Create(ctx, makeCS(makeTieredID(rng, clock, acct, env, app, fn), "K-del")); !errors.Is(err, state.ErrIdentifierTombstone) {
		t.Fatalf("Create(K-del) after spill = %v, want ErrIdentifierTombstone", err)
	}
	if _, err := eng1.Create(ctx, makeCS(rDelEmpty, "")); !errors.Is(err, state.ErrIdentifierTombstone) {
		t.Fatalf("Create(rDelEmpty, '') after spill = %v, want ErrIdentifierTombstone", err)
	}
	if ie, err := eng1.LookupIdempotency(ctx, rDelExp, "K-del"); err != nil || ie == nil || !ie.IsTombstone {
		t.Fatalf("LookupIdempotency(K-del) after spill = (%+v, %v), want tombstone", ie, err)
	}
	if dupClaim, err := eng1.ClaimFinalization(ctx, mdClaimHeld); err != nil || dupClaim.Claimed() {
		t.Fatalf("ClaimFinalization(held) after spill = (%v, %v), want (false, nil)", dupClaim.Claimed(), err)
	}

	// Release a >15m spilled claim -> must allow immediate re-claim!
	if err := claimRel.Release(ctx); err != nil {
		t.Fatalf("Release(spilled claim): %v", err)
	}
	claimRel2, err := eng1.ClaimFinalization(ctx, mdClaimRelease)
	if err != nil || !claimRel2.Claimed() {
		t.Fatalf("ClaimFinalization after releasing spilled claim = (%v, %v), want (true, nil)", claimRel2.Claimed(), err)
	}
	if err := claimRel2.Release(ctx); err != nil {
		t.Fatalf("Release(claimRel2): %v", err)
	}

	// Delete a run whose live key was already spilled -> must shadow spilled live key with a tombstone!
	if err := eng1.Delete(ctx, rDelAfterSpill); err != nil {
		t.Fatalf("Delete(rDelAfterSpill): %v", err)
	}
	if _, err := eng1.Create(ctx, makeCS(makeTieredID(rng, clock, acct, env, app, fn), "K-del-after-spill")); !errors.Is(err, state.ErrIdentifierTombstone) {
		t.Fatalf("Create(K-del-after-spill) after Delete = %v, want ErrIdentifierTombstone", err)
	}

	// Hard crash and reopen: ALL spilled entries + tombstones + claims MUST survive!
	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)
	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	if _, err := eng2.Create(ctx, makeCS(makeTieredID(rng, clock, acct, env, app, fn), "K-live")); !errors.Is(err, state.ErrIdentifierExists) {
		t.Fatalf("post-crash Create(K-live) = %v, want ErrIdentifierExists", err)
	}
	if _, err := eng2.Create(ctx, makeCS(makeTieredID(rng, clock, acct, env, app, fn), "K-del")); !errors.Is(err, state.ErrIdentifierTombstone) {
		t.Fatalf("post-crash Create(K-del) = %v, want ErrIdentifierTombstone", err)
	}
	if _, err := eng2.Create(ctx, makeCS(rDelEmpty, "")); !errors.Is(err, state.ErrIdentifierTombstone) {
		t.Fatalf("post-crash Create(rDelEmpty, '') = %v, want ErrIdentifierTombstone", err)
	}
	if _, err := eng2.Create(ctx, makeCS(makeTieredID(rng, clock, acct, env, app, fn), "K-del-after-spill")); !errors.Is(err, state.ErrIdentifierTombstone) {
		t.Fatalf("post-crash Create(K-del-after-spill) = %v, want ErrIdentifierTombstone", err)
	}
	if dupClaim, err := eng2.ClaimFinalization(ctx, mdClaimHeld); err != nil || dupClaim.Claimed() {
		t.Fatalf("post-crash ClaimFinalization(held) = (%v, %v), want (false, nil)", dupClaim.Claimed(), err)
	}
	// Released spilled claim must stay released after hardCrash!
	if relCheck, err := eng2.ClaimFinalization(ctx, mdClaimRelease); err != nil || !relCheck.Claimed() {
		t.Fatalf("post-crash ClaimFinalization(released) = (%v, %v), want (true, nil)", relCheck.Claimed(), err)
	} else {
		_ = relCheck.Release(ctx)
	}

	// Advance past 24h -> PruneExpired removes spill segment files and allows recreation!
	clock.Advance(24 * time.Hour)
	if _, _, err := eng2.SpillAux(); err != nil {
		t.Fatalf("SpillAux after 24h: %v", err)
	}
	prunedSt := eng2.AuxSpillStats()
	if prunedSt.IdemSegments != 0 || prunedSt.ClaimSegments != 0 || prunedSt.ExpiredFilesRemoved == 0 {
		t.Fatalf("expected all expired spill segments pruned after 24h, got %+v", prunedSt)
	}
	if _, err := eng2.Create(ctx, makeCS(makeTieredID(rng, clock, acct, env, app, fn), "K-del")); err != nil {
		t.Fatalf("Create(K-del) after 24h expiry = %v, want nil", err)
	}
	if cAfter, err := eng2.ClaimFinalization(ctx, mdClaimHeld); err != nil || !cAfter.Claimed() {
		t.Fatalf("ClaimFinalization(held) after 24h expiry = (%v, %v), want (true, nil)", cAfter.Claimed(), err)
	}
}

// TestTieredAuxSpillPreventsErrIdemFullAndClaimFullUnderChurn verifies on-demand
// per-stripe spill before ErrIdemFull / ErrClaimFull: with a tiny
// WithAuxMaxEntries(1024) + auxSpillStore, churning 5,000+ Create /
// ClaimFinalization / Delete cycles across multiple tenants within 10 minutes
// produces ZERO ErrIdemFull or ErrClaimFull errors.
func TestTieredAuxSpillPreventsErrIdemFullAndClaimFullUnderChurn(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9402)
	walFS, coldFS := newTieredSimFS(rng)

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(32<<20),
		WithMaxRuns(4096),
		WithAuxMaxEntries(1024),
		WithTombstoneTTL(5*time.Second),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(1<<20)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	const (
		numTenants = 4
		totalRuns  = 5200
	)
	type tenant struct {
		acct, env, app, fn uuid.UUID
	}
	tenants := make([]tenant, numTenants)
	for i := range tenants {
		tenants[i] = tenant{rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()}
	}

	type sampleCheck struct {
		id  statev2.ID
		key string
		md  statev2.Metadata
	}
	var samples []sampleCheck
	evt := []json.RawMessage{json.RawMessage(`{"name":"churn"}`)}

	for i := 0; i < totalRuns; i++ {
		if i%500 == 0 && i > 0 {
			// Advance slightly, staying well within 10 minutes (< 24h TTL and < 1h spill age).
			clock.Advance(30 * time.Second)
		}
		ten := tenants[i%numTenants]
		id := makeTieredID(rng, clock, ten.acct, ten.env, ten.app, ten.fn)
		key := fmt.Sprintf("churn-key-%d", i)
		md := statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
		}
		if _, err := eng.Create(ctx, statev2.CreateState{Metadata: md, Events: evt}); err != nil {
			t.Fatalf("Create %d failed (must never hit ErrIdemFull): %v", i, err)
		}
		claim, err := eng.ClaimFinalization(ctx, md)
		if err != nil {
			t.Fatalf("ClaimFinalization %d failed (must never hit ErrClaimFull): %v", i, err)
		}
		if !claim.Claimed() {
			t.Fatalf("ClaimFinalization %d unexpectedly not claimed", i)
		}
		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete %d failed: %v", i, err)
		}
		if i%500 == 0 {
			samples = append(samples, sampleCheck{id: id, key: key, md: md})
		}
	}

	if got := eng.IdemStats().RejectedFull; got != 0 {
		t.Fatalf("IdemStats().RejectedFull = %d, want 0", got)
	}
	if got := eng.ClaimStats().RejectedFull; got != 0 {
		t.Fatalf("ClaimStats().RejectedFull = %d, want 0", got)
	}
	spStats := eng.AuxSpillStats()
	if spStats.IdemEntries == 0 || spStats.ClaimEntries == 0 {
		t.Fatalf("expected non-zero spilled aux entries under 5200-run churn with cap 1024, got %+v", spStats)
	}

	// Spot-check that spilled tombstones and active claims are still enforced!
	for _, s := range samples {
		dupID := s.id
		dupID.RunID = rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     dupID,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: s.key}),
			},
			Events: evt,
		}); !errors.Is(err, state.ErrIdentifierTombstone) {
			t.Fatalf("Create(spilled tombstone %s) = %v, want ErrIdentifierTombstone", s.key, err)
		}
		if c, err := eng.ClaimFinalization(ctx, s.md); err != nil || c.Claimed() {
			t.Fatalf("ClaimFinalization(spilled claim %s) = (%v, %v), want (false, nil)", s.key, c.Claimed(), err)
		}
	}
}

// TestTieredHardCrash_MigrateWithTwalPositiveOver126RunsNeverDropsRuns verifies
// Finding #2: under T_wal = 10ms, flushing 135 runs to cold and migrating all
// 135 (crossing MaxTombstonesPerPage = 126 so Engine flushes WAL FIRST before
// cold tombstones) followed by hardCrash NEVER drops any of the 135 runs.
func TestTieredHardCrash_MigrateWithTwalPositiveOver126RunsNeverDropsRuns(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9403)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func(delay time.Duration) *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(32<<20),
			WithMaxRuns(4096),
			WithPoisonOnFree(true),
			WithWALDelay(delay),
			WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng(10 * time.Millisecond)
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	const numRuns = 135
	ids := make([]statev2.ID, numRuns)
	for i := 0; i < numRuns; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		ids[i] = id
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("m135-orig-%d", i)}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"orig"}`)},
		}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if err := eng1.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun %d: %v", i, err)
		}
	}

	// Migrate all 135 cold runs under T_wal = 10ms (crossing 126 tombstones/page).
	for i, id := range ids {
		if err := eng1.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: fmt.Sprintf("m135-mig-%d", i)}),
			},
			Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"migrated","i":%d}`, i))},
			Steps: map[string]json.RawMessage{
				"mig-step": json.RawMessage(fmt.Sprintf(`{"v":%d}`, i)),
			},
			Stack: []string{"mig-step"},
		}); err != nil {
			t.Fatalf("Migrate %d: %v", i, err)
		}
	}

	// Advance past T_wal and flush remaining buffered WAL records, then hardCrash.
	clock.Advance(20 * time.Millisecond)
	if err := eng1.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng(0)
	defer func() { _ = eng2.Close() }()

	if got := eng2.ResourceStats().LiveRuns; got != numRuns {
		t.Fatalf("LiveRuns after hardCrash = %d, want %d (dropped runs!)", got, numRuns)
	}
	for i, id := range ids {
		st, err := eng2.LoadState(ctx, id)
		if err != nil {
			t.Fatalf("LoadState(%d) after hardCrash: %v", i, err)
		}
		if st.Metadata.Config.FunctionVersion != 2 {
			t.Fatalf("run %d FunctionVersion = %d, want 2", i, st.Metadata.Config.FunctionVersion)
		}
		wantStep := fmt.Sprintf(`{"v":%d}`, i)
		if string(st.Steps["mig-step"]) != wantStep {
			t.Fatalf("run %d step = %q, want %q", i, st.Steps["mig-step"], wantStep)
		}
	}
}

// TestTieredHardCrash_ColdKeyReusedInWALNotDroppedOnReplay verifies Finding #3:
// deferring cold IdemKey restoration until AFTER replayFromWAL ensures that:
//   - a cold run whose key was deleted in WAL (before cold tombstone flush)
//     keeps its WAL tombstone rather than being restored as live;
//   - a new run in WAL reusing a key previously held by an older cold run is
//     NEVER dropped with ErrIdentifierExists during WAL replay.
func TestTieredHardCrash_ColdKeyReusedInWALNotDroppedOnReplay(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9404)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func() *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(16<<20),
			WithMaxRuns(4096),
			WithPoisonOnFree(true),
			WithWALStore(walFS, wal.WithSegmentBytes(256<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// 1. Create r1 with "K-shared", flush to cold.
	r1 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K-shared"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"r1"}`)},
	}); err != nil {
		t.Fatalf("Create r1: %v", err)
	}
	if err := eng1.FlushRun(r1.RunID); err != nil {
		t.Fatalf("FlushRun r1: %v", err)
	}

	// 2. Also create rColdDel with "K-del-cold", flush to cold, then Delete in WAL
	//    WITHOUT flushing cold tombstones, and recreate rColdDel with "K-fresh".
	rColdDel := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     rColdDel,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "K-del-cold"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"rColdDel-v1"}`)},
	}); err != nil {
		t.Fatalf("Create rColdDel: %v", err)
	}
	if err := eng1.FlushRun(rColdDel.RunID); err != nil {
		t.Fatalf("FlushRun rColdDel: %v", err)
	}
	if err := eng1.Delete(ctx, rColdDel); err != nil {
		t.Fatalf("Delete rColdDel: %v", err)
	}
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     rColdDel,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K-fresh"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"rColdDel-v2"}`)},
	}); err != nil {
		t.Fatalf("recreate rColdDel with K-fresh: %v", err)
	}

	// 3. Advance 25h so r1's "K-shared" expires while r1 stays live in cold,
	//    then Create r2 reusing "K-shared" in WAL!
	clock.Advance(25 * time.Hour)
	r2 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K-shared"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"r2"}`)},
	}); err != nil {
		t.Fatalf("Create r2 reusing K-shared after 25h: %v", err)
	}

	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	// r2 MUST NOT be dropped on replay, and LookupIdempotency("K-shared") must point to r2!
	if ex, err := eng2.Exists(ctx, r2); err != nil || !ex {
		t.Fatalf("Exists(r2) after crash = (%v, %v), want (true, nil)", ex, err)
	}
	if ie, err := eng2.LookupIdempotency(ctx, r2, "K-shared"); err != nil || ie == nil || ie.RunID != r2.RunID || ie.IsTombstone {
		t.Fatalf("LookupIdempotency(K-shared) = (%+v, %v), want live r2=%v", ie, err, r2.RunID)
	}
	// rColdDel must be live at v2 with "K-fresh", while "K-del-cold" expired after 25h.
	if md, err := eng2.LoadMetadata(ctx, rColdDel); err != nil || md.Config.FunctionVersion != 2 || md.Config.Idempotency != "K-fresh" {
		t.Fatalf("LoadMetadata(rColdDel) = (%+v, %v), want v2/K-fresh", md.Config, err)
	}
}

// TestTieredHardCrash_ReplayDoesNotOOMSmallArenaAfterHeavyChurn churns 2,000
// runs of 32 KB (~64 MiB total) inside an 8 MiB arena without a WAL reclaim.
// replay applies each Create, SaveStep and Delete in LSN order, so it never
// needs more hot memory than the live engine used and recovers without OOM.
func TestTieredHardCrash_ReplayDoesNotOOMSmallArenaAfterHeavyChurn(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9405)
	walFS, coldFS := newTieredSimFS(rng)

	var curPClk *processClock
	openEng := func() *Engine {
		curPClk = newProcessClock(clock)
		eng, err := New(
			WithClock(curPClk),
			WithArenaBytes(8<<20),
			WithMaxRuns(8192),
			WithTombstoneTTL(5*time.Second),
			WithPoisonOnFree(true),
			// Large segment size so ZERO WAL segments are reclaimed before crash.
			WithWALStore(walFS, wal.WithSegmentBytes(128<<20)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng
	}

	eng1 := openEng()
	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	step32K := makeJSONString(32<<10, 'a')
	evt := []json.RawMessage{json.RawMessage(`{"name":"oom-churn"}`)}

	// Create 4 surviving live runs first.
	const numLive = 4
	liveIDs := make([]statev2.ID, numLive)
	for i := 0; i < numLive; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		liveIDs[i] = id
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("live-keep-%d", i)}),
			},
			Events: evt,
		}); err != nil {
			t.Fatalf("Create live %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, id, "s1", step32K); err != nil {
			t.Fatalf("SaveStep live %d: %v", i, err)
		}
	}

	// Churn 2,000 runs x 32 KB (~64 MiB total, ~8x the 8 MiB slab arena) keeping
	// only 1 churn run live at a time.
	const churnRuns = 2000
	var sampleDeletedKeys []string
	for i := 0; i < churnRuns; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		key := fmt.Sprintf("churn-32k-%d", i)
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
			},
			Events: evt,
		}); err != nil {
			t.Fatalf("Create churn %d: %v", i, err)
		}
		if _, err := eng1.SaveStep(ctx, id, "big", step32K); err != nil {
			t.Fatalf("SaveStep churn %d: %v", i, err)
		}
		if err := eng1.Delete(ctx, id); err != nil {
			t.Fatalf("Delete churn %d: %v", i, err)
		}
		if i%500 == 0 {
			sampleDeletedKeys = append(sampleDeletedKeys, key)
		}
	}

	// Also verify delete -> recreate of the same RunID survives replay!
	rRec := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{ID: rRec, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "rec-k1"})},
		Events:   evt,
	}); err != nil {
		t.Fatalf("Create rRec v1: %v", err)
	}
	if err := eng1.Delete(ctx, rRec); err != nil {
		t.Fatalf("Delete rRec v1: %v", err)
	}
	if _, err := eng1.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{ID: rRec, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "rec-k2"})},
		Events:   evt,
	}); err != nil {
		t.Fatalf("Create rRec v2: %v", err)
	}
	if _, err := eng1.SaveStep(ctx, rRec, "s2", []byte(`"recreated-ok"`)); err != nil {
		t.Fatalf("SaveStep rRec v2: %v", err)
	}

	hardCrash(t, eng1, curPClk, walFS, coldFS, sim.PowerLossDropAll)

	// Reopen in the SAME 8 MiB slab arena: MUST succeed with ZERO ErrOutOfMemory!
	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	if got := eng2.ResourceStats().LiveRuns; got != numLive+1 {
		t.Fatalf("LiveRuns after replay = %d, want %d", got, numLive+1)
	}
	for i, id := range liveIDs {
		st, err := eng2.LoadState(ctx, id)
		if err != nil {
			t.Fatalf("LoadState live %d: %v", i, err)
		}
		if !bytes.Equal(st.Steps["s1"], step32K) {
			t.Fatalf("live %d step corrupted", i)
		}
	}
	stRec, err := eng2.LoadState(ctx, rRec)
	if err != nil || stRec.Metadata.Config.FunctionVersion != 2 || string(stRec.Steps["s2"]) != `"recreated-ok"` {
		t.Fatalf("recreated rRec after replay = (%+v, %v), want v2/recreated-ok", stRec.Metadata.Config, err)
	}
	for _, k := range append(sampleDeletedKeys, "rec-k1") {
		if _, err := eng2.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     makeTieredID(rng, clock, acct, env, app, fn),
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: k}),
			},
			Events: evt,
		}); !errors.Is(err, state.ErrIdentifierTombstone) {
			t.Fatalf("Create(deleted key %q) after replay = %v, want ErrIdentifierTombstone", k, err)
		}
	}
}

// TestTieredWALCheckpointBudgetFlushesHotPinnedRun verifies Finding #9:
// continuously touching 1 hot run while churning WAL past walCheckpointBudget
// causes FlushForWALBudget() to flush the hot pinned run to cold so ReclaimWAL
// can reclaim old sealed WAL segments.
func TestTieredWALCheckpointBudgetFlushesHotPinnedRun(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9406)
	walFS, coldFS := newTieredSimFS(rng)

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(32<<20),
		WithMaxRuns(4096),
		WithFlushAge(10*time.Minute),
		WithWALCheckpointBudget(48<<10),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"wal-budget"}`)}

	// Create 1 long-lived hot run pinning segment 1.
	rPinned := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     rPinned,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "pinned-hot"}),
		},
		Events: evt,
	}); err != nil {
		t.Fatalf("Create rPinned: %v", err)
	}

	// Continuously touch rPinned (keeping it younger than 10m FlushAge) while
	// churning noise runs past the 48 KiB WAL checkpoint budget across sealed segments.
	noise := makeIncompressibleJSONString(rng, 8<<10)
	for i := 0; i < 12; i++ {
		clock.Advance(time.Second)
		if _, err := eng.SaveStep(ctx, rPinned, fmt.Sprintf("touch-%d", i), []byte(`{"ok":true}`)); err != nil {
			t.Fatalf("SaveStep rPinned %d: %v", i, err)
		}
		tmpID := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: tmpID, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   evt,
		}); err != nil {
			t.Fatalf("Create noise %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, tmpID, "n", noise); err != nil {
			t.Fatalf("SaveStep noise %d: %v", i, err)
		}
		if err := eng.Delete(ctx, tmpID); err != nil {
			t.Fatalf("Delete noise %d: %v", i, err)
		}
	}

	// FlushAgedRuns MUST NOT flush rPinned (touched 0s ago < 10m FlushAge),
	// and ReclaimWAL(0) MUST remain pinned by rPinned.
	if aged, err := eng.FlushAgedRuns(); err != nil || aged != 0 {
		t.Fatalf("FlushAgedRuns = (%d, %v), want (0, nil)", aged, err)
	}
	sealedBefore := eng.WALStats().SealedSegments
	if sealedBefore < 2 {
		t.Fatalf("expected >= 2 sealed WAL segments before budget flush, got %d", sealedBefore)
	}
	if rec, err := eng.ReclaimWAL(0); err != nil || rec != 0 {
		t.Fatalf("ReclaimWAL before FlushForWALBudget = (%d, %v), want (0, nil)", rec, err)
	}

	// FlushForWALBudget MUST flush rPinned to cold so ReclaimWAL reclaims sealed segments!
	flushed, err := eng.FlushForWALBudget()
	if err != nil || flushed != 1 {
		t.Fatalf("FlushForWALBudget = (%d, %v), want (1, nil)", flushed, err)
	}
	ent, found := eng.IndexLookup(rPinned.RunID)
	if !found || ent.TierState != TierCold {
		t.Fatalf("expected rPinned TierCold after FlushForWALBudget, found=%v tier=%d", found, ent.TierState)
	}
	reclaimed, err := eng.ReclaimWAL(0)
	if err != nil || reclaimed == 0 {
		t.Fatalf("ReclaimWAL after FlushForWALBudget = (%d, %v), want > 0", reclaimed, err)
	}
	if st, err := eng.LoadState(ctx, rPinned); err != nil || len(st.Steps) != 12 {
		t.Fatalf("LoadState(rPinned) after budget flush = (%d steps, %v), want (12, nil)", len(st.Steps), err)
	}
}

// TestTieredMaintenanceSealsIdleColdBlockAndPreventsSprigFull verifies Findings
// #9, #10, and #12: over 25 simulated hours of churn with maintenance enabled,
// idle active cold blocks are sealed & defragged, RunIndex tombstones stay
// unpinned (never hitting ErrIndexFull), maintenance reports zero unexpected
// errors, and 20/20 fresh Creates succeed at +25h.
func TestTieredMaintenanceSealsIdleColdBlockAndPreventsSprigFull(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9407)
	walFS, coldFS := newTieredSimFS(rng)

	var maintErrMu sync.Mutex
	var maintErrs []error

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(16<<20),
		WithMaxRuns(64),
		WithNumSprigs(4),
		WithAuxMaxEntries(1024),
		WithTombstoneTTL(5*time.Second),
		WithFlushAge(10*time.Second),
		WithAuxSpillAge(15*time.Minute),
		WithWALCheckpointBudget(64<<10),
		WithMaintenanceErrorHandler(func(err error) {
			maintErrMu.Lock()
			maintErrs = append(maintErrs, err)
			maintErrMu.Unlock()
		}),
		WithPoisonOnFree(true),
		WithWALStore(walFS, wal.WithSegmentBytes(32<<10)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"maint-25h"}`)}
	stepPayload := makeJSONString(2048, 'm')

	// Churn for 25 simulated hours (50 waves x 30m = 25h), 16 runs per wave = 800 total runs
	// inside a tiny WithMaxRuns(64) index!
	for wave := 0; wave < 50; wave++ {
		waveIDs := make([]statev2.ID, 16)
		for i := 0; i < 16; i++ {
			id := makeTieredID(rng, clock, acct, env, app, fn)
			waveIDs[i] = id
			if _, err := eng.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     id,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("w%d-r%d", wave, i)}),
				},
				Events: evt,
			}); err != nil {
				t.Fatalf("wave %d Create %d failed: %v", wave, i, err)
			}
			if _, err := eng.SaveStep(ctx, id, "s1", stepPayload); err != nil {
				t.Fatalf("wave %d SaveStep %d failed: %v", wave, i, err)
			}
		}
		// Advance past flushAgeSec so maintenance flushes runs to cold and sees active block.
		clock.Advance(15 * time.Second)
		eng.runMaintenanceOnce()

		// Delete all 16 cold runs in this wave.
		for _, id := range waveIDs {
			if err := eng.Delete(ctx, id); err != nil {
				t.Fatalf("wave %d Delete failed: %v", wave, err)
			}
		}

		// Advance 29m45s (total 30m/wave) and run maintenance passes so idle active
		// cold block seals, defrag reclaims it, aux spills/prunes, and WAL reclaims.
		clock.Advance(15 * time.Minute)
		eng.runMaintenanceOnce()
		clock.Advance(14*time.Minute + 45*time.Second)
		eng.runMaintenanceOnce()
	}

	// Verify idle active cold block was sealed and defragged cleanly, and aux spill
	// segment fan-out stayed strictly bounded across 50 waves / 25 hours.
	if got := eng.ColdStats().DefraggedBlocks; got == 0 {
		t.Fatalf("expected maintenance to seal and defrag idle cold blocks, got DefraggedBlocks=0 (cold=%+v)", eng.ColdStats())
	}
	if sp := eng.AuxSpillStats(); sp.IdemSegments > auxSpillMaxSegments || sp.ClaimSegments > auxSpillMaxSegments {
		t.Fatalf("aux spill segment fan-out exceeded cap %d: %+v", auxSpillMaxSegments, sp)
	}

	// At +25h, 20/20 fresh Creates MUST succeed with zero ErrIndexFull!
	for i := 0; i < 20; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		if _, err := eng.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("final-25h-%d", i)}),
			},
			Events: evt,
		}); err != nil {
			t.Fatalf("final +25h Create %d failed: %v", i, err)
		}
	}

	maintErrMu.Lock()
	defer maintErrMu.Unlock()
	if len(maintErrs) > 0 {
		t.Fatalf("maintenance reported unexpected errors: %v", maintErrs)
	}
}

func TestTieredReclaimWALSpillsAuxInsteadOfWALCheckpoint(t *testing.T) {
	ctx := context.Background()
	walFS := sim.NewSimFS(sim.NewRand(7701))
	coldFS := sim.NewSimFS(sim.NewRand(7702))
	coldFS.SetRequireAlignedIO(cold.PageSize)
	clock := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7703)

	pClk := newProcessClock(clock)
	eng, err := New(
		WithClock(pClk),
		WithArenaBytes(16<<20),
		WithMaxRuns(1024),
		WithWALStore(walFS, wal.WithSegmentBytes(4<<10)),
		WithColdStore(coldFS),
		WithWALDelay(0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"reclaim/spill-aux"}`)}

	// Create + ClaimFinalization + Delete 20 runs so WAL rotates multiple segments.
	deletedKeys := make([]string, 20)
	claimedMDs := make([]statev2.Metadata, 20)
	for i := 0; i < 20; i++ {
		id := makeTieredID(rng, clock, acct, env, app, fn)
		key := fmt.Sprintf("reclaim-spill-key-%d", i)
		deletedKeys[i] = key
		md := statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
		}
		claimedMDs[i] = md
		if _, err := eng.Create(ctx, statev2.CreateState{Metadata: md, Events: evt}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		cl, err := eng.ClaimFinalization(ctx, md)
		if err != nil || !cl.Claimed() {
			t.Fatalf("ClaimFinalization %d: cl=%v err=%v", i, cl.Claimed(), err)
		}
		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete %d: %v", i, err)
		}
	}
	if err := eng.wal.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	walRecsBefore := eng.WALStats().RecordsWritten
	reclaimed, err := eng.ReclaimWAL(0)
	if err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected sealed WAL segments to be reclaimed, got 0")
	}
	// Crucial: ZERO RecCheckpoint records were written to the WAL!
	if got := eng.WALStats().RecordsWritten; got != walRecsBefore {
		t.Fatalf("ReclaimWAL wrote %d RecCheckpoint records to WAL, want 0 (must spill to auxSpill instead)", got-walRecsBefore)
	}
	spStats := eng.AuxSpillStats()
	if spStats.IdemEntries < 20 || spStats.ClaimEntries < 20 {
		t.Fatalf("expected auxSpill to hold >=20 idem & claim entries, got %+v", spStats)
	}

	// Hard crash and reopen: every tombstoned key and active claim must survive.
	hardCrash(t, eng, pClk, walFS, coldFS, sim.PowerLossReorderSubset)

	pClk2 := newProcessClock(clock)
	eng2, err := New(
		WithClock(pClk2),
		WithArenaBytes(16<<20),
		WithMaxRuns(1024),
		WithWALStore(walFS, wal.WithSegmentBytes(4<<10)),
		WithColdStore(coldFS),
		WithWALDelay(0),
	)
	if err != nil {
		t.Fatalf("reopen New: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	for i := 0; i < 20; i++ {
		freshID := makeTieredID(rng, clock, acct, env, app, fn)
		_, err := eng2.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     freshID,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: deletedKeys[i]}),
			},
			Events: evt,
		})
		if !errors.Is(err, state.ErrIdentifierTombstone) {
			t.Fatalf("post-crash Create(%s): err=%v, want ErrIdentifierTombstone", deletedKeys[i], err)
		}
		cl, err := eng2.ClaimFinalization(ctx, claimedMDs[i])
		if err != nil || cl.Claimed() {
			t.Fatalf("post-crash ClaimFinalization %d: claimed=%v err=%v, want false/nil", i, cl.Claimed(), err)
		}
	}
}

func TestTieredWithClaimTTLAndRunAgeHistogram(t *testing.T) {
	ctx := context.Background()
	walFS := sim.NewSimFS(sim.NewRand(7711))
	coldFS := sim.NewSimFS(sim.NewRand(7712))
	coldFS.SetRequireAlignedIO(cold.PageSize)
	clock := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7713)

	pClk := newProcessClock(clock)
	eng, err := New(
		WithClock(pClk),
		WithArenaBytes(16<<20),
		WithMaxRuns(1024),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithClaimTTL(2*time.Hour),
		WithAuxSpillAge(30*time.Minute),
		WithWALDelay(0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"claim-ttl/age-hist"}`)}

	// Create 3 runs and delete them at ages 500ms (bucket 0), 5s (bucket 1), and 2m (bucket 3).
	id0 := makeTieredID(rng, clock, acct, env, app, fn)
	md0 := statev2.Metadata{ID: id0, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "claim-2h"})}
	if _, err := eng.Create(ctx, statev2.CreateState{Metadata: md0, Events: evt}); err != nil {
		t.Fatalf("Create id0: %v", err)
	}
	cl, err := eng.ClaimFinalization(ctx, md0)
	if err != nil || !cl.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", cl.Claimed(), err)
	}
	clock.Advance(500 * time.Millisecond)
	if err := eng.Delete(ctx, id0); err != nil {
		t.Fatalf("Delete id0: %v", err)
	}

	id1 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{ID: id1, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
		Events:   evt,
	}); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	clock.Advance(5 * time.Second)
	if err := eng.Delete(ctx, id1); err != nil {
		t.Fatalf("Delete id1: %v", err)
	}

	id2 := makeTieredID(rng, clock, acct, env, app, fn)
	if _, err := eng.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{ID: id2, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
		Events:   evt,
	}); err != nil {
		t.Fatalf("Create id2: %v", err)
	}
	clock.Advance(2 * time.Minute)
	if err := eng.Delete(ctx, id2); err != nil {
		t.Fatalf("Delete id2: %v", err)
	}

	hist := eng.RunAgeAtDeleteHistogram()
	if hist[0] != 1 || hist[1] != 1 || hist[3] != 1 {
		t.Fatalf("RunAgeAtDeleteHistogram = %v, want [1 1 0 1 0 0 0 0]", hist)
	}

	// Advance to +45m (>30m auxSpillAge, <2h claimTTL): SpillAux spills the claim,
	// and it remains active across hardCrash until +2h.
	clock.Advance(43 * time.Minute)
	if _, cs, err := eng.SpillAux(); err != nil || cs != 1 {
		t.Fatalf("SpillAux: claimsSpilled=%d err=%v, want 1/nil", cs, err)
	}
	hardCrash(t, eng, pClk, walFS, coldFS, sim.PowerLossReorderSubset)

	pClk2 := newProcessClock(clock)
	eng2, err := New(
		WithClock(pClk2),
		WithArenaBytes(16<<20),
		WithMaxRuns(1024),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithClaimTTL(2*time.Hour),
		WithAuxSpillAge(30*time.Minute),
		WithWALDelay(0),
	)
	if err != nil {
		t.Fatalf("reopen New: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	// At +1h59m, claim is still held.
	clock.Advance(74 * time.Minute)
	cl2, err := eng2.ClaimFinalization(ctx, md0)
	if err != nil || cl2.Claimed() {
		t.Fatalf("ClaimFinalization at 1h59m: claimed=%v err=%v, want false/nil", cl2.Claimed(), err)
	}
	// At +2h01m (>2h custom ClaimTTL, well before 24h), claim has expired and can be re-acquired.
	clock.Advance(2 * time.Minute)
	cl3, err := eng2.ClaimFinalization(ctx, md0)
	if err != nil || !cl3.Claimed() {
		t.Fatalf("ClaimFinalization at 2h01m: claimed=%v err=%v, want true/nil", cl3.Claimed(), err)
	}
}

// TestTieredHardCrash_MigrateKeyToNoKeyThenCreateSameKey verifies the critical
// pre-M3 replay bug:
//  1. Migrate(D, K) -> Migrate(D, "") -> Create(C, K) -> SaveStep(C) -> hardCrash
//     must NOT hand K back to D on replay or drop C and its steps (both WAL-only
//     and Cold+WAL, T_wal=0).
//  2. Create(D, K1) -> Migrate(D, K2) -> Migrate(D, "") -> Create(C, K2) ->
//     SaveStep(C) -> hardCrash must keep K1 -> D and K2 -> C intact.
func TestTieredHardCrash_MigrateKeyToNoKeyThenCreateSameKey(t *testing.T) {
	for _, withCold := range []bool{false, true} {
		mode := "wal_only"
		if withCold {
			mode = "cold_and_wal"
		}
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
			rng := sim.NewRand(9701)
			walFS, coldFS := newTieredSimFS(rng)
			acct := uuid.New()
			env := uuid.New()
			fn := uuid.New()

			openEng := func() (*Engine, *processClock) {
				pClk := newProcessClock(clock)
				opts := []Option{
					WithClock(pClk),
					WithArenaBytes(16 << 20),
					WithMaxRuns(1024),
					WithWALStore(walFS, wal.WithSegmentBytes(32<<10)),
					WithWALDelay(0),
				}
				if withCold {
					opts = append(opts, WithColdStore(coldFS, cold.WithSyncIO(true)))
				}
				eng, err := New(opts...)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return eng, pClk
			}

			eng1, pClk1 := openEng()

			// Scenario 1: Migrate(D, K) -> Migrate(D, "") -> Create(C, K) -> SaveStep(C) -> hardCrash.
			idD := statev2.ID{RunID: rng.NewULID(uint64(clock.NowMS())), FunctionID: fn, Tenant: statev2.Tenant{AccountID: acct, EnvID: env}}
			idC := statev2.ID{RunID: rng.NewULID(uint64(clock.NowMS() + 1)), FunctionID: fn, Tenant: statev2.Tenant{AccountID: acct, EnvID: env}}
			const keyK = "mig-unowned-K"

			if err := eng1.Migrate(ctx, statev2.MigrateState{
				Metadata: statev2.Metadata{
					ID:     idD,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: keyK}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"d/1"}`)},
			}); err != nil {
				t.Fatalf("Migrate(D, K): %v", err)
			}
			if withCold {
				if err := eng1.FlushRun(idD.RunID); err != nil {
					t.Fatalf("FlushRun(D) #1: %v", err)
				}
			}
			if err := eng1.Migrate(ctx, statev2.MigrateState{
				Metadata: statev2.Metadata{
					ID:     idD,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: ""}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"d/2"}`)},
			}); err != nil {
				t.Fatalf("Migrate(D, ''): %v", err)
			}
			if _, err := eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     idC,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: keyK}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"c/1"}`)},
			}); err != nil {
				t.Fatalf("Create(C, K) live: %v", err)
			}
			stepPayload := []byte(`{"ok":"c-step-1"}`)
			if _, err := eng1.SaveStep(ctx, idC, "s1", stepPayload); err != nil {
				t.Fatalf("SaveStep(C, s1): %v", err)
			}

			// Scenario 2: Create(D2, K1) -> Migrate(D2, K2) -> Migrate(D2, "") -> Create(C2, K2) -> SaveStep(C2).
			idD2 := statev2.ID{RunID: rng.NewULID(uint64(clock.NowMS() + 2)), FunctionID: fn, Tenant: statev2.Tenant{AccountID: acct, EnvID: env}}
			idC2 := statev2.ID{RunID: rng.NewULID(uint64(clock.NowMS() + 3)), FunctionID: fn, Tenant: statev2.Tenant{AccountID: acct, EnvID: env}}
			const keyK1, keyK2 = "owned-K1", "transient-K2"
			if _, err := eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     idD2,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: keyK1}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"d2/1"}`)},
			}); err != nil {
				t.Fatalf("Create(D2, K1): %v", err)
			}
			if err := eng1.Migrate(ctx, statev2.MigrateState{
				Metadata: statev2.Metadata{
					ID:     idD2,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: keyK2}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"d2/2"}`)},
			}); err != nil {
				t.Fatalf("Migrate(D2, K2): %v", err)
			}
			if err := eng1.Migrate(ctx, statev2.MigrateState{
				Metadata: statev2.Metadata{
					ID:     idD2,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 3, Idempotency: ""}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"d2/3"}`)},
			}); err != nil {
				t.Fatalf("Migrate(D2, ''): %v", err)
			}
			if _, err := eng1.Create(ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     idC2,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: keyK2}),
				},
				Events: []json.RawMessage{json.RawMessage(`{"name":"c2/1"}`)},
			}); err != nil {
				t.Fatalf("Create(C2, K2) live: %v", err)
			}
			if _, err := eng1.SaveStep(ctx, idC2, "s2", []byte(`{"ok":"c2-step"}`)); err != nil {
				t.Fatalf("SaveStep(C2, s2): %v", err)
			}

			if withCold {
				hardCrash(t, eng1, pClk1, walFS, coldFS, sim.PowerLossDropAll)
			} else {
				hardCrash(t, eng1, pClk1, walFS, nil, sim.PowerLossDropAll)
			}

			eng2, _ := openEng()
			defer func() { _ = eng2.Close() }()

			// Verify Scenario 1: C and its step survive, and K maps to C (not D).
			if ex, err := eng2.Exists(ctx, idC); err != nil || !ex {
				t.Fatalf("after crash: Exists(C) = (%v, %v), want (true, nil) — replay dropped C!", ex, err)
			}
			stepsC, err := eng2.LoadSteps(ctx, idC)
			if err != nil {
				t.Fatalf("LoadSteps(C): %v", err)
			}
			if string(stepsC["s1"]) != string(stepPayload) {
				t.Fatalf("LoadSteps(C)[s1] = %q, want %q", string(stepsC["s1"]), string(stepPayload))
			}
			ieK, err := eng2.LookupIdempotency(ctx, idC, keyK)
			if err != nil || ieK == nil || ieK.IsTombstone || ieK.RunID != idC.RunID {
				t.Fatalf("after crash: LookupIdempotency(K) = (%+v, %v), want {RunID:%s IsTombstone:false}", ieK, err, idC.RunID)
			}
			if ex, err := eng2.Exists(ctx, idD); err != nil || !ex {
				t.Fatalf("after crash: Exists(D) = (%v, %v), want (true, nil)", ex, err)
			}

			// Verify Scenario 2: K1 -> D2 (preserved!), K2 -> C2 (not stolen by D2!), C2 + step survive.
			if ex, err := eng2.Exists(ctx, idC2); err != nil || !ex {
				t.Fatalf("after crash: Exists(C2) = (%v, %v), want (true, nil)", ex, err)
			}
			stepsC2, err := eng2.LoadSteps(ctx, idC2)
			if err != nil || string(stepsC2["s2"]) != `{"ok":"c2-step"}` {
				t.Fatalf("after crash: LoadSteps(C2) = (%v, %v), want s2", stepsC2, err)
			}
			ieK1, err := eng2.LookupIdempotency(ctx, idD2, keyK1)
			if err != nil || ieK1 == nil || ieK1.IsTombstone || ieK1.RunID != idD2.RunID {
				t.Fatalf("after crash: LookupIdempotency(K1) = (%+v, %v), want {RunID:%s IsTombstone:false}", ieK1, err, idD2.RunID)
			}
			ieK2, err := eng2.LookupIdempotency(ctx, idC2, keyK2)
			if err != nil || ieK2 == nil || ieK2.IsTombstone || ieK2.RunID != idC2.RunID {
				t.Fatalf("after crash: LookupIdempotency(K2) = (%+v, %v), want {RunID:%s IsTombstone:false}", ieK2, err, idC2.RunID)
			}
		})
	}
}

// TestTieredRandomizedCrashDifferential_MigrateCreateDeleteColdAndWALOnly runs
// 50 randomized seeds in BOTH Cold+WAL and WAL-only modes (100 total runs) over
// a small colliding pool of RunIDs and Idempotency keys, comparing live pre-crash
// state against hardCrash-recovered state across every run, step, and key
// (live vs tombstone vs nil, exact RunID).
func TestTieredRandomizedCrashDifferential_MigrateCreateDeleteColdAndWALOnly(t *testing.T) {
	type runSnap struct {
		exists bool
		idem   string
		fnVer  int
		steps  map[string]string
	}
	type idemSnap struct {
		present     bool
		runID       ulid.ULID
		isTombstone bool
	}

	const numSeeds = 50
	keys := []string{"", "k1", "k2", "k3"}

	type modeSpec struct {
		name      string
		withCold  bool
		withSpill bool
	}
	modes := []modeSpec{
		{name: "wal_only", withCold: false, withSpill: false},
		{name: "cold_and_wal", withCold: true, withSpill: false},
		{name: "cold_wal_and_auxspill", withCold: true, withSpill: true},
	}

	for _, ms := range modes {
		mode := ms.name
		withCold := ms.withCold
		withSpill := ms.withSpill
		t.Run(mode, func(t *testing.T) {
			for seed := uint64(1); seed <= numSeeds; seed++ {
				ctx := context.Background()
				clock := sim.NewSimClock(time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC))
				rng := sim.NewRand(98000 + seed)
				walFS, coldFS := newTieredSimFS(rng)
				var spillFS *sim.SimFS
				if withSpill {
					spillFS = sim.NewSimFS(rng)
				}
				acct := uuid.New()
				env := uuid.New()
				fn := uuid.New()

				openEng := func() (*Engine, *processClock) {
					pClk := newProcessClock(clock)
					opts := []Option{
						WithClock(pClk),
						WithArenaBytes(16 << 20),
						WithMaxRuns(512),
						WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
						WithWALDelay(0),
					}
					if withCold {
						opts = append(opts, WithColdStore(coldFS, cold.WithSyncIO(true)))
					}
					if withSpill {
						opts = append(opts, WithAuxSpillStore(spillFS), WithAuxSpillAge(0))
					}
					eng, err := New(opts...)
					if err != nil {
						t.Fatalf("mode=%s seed=%d New: %v", mode, seed, err)
					}
					return eng, pClk
				}

				runPool := make([]statev2.ID, 4)
				for i := range runPool {
					runPool[i] = statev2.ID{
						RunID:      rng.NewULID(uint64(clock.NowMS()) + uint64(i)),
						FunctionID: fn,
						Tenant:     statev2.Tenant{AccountID: acct, EnvID: env},
					}
				}

				eng, pClk := openEng()
				var history []string
				stepSeq := 0
				for op := 0; op < 60; op++ {
					clock.Advance(10 * time.Millisecond)
					rIdx := rng.IntN(len(runPool))
					id := runPool[rIdx]
					k := keys[rng.IntN(len(keys))]
					roll := rng.IntN(100)

					switch {
					case roll < 26:
						// Create
						_, err := eng.Create(ctx, statev2.CreateState{
							Metadata: statev2.Metadata{
								ID:     id,
								Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: op + 1, Idempotency: k}),
							},
							Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"op":%d}`, op))},
						})
						history = append(history, fmt.Sprintf("op=%d Create(r%d,%q)=%v", op, rIdx, k, err))
					case roll < 52:
						// Migrate
						err := eng.Migrate(ctx, statev2.MigrateState{
							Metadata: statev2.Metadata{
								ID:     id,
								Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: op + 1, Idempotency: k}),
							},
							Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"mig":%d}`, op))},
						})
						if err != nil {
							t.Fatalf("mode=%s seed=%d op=%d Migrate: %v", mode, seed, op, err)
						}
						history = append(history, fmt.Sprintf("op=%d Migrate(r%d,%q)", op, rIdx, k))
					case roll < 68:
						// SaveStep
						stepSeq++
						sID := fmt.Sprintf("s%d", stepSeq)
						_, err := eng.SaveStep(ctx, id, sID, []byte(fmt.Sprintf(`{"v":%d}`, stepSeq)))
						history = append(history, fmt.Sprintf("op=%d SaveStep(r%d,%s)=%v", op, rIdx, sID, err))
					case roll < 82:
						// Delete
						err := eng.Delete(ctx, id)
						if err != nil {
							t.Fatalf("mode=%s seed=%d op=%d Delete: %v", mode, seed, op, err)
						}
						history = append(history, fmt.Sprintf("op=%d Delete(r%d)", op, rIdx))
					case roll < 92 && withCold:
						// FlushRun
						err := eng.FlushRun(id.RunID)
						if err != nil && !statev2.IsRunNotFound(err) {
							t.Fatalf("mode=%s seed=%d op=%d FlushRun: %v", mode, seed, op, err)
						}
						history = append(history, fmt.Sprintf("op=%d FlushRun(r%d)=%v", op, rIdx, err))
					case roll < 96 && withCold:
						// FlushTombstones
						if err := eng.FlushTombstones(); err != nil {
							t.Fatalf("mode=%s seed=%d op=%d FlushTombstones: %v", mode, seed, op, err)
						}
						history = append(history, fmt.Sprintf("op=%d FlushTombstones", op))
					case roll < 98 && withSpill:
						// SpillAux
						if _, _, err := eng.SpillAux(); err != nil {
							t.Fatalf("mode=%s seed=%d op=%d SpillAux: %v", mode, seed, op, err)
						}
						history = append(history, fmt.Sprintf("op=%d SpillAux", op))
					default:
						// ReclaimWAL
						if _, err := eng.ReclaimWAL(0); err != nil {
							t.Fatalf("mode=%s seed=%d op=%d ReclaimWAL: %v", mode, seed, op, err)
						}
						history = append(history, fmt.Sprintf("op=%d ReclaimWAL", op))
					}
				}

				// Snapshot exact live state before hardCrash.
				wantRuns := make([]runSnap, len(runPool))
				for i, id := range runPool {
					ex, err := eng.Exists(ctx, id)
					if err != nil {
						t.Fatalf("mode=%s seed=%d pre-crash Exists: %v", mode, seed, err)
					}
					wantRuns[i].exists = ex
					if ex {
						md, err := eng.LoadMetadata(ctx, id)
						if err != nil {
							t.Fatalf("mode=%s seed=%d pre-crash LoadMetadata: %v", mode, seed, err)
						}
						wantRuns[i].idem = md.Config.Idempotency
						wantRuns[i].fnVer = md.Config.FunctionVersion
						steps, err := eng.LoadSteps(ctx, id)
						if err != nil {
							t.Fatalf("mode=%s seed=%d pre-crash LoadSteps: %v", mode, seed, err)
						}
						wantRuns[i].steps = make(map[string]string, len(steps))
						for sk, sv := range steps {
							wantRuns[i].steps[sk] = string(sv)
						}
					}
				}
				wantIdems := make(map[string]idemSnap, len(keys))
				for _, k := range keys {
					if k == "" {
						continue
					}
					ie, err := eng.LookupIdempotency(ctx, runPool[0], k)
					if err != nil {
						t.Fatalf("mode=%s seed=%d pre-crash LookupIdempotency(%q): %v", mode, seed, k, err)
					}
					if ie != nil {
						wantIdems[k] = idemSnap{present: true, runID: ie.RunID, isTombstone: ie.IsTombstone}
					}
				}

				if withCold {
					hardCrash(t, eng, pClk, walFS, coldFS, sim.PowerLossDropAll)
				} else {
					hardCrash(t, eng, pClk, walFS, nil, sim.PowerLossDropAll)
				}
				if withSpill {
					spillFS.Crash(sim.PowerLossDropAll)
				}

				eng2, _ := openEng()
				for i, id := range runPool {
					ex, err := eng2.Exists(ctx, id)
					if err != nil {
						_ = eng2.Close()
						t.Fatalf("mode=%s seed=%d post-crash Exists(r%d): %v", mode, seed, i, err)
					}
					if ex != wantRuns[i].exists {
						_ = eng2.Close()
						t.Fatalf("mode=%s seed=%d r%d Exists=%v, want %v\nhistory:\n%s",
							mode, seed, i, ex, wantRuns[i].exists, strings.Join(history, "\n"))
					}
					if ex {
						md, err := eng2.LoadMetadata(ctx, id)
						if err != nil {
							_ = eng2.Close()
							t.Fatalf("mode=%s seed=%d post-crash LoadMetadata(r%d): %v", mode, seed, i, err)
						}
						if md.Config.Idempotency != wantRuns[i].idem || md.Config.FunctionVersion != wantRuns[i].fnVer {
							_ = eng2.Close()
							t.Fatalf("mode=%s seed=%d r%d meta=(idem=%q,ver=%d), want (idem=%q,ver=%d)\nhistory:\n%s",
								mode, seed, i, md.Config.Idempotency, md.Config.FunctionVersion,
								wantRuns[i].idem, wantRuns[i].fnVer, strings.Join(history, "\n"))
						}
						steps, err := eng2.LoadSteps(ctx, id)
						if err != nil {
							_ = eng2.Close()
							t.Fatalf("mode=%s seed=%d post-crash LoadSteps(r%d): %v", mode, seed, i, err)
						}
						if len(steps) != len(wantRuns[i].steps) {
							_ = eng2.Close()
							t.Fatalf("mode=%s seed=%d r%d step count=%d, want %d\nhistory:\n%s",
								mode, seed, i, len(steps), len(wantRuns[i].steps), strings.Join(history, "\n"))
						}
						for sk, wv := range wantRuns[i].steps {
							if string(steps[sk]) != wv {
								_ = eng2.Close()
								t.Fatalf("mode=%s seed=%d r%d step[%s]=%q, want %q", mode, seed, i, sk, string(steps[sk]), wv)
							}
						}
					}
				}
				for _, k := range keys {
					if k == "" {
						continue
					}
					ie, err := eng2.LookupIdempotency(ctx, runPool[0], k)
					if err != nil {
						_ = eng2.Close()
						t.Fatalf("mode=%s seed=%d post-crash LookupIdempotency(%q): %v", mode, seed, k, err)
					}
					var got idemSnap
					if ie != nil {
						got = idemSnap{present: true, runID: ie.RunID, isTombstone: ie.IsTombstone}
					}
					if got != wantIdems[k] {
						_ = eng2.Close()
						t.Fatalf("mode=%s seed=%d key=%q post-crash idem=%+v, want %+v\nhistory:\n%s",
							mode, seed, k, got, wantIdems[k], strings.Join(history, "\n"))
					}
				}
				_ = eng2.Close()
			}
		})
	}
}

// TestTieredHardCrash_TwalPositiveTombstoneNeverPersistsBeforeWAL verifies Bug 2:
// with T_wal > 0, concurrent FlushTombstones() and SealActiveColdBlock() must
// NEVER persist a cold tombstone queued by Migrate or Delete before that op's
// WAL record is durable on disk.
func TestTieredHardCrash_TwalPositiveTombstoneNeverPersistsBeforeWAL(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9702)
	walFS, coldFS := newTieredSimFS(rng)
	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()

	openEng := func(walDelay time.Duration) (*Engine, *processClock) {
		pClk := newProcessClock(clock)
		eng, err := New(
			WithClock(pClk),
			WithArenaBytes(16<<20),
			WithMaxRuns(1024),
			WithWALStore(walFS, wal.WithSegmentBytes(64<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithWALDelay(walDelay),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng, pClk
	}

	eng1, pClk1 := openEng(0)

	idA := statev2.ID{RunID: rng.NewULID(uint64(clock.NowMS())), FunctionID: fn, Tenant: statev2.Tenant{AccountID: acct, EnvID: env}}
	idB := statev2.ID{RunID: rng.NewULID(uint64(clock.NowMS() + 1)), FunctionID: fn, Tenant: statev2.Tenant{AccountID: acct, EnvID: env}}

	for _, pair := range []struct {
		id  statev2.ID
		key string
	}{
		{idA, "twal-run-A"},
		{idB, "twal-run-B"},
	} {
		if _, err := eng1.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     pair.id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: pair.key}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"durable"}`)},
		}); err != nil {
			t.Fatalf("Create %s: %v", pair.key, err)
		}
		if _, err := eng1.SaveStep(ctx, pair.id, "s1", []byte(`{"durable":true}`)); err != nil {
			t.Fatalf("SaveStep %s: %v", pair.key, err)
		}
		if err := eng1.FlushRun(pair.id.RunID); err != nil {
			t.Fatalf("FlushRun %s: %v", pair.key, err)
		}
	}
	if err := eng1.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}

	// Switch to large T_wal (10s): subsequent Migrate/Delete will stage WAL records
	// with LSN > DurableLSN() and wait for WAL sync, while any cold tombstone queued
	// with LSN > DurableLSN() MUST NOT be persisted by FlushTombstones or SealActiveColdBlock.
	eng1.SetWALDelay(10 * time.Second)

	// Directly verify cold tombstone LSN fence: queue tombstones tagged with
	// LSN = DurableLSN()+1 and LSN = DurableLSN()+2 (exact state produced when a
	// concurrent T_wal>0 Delete/Migrate stages WAL and queues into cold before WAL
	// sync completes), then invoke both FlushTombstones() and SealActiveColdBlock()
	// WITHOUT advancing T_wal (passing DurableLSN() as the fence).
	durableBefore := eng1.wal.DurableLSN()
	entA, okA := eng1.index.Lookup(idA.RunID)
	entB, okB := eng1.index.Lookup(idB.RunID)
	if !okA || !okB || entA.ColdLoc == 0 || entB.ColdLoc == 0 {
		t.Fatalf("expected both runs to be TierCold with valid ColdLoc")
	}
	if _, _, err := eng1.cold.DeleteRunWithLSN(idA.RunID, entA.Generation, cold.ColdLoc(entA.ColdLoc), durableBefore+100); err != nil {
		t.Fatalf("DeleteRunWithLSN A: %v", err)
	}
	if _, _, err := eng1.cold.DeleteRunWithLSN(idB.RunID, entB.Generation+1, cold.ColdLoc(entB.ColdLoc), durableBefore+101); err != nil {
		t.Fatalf("DeleteRunWithLSN B: %v", err)
	}

	// Even when FlushTombstones() and SealActiveColdBlock() run right now,
	// durableLSN == durableBefore < durableBefore+100, so NEITHER tombstone may
	// hit cold disk!
	if err := eng1.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if got := eng1.cold.PendingTombstones(); got != 2 {
		t.Fatalf("PendingTombstones after FlushTombstones(fence=%d) = %d, want 2", durableBefore, got)
	}
	if err := eng1.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	if got := eng1.cold.PendingTombstones(); got != 2 {
		t.Fatalf("PendingTombstones after SealActiveColdBlock(fence=%d) = %d, want 2", durableBefore, got)
	}

	// Also race a live T_wal>0 Delete(idB) + Migrate(idA) goroutines with
	// FlushTombstones/SealActiveColdBlock before hardCrash.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = eng1.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     idA,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "twal-run-A-mig"}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"unsynced-mig"}`)},
		})
	}()
	go func() {
		defer wg.Done()
		_ = eng1.Delete(ctx, idB)
	}()
	time.Sleep(5 * time.Millisecond)

	// Hard crash BEFORE T_wal (10s) fires!
	hardCrash(t, eng1, pClk1, walFS, coldFS, sim.PowerLossDropAll)

	// Reopen: BOTH A and B must still be 100% live and intact on cold disk!
	eng2, _ := openEng(0)
	defer func() { _ = eng2.Close() }()

	for _, pair := range []struct {
		id   statev2.ID
		name string
	}{
		{idA, "A"},
		{idB, "B"},
	} {
		if ex, err := eng2.Exists(ctx, pair.id); err != nil || !ex {
			t.Fatalf("after pre-WAL hardCrash: Exists(%s) = (%v, %v), want (true, nil) — cold tombstone beat WAL!", pair.name, ex, err)
		}
		steps, err := eng2.LoadSteps(ctx, pair.id)
		if err != nil || string(steps["s1"]) != `{"durable":true}` {
			t.Fatalf("after pre-WAL hardCrash: LoadSteps(%s) = (%v, %v), want durable s1", pair.name, steps, err)
		}
	}
}

// TestTieredConcurrentClaimReleaseDuringSpillNoStuckClaims verifies Bug 3 under
// real concurrency: 400 concurrent ClaimFinalization + Release cycles racing
// with SpillAux() and ReclaimWAL(0) must leave 0 of 400 claims stuck — every
// released claim must be immediately re-claimable both live and after hardCrash.
func TestTieredConcurrentClaimReleaseDuringSpillNoStuckClaims(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9703)
	walFS, coldFS := newTieredSimFS(rng)
	spillFS := sim.NewSimFS(rng)
	acct := uuid.New()
	env := uuid.New()
	fn := uuid.New()

	openEng := func() (*Engine, *processClock) {
		pClk := newProcessClock(clock)
		eng, err := New(
			WithClock(pClk),
			WithArenaBytes(16<<20),
			WithMaxRuns(1024),
			WithWALStore(walFS, wal.WithSegmentBytes(16<<10)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithAuxSpillStore(spillFS),
			WithAuxSpillAge(0), // make every live claim immediately spill-eligible!
			WithWALDelay(0),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return eng, pClk
	}

	eng, pClk := openEng()

	const totalClaims = 400
	const workers = 16
	mds := make([]statev2.Metadata, totalClaims)
	for i := 0; i < totalClaims; i++ {
		mds[i] = statev2.Metadata{
			ID: statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS()) + uint64(i)),
				FunctionID: fn,
				Tenant:     statev2.Tenant{AccountID: acct, EnvID: env},
			},
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 1,
				Idempotency:     fmt.Sprintf("race-claim-%03d", i),
			}),
		}
	}

	stopSpill := make(chan struct{})
	var spillWG sync.WaitGroup
	spillWG.Add(2)
	go func() {
		defer spillWG.Done()
		for {
			select {
			case <-stopSpill:
				return
			default:
				_, _, _ = eng.SpillAux()
			}
		}
	}()
	go func() {
		defer spillWG.Done()
		for {
			select {
			case <-stopSpill:
				return
			default:
				_, _ = eng.ReclaimWAL(0)
			}
		}
	}()

	var errMu sync.Mutex
	var firstErr error
	recordErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}

	var wg sync.WaitGroup
	perWorker := totalClaims / workers
	for w := 0; w < workers; w++ {
		start := w * perWorker
		end := start + perWorker
		if w == workers-1 {
			end = totalClaims
		}
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				cl, err := eng.ClaimFinalization(ctx, mds[i])
				if err != nil {
					recordErr(fmt.Errorf("claim %d: %w", i, err))
					return
				}
				if !cl.Claimed() {
					recordErr(fmt.Errorf("claim %d: Claimed()=false on fresh key", i))
					return
				}
				if err := cl.Release(ctx); err != nil {
					recordErr(fmt.Errorf("release %d: %w", i, err))
					return
				}
			}
		}(start, end)
	}
	wg.Wait()
	close(stopSpill)
	spillWG.Wait()

	if firstErr != nil {
		t.Fatalf("concurrent claim/release error: %v", firstErr)
	}

	// Verify 0 of 400 released claims remain stuck LIVE!
	stuckLive := 0
	for i := 0; i < totalClaims; i++ {
		cl, err := eng.ClaimFinalization(ctx, mds[i])
		if err != nil {
			t.Fatalf("post-race ClaimFinalization(%d): %v", i, err)
		}
		if !cl.Claimed() {
			stuckLive++
			continue
		}
		if err := cl.Release(ctx); err != nil {
			t.Fatalf("post-race Release(%d): %v", i, err)
		}
	}
	if stuckLive > 0 {
		t.Fatalf("%d of %d released claims remained stuck live after concurrent spill!", stuckLive, totalClaims)
	}

	// Hard crash and verify 0 of 400 claims are stuck after recovery!
	hardCrash(t, eng, pClk, walFS, coldFS, sim.PowerLossDropAll)
	spillFS.Crash(sim.PowerLossDropAll)

	eng2, _ := openEng()
	defer func() { _ = eng2.Close() }()

	stuckAfterCrash := 0
	for i := 0; i < totalClaims; i++ {
		cl, err := eng2.ClaimFinalization(ctx, mds[i])
		if err != nil {
			t.Fatalf("post-crash ClaimFinalization(%d): %v", i, err)
		}
		if !cl.Claimed() {
			stuckAfterCrash++
			continue
		}
		if err := cl.Release(ctx); err != nil {
			t.Fatalf("post-crash Release(%d): %v", i, err)
		}
	}
	if stuckAfterCrash > 0 {
		t.Fatalf("%d of %d released claims remained stuck after hardCrash + reopen!", stuckAfterCrash, totalClaims)
	}
}
