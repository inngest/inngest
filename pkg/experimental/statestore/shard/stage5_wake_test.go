package shard

import (
	"testing"
	"time"
)

// a waiter that read the channel before a broadcast must wake on that
// broadcast, also when an earlier broadcast found no waiter.
func TestRuntimeBroadcastWakesWaiterAfterIdleBroadcast(t *testing.T) {
	env := newTestRuntimeEnv(t, 5102, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
	})
	env.rt.broadcastCommitWaiters()
	env.rt.broadcastApplyWaiters()

	env.rt.commitWaitMu.Lock()
	commitCh := env.rt.commitWaitCh
	env.rt.commitWaitTaken = true
	applyCh := env.rt.applyWaitCh
	env.rt.applyWaitTaken = true
	env.rt.commitWaitMu.Unlock()

	env.rt.broadcastCommitWaiters()
	env.rt.broadcastApplyWaiters()
	for name, ch := range map[string]chan struct{}{
		"commit": commitCh,
		"apply":  applyCh,
	} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("%s waiter not woken by broadcast", name)
		}
	}
}

