package engine

import (
	"context"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

// TestWaitOverlayOutcomeDrivesRuntimeApply checks that a committed but
// unapplied record gets its outcome from shard.Runtime apply.  without the
// runtime branch the table either reports ErrMutationOutcomeUnknown or applies
// the record behind the runtime, and the runtime applied LSN stays behind.
func TestWaitOverlayOutcomeDrivesRuntimeApply(t *testing.T) {
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:          73,
		seed:             7130,
		commitTracking:   true,
		disableBgApplier: true,
	})
	tbl := env.adapter.Table()
	ptr := makePtr(1, 1, 7301)
	now := env.clk.NowMS()

	rec, err := tbl.prepareOverlayRec([]Mutation{
		makeTestEnqueueMutation(ptr, "b3-job", now, now, 1, []byte("b3-payload")),
	}, true)
	require.NoError(t, err)
	s, err := tbl.stagePreparedLocked(rec)
	require.NoError(t, err)
	defer tbl.releaseOverlayRec(rec)

	require.NoError(t, env.rt.FlushWAL())
	require.GreaterOrEqual(t, env.rt.DurableLSN(), s.LSN)
	env.rt.AdvanceCommit(s.LSN)
	require.Equal(t, s.LSN, env.rt.CommittedLSN())
	require.Less(t, env.rt.AppliedLSN(), s.LSN)
	require.Nil(t, rec.callerResult())

	out := tbl.waitOverlayOutcome(s.LSN, rec)
	require.NotNil(t, out)
	require.NoError(t, out.err)
	require.Equal(t, s.LSN, env.rt.AppliedLSN())

	_, err = tbl.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("b3-job"),
		GroupID: makeGroupIDWithTS(now, 2),
		AtMS:    now,
		Payload: []byte("dup"),
	})
	require.ErrorIs(t, err, queue.ErrDuplicateItem)
}
