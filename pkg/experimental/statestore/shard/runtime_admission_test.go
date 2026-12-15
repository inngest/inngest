package shard

import (
	"context"
	"errors"
	"sync"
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

func TestRuntimeAdmissionDemotionFenceAndHealthPrecedence(t *testing.T) {
	var diskFull atomic.Bool
	var pending atomic.Int64

	env := newTestRuntimeEnv(t, 15, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = true
		c.DiskFull = &diskFull
		c.MaxWALPendingBytes = 1024
		c.AdmissionWALPendingFn = pending.Load
	})

	// Engage overload conditions.
	diskFull.Store(true)
	pending.Store(2048)

	// 1. Fenced shard + diskFull -> must return ErrFenced (NOT OverloadDiskFull).
	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)

	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k-fenced", Val: "v"}))
	require.ErrorIs(t, err, ErrFenced)
	_, isOverload := IsOverload(err)
	require.False(t, isOverload, "fenced shard must not return OverloadError")

	// 2. Demoted (replicaOnly) shard + diskFull -> must return ErrNotPrimary (NOT OverloadDiskFull).
	require.NoError(t, env.rt.UnfenceFollower(2))

	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k-replica", Val: "v"}))
	require.ErrorIs(t, err, ErrNotPrimary)
	_, isOverload = IsOverload(err)
	require.False(t, isOverload, "replicaOnly shard must not return OverloadError")

	_, err = env.rt.StageWithHook(encodeMapOps(mapOp{Key: "k-replica-hook", Val: "v"}), func(RecordID) error {
		t.Fatal("onStaged must not run on replicaOnly shard")
		return nil
	})
	require.ErrorIs(t, err, ErrNotPrimary)

	// Admission reject counters must not have incremented for fenced/replicaOnly calls.
	dfCnt, wpCnt := env.rt.AdmissionRejectCounts()
	require.Equal(t, uint64(0), dfCnt)
	require.Equal(t, uint64(0), wpCnt)

	// 3. Unhealthy primary shard + diskFull -> must return latched health error (NOT OverloadDiskFull).
	require.NoError(t, env.rt.Unfence(3))
	healthErr := errors.New("fatal storage failure")
	env.rt.latchHealthErr(healthErr)

	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k-unhealthy", Val: "v"}))
	require.ErrorIs(t, err, healthErr)
	_, isOverload = IsOverload(err)
	require.False(t, isOverload, "unhealthy shard must not return OverloadError")

	dfCnt, wpCnt = env.rt.AdmissionRejectCounts()
	require.Equal(t, uint64(0), dfCnt)
	require.Equal(t, uint64(0), wpCnt)
}

func TestRuntimeStageBypassAdmission(t *testing.T) {
	var diskFull atomic.Bool
	var pending atomic.Int64

	env := newTestRuntimeEnv(t, 16, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = true
		c.DiskFull = &diskFull
		c.MaxWALPendingBytes = 1024
		c.AdmissionWALPendingFn = pending.Load
	})

	// Case 1: diskFull == true.
	diskFull.Store(true)
	_, err := env.rt.Stage(encodeMapOps(mapOp{Key: "k-rej-df", Val: "v"}))
	oe, ok := IsOverload(err)
	require.True(t, ok)
	require.Equal(t, OverloadDiskFull, oe.Reason)

	_, err = env.rt.StageWithHook(encodeMapOps(mapOp{Key: "k-rej-df-hook", Val: "v"}), func(RecordID) error {
		t.Fatal("hook must not run when StageWithHook rejects")
		return nil
	})
	oe, ok = IsOverload(err)
	require.True(t, ok)
	require.Equal(t, OverloadDiskFull, oe.Reason)

	st1, err := env.rt.StageBypassAdmission(encodeMapOps(mapOp{Key: "k-bypass-df", Val: "v"}))
	require.NoError(t, err)
	require.Equal(t, uint64(1), st1.ID.LSN)

	hookID := RecordID{}
	st2, err := env.rt.StageWithHookBypassAdmission(encodeMapOps(mapOp{Key: "k-bypass-df-hook", Val: "v"}), func(id RecordID) error {
		hookID = id
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, uint64(2), st2.ID.LSN)
	require.Equal(t, st2.ID, hookID)

	// Case 2: walPending >= maxWALPending (with diskFull == false).
	diskFull.Store(false)
	pending.Store(2048)

	_, err = env.rt.Stage(encodeMapOps(mapOp{Key: "k-rej-wp", Val: "v"}))
	oe, ok = IsOverload(err)
	require.True(t, ok)
	require.Equal(t, OverloadWALPending, oe.Reason)

	_, err = env.rt.StageWithHook(encodeMapOps(mapOp{Key: "k-rej-wp-hook", Val: "v"}), func(RecordID) error {
		t.Fatal("hook must not run when StageWithHook rejects on walPending")
		return nil
	})
	oe, ok = IsOverload(err)
	require.True(t, ok)
	require.Equal(t, OverloadWALPending, oe.Reason)

	st3, err := env.rt.StageBypassAdmission(encodeMapOps(mapOp{Key: "k-bypass-wp", Val: "v"}))
	require.NoError(t, err)
	require.Equal(t, uint64(3), st3.ID.LSN)

	hookID = RecordID{}
	st4, err := env.rt.StageWithHookBypassAdmission(encodeMapOps(mapOp{Key: "k-bypass-wp-hook", Val: "v"}), func(id RecordID) error {
		hookID = id
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, uint64(4), st4.ID.LSN)
	require.Equal(t, st4.ID, hookID)

	// Bypass methods must still respect fence / replicaOnly / health checks.
	_, _, _, err = env.rt.Fence()
	require.NoError(t, err)
	_, err = env.rt.StageBypassAdmission(encodeMapOps(mapOp{Key: "k-fenced", Val: "v"}))
	require.ErrorIs(t, err, ErrFenced)
	require.NoError(t, env.rt.UnfenceFollower(2))
	_, err = env.rt.StageWithHookBypassAdmission(encodeMapOps(mapOp{Key: "k-replica", Val: "v"}), nil)
	require.ErrorIs(t, err, ErrNotPrimary)
}

func TestListStagingDynamicSetMaxBytes(t *testing.T) {
	ls := NewListStaging(ListStagingConfig{MaxBytes: 100})
	require.Equal(t, int64(100), ls.MaxBytes())

	// Add 60 bytes staged.
	require.NoError(t, ls.Add(1, make([]byte, 60)))
	require.Equal(t, int64(60), ls.Bytes())
	require.False(t, ls.HasPressure(), "60 < 75 pressure threshold")

	// 40 more bytes fits within 100.
	ok, err := ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 2, Payload: make([]byte, 40)}})
	require.NoError(t, err)
	require.True(t, ok)

	// Tighten cap to 70 -> 40 bytes no longer fits, 10 bytes fits, pressure threshold becomes 52 (<= 60).
	ls.SetMaxBytes(70)
	require.Equal(t, int64(70), ls.MaxBytes())
	require.True(t, ls.HasPressure(), "60 >= 75% of 70 (52)")

	ok, err = ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 2, Payload: make([]byte, 40)}})
	require.NoError(t, err)
	require.False(t, ok)

	ok, err = ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 2, Payload: make([]byte, 10)}})
	require.NoError(t, err)
	require.True(t, ok)

	// Loosen cap to 200 -> 100 more bytes fits, pressure drops (60 < 150).
	ls.SetMaxBytes(200)
	require.Equal(t, int64(200), ls.MaxBytes())
	require.False(t, ls.HasPressure())

	ok, err = ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 2, Payload: make([]byte, 100)}})
	require.NoError(t, err)
	require.True(t, ok)

	// Negative values clamp to 0 (unbounded) and clear auto-derived pressure.
	ls.SetMaxBytes(-50)
	require.Equal(t, int64(0), ls.MaxBytes())
	require.False(t, ls.HasPressure())

	ok, err = ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 2, Payload: make([]byte, 10_000)}})
	require.NoError(t, err)
	require.True(t, ok)

	// Concurrent SetMaxBytes + MaxBytes + Admit + HasPressure must be race-free.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := make([]byte, 30)
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = ls.Admit([]AdmitItem{{Kind: AdmitEngineRecord, LSN: 2, Payload: payload}})
					_ = ls.MaxBytes()
					_ = ls.HasPressure()
				}
			}
		}()
	}
	for i := range 1000 {
		switch i % 3 {
		case 0:
			ls.SetMaxBytes(0)
		case 1:
			ls.SetMaxBytes(80)
		case 2:
			ls.SetMaxBytes(120)
		}
	}
	close(stop)
	wg.Wait()
}
