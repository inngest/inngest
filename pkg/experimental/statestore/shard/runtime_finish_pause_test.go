package shard

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFinishWaitsForApplyPause pauses and resumes apply while a shard with no
// apply worker finishes writes.  each write commits, so Finish must wait for
// the pause to end and must not report an unknown outcome.
func TestFinishWaitsForApplyPause(t *testing.T) {
	const writes = 3000
	env := newTestRuntimeEnv(t, 1, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = false
	})

	// each write starts a fixed number of pauses.  an endless loop of pauses
	// can keep the writer from any progress.
	begin := make(chan struct{}, 1)
	var pausers sync.WaitGroup
	pausers.Go(func() {
		for range begin {
			for range 4 {
				env.rt.PauseAndDrainApply()
				env.rt.ResumeApply()
			}
		}
	})
	defer pausers.Wait()
	defer close(begin)

	for i := range writes {
		st, err := env.eng.StageOnly(env.rt, mapOp{
			Key: fmt.Sprintf("k%d", i%16),
			Val: fmt.Sprintf("v%d", i),
		})
		require.NoError(t, err)
		begin <- struct{}{}
		require.NoError(t, env.rt.Finish(context.Background(), st), "write %d", i)
		require.GreaterOrEqual(t, env.rt.AppliedLSN(), st.ID.LSN)
	}
}
