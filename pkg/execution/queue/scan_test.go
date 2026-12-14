package queue

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type scanTestShard struct {
	*mockShardForIterator
	partitionPeekCalls atomic.Int32
	partitions         []*QueuePartition
	items              []*QueueItem
}

func (s *scanTestShard) PartitionPeek(_ context.Context, _ bool, _ time.Time, _ int64) ([]*QueuePartition, error) {
	s.partitionPeekCalls.Add(1)
	return s.partitions, nil
}

func (s *scanTestShard) Peek(_ context.Context, _ *QueuePartition, _ time.Time, _ int64) ([]*QueueItem, error) {
	items := make([]*QueueItem, len(s.items))
	for i, item := range s.items {
		cp := *item
		items[i] = &cp
	}
	return items, nil
}

func (s *scanTestShard) PartitionRequeue(_ context.Context, _ *QueuePartition, _ time.Time, _ bool) error {
	return nil
}

func TestMinWorkersFree(t *testing.T) {
	tests := []struct {
		numWorkers int32
		want       int64
	}{
		{numWorkers: -1, want: 1},
		{numWorkers: 0, want: 1},
		{numWorkers: 1, want: 1},
		{numWorkers: 2, want: 2},
		{numWorkers: 4, want: 4},
		{numWorkers: 5, want: 5},
		{numWorkers: 6, want: 5},
		{numWorkers: 100, want: 5},
	}

	for _, tc := range tests {
		t.Run(fmt.Sprintf("numWorkers=%d", tc.numWorkers), func(t *testing.T) {
			q := &queueProcessor{
				QueueOptions: NewQueueOptions(WithNumWorkers(tc.numWorkers)),
			}
			require.Equal(t, tc.want, q.minWorkersFree())
		})
	}
}

func TestExecutionScanWorkerCapacity(t *testing.T) {
	tests := []struct {
		name          string
		numWorkers    int32
		busyWorkers   int64
		busyPartition bool
		wantScan      bool
	}{
		{
			name:        "zero workers skips scan",
			numWorkers:  0,
			busyWorkers: 0,
			wantScan:    false,
		},
		{
			name:        "1 worker idle scans",
			numWorkers:  1,
			busyWorkers: 0,
			wantScan:    true,
		},
		{
			name:        "1 worker busy skips scan",
			numWorkers:  1,
			busyWorkers: 1,
			wantScan:    false,
		},
		{
			name:        "4 workers idle scans",
			numWorkers:  4,
			busyWorkers: 0,
			wantScan:    true,
		},
		{
			name:        "4 workers with 1 busy skips scan",
			numWorkers:  4,
			busyWorkers: 1,
			wantScan:    false,
		},
		{
			name:        "4 workers all busy skips scan",
			numWorkers:  4,
			busyWorkers: 4,
			wantScan:    false,
		},
		{
			name:        "5 workers idle scans",
			numWorkers:  5,
			busyWorkers: 0,
			wantScan:    true,
		},
		{
			name:        "5 workers with 1 busy skips scan",
			numWorkers:  5,
			busyWorkers: 1,
			wantScan:    false,
		},
		{
			name:        "10 workers with 5 free scans",
			numWorkers:  10,
			busyWorkers: 5,
			wantScan:    true,
		},
		{
			name:        "10 workers with 4 free skips scan",
			numWorkers:  10,
			busyWorkers: 6,
			wantScan:    false,
		},
		{
			name:          "4 workers idle with no partition capacity skips scan",
			numWorkers:    4,
			busyWorkers:   0,
			busyPartition: true,
			wantScan:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := clockwork.NewFakeClock()
			shard := &scanTestShard{
				mockShardForIterator: &mockShardForIterator{name: "test-shard"},
			}
			registry, err := NewSingleShardRegistry(shard)
			require.NoError(t, err)

			q, err := New(
				t.Context(),
				"scan-test",
				registry,
				WithClock(clock),
				WithPollTick(10*time.Millisecond),
				WithNumWorkers(tc.numWorkers),
				WithNumPartitionWorkers(1),
				WithRunMode(QueueRunMode{Partition: true}),
			)
			require.NoError(t, err)

			if tc.busyWorkers > 0 {
				require.True(t, q.Semaphore().TryAcquire(tc.busyWorkers))
				defer q.Semaphore().Release(tc.busyWorkers)
			}
			if tc.busyPartition {
				require.True(t, q.partitionSem.TryAcquire(1))
				defer q.partitionSem.Release(1)
			}

			scanCtx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- q.executionScan(scanCtx, func(_ context.Context, _ ProcessItem) (DispatchedItem, error) {
					return NewCompletedDispatchedItem(DispatchedItemResult{}), nil
				})
			}()

			clock.BlockUntil(1)
			clock.Advance(10 * time.Millisecond)

			if tc.wantScan {
				require.Eventually(t, func() bool {
					return shard.partitionPeekCalls.Load() >= 1
				}, time.Second, time.Millisecond)
			} else {
				require.Never(t, func() bool {
					return shard.partitionPeekCalls.Load() > 0
				}, 30*time.Millisecond, time.Millisecond)
			}

			cancel()
			require.NoError(t, <-done)
		})
	}
}

func TestExecutionScanDispatchesWithSmallWorkerPool(t *testing.T) {
	for _, numWorkers := range []int32{1, 4, 5} {
		t.Run(fmt.Sprintf("numWorkers=%d", numWorkers), func(t *testing.T) {
			clock := clockwork.NewFakeClock()
			accountID := uuid.New()
			envID := uuid.New()
			fnID := uuid.New()

			shard := &scanTestShard{
				mockShardForIterator: &mockShardForIterator{name: "test-shard"},
				partitions: []*QueuePartition{
					{
						ID:         fnID.String(),
						AccountID:  accountID,
						EnvID:      &envID,
						FunctionID: &fnID,
					},
				},
				items: []*QueueItem{
					{
						ID:          "item-1",
						FunctionID:  fnID,
						WorkspaceID: envID,
						AtMS:        clock.Now().UnixMilli(),
						Data: Item{
							Kind: KindStart,
							Identifier: state.Identifier{
								AccountID:   accountID,
								WorkspaceID: envID,
								WorkflowID:  fnID,
								RunID:       ulid.Make(),
							},
						},
					},
				},
			}
			registry, err := NewSingleShardRegistry(shard)
			require.NoError(t, err)

			q, err := New(
				t.Context(),
				"scan-dispatch-test",
				registry,
				WithClock(clock),
				WithPollTick(10*time.Millisecond),
				WithNumWorkers(numWorkers),
				WithRunMode(QueueRunMode{Partition: true}),
			)
			require.NoError(t, err)

			dispatched := make(chan string, 2)
			scanCtx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- q.executionScan(scanCtx, func(_ context.Context, item ProcessItem) (DispatchedItem, error) {
					dispatched <- item.I.ID
					return NewCompletedDispatchedItem(DispatchedItemResult{}), nil
				})
			}()

			clock.BlockUntil(1)
			clock.Advance(10 * time.Millisecond)

			select {
			case id := <-dispatched:
				require.Equal(t, "item-1", id)
			case <-time.After(time.Second):
				t.Fatalf("expected item dispatch with numWorkers=%d", numWorkers)
			}
			require.EqualValues(t, 1, shard.partitionPeekCalls.Load())

			// While 1 worker is busy, available capacity is numWorkers-1 < minWorkersFree(),
			// so the next tick must skip scanning.
			clock.Advance(10 * time.Millisecond)
			require.Never(t, func() bool {
				return shard.partitionPeekCalls.Load() > 1
			}, 30*time.Millisecond, time.Millisecond)

			// Releasing the worker restores full capacity and allows scanning to resume.
			q.Semaphore().Release(1)
			clock.Advance(10 * time.Millisecond)

			select {
			case id := <-dispatched:
				require.Equal(t, "item-1", id)
			case <-time.After(time.Second):
				t.Fatalf("expected second item dispatch after worker release with numWorkers=%d", numWorkers)
			}
			q.Semaphore().Release(1)

			cancel()
			require.NoError(t, <-done)
		})
	}
}
