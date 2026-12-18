package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type runIdemChaosDisk struct {
	mu     sync.Mutex
	seed   uint64
	walFS  *sim.SimFS
	shards map[uint32]*gateShardFS
	idemFS *vfs.MemFS
}

func newRunIdemChaosDisk(seed uint64) *runIdemChaosDisk {
	return &runIdemChaosDisk{
		seed:   seed,
		walFS:  sim.NewSimFS(sim.NewRand(seed)),
		shards: make(map[uint32]*gateShardFS),
		idemFS: vfs.NewCrashableMem(),
	}
}

func (d *runIdemChaosDisk) currentIdemFS() vfs.FS {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.idemFS
}

func (d *runIdemChaosDisk) shardFactory() cluster.ShardFSFactory {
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
			if kind == cluster.ShardKindRun {
				sfs.aux = sim.NewSimFS(sim.NewRand(base + 2))
			}
			d.shards[shardID] = sfs
		}
		if kind == cluster.ShardKindIdem {
			return sfs.cold, nil, sfs.catchup, nil
		}
		return sfs.cold, sfs.aux, sfs.catchup, nil
	}
}

func (d *runIdemChaosDisk) crashAll(mode sim.PowerLossMode) {
	d.walFS.Crash(mode)
	d.mu.Lock()
	if d.idemFS != nil {
		cfg := vfs.CrashCloneCfg{UnsyncedDataPercent: 0}
		d.idemFS = d.idemFS.CrashClone(cfg)
	}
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

type runIdemChaosCluster struct {
	t         *testing.T
	seed      uint64
	clk       sys.Clock
	coord     *cluster.MemCoordinator
	mt        *cluster.MemTransport
	ctrl      *cluster.Controller
	client    *cluster.Client
	ctx       context.Context
	cancel    context.CancelFunc
	nodeOrder []string
	addrs     map[string]string
	azs       map[string]string
	disks     map[string]*runIdemChaosDisk
	nodePart  map[string]*atomic.Bool

	tailMaxRecords     int
	catchupLiveBufSize int

	mu          sync.RWMutex
	nodes       map[string]*cluster.Node
	nodeCancels map[string]context.CancelFunc
	bootSeq     map[string]int

	// Catchup RPC telemetry and optional snapshot chunk pacing so continuous
	// writes deterministically overlap every catchup phase.
	catchupStarts       atomic.Int64
	catchupStartRejects atomic.Int64
	catchupDoneRejects  atomic.Int64
	catchupLiveErrors   atomic.Int64
	catchupChunks       atomic.Int64
	chunkDelayNS        atomic.Int64
	chunkDelayBudget    atomic.Int64
	// chunkHold keeps each delayed chunk for up to chunkHoldMax until it
	// returns true.  a fixed delay alone lets a slow writer miss its write
	// count when the test machine is busy.
	chunkHold atomic.Pointer[func() bool]
}

func newRunIdemChaosCluster(t *testing.T, seed uint64, tailMaxRecords, catchupLiveBufSize int) *runIdemChaosCluster {
	t.Helper()
	clk := sys.NewRealClock()
	leaseTTL := 350 * time.Millisecond
	maxDrift := 15 * time.Millisecond
	reportInterval := 40 * time.Millisecond

	nodeOrder := []string{"n1", "n2", "n3"}
	addrs := map[string]string{"n1": "n1:9100", "n2": "n2:9100", "n3": "n3:9100"}
	azs := map[string]string{"n1": "az-a", "n2": "az-b", "n3": "az-c"}

	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: addrs["n1"],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	initNodes := make([]cluster.NodeRow, len(nodeOrder))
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
		Type:          cluster.CmdInit,
		Nodes:         initNodes,
		RF:            3,
		NumRunShards:  1,
		NumIdemShards: 1,
		LeaseTTLMS:    leaseTTL.Milliseconds(),
		MaxDriftMS:    maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	c := &runIdemChaosCluster{
		t:                  t,
		seed:               seed,
		clk:                clk,
		coord:              coord,
		mt:                 mt,
		ctx:                ctx,
		cancel:             cancel,
		nodeOrder:          nodeOrder,
		addrs:              addrs,
		azs:                azs,
		disks:              make(map[string]*runIdemChaosDisk, len(nodeOrder)),
		nodePart:           make(map[string]*atomic.Bool, len(nodeOrder)),
		tailMaxRecords:     tailMaxRecords,
		catchupLiveBufSize: catchupLiveBufSize,
		nodes:              make(map[string]*cluster.Node, len(nodeOrder)),
		nodeCancels:        make(map[string]context.CancelFunc, len(nodeOrder)),
		bootSeq:            make(map[string]int, len(nodeOrder)),
	}

	c.ctrl = cluster.NewController(coord, cluster.ControllerConfig{
		Clock:         clk,
		LeaseTTL:      leaseTTL,
		MaxDrift:      maxDrift,
		NodeDeadAfter: 350 * time.Millisecond,
		StepInterval:  25 * time.Millisecond,
		ReplaceAfter:  5 * time.Minute,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			n := c.pickLiveNode()
			if n == nil {
				return cluster.ErrPeerUnavailable
			}
			return n.SendTransferPrimary(callCtx, fromNodeID, shardID, toNodeID, expectedTerm)
		},
		PrimaryShrinkFunc: func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			n := c.pickLiveNode()
			if n == nil {
				return cluster.ErrPeerUnavailable
			}
			return n.SendPrimaryShrink(callCtx, primaryNodeID, shardID, targetNodeID, expectedTerm, expectedEpoch)
		},
	})

	for i, id := range nodeOrder {
		c.disks[id] = newRunIdemChaosDisk(seed + uint64((i+1)*1000))
		c.nodePart[id] = &atomic.Bool{}
		c.bootSeq[id] = 1
		require.NoError(t, c.createAndStartNode(id, fmt.Sprintf("%s-boot-1", id), reportInterval))
	}

	c.waitAllOpenAndInSync(10*time.Second, 3, "initial 3-node Run+Idem cluster open and RF=3 in-sync")

	// Apply tight fault-amplifying TailMaxRecords and CatchupLiveBufSize to all
	// replicas while cluster is idle before starting continuous writers or faults.
	for _, id := range nodeOrder {
		c.applyTailLimits(c.node(id))
		_, err := c.node(id).SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	c.ctrl.Start(ctx)

	seeds := []string{addrs["n1"], addrs["n2"], addrs["n3"]}
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("run-idem-chaos-client"),
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   10,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		c.close()
		t.Fatalf("NewClient: %v", err)
	}
	c.client = client
	t.Cleanup(c.close)
	return c
}

func (c *runIdemChaosCluster) applyTailLimits(n *cluster.Node) {
	if n == nil {
		return
	}
	tbl := c.coord.Table()
	for _, sr := range tbl.Shards {
		rep := n.Replica(sr.ShardID)
		if rep == nil {
			continue
		}
		rep.SetTailAndCatchupLimitsForTest(c.tailMaxRecords, c.catchupLiveBufSize)
	}
}

func (c *runIdemChaosCluster) node(id string) *cluster.Node {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nodes[id]
}

func (c *runIdemChaosCluster) pickLiveNode() *cluster.Node {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, id := range c.nodeOrder {
		if n := c.nodes[id]; n != nil && !c.nodePart[id].Load() {
			return n
		}
	}
	return nil
}

func (c *runIdemChaosCluster) createAndStartNode(id, bootID string, reportInterval time.Duration) error {
	disk := c.disks[id]
	ncfg := cluster.NodeConfig{
		NodeID:                  id,
		Addr:                    c.addrs[id],
		AZ:                      c.azs[id],
		BootID:                  bootID,
		Voter:                   true,
		RF:                      3,
		Clock:                   c.clk,
		Coordinator:             &gatePartitionableCoord{inner: c.coord, nodeID: id, partitioned: c.nodePart[id]},
		Controller:              c.ctrl,
		Transport:               c.mt.Client(c.addrs[id]),
		WALFS:                   disk.walFS,
		ShardFSFactory:          disk.shardFactory(),
		WALSegmentBytes:         32 << 10,
		DisableLZ4WAL:           true,
		ReportInterval:          reportInterval,
		AckTimeout:              250 * time.Millisecond,
		KeyTTL:                  24 * time.Hour,
		IdemPebbleCacheBytes:    32 << 20,
		IdemPebbleMemTableBytes: 2 << 20,
		IdemMinBlockCacheBytes:  8 << 20,
		IdemPebbleFS:            disk.currentIdemFS(),
		RunMaxRuns:              8192,
		RunArenaBytes:           8 << 20,
		RunFlushAge:             100 * time.Millisecond,
		RunMaintInterval:        50 * time.Millisecond,
		EngineOpts: []engine.Option{
			engine.WithMaxOverflowBytes(32 << 20),
		},
	}

	n, err := cluster.NewNode(ncfg)
	if err != nil {
		return err
	}
	nodeCtx, nodeCancel := context.WithCancel(c.ctx)
	c.mt.Register(c.addrs[id], func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case cluster.MsgCatchupStartReq:
			c.catchupStarts.Add(1)
		case cluster.MsgCatchupBlockChunkReq:
			if req, decErr := cluster.DecodeCatchupChunkReq(payload); decErr == nil && req.Filename != "" && req.Length > 0 {
				c.catchupChunks.Add(1)
				if d := c.chunkDelayNS.Load(); d > 0 {
					if c.chunkDelayBudget.Add(-1) >= 0 {
						select {
						case <-rpcCtx.Done():
							return 0, nil, rpcCtx.Err()
						case <-time.After(time.Duration(d)):
						}
						if hold := c.chunkHold.Load(); hold != nil {
							until := time.Now().Add(chunkHoldMax)
							for !(*hold)() && time.Now().Before(until) {
								select {
								case <-rpcCtx.Done():
									return 0, nil, rpcCtx.Err()
								case <-time.After(time.Millisecond):
								}
							}
						}
					}
				}
			}
		}

		respID, respPayload, rpcErr := n.HandleRPC(rpcCtx, msgID, payload)
		if rpcErr == nil {
			switch respID {
			case cluster.MsgCatchupStartResp:
				if resp, decErr := cluster.DecodeCatchupStartResp(respPayload); decErr == nil && !resp.OK {
					c.catchupStartRejects.Add(1)
				}
			case cluster.MsgCatchupDoneResp:
				if resp, decErr := cluster.DecodeCatchupDoneResp(respPayload); decErr == nil && !resp.OK {
					c.catchupDoneRejects.Add(1)
				}
			case cluster.MsgCatchupLiveAck:
				if ack, decErr := cluster.DecodeCatchupLiveAck(respPayload); decErr == nil && !ack.OK && ack.ErrMsg != "catchup receiver closing" {
					c.catchupLiveErrors.Add(1)
				}
			}
		}
		return respID, respPayload, rpcErr
	})
	if err := n.Start(nodeCtx); err != nil {
		nodeCancel()
		c.mt.Unregister(c.addrs[id])
		_ = n.Close()
		return err
	}

	c.mu.Lock()
	c.nodes[id] = n
	c.nodeCancels[id] = nodeCancel
	c.mu.Unlock()
	return nil
}

func (c *runIdemChaosCluster) isolateNode(id string) {
	c.nodePart[id].Store(true)
	c.mt.Isolate(c.addrs[id])
}

func (c *runIdemChaosCluster) healNode(id string) {
	c.nodePart[id].Store(false)
	c.mt.Unisolate(c.addrs[id])
}

func (c *runIdemChaosCluster) crashNode(id string, mode sim.PowerLossMode) {
	c.t.Helper()
	c.nodePart[id].Store(true)
	c.mt.Isolate(c.addrs[id])
	c.mt.Unregister(c.addrs[id])

	c.mu.Lock()
	cancel := c.nodeCancels[id]
	delete(c.nodeCancels, id)
	n := c.nodes[id]
	delete(c.nodes, id)
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	c.disks[id].crashAll(mode)
	if n != nil {
		_ = n.Close()
	}
}

func (c *runIdemChaosCluster) wipeNodeDisk(id string) {
	c.t.Helper()
	idx := slices.Index(c.nodeOrder, id)
	require.GreaterOrEqual(c.t, idx, 0)
	c.mu.Lock()
	seq := c.bootSeq[id] + 1
	c.mu.Unlock()
	c.disks[id] = newRunIdemChaosDisk(c.seed + uint64(seq*7919) + uint64((idx+1)*1000))
}

func (c *runIdemChaosCluster) restartNode(id string) {
	c.t.Helper()
	c.mu.Lock()
	c.bootSeq[id]++
	bootID := fmt.Sprintf("%s-boot-%d", id, c.bootSeq[id])
	c.mu.Unlock()

	// Keep the restarted node isolated on MemTransport until tail/catchup limits
	// are applied to its mounted replicas so no HandleCatchupStart RPC can race
	// with SetTailAndCatchupLimitsForTest.
	c.nodePart[id].Store(false)
	c.mt.Isolate(c.addrs[id])
	require.NoError(c.t, c.createAndStartNode(id, bootID, 40*time.Millisecond), "restart node %s", id)
	c.applyTailLimits(c.node(id))
	c.mt.Unisolate(c.addrs[id])
}

func (c *runIdemChaosCluster) waitAllOpenAndInSync(timeout time.Duration, wantInSync int, desc string) {
	c.t.Helper()
	waitUntil(c.t, timeout, desc, func() bool {
		tbl := c.coord.Table()
		if tbl == nil || len(tbl.Shards) == 0 {
			return false
		}
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) < wantInSync {
				return false
			}
			pNode := c.node(sr.Primary)
			if pNode == nil {
				return false
			}
			rep := pNode.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				pn := c.node(peer)
				if pn == nil {
					return false
				}
				prep := pn.Replica(sr.ShardID)
				if prep == nil || prep.NeedsCatchup() {
					return false
				}
			}
		}
		return true
	})
}

func (c *runIdemChaosCluster) assertZeroTailOverflows(t *testing.T) {
	t.Helper()
	tbl := c.coord.Table()
	for _, id := range c.nodeOrder {
		n := c.node(id)
		if n == nil {
			continue
		}
		for _, sr := range tbl.Shards {
			rep := n.Replica(sr.ShardID)
			if rep == nil || rep.Tail() == nil {
				continue
			}
			require.Zero(t, rep.Tail().OverflowedSubscribers(),
				"node %s shard %d (kind=%d) experienced tail subscriber overflow", id, sr.ShardID, sr.Kind)
		}
	}
}

func (c *runIdemChaosCluster) close() {
	if c.ctrl != nil {
		c.ctrl.Stop()
	}
	c.cancel()
	c.mu.Lock()
	cancels := c.nodeCancels
	c.nodeCancels = make(map[string]context.CancelFunc)
	nodes := c.nodes
	c.nodes = make(map[string]*cluster.Node)
	c.mu.Unlock()

	for _, cancel := range cancels {
		if cancel != nil {
			cancel()
		}
	}
	for _, id := range c.nodeOrder {
		c.mt.Unregister(c.addrs[id])
		if n := nodes[id]; n != nil {
			_ = n.Close()
		}
	}
	_ = c.coord.Close()
}

func isRunIdemChaosTransientErr(err error) bool {
	return isGateTransientErr(err)
}

type trackedChaosRun struct {
	id             ulid.ULID
	globalKey      string
	metaBody       []byte
	eventPayload   []byte
	ackedSteps     map[string][]byte
	uncertainSteps map[string][]byte
}

// continuousRunIdemWriter drives constant-rate Run + Idem mutations
// (CreateRecord with GlobalKey, AppendItem, LoadSections, and periodic
// DeleteRecord) concurrently through every fault, failover, wipe, partition,
// and catchup, maintaining a strict thread-safe linearizability oracle.
type continuousRunIdemWriter struct {
	client          *cluster.Client
	namespace       string
	seed            uint64
	opTimeout       time.Duration
	inFaultWindow   *atomic.Bool
	inCatchupWindow *atomic.Bool

	pauseMu sync.RWMutex

	errMu     sync.Mutex
	fatalErrs []error

	mu              sync.Mutex
	liveOrder       []ulid.ULID
	liveRuns        map[ulid.ULID]*trackedChaosRun
	deletedRuns     []*trackedChaosRun
	uncertainDelete []*trackedChaosRun

	totalWrites         atomic.Int64
	ackedWrites         atomic.Int64
	readOps             atomic.Int64
	writesDuringFaults  atomic.Int64
	ackedDuringFaults   atomic.Int64
	writesDuringCatchup atomic.Int64
	ackedDuringCatchup  atomic.Int64
}

func newContinuousRunIdemWriter(
	t *testing.T,
	cl *runIdemChaosCluster,
	seed uint64,
	inFaultWindow *atomic.Bool,
	inCatchupWindow *atomic.Bool,
) *continuousRunIdemWriter {
	t.Helper()
	seeds := []string{cl.addrs["n1"], cl.addrs["n2"], cl.addrs["n3"]}
	wClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    cl.mt.Client("continuous-run-idem-writer"),
		Seeds:        seeds,
		Clock:        cl.clk,
		MaxRetries:   4,
		RetryBackoff: 10 * time.Millisecond,
	})
	require.NoError(t, err)

	return &continuousRunIdemWriter{
		client:          wClient,
		namespace:       "cw-acct",
		seed:            seed,
		opTimeout:       500 * time.Millisecond,
		inFaultWindow:   inFaultWindow,
		inCatchupWindow: inCatchupWindow,
		liveRuns:        make(map[ulid.ULID]*trackedChaosRun),
	}
}

func (w *continuousRunIdemWriter) recordFatal(format string, args ...any) {
	w.errMu.Lock()
	w.fatalErrs = append(w.fatalErrs, fmt.Errorf(format, args...))
	w.errMu.Unlock()
}

func (w *continuousRunIdemWriter) hasFatal() bool {
	w.errMu.Lock()
	n := len(w.fatalErrs)
	w.errMu.Unlock()
	return n > 0
}

func (w *continuousRunIdemWriter) errors() []error {
	w.errMu.Lock()
	defer w.errMu.Unlock()
	return slices.Clone(w.fatalErrs)
}

func (w *continuousRunIdemWriter) makeRunID(seq uint64) ulid.ULID {
	var id ulid.ULID
	ts := uint64(1_700_000_000_000) + seq
	id[0] = byte(ts >> 40)
	id[1] = byte(ts >> 32)
	id[2] = byte(ts >> 24)
	id[3] = byte(ts >> 16)
	id[4] = byte(ts >> 8)
	id[5] = byte(ts)
	id[6] = byte(w.seed >> 8)
	id[7] = byte(w.seed)
	id[8] = byte(seq >> 56)
	id[9] = byte(seq >> 48)
	id[10] = byte(seq >> 40)
	id[11] = byte(seq >> 32)
	id[12] = byte(seq >> 24)
	id[13] = byte(seq >> 16)
	id[14] = byte(seq >> 8)
	id[15] = byte(seq)
	return id
}

func (w *continuousRunIdemWriter) seedInitialRuns(t *testing.T, ctx context.Context, count int) {
	t.Helper()
	bigPad := strings.Repeat("S", 12<<10)
	for i := uint64(1); i <= uint64(count); i++ {
		runID := w.makeRunID(i)
		gKey := fmt.Sprintf("seed-idem-%04d", i)
		metaBody := fmt.Appendf(nil, `{"seed":%d,"kind":"initial"}`, i)
		evPayload := fmt.Appendf(nil, `{"name":"seed.ev","seq":%d,"pad":"%s"}`, i, bigPad)
		_, err := w.client.CreateRecord(ctx, record.CreateRecordReq{
			ID:     runID,
			Meta:   record.RecordMeta{ID: runID, Body: metaBody},
			Events: [][]byte{evPayload},
			Keys: record.RecordKeys{
				GlobalKey: &record.GlobalKeyRef{Namespace: w.namespace, Key: gKey},
			},
		})
		require.NoError(t, err, "seed CreateRecord %d", i)

		stepID := "step-seed-0"
		stepData := fmt.Appendf(nil, `{"step":"seed-0","run":%d,"pad":"%s"}`, i, strings.Repeat("T", 4<<10))
		_, err = w.client.AppendItem(ctx, record.AppendItemReq{
			ID:     runID,
			ItemID: stepID,
			Data:   stepData,
		})
		require.NoError(t, err, "seed AppendItem %d", i)

		tr := &trackedChaosRun{
			id:             runID,
			globalKey:      gKey,
			metaBody:       metaBody,
			eventPayload:   evPayload,
			ackedSteps:     map[string][]byte{stepID: stepData},
			uncertainSteps: make(map[string][]byte),
		}
		w.mu.Lock()
		w.liveOrder = append(w.liveOrder, runID)
		w.liveRuns[runID] = tr
		w.mu.Unlock()
	}
}

func (w *continuousRunIdemWriter) run(ctx context.Context, stopCh <-chan struct{}) {
	rng := rand.New(rand.NewPCG(w.seed*17389+3, w.seed+4099))
	ticker := time.NewTicker(750 * time.Microsecond)
	defer ticker.Stop()

	seq := uint64(10_000)
	for !w.hasFatal() {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
		}
		seq++
		w.step(ctx, rng, seq)
	}
}

func (w *continuousRunIdemWriter) step(ctx context.Context, rng *rand.Rand, seq uint64) {
	w.pauseMu.RLock()
	defer w.pauseMu.RUnlock()

	inFault := w.inFaultWindow.Load()
	inCatchup := w.inCatchupWindow.Load()
	opCtx, cancel := context.WithTimeout(ctx, w.opTimeout)
	defer cancel()

	recordWriteAttempt := func() {
		w.totalWrites.Add(1)
		if inFault {
			w.writesDuringFaults.Add(1)
		}
		if inCatchup {
			w.writesDuringCatchup.Add(1)
		}
	}
	recordWriteAck := func() {
		w.ackedWrites.Add(1)
		if inFault || w.inFaultWindow.Load() {
			w.ackedDuringFaults.Add(1)
		}
		if inCatchup || w.inCatchupWindow.Load() {
			w.ackedDuringCatchup.Add(1)
		}
	}

	// Mix: 45% CreateRecord(with GlobalKey), 35% AppendStep, 10% LoadExecutionState, 10% DeleteRecord.
	switch seq % 20 {
	case 5, 15:
		// LoadExecutionState (LoadSections) linearizability check on a live run.
		w.mu.Lock()
		if len(w.liveOrder) == 0 {
			w.mu.Unlock()
			return
		}
		targetID := w.liveOrder[rng.IntN(len(w.liveOrder))]
		tr := w.liveRuns[targetID]
		wantMeta := bytes.Clone(tr.metaBody)
		wantEv := bytes.Clone(tr.eventPayload)
		wantSteps := make(map[string][]byte, len(tr.ackedSteps))
		for k, v := range tr.ackedSteps {
			wantSteps[k] = bytes.Clone(v)
		}
		uncertainSteps := make(map[string][]byte, len(tr.uncertainSteps))
		for k, v := range tr.uncertainSteps {
			uncertainSteps[k] = bytes.Clone(v)
		}
		w.mu.Unlock()

		secs, err := w.client.LoadSections(opCtx, targetID, record.SectionAll)
		if err != nil {
			if isRunIdemChaosTransientErr(err) {
				return
			}
			w.recordFatal("LoadSections live run %s failed: %v", targetID, err)
			return
		}
		if secs.Meta.ID != targetID || !bytes.Equal(secs.Meta.Body, wantMeta) {
			w.recordFatal("LoadSections live run %s meta mismatch", targetID)
			return
		}
		if len(secs.Events) != 1 || !bytes.Equal(secs.Events[0], wantEv) {
			w.recordFatal("LoadSections live run %s event mismatch", targetID)
			return
		}
		for sid, wantData := range wantSteps {
			gotData, ok := secs.Items[sid]
			if !ok {
				w.recordFatal("LoadSections live run %s lost acked step %s", targetID, sid)
				return
			}
			if !bytes.Equal(gotData, wantData) {
				w.recordFatal("LoadSections live run %s step %s payload corrupted", targetID, sid)
				return
			}
		}
		for sid, gotData := range secs.Items {
			if wantData, ok := wantSteps[sid]; ok {
				if !bytes.Equal(gotData, wantData) {
					w.recordFatal("LoadSections live run %s step %s payload mismatch", targetID, sid)
					return
				}
			} else if uData, ok := uncertainSteps[sid]; ok {
				if !bytes.Equal(gotData, uData) {
					w.recordFatal("LoadSections live run %s uncertain step %s payload mismatch", targetID, sid)
					return
				}
			} else {
				w.recordFatal("LoadSections live run %s observed phantom step %s", targetID, sid)
				return
			}
		}
		w.readOps.Add(1)

	case 9, 19:
		// Periodic DeleteRecord on a live run with >= 1 acked step (always retain >= 24 live runs).
		w.mu.Lock()
		if len(w.liveOrder) <= 24 {
			w.mu.Unlock()
			return
		}
		pickIdx := -1
		for i, id := range w.liveOrder {
			if len(w.liveRuns[id].ackedSteps) > 0 {
				pickIdx = i
				break
			}
		}
		if pickIdx < 0 {
			w.mu.Unlock()
			return
		}
		targetID := w.liveOrder[pickIdx]
		tr := w.liveRuns[targetID]
		// Remove from live pool immediately so no concurrent step/read targets it.
		w.liveOrder = slices.Delete(w.liveOrder, pickIdx, pickIdx+1)
		delete(w.liveRuns, targetID)
		w.mu.Unlock()

		recordWriteAttempt()
		err := w.client.DeleteRecord(opCtx, record.DeleteRecordReq{ID: targetID})
		if err != nil && !errors.Is(err, statestore.ErrNotFound) {
			if isRunIdemChaosTransientErr(err) {
				w.mu.Lock()
				w.uncertainDelete = append(w.uncertainDelete, tr)
				w.mu.Unlock()
				return
			}
			w.recordFatal("DeleteRecord %s unexpected err: %v", targetID, err)
			return
		}
		w.mu.Lock()
		w.deletedRuns = append(w.deletedRuns, tr)
		w.mu.Unlock()
		recordWriteAck()

	case 1, 3, 6, 8, 11, 13, 17:
		// AppendStep (AppendItem) on a live acknowledged run.
		w.mu.Lock()
		if len(w.liveOrder) == 0 {
			w.mu.Unlock()
			return
		}
		targetID := w.liveOrder[rng.IntN(len(w.liveOrder))]
		tr := w.liveRuns[targetID]
		w.mu.Unlock()

		stepID := fmt.Sprintf("step-%d", seq)
		pad := strings.Repeat(string(byte('a'+seq%26)), 384)
		stepData := fmt.Appendf(nil, `{"step":%d,"run":%q,"pad":"%s"}`, seq, targetID.String(), pad)

		recordWriteAttempt()
		_, err := w.client.AppendItem(opCtx, record.AppendItemReq{
			ID:     targetID,
			ItemID: stepID,
			Data:   stepData,
		})
		if err != nil && !errors.Is(err, statestore.ErrAlreadyExists) {
			if isRunIdemChaosTransientErr(err) {
				w.mu.Lock()
				tr.uncertainSteps[stepID] = stepData
				w.mu.Unlock()
				return
			}
			w.recordFatal("AppendItem run=%s step=%s unexpected err: %v", targetID, stepID, err)
			return
		}
		w.mu.Lock()
		tr.ackedSteps[stepID] = stepData
		w.mu.Unlock()
		recordWriteAck()

	default:
		// CreateRecord with unique GlobalKey idempotency claim.
		runID := w.makeRunID(seq)
		gKey := fmt.Sprintf("cw-idem-%06d", seq)
		pad := strings.Repeat(string(byte('A'+seq%26)), 512)
		metaBody := fmt.Appendf(nil, `{"seq":%d,"tag":"cw"}`, seq)
		evPayload := fmt.Appendf(nil, `{"name":"cw.ev","seq":%d,"pad":"%s"}`, seq, pad)

		recordWriteAttempt()
		secs, err := w.client.CreateRecord(opCtx, record.CreateRecordReq{
			ID:     runID,
			Meta:   record.RecordMeta{ID: runID, Body: metaBody},
			Events: [][]byte{evPayload},
			Keys: record.RecordKeys{
				GlobalKey: &record.GlobalKeyRef{Namespace: w.namespace, Key: gKey},
			},
		})
		alreadyCommittedSelf := errors.Is(err, statestore.ErrAlreadyExists) && secs.Meta.ID == runID
		if err != nil && !alreadyCommittedSelf {
			if isRunIdemChaosTransientErr(err) {
				return
			}
			w.recordFatal("CreateRecord %s (key=%s) unexpected err: %v", runID, gKey, err)
			return
		}
		tr := &trackedChaosRun{
			id:             runID,
			globalKey:      gKey,
			metaBody:       metaBody,
			eventPayload:   evPayload,
			ackedSteps:     make(map[string][]byte),
			uncertainSteps: make(map[string][]byte),
		}
		w.mu.Lock()
		w.liveOrder = append(w.liveOrder, runID)
		w.liveRuns[runID] = tr
		w.mu.Unlock()
		recordWriteAck()
	}
}

func (w *continuousRunIdemWriter) verifySettled(t *testing.T, ctx context.Context, phase string, checkDupCreate bool) {
	t.Helper()
	w.pauseMu.Lock()
	defer w.pauseMu.Unlock()

	w.mu.Lock()
	defer w.mu.Unlock()

	// 1. Verify every acknowledged live run + every acknowledged step + GlobalKey idempotency.
	dupChecked := 0
	for i, id := range w.liveOrder {
		tr := w.liveRuns[id]
		secs, err := w.client.LoadSections(ctx, tr.id, record.SectionAll)
		require.NoError(t, err, "%s: acked live run %s lost", phase, tr.id)
		require.Equal(t, tr.id, secs.Meta.ID, "%s: run %s meta ID mismatch", phase, tr.id)
		require.Equal(t, tr.metaBody, secs.Meta.Body, "%s: run %s meta body mismatch", phase, tr.id)
		require.Len(t, secs.Events, 1, "%s: run %s events len mismatch", phase, tr.id)
		require.Equal(t, tr.eventPayload, secs.Events[0], "%s: run %s event payload mismatch", phase, tr.id)

		for sid, wantData := range tr.ackedSteps {
			gotData, ok := secs.Items[sid]
			require.True(t, ok, "%s: run %s acked step %s lost", phase, tr.id, sid)
			require.Equal(t, wantData, gotData, "%s: run %s acked step %s payload corrupted", phase, tr.id, sid)
		}
		for sid, gotData := range secs.Items {
			if wantData, ok := tr.ackedSteps[sid]; ok {
				require.Equal(t, wantData, gotData, "%s: run %s step %s mismatch", phase, tr.id, sid)
			} else if uData, ok := tr.uncertainSteps[sid]; ok {
				require.Equal(t, uData, gotData, "%s: run %s uncertain step %s mismatch", phase, tr.id, sid)
				tr.ackedSteps[sid] = uData
			} else {
				t.Fatalf("%s: run %s observed phantom step %s", phase, tr.id, sid)
			}
		}
		clear(tr.uncertainSteps)

		// Verify GlobalKey idempotency entry survives and maps to exact RunID.
		lk, err := w.client.LookupKey(ctx, record.GlobalKeyRef{
			Namespace: w.namespace,
			Key:       tr.globalKey,
		}, nil)
		require.NoError(t, err, "%s: LookupKey(%s) failed", phase, tr.globalKey)
		require.Equal(t, record.TTLKeyExists, lk.Status, "%s: live GlobalKey %s status mismatch", phase, tr.globalKey)
		require.Equal(t, tr.id, lk.Value, "%s: live GlobalKey %s runID mismatch", phase, tr.globalKey)

		// Verify duplicate CreateRecord on live GlobalKey dedups cleanly.
		if checkDupCreate && (i%5 == 0 || dupChecked < 20) {
			dupID := ulid.Make()
			existing, dupErr := w.client.CreateRecord(ctx, record.CreateRecordReq{
				ID:     dupID,
				Meta:   record.RecordMeta{ID: dupID, Body: []byte(`{"dup":true}`)},
				Events: [][]byte{[]byte(`{"name":"dup"}`)},
				Keys: record.RecordKeys{
					GlobalKey: &record.GlobalKeyRef{Namespace: w.namespace, Key: tr.globalKey},
				},
			})
			require.ErrorIs(t, dupErr, statestore.ErrAlreadyExists,
				"%s: duplicate CreateRecord on live GlobalKey %s must dedup", phase, tr.globalKey)
			require.Equal(t, tr.id, existing.Meta.ID,
				"%s: duplicate CreateRecord on live GlobalKey %s returned wrong existing RunID", phase, tr.globalKey)
			dupChecked++
		}
	}

	// 2. Verify every acknowledged DeleteRecord returns ErrNotFound.
	for _, tr := range w.deletedRuns {
		_, err := w.client.LoadSections(ctx, tr.id, record.SectionAll)
		require.ErrorIs(t, err, statestore.ErrNotFound,
			"%s: acknowledged deleted run %s resurrected", phase, tr.id)
	}

	// 3. Reconcile any uncertain deletes (may be ErrNotFound or intact, never corrupted).
	remainingUncertain := w.uncertainDelete[:0]
	for _, tr := range w.uncertainDelete {
		secs, err := w.client.LoadSections(ctx, tr.id, record.SectionAll)
		if errors.Is(err, statestore.ErrNotFound) {
			w.deletedRuns = append(w.deletedRuns, tr)
			continue
		}
		require.NoError(t, err, "%s: uncertain-delete run %s unexpected LoadSections err", phase, tr.id)
		require.Equal(t, tr.id, secs.Meta.ID)
		require.Equal(t, tr.metaBody, secs.Meta.Body)
		for sid, wantData := range tr.ackedSteps {
			gotData, ok := secs.Items[sid]
			require.True(t, ok, "%s: surviving uncertain-delete run %s lost acked step %s", phase, tr.id, sid)
			require.Equal(t, wantData, gotData)
		}
		remainingUncertain = append(remainingUncertain, tr)
	}
	w.uncertainDelete = remainingUncertain
}

// TestGateRunIdemContinuousWriterChaosCatchup verifies end-to-end
// linearizability, zero catchup livelock storms, and shared WAL reclamation
// across all four shard kinds (run, idem, kv, queue) while a constant-rate
// continuous writer runs concurrently through primary crash/failover, follower
// disk wipe + full snapshot catchup, and follower network partition +
// rejoin catchup under fault-amplifying tail limits.
func TestGateRunIdemContinuousWriterChaosCatchup(t *testing.T) {
	for _, f := range allGateEngineFactories() {
		t.Run(f.Name(), func(t *testing.T) {
			if f.Kind() == cluster.ShardKindRun {
				runGateRunIdemContinuousWriterChaosCatchup(t)
				return
			}
			runGateContinuousWriterChaosCatchupForFactory(t, f)
		})
	}
}

func runGateRunIdemContinuousWriterChaosCatchup(t *testing.T) {
	ctx := context.Background()
	const (
		seed               = uint64(9001)
		tailMaxRecords     = 128
		catchupLiveBufSize = 16
	)

	cl := newRunIdemChaosCluster(t, seed, tailMaxRecords, catchupLiveBufSize)
	tbl := cl.coord.Table()
	require.Len(t, tbl.RunShardIDs, 1)
	require.Len(t, tbl.IdemShardIDs, 1)
	runShardID := tbl.RunShardIDs[0]
	idemShardID := tbl.IdemShardIDs[0]

	// Verify all Idem shards use Pebble chunked snapshots ("idem-pebble/1").
	for _, id := range cl.nodeOrder {
		idem := cl.node(id).IdemStore(idemShardID)
		require.NotNil(t, idem)
		require.Equal(t, cluster.IdemPebbleSnapshotEngineTag, idem.FileSnapshotStore().SnapshotEngineTag(), "node %s idem shard must use Pebble FileSnapshotStore", id)
	}

	var (
		inFaultWindow   atomic.Bool
		inCatchupWindow atomic.Bool
	)
	writer := newContinuousRunIdemWriter(t, cl, seed, &inFaultWindow, &inCatchupWindow)

	// Seed 36 initial runs with 12 KiB events + 4 KiB steps and flush them to
	// cold blocks + Pebble SSTs so full snapshot catchup copies real
	// multi-chunk cold and Pebble files.
	seedCount := 36
	if testing.Short() {
		seedCount = 16
	}
	writer.seedInitialRuns(t, ctx, seedCount)

	flushAndReclaimSurviving := func() int {
		totalReclaimed := 0
		for _, id := range cl.nodeOrder {
			n := cl.node(id)
			if n == nil || cl.nodePart[id].Load() {
				continue
			}
			if eng := n.Engine(runShardID); eng != nil {
				_, durLSN, _, _ := eng.WALState()
				if durLSN > 0 {
					_ = eng.FlushDirtyForSnapshot(ctx, durLSN, 0)
					_ = eng.FlushTombstones()
				}
			}
			reclaimed, err := n.ReclaimSharedWAL()
			if err == nil {
				totalReclaimed += reclaimed
			}
		}
		return totalReclaimed
	}
	flushAndReclaimSurviving()

	// Start the constant-rate continuous background writer goroutine.
	stopCh := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		writer.run(ctx, stopCh)
	}()

	waitUntil(t, 5*time.Second, "continuous Run+Idem writer warm up", func() bool {
		return writer.ackedWrites.Load() >= 40
	})

	pickPureFollower := func(prefer string) string {
		curTbl := cl.coord.Table()
		runRow, _ := curTbl.Shard(runShardID)
		idemRow, _ := curTbl.Shard(idemShardID)
		if prefer != "" && prefer != runRow.Primary && prefer != idemRow.Primary {
			return prefer
		}
		for _, id := range cl.nodeOrder {
			if id != runRow.Primary && id != idemRow.Primary {
				return id
			}
		}
		// With 3 nodes and 2 shards, pigeonhole principle guarantees a pure follower.
		t.Fatalf("no pure follower found: runPrimary=%s idemPrimary=%s", runRow.Primary, idemRow.Primary)
		return ""
	}

	// -------------------------------------------------------------------------
	// Fault 1: Primary crash + failover election + restart under continuous writes
	// -------------------------------------------------------------------------
	{
		runRow, ok := cl.coord.Table().Shard(runShardID)
		require.True(t, ok)
		crashedPrimary := runRow.Primary
		cl.assertZeroTailOverflows(t)

		inFaultWindow.Store(true)
		cl.crashNode(crashedPrimary, sim.PowerLossDropAll)

		waitUntil(t, 8*time.Second, "failover election away from crashed primary", func() bool {
			curTbl := cl.coord.Table()
			for _, sr := range curTbl.Shards {
				if sr.Primary == "" || sr.Primary == crashedPrimary || sr.MinCommittedTerm < sr.Term {
					return false
				}
				n := cl.node(sr.Primary)
				if n == nil {
					return false
				}
				rep := n.Replica(sr.ShardID)
				if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
					return false
				}
			}
			return true
		})

		// Keep writing through the degraded RF=2 window before restarting.
		time.Sleep(100 * time.Millisecond)

		doneRejectsBefore := cl.catchupDoneRejects.Load()
		inCatchupWindow.Store(true)
		cl.restartNode(crashedPrimary)
		cl.waitAllOpenAndInSync(12*time.Second, 3, "crashed primary restarts and rejoins RF=3")
		inCatchupWindow.Store(false)
		inFaultWindow.Store(false)

		require.Equal(t, doneRejectsBefore, cl.catchupDoneRejects.Load(),
			"Fault 1 restart catchup must complete with zero CatchupDone rejections")
		cl.assertZeroTailOverflows(t)
		writer.verifySettled(t, ctx, "after_fault1_primary_crash", false)
	}

	// -------------------------------------------------------------------------
	// fault 2: Follower disk wipe + full snapshot catchup under continuous writes
	// -------------------------------------------------------------------------
	wipeNode := pickPureFollower("")
	{
		cl.assertZeroTailOverflows(t)
		inFaultWindow.Store(true)
		cl.crashNode(wipeNode, sim.PowerLossDropAll)

		// Wait for surviving primaries to shrink wipeNode out of InSync on BOTH shards.
		waitUntil(t, 8*time.Second, "wiped follower shrunk out of InSync on Run+Idem", func() bool {
			curTbl := cl.coord.Table()
			for _, sr := range curTbl.Shards {
				if slices.Contains(sr.InSync, wipeNode) {
					return false
				}
				if sr.Primary == "" || sr.Primary == wipeNode || sr.MinCommittedTerm < sr.Term {
					return false
				}
			}
			return true
		})

		// Flush dirty runs & reclaim WAL on surviving nodes so wiped follower
		// MUST execute full chunked snapshot catchup on both shards.
		flushAndReclaimSurviving()
		cl.wipeNodeDisk(wipeNode)

		startsBefore := cl.catchupStarts.Load()
		doneRejectsBefore := cl.catchupDoneRejects.Load()
		chunksBefore := cl.catchupChunks.Load()
		writesBefore := writer.writesDuringCatchup.Load()

		// Pace chunk transfers slightly (~25ms for up to 24 chunks) while keeping
		// stream 0 live batches unthrottled so snapshot transfer, WAL replay,
		// and RegisterExpanding genuinely overlap > 200 continuous writes under
		// CatchupLiveBufSize=16 and TailMaxRecords=128.
		cl.chunkDelayBudget.Store(24)
		cl.chunkDelayNS.Store(int64(25 * time.Millisecond))
		cl.holdChunksForWrites(writer.ackedDuringCatchup.Load)
		inCatchupWindow.Store(true)

		cl.restartNode(wipeNode)
		cl.waitAllOpenAndInSync(15*time.Second, 3, "wiped follower completes full catchup and rejoins RF=3")

		inCatchupWindow.Store(false)
		cl.chunkHold.Store(nil)
		cl.chunkDelayNS.Store(0)
		inFaultWindow.Store(false)

		wipeCatchupWrites := writer.writesDuringCatchup.Load() - writesBefore
		wipeCatchupStarts := cl.catchupStarts.Load() - startsBefore
		wipeChunks := cl.catchupChunks.Load() - chunksBefore
		t.Logf("Fault 2 (follower wipe=%s): catchupWrites=%d catchupStarts=%d chunks=%d doneRejects=%d",
			wipeNode, wipeCatchupWrites, wipeCatchupStarts, wipeChunks, cl.catchupDoneRejects.Load()-doneRejectsBefore)

		require.Positive(t, wipeChunks, "wiped follower must transfer real snapshot chunks during snapshot transfer")
		require.Equal(t, doneRejectsBefore, cl.catchupDoneRejects.Load(),
			"Fault 2 full catchup must have zero CatchupDone rejections")
		require.Equal(t, int64(2), wipeCatchupStarts,
			"wiped follower must complete Run+Idem catchup cleanly on first attempt (1 per shard)")
		require.Zero(t, cl.catchupLiveErrors.Load(),
			"Fault 2 live catchup stream must have zero non-closing errors")
		cl.assertZeroTailOverflows(t)
		writer.verifySettled(t, ctx, "after_fault2_follower_wipe", false)
	}

	// -------------------------------------------------------------------------
	// Fault 3: Follower network partition / pause + rejoin catchup under continuous writes
	// -------------------------------------------------------------------------
	{
		var preferOther string
		for _, id := range cl.nodeOrder {
			if id != wipeNode {
				preferOther = id
				break
			}
		}
		partNode := pickPureFollower(preferOther)
		cl.assertZeroTailOverflows(t)

		inFaultWindow.Store(true)
		// committedLSN reads each shard from its primary.  the writer splits
		// its writes across the run and idem shards, so a total write count
		// does not show that each shard tail evicted the partitioned node.
		committedLSN := func() map[uint32]uint64 {
			out := make(map[uint32]uint64)
			for _, sr := range cl.coord.Table().Shards {
				if n := cl.node(sr.Primary); n != nil {
					if rep := n.Replica(sr.ShardID); rep != nil {
						out[sr.ShardID] = rep.BuildReport().CommittedLSN
					}
				}
			}
			return out
		}
		lsnAtPartition := committedLSN()
		cl.isolateNode(partNode)

		// every shard commits more than tailMaxRecords records while partNode
		// is away, so its rejoin cannot use the tail and must run a full
		// catchup under writes.  -short only lowers the margin above the tail.
		minPartRecords := uint64(tailMaxRecords + 32)
		if testing.Short() {
			minPartRecords = uint64(tailMaxRecords + 8)
		}
		waitUntil(t, 15*time.Second, "partitioned follower shrunk out of InSync and tail evicted", func() bool {
			cur := committedLSN()
			for sid, base := range lsnAtPartition {
				if cur[sid] < base+minPartRecords {
					return false
				}
			}
			curTbl := cl.coord.Table()
			for _, sr := range curTbl.Shards {
				if slices.Contains(sr.InSync, partNode) {
					return false
				}
			}
			return true
		})
		lsnAtHeal := committedLSN()
		for sid, base := range lsnAtPartition {
			require.Greater(t, lsnAtHeal[sid]-base, uint64(tailMaxRecords),
				"Fault 3 shard %d must commit more records than its tail keeps while %s is away", sid, partNode)
		}
		t.Logf("Fault 3 records committed while %s was away: before=%v at heal=%v", partNode, lsnAtPartition, lsnAtHeal)

		startsBefore := cl.catchupStarts.Load()
		doneRejectsBefore := cl.catchupDoneRejects.Load()
		writesBefore := writer.writesDuringCatchup.Load()

		cl.chunkDelayBudget.Store(20)
		cl.chunkDelayNS.Store(int64(20 * time.Millisecond))
		cl.holdChunksForWrites(writer.ackedDuringCatchup.Load)
		inCatchupWindow.Store(true)

		cl.healNode(partNode)
		cl.waitAllOpenAndInSync(15*time.Second, 3, "healed follower completes catchup and rejoins RF=3")

		inCatchupWindow.Store(false)
		cl.chunkHold.Store(nil)
		cl.chunkDelayNS.Store(0)
		inFaultWindow.Store(false)

		partCatchupWrites := writer.writesDuringCatchup.Load() - writesBefore
		partCatchupStarts := cl.catchupStarts.Load() - startsBefore
		t.Logf("Fault 3 (partitioned follower=%s): catchupWrites=%d catchupStarts=%d doneRejects=%d",
			partNode, partCatchupWrites, partCatchupStarts, cl.catchupDoneRejects.Load()-doneRejectsBefore)

		require.GreaterOrEqual(t, partCatchupStarts, int64(len(lsnAtPartition)),
			"Fault 3 rejoin must run a full catchup on every shard because each tail evicted the node")
		require.Equal(t, doneRejectsBefore, cl.catchupDoneRejects.Load(),
			"Fault 3 rejoin catchup must have zero CatchupDone rejections")
		require.LessOrEqual(t, partCatchupStarts, int64(2),
			"Fault 3 rejoin catchup must complete cleanly on first attempt without retry storms")
		require.Zero(t, cl.catchupLiveErrors.Load(),
			"Fault 3 live catchup stream must have zero non-closing errors")
		cl.assertZeroTailOverflows(t)
		writer.verifySettled(t, ctx, "after_fault3_follower_partition", false)
	}

	// Stop continuous writer cleanly and check zero fatal errors.
	close(stopCh)
	writerWG.Wait()
	require.Empty(t, writer.errors(), "continuous Run+Idem writer fatal errors: %v", writer.errors())

	minCatchupWrites := gateMinCatchupWrites()
	require.Greater(t, writer.writesDuringCatchup.Load(), minCatchupWrites,
		"expected > %d continuous writes during catchup windows (got %d)", minCatchupWrites, writer.writesDuringCatchup.Load())
	require.Greater(t, writer.ackedDuringCatchup.Load(), minCatchupWrites,
		"expected > %d acknowledged continuous writes during catchup windows (got %d)", minCatchupWrites, writer.ackedDuringCatchup.Load())
	require.Positive(t, writer.readOps.Load(), "expected concurrent LoadExecutionState reads")

	// -------------------------------------------------------------------------
	// verify shared node WAL reclamation advances cleanly after catchup
	// -------------------------------------------------------------------------
	// Wait for all 3 replicas to converge on both Run and Idem shards.
	waitUntil(t, 8*time.Second, "all replicas converge before WAL reclamation", func() bool {
		curTbl := cl.coord.Table()
		for _, sr := range curTbl.Shards {
			pNode := cl.node(sr.Primary)
			if pNode == nil {
				return false
			}
			var wantLSN uint64
			if sr.Kind == cluster.ShardKindRun {
				_, _, wantLSN, _ = pNode.Engine(sr.ShardID).WALState()
			} else {
				_, _, wantLSN, _ = pNode.IdemStore(sr.ShardID).WALState()
			}
			if wantLSN == 0 {
				return false
			}
			for _, id := range cl.nodeOrder {
				n := cl.node(id)
				if n == nil {
					return false
				}
				var gotLSN uint64
				if sr.Kind == cluster.ShardKindRun {
					_, _, gotLSN, _ = n.Engine(sr.ShardID).WALState()
				} else {
					_, _, gotLSN, _ = n.IdemStore(sr.ShardID).WALState()
				}
				if gotLSN < wantLSN {
					return false
				}
			}
		}
		return true
	})

	var totalReclaimed int
	for _, id := range cl.nodeOrder {
		n := cl.node(id)
		require.NotNil(t, n)
		w := n.WALCoordinator().WAL()
		require.NotNil(t, w)

		// Flush all dirty runs & tombstones, then reclaim shared WAL.
		eng := n.Engine(runShardID)
		require.NotNil(t, eng)
		_, durLSN, _, _ := eng.WALState()
		require.NoError(t, eng.FlushDirtyForSnapshot(ctx, durLSN, 0))
		require.NoError(t, eng.FlushTombstones())

		reclaimed, err := n.ReclaimSharedWAL()
		require.NoError(t, err, "node %s ReclaimSharedWAL failed", id)
		totalReclaimed += reclaimed

		// Neither caught-up shard may remain forgotten in WAL after catchup.
		require.False(t, w.IsShardForgotten(runShardID), "node %s run shard remained forgotten after catchup", id)
		require.False(t, w.IsShardForgotten(idemShardID), "node %s idem shard remained forgotten after catchup", id)

		runCkpt := w.Checkpoint(runShardID)
		idemCkpt := w.Checkpoint(idemShardID)
		require.Greater(t, runCkpt, uint64(1), "node %s run shard WAL checkpoint did not advance (ckpt=%d)", id, runCkpt)
		require.Greater(t, idemCkpt, uint64(1), "node %s idem shard WAL checkpoint did not advance (ckpt=%d)", id, idemCkpt)
		t.Logf("WAL reclaim node=%s: reclaimedSegs=%d remainingSealed=%d runCkpt=%d idemCkpt=%d",
			id, reclaimed, w.Stats().SealedSegments, runCkpt, idemCkpt)
	}
	require.Positive(t, totalReclaimed, "expected shared node WAL reclamation to physically reclaim sealed segments after catchup")

	// Transfer primary of BOTH Run and Idem shards to the wiped-and-caught-up
	// follower so final 100% linearizability + GlobalKey dedup verification
	// reads directly from the node that executed full catchup under load!
	for _, sid := range []uint32{runShardID, idemShardID} {
		sr, ok := cl.coord.Table().Shard(sid)
		require.True(t, ok)
		if sr.Primary == wipeNode {
			continue
		}
		trCtx, trCancel := context.WithTimeout(ctx, 5*time.Second)
		require.NoError(t, cl.client.TransferPrimary(trCtx, sid, wipeNode),
			"transfer shard %d primary -> wiped node %s", sid, wipeNode)
		trCancel()
	}

	// Final 100% linearizability verification (runs + steps + deletes + GlobalKey dedup).
	writer.verifySettled(t, ctx, "final_on_wiped_follower", true)

	// Final zero catchup livelock storm checks across all nodes and shards.
	cl.assertZeroTailOverflows(t)
	for _, id := range cl.nodeOrder {
		n := cl.node(id)
		require.NotNil(t, n)
		for _, sr := range cl.coord.Table().Shards {
			rep := n.Replica(sr.ShardID)
			require.NotNil(t, rep)
			require.Zero(t, rep.ActiveCatchupSessions(),
				"node %s shard %d leaked active catchup session", id, sr.ShardID)
		}
	}
	require.Zero(t, cl.catchupDoneRejects.Load(), "expected zero CatchupDone rejections across entire gate")
	require.Zero(t, cl.catchupLiveErrors.Load(), "expected zero live catchup stream errors across entire gate")

	t.Logf("TestGateRunIdemContinuousWriterChaosCatchup PASSED: totalWrites=%d ackedWrites=%d reads=%d writesDuringFaults=%d writesDuringCatchup=%d ackedDuringCatchup=%d liveRuns=%d deletedRuns=%d catchupStarts=%d totalReclaimedSegs=%d",
		writer.totalWrites.Load(), writer.ackedWrites.Load(), writer.readOps.Load(),
		writer.writesDuringFaults.Load(), writer.writesDuringCatchup.Load(), writer.ackedDuringCatchup.Load(),
		len(writer.liveOrder), len(writer.deletedRuns),
		cl.catchupStarts.Load(), totalReclaimed)
}

// chunkHoldMax is the longest one catchup chunk waits for the writer.  it is
// far below the catchup stall timeout, so a held chunk never fails the copy.
const chunkHoldMax = 250 * time.Millisecond

// gateMinCatchupWrites is the number of writes the gate requires during all
// catchup windows together.
func gateMinCatchupWrites() int64 {
	if testing.Short() {
		return 80
	}
	return 200
}

// holdChunksForWrites keeps the delayed chunks of a catchup window until the
// writer has more than gateMinCatchupWrites acknowledged writes in all catchup
// windows together.  on a busy machine a fixed delay ends the window before
// the writer reaches that count.
func (c *runIdemChaosCluster) holdChunksForWrites(acked func() int64) {
	hold := func() bool { return acked() > gateMinCatchupWrites() }
	c.chunkHold.Store(&hold)
}
