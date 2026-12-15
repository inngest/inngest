package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func newDemotionTestRunReplica(t *testing.T, shardID uint32, seed uint64) (*Replica, *engine.Engine, *wal.WAL, *sim.SimClock) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_400_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 1))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<10))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = coord.Close() })

	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(shardID),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(256),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(coord),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.Close() })

	mt := NewMemTransport(clk)
	rep, err := NewReplica(ReplicaConfig{
		ShardID:   shardID,
		Kind:      ShardKindRun,
		NodeID:    "node-a",
		BootID:    "boot-a",
		SelfAddr:  "node-a:9000",
		Clock:     clk,
		WALCoord:  coord,
		Transport: mt.Client("node-a:9000"),
		Engine:    eng,
	})
	require.NoError(t, err)
	t.Cleanup(func() { rep.Stop() })
	return rep, eng, w, clk
}

func makeDemotionRunReq(n uint64) (ulid.ULID, record.CreateRecordReq) {
	var ent [10]byte
	ent[9] = byte(n)
	id := ulid.MustNew(1_766_400_000_000+n, nil)
	copy(id[6:], ent[:])
	return id, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"name":"ev"}`)},
	}
}

type noopCommitHook struct{}

func (noopCommitHook) OnMutation(_ context.Context, _ wal.Record) error { return nil }

func TestReplicaRunDemotionReconcilesAppliedAheadOfCommitted(t *testing.T) {
	ctx := context.Background()

	t.Run("DeposeAndUnfenceFollowerWithoutTruncation", func(t *testing.T) {
		rep, eng, w, _ := newDemotionTestRunReplica(t, 6101, 6101)

		// Promote node-a as RF=1 primary first so it starts as ModePrimary.
		tbl1 := &Table{
			Version: 1,
			Nodes: map[string]NodeRow{
				"node-a": {ID: "node-a", Addr: "node-a:9000", BootID: "boot-a"},
				"node-b": {ID: "node-b", Addr: "node-b:9000", BootID: "boot-b"},
			},
			Shards: map[uint32]ShardRow{
				6101: {
					ShardID:  6101,
					Kind:     ShardKindRun,
					Epoch:    1,
					Term:     1,
					Primary:  "node-a",
					Replicas: []string{"node-a"},
					InSync:   []string{"node-a"},
				},
			},
		}
		require.NoError(t, rep.ApplyTable(ctx, tbl1))
		require.Equal(t, ModePrimary, rep.Mode())

		// Write run1 and commit it.
		id1, req1 := makeDemotionRunReq(1)
		_, err := eng.CreateRecord(ctx, req1)
		require.NoError(t, err)
		commitLSN := eng.CommittedLSN()
		require.Greater(t, commitLSN, uint64(0))

		// Simulate uncommitted pre-applied primary writes (A > C) by installing a
		// hook that does not advance commit and writing run2 + run3 with short ctx.
		eng.SetReplicationHook(noopCommitHook{})
		eng.SetReadCommitWaiter(nil)
		id2, req2 := makeDemotionRunReq(2)
		shortCtx2, cancel2 := context.WithTimeout(ctx, 20*time.Millisecond)
		_, _ = eng.CreateRecord(shortCtx2, req2)
		cancel2()

		id3, req3 := makeDemotionRunReq(3)
		shortCtx3, cancel3 := context.WithTimeout(ctx, 20*time.Millisecond)
		_, _ = eng.CreateRecord(shortCtx3, req3)
		cancel3()
		require.NoError(t, w.Flush())

		require.Equal(t, commitLSN, eng.CommittedLSN())
		require.Equal(t, commitLSN+2, eng.AppliedLSN())
		require.Equal(t, commitLSN+2, eng.DurableLSN())

		// Depose node-a to follower (term 2, primary = node-b).
		tbl2 := &Table{
			Version: 2,
			Nodes:   tbl1.Nodes,
			Shards: map[uint32]ShardRow{
				6101: {
					ShardID:  6101,
					Kind:     ShardKindRun,
					Epoch:    2,
					Term:     2,
					Primary:  "node-b",
					Replicas: []string{"node-a", "node-b"},
					InSync:   []string{"node-a", "node-b"},
				},
			},
		}
		require.NoError(t, rep.ApplyTable(ctx, tbl2))
		require.Equal(t, ModeFollower, rep.Mode())

		// Next table update while in ModeFollower unfences follower on loop.
		tbl3 := &Table{
			Version: 3,
			Nodes:   tbl1.Nodes,
			Shards: map[uint32]ShardRow{
				6101: {
					ShardID:  6101,
					Kind:     ShardKindRun,
					Epoch:    2,
					Term:     2,
					Primary:  "node-b",
					Replicas: []string{"node-a", "node-b"},
					InSync:   []string{"node-a", "node-b"},
				},
			},
		}
		require.NoError(t, rep.ApplyTable(ctx, tbl3))

		// Replica must reconcile DRAM back to C, keep WAL intact at commitLSN+2,
		// re-stage uncommitted records in ListStaging, and unfence cleanly as follower.
		require.False(t, eng.IsFenced(), "demoted Path B follower must reconcile A > C and unfence cleanly")
		require.True(t, eng.Runtime().ReplicaOnly())
		require.Equal(t, commitLSN, eng.AppliedLSN())
		require.Equal(t, commitLSN, eng.CommittedLSN())
		require.Equal(t, commitLSN+2, eng.DurableLSN(), "non-truncating demotion must preserve durable WAL")
		require.Greater(t, eng.StagedBytes(), int64(0), "uncommitted suffix must be re-staged in ListStaging")
		require.NoError(t, eng.Runtime().Watermarks().CheckLSNOrder())

		// Once new primary commits through commitLSN+2, follower applies run2 & run3 cleanly.
		eng.SetCommittedLSN(commitLSN + 2)
		require.NoError(t, eng.FlushPendingReplicated())
		require.Equal(t, commitLSN+2, eng.AppliedLSN())
		require.NoError(t, eng.Runtime().Watermarks().CheckLSNOrder())
		_ = id1
		_ = id2
		_ = id3
	})

	t.Run("TruncateAppliedSuffixToAnchorAboveCommitted", func(t *testing.T) {
		rep, eng, w, _ := newDemotionTestRunReplica(t, 6102, 6102)

		tbl1 := &Table{
			Version: 1,
			Nodes: map[string]NodeRow{
				"node-a": {ID: "node-a", Addr: "node-a:9000", BootID: "boot-a"},
				"node-b": {ID: "node-b", Addr: "node-b:9000", BootID: "boot-b"},
			},
			Shards: map[uint32]ShardRow{
				6102: {
					ShardID:  6102,
					Kind:     ShardKindRun,
					Epoch:    1,
					Term:     1,
					Primary:  "node-a",
					Replicas: []string{"node-a"},
					InSync:   []string{"node-a"},
				},
			},
		}
		require.NoError(t, rep.ApplyTable(ctx, tbl1))

		// Commit run1 (LSN 2 after term barrier at LSN 1).
		_, req1 := makeDemotionRunReq(11)
		_, err := eng.CreateRecord(ctx, req1)
		require.NoError(t, err)
		commitLSN := eng.CommittedLSN()

		// Pre-apply two uncommitted writes (LSN commitLSN+1 and commitLSN+2).
		eng.SetReplicationHook(noopCommitHook{})
		eng.SetReadCommitWaiter(nil)
		_, req2 := makeDemotionRunReq(12)
		shortCtx2, cancel2 := context.WithTimeout(ctx, 20*time.Millisecond)
		_, _ = eng.CreateRecord(shortCtx2, req2)
		cancel2()
		require.NoError(t, w.Flush())
		anchorTerm, anchorLSN, _, anchorHash := eng.WALState()
		require.Equal(t, commitLSN+1, anchorLSN)

		_, req3 := makeDemotionRunReq(13)
		shortCtx3, cancel3 := context.WithTimeout(ctx, 20*time.Millisecond)
		_, _ = eng.CreateRecord(shortCtx3, req3)
		cancel3()
		require.NoError(t, w.Flush())
		require.Equal(t, commitLSN+2, eng.AppliedLSN())

		// Depose node-a to follower.
		tbl2 := &Table{
			Version: 2,
			Nodes:   tbl1.Nodes,
			Shards: map[uint32]ShardRow{
				6102: {
					ShardID:  6102,
					Kind:     ShardKindRun,
					Epoch:    2,
					Term:     2,
					Primary:  "node-b",
					Replicas: []string{"node-a", "node-b"},
					InSync:   []string{"node-a", "node-b"},
				},
			},
		}
		require.NoError(t, rep.ApplyTable(ctx, tbl2))
		require.Equal(t, ModeFollower, rep.Mode())

		// Truncate to anchorLSN = commitLSN+1 (> C = commitLSN!).
		require.NoError(t, rep.truncateAppliedSuffix(anchorLSN, anchorTerm, anchorHash))

		require.False(t, eng.IsFenced(), "truncateAppliedSuffix to anchorLSN > C must unfence cleanly as follower")
		require.True(t, eng.Runtime().ReplicaOnly())
		require.Equal(t, commitLSN, eng.AppliedLSN(), "follower DRAM must stay at C after truncate to anchor > C")
		require.Equal(t, commitLSN, eng.CommittedLSN())
		require.Equal(t, anchorLSN, eng.DurableLSN())
		require.Greater(t, eng.StagedBytes(), int64(0), "uncommitted anchorLSN must be staged in ListStaging")
		require.NoError(t, eng.Runtime().Watermarks().CheckLSNOrder())
	})
}
