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
		if _, err := eng.Create(ctx, makeFenceTestCreateState(id, fmt.Sprintf("cold-k-%d", i))); err != nil {
			t.Fatalf("Create cold %d: %v", i, err)
		}
		if _, err := eng.SaveStep(ctx, id, "s1", bytes.Repeat([]byte(`"payload"`), 40)); err != nil {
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
	if _, err := eng.Create(ctx, makeFenceTestCreateState(hotID, "hot-k")); err != nil {
		t.Fatalf("Create hotID: %v", err)
	}
	if _, err := eng.ClaimFinalization(ctx, statev2.Metadata{ID: hotID}); err != nil {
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
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Committed run + committed claim (LSN <= committedLSN).
	committedID := makeFenceTestRunID(10)
	if _, err := eng.Create(ctx, makeFenceTestCreateState(committedID, "idem-committed")); err != nil {
		t.Fatalf("Create committed: %v", err)
	}
	committedClaimMD := statev2.Metadata{
		ID:     committedID,
		Config: statev2.Config{Idempotency: "claim-committed"},
	}
	if _, err := eng.ClaimFinalization(ctx, committedClaimMD); err != nil {
		t.Fatalf("ClaimFinalization committed: %v", err)
	}

	// Uncommitted run + uncommitted claim (LSN > committedLSN).
	commitEnabled = false
	uncommittedID := makeFenceTestRunID(11)
	if _, err := eng.Create(ctx, makeFenceTestCreateState(uncommittedID, "idem-uncommitted")); err != nil {
		t.Fatalf("Create uncommitted: %v", err)
	}
	uncommittedClaimMD := statev2.Metadata{
		ID:     uncommittedID,
		Config: statev2.Config{Idempotency: "claim-uncommitted"},
	}
	if _, err := eng.ClaimFinalization(ctx, uncommittedClaimMD); err != nil {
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
		if _, err := eng.Create(ctx, makeFenceTestCreateState(id, k)); err != nil {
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
		payload, err := encodeWALSaveStep(clk.NowMS(), rid, "s1", bytes.Repeat([]byte(`"z"`), 40), 0)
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
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	id1 := makeFenceTestRunID(40)
	if _, err := eng.Create(ctx, makeFenceTestCreateState(id1, "rb-k1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	_, lsn1, _, _ := eng.WALState()
	if _, err := eng.SaveStep(ctx, id1, "s1", []byte(`"v1"`)); err != nil {
		t.Fatalf("SaveStep 1: %v", err)
	}
	if _, err := eng.SaveStep(ctx, id1, "s2", []byte(`"v2"`)); err != nil {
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
	)
	if err != nil {
		t.Fatalf("New eng3: %v", err)
	}
	defer func() { _ = eng3.Close() }()

	idA := makeFenceTestRunID(50)
	if _, err := eng3.Create(ctx, makeFenceTestCreateState(idA, "aux-rb-1")); err != nil {
		t.Fatalf("Create idA: %v", err)
	}
	_, lsnA, _, _ := eng3.WALState()
	idB := makeFenceTestRunID(51)
	if _, err := eng3.Create(ctx, makeFenceTestCreateState(idB, "aux-rb-2")); err != nil {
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
