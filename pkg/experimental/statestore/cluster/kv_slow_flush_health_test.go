package cluster

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// stallSSTFS wraps a Pebble vfs.FS and blocks SST file creation while stall is
// enabled, simulating a slow Pebble flush/compaction stall without I/O errors.
type stallSSTFS struct {
	vfs.FS
	stall    atomic.Bool
	entered  chan struct{}
	unblock  chan struct{}
	signaled sync.Once
}

func newStallSSTFS() *stallSSTFS {
	return &stallSSTFS{
		FS:      vfs.NewMem(),
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
	}
}

func (f *stallSSTFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if f.stall.Load() && strings.HasSuffix(name, ".sst") {
		f.signaled.Do(func() { close(f.entered) })
		<-f.unblock
	}
	return f.FS.Create(name, category)
}

func TestSlowFlushReclaimDoesNotBreakPrimaryOrFollower(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1:9000",
		LeaseTTL:   30 * time.Second,
		MaxDrift:   1 * time.Second,
	})
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1", Voter: true},
		},
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  1,
		LeaseTTLMS:   int64((30 * time.Second) / time.Millisecond),
		MaxDriftMS:   int64((1 * time.Second) / time.Millisecond),
	})
	require.NoError(t, err)

	tbl := coord.Table()
	var sid uint32
	var primaryID, followerID string
	for id, sr := range tbl.Shards {
		if sr.Kind != ShardKindKV {
			continue
		}
		sid = id
		primaryID = sr.Primary
		for _, r := range sr.Replicas {
			if r != primaryID {
				followerID = r
			}
		}
	}
	require.NotZero(t, sid)
	require.NotEmpty(t, primaryID)
	require.NotEmpty(t, followerID)

	pFS := newStallSSTFS()
	fFS := newStallSSTFS()
	var unblockOnce sync.Once
	releaseStalls := func() {
		unblockOnce.Do(func() {
			pFS.stall.Store(false)
			fFS.stall.Store(false)
			close(pFS.unblock)
			close(fFS.unblock)
		})
	}
	defer releaseStalls()

	makeNode := func(id string, seed uint64, pfs vfs.FS) *Node {
		disk := newKVGateNodeDisk(seed)
		n, err := NewNode(NodeConfig{
			NodeID:                  id,
			BootID:                  id + "-boot-1",
			Addr:                    id + ":9000",
			AZ:                      "az-a",
			Voter:                   true,
			Clock:                   clk,
			WALFS:                   disk.walFS,
			ShardFSFactory:          disk.shardFactory(),
			KVPebbleFS:              pfs,
			Coordinator:             coord,
			Transport:               mt,
			ReportInterval:          200 * time.Millisecond,
			KVCommitPersistInterval: 50 * time.Millisecond,
			KeyTTL:                  time.Hour,
			ClaimTTL:                30 * time.Second,
		})
		require.NoError(t, err)
		mt.Register(id+":9000", n.HandleRPC)
		return n
	}

	fNode := makeNode(followerID, 9202, fFS)
	pNode := makeNode(primaryID, 9101, pFS)
	require.NoError(t, fNode.Start(ctx))
	require.NoError(t, pNode.Start(ctx))
	defer func() {
		releaseStalls()
		_ = pNode.Close()
		_ = fNode.Close()
	}()

	// Reconcile and grant initial leases so primary opens and both are InSync.
	require.NoError(t, fNode.ReconcileTable(ctx, tbl))
	require.NoError(t, pNode.ReconcileTable(ctx, tbl))
	_, err = pNode.SendReport(ctx)
	require.NoError(t, err)
	_, err = fNode.SendReport(ctx)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		clk.Advance(100 * time.Millisecond)
		_, _ = pNode.SendReport(ctx)
		_, _ = fNode.SendReport(ctx)
		pRep := pNode.Replica(sid)
		fRep := fNode.Replica(sid)
		return pRep != nil && pRep.IsOpen() && fRep != nil && fRep.Mode() == ModeFollower
	}, 5*time.Second, 20*time.Millisecond, "primary must open and follower must be in ModeFollower")

	srBefore, ok := coord.Table().Shard(sid)
	require.True(t, ok)
	require.ElementsMatch(t, []string{primaryID, followerID}, srBefore.InSync, "both primary and follower must start InSync")

	pKV := pNode.KVShard(sid)
	fKV := fNode.KVShard(sid)
	require.NotNil(t, pKV)
	require.NotNil(t, fKV)

	// Write a key and persist/apply it so Pebble's memtable has dirty data to flush.
	k1 := kvTestKey(t, kvstore.KindValue, "slow-flush", "k1")
	_, err = pKV.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.NoError(t, err)
	require.NoError(t, pKV.PersistAndApplyCommitted())
	require.Eventually(t, func() bool {
		clk.Advance(200 * time.Millisecond)
		_, _ = pNode.SendReport(ctx)
		_, _ = fNode.SendReport(ctx)
		return fKV.CommittedLSN() >= pKV.CommittedLSN()
	}, 5*time.Second, 20*time.Millisecond, "follower committedLSN=%d primary committedLSN=%d follower durable=%d", fKV.CommittedLSN(), pKV.CommittedLSN(), fKV.DurableLSN())
	require.NoError(t, fKV.PersistAndApplyCommitted())

	// Enable SST flush stalls on both primary and follower and run ReclaimSharedWAL.
	pFS.stall.Store(true)
	fFS.stall.Store(true)

	pReclaimErrCh := make(chan error, 1)
	go func() {
		_, rErr := pNode.ReclaimSharedWAL()
		pReclaimErrCh <- rErr
	}()
	fReclaimErrCh := make(chan error, 1)
	go func() {
		_, rErr := fNode.ReclaimSharedWAL()
		fReclaimErrCh <- rErr
	}()

	select {
	case <-pFS.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("primary Pebble flush never entered SST creation")
	}
	select {
	case <-fFS.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("follower Pebble flush never entered SST creation")
	}

	// Advance clock past defaultShardReclaimTimeout (5s) so both reclaim calls time out.
	clk.Advance(defaultShardReclaimTimeout + time.Second)

	select {
	case rErr := <-pReclaimErrCh:
		require.ErrorIs(t, rErr, context.DeadlineExceeded)
	case <-time.After(3 * time.Second):
		t.Fatal("primary ReclaimSharedWAL hung past timeout")
	}
	select {
	case rErr := <-fReclaimErrCh:
		require.ErrorIs(t, rErr, context.DeadlineExceeded)
	case <-time.After(3 * time.Second):
		t.Fatal("follower ReclaimSharedWAL hung past timeout")
	}

	// Neither shard may be marked unhealthy or require catchup after a slow flush timeout.
	require.NoError(t, pKV.UnhealthyError())
	require.NoError(t, fKV.UnhealthyError())
	require.False(t, pNode.Replica(sid).NeedsCatchup())
	require.False(t, fNode.Replica(sid).NeedsCatchup())

	// Renew leases and confirm primary stays open and serves new writes while
	// follower stays InSync and applies replicated batches with no full snapshot copy.
	_, err = pNode.SendReport(ctx)
	require.NoError(t, err)
	_, err = fNode.SendReport(ctx)
	require.NoError(t, err)
	require.True(t, pNode.Replica(sid).IsOpen(), "primary must keep its lease and stay open after a slow flush timeout")
	require.NoError(t, pNode.Replica(sid).CheckPrimaryWrite())

	k2 := kvTestKey(t, kvstore.KindValue, "slow-flush", "k2")
	_, err = pKV.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
	require.NoError(t, err)

	// Follower must receive and commit k2 in-band without being shrunk or forced into catchup.
	require.Eventually(t, func() bool {
		clk.Advance(25 * time.Millisecond)
		_, got, gErr := fKV.Table().Get(ctx, k2, nil)
		return gErr == nil && string(got) == "v2"
	}, 5*time.Second, 15*time.Millisecond, "follower must continue replicating after slow flush timeout")

	srAfter, ok := coord.Table().Shard(sid)
	require.True(t, ok)
	require.Equal(t, primaryID, srAfter.Primary)
	require.ElementsMatch(t, []string{primaryID, followerID}, srAfter.InSync, "follower must stay InSync without shrink/copy")
	require.False(t, fNode.Replica(sid).NeedsCatchup())

	// Once the slow flush stall clears, ReclaimSharedWAL succeeds on both nodes.
	releaseStalls()
	_, err = pNode.ReclaimSharedWAL()
	require.NoError(t, err)
	_, err = fNode.ReclaimSharedWAL()
	require.NoError(t, err)
	require.NoError(t, pKV.UnhealthyError())
	require.NoError(t, fKV.UnhealthyError())
}

func TestKVPromotionSlowDrainRecoversWithoutRestart(t *testing.T) {
	k1 := kvTestKey(t, kvstore.KindValue, "slow-promote", "k1")

	t.Run("unplanned_async_promotion_on_sole_insync_replica", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "n1",
			LeaderAddr: "n1:9000",
			LeaseTTL:   5 * time.Second,
			MaxDrift:   500 * time.Millisecond,
		})
		defer func() { _ = coord.Close() }()

		// Initialize coordinator with sole in-sync replica n1 and an unplanned
		// election (Term 2, WaitLeaseBeforeOpen=true) so promotion runs asynchronously.
		tbl, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1", Voter: true},
			},
			RF:           1,
			NumRunShards: 1,
			NumKVShards:  1,
			LeaseTTLMS:   5000,
			MaxDriftMS:   500,
		})
		require.NoError(t, err)
		var shardID uint32
		var srInit ShardRow
		for id, sr := range tbl.Shards {
			if sr.Kind != ShardKindKV {
				continue
			}
			shardID = id
			srInit = sr
		}
		require.NotZero(t, shardID)
		tbl, err = coord.Propose(ctx, Command{
			Type:            CmdElectPrimary,
			ShardID:         shardID,
			ExpectedEpoch:   srInit.Epoch,
			ExpectedTerm:    srInit.Term,
			NodeID:          "n1",
			CandidateBootID: "n1-boot-1",
			NewInSync:       []string{"n1"},
			Force:           true,
		})
		require.NoError(t, err)
		srElect, ok := tbl.Shard(shardID)
		require.True(t, ok)
		require.True(t, srElect.WaitLeaseBeforeOpen)

		pfs := vfs.NewMem()
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		defer func() { _ = pool.Close() }()

		stalledEng := &stalledHealthEngine{
			applyBlockCh: make(chan struct{}),
			applyEntered: make(chan struct{}, 4),
		}
		var unblockOnce sync.Once
		unblockApply := func() { unblockOnce.Do(func() { close(stalledEng.applyBlockCh) }) }
		defer unblockApply()

		walFS := sim.NewSimFS(sim.NewRand(9302))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		walCoord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = walCoord.Close() }()

		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:          shardID,
			Clock:            clk,
			WALCoord:         walCoord,
			WAL:              w,
			PebbleDB:         pool.DBForGroup(shardID),
			PebbleFS:         pfs,
			SnapshotDir:      "kvsnap",
			CommitTracking:   false,
			StartFenced:      false,
			DeferEngineApply: true,
			wrapEngine: func(eng kvengine.Engine) kvengine.Engine {
				stalledEng.Engine = eng
				return stalledEng
			},
		})
		require.NoError(t, err)
		defer func() {
			unblockApply()
			_ = sh.Close()
		}()

		// Seed one committed overlay record waiting to drain into Pebble during promotion.
		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v-before-promote")})
		require.NoError(t, err)
		require.Zero(t, sh.EngineAppliedLSN(), "record must remain buffered in overlay until promotion drain")
		_, _, _, err = sh.Fence()
		require.NoError(t, err)
		sh.EnableCommitTracking(true)

		rep, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "n1",
			BootID:      "n1-boot-1",
			SelfAddr:    "n1:9000",
			Clock:       clk,
			WALCoord:    walCoord,
			Coordinator: coord,
			Transport:   mt,
			Store:       sh,
			ResolveAddr: func(id string) string { return id + ":9000" },
		})
		require.NoError(t, err)
		defer rep.Stop()

		// ApplyTable returns immediately in async mode (WaitLeaseBeforeOpen=true).
		require.NoError(t, rep.ApplyTable(ctx, tbl))

		// Advance clock past LeaseTTL + MaxDrift so async promotion reaches FlushPendingReplicatedContext.
		clk.Advance(6 * time.Second)
		select {
		case <-stalledEng.applyEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("promotion never entered Engine.Apply drain")
		}

		// Advance clock past defaultPromoteFlushTimeout (10s) so attempt 1 times out.
		clk.Advance(defaultPromoteFlushTimeout + 2*time.Second)
		require.NoError(t, sh.UnhealthyError(), "slow promotion drain timeout must not mark KVShard unhealthy")
		require.False(t, rep.NeedsCatchup(), "sole in-sync replica must not require catchup after drain timeout")
		require.False(t, rep.IsOpen(), "replica must remain fenced while drain is still blocked")

		// Lift the apply stall, advance simulated clock for backoff + lease renewal,
		// and verify the sole in-sync replica automatically completes promotion and unfences.
		unblockApply()
		require.Eventually(t, func() bool {
			clk.Advance(100 * time.Millisecond)
			rep.OnReportAckTagged(srElect.Term, srElect.Epoch, clk.MonoNow(), 5*time.Second, clk.Now().UnixMilli())
			return rep.Mode() == ModePrimary && rep.IsOpen() && !sh.IsFenced()
		}, 5*time.Second, 20*time.Millisecond, "sole in-sync replica must automatically unfence once slow drain finishes")

		_, got, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("v-before-promote"), got)
		require.NoError(t, sh.UnhealthyError())
	})

	t.Run("sync_promotion_timeout_retries_via_node_without_restart", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "n1",
			LeaderAddr: "n1:9000",
			LeaseTTL:   30 * time.Second,
			MaxDrift:   1 * time.Second,
		})
		defer func() { _ = coord.Close() }()

		initTbl, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1", Voter: true},
			},
			RF:           1,
			NumRunShards: 1,
			NumKVShards:  0,
			LeaseTTLMS:   30000,
			MaxDriftMS:   1000,
		})
		require.NoError(t, err)
		shardID := initTbl.NextShardID
		require.NotZero(t, shardID)

		disk := newKVGateNodeDisk(9401)
		node, err := NewNode(NodeConfig{
			NodeID:         "n1",
			BootID:         "n1-boot-1",
			Addr:           "n1:9000",
			AZ:             "az-a",
			Voter:          true,
			Clock:          clk,
			WALFS:          disk.walFS,
			ShardFSFactory: disk.shardFactory(),
			Coordinator:    coord,
			Transport:      mt,
			ReportInterval: 200 * time.Millisecond,
			KeyTTL:         time.Hour,
			ClaimTTL:       30 * time.Second,
		})
		require.NoError(t, err)
		require.NoError(t, node.Start(ctx))
		defer func() { _ = node.Close() }()

		// Pre-mount the upcoming KV shard with a stalledHealthEngine so its
		// synchronous promotion drain blocks past defaultPromoteFlushTimeout (10s).
		stalledPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = stalledPool.Close() }()
		stalledEng := &stalledHealthEngine{
			applyBlockCh: make(chan struct{}),
			applyEntered: make(chan struct{}, 4),
		}
		var unblockOnce sync.Once
		unblockApply := func() { unblockOnce.Do(func() { close(stalledEng.applyBlockCh) }) }
		defer unblockApply()

		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:          shardID,
			Clock:            clk,
			WALCoord:         node.walCoord,
			WAL:              node.walCoord.WAL(),
			MemDB:            stalledPool.DBForGroup(shardID),
			CommitTracking:   false,
			StartFenced:      false,
			DeferEngineApply: true,
			wrapEngine: func(eng kvengine.Engine) kvengine.Engine {
				stalledEng.Engine = eng
				return stalledEng
			},
		})
		require.NoError(t, err)

		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v-sync-promote")})
		require.NoError(t, err)
		require.Zero(t, sh.EngineAppliedLSN())
		_, _, _, err = sh.Fence()
		require.NoError(t, err)
		sh.EnableCommitTracking(true)

		rep, err := NewReplica(ReplicaConfig{
			ShardID:     shardID,
			Kind:        ShardKindKV,
			NodeID:      "n1",
			BootID:      "n1-boot-1",
			SelfAddr:    "n1:9000",
			Clock:       clk,
			WALCoord:    node.walCoord,
			Coordinator: coord,
			ProposeFunc: node.proposeForward,
			Transport:   mt,
			Store:       sh,
			ResolveAddr: node.resolveNodeAddrCurrent,
			CatchupFSFactory: func() (sys.FileStore, error) {
				return sim.NewSimFS(sim.NewRand(9403)), nil
			},
		})
		require.NoError(t, err)

		node.mu.Lock()
		node.replicas[shardID] = &mountedShard{
			shardID: shardID,
			kind:    ShardKindKV,
			kvGroup: sh,
			store:   sh,
			snap:    sh,
			replica: rep,
		}
		node.mu.Unlock()

		// Add the KV shard to the routing table (WaitLeaseBeforeOpen=false -> sync promotion).
		// Node.watchLoop automatically reconciles it and enters Engine.Apply drain.
		tbl, err := coord.Propose(ctx, Command{
			Type:           CmdAddShards,
			Count:          1,
			ShardKind:      ShardKindKV,
			CandidateNodes: []string{"n1"},
		})
		require.NoError(t, err)
		sr, ok := tbl.Shard(shardID)
		require.True(t, ok)
		require.False(t, sr.WaitLeaseBeforeOpen)

		select {
		case <-stalledEng.applyEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("synchronous promotion never entered Engine.Apply drain")
		}

		// Advance clock past two defaultPromoteFlushTimeout windows (>20s) while
		// Engine.Apply remains blocked so attempt 1 times out and retry also waits
		// cleanly without marking unhealthy or latching catchup.
		clk.Advance(defaultPromoteFlushTimeout + time.Second)
		time.Sleep(50 * time.Millisecond)
		clk.Advance(defaultPromoteFlushTimeout + time.Second)
		time.Sleep(50 * time.Millisecond)

		require.NoError(t, sh.UnhealthyError())
		require.False(t, rep.NeedsCatchup())
		require.False(t, rep.IsOpen())
		require.True(t, sh.IsFenced())

		// Lift the apply stall without bumping table version or restarting the node.
		unblockApply()

		// Advance simulated clock so reportLoop runs SendReport + maybeRetryReconcile.
		require.Eventually(t, func() bool {
			clk.Advance(250 * time.Millisecond)
			return rep.Mode() == ModePrimary && rep.IsOpen() && !sh.IsFenced()
		}, 5*time.Second, 20*time.Millisecond, "sole in-sync replica must retry promotion and unfence automatically")

		// Primary serves reads and new writes after automatic recovery.
		_, got, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("v-sync-promote"), got)
		k2 := kvTestKey(t, kvstore.KindValue, "slow-promote", "k2")
		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("after-recover")})
		require.NoError(t, err)
	})
}
