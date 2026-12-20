package cluster_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore/statestoretest"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

var flagChaosSeeds = flag.Int("statestore.chaos.seeds", 20, "number of randomized seeds to run in TestGateAcknowledgedWriteDurabilityChaos")
var flagLinSeeds = flag.Int("statestore.lin.seeds", 5, "number of randomized seeds to run in TestGateClusterLinearizabilityMultiSeed")

// gateShardFS contains persistent SimFS directories for a single shard on a node
// so simulated crashes and restarts preserve durable disk contents across reboots.
type gateShardFS struct {
	cold    *sim.SimFS
	aux     *sim.SimFS
	catchup *sim.SimFS
}

// gateNodeDisk owns all persistent SimFS instances for one simulated storage node.
type gateNodeDisk struct {
	mu     sync.Mutex
	seed   uint64
	walFS  *sim.SimFS
	shards map[uint32]*gateShardFS
	// shardCapBytes caps each cold, aux and catchup SimFS that shardFactory
	// makes.  zero means no cap.
	shardCapBytes int64
	// walWrap, when set, wraps the shared WAL file store that createNode
	// gives the node.  nil gives the SimFS.
	walWrap func(fs sys.FileStore) sys.FileStore
	// pebbleFS, when non-nil, backs Pebble-mounted KV shards on a crashable
	// in-memory VFS so simulated power loss drops unflushed memtables.
	pebbleFS *vfs.MemFS
	// idemPebbleFS, when non-nil, backs Pebble-mounted Idem shards on a
	// crashable in-memory VFS.
	idemPebbleFS *vfs.MemFS
	// queuePebbleFS, when non-nil, backs Pebble-mounted Queue cold indexes on
	// a crashable in-memory VFS.
	queuePebbleFS *vfs.MemFS
}

func newGateNodeDisk(seed uint64) *gateNodeDisk {
	return &gateNodeDisk{
		seed:   seed,
		walFS:  sim.NewSimFS(sim.NewRand(seed)),
		shards: make(map[uint32]*gateShardFS),
	}
}

func (d *gateNodeDisk) currentPebbleFS() vfs.FS {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pebbleFS == nil {
		return nil
	}
	return d.pebbleFS
}

func (d *gateNodeDisk) currentIdemPebbleFS() vfs.FS {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.idemPebbleFS == nil {
		return nil
	}
	return d.idemPebbleFS
}

func (d *gateNodeDisk) currentQueuePebbleFS() vfs.FS {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.queuePebbleFS == nil {
		return nil
	}
	return d.queuePebbleFS
}

func (d *gateNodeDisk) shardFactory() cluster.ShardFSFactory {
	return func(shardID uint32, kind cluster.ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		sfs, ok := d.shards[shardID]
		if !ok {
			base := d.seed + uint64(shardID)*97
			sfs = &gateShardFS{
				cold:    sim.NewSimFS(sim.NewRand(base + 1)),
				catchup: sim.NewSimFS(sim.NewRand(base + 3)),
			}
			if kind != cluster.ShardKindIdem {
				sfs.aux = sim.NewSimFS(sim.NewRand(base + 2))
			}
			if d.shardCapBytes > 0 {
				sfs.cold.SetCapacityLimit(d.shardCapBytes)
				sfs.catchup.SetCapacityLimit(d.shardCapBytes)
				if sfs.aux != nil {
					sfs.aux.SetCapacityLimit(d.shardCapBytes)
				}
			}
			d.shards[shardID] = sfs
		}
		if kind == cluster.ShardKindIdem {
			return sfs.cold, nil, sfs.catchup, nil
		}
		return sfs.cold, sfs.aux, sfs.catchup, nil
	}
}

func (d *gateNodeDisk) crashAll(mode sim.PowerLossMode) {
	d.walFS.Crash(mode)
	d.mu.Lock()
	cloneVFS := func(fs *vfs.MemFS, salt uint64) *vfs.MemFS {
		if fs == nil {
			return nil
		}
		cfg := vfs.CrashCloneCfg{UnsyncedDataPercent: 0}
		if mode != sim.PowerLossDropAll {
			cfg.UnsyncedDataPercent = 50
			cfg.RNG = rand.New(rand.NewPCG(d.seed^salt, uint64(mode)+1))
		}
		return fs.CrashClone(cfg)
	}
	d.pebbleFS = cloneVFS(d.pebbleFS, 0x11)
	d.idemPebbleFS = cloneVFS(d.idemPebbleFS, 0x22)
	d.queuePebbleFS = cloneVFS(d.queuePebbleFS, 0x33)
	shards := make([]*gateShardFS, 0, len(d.shards))
	for _, s := range d.shards {
		shards = append(shards, s)
	}
	d.mu.Unlock()
	for _, s := range shards {
		if s.cold != nil {
			s.cold.Crash(mode)
		}
		if s.aux != nil {
			s.aux.Crash(mode)
		}
		if s.catchup != nil {
			s.catchup.Crash(mode)
		}
	}
}

// gatePartitionableCoord wraps a MemCoordinator so simulated network partitions
// also block a partitioned node's Coordinator.Report and Coordinator.Propose
// calls, faithfully modeling coordinator unreachability during partitions.
type gatePartitionableCoord struct {
	inner       *cluster.MemCoordinator
	nodeID      string
	partitioned *atomic.Bool
}

func (p *gatePartitionableCoord) Table() *cluster.Table {
	return p.inner.Table()
}

func (p *gatePartitionableCoord) Watch(ctx context.Context, afterVersion uint64) (*cluster.Table, error) {
	for {
		tbl, err := p.inner.Watch(ctx, afterVersion)
		if err != nil {
			return nil, err
		}
		if !p.partitioned.Load() {
			return tbl, nil
		}
		// Stay stalled while partitioned so the isolated node cannot observe
		// table updates until healed (or ctx cancelled).
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func (p *gatePartitionableCoord) Propose(ctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
	if p.partitioned.Load() {
		return nil, cluster.ErrPeerUnavailable
	}
	return p.inner.Propose(ctx, cmd)
}

func (p *gatePartitionableCoord) Report(ctx context.Context, rep cluster.NodeReport) (cluster.ReportReply, error) {
	if p.partitioned.Load() {
		return cluster.ReportReply{}, cluster.ErrPeerUnavailable
	}
	return p.inner.Report(ctx, rep)
}

func (p *gatePartitionableCoord) LatestReports() map[string]cluster.NodeReportState {
	if p.partitioned.Load() {
		return nil
	}
	return p.inner.LatestReports()
}

func (p *gatePartitionableCoord) IsLeader() bool {
	if p.partitioned.Load() {
		return false
	}
	return p.inner.IsLeader()
}

func (p *gatePartitionableCoord) LeaderAddr() string {
	return p.inner.LeaderAddr()
}

func (p *gatePartitionableCoord) LeaderGraceUntil() time.Duration {
	return p.inner.LeaderGraceUntil()
}

func (p *gatePartitionableCoord) Close() error {
	return nil
}

type gateNodeSpec struct {
	ID   string
	Addr string
	AZ   string
}

type gateClusterOpts struct {
	baseMS          int64
	nodes           []gateNodeSpec
	rf              int
	numRunShards    int
	numIdemShards   int
	walStripes      map[string]int
	walSegmentBytes int64
	disableLZ4WAL   bool
	reportInterval  time.Duration
	controllerCfg   *cluster.ControllerConfig
	engineOpts      []engine.Option
	partitionable   bool
	prodTopology    bool
	traceSink       func(cluster.TraceEvent)

	// the fields below default to zero, which keeps the node defaults.
	numKVShards                int
	numQueueShards             int
	idemPebble                 bool
	idemPebbleCacheBytes       int64
	kvUseMemEngine             bool
	kvPebble                   bool
	kvCacheBytes               int64
	kvMemTableBytes            int
	kvMinBlockCacheBytes       int64
	kvOverlayBytes             int64
	kvOverlayPressureBytes     int64
	kvCommitPersistInterval    time.Duration
	kvCommitPersistMinInterval time.Duration
	kvSweepInterval            time.Duration
	queuePebble                bool
	queueUseMemCold            bool
	queueUseMemColdIndex       bool
	queueColdIndexMemTable     int
	queueOverlayBytes          int64
	queueOverlayPressureBytes  int64
	queueMaintInterval         time.Duration
	walKeepReplayBytes         int64
	runIndexBudgetBytes        int64
	runArenaBytes              int
	runMaxRuns                 int
	runIndexSprigs             int
	runFlushAge                time.Duration
	runMaintInterval           time.Duration
	ackTimeout                 time.Duration
	// walFSCapacityBytes caps the shared WAL SimFS of each node.
	// shardFSCapacityBytes caps each cold, aux and catchup SimFS of each node.
	// a write past the cap fails with sim.ErrNoSpace.
	walFSCapacityBytes   int64
	shardFSCapacityBytes int64
	// tailMaxRecords, tailMaxBytes and catchupLiveBufSize have no NodeConfig
	// field.  applyReplicaLimits writes them into each mounted replica.
	tailMaxRecords     int
	tailMaxBytes       int
	catchupLiveBufSize int
	// walFSWrap, when set, wraps the shared WAL file store of each node disk
	// that newNodeDisk makes.
	walFSWrap func(d *gateNodeDisk, fs sys.FileStore) sys.FileStore
	// rpcObserver sees each RPC that a node handles, after the node replies.
	rpcObserver func(nodeID string, msgID uint8, payload []byte, respID uint8, resp []byte, err error)
}

type gateCluster struct {
	t               *testing.T
	opts            gateClusterOpts
	clk             *sim.SimClock
	mt              *cluster.MemTransport
	coord           *cluster.MemCoordinator
	ctrl            *cluster.Controller
	coordLeaderNode *cluster.Node
	disks           map[string]*gateNodeDisk
	nodes           map[string]*cluster.Node
	remoteCoords    map[string]*cluster.RemoteCoordinator
	nodeOrder       []string
	nodeSpecs       map[string]gateNodeSpec
	nodePart        map[string]*atomic.Bool
	nodeCancels     map[string]context.CancelFunc
	client          *cluster.Client
	svc             *statestore.Service
	ctx             context.Context
	cancel          context.CancelFunc
	// replClock keeps SimClock jumps out of MsgReplBatch handlers.  every
	// node handler and advanceClock go through it.
	replClock replClockGate
	// onCrash and onRestart run in the test goroutine after crashNode and
	// restartNode.  the trace recorder uses them to record the faults.
	onCrash   func(nodeID string)
	onRestart func(nodeID, bootID string)
}

func newGateCluster(t *testing.T, opts gateClusterOpts) *gateCluster {
	t.Helper()

	if opts.baseMS == 0 {
		opts.baseMS = 1_750_000_000_000
	}
	if opts.rf == 0 {
		opts.rf = 2
	}
	if opts.reportInterval <= 0 {
		opts.reportInterval = 300 * time.Millisecond
	}
	if len(opts.engineOpts) == 0 {
		opts.engineOpts = []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxOverflowBytes(8 << 20),
			engine.WithMaxRuns(512),
		}
	}

	clk := sim.NewSimClock(time.UnixMilli(opts.baseMS).UTC())
	mt := cluster.NewMemTransport(clk)
	var coord *cluster.MemCoordinator
	if opts.prodTopology {
		coord = cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
			Clock:      clk,
			LeaderAddr: "coord-leader:9000",
		})
	} else {
		coord = cluster.NewMemCoordinator(clk)
	}

	ctx, cancel := context.WithCancel(context.Background())

	gc := &gateCluster{
		t:            t,
		opts:         opts,
		clk:          clk,
		mt:           mt,
		coord:        coord,
		disks:        make(map[string]*gateNodeDisk, len(opts.nodes)),
		nodes:        make(map[string]*cluster.Node, len(opts.nodes)),
		remoteCoords: make(map[string]*cluster.RemoteCoordinator, len(opts.nodes)),
		nodeSpecs:    make(map[string]gateNodeSpec, len(opts.nodes)),
		nodePart:     make(map[string]*atomic.Bool, len(opts.nodes)),
		nodeCancels:  make(map[string]context.CancelFunc, len(opts.nodes)),
		ctx:          ctx,
		cancel:       cancel,
	}

	var cc cluster.ControllerConfig
	if opts.controllerCfg != nil {
		cc = *opts.controllerCfg
	}
	cc.Clock = clk
	if cc.TransferPrimaryFunc == nil {
		cc.TransferPrimaryFunc = gc.sendTransferPrimary
	}
	if cc.PrimaryShrinkFunc == nil {
		cc.PrimaryShrinkFunc = gc.sendPrimaryShrink
	}
	gc.ctrl = cluster.NewController(coord, cc)

	if opts.prodTopology {
		gc.startCoordinatorLeaderNode("coord-leader:9000")
	}

	initRows := make([]cluster.NodeRow, len(opts.nodes))
	for i, spec := range opts.nodes {
		if spec.Addr == "" {
			spec.Addr = spec.ID + ":9000"
		}
		gc.nodeOrder = append(gc.nodeOrder, spec.ID)
		gc.nodeSpecs[spec.ID] = spec
		gc.disks[spec.ID] = gc.newNodeDisk(uint64((i + 1) * 10_000))
		gc.nodePart[spec.ID] = &atomic.Bool{}
		initRows[i] = cluster.NodeRow{
			ID:     spec.ID,
			Addr:   spec.Addr,
			AZ:     spec.AZ,
			BootID: spec.ID + "-boot-1",
			Voter:  true,
		}
	}

	// Build and register nodes BEFORE CmdInit so peer replication handlers are
	// immediately reachable when shards are initialized.
	for _, id := range gc.nodeOrder {
		if err := gc.createNode(id, id+"-boot-1"); err != nil {
			cancel()
			t.Fatalf("createNode %s: %v", id, err)
		}
	}

	if _, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdInit,
		Nodes:          initRows,
		RF:             opts.rf,
		NumRunShards:   opts.numRunShards,
		NumIdemShards:  opts.numIdemShards,
		NumKVShards:    opts.numKVShards,
		NumQueueShards: opts.numQueueShards,
	}); err != nil {
		gc.close()
		t.Fatalf("CmdInit: %v", err)
	}

	for _, id := range gc.nodeOrder {
		nodeCtx, nodeCancel := context.WithCancel(ctx)
		gc.nodeCancels[id] = nodeCancel
		if err := gc.nodes[id].Start(nodeCtx); err != nil {
			gc.close()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	gc.waitAllShardsOpen(10 * time.Second)
	gc.sendAllReports(ctx)

	seeds := make([]string, 0, len(gc.nodeOrder))
	for _, id := range gc.nodeOrder {
		seeds = append(seeds, gc.nodeSpecs[id].Addr)
	}
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("client"),
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   8,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		gc.close()
		t.Fatalf("NewClient: %v", err)
	}
	gc.client = client
	gc.svc = statestore.New(client)

	t.Cleanup(gc.close)
	return gc
}

func (gc *gateCluster) pickLiveControlNode(excludeID string) *cluster.Node {
	for _, id := range gc.nodeOrder {
		if id == excludeID {
			continue
		}
		if p := gc.nodePart[id]; p != nil && p.Load() {
			continue
		}
		if n := gc.nodes[id]; n != nil {
			return n
		}
	}
	for _, id := range gc.nodeOrder {
		if n := gc.nodes[id]; n != nil {
			return n
		}
	}
	return nil
}

func (gc *gateCluster) sendTransferPrimary(ctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
	if sender := gc.pickLiveControlNode(fromNodeID); sender != nil {
		return sender.SendTransferPrimary(ctx, fromNodeID, shardID, toNodeID, expectedTerm)
	}
	return cluster.ErrPeerUnavailable
}

func (gc *gateCluster) sendPrimaryShrink(ctx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
	if sender := gc.pickLiveControlNode(""); sender != nil {
		return sender.SendPrimaryShrink(ctx, primaryNodeID, shardID, targetNodeID, expectedTerm, expectedEpoch)
	}
	return cluster.ErrPeerUnavailable
}

func (gc *gateCluster) startCoordinatorLeaderNode(addr string) {
	gc.t.Helper()
	leaderDisk := newGateNodeDisk(999_001)
	leaderNode, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "coord-leader",
		Addr:           addr,
		AZ:             "az-coord",
		BootID:         "coord-leader-boot-1",
		WALFS:          leaderDisk.walFS,
		ShardFSFactory: leaderDisk.shardFactory(),
		Clock:          gc.clk,
		Coordinator:    gc.coord,
		Controller:     gc.ctrl,
		Transport:      gc.mt.Client(addr),
		ReportInterval: gc.opts.reportInterval,

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	if err != nil {
		gc.t.Fatalf("NewNode(coord-leader): %v", err)
	}
	gc.coordLeaderNode = leaderNode
	gc.mt.Register(addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return leaderNode.HandleRPC(ctx, msgID, payload)
	})
}

func (gc *gateCluster) coordForNode(nodeID string) cluster.Coordinator {
	if gc.opts.prodTopology {
		spec := gc.nodeSpecs[nodeID]
		rc, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
			Transport:    gc.mt.Client(spec.Addr),
			Seeds:        []string{"coord-leader:9000"},
			Clock:        gc.clk,
			WatchTimeout: 500 * time.Millisecond,
			RetryBackoff: 10 * time.Millisecond,
		})
		if err != nil {
			gc.t.Fatalf("NewRemoteCoordinator(%s): %v", nodeID, err)
		}
		gc.remoteCoords[nodeID] = rc
		return rc
	}
	if !gc.opts.partitionable {
		return gc.coord
	}
	return &gatePartitionableCoord{
		inner:       gc.coord,
		nodeID:      nodeID,
		partitioned: gc.nodePart[nodeID],
	}
}

func (gc *gateCluster) ctrlForNode(nodeID string) *cluster.Controller {
	if gc.opts.prodTopology {
		// Production topology: Controller runs exclusively on the coordinator
		// leader, never directly on non-leader storage nodes.
		return nil
	}
	if !gc.opts.partitionable {
		return gc.ctrl
	}
	var cc cluster.ControllerConfig
	if gc.opts.controllerCfg != nil {
		cc = *gc.opts.controllerCfg
	}
	cc.Clock = gc.clk
	if cc.TransferPrimaryFunc == nil {
		cc.TransferPrimaryFunc = gc.sendTransferPrimary
	}
	if cc.PrimaryShrinkFunc == nil {
		cc.PrimaryShrinkFunc = gc.sendPrimaryShrink
	}
	return cluster.NewController(gc.coordForNode(nodeID), cc)
}

func (gc *gateCluster) createNode(nodeID, bootID string) error {
	spec := gc.nodeSpecs[nodeID]
	disk := gc.disks[nodeID]
	var walFS sys.FileStore = disk.walFS
	if disk.walWrap != nil {
		walFS = disk.walWrap(disk.walFS)
	}
	node, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:          spec.ID,
		Addr:            spec.Addr,
		AZ:              spec.AZ,
		BootID:          bootID,
		WALFS:           walFS,
		ShardFSFactory:  disk.shardFactory(),
		Clock:           gc.clk,
		Coordinator:     gc.coordForNode(nodeID),
		Controller:      gc.ctrlForNode(nodeID),
		Transport:       gc.mt.Client(spec.Addr),
		WALStripes:      gc.opts.walStripes[nodeID],
		WALSegmentBytes: gc.opts.walSegmentBytes,
		DisableLZ4WAL:   gc.opts.disableLZ4WAL,
		ReportInterval:  gc.opts.reportInterval,
		EngineOpts:      gc.opts.engineOpts,
		TraceSink:       gc.opts.traceSink,

		WALKeepReplayBytes:  gc.opts.walKeepReplayBytes,
		RunIndexBudgetBytes: gc.opts.runIndexBudgetBytes,
		RunArenaBytes:       gc.opts.runArenaBytes,
		RunMaxRuns:          gc.opts.runMaxRuns,
		RunIndexSprigs:      gc.opts.runIndexSprigs,
		RunFlushAge:         gc.opts.runFlushAge,
		RunMaintInterval:    gc.opts.runMaintInterval,
		AckTimeout:          gc.opts.ackTimeout,

		IdemPebbleFS:         disk.currentIdemPebbleFS(),
		IdemPebbleCacheBytes: gc.opts.idemPebbleCacheBytes,

		KVUseMemEngine:             gc.opts.kvUseMemEngine,
		KVPebbleFS:                 disk.currentPebbleFS(),
		KVCacheBytes:               gc.opts.kvCacheBytes,
		KVMemTableBytes:            gc.opts.kvMemTableBytes,
		KVMinBlockCacheBytes:       gc.opts.kvMinBlockCacheBytes,
		KVOverlayBytes:             gc.opts.kvOverlayBytes,
		KVOverlayPressureBytes:     gc.opts.kvOverlayPressureBytes,
		KVCommitPersistInterval:    gc.opts.kvCommitPersistInterval,
		KVCommitPersistMinInterval: gc.opts.kvCommitPersistMinInterval,
		KVSweepInterval:            gc.opts.kvSweepInterval,

		QueuePebbleFS:               disk.currentQueuePebbleFS(),
		QueueUseMemCold:             gc.opts.queueUseMemCold,
		QueueUseMemColdIndex:        gc.opts.queueUseMemColdIndex,
		QueueColdIndexMemTableBytes: gc.opts.queueColdIndexMemTable,
		QueueOverlayBytes:           gc.opts.queueOverlayBytes,
		QueueOverlayPressureBytes:   gc.opts.queueOverlayPressureBytes,
		QueueMaintInterval:          gc.opts.queueMaintInterval,

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	if err != nil {
		return err
	}
	gc.nodes[nodeID] = node
	observe := gc.opts.rpcObserver
	gc.mt.Register(spec.Addr, func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == cluster.MsgReplBatch {
			defer gc.replClock.enter(node, payload)()
		}
		if msgID == cluster.MsgCatchupStartReq {
			// HandleCatchupStart reads CatchupLiveBufSize without a lock.  the
			// limits are written here, before the node handles the request,
			// so no catchup session gets the default buffer size.
			gc.applyReplicaLimits(node, gateShardIDs(gc.coord.Table()))
		}
		respID, resp, err := node.HandleRPC(ctx, msgID, payload)
		if observe != nil {
			observe(nodeID, msgID, payload, respID, resp, err)
		}
		return respID, resp, err
	})
	return nil
}

// newNodeDisk makes a node disk with the SimFS caps from gc.opts.
func (gc *gateCluster) newNodeDisk(seed uint64) *gateNodeDisk {
	d := newGateNodeDisk(seed)
	if gc.opts.kvPebble {
		d.pebbleFS = vfs.NewCrashableMem()
	}
	if gc.opts.idemPebble {
		d.idemPebbleFS = vfs.NewCrashableMem()
	}
	if gc.opts.queuePebble {
		d.queuePebbleFS = vfs.NewCrashableMem()
	}
	if gc.opts.walFSCapacityBytes > 0 {
		d.walFS.SetCapacityLimit(gc.opts.walFSCapacityBytes)
	}
	d.shardCapBytes = gc.opts.shardFSCapacityBytes
	if wrap := gc.opts.walFSWrap; wrap != nil {
		d.walWrap = func(fs sys.FileStore) sys.FileStore {
			return wrap(d, fs)
		}
	}
	return d
}

// gateShardIDs returns the ID of each shard in tbl.
func gateShardIDs(tbl *cluster.Table) []uint32 {
	ids := make([]uint32, 0, len(tbl.Shards))
	for id := range tbl.Shards {
		ids = append(ids, id)
	}
	return ids
}

// applyReplicaLimits writes the tail and catchup limits from gc.opts into
// each replica that node mounted, and returns the number it changed.  the
// limits have no NodeConfig field, so it sets them through reflection and a
// renamed field fails the test.  any goroutine can call it.
func (gc *gateCluster) applyReplicaLimits(node *cluster.Node, shardIDs []uint32) int {
	o := gc.opts
	if node == nil || (o.tailMaxRecords <= 0 && o.tailMaxBytes <= 0 && o.catchupLiveBufSize <= 0) {
		return 0
	}
	found := true
	field := func(v reflect.Value, name string) reflect.Value {
		f := v.FieldByName(name)
		if !f.IsValid() {
			gc.t.Errorf("applyReplicaLimits: field %s not found on %s", name, v.Type())
			found = false
			return reflect.New(reflect.TypeFor[int]()).Elem()
		}
		return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
	}
	changed := 0
	for _, sid := range shardIDs {
		rep := node.Replica(sid)
		if rep == nil || rep.Tail() == nil {
			continue
		}
		tv := reflect.ValueOf(rep.Tail()).Elem()
		muField := field(tv, "mu")
		maxRecords := field(tv, "maxRecords")
		maxBytes := field(tv, "maxBytes")
		cfg := field(reflect.ValueOf(rep).Elem(), "cfg")
		if !found {
			return changed
		}
		liveBuf := field(cfg, "CatchupLiveBufSize")
		if !found {
			return changed
		}
		tailMu := muField.Addr().Interface().(*sync.Mutex)

		// the tail mutex orders these writes with tail appends and with
		// other callers.  HandleCatchupStart reads CatchupLiveBufSize
		// without it, so the caller must write the limits before the replica
		// handles its first catchup start.
		tailMu.Lock()
		dirty := false
		if o.catchupLiveBufSize > 0 && liveBuf.Int() != int64(o.catchupLiveBufSize) {
			liveBuf.SetInt(int64(o.catchupLiveBufSize))
			dirty = true
		}
		if o.tailMaxRecords > 0 && maxRecords.Int() != int64(o.tailMaxRecords) {
			maxRecords.SetInt(int64(o.tailMaxRecords))
			dirty = true
		}
		if o.tailMaxBytes > 0 && maxBytes.Int() != int64(o.tailMaxBytes) {
			maxBytes.SetInt(int64(o.tailMaxBytes))
			dirty = true
		}
		tailMu.Unlock()
		if dirty {
			changed++
		}
	}
	return changed
}

func (gc *gateCluster) advanceClock(d time.Duration) {
	gc.replClock.advance(gc.clk, d)
}

// replClockGate keeps SimClock jumps out of follower applies.  a jump inside
// an apply gives a follower an apply latency sample of hundreds of
// milliseconds, and the controller then treats a healthy follower as slow.  a
// handler whose batch waits for an earlier missing batch does not stop a jump,
// because only a jump can end that wait.
type replClockGate struct {
	mu sync.Mutex
	// advancing is closed when the current jump ends.  it is nil when no jump
	// runs.
	advancing chan struct{}
	nextID    uint64
	inflight  map[uint64]replBatchInFlight
}

// replBatchInFlight is one MsgReplBatch that a node handles now.
type replBatchInFlight struct {
	node     *cluster.Node
	shardID  uint32
	firstLSN uint64
}

// waitingForEarlierBatch reports whether the follower can only reorder-wait
// or reject b, and does no apply.  an empty batch or a batch it cannot decode
// counts as an apply unless the replica is no longer in follower mode.
func (b replBatchInFlight) waitingForEarlierBatch() bool {
	if b.shardID != 0 && b.node != nil {
		rep := b.node.Replica(b.shardID)
		if rep == nil || rep.Follower() == nil || rep.Mode() != cluster.ModeFollower {
			return true
		}
		if b.firstLSN > 0 {
			_, durable, _, _ := rep.Follower().State()
			return b.firstLSN > durable+1
		}
		return false
	}
	return false
}

// waitAdvanceLocked waits until no jump runs.  the caller must own g.mu.
func (g *replClockGate) waitAdvanceLocked() {
	for g.advancing != nil {
		done := g.advancing
		g.mu.Unlock()
		<-done
		g.mu.Lock()
	}
}

// enter records a MsgReplBatch that node is about to handle and returns the
// func that removes it.  it waits while a jump runs.
func (g *replClockGate) enter(node *cluster.Node, payload []byte) func() {
	b := replBatchInFlight{
		node: node,
	}
	if batch, err := cluster.DecodeReplBatch(payload); err == nil {
		b.shardID = batch.ShardID
		if batch.TruncateToLSN == 0 && len(batch.Records) > 0 {
			b.firstLSN = batch.Records[0].LSN
		}
	}
	g.mu.Lock()
	g.waitAdvanceLocked()
	if g.inflight == nil {
		g.inflight = make(map[uint64]replBatchInFlight)
	}
	g.nextID++
	id := g.nextID
	g.inflight[id] = b
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		delete(g.inflight, id)
		g.mu.Unlock()
	}
}

// advance moves clk forward by d after each MsgReplBatch in flight finished
// or waits for an earlier batch.  new batches wait until the jump ends.
func (g *replClockGate) advance(clk *sim.SimClock, d time.Duration) {
	if d <= 0 {
		clk.Advance(d)
		return
	}
	g.mu.Lock()
	g.waitAdvanceLocked()
	done := make(chan struct{})
	g.advancing = done
	for {
		inflight := slices.Collect(maps.Values(g.inflight))
		g.mu.Unlock()
		busy := slices.ContainsFunc(inflight, func(b replBatchInFlight) bool {
			return !b.waitingForEarlierBatch()
		})
		if !busy {
			break
		}
		time.Sleep(50 * time.Microsecond)
		g.mu.Lock()
	}
	clk.Advance(d)
	g.mu.Lock()
	g.advancing = nil
	close(done)
	g.mu.Unlock()
}

// TestReplClockGateDoesNotDeadlockOnClockWaiter verifies that replClockGate.advance
// returns immediately without any wall-clock timeout when an in-flight
// MsgReplBatch targets an unmounted shard, a non-follower (primary) replica, or
// a follower reorder-waiting for an earlier missing batch, while still blocking
// clock jumps during an active follower apply.
func TestReplClockGateDoesNotDeadlockOnClockWaiter(t *testing.T) {
	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:           2,
		numRunShards: 1,
	})
	gc.waitAllShardsOpen(10 * time.Second)

	tbl := gc.coord.Table()
	sid := tbl.RunShardIDs[0]
	sh := tbl.Shards[sid]
	primaryNode := gc.nodes[sh.Primary]
	var followerNode *cluster.Node
	for _, id := range sh.Replicas {
		if id != sh.Primary {
			followerNode = gc.nodes[id]
			break
		}
	}
	if primaryNode == nil || followerNode == nil {
		t.Fatalf("expected primary and follower nodes for shard %d", sid)
	}
	if rep := primaryNode.Replica(sid); rep == nil || rep.Mode() != cluster.ModePrimary {
		t.Fatalf("expected shard %d mounted in ModePrimary on %s", sid, sh.Primary)
	}
	fRep := followerNode.Replica(sid)
	if fRep == nil || fRep.Follower() == nil || fRep.Mode() != cluster.ModeFollower {
		t.Fatalf("expected shard %d mounted in ModeFollower on follower", sid)
	}
	_, durableLSN, _, _ := fRep.Follower().State()

	runNonBlockingCase := func(t *testing.T, node *cluster.Node, msg cluster.ReplBatchMsg) {
		t.Helper()
		var gate replClockGate
		payload := cluster.EncodeReplBatch(msg)
		entered := make(chan struct{})
		handlerDone := make(chan struct{})
		go func() {
			defer close(handlerDone)
			leave := gate.enter(node, payload)
			defer leave()
			close(entered)
			ch := make(chan struct{})
			tm := gc.clk.AfterFunc(10*time.Millisecond, func() { close(ch) })
			defer tm.Stop()
			<-ch
		}()
		<-entered

		advDone := make(chan struct{})
		go func() {
			defer close(advDone)
			gate.advance(gc.clk, 20*time.Millisecond)
		}()

		select {
		case <-advDone:
		case <-time.After(2 * time.Second):
			t.Fatal("replClockGate.advance deadlocked waiting on non-applying handler")
		}
		select {
		case <-handlerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("handler did not unblock after replClockGate.advance moved SimClock")
		}
	}

	t.Run("unmounted_shard", func(t *testing.T) {
		runNonBlockingCase(t, primaryNode, cluster.ReplBatchMsg{ShardID: 999})
	})

	t.Run("primary_replica", func(t *testing.T) {
		runNonBlockingCase(t, primaryNode, cluster.ReplBatchMsg{ShardID: sid})
	})

	t.Run("follower_reorder_waiter", func(t *testing.T) {
		runNonBlockingCase(t, followerNode, cluster.ReplBatchMsg{
			ShardID: sid,
			Records: []wal.Record{{ShardID: sid, Term: sh.Term, LSN: durableLSN + 5}},
		})
	})

	t.Run("active_follower_apply_blocks_clock_jump", func(t *testing.T) {
		var gate replClockGate
		payload := cluster.EncodeReplBatch(cluster.ReplBatchMsg{ShardID: sid})
		leave := gate.enter(followerNode, payload)

		advDone := make(chan struct{})
		go func() {
			defer close(advDone)
			gate.advance(gc.clk, 20*time.Millisecond)
		}()

		// wait more than 50 ms to prove advance
		// waits for active follower applies instead of timing out.
		select {
		case <-advDone:
			leave()
			t.Fatal("replClockGate.advance jumped SimClock during an active follower apply")
		case <-time.After(80 * time.Millisecond):
		}

		leave()
		select {
		case <-advDone:
		case <-time.After(2 * time.Second):
			t.Fatal("replClockGate.advance did not finish after follower apply exited")
		}
	})
}

// simWaitWallLimit stops a sim-time wait whose condition never advances the
// sim clock.  it is not a test budget.
const simWaitWallLimit = 90 * time.Second

// waitUntilSim polls cond, which must advance clk, until it returns true.  it
// fails after simBudget of sim time, so a loaded machine gets as many polls as
// an idle one.  diag adds cluster state to the failure message.
func waitUntilSim(t *testing.T, clk *sim.SimClock, simBudget time.Duration, desc string, cond func() bool, diag ...func() string) {
	t.Helper()
	start := clk.MonoNow()
	wallLimit := time.Now().Add(simWaitWallLimit)
	detail := func() string {
		var out string
		for _, d := range diag {
			out += "\n" + d()
		}
		return out
	}
	for {
		if cond() {
			return
		}
		if elapsed := clk.MonoNow() - start; elapsed >= simBudget {
			t.Fatalf("waited %s of sim time for %s%s", elapsed, desc, detail())
		}
		if time.Now().After(wallLimit) {
			t.Fatalf("sim clock moved %s in %s of wall time while waiting for %s%s", clk.MonoNow()-start, simWaitWallLimit, desc, detail())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// shardDiag returns each shard row and the report of each of its replicas as
// text.
func (gc *gateCluster) shardDiag() string {
	tbl := gc.coord.Table()
	var out string
	for _, row := range tbl.Shards {
		out += fmt.Sprintf("shard %d primary=%s term=%d minCommittedTerm=%d epoch=%d inSync=%v expanding=%v waitLease=%v\n",
			row.ShardID, row.Primary, row.Term, row.MinCommittedTerm, row.Epoch, row.InSync, row.Expanding, row.WaitLeaseBeforeOpen)
		for _, nid := range row.Replicas {
			n := gc.nodes[nid]
			if n == nil || n.Replica(row.ShardID) == nil {
				out += fmt.Sprintf("  %s: no replica\n", nid)
				continue
			}
			rep := n.Replica(row.ShardID).BuildReport()
			out += fmt.Sprintf("  %s: role=%s open=%v term=%d epoch=%d durable=%d applied=%d committed=%d needsCatchup=%v applyP99us=%d canExpand=%v\n",
				nid, rep.Role, rep.Open, rep.Term, rep.Epoch, rep.DurableLSN, rep.AppliedLSN, rep.CommittedLSN, rep.NeedsCatchup,
				rep.LocalApplyP99US, gc.ctrl.CanExpandInSync(nid, row.ShardID, gc.clk.MonoNow()))
		}
	}
	return out
}

// sleepSim blocks until clk moves forward by d or stop closes.  another
// goroutine must advance clk.
func sleepSim(clk *sim.SimClock, d time.Duration, stop <-chan struct{}) {
	ch := make(chan struct{})
	timer := clk.AfterFunc(d, func() {
		close(ch)
	})
	select {
	case <-ch:
	case <-stop:
		timer.Stop()
	}
}

// addAndStartNode adds a brand-new storage node to an existing cluster,
// registers it in the routing table, and starts its background loops.
func (gc *gateCluster) addAndStartNode(spec gateNodeSpec, bootID string) *cluster.Node {
	gc.t.Helper()
	if spec.Addr == "" {
		spec.Addr = spec.ID + ":9000"
	}
	gc.nodeOrder = append(gc.nodeOrder, spec.ID)
	gc.nodeSpecs[spec.ID] = spec
	gc.disks[spec.ID] = gc.newNodeDisk(uint64(len(gc.nodeOrder) * 10_000))
	gc.nodePart[spec.ID] = &atomic.Bool{}

	if err := gc.createNode(spec.ID, bootID); err != nil {
		gc.t.Fatalf("createNode %s: %v", spec.ID, err)
	}
	nodeCtx, nodeCancel := context.WithCancel(gc.ctx)
	gc.nodeCancels[spec.ID] = nodeCancel
	if err := gc.nodes[spec.ID].Start(nodeCtx); err != nil {
		gc.t.Fatalf("Start %s: %v", spec.ID, err)
	}
	return gc.nodes[spec.ID]
}

// crashNode simulates an abrupt SIGKILL / power loss on nodeID: it removes the
// node from transport, crashes all of its SimFS filesystems before closing so
// no dirty buffers flush to durable storage, and then shuts down the node's
// goroutines cleanly.
func (gc *gateCluster) crashNode(nodeID string, mode sim.PowerLossMode) {
	gc.t.Helper()
	spec := gc.nodeSpecs[nodeID]
	gc.mt.Unregister(spec.Addr)
	if cancel := gc.nodeCancels[nodeID]; cancel != nil {
		cancel()
		delete(gc.nodeCancels, nodeID)
	}
	gc.disks[nodeID].crashAll(mode)
	if node := gc.nodes[nodeID]; node != nil {
		_ = node.Close()
		delete(gc.nodes, nodeID)
	}
	if rc := gc.remoteCoords[nodeID]; rc != nil {
		_ = rc.Close()
		delete(gc.remoteCoords, nodeID)
	}
	if gc.onCrash != nil {
		gc.onCrash(nodeID)
	}
}

// restartNode boots a previously crashed node against its surviving SimFS disk
// state using a new BootID.
func (gc *gateCluster) restartNode(nodeID, newBootID string) *cluster.Node {
	gc.t.Helper()
	if err := gc.createNode(nodeID, newBootID); err != nil {
		gc.t.Fatalf("restart createNode %s: %v", nodeID, err)
	}
	nodeCtx, nodeCancel := context.WithCancel(gc.ctx)
	gc.nodeCancels[nodeID] = nodeCancel
	if err := gc.nodes[nodeID].Start(nodeCtx); err != nil {
		gc.t.Fatalf("restart Start %s: %v", nodeID, err)
	}
	if gc.onRestart != nil {
		gc.onRestart(nodeID, newBootID)
	}
	return gc.nodes[nodeID]
}

func (gc *gateCluster) waitAllShardsOpen(timeout time.Duration) {
	gc.t.Helper()
	waitUntil(gc.t, timeout, "all shards open and barriers replicated", func() bool {
		gc.clk.Advance(1 * time.Millisecond)
		tbl := gc.coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			pNode := gc.nodes[sr.Primary]
			if pNode == nil {
				return false
			}
			rep := pNode.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				peerNode := gc.nodes[peer]
				if peerNode == nil || peerNode.Replica(sr.ShardID) == nil {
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

func (gc *gateCluster) sendAllReports(ctx context.Context) {
	gc.t.Helper()
	for _, id := range gc.nodeOrder {
		if node := gc.nodes[id]; node != nil && !gc.nodePart[id].Load() {
			if _, err := node.SendReport(ctx); err != nil {
				gc.t.Fatalf("SendReport %s: %v", id, err)
			}
		}
	}
}

func (gc *gateCluster) close() {
	gc.cancel()
	for _, cancel := range gc.nodeCancels {
		if cancel != nil {
			cancel()
		}
	}
	for _, id := range gc.nodeOrder {
		if node := gc.nodes[id]; node != nil {
			_ = node.Close()
		}
		if rc := gc.remoteCoords[id]; rc != nil {
			_ = rc.Close()
		}
	}
	if gc.coordLeaderNode != nil {
		_ = gc.coordLeaderNode.Close()
	}
	_ = gc.coord.Close()
}

func gateRunID(tsMS uint64, seq uint64) statev2.ID {
	var id ulid.ULID
	_ = id.SetTime(tsMS)
	binary.BigEndian.PutUint64(id[6:14], seq)
	id[14] = byte(seq >> 8)
	id[15] = byte(seq)
	return statev2.ID{
		RunID:      id,
		FunctionID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fn-gate")),
		Tenant: statev2.Tenant{
			AppID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("app-gate")),
			EnvID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("env-gate")),
			AccountID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("acct-gate")),
		},
	}
}

func gateCreateState(id statev2.ID, idemKey string, payloadBytes int) statev2.CreateState {
	cfg := statev2.Config{
		FunctionVersion: 1,
		RequestVersion:  2,
		Idempotency:     idemKey,
		StartedAt:       time.UnixMilli(int64(id.RunID.Time())).UTC(),
	}
	statev2.InitConfig(&cfg)
	evt := json.RawMessage(`{"name":"gate/event","data":{"ok":true}}`)
	if payloadBytes > 0 {
		// Deterministic pseudo-incompressible ASCII pattern so LZ4 cannot collapse payloads.
		buf := make([]byte, payloadBytes)
		x := uint64(0x9e3779b97f4a7c15) ^ uint64(id.RunID[15]) ^ (uint64(id.RunID[14]) << 8)
		for i := range buf {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			buf[i] = 'a' + byte(x%26)
		}
		evt = json.RawMessage(fmt.Sprintf(`{"name":"gate/event","blob":"%s"}`, string(buf)))
	}
	return statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{evt},
	}
}

// TestGateClockSkewVsEpochsNoOrphans verifies that future-skewed run creations
// (+15s and +40s ahead of the Raft leader clock) are rejected with
// ErrClockSkewTooHigh before an epoch transition, and that valid runs created
// before, at, and after a scheduled epoch boundary are never orphaned.
func TestGateClockSkewVsEpochsNoOrphans(t *testing.T) {
	const baseMS int64 = 1_750_000_000_000
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: baseMS,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            2,
		numRunShards:  8,
		numIdemShards: 4,
	})
	ctx := context.Background()

	// Add a 4th node and allocate 4 new run shards across the expanded cluster.
	gc.addAndStartNode(gateNodeSpec{ID: "n4", AZ: "az-d"}, "n4-boot-1")
	waitUntil(t, 3*time.Second, "n4 registered in table", func() bool {
		_, ok := gc.coord.Table().Node("n4")
		return ok
	})

	beforeNewShards := len(gc.coord.Table().RunShardIDs)
	tblWithNew, err := gc.coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdAddShards,
		Count:          4,
		ShardKind:      cluster.ShardKindRun,
		CandidateNodes: []string{"n1", "n2", "n3", "n4"},
	})
	if err != nil {
		t.Fatalf("CmdAddShards: %v", err)
	}
	newShardIDs := slices.Clone(tblWithNew.RunShardIDs[beforeNewShards:])
	if len(newShardIDs) != 4 {
		t.Fatalf("expected 4 new run shards, got %d", len(newShardIDs))
	}

	gc.waitAllShardsOpen(5 * time.Second)
	gc.sendAllReports(ctx)

	// Append Epoch 2 with StartMS = T_new + 60s targeting the newly allocated shards.
	tNew := gc.clk.NowMS()
	startMS := tNew + cluster.MinEpochLeadMS
	epoch2Shards := make([]cluster.WeightedShard, len(newShardIDs))
	for i, sid := range newShardIDs {
		epoch2Shards[i] = cluster.WeightedShard{ShardID: sid, Weight: 100}
	}
	if _, err := gc.client.AddEpoch(ctx, startMS, epoch2Shards); err != nil {
		t.Fatalf("AddEpoch(T_new+60s): %v", err)
	}
	if _, err := gc.client.RefreshTable(ctx); err != nil {
		t.Fatalf("RefreshTable after AddEpoch: %v", err)
	}

	var seq uint64
	type createdRun struct {
		id         statev2.ID
		wantEpoch  uint64
		wantShard  uint32
		createdAtS int64
	}
	var allCreated []createdRun

	// Helper to assert that future-skewed (+15s and +40s) creates are rejected
	// both with and without idempotency keys, without polluting IdemShards.
	assertSkewRejected := func(label string, nowMS int64) {
		t.Helper()
		for _, skewMS := range []int64{15_000, 40_000} {
			seq++
			idNoIdem := gateRunID(uint64(nowMS+skewMS), seq)
			if _, err := gc.svc.Create(ctx, gateCreateState(idNoIdem, "", 0)); !errors.Is(err, cluster.ErrClockSkewTooHigh) {
				t.Fatalf("%s (+%ds, no idem): got err=%v, want ErrClockSkewTooHigh", label, skewMS/1000, err)
			}

			seq++
			idemKey := fmt.Sprintf("skew-%s-%d-%d", label, skewMS, seq)
			idWithIdem := gateRunID(uint64(nowMS+skewMS), seq)
			if _, err := gc.svc.Create(ctx, gateCreateState(idWithIdem, idemKey, 0)); !errors.Is(err, cluster.ErrClockSkewTooHigh) {
				t.Fatalf("%s (+%ds, with idem): got err=%v, want ErrClockSkewTooHigh", label, skewMS/1000, err)
			}
			if ent, err := gc.svc.LookupIdempotency(ctx, idWithIdem, idemKey); err != nil || ent != nil {
				t.Fatalf("%s (+%ds): rejected create leaked idem entry (%+v, %v)", label, skewMS/1000, ent, err)
			}
		}
	}

	// Verify +15s and +40s skewed creates are rejected at T_new and at T_new + 30s
	// (where +40s would cross StartMS = T_new + 60s into Epoch 2).
	assertSkewRejected("T_new", tNew)

	// Issue valid creates at T_new (Epoch 1).
	for i := range 6 {
		seq++
		id := gateRunID(uint64(tNew), seq)
		if _, err := gc.svc.Create(ctx, gateCreateState(id, fmt.Sprintf("valid-t0-%d", i), 0)); err != nil {
			t.Fatalf("Create at T_new #%d: %v", i, err)
		}
		sr, ep, ok := gc.client.Table().RouteRun(id.RunID)
		if !ok || ep.EpochID != 1 {
			t.Fatalf("run at T_new routed to epoch %d (ok=%v), want 1", ep.EpochID, ok)
		}
		allCreated = append(allCreated, createdRun{id: id, wantEpoch: 1, wantShard: sr.ShardID, createdAtS: 0})
	}

	// Advance to T_new + 30s and re-verify +15s and +40s skewed creates are rejected
	// (specifically +40s = T_new + 70s > StartMS).
	gc.clk.Advance(30 * time.Second)
	gc.sendAllReports(ctx)
	assertSkewRejected("T_new+30s", gc.clk.NowMS())

	// Advance to T_new + 55s (5s before StartMS): +15s and +40s both exceed StartMS
	// and must still be rejected; valid creates at T_new + 55s succeed in Epoch 1.
	gc.clk.Advance(25 * time.Second)
	gc.sendAllReports(ctx)
	assertSkewRejected("T_new+55s", gc.clk.NowMS())

	t55 := gc.clk.NowMS()
	for i := range 6 {
		seq++
		id := gateRunID(uint64(t55), seq)
		if _, err := gc.svc.Create(ctx, gateCreateState(id, fmt.Sprintf("valid-t55-%d", i), 0)); err != nil {
			t.Fatalf("Create at T_new+55s #%d: %v", i, err)
		}
		sr, ep, ok := gc.client.Table().RouteRun(id.RunID)
		if !ok || ep.EpochID != 1 {
			t.Fatalf("run at T_new+55s routed to epoch %d (ok=%v), want 1", ep.EpochID, ok)
		}
		allCreated = append(allCreated, createdRun{id: id, wantEpoch: 1, wantShard: sr.ShardID, createdAtS: 55})
	}

	// Advance to T_new + 60s (exact StartMS boundary): valid creates route to Epoch 2.
	gc.clk.Advance(5 * time.Second)
	gc.sendAllReports(ctx)
	t60 := gc.clk.NowMS()
	if t60 < startMS {
		t.Fatalf("expected clock %d >= startMS %d", t60, startMS)
	}
	for i := range 6 {
		seq++
		id := gateRunID(uint64(t60), seq)
		if _, err := gc.svc.Create(ctx, gateCreateState(id, fmt.Sprintf("valid-t60-%d", i), 0)); err != nil {
			t.Fatalf("Create at T_new+60s #%d: %v", i, err)
		}
		sr, ep, ok := gc.client.Table().RouteRun(id.RunID)
		if !ok || ep.EpochID != 2 || !slices.Contains(newShardIDs, sr.ShardID) {
			t.Fatalf("run at T_new+60s routed to shard=%d epoch=%d (ok=%v), want epoch 2 in %v", sr.ShardID, ep.EpochID, ok, newShardIDs)
		}
		allCreated = append(allCreated, createdRun{id: id, wantEpoch: 2, wantShard: sr.ShardID, createdAtS: 60})
	}

	// Advance to T_new + 70s: valid creates continue routing to Epoch 2.
	gc.clk.Advance(10 * time.Second)
	gc.sendAllReports(ctx)
	t70 := gc.clk.NowMS()
	for i := range 6 {
		seq++
		id := gateRunID(uint64(t70), seq)
		if _, err := gc.svc.Create(ctx, gateCreateState(id, fmt.Sprintf("valid-t70-%d", i), 0)); err != nil {
			t.Fatalf("Create at T_new+70s #%d: %v", i, err)
		}
		sr, ep, ok := gc.client.Table().RouteRun(id.RunID)
		if !ok || ep.EpochID != 2 || !slices.Contains(newShardIDs, sr.ShardID) {
			t.Fatalf("run at T_new+70s routed to shard=%d epoch=%d (ok=%v), want epoch 2 in %v", sr.ShardID, ep.EpochID, ok, newShardIDs)
		}
		allCreated = append(allCreated, createdRun{id: id, wantEpoch: 2, wantShard: sr.ShardID, createdAtS: 70})
	}

	// Advance clock further past StartMS, refresh client routing table, and assert
	// every single run created before and after StartMS is readable with zero orphans.
	gc.clk.Advance(15 * time.Second)
	gc.sendAllReports(ctx)
	if _, err := gc.client.RefreshTable(ctx); err != nil {
		t.Fatalf("final RefreshTable: %v", err)
	}

	for i, r := range allCreated {
		sr, ep, ok := gc.client.Table().RouteRun(r.id.RunID)
		if !ok || ep.EpochID != r.wantEpoch || sr.ShardID != r.wantShard {
			t.Fatalf("run #%d (t+%ds): routing drifted to shard=%d epoch=%d, want shard=%d epoch=%d",
				i, r.createdAtS, sr.ShardID, ep.EpochID, r.wantShard, r.wantEpoch)
		}
		exists, err := gc.svc.Exists(ctx, r.id)
		if err != nil || !exists {
			t.Fatalf("run #%d (t+%ds) orphaned in Exists: (%v, %v)", i, r.createdAtS, exists, err)
		}
		md, err := gc.svc.LoadMetadata(ctx, r.id)
		if err != nil {
			t.Fatalf("run #%d (t+%ds) orphaned in LoadMetadata: %v", i, r.createdAtS, err)
		}
		if md.ID.RunID != r.id.RunID {
			t.Fatalf("run #%d metadata RunID mismatch: got %s want %s", i, md.ID.RunID, r.id.RunID)
		}
	}
}

// TestGateDualCrashRecTermBarrierAndNoBootIDWipe verifies dual-node crash
// recovery around the mandatory term barrier and ensures BootID changes on
// restart never wipe persistent shard assignments:
//   - Subcase A: If the newly promoted Term 2 primary crashes before its
//     RecTermBarrier is durable (MinCommittedTerm remains 1), restarting both
//     nodes with fresh BootIDs avoids term-barrier deadlock, elects by
//     lexicographical (LastTerm, DurableLSN), and preserves all committed runs.
//   - Subcase B: Once the Term 2 primary flushes RecTermBarrier(2) and advances
//     MinCommittedTerm=2, crashing both nodes and restarting with fresh BootIDs
//     rejects the stale Term 1 node for election, authoritatively elects the
//     Term 2 node, and preserves all Term 2 runs.
func TestGateDualCrashRecTermBarrierAndNoBootIDWipe(t *testing.T) {
	const baseMS int64 = 1_750_000_000_000

	setup2Node := func(t *testing.T) (*gateCluster, []statev2.ID) {
		t.Helper()
		gc := newGateCluster(t, gateClusterOpts{
			baseMS: baseMS,
			nodes: []gateNodeSpec{
				{ID: "node-A", AZ: "az-a"},
				{ID: "node-B", AZ: "az-b"},
			},
			rf:            2,
			numRunShards:  1,
			numIdemShards: 0,
		})
		ctx := context.Background()

		sr, ok := gc.coord.Table().Shard(1)
		if !ok || sr.Primary != "node-A" || sr.Term != 1 || sr.MinCommittedTerm != 1 {
			t.Fatalf("unexpected initial shard 1 state: %+v", sr)
		}

		// Write committed runs in Term 1 replicated and durable on both A and B.
		term1Runs := make([]statev2.ID, 4)
		for i := range term1Runs {
			id := gateRunID(uint64(gc.clk.NowMS()), uint64(i+1))
			if _, err := gc.svc.Create(ctx, gateCreateState(id, "", 0)); err != nil {
				t.Fatalf("Create Term 1 run %d: %v", i, err)
			}
			if _, err := gc.svc.SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"term":1,"i":%d}`, i))); err != nil {
				t.Fatalf("SaveStep Term 1 run %d: %v", i, err)
			}
			term1Runs[i] = id
		}

		// Ensure both replicas have acknowledged every Term 1 mutation durably.
		primaryLSN := gc.nodes["node-A"].Engine(1).CommittedLSN()
		waitUntil(t, 3*time.Second, "node-B durable at Term 1 head", func() bool {
			_, durB, _, _ := gc.nodes["node-B"].Engine(1).WALState()
			return durB >= primaryLSN
		})
		gc.sendAllReports(ctx)
		return gc, term1Runs
	}

	t.Run("SubcaseA_CrashBeforeTermBarrierDurable", func(t *testing.T) {
		gc, term1Runs := setup2Node(t)
		ctx := context.Background()

		// Kill Node A abruptly without clean shutdown.
		gc.crashNode("node-A", sim.PowerLossDropAll)

		// Advance SimClock past LeaseTTL + MaxDrift + NodeDeadAfter while Node B
		// keeps reporting so Controller recognizes Node A as dead and expired.
		for range 8 {
			gc.clk.Advance(300 * time.Millisecond)
			if _, err := gc.nodes["node-B"].SendReport(ctx); err != nil {
				t.Fatalf("node-B SendReport: %v", err)
			}
		}

		// Inject a WAL fdatasync error on Node B right before promotion so its
		// RecTermBarrier(Term=2) cannot become durable and CmdConfirmTermBarrier
		// is never proposed (MinCommittedTerm stays 1).
		gc.disks["node-B"].walFS.InjectSyncError(sim.ErrInjectedIO, 1)

		if err := gc.ctrl.Step(ctx); err != nil {
			t.Fatalf("Controller.Step promote node-B: %v", err)
		}

		waitUntil(t, 2*time.Second, "node-B promoted to Term 2 in table", func() bool {
			sr, _ := gc.coord.Table().Shard(1)
			return sr.Primary == "node-B" && sr.Term == 2
		})

		// Let node-B's watchLoop attempt ReconcileTable and fail on the injected
		// sync error before crashing node-B.
		gc.clk.Advance(10 * time.Millisecond)
		time.Sleep(25 * time.Millisecond)

		srPreCrash, _ := gc.coord.Table().Shard(1)
		if srPreCrash.MinCommittedTerm != 1 {
			t.Fatalf("expected MinCommittedTerm to remain 1 when RecTermBarrier(2) failed sync, got %d", srPreCrash.MinCommittedTerm)
		}

		// Crash Node B before RecTermBarrier(2) is durable.
		gc.crashNode("node-B", sim.PowerLossDropAll)

		// Expire Node B's lease and mark it dead while both nodes are down.
		gc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 2500*time.Millisecond)

		// Restart Node A FIRST with a fresh BootID; assert CmdRegisterNode does
		// not wipe shards to empty and that Controller elects Node A by
		// lexicographical (LastTerm=1, DurableLSN) without term-barrier deadlock.
		nodeA2 := gc.restartNode("node-A", "boot-A-2")
		if _, err := nodeA2.SendReport(ctx); err != nil {
			t.Fatalf("node-A restarted SendReport: %v", err)
		}

		tblAfterRegA := gc.coord.Table()
		srAfterRegA, ok := tblAfterRegA.Shard(1)
		if !ok || len(srAfterRegA.Replicas) != 2 {
			t.Fatalf("CmdRegisterNode wiped or altered shard 1 replicas: %+v", srAfterRegA)
		}
		if nodeRowA, ok := tblAfterRegA.Node("node-A"); !ok || nodeRowA.BootID != "boot-A-2" {
			t.Fatalf("expected node-A BootID=boot-A-2, got %+v", nodeRowA)
		}

		if err := gc.ctrl.Step(ctx); err != nil {
			t.Fatalf("Controller.Step authoritative restart on node-A: %v", err)
		}

		// Node A must be elected at Term 3 and confirm its term barrier.
		waitUntil(t, 5*time.Second, "node-A elected at Term 3 and open", func() bool {
			gc.clk.Advance(25 * time.Millisecond)
			_, _ = nodeA2.SendReport(ctx)
			sr, _ := gc.coord.Table().Shard(1)
			rep := nodeA2.Replica(1)
			return sr.Primary == "node-A" && sr.Term >= 3 && sr.MinCommittedTerm >= 3 && rep != nil && rep.IsOpen()
		})

		// Restart Node B with a fresh BootID as well; assert CmdRegisterNode does
		// not wipe shards and Node B rejoins cleanly.
		nodeB2 := gc.restartNode("node-B", "boot-B-2")
		if _, err := nodeB2.SendReport(ctx); err != nil {
			t.Fatalf("node-B restarted SendReport: %v", err)
		}
		if nodeRowB, ok := gc.coord.Table().Node("node-B"); !ok || nodeRowB.BootID != "boot-B-2" {
			t.Fatalf("expected node-B BootID=boot-B-2, got %+v", nodeRowB)
		}
		if sr, ok := gc.coord.Table().Shard(1); !ok || len(sr.Replicas) != 2 {
			t.Fatalf("CmdRegisterNode for node-B wiped shard 1: %+v", sr)
		}

		gc.sendAllReports(ctx)
		if _, err := gc.client.RefreshTable(ctx); err != nil {
			t.Fatalf("RefreshTable: %v", err)
		}

		// Every committed Term 1 run must survive intact.
		for i, id := range term1Runs {
			steps, err := gc.svc.LoadSteps(ctx, id)
			if err != nil {
				t.Fatalf("LoadSteps run %d after dual crash: %v", i, err)
			}
			want := fmt.Sprintf(`{"term":1,"i":%d}`, i)
			if string(steps["s1"]) != want {
				t.Fatalf("run %d step s1 = %q, want %q", i, string(steps["s1"]), want)
			}
		}
	})

	t.Run("SubcaseB_CrashAfterTermBarrierDurable", func(t *testing.T) {
		gc, term1Runs := setup2Node(t)
		ctx := context.Background()

		// Kill Node A abruptly.
		gc.crashNode("node-A", sim.PowerLossDropAll)

		// Advance clock past LeaseTTL + MaxDrift + NodeDeadAfter while Node B reports.
		for range 8 {
			gc.clk.Advance(300 * time.Millisecond)
			if _, err := gc.nodes["node-B"].SendReport(ctx); err != nil {
				t.Fatalf("node-B SendReport: %v", err)
			}
		}

		// Controller promotes Node B to Term 2.
		if err := gc.ctrl.Step(ctx); err != nil {
			t.Fatalf("Controller.Step promote node-B: %v", err)
		}

		// Wait until Node B flushes RecTermBarrier(Term=2) and advances MinCommittedTerm = 2.
		waitUntil(t, 5*time.Second, "node-B confirms Term 2 barrier", func() bool {
			gc.clk.Advance(25 * time.Millisecond)
			_, _ = gc.nodes["node-B"].SendReport(ctx)
			sr, _ := gc.coord.Table().Shard(1)
			rep := gc.nodes["node-B"].Replica(1)
			return sr.Primary == "node-B" && sr.Term == 2 && sr.MinCommittedTerm == 2 && rep != nil && rep.IsOpen()
		})
		if _, err := gc.nodes["node-B"].SendReport(ctx); err != nil {
			t.Fatalf("node-B SendReport post-barrier: %v", err)
		}
		if _, err := gc.client.RefreshTable(ctx); err != nil {
			t.Fatalf("RefreshTable: %v", err)
		}

		// Write new committed runs on Node B in Term 2 (absent from crashed Node A).
		term2Runs := make([]statev2.ID, 4)
		for i := range term2Runs {
			id := gateRunID(uint64(gc.clk.NowMS()), uint64(100+i))
			if _, err := gc.svc.Create(ctx, gateCreateState(id, "", 0)); err != nil {
				t.Fatalf("Create Term 2 run %d: %v", i, err)
			}
			if _, err := gc.svc.SaveStep(ctx, id, "s2", []byte(fmt.Sprintf(`{"term":2,"i":%d}`, i))); err != nil {
				t.Fatalf("SaveStep Term 2 run %d: %v", i, err)
			}
			term2Runs[i] = id
		}

		// Crash Node B as well (now BOTH A and B are down).
		gc.crashNode("node-B", sim.PowerLossDropAll)

		// Advance clock past Node B's lease and NodeDeadAfter.
		gc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 2500*time.Millisecond)

		// Restart stale Node A FIRST with fresh BootID "boot-A-2".
		nodeA2 := gc.restartNode("node-A", "boot-A-2")
		if _, err := nodeA2.SendReport(ctx); err != nil {
			t.Fatalf("node-A SendReport: %v", err)
		}

		// Assert CmdRegisterNode did NOT wipe shards and Node A's stale WAL is at Term 1.
		srBeforeStep, ok := gc.coord.Table().Shard(1)
		if !ok || len(srBeforeStep.Replicas) != 2 || srBeforeStep.MinCommittedTerm != 2 {
			t.Fatalf("unexpected shard 1 after node-A restart: %+v", srBeforeStep)
		}
		if repA := nodeA2.Replica(1).BuildReport(); repA.LastTerm != 1 {
			t.Fatalf("expected stale node-A LastTerm=1, got %d", repA.LastTerm)
		}

		// Controller MUST REJECT Node A (LastTerm=1 < MinCommittedTerm=2)!
		if err := gc.ctrl.Step(ctx); err != nil {
			t.Fatalf("Controller.Step with only stale node-A: %v", err)
		}
		srAfterStaleStep, _ := gc.coord.Table().Shard(1)
		if srAfterStaleStep.Primary == "node-A" {
			t.Fatalf("stale node-A (Term 1 < MinCommittedTerm 2) was illegally elected primary!")
		}

		// Also verify direct Table.Apply rejects stale CandidateTerm with ErrStaleCandidateTerm.
		if _, err := gc.coord.Propose(ctx, cluster.Command{
			Type:                 cluster.CmdElectPrimary,
			ShardID:              1,
			ExpectedEpoch:        srAfterStaleStep.Epoch,
			NodeID:               "node-A",
			CandidateTerm:        1,
			AuthoritativeRestart: true,
		}); !errors.Is(err, cluster.ErrStaleCandidateTerm) {
			t.Fatalf("direct stale election: got err=%v, want ErrStaleCandidateTerm", err)
		}

		// Now restart Node B with fresh BootID "boot-B-2". Node B has durable Term 2
		// WAL + all Term 2 runs and MUST become the authoritative primary.
		nodeB2 := gc.restartNode("node-B", "boot-B-2")
		if _, err := nodeB2.SendReport(ctx); err != nil {
			t.Fatalf("node-B SendReport: %v", err)
		}
		if err := gc.ctrl.Step(ctx); err != nil {
			t.Fatalf("Controller.Step after node-B restart: %v", err)
		}

		waitUntil(t, 5*time.Second, "node-B elected authoritatively and open", func() bool {
			gc.clk.Advance(25 * time.Millisecond)
			_, _ = nodeB2.SendReport(ctx)
			sr, _ := gc.coord.Table().Shard(1)
			repB := nodeB2.Replica(1)
			return sr.Primary == "node-B" && sr.Term >= 2 && sr.MinCommittedTerm >= 2 && repB != nil && repB.IsOpen()
		})
		gc.sendAllReports(ctx)
		if _, err := gc.client.RefreshTable(ctx); err != nil {
			t.Fatalf("RefreshTable: %v", err)
		}

		// All Term 1 AND Term 2 runs must survive and remain readable.
		for i, id := range term1Runs {
			steps, err := gc.svc.LoadSteps(ctx, id)
			if err != nil || string(steps["s1"]) != fmt.Sprintf(`{"term":1,"i":%d}`, i) {
				t.Fatalf("Term 1 run %d missing/corrupt after recovery: steps=%v err=%v", i, steps, err)
			}
		}
		for i, id := range term2Runs {
			steps, err := gc.svc.LoadSteps(ctx, id)
			if err != nil || string(steps["s2"]) != fmt.Sprintf(`{"term":2,"i":%d}`, i) {
				t.Fatalf("Term 2 run %d missing/corrupt after recovery: steps=%v err=%v", i, steps, err)
			}
		}

		// Verify stale Node A catches up to Node B and rejoins InSync.
		var catchupTicks int
		waitUntil(t, 5*time.Second, "node-A catches up to Term 2 primary node-B", func() bool {
			gc.clk.Advance(10 * time.Millisecond)
			catchupTicks++
			if catchupTicks%10 == 0 {
				gc.sendAllReports(ctx)
			}
			sr, _ := gc.coord.Table().Shard(1)
			return slices.Contains(sr.InSync, "node-A")
		})
	})
}

// TestGateRF2DegradedRF1ImmediateDurability verifies that when a 2-node RF=2
// cluster loses a node across 20 run shards, all shards fail over cleanly to
// RF=1 on the surviving node, all pre- and post-failover writes are immediately
// durable on disk, and zero acknowledged runs are lost.
func TestGateRF2DegradedRF1ImmediateDurability(t *testing.T) {
	const (
		baseMS    = int64(1_750_000_000_000)
		numShards = 20
	)
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: baseMS,
		nodes: []gateNodeSpec{
			{ID: "node-A", AZ: "az-a"},
			{ID: "node-B", AZ: "az-b"},
		},
		rf:            2,
		numRunShards:  numShards,
		numIdemShards: 0,
		engineOpts: []engine.Option{
			engine.WithArenaBytes(32 << 20),
			engine.WithMaxOverflowBytes(32 << 20),
			engine.WithMaxRuns(512),
		},
	})
	ctx := context.Background()
	nodeA := gc.nodes["node-A"]

	// Helper to generate a RunID that deterministically hashes to targetShard.
	var idSeq uint64 = 1
	runIDForShard := func(targetShard uint32) statev2.ID {
		tbl := gc.coord.Table()
		nowMS := uint64(gc.clk.NowMS())
		for {
			idSeq++
			id := gateRunID(nowMS, idSeq)
			if sr, _, ok := tbl.RouteRun(id.RunID); ok && sr.ShardID == targetShard {
				return id
			}
		}
	}

	// 1. Seed durable runs across ALL 20 shards while RF=2.
	seededRuns := make([]statev2.ID, 0, numShards*2)
	for sid := uint32(1); sid <= numShards; sid++ {
		for range 2 {
			id := runIDForShard(sid)
			if _, err := gc.svc.Create(ctx, gateCreateState(id, "", 4<<10)); err != nil {
				t.Fatalf("seed Create on shard %d: %v", sid, err)
			}
			seededRuns = append(seededRuns, id)
		}
		_, durLSN, stagedLSN, _ := nodeA.Engine(sid).WALState()
		if durLSN < stagedLSN || durLSN == 0 {
			t.Fatalf("shard %d under RF=2 not immediately durable: durable=%d staged=%d", sid, durLSN, stagedLSN)
		}
	}

	// 2. Kill Node B -> Controller promotes Node A on Node B's shards (atomically
	// pruning dead Node B via NewInSync=[node-A]). Shards already owned by Node A
	// shrink dead Node B on their first primary write via primary AckTimeout.
	gc.crashNode("node-B", sim.PowerLossDropAll)

	for range 8 {
		gc.clk.Advance(300 * time.Millisecond)
		if _, err := nodeA.SendReport(ctx); err != nil {
			t.Fatalf("node-A SendReport: %v", err)
		}
	}
	if err := gc.ctrl.Step(ctx); err != nil {
		t.Fatalf("Controller.Step after node-B crash: %v", err)
	}

	waitUntil(t, 5*time.Second, "all 20 shards primary and open on node-A", func() bool {
		gc.clk.Advance(25 * time.Millisecond)
		_, _ = nodeA.SendReport(ctx)
		tbl := gc.coord.Table()
		for sid := uint32(1); sid <= numShards; sid++ {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary != "node-A" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodeA.Replica(sid)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	})

	if _, err := nodeA.SendReport(ctx); err != nil {
		t.Fatalf("node-A SendReport post-failover: %v", err)
	}
	if _, err := gc.client.RefreshTable(ctx); err != nil {
		t.Fatalf("RefreshTable: %v", err)
	}

	// 3. Verify post-failover writes on all 20 shards shrink dead Node B via the
	// live primary and commit with immediate WAL durability at RF=1.
	postFailoverRuns := make([]statev2.ID, 0, numShards)
	for sid := uint32(1); sid <= numShards; sid++ {
		id := runIDForShard(sid)
		doneCh := make(chan error, 1)
		go func() {
			_, err := gc.svc.Create(ctx, gateCreateState(id, "", 512))
			doneCh <- err
		}()
		waitUntil(t, 5*time.Second, fmt.Sprintf("RF=1 Create on shard %d", sid), func() bool {
			select {
			case err := <-doneCh:
				if err != nil {
					t.Fatalf("RF=1 Create on shard %d: %v", sid, err)
				}
				return true
			default:
				gc.clk.Advance(25 * time.Millisecond)
				_, _ = nodeA.SendReport(ctx)
				return false
			}
		})
		sr, _ := gc.coord.Table().Shard(sid)
		if len(sr.InSync) != 1 || sr.InSync[0] != "node-A" {
			t.Fatalf("shard %d InSync after RF=1 write = %v, want [node-A]", sid, sr.InSync)
		}
		_, durLSN, stagedLSN, _ := nodeA.Engine(sid).WALState()
		if durLSN < stagedLSN || durLSN == 0 {
			t.Fatalf("shard %d under RF=1 not immediately durable: durable=%d staged=%d", sid, durLSN, stagedLSN)
		}
		postFailoverRuns = append(postFailoverRuns, id)
	}

	// Verify every seeded and post-failover run remains readable.
	for i, id := range append(seededRuns, postFailoverRuns...) {
		if ok, err := gc.svc.Exists(ctx, id); err != nil || !ok {
			t.Fatalf("run #%d missing after RF=1 failover: (%v, %v)", i, ok, err)
		}
	}
}

// TestGateDeleteVsInFlightSaveStepDepositionAndPoisonFree hammers a replicated
// shard with concurrent SaveStep, LoadSteps, LoadMetadata, and Delete goroutines
// under engine.WithPoisonOnFree(true) while repeatedly triggering primary
// deposition (HandleFence + catchup + failover) via both WAL
// rebuild and full catchup.
func TestGateDeleteVsInFlightSaveStepDepositionAndPoisonFree(t *testing.T) {
	runCase := func(t *testing.T, forceCatchup bool) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_750_000_000, 0).UTC())
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := cluster.NewMemTransport(clk)

		buildNode := func(nodeID string, seed uint64) *testReplicaNode {
			walFS := sim.NewSimFS(sim.NewRand(seed))
			coldFS := sim.NewSimFS(sim.NewRand(seed + 100))
			auxFS := sim.NewSimFS(sim.NewRand(seed + 200))
			w, err := wal.Open(walFS,
				wal.WithClock(clk),
				wal.WithPerShardLSN(true),
				wal.WithSegmentBytes(128<<10),
			)
			if err != nil {
				t.Fatalf("wal.Open %s: %v", nodeID, err)
			}
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			reclaimer := cluster.NewDeferredReclaimer()
			eng, err := engine.New(
				engine.WithClock(clk),
				engine.WithShardID(1),
				engine.WithSharedWAL(walCoord),
				engine.WithArenaBytes(32<<20),
				engine.WithMaxOverflowBytes(32<<20),
				engine.WithMaxRuns(4096),
				engine.WithPoisonOnFree(true),
				engine.WithColdStore(coldFS),
				engine.WithReclaimHookWithLSN(reclaimer.Hook),

				engine.WithKeyTTL(24*time.Hour),
			)
			if err != nil {
				_ = walCoord.Close()
				t.Fatalf("engine.New %s: %v", nodeID, err)
			}
			addr := nodeID + ":9000"
			bootID := "b1"
			if nodeID == "node-2" {
				bootID = "b2"
			}
			rep, err := cluster.NewReplica(cluster.ReplicaConfig{
				ShardID:           1,
				NodeID:            nodeID,
				BootID:            bootID,
				SelfAddr:          addr,
				Clock:             clk,
				WALCoord:          walCoord,
				Coordinator:       coord,
				Transport:         mt.Client(addr),
				Engine:            eng,
				DeferredReclaimer: reclaimer,
				AckTimeout:        5 * time.Second,
			})
			if err != nil {
				_ = eng.Close()
				_ = walCoord.Close()
				t.Fatalf("NewReplica %s: %v", nodeID, err)
			}
			mt.Register(addr, rep.HandleRPC)
			return &testReplicaNode{
				id:        nodeID,
				addr:      addr,
				walFS:     walFS,
				coldFS:    coldFS,
				auxFS:     auxFS,
				walCoord:  walCoord,
				eng:       eng,
				reclaimer: reclaimer,
				replica:   rep,
			}
		}

		n1 := buildNode("node-1", 4001)
		defer n1.close()
		n2 := buildNode("node-2", 4002)
		defer n2.close()
		nodes := map[string]*testReplicaNode{"node-1": n1, "node-2": n2}

		tbl, err := coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdInit,
			Nodes: []cluster.NodeRow{
				{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
				{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
			},
			RF:           2,
			NumRunShards: 1,
		})
		if err != nil {
			t.Fatalf("CmdInit: %v", err)
		}
		if err := n2.replica.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("n2 ApplyTable: %v", err)
		}
		if err := n1.replica.ApplyTable(ctx, tbl); err != nil {
			t.Fatalf("n1 ApplyTable: %v", err)
		}
		grantLease(n1.replica, clk, 60*time.Second)
		grantLease(n2.replica, clk, 60*time.Second)

		// Wait until Term 1 barrier replicates to follower n2.
		waitUntil(t, 3*time.Second, "initial barrier replicated", func() bool {
			clk.Advance(2 * time.Millisecond)
			r := n1.replica.Replicator()
			return r != nil && r.PeerAckedLSN("node-2") >= 1
		})

		// Track all active run IDs and an exact ground-truth ledger of every
		// acknowledged mutation shared among concurrent workers.
		var (
			poolMu          sync.RWMutex
			poolIDs         []statev2.ID
			allRunIDs       []statev2.ID
			ackedCreates    = make(map[ulid.ULID]bool)
			ackedDeletes    = make(map[ulid.ULID]bool)
			attemptedDelete = make(map[ulid.ULID]bool)
			ackedSteps      = make(map[ulid.ULID]map[string][]byte)
			idCounter       atomic.Uint64
			curPrim         atomic.Pointer[testReplicaNode]
		)
		curPrim.Store(n1)

		seedRun := func(eng *engine.Engine) (statev2.ID, bool) {
			seq := idCounter.Add(1)
			id := gateRunID(uint64(clk.NowMS()), seq)
			if _, err := statestore.NewEngineService(eng).Create(ctx, gateCreateState(id, "", 256)); err != nil {
				return statev2.ID{}, false
			}
			poolMu.Lock()
			poolIDs = append(poolIDs, id)
			allRunIDs = append(allRunIDs, id)
			ackedCreates[id.RunID] = true
			poolMu.Unlock()
			return id, true
		}

		for range 12 {
			if _, ok := seedRun(n1.eng); !ok {
				t.Fatalf("initial seedRun failed")
			}
		}

		stopWorkers := make(chan struct{})
		stopClock := make(chan struct{})

		// Pump SimClock in the background so replication retries, timeouts, and
		// catchup timers progress cleanly while concurrent workers run.
		var clockWG sync.WaitGroup
		clockWG.Add(1)
		go func() {
			defer clockWG.Done()
			ticker := time.NewTicker(1 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopClock:
					return
				case <-ticker.C:
					clk.Advance(5 * time.Millisecond)
				}
			}
		}()

		var (
			workersWG sync.WaitGroup
			stepSeq   atomic.Uint64
		)

		pickRun := func(rng *sim.Rand) (statev2.ID, bool) {
			poolMu.RLock()
			defer poolMu.RUnlock()
			if len(poolIDs) == 0 {
				return statev2.ID{}, false
			}
			return poolIDs[rng.IntN(len(poolIDs))], true
		}

		// Launch 2 SaveStep writers, 2 LoadSteps/LoadMetadata readers, and 2 Delete+Create churners.
		for w := range 6 {
			workerID := w
			workersWG.Add(1)
			go func() {
				defer workersWG.Done()
				rng := sim.NewRand(uint64(8000 + workerID))
				payload := bytes.Repeat([]byte("x"), 2048)
				stepJSON := append(append([]byte(`{"v":"`), payload...), []byte(`"}`)...)
				for {
					select {
					case <-stopWorkers:
						return
					default:
					}
					prim := curPrim.Load()
					if prim == nil {
						runtime.Gosched()
						continue
					}
					switch workerID % 3 {
					case 0: // SaveStep writer
						if prim.replica.CheckPrimaryWrite() != nil {
							runtime.Gosched()
							continue
						}
						id, ok := pickRun(rng)
						if !ok {
							continue
						}
						s := stepSeq.Add(1)
						stepKey := fmt.Sprintf("st-%d", s)
						opCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
						_, err := statestore.NewEngineService(prim.eng).SaveStep(opCtx, id, stepKey, stepJSON)
						cancel()
						if err == nil {
							poolMu.Lock()
							if ackedSteps[id.RunID] == nil {
								ackedSteps[id.RunID] = make(map[string][]byte)
							}
							ackedSteps[id.RunID][stepKey] = append([]byte(nil), stepJSON...)
							poolMu.Unlock()
						}
					case 1: // LoadSteps + LoadMetadata reader
						if prim.replica.CheckPrimaryRead() != nil {
							runtime.Gosched()
							continue
						}
						id, ok := pickRun(rng)
						if !ok {
							continue
						}
						primSvc := statestore.NewEngineService(prim.eng)
						_, _ = primSvc.LoadSteps(ctx, id)
						_, _ = primSvc.LoadMetadata(ctx, id)
					case 2: // Delete + Create overlapping run churner
						if prim.replica.CheckPrimaryWrite() != nil {
							runtime.Gosched()
							continue
						}
						if rng.IntN(2) == 0 {
							id, ok := pickRun(rng)
							if ok {
								poolMu.Lock()
								attemptedDelete[id.RunID] = true
								poolMu.Unlock()
								opCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
								err := statestore.NewEngineService(prim.eng).Delete(opCtx, id)
								cancel()
								if err == nil {
									poolMu.Lock()
									ackedDeletes[id.RunID] = true
									poolMu.Unlock()
								}
							}
						} else {
							seedRun(prim.eng)
						}
					}
					time.Sleep(250 * time.Microsecond)
				}
			}()
		}

		// Trigger 4 rounds of primary deposition + failover + deposition recovery
		// while workers actively hammer SaveStep, LoadSteps, LoadMetadata, and Delete.
		for round := range 4 {
			time.Sleep(25 * time.Millisecond)

			oldP := curPrim.Load()
			newPID := "node-2"
			if oldP.id == "node-2" {
				newPID = "node-1"
			}
			newP := nodes[newPID]

			// In CatchupRejoin mode, elect newP with NewInSync=[newP] so oldP
			// rejoins via catchup while workers hammer newP.  In
			// RebuildFromWAL mode, keep oldP in NewInSync=[newP, oldP] so newP
			// reconciles any uncommitted suffix on oldP in-band via
			// NeedTruncate -> ModeRecovering (TruncateWAL + RebuildFromWAL).
			sr, _ := coord.Table().Shard(1)
			newTerm, _, _, _ := newP.eng.WALState()
			newInSync := []string{newP.id}
			if !forceCatchup {
				newInSync = []string{newP.id, oldP.id}
			}
			tblNext, err := coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdElectPrimary,
				ShardID:         1,
				ExpectedEpoch:   sr.Epoch,
				ExpectedTerm:    sr.Term,
				NodeID:          newP.id,
				CandidateBootID: coord.Table().Nodes[newP.id].BootID,
				CandidateTerm:   newTerm,
				NewInSync:       newInSync,
			})
			if err != nil {
				t.Fatalf("round %d CmdElectPrimary(%s): %v", round, newP.id, err)
			}
			if err := oldP.replica.ApplyTable(ctx, tblNext); err != nil {
				t.Fatalf("round %d oldP ApplyTable: %v", round, err)
			}
			if err := newP.replica.ApplyTable(ctx, tblNext); err != nil {
				t.Fatalf("round %d newP ApplyTable: %v", round, err)
			}
			// Advance past the local LeaseTTL + MaxDrift wait and grant a lease so newP opens.
			clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 10*time.Millisecond)
			waitUntil(t, 5*time.Second, fmt.Sprintf("round %d newP %s open", round, newP.id), func() bool {
				grantLease(newP.replica, clk, 60*time.Second)
				return newP.replica.IsOpen()
			})
			curPrim.Store(newP)

			// Let workers hammer the new primary concurrently while oldP finishes
			// deposition recovery / catchup.
			time.Sleep(15 * time.Millisecond)

			if !forceCatchup {
				if err := oldP.replica.ApplyTable(ctx, coord.Table()); err != nil {
					t.Fatalf("round %d oldP ApplyTable: %v", round, err)
				}
			} else {
				catchupFS := sim.NewSimFS(sim.NewRand(uint64(50_000 + round)))
				if err := oldP.replica.ApplyTable(ctx, coord.Table()); err != nil {
					t.Fatalf("round %d oldP ApplyTable: %v", round, err)
				}
				if err := oldP.replica.RunCatchup(ctx, newP.addr, catchupFS); err != nil {
					t.Fatalf("round %d RunCatchup: %v", round, err)
				}
			}

			// Wait until oldP expands back into InSync and newP applies the updated table.
			waitDeadline := time.Now().Add(5 * time.Second)
			rejoined := false
			for time.Now().Before(waitDeadline) {
				cur, _ := coord.Table().Shard(1)
				if slices.Contains(cur.InSync, oldP.id) {
					rejoined = true
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if !rejoined {
				cur, _ := coord.Table().Shard(1)
				pt, pd, ps, ph := newP.eng.WALState()
				ft, fd, fs, fh := oldP.eng.WALState()
				var peerAck, repComm uint64
				if rep := newP.replica.Replicator(); rep != nil {
					peerAck = rep.PeerAckedLSN(oldP.id)
					repComm = rep.CommittedLSN()
				}
				t.Fatalf("timed out waiting for round %d %s rejoined InSync: shard=%+v newP(%s wal=t%d/d%d/s%d/h%x comm=%d repComm=%d tailMin=%d tailMax=%d peerAck=%d) oldP(%s mode=%s needC=%v wal=t%d/d%d/s%d/h%x comm=%d)",
					round, oldP.id, cur,
					newP.id, pt, pd, ps, ph, newP.eng.CommittedLSN(), repComm, newP.replica.Tail().MinLSN(), newP.replica.Tail().MaxLSN(), peerAck,
					oldP.id, oldP.replica.Mode(), oldP.replica.NeedsCatchup(), ft, fd, fs, fh, oldP.eng.CommittedLSN())
			}
			if err := newP.replica.ApplyTable(ctx, coord.Table()); err != nil {
				t.Fatalf("round %d newP ApplyTable after expand: %v", round, err)
			}
			if err := oldP.replica.ApplyTable(ctx, coord.Table()); err != nil {
				t.Fatalf("round %d oldP ApplyTable after expand: %v", round, err)
			}
		}

		// Stop worker goroutines cleanly and wait for full replication quiescence.
		close(stopWorkers)
		workersWG.Wait()

		finalPrim := curPrim.Load()
		finalFoll := n2
		if finalPrim.id == "node-2" {
			finalFoll = n1
		}

		// Flush any final staged records on primary and wait for follower to ack head.
		if rep := finalPrim.replica.Replicator(); rep != nil {
			flushCtx, flushCancel := context.WithTimeout(ctx, 5*time.Second)
			if _, err := rep.FlushPeers(flushCtx); err != nil {
				flushCancel()
				t.Fatalf("FlushPeers at quiescence: %v", err)
			}
			flushCancel()
		}

		close(stopClock)
		clockWG.Wait()

		// Verify post-quiescence bit-for-bit parity AND exact acknowledged-write
		// durability across both InSync replicas for EVERY run ID ever created.
		poolMu.RLock()
		checkedIDs := slices.Clone(allRunIDs)
		poolMu.RUnlock()

		finalPrimSvc := statestore.NewEngineService(finalPrim.eng)
		finalFollSvc := statestore.NewEngineService(finalFoll.eng)
		for _, id := range checkedIDs {
			exP, errP := finalPrimSvc.Exists(ctx, id)
			exF, errF := finalFollSvc.Exists(ctx, id)
			if errP != nil || errF != nil || exP != exF {
				pt, pd, ps, ph := finalPrim.eng.WALState()
				ft, fd, fs, fh := finalFoll.eng.WALState()
				tStats := finalPrim.replica.Tail().Stats()
				var peerAck uint64
				if rep := finalPrim.replica.Replicator(); rep != nil {
					peerAck = rep.PeerAckedLSN(finalFoll.id)
				}
				sr, _ := coord.Table().Shard(1)
				t.Fatalf("run %s Exists divergence: primary=(%v,%v) follower=(%v,%v) | primWAL=(t=%d d=%d s=%d h=%x comm=%d) follWAL=(t=%d d=%d s=%d h=%x comm=%d) tail=%+v peerAck=%d shard=%+v",
					id.RunID, exP, errP, exF, errF, pt, pd, ps, ph, finalPrim.eng.CommittedLSN(), ft, fd, fs, fh, finalFoll.eng.CommittedLSN(), tStats, peerAck, sr)
			}
			poolMu.RLock()
			wasDeleted := ackedDeletes[id.RunID]
			delTried := attemptedDelete[id.RunID]
			wasCreated := ackedCreates[id.RunID]
			wantSteps := ackedSteps[id.RunID]
			poolMu.RUnlock()
			if wasDeleted && exP {
				t.Fatalf("run %s was acknowledged deleted but resurrected after deposition/catchup", id.RunID)
			}
			if wasCreated && !delTried && !exP {
				t.Fatalf("run %s was acknowledged created (and never deleted) but lost after deposition/catchup", id.RunID)
			}
			if !exP {
				continue
			}
			mdP, errP := finalPrimSvc.LoadMetadata(ctx, id)
			mdF, errF := finalFollSvc.LoadMetadata(ctx, id)
			if errP != nil || errF != nil {
				t.Fatalf("run %s LoadMetadata error: primary=%v follower=%v", id.RunID, errP, errF)
			}
			if mdP.Metrics.StepCount != mdF.Metrics.StepCount || !slices.Equal(mdP.Stack, mdF.Stack) {
				t.Fatalf("run %s metadata mismatch: primary=(steps=%d stack=%v) follower=(steps=%d stack=%v)",
					id.RunID, mdP.Metrics.StepCount, mdP.Stack, mdF.Metrics.StepCount, mdF.Stack)
			}
			stepsP, errP := finalPrimSvc.LoadSteps(ctx, id)
			stepsF, errF := finalFollSvc.LoadSteps(ctx, id)
			if errP != nil || errF != nil || len(stepsP) != len(stepsF) {
				t.Fatalf("run %s LoadSteps count mismatch: primary=(%d,%v) follower=(%d,%v)",
					id.RunID, len(stepsP), errP, len(stepsF), errF)
			}
			for k, wantVal := range wantSteps {
				gotP, okP := stepsP[k]
				if !okP || !bytes.Equal(gotP, wantVal) {
					t.Fatalf("run %s acknowledged step %q lost or corrupted (present=%v)", id.RunID, k, okP)
				}
			}
			for k, vp := range stepsP {
				if vf, ok := stepsF[k]; !ok || !bytes.Equal(vp, vf) {
					t.Fatalf("run %s step %q bytes mismatch between primary and follower", id.RunID, k)
				}
			}
		}
	}

	t.Run("RebuildFromWAL", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("CatchupRejoin", func(t *testing.T) {
		runCase(t, true)
	})
}

// TestGateSharedWALMultiShardRejoinAndStalledCatchup verifies a 2-node cluster
// with 64 run shards sharing one NodeWALCoordinator per node (64 KiB segments):
//  1. Writing 1 dirty run on an idle shard while hammering 62 other shards
//     rotates multiple WAL segments; ReplayShardRange on the idle shard reads
//     only that shard's spans without scanning unrelated segments.
//  2. A stalled catchup on the 64th shard NEVER pins the shared node WAL
//     (sealed segments reclaim once shards flush) and aborts cleanly, releasing
//     its pinned snapshot (ActiveCatchupSessions() == 0).
func TestGateSharedWALMultiShardRejoinAndStalledCatchup(t *testing.T) {
	const (
		baseMS    = int64(1_750_000_000_000)
		numShards = 64
	)
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: baseMS,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:              2,
		numRunShards:    numShards,
		numIdemShards:   0,
		walSegmentBytes: 64 << 10,
		disableLZ4WAL:   true,
		engineOpts: []engine.Option{
			engine.WithArenaBytes(12 << 20),
			engine.WithMaxOverflowBytes(12 << 20),
			engine.WithMaxRuns(64),
		},
	})
	ctx := context.Background()

	// Pick idle shard (shard 1, 0-based index 0) and stalled-catchup shard
	// (shard 64, 0-based index 63), both hosted on both n1 and n2.
	const (
		idleShardID    uint32 = 1
		catchupShardID uint32 = 64
	)
	srCatchup, ok := gc.coord.Table().Shard(catchupShardID)
	if !ok {
		t.Fatalf("shard %d not found", catchupShardID)
	}
	catchupPrimID := srCatchup.Primary
	catchupFollID := "n1"
	if catchupPrimID == "n1" {
		catchupFollID = "n2"
	}
	primNode := gc.nodes[catchupPrimID]
	follNode := gc.nodes[catchupFollID]
	primWALFS := gc.disks[catchupPrimID].walFS

	var seq uint64 = 1
	runIDForShard := func(target uint32) statev2.ID {
		tbl := gc.coord.Table()
		nowMS := uint64(gc.clk.NowMS())
		for {
			seq++
			id := gateRunID(nowMS, seq)
			if sr, _, ok := tbl.RouteRun(id.RunID); ok && sr.ShardID == target {
				return id
			}
		}
	}

	// 1. Write 1 dirty run on the idle shard (do NOT flush it yet).
	idleRun := runIDForShard(idleShardID)
	if _, err := gc.svc.Create(ctx, gateCreateState(idleRun, "", 1024)); err != nil {
		t.Fatalf("Create idle shard run: %v", err)
	}

	// seed shard 64 with runs and flush them to cold blocks so snapshot transfer
	// transfers real cold block chunks.
	catchupRuns := make([]statev2.ID, 4)
	for i := range catchupRuns {
		id := runIDForShard(catchupShardID)
		if _, err := gc.svc.Create(ctx, gateCreateState(id, "", 8<<10)); err != nil {
			t.Fatalf("Create catchup shard run %d: %v", i, err)
		}
		if err := primNode.Engine(catchupShardID).FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun on catchup shard: %v", err)
		}
		catchupRuns[i] = id
	}

	// 2. Hammer shards 2..63 so the shared node WAL rotates multiple 64 KiB segments.
	runsByShard := make(map[uint32][]statev2.ID, numShards)
	runsByShard[idleShardID] = []statev2.ID{idleRun}
	for sid := uint32(2); sid < catchupShardID; sid++ {
		for range 2 {
			id := runIDForShard(sid)
			if _, err := gc.svc.Create(ctx, gateCreateState(id, "", 6<<10)); err != nil {
				t.Fatalf("hammer Create shard %d: %v", sid, err)
			}
			runsByShard[sid] = append(runsByShard[sid], id)
		}
	}
	if err := primNode.WALCoordinator().WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	walStatsBefore := primNode.WALCoordinator().WAL().Stats()
	if walStatsBefore.SealedSegments < 4 {
		t.Fatalf("expected >= 4 sealed WAL segments after hammering 62 shards, got %d", walStatsBefore.SealedSegments)
	}

	// 3. Verify ReplayShardRange on the idle shard reads ONLY the idle shard's spans
	// without scanning the unrelated segments written by shards 2..63.
	totalDurableBytes := primWALFS.Stats().TotalDurableBytes
	bytesReadBefore := primWALFS.Stats().BytesRead
	var idleReplayed int
	if err := primNode.WALCoordinator().WAL().ReplayShardRange(idleShardID, 0, 0, func(rec wal.Record) error {
		if rec.ShardID != idleShardID {
			t.Fatalf("ReplayShardRange(%d) yielded record for unrelated shard %d", idleShardID, rec.ShardID)
		}
		idleReplayed++
		return nil
	}); err != nil {
		t.Fatalf("ReplayShardRange(%d): %v", idleShardID, err)
	}
	deltaBytesRead := primWALFS.Stats().BytesRead - bytesReadBefore
	if idleReplayed == 0 {
		t.Fatalf("expected ReplayShardRange(%d) to yield >= 1 record", idleShardID)
	}
	if deltaBytesRead >= totalDurableBytes/2 || deltaBytesRead >= 64<<10 {
		t.Fatalf("ReplayShardRange(%d) scanned too much data: read=%d bytes out of totalDurable=%d bytes",
			idleShardID, deltaBytesRead, totalDurableBytes)
	}

	// 4.  Start a Catchup on shard 64 whose cold block chunk transfer stalls
	// via MemTransport.SetDropHook.
	chunkStalledCh := make(chan struct{}, 1)
	releaseStallCh := make(chan struct{})
	gc.mt.SetDropHook(func(_, _ string, msgID uint8, payload []byte, _ bool) error {
		if msgID == cluster.MsgCatchupBlockChunkReq && len(payload) >= 4 && binary.LittleEndian.Uint32(payload[0:4]) == catchupShardID {
			select {
			case chunkStalledCh <- struct{}{}:
			default:
			}
			<-releaseStallCh
			return cluster.ErrCatchupStalled
		}
		return nil
	})

	catchupFS := sim.NewSimFS(sim.NewRand(99_999))
	catchupErrCh := make(chan error, 1)
	go func() {
		catchupErrCh <- follNode.Replica(catchupShardID).RunFullCatchup(ctx, gc.nodeSpecs[catchupPrimID].Addr, catchupFS)
	}()

	select {
	case <-chunkStalledCh:
	case <-time.After(5 * time.Second):
		close(releaseStallCh)
		t.Fatalf("timed out waiting for shard 64 catchup chunk request to hit drop hook")
	}

	primRep64 := primNode.Replica(catchupShardID)
	if active := primRep64.ActiveCatchupSessions(); active != 1 {
		close(releaseStallCh)
		t.Fatalf("expected ActiveCatchupSessions() == 1 while stalled, got %d", active)
	}

	// 5. While shard 64's catchup is stalled, flush all dirty runs (including idle
	// shard 1) on primNode and reclaim sealed WAL segments: stalled catchup must
	// NEVER pin the shared node WAL!
	for sid := uint32(1); sid <= numShards; sid++ {
		eng := primNode.Engine(sid)
		for _, id := range runsByShard[sid] {
			_ = eng.FlushRun(id.RunID)
		}
		_, durLSN, _, _ := eng.WALState()
		primNode.WALCoordinator().UpdateCheckpoint(sid, durLSN+1)
	}

	reclaimed, err := primNode.WALCoordinator().Reclaim(0)
	if err != nil {
		close(releaseStallCh)
		t.Fatalf("WALCoordinator.Reclaim while catchup stalled: %v", err)
	}
	if reclaimed < walStatsBefore.SealedSegments-1 {
		close(releaseStallCh)
		t.Fatalf("expected stalled catchup NOT to pin shared node WAL: reclaimed=%d out of %d sealed segments",
			reclaimed, walStatsBefore.SealedSegments)
	}

	// 6. Release the stalled chunk request with ErrCatchupStalled and assert the
	// catchup aborts cleanly and unpins its snapshot (ActiveCatchupSessions() == 0).
	close(releaseStallCh)
	if err := <-catchupErrCh; err == nil {
		t.Fatalf("expected stalled RunCatchup to return an error, got nil")
	}
	gc.mt.SetDropHook(nil)

	waitUntil(t, 3*time.Second, "stalled catchup session unpinned", func() bool {
		return primRep64.ActiveCatchupSessions() == 0
	})

	// 7. Re-run catchup with healthy network and confirm shard 64 completes cleanly.
	if err := follNode.Replica(catchupShardID).RunCatchup(ctx, gc.nodeSpecs[catchupPrimID].Addr, sim.NewSimFS(sim.NewRand(99_998))); err != nil {
		t.Fatalf("healthy RunCatchup after stall: %v", err)
	}
	if active := primRep64.ActiveCatchupSessions(); active != 0 {
		t.Fatalf("expected ActiveCatchupSessions() == 0 after completed catchup, got %d", active)
	}
	for _, id := range catchupRuns {
		if ok, err := statestore.NewEngineService(follNode.Engine(catchupShardID)).Exists(ctx, id); err != nil || !ok {
			t.Fatalf("follower missing caught-up run %s: (%v, %v)", id.RunID, ok, err)
		}
	}
}

// TestGateAZBrownoutCircuitBreakerAndZeroRFDipTransfer verifies two availability
// invariants on a 3-node cross-AZ cluster (16 run shards, RF=2):
//  1. Injecting a 15ms cross-AZ latency spike for 5 simulated seconds across all
//     cross-AZ pairs triggers the controller's RF=1 circuit breaker / correlated
//     AZ brownout guard, preventing cluster-wide ShrinkInSync collapse.
//  2. After healing latency, executing planned TransferPrimary across all 16
//     shards never lets len(shard.InSync) dip below 2 at any table version.
func TestGateAZBrownoutCircuitBreakerAndZeroRFDipTransfer(t *testing.T) {
	const (
		baseMS    = int64(1_750_000_000_000)
		numShards = 16
	)
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: baseMS,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            2,
		numRunShards:  numShards,
		numIdemShards: 0,
		controllerCfg: &cluster.ControllerConfig{
			SlowFollowerThresholdUS:       8000, // 8 ms
			SlowFollowerDuration:          3 * time.Second,
			RF1CircuitBreakerRatio:        0.10,
			CorrelatedAZBrownoutThreshold: 2,
		},
	})
	ctx := context.Background()

	// Seed 1 run on every one of the 16 shards so we can drive small writes across
	// every shard during the cross-AZ latency spike.
	var seq uint64 = 1
	runs := make(map[uint32]statev2.ID, numShards)
	for sid := uint32(1); sid <= numShards; sid++ {
		tbl := gc.coord.Table()
		nowMS := uint64(gc.clk.NowMS())
		var id statev2.ID
		for {
			seq++
			cand := gateRunID(nowMS, seq)
			if sr, _, ok := tbl.RouteRun(cand.RunID); ok && sr.ShardID == sid {
				id = cand
				break
			}
		}
		if _, err := gc.svc.Create(ctx, gateCreateState(id, "", 0)); err != nil {
			t.Fatalf("seed Create shard %d: %v", sid, err)
		}
		runs[sid] = id
	}

	// Inject a 15ms cross-AZ latency spike across every cross-AZ node pair.
	addrs := []string{gc.nodeSpecs["n1"].Addr, gc.nodeSpecs["n2"].Addr, gc.nodeSpecs["n3"].Addr}
	setCrossAZLatency := func(d time.Duration) {
		for i := range addrs {
			for j := range addrs {
				if i == j {
					continue
				}
				gc.mt.SetLatency(addrs[i], addrs[j], d)
			}
		}
	}
	setCrossAZLatency(15 * time.Millisecond)

	// Run 5 simulated seconds of small writes across all 16 shards while advancing
	// SimClock, sending node reports, and stepping the Controller.
	const brownoutSteps = 25 // 25 * 200ms = 5s simulated time
	for step := range brownoutSteps {
		var wg sync.WaitGroup
		errCh := make(chan error, numShards)
		for sid := uint32(1); sid <= numShards; sid++ {
			runID := runs[sid]
			stepName := fmt.Sprintf("brownout-%d", step)
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := gc.svc.SaveStep(ctx, runID, stepName, []byte(`{"ok":true}`)); err != nil {
					errCh <- err
				}
			}()
		}

		// Advance SimClock in small slices so every 15ms cross-AZ RPC completes
		// cleanly until all 16 writes finish.
		doneWrites := make(chan struct{})
		go func() {
			wg.Wait()
			close(doneWrites)
		}()
		var advancedInStep time.Duration
		waitUntil(t, 5*time.Second, fmt.Sprintf("brownout batch %d writes complete", step), func() bool {
			select {
			case <-doneWrites:
				return true
			default:
				gc.clk.Advance(5 * time.Millisecond)
				advancedInStep += 5 * time.Millisecond
				return false
			}
		})
		close(errCh)
		for err := range errCh {
			t.Fatalf("SaveStep during brownout step %d: %v", step, err)
		}

		if rem := 200*time.Millisecond - advancedInStep; rem > 0 {
			gc.clk.Advance(rem)
		}
		gc.sendAllReports(ctx)
		if err := gc.ctrl.Step(ctx); err != nil {
			t.Fatalf("Controller.Step during brownout %d: %v", step, err)
		}
	}

	// Verify telemetry actually observed >8ms cross-AZ ack latency on the shards.
	observedHighP99 := 0
	reports := gc.coord.LatestReports()
	for _, rep := range reports {
		for _, sr := range rep.Report.Shards {
			for _, p99 := range sr.FollowerAckP99US {
				if p99 > 8000 {
					observedHighP99++
				}
			}
		}
	}
	if observedHighP99 < numShards/2 {
		t.Fatalf("expected cross-AZ brownout to register >8000us follower ack P99 on most shards, observed %d", observedHighP99)
	}

	// Assert the RF=1 circuit breaker / AZ brownout guard prevented cluster-wide
	// ShrinkInSync collapse: at most floor(0.10 * 16) = 1 shard may ever drop to RF=1.
	rf1Count := 0
	for sid := uint32(1); sid <= numShards; sid++ {
		sr, _ := gc.coord.Table().Shard(sid)
		if len(sr.InSync) < 2 {
			rf1Count++
		}
	}
	if rf1Count > 1 {
		t.Fatalf("circuit breaker failed during AZ brownout: %d/%d shards collapsed to RF=1 (max allowed <= 1)", rf1Count, numShards)
	}

	// Heal cross-AZ latency and verify any shrunk shard (if any) heals back to RF=2.
	setCrossAZLatency(0)
	if rf1Count > 0 {
		// Advance past AntiFlapCooldown (30s) with periodic lease renewals so any
		// shrunk follower re-expands into InSync before planned transfers.
		for range 35 {
			gc.clk.Advance(time.Second)
			gc.sendAllReports(ctx)
		}
		waitUntil(t, 5*time.Second, "all 16 shards back to RF=2 after heal", func() bool {
			gc.clk.Advance(10 * time.Millisecond)
			for sid := uint32(1); sid <= numShards; sid++ {
				sr, _ := gc.coord.Table().Shard(sid)
				if len(sr.InSync) < 2 {
					return false
				}
			}
			return true
		})
	}

	// Watch EVERY committed Table version while executing planned TransferPrimary
	// across ALL 16 shards: len(shard.InSync) must NEVER dip below 2!
	watchCtx, cancelWatch := context.WithCancel(ctx)
	var (
		minInSync atomic.Int32
		watchDone = make(chan struct{})
	)
	minInSync.Store(2)
	go func() {
		defer close(watchDone)
		ver := gc.coord.Table().Version
		for {
			next, err := gc.coord.Watch(watchCtx, ver)
			if err != nil || next == nil {
				return
			}
			ver = next.Version
			for sid := uint32(1); sid <= numShards; sid++ {
				if sr, ok := next.Shard(sid); ok {
					for {
						cur := minInSync.Load()
						if int32(len(sr.InSync)) >= cur || minInSync.CompareAndSwap(cur, int32(len(sr.InSync))) {
							break
						}
					}
				}
			}
		}
	}()

	for sid := uint32(1); sid <= numShards; sid++ {
		sr, _ := gc.coord.Table().Shard(sid)
		var target string
		for _, peer := range sr.InSync {
			if peer != sr.Primary {
				target = peer
				break
			}
		}
		if target == "" {
			cancelWatch()
			<-watchDone
			t.Fatalf("shard %d missing in-sync follower before TransferPrimary: %+v", sid, sr)
		}
		if err := gc.client.TransferPrimary(ctx, sid, target); err != nil {
			cancelWatch()
			<-watchDone
			t.Fatalf("TransferPrimary(shard=%d -> %s): %v", sid, target, err)
		}
		after, _ := gc.coord.Table().Shard(sid)
		if after.Primary != target {
			cancelWatch()
			<-watchDone
			t.Fatalf("shard %d primary after TransferPrimary = %s, want %s", sid, after.Primary, target)
		}
		// Keep leases fresh across all 16 transfers.
		gc.sendAllReports(ctx)
	}

	cancelWatch()
	<-watchDone

	if minInSync.Load() < 2 {
		t.Fatalf("RF dipped below 2 during planned TransferPrimary across 16 shards: min InSync=%d", minInSync.Load())
	}

	// Verify all 16 seeded runs remain readable with their brownout steps intact.
	for sid := uint32(1); sid <= numShards; sid++ {
		steps, err := gc.svc.LoadSteps(ctx, runs[sid])
		if err != nil {
			t.Fatalf("LoadSteps shard %d after transfers: %v", sid, err)
		}
		if len(steps) != brownoutSteps {
			t.Fatalf("shard %d step count = %d, want %d", sid, len(steps), brownoutSteps)
		}
	}
}

// TestGateClusterLinearizabilityMultiSeed runs a deterministic multi-seed fuzz
// suite (5 seeds x 150 operations) against a 3-node RF=2 cluster (4 run shards,
// 2 idem shards) verified step-by-step against statestoretest.Oracle, mixing Create,
// SaveStep, UpdateMetadata, SavePending, LoadMetadata, LoadSteps,
// LoadExecutionState, and Delete alongside injected TransferPrimary, temporary
// network partitions/heals, and primary failovers.
func TestGateClusterLinearizabilityMultiSeed(t *testing.T) {
	numSeeds := gateSeedCount("statestore.lin.seeds", *flagLinSeeds, 2)
	for _, f := range allGateEngineFactories() {
		t.Run(f.Name(), func(t *testing.T) {
			if f.Kind() == cluster.ShardKindRun {
				runGateClusterLinearizabilityMultiSeedRun(t, numSeeds)
				return
			}
			runGateClusterLinearizabilityMultiSeedForFactory(t, f, numSeeds)
		})
	}
}

func runGateClusterLinearizabilityMultiSeedRun(t *testing.T, numSeeds int) {
	const (
		opsPerRun = 150
		baseMS    = int64(1_750_000_000_000)
	)

	for seedIdx := range numSeeds {
		seed := uint64(700_000 + seedIdx*1009)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			gc := newGateCluster(t, gateClusterOpts{
				baseMS: baseMS,
				nodes: []gateNodeSpec{
					{ID: "n1", AZ: "az-a"},
					{ID: "n2", AZ: "az-b"},
					{ID: "n3", AZ: "az-c"},
				},
				rf:            2,
				numRunShards:  4,
				numIdemShards: 2,
				partitionable: true,
			})
			ctx := context.Background()
			rng := sim.NewRand(seed)
			oracle := statestoretest.NewOracle(gc.clk, sim.NewRand(seed+1))

			var (
				knownIDs   []statev2.ID
				knownKeys  []string
				nextSeq    uint64
				stepSeq    uint64
				faultCount int
			)

			// Helper: partition a node (network + coordinator), step failover or
			// shrink, then heal and wait until every shard returns to RF=2.
			injectPartitionAndHeal := func(failover bool) {
				// a primary can shrink a slow follower out of the in-sync set
				// between faults.  if the victim is then the only in-sync member
				// of a shard, no failover is possible and the shard stays down
				// until the victim heals.  so wait for RF=2 on every shard first.
				var rfTicks int
				waitUntilSim(t, gc.clk, 40*time.Second, "every shard back at RF=2 before the fault", func() bool {
					gc.advanceClock(10 * time.Millisecond)
					rfTicks++
					if rfTicks%10 == 0 {
						gc.sendAllReports(ctx)
					}
					for _, row := range gc.coord.Table().Shards {
						if len(row.InSync) != 2 || row.MinCommittedTerm != row.Term {
							return false
						}
					}
					return true
				}, gc.shardDiag)

				tbl := gc.coord.Table()
				targetShard := tbl.RunShardIDs[rng.IntN(len(tbl.RunShardIDs))]
				sr, _ := tbl.Shard(targetShard)
				if len(sr.InSync) < 2 {
					return
				}

				var victim string
				if failover {
					victim = sr.Primary
				} else {
					for _, p := range sr.InSync {
						if p != sr.Primary {
							victim = p
							break
						}
					}
				}
				if victim == "" {
					return
				}

				victimAddr := gc.nodeSpecs[victim].Addr
				// Quiesce in-flight replication before advancing virtual time so
				// discrete SimClock jumps do not inflate ApplyReplicated latency samples.
				for _, row := range tbl.Shards {
					if pNode := gc.nodes[row.Primary]; pNode != nil {
						if pRep := pNode.Replica(row.ShardID); pRep != nil {
							if r := pRep.Replicator(); r != nil {
								fCtx, fCancel := context.WithTimeout(ctx, time.Second)
								_, _ = r.FlushPeers(fCtx)
								fCancel()
							}
						}
					}
				}
				// cut the victim from the coordinator before its peers.  in the other
				// order a victim primary can shrink a peer out of the in-sync set
				// first, and a shard whose in-sync set is only the victim has no
				// candidate for failover.
				gc.nodePart[victim].Store(true)
				gc.mt.Isolate(victimAddr)

				// Advance clock past LeaseTTL + MaxDrift + NodeDeadAfter while healthy
				// peers continue reporting so Controller performs failover / shrink.
				for range 8 {
					gc.advanceClock(300 * time.Millisecond)
					gc.sendAllReports(ctx)
				}
				if err := gc.ctrl.Step(ctx); err != nil {
					t.Fatalf("Controller.Step during partition(%s): %v", victim, err)
				}

				// Wait until every shard's active primary is open, barrier-confirmed,
				// and has reconciled the post-shrink epoch.
				var openTicks int
				waitUntilSim(t, gc.clk, 60*time.Second, "healthy primaries open during partition", func() bool {
					gc.advanceClock(25 * time.Millisecond)
					openTicks++
					if openTicks%10 == 0 {
						gc.sendAllReports(ctx)
					}
					curTbl := gc.coord.Table()
					for _, row := range curTbl.Shards {
						if row.Primary == "" || row.Primary == victim || row.MinCommittedTerm < row.Term {
							return false
						}
						rep := gc.nodes[row.Primary].Replica(row.ShardID)
						if rep == nil || !rep.IsOpen() || rep.BuildReport().Epoch < row.Epoch {
							return false
						}
					}
					return true
				}, gc.shardDiag)
				gc.sendAllReports(ctx)
				if _, err := gc.client.RefreshTable(ctx); err != nil {
					t.Fatalf("RefreshTable during partition: %v", err)
				}

				// Perform a linearizability read check while degraded to RF=1 on affected shards.
				if len(knownIDs) > 0 {
					probeID := knownIDs[rng.IntN(len(knownIDs))]
					gotEx, gotErr := gc.svc.Exists(ctx, probeID)
					wantEx, wantErr := oracle.Exists(ctx, probeID)
					if gotErr != nil || wantErr != nil || gotEx != wantEx {
						t.Fatalf("Exists during partition(%s): got=(%v,%v) want=(%v,%v)", victim, gotEx, gotErr, wantEx, wantErr)
					}
				}

				// Heal the partitioned node and wait for it to catch up and rejoin InSync
				// on all shards it hosts.
				gc.nodePart[victim].Store(false)
				gc.mt.Unisolate(victimAddr)
				if err := gc.nodes[victim].ReconcileTable(ctx, gc.coord.Table()); err != nil {
					t.Fatalf("victim ReconcileTable on heal: %v", err)
				}
				gc.sendAllReports(ctx)

				// Wait until healed victim rejoins all InSync sets.
				var healTicks int
				waitUntilSim(t, gc.clk, 40*time.Second, fmt.Sprintf("healed %s rejoins all InSync sets", victim), func() bool {
					gc.advanceClock(10 * time.Millisecond)
					healTicks++
					if healTicks%10 == 0 {
						gc.sendAllReports(ctx)
					}
					curTbl := gc.coord.Table()
					for _, row := range curTbl.Shards {
						if slices.Contains(row.Replicas, victim) && !slices.Contains(row.InSync, victim) {
							return false
						}
					}
					return true
				}, gc.shardDiag)
				// Advance SimClock past Replicator's max peer retry backoff (100ms)
				// in 1ms steps so any pre-heal retry timer on peers finishes cleanly.
				for range 150 {
					gc.advanceClock(1 * time.Millisecond)
				}
				gc.sendAllReports(ctx)
				if _, err := gc.client.RefreshTable(ctx); err != nil {
					t.Fatalf("RefreshTable after heal: %v", err)
				}
				faultCount++
			}

			injectTransferPrimary := func() {
				tbl := gc.coord.Table()
				targetShard := tbl.RunShardIDs[rng.IntN(len(tbl.RunShardIDs))]
				sr, _ := tbl.Shard(targetShard)
				var toNode string
				for _, p := range sr.InSync {
					if p != sr.Primary {
						toNode = p
						break
					}
				}
				if toNode == "" {
					return
				}
				if err := gc.client.TransferPrimary(ctx, targetShard, toNode); err != nil {
					t.Fatalf("TransferPrimary(shard=%d -> %s): %v", targetShard, toNode, err)
				}
				gc.sendAllReports(ctx)
				faultCount++
			}

			sameDomainErr := func(got, want error) bool {
				if got == nil && want == nil {
					return true
				}
				if got == nil || want == nil {
					return false
				}
				for _, sentinel := range []error{
					state.ErrIdentifierExists,
					state.ErrIdentifierTombstone,
					statev2.ErrRunNotFound,
					statev2.ErrDuplicateResponse,
					statev2.ErrIdempotentResponse,
				} {
					if errors.Is(want, sentinel) {
						return errors.Is(got, sentinel)
					}
				}
				return got.Error() == want.Error()
			}

			for op := range opsPerRun {
				// Periodically inject TransferPrimary, follower partition, or primary failover.
				if op > 10 && op%25 == 0 {
					switch (op / 25) % 3 {
					case 0:
						injectTransferPrimary()
					case 1:
						injectPartitionAndHeal(false)
					case 2:
						injectPartitionAndHeal(true)
					}
				}

				gc.clk.Advance(1 * time.Millisecond)
				if op%20 == 0 {
					gc.sendAllReports(ctx)
				}

				opCtx, opCancel := context.WithTimeout(ctx, 5*time.Second)
				checkOpTimeout := func(opName string, err error) {
					if errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("op %d %s timed out after 5s: %v", op, opName, err)
					}
				}

				roll := rng.IntN(100)
				switch {
				case len(knownIDs) == 0 || roll < 22:
					// Create (new run or colliding idempotency key).
					nextSeq++
					id := gateRunID(uint64(gc.clk.NowMS()), nextSeq)
					idemKey := fmt.Sprintf("k-%d-%d", seed, nextSeq)
					if len(knownKeys) > 0 && rng.IntN(4) == 0 {
						idemKey = knownKeys[rng.IntN(len(knownKeys))]
					}
					cs := gateCreateState(id, idemKey, 0)
					gotSt, gotErr := gc.svc.Create(opCtx, cs)
					checkOpTimeout("Create", gotErr)
					wantSt, wantErr := oracle.Create(ctx, cs)
					if !sameDomainErr(gotErr, wantErr) {
						t.Fatalf("op %d Create(key=%q): got err=%v, want err=%v", op, idemKey, gotErr, wantErr)
					}
					if gotErr == nil {
						if gotSt.Metadata.ID.RunID != wantSt.Metadata.ID.RunID {
							t.Fatalf("op %d Create RunID mismatch: got %s want %s", op, gotSt.Metadata.ID.RunID, wantSt.Metadata.ID.RunID)
						}
						knownIDs = append(knownIDs, id)
						knownKeys = append(knownKeys, idemKey)
					} else if errors.Is(wantErr, state.ErrIdentifierExists) {
						if gotSt.Metadata.ID.RunID != wantSt.Metadata.ID.RunID {
							t.Fatalf("op %d Create collision RunID mismatch: got %s want %s", op, gotSt.Metadata.ID.RunID, wantSt.Metadata.ID.RunID)
						}
					}

				case roll < 44:
					// SaveStep (fresh, idempotent retry, or duplicate conflict).
					id := knownIDs[rng.IntN(len(knownIDs))]
					stepSeq++
					stepID := fmt.Sprintf("step-%d", rng.IntN(6))
					data := []byte(fmt.Sprintf(`{"op":%d,"seq":%d}`, op, stepSeq%3))
					gotPend, gotErr := gc.svc.SaveStep(opCtx, id, stepID, data)
					checkOpTimeout("SaveStep", gotErr)
					wantPend, wantErr := oracle.SaveStep(ctx, id, stepID, data)
					if !sameDomainErr(gotErr, wantErr) {
						t.Fatalf("op %d SaveStep(%s, %s): got err=%v, want err=%v", op, id.RunID, stepID, gotErr, wantErr)
					}
					if (gotErr == nil || errors.Is(gotErr, statev2.ErrIdempotentResponse)) && gotPend != wantPend {
						t.Fatalf("op %d SaveStep hasPending=%v, want %v", op, gotPend, wantPend)
					}

				case roll < 54:
					// UpdateMetadata.
					id := knownIDs[rng.IntN(len(knownIDs))]
					mc := statev2.MutableConfig{
						RequestVersion: 2 + rng.IntN(3),
						ForceStepPlan:  rng.IntN(2) == 1,
						HasAI:          rng.IntN(2) == 1,
					}
					gotErr := gc.svc.UpdateMetadata(opCtx, id, mc)
					checkOpTimeout("UpdateMetadata", gotErr)
					wantErr := oracle.UpdateMetadata(ctx, id, mc)
					if !sameDomainErr(gotErr, wantErr) {
						t.Fatalf("op %d UpdateMetadata(%s): got err=%v, want err=%v", op, id.RunID, gotErr, wantErr)
					}

				case roll < 64:
					// SavePending.
					id := knownIDs[rng.IntN(len(knownIDs))]
					pending := []string{fmt.Sprintf("step-%d", rng.IntN(6)), fmt.Sprintf("step-%d", rng.IntN(6))}
					gotErr := gc.svc.SavePending(opCtx, id, pending)
					checkOpTimeout("SavePending", gotErr)
					wantErr := oracle.SavePending(ctx, id, pending)
					if !sameDomainErr(gotErr, wantErr) {
						t.Fatalf("op %d SavePending(%s): got err=%v, want err=%v", op, id.RunID, gotErr, wantErr)
					}

				case roll < 74:
					// LoadMetadata.
					id := knownIDs[rng.IntN(len(knownIDs))]
					gotMD, gotErr := gc.svc.LoadMetadata(opCtx, id)
					checkOpTimeout("LoadMetadata", gotErr)
					wantMD, wantErr := oracle.LoadMetadata(ctx, id)
					if !sameDomainErr(gotErr, wantErr) {
						t.Fatalf("op %d LoadMetadata(%s): got err=%v, want err=%v", op, id.RunID, gotErr, wantErr)
					}
					if gotErr == nil {
						if gotMD.Config.RequestVersion != wantMD.Config.RequestVersion ||
							gotMD.Config.ForceStepPlan != wantMD.Config.ForceStepPlan ||
							gotMD.Config.HasAI != wantMD.Config.HasAI ||
							gotMD.Metrics.StepCount != wantMD.Metrics.StepCount ||
							!slices.Equal(gotMD.Stack, wantMD.Stack) {
							t.Fatalf("op %d LoadMetadata(%s) mismatch: got=%+v want=%+v", op, id.RunID, gotMD, wantMD)
						}
					}

				case roll < 84:
					// LoadSteps.
					id := knownIDs[rng.IntN(len(knownIDs))]
					gotSteps, gotErr := gc.svc.LoadSteps(opCtx, id)
					checkOpTimeout("LoadSteps", gotErr)
					wantSteps, wantErr := oracle.LoadSteps(ctx, id)
					if !sameDomainErr(gotErr, wantErr) {
						t.Fatalf("op %d LoadSteps(%s): got err=%v, want err=%v", op, id.RunID, gotErr, wantErr)
					}
					if len(gotSteps) != len(wantSteps) {
						t.Fatalf("op %d LoadSteps(%s) len=%d, want %d", op, id.RunID, len(gotSteps), len(wantSteps))
					}
					for k, wv := range wantSteps {
						if gv, ok := gotSteps[k]; !ok || !bytes.Equal(gv, wv) {
							t.Fatalf("op %d LoadSteps(%s) step %q=%q, want %q", op, id.RunID, k, string(gv), string(wv))
						}
					}

				case roll < 92:
					// LoadExecutionState.
					id := knownIDs[rng.IntN(len(knownIDs))]
					gotES, gotErr := gc.svc.LoadExecutionState(opCtx, id, cluster.MaskMetadata|cluster.MaskSteps|cluster.MaskStack|cluster.MaskPending)
					checkOpTimeout("LoadExecutionState", gotErr)
					wantMD, wantErr := oracle.LoadMetadata(ctx, id)
					if !sameDomainErr(gotErr, wantErr) {
						t.Fatalf("op %d LoadExecutionState(%s): got err=%v, want err=%v", op, id.RunID, gotErr, wantErr)
					}
					if gotErr == nil {
						wantSteps, _ := oracle.LoadSteps(ctx, id)
						wantPending, _ := oracle.LoadPending(ctx, id)
						slices.Sort(gotES.Pending)
						if gotES.RunLSN == 0 ||
							gotES.Metadata.Metrics.StepCount != wantMD.Metrics.StepCount ||
							!slices.Equal(gotES.Stack, wantMD.Stack) ||
							!slices.Equal(gotES.Pending, wantPending) ||
							len(gotES.Steps) != len(wantSteps) {
							t.Fatalf("op %d LoadExecutionState(%s) mismatch: got=%+v wantMD=%+v wantSteps=%d wantPending=%v",
								op, id.RunID, gotES, wantMD, len(wantSteps), wantPending)
						}
					}

				default:
					// Delete.
					id := knownIDs[rng.IntN(len(knownIDs))]
					gotErr := gc.svc.Delete(opCtx, id)
					checkOpTimeout("Delete", gotErr)
					wantErr := oracle.Delete(ctx, id)
					if !sameDomainErr(gotErr, wantErr) {
						t.Fatalf("op %d Delete(%s): got err=%v, want err=%v", op, id.RunID, gotErr, wantErr)
					}
				}
				opCancel()
			}

			if faultCount < 3 {
				t.Fatalf("expected >= 3 injected faults during fuzz run, got %d", faultCount)
			}

			// Quiescence check: wait until every InSync follower has caught up to its
			// primary's CommittedLSN, then assert Primary == Follower == Oracle for
			// EVERY run ID ever generated in this seed.
			tbl := gc.coord.Table()
			for _, sid := range tbl.RunShardIDs {
				sr, _ := tbl.Shard(sid)
				if len(sr.InSync) != 2 {
					t.Fatalf("shard %d expected RF=2 at quiescence, got InSync=%v", sid, sr.InSync)
				}
				pRep := gc.nodes[sr.Primary].Replica(sid)
				if rep := pRep.Replicator(); rep != nil {
					flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					if _, err := rep.FlushPeers(flushCtx); err != nil {
						cancel()
						t.Fatalf("FlushPeers shard %d at quiescence: %v", sid, err)
					}
					cancel()
				}
			}

			for _, id := range knownIDs {
				sr, _, ok := tbl.RouteRun(id.RunID)
				if !ok {
					t.Fatalf("RouteRun(%s) failed at quiescence", id.RunID)
				}
				var follID string
				for _, peer := range sr.InSync {
					if peer != sr.Primary {
						follID = peer
						break
					}
				}
				primSvc := statestore.NewEngineService(gc.nodes[sr.Primary].Engine(sr.ShardID))
				follSvc := statestore.NewEngineService(gc.nodes[follID].Engine(sr.ShardID))

				wantEx, _ := oracle.Exists(ctx, id)
				primEx, errP := primSvc.Exists(ctx, id)
				follEx, errF := follSvc.Exists(ctx, id)
				if errP != nil || errF != nil || primEx != wantEx || follEx != wantEx {
					t.Fatalf("quiescence Exists(%s): oracle=%v primary=(%v,%v) follower=(%v,%v)",
						id.RunID, wantEx, primEx, errP, follEx, errF)
				}
				if !wantEx {
					continue
				}

				wantMD, _ := oracle.LoadMetadata(ctx, id)
				primMD, errP := primSvc.LoadMetadata(ctx, id)
				follMD, errF := follSvc.LoadMetadata(ctx, id)
				if errP != nil || errF != nil {
					t.Fatalf("quiescence LoadMetadata(%s): primary=%v follower=%v", id.RunID, errP, errF)
				}
				if primMD.Metrics.StepCount != wantMD.Metrics.StepCount ||
					follMD.Metrics.StepCount != wantMD.Metrics.StepCount ||
					!slices.Equal(primMD.Stack, wantMD.Stack) ||
					!slices.Equal(follMD.Stack, wantMD.Stack) {
					t.Fatalf("quiescence metadata mismatch(%s): oracle=(%d,%v) primary=(%d,%v) follower=(%d,%v)",
						id.RunID,
						wantMD.Metrics.StepCount, wantMD.Stack,
						primMD.Metrics.StepCount, primMD.Stack,
						follMD.Metrics.StepCount, follMD.Stack)
				}

				wantSteps, _ := oracle.LoadSteps(ctx, id)
				primSteps, errP := primSvc.LoadSteps(ctx, id)
				follSteps, errF := follSvc.LoadSteps(ctx, id)
				if errP != nil || errF != nil || len(primSteps) != len(wantSteps) || len(follSteps) != len(wantSteps) {
					t.Fatalf("quiescence LoadSteps(%s): oracle=%d primary=(%d,%v) follower=(%d,%v)",
						id.RunID, len(wantSteps), len(primSteps), errP, len(follSteps), errF)
				}
				for k, wv := range wantSteps {
					if !bytes.Equal(primSteps[k], wv) || !bytes.Equal(follSteps[k], wv) {
						t.Fatalf("quiescence step %q bytes mismatch on %s", k, id.RunID)
					}
				}
			}
		})
	}
}

type chaosRunLedger struct {
	id              statev2.ID
	idemKey         string
	baseMetaSize    int
	createdAcked    bool
	deleteAttempted bool
	deletedAcked    bool
	stepsAcked      map[string][]byte
	metaDeltaAcked  int
	metaDeltaMax    int
	claimWinners    int
	claimAmbiguous  bool
}

// TestGateAcknowledgedWriteDurabilityChaos runs a multi-seed fault-injection
// property test across (RF=2, T_wal=0), (RF=2, T_wal=5s), (RF=3, T_wal=0), and
// (RF=3, T_wal=5s), maintaining an exact ground-truth ledger of every
// client-acknowledged Create, SaveStep, IncrementMetadataSize, Delete, and
// ClaimFinalization across randomized crashes, quick/slow restarts, partitions,
// and planned primary transfers.
func TestGateAcknowledgedWriteDurabilityChaos(t *testing.T) {
	numSeeds := gateSeedCount("statestore.chaos.seeds", *flagChaosSeeds, 2)
	for _, f := range allGateEngineFactories() {
		t.Run(f.Name(), func(t *testing.T) {
			if f.Kind() == cluster.ShardKindRun {
				runGateAcknowledgedWriteDurabilityChaosRun(t, numSeeds)
				return
			}
			runGateAcknowledgedWriteDurabilityChaosForFactory(t, f, numSeeds)
		})
	}
}

func runGateAcknowledgedWriteDurabilityChaosRun(t *testing.T, numSeeds int) {
	if numSeeds < 1 {
		numSeeds = 1
	}

	type chaosProfile struct {
		name         string
		rf           int
		prodTopology bool
	}
	profiles := []chaosProfile{
		{name: "RF2", rf: 2},
		{name: "RF3", rf: 3},
		{name: "RF2_PROD", rf: 2, prodTopology: true},
		{name: "RF3_PROD", rf: 3, prodTopology: true},
	}

	for seedIdx := range numSeeds {
		prof := profiles[seedIdx%len(profiles)]
		seed := uint64(seedIdx + 1)
		t.Run(fmt.Sprintf("seed_%04d_%s", seed, prof.name), func(t *testing.T) {
			ctx := context.Background()
			rng := sim.NewRand(seed*7919 + 13)

			specs := make([]gateNodeSpec, prof.rf)
			azs := []string{"az-a", "az-b", "az-c"}
			for i := range prof.rf {
				specs[i] = gateNodeSpec{
					ID: fmt.Sprintf("n%d", i+1),
					AZ: azs[i%len(azs)],
				}
			}

			var conformRec atomic.Pointer[protocolTraceRecorder]
			gc := newGateCluster(t, gateClusterOpts{
				baseMS:         1_760_000_000_000 + int64(seed)*100_000,
				nodes:          specs,
				rf:             prof.rf,
				numRunShards:   1,
				numIdemShards:  1,
				reportInterval: 300 * time.Millisecond,
				prodTopology:   prof.prodTopology,
				// each kind has one shard, so the default RF=1 circuit breaker
				// blocks every shrink to one copy.  the partition rounds need
				// the primary to drop the follower it cannot reach.
				controllerCfg: &cluster.ControllerConfig{
					RF1CircuitBreakerRatio: 1,
				},
				traceSink: chaosConformSink(&conformRec),
				engineOpts: []engine.Option{
					engine.WithArenaBytes(4 << 20),
					engine.WithMaxOverflowBytes(4 << 20),
					engine.WithMaxRuns(256),
				},
			})

			initTbl := gc.coord.Table()
			shardID := initTbl.RunShardIDs[0]
			idemShardID := initTbl.IdemShardIDs[0]
			allShardIDs := []uint32{shardID, idemShardID}

			bootGen := make(map[string]int, prof.rf)
			for _, id := range gc.nodeOrder {
				bootGen[id] = 1
			}
			nextBootID := func(nodeID string) string {
				bootGen[nodeID]++
				return fmt.Sprintf("%s-boot-%d", nodeID, bootGen[nodeID])
			}

			// Track per-(shard, node, bootGen) maximum observed CommittedLSN so
			// any regression on a live replica fails immediately.
			maxCommittedByBoot := make(map[string]uint64)

			checkInvariants := func(stage string, quiesced bool) {
				t.Helper()
				tbl := gc.coord.Table()
				if err := tbl.ValidateInvariants(); err != nil {
					t.Fatalf("%s: routing table invariant violated: %v", stage, err)
				}
				for _, sid := range allShardIDs {
					if _, ok := tbl.Shard(sid); !ok {
						t.Fatalf("%s: shard %d missing from routing table", stage, sid)
					}
					openCount := 0
					for _, nid := range gc.nodeOrder {
						n := gc.nodes[nid]
						if n == nil {
							continue
						}
						rep := n.Replica(sid)
						if rep == nil {
							continue
						}
						isOpen := rep.IsOpen()
						mode := rep.Mode()
						var isFenced bool
						var commLSN uint64
						if eng := n.Engine(sid); eng != nil {
							isFenced = eng.IsFenced()
							commLSN = eng.CommittedLSN()
						} else if idem := n.IdemStore(sid); idem != nil {
							isFenced = idem.IsFenced()
							commLSN = idem.CommittedLSN()
						}
						if isOpen {
							openCount++
							if mode != cluster.ModePrimary {
								t.Fatalf("%s: shard %d node %s is open while mode=%s", stage, sid, nid, mode)
							}
							if isFenced {
								t.Fatalf("%s: shard %d node %s is open while backing store is fenced", stage, sid, nid)
							}
						}
						bootKey := fmt.Sprintf("%d:%s:%d", sid, nid, bootGen[nid])
						if prev, seen := maxCommittedByBoot[bootKey]; seen && commLSN < prev {
							t.Fatalf("%s: shard %d node %s (boot %d) CommittedLSN regressed from %d to %d",
								stage, sid, nid, bootGen[nid], prev, commLSN)
						}
						maxCommittedByBoot[bootKey] = commLSN

						if quiesced {
							if active := rep.ActiveCatchupSessions(); active != 0 {
								t.Fatalf("%s: shard %d node %s leaked %d active catchup sessions at quiescence", stage, sid, nid, active)
							}
						}
					}
					if openCount > 1 {
						t.Fatalf("%s: shard %d has %d simultaneously open primaries (split-brain)", stage, sid, openCount)
					}
				}
			}

			reclaimAllLiveWALs := func() {
				for _, nid := range gc.nodeOrder {
					if n := gc.nodes[nid]; n != nil {
						_, _ = n.ReclaimSharedWAL()
					}
				}
			}

			// Refresh table and drive reports + controller until all shards
			// have an open primary.
			waitPrimaryOpen := func(desc string) {
				t.Helper()
				ticks := 0
				waitUntil(t, 10*time.Second, desc, func() bool {
					gc.advanceClock(20 * time.Millisecond)
					ticks++
					if ticks%5 == 0 {
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
						checkInvariants(desc, false)
					}
					tbl := gc.coord.Table()
					for _, sid := range allShardIDs {
						sr, ok := tbl.Shard(sid)
						if !ok || sr.Primary == "" {
							return false
						}
						n := gc.nodes[sr.Primary]
						if n == nil || n.Replica(sid) == nil || !n.Replica(sid).IsOpen() || sr.MinCommittedTerm < sr.Term {
							return false
						}
					}
					return true
				})
				gc.sendAllReports(ctx)
				_, _ = gc.client.RefreshTable(ctx)
			}

			// Wait until all RF nodes are back in InSync and primaries are open
			// for every shard (both run shard and idempotency shard).
			waitFullISR := func(desc string) {
				t.Helper()
				ticks := 0
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					gc.advanceClock(20 * time.Millisecond)
					ticks++
					if ticks%5 == 0 {
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
						checkInvariants(desc, false)
					}
					tbl := gc.coord.Table()
					allReady := true
					for _, sid := range allShardIDs {
						sr, ok := tbl.Shard(sid)
						if !ok || sr.Primary == "" || len(sr.InSync) != prof.rf || sr.MinCommittedTerm < sr.Term {
							allReady = false
							break
						}
						n := gc.nodes[sr.Primary]
						if n == nil || n.Replica(sid) == nil || !n.Replica(sid).IsOpen() {
							allReady = false
							break
						}
					}
					if allReady {
						gc.sendAllReports(ctx)
						_, _ = gc.client.RefreshTable(ctx)
						return
					}
					time.Sleep(2 * time.Millisecond)
				}
				var diag string
				for _, sid := range allShardIDs {
					sr, _ := gc.coord.Table().Shard(sid)
					diag += fmt.Sprintf("\n  shard %d=%+v", sid, sr)
					for _, nid := range gc.nodeOrder {
						n := gc.nodes[nid]
						if n == nil || n.Replica(sid) == nil {
							diag += fmt.Sprintf(" %s=nil", nid)
							continue
						}
						rep := n.Replica(sid).BuildReport()
						nd, _ := gc.coord.Table().Node(nid)
						diag += fmt.Sprintf(" %s(mode=%s open=%v term=%d dur=%d app=%d comm=%d p99=%d deg=%v needC=%v canExp=%v)",
							nid, rep.Role, rep.Open, rep.Term, rep.DurableLSN, rep.AppliedLSN, rep.CommittedLSN,
							rep.LocalApplyP99US, nd.Degraded, rep.NeedsCatchup, gc.ctrl.CanExpandInSync(nid, sid, gc.clk.MonoNow()))
					}
				}
				t.Fatalf("timed out waiting for %s:%s", desc, diag)
			}

			// Run a client call while pumping SimClock in a helper goroutine so
			// internal client retry backoffs or replication timeouts advance smoothly.
			runWithClock := func(fn func()) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					fn()
				}()
				deadline := time.Now().Add(10 * time.Second)
				for {
					select {
					case <-done:
						return
					default:
						if time.Now().After(deadline) {
							t.Fatalf("client op timed out")
						}
						gc.advanceClock(2 * time.Millisecond)
						time.Sleep(100 * time.Microsecond)
					}
				}
			}

			ledger := make(map[ulid.ULID]*chaosRunLedger)
			var runOrder []ulid.ULID
			var seq uint64

			runWriteBurst := func(count int) {
				for range count {
					seq++
					id := gateRunID(uint64(gc.clk.NowMS()), seq)
					idemKey := fmt.Sprintf("chaos-%d-%d", seed, seq)
					var createErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						_, createErr = gc.svc.Create(opCtx, gateCreateState(id, idemKey, 64))
					})
					if createErr != nil {
						continue
					}
					var md statev2.Metadata
					var mdErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						md, mdErr = gc.svc.LoadMetadata(opCtx, id)
					})
					if mdErr != nil {
						t.Fatalf("LoadMetadata right after acknowledged Create(%s): %v", id.RunID, mdErr)
					}
					ent := &chaosRunLedger{
						id:           id,
						idemKey:      idemKey,
						baseMetaSize: md.Metrics.MetadataSize,
						createdAcked: true,
						stepsAcked:   make(map[string][]byte),
					}
					ledger[id.RunID] = ent
					runOrder = append(runOrder, id.RunID)

					// Save 2 steps on the new run.
					for stepIdx := range 2 {
						stepKey := fmt.Sprintf("s%d-%d", seq, stepIdx)
						stepBody := []byte(fmt.Sprintf(`{"seed":%d,"seq":%d,"step":%d}`, seed, seq, stepIdx))
						var stepErr error
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							_, stepErr = gc.svc.SaveStep(opCtx, id, stepKey, stepBody)
						})
						if stepErr == nil {
							ent.stepsAcked[stepKey] = stepBody
						}
					}

					// IncrementMetadataSize with randomized positive delta.
					delta := 10 + rng.IntN(90)
					var incErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						incErr = gc.svc.IncrementMetadataSize(opCtx, id, delta)
					})
					if incErr == nil {
						ent.metaDeltaAcked += delta
						ent.metaDeltaMax += delta
					} else if errors.Is(incErr, engine.ErrMutationOutcomeUnknown) {
						ent.metaDeltaMax += delta
					}

					// Exercise ClaimFinalization (documented at-least-once no-op on statestore.Service).
					for range 2 {
						var claim statev2.FinalizationClaim
						var claimErr error
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							claim, claimErr = gc.svc.ClaimFinalization(opCtx, md)
						})
						if claimErr != nil || !claim.Claimed() {
							t.Fatalf("run %s: ClaimFinalization no-op returned (%v, %v), want (true, nil)", id.RunID, claim.Claimed(), claimErr)
						}
						ent.claimWinners = 1
					}
				}

				// Delete one previously created non-deleted run on ~50% of bursts.
				if len(runOrder) >= 2 && rng.IntN(2) == 0 {
					for _, rid := range runOrder {
						ent := ledger[rid]
						if !ent.deletedAcked && !ent.deleteAttempted {
							ent.deleteAttempted = true
							var delErr error
							runWithClock(func() {
								opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
								defer cancel()
								delErr = gc.svc.Delete(opCtx, ent.id)
							})
							if delErr == nil {
								ent.deletedAcked = true
							}
							break
						}
					}
				}
			}

			verifyLedgerViaClient := func(stage string) {
				t.Helper()
				for _, rid := range runOrder {
					ent := ledger[rid]
					var exists bool
					var exErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						exists, exErr = gc.svc.Exists(opCtx, ent.id)
					})
					if exErr != nil {
						t.Fatalf("%s: Exists(%s) err=%v", stage, rid, exErr)
					}
					if ent.deletedAcked {
						if exists {
							t.Fatalf("%s: acknowledged deleted run %s resurrected", stage, rid)
						}
						if ent.idemKey != "" {
							seq++
							dupID := gateRunID(uint64(gc.clk.NowMS()), seq)
							var dupErr error
							runWithClock(func() {
								opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
								defer cancel()
								_, dupErr = gc.svc.Create(opCtx, gateCreateState(dupID, ent.idemKey, 32))
							})
							if !errors.Is(dupErr, state.ErrIdentifierTombstone) {
								t.Fatalf("%s: deleted run %s idemKey=%q allowed duplicate or wrong error: %v", stage, rid, ent.idemKey, dupErr)
							}
						}
						continue
					}
					if ent.createdAcked && !ent.deleteAttempted && !exists {
						t.Fatalf("%s: acknowledged created run %s lost", stage, rid)
					}
					if !exists {
						continue
					}
					if ent.idemKey != "" && !ent.deleteAttempted {
						seq++
						dupID := gateRunID(uint64(gc.clk.NowMS()), seq)
						var dupErr error
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							_, dupErr = gc.svc.Create(opCtx, gateCreateState(dupID, ent.idemKey, 32))
						})
						if !errors.Is(dupErr, state.ErrIdentifierExists) {
							t.Fatalf("%s: live run %s idemKey=%q allowed duplicate or wrong error: %v", stage, rid, ent.idemKey, dupErr)
						}
					}

					var md statev2.Metadata
					var mdErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						md, mdErr = gc.svc.LoadMetadata(opCtx, ent.id)
					})
					if mdErr != nil {
						t.Fatalf("%s: LoadMetadata(%s) err=%v", stage, rid, mdErr)
					}
					minMeta := ent.baseMetaSize + ent.metaDeltaAcked
					maxMeta := ent.baseMetaSize + ent.metaDeltaMax
					if md.Metrics.MetadataSize < minMeta || md.Metrics.MetadataSize > maxMeta {
						t.Fatalf("%s: run %s MetadataSize=%d outside [%d, %d] (lost or double-applied increment)",
							stage, rid, md.Metrics.MetadataSize, minMeta, maxMeta)
					}

					var steps map[string]json.RawMessage
					var stErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						steps, stErr = gc.svc.LoadSteps(opCtx, ent.id)
					})
					if stErr != nil {
						t.Fatalf("%s: LoadSteps(%s) err=%v", stage, rid, stErr)
					}
					for k, wantBody := range ent.stepsAcked {
						got, ok := steps[k]
						if !ok || !bytes.Equal(got, wantBody) {
							t.Fatalf("%s: run %s acknowledged step %q missing or mismatched (present=%v got=%q want=%q)",
								stage, rid, k, ok, string(got), string(wantBody))
						}
					}

					// ClaimFinalization is a documented no-op returning Claimed=true.
					if ent.claimWinners == 1 {
						var c2 statev2.FinalizationClaim
						var c2Err error
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							c2, c2Err = gc.svc.ClaimFinalization(opCtx, md)
						})
						if c2Err != nil || !c2.Claimed() {
							t.Fatalf("%s: re-ClaimFinalization(%s) = (%v, %v), want (true, nil)", stage, rid, c2.Claimed(), c2Err)
						}
					}
				}
			}

			rec := startChaosConform(t, gc, shardID, &conformRec)

			// Initial write burst.
			runWriteBurst(3)

			// Execute 3 randomized fault rounds per seed.
			for round := range 3 {
				sr, _ := gc.coord.Table().Shard(shardID)
				prim := sr.Primary
				var followers []string
				for _, id := range sr.InSync {
					if id != prim {
						followers = append(followers, id)
					}
				}
				if len(followers) == 0 {
					waitFullISR(fmt.Sprintf("round %d pre-fault full ISR", round))
					sr, _ = gc.coord.Table().Shard(shardID)
					prim = sr.Primary
					for _, id := range sr.InSync {
						if id != prim {
							followers = append(followers, id)
						}
					}
				}
				foll := followers[rng.IntN(len(followers))]
				faultKind := rng.IntN(10)

				switch faultKind {
				case 0:
					// Unplanned primary crash + quick restart (< NodeDeadAfter).
					gc.crashNode(prim, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(prim, nextBootID(prim))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d quick primary reboot open", round))
					waitFullISR(fmt.Sprintf("round %d quick primary reboot full ISR", round))

				case 1:
					// Unplanned primary crash + slow restart (> NodeDeadAfter + LeaseTTL).
					gc.crashNode(prim, sim.PowerLossDropAll)
					for range 8 {
						gc.clk.Advance(300 * time.Millisecond)
						gc.sendAllReports(ctx)
					}
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d slow primary failover open", round))
					runWriteBurst(2)
					gc.restartNode(prim, nextBootID(prim))
					waitFullISR(fmt.Sprintf("round %d slow primary restart full ISR", round))

				case 2:
					// Follower crash + quick restart (under T_wal=0 or T_wal=5s),
					// followed by writes and primary reboot to verify BootID
					// ejection prevents electing a DRAM-wiped follower.
					gc.crashNode(foll, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(foll, nextBootID(foll))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					runWriteBurst(2)
					waitFullISR(fmt.Sprintf("round %d follower quick reboot full ISR", round))
					// Now also crash + restart the primary so the surviving
					// previously-restarted follower takes over or survives.
					curSR, _ := gc.coord.Table().Shard(shardID)
					curPrim := curSR.Primary
					gc.crashNode(curPrim, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(curPrim, nextBootID(curPrim))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d post-follower-reboot primary crash open", round))
					waitFullISR(fmt.Sprintf("round %d post-follower-reboot full ISR", round))

				case 3:
					// Link partition between primary and follower + writes + heal
					// (exercises fast WAL-index delta rejoin).
					pAddr := gc.nodeSpecs[prim].Addr
					fAddr := gc.nodeSpecs[foll].Addr
					gc.mt.Partition(pAddr, fAddr)
					// Trigger hard-timeout shrink by initiating a write while partitioned.
					go func() {
						opCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
						defer cancel()
						_, _ = gc.svc.Create(opCtx, gateCreateState(gateRunID(uint64(gc.clk.NowMS()), 900_000+uint64(round)), "", 32))
					}()
					waitUntil(t, 5*time.Second, fmt.Sprintf("round %d partitioned follower shrunk", round), func() bool {
						gc.advanceClock(10 * time.Millisecond)
						s, _ := gc.coord.Table().Shard(shardID)
						return !slices.Contains(s.InSync, foll)
					})
					runWriteBurst(2)
					gc.mt.Heal(pAddr, fAddr)
					waitFullISR(fmt.Sprintf("round %d healed partition delta rejoin full ISR", round))

				case 4:
					// Planned zero-RF-dip TransferPrimary.
					waitFullISR(fmt.Sprintf("round %d pre-transfer full ISR", round))
					curSR, _ := gc.coord.Table().Shard(shardID)
					var target string
					for _, id := range curSR.InSync {
						if id != curSR.Primary {
							target = id
							break
						}
					}
					var txErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						txErr = gc.client.TransferPrimary(opCtx, shardID, target)
					})
					if txErr != nil {
						t.Fatalf("round %d TransferPrimary(%s->%s): %v", round, curSR.Primary, target, txErr)
					}
					waitPrimaryOpen(fmt.Sprintf("round %d post-transfer open", round))
					waitFullISR(fmt.Sprintf("round %d post-transfer full ISR", round))

				case 5:
					// Follower crash + quick restart, then > WALDelay idle (reports
					// and controller steps only, no writes), then primary quick reboot.
					waitFullISR(fmt.Sprintf("round %d pre-idle-reboot full ISR", round))
					gc.crashNode(foll, sim.PowerLossDropAll)
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(foll, nextBootID(foll))
					for range 25 {
						gc.advanceClock(300 * time.Millisecond)
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
						time.Sleep(time.Millisecond)
					}
					curSR, _ := gc.coord.Table().Shard(shardID)
					curPrim := curSR.Primary
					if curPrim != "" && gc.nodes[curPrim] != nil {
						gc.crashNode(curPrim, sim.PowerLossDropAll)
						gc.clk.Advance(10 * time.Millisecond)
						gc.restartNode(curPrim, nextBootID(curPrim))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d idle-reboot open", round))
					waitFullISR(fmt.Sprintf("round %d idle-reboot full ISR", round))

				case 6:
					// Planned TransferPrimary while non-idempotent IncrementMetadataSize
					// and ClaimFinalization calls are in flight over a 20ms link.
					waitFullISR(fmt.Sprintf("round %d pre-inflight-transfer full ISR", round))
					seq++
					id := gateRunID(uint64(gc.clk.NowMS()), seq)
					idemKey := fmt.Sprintf("chaos-%d-%d", seed, seq)
					var createErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						_, createErr = gc.svc.Create(opCtx, gateCreateState(id, idemKey, 64))
					})
					if createErr != nil {
						break
					}
					var md statev2.Metadata
					var mdErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						md, mdErr = gc.svc.LoadMetadata(opCtx, id)
					})
					if mdErr != nil {
						t.Fatalf("round %d LoadMetadata after Create: %v", round, mdErr)
					}
					ent := &chaosRunLedger{
						id:           id,
						idemKey:      idemKey,
						baseMetaSize: md.Metrics.MetadataSize,
						createdAcked: true,
						stepsAcked:   make(map[string][]byte),
					}
					ledger[id.RunID] = ent
					runOrder = append(runOrder, id.RunID)

					curSR, _ := gc.coord.Table().Shard(shardID)
					var target string
					for _, nid := range curSR.InSync {
						if nid != curSR.Primary {
							target = nid
							break
						}
					}
					pAddr := gc.nodeSpecs[curSR.Primary].Addr
					for _, nid := range curSR.InSync {
						if nid != curSR.Primary {
							gc.mt.SetLatency(pAddr, gc.nodeSpecs[nid].Addr, 20*time.Millisecond)
						}
					}
					delta := 10 + rng.IntN(90)
					var (
						opWG     sync.WaitGroup
						incErr   error
						claim    statev2.FinalizationClaim
						claimErr error
					)
					opWG.Add(2)
					go func() {
						defer opWG.Done()
						opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
						defer cancel()
						incErr = gc.svc.IncrementMetadataSize(opCtx, id, delta)
					}()
					go func() {
						defer opWG.Done()
						opCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
						defer cancel()
						claim, claimErr = gc.svc.ClaimFinalization(opCtx, md)
					}()
					for range 5 {
						gc.advanceClock(2 * time.Millisecond)
						time.Sleep(200 * time.Microsecond)
					}
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						_ = gc.client.TransferPrimary(opCtx, shardID, target)
					})
					for _, nid := range curSR.InSync {
						if nid != curSR.Primary {
							gc.mt.SetLatency(pAddr, gc.nodeSpecs[nid].Addr, 0)
						}
					}
					runWithClock(func() { opWG.Wait() })
					if incErr == nil {
						ent.metaDeltaAcked += delta
						ent.metaDeltaMax += delta
					} else if errors.Is(incErr, engine.ErrMutationOutcomeUnknown) {
						ent.metaDeltaMax += delta
					}
					if claimErr == nil && !claim.Claimed() {
						t.Fatalf("round %d run %s: first ClaimFinalization returned Claimed=false with nil error (lost claim, inc err=%v)", round, id.RunID, incErr)
					}
					if claimErr != nil {
						ent.claimAmbiguous = true
					}
					if claimErr == nil && claim.Claimed() {
						ent.claimWinners++
					}
					waitPrimaryOpen(fmt.Sprintf("round %d inflight-transfer open", round))
					waitFullISR(fmt.Sprintf("round %d inflight-transfer full ISR", round))

				case 7:
					// Simultaneous dual crash (primary flushed, followers un-flushed
					// under WALDelay) with randomized registration order so fresher
					// replica wins regardless of who registers first.
					waitFullISR(fmt.Sprintf("round %d pre-dual-crash full ISR", round))
					curSR, _ := gc.coord.Table().Shard(shardID)
					curPrim := curSR.Primary
					if curPrim != "" && gc.nodes[curPrim] != nil {
						_ = gc.nodes[curPrim].WALCoordinator().WAL().Flush()
					}
					toCrash := slices.Clone(curSR.InSync)
					for _, nid := range toCrash {
						gc.crashNode(nid, sim.PowerLossDropAll)
					}
					gc.clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
					if rng.IntN(2) == 0 {
						slices.Reverse(toCrash)
					}
					for _, nid := range toCrash {
						gc.restartNode(nid, nextBootID(nid))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d dual-crash open", round))
					waitFullISR(fmt.Sprintf("round %d dual-crash full ISR", round))

				case 8:
					// Double-follower quick reboot (on RF=3) or follower reboot
					// + WAL reclaim (on RF=2) followed by writes and primary
					// crash to exercise Pass-2 multi-follower shrink under WALDelay.
					waitFullISR(fmt.Sprintf("round %d pre-multi-follower-reboot full ISR", round))
					reclaimAllLiveWALs()
					curSR, _ := gc.coord.Table().Shard(shardID)
					curPrim := curSR.Primary
					var rebootTargets []string
					for _, nid := range curSR.InSync {
						if nid != curPrim {
							rebootTargets = append(rebootTargets, nid)
						}
					}
					for _, nid := range rebootTargets {
						gc.crashNode(nid, sim.PowerLossDropAll)
					}
					gc.clk.Advance(10 * time.Millisecond)
					for _, nid := range rebootTargets {
						gc.restartNode(nid, nextBootID(nid))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d post-multi-follower-reboot open", round))
					runWriteBurst(2)
					waitFullISR(fmt.Sprintf("round %d post-multi-follower-reboot full ISR", round))
					curSR, _ = gc.coord.Table().Shard(shardID)
					curPrim = curSR.Primary
					if curPrim != "" && gc.nodes[curPrim] != nil {
						gc.crashNode(curPrim, sim.PowerLossDropAll)
						gc.clk.Advance(10 * time.Millisecond)
						gc.restartNode(curPrim, nextBootID(curPrim))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen(fmt.Sprintf("round %d post-multi-follower-primary-crash open", round))
					waitFullISR(fmt.Sprintf("round %d post-multi-follower-primary-crash full ISR", round))

				case 9:
					// Coordinator leader turnover with delayed primary report
					// plus periodic WAL/idem.snap reclaim on all live nodes.
					waitFullISR(fmt.Sprintf("round %d pre-leader-turnover full ISR", round))
					reclaimAllLiveWALs()
					curSR, _ := gc.coord.Table().Shard(shardID)
					prevPrim := curSR.Primary
					gc.coord.SetLeader(false)
					gc.coord.SetLeader(true)
					// Advance past lease grace window (but < NodeDeadAfter) while
					// only reporting non-primary followers: primary must NOT be
					// deposed prematurely after leader turnover.
					gc.advanceClock(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
					for _, nid := range gc.nodeOrder {
						if nid == prevPrim || gc.nodes[nid] == nil {
							continue
						}
						_, _ = gc.nodes[nid].SendReport(ctx)
					}
					_ = gc.ctrl.Step(ctx)
					afterGraceSR, _ := gc.coord.Table().Shard(shardID)
					if afterGraceSR.Primary != prevPrim {
						t.Fatalf("round %d: leader turnover deposed unreported primary %s before NodeDeadAfter (got %s)",
							round, prevPrim, afterGraceSR.Primary)
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					reclaimAllLiveWALs()
					waitFullISR(fmt.Sprintf("round %d post-leader-turnover full ISR", round))
				}

				if round%2 == 1 {
					reclaimAllLiveWALs()
				}
				checkInvariants(fmt.Sprintf("round_%d_fault_%d_pre_burst", round, faultKind), false)
				runWriteBurst(2)
				verifyLedgerViaClient(fmt.Sprintf("round_%d_fault_%d", round, faultKind))
				checkInvariants(fmt.Sprintf("round_%d_fault_%d_post_burst", round, faultKind), false)
			}

			// Quiescence: wait for full ISR, flush all peers on both run and
			// idem shards, check structural invariants, and verify bit-for-bit
			// primary == follower parity across ALL InSync replicas.
			waitFullISR("final quiescence full ISR")
			reclaimAllLiveWALs()
			for _, sid := range allShardIDs {
				sr, _ := gc.coord.Table().Shard(sid)
				primNode := gc.nodes[sr.Primary]
				if rep := primNode.Replica(sid).Replicator(); rep != nil {
					runWithClock(func() {
						fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						if _, err := rep.FlushPeers(fCtx); err != nil {
							t.Errorf("final FlushPeers shard %d: %v", sid, err)
						}
					})
				}
			}
			checkInvariants("final_quiescence", true)
			verifyLedgerViaClient("final_quiescence")

			finalSR, _ := gc.coord.Table().Shard(shardID)
			finalPrim := gc.nodes[finalSR.Primary]

			for _, rid := range runOrder {
				ent := ledger[rid]
				primSvc := statestore.NewEngineService(finalPrim.Engine(shardID))
				primEx, err := primSvc.Exists(ctx, ent.id)
				if err != nil {
					t.Fatalf("final primary Exists(%s): %v", rid, err)
				}
				var primMD statev2.Metadata
				var primSteps map[string]json.RawMessage
				if primEx {
					primMD, err = primSvc.LoadMetadata(ctx, ent.id)
					if err != nil {
						t.Fatalf("final primary LoadMetadata(%s): %v", rid, err)
					}
					primSteps, err = primSvc.LoadSteps(ctx, ent.id)
					if err != nil {
						t.Fatalf("final primary LoadSteps(%s): %v", rid, err)
					}
				}
				for _, peerID := range finalSR.InSync {
					if peerID == finalSR.Primary {
						continue
					}
					follRep := gc.nodes[peerID].Replica(shardID)
					follEng := gc.nodes[peerID].Engine(shardID)
					follSvc := statestore.NewEngineService(follEng)
					follEx, err := follSvc.Exists(ctx, ent.id)
					if err != nil || follEx != primEx {
						t.Fatalf("parity Exists(%s): primary=%v follower(%s)=(%v,%v) mode=%s needsCatchup=%v fenced=%v sr=%+v",
							rid, primEx, peerID, follEx, err, follRep.Mode(), follRep.NeedsCatchup(), follEng.IsFenced(), finalSR)
					}
					if !primEx {
						continue
					}
					follMD, err := follSvc.LoadMetadata(ctx, ent.id)
					if err != nil {
						t.Fatalf("parity LoadMetadata(%s) on %s: %v", rid, peerID, err)
					}
					if follMD.Metrics.MetadataSize != primMD.Metrics.MetadataSize ||
						follMD.Metrics.StepCount != primMD.Metrics.StepCount ||
						!slices.Equal(follMD.Stack, primMD.Stack) {
						t.Fatalf("parity metadata mismatch(%s) on %s: primary=(size=%d steps=%d stack=%v) follower=(size=%d steps=%d stack=%v)",
							rid, peerID,
							primMD.Metrics.MetadataSize, primMD.Metrics.StepCount, primMD.Stack,
							follMD.Metrics.MetadataSize, follMD.Metrics.StepCount, follMD.Stack)
					}
					follSteps, err := follSvc.LoadSteps(ctx, ent.id)
					if err != nil || len(follSteps) != len(primSteps) {
						t.Fatalf("parity LoadSteps(%s) on %s: primary=%d follower=(%d,%v)", rid, peerID, len(primSteps), len(follSteps), err)
					}
					for k, pv := range primSteps {
						if fv, ok := follSteps[k]; !ok || !bytes.Equal(pv, fv) {
							t.Fatalf("parity step %q bytes mismatch(%s) on %s", k, rid, peerID)
						}
					}
				}
			}

			checkChaosConform(t, gc, rec)
		})
	}
}
