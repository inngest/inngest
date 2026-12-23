package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpool"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func openTestKVGroupPair(t *testing.T, groupID uint32, usePebble bool, deferApply bool, clk sys.Clock) (*KVGroup, *wal.WAL, *wal.NodeWALCoordinator) {
	t.Helper()
	if clk == nil {
		clk = sim.NewSimClock(time.Unix(1_766_000_000, 0))
	}
	wfs := sim.NewSimFS(sim.NewRand(uint64(groupID*101 + 7)))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	cfg := KVGroupConfig{
		GroupID:          groupID,
		NodeID:           "n1",
		Clock:            clk,
		WALCoord:         wc,
		WAL:              w,
		MetaFS:           sim.NewSimFS(sim.NewRand(uint64(groupID*101 + 11))),
		DeferEngineApply: deferApply,
	}
	if usePebble {
		pfs := vfs.NewMem()
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		cfg.PebbleDB = pool.DBForGroup(groupID)
		cfg.PebbleFS = pfs
		cfg.SnapshotDir = fmt.Sprintf("shard-%d/kv", groupID)
	} else {
		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = mp.Close() })
		cfg.MemDB = mp.DBForGroup(groupID)
	}

	g, err := OpenKVGroup(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = g.Close() })
	return g, w, wc
}

func makeKVGroupTestTable(groupID uint32, partIDs ...partition.PartitionID) *Table {
	tbl := NewTable()
	tbl.Version = 1
	tbl.RF = 1
	tbl.Shards[groupID] = ShardRow{
		ShardID:          groupID,
		Kind:             ShardKindKV,
		Primary:          "n1",
		Replicas:         []string{"n1"},
		InSync:           []string{"n1"},
		Term:             1,
		MinCommittedTerm: 1,
		Epoch:            1,
	}
	tbl.KVShardIDs = []uint32{groupID}
	tbl.Partitions = make(map[partition.PartitionID]PartitionRow, len(partIDs))
	for _, pid := range partIDs {
		tbl.Partitions[pid] = PartitionRow{
			PartitionID:    pid,
			Kind:           ShardKindKV,
			OwnerGroupID:   groupID,
			OwnershipEpoch: 1,
			OwnerActivated: true,
		}
	}
	return tbl
}

func makeDirKey(t *testing.T, tenantByte byte, kind kvstore.Kind, ns, dir, name string) kvstore.Key {
	t.Helper()
	var tenant [32]byte
	tenant[0] = tenantByte
	k, err := kvstore.NewDirKey(tenant, kind, ns, dir, name)
	require.NoError(t, err)
	return k
}

// TestKVGroupMultiPartitionCRUDAndSweep verifies multi-partition KVGroup CRUD,
// CAS, List*, Range, DeferEngineApply, FlushPendingReplicated, Checkpoint,
// Truncate, and TTL sweep skipping frozen partitions while sweeping active siblings.
func TestKVGroupMultiPartitionCRUDAndSweep(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			g, w, _ := openTestKVGroupPair(t, 10, usePebble, true, clk)
			tbl := makeKVGroupTestTable(10, 1, 2, 3)
			require.NoError(t, g.SyncPartitionsFromTable(tbl))

			p1 := g.partition(1)
			p2 := g.partition(2)
			p3 := g.partition(3)
			require.NotNil(t, p1)
			require.NotNil(t, p2)
			require.NotNil(t, p3)

			k1a := makeDirKey(t, 1, kvstore.KindValue, "ns", "dir", "a")
			k1b := makeDirKey(t, 1, kvstore.KindValue, "ns", "dir", "b")
			k1List := makeDirKey(t, 1, kvstore.KindList, "ns", "dir", "list1")
			k2 := makeDirKey(t, 2, kvstore.KindValue, "ns", "dir", "k2")
			k3 := makeDirKey(t, 3, kvstore.KindValue, "ns", "dir", "k3")

			// Set + CAS + Extend + Delete on partition 1.
			m1, err := p1.tbl.Set(ctx, kvstore.SetReq{Key: k1a, Value: []byte("v1"), TTL: 10 * time.Second})
			require.NoError(t, err)
			require.Equal(t, uint64(1), m1.Version)

			// Wrong CAS version fails.
			badVer := m1.Version + 99
			_, err = p1.tbl.Set(ctx, kvstore.SetReq{Key: k1a, Value: []byte("bad"), Expected: &badVer})
			require.ErrorIs(t, err, kvstore.ErrConflict)

			// Correct CAS version succeeds.
			m2, err := p1.tbl.Set(ctx, kvstore.SetReq{Key: k1a, Value: []byte("v2"), Expected: &m1.Version, TTL: time.Hour})
			require.NoError(t, err)
			require.Equal(t, m1.Version+1, m2.Version)

			// Extend TTL on k1a.
			newExp := clk.NowMS() + int64(2*time.Hour/time.Millisecond)
			require.NoError(t, p1.tbl.Extend(ctx, k1a, newExp))

			// Second key in same directory for Range test.
			_, err = p1.tbl.Set(ctx, kvstore.SetReq{Key: k1b, Value: []byte("vb"), TTL: time.Hour})
			require.NoError(t, err)

			// List Push, Peek, Stat, Remove, Clear on partition 1.
			pushed, err := p1.tbl.Push(ctx, kvstore.PushReq{
				Key:  k1List,
				Item: kvstore.Item{ID: "i1", Value: []byte("one")},
				TTL:  time.Hour,
			})
			require.NoError(t, err)
			require.True(t, pushed)
			pushed, err = p1.tbl.Push(ctx, kvstore.PushReq{
				Key:  k1List,
				Item: kvstore.Item{ID: "i2", Value: []byte("two")},
				TTL:  time.Hour,
			})
			require.NoError(t, err)
			require.True(t, pushed)

			items, meta, trunc, err := p1.tbl.PeekRangeBoundedWithMeta(ctx, k1List, 10, 0, kvstore.NoMaxSeq, 1<<20, 16)
			require.NoError(t, err)
			require.False(t, trunc)
			require.Len(t, items, 2)
			require.Equal(t, uint32(2), meta.Count)

			st, err := p1.tbl.Stat(ctx, k1List)
			require.NoError(t, err)
			require.Equal(t, uint32(2), st.Count)

			require.NoError(t, p1.tbl.Remove(ctx, kvstore.RemoveReq{Key: k1List, IDs: []string{"i1"}}))
			st, err = p1.tbl.Stat(ctx, k1List)
			require.NoError(t, err)
			require.Equal(t, uint32(1), st.Count)
			require.NoError(t, p1.tbl.Clear(ctx, k1List))
			st, err = p1.tbl.Stat(ctx, k1List)
			require.NoError(t, err)
			require.Zero(t, st.Count)

			// Set short-TTL keys on partition 2 (active) and partition 3 (will freeze).
			_, err = p2.tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("exp2"), TTL: 30 * time.Second})
			require.NoError(t, err)
			_, err = p3.tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("exp3"), TTL: 30 * time.Second})
			require.NoError(t, err)

			// Persist commits and flush deferred apply into pebblepool / MemPool.
			require.NoError(t, w.PersistCommittedLSN(10, g.CommittedLSN()))
			g.OnCommitPersisted(g.CommittedLSN())
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			require.Zero(t, g.OverlayBytes())
			require.Equal(t, g.CommittedLSN(), g.EngineAppliedLSN())

			// Checkpoint flushes to disk/mempool and returns applied LSN.
			ckptLSN, err := g.flushDBContext(ctx)
			require.NoError(t, err)
			require.Equal(t, g.CommittedLSN(), ckptLSN)

			// Range read on partition 1 after apply drained to pebblepool.
			rng, err := p1.tbl.RangeWithWireLimit(ctx, kvstore.RangeReq{
				Tenant:    k1a.Tenant,
				Kind:      kvstore.KindValue,
				Namespace: "ns",
				Directory: "dir",
				Limit:     10,
			}, 1<<20)
			require.NoError(t, err)
			require.Len(t, rng.Entries, 2)
			require.Equal(t, []byte("v2"), rng.Entries[0].Value)
			require.Equal(t, []byte("vb"), rng.Entries[1].Value)

			// Delete k1b and verify gone.
			require.NoError(t, p1.tbl.Delete(ctx, kvstore.DeleteReq{Key: k1b}))
			_, _, err = p1.tbl.Get(ctx, k1b, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)

			// Freeze partition 3, advance clock past TTL, and verify sweep sweeps
			// partition 2 while SKIPPING frozen partition 3!
			freezeResp, err := g.FreezePartition(ctx, PartFreezeReq{
				PartitionID:   3,
				ExpectedEpoch: 1,
			})
			require.NoError(t, err)
			require.True(t, freezeResp.Committed)
			require.Equal(t, partition.PartitionSeq(1), freezeResp.FrozenAtSeq)

			clk.Advance(2 * time.Minute)
			activeParts := g.ActiveSweepPartitions(true)
			var activeIDs []partition.PartitionID
			for _, ap := range activeParts {
				activeIDs = append(activeIDs, ap.PartID)
			}
			require.Contains(t, activeIDs, partition.PartitionID(2))
			require.NotContains(t, activeIDs, partition.PartitionID(3), "frozen partition must be excluded from ActiveSweepPartitions")

			// Sweep partition 2 via SweepBatch and verify k2 expires while k3 remains intact in engine.
			_, _, delCount, err := p2.tbl.SweepBatch(ctx, nil, 64)
			require.NoError(t, err)
			require.Equal(t, 1, delCount)

			// Verify Truncate rolls back uncommitted staged records cleanly.
			g.EnableCommitTracking(true)
			require.NoError(t, w.PersistCommittedLSN(10, g.CommittedLSN()))
			g.OnCommitPersisted(g.CommittedLSN())
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))

			commitBefore := g.CommittedLSN()
			_, _, commitHash, err := g.Fence()
			require.NoError(t, err)
			g.Unfence(2)
			_, err = g.AppendTermBarrier(2)
			require.NoError(t, err)
			commitBefore = g.DurableLSN()
			g.SetCommittedLSN(commitBefore)
			require.NoError(t, w.PersistCommittedLSN(10, commitBefore))
			g.OnCommitPersisted(commitBefore)
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			_, _, commitHash, _ = g.WALState()

			// Stage an uncommitted write (CommitTracking=true so commit does not advance).
			stageDone := make(chan error, 1)
			stageCtx, stageCancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer stageCancel()
			go func() {
				_, setErr := p1.tbl.Set(stageCtx, kvstore.SetReq{Key: k1b, Value: []byte("uncommitted")})
				stageDone <- setErr
			}()
			require.Eventually(t, func() bool {
				return g.DurableLSN() > commitBefore
			}, 2*time.Second, 5*time.Millisecond)
			stageCancel()
			<-stageDone

			_, _, _, err = g.Fence()
			require.NoError(t, err)
			require.NoError(t, g.TruncateWAL(2, commitBefore, commitHash))
			require.Equal(t, commitBefore, g.DurableLSN())
			require.Equal(t, commitBefore, g.CommittedLSN())
		})
	}
}

// TestKVGroupPartitionSeqContiguityAcrossControlOps proves that PartitionSeq
// advances ONLY on data mutations (strictly 1, 2, 3...) with ZERO gaps from
// interleaved replicated control ops (Init, Freeze, Unfreeze), and FrozenAtSeq
// equals the exact last data PartitionSeq.
func TestKVGroupPartitionSeqContiguityAcrossControlOps(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 20, true, false, clk)

	// Init partition 7 via replicated control op PartOpInit (before any data writes).
	require.NoError(t, g.InitPartition(ctx, 7, 1))
	require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(20, 7)))

	p7 := g.partition(7)
	require.NotNil(t, p7)
	require.Equal(t, partition.PartitionSeq(0), p7.tbl.AppliedPartitionSeq())

	k := makeDirKey(t, 7, kvstore.KindValue, "seq", "d", "k")

	// Data write #1 -> PartitionSeq 1.
	_, err := p7.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("one")})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(1), p7.tbl.AppliedPartitionSeq())

	// Data write #2 -> PartitionSeq 2.
	_, err = p7.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("two")})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(2), p7.tbl.AppliedPartitionSeq())

	// Replicated Freeze control op MUST NOT create a PartitionSeq gap.
	fResp, err := g.FreezePartition(ctx, PartFreezeReq{PartitionID: 7, ExpectedEpoch: 1})
	require.NoError(t, err)
	require.True(t, fResp.Committed)
	require.Equal(t, partition.PartitionSeq(2), fResp.FrozenAtSeq)
	require.Equal(t, partition.PartitionSeq(2), p7.tbl.AppliedPartitionSeq())

	// Replicated Unfreeze control op MUST NOT create a PartitionSeq gap.
	uResp, err := g.UnfreezePartition(ctx, PartUnfreezeReq{PartitionID: 7, ExpectedEpoch: 1, NewEpoch: 2})
	require.NoError(t, err)
	require.True(t, uResp.Unfrozen)
	require.Equal(t, partition.PartitionSeq(2), p7.tbl.AppliedPartitionSeq())

	// Data write #3 -> PartitionSeq 3 (contiguous with 2, zero gaps!).
	_, err = p7.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("three")})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(3), p7.tbl.AppliedPartitionSeq())

	// Freeze again -> FrozenAtSeq == 3.
	fResp2, err := g.FreezePartition(ctx, PartFreezeReq{PartitionID: 7, ExpectedEpoch: 2})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(3), fResp2.FrozenAtSeq)
}

// TestKVGroupCatchupSnapshotMultiPartition verifies group-level catchup
// snapshot export (PinSnapshotWithHandle + ReadSnapshotChunkForPin) and restore
// (WipeForInstall + WriteSnapshotChunk + FinalizeSnapshotFile + ResetFromSnapshot)
// preserve ALL hosted partitions and their metadata (including Frozen state).
func TestKVGroupCatchupSnapshotMultiPartition(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			src, _, _ := openTestKVGroupPair(t, 30, usePebble, false, clk)
			dst, _, _ := openTestKVGroupPair(t, 30, usePebble, false, clk)

			tbl := makeKVGroupTestTable(30, 11, 12)
			require.NoError(t, src.SyncPartitionsFromTable(tbl))
			require.NoError(t, dst.SyncPartitionsFromTable(tbl))

			k11 := makeDirKey(t, 11, kvstore.KindValue, "snap", "d", "k11")
			k12 := makeDirKey(t, 12, kvstore.KindValue, "snap", "d", "k12")

			_, err := src.partition(11).tbl.Set(ctx, kvstore.SetReq{Key: k11, Value: []byte("val-11"), TTL: time.Hour})
			require.NoError(t, err)
			_, err = src.partition(12).tbl.Set(ctx, kvstore.SetReq{Key: k12, Value: []byte("val-12"), TTL: time.Hour})
			require.NoError(t, err)
			fResp, err := src.FreezePartition(ctx, PartFreezeReq{PartitionID: 12, ExpectedEpoch: 1})
			require.NoError(t, err)
			require.True(t, fResp.Committed)

			snapLSN := src.CommittedLSN()
			require.NoError(t, src.FlushForSnapshot(ctx, snapLSN, 0))

			pinID, pinnedLSN, files, unpin, err := src.PinSnapshotWithHandle(snapLSN)
			require.NoError(t, err)
			defer unpin()
			require.Equal(t, snapLSN, pinnedLSN)
			require.NotEmpty(t, files)

			// Seed stale data on dst before wiping.
			_, err = dst.partition(11).tbl.Set(ctx, kvstore.SetReq{Key: k11, Value: []byte("stale")})
			require.NoError(t, err)
			_, _, _, err = dst.Fence()
			require.NoError(t, err)
			require.NoError(t, dst.WipeForInstall())

			// Stream every snapshot file chunk from src to dst.
			buf := make([]byte, 64)
			for _, f := range files {
				var off int64
				for off < f.Size {
					n, readErr := src.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
					if n > 0 {
						require.NoError(t, dst.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(readErr, io.EOF) {
						break
					}
					require.NoError(t, readErr)
				}
				require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
			}

			_, _, snapHash, _ := src.WALState()
			require.NoError(t, dst.ResetFromSnapshot(1, snapLSN, snapHash))
			require.NoError(t, dst.SyncPartitionsFromTable(tbl))

			// Verify both partitions restored accurately with values and frozen metadata!
			_, v11, err := dst.partition(11).tbl.Get(ctx, k11, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("val-11"), v11)

			_, v12, err := dst.partition(12).tbl.Get(ctx, k12, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("val-12"), v12)

			st12, err := dst.PartitionStatus(ctx, PartStatusReq{PartitionID: 12})
			require.NoError(t, err)
			require.True(t, st12.Frozen, "frozen state must survive group catchup snapshot restore")
			require.Equal(t, fResp.FrozenAtSeq, st12.FrozenAtSeq)
		})
	}
}

// TestKVGroupFreezeDurabilityAcrossFailoverAndReadFencing verifies on a real
// RF3 cluster (mem and pebble) that:
//  1. FreezePartition quorum-commits via RecPartitionBatch control op.
//  2. Frozen partition rejects BOTH writes AND linearizable reads with ErrPartFrozen.
//  3. After primary failover, the newly elected primary preserves Frozen=true and
//     FrozenAtSeq=F and continues rejecting writes AND linearizable reads.
//  4. After UnfreezePartition on the new primary, reads and writes succeed again.
func TestKVGroupFreezeDurabilityAcrossFailoverAndReadFencing(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			tc := newKVTestCluster(t, kvClusterOpts{
				useMemEngine:    !usePebble,
				useMemTransport: !usePebble,
				numKVShards:     1,
				rf:              3,
			})
			defer tc.close()

			tbl := tc.coord.Table()
			sid := tbl.KVShardIDs[0]
			sr, ok := tbl.Shard(sid)
			require.True(t, ok)

			valKey := findHardeningKVKey(t, tbl, sid, kvstore.KindValue, "freeze_val", 0)
			row, _, ok := tbl.RouteKVKeyPartition(valKey)
			require.True(t, ok)

			// Seed initial value via Client.
			_, err := tc.client.KVSet(ctx, kvstore.SetReq{
				Key:   valKey,
				Value: []byte("before-freeze"),
				TTL:   time.Hour,
			})
			require.NoError(t, err)

			// Quorum-commit FreezePartition on primary.
			primaryNode := tc.nodes[sr.Primary]
			freezeResp, err := primaryNode.KVGroup(sid).FreezePartition(ctx, PartFreezeReq{
				PartitionID:   row.PartitionID,
				ExpectedEpoch: row.OwnershipEpoch,
			})
			require.NoError(t, err)
			require.True(t, freezeResp.Committed)
			require.Equal(t, partition.PartitionSeq(1), freezeResp.FrozenAtSeq)

			// Direct RPC to primary: BOTH write AND linearizable read MUST fail with ErrPartFrozen!
			hdr := ClientHeader{
				ShardID:        sid,
				Epoch:          sr.Epoch,
				TableVersion:   tbl.Version,
				PartitionID:    row.PartitionID,
				OwnershipEpoch: row.OwnershipEpoch,
			}
			getReqBytes, err := appendKVGetReq(nil, KVGetReq{Header: hdr, Key: valKey})
			require.NoError(t, err)
			_, respBytes, err := primaryNode.handleKVClientRPC(ctx, MsgKVGet, getReqBytes)
			require.NoError(t, err)
			getResp, err := DecodeKVGetResp(respBytes)
			require.NoError(t, err)
			require.ErrorIs(t, DecodeWireError(getResp.Err), ErrPartFrozen, "frozen partition must reject linearizable KVGet")

			setReqBytes, err := appendKVSetReq(nil, KVSetReq{Header: hdr, Key: valKey, Value: []byte("blocked")})
			require.NoError(t, err)
			_, respBytes, err = primaryNode.handleKVClientRPC(ctx, MsgKVSet, setReqBytes)
			require.NoError(t, err)
			setResp, err := DecodeKVSetResp(respBytes)
			require.NoError(t, err)
			require.ErrorIs(t, DecodeWireError(setResp.Err), ErrPartFrozen, "frozen partition must reject KVSet")

			// Transfer primaryship to an in-sync follower and verify freeze survives failover!
			var newPrimaryID string
			for _, peer := range sr.InSync {
				if peer != sr.Primary {
					newPrimaryID = peer
					break
				}
			}
			require.NotEmpty(t, newPrimaryID)
			toNodeRow, ok := tbl.Node(newPrimaryID)
			require.True(t, ok)
			_, err = tc.coord.Propose(ctx, Command{
				Type:            CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sr.Epoch,
				ExpectedTerm:    sr.Term,
				ProposerNodeID:  sr.Primary,
				ProposerBootID:  sr.PrimaryBootID,
				CandidateBootID: toNodeRow.BootID,
				FromNode:        sr.Primary,
				ToNode:          newPrimaryID,
			})
			require.NoError(t, err)

			require.Eventually(t, func() bool {
				for nid := range tc.nodes {
					_ = tc.nodes[nid].ReconcileTable(ctx, tc.coord.Table())
					_, _ = tc.nodes[nid].SendReport(ctx)
				}
				rep := tc.nodes[newPrimaryID].Replica(sid)
				return rep != nil && rep.Mode() == ModePrimary && rep.IsOpen()
			}, 10*time.Second, 20*time.Millisecond, "new primary did not open after transfer")

			newPrimaryNode := tc.nodes[newPrimaryID]
			st, err := newPrimaryNode.KVGroup(sid).PartitionStatus(ctx, PartStatusReq{PartitionID: row.PartitionID})
			require.NoError(t, err)
			require.True(t, st.Frozen, "FreezeDurabilityAcrossFailover: freeze must survive failover")
			require.Equal(t, freezeResp.FrozenAtSeq, st.FrozenAtSeq)

			// Verify new primary ALSO rejects both linearizable reads and writes with ErrPartFrozen!
			tbl2 := tc.coord.Table()
			sr2, _ := tbl2.Shard(sid)
			hdr2 := ClientHeader{
				ShardID:        sid,
				Epoch:          sr2.Epoch,
				TableVersion:   tbl2.Version,
				PartitionID:    row.PartitionID,
				OwnershipEpoch: row.OwnershipEpoch,
			}
			getReqBytes2, err := appendKVGetReq(nil, KVGetReq{Header: hdr2, Key: valKey})
			require.NoError(t, err)
			_, respBytes, err = newPrimaryNode.handleKVClientRPC(ctx, MsgKVGet, getReqBytes2)
			require.NoError(t, err)
			getResp, err = DecodeKVGetResp(respBytes)
			require.NoError(t, err)
			require.ErrorIs(t, DecodeWireError(getResp.Err), ErrPartFrozen, "new primary after failover must reject linearizable read on frozen partition")

			setReqBytes2, err := appendKVSetReq(nil, KVSetReq{Header: hdr2, Key: valKey, Value: []byte("blocked2")})
			require.NoError(t, err)
			_, respBytes, err = newPrimaryNode.handleKVClientRPC(ctx, MsgKVSet, setReqBytes2)
			require.NoError(t, err)
			setResp, err = DecodeKVSetResp(respBytes)
			require.NoError(t, err)
			require.ErrorIs(t, DecodeWireError(setResp.Err), ErrPartFrozen, "new primary after failover must reject write on frozen partition")

			// Unfreeze on new primary (bumping epoch to 2) and verify access works with epoch 2!
			unfreezeResp, err := newPrimaryNode.KVGroup(sid).UnfreezePartition(ctx, PartUnfreezeReq{
				PartitionID:   row.PartitionID,
				ExpectedEpoch: row.OwnershipEpoch,
				NewEpoch:      row.OwnershipEpoch + 1,
			})
			require.NoError(t, err)
			require.True(t, unfreezeResp.Unfrozen)

			// Old epoch 1 is now stale!
			_, _, err = newPrimaryNode.handleKVClientRPC(ctx, MsgKVGet, getReqBytes2)
			require.NoError(t, err)
			_, _, _, _, _, staleErr := newPrimaryNode.validateKVShardAccess(hdr2, valKey, false)
			require.ErrorIs(t, staleErr, ErrPartStaleEpoch)

			// New epoch 2 succeeds for both read and write!
			hdr3 := hdr2
			hdr3.OwnershipEpoch = row.OwnershipEpoch + 1
			getReqBytes3, err := appendKVGetReq(nil, KVGetReq{Header: hdr3, Key: valKey})
			require.NoError(t, err)
			_, respBytes, err = newPrimaryNode.handleKVClientRPC(ctx, MsgKVGet, getReqBytes3)
			require.NoError(t, err)
			getResp, err = DecodeKVGetResp(respBytes)
			require.NoError(t, err)
			require.NoError(t, DecodeWireError(getResp.Err))
			require.Equal(t, []byte("before-freeze"), getResp.Value)
		})
	}
}

// TestKVGroupRecheckKVReadRejectsConcurrentFreeze verifies LinearizableReadsFresh:
// if FreezePartition executes while a read is in flight (between validateKVShardAccess
// and recheckKVRead), recheckKVRead rejects the read with ErrPartFrozen even if
// the underlying table read returned nil or ErrNotFound.
func TestKVGroupRecheckKVReadRejectsConcurrentFreeze(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		useMemEngine:    true,
		useMemTransport: true,
		numKVShards:     1,
		rf:              3,
	})
	defer tc.close()

	tbl := tc.coord.Table()
	sid := tbl.KVShardIDs[0]
	sr, _ := tbl.Shard(sid)
	primary := tc.nodes[sr.Primary]

	key := findHardeningKVKey(t, tbl, sid, kvstore.KindValue, "race_read", 0)
	row, _, ok := tbl.RouteKVKeyPartition(key)
	require.True(t, ok)

	hdr := ClientHeader{
		ShardID:        sid,
		Epoch:          sr.Epoch,
		TableVersion:   tbl.Version,
		PartitionID:    row.PartitionID,
		OwnershipEpoch: row.OwnershipEpoch,
	}

	// Step 1: Validate read before freeze (captures termBefore + readTok).
	ms, part, readTok, _, termBefore, err := primary.validateKVShardAccess(hdr, key, false)
	require.NoError(t, err)

	// Step 2: Concurrent FreezePartition runs while read is in flight!
	fResp, err := primary.KVGroup(sid).FreezePartition(ctx, PartFreezeReq{
		PartitionID:   row.PartitionID,
		ExpectedEpoch: row.OwnershipEpoch,
	})
	require.NoError(t, err)
	require.True(t, fResp.Committed)

	// Step 3: recheckKVRead MUST reject both nil and ErrNotFound with ErrPartFrozen!
	require.ErrorIs(t, primary.recheckKVRead(ms, part, termBefore, readTok, nil), ErrPartFrozen)
	require.ErrorIs(t, primary.recheckKVRead(ms, part, termBefore, readTok, kvstore.ErrNotFound), ErrPartFrozen)
}

// TestKVGroupPartitionMigrationPrimitives tests all 9 per-partition live
// migration methods end-to-end across two independent KVGroups (src -> dst),
// including chunked snapshot transfer, contiguous tail replication, WAL-reclaim
// ErrNeedCatchup detection, FreezePartition, CP-verified ActivatePartition with
// Step 6 write-fencing, and ReclaimPartition.
func TestKVGroupPartitionMigrationPrimitives(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	src, srcWAL, _ := openTestKVGroupPair(t, 41, true, false, clk)
	dst, _, _ := openTestKVGroupPair(t, 42, true, false, clk)

	const partID = partition.PartitionID(9)
	require.NoError(t, src.SyncPartitionsFromTable(makeKVGroupTestTable(41, partID)))

	// Write 3 keys before snapshot cut (PartitionSeq 1..3).
	for i := 1; i <= 3; i++ {
		k := makeDirKey(t, 9, kvstore.KindValue, "mig", "d", fmt.Sprintf("k%d", i))
		_, err := src.partition(partID).tbl.Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: bytes.Repeat([]byte{byte('0' + i)}, 128),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}

	// 1. Stream partition snapshot chunks from src to dst.
	var (
		snapID    uint64
		cursor    []byte
		snapSeq   partition.PartitionSeq
		snapEpoch partition.OwnershipEpoch
	)
	for {
		readResp, err := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			GroupID:        41,
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         snapID,
			Cursor:         cursor,
			MaxBytes:       128,
		})
		require.NoError(t, err)
		snapID = readResp.SnapID
		snapSeq = readResp.SnapSeq
		snapEpoch = readResp.OwnershipEpoch
		cursor = readResp.NextCursor

		instResp, err := dst.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			GroupID:       42,
			PartitionID:   partID,
			ExpectedEpoch: snapEpoch,
			SnapID:        snapID,
			SnapSeq:       snapSeq,
			Entries:       readResp.Entries,
			Final:         readResp.Done,
		})
		require.NoError(t, err)
		if readResp.Done {
			require.True(t, instResp.SnapInstalled)
			require.Equal(t, snapSeq, instResp.DurableSeq)
			break
		}
	}
	require.Equal(t, partition.PartitionSeq(3), snapSeq)

	// 2. Write 2 more keys on src after snapshot cut (PartitionSeq 4..5).
	for i := 4; i <= 5; i++ {
		k := makeDirKey(t, 9, kvstore.KindValue, "mig", "d", fmt.Sprintf("k%d", i))
		_, err := src.partition(partID).tbl.Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte(fmt.Sprintf("tail-%d", i)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}

	// 3. FetchPartitionTail + InstallPartitionTail brings dst from seq 3 -> 5.
	tailResp, err := src.FetchPartitionTail(ctx, PartTailFetchReq{
		GroupID:        41,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       snapSeq,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.Len(t, tailResp.Batches, 2)
	require.Equal(t, partition.PartitionSeq(4), tailResp.Batches[0].FirstSeq)
	require.Equal(t, partition.PartitionSeq(5), tailResp.Batches[1].FirstSeq)
	require.False(t, tailResp.Frozen)

	// Non-contiguous FirstSeq must be rejected!
	_, err = dst.InstallPartitionTail(ctx, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: snapEpoch,
		Batches:       []PartTailBatch{tailResp.Batches[1]}, // skips seq 4!
	})
	require.ErrorIs(t, err, ErrPartSeqGap)

	instTailResp, err := dst.InstallPartitionTail(ctx, PartTailInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: snapEpoch,
		Batches:       tailResp.Batches,
	})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(5), instTailResp.DurableSeq)

	// 4. Freeze source, write final batch check, fetch tail reports Frozen=true.
	freezeResp, err := src.FreezePartition(ctx, PartFreezeReq{
		PartitionID:   partID,
		ExpectedEpoch: 1,
	})
	require.NoError(t, err)
	require.True(t, freezeResp.Committed)
	require.Equal(t, partition.PartitionSeq(5), freezeResp.FrozenAtSeq)

	tailAfterFreeze, err := src.FetchPartitionTail(ctx, PartTailFetchReq{
		GroupID:        41,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       5,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.Empty(t, tailAfterFreeze.Batches)
	require.True(t, tailAfterFreeze.Frozen)
	require.Equal(t, partition.PartitionSeq(5), tailAfterFreeze.FrozenAtSeq)

	// 5. Activate destination: cpVerify error blocks activation (hard CP-epoch fence).
	_, err = dst.ActivatePartition(ctx, PartActivateReq{
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: 5,
	}, func() error { return errors.New("cp epoch not committed") })
	require.Error(t, err)

	// Activate with valid cpVerify succeeds, but Step 6 write-fencing blocks
	// access until SyncPartitionsFromTable observes OwnerActivated == true!
	actResp, err := dst.ActivatePartition(ctx, PartActivateReq{
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: 5,
	}, func() error { return nil })
	require.NoError(t, err)
	require.True(t, actResp.Activated)

	_, _, err = dst.PartitionForAccess(partID, 2, true)
	require.ErrorIs(t, err, ErrPartFutureEpoch, "Step 6 write-fencing must block until CP OwnerActivated==true")

	// Sync table with OwnerActivated == true lifts Step 6 write-fencing!
	dstTbl := makeKVGroupTestTable(42, partID)
	row := dstTbl.Partitions[partID]
	row.OwnershipEpoch = 2
	row.OwnerActivated = true
	dstTbl.Partitions[partID] = row
	require.NoError(t, dst.SyncPartitionsFromTable(dstTbl))

	dstPart, _, err := dst.PartitionForAccess(partID, 2, true)
	require.NoError(t, err)

	// All 5 migrated keys exist on dst, and next write gets PartitionSeq == 6!
	for i := 1; i <= 5; i++ {
		k := makeDirKey(t, 9, kvstore.KindValue, "mig", "d", fmt.Sprintf("k%d", i))
		_, val, getErr := dstPart.tbl.Get(ctx, k, nil)
		require.NoError(t, getErr)
		require.NotEmpty(t, val)
	}
	k6 := makeDirKey(t, 9, kvstore.KindValue, "mig", "d", "k6")
	_, err = dstPart.tbl.Set(ctx, kvstore.SetReq{Key: k6, Value: []byte("post-cutover")})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(6), dstPart.tbl.AppliedPartitionSeq())

	// 6. Verify WAL-reclaim gap triggers ErrNeedCatchup on FetchPartitionTail!
	require.NoError(t, srcWAL.SealActiveSegment())
	_, err = src.flushDBContext(ctx)
	require.NoError(t, err)
	require.NoError(t, src.ReclaimWALContext(ctx))
	_, err = src.walCoord.Reclaim(0)
	require.NoError(t, err)
	_, err = src.FetchPartitionTail(ctx, PartTailFetchReq{
		GroupID:        41,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       0,
		MaxBytes:       1 << 20,
	})
	require.ErrorIs(t, err, ErrNeedCatchup, "reclaimed WAL past AfterSeq must return ErrNeedCatchup")

	// 7. ReclaimPartition on source: reject ReclaimBelowEpoch <= localEpoch, accept > localEpoch.
	_, err = src.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       partID,
		ReclaimBelowEpoch: 1,
	})
	require.ErrorIs(t, err, ErrPartStaleEpoch)

	recResp, err := src.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       partID,
		ReclaimBelowEpoch: 2,
	})
	require.NoError(t, err)
	require.True(t, recResp.Reclaimed)
	_, _, err = src.PartitionForAccess(partID, 1, false)
	require.True(t, errors.Is(err, ErrPartReclaimed) || errors.Is(err, ErrPartNotFound),
		"expected ErrPartReclaimed or ErrPartNotFound after reclaim, got %v", err)
}

// TestKVClientPartitionRedirectsAndRetries verifies that Client retries cleanly
// on PartitionMovedError (immediate redirect with table refresh), ErrPartFrozen,
// ErrPartStaleEpoch, and ErrPartFutureEpoch, converging once cutover completes.
func TestKVClientPartitionRedirectsAndRetries(t *testing.T) {
	ctx := context.Background()

	t.Run("PartitionMovedError_refreshes_and_redirects", func(t *testing.T) {
		_, tblV1 := newTestKVCoord(t, 2)
		k := testKVKey(t, kvstore.KindValue, 11, "ns", "part_moved")
		row1, sr1, ok := tblV1.RouteKVKeyPartition(k)
		require.True(t, ok)

		var otherShardID uint32
		for _, id := range tblV1.KVShardIDs {
			if id != sr1.ShardID {
				otherShardID = id
				break
			}
		}
		tblV2 := tblV1.Clone()
		tblV2.Version = tblV1.Version + 1
		row2 := row1
		row2.OwnerGroupID = otherShardID
		row2.OwnershipEpoch = row1.OwnershipEpoch + 1
		tblV2.Partitions[row2.PartitionID] = row2
		tblV2.KVSlots.SetSlotsMatching(tblV2.KVSlotPartitions, uint32(row2.PartitionID), otherShardID)
		sr2 := tblV2.Shards[otherShardID]
		node2, _ := tblV2.Node(sr2.Primary)

		var calls atomic.Int32
		tr := &mockKVTransport{
			handler: func(_ context.Context, addr string, msgID uint8, payload []byte, _ bool) (uint8, []byte, error) {
				if msgID == MsgGetTableReq {
					b, err := EncodeGetTableResp(tblV2, "addr-n1", nil)
					return MsgGetTableResp, b, err
				}
				n := calls.Add(1)
				req, err := DecodeKVGetReq(payload)
				require.NoError(t, err)
				if n == 1 {
					require.Equal(t, row1.PartitionID, req.Header.PartitionID)
					require.Equal(t, row1.OwnershipEpoch, req.Header.OwnershipEpoch)
					pme := &PartitionMovedError{
						PartitionID:    row2.PartitionID,
						OwnerGroupID:   row2.OwnerGroupID,
						OwnershipEpoch: row2.OwnershipEpoch,
						PrimaryAddr:    node2.Addr,
					}
					b, err := EncodeKVGetResp(KVGetResp{Err: EncodeWireError(pme)})
					return MsgKVGet, b, err
				}
				require.Equal(t, otherShardID, req.Header.ShardID)
				require.Equal(t, row2.PartitionID, req.Header.PartitionID)
				require.Equal(t, row2.OwnershipEpoch, req.Header.OwnershipEpoch)
				require.Equal(t, node2.Addr, addr)
				b, err := EncodeKVGetResp(KVGetResp{
					Meta:  kvstore.Meta{Version: 5, ValueLen: 2},
					Value: []byte("ok"),
				})
				return MsgKVGet, b, err
			},
		}

		client, err := NewClient(ClientConfig{
			Transport:    tr,
			Seeds:        []string{"addr-n1"},
			MaxRetries:   4,
			RetryBackoff: time.Millisecond,
		})
		require.NoError(t, err)
		client.storeTableIfNewer(tblV1)

		meta, val, err := client.KVGet(ctx, k)
		require.NoError(t, err)
		require.Equal(t, uint64(5), meta.Version)
		require.Equal(t, []byte("ok"), val)
		require.Equal(t, int32(2), calls.Load())
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "ErrPartFrozen", err: ErrPartFrozen},
		{name: "ErrPartStaleEpoch", err: ErrPartStaleEpoch},
		{name: "ErrPartFutureEpoch", err: ErrPartFutureEpoch},
	} {
		t.Run(tc.name+"_retries_until_ready", func(t *testing.T) {
			_, tbl := newTestKVCoord(t, 1)
			k := testKVKey(t, kvstore.KindValue, 12, "ns", "retry_"+tc.name)
			var calls atomic.Int32
			tr := &mockKVTransport{
				handler: func(_ context.Context, _ string, msgID uint8, payload []byte, _ bool) (uint8, []byte, error) {
					if msgID == MsgGetTableReq {
						b, err := EncodeGetTableResp(tbl, "addr-n1", nil)
						return MsgGetTableResp, b, err
					}
					if calls.Add(1) <= 2 {
						b, err := EncodeKVSetResp(KVSetResp{Err: EncodeWireError(tc.err)})
						return MsgKVSet, b, err
					}
					b, err := EncodeKVSetResp(KVSetResp{Meta: kvstore.Meta{Version: 3}})
					return MsgKVSet, b, err
				},
			}
			client, err := NewClient(ClientConfig{
				Transport:    tr,
				Seeds:        []string{"addr-n1"},
				MaxRetries:   5,
				RetryBackoff: time.Millisecond,
			})
			require.NoError(t, err)
			client.storeTableIfNewer(tbl)

			meta, err := client.KVSet(ctx, kvstore.SetReq{Key: k, Value: []byte("v")})
			require.NoError(t, err)
			require.Equal(t, uint64(3), meta.Version)
			require.Equal(t, int32(3), calls.Load())
		})
	}
}

// TestKVGroupNodePebblePoolOnDiskLifecycle verifies that a Node with DataDir
// opens ONE node-wide pebblepool-kv under <DataDir>/kvpool, mounts multiple
// KVGroups sharing that pool, persists across restart, and closes cleanly.
func TestKVGroupNodePebblePoolOnDiskLifecycle(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, Command{
		Type:        CmdInit,
		Nodes:       []NodeRow{{ID: "n1", Addr: "n1:9001", AZ: "az-a", BootID: "b1", Voter: true}},
		RF:          1,
		NumKVShards: 3,
	})
	require.NoError(t, err)

	openNode := func(bootID string) *Node {
		n, err := NewNode(NodeConfig{
			NodeID:               "n1",
			Addr:                 "n1:9001",
			AZ:                   "az-a",
			BootID:               bootID,
			DataDir:              dataDir,
			Clock:                clk,
			Coordinator:          coord,
			KeyTTL:               time.Hour,
			ClaimTTL:             30 * time.Second,
			KVPebblePoolDBs:      2,
			KVCacheBytes:         128 << 20,
			KVMinBlockCacheBytes: 16 << 20,
			KVMemTableBytes:      4 << 20,
		})
		require.NoError(t, err)
		require.NoError(t, n.Start(ctx))
		require.NoError(t, n.ReconcileTable(ctx, coord.Table()))
		_, err = n.SendReport(ctx)
		require.NoError(t, err)
		return n
	}

	n1 := openNode("b1")
	require.NotNil(t, n1.kvPool)
	require.Equal(t, 2, n1.kvPool.NumDBs())
	require.DirExists(t, filepath.Join(dataDir, "kvpool", "db-0"))
	require.DirExists(t, filepath.Join(dataDir, "kvpool", "db-1"))

	tbl := coord.Table()
	require.Len(t, tbl.KVShardIDs, 3)
	key := findHardeningKVKey(t, tbl, tbl.KVShardIDs[0], kvstore.KindValue, "persist", 0)
	row, _, ok := tbl.RouteKVKeyPartition(key)
	require.True(t, ok)

	_, err = n1.KVGroup(tbl.KVShardIDs[0]).TableForPartition(row.PartitionID).Set(ctx, kvstore.SetReq{
		Key:   key,
		Value: []byte("durable-in-pebblepool"),
		TTL:   time.Hour,
	})
	require.NoError(t, err)
	require.NoError(t, n1.PersistKVCommitsNow())
	require.NoError(t, n1.KVGroup(tbl.KVShardIDs[0]).FlushPendingReplicatedContext(ctx))
	_, err = n1.KVGroup(tbl.KVShardIDs[0]).flushDBContext(ctx)
	require.NoError(t, err)
	require.NoError(t, n1.Close())

	// Reopen node on the same DataDir and verify key survived cleanly in pebblepool-kv.
	n2 := openNode("b2")
	defer func() { require.NoError(t, n2.Close()) }()
	_, got, err := n2.KVGroup(tbl.KVShardIDs[0]).TableForPartition(row.PartitionID).Get(ctx, key, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("durable-in-pebblepool"), got)
}

// =============================================================================
// Adversarial & TLA+ Audit Regression Tests (P0-1 .. P0-8, P1-1 .. P1-8)
// =============================================================================

// TestKVGroupP0_1_FollowerSnapInstallFailsClosedAndRecoversViaCatchup verifies
// that a follower receiving kvPartOpSnapInstall for a non-empty snapshot WITHOUT
// locally imported keys fails closed with ErrNeedCatchup (never ACKing an empty
// partition) and recovers 100% of imported keys via group catchup.
func TestKVGroupP0_1_FollowerSnapInstallFailsClosedAndRecoversViaCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	src, _, _ := openTestKVGroupPair(t, 101, true, false, clk)
	pri, priWAL, _ := openTestKVGroupPair(t, 102, true, false, clk)
	fol, _, _ := openTestKVGroupPair(t, 102, true, false, clk)

	const partID = partition.PartitionID(7)
	require.NoError(t, src.SyncPartitionsFromTable(makeKVGroupTestTable(101, partID)))

	// Write 3 keys on source (PartitionSeq 1..3).
	keys := make([]kvstore.Key, 3)
	for i := range 3 {
		keys[i] = makeDirKey(t, 7, kvstore.KindValue, "p01", "d", fmt.Sprintf("k%d", i+1))
		_, err := src.partition(partID).tbl.Set(ctx, kvstore.SetReq{
			Key:   keys[i],
			Value: []byte(fmt.Sprintf("v-%d", i+1)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}

	readResp, err := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.True(t, readResp.Done)
	require.Equal(t, partition.PartitionSeq(3), readResp.SnapSeq)

	// Primary imports snapshot locally and commits kvPartOpSnapInstall in its WAL.
	instResp, err := pri.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 2,
		SnapID:        readResp.SnapID,
		SnapSeq:       readResp.SnapSeq,
		Entries:       readResp.Entries,
		Final:         true,
	})
	require.NoError(t, err)
	require.True(t, instResp.SnapInstalled)

	// Extract primary's WAL records and feed them directly to follower.
	var recs []wal.Record
	err = priWAL.ReplayShardRangeContext(ctx, 102, 1, pri.CommittedLSN(), wal.ReplayLimits{}, func(rec wal.Record) error {
		recs = append(recs, rec)
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, recs)

	// Follower does NOT have the snapshot keys locally: StageReplicated MUST fail
	// closed with ErrNeedCatchup instead of silently stamping AppliedPartitionSeq=3!
	_, err = fol.StageReplicated(recs)
	require.ErrorIs(t, err, ErrNeedCatchup)
	require.Nil(t, fol.partition(partID))

	// Now catch up follower from primary via group snapshot.
	require.NoError(t, pri.FlushForSnapshot(ctx, pri.CommittedLSN(), 0))
	pinID, snapLSN, files, unpin, err := pri.PinSnapshotWithHandle(pri.CommittedLSN())
	require.NoError(t, err)
	defer unpin()

	require.NoError(t, fol.WipeForInstall())
	for _, f := range files {
		buf := make([]byte, 4096)
		var off int64
		for {
			n, rerr := pri.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if n > 0 {
				require.NoError(t, fol.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			require.NoError(t, rerr)
		}
		require.NoError(t, fol.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	_, _, snapHash, _ := pri.WALState()
	require.NoError(t, fol.ResetFromSnapshot(1, snapLSN, snapHash))

	// Verify follower recovered ALL 3 imported keys and remains staging (active=false).
	folPart := fol.partition(partID)
	require.NotNil(t, folPart)
	st, err := fol.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.False(t, st.Active, "staging partition must stay inactive after group catchup")
	require.True(t, st.SnapInstalled)
	require.Equal(t, partition.PartitionSeq(3), st.DurableSeq)
	for i, k := range keys {
		_, got, gerr := folPart.tbl.Get(ctx, k, nil)
		require.NoError(t, gerr)
		require.Equal(t, []byte(fmt.Sprintf("v-%d", i+1)), got)
	}
}

// TestKVGroupP0_2_ActivateDoesNotRegressPartSeqUnderDeferEngineApply verifies
// that deferred background Apply of kvPartOpActivate(expectedSeq=5) NEVER
// regresses Table.partSeq backwards after client writes already claimed seq 6, 7.
func TestKVGroupP0_2_ActivateDoesNotRegressPartSeqUnderDeferEngineApply(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 103, true, true, clk) // DeferEngineApply = true!

	const partID = partition.PartitionID(8)
	// Import snapshot at SnapSeq=5.
	_, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 2,
		SnapID:        1,
		SnapSeq:       5,
		Entries:       nil,
		Final:         true,
	})
	require.NoError(t, err)

	// Activate at Epoch=2, ExpectedSeq=5 (deferred in applyQueue; not applied to Pebble yet).
	_, err = g.ActivatePartition(ctx, PartActivateReq{
		PartitionID: partID,
		Epoch:       2,
		ExpectedSeq: 5,
	}, nil)
	require.NoError(t, err)

	tbl := makeKVGroupTestTable(103, partID)
	row := tbl.Partitions[partID]
	row.OwnershipEpoch = 2
	row.OwnerActivated = true
	tbl.Partitions[partID] = row
	require.NoError(t, g.SyncPartitionsFromTable(tbl))

	// Write seq 6 and 7 BEFORE background Apply drains kvPartOpActivate(5).
	k6 := makeDirKey(t, 8, kvstore.KindValue, "p02", "d", "k6")
	k7 := makeDirKey(t, 8, kvstore.KindValue, "p02", "d", "k7")
	k8 := makeDirKey(t, 8, kvstore.KindValue, "p02", "d", "k8")
	_, err = g.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: k6, Value: []byte("v6"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = g.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: k7, Value: []byte("v7"), TTL: time.Hour})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(7), g.partition(partID).tbl.LastPartitionSeq())

	// Drain deferred Apply (executes kvPartOpActivate(expectedSeq=5) and data seq=6, 7).
	require.NoError(t, g.PersistAndApplyCommitted())
	require.Equal(t, partition.PartitionSeq(7), g.partition(partID).tbl.LastPartitionSeq())

	// Next write MUST get PartitionSeq == 8 (not 6!).
	_, err = g.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: k8, Value: []byte("v8"), TTL: time.Hour})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(8), g.partition(partID).tbl.LastPartitionSeq())
	require.NoError(t, g.PersistAndApplyCommitted())
	require.Equal(t, partition.PartitionSeq(8), g.partition(partID).tbl.AppliedPartitionSeq())
}

// TestKVGroupP0_3_BounceBackCrashReopenWALReplay verifies G1 -> G2 -> G1
// bounce-back crash recovery when the WAL still retains Epoch-1 data, Freeze(1),
// and Reclaim(2) records prior to Epoch-3 snapshot import, Activate(3), and writes.
func TestKVGroupP0_3_BounceBackCrashReopenWALReplay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const groupID = uint32(104)
	const partID = partition.PartitionID(15)

	wfs := sim.NewSimFS(sim.NewRand(10401))
	pfs := vfs.NewMem()
	metaFS := sim.NewSimFS(sim.NewRand(10402))

	openStack := func() (*KVGroup, *wal.WAL, *wal.NodeWALCoordinator, *pebblepool.Pool) {
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		g, err := OpenKVGroup(KVGroupConfig{
			GroupID:     groupID,
			NodeID:      "n1",
			Clock:       clk,
			WALCoord:    wc,
			WAL:         w,
			PebbleDB:    pool.DBForGroup(groupID),
			PebbleFS:    pfs,
			SnapshotDir: "shard-104/kv",
			MetaFS:      metaFS,
		})
		require.NoError(t, err)
		return g, w, wc, pool
	}

	g1, w1, wc1, pool1 := openStack()
	require.NoError(t, g1.SyncPartitionsFromTable(makeKVGroupTestTable(groupID, partID)))

	// Epoch 1 on G1: write 2 keys, Freeze(1), Reclaim(<2).
	kOld := makeDirKey(t, 15, kvstore.KindValue, "bb", "d", "old")
	_, err := g1.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: kOld, Value: []byte("ep1"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = g1.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
	require.NoError(t, err)
	_, err = g1.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
	require.NoError(t, err)
	require.Nil(t, g1.partition(partID))

	// Bounce back to G1 at Epoch 3: import snapshot (with a valid encoded KV entry at SnapSeq=5)
	// exported from a source group so keys/format match kvpool 1:1.
	src, _, _ := openTestKVGroupPair(t, 199, true, false, clk)
	require.NoError(t, src.SyncPartitionsFromTable(makeKVGroupTestTable(199, partID)))
	kSnap := makeDirKey(t, 15, kvstore.KindValue, "bb", "d", "snap")
	_, err = src.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: kSnap, Value: []byte("ep3-snap"), TTL: time.Hour})
	require.NoError(t, err)
	snapChunk, err := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{PartitionID: partID, OwnershipEpoch: 1})
	require.NoError(t, err)

	_, err = g1.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 3,
		SnapID:        1,
		SnapSeq:       5,
		Entries:       snapChunk.Entries,
		Final:         true,
	})
	require.NoError(t, err)
	_, err = g1.ActivatePartition(ctx, PartActivateReq{PartitionID: partID, Epoch: 3, ExpectedSeq: 5}, nil)
	require.NoError(t, err)

	tbl3 := makeKVGroupTestTable(groupID, partID)
	r3 := tbl3.Partitions[partID]
	r3.OwnershipEpoch = 3
	r3.OwnerActivated = true
	tbl3.Partitions[partID] = r3
	require.NoError(t, g1.SyncPartitionsFromTable(tbl3))

	kPost := makeDirKey(t, 15, kvstore.KindValue, "bb", "d", "post")
	_, err = g1.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: kPost, Value: []byte("ep3-post"), TTL: time.Hour})
	require.NoError(t, err)

	// Force [0x00][groupID] back to 0 before closing to simulate a crash where
	// the entire WAL from LSN 1 (including Epoch-1 writes, Freeze(1), Reclaim(2),
	// SnapInstall(3), Activate(3), Epoch-3 write) must replay against Epoch-3 disk state!
	require.NoError(t, pool1.DBForGroup(groupID).SetGroupAppliedLSN(groupID, 0))
	require.NoError(t, pool1.DBForGroup(groupID).FlushContext(ctx))
	require.NoError(t, g1.Close())
	require.NoError(t, wc1.Close())
	require.NoError(t, w1.Close())
	require.NoError(t, pool1.Close())

	// Reopen from scratch: full WAL replay MUST succeed without sequence mismatch
	// and MUST NOT re-apply stale Epoch-1 Freeze/Reclaim onto Epoch-3!
	g2, w2, wc2, pool2 := openStack()
	defer func() {
		_ = g2.Close()
		_ = wc2.Close()
		_ = w2.Close()
		_ = pool2.Close()
	}()
	require.NoError(t, g2.SyncPartitionsFromTable(tbl3))

	st, err := g2.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.Equal(t, partition.OwnershipEpoch(3), st.LocalEpoch)
	require.True(t, st.Active)
	require.False(t, st.Frozen)
	require.False(t, st.Reclaimed)

	_, vSnap, err := g2.partition(partID).tbl.Get(ctx, kSnap, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("ep3-snap"), vSnap)
	_, vPost, err := g2.partition(partID).tbl.Get(ctx, kPost, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("ep3-post"), vPost)
}

// TestKVGroupP0_4_StagingAddAdvancesFloorAndTruncateRollsBack verifies that
// kvGroupStaging.Add advances the staged PartitionSeq floor on kvPartOpActivate
// so a following data record (FirstSeq=6) admits and stages cleanly, and
// Truncate(0) rolls the staged floor back to AppliedPartitionSeq.
func TestKVGroupP0_4_StagingAddAdvancesFloorAndTruncateRollsBack(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	fol, _, _ := openTestKVGroupPair(t, 105, true, true, clk)
	const partID = partition.PartitionID(21)

	// Pre-stage local snapshot at seq=5 so P0-1 Activate(expectedSeq=5) seq guard is satisfied.
	_, err := fol.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       105,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        1,
		SnapSeq:       5,
		Final:         true,
	})
	require.NoError(t, err)

	actPayload, err := partgroup.EncodeControlEnvelope(partID, 2, 5, partControlOp{
		Op:          partOpActivate,
		Epoch:       2,
		ExpectedSeq: 5,
	}, false)
	require.NoError(t, err)

	k6 := makeDirKey(t, 21, kvstore.KindValue, "p04", "d", "k6")
	mutRaw := kvengine.AppendMutation(nil, kvengine.Mutation{
		Op:    kvengine.OpPut,
		Key:   k6,
		Meta:  kvstore.Meta{Version: 1, ExpiresAtMS: clk.Now().Add(time.Hour).UnixMilli(), ValueLen: 4},
		Value: []byte("seq6"),
	})
	dataPayload, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    partID,
		OwnershipEpoch: 2,
		FirstSeq:       6,
		BatchCount:     1,
		Payload:        mutRaw,
	})
	require.NoError(t, err)

	// Admit both together in one batch: Activate(5) followed by Data(FirstSeq=6).
	admitted, err := fol.staging.Admit([]shard.AdmitItem{
		{Kind: shard.AdmitEngineRecord, LSN: 1, Payload: actPayload},
		{Kind: shard.AdmitEngineRecord, LSN: 2, Payload: dataPayload},
	})
	require.NoError(t, err)
	require.True(t, admitted)

	// Add both in sequence: Add(Activate(5)) + Add(Data(FirstSeq=6)) advances staged partSeq to 6!
	require.NoError(t, fol.staging.Add(1, actPayload))
	require.NoError(t, fol.staging.Add(2, dataPayload))
	require.Equal(t, partition.PartitionSeq(6), fol.partition(partID).tbl.LastPartitionSeq())

	// Truncate(0) before commit MUST roll staged partSeq back to AppliedPartitionSeq (5)!
	fol.staging.Truncate(0)
	require.Equal(t, partition.PartitionSeq(5), fol.partition(partID).tbl.LastPartitionSeq())
}

// TestKVGroupP0_5_InstallPartitionTailGuardsAndConcurrentWrites verifies:
// (1) InstallPartitionTail rejects active/frozen partitions;
// (2) malformed mutation payloads fail BEFORE WAL staging;
// (3) concurrent sibling-partition writes + InstallPartitionTail never deadlock.
func TestKVGroupP0_5_InstallPartitionTailGuardsAndConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 106, true, true, clk)

	const activePart = partition.PartitionID(30)
	const stagingPart = partition.PartitionID(31)
	require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(106, activePart)))

	// Install empty staging partition at epoch 2.
	_, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   stagingPart,
		ExpectedEpoch: 2,
		SnapID:        1,
		SnapSeq:       0,
		Final:         true,
	})
	require.NoError(t, err)

	makeBatch := func(seq partition.PartitionSeq, k kvstore.Key, val string) PartTailBatch {
		raw := kvengine.AppendMutation(nil, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: uint64(seq), ExpiresAtMS: clk.Now().Add(time.Hour).UnixMilli(), ValueLen: uint32(len(val))},
			Value: []byte(val),
		})
		return PartTailBatch{FirstSeq: seq, BatchCount: 1, Payload: raw}
	}

	// (1) Active partition MUST reject InstallPartitionTail with ErrPartStaleEpoch.
	kAct := makeDirKey(t, 30, kvstore.KindValue, "p05", "d", "a1")
	_, err = g.InstallPartitionTail(ctx, PartTailInstallReq{
		PartitionID:   activePart,
		ExpectedEpoch: 1,
		Batches:       []PartTailBatch{makeBatch(1, kAct, "nope")},
	})
	require.ErrorIs(t, err, ErrPartStaleEpoch)

	// (2) Invalid mutation payload MUST fail BEFORE staging to WAL (stagedLSN unchanged).
	_, _, stagedBefore, _ := g.WALState()
	_, err = g.InstallPartitionTail(ctx, PartTailInstallReq{
		PartitionID:   stagingPart,
		ExpectedEpoch: 2,
		Batches: []PartTailBatch{{
			FirstSeq:   1,
			BatchCount: 1,
			Payload:    []byte{0x01, 0xFF}, // truncated invalid mutation payload
		}},
	})
	require.Error(t, err)
	_, _, stagedAfter, _ := g.WALState()
	require.Equal(t, stagedBefore, stagedAfter, "malformed tail batch must not advance WAL stagedLSN")

	// (3) Concurrent sibling writes on activePart + InstallPartitionTail on stagingPart
	// must complete cleanly with zero AB-BA deadlock under -race and -tags=lockrank.
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 25 {
			k := makeDirKey(t, 30, kvstore.KindValue, "p05", "sib", fmt.Sprintf("k%d", i))
			if _, werr := g.partition(activePart).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("sib"), TTL: time.Hour}); werr != nil {
				errCh <- werr
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 1; i <= 25; i++ {
			k := makeDirKey(t, 31, kvstore.KindValue, "p05", "tail", fmt.Sprintf("k%d", i))
			if _, terr := g.InstallPartitionTail(ctx, PartTailInstallReq{
				PartitionID:   stagingPart,
				ExpectedEpoch: 2,
				Batches:       []PartTailBatch{makeBatch(partition.PartitionSeq(i), k, fmt.Sprintf("t%d", i))},
			}); terr != nil {
				errCh <- terr
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for cerr := range errCh {
		require.NoError(t, cerr)
	}
	require.NoError(t, g.PersistAndApplyCommitted())
	require.Equal(t, partition.PartitionSeq(25), g.partition(stagingPart).tbl.AppliedPartitionSeq())
}

// TestKVGroupP0_6_ReclaimedPartitionNeverResurrectedByStaleTable verifies that
// a stale ReconcileTable/SyncPartitionsFromTable (both in-memory and after
// crash-reopen!) NEVER resurrects a partition reclaimed below epoch 2.
func TestKVGroupP0_6_ReclaimedPartitionNeverResurrectedByStaleTable(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const groupID = uint32(107)
	const partID = partition.PartitionID(40)

	wfs := sim.NewSimFS(sim.NewRand(10701))
	pfs := vfs.NewMem()

	openG := func() (*KVGroup, *wal.WAL, *wal.NodeWALCoordinator, *pebblepool.Pool) {
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		g, err := OpenKVGroup(KVGroupConfig{
			GroupID:     groupID,
			NodeID:      "n1",
			Clock:       clk,
			WALCoord:    wc,
			WAL:         w,
			PebbleDB:    pool.DBForGroup(groupID),
			PebbleFS:    pfs,
			SnapshotDir: "shard-107/kv",
		})
		require.NoError(t, err)
		return g, w, wc, pool
	}

	staleTbl := makeKVGroupTestTable(groupID, partID) // OwnershipEpoch == 1

	g1, w1, wc1, pool1 := openG()
	require.NoError(t, g1.SyncPartitionsFromTable(staleTbl))
	require.NotNil(t, g1.partition(partID))

	_, err := g1.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
	require.NoError(t, err)
	require.Nil(t, g1.partition(partID))

	// Stale table sync in-memory MUST NOT resurrect partID at epoch 1.
	require.NoError(t, g1.SyncPartitionsFromTable(staleTbl))
	require.Nil(t, g1.partition(partID))

	require.NoError(t, g1.Close())
	require.NoError(t, wc1.Close())
	require.NoError(t, w1.Close())
	require.NoError(t, pool1.Close())

	// Reopen from disk and feed stale table again: durable ReclaimedBelowEpoch=2
	// MUST STILL block resurrection!
	g2, w2, wc2, pool2 := openG()
	defer func() {
		_ = g2.Close()
		_ = wc2.Close()
		_ = w2.Close()
		_ = pool2.Close()
	}()
	require.NoError(t, g2.SyncPartitionsFromTable(staleTbl))
	require.Nil(t, g2.partition(partID))
}

// TestKVGroupP0_7_StagingPartitionStaysInactiveAcrossRestartAndSweep verifies
// that a staging destination partition persists StateStaging, reopens inactive
// across restart, rejects client access, and is skipped by ActiveSweepPartitions.
func TestKVGroupP0_7_StagingPartitionStaysInactiveAcrossRestartAndSweep(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const groupID = uint32(108)
	const partID = partition.PartitionID(45)

	wfs := sim.NewSimFS(sim.NewRand(10801))
	pfs := vfs.NewMem()

	openG := func() (*KVGroup, *wal.WAL, *wal.NodeWALCoordinator, *pebblepool.Pool) {
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		g, err := OpenKVGroup(KVGroupConfig{
			GroupID:     groupID,
			NodeID:      "n1",
			Clock:       clk,
			WALCoord:    wc,
			WAL:         w,
			PebbleDB:    pool.DBForGroup(groupID),
			PebbleFS:    pfs,
			SnapshotDir: "shard-108/kv",
		})
		require.NoError(t, err)
		return g, w, wc, pool
	}

	g1, w1, wc1, pool1 := openG()
	_, err := g1.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 2,
		SnapID:        1,
		SnapSeq:       0,
		Final:         true,
	})
	require.NoError(t, err)
	require.NoError(t, g1.FlushForSnapshot(ctx, g1.CommittedLSN(), 0))
	require.NoError(t, g1.Close())
	require.NoError(t, wc1.Close())
	require.NoError(t, w1.Close())
	require.NoError(t, pool1.Close())

	// Reopen and sync with a table where partID is STILL owned by group 109 (not 108).
	g2, w2, wc2, pool2 := openG()
	defer func() {
		_ = g2.Close()
		_ = wc2.Close()
		_ = w2.Close()
		_ = pool2.Close()
	}()
	otherOwnerTbl := makeKVGroupTestTable(109, partID)
	require.NoError(t, g2.SyncPartitionsFromTable(otherOwnerTbl))

	st, err := g2.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.False(t, st.Active, "staging partition must stay inactive across restart")
	_, _, err = g2.PartitionForAccess(partID, 2, false)
	require.ErrorIs(t, err, ErrPartFutureEpoch)
	require.Empty(t, g2.ActiveSweepPartitions(false), "staging partition must never be swept")
}

// TestKVGroupP0_8_MemGroupSnapAtomicAcrossPartitions verifies that concurrent
// multi-partition writes and FlushContext/persistMemGroupSnap never produce a
// torn kvgroup.memsnap where a partition's AppliedGroupLSN exceeds SnapLSN.
func TestKVGroupP0_8_MemGroupSnapAtomicAcrossPartitions(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 109, false, false, clk) // MemDB-backed with MetaFS
	require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(109, 51, 52)))

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(2)
	for idx, pid := range []partition.PartitionID{51, 52} {
		go func(i int, p partition.PartitionID) {
			defer wg.Done()
			for n := 0; !stop.Load() && n < 80; n++ {
				k := makeDirKey(t, byte(p), kvstore.KindValue, "p08", fmt.Sprintf("w%d", i), fmt.Sprintf("k%d", n))
				_, _ = g.partition(p).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v"), TTL: time.Hour})
			}
		}(idx, pid)
	}

	for range 20 {
		_, err := g.flushDBContext(ctx)
		require.NoError(t, err)
		data, found, err := loadKVGroupMemSnapFile(g.metaFS)
		require.NoError(t, err)
		if found {
			man, _, decErr := partgroup.DecodeGroupMemSnap(data)
			require.NoError(t, decErr)
			for _, pr := range man.Parts {
				require.LessOrEqual(t, pr.Meta.AppliedGroupLSN, man.SnapLSN,
					"memsnap must not contain torn future partition AppliedGroupLSN > SnapLSN")
			}
		}
	}
	stop.Store(true)
	wg.Wait()
}

// TestKVGroupP1_RegressionSuite covers P1-1, P1-2, P1-4, P1-5, P1-6, P1-7, P1-8,
// and kvReadObservingEngine PartitionSeqEngine forwarding.
func TestKVGroupP1_RegressionSuite(t *testing.T) {
	ctx := context.Background()

	t.Run("P1_1_AdmitTruncateAndSyncNoDeadlock", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		g, _, _ := openTestKVGroupPair(t, 111, false, true, clk)
		tbl := makeKVGroupTestTable(111, 61, 62)
		require.NoError(t, g.SyncPartitionsFromTable(tbl))

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 50 {
				_, _ = g.staging.Admit([]shard.AdmitItem{{Kind: shard.AdmitShardTruncate, AnchorLSN: 0}})
			}
		}()
		go func() {
			defer wg.Done()
			for range 50 {
				_ = g.SyncPartitionsFromTable(tbl)
			}
		}()
		wg.Wait()
	})

	t.Run("P1_2_PinSnapshotReadsEngineMetaAndSerializesImport", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		g, _, _ := openTestKVGroupPair(t, 112, true, true, clk)
		require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(112, 63)))

		k := makeDirKey(t, 63, kvstore.KindValue, "p12", "d", "k1")
		_, err := g.partition(63).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v1"), TTL: time.Hour})
		require.NoError(t, err)
		require.NoError(t, g.PersistAndApplyCommitted())
		appliedBefore := g.EngineAppliedLSN()

		// Stage & commit PartOpReclaim WITHOUT applying it to Pebble (DeferEngineApply=true).
		// In-memory p.reclaimed is now true, but at appliedBefore the partition still exists!
		_, err = g.ReclaimPartition(ctx, PartReclaimReq{PartitionID: 63, ReclaimBelowEpoch: 2})
		require.NoError(t, err)

		// PinSnapshotWithHandle at appliedBefore MUST export partition 63 from engine meta
		// (not drop it based on future in-memory p.reclaimed!).
		pinID, snapLSN, files, unpin, err := g.PinSnapshotWithHandle(appliedBefore)
		require.NoError(t, err)
		defer unpin()
		require.Equal(t, appliedBefore, snapLSN)
		var foundPart63 bool
		for _, f := range files {
			if f.Name == "part-63.bin" {
				foundPart63 = true
			}
		}
		require.True(t, foundPart63, "PinSnapshotWithHandle must export applied engine state, not future in-memory reclaim flag")
		_ = pinID
	})

	t.Run("P1_4_FreezeTruncateClearsFreezeFencing", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		g, _, _ := openTestKVGroupPair(t, 114, false, true, clk)
		require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(114, 64)))

		p := g.partition(64)
		p.Mu.Lock()
		p.FreezeFencing = true
		p.Mu.Unlock()

		// Truncate must clear stuck freezeFencing when not frozen and no freeze op remains.
		g.staging.Truncate(0)
		_, _, err := g.PartitionForAccess(64, 1, true)
		require.NoError(t, err)
	})

	t.Run("P1_5_ReadSnapshotEpochMismatchAndIdleEviction", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		g, _, _ := openTestKVGroupPair(t, 115, true, false, clk)
		require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(115, 65)))

		for i := range 4 {
			k := makeDirKey(t, 65, kvstore.KindValue, "p15", "d", fmt.Sprintf("k%d", i))
			_, err := g.partition(65).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("x"), 256), TTL: time.Hour})
			require.NoError(t, err)
		}

		// Pull first small chunk so session stays open.
		r1, err := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    65,
			OwnershipEpoch: 1,
			MaxBytes:       128,
		})
		require.NoError(t, err)
		require.False(t, r1.Done)
		require.NotZero(t, r1.SnapID)

		// Continuation with wrong epoch MUST fail with ErrPartStaleEpoch/ErrPartFutureEpoch.
		_, err = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    65,
			OwnershipEpoch: 2,
			SnapID:         r1.SnapID,
			Cursor:         r1.NextCursor,
			MaxBytes:       128,
		})
		require.Error(t, err)

		// Advance clock past idle TTL: session must be evicted cleanly.
		clk.Advance(partSnapSessionIdleTTL + time.Second)
		_, err = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    65,
			OwnershipEpoch: 1,
			SnapID:         r1.SnapID,
			Cursor:         r1.NextCursor,
			MaxBytes:       128,
		})
		require.ErrorIs(t, err, ErrCatchupAborted)
	})

	t.Run("P1_6_InstallSnapshotRejectsActiveEvenAtHigherEpoch", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		g, _, _ := openTestKVGroupPair(t, 116, true, false, clk)
		require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(116, 66)))

		// Active partition at Epoch 1 MUST reject InstallPartitionSnapshotChunk even at ExpectedEpoch=2!
		_, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   66,
			ExpectedEpoch: 2,
			SnapID:        1,
			SnapSeq:       0,
			Final:         true,
		})
		require.ErrorIs(t, err, ErrPartStaleEpoch)
	})

	t.Run("P1_7_SyncTableBeforeActivateLiftsStep6Fence", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		g, _, _ := openTestKVGroupPair(t, 117, true, false, clk)
		const partID = partition.PartitionID(67)

		_, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: 2,
			SnapID:        1,
			SnapSeq:       0,
			Final:         true,
		})
		require.NoError(t, err)

		// CP table with OwnerActivated=true arrives BEFORE ActivatePartition runs!
		tbl := makeKVGroupTestTable(117, partID)
		row := tbl.Partitions[partID]
		row.OwnershipEpoch = 2
		row.OwnerActivated = true
		tbl.Partitions[partID] = row
		require.NoError(t, g.SyncPartitionsFromTable(tbl))

		// Now ActivatePartition runs: Step 6 fence MUST lift immediately without
		// needing a second SyncPartitionsFromTable call!
		_, err = g.ActivatePartition(ctx, PartActivateReq{
			PartitionID: partID,
			Epoch:       2,
			ExpectedSeq: 0,
		}, nil)
		require.NoError(t, err)

		_, _, err = g.PartitionForAccess(partID, 2, true)
		require.NoError(t, err)
	})

	t.Run("P1_8_ReclaimedAndNotFoundWireErrorsRetryable", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
			code WireErrorCode
		}{
			{"reclaimed", ErrPartReclaimed, WireErrPartitionReclaimed},
			{"not_found", ErrPartNotFound, WireErrPartitionNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				we := EncodeWireError(tc.err)
				require.Equal(t, tc.code, we.Code)
				decoded := DecodeWireError(we)
				require.ErrorIs(t, decoded, tc.err)
				retryable, _, _ := isRetryableClientError(decoded)
				require.True(t, retryable)
			})
		}
	})

	t.Run("KVReadObservingEngineForwardsPartitionSeqEngine", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		h, err := mp.DBForGroup(1).OpenOrCreatePartition(ctx, 1, 70, 1)
		require.NoError(t, err)
		eng, err := kvpool.NewMem(h)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()

		wrapped := wrapReadObservingEngine(eng, nil)
		pse, ok := wrapped.(kvengine.PartitionSeqEngine)
		require.True(t, ok, "wrapReadObservingEngine must forward kvengine.PartitionSeqEngine")
		require.Equal(t, partition.PartitionSeq(0), pse.AppliedPartitionSeq())
	})
}

// =============================================================================
// Pass 2 Adversarial Audit Regression Tests (P0-A, P0-B, P1-A..P1-D, P2-A/B)
// =============================================================================

// TestKVGroupPass2_P0A_TombstonesPersistAcrossCatchupRestartAndMemSnap verifies
// P0-A and P2-B: ReclaimedBelowEpoch tombstones are durably persisted across
// group catchup + restart, across memsnap reload + re-persist, and across
// OpenOrCreatePartition / ImportPartition / ImportMemPartition.
func TestKVGroupPass2_P0A_TombstonesPersistAcrossCatchupRestartAndMemSnap(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))

	t.Run("catchup_follower_restart_retains_tombstone", func(t *testing.T) {
		const groupID = uint32(121)
		const pReclaimed = partition.PartitionID(77)
		const pKept = partition.PartitionID(78)

		pri, _, _ := openTestKVGroupPair(t, groupID, true, false, clk)
		tbl := makeKVGroupTestTable(groupID, pReclaimed, pKept)
		require.NoError(t, pri.SyncPartitionsFromTable(tbl))

		kKept := makeDirKey(t, 78, kvstore.KindValue, "p0a", "d", "k")
		_, err := pri.partition(pKept).tbl.Set(ctx, kvstore.SetReq{Key: kKept, Value: []byte("kept"), TTL: time.Hour})
		require.NoError(t, err)
		_, err = pri.ReclaimPartition(ctx, PartReclaimReq{PartitionID: pReclaimed, ReclaimBelowEpoch: 2})
		require.NoError(t, err)
		require.NoError(t, pri.FlushForSnapshot(ctx, pri.CommittedLSN(), 0))

		pinID, snapLSN, files, unpin, err := pri.PinSnapshotWithHandle(pri.CommittedLSN())
		require.NoError(t, err)
		defer unpin()

		// Follower backed by persistent VFS so we can close and reopen it.
		folWFS := sim.NewSimFS(sim.NewRand(12101))
		folPFS := vfs.NewMem()
		openFollower := func() (*KVGroup, *wal.WAL, *wal.NodeWALCoordinator, *pebblepool.Pool) {
			w, err := wal.Open(folWFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			wc := wal.NewNodeWALCoordinator(w, clk)
			pool, err := pebblepool.Open(pebblepool.PoolConfig{
				Dir:           "kvpool",
				FS:            folPFS,
				Class:         pebblepool.ClassKV,
				NumDBs:        1,
				MemTableBytes: 1 << 20,
				Clock:         clk,
			})
			require.NoError(t, err)
			g, err := OpenKVGroup(KVGroupConfig{
				GroupID:     groupID,
				NodeID:      "n2",
				Clock:       clk,
				WALCoord:    wc,
				WAL:         w,
				PebbleDB:    pool.DBForGroup(groupID),
				PebbleFS:    folPFS,
				SnapshotDir: "shard-121/kv",
			})
			require.NoError(t, err)
			return g, w, wc, pool
		}

		f1, fw1, fwc1, fp1 := openFollower()
		require.NoError(t, f1.WipeForInstall())
		for _, f := range files {
			buf := make([]byte, 4096)
			var off int64
			for {
				n, rerr := pri.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
				if n > 0 {
					require.NoError(t, f1.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
				require.NoError(t, rerr)
			}
			require.NoError(t, f1.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}
		_, _, snapHash, _ := pri.WALState()
		require.NoError(t, f1.ResetFromSnapshot(1, snapLSN, snapHash))
		require.NoError(t, f1.Close())
		require.NoError(t, fwc1.Close())
		require.NoError(t, fw1.Close())
		require.NoError(t, fp1.Close())

		// Reopen follower from disk and feed stale Epoch-1 table: tombstone MUST
		// survive restart and block resurrecting pReclaimed!
		f2, fw2, fwc2, fp2 := openFollower()
		defer func() {
			_ = f2.Close()
			_ = fwc2.Close()
			_ = fw2.Close()
			_ = fp2.Close()
		}()
		require.NoError(t, f2.SyncPartitionsFromTable(tbl))
		require.Nil(t, f2.partition(pReclaimed), "reclaimed tombstone from catchup snapshot must survive restart")
		require.NotNil(t, f2.partition(pKept))
	})

	t.Run("memsnap_reload_and_repersist_retains_tombstone", func(t *testing.T) {
		const groupID = uint32(122)
		const pReclaimed = partition.PartitionID(79)
		const pKept = partition.PartitionID(80)

		wfs := sim.NewSimFS(sim.NewRand(12201))
		metaFS := sim.NewSimFS(sim.NewRand(12202))
		tbl := makeKVGroupTestTable(groupID, pReclaimed, pKept)

		openMem := func() (*KVGroup, *wal.WAL, *wal.NodeWALCoordinator, *pebblepool.MemPool) {
			w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			wc := wal.NewNodeWALCoordinator(w, clk)
			mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
			require.NoError(t, err)
			g, err := OpenKVGroup(KVGroupConfig{
				GroupID:  groupID,
				NodeID:   "n1",
				Clock:    clk,
				WALCoord: wc,
				WAL:      w,
				MemDB:    mp.DBForGroup(groupID),
				MetaFS:   metaFS,
			})
			require.NoError(t, err)
			return g, w, wc, mp
		}

		g1, w1, wc1, mp1 := openMem()
		require.NoError(t, g1.SyncPartitionsFromTable(tbl))
		_, err := g1.ReclaimPartition(ctx, PartReclaimReq{PartitionID: pReclaimed, ReclaimBelowEpoch: 2})
		require.NoError(t, err)
		_, err = g1.flushDBContext(ctx) // writes kvgroup.memsnap #1
		require.NoError(t, err)
		require.NoError(t, g1.Close())
		require.NoError(t, wc1.Close())
		require.NoError(t, w1.Close())
		require.NoError(t, mp1.Close())

		// Reload #1 into fresh MemPool, then re-flush (writes kvgroup.memsnap #2).
		g2, w2, wc2, mp2 := openMem()
		require.NoError(t, g2.SyncPartitionsFromTable(tbl))
		require.Nil(t, g2.partition(pReclaimed))
		_, err = g2.flushDBContext(ctx)
		require.NoError(t, err)
		require.NoError(t, g2.Close())
		require.NoError(t, wc2.Close())
		require.NoError(t, w2.Close())
		require.NoError(t, mp2.Close())

		// Reload #2 into fresh MemPool: tombstone MUST STILL survive re-persist!
		g3, w3, wc3, mp3 := openMem()
		defer func() {
			_ = g3.Close()
			_ = wc3.Close()
			_ = w3.Close()
			_ = mp3.Close()
		}()
		require.NoError(t, g3.SyncPartitionsFromTable(tbl))
		require.Nil(t, g3.partition(pReclaimed), "memsnap reload + re-persist must retain reclaimed tombstone")
	})

	t.Run("recreate_and_import_preserve_reclaimed_below_epoch", func(t *testing.T) {
		for _, usePebble := range []bool{false, true} {
			name := "mem"
			if usePebble {
				name = "pebble"
			}
			t.Run(name, func(t *testing.T) {
				const groupID = uint32(123)
				const pid = partition.PartitionID(81)
				if usePebble {
					pool, err := pebblepool.Open(pebblepool.PoolConfig{
						Dir:           "kvpool",
						FS:            vfs.NewMem(),
						Class:         pebblepool.ClassKV,
						NumDBs:        1,
						MemTableBytes: 1 << 20,
						Clock:         clk,
					})
					require.NoError(t, err)
					defer func() { _ = pool.Close() }()
					db := pool.DBForGroup(groupID)
					require.NoError(t, db.RecordPartitionTombstone(ctx, groupID, pid, 2))
					h, err := db.OpenOrCreatePartition(ctx, groupID, pid, 3)
					require.NoError(t, err)
					require.Equal(t, uint64(2), h.Meta().ReclaimedBelowEpoch)
					_ = h.Close()

					// ImportPartition with ReclaimedBelowEpoch=0 must still preserve existing 2!
					_, err = pebblepool.ImportPartition(ctx, db, groupID, pid, pebblepool.PartitionMeta{
						State:          pebblepool.StateStaging,
						OwnershipEpoch: 4,
					}, pebblepool.NewSliceEntryIterator(nil))
					require.NoError(t, err)
					h2, err := db.OpenPartition(groupID, pid)
					require.NoError(t, err)
					require.Equal(t, uint64(2), h2.Meta().ReclaimedBelowEpoch)
					_ = h2.Close()
				} else {
					mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
					require.NoError(t, err)
					defer func() { _ = mp.Close() }()
					db := mp.DBForGroup(groupID)
					require.NoError(t, db.RecordPartitionTombstone(ctx, groupID, pid, 2))
					h, err := db.OpenOrCreatePartition(ctx, groupID, pid, 3)
					require.NoError(t, err)
					require.Equal(t, uint64(2), h.Meta().ReclaimedBelowEpoch)
					_ = h.Close()

					_, err = pebblepool.ImportMemPartition(ctx, db, groupID, pid, pebblepool.PartitionMeta{
						State:          pebblepool.StateStaging,
						OwnershipEpoch: 4,
					}, pebblepool.NewSliceEntryIterator(nil))
					require.NoError(t, err)
					h2, err := db.OpenPartition(groupID, pid)
					require.NoError(t, err)
					require.Equal(t, uint64(2), h2.Meta().ReclaimedBelowEpoch)
					_ = h2.Close()
				}
			})
		}
	})
}

// TestKVGroupPass2_P0B_StageReplicatedEnvelopeVsTruncateRace verifies that
// concurrent Table.StageReplicatedEnvelope and Table.Truncate serialize cleanly
// via Table.rmu without zombie overlay records or lock-order violations.
func TestKVGroupPass2_P0B_StageReplicatedEnvelopeVsTruncateRace(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 124, false, true, clk)
	const partID = partition.PartitionID(82)
	_, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 2,
		SnapID:        1,
		SnapSeq:       0,
		Final:         true,
	})
	require.NoError(t, err)
	tbl := g.partition(partID).tbl

	var nextLSN atomic.Uint64
	nextLSN.Store(10)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 50; i++ {
			cur := tbl.LastPartitionSeq()
			k := makeDirKey(t, 82, kvstore.KindValue, "p0b", "d", fmt.Sprintf("k%d", i))
			mut := kvengine.AppendMutation(nil, kvengine.Mutation{
				Op:    kvengine.OpPut,
				Key:   k,
				Meta:  kvstore.Meta{Version: uint64(cur + 1), ExpiresAtMS: clk.Now().Add(time.Hour).UnixMilli(), ValueLen: 1},
				Value: []byte("v"),
			})
			raw, encErr := partition.EncodeEnvelope(partition.MutationEnvelope{
				PartitionID:    partID,
				OwnershipEpoch: 2,
				FirstSeq:       cur + 1,
				BatchCount:     1,
				Payload:        mut,
			})
			if encErr != nil {
				continue
			}
			_, _, _ = tbl.StageReplicatedEnvelope(raw, func(_ []byte, _ partition.PartitionSeq) (uint64, func(), error) {
				return nextLSN.Add(1), nil, nil
			})
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			tbl.Truncate(0)
		}
	}()
	wg.Wait()

	// Final Truncate(0) must leave zero zombie records in the overlay.
	tbl.Truncate(0)
	require.Equal(t, int64(0), tbl.OverlayBytes())
	require.Equal(t, partition.PartitionSeq(0), tbl.LastPartitionSeq())
}

// TestKVGroupPass2_P1A_UncommittedStagingImportHiddenFromStatusAndSnapshot
// verifies that before PartOpSnapInstall commits, PartitionStatus reports
// SnapInstalled=false & DurableSeq=0 and PinSnapshotWithHandle skips the
// uncommitted staging partition.
func TestKVGroupPass2_P1A_UncommittedStagingImportHiddenFromStatusAndSnapshot(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 125, true, false, clk)
	const partID = partition.PartitionID(83)

	// Simulate local ImportPartition + reopenPartitionAfterImport BEFORE
	// PartOpSnapInstall is staged/committed in WAL.
	_, err := pebblepool.ImportPartition(ctx, g.pebbleDB, 125, partID, pebblepool.PartitionMeta{
		Version:             pebblepool.PartitionMetaVersion,
		State:               pebblepool.StateStaging,
		AppliedGroupLSN:     0,
		AppliedPartitionSeq: 5,
		OwnershipEpoch:      2,
	}, pebblepool.NewSliceEntryIterator(nil))
	require.NoError(t, err)
	_, err = g.reopenPartitionAfterImport(partID, 2, 5, 0, 0, false)
	require.NoError(t, err)

	st, err := g.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.False(t, st.SnapInstalled, "uncommitted import must report SnapInstalled=false")
	require.Equal(t, partition.PartitionSeq(0), st.DurableSeq, "uncommitted import must report DurableSeq=0")

	_, _, files, unpin, err := g.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	defer unpin()
	for _, f := range files {
		require.NotEqual(t, fmt.Sprintf("part-%d.bin", partID), f.Name,
			"PinSnapshotWithHandle must omit uncommitted staging imports")
	}
}

// TestKVGroupPass2_P1B_EmptyBounceBackSkipsStaleEpoch1WALReplay verifies that
// an empty bounce-back partition (AppliedPartitionSeq == 0 at Epoch 3) still
// skips stale Epoch-1 data and control records during full WAL replay.
func TestKVGroupPass2_P1B_EmptyBounceBackSkipsStaleEpoch1WALReplay(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const groupID = uint32(126)
	const partID = partition.PartitionID(84)

	wfs := sim.NewSimFS(sim.NewRand(12601))
	pfs := vfs.NewMem()

	openG := func() (*KVGroup, *wal.WAL, *wal.NodeWALCoordinator, *pebblepool.Pool) {
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		g, err := OpenKVGroup(KVGroupConfig{
			GroupID:     groupID,
			NodeID:      "n1",
			Clock:       clk,
			WALCoord:    wc,
			WAL:         w,
			PebbleDB:    pool.DBForGroup(groupID),
			PebbleFS:    pfs,
			SnapshotDir: "shard-126/kv",
		})
		require.NoError(t, err)
		return g, w, wc, pool
	}

	g1, w1, wc1, pool1 := openG()
	require.NoError(t, g1.SyncPartitionsFromTable(makeKVGroupTestTable(groupID, partID)))
	k1 := makeDirKey(t, 84, kvstore.KindValue, "p1b", "d", "k1")
	_, err := g1.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("ep1"), TTL: time.Hour})
	require.NoError(t, err)
	_, err = g1.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
	require.NoError(t, err)
	_, err = g1.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
	require.NoError(t, err)

	// Bounce back EMPTY (SnapSeq=0, ExpectedEpoch=3) and Activate at ExpectedSeq=0!
	_, err = g1.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: 3,
		SnapID:        1,
		SnapSeq:       0,
		Final:         true,
	})
	require.NoError(t, err)
	_, err = g1.ActivatePartition(ctx, PartActivateReq{PartitionID: partID, Epoch: 3, ExpectedSeq: 0}, nil)
	require.NoError(t, err)

	// Force full WAL replay from LSN 1 by resetting [0x00][groupID]=0 and clearing tombstones
	// to specifically test the engEpoch > envEpoch check with AppliedPartitionSeq==0!
	require.NoError(t, pool1.DBForGroup(groupID).SetGroupAppliedLSN(groupID, 0))
	require.NoError(t, pool1.DBForGroup(groupID).FlushContext(ctx))
	require.NoError(t, g1.Close())
	require.NoError(t, wc1.Close())
	require.NoError(t, w1.Close())
	require.NoError(t, pool1.Close())

	g2, w2, wc2, pool2 := openG()
	defer func() {
		_ = g2.Close()
		_ = wc2.Close()
		_ = w2.Close()
		_ = pool2.Close()
	}()
	st, err := g2.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.Equal(t, partition.OwnershipEpoch(3), st.LocalEpoch)
	require.True(t, st.Active)
	require.False(t, st.Frozen)
	require.Equal(t, partition.PartitionSeq(0), st.DurableSeq)
}

// TestKVGroupPass2_P1C_SnapInstallPreWALAdmitAndEmptyOverStaleKeys verifies:
// (1) missing-snapshot follower rejects kvPartOpSnapInstall in Admit BEFORE WAL append;
// (2) snapSeq==0 fails closed with ErrNeedCatchup when follower holds stale local data.
func TestKVGroupPass2_P1C_SnapInstallPreWALAdmitAndEmptyOverStaleKeys(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))

	t.Run("missing_snapshot_fails_before_wal_append", func(t *testing.T) {
		fol, _, _ := openTestKVGroupPair(t, 127, true, false, clk)
		const partID = partition.PartitionID(85)
		payload, err := partgroup.EncodeControlEnvelope(partID, 2, 3, partControlOp{
			Op:          partOpSnapInstall,
			SnapSeq:     3,
			SnapEpoch:   2,
			Incarnation: 1,
		}, false)
		require.NoError(t, err)

		_, durBefore, stagedBefore, _ := fol.WALState()
		_, err = fol.StageReplicated([]wal.Record{{
			ShardID:    127,
			Term:       1,
			LSN:        1,
			PrefixHash: 0x1234,
			Type:       wal.RecPartitionBatch,
			Payload:    payload,
		}})
		require.ErrorIs(t, err, ErrNeedCatchup)
		_, durAfter, stagedAfter, _ := fol.WALState()
		require.Equal(t, durBefore, durAfter, "pre-WAL Admit failure must not advance durableLSN")
		require.Equal(t, stagedBefore, stagedAfter, "pre-WAL Admit failure must not pollute follower WAL")
	})

	t.Run("empty_snap_install_over_stale_local_keys_fails_closed", func(t *testing.T) {
		fol, _, _ := openTestKVGroupPair(t, 128, true, false, clk)
		const partID = partition.PartitionID(86)
		require.NoError(t, fol.SyncPartitionsFromTable(makeKVGroupTestTable(128, partID)))
		k := makeDirKey(t, 86, kvstore.KindValue, "p1c", "d", "stale")
		_, err := fol.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("stale"), TTL: time.Hour})
		require.NoError(t, err)

		payload, err := partgroup.EncodeControlEnvelope(partID, 2, 1, partControlOp{
			Op:          partOpSnapInstall,
			SnapSeq:     0,
			SnapEpoch:   2,
			Incarnation: 2,
		}, false)
		require.NoError(t, err)

		admitted, err := fol.staging.Admit([]shard.AdmitItem{{
			Kind:    shard.AdmitEngineRecord,
			LSN:     fol.CommittedLSN() + 1,
			Payload: payload,
		}})
		require.False(t, admitted)
		require.ErrorIs(t, err, shard.ErrNeedsCatchup)
	})
}

// TestKVGroupPass2_P1D_CPActivatedEpochsClearedOnOwnerLossAndWipe verifies that
// g.cpActivatedEpochs is cleared when ownership moves away or on WipeForInstall.
func TestKVGroupPass2_P1D_CPActivatedEpochsClearedOnOwnerLossAndWipe(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	g, _, _ := openTestKVGroupPair(t, 129, false, false, clk)
	const partID = partition.PartitionID(87)

	tblOwned := makeKVGroupTestTable(129, partID)
	require.NoError(t, g.SyncPartitionsFromTable(tblOwned))
	require.Equal(t, partition.OwnershipEpoch(1), g.meta.CPActivatedEpochFor(partID))

	// Reassign partID to another group -> cpActivatedEpochs[partID] MUST be cleared!
	tblOther := makeKVGroupTestTable(130, partID)
	require.NoError(t, g.SyncPartitionsFromTable(tblOther))
	require.Equal(t, partition.OwnershipEpoch(0), g.meta.CPActivatedEpochFor(partID))

	// Restore and verify WipeForInstall clears cpActivatedEpochs too!
	require.NoError(t, g.SyncPartitionsFromTable(tblOwned))
	require.Equal(t, partition.OwnershipEpoch(1), g.meta.CPActivatedEpochFor(partID))
	require.NoError(t, g.WipeForInstall())
	require.Equal(t, partition.OwnershipEpoch(0), g.meta.CPActivatedEpochFor(partID))
}

// TestKVGroupInstallTailRejectsUncommittedImportAndSnapEpochMismatch verifies
// P1-1: after a local uncommitted ImportPartition (snapInstalled=false,
// committedSeq=0, appliedPartSeq=S), InstallPartitionTail with empty, <= S, or
// S+1 batches MUST fail closed with ErrNeedCatchup without returning DurableSeq
// or staging tail records, and mismatched SnapEpoch fails with ErrPartStaleEpoch.
func TestKVGroupInstallTailRejectsUncommittedImportAndSnapEpochMismatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const partID = partition.PartitionID(88)

	src, _, _ := openTestKVGroupPair(t, 131, true, false, clk)
	dst, _, _ := openTestKVGroupPair(t, 132, true, false, clk)
	require.NoError(t, src.SyncPartitionsFromTable(makeKVGroupTestTable(131, partID)))

	// Write 2 keys (seq 1..2) before snapshot cut S=2.
	for i := 1; i <= 2; i++ {
		k := makeDirKey(t, 88, kvstore.KindValue, "p11", "d", fmt.Sprintf("k%d", i))
		_, err := src.partition(partID).tbl.Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte(fmt.Sprintf("v%d", i)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}
	readResp, err := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		GroupID:        131,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.True(t, readResp.Done)
	require.Equal(t, partition.PartitionSeq(2), readResp.SnapSeq)

	// Write key 3 (seq 3) after snapshot cut so we have real tail batches at seq <= S and S+1.
	k3 := makeDirKey(t, 88, kvstore.KindValue, "p11", "d", "k3")
	_, err = src.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("v3"), TTL: time.Hour})
	require.NoError(t, err)
	tailAll, err := src.FetchPartitionTail(ctx, PartTailFetchReq{
		GroupID:        131,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       0,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.Len(t, tailAll.Batches, 3)

	// Perform local uncommitted ImportPartition (StagePartitionSnapshotChunk, commitWAL=false):
	// snapInstalled=false, committedSeq=0, appliedPartSeq=2!
	stageResp, err := dst.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       132,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        readResp.SnapID,
		SnapSeq:       readResp.SnapSeq,
		Entries:       readResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.False(t, stageResp.SnapInstalled)
	require.Equal(t, partition.PartitionSeq(0), stageResp.DurableSeq)

	p := dst.partition(partID)
	require.NotNil(t, p)
	require.Equal(t, partition.PartitionSeq(2), p.tbl.AppliedPartitionSeq())
	stagedBefore := dst.rt.StagedLSN()
	committedBefore := dst.CommittedLSN()

	// Empty batches, <= S batch, and S+1 batch MUST all fail closed with ErrNeedCatchup!
	for _, tcCase := range []struct {
		name    string
		batches []PartTailBatch
	}{
		{"empty", nil},
		{"le_S", []PartTailBatch{tailAll.Batches[0]}},
		{"S_plus_1", []PartTailBatch{tailAll.Batches[2]}},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			resp, tErr := dst.InstallPartitionTail(ctx, PartTailInstallReq{
				GroupID:       132,
				PartitionID:   partID,
				ExpectedEpoch: 1,
				Batches:       tcCase.batches,
				TargetGen:     1,
			})
			require.ErrorIs(t, tErr, ErrNeedCatchup)
			require.Zero(t, resp.DurableSeq)
			require.Equal(t, stagedBefore, dst.rt.StagedLSN(), "rejected tail must never stage WAL records")
			require.Equal(t, committedBefore, dst.CommittedLSN())
		})
	}

	// Commit snapshot at SnapEpoch=1, then verify mismatched ExpectedEpoch fails closed with ErrPartStaleEpoch.
	instResp, err := dst.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       132,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        readResp.SnapID + 1,
		SnapSeq:       readResp.SnapSeq,
		Entries:       readResp.Entries,
		Final:         true,
		TargetGen:     2,
	})
	require.NoError(t, err)
	require.True(t, instResp.SnapInstalled)

	_, err = dst.InstallPartitionTail(ctx, PartTailInstallReq{
		GroupID:       132,
		PartitionID:   partID,
		ExpectedEpoch: 2, // mismatched against SnapEpoch=1
		Batches:       []PartTailBatch{tailAll.Batches[2]},
		TargetGen:     2,
	})
	require.ErrorIs(t, err, ErrPartStaleEpoch)
}

// TestKVGroupPinSnapshotPreservesAppliedStagingAfterDeferredReclaim verifies
// P1-2: under DeferEngineApply=true with the applier paused after PartOpSnapInstall
// applied (meta.State=StateStaging, meta.AppliedGroupLSN>0), committing Tail(S+1)
// and PartOpReclaim in WAL (which clears in-memory p.snapInstalled=false) MUST NOT
// cause PinSnapshotWithHandle(snapLSN) to drop the applied staging partition!
func TestKVGroupPinSnapshotPreservesAppliedStagingAfterDeferredReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const partID = partition.PartitionID(89)

	src, _, _ := openTestKVGroupPair(t, 133, true, false, clk)
	dst, _, _ := openTestKVGroupPair(t, 134, true, true, clk) // Pebble + DeferEngineApply=true
	require.NoError(t, src.SyncPartitionsFromTable(makeKVGroupTestTable(133, partID)))

	for i := 1; i <= 2; i++ {
		k := makeDirKey(t, 89, kvstore.KindValue, "p12s", "d", fmt.Sprintf("k%d", i))
		_, err := src.partition(partID).tbl.Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte(fmt.Sprintf("val-%d", i)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}
	readResp, err := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		GroupID:        133,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.True(t, readResp.Done)

	// Write seq 3 tail on src.
	k3 := makeDirKey(t, 89, kvstore.KindValue, "p12s", "d", "k3")
	_, err = src.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("val-3"), TTL: time.Hour})
	require.NoError(t, err)
	tailResp, err := src.FetchPartitionTail(ctx, PartTailFetchReq{
		GroupID:        133,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       readResp.SnapSeq,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.Len(t, tailResp.Batches, 1)

	// Install snapshot on dst and flush apply so Pebble has StateStaging with AppliedGroupLSN > 0!
	instResp, err := dst.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       134,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        readResp.SnapID,
		SnapSeq:       readResp.SnapSeq,
		Entries:       readResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.True(t, instResp.SnapInstalled)
	require.NoError(t, dst.PersistAndApplyCommitted())
	snapAppliedLSN := dst.EngineAppliedLSN()
	require.Greater(t, snapAppliedLSN, uint64(0))

	p := dst.partition(partID)
	require.NotNil(t, p)
	require.Equal(t, pebblepool.StateStaging, p.rawEng.Meta().State)
	require.Equal(t, snapAppliedLSN, p.rawEng.Meta().AppliedGroupLSN)

	// Pause applier at snapAppliedLSN, then commit Tail(S+1) and Reclaim in WAL!
	dst.rt.PauseAndDrainApply()
	resumed := false
	defer func() {
		if !resumed {
			dst.rt.ResumeApply()
		}
	}()

	tiResp, err := dst.InstallPartitionTail(ctx, PartTailInstallReq{
		GroupID:       134,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		Batches:       tailResp.Batches,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(3), tiResp.DurableSeq)

	recResp, err := dst.ReclaimPartition(ctx, PartReclaimReq{
		GroupID:           134,
		PartitionID:       partID,
		ReclaimBelowEpoch: 2,
		TargetGen:         1,
	})
	require.NoError(t, err)
	require.True(t, recResp.Reclaimed)

	// Confirm in-memory p.snapInstalled was cleared by future WAL Reclaim while Pebble is still at snapAppliedLSN!
	p.Mu.RLock()
	inMemSnapInstalled := p.SnapInstalled
	inMemReclaimed := p.Reclaimed
	p.Mu.RUnlock()
	require.False(t, inMemSnapInstalled)
	require.True(t, inMemReclaimed)
	require.Equal(t, snapAppliedLSN, dst.EngineAppliedLSN())

	// PinSnapshotWithHandle at snapAppliedLSN MUST STILL export the applied staging partition!
	_, pinnedLSN, files, unpin, err := dst.PinSnapshotWithHandle(snapAppliedLSN)
	require.NoError(t, err)
	defer unpin()
	require.Equal(t, snapAppliedLSN, pinnedLSN)

	wantFile := fmt.Sprintf("part-%d.bin", partID)
	var found bool
	for _, f := range files {
		if f.Name == wantFile {
			found = true
			break
		}
	}
	require.True(t, found, "PinSnapshotWithHandle at applied snapLSN must preserve staging partition even after future deferred Reclaim cleared p.snapInstalled")

	dst.rt.ResumeApply()
	resumed = true
}

// TestKVGroupInstallTailPanicMidWindowDrainsStagedWithZeroTailGap verifies
// P1-3: if a panic occurs mid-window during InstallPartitionTail after staging
// records into the WAL, the guarded defer still finishes all already-staged
// records cleanly so replication Tail sees zero LSN gaps and subsequent retries
// complete cleanly.
func TestKVGroupInstallTailPanicMidWindowDrainsStagedWithZeroTailGap(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const partID = partition.PartitionID(90)

	src, _, _ := openTestKVGroupPair(t, 135, false, false, clk)
	dst, _, _ := openTestKVGroupPair(t, 136, false, false, clk)
	require.NoError(t, src.SyncPartitionsFromTable(makeKVGroupTestTable(135, partID)))

	// Wire live replication Tail on dst so we can verify zero LSN gaps!
	tail := NewTail(1<<20, 64)
	dst.SetTail(tail)

	// Write 1 pre-snapshot key (seq 1).
	k1 := makeDirKey(t, 90, kvstore.KindValue, "p13", "d", "k1")
	_, err := src.partition(partID).tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
	require.NoError(t, err)
	readResp, err := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		GroupID:        135,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	instResp, err := dst.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
		GroupID:       136,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		SnapID:        readResp.SnapID,
		SnapSeq:       readResp.SnapSeq,
		Entries:       readResp.Entries,
		Final:         true,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.True(t, instResp.SnapInstalled)
	lsnAfterSnap := dst.rt.StagedLSN()

	// Write 3 tail keys (seq 2..4) on src.
	for i := 2; i <= 4; i++ {
		k := makeDirKey(t, 90, kvstore.KindValue, "p13", "d", fmt.Sprintf("k%d", i))
		_, err := src.partition(partID).tbl.Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte(fmt.Sprintf("tail-%d", i)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}
	tailResp, err := src.FetchPartitionTail(ctx, PartTailFetchReq{
		GroupID:        135,
		PartitionID:    partID,
		OwnershipEpoch: 1,
		AfterSeq:       readResp.SnapSeq,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.Len(t, tailResp.Batches, 3)

	// Inject panic right after staging batch index 1 (batches 0 and 1 are staged
	// in window, batch 2 has not been staged yet).
	panicHook := func(batchIdx int) {
		if batchIdx == 1 {
			panic("injected mid-window tail stage panic")
		}
	}
	dst.afterTailStageHook.Store(&panicHook)

	var recovered any
	func() {
		defer func() {
			recovered = recover()
		}()
		_, _ = dst.InstallPartitionTail(ctx, PartTailInstallReq{
			GroupID:       136,
			PartitionID:   partID,
			ExpectedEpoch: 1,
			Batches:       tailResp.Batches,
			TargetGen:     1,
		})
	}()
	dst.afterTailStageHook.Store(nil)
	require.Equal(t, "injected mid-window tail stage panic", recovered)

	// Verify defer finishWindow drained BOTH staged records into Tail with ZERO LSN gap!
	stagedAfterPanic := dst.rt.StagedLSN()
	require.Equal(t, lsnAfterSnap+2, stagedAfterPanic, "batches 0 and 1 should be staged")
	require.Equal(t, stagedAfterPanic, dst.CommittedLSN(), "defer drain must finish all staged batches")

	require.Equal(t, stagedAfterPanic, tail.MaxLSN(), "Tail MaxLSN must advance contiguously with zero LSN gap")
	tailRecs, tailOK := tail.Range(lsnAfterSnap+1, 1<<20)
	require.True(t, tailOK, "Tail must have contiguous records starting at lsnAfterSnap+1 with zero gap")
	require.Len(t, tailRecs, 2)
	require.Equal(t, lsnAfterSnap+1, tailRecs[0].LSN)
	require.Equal(t, lsnAfterSnap+2, tailRecs[1].LSN)

	// Retry InstallPartitionTail with all 3 batches -> completes idempotently to seq 4!
	retryResp, err := dst.InstallPartitionTail(ctx, PartTailInstallReq{
		GroupID:       136,
		PartitionID:   partID,
		ExpectedEpoch: 1,
		Batches:       tailResp.Batches,
		TargetGen:     1,
	})
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(4), retryResp.DurableSeq)
}

// TestKVGroupStreamingSnapInstallOver64MiB streams 70 MiB (70 chunks x 1 MiB of
// 4 KiB entries) through InstallPartitionSnapshotChunkWithFollowers + follower
// StagePartitionSnapshotChunk on real disk-backed pebblepool-kv, proving the
// old 64 MiB RAM cap is eliminated, SST rotation + digest verification succeed
// on both primary and follower, and zero temp SST files or pins leak.
func TestKVGroupStreamingSnapInstallOver64MiB(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))

	openDiskGroup := func(nodeID string, groupID uint32) (*KVGroup, *pebblepool.Pool, string) {
		dir := t.TempDir()
		poolDir := filepath.Join(dir, "kvpool")
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                poolDir,
			FS:                 vfs.Default,
			Class:              pebblepool.ClassKV,
			NumDBs:             1,
			MemTableBytes:      4 << 20,
			DisableAutoReclaim: true,
			Clock:              clk,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })

		wfs := sim.NewSimFS(sim.NewRand(uint64(groupID*31 + 17)))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		wc := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wc.Close() })

		g, err := OpenKVGroup(KVGroupConfig{
			GroupID:          groupID,
			NodeID:           nodeID,
			Clock:            clk,
			WALCoord:         wc,
			WAL:              w,
			PebbleDB:         pool.DBForGroup(groupID),
			PebbleFS:         vfs.Default,
			SnapshotDir:      filepath.Join(dir, fmt.Sprintf("shard-%d", groupID), "kv"),
			MetaFS:           sim.NewSimFS(sim.NewRand(uint64(groupID*31 + 29))),
			DeferEngineApply: false,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = g.Close() })
		return g, pool, poolDir
	}

	const (
		groupID       uint32                 = 201
		partID        partition.PartitionID  = 42
		snapID        uint64                 = 777
		snapSeq       partition.PartitionSeq = 500
		numChunks                            = 70
		entriesPerChk                        = 256 // 256 * 4 KiB = 1 MiB per chunk -> 70 MiB total (> 64 MiB)
		valSize                              = 4096
	)

	primary, primaryPool, primaryPoolDir := openDiskGroup("n1", groupID)
	follower, followerPool, followerPoolDir := openDiskGroup("n2", groupID)

	expectedDigest := partgroup.NewSnapDigestState()
	valBase := bytes.Repeat([]byte("S"), valSize)

	for ch := 0; ch < numChunks; ch++ {
		entries := make([]PartSnapEntry, entriesPerChk)
		for i := 0; i < entriesPerChk; i++ {
			globalIdx := ch*entriesPerChk + i
			k := []byte(fmt.Sprintf("stream-k-%07d", globalIdx))
			v := make([]byte, valSize)
			copy(v, valBase)
			binary.BigEndian.PutUint64(v[:8], uint64(globalIdx))
			entries[i] = PartSnapEntry{Key: k, Value: v}
			expectedDigest.Add(k, v)
		}

		req := PartSnapInstallReq{
			GroupID:       groupID,
			PartitionID:   partID,
			ExpectedEpoch: 1,
			SnapID:        snapID,
			SnapSeq:       snapSeq,
			Entries:       entries,
			Final:         ch == numChunks-1,
			TargetGen:     1,
		}

		resp, err := primary.InstallPartitionSnapshotChunkWithFollowers(ctx, req, func(fctx context.Context, freq PartSnapInstallReq) error {
			_, ferr := follower.StagePartitionSnapshotChunk(fctx, freq)
			return ferr
		})
		require.NoError(t, err, "chunk %d failed", ch)

		// Exercise O(1)-RAM idempotent retry on a mid-stream chunk.
		if ch == numChunks/2 {
			retryResp, retryErr := primary.InstallPartitionSnapshotChunkWithFollowers(ctx, req, func(fctx context.Context, freq PartSnapInstallReq) error {
				_, ferr := follower.StagePartitionSnapshotChunk(fctx, freq)
				return ferr
			})
			require.NoError(t, retryErr, "idempotent mid-stream retry on chunk %d failed", ch)
			require.False(t, retryResp.SnapInstalled)
		}

		if req.Final {
			require.True(t, resp.SnapInstalled)
			require.Equal(t, snapSeq, resp.DurableSeq)
		} else {
			require.False(t, resp.SnapInstalled)
		}
	}

	wantDigest := expectedDigest.Finalize()
	for _, tc := range []struct {
		name    string
		g       *KVGroup
		pool    *pebblepool.Pool
		poolDir string
	}{
		{"primary", primary, primaryPool, primaryPoolDir},
		{"follower", follower, followerPool, followerPoolDir},
	} {
		p := tc.g.partition(partID)
		require.NotNil(t, p, "%s missing staged partition", tc.name)
		meta := p.rawEng.Meta()
		require.Equal(t, pebblepool.StateStaging, meta.State, "%s state", tc.name)
		require.Equal(t, uint64(snapSeq), meta.AppliedPartitionSeq, "%s seq", tc.name)
		require.Equal(t, wantDigest, meta.SnapDigest, "%s SnapDigest mismatch", tc.name)

		// Spot-check first, middle, across-64MiB-SST-boundary, and last keys.
		for _, idx := range []int{0, 1, 8960, 16383, 16384, numChunks*entriesPerChk - 1} {
			k := []byte(fmt.Sprintf("stream-k-%07d", idx))
			got, found, err := p.pebbleHandle.Get(k)
			require.NoError(t, err, "%s get key %d", tc.name, idx)
			require.True(t, found, "%s missing key %d", tc.name, idx)
			require.Len(t, got, valSize, "%s key %d value len", tc.name, idx)
			require.Equal(t, uint64(idx), binary.BigEndian.Uint64(got[:8]), "%s key %d value prefix", tc.name, idx)
		}

		// Verify zero leaked temp SST files in ingest-tmp.
		tmpDir := filepath.Join(tc.poolDir, "db-0", "ingest-tmp")
		dirEntries, readErr := os.ReadDir(tmpDir)
		if readErr != nil {
			require.True(t, os.IsNotExist(readErr), "%s read ingest-tmp: %v", tc.name, readErr)
		} else {
			require.Empty(t, dirEntries, "%s leaked temp SST files in ingest-tmp", tc.name)
		}

		// Verify zero leaked incarnation pins.
		require.Equal(t, int64(0), tc.pool.DBForGroup(groupID).PinnedCount(), "%s leaked incarnation pin", tc.name)
	}
}

// TestKVGroupReadSnapSessionReplacesPriorSamePartition verifies that opening
// 100 consecutive ReadPartitionSnapshotChunk(SnapID: 0) sessions on the same
// PartitionID without finishing any of them replaces and closes the prior
// session cleanly: 0 cap errors, active sessions <= 1, PinnedCount() <= 1, and
// PinnedCount() drops to 0 on Close().
func TestKVGroupReadSnapSessionReplacesPriorSamePartition(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))

	dir := t.TempDir()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:                filepath.Join(dir, "kvpool"),
		FS:                 vfs.Default,
		Class:              pebblepool.ClassKV,
		NumDBs:             1,
		MemTableBytes:      1 << 20,
		DisableAutoReclaim: true,
		Clock:              clk,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })

	const (
		groupID uint32                = 210
		partID  partition.PartitionID = 7
	)
	db := pool.DBForGroup(groupID)

	wfs := sim.NewSimFS(sim.NewRand(21001))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	g, err := OpenKVGroup(KVGroupConfig{
		GroupID:          groupID,
		NodeID:           "n1",
		Clock:            clk,
		WALCoord:         wc,
		WAL:              w,
		PebbleDB:         db,
		PebbleFS:         vfs.Default,
		SnapshotDir:      filepath.Join(dir, "shard-210", "kv"),
		MetaFS:           sim.NewSimFS(sim.NewRand(21002)),
		DeferEngineApply: false,
	})
	require.NoError(t, err)
	require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(groupID, partID)))

	// Write 10 keys so a small MaxBytes leaves every SnapID=0 read unfinished.
	p := g.partition(partID)
	require.NotNil(t, p)
	for i := 0; i < 10; i++ {
		k := makeDirKey(t, 77, kvstore.KindValue, "ns", "dir", fmt.Sprintf("k-%02d", i))
		_, setErr := p.tbl.Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: bytes.Repeat([]byte{byte('a' + i)}, 256),
			TTL:   time.Hour,
		})
		require.NoError(t, setErr)
	}

	var prevSnapID uint64
	for i := 0; i < 100; i++ {
		resp, readErr := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			GroupID:        groupID,
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         0,
			MaxBytes:       128,
		})
		require.NoError(t, readErr, "iteration %d failed", i)
		require.False(t, resp.Done, "iteration %d should leave session open", i)
		require.NotZero(t, resp.SnapID)
		require.NotEqual(t, prevSnapID, resp.SnapID)
		prevSnapID = resp.SnapID

		activeSessions, _, _ := g.partMig.Counts()
		require.LessOrEqual(t, activeSessions, 1, "active read sessions leaked at iter %d", i)
		require.LessOrEqual(t, db.PinnedCount(), int64(1), "pebblepool PinnedCount leaked at iter %d", i)
	}

	require.NoError(t, g.Close())
	require.Equal(t, int64(0), db.PinnedCount(), "PinnedCount must drop to 0 after Close")
}

// TestNodeDefaultKVPebblePoolDBsIsFour verifies that a disk-backed Node with
// KVPebblePoolDBs == 0 defaults to pebblepool.DefaultKVNumDBs (4) and opens
// db-0..db-3 on disk.
func TestNodeDefaultKVPebblePoolDBsIsFour(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	dataDir := t.TempDir()

	node, err := NewNode(NodeConfig{
		NodeID:          "n-default-4dbs",
		Addr:            "n-default-4dbs:9000",
		AZ:              "az-a",
		BootID:          "boot-1",
		DataDir:         dataDir,
		Clock:           clk,
		KeyTTL:          time.Hour,
		ClaimTTL:        time.Hour,
		KVUseMemEngine:  false,
		KVPebblePoolDBs: 0, // zero must default to pebblepool.DefaultKVNumDBs (4)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	tbl := NewTable()
	tbl.Version = 1
	tbl.RF = 1
	tbl.Nodes["n-default-4dbs"] = NodeRow{
		ID:     "n-default-4dbs",
		Addr:   "n-default-4dbs:9000",
		BootID: "boot-1",
	}
	tbl.Shards[1] = ShardRow{
		ShardID:          1,
		Kind:             ShardKindKV,
		Primary:          "n-default-4dbs",
		PrimaryBootID:    "boot-1",
		Replicas:         []string{"n-default-4dbs"},
		InSync:           []string{"n-default-4dbs"},
		Term:             1,
		MinCommittedTerm: 1,
		Epoch:            1,
	}
	tbl.KVShardIDs = []uint32{1}

	appendTermOneBarriers(t, node, 1)
	require.NoError(t, node.ReconcileTable(ctx, tbl))

	require.NotNil(t, node.kvPool)
	require.Equal(t, pebblepool.DefaultKVNumDBs, node.kvPool.NumDBs())
	require.Equal(t, 4, node.kvPool.NumDBs())

	for i := 0; i < 4; i++ {
		st, statErr := os.Stat(filepath.Join(dataDir, "kvpool", fmt.Sprintf("db-%d", i)))
		require.NoError(t, statErr, "expected kvpool/db-%d to exist", i)
		require.True(t, st.IsDir())
	}
	_, err = os.Stat(filepath.Join(dataDir, "kvpool", "db-4"))
	require.True(t, os.IsNotExist(err), "kvpool/db-4 should not exist when NumDBs=4")
}

// TestKVGroupMultiPartitionSpanBatchApply verifies atomic multi-partition span
// batching in KVGroup.applyUpTo across 6 interleaved partitions (both Pebble
// and MemPool), strict fencing before mid-stream control ops (FreezePartition),
// and exact WAL crash-and-recovery from GroupMeta.AppliedGroupLSN with zero
// duplicates or gaps.
func TestKVGroupMultiPartitionSpanBatchApply(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			const groupID uint32 = 91
			partIDs := []partition.PartitionID{1, 2, 3, 4, 5, 6}

			wfs := sim.NewSimFS(sim.NewRand(9107))
			metaFS := sim.NewSimFS(sim.NewRand(9111))
			w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			t.Cleanup(func() { _ = w.Close() })
			wc := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = wc.Close() })

			var (
				pfs      vfs.FS
				pool     *pebblepool.Pool
				mp       *pebblepool.MemPool
				pebbleDB *pebblepool.DB
				memDB    *pebblepool.MemDB
			)
			if usePebble {
				pfs = vfs.NewMem()
				pool, err = pebblepool.Open(pebblepool.PoolConfig{
					Dir:           "kvpool",
					FS:            pfs,
					Class:         pebblepool.ClassKV,
					NumDBs:        1,
					MemTableBytes: 2 << 20,
					Clock:         clk,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = pool.Close() })
				pebbleDB = pool.DBForGroup(groupID)
			} else {
				mp, err = pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
				require.NoError(t, err)
				t.Cleanup(func() { _ = mp.Close() })
				memDB = mp.DBForGroup(groupID)
			}

			openGroup := func(deferApply bool) *KVGroup {
				g, openErr := OpenKVGroup(KVGroupConfig{
					GroupID:          groupID,
					NodeID:           "n1",
					Clock:            clk,
					WALCoord:         wc,
					WAL:              w,
					PebbleDB:         pebbleDB,
					MemDB:            memDB,
					PebbleFS:         pfs,
					SnapshotDir:      fmt.Sprintf("shard-%d/kv", groupID),
					MetaFS:           metaFS,
					DeferEngineApply: deferApply,
				})
				require.NoError(t, openErr)
				return g
			}

			g := openGroup(true)
			tbl := makeKVGroupTestTable(groupID, partIDs...)
			require.NoError(t, g.SyncPartitionsFromTable(tbl))

			// Phase 1: Stage 60 interleaved writes across 6 partitions (10/partition)
			// with DeferEngineApply=true so all 60 land in ONE multi-partition span.
			const rounds = 10
			for r := 0; r < rounds; r++ {
				for _, pid := range partIDs {
					p := g.partition(pid)
					require.NotNil(t, p)
					k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", fmt.Sprintf("k-%02d", r))
					val := []byte(fmt.Sprintf("p%d-r%d", pid, r))
					_, setErr := p.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour})
					require.NoError(t, setErr)
				}
			}

			// Verify all 60 entries are queued and unapplied before PersistAndApplyCommitted.
			queued := g.applyQ.Len()
			require.Equal(t, rounds*len(partIDs), queued)

			require.NoError(t, g.PersistAndApplyCommitted())

			// Verify all 6 partitions persisted every key and exact PartitionSeq.
			for _, pid := range partIDs {
				p := g.partition(pid)
				require.Equal(t, partition.PartitionSeq(rounds), p.rawEng.AppliedPartitionSeq())
				require.Equal(t, partition.PartitionSeq(rounds), p.tbl.AppliedPartitionSeq())
				require.Equal(t, int64(0), p.tbl.OverlayBytes(), "overlay must be empty after span apply")
				for r := 0; r < rounds; r++ {
					k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", fmt.Sprintf("k-%02d", r))
					_, pinned, ok, getErr := p.rawEng.Get(k)
					require.NoError(t, getErr)
					require.True(t, ok, "missing key p=%d r=%d", pid, r)
					require.Equal(t, []byte(fmt.Sprintf("p%d-r%d", pid, r)), pinned.Bytes)
					pinned.Release()
				}
			}
			appliedAfterPhase1 := g.AppliedLSN()
			require.GreaterOrEqual(t, appliedAfterPhase1, uint64(rounds*len(partIDs)))

			// Phase 2: Mid-stream control op (Freeze partition 2) strictly fences
			// the multi-partition span before the control op.
			for _, pid := range partIDs {
				p := g.partition(pid)
				k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", "pre-freeze")
				_, setErr := p.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("before"), TTL: time.Hour})
				require.NoError(t, setErr)
			}
			freezeResp, freezeErr := g.FreezePartition(ctx, PartFreezeReq{
				PartitionID:   2,
				ExpectedEpoch: 1,
			})
			require.NoError(t, freezeErr)
			require.True(t, freezeResp.Committed)
			require.Equal(t, partition.PartitionSeq(rounds+1), freezeResp.FrozenAtSeq)

			// Stage post-freeze writes on active siblings (1, 3, 4, 5, 6).
			for _, pid := range []partition.PartitionID{1, 3, 4, 5, 6} {
				p := g.partition(pid)
				k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", "post-freeze")
				_, setErr := p.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("after"), TTL: time.Hour})
				require.NoError(t, setErr)
			}
			// Apply all queued spans + mid-stream Freeze control op.
			require.NoError(t, g.PersistAndApplyCommitted())

			// Partition 2 must be frozen at rounds+1 with its pre-freeze key persisted.
			p2 := g.partition(2)
			require.Equal(t, pebblepool.StateFrozen, p2.rawEng.Meta().State)
			require.Equal(t, uint64(rounds+1), p2.rawEng.Meta().FrozenAtSeq)
			require.Equal(t, partition.PartitionSeq(rounds+1), p2.rawEng.AppliedPartitionSeq())
			_, pinned, ok, err := p2.rawEng.Get(makeDirKey(t, 2, kvstore.KindValue, "ns", "dir", "pre-freeze"))
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, []byte("before"), pinned.Bytes)
			pinned.Release()

			// Siblings must have both pre-freeze and post-freeze keys persisted.
			for _, pid := range []partition.PartitionID{1, 3, 4, 5, 6} {
				p := g.partition(pid)
				require.Equal(t, partition.PartitionSeq(rounds+2), p.rawEng.AppliedPartitionSeq())
				for _, suffix := range []string{"pre-freeze", "post-freeze"} {
					_, pVal, found, getErr := p.rawEng.Get(makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", suffix))
					require.NoError(t, getErr)
					require.True(t, found)
					pVal.Release()
				}
			}

			// Phase 3: Flush DB to checkpoint current state, then stage additional
			// interleaved writes across siblings WITHOUT applying to engine, close,
			// and reopen to verify WAL recovery from GroupMeta.AppliedGroupLSN.
			if usePebble {
				require.NoError(t, pebbleDB.Flush())
			} else {
				require.NoError(t, memDB.Flush())
			}
			for _, pid := range []partition.PartitionID{1, 3, 4, 5, 6} {
				p := g.partition(pid)
				k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", "wal-replay")
				_, setErr := p.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte(fmt.Sprintf("recovered-%d", pid)), TTL: time.Hour})
				require.NoError(t, setErr)
			}
			// Close WITHOUT calling PersistAndApplyCommitted so the last 5 writes exist only in WAL.
			require.NoError(t, g.Close())

			// Reopen and replay WAL tail into Pebble/MemDB.
			g2 := openGroup(false)
			defer func() { _ = g2.Close() }()
			require.NoError(t, g2.SyncPartitionsFromTable(tbl))
			require.NoError(t, g2.PersistAndApplyCommitted())

			for _, pid := range []partition.PartitionID{1, 3, 4, 5, 6} {
				p := g2.partition(pid)
				require.NotNil(t, p)
				require.Equal(t, partition.PartitionSeq(rounds+3), p.rawEng.AppliedPartitionSeq())
				k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", "wal-replay")
				_, pVal, found, getErr := p.rawEng.Get(k)
				require.NoError(t, getErr)
				require.True(t, found, "WAL-replayed key missing on partition %d", pid)
				require.Equal(t, []byte(fmt.Sprintf("recovered-%d", pid)), pVal.Bytes)
				pVal.Release()
			}
			// Partition 2 remains frozen at rounds+1.
			p2Rec := g2.partition(2)
			require.NotNil(t, p2Rec)
			require.Equal(t, pebblepool.StateFrozen, p2Rec.rawEng.Meta().State)
			require.Equal(t, partition.PartitionSeq(rounds+1), p2Rec.rawEng.AppliedPartitionSeq())
		})
	}
}

// TestKVGroupMultiPartitionSpanBatchErrorPreservesOverlay verifies that when one
// partition in an interleaved multi-partition span fails in Pebble/MemDB (e.g.,
// StateFrozen), NO sibling partition drops its overlay records or advances its
// engine watermarks, and once unblocked a subsequent retry applies every
// partition cleanly.
func TestKVGroupMultiPartitionSpanBatchErrorPreservesOverlay(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			const groupID uint32 = 92
			partIDs := []partition.PartitionID{1, 2, 3, 4}

			g, _, _ := openTestKVGroupPair(t, groupID, usePebble, true, clk)
			tbl := makeKVGroupTestTable(groupID, partIDs...)
			require.NoError(t, g.SyncPartitionsFromTable(tbl))

			// Stage interleaved writes across all 4 partitions.
			for r := 0; r < 3; r++ {
				for _, pid := range partIDs {
					p := g.partition(pid)
					k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", fmt.Sprintf("k-%d", r))
					_, err := p.tbl.Set(ctx, kvstore.SetReq{
						Key:   k,
						Value: []byte(fmt.Sprintf("val-%d-%d", pid, r)),
						TTL:   time.Hour,
					})
					require.NoError(t, err)
				}
			}

			// Directly freeze partition 3 at the storage layer (without advancing
			// groupAppliedLSN) so the multi-partition batch fails atomically.
			p3 := g.partition(3)
			require.NoError(t, p3.rawEng.ApplyControlMeta(pebblepool.PartitionMeta{
				State:       pebblepool.StateFrozen,
				FrozenEpoch: 1,
				FrozenAtSeq: 0,
			}, 0))

			err := g.applyUpTo(g.rt.CommittedLSN())
			require.ErrorIs(t, err, pebblepool.ErrPartitionFrozen)

			// Verify ZERO sibling partitions dropped overlay records or updated storage.
			require.Equal(t, uint64(0), g.AppliedGroupLSN.Load())
			require.Equal(t, uint64(0), g.AppliedLSN())
			for _, pid := range partIDs {
				p := g.partition(pid)
				require.Equal(t, uint64(0), p.rawEng.AppliedLSN(), "partition %d engine LSN must remain 0", pid)
				require.Equal(t, partition.PartitionSeq(0), p.rawEng.AppliedPartitionSeq(), "partition %d engine seq must remain 0", pid)
				require.Greater(t, p.tbl.OverlayBytes(), int64(0), "partition %d overlay records must be preserved", pid)

				// Every key must still be readable from the overlay.
				for r := 0; r < 3; r++ {
					k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", fmt.Sprintf("k-%d", r))
					_, gotVal, getErr := p.tbl.Get(ctx, k, nil)
					require.NoError(t, getErr, "overlay key missing on partition %d r=%d", pid, r)
					require.Equal(t, []byte(fmt.Sprintf("val-%d-%d", pid, r)), gotVal)
				}
			}

			// Unfreeze partition 3 at epoch 2 at the storage layer and retry apply.
			if usePebble {
				require.NoError(t, p3.pebbleHandle.Unfreeze(2, 0))
			} else {
				require.NoError(t, p3.memHandle.Unfreeze(2, 0))
			}

			require.NoError(t, g.PersistAndApplyCommitted())

			// All 4 partitions must now be applied cleanly with empty overlays.
			require.GreaterOrEqual(t, g.AppliedLSN(), uint64(12))
			for _, pid := range partIDs {
				p := g.partition(pid)
				require.Equal(t, partition.PartitionSeq(3), p.rawEng.AppliedPartitionSeq())
				require.Equal(t, int64(0), p.tbl.OverlayBytes())
				for r := 0; r < 3; r++ {
					k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "dir", fmt.Sprintf("k-%d", r))
					_, pinned, ok, getErr := p.rawEng.Get(k)
					require.NoError(t, getErr)
					require.True(t, ok, "applied key missing on partition %d r=%d", pid, r)
					require.Equal(t, []byte(fmt.Sprintf("val-%d-%d", pid, r)), pinned.Bytes)
					pinned.Release()
				}
			}
		})
	}
}

func BenchmarkKVGroupInterleavedApply(b *testing.B) {
	const (
		groupID      uint32 = 100
		numParts            = 6
		batchEntries        = 120 // 20 interleaved writes per partition per applyUpTo call
	)
	partIDs := make([]partition.PartitionID, numParts)
	for i := range partIDs {
		partIDs[i] = partition.PartitionID(i + 1)
	}

	for _, valSize := range []int{256, 4096} {
		val := bytes.Repeat([]byte("x"), valSize)
		for _, tc := range []struct {
			name       string
			wrapEngine func(kvengine.Engine) kvengine.Engine
		}{
			{name: "multi_partition_span", wrapEngine: nil},
			{name: "single_partition_run_fallback", wrapEngine: func(e kvengine.Engine) kvengine.Engine { return e }},
		} {
			b.Run(fmt.Sprintf("%dB/%s", valSize, tc.name), func(b *testing.B) {
				clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
				wfs := sim.NewSimFS(sim.NewRand(10007))
				w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithDisableSync(true))
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = w.Close() }()
				wc := wal.NewNodeWALCoordinator(w, clk)
				defer func() { _ = wc.Close() }()

				pfs := vfs.NewMem()
				pool, err := pebblepool.Open(pebblepool.PoolConfig{
					Dir:           "kvpool-bench",
					FS:            pfs,
					Class:         pebblepool.ClassKV,
					NumDBs:        1,
					MemTableBytes: 64 << 20,
					Clock:         clk,
				})
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = pool.Close() }()

				g, err := OpenKVGroup(KVGroupConfig{
					GroupID:          groupID,
					NodeID:           "n1",
					Clock:            clk,
					WALCoord:         wc,
					WAL:              w,
					PebbleDB:         pool.DBForGroup(groupID),
					PebbleFS:         pfs,
					SnapshotDir:      "shard-100/kv",
					MetaFS:           sim.NewSimFS(sim.NewRand(10011)),
					DeferEngineApply: true,
					wrapEngine:       tc.wrapEngine,
				})
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = g.Close() }()

				tbl := makeKVGroupTestTable(groupID, partIDs...)
				if err := g.SyncPartitionsFromTable(tbl); err != nil {
					b.Fatal(err)
				}

				// Pre-encode mutation envelopes (header + payload) for each slot so
				// staging inside StopTimer takes microseconds rather than WAL I/O.
				payloads := make([][]byte, batchEntries)
				for i := 0; i < batchEntries; i++ {
					var tenant [32]byte
					tenant[0] = byte((i % numParts) + 1)
					k, err := kvstore.NewKey(tenant, kvstore.KindValue, "bench", fmt.Sprintf("k-%04d", i))
					if err != nil {
						b.Fatal(err)
					}
					body := kvengine.AppendMutation(nil, kvengine.Mutation{
						Op:    kvengine.OpPut,
						Key:   k,
						Meta:  kvstore.Meta{Version: 1, ValueLen: uint32(len(val))},
						Value: val,
					})
					buf := make([]byte, partition.EnvelopeHeaderSize+len(body))
					copy(buf[partition.EnvelopeHeaderSize:], body)
					payloads[i] = buf
				}

				var nextLSN uint64
				var partSeqs [numParts]partition.PartitionSeq

				b.ResetTimer()
				var applyDur time.Duration
				for iter := 0; iter < b.N; iter++ {
					b.StopTimer()
					for i := 0; i < batchEntries; i++ {
						pIdx := i % numParts
						nextLSN++
						partSeqs[pIdx]++
						if err := partition.PutEnvelopeHeader(payloads[i][:partition.EnvelopeHeaderSize], partition.MutationEnvelope{
							PartitionID:    partIDs[pIdx],
							OwnershipEpoch: 1,
							FirstSeq:       partSeqs[pIdx],
							BatchCount:     1,
						}); err != nil {
							b.Fatal(err)
						}
						if err := g.staging.Add(nextLSN, payloads[i]); err != nil {
							b.Fatal(err)
						}
					}
					g.staging.AdvanceCommit(nextLSN)
					b.StartTimer()
					t0 := time.Now()
					if err := g.applyUpTo(nextLSN); err != nil {
						b.Fatal(err)
					}
					applyDur += time.Since(t0)
				}
				b.StopTimer()
				totalEntries := float64(b.N * batchEntries)
				if applyDur > 0 {
					b.ReportMetric(float64(applyDur.Nanoseconds())/totalEntries, "ns/entry")
					b.ReportMetric(totalEntries/applyDur.Seconds(), "entries/sec")
				}
			})
		}
	}
}

// TestKVGroupSweepRoundRobinFairness verifies that KVGroup rotates its active
// sweep partition list by PartitionID across passes and sweep ticks so a noisy
// lower-ID partition with > batchLimit live or continuously expiring keys can
// never starve higher-ID partitions in the same KVGroup.
func TestKVGroupSweepRoundRobinFairness(t *testing.T) {
	t.Run("active_sweep_partition_rotation_and_cursor_stability", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		g, _, _ := openTestKVGroupPair(t, 70, false, false, clk)
		tbl := makeKVGroupTestTable(70, 10, 20, 30)
		require.NoError(t, g.SyncPartitionsFromTable(tbl))

		for _, pid := range []partition.PartitionID{10, 20, 30} {
			k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "rr", fmt.Sprintf("k-%d", pid))
			_, err := g.TableForPartition(pid).Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v"), TTL: time.Hour})
			require.NoError(t, err)
		}

		idsOf := func(parts []*kvGroupPartition) []partition.PartitionID {
			out := make([]partition.PartitionID, len(parts))
			for i, p := range parts {
				out[i] = p.PartID
			}
			return out
		}

		require.Equal(t, partition.PartitionID(0), g.NextSweepPartitionID())
		require.Equal(t, []partition.PartitionID{10, 20, 30}, idsOf(g.ActiveSweepPartitions(true)))

		g.SetNextSweepPartitionID(11)
		require.Equal(t, []partition.PartitionID{20, 30, 10}, idsOf(g.ActiveSweepPartitions(true)))

		g.SetNextSweepPartitionID(21)
		require.Equal(t, []partition.PartitionID{30, 10, 20}, idsOf(g.ActiveSweepPartitions(true)))

		// Cursor beyond highest PartitionID wraps cleanly to the lowest PartitionID.
		g.SetNextSweepPartitionID(31)
		require.Equal(t, []partition.PartitionID{10, 20, 30}, idsOf(g.ActiveSweepPartitions(true)))

		// Partition removal (freeze) keeps cursor stable on the next >= PartitionID.
		g.SetNextSweepPartitionID(11)
		resp, err := g.FreezePartition(ctx, PartFreezeReq{PartitionID: 20, ExpectedEpoch: 1})
		require.NoError(t, err)
		require.True(t, resp.Committed)
		require.Equal(t, []partition.PartitionID{30, 10}, idsOf(g.ActiveSweepPartitions(true)))

		// ResetSweepCursors resets the round-robin cursor back to 0.
		g.ResetSweepCursors()
		require.Equal(t, partition.PartitionID(0), g.NextSweepPartitionID())
		require.Equal(t, []partition.PartitionID{10, 30}, idsOf(g.ActiveSweepPartitions(true)))
	})

	t.Run("sweepMountedKVShards_does_not_starve_higher_partitions", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		const (
			shardID    uint32 = 1
			batchLimit        = 16
		)
		node, err := NewNode(NodeConfig{
			NodeID:            "n-rr-sweep",
			Addr:              "n-rr-sweep:9000",
			AZ:                "az-a",
			BootID:            "boot-rr",
			DataDir:           t.TempDir(),
			Clock:             clk,
			WALFS:             sim.NewSimFS(sim.NewRand(9701)),
			KVUseMemEngine:    true,
			KVSweepBatchLimit: batchLimit,
			KeyTTL:            time.Hour,
			ClaimTTL:          time.Hour,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = node.Close() })

		tbl := NewTable()
		tbl.Version = 1
		tbl.RF = 1
		tbl.Nodes["n-rr-sweep"] = NodeRow{ID: "n-rr-sweep", Addr: "n-rr-sweep:9000", BootID: "boot-rr"}
		tbl.Shards[shardID] = ShardRow{
			ShardID:          shardID,
			Kind:             ShardKindKV,
			Primary:          "n-rr-sweep",
			PrimaryBootID:    "boot-rr",
			Replicas:         []string{"n-rr-sweep"},
			InSync:           []string{"n-rr-sweep"},
			Term:             1,
			MinCommittedTerm: 1,
			Epoch:            1,
		}
		tbl.KVShardIDs = []uint32{shardID}
		tbl.Partitions = map[partition.PartitionID]PartitionRow{
			1: {PartitionID: 1, Kind: ShardKindKV, OwnerGroupID: shardID, OwnershipEpoch: 1, OwnerActivated: true},
			2: {PartitionID: 2, Kind: ShardKindKV, OwnerGroupID: shardID, OwnershipEpoch: 1, OwnerActivated: true},
			3: {PartitionID: 3, Kind: ShardKindKV, OwnerGroupID: shardID, OwnershipEpoch: 1, OwnerActivated: true},
		}

		appendTermOneBarriers(t, node, shardID)
		require.NoError(t, node.ReconcileTable(ctx, tbl))
		rep := node.Replica(shardID)
		require.NotNil(t, rep)
		rep.OnReportAckTagged(1, 1, clk.MonoNow(), time.Hour, clk.NowMS())
		require.True(t, rep.IsOpen())
		require.NoError(t, rep.CheckPrimaryWrite())

		g := node.KVGroup(shardID)
		require.NotNil(t, g)
		p1 := g.TableForPartition(1)
		p2 := g.TableForPartition(2)
		p3 := g.TableForPartition(3)
		require.NotNil(t, p1)
		require.NotNil(t, p2)
		require.NotNil(t, p3)

		// Scenario A: Partition 1 holds 160 (> 10*batchLimit) LIVE TTL keys;
		// partitions 2 and 3 hold expired keys. Without round-robin rotation,
		// partition 1 would burn the entire batchLimit on every tick for 10+
		// ticks until it wrapped, starving partitions 2 and 3.
		for i := 0; i < batchLimit*10; i++ {
			k := makeDirKey(t, 1, kvstore.KindValue, "ns", "live", fmt.Sprintf("p1-live-%03d", i))
			_, err = p1.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("live"), TTL: 2 * time.Hour})
			require.NoError(t, err)
		}
		p2Keys := make([]kvstore.Key, 6)
		p3Keys := make([]kvstore.Key, 6)
		for i := range p2Keys {
			p2Keys[i] = makeDirKey(t, 2, kvstore.KindValue, "ns", "exp", fmt.Sprintf("p2-exp-%02d", i))
			_, err = p2.Set(ctx, kvstore.SetReq{Key: p2Keys[i], Value: []byte("v2"), TTL: 10 * time.Second})
			require.NoError(t, err)
			p3Keys[i] = makeDirKey(t, 3, kvstore.KindValue, "ns", "exp", fmt.Sprintf("p3-exp-%02d", i))
			_, err = p3.Set(ctx, kvstore.SetReq{Key: p3Keys[i], Value: []byte("v3"), TTL: 10 * time.Second})
			require.NoError(t, err)
		}

		// Advance clock past 10s TTL (P1 keys remain live with 2h TTL).
		clk.Advance(time.Minute)
		require.NoError(t, node.PersistKVCommitsNow())
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))

		// Pin per-partition cursors to keyspace start (nil) so Tick 1 deterministically
		// hits P1's 160 live keys and exhausts batchLimit=16 on P1.
		g.partition(1).setSweepCursor(nil)
		g.partition(2).setSweepCursor(nil)
		g.partition(3).setSweepCursor(nil)

		cursors := make(map[uint32][]byte)
		initialized := make(map[uint32]bool)
		node.sweepDirty.MarkDirty(shardID)

		// Tick 1: P1 consumes batchLimit=16 scanning live keys and advances nextSweepPartID to 2.
		node.sweepMountedKVShards(ctx, cursors, initialized)
		require.Equal(t, partition.PartitionID(2), g.NextSweepPartitionID())

		// Tick 2: starts at P2 (then P3) and sweeps all 12 expired keys cleanly
		// without waiting for P1's 160 live keys to wrap!
		node.sweepMountedKVShards(ctx, cursors, initialized)
		require.NoError(t, node.PersistKVCommitsNow())
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))

		for i, k := range p2Keys {
			_, found, getErr := g.partition(2).rawEng.GetMeta(k)
			require.NoError(t, getErr)
			require.False(t, found, "partition 2 expired key %d must be swept", i)
		}
		for i, k := range p3Keys {
			_, found, getErr := g.partition(3).rawEng.GetMeta(k)
			require.NoError(t, getErr)
			require.False(t, found, "partition 3 expired key %d must be swept", i)
		}

		// Scenario B: Continuous expired-key churn on P1 (> maxAdaptiveSweepPasses*batchLimit)
		// alongside expired keys on P2. A SINGLE sweepMountedKVShards tick must
		// rotate across adaptive passes and sweep P2's expired keys immediately!
		g.ResetSweepCursors()
		for i := 0; i < batchLimit*10; i++ {
			k := makeDirKey(t, 1, kvstore.KindValue, "ns", "churn", fmt.Sprintf("p1-exp-%03d", i))
			_, err = p1.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("exp"), TTL: 10 * time.Second})
			require.NoError(t, err)
		}
		p2ChurnKeys := make([]kvstore.Key, 5)
		for i := range p2ChurnKeys {
			p2ChurnKeys[i] = makeDirKey(t, 2, kvstore.KindValue, "ns", "churn", fmt.Sprintf("p2-churn-%02d", i))
			_, err = p2.Set(ctx, kvstore.SetReq{Key: p2ChurnKeys[i], Value: []byte("v2"), TTL: 10 * time.Second})
			require.NoError(t, err)
		}

		clk.Advance(time.Minute)
		require.NoError(t, node.PersistKVCommitsNow())
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))

		g.partition(1).setSweepCursor(nil)
		g.partition(2).setSweepCursor(nil)

		node.sweepDirty.MarkDirty(shardID)
		node.sweepMountedKVShards(ctx, cursors, initialized)
		require.NoError(t, node.PersistKVCommitsNow())
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))

		for i, k := range p2ChurnKeys {
			_, found, getErr := g.partition(2).rawEng.GetMeta(k)
			require.NoError(t, getErr)
			require.False(t, found, "partition 2 expired key %d must be swept in same tick despite P1 churn", i)
		}
	})
}
