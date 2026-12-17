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
	"github.com/stretchr/testify/require"
)

// an early capacity release waits for ProcessItem's final queue mutation
// before it notifies the shard.  a failed requeue must not wait on that
// release in turn, or ProcessItem never returns and the worker is lost.
func TestProcessItemEarlyReleaseThenRequeueErrorReturns(t *testing.T) {
	ctx := context.Background()
	requeueFailed := errors.New("requeue failed")
	shard := &requeueErrorShard{
		mockShardForIterator: &mockShardForIterator{name: "test"},
		requeueErr:           requeueFailed,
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
			require.NoError(t, info.CapacityLease.Release())
			// the release is under way once the manager sees it.
			select {
			case <-releases:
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
}
