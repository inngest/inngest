package shard

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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

	parked := func(taken *bool) func() bool {
		return func() bool {
			env.rt.commitWaitMu.Lock()
			defer env.rt.commitWaitMu.Unlock()
			return *taken
		}
	}

	commitDone := make(chan error, 1)
	go func() {
		commitDone <- env.rt.WaitCommitted(ctx, st.ID.LSN)
	}()
	require.Eventually(t, parked(&env.rt.commitWaitTaken), 2*time.Second, time.Millisecond,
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
	require.Eventually(t, parked(&env.rt.applyWaitTaken), 2*time.Second, time.Millisecond,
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
