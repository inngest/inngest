package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// refusingDeltaStore refuses the records of the first refusals attempts that
// contain LSN from or later.
type refusingDeltaStore struct {
	*deltaTraceStore
	err      error
	from     uint64
	refusals int
}

func (s *refusingDeltaStore) ApplyReplicatedWithCommit(recs []wal.Record, committed uint64) error {
	if s.refusals > 0 && len(recs) > 0 && recs[len(recs)-1].LSN >= s.from {
		s.refusals--
		return s.err
	}
	return s.deltaTraceStore.ApplyReplicatedWithCommit(recs, committed)
}

// TestCatchupDeltaRequestsSnapshotForMissingPartitionData checks that a
// follower asks for a snapshot after a delta that it cannot apply, and that a
// transient error keeps the cheaper delta.
func TestCatchupDeltaRequestsSnapshotForMissingPartitionData(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		full bool
	}{
		{"missing_import", mapQueueGroupErr(fmt.Errorf("%w: missing imported snapshot", shard.ErrNeedsCatchup)), true},
		{"missing_import_unmapped", fmt.Errorf("%w: missing partition data", shard.ErrNeedsCatchup), true},
		{"partition_seq_gap", mapQueueGroupErr(fmt.Errorf("admit: %w", partition.ErrNonContiguousSeq)), true},
		{"kv_partition_seq_gap", mapKVShardErr(fmt.Errorf("admit: %w", partition.ErrNonContiguousSeq)), true},
		{"transient", errors.New("disk is busy"), false},
		{"deadline", context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, follower, store, mt, _ := newDeltaTracePair(t)
			follower.store = &refusingDeltaStore{
				deltaTraceStore: store,
				err:             tc.err,
				from:            3,
				refusals:        1,
			}
			var starts []CatchupStartReqMsg
			mt.Register("p", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
				if id == MsgCatchupStartReq {
					req, err := DecodeCatchupStartReq(payload)
					require.NoError(t, err)
					starts = append(starts, req)
				}
				return primary.HandleRPC(ctx, id, payload)
			})
			require.ErrorIs(t, follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(2))), tc.err)
			require.Equal(t, tc.full, follower.Follower().HasFatalDivergence())
			require.True(t, follower.NeedsCatchup())
			_ = follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(3)))
			require.Len(t, starts, 2)
			require.True(t, starts[0].SupportsDeltaStream)
			require.Equal(t, tc.full, starts[1].NeedsFullSnapshot)
		})
	}
}

// TestCatchupDeltaRequestsSnapshotWhenDrainNeedsCatchup fills the follower's
// staging budget, so the delta drains it.  the drain then finds that the store
// needs a snapshot.
func TestCatchupDeltaRequestsSnapshotWhenDrainNeedsCatchup(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		full bool
	}{
		{"cluster", ErrNeedCatchup, true},
		{"engine", engine.ErrNeedCatchup, true},
		{"queue", stqueue.ErrNeedCatchup, true},
		{"coldlog", coldlog.ErrNeedsCatchup, true},
		{"timeout", context.DeadlineExceeded, false},
		{"disk_full", syscall.ENOSPC, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary, follower, store, mt, _ := newDeltaTracePair(t)
			store.flushPendingFn = func(context.Context) error { return tc.err }
			follower.store = &refusingDeltaStore{
				deltaTraceStore: store,
				err:             &shard.OverloadError{Reason: shard.OverloadArenaMemory},
				from:            3,
				refusals:        1,
			}
			mt.Register("p", primary.HandleRPC)
			require.ErrorIs(t, follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(2))), tc.err)
			require.Equal(t, tc.full, follower.Follower().HasFatalDivergence())
			require.True(t, follower.NeedsCatchup())
		})
	}
}

// TestCatchupLiveReplayRequestsSnapshotForMissingPartitionData moves a
// partition into the group during a delta, so the record that the follower
// cannot apply arrives on the live stream.
func TestCatchupLiveReplayRequestsSnapshotForMissingPartitionData(t *testing.T) {
	for _, phase := range []struct {
		name     string
		canClose bool
	}{
		{"replay_pass", false},
		{"last_records", true},
	} {
		for _, tc := range []struct {
			name string
			err  error
			full bool
		}{
			{"partition_seq_gap", mapQueueGroupErr(fmt.Errorf("admit: %w", partition.ErrNonContiguousSeq)), true},
			{"missing_import", mapQueueGroupErr(fmt.Errorf("%w: missing imported snapshot", shard.ErrNeedsCatchup)), true},
			{"needs_catchup", ErrNeedCatchup, true},
			{"timeout", context.DeadlineExceeded, false},
			{"disk_full", syscall.ENOSPC, false},
		} {
			t.Run(phase.name+"/"+tc.name, func(t *testing.T) {
				primary, follower, store, mt, _ := newDeltaTracePair(t)
				follower.store = &refusingDeltaStore{
					deltaTraceStore: store,
					err:             tc.err,
					from:            5,
					refusals:        1,
				}
				live := make(chan struct{})
				var once sync.Once
				mt.Register("f", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
					if id == MsgReplBatch {
						return 0, nil, ErrPeerUnavailable
					}
					respID, resp, err := follower.HandleRPC(ctx, id, payload)
					if id == MsgCatchupLiveBatch {
						if msg, derr := DecodeCatchupLiveBatch(payload); derr == nil && len(msg.Records) > 0 {
							once.Do(func() { close(live) })
						}
					}
					return respID, resp, err
				})
				var starts []CatchupStartReqMsg
				mt.Register("p", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
					switch id {
					case MsgCatchupStartReq:
						req, err := DecodeCatchupStartReq(payload)
						require.NoError(t, err)
						starts = append(starts, req)
						if len(starts) > 1 {
							return 0, nil, ErrPeerUnavailable
						}
					case MsgCatchupBlockChunkReq:
						req, err := DecodeCatchupChunkReq(payload)
						require.NoError(t, err)
						if req.Length == catchupGapCheckLen && len(starts) == 1 {
							b := EncodeCatchupChunkResp(CatchupChunkRespMsg{
								ShardID:   req.ShardID,
								SessionID: req.SessionID,
								OK:        true,
								EOF:       phase.canClose,
							})
							return MsgCatchupBlockChunkResp, b, nil
						}
					}
					return primary.HandleRPC(ctx, id, payload)
				})
				store.afterApply = func() {
					if store.AppliedLSN() != 4 || len(starts) != 1 {
						return
					}
					term, lsn, hash := primary.Tail().HeadState()
					rec := wal.Record{Type: wal.RecKVOp, ShardID: primary.shardID, Term: term, LSN: lsn + 1}
					rec.PrefixHash = wal.NextPrefixHash(hash, rec.Term, rec.LSN, rec.Type, nil)
					primary.Tail().Append(rec)
					select {
					case <-live:
					case <-time.After(10 * time.Second):
					}
				}
				require.ErrorIs(t, follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(2))), tc.err)
				require.EqualValues(t, 4, store.AppliedLSN())
				require.Equal(t, tc.full, follower.Follower().HasFatalDivergence())
				require.True(t, follower.NeedsCatchup())
				require.ErrorIs(t, follower.RunCatchup(t.Context(), "p", sim.NewSimFS(sim.NewRand(3))), ErrPeerUnavailable)
				require.Len(t, starts, 2)
				require.Equal(t, tc.full, starts[1].NeedsFullSnapshot)
			})
		}
	}
}

// TestFollowerRejoinsAfterPartitionMovedInWhileDown moves a partition into a
// group while one follower of that group is down.
func TestFollowerRejoinsAfterPartitionMovedInWhileDown(t *testing.T) {
	t.Run("writes_after_move", func(t *testing.T) { testFollowerRejoinsAfterMoveIn(t, 20) })
	t.Run("idle_after_move", func(t *testing.T) { testFollowerRejoinsAfterMoveIn(t, 0) })
}

func testFollowerRejoinsAfterMoveIn(t *testing.T, after int) {
	cfgs := map[string]NodeConfig{}
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 2,
		queuePartCount: 2,
		rf:             3,
		mutateNodeCfg: func(id string, cfg *NodeConfig) {
			cfgs[id] = *cfg
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	tbl := tc.coord.Table()
	src, dst := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
	pid := tbl.PartitionsForGroup(src)[0].PartitionID
	srcRow, _ := tbl.Shard(src)
	dstRow, _ := tbl.Shard(dst)
	victim := ""
	for _, id := range tc.nodeOrder {
		if id != srcRow.Primary && id != dstRow.Primary {
			victim = id
		}
	}
	require.NotEmpty(t, victim)
	scope := findQueueScopeForPartition(t, tbl, pid, 0x71)
	other := findQueueScopeForPartition(t, tbl, tbl.PartitionsForGroup(dst)[0].PartitionID, 0x72)
	next := 0
	enqueue := func(sc [16]byte, n int) {
		for range n {
			next++
			_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: makeQueuePointerForGroup(sc, 1, 1),
				ItemID:  fmt.Appendf(nil, "job-%d", next),
				GroupID: makeQueueV2Scope16(0x73, uint64(next)),
				AtMS:    tc.clk.NowMS(),
				Payload: []byte("payload"),
			})
			require.NoError(t, err)
		}
	}
	enqueue(scope, 20)
	enqueue(other, 4)

	tc.handlerMu.Lock()
	delete(tc.handlers, victim)
	tc.handlerMu.Unlock()
	require.NoError(t, tc.nodes[victim].Close())
	enqueue(scope, 4)
	enqueue(other, 4)
	queueTCPWaitUntil(t, 20*time.Second, "stopped follower leaves the in-sync sets", func() bool {
		a, _ := tc.coord.Table().Shard(src)
		b, _ := tc.coord.Table().Shard(dst)
		return !slices.Contains(a.InSync, victim) && !slices.Contains(b.InSync, victim)
	})

	order := tc.nodeOrder
	tc.nodeOrder = slices.DeleteFunc(slices.Clone(order), func(id string) bool { return id == victim })
	moveQueuePartitionOverTCP(t, ctx, tc, pid, dst)
	tc.nodeOrder = order
	enqueue(scope, after)

	cfg := cfgs[victim]
	cfg.BootID = victim + "-boot-2"
	node, err := NewNode(cfg)
	require.NoError(t, err)
	tc.nodes[victim] = node
	tc.handlerMu.Lock()
	tc.handlers[victim] = node.HandleRPC
	tc.handlerMu.Unlock()
	require.NoError(t, node.Start(tc.ctx))
	queueTCPWaitUntil(t, 20*time.Second, "follower rejoins the target group", func() bool {
		row, _ := tc.coord.Table().Shard(dst)
		return slices.Contains(row.InSync, victim)
	})

	// the follower contains the moved partition and all its jobs.
	row, _ := tc.coord.Table().Shard(dst)
	want := tc.nodes[row.Primary].QueueGroup(dst)
	got := node.QueueGroup(dst)
	queueTCPWaitUntil(t, 10*time.Second, "follower applies the primary log", func() bool {
		return got.AppliedLSN() >= want.CommittedLSN()
	})
	wantPart, gotPart := want.partition(pid), got.partition(pid)
	require.NotNil(t, gotPart)
	require.Equal(t, wantPart.currentLastSeq(), gotPart.currentLastSeq())
	for _, p := range []*queueGroupPartition{wantPart, gotPart} {
		hot, cold, _, _, _, ok := p.qv2.PointerCounts(makeQueuePointerForGroup(scope, 1, 1))
		require.True(t, ok)
		require.EqualValues(t, 24+after, hot+cold)
	}
}

// TestKVFollowerDoesNotCreateEmptyMovedPartition checks that a follower that
// has no records of a moved partition does not create it from the routing
// table.  a primary still creates it, so a group stays usable after a forced
// election with data loss.
func TestKVFollowerDoesNotCreateEmptyMovedPartition(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 10, true, true, clk)
	tbl := makeKVGroupTestTable(10, 1, 2)
	row := tbl.Partitions[2]
	row.OwnershipEpoch = 3
	tbl.Partitions[2] = row

	g.UnfenceFollower(1)
	require.NoError(t, g.SyncPartitionsFromTable(tbl))
	require.NotNil(t, g.partition(1))
	require.Nil(t, g.partition(2))

	_, _, _, err := g.Fence()
	require.NoError(t, err)
	require.NoError(t, g.SyncPartitionsFromTable(tbl))
	require.Nil(t, g.partition(2))

	g.Unfence(2)
	require.NoError(t, g.SyncPartitionsFromTable(tbl))
	require.NotNil(t, g.partition(2))
}
