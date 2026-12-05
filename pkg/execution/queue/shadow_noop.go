package queue

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
)

// ErrShadowUnsupported is returned by ShadowNoop for shards that do not use
// Redis shadow partitions or key-queue backlog normalization.
var ErrShadowUnsupported = errors.New("shadow processing unsupported on this queue shard")

// ShadowNoop implements all 15 ShadowProcessingOperations methods by returning
// ErrShadowUnsupported. Non-Redis QueueShard implementations (such as ssqueue)
// can embed ShadowNoop without affecting existing Redis or FDB shards.
type ShadowNoop struct{}

var _ ShadowProcessingOperations = ShadowNoop{}

func (ShadowNoop) LeaseBacklogForNormalization(context.Context, *QueueBacklog) error {
	return ErrShadowUnsupported
}

func (ShadowNoop) ExtendBacklogNormalizationLease(context.Context, time.Time, *QueueBacklog) error {
	return ErrShadowUnsupported
}

func (ShadowNoop) ShadowPartitionRequeue(context.Context, *QueueShadowPartition, *time.Time) error {
	return ErrShadowUnsupported
}

func (ShadowNoop) ShadowPartitionLease(context.Context, *QueueShadowPartition, time.Duration) (*ulid.ULID, error) {
	return nil, ErrShadowUnsupported
}

func (ShadowNoop) ShadowPartitionExtendLease(context.Context, *QueueShadowPartition, ulid.ULID, time.Duration) (*ulid.ULID, error) {
	return nil, ErrShadowUnsupported
}

func (ShadowNoop) BacklogPrepareNormalize(context.Context, *QueueBacklog, *QueueShadowPartition) error {
	return ErrShadowUnsupported
}

func (ShadowNoop) BacklogRefill(context.Context, *QueueBacklog, *QueueShadowPartition, time.Time, []string, ...BacklogRefillOptionFn) (*BacklogRefillResult, error) {
	return nil, ErrShadowUnsupported
}

func (ShadowNoop) BacklogRequeue(context.Context, *QueueBacklog, *QueueShadowPartition, time.Time) error {
	return ErrShadowUnsupported
}

func (ShadowNoop) ShadowPartitionPeekNormalizeBacklogs(context.Context, *QueueShadowPartition, int64) ([]*QueueBacklog, error) {
	return nil, ErrShadowUnsupported
}

func (ShadowNoop) BacklogNormalizePeek(context.Context, *QueueBacklog, int64) (*PeekResult[QueueItem], error) {
	return nil, ErrShadowUnsupported
}

func (ShadowNoop) PeekGlobalNormalizeAccounts(context.Context, time.Time, int64) ([]uuid.UUID, error) {
	return nil, ErrShadowUnsupported
}

func (ShadowNoop) PeekGlobalShadowPartitionAccounts(context.Context, bool, time.Time, int64) ([]uuid.UUID, error) {
	return nil, ErrShadowUnsupported
}

func (ShadowNoop) ShadowPartitionPeek(context.Context, *QueueShadowPartition, bool, time.Time, int64, ...PeekOpt) ([]*QueueBacklog, int, error) {
	return nil, 0, ErrShadowUnsupported
}

func (ShadowNoop) PeekShadowPartitions(context.Context, *uuid.UUID, bool, int64, time.Time) ([]*QueueShadowPartition, error) {
	return nil, ErrShadowUnsupported
}

func (ShadowNoop) BacklogPeek(context.Context, *QueueBacklog, time.Time, time.Time, int64, ...PeekOpt) (*BacklogPeekResult, error) {
	return nil, ErrShadowUnsupported
}
