package cluster_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

const (
	timeoutEvictAckTimeout = 100 * time.Millisecond
	// timeoutEvictWindow is the TimeoutEvictAfter default for an AckTimeout
	// of 100ms.  the harness leaves TimeoutEvictAfter unset.
	timeoutEvictWindow = 300 * time.Millisecond
)

type timeoutEvictHarness struct {
	clk  *sim.SimClock
	rep  *cluster.Replicator
	recs []wal.Record
	// hangRecords is the number of record batches the follower does not
	// answer.  each one fails with an AckTimeout.
	hangRecords atomic.Int32
	// hangAll makes the follower answer no RPC.
	hangAll   atomic.Bool
	hungCalls atomic.Int32
	hardCalls atomic.Int32
	hardAt    atomic.Int64
}

func newTimeoutEvictHarness(t *testing.T, inSync, expanding []string) *timeoutEvictHarness {
	t.Helper()
	h := &timeoutEvictHarness{
		clk: sim.NewSimClock(time.Unix(1_767_200_000, 0)),
	}
	mt := cluster.NewMemTransport(h.clk)
	var durable atomic.Uint64
	mt.Register("n2:9000", func(ctx context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		batch, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if h.hangAll.Load() || (len(batch.Records) > 0 && h.hangRecords.Add(-1) >= 0) {
			h.hungCalls.Add(1)
			<-ctx.Done()
			return 0, nil, ctx.Err()
		}
		if n := len(batch.Records); n > 0 {
			durable.Store(batch.Records[n-1].LSN)
		}
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID:    batch.ShardID,
			Epoch:      batch.Epoch,
			Term:       batch.Term,
			OK:         true,
			LastTerm:   batch.Term,
			DurableLSN: durable.Load(),
			AppliedLSN: durable.Load(),
		}), nil
	})

	var prevHash uint64
	for lsn := uint64(1); lsn <= 2; lsn++ {
		payload := []byte("timeout-evict")
		prevHash = wal.NextPrefixHash(prevHash, 1, lsn, wal.RecSaveStep, payload)
		h.recs = append(h.recs, wal.Record{
			Type:       wal.RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        lsn,
			PrefixHash: prevHash,
			Payload:    payload,
		})
	}

	h.rep = cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:     1,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      inSync,
		Expanding:   expanding,
		Clock:       h.clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        cluster.NewTail(0, 0),
		AckTimeout:  timeoutEvictAckTimeout,
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnSlowFollower: func(peerID string, isHardTimeout bool, _ uint64) {
			if peerID != "n2" || !isHardTimeout {
				return
			}
			if h.hardCalls.Add(1) == 1 {
				h.hardAt.Store(int64(h.clk.MonoNow()))
			}
		},
	})
	t.Cleanup(h.rep.Stop)

	require.NoError(t, h.rep.Replicate(context.Background(), h.recs[0]))
	require.Equal(t, uint64(1), h.rep.CommittedLSN())

	// the shard is idle for longer than the eviction window before the next
	// write.  the window starts when the next write is sent.
	for range 100 {
		h.clk.Advance(100 * time.Millisecond)
		time.Sleep(100 * time.Microsecond)
	}
	return h
}

// a follower in the commit quorum that misses AckTimeout on one batch and
// then acks stays in the quorum.  a follower that acks nothing for
// TimeoutEvictAfter is evicted, and writes wait no longer than that window
// plus one retry.
func TestReplicatorTimeoutEvictsOnlyAfterNoAckProgress(t *testing.T) {
	for _, member := range []struct {
		name      string
		inSync    []string
		expanding []string
	}{
		{
			name:   "in_sync",
			inSync: []string{"n1", "n2"},
		},
		{
			name:      "expanding",
			inSync:    []string{"n1"},
			expanding: []string{"n2"},
		},
	} {
		t.Run(member.name+"/one_timeout_then_ack", func(t *testing.T) {
			h := newTimeoutEvictHarness(t, member.inSync, member.expanding)
			h.hangRecords.Store(1)

			wctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- h.rep.Replicate(wctx, h.recs[1])
			}()
			waitUntilSim(t, h.clk, 10*time.Second, "the write commits after one timeout", func() bool {
				if h.rep.CommittedLSN() >= 2 {
					return true
				}
				h.clk.Advance(5 * time.Millisecond)
				return false
			})
			require.NoError(t, <-done)
			require.Equal(t, int32(1), h.hungCalls.Load(), "the follower must miss AckTimeout on exactly one batch")
			require.Zero(t, h.hardCalls.Load(), "one timeout followed by an ack must not evict the follower")
		})

		t.Run(member.name+"/no_ack_for_window", func(t *testing.T) {
			h := newTimeoutEvictHarness(t, member.inSync, member.expanding)
			h.hangAll.Store(true)
			start := h.clk.MonoNow()

			wctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = h.rep.Replicate(wctx, h.recs[1])
			}()
			waitUntilSim(t, h.clk, 10*time.Second, "the silent follower is evicted", func() bool {
				if h.hardCalls.Load() > 0 {
					return true
				}
				h.clk.Advance(5 * time.Millisecond)
				return false
			})
			elapsed := time.Duration(h.hardAt.Load()) - start
			require.GreaterOrEqual(t, elapsed, timeoutEvictWindow, "the follower was evicted before TimeoutEvictAfter")
			require.Less(t, elapsed, timeoutEvictWindow+3*timeoutEvictAckTimeout, "eviction took longer than TimeoutEvictAfter plus one retry")
			require.GreaterOrEqual(t, h.hungCalls.Load(), int32(2), "the first timeout must not evict the follower")
			require.Equal(t, uint64(1), h.rep.CommittedLSN(), "the write must not commit without the follower")

			cancel()
			h.rep.Stop()
			<-done
		})
	}
}

// a follower whose data batches time out but whose commit heartbeats get an
// ack is still evicted TimeoutEvictAfter after the first failed send.  a
// heartbeat ack without new records does not start a new window.
func TestReplicatorTimeoutEvictIgnoresHeartbeatAckWithoutProgress(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	mt := cluster.NewMemTransport(clk)

	// the primary sends the follower its commit point only after confirmed is
	// set.  after a data timeout it then sends a commit heartbeat before the
	// next data batch.
	var confirmed atomic.Bool
	var hangRecords atomic.Bool
	var durable atomic.Uint64
	var hungCalls atomic.Int32
	var heartbeatAcks atomic.Int32
	mt.Register("n2:9000", func(ctx context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		batch, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if len(batch.Records) > 0 && hangRecords.Load() {
			hungCalls.Add(1)
			<-ctx.Done()
			return 0, nil, ctx.Err()
		}
		if n := len(batch.Records); n > 0 {
			durable.Store(batch.Records[n-1].LSN)
		} else if hangRecords.Load() {
			heartbeatAcks.Add(1)
		}
		// AppliedLSN stays 0, so the primary wants to send the commit point.
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID:    batch.ShardID,
			Epoch:      batch.Epoch,
			Term:       batch.Term,
			OK:         true,
			LastTerm:   batch.Term,
			DurableLSN: durable.Load(),
		}), nil
	})

	var recs []wal.Record
	var prevHash uint64
	for lsn := uint64(1); lsn <= 2; lsn++ {
		payload := []byte("timeout-evict-heartbeat")
		prevHash = wal.NextPrefixHash(prevHash, 1, lsn, wal.RecSaveStep, payload)
		recs = append(recs, wal.Record{
			Type:       wal.RecSaveStep,
			ShardID:    1,
			Term:       1,
			LSN:        lsn,
			PrefixHash: prevHash,
			Payload:    payload,
		})
	}

	var hardCalls atomic.Int32
	var hardAt atomic.Int64
	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:       1,
		NodeID:        "n1",
		Epoch:         1,
		Term:          1,
		Replicas:      []string{"n1", "n2"},
		InSync:        []string{"n1", "n2"},
		Clock:         clk,
		Transport:     mt.Client("n1:9000"),
		Tail:          cluster.NewTail(0, 0),
		AckTimeout:    timeoutEvictAckTimeout,
		TermConfirmed: confirmed.Load,
		ResolveAddr:   func(id string) string { return id + ":9000" },
		OnSlowFollower: func(peerID string, isHardTimeout bool, _ uint64) {
			if peerID != "n2" || !isHardTimeout {
				return
			}
			if hardCalls.Add(1) == 1 {
				hardAt.Store(int64(clk.MonoNow()))
			}
		},
	})
	t.Cleanup(rep.Stop)

	require.NoError(t, rep.Replicate(context.Background(), recs[0]))
	require.Equal(t, uint64(1), rep.CommittedLSN())

	hangRecords.Store(true)
	start := clk.MonoNow()
	wctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = rep.Replicate(wctx, recs[1])
	}()
	waitUntilSim(t, clk, 10*time.Second, "the first data batch is sent", func() bool {
		if hungCalls.Load() > 0 {
			return true
		}
		clk.Advance(time.Millisecond)
		return false
	})
	confirmed.Store(true)

	waitUntilSim(t, clk, 10*time.Second, "the follower is evicted", func() bool {
		if hardCalls.Load() > 0 {
			return true
		}
		clk.Advance(5 * time.Millisecond)
		return false
	})
	require.GreaterOrEqual(t, heartbeatAcks.Load(), int32(1), "a commit heartbeat must get an ack between data timeouts")
	require.GreaterOrEqual(t, hungCalls.Load(), int32(2), "the first timeout must not evict the follower")
	elapsed := time.Duration(hardAt.Load()) - start
	require.GreaterOrEqual(t, elapsed, timeoutEvictWindow, "the follower was evicted before TimeoutEvictAfter")
	require.Less(t, elapsed, timeoutEvictWindow+timeoutEvictAckTimeout, "a heartbeat ack without new records started a new window")
	require.Equal(t, uint64(1), rep.CommittedLSN(), "the write must not commit without the follower")

	cancel()
	rep.Stop()
	<-done
}
