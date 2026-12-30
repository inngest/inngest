package queue

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQueueProducerSelectShardPreservesCanonicalErrors(t *testing.T) {
	resolveErr := errors.New("resolve shard")

	tests := []struct {
		name      string
		shardName string
		selector  shardSelector
		expected  error
	}{
		{
			name:      "forced shard not found",
			shardName: "missing",
			selector:  alwaysShard(nil),
			expected:  ErrQueueShardNotFound,
		},
		{
			name: "selector error",
			selector: func(context.Context, Scope, *string) (QueueShard, error) {
				return nil, resolveErr
			},
			expected: resolveErr,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			registry := mustShardRegistry(t,
				map[string]QueueShard{"available": newTestShard("available", "")},
				WithShardSelector(test.selector),
			)
			producer := &queueProducer{shards: registry}

			_, err := producer.selectShard(context.Background(), test.shardName, QueueItem{})

			require.ErrorIs(t, err, test.expected)
		})
	}
}

func TestQueueProducerSelectShardPassesKindForSystemQueue(t *testing.T) {
	systemShard := newTestShard("system", "")
	tenantShard := newTestShard("tenant", "")

	var gotScope Scope
	var gotKind *string
	registry := mustShardRegistry(t,
		map[string]QueueShard{"system": systemShard, "tenant": tenantShard},
		WithShardSelector(func(_ context.Context, scope Scope, kind *string) (QueueShard, error) {
			gotScope = scope
			gotKind = kind
			if kind != nil {
				return systemShard, nil
			}
			return tenantShard, nil
		}),
	)
	// No WithProducerKindToQueueMapping configured.
	producer := &queueProducer{shards: registry}

	queueName := KindObjectExpire
	shard, err := producer.selectShard(context.Background(), "", QueueItem{
		QueueName: &queueName,
		Data:      Item{Kind: KindObjectExpire},
	})
	require.NoError(t, err)
	require.Equal(t, systemShard, shard)
	require.True(t, gotScope.IsSystem)
	require.NotNil(t, gotKind)
	require.Equal(t, KindObjectExpire, *gotKind)
}
