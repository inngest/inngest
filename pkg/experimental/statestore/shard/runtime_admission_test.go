package shard

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type fakeAdmissionSource struct {
	diskFull   atomic.Bool
	maxPending atomic.Int64
	pending    atomic.Int64
}

func (f *fakeAdmissionSource) DiskFull() bool          { return f.diskFull.Load() }
func (f *fakeAdmissionSource) MaxWALPendingBytes() int64 { return f.maxPending.Load() }
func (f *fakeAdmissionSource) WALPendingBytes() int64    { return f.pending.Load() }

func TestRuntimeAdmissionZeroAlloc(t *testing.T) {
	var diskFull atomic.Bool
	var pending atomic.Int64
	pending.Store(256)

	env := newTestRuntimeEnv(t, 10, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = false
		c.DiskFull = &diskFull
		c.MaxWALPendingBytes = 4096
		c.AdmissionWALPendingFn = pending.Load
	})

	// Admitted CheckWriteAdmission must do 0 allocations.
	admitAllocs := testing.AllocsPerRun(1000, func() {
		if err := env.rt.CheckWriteAdmission(); err != nil {
			t.Fatalf("unexpected reject: %v", err)
		}
	})
	require.Equal(t, 0.0, admitAllocs, "admitted CheckWriteAdmission must allocate 0")

	// Rejected disk-full CheckWriteAdmission must do 0 allocations.
	diskFull.Store(true)
	diskFullAllocs := testing.AllocsPerRun(1000, func() {
		if err := env.rt.CheckWriteAdmission(); err == nil {
			t.Fatal("expected disk-full reject")
		}
	})
	require.Equal(t, 0.0, diskFullAllocs, "disk-full CheckWriteAdmission reject must allocate 0")
	diskFull.Store(false)

	// Rejected WAL-pending CheckWriteAdmission must do 0 allocations.
	pending.Store(4096)
	walPendingAllocs := testing.AllocsPerRun(1000, func() {
		if err := env.rt.CheckWriteAdmission(); err == nil {
			t.Fatal("expected wal-pending reject")
		}
	})
	require.Equal(t, 0.0, walPendingAllocs, "wal-pending CheckWriteAdmission reject must allocate 0")
	pending.Store(256)

	// Also verify walAdmissionSource path does 0 allocations on admit and reject.
	src := &fakeAdmissionSource{}
	src.maxPending.Store(4096)
	src.pending.Store(128)
	env.rt.diskFull = nil
	env.rt.maxWALPendingBytes = 0
	env.rt.admissionWALPendingFn = nil
	env.rt.admissionSrc = src

	srcAdmitAllocs := testing.AllocsPerRun(1000, func() {
		if err := env.rt.CheckWriteAdmission(); err != nil {
			t.Fatalf("unexpected reject from admissionSrc: %v", err)
		}
	})
	require.Equal(t, 0.0, srcAdmitAllocs, "admissionSrc CheckWriteAdmission admit must allocate 0")

	// Compare StageWithHook allocations on admitted writes with vs without admission controls.
	openNoWAL := func(withAdmission bool) *Runtime {
		eng := newMapEngine(mapEngineConfig{Mode: VisibilityPrimaryPreCommit})
		cfg := RuntimeConfig{
			ShardID:                  11,
			RecordType:               wal.RecKVOp,
			VisibilityMode:           VisibilityPrimaryPreCommit,
			Engine:                   eng,
			Term:                     1,
			DisableBackgroundApplier: true,
		}
		if withAdmission {
			cfg.DiskFull = &diskFull
			cfg.MaxWALPendingBytes = 4096
			cfg.AdmissionWALPendingFn = pending.Load
		}
		rt, err := OpenRuntime(context.Background(), cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = rt.Close() })
		return rt
	}
	baseRT := openNoWAL(false)
	admitRT := openNoWAL(true)
	payload := []byte("k=v")
	noopHook := func(RecordID) error { return nil }

	baseAllocs := testing.AllocsPerRun(500, func() {
		if _, err := baseRT.StageWithHook(payload, noopHook); err != nil {
			t.Fatalf("base StageWithHook: %v", err)
		}
	})
	withAdmissionAllocs := testing.AllocsPerRun(500, func() {
		if _, err := admitRT.StageWithHook(payload, noopHook); err != nil {
			t.Fatalf("admit StageWithHook: %v", err)
		}
	})
	require.Equal(t, baseAllocs, withAdmissionAllocs, "admitted StageWithHook must add 0 extra allocations")
}

func TestRuntimeAdmissionDiskFullAndRecovery(t *testing.T) {
	var diskFull atomic.Bool
	env := newTestRuntimeEnv(t, 12, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = true
		c.DiskFull = &diskFull
	})

	// Admitted write succeeds when diskFull == false.
	st1, err := env.rt.Stage(encodeMapOps(mapOp{Key: "k1", Val: "v1"}))
	require.NoError(t, err)
	require.Equal(t, uint64(1), st1.ID.LSN)
	dfCnt, wpCnt := env.rt.AdmissionRejectCounts()
	require.Equal(t, uint64(0), dfCnt)
	require.Equal(t, uint64(0), wpCnt)

	// Flip diskFull -> true: Stage and StageWithHook reject with OverloadDiskFull before WAL or hook.
	diskFull.Store(true)
	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k2", Val: "v2"}))
	oe, ok := IsOverload(err)
	require.True(t, ok, "expected *OverloadError, got %v", err)
	require.Equal(t, OverloadDiskFull, oe.Reason)
	require.Equal(t, "disk_full", oe.Reason.String())
	require.Equal(t, ClassTransient, Classify(err))

	hookCalled := false
	_, err = env.rt.StageWithHook(encodeMapOps(mapOp{Key: "k3", Val: "v3"}), func(RecordID) error {
		hookCalled = true
		return nil
	})
	oe, ok = IsOverload(err)
	require.True(t, ok, "expected *OverloadError, got %v", err)
	require.Equal(t, OverloadDiskFull, oe.Reason)
	require.False(t, hookCalled, "onStaged hook must not run on admission rejection")
	require.Equal(t, uint64(1), env.rt.StagedLSN(), "rejected writes must not append to WAL")

	dfCnt, wpCnt = env.rt.AdmissionRejectCounts()
	require.Equal(t, uint64(2), dfCnt)
	require.Equal(t, uint64(0), wpCnt)

	// Flip diskFull -> false: immediate recovery.
	diskFull.Store(false)
	st2, err := env.rt.Stage(encodeMapOps(mapOp{Key: "k2", Val: "v2"}))
	require.NoError(t, err)
	require.Equal(t, uint64(2), st2.ID.LSN)
}

func TestRuntimeAdmissionWALPendingAndSourceFallback(t *testing.T) {
	var pending atomic.Int64
	pending.Store(512)

	env := newTestRuntimeEnv(t, 13, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = true
		c.MaxWALPendingBytes = 1024
		c.AdmissionWALPendingFn = pending.Load
	})

	// Below limit -> admitted.
	st1, err := env.rt.Stage(encodeMapOps(mapOp{Key: "k1", Val: "v1"}))
	require.NoError(t, err)
	require.Equal(t, uint64(1), st1.ID.LSN)

	// At/above limit -> rejected with OverloadWALPending.
	pending.Store(1024)
	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k2", Val: "v2"}))
	oe, ok := IsOverload(err)
	require.True(t, ok, "expected *OverloadError, got %v", err)
	require.Equal(t, OverloadWALPending, oe.Reason)
	require.Equal(t, "wal_pending", oe.Reason.String())
	require.Equal(t, ClassTransient, Classify(err))
	require.Equal(t, uint64(1), env.rt.StagedLSN())

	dfCnt, wpCnt := env.rt.AdmissionRejectCounts()
	require.Equal(t, uint64(0), dfCnt)
	require.Equal(t, uint64(1), wpCnt)

	// Below limit -> recovers immediately.
	pending.Store(1023)
	st2, err := env.rt.Stage(encodeMapOps(mapOp{Key: "k2", Val: "v2"}))
	require.NoError(t, err)
	require.Equal(t, uint64(2), st2.ID.LSN)

	// Verify walAdmissionSource fallback when MaxWALPendingBytes == 0 and AdmissionWALPendingFn == nil.
	src := &fakeAdmissionSource{}
	src.maxPending.Store(2048)
	src.pending.Store(2048)
	env.rt.maxWALPendingBytes = 0
	env.rt.admissionWALPendingFn = nil
	env.rt.admissionSrc = src

	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k3", Val: "v3"}))
	oe, ok = IsOverload(err)
	require.True(t, ok)
	require.Equal(t, OverloadWALPending, oe.Reason)

	// DiskFull on admissionSrc takes precedence over WALPending.
	src.diskFull.Store(true)
	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k4", Val: "v4"}))
	oe, ok = IsOverload(err)
	require.True(t, ok)
	require.Equal(t, OverloadDiskFull, oe.Reason)

	dfCnt, wpCnt = env.rt.AdmissionRejectCounts()
	require.Equal(t, uint64(1), dfCnt)
	require.Equal(t, uint64(2), wpCnt)

	// Clearing both allows writes to resume.
	src.diskFull.Store(false)
	src.pending.Store(100)
	st3, err := env.rt.Stage(encodeMapOps(mapOp{Key: "k3", Val: "v3"}))
	require.NoError(t, err)
	require.Equal(t, uint64(3), st3.ID.LSN)
}

func TestRuntimeAdmissionRecoveryNotBlocked(t *testing.T) {
	var diskFull atomic.Bool
	var pending atomic.Int64
	pending.Store(0)

	env := newTestRuntimeEnv(t, 14, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = true
		c.DiskFull = &diskFull
		c.MaxWALPendingBytes = 1024
		c.AdmissionWALPendingFn = pending.Load
	})

	// Write & commit record 1, and stage uncommitted record 2 while healthy.
	st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st1.Append))
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.PersistCommit(1))
	_, _, err = env.rt.StepApply(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint64(1), env.rt.AppliedLSN())

	st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "k2", Val: "v2"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st2.Append))

	// Engage BOTH overload triggers simultaneously.
	diskFull.Store(true)
	pending.Store(2048)

	// Primary Stage MUST be rejected.
	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k3", Val: "v3"}))
	oe, ok := IsOverload(err)
	require.True(t, ok, "primary Stage must reject under overload, got %v", err)
	require.Equal(t, OverloadDiskFull, oe.Reason)

	// 1. WithEngine (reads) and BeginEngineOp/EndEngineOp MUST succeed.
	require.NoError(t, env.rt.WithEngine(func(_ Engine) error {
		val, exists := env.eng.Get("k1")
		require.True(t, exists)
		require.Equal(t, "v1", val)
		return nil
	}))
	require.NoError(t, env.rt.BeginEngineOp())
	env.rt.EndEngineOp()

	// 2. ReclaimWAL MUST succeed under overload.
	require.NoError(t, env.rt.ReclaimWAL(context.Background()))
	require.Equal(t, uint64(1), env.rt.CheckpointLSN())

	// 3. Fence + Truncate (uncommitted LSN 2 back to anchor 1) MUST succeed under overload.
	_, _, _, err = env.rt.Fence()
	require.NoError(t, err)
	require.NoError(t, env.rt.Truncate(2, 1, st1.Record.PrefixHash))

	// 4. AppendTermBarrier MUST succeed under overload.
	barrierLSN, err := env.rt.AppendTermBarrier(3)
	require.NoError(t, err)
	require.Equal(t, uint64(2), barrierLSN)

	// 5. AppendReplicated (follower replication) MUST succeed under overload.
	// Produce a real record + PrefixHash from a primary WAL matching the follower's prefix.
	require.NoError(t, env.rt.UnfenceFollower(3))
	_, _, _, curPrefixHash := env.rt.WALState()
	pWALFS := sim.NewSimFS(sim.NewRand(777))
	pWAL, err := wal.Open(pWALFS, wal.WithClock(env.clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = pWAL.Close() }()
	require.NoError(t, pWAL.AppendShardReset(14, 3, barrierLSN, curPrefixHash))
	repPayload := encodeMapOps(mapOp{Key: "k-rep", Val: "v-rep"})
	saRep, err := pWAL.AppendStagedSync(wal.Record{
		Type:    wal.RecKVOp,
		ShardID: 14,
		Term:    3,
		Payload: repPayload,
	}, true)
	require.NoError(t, err)
	require.NoError(t, pWAL.WaitDurable(saRep))
	repRec := wal.Record{
		Type:       wal.RecKVOp,
		ShardID:    14,
		Term:       3,
		LSN:        saRep.LSN,
		PrefixHash: saRep.PrefixHash,
		Payload:    repPayload,
	}
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{repRec}))
	require.Equal(t, uint64(3), env.rt.DurableLSN())

	// 6. WipeForInstall + ResetFromSnapshot MUST succeed under overload.
	require.NoError(t, env.rt.WipeForInstall())
	require.NoError(t, env.eng.StageSnapshotFiles(10, map[string]string{"snap-k": "snap-v"}, true))
	require.NoError(t, env.rt.ResetFromSnapshot(context.Background(), 4, 10, 0xBEEF))
	require.Equal(t, uint64(10), env.rt.AppliedLSN())
	require.Equal(t, uint64(10), env.rt.CommittedLSN())
	require.NoError(t, env.rt.Unfence(4))

	// Read installed snapshot data while still overloaded.
	require.NoError(t, env.rt.WithEngine(func(_ Engine) error {
		val, exists := env.eng.Get("snap-k")
		require.True(t, exists)
		require.Equal(t, "snap-v", val)
		return nil
	}))
}
