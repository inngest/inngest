package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func makeFenceTestRunID(seed uint64) statev2.ID {
	runID := ulid.MustNew(1_700_000_000_000+seed, nil)
	return statev2.ID{
		RunID:      runID,
		FunctionID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fn-maint-fence")),
		Tenant: statev2.Tenant{
			AppID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("app-maint-fence")),
			EnvID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("env-maint-fence")),
			AccountID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("acct-maint-fence")),
		},
	}
}

func makeFenceTestCreateState(id statev2.ID, idemKey string) statev2.CreateState {
	cfg := statev2.Config{
		FunctionVersion: 1,
		RequestVersion:  2,
		Idempotency:     idemKey,
		StartedAt:       time.Unix(1_700_000_000, 0).UTC(),
	}
	statev2.InitConfig(&cfg)
	return statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"test/event","data":{"n":1}}`)},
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
	auxFS := sim.NewSimFS(sim.NewRand(7103))

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithAuxSpillStore(auxFS),
		WithFlushAge(10*time.Second),
		WithAuxSpillAge(10*time.Second),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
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
	for i, id := range []statev2.ID{coldDead, coldLive, coldToDelete} {
		if _, err := testCreate(ctx, eng, makeFenceTestCreateState(id, fmt.Sprintf("cold-k-%d", i))); err != nil {
			t.Fatalf("Create cold %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, id, "s1", bytes.Repeat([]byte(`"payload"`), 40), 0, ""); err != nil {
			t.Fatalf("SaveStep cold %d: %v", i, err)
		}
		if err := eng.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun cold %d: %v", i, err)
		}
	}
	if err := eng.Delete(ctx, coldDead); err != nil {
		t.Fatalf("Delete coldDead: %v", err)
	}
	if err := eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones coldDead: %v", err)
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}

	// 2. Create a hot run + a finalization claim, and delete coldToDelete so
	// a cold tombstone is queued and unpersisted.
	hotID := makeFenceTestRunID(4)
	if _, err := testCreate(ctx, eng, makeFenceTestCreateState(hotID, "hot-k")); err != nil {
		t.Fatalf("Create hotID: %v", err)
	}
	if _, err := testClaim(ctx, eng, statev2.Metadata{ID: hotID}); err != nil {
		t.Fatalf("ClaimFinalization: %v", err)
	}
	if err := eng.Delete(ctx, coldToDelete); err != nil {
		t.Fatalf("Delete coldToDelete: %v", err)
	}

	// Fence BEFORE advancing time past flushAge / auxSpillAge so background
	// maintenance sees eligible hot runs, aged aux entries, pending cold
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
	auxBefore := eng.AuxSpillStats()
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

	// Assert NO persistent cold, tombstone, auxSpill, defrag, or WAL reclaim
	// mutations occurred while fenced.
	if ent, ok := eng.IndexLookup(hotID.RunID); !ok || ent.TierState != TierHot {
		t.Fatalf("hotID flushed while fenced: ok=%v tier=%v, want TierHot", ok, ent.TierState)
	}
	if got := eng.cold.PendingTombstones(); got == 0 {
		t.Fatalf("pending cold tombstones were flushed while fenced")
	}
	coldAfter := eng.ColdStats()
	if coldAfter.PwriteCount != coldBefore.PwriteCount || coldAfter.BytesWritten != coldBefore.BytesWritten || coldAfter.DefraggedBlocks != coldBefore.DefraggedBlocks {
		t.Fatalf("cold store mutated while fenced: before=%+v after=%+v", coldBefore, coldAfter)
	}
	auxAfter := eng.AuxSpillStats()
	if auxAfter.IdemSegments != auxBefore.IdemSegments || auxAfter.ClaimSegments != auxBefore.ClaimSegments || auxAfter.IdemEntries != auxBefore.IdemEntries || auxAfter.ClaimEntries != auxBefore.ClaimEntries {
		t.Fatalf("auxSpill mutated while fenced: before=%+v after=%+v", auxBefore, auxAfter)
	}
	walAfter := eng.WALStats()
	if walAfter.ReclaimedSegments != walBefore.ReclaimedSegments || walAfter.DurableLSN != walBefore.DurableLSN {
		t.Fatalf("WAL mutated/reclaimed while fenced: before=%+v after=%+v", walBefore, walAfter)
	}

	// Unfence and verify maintenance now runs normally.
	eng.Unfence(1)
	eng.runMaintenanceOnce()
	eng.tombFlushPass()

	if ent, ok := eng.IndexLookup(hotID.RunID); !ok || ent.TierState != TierCold {
		t.Fatalf("hotID should flush to cold after Unfence: ok=%v tier=%v", ok, ent.TierState)
	}
	if got := eng.cold.PendingTombstones(); got != 0 {
		t.Fatalf("pending cold tombstones after Unfence = %d, want 0", got)
	}
	auxUnfenced := eng.AuxSpillStats()
	if auxUnfenced.IdemEntries == 0 || auxUnfenced.ClaimEntries == 0 {
		t.Fatalf("expected auxSpill entries after Unfence maintenance, got %+v", auxUnfenced)
	}
	if got := eng.ColdStats().DefraggedBlocks; got == 0 {
		t.Fatalf("expected DefragStep to defrag sparse sealed block after Unfence, got DefraggedBlocks=0")
	}
}

func TestSpillAux_CommitTrackingSkipsUncommittedEntries(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7201))
	auxFS := sim.NewSimFS(sim.NewRand(7202))

	var eng *Engine
	commitEnabled := true
	hook := fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		if commitEnabled {
			eng.SetCommittedLSN(rec.LSN)
		}
		return nil
	})

	var err error
	eng, err = New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithAuxSpillStore(auxFS),
		WithAuxSpillAge(10*time.Second),
		WithReplicationHook(hook),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Committed run + committed claim (LSN <= committedLSN).
	committedID := makeFenceTestRunID(10)
	if _, err := testCreate(ctx, eng, makeFenceTestCreateState(committedID, "idem-committed")); err != nil {
		t.Fatalf("Create committed: %v", err)
	}
	committedClaimMD := statev2.Metadata{
		ID:     committedID,
		Config: statev2.Config{Idempotency: "claim-committed"},
	}
	if _, err := testClaim(ctx, eng, committedClaimMD); err != nil {
		t.Fatalf("ClaimFinalization committed: %v", err)
	}

	// Uncommitted run + uncommitted claim (LSN > committedLSN).
	commitEnabled = false
	uncommittedID := makeFenceTestRunID(11)
	if _, err := testCreate(ctx, eng, makeFenceTestCreateState(uncommittedID, "idem-uncommitted")); err != nil {
		t.Fatalf("Create uncommitted: %v", err)
	}
	uncommittedClaimMD := statev2.Metadata{
		ID:     uncommittedID,
		Config: statev2.Config{Idempotency: "claim-uncommitted"},
	}
	if _, err := testClaim(ctx, eng, uncommittedClaimMD); err != nil {
		t.Fatalf("ClaimFinalization uncommitted: %v", err)
	}

	// Capture uncommitted idem expiry before SpillAux.
	uncommittedIdemKey := explicitIdemKey(uncommittedID.Tenant.AccountID, "idem-uncommitted")
	committedIdemKey := explicitIdemKey(committedID.Tenant.AccountID, "idem-committed")
	uncommittedClaimKey := claimKeyForMetadata(uncommittedClaimMD)
	committedClaimKey := claimKeyForMetadata(committedClaimMD)

	uncommittedExpMS := eng.idem.stripeForKey(uncommittedIdemKey).getActiveLocked(uncommittedIdemKey, clk.NowMS()).expiresAtMS

	// Age past auxSpillAge + watermark margin and call SpillAux.
	clk.Advance(2 * time.Minute)
	idemSpilled, claimSpilled, err := eng.SpillAux()
	if err != nil {
		t.Fatalf("SpillAux: %v", err)
	}
	if idemSpilled != 1 || claimSpilled != 1 {
		t.Fatalf("SpillAux = (idem=%d, claim=%d), want (1, 1)", idemSpilled, claimSpilled)
	}

	nowMS := clk.NowMS()
	// Committed entries must be present in auxSpill.
	if _, found, err := eng.auxSpill.LookupIdem(committedIdemKey, nowMS); err != nil || !found {
		t.Fatalf("committed idem missing from auxSpill: found=%v err=%v", found, err)
	}
	if _, found, err := eng.auxSpill.LookupClaim(committedClaimKey, nowMS); err != nil || !found {
		t.Fatalf("committed claim missing from auxSpill: found=%v err=%v", found, err)
	}

	// Uncommitted entries must NEVER leak into auxSpill and must remain in hot RAM.
	if _, found, err := eng.auxSpill.LookupIdem(uncommittedIdemKey, nowMS); err != nil || found {
		t.Fatalf("uncommitted idem leaked to auxSpill: found=%v err=%v", found, err)
	}
	if _, found, err := eng.auxSpill.LookupClaim(uncommittedClaimKey, nowMS); err != nil || found {
		t.Fatalf("uncommitted claim leaked to auxSpill: found=%v err=%v", found, err)
	}
	if eng.idem.LiveCount() != 1 {
		t.Fatalf("hot idem LiveCount = %d, want 1 (uncommitted entry kept hot)", eng.idem.LiveCount())
	}
	if eng.claims.LiveCount() != 1 {
		t.Fatalf("hot claim LiveCount = %d, want 1 (uncommitted claim kept hot)", eng.claims.LiveCount())
	}
	if wm := eng.auxSpill.IdemWatermarkExpMS(); wm >= uncommittedExpMS {
		t.Fatalf("IdemWatermarkExpMS = %d overtook skipped uncommitted entry expiry %d", wm, uncommittedExpMS)
	}

	// On-demand stripe spill must also skip uncommitted entries when a stripe
	// is filled with uncommitted keys.
	stripeIdx := auxStripeIndex(uncommittedIdemKey)
	st := &eng.idem.stripes[stripeIdx]
	capSlots := len(st.slots)
	for i := 0; int(st.liveCount.Load()) < capSlots; i++ {
		k := fmt.Sprintf("fill-uncommitted-%d", i)
		ik := explicitIdemKey(uncommittedID.Tenant.AccountID, k)
		if auxStripeIndex(ik) != stripeIdx {
			continue
		}
		id := makeFenceTestRunID(uint64(100 + i))
		if _, err := testCreate(ctx, eng, makeFenceTestCreateState(id, k)); err != nil {
			t.Fatalf("fill stripe Create %d: %v", i, err)
		}
	}
	spilledN, err := eng.spillIdemStripeIfConfigured(stripeIdx)
	if err != nil {
		t.Fatalf("spillIdemStripeIfConfigured: %v", err)
	}
	if spilledN != 0 {
		t.Fatalf("spillIdemStripeIfConfigured spilled %d uncommitted entries, want 0", spilledN)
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
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	eng.EnableCommitTracking(true)
	if !eng.commitTrackingEnabled.Load() {
		t.Fatal("expected commitTrackingEnabled=true")
	}

	// Part 1: ResetFromColdSnapshot must preserve commitTrackingEnabled=true.
	if err := eng.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	if err := eng.ResetFromColdSnapshot(2, 5, 0xABCD); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	if !eng.commitTrackingEnabled.Load() {
		t.Fatal("ResetFromColdSnapshot cleared commitTrackingEnabled to false")
	}

	// Apply replicated claim + enough records to seal a WAL segment so
	// ReclaimWAL would append RecCheckpoint if commitTrackingEnabled had been cleared.
	claimID := makeFenceTestRunID(20)
	ck := claimKeyForMetadata(statev2.Metadata{ID: claimID})
	expMS := clk.NowMS() + int64(time.Hour/time.Millisecond)
	recs := []wal.Record{
		{
			Type:    wal.RecClaimFinalization,
			ShardID: 1,
			Term:    2,
			LSN:     6,
			Payload: encodeWALClaimFinalization(ck, 1, expMS),
		},
	}
	for i := 0; i < 12; i++ {
		rid := makeFenceTestRunID(uint64(30 + i))
		payload, err := encodeWALSaveStep(clk.NowMS(), rid.RunID, "s1", bytes.Repeat([]byte(`"z"`), 40), 0, "")
		if err != nil {
			t.Fatalf("encodeWALSaveStep: %v", err)
		}
		recs = append(recs, wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    2,
			LSN:     uint64(7 + i),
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
	if err := eng.wal.SealActiveSegment(); err != nil {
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
	if !eng.commitTrackingEnabled.Load() {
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
	auxFS := sim.NewSimFS(sim.NewRand(7403))

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithAuxSpillStore(auxFS),
		WithAuxSpillAge(time.Second),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	id1 := makeFenceTestRunID(40)
	if _, err := testCreate(ctx, eng, makeFenceTestCreateState(id1, "rb-k1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	_, lsn1, _, _ := eng.WALState()
	if _, err := eng.SaveStep(ctx, id1, "s1", []byte(`"v1"`), 0, ""); err != nil {
		t.Fatalf("SaveStep 1: %v", err)
	}
	if _, err := eng.SaveStep(ctx, id1, "s2", []byte(`"v2"`), 0, ""); err != nil {
		t.Fatalf("SaveStep 2: %v", err)
	}
	_, lsn3, _, _ := eng.WALState()
	if lsn3 <= lsn1 {
		t.Fatalf("expected lsn3 (%d) > lsn1 (%d)", lsn3, lsn1)
	}
	if err := eng.FlushRun(id1.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	// Part A: Pre-check rejects RebuildFromWAL(lsn1) with ErrNeedCatchup
	// without wiping memory when coldMaxFlushedLSN == lsn3 > lsn1.
	if err := eng.RebuildFromWAL(lsn1); !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("RebuildFromWAL(%d) with cold flushed at %d = %v, want ErrNeedCatchup", lsn1, lsn3, err)
	}
	if ex, err := eng.Exists(ctx, id1); err != nil || !ex {
		t.Fatalf("in-memory state should remain intact when pre-check rejects: exists=%v err=%v", ex, err)
	}

	// Part B: Reopen from disk; coldMaxFlushedLSN is recovered from cold blocks
	// and RebuildFromWAL(lsn1) still rejects with ErrNeedCatchup.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	eng2, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithAuxSpillStore(auxFS),
		WithAuxSpillAge(time.Second),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = eng2.Close() }()

	if err := eng2.RebuildFromWAL(lsn1); !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("reopened RebuildFromWAL(%d) = %v, want ErrNeedCatchup", lsn1, err)
	}

	// Part C: If coldMaxFlushedLSN was not set (simulating a post-wipe error
	// discovered only during recoverFromCold), RebuildFromWAL must STILL reject
	// with ErrNeedCatchup AND latch NeedsCatchup() == true so the engine never
	// stays half-wiped.
	eng2.coldMaxFlushedLSN.Store(0)
	if eng2.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == false before post-wipe failure")
	}
	if err := eng2.RebuildFromWAL(lsn1); !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("post-wipe RebuildFromWAL(%d) = %v, want ErrNeedCatchup", lsn1, err)
	}
	if !eng2.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == true latched after post-wipe RebuildFromWAL failure")
	}

	// Part D: AuxSpill past maxLSN also rejects bounded RebuildFromWAL.
	walFS2 := sim.NewSimFS(sim.NewRand(7411))
	auxFS2 := sim.NewSimFS(sim.NewRand(7412))
	eng3, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(walFS2, wal.WithPerShardLSN(true)),
		WithAuxSpillStore(auxFS2),
		WithAuxSpillAge(time.Second),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New eng3: %v", err)
	}
	defer func() { _ = eng3.Close() }()

	idA := makeFenceTestRunID(50)
	if _, err := testCreate(ctx, eng3, makeFenceTestCreateState(idA, "aux-rb-1")); err != nil {
		t.Fatalf("Create idA: %v", err)
	}
	_, lsnA, _, _ := eng3.WALState()
	idB := makeFenceTestRunID(51)
	if _, err := testCreate(ctx, eng3, makeFenceTestCreateState(idB, "aux-rb-2")); err != nil {
		t.Fatalf("Create idB: %v", err)
	}
	clk.Advance(time.Minute)
	if idemSpilled, _, err := eng3.SpillAux(); err != nil || idemSpilled < 2 {
		t.Fatalf("SpillAux eng3 = (%d, %v), want >= 2", idemSpilled, err)
	}
	if err := eng3.RebuildFromWAL(lsnA); !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("RebuildFromWAL(%d) after SpillAux past %d = %v, want ErrNeedCatchup", lsnA, lsnA, err)
	}
}

func TestCommitSpilledClaimsRenewDoesNotEmitSpuriousReleaseOverride(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_700_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(7501))
	auxFS := sim.NewSimFS(sim.NewRand(7502))

	eng, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithAuxSpillStore(auxFS),
		WithClaimTTL(10*time.Minute),

		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	md := statev2.Metadata{ID: makeFenceTestRunID(70)}
	claim, err := testClaim(ctx, eng, md)
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	ck := claimKeyForMetadata(md)
	st := eng.claims.stripeFor(ck)
	st.mu.Lock()
	slot := st.findSlotLocked(ck)
	if slot == NilSlot {
		st.mu.Unlock()
		t.Fatalf("expected hot claim slot")
	}
	origToken := st.slots[slot].token
	origExp := st.slots[slot].expiresAtMS
	// Simulate spill in progress on this claim.
	st.slots[slot].spilling = true
	st.mu.Unlock()

	// a replayed renew record of the same token extends the expiry while the
	// spill is in flight.
	clk.Advance(time.Minute)
	if err := eng.claims.replayClaim(ck, origToken, clk.NowMS()+(30*time.Minute).Milliseconds(), 0, 0); err != nil {
		t.Fatalf("replayClaim renew while spilling: %v", err)
	}

	// Complete the in-flight spill for the pre-renewal snapshot.
	eng.auxSpillMu.Lock()
	removed, _, err := eng.commitSpilledClaimsLocked([]spilledClaimEntry{{
		Key:         ck,
		Token:       origToken,
		ExpiresAtMS: origExp,
		IsReleased:  false,
	}}, nil)
	eng.auxSpillMu.Unlock()
	if err != nil {
		t.Fatalf("commitSpilledClaimsLocked: %v", err)
	}
	if removed != 0 {
		t.Fatalf("expected renewed hot claim to stay in RAM (removed=0), got %d", removed)
	}

	// Verify hot slot has spilling==false, everSpilled==true, released==false,
	// and auxSpill does NOT contain a spurious IsReleased:true override.
	st.mu.Lock()
	slot = st.findSlotLocked(ck)
	if slot == NilSlot {
		st.mu.Unlock()
		t.Fatalf("renewed hot claim slot unexpectedly freed")
	}
	ent := st.slots[slot]
	st.mu.Unlock()
	if ent.spilling || !ent.everSpilled || ent.released || ent.overridePending != 0 {
		t.Fatalf("unexpected hot claim flags after concurrent renew+spill: spilling=%v everSpilled=%v released=%v overridePending=%d",
			ent.spilling, ent.everSpilled, ent.released, ent.overridePending)
	}

	nowMS := clk.NowMS()
	spilled, found, err := eng.auxSpill.LookupClaim(ck, nowMS)
	if err != nil {
		t.Fatalf("LookupClaim: %v", err)
	}
	if !found || spilled.Token != origToken || spilled.IsReleased {
		t.Fatalf("auxSpill claim corrupted by spurious release override: found=%v entry=%+v", found, spilled)
	}

	// A real ReleaseFinalizationByID afterwards MUST emit IsReleased:true because everSpilled==true.
	if err := testReleaseClaim(ctx, eng, md, origToken); err != nil {
		t.Fatalf("ReleaseFinalizationByID: %v", err)
	}
	if _, foundAfter, err := eng.auxSpill.LookupClaim(ck, nowMS); err != nil || foundAfter {
		t.Fatalf("expected spilled claim to be released after ReleaseFinalizationByID: found=%v err=%v", foundAfter, err)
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
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),

		WithKeyTTL(24*time.Hour),
		WithClaimTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	id1 := makeFenceTestRunID(81)
	if _, err := testCreate(ctx, eng, makeFenceTestCreateState(id1, "snap-tomb-1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	_, createLSN, _, _ := eng.WALState()
	if err := eng.FlushRun(id1.RunID); err != nil {
		t.Fatalf("FlushRun id1: %v", err)
	}
	if err := eng.Delete(ctx, id1); err != nil {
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
	auxFS := sim.NewSimFS(sim.NewRand(7523))

	// Boot 1: Create + flush a cold run and spill an active claim at committed LSNs,
	// then write uncommitted Delete (cold tombstone) and ReleaseFinalization (spilled claim)
	// directly to WAL without committing or advancing wal.ckpt.
	eng1, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(4<<20),
		WithMaxRuns(256),
		WithAuxMaxEntries(512),
		WithWALStore(walFS, wal.WithPerShardLSN(true)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithAuxSpillStore(auxFS),
		WithAuxSpillAge(time.Second),
		WithClaimTTL(time.Hour),

		WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("New eng1: %v", err)
	}

	runID := makeFenceTestRunID(91)
	if _, err := testCreate(ctx, eng1, makeFenceTestCreateState(runID, "restart-leak-1")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	claimMD := statev2.Metadata{ID: runID}
	claim, err := testClaim(ctx, eng1, claimMD)
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	ck := claimKeyForMetadata(claimMD)
	st := eng1.claims.stripeFor(ck)
	st.mu.Lock()
	claimToken := st.slots[st.findSlotLocked(ck)].token
	st.mu.Unlock()

	if err := eng1.FlushRun(runID.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	clk.Advance(5 * time.Second)
	if _, claimsSpilled, err := eng1.SpillAux(); err != nil || claimsSpilled == 0 {
		t.Fatalf("SpillAux: claims=%d err=%v", claimsSpilled, err)
	}
	_, committedAnchorLSN, _, committedAnchorHash := eng1.WALState()
	if err := eng1.wal.SetCheckpoint(1, committedAnchorLSN+1); err != nil {
		t.Fatalf("SetCheckpoint: %v", err)
	}

	// Append an uncommitted RecReleaseFinalization for the spilled claim directly
	// to the WAL (above checkpoint), then crash without committing.
	uncommittedRelPayload := encodeWALReleaseFinalization(ck, claimToken)
	if _, err := eng1.wal.AppendSync(wal.Record{
		Type:    wal.RecReleaseFinalization,
		ShardID: 1,
		Term:    1,
		Payload: uncommittedRelPayload,
	}); err != nil {
		t.Fatalf("AppendSync uncommitted release: %v", err)
	}
	_ = eng1.Close()

	// Boot 2 & Boot 3: Reopen with WithCommitTracking(true) and WithStartFenced(true).
	// Uncommitted release must NOT leak IsReleased:true into auxSpill across restarts!
	for boot := 2; boot <= 3; boot++ {
		engN, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithAuxMaxEntries(512),
			WithWALStore(walFS, wal.WithPerShardLSN(true)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithAuxSpillStore(auxFS),
			WithCommitTracking(true),
			WithStartFenced(true),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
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
		// Verify auxSpill still holds the committed claim (no leaked IsReleased:true).
		spilled, found, err := engN.auxSpill.LookupClaim(ck, clk.NowMS())
		if err != nil {
			t.Fatalf("boot %d: LookupClaim: %v", boot, err)
		}
		if !found || spilled.Token != claimToken || spilled.IsReleased {
			t.Fatalf("boot %d: uncommitted release leaked to auxSpill: found=%v entry=%+v", boot, found, spilled)
		}
		if boot == 3 {
			// TruncateWAL back to committedAnchorLSN + RebuildFromWAL must preserve the claim!
			if err := engN.TruncateWAL(1, committedAnchorLSN, committedAnchorHash); err != nil {
				t.Fatalf("boot 3 TruncateWAL: %v", err)
			}
			if err := engN.RebuildFromWAL(committedAnchorLSN); err != nil {
				t.Fatalf("boot 3 RebuildFromWAL: %v", err)
			}
			engN.Unfence(2)
			dup, err := testClaim(ctx, engN, claimMD)
			if err != nil {
				t.Fatalf("boot 3 ClaimFinalization after rollback: %v", err)
			}
			if dup.Claimed() {
				t.Fatalf("boot 3: committed claim was lost due to leaked uncommitted release")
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
	auxFS := sim.NewSimFS(sim.NewRand(7603))

	var eng1 *Engine
	commitEnabled := true
	hook := fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		if commitEnabled {
			eng1.SetCommittedLSN(rec.LSN)
		}
		return nil
	})

	var err error
	eng1, err = New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(8<<20),
		WithMaxRuns(512),
		WithAuxMaxEntries(1024),
		WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithAuxSpillStore(auxFS),
		WithFlushAge(10*time.Second),
		WithAuxSpillAge(10*time.Second),
		WithClaimTTL(2*time.Hour),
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
	if _, err := testCreate(ctx, eng1, makeFenceTestCreateState(runA, "pin-run-a")); err != nil {
		t.Fatalf("Create runA: %v", err)
	}
	// LSN 2: Committed finalization claim on Run A, later spilled to auxSpill.
	claimMD := statev2.Metadata{ID: runA}
	claimRes, err := testClaim(ctx, eng1, claimMD)
	if err != nil || !claimRes.Claimed() {
		t.Fatalf("ClaimFinalization runA: claimed=%v err=%v", claimRes.Claimed(), err)
	}
	claimKeyA := claimKeyForMetadata(claimMD)
	stA := eng1.claims.stripeFor(claimKeyA)
	stA.mu.Lock()
	claimTokenA := stA.slots[stA.findSlotLocked(claimKeyA)].token
	stA.mu.Unlock()

	// LSN 3..500: Committed Run B + step + metadata updates so Run B's LastMutLSN == 500.
	runB := makeFenceTestRunID(202)
	if _, err := testCreate(ctx, eng1, makeFenceTestCreateState(runB, "cold-run-b")); err != nil {
		t.Fatalf("Create runB: %v", err)
	}
	if _, err := eng1.SaveStep(ctx, runB, "s-1", []byte(`{"ok":true}`), 0, ""); err != nil {
		t.Fatalf("SaveStep runB: %v", err)
	}
	for ver := 5; ver <= 500; ver++ {
		if err := eng1.UpdateMetadata(ctx, runB, statev2.MutableConfig{
			RequestVersion: ver,
			StartedAt:      time.Unix(1_760_800_000, 0).UTC(),
		}); err != nil {
			t.Fatalf("UpdateMetadata %d: %v", ver, err)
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
	if err := eng1.FlushRun(runB.RunID); err != nil {
		t.Fatalf("FlushRun runB: %v", err)
	}
	if got := eng1.wal.PersistedCommittedLSN(1); got < 500 {
		t.Fatalf("PersistedCommittedLSN after FlushRun(runB@500) = %d, want >= 500", got)
	}
	// Spill Run A's committed claim (LSN=2) to auxSpill while keeping Run A hot.
	clk.Advance(20 * time.Second)
	if _, claimsSpilled, err := eng1.SpillAux(); err != nil || claimsSpilled == 0 {
		t.Fatalf("SpillAux committed claim: claims=%d err=%v", claimsSpilled, err)
	}
	if _, err := eng1.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if got := eng1.wal.Checkpoint(1); got > 1 {
		t.Fatalf("expected Run A at LSN=1 to pin wal.Checkpoint <= 1, got %d", got)
	}

	// Now stage uncommitted LSN 501..505 (commitEnabled=false so committedLSN stays 500).
	commitEnabled = false
	runC := makeFenceTestRunID(203)
	// LSN 501: uncommitted Create (hot run + idem).
	if _, err := testCreate(ctx, eng1, makeFenceTestCreateState(runC, "uncommitted-run-c")); err != nil {
		t.Fatalf("Create runC (LSN 501): %v", err)
	}
	// LSN 502: uncommitted SaveStep on Run C.
	if _, err := eng1.SaveStep(ctx, runC, "s-uncommitted", []byte(`"draft"`), 0, ""); err != nil {
		t.Fatalf("SaveStep runC (LSN 502): %v", err)
	}
	// LSN 503: uncommitted ClaimFinalization on Run C.
	claimMDC := statev2.Metadata{ID: runC}
	if cRes, err := testClaim(ctx, eng1, claimMDC); err != nil || !cRes.Claimed() {
		t.Fatalf("ClaimFinalization runC (LSN 503): claimed=%v err=%v", cRes.Claimed(), err)
	}
	// LSN 504: uncommitted Delete of cold Run B (queues pending cold tombstone).
	if err := eng1.Delete(ctx, runB); err != nil {
		t.Fatalf("Delete runB (LSN 504): %v", err)
	}
	// LSN 505: uncommitted ReleaseFinalization of Run A's spilled claim.
	if err := testReleaseClaim(ctx, eng1, claimMD, claimTokenA); err != nil {
		t.Fatalf("ReleaseFinalizationByID runA (LSN 505): %v", err)
	}

	_, durAfterUncommitted, _, _ := eng1.WALState()
	if durAfterUncommitted != 505 {
		t.Fatalf("durAfterUncommitted = %d, want 505", durAfterUncommitted)
	}
	if got := eng1.CommittedLSN(); got != 500 {
		t.Fatalf("eng1 CommittedLSN = %d, want 500", got)
	}
	if got := eng1.wal.PersistedCommittedLSN(1); got != 500 {
		t.Fatalf("eng1 PersistedCommittedLSN = %d, want 500", got)
	}
	if err := eng1.Close(); err != nil {
		t.Fatalf("Close eng1: %v", err)
	}

	uncommittedIdemKeyC := explicitIdemKey(runC.Tenant.AccountID, "uncommitted-run-c")
	uncommittedClaimKeyC := claimKeyForMetadata(claimMDC)

	// Verify across TWO restarts that e.CommittedLSN() restores cleanly to 500
	// (never 505!) and uncommitted LSN 501..505 never touch cold, tombstones,
	// or auxSpill.
	for boot := 2; boot <= 3; boot++ {
		engN, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(8<<20),
			WithMaxRuns(512),
			WithAuxMaxEntries(1024),
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(512)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithAuxSpillStore(auxFS),
			WithFlushAge(10*time.Second),
			WithAuxSpillAge(10*time.Second),
			WithClaimTTL(2*time.Hour),
			WithCommitTracking(true),

			WithKeyTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("boot %d New: %v", boot, err)
		}

		if got := engN.CommittedLSN(); got != 500 {
			t.Fatalf("boot %d: CommittedLSN() = %d, want 500", boot, got)
		}
		if got := engN.DurableLSN(); got != 505 {
			t.Fatalf("boot %d: DurableLSN() = %d, want 505", boot, got)
		}
		if got := engN.wal.Checkpoint(1); got > 1 {
			t.Fatalf("boot %d: wal.Checkpoint(1) = %d, want <= 1", boot, got)
		}
		if got := engN.wal.PersistedCommittedLSN(1); got != 500 {
			t.Fatalf("boot %d: PersistedCommittedLSN(1) = %d, want 500", boot, got)
		}

		// Advance clock past flushAge and auxSpillAge and exercise flush /
		// tombstone / spill paths. Uncommitted 501..505 must never persist.
		clk.Advance(time.Minute)
		if err := engN.FlushRun(runC.RunID); err != nil {
			t.Fatalf("boot %d FlushRun(runC): %v", boot, err)
		}
		if err := engN.FlushTombstones(); err != nil {
			t.Fatalf("boot %d FlushTombstones: %v", boot, err)
		}
		engN.tombFlushPass()
		if _, _, err := engN.SpillAux(); err != nil {
			t.Fatalf("boot %d SpillAux: %v", boot, err)
		}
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
		if ent, ok := engN.IndexLookup(runC.RunID); !ok || ent.TierState != TierHot {
			t.Fatalf("boot %d: uncommitted runC must remain TierHot (ok=%v tier=%v)", boot, ok, ent.TierState)
		}
		if got := engN.coldMaxFlushedLSN.Load(); got > 500 {
			t.Fatalf("boot %d: coldMaxFlushedLSN = %d > 500 (uncommitted state leaked to cold)", boot, got)
		}
		if got := engN.auxSpillMaxLSN.Load(); got > 500 {
			t.Fatalf("boot %d: auxSpillMaxLSN = %d > 500 (uncommitted state leaked to auxSpill)", boot, got)
		}
		nowMS := clk.NowMS()
		if _, found, err := engN.auxSpill.LookupIdem(uncommittedIdemKeyC, nowMS); err != nil || found {
			t.Fatalf("boot %d: uncommitted idem leaked to auxSpill: found=%v err=%v", boot, found, err)
		}
		if _, found, err := engN.auxSpill.LookupClaim(uncommittedClaimKeyC, nowMS); err != nil || found {
			t.Fatalf("boot %d: uncommitted claim leaked to auxSpill: found=%v err=%v", boot, found, err)
		}
		spilledA, foundA, err := engN.auxSpill.LookupClaim(claimKeyA, nowMS)
		if err != nil || !foundA || spilledA.Token != claimTokenA || spilledA.IsReleased {
			t.Fatalf("boot %d: committed spilled claim A corrupted by uncommitted release: found=%v entry=%+v err=%v", boot, foundA, spilledA, err)
		}

		if boot == 3 {
			// Roll back uncommitted suffix 501..505 to persisted commit point 500.
			if err := engN.TruncateWAL(1, 500, hashAt500); err != nil {
				t.Fatalf("boot 3 TruncateWAL(500): %v", err)
			}
			if err := engN.RebuildFromWAL(500); err != nil {
				t.Fatalf("boot 3 RebuildFromWAL(500): %v", err)
			}
			if ex, err := engN.Exists(ctx, runA); err != nil || !ex {
				t.Fatalf("boot 3 after rollback: runA missing: exists=%v err=%v", ex, err)
			}
			if ex, err := engN.Exists(ctx, runB); err != nil || !ex {
				t.Fatalf("boot 3 after rollback: committed cold runB was lost (uncommitted tombstone leaked!): exists=%v err=%v", ex, err)
			}
			mdB, err := engN.LoadMetadata(ctx, runB)
			if err != nil {
				t.Fatalf("boot 3 after rollback: LoadMetadata(runB): %v", err)
			}
			if mdB.Config.RequestVersion != 500 {
				t.Fatalf("boot 3 after rollback: runB RequestVersion = %d, want 500", mdB.Config.RequestVersion)
			}
			if ex, err := engN.Exists(ctx, runC); err != nil || ex {
				t.Fatalf("boot 3 after rollback: uncommitted runC should be gone: exists=%v err=%v", ex, err)
			}
			dupClaim, err := testClaim(ctx, engN, claimMD)
			if err != nil {
				t.Fatalf("boot 3 ClaimFinalization runA after rollback: %v", err)
			}
			if dupClaim.Claimed() {
				t.Fatalf("boot 3: committed spilled claim A was lost after rollback")
			}
		}

		if err := engN.Close(); err != nil {
			t.Fatalf("boot %d Close: %v", boot, err)
		}
	}
}
