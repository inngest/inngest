package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type failingApplyKVEngine struct {
	kvengine.Engine
	failErr atomic.Pointer[error]
}

func (e *failingApplyKVEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	if ep := e.failErr.Load(); ep != nil && *ep != nil {
		return *ep
	}
	return e.Engine.Apply(muts, lsn)
}

func (e *failingApplyKVEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	if ep := e.failErr.Load(); ep != nil && *ep != nil {
		return *ep
	}
	if pe, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pe.ApplyWithPartitionSeq(muts, groupLSN, partSeq)
	}
	return e.Engine.Apply(muts, groupLSN)
}

func (e *failingApplyKVEngine) AppliedPartitionSeq() partition.PartitionSeq {
	if pe, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pe.AppliedPartitionSeq()
	}
	return 0
}

func openTestQueueGroupForRuntimeTest(
	t *testing.T,
	groupID uint32,
	usePebble bool,
	deferApply bool,
	clk *sim.SimClock,
	metaFS sys.FileStore,
) (*QueueGroup, *wal.WAL, *wal.NodeWALCoordinator) {
	t.Helper()
	wfs := sim.NewSimFS(sim.NewRand(uint64(groupID*131 + 5)))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = coord.Close() })

	cfg := QueueGroupConfig{
		GroupID:          groupID,
		NodeID:           fmt.Sprintf("qg-rt-%d", groupID),
		Clock:            clk,
		WAL:              w,
		WALCoord:         coord,
		MetaFS:           metaFS,
		DeferEngineApply: deferApply,
		ColdLogFSFactory: func(pid partition.PartitionID) (sys.FileStore, error) {
			return sim.NewSimFS(sim.NewRand(uint64(groupID*997) + uint64(pid))), nil
		},
	}
	if usePebble {
		pfs := vfs.NewMem()
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           fmt.Sprintf("qpool-%d", groupID),
			FS:            pfs,
			Class:         pebblepool.ClassQueue,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		cfg.PebbleDB = pool.DBForGroup(groupID)
		cfg.PebbleFS = pfs
		cfg.SnapshotDir = fmt.Sprintf("shard-%d/queue", groupID)
	} else {
		pool, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		cfg.MemDB = pool.DBForGroup(groupID)
	}

	qg, err := OpenQueueGroup(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = qg.Close() })
	return qg, w, coord
}

func TestKVGroupPromotionDrainsLatchedApplyErrorAtEqualLSN(t *testing.T) {
	t.Parallel()

	for _, usePebble := range []bool{false, true} {
		usePebble := usePebble
		t.Run(fmt.Sprintf("pebble=%v", usePebble), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_767_900_000, 0))
			const (
				nodeID      = "node-kv-promote"
				otherNodeID = "node-other"
				addr        = "node-kv-promote:9000"
				otherAddr   = "node-other:9000"
			)

			cp := NewMemCoordinator(clk)
			t.Cleanup(func() { _ = cp.Close() })
			tbl, err := cp.Propose(ctx, Command{
				Type: CmdInit,
				Nodes: []NodeRow{
					{ID: nodeID, Addr: addr, AZ: "az-a", BootID: "boot-1"},
					{ID: otherNodeID, Addr: otherAddr, AZ: "az-b", BootID: "boot-2"},
				},
				RF:           2,
				NumRunShards: 1,
				NumKVShards:  1,
			})
			require.NoError(t, err)
			shardID := tbl.KVShardIDs[0]
			row, _ := tbl.Shard(shardID)
			if row.Primary != nodeID {
				tbl, err = cp.Propose(ctx, Command{
					Type:            CmdTransferPrimary,
					ShardID:         shardID,
					ExpectedEpoch:   row.Epoch,
					ExpectedTerm:    row.Term,
					ProposerNodeID:  row.Primary,
					ProposerBootID:  row.PrimaryBootID,
					CandidateBootID: "boot-1",
					FromNode:        row.Primary,
					ToNode:          nodeID,
				})
				require.NoError(t, err)
				row, _ = tbl.Shard(shardID)
			}
			// Shrink InSync to just nodeID so single-replica promotion succeeds locally.
			tbl, err = cp.Propose(ctx, Command{
				Type:           CmdShrinkInSync,
				ShardID:        shardID,
				ExpectedEpoch:  row.Epoch,
				ExpectedTerm:   row.Term,
				ProposerNodeID: row.Primary,
				ProposerBootID: row.PrimaryBootID,
				NodeID:         otherNodeID,
			})
			require.NoError(t, err)
			row, _ = tbl.Shard(shardID)

			var activeFailEng atomic.Pointer[failingApplyKVEngine]

			wfs := sim.NewSimFS(sim.NewRand(5011))
			w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			t.Cleanup(func() { _ = w.Close() })
			coord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = coord.Close() })

			cfg := KVGroupConfig{
				GroupID:          shardID,
				NodeID:           nodeID,
				Clock:            clk,
				WAL:              w,
				WALCoord:         coord,
				MetaFS:           sim.NewSimFS(sim.NewRand(5012)),
				StartFenced:      true,
				CommitTracking:   true,
				DeferEngineApply: true,
				wrapEngine: func(inner kvengine.Engine) kvengine.Engine {
					fe := &failingApplyKVEngine{Engine: inner}
					activeFailEng.Store(fe)
					return fe
				},
			}
			if usePebble {
				pfs := vfs.NewMem()
				pool, err := pebblepool.Open(pebblepool.PoolConfig{
					Dir:           "kv-promote-drain",
					FS:            pfs,
					Class:         pebblepool.ClassKV,
					NumDBs:        1,
					MemTableBytes: 1 << 20,
					Clock:         clk,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = pool.Close() })
				cfg.PebbleDB = pool.DBForGroup(shardID)
				cfg.PebbleFS = pfs
				cfg.SnapshotDir = fmt.Sprintf("shard-%d/kv", shardID)
			} else {
				pool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
				require.NoError(t, err)
				t.Cleanup(func() { _ = pool.Close() })
				cfg.MemDB = pool.DBForGroup(shardID)
			}

			g, err := OpenKVGroup(cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = g.Close() })

			// Part A1: Latch stale apply error at CommittedLSN == 0 && AppliedLSN == 0,
			// then promote via real Replica (with Kind omitted so shardKindProvider
			// infers ShardKindKV!).
			g.RecordApplyStats(0, &shard.OverloadError{Reason: shard.OverloadBackpressure})
			require.True(t, g.HasPendingApply())
			require.NotNil(t, g.LastApplyError())

			mt := NewMemTransport(clk)
			rep, err := NewReplica(ReplicaConfig{
				ShardID:     shardID,
				NodeID:      nodeID,
				BootID:      "boot-1",
				SelfAddr:    addr,
				Clock:       clk,
				WALCoord:    coord,
				Coordinator: cp,
				Transport:   mt.Client(addr),
				Store:       g, // Kind intentionally omitted -> inferred via shardKindProvider!
			})
			require.NoError(t, err)
			require.Equal(t, ShardKindKV, rep.cfg.Kind)
			mt.Register(addr, rep.HandleRPC)
			t.Cleanup(func() { rep.Stop() })

			require.NoError(t, rep.ApplyTable(ctx, tbl))
			sent := rep.OnReportSent()
			rep.OnReportAck(sent, 30*time.Second, clk.NowMS())
			require.Nil(t, g.LastApplyError(), "promotion at equal LSN=0 must drain & clear latched lastApplyErr")
			require.False(t, g.HasPendingApply())
			require.False(t, g.IsFenced())

			// Write a real KV record so CommittedLSN == AppliedLSN > 0.
			k1 := kvTestKey(t, kvstore.KindValue, "ns", "promote-k1")
			_, err = g.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			require.Greater(t, g.CommittedLSN(), uint64(0))
			require.Equal(t, g.CommittedLSN(), g.AppliedLSN())
			require.Equal(t, g.CommittedLSN(), g.EngineAppliedLSN())

			// Part A2: Demote -> latch stale apply error at AppliedLSN == CommittedLSN > 0
			// -> promote again and verify pendingApplyChecker + flushPendingReplicatedContext
			// drains and clears lastApplyErr!
			row, _ = cp.Table().Shard(shardID)
			tbl, err = cp.Propose(ctx, Command{
				Type:            CmdElectPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   row.Epoch,
				ExpectedTerm:    row.Term,
				NodeID:          otherNodeID,
				CandidateBootID: "boot-2",
				CandidateTerm:   row.Term + 1,
				NewInSync:       []string{otherNodeID},
				Force:           true,
				AllowDataLoss:   true,
			})
			require.NoError(t, err)
			row, _ = cp.Table().Shard(shardID)
			require.NoError(t, rep.ApplyTable(ctx, tbl))

			g.RecordApplyStats(g.CommittedLSN(), &shard.OverloadError{Reason: shard.OverloadBackpressure})
			require.True(t, g.HasPendingApply())
			require.NotNil(t, g.LastApplyError())

			tbl, err = cp.Propose(ctx, Command{
				Type:            CmdElectPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   row.Epoch,
				ExpectedTerm:    row.Term,
				NodeID:          nodeID,
				CandidateBootID: "boot-1",
				CandidateTerm:   row.Term + 1,
				NewInSync:       []string{nodeID},
				Force:           true,
				AllowDataLoss:   true,
			})
			require.NoError(t, err)
			require.NoError(t, rep.ApplyTable(ctx, tbl))
			// Unplanned failover waits asynchronously for LeaseTTL + MaxDrift on
			// SimClock before running promotion drain & unfencing.
			require.Eventually(t, func() bool {
				clk.Advance(tbl.LeaseTTL() + tbl.MaxDrift() + 100*time.Millisecond)
				return rep.Mode() == ModePrimary && !g.IsFenced()
			}, 2*time.Second, 5*time.Millisecond, "promotion must complete after lease grace elapses")
			sent = rep.OnReportSent()
			rep.OnReportAck(sent, 30*time.Second, clk.NowMS())
			require.Nil(t, g.LastApplyError(), "promotion at equal LSN>0 must drain & clear latched lastApplyErr")
			require.False(t, g.HasPendingApply())

			// Part B: Real unapplied committed record whose apply fails MUST NOT
			// clear lastApplyErr and MUST fail FlushPendingReplicatedContext / block
			// promotion until the fault lifts!
			fe := activeFailEng.Load()
			require.NotNil(t, fe)
			var transientErr error = &shard.OverloadError{Reason: shard.OverloadBackpressure}
			fe.failErr.Store(&transientErr)

			k2 := kvTestKey(t, kvstore.KindValue, "ns", "promote-k2")
			_, err = g.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)
			require.Less(t, g.AppliedLSN(), g.CommittedLSN())

			// PersistAndApplyCommitted must fail and preserve lastApplyErr.
			err = g.PersistAndApplyCommitted()
			require.Error(t, err)
			require.NotNil(t, g.LastApplyError())
			require.True(t, g.HasPendingApply())
			require.Less(t, g.AppliedLSN(), g.CommittedLSN())

			// FlushPendingReplicatedContext must fail while the real unapplied
			// record still fails to apply.
			shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			err = g.FlushPendingReplicatedContext(shortCtx)
			cancel()
			require.Error(t, err)
			require.NotNil(t, g.LastApplyError())

			// Lift the fault -> FlushPendingReplicatedContext succeeds, applies k2,
			// and clears lastApplyErr.
			fe.failErr.Store(nil)
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			require.Nil(t, g.LastApplyError())
			require.False(t, g.HasPendingApply())
			require.Equal(t, g.CommittedLSN(), g.AppliedLSN())
			_, gotV2, err := g.Table().Get(ctx, k2, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("v2"), gotV2)
		})
	}

	// Part C: Verify ReplicaConfig.withDefaults() and NewFollower() infer
	// ShardKindKV / ShardKindQueue / ShardKindIdem via shardKindProvider.
	t.Run("shardKindProvider_inference", func(t *testing.T) {
		t.Parallel()
		clk := sim.NewSimClock(time.Unix(1_767_905_000, 0))

		kvg, _, _ := openTestKVGroupWithTrace(t, 601, false, false, clk, nil)
		qg, _, _ := openTestQueueGroupForRuntimeTest(t, 602, false, false, clk, nil)

		idem, err := NewIdemStore(IdemStoreConfig{
			ShardID:    603,
			Clock:      clk,
			DefaultTTL: time.Hour,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idem.Close() })

		kvSh, err := OpenKVShard(KVShardConfig{
			ShardID: 604,
			Clock:   clk,
			Backend: NewMemKVSnapshotter(nil),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = kvSh.Close() })

		require.Equal(t, ShardKindKV, kvg.ShardKind())
		require.Equal(t, ShardKindQueue, qg.ShardKind())
		require.Equal(t, ShardKindIdem, idem.ShardKind())
		require.Equal(t, ShardKindKV, kvSh.ShardKind())

		require.Equal(t, ShardKindKV, (ReplicaConfig{Store: kvg}).withDefaults().Kind)
		require.Equal(t, ShardKindQueue, (ReplicaConfig{Store: qg}).withDefaults().Kind)
		require.Equal(t, ShardKindIdem, (ReplicaConfig{Store: idem}).withDefaults().Kind)
		require.Equal(t, ShardKindKV, (ReplicaConfig{Store: kvSh}).withDefaults().Kind)

		require.Equal(t, ShardKindKV, NewFollower(601, kvg, clk).shardKind)
		require.Equal(t, ShardKindQueue, NewFollower(602, qg, clk).shardKind)
		require.Equal(t, ShardKindIdem, NewFollower(603, idem, clk).shardKind)
		require.Equal(t, ShardKindKV, NewFollower(604, kvSh, clk).shardKind)
	})
}

func TestPartGroupSeqGapAndPartitionErrNeverLatchUnhealthy(t *testing.T) {
	t.Parallel()

	allPartitionErrs := []error{
		ErrPartSeqGap,
		partition.ErrInvalidPartitionID,
		partition.ErrInvalidOwnershipEpoch,
		partition.ErrInvalidPartitionSeq,
		partition.ErrInvalidBatchCount,
		partition.ErrPartitionSeqOverflow,
		partition.ErrBatchIndexOutOfRange,
		partition.ErrOwnershipEpochMismatch,
		partition.ErrStaleOwnershipEpoch,
		partition.ErrFutureOwnershipEpoch,
		partition.ErrWrongPartition,
		partition.ErrNonMonotonicSeq,
		partition.ErrNonContiguousSeq,
		partition.ErrShortBuffer,
		partition.ErrInvalidEnvelope,
		partition.ErrUnsupportedEnvelopeVersion,
		partition.ErrPayloadTooLarge,
	}

	// Verify isDeltaFatalDivergenceErr still returns true for ErrPartSeqGap and
	// partition.ErrNonContiguousSeq (including wrapped forms).
	for _, err := range []error{
		ErrPartSeqGap,
		fmt.Errorf("tail gap: %w", ErrPartSeqGap),
		partition.ErrNonContiguousSeq,
		mapKVShardErr(fmt.Errorf("admit: %w", partition.ErrNonContiguousSeq)),
		mapQueueGroupErr(fmt.Errorf("admit: %w", partition.ErrNonContiguousSeq)),
		mapKVShardErr(ErrPartSeqGap),
		mapQueueGroupErr(ErrPartSeqGap),
	} {
		require.True(t, isDeltaFatalDivergenceErr(err), "isDeltaFatalDivergenceErr(%v) must remain true", err)
	}

	t.Run("KVGroup", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_767_910_000, 0))
		g, _, _ := openTestKVGroupWithTrace(t, 701, false, false, clk, nil)

		const pid partition.PartitionID = 7
		require.NoError(t, g.InitPartition(ctx, pid, 1))
		g.MarkCPActivated(pid, 1)

		for _, pe := range allPartitionErrs {
			cls, ok := g.engAdapter.ClassifyError(pe)
			require.True(t, ok, "KVGroup ClassifyError(%v)", pe)
			require.Equal(t, shard.ClassCallerValidation, cls, "KVGroup ClassifyError(%v)", pe)
			require.Equal(t, shard.ClassCallerValidation, shard.ClassifyEngineOp(g.engAdapter, pe), "ClassifyEngineOp(%v)", pe)
			g.rt.RecordReadError(pe)
			require.Nil(t, g.UnhealthyError(), "KVGroup must never latch unhealthy on %v", pe)
		}

		// Replicate a gapped RecPartitionBatch envelope (FirstSeq=5 when prev=0)
		// and verify it rejects without latching unhealthy.
		g.SetTerm(2)
		_, _, _, err := g.Fence()
		require.NoError(t, err)
		g.UnfenceFollower(2)
		_, _, stagedLSN, prevHash := g.WALState()
		gappedRaw, err := partition.EncodeEnvelope(partition.MutationEnvelope{
			PartitionID:    pid,
			OwnershipEpoch: 1,
			FirstSeq:       5,
			BatchCount:     1,
			Payload:        []byte("dummy"),
		})
		require.NoError(t, err)
		nextLSN := stagedLSN + 1
		nextHash := wal.NextPrefixHash(prevHash, 2, nextLSN, wal.RecPartitionBatch, gappedRaw)
		err = g.ApplyReplicatedWithCommit([]wal.Record{{
			ShardID:    g.GroupID(),
			Term:       2,
			LSN:        nextLSN,
			PrefixHash: nextHash,
			Type:       wal.RecPartitionBatch,
			Payload:    gappedRaw,
		}}, nextLSN)
		require.Error(t, err)
		require.True(t, errors.Is(err, partition.ErrNonContiguousSeq))
		require.Nil(t, g.UnhealthyError(), "gapped replicated envelope must not latch KVGroup unhealthy")
	})

	t.Run("QueueGroup", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_767_910_000, 0))
		qg, _, _ := openTestQueueGroupForRuntimeTest(t, 702, false, false, clk, nil)

		const pid partition.PartitionID = 9
		require.NoError(t, qg.InitPartition(ctx, pid, 1))
		qg.MarkCPActivated(pid, 1)

		for _, pe := range allPartitionErrs {
			cls, ok := qg.engAdapter.ClassifyError(pe)
			require.True(t, ok, "QueueGroup ClassifyError(%v)", pe)
			require.Equal(t, shard.ClassCallerValidation, cls, "QueueGroup ClassifyError(%v)", pe)
			require.Equal(t, shard.ClassCallerValidation, shard.ClassifyEngineOp(qg.engAdapter, pe), "ClassifyEngineOp(%v)", pe)
			qg.rt.RecordReadError(pe)
			require.Nil(t, qg.UnhealthyError(), "QueueGroup must never latch unhealthy on %v", pe)
		}

		// Replicate a gapped RecPartitionBatch envelope (FirstSeq=5 when prev=0)
		// and verify it rejects without latching unhealthy.
		qg.SetTerm(2)
		_, _, _, err := qg.Fence()
		require.NoError(t, err)
		qg.UnfenceFollower(2)
		_, _, stagedLSN, prevHash := qg.WALState()
		validOutboxPayload, err := encodeOutboxBatchPayload(nil, nil)
		require.NoError(t, err)
		gappedRaw, err := partition.EncodeEnvelope(partition.MutationEnvelope{
			PartitionID:    pid,
			OwnershipEpoch: 1,
			FirstSeq:       5,
			BatchCount:     1,
			Payload:        validOutboxPayload,
		})
		require.NoError(t, err)
		nextLSN := stagedLSN + 1
		nextHash := wal.NextPrefixHash(prevHash, 2, nextLSN, wal.RecPartitionBatch, gappedRaw)
		err = qg.ApplyReplicatedWithCommit([]wal.Record{{
			ShardID:    qg.GroupID(),
			Term:       2,
			LSN:        nextLSN,
			PrefixHash: nextHash,
			Type:       wal.RecPartitionBatch,
			Payload:    gappedRaw,
		}}, nextLSN)
		require.Error(t, err)
		require.True(t, errors.Is(err, partition.ErrNonContiguousSeq))
		require.Nil(t, qg.UnhealthyError(), "gapped replicated envelope must not latch QueueGroup unhealthy")
	})
}

func TestKVGroupAllowZeroInitialTermAndKeepDataParity(t *testing.T) {
	t.Parallel()

	t.Run("AllowZeroInitialTerm_WAL_and_WALless_and_reopen", func(t *testing.T) {
		t.Parallel()
		clk := sim.NewSimClock(time.Unix(1_767_920_000, 0))

		// WAL-less fresh KVGroup starts at Term == 0.
		pool1, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool1.Close() })
		walLess, err := OpenKVGroup(KVGroupConfig{
			GroupID: 801,
			Clock:   clk,
			MemDB:   pool1.DBForGroup(801),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = walLess.Close() })
		require.Equal(t, uint64(0), walLess.Term())

		// WAL-backed fresh KVGroup starts at Term == 0, then preserves non-zero
		// term after AppendTermBarrier + reopen.
		wfs := sim.NewSimFS(sim.NewRand(802))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		pfs := vfs.NewMem()
		pool2, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kv-term-reopen",
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool2.Close() })

		g1, err := OpenKVGroup(KVGroupConfig{
			GroupID:  802,
			Clock:    clk,
			WAL:      w,
			PebbleDB: pool2.DBForGroup(802),
			PebbleFS: pfs,
		})
		require.NoError(t, err)
		require.Equal(t, uint64(0), g1.Term())

		g1.SetTerm(7)
		_, err = g1.AppendTermBarrier(7)
		require.NoError(t, err)
		require.NoError(t, g1.FlushWAL())
		require.NoError(t, g1.Close())
		require.NoError(t, w.Close())

		w2, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		t.Cleanup(func() { _ = w2.Close() })
		g2, err := OpenKVGroup(KVGroupConfig{
			GroupID:  802,
			Clock:    clk,
			WAL:      w2,
			PebbleDB: pool2.DBForGroup(802),
			PebbleFS: pfs,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = g2.Close() })
		require.Equal(t, uint64(7), g2.Term(), "reopened KVGroup must preserve persisted non-zero WAL term")
	})

	t.Run("KeepDataParity_KVGroup_and_QueueGroup", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		for _, usePebble := range []bool{false, true} {
			usePebble := usePebble
			t.Run(fmt.Sprintf("pebble=%v", usePebble), func(t *testing.T) {
				t.Parallel()
				clk := sim.NewSimClock(time.Unix(1_767_925_000, 0))

				// Typed-nil FileStore must normalize to nil in KeepFS for both groups.
				var typedNilFS *sim.SimFS

				kvPool, kvErr := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
				require.NoError(t, kvErr)
				t.Cleanup(func() { _ = kvPool.Close() })
				kvTypedNil, err := OpenKVGroup(KVGroupConfig{
					GroupID: 811,
					Clock:   clk,
					MemDB:   kvPool.DBForGroup(811),
					MetaFS:  typedNilFS,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = kvTypedNil.Close() })
				require.Nil(t, kvTypedNil.engAdapter.KeepFS())

				qTypedNil, _, _ := openTestQueueGroupForRuntimeTest(t, 812, false, false, clk, typedNilFS)
				require.Nil(t, qTypedNil.engAdapter.KeepFS())

				// Real KeepLocal + KeptSummary + KeepFS parity on KVGroup and QueueGroup.
				kvg, _, _ := openTestKVGroupWithTrace(t, 821, usePebble, false, clk, nil)
				require.NotNil(t, kvg.engAdapter.KeepFS())
				require.NoError(t, kvg.InitPartition(ctx, 3, 1))
				kvg.MarkCPActivated(3, 1)
				k := kvTestKey(t, kvstore.KindValue, "ns", "keep-parity")
				_, err = kvg.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("kept")})
				require.NoError(t, err)
				require.NoError(t, kvg.FlushPendingReplicatedContext(ctx))
				kvCkptBefore, kvPartsBefore := kvg.engAdapter.KeptSummary()
				require.Greater(t, kvCkptBefore, uint64(0))
				require.Greater(t, kvPartsBefore["3"], uint64(0))
				require.NoError(t, kvg.engAdapter.KeepLocal())
				require.Equal(t, uint64(0), kvg.EngineAppliedLSN())
				kvCkptAfter, kvPartsAfter := kvg.engAdapter.KeptSummary()
				require.Equal(t, kvCkptBefore, kvCkptAfter, "KeepLocal must preserve durable group meta")
				require.Equal(t, kvPartsBefore, kvPartsAfter, "KeepLocal must preserve durable partition meta")

				qMetaFS := sim.NewSimFS(sim.NewRand(822))
				qg, _, _ := openTestQueueGroupForRuntimeTest(t, 822, usePebble, false, clk, qMetaFS)
				require.NotNil(t, qg.engAdapter.KeepFS())
				require.NoError(t, qg.InitPartition(ctx, 5, 1))
				qg.MarkCPActivated(5, 1)
				require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
				qCkptBefore, qPartsBefore := qg.engAdapter.KeptSummary()
				require.Greater(t, qCkptBefore, uint64(0))
				require.Greater(t, qPartsBefore["5"], uint64(0))
				require.NoError(t, qg.engAdapter.KeepLocal())
				require.Equal(t, uint64(0), qg.EngineAppliedLSN())
				qCkptAfter, qPartsAfter := qg.engAdapter.KeptSummary()
				require.Equal(t, qCkptBefore, qCkptAfter, "KeepLocal must preserve durable queue group meta")
				require.Equal(t, qPartsBefore["5"], qPartsAfter["5"], "KeepLocal must preserve durable queue partition meta")
				_ = engine.ErrEngineClosed
			})
		}
	})
}

func TestClassifyPartGroupErrorCrossGroupParity(t *testing.T) {
	t.Parallel()

	fatalSentinels := []struct {
		name string
		err  error
	}{
		{"pebble.ErrCorruption", pebble.ErrCorruption},
		{"pebble.ErrReadOnly", pebble.ErrReadOnly},
		{"pebblepool.ErrCorruptMeta", pebblepool.ErrCorruptMeta},
		{"io.ErrUnexpectedEOF", io.ErrUnexpectedEOF},
		{"engine.ErrInstallMarkerIndeterminate", engine.ErrInstallMarkerIndeterminate},
		{"ErrIncompatibleFormat", ErrIncompatibleFormat},
	}

	controlSentinels := []struct {
		name string
		err  error
	}{
		{"engine.ErrEngineClosed", engine.ErrEngineClosed},
		{"pebble.ErrClosed", pebble.ErrClosed},
		{"pebblepool.ErrClosed", pebblepool.ErrClosed},
		{"engine.ErrFenced", engine.ErrFenced},
		{"engine.ErrMutationOutcomeUnknown", engine.ErrMutationOutcomeUnknown},
		{"engine.ErrNeedCatchup", engine.ErrNeedCatchup},
		{"ErrNeedCatchup", ErrNeedCatchup},
		{"ErrNotPrimary", ErrNotPrimary},
		{"ErrCatchupAborted", ErrCatchupAborted},
	}

	validationSentinels := []struct {
		name string
		err  error
	}{
		{"ErrNotFenced", ErrNotFenced},
		{"ErrInvalidMessage", ErrInvalidMessage},
		{"engine.ErrSuffixAlreadyApplied", engine.ErrSuffixAlreadyApplied},
		{"ErrPartFrozen", ErrPartFrozen},
		{"ErrPartStaleEpoch", ErrPartStaleEpoch},
		{"ErrPartFutureEpoch", ErrPartFutureEpoch},
		{"ErrPartNotFound", ErrPartNotFound},
		{"ErrPartReclaimed", ErrPartReclaimed},
		{"ErrPartSeqGap", ErrPartSeqGap},
		{"ErrPartitionMoved", ErrPartitionMoved},
		{"ErrPartitionNotFound", ErrPartitionNotFound},
		{"partition.ErrInvalidPartitionID", partition.ErrInvalidPartitionID},
		{"partition.ErrInvalidOwnershipEpoch", partition.ErrInvalidOwnershipEpoch},
		{"partition.ErrInvalidPartitionSeq", partition.ErrInvalidPartitionSeq},
		{"partition.ErrInvalidBatchCount", partition.ErrInvalidBatchCount},
		{"partition.ErrPartitionSeqOverflow", partition.ErrPartitionSeqOverflow},
		{"partition.ErrBatchIndexOutOfRange", partition.ErrBatchIndexOutOfRange},
		{"partition.ErrOwnershipEpochMismatch", partition.ErrOwnershipEpochMismatch},
		{"partition.ErrStaleOwnershipEpoch", partition.ErrStaleOwnershipEpoch},
		{"partition.ErrFutureOwnershipEpoch", partition.ErrFutureOwnershipEpoch},
		{"partition.ErrWrongPartition", partition.ErrWrongPartition},
		{"partition.ErrPartitionMismatch", partition.ErrPartitionMismatch},
		{"partition.ErrNonMonotonicSeq", partition.ErrNonMonotonicSeq},
		{"partition.ErrNonMonotonicPartitionSeq", partition.ErrNonMonotonicPartitionSeq},
		{"partition.ErrNonContiguousSeq", partition.ErrNonContiguousSeq},
		{"partition.ErrShortBuffer", partition.ErrShortBuffer},
		{"partition.ErrInvalidEnvelope", partition.ErrInvalidEnvelope},
		{"partition.ErrUnsupportedEnvelopeVersion", partition.ErrUnsupportedEnvelopeVersion},
		{"partition.ErrPayloadTooLarge", partition.ErrPayloadTooLarge},
	}

	kvEng := &kvGroupEngine{}
	qEng := &queueGroupEngine{}

	cls, ok := kvEng.ClassifyError(nil)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)
	cls, ok = qEng.ClassifyError(nil)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)

	unknown := errors.New("custom unrecognized error")
	cls, ok = kvEng.ClassifyError(unknown)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)
	cls, ok = qEng.ClassifyError(unknown)
	require.False(t, ok)
	require.Equal(t, shard.ClassNone, cls)

	checkGroup := func(want shard.ErrorClass, list []struct {
		name string
		err  error
	}) {
		for _, tc := range list {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				wrapped := fmt.Errorf("outer context: %w", tc.err)
				for _, e := range []error{tc.err, wrapped} {
					got, matched := partgroup.ClassifyError(e)
					require.True(t, matched, "partgroup.ClassifyError(%v)", e)
					require.Equal(t, want, got, "partgroup.ClassifyError(%v)", e)

					kvGot, kvMatched := kvEng.ClassifyError(e)
					require.True(t, kvMatched, "kvGroupEngine.ClassifyError(%v)", e)
					require.Equal(t, want, kvGot, "kvGroupEngine.ClassifyError(%v)", e)

					qGot, qMatched := qEng.ClassifyError(e)
					require.True(t, qMatched, "queueGroupEngine.ClassifyError(%v)", e)
					require.Equal(t, want, qGot, "queueGroupEngine.ClassifyError(%v)", e)
				}
			})
		}
	}

	checkGroup(shard.ClassFatalStorage, fatalSentinels)
	checkGroup(shard.ClassRuntimeControl, controlSentinels)
	checkGroup(shard.ClassCallerValidation, validationSentinels)

	t.Run("engine_specific_precedence", func(t *testing.T) {
		kvFatalOverVal := fmt.Errorf("%w: %w", ErrPartNotFound, kvengine.ErrBadPayload)
		got, ok := kvEng.ClassifyError(kvFatalOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, got)

		for _, decodeErr := range []error{
			errors.New("statestore/kvpool: malformed meta record"),
			errors.New("statestore/kvpebble: invalid list item"),
		} {
			for _, other := range []error{ErrPartSeqGap, ErrPartNotFound, engine.ErrFenced} {
				compound := fmt.Errorf("%w: %w", other, decodeErr)
				got, ok = kvEng.ClassifyError(compound)
				require.True(t, ok, "kvEng.ClassifyError(%v)", compound)
				require.Equal(t, shard.ClassFatalStorage, got, "kvEng.ClassifyError(%v)", compound)
			}
		}

		kvCtrlOverVal := fmt.Errorf("%w: %w", partition.ErrInvalidEnvelope, kvengine.ErrClosed)
		got, ok = kvEng.ClassifyError(kvCtrlOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassRuntimeControl, got)

		got, ok = kvEng.ClassifyError(kvstore.ErrOverlayFull)
		require.True(t, ok)
		require.Equal(t, shard.ClassTransient, got)
		got, ok = kvEng.ClassifyError(kvstore.ErrNotFound)
		require.True(t, ok)
		require.Equal(t, shard.ClassCallerValidation, got)

		qFatalOverVal := fmt.Errorf("%w: %w", ErrPartSeqGap, coldlog.ErrCorruptSegment)
		got, ok = qEng.ClassifyError(qFatalOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, got)

		qFatalOpOverVal := fmt.Errorf("%w: %w", partition.ErrInvalidEnvelope, queueengine.ErrCorruptOp)
		got, ok = qEng.ClassifyError(qFatalOpOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, got)

		qCtrlOverVal := fmt.Errorf("%w: %w", ErrPartNotFound, stqueue.ErrClosed)
		got, ok = qEng.ClassifyError(qCtrlOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassRuntimeControl, got)

		qCatchupOverVal := fmt.Errorf("%w: %w", partition.ErrNonContiguousSeq, coldlog.ErrNeedsCatchup)
		got, ok = qEng.ClassifyError(qCatchupOverVal)
		require.True(t, ok)
		require.Equal(t, shard.ClassRuntimeControl, got)

		for _, compound := range []error{
			fmt.Errorf("%w: %w", ErrPartNotFound, stqueue.ErrNeedCatchup),
			fmt.Errorf("%w: %w", ErrPartSeqGap, stqueue.ErrFenced),
			fmt.Errorf("%w: %w", partition.ErrWrongPartition, queueengine.ErrWaitAborted),
		} {
			got, ok = qEng.ClassifyError(compound)
			require.True(t, ok, "qEng.ClassifyError(%v)", compound)
			require.Equal(t, shard.ClassRuntimeControl, got, "qEng.ClassifyError(%v)", compound)
		}

		// Nil-receiver safety on QueueGroup.PersistedCommitLSN.
		require.Equal(t, uint64(0), (*QueueGroup)(nil).PersistedCommitLSN())
	})
}
