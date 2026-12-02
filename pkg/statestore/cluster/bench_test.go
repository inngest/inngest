package cluster_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sys"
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

func newBench2NodeTCPCluster(b *testing.B, walDelay time.Duration) *benchTCPCluster {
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
			WALDelay:       walDelay,
			CommitLevel:    cluster.CommitLevelTwo,
			ReportInterval: 200 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(32 << 20),
				engine.WithMaxOverflowBytes(64 << 20),
				engine.WithMaxRuns(16384),
				engine.WithAuxMaxEntries(16384),
			},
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
	bc := newBench2NodeTCPCluster(b, 2*time.Millisecond)
	defer bc.close()
	ctx := context.Background()

	const numSeeded = 256
	ids := make([]statev2.ID, numSeeded)
	nowMS := uint64(time.Now().UnixMilli())
	stepPayload := []byte(`{"status":"ok","value":12345}`)
	for i := range numSeeded {
		id := benchRunID(nowMS, uint64(i+1))
		if _, err := bc.client.Create(ctx, benchCreateState(id)); err != nil {
			b.Fatalf("seed Create %d: %v", i, err)
		}
		if _, err := bc.client.SaveStep(ctx, id, "s1", stepPayload); err != nil {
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
				if _, err := bc.client.LoadMetadata(ctx, ids[idx]); err != nil {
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
				if _, err := bc.client.LoadExecutionState(ctx, ids[idx], mask); err != nil {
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

// BenchmarkCluster2NodeTCPHotWriteCommitLevelTwo measures parallel
// Create + SaveStep + Delete lifecycles under RF=2 CommitLevelTwo over loopback
// TCP with both T_wal=2ms and T_wal=0.
func BenchmarkCluster2NodeTCPHotWriteCommitLevelTwo(b *testing.B) {
	runWriteBench := func(b *testing.B, walDelay time.Duration) {
		bc := newBench2NodeTCPCluster(b, walDelay)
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
				if _, err := bc.client.Create(ctx, benchCreateState(id)); err != nil {
					b.Errorf("Create: %v", err)
					return
				}
				local = append(local, time.Since(t0).Nanoseconds())

				t1 := time.Now()
				if _, err := bc.client.SaveStep(ctx, id, "s1", stepPayload); err != nil {
					b.Errorf("SaveStep: %v", err)
					return
				}
				local = append(local, time.Since(t1).Nanoseconds())

				t2 := time.Now()
				if err := bc.client.Delete(ctx, id); err != nil {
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

	b.Run("TWAL_2ms", func(b *testing.B) {
		runWriteBench(b, 2*time.Millisecond)
	})
	b.Run("TWAL_0", func(b *testing.B) {
		runWriteBench(b, 0)
	})
}

// BenchmarkCluster2NodeTCPMixedWorkload measures an 80% read (LoadMetadata /
// LoadExecutionState) and 20% write (SaveStep) workload under RF=2
// CommitLevelTwo with T_wal=2ms over loopback TCP.
func BenchmarkCluster2NodeTCPMixedWorkload(b *testing.B) {
	bc := newBench2NodeTCPCluster(b, 2*time.Millisecond)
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
		if _, err := bc.client.Create(ctx, benchCreateState(id)); err != nil {
			b.Fatalf("seed Create %d: %v", i, err)
		}
		if _, err := bc.client.SaveStep(ctx, id, "seed", []byte(`{"seed":true}`)); err != nil {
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
				if _, err := bc.client.SaveStep(ctx, id, fmt.Sprintf("m-%d", n), stepData); err != nil {
					b.Errorf("SaveStep: %v", err)
					return
				}
			case 1, 2, 3, 4: // 40% LoadMetadata reads
				if _, err := bc.client.LoadMetadata(ctx, id); err != nil {
					b.Errorf("LoadMetadata: %v", err)
					return
				}
			default: // 40% LoadExecutionState reads
				if _, err := bc.client.LoadExecutionState(ctx, id, readMask); err != nil {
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
