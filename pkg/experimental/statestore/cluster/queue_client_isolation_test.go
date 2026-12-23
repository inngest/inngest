package cluster

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestIdempotentFrozenWaitPreservesEarlierUnknownOutcome verifies B12: when an
// idempotent RPC observes ErrMutationOutcomeUnknown on an earlier attempt and a
// subsequent retry times out waiting on ErrPartFrozen / ErrPartFutureEpoch (via
// either frozen retry budget exhaustion or caller deadline), the returned error
// preserves ErrMutationOutcomeUnknown instead of hiding it behind ErrPartFrozen.
func TestIdempotentFrozenWaitPreservesEarlierUnknownOutcome(t *testing.T) {
	for _, frozenErr := range []error{ErrPartFrozen, ErrPartFutureEpoch} {
		for _, mode := range []string{"frozen_budget", "caller_deadline"} {
			t.Run(frozenErr.Error()+"/"+mode, func(t *testing.T) {
				var calls atomic.Int32
				mt := NewMemTransport(nil)
				mt.Register("live", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
					if id == MsgGetTableReq {
						b, err := EncodeGetTableResp(queueClientTestTable(1, "live"), "live", nil)
						return MsgGetTableResp, b, err
					}
					n := calls.Add(1)
					if n == 1 {
						b, err := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{
							Err: EncodeWireError(engine.ErrMutationOutcomeUnknown),
						})
						return MsgQueueExtendLease, b, err
					}
					b, err := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{
						Err: EncodeWireError(frozenErr),
					})
					return MsgQueueExtendLease, b, err
				})

				budget := 120 * time.Millisecond
				timeout := 5 * time.Second
				if mode == "caller_deadline" {
					budget = 5 * time.Second
					timeout = 120 * time.Millisecond
				}
				client, err := NewClient(ClientConfig{
					Transport:         mt,
					Seeds:             []string{"live"},
					RetryBackoff:      10 * time.Millisecond,
					FrozenRetryBudget: budget,
				})
				require.NoError(t, err)
				defer client.Close()
				client.table.Store(queueClientTestTable(1, "live"))

				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				_, err = client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
					LeaseToken: 1<<44 | 1,
				})
				require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
				require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)
				if mode == "frozen_budget" {
					require.ErrorIs(t, err, frozenErr)
				} else {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
				require.GreaterOrEqual(t, calls.Load(), int32(2))
			})
		}
	}

	t.Run("converges_to_success_after_unknown_and_frozen", func(t *testing.T) {
		var calls atomic.Int32
		mt := NewMemTransport(nil)
		mt.Register("live", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
			if id == MsgGetTableReq {
				b, err := EncodeGetTableResp(queueClientTestTable(1, "live"), "live", nil)
				return MsgGetTableResp, b, err
			}
			switch calls.Add(1) {
			case 1:
				b, err := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{
					Err: EncodeWireError(engine.ErrMutationOutcomeUnknown),
				})
				return MsgQueueExtendLease, b, err
			case 2:
				b, err := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{
					Err: EncodeWireError(ErrPartFrozen),
				})
				return MsgQueueExtendLease, b, err
			default:
				b, err := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{LeaseExpiresAtMS: 42})
				return MsgQueueExtendLease, b, err
			}
		})
		client, err := NewClient(ClientConfig{
			Transport:         mt,
			Seeds:             []string{"live"},
			RetryBackoff:      10 * time.Millisecond,
			FrozenRetryBudget: 2 * time.Second,
		})
		require.NoError(t, err)
		defer client.Close()
		client.table.Store(queueClientTestTable(1, "live"))

		exp, err := client.QueueExtendLease(t.Context(), stqueue.ExtendLeaseReq{LeaseToken: 1<<44 | 1})
		require.NoError(t, err)
		require.Equal(t, int64(42), exp)
	})

	t.Run("plain_frozen_timeout_does_not_claim_unknown", func(t *testing.T) {
		mt := NewMemTransport(nil)
		mt.Register("live", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
			if id == MsgGetTableReq {
				b, err := EncodeGetTableResp(queueClientTestTable(1, "live"), "live", nil)
				return MsgGetTableResp, b, err
			}
			b, err := EncodeQueueExtendLeaseResp(QueueExtendLeaseResp{
				Err: EncodeWireError(ErrPartFrozen),
			})
			return MsgQueueExtendLease, b, err
		})
		client, err := NewClient(ClientConfig{
			Transport:         mt,
			Seeds:             []string{"live"},
			RetryBackoff:      10 * time.Millisecond,
			FrozenRetryBudget: 80 * time.Millisecond,
		})
		require.NoError(t, err)
		defer client.Close()
		client.table.Store(queueClientTestTable(1, "live"))

		_, err = client.QueueExtendLease(t.Context(), stqueue.ExtendLeaseReq{LeaseToken: 1<<44 | 1})
		require.ErrorIs(t, err, ErrPartFrozen)
		require.NotErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		require.NotErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)
	})
}

// TestQueuePartitionMoveBackoff checks the jittered exponential pause between
// calls waiting on a partition move (ErrPartFrozen / ErrPartFutureEpoch).
func TestQueuePartitionMoveBackoff(t *testing.T) {
	for _, wait := range []error{ErrPartFrozen, ErrPartFutureEpoch} {
		t.Run(wait.Error(), func(t *testing.T) {
			var ended, pauses []time.Duration
			start := time.Now()
			mt := NewMemTransport(nil)
			mt.Register("live", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
				if id == MsgGetTableReq {
					b, err := EncodeGetTableResp(queueClientTestTable(1, "live"), "live", nil)
					return MsgGetTableResp, b, err
				}
				if n := len(ended); n > 0 {
					pauses = append(pauses, time.Since(start)-ended[n-1])
				}
				resp := QueueEnqueueResp{LSN: 7}
				if len(ended) < 7 {
					resp = QueueEnqueueResp{Err: EncodeWireError(wait)}
				}
				b, err := EncodeQueueEnqueueResp(resp)
				ended = append(ended, time.Since(start))
				return MsgQueueEnqueue, b, err
			})
			client, err := NewClient(ClientConfig{
				Transport: mt,
				Seeds:     []string{"live"},
			})
			require.NoError(t, err)
			defer client.Close()
			client.table.Store(queueClientTestTable(1, "live"))
			_, err = client.QueueEnqueue(t.Context(), stqueue.EnqueueReq{
				Pointer: makeTestPtr(1, 1),
				ItemID:  []byte("a"),
				Payload: []byte("p"),
			})
			require.NoError(t, err)
			require.Len(t, pauses, 7)
			for _, pause := range pauses[4:] {
				require.GreaterOrEqual(t, pause, 125*time.Millisecond)
			}
		})
	}
}

// TestQueuePartitionMoveRetryStormAndBoundedTableFetches verifies C3:
//  1. Jittered exponential backoff (capped at 250ms) dramatically reduces
//     frozen-partition retry QPS under high concurrency compared to 100ms
//     non-jittered retries.
//  2. The frozenRefreshCooldown coalescing window keeps GetTable RPCs strictly
//     bounded (<= ~1 per 50ms) instead of quadrupling table fetches as jitter
//     spreads callers across time.
//  3. Once the partition move completes and table version advances, all callers
//     converge to the new owner and succeed.
func TestQueuePartitionMoveRetryStormAndBoundedTableFetches(t *testing.T) {
	const (
		callers      = 400
		freezeWindow = 1200 * time.Millisecond
	)
	buildTable := func(version uint64, owner uint32) *Table {
		tbl := NewTable()
		tbl.Version = version
		tbl.Shards[1] = ShardRow{
			ShardID:  1,
			Kind:     ShardKindQueue,
			Primary:  "old",
			Replicas: []string{"old"},
			InSync:   []string{"old"},
			Term:     1,
			Epoch:    1,
		}
		tbl.Shards[2] = ShardRow{
			ShardID:  2,
			Kind:     ShardKindQueue,
			Primary:  "new",
			Replicas: []string{"new"},
			InSync:   []string{"new"},
			Term:     1,
			Epoch:    1,
		}
		tbl.QueueShardIDs = []uint32{1, 2}
		tbl.QueueSlots = NewEvenSlotTable([]uint32{owner})
		tbl.QueueSlotPartitions = NewEvenSlotTable([]uint32{1})
		tbl.Partitions = map[partition.PartitionID]PartitionRow{
			1: {
				PartitionID:    1,
				Kind:           ShardKindQueue,
				OwnerGroupID:   owner,
				OwnershipEpoch: partition.OwnershipEpoch(version),
				OwnerActivated: true,
			},
		}
		require.NoError(t, tbl.ValidatePartitionInvariants())
		return tbl
	}
	tblV1 := buildTable(1, 1)
	tblV2 := buildTable(2, 2)

	var (
		moved        atomic.Bool
		frozenCalls  atomic.Int64
		tableFetches atomic.Int64
		successCalls atomic.Int64
	)
	mt := NewMemTransport(nil)
	mt.Register("old", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			tableFetches.Add(1)
			tbl := tblV1
			if moved.Load() {
				tbl = tblV2
			}
			b, err := EncodeGetTableResp(tbl, "old", nil)
			return MsgGetTableResp, b, err
		}
		frozenCalls.Add(1)
		b, err := EncodeQueueEnqueueResp(QueueEnqueueResp{Err: EncodeWireError(ErrPartFrozen)})
		return MsgQueueEnqueue, b, err
	})
	mt.Register("new", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			tableFetches.Add(1)
			b, err := EncodeGetTableResp(tblV2, "new", nil)
			return MsgGetTableResp, b, err
		}
		successCalls.Add(1)
		b, err := EncodeQueueEnqueueResp(QueueEnqueueResp{LSN: 11})
		return MsgQueueEnqueue, b, err
	})

	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"old"},
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(tblV1)

	var wg sync.WaitGroup
	errs := make([]error, callers)
	start := time.Now()
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, errs[idx] = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: makeTestPtr(1, 1),
				ItemID:  []byte("item"),
				Payload: []byte("payload"),
			})
		}(i)
	}

	time.Sleep(freezeWindow)
	moved.Store(true)
	wg.Wait()
	elapsed := time.Since(start)
	t.Logf("elapsed=%v tableVer=%d frozenCalls=%d tableFetches=%d successCalls=%d",
		elapsed, client.Table().Version, frozenCalls.Load(), tableFetches.Load(), successCalls.Load())

	for i, callErr := range errs {
		require.NoError(t, callErr, "caller %d failed", i)
	}
	require.Equal(t, int64(callers), successCalls.Load())

	// With old 100ms cap, 400 callers over 1.2s made >= 400*12 = 4,800 frozen
	// calls (10+/s/caller). With jittered exponential backoff up to 250ms,
	// each caller averages ~187.5ms at steady state (~7-9 calls over 1.2s).
	maxExpectedFrozen := int64(float64(callers) * (elapsed.Seconds()/0.125 + 3))
	require.Less(t, frozenCalls.Load(), maxExpectedFrozen,
		"frozen retry calls (%d) exceeded jittered 250ms backoff bound (%d)", frozenCalls.Load(), maxExpectedFrozen)

	// Without frozenRefreshCooldown, 400 jittered callers over 1.2s triggered
	// thousands of GetTable RPCs. With a 50ms cooldown, GetTable count is
	// bounded to ~1 per 50ms (+ small slack for scheduling/final convergence).
	maxExpectedFetches := int64(elapsed/frozenRefreshCooldown) + 10
	require.LessOrEqual(t, tableFetches.Load(), maxExpectedFetches,
		"GetTable RPCs (%d) exceeded cooldown bound (%d)", tableFetches.Load(), maxExpectedFetches)
}

// TestRefreshAfterFrozenCooldownExact verifies deterministically with SimClock
// that refreshAfterFrozen skips redundant fetches within frozenRefreshCooldown,
// fetches once the cooldown elapses, and immediately returns when the cached
// table version has already advanced.
func TestRefreshAfterFrozenCooldownExact(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	var fetches atomic.Int32
	var servedVer atomic.Uint64
	servedVer.Store(1)

	mt := NewMemTransport(clk)
	mt.Register("seed", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		require.Equal(t, uint8(MsgGetTableReq), id)
		fetches.Add(1)
		b, err := EncodeGetTableResp(queueClientTestTable(servedVer.Load(), "seed"), "seed", nil)
		return MsgGetTableResp, b, err
	})
	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"seed"},
		Clock:     clk,
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(queueClientTestTable(1, "seed"))

	// First call: never fetched yet -> performs 1 GetTable RPC (even at MonoNow == 0).
	tbl, err := client.refreshAfterFrozen(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)
	require.Equal(t, int32(1), fetches.Load())

	// Within cooldown (< 50ms): skips GetTable RPC.
	clk.Advance(frozenRefreshCooldown - time.Millisecond)
	tbl, err = client.refreshAfterFrozen(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), tbl.Version)
	require.Equal(t, int32(1), fetches.Load())

	// At/past cooldown (>= 50ms): fetches again and picks up version 2.
	servedVer.Store(2)
	clk.Advance(time.Millisecond)
	tbl, err = client.refreshAfterFrozen(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(2), tbl.Version)
	require.Equal(t, int32(2), fetches.Load())

	// Caller still passing old version 1 sees cached version 2 immediately with 0 fetches.
	tbl, err = client.refreshAfterFrozen(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(2), tbl.Version)
	require.Equal(t, int32(2), fetches.Load())
}

// TestQueueClaimWorkPreservesUnknownOutcomeOnCallerDeadline verifies P2-3:
// when QueueClaimWork observes ErrMutationOutcomeUnknown on an earlier attempt
// and a subsequent retry hits caller deadline, QueueClaimWork returns the
// wrapped error preserving both ErrMutationOutcomeUnknown and context.DeadlineExceeded
// rather than discarding it for bare ctx.Err().
func TestQueueClaimWorkPreservesUnknownOutcomeOnCallerDeadline(t *testing.T) {
	var calls atomic.Int32
	mt := NewMemTransport(nil)
	mt.Register("live", func(ctx context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			b, err := EncodeGetTableResp(queueClientTestTable(1, "live"), "live", nil)
			return MsgGetTableResp, b, err
		}
		if calls.Add(1) == 1 {
			b, err := EncodeQueueClaimWorkResp(QueueClaimWorkResp{
				Err: EncodeWireError(engine.ErrMutationOutcomeUnknown),
			})
			return MsgQueueClaimWork, b, err
		}
		// Block until caller deadline expires on the retry.
		<-ctx.Done()
		return 0, nil, ctx.Err()
	})

	client, err := NewClient(ClientConfig{
		Transport:    mt,
		Seeds:        []string{"live"},
		RetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(queueClientTestTable(1, "live"))

	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	_, err = client.QueueClaimWork(ctx, 1, stqueue.ClaimWorkReq{
		ClientID:   "w1",
		MaxItems:   1,
		LeaseTTLMS: 5000,
	})
	require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.GreaterOrEqual(t, calls.Load(), int32(2))
}
