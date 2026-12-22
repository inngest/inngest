package clusterfx

import (
	"context"
	"encoding/binary"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/stretchr/testify/require"
)

func TestConfigValidateQueueAndSharedPebbleCache(t *testing.T) {
	base := func() Config {
		return Config{
			NodeID:            "queue-node-1",
			BindAddr:          "127.0.0.1:9001",
			RaftAddr:          "127.0.0.1:9002",
			DataDir:           t.TempDir(),
			ShardCount:        0,
			IdemShardCount:    0,
			QueueShardCount:   2,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
		}
	}

	t.Run("valid queue config", func(t *testing.T) {
		cfg := base()
		require.NoError(t, cfg.Validate())

		cfg.Tuning.QueueColdIndexMemTableBytes = 8 << 20
		cfg.Tuning.ClaimWorkLimit = 256
		require.NoError(t, cfg.Validate())
	})

	t.Run("rejects negative QueueShardCount and ClaimWorkLimit", func(t *testing.T) {
		cfg := base()
		cfg.QueueShardCount = -1
		require.ErrorContains(t, cfg.Validate(), "QueueShardCount")

		cfg = base()
		cfg.Tuning.ClaimWorkLimit = -1
		require.ErrorContains(t, cfg.Validate(), "ClaimWorkLimit")
	})

	t.Run("validates QueueColdIndexMemTableBytes range", func(t *testing.T) {
		for _, bad := range []int{-1, 1024, 512 << 10, 4 << 30} {
			cfg := base()
			cfg.Tuning.QueueColdIndexMemTableBytes = bad
			err := cfg.Validate()
			require.ErrorIs(t, err, statestore.ErrInvalidArg, "QueueColdIndexMemTableBytes=%d", bad)
			require.ErrorContains(t, err, "QueueColdIndexMemTableBytes")
		}
		for _, good := range []int{0, 1 << 20, 4 << 20, 16 << 20} {
			cfg := base()
			cfg.Tuning.QueueColdIndexMemTableBytes = good
			require.NoError(t, cfg.Validate(), "QueueColdIndexMemTableBytes=%d", good)
		}
	})

	t.Run("hasBootstrapShards includes QueueShardCount", func(t *testing.T) {
		cfg := base()
		cfg.Join = []string{"127.0.0.1:9001"}
		cfg.ReplicationFactor = 3
		cfg.BootstrapExpect = 2
		require.ErrorContains(t, cfg.Validate(), "BootstrapExpect")

		cfg.BootstrapExpect = 3
		require.NoError(t, cfg.Validate())
	})

	t.Run("rejects combined KV and Queue Pebble memtables exceeding KVCacheBytes", func(t *testing.T) {
		// the two KV replicas use the full memtable budget.  the queue
		// replicas fit alone but cannot share the cache with both KV replicas.
		cfg := base()
		cfg.KVShardCount = 2
		cfg.Tuning.KVCacheBytes = cluster.DefaultMinKVBlockCacheBytes + int64(pebblepool.DefaultKVNumDBs)*kvPoolDBMemTableBytes
		cfg.QueueShardCount = 0
		require.NoError(t, cfg.Validate(), "KV alone should fit")

		cfg.KVShardCount = 0
		cfg.QueueShardCount = 8
		require.NoError(t, cfg.Validate(), "queue alone should fit")

		cfg.KVShardCount = 2
		cfg.QueueShardCount = 8
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "shared pebble kv cache")

		// Switching queue cold index to in-memory removes queue memtables from the budget.
		cfg.Tuning.QueueUseMemColdIndex = true
		require.NoError(t, cfg.Validate())

		// Queue-only Pebble exceeding budget is also rejected, and passes with QueueUseMemColdIndex.
		qOnly := base()
		qOnly.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindQueue)
		qOnly.Tuning.KVCacheBytes = 384 << 20
		qOnly.QueueShardCount = 16
		qOnly.Tuning.QueueColdIndexMemTableBytes = 8 << 20 // 16 * 2 * 8 MiB + 256 MiB = 512 MiB > 384 MiB
		require.ErrorIs(t, qOnly.Validate(), statestore.ErrInvalidArg)

		qOnly.Tuning.QueueUseMemColdIndex = true
		require.NoError(t, qOnly.Validate())
	})

	t.Run("heterogeneous role-scoped ShardKinds conservatively budgets full shardCount", func(t *testing.T) {
		// 10-node cluster with 48 queue shards and 512 MiB KVCacheBytes:
		// Role-scoped --shard-kinds queue node may host up to all 48 replicas
		// (e.g. only 2 queue nodes in a 10-node cluster):
		// 48 * 2 * 4 MiB + 256 MiB = 640 MiB > 512 MiB -> must be rejected by Validate().
		cfg := base()
		cfg.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindQueue)
		cfg.Join = []string{"127.0.0.1:9001"}
		cfg.BootstrapExpect = 10
		cfg.ReplicationFactor = 2
		cfg.QueueShardCount = 48
		cfg.Tuning.KVCacheBytes = 512 << 20
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "shared pebble kv cache")

		// Sizing KVCacheBytes for all 48 replicas (640 MiB) passes.
		cfg.Tuning.KVCacheBytes = 640 << 20
		require.NoError(t, cfg.Validate())

		// Homogeneous cluster (ShardKinds == 0 or all kinds) divides by BootstrapExpect:
		// ceil(48*2/10) = 10 replicas/node -> 10 * 2 * 4 MiB + 256 MiB = 336 MiB <= 512 MiB.
		cfg.Tuning.KVCacheBytes = 512 << 20
		cfg.ShardKinds = 0
		require.NoError(t, cfg.Validate())
		cfg.ShardKinds = allShardKindSet
		require.NoError(t, cfg.Validate())
	})

	t.Run("rejects bootstrap node with zero shards across all kinds", func(t *testing.T) {
		cfg := base()
		cfg.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindQueue)
		cfg.QueueShardCount = 0
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "at least one shard")

		// Non-bootstrap / join / seeds nodes are still allowed to have 0 shards.
		noBoot := cfg
		noBoot.NoBootstrap = true
		require.NoError(t, noBoot.Validate())

		joinNode := cfg
		joinNode.Join = []string{"127.0.0.1:9001"}
		require.NoError(t, joinNode.Validate())

		seedsNode := cfg
		seedsNode.RaftAddr = ""
		seedsNode.Seeds = []string{"127.0.0.1:9001"}
		require.NoError(t, seedsNode.Validate())
	})
}

func TestJoiningNodeBulkHandlers(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  Config
		want int
	}{
		{"seeds", Config{Seeds: []string{"seed"}}, cluster.DefaultClaimWorkLimit + 512},
		{"join", Config{Join: []string{"peer"}, BootstrapExpect: 3, Tuning: TuningConfig{ClaimWorkLimit: 700}}, 1212},
		{"no bootstrap", Config{NoBootstrap: true, ShardCount: 16, IdemShardCount: 4}, cluster.DefaultClaimWorkLimit + 512},
		{"run only", Config{Join: []string{"peer"}, ShardKinds: cluster.NewShardKindSet(cluster.ShardKindRun)}, 256},
		{"large cluster", Config{NoBootstrap: true, ShardCount: 700}, 2800},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.cfg.transportConfig(logger.VoidLogger()).MaxConcurrentBulkHandlers)
		})
	}
}

func TestJoiningNodeBulkReadsDuringClaimWork(t *testing.T) {
	const limit = 256
	cfg := Config{
		Seeds:    []string{"seed"},
		Security: SecurityConfig{LoopbackOnly: true},
		Tuning:   TuningConfig{ClaimWorkLimit: limit},
	}
	server := tcp.New(cfg.transportConfig(logger.VoidLogger()))
	defer func() { _ = server.Close() }()
	parked := make(chan struct{}, limit)
	release := make(chan struct{})
	addr, err := server.Listen("127.0.0.1:0", func(ctx context.Context, id uint8, payload []byte) (uint8, []byte, error) {
		if id == cluster.MsgQueueClaimWork {
			parked <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		}
		return id, payload, nil
	})
	require.NoError(t, err)
	client := cfg.ClientTransport()
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	var claims sync.WaitGroup
	defer claims.Wait()
	defer cancel()
	defer close(release)

	for range limit {
		claims.Go(func() {
			_, _, _ = client.CallBulk(ctx, addr, cluster.MsgQueueClaimWork, nil)
		})
	}
	for range limit {
		select {
		case <-parked:
		case <-ctx.Done():
			t.Fatal("timed out waiting for parked claims")
		}
	}
	for _, id := range []uint8{cluster.MsgCatchupBlockChunkReq, cluster.MsgKVGet} {
		got, _, err := client.CallBulk(ctx, addr, id, nil)
		require.NoError(t, err)
		require.Equal(t, id, got)
	}
}

func TestClusterFXQueueBootstrapAndBulkHandlers(t *testing.T) {
	ensureTestMeterProvider()

	// check the bulk handler count for default, custom, and non-queue configs.
	defaultQueueTCP := (Config{
		QueueShardCount: 2,
	}).transportConfig(logger.VoidLogger())
	require.GreaterOrEqual(t, defaultQueueTCP.MaxConcurrentBulkHandlers, cluster.DefaultClaimWorkLimit+512)

	customQueueTCP := (Config{
		ShardKinds: cluster.NewShardKindSet(cluster.ShardKindQueue),
		Tuning:     TuningConfig{ClaimWorkLimit: 700},
	}).transportConfig(logger.VoidLogger())
	require.GreaterOrEqual(t, customQueueTCP.MaxConcurrentBulkHandlers, 700+512)

	nonQueueTCP := (Config{
		ShardKinds: cluster.NewShardKindSet(cluster.ShardKindRun),
	}).transportConfig(logger.VoidLogger())
	require.Equal(t, 256, nonQueueTCP.MaxConcurrentBulkHandlers)

	// Zero-valued ShardKinds with QueueShardCount == 0 (existing Run/Idem/KV-only
	// clusters) must keep the base bulk handler sizing and not be bumped to
	// queue ClaimWork headroom.
	defaultNonQueueTCP := (Config{
		ShardCount:     16,
		IdemShardCount: 4,
		KVShardCount:   4,
	}).transportConfig(logger.VoidLogger())
	require.Equal(t, 256, defaultNonQueueTCP.MaxConcurrentBulkHandlers)

	// Bootstrap a 3-node cluster with QueueShardCount=2 and KVShardCount=1.
	const claimWorkLimit = 600
	nodeIDs := []string{"q-1", "q-2", "q-3"}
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
		cfg := Config{
			NodeID:            id,
			AZ:                azs[i],
			ShardKinds:        cluster.NewShardKindSet(cluster.ShardKindKV, cluster.ShardKindQueue),
			BindAddr:          rpcAddrs[i],
			AdvertiseAddr:     rpcAddrs[i],
			RaftAddr:          raftAddrs[i],
			HTTPAddr:          "127.0.0.1:0",
			DataDir:           t.TempDir(),
			Peers:             peers,
			ShardCount:        0,
			IdemShardCount:    0,
			KVShardCount:      1,
			QueueShardCount:   2,
			ReplicationFactor: 3,
			BootstrapExpect:   3,
			KeyTTL:            24 * time.Hour,
			Security: SecurityConfig{
				LoopbackOnly: true,
			},
			Observability: ObservabilityConfig{
				Metrics:         MetricsPrometheus,
				MetricsInterval: time.Hour,
			},
			Admission: AdmissionConfig{
				DisableDiskAdmission: true,
			},
			Tuning: TuningConfig{
				KVUseMemEngine:       true,
				QueueUseMemColdIndex: true,
				QueueUseMemCold:      true,
				ClaimWorkLimit:       claimWorkLimit,
				ReportInterval:       50 * time.Millisecond,
				StepInterval:         100 * time.Millisecond,
				DrainTimeout:         5 * time.Second,
				TuneRaft:             fastTestRaft,
			},
			Logger: logger.VoidLogger(),
		}
		s, err := New(cfg)
		require.NoError(t, err)
		stores[i] = s
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		for _, s := range stores {
			s.CutDrain()
			_ = s.Stop(stopCtx)
		}
	})

	for _, s := range stores {
		require.NoError(t, s.Start(ctx))
		require.GreaterOrEqual(t, s.trCfg.MaxConcurrentBulkHandlers, claimWorkLimit+512,
			"store %s must size bulk handlers >= ClaimWorkLimit + 512", s.NodeID())
	}
	for _, s := range stores {
		require.NoError(t, s.WaitReady(ctx), "node %s did not become ready", s.NodeID())
	}

	for _, s := range stores {
		rCode, rSt := fetchJSONStatus(t, "http://"+s.HTTPAddr()+"/ready")
		require.Equal(t, http.StatusOK, rCode)
		require.Equal(t, statusReady, rSt.Status)
		require.Equal(t, 3, rSt.TotalShards)
		require.Equal(t, 3, rSt.MountedShards)
	}

	clTr := stores[0].ClientTransport()
	defer func() { _ = clTr.Close() }()
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport: clTr,
		Seeds:     rpcAddrs,
	})
	require.NoError(t, err)

	tbl, err := client.RefreshTable(ctx)
	require.NoError(t, err)
	require.Len(t, tbl.KVShardIDs, 1)
	require.Len(t, tbl.QueueShardIDs, 2)

	queueShardIDs := client.QueueShardIDs()
	require.Len(t, queueShardIDs, 2)
	require.Less(t, queueShardIDs[0], queueShardIDs[1])

	// Find a GroupScope (L4) that routes to queueShardIDs[0].
	var groupScope [16]byte
	found := false
	for i := uint64(1); i < 10000; i++ {
		var cand [16]byte
		binary.BigEndian.PutUint64(cand[8:], i)
		if sr, ok := tbl.RouteQueueGroup(cand); ok && sr.ShardID == queueShardIDs[0] {
			groupScope = cand
			found = true
			break
		}
	}
	require.True(t, found, "failed to find group scope routing to queue shard %d", queueShardIDs[0])

	var acctID, envID, fnID, groupID, ownerID [16]byte
	acctID[15] = 1
	envID[15] = 2
	fnID[15] = 3
	groupID[15] = 4
	ownerID[15] = 5

	ptr := stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: acctID,
			L2: envID,
			L3: fnID,
			L4: groupScope,
		},
		BucketVer: 1,
		BucketID:  11,
	}

	// execute Enqueue -> ClaimWork -> ConfirmLease -> AckLease across the bootstrapped cluster
	// with FinalizeOnEmpty, plus a re-arm (late job while F is live -> Ack F -> re-arm).
	enqResp, err := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("clusterfx-queue-item-1"),
		GroupID:         groupID,
		AtMS:            time.Now().UnixMilli() - 100,
		Payload:         []byte("clusterfx-queue-payload"),
		FinalizeOnEmpty: true,
	})
	require.NoError(t, err)
	require.Positive(t, enqResp.LSN)

	claimResp, err := client.QueueClaimWork(ctx, queueShardIDs[0], stqueue.ClaimWorkReq{
		OwnerID:     ownerID,
		ClientID:    "clusterfx-worker-1",
		MaxItems:    4,
		LeaseTTLMS:  2_000,
		Provisional: true,
		MaxWait:     2 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, claimResp.Items, 1)
	claimed := claimResp.Items[0]
	require.Equal(t, enqResp.ItemIDHash, claimed.ItemIDHash)
	require.Equal(t, []byte("clusterfx-queue-payload"), claimed.Payload)
	require.True(t, claimed.Provisional)
	require.Equal(t, queueShardIDs[0], stqueue.ShardIDFromLeaseToken(claimed.LeaseToken))

	confExp, err := client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash: claimed.ItemIDHash,
		LeaseToken: claimed.LeaseToken,
		LeaseTTLMS: 10_000,
		ClientID:   "clusterfx-worker-1",
	})
	require.NoError(t, err)
	require.Greater(t, confExp, claimed.LeaseExpiresAtMS)

	// confirming a FinalizeOnEmpty Start must reserve F's arena bytes and be visible via QueueInspectRun.
	insp, err := client.QueueInspectRun(ctx, groupScope, groupID)
	require.NoError(t, err)
	require.True(t, insp.Tracked)
	require.Equal(t, uint32(1), insp.NormalJobs)
	require.False(t, insp.Finalizing)

	// Zero-scope QueueInspectRun fan-out must find the same tracked run.
	inspFanout, err := client.QueueInspectRun(ctx, [16]byte{}, groupID)
	require.NoError(t, err)
	require.Equal(t, insp, inspFanout)

	// pick the replica in primary mode for queueShardIDs[0].  a follower is
	// also unfenced, so IsFenced cannot tell them apart.
	primaryOf := func(sid uint32) *Store {
		var found *Store
		for _, st := range stores {
			if rep := st.Node().Replica(sid); rep != nil && rep.Mode() == cluster.ModePrimary {
				require.Nil(t, found, "shard %d has two replicas in primary mode", sid)
				found = st
			}
		}
		require.NotNil(t, found, "shard %d has no replica in primary mode", sid)
		return found
	}
	primaryStore := primaryOf(queueShardIDs[0])
	otherPrimary := primaryOf(queueShardIDs[1])

	// Armed runs reserve 0 bytes of user-data Arena capacity across all replicas.
	for _, st := range stores {
		qs := st.Node().QueueShard(queueShardIDs[0])
		require.NotNil(t, qs)
		require.Zero(t, qs.ReservedFinalizeBytes())
		st.FlushMetrics(ctx)
		resBytes, ok := gaugeValue(t, "inngest_statestore_queue_finalize_reserved_bytes", nil)
		require.True(t, ok, "expected finalize_reserved_bytes metric to be emitted")
		require.Zero(t, resBytes)
	}
	rearmsBefore, _ := gaugeValue(t, "inngest_statestore_queue_finalize_rearms_total", nil)

	// ack Start -> triggers F atomically in the dedicated 64-byte finalize pool.
	err = client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: claimed.ItemIDHash,
		LeaseToken: claimed.LeaseToken,
		ClientID:   "clusterfx-worker-1",
	})
	require.NoError(t, err)

	// every replica of queueShardIDs[0] allocates the same 64-byte F chunk,
	// but only the primary reports it.  the prometheus registry is shared by
	// the three stores, so the gauge shows the value of the last store flushed.
	wantPoolBytes := primaryStore.Node().QueueShard(queueShardIDs[0]).FinalizePoolAllocatedBytes()
	require.Equal(t, int64(64), wantPoolBytes)
	for _, st := range stores {
		qs := st.Node().QueueShard(queueShardIDs[0])
		require.NotNil(t, qs)
		require.Eventually(t, func() bool {
			return qs.FinalizePoolAllocatedBytes() == wantPoolBytes
		}, 5*time.Second, 10*time.Millisecond, "store %s must apply the ack and allocate F", st.NodeID())

		st.FlushMetrics(ctx)
		poolBytes, ok := gaugeValue(t, "inngest_statestore_queue_finalize_pool_allocated_bytes", nil)
		require.True(t, ok, "expected finalize_pool_allocated_bytes metric to be emitted")
		want := int64(0)
		if st == primaryStore {
			want = wantPoolBytes
		} else if st == otherPrimary {
			want = otherPrimary.Node().QueueShard(queueShardIDs[1]).FinalizePoolAllocatedBytes()
		}
		require.Equal(t, want, poolBytes, "store %s finalize_pool_allocated_bytes", st.NodeID())
	}

	// enqueue a late job while F is live, then claim+ack F to trigger a re-arm.
	_, err = client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("clusterfx-queue-item-late"),
		GroupID: groupID,
		AtMS:    time.Now().UnixMilli() + 60_000,
		Payload: []byte("late"),
	})
	require.NoError(t, err)

	fClaim, err := client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     stqueue.FinalizePointer(ptr.Scope),
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: false,
		OwnerID:     ownerID,
		ClientID:    "clusterfx-worker-f",
	})
	require.NoError(t, err)
	require.Len(t, fClaim.Items, 1)
	require.NoError(t, client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: fClaim.Items[0].ItemIDHash,
		LeaseToken: fClaim.Items[0].LeaseToken,
		ClientID:   "clusterfx-worker-f",
	}))

	// the rearm is applied on all three replicas.  flushing every store twice
	// must add exactly one to the counter.
	for _, st := range stores {
		qs := st.Node().QueueShard(queueShardIDs[0])
		require.Eventually(t, func() bool {
			return qs.FinalizeRearmCount() == 1
		}, 5*time.Second, 10*time.Millisecond, "store %s must apply the rearm", st.NodeID())
	}
	for range 2 {
		for _, st := range stores {
			st.FlushMetrics(ctx)
		}
	}
	rearmsVal, ok := gaugeValue(t, "inngest_statestore_queue_finalize_rearms_total", nil)
	require.True(t, ok, "expected finalize_rearms_total metric to be emitted")
	require.Equal(t, int64(1), rearmsVal-rearmsBefore, "finalize_rearms_total must count one rearm once across 3 replicas")

	// cancel remaining late job and ack second F to reach clean quiescence.
	require.NoError(t, client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
		GroupID:    groupID,
		GroupScope: groupScope,
	}))
	fClaim2, err := client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     stqueue.FinalizePointer(ptr.Scope),
		MaxItems:    1,
		LeaseTTLMS:  5_000,
		Provisional: false,
		OwnerID:     ownerID,
		ClientID:    "clusterfx-worker-f",
	})
	require.NoError(t, err)
	require.Len(t, fClaim2.Items, 1)
	require.NoError(t, client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: fClaim2.Items[0].ItemIDHash,
		LeaseToken: fClaim2.Items[0].LeaseToken,
		ClientID:   "clusterfx-worker-f",
	}))

	// Flush queue metrics on the first store and verify all queue metrics are emitted cleanly.
	stores[0].FlushMetrics(ctx)
	for _, metricName := range []string{
		"inngest_statestore_queue_claim_work_active",
		"inngest_statestore_queue_claim_work_limit_rejected_total",
		"inngest_statestore_queue_overlay_bytes",
		"inngest_statestore_queue_overlay_budget_bytes",
		"inngest_statestore_queue_apply_lag_lsn",
		"inngest_statestore_queue_persist_lag_lsn",
		"inngest_statestore_queue_checkpoint_lag_lsn",
		"inngest_statestore_queue_unhealthy_shards",
		"inngest_statestore_queue_finalize_rearms_total",
		"inngest_statestore_queue_finalize_reserved_bytes",
		"inngest_statestore_queue_finalize_pool_allocated_bytes",
		"inngest_statestore_queue_pending_finalize_jobs",
		"inngest_statestore_queue_cold_gate_phase_total",
		"inngest_statestore_queue_cold_gate_phase_duration_us_total",
		"inngest_statestore_queue_index_delete_keys_retired_total",
		"inngest_statestore_queue_index_delete_keys_deleted_total",
		"inngest_statestore_queue_index_delete_budget_exhausted_total",
		"inngest_statestore_queue_cold_gate_phase_recent_max_us",
		"inngest_statestore_queue_index_delete_pending_keys",
		"inngest_statestore_queue_index_delete_pending_bytes",
		"inngest_statestore_queue_index_delete_epoch_lag",
		"inngest_statestore_queue_index_delete_since_tombstone_gc_ms",
	} {
		_, ok := gaugeValue(t, metricName, nil)
		require.True(t, ok, "expected queue metric %s to be emitted", metricName)
	}
	for _, sid := range queueShardIDs {
		sd, ok := stores[0].Node().ShardDebug(sid)
		require.True(t, ok)
		require.NotNil(t, sd.QueueColdGate)
		require.Len(t, sd.QueueColdGate.Phases, len(queueengine.ColdGatePhases))
		for _, phase := range queueengine.ColdGatePhases {
			require.Contains(t, sd.QueueColdGate.Phases, phase.String())
		}
	}
	for _, phase := range queueengine.ColdGatePhases {
		_, ok := gaugeValue(t, "inngest_statestore_queue_cold_gate_phase_total", map[string]string{
			"stage": phase.String(),
		})
		require.True(t, ok, "expected phase %s", phase)
	}
	budget, ok := gaugeValue(t, "inngest_statestore_queue_overlay_budget_bytes", nil)
	require.True(t, ok)
	require.Positive(t, budget, "expected positive total queue overlay budget across 2 mounted queue shards")

	unhealthy, ok := gaugeValue(t, "inngest_statestore_queue_unhealthy_shards", nil)
	require.True(t, ok)
	require.Zero(t, unhealthy)

	families := scrapeMetrics(t, stores[0].HTTPAddr())
	require.NotEmpty(t, families)

	// Stopping the store must zero queue gauges via shutdown flush.
	stores[0].CutDrain()
	require.NoError(t, stores[0].Stop(ctx))
	for _, gaugeName := range []string{
		"inngest_statestore_queue_claim_work_active",
		"inngest_statestore_queue_overlay_bytes",
		"inngest_statestore_queue_overlay_budget_bytes",
		"inngest_statestore_queue_apply_lag_lsn",
		"inngest_statestore_queue_persist_lag_lsn",
		"inngest_statestore_queue_checkpoint_lag_lsn",
		"inngest_statestore_queue_unhealthy_shards",
		"inngest_statestore_queue_finalize_reserved_bytes",
		"inngest_statestore_queue_finalize_pool_allocated_bytes",
		"inngest_statestore_queue_pending_finalize_jobs",
		"inngest_statestore_queue_cold_gate_phase_recent_max_us",
		"inngest_statestore_queue_index_delete_pending_keys",
		"inngest_statestore_queue_index_delete_pending_bytes",
		"inngest_statestore_queue_index_delete_epoch_lag",
		"inngest_statestore_queue_index_delete_since_tombstone_gc_ms",
	} {
		val, ok := gaugeValue(t, gaugeName, nil)
		require.True(t, ok, "expected zeroed gauge %s after stop", gaugeName)
		require.Zero(t, val, "gauge %s should be 0 after stop", gaugeName)
	}
}

func TestQueueV2ClusterFXConfigAndE2E(t *testing.T) {
	t.Run("validates QueuePartitionCount and all 9 Queue v2 config fields", func(t *testing.T) {
		base := func() Config {
			return Config{
				NodeID:              "qv2-cfg",
				BindAddr:            "127.0.0.1:0",
				RaftAddr:            "127.0.0.1:0",
				DataDir:             t.TempDir(),
				QueueShardCount:     2,
				QueuePartitionCount: 4,
				ReplicationFactor:   1,
				BootstrapExpect:     1,
				KeyTTL:              time.Hour,
				Tuning: TuningConfig{
					QueueV2:                     true,
					QueuePebblePoolDBs:          2,
					QueueDirectColdLeadMS:       60_000,
					QueueMaxSegmentsPerSST:      64,
					QueueMaxSSTDueSpanMS:        30_000,
					QueueColdLogSegmentBytes:    64 << 10,
					QueueColdLogSealIdleAge:     10 * time.Second,
					QueueReadPoolMaxBytes:       8 << 20,
					QueueReadPoolMaxTenantBytes: 2 << 20,
				},
			}
		}
		require.NoError(t, base().Validate())

		c := base()
		c.QueuePartitionCount = 1 // < QueueShardCount (2)
		require.ErrorContains(t, c.Validate(), "QueuePartitionCount")

		c = base()
		c.Tuning.QueueMaxSSTDueSpanMS = -1
		require.ErrorContains(t, c.Validate(), "QueueMaxSSTDueSpanMS")

		c = base()
		c.Tuning.QueueColdLogSegmentBytes = 123 // not page-aligned
		require.ErrorContains(t, c.Validate(), "QueueColdLogSegmentBytes")

		c = base()
		c.Tuning.QueueColdLogSealIdleAge = -time.Second
		require.ErrorContains(t, c.Validate(), "QueueColdLogSealIdleAge")

		c = base()
		c.Tuning.QueueReadPoolMaxTenantBytes = c.Tuning.QueueReadPoolMaxBytes + (4 << 10)
		require.ErrorContains(t, c.Validate(), "QueueReadPoolMaxTenantBytes")
	})

	t.Run("3NodeQueueV2ClusterE2EAndPrometheusMetrics", func(t *testing.T) {
		nodeIDs := []string{"qv2-1", "qv2-2", "qv2-3"}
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
			cfg := Config{
				NodeID:              id,
				AZ:                  azs[i],
				ShardKinds:          cluster.NewShardKindSet(cluster.ShardKindQueue),
				BindAddr:            rpcAddrs[i],
				AdvertiseAddr:       rpcAddrs[i],
				RaftAddr:            raftAddrs[i],
				HTTPAddr:            "127.0.0.1:0",
				DataDir:             t.TempDir(),
				Peers:               peers,
				QueueShardCount:     2,
				QueuePartitionCount: 4,
				ReplicationFactor:   3,
				BootstrapExpect:     3,
				KeyTTL:              24 * time.Hour,
				Security: SecurityConfig{
					LoopbackOnly: true,
				},
				Observability: ObservabilityConfig{
					Metrics:         MetricsPrometheus,
					MetricsInterval: time.Hour,
				},
				Admission: AdmissionConfig{
					DisableDiskAdmission: true,
				},
				Tuning: TuningConfig{
					QueueV2:                     true,
					QueueUseMemColdIndex:        true,
					QueueUseMemCold:             true,
					QueuePebblePoolDBs:          2,
					QueueDirectColdLeadMS:       60_000,
					QueueMaxSegmentsPerSST:      64,
					QueueMaxSSTDueSpanMS:        30_000,
					QueueColdLogSegmentBytes:    64 << 10,
					QueueColdLogSealIdleAge:     5 * time.Second,
					QueueReadPoolMaxBytes:       8 << 20,
					QueueReadPoolMaxTenantBytes: 2 << 20,
					ReportInterval:              50 * time.Millisecond,
					StepInterval:                100 * time.Millisecond,
					DrainTimeout:                5 * time.Second,
					TuneRaft:                    fastTestRaft,
				},
				Logger: logger.VoidLogger(),
			}
			s, err := New(cfg)
			require.NoError(t, err)
			stores[i] = s
		}

		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer stopCancel()
			for _, s := range stores {
				s.CutDrain()
				_ = s.Stop(stopCtx)
			}
		})

		for _, s := range stores {
			require.NoError(t, s.Start(ctx))
		}
		for _, s := range stores {
			require.NoError(t, s.WaitReady(ctx), "node %s not ready", s.NodeID())
		}

		clTr := stores[0].ClientTransport()
		defer func() { _ = clTr.Close() }()
		client, err := cluster.NewClient(cluster.ClientConfig{
			Transport: clTr,
			Seeds:     rpcAddrs,
		})
		require.NoError(t, err)

		tbl, err := client.RefreshTable(ctx)
		require.NoError(t, err)
		require.Len(t, tbl.QueueShardIDs, 2)
		require.Len(t, tbl.Partitions, 4, "QueuePartitionCount=4 must initialize 4 logical Queue partitions")

		var scope1, acct1, grp1 [16]byte
		scope1[15] = 0x11
		acct1[15] = 0x22
		grp1[15] = 0x33
		ptr := stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L1: acct1, L4: scope1},
			BucketVer: 1,
			BucketID:  1,
		}
		nowMS := time.Now().UnixMilli()
		enq, err := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cfx-qv2-hot-1"),
			GroupID: grp1,
			AtMS:    nowMS - 10,
			Payload: []byte("cfx-qv2-payload"),
		})
		require.NoError(t, err)

		cb, err := client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    4,
			LeaseTTLMS:  10_000,
			Provisional: true,
			ClientID:    "cfx-qv2-worker",
		})
		require.NoError(t, err)
		require.Len(t, cb.Items, 1)
		require.Equal(t, enq.ItemIDHash, cb.Items[0].ItemIDHash)

		_, err = client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: cb.Items[0].ItemIDHash,
			LeaseToken: cb.Items[0].LeaseToken,
			LeaseTTLMS: 10_000,
			ClientID:   "cfx-qv2-worker",
		})
		require.NoError(t, err)
		require.NoError(t, client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: cb.Items[0].ItemIDHash,
			LeaseToken: cb.Items[0].LeaseToken,
			ClientID:   "cfx-qv2-worker",
		}))

		// a v2 node has no legacy queue table.  a flush must not write 0 to the
		// metrics that only the legacy table can fill.
		legacyOnly := []string{
			"statestore_queue_tracked_runs",
			"statestore_queue_index_delete_pending_keys",
			"statestore_queue_finalize_reserved_bytes",
		}
		for _, name := range legacyOnly {
			metrics.RecordGaugeMetric(ctx, 777, metrics.GaugeOpt{
				PkgName:    metricsPkgName,
				MetricName: name,
			})
		}

		// Flush metrics and verify Queue v2 Prometheus families are exported.
		stores[0].FlushMetrics(ctx)
		for _, name := range legacyOnly {
			val, ok := gaugeValue(t, "inngest_"+name, nil)
			require.True(t, ok, "missing %s", name)
			require.EqualValues(t, 777, val, "a v2 node wrote %s", name)
		}
		for _, gaugeName := range []string{
			"inngest_statestore_queue_v2_arena_live_bytes",
			"inngest_statestore_queue_v2_arena_granted_bytes",
			"inngest_statestore_queue_v2_arena_headroom_bytes",
			"inngest_statestore_queue_coldlog_disk_bytes",
			"inngest_statestore_queue_coldlog_live_bytes",
			"inngest_statestore_queue_coldlog_garbage_bytes",
			"inngest_statestore_queue_coldlog_halted",
			"inngest_statestore_queue_read_pool_in_use_bytes",
			"inngest_statestore_queue_pending_delta_entries",
			"inngest_statestore_queue_cold_segment_missing_total",
			"inngest_statestore_queue_cold_count_mismatches_total",
			"inngest_statestore_queue_ready_hub_overflowed",
			"inngest_statestore_queue_ready_hub_rotate_probes_total",
		} {
			_, ok := gaugeValue(t, gaugeName, nil)
			require.True(t, ok, "expected Queue v2 metric %s", gaugeName)
		}
		for _, source := range []string{"claim", "relocation", "transfer"} {
			for _, metric := range []string{"inngest_statestore_queue_cold_preads_total", "inngest_statestore_queue_cold_pread_bytes_total"} {
				_, ok := gaugeValue(t, metric, map[string]string{"source": source})
				require.True(t, ok, "missing %s for %s", metric, source)
			}
		}
		_, okActive := gaugeValue(t, "inngest_statestore_queue_coldlog_segments", map[string]string{"state": "active"})
		require.True(t, okActive, "expected active coldlog segment gauge")
		_, okSealed := gaugeValue(t, "inngest_statestore_queue_coldlog_segments", map[string]string{"state": "sealed"})
		require.True(t, okSealed, "expected sealed coldlog segment gauge")
	})
}

func TestQueueV2MetricsPartitionMoveOutNoDeltaSpike(t *testing.T) {
	ensureTestMeterProvider()

	rpcAddr := reserveTCPAddr(t)
	raftAddr := reserveTCPAddr(t)
	cfg := Config{
		NodeID:              "qv2-moveout-1",
		AZ:                  "az-a",
		ShardKinds:          cluster.NewShardKindSet(cluster.ShardKindQueue),
		BindAddr:            rpcAddr,
		AdvertiseAddr:       rpcAddr,
		RaftAddr:            raftAddr,
		HTTPAddr:            "127.0.0.1:0",
		DataDir:             t.TempDir(),
		QueueShardCount:     1,
		QueuePartitionCount: 2,
		ReplicationFactor:   1,
		BootstrapExpect:     1,
		KeyTTL:              24 * time.Hour,
		Security: SecurityConfig{
			LoopbackOnly: true,
		},
		Observability: ObservabilityConfig{
			Metrics:         MetricsPrometheus,
			MetricsInterval: time.Hour,
		},
		Admission: AdmissionConfig{
			DisableDiskAdmission: true,
		},
		Tuning: TuningConfig{
			QueueV2:                     true,
			QueueUseMemColdIndex:        true,
			QueueUseMemCold:             true,
			QueuePebblePoolDBs:          1,
			QueueDirectColdLeadMS:       60_000,
			QueueMaxSegmentsPerSST:      64,
			QueueMaxSSTDueSpanMS:        30_000,
			QueueColdLogSegmentBytes:    64 << 10,
			QueueColdLogSealIdleAge:     5 * time.Second,
			QueueReadPoolMaxBytes:       8 << 20,
			QueueReadPoolMaxTenantBytes: 2 << 20,
			ReportInterval:              50 * time.Millisecond,
			StepInterval:                100 * time.Millisecond,
			DrainTimeout:                5 * time.Second,
			TuneRaft:                    fastTestRaft,
		},
		Logger: logger.VoidLogger(),
	}

	s, err := New(cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()
		s.CutDrain()
		_ = s.Stop(stopCtx)
	})

	require.NoError(t, s.Start(ctx))
	require.NoError(t, s.WaitReady(ctx))

	tbl := s.Coordinator().Table()
	require.NotNil(t, tbl)
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]

	qg := s.Node().QueueGroup(sid)
	require.NotNil(t, qg)
	partIDs := qg.PrimaryPartitionIDs()
	require.Len(t, partIDs, 2, "expected 2 active partitions mounted in QueueGroup")
	partA, partB := partIDs[0], partIDs[1]
	epochA, okA := qg.PartitionEpoch(partA)
	require.True(t, okA)
	epochB, okB := qg.PartitionEpoch(partB)
	require.True(t, okB)

	// Accumulate non-zero SSTIngestsTotal on both partitions (2 ingests on partA, 3 on partB).
	nowMS := time.Now().UnixMilli()
	enqueueColdAndIngest := func(pid partition.PartitionID, ep partition.OwnershipEpoch, tag string, count int) {
		var l1, l4, grp [16]byte
		copy(l1[:], tag)
		copy(l4[:], tag)
		copy(grp[:], tag)
		ptr := stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L1: l1, L4: l4},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   uint64(pid),
		}
		for i := range count {
			_, eerr := qg.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(tag + "-" + string(rune('a'+i))),
				GroupID: grp,
				AtMS:    nowMS + 120_000 + int64(i*100),
				Payload: []byte("moveout-cold-payload"),
			})
			require.NoError(t, eerr)
			require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
			_, ferr := qg.FlushColdPendingSST(ctx)
			require.NoError(t, ferr)
		}
	}
	enqueueColdAndIngest(partA, epochA, "partA", 2)
	enqueueColdAndIngest(partB, epochB, "partB", 3)

	snapBefore := qg.V2PartitionCountersSnapshot()
	require.Len(t, snapBefore, 2)
	require.GreaterOrEqual(t, snapBefore[partA].SSTIngestsTotal, uint64(2))
	require.GreaterOrEqual(t, snapBefore[partB].SSTIngestsTotal, uint64(3))

	// Baseline flush establishes per-partition counter baselines.
	s.FlushMetrics(ctx)
	ingestsAfterBaseline, ok := gaugeValue(t, "inngest_statestore_queue_sst_ingests_total", nil)
	require.True(t, ok)
	recycledAfterBaseline, ok := gaugeValue(t, "inngest_statestore_queue_coldlog_recycled_total", nil)
	require.True(t, ok)

	// Move out (freeze + reclaim) partA from the QueueGroup so the group-wide
	// sum drops while partB survives with its lifetime SSTIngestsTotal >= 3.
	_, err = qg.FreezePartition(ctx, cluster.PartFreezeReq{
		GroupID:       sid,
		PartitionID:   partA,
		ExpectedEpoch: epochA,
	})
	require.NoError(t, err)
	_, err = qg.ReclaimPartition(ctx, cluster.PartReclaimReq{
		GroupID:            sid,
		PartitionID:        partA,
		ReclaimBelowEpoch:  epochA + 1,
		ExpectedLocalEpoch: epochA,
	})
	require.NoError(t, err)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	snapAfterMove := qg.V2PartitionCountersSnapshot()
	require.Len(t, snapAfterMove, 1)
	require.Contains(t, snapAfterMove, partB)
	require.NotContains(t, snapAfterMove, partA)

	// Flush metrics again: delta MUST be 0 (not a spike equal to partB's lifetime count).
	s.FlushMetrics(ctx)
	ingestsAfterMoveOut, ok := gaugeValue(t, "inngest_statestore_queue_sst_ingests_total", nil)
	require.True(t, ok)
	require.Equal(t, ingestsAfterBaseline, ingestsAfterMoveOut,
		"partition move-out must emit 0 delta, not a false reset spike")
	recycledAfterMoveOut, ok := gaugeValue(t, "inngest_statestore_queue_coldlog_recycled_total", nil)
	require.True(t, ok)
	require.Equal(t, recycledAfterBaseline, recycledAfterMoveOut)

	// Subsequent activity on surviving partB must still emit exact positive deltas.
	enqueueColdAndIngest(partB, epochB, "partB-post", 1)
	s.FlushMetrics(ctx)
	ingestsAfterPost, ok := gaugeValue(t, "inngest_statestore_queue_sst_ingests_total", nil)
	require.True(t, ok)
	require.Equal(t, ingestsAfterMoveOut+1, ingestsAfterPost,
		"surviving partition must continue emitting exact +1 deltas after sibling move-out")
}
