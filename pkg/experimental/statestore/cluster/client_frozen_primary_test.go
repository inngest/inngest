package cluster

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// TestQueueAckFrozenPrimaryBoundedTimeoutNoFailover verifies that non-idempotent
// QueueAckLease and QueueAckLeaseBatch RPCs with an unbounded caller context do
// not hang indefinitely when the target primary freezes without failover:
//   - the attempt aborts at NonIdempotentAttemptTimeout with
//     ErrMutationOutcomeUnknown wrapping context.DeadlineExceeded,
//   - the non-idempotent mutation is never auto-retried after sending bytes,
//   - background table refresh runs so subsequent acks move to the new primary.
func TestQueueAckFrozenPrimaryBoundedTimeoutNoFailover(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(ctx context.Context, c *Client, tok uint64, jobID string) error
	}{
		{
			name: "QueueAckLease",
			call: func(ctx context.Context, c *Client, tok uint64, jobID string) error {
				return c.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash: stqueue.HashItemID([]byte(jobID)),
					LeaseToken: tok,
				})
			},
		},
		{
			name: "QueueAckLeaseBatch",
			call: func(ctx context.Context, c *Client, tok uint64, jobID string) error {
				resp, err := c.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
					Items: []stqueue.AckLeaseReq{
						{ItemIDHash: stqueue.HashItemID([]byte(jobID + "-1")), LeaseToken: tok},
						{ItemIDHash: stqueue.HashItemID([]byte(jobID + "-2")), LeaseToken: tok + 1},
					},
				})
				if err != nil {
					return err
				}
				for _, r := range resp.Results {
					if r.Err != nil {
						return r.Err
					}
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				frozenCalls   atomic.Int32
				liveCalls     atomic.Int32
				getTableCalls atomic.Int32
				servedVer     atomic.Uint64
			)
			servedVer.Store(1)

			mt := NewMemTransport(nil)
			mt.Register("frozen", func(ctx context.Context, _ uint8, _ []byte) (uint8, []byte, error) {
				frozenCalls.Add(1)
				<-ctx.Done()
				return 0, nil, ctx.Err()
			})
			mt.Register("live", func(_ context.Context, id uint8, payload []byte) (uint8, []byte, error) {
				if id == MsgGetTableReq {
					getTableCalls.Add(1)
					ver := servedVer.Load()
					primary := "frozen"
					if ver >= 2 {
						primary = "live"
					}
					b, err := EncodeGetTableResp(queueClientTestTable(ver, primary), "live", nil)
					return MsgGetTableResp, b, err
				}
				liveCalls.Add(1)
				switch id {
				case MsgQueueAckLease:
					b, err := EncodeQueueAckLeaseResp(QueueAckLeaseResp{})
					return MsgQueueAckLease, b, err
				case MsgQueueAckLeaseBatch:
					req, decErr := DecodeQueueAckLeaseBatchReq(payload)
					if decErr != nil {
						return 0, nil, decErr
					}
					b, err := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{
						Results: make([]QueueAckLeaseBatchItemResp, len(req.Req.Items)),
					})
					return MsgQueueAckLeaseBatch, b, err
				default:
					return 0, nil, errors.New("unexpected rpc")
				}
			})

			client, err := NewClient(ClientConfig{
				Transport:                   mt,
				Seeds:                       []string{"live"},
				MaxRetries:                  5,
				RetryBackoff:                10 * time.Millisecond,
				NonIdempotentAttemptTimeout: 200 * time.Millisecond,
			})
			require.NoError(t, err)
			defer client.Close()
			client.table.Store(queueClientTestTable(1, "frozen"))

			tok := stqueue.LeaseTokenPrefixForShard(1) | 1
			// Deliberately pass context.Background() (no caller deadline) so only
			// ClientConfig.NonIdempotentAttemptTimeout bounds the hung primary.
			start := time.Now()
			err = tc.call(context.Background(), client, tok, "job-frozen")
			elapsed := time.Since(start)

			require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)
			require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, context.Canceled)
			require.Less(t, elapsed, 2*time.Second, "frozen primary must abort promptly at NonIdempotentAttemptTimeout (got %v)", elapsed)
			require.Equal(t, int32(1), frozenCalls.Load(), "non-idempotent ack must never auto-retry post-send timeout")
			require.Zero(t, liveCalls.Load())
			require.Eventually(t, func() bool {
				return getTableCalls.Load() >= 1
			}, 2*time.Second, 5*time.Millisecond, "timeout must trigger background table refresh")

			// Now simulate failover completing on the seed and verify a subsequent
			// refresh + ack routes cleanly to the new primary.
			servedVer.Store(2)
			client.refreshAfterUnknown(1)
			require.Eventually(t, func() bool {
				tbl := client.Table()
				return tbl != nil && tbl.Version == 2
			}, 3*time.Second, 5*time.Millisecond)

			require.NoError(t, tc.call(context.Background(), client, tok+10, "job-live"))
			require.Equal(t, int32(1), frozenCalls.Load())
			require.Equal(t, int32(1), liveCalls.Load())
		})
	}
}

// TestQueueAckFrozenPrimaryUnblocksOnFailover uses real TCP sockets to simulate
// a blackholed/SIGSTOPped primary (open socket, no reply) while the caller
// passes context.Background() and the client uses its default 10s
// NonIdempotentAttemptTimeout. Once failover elects a new primary, the slow-call
// failover watcher must abort the hung attempt promptly (< 3s, well under 10s),
// preserve ErrMutationOutcomeUnknown (zero non-idempotent auto-retry), refresh
// routing, and allow subsequent acks to succeed on the new primary.
func TestQueueAckFrozenPrimaryUnblocksOnFailover(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(ctx context.Context, c *Client, sid uint32, seq uint64, jobID string) error
	}{
		{
			name: "QueueAckLease",
			call: func(ctx context.Context, c *Client, sid uint32, seq uint64, jobID string) error {
				return c.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash: stqueue.HashItemID([]byte(jobID)),
					LeaseToken: stqueue.LeaseTokenPrefixForShard(sid) | seq,
				})
			},
		},
		{
			name: "QueueAckLeaseBatch",
			call: func(ctx context.Context, c *Client, sid uint32, seq uint64, jobID string) error {
				resp, err := c.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
					Items: []stqueue.AckLeaseReq{
						{ItemIDHash: stqueue.HashItemID([]byte(jobID + "-1")), LeaseToken: stqueue.LeaseTokenPrefixForShard(sid) | seq},
						{ItemIDHash: stqueue.HashItemID([]byte(jobID + "-2")), LeaseToken: stqueue.LeaseTokenPrefixForShard(sid) | (seq + 1)},
					},
				})
				if err != nil {
					return err
				}
				for _, r := range resp.Results {
					if r.Err != nil {
						return r.Err
					}
				}
				return nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sys.NewRealClock()

			blackholeUnblock := make(chan struct{})
			blackholeHit := make(chan struct{}, 1)
			var (
				blackholeCalls atomic.Int32
				liveCalls      atomic.Int32
			)

			blackholeTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
			t.Cleanup(func() {
				close(blackholeUnblock)
				_ = blackholeTr.Close()
			})
			liveTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
			t.Cleanup(func() { _ = liveTr.Close() })

			bhAddr, err := blackholeTr.Listen("127.0.0.1:0", func(_ context.Context, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID == MsgQueueAckLease || msgID == MsgQueueAckLeaseBatch {
					blackholeCalls.Add(1)
					select {
					case blackholeHit <- struct{}{}:
					default:
					}
					<-blackholeUnblock
					return msgID, nil, context.Canceled
				}
				return msgID, nil, ErrPeerUnavailable
			})
			require.NoError(t, err)

			liveAddr, err := liveTr.Listen("127.0.0.1:0", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				switch msgID {
				case MsgQueueAckLease:
					liveCalls.Add(1)
					b, encErr := EncodeQueueAckLeaseResp(QueueAckLeaseResp{})
					return MsgQueueAckLease, b, encErr
				case MsgQueueAckLeaseBatch:
					liveCalls.Add(1)
					req, decErr := DecodeQueueAckLeaseBatchReq(payload)
					if decErr != nil {
						return msgID, nil, decErr
					}
					b, encErr := EncodeQueueAckLeaseBatchResp(QueueAckLeaseBatchResp{
						Results: make([]QueueAckLeaseBatchItemResp, len(req.Req.Items)),
					})
					return MsgQueueAckLeaseBatch, b, encErr
				default:
					return msgID, nil, ErrPeerUnavailable
				}
			})
			require.NoError(t, err)

			coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
				Clock:      clk,
				LeaderID:   "n2",
				LeaderAddr: liveAddr,
			})
			t.Cleanup(func() { _ = coord.Close() })

			initTbl, err := coord.Propose(ctx, Command{
				Type: CmdInit,
				Nodes: []NodeRow{
					{ID: "n1", Addr: bhAddr, AZ: "az-a", BootID: "n1-1", Voter: true},
					{ID: "n2", Addr: liveAddr, AZ: "az-b", BootID: "n2-1", Voter: true},
				},
				RF:             2,
				NumQueueShards: 1,
			})
			require.NoError(t, err)
			sid := initTbl.QueueShardIDs[0]
			sr, ok := initTbl.Shard(sid)
			require.True(t, ok)
			if sr.Primary != "n1" {
				_, err = coord.Propose(ctx, Command{
					Type:          CmdElectPrimary,
					ShardID:       sid,
					ExpectedEpoch: sr.Epoch,
					NodeID:        "n1",
					Force:         true,
				})
				require.NoError(t, err)
			}

			// Elect n2 as soon as the blackholed primary receives the ack request.
			go func() {
				<-blackholeHit
				cur, exists := coord.Table().Shard(sid)
				if !exists {
					return
				}
				_, _ = coord.Propose(context.Background(), Command{
					Type:          CmdElectPrimary,
					ShardID:       sid,
					ExpectedEpoch: cur.Epoch,
					NodeID:        "n2",
					Force:         true,
				})
			}()

			clientTr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
			t.Cleanup(func() { _ = clientTr.Close() })
			c, err := NewClient(ClientConfig{
				Transport:    clientTr,
				Coordinator:  coord,
				Clock:        clk,
				MaxRetries:   5,
				RetryBackoff: 10 * time.Millisecond,
				// Keep default 10s NonIdempotentAttemptTimeout and BackgroundWatch=false
				// to prove failover unblocks the hung ack well before the 10s timeout.
			})
			require.NoError(t, err)
			defer c.Close()

			start := time.Now()
			ackErr := tc.call(context.Background(), c, sid, 1, "ack-failover")
			elapsed := time.Since(start)

			require.ErrorIs(t, ackErr, stqueue.ErrMutationOutcomeUnknown)
			require.ErrorIs(t, ackErr, engine.ErrMutationOutcomeUnknown)
			require.ErrorIs(t, ackErr, ErrNotPrimary)
			require.NotErrorIs(t, ackErr, context.Canceled, "failover abort must not masquerade as caller context.Canceled")
			require.Less(t, elapsed, 3*time.Second, "failover must unblock hung ack well before 10s attempt timeout (got %v)", elapsed)
			require.Equal(t, int32(1), blackholeCalls.Load(), "in-flight ack must hit frozen primary exactly once")
			require.Zero(t, liveCalls.Load(), "non-idempotent ack with unknown outcome must never auto-retry on new primary")

			// Routing table must already point at n2 so the next ack succeeds immediately.
			srAfter, ok := c.Table().Shard(sid)
			require.True(t, ok)
			require.Equal(t, "n2", srAfter.Primary)

			require.NoError(t, tc.call(context.Background(), c, sid, 10, "ack-after-failover"))
			require.Equal(t, int32(1), liveCalls.Load())
		})
	}
}

// TestQueueAckSlowHealthyPrimaryNotCanceledByISRChange verifies that an ISR /
// Epoch table update that preserves the shard's Primary and Term does NOT
// prematurely abort a slow but healthy in-flight non-idempotent ack.
func TestQueueAckSlowHealthyPrimaryNotCanceledByISRChange(t *testing.T) {
	tblV1 := queueClientTestTable(1, "p1")
	tblV2 := queueClientTestTable(1, "p1")
	tblV2.Version = 2
	sr := tblV2.Shards[1]
	sr.Epoch = 2
	sr.Term = 1 // Same primary and same term, only Epoch/ISR changed.
	tblV2.Shards[1] = sr

	mt := NewMemTransport(nil)
	mt.Register("p1", func(ctx context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			b, err := EncodeGetTableResp(tblV2, "p1", nil)
			return MsgGetTableResp, b, err
		}
		// Stay in-flight past defaultSlowCallFailoverGrace (500ms) so the
		// slow-call watcher executes, refreshes to tblV2, and sees Primary/Term
		// unchanged.
		select {
		case <-time.After(700 * time.Millisecond):
			b, err := EncodeQueueAckLeaseResp(QueueAckLeaseResp{})
			return MsgQueueAckLease, b, err
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		}
	})

	client, err := NewClient(ClientConfig{
		Transport: mt,
		Seeds:     []string{"p1"},
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(tblV1)

	err = client.QueueAckLease(context.Background(), stqueue.AckLeaseReq{
		ItemIDHash: stqueue.HashItemID([]byte("slow-healthy-ack")),
		LeaseToken: stqueue.LeaseTokenPrefixForShard(1) | 1,
	})
	require.NoError(t, err, "slow healthy primary with unchanged Primary/Term must not be aborted")
	require.Equal(t, uint64(2), client.Table().Version)
}

// TestQueueAckHintAddrSlowHealthyPrimaryNotCanceledOnTableCatchup verifies P1:
// when attempt 0 hits a deposed primary returning NotPrimaryError{PrimaryAddr: p2}
// and the immediate table refresh lags behind (still returning V1), attempt 1
// routes via hintAddr to p2. When the slow-call failover watcher refreshes the
// table to V2 confirming p2 as the new primary, it MUST re-baseline instead of
// aborting the healthy in-flight RPC on p2.
func TestQueueAckHintAddrSlowHealthyPrimaryNotCanceledOnTableCatchup(t *testing.T) {
	tblV1 := queueClientTestTable(1, "p1")
	tblV1.Nodes["p2"] = NodeRow{ID: "p2", Addr: "p2", Voter: true}
	sr1 := tblV1.Shards[1]
	sr1.Replicas = []string{"p1", "p2"}
	sr1.InSync = []string{"p1", "p2"}
	tblV1.Shards[1] = sr1

	tblV2 := queueClientTestTable(1, "p2")
	tblV2.Version = 2
	tblV2.Nodes["p1"] = NodeRow{ID: "p1", Addr: "p1", Voter: true}
	sr2 := tblV2.Shards[1]
	sr2.Epoch = 2
	sr2.Term = 2
	sr2.Replicas = []string{"p1", "p2"}
	sr2.InSync = []string{"p1", "p2"}
	tblV2.Shards[1] = sr2

	var serveV2 atomic.Bool
	mt := NewMemTransport(nil)
	mt.Register("p1", func(_ context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			if serveV2.Load() {
				b, err := EncodeGetTableResp(tblV2, "p2", nil)
				return MsgGetTableResp, b, err
			}
			b, err := EncodeGetTableResp(tblV1, "p1", nil)
			return MsgGetTableResp, b, err
		}
		b, err := EncodeQueueAckLeaseResp(QueueAckLeaseResp{
			Err: EncodeWireError(&NotPrimaryError{
				ShardID:      1,
				PrimaryAddr:  "p2",
				TableVersion: 2,
				Reason:       "stepped down",
			}),
		})
		return MsgQueueAckLease, b, err
	})
	mt.Register("p2", func(ctx context.Context, id uint8, _ []byte) (uint8, []byte, error) {
		if id == MsgGetTableReq {
			b, err := EncodeGetTableResp(tblV2, "p2", nil)
			return MsgGetTableResp, b, err
		}
		// Now let table refreshes return V2 while p2 takes > grace (500ms) to reply.
		serveV2.Store(true)
		select {
		case <-time.After(700 * time.Millisecond):
			b, err := EncodeQueueAckLeaseResp(QueueAckLeaseResp{})
			return MsgQueueAckLease, b, err
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		}
	})

	client, err := NewClient(ClientConfig{
		Transport:    mt,
		Seeds:        []string{"p1"},
		MaxRetries:   5,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	defer client.Close()
	client.table.Store(tblV1)

	err = client.QueueAckLease(context.Background(), stqueue.AckLeaseReq{
		ItemIDHash: stqueue.HashItemID([]byte("hint-slow-healthy-ack")),
		LeaseToken: stqueue.LeaseTokenPrefixForShard(1) | 1,
	})
	require.NoError(t, err, "healthy slow RPC routed via hintAddr must not be aborted when table catches up to confirm targetAddr")
	require.Equal(t, uint64(2), client.Table().Version)
	require.Equal(t, "p2", client.Table().Shards[1].Primary)
}
