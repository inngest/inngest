package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
)

func TestEngineLargeRunAndSpannedStepConservation(t *testing.T) {
	clock := sim.NewSimClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(404)
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(64<<20),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}

	// Large Metadata.Config.Context (> 6 KB, spills out of HeadChunk inline area)
	// and all optional Config fields populated.
	batchID := rng.NewULID(uint64(clock.NowMS()))
	origRunID := rng.NewULID(uint64(clock.NowMS()))
	replayID := rng.NewUUID()
	prio := int64(42)
	bigCtxVal := string(bytes.Repeat([]byte("c"), 6000))
	cfg := statev2.InitConfig(&statev2.Config{
		FunctionVersion: 7,
		SpanID:          "0123456789abcdef",
		BatchID:         &batchID,
		ScheduledAt:     clock.Now(),
		EventIDs:        []ulid.ULID{rng.NewULID(uint64(clock.NowMS()))},
		RequestVersion:  2,
		Idempotency:     "large-run-idem",
		ReplayID:        &replayID,
		OriginalRunID:   &origRunID,
		PriorityFactor:  &prio,
		CustomConcurrencyKeys: []statev2.CustomConcurrency{
			{Key: "ck1", Hash: "h1", Limit: 5},
		},
		Semaphores: []constraintapi.Semaphore{
			{ID: "sem1", Weight: 2},
		},
		Context: map[string]any{"blob": bigCtxVal},
	})

	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{ID: id, Config: *cfg},
		Events:   []json.RawMessage{json.RawMessage(`{"name":"big/event","payload":"hello"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Append 160 steps of 40 KB each (~6.4 MB across multiple step chunks & StepDir resize).
	stepPayload := make([]byte, 40*1024)
	stepPayload[0], stepPayload[len(stepPayload)-1] = '"', '"'
	for i := 1; i < len(stepPayload)-1; i++ {
		stepPayload[i] = 'a' + byte(i%26)
	}
	for i := 0; i < 160; i++ {
		sid := fmt.Sprintf("step-%03d", i)
		p := append([]byte(nil), stepPayload...)
		p[1] = '0' + byte(i%10)
		if _, err := eng.SaveStep(ctx, id, sid, p, 0, ""); err != nil {
			t.Fatalf("SaveStep %s: %v", sid, err)
		}
	}

	// Append a single 5 MiB step (> 4 MB SlabSize -> spans 2 x 4 MB chunks).
	jumboStep := bytes.Repeat([]byte("J"), 5*1024*1024)
	jumboStep[0], jumboStep[len(jumboStep)-1] = '"', '"'
	if _, err := eng.SaveStep(ctx, id, "jumbo-5m", jumboStep, 0, ""); err != nil {
		t.Fatalf("SaveStep jumbo-5m: %v", err)
	}

	// Save a 3 MiB defer with Meta.
	bigDefer := bytes.Repeat([]byte("D"), 3*1024*1024)
	bigDefer[0], bigDefer[len(bigDefer)-1] = '"', '"'
	if err := testSaveDefer(ctx, eng, id, statev2.Defer{
		FnSlug:         "app-fn",
		HashedID:       "def-3m",
		ScheduleStatus: enums.DeferStatusAfterRun,
		Input:          bigDefer,
		Meta:           json.RawMessage(`{"layer":"s1"}`),
	}); err != nil {
		t.Fatalf("SaveDefer 3MiB: %v", err)
	}

	// Verify Metadata roundtrip including spilled Context and optional fields.
	md, err := eng.LoadMetadata(ctx, id)
	if err != nil {
		t.Fatalf("LoadMetadata: %v", err)
	}
	if md.Metrics.StepCount != 161 || len(md.Stack) != 161 {
		t.Fatalf("StepCount=%d len(Stack)=%d, want 161", md.Metrics.StepCount, len(md.Stack))
	}
	if md.Config.SpanID != "0123456789abcdef" || md.Config.BatchID == nil || *md.Config.BatchID != batchID ||
		md.Config.PriorityFactor == nil || *md.Config.PriorityFactor != 42 ||
		md.Config.Context["blob"] != bigCtxVal || len(md.Config.Semaphores) != 1 {
		t.Fatalf("Config optional fields did not round-trip cleanly: %+v", md.Config)
	}

	// Verify point lookup on jumbo step + normal step.
	byID, err := eng.LoadStepsWithIDs(ctx, id, []string{"step-000", "step-159", "jumbo-5m"})
	if err != nil {
		t.Fatalf("LoadStepsWithIDs: %v", err)
	}
	if len(byID) != 3 || !bytes.Equal(byID["jumbo-5m"], jumboStep) {
		t.Fatalf("LoadStepsWithIDs mismatch: count=%d jumboLen=%d", len(byID), len(byID["jumbo-5m"]))
	}

	// Verify full LoadSteps includes all 161 steps with intact payloads.
	allSteps, err := eng.LoadSteps(ctx, id)
	if err != nil {
		t.Fatalf("LoadSteps: %v", err)
	}
	if len(allSteps) != 161 || !bytes.Equal(allSteps["jumbo-5m"], jumboStep) {
		t.Fatalf("LoadSteps mismatch: len=%d", len(allSteps))
	}

	// Verify Defer read & Abort frees the 3 MiB chunk immediately.
	defs, err := testLoadDefers(ctx, eng, id)
	if err != nil || !bytes.Equal(defs["def-3m"].Input, bigDefer) {
		t.Fatalf("LoadDefers 3MiB mismatch: err=%v len=%d", err, len(defs["def-3m"].Input))
	}
	chunksBeforeAbort := eng.ResourceStats().AllocatedHotChunks
	if err := testSetDeferStatus(ctx, eng, id, "def-3m", enums.DeferStatusAborted); err != nil {
		t.Fatalf("SetDeferStatus Aborted: %v", err)
	}
	if eng.ResourceStats().AllocatedHotChunks >= chunksBeforeAbort {
		t.Fatalf("Aborting 3MiB defer did not reclaim its slab chunk immediately")
	}

	// Delete must reclaim 100% of chunks (0 leaked chunks).
	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation after large run delete: %v", err)
	}
}

func TestEnginePhantomIdempotencyRecoveryAndCRCDetection(t *testing.T) {
	clock := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(555)
	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	acct := rng.NewUUID()
	fn := rng.NewUUID()
	env := rng.NewUUID()
	app := rng.NewUUID()

	phantomRunID := rng.NewULID(uint64(clock.NowMS()))
	eng.idem.seedClaim(acct, "phantom-k", phantomRunID, clock.NowMS())

	// Create with a different RunID and the same idempotency key must recover
	// by creating under phantomRunID and succeeding.
	callerID := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: fn,
		Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
	}
	st, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: callerID,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 1,
				Idempotency:     "phantom-k",
			}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"evt"}`)},
	})
	if err != nil {
		t.Fatalf("Create phantom recovery err = %v, want nil", err)
	}
	if st.Metadata.ID.RunID != phantomRunID {
		t.Fatalf("recovered RunID = %v, want %v", st.Metadata.ID.RunID, phantomRunID)
	}

	// Verify CRC32C detects bit-rot in BOTH an inline step frame (HeadChunk)
	// and an external promoted step chunk.
	recoveredID := st.Metadata.ID
	if _, err := eng.SaveStep(ctx, recoveredID, "crc-step", []byte(`{"v":123}`), 0, ""); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}
	ent, ok := eng.IndexLookup(phantomRunID)
	if !ok {
		t.Fatalf("IndexLookup missing")
	}
	headChunk, _ := eng.alloc.Slice(SlabHandle(ent.HotHandle))
	hdr, _ := decodeHotRunHeader(headChunk)
	if hdr.StepHeadHandle != InvalidHandle || hdr.InlineStepsLen == 0 {
		t.Fatalf("expected single small step to be packed inline inside HeadChunk")
	}
	// Flip 1 bit inside the inline step payload.
	inlinePayloadByte := hdr.inlineStepsStart() + 2 + len("crc-step") + 4
	headChunk[inlinePayloadByte] ^= 0x01
	if _, err := eng.LoadStepsWithIDs(ctx, recoveredID, []string{"crc-step"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadStepsWithIDs after inline bit-flip err = %v, want ErrCorruptFrame", err)
	}
	// Restore inline bit and promote to external chunks via a >4 KB step.
	headChunk[inlinePayloadByte] ^= 0x01
	bigStep := bytes.Repeat([]byte("e"), 5000)
	bigStep[0], bigStep[len(bigStep)-1] = '"', '"'
	if _, err := eng.SaveStep(ctx, recoveredID, "crc-ext", bigStep, 0, ""); err != nil {
		t.Fatalf("SaveStep external: %v", err)
	}
	hdr, _ = decodeHotRunHeader(headChunk)
	if hdr.StepHeadHandle == InvalidHandle {
		t.Fatalf("expected >4KB step to promote to external StepHeadHandle")
	}
	stepChunk, _ := eng.alloc.Slice(hdr.StepHeadHandle)
	// Flip 1 bit inside the promoted external step payload.
	stepChunk[chunkHeaderSize+2+len("crc-step")+4] ^= 0x01
	if _, err := eng.LoadStepsWithIDs(ctx, recoveredID, []string{"crc-step"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadStepsWithIDs after external bit-flip err = %v, want ErrCorruptFrame", err)
	}

	if err := eng.Delete(ctx, recoveredID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

func TestEngineConcurrentStressRace(t *testing.T) {
	clock := sim.NewRealClock()
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(64<<20),
		WithMaxRuns(8192),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	const (
		numWorkers = 16
		runsPerW   = 40
	)
	ctx := context.Background()
	var (
		wg      sync.WaitGroup
		errCh   = make(chan error, numWorkers)
		rootRng = sim.NewRand(2026)
	)

	// Pre-create a few shared runs to contend heavily on the same sprig/run.
	sharedIDs := make([]statev2.ID, 4)
	for i := range sharedIDs {
		sharedIDs[i] = statev2.ID{
			RunID:      rootRng.NewULID(uint64(clock.NowMS())),
			FunctionID: rootRng.NewUUID(),
			Tenant: statev2.Tenant{
				AppID:     rootRng.NewUUID(),
				EnvID:     rootRng.NewUUID(),
				AccountID: rootRng.NewUUID(),
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     sharedIDs[i],
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, RequestVersion: -1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"shared"}`)},
		}); err != nil {
			t.Fatalf("Create shared %d: %v", i, err)
		}
	}

	for w := 0; w < numWorkers; w++ {
		w := w
		wrng := rootRng.Derive(fmt.Sprintf("w-%d", w))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < runsPerW; r++ {
				id := statev2.ID{
					RunID:      wrng.NewULID(uint64(clock.NowMS())),
					FunctionID: wrng.NewUUID(),
					Tenant: statev2.Tenant{
						AppID:     wrng.NewUUID(),
						EnvID:     wrng.NewUUID(),
						AccountID: wrng.NewUUID(),
					},
				}
				cs := statev2.CreateState{
					Metadata: statev2.Metadata{
						ID: id,
						Config: *statev2.InitConfig(&statev2.Config{
							FunctionVersion: 1,
							RequestVersion:  -1,
							Idempotency:     fmt.Sprintf("w%d-r%d", w, r),
						}),
					},
					Events: []json.RawMessage{json.RawMessage(`{"name":"worker/evt"}`)},
				}
				if _, err := testCreate(ctx, eng, cs); err != nil {
					errCh <- fmt.Errorf("Create: %w", err)
					return
				}
				_ = eng.SavePending(ctx, id, []string{"s0", "s1", "s2"})
				for s := 0; s < 5; s++ {
					sid := fmt.Sprintf("s%d", s)
					if _, err := eng.SaveStep(ctx, id, sid, []byte(fmt.Sprintf(`{"w":%d,"s":%d}`, w, s)), 0, ""); err != nil {
						errCh <- fmt.Errorf("SaveStep: %w", err)
						return
					}
				}
				if err := eng.UpdateMetadata(ctx, id, statev2.MutableConfig{
					StartedAt:      clock.Now(),
					RequestVersion: 2,
					HasAI:          r%2 == 0,
					ForceStepPlan:  r%3 == 0,
				}); err != nil {
					errCh <- fmt.Errorf("UpdateMetadata: %w", err)
					return
				}
				if _, err := eng.LoadState(ctx, id); err != nil {
					errCh <- fmt.Errorf("LoadState: %w", err)
					return
				}
				if got, err := eng.LoadStepsWithIDs(ctx, id, []string{"s0", "s4"}); err != nil || len(got) != 2 {
					errCh <- fmt.Errorf("LoadStepsWithIDs: len=%d err=%v", len(got), err)
					return
				}
				// Also hit a shared run concurrently (may race with other writers/readers).
				sh := sharedIDs[(w+r)%len(sharedIDs)]
				_, _ = eng.SaveStep(ctx, sh, fmt.Sprintf("sh-%d-%d", w, r), []byte(`{"ok":1}`), 0, "")
				_, _ = eng.LoadState(ctx, sh)
				_ = eng.UpdateMetadata(ctx, sh, statev2.MutableConfig{RequestVersion: 2, HasAI: true})

				claim, err := testClaim(ctx, eng, statev2.Metadata{ID: id})
				if err != nil {
					errCh <- fmt.Errorf("ClaimFinalization: %w", err)
					return
				}
				_ = claim.Release(ctx)

				if err := eng.Delete(ctx, id); err != nil {
					errCh <- fmt.Errorf("Delete: %w", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	for _, sh := range sharedIDs {
		if err := eng.Delete(ctx, sh); err != nil {
			t.Fatalf("Delete shared: %v", err)
		}
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation after concurrent stress: %v", err)
	}
}

func TestEngineConcurrentCloseLifecycleSafety(t *testing.T) {
	for iter := 0; iter < 15; iter++ {
		var (
			reclaimMu sync.Mutex
			releases  []func()
		)
		eng, err := New(
			WithClock(sim.NewRealClock()),
			WithArenaBytes(16<<20),
			WithMaxRuns(1024),
			WithPoisonOnFree(true),
			WithReclaimHook(func(_ ulid.ULID, _ uint32, release func()) {
				reclaimMu.Lock()
				releases = append(releases, release)
				reclaimMu.Unlock()
			}),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		ctx := context.Background()
		rootRng := sim.NewRand(uint64(7000 + iter))
		sharedID := statev2.ID{
			RunID:      rootRng.NewULID(uint64(time.Now().UnixMilli())),
			FunctionID: rootRng.NewUUID(),
			Tenant: statev2.Tenant{
				AppID:     rootRng.NewUUID(),
				EnvID:     rootRng.NewUUID(),
				AccountID: rootRng.NewUUID(),
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     sharedID,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, RequestVersion: -1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"close/shared"}`)},
		}); err != nil {
			t.Fatalf("Create shared: %v", err)
		}

		const workers = 12
		var (
			start = make(chan struct{})
			wg    sync.WaitGroup
		)
		for w := 0; w < workers; w++ {
			wrng := rootRng.Derive(fmt.Sprintf("close-w-%d", w))
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				<-start
				for i := 0; i < 60; i++ {
					id := statev2.ID{
						RunID:      wrng.NewULID(uint64(time.Now().UnixMilli())),
						FunctionID: wrng.NewUUID(),
						Tenant: statev2.Tenant{
							AppID:     wrng.NewUUID(),
							EnvID:     wrng.NewUUID(),
							AccountID: wrng.NewUUID(),
						},
					}
					_, _ = testCreate(ctx, eng, statev2.CreateState{
						Metadata: statev2.Metadata{
							ID: id,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion: 1,
								Idempotency:     fmt.Sprintf("c-%d-%d", w, i),
							}),
						},
						Events: []json.RawMessage{json.RawMessage(`{"name":"close/evt"}`)},
					})
					_, _ = eng.SaveStep(ctx, id, "s1", []byte(`{"ok":true}`), 0, "")
					_, _ = eng.LoadState(ctx, id)
					_, _ = eng.LoadState(ctx, sharedID)
					_, _ = testConsumePause(ctx, eng, state.Pause{
						Identifier: state.PauseIdentifier{
							RunID:      id.RunID,
							FunctionID: id.FunctionID,
							AccountID:  id.Tenant.AccountID,
						},
						WorkspaceID: id.Tenant.EnvID,
						DataKey:     "p1",
					}, state.ConsumePauseOpts{Data: map[string]int{"x": i}})
					_ = eng.VisitStepChunks(id.RunID, func(chunk []byte, used int) error {
						if used < chunkHeaderSize || used > len(chunk) {
							return ErrCorruptFrame
						}
						return nil
					})
					_ = eng.Delete(ctx, id)
					_, _ = eng.IndexLookup(id.RunID)
					_ = eng.ResourceStats()
				}
			}(w)
		}

		// Concurrently fire deferred release() callbacks while Close() runs.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 40; i++ {
				reclaimMu.Lock()
				var batch []func()
				if len(releases) > 0 {
					batch = releases
					releases = nil
				}
				reclaimMu.Unlock()
				for _, fn := range batch {
					fn()
				}
				time.Sleep(50 * time.Microsecond)
			}
		}()

		close(start)
		time.Sleep(time.Millisecond)
		if err := eng.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Idempotent second Close.
		if err := eng.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		wg.Wait()

		// Late release() calls after Close must also be safe no-ops.
		reclaimMu.Lock()
		for _, fn := range releases {
			fn()
		}
		reclaimMu.Unlock()

		// Post-Close calls must return ErrEngineClosed.
		if _, err := eng.LoadState(ctx, sharedID); !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("LoadState after Close err = %v, want ErrEngineClosed", err)
		}
		if _, err := eng.SaveStep(ctx, sharedID, "after-close", []byte(`{}`), 0, ""); !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("SaveStep after Close err = %v, want ErrEngineClosed", err)
		}
		if err := eng.VisitStepChunks(sharedID.RunID, func([]byte, int) error { return nil }); !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("VisitStepChunks after Close err = %v, want ErrEngineClosed", err)
		}
	}
}

func exhaustAllocator(alloc *SlabAllocator) []SlabHandle {
	var held []SlabHandle
	// Drain from largest class down to smallest class so every slab & chunk is pinned.
	for class := NumSizeClasses - 1; class >= 0; class-- {
		for {
			h, _, err := alloc.AllocClass(class)
			if err != nil {
				break
			}
			held = append(held, h)
		}
	}
	return held
}

func freeAllHandles(alloc *SlabAllocator, handles []SlabHandle) {
	for _, h := range handles {
		_ = alloc.Free(h)
	}
}

func TestEngineOOMAtomicityAndInPlacePendingCompaction(t *testing.T) {
	t.Run("StepDirGrowthOOMRollback", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(8001)
		// 3 slabs (12 MiB): 1 slab for 4KB chunks, 1 for 16KB StepDir, 1 for 64KB step payload.
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(12<<20),
			WithMaxRuns(512),
			WithPoisonOnFree(true),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		ctx := context.Background()
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: rng.NewUUID(),
			Tenant: statev2.Tenant{
				AppID:     rng.NewUUID(),
				EnvID:     rng.NewUUID(),
				AccountID: rng.NewUUID(),
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, RequestVersion: -1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"oom/stepdir"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := eng.SavePending(ctx, id, []string{"s-089", "s-090"}); err != nil {
			t.Fatalf("SavePending: %v", err)
		}

		// Save 89 steps (at 128-slot StepDir, 89*10=890 <= 896 fits; 90th triggers resize to 16KB!).
		for i := 0; i < 89; i++ {
			sid := fmt.Sprintf("s-%03d", i)
			if _, err := eng.SaveStep(ctx, id, sid, []byte(fmt.Sprintf(`{"i":%d}`, i)), 0, ""); err != nil {
				t.Fatalf("SaveStep %s: %v", sid, err)
			}
		}

		beforeMD, err := eng.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata before OOM: %v", err)
		}
		beforeChunks := eng.ResourceStats().AllocatedHotChunks

		// Case A: 100% OOM so prepareStepDirCapacity itself fails.
		held := exhaustAllocator(eng.alloc)
		if _, err := eng.SaveStep(ctx, id, "s-089", []byte(`{"i":89}`), 0, ""); !errors.Is(err, ErrOutOfMemory) {
			freeAllHandles(eng.alloc, held)
			t.Fatalf("SaveStep during StepDir OOM err = %v, want ErrOutOfMemory", err)
		}
		freeAllHandles(eng.alloc, held)
		if got := eng.ResourceStats().AllocatedHotChunks; got != beforeChunks {
			t.Fatalf("leaked chunks after Case A OOM: got %d, want %d", got, beforeChunks)
		}

		// Case B: leave EXACTLY one 16KB chunk free so prepareStepDirCapacity succeeds,
		// then appendFramedStep needs a 64KB chunk for a 20KB payload -> OOM!
		// This directly tests rolling back the newly allocated StepDir without
		// having freed the old StepDir!
		reserved16K, _, err := eng.alloc.AllocClass(1) // 16KB chunk
		if err != nil {
			t.Fatalf("AllocClass(1): %v", err)
		}
		held = exhaustAllocator(eng.alloc)
		// Free exactly the one 16KB chunk so StepDir growth succeeds, while 64KB step chunk OOMs.
		if err := eng.alloc.Free(reserved16K); err != nil {
			t.Fatalf("Free reserved16K: %v", err)
		}
		bigPayload := bytes.Repeat([]byte("z"), 20*1024)
		bigPayload[0], bigPayload[len(bigPayload)-1] = '"', '"'
		if _, err := eng.SaveStep(ctx, id, "s-089", bigPayload, 0, ""); !errors.Is(err, ErrOutOfMemory) {
			freeAllHandles(eng.alloc, held)
			t.Fatalf("SaveStep during appendFramedStep OOM after StepDir alloc err = %v, want ErrOutOfMemory", err)
		}
		freeAllHandles(eng.alloc, held)

		// Verify zero leaked chunks, zero dangling StepDir handle, and intact state!
		if got := eng.ResourceStats().AllocatedHotChunks; got != beforeChunks {
			t.Fatalf("leaked chunks after Case B OOM: got %d, want %d", got, beforeChunks)
		}
		afterMD, err := eng.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata after OOM: %v", err)
		}
		if afterMD.Metrics.StepCount != beforeMD.Metrics.StepCount || afterMD.Metrics.StateSize != beforeMD.Metrics.StateSize {
			t.Fatalf("metrics corrupted after OOM: before=%+v after=%+v", beforeMD.Metrics, afterMD.Metrics)
		}
		pend, err := eng.LoadPending(ctx, id)
		if err != nil || len(pend) != 2 {
			t.Fatalf("pending corrupted after OOM: got %v (err=%v), want 2 items", pend, err)
		}
		// All 89 existing steps must still be readable via StepDir (proves old StepDir wasn't freed!).
		byID, err := eng.LoadStepsWithIDs(ctx, id, []string{"s-000", "s-044", "s-088"})
		if err != nil || len(byID) != 3 {
			t.Fatalf("LoadStepsWithIDs after OOM = (len=%d, err=%v), want (3, nil)", len(byID), err)
		}

		// Now that arena has space again, step 89 must succeed cleanly.
		hasPend, err := eng.SaveStep(ctx, id, "s-089", bigPayload, 0, "")
		if err != nil || !hasPend {
			t.Fatalf("SaveStep retry after OOM = (%v, %v), want (true, nil)", hasPend, err)
		}
		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})

	t.Run("InPlacePendingShrinkUnderFullOOM", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(8002)
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithPoisonOnFree(true),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		ctx := context.Background()
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: rng.NewUUID(),
			Tenant: statev2.Tenant{
				AppID:     rng.NewUUID(),
				EnvID:     rng.NewUUID(),
				AccountID: rng.NewUUID(),
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"oom/pending"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		// Save 1 warm-up step so StepDir, StepHead, and StackHead chunks already exist with spare room.
		if _, err := eng.SaveStep(ctx, id, "warmup", []byte(`{"ok":1}`), 0, ""); err != nil {
			t.Fatalf("SaveStep warmup: %v", err)
		}
		if err := eng.SavePending(ctx, id, []string{"p1", "p2", "p3"}); err != nil {
			t.Fatalf("SavePending: %v", err)
		}

		// Exhaust 100% of remaining arena memory so ANY slab allocation returns ErrOutOfMemory!
		held := exhaustAllocator(eng.alloc)
		defer func() { freeAllHandles(eng.alloc, held) }()

		if _, _, err := eng.alloc.Alloc(64); !errors.Is(err, ErrOutOfMemory) {
			t.Fatalf("expected arena 100%% exhausted, got err=%v", err)
		}

		// SaveStep on p1, p2, p3 MUST succeed via in-place pending compaction without allocating!
		for i, sid := range []string{"p1", "p2", "p3"} {
			wantHasPend := i < 2
			hasPend, err := eng.SaveStep(ctx, id, sid, []byte(`{"ok":true}`), 0, "")
			if err != nil || hasPend != wantHasPend {
				t.Fatalf("SaveStep(%s) under 100%% OOM = (%v, %v), want (%v, nil)", sid, hasPend, err, wantHasPend)
			}
		}
		pend, err := eng.LoadPending(ctx, id)
		if err != nil || len(pend) != 0 {
			t.Fatalf("LoadPending after draining all = (%v, %v), want empty", pend, err)
		}

		freeAllHandles(eng.alloc, held)
		held = nil

		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})

	t.Run("InboxOOMAtomicity", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(8003)
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithPoisonOnFree(true),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		ctx := context.Background()
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: rng.NewUUID(),
			Tenant: statev2.Tenant{
				AppID:     rng.NewUUID(),
				EnvID:     rng.NewUUID(),
				AccountID: rng.NewUUID(),
			},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"oom/inbox"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}

		beforeChunks := eng.ResourceStats().AllocatedHotChunks
		held := exhaustAllocator(eng.alloc)
		if _, err := testRecordInboxWait(ctx, eng, id, statev2.InboxWait{
			ID: "w1", Inbox: "ibx-1", Batch: &statev2.InboxBatch{Drain: true},
		}); !errors.Is(err, ErrOutOfMemory) {
			freeAllHandles(eng.alloc, held)
			t.Fatalf("RecordInboxWait OOM err = %v, want ErrOutOfMemory", err)
		}
		if _, _, err := testCloseInbox(ctx, eng, id, statev2.InboxClose{
			StepID: "c1", Inbox: "ibx-1",
		}); !errors.Is(err, ErrOutOfMemory) {
			freeAllHandles(eng.alloc, held)
			t.Fatalf("CloseInbox OOM err = %v, want ErrOutOfMemory", err)
		}
		freeAllHandles(eng.alloc, held)

		if got := eng.ResourceStats().AllocatedHotChunks; got != beforeChunks {
			t.Fatalf("leaked chunks after Inbox OOM: got %d, want %d", got, beforeChunks)
		}
		md, err := eng.LoadMetadata(ctx, id)
		if err != nil || md.Metrics.StepCount != 0 {
			t.Fatalf("run mutated after Inbox OOM: md=%+v err=%v", md, err)
		}
		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})
}

func TestEngineConcurrentDeleteVsCreateNoResurrection(t *testing.T) {
	eng, err := New(
		WithClock(sim.NewRealClock()),
		WithArenaBytes(32<<20),
		WithMaxRuns(4096),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	rootRng := sim.NewRand(9001)
	acct := rootRng.NewUUID()
	env := rootRng.NewUUID()
	app := rootRng.NewUUID()
	fn := rootRng.NewUUID()

	const rounds = 150
	for r := 0; r < rounds; r++ {
		idemKey := fmt.Sprintf("race-idem-%d", r)
		origID := statev2.ID{
			RunID:      rootRng.NewULID(uint64(time.Now().UnixMilli())),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
		evtID := rootRng.NewULID(uint64(time.Now().UnixMilli()))
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: origID,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					Idempotency:     idemKey,
					EventIDs:        []ulid.ULID{evtID},
				}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"race/evt"}`)},
		}); err != nil {
			t.Fatalf("round %d Create: %v", r, err)
		}

		const creators = 6
		var (
			start = make(chan struct{})
			wg    sync.WaitGroup
			fail  atomic.Pointer[string]
		)

		// Deleter goroutine.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := eng.Delete(ctx, origID); err != nil {
				s := fmt.Sprintf("round %d Delete: %v", r, err)
				fail.CompareAndSwap(nil, &s)
			}
		}()

		// Competing Create + LookupIdempotency goroutines with the same Idempotency key.
		for c := 0; c < creators; c++ {
			crng := rootRng.Derive(fmt.Sprintf("r%d-c%d", r, c))
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				dupID := statev2.ID{
					RunID:      crng.NewULID(uint64(time.Now().UnixMilli())),
					FunctionID: fn,
					Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
				}
				st, err := testCreate(ctx, eng, statev2.CreateState{
					Metadata: statev2.Metadata{
						ID: dupID,
						Config: *statev2.InitConfig(&statev2.Config{
							FunctionVersion: 1,
							Idempotency:     idemKey,
							EventIDs:        []ulid.ULID{evtID},
						}),
					},
					Events: []json.RawMessage{json.RawMessage(`{"name":"race/dup"}`)},
				})
				switch {
				case err == nil:
					s := fmt.Sprintf("round %d RESURRECTION: Create succeeded with RunID=%v while Delete raced!", r, st.Metadata.ID.RunID)
					fail.CompareAndSwap(nil, &s)
				case errors.Is(err, statestore.ErrAlreadyExists):
					if st.Metadata.ID.RunID != origID.RunID {
						s := fmt.Sprintf("round %d ErrIdentifierExists wrong RunID=%v want %v", r, st.Metadata.ID.RunID, origID.RunID)
						fail.CompareAndSwap(nil, &s)
					}
				case errors.Is(err, statestore.ErrTombstoned):
					if st.Metadata.ID.RunID != origID.RunID {
						s := fmt.Sprintf("round %d ErrIdentifierTombstone wrong RunID=%v want %v", r, st.Metadata.ID.RunID, origID.RunID)
						fail.CompareAndSwap(nil, &s)
					}
					// Must never panic on EventID().
					_ = st.Metadata.Config.EventID()
				default:
					s := fmt.Sprintf("round %d unexpected Create err: %v", r, err)
					fail.CompareAndSwap(nil, &s)
				}
				_, _ = testLookupIdem(ctx, eng, origID, idemKey)
			}()
		}

		close(start)
		wg.Wait()

		if msg := fail.Load(); msg != nil {
			t.Fatal(*msg)
		}
		if ok, err := eng.Exists(ctx, origID); err != nil || ok {
			t.Fatalf("round %d run still exists after Delete: ok=%v err=%v", r, ok, err)
		}
		ent, err := testLookupIdem(ctx, eng, origID, idemKey)
		if err != nil || ent == nil || ent.RunID != origID.RunID || !ent.IsTombstone {
			t.Fatalf("round %d post-Delete LookupIdempotency = (%+v, %v), want tombstone for %v", r, ent, err, origID.RunID)
		}
	}

	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

func TestEngineCorruptFramingBoundsNoPanic(t *testing.T) {
	clock := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9500)
	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(false), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 1,
				Idempotency:     "corrupt-test",
			}),
		},
		Events:     []json.RawMessage{json.RawMessage(`{"name":"corrupt/evt"}`)},
		StepInputs: []state.MemoizedStep{{ID: "in-1", Data: map[string]int{"x": 1}}},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := eng.SaveStep(ctx, id, "s1", []byte(`{"v":1}`), 0, ""); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}
	if err := eng.SavePending(ctx, id, []string{"p1"}); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	if err := testSaveDefer(ctx, eng, id, statev2.Defer{
		FnSlug: "fn", HashedID: "d1", ScheduleStatus: enums.DeferStatusAfterRun, Input: json.RawMessage(`"in"`),
	}); err != nil {
		t.Fatalf("SaveDefer: %v", err)
	}
	if _, err := testRecordInboxWait(ctx, eng, id, statev2.InboxWait{ID: "w1", Inbox: "ibx"}); err != nil {
		t.Fatalf("RecordInboxWait: %v", err)
	}

	ent, ok := eng.IndexLookup(id.RunID)
	if !ok {
		t.Fatalf("IndexLookup missing")
	}
	headChunk, err := eng.alloc.Slice(SlabHandle(ent.HotHandle))
	if err != nil {
		t.Fatalf("Slice headChunk: %v", err)
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		t.Fatalf("decodeHotRunHeader: %v", err)
	}

	// 0. Corrupt inline step & inline pending inside HeadChunk before promotion.
	inlineOff := hdr.inlineStepsStart()
	origInlineStep := append([]byte(nil), headChunk[inlineOff:inlineOff+int(hdr.InlineStepsLen)]...)
	binary.LittleEndian.PutUint16(headChunk[inlineOff:inlineOff+2], 0xFFFF) // bogus inline idLen
	if _, err := eng.LoadSteps(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadSteps with bogus inline idLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadStepsWithIDs(ctx, id, []string{"s1"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadStepsWithIDs with bogus inline idLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadStack(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadStack with bogus inline idLen err = %v, want ErrCorruptFrame", err)
	}
	copy(headChunk[inlineOff:inlineOff+int(hdr.InlineStepsLen)], origInlineStep)

	pendStart := len(headChunk) - int(hdr.InlinePendingLen)
	origInlinePend := append([]byte(nil), headChunk[pendStart:]...)
	binary.LittleEndian.PutUint32(headChunk[pendStart:pendStart+4], 0x7FFFFFFF)
	if _, err := eng.LoadPending(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadPending with bogus inline count err = %v, want ErrCorruptFrame", err)
	}
	copy(headChunk[pendStart:], origInlinePend)

	// Promote steps/stack externally via a >4 KB step and spill pending externally via >4 KB pending list.
	bigStep := bytes.Repeat([]byte("p"), 5000)
	bigStep[0], bigStep[len(bigStep)-1] = '"', '"'
	if _, err := eng.SaveStep(ctx, id, "s2-ext", bigStep, 0, ""); err != nil {
		t.Fatalf("SaveStep promote: %v", err)
	}
	bigPending := make([]string, 300)
	for i := range bigPending {
		bigPending[i] = fmt.Sprintf("pending-long-step-identifier-%04d", i)
	}
	if err := eng.SavePending(ctx, id, bigPending); err != nil {
		t.Fatalf("SavePending spill: %v", err)
	}
	hdr, err = decodeHotRunHeader(headChunk)
	if err != nil {
		t.Fatalf("decodeHotRunHeader after promote: %v", err)
	}
	if hdr.StepHeadHandle == InvalidHandle || hdr.StackHeadHandle == InvalidHandle || hdr.PendingHandle == InvalidHandle {
		t.Fatalf("expected promoted external step/stack/pending handles")
	}

	// 1. Corrupt external step chunk: bogus used (> chunk size), bogus idLen, bogus dataLen.
	stepChunk, _ := eng.alloc.Slice(hdr.StepHeadHandle)
	origStep := append([]byte(nil), stepChunk[:64]...)

	binary.LittleEndian.PutUint32(stepChunk[8:12], 0x7FFFFFFF) // bogus used
	if _, err := eng.LoadSteps(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadSteps with bogus used err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadStepsWithIDs(ctx, id, []string{"s1"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadStepsWithIDs with bogus used err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadState(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadState with bogus used err = %v, want ErrCorruptFrame", err)
	}
	if err := eng.VisitStepChunks(id.RunID, func([]byte, int) error { return nil }); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("VisitStepChunks with bogus used err = %v, want ErrCorruptFrame", err)
	}
	copy(stepChunk[:64], origStep)

	// Bogus idLen = 0xFFFF in step frame.
	binary.LittleEndian.PutUint16(stepChunk[chunkHeaderSize:chunkHeaderSize+2], 0xFFFF)
	if _, err := eng.LoadSteps(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadSteps with bogus idLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadStepsWithIDs(ctx, id, []string{"s1"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadStepsWithIDs with bogus idLen err = %v, want ErrCorruptFrame", err)
	}
	copy(stepChunk[:64], origStep)

	// Bogus dataLen = 0xFFFFFFFF in step frame.
	binary.LittleEndian.PutUint32(stepChunk[chunkHeaderSize+2+len("s1"):chunkHeaderSize+6+len("s1")], 0xFFFFFFFF)
	if _, err := eng.LoadSteps(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadSteps with bogus dataLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadStepsWithIDs(ctx, id, []string{"s1"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadStepsWithIDs with bogus dataLen err = %v, want ErrCorruptFrame", err)
	}
	copy(stepChunk[:64], origStep)

	// 2. Corrupt stack chunk idLen.
	stackChunk, _ := eng.alloc.Slice(hdr.StackHeadHandle)
	origStack := append([]byte(nil), stackChunk[:32]...)
	binary.LittleEndian.PutUint16(stackChunk[chunkHeaderSize:chunkHeaderSize+2], 0xFFFF)
	if _, err := eng.LoadStack(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadStack with bogus idLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadMetadata(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadMetadata with bogus stack idLen err = %v, want ErrCorruptFrame", err)
	}
	copy(stackChunk[:32], origStack)

	// 3. Corrupt blob chains (StepInputs, Pending, Defers, Inbox) totalLen & inner counts.
	corruptBlobTotalLen := func(name string, h SlabHandle, call func() error) {
		c, _ := eng.alloc.Slice(h)
		orig := append([]byte(nil), c[:32]...)
		binary.LittleEndian.PutUint32(c[12:16], 0xFFFFFFFF)
		if err := call(); !errors.Is(err, ErrCorruptFrame) {
			t.Fatalf("%s with bogus totalLen err = %v, want ErrCorruptFrame", name, err)
		}
		copy(c[:32], orig)
		// Corrupt first count word inside blob payload.
		binary.LittleEndian.PutUint32(c[chunkHeaderSize:chunkHeaderSize+4], 0x7FFFFFFF)
		if err := call(); !errors.Is(err, ErrCorruptFrame) {
			t.Fatalf("%s with bogus inner count err = %v, want ErrCorruptFrame", name, err)
		}
		copy(c[:32], orig)
	}
	corruptBlobTotalLen("LoadStepInputs", hdr.StepInputsHandle, func() error {
		_, err := eng.LoadStepInputs(ctx, id)
		return err
	})
	corruptBlobTotalLen("LoadPending", hdr.PendingHandle, func() error {
		_, err := eng.LoadPending(ctx, id)
		return err
	})
	corruptBlobTotalLen("LoadDefers", hdr.DefersHandle, func() error {
		_, err := testLoadDefers(ctx, eng, id)
		return err
	})
	corruptBlobTotalLen("LoadInboxWaits", hdr.InboxHandle, func() error {
		_, err := testLoadInboxWaits(ctx, eng, id)
		return err
	})

	// 4. Corrupt hotRunHeaderVersion -> ErrCorruptFrame.
	origVer := binary.LittleEndian.Uint16(headChunk[4:6])
	binary.LittleEndian.PutUint16(headChunk[4:6], 99)
	if _, err := eng.LoadMetadata(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadMetadata with bad header version err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadState(ctx, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadState with bad header version err = %v, want ErrCorruptFrame", err)
	}
	binary.LittleEndian.PutUint16(headChunk[4:6], origVer)

	// After restoring bytes, run is completely healthy and deletes cleanly with 0 leaks.
	if st, err := eng.LoadState(ctx, id); err != nil || len(st.Steps) != 3 {
		t.Fatalf("LoadState after restore = (len=%d, err=%v), want (3, nil)", len(st.Steps), err)
	}
	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

func TestEngineVisitStepChunksZeroCopy(t *testing.T) {
	clock := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(9600)
	eng, err := New(WithClock(clock), WithArenaBytes(32<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}
	if err := eng.VisitStepChunks(id.RunID, func([]byte, int) error { return nil }); !errors.Is(err, statestore.ErrNotFound) {
		t.Fatalf("VisitStepChunks(missing) err = %v, want ErrRunNotFound", err)
	}

	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"visit/evt"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	payload := bytes.Repeat([]byte("v"), 5000)
	payload[0], payload[len(payload)-1] = '"', '"'
	for i := 0; i < 6; i++ {
		if _, err := eng.SaveStep(ctx, id, fmt.Sprintf("vs-%d", i), payload, 0, ""); err != nil {
			t.Fatalf("SaveStep %d: %v", i, err)
		}
	}

	chunksSeen := 0
	totalPayloadBytes := 0
	if err := eng.VisitStepChunks(id.RunID, func(chunk []byte, used int) error {
		chunksSeen++
		totalPayloadBytes += used - chunkHeaderSize
		return nil
	}); err != nil {
		t.Fatalf("VisitStepChunks: %v", err)
	}
	if chunksSeen == 0 || totalPayloadBytes < 6*len(payload) {
		t.Fatalf("VisitStepChunks chunksSeen=%d totalPayloadBytes=%d", chunksSeen, totalPayloadBytes)
	}

	// Early stop error must propagate.
	stopErr := errors.New("stop early")
	if err := eng.VisitStepChunks(id.RunID, func([]byte, int) error { return stopErr }); !errors.Is(err, stopErr) {
		t.Fatalf("VisitStepChunks stopErr = %v, want %v", err, stopErr)
	}
}

// TestEngineSmallRunSingleChunk proves that a typical small run (Create +
// SavePending + 2 SaveSteps) fits entirely inside a SINGLE 4 KB HeadChunk
// (AllocatedHotChunks == 1, 5x reduction from 20 KB) and promotes cleanly to
// external chunks once it outgrows HeadChunk.
func TestEngineSmallRunSingleChunk(t *testing.T) {
	clock := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7001)
	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}

	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 1,
				RequestVersion:  2,
				Idempotency:     "small-single-chunk",
			}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"small/evt","data":{"k":"v"}}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after Create: AllocatedHotChunks = %d, want 1", got)
	}

	if err := eng.SavePending(ctx, id, []string{"s1", "s2"}); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after SavePending: AllocatedHotChunks = %d, want 1", got)
	}

	hasPend, err := eng.SaveStep(ctx, id, "s1", []byte(`{"result":"one"}`), 0, "")
	if err != nil || !hasPend {
		t.Fatalf("SaveStep(s1) = (%v, %v), want (true, nil)", hasPend, err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after SaveStep(s1): AllocatedHotChunks = %d, want 1", got)
	}

	hasPend, err = eng.SaveStep(ctx, id, "s2", []byte(`{"result":"two"}`), 0, "")
	if err != nil || hasPend {
		t.Fatalf("SaveStep(s2) = (%v, %v), want (false, nil)", hasPend, err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after SaveStep(s2): AllocatedHotChunks = %d, want 1", got)
	}
	if got := eng.SlabStats().AllocatedBytes; got != 4<<10 {
		t.Fatalf("small run AllocatedBytes = %d, want 4096 (1 x 4 KB chunk)", got)
	}

	// Verify all read paths work seamlessly on inline-packed runs.
	stack, err := eng.LoadStack(ctx, id)
	if err != nil || !reflect.DeepEqual(stack, []string{"s1", "s2"}) {
		t.Fatalf("LoadStack = (%v, %v), want [s1 s2]", stack, err)
	}
	byID, err := eng.LoadStepsWithIDs(ctx, id, []string{"s1", "s2", "missing"})
	if err != nil || string(byID["s1"]) != `{"result":"one"}` || string(byID["s2"]) != `{"result":"two"}` || len(byID) != 2 {
		t.Fatalf("LoadStepsWithIDs = (%v, %v)", byID, err)
	}
	allSteps, err := eng.LoadSteps(ctx, id)
	if err != nil || len(allSteps) != 2 || string(allSteps["s1"]) != `{"result":"one"}` {
		t.Fatalf("LoadSteps = (%v, %v)", allSteps, err)
	}
	pend, err := eng.LoadPending(ctx, id)
	if err != nil || len(pend) != 0 {
		t.Fatalf("LoadPending = (%v, %v), want empty", pend, err)
	}

	// VisitStepChunks must also expose inline framed steps cleanly.
	chunksVisited := 0
	framedBytes := 0
	if err := eng.VisitStepChunks(id.RunID, func(chunk []byte, used int) error {
		chunksVisited++
		framedBytes += used - chunkHeaderSize
		return nil
	}); err != nil {
		t.Fatalf("VisitStepChunks inline: %v", err)
	}
	if chunksVisited != 1 || framedBytes != stepFrameSize("s1", []byte(`{"result":"one"}`))+stepFrameSize("s2", []byte(`{"result":"two"}`)) {
		t.Fatalf("VisitStepChunks inline chunks=%d framedBytes=%d", chunksVisited, framedBytes)
	}

	// OOM during promotion must leave inline steps 100% intact with zero leaked chunks.
	bigStep := bytes.Repeat([]byte("P"), 5000)
	bigStep[0], bigStep[len(bigStep)-1] = '"', '"'
	held := exhaustAllocator(eng.alloc)
	if _, err := eng.SaveStep(ctx, id, "s3-promote", bigStep, 0, ""); !errors.Is(err, ErrOutOfMemory) {
		freeAllHandles(eng.alloc, held)
		t.Fatalf("SaveStep promote under OOM err = %v, want ErrOutOfMemory", err)
	}
	freeAllHandles(eng.alloc, held)
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after failed promotion OOM: AllocatedHotChunks = %d, want 1", got)
	}
	if byID2, err := eng.LoadStepsWithIDs(ctx, id, []string{"s1", "s2"}); err != nil || len(byID2) != 2 {
		t.Fatalf("inline steps damaged after promotion OOM: (%v, %v)", byID2, err)
	}

	// Now allow promotion to succeed and verify all 3 steps + stack match.
	if _, err := eng.SaveStep(ctx, id, "s3-promote", bigStep, 0, ""); err != nil {
		t.Fatalf("SaveStep promote: %v", err)
	}
	stack, err = eng.LoadStack(ctx, id)
	if err != nil || !reflect.DeepEqual(stack, []string{"s1", "s2", "s3-promote"}) {
		t.Fatalf("LoadStack after promote = (%v, %v)", stack, err)
	}
	allSteps, err = eng.LoadSteps(ctx, id)
	if err != nil || len(allSteps) != 3 || !bytes.Equal(allSteps["s3-promote"], bigStep) {
		t.Fatalf("LoadSteps after promote mismatch: len=%d err=%v", len(allSteps), err)
	}

	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineMediumRunStepMemoryEfficiency proves automatic step-chain growth
// caps at Class 3 (256 KB) so ~1.4 MB of normal 10 KB steps uses <= 2.2 MB of
// slab bytes (never allocating 1 MB or 4 MB overflow chunks).
func TestEngineMediumRunStepMemoryEfficiency(t *testing.T) {
	clock := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7002)
	eng, err := New(WithClock(clock), WithArenaBytes(32<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"med/evt"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	payload := bytes.Repeat([]byte("m"), 10*1024)
	payload[0], payload[len(payload)-1] = '"', '"'
	for i := 0; i < 140; i++ {
		if _, err := eng.SaveStep(ctx, id, fmt.Sprintf("step-%03d", i), payload, 0, ""); err != nil {
			t.Fatalf("SaveStep %d: %v", i, err)
		}
	}

	st := eng.SlabStats()
	const maxAllowedBytes = int64(22 * (1 << 20) / 10) // 2.2 MiB
	t.Logf("140 x 10 KB steps (~1.4 MB raw): AllocatedBytes=%.2f MiB ClassSlabs=%v",
		float64(st.AllocatedBytes)/(1<<20), st.ClassSlabs)
	if st.AllocatedBytes > maxAllowedBytes {
		t.Fatalf("AllocatedBytes = %d (%.2f MiB), want <= %d (2.2 MiB)",
			st.AllocatedBytes, float64(st.AllocatedBytes)/(1<<20), maxAllowedBytes)
	}
	if st.ClassSlabs[4] != 0 || st.ClassSlabs[5] != 0 {
		t.Fatalf("normal 10 KB steps must never allocate Class 4 (1 MB) or Class 5 (4 MB) slabs: ClassSlabs=%v", st.ClassSlabs)
	}

	// Appending one more 10 KB step must also never allocate a 4 MB chunk.
	if _, err := eng.SaveStep(ctx, id, "step-140", payload, 0, ""); err != nil {
		t.Fatalf("SaveStep 140: %v", err)
	}
	st2 := eng.SlabStats()
	if st2.ClassSlabs[4] != 0 || st2.ClassSlabs[5] != 0 {
		t.Fatalf("appending 1 more 10 KB step allocated overflow slabs: ClassSlabs=%v", st2.ClassSlabs)
	}

	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineFullCapacity proves that inserting 100% of MaxRuns (16,384 small
// runs) succeeds with zero ErrIndexFull and zero ErrOutOfMemory, packing each
// small run into 1 single 4 KB chunk.
func TestEngineFullCapacity(t *testing.T) {
	const maxRuns = 16384
	clock := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7003)
	eng, err := New(
		WithClock(clock),
		WithMaxRuns(maxRuns),
		WithArenaBytes(128<<20),
		WithPoisonOnFree(false),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	acct := rng.NewUUID()
	env := rng.NewUUID()
	app := rng.NewUUID()
	fn := rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"cap/evt"}`)}

	ids := make([]statev2.ID, maxRuns)
	for i := 0; i < maxRuns; i++ {
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: evt,
		}); err != nil {
			t.Fatalf("Create %d/%d failed: %v", i, maxRuns, err)
		}
		if _, err := eng.SaveStep(ctx, id, "s1", []byte(`{"ok":true}`), 0, ""); err != nil {
			t.Fatalf("SaveStep %d/%d failed: %v", i, maxRuns, err)
		}
		ids[i] = id
	}

	rs := eng.ResourceStats()
	if rs.LiveRuns != maxRuns {
		t.Fatalf("LiveRuns = %d, want %d", rs.LiveRuns, maxRuns)
	}
	if rs.AllocatedHotChunks != maxRuns {
		t.Fatalf("AllocatedHotChunks = %d, want %d (1 x 4 KB chunk per small run)", rs.AllocatedHotChunks, maxRuns)
	}

	for _, id := range ids {
		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

type recordingPauseDeleter struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingPauseDeleter) DeletePausesForRun(_ context.Context, runID ulid.ULID, workspaceID uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, runID.String()+":"+workspaceID.String())
	return nil
}

// TestEngineVsRedisDirectParity directly compares Engine side-by-side against
// production redis_state.MustRunServiceV2 (miniredis, NO Oracle, NO
// RedisCompatMode) across all live-run operations and asserts identical results.
func TestEngineVsRedisDirectParity(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8888)

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	clock.OnAdvance(func(d time.Duration) {
		mr.FastForward(d)
	})

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	if err != nil {
		t.Fatalf("rueidis.NewClient: %v", err)
	}
	t.Cleanup(rc.Close)

	redisPD := &recordingPauseDeleter{}

	unsharded := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	sharded := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
		UnshardedClient:        unsharded,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        redis_state.StateDefaultKey,
		QueueDefaultKey:        redis_state.QueueDefaultKey,
		FnRunIsSharded:         redis_state.AlwaysShardOnRun,
	})
	mgr, err := redis_state.New(ctx, redis_state.WithShardedClient(sharded), redis_state.WithPauseDeleter(redisPD))
	if err != nil {
		t.Fatalf("redis_state.New: %v", err)
	}
	redisSvc := redis_state.MustRunServiceV2(mgr)

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(32<<20),
		WithMaxRuns(4096),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	newID := func() statev2.ID {
		return statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: rng.NewUUID(),
			Tenant: statev2.Tenant{
				AppID:     rng.NewUUID(),
				EnvID:     rng.NewUUID(),
				AccountID: rng.NewUUID(),
			},
		}
	}

	compareJSONBytes := func(t *testing.T, label string, a, b []byte) {
		t.Helper()
		var va, vb any
		if errA, errB := json.Unmarshal(a, &va), json.Unmarshal(b, &vb); errA == nil && errB == nil {
			if !reflect.DeepEqual(va, vb) {
				t.Fatalf("%s JSON mismatch: redis=%s engine=%s", label, a, b)
			}
			return
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("%s bytes mismatch: redis=%q engine=%q", label, a, b)
		}
	}

	assertFullRunParity := func(t *testing.T, label string, id statev2.ID) {
		t.Helper()
		rMD, rErr := redisSvc.LoadMetadata(ctx, id)
		eMD, eErr := eng.LoadMetadata(ctx, id)
		if (rErr == nil) != (eErr == nil) {
			t.Fatalf("%s LoadMetadata err mismatch: redis=%v engine=%v", label, rErr, eErr)
		}
		if rErr == nil {
			if rMD.ID != eMD.ID ||
				rMD.Config.FunctionVersion != eMD.Config.FunctionVersion ||
				rMD.Config.RequestVersion != eMD.Config.RequestVersion ||
				rMD.Config.HasAI != eMD.Config.HasAI ||
				rMD.Config.ForceStepPlan != eMD.Config.ForceStepPlan ||
				rMD.Config.Idempotency != eMD.Config.Idempotency ||
				!rMD.Config.StartedAt.Equal(eMD.Config.StartedAt) ||
				!rMD.Config.ScheduledAt.Equal(eMD.Config.ScheduledAt) ||
				rMD.Metrics.StepCount != eMD.Metrics.StepCount ||
				rMD.Metrics.MetadataSize != eMD.Metrics.MetadataSize ||
				!reflect.DeepEqual(rMD.Stack, eMD.Stack) {
				t.Fatalf("%s LoadMetadata mismatch:\nredis=%+v\nengine=%+v", label, rMD, eMD)
			}
		}

		rEvts, rErr := redisSvc.LoadEvents(ctx, id)
		eEvts, eErr := eng.LoadEvents(ctx, id)
		if (rErr == nil) != (eErr == nil) || len(rEvts) != len(eEvts) {
			t.Fatalf("%s LoadEvents mismatch: redis=(%d,%v) engine=(%d,%v)", label, len(rEvts), rErr, len(eEvts), eErr)
		}
		for i := range rEvts {
			compareJSONBytes(t, fmt.Sprintf("%s.event[%d]", label, i), rEvts[i], eEvts[i])
		}

		rSteps, rErr := redisSvc.LoadSteps(ctx, id)
		eSteps, eErr := eng.LoadSteps(ctx, id)
		if rErr != nil || eErr != nil || len(rSteps) != len(eSteps) {
			t.Fatalf("%s LoadSteps mismatch: redis=(%d,%v) engine=(%d,%v)", label, len(rSteps), rErr, len(eSteps), eErr)
		}
		for k, rv := range rSteps {
			ev, ok := eSteps[k]
			if !ok {
				t.Fatalf("%s LoadSteps missing key %q in engine", label, k)
			}
			compareJSONBytes(t, label+".step."+k, rv, ev)
		}

		rStack, _ := redisSvc.LoadStack(ctx, id)
		eStack, _ := eng.LoadStack(ctx, id)
		if !reflect.DeepEqual(rStack, eStack) {
			t.Fatalf("%s LoadStack mismatch: redis=%v engine=%v", label, rStack, eStack)
		}

		rPend, _ := redisSvc.LoadPending(ctx, id)
		ePend, _ := eng.LoadPending(ctx, id)
		sort.Strings(rPend)
		sort.Strings(ePend)
		if !reflect.DeepEqual(rPend, ePend) {
			t.Fatalf("%s LoadPending mismatch: redis=%v engine=%v", label, rPend, ePend)
		}

		rDef, _ := redisSvc.LoadDefers(ctx, id)
		eDef, _ := testLoadDefers(ctx, eng, id)
		if len(rDef) != len(eDef) {
			t.Fatalf("%s LoadDefers len mismatch: redis=%d engine=%d", label, len(rDef), len(eDef))
		}
		for k, rd := range rDef {
			ed, ok := eDef[k]
			if !ok || rd.FnSlug != ed.FnSlug || rd.HashedID != ed.HashedID || rd.ScheduleStatus != ed.ScheduleStatus ||
				!bytes.Equal(rd.Input, ed.Input) || !bytes.Equal(rd.Meta, ed.Meta) {
				t.Fatalf("%s LoadDefers[%s] mismatch: redis=%+v engine=%+v", label, k, rd, ed)
			}
		}

		rDM, _ := redisSvc.LoadDefersMeta(ctx, id)
		eDM, _ := testLoadDefersMeta(ctx, eng, id)
		if !reflect.DeepEqual(rDM, eDM) {
			t.Fatalf("%s LoadDefersMeta mismatch: redis=%+v engine=%+v", label, rDM, eDM)
		}

		rIW, _ := redisSvc.LoadInboxWaits(ctx, id)
		eIW, _ := testLoadInboxWaits(ctx, eng, id)
		sort.Slice(rIW.Waits, func(i, j int) bool { return rIW.Waits[i].Inbox < rIW.Waits[j].Inbox })
		sort.Slice(eIW.Waits, func(i, j int) bool { return eIW.Waits[i].Inbox < eIW.Waits[j].Inbox })
		sort.Strings(rIW.Closed)
		sort.Strings(eIW.Closed)
		sort.Slice(rIW.Answered, func(i, j int) bool {
			if rIW.Answered[i].Inbox != rIW.Answered[j].Inbox {
				return rIW.Answered[i].Inbox < rIW.Answered[j].Inbox
			}
			return rIW.Answered[i].WaitID < rIW.Answered[j].WaitID
		})
		sort.Slice(eIW.Answered, func(i, j int) bool {
			if eIW.Answered[i].Inbox != eIW.Answered[j].Inbox {
				return eIW.Answered[i].Inbox < eIW.Answered[j].Inbox
			}
			return eIW.Answered[i].WaitID < eIW.Answered[j].WaitID
		})
		if !reflect.DeepEqual(rIW, eIW) {
			t.Fatalf("%s LoadInboxWaits mismatch:\nredis=%+v\nengine=%+v", label, rIW, eIW)
		}
	}

	// 1. Create with whitespace-padded JSON event, Steps, and explicit Idempotency.
	id1 := newID()
	cs1 := statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id1,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 3,
				RequestVersion:  consts.RequestVersionUnknown,
				ScheduledAt:     clock.Now(),
				Idempotency:     "direct-parity-k1",
			}),
		},
		Events: []json.RawMessage{json.RawMessage("{\n  \"a\": 1,\n  \"name\": \"direct/parity\"\n}")},
		Steps:  []state.MemoizedStep{{ID: "init-s", Data: map[string]any{"ok": true}}},
	}
	rSt1, rErr := redisSvc.Create(ctx, cs1)
	eSt1, eErr := testCreate(ctx, eng, cs1)
	if rErr != nil || eErr != nil || rSt1.Metadata.ID.RunID != eSt1.Metadata.ID.RunID {
		t.Fatalf("Create mismatch: redis=(%v,%v) engine=(%v,%v)", rSt1.Metadata.ID.RunID, rErr, eSt1.Metadata.ID.RunID, eErr)
	}
	assertFullRunParity(t, "after-Create", id1)

	// Duplicate Create returns ErrIdentifierExists with original RunID.
	idDup := id1
	idDup.RunID = rng.NewULID(uint64(clock.NowMS()) + 1)
	csDup := cs1
	csDup.Metadata.ID = idDup
	rDup, rErr := redisSvc.Create(ctx, csDup)
	eDup, eErr := testCreate(ctx, eng, csDup)
	if !errors.Is(rErr, state.ErrIdentifierExists) || !errors.Is(eErr, statestore.ErrAlreadyExists) ||
		rDup.Metadata.ID.RunID != id1.RunID || eDup.Metadata.ID.RunID != id1.RunID {
		t.Fatalf("dup Create mismatch: redis=(%v,%v) engine=(%v,%v)", rDup.Metadata.ID.RunID, rErr, eDup.Metadata.ID.RunID, eErr)
	}

	// 2. SavePending + SaveStep (normal, idempotent retry, duplicate) + ConsumePause.
	if err := redisSvc.SavePending(ctx, id1, []string{"s1", "p-pause", "s1"}); err != nil {
		t.Fatalf("redis SavePending: %v", err)
	}
	if err := eng.SavePending(ctx, id1, []string{"s1", "p-pause", "s1"}); err != nil {
		t.Fatalf("engine SavePending: %v", err)
	}
	s1Data := []byte(`{"data":"step-one"}`)
	rHP, rErr := redisSvc.SaveStep(ctx, id1, "s1", s1Data)
	eHP, eErr := eng.SaveStep(ctx, id1, "s1", s1Data, 0, "")
	if rHP != eHP || rErr != nil || eErr != nil {
		t.Fatalf("SaveStep(s1): redis=(%v,%v) engine=(%v,%v)", rHP, rErr, eHP, eErr)
	}
	// Idempotent retry
	rHP, rErr = redisSvc.SaveStep(ctx, id1, "s1", s1Data)
	eHP, eErr = eng.SaveStep(ctx, id1, "s1", s1Data, 0, "")
	if rHP != eHP || !errors.Is(rErr, statev2.ErrIdempotentResponse) || !errors.Is(eErr, statestore.ErrIdempotentItem) {
		t.Fatalf("SaveStep(idempotent): redis=(%v,%v) engine=(%v,%v)", rHP, rErr, eHP, eErr)
	}
	// Duplicate with different payload
	rHP, rErr = redisSvc.SaveStep(ctx, id1, "s1", []byte(`{"data":"other"}`))
	eHP, eErr = eng.SaveStep(ctx, id1, "s1", []byte(`{"data":"other"}`), 0, "")
	if rHP != eHP || !errors.Is(rErr, statev2.ErrDuplicateResponse) || !errors.Is(eErr, statestore.ErrDuplicateItem) {
		t.Fatalf("SaveStep(dup): redis=(%v,%v) engine=(%v,%v)", rHP, rErr, eHP, eErr)
	}
	// ConsumePause (nil -> "null", idempotent, duplicate)
	pause := state.Pause{
		Identifier:  state.PauseIdentifier{RunID: id1.RunID, FunctionID: id1.FunctionID, AccountID: id1.Tenant.AccountID},
		WorkspaceID: id1.Tenant.EnvID,
		DataKey:     "p-pause",
	}
	rCP, rErr := redisSvc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: nil})
	eCP, eErr := testConsumePause(ctx, eng, pause, state.ConsumePauseOpts{Data: nil})
	if rCP != eCP || rErr != nil || eErr != nil {
		t.Fatalf("ConsumePause(nil): redis=(%+v,%v) engine=(%+v,%v)", rCP, rErr, eCP, eErr)
	}
	rCP, rErr = redisSvc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: map[string]int{"x": 1}})
	eCP, eErr = testConsumePause(ctx, eng, pause, state.ConsumePauseOpts{Data: map[string]int{"x": 1}})
	if rCP != eCP || rErr != nil || eErr != nil {
		t.Fatalf("ConsumePause(dup): redis=(%+v,%v) engine=(%+v,%v)", rCP, rErr, eCP, eErr)
	}

	// 3. UpdateMetadata + IncrementMetadataSize (positive & negative).
	mc1 := statev2.MutableConfig{StartedAt: clock.Now(), RequestVersion: 2, ForceStepPlan: true, HasAI: true}
	_ = redisSvc.UpdateMetadata(ctx, id1, mc1)
	_ = eng.UpdateMetadata(ctx, id1, mc1)
	clock.Advance(3 * time.Second)
	mc2 := statev2.MutableConfig{StartedAt: clock.Now(), RequestVersion: 4, ForceStepPlan: false, HasAI: false}
	_ = redisSvc.UpdateMetadata(ctx, id1, mc2)
	_ = eng.UpdateMetadata(ctx, id1, mc2)
	rInc := redisSvc.(statev2.MetadataSizeIncrementer)
	_ = rInc.IncrementMetadataSize(ctx, id1, 100)
	_ = eng.IncrementMetadataSize(ctx, id1, 100)
	_ = rInc.IncrementMetadataSize(ctx, id1, -250)
	_ = eng.IncrementMetadataSize(ctx, id1, -250)
	assertFullRunParity(t, "after-Metadata", id1)

	// 4. Defers: normal, FnSlug=="" Rejected sentinel, 4 MiB cap, SetDeferStatus(Aborted), SaveRejectedDefer.
	big3M := bytes.Repeat([]byte("a"), 3*1024*1024)
	big3M[0], big3M[len(big3M)-1] = '"', '"'
	over2M := bytes.Repeat([]byte("b"), 2*1024*1024)
	over2M[0], over2M[len(over2M)-1] = '"', '"'

	d1 := statev2.Defer{FnSlug: "app-fn", HashedID: "d1", ScheduleStatus: enums.DeferStatusAfterRun, Input: big3M, Meta: json.RawMessage(`{"m":1}`)}
	if rErr, eErr := redisSvc.SaveDefer(ctx, id1, d1), testSaveDefer(ctx, eng, id1, d1); rErr != nil || eErr != nil {
		t.Fatalf("SaveDefer d1: redis=%v engine=%v", rErr, eErr)
	}
	dEmpty := statev2.Defer{FnSlug: "", HashedID: "d-empty-slug", ScheduleStatus: enums.DeferStatusRejected}
	if rErr, eErr := redisSvc.SaveDefer(ctx, id1, dEmpty), testSaveDefer(ctx, eng, id1, dEmpty); rErr != nil || eErr != nil {
		t.Fatalf("SaveDefer empty slug: redis=%v engine=%v", rErr, eErr)
	}
	dOver := statev2.Defer{FnSlug: "app-fn", HashedID: "d-over", ScheduleStatus: enums.DeferStatusAfterRun, Input: over2M}
	rErr = redisSvc.SaveDefer(ctx, id1, dOver)
	eErr = testSaveDefer(ctx, eng, id1, dOver)
	if !errors.Is(rErr, statev2.ErrDeferInputAggregateExceeded) || !errors.Is(eErr, statestore.ErrAggregateExceeded) {
		t.Fatalf("SaveDefer over 4MiB: redis=%v engine=%v", rErr, eErr)
	}
	if rErr, eErr := redisSvc.SetDeferStatus(ctx, id1, "d1", enums.DeferStatusAborted), testSetDeferStatus(ctx, eng, id1, "d1", enums.DeferStatusAborted); rErr != nil || eErr != nil {
		t.Fatalf("SetDeferStatus Aborted: redis=%v engine=%v", rErr, eErr)
	}
	if rErr, eErr := redisSvc.SaveRejectedDefer(ctx, id1, "app-fn", "d-rej"), testSaveRejectedDefer(ctx, eng, id1, "app-fn", "d-rej"); rErr != nil || eErr != nil {
		t.Fatalf("SaveRejectedDefer: redis=%v engine=%v", rErr, eErr)
	}
	assertFullRunParity(t, "after-Defers", id1)

	// 5. Inbox: escaped "inngest\/inbox", Batch(Max/Drain/Unread), ParallelCoalesceKey, TimeoutInboxWait, CloseInbox, DeleteInboxWait.
	escMsg := statev2.InboxMessage{StepID: "im-esc", Inbox: "ibx-a", Value: []byte(`{"inngest\/inbox":"ibx-a","v":1}`)}
	rW, rErr := redisSvc.SaveInboxMessage(ctx, id1, escMsg)
	eW, eErr := testSaveInboxMessage(ctx, eng, id1, escMsg)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("SaveInboxMessage escaped: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	_ = redisSvc.SavePending(ctx, id1, []string{"w1", "w-batch", "w-close"})
	_ = eng.SavePending(ctx, id1, []string{"w1", "w-batch", "w-close"})
	w1 := statev2.InboxWait{ID: "w1", Inbox: "ibx-a", ParallelCoalesceKey: "pck-a"}
	rW, rErr = redisSvc.RecordInboxWait(ctx, id1, w1)
	eW, eErr = testRecordInboxWait(ctx, eng, id1, w1)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("RecordInboxWait w1: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	// Lost-response retry with ParallelCoalesceKey returns Answered, not Ended.
	rW, rErr = redisSvc.RecordInboxWait(ctx, id1, w1)
	eW, eErr = testRecordInboxWait(ctx, eng, id1, w1)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("RecordInboxWait w1 retry: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	_ = redisSvc.DeleteInboxWait(ctx, id1, "ibx-a", "w1")
	_ = eng.DeleteMailboxWait(ctx, id1.RunID, "ibx-a", "w1")
	// Retry after DeleteInboxWait returns Ended: true.
	rW, rErr = redisSvc.RecordInboxWait(ctx, id1, w1)
	eW, eErr = testRecordInboxWait(ctx, eng, id1, w1)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("RecordInboxWait w1 ended: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	// Batch Drain + Unread
	maxOne := 1
	wBatch := statev2.InboxWait{ID: "w-batch", Inbox: "ibx-a", Batch: &statev2.InboxBatch{Max: &maxOne, Drain: true, Unread: true}}
	rW, rErr = redisSvc.RecordInboxWait(ctx, id1, wBatch)
	eW, eErr = testRecordInboxWait(ctx, eng, id1, wBatch)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("RecordInboxWait batch: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	// TimeoutInboxWait + CloseInbox
	wT := statev2.InboxWait{ID: "w-timeout", Inbox: "ibx-t"}
	_, _ = redisSvc.RecordInboxWait(ctx, id1, wT)
	_, _ = testRecordInboxWait(ctx, eng, id1, wT)
	rW, rErr = redisSvc.TimeoutInboxWait(ctx, id1, "ibx-t", "w-timeout", []byte(`null`))
	eW, eErr = testTimeoutInboxWait(ctx, eng, id1, "ibx-t", "w-timeout", []byte(`null`))
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("TimeoutInboxWait: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	rW, rHP, rErr = redisSvc.CloseInbox(ctx, id1, statev2.InboxClose{StepID: "w-close", Inbox: "ibx-a"})
	eW, eHP, eErr = testCloseInbox(ctx, eng, id1, statev2.InboxClose{StepID: "w-close", Inbox: "ibx-a"})
	if rErr != nil || eErr != nil || rHP != eHP || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("CloseInbox: redis=(%+v,%v,%v) engine=(%+v,%v,%v)", rW, rHP, rErr, eW, eHP, eErr)
	}
	assertFullRunParity(t, "after-Inbox", id1)

	// 6. Migrate in-place preserving pre-existing idempotency key "direct-parity-k1".
	srcMD, _ := eng.LoadMetadata(ctx, id1)
	srcEvts, _ := eng.LoadEvents(ctx, id1)
	srcSteps, _ := eng.LoadSteps(ctx, id1)
	srcStack, _ := eng.LoadStack(ctx, id1)
	srcPend, _ := eng.LoadPending(ctx, id1)
	srcDef, _ := testLoadDefers(ctx, eng, id1)
	srcIW, _ := testLoadInboxWaits(ctx, eng, id1)

	migMD := srcMD
	migMD.Config.Idempotency = "direct-parity-k2"
	mig := statev2.MigrateState{
		Metadata:     migMD,
		Events:       srcEvts,
		Steps:        srcSteps,
		Stack:        srcStack,
		PendingSteps: srcPend,
		Defers:       srcDef,
		InboxWaits:   srcIW,
	}
	if rErr, eErr := redisSvc.Migrate(ctx, mig), testMigrate(ctx, eng, mig); rErr != nil || eErr != nil {
		t.Fatalf("Migrate: redis=%v engine=%v", rErr, eErr)
	}
	assertFullRunParity(t, "after-Migrate", id1)

	// Create(r2, "direct-parity-k1") MUST still return ErrIdentifierExists with id1.RunID on BOTH!
	id2 := id1
	id2.RunID = rng.NewULID(uint64(clock.NowMS()) + 2)
	csOldKey := cs1
	csOldKey.Metadata.ID = id2
	rDup2, rErr := redisSvc.Create(ctx, csOldKey)
	eDup2, eErr := testCreate(ctx, eng, csOldKey)
	if !errors.Is(rErr, state.ErrIdentifierExists) || !errors.Is(eErr, statestore.ErrAlreadyExists) ||
		rDup2.Metadata.ID.RunID != id1.RunID || eDup2.Metadata.ID.RunID != id1.RunID {
		t.Fatalf("Create after Migrate(K->K2): redis=(%v,%v) engine=(%v,%v), want (%v, ErrIdentifierExists)",
			rDup2.Metadata.ID.RunID, rErr, eDup2.Metadata.ID.RunID, eErr, id1.RunID)
	}

	// 7. ClaimFinalization + LookupIdempotency + Delete parity.
	finMD := statev2.Metadata{ID: id1, Config: statev2.Config{Idempotency: "fin-direct-k"}}
	rC1, _, rErr := statev2.TryClaimFinalization(ctx, redisSvc, finMD)
	eC1, eErr := testClaim(ctx, eng, finMD)
	if rErr != nil || eErr != nil || !rC1.Claimed() || !eC1.Claimed() {
		t.Fatalf("ClaimFinalization 1: redis=(%v,%v) engine=(%v,%v)", rC1.Claimed(), rErr, eC1.Claimed(), eErr)
	}
	rC2, _, _ := statev2.TryClaimFinalization(ctx, redisSvc, finMD)
	eC2, _ := testClaim(ctx, eng, finMD)
	if rC2.Claimed() || eC2.Claimed() {
		t.Fatalf("ClaimFinalization dup: redis=%v engine=%v, want false", rC2.Claimed(), eC2.Claimed())
	}
	_ = rC1.Release(ctx)
	_ = eC1.Release(ctx)

	rIdem, rErr := redisSvc.LookupIdempotency(ctx, id1, "direct-parity-k1")
	eIdem, eErr := testLookupIdem(ctx, eng, id1, "direct-parity-k1")
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rIdem, eIdem) {
		t.Fatalf("LookupIdempotency live: redis=(%+v,%v) engine=(%+v,%v)", rIdem, rErr, eIdem, eErr)
	}

	if rErr, eErr := redisSvc.Delete(ctx, id1), eng.Delete(ctx, id1); rErr != nil || eErr != nil {
		t.Fatalf("Delete: redis=%v engine=%v", rErr, eErr)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineScyllaParityEdgeCases tests every subtle Scylla parity edge case
// plus new Wave 2 options (WithCanReclaimTombstone, WithMaxOverflowBytes,
// WithMaxIdemEntries, WithMaxClaimEntries).
func TestEngineScyllaParityEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("PhantomIdemStepInputsAndNoOrphanIncrement", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9101)
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(16<<20),
			WithPoisonOnFree(true),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		acct := rng.NewUUID()
		fn := rng.NewUUID()
		env := rng.NewUUID()
		app := rng.NewUUID()
		phantomRunID := rng.NewULID(uint64(clock.NowMS()))
		eng.idem.seedClaim(acct, "scylla-phantom", phantomRunID, clock.NowMS())

		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS()) + 1),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
		st, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					Idempotency:     "scylla-phantom",
				}),
			},
			Events:     []json.RawMessage{json.RawMessage(`{"name":"scylla/evt"}`)},
			Steps:      []state.MemoizedStep{{ID: "s-out", Data: "done"}},
			StepInputs: []state.MemoizedStep{{ID: "s-in", Data: map[string]int{"x": 7}}},
		})
		if err != nil || st.Metadata.ID.RunID != phantomRunID {
			t.Fatalf("phantom recovery = (%v, %v), want (%v, nil)", st.Metadata.ID.RunID, err, phantomRunID)
		}
		recID := st.Metadata.ID

		// LoadSteps merges StepInputs wrapped as {"input":...}, while LoadStepsWithIDs excludes StepInputs.
		all, err := eng.LoadSteps(ctx, recID)
		if err != nil || string(all["s-in"]) != `{"input":{"x":7}}` || string(all["s-out"]) != `"done"` {
			t.Fatalf("LoadSteps mismatch: %v (err=%v)", all, err)
		}
		byID, err := eng.LoadStepsWithIDs(ctx, recID, []string{"s-in", "s-out"})
		if err != nil || len(byID) != 1 || string(byID["s-out"]) != `"done"` {
			t.Fatalf("LoadStepsWithIDs must exclude StepInputs: %v (err=%v)", byID, err)
		}

		// Delete(WithIsMigration) deletes the record cleanly.
		if err := eng.Delete(ctx, recID, statev2.WithIsMigration()); err != nil {
			t.Fatalf("Delete(WithIsMigration): %v", err)
		}
		// IncrementMetadataSize on deleted run returns ErrRunNotFound (no orphan key).
		if err := eng.IncrementMetadataSize(ctx, recID, 10); !errors.Is(err, statestore.ErrNotFound) {
			t.Fatalf("IncrementMetadataSize(deleted) err = %v, want ErrRunNotFound", err)
		}

		id2 := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS()) + 2),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{ID: id2, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"scylla/del"}`)},
		}); err != nil {
			t.Fatalf("Create id2: %v", err)
		}
		if err := eng.Delete(ctx, id2); err != nil {
			t.Fatalf("Delete id2: %v", err)
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})

	t.Run("DeferCapsInboxCoalesceTokenFencingAnd64BitInts", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9102)
		eng, err := New(WithClock(clock), WithArenaBytes(32<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: rng.NewUUID(),
			Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
		}
		big := int(uint64(1) << 31)
		wantFnVer := big + 13
		wantReqVer := big + 17
		wantMetaSize := big + 19
		wantMaxAttempts := big + 23
		wantBatchMax := big + 29

		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: wantFnVer,
					RequestVersion:  wantReqVer,
				}),
				Metrics: statev2.RunMetrics{MetadataSize: wantMetaSize},
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"scylla/64"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if strconv.IntSize >= 64 {
			md, err := eng.LoadMetadata(ctx, id)
			if err != nil {
				t.Fatalf("LoadMetadata: %v", err)
			}
			if md.Config.FunctionVersion != wantFnVer || md.Config.RequestVersion != wantReqVer || md.Metrics.MetadataSize != wantMetaSize {
				t.Fatalf("64-bit round-trip mismatch: got (%d, %d, %d), want (%d, %d, %d)",
					md.Config.FunctionVersion, md.Config.RequestVersion, md.Metrics.MetadataSize,
					wantFnVer, wantReqVer, wantMetaSize)
			}
			// Negative MetadataSize via IncrementMetadataSize
			if err := eng.IncrementMetadataSize(ctx, id, -(wantMetaSize + 42)); err != nil {
				t.Fatalf("IncrementMetadataSize: %v", err)
			}
			md, _ = eng.LoadMetadata(ctx, id)
			if md.Metrics.MetadataSize != -42 {
				t.Fatalf("MetadataSize = %d, want -42", md.Metrics.MetadataSize)
			}
		}

		// Inbox 64-bit wait fields + ParallelCoalesceKey lost-response retry vs Ended: true.
		if wake, err := testRecordInboxWait(ctx, eng, id, statev2.InboxWait{
			ID: "w-64", Inbox: "ibx-64", MaxAttempts: &wantMaxAttempts, Batch: &statev2.InboxBatch{Max: &wantBatchMax},
		}); err != nil || wake != nil {
			t.Fatalf("RecordInboxWait 64-bit: (%+v, %v)", wake, err)
		}
		iw, _ := testLoadInboxWaits(ctx, eng, id)
		if len(iw.Waits) != 1 || *iw.Waits[0].MaxAttempts != wantMaxAttempts || *iw.Waits[0].Batch.Max != wantBatchMax {
			t.Fatalf("64-bit InboxWait mismatch: %+v", iw.Waits)
		}

		_, _ = testSaveInboxMessage(ctx, eng, id, statev2.InboxMessage{
			StepID: "m1", Inbox: "ibx-pck", Value: []byte(`{"inngest/inbox":"ibx-pck","ok":1}`),
		})
		_ = eng.SavePending(ctx, id, []string{"w-pck"})
		wPCK := statev2.InboxWait{ID: "w-pck", Inbox: "ibx-pck", ParallelCoalesceKey: "k-pck"}
		wake, err := testRecordInboxWait(ctx, eng, id, wPCK)
		if err != nil || wake == nil || wake.MessageStep != "m1" || wake.Ended {
			t.Fatalf("RecordInboxWait pck 1 = (%+v, %v)", wake, err)
		}
		wake, err = testRecordInboxWait(ctx, eng, id, wPCK)
		if err != nil || wake == nil || wake.MessageStep != "m1" || wake.Ended {
			t.Fatalf("RecordInboxWait pck lost-response retry = (%+v, %v)", wake, err)
		}
		_ = eng.DeleteMailboxWait(ctx, id.RunID, "ibx-pck", "w-pck")
		wake, err = testRecordInboxWait(ctx, eng, id, wPCK)
		if err != nil || wake == nil || !wake.Ended {
			t.Fatalf("RecordInboxWait pck after delete = (%+v, %v), want Ended=true", wake, err)
		}

		// Defer 4 MiB aggregate writes Rejected sentinel; 20-count cap writes NO sentinel.
		big3M := bytes.Repeat([]byte("a"), 3*1024*1024)
		big3M[0], big3M[len(big3M)-1] = '"', '"'
		over2M := bytes.Repeat([]byte("b"), 2*1024*1024)
		over2M[0], over2M[len(over2M)-1] = '"', '"'
		if err := testSaveDefer(ctx, eng, id, statev2.Defer{FnSlug: "fn", HashedID: "d-0", ScheduleStatus: enums.DeferStatusAfterRun, Input: big3M}); err != nil {
			t.Fatalf("SaveDefer d-0: %v", err)
		}
		if err := testSaveDefer(ctx, eng, id, statev2.Defer{FnSlug: "fn", HashedID: "d-1-agg", ScheduleStatus: enums.DeferStatusAfterRun, Input: over2M}); !errors.Is(err, statestore.ErrAggregateExceeded) {
			t.Fatalf("SaveDefer 4MiB cap err = %v, want ErrDeferInputAggregateExceeded", err)
		}
		defs, _ := testLoadDefers(ctx, eng, id)
		if defs["d-1-agg"].ScheduleStatus != enums.DeferStatusRejected {
			t.Fatalf("4MiB cap must persist Rejected sentinel: %+v", defs["d-1-agg"])
		}
		for i := 2; i < consts.MaxDefersPerRun; i++ {
			if err := testSaveDefer(ctx, eng, id, statev2.Defer{FnSlug: "fn", HashedID: fmt.Sprintf("d-%d", i), ScheduleStatus: enums.DeferStatusAfterRun, Input: json.RawMessage(`"x"`)}); err != nil {
				t.Fatalf("SaveDefer d-%d: %v", i, err)
			}
		}
		if err := testSaveDefer(ctx, eng, id, statev2.Defer{FnSlug: "fn", HashedID: "d-21", ScheduleStatus: enums.DeferStatusAfterRun, Input: json.RawMessage(`"x"`)}); !errors.Is(err, statestore.ErrLimitExceeded) {
			t.Fatalf("SaveDefer 21st err = %v, want ErrDeferLimitExceeded", err)
		}
		defs, _ = testLoadDefers(ctx, eng, id)
		if _, exists := defs["d-21"]; exists {
			t.Fatalf("20-count cap must NOT write sentinel")
		}

		// ClaimFinalization token fencing after 24h expiry.
		finMD := statev2.Metadata{ID: id, Config: statev2.Config{Idempotency: "scylla-fence"}}
		c1, err := testClaim(ctx, eng, finMD)
		if err != nil || !c1.Claimed() {
			t.Fatalf("Claim 1 failed: (%v, %v)", c1.Claimed(), err)
		}
		clock.Advance(consts.FunctionIdempotencyPeriod + time.Second)
		c2, err := testClaim(ctx, eng, finMD)
		if err != nil || !c2.Claimed() {
			t.Fatalf("Claim 2 after 24h expiry failed: (%v, %v)", c2.Claimed(), err)
		}
		// Late release of c1 must NOT release c2.
		_ = c1.Release(ctx)
		c3, _ := testClaim(ctx, eng, finMD)
		if c3.Claimed() {
			t.Fatalf("late c1.Release clobbered c2")
		}
		_ = c2.Release(ctx)

		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})

	t.Run("OptionsWiringTombstoneHookAndOverflowCap", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9103)
		var allowReclaim atomic.Bool
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(12<<20),
			WithMaxRuns(16),
			WithNumSprigs(1),
			WithTombstoneTTL(time.Second),
			WithMaxIdemEntries(256),
			WithMaxClaimEntries(256),
			WithMaxOverflowBytes(4<<20), // allow at most 1 x 4 MB overflow slab
			WithPreFault(true),
			WithCanReclaimTombstone(func(_ uint32, _ *RunIndexEntry) bool {
				return allowReclaim.Load()
			}),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: rng.NewUUID(),
			Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{ID: id, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"opt/evt"}`)},
		}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		// 5 MiB jumbo step needs 2 x 4 MB overflow slabs, exceeding WithMaxOverflowBytes(4 MiB) -> ErrOutOfMemory!
		jumbo5M := bytes.Repeat([]byte("O"), 5*1024*1024)
		jumbo5M[0], jumbo5M[len(jumbo5M)-1] = '"', '"'
		if _, err := eng.SaveStep(ctx, id, "over-cap", jumbo5M, 0, ""); !errors.Is(err, ErrOutOfMemory) {
			t.Fatalf("SaveStep exceeding MaxOverflowBytes err = %v, want ErrOutOfMemory", err)
		}
		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		// Advance past both 24h idem TTL and 1s tombstone TTL; while CanReclaimTombstone returns false,
		// recreating the exact RunID must still be blocked by the pinned tombstone!
		clock.Advance(consts.FunctionIdempotencyPeriod + 5*time.Second)
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{ID: id, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"opt/evt"}`)},
		}); !errors.Is(err, statestore.ErrTombstoned) {
			t.Fatalf("Create while tombstone pinned err = %v, want ErrIdentifierTombstone", err)
		}
		// Once CanReclaimTombstone permits reclamation, Create succeeds cleanly!
		allowReclaim.Store(true)
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{ID: id, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   []json.RawMessage{json.RawMessage(`{"name":"opt/evt"}`)},
		}); err != nil {
			t.Fatalf("Create after unpinning tombstone err = %v, want nil", err)
		}
		if err := eng.Delete(ctx, id); err != nil {
			t.Fatalf("Delete 2: %v", err)
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})
}

// TestEngineFullFieldRoundTrip populates EVERY field of Metadata.Config,
// InboxWait, and Defer (including 64-bit ints and enum values > 255) and
// verifies exact field-by-field equality after both Create+mutations and Migrate.
func TestEngineFullFieldRoundTrip(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 1, 8, 30, 15, 123_000_000, time.UTC))
	rng := sim.NewRand(10001)
	eng, err := New(WithClock(clock), WithArenaBytes(32<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}

	var fnVer, reqVer, maxAtt, batchMax int
	if strconv.IntSize >= 64 {
		base := int(uint64(1) << 31)
		fnVer = base + 5
		reqVer = base + 7
		maxAtt = base + 9
		batchMax = base + 11
	} else {
		fnVer = 1005
		reqVer = 1007
		maxAtt = 1009
		batchMax = 1011
	}

	batchID := rng.NewULID(uint64(clock.NowMS()))
	origRunID := rng.NewULID(uint64(clock.NowMS()) - 1000)
	replayID := rng.NewUUID()
	prio := int64(-9876543210)
	evtIDs := []ulid.ULID{
		rng.NewULID(uint64(clock.NowMS()) - 3),
		rng.NewULID(uint64(clock.NowMS()) - 2),
		rng.NewULID(uint64(clock.NowMS()) - 1),
	}
	startedAt := clock.Now().Add(-5 * time.Second).Truncate(time.Millisecond)
	scheduledAt := clock.Now().Add(-10 * time.Second).Truncate(time.Millisecond)
	ccks := []statev2.CustomConcurrency{
		{Key: "acct:user-1", Hash: "hash-a", Limit: 5},
		{Key: "acct:plan-pro", Hash: "hash-b", Limit: 20},
	}
	sems := []constraintapi.Semaphore{
		{ID: "sem-alpha", Weight: 3},
		{ID: "sem-beta", Weight: 7},
	}
	cfgCtx := map[string]any{
		"env":    "prod",
		"nested": map[string]any{"k": "v", "num": float64(42)},
	}

	wantCfg := *statev2.InitConfig(&statev2.Config{
		FunctionVersion:       fnVer,
		SpanID:                "0123456789abcdef",
		EventIDs:              evtIDs,
		BatchID:               &batchID,
		ReplayID:              &replayID,
		OriginalRunID:         &origRunID,
		PriorityFactor:        &prio,
		CustomConcurrencyKeys: ccks,
		Semaphores:            sems,
		Context:               cfgCtx,
		RequestVersion:        reqVer,
		Idempotency:           "full-roundtrip-idem",
		StartedAt:             startedAt,
		ScheduledAt:           scheduledAt,
		HasAI:                 true,
		ForceStepPlan:         true,
	})

	created, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:      id,
			Config:  wantCfg,
			Metrics: statev2.RunMetrics{MetadataSize: 512},
		},
		Events: []json.RawMessage{
			json.RawMessage(`{"name":"full/evt","seq":1}`),
			json.RawMessage(`{"name":"full/evt","seq":2}`),
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	wantWait := statev2.InboxWait{
		ID:                  "wait-full",
		Inbox:               "ibx-full",
		Seen:                "seen-step-0",
		Incoming:            "incoming-expr",
		GroupID:             "grp-42",
		Timer:               true,
		ParallelMode:        enums.ParallelMode(257),
		ParallelCoalesceKey: "pck-full",
		MaxAttempts:         &maxAtt,
		Batch: &statev2.InboxBatch{
			Max:    &batchMax,
			Drain:  true,
			Unread: true,
		},
	}
	if err := eng.SavePending(ctx, id, []string{"wait-full", "other-pend"}); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	if _, err := testRecordInboxWait(ctx, eng, id, wantWait); err != nil {
		t.Fatalf("RecordInboxWait: %v", err)
	}

	wantDefer := statev2.Defer{
		FnSlug:         "app-full-fn",
		HashedID:       "def-full-255",
		ScheduleStatus: enums.DeferStatus(255),
		Input:          json.RawMessage(`{"payload":"defer-input","n":255}`),
		Meta:           json.RawMessage(`{"trace":"abc","depth":3}`),
	}
	if err := testSaveDefer(ctx, eng, id, wantDefer); err != nil {
		t.Fatalf("SaveDefer: %v", err)
	}

	assertRunFields := func(label string, targetID statev2.ID, expectIdem string) {
		t.Helper()
		md, err := eng.LoadMetadata(ctx, targetID)
		if err != nil {
			t.Fatalf("%s LoadMetadata: %v", label, err)
		}
		if md.ID != targetID {
			t.Fatalf("%s ID = %+v, want %+v", label, md.ID, targetID)
		}
		got := md.Config
		if got.FunctionVersion != fnVer ||
			got.RequestVersion != reqVer ||
			got.SpanID != wantCfg.SpanID ||
			got.Idempotency != expectIdem ||
			got.HasAI != wantCfg.HasAI ||
			got.ForceStepPlan != wantCfg.ForceStepPlan ||
			!got.StartedAt.Equal(startedAt) ||
			!got.ScheduledAt.Equal(scheduledAt) ||
			!reflect.DeepEqual(got.EventIDs, evtIDs) ||
			got.BatchID == nil || *got.BatchID != batchID ||
			got.ReplayID == nil || *got.ReplayID != replayID ||
			got.OriginalRunID == nil || *got.OriginalRunID != origRunID ||
			got.PriorityFactor == nil || *got.PriorityFactor != prio ||
			!reflect.DeepEqual(got.CustomConcurrencyKeys, ccks) ||
			!reflect.DeepEqual(got.Semaphores, sems) ||
			!reflect.DeepEqual(got.Context, cfgCtx) {
			t.Fatalf("%s Config mismatch:\ngot  = %+v\nwant = %+v", label, got, wantCfg)
		}

		iw, err := testLoadInboxWaits(ctx, eng, targetID)
		if err != nil {
			t.Fatalf("%s LoadInboxWaits: %v", label, err)
		}
		if len(iw.Waits) != 1 || !reflect.DeepEqual(iw.Waits[0], wantWait) {
			t.Fatalf("%s InboxWait mismatch:\ngot  = %+v\nwant = %+v", label, iw.Waits, wantWait)
		}

		defs, err := testLoadDefers(ctx, eng, targetID)
		if err != nil {
			t.Fatalf("%s LoadDefers: %v", label, err)
		}
		gotDef, ok := defs[wantDefer.HashedID]
		if !ok || !reflect.DeepEqual(gotDef, wantDefer) {
			t.Fatalf("%s Defer mismatch:\ngot  = %+v\nwant = %+v", label, gotDef, wantDefer)
		}
		dm, err := testLoadDefersMeta(ctx, eng, targetID)
		if err != nil {
			t.Fatalf("%s LoadDefersMeta: %v", label, err)
		}
		if dm[wantDefer.HashedID].ScheduleStatus != enums.DeferStatus(255) ||
			!bytes.Equal(dm[wantDefer.HashedID].Meta, wantDefer.Meta) {
			t.Fatalf("%s DeferMeta mismatch: %+v", label, dm[wantDefer.HashedID])
		}
	}

	if created.Metadata.Config.FunctionVersion != fnVer || created.Metadata.Config.RequestVersion != reqVer {
		t.Fatalf("Create returned wrong 64-bit versions: %+v", created.Metadata.Config)
	}
	assertRunFields("after-Create", id, wantCfg.Idempotency)

	// Migrate full snapshot into a brand-new RunID and verify identical field-by-field equality.
	srcState, err := eng.LoadState(ctx, id)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	srcStack, _ := eng.LoadStack(ctx, id)
	srcPend, _ := eng.LoadPending(ctx, id)
	srcDefs, _ := testLoadDefers(ctx, eng, id)
	srcIW, _ := testLoadInboxWaits(ctx, eng, id)

	migID := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS()) + 50),
		FunctionID: id.FunctionID,
		Tenant:     id.Tenant,
	}
	migMD := srcState.Metadata
	migMD.ID = migID
	migMD.Config.Idempotency = "full-roundtrip-migrated"
	if err := testMigrate(ctx, eng, statev2.MigrateState{
		Metadata:     migMD,
		Events:       srcState.Events,
		Steps:        srcState.Steps,
		Stack:        srcStack,
		PendingSteps: srcPend,
		Defers:       srcDefs,
		InboxWaits:   srcIW,
	}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	assertRunFields("after-Migrate", migID, "full-roundtrip-migrated")

	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete id: %v", err)
	}
	if err := eng.Delete(ctx, migID); err != nil {
		t.Fatalf("Delete migID: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineStepsAfterOver4MiBSpannedStep verifies that normal steps AND a
// second >4 MiB spanned step appended after a 5 MiB spanned step round-trip
// cleanly across LoadSteps, LoadStepsWithIDs, LoadStack, and VisitStepChunks
// with zero leaked chunks on Delete.
func TestEngineStepsAfterOver4MiBSpannedStep(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(10002)
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(64<<20),
		WithMaxOverflowBytes(32<<20),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
	}
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"spanned/after"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	makePayload := func(size int, fill byte) []byte {
		b := bytes.Repeat([]byte{fill}, size)
		b[0], b[len(b)-1] = '"', '"'
		return b
	}

	wantSteps := make(map[string][]byte)
	var wantStack []string
	save := func(sid string, data []byte) {
		t.Helper()
		if _, err := eng.SaveStep(ctx, id, sid, data, 0, ""); err != nil {
			t.Fatalf("SaveStep(%s, %d bytes): %v", sid, len(data), err)
		}
		wantSteps[sid] = data
		wantStack = append(wantStack, sid)
	}

	// 1. First 5 MiB spanned step.
	save("spanned-1", makePayload(5*1024*1024, 'A'))
	// 2. Five normal steps after the spanned step.
	for i := 0; i < 5; i++ {
		save(fmt.Sprintf("norm-%d", i), makePayload(16*1024+i*512, byte('b'+i)))
	}
	// 3. Second 5 MiB spanned step.
	save("spanned-2", makePayload(5*1024*1024+1234, 'Z'))

	gotStack, err := eng.LoadStack(ctx, id)
	if err != nil || !reflect.DeepEqual(gotStack, wantStack) {
		t.Fatalf("LoadStack = (%v, %v), want %v", gotStack, err, wantStack)
	}

	gotAll, err := eng.LoadSteps(ctx, id)
	if err != nil || len(gotAll) != len(wantSteps) {
		t.Fatalf("LoadSteps len=%d err=%v, want %d", len(gotAll), err, len(wantSteps))
	}
	for sid, want := range wantSteps {
		if !bytes.Equal(gotAll[sid], want) {
			t.Fatalf("LoadSteps[%s] mismatch (got len=%d, want len=%d)", sid, len(gotAll[sid]), len(want))
		}
	}

	gotByID, err := eng.LoadStepsWithIDs(ctx, id, wantStack)
	if err != nil || len(gotByID) != len(wantSteps) {
		t.Fatalf("LoadStepsWithIDs len=%d err=%v, want %d", len(gotByID), err, len(wantSteps))
	}
	for sid, want := range wantSteps {
		if !bytes.Equal(gotByID[sid], want) {
			t.Fatalf("LoadStepsWithIDs[%s] mismatch", sid)
		}
	}

	// VisitStepChunks must traverse all spanned + normal chunks with exact framed byte count.
	wantFramedBytes := 0
	for sid, data := range wantSteps {
		wantFramedBytes += stepFrameSize(sid, data)
	}
	gotFramedBytes := 0
	chunksVisited := 0
	if err := eng.VisitStepChunks(id.RunID, func(_ []byte, used int) error {
		chunksVisited++
		gotFramedBytes += used - chunkHeaderSize
		return nil
	}); err != nil {
		t.Fatalf("VisitStepChunks: %v", err)
	}
	if chunksVisited < 5 || gotFramedBytes != wantFramedBytes {
		t.Fatalf("VisitStepChunks chunks=%d framedBytes=%d, want >=5 chunks and %d bytes",
			chunksVisited, gotFramedBytes, wantFramedBytes)
	}

	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineLargePendingSetRemoval verifies multi-chunk external Pending sets
// (~10 KB across multiple 4 KB chunks) support in-place removal from start,
// middle, and end via SaveStep with exact LoadPending results and 0 leaks.
func TestEngineLargePendingSetRemoval(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(10003)
	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
	}
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"pend/large"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	const total = 500
	expected := make(map[string]struct{}, total)
	pending := make([]string, total)
	for i := 0; i < total; i++ {
		// 20-byte IDs => ~11 KB encoded across multiple chunks.
		sid := fmt.Sprintf("pending-step-id-%04d", i)
		pending[i] = sid
		expected[sid] = struct{}{}
	}
	if err := eng.SavePending(ctx, id, pending); err != nil {
		t.Fatalf("SavePending(500): %v", err)
	}

	// Confirm pending spilled out of HeadChunk to an external PendingHandle.
	ent, ok := eng.IndexLookup(id.RunID)
	if !ok {
		t.Fatalf("IndexLookup missing")
	}
	headChunk, err := eng.alloc.Slice(SlabHandle(ent.HotHandle))
	if err != nil {
		t.Fatalf("Slice head: %v", err)
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		t.Fatalf("decodeHotRunHeader: %v", err)
	}
	if hdr.PendingHandle == InvalidHandle {
		t.Fatalf("expected 500 pending IDs (~11 KB) to use external PendingHandle")
	}

	removeTargets := []string{
		"pending-step-id-0000", // start
		"pending-step-id-0001", // start+1
		"pending-step-id-0249", // middle
		"pending-step-id-0250", // middle+1
		"pending-step-id-0498", // end-1
		"pending-step-id-0499", // end
	}
	for _, sid := range removeTargets {
		hasPend, err := eng.SaveStep(ctx, id, sid, []byte(`{"done":true}`), 0, "")
		if err != nil || !hasPend {
			t.Fatalf("SaveStep(%s) = (%v, %v), want (true, nil)", sid, hasPend, err)
		}
		delete(expected, sid)

		got, err := eng.LoadPending(ctx, id)
		if err != nil {
			t.Fatalf("LoadPending after removing %s: %v", sid, err)
		}
		want := make([]string, 0, len(expected))
		for k := range expected {
			want = append(want, k)
		}
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("LoadPending mismatch after removing %s: got len=%d, want len=%d", sid, len(got), len(want))
		}
	}

	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineEventsNormalizationAndNilCases verifies byte-for-byte parity with
// production redis_state.MustRunServiceV2 on unsorted keys, floats (1.0),
// huge numbers, Events: nil, and invalid nil/empty event elements.
func TestEngineEventsNormalizationAndNilCases(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(10004)

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	if err != nil {
		t.Fatalf("rueidis.NewClient: %v", err)
	}
	t.Cleanup(rc.Close)

	unsharded := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	sharded := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
		UnshardedClient:        unsharded,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        redis_state.StateDefaultKey,
		QueueDefaultKey:        redis_state.QueueDefaultKey,
		FnRunIsSharded:         redis_state.AlwaysShardOnRun,
	})
	mgr, err := redis_state.New(ctx, redis_state.WithShardedClient(sharded))
	if err != nil {
		t.Fatalf("redis_state.New: %v", err)
	}
	redisSvc := redis_state.MustRunServiceV2(mgr)

	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	newID := func() statev2.ID {
		return statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: rng.NewUUID(),
			Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
		}
	}

	// 1. Unsorted keys + whitespace + 1.0 + huge float: Engine preserves raw JSON
	// verbatim on the zero-copy hot path while matching Redis semantically, and
	// computes EventSize/StateSize directly from the stored raw payload bytes.
	id1 := newID()
	trickyEvent := json.RawMessage(`{
		"z": 1.0,
		"huge": 123456789012345678901234567890,
		"nested": { "b": 2.0, "a": "x<y>&z" },
		"a": "first"
	}`)
	cs1 := statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id1,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 1,
				RequestVersion:  consts.RequestVersionUnknown,
				ScheduledAt:     clock.Now(),
			}),
		},
		Events: []json.RawMessage{trickyEvent},
	}
	_, rErr := redisSvc.Create(ctx, cs1)
	eSt1, eErr := testCreate(ctx, eng, cs1)
	if rErr != nil || eErr != nil {
		t.Fatalf("Create tricky event: redis=%v engine=%v", rErr, eErr)
	}
	rEvts1, _ := redisSvc.LoadEvents(ctx, id1)
	eEvts1, _ := eng.LoadEvents(ctx, id1)
	if len(rEvts1) != 1 || len(eEvts1) != 1 {
		t.Fatalf("LoadEvents count mismatch: redis=%d engine=%d", len(rEvts1), len(eEvts1))
	}
	if !bytes.Equal(eEvts1[0], trickyEvent) || !bytes.Equal(eSt1.Events[0], trickyEvent) {
		t.Fatalf("Engine did not preserve valid raw event verbatim:\ngot  = %s\nwant = %s", eEvts1[0], trickyEvent)
	}
	var rVal, eVal any
	if err := json.Unmarshal(rEvts1[0], &rVal); err != nil {
		t.Fatalf("unmarshal redis event: %v", err)
	}
	if err := json.Unmarshal(eEvts1[0], &eVal); err != nil {
		t.Fatalf("unmarshal engine event: %v", err)
	}
	if !reflect.DeepEqual(rVal, eVal) {
		t.Fatalf("LoadEvents JSON semantic mismatch:\nredis  = %s\nengine = %s", rEvts1[0], eEvts1[0])
	}
	wantRawEventSize := 2 + len(trickyEvent)
	eMD1, _ := eng.LoadMetadata(ctx, id1)
	if eMD1.Metrics.EventSize != wantRawEventSize || eMD1.Metrics.StateSize != wantRawEventSize ||
		eSt1.Metadata.Metrics.EventSize != wantRawEventSize || eSt1.Metadata.Metrics.StateSize != wantRawEventSize {
		t.Fatalf("Engine raw EventSize/StateSize mismatch: loaded=%+v created=%+v, want %d",
			eMD1.Metrics, eSt1.Metadata.Metrics, wantRawEventSize)
	}

	// 2. Events: nil loads as non-nil []json.RawMessage{} with EventSize == 2.
	idNil := newID()
	csNil := statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     idNil,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: nil,
	}
	rStNil, rErr := redisSvc.Create(ctx, csNil)
	eStNil, eErr := testCreate(ctx, eng, csNil)
	if rErr != nil || eErr != nil {
		t.Fatalf("Create(Events: nil): redis=%v engine=%v", rErr, eErr)
	}
	if eStNil.Metadata.Metrics.EventSize != 2 || rStNil.Metadata.Metrics.EventSize != 2 {
		t.Fatalf("EventSize(nil) redis=%d engine=%d, want 2", rStNil.Metadata.Metrics.EventSize, eStNil.Metadata.Metrics.EventSize)
	}
	eEvtsNil, err := eng.LoadEvents(ctx, idNil)
	if err != nil || eEvtsNil == nil || len(eEvtsNil) != 0 {
		t.Fatalf("LoadEvents(nil) = (%#v, %v), want non-nil empty slice", eEvtsNil, err)
	}

	// 3. Events: nil element, empty element, and invalid JSON are rejected with an error.
	idBad := newID()
	for _, badEvts := range [][]json.RawMessage{{nil}, {json.RawMessage{}}, {json.RawMessage(`{invalid`)}} {
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{ID: idBad, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   badEvts,
		}); err == nil {
			t.Fatalf("Create(Events=%#v) = nil, want error", badEvts)
		}
		if err := testMigrate(ctx, eng, statev2.MigrateState{
			Metadata: statev2.Metadata{ID: idBad, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   badEvts,
		}); err == nil {
			t.Fatalf("Migrate(Events=%#v) = nil, want error", badEvts)
		}
	}

	_ = eng.Delete(ctx, id1)
	_ = eng.Delete(ctx, idNil)
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineMigrateKeyChangeDeleteNoResurrection checks that Delete tombstones
// every key that a run had.  after a Migrate or a chain of Migrates to new
// keys, a Create with an earlier key returns ErrIdentifierTombstone and does
// not bring the deleted run back.  runs that got their key only from Migrate,
// explicit or empty, behave the same.
func TestEngineMigrateKeyChangeDeleteNoResurrection(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(10005)
	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct := rng.NewUUID()
	env := rng.NewUUID()
	app := rng.NewUUID()
	fn := rng.NewUUID()
	makeID := func() statev2.ID {
		return statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
	}
	makeCS := func(id statev2.ID, idem string) statev2.CreateState {
		return statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					Idempotency:     idem,
				}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"mkey/evt"}`)},
		}
	}

	// 1. Create(r1, "K") -> Migrate(r1, "K2") -> Delete(r1) -> +6m -> Create(r2, "K").
	r1 := makeID()
	st1, err := testCreate(ctx, eng, makeCS(r1, "K"))
	if err != nil {
		t.Fatalf("Create r1: %v", err)
	}
	migMD := st1.Metadata
	migMD.Config.Idempotency = "K2"
	if err := testMigrate(ctx, eng, statev2.MigrateState{Metadata: migMD, Events: st1.Events}); err != nil {
		t.Fatalf("Migrate r1 K->K2: %v", err)
	}
	// While r1 is still live, Create(r2, "K") must still return ErrIdentifierExists with r1!
	if dupSt, err := testCreate(ctx, eng, makeCS(makeID(), "K")); !errors.Is(err, statestore.ErrAlreadyExists) || dupSt.Metadata.ID.RunID != r1.RunID {
		t.Fatalf("Create(r2, K) while live = (%v, %v), want (%v, ErrIdentifierExists)", dupSt.Metadata.ID.RunID, err, r1.RunID)
	}
	if err := eng.Delete(ctx, r1); err != nil {
		t.Fatalf("Delete r1: %v", err)
	}
	// Advance past 5-minute RunIndex tombstone retention (still well within 24h idem TTL).
	clock.Advance(6 * time.Minute)

	r2 := makeID()
	tombSt, err := testCreate(ctx, eng, makeCS(r2, "K"))
	if !errors.Is(err, statestore.ErrTombstoned) || tombSt.Metadata.ID.RunID != r1.RunID {
		t.Fatalf("Create(r2, K) after Migrate+Delete+6m = (%v, %v), want (%v, ErrIdentifierTombstone)",
			tombSt.Metadata.ID.RunID, err, r1.RunID)
	}
	_ = tombSt.Metadata.Config.EventID()
	if ex, _ := eng.Exists(ctx, r1); ex {
		t.Fatalf("Exists(r1) = true after Create(r2, K); deleted run r1 was resurrected!")
	}
	if ex, _ := eng.Exists(ctx, r2); ex {
		t.Fatalf("Exists(r2) = true, want false")
	}
	// New key "K2" must ALSO return ErrIdentifierTombstone, while recreating r1
	// with a brand-new key "K3" is allowed (Redis & sim.Oracle parity).
	if _, err := testCreate(ctx, eng, makeCS(makeID(), "K2")); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("Create(K2) after Delete+6m err = %v, want ErrIdentifierTombstone", err)
	}
	if _, err := testCreate(ctx, eng, makeCS(r1, "K3")); err != nil {
		t.Fatalf("Create(r1, K3) after Delete+6m err = %v, want nil", err)
	}
	if err := eng.Delete(ctx, r1); err != nil {
		t.Fatalf("Delete recreated r1: %v", err)
	}

	// 2. Chained Migrate key changes (A -> B -> C) -> Delete -> +6m:
	//    - "chain-A" (registered by Create) and "chain-C" (current key at Delete) are tombstoned.
	//    - "chain-B" (transient Migrate key never registered in idemStore and overwritten
	//      before Delete) must NOT be claimed or tombstoned by rc.
	rc := makeID()
	stC, err := testCreate(ctx, eng, makeCS(rc, "chain-A"))
	if err != nil {
		t.Fatalf("Create chain-A: %v", err)
	}
	for _, nextK := range []string{"chain-B", "chain-C"} {
		m := stC.Metadata
		m.Config.Idempotency = nextK
		if err := testMigrate(ctx, eng, statev2.MigrateState{Metadata: m, Events: stC.Events}); err != nil {
			t.Fatalf("Migrate %s: %v", nextK, err)
		}
	}
	if err := eng.Delete(ctx, rc); err != nil {
		t.Fatalf("Delete chain: %v", err)
	}
	clock.Advance(6 * time.Minute)
	for _, k := range []string{"chain-A", "chain-C"} {
		if _, err := testCreate(ctx, eng, makeCS(makeID(), k)); !errors.Is(err, statestore.ErrTombstoned) {
			t.Fatalf("Create(%s) after chained Migrate+Delete+6m err = %v, want ErrIdentifierTombstone", k, err)
		}
	}
	if _, err := testCreate(ctx, eng, makeCS(makeID(), "chain-B")); err != nil {
		t.Fatalf("Create(chain-B) after transient Migrate overwrite err = %v, want nil", err)
	}

	// 3. Migrated-only runs (never created via Create) -> Delete -> +6m -> ErrIdentifierTombstone.
	rmExp := makeID()
	if err := testMigrate(ctx, eng, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     rmExp,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "mig-only-exp"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"mig/only"}`)},
	}); err != nil {
		t.Fatalf("Migrate rmExp: %v", err)
	}
	rmEmpty := makeID()
	if err := testMigrate(ctx, eng, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     rmEmpty,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"mig/empty"}`)},
	}); err != nil {
		t.Fatalf("Migrate rmEmpty: %v", err)
	}
	if err := eng.Delete(ctx, rmExp); err != nil {
		t.Fatalf("Delete rmExp: %v", err)
	}
	if err := eng.Delete(ctx, rmEmpty); err != nil {
		t.Fatalf("Delete rmEmpty: %v", err)
	}
	clock.Advance(6 * time.Minute)

	if st, err := testCreate(ctx, eng, makeCS(makeID(), "mig-only-exp")); !errors.Is(err, statestore.ErrTombstoned) || st.Metadata.ID.RunID != rmExp.RunID {
		t.Fatalf("Create(mig-only-exp) after Delete+6m = (%v, %v), want (%v, ErrIdentifierTombstone)",
			st.Metadata.ID.RunID, err, rmExp.RunID)
	}
	if st, err := testCreate(ctx, eng, makeCS(rmEmpty, "")); !errors.Is(err, statestore.ErrTombstoned) || st.Metadata.ID.RunID != rmEmpty.RunID {
		t.Fatalf("Create(rmEmpty, '') after Delete+6m = (%v, %v), want (%v, ErrIdentifierTombstone)",
			st.Metadata.ID.RunID, err, rmEmpty.RunID)
	}

	// 4. Advance past 24h TTL -> keys expire cleanly and Create succeeds.
	clock.Advance(consts.FunctionIdempotencyPeriod + time.Second)
	idFresh := makeID()
	if _, err := testCreate(ctx, eng, makeCS(idFresh, "K")); err != nil {
		t.Fatalf("Create(K) after 24h expiry: %v", err)
	}
	if err := eng.Delete(ctx, idFresh); err != nil {
		t.Fatalf("Delete idFresh: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineAuxCapacityRefusesWithoutEvictingLive fills idemStore and
// claimStore stripes with unexpired entries.  extra Create and
// ClaimFinalization calls fail with ErrIdemFull or ErrClaimFull and count in
// RejectedFull, no live entry is evicted, and no chunk or index slot leaks.
// the stores accept new entries again once the old entries expire after 24h.
func TestEngineAuxCapacityRefusesWithoutEvictingLive(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(10006)
	eng, err := New(
		WithClock(clock),
		WithArenaBytes(16<<20),
		WithMaxRuns(1024),
		WithMaxIdemEntries(64),
		WithMaxClaimEntries(64),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct := rng.NewUUID()
	env := rng.NewUUID()
	app := rng.NewUUID()
	fn := rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"aux/cap"}`)}

	// --- Part A: idemStore fail-closed ---
	// Target keys hashing into stripe 0 so the test fills a stripe to 100%
	// deterministically regardless of auxStripes count (e.g. 64 or 1024).
	idemStripeCap := len(eng.idem.stripes[0].slots)
	idemStripeKeys := make([]string, 0, idemStripeCap+8)
	for seq := 0; len(idemStripeKeys) < idemStripeCap+8; seq++ {
		k := fmt.Sprintf("idem-cap-%d", seq)
		if auxStripeIndex(explicitIdemKey(acct, k)) == 0 {
			idemStripeKeys = append(idemStripeKeys, k)
		}
	}

	type liveRec struct {
		id  statev2.ID
		key string
	}
	var created []liveRec
	var rejectedIdemKey string

	for i, key := range idemStripeKeys {
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS()) + uint64(i)),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
		_, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
			},
			Events: evt,
		})
		if errors.Is(err, ErrIdemFull) {
			if rejectedIdemKey == "" {
				rejectedIdemKey = key
			}
			// Rejected Create must NOT leave a stale RunIndex entry!
			if ex, exErr := eng.Exists(ctx, id); exErr != nil || ex {
				t.Fatalf("Exists after ErrIdemFull = (%v, %v), want (false, nil)", ex, exErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("Create %d unexpected err: %v", i, err)
		}
		created = append(created, liveRec{id: id, key: key})
	}

	if len(created) != idemStripeCap {
		t.Fatalf("created = %d, want exact stripe capacity %d", len(created), idemStripeCap)
	}
	if rejectedIdemKey == "" {
		t.Fatalf("expected ErrIdemFull rejections once stripe 0 filled (stats=%+v)", eng.IdemStats())
	}
	ist := eng.IdemStats()
	if ist.RejectedFull < 8 {
		t.Fatalf("IdemStats().RejectedFull = %d, want >= 8 (stats=%+v)", ist.RejectedFull, ist)
	}
	// Exact chunk & run conservation: rejected Creates must leak 0 chunks and 0 index entries.
	rs := eng.ResourceStats()
	if rs.LiveRuns != int64(len(created)) || rs.AllocatedHotChunks != int64(len(created)) {
		t.Fatalf("ResourceStats mismatch after ErrIdemFull: %+v, want LiveRuns=%d Chunks=%d",
			rs, len(created), len(created))
	}

	// Verify 100% of previously created unexpired keys are STILL live and return ErrIdentifierExists.
	for _, rec := range created {
		dupID := rec.id
		dupID.RunID = rng.NewULID(uint64(clock.NowMS()) + 99999)
		st, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     dupID,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: rec.key}),
			},
			Events: evt,
		})
		if !errors.Is(err, statestore.ErrAlreadyExists) || st.Metadata.ID.RunID != rec.id.RunID {
			t.Fatalf("existing unexpired key %q was evicted! Create = (%v, %v), want (%v, ErrIdentifierExists)",
				rec.key, st.Metadata.ID.RunID, err, rec.id.RunID)
		}
	}

	// --- Part B: claimStore fail-closed ---
	claimStripeCap := len(eng.claims.stripes[0].slots)
	claimStripeKeys := make([]string, 0, claimStripeCap+8)
	for seq := 0; len(claimStripeKeys) < claimStripeCap+8; seq++ {
		k := fmt.Sprintf("claim-cap-%d", seq)
		if auxStripeIndex(explicitClaimKey(acct, k)) == 0 {
			claimStripeKeys = append(claimStripeKeys, k)
		}
	}

	var claimedMDs []statev2.Metadata
	var rejectedClaimMD statev2.Metadata
	hasRejectedClaim := false

	for i, key := range claimStripeKeys {
		md := statev2.Metadata{
			ID: statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS()) + uint64(i)),
				FunctionID: fn,
				Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
			},
			Config: statev2.Config{Idempotency: key},
		}
		c, err := testClaim(ctx, eng, md)
		if errors.Is(err, ErrClaimFull) {
			if c.Claimed() {
				t.Fatalf("ClaimFinalization returned Claimed()==true with ErrClaimFull")
			}
			if !hasRejectedClaim {
				rejectedClaimMD = md
				hasRejectedClaim = true
			}
			continue
		}
		if err != nil || !c.Claimed() {
			t.Fatalf("ClaimFinalization %d = (%v, %v), want (true, nil)", i, c.Claimed(), err)
		}
		claimedMDs = append(claimedMDs, md)
	}
	if len(claimedMDs) != claimStripeCap {
		t.Fatalf("claimed = %d, want exact stripe capacity %d", len(claimedMDs), claimStripeCap)
	}
	if !hasRejectedClaim {
		t.Fatalf("expected ErrClaimFull rejections once stripe 0 filled (stats=%+v)", eng.ClaimStats())
	}
	if cst := eng.ClaimStats(); cst.RejectedFull < 8 {
		t.Fatalf("ClaimStats().RejectedFull = %d, want >= 8 (stats=%+v)", cst.RejectedFull, cst)
	}

	// Verify 100% of active unexpired claims remain held (zero double claims!).
	for _, md := range claimedMDs {
		c, err := testClaim(ctx, eng, md)
		if err != nil || c.Claimed() {
			t.Fatalf("existing unexpired claim %q was evicted! got (%v, %v), want (false, nil)",
				md.Config.Idempotency, c.Claimed(), err)
		}
	}

	// --- Part C: Advance 24h + 1s -> both idemStore and claimStore sweep expired entries & succeed ---
	clock.Advance(consts.FunctionIdempotencyPeriod + time.Second)

	freshID := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: fn,
		Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
	}
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     freshID,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: rejectedIdemKey}),
		},
		Events: evt,
	}); err != nil {
		t.Fatalf("Create after 24h expiry err = %v, want nil", err)
	}
	created = append(created, liveRec{id: freshID, key: rejectedIdemKey})

	cAfter, err := testClaim(ctx, eng, rejectedClaimMD)
	if err != nil || !cAfter.Claimed() {
		t.Fatalf("ClaimFinalization after 24h expiry = (%v, %v), want (true, nil)", cAfter.Claimed(), err)
	}
	_ = cAfter.Release(ctx)

	for _, rec := range created {
		if err := eng.Delete(ctx, rec.id); err != nil {
			t.Fatalf("Delete %s: %v", rec.id.RunID, err)
		}
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineSqueezeBoxFuzz hammers Engine under tight memory, index, overflow,
// and aux capacities across 3 time scales (+ms, +6m, +25h), Migrate key changes,
// bimodal payloads, and ReleaseIdleMemory, asserting strict global safety
// invariants and exact quiescence conservation.
func TestEngineSqueezeBoxFuzz(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(0x50EE2E)

	eng, err := New(
		WithClock(clock),
		WithMaxRuns(64),
		WithArenaBytes(16<<20),
		WithMaxIdemEntries(256),
		WithMaxClaimEntries(256),
		WithMaxOverflowBytes(8<<20),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct := rng.NewUUID()
	env := rng.NewUUID()
	app := rng.NewUUID()
	fn := rng.NewUUID()
	ttlMS := consts.FunctionIdempotencyPeriod.Milliseconds()

	isCapacityErr := func(err error) bool {
		return errors.Is(err, ErrOutOfMemory) ||
			errors.Is(err, ErrIndexFull) ||
			errors.Is(err, ErrIdemFull) ||
			errors.Is(err, ErrClaimFull)
	}

	type idemShadow struct {
		runID       ulid.ULID
		expiresAtMS int64
		tombstoned  bool
	}
	type claimShadow struct {
		claim       statev2.FinalizationClaim
		expiresAtMS int64
	}
	type runShadow struct {
		id         statev2.ID
		live       bool
		migrated   bool
		currentKey string
		allKeys    []string
	}

	runs := make(map[ulid.ULID]*runShadow)
	var runOrder []ulid.ULID
	idemMap := make(map[string]*idemShadow)
	claimMap := make(map[string]*claimShadow)
	deletedRunExp := make(map[ulid.ULID]int64)

	const (
		ops       = 1500
		keyDomain = 48
	)

	pickKey := func() string {
		return fmt.Sprintf("sq-k-%d", rng.IntN(keyDomain))
	}

	for op := 0; op < ops; op++ {
		// 3 time scales: +ms, +6 min (past RunIndex 5m tombstone), +25h (past 24h idem/claim TTL).
		tRoll := rng.IntN(100)
		switch {
		case tRoll < 4:
			clock.Advance(25 * time.Hour)
		case tRoll < 16:
			clock.Advance(6 * time.Minute)
		default:
			clock.Advance(rng.DurationRange(time.Millisecond, 250*time.Millisecond))
		}
		nowMS := clock.NowMS()

		// Prune expired shadow entries.
		for k, s := range idemMap {
			if nowMS >= s.expiresAtMS {
				delete(idemMap, k)
			}
		}
		for k, c := range claimMap {
			if nowMS >= c.expiresAtMS {
				delete(claimMap, k)
			}
		}
		for rid, exp := range deletedRunExp {
			if nowMS >= exp {
				delete(deletedRunExp, rid)
			}
		}

		roll := rng.IntN(100)
		switch {
		case len(runOrder) == 0 || roll < 22:
			// Create with explicit key.
			key := pickKey()
			id := statev2.ID{
				RunID:      rng.NewULID(uint64(nowMS)),
				FunctionID: fn,
				Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
			}
			st, err := testCreate(ctx, eng, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     id,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: key}),
				},
				Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"op":%d,"k":%q}`, op, key))},
			})
			if isCapacityErr(err) {
				if ex, _ := eng.Exists(ctx, id); ex {
					t.Fatalf("op %d: Create capacity err=%v left live run %s", op, err, id.RunID)
				}
				continue
			}
			active := idemMap[key]
			if active != nil {
				// Global safety invariants:
				//   - Never 2 live runs for same unexpired key.
				//   - Never resurrection after Delete within 24h.
				if err == nil {
					t.Fatalf("op %d: Create(%s, key=%q) succeeded while unexpired shadow active: %+v", op, id.RunID, key, active)
				}
				if active.tombstoned {
					if !errors.Is(err, statestore.ErrTombstoned) {
						t.Fatalf("op %d: Create(tombstoned key=%q) err = %v, want ErrIdentifierTombstone", op, key, err)
					}
					if orig, ok := runs[active.runID]; ok && !orig.live {
						if ex, _ := eng.Exists(ctx, orig.id); ex {
							t.Fatalf("op %d: deleted run %s resurrected!", op, orig.id.RunID)
						}
					}
				} else if orig, ok := runs[active.runID]; ok && orig.live {
					if !errors.Is(err, statestore.ErrAlreadyExists) || st.Metadata.ID.RunID != active.runID {
						t.Fatalf("op %d: Create(live key=%q) = (%v, %v), want (%v, ErrIdentifierExists)",
							op, key, st.Metadata.ID.RunID, err, active.runID)
					}
				}
				continue
			}
			if err != nil {
				t.Fatalf("op %d: Create(%s, key=%q) unexpected err: %v", op, id.RunID, key, err)
			}
			rs := &runShadow{id: id, live: true, currentKey: key, allKeys: []string{key}}
			runs[id.RunID] = rs
			runOrder = append(runOrder, id.RunID)
			idemMap[key] = &idemShadow{runID: id.RunID, expiresAtMS: nowMS + ttlMS}

		case roll < 44:
			// SaveStep with bimodal payloads (tiny 64B or medium/large 8KB..512KB).
			rs := runs[runOrder[rng.IntN(len(runOrder))]]
			var sz int
			if rng.Chance(0.8) {
				sz = 64
			} else {
				sz = 8*1024 + rng.IntN(256*1024)
			}
			payload := bytes.Repeat([]byte("s"), sz)
			payload[0], payload[len(payload)-1] = '"', '"'
			_, err := eng.SaveStep(ctx, rs.id, fmt.Sprintf("sq-s-%d", op), payload, 0, "")
			if err != nil && !isCapacityErr(err) && !errors.Is(err, statestore.ErrNotFound) {
				t.Fatalf("op %d: SaveStep unexpected err: %v", op, err)
			}

		case roll < 54:
			// SavePending + SaveDefer.
			rs := runs[runOrder[rng.IntN(len(runOrder))]]
			if rng.Chance(0.5) {
				err := eng.SavePending(ctx, rs.id, []string{fmt.Sprintf("p-%d", op%10), fmt.Sprintf("p-%d", (op+1)%10)})
				if err != nil && !isCapacityErr(err) {
					t.Fatalf("op %d: SavePending unexpected err: %v", op, err)
				}
			} else {
				in := json.RawMessage(`{"x":1}`)
				if rng.Chance(0.15) {
					big := bytes.Repeat([]byte("d"), 256*1024)
					big[0], big[len(big)-1] = '"', '"'
					in = big
				}
				err := testSaveDefer(ctx, eng, rs.id, statev2.Defer{
					FnSlug:         "sq-fn",
					HashedID:       fmt.Sprintf("d-%d", op%25),
					ScheduleStatus: enums.DeferStatusAfterRun,
					Input:          in,
				})
				if err != nil && !isCapacityErr(err) && !errors.Is(err, statestore.ErrNotFound) &&
					!errors.Is(err, statestore.ErrLimitExceeded) && !errors.Is(err, statestore.ErrAggregateExceeded) {
					t.Fatalf("op %d: SaveDefer unexpected err: %v", op, err)
				}
			}

		case roll < 68:
			// Migrate overwriting an existing live or tombstoned run with a changed key!
			rs := runs[runOrder[rng.IntN(len(runOrder))]]
			newKey := pickKey()
			migMD := statev2.Metadata{
				ID: rs.id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 2,
					Idempotency:     newKey,
				}),
			}
			err := testMigrate(ctx, eng, statev2.MigrateState{
				Metadata: migMD,
				Events:   []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"mig":%d}`, op))},
			})
			if isCapacityErr(err) {
				continue
			}
			if err != nil {
				t.Fatalf("op %d: Migrate unexpected err: %v", op, err)
			}
			if rs.live && rs.currentKey != "" && rs.currentKey != newKey {
				rs.allKeys = append(rs.allKeys, newKey)
			} else if !rs.live {
				// Revived tombstoned run with fresh key list.
				rs.allKeys = []string{newKey}
				delete(deletedRunExp, rs.id.RunID)
			}
			rs.live = true
			rs.migrated = true
			rs.currentKey = newKey

		case roll < 82:
			// Delete a run and update shadow tombstones.
			rs := runs[runOrder[rng.IntN(len(runOrder))]]
			if err := eng.Delete(ctx, rs.id); err != nil {
				t.Fatalf("op %d: Delete unexpected err: %v", op, err)
			}
			if rs.live {
				rs.live = false
				tombAny := false
				for _, k := range rs.allKeys {
					if cur, ok := idemMap[k]; ok && cur.runID == rs.id.RunID {
						cur.tombstoned = true
						tombAny = true
					} else if rs.migrated && !ok {
						// Best-effort tombstone on migrated key; only track if idemStore actually stored it.
						if ent, _ := testLookupIdem(ctx, eng, rs.id, k); ent != nil && ent.RunID == rs.id.RunID && ent.IsTombstone {
							idemMap[k] = &idemShadow{runID: rs.id.RunID, expiresAtMS: nowMS + ttlMS, tombstoned: true}
						}
					}
				}
				if rs.migrated || tombAny {
					deletedRunExp[rs.id.RunID] = nowMS + ttlMS
				}
			}

		case roll < 96:
			// ClaimFinalization / Release invariant: NEVER 2 active claims for same unexpired key.
			ck := fmt.Sprintf("sq-claim-%d", rng.IntN(keyDomain))
			if existing, ok := claimMap[ck]; ok && rng.Chance(0.35) {
				if err := existing.claim.Release(ctx); err != nil {
					t.Fatalf("op %d: Claim.Release: %v", op, err)
				}
				delete(claimMap, ck)
				continue
			}
			md := statev2.Metadata{
				ID: statev2.ID{
					RunID:      rng.NewULID(uint64(nowMS)),
					FunctionID: fn,
					Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
				},
				Config: statev2.Config{Idempotency: ck},
			}
			c, err := testClaim(ctx, eng, md)
			if isCapacityErr(err) {
				if c.Claimed() {
					t.Fatalf("op %d: ClaimFinalization returned Claimed()==true with %v", op, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("op %d: ClaimFinalization unexpected err: %v", op, err)
			}
			if _, held := claimMap[ck]; held {
				if c.Claimed() {
					t.Fatalf("op %d: DOUBLE CLAIM on unexpired key %q!", op, ck)
				}
			} else {
				if !c.Claimed() {
					t.Fatalf("op %d: expected ClaimFinalization(%q) to succeed", op, ck)
				}
				claimMap[ck] = &claimShadow{claim: c, expiresAtMS: nowMS + ttlMS}
			}

		default:
			// Periodically exercise ReleaseIdleMemory under PoisonOnFree.
			_ = eng.ReleaseIdleMemory(1)
		}
	}

	// Quiescence cleanup: delete all runs and assert 0 leaked chunks / live runs.
	for _, rid := range runOrder {
		if err := eng.Delete(ctx, runs[rid].id); err != nil {
			t.Fatalf("quiescence Delete(%s): %v", rid, err)
		}
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineVsRedisDirectFuzz runs a multi-seed (3 seeds x 250 ops) direct
// Engine vs redis_state.MustRunServiceV2 (miniredis) differential fuzzer with
// realistic multi-key JSON payloads (unsorted keys, floats 1.0, nested objects,
// EventIDs, CustomConcurrencyKeys, Inbox batch/coalesce/escaped JSON, Defers,
// Pending, ConsumePause, UpdateMetadata, IncrementMetadataSize pos/neg,
// ClaimFinalization, Migrate, Delete) — NO Oracle and NO RedisCompatMode.
func TestEngineVsRedisDirectFuzz(t *testing.T) {
	seeds := []uint64{101, 20260401, 0xFEEDFACE}
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			ctx := context.Background()
			clock := sim.NewSimClock(time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
			rng := sim.NewRand(seed)

			mr, err := miniredis.Run()
			if err != nil {
				t.Fatalf("miniredis.Run: %v", err)
			}
			t.Cleanup(mr.Close)
			clock.OnAdvance(func(d time.Duration) {
				mr.FastForward(d)
			})

			rc, err := rueidis.NewClient(rueidis.ClientOption{
				InitAddress:  []string{mr.Addr()},
				DisableCache: true,
			})
			if err != nil {
				t.Fatalf("rueidis.NewClient: %v", err)
			}
			t.Cleanup(rc.Close)

			unsharded := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
			sharded := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
				UnshardedClient:        unsharded,
				FunctionRunStateClient: rc,
				BatchClient:            rc,
				StateDefaultKey:        redis_state.StateDefaultKey,
				QueueDefaultKey:        redis_state.QueueDefaultKey,
				FnRunIsSharded:         redis_state.AlwaysShardOnRun,
			})
			mgr, err := redis_state.New(ctx, redis_state.WithShardedClient(sharded))
			if err != nil {
				t.Fatalf("redis_state.New: %v", err)
			}
			redisSvc := redis_state.MustRunServiceV2(mgr)
			redisInc := redisSvc.(statev2.MetadataSizeIncrementer)

			eng, err := New(
				WithClock(clock),
				WithArenaBytes(32<<20),
				WithMaxRuns(1024),
				WithPoisonOnFree(true),

				WithKeyTTL(24*time.Hour),
				WithClaimTTL(24*time.Hour),
			)
			if err != nil {
				t.Fatalf("engine.New: %v", err)
			}
			t.Cleanup(func() { _ = eng.Close() })

			acct := rng.NewUUID()
			env := rng.NewUUID()
			app := rng.NewUUID()
			fn1 := rng.NewUUID()
			fn2 := rng.NewUUID()

			type tracked struct {
				id       statev2.ID
				idemKey  string
				live     bool
				stepIDs  []string
				waitIDs  []string
				inboxIDs []string
				deferIDs []string
			}
			type claimPair struct {
				r statev2.FinalizationClaim
				e statev2.FinalizationClaim
			}

			var pool []*tracked
			var migrated []*tracked
			var claims []claimPair
			stepSeq := 0

			sameErr := func(a, b error) bool {
				if a == nil && b == nil {
					return true
				}
				if a == nil || b == nil {
					return false
				}
				pairs := [][2]error{
					{statev2.ErrRunNotFound, statestore.ErrNotFound},
					{state.ErrEventNotFound, statestore.ErrNotFound},
					{state.ErrIdentifierExists, statestore.ErrAlreadyExists},
					{state.ErrIdentifierTombstone, statestore.ErrTombstoned},
					{statev2.ErrIdempotentResponse, statestore.ErrIdempotentItem},
					{statev2.ErrDuplicateResponse, statestore.ErrDuplicateItem},
					{statev2.ErrDeferLimitExceeded, statestore.ErrLimitExceeded},
					{statev2.ErrDeferInputAggregateExceeded, statestore.ErrAggregateExceeded},
					{statev2.ErrInboxClosed, statestore.ErrMailboxClosed},
					{statev2.ErrInboxStepsFull, statestore.ErrLimitExceeded},
					{statev2.ErrInboxStateFull, statestore.ErrAggregateExceeded},
				}
				for _, p := range pairs {
					if errors.Is(a, p[0]) {
						return errors.Is(b, p[1])
					}
					if errors.Is(b, p[1]) {
						// Check if another pair maps a -> p[1] (e.g. ErrEventNotFound or ErrInboxStepsFull).
						for _, q := range pairs {
							if q[1] == p[1] && errors.Is(a, q[0]) {
								return true
							}
						}
						return false
					}
				}
				return true
			}

			assertRunParity := func(op int, label string, id statev2.ID) {
				t.Helper()
				rEx, rErr := redisSvc.Exists(ctx, id)
				eEx, eErr := eng.Exists(ctx, id)
				if !sameErr(rErr, eErr) || rEx != eEx {
					t.Fatalf("seed=%d op=%d %s Exists mismatch: redis=(%v,%v) engine=(%v,%v)", seed, op, label, rEx, rErr, eEx, eErr)
				}
				if !rEx {
					return
				}

				rMD, rErr := redisSvc.LoadMetadata(ctx, id)
				eMD, eErr := eng.LoadMetadata(ctx, id)
				if !sameErr(rErr, eErr) {
					t.Fatalf("seed=%d op=%d %s LoadMetadata err: redis=%v engine=%v", seed, op, label, rErr, eErr)
				}
				if rErr == nil {
					if rMD.ID != eMD.ID ||
						rMD.Config.FunctionVersion != eMD.Config.FunctionVersion ||
						rMD.Config.RequestVersion != eMD.Config.RequestVersion ||
						rMD.Config.HasAI != eMD.Config.HasAI ||
						rMD.Config.ForceStepPlan != eMD.Config.ForceStepPlan ||
						rMD.Config.Idempotency != eMD.Config.Idempotency ||
						!rMD.Config.StartedAt.Equal(eMD.Config.StartedAt) ||
						!rMD.Config.ScheduledAt.Equal(eMD.Config.ScheduledAt) ||
						!reflect.DeepEqual(rMD.Config.EventIDs, eMD.Config.EventIDs) ||
						!reflect.DeepEqual(rMD.Config.CustomConcurrencyKeys, eMD.Config.CustomConcurrencyKeys) ||
						rMD.Metrics.StepCount != eMD.Metrics.StepCount ||
						rMD.Metrics.MetadataSize != eMD.Metrics.MetadataSize ||
						!reflect.DeepEqual(rMD.Stack, eMD.Stack) {
						t.Fatalf("seed=%d op=%d %s LoadMetadata mismatch:\nredis  = %+v\nengine = %+v", seed, op, label, rMD, eMD)
					}
					if (rMD.Metrics.StateSize - rMD.Metrics.EventSize) != (eMD.Metrics.StateSize - eMD.Metrics.EventSize) {
						t.Fatalf("seed=%d op=%d %s step StateSize mismatch: redis=(state=%d,evt=%d) engine=(state=%d,evt=%d)",
							seed, op, label, rMD.Metrics.StateSize, rMD.Metrics.EventSize, eMD.Metrics.StateSize, eMD.Metrics.EventSize)
					}
				}

				rEvts, rErr := redisSvc.LoadEvents(ctx, id)
				eEvts, eErr := eng.LoadEvents(ctx, id)
				if !sameErr(rErr, eErr) || len(rEvts) != len(eEvts) {
					t.Fatalf("seed=%d op=%d %s LoadEvents mismatch: redis=(%d,%v) engine=(%d,%v)", seed, op, label, len(rEvts), rErr, len(eEvts), eErr)
				}
				for i := range rEvts {
					var rv, ev any
					if err := json.Unmarshal(rEvts[i], &rv); err != nil {
						t.Fatalf("seed=%d op=%d %s unmarshal redis event[%d]: %v", seed, op, label, i, err)
					}
					if err := json.Unmarshal(eEvts[i], &ev); err != nil {
						t.Fatalf("seed=%d op=%d %s unmarshal engine event[%d]: %v", seed, op, label, i, err)
					}
					if !reflect.DeepEqual(rv, ev) {
						t.Fatalf("seed=%d op=%d %s LoadEvents[%d] semantic mismatch:\nredis  = %s\nengine = %s", seed, op, label, i, rEvts[i], eEvts[i])
					}
				}

				rSteps, _ := redisSvc.LoadSteps(ctx, id)
				eSteps, _ := eng.LoadSteps(ctx, id)
				if len(rSteps) != len(eSteps) {
					t.Fatalf("seed=%d op=%d %s LoadSteps len: redis=%d engine=%d", seed, op, label, len(rSteps), len(eSteps))
				}
				for k, rv := range rSteps {
					ev, ok := eSteps[k]
					if !ok || !bytes.Equal(rv, ev) {
						t.Fatalf("seed=%d op=%d %s LoadSteps[%s] mismatch: redis=%q engine=%q", seed, op, label, k, rv, ev)
					}
				}

				rStack, _ := redisSvc.LoadStack(ctx, id)
				eStack, _ := eng.LoadStack(ctx, id)
				if !reflect.DeepEqual(rStack, eStack) {
					t.Fatalf("seed=%d op=%d %s LoadStack: redis=%v engine=%v", seed, op, label, rStack, eStack)
				}

				rPend, _ := redisSvc.LoadPending(ctx, id)
				ePend, _ := eng.LoadPending(ctx, id)
				sort.Strings(rPend)
				sort.Strings(ePend)
				if !reflect.DeepEqual(rPend, ePend) {
					t.Fatalf("seed=%d op=%d %s LoadPending: redis=%v engine=%v", seed, op, label, rPend, ePend)
				}

				rDef, _ := redisSvc.LoadDefers(ctx, id)
				eDef, _ := testLoadDefers(ctx, eng, id)
				if len(rDef) != len(eDef) {
					t.Fatalf("seed=%d op=%d %s LoadDefers len: redis=%d engine=%d", seed, op, label, len(rDef), len(eDef))
				}
				for k, rd := range rDef {
					ed, ok := eDef[k]
					if !ok || rd.FnSlug != ed.FnSlug || rd.HashedID != ed.HashedID || rd.ScheduleStatus != ed.ScheduleStatus ||
						!bytes.Equal(rd.Input, ed.Input) || !bytes.Equal(rd.Meta, ed.Meta) {
						t.Fatalf("seed=%d op=%d %s LoadDefers[%s] mismatch: redis=%+v engine=%+v", seed, op, label, k, rd, ed)
					}
				}

				rIW, _ := redisSvc.LoadInboxWaits(ctx, id)
				eIW, _ := testLoadInboxWaits(ctx, eng, id)
				sort.Slice(rIW.Waits, func(i, j int) bool { return rIW.Waits[i].Inbox < rIW.Waits[j].Inbox })
				sort.Slice(eIW.Waits, func(i, j int) bool { return eIW.Waits[i].Inbox < eIW.Waits[j].Inbox })
				sort.Strings(rIW.Closed)
				sort.Strings(eIW.Closed)
				sort.Slice(rIW.Answered, func(i, j int) bool {
					if rIW.Answered[i].Inbox != rIW.Answered[j].Inbox {
						return rIW.Answered[i].Inbox < rIW.Answered[j].Inbox
					}
					return rIW.Answered[i].WaitID < rIW.Answered[j].WaitID
				})
				sort.Slice(eIW.Answered, func(i, j int) bool {
					if eIW.Answered[i].Inbox != eIW.Answered[j].Inbox {
						return eIW.Answered[i].Inbox < eIW.Answered[j].Inbox
					}
					return eIW.Answered[i].WaitID < eIW.Answered[j].WaitID
				})
				if !reflect.DeepEqual(rIW, eIW) {
					t.Fatalf("seed=%d op=%d %s LoadInboxWaits mismatch:\nredis  = %+v\nengine = %+v", seed, op, label, rIW, eIW)
				}
			}

			const ops = 250
			for op := 0; op < ops; op++ {
				if rng.Chance(0.03) {
					clock.Advance(25 * time.Hour)
				} else {
					clock.Advance(rng.DurationRange(time.Millisecond, 500*time.Millisecond))
				}

				roll := rng.IntN(100)
				switch {
				case len(pool) == 0 || (len(pool) < 12 && roll < 16):
					id := statev2.ID{
						RunID:      rng.NewULID(uint64(clock.NowMS())),
						FunctionID: fn1,
						Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
					}
					idem := ""
					if rng.Chance(0.65) {
						idem = fmt.Sprintf("rf-k-%d", rng.IntN(10))
					}
					eids := []ulid.ULID{rng.NewULID(uint64(clock.NowMS()))}
					if rng.Chance(0.4) {
						eids = append(eids, rng.NewULID(uint64(clock.NowMS())+1))
					}
					var ccks []statev2.CustomConcurrency
					if rng.Chance(0.4) {
						ccks = []statev2.CustomConcurrency{{Key: "k1", Hash: "h1", Limit: 3}}
					}
					// Realistic unsorted JSON with floats (1.0) and nested objects;
					// intentionally omit StepInputs here because Engine uses Scylla's
					// raw-input StateSize while Redis includes {"input":...} wrapper bytes.
					rawEvt := json.RawMessage(fmt.Sprintf("{\n  \"z\": 1.0,\n  \"nested\": {\"b\": %d.0, \"a\": \"ok\"},\n  \"a\": %d\n}", op, op))
					cs := statev2.CreateState{
						Metadata: statev2.Metadata{
							ID: id,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion:       1 + op%3,
								RequestVersion:        consts.RequestVersionUnknown,
								ScheduledAt:           clock.Now(),
								Idempotency:           idem,
								EventIDs:              eids,
								CustomConcurrencyKeys: ccks,
							}),
						},
						Events: []json.RawMessage{rawEvt},
					}
					rSt, rErr := redisSvc.Create(ctx, cs)
					eSt, eErr := testCreate(ctx, eng, cs)
					if !sameErr(rErr, eErr) || rSt.Metadata.ID.RunID != eSt.Metadata.ID.RunID {
						t.Fatalf("seed=%d op=%d Create mismatch: redis=(%v,%v) engine=(%v,%v)",
							seed, op, rSt.Metadata.ID.RunID, rErr, eSt.Metadata.ID.RunID, eErr)
					}
					if rErr == nil {
						pool = append(pool, &tracked{id: id, idemKey: idem, live: true})
						assertRunParity(op, "Create", id)
					}

				case roll < 32:
					r := pool[rng.IntN(len(pool))]
					var sid string
					var payload []byte
					if len(r.stepIDs) > 0 && rng.Chance(0.35) {
						sid = r.stepIDs[rng.IntN(len(r.stepIDs))]
						if rng.Chance(0.6) {
							ex, _ := eng.LoadStepsWithIDs(ctx, r.id, []string{sid})
							payload = ex[sid]
						}
					}
					if sid == "" {
						stepSeq++
						sid = fmt.Sprintf("st-%d", stepSeq)
					}
					if payload == nil {
						payload = []byte(fmt.Sprintf(`{"v":%d,"nested":{"k":"val"}}`, op))
					}
					sCtx := ctx
					var metaDelta int64
					if rng.Chance(0.25) {
						d := rng.IntN(64) + 1
						sCtx = state.WithMetadataSizeDelta(ctx, d)
						metaDelta = int64(d)
					}
					rHP, rErr := redisSvc.SaveStep(sCtx, r.id, sid, payload)
					eHP, eErr := eng.SaveStep(ctx, r.id, sid, payload, metaDelta, testExtractInboxTag(payload))
					if !sameErr(rErr, eErr) || rHP != eHP {
						t.Fatalf("seed=%d op=%d SaveStep(%s): redis=(%v,%v) engine=(%v,%v)", seed, op, sid, rHP, rErr, eHP, eErr)
					}
					if rErr == nil {
						r.stepIDs = append(r.stepIDs, sid)
					}

				case roll < 42:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					pends := make([]string, rng.IntN(4))
					for i := range pends {
						if len(r.waitIDs) > 0 && rng.Chance(0.4) {
							pends[i] = r.waitIDs[rng.IntN(len(r.waitIDs))]
						} else {
							pends[i] = fmt.Sprintf("p-%d", rng.IntN(6))
						}
					}
					if rErr, eErr := redisSvc.SavePending(ctx, r.id, pends), eng.SavePending(ctx, r.id, pends); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d SavePending: redis=%v engine=%v", seed, op, rErr, eErr)
					}

				case roll < 50:
					r := pool[rng.IntN(len(pool))]
					mc := statev2.MutableConfig{
						StartedAt:      clock.Now(),
						RequestVersion: rng.IntN(5) - 1,
						ForceStepPlan:  rng.Chance(0.5),
						HasAI:          rng.Chance(0.4),
					}
					if rErr, eErr := redisSvc.UpdateMetadata(ctx, r.id, mc), eng.UpdateMetadata(ctx, r.id, mc); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d UpdateMetadata: redis=%v engine=%v", seed, op, rErr, eErr)
					}

				case roll < 58:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					delta := rng.IntN(200) + 1
					if rng.Chance(0.35) {
						delta = -delta
					}
					if rErr, eErr := redisInc.IncrementMetadataSize(ctx, r.id, delta), eng.IncrementMetadataSize(ctx, r.id, delta); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d IncrementMetadataSize(%d): redis=%v engine=%v", seed, op, delta, rErr, eErr)
					}

				case roll < 66:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					dk := fmt.Sprintf("p-%d", rng.IntN(4))
					if rng.Chance(0.15) {
						dk = ""
					}
					var data any
					switch rng.IntN(3) {
					case 0:
						data = nil
					case 1:
						data = []byte(fmt.Sprintf(`{"pause":%d}`, op%3))
					default:
						data = map[string]int{"pause": op % 3}
					}
					p := state.Pause{
						Identifier: state.PauseIdentifier{
							RunID:      r.id.RunID,
							FunctionID: r.id.FunctionID,
							AccountID:  r.id.Tenant.AccountID,
						},
						WorkspaceID: r.id.Tenant.EnvID,
						DataKey:     dk,
					}
					rRes, rErr := redisSvc.ConsumePause(ctx, p, state.ConsumePauseOpts{Data: data})
					eRes, eErr := testConsumePause(ctx, eng, p, state.ConsumePauseOpts{Data: data})
					if !sameErr(rErr, eErr) || rRes != eRes {
						t.Fatalf("seed=%d op=%d ConsumePause: redis=(%+v,%v) engine=(%+v,%v)", seed, op, rRes, rErr, eRes, eErr)
					}

				case roll < 74:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					hid := fmt.Sprintf("def-%d", rng.IntN(5))
					if rng.Chance(0.3) && len(r.deferIDs) > 0 {
						hid = r.deferIDs[rng.IntN(len(r.deferIDs))]
						st := enums.DeferStatusScheduled
						if rng.Chance(0.5) {
							st = enums.DeferStatusAborted
						}
						if rErr, eErr := redisSvc.SetDeferStatus(ctx, r.id, hid, st), testSetDeferStatus(ctx, eng, r.id, hid, st); !sameErr(rErr, eErr) {
							t.Fatalf("seed=%d op=%d SetDeferStatus: redis=%v engine=%v", seed, op, rErr, eErr)
						}
					} else {
						d := statev2.Defer{
							FnSlug:         "app-fn",
							HashedID:       hid,
							ScheduleStatus: enums.DeferStatusAfterRun,
							Input:          json.RawMessage(fmt.Sprintf(`{"d":%d}`, op)),
							Meta:           json.RawMessage(`{"m":1}`),
						}
						rErr := redisSvc.SaveDefer(ctx, r.id, d)
						eErr := testSaveDefer(ctx, eng, r.id, d)
						if !sameErr(rErr, eErr) {
							t.Fatalf("seed=%d op=%d SaveDefer: redis=%v engine=%v", seed, op, rErr, eErr)
						}
						if rErr == nil {
							r.deferIDs = append(r.deferIDs, hid)
						}
					}

				case roll < 86:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					inbox := fmt.Sprintf("ibx-%d", rng.IntN(2))
					switch rng.IntN(3) {
					case 0:
						stepSeq++
						sid := fmt.Sprintf("im-%d", stepSeq)
						var val []byte
						if rng.Chance(0.35) {
							val = []byte(fmt.Sprintf(`{"inngest\/inbox":%q,"n":%d}`, inbox, stepSeq))
						} else {
							val = []byte(fmt.Sprintf(`{"inngest/inbox":%q,"n":%d}`, inbox, stepSeq))
						}
						msg := statev2.InboxMessage{StepID: sid, Inbox: inbox, Value: val}
						rW, rErr := redisSvc.SaveInboxMessage(ctx, r.id, msg)
						eW, eErr := testSaveInboxMessage(ctx, eng, r.id, msg)
						if !sameErr(rErr, eErr) || !reflect.DeepEqual(rW, eW) {
							t.Fatalf("seed=%d op=%d SaveInboxMessage: redis=(%+v,%v) engine=(%+v,%v)", seed, op, rW, rErr, eW, eErr)
						}
						if rErr == nil {
							r.inboxIDs = append(r.inboxIDs, sid)
						}
					case 1:
						stepSeq++
						wid := fmt.Sprintf("iw-%d", stepSeq)
						if len(r.waitIDs) > 0 && rng.Chance(0.3) {
							wid = r.waitIDs[rng.IntN(len(r.waitIDs))]
						}
						w := statev2.InboxWait{ID: wid, Inbox: inbox}
						if rng.Chance(0.4) {
							w.ParallelCoalesceKey = "pck-rf"
						}
						if rng.Chance(0.4) {
							m := 1 + rng.IntN(2)
							w.Batch = &statev2.InboxBatch{Max: &m, Drain: rng.Chance(0.3), Unread: rng.Chance(0.3)}
						}
						rW, rErr := redisSvc.RecordInboxWait(ctx, r.id, w)
						eW, eErr := testRecordInboxWait(ctx, eng, r.id, w)
						if !sameErr(rErr, eErr) || !reflect.DeepEqual(rW, eW) {
							t.Fatalf("seed=%d op=%d RecordInboxWait: redis=(%+v,%v) engine=(%+v,%v)", seed, op, rW, rErr, eW, eErr)
						}
						if rErr == nil {
							r.waitIDs = append(r.waitIDs, wid)
						}
					default:
						stepSeq++
						csid := fmt.Sprintf("ic-%d", stepSeq)
						rW, rHP, rErr := redisSvc.CloseInbox(ctx, r.id, statev2.InboxClose{StepID: csid, Inbox: inbox})
						eW, eHP, eErr := testCloseInbox(ctx, eng, r.id, statev2.InboxClose{StepID: csid, Inbox: inbox})
						if !sameErr(rErr, eErr) || rHP != eHP || !reflect.DeepEqual(rW, eW) {
							t.Fatalf("seed=%d op=%d CloseInbox: redis=(%+v,%v,%v) engine=(%+v,%v,%v)", seed, op, rW, rHP, rErr, eW, eHP, eErr)
						}
					}

				case roll < 92:
					// ClaimFinalization / Release.
					if len(claims) > 0 && rng.Chance(0.45) {
						idx := rng.IntN(len(claims))
						cp := claims[idx]
						if rErr, eErr := cp.r.Release(ctx), cp.e.Release(ctx); !sameErr(rErr, eErr) {
							t.Fatalf("seed=%d op=%d ReleaseClaim: redis=%v engine=%v", seed, op, rErr, eErr)
						}
						claims = append(claims[:idx], claims[idx+1:]...)
					} else {
						r := pool[rng.IntN(len(pool))]
						md := statev2.Metadata{ID: r.id, Config: statev2.Config{Idempotency: r.idemKey}}
						if rng.Chance(0.3) {
							md.ID.FunctionID = fn2
						}
						rC, _, rErr := statev2.TryClaimFinalization(ctx, redisSvc, md)
						eC, eErr := testClaim(ctx, eng, md)
						if !sameErr(rErr, eErr) || rC.Claimed() != eC.Claimed() {
							t.Fatalf("seed=%d op=%d ClaimFinalization: redis=(%v,%v) engine=(%v,%v)", seed, op, rC.Claimed(), rErr, eC.Claimed(), eErr)
						}
						if rErr == nil && rC.Claimed() {
							claims = append(claims, claimPair{r: rC, e: eC})
						}
					}

				case roll < 96:
					// Migrate live run into a fresh RunID (omitting Answered since Redis Migrate omits Answered).
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					srcSt, err := eng.LoadState(ctx, r.id)
					if err != nil {
						t.Fatalf("LoadState for Migrate: %v", err)
					}
					srcStack, _ := eng.LoadStack(ctx, r.id)
					srcPend, _ := eng.LoadPending(ctx, r.id)
					srcDefs, _ := testLoadDefers(ctx, eng, r.id)
					srcIW, _ := testLoadInboxWaits(ctx, eng, r.id)
					srcIW.Answered = nil

					dstID := statev2.ID{
						RunID:      rng.NewULID(uint64(clock.NowMS())),
						FunctionID: r.id.FunctionID,
						Tenant:     r.id.Tenant,
					}
					dstMD := srcSt.Metadata
					dstMD.ID = dstID
					dstMD.Config.Idempotency = ""
					mig := statev2.MigrateState{
						Metadata:     dstMD,
						Events:       srcSt.Events,
						Steps:        srcSt.Steps,
						Stack:        srcStack,
						PendingSteps: srcPend,
						Defers:       srcDefs,
						InboxWaits:   srcIW,
					}
					if rErr, eErr := redisSvc.Migrate(ctx, mig), testMigrate(ctx, eng, mig); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d Migrate: redis=%v engine=%v", seed, op, rErr, eErr)
					}
					migrated = append(migrated, &tracked{id: dstID, live: true})
					assertRunParity(op, "Migrate", dstID)

				default:
					// Delete (skip older run whose >24h key was reused, since Redis Delete
					// does not guard tombstoning by runID).
					r := pool[rng.IntN(len(pool))]
					if r.live && r.idemKey != "" {
						if ent, _ := testLookupIdem(ctx, eng, r.id, r.idemKey); ent != nil && ent.RunID != r.id.RunID {
							continue
						}
					}
					if rErr, eErr := redisSvc.Delete(ctx, r.id), eng.Delete(ctx, r.id); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d Delete: redis=%v engine=%v", seed, op, rErr, eErr)
					}
					r.live = false
					assertRunParity(op, "Delete", r.id)
				}

				// Periodic full state parity check across a sampled run.
				if op%15 == 0 && len(pool) > 0 {
					r := pool[rng.IntN(len(pool))]
					assertRunParity(op, "periodic", r.id)
					if r.idemKey != "" {
						rI, rErr := redisSvc.LookupIdempotency(ctx, r.id, r.idemKey)
						eI, eErr := testLookupIdem(ctx, eng, r.id, r.idemKey)
						if !sameErr(rErr, eErr) || !reflect.DeepEqual(rI, eI) {
							t.Fatalf("seed=%d op=%d LookupIdempotency(%q): redis=(%+v,%v) engine=(%+v,%v)",
								seed, op, r.idemKey, rI, rErr, eI, eErr)
						}
					}
				}
			}

			for _, r := range pool {
				_ = redisSvc.Delete(ctx, r.id)
				if err := eng.Delete(ctx, r.id); err != nil {
					t.Fatalf("cleanup Delete: %v", err)
				}
			}
			for _, r := range migrated {
				_ = redisSvc.Delete(ctx, r.id)
				if err := eng.Delete(ctx, r.id); err != nil {
					t.Fatalf("cleanup Delete migrated: %v", err)
				}
			}
			if err := sim.VerifyConservation(eng); err != nil {
				t.Fatalf("seed=%d VerifyConservation: %v", seed, err)
			}
		})
	}
}

// TestEngineReleaseIdleMemoryAndCorruptPendingNoPartialWrite verifies:
//  1. Engine.ReleaseIdleMemory(1) releases idle slabs cleanly without breaking
//     PoisonOnFree when those slabs are later reallocated.
//  2. Corrupting a run's Pending blob (inline or external) causes SaveStep to
//     return ErrCorruptFrame WITHOUT modifying StepCount, StateSize, Stack, or Steps.
func TestEngineReleaseIdleMemoryAndCorruptPendingNoPartialWrite(t *testing.T) {
	ctx := context.Background()

	t.Run("ReleaseIdleMemoryWithPoisonOnFree", func(t *testing.T) {
		clock := sim.NewSimClock(time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(10009)
		eng, err := New(
			WithClock(clock),
			WithArenaBytes(24<<20), // 6 x 4 MiB slabs
			WithMaxOverflowBytes(-1),
			WithPoisonOnFree(true),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		acct := rng.NewUUID()
		env := rng.NewUUID()
		app := rng.NewUUID()
		fn := rng.NewUUID()
		bigStep := bytes.Repeat([]byte("R"), 900*1024) // Class 4 (1 MB) -> spans multiple slabs
		bigStep[0], bigStep[len(bigStep)-1] = '"', '"'

		var ids []statev2.ID
		for i := 0; i < 12; i++ {
			id := statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS()) + uint64(i)),
				FunctionID: fn,
				Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
			}
			if _, err := testCreate(ctx, eng, statev2.CreateState{
				Metadata: statev2.Metadata{ID: id, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
				Events:   []json.RawMessage{json.RawMessage(`{"name":"idle/rel"}`)},
			}); err != nil {
				t.Fatalf("Create %d: %v", i, err)
			}
			if _, err := eng.SaveStep(ctx, id, "big", bigStep, 0, ""); err != nil {
				t.Fatalf("SaveStep %d: %v", i, err)
			}
			ids = append(ids, id)
		}
		for _, id := range ids {
			if err := eng.Delete(ctx, id); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}

		released := eng.ReleaseIdleMemory(1)
		if released <= 0 {
			t.Fatalf("ReleaseIdleMemory(1) = %d, want > 0", released)
		}
		if st := eng.SlabStats(); st.ReleasedSlabs < released {
			t.Fatalf("SlabStats().ReleasedSlabs = %d, want >= %d", st.ReleasedSlabs, released)
		}

		// Re-allocate across all previously advised slabs under PoisonOnFree: must
		// trigger zero false ErrCorruptFreeChunk errors and round-trip cleanly.
		ids = ids[:0]
		for i := 0; i < 12; i++ {
			id := statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS()) + uint64(100+i)),
				FunctionID: fn,
				Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
			}
			if _, err := testCreate(ctx, eng, statev2.CreateState{
				Metadata: statev2.Metadata{ID: id, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
				Events:   []json.RawMessage{json.RawMessage(`{"name":"idle/reuse"}`)},
			}); err != nil {
				t.Fatalf("Create reuse %d: %v", i, err)
			}
			if _, err := eng.SaveStep(ctx, id, "big", bigStep, 0, ""); err != nil {
				t.Fatalf("SaveStep reuse %d: %v", i, err)
			}
			got, err := eng.LoadStepsWithIDs(ctx, id, []string{"big"})
			if err != nil || !bytes.Equal(got["big"], bigStep) {
				t.Fatalf("LoadStepsWithIDs reuse %d failed: err=%v len=%d", i, err, len(got["big"]))
			}
			ids = append(ids, id)
		}
		for _, id := range ids {
			if err := eng.Delete(ctx, id); err != nil {
				t.Fatalf("Delete reuse: %v", err)
			}
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})

	t.Run("CorruptPendingNoPartialWrite", func(t *testing.T) {
		for _, external := range []bool{false, true} {
			name := "inline"
			if external {
				name = "external"
			}
			t.Run(name, func(t *testing.T) {
				clock := sim.NewSimClock(time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC))
				rng := sim.NewRand(10010)
				eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				defer func() { _ = eng.Close() }()

				id := statev2.ID{
					RunID:      rng.NewULID(uint64(clock.NowMS())),
					FunctionID: rng.NewUUID(),
					Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
				}
				if _, err := testCreate(ctx, eng, statev2.CreateState{
					Metadata: statev2.Metadata{ID: id, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
					Events:   []json.RawMessage{json.RawMessage(`{"name":"corrupt/pend"}`)},
				}); err != nil {
					t.Fatalf("Create: %v", err)
				}
				if _, err := eng.SaveStep(ctx, id, "s0", []byte(`{"ok":0}`), 0, ""); err != nil {
					t.Fatalf("SaveStep s0: %v", err)
				}

				if external {
					pends := make([]string, 300)
					for i := range pends {
						pends[i] = fmt.Sprintf("ext-pending-item-%04d", i)
					}
					if err := eng.SavePending(ctx, id, pends); err != nil {
						t.Fatalf("SavePending external: %v", err)
					}
				} else {
					if err := eng.SavePending(ctx, id, []string{"p1", "p2"}); err != nil {
						t.Fatalf("SavePending inline: %v", err)
					}
				}

				beforeMD, err := eng.LoadMetadata(ctx, id)
				if err != nil {
					t.Fatalf("LoadMetadata before: %v", err)
				}
				beforeSteps, err := eng.LoadSteps(ctx, id)
				if err != nil {
					t.Fatalf("LoadSteps before: %v", err)
				}
				beforeChunks := eng.ResourceStats().AllocatedHotChunks

				// Corrupt Pending count so decodePendingSet fails with ErrCorruptFrame.
				ent, ok := eng.IndexLookup(id.RunID)
				if !ok {
					t.Fatalf("IndexLookup missing")
				}
				headChunk, err := eng.alloc.Slice(SlabHandle(ent.HotHandle))
				if err != nil {
					t.Fatalf("Slice head: %v", err)
				}
				hdr, err := decodeHotRunHeader(headChunk)
				if err != nil {
					t.Fatalf("decodeHotRunHeader: %v", err)
				}

				var restore func()
				if external {
					if hdr.PendingHandle == InvalidHandle {
						t.Fatalf("expected external PendingHandle")
					}
					pChunk, err := eng.alloc.Slice(hdr.PendingHandle)
					if err != nil {
						t.Fatalf("Slice pending: %v", err)
					}
					orig := binary.LittleEndian.Uint32(pChunk[chunkHeaderSize : chunkHeaderSize+4])
					binary.LittleEndian.PutUint32(pChunk[chunkHeaderSize:chunkHeaderSize+4], 0xFFFF_FFFF)
					restore = func() {
						binary.LittleEndian.PutUint32(pChunk[chunkHeaderSize:chunkHeaderSize+4], orig)
					}
				} else {
					if hdr.InlinePendingLen == 0 {
						t.Fatalf("expected inline pending")
					}
					off := len(headChunk) - int(hdr.InlinePendingLen)
					orig := binary.LittleEndian.Uint32(headChunk[off : off+4])
					binary.LittleEndian.PutUint32(headChunk[off:off+4], 0xFFFF_FFFF)
					restore = func() {
						binary.LittleEndian.PutUint32(headChunk[off:off+4], orig)
					}
				}

				// SaveStep MUST return ErrCorruptFrame without partially writing the step!
				if _, err := eng.SaveStep(ctx, id, "p1", []byte(`{"should":"not-persist"}`), 0, ""); !errors.Is(err, ErrCorruptFrame) {
					restore()
					t.Fatalf("SaveStep with corrupt pending err = %v, want ErrCorruptFrame", err)
				}
				restore()

				afterMD, err := eng.LoadMetadata(ctx, id)
				if err != nil {
					t.Fatalf("LoadMetadata after: %v", err)
				}
				afterSteps, err := eng.LoadSteps(ctx, id)
				if err != nil {
					t.Fatalf("LoadSteps after: %v", err)
				}
				if afterMD.Metrics.StepCount != beforeMD.Metrics.StepCount ||
					afterMD.Metrics.StateSize != beforeMD.Metrics.StateSize ||
					!reflect.DeepEqual(afterMD.Stack, beforeMD.Stack) ||
					!reflect.DeepEqual(afterSteps, beforeSteps) ||
					eng.ResourceStats().AllocatedHotChunks != beforeChunks {
					t.Fatalf("corrupt pending caused partial write!\nbefore: steps=%v stack=%v metrics=%+v chunks=%d\nafter:  steps=%v stack=%v metrics=%+v chunks=%d",
						beforeSteps, beforeMD.Stack, beforeMD.Metrics, beforeChunks,
						afterSteps, afterMD.Stack, afterMD.Metrics, eng.ResourceStats().AllocatedHotChunks)
				}

				if err := eng.Delete(ctx, id); err != nil {
					t.Fatalf("Delete: %v", err)
				}
				if err := sim.VerifyConservation(eng); err != nil {
					t.Fatalf("VerifyConservation: %v", err)
				}
			})
		}
	})
}

// TestEngineSaveStepAndConsumePauseNoUAFUnderPoison races identical SaveStep
// and ConsumePause retries with a Delete that frees and poisons the slab
// chunks of the run.  the retries must not read freed slab memory after
// sp.mu.Unlock, and must not return a false ErrDuplicateResponse or
// DidConsume == false.
func TestEngineSaveStepAndConsumePauseNoUAFUnderPoison(t *testing.T) {
	ctx := context.Background()
	rng := sim.NewRand(6006)
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(32<<20),
		WithMaxRuns(16384),
		WithTombstoneTTL(time.Second),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
	evt := []json.RawMessage{json.RawMessage(`{"name":"uaf/poison"}`)}

	// Exercise both inline steps (inside HeadChunk) and external steps (> 4 KiB).
	payloads := [][]byte{
		[]byte(`{"step":"inline-payload","v":1234567890}`),
		bytes.Repeat([]byte("x"), 6000),
	}
	payloads[1][0], payloads[1][len(payloads[1])-1] = '"', '"'

	const rounds = 60
	for r := 0; r < rounds; r++ {
		payload := payloads[r%len(payloads)]
		id := statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: fn,
			Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
		}
		if _, err := testCreate(ctx, eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
			},
			Events: evt,
		}); err != nil {
			t.Fatalf("round %d Create: %v", r, err)
		}
		if _, err := eng.SaveStep(ctx, id, "s1", payload, 0, ""); err != nil {
			t.Fatalf("round %d seed SaveStep: %v", r, err)
		}
		pause := state.Pause{
			Identifier: state.PauseIdentifier{
				RunID:      id.RunID,
				FunctionID: id.FunctionID,
				AccountID:  acct,
			},
			WorkspaceID: env,
			DataKey:     "s1",
		}

		startCh := make(chan struct{})
		var (
			wg      sync.WaitGroup
			errMu   sync.Mutex
			failErr error
		)
		setErr := func(err error) {
			errMu.Lock()
			if failErr == nil {
				failErr = err
			}
			errMu.Unlock()
		}

		// 6 concurrent workers hammer identical SaveStep + ConsumePause retries.
		for w := 0; w < 6; w++ {
			w := w
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				for i := 0; i < 40; i++ {
					if (w+i)%2 == 0 {
						_, err := eng.SaveStep(ctx, id, "s1", payload, 0, "")
						if errors.Is(err, statestore.ErrDuplicateItem) {
							setErr(fmt.Errorf("round %d: false ErrDuplicateResponse on identical SaveStep (UAF poison read!)", r))
							return
						}
						if err != nil && !errors.Is(err, statestore.ErrIdempotentItem) && !errors.Is(err, statestore.ErrNotFound) {
							setErr(fmt.Errorf("round %d SaveStep: %w", r, err))
							return
						}
					} else {
						res, err := testConsumePause(ctx, eng, pause, state.ConsumePauseOpts{Data: payload})
						if err == nil && !res.DidConsume {
							setErr(fmt.Errorf("round %d: false DidConsume=false on identical ConsumePause (UAF poison read!)", r))
							return
						}
						if err != nil && !errors.Is(err, statestore.ErrNotFound) {
							setErr(fmt.Errorf("round %d ConsumePause: %w", r, err))
							return
						}
					}
				}
			}()
		}

		// Deleter frees & poisons off-heap chunks while retries are actively in flight.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			if err := eng.Delete(ctx, id); err != nil {
				setErr(fmt.Errorf("round %d Delete: %w", r, err))
			}
		}()

		close(startCh)
		wg.Wait()
		if failErr != nil {
			t.Fatal(failErr)
		}
		clock.Advance(2 * time.Second)
	}

	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineEmptyKeyDeleteUsesSingleIdemSlot verifies empty-key runs use
// implicitIdemKey(acct, fn, runID) so Create + Delete flips the single slot
// in-place (LiveEntries == 1, NOT 2), blocks empty-key recreation with
// ErrIdentifierTombstone, and allows recreation with a brand-new explicit key
// (Redis & sim.Oracle parity).
func TestEngineEmptyKeyDeleteUsesSingleIdemSlot(t *testing.T) {
	ctx := context.Background()
	rng := sim.NewRand(8001)
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
	}
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"empty-key-1slot"}`)},
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := eng.IdemStats().LiveEntries; got != 1 {
		t.Fatalf("IdemStats().LiveEntries after Create = %d, want 1", got)
	}
	// Duplicate Create with empty key sees live entry -> ErrIdentifierExists.
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"dup"}`)},
	}); !errors.Is(err, statestore.ErrAlreadyExists) {
		t.Fatalf("dup Create = %v, want ErrIdentifierExists", err)
	}

	// Delete flips the EXACT same slot in-place: LiveEntries MUST remain 1 (NOT 2)!
	if err := eng.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := eng.IdemStats().LiveEntries; got != 1 {
		t.Fatalf("IdemStats().LiveEntries after empty-key Delete = %d, want 1 (allocated 2 slots!)", got)
	}

	// Recreating same RunID with empty key MUST return ErrIdentifierTombstone.
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"resurrect-empty"}`)},
	}); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("Create(r1, '') after empty-key Delete = %v, want ErrIdentifierTombstone", err)
	}

	// Recreating same RunID with a brand-new explicit key is ALLOWED (Redis & Oracle parity).
	if _, err := testCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K2"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"recreate-new-key"}`)},
	}); err != nil {
		t.Fatalf("Create(r1, K2) after empty-key Delete = %v, want nil", err)
	}
}

// TestEngineWithAuxMaxEntriesAndDeleteFailClosed checks that WithAuxMaxEntries
// sizes idemStore and claimStore apart from WithMaxRuns.  Delete returns
// ErrIdemFull before it changes RunIndex when the tombstone stripe is full of
// unexpired entries.
func TestEngineWithAuxMaxEntriesAndDeleteFailClosed(t *testing.T) {
	ctx := context.Background()
	rng := sim.NewRand(8002)
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(
		WithClock(clock),
		WithArenaBytes(16<<20),
		WithMaxRuns(1024),
		WithAuxMaxEntries(4096),
		WithPoisonOnFree(true),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if eng.IdemStats().Capacity != eng.ClaimStats().Capacity {
		t.Fatalf("WithAuxMaxEntries mismatch: idem=%d claim=%d", eng.IdemStats().Capacity, eng.ClaimStats().Capacity)
	}
	if eng.IdemStats().Capacity >= int64(defaultAuxMaxEntries) {
		t.Fatalf("WithAuxMaxEntries(4096) did not reduce capacity below default: got %d", eng.IdemStats().Capacity)
	}

	acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()

	// Install a migrated-only run with explicit key "mig-full-key" (not yet in idemStore).
	targetID := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: fn,
		Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
	}
	targetKey := "mig-full-key"
	if err := testMigrate(ctx, eng, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     targetID,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: targetKey}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"atomic-del"}`)},
	}); err != nil {
		t.Fatalf("Migrate target: %v", err)
	}

	// Fill targetKey's idem stripe completely with unexpired entries.
	targetStripeIdx := auxStripeIndex(explicitIdemKey(acct, targetKey))
	st := &eng.idem.stripes[targetStripeIdx]
	st.mu.Lock()
	for int(st.liveCount.Load()) < len(st.slots) {
		k := explicitIdemKey(acct, fmt.Sprintf("fill-%d", st.liveCount.Load()))
		k[8] = byte(targetStripeIdx)
		k[9] = byte(targetStripeIdx >> 8)
		if _, err := st.tryPutLocked(k, rng.NewULID(uint64(clock.NowMS())), false, clock.NowMS()); err != nil {
			st.mu.Unlock()
			t.Fatalf("fill stripe: %v", err)
		}
	}
	st.mu.Unlock()

	// Delete MUST fail closed with ErrIdemFull WITHOUT deleting the live run!
	if err := eng.Delete(ctx, targetID); !errors.Is(err, ErrIdemFull) {
		t.Fatalf("Delete on full target stripe = %v, want ErrIdemFull", err)
	}
	ex, err := eng.Exists(ctx, targetID)
	if err != nil || !ex {
		t.Fatalf("run was half-deleted despite ErrIdemFull: exists=%v err=%v", ex, err)
	}
}

// TestEngineConcurrentMigrateDeleteMarkerConsistency verifies concurrent
// Migrate and Delete on the same RunID remain race-free and keep RunIndex and
// idempotency state mutually consistent.
func TestEngineConcurrentMigrateDeleteMarkerConsistency(t *testing.T) {
	ctx := context.Background()
	rng := sim.NewRand(8003)
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
	}

	for round := 0; round < 50; round++ {
		var wg sync.WaitGroup
		start := make(chan struct{})
		for w := 0; w < 4; w++ {
			w := w
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 20; i++ {
					if (w+i)%2 == 0 {
						_ = testMigrate(ctx, eng, statev2.MigrateState{
							Metadata: statev2.Metadata{
								ID: id,
								Config: *statev2.InitConfig(&statev2.Config{
									FunctionVersion: 1,
									Idempotency:     fmt.Sprintf("k-%d-%d-%d", round, w, i),
								}),
							},
							Events: []json.RawMessage{json.RawMessage(`{"name":"mig"}`)},
						})
					} else {
						_ = eng.Delete(ctx, id)
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		ex, err := eng.Exists(ctx, id)
		if err != nil {
			t.Fatalf("round %d Exists: %v", round, err)
		}
		if ex {
			if _, err := eng.LoadMetadata(ctx, id); err != nil {
				t.Fatalf("round %d LoadMetadata on live run failed: %v", round, err)
			}
		} else {
			if _, err := eng.LoadMetadata(ctx, id); !errors.Is(err, statestore.ErrNotFound) {
				t.Fatalf("round %d LoadMetadata on deleted run = %v, want ErrRunNotFound", round, err)
			}
		}
	}
}

func TestEngineNewRejectsNonPositiveTTLs(t *testing.T) {
	cases := []struct {
		name string
		opts []Option
	}{
		{name: "both_omitted", opts: nil},
		{name: "key_ttl_omitted", opts: []Option{WithClaimTTL(5 * time.Minute)}},
		{name: "claim_ttl_omitted", opts: []Option{WithKeyTTL(24 * time.Hour)}},
		{name: "key_ttl_zero", opts: []Option{WithKeyTTL(0), WithClaimTTL(5 * time.Minute)}},
		{name: "key_ttl_negative", opts: []Option{WithKeyTTL(-time.Second), WithClaimTTL(5 * time.Minute)}},
		{name: "claim_ttl_zero", opts: []Option{WithKeyTTL(24 * time.Hour), WithClaimTTL(0)}},
		{name: "claim_ttl_negative", opts: []Option{WithKeyTTL(24 * time.Hour), WithClaimTTL(-time.Second)}},
		{name: "key_ttl_overridden_to_zero", opts: []Option{WithKeyTTL(24 * time.Hour), WithKeyTTL(0), WithClaimTTL(5 * time.Minute)}},
		{name: "claim_ttl_overridden_to_negative", opts: []Option{WithKeyTTL(24 * time.Hour), WithClaimTTL(5 * time.Minute), WithClaimTTL(-time.Minute)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, err := New(tc.opts...)
			if eng != nil {
				_ = eng.Close()
			}
			if !errors.Is(err, statestore.ErrInvalidArg) {
				t.Fatalf("New(%s) err = %v, want statestore.ErrInvalidArg", tc.name, err)
			}
		})
	}
}
