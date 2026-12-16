package shard

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestRuntimePauseBeforeEnginePin(t *testing.T) {
	rt := newTestRuntimeEnv(t, 5106, mapEngineConfig{Mode: VisibilityApplied}, nil).rt
	// finish the pause after the caller sees an open engine but before
	// it counts itself.  the table can now be replaced.
	sim.SetPointHook(func(point string) {
		if point == "shard.op.before_pin" {
			require.Zero(t, rt.opActive.Load())
			rt.PauseAndDrainOps()
		}
	})
	defer sim.SetPointHook(nil)
	defer rt.ResumeOps()
	err := rt.WithEngine(func(Engine) error {
		t.Fatal("engine opened after the pause drained")
		return nil
	})
	require.ErrorIs(t, err, ErrFenced)
	require.Zero(t, rt.opActive.Load())
}

func TestRuntimeNestedPausesDrainEngineOps(t *testing.T) {
	rt := newTestRuntimeEnv(t, 5104, mapEngineConfig{Mode: VisibilityApplied}, nil).rt
	require.NoError(t, rt.BeginEngineOp())
	var release sync.Once
	defer release.Do(rt.EndEngineOp)

	drained := make(chan struct{}, 2)
	for range 2 {
		go func() {
			rt.PauseAndDrainOps()
			drained <- struct{}{}
		}()
	}
	require.Eventually(t, func() bool { return rt.opPauseCount.Load() == 2 }, time.Second, time.Millisecond)
	unexpected := func(Engine) error {
		t.Fatal("engine opened during pause")
		return nil
	}
	require.ErrorIs(t, rt.WithEngine(unexpected), ErrFenced)
	require.ErrorIs(t, rt.WithEnginePinned(false, unexpected), ErrFenced)
	require.Empty(t, drained)

	release.Do(rt.EndEngineOp)
	for range 2 {
		select {
		case <-drained:
		case <-time.After(time.Second):
			t.Fatal("last engine operation did not wake both pauses")
		}
	}
	rt.ResumeOps()
	require.ErrorIs(t, rt.WithEngine(unexpected), ErrFenced)
	rt.ResumeOps()
	require.NoError(t, rt.WithEngine(func(Engine) error { return nil }))
}

func TestRuntimeVisibleRecordSkipsApplyWait(t *testing.T) {
	env := newTestRuntimeEnv(t, 5105, mapEngineConfig{Mode: VisibilityApplied}, nil)
	rt := env.rt
	st, err := env.eng.StageOnly(rt, mapOp{Key: "k", Val: "v"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st.Append))
	rt.AdvanceCommit(st.ID.LSN)
	require.Eventually(t, func() bool { return rt.AppliedLSN() >= st.ID.LSN }, time.Second, time.Millisecond)
	// the worker publishes the LSN before it clears applyWaitTaken.
	// let it finish so it cannot hide a new waiter.
	rt.PauseAndDrainApply()
	defer rt.ResumeApply()
	// Lock applyWaitMu while calling waitVisible on an already-visible record:
	// the fast path must return without touching applyWaitMu or registering a waiter.
	rt.applyWaitMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- rt.waitVisible(t.Context(), st.ID, st.ResetGen)
	}()
	select {
	case err := <-done:
		rt.applyWaitMu.Unlock()
		require.NoError(t, err)
	case <-time.After(150 * time.Millisecond):
		rt.applyWaitMu.Unlock()
		<-done
		t.Fatal("waitVisible registered a waiter for an already-visible record")
	}
	require.False(t, rt.hasApplyWaiters())
}

func TestRuntimeApplyWaitersWakeOnlyUpToAppliedLSN(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	env := newTestRuntimeEnv(t, 5107, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyNeedsPersistedCommit = false
	})
	rt := env.rt
	rt.PauseAndDrainApply()
	defer rt.ResumeApply()

	st1, err := env.eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	st2, err := env.eng.StageOnly(rt, mapOp{Key: "k2", Val: "v2"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st2.Append))
	rt.AdvanceCommit(st2.ID.LSN)

	done1 := make(chan error, 1)
	go func() { done1 <- rt.waitVisible(ctx, st1.ID, st1.ResetGen) }()
	done2 := make(chan error, 1)
	go func() { done2 <- rt.waitVisible(ctx, st2.ID, st2.ResetGen) }()

	require.Eventually(t, func() bool { return rt.applyWaiterCount.Load() == 2 }, 2*time.Second, time.Millisecond)

	// Advance appliedLSN only to st1: waiter 1 wakes, waiter 2 remains parked.
	require.True(t, rt.advanceAppliedLSN(st1.ID.LSN))
	rt.notifyApplyWaiters(st1.ID.LSN)
	select {
	case err := <-done1:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("waiter 1 did not wake for st1")
	}
	require.Equal(t, int32(1), rt.applyWaiterCount.Load())
	select {
	case err := <-done2:
		t.Fatalf("waiter 2 woke early: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	// Advancing to st2 wakes waiter 2 and drains all waiters.
	require.True(t, rt.advanceAppliedLSN(st2.ID.LSN))
	rt.notifyApplyWaiters(st2.ID.LSN)
	select {
	case err := <-done2:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("waiter 2 did not wake for st2")
	}
	require.False(t, rt.hasApplyWaiters())
}

// a caller parked in WaitCommitted or waitVisible must wake on the next
// commit or apply, also when an earlier broadcast found no waiter.  a waiter
// that does not wake stays parked until its context ends, and the write it
// waits for does not return.
func TestRuntimeBroadcastWakesWaiterAfterIdleBroadcast(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	env := newTestRuntimeEnv(t, 5102, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyNeedsPersistedCommit = false
	})

	blockCh := make(chan struct{})
	var unblockOnce sync.Once
	unblockApply := func() { unblockOnce.Do(func() { close(blockCh) }) }
	defer unblockApply()
	env.eng.mu.Lock()
	env.eng.blockApplyCh = blockCh
	env.eng.mu.Unlock()

	// these broadcasts find no waiter.
	env.rt.broadcastCommitWaiters()
	env.rt.broadcastApplyWaiters()

	st, err := env.eng.StageOnly(env.rt, mapOp{
		Key: "k1",
		Val: "v1",
	})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st.Append))

	commitDone := make(chan error, 1)
	go func() {
		commitDone <- env.rt.WaitCommitted(ctx, st.ID.LSN)
	}()
	require.Eventually(t, env.rt.hasCommitWaiters, 2*time.Second, time.Millisecond,
		"WaitCommitted did not park on the commit channel")
	env.rt.AdvanceCommit(st.ID.LSN)
	select {
	case err := <-commitDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("commit waiter not woken by the commit")
	}

	applyDone := make(chan error, 1)
	go func() {
		applyDone <- env.rt.waitVisible(ctx, st.ID, st.ResetGen)
	}()
	require.Eventually(t, env.rt.hasApplyWaiters, 2*time.Second, time.Millisecond,
		"waitVisible did not park on the apply channel")
	unblockApply()
	select {
	case err := <-applyDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("apply waiter not woken by the apply")
	}
	require.GreaterOrEqual(t, env.rt.AppliedLSN(), st.ID.LSN)
}
