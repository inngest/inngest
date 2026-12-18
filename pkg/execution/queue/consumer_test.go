package queue

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestConsumerDequeueResolvesUserShard(t *testing.T) {
	ctx := t.Context()
	accountID, envID, functionID := uuid.New(), uuid.New(), uuid.New()
	item := QueueItem{
		ID: "timeout", FunctionID: functionID,
		Data: Item{Kind: KindPause, Identifier: state.Identifier{AccountID: accountID, WorkspaceID: envID, WorkflowID: functionID}},
	}
	for _, tc := range []struct {
		name, shard            string
		wantResolve, wantError bool
		changeItem             func(*QueueItem)
	}{
		{name: "implicit user shard", wantResolve: true},
		{name: "explicit shard", shard: "old"},
		{name: "missing scope", changeItem: func(i *QueueItem) { i.Data.Identifier.AccountID = uuid.Nil }, wantError: true},
		{name: "leased item", changeItem: func(i *QueueItem) { i.LeaseID = new(ulid.Make()) }, wantError: true},
		{name: "system item", changeItem: func(i *QueueItem) { i.QueueName = new("system") }, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldShard, currentShard := newTestShard("old", ""), newTestShard("current", "")
			resolved := false
			registry, err := NewShardRegistry(map[string]QueueShard{"old": oldShard, "current": currentShard}, WithShardSelector(func(_ context.Context, scope Scope, kind *string) (QueueShard, error) {
				resolved = true
				require.Equal(t, Scope{AccountID: accountID, EnvID: envID, FunctionID: functionID}, scope)
				require.Nil(t, kind)
				return currentShard, nil
			}))
			require.NoError(t, err)
			i := item
			if tc.changeItem != nil {
				tc.changeItem(&i)
			}
			err = NewConsumer(registry).Dequeue(ctx, tc.shard, i)
			if tc.wantError {
				require.Error(t, err)
				require.Zero(t, oldShard.dequeueCalls)
				require.Zero(t, currentShard.dequeueCalls)
			} else {
				require.NoError(t, err)
				if tc.wantResolve {
					require.EqualValues(t, 1, currentShard.dequeueCalls)
					require.Zero(t, oldShard.dequeueCalls)
				} else {
					require.EqualValues(t, 1, oldShard.dequeueCalls)
					require.Zero(t, currentShard.dequeueCalls)
				}
			}
			require.Equal(t, tc.wantResolve, resolved)
		})
	}
}
