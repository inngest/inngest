package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// prereqZeroFileKey identifies one file in a synthetic FileSnapshotStore used
// to test zero-byte snapshot file handling during catchup.
type prereqZeroFileKey struct {
	family SnapshotFileFamily
	name   string
}

type prereqZeroFileStore struct {
	*IdemStore
	tag   string
	files map[prereqZeroFileKey][]byte

	mu              sync.Mutex
	chunkReadCalls  map[prereqZeroFileKey]int
	chunkWriteCalls map[prereqZeroFileKey]int
	finalizeCalls   map[prereqZeroFileKey]int
	installed       map[prereqZeroFileKey][]byte
	installedFinal  map[prereqZeroFileKey]bool
	failWipe        atomic.Bool
	wipes           atomic.Int64
	closes          atomic.Int64
	reclaims        atomic.Int64
}

func newPrereqZeroFileStore(idem *IdemStore, tag string, files map[prereqZeroFileKey][]byte) *prereqZeroFileStore {
	return &prereqZeroFileStore{
		IdemStore:       idem,
		tag:             tag,
		files:           files,
		chunkReadCalls:  make(map[prereqZeroFileKey]int),
		chunkWriteCalls: make(map[prereqZeroFileKey]int),
		finalizeCalls:   make(map[prereqZeroFileKey]int),
	}
}

func (s *prereqZeroFileStore) SnapshotEngineTag() string { return s.tag }

func (s *prereqZeroFileStore) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	s.SetCommittedLSN(snapLSN)
	return ctx.Err()
}

func (s *prereqZeroFileStore) PinSnapshotWithHandle(snapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	out := make([]SnapshotFile, 0, len(s.files))
	for k, data := range s.files {
		out = append(out, SnapshotFile{
			Family: k.family,
			Name:   k.name,
			Size:   int64(len(data)),
		})
	}
	return 1, snapLSN, out, func() {}, nil
}

func (s *prereqZeroFileStore) ReadSnapshotChunkForPin(_ uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	k := prereqZeroFileKey{family: family, name: name}
	s.mu.Lock()
	s.chunkReadCalls[k]++
	data, ok := s.files[k]
	s.mu.Unlock()
	if !ok {
		return 0, fmt.Errorf("missing file %q", name)
	}
	return copy(buf, data[off:]), nil
}

func (s *prereqZeroFileStore) WipeForInstall() error {
	s.wipes.Add(1)
	if s.failWipe.Load() {
		return errors.New("injected wipe error")
	}
	s.mu.Lock()
	s.installed = make(map[prereqZeroFileKey][]byte)
	s.installedFinal = make(map[prereqZeroFileKey]bool)
	s.mu.Unlock()
	return nil
}

func (s *prereqZeroFileStore) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	k := prereqZeroFileKey{family: family, name: name}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chunkWriteCalls[k]++
	if off != int64(len(s.installed[k])) {
		return fmt.Errorf("unexpected write offset %d for %q (have %d)", off, name, len(s.installed[k]))
	}
	if s.installed[k] == nil {
		s.installed[k] = []byte{}
	}
	s.installed[k] = append(s.installed[k], data...)
	return nil
}

func (s *prereqZeroFileStore) FinalizeSnapshotFile(family SnapshotFileFamily, name string, _ uint32) error {
	k := prereqZeroFileKey{family: family, name: name}
	s.mu.Lock()
	s.finalizeCalls[k]++
	s.installedFinal[k] = true
	s.mu.Unlock()
	return nil
}

func (s *prereqZeroFileStore) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return s.Restore(nil, term, snapLSN, prefixHash)
}

func (s *prereqZeroFileStore) AbortSnapshotInstall() {}

func (s *prereqZeroFileStore) ReclaimWAL() error {
	s.reclaims.Add(1)
	return s.IdemStore.ReclaimWAL()
}

func (s *prereqZeroFileStore) Close() error {
	s.closes.Add(1)
	return s.IdemStore.Close()
}

func prereqTwoNodeKVTable(t *testing.T, clk *sim.SimClock) (*MemCoordinator, *Table, uint32, string, string) {
	t.Helper()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	tbl, err := coord.Propose(context.Background(), Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "boot-n1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "boot-n2"},
		},
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  1,
	})
	require.NoError(t, err)
	shardID := tbl.KVShardIDs[0]
	row, ok := tbl.Shard(shardID)
	require.True(t, ok)
	followerID := row.Replicas[1]
	if followerID == row.Primary {
		followerID = row.Replicas[0]
	}
	tbl, err = coord.Propose(context.Background(), Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         followerID,
	})
	require.NoError(t, err)
	return coord, tbl, shardID, row.Primary, followerID
}

// TestKVPrereqZeroByteSnapshotFilesCatchup verifies both sides of zero-byte
// snapshot file handling:
//   - Primary pre-marks zero-byte files in sess.servedFiles and sets
//     sess.allFilesServed = true once all non-zero files (or zero files) are
//     served.
//   - Follower invokes WriteSnapshotChunk(family, name, 0, nil) followed by
//     FinalizeSnapshotFile(family, name) with zero chunk RPCs.
func TestKVPrereqZeroByteSnapshotFilesCatchup(t *testing.T) {
	t.Run("all zero-byte files mark allFilesServed immediately and create files on follower", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		coord, tbl, shardID, primaryID, followerID := prereqTwoNodeKVTable(t, clk)
		mt := NewMemTransport(clk)

		zeroFiles := map[prereqZeroFileKey][]byte{
			{family: SnapshotFamilyBlock, name: "marker.manifest.000001"}:       {},
			{family: SnapshotFamilyBlock, name: "marker.format-version.000019"}: {},
			{family: SnapshotFamilyBlock, name: "000002.log"}:                   {},
		}

		makeRep := func(nodeID string, seed uint64, files map[prereqZeroFileKey][]byte) (*prereqZeroFileStore, *Replica) {
			w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			wc := wal.NewNodeWALCoordinator(w, clk)
			idem, err := NewIdemStore(IdemStoreConfig{
				ShardID:        shardID,
				Clock:          clk,
				WALCoord:       wc,
				SnapFS:         sim.NewSimFS(sim.NewRand(seed + 100)),
				DefaultTTL:     time.Hour,
				CommitTracking: true,
			})
			require.NoError(t, err)
			st := newPrereqZeroFileStore(idem, "zero-files/1", files)
			addr := nodeID + ":9000"
			rep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				Kind:              ShardKindKV,
				NodeID:            nodeID,
				BootID:            "boot-" + nodeID,
				SelfAddr:          addr,
				Clock:             clk,
				WALCoord:          wc,
				Coordinator:       coord,
				Transport:         mt.Client(addr),
				Store:             st,
				CatchupChunkBytes: 32,
			})
			require.NoError(t, err)
			mt.Register(addr, rep.HandleRPC)
			t.Cleanup(func() {
				rep.Stop()
				_ = st.Close()
				_ = wc.Close()
			})
			return st, rep
		}

		pStore, pRep := makeRep(primaryID, 7101, zeroFiles)
		fStore, fRep := makeRep(followerID, 7102, nil)

		require.NoError(t, fRep.ApplyTable(ctx, tbl))
		require.NoError(t, pRep.ApplyTable(ctx, tbl))
		pRep.OnReportAck(clk.MonoNow(), 30*time.Second, clk.NowMS())

		// Direct HandleCatchupStart check: sess.allFilesServed must already be
		// true when every snapshot file has size 0.
		startResp := pRep.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           shardID,
			SessionID:         42,
			FollowerID:        followerID,
			FollowerAddr:      followerID + ":9000",
			NeedsFullSnapshot: true,
		})
		require.True(t, startResp.OK, "err=%s", startResp.ErrMsg)
		pRep.catchupMu.Lock()
		sess := pRep.catchupSessions[42]
		require.NotNil(t, sess)
		sess.mu.Lock()
		require.True(t, sess.allFilesServed, "all zero-byte snapshot files must mark allFilesServed immediately")
		require.Len(t, sess.servedFiles, len(zeroFiles))
		sess.mu.Unlock()
		pRep.catchupMu.Unlock()

		doneResp := pRep.HandleCatchupDone(CatchupDoneReqMsg{
			ShardID:    shardID,
			SessionID:  42,
			FollowerID: followerID,
			Abort:      true,
		})
		require.True(t, doneResp.OK)

		// Full follower catchup must create and finalize every 0-byte file via
		// WriteSnapshotChunk(..., 0, nil) + FinalizeSnapshotFile without any
		// chunk RPC to the primary.
		require.NoError(t, fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(7103))))

		pStore.mu.Lock()
		require.Empty(t, pStore.chunkReadCalls, "zero-byte files must not trigger chunk RPCs")
		pStore.mu.Unlock()

		fStore.mu.Lock()
		for k := range zeroFiles {
			require.Equal(t, 1, fStore.chunkWriteCalls[k], "expected one zero-byte WriteSnapshotChunk for %+v", k)
			require.Equal(t, 1, fStore.finalizeCalls[k], "expected one FinalizeSnapshotFile for %+v", k)
			data, exists := fStore.installed[k]
			require.True(t, exists, "zero-byte file %+v must exist on follower", k)
			require.Empty(t, data)
			require.True(t, fStore.installedFinal[k])
		}
		fStore.mu.Unlock()
	})

	t.Run("mixed non-zero and zero-byte files mark allFilesServed once non-zero files finish", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		coord, tbl, shardID, primaryID, followerID := prereqTwoNodeKVTable(t, clk)
		mt := NewMemTransport(clk)

		sstBytes := bytes.Repeat([]byte("sst-data-"), 12)
		manifestBytes := []byte("manifest-payload-12345")
		mixedFiles := map[prereqZeroFileKey][]byte{
			{family: SnapshotFamilyBlock, name: "000005.sst"}:                   sstBytes,
			{family: SnapshotFamilyBlock, name: "MANIFEST-000001"}:              manifestBytes,
			{family: SnapshotFamilyBlock, name: "marker.manifest.000001"}:       {},
			{family: SnapshotFamilyBlock, name: "marker.format-version.000019"}: {},
			{family: SnapshotFamilyBlock, name: "000002.log"}:                   {},
		}

		makeRep := func(nodeID string, seed uint64, files map[prereqZeroFileKey][]byte) (*prereqZeroFileStore, *Replica) {
			w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			wc := wal.NewNodeWALCoordinator(w, clk)
			idem, err := NewIdemStore(IdemStoreConfig{
				ShardID:        shardID,
				Clock:          clk,
				WALCoord:       wc,
				SnapFS:         sim.NewSimFS(sim.NewRand(seed + 100)),
				DefaultTTL:     time.Hour,
				CommitTracking: true,
			})
			require.NoError(t, err)
			st := newPrereqZeroFileStore(idem, "mixed-files/1", files)
			addr := nodeID + ":9000"
			rep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				Kind:              ShardKindKV,
				NodeID:            nodeID,
				BootID:            "boot-" + nodeID,
				SelfAddr:          addr,
				Clock:             clk,
				WALCoord:          wc,
				Coordinator:       coord,
				Transport:         mt.Client(addr),
				Store:             st,
				CatchupChunkBytes: 32,
			})
			require.NoError(t, err)
			mt.Register(addr, rep.HandleRPC)
			t.Cleanup(func() {
				rep.Stop()
				_ = st.Close()
				_ = wc.Close()
			})
			return st, rep
		}

		pStore, pRep := makeRep(primaryID, 7111, mixedFiles)
		fStore, fRep := makeRep(followerID, 7112, nil)

		require.NoError(t, fRep.ApplyTable(ctx, tbl))
		require.NoError(t, pRep.ApplyTable(ctx, tbl))
		pRep.OnReportAck(clk.MonoNow(), 30*time.Second, clk.NowMS())

		startResp := pRep.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           shardID,
			SessionID:         77,
			FollowerID:        followerID,
			FollowerAddr:      followerID + ":9000",
			NeedsFullSnapshot: true,
		})
		require.True(t, startResp.OK, "err=%s", startResp.ErrMsg)

		pRep.catchupMu.Lock()
		sess := pRep.catchupSessions[77]
		require.NotNil(t, sess)
		sess.mu.Lock()
		require.False(t, sess.allFilesServed, "non-zero files are not served yet")
		require.Len(t, sess.servedFiles, 3, "three zero-byte files should be pre-marked served")
		sess.mu.Unlock()
		pRep.catchupMu.Unlock()

		// Stream the two non-zero files; once both hit EOF, allFilesServed must flip true.
		for _, fname := range []string{"000005.sst", "MANIFEST-000001"} {
			cResp := pRep.HandleCatchupBlockChunk(CatchupChunkReqMsg{
				ShardID:   shardID,
				SessionID: 77,
				Filename:  fname,
				Offset:    0,
				Length:    1024,
			})
			require.True(t, cResp.OK)
			require.True(t, cResp.EOF)
		}

		sess.mu.Lock()
		require.True(t, sess.allFilesServed, "allFilesServed must become true once all non-zero files finish streaming")
		require.Len(t, sess.servedFiles, len(mixedFiles))
		sess.mu.Unlock()

		doneResp := pRep.HandleCatchupDone(CatchupDoneReqMsg{
			ShardID:    shardID,
			SessionID:  77,
			FollowerID: followerID,
			Abort:      true,
		})
		require.True(t, doneResp.OK)

		// Also run full end-to-end follower catchup and verify every file (both
		// non-zero and zero-byte) is installed identically on the follower.
		pStore.mu.Lock()
		clear(pStore.chunkReadCalls)
		pStore.mu.Unlock()

		require.NoError(t, fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(7113))))

		fStore.mu.Lock()
		for k, want := range mixedFiles {
			got, ok := fStore.installed[k]
			require.True(t, ok, "missing file %+v", k)
			require.Equal(t, want, got, "content mismatch for %+v", k)
			require.True(t, fStore.installedFinal[k])
		}
		fStore.mu.Unlock()

		pStore.mu.Lock()
		require.Zero(t, pStore.chunkReadCalls[prereqZeroFileKey{family: SnapshotFamilyBlock, name: "marker.manifest.000001"}])
		require.Zero(t, pStore.chunkReadCalls[prereqZeroFileKey{family: SnapshotFamilyBlock, name: "000002.log"}])
		require.Positive(t, pStore.chunkReadCalls[prereqZeroFileKey{family: SnapshotFamilyBlock, name: "000005.sst"}])
		pStore.mu.Unlock()
	})
}

// TestKVPrereqReplicaWiresCommitTrackingAndWaiterForKVShard verifies that a
// KVShard passed via ReplicaConfig.Store receives EnableCommitTracking(true)
// at NewReplica, a live ReadCommitWaiter upon primary promotion, and clean
// detach + retained commit tracking on deposition.
func TestKVPrereqReplicaWiresCommitTrackingAndWaiterForKVShard(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	coord, tbl, shardID, primaryID, _ := prereqTwoNodeKVTable(t, clk)
	mt := NewMemTransport(clk)

	w, err := wal.Open(sim.NewSimFS(sim.NewRand(7201)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = memPool.Close() })

	kvSh, err := OpenKVGroup(KVGroupConfig{
		GroupID:        shardID,
		Clock:          clk,
		WALCoord:       wc,
		MemDB:          memPool.DBForGroup(shardID),
		CommitTracking: false, // NewReplica must promote this to true.
		StartFenced:    true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kvSh.Close() })
	require.False(t, kvSh.rt.CommitTracking())
	require.Nil(t, kvSh.GetReadCommitWaiter())

	addr := primaryID + ":9000"
	// Intentionally leave Kind unset to also verify withDefaults infers ShardKindKV.
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     shardID,
		NodeID:      primaryID,
		BootID:      "boot-" + primaryID,
		SelfAddr:    addr,
		Clock:       clk,
		WALCoord:    wc,
		Coordinator: coord,
		Transport:   mt.Client(addr),
		Store:       kvSh,
	})
	require.NoError(t, err)
	t.Cleanup(rep.Stop)

	require.Equal(t, ShardKindKV, rep.Kind())
	require.True(t, kvSh.rt.CommitTracking(), "NewReplica must enable commit tracking on ReplicaConfig.Store")

	require.NoError(t, rep.ApplyTable(ctx, tbl))
	rep.OnReportAck(clk.MonoNow(), 30*time.Second, clk.NowMS())

	require.Equal(t, ModePrimary, rep.Mode())
	require.NotNil(t, kvSh.GetReadCommitWaiter(), "primary promotion must install ReadCommitWaiter on ReplicaConfig.Store")

	// Verify a primary write commits cleanly through the wired Replicator.
	k := kvTestKey(t, kvstore.KindValue, "loops", "loop-1")
	meta, err := kvSh.Table().Set(ctx, kvstore.SetReq{
		Key:   k,
		Value: []byte("state-v1"),
	})
	require.NoError(t, err)
	require.NotZero(t, meta.Version)
	gotMeta, gotVal, err := kvSh.Table().Get(ctx, k, nil)
	require.NoError(t, err)
	require.Equal(t, meta.Version, gotMeta.Version)
	require.Equal(t, []byte("state-v1"), gotVal)

	// Depose primary and verify waiter is detached while commit tracking stays enabled.
	deposedTbl := tbl.Clone()
	deposedTbl.Version++
	sr := deposedTbl.Shards[shardID]
	sr.Term++
	sr.Primary = "n2"
	sr.PrimaryBootID = "boot-n2"
	sr.InSync = []string{"n2"}
	deposedTbl.Shards[shardID] = sr

	require.True(t, rep.RevokeIfDeposedBy(deposedTbl))
	require.Nil(t, kvSh.GetReadCommitWaiter(), "deposition must detach ReadCommitWaiter from ReplicaConfig.Store")
	require.True(t, kvSh.rt.CommitTracking(), "deposition must keep commit tracking enabled on ReplicaConfig.Store")
}

// TestKVPrereqNodeLifecycleHooksForKVShard verifies that Node.ReclaimSharedWAL,
// Node.unmountShard (both success and failed wipe), and Node.Close operate
// cleanly on generic mounted stores (such as *KVGroup) via promoted interfaces.
func TestKVPrereqNodeLifecycleHooksForKVShard(t *testing.T) {
	t.Run("ReclaimSharedWAL and unmountShard wipe + forget KVShard", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(7301)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wc.Close() })

		metaFS := sim.NewSimFS(sim.NewRand(7302))
		memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = memPool.Close() })

		kvSh, err := OpenKVGroup(KVGroupConfig{
			GroupID:        10,
			Clock:          clk,
			WALCoord:       wc,
			MemDB:          memPool.DBForGroup(10),
			MetaFS:         metaFS,
			CommitTracking: true,
			StartFenced:    true,
		})
		require.NoError(t, err)

		coord := NewMemCoordinator(clk)
		t.Cleanup(func() { _ = coord.Close() })
		rep, err := NewReplica(ReplicaConfig{
			ShardID:     10,
			Kind:        ShardKindKV,
			NodeID:      "n1",
			BootID:      "boot-n1",
			SelfAddr:    "n1:9000",
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Store:       kvSh,
		})
		require.NoError(t, err)

		// Stage and commit one KV write so WALState has a durable LSN.
		kvSh.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
			kvSh.SetCommittedLSN(rec.LSN)
			return nil
		}))
		kvSh.Unfence(1)
		_, err = kvSh.Table().Set(ctx, kvstore.SetReq{
			Key:   kvTestKey(t, kvstore.KindValue, "ns", "k1"),
			Value: []byte("hello"),
		})
		require.NoError(t, err)
		_, durable, _, _ := kvSh.WALState()
		require.NotZero(t, durable)

		ms := &mountedShard{
			shardID: 10,
			kind:    ShardKindKV,
			store:   kvSh,
			snap:    kvSh,
			replica: rep,
		}
		n := &Node{
			walCoord: wc,
			replicas: map[uint32]*mountedShard{10: ms},
		}

		// ReclaimSharedWAL must invoke KVShard.ReclaimWAL() and advance the checkpoint.
		require.Zero(t, w.Checkpoint(10))
		_, err = n.ReclaimSharedWAL()
		require.NoError(t, err)
		require.Greater(t, w.Checkpoint(10), uint64(0), "ReclaimSharedWAL must advance KVShard checkpoint")

		// unmountShard(forgetWAL=true) must wipe through FileSnapshotStore,
		// close the KVShard, and reset/forget the shard WAL state.
		n.unmountShard(ms, true)
		require.True(t, kvSh.rt.Closed(), "unmountShard must close mounted KVGroup")
		marked, err := kvSh.HasInstallMarker()
		require.NoError(t, err)
		require.True(t, marked, "unmountShard(forgetWAL=true) must invoke FileSnapshotStore.WipeForInstall")
		st, _ := w.ShardState(10)
		require.Zero(t, st.DurableLSN, "unmountShard(forgetWAL=true) must reset shard WAL anchor after successful wipe")
	})

	t.Run("unmountShard preserves WAL when FileSnapshotStore wipe fails", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(7311)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wc.Close() })

		idem, err := NewIdemStore(IdemStoreConfig{
			ShardID:        11,
			Clock:          clk,
			WALCoord:       wc,
			SnapFS:         sim.NewSimFS(sim.NewRand(7312)),
			DefaultTTL:     time.Hour,
			CommitTracking: true,
			StartFenced:    true,
		})
		require.NoError(t, err)
		st := newPrereqZeroFileStore(idem, "wipe-fail/1", nil)
		st.failWipe.Store(true)

		coord := NewMemCoordinator(clk)
		t.Cleanup(func() { _ = coord.Close() })
		rep, err := NewReplica(ReplicaConfig{
			ShardID:     11,
			Kind:        ShardKindKV,
			NodeID:      "n1",
			BootID:      "boot-n1",
			SelfAddr:    "n1:9000",
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Store:       st,
		})
		require.NoError(t, err)

		st.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
			st.SetCommittedLSN(rec.LSN)
			return nil
		}))
		st.Unfence(1)
		_, _, err = st.Claim(ctx, "acct", "k1", [16]byte{1}, time.Hour)
		require.NoError(t, err)
		_, durable, _, _ := st.WALState()
		require.NotZero(t, durable)

		ms := &mountedShard{
			shardID: 11,
			kind:    ShardKindKV,
			store:   st,
			snap:    st,
			replica: rep,
		}
		n := &Node{
			walCoord: wc,
			replicas: map[uint32]*mountedShard{11: ms},
		}

		n.unmountShard(ms, true)
		require.Equal(t, int64(1), st.wipes.Load())
		require.Equal(t, int64(1), st.closes.Load())
		walSt, ok := w.ShardState(11)
		require.True(t, ok)
		require.Equal(t, durable, walSt.DurableLSN, "failed WipeForInstall must not reset or forget shard WAL")
	})

	t.Run("Node.Close closes mounted KVShard", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(7321)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)

		memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = memPool.Close() })

		kvSh, err := OpenKVGroup(KVGroupConfig{
			GroupID:        12,
			Clock:          clk,
			WALCoord:       wc,
			MemDB:          memPool.DBForGroup(12),
			CommitTracking: true,
			StartFenced:    true,
		})
		require.NoError(t, err)

		coord := NewMemCoordinator(clk)
		t.Cleanup(func() { _ = coord.Close() })
		rep, err := NewReplica(ReplicaConfig{
			ShardID:     12,
			Kind:        ShardKindKV,
			NodeID:      "n1",
			BootID:      "boot-n1",
			SelfAddr:    "n1:9000",
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Store:       kvSh,
		})
		require.NoError(t, err)

		nodeCtx, nodeCancel := context.WithCancel(context.Background())
		n := &Node{
			walCoord:   wc,
			nodeCtx:    nodeCtx,
			nodeCancel: nodeCancel,
			replicas: map[uint32]*mountedShard{
				12: {
					shardID: 12,
					kind:    ShardKindKV,
					store:   kvSh,
					snap:    kvSh,
					replica: rep,
				},
			},
		}
		require.NoError(t, n.Close())
		require.True(t, kvSh.rt.Closed(), "Node.Close must close mounted KVShard")
	})
}

// TestKVPrereqSlotUnification verifies that kvstore.Key.Slot(),
// cluster.SlotOf(k.AppendRouteKey(...)), cluster.KVSlot(k), and the big-endian
// 2-byte slot prefix all agree across diverse key shapes with zero allocations.
func TestKVPrereqSlotUnification(t *testing.T) {
	tenants := [][32]byte{
		{},
		kvTestTenant(1),
		kvTestTenant(0xfe),
		func() [32]byte {
			var b [32]byte
			for i := range b {
				b[i] = byte(i*7 + 3)
			}
			return b
		}(),
	}
	parts := []string{
		"a",
		"x",
		"loop-state",
		strings.Repeat("n", kvstore.MaxPartLen),
		"A_0-z_" + strings.Repeat("9", kvstore.MaxPartLen-6),
	}
	kinds := []kvstore.Kind{kvstore.KindValue, kvstore.KindList}

	var keys []kvstore.Key
	for _, tenant := range tenants {
		for _, kind := range kinds {
			for _, ns := range parts {
				for _, name := range parts {
					k, err := kvstore.NewKey(tenant, kind, ns, name)
					require.NoError(t, err)
					keys = append(keys, k)

					routeBytes := k.AppendRouteKey(nil)
					slotFromCluster := SlotOf(routeBytes)
					slotFromKVSlot := KVSlot(k)
					slotFromKey := k.Slot()

					require.Equal(t, slotFromKey, slotFromCluster)
					require.Equal(t, slotFromKey, slotFromKVSlot)
					require.Less(t, int(slotFromKey), SlotCount)

					// Verify AppendRouteKey appends cleanly onto a non-empty prefix.
					prefixed := k.AppendRouteKey([]byte("hdr:"))
					require.Equal(t, append([]byte("hdr:"), routeBytes...), prefixed)

					// Verify big-endian 2-byte storage prefix consistency.
					var be [2]byte
					binary.BigEndian.PutUint16(be[:], slotFromKVSlot)
					require.Equal(t, slotFromKey, binary.BigEndian.Uint16(be[:]))
				}
			}
		}
	}

	sampleKey := keys[len(keys)-1]
	require.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
		_ = KVSlot(sampleKey)
	}), "KVSlot must not heap allocate")
	require.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
		_ = sampleKey.Slot()
	}), "Key.Slot must not heap allocate")
}

// TestKVPrereqShardKindKVTableAndRouting verifies ShardKindKV across ParseShardKind,
// CmdInit, CmdAddShards, node placement isolation, KVSlots routing, JSON roundtrip,
// Clone, and ValidateInvariants.
func TestKVPrereqShardKindKVTableAndRouting(t *testing.T) {
	parsed, err := ParseShardKind("kv")
	require.NoError(t, err)
	require.Equal(t, ShardKindKV, parsed)
	require.Equal(t, "kv", ShardKindKV.String())
	require.Equal(t, "unknown(99)", ShardKind(99).String())

	// Build 9 nodes split into 3 isolated pools: run (n1..n3), idem (n4..n6), kv (n7..n9).
	nodes := make([]NodeRow, 0, 9)
	for i := range 9 {
		var kinds ShardKindSet
		switch i / 3 {
		case 0:
			kinds = NewShardKindSet(ShardKindRun)
		case 1:
			kinds = NewShardKindSet(ShardKindIdem)
		case 2:
			kinds = NewShardKindSet(ShardKindKV)
		}
		nodes = append(nodes, NodeRow{
			ID:         fmt.Sprintf("n%d", i+1),
			Addr:       fmt.Sprintf("10.0.0.%d:7000", i+1),
			AZ:         fmt.Sprintf("az-%d", i%3),
			BootID:     fmt.Sprintf("boot-%d", i+1),
			ShardKinds: kinds,
		})
	}

	// 1. Existing clusters without KV shards (NumKVShards == 0) remain valid.
	noKV, err := NewTable().Apply(Command{
		Type:          CmdInit,
		Nodes:         nodes[:6], // only run and idem nodes
		RF:            2,
		NumRunShards:  2,
		NumIdemShards: 2,
		NumKVShards:   0,
	})
	require.NoError(t, err)
	require.NoError(t, noKV.ValidateInvariants())
	require.Empty(t, noKV.KVShardIDs)
	_, ok := noKV.RouteKV(0)
	require.False(t, ok)

	// 2. CmdInit fails when KV shards are requested without enough KV-accepting nodes.
	_, err = NewTable().Apply(Command{
		Type:         CmdInit,
		Nodes:        nodes[:7], // only 1 kv node for RF=2
		RF:           2,
		NumRunShards: 2,
		NumKVShards:  4,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.ErrorContains(t, err, "accept kv shards for RF=2, have 1")

	// 3. CmdInit with KV shards places them strictly on KV-accepting nodes and populates KVSlots.
	tbl, err := NewTable().Apply(Command{
		Type:          CmdInit,
		Nodes:         nodes,
		RF:            2,
		NumRunShards:  3,
		NumIdemShards: 3,
		NumKVShards:   6,
	})
	require.NoError(t, err)
	require.NoError(t, tbl.ValidateInvariants())
	require.Len(t, tbl.KVShardIDs, 6)

	for _, id := range tbl.KVShardIDs {
		sr, exists := tbl.Shard(id)
		require.True(t, exists)
		require.Equal(t, ShardKindKV, sr.Kind)
		for _, r := range sr.Replicas {
			require.Contains(t, []string{"n7", "n8", "n9"}, r, "kv shard %d must only be placed on kv nodes", id)
		}
	}

	// RouteKV and RouteKVKey spread across all 6 KV shards with zero allocs.
	seenShards := map[uint32]int{}
	for slot := range uint16(SlotCount) {
		sr, exists := tbl.RouteKV(slot)
		require.True(t, exists)
		require.Equal(t, ShardKindKV, sr.Kind)
		seenShards[sr.ShardID]++
	}
	require.Len(t, seenShards, 6)

	sampleKey := kvTestKey(t, kvstore.KindValue, "loops", "state-42")
	bySlot, ok := tbl.RouteKV(sampleKey.Slot())
	require.True(t, ok)
	byKey, ok := tbl.RouteKVKey(sampleKey)
	require.True(t, ok)
	require.Equal(t, bySlot.ShardID, byKey.ShardID)
	require.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
		_, _ = tbl.RouteKVKey(sampleKey)
	}))

	// JSON roundtrip & Clone isolation.
	raw, err := tbl.MarshalBinary()
	require.NoError(t, err)
	decoded, err := DecodeTable(raw)
	require.NoError(t, err)
	require.NoError(t, decoded.ValidateInvariants())
	require.Equal(t, tbl.KVShardIDs, decoded.KVShardIDs)
	require.Equal(t, tbl.KVSlots, decoded.KVSlots)

	cloned := tbl.Clone()
	origSlot0, ok := tbl.KVSlots.Route(0)
	require.True(t, ok)
	cloned.KVSlots.SetSlotsMatching(tbl.KVSlots, origSlot0, 999_999)
	afterOrigSlot0, ok := tbl.KVSlots.Route(0)
	require.True(t, ok)
	clonedSlot0, ok := cloned.KVSlots.Route(0)
	require.True(t, ok)
	require.Equal(t, origSlot0, afterOrigSlot0)
	require.NotEqual(t, afterOrigSlot0, clonedSlot0)
	require.ErrorContains(t, cloned.ValidateInvariants(), "kv slot 0 points at shard 999999")

	// 4. CmdAddShards for ShardKindKV on a cluster initialized with NumKVShards == 0
	// populates KVSlots via NewEvenSlotTable; adding more later keeps KVSlots stable.
	withKVNodes := noKV
	for _, kvNode := range nodes[6:] {
		withKVNodes, err = withKVNodes.Apply(Command{
			Type: CmdRegisterNode,
			Node: kvNode,
		})
		require.NoError(t, err)
	}
	firstKV, err := withKVNodes.Apply(Command{
		Type:      CmdAddShards,
		Count:     4,
		ShardKind: ShardKindKV,
	})
	require.NoError(t, err)
	require.NoError(t, firstKV.ValidateInvariants())
	require.Len(t, firstKV.KVShardIDs, 4)
	initialSlots := firstKV.KVSlots.Clone()
	for slot := range uint16(SlotCount) {
		sr, exists := firstKV.RouteKV(slot)
		require.True(t, exists)
		require.Contains(t, firstKV.KVShardIDs, sr.ShardID)
	}

	moreKV, err := firstKV.Apply(Command{
		Type:      CmdAddShards,
		Count:     2,
		ShardKind: ShardKindKV,
	})
	require.NoError(t, err)
	require.NoError(t, moreKV.ValidateInvariants())
	require.Len(t, moreKV.KVShardIDs, 6)
	require.Equal(t, initialSlots, moreKV.KVSlots, "subsequent CmdAddShards must not move existing KV slots")

	// 5. CmdAddShards rejects non-KV candidate nodes and unknown ShardKind(99).
	_, err = tbl.Apply(Command{
		Type:           CmdAddShards,
		Count:          1,
		ShardKind:      ShardKindKV,
		CandidateNodes: []string{"n1", "n7"},
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.ErrorContains(t, err, `node "n1" does not accept kv shards`)

	_, err = tbl.Apply(Command{
		Type:      CmdAddShards,
		Count:     1,
		ShardKind: ShardKind(99),
	})
	require.ErrorIs(t, err, ErrInvalidCommand)
	require.ErrorContains(t, err, "invalid shard kind 99")

	// 6. ValidateInvariants rejects mismatched KVSlots.
	bad := noKV.Clone()
	bad.KVSlots = NewEvenSlotTable(bad.RunShardIDs)
	require.ErrorContains(t, bad.ValidateInvariants(), "there are no kv shards")

	bad2 := tbl.Clone()
	bad2.KVSlots = SlotTable{}
	require.ErrorContains(t, bad2.ValidateInvariants(), "kv slot table has 0 slots")
}

// TestKVPrereqFailClosedSwitches verifies that Node.openShardFS, Node.mountShardsParallel,
// and NewReplica fail closed on unknown ShardKinds and never silently fall into
// ShardKindRun for ShardKindKV or unknown kinds.
func TestKVPrereqFailClosedSwitches(t *testing.T) {
	dataDir := t.TempDir()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	n, err := NewNode(NodeConfig{
		NodeID:   "n1",
		Addr:     "n1:9000",
		Clock:    clk,
		DataDir:  dataDir,
		KeyTTL:   time.Hour,
		ClaimTTL: time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })

	// openShardFS for ShardKindKV creates shard-7/kv and shard-7/catchup (NOT cold/aux).
	kvFS, auxFS, catchupFS, err := n.openShardFS(7, ShardKindKV)
	require.NoError(t, err)
	require.NotNil(t, kvFS)
	require.Nil(t, auxFS)
	require.NotNil(t, catchupFS)
	_, statErr := os.Stat(filepath.Join(dataDir, "shard-7", "kv"))
	require.NoError(t, statErr)
	_, statErr = os.Stat(filepath.Join(dataDir, "shard-7", "cold"))
	require.True(t, os.IsNotExist(statErr), "ShardKindKV must not create a cold directory")
	_, statErr = os.Stat(filepath.Join(dataDir, "shard-7", "aux"))
	require.True(t, os.IsNotExist(statErr), "ShardKindKV must not create an aux directory")

	// openShardFS rejects unknown ShardKind(99) without creating any directories.
	_, _, _, err = n.openShardFS(8, ShardKind(99))
	require.ErrorIs(t, err, ErrInvalidCommand)
	_, statErr = os.Stat(filepath.Join(dataDir, "shard-8"))
	require.True(t, os.IsNotExist(statErr), "unknown shard kind must not create directories")

	// mountShardsParallel mounts a KVShard for ShardKindKV (never opens a run
	// engine) and fails closed for unknown ShardKind(99).
	mounted, mountErrs, _ := n.mountShardsParallel([]ShardRow{{ShardID: 9, Kind: ShardKindKV}})
	require.NoError(t, mountErrs[9])
	require.NotNil(t, mounted[9])
	require.Nil(t, n.Engine(9))
	require.NotNil(t, n.KVShard(9))
	require.NotNil(t, n.Replica(9))

	_, mountErrs, _ = n.mountShardsParallel([]ShardRow{{ShardID: 10, Kind: ShardKind(99)}})
	require.ErrorIs(t, mountErrs[10], ErrInvalidCommand)
	require.Nil(t, n.Engine(10))

	// NewReplica fails closed on unknown ShardKind(99) and on non-KV Store with Kind==0.
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(7401)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })
	idem, err := NewIdemStore(IdemStoreConfig{
		ShardID:        11,
		Clock:          clk,
		WALCoord:       wc,
		SnapFS:         sim.NewSimFS(sim.NewRand(7402)),
		DefaultTTL:     time.Hour,
		CommitTracking: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = idem.Close() })

	_, err = NewReplica(ReplicaConfig{
		ShardID:   11,
		Kind:      ShardKind(99),
		NodeID:    "n1",
		BootID:    "boot-n1",
		SelfAddr:  "n1:9000",
		Clock:     clk,
		WALCoord:  wc,
		IdemStore: idem,
	})
	require.ErrorIs(t, err, ErrInvalidCommand)

	_, err = NewReplica(ReplicaConfig{
		ShardID:  11,
		NodeID:   "n1",
		BootID:   "boot-n1",
		SelfAddr: "n1:9000",
		Clock:    clk,
		WALCoord: wc,
		Store:    newPrereqZeroFileStore(idem, "custom/1", nil),
	})
	require.ErrorIs(t, err, ErrInvalidCommand, "custom Store with Kind==0 must not silently default to ShardKindRun")
}

// TestValidateKVCacheBudget verifies the shared Pebble block cache sizing guard.
func TestValidateKVCacheBudget(t *testing.T) {
	const MiB = int64(1 << 20)
	const GiB = int64(1 << 30)

	// 12 pool DBs * 4 * 16 MiB + 256 MiB = 1024 MiB == 1 GiB.
	require.NoError(t, ValidateKVCacheBudget(1*GiB, 16*MiB, 12, DefaultMinKVBlockCacheBytes))
	// Exact boundary: 4 pool DBs * 4 * 64 MiB + 256 MiB = 1280 MiB.
	require.NoError(t, ValidateKVCacheBudget(1280*MiB, 64*MiB, 4, 256*MiB))
	// 1 byte below boundary fails.
	require.ErrorIs(t, ValidateKVCacheBudget(1280*MiB-1, 64*MiB, 4, 256*MiB), statestore.ErrInvalidArg)
	// 8 pool DBs * 4 * 64 MiB + 256 MiB = 2304 MiB > 1 GiB (starves block cache).
	require.ErrorIs(t, ValidateKVCacheBudget(1*GiB, 64*MiB, 8, 256*MiB), statestore.ErrInvalidArg)
	// Exact boundary for 8 pool DBs * 4 * 64 MiB + 256 MiB = 2304 MiB.
	require.NoError(t, ValidateKVCacheBudget(2304*MiB, 64*MiB, 8, 256*MiB))
	// Zero replicas only requires minBlockCacheBytes.
	require.NoError(t, ValidateKVCacheBudget(256*MiB, 0, 0, 256*MiB))
	require.ErrorIs(t, ValidateKVCacheBudget(128*MiB, 0, 0, 256*MiB), statestore.ErrInvalidArg)
	// Invalid negative, zero-memtable, and overflow arguments fail.
	require.ErrorIs(t, ValidateKVCacheBudget(-1, 20*MiB, 1, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateKVCacheBudget(1*GiB, -1, 1, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateKVCacheBudget(1*GiB, 20*MiB, -1, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateKVCacheBudget(1*GiB, 20*MiB, 1, -1), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateKVCacheBudget(1*GiB, 0, 1, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateKVCacheBudget(1*GiB, math.MaxInt64, 1, 0), statestore.ErrInvalidArg)
	require.ErrorIs(t, ValidateKVCacheBudget(1*GiB, math.MaxInt64/4, 4, 0), statestore.ErrInvalidArg)
}
