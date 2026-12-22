package queue

import (
	"context"
	"fmt"
)

type queueConsumer struct {
	shards QueueShardRegistry
}

func NewConsumer(shards QueueShardRegistry) Consumer {
	return &queueConsumer{shards: shards}
}

// Dequeue implements Consumer.
func (c *queueConsumer) Dequeue(ctx context.Context, shardName string, i QueueItem, opts ...DequeueOptionFn) error {
	var shard QueueShard
	var err error
	if shardName == "" {
		scope := ScopeFromQueueItem(i)
		if scope.IsSystem || i.LeaseID != nil {
			return fmt.Errorf("system or leased queue item dequeue requires a shard name")
		}
		if err := scope.ValidateIDs(); err != nil {
			return err
		}
		shard, err = c.shards.Resolve(ctx, scope, nil)
	} else {
		shard, err = c.shards.ByName(shardName)
	}
	if err != nil {
		return err
	}

	return shard.Dequeue(ctx, i, opts...)
}
