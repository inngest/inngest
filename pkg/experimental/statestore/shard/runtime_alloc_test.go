package shard

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// every run write advances the applied and the committed LSN.  a broadcast
// with no waiter must not allocate, or each run write pays two allocations
// for channels that nobody reads.
func TestRuntimeBroadcastNoWaiterZeroAllocs(t *testing.T) {
	if lockrank.Enabled {
		t.Skip("a lockrank build records each lock and allocates")
	}
	env := newTestRuntimeEnv(t, 5101, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
	})
	allocs := testing.AllocsPerRun(100, func() {
		env.rt.broadcastCommitWaiters()
		env.rt.broadcastApplyWaiters()
	})
	require.Zero(t, allocs, "broadcast with no waiter allocated %.1f times per call", allocs)
}

type captureReplicationHook struct {
	mu  sync.Mutex
	rec wal.Record
}

func (h *captureReplicationHook) OnMutation(_ context.Context, rec wal.Record) error {
	h.mu.Lock()
	h.rec = rec
	h.mu.Unlock()
	return nil
}

func (h *captureReplicationHook) OnMutationWithLocalSync(_ context.Context, rec wal.Record, waitLocal func() error) error {
	if err := waitLocal(); err != nil {
		return err
	}
	h.mu.Lock()
	h.rec = rec
	h.mu.Unlock()
	return nil
}

// a run write stages a payload that it encoded for that write only.  Finish
// must give that buffer to the replication hook without a copy.  a Stage
// caller keeps its buffer, so its record must reach the hook as a copy.
func TestRuntimeFinishOwnedPayloadNoCopy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	env := newTestRuntimeEnv(t, 5103, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = false
	})
	hook := &captureReplicationHook{}
	env.rt.SetReplicationHook(hook)

	stageAndFinish := func(key string, withHook bool) (sent, staged []byte) {
		raw := encodeMapOps(mapOp{
			Key: key,
			Val: "v",
		})
		env.eng.orderMu.Lock()
		var onStaged func(RecordID) error
		if withHook {
			onStaged = func(id RecordID) error {
				env.eng.mu.Lock()
				env.eng.enqueueStagedLocked(id.LSN, id, true, raw, []mapOp{{Key: key, Val: "v"}})
				env.eng.mu.Unlock()
				return nil
			}
		}
		st, err := env.rt.StageWithHook(raw, onStaged)
		if !withHook && err == nil {
			env.eng.mu.Lock()
			env.eng.enqueueStagedLocked(st.ID.LSN, st.ID, true, raw, []mapOp{{Key: key, Val: "v"}})
			env.eng.mu.Unlock()
		}
		env.eng.orderMu.Unlock()
		require.NoError(t, err)
		_ = env.rt.Finish(ctx, st)
		hook.mu.Lock()
		defer hook.mu.Unlock()
		require.Equal(t, st.ID.LSN, hook.rec.LSN)
		return hook.rec.Payload, raw
	}

	sent, raw := stageAndFinish("owned", true)
	require.Equal(t, raw, sent)
	require.Same(t, &raw[0], &sent[0], "Finish copied a payload that StageWithHook took ownership of")

	sent, raw = stageAndFinish("kept", false)
	require.Equal(t, raw, sent)
	require.NotSame(t, &raw[0], &sent[0], "Finish must copy a payload that the Stage caller keeps")
}

// a follower decodes each run payload in Admit before the WAL append and
// again when it applies the record.  a third decode in Add costs the
// follower allocations on every replicated record.
func TestListStagingAddDoesNotValidate(t *testing.T) {
	var calls int
	ls := NewListStaging(ListStagingConfig{
		Validate: func(p []byte) error {
			calls++
			if len(p) == 0 || p[0] == '!' {
				return errListTestMalformed
			}
			return nil
		},
	})
	payload := []byte("ok")
	ok, err := ls.Admit([]AdmitItem{{
		Kind:    AdmitEngineRecord,
		LSN:     1,
		Payload: payload,
	}})
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, ls.Add(1, payload))
	require.Equal(t, 1, calls, "Validate ran outside Admit")

	ok, err = ls.Admit([]AdmitItem{{
		Kind:    AdmitEngineRecord,
		LSN:     2,
		Payload: []byte("!bad"),
	}})
	require.ErrorIs(t, err, errListTestMalformed)
	require.False(t, ok)
}
