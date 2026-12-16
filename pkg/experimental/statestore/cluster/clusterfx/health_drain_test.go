package clusterfx

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

type stalledReplicaWrapper struct {
	*cluster.Replica
}

func (w stalledReplicaWrapper) ApplyStalled() bool { return true }

func startSingleKVQueueStoreForHealthTest(t *testing.T, nodeID string, dataDir, walDir string) *Store {
	t.Helper()
	cfg := Config{
		NodeID:            nodeID,
		AZ:                "az-a",
		ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV, cluster.ShardKindQueue),
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           dataDir,
		WALDir:            walDir,
		KVShardCount:      1,
		QueueShardCount:   1,
		ReplicationFactor: 1,
		KeyTTL:            24 * time.Hour,
		Observability: ObservabilityConfig{
			Metrics: MetricsNone,
		},
		Admission: AdmissionConfig{
			DisableDiskAdmission: true,
		},
		Tuning: TuningConfig{
			KVUseMemEngine:       true,
			QueueUseMemCold:      true,
			QueueUseMemColdIndex: true,
			ReportInterval:       50 * time.Millisecond,
			StepInterval:         100 * time.Millisecond,
			TuneRaft:             fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	}
	s, err := New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	t.Cleanup(func() {
		s.CutDrain()
		_ = s.Stop(context.Background())
	})
	require.NoError(t, s.WaitReady(ctx))
	return s
}

func TestHealthAndReadyProbesFaultStates(t *testing.T) {
	t.Run("disk_full_fails_ready_but_keeps_health_ok", func(t *testing.T) {
		s := startSingleKVQueueStoreForHealthTest(t, "health-disk-full", t.TempDir(), "")

		// Baseline healthy & ready.
		hCode, hSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/health")
		require.Equal(t, http.StatusOK, hCode)
		require.Equal(t, statusOK, hSt.Status)
		require.False(t, hSt.DiskFull)

		rCode, rSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusOK, rCode)
		require.Equal(t, statusReady, rSt.Status)
		require.False(t, rSt.DiskFull)

		// Trip disk-full latch on WAL volume.
		wc := s.Node().WALCoordinator()
		require.NotNil(t, wc)
		wc.SetDiskSpaceLimits(1<<30, 90, 85)
		wc.UpdateDiskSpace(100, 100_000)
		require.True(t, s.Node().DiskFull())

		// /health must remain 200 OK for recoverable disk-full faults.
		hCode, hSt = fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/health")
		require.Equal(t, http.StatusOK, hCode)
		require.Equal(t, statusOK, hSt.Status)
		require.True(t, hSt.DiskFull)

		// /ready must return 503 with disk_full=true and clear reason.
		rCode, rSt = fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusServiceUnavailable, rCode)
		require.Equal(t, statusNotReady, rSt.Status)
		require.True(t, rSt.DiskFull)
		require.Equal(t, "node disk headroom exhausted", rSt.Reason)

		ready, details := s.readySnapshot()
		require.False(t, ready)
		require.Equal(t, true, details["disk_full"])

		// Recover disk headroom -> /ready returns 200 again.
		wc.UpdateDiskSpace(10<<30, 10<<30)
		require.False(t, s.Node().DiskFull())
		rCode, rSt = fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusOK, rCode)
		require.Equal(t, statusReady, rSt.Status)
		require.False(t, rSt.DiskFull)
	})

	t.Run("unhealthy_shard_fails_ready_but_keeps_health_ok", func(t *testing.T) {
		s := startSingleKVQueueStoreForHealthTest(t, "health-unhealthy-shard", t.TempDir(), "")

		tbl := s.Coordinator().Table()
		require.NotNil(t, tbl)
		require.Len(t, tbl.KVShardIDs, 1)
		kvID := tbl.KVShardIDs[0]

		kvs := s.Node().KVShard(kvID)
		require.NotNil(t, kvs)
		kvs.Runtime().RecordEngineOpError(errors.New("simulated fatal storage error"))

		rep := s.Node().Replica(kvID)
		require.NotNil(t, rep)
		require.Error(t, rep.UnhealthyError())

		// /health stays 200 OK for single-shard unhealthy fault.
		hCode, hSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/health")
		require.Equal(t, http.StatusOK, hCode)
		require.Equal(t, statusOK, hSt.Status)
		require.Equal(t, 1, hSt.UnhealthyShards)

		// /ready returns 503 with unhealthy_shards count and shard ID in reason.
		rCode, rSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusServiceUnavailable, rCode)
		require.Equal(t, statusNotReady, rSt.Status)
		require.Equal(t, 1, rSt.UnhealthyShards)
		require.Contains(t, rSt.Reason, fmt.Sprintf("assigned shard %d is unhealthy", kvID))

		ready, details := s.readySnapshot()
		require.False(t, ready)
		require.Equal(t, 1, details["unhealthy_shards"])
	})

	t.Run("apply_stalled_shard_fails_ready_but_keeps_health_ok", func(t *testing.T) {
		s := startSingleKVQueueStoreForHealthTest(t, "health-apply-stalled", t.TempDir(), "")

		tbl := s.Coordinator().Table()
		require.NotNil(t, tbl)
		require.Len(t, tbl.QueueShardIDs, 1)
		qID := tbl.QueueShardIDs[0]

		realRep := s.Node().Replica(qID)
		require.NotNil(t, realRep)
		require.NoError(t, realRep.UnhealthyError())

		// Wrap the live queue replica so ApplyStalled() reports true while
		// delegating IsOpen/NeedsCatchup/UnhealthyError to the real replica.
		s.replicaHealthFn = func(shardID uint32) replicaHealth {
			rep := s.Node().Replica(shardID)
			if rep == nil {
				return nil
			}
			if shardID == qID {
				return stalledReplicaWrapper{Replica: rep}
			}
			return rep
		}
		t.Cleanup(func() { s.replicaHealthFn = nil })

		// /health stays 200 OK for apply-stalled faults.
		hCode, hSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/health")
		require.Equal(t, http.StatusOK, hCode)
		require.Equal(t, statusOK, hSt.Status)
		require.Equal(t, 1, hSt.ApplyStalledShards)

		// /ready returns 503 with apply_stalled_shards count and shard ID in reason.
		rCode, rSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusServiceUnavailable, rCode)
		require.Equal(t, statusNotReady, rSt.Status)
		require.Equal(t, 1, rSt.ApplyStalledShards)
		require.Equal(t, fmt.Sprintf("assigned shard %d apply is stalled", qID), rSt.Reason)

		ready, details := s.readySnapshot()
		require.False(t, ready)
		require.Equal(t, 1, details["apply_stalled_shards"])
	})

	t.Run("wal_halted_fails_both_health_and_ready", func(t *testing.T) {
		dataDir := t.TempDir()
		walDir := filepath.Join(dataDir, "wal")
		s := startSingleKVQueueStoreForHealthTest(t, "health-wal-halted", dataDir, walDir)

		// Write one KV key so the active WAL segment has at least one record
		// and SealActiveSegment attempts to open a new segment file.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		clTr := s.ClientTransport()
		defer func() { _ = clTr.Close() }()
		client, err := cluster.NewClient(cluster.ClientConfig{
			Transport: clTr,
			Seeds:     []string{s.AdvertiseAddr()},
		})
		require.NoError(t, err)
		_, err = client.RefreshTable(ctx)
		require.NoError(t, err)
		key, _ := makeDebugKVKey(t, "wal-halt-tenant", "ns", "k1")
		_, err = client.KVSet(ctx, kvstore.SetReq{
			Key:   key,
			Value: []byte("trigger-wal-record"),
			TTL:   time.Hour,
		})
		require.NoError(t, err)

		// Make walDir read-only so WAL rotation hits a durability I/O error and halts.
		require.NoError(t, os.Chmod(walDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(walDir, 0o700) })

		sealErr := s.Node().WALCoordinator().WAL().SealActiveSegment()
		require.Error(t, sealErr)
		require.True(t, s.Node().WALHalted(), "expected WAL to halt after segment rotation I/O failure")

		// /health MUST return 503 Unhealthy when shared WAL is halted.
		hCode, hSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/health")
		require.Equal(t, http.StatusServiceUnavailable, hCode)
		require.Equal(t, statusUnhealthy, hSt.Status)
		require.True(t, hSt.WALHalted)
		require.Equal(t, "shared WAL is halted", hSt.Reason)

		// /ready MUST also return 503 Not Ready when shared WAL is halted.
		rCode, rSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusServiceUnavailable, rCode)
		require.Equal(t, statusNotReady, rSt.Status)
		require.True(t, rSt.WALHalted)
		require.Equal(t, "shared WAL is halted", rSt.Reason)

		ready, details := s.readySnapshot()
		require.False(t, ready)
		require.Equal(t, true, details["wal_halted"])
	})
}

func TestGracefulRestartMarksBootScopedDrainTransfersPrimariesAndRaftLeader(t *testing.T) {
	nodeIDs := []string{"gr-1", "gr-2", "gr-3"}
	azs := []string{"az-a", "az-b", "az-c"}
	rpcAddrs := make([]string, len(nodeIDs))
	raftAddrs := make([]string, len(nodeIDs))
	dataDirs := make([]string, len(nodeIDs))
	peers := make([]PeerConfig, len(nodeIDs))

	for i, id := range nodeIDs {
		rpcAddrs[i] = reserveTCPAddr(t)
		raftAddrs[i] = reserveTCPAddr(t)
		dataDirs[i] = t.TempDir()
		peers[i] = PeerConfig{
			ID:       id,
			RaftAddr: raftAddrs[i],
			Addr:     rpcAddrs[i],
			AZ:       azs[i],
			Voter:    true,
		}
	}

	makeStore := func(i int) *Store {
		t.Helper()
		s, err := New(Config{
			NodeID:            nodeIDs[i],
			AZ:                azs[i],
			ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV),
			BindAddr:          rpcAddrs[i],
			AdvertiseAddr:     rpcAddrs[i],
			RaftAddr:          raftAddrs[i],
			HTTPAddr:          "127.0.0.1:0",
			DataDir:           dataDirs[i],
			Peers:             peers,
			KVShardCount:      6,
			ReplicationFactor: 3,
			BootstrapExpect:   3,
			KeyTTL:            24 * time.Hour,
			Security: SecurityConfig{
				LoopbackOnly: true,
			},
			Observability: ObservabilityConfig{
				Metrics: MetricsNone,
			},
			Admission: AdmissionConfig{
				DisableDiskAdmission: true,
			},
			Tuning: TuningConfig{
				KVUseMemEngine: true,
				ReportInterval: 50 * time.Millisecond,
				StepInterval:   100 * time.Millisecond,
				DrainTimeout:   10 * time.Second,
				TuneRaft:       fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		})
		require.NoError(t, err)
		return s
	}

	stores := make([]*Store, len(nodeIDs))
	for i := range nodeIDs {
		stores[i] = makeStore(i)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		for _, s := range stores {
			if s != nil {
				s.CutDrain()
				_ = s.Stop(stopCtx)
			}
		}
	})

	for _, s := range stores {
		require.NoError(t, s.Start(ctx))
	}
	for _, s := range stores {
		require.NoError(t, s.WaitReady(ctx), "node %s did not become ready", s.NodeID())
	}

	// Pick the current Raft leader to test BOTH parallel primary transfer +
	// boot-scoped Drain=true AND Raft TransferLeadership on graceful Stop().
	leaderIdx := -1
	for i, s := range stores {
		if s.Coordinator().IsLeader() {
			leaderIdx = i
			break
		}
	}
	require.NotEqual(t, -1, leaderIdx, "expected one Raft leader")
	victim := stores[leaderIdx]
	victimID := victim.NodeID()
	prevBootID := victim.Node().BootID()
	require.NotEmpty(t, prevBootID)

	// Confirm victim owns at least one primary before shutdown.
	tblBefore := victim.Coordinator().Table()
	require.NotNil(t, tblBefore)
	primariesBefore := 0
	for _, sr := range tblBefore.Shards {
		if sr.Primary == victimID {
			primariesBefore++
		}
	}
	require.Greater(t, primariesBefore, 0, "expected leader node %s to own primary shards before stop", victimID)

	// Gracefully stop the Raft leader node.
	require.NoError(t, victim.Stop(ctx))

	var survivors []*Store
	for i, s := range stores {
		if i != leaderIdx {
			survivors = append(survivors, s)
		}
	}

	// 1. A surviving voter must hold Raft leadership promptly.
	var newLeader *Store
	require.Eventually(t, func() bool {
		for _, s := range survivors {
			if s.Coordinator().IsLeader() {
				newLeader = s
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "Raft leadership did not transfer to a surviving voter")

	// 2. Routing table on surviving nodes must show Drain=true scoped to prevBootID
	// and ZERO primaries remaining on victimID.
	require.Eventually(t, func() bool {
		tbl := newLeader.Coordinator().Table()
		if tbl == nil {
			return false
		}
		row, ok := tbl.Node(victimID)
		if !ok || !row.Drain || row.DrainBootID != prevBootID {
			return false
		}
		for _, sr := range tbl.Shards {
			if sr.Primary == victimID {
				return false
			}
		}
		return true
	}, 5*time.Second, 25*time.Millisecond, "stopped node %s must be marked boot-scoped Drain=true with zero primaries", victimID)

	// 3. Restart the stopped node on the same DataDir (fresh auto-generated BootID).
	// Registration with the new BootID must automatically clear the shutdown Drain flag
	// and let the node reach /ready 200 OK cleanly.
	restarted := makeStore(leaderIdx)
	stores[leaderIdx] = restarted
	require.NoError(t, restarted.Start(ctx))
	require.NoError(t, restarted.WaitReady(ctx), "restarted node %s did not become ready", victimID)

	require.NotEqual(t, prevBootID, restarted.Node().BootID(), "restarted node must get a fresh BootID")

	tblAfter := newLeader.Coordinator().Table()
	require.NotNil(t, tblAfter)
	restartedRow, ok := tblAfter.Node(victimID)
	require.True(t, ok)
	require.Equal(t, restarted.Node().BootID(), restartedRow.BootID)
	require.False(t, restartedRow.Drain, "clean restart with new BootID must clear boot-scoped Drain")
	require.Empty(t, restartedRow.DrainBootID, "clean restart must clear DrainBootID")

	rCode, rSt := fetchJSONStatus(t, "http://"+restarted.HTTPAddr()+"/ready")
	require.Equal(t, http.StatusOK, rCode)
	require.Equal(t, statusReady, rSt.Status)
}

func TestRaftAdvertiseAddrAndCatchupBandwidthDefaults(t *testing.T) {
	t.Run("buildRaftPeers_prefers_RaftAdvertiseAddr", func(t *testing.T) {
		s := &Store{
			cfg: Config{
				NodeID:            "n1",
				RaftAddr:          "0.0.0.0:9002",
				RaftAdvertiseAddr: "10.0.0.10:9002",
			},
		}
		peers := s.buildRaftPeers("10.0.0.10:9001")
		require.Len(t, peers, 1)
		require.Equal(t, "10.0.0.10:9002", peers[0].RaftAddr)
		require.Equal(t, "10.0.0.10:9001", peers[0].Addr)
	})

	t.Run("catchup_bandwidth_default_vs_unlimited", func(t *testing.T) {
		newNodeStore := func(t *testing.T, bw int64) *Store {
			t.Helper()
			s, err := New(Config{
				NodeID:            "bw-node",
				BindAddr:          "127.0.0.1:0",
				RaftAddr:          reserveTCPAddr(t),
				DataDir:           t.TempDir(),
				KVShardCount:      1,
				ReplicationFactor: 1,
				KeyTTL:            time.Hour,
				Observability:     ObservabilityConfig{Metrics: MetricsNone},
				Admission:         AdmissionConfig{DisableDiskAdmission: true},
				Tuning: TuningConfig{
					KVUseMemEngine:              true,
					CatchupBandwidthBytesPerSec: bw,
					ReportInterval:              50 * time.Millisecond,
					StepInterval:                100 * time.Millisecond,
					TuneRaft:                    fastTestRaft,
				},
				Logger: logger.VoidLogger(),
			})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			require.NoError(t, s.Start(ctx))
			t.Cleanup(func() {
				s.CutDrain()
				_ = s.Stop(context.Background())
			})
			return s
		}

		// 0 defaults to DefaultCatchupBandwidthBytesPerSec (128 MiB/s).
		defStore := newNodeStore(t, 0)
		require.Equal(t, DefaultCatchupBandwidthBytesPerSec, defStore.cfg.Tuning.CatchupBandwidthBytesPerSec)
		require.Equal(t, DefaultCatchupBandwidthBytesPerSec, defStore.cfg.resolvedCatchupBandwidthBytesPerSec())

		// Explicit positive value passes through.
		customStore := newNodeStore(t, 32<<20)
		require.Equal(t, int64(32<<20), customStore.cfg.Tuning.CatchupBandwidthBytesPerSec)
		require.Equal(t, int64(32<<20), customStore.cfg.resolvedCatchupBandwidthBytesPerSec())

		// Negative disables the limit (unlimited -> 0 in cluster.NodeConfig).
		unlimStore := newNodeStore(t, -1)
		require.Equal(t, int64(-1), unlimStore.cfg.Tuning.CatchupBandwidthBytesPerSec)
		require.Zero(t, unlimStore.cfg.resolvedCatchupBandwidthBytesPerSec())
	})
}

func TestDrainShardPrimaryHandlesTransferInProgress(t *testing.T) {
	makeTable := func(primary string, term uint64) *cluster.Table {
		tbl := cluster.NewTable()
		tbl.Shards[1] = cluster.ShardRow{
			ShardID:  1,
			Kind:     cluster.ShardKindKV,
			Primary:  primary,
			Replicas: []string{"n1", "n2", "n3"},
			InSync:   []string{"n1", "n2", "n3"},
			Term:     term,
			Epoch:    1,
		}
		return tbl
	}

	t.Run("waits_for_concurrent_transfer_to_complete", func(t *testing.T) {
		var calls int
		currentPrimary := "n1"
		currentTerm := uint64(1)

		ok, err := drainShardPrimary(
			context.Background(),
			"n1",
			0,
			makeTable("n1", 1).Shards[1],
			func() *cluster.Table {
				return makeTable(currentPrimary, currentTerm)
			},
			func(_ context.Context, fromNodeID string, shardID uint32, _ string, _ uint64) error {
				require.Equal(t, "n1", fromNodeID)
				require.Equal(t, uint32(1), shardID)
				calls++
				if calls == 2 {
					// Simulate the concurrent controller transfer completing
					// while drainShardPrimary polls the table.
					currentPrimary = "n3"
					currentTerm = 2
				}
				return cluster.ErrTransferInProgress
			},
			5*time.Millisecond,
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, 2, calls)
	})

	t.Run("retries_after_concurrent_transfer_or_task_clears_without_moving_primary", func(t *testing.T) {
		var calls int
		var seenTargets []string

		ok, err := drainShardPrimary(
			context.Background(),
			"n1",
			0,
			makeTable("n1", 1).Shards[1],
			func() *cluster.Table {
				return makeTable("n1", 1)
			},
			func(_ context.Context, _ string, _ uint32, toNodeID string, _ uint64) error {
				calls++
				seenTargets = append(seenTargets, toNodeID)
				if calls < 3 {
					return cluster.ErrTransferInProgress
				}
				return nil
			},
			5*time.Millisecond,
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, 3, calls)
		// ErrTransferInProgress must not burn through target attempts.
		require.Equal(t, []string{"n2", "n2", "n2"}, seenTargets)
	})

	t.Run("respects_context_cancellation_while_waiting", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()

		ok, err := drainShardPrimary(
			ctx,
			"n1",
			0,
			makeTable("n1", 1).Shards[1],
			func() *cluster.Table {
				return makeTable("n1", 1)
			},
			func(_ context.Context, _ string, _ uint32, _ string, _ uint64) error {
				return cluster.ErrTransferInProgress
			},
			10*time.Millisecond,
		)
		require.False(t, ok)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, cluster.ErrTransferInProgress)
	})
}

func TestStopSkipDrainAndCutDrainSkipRaftTransfer(t *testing.T) {
	// Long Raft timeouts (2s ElectionTimeout) mean an ungraceful shutdown
	// without LeadershipTransfer will not elect a new leader for ~1.8s+,
	// whereas an unwanted TransferLeadership inside RaftCoordinator.Close()
	// would hand off leadership in <100ms (or block up to 2s if peers stall).
	slowElectionRaft := func(conf *raft.Config) {
		conf.HeartbeatTimeout = 2 * time.Second
		conf.ElectionTimeout = 2 * time.Second
		conf.LeaderLeaseTimeout = 1 * time.Second
		conf.CommitTimeout = 10 * time.Millisecond
		conf.SnapshotThreshold = 1024
	}

	startThreeNodeCluster := func(t *testing.T, skipDrain bool) ([]*Store, *Store, []*Store) {
		t.Helper()
		nodeIDs := []string{"sd-1", "sd-2", "sd-3"}
		azs := []string{"az-a", "az-b", "az-c"}
		rpcAddrs := make([]string, len(nodeIDs))
		raftAddrs := make([]string, len(nodeIDs))
		peers := make([]PeerConfig, len(nodeIDs))
		for i, id := range nodeIDs {
			rpcAddrs[i] = reserveTCPAddr(t)
			raftAddrs[i] = reserveTCPAddr(t)
			peers[i] = PeerConfig{
				ID:       id,
				RaftAddr: raftAddrs[i],
				Addr:     rpcAddrs[i],
				AZ:       azs[i],
				Voter:    true,
			}
		}

		stores := make([]*Store, len(nodeIDs))
		for i, id := range nodeIDs {
			s, err := New(Config{
				NodeID:            id,
				AZ:                azs[i],
				ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV),
				BindAddr:          rpcAddrs[i],
				AdvertiseAddr:     rpcAddrs[i],
				RaftAddr:          raftAddrs[i],
				HTTPAddr:          "127.0.0.1:0",
				DataDir:           t.TempDir(),
				Peers:             peers,
				KVShardCount:      3,
				ReplicationFactor: 3,
				BootstrapExpect:   3,
				KeyTTL:            24 * time.Hour,
				Security:          SecurityConfig{LoopbackOnly: true},
				Observability:     ObservabilityConfig{Metrics: MetricsNone},
				Admission:         AdmissionConfig{DisableDiskAdmission: true},
				Tuning: TuningConfig{
					KVUseMemEngine: true,
					InMemoryRaft:   true,
					ReportInterval: 50 * time.Millisecond,
					StepInterval:   100 * time.Millisecond,
					DrainTimeout:   5 * time.Second,
					SkipDrain:      skipDrain,
					TuneRaft:       slowElectionRaft,
				},
				Logger: logger.VoidLogger(),
			})
			require.NoError(t, err)
			stores[i] = s
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer stopCancel()
			for _, s := range stores {
				if s != nil {
					s.CutDrain()
					_ = s.Stop(stopCtx)
				}
			}
		})

		for _, s := range stores {
			require.NoError(t, s.Start(ctx))
		}
		for _, s := range stores {
			require.NoError(t, s.WaitReady(ctx), "node %s did not become ready", s.NodeID())
		}

		var leader *Store
		var followers []*Store
		for _, s := range stores {
			if s.Coordinator().IsLeader() {
				leader = s
			} else {
				followers = append(followers, s)
			}
		}
		require.NotNil(t, leader, "expected one Raft leader")
		require.Len(t, followers, 2)
		return stores, leader, followers
	}

	assertNoImmediateRaftTransfer := func(t *testing.T, followers []*Store) {
		t.Helper()
		require.Never(t, func() bool {
			for _, f := range followers {
				if f.Coordinator().IsLeader() {
					return true
				}
			}
			return false
		}, 400*time.Millisecond, 10*time.Millisecond,
			"surviving follower became leader immediately, indicating unwanted Raft TransferLeadership during Stop()")
	}

	t.Run("SkipDrain", func(t *testing.T) {
		_, leader, followers := startThreeNodeCluster(t, true)
		start := time.Now()
		require.NoError(t, leader.Stop(context.Background()))
		require.Less(t, time.Since(start), 1*time.Second)
		assertNoImmediateRaftTransfer(t, followers)
	})

	t.Run("CutDrain", func(t *testing.T) {
		_, leader, followers := startThreeNodeCluster(t, false)
		leader.CutDrain()
		start := time.Now()
		require.NoError(t, leader.Stop(context.Background()))
		require.Less(t, time.Since(start), 1*time.Second)
		assertNoImmediateRaftTransfer(t, followers)
	})

	t.Run("ShortStopContextNoDoubleWait", func(t *testing.T) {
		_, leader, followers := startThreeNodeCluster(t, false)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, f := range followers {
			f.CutDrain()
			require.NoError(t, f.Stop(ctx))
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer stopCancel()
		start := time.Now()
		_ = leader.Stop(stopCtx)
		require.Less(t, time.Since(start), 1200*time.Millisecond)
	})
}

func TestDrainPrimaryShardsReportsUndispatchedOnTimeoutOrCut(t *testing.T) {
	makeRow := func(shardID uint32, primary string) cluster.ShardRow {
		return cluster.ShardRow{
			ShardID:  shardID,
			Kind:     cluster.ShardKindKV,
			Primary:  primary,
			Replicas: []string{"n1", "n2", "n3"},
			InSync:   []string{"n1", "n2", "n3"},
			Term:     1,
			Epoch:    1,
		}
	}

	makeTable := func(rows ...cluster.ShardRow) *cluster.Table {
		tbl := cluster.NewTable()
		for _, r := range rows {
			tbl.Shards[r.ShardID] = r
		}
		return tbl
	}

	t.Run("already_expired_before_dispatch", func(t *testing.T) {
		primaries := []cluster.ShardRow{
			makeRow(1, "n1"),
			makeRow(2, "n1"),
			makeRow(3, "n1"),
		}
		tbl := makeTable(primaries...)

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		var transferCalls atomic.Int32
		transferred, failed, err := drainPrimaryShards(
			ctx,
			"n1",
			primaries,
			2,
			func() *cluster.Table { return tbl },
			func(_ context.Context, _ string, _ uint32, _ string, _ uint64) error {
				transferCalls.Add(1)
				return nil
			},
			5*time.Millisecond,
		)
		require.Zero(t, transferCalls.Load())
		require.Zero(t, transferred)
		require.Equal(t, int64(3), failed)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Contains(t, err.Error(), "shard 1:")
		require.Contains(t, err.Error(), "shard 2:")
		require.Contains(t, err.Error(), "shard 3:")
	})

	t.Run("cut_mid_dispatch_after_first_shard_succeeds", func(t *testing.T) {
		primaries := []cluster.ShardRow{
			makeRow(1, "n1"),
			makeRow(2, "n1"),
			makeRow(3, "n1"),
		}
		var tblMu sync.Mutex
		tbl := makeTable(primaries...)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		transferred, failed, err := drainPrimaryShards(
			ctx,
			"n1",
			primaries,
			1,
			func() *cluster.Table {
				tblMu.Lock()
				defer tblMu.Unlock()
				return tbl
			},
			func(_ context.Context, _ string, shardID uint32, _ string, _ uint64) error {
				require.Equal(t, uint32(1), shardID)
				// Simulate drain being cut while shard 1 is in flight, before
				// shards 2 and 3 can acquire the concurrency semaphore.
				cancel()
				tblMu.Lock()
				tbl = makeTable(makeRow(1, "n2"), makeRow(2, "n1"), makeRow(3, "n1"))
				tblMu.Unlock()
				return nil
			},
			5*time.Millisecond,
		)
		require.Equal(t, int64(1), transferred)
		require.Equal(t, int64(2), failed)
		require.ErrorIs(t, err, context.Canceled)
		require.NotContains(t, err.Error(), "shard 1:")
		require.Contains(t, err.Error(), "shard 2:")
		require.Contains(t, err.Error(), "shard 3:")
	})

	t.Run("undispatched_shard_already_moved_not_counted_failed", func(t *testing.T) {
		primaries := []cluster.ShardRow{
			makeRow(1, "n1"),
			makeRow(2, "n1"),
			makeRow(3, "n1"),
		}
		var tblMu sync.Mutex
		tbl := makeTable(primaries...)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		transferred, failed, err := drainPrimaryShards(
			ctx,
			"n1",
			primaries,
			1,
			func() *cluster.Table {
				tblMu.Lock()
				defer tblMu.Unlock()
				return tbl
			},
			func(_ context.Context, _ string, shardID uint32, _ string, _ uint64) error {
				require.Equal(t, uint32(1), shardID)
				cancel()
				// Shard 3 moved off n1 concurrently, while shard 2 is still primary.
				tblMu.Lock()
				tbl = makeTable(makeRow(1, "n2"), makeRow(2, "n1"), makeRow(3, "n3"))
				tblMu.Unlock()
				return nil
			},
			5*time.Millisecond,
		)
		require.Equal(t, int64(2), transferred)
		require.Equal(t, int64(1), failed)
		require.ErrorIs(t, err, context.Canceled)
		require.Contains(t, err.Error(), "shard 2:")
		require.NotContains(t, err.Error(), "shard 3:")
	})
}

func TestDrainShardPrimaryHandlesTermStale(t *testing.T) {
	makeTable := func(primary string, term uint64) *cluster.Table {
		tbl := cluster.NewTable()
		tbl.Shards[1] = cluster.ShardRow{
			ShardID:  1,
			Kind:     cluster.ShardKindKV,
			Primary:  primary,
			Replicas: []string{"n1", "n2", "n3"},
			InSync:   []string{"n1", "n2", "n3"},
			Term:     term,
			Epoch:    1,
		}
		return tbl
	}

	t.Run("returns_transferred_when_no_longer_primary", func(t *testing.T) {
		currentPrimary := "n1"
		currentTerm := uint64(1)
		var calls int

		ok, err := drainShardPrimary(
			context.Background(),
			"n1",
			0,
			makeTable("n1", 1).Shards[1],
			func() *cluster.Table {
				return makeTable(currentPrimary, currentTerm)
			},
			func(_ context.Context, _ string, _ uint32, _ string, expectedTerm uint64) error {
				calls++
				require.Equal(t, uint64(1), expectedTerm)
				// Another node took over at term 2.
				currentPrimary = "n2"
				currentTerm = 2
				return fmt.Errorf("%w: expected term 1, current term 2", cluster.ErrTermStale)
			},
			5*time.Millisecond,
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, 1, calls)
	})

	t.Run("retries_with_updated_term_when_still_primary", func(t *testing.T) {
		currentTerm := uint64(1)
		var seenTerms []uint64

		ok, err := drainShardPrimary(
			context.Background(),
			"n1",
			0,
			makeTable("n1", 1).Shards[1],
			func() *cluster.Table {
				return makeTable("n1", currentTerm)
			},
			func(_ context.Context, _ string, _ uint32, _ string, expectedTerm uint64) error {
				seenTerms = append(seenTerms, expectedTerm)
				if expectedTerm == 1 {
					// This node is still primary, now at term 2.
					currentTerm = 2
					return fmt.Errorf("%w: expected term 1, current term 2", cluster.ErrTermStale)
				}
				return nil
			},
			5*time.Millisecond,
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []uint64{1, 2}, seenTerms)
	})

	t.Run("polls_until_lagging_table_updates_term_when_still_primary", func(t *testing.T) {
		var tableReads int
		var seenTerms []uint64

		ok, err := drainShardPrimary(
			context.Background(),
			"n1",
			0,
			makeTable("n1", 1).Shards[1],
			func() *cluster.Table {
				tableReads++
				// Initial refresh + first refresh after ErrTermStale still see
				// stale term 1; after polling once, the table reflects term 2.
				if tableReads <= 2 {
					return makeTable("n1", 1)
				}
				return makeTable("n1", 2)
			},
			func(_ context.Context, _ string, _ uint32, _ string, expectedTerm uint64) error {
				seenTerms = append(seenTerms, expectedTerm)
				if expectedTerm < 2 {
					return fmt.Errorf("%w: expected term %d, current term 2", cluster.ErrTermStale, expectedTerm)
				}
				return nil
			},
			5*time.Millisecond,
		)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []uint64{1, 2}, seenTerms)
	})

	t.Run("fails_on_deadline_without_spinning_when_table_lags", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Millisecond)
		defer cancel()

		var calls int
		ok, err := drainShardPrimary(
			ctx,
			"n1",
			0,
			makeTable("n1", 1).Shards[1],
			func() *cluster.Table {
				return makeTable("n1", 1)
			},
			func(_ context.Context, _ string, _ uint32, _ string, _ uint64) error {
				calls++
				return fmt.Errorf("%w: expected term 1, current term 2", cluster.ErrTermStale)
			},
			10*time.Millisecond,
		)
		require.False(t, ok)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, cluster.ErrTermStale)
		require.LessOrEqual(t, calls, 10, "ErrTermStale with lagging table must poll rather than spin")
	})
}

func TestHealthAndReadyStatusConcurrentWithStartAndStop(t *testing.T) {
	s, err := New(Config{
		NodeID:            "race-health-node",
		AZ:                "az-a",
		ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV),
		BindAddr:          "127.0.0.1:0",
		RaftAddr:          reserveTCPAddr(t),
		HTTPAddr:          "127.0.0.1:0",
		DataDir:           t.TempDir(),
		KVShardCount:      1,
		ReplicationFactor: 1,
		KeyTTL:            time.Hour,
		Observability: ObservabilityConfig{
			Metrics: MetricsNone,
		},
		Admission: AdmissionConfig{
			DisableDiskAdmission: true,
		},
		Tuning: TuningConfig{
			KVUseMemEngine: true,
			InMemoryRaft:   true,
			ReportInterval: 50 * time.Millisecond,
			StepInterval:   100 * time.Millisecond,
			TuneRaft:       fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	})
	require.NoError(t, err)

	stopPolling := make(chan struct{})
	var pollWG sync.WaitGroup
	for range 4 {
		pollWG.Add(1)
		go func() {
			defer pollWG.Done()
			for {
				select {
				case <-stopPolling:
					return
				default:
					_ = s.HealthStatus()
					_ = s.ReadyStatus()
				}
			}
		}()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, s.Start(ctx))
	require.NoError(t, s.WaitReady(ctx))

	s.CutDrain()
	require.NoError(t, s.Stop(ctx))

	close(stopPolling)
	pollWG.Wait()

	hSt := s.HealthStatus()
	require.True(t, hSt.Closed)
	require.Equal(t, statusUnhealthy, hSt.Status)

	rSt := s.ReadyStatus()
	require.True(t, rSt.Closed)
	require.Equal(t, statusNotReady, rSt.Status)
}
