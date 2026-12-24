package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func TestAbortSnapshotInstallKeepsMaintenanceAndWALReclaimPausedAndPreventsColdLocABA(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9401))
	coldFS := sim.NewSimFS(sim.NewRand(9402))

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithFlushAge(5*time.Second),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// create run A and flush it to cold so RunIndex contains a ColdLoc in blk-000001.dat.
	idA := makeFenceTestRunID(1)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(idA, "abort-k-a")); err != nil {
		t.Fatalf("CreateRecord(A): %v", err)
	}
	if _, err := engAppendItem(ctx, eng, idA, "s1", bytes.Repeat([]byte(`"alpha"`), 64), 0); err != nil {
		t.Fatalf("AppendItem(A): %v", err)
	}
	if err := eng.FlushRun(idA); err != nil {
		t.Fatalf("FlushRun(A): %v", err)
	}
	entA, found := eng.index.Lookup(idA)
	if !found || entA.TierState() != TierCold || entA.ColdLoc() == 0 {
		t.Fatalf("expected run A TierCold with non-zero ColdLoc, got found=%v ent=%+v", found, entA)
	}
	coldLocA := cold.ColdLoc(entA.ColdLoc())

	// Create hot run B, a claim, and enough WAL traffic to seal WAL segments.
	idB := makeFenceTestRunID(2)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(idB, "abort-k-b")); err != nil {
		t.Fatalf("CreateRecord(B): %v", err)
	}
	for i := 0; i < 6; i++ {
		if _, err := engAppendItem(ctx, eng, idB, fmt.Sprintf("step-%d", i), bytes.Repeat([]byte(`"beta"`), 80), 0); err != nil {
			t.Fatalf("AppendItem(B, %d): %v", i, err)
		}
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	if err := eng.rt.WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	walStatsBefore := eng.WALStats()
	if walStatsBefore.SealedSegments == 0 {
		t.Fatalf("expected at least 1 sealed WAL segment before install wipe, got %+v", walStatsBefore)
	}

	// Begin snapshot install wipe.
	if err := eng.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	if !eng.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == true after WipeColdAndAuxForInstall")
	}

	// ApplyReplicatedWithCommit must reject while snapshotInstalling is true.
	if err := eng.ApplyReplicatedWithCommit(nil, eng.rt.WAL().ShardDurableLSN(1)); !errors.Is(err, ErrFenced) {
		t.Fatalf("ApplyReplicatedWithCommit during snapshot install err = %v, want ErrFenced", err)
	}

	// Write partial cold block file to simulate an aborted mid-transfer.
	if err := eng.WriteColdBlockChunk("blk-000009.dat", 0, make([]byte, cold.PageSize)); err != nil {
		t.Fatalf("WriteColdBlockChunk: %v", err)
	}

	// Abort the snapshot install.
	eng.AbortSnapshotInstall()

	// NeedsCatchup and install.inprogress MUST remain latched, and partial files MUST be wiped.
	if !eng.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == true after AbortSnapshotInstall")
	}
	hasMarker, err := HasInstallMarker(coldFS)
	if err != nil || !hasMarker {
		t.Fatalf("HasInstallMarker after AbortSnapshotInstall = (%v, %v), want (true, nil)", hasMarker, err)
	}
	coldNames, err := coldFS.List()
	if err != nil {
		t.Fatalf("coldFS.List: %v", err)
	}
	for _, name := range coldNames {
		if strings.HasPrefix(name, "blk-") {
			t.Fatalf("partial cold block file %s survived AbortSnapshotInstall; files=%v", name, coldNames)
		}
	}

	// Advance clock well past flushAge and run EVERY maintenance,
	// flush, defrag, drain, and WAL reclaim path.
	clk.Advance(time.Hour)
	eng.runMaintenanceOnce()
	eng.tombFlushPass()
	if err := eng.FlushRun(idB); err != nil {
		t.Fatalf("FlushRun(B) after abort: %v", err)
	}
	if n, err := eng.FlushAgedRuns(); err != nil || n != 0 {
		t.Fatalf("FlushAgedRuns after abort = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := eng.FlushForPressure(); err != nil || n != 0 {
		t.Fatalf("FlushForPressure after abort = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := eng.FlushForWALBudget(); err != nil || n != 0 {
		t.Fatalf("FlushForWALBudget after abort = (%d, %v), want (0, nil)", n, err)
	}
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones after abort: %v", err)
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock after abort: %v", err)
	}
	if dr, err := eng.DefragStep(); err != nil || dr.RecordsRelocated != 0 {
		t.Fatalf("DefragStep after abort = (%+v, %v), want zero work", dr, err)
	}
	if n, err := eng.DrainBufferedHotRuns(ctx, nil); err != nil || n != 0 {
		t.Fatalf("DrainBufferedHotRuns after abort = (%d, %v), want (0, nil)", n, err)
	}
	if reclaimed, err := eng.ReclaimWAL(0); err != nil || reclaimed != 0 {
		t.Fatalf("ReclaimWAL after abort = (%d, %v), want (0, nil)", reclaimed, err)
	}

	// Verify run B was NOT flushed into wiped block 1 (preventing ColdLoc ABA against run A's ColdLoc),
	// no cold/aux files were written, and WAL segments were NOT reclaimed.
	entB, found := eng.index.Lookup(idB)
	if !found || entB.TierState() != TierHot {
		t.Fatalf("expected run B to stay TierHot while NeedsCatchup is latched, got found=%v ent=%+v (run A ColdLoc=%v)", found, entB, coldLocA)
	}
	coldNames, err = coldFS.List()
	if err != nil {
		t.Fatalf("coldFS.List after maintenance: %v", err)
	}
	for _, name := range coldNames {
		if strings.HasPrefix(name, "blk-") {
			t.Fatalf("cold block %s created after AbortSnapshotInstall; risks ColdLoc ABA with %v", name, coldLocA)
		}
	}
	walStatsAfter := eng.WALStats()
	if walStatsAfter.SealedSegments != walStatsBefore.SealedSegments || walStatsAfter.OldestRetainedLSN != walStatsBefore.OldestRetainedLSN {
		t.Fatalf("WAL reclaimed while NeedsCatchup latched: before=%+v after=%+v", walStatsBefore, walStatsAfter)
	}

	// Completing a subsequent snapshot install clears NeedsCatchup and resumes persistence cleanly.
	if err := eng.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("second WipeColdAndAuxForInstall: %v", err)
	}
	eng.WriteRunCutForTest(t, 0, 0)
	if err := eng.ResetFromColdSnapshot(1, 0, 0); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	if eng.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == false after ResetFromColdSnapshot")
	}
	hasMarker, err = HasInstallMarker(coldFS)
	if err != nil || hasMarker {
		t.Fatalf("HasInstallMarker after ResetFromColdSnapshot = (%v, %v), want (false, nil)", hasMarker, err)
	}
	eng.Unfence(1)
	idC := makeFenceTestRunID(3)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(idC, "post-reset-c")); err != nil {
		t.Fatalf("CreateRecord(C) after reset: %v", err)
	}
	if err := eng.FlushRun(idC); err != nil {
		t.Fatalf("FlushRun(C) after reset: %v", err)
	}
	entC, found := eng.index.Lookup(idC)
	if !found || entC.TierState() != TierCold {
		t.Fatalf("expected run C TierCold after reset, got found=%v ent=%+v", found, entC)
	}
}

func sealAndWaitForPacedDefrag(t *testing.T, eng *Engine, blockID uint32, clk, paceClock *sim.SimClock) {
	t.Helper()
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}

	// only the maintenance clock advances.  the cold copy timer
	// stays blocked until shutdown signals the cold store.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if meta, ok := eng.cold.BlockMetaCopy(blockID); ok && meta.State == cold.BlockDefragging && paceClock.Pending() > 0 {
			return
		}
		clk.Advance(60 * time.Millisecond)
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for the defrag copy timer on block %d", blockID)
}

func TestEngineCloseAndAbandonDoNotDeadlockDuringPacedDefrag(t *testing.T) {
	for _, mode := range []string{"close", "abandon"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			paceClock := sim.NewSimClock(clk.Now())
			walFS := sim.NewSimFS(sim.NewRand(9411))
			coldFS := sim.NewSimFS(sim.NewRand(9412))

			eng, err := New(
				WithClock(clk),
				WithShardID(1),
				WithArenaBytes(4<<20),
				WithMaxRuns(256),
				WithWALStore(walFS, wal.WithPerShardLSN(true)),
				WithColdStore(
					coldFS,
					cold.WithClock(paceClock),
					cold.WithSyncIO(true),
					// 1 byte/sec ensures paceDefrag sleeps on SimClock far beyond the test
					// unless SignalClosing unblocks it.
					cold.WithDefragMaxBytesPerSec(1),
				),
				WithBackgroundMaintenance(50*time.Millisecond),
				WithFlushAge(24*time.Hour),
				WithKeyTTL(24*time.Hour),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			ids := make([]ulid.ULID, 4)
			for i := range ids {
				ids[i] = makeFenceTestRunID(uint64(10 + i))
				if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(ids[i], fmt.Sprintf("defrag-k-%d", i))); err != nil {
					t.Fatalf("CreateRecord(%d): %v", i, err)
				}
				if _, err := engAppendItem(ctx, eng, ids[i], "s1", bytes.Repeat([]byte(`"payload"`), 128), 0); err != nil {
					t.Fatalf("AppendItem(%d): %v", i, err)
				}
				if err := eng.FlushRun(ids[i]); err != nil {
					t.Fatalf("FlushRun(%d): %v", i, err)
				}
			}
			entLive, found := eng.index.Lookup(ids[0])
			if !found || entLive.ColdLoc() == 0 {
				t.Fatalf("expected live cold run, got found=%v ent=%+v", found, entLive)
			}
			targetBlockID := cold.ColdLoc(entLive.ColdLoc()).BlockID()

			// sealing wakes defrag.  finish the deletes first so the
			// worker copies one record and waits for the copy timer.
			for i := 1; i < len(ids); i++ {
				if err := engDelete(ctx, eng, ids[i]); err != nil {
					t.Fatalf("Delete(%d): %v", i, err)
				}
			}
			if err := eng.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}

			sealAndWaitForPacedDefrag(t, eng, targetBlockID, clk, paceClock)

			doneCh := make(chan error, 1)
			go func() {
				if mode == "close" {
					doneCh <- eng.Close()
				} else {
					eng.AbandonAfterCrash()
					doneCh <- nil
				}
			}()

			select {
			case err := <-doneCh:
				if err != nil {
					t.Fatalf("%s returned error: %v", mode, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s deadlocked while maintenance DefragStep was blocked in paceDefrag", mode)
			}
		})
	}
}

func TestApplyReplicatedPreWALValidatesCorruptPayload(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	primWALFS := sim.NewSimFS(sim.NewRand(9431))
	prim, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	id1 := makeFenceTestRunID(301)
	if _, err := prim.CreateRecord(ctx, makeFenceTestCreateState(id1, "prewal-k1")); err != nil {
		t.Fatalf("primary CreateRecord: %v", err)
	}
	if err := prim.FlushWAL(); err != nil {
		t.Fatalf("primary FlushWAL: %v", err)
	}
	var primRecs []wal.Record
	if err := prim.rt.WAL().ReplayShard(1, 0, func(rec wal.Record) error {
		primRecs = append(primRecs, cloneEngineWALRecord(rec))
		return nil
	}); err != nil {
		t.Fatalf("primary ReplayShard: %v", err)
	}
	validRec := primRecs[0]

	follWALFS := sim.NewSimFS(sim.NewRand(9432))
	foll, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	// Case 1: Valid rec1 followed by rec2 with a corrupt RecCreateRun payload (but valid WAL hash chain).
	corruptPayload := []byte{0xff, 0x00, 0x01}
	corruptRec := wal.Record{
		ShardID:    1,
		Term:       validRec.Term,
		LSN:        validRec.LSN + 1,
		Type:       wal.RecRunOp,
		Payload:    corruptPayload,
		PrefixHash: wal.NextPrefixHash(validRec.PrefixHash, validRec.Term, validRec.LSN+1, wal.RecRunOp, corruptPayload),
	}
	if err := foll.ApplyReplicatedWithCommit([]wal.Record{validRec, corruptRec}, corruptRec.LSN); err == nil {
		t.Fatal("expected error for batch containing corrupt RecCreateRun payload, got nil")
	}
	if dur := foll.rt.WAL().ShardDurableLSN(1); dur != 0 {
		t.Fatalf("corrupt payload batch poisoned follower WAL: ShardDurableLSN = %d, want 0", dur)
	}
	if got := foll.AppliedLSN(); got != 0 {
		t.Fatalf("follower AppliedLSN = %d, want 0", got)
	}

	// Case 2: RecShardReset followed by a trailing record in the same batch must be rejected pre-WAL.
	resetRec := wal.Record{
		ShardID:    1,
		Term:       2,
		LSN:        10,
		Type:       wal.RecShardReset,
		PrefixHash: 0xdeadbeef,
	}
	trailingRec := wal.Record{
		ShardID:    1,
		Term:       2,
		LSN:        11,
		Type:       wal.RecRunOp,
		Payload:    validRec.Payload,
		PrefixHash: wal.NextPrefixHash(resetRec.PrefixHash, 2, 11, wal.RecRunOp, validRec.Payload),
	}
	resetGenBefore := foll.rt.WAL().ShardResetGen(1)
	if err := foll.ApplyReplicatedWithCommit([]wal.Record{resetRec, trailingRec}, trailingRec.LSN); !errors.Is(err, wal.ErrInvalidRecord) {
		t.Fatalf("trailing record after RecShardReset err = %v, want ErrInvalidRecord", err)
	}
	if foll.rt.WAL().ShardResetGen(1) != resetGenBefore || foll.rt.WAL().ShardDurableLSN(1) != 0 {
		t.Fatalf("trailing-after-reset batch mutated WAL: resetGen=%d (want %d) dur=%d",
			foll.rt.WAL().ShardResetGen(1), resetGenBefore, foll.rt.WAL().ShardDurableLSN(1))
	}

	// Case 3: Valid rec1 followed by rec2 with a mismatched PrefixHash must reject whole batch pre-WAL.
	badHashRec := wal.Record{
		ShardID:    1,
		Term:       validRec.Term,
		LSN:        validRec.LSN + 1,
		Type:       wal.RecRunOp,
		Payload:    validRec.Payload,
		PrefixHash: 0x123456789abcdef0,
	}
	if err := foll.ApplyReplicatedWithCommit([]wal.Record{validRec, badHashRec}, badHashRec.LSN); !errors.Is(err, wal.ErrPrefixHashMismatch) {
		t.Fatalf("bad PrefixHash batch err = %v, want ErrPrefixHashMismatch", err)
	}
	if dur := foll.rt.WAL().ShardDurableLSN(1); dur != 0 {
		t.Fatalf("bad-chain batch partially appended to WAL: ShardDurableLSN = %d, want 0", dur)
	}

	// Follower WAL remains completely clean: applying validRec afterwards succeeds cleanly.
	if err := foll.ApplyReplicatedWithCommit([]wal.Record{validRec}, validRec.LSN); err != nil {
		t.Fatalf("valid ApplyReplicatedWithCommit after rejected batches: %v", err)
	}
	if exists, err := foll.RecordExists(ctx, id1); err != nil || !exists {
		t.Fatalf("expected id1 to exist after valid apply: exists=%v err=%v", exists, err)
	}
}

func TestCreateRecordReuseTombstonePreservesFirstUnflushedLSNOnUncommittedReplay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9441))
	coldFS := sim.NewSimFS(sim.NewRand(9442))

	var commitWrites atomic.Bool
	openEng := func() *Engine {
		var engPtr atomic.Pointer[Engine]
		hook := fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
			if !commitWrites.Load() {
				return context.Canceled
			}
			if e := engPtr.Load(); e != nil {
				e.SetCommittedLSN(rec.LSN)
			}
			return nil
		})
		eng, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithCommitTracking(true),
			WithReplicationHook(hook),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		engPtr.Store(eng)
		return eng
	}

	eng := openEng()

	// LSN 1 (committed): Create run id1 and keep it hot in DRAM.
	commitWrites.Store(true)
	id1 := makeFenceTestRunID(401)
	req1 := makeFenceTestCreateState(id1, "reuse-tomb-k1")
	if _, err := eng.CreateRecord(ctx, req1); err != nil {
		t.Fatalf("CreateRecord(LSN 1): %v", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL(LSN 1): %v", err)
	}
	create1LSN := eng.rt.WAL().ShardDurableLSN(1)
	if err := eng.rt.WAL().PersistCommittedLSN(1, create1LSN); err != nil {
		t.Fatalf("PersistCommittedLSN: %v", err)
	}

	// Capture the encoded RecCreateRun payload so we can append an uncommitted recreate
	// for the same run ID at LSN 3 after an uncommitted delete at LSN 2.
	var createPayload []byte
	if err := eng.rt.WAL().ReplayShard(1, 0, func(rec wal.Record) error {
		if rec.LSN == create1LSN && runWALOpOf(rec) == runWALOpCreate {
			createPayload = append([]byte(nil), rec.Payload...)
		}
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if len(createPayload) == 0 {
		t.Fatal("missing RecCreateRun payload for LSN 1")
	}

	// LSN 2 (uncommitted): Delete run id1 (committedLSN stays at create1LSN).
	commitWrites.Store(false)
	if err := engDelete(ctx, eng, id1); !errors.Is(err, ErrMutationOutcomeUnknown) {
		t.Fatalf("Delete(uncommitted LSN 2) err = %v, want ErrMutationOutcomeUnknown", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL(LSN 2): %v", err)
	}
	delLSN := eng.rt.WAL().ShardDurableLSN(1)
	if delLSN <= create1LSN {
		t.Fatalf("expected delLSN (%d) > create1LSN (%d)", delLSN, create1LSN)
	}

	// LSN 3 (uncommitted): Recreate the exact same run ID in WAL (triggers tombstone reuseSlot on replay).
	stBefore, _ := eng.rt.WAL().ShardState(1)
	recreateLSN := delLSN + 1
	sa, err := eng.rt.WAL().AppendStagedSync(wal.Record{
		ShardID:    1,
		Term:       stBefore.LastTerm,
		LSN:        recreateLSN,
		Type:       wal.RecRunOp,
		Payload:    createPayload,
		PrefixHash: wal.NextPrefixHash(stBefore.PrefixHash, stBefore.LastTerm, recreateLSN, wal.RecRunOp, createPayload),
	}, true)
	if err != nil {
		t.Fatalf("AppendStagedSync(recreate LSN 3): %v", err)
	}
	if err := eng.rt.WAL().WaitDurable(sa); err != nil {
		t.Fatalf("WaitDurable(recreate LSN 3): %v", err)
	}

	// Close and reopen so startup WAL replay replays LSN 1 (committed), LSN 2 (uncommitted delete),
	// and LSN 3 (uncommitted create reusing the tombstone slot).
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eng2 := openEng()
	defer func() { _ = eng2.Close() }()

	if gotCommit := eng2.CommittedLSN(); gotCommit != create1LSN {
		t.Fatalf("reopened CommittedLSN = %d, want %d", gotCommit, create1LSN)
	}

	sp, bi, ok := eng2.index.tryRLockSprig(id1)
	if !ok {
		t.Fatal("tryRLockSprig failed")
	}
	slot, ent, found := sp.findLocked(bi, id1)
	var firstUnflushed, lastMut uint64
	if found {
		firstUnflushed = eng2.slotFirstUnflushedLSNLocked(sp, slot, ent, 0)
		lastMut = eng2.slotLastMutLSNLocked(sp, slot, ent, 0)
	}
	sp.mu.RUnlock()
	if !found || !ent.IsLive() {
		t.Fatalf("expected live entry for id1 after uncommitted replay, got found=%v ent=%+v", found, ent)
	}
	if firstUnflushed != create1LSN {
		t.Fatalf("FirstUnflushedLSN after tombstone reuse on uncommitted replay = %d, want %d (clobbered to %d)",
			firstUnflushed, create1LSN, lastMut)
	}
	if cp := eng2.checkpointLSNUnlocked(); cp > create1LSN {
		t.Fatalf("checkpointLSNUnlocked = %d, must remain <= %d while LSN 2..3 are uncommitted", cp, create1LSN)
	}

	// Rolling back the uncommitted suffix (LSN 2..3) must preserve the committed run from LSN 1.
	if err := eng2.RebuildFromWAL(create1LSN); err != nil {
		t.Fatalf("RebuildFromWAL(create1LSN): %v", err)
	}
	if exists, err := eng2.RecordExists(ctx, id1); err != nil || !exists {
		t.Fatalf("committed run id1 lost after rollback to LSN %d: exists=%v err=%v", create1LSN, exists, err)
	}
}

func TestPinCatchupSnapshotClearsFlushedColdDeletesAndUnblocksWALReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9451))
	coldFS := sim.NewSimFS(sim.NewRand(9452))

	var commitWrites atomic.Bool
	var engPtr atomic.Pointer[Engine]
	hook := fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		if !commitWrites.Load() {
			return context.Canceled
		}
		if e := engPtr.Load(); e != nil {
			e.SetCommittedLSN(rec.LSN)
		}
		return nil
	})

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithCommitTracking(true),
		WithReplicationHook(hook),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	engPtr.Store(eng)
	defer func() { _ = eng.Close() }()

	// Part A: PinCatchupSnapshotUpTo must reject an uncommitted snapLSN when CommitTracking is enabled.
	commitWrites.Store(false)
	idA := makeFenceTestRunID(501)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(idA, "pin-k-a")); !errors.Is(err, ErrMutationOutcomeUnknown) {
		t.Fatalf("CreateRecord(uncommitted A) err = %v, want ErrMutationOutcomeUnknown", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL(A): %v", err)
	}
	lsnA := eng.rt.WAL().ShardDurableLSN(1)
	if snap, err := eng.PinCatchupSnapshotUpTo(lsnA); !errors.Is(err, ErrFenced) {
		if snap != nil {
			snap.Unpin()
		}
		t.Fatalf("PinCatchupSnapshotUpTo(uncommitted %d) err = %v, want ErrFenced", lsnA, err)
	}
	eng.SetCommittedLSN(lsnA)
	if snap, err := eng.PinCatchupSnapshotUpTo(lsnA); err != nil {
		t.Fatalf("PinCatchupSnapshotUpTo(committed %d): %v", lsnA, err)
	} else {
		snap.Unpin()
	}

	// Part B: Deleting a cold run and flushing its tombstone via PinCatchupSnapshotUpTo
	// (SnapshotBlocksUpTo -> sealActiveBlockUpToWriteLocked) must clear unpersistedColdDeletes
	// via OnTombstonesFlushed so ReclaimWAL is never stuck behind a leaked cold-delete pin.
	commitWrites.Store(true)
	if _, err := engAppendItem(ctx, eng, idA, "s1", bytes.Repeat([]byte(`"cold-a"`), 64), 0); err != nil {
		t.Fatalf("AppendItem(A): %v", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL(AppendItem A): %v", err)
	}
	eng.SetCommittedLSN(eng.rt.WAL().ShardDurableLSN(1))
	if err := eng.FlushRun(idA); err != nil {
		t.Fatalf("FlushRun(A): %v", err)
	}

	// Also create and flush idB so we can verify SealActiveBlockUpTo separately.
	idB := makeFenceTestRunID(502)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(idB, "pin-k-b")); err != nil {
		t.Fatalf("CreateRecord(B): %v", err)
	}
	if _, err := engAppendItem(ctx, eng, idB, "s1", bytes.Repeat([]byte(`"cold-b"`), 64), 0); err != nil {
		t.Fatalf("AppendItem(B): %v", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL(B): %v", err)
	}
	eng.SetCommittedLSN(eng.rt.WAL().ShardDurableLSN(1))
	if err := eng.FlushRun(idB); err != nil {
		t.Fatalf("FlushRun(B): %v", err)
	}

	// Delete idA (committed), queue its cold delete into e.cold WITHOUT calling FlushTombstones,
	// and verify unpersistedColdDeletes has the pin.
	if err := engDelete(ctx, eng, idA); err != nil {
		t.Fatalf("Delete(A): %v", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL(Delete A): %v", err)
	}
	delALSN := eng.rt.WAL().ShardDurableLSN(1)
	eng.SetCommittedLSN(delALSN)
	if err := eng.rt.WAL().PersistCommittedLSN(1, delALSN); err != nil {
		t.Fatalf("PersistCommittedLSN(delALSN): %v", err)
	}
	if err := eng.FlushPendingReplicatedContext(ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext(A): %v", err)
	}
	if err := eng.queueUnqueuedColdDeletesLocked(); err != nil {
		t.Fatalf("queueUnqueuedColdDeletesLocked(A): %v", err)
	}
	if !eng.hasUnpersistedColdDeletes() || eng.cold.PendingTombstones() == 0 {
		t.Fatalf("expected queued unpersisted cold delete for idA before PinCatchupSnapshotUpTo (hasUnpersisted=%v pending=%d)",
			eng.hasUnpersistedColdDeletes(), eng.cold.PendingTombstones())
	}

	// PinCatchupSnapshotUpTo flushes tombstones inside cold.SnapshotBlocksUpTo;
	// OnTombstonesFlushed must clear unpersistedColdDeletes immediately.
	snap, err := eng.PinCatchupSnapshotUpTo(delALSN)
	if err != nil {
		t.Fatalf("PinCatchupSnapshotUpTo(delALSN): %v", err)
	}
	snap.Unpin()

	if eng.hasUnpersistedColdDeletes() {
		t.Fatalf("unpersistedColdDeletes leaked after PinCatchupSnapshotUpTo (unpersistedLSN=%d)",
			eng.unpersistedColdDeleteLSN(idA))
	}
	if eng.cold.PendingTombstones() != 0 {
		t.Fatalf("PendingTombstones = %d after PinCatchupSnapshotUpTo, want 0", eng.cold.PendingTombstones())
	}

	// Part C: Verify SealActiveBlockUpTo also clears unpersistedColdDeletes via OnTombstonesFlushed.
	if err := engDelete(ctx, eng, idB); err != nil {
		t.Fatalf("Delete(B): %v", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL(Delete B): %v", err)
	}
	delBLSN := eng.rt.WAL().ShardDurableLSN(1)
	eng.SetCommittedLSN(delBLSN)
	if err := eng.rt.WAL().PersistCommittedLSN(1, delBLSN); err != nil {
		t.Fatalf("PersistCommittedLSN(delBLSN): %v", err)
	}
	if err := eng.FlushPendingReplicatedContext(ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext(B): %v", err)
	}
	if err := eng.queueUnqueuedColdDeletesLocked(); err != nil {
		t.Fatalf("queueUnqueuedColdDeletesLocked(B): %v", err)
	}
	if !eng.hasUnpersistedColdDeletes() {
		t.Fatal("expected unpersisted cold delete for idB before SealActiveBlockUpTo")
	}
	if err := eng.cold.SealActiveBlockUpTo(delBLSN); err != nil {
		t.Fatalf("cold.SealActiveBlockUpTo: %v", err)
	}
	if eng.hasUnpersistedColdDeletes() {
		t.Fatalf("unpersistedColdDeletes leaked after cold.SealActiveBlockUpTo (unpersistedLSN=%d)",
			eng.unpersistedColdDeleteLSN(idB))
	}

	// Seal active WAL segment and verify ReclaimWAL reclaims sealed segments cleanly
	// (no leaked cold-delete pins blocking checkpoint advancement).
	if err := eng.rt.WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}
	if eng.WALStats().SealedSegments == 0 {
		t.Fatal("expected sealed WAL segments before ReclaimWAL")
	}
	reclaimed, err := eng.ReclaimWAL(0)
	if err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("ReclaimWAL reclaimed 0 segments; WAL stats=%+v checkpoint=%d",
			eng.WALStats(), eng.checkpointLSNUnlocked())
	}
}
