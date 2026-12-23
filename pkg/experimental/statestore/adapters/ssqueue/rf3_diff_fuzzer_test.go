package ssqueue_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

const (
	defaultSSQueueRF3FuzzSeeds = 2
	defaultSSQueueRF3FuzzSteps = 56
	rf3FuzzDirectColdLeadMS    = 30_000
	rf3FuzzMinPayloadBytes     = 1024
	rf3FuzzMaxPayloadBytes     = 2048
	rf3FuzzLeaseTTL            = 30 * time.Minute
)

func ssqueueRF3FuzzEnvInt(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return def
	}
	return v
}

func ssqueueRF3FuzzTraceEnabled() bool {
	v := strings.TrimSpace(os.Getenv("SSQUEUE_RF3_FUZZ_TRACE"))
	return v == "1" || strings.EqualFold(v, "true")
}

// rf3FuzzCluster runs a real 3-node RF3 Queue v2 cluster (real WAL, Pebble cold
// index, coldlog on disk, Controller, MemCoordinator, MemTransport wire RPCs,
// and cluster.Client) so ssqueue.Shard drives the full production stack while
// supporting deterministic planned transfers, forced failovers, replica crashes
// and restarts, live partition moves, checkpoints, and cold GC ticks.
type rf3NodeDisk struct {
	walFS         *sim.SimFS
	kvPebbleFS    vfs.FS
	queuePebbleFS vfs.FS
	dataDir       string

	mu       sync.Mutex
	seedBase uint64
	shardFS  map[uint32][3]*sim.SimFS
}

func newRF3NodeDisk(seed uint64, dataDir string) *rf3NodeDisk {
	return &rf3NodeDisk{
		walFS:         sim.NewSimFS(sim.NewRand(seed)),
		kvPebbleFS:    vfs.NewMem(),
		queuePebbleFS: vfs.NewMem(),
		dataDir:       dataDir,
		seedBase:      seed,
		shardFS:       make(map[uint32][3]*sim.SimFS),
	}
}

func (d *rf3NodeDisk) shardFactory() cluster.ShardFSFactory {
	return func(shardID uint32, _ cluster.ShardKind) (coldFS, auxFS, catchupFS sys.FileStore, err error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		arr, ok := d.shardFS[shardID]
		if !ok {
			base := d.seedBase + uint64(shardID)*100
			arr = [3]*sim.SimFS{
				sim.NewSimFS(sim.NewRand(base + 1)),
				sim.NewSimFS(sim.NewRand(base + 2)),
				sim.NewSimFS(sim.NewRand(base + 3)),
			}
			d.shardFS[shardID] = arr
		}
		return arr[0], arr[1], arr[2], nil
	}
}

type rf3FuzzCluster struct {
	t         *testing.T
	clk       *offsetWallClockV2
	mt        *cluster.MemTransport
	coord     *cluster.MemCoordinator
	ctrl      *cluster.Controller
	nodeOrder []string
	addrs     map[string]string
	azs       map[string]string
	disks     map[string]*rf3NodeDisk

	mu      sync.RWMutex
	nodes   map[string]*cluster.Node
	bootSeq map[string]int

	client *cluster.Client
	ctx    context.Context
	cancel context.CancelFunc
}

func newRF3FuzzCluster(t *testing.T, seed uint64) *rf3FuzzCluster {
	t.Helper()

	clk := newOffsetWallClockV2()
	mt := cluster.NewMemTransport(clk)

	const (
		numNodes       = 3
		numKVShards    = 1
		numQueueShards = 2
		queuePartCount = 2
		rf             = 3
	)
	leaseTTL := 600 * time.Millisecond
	maxDrift := 50 * time.Millisecond
	reportInterval := 50 * time.Millisecond

	nodeOrder := []string{"rf3n1", "rf3n2", "rf3n3"}
	azs := map[string]string{
		"rf3n1": "az-a",
		"rf3n2": "az-b",
		"rf3n3": "az-c",
	}
	addrs := map[string]string{
		"rf3n1": "mem://rf3n1",
		"rf3n2": "mem://rf3n2",
		"rf3n3": "mem://rf3n3",
	}
	disks := make(map[string]*rf3NodeDisk, numNodes)
	for i, id := range nodeOrder {
		disks[id] = newRF3NodeDisk(seed+uint64((i+1)*10_000), t.TempDir())
	}

	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   nodeOrder[0],
		LeaderAddr: addrs[nodeOrder[0]],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	initNodes := make([]cluster.NodeRow, numNodes)
	for i, id := range nodeOrder {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[id],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, cluster.Command{
		Type:                cluster.CmdInit,
		Nodes:               initNodes,
		RF:                  rf,
		NumKVShards:         numKVShards,
		NumQueueShards:      numQueueShards,
		QueuePartitionCount: queuePartCount,
		LeaseTTLMS:          leaseTTL.Milliseconds(),
		MaxDriftMS:          maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	fc := &rf3FuzzCluster{
		t:         t,
		clk:       clk,
		mt:        mt,
		coord:     coord,
		nodeOrder: nodeOrder,
		addrs:     addrs,
		azs:       azs,
		disks:     disks,
		nodes:     make(map[string]*cluster.Node, numNodes),
		bootSeq:   make(map[string]int, numNodes),
		ctx:       ctx,
		cancel:    cancel,
	}

	fc.ctrl = cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                   clk,
		LeaseTTL:                leaseTTL,
		MaxDrift:                maxDrift,
		NodeDeadAfter:           300 * time.Millisecond,
		StepInterval:            40 * time.Millisecond,
		RF1CircuitBreakerRatio:  1.0,
		DisablePrimaryRebalance: true,
		DisableReplicaRebalance: true,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			n := fc.pickLiveNode()
			if n == nil {
				return cluster.ErrPeerUnavailable
			}
			return n.SendTransferPrimary(callCtx, fromNodeID, shardID, toNodeID, expectedTerm)
		},
		PrimaryShrinkFunc: func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			n := fc.pickLiveNode()
			if n == nil {
				return cluster.ErrPeerUnavailable
			}
			return n.SendPrimaryShrink(callCtx, primaryNodeID, shardID, targetNodeID, expectedTerm, expectedEpoch)
		},
	})

	for _, id := range nodeOrder {
		fc.bootSeq[id] = 1
		if err := fc.createNodeLocked(id, id+"-boot-1", reportInterval); err != nil {
			fc.close()
			t.Fatalf("createNode %s: %v", id, err)
		}
	}
	for _, id := range nodeOrder {
		if err := fc.nodes[id].Start(ctx); err != nil {
			fc.close()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	fc.waitAllRF3Healthy(15*time.Second, "initial RF3 Queue v2 cluster open and synced")

	for _, id := range nodeOrder {
		_, err := fc.node(id).SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	fc.ctrl.Start(ctx)

	seeds := []string{addrs["rf3n1"], addrs["rf3n2"], addrs["rf3n3"]}
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("mem://rf3-fuzz-client"),
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   20,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		fc.close()
		t.Fatalf("NewClient: %v", err)
	}
	fc.client = client
	t.Cleanup(fc.close)
	return fc
}

func (fc *rf3FuzzCluster) createNodeLocked(id, bootID string, reportInterval time.Duration) error {
	disk := fc.disks[id]
	node, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:                      id,
		Addr:                        fc.addrs[id],
		AZ:                          fc.azs[id],
		BootID:                      bootID,
		Voter:                       true,
		RF:                          3,
		DataDir:                     disk.dataDir,
		WALFS:                       disk.walFS,
		ShardFSFactory:              disk.shardFactory(),
		KVPebbleFS:                  disk.kvPebbleFS,
		QueuePebbleFS:               disk.queuePebbleFS,
		Clock:                       fc.clk,
		Coordinator:                 fc.coord,
		Controller:                  fc.ctrl,
		Transport:                   fc.mt.Client(fc.addrs[id]),
		ReportInterval:              reportInterval,
		KeyTTL:                      24 * time.Hour,
		ClaimTTL:                    24 * time.Hour,
		KVCacheBytes:                32 << 20,
		KVMinBlockCacheBytes:        4 << 20,
		KVMemTableBytes:             2 << 20,
		KVPebblePoolDBs:             1,
		QueuePebblePoolDBs:          1,
		QueueColdIndexMemTableBytes: 2 << 20,
		QueueUseMemColdIndex:        false,
		QueueDirectColdLeadMS:       rf3FuzzDirectColdLeadMS,
		QueueMaxSegmentsPerSST:      cluster.DefaultQueueMaxSegmentsPerSST,
		QueueMaxSSTDueSpanMS:        cluster.DefaultQueueMaxSSTDueSpanMS,
		QueueColdLogSegmentBytes:    16 << 10, // Small segments so 1-2 KiB payloads roll & seal segments rapidly.
		QueueColdLogSealIdleAge:     200 * time.Millisecond,
		QueueLeaderInterval:         120 * time.Millisecond,
		QueueMaintInterval:          250 * time.Millisecond,
		KVCommitPersistInterval:     25 * time.Millisecond,
		KVCommitPersistMinInterval:  5 * time.Millisecond,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(2 << 20),
			engine.WithMaxOverflowBytes(4 << 20),
			engine.WithMaxRuns(64),
		},
	})
	if err != nil {
		return err
	}
	fc.mt.Register(fc.addrs[id], node.HandleRPC)
	fc.nodes[id] = node
	return nil
}

func (fc *rf3FuzzCluster) startNodeLocked(id, bootID string, reportInterval time.Duration) error {
	if err := fc.createNodeLocked(id, bootID, reportInterval); err != nil {
		return err
	}
	node := fc.nodes[id]
	if err := node.Start(fc.ctx); err != nil {
		fc.mt.Unregister(fc.addrs[id])
		delete(fc.nodes, id)
		_ = node.Close()
		return err
	}
	return nil
}

func (fc *rf3FuzzCluster) node(id string) *cluster.Node {
	fc.mu.RLock()
	defer fc.mu.RUnlock()
	return fc.nodes[id]
}

func (fc *rf3FuzzCluster) pickLiveNode() *cluster.Node {
	fc.mu.RLock()
	defer fc.mu.RUnlock()
	for _, id := range fc.nodeOrder {
		if n := fc.nodes[id]; n != nil {
			return n
		}
	}
	return nil
}

func (fc *rf3FuzzCluster) crashNode(id string) {
	fc.t.Helper()
	fc.mt.Unregister(fc.addrs[id])
	fc.mu.Lock()
	n := fc.nodes[id]
	delete(fc.nodes, id)
	fc.mu.Unlock()
	if n != nil {
		_ = n.Close()
	}
}

func (fc *rf3FuzzCluster) restartNode(id string) {
	fc.t.Helper()
	fc.mu.Lock()
	fc.bootSeq[id]++
	bootID := fmt.Sprintf("%s-boot-%d", id, fc.bootSeq[id])
	err := fc.startNodeLocked(id, bootID, 50*time.Millisecond)
	fc.mu.Unlock()
	require.NoError(fc.t, err, "restart node %s (%s)", id, bootID)
}

func (fc *rf3FuzzCluster) waitAllRF3Healthy(timeout time.Duration, desc string) {
	fc.t.Helper()
	waitClusterCond(fc.t, timeout, desc, func() bool {
		tbl := fc.coord.Table()
		if tbl == nil || len(tbl.QueueShardIDs) == 0 {
			return false
		}
		for _, sid := range tbl.KVShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < 3 {
				return false
			}
			pn := fc.node(sr.Primary)
			if pn == nil {
				return false
			}
			rep := pn.Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				fn := fc.node(peer)
				if fn == nil {
					return false
				}
				frep := fn.Replica(sid)
				if frep == nil || frep.NeedsCatchup() {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < 3 {
				return false
			}
			pn := fc.node(sr.Primary)
			if pn == nil {
				return false
			}
			rep := pn.Replica(sid)
			qg := pn.QueueGroup(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary ||
				qg == nil || qg.IsFenced() || qg.Role() != queueengine.RolePrimary {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				fn := fc.node(peer)
				if fn == nil {
					return false
				}
				frep := fn.Replica(sid)
				fqg := fn.QueueGroup(sid)
				if frep == nil || frep.NeedsCatchup() || fqg == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})
}

func (fc *rf3FuzzCluster) waitAllShardsHavePrimary(timeout time.Duration, excludeNode string, desc string) {
	fc.t.Helper()
	waitClusterCond(fc.t, timeout, desc, func() bool {
		tbl := fc.coord.Table()
		if tbl == nil {
			return false
		}
		for _, sid := range tbl.KVShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.Primary == excludeNode || sr.MinCommittedTerm < sr.Term {
				return false
			}
			pn := fc.node(sr.Primary)
			if pn == nil {
				return false
			}
			rep := pn.Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
				return false
			}
		}
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.Primary == excludeNode || sr.MinCommittedTerm < sr.Term {
				return false
			}
			pn := fc.node(sr.Primary)
			if pn == nil {
				return false
			}
			rep := pn.Replica(sid)
			qg := pn.QueueGroup(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary ||
				qg == nil || qg.IsFenced() || qg.Role() != queueengine.RolePrimary {
				return false
			}
		}
		return true
	})
}

func (fc *rf3FuzzCluster) close() {
	if fc.ctrl != nil {
		fc.ctrl.Stop()
	}
	fc.cancel()
	fc.mu.Lock()
	nodes := make([]*cluster.Node, 0, len(fc.nodes))
	for id, n := range fc.nodes {
		fc.mt.Unregister(fc.addrs[id])
		nodes = append(nodes, n)
		delete(fc.nodes, id)
	}
	fc.mu.Unlock()
	for _, n := range nodes {
		_ = n.Close()
	}
	if fc.coord != nil {
		_ = fc.coord.Close()
	}
}

// -----------------------------------------------------------------------------
// Realistic 1-2 KiB JSON payload generator + verifier
// -----------------------------------------------------------------------------

type rf3FuzzPayloadMeta struct {
	tag         string
	ver         int
	jsonLen     int
	payloadHash uint64
}

func buildRF3FuzzPayload(rng *rand.Rand, jobID, tag string, ver int) (queue.PayloadEdge, rf3FuzzPayloadMeta) {
	targetJSONBytes := rf3FuzzMinPayloadBytes + rng.IntN(rf3FuzzMaxPayloadBytes-rf3FuzzMinPayloadBytes+1)
	// Wire JSON shape: {"edge":{"in":"<body...>","out":"<tag>"}}
	// Base envelope overhead is ~26 bytes + len(tag).
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_"
	prefix := fmt.Sprintf("v=%d|job=%s|tag=%s", ver, jobID, tag)
	stub := queue.PayloadEdge{
		Edge: inngest.Edge{
			Incoming: prefix + "|sum=0000000000000000|pad=",
			Outgoing: tag,
		},
	}
	stubJSON, err := json.Marshal(stub)
	if err != nil {
		panic(fmt.Sprintf("marshal rf3 fuzz payload stub: %v", err))
	}
	padLen := targetJSONBytes - len(stubJSON)
	if padLen < 16 {
		padLen = 16
	}
	var padBuf strings.Builder
	padBuf.Grow(padLen)
	for range padLen {
		padBuf.WriteByte(alphabet[rng.IntN(len(alphabet))])
	}
	pad := padBuf.String()
	sum := xxhash.Sum64String(prefix + pad)
	incoming := fmt.Sprintf("%s|sum=%016x|pad=%s", prefix, sum, pad)
	pe := queue.PayloadEdge{
		Edge: inngest.Edge{
			Incoming: incoming,
			Outgoing: tag,
		},
	}
	rawJSON, err := json.Marshal(pe)
	if err != nil {
		panic(fmt.Sprintf("marshal rf3 fuzz payload: %v", err))
	}
	return pe, rf3FuzzPayloadMeta{
		tag:         tag,
		ver:         ver,
		jsonLen:     len(rawJSON),
		payloadHash: xxhash.Sum64(rawJSON),
	}
}

func verifyRF3FuzzPayload(t *testing.T, qi queue.QueueItem, want rf3FuzzPayloadMeta) {
	t.Helper()
	incoming, outgoing := extractEdgeTag(t, qi)
	require.Equal(t, want.tag, outgoing, "item %s payload tag mismatch", qi.ID)

	// Verify embedded integrity checksum inside Incoming.
	sumIdx := strings.Index(incoming, "|sum=")
	padIdx := strings.Index(incoming, "|pad=")
	require.True(t, sumIdx > 0 && padIdx == sumIdx+len("|sum=")+16,
		"item %s malformed payload header: %q", qi.ID, incoming[:min(len(incoming), 80)])
	prefix := incoming[:sumIdx]
	gotHex := incoming[sumIdx+len("|sum=") : padIdx]
	pad := incoming[padIdx+len("|pad="):]
	wantSum := xxhash.Sum64String(prefix + pad)
	require.Equal(t, fmt.Sprintf("%016x", wantSum), gotHex,
		"item %s embedded payload checksum corrupted", qi.ID)

	pe := queue.PayloadEdge{
		Edge: inngest.Edge{
			Incoming: incoming,
			Outgoing: outgoing,
		},
	}
	rawJSON, err := json.Marshal(pe)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(rawJSON), rf3FuzzMinPayloadBytes, "item %s payload < 1 KiB", qi.ID)
	require.LessOrEqual(t, len(rawJSON), rf3FuzzMaxPayloadBytes, "item %s payload > 2 KiB", qi.ID)
	require.Equal(t, want.jsonLen, len(rawJSON), "item %s payload byte length mismatch", qi.ID)
	require.Equal(t, want.payloadHash, xxhash.Sum64(rawJSON), "item %s payload hash mismatch (possible stale or truncated payload)", qi.ID)
}

// -----------------------------------------------------------------------------
// Plain Reference Oracle + Fuzz Driver
// -----------------------------------------------------------------------------

type rf3JobState uint8

const (
	rf3JobQueued rf3JobState = iota
	rf3JobLeased
	rf3JobAcked
	rf3JobCanceled
)

type rf3FuzzFn struct {
	acctID uuid.UUID
	envID  uuid.UUID
	appID  uuid.UUID
	fnID   uuid.UUID
	scope  queue.Scope
}

type rf3FuzzRun struct {
	runID   ulid.ULID
	runTSMS int64
	fnIdx   int
}

type rf3OracleJob struct {
	id         string
	fnIdx      int
	runID      ulid.ULID
	runTSMS    int64
	state      rf3JobState
	atMS       int64
	attempt    int
	payload    rf3FuzzPayloadMeta
	leaseID    *ulid.ULID
	item       queue.QueueItem
	isColdHint bool
}

type rf3FuzzDriver struct {
	t     *testing.T
	ctx   context.Context
	seed  uint64
	rng   *rand.Rand
	trace bool

	fc *rf3FuzzCluster
	sh *ssqueue.Shard

	// Dynamic per-account bucket counts toggled during A5 cross-pointer duplicate probes.
	bucketCounts map[uuid.UUID]*atomic.Uint32

	fns  []rf3FuzzFn
	runs []rf3FuzzRun

	// Plain independent in-memory Go reference oracle.
	oracleMu sync.Mutex
	jobs     map[string]*rf3OracleJob
	jobOrder []string
	paused   map[uuid.UUID]bool
	jobSeq   int

	// Telemetry counters for summary verification.
	enqueued       int
	a5DupsRejected int
	leased         int
	partLeased     int
	extended       int
	peeked         int
	requeued       int
	dequeued       int
	canceledItem   int
	canceledGroup  int
	bulkCanceled   int
	pausedToggles  int
	itemsByRun     int
	scavenged      int
	plannedFOs     int
	forcedFOs      int
	followerCrash  int
	partMoves      int
	ckptsAndGCs    int
	parityChecks   int
}

func (d *rf3FuzzDriver) logf(format string, args ...any) {
	if d.trace {
		d.t.Logf("[seed=%d] "+format, append([]any{d.seed}, args...)...)
	}
}

func (d *rf3FuzzDriver) makeRun(fnIdx int, tsMS int64) rf3FuzzRun {
	var entropy [10]byte
	for i := range entropy {
		entropy[i] = byte(d.rng.Uint32())
	}
	var id ulid.ULID
	require.NoError(d.t, id.SetTime(uint64(tsMS)))
	copy(id[6:], entropy[:])
	r := rf3FuzzRun{runID: id, runTSMS: tsMS, fnIdx: fnIdx}
	d.runs = append(d.runs, r)
	return r
}

func (d *rf3FuzzDriver) buildQueueItem(id string, fnIdx int, run rf3FuzzRun, tag string, ver int, kind string) (queue.QueueItem, rf3FuzzPayloadMeta) {
	fn := d.fns[fnIdx]
	it := makeItem(fn.acctID, fn.envID, fn.fnID, run.runID, id, kind)
	it.Identifier.AppID = fn.appID
	it.Identifier.WorkflowVersion = 1 + d.rng.IntN(2)

	// Realistic concurrency & throttle keys across multiple buckets.
	ckCount := d.rng.IntN(3) // 0, 1, or 2 concurrency keys
	if ckCount > 0 {
		ckKeys := make([]state.CustomConcurrency, 0, ckCount)
		for i := range ckCount {
			kVal := fmt.Sprintf("tenant-%d-k%d", d.rng.IntN(4), i)
			ckKeys = append(ckKeys, state.CustomConcurrency{
				Key:   kVal,
				Hash:  fmt.Sprintf("expr-%d", i),
				Limit: 8,
			})
		}
		it.CustomConcurrencyKeys = ckKeys
	}
	if kind == queue.KindStart && d.rng.IntN(2) == 0 {
		it.Throttle = &queue.Throttle{
			Key:               fmt.Sprintf("thr-%d", d.rng.IntN(4)),
			KeyExpressionHash: "thr-expr",
			Limit:             10,
			Period:            60,
		}
	}

	pe, meta := buildRF3FuzzPayload(d.rng, id, tag, ver)
	it.Payload = pe
	return queue.QueueItem{
		ID:          id,
		FunctionID:  fn.fnID,
		WorkspaceID: fn.envID,
		Data:        it,
	}, meta
}

func (d *rf3FuzzDriver) pickJobsByState(want rf3JobState, requireUnpaused bool) []*rf3OracleJob {
	out := make([]*rf3OracleJob, 0)
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.state != want {
			continue
		}
		if requireUnpaused && d.paused[d.fns[j.fnIdx].fnID] {
			continue
		}
		out = append(out, j)
	}
	return out
}

func (d *rf3FuzzDriver) pickLiveJobs() []*rf3OracleJob {
	out := make([]*rf3OracleJob, 0)
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.state == rf3JobQueued || j.state == rf3JobLeased {
			out = append(out, j)
		}
	}
	return out
}

// -----------------------------------------------------------------------------
// Adapter Operations (100% real ssqueue.Shard production API)
// -----------------------------------------------------------------------------

func (d *rf3FuzzDriver) opEnqueue(forceCold bool) {
	fnIdx := d.rng.IntN(len(d.fns))
	// Pick an existing run for fnIdx or create a fresh run with a controlled timestamp.
	var candidates []rf3FuzzRun
	for _, r := range d.runs {
		if r.fnIdx == fnIdx {
			candidates = append(candidates, r)
		}
	}
	var run rf3FuzzRun
	if len(candidates) == 0 || d.rng.IntN(4) == 0 {
		baseMS := d.fc.clk.NowMS() + int64(d.rng.IntN(8)-4)*10_000
		run = d.makeRun(fnIdx, baseMS)
	} else {
		run = candidates[d.rng.IntN(len(candidates))]
	}

	d.jobSeq++
	id := fmt.Sprintf("s%d-j%04d", d.seed, d.jobSeq)
	tag := fmt.Sprintf("enq-%d-v0", d.jobSeq)
	kind := queue.KindEdge
	if d.rng.IntN(3) == 0 {
		kind = queue.KindStart
	}

	qi, meta := d.buildQueueItem(id, fnIdx, run, tag, 0, kind)
	now := d.fc.clk.Now()
	var at time.Time
	isCold := forceCold || d.rng.IntN(2) == 0
	if isCold {
		// Exceeds rf3FuzzDirectColdLeadMS (30s) -> direct-to-cold storage.
		at = now.Add(time.Duration(45+d.rng.IntN(120)) * time.Second)
	} else {
		// Immediate/near-due -> hot tier.
		at = now.Add(time.Duration(d.rng.IntN(500)) * time.Millisecond)
	}

	enqItem, err := d.sh.EnqueueItem(d.ctx, qi, at, queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(d.t, err, "EnqueueItem(%s)", id)

	d.oracleMu.Lock()
	d.jobs[id] = &rf3OracleJob{
		id:         id,
		fnIdx:      fnIdx,
		runID:      run.runID,
		runTSMS:    run.runTSMS,
		state:      rf3JobQueued,
		atMS:       enqItem.AtMS,
		attempt:    enqItem.Data.Attempt,
		payload:    meta,
		item:       enqItem,
		isColdHint: isCold,
	}
	d.jobOrder = append(d.jobOrder, id)
	d.oracleMu.Unlock()
	d.enqueued++
	d.logf("Enqueue id=%s fn=%d cold=%v atMS=%d jsonLen=%d", id, fnIdx, isCold, enqItem.AtMS, meta.jsonLen)
}

// opA5CrossPointerDuplicate exercises A5 cross-pointer duplicate rejection
// through the real ssqueue.Shard.EnqueueItem API by mutating WorkflowVersion,
// concurrency/throttle keys, or dynamic bucket count for an already-live job ID.
func (d *rf3FuzzDriver) opA5CrossPointerDuplicate() {
	live := d.pickLiveJobs()
	if len(live) == 0 {
		d.opEnqueue(false)
		return
	}
	orig := live[d.rng.IntN(len(live))]
	fn := d.fns[orig.fnIdx]

	dup := orig.item
	dup.LeaseID = nil
	// Deep-copy concurrency keys slice so orig is not mutated.
	dup.Data.CustomConcurrencyKeys = append([]state.CustomConcurrency(nil), orig.item.Data.CustomConcurrencyKeys...)

	mode := d.rng.IntN(3)
	var restoreBucket func()
	switch mode {
	case 0:
		// Change WorkflowVersion -> different BucketVer on same partition.
		dup.Data.Identifier.WorkflowVersion = orig.item.Data.Identifier.WorkflowVersion + 1
	case 1:
		// Change concurrency & throttle keys -> different BucketID / KeyHash on same partition.
		dup.Data.Kind = queue.KindStart
		dup.Data.CustomConcurrencyKeys = []state.CustomConcurrency{
			{Key: fmt.Sprintf("a5-alt-%d", d.rng.IntN(10000)), Hash: "a5-alt-expr", Limit: 5},
		}
		dup.Data.Throttle = &queue.Throttle{
			Key:               fmt.Sprintf("a5-thr-%d", d.rng.IntN(10000)),
			KeyExpressionHash: "a5-thr-expr",
			Limit:             5,
			Period:            30,
		}
	case 2:
		// Ensure the item has a concurrency key and flip WithBucketCountFunc count (e.g. 4 -> 16).
		if len(dup.Data.CustomConcurrencyKeys) == 0 {
			dup.Data.CustomConcurrencyKeys = []state.CustomConcurrency{
				{Key: "a5-bucket-key", Hash: "a5-bucket-expr", Limit: 5},
			}
		}
		bc := d.bucketCounts[fn.acctID]
		oldN := bc.Load()
		newN := uint32(16)
		if oldN == 16 {
			newN = 64
		}
		bc.Store(newN)
		restoreBucket = func() { bc.Store(oldN) }
	}
	if restoreBucket != nil {
		defer restoreBucket()
	}

	// Give the duplicate a completely different 1-2 KiB payload so if it ever
	// overwrote the original item, verifyRF3FuzzPayload immediately fails!
	dupPE, _ := buildRF3FuzzPayload(d.rng, orig.id, "a5-evil-dup", 999)
	dup.Data.Payload = dupPE

	_, err := d.sh.EnqueueItem(d.ctx, dup, d.fc.clk.Now().Add(5*time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
	require.ErrorIs(d.t, err, queue.ErrQueueItemExists,
		"A5 cross-pointer duplicate (mode=%d) for live job %s (state=%d) MUST be rejected", mode, orig.id, orig.state)

	// Verify the original item was completely untouched.
	loaded, lerr := d.sh.LoadQueueItem(d.ctx, orig.id)
	require.NoError(d.t, lerr, "LoadQueueItem after A5 dup reject %s", orig.id)
	verifyRF3FuzzPayload(d.t, *loaded, orig.payload)
	require.Equal(d.t, orig.atMS, loaded.AtMS)
	require.Equal(d.t, orig.attempt, loaded.Data.Attempt)
	if orig.state == rf3JobLeased {
		require.NotNil(d.t, loaded.LeaseID)
		require.Equal(d.t, *orig.leaseID, *loaded.LeaseID)
	} else {
		require.Nil(d.t, loaded.LeaseID)
	}

	d.a5DupsRejected++
	d.logf("A5CrossPtrDupRejected id=%s mode=%d state=%d", orig.id, mode, orig.state)
}

func (d *rf3FuzzDriver) opLease() {
	// Occasionally probe a paused function to assert Lease respects PauseFunction.
	if d.rng.IntN(5) == 0 {
		for _, id := range d.jobOrder {
			j := d.jobs[id]
			if j.state == rf3JobQueued && d.paused[d.fns[j.fnIdx].fnID] {
				lid, err := d.sh.Lease(d.ctx, j.item, rf3FuzzLeaseTTL, d.fc.clk.Now())
				require.ErrorIs(d.t, err, queue.ErrQueueItemNotFound,
					"Lease on paused function job %s must fail with ErrQueueItemNotFound", j.id)
				require.Nil(d.t, lid)
				d.logf("LeasePausedBlocked id=%s fn=%d", j.id, j.fnIdx)
				return
			}
		}
	}

	// Occasionally probe an already-leased job to assert zero double-delivery!
	if d.rng.IntN(5) == 0 {
		leased := d.pickJobsByState(rf3JobLeased, false)
		if len(leased) > 0 {
			j := leased[d.rng.IntN(len(leased))]
			lid, err := d.sh.Lease(d.ctx, j.item, rf3FuzzLeaseTTL, d.fc.clk.Now())
			require.ErrorIs(d.t, err, queue.ErrQueueItemAlreadyLeased,
				"double Lease on already-leased job %s must fail with ErrQueueItemAlreadyLeased", j.id)
			require.Nil(d.t, lid)
			d.logf("LeaseDoubleBlocked id=%s", j.id)
			return
		}
	}

	cands := d.pickJobsByState(rf3JobQueued, true)
	if len(cands) == 0 {
		d.opEnqueue(false)
		return
	}
	j := cands[d.rng.IntN(len(cands))]

	lid, err := d.sh.Lease(d.ctx, j.item, rf3FuzzLeaseTTL, d.fc.clk.Now())
	require.NoError(d.t, err, "Lease(%s) failed (coldHint=%v atMS=%d nowMS=%d)", j.id, j.isColdHint, j.atMS, d.fc.clk.NowMS())
	require.NotNil(d.t, lid)

	// Verify loaded leased item has exact payload + matching LeaseID.
	loaded, err := d.sh.LoadQueueItem(d.ctx, j.id)
	require.NoError(d.t, err, "LoadQueueItem after Lease(%s)", j.id)
	verifyRF3FuzzPayload(d.t, *loaded, j.payload)
	require.NotNil(d.t, loaded.LeaseID)
	require.Equal(d.t, *lid, *loaded.LeaseID)
	require.Equal(d.t, j.attempt, loaded.Data.Attempt)

	d.oracleMu.Lock()
	j.state = rf3JobLeased
	j.leaseID = lid
	j.item = *loaded
	d.oracleMu.Unlock()
	d.leased++
	d.logf("Lease id=%s fn=%d coldHint=%v", j.id, j.fnIdx, j.isColdHint)
}

func (d *rf3FuzzDriver) opPartitionLeaseAndPeek() {
	fnIdx := d.rng.IntN(len(d.fns))
	fn := d.fns[fnIdx]
	qp := &queue.QueuePartition{
		ID:         fn.fnID.String(),
		AccountID:  fn.acctID,
		EnvID:      &fn.envID,
		FunctionID: &fn.fnID,
	}

	now := d.fc.clk.Now()
	plid, err := d.sh.PartitionLease(d.ctx, qp, 10*time.Second)
	require.NoError(d.t, err, "PartitionLease fn=%d", fnIdx)
	require.NotNil(d.t, plid)
	require.GreaterOrEqual(d.t, int64(plid.Time()), now.Add(9*time.Second).UnixMilli())
	d.partLeased++

	items, err := d.sh.Peek(d.ctx, qp, time.Time{}, 512)
	require.NoError(d.t, err, "Peek fn=%d", fnIdx)

	// Build exact expected set of queued (unleased, un-canceled) items for fnIdx.
	wantIDs := make(map[string]*rf3OracleJob)
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.fnIdx == fnIdx && j.state == rf3JobQueued {
			wantIDs[j.id] = j
		}
	}

	gotIDs := make(map[string]bool, len(items))
	for _, qi := range items {
		require.False(d.t, gotIDs[qi.ID], "Peek returned duplicate item %s", qi.ID)
		gotIDs[qi.ID] = true
		oj, ok := wantIDs[qi.ID]
		require.True(d.t, ok, "Peek returned unexpected item %s (oracle=%+v)", qi.ID, d.jobs[qi.ID])
		verifyRF3FuzzPayload(d.t, *qi, oj.payload)
		require.Equal(d.t, oj.atMS, qi.AtMS, "Peek item %s AtMS mismatch", qi.ID)
		require.Equal(d.t, oj.attempt, qi.Data.Attempt, "Peek item %s Attempt mismatch", qi.ID)
	}
	require.Equal(d.t, len(wantIDs), len(gotIDs), "Peek count mismatch for fn=%d", fnIdx)
	d.peeked++
	d.logf("PartitionLease+Peek fn=%d queued=%d", fnIdx, len(items))
}

func (d *rf3FuzzDriver) opExtendLease() {
	leased := d.pickJobsByState(rf3JobLeased, false)
	if len(leased) == 0 {
		d.opLease()
		return
	}
	j := leased[d.rng.IntN(len(leased))]
	oldExpMS, _, _ := ssqueue.DecodeLeaseID(*j.leaseID)
	d.fc.clk.AdvanceWall(25 * time.Millisecond)

	newLid, err := d.sh.ExtendLease(d.ctx, j.item, *j.leaseID, rf3FuzzLeaseTTL)
	require.NoError(d.t, err, "ExtendLease(%s)", j.id)
	require.NotNil(d.t, newLid)
	newExpMS, _, _ := ssqueue.DecodeLeaseID(*newLid)
	require.Greater(d.t, newExpMS, oldExpMS, "ExtendLease must advance expiry for %s", j.id)

	d.oracleMu.Lock()
	j.leaseID = newLid
	j.item.LeaseID = newLid
	d.oracleMu.Unlock()
	d.extended++
	d.logf("ExtendLease id=%s oldExp=%d newExp=%d", j.id, oldExpMS, newExpMS)
}

func (d *rf3FuzzDriver) opRequeue() {
	leased := d.pickJobsByState(rf3JobLeased, false)
	if len(leased) > 0 && d.rng.IntN(4) != 0 {
		// Leased Requeue: updates At, Attempt, AND replaces the 1-2 KiB payload (to hot or cold!).
		j := leased[d.rng.IntN(len(leased))]
		oldLease := *j.leaseID
		newVer := j.payload.ver + 1
		newTag := fmt.Sprintf("req-%s-v%d", j.id, newVer)
		newPE, newMeta := buildRF3FuzzPayload(d.rng, j.id, newTag, newVer)

		qi := j.item
		qi.LeaseID = j.leaseID
		qi.Data.Payload = newPE
		qi.Data.Attempt = j.attempt + 1

		now := d.fc.clk.Now()
		toCold := d.rng.IntN(2) == 0
		var newAt time.Time
		if toCold {
			newAt = now.Add(time.Duration(60+d.rng.IntN(120)) * time.Second)
		} else {
			newAt = now.Add(time.Duration(d.rng.IntN(500)) * time.Millisecond)
		}

		err := d.sh.Requeue(d.ctx, qi, newAt, queue.RequeueMatchItemLease())
		require.NoError(d.t, err, "Requeue leased(%s) toCold=%v", j.id, toCold)

		// Verify stale old LeaseID can NEVER delete the requeued job.
		staleQI := qi
		staleQI.LeaseID = &oldLease
		staleErr := d.sh.Dequeue(d.ctx, staleQI, queue.DequeueMatchItemLease())
		require.ErrorIs(d.t, staleErr, queue.ErrQueueItemLeaseMismatch,
			"stale Dequeue after Requeue(%s) must be rejected", j.id)

		// Verify LoadQueueItem reflects the NEW payload, Attempt, AtMS, and nil LeaseID.
		loaded, lerr := d.sh.LoadQueueItem(d.ctx, j.id)
		require.NoError(d.t, lerr, "LoadQueueItem after Requeue(%s)", j.id)
		verifyRF3FuzzPayload(d.t, *loaded, newMeta)
		require.Nil(d.t, loaded.LeaseID)
		require.Equal(d.t, newAt.UnixMilli(), loaded.AtMS)
		require.Equal(d.t, j.attempt+1, loaded.Data.Attempt)

		d.oracleMu.Lock()
		j.state = rf3JobQueued
		j.leaseID = nil
		j.atMS = newAt.UnixMilli()
		j.attempt = j.attempt + 1
		j.payload = newMeta
		j.item = *loaded
		j.isColdHint = toCold
		d.oracleMu.Unlock()
		d.requeued++
		d.logf("RequeueLeased id=%s ver=%d attempt=%d toCold=%v atMS=%d", j.id, newVer, j.attempt, toCold, j.atMS)
		return
	}

	// Unleased Requeue (updates AtMS across hot/cold without replacing payload).
	queued := d.pickJobsByState(rf3JobQueued, false)
	if len(queued) == 0 {
		d.opEnqueue(false)
		return
	}
	j := queued[d.rng.IntN(len(queued))]
	now := d.fc.clk.Now()
	toCold := d.rng.IntN(2) == 0
	var newAt time.Time
	if toCold {
		newAt = now.Add(time.Duration(55+d.rng.IntN(120)) * time.Second)
	} else {
		newAt = now.Add(time.Duration(d.rng.IntN(400)) * time.Millisecond)
	}

	qi := j.item
	qi.LeaseID = nil
	err := d.sh.Requeue(d.ctx, qi, newAt)
	require.NoError(d.t, err, "Requeue unleased(%s)", j.id)

	loaded, lerr := d.sh.LoadQueueItem(d.ctx, j.id)
	require.NoError(d.t, lerr, "LoadQueueItem after unleased Requeue(%s)", j.id)
	verifyRF3FuzzPayload(d.t, *loaded, j.payload)
	require.Equal(d.t, newAt.UnixMilli(), loaded.AtMS)
	require.Equal(d.t, j.attempt, loaded.Data.Attempt)

	d.oracleMu.Lock()
	j.atMS = newAt.UnixMilli()
	j.item = *loaded
	j.isColdHint = toCold
	d.oracleMu.Unlock()
	d.requeued++
	d.logf("RequeueUnleased id=%s toCold=%v atMS=%d", j.id, toCold, j.atMS)
}

func (d *rf3FuzzDriver) opDequeue() {
	leased := d.pickJobsByState(rf3JobLeased, false)
	if len(leased) == 0 {
		d.opLease()
		return
	}
	j := leased[d.rng.IntN(len(leased))]
	qi := j.item
	qi.LeaseID = j.leaseID

	err := d.sh.Dequeue(d.ctx, qi, queue.DequeueMatchItemLease())
	require.NoError(d.t, err, "Dequeue(%s)", j.id)

	d.oracleMu.Lock()
	j.state = rf3JobAcked
	j.leaseID = nil
	j.item.LeaseID = nil
	d.oracleMu.Unlock()

	// Assert zero resurrection: LoadQueueItem must return ErrQueueItemNotFound,
	// and duplicate ack must fail cleanly.
	_, lerr := d.sh.LoadQueueItem(d.ctx, j.id)
	require.ErrorIs(d.t, lerr, queue.ErrQueueItemNotFound, "Dequeued job %s must not exist", j.id)

	// Re-enqueuing an acked ID within default idempotency TTL must be rejected.
	if d.rng.IntN(3) == 0 {
		_, dupErr := d.sh.EnqueueItem(d.ctx, j.item, d.fc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.ErrorIs(d.t, dupErr, queue.ErrQueueItemExists,
			"Re-enqueuing acked job %s within idempotency TTL must be rejected", j.id)
	}

	d.dequeued++
	d.logf("Dequeue id=%s", j.id)
}

func (d *rf3FuzzDriver) opCancelItem() {
	live := d.pickLiveJobs()
	if len(live) == 0 {
		d.opEnqueue(true)
		return
	}
	j := live[d.rng.IntN(len(live))]
	oldLease := j.leaseID

	err := d.sh.CancelItem(d.ctx, j.id)
	if d.rng.IntN(3) == 0 {
		// Also exercise RemoveQueueItem on the already-canceled or live item path.
		fn := d.fns[j.fnIdx]
		require.NoError(d.t, err, "CancelItem(%s)", j.id)
		err = d.sh.RemoveQueueItem(d.ctx, fn.scope, fn.fnID.String(), j.id)
	}
	require.NoError(d.t, err, "CancelItem/RemoveQueueItem(%s)", j.id)

	d.oracleMu.Lock()
	j.state = rf3JobCanceled
	j.leaseID = nil
	j.item.LeaseID = nil
	d.oracleMu.Unlock()

	exists, exErr := d.sh.ItemExists(d.ctx, d.fns[j.fnIdx].scope, j.id)
	require.NoError(d.t, exErr)
	require.False(d.t, exists, "ItemExists(%s) must be false after cancel", j.id)

	_, lerr := d.sh.LoadQueueItem(d.ctx, j.id)
	require.ErrorIs(d.t, lerr, queue.ErrQueueItemNotFound, "CancelItem(%s) must remove job", j.id)
	if oldLease != nil {
		qi := j.item
		qi.LeaseID = oldLease
		derr := d.sh.Dequeue(d.ctx, qi, queue.DequeueMatchItemLease())
		require.Error(d.t, derr, "Dequeue with canceled lease %s must fail", j.id)
	}

	d.canceledItem++
	d.logf("CancelItem id=%s hadLease=%v", j.id, oldLease != nil)
}

func (d *rf3FuzzDriver) opCancelGroup() {
	// Pick a run that has at least 1 live item.
	liveByRun := make(map[ulid.ULID]int)
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.state == rf3JobQueued || j.state == rf3JobLeased {
			liveByRun[j.runID] = j.fnIdx
		}
	}
	if len(liveByRun) == 0 {
		d.opEnqueue(true)
		return
	}
	var runList []ulid.ULID
	for r := range liveByRun {
		runList = append(runList, r)
	}
	sort.Slice(runList, func(i, j int) bool { return runList[i].String() < runList[j].String() })
	targetRun := runList[d.rng.IntN(len(runList))]
	fn := d.fns[liveByRun[targetRun]]

	err := d.sh.CancelGroup(d.ctx, targetRun, fn.scope)
	require.NoError(d.t, err, "CancelGroup(%s)", targetRun)

	d.oracleMu.Lock()
	cnt := 0
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.runID == targetRun && (j.state == rf3JobQueued || j.state == rf3JobLeased) {
			j.state = rf3JobCanceled
			j.leaseID = nil
			j.item.LeaseID = nil
			cnt++
		}
	}
	d.oracleMu.Unlock()

	got, err := d.sh.ItemsByRunID(d.ctx, fn.scope, targetRun)
	require.NoError(d.t, err, "ItemsByRunID after CancelGroup(%s)", targetRun)
	require.Empty(d.t, got, "ItemsByRunID must be empty immediately after CancelGroup(%s)", targetRun)

	d.canceledGroup++
	d.logf("CancelGroup run=%s fn=%d canceled=%d", targetRun, liveByRun[targetRun], cnt)
}

// opBulkCancelWithConcurrentLiveArrivals exercises time-window BulkCancel
// concurrently against live EnqueueItem arrivals in the same function, verifying:
//   - Pre-BulkCancel items inside [winStart, winEnd] are canceled (zero resurrection).
//   - Pre-BulkCancel items outside [winStart, winEnd] survive with intact 1-2 KiB payloads.
//   - Post-BulkCancel live arrivals (EVEN inside [winStart, winEnd]!) survive with intact payloads.
//   - Concurrent race-window arrivals inside [winStart, winEnd] either cleanly cancel
//     (enqSeq <= cancelSeq) or survive intact (enqSeq > cancelSeq), while outside-window
//     concurrent arrivals ALWAYS survive intact.
func (d *rf3FuzzDriver) opBulkCancelWithConcurrentLiveArrivals() {
	fnIdx := d.rng.IntN(len(d.fns))
	fn := d.fns[fnIdx]
	now := d.fc.clk.Now()
	nowMS := now.UnixMilli()

	// Create crisp inside-window and outside-window runs so every BulkCancel
	// step exercises BOTH cancellation AND survival across hot & cold tiers!
	winStartMS := nowMS + 5_000
	winEndMS := nowMS + 25_000
	inRunPre := d.makeRun(fnIdx, winStartMS+5_000)
	outRunPre := d.makeRun(fnIdx, winEndMS+20_000)
	inRunConcurrent := d.makeRun(fnIdx, winStartMS+10_000)
	outRunConcurrent := d.makeRun(fnIdx, winEndMS+30_000)
	inRunPost := d.makeRun(fnIdx, winStartMS+15_000)

	enqueueSync := func(run rf3FuzzRun, cold bool, label string) *rf3OracleJob {
		d.jobSeq++
		id := fmt.Sprintf("s%d-bc-%s-%04d", d.seed, label, d.jobSeq)
		tag := fmt.Sprintf("bc-%s-%d", label, d.jobSeq)
		qi, meta := d.buildQueueItem(id, fnIdx, run, tag, 0, queue.KindEdge)
		at := now.Add(time.Duration(d.rng.IntN(200)) * time.Millisecond)
		if cold {
			at = now.Add(time.Duration(50+d.rng.IntN(90)) * time.Second)
		}
		enq, err := d.sh.EnqueueItem(d.ctx, qi, at, queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(d.t, err, "Enqueue %s", id)
		oj := &rf3OracleJob{
			id:         id,
			fnIdx:      fnIdx,
			runID:      run.runID,
			runTSMS:    run.runTSMS,
			state:      rf3JobQueued,
			atMS:       enq.AtMS,
			attempt:    enq.Data.Attempt,
			payload:    meta,
			item:       enq,
			isColdHint: cold,
		}
		d.oracleMu.Lock()
		d.jobs[id] = oj
		d.jobOrder = append(d.jobOrder, id)
		d.oracleMu.Unlock()
		d.enqueued++
		return oj
	}

	// Pre-BulkCancel seeds (hot + cold, inside + outside window).
	preInHot := enqueueSync(inRunPre, false, "prein-h")
	preInCold := enqueueSync(inRunPre, true, "prein-c")
	preOutHot := enqueueSync(outRunPre, false, "preout-h")
	preOutCold := enqueueSync(outRunPre, true, "preout-c")

	// Prepare concurrent live arrival items BEFORE launching goroutines so RNG
	// stays strictly single-goroutine deterministic!
	type concSpec struct {
		qi       queue.QueueItem
		meta     rf3FuzzPayloadMeta
		run      rf3FuzzRun
		at       time.Time
		inWindow bool
		cold     bool
	}
	concSpecs := make([]concSpec, 0, 6)
	for i := range 6 {
		inWin := i%2 == 0
		cold := i >= 3
		run := outRunConcurrent
		lbl := "cout"
		if inWin {
			run = inRunConcurrent
			lbl = "cin"
		}
		d.jobSeq++
		id := fmt.Sprintf("s%d-bc-%s-%04d", d.seed, lbl, d.jobSeq)
		tag := fmt.Sprintf("bc-%s-%d", lbl, d.jobSeq)
		qi, meta := d.buildQueueItem(id, fnIdx, run, tag, 0, queue.KindEdge)
		at := now.Add(time.Duration(i*10) * time.Millisecond)
		if cold {
			at = now.Add(time.Duration(55+i*5) * time.Second)
		}
		concSpecs = append(concSpecs, concSpec{
			qi: qi, meta: meta, run: run, at: at, inWindow: inWin, cold: cold,
		})
	}

	// Race BulkCancel against concurrent EnqueueItem goroutine!
	var (
		wg        sync.WaitGroup
		bcErr     error
		concErrs  = make([]error, len(concSpecs))
		concEnqed = make([]queue.QueueItem, len(concSpecs))
	)
	startGate := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startGate
		bcErr = d.sh.BulkCancel(d.ctx, fn.fnID, time.UnixMilli(winStartMS), time.UnixMilli(winEndMS))
	}()
	go func() {
		defer wg.Done()
		<-startGate
		for i, sp := range concSpecs {
			concEnqed[i], concErrs[i] = d.sh.EnqueueItem(d.ctx, sp.qi, sp.at, queue.EnqueueOpts{PassthroughJobId: true})
		}
	}()
	close(startGate)
	wg.Wait()
	require.NoError(d.t, bcErr, "BulkCancel fn=%d", fnIdx)
	for i, cerr := range concErrs {
		require.NoError(d.t, cerr, "concurrent EnqueueItem %s", concSpecs[i].qi.ID)
	}

	// Update oracle for all pre-existing jobs in fnIdx matching [winStartMS, winEndMS].
	d.oracleMu.Lock()
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.fnIdx == fnIdx && (j.state == rf3JobQueued || j.state == rf3JobLeased) &&
			j.runTSMS >= winStartMS && j.runTSMS <= winEndMS {
			j.state = rf3JobCanceled
			j.leaseID = nil
			j.item.LeaseID = nil
		}
	}
	d.oracleMu.Unlock()

	// Strict assertions on pre-BulkCancel items:
	for _, canceled := range []*rf3OracleJob{preInHot, preInCold} {
		_, err := d.sh.LoadQueueItem(d.ctx, canceled.id)
		require.ErrorIs(d.t, err, queue.ErrQueueItemNotFound,
			"pre-BulkCancel in-window item %s MUST be canceled", canceled.id)
	}
	for _, survivor := range []*rf3OracleJob{preOutHot, preOutCold} {
		loaded, err := d.sh.LoadQueueItem(d.ctx, survivor.id)
		require.NoError(d.t, err, "pre-BulkCancel out-of-window item %s MUST survive", survivor.id)
		verifyRF3FuzzPayload(d.t, *loaded, survivor.payload)
	}

	// Reconcile concurrent race-window arrivals:
	// - Outside-window concurrent arrivals MUST survive!
	// - Inside-window concurrent arrivals linearized either before BulkCancel (canceled)
	//   or after BulkCancel (survived with intact 1-2 KiB payload); lock into oracle.
	concSurvived, concCanceled := 0, 0
	for i, sp := range concSpecs {
		loaded, lerr := d.sh.LoadQueueItem(d.ctx, sp.qi.ID)
		oj := &rf3OracleJob{
			id:         sp.qi.ID,
			fnIdx:      fnIdx,
			runID:      sp.run.runID,
			runTSMS:    sp.run.runTSMS,
			atMS:       concEnqed[i].AtMS,
			attempt:    concEnqed[i].Data.Attempt,
			payload:    sp.meta,
			item:       concEnqed[i],
			isColdHint: sp.cold,
		}
		if !sp.inWindow {
			require.NoError(d.t, lerr, "concurrent out-of-window item %s MUST survive", sp.qi.ID)
			verifyRF3FuzzPayload(d.t, *loaded, sp.meta)
			oj.state = rf3JobQueued
			concSurvived++
		} else if errors.Is(lerr, queue.ErrQueueItemNotFound) {
			oj.state = rf3JobCanceled
			concCanceled++
		} else {
			require.NoError(d.t, lerr, "concurrent in-window item %s unexpected LoadQueueItem err", sp.qi.ID)
			verifyRF3FuzzPayload(d.t, *loaded, sp.meta)
			oj.state = rf3JobQueued
			concSurvived++
		}
		d.oracleMu.Lock()
		d.jobs[oj.id] = oj
		d.jobOrder = append(d.jobOrder, oj.id)
		d.oracleMu.Unlock()
		d.enqueued++
	}

	// Post-BulkCancel live arrivals INSIDE [winStartMS, winEndMS] (strictly enqSeq > cancelSeq)
	// MUST survive in both hot and cold tiers!
	postInHot := enqueueSync(inRunPost, false, "postin-h")
	postInCold := enqueueSync(inRunPost, true, "postin-c")
	for _, post := range []*rf3OracleJob{postInHot, postInCold} {
		loaded, err := d.sh.LoadQueueItem(d.ctx, post.id)
		require.NoError(d.t, err, "post-BulkCancel live arrival %s (enqSeq > cancelSeq) MUST survive", post.id)
		verifyRF3FuzzPayload(d.t, *loaded, post.payload)
	}

	d.bulkCanceled++
	d.logf("BulkCancel fn=%d win=[%d,%d] concSurvived=%d concCanceled=%d",
		fnIdx, winStartMS, winEndMS, concSurvived, concCanceled)
}

func (d *rf3FuzzDriver) opTogglePause() {
	fnIdx := d.rng.IntN(len(d.fns))
	fn := d.fns[fnIdx]
	wasPaused := d.paused[fn.fnID]
	if wasPaused {
		require.NoError(d.t, d.sh.UnpauseFunction(d.ctx, fn.scope), "UnpauseFunction fn=%d", fnIdx)
		d.paused[fn.fnID] = false
	} else {
		require.NoError(d.t, d.sh.PauseFunction(d.ctx, fn.scope), "PauseFunction fn=%d", fnIdx)
		d.paused[fn.fnID] = true
	}
	gotPaused, err := d.sh.IsScopePaused(d.ctx, stqueue.ScopeLevelL4, fn.fnID)
	require.NoError(d.t, err)
	require.Equal(d.t, d.paused[fn.fnID], gotPaused, "IsScopePaused mismatch for fn=%d", fnIdx)
	partInfo, err := d.sh.PartitionByID(d.ctx, fn.scope, fn.fnID.String())
	require.NoError(d.t, err)
	require.Equal(d.t, d.paused[fn.fnID], partInfo.Paused, "PartitionByID.Paused mismatch for fn=%d", fnIdx)
	d.pausedToggles++
	d.logf("TogglePause fn=%d paused=%v", fnIdx, d.paused[fn.fnID])
}

func (d *rf3FuzzDriver) opItemsByRunID() {
	if len(d.runs) == 0 {
		return
	}
	// Check up to 3 runs (mix of live and canceled) via real ItemsByRunID (C7 0x78 prefix seek).
	checks := min(3, len(d.runs))
	for range checks {
		r := d.runs[d.rng.IntN(len(d.runs))]
		fn := d.fns[r.fnIdx]
		d.verifyItemsByRunID(fn.scope, r.runID)
	}
}

func (d *rf3FuzzDriver) verifyItemsByRunID(scope queue.Scope, runID ulid.ULID) {
	got, err := d.sh.ItemsByRunID(d.ctx, scope, runID)
	require.NoError(d.t, err, "ItemsByRunID(%s)", runID)

	want := make(map[string]*rf3OracleJob)
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.runID == runID && (j.state == rf3JobQueued || j.state == rf3JobLeased) {
			want[j.id] = j
		}
	}

	seen := make(map[string]bool, len(got))
	for _, qi := range got {
		require.False(d.t, seen[qi.ID], "ItemsByRunID(%s) returned duplicate %s", runID, qi.ID)
		seen[qi.ID] = true
		oj, ok := want[qi.ID]
		require.True(d.t, ok, "ItemsByRunID(%s) returned unexpected item %s (oracle=%+v)", runID, qi.ID, d.jobs[qi.ID])
		verifyRF3FuzzPayload(d.t, *qi, oj.payload)
		require.Equal(d.t, oj.atMS, qi.AtMS, "ItemsByRunID(%s) item %s AtMS mismatch", runID, qi.ID)
		require.Equal(d.t, oj.attempt, qi.Data.Attempt, "ItemsByRunID(%s) item %s Attempt mismatch", runID, qi.ID)
	}
	require.Equal(d.t, len(want), len(seen),
		"ItemsByRunID(%s) count mismatch: got=%d want=%d", runID, len(seen), len(want))
	outCnt, err := d.sh.OutstandingJobCount(d.ctx, scope, runID)
	require.NoError(d.t, err, "OutstandingJobCount(%s)", runID)
	require.Equal(d.t, len(want), outCnt, "OutstandingJobCount(%s) mismatch", runID)
	d.itemsByRun++
}

func (d *rf3FuzzDriver) opScavengeShortLease() {
	cands := d.pickJobsByState(rf3JobQueued, true)
	if len(cands) == 0 {
		return
	}
	j := cands[d.rng.IntN(len(cands))]
	shortTTL := 1500 * time.Millisecond
	lid, err := d.sh.Lease(d.ctx, j.item, shortTTL, d.fc.clk.Now())
	require.NoError(d.t, err, "short Lease for scavenge %s", j.id)
	require.NotNil(d.t, lid)

	// Advance past shortTTL (far below rf3FuzzLeaseTTL=30m so no other active lease expires).
	d.fc.clk.AdvanceWall(2500 * time.Millisecond)
	_, err = d.sh.Scavenge(d.ctx, 32)
	require.NoError(d.t, err, "Scavenge after short lease expiry")

	// Wait briefly if background leader tick raced, then verify job is back to unleased.
	waitClusterCond(d.t, 5*time.Second, "short lease scavenged back to queued", func() bool {
		loaded, lerr := d.sh.LoadQueueItem(d.ctx, j.id)
		return lerr == nil && loaded.LeaseID == nil
	})
	loaded, err := d.sh.LoadQueueItem(d.ctx, j.id)
	require.NoError(d.t, err)
	verifyRF3FuzzPayload(d.t, *loaded, j.payload)
	require.Nil(d.t, loaded.LeaseID)
	require.GreaterOrEqual(d.t, loaded.ScavengeCount, 1)

	d.oracleMu.Lock()
	j.state = rf3JobQueued
	j.leaseID = nil
	j.atMS = loaded.AtMS
	j.item = *loaded
	j.isColdHint = false
	d.oracleMu.Unlock()
	d.scavenged++
	d.logf("Scavenge id=%s scavengeCount=%d", j.id, loaded.ScavengeCount)
}

// -----------------------------------------------------------------------------
// Adversarial Cluster Faults (Failovers, Moves, Crashes/Restarts, Checkpoints/GC)
// -----------------------------------------------------------------------------

func (d *rf3FuzzDriver) faultPlannedTransferPrimary() {
	tbl := d.fc.coord.Table()
	sid := tbl.QueueShardIDs[d.rng.IntN(len(tbl.QueueShardIDs))]
	sr, ok := tbl.Shard(sid)
	require.True(d.t, ok)

	var followers []string
	for _, nid := range sr.InSync {
		if nid != sr.Primary {
			followers = append(followers, nid)
		}
	}
	if len(followers) == 0 {
		return
	}
	target := followers[d.rng.IntN(len(followers))]
	oldTerm := sr.Term
	oldPrim := sr.Primary

	err := d.fc.node(oldPrim).SendTransferPrimary(d.ctx, oldPrim, sid, target, oldTerm)
	require.NoError(d.t, err, "SendTransferPrimary shard=%d %s->%s", sid, oldPrim, target)

	waitClusterCond(d.t, 10*time.Second, "planned primary transfer committed", func() bool {
		cur, exists := d.fc.coord.Table().Shard(sid)
		if !exists || cur.Primary != target || cur.Term <= oldTerm || cur.MinCommittedTerm < cur.Term {
			return false
		}
		pn := d.fc.node(target)
		if pn == nil {
			return false
		}
		rep := pn.Replica(sid)
		qg := pn.QueueGroup(sid)
		return rep != nil && rep.IsOpen() && rep.Mode() == cluster.ModePrimary &&
			qg != nil && !qg.IsFenced() && qg.Role() == queueengine.RolePrimary
	})
	_, _ = d.fc.client.RefreshTable(d.ctx)

	d.plannedFOs++
	d.logf("FaultPlannedTransfer shard=%d %s->%s", sid, oldPrim, target)
}

func (d *rf3FuzzDriver) faultForcedFailoverAndRestart() {
	tbl := d.fc.coord.Table()
	sid := tbl.QueueShardIDs[d.rng.IntN(len(tbl.QueueShardIDs))]
	sr, ok := tbl.Shard(sid)
	require.True(d.t, ok)
	victim := sr.Primary

	d.logf("FaultForcedFailover crashing primary=%s (of shard=%d)", victim, sid)
	d.fc.crashNode(victim)

	// Controller detects NodeDeadAfter (~300ms) and promotes a surviving follower.
	d.fc.waitAllShardsHavePrimary(15*time.Second, victim, "surviving followers promoted after primary crash")
	_, _ = d.fc.client.RefreshTable(d.ctx)

	// Drive real ssqueue workload while cluster runs degraded at RF=2!
	d.opEnqueue(true)
	d.opEnqueue(false)
	d.opItemsByRunID()
	if len(d.pickJobsByState(rf3JobQueued, true)) > 0 {
		d.opLease()
	}

	// Restart crashed node on its surviving disk DataDir and wait for full RF=3 rejoin!
	d.fc.restartNode(victim)
	d.fc.waitAllRF3Healthy(15*time.Second, "crashed primary restarted and rejoined RF3")
	_, _ = d.fc.client.RefreshTable(d.ctx)

	d.forcedFOs++
	d.logf("FaultForcedFailover recovered node=%s back to RF3", victim)
}

func (d *rf3FuzzDriver) faultFollowerCrashAndRestart() {
	tbl := d.fc.coord.Table()
	sid := tbl.QueueShardIDs[d.rng.IntN(len(tbl.QueueShardIDs))]
	sr, ok := tbl.Shard(sid)
	require.True(d.t, ok)
	var followers []string
	for _, nid := range sr.InSync {
		if nid != sr.Primary {
			followers = append(followers, nid)
		}
	}
	if len(followers) == 0 {
		return
	}
	victim := followers[d.rng.IntN(len(followers))]
	d.logf("FaultFollowerCrash stopping node=%s", victim)
	d.fc.crashNode(victim)

	// In case victim was primary of another shard (e.g. KV or other Queue shard),
	// wait for all shards to have a healthy primary before issuing RF=2 ops.
	d.fc.waitAllShardsHavePrimary(15*time.Second, victim, "shards healthy after follower crash")
	_, _ = d.fc.client.RefreshTable(d.ctx)

	// Perform mutations + checkpoint on survivors so restarted node exercises real
	// WAL/snapshot catchup and Single-Cut recovery.
	d.opEnqueue(true)
	d.opEnqueue(false)
	d.opRequeue()
	d.runCheckpointsAndGCOnLiveNodes()

	d.fc.restartNode(victim)
	d.fc.waitAllRF3Healthy(15*time.Second, "restarted follower rejoined RF3")
	_, _ = d.fc.client.RefreshTable(d.ctx)

	d.followerCrash++
	d.logf("FaultFollowerCrash recovered node=%s back to RF3", victim)
}

func (d *rf3FuzzDriver) faultLivePartitionMove() {
	tbl := d.fc.coord.Table()
	require.Len(d.t, tbl.QueueShardIDs, 2)

	// Pick a Queue partition deterministically and move it to the OTHER Queue v2 shard group!
	partIDs := make([]partition.PartitionID, 0, len(tbl.Partitions))
	for pid, row := range tbl.Partitions {
		if slices.Contains(tbl.QueueShardIDs, row.OwnerGroupID) {
			partIDs = append(partIDs, pid)
		}
	}
	slices.Sort(partIDs)
	require.NotEmpty(d.t, partIDs, "no Queue partitions found in table")
	partID := partIDs[d.rng.IntN(len(partIDs))]
	rowBefore, ok := tbl.Partition(partID)
	require.True(d.t, ok)
	srcGroup := rowBefore.OwnerGroupID
	dstGroup := tbl.QueueShardIDs[0]
	if dstGroup == srcGroup {
		dstGroup = tbl.QueueShardIDs[1]
	}

	health := cluster.NewControllerPartitionHealth(d.fc.ctrl)
	waitClusterCond(d.t, 10*time.Second, "both queue groups healthy for partition move", func() bool {
		cur := d.fc.coord.Table()
		return health.IsGroupHealthyTarget(cur, srcGroup) && health.IsGroupHealthyTarget(cur, dstGroup)
	})

	// Pre-build 4 realistic 1-2 KiB jobs to enqueue concurrently via ssqueue.Shard
	// during the live 7-step partition move (testing routing + retry safety).
	targetFnIdx := d.rng.IntN(len(d.fns))
	for i, fn := range d.fns {
		if p, _, found := tbl.RouteQueueGroupPartition([16]byte(fn.fnID)); found && p.PartitionID == partID {
			targetFnIdx = i
			break
		}
	}
	moveRun := d.makeRun(targetFnIdx, d.fc.clk.NowMS())
	type moveJobSpec struct {
		qi   queue.QueueItem
		meta rf3FuzzPayloadMeta
		at   time.Time
		cold bool
	}
	moveSpecs := make([]moveJobSpec, 0, 4)
	for i := range 4 {
		d.jobSeq++
		id := fmt.Sprintf("s%d-mv-%04d", d.seed, d.jobSeq)
		tag := fmt.Sprintf("mv-%d", d.jobSeq)
		qi, meta := d.buildQueueItem(id, targetFnIdx, moveRun, tag, 0, queue.KindEdge)
		cold := i%2 == 1
		at := d.fc.clk.Now().Add(time.Duration(i*5) * time.Millisecond)
		if cold {
			at = d.fc.clk.Now().Add(time.Duration(60+i*10) * time.Second)
		}
		moveSpecs = append(moveSpecs, moveJobSpec{qi: qi, meta: meta, at: at, cold: cold})
	}

	// Launch concurrent adapter calls during the live partition move!
	moveDoneCh := make(chan struct{})
	loadErrCh := make(chan error, 1)
	enqResults := make([]queue.QueueItem, len(moveSpecs))
	go func() {
		fn := d.fns[targetFnIdx]
		for i, sp := range moveSpecs {
			var committed bool
			for attempt := range 40 {
				res, eErr := d.sh.EnqueueItem(d.ctx, sp.qi, sp.at, queue.EnqueueOpts{PassthroughJobId: true})
				if eErr == nil {
					enqResults[i] = res
					committed = true
					break
				}
				if attempt > 0 && errors.Is(eErr, queue.ErrQueueItemExists) {
					loaded, lerr := d.sh.LoadQueueItem(d.ctx, sp.qi.ID)
					if lerr == nil {
						enqResults[i] = *loaded
						committed = true
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
			}
			if !committed {
				loadErrCh <- fmt.Errorf("concurrent move enqueue %s failed after retries", sp.qi.ID)
				return
			}
			// Interleave real ItemsByRunID read during migration.
			_, _ = d.sh.ItemsByRunID(d.ctx, fn.scope, moveRun.runID)
		}
		<-moveDoneCh
		loadErrCh <- nil
	}()

	orch := cluster.NewPartitionMoveOrchestrator(
		d.fc.coord,
		cluster.NewTransportPartitionMoveClient(d.fc.coord.Table, d.fc.mt.Client("mem://rf3-move-orch")),
		health,
		cluster.PartitionMoveConfig{
			SnapChunkBytes: 32 << 10,
			TailFetchBytes: 64 << 10,
		},
	)

	waitClusterCond(d.t, 10*time.Second, "CmdPartitionStartMigration accepted", func() bool {
		curRow, exists := d.fc.coord.Table().Partition(partID)
		if !exists {
			return false
		}
		_, err := d.fc.coord.Propose(d.ctx, cluster.Command{
			Type:                   cluster.CmdPartitionStartMigration,
			PartitionID:            partID,
			ExpectedOwnershipEpoch: curRow.OwnershipEpoch,
			TargetGroupID:          dstGroup,
		})
		return err == nil
	})

	moved := false
	for step := range 200 {
		done, stepErr := orch.StepPartitionMove(d.ctx, uint64(step+1), d.fc.coord.Table(), partID)
		if stepErr != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if done {
			moved = true
			break
		}
	}
	close(moveDoneCh)
	require.NoError(d.t, <-loadErrCh)
	require.True(d.t, moved, "PartitionMove part=%d %d->%d must complete", partID, srcGroup, dstGroup)

	finalTbl := d.fc.coord.Table()
	for _, nid := range d.fc.nodeOrder {
		if n := d.fc.node(nid); n != nil {
			require.NoError(d.t, n.ReconcileTable(d.ctx, finalTbl))
		}
	}
	_, _ = d.fc.client.RefreshTable(d.ctx)

	// Record all concurrently-enqueued move jobs into the oracle and verify intact payloads!
	for _, sp := range moveSpecs {
		loaded, err := d.sh.LoadQueueItem(d.ctx, sp.qi.ID)
		require.NoError(d.t, err, "post-move LoadQueueItem(%s)", sp.qi.ID)
		verifyRF3FuzzPayload(d.t, *loaded, sp.meta)
		d.oracleMu.Lock()
		d.jobs[sp.qi.ID] = &rf3OracleJob{
			id:         sp.qi.ID,
			fnIdx:      targetFnIdx,
			runID:      moveRun.runID,
			runTSMS:    moveRun.runTSMS,
			state:      rf3JobQueued,
			atMS:       loaded.AtMS,
			attempt:    loaded.Data.Attempt,
			payload:    sp.meta,
			item:       *loaded,
			isColdHint: sp.cold,
		}
		d.jobOrder = append(d.jobOrder, sp.qi.ID)
		d.oracleMu.Unlock()
		d.enqueued++
	}

	d.partMoves++
	d.logf("FaultPartitionMove part=%d %d->%d epoch=%d", partID, srcGroup, dstGroup, rowBefore.OwnershipEpoch+1)
}

func (d *rf3FuzzDriver) runCheckpointsAndGCOnLiveNodes() {
	tbl := d.fc.coord.Table()
	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}
	for _, nid := range d.fc.nodeOrder {
		n := d.fc.node(nid)
		if n == nil {
			continue
		}
		nodeID := nid
		node := n
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, sid := range tbl.QueueShardIDs {
				qg := node.QueueGroup(sid)
				if qg == nil {
					continue
				}
				if err := qg.FlushPendingReplicatedContext(d.ctx); err != nil {
					recordErr(fmt.Errorf("FlushPendingReplicatedContext node=%s shard=%d: %w", nodeID, sid, err))
					return
				}
				if _, err := qg.Checkpoint(d.ctx); err != nil {
					recordErr(fmt.Errorf("Checkpoint node=%s shard=%d: %w", nodeID, sid, err))
					return
				}
				if _, err := qg.RunColdGC(d.ctx, time.Nanosecond); err != nil {
					recordErr(fmt.Errorf("RunColdGC node=%s shard=%d: %w", nodeID, sid, err))
					return
				}
			}
		}()
	}
	wg.Wait()
	require.NoError(d.t, firstErr)
	d.ckptsAndGCs++
	d.logf("Checkpoint+ColdGC all live nodes")
}

func (d *rf3FuzzDriver) allReplicasAtZeroPostDrainBaseline() bool {
	tbl := d.fc.coord.Table()
	for _, sid := range tbl.QueueShardIDs {
		for _, nid := range d.fc.nodeOrder {
			n := d.fc.node(nid)
			if n == nil {
				return false
			}
			qg := n.QueueGroup(sid)
			if qg == nil {
				return false
			}
			for _, part := range qg.AllPartitions() {
				if part.PendingCutSize() != 0 {
					return false
				}
			}
			m := qg.MetricsSnapshot()
			if m.ColdLogActiveSegments != 0 || m.ColdLogSealedSegments != 0 || m.ColdLogDiskBytes != 0 {
				return false
			}
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// RF3 Option C Parity + Oracle Cross-Check
// -----------------------------------------------------------------------------

func (d *rf3FuzzDriver) verifyRF3ParityAndOracle(label string) {
	d.fc.waitAllRF3Healthy(15*time.Second, "RF3 healthy before parity check: "+label)
	tbl := d.fc.coord.Table()

	totalQueuedInStore := 0
	totalLeasedInStore := 0
	storeQueuedByKey := make(map[stqueue.ItemKey]queueengine.LogicalItemSnapshot)
	storeLeasedByKey := make(map[stqueue.ItemKey]queueengine.LogicalLeaseSnapshot)
	storePausedL4 := make(map[uuid.UUID]bool)

	queuePartIDs := make([]partition.PartitionID, 0, len(tbl.Partitions))
	for pid, row := range tbl.Partitions {
		if slices.Contains(tbl.QueueShardIDs, row.OwnerGroupID) {
			queuePartIDs = append(queuePartIDs, pid)
		}
	}
	slices.Sort(queuePartIDs)

	for _, pid := range queuePartIDs {
		partRow, ok := tbl.Partition(pid)
		require.True(d.t, ok)
		sid := partRow.OwnerGroupID
		sr, ok := tbl.Shard(sid)
		require.True(d.t, ok, "shard %d missing for part %d", sid, partRow.PartitionID)
		require.Len(d.t, sr.InSync, 3, "expected 3 InSync replicas for shard %d", sid)

		// Capture matched-AppliedSeq snapshots across Primary + both Followers.
		// Retry briefly if a background QueueLeaderLoop tick advances AppliedSeq
		// between primary and follower snapshot calls.
		var (
			priSnap   queueengine.LogicalStateSnapshot
			folSnaps  []queueengine.LogicalStateSnapshot
			folIDs    []string
			matchedOK bool
		)
		for attempt := range 25 {
			priNode := d.fc.node(sr.Primary)
			require.NotNil(d.t, priNode)
			priQG := priNode.QueueGroup(sid)
			require.NotNil(d.t, priQG)
			require.NoError(d.t, priQG.FlushPendingReplicatedContext(d.ctx))
			targetLSN := priQG.EngineAppliedLSN()

			folIDs = folIDs[:0]
			for _, nid := range sr.InSync {
				if nid != sr.Primary {
					folIDs = append(folIDs, nid)
				}
			}
			slices.Sort(folIDs)

			// Wait for followers to apply up to targetLSN.
			waitClusterCond(d.t, 10*time.Second, fmt.Sprintf("followers catch up shard=%d LSN=%d", sid, targetLSN), func() bool {
				for _, fid := range folIDs {
					fn := d.fc.node(fid)
					if fn == nil {
						return false
					}
					fqg := fn.QueueGroup(sid)
					if fqg == nil {
						return false
					}
					if fqg.CommittedLSN() < targetLSN {
						return false
					}
					_ = fqg.FlushPendingReplicatedContext(d.ctx)
					if fqg.EngineAppliedLSN() < targetLSN {
						return false
					}
				}
				return true
			})

			var err error
			priSnap, err = priQG.SnapshotLogicalState(d.ctx, partRow.PartitionID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
			require.NoError(d.t, err, "Primary SnapshotLogicalState shard=%d part=%d", sid, partRow.PartitionID)

			folSnaps = folSnaps[:0]
			allSeqMatch := true
			for _, fid := range folIDs {
				fqg := d.fc.node(fid).QueueGroup(sid)
				require.NoError(d.t, fqg.FlushPendingReplicatedContext(d.ctx))
				fs, ferr := fqg.SnapshotLogicalState(d.ctx, partRow.PartitionID, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
				require.NoError(d.t, ferr, "Follower %s SnapshotLogicalState shard=%d part=%d", fid, sid, partRow.PartitionID)
				if fs.AppliedSeq != priSnap.AppliedSeq {
					allSeqMatch = false
				}
				folSnaps = append(folSnaps, fs)
			}
			if allSeqMatch {
				matchedOK = true
				break
			}
			if attempt < 24 {
				time.Sleep(10 * time.Millisecond)
			}
		}
		require.True(d.t, matchedOK, "RF3 replicas failed to align AppliedSeq for part=%d (%s)", partRow.PartitionID, label)

		// Option C exact logical parity across Primary + both Followers!
		for i, fid := range folIDs {
			diffs := queueengine.CompareLogicalState(priSnap, folSnaps[i])
			require.Empty(d.t, diffs,
				"RF3 Option C parity drift [%s] shard=%d part=%d primary=%s vs follower=%s:\n%s",
				label, sid, partRow.PartitionID, sr.Primary, fid, strings.Join(diffs, "\n"))
		}

		// Assert zero storage health anomalies on all 3 replicas.
		for _, nid := range sr.InSync {
			m := d.fc.node(nid).QueueGroup(sid).MetricsSnapshot()
			require.False(d.t, m.ColdLogHalted, "node %s shard %d ColdLogHalted: %s", nid, sid, m.ColdLogHaltErr)
			require.Zero(d.t, m.ApplyErrorsTotal, "node %s shard %d ApplyErrorsTotal", nid, sid)
			require.Zero(d.t, m.ColdSegmentMissingTotal, "node %s shard %d ColdSegmentMissingTotal", nid, sid)
			require.Zero(d.t, m.ReplicaDigestMismatchesTotal, "node %s shard %d ReplicaDigestMismatchesTotal", nid, sid)
		}

		totalQueuedInStore += len(priSnap.Items)
		totalLeasedInStore += len(priSnap.Leases)
		for _, it := range priSnap.Items {
			_, dup := storeQueuedByKey[it.ItemKey]
			require.False(d.t, dup, "duplicate queued ItemKey %x across partitions (%s)", it.ItemKey, label)
			storeQueuedByKey[it.ItemKey] = it
		}
		for _, l := range priSnap.Leases {
			_, dup := storeLeasedByKey[l.ItemKey]
			require.False(d.t, dup, "duplicate leased ItemKey %x across partitions (%s)", l.ItemKey, label)
			storeLeasedByKey[l.ItemKey] = l
		}
		for _, sp := range priSnap.ScopePauses {
			if sp.Level == stqueue.ScopeLevelL4 && sp.Paused {
				storePausedL4[uuid.UUID(sp.ScopeID)] = true
			}
		}
	}

	// Cross-check logical snapshot directly against our independent Go Reference Oracle!
	wantQueued := 0
	wantLeased := 0
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		key := ssqueue.ItemIDHash(j.id)
		switch j.state {
		case rf3JobQueued:
			wantQueued++
			got, ok := storeQueuedByKey[key]
			require.True(d.t, ok, "[%s] oracle queued job %s missing from RF3 logical state", label, j.id)
			require.Equal(d.t, j.atMS, got.AtMS, "[%s] job %s AtMS mismatch", label, j.id)
			require.Equal(d.t, uint32(j.attempt), got.Attempt, "[%s] job %s Attempt mismatch", label, j.id)
			_, alsoLeased := storeLeasedByKey[key]
			require.False(d.t, alsoLeased, "[%s] queued job %s must not also be leased", label, j.id)
		case rf3JobLeased:
			wantLeased++
			got, ok := storeLeasedByKey[key]
			require.True(d.t, ok, "[%s] oracle leased job %s missing from RF3 logical state", label, j.id)
			require.Equal(d.t, j.atMS, got.AtMS, "[%s] leased job %s AtMS mismatch", label, j.id)
			require.Equal(d.t, uint32(j.attempt), got.Attempt, "[%s] leased job %s Attempt mismatch", label, j.id)
			_, alsoQueued := storeQueuedByKey[key]
			require.False(d.t, alsoQueued, "[%s] leased job %s must not also appear queued", label, j.id)
		case rf3JobAcked, rf3JobCanceled:
			_, inQ := storeQueuedByKey[key]
			_, inL := storeLeasedByKey[key]
			require.False(d.t, inQ, "[%s] acked/canceled job %s resurrected in queued state", label, j.id)
			require.False(d.t, inL, "[%s] acked/canceled job %s resurrected in leased state", label, j.id)
		}
	}
	require.Equal(d.t, wantQueued, totalQueuedInStore, "[%s] total queued count mismatch", label)
	require.Equal(d.t, wantLeased, totalLeasedInStore, "[%s] total leased count mismatch", label)

	for _, fn := range d.fns {
		require.Equal(d.t, d.paused[fn.fnID], storePausedL4[fn.fnID],
			"[%s] pause state mismatch for fn=%s", label, fn.fnID)
	}

	d.parityChecks++
	d.logf("RF3ParityOK label=%s queued=%d leased=%d", label, totalQueuedInStore, totalLeasedInStore)
}

// -----------------------------------------------------------------------------
// End-of-Seed Drain & Resource-Return Gate (Rule #2 & #7)
// -----------------------------------------------------------------------------

func (d *rf3FuzzDriver) drainAndAssertResourceReturn() {
	d.logf("=== End-of-seed drain starting ===")

	// 1. Unpause all functions via real adapter API.
	for _, fn := range d.fns {
		if d.paused[fn.fnID] {
			require.NoError(d.t, d.sh.UnpauseFunction(d.ctx, fn.scope))
			d.paused[fn.fnID] = false
		}
	}

	// 2. Dequeue all currently leased jobs via real ssqueue Dequeue (verifying every
	//    active lease survived all failovers, partition moves, crashes, and checkpoints).
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.state != rf3JobLeased {
			continue
		}
		loaded, err := d.sh.LoadQueueItem(d.ctx, j.id)
		require.NoError(d.t, err, "drain LoadQueueItem leased(%s)", j.id)
		verifyRF3FuzzPayload(d.t, *loaded, j.payload)

		qi := j.item
		qi.LeaseID = j.leaseID
		require.NoError(d.t, d.sh.Dequeue(d.ctx, qi, queue.DequeueMatchItemLease()),
			"drain Dequeue leased(%s)", j.id)
		j.state = rf3JobAcked
		j.leaseID = nil
		d.dequeued++
	}

	// 3. Advance clock past all far-future scheduled deadlines (cold items become due)
	//    and drain 100% of remaining live jobs via real ssqueue Lease + Dequeue!
	d.fc.clk.AdvanceWall(15 * time.Minute)

	drainedQueued := 0
	for _, id := range d.jobOrder {
		j := d.jobs[id]
		if j.state != rf3JobQueued {
			continue
		}
		lid, err := d.sh.Lease(d.ctx, j.item, rf3FuzzLeaseTTL, d.fc.clk.Now())
		require.NoError(d.t, err, "drain Lease(%s) coldHint=%v", j.id, j.isColdHint)
		require.NotNil(d.t, lid)

		loaded, err := d.sh.LoadQueueItem(d.ctx, j.id)
		require.NoError(d.t, err, "drain LoadQueueItem(%s)", j.id)
		verifyRF3FuzzPayload(d.t, *loaded, j.payload)
		require.Equal(d.t, j.attempt, loaded.Data.Attempt)

		loaded.LeaseID = lid
		require.NoError(d.t, d.sh.Dequeue(d.ctx, *loaded, queue.DequeueMatchItemLease()),
			"drain Dequeue(%s)", j.id)
		j.state = rf3JobAcked
		j.leaseID = nil
		drainedQueued++
		d.leased++
		d.dequeued++
	}
	d.logf("Drained %d remaining queued jobs via real ssqueue Lease+Dequeue", drainedQueued)

	// 4. Verify real adapter readers report empty across every function & run.
	for _, fn := range d.fns {
		qp := &queue.QueuePartition{
			ID:         fn.fnID.String(),
			AccountID:  fn.acctID,
			EnvID:      &fn.envID,
			FunctionID: &fn.fnID,
		}
		peeked, err := d.sh.Peek(d.ctx, qp, time.Time{}, 100)
		require.NoError(d.t, err)
		require.Empty(d.t, peeked, "Peek must be empty after drain for fn=%s", fn.fnID)
	}
	for _, r := range d.runs {
		items, err := d.sh.ItemsByRunID(d.ctx, d.fns[r.fnIdx].scope, r.runID)
		require.NoError(d.t, err)
		require.Empty(d.t, items, "ItemsByRunID must be empty after drain for run=%s", r.runID)
	}

	// 5. Run production Checkpoints + Cold GC passes across ALL 3 replicas of every
	//    Queue v2 shard group so Single-Cut overlays commit, windowed BulkCancels
	//    sweep (C6), and drained coldlog segments seal and recycle back to baseline!
	d.fc.waitAllRF3Healthy(15*time.Second, "RF3 healthy before post-drain GC")
	for pass := range 4 {
		time.Sleep(2 * time.Millisecond)
		d.runCheckpointsAndGCOnLiveNodes()
		d.logf("Post-drain Checkpoint+GC pass %d complete", pass+1)
		if d.allReplicasAtZeroPostDrainBaseline() {
			break
		}
	}

	// 6. Final RF3 Option C parity check (must show 0 items, 0 leases, 0 pauses,
	//    identical empty logical state across Primary + both Followers).
	d.verifyRF3ParityAndOracle("post-drain")

	// 7. Assert exact post-drain resource return across ALL 3 replicas of EVERY partition!
	st, err := d.sh.Client().Stats(d.ctx)
	require.NoError(d.t, err)
	require.Zero(d.t, st.BacklogSize, "client Stats.BacklogSize must be 0 after drain")
	require.Zero(d.t, st.InProgCount, "client Stats.InProgCount must be 0 after drain")
	require.Zero(d.t, st.HotItemCount, "client Stats.HotItemCount must be 0 after drain")
	require.Zero(d.t, st.ColdItemCount, "client Stats.ColdItemCount must be 0 after drain")

	tbl := d.fc.coord.Table()
	for _, sid := range tbl.QueueShardIDs {
		for _, nid := range d.fc.nodeOrder {
			n := d.fc.node(nid)
			require.NotNil(d.t, n)
			qg := n.QueueGroup(sid)
			require.NotNil(d.t, qg)

			for _, part := range qg.AllPartitions() {
				ps := part.Stats()
				require.Zero(d.t, ps.HotItems, "node=%s shard=%d part=%d HotItems", nid, sid, part.PartitionID())
				require.Zero(d.t, ps.ColdItems, "node=%s shard=%d part=%d ColdItems", nid, sid, part.PartitionID())
				require.Zero(d.t, ps.InProgItems, "node=%s shard=%d part=%d InProgItems", nid, sid, part.PartitionID())
				require.Zero(d.t, ps.ProvisionalItems, "node=%s shard=%d part=%d ProvisionalItems", nid, sid, part.PartitionID())
				require.Zero(d.t, part.PendingCutSize(), "node=%s shard=%d part=%d PendingCutSize must be 0 after drain+checkpoint+GC",
					nid, sid, part.PartitionID())
			}

			m := qg.MetricsSnapshot()
			require.False(d.t, m.ColdLogHalted, "node=%s shard=%d ColdLogHalted: %s", nid, sid, m.ColdLogHaltErr)
			require.Zero(d.t, m.ApplyErrorsTotal, "node=%s shard=%d ApplyErrorsTotal", nid, sid)
			require.Zero(d.t, m.ColdSegmentMissingTotal, "node=%s shard=%d ColdSegmentMissingTotal", nid, sid)
			require.Zero(d.t, m.ReplicaDigestMismatchesTotal, "node=%s shard=%d ReplicaDigestMismatchesTotal", nid, sid)
			require.Zero(d.t, m.ColdLogActiveSegments, "node=%s shard=%d ColdLogActiveSegments must return to baseline 0", nid, sid)
			require.Zero(d.t, m.ColdLogSealedSegments, "node=%s shard=%d ColdLogSealedSegments must return to baseline 0", nid, sid)
			require.Zero(d.t, m.ColdLogDiskBytes, "node=%s shard=%d ColdLogDiskBytes must return to baseline 0", nid, sid)
		}
	}
}

// -----------------------------------------------------------------------------
// Entrypoint: Always-on Deterministic Multi-Seed RF3 Differential Fuzzer
// -----------------------------------------------------------------------------

// TestSSQueue_RF3DifferentialFuzzer drives a real 3-node RF3 Queue v2 cluster
// exclusively through the real adapters/ssqueue production client API with
// realistic 1-2 KiB JSON payloads, A5 cross-pointer duplicate IDs, time-window
// BulkCancel with concurrent live arrivals, Pause/Unpause, ItemsByRunID, and
// interleaved planned/forced failovers, live partition moves, replica crashes &
// restarts, and checkpoints + GC ticks, asserting exact Reference Oracle
// equivalence, RF3 Option C logical parity across all 3 replicas, and full
// post-drain resource return.
//
// Env knobs:
//   - SSQUEUE_RF3_FUZZ_SEEDS (default 2)
//   - SSQUEUE_RF3_FUZZ_STEPS (default 56)
//   - SSQUEUE_RF3_FUZZ_SEED  (optional single seed replay)
//   - SSQUEUE_RF3_FUZZ_TRACE=1
func TestSSQueue_RF3DifferentialFuzzer(t *testing.T) {
	numSeeds := ssqueueRF3FuzzEnvInt("SSQUEUE_RF3_FUZZ_SEEDS", defaultSSQueueRF3FuzzSeeds)
	numSteps := ssqueueRF3FuzzEnvInt("SSQUEUE_RF3_FUZZ_STEPS", defaultSSQueueRF3FuzzSteps)
	trace := ssqueueRF3FuzzTraceEnabled()

	var seeds []uint64
	if raw := strings.TrimSpace(os.Getenv("SSQUEUE_RF3_FUZZ_SEED")); raw != "" {
		s, err := strconv.ParseUint(raw, 10, 64)
		require.NoError(t, err, "invalid SSQUEUE_RF3_FUZZ_SEED")
		seeds = []uint64{s}
	} else {
		seeds = make([]uint64, numSeeds)
		for i := range numSeeds {
			seeds[i] = uint64(20261222 + i*9973)
		}
	}

	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			runSSQueueRF3FuzzSeed(t, seed, numSteps, trace)
		})
	}
}

func rf3FuzzUUID(rng *rand.Rand) uuid.UUID {
	var u uuid.UUID
	binary.LittleEndian.PutUint64(u[0:8], rng.Uint64())
	binary.LittleEndian.PutUint64(u[8:16], rng.Uint64())
	u[6] = (u[6] & 0x0f) | 0x40 // version 4
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 4122 variant
	return u
}

func runSSQueueRF3FuzzSeed(t *testing.T, seed uint64, numSteps int, trace bool) {
	fc := newRF3FuzzCluster(t, seed)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	tbl := fc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 2)

	// Build 2 accounts, 2 envs, 4 functions spanning both Queue v2 shard groups / partitions.
	// Derive UUIDs deterministically from rng so SSQUEUE_RF3_FUZZ_SEED replays are bit-for-bit reproducible.
	accts := []uuid.UUID{rf3FuzzUUID(rng), rf3FuzzUUID(rng)}
	envs := []uuid.UUID{rf3FuzzUUID(rng), rf3FuzzUUID(rng)}
	apps := []uuid.UUID{rf3FuzzUUID(rng), rf3FuzzUUID(rng)}
	bucketCounts := make(map[uuid.UUID]*atomic.Uint32, len(accts))
	for i, a := range accts {
		v := &atomic.Uint32{}
		v.Store(uint32(4 * (i + 1))) // acct0=4 buckets, acct1=8 buckets
		bucketCounts[a] = v
	}

	fns := make([]rf3FuzzFn, 0, 4)
	for i := range 4 {
		targetShard := tbl.QueueShardIDs[i%len(tbl.QueueShardIDs)]
		fnID := findUUIDForQueueShard(t, tbl, targetShard, seed+uint64(i+1)*0x101)
		acct := accts[i%len(accts)]
		env := envs[i%len(envs)]
		app := apps[i%len(apps)]
		fns = append(fns, rf3FuzzFn{
			acctID: acct,
			envID:  env,
			appID:  app,
			fnID:   fnID,
			scope:  queue.Scope{AccountID: acct, EnvID: env, FunctionID: fnID},
		})
	}

	sh, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(fc.client),
		ssqueue.NewClusterKVBackend(fc.client),
		ssqueue.WithName(fmt.Sprintf("ssqueue-rf3-fuzz-%d", seed)),
		ssqueue.WithClientID(fmt.Sprintf("worker-rf3-fuzz-%d", seed)),
		ssqueue.WithClock(fc.clk),
		ssqueue.WithLeaseTTL(rf3FuzzLeaseTTL),
		ssqueue.WithBucketCountFunc(func(_ context.Context, scope stqueue.ScopePath, _ queue.QueueItem) uint32 {
			if bc, ok := bucketCounts[uuid.UUID(scope.L1)]; ok {
				return bc.Load()
			}
			return 0
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	d := &rf3FuzzDriver{
		t:            t,
		ctx:          ctx,
		seed:         seed,
		rng:          rng,
		trace:        trace,
		fc:           fc,
		sh:           sh,
		bucketCounts: bucketCounts,
		fns:          fns,
		jobs:         make(map[string]*rf3OracleJob),
		paused:       make(map[uuid.UUID]bool),
	}

	// Seed initial hot + cold backlog across all 4 functions before stepping.
	for i := range 8 {
		d.opEnqueue(i%2 == 1)
	}

	// Schedule guaranteed fault milestones across every seed so every seed
	// exercises planned transfer, forced failover+restart, follower crash+restart,
	// live partition move (+ bounce-back!), BulkCancel w/ concurrent arrivals,
	// scavenge, and checkpoints+GC ticks!
	milestoneStep := func(fracNum, fracDen int) int {
		s := (numSteps * fracNum) / fracDen
		if s < 1 {
			s = 1
		}
		if s >= numSteps {
			s = numSteps - 1
		}
		return s
	}
	stepPlannedFO := milestoneStep(1, 7)
	stepBulkCancel := milestoneStep(2, 7)
	stepPartMove1 := milestoneStep(3, 7)
	stepForcedFO := milestoneStep(4, 7)
	stepFollowerCrash := milestoneStep(5, 7)
	stepPartMove2 := milestoneStep(6, 7)

	for step := range numSteps {
		switch step {
		case stepPlannedFO:
			d.faultPlannedTransferPrimary()
			d.verifyRF3ParityAndOracle(fmt.Sprintf("step-%d-planned-fo", step))
		case stepBulkCancel:
			d.opBulkCancelWithConcurrentLiveArrivals()
			d.runCheckpointsAndGCOnLiveNodes()
			d.verifyRF3ParityAndOracle(fmt.Sprintf("step-%d-bulk-cancel", step))
		case stepPartMove1:
			// Ensure at least 1 active lease exists across the live partition move!
			if len(d.pickJobsByState(rf3JobLeased, false)) == 0 {
				d.opLease()
			}
			d.faultLivePartitionMove()
			d.verifyRF3ParityAndOracle(fmt.Sprintf("step-%d-move1", step))
		case stepForcedFO:
			d.faultForcedFailoverAndRestart()
			d.verifyRF3ParityAndOracle(fmt.Sprintf("step-%d-forced-fo", step))
		case stepFollowerCrash:
			d.faultFollowerCrashAndRestart()
			d.verifyRF3ParityAndOracle(fmt.Sprintf("step-%d-follower-crash", step))
		case stepPartMove2:
			d.faultLivePartitionMove()
			d.runCheckpointsAndGCOnLiveNodes()
			d.verifyRF3ParityAndOracle(fmt.Sprintf("step-%d-move2", step))
		default:
			roll := rng.IntN(100)
			switch {
			case roll < 22:
				d.opEnqueue(false)
			case roll < 30:
				d.opA5CrossPointerDuplicate()
			case roll < 44:
				d.opLease()
			case roll < 50:
				d.opExtendLease()
			case roll < 62:
				d.opRequeue()
			case roll < 72:
				d.opDequeue()
			case roll < 78:
				d.opCancelItem()
			case roll < 83:
				d.opCancelGroup()
			case roll < 88:
				d.opPartitionLeaseAndPeek()
			case roll < 92:
				d.opTogglePause()
			case roll < 96:
				d.opItemsByRunID()
			case roll < 98:
				d.opScavengeShortLease()
			default:
				d.opBulkCancelWithConcurrentLiveArrivals()
			}

			// Periodic checkpoint + GC + RF3 Option C parity check.
			if (step+1)%28 == 0 {
				d.runCheckpointsAndGCOnLiveNodes()
				d.verifyRF3ParityAndOracle(fmt.Sprintf("step-%d-periodic", step))
			}
		}
	}

	// Guarantee every seed exercises every required adapter op class at least once.
	if d.a5DupsRejected == 0 {
		d.opA5CrossPointerDuplicate()
	}
	if d.partLeased == 0 || d.peeked == 0 {
		d.opPartitionLeaseAndPeek()
	}
	if d.requeued == 0 {
		d.opRequeue()
	}
	if d.canceledItem == 0 {
		d.opCancelItem()
	}
	if d.canceledGroup == 0 {
		d.opCancelGroup()
	}
	if d.pausedToggles == 0 {
		d.opTogglePause()
	}
	if d.itemsByRun == 0 {
		d.opItemsByRunID()
	}

	// End-of-seed full drain & post-drain resource return gate!
	d.drainAndAssertResourceReturn()

	// Sanity-check that every required op & fault class actually fired in this seed.
	require.Positive(t, d.enqueued)
	require.Positive(t, d.a5DupsRejected)
	require.Positive(t, d.leased)
	require.Positive(t, d.partLeased)
	require.Positive(t, d.peeked)
	require.Positive(t, d.requeued)
	require.Positive(t, d.dequeued)
	require.Positive(t, d.canceledItem)
	require.Positive(t, d.canceledGroup)
	require.Positive(t, d.bulkCanceled)
	require.Positive(t, d.pausedToggles)
	require.Positive(t, d.itemsByRun)
	require.Positive(t, d.plannedFOs)
	require.Positive(t, d.forcedFOs)
	require.Positive(t, d.followerCrash)
	require.Positive(t, d.partMoves)
	require.Positive(t, d.ckptsAndGCs)
	require.Positive(t, d.parityChecks)

	if trace {
		t.Logf("seed=%d PASS: enq=%d a5Dup=%d lease=%d partLease=%d ext=%d peek=%d req=%d deq=%d cItem=%d cGrp=%d bulkC=%d pause=%d byRun=%d scav=%d planFO=%d forceFO=%d folCrash=%d moves=%d ckptGC=%d parity=%d",
			seed, d.enqueued, d.a5DupsRejected, d.leased, d.partLeased, d.extended, d.peeked, d.requeued, d.dequeued,
			d.canceledItem, d.canceledGroup, d.bulkCanceled, d.pausedToggles, d.itemsByRun, d.scavenged,
			d.plannedFOs, d.forcedFOs, d.followerCrash, d.partMoves, d.ckptsAndGCs, d.parityChecks)
	}
}
