package redis_state

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

func TestNewStoresMemoizedStepsVerbatim(t *testing.T) {
	ctx := context.Background()
	r := miniredis.RunT(t)
	rc, err := rueidis.NewClient(rueidis.ClientOption{InitAddress: []string{r.Addr()}, DisableCache: true})
	require.NoError(t, err)
	t.Cleanup(rc.Close)

	unsharded := NewUnshardedClient(rc, StateDefaultKey, QueueDefaultKey)
	mgr := shardedMgr{s: NewShardedClient(ShardedClientOpts{
		UnshardedClient:        unsharded,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        StateDefaultKey,
		QueueDefaultKey:        QueueDefaultKey,
		FnRunIsSharded:         AlwaysShardOnRun,
	})}

	id := state.Identifier{
		AccountID:  uuid.New(),
		WorkflowID: uuid.New(),
		RunID:      ulid.MustNew(ulid.Now(), rand.Reader),
	}
	output := `{"data":{"big":9007199254740993,"empty":[],"nested":{"list":[]},"text":"a<b/é \\\"q\\\""}}`
	_, err = mgr.New(ctx, state.Input{
		Identifier:     id,
		EventBatchData: []map[string]any{{"name": "test/event"}},
		Steps: []state.MemoizedStep{
			{ID: "step", Data: json.RawMessage(output)},
			{ID: "sleep", Data: nil},
		},
		StepInputs: []state.MemoizedStep{
			{ID: "input", Data: json.RawMessage(`[9007199254740993,[]]`)},
		},
	})
	require.NoError(t, err)

	steps, err := mgr.LoadSteps(ctx, id.AccountID, id.WorkflowID, id.RunID)
	require.NoError(t, err)

	// compare the bytes of the numbers and arrays; JSONEq would read numbers as floats.
	for _, want := range []string{`"big":9007199254740993`, `"empty":[]`, `"list":[]`} {
		require.Contains(t, string(steps["step"]), want)
	}
	require.JSONEq(t, output, string(steps["step"]))
	require.Equal(t, "null", string(steps["sleep"]))
	require.Equal(t, `{"input":[9007199254740993,[]]}`, string(steps["input"]))
}
