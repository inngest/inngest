package queue

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// an early capacity release waits for ProcessItem's final queue mutation
// before it notifies the shard.  a failed requeue must not wait on that
// release in turn, or ProcessItem never returns and the worker is lost.
func TestProcessItemEarlyReleaseThenRequeueErrorReturns(t *testing.T) {
	ctx := context.Background()
	requeueFailed := errors.New("requeue failed")
	requeued := make(chan struct{})
	notified := make(chan bool, 2)
	shard := &requeueErrorNotifierShard{
		requeueErrorShard: &requeueErrorShard{
			mockShardForIterator: &mockShardForIterator{name: "test"},
			requeueErr:           requeueFailed,
		},
		requeued: requeued,
		notified: notified,
	}
	registry, err := NewSingleShardRegistry(shard)
	require.NoError(t, err)

	releases := make(chan *constraintapi.CapacityReleaseRequest, 2)
	q, err := New(ctx, "test", registry, WithCapacityManager(releaseRecordingManager{
		releases: releases,
	}))
	require.NoError(t, err)

	capacityLeaseID, err := ulid.New(ulid.Timestamp(time.Now().Add(time.Minute)), rand.Reader)
	require.NoError(t, err)
	itemLeaseID := ulid.Make()
	item := QueueItem{
		ID:         "early-release-item",
		FunctionID: uuid.New(),
		LeaseID:    &itemLeaseID,
		Data: Item{
			Kind: KindEdge,
			Identifier: state.Identifier{
				AccountID:   uuid.New(),
				WorkspaceID: uuid.New(),
				WorkflowID:  uuid.New(),
				RunID:       ulid.Make(),
			},
		},
	}

	done := make(chan error, 1)
	go func() {
		_, err := q.ProcessItem(ctx, ProcessItem{
			I: item,
			CapacityLease: &CapacityLease{
				LeaseID:    capacityLeaseID,
				IssuedAtMS: time.Now().UnixMilli(),
			},
		}, func(_ context.Context, info RunInfo, _ Item) (RunResult, error) {
			// this runs on a goroutine ProcessItem starts, so no require here.
			assert.NoError(t, info.CapacityLease.Release())
			// the release holds releaseCapacityLeaseMu once the manager sees it.
			select {
			case req := <-releases:
				assert.Equal(t, capacityLeaseID, req.LeaseID)
			case <-time.After(time.Second):
				t.Error("early release never reached the capacity manager")
			}
			return RunResult{}, errors.New("step failed")
		})
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, requeueFailed)
	case <-time.After(5 * time.Second):
		t.Fatal("ProcessItem did not return: early capacity release and requeue error deadlocked")
	}

	// the shard is notified once, and only after the final requeue attempt.
	select {
	case afterRequeue := <-notified:
		require.True(t, afterRequeue, "capacity release notified before the final requeue")
	case <-time.After(time.Second):
		t.Fatal("capacity release was never notified")
	}

	// the deferred release at exit must not release the lease again.
	select {
	case <-releases:
		t.Fatal("the capacity lease was released twice")
	case <-notified:
		t.Fatal("capacity release was notified twice")
	case <-time.After(100 * time.Millisecond):
	}
}

type requeueErrorNotifierShard struct {
	*requeueErrorShard
	requeued chan struct{}
	notified chan<- bool
}

func (s *requeueErrorNotifierShard) Requeue(ctx context.Context, item QueueItem, at time.Time, opts ...RequeueOptionFn) error {
	err := s.requeueErrorShard.Requeue(ctx, item, at, opts...)
	close(s.requeued)
	return err
}

func (s *requeueErrorNotifierShard) CapacityReleased(context.Context, QueueItem) {
	select {
	case <-s.requeued:
		s.notified <- true
	default:
		s.notified <- false
	}
}
