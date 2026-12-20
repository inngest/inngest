package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// open-Loop RF=3 TCP Replicated Load Harness
//
// Exercises Runs, Queue, KV, and Idempotency over a real 3-node RF=3 loopback
// TCP cluster with real OS WAL (group commit T_wal=2ms, LZ4).
//
// Open-loop contract: request k has a deterministic scheduled start time
// due_k = start + k/offeredRPS. Latency is measured from due_k (not from when
// the previous reply completed), avoiding coordinated omission.
// ============================================================================

type loadClusterConfig struct {
	numRunShards   int
	numIdemShards  int
	numKVShards    int
	numQueueShards int
	walDelay       time.Duration
}

type loadRF3Cluster struct {
	nodes     map[string]*Node
	nodeOrder []string
	client    *Client
}

func newLoadRF3Cluster(tb testing.TB, cfg loadClusterConfig) *loadRF3Cluster {
	tb.Helper()

	if cfg.walDelay == 0 {
		cfg.walDelay = 2 * time.Millisecond
	}

	stripes := 1
	if value := os.Getenv("STATESTORE_LOAD_WAL_STRIPES"); value != "" {
		k, err := strconv.Atoi(value)
		if err != nil || k < 1 || k > MaxWALStripes {
			tb.Fatalf("invalid STATESTORE_LOAD_WAL_STRIPES %q", value)
		}
		stripes = k
	}
	tb.Logf("wal_stripes=%d", stripes)

	clk := sys.NewRealClock()

	nodeIDs := []string{"load-n1", "load-n2", "load-n3"}
	azs := []string{"az-a", "az-b", "az-c"}

	transports := make(map[string]*tcp.Transport, len(nodeIDs))
	addrs := make(map[string]string, len(nodeIDs))
	nodes := make(map[string]*Node, len(nodeIDs))

	var handlerMu sync.RWMutex
	handlers := make(map[string]Handler, len(nodeIDs))

	for _, id := range nodeIDs {
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 8,
			BulkStreamsPerNode:    4,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		if err != nil {
			_ = tr.Close()
			tb.Fatalf("tcp listen %s: %v", id, err)
		}
		tb.Cleanup(func() { _ = tr.Close() })
		transports[id] = tr
		addrs[id] = addr
	}

	// Point LeaderAddr at a real listening node rather than the default
	// unroutable "mem-leader" string so TCP transport never logs spurious dial
	// warnings when clients or nodes refresh the table.
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   nodeIDs[0],
		LeaderAddr: addrs[nodeIDs[0]],
	})
	tb.Cleanup(func() { _ = coord.Close() })

	initNodes := make([]NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	tb.Cleanup(cancel)
	if _, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          initNodes,
		RF:             3,
		NumRunShards:   cfg.numRunShards,
		NumIdemShards:  cfg.numIdemShards,
		NumKVShards:    cfg.numKVShards,
		NumQueueShards: cfg.numQueueShards,
		LeaseTTLMS:     10_000,
	}); err != nil {
		tb.Fatalf("CmdInit RF=3: %v", err)
	}

	for i, id := range nodeIDs {
		node, err := NewNode(NodeConfig{
			NodeID:         id,
			Addr:           addrs[id],
			AZ:             azs[i],
			BootID:         id + "-boot-1",
			Voter:          true,
			RF:             3,
			DataDir:        tb.TempDir(),
			Clock:          clk,
			Coordinator:    coord,
			Transport:      transports[id],
			WALDelay:       cfg.walDelay,
			WALStripes:     stripes,
			LZ4WAL:         true,
			ReportInterval: 200 * time.Millisecond,
			KeyTTL:         24 * time.Hour,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(32 << 20),
				engine.WithMaxOverflowBytes(64 << 20),
				engine.WithMaxRuns(32768),
			},
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        16 << 20,
			KVMemTableBytes:             2 << 20,
			KVOverlayBytes:              32 << 20,
			QueueColdIndexMemTableBytes: 1 << 20,
		})
		if err != nil {
			tb.Fatalf("NewNode %s: %v", id, err)
		}
		tb.Cleanup(func() { _ = node.Close() })
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}

	var startWG sync.WaitGroup
	var startErr atomic.Pointer[error]
	for _, id := range nodeIDs {
		startWG.Add(1)
		go func(nodeID string) {
			defer startWG.Done()
			if err := nodes[nodeID].Start(ctx); err != nil {
				e := fmt.Errorf("Start %s: %w", nodeID, err)
				startErr.CompareAndSwap(nil, &e)
			}
		}(id)
	}
	startWG.Wait()
	if ep := startErr.Load(); ep != nil {
		tb.Fatalf("%v", *ep)
	}

	deadline := time.Now().Add(20 * time.Second)
	for {
		ready := true
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < len(nodeIDs) {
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
			tb.Fatalf("timed out waiting for RF=3 TCP load cluster shards to open")
		}
		time.Sleep(10 * time.Millisecond)
	}

	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 8,
		BulkStreamsPerNode:    4,
	})
	tb.Cleanup(func() { _ = clientTr.Close() })
	client, err := NewClient(ClientConfig{
		Transport:    clientTr,
		Seeds:        []string{addrs["load-n1"], addrs["load-n2"], addrs["load-n3"]},
		Clock:        clk,
		MaxRetries:   1,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		tb.Fatalf("NewClient: %v", err)
	}
	// Disable client retries completely so load rejections are never hidden
	// behind transparent retry loops (ClientConfig.withDefaults replaces <= 0
	// with defaultClientMaxRetries, so we zero maxRetries directly).
	client.maxRetries = 0
	tb.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTable(ctx); err != nil {
		tb.Fatalf("RefreshTable: %v", err)
	}

	return &loadRF3Cluster{
		nodes:     nodes,
		nodeOrder: nodeIDs,
		client:    client,
	}
}

// sampleShardLag inspects signed C - A (apply diff: positive when apply lags
// commit, negative when primary mutates ahead of commit) and C - P (persist
// lag) across all nodes for mounted shards of kind.
func (lc *loadRF3Cluster) sampleShardLag(kind ShardKind) (minApplyDiff, maxApplyDiff int64, maxPersistLag uint64) {
	var seen bool
	for _, id := range lc.nodeOrder {
		n := lc.nodes[id]
		w := n.walCoord.WAL()
		n.mu.RLock()
		for _, ms := range n.replicas {
			if ms.kind != kind || ms.store == nil {
				continue
			}
			c := ms.store.CommittedLSN()
			a := ms.store.AppliedLSN()
			diff := int64(c) - int64(a)
			if !seen {
				minApplyDiff = diff
				maxApplyDiff = diff
				seen = true
			} else {
				if diff < minApplyDiff {
					minApplyDiff = diff
				}
				if diff > maxApplyDiff {
					maxApplyDiff = diff
				}
			}
			if w != nil {
				p := w.PersistedCommittedLSN(ms.shardID)
				if c > p {
					if lag := c - p; lag > maxPersistLag {
						maxPersistLag = lag
					}
				}
			}
		}
		n.mu.RUnlock()
	}
	return minApplyDiff, maxApplyDiff, maxPersistLag
}

type opLatencySummary struct {
	Op         string
	Attempted  int64
	Succeeded  int64
	Rejected   int64
	Throughput float64
	// Samples is the number of latencies behind the percentiles.  a
	// percentile is -1 when Samples is too small to give it.
	Samples      int
	P50NS        int64
	P99NS        int64
	P999NS       int64
	MaxNS        int64
	RejectReason map[string]int64
}

// minPercentileSamples is the smallest sample count that has at least one
// latency above percentile p.  with fewer samples the p999 is only the
// maximum.
func minPercentileSamples(p float64) int {
	switch {
	case p >= 0.999:
		return 1000
	case p >= 0.99:
		return 100
	default:
		return 1
	}
}

// latencyPercentile returns the nearest-rank percentile of sorted, or -1 when
// sorted has fewer than minPercentileSamples(p) entries.
func latencyPercentile(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 || n < minPercentileSamples(p) {
		return -1
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	return sorted[max(0, min(idx, n-1))]
}

// nsToMS converts a latency to milliseconds.  -1 stays -1.
func nsToMS(ns int64) float64 {
	if ns < 0 {
		return -1
	}
	return float64(ns) / 1e6
}

// msCell formats a latency for the markdown table.
func msCell(ns int64) string {
	if ns < 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.2f", nsToMS(ns))
}

type lagSummary struct {
	Samples       int
	ApplyDiffMin  int64 // Signed minimum of (C - A); negative exposes A > C (apply before commit).
	ApplyLagP50   int64
	ApplyLagP99   int64
	ApplyLagMax   int64
	PersistLagP50 uint64
	PersistLagP99 uint64
	PersistLagMax uint64
}

type openLoopReport struct {
	Engine     string
	OfferedRPS float64
	Duration   time.Duration
	TotalOps   int64
	TotalRej   int64
	Achieved   float64
	Ops        []opLatencySummary
	Lag        lagSummary
}

func classifyLoadError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, kvstore.ErrOverlayFull) || errors.Is(err, stqueue.ErrOverlayFull):
		return "overlay_full"
	case errors.Is(err, stqueue.ErrArenaFull):
		return "arena_full"
	case errors.Is(err, engine.ErrFenced) || errors.Is(err, stqueue.ErrFenced) || errors.Is(err, ErrNotPrimary):
		return "fenced"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrPeerUnavailable):
		return "unavailable"
	case errors.Is(err, kvstore.ErrConflict):
		return "conflict"
	case errors.Is(err, statestore.ErrAlreadyExists):
		return "already_exists"
	default:
		msg := err.Error()
		switch {
		case strings.Contains(msg, "overlay full"):
			return "overlay_full"
		case strings.Contains(msg, "arena full"):
			return "arena_full"
		case strings.Contains(msg, "fenced"):
			return "fenced"
		default:
			return "other"
		}
	}
}

type openLoopJob struct {
	seq uint64
	due time.Time
}

type openLoopSpec struct {
	engineName  string
	shardKind   ShardKind
	offeredRPS  float64
	duration    time.Duration
	workers     int
	maxInFlight int
	opTimeout   time.Duration
	execOp      func(ctx context.Context, seq uint64, due time.Time, recordSub func(op string, latNS int64, err error))
}

func runOpenLoopWorkload(lc *loadRF3Cluster, spec openLoopSpec) openLoopReport {
	if spec.workers <= 0 {
		spec.workers = min(2048, max(64, int(spec.offeredRPS*0.25)+64))
	}
	if spec.maxInFlight <= 0 {
		spec.maxInFlight = max(spec.workers*2, int(spec.offeredRPS*0.5))
	}
	if spec.opTimeout <= 0 {
		spec.opTimeout = 2 * time.Second
	}

	jobs := make(chan openLoopJob, spec.maxInFlight)
	var (
		recMu       sync.Mutex
		latByOp     = make(map[string][]int64)
		attemptByOp = make(map[string]int64)
		okByOp      = make(map[string]int64)
		rejByOp     = make(map[string]int64)
		rejByReason = make(map[string]map[string]int64)
		clientDrops atomic.Int64
	)

	recordResult := func(op string, latNS int64, err error) {
		recMu.Lock()
		attemptByOp[op]++
		if err == nil {
			okByOp[op]++
			latByOp[op] = append(latByOp[op], latNS)
		} else {
			rejByOp[op]++
			reason := classifyLoadError(err)
			if rejByReason[op] == nil {
				rejByReason[op] = make(map[string]int64)
			}
			rejByReason[op][reason]++
		}
		recMu.Unlock()
	}

	// Start periodic apply/persist lag sampler.
	stopLag := make(chan struct{})
	var (
		lagWG           sync.WaitGroup
		applyMinSamples []int64
		applyMaxSamples []int64
		persistSamples  []uint64
	)
	lagWG.Add(1)
	go func() {
		defer lagWG.Done()
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopLag:
				return
			case <-ticker.C:
				minD, maxD, pl := lc.sampleShardLag(spec.shardKind)
				applyMinSamples = append(applyMinSamples, minD)
				applyMaxSamples = append(applyMaxSamples, maxD)
				persistSamples = append(persistSamples, pl)
			}
		}
	}()

	// Start scaled worker pool consuming scheduled requests without delaying dispatcher.
	var workerWG sync.WaitGroup
	for range spec.workers {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			for job := range jobs {
				opCtx, cancel := context.WithDeadline(context.Background(), job.due.Add(spec.opTimeout))
				spec.execOp(opCtx, job.seq, job.due, recordResult)
				cancel()
			}
		}()
	}

	start := time.Now()
	end := start.Add(spec.duration)
	intervalNS := float64(time.Second) / spec.offeredRPS
	var seq uint64
	for {
		jobSeq := seq
		due := start.Add(time.Duration(float64(jobSeq) * intervalNS))
		if !due.Before(end) {
			break
		}
		if wait := time.Until(due); wait > 0 {
			if wait > 200*time.Microsecond {
				time.Sleep(wait - 100*time.Microsecond)
			}
			for time.Now().Before(due) {
				runtime.Gosched()
			}
		}
		seq++
		select {
		case jobs <- openLoopJob{seq: jobSeq, due: due}:
		default:
			clientDrops.Add(1)
		}
	}
	// Compute throughput over the steady-state dispatch window (at least
	// spec.duration so breaking before the final sub-interval doesn't inflate
	// achieved RPS above offered RPS) rather than including the post-close
	// worker drain tail.
	dispatchElapsed := max(time.Since(start), spec.duration)
	close(jobs)
	workerWG.Wait()

	close(stopLag)
	lagWG.Wait()

	// Final lag sample.
	minD, maxD, pl := lc.sampleShardLag(spec.shardKind)
	applyMinSamples = append(applyMinSamples, minD)
	applyMaxSamples = append(applyMaxSamples, maxD)
	persistSamples = append(persistSamples, pl)

	if drops := clientDrops.Load(); drops > 0 {
		recMu.Lock()
		const dropOp = "dispatcher"
		attemptByOp[dropOp] += drops
		rejByOp[dropOp] += drops
		if rejByReason[dropOp] == nil {
			rejByReason[dropOp] = make(map[string]int64)
		}
		rejByReason[dropOp]["client_max_inflight"] += drops
		recMu.Unlock()
	}

	windowSec := dispatchElapsed.Seconds()
	if windowSec <= 0 {
		windowSec = 1e-9
	}

	opNames := make([]string, 0, len(attemptByOp))
	for k := range attemptByOp {
		opNames = append(opNames, k)
	}
	slices.Sort(opNames)

	var (
		totalOK  int64
		totalRej int64
		ops      = make([]opLatencySummary, 0, len(opNames))
	)
	for _, name := range opNames {
		lats := latByOp[name]
		slices.Sort(lats)
		maxNS := int64(-1)
		if len(lats) > 0 {
			maxNS = lats[len(lats)-1]
		}
		ok := okByOp[name]
		rej := rejByOp[name]
		totalOK += ok
		totalRej += rej
		ops = append(ops, opLatencySummary{
			Op:           name,
			Attempted:    attemptByOp[name],
			Succeeded:    ok,
			Rejected:     rej,
			Throughput:   float64(ok) / windowSec,
			Samples:      len(lats),
			P50NS:        latencyPercentile(lats, 0.50),
			P99NS:        latencyPercentile(lats, 0.99),
			P999NS:       latencyPercentile(lats, 0.999),
			MaxNS:        maxNS,
			RejectReason: rejByReason[name],
		})
	}

	pctI64 := func(vals []int64, p float64) int64 {
		if len(vals) == 0 {
			return 0
		}
		cp := make([]int64, len(vals))
		copy(cp, vals)
		slices.Sort(cp)
		idx := int(float64(len(cp)-1) * p)
		if idx < 0 {
			idx = 0
		}
		if idx >= len(cp) {
			idx = len(cp) - 1
		}
		return cp[idx]
	}
	minI64 := func(vals []int64) int64 {
		if len(vals) == 0 {
			return 0
		}
		m := vals[0]
		for _, v := range vals[1:] {
			if v < m {
				m = v
			}
		}
		return m
	}
	maxI64 := func(vals []int64) int64 {
		if len(vals) == 0 {
			return 0
		}
		m := vals[0]
		for _, v := range vals[1:] {
			if v > m {
				m = v
			}
		}
		return m
	}
	pctU64 := func(vals []uint64, p float64) uint64 {
		if len(vals) == 0 {
			return 0
		}
		cp := make([]uint64, len(vals))
		copy(cp, vals)
		slices.Sort(cp)
		idx := int(float64(len(cp)-1) * p)
		if idx < 0 {
			idx = 0
		}
		if idx >= len(cp) {
			idx = len(cp) - 1
		}
		return cp[idx]
	}
	maxU64 := func(vals []uint64) uint64 {
		var m uint64
		for _, v := range vals {
			if v > m {
				m = v
			}
		}
		return m
	}

	return openLoopReport{
		Engine:     spec.engineName,
		OfferedRPS: spec.offeredRPS,
		Duration:   dispatchElapsed,
		TotalOps:   totalOK,
		TotalRej:   totalRej,
		Achieved:   float64(totalOK) / windowSec,
		Ops:        ops,
		Lag: lagSummary{
			Samples:       len(applyMaxSamples),
			ApplyDiffMin:  minI64(applyMinSamples),
			ApplyLagP50:   pctI64(applyMaxSamples, 0.50),
			ApplyLagP99:   pctI64(applyMaxSamples, 0.99),
			ApplyLagMax:   maxI64(applyMaxSamples),
			PersistLagP50: pctU64(persistSamples, 0.50),
			PersistLagP99: pctU64(persistSamples, 0.99),
			PersistLagMax: maxU64(persistSamples),
		},
	}
}

func makeLoadULID(tsMS uint64, seq uint64) ulid.ULID {
	var id ulid.ULID
	_ = id.SetTime(tsMS)
	binary.BigEndian.PutUint64(id[6:14], seq)
	id[14] = byte(seq >> 8)
	id[15] = byte(seq)
	return id
}

func makeLoadCreateReq(id ulid.ULID) record.CreateRecordReq {
	return record.CreateRecordReq{
		ID: id,
		Meta: record.RecordMeta{
			ID:           id,
			Body:         []byte(`{"fn":"load-fn","ver":1}`),
			StartedAtSet: true,
			StartedAtMS:  int64(id.Time()),
			AuxVersion:   2,
		},
		Events: [][]byte{[]byte(`{"name":"load/event","data":{"n":1}}`)},
	}
}

func seedParallel(tb testing.TB, count, workers int, fn func(i int) error) {
	tb.Helper()
	var (
		wg       sync.WaitGroup
		idx      atomic.Int64
		firstErr atomic.Pointer[error]
	)
	for range min(workers, max(count, 1)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(idx.Add(1) - 1)
				if i >= count || firstErr.Load() != nil {
					return
				}
				if err := fn(i); err != nil {
					firstErr.CompareAndSwap(nil, &err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if ep := firstErr.Load(); ep != nil {
		tb.Fatalf("seed failed: %v", *ep)
	}
}

var (
	loadRunSeedNonce  atomic.Uint64
	loadIdemRunNonce  atomic.Uint64
	loadQueueSeqNonce atomic.Uint64
)

type preparedLoadWorkload func(offeredRPS float64, dur time.Duration) openLoopReport

func prepareRunsLoadWorkload(tb testing.TB, lc *loadRF3Cluster) preparedLoadWorkload {
	tb.Helper()
	ctx := context.Background()

	numSeeded := 128
	if testing.Short() {
		numSeeded = 16
	}
	type runSlot struct {
		mu   sync.Mutex
		id   ulid.ULID
		step uint64
	}
	slots := make([]runSlot, numSeeded)
	baseMS := uint64(time.Now().UnixMilli())
	seedBase := loadRunSeedNonce.Add(1) << 32
	seedParallel(tb, numSeeded, 16, func(i int) error {
		id := makeLoadULID(baseMS, seedBase+uint64(i+1))
		if _, err := lc.client.CreateRecord(ctx, makeLoadCreateReq(id)); err != nil {
			return fmt.Errorf("seed run %d: %w", i, err)
		}
		slots[i].id = id
		return nil
	})

	stepPayload := bytes.Repeat([]byte("r"), 512)
	stepPayload[0], stepPayload[len(stepPayload)-1] = '"', '"'
	var createSeq atomic.Uint64
	createSeq.Store(seedBase + 1_000_000)

	return func(offeredRPS float64, dur time.Duration) openLoopReport {
		return runOpenLoopWorkload(lc, openLoopSpec{
			engineName: "runs",
			shardKind:  ShardKindRun,
			offeredRPS: offeredRPS,
			duration:   dur,
			execOp: func(ctx context.Context, seq uint64, due time.Time, rec func(string, int64, error)) {
				switch seq % 10 {
				case 0, 1: // 20% CreateRecord
					id := makeLoadULID(uint64(time.Now().UnixMilli()), createSeq.Add(1))
					_, err := lc.client.CreateRecord(ctx, makeLoadCreateReq(id))
					rec("run.create", time.Since(due).Nanoseconds(), err)
				case 2, 3: // 20% LoadSections
					id := slots[seq%uint64(numSeeded)].id
					_, err := lc.client.LoadSections(ctx, id, record.SectionMeta|record.SectionOrder)
					rec("run.load", time.Since(due).Nanoseconds(), err)
				default: // 60% AppendItem (SaveStep)
					sl := &slots[seq%uint64(numSeeded)]
					sl.mu.Lock()
					st := sl.step
					sl.step++
					id := sl.id
					sl.mu.Unlock()
					_, err := lc.client.AppendItem(ctx, record.AppendItemReq{
						ID:     id,
						ItemID: fmt.Sprintf("step-%d", st),
						Data:   stepPayload,
					})
					rec("run.save_step", time.Since(due).Nanoseconds(), err)
				}
			},
		})
	}
}

func prepareQueueLoadWorkload(tb testing.TB, lc *loadRF3Cluster) preparedLoadWorkload {
	tb.Helper()
	ctx := context.Background()
	const numPtrs = 64
	ptrs := make([]stqueue.PointerKey, numPtrs)
	for i := range numPtrs {
		var p stqueue.PointerKey
		p.Scope.L1[0] = 1
		p.Scope.L4[0] = byte(i + 1)
		p.BucketID = uint64(i + 1)
		p.KeyHash = uint64(i + 1)
		ptrs[i] = p
	}
	payload := bytes.Repeat([]byte("q"), 1024)

	type claimedLease struct {
		itemIDHash stqueue.ItemKey
		leaseToken uint64
	}
	// Track pointers known to have queued items and claimed leases so enqueue,
	// claim, and ack each consume one open-loop slot at the offered rate
	// (never running ack inline after claim).
	readyPtrs := make(chan int, 8192)
	claimedLeases := make(chan claimedLease, 8192)

	// Pre-seed queued items and claimed leases before the measurement window so
	// claim and ack slots operate on real items from tick 0.
	seedCount := 32
	if testing.Short() {
		seedCount = 12
	}
	seedParallel(tb, seedCount, 16, func(i int) error {
		ptrIdx := i % numPtrs
		n := loadQueueSeqNonce.Add(1)
		var gid [16]byte
		binary.BigEndian.PutUint64(gid[8:], n)
		if _, err := lc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrs[ptrIdx],
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("seed-item-%d", n)),
			AtMS:    time.Now().UnixMilli(),
			Payload: payload,
		}); err != nil {
			return fmt.Errorf("seed QueueEnqueue %d: %w", i, err)
		}
		if i < seedCount/2 {
			resp, err := lc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:    ptrs[ptrIdx],
				MaxItems:   1,
				LeaseTTLMS: 60_000,
				ClientID:   "load-worker",
			})
			if err != nil {
				return fmt.Errorf("seed QueueClaimBatch %d: %w", i, err)
			}
			for _, it := range resp.Items {
				select {
				case claimedLeases <- claimedLease{itemIDHash: it.ItemIDHash, leaseToken: it.LeaseToken}:
				default:
				}
			}
		} else {
			select {
			case readyPtrs <- ptrIdx:
			default:
			}
		}
		return nil
	})

	doEnqueue := func(ctx context.Context, seq uint64, due time.Time, rec func(string, int64, error)) {
		ptrIdx := int((seq / 3) % numPtrs)
		n := loadQueueSeqNonce.Add(1)
		var gid [16]byte
		binary.BigEndian.PutUint64(gid[8:], n)
		_, err := lc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrs[ptrIdx],
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("item-%d", n)),
			AtMS:    time.Now().UnixMilli(),
			Payload: payload,
		})
		rec("queue.enqueue", time.Since(due).Nanoseconds(), err)
		if err == nil {
			select {
			case readyPtrs <- ptrIdx:
			default:
			}
		}
	}

	return func(offeredRPS float64, dur time.Duration) openLoopReport {
		return runOpenLoopWorkload(lc, openLoopSpec{
			engineName: "queue",
			shardKind:  ShardKindQueue,
			offeredRPS: offeredRPS,
			duration:   dur,
			execOp: func(ctx context.Context, seq uint64, due time.Time, rec func(string, int64, error)) {
				switch seq % 3 {
				case 0: // 33.3% enqueue
					doEnqueue(ctx, seq, due, rec)
				case 1: // 33.3% claim
					ptrIdx := int(seq % numPtrs)
					select {
					case p := <-readyPtrs:
						ptrIdx = p
					default:
					}
					resp, err := lc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
						Pointer:    ptrs[ptrIdx],
						MaxItems:   1,
						LeaseTTLMS: 60_000,
						ClientID:   "load-worker",
					})
					rec("queue.claim", time.Since(due).Nanoseconds(), err)
					if err == nil {
						for _, it := range resp.Items {
							select {
							case claimedLeases <- claimedLease{itemIDHash: it.ItemIDHash, leaseToken: it.LeaseToken}:
							default:
							}
						}
					}
				default: // 33.3% ack (open-loop from claimedLeases; falls back to enqueue if momentarily empty)
					select {
					case cl := <-claimedLeases:
						ackErr := lc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
							ItemIDHash: cl.itemIDHash,
							LeaseToken: cl.leaseToken,
							ClientID:   "load-worker",
						})
						rec("queue.ack", time.Since(due).Nanoseconds(), ackErr)
					default:
						doEnqueue(ctx, seq, due, rec)
					}
				}
			},
		})
	}
}

func prepareKVLoadWorkload(tb testing.TB, lc *loadRF3Cluster) preparedLoadWorkload {
	tb.Helper()
	ctx := context.Background()

	numKeys := 128
	if testing.Short() {
		numKeys = 16
	}
	valKeys := make([]kvstore.Key, numKeys)
	listKeys := make([]kvstore.Key, numKeys)
	valPayload := bytes.Repeat([]byte("v"), 1024)
	itemPayload := bytes.Repeat([]byte("l"), 512)

	seedParallel(tb, numKeys, 16, func(i int) error {
		var tenant [32]byte
		binary.BigEndian.PutUint64(tenant[:8], uint64(i%16+1))
		vk, err := kvstore.NewKey(tenant, kvstore.KindValue, "load", fmt.Sprintf("k-%d", i))
		if err != nil {
			return fmt.Errorf("NewKey value: %w", err)
		}
		lk, err := kvstore.NewKey(tenant, kvstore.KindList, "load", fmt.Sprintf("l-%d", i))
		if err != nil {
			return fmt.Errorf("NewKey list: %w", err)
		}
		if _, err := lc.client.KVSet(ctx, kvstore.SetReq{
			Key:   vk,
			Value: valPayload,
			TTL:   10 * time.Minute,
		}); err != nil {
			return fmt.Errorf("seed KVSet %d: %w", i, err)
		}
		valKeys[i] = vk
		listKeys[i] = lk
		return nil
	})

	return func(offeredRPS float64, dur time.Duration) openLoopReport {
		return runOpenLoopWorkload(lc, openLoopSpec{
			engineName: "kv",
			shardKind:  ShardKindKV,
			offeredRPS: offeredRPS,
			duration:   dur,
			execOp: func(ctx context.Context, seq uint64, due time.Time, rec func(string, int64, error)) {
				idx := int(seq % uint64(numKeys))
				switch seq % 4 {
				case 0, 1: // 50% KVSet
					_, err := lc.client.KVSet(ctx, kvstore.SetReq{
						Key:   valKeys[idx],
						Value: valPayload,
						TTL:   10 * time.Minute,
					})
					rec("kv.set", time.Since(due).Nanoseconds(), err)
				case 2: // 25% KVGet
					_, _, err := lc.client.KVGet(ctx, valKeys[idx])
					rec("kv.get", time.Since(due).Nanoseconds(), err)
				default: // 25% KVListPush (bounded overwrite IDs)
					_, err := lc.client.KVListPush(ctx, kvstore.PushReq{
						Key: listKeys[idx],
						Item: kvstore.Item{
							ID:    fmt.Sprintf("it-%d", (seq/4)%16),
							Value: itemPayload,
						},
						Overwrite: true,
						TTL:       10 * time.Minute,
					})
					rec("kv.list_push", time.Since(due).Nanoseconds(), err)
				}
			},
		})
	}
}

func prepareIdemLoadWorkload(tb testing.TB, lc *loadRF3Cluster) preparedLoadWorkload {
	tb.Helper()
	ctx := context.Background()
	acct := "load-idem-acct"

	numSeeded := 64
	if testing.Short() {
		numSeeded = 16
	}
	seededKeys := make([]string, numSeeded)
	baseMS := uint64(time.Now().UnixMilli())
	seedNonce := loadIdemRunNonce.Add(1)

	claimKey := func(ctx context.Context, key string, runID ulid.ULID) error {
		var claimResp IdemClaimResp
		_, err := lc.client.routeAndCall(
			ctx,
			lc.client.routeIdemFunc(acct, key),
			MsgIdemClaim,
			func(_ []byte, hdr ClientHeader) ([]byte, error) {
				return EncodeIdemClaimReq(IdemClaimReq{
					Header:    hdr,
					AccountID: acct,
					IdemKey:   key,
					RunID:     runID,
				}), nil
			},
			false,
			func(b []byte) (error, error) {
				var decErr error
				claimResp, decErr = DecodeIdemClaimResp(b)
				if decErr != nil {
					return nil, decErr
				}
				return DecodeWireError(claimResp.Err), nil
			},
		)
		if err != nil {
			return err
		}
		return DecodeWireError(claimResp.Err)
	}

	seedParallel(tb, numSeeded, 16, func(i int) error {
		k := fmt.Sprintf("seed-idem-%d-%d", seedNonce, i)
		if err := claimKey(ctx, k, makeLoadULID(baseMS, (seedNonce<<24)+uint64(i+1))); err != nil {
			return fmt.Errorf("seed idem claim %d: %w", i, err)
		}
		seededKeys[i] = k
		return nil
	})

	return func(offeredRPS float64, dur time.Duration) openLoopReport {
		// Unique per-invocation nonce ensures repeated runs (e.g. b.N > 1)
		// never short-circuit on already-committed keys.
		invNonce := loadIdemRunNonce.Add(1)
		var keySeq atomic.Uint64
		return runOpenLoopWorkload(lc, openLoopSpec{
			engineName: "idem",
			shardKind:  ShardKindIdem,
			offeredRPS: offeredRPS,
			duration:   dur,
			execOp: func(ctx context.Context, seq uint64, due time.Time, rec func(string, int64, error)) {
				if seq%4 == 0 {
					k := seededKeys[seq%uint64(numSeeded)]
					_, err := lc.client.LookupKey(ctx, record.GlobalKeyRef{
						Namespace: acct,
						Key:       k,
					}, nil)
					rec("idem.lookup", time.Since(due).Nanoseconds(), err)
					return
				}
				n := keySeq.Add(1)
				k := fmt.Sprintf("claim-%d-%d-%d", invNonce, offeredRPSInt(offeredRPS), n)
				err := claimKey(ctx, k, makeLoadULID(uint64(time.Now().UnixMilli()), (invNonce<<24)+n))
				rec("idem.claim", time.Since(due).Nanoseconds(), err)
			},
		})
	}
}

func offeredRPSInt(v float64) int64 { return int64(v + 0.5) }

func formatLoadReportsMarkdown(reports []openLoopReport) string {
	var sb strings.Builder
	sb.WriteString("\n### Open-Loop RF=3 TCP Load Harness Results\n")
	sb.WriteString("| Engine | Offered (ops/s) | Op | Achieved (ops/s) | p50 (ms) | p99 (ms) | p999 (ms) | Reject (cnt/tot %) | Reject Reasons | C-A (min/p99/max) | C-P (p99/max) |\n")
	sb.WriteString("|---|---:|---|---:|---:|---:|---:|---:|---|---:|---:|\n")
	for _, r := range reports {
		for _, op := range r.Ops {
			var rejPct float64
			if op.Attempted > 0 {
				rejPct = 100.0 * float64(op.Rejected) / float64(op.Attempted)
			}
			reasons := "none"
			if len(op.RejectReason) > 0 {
				keys := make([]string, 0, len(op.RejectReason))
				for k := range op.RejectReason {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				parts := make([]string, 0, len(keys))
				for _, k := range keys {
					parts = append(parts, fmt.Sprintf("%s=%d", k, op.RejectReason[k]))
				}
				reasons = strings.Join(parts, ",")
			}
			fmt.Fprintf(&sb, "| %s | %.0f | %s | %.0f | %s | %s | %s | %d/%d (%.2f%%) | %s | %d/%d/%d | %d/%d |\n",
				r.Engine, r.OfferedRPS, op.Op, op.Throughput,
				msCell(op.P50NS), msCell(op.P99NS), msCell(op.P999NS), op.Rejected, op.Attempted, rejPct, reasons,
				r.Lag.ApplyDiffMin, r.Lag.ApplyLagP99, r.Lag.ApplyLagMax,
				r.Lag.PersistLagP99, r.Lag.PersistLagMax,
			)
		}
	}
	return sb.String()
}

// loadRowJSON is one LOADROW line.  scripts/statestore-load-regression.sh
// reads these raw values.  a nil percentile means too few samples.
type loadRowJSON struct {
	Engine        string           `json:"engine"`
	OfferedRPS    float64          `json:"offered_rps"`
	Op            string           `json:"op"`
	Attempted     int64            `json:"attempted"`
	Succeeded     int64            `json:"succeeded"`
	Rejected      int64            `json:"rejected"`
	RejectReasons map[string]int64 `json:"reject_reasons"`
	AchievedRPS   float64          `json:"achieved_rps"`
	Samples       int              `json:"samples"`
	P50NS         *int64           `json:"p50_ns"`
	P99NS         *int64           `json:"p99_ns"`
	P999NS        *int64           `json:"p999_ns"`
	MaxNS         *int64           `json:"max_ns"`
	ApplyDiffMin  int64            `json:"apply_diff_min"`
	ApplyLagP99   int64            `json:"apply_lag_p99"`
	ApplyLagMax   int64            `json:"apply_lag_max"`
	PersistLagP99 uint64           `json:"persist_lag_p99"`
	PersistLagMax uint64           `json:"persist_lag_max"`
}

func optNS(ns int64) *int64 {
	if ns < 0 {
		return nil
	}
	return &ns
}

// formatLoadReportsJSON returns one "LOADROW {json}" line per engine and op.
func formatLoadReportsJSON(reports []openLoopReport) []string {
	var out []string
	for _, r := range reports {
		for _, op := range r.Ops {
			b, err := json.Marshal(loadRowJSON{
				Engine:        r.Engine,
				OfferedRPS:    r.OfferedRPS,
				Op:            op.Op,
				Attempted:     op.Attempted,
				Succeeded:     op.Succeeded,
				Rejected:      op.Rejected,
				RejectReasons: op.RejectReason,
				AchievedRPS:   op.Throughput,
				Samples:       op.Samples,
				P50NS:         optNS(op.P50NS),
				P99NS:         optNS(op.P99NS),
				P999NS:        optNS(op.P999NS),
				MaxNS:         optNS(op.MaxNS),
				ApplyDiffMin:  r.Lag.ApplyDiffMin,
				ApplyLagP99:   r.Lag.ApplyLagP99,
				ApplyLagMax:   r.Lag.ApplyLagMax,
				PersistLagP99: r.Lag.PersistLagP99,
				PersistLagMax: r.Lag.PersistLagMax,
			})
			if err != nil {
				panic(err)
			}
			out = append(out, "LOADROW "+string(b))
		}
	}
	return out
}

func parseEnvRates(defaultRates []float64) []float64 {
	raw := strings.TrimSpace(os.Getenv("STATESTORE_LOAD_RATES"))
	if raw == "" {
		return defaultRates
	}
	parts := strings.Split(raw, ",")
	out := make([]float64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if v, err := strconv.ParseFloat(p, 64); err == nil && v > 0 {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return defaultRates
	}
	return out
}

func parseEnvDuration(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

// TestOpenLoopRF3LoadHarness runs the open-loop RF=3 TCP load harness
// across all four storage engines (Runs, Queue, KV, Idempotency).
//
// Under `go test -short` it executes a fast smoke pass (250ms @ 150 ops/s per
// engine) to keep normal tests fast. Set STATESTORE_LOAD_RATES (e.g.
// "200,500,1000") and STATESTORE_LOAD_DURATION (e.g. "3s") for full rate sweeps.
func TestOpenLoopRF3LoadHarness(t *testing.T) {
	if os.Getenv("STATESTORE_RUN_BENCH_TESTS") != "1" {
		t.Skip("set STATESTORE_RUN_BENCH_TESTS=1 to run RF=3 open-loop load harness")
	}
	defaultRates := []float64{200, 500}
	defaultDur := 2 * time.Second
	shardsPerKind := 4
	if testing.Short() {
		defaultRates = []float64{150}
		defaultDur = 250 * time.Millisecond
		shardsPerKind = 1
	}
	rates := parseEnvRates(defaultRates)
	dur := parseEnvDuration("STATESTORE_LOAD_DURATION", defaultDur)

	lc := newLoadRF3Cluster(t, loadClusterConfig{
		numRunShards:   shardsPerKind,
		numIdemShards:  shardsPerKind,
		numKVShards:    shardsPerKind,
		numQueueShards: shardsPerKind,
		walDelay:       2 * time.Millisecond,
	})

	runRuns := prepareRunsLoadWorkload(t, lc)
	runQueue := prepareQueueLoadWorkload(t, lc)
	runKV := prepareKVLoadWorkload(t, lc)
	runIdem := prepareIdemLoadWorkload(t, lc)

	var reports []openLoopReport
	for _, rate := range rates {
		reports = append(reports,
			runRuns(rate, dur),
			runQueue(rate, dur),
			runKV(rate, dur),
			runIdem(rate, dur),
		)
	}

	for _, r := range reports {
		if r.TotalOps == 0 {
			t.Fatalf("engine %s at %.0f ops/s completed 0 operations (rejected=%d)", r.Engine, r.OfferedRPS, r.TotalRej)
		}
	}
	t.Log(formatLoadReportsMarkdown(reports))
	for _, line := range formatLoadReportsJSON(reports) {
		t.Log(line)
	}
}

// BenchmarkOpenLoopRF3Load exposes the open-loop RF=3 TCP load
// harness under `go test -bench` for each engine kind.
func BenchmarkOpenLoopRF3Load(b *testing.B) {
	rate := 300.0
	if rates := parseEnvRates(nil); len(rates) > 0 {
		rate = rates[0]
	}
	dur := parseEnvDuration("STATESTORE_LOAD_DURATION", 2*time.Second)

	lc := newLoadRF3Cluster(b, loadClusterConfig{
		numRunShards:   4,
		numIdemShards:  4,
		numKVShards:    4,
		numQueueShards: 4,
		walDelay:       2 * time.Millisecond,
	})

	cases := []struct {
		name    string
		prepare func(testing.TB, *loadRF3Cluster) preparedLoadWorkload
	}{
		{"Runs", prepareRunsLoadWorkload},
		{"Queue", prepareQueueLoadWorkload},
		{"KV", prepareKVLoadWorkload},
		{"Idem", prepareIdemLoadWorkload},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			// Seed fixtures outside the timed loop so benchmark iterations only
			// measure steady-state open-loop load.
			runWorkload := tc.prepare(b, lc)
			b.ResetTimer()
			var last openLoopReport
			for i := 0; i < b.N; i++ {
				last = runWorkload(rate, dur)
			}
			b.StopTimer()
			b.ReportMetric(last.Achieved, "ops/s")
			// a percentile is reported only when every op has enough samples.
			for _, pc := range []struct {
				unit string
				get  func(opLatencySummary) int64
			}{
				{"p50_ms", func(o opLatencySummary) int64 { return o.P50NS }},
				{"p99_ms", func(o opLatencySummary) int64 { return o.P99NS }},
				{"p999_ms", func(o opLatencySummary) int64 { return o.P999NS }},
			} {
				worst := int64(0)
				for _, op := range last.Ops {
					v := pc.get(op)
					if v < 0 {
						worst = -1
						break
					}
					worst = max(worst, v)
				}
				if worst >= 0 && len(last.Ops) > 0 {
					b.ReportMetric(nsToMS(worst), pc.unit)
				}
			}
			if total := last.TotalOps + last.TotalRej; total > 0 {
				b.ReportMetric(100.0*float64(last.TotalRej)/float64(total), "reject_%")
			}
			b.ReportMetric(float64(last.Lag.ApplyDiffMin), "min_apply_diff")
			b.ReportMetric(float64(last.Lag.ApplyLagMax), "max_apply_lag")
			b.ReportMetric(float64(last.Lag.PersistLagMax), "max_persist_lag")
		})
	}
}

func TestLatencyPercentileSampleGuard(t *testing.T) {
	seq := func(n int) []int64 {
		out := make([]int64, n)
		for i := range out {
			out[i] = int64(i + 1)
		}
		return out
	}
	require.Equal(t, int64(-1), latencyPercentile(seq(999), 0.999), "999 samples cannot give a p999")
	require.Equal(t, int64(999), latencyPercentile(seq(1000), 0.999))
	require.Equal(t, int64(1998), latencyPercentile(seq(2000), 0.999))
	require.Equal(t, int64(-1), latencyPercentile(seq(99), 0.99), "99 samples cannot give a p99")
	require.Equal(t, int64(99), latencyPercentile(seq(100), 0.99))
	require.Equal(t, int64(1), latencyPercentile(seq(1), 0.50))
	require.Equal(t, int64(50), latencyPercentile(seq(100), 0.50))
	require.Equal(t, int64(-1), latencyPercentile(nil, 0.50))
	require.Equal(t, "n/a", msCell(latencyPercentile(seq(10), 0.999)))
}
