package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/oklog/ulid/v2"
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
	runID := rng.NewULID(uint64(clock.NowMS()))
	acct := rng.NewUUID()
	fn := rng.NewUUID()

	// Large Meta.Body (> 6 KB, spills out of HeadChunk inline area).
	bigBlob := bytes.Repeat([]byte("c"), 6000)
	bigBody := append([]byte(`{"span":"0123456789abcdef","prio":42,"blob":"`), bigBlob...)
	bigBody = append(bigBody, []byte(`"}`)...)

	req := testCreateReqFor(runID, acct, fn, "large-run-idem", []byte(`{"name":"big/event","payload":"hello"}`))
	req.Meta.Body = bigBody
	req.Meta.AuxVersion = 2
	req.Meta.UserFlags = testMetaFlagHasAI
	req.Meta.StartedAtSet = true
	req.Meta.StartedAtMS = clock.NowMS()

	if _, err := eng.CreateRecord(ctx, req); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}

	// Append 160 items of 40 KB each (~6.4 MB across multiple step chunks & StepDir resize).
	stepPayload := make([]byte, 40*1024)
	stepPayload[0], stepPayload[len(stepPayload)-1] = '"', '"'
	for i := 1; i < len(stepPayload)-1; i++ {
		stepPayload[i] = 'a' + byte(i%26)
	}
	for i := 0; i < 160; i++ {
		sid := fmt.Sprintf("step-%03d", i)
		p := append([]byte(nil), stepPayload...)
		p[1] = '0' + byte(i%10)
		if _, err := engAppendItem(ctx, eng, runID, sid, p, 0); err != nil {
			t.Fatalf("AppendItem %s: %v", sid, err)
		}
	}

	// Append a single 5 MiB item (> 4 MB SlabSize -> spans 2 x 4 MB chunks).
	jumboStep := bytes.Repeat([]byte("J"), 5*1024*1024)
	jumboStep[0], jumboStep[len(jumboStep)-1] = '"', '"'
	if _, err := engAppendItem(ctx, eng, runID, "jumbo-5m", jumboStep, 0); err != nil {
		t.Fatalf("AppendItem jumbo-5m: %v", err)
	}

	// Save a 3 MiB SubRecord with Meta.
	bigDefer := bytes.Repeat([]byte("D"), 3*1024*1024)
	bigDefer[0], bigDefer[len(bigDefer)-1] = '"', '"'
	if err := engPutSubRecord(ctx, eng, runID, statestore.SubRecord{
		Key:     "def-3m",
		Label:   "app-fn",
		Status:  testSubStatusAfterRun,
		Payload: bigDefer,
		Meta:    []byte(`{"layer":"s1"}`),
	}); err != nil {
		t.Fatalf("PutSubRecord 3MiB: %v", err)
	}

	// Verify RecordMeta roundtrip including spilled Body and scalar fields.
	md, order, err := engLoadMeta(ctx, eng, runID)
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if md.StepCount != 161 || len(order) != 161 {
		t.Fatalf("StepCount=%d len(order)=%d, want 161", md.StepCount, len(order))
	}
	if md.AuxVersion != 2 || md.UserFlags != testMetaFlagHasAI || !md.StartedAtSet || md.StartedAtMS != clock.NowMS() || !bytes.Equal(md.Body, bigBody) {
		t.Fatalf("RecordMeta fields did not round-trip cleanly: AuxVersion=%d UserFlags=%d StartedAtSet=%v bodyLen=%d",
			md.AuxVersion, md.UserFlags, md.StartedAtSet, len(md.Body))
	}

	// Verify point lookup on jumbo item + normal item.
	byID, err := eng.LoadItemsByID(ctx, runID, []string{"step-000", "step-159", "jumbo-5m"})
	if err != nil {
		t.Fatalf("LoadItemsByID: %v", err)
	}
	if len(byID) != 3 || !bytes.Equal(byID["jumbo-5m"], jumboStep) {
		t.Fatalf("LoadItemsByID mismatch: count=%d jumboLen=%d", len(byID), len(byID["jumbo-5m"]))
	}

	// Verify full LoadItems includes all 161 items with intact payloads.
	allSteps, err := engLoadItems(ctx, eng, runID)
	if err != nil {
		t.Fatalf("LoadItems: %v", err)
	}
	if len(allSteps) != 161 || !bytes.Equal(allSteps["jumbo-5m"], jumboStep) {
		t.Fatalf("LoadItems mismatch: len=%d", len(allSteps))
	}

	// Verify SubRecord read & Abort (dropPayload=true) frees the 3 MiB chunk immediately.
	defs, err := engLoadSubRecords(ctx, eng, runID)
	if err != nil || !bytes.Equal(defs["def-3m"].Payload, bigDefer) {
		t.Fatalf("LoadSubRecords 3MiB mismatch: err=%v len=%d", err, len(defs["def-3m"].Payload))
	}
	chunksBeforeAbort := eng.ResourceStats().AllocatedHotChunks
	if err := eng.SetSubRecordStatus(ctx, runID, "def-3m", testSubStatusAborted, true); err != nil {
		t.Fatalf("SetSubRecordStatus Aborted: %v", err)
	}
	if eng.ResourceStats().AllocatedHotChunks >= chunksBeforeAbort {
		t.Fatalf("Aborting 3MiB sub-record did not reclaim its slab chunk immediately")
	}

	// Delete must reclaim 100% of chunks (0 leaked chunks).
	if err := engDelete(ctx, eng, runID); err != nil {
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

	phantomRunID := rng.NewULID(uint64(clock.NowMS()))
	eng.idem.seedClaim(acct, "phantom-k", phantomRunID, clock.NowMS())

	// Create with a different RunID and the same idempotency key must recover
	// by creating under phantomRunID and succeeding.
	callerRunID := rng.NewULID(uint64(clock.NowMS()))
	sec, err := eng.CreateRecord(ctx, testCreateReqFor(callerRunID, acct, fn, "phantom-k", []byte(`{"name":"evt"}`)))
	if err != nil {
		t.Fatalf("CreateRecord phantom recovery err = %v, want nil", err)
	}
	if sec.Meta.ID != phantomRunID {
		t.Fatalf("recovered RunID = %v, want %v", sec.Meta.ID, phantomRunID)
	}

	// Verify CRC32C detects bit-rot in BOTH an inline step frame (HeadChunk)
	// and an external promoted step chunk.
	recoveredID := sec.Meta.ID
	if _, err := engAppendItem(ctx, eng, recoveredID, "crc-step", []byte(`{"v":123}`), 0); err != nil {
		t.Fatalf("AppendItem: %v", err)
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
	if _, err := eng.LoadItemsByID(ctx, recoveredID, []string{"crc-step"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItemsByID after inline bit-flip err = %v, want ErrCorruptFrame", err)
	}
	// Restore inline bit and promote to external chunks via a >4 KB item.
	headChunk[inlinePayloadByte] ^= 0x01
	bigStep := bytes.Repeat([]byte("e"), 5000)
	bigStep[0], bigStep[len(bigStep)-1] = '"', '"'
	if _, err := engAppendItem(ctx, eng, recoveredID, "crc-ext", bigStep, 0); err != nil {
		t.Fatalf("AppendItem external: %v", err)
	}
	hdr, _ = decodeHotRunHeader(headChunk)
	if hdr.StepHeadHandle == InvalidHandle {
		t.Fatalf("expected >4KB step to promote to external StepHeadHandle")
	}
	stepChunk, _ := eng.alloc.Slice(hdr.StepHeadHandle)
	// Flip 1 bit inside the promoted external step payload.
	stepChunk[chunkHeaderSize+2+len("crc-step")+4] ^= 0x01
	if _, err := eng.LoadItemsByID(ctx, recoveredID, []string{"crc-step"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItemsByID after external bit-flip err = %v, want ErrCorruptFrame", err)
	}

	if err := engDelete(ctx, eng, recoveredID); err != nil {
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
	sharedIDs := make([]ulid.ULID, 4)
	for i := range sharedIDs {
		sharedIDs[i] = rootRng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(sharedIDs[i], "", []byte(`{"name":"shared"}`))); err != nil {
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
				id := wrng.NewULID(uint64(clock.NowMS()))
				acct := wrng.NewUUID()
				fn := wrng.NewUUID()
				req := testCreateReqFor(id, acct, fn, fmt.Sprintf("w%d-r%d", w, r), []byte(`{"name":"worker/evt"}`))
				if _, err := eng.CreateRecord(ctx, req); err != nil {
					errCh <- fmt.Errorf("CreateRecord: %w", err)
					return
				}
				_ = eng.SetPending(ctx, id, []string{"s0", "s1", "s2"})
				for s := 0; s < 5; s++ {
					sid := fmt.Sprintf("s%d", s)
					if _, err := engAppendItem(ctx, eng, id, sid, []byte(fmt.Sprintf(`{"w":%d,"s":%d}`, w, s)), 0); err != nil {
						errCh <- fmt.Errorf("AppendItem: %w", err)
						return
					}
				}
				if err := eng.UpdateRecordMeta(ctx, id, testMetaPatch(2, clock.Now(), r%3 == 0, r%2 == 0)); err != nil {
					errCh <- fmt.Errorf("UpdateRecordMeta: %w", err)
					return
				}
				if _, err := engLoadAll(ctx, eng, id); err != nil {
					errCh <- fmt.Errorf("LoadAll: %w", err)
					return
				}
				if got, err := eng.LoadItemsByID(ctx, id, []string{"s0", "s4"}); err != nil || len(got) != 2 {
					errCh <- fmt.Errorf("LoadItemsByID: len=%d err=%v", len(got), err)
					return
				}
				// Also hit a shared run concurrently (may race with other writers/readers).
				sh := sharedIDs[(w+r)%len(sharedIDs)]
				_, _ = engAppendItem(ctx, eng, sh, fmt.Sprintf("sh-%d-%d", w, r), []byte(`{"ok":1}`), 0)
				_, _ = engLoadAll(ctx, eng, sh)
				_ = eng.UpdateRecordMeta(ctx, sh, testMetaPatch(2, time.Time{}, false, true))

				claim, err := engClaim(ctx, eng, testClaimKey128(acct, fn, id, ""))
				if err != nil {
					errCh <- fmt.Errorf("AcquireLease: %w", err)
					return
				}
				_ = claim.Release(ctx)

				if err := engDelete(ctx, eng, id); err != nil {
					errCh <- fmt.Errorf("DeleteRecord: %w", err)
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
		if err := engDelete(ctx, eng, sh); err != nil {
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
		sharedID := rootRng.NewULID(uint64(time.Now().UnixMilli()))
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(sharedID, "", []byte(`{"name":"close/shared"}`))); err != nil {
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
					id := wrng.NewULID(uint64(time.Now().UnixMilli()))
					acct := wrng.NewUUID()
					fn := wrng.NewUUID()
					_, _ = eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, fmt.Sprintf("c-%d-%d", w, i), []byte(`{"name":"close/evt"}`)))
					_, _ = engAppendItem(ctx, eng, id, "s1", []byte(`{"ok":true}`), 0)
					_, _ = engLoadAll(ctx, eng, id)
					_, _ = engLoadAll(ctx, eng, sharedID)
					_, _ = engAppendItem(ctx, eng, id, "p1", []byte(fmt.Sprintf(`{"x":%d}`, i)), 0)
					_ = eng.VisitStepChunks(id, func(chunk []byte, used int) error {
						if used < chunkHeaderSize || used > len(chunk) {
							return ErrCorruptFrame
						}
						return nil
					})
					_ = engDelete(ctx, eng, id)
					_, _ = eng.IndexLookup(id)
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
		if _, err := engLoadAll(ctx, eng, sharedID); !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("LoadAll after Close err = %v, want ErrEngineClosed", err)
		}
		if _, err := engAppendItem(ctx, eng, sharedID, "after-close", []byte(`{}`), 0); !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("AppendItem after Close err = %v, want ErrEngineClosed", err)
		}
		if err := eng.VisitStepChunks(sharedID, func([]byte, int) error { return nil }); !errors.Is(err, ErrEngineClosed) {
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
		id := rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"oom/stepdir"}`))); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		if err := eng.SetPending(ctx, id, []string{"s-089", "s-090"}); err != nil {
			t.Fatalf("SetPending: %v", err)
		}

		// Save 89 items (at 128-slot StepDir, 89*10=890 <= 896 fits; 90th triggers resize to 16KB!).
		for i := 0; i < 89; i++ {
			sid := fmt.Sprintf("s-%03d", i)
			if _, err := engAppendItem(ctx, eng, id, sid, []byte(fmt.Sprintf(`{"i":%d}`, i)), 0); err != nil {
				t.Fatalf("AppendItem %s: %v", sid, err)
			}
		}

		beforeMD, _, err := engLoadMeta(ctx, eng, id)
		if err != nil {
			t.Fatalf("LoadMeta before OOM: %v", err)
		}
		beforeChunks := eng.ResourceStats().AllocatedHotChunks

		// Case A: 100% OOM so prepareStepDirCapacity itself fails.
		held := exhaustAllocator(eng.alloc)
		if _, err := engAppendItem(ctx, eng, id, "s-089", []byte(`{"i":89}`), 0); !errors.Is(err, ErrOutOfMemory) {
			freeAllHandles(eng.alloc, held)
			t.Fatalf("AppendItem during StepDir OOM err = %v, want ErrOutOfMemory", err)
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
		if _, err := engAppendItem(ctx, eng, id, "s-089", bigPayload, 0); !errors.Is(err, ErrOutOfMemory) {
			freeAllHandles(eng.alloc, held)
			t.Fatalf("AppendItem during appendFramedStep OOM after StepDir alloc err = %v, want ErrOutOfMemory", err)
		}
		freeAllHandles(eng.alloc, held)

		// Verify zero leaked chunks, zero dangling StepDir handle, and intact state!
		if got := eng.ResourceStats().AllocatedHotChunks; got != beforeChunks {
			t.Fatalf("leaked chunks after Case B OOM: got %d, want %d", got, beforeChunks)
		}
		afterMD, _, err := engLoadMeta(ctx, eng, id)
		if err != nil {
			t.Fatalf("LoadMeta after OOM: %v", err)
		}
		if afterMD.StepCount != beforeMD.StepCount || afterMD.StateSize != beforeMD.StateSize {
			t.Fatalf("metrics corrupted after OOM: before=(%d,%d) after=(%d,%d)",
				beforeMD.StepCount, beforeMD.StateSize, afterMD.StepCount, afterMD.StateSize)
		}
		pend, err := engLoadPending(ctx, eng, id)
		if err != nil || len(pend) != 2 {
			t.Fatalf("pending corrupted after OOM: got %v (err=%v), want 2 items", pend, err)
		}
		// All 89 existing items must still be readable via StepDir (proves old StepDir wasn't freed!).
		byID, err := eng.LoadItemsByID(ctx, id, []string{"s-000", "s-044", "s-088"})
		if err != nil || len(byID) != 3 {
			t.Fatalf("LoadItemsByID after OOM = (len=%d, err=%v), want (3, nil)", len(byID), err)
		}

		// Now that arena has space again, item 89 must succeed cleanly.
		hasPend, err := engAppendItem(ctx, eng, id, "s-089", bigPayload, 0)
		if err != nil || !hasPend {
			t.Fatalf("AppendItem retry after OOM = (%v, %v), want (true, nil)", hasPend, err)
		}
		if err := engDelete(ctx, eng, id); err != nil {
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
		id := rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"oom/pending"}`))); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		// Save 1 warm-up item so StepDir, StepHead, and StackHead chunks already exist with spare room.
		if _, err := engAppendItem(ctx, eng, id, "warmup", []byte(`{"ok":1}`), 0); err != nil {
			t.Fatalf("AppendItem warmup: %v", err)
		}
		if err := eng.SetPending(ctx, id, []string{"p1", "p2", "p3"}); err != nil {
			t.Fatalf("SetPending: %v", err)
		}

		// Exhaust 100% of remaining arena memory so ANY slab allocation returns ErrOutOfMemory!
		held := exhaustAllocator(eng.alloc)
		defer func() { freeAllHandles(eng.alloc, held) }()

		if _, _, err := eng.alloc.Alloc(64); !errors.Is(err, ErrOutOfMemory) {
			t.Fatalf("expected arena 100%% exhausted, got err=%v", err)
		}

		// AppendItem on p1, p2, p3 MUST succeed via in-place pending compaction without allocating!
		for i, sid := range []string{"p1", "p2", "p3"} {
			wantHasPend := i < 2
			hasPend, err := engAppendItem(ctx, eng, id, sid, []byte(`{"ok":true}`), 0)
			if err != nil || hasPend != wantHasPend {
				t.Fatalf("AppendItem(%s) under 100%% OOM = (%v, %v), want (%v, nil)", sid, hasPend, err, wantHasPend)
			}
		}
		pend, err := engLoadPending(ctx, eng, id)
		if err != nil || len(pend) != 0 {
			t.Fatalf("LoadPending after draining all = (%v, %v), want empty", pend, err)
		}

		freeAllHandles(eng.alloc, held)
		held = nil

		if err := engDelete(ctx, eng, id); err != nil {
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
		id := rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"oom/inbox"}`))); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}

		beforeChunks := eng.ResourceStats().AllocatedHotChunks
		held := exhaustAllocator(eng.alloc)
		if _, err := eng.RecordMailboxWait(ctx, id, statestore.MailboxWait{
			WaitID: "w1", Mailbox: "ibx-1", Batch: &statestore.MailboxBatch{Drain: true},
		}); !errors.Is(err, ErrOutOfMemory) {
			freeAllHandles(eng.alloc, held)
			t.Fatalf("RecordMailboxWait OOM err = %v, want ErrOutOfMemory", err)
		}
		if _, _, err := eng.CloseMailbox(ctx, id, statestore.MailboxClose{
			ItemID: "c1", Mailbox: "ibx-1",
		}); !errors.Is(err, ErrOutOfMemory) {
			freeAllHandles(eng.alloc, held)
			t.Fatalf("CloseMailbox OOM err = %v, want ErrOutOfMemory", err)
		}
		freeAllHandles(eng.alloc, held)

		if got := eng.ResourceStats().AllocatedHotChunks; got != beforeChunks {
			t.Fatalf("leaked chunks after Inbox OOM: got %d, want %d", got, beforeChunks)
		}
		md, _, err := engLoadMeta(ctx, eng, id)
		if err != nil || md.StepCount != 0 {
			t.Fatalf("run mutated after Inbox OOM: md=%+v err=%v", md, err)
		}
		if err := engDelete(ctx, eng, id); err != nil {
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
	fn := rootRng.NewUUID()

	const rounds = 150
	for r := 0; r < rounds; r++ {
		idemKey := fmt.Sprintf("race-idem-%d", r)
		localKey := testKey128Explicit(acct, idemKey)
		origID := rootRng.NewULID(uint64(time.Now().UnixMilli()))
		if _, err := eng.CreateRecord(ctx, testCreateReqFor(origID, acct, fn, idemKey, []byte(`{"name":"race/evt"}`))); err != nil {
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
			if err := engDelete(ctx, eng, origID); err != nil {
				s := fmt.Sprintf("round %d Delete: %v", r, err)
				fail.CompareAndSwap(nil, &s)
			}
		}()

		// Competing CreateRecord + LookupLocalKey goroutines with the same key.
		for c := 0; c < creators; c++ {
			crng := rootRng.Derive(fmt.Sprintf("r%d-c%d", r, c))
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				dupID := crng.NewULID(uint64(time.Now().UnixMilli()))
				sec, err := eng.CreateRecord(ctx, testCreateReqFor(dupID, acct, fn, idemKey, []byte(`{"name":"race/dup"}`)))
				switch {
				case err == nil:
					s := fmt.Sprintf("round %d RESURRECTION: Create succeeded with RunID=%v while Delete raced!", r, sec.Meta.ID)
					fail.CompareAndSwap(nil, &s)
				case errors.Is(err, statestore.ErrAlreadyExists):
					if sec.Meta.ID != origID {
						s := fmt.Sprintf("round %d ErrAlreadyExists wrong RunID=%v want %v", r, sec.Meta.ID, origID)
						fail.CompareAndSwap(nil, &s)
					}
				case errors.Is(err, statestore.ErrTombstoned):
					if sec.TombstoneID != origID {
						s := fmt.Sprintf("round %d ErrTombstoned wrong TombstoneID=%v want %v", r, sec.TombstoneID, origID)
						fail.CompareAndSwap(nil, &s)
					}
				default:
					s := fmt.Sprintf("round %d unexpected Create err: %v", r, err)
					fail.CompareAndSwap(nil, &s)
				}
				_, _ = eng.LookupLocalKey(ctx, localKey)
			}()
		}

		close(start)
		wg.Wait()

		if msg := fail.Load(); msg != nil {
			t.Fatal(*msg)
		}
		if ok, err := eng.RecordExists(ctx, origID); err != nil || ok {
			t.Fatalf("round %d run still exists after Delete: ok=%v err=%v", r, ok, err)
		}
		res, err := eng.LookupLocalKey(ctx, localKey)
		if err != nil || res.Status != statestore.TTLKeyTombstone || res.Value != origID {
			t.Fatalf("round %d post-Delete LookupLocalKey = (%+v, %v), want tombstone for %v", r, res, err, origID)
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
	id := rng.NewULID(uint64(clock.NowMS()))
	req := testSimpleCreateReq(id, "corrupt-test", []byte(`{"name":"corrupt/evt"}`))
	req.ItemInputs = []statestore.KeyedBlob{{ID: "in-1", Data: []byte(`{"x":1}`)}}
	if _, err := eng.CreateRecord(ctx, req); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, err := engAppendItem(ctx, eng, id, "s1", []byte(`{"v":1}`), 0); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}
	if err := eng.SetPending(ctx, id, []string{"p1"}); err != nil {
		t.Fatalf("SetPending: %v", err)
	}
	if err := engPutSubRecord(ctx, eng, id, statestore.SubRecord{
		Key: "d1", Label: "fn", Status: testSubStatusAfterRun, Payload: []byte(`"in"`),
	}); err != nil {
		t.Fatalf("PutSubRecord: %v", err)
	}
	if _, err := eng.RecordMailboxWait(ctx, id, statestore.MailboxWait{WaitID: "w1", Mailbox: "ibx"}); err != nil {
		t.Fatalf("RecordMailboxWait: %v", err)
	}

	ent, ok := eng.IndexLookup(id)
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
	if _, err := engLoadItems(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItems with bogus inline idLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadItemsByID(ctx, id, []string{"s1"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItemsByID with bogus inline idLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := engLoadOrder(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadOrder with bogus inline idLen err = %v, want ErrCorruptFrame", err)
	}
	copy(headChunk[inlineOff:inlineOff+int(hdr.InlineStepsLen)], origInlineStep)

	pendStart := len(headChunk) - int(hdr.InlinePendingLen)
	origInlinePend := append([]byte(nil), headChunk[pendStart:]...)
	binary.LittleEndian.PutUint32(headChunk[pendStart:pendStart+4], 0x7FFFFFFF)
	if _, err := engLoadPending(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadPending with bogus inline count err = %v, want ErrCorruptFrame", err)
	}
	copy(headChunk[pendStart:], origInlinePend)

	// Promote steps/stack externally via a >4 KB item and spill pending externally via >4 KB pending list.
	bigStep := bytes.Repeat([]byte("p"), 5000)
	bigStep[0], bigStep[len(bigStep)-1] = '"', '"'
	if _, err := engAppendItem(ctx, eng, id, "s2-ext", bigStep, 0); err != nil {
		t.Fatalf("AppendItem promote: %v", err)
	}
	bigPending := make([]string, 300)
	for i := range bigPending {
		bigPending[i] = fmt.Sprintf("pending-long-step-identifier-%04d", i)
	}
	if err := eng.SetPending(ctx, id, bigPending); err != nil {
		t.Fatalf("SetPending spill: %v", err)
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
	if _, err := engLoadItems(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItems with bogus used err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadItemsByID(ctx, id, []string{"s1"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItemsByID with bogus used err = %v, want ErrCorruptFrame", err)
	}
	if _, err := engLoadAll(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadAll with bogus used err = %v, want ErrCorruptFrame", err)
	}
	if err := eng.VisitStepChunks(id, func([]byte, int) error { return nil }); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("VisitStepChunks with bogus used err = %v, want ErrCorruptFrame", err)
	}
	copy(stepChunk[:64], origStep)

	// Bogus idLen = 0xFFFF in step frame.
	binary.LittleEndian.PutUint16(stepChunk[chunkHeaderSize:chunkHeaderSize+2], 0xFFFF)
	if _, err := engLoadItems(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItems with bogus idLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadItemsByID(ctx, id, []string{"s1"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItemsByID with bogus idLen err = %v, want ErrCorruptFrame", err)
	}
	copy(stepChunk[:64], origStep)

	// Bogus dataLen = 0xFFFFFFFF in step frame.
	binary.LittleEndian.PutUint32(stepChunk[chunkHeaderSize+2+len("s1"):chunkHeaderSize+6+len("s1")], 0xFFFFFFFF)
	if _, err := engLoadItems(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItems with bogus dataLen err = %v, want ErrCorruptFrame", err)
	}
	if _, err := eng.LoadItemsByID(ctx, id, []string{"s1"}); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadItemsByID with bogus dataLen err = %v, want ErrCorruptFrame", err)
	}
	copy(stepChunk[:64], origStep)

	// 2. Corrupt stack chunk idLen.
	stackChunk, _ := eng.alloc.Slice(hdr.StackHeadHandle)
	origStack := append([]byte(nil), stackChunk[:32]...)
	binary.LittleEndian.PutUint16(stackChunk[chunkHeaderSize:chunkHeaderSize+2], 0xFFFF)
	if _, err := engLoadOrder(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadOrder with bogus idLen err = %v, want ErrCorruptFrame", err)
	}
	if _, _, err := engLoadMeta(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadMeta with bogus stack idLen err = %v, want ErrCorruptFrame", err)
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
	corruptBlobTotalLen("LoadItemInputs", hdr.StepInputsHandle, func() error {
		_, err := eng.LoadSections(ctx, id, statestore.SectionItemInputs)
		return err
	})
	corruptBlobTotalLen("LoadPending", hdr.PendingHandle, func() error {
		_, err := engLoadPending(ctx, eng, id)
		return err
	})
	corruptBlobTotalLen("LoadSubRecords", hdr.DefersHandle, func() error {
		_, err := engLoadSubRecords(ctx, eng, id)
		return err
	})
	corruptBlobTotalLen("LoadMailboxWaits", hdr.InboxHandle, func() error {
		_, err := engLoadMailboxWaits(ctx, eng, id)
		return err
	})

	// 4. Corrupt hotRunHeaderVersion -> ErrCorruptFrame.
	origVer := binary.LittleEndian.Uint16(headChunk[4:6])
	binary.LittleEndian.PutUint16(headChunk[4:6], 99)
	if _, _, err := engLoadMeta(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadMeta with bad header version err = %v, want ErrCorruptFrame", err)
	}
	if _, err := engLoadAll(ctx, eng, id); !errors.Is(err, ErrCorruptFrame) {
		t.Fatalf("LoadAll with bad header version err = %v, want ErrCorruptFrame", err)
	}
	binary.LittleEndian.PutUint16(headChunk[4:6], origVer)

	// After restoring bytes, run is completely healthy and deletes cleanly with 0 leaks.
	sec, err := eng.LoadSections(ctx, id, statestore.SectionItems|statestore.SectionItemInputs)
	if err != nil || len(sec.Items) != 3 || len(sec.ItemInputs) != 1 {
		t.Fatalf("LoadSections after restore = (items=%d inputs=%d, err=%v), want (3, 1, nil)", len(sec.Items), len(sec.ItemInputs), err)
	}
	if err := engDelete(ctx, eng, id); err != nil {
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
	id := rng.NewULID(uint64(clock.NowMS()))
	if err := eng.VisitStepChunks(id, func([]byte, int) error { return nil }); !errors.Is(err, statestore.ErrNotFound) {
		t.Fatalf("VisitStepChunks(missing) err = %v, want ErrNotFound", err)
	}

	if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"visit/evt"}`))); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	payload := bytes.Repeat([]byte("v"), 5000)
	payload[0], payload[len(payload)-1] = '"', '"'
	for i := 0; i < 6; i++ {
		if _, err := engAppendItem(ctx, eng, id, fmt.Sprintf("vs-%d", i), payload, 0); err != nil {
			t.Fatalf("AppendItem %d: %v", i, err)
		}
	}

	chunksSeen := 0
	totalPayloadBytes := 0
	if err := eng.VisitStepChunks(id, func(chunk []byte, used int) error {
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
	if err := eng.VisitStepChunks(id, func([]byte, int) error { return stopErr }); !errors.Is(err, stopErr) {
		t.Fatalf("VisitStepChunks stopErr = %v, want %v", err, stopErr)
	}
}

// TestEngineSmallRunSingleChunk proves that a typical small run (Create +
// SetPending + 2 AppendItems) fits entirely inside a SINGLE 4 KB HeadChunk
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
	id := rng.NewULID(uint64(clock.NowMS()))

	req := testSimpleCreateReq(id, "small-single-chunk", []byte(`{"name":"small/evt","data":{"k":"v"}}`))
	req.Meta.AuxVersion = 2
	if _, err := eng.CreateRecord(ctx, req); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after Create: AllocatedHotChunks = %d, want 1", got)
	}

	if err := eng.SetPending(ctx, id, []string{"s1", "s2"}); err != nil {
		t.Fatalf("SetPending: %v", err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after SetPending: AllocatedHotChunks = %d, want 1", got)
	}

	hasPend, err := engAppendItem(ctx, eng, id, "s1", []byte(`{"result":"one"}`), 0)
	if err != nil || !hasPend {
		t.Fatalf("AppendItem(s1) = (%v, %v), want (true, nil)", hasPend, err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after AppendItem(s1): AllocatedHotChunks = %d, want 1", got)
	}

	hasPend, err = engAppendItem(ctx, eng, id, "s2", []byte(`{"result":"two"}`), 0)
	if err != nil || hasPend {
		t.Fatalf("AppendItem(s2) = (%v, %v), want (false, nil)", hasPend, err)
	}
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after AppendItem(s2): AllocatedHotChunks = %d, want 1", got)
	}
	if got := eng.SlabStats().AllocatedBytes; got != 4<<10 {
		t.Fatalf("small run AllocatedBytes = %d, want 4096 (1 x 4 KB chunk)", got)
	}

	// Verify all read paths work seamlessly on inline-packed runs.
	stack, err := engLoadOrder(ctx, eng, id)
	if err != nil || !reflect.DeepEqual(stack, []string{"s1", "s2"}) {
		t.Fatalf("LoadOrder = (%v, %v), want [s1 s2]", stack, err)
	}
	byID, err := eng.LoadItemsByID(ctx, id, []string{"s1", "s2", "missing"})
	if err != nil || string(byID["s1"]) != `{"result":"one"}` || string(byID["s2"]) != `{"result":"two"}` || len(byID) != 2 {
		t.Fatalf("LoadItemsByID = (%v, %v)", byID, err)
	}
	allSteps, err := engLoadItems(ctx, eng, id)
	if err != nil || len(allSteps) != 2 || string(allSteps["s1"]) != `{"result":"one"}` {
		t.Fatalf("LoadItems = (%v, %v)", allSteps, err)
	}
	pend, err := engLoadPending(ctx, eng, id)
	if err != nil || len(pend) != 0 {
		t.Fatalf("LoadPending = (%v, %v), want empty", pend, err)
	}

	// VisitStepChunks must also expose inline framed steps cleanly.
	chunksVisited := 0
	framedBytes := 0
	if err := eng.VisitStepChunks(id, func(chunk []byte, used int) error {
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
	if _, err := engAppendItem(ctx, eng, id, "s3-promote", bigStep, 0); !errors.Is(err, ErrOutOfMemory) {
		freeAllHandles(eng.alloc, held)
		t.Fatalf("AppendItem promote under OOM err = %v, want ErrOutOfMemory", err)
	}
	freeAllHandles(eng.alloc, held)
	if got := eng.ResourceStats().AllocatedHotChunks; got != 1 {
		t.Fatalf("after failed promotion OOM: AllocatedHotChunks = %d, want 1", got)
	}
	if byID2, err := eng.LoadItemsByID(ctx, id, []string{"s1", "s2"}); err != nil || len(byID2) != 2 {
		t.Fatalf("inline steps damaged after promotion OOM: (%v, %v)", byID2, err)
	}

	// Now allow promotion to succeed and verify all 3 items + stack match.
	if _, err := engAppendItem(ctx, eng, id, "s3-promote", bigStep, 0); err != nil {
		t.Fatalf("AppendItem promote: %v", err)
	}
	stack, err = engLoadOrder(ctx, eng, id)
	if err != nil || !reflect.DeepEqual(stack, []string{"s1", "s2", "s3-promote"}) {
		t.Fatalf("LoadOrder after promote = (%v, %v)", stack, err)
	}
	allSteps, err = engLoadItems(ctx, eng, id)
	if err != nil || len(allSteps) != 3 || !bytes.Equal(allSteps["s3-promote"], bigStep) {
		t.Fatalf("LoadItems after promote mismatch: len=%d err=%v", len(allSteps), err)
	}

	if err := engDelete(ctx, eng, id); err != nil {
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
	id := rng.NewULID(uint64(clock.NowMS()))
	if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"med/evt"}`))); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}

	payload := bytes.Repeat([]byte("m"), 10*1024)
	payload[0], payload[len(payload)-1] = '"', '"'
	for i := 0; i < 140; i++ {
		if _, err := engAppendItem(ctx, eng, id, fmt.Sprintf("step-%03d", i), payload, 0); err != nil {
			t.Fatalf("AppendItem %d: %v", i, err)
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

	// Appending one more 10 KB item must also never allocate a 4 MB chunk.
	if _, err := engAppendItem(ctx, eng, id, "step-140", payload, 0); err != nil {
		t.Fatalf("AppendItem 140: %v", err)
	}
	st2 := eng.SlabStats()
	if st2.ClassSlabs[4] != 0 || st2.ClassSlabs[5] != 0 {
		t.Fatalf("appending 1 more 10 KB step allocated overflow slabs: ClassSlabs=%v", st2.ClassSlabs)
	}

	if err := engDelete(ctx, eng, id); err != nil {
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
	fn := rng.NewUUID()
	evt := []byte(`{"name":"cap/evt"}`)

	ids := make([]ulid.ULID, maxRuns)
	for i := 0; i < maxRuns; i++ {
		id := rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", evt)); err != nil {
			t.Fatalf("Create %d/%d failed: %v", i, maxRuns, err)
		}
		if _, err := engAppendItem(ctx, eng, id, "s1", []byte(`{"ok":true}`), 0); err != nil {
			t.Fatalf("AppendItem %d/%d failed: %v", i, maxRuns, err)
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
		if err := engDelete(ctx, eng, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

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
		phantomRunID := rng.NewULID(uint64(clock.NowMS()))
		eng.idem.seedClaim(acct, "scylla-phantom", phantomRunID, clock.NowMS())

		id := rng.NewULID(uint64(clock.NowMS()) + 1)
		req := testCreateReqFor(id, acct, fn, "scylla-phantom", []byte(`{"name":"scylla/evt"}`))
		req.Items = []statestore.KeyedBlob{{ID: "s-out", Data: []byte(`"done"`)}}
		req.ItemInputs = []statestore.KeyedBlob{{ID: "s-in", Data: []byte(`{"x":7}`)}}

		sec, err := eng.CreateRecord(ctx, req)
		if err != nil || sec.Meta.ID != phantomRunID {
			t.Fatalf("phantom recovery = (%v, %v), want (%v, nil)", sec.Meta.ID, err, phantomRunID)
		}
		recID := sec.Meta.ID

		// LoadSections(SectionItems|SectionItemInputs) exposes both Items and ItemInputs,
		// while LoadItemsByID excludes ItemInputs.
		loaded, err := eng.LoadSections(ctx, recID, statestore.SectionItems|statestore.SectionItemInputs)
		if err != nil || string(loaded.ItemInputs["s-in"]) != `{"x":7}` || string(loaded.Items["s-out"]) != `"done"` {
			t.Fatalf("LoadSections mismatch: items=%v inputs=%v (err=%v)", loaded.Items, loaded.ItemInputs, err)
		}
		byID, err := eng.LoadItemsByID(ctx, recID, []string{"s-in", "s-out"})
		if err != nil || len(byID) != 1 || string(byID["s-out"]) != `"done"` {
			t.Fatalf("LoadItemsByID must exclude ItemInputs: %v (err=%v)", byID, err)
		}

		// DeleteRecord(SkipOutbox: true) deletes the record cleanly.
		if err := engDeleteMigration(ctx, eng, recID); err != nil {
			t.Fatalf("DeleteRecord(SkipOutbox): %v", err)
		}
		// IncrementMetaSize on deleted run returns ErrNotFound (no orphan key).
		if err := eng.IncrementMetaSize(ctx, recID, 10); !errors.Is(err, statestore.ErrNotFound) {
			t.Fatalf("IncrementMetaSize(deleted) err = %v, want ErrNotFound", err)
		}

		id2 := rng.NewULID(uint64(clock.NowMS()) + 2)
		if _, err := eng.CreateRecord(ctx, testCreateReqFor(id2, acct, fn, "", []byte(`{"name":"scylla/del"}`))); err != nil {
			t.Fatalf("Create id2: %v", err)
		}
		if err := engDelete(ctx, eng, id2); err != nil {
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

		id := rng.NewULID(uint64(clock.NowMS()))
		acct := rng.NewUUID()
		fn := rng.NewUUID()
		big := int(uint64(1) << 31)
		wantAuxVer := int64(big + 17)
		wantMetaSize := int64(big + 19)
		wantMaxAttempts := big + 23
		wantBatchMax := big + 29

		req := testCreateReqFor(id, acct, fn, "", []byte(`{"name":"scylla/64"}`))
		req.Meta.AuxVersion = wantAuxVer
		req.Meta.MetaSize = wantMetaSize
		if _, err := eng.CreateRecord(ctx, req); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		if strconv.IntSize >= 64 {
			md, _, err := engLoadMeta(ctx, eng, id)
			if err != nil {
				t.Fatalf("LoadMeta: %v", err)
			}
			if md.AuxVersion != wantAuxVer || md.MetaSize != wantMetaSize {
				t.Fatalf("64-bit round-trip mismatch: got (%d, %d), want (%d, %d)",
					md.AuxVersion, md.MetaSize, wantAuxVer, wantMetaSize)
			}
			// Negative MetaSize via IncrementMetaSize
			if err := eng.IncrementMetaSize(ctx, id, -(wantMetaSize + 42)); err != nil {
				t.Fatalf("IncrementMetaSize: %v", err)
			}
			md, _, _ = engLoadMeta(ctx, eng, id)
			if md.MetaSize != -42 {
				t.Fatalf("MetaSize = %d, want -42", md.MetaSize)
			}
		}

		// Mailbox 64-bit wait fields + RequirePending lost-response retry vs Ended: true.
		waitMeta := []byte(fmt.Sprintf(`{"max_attempts":%d}`, wantMaxAttempts))
		if wake, err := eng.RecordMailboxWait(ctx, id, statestore.MailboxWait{
			WaitID:  "w-64",
			Mailbox: "ibx-64",
			Batch:   &statestore.MailboxBatch{Max: &wantBatchMax},
			Meta:    waitMeta,
		}); err != nil || wake != nil {
			t.Fatalf("RecordMailboxWait 64-bit: (%+v, %v)", wake, err)
		}
		iw, _ := engLoadMailboxWaits(ctx, eng, id)
		if len(iw.Waits) != 1 || !bytes.Equal(iw.Waits[0].Meta, waitMeta) || iw.Waits[0].Batch == nil || *iw.Waits[0].Batch.Max != wantBatchMax {
			t.Fatalf("64-bit MailboxWait mismatch: %+v", iw.Waits)
		}

		_, _ = eng.SaveMailboxItem(ctx, id, statestore.MailboxAppendReq{
			Mailbox: "ibx-pck",
			ItemID:  "m1",
			Value:   []byte(`{"inngest/inbox":"ibx-pck","ok":1}`),
			ItemTag: "ibx-pck",
		})
		_ = eng.SetPending(ctx, id, []string{"w-pck"})
		wPCK := statestore.MailboxWait{WaitID: "w-pck", Mailbox: "ibx-pck", RequirePending: true}
		wake, err := eng.RecordMailboxWait(ctx, id, wPCK)
		if err != nil || wake == nil || wake.ItemID != "m1" || wake.Ended {
			t.Fatalf("RecordMailboxWait pck 1 = (%+v, %v)", wake, err)
		}
		wake, err = eng.RecordMailboxWait(ctx, id, wPCK)
		if err != nil || wake == nil || wake.ItemID != "m1" || wake.Ended {
			t.Fatalf("RecordMailboxWait pck lost-response retry = (%+v, %v)", wake, err)
		}
		_ = eng.DeleteMailboxWait(ctx, id, "ibx-pck", "w-pck")
		wake, err = eng.RecordMailboxWait(ctx, id, wPCK)
		if err != nil || wake == nil || !wake.Ended {
			t.Fatalf("RecordMailboxWait pck after delete = (%+v, %v), want Ended=true", wake, err)
		}

		// SubRecord 4 MiB aggregate writes Rejected sentinel; 20-count cap writes NO sentinel.
		big3M := bytes.Repeat([]byte("a"), 3*1024*1024)
		big3M[0], big3M[len(big3M)-1] = '"', '"'
		over2M := bytes.Repeat([]byte("b"), 2*1024*1024)
		over2M[0], over2M[len(over2M)-1] = '"', '"'
		if err := engPutSubRecord(ctx, eng, id, statestore.SubRecord{
			Key: "d-0", Label: "fn", Status: testSubStatusAfterRun, Payload: big3M,
		}); err != nil {
			t.Fatalf("PutSubRecord d-0: %v", err)
		}
		if err := engPutSubRecord(ctx, eng, id, statestore.SubRecord{
			Key: "d-1-agg", Label: "fn", Status: testSubStatusAfterRun, Payload: over2M,
		}); !errors.Is(err, statestore.ErrAggregateExceeded) {
			t.Fatalf("PutSubRecord 4MiB cap err = %v, want ErrAggregateExceeded", err)
		}
		defs, _ := engLoadSubRecords(ctx, eng, id)
		if defs["d-1-agg"].Status != testSubStatusRejected {
			t.Fatalf("4MiB cap must persist Rejected sentinel: %+v", defs["d-1-agg"])
		}
		for i := 2; i < testMaxSubRecords; i++ {
			if err := engPutSubRecord(ctx, eng, id, statestore.SubRecord{
				Key: fmt.Sprintf("d-%d", i), Label: "fn", Status: testSubStatusAfterRun, Payload: []byte(`"x"`),
			}); err != nil {
				t.Fatalf("PutSubRecord d-%d: %v", i, err)
			}
		}
		if err := engPutSubRecord(ctx, eng, id, statestore.SubRecord{
			Key: "d-21", Label: "fn", Status: testSubStatusAfterRun, Payload: []byte(`"x"`),
		}); !errors.Is(err, statestore.ErrLimitExceeded) {
			t.Fatalf("PutSubRecord 21st err = %v, want ErrLimitExceeded", err)
		}
		defs, _ = engLoadSubRecords(ctx, eng, id)
		if _, exists := defs["d-21"]; exists {
			t.Fatalf("20-count cap must NOT write sentinel")
		}

		// AcquireLease token fencing after 24h expiry.
		ck := testClaimKey128(acct, fn, id, "scylla-fence")
		c1, err := engClaim(ctx, eng, ck)
		if err != nil || !c1.Claimed() {
			t.Fatalf("Claim 1 failed: (%v, %v)", c1.Claimed(), err)
		}
		clock.Advance(testDefaultKeyTTL + time.Second)
		c2, err := engClaim(ctx, eng, ck)
		if err != nil || !c2.Claimed() {
			t.Fatalf("Claim 2 after 24h expiry failed: (%v, %v)", c2.Claimed(), err)
		}
		// Late release of c1 must NOT release c2.
		_ = c1.Release(ctx)
		c3, _ := engClaim(ctx, eng, ck)
		if c3.Claimed() {
			t.Fatalf("late c1.Release clobbered c2")
		}
		_ = c2.Release(ctx)

		if err := engDelete(ctx, eng, id); err != nil {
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

		id := rng.NewULID(uint64(clock.NowMS()))
		acct := rng.NewUUID()
		fn := rng.NewUUID()
		if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"opt/evt"}`))); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		// 5 MiB jumbo item needs 2 x 4 MB overflow slabs, exceeding WithMaxOverflowBytes(4 MiB) -> ErrOutOfMemory!
		jumbo5M := bytes.Repeat([]byte("O"), 5*1024*1024)
		jumbo5M[0], jumbo5M[len(jumbo5M)-1] = '"', '"'
		if _, err := engAppendItem(ctx, eng, id, "over-cap", jumbo5M, 0); !errors.Is(err, ErrOutOfMemory) {
			t.Fatalf("AppendItem exceeding MaxOverflowBytes err = %v, want ErrOutOfMemory", err)
		}
		if err := engDelete(ctx, eng, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		// Advance past both 24h idem TTL and 1s tombstone TTL; while CanReclaimTombstone returns false,
		// recreating the exact RunID must still be blocked by the pinned tombstone!
		clock.Advance(testDefaultKeyTTL + 5*time.Second)
		if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"opt/evt"}`))); !errors.Is(err, statestore.ErrTombstoned) {
			t.Fatalf("Create while tombstone pinned err = %v, want ErrTombstoned", err)
		}
		// Once CanReclaimTombstone permits reclamation, Create succeeds cleanly!
		allowReclaim.Store(true)
		if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"opt/evt"}`))); err != nil {
			t.Fatalf("Create after unpinning tombstone err = %v, want nil", err)
		}
		if err := engDelete(ctx, eng, id); err != nil {
			t.Fatalf("Delete 2: %v", err)
		}
		if err := sim.VerifyConservation(eng); err != nil {
			t.Fatalf("VerifyConservation: %v", err)
		}
	})
}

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

	id := rng.NewULID(uint64(clock.NowMS()))
	if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"spanned/after"}`))); err != nil {
		t.Fatalf("CreateRecord: %v", err)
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
		if _, err := engAppendItem(ctx, eng, id, sid, data, 0); err != nil {
			t.Fatalf("AppendItem(%s, %d bytes): %v", sid, len(data), err)
		}
		wantSteps[sid] = data
		wantStack = append(wantStack, sid)
	}

	// 1. First 5 MiB spanned item.
	save("spanned-1", makePayload(5*1024*1024, 'A'))
	// 2. Five normal items after the spanned item.
	for i := 0; i < 5; i++ {
		save(fmt.Sprintf("norm-%d", i), makePayload(16*1024+i*512, byte('b'+i)))
	}
	// 3. Second 5 MiB spanned item.
	save("spanned-2", makePayload(5*1024*1024+1234, 'Z'))

	gotStack, err := engLoadOrder(ctx, eng, id)
	if err != nil || !reflect.DeepEqual(gotStack, wantStack) {
		t.Fatalf("LoadOrder = (%v, %v), want %v", gotStack, err, wantStack)
	}

	gotAll, err := engLoadItems(ctx, eng, id)
	if err != nil || len(gotAll) != len(wantSteps) {
		t.Fatalf("LoadItems len=%d err=%v, want %d", len(gotAll), err, len(wantSteps))
	}
	for sid, want := range wantSteps {
		if !bytes.Equal(gotAll[sid], want) {
			t.Fatalf("LoadItems[%s] mismatch (got len=%d, want len=%d)", sid, len(gotAll[sid]), len(want))
		}
	}

	gotByID, err := eng.LoadItemsByID(ctx, id, wantStack)
	if err != nil || len(gotByID) != len(wantSteps) {
		t.Fatalf("LoadItemsByID len=%d err=%v, want %d", len(gotByID), err, len(wantSteps))
	}
	for sid, want := range wantSteps {
		if !bytes.Equal(gotByID[sid], want) {
			t.Fatalf("LoadItemsByID[%s] mismatch", sid)
		}
	}

	// VisitStepChunks must traverse all spanned + normal chunks with exact framed byte count.
	wantFramedBytes := 0
	for sid, data := range wantSteps {
		wantFramedBytes += stepFrameSize(sid, data)
	}
	gotFramedBytes := 0
	chunksVisited := 0
	if err := eng.VisitStepChunks(id, func(_ []byte, used int) error {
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

	if err := engDelete(ctx, eng, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineLargePendingSetRemoval verifies multi-chunk external Pending sets
// (~10 KB across multiple 4 KB chunks) support in-place removal from start,
// middle, and end via AppendItem with exact LoadPending results and 0 leaks.
func TestEngineLargePendingSetRemoval(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(10003)
	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := rng.NewULID(uint64(clock.NowMS()))
	if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"pend/large"}`))); err != nil {
		t.Fatalf("CreateRecord: %v", err)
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
	if err := eng.SetPending(ctx, id, pending); err != nil {
		t.Fatalf("SetPending(500): %v", err)
	}

	// Confirm pending spilled out of HeadChunk to an external PendingHandle.
	ent, ok := eng.IndexLookup(id)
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
		hasPend, err := engAppendItem(ctx, eng, id, sid, []byte(`{"done":true}`), 0)
		if err != nil || !hasPend {
			t.Fatalf("AppendItem(%s) = (%v, %v), want (true, nil)", sid, hasPend, err)
		}
		delete(expected, sid)

		got, err := engLoadPending(ctx, eng, id)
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

	if err := engDelete(ctx, eng, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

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
	fn := rng.NewUUID()
	makeID := func() ulid.ULID {
		return rng.NewULID(uint64(clock.NowMS()))
	}
	makeCreate := func(id ulid.ULID, idem string) statestore.CreateRecordReq {
		return testCreateReqFor(id, acct, fn, idem, []byte(`{"name":"mkey/evt"}`))
	}
	makeMigrate := func(id ulid.ULID, idem string, evts [][]byte) statestore.CreateRecordReq {
		req := testCreateReqFor(id, acct, fn, idem, evts...)
		req.ReplaceIfExists = true
		return req
	}

	// 1. Create(r1, "K") -> Migrate(r1, "K2") -> Delete(r1) -> +6m -> Create(r2, "K").
	r1 := makeID()
	st1, err := eng.CreateRecord(ctx, makeCreate(r1, "K"))
	if err != nil {
		t.Fatalf("Create r1: %v", err)
	}
	if _, err := eng.CreateRecord(ctx, makeMigrate(r1, "K2", st1.Events)); err != nil {
		t.Fatalf("Migrate r1 K->K2: %v", err)
	}
	// While r1 is still live, Create(r2, "K") must still return ErrAlreadyExists with r1!
	if dupSt, err := eng.CreateRecord(ctx, makeCreate(makeID(), "K")); !errors.Is(err, statestore.ErrAlreadyExists) || dupSt.Meta.ID != r1 {
		t.Fatalf("Create(r2, K) while live = (%v, %v), want (%v, ErrAlreadyExists)", dupSt.Meta.ID, err, r1)
	}
	if err := engDelete(ctx, eng, r1); err != nil {
		t.Fatalf("Delete r1: %v", err)
	}
	// Advance past 5-minute RunIndex tombstone retention (still well within 24h idem TTL).
	clock.Advance(6 * time.Minute)

	r2 := makeID()
	tombSt, err := eng.CreateRecord(ctx, makeCreate(r2, "K"))
	if !errors.Is(err, statestore.ErrTombstoned) || tombSt.TombstoneID != r1 {
		t.Fatalf("Create(r2, K) after Migrate+Delete+6m = (%v, %v), want (%v, ErrTombstoned)",
			tombSt.TombstoneID, err, r1)
	}
	if ex, _ := eng.RecordExists(ctx, r1); ex {
		t.Fatalf("RecordExists(r1) = true after Create(r2, K); deleted run r1 was resurrected!")
	}
	if ex, _ := eng.RecordExists(ctx, r2); ex {
		t.Fatalf("RecordExists(r2) = true, want false")
	}
	// New key "K2" must ALSO return ErrTombstoned, while recreating r1
	// with a brand-new key "K3" is allowed.
	if _, err := eng.CreateRecord(ctx, makeCreate(makeID(), "K2")); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("Create(K2) after Delete+6m err = %v, want ErrTombstoned", err)
	}
	if _, err := eng.CreateRecord(ctx, makeCreate(r1, "K3")); err != nil {
		t.Fatalf("Create(r1, K3) after Delete+6m err = %v, want nil", err)
	}
	if err := engDelete(ctx, eng, r1); err != nil {
		t.Fatalf("Delete recreated r1: %v", err)
	}

	// 2. Chained Migrate key changes (A -> B -> C) -> Delete -> +6m:
	//    - "chain-A" (registered by Create) and "chain-C" (current key at Delete) are tombstoned.
	//    - "chain-B" (transient Migrate key never registered in idemStore and overwritten
	//      before Delete) must NOT be claimed or tombstoned by rc.
	rc := makeID()
	stC, err := eng.CreateRecord(ctx, makeCreate(rc, "chain-A"))
	if err != nil {
		t.Fatalf("Create chain-A: %v", err)
	}
	for _, nextK := range []string{"chain-B", "chain-C"} {
		if _, err := eng.CreateRecord(ctx, makeMigrate(rc, nextK, stC.Events)); err != nil {
			t.Fatalf("Migrate %s: %v", nextK, err)
		}
	}
	if err := engDelete(ctx, eng, rc); err != nil {
		t.Fatalf("Delete chain: %v", err)
	}
	clock.Advance(6 * time.Minute)
	for _, k := range []string{"chain-A", "chain-C"} {
		if _, err := eng.CreateRecord(ctx, makeCreate(makeID(), k)); !errors.Is(err, statestore.ErrTombstoned) {
			t.Fatalf("Create(%s) after chained Migrate+Delete+6m err = %v, want ErrTombstoned", k, err)
		}
	}
	if _, err := eng.CreateRecord(ctx, makeCreate(makeID(), "chain-B")); err != nil {
		t.Fatalf("Create(chain-B) after transient Migrate overwrite err = %v, want nil", err)
	}

	// 3. Migrated-only runs (never created via Create) -> Delete -> +6m -> ErrTombstoned.
	rmExp := makeID()
	if _, err := eng.CreateRecord(ctx, makeMigrate(rmExp, "mig-only-exp", [][]byte{[]byte(`{"name":"mig/only"}`)})); err != nil {
		t.Fatalf("Migrate rmExp: %v", err)
	}
	rmEmpty := makeID()
	if _, err := eng.CreateRecord(ctx, makeMigrate(rmEmpty, "", [][]byte{[]byte(`{"name":"mig/empty"}`)})); err != nil {
		t.Fatalf("Migrate rmEmpty: %v", err)
	}
	if err := engDelete(ctx, eng, rmExp); err != nil {
		t.Fatalf("Delete rmExp: %v", err)
	}
	if err := engDelete(ctx, eng, rmEmpty); err != nil {
		t.Fatalf("Delete rmEmpty: %v", err)
	}
	clock.Advance(6 * time.Minute)

	if st, err := eng.CreateRecord(ctx, makeCreate(makeID(), "mig-only-exp")); !errors.Is(err, statestore.ErrTombstoned) || st.TombstoneID != rmExp {
		t.Fatalf("Create(mig-only-exp) after Delete+6m = (%v, %v), want (%v, ErrTombstoned)",
			st.TombstoneID, err, rmExp)
	}
	if st, err := eng.CreateRecord(ctx, makeCreate(rmEmpty, "")); !errors.Is(err, statestore.ErrTombstoned) || st.TombstoneID != rmEmpty {
		t.Fatalf("Create(rmEmpty, '') after Delete+6m = (%v, %v), want (%v, ErrTombstoned)",
			st.TombstoneID, err, rmEmpty)
	}

	// 4. Advance past 24h TTL -> keys expire cleanly and Create succeeds.
	clock.Advance(testDefaultKeyTTL + time.Second)
	idFresh := makeID()
	if _, err := eng.CreateRecord(ctx, makeCreate(idFresh, "K")); err != nil {
		t.Fatalf("Create(K) after 24h expiry: %v", err)
	}
	if err := engDelete(ctx, eng, idFresh); err != nil {
		t.Fatalf("Delete idFresh: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineAuxCapacityRefusesWithoutEvictingLive fills idemStore and
// claimStore stripes with unexpired entries.  Extra CreateRecord and
// AcquireLease calls fail with ErrIdemFull or ErrClaimFull and count in
// RejectedFull, no live entry is evicted, and no chunk or index slot leaks.
// The stores accept new entries again once the old entries expire after 24h.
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
	fn := rng.NewUUID()
	evt := []byte(`{"name":"aux/cap"}`)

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
		id  ulid.ULID
		key string
	}
	var created []liveRec
	var rejectedIdemKey string

	for i, key := range idemStripeKeys {
		id := rng.NewULID(uint64(clock.NowMS()) + uint64(i))
		_, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, key, evt))
		if errors.Is(err, ErrIdemFull) {
			if rejectedIdemKey == "" {
				rejectedIdemKey = key
			}
			// Rejected Create must NOT leave a stale RunIndex entry!
			if ex, exErr := eng.RecordExists(ctx, id); exErr != nil || ex {
				t.Fatalf("RecordExists after ErrIdemFull = (%v, %v), want (false, nil)", ex, exErr)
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

	// Verify 100% of previously created unexpired keys are STILL live and return ErrAlreadyExists.
	for _, rec := range created {
		dupID := rng.NewULID(uint64(clock.NowMS()) + 99999)
		st, err := eng.CreateRecord(ctx, testCreateReqFor(dupID, acct, fn, rec.key, evt))
		if !errors.Is(err, statestore.ErrAlreadyExists) || st.Meta.ID != rec.id {
			t.Fatalf("existing unexpired key %q was evicted! Create = (%v, %v), want (%v, ErrAlreadyExists)",
				rec.key, st.Meta.ID, err, rec.id)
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

	var claimedKeys []statestore.Key128
	var rejectedClaimKey statestore.Key128
	hasRejectedClaim := false

	for i, key := range claimStripeKeys {
		rid := rng.NewULID(uint64(clock.NowMS()) + uint64(i))
		ck := testClaimKey128(acct, fn, rid, key)
		c, err := engClaim(ctx, eng, ck)
		if errors.Is(err, ErrClaimFull) {
			if c.Claimed() {
				t.Fatalf("AcquireLease returned Claimed()==true with ErrClaimFull")
			}
			if !hasRejectedClaim {
				rejectedClaimKey = ck
				hasRejectedClaim = true
			}
			continue
		}
		if err != nil || !c.Claimed() {
			t.Fatalf("AcquireLease %d = (%v, %v), want (true, nil)", i, c.Claimed(), err)
		}
		claimedKeys = append(claimedKeys, ck)
	}
	if len(claimedKeys) != claimStripeCap {
		t.Fatalf("claimed = %d, want exact stripe capacity %d", len(claimedKeys), claimStripeCap)
	}
	if !hasRejectedClaim {
		t.Fatalf("expected ErrClaimFull rejections once stripe 0 filled (stats=%+v)", eng.ClaimStats())
	}
	if cst := eng.ClaimStats(); cst.RejectedFull < 8 {
		t.Fatalf("ClaimStats().RejectedFull = %d, want >= 8 (stats=%+v)", cst.RejectedFull, cst)
	}

	// Verify 100% of active unexpired claims remain held (zero double claims!).
	for i, ck := range claimedKeys {
		c, err := engClaim(ctx, eng, ck)
		if err != nil || c.Claimed() {
			t.Fatalf("existing unexpired claim #%d was evicted! got (%v, %v), want (false, nil)",
				i, c.Claimed(), err)
		}
	}

	// --- Part C: Advance 24h + 1s -> both idemStore and claimStore sweep expired entries & succeed ---
	clock.Advance(testDefaultKeyTTL + time.Second)

	freshID := rng.NewULID(uint64(clock.NowMS()))
	if _, err := eng.CreateRecord(ctx, testCreateReqFor(freshID, acct, fn, rejectedIdemKey, evt)); err != nil {
		t.Fatalf("Create after 24h expiry err = %v, want nil", err)
	}
	created = append(created, liveRec{id: freshID, key: rejectedIdemKey})

	cAfter, err := engClaim(ctx, eng, rejectedClaimKey)
	if err != nil || !cAfter.Claimed() {
		t.Fatalf("AcquireLease after 24h expiry = (%v, %v), want (true, nil)", cAfter.Claimed(), err)
	}
	_ = cAfter.Release(ctx)

	for _, rec := range created {
		if err := engDelete(ctx, eng, rec.id); err != nil {
			t.Fatalf("Delete %s: %v", rec.id, err)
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
	fn := rng.NewUUID()
	ttlMS := testDefaultKeyTTL.Milliseconds()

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
		claim       testLease
		expiresAtMS int64
	}
	type runShadow struct {
		id         ulid.ULID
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
			id := rng.NewULID(uint64(nowMS))
			st, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, key, []byte(fmt.Sprintf(`{"op":%d,"k":%q}`, op, key))))
			if isCapacityErr(err) {
				if ex, _ := eng.RecordExists(ctx, id); ex {
					t.Fatalf("op %d: Create capacity err=%v left live run %s", op, err, id)
				}
				continue
			}
			active := idemMap[key]
			if active != nil {
				// Global safety invariants:
				//   - Never 2 live runs for same unexpired key.
				//   - Never resurrection after Delete within 24h.
				if err == nil {
					t.Fatalf("op %d: Create(%s, key=%q) succeeded while unexpired shadow active: %+v", op, id, key, active)
				}
				if active.tombstoned {
					if !errors.Is(err, statestore.ErrTombstoned) {
						t.Fatalf("op %d: Create(tombstoned key=%q) err = %v, want ErrTombstoned", op, key, err)
					}
					if orig, ok := runs[active.runID]; ok && !orig.live {
						if ex, _ := eng.RecordExists(ctx, orig.id); ex {
							t.Fatalf("op %d: deleted run %s resurrected!", op, orig.id)
						}
					}
				} else if orig, ok := runs[active.runID]; ok && orig.live {
					if !errors.Is(err, statestore.ErrAlreadyExists) || st.Meta.ID != active.runID {
						t.Fatalf("op %d: Create(live key=%q) = (%v, %v), want (%v, ErrAlreadyExists)",
							op, key, st.Meta.ID, err, active.runID)
					}
				}
				continue
			}
			if err != nil {
				t.Fatalf("op %d: Create(%s, key=%q) unexpected err: %v", op, id, key, err)
			}
			rs := &runShadow{id: id, live: true, currentKey: key, allKeys: []string{key}}
			runs[id] = rs
			runOrder = append(runOrder, id)
			idemMap[key] = &idemShadow{runID: id, expiresAtMS: nowMS + ttlMS}

		case roll < 44:
			// AppendItem with bimodal payloads (tiny 64B or medium/large 8KB..512KB).
			rs := runs[runOrder[rng.IntN(len(runOrder))]]
			var sz int
			if rng.Chance(0.8) {
				sz = 64
			} else {
				sz = 8*1024 + rng.IntN(256*1024)
			}
			payload := bytes.Repeat([]byte("s"), sz)
			payload[0], payload[len(payload)-1] = '"', '"'
			_, err := engAppendItem(ctx, eng, rs.id, fmt.Sprintf("sq-s-%d", op), payload, 0)
			if err != nil && !isCapacityErr(err) && !errors.Is(err, statestore.ErrNotFound) {
				t.Fatalf("op %d: AppendItem unexpected err: %v", op, err)
			}

		case roll < 54:
			// SetPending + PutSubRecord.
			rs := runs[runOrder[rng.IntN(len(runOrder))]]
			if rng.Chance(0.5) {
				err := eng.SetPending(ctx, rs.id, []string{fmt.Sprintf("p-%d", op%10), fmt.Sprintf("p-%d", (op+1)%10)})
				if err != nil && !isCapacityErr(err) {
					t.Fatalf("op %d: SetPending unexpected err: %v", op, err)
				}
			} else {
				in := []byte(`{"x":1}`)
				if rng.Chance(0.15) {
					big := bytes.Repeat([]byte("d"), 256*1024)
					big[0], big[len(big)-1] = '"', '"'
					in = big
				}
				err := engPutSubRecord(ctx, eng, rs.id, statestore.SubRecord{
					Key:     fmt.Sprintf("d-%d", op%25),
					Label:   "sq-fn",
					Status:  testSubStatusAfterRun,
					Payload: in,
				})
				if err != nil && !isCapacityErr(err) && !errors.Is(err, statestore.ErrNotFound) &&
					!errors.Is(err, statestore.ErrLimitExceeded) && !errors.Is(err, statestore.ErrAggregateExceeded) {
					t.Fatalf("op %d: PutSubRecord unexpected err: %v", op, err)
				}
			}

		case roll < 68:
			// Migrate overwriting an existing live or tombstoned run with a changed key!
			rs := runs[runOrder[rng.IntN(len(runOrder))]]
			newKey := pickKey()
			req := testCreateReqFor(rs.id, acct, fn, newKey, []byte(fmt.Sprintf(`{"mig":%d}`, op)))
			req.ReplaceIfExists = true
			_, err := eng.CreateRecord(ctx, req)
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
				delete(deletedRunExp, rs.id)
			}
			rs.live = true
			rs.migrated = true
			rs.currentKey = newKey

		case roll < 82:
			// Delete a run and update shadow tombstones.
			rs := runs[runOrder[rng.IntN(len(runOrder))]]
			if err := engDelete(ctx, eng, rs.id); err != nil {
				t.Fatalf("op %d: Delete unexpected err: %v", op, err)
			}
			if rs.live {
				rs.live = false
				tombAny := false
				for _, k := range rs.allKeys {
					if cur, ok := idemMap[k]; ok && cur.runID == rs.id {
						cur.tombstoned = true
						tombAny = true
					} else if rs.migrated && !ok {
						// Best-effort tombstone on migrated key; only track if idemStore actually stored it.
						if res, _ := eng.LookupLocalKey(ctx, testKey128Explicit(acct, k)); res.Status == statestore.TTLKeyTombstone && res.Value == rs.id {
							idemMap[k] = &idemShadow{runID: rs.id, expiresAtMS: nowMS + ttlMS, tombstoned: true}
						}
					}
				}
				if rs.migrated || tombAny {
					deletedRunExp[rs.id] = nowMS + ttlMS
				}
			}

		case roll < 96:
			// AcquireLease / Release invariant: NEVER 2 active claims for same unexpired key.
			ck := fmt.Sprintf("sq-claim-%d", rng.IntN(keyDomain))
			if existing, ok := claimMap[ck]; ok && rng.Chance(0.35) {
				if err := existing.claim.Release(ctx); err != nil {
					t.Fatalf("op %d: Claim.Release: %v", op, err)
				}
				delete(claimMap, ck)
				continue
			}
			rid := rng.NewULID(uint64(nowMS))
			c, err := engClaim(ctx, eng, testClaimKey128(acct, fn, rid, ck))
			if isCapacityErr(err) {
				if c.Claimed() {
					t.Fatalf("op %d: AcquireLease returned Claimed()==true with %v", op, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("op %d: AcquireLease unexpected err: %v", op, err)
			}
			if _, held := claimMap[ck]; held {
				if c.Claimed() {
					t.Fatalf("op %d: DOUBLE CLAIM on unexpired key %q!", op, ck)
				}
			} else {
				if !c.Claimed() {
					t.Fatalf("op %d: expected AcquireLease(%q) to succeed", op, ck)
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
		if err := engDelete(ctx, eng, runs[rid].id); err != nil {
			t.Fatalf("quiescence Delete(%s): %v", rid, err)
		}
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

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
		fn := rng.NewUUID()
		bigStep := bytes.Repeat([]byte("R"), 900*1024) // Class 4 (1 MB) -> spans multiple slabs
		bigStep[0], bigStep[len(bigStep)-1] = '"', '"'

		var ids []ulid.ULID
		for i := 0; i < 12; i++ {
			id := rng.NewULID(uint64(clock.NowMS()) + uint64(i))
			if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"idle/rel"}`))); err != nil {
				t.Fatalf("Create %d: %v", i, err)
			}
			if _, err := engAppendItem(ctx, eng, id, "big", bigStep, 0); err != nil {
				t.Fatalf("AppendItem %d: %v", i, err)
			}
			ids = append(ids, id)
		}
		for _, id := range ids {
			if err := engDelete(ctx, eng, id); err != nil {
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
			id := rng.NewULID(uint64(clock.NowMS()) + uint64(100+i))
			if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"idle/reuse"}`))); err != nil {
				t.Fatalf("Create reuse %d: %v", i, err)
			}
			if _, err := engAppendItem(ctx, eng, id, "big", bigStep, 0); err != nil {
				t.Fatalf("AppendItem reuse %d: %v", i, err)
			}
			got, err := eng.LoadItemsByID(ctx, id, []string{"big"})
			if err != nil || !bytes.Equal(got["big"], bigStep) {
				t.Fatalf("LoadItemsByID reuse %d failed: err=%v len=%d", i, err, len(got["big"]))
			}
			ids = append(ids, id)
		}
		for _, id := range ids {
			if err := engDelete(ctx, eng, id); err != nil {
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

				id := rng.NewULID(uint64(clock.NowMS()))
				if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, "", []byte(`{"name":"corrupt/pend"}`))); err != nil {
					t.Fatalf("CreateRecord: %v", err)
				}
				if _, err := engAppendItem(ctx, eng, id, "s0", []byte(`{"ok":0}`), 0); err != nil {
					t.Fatalf("AppendItem s0: %v", err)
				}

				if external {
					pends := make([]string, 300)
					for i := range pends {
						pends[i] = fmt.Sprintf("ext-pending-item-%04d", i)
					}
					if err := eng.SetPending(ctx, id, pends); err != nil {
						t.Fatalf("SetPending external: %v", err)
					}
				} else {
					if err := eng.SetPending(ctx, id, []string{"p1", "p2"}); err != nil {
						t.Fatalf("SetPending inline: %v", err)
					}
				}

				beforeMD, beforeStack, err := engLoadMeta(ctx, eng, id)
				if err != nil {
					t.Fatalf("LoadMeta before: %v", err)
				}
				beforeSteps, err := engLoadItems(ctx, eng, id)
				if err != nil {
					t.Fatalf("LoadItems before: %v", err)
				}
				beforeChunks := eng.ResourceStats().AllocatedHotChunks

				// Corrupt Pending count so decodePendingSet fails with ErrCorruptFrame.
				ent, ok := eng.IndexLookup(id)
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

				// AppendItem MUST return ErrCorruptFrame without partially writing the item!
				if _, err := engAppendItem(ctx, eng, id, "p1", []byte(`{"should":"not-persist"}`), 0); !errors.Is(err, ErrCorruptFrame) {
					restore()
					t.Fatalf("AppendItem with corrupt pending err = %v, want ErrCorruptFrame", err)
				}
				restore()

				afterMD, afterStack, err := engLoadMeta(ctx, eng, id)
				if err != nil {
					t.Fatalf("LoadMeta after: %v", err)
				}
				afterSteps, err := engLoadItems(ctx, eng, id)
				if err != nil {
					t.Fatalf("LoadItems after: %v", err)
				}
				if afterMD.StepCount != beforeMD.StepCount ||
					afterMD.StateSize != beforeMD.StateSize ||
					!reflect.DeepEqual(afterStack, beforeStack) ||
					!reflect.DeepEqual(afterSteps, beforeSteps) ||
					eng.ResourceStats().AllocatedHotChunks != beforeChunks {
					t.Fatalf("corrupt pending caused partial write!\nbefore: steps=%v stack=%v metrics=(%d,%d) chunks=%d\nafter:  steps=%v stack=%v metrics=(%d,%d) chunks=%d",
						beforeSteps, beforeStack, beforeMD.StepCount, beforeMD.StateSize, beforeChunks,
						afterSteps, afterStack, afterMD.StepCount, afterMD.StateSize, eng.ResourceStats().AllocatedHotChunks)
				}

				if err := engDelete(ctx, eng, id); err != nil {
					t.Fatalf("Delete: %v", err)
				}
				if err := sim.VerifyConservation(eng); err != nil {
					t.Fatalf("VerifyConservation: %v", err)
				}
			})
		}
	})
}

// TestEngineSaveStepAndConsumePauseNoUAFUnderPoison races identical AppendItem
// retries with a Delete that frees and poisons the slab chunks of the run.
// The retries must not read freed slab memory after sp.mu.Unlock, and must not
// return a false ErrDuplicateItem.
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

	acct, fn := rng.NewUUID(), rng.NewUUID()
	evt := []byte(`{"name":"uaf/poison"}`)

	// Exercise both inline steps (inside HeadChunk) and external steps (> 4 KiB).
	payloads := [][]byte{
		[]byte(`{"step":"inline-payload","v":1234567890}`),
		bytes.Repeat([]byte("x"), 6000),
	}
	payloads[1][0], payloads[1][len(payloads[1])-1] = '"', '"'

	const rounds = 60
	for r := 0; r < rounds; r++ {
		payload := payloads[r%len(payloads)]
		id := rng.NewULID(uint64(clock.NowMS()))
		if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", evt)); err != nil {
			t.Fatalf("round %d Create: %v", r, err)
		}
		if _, err := engAppendItem(ctx, eng, id, "s1", payload, 0); err != nil {
			t.Fatalf("round %d seed AppendItem: %v", r, err)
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

		// 6 concurrent workers hammer identical AppendItem retries.
		for w := 0; w < 6; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				for i := 0; i < 40; i++ {
					_, err := engAppendItem(ctx, eng, id, "s1", payload, 0)
					if errors.Is(err, statestore.ErrDuplicateItem) {
						setErr(fmt.Errorf("round %d: false ErrDuplicateItem on identical AppendItem (UAF poison read!)", r))
						return
					}
					if err != nil && !errors.Is(err, statestore.ErrIdempotentItem) && !errors.Is(err, statestore.ErrNotFound) {
						setErr(fmt.Errorf("round %d AppendItem: %w", r, err))
						return
					}
				}
			}()
		}

		// Deleter frees & poisons off-heap chunks while retries are actively in flight.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			if err := engDelete(ctx, eng, id); err != nil {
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
// ErrTombstoned, and allows recreation with a brand-new explicit key.
func TestEngineEmptyKeyDeleteUsesSingleIdemSlot(t *testing.T) {
	ctx := context.Background()
	rng := sim.NewRand(8001)
	clock := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

	eng, err := New(WithClock(clock), WithArenaBytes(16<<20), WithPoisonOnFree(true), WithKeyTTL(24*time.Hour), WithClaimTTL(24*time.Hour))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id := rng.NewULID(uint64(clock.NowMS()))
	acct := rng.NewUUID()
	fn := rng.NewUUID()
	if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"empty-key-1slot"}`))); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if got := eng.IdemStats().LiveEntries; got != 1 {
		t.Fatalf("IdemStats().LiveEntries after Create = %d, want 1", got)
	}
	// Duplicate Create with empty key sees live entry -> ErrAlreadyExists.
	if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"dup"}`))); !errors.Is(err, statestore.ErrAlreadyExists) {
		t.Fatalf("dup Create = %v, want ErrAlreadyExists", err)
	}

	// Delete flips the EXACT same slot in-place: LiveEntries MUST remain 1 (NOT 2)!
	if err := engDelete(ctx, eng, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := eng.IdemStats().LiveEntries; got != 1 {
		t.Fatalf("IdemStats().LiveEntries after empty-key Delete = %d, want 1 (allocated 2 slots!)", got)
	}

	// Recreating same RunID with empty key MUST return ErrTombstoned.
	if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"resurrect-empty"}`))); !errors.Is(err, statestore.ErrTombstoned) {
		t.Fatalf("Create(r1, '') after empty-key Delete = %v, want ErrTombstoned", err)
	}

	// Recreating same RunID with a brand-new explicit key is ALLOWED.
	if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "K2", []byte(`{"name":"recreate-new-key"}`))); err != nil {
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

	acct, fn := rng.NewUUID(), rng.NewUUID()

	// Install a migrated-only run with explicit key "mig-full-key" (not yet in idemStore).
	targetID := rng.NewULID(uint64(clock.NowMS()))
	targetKey := "mig-full-key"
	req := testCreateReqFor(targetID, acct, fn, targetKey, []byte(`{"name":"atomic-del"}`))
	req.ReplaceIfExists = true
	if _, err := eng.CreateRecord(ctx, req); err != nil {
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
	if err := engDelete(ctx, eng, targetID); !errors.Is(err, ErrIdemFull) {
		t.Fatalf("Delete on full target stripe = %v, want ErrIdemFull", err)
	}
	ex, err := eng.RecordExists(ctx, targetID)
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

	id := rng.NewULID(uint64(clock.NowMS()))
	acct := rng.NewUUID()
	fn := rng.NewUUID()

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
						req := testCreateReqFor(id, acct, fn, fmt.Sprintf("k-%d-%d-%d", round, w, i), []byte(`{"name":"mig"}`))
						req.ReplaceIfExists = true
						_, _ = eng.CreateRecord(ctx, req)
					} else {
						_ = engDelete(ctx, eng, id)
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		ex, err := eng.RecordExists(ctx, id)
		if err != nil {
			t.Fatalf("round %d RecordExists: %v", round, err)
		}
		if ex {
			if _, _, err := engLoadMeta(ctx, eng, id); err != nil {
				t.Fatalf("round %d LoadMeta on live run failed: %v", round, err)
			}
		} else {
			if _, _, err := engLoadMeta(ctx, eng, id); !errors.Is(err, statestore.ErrNotFound) {
				t.Fatalf("round %d LoadMeta on deleted run = %v, want ErrNotFound", round, err)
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
