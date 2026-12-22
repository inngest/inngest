package cluster

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/stretchr/testify/require"
)

func queueClientTestTable(version uint64, primary string) *Table {
	tbl := NewTable()
	tbl.Version = version
	tbl.Shards[1] = ShardRow{
		ShardID:  1,
		Kind:     ShardKindQueue,
		Primary:  primary,
		Replicas: []string{primary},
		InSync:   []string{primary},
		Term:     version,
		Epoch:    version,
	}
	tbl.QueueShardIDs = []uint32{1}
	tbl.QueueSlots = NewEvenSlotTable(tbl.QueueShardIDs)
	return tbl
}

// TestQueueEnqueueUnknownOutcomeRefreshesTable sends enqueues to a dead
// primary.  the first one has an unknown outcome and is not sent again.  the
// next one must go to the new primary.
func TestQueueEnqueueUnknownOutcomeRefreshesTable(t *testing.T) {
	enqueueReply := func(resp QueueEnqueueResp) (uint8, []byte, error) {
		b, err := EncodeQueueEnqueueResp(resp)
		return MsgQueueEnqueue, b, err
	}
	for _, tc := range []struct {
		name string
		dead Handler
	}{
		{"caller_deadline", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
			<-ctx.Done()
			return 0, nil, ctx.Err()
		}},
		{"connection_lost", func(context.Context, uint8, []byte) (uint8, []byte, error) {
			return 0, nil, errors.New("connection reset")
		}},
		{"unknown_reply", func(context.Context, uint8, []byte) (uint8, []byte, error) {
			return enqueueReply(QueueEnqueueResp{Err: EncodeWireError(engine.ErrMutationOutcomeUnknown)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deadCalls, liveCalls atomic.Int64
			mt := NewMemTransport(nil)
			mt.Register("dead", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
				deadCalls.Add(1)
				return tc.dead(ctx, id, payload)
			})
			mt.Register("live", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
				if id == MsgGetTableReq {
					b, err := EncodeGetTableResp(queueClientTestTable(2, "live"), "live", nil)
					return MsgGetTableResp, b, err
				}
				liveCalls.Add(1)
				return enqueueReply(QueueEnqueueResp{LSN: 7})
			})
			client, err := NewClient(ClientConfig{
				Transport: mt,
				Seeds:     []string{"live"},
			})
			require.NoError(t, err)
			defer client.Close()
			client.table.Store(queueClientTestTable(1, "dead"))

			enqueue := func(id string, timeout time.Duration) error {
				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				_, err := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
					Pointer: makeTestPtr(1, 1),
					ItemID:  []byte(id),
					Payload: []byte("p"),
				})
				return err
			}
			timeout := 10 * time.Second
			if tc.name == "caller_deadline" {
				timeout = 50 * time.Millisecond
			}
			require.ErrorIs(t, enqueue("a", timeout), stqueue.ErrMutationOutcomeUnknown)
			require.Equal(t, int64(1), deadCalls.Load())
			require.Zero(t, liveCalls.Load(), "an enqueue with an unknown outcome must not be sent again")
			require.Eventually(t, func() bool { return client.Table().Version == 2 }, 5*time.Second, time.Millisecond)
			require.NoError(t, enqueue("b", 10*time.Second))
			require.Equal(t, int64(1), deadCalls.Load())
			require.Equal(t, int64(1), liveCalls.Load())
		})
	}
}

// TestQueueEnqueueUnknownOutcomeDoesNotWaitForRefresh loses an enqueue while
// the table server does not answer, and verifies that Client.Close cancels the
// background refresh promptly instead of leaking or waiting unknownRefreshTimeout.
func TestQueueEnqueueUnknownOutcomeDoesNotWaitForRefresh(t *testing.T) {
	refreshing := make(chan struct{}, 1)
	refreshCanceled := make(chan struct{}, 1)
	mt := NewMemTransport(nil)
	mt.Register("dead", func(context.Context, uint8, []byte) (uint8, []byte, error) {
		return 0, nil, errors.New("connection reset")
	})
	mt.Register("hung", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		select {
		case refreshing <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case refreshCanceled <- struct{}{}:
		default:
		}
		return 0, nil, ctx.Err()
	})
	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"hung"},
	})
	require.NoError(t, err)
	client.table.Store(queueClientTestTable(1, "dead"))

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: makeTestPtr(1, 1),
		ItemID:  []byte("a"),
		Payload: []byte("p"),
	})
	require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)
	require.NoError(t, ctx.Err(), "the enqueue waited for the refresh")
	select {
	case <-refreshing:
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not refresh the table")
	}

	closeStart := time.Now()
	require.NoError(t, client.Close())
	require.Less(t, time.Since(closeStart), 2*time.Second, "Close must cancel hung background refresh promptly")
	select {
	case <-refreshCanceled:
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel the in-flight background table refresh")
	}
}

// TestQueueShortCallsLeaveHungPrimary sends idempotent calls with a deadline
// that is shorter than one attempt.
func TestQueueShortCallsLeaveHungPrimary(t *testing.T) {
	mt := NewMemTransport(nil)
	mt.Register("hung", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		<-ctx.Done()
		return 0, nil, ctx.Err()
	})
	mt.Register("live", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			b, err := EncodeGetTableResp(queueClientTestTable(2, "live"), "live", nil)
			return MsgGetTableResp, b, err
		}
		b, err := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{LeaseExpiresAtMS: 7})
		return MsgQueueExtendLease, b, err
	})
	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"live"},
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(queueClientTestTable(1, "hung"))

	extend := func(timeout time.Duration) (int64, error) {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		return client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{LeaseToken: 1<<44 | 1})
	}
	_, err = extend(50 * time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Eventually(t, func() bool { return client.Table().Version == 2 }, 5*time.Second, time.Millisecond)
	expires, err := extend(10 * time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(7), expires)
}

// TestQueueShortCallConnErrRefreshTimeoutLeavesDeadPrimary verifies that when
// a short-deadline idempotent call gets a connection error from a dead primary
// and its synchronous refresh times out on a hung first seed, the client kicks
// off a background refresh so subsequent short calls discover the new primary.
func TestQueueShortCallConnErrRefreshTimeoutLeavesDeadPrimary(t *testing.T) {
	mt := NewMemTransport(nil)
	mt.Register("dead", func(context.Context, uint8, []byte) (uint8, []byte, error) {
		return 0, nil, errors.New("connection reset")
	})
	mt.Register("hung-seed", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
		<-ctx.Done()
		return 0, nil, ctx.Err()
	})
	mt.Register("live", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			b, err := EncodeGetTableResp(queueClientTestTable(2, "live"), "live", nil)
			return MsgGetTableResp, b, err
		}
		b, err := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{LeaseExpiresAtMS: 9})
		return MsgQueueExtendLease, b, err
	})
	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"hung-seed", "live"},
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(queueClientTestTable(1, "dead"))

	extend := func(timeout time.Duration) (int64, error) {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		return client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{LeaseToken: 1<<44 | 1})
	}
	_, err = extend(50 * time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	// Background refresh times out hung-seed at defaultRefreshCandidateTimeout (2s)
	// and falls over to live within unknownRefreshTimeout (5s).
	require.Eventually(t, func() bool { return client.Table().Version == 2 }, 5*time.Second, 10*time.Millisecond)
	expires, err := extend(5 * time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(9), expires)
}

// TestRefreshAfterUnknownLoopsForNewerVersionInFlight verifies P2-4:
// when a background refresh for v5 is in flight (returning v6) and a newer
// unknown-outcome failure arrives at v6 before the worker finishes, the worker
// tracks unknownRefreshWantedVersion and loops to fetch v7 rather than dropping
// the v6 refresh request.
func TestRefreshAfterUnknownLoopsForNewerVersionInFlight(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var fetches atomic.Int32

	mt := NewMemTransport(nil)
	mt.Register("seed", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		require.Equal(t, uint8(MsgGetTableReq), id)
		n := fetches.Add(1)
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
			b, err := EncodeGetTableResp(queueClientTestTable(6, "p6"), "seed", nil)
			return MsgGetTableResp, b, err
		}
		b, err := EncodeGetTableResp(queueClientTestTable(7, "p7"), "seed", nil)
		return MsgGetTableResp, b, err
	})

	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"seed"},
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(queueClientTestTable(5, "p5"))

	// Trigger background refresh for v5 and wait until the first GetTable RPC is in flight.
	client.refreshAfterUnknown(5)
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for v5 background refresh to start")
	}

	// While the v5 refresh is still in flight, a newer failure arrives at v6!
	client.refreshAfterUnknown(6)

	// Release the v5 refresh (which returns v6); the worker must loop and fetch v7!
	close(releaseFirst)

	require.Eventually(t, func() bool {
		tbl := client.Table()
		return tbl != nil && tbl.Version == 7
	}, 5*time.Second, 5*time.Millisecond, "worker must loop and advance table past v6 to v7")
	require.Equal(t, int32(2), fetches.Load())
}
