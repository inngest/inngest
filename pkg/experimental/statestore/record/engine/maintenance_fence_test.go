package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

var (
	fenceTestAcct = uuid.NewSHA1(uuid.NameSpaceOID, []byte("acct-maint-fence"))
	fenceTestFn   = uuid.NewSHA1(uuid.NameSpaceOID, []byte("fn-maint-fence"))
)

func makeFenceTestRunID(seed uint64) ulid.ULID {
	return ulid.MustNew(1_700_000_000_000+seed, nil)
}

func makeFenceTestCreateState(id ulid.ULID, idemKey string) record.CreateRecordReq {
	return record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
			ID:           id,
			AuxVersion:   2,
			StartedAtSet: true,
			StartedAtMS:  time.Unix(1_700_000_000, 0).UTC().UnixMilli(),
		},
		Events: [][]byte{[]byte(`{"name":"test/event","data":{"n":1}}`)},
		Keys:   testKeysGeneric(id, fenceTestAcct, fenceTestFn, idemKey),
	}
}

type fenceTestRepHook func(ctx context.Context, rec wal.Record) error

func (f fenceTestRepHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

func TestFencedMaintenance_SkipsColdAuxTombstonesDefragAndReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7101))
	coldFS := sim.NewSimFS(sim.NewRand(7102))

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithFlushAge(10*time.Second),

		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 1. Populate a sealed sparse cold block (so DefragStep has an eligible
	// block) and one live cold run that we will delete right before fencing so
	// a cold tombstone is pending.
	coldDead := makeFenceTestRunID(1)
	coldLive := makeFenceTestRunID(2)
	coldToDelete := makeFenceTestRunID(3)
	for i, id := range []ulid.ULID{coldDead, coldLive, coldToDelete} {
		if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id, fmt.Sprintf("cold-k-%d", i))); err != nil {
			t.Fatalf("Create cold %d: %v", i, err)
		}
		if _, err := engAppendItem(ctx, eng, id, "s1", bytes.Repeat([]byte(`"payload"`), 40), 0); err != nil {
			t.Fatalf("AppendItem cold %d: %v", i, err)
		}
		if err := eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun cold %d: %v", i, err)
		}
	}
	if err := engDelete(ctx, eng, coldDead); err != nil {
		t.Fatalf("Delete coldDead: %v", err)
	}
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones coldDead: %v", err)
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}

	// 2. Create a hot run, and delete coldToDelete so
	// a cold tombstone is queued and unpersisted.
	hotID := makeFenceTestRunID(4)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(hotID, "hot-k")); err != nil {
		t.Fatalf("Create hotID: %v", err)
	}
	if err := engDelete(ctx, eng, coldToDelete); err != nil {
		t.Fatalf("Delete coldToDelete: %v", err)
	}
	if err := eng.FlushPendingReplicatedContext(ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext: %v", err)
	}

	// Fence BEFORE advancing time past flushAge so background
	// maintenance sees eligible hot runs, pending cold
	// tombstones, defrag candidates, and sealed WAL segments all while fenced.
	if _, _, _, err := eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if eng.cold.PendingTombstones() == 0 {
		t.Fatalf("expected pending cold tombstone before fenced maintenance pass")
	}
	if len(eng.cold.DefragEligible()) == 0 {
		t.Fatalf("expected at least one defrag-eligible sealed cold block before fenced maintenance pass")
	}

	clk.Advance(time.Minute)

	coldBefore := eng.ColdStats()
	walBefore := eng.WALStats()

	// Run both maintenanceLoop's body and tombFlushLoop's body while fenced.
	eng.runMaintenanceOnce()
	eng.tombFlushPass()

	// Confirm waitTombFlushPass does not block/deadlock when fenced.
	done := make(chan struct{})
	go func() {
		eng.waitTombFlushPass()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waitTombFlushPass deadlocked while engine was fenced")
	}

	// Assert NO persistent cold, tombstone, defrag, or WAL reclaim
	// mutations occurred while fenced.
	if ent, ok := eng.IndexLookup(hotID); !ok || ent.TierState() != TierHot {
		t.Fatalf("hotID flushed while fenced: ok=%v tier=%v, want TierHot", ok, ent.TierState())
	}
	if got := eng.cold.PendingTombstones(); got == 0 {
		t.Fatalf("pending cold tombstones were flushed while fenced")
	}
	coldAfter := eng.ColdStats()
	if coldAfter.PwriteCount != coldBefore.PwriteCount || coldAfter.BytesWritten != coldBefore.BytesWritten || coldAfter.DefraggedBlocks != coldBefore.DefraggedBlocks {
		t.Fatalf("cold store mutated while fenced: before=%+v after=%+v", coldBefore, coldAfter)
	}
	walAfter := eng.WALStats()
	if walAfter.ReclaimedSegments != walBefore.ReclaimedSegments || walAfter.DurableLSN != walBefore.DurableLSN {
		t.Fatalf("WAL mutated/reclaimed while fenced: before=%+v after=%+v", walBefore, walAfter)
	}

	// Unfence and verify maintenance now runs normally.
	eng.Unfence(1)
	eng.runMaintenanceOnce()
	eng.tombFlushPass()

	if ent, ok := eng.IndexLookup(hotID); !ok || ent.TierState() != TierCold {
		t.Fatalf("hotID should flush to cold after Unfence: ok=%v tier=%v", ok, ent.TierState())
	}
	if got := eng.cold.PendingTombstones(); got != 0 {
		t.Fatalf("pending cold tombstones after Unfence = %d, want 0", got)
	}
	if got := eng.ColdStats().DefraggedBlocks; got == 0 {
		t.Fatalf("expected DefragStep to defrag sparse sealed block after Unfence, got DefraggedBlocks=0")
	}
}

func TestResetAndRebuildPreserveCommitTrackingAndSkipRecCheckpoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7301))
	coldFS := sim.NewSimFS(sim.NewRand(7302))

	// Configure like a Replica-managed follower: commitTrackingEnabled=true,
	// no ReplicationHook (commitWaitEnabled=false), and auxSpill == nil.
	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),

		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	eng.EnableCommitTracking(true)
	if !eng.isCommitTracking() {
		t.Fatal("expected commitTrackingEnabled=true")
	}

	// Part 1: ResetFromColdSnapshot must preserve commitTrackingEnabled=true.
	if err := eng.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	eng.WriteRunCutForTest(t, 5, 0)
	if err := eng.ResetFromColdSnapshot(2, 5, 0xABCD); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	if !eng.isCommitTracking() {
		t.Fatal("ResetFromColdSnapshot cleared commitTrackingEnabled to false")
	}

	// Apply enough replicated records to seal a WAL segment so ReclaimWAL runs
	// without appending any unexpected WAL records.
	var recs []wal.Record
	for i := 0; i < 12; i++ {
		rid := makeFenceTestRunID(uint64(30 + i))
		payload, err := encodeWALSaveStep(clk.NowMS(), rid, "s1", bytes.Repeat([]byte(`"z"`), 40), 0, "")
		if err != nil {
			t.Fatalf("encodeWALSaveStep: %v", err)
		}
		recs = append(recs, wal.Record{
			Type:    wal.RecRunOp,
			ShardID: 1,
			Term:    2,
			LSN:     uint64(6 + i),
			Payload: payload,
		})
	}
	// Populate matching PrefixHash chain starting from reset anchor 0xABCD.
	ph := uint64(0xABCD)
	for i := range recs {
		ph = wal.NextPrefixHash(ph, recs[i].Term, recs[i].LSN, recs[i].Type, recs[i].Payload)
		recs[i].PrefixHash = ph
	}
	if err := eng.ApplyReplicated(recs); err != nil {
		t.Fatalf("ApplyReplicated: %v", err)
	}
	if err := eng.rt.WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	_, durBefore, _, hashBefore := eng.WALState()
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL after ResetFromColdSnapshot: %v", err)
	}
	_, durAfter, _, hashAfter := eng.WALState()
	if durAfter != durBefore || hashAfter != hashBefore {
		t.Fatalf("ReclaimWAL appended RecCheckpoint after ResetFromColdSnapshot: before=(%d,0x%x) after=(%d,0x%x)", durBefore, hashBefore, durAfter, hashAfter)
	}

	// Part 2: RebuildFromWAL must also preserve commitTrackingEnabled=true.
	if err := eng.RebuildFromWAL(durBefore); err != nil {
		t.Fatalf("RebuildFromWAL: %v", err)
	}
	if !eng.isCommitTracking() {
		t.Fatal("RebuildFromWAL cleared commitTrackingEnabled to false")
	}
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL after RebuildFromWAL: %v", err)
	}
	_, durAfter2, _, hashAfter2 := eng.WALState()
	if durAfter2 != durBefore || hashAfter2 != hashBefore {
		t.Fatalf("ReclaimWAL appended RecCheckpoint after RebuildFromWAL: before=(%d,0x%x) after=(%d,0x%x)", durBefore, hashBefore, durAfter2, hashAfter2)
	}
	_ = ctx
}

func TestRebuildFromWAL_RejectsPersistedStatePastMaxLSNAndLatchesNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7401))
	coldFS := sim.NewSimFS(sim.NewRand(7402))

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),

		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	id1 := makeFenceTestRunID(40)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id1, "rb-k1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	_, lsn1, _, _ := eng.WALState()
	if _, err := engAppendItem(ctx, eng, id1, "s1", []byte(`"v1"`), 0); err != nil {
		t.Fatalf("AppendItem 1: %v", err)
	}
	if _, err := engAppendItem(ctx, eng, id1, "s2", []byte(`"v2"`), 0); err != nil {
		t.Fatalf("AppendItem 2: %v", err)
	}
	_, lsn3, _, _ := eng.WALState()
	if lsn3 <= lsn1 {
		t.Fatalf("expected lsn3 (%d) > lsn1 (%d)", lsn3, lsn1)
	}
	if err := eng.FlushRun(id1); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	// Part A: Pre-check rejects RebuildFromWAL(lsn1) with ErrNeedCatchup,
	// writes install.inprogress, and latches NeedsCatchup without wiping
	// in-memory state when coldMaxFlushedLSN == lsn3 > lsn1.
	if err := eng.RebuildFromWAL(lsn1); !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("RebuildFromWAL(%d) with cold flushed at %d = %v, want ErrNeedCatchup", lsn1, lsn3, err)
	}
	if !eng.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == true after refused RebuildFromWAL")
	}
	if ex, err := eng.RecordExists(ctx, id1); err != nil || !ex {
		t.Fatalf("in-memory state should remain intact when pre-check rejects: exists=%v err=%v", ex, err)
	}

	// Part B: Reopen from disk (clearing Part A's refusal marker so startup
	// recovers cold blocks instead of wiping into catchup); coldMaxFlushedLSN
	// is recovered from cold blocks and RebuildFromWAL(lsn1) still rejects.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := installmarker.Remove(coldFS); err != nil {
		t.Fatalf("Remove install marker before Part B reopen: %v", err)
	}
	eng2, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),

		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	if err := eng2.RebuildFromWAL(lsn1); !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("reopened RebuildFromWAL(%d) = %v, want ErrNeedCatchup", lsn1, err)
	}
	if err := eng2.Close(); err != nil {
		t.Fatalf("Close eng2: %v", err)
	}

	// Part C: Reopen a third time cleanly and clear coldMaxFlushedLSN to
	// simulate a post-wipe error discovered only during recoverFromCold;
	// RebuildFromWAL must STILL reject with ErrNeedCatchup AND latch NeedsCatchup.
	if err := installmarker.Remove(coldFS); err != nil {
		t.Fatalf("Remove install marker before Part C reopen: %v", err)
	}
	eng3, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("Reopen Part C: %v", err)
	}
	defer func() { _ = eng3.Close() }()
	eng3.coldMaxFlushedLSN.Store(0)
	if eng3.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == false before post-wipe failure")
	}
	if err := eng3.RebuildFromWAL(lsn1); !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("post-wipe RebuildFromWAL(%d) = %v, want ErrNeedCatchup", lsn1, err)
	}
	if !eng3.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == true latched after post-wipe RebuildFromWAL failure")
	}
}

func TestFlushDirtyForSnapshotRecordsTombstoneLSNForRebuildGuard(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_710_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7511))
	coldFS := sim.NewSimFS(sim.NewRand(7512))

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),

		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id1 := makeFenceTestRunID(81)
	if _, err := eng.CreateRecord(ctx, makeFenceTestCreateState(id1, "snap-tomb-1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	_, createLSN, _, _ := eng.WALState()
	if err := eng.FlushRun(id1); err != nil {
		t.Fatalf("FlushRun id1: %v", err)
	}
	if err := engDelete(ctx, eng, id1); err != nil {
		t.Fatalf("Delete id1: %v", err)
	}
	_, delLSN, _, _ := eng.WALState()

	if err := eng.FlushDirtyForSnapshot(ctx, delLSN, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	if got := eng.coldMaxFlushedLSN.Load(); got < delLSN {
		t.Fatalf("coldMaxFlushedLSN = %d after FlushDirtyForSnapshot(%d), want >= %d", got, delLSN, delLSN)
	}
	if err := eng.RebuildFromWAL(createLSN); !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("RebuildFromWAL(%d) after tombstone flushed at %d = %v, want ErrNeedCatchup", createLSN, delLSN, err)
	}
}

func TestWithCommitTrackingAndStartFencedNoUncommittedLeakAcrossRestarts(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_720_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7521))
	coldFS := sim.NewSimFS(sim.NewRand(7522))

	// Boot 1: Create + flush a cold run at committed LSN, then write an
	// uncommitted Delete (cold tombstone) directly to WAL without committing
	// or advancing wal.ckpt.
	eng1, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New eng1: %v", err)
	}

	runID := makeFenceTestRunID(91)
	if _, err := eng1.CreateRecord(ctx, makeFenceTestCreateState(runID, "restart-leak-1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := eng1.FlushRun(runID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	_, committedAnchorLSN, _, committedAnchorHash := eng1.WALState()
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}

	// Append an uncommitted RecDeleteRun for the cold run directly to the WAL
	// (above checkpoint), then crash without committing.
	uncommittedDelPayload := encodeWALDeleteRun(clk.NowMS(), runID, false, 2, nil, record.GlobalKeyRef{}, 0, nil)
	if _, err := eng1.rt.WAL().AppendSync(wal.Record{
		Type:    wal.RecRunOp,
		ShardID: 1,
		Term:    1,
		Payload: uncommittedDelPayload,
	}); err != nil {
		t.Fatalf("AppendSync uncommitted delete: %v", err)
	}
	_ = eng1.Close()

	// Boot 2 & Boot 3: Reopen with WithCommitTracking(true) and WithStartFenced(true).
	// Uncommitted delete must NOT flush cold tombstones across restarts!
	for boot := 2; boot <= 3; boot++ {
		engN, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithWALStore(walFS, wal.WithPerShardLSN(true)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithCommitTracking(true),
			WithStartFenced(true),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("boot %d New: %v", boot, err)
		}
		if !engN.IsFenced() {
			t.Fatalf("boot %d: expected IsFenced() == true with WithStartFenced(true)", boot)
		}
		if got := engN.CommittedLSN(); got != committedAnchorLSN {
			t.Fatalf("boot %d: CommittedLSN() = %d, want %d (ckpt-1)", boot, got, committedAnchorLSN)
		}
		// ReclaimWAL must early-return while fenced.
		if reclaimed, err := engN.ReclaimWAL(0); err != nil || reclaimed != 0 {
			t.Fatalf("boot %d: ReclaimWAL while fenced = (%d, %v), want (0, nil)", boot, reclaimed, err)
		}
		if boot == 3 {
			// TruncateWAL back to committedAnchorLSN + RebuildFromWAL must preserve the cold run!
			if err := engN.TruncateWAL(1, committedAnchorLSN, committedAnchorHash); err != nil {
				t.Fatalf("boot 3 TruncateWAL: %v", err)
			}
			if err := engN.RebuildFromWAL(committedAnchorLSN); err != nil {
				t.Fatalf("boot 3 RebuildFromWAL: %v", err)
			}
			engN.Unfence(2)
			if ex, err := engN.RecordExists(ctx, runID); err != nil || !ex {
				t.Fatalf("boot 3: committed cold run lost after rollback: exists=%v err=%v", ex, err)
			}
		}
		_ = engN.Close()
	}
}

func TestPersistedCommitPoint_RestoresAcrossTwoRestartsWithPinnedCheckpointAndUncommittedTail(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_800_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7601))
	coldFS := sim.NewSimFS(sim.NewRand(7602))

	var eng1 *Engine
	commitEnabled := true
	hook := fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		if commitEnabled {
			eng1.SetCommittedLSN(rec.LSN)
			return nil
		}
		return ErrMutationOutcomeUnknown
	})

	var err error
	eng1, err = New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(8<<20),
		WithMaxRuns(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithFlushAge(10*time.Second),
		WithCommitTracking(true),
		WithReplicationHook(hook),
		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New eng1: %v", err)
	}
	eng1.SetTerm(1)

	// LSN 1: Committed Run A stays hot in DRAM to pin wal.Checkpoint <= 1.
	runA := makeFenceTestRunID(201)
	if _, err := eng1.CreateRecord(ctx, makeFenceTestCreateState(runA, "pin-run-a")); err != nil {
		t.Fatalf("Create runA: %v", err)
	}

	// LSN 2..500: Committed Run B + step + metadata updates so Run B's LastMutLSN == 500.
	runB := makeFenceTestRunID(202)
	if _, err := eng1.CreateRecord(ctx, makeFenceTestCreateState(runB, "cold-run-b")); err != nil {
		t.Fatalf("Create runB: %v", err)
	}
	if _, err := engAppendItem(ctx, eng1, runB, "s-1", []byte(`{"ok":true}`), 0); err != nil {
		t.Fatalf("AppendItem runB: %v", err)
	}
	for ver := 4; ver <= 500; ver++ {
		if err := eng1.UpdateRecordMeta(ctx, runB, testMetaPatch(int64(ver), time.Unix(1_760_800_000, 0).UTC(), false, false)); err != nil {
			t.Fatalf("UpdateRecordMeta %d: %v", ver, err)
		}
	}
	_, durAt500, _, hashAt500 := eng1.WALState()
	if durAt500 != 500 {
		t.Fatalf("durAt500 = %d, want 500", durAt500)
	}
	if got := eng1.CommittedLSN(); got != 500 {
		t.Fatalf("CommittedLSN before flush = %d, want 500", got)
	}

	// Flush Run B (LSN=500) to cold while Run A (LSN=1) stays hot.
	if err := eng1.FlushRun(runB); err != nil {
		t.Fatalf("FlushRun runB: %v", err)
	}
	if got := eng1.rt.WAL().PersistedCommittedLSN(1); got < 500 {
		t.Fatalf("PersistedCommittedLSN after FlushRun(runB@500) = %d, want >= 500", got)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if got := eng1.rt.WAL().Checkpoint(1); got > 1 {
		t.Fatalf("expected Run A at LSN=1 to pin wal.Checkpoint <= 1, got %d", got)
	}

	// Now stage uncommitted LSN 501..503 (commitEnabled=false so committedLSN stays 500).
	// the hook returns with no commit, so each write returns
	// ErrMutationOutcomeUnknown and leaves its record in the WAL.
	commitEnabled = false
	runC := makeFenceTestRunID(203)
	// LSN 501: uncommitted Create (hot run).
	if _, err := eng1.CreateRecord(ctx, makeFenceTestCreateState(runC, "uncommitted-run-c")); !errors.Is(err, ErrMutationOutcomeUnknown) {
		t.Fatalf("Create runC (LSN 501) err=%v, want ErrMutationOutcomeUnknown", err)
	}
	// LSN 502: uncommitted SaveStep on committed Run A (distinct from
	// uncommitted Run C so SaveStep does not block waiting for Create(runC)).
	if _, err := engAppendItem(ctx, eng1, runA, "s-uncommitted", []byte(`"draft"`), 0); !errors.Is(err, ErrMutationOutcomeUnknown) {
		t.Fatalf("AppendItem runA (LSN 502) err=%v, want ErrMutationOutcomeUnknown", err)
	}
	// LSN 503: uncommitted Delete of cold Run B (queues pending cold tombstone).
	if err := engDelete(ctx, eng1, runB); !errors.Is(err, ErrMutationOutcomeUnknown) {
		t.Fatalf("Delete runB (LSN 503) err=%v, want ErrMutationOutcomeUnknown", err)
	}

	_, durAfterUncommitted, _, _ := eng1.WALState()
	if durAfterUncommitted != 503 {
		t.Fatalf("durAfterUncommitted = %d, want 503", durAfterUncommitted)
	}
	if got := eng1.CommittedLSN(); got != 500 {
		t.Fatalf("eng1 CommittedLSN = %d, want 500", got)
	}
	if got := eng1.rt.WAL().PersistedCommittedLSN(1); got != 500 {
		t.Fatalf("eng1 PersistedCommittedLSN = %d, want 500", got)
	}
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}

	// Verify across TWO restarts that e.CommittedLSN() restores cleanly to 500
	// (never 503!) and uncommitted LSN 501..503 never touch cold or tombstones.
	for boot := 2; boot <= 3; boot++ {
		engN, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(8<<20),
			WithMaxRuns(512),
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithFlushAge(10*time.Second),
			WithCommitTracking(true),
			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("boot %d New: %v", boot, err)
		}

		if got := engN.CommittedLSN(); got != 500 {
			t.Fatalf("boot %d: CommittedLSN() = %d, want 500", boot, got)
		}
		if got := engN.DurableLSN(); got != 503 {
			t.Fatalf("boot %d: DurableLSN() = %d, want 503", boot, got)
		}
		if got := engN.rt.WAL().Checkpoint(1); got > 1 {
			t.Fatalf("boot %d: wal.Checkpoint(1) = %d, want <= 1", boot, got)
		}
		if got := engN.rt.WAL().PersistedCommittedLSN(1); got != 500 {
			t.Fatalf("boot %d: PersistedCommittedLSN(1) = %d, want 500", boot, got)
		}

		// Advance clock past flushAge and exercise flush / tombstone paths.
		// Uncommitted 501..503 stay staged in ListStaging (never applied to DRAM
		// or flushed to cold/tombstones).
		clk.Advance(time.Minute)
		if err := engN.FlushRun(runC); err != nil && !errors.Is(err, record.ErrNotFound) {
			t.Fatalf("boot %d FlushRun(runC): %v", boot, err)
		}
		if err := engN.FlushTombstones(); err != nil {
			t.Fatalf("boot %d FlushTombstones: %v", boot, err)
		}
		engN.tombFlushPass()
		if boot == 3 {
			// Also run a full maintenance pass (including FlushAgedRuns) on boot 3.
			engN.runMaintenanceOnce()
		} else {
			if _, err := engN.ReclaimWAL(0); err != nil {
				t.Fatalf("boot %d ReclaimWAL: %v", boot, err)
			}
		}

		if got := engN.CommittedLSN(); got != 500 {
			t.Fatalf("boot %d after maintenance: CommittedLSN() = %d, want 500", boot, got)
		}
		if got := engN.AppliedLSN(); got != 500 {
			t.Fatalf("boot %d after maintenance: AppliedLSN() = %d, want 500", boot, got)
		}
		if engN.StagedBytes() <= 0 {
			t.Fatalf("boot %d: uncommitted tail 501..503 must remain staged in ListStaging", boot)
		}
		if ent, ok := engN.IndexLookup(runC); ok && ent.TierState() != TierHot {
			t.Fatalf("boot %d: uncommitted runC must never move to cold (tier=%v)", boot, ent.TierState())
		}
		if got := engN.coldMaxFlushedLSN.Load(); got > 500 {
			t.Fatalf("boot %d: coldMaxFlushedLSN = %d > 500 (uncommitted state leaked to cold)", boot, got)
		}

		if boot == 3 {
			// Roll back uncommitted suffix 501..503 to persisted commit point 500.
			if _, _, _, err := engN.Fence(); err != nil {
				t.Fatalf("boot 3 Fence: %v", err)
			}
			if err := engN.TruncateWAL(1, 500, hashAt500); err != nil {
				t.Fatalf("boot 3 TruncateWAL(500): %v", err)
			}
			if err := engN.RebuildFromWAL(500); err != nil {
				t.Fatalf("boot 3 RebuildFromWAL(500): %v", err)
			}
			engN.Unfence(1)
			if ex, err := engN.RecordExists(ctx, runA); err != nil || !ex {
				t.Fatalf("boot 3 after rollback: runA missing: exists=%v err=%v", ex, err)
			}
			if ex, err := engN.RecordExists(ctx, runB); err != nil || !ex {
				t.Fatalf("boot 3 after rollback: committed cold runB was lost (uncommitted tombstone leaked!): exists=%v err=%v", ex, err)
			}
			metaB, _, err := engLoadMeta(ctx, engN, runB)
			if err != nil {
				t.Fatalf("boot 3 after rollback: LoadMeta(runB): %v", err)
			}
			if metaB.AuxVersion != 500 {
				t.Fatalf("boot 3 after rollback: runB AuxVersion = %d, want 500", metaB.AuxVersion)
			}
			if ex, err := engN.RecordExists(ctx, runC); err != nil || ex {
				t.Fatalf("boot 3 after rollback: uncommitted runC should be gone: exists=%v err=%v", ex, err)
			}
		}

		if err := engN.Close(); err != nil {
			t.Fatalf("boot %d Close: %v", boot, err)
		}
	}
}
