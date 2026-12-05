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

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func TestAbortSnapshotInstallKeepsMaintenanceAndWALReclaimPausedAndPreventsColdLocABA(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9401))
	coldFS := sim.NewSimFS(sim.NewRand(9402))
	auxFS := sim.NewSimFS(sim.NewRand(9403))

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithAuxSpillStore(auxFS),
		WithFlushAge(5*time.Second),
		WithAuxSpillAge(5*time.Second),
		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Create run A and flush it to cold so RunIndex holds a ColdLoc in blk-000001.dat.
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
	if !found || entA.TierState != TierCold || entA.ColdLoc == 0 {
		t.Fatalf("expected run A TierCold with non-zero ColdLoc, got found=%v ent=%+v", found, entA)
	}
	coldLocA := cold.ColdLoc(entA.ColdLoc)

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
	if _, _, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(idB, "claim-b")); err != nil {
		t.Fatalf("AcquireLease(B): %v", err)
	}
	if err := eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	if err := eng.wal.SealActiveSegment(); err != nil {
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
	if err := eng.ApplyReplicatedWithCommit(nil, eng.wal.ShardDurableLSN(1)); !errors.Is(err, ErrFenced) {
		t.Fatalf("ApplyReplicatedWithCommit during snapshot install err = %v, want ErrFenced", err)
	}

	// Write partial cold block and aux segment files to simulate an aborted mid-transfer.
	if err := eng.WriteColdBlockChunk("blk-000009.dat", 0, make([]byte, cold.PageSize)); err != nil {
		t.Fatalf("WriteColdBlockChunk: %v", err)
	}
	if err := eng.WriteAuxSegmentChunk("aux-idem-00000009.seg", 0, make([]byte, auxSpillPageSize)); err != nil {
		t.Fatalf("WriteAuxSegmentChunk: %v", err)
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
	auxNames, err := auxFS.List()
	if err != nil {
		t.Fatalf("auxFS.List: %v", err)
	}
	for _, name := range auxNames {
		if strings.HasPrefix(name, "aux-") {
			t.Fatalf("partial aux segment file %s survived AbortSnapshotInstall; files=%v", name, auxNames)
		}
	}

	// Advance clock well past flushAge and auxSpillAge and run EVERY maintenance,
	// flush, spill, defrag, drain, and WAL reclaim path.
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
	if ni, nc, err := eng.SpillAux(); err != nil || ni != 0 || nc != 0 {
		t.Fatalf("SpillAux after abort = (%d, %d, %v), want (0, 0, nil)", ni, nc, err)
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
	if !found || entB.TierState != TierHot {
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
	auxNames, err = auxFS.List()
	if err != nil {
		t.Fatalf("auxFS.List after maintenance: %v", err)
	}
	for _, name := range auxNames {
		if strings.HasPrefix(name, "aux-") {
			t.Fatalf("aux segment %s created after AbortSnapshotInstall", name)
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
	idC := makeFenceTestRunID(3)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(idC, "post-reset-c")); err != nil {
		t.Fatalf("CreateRecord(C) after reset: %v", err)
	}
	if err := eng.FlushRun(idC); err != nil {
		t.Fatalf("FlushRun(C) after reset: %v", err)
	}
	entC, found := eng.index.Lookup(idC)
	if !found || entC.TierState != TierCold {
		t.Fatalf("expected run C TierCold after reset, got found=%v ent=%+v", found, entC)
	}
}

func TestEngineCloseAndAbandonDoNotDeadlockDuringPacedDefrag(t *testing.T) {
	for _, mode := range []string{"close", "abandon"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(9411))
			coldFS := sim.NewSimFS(sim.NewRand(9412))

			eng, err := New(
				WithClock(clk),
				WithShardID(1),
				WithArenaBytes(4<<20),
				WithMaxRuns(256),
				WithAuxMaxEntries(512),
				WithWALStore(walFS, wal.WithPerShardLSN(true)),
				WithColdStore(
					coldFS,
					cold.WithClock(clk),
					cold.WithSyncIO(true),
					// 1 byte/sec ensures paceDefrag sleeps on SimClock far beyond the test
					// unless SignalClosing unblocks it.
					cold.WithDefragMaxBytesPerSec(1),
				),
				WithBackgroundMaintenance(50*time.Millisecond),
				WithFlushAge(24*time.Hour),
				WithKeyTTL(24*time.Hour),
				WithClaimTTL(24*time.Hour),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			// Populate a sparse sealed cold block (1 live run, 3 deleted runs) so
			// maintenanceLoop immediately enters DefragStep -> paceDefrag on the next tick.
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
			if !found || entLive.ColdLoc == 0 {
				t.Fatalf("expected live cold run, got found=%v ent=%+v", found, entLive)
			}
			targetBlockID := cold.ColdLoc(entLive.ColdLoc).BlockID()

			if err := eng.SealActiveColdBlock(); err != nil {
				t.Fatalf("SealActiveColdBlock: %v", err)
			}
			for i := 1; i < len(ids); i++ {
				if err := engDelete(ctx, eng, ids[i]); err != nil {
					t.Fatalf("Delete(%d): %v", i, err)
				}
			}
			if err := eng.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}

			// Advance SimClock once to trigger maintenanceLoop -> DefragStep -> paceDefrag.
			// Do NOT advance SimClock again so paceDefrag's timer cannot fire on its own.
			clk.Advance(60 * time.Millisecond)

			deadline := time.Now().Add(2 * time.Second)
			defragEntered := false
			for time.Now().Before(deadline) {
				if meta, ok := eng.cold.BlockMetaCopy(targetBlockID); ok && meta.State == cold.BlockDefragging {
					defragEntered = true
					break
				}
				time.Sleep(time.Millisecond)
			}
			if !defragEntered {
				t.Fatalf("timed out waiting for background maintenance DefragStep to enter BlockDefragging on block %d", targetBlockID)
			}
			// Give DefragOneBlock a brief moment to reach paceDefrag after relocating the single chunk.
			time.Sleep(15 * time.Millisecond)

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

type failOnceAuxSpillFS struct {
	sys.FileStore
	failNextOpen atomic.Bool
}

func (f *failOnceAuxSpillFS) Open(name string) (sys.File, error) {
	if strings.HasPrefix(name, "aux-idem-") && f.failNextOpen.CompareAndSwap(true, false) {
		return nil, sim.ErrInjectedIO
	}
	return f.FileStore.Open(name)
}

func TestApplyReplicatedCreateRunRetryPreservesLocalIdemKeys(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	primWALFS := sim.NewSimFS(sim.NewRand(9421))
	prim, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(primWALFS, wal.WithPerShardLSN(true)),
		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New primary: %v", err)
	}
	defer func() { _ = prim.Close() }()

	// Create a run with two distinct local idempotency keys on primary.
	runID := makeFenceTestRunID(100)
	req := makeFenceTestCreateState(runID, "retry-idem-primary")
	localKeyA := statestore.Key128{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 1, 2, 3, 4, 5, 6, 7, 8}
	localKeyB := statestore.Key128{0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00, 8, 7, 6, 5, 4, 3, 2, 1}
	req.Keys.LocalKeys = []statestore.Key128{localKeyA, localKeyB}
	if _, err := prim.CreateRecord(ctx, req); err != nil {
		t.Fatalf("primary CreateRecord: %v", err)
	}
	if err := prim.FlushWAL(); err != nil {
		t.Fatalf("primary FlushWAL: %v", err)
	}

	var recs []wal.Record
	if err := prim.wal.ReplayShard(1, 0, func(rec wal.Record) error {
		recs = append(recs, cloneEngineWALRecord(rec))
		return nil
	}); err != nil {
		t.Fatalf("primary ReplayShard: %v", err)
	}
	if len(recs) != 1 || recs[0].Type != wal.RecCreateRun {
		t.Fatalf("expected 1 RecCreateRun record, got %d", len(recs))
	}
	createRec := recs[0]

	// Configure follower with a tiny hot idem table (capacity 1 per stripe) and an
	// auxSpillFS that fails once when spilling the stripe containing localKeyA.
	follWALFS := sim.NewSimFS(sim.NewRand(9422))
	follAuxBase := sim.NewSimFS(sim.NewRand(9423))
	follAuxFS := &failOnceAuxSpillFS{FileStore: follAuxBase}
	foll, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(1), // 1 slot per stripe -> filling localKeyA's stripe forces aux spill on restore
		WithWALStore(follWALFS, wal.WithPerShardLSN(true)),
		WithAuxSpillStore(follAuxFS),
		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New follower: %v", err)
	}
	defer func() { _ = foll.Close() }()

	// Fill every slot in localKeyA's stripe in follower's hot idemStore with unrelated
	// active keys so restoreIdemWithSpill(localKeyA) must spill to auxSpill.
	targetStripe := auxStripeIndex(idemKey(localKeyA))
	stripeSlots := len(foll.idem.stripes[targetStripe].slots)
	for n := 0; n < stripeSlots; n++ {
		var fillerKey idemKey
		copy(fillerKey[8:16], localKeyA[8:16])
		fillerKey[0] = byte(n + 1)
		fillerKey[1] = byte((n + 1) >> 8)
		fillerKey[7] = 0x5a
		if fillerKey == idemKey(localKeyA) || fillerKey == idemKey(localKeyB) {
			fillerKey[6] ^= 0xff
		}
		if err := foll.idem.restoreKeyWithLSN(fillerKey, makeFenceTestRunID(uint64(900+n)), false, clk.NowMS()+time.Hour.Milliseconds(), 0, clk.NowMS()); err != nil {
			t.Fatalf("seed filler idem key %d: %v", n, err)
		}
	}

	// Inject a single auxSpill open failure so the first apply of RecCreateRun creates
	// the run record in RunIndex and then fails inside restoreIdemWithSpill.
	follAuxFS.failNextOpen.Store(true)
	err = foll.ApplyReplicatedWithCommit([]wal.Record{createRec}, createRec.LSN)
	if !errors.Is(err, sim.ErrInjectedIO) {
		t.Fatalf("first ApplyReplicatedWithCommit err = %v, want ErrInjectedIO", err)
	}
	if exists, err := foll.RecordExists(ctx, runID); err != nil || !exists {
		t.Fatalf("expected run record to exist after partial first apply: exists=%v err=%v", exists, err)
	}

	// Retry draining the pending RecCreateRun record; CreateRecord now returns
	// statestore.ErrAlreadyExists, yet BOTH local idempotency keys must still be restored.
	if err := foll.ApplyReplicatedWithCommit(nil, createRec.LSN); err != nil {
		t.Fatalf("retry ApplyReplicatedWithCommit: %v", err)
	}

	for name, lk := range map[string]statestore.Key128{"localKeyA": localKeyA, "localKeyB": localKeyB} {
		dupID := makeFenceTestRunID(200)
		dupReq := makeFenceTestCreateState(dupID, "dup-check")
		dupReq.Keys.LocalKeys = []statestore.Key128{lk}
		sec, err := foll.CreateRecord(ctx, dupReq)
		if !errors.Is(err, statestore.ErrAlreadyExists) {
			t.Fatalf("CreateRecord with %s err = %v, want ErrAlreadyExists (local idem key was lost on retry!)", name, err)
		}
		if sec.Meta.ID != runID {
			t.Fatalf("CreateRecord with %s resolved to run %s, want %s", name, sec.Meta.ID, runID)
		}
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
		WithClaimTTL(24*time.Hour),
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
	if err := prim.wal.ReplayShard(1, 0, func(rec wal.Record) error {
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
		WithClaimTTL(24*time.Hour),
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
		Type:       wal.RecCreateRun,
		Payload:    corruptPayload,
		PrefixHash: wal.NextPrefixHash(validRec.PrefixHash, validRec.Term, validRec.LSN+1, wal.RecCreateRun, corruptPayload),
	}
	if err := foll.ApplyReplicatedWithCommit([]wal.Record{validRec, corruptRec}, corruptRec.LSN); err == nil {
		t.Fatal("expected error for batch containing corrupt RecCreateRun payload, got nil")
	}
	if dur := foll.wal.ShardDurableLSN(1); dur != 0 {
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
		Type:       wal.RecCreateRun,
		Payload:    validRec.Payload,
		PrefixHash: wal.NextPrefixHash(resetRec.PrefixHash, 2, 11, wal.RecCreateRun, validRec.Payload),
	}
	resetGenBefore := foll.wal.ShardResetGen(1)
	if err := foll.ApplyReplicatedWithCommit([]wal.Record{resetRec, trailingRec}, trailingRec.LSN); !errors.Is(err, wal.ErrInvalidRecord) {
		t.Fatalf("trailing record after RecShardReset err = %v, want ErrInvalidRecord", err)
	}
	if foll.wal.ShardResetGen(1) != resetGenBefore || foll.wal.ShardDurableLSN(1) != 0 {
		t.Fatalf("trailing-after-reset batch mutated WAL: resetGen=%d (want %d) dur=%d",
			foll.wal.ShardResetGen(1), resetGenBefore, foll.wal.ShardDurableLSN(1))
	}

	// Case 3: Valid rec1 followed by rec2 with a mismatched PrefixHash must reject whole batch pre-WAL.
	badHashRec := wal.Record{
		ShardID:    1,
		Term:       validRec.Term,
		LSN:        validRec.LSN + 1,
		Type:       wal.RecCreateRun,
		Payload:    validRec.Payload,
		PrefixHash: 0x123456789abcdef0,
	}
	if err := foll.ApplyReplicatedWithCommit([]wal.Record{validRec, badHashRec}, badHashRec.LSN); !errors.Is(err, wal.ErrPrefixHashMismatch) {
		t.Fatalf("bad PrefixHash batch err = %v, want ErrPrefixHashMismatch", err)
	}
	if dur := foll.wal.ShardDurableLSN(1); dur != 0 {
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
			WithClaimTTL(24*time.Hour),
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
	create1LSN := eng.wal.ShardDurableLSN(1)
	if err := eng.wal.PersistCommittedLSN(1, create1LSN); err != nil {
		t.Fatalf("PersistCommittedLSN: %v", err)
	}

	// Capture the encoded RecCreateRun payload so we can append an uncommitted recreate
	// for the same run ID at LSN 3 after an uncommitted delete at LSN 2.
	var createPayload []byte
	if err := eng.wal.ReplayShard(1, 0, func(rec wal.Record) error {
		if rec.LSN == create1LSN && rec.Type == wal.RecCreateRun {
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
	delLSN := eng.wal.ShardDurableLSN(1)
	if delLSN <= create1LSN {
		t.Fatalf("expected delLSN (%d) > create1LSN (%d)", delLSN, create1LSN)
	}

	// LSN 3 (uncommitted): Recreate the exact same run ID in WAL (triggers tombstone reuseSlot on replay).
	stBefore, _ := eng.wal.ShardState(1)
	recreateLSN := delLSN + 1
	sa, err := eng.wal.AppendStagedSync(wal.Record{
		ShardID:    1,
		Term:       stBefore.LastTerm,
		LSN:        recreateLSN,
		Type:       wal.RecCreateRun,
		Payload:    createPayload,
		PrefixHash: wal.NextPrefixHash(stBefore.PrefixHash, stBefore.LastTerm, recreateLSN, wal.RecCreateRun, createPayload),
	}, true)
	if err != nil {
		t.Fatalf("AppendStagedSync(recreate LSN 3): %v", err)
	}
	if err := eng.wal.WaitDurable(sa); err != nil {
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
		firstUnflushed = sp.syncMeta[slot].FirstUnflushedLSN
		lastMut = sp.syncMeta[slot].LastMutLSN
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
		WithClaimTTL(24*time.Hour),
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
	lsnA := eng.wal.ShardDurableLSN(1)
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
	eng.SetCommittedLSN(eng.wal.ShardDurableLSN(1))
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
	eng.SetCommittedLSN(eng.wal.ShardDurableLSN(1))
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
	delALSN := eng.wal.ShardDurableLSN(1)
	eng.SetCommittedLSN(delALSN)
	if err := eng.wal.PersistCommittedLSN(1, delALSN); err != nil {
		t.Fatalf("PersistCommittedLSN(delALSN): %v", err)
	}
	if err := eng.queueCommittedColdDeletesLocked(); err != nil {
		t.Fatalf("queueCommittedColdDeletesLocked(A): %v", err)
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
	delBLSN := eng.wal.ShardDurableLSN(1)
	eng.SetCommittedLSN(delBLSN)
	if err := eng.wal.PersistCommittedLSN(1, delBLSN); err != nil {
		t.Fatalf("PersistCommittedLSN(delBLSN): %v", err)
	}
	if err := eng.queueCommittedColdDeletesLocked(); err != nil {
		t.Fatalf("queueCommittedColdDeletesLocked(B): %v", err)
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
	if err := eng.wal.SealActiveSegment(); err != nil {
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
