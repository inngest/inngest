package cluster_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

type benchTCPCluster struct {
	b          *testing.B
	coord      *cluster.MemCoordinator
	nodes      map[string]*cluster.Node
	nodeOrder  []string
	transports map[string]*tcp.Transport
	clientTr   *tcp.Transport
	client     *cluster.Client
	cancel     context.CancelFunc
}

func newBench2NodeTCPCluster(b *testing.B) *benchTCPCluster {
	b.Helper()

	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)

	nodeIDs := []string{"bench-n1", "bench-n2"}
	azs := []string{"az-a", "az-b"}

	transports := make(map[string]*tcp.Transport, len(nodeIDs))
	addrs := make(map[string]string, len(nodeIDs))
	nodes := make(map[string]*cluster.Node, len(nodeIDs))

	var handlerMu sync.RWMutex
	handlers := make(map[string]cluster.Handler, len(nodeIDs))

	for _, id := range nodeIDs {
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 4,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		if err != nil {
			b.Fatalf("tcp listen %s: %v", id, err)
		}
		transports[id] = tr
		addrs[id] = addr
	}

	initNodes := make([]cluster.NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         initNodes,
		RF:            2,
		NumRunShards:  16,
		NumIdemShards: 4,
	}); err != nil {
		cancel()
		b.Fatalf("CmdInit: %v", err)
	}

	for i, id := range nodeIDs {
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:         id,
			Addr:           addrs[id],
			AZ:             azs[i],
			BootID:         id + "-boot-1",
			DataDir:        b.TempDir(),
			Clock:          clk,
			Coordinator:    coord,
			Transport:      transports[id],
			ReportInterval: 200 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(32 << 20),
				engine.WithMaxOverflowBytes(64 << 20),
				engine.WithMaxRuns(16384),
			},

			KeyTTL:   24 * time.Hour,
			ClaimTTL: 24 * time.Hour,
		})
		if err != nil {
			cancel()
			b.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			b.Fatalf("Start %s: %v", id, err)
		}
	}

	// Wait until all 16 run shards and 4 idem shards are open and replicated.
	deadline := time.Now().Add(10 * time.Second)
	for {
		ready := true
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				ready = false
				break
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				ready = false
				break
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sr.ShardID) == nil {
					ready = false
					break
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					ready = false
					break
				}
			}
			if !ready {
				break
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			b.Fatalf("timed out waiting for 2-node TCP benchmark cluster shards to open")
		}
		time.Sleep(5 * time.Millisecond)
	}

	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 4,
		BulkStreamsPerNode:    2,
	})
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    clientTr,
		Seeds:        []string{addrs["bench-n1"], addrs["bench-n2"]},
		Clock:        clk,
		MaxRetries:   5,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		cancel()
		b.Fatalf("NewClient: %v", err)
	}
	if _, err := client.RefreshTable(ctx); err != nil {
		cancel()
		b.Fatalf("RefreshTable: %v", err)
	}

	bc := &benchTCPCluster{
		b:          b,
		coord:      coord,
		nodes:      nodes,
		nodeOrder:  nodeIDs,
		transports: transports,
		clientTr:   clientTr,
		client:     client,
		cancel:     cancel,
	}
	return bc
}

func (bc *benchTCPCluster) close() {
	bc.cancel()
	_ = bc.clientTr.Close()
	for _, id := range bc.nodeOrder {
		_ = bc.nodes[id].Close()
	}
	for _, id := range bc.nodeOrder {
		_ = bc.transports[id].Close()
	}
	_ = bc.coord.Close()
}

var (
	benchFnID   = uuid.NewSHA1(uuid.NameSpaceOID, []byte("fn-bench"))
	benchAppID  = uuid.NewSHA1(uuid.NameSpaceOID, []byte("app-bench"))
	benchEnvID  = uuid.NewSHA1(uuid.NameSpaceOID, []byte("env-bench"))
	benchAcctID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("acct-bench"))
)

func benchRunID(tsMS uint64, seq uint64) statev2.ID {
	var id ulid.ULID
	_ = id.SetTime(tsMS)
	binary.BigEndian.PutUint64(id[6:14], seq)
	id[14] = byte(seq >> 8)
	id[15] = byte(seq)
	return statev2.ID{
		RunID:      id,
		FunctionID: benchFnID,
		Tenant: statev2.Tenant{
			AppID:     benchAppID,
			EnvID:     benchEnvID,
			AccountID: benchAcctID,
		},
	}
}

func benchCreateState(id statev2.ID) statev2.CreateState {
	cfg := statev2.Config{
		FunctionVersion: 1,
		RequestVersion:  2,
		StartedAt:       time.UnixMilli(int64(id.RunID.Time())).UTC(),
	}
	statev2.InitConfig(&cfg)
	return statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{
			json.RawMessage(`{"name":"bench/event","data":{"n":1}}`),
		},
	}
}

func reportBenchMetrics(b *testing.B, samplesNS []int64, totalOps int64, elapsed time.Duration) {
	b.Helper()
	if len(samplesNS) == 0 || elapsed <= 0 {
		return
	}
	slices.Sort(samplesNS)
	pct := func(p float64) float64 {
		idx := int(float64(len(samplesNS)-1) * p)
		if idx < 0 {
			idx = 0
		}
		if idx >= len(samplesNS) {
			idx = len(samplesNS) - 1
		}
		return float64(samplesNS[idx]) / 1000.0
	}
	b.ReportMetric(float64(totalOps)/elapsed.Seconds(), "ops/s")
	b.ReportMetric(pct(0.50), "p50_us")
	b.ReportMetric(pct(0.99), "p99_us")
	b.ReportMetric(pct(0.999), "p999_us")
}

// BenchmarkCluster2NodeTCPHotRead measures parallel hot LoadMetadata and
// LoadExecutionState throughput and latency over a real 2-node loopback TCP
// cluster (RF=2, 16 run shards, 4 idem shards).
func BenchmarkCluster2NodeTCPHotRead(b *testing.B) {
	bc := newBench2NodeTCPCluster(b)
	defer bc.close()
	ctx := context.Background()

	const numSeeded = 256
	ids := make([]statev2.ID, numSeeded)
	nowMS := uint64(time.Now().UnixMilli())
	stepPayload := []byte(`{"status":"ok","value":12345}`)
	for i := range numSeeded {
		id := benchRunID(nowMS, uint64(i+1))
		if _, err := extCreate(ctx, bc.client, benchCreateState(id)); err != nil {
			b.Fatalf("seed Create %d: %v", i, err)
		}
		if _, err := extSvc(bc.client).SaveStep(ctx, id, "s1", stepPayload); err != nil {
			b.Fatalf("seed SaveStep %d: %v", i, err)
		}
		ids[i] = id
	}

	b.Run("LoadMetadata", func(b *testing.B) {
		var (
			mu      sync.Mutex
			samples = make([]int64, 0, b.N)
			counter atomic.Uint64
		)
		b.ResetTimer()
		startAll := time.Now()
		b.RunParallel(func(pb *testing.PB) {
			local := make([]int64, 0, 1024)
			for pb.Next() {
				idx := counter.Add(1) % numSeeded
				t0 := time.Now()
				if _, err := extSvc(bc.client).LoadMetadata(ctx, ids[idx]); err != nil {
					b.Errorf("LoadMetadata: %v", err)
					return
				}
				local = append(local, time.Since(t0).Nanoseconds())
			}
			mu.Lock()
			samples = append(samples, local...)
			mu.Unlock()
		})
		elapsed := time.Since(startAll)
		b.StopTimer()
		reportBenchMetrics(b, samples, int64(len(samples)), elapsed)
	})

	b.Run("LoadExecutionState", func(b *testing.B) {
		var (
			mu      sync.Mutex
			samples = make([]int64, 0, b.N)
			counter atomic.Uint64
		)
		const mask = cluster.MaskMetadata | cluster.MaskSteps | cluster.MaskStack | cluster.MaskPending
		b.ResetTimer()
		startAll := time.Now()
		b.RunParallel(func(pb *testing.PB) {
			local := make([]int64, 0, 1024)
			for pb.Next() {
				idx := counter.Add(1) % numSeeded
				t0 := time.Now()
				if _, err := extSvc(bc.client).LoadExecutionState(ctx, ids[idx], mask); err != nil {
					b.Errorf("LoadExecutionState: %v", err)
					return
				}
				local = append(local, time.Since(t0).Nanoseconds())
			}
			mu.Lock()
			samples = append(samples, local...)
			mu.Unlock()
		})
		elapsed := time.Since(startAll)
		b.StopTimer()
		reportBenchMetrics(b, samples, int64(len(samples)), elapsed)
	})
}

// BenchmarkCluster2NodeTCPHotWrite measures parallel Create + SaveStep + Delete
// lifecycles under RF=2 (all in-sync members ack) over loopback TCP.
func BenchmarkCluster2NodeTCPHotWrite(b *testing.B) {
	bc := newBench2NodeTCPCluster(b)
	defer func() {
		b.StopTimer()
		bc.close()
	}()
	ctx := context.Background()
	stepPayload := []byte(`{"result":"ok","payload":"hot-write-step"}`)

	var (
		mu      sync.Mutex
		samples = make([]int64, 0, b.N*3)
		seq     atomic.Uint64
	)

	b.ResetTimer()
	startAll := time.Now()
	b.RunParallel(func(pb *testing.PB) {
		local := make([]int64, 0, 1024)
		for pb.Next() {
			s := seq.Add(1)
			id := benchRunID(uint64(time.Now().UnixMilli()), s)

			t0 := time.Now()
			if _, err := extCreate(ctx, bc.client, benchCreateState(id)); err != nil {
				b.Errorf("Create: %v", err)
				return
			}
			local = append(local, time.Since(t0).Nanoseconds())

			t1 := time.Now()
			if _, err := extSvc(bc.client).SaveStep(ctx, id, "s1", stepPayload); err != nil {
				b.Errorf("SaveStep: %v", err)
				return
			}
			local = append(local, time.Since(t1).Nanoseconds())

			t2 := time.Now()
			if err := extSvc(bc.client).Delete(ctx, id); err != nil {
				b.Errorf("Delete: %v", err)
				return
			}
			local = append(local, time.Since(t2).Nanoseconds())
		}
		mu.Lock()
		samples = append(samples, local...)
		mu.Unlock()
	})
	elapsed := time.Since(startAll)
	b.StopTimer()
	reportBenchMetrics(b, samples, int64(len(samples)), elapsed)
}

// BenchmarkCluster2NodeTCPMixedWorkload measures an 80% read (LoadMetadata /
// LoadExecutionState) and 20% write (SaveStep) workload under RF=2 (all in-sync
// members ack) with T_wal=2ms over loopback TCP.
func BenchmarkCluster2NodeTCPMixedWorkload(b *testing.B) {
	bc := newBench2NodeTCPCluster(b)
	defer func() {
		b.StopTimer()
		bc.close()
	}()
	ctx := context.Background()

	const numSeeded = 512
	ids := make([]statev2.ID, numSeeded)
	nowMS := uint64(time.Now().UnixMilli())
	for i := range numSeeded {
		id := benchRunID(nowMS, uint64(i+1))
		if _, err := extCreate(ctx, bc.client, benchCreateState(id)); err != nil {
			b.Fatalf("seed Create %d: %v", i, err)
		}
		if _, err := extSvc(bc.client).SaveStep(ctx, id, "seed", []byte(`{"seed":true}`)); err != nil {
			b.Fatalf("seed SaveStep %d: %v", i, err)
		}
		ids[i] = id
	}

	const readMask = cluster.MaskMetadata | cluster.MaskSteps | cluster.MaskStack
	stepData := []byte(`{"mixed":"step","ok":true}`)

	var (
		mu      sync.Mutex
		samples = make([]int64, 0, b.N)
		opSeq   atomic.Uint64
	)

	b.ResetTimer()
	startAll := time.Now()
	b.RunParallel(func(pb *testing.PB) {
		local := make([]int64, 0, 1024)
		for pb.Next() {
			n := opSeq.Add(1)
			id := ids[n%numSeeded]
			t0 := time.Now()
			switch n % 10 {
			case 0, 5: // 20% SaveStep writes
				if _, err := extSvc(bc.client).SaveStep(ctx, id, fmt.Sprintf("m-%d", n), stepData); err != nil {
					b.Errorf("SaveStep: %v", err)
					return
				}
			case 1, 2, 3, 4: // 40% LoadMetadata reads
				if _, err := extSvc(bc.client).LoadMetadata(ctx, id); err != nil {
					b.Errorf("LoadMetadata: %v", err)
					return
				}
			default: // 40% LoadExecutionState reads
				if _, err := extSvc(bc.client).LoadExecutionState(ctx, id, readMask); err != nil {
					b.Errorf("LoadExecutionState: %v", err)
					return
				}
			}
			local = append(local, time.Since(t0).Nanoseconds())
		}
		mu.Lock()
		samples = append(samples, local...)
		mu.Unlock()
	})
	elapsed := time.Since(startAll)
	b.StopTimer()
	reportBenchMetrics(b, samples, int64(len(samples)), elapsed)
}

func benchCreateStateWithEvent(id statev2.ID, eventPayload json.RawMessage) statev2.CreateState {
	cfg := statev2.Config{
		FunctionVersion: 1,
		RequestVersion:  2,
		StartedAt:       time.UnixMilli(int64(id.RunID.Time())).UTC(),
	}
	statev2.InitConfig(&cfg)
	return statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{eventPayload},
	}
}

// BenchmarkCluster2NodeTCPQueueMix mirrors BenchmarkCluster2NodeTCPHotWrite with
// a 4-replicated-writes-per-job queue lifecycle (Enqueue ~1.2 KiB payload,
// ClaimWork ~192 B, ConfirmLease ~64 B, AckLease/Delete) over a real 2-node
// loopback TCP cluster (RF=2, OS WAL with T_wal=2ms) to measure the
// replicated commit ceiling, logical jobs/s, and p99 latency baseline.
func BenchmarkCluster2NodeTCPQueueMix(b *testing.B) {
	// ~1.2 KiB job payload (matching prod ~1,321 B/item proxy).
	enqueueEvent := json.RawMessage(fmt.Sprintf(`{"name":"queue/job","data":{"blob":%q}}`, strings.Repeat("a", 1120)))
	claimPayload := []byte(fmt.Sprintf(`{"lease":"claim","owner":"exec-1","pad":%q}`, strings.Repeat("c", 144)))
	confirmPayload := []byte(`{"lease":"confirm","provisional":false,"ok":true}`)

	runCase := func(b *testing.B, parallelism int, singleShard bool) {
		bc := newBench2NodeTCPCluster(b)
		defer func() {
			b.StopTimer()
			bc.close()
		}()
		ctx := context.Background()

		var targetShardID uint32
		if singleShard {
			tbl := bc.client.Table()
			for _, sr := range tbl.Shards {
				if sr.Kind == cluster.ShardKindRun {
					targetShardID = sr.ShardID
					break
				}
			}
		}

		var (
			mu      sync.Mutex
			samples = make([]int64, 0, b.N*4)
			seq     atomic.Uint64
		)

		nextID := func() statev2.ID {
			if !singleShard {
				s := seq.Add(1)
				return benchRunID(uint64(time.Now().UnixMilli()), s)
			}
			tbl := bc.client.Table()
			nowMS := uint64(time.Now().UnixMilli())
			for {
				s := seq.Add(1)
				id := benchRunID(nowMS, s)
				if sr, _, ok := tbl.RouteRun(id.RunID); ok && sr.ShardID == targetShardID {
					return id
				}
			}
		}

		if parallelism > 0 {
			b.SetParallelism(parallelism)
		}
		b.ResetTimer()
		startAll := time.Now()
		b.RunParallel(func(pb *testing.PB) {
			local := make([]int64, 0, 1024)
			for pb.Next() {
				id := nextID()

				// 1. Enqueue (~1.2 KiB payload)
				t0 := time.Now()
				if _, err := extCreate(ctx, bc.client, benchCreateStateWithEvent(id, enqueueEvent)); err != nil {
					b.Errorf("Create (Enqueue): %v", err)
					return
				}
				local = append(local, time.Since(t0).Nanoseconds())

				// 2. ClaimWork (~192 B lease record)
				t1 := time.Now()
				if _, err := extSvc(bc.client).SaveStep(ctx, id, "claim", claimPayload); err != nil {
					b.Errorf("SaveStep (Claim): %v", err)
					return
				}
				local = append(local, time.Since(t1).Nanoseconds())

				// 3. ConfirmLease (~64 B)
				t2 := time.Now()
				if _, err := extSvc(bc.client).SaveStep(ctx, id, "confirm", confirmPayload); err != nil {
					b.Errorf("SaveStep (Confirm): %v", err)
					return
				}
				local = append(local, time.Since(t2).Nanoseconds())

				// 4. AckLease (Delete)
				t3 := time.Now()
				if err := extSvc(bc.client).Delete(ctx, id); err != nil {
					b.Errorf("Delete (Ack): %v", err)
					return
				}
				local = append(local, time.Since(t3).Nanoseconds())
			}
			mu.Lock()
			samples = append(samples, local...)
			mu.Unlock()
		})
		elapsed := time.Since(startAll)
		b.StopTimer()
		reportBenchMetrics(b, samples, int64(len(samples)), elapsed)
		if elapsed > 0 && len(samples) > 0 {
			b.ReportMetric(float64(len(samples))/4.0/elapsed.Seconds(), "jobs/s")
		}
	}

	b.Run("16Shards_P16", func(b *testing.B) { runCase(b, 1, false) })
	b.Run("16Shards_P128", func(b *testing.B) { runCase(b, 8, false) })
	b.Run("1Shard_P128", func(b *testing.B) { runCase(b, 8, true) })
	b.Run("1Shard_P512", func(b *testing.B) { runCase(b, 32, true) })
}

// BenchmarkQueueFlushForSnapshotLockedCut measures the FlushForSnapshot
// locked-cut cost on real OS disk + WAL under continuous concurrent queue load:
//   - ClusterMode_PersistCommit: AutoPersist=false, measuring wal.PersistCommittedLSN
//     (the wal.ckpt fsync under the WAL-wide ckptMu).  FlushForSnapshot keeps
//     coldGateMu and cmu locked across that fsync if continuous writes prevent
//     the yield loop from converging.  this case also measures
//     observing how often the unlocked FlushAndCheckpoint yield loop gives up.
//   - AutoPersist_Checkpoint: AutoPersist=true, measuring full FlushAndCheckpoint
//     (0x13 SyncIO checkpoint) latency and foreground latency under continuous load.
func BenchmarkQueueFlushForSnapshotLockedCut(b *testing.B) {
	run := func(b *testing.B, autoPersist bool) {
		ctx := context.Background()
		dir := b.TempDir()
		clk := sys.NewRealClock()

		walFS, err := sys.NewOSFileStore(filepath.Join(dir, "wal"))
		if err != nil {
			b.Fatalf("NewOSFileStore(wal): %v", err)
		}
		w, err := wal.Open(walFS, wal.WithPerShardLSN(true), wal.WithClock(clk), wal.WithLZ4(true))
		if err != nil {
			b.Fatalf("wal.Open: %v", err)
		}
		defer func() { _ = w.Close() }()

		walCoord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = walCoord.Close() }()

		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:    filepath.Join(dir, "pebble"),
			FS:     vfs.Default,
			NumDBs: 1,
			Class:  pebblepool.ClassQueue,
		})
		if err != nil {
			b.Fatalf("pebblepool.Open: %v", err)
		}
		defer func() { _ = pool.Close() }()

		coldLogDir := filepath.Join(dir, "coldlog")
		const shardID uint32 = 1
		const partID partition.PartitionID = 1
		const epoch partition.OwnershipEpoch = 1
		sh, err := cluster.OpenQueueGroup(cluster.QueueGroupConfig{
			GroupID:          shardID,
			Clock:            clk,
			WAL:              w,
			WALCoord:         walCoord,
			PebbleDB:         pool.DBForGroup(shardID),
			PebbleFS:         vfs.Default,
			SnapshotDir:      filepath.Join(dir, "pebble-snap"),
			ColdLogFSFactory: func(pid partition.PartitionID) (sys.FileStore, error) {
				return sys.NewOSFileStore(filepath.Join(coldLogDir, fmt.Sprintf("part-%d", pid)))
			},
			DeferEngineApply: false,
			CommitTracking:   !autoPersist,
		})
		if err != nil {
			b.Fatalf("OpenQueueGroup: %v", err)
		}
		defer func() { _ = sh.Close() }()
		if err := sh.SyncPartitionsFromTable(&cluster.Table{
			Version: 1,
			Shards: map[uint32]cluster.ShardRow{
				shardID: {ShardID: shardID, Kind: cluster.ShardKindQueue},
			},
			QueueShardIDs: []uint32{shardID},
			Partitions: map[partition.PartitionID]cluster.PartitionRow{
				partID: {
					PartitionID:    partID,
					Kind:           cluster.ShardKindQueue,
					OwnerGroupID:   shardID,
					OwnershipEpoch: epoch,
					OwnerActivated: true,
				},
			},
		}); err != nil {
			b.Fatalf("SyncPartitionsFromTable: %v", err)
		}
		sh.Unfence(1)

		payload := []byte(strings.Repeat("q", 1200))
		stopCh := make(chan struct{})
		var (
			fgMu      sync.Mutex
			fgSamples []int64
			wg        sync.WaitGroup
			errOnce   sync.Once
			workerErr error
		)

		// 4 continuous foreground writers generating sustained WAL + QueueGroup traffic.
		for workerIdx := range 4 {
			wIdx := workerIdx
			var ptr stqueue.PointerKey
			ptr.Scope.L1[0] = 1
			ptr.Scope.L4[0] = byte(wIdx + 1)
			ptr.BucketID = uint64(wIdx + 1)
			ptr.KeyHash = uint64(wIdx + 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				local := make([]int64, 0, 2048)
				for seq := uint64(1); ; seq++ {
					select {
					case <-stopCh:
						fgMu.Lock()
						fgSamples = append(fgSamples, local...)
						fgMu.Unlock()
						return
					default:
					}
					var gid [16]byte
					binary.BigEndian.PutUint64(gid[8:], uint64(wIdx)*1_000_000+seq)
					t0 := time.Now()
					if _, err := sh.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
						Pointer: ptr,
						GroupID: gid,
						ItemID:  []byte(fmt.Sprintf("w%d-%d", wIdx, seq)),
						AtMS:    clk.NowMS(),
						Payload: payload,
					}); err != nil {
						errOnce.Do(func() { workerErr = err })
						return
					}
					local = append(local, time.Since(t0).Nanoseconds())

					if seq%4 == 0 {
						t1 := time.Now()
						cl, err := sh.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
							Pointer:    ptr,
							MaxItems:   4,
							LeaseTTLMS: 30_000,
						})
						if err != nil {
							errOnce.Do(func() { workerErr = err })
							return
						}
						local = append(local, time.Since(t1).Nanoseconds())
						for _, it := range cl.Items {
							t2 := time.Now()
							if err := sh.AckLease(ctx, partID, epoch, queueengine.AckLeaseReq{
								ItemKey: it.ItemKey,
								Token:   it.Token,
							}); err != nil {
								errOnce.Do(func() { workerErr = err })
								return
							}
							local = append(local, time.Since(t2).Nanoseconds())
						}
					}
				}
			}()
		}

		// Let continuous traffic warm up before timing persists + checkpoints.
		for sh.CommittedLSN() < 16 {
			time.Sleep(time.Millisecond)
		}

		persistSamples := make([]int64, 0, b.N)
		ckptSamples := make([]int64, 0, b.N)
		var ckptAdvanced int

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if !autoPersist {
				prev := sh.Watermarks().P
				for sh.CommittedLSN() <= prev {
					time.Sleep(time.Millisecond)
				}
				target := min(sh.CommittedLSN(), sh.DurableLSN())
				if target <= prev {
					target = prev + 1
				}
				t0 := time.Now()
				if err := w.PersistCommittedLSN(shardID, target); err != nil {
					b.Fatalf("PersistCommittedLSN(%d): %v", target, err)
				}
				sh.NotifyPersistedCommit()
				persistSamples = append(persistSamples, time.Since(t0).Nanoseconds())
			} else {
				prev := sh.LastCheckpointLSN()
				for sh.CommittedLSN() <= prev {
					time.Sleep(time.Millisecond)
				}
			}

			before := sh.LastCheckpointLSN()
			t1 := time.Now()
			if _, err := sh.Checkpoint(ctx); err != nil {
				b.Fatalf("Checkpoint: %v", err)
			}
			after := sh.LastCheckpointLSN()
			ckptSamples = append(ckptSamples, time.Since(t1).Nanoseconds())
			if after > before {
				ckptAdvanced++
			}
		}
		b.StopTimer()

		close(stopCh)
		wg.Wait()
		if workerErr != nil {
			b.Fatalf("foreground worker error: %v", workerErr)
		}

		reportPct := func(samples []int64, prefix string) {
			if len(samples) == 0 {
				return
			}
			slices.Sort(samples)
			pct := func(p float64) float64 {
				idx := int(float64(len(samples)-1) * p)
				return float64(samples[idx]) / 1000.0
			}
			b.ReportMetric(pct(0.50), prefix+"_p50_us")
			b.ReportMetric(pct(0.99), prefix+"_p99_us")
			b.ReportMetric(float64(samples[len(samples)-1])/1000.0, prefix+"_max_us")
		}
		reportPct(persistSamples, "persist")
		reportPct(ckptSamples, "ckpt")
		reportPct(fgSamples, "fg")
		if b.N > 0 {
			b.ReportMetric(100.0*float64(ckptAdvanced)/float64(b.N), "ckpt_wrote_pct")
		}
	}

	b.Run("ClusterMode_PersistCommit", func(b *testing.B) { run(b, false) })
	b.Run("AutoPersist_Checkpoint", func(b *testing.B) { run(b, true) })
}
