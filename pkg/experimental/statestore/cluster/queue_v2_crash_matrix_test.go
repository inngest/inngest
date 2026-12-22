package cluster

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/stretchr/testify/require"
)

// crashableNodePebbleFS wraps a crashable *vfs.MemFS so crashNode can
// linearizably freeze Pebble writes/syncs at the exact CrashClone instant.
// Any in-flight Checkpoint / ReadPartitionSnapshotChunk / Node.Close that has
// not yet synced Pebble fails with syscall.EIO and cannot subsequently write
// queue_v2_checkpoint.bin or qgroup_ckpt.bin referencing un-cloned Pebble state.
type crashableNodePebbleFS struct {
	mu     sync.RWMutex
	frozen bool
	inner  *vfs.MemFS
}

func newCrashableNodePebbleFS(inner *vfs.MemFS) *crashableNodePebbleFS {
	return &crashableNodePebbleFS{inner: inner}
}

func (f *crashableNodePebbleFS) FreezeAndClone() *vfs.MemFS {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frozen = true
	return f.inner.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
}

func (f *crashableNodePebbleFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return nil, syscall.EIO
	}
	file, err := f.inner.Create(name, category)
	if err != nil {
		return nil, err
	}
	return &crashableNodePebbleFile{fs: f, file: file}, nil
}

func (f *crashableNodePebbleFS) Link(oldname, newname string) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return syscall.EIO
	}
	return f.inner.Link(oldname, newname)
}

func (f *crashableNodePebbleFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	return f.inner.Open(name, opts...)
}

func (f *crashableNodePebbleFS) OpenReadWrite(name string, category vfs.DiskWriteCategory, opts ...vfs.OpenOption) (vfs.File, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return nil, syscall.EIO
	}
	file, err := f.inner.OpenReadWrite(name, category, opts...)
	if err != nil {
		return nil, err
	}
	return &crashableNodePebbleFile{fs: f, file: file}, nil
}

func (f *crashableNodePebbleFS) OpenDir(name string) (vfs.File, error) {
	file, err := f.inner.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &crashableNodePebbleFile{fs: f, file: file}, nil
}

func (f *crashableNodePebbleFS) Remove(name string) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return syscall.EIO
	}
	return f.inner.Remove(name)
}

func (f *crashableNodePebbleFS) RemoveAll(name string) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return syscall.EIO
	}
	return f.inner.RemoveAll(name)
}

func (f *crashableNodePebbleFS) Rename(oldname, newname string) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return syscall.EIO
	}
	return f.inner.Rename(oldname, newname)
}

func (f *crashableNodePebbleFS) ReuseForWrite(oldname, newname string, category vfs.DiskWriteCategory) (vfs.File, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return nil, syscall.EIO
	}
	file, err := f.inner.ReuseForWrite(oldname, newname, category)
	if err != nil {
		return nil, err
	}
	return &crashableNodePebbleFile{fs: f, file: file}, nil
}

func (f *crashableNodePebbleFS) MkdirAll(dir string, perm os.FileMode) error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return syscall.EIO
	}
	return f.inner.MkdirAll(dir, perm)
}

func (f *crashableNodePebbleFS) Lock(name string) (io.Closer, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.frozen {
		return nil, syscall.EIO
	}
	return f.inner.Lock(name)
}

func (f *crashableNodePebbleFS) List(dir string) ([]string, error) { return f.inner.List(dir) }
func (f *crashableNodePebbleFS) Stat(name string) (vfs.FileInfo, error) {
	return f.inner.Stat(name)
}
func (f *crashableNodePebbleFS) PathBase(path string) string    { return f.inner.PathBase(path) }
func (f *crashableNodePebbleFS) PathJoin(elem ...string) string { return f.inner.PathJoin(elem...) }
func (f *crashableNodePebbleFS) PathDir(path string) string     { return f.inner.PathDir(path) }
func (f *crashableNodePebbleFS) GetDiskUsage(path string) (vfs.DiskUsage, error) {
	return f.inner.GetDiskUsage(path)
}
func (f *crashableNodePebbleFS) Unwrap() vfs.FS { return nil }

type crashableNodePebbleFile struct {
	fs   *crashableNodePebbleFS
	file vfs.File
}

func (f *crashableNodePebbleFile) Close() error { return f.file.Close() }
func (f *crashableNodePebbleFile) Read(p []byte) (int, error) {
	return f.file.Read(p)
}
func (f *crashableNodePebbleFile) ReadAt(p []byte, off int64) (int, error) {
	return f.file.ReadAt(p, off)
}
func (f *crashableNodePebbleFile) Write(p []byte) (int, error) {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	if f.fs.frozen {
		return 0, syscall.EIO
	}
	return f.file.Write(p)
}
func (f *crashableNodePebbleFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	if f.fs.frozen {
		return 0, syscall.EIO
	}
	return f.file.WriteAt(p, off)
}
func (f *crashableNodePebbleFile) Preallocate(offset, length int64) error {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	if f.fs.frozen {
		return syscall.EIO
	}
	return f.file.Preallocate(offset, length)
}
func (f *crashableNodePebbleFile) Stat() (vfs.FileInfo, error) { return f.file.Stat() }
func (f *crashableNodePebbleFile) Sync() error {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	if f.fs.frozen {
		return syscall.EIO
	}
	return f.file.Sync()
}
func (f *crashableNodePebbleFile) SyncTo(length int64) (bool, error) {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	if f.fs.frozen {
		return false, syscall.EIO
	}
	return f.file.SyncTo(length)
}
func (f *crashableNodePebbleFile) SyncData() error {
	f.fs.mu.RLock()
	defer f.fs.mu.RUnlock()
	if f.fs.frozen {
		return syscall.EIO
	}
	return f.file.SyncData()
}
func (f *crashableNodePebbleFile) Prefetch(offset, length int64) error {
	return f.file.Prefetch(offset, length)
}
func (f *crashableNodePebbleFile) Fd() uintptr { return f.file.Fd() }

// nodeRPCGate tracks in-flight RPCs for one node boot so crashNode can
// immediately cancel their contexts and wait for all RPC goroutines to exit
// before the node is reopened on the same DataDir.
type nodeRPCGate struct {
	mu     sync.Mutex
	closed bool
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newNodeRPCGate(parent context.Context) *nodeRPCGate {
	ctx, cancel := context.WithCancel(parent)
	return &nodeRPCGate{ctx: ctx, cancel: cancel}
}

func (g *nodeRPCGate) closeAndCancel() {
	g.mu.Lock()
	g.closed = true
	cancel := g.cancel
	g.mu.Unlock()
	cancel()
}

func (g *nodeRPCGate) wrap(h Handler) Handler {
	return func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		g.mu.Lock()
		if g.closed {
			g.mu.Unlock()
			return 0, nil, ErrPeerUnavailable
		}
		g.wg.Add(1)
		gateCtx := g.ctx
		g.mu.Unlock()
		defer g.wg.Done()

		callCtx, stop := context.WithCancel(ctx)
		stopWatch := context.AfterFunc(gateCtx, stop)
		defer func() {
			stopWatch()
			stop()
		}()
		return h(callCtx, msgID, payload)
	}
}

type qv2CrashCluster struct {
	t             *testing.T
	clk           *offsetWallClock
	coord         *MemCoordinator
	ctrl          *Controller
	nodes         map[string]*Node
	nodeOrder     []string
	addrs         map[string]string
	azs           map[string]string
	dataDirs      map[string]string
	pebbleFS      map[string]*vfs.MemFS
	bootSeq       map[string]int
	transports    map[string]*tcp.Transport
	handlerMu     *sync.RWMutex
	handlers      map[string]Handler
	rpcGates      map[string]*nodeRPCGate
	clientTr      *tcp.Transport
	client        *Client
	ctx           context.Context
	cancel        context.CancelFunc
	mutateNodeCfg func(nodeID string, cfg *NodeConfig)

	closedMu       sync.Mutex
	closedNodes    map[string]bool
	pebbleWrappers map[string]*crashableNodePebbleFS
}

func newQV2CrashCluster(t *testing.T, clk *offsetWallClock, mutateNodeCfg func(nodeID string, cfg *NodeConfig)) *qv2CrashCluster {
	t.Helper()
	return newQV2CrashClusterSized(t, clk, 3, 1, mutateNodeCfg)
}

func newQV2CrashClusterSized(t *testing.T, clk *offsetWallClock, numNodes, numQueueShards int, mutateNodeCfg func(nodeID string, cfg *NodeConfig)) *qv2CrashCluster {
	t.Helper()
	if clk == nil {
		clk = newOffsetWallClock()
	}

	queuePartCount := numQueueShards
	rf := numNodes
	leaseTTL := 800 * time.Millisecond
	maxDrift := 50 * time.Millisecond
	reportInterval := 60 * time.Millisecond

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "qv2-crash-leader",
		LeaderAddr: "qv2-crash-leader",
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	nodeIDs := make([]string, numNodes)
	azNames := []string{"az-a", "az-b", "az-c"}
	addrs := make(map[string]string, numNodes)
	azs := make(map[string]string, numNodes)
	dataDirs := make(map[string]string, numNodes)
	pebbleFS := make(map[string]*vfs.MemFS, numNodes)
	bootSeq := make(map[string]int, numNodes)
	transports := make(map[string]*tcp.Transport, numNodes)
	var handlerMu sync.RWMutex
	handlers := make(map[string]Handler, numNodes)

	for i := range numNodes {
		id := fmt.Sprintf("qv2c-n%d", i+1)
		nodeIDs[i] = id
		azs[id] = azNames[i%len(azNames)]
		dataDirs[id] = t.TempDir()
		pebbleFS[id] = vfs.NewCrashableMem()
		bootSeq[id] = 1

		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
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
		require.NoError(t, err, "tcp listen %s", id)
		transports[id] = tr
		addrs[id] = addr
	}

	initNodes := make([]NodeRow, numNodes)
	for i, id := range nodeIDs {
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[id],
			BootID: fmt.Sprintf("%s-boot-1", id),
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, Command{
		Type:                CmdInit,
		Nodes:               initNodes,
		RF:                  rf,
		NumQueueShards:      numQueueShards,
		QueuePartitionCount: queuePartCount,
		LeaseTTLMS:          leaseTTL.Milliseconds(),
		MaxDriftMS:          maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	ctrl := NewController(coord, ControllerConfig{
		Clock:        clk,
		LeaseTTL:     leaseTTL,
		MaxDrift:     maxDrift,
		StepInterval: 50 * time.Millisecond,
	})

	cc := &qv2CrashCluster{
		t:             t,
		clk:           clk,
		coord:         coord,
		ctrl:          ctrl,
		nodes:         make(map[string]*Node, numNodes),
		nodeOrder:     nodeIDs,
		addrs:         addrs,
		azs:           azs,
		dataDirs:      dataDirs,
		pebbleFS:      pebbleFS,
		bootSeq:       bootSeq,
		transports:    transports,
		handlerMu:     &handlerMu,
		handlers:      handlers,
		ctx:           ctx,
		cancel:        cancel,
		mutateNodeCfg: mutateNodeCfg,
		closedNodes:   make(map[string]bool),
	}

	for _, id := range nodeIDs {
		nodeCfg := cc.buildNodeConfig(id, reportInterval)
		node, err := NewNode(nodeCfg)
		if err != nil {
			cc.close()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		cc.nodes[id] = node
		cc.installTrackedHandler(id, node.HandleRPC)
	}

	for _, id := range nodeIDs {
		if err := cc.nodes[id].Start(ctx); err != nil {
			cc.close()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	cc.waitAllOpenAndSynced(12 * time.Second)
	for _, id := range nodeIDs {
		_, err := cc.nodes[id].SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	client, err := NewClient(ClientConfig{
		Transport:    clientTr,
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   20,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cc.close()
		t.Fatalf("NewClient: %v", err)
	}
	cc.clientTr = clientTr
	cc.client = client
	t.Cleanup(cc.close)
	return cc
}

func (cc *qv2CrashCluster) installTrackedHandler(id string, h Handler) {
	gate := newNodeRPCGate(cc.ctx)
	wrapped := gate.wrap(h)
	cc.handlerMu.Lock()
	if cc.rpcGates == nil {
		cc.rpcGates = make(map[string]*nodeRPCGate, len(cc.nodeOrder))
	}
	cc.rpcGates[id] = gate
	cc.handlers[id] = wrapped
	cc.handlerMu.Unlock()
}

func (cc *qv2CrashCluster) ensureTrackedHandlers() {
	cc.handlerMu.Lock()
	defer cc.handlerMu.Unlock()
	if cc.rpcGates == nil {
		cc.rpcGates = make(map[string]*nodeRPCGate, len(cc.nodeOrder))
	}
	for _, id := range cc.nodeOrder {
		if cc.handlers[id] != nil && cc.rpcGates[id] == nil {
			gate := newNodeRPCGate(cc.ctx)
			cc.rpcGates[id] = gate
			cc.handlers[id] = gate.wrap(cc.handlers[id])
		}
	}
}

func (cc *qv2CrashCluster) buildNodeConfig(id string, reportInterval time.Duration) NodeConfig {
	wrapper := newCrashableNodePebbleFS(cc.pebbleFS[id])
	cc.closedMu.Lock()
	if cc.pebbleWrappers == nil {
		cc.pebbleWrappers = make(map[string]*crashableNodePebbleFS, len(cc.nodeOrder))
	}
	cc.pebbleWrappers[id] = wrapper
	cc.closedMu.Unlock()

	nodeCfg := NodeConfig{
		NodeID:                      id,
		Addr:                        cc.addrs[id],
		AZ:                          cc.azs[id],
		BootID:                      fmt.Sprintf("%s-boot-%d", id, cc.bootSeq[id]),
		DataDir:                     cc.dataDirs[id],
		QueuePebbleFS:               wrapper,
		Clock:                       cc.clk,
		Coordinator:                 cc.coord,
		Controller:                  cc.ctrl,
		Transport:                   cc.transports[id],
		ReportInterval:              reportInterval,
		KeyTTL:                      24 * time.Hour,
		KVCacheBytes:                64 << 20,
		KVMinBlockCacheBytes:        8 << 20,
		KVMemTableBytes:             4 << 20,
		KVPebblePoolDBs:             2,
		QueueV2:                     true,
		QueuePebblePoolDBs:          2,
		QueueColdIndexMemTableBytes: 4 << 20,
		QueueUseMemColdIndex:        false,
		QueueDirectColdLeadMS:       60_000,
		QueueMaxSegmentsPerSST:      DefaultQueueMaxSegmentsPerSST,
		QueueMaxSSTDueSpanMS:        DefaultQueueMaxSSTDueSpanMS,
		QueueColdLogSegmentBytes:    64 << 10,
		QueueColdLogSealIdleAge:     25 * time.Millisecond,
		QueueLeaderInterval:         35 * time.Millisecond,
		QueueMaintInterval:          time.Hour,
		KVCommitPersistInterval:     20 * time.Millisecond,
		KVCommitPersistMinInterval:  5 * time.Millisecond,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxOverflowBytes(8 << 20),
			engine.WithMaxRuns(64),
		},
	}
	if cc.mutateNodeCfg != nil {
		cc.mutateNodeCfg(id, &nodeCfg)
	}
	return nodeCfg
}

func (cc *qv2CrashCluster) waitAllOpenAndSynced(timeout time.Duration) {
	cc.t.Helper()
	cc.ensureTrackedHandlers()
	queueTCPWaitUntil(cc.t, timeout, "all crash-matrix RF3 queue replicas open and synced", func() bool {
		tbl := cc.coord.Table()
		if len(tbl.QueueShardIDs) == 0 {
			return false
		}
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) != len(cc.nodeOrder) {
				return false
			}
			priNode := cc.nodes[sr.Primary]
			if priNode == nil {
				return false
			}
			rep := priNode.Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary {
				return false
			}
			qg := priNode.QueueGroup(sid)
			if qg == nil || qg.IsFenced() || qg.Role() != queuev2.RolePrimary {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				pn := cc.nodes[peer]
				if pn == nil || pn.Replica(sid) == nil || pn.QueueGroup(sid) == nil {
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

// crashNode abruptly drops unsynced Pebble state via CrashClone before tearing
// down the running Node (no pre-crash Checkpoint or FlushIndex). It cancels all
// in-flight RPCs, linearizably freezes Pebble writes/syncs at the exact
// CrashClone instant so no in-flight ReadPartitionSnapshotChunk or Checkpoint
// can land queue_v2_checkpoint.bin referencing un-cloned Pebble state, and waits
// for all RPC goroutines to exit before returning.
func (cc *qv2CrashCluster) crashNode(id string) {
	cc.t.Helper()
	cc.handlerMu.Lock()
	delete(cc.handlers, id)
	var gate *nodeRPCGate
	if cc.rpcGates != nil {
		gate = cc.rpcGates[id]
		delete(cc.rpcGates, id)
	}
	cc.handlerMu.Unlock()
	if gate != nil {
		gate.closeAndCancel()
	}

	cc.closedMu.Lock()
	n := cc.nodes[id]
	cc.nodes[id] = nil
	cc.closedNodes[id] = true
	var wrapper *crashableNodePebbleFS
	if cc.pebbleWrappers != nil {
		wrapper = cc.pebbleWrappers[id]
		delete(cc.pebbleWrappers, id)
	}
	cc.closedMu.Unlock()

	// Capture an un-flushed power-loss Pebble snapshot and freeze all further
	// Pebble writes/syncs atomically before Node.Close() runs.
	var crashedFS *vfs.MemFS
	if wrapper != nil {
		crashedFS = wrapper.FreezeAndClone()
	} else {
		crashedFS = cc.pebbleFS[id].CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	}
	if n != nil {
		_ = n.Close()
	}
	if gate != nil {
		gate.wg.Wait()
	}
	cc.pebbleFS[id] = crashedFS
}

func (cc *qv2CrashCluster) reopenNode(id string) *Node {
	cc.t.Helper()
	cc.bootSeq[id]++
	nodeCfg := cc.buildNodeConfig(id, 60*time.Millisecond)
	node, err := NewNode(nodeCfg)
	require.NoError(cc.t, err, "reopen NewNode %s", id)

	cc.closedMu.Lock()
	cc.nodes[id] = node
	cc.closedNodes[id] = false
	cc.closedMu.Unlock()

	cc.installTrackedHandler(id, node.HandleRPC)

	require.NoError(cc.t, node.Start(cc.ctx), "reopen Start %s", id)
	return node
}

func (cc *qv2CrashCluster) close() {
	cc.cancel()
	if cc.clientTr != nil {
		_ = cc.clientTr.Close()
	}
	for _, id := range cc.nodeOrder {
		cc.handlerMu.Lock()
		delete(cc.handlers, id)
		var gate *nodeRPCGate
		if cc.rpcGates != nil {
			gate = cc.rpcGates[id]
			delete(cc.rpcGates, id)
		}
		cc.handlerMu.Unlock()
		if gate != nil {
			gate.closeAndCancel()
		}
		if tr := cc.transports[id]; tr != nil {
			_ = tr.Close()
		}
		cc.closedMu.Lock()
		n := cc.nodes[id]
		cc.nodes[id] = nil
		cc.closedNodes[id] = true
		cc.closedMu.Unlock()
		if n != nil {
			_ = n.Close()
		}
		if gate != nil {
			gate.wg.Wait()
		}
	}
	_ = cc.coord.Close()
}

func qv2MakeULIDGroup(tsMS int64, seq uint64) [16]byte {
	var g [16]byte
	u := uint64(tsMS)
	g[0] = byte(u >> 40)
	g[1] = byte(u >> 32)
	g[2] = byte(u >> 24)
	g[3] = byte(u >> 16)
	g[4] = byte(u >> 8)
	g[5] = byte(u)
	binary.LittleEndian.PutUint64(g[8:16], seq)
	return g
}

func qv2MakeRealisticPayload(tag byte, id uint64, ver uint32) []byte {
	buf := make([]byte, 1536)
	buf[0] = tag
	binary.LittleEndian.PutUint64(buf[1:9], id)
	binary.LittleEndian.PutUint32(buf[9:13], ver)
	for i := 13; i < len(buf); i++ {
		buf[i] = byte((uint64(tag)*31 + id*17 + uint64(ver)*13 + uint64(i)) % 251)
	}
	return buf
}

func qv2CountColdCancelTombstones(t *testing.T, p *queueGroupPartition) (groupCancels, bulkCancels int) {
	t.Helper()
	low := []byte{coldstore.FamilyMeta, coldstore.MetaSubtypeGroupCancel}
	up := []byte{coldstore.FamilyMeta, coldstore.MetaSubtypeStoreMeta}
	it, err := p.coldIndex.NewIter(low, up)
	require.NoError(t, err)
	defer func() { require.NoError(t, it.Close()) }()
	for valid := it.First(); valid; valid = it.Next() {
		k := it.LogicalKey()
		if len(k) < 2 || k[0] != coldstore.FamilyMeta {
			continue
		}
		switch k[1] {
		case coldstore.MetaSubtypeGroupCancel:
			groupCancels++
		case coldstore.MetaSubtypeBulkCancel:
			bulkCancels++
		}
	}
	require.NoError(t, it.Error())
	return groupCancels, bulkCancels
}

func qv2CountColdGroupRows(t *testing.T, p *queueGroupPartition, groupID [16]byte) int {
	t.Helper()
	low := []byte{coldstore.FamilyGroup}
	up := []byte{coldstore.FamilyGroup + 1}
	it, err := p.coldIndex.NewIter(low, up)
	require.NoError(t, err)
	defer func() { require.NoError(t, it.Close()) }()
	count := 0
	for valid := it.First(); valid; valid = it.Next() {
		k := it.LogicalKey()
		if len(k) < 1+16 || k[0] != coldstore.FamilyGroup {
			continue
		}
		if groupID == ([16]byte{}) || [16]byte(k[1:17]) == groupID {
			count++
		}
	}
	require.NoError(t, it.Error())
	return count
}

func qv2WaitAllReplicasApplied(t *testing.T, nodes map[string]*Node, nodeOrder []string, sid uint32, targetLSN uint64) {
	t.Helper()
	queueTCPWaitUntil(t, 12*time.Second, fmt.Sprintf("all replicas apply LSN %d", targetLSN), func() bool {
		for _, nid := range nodeOrder {
			nd := nodes[nid]
			if nd == nil {
				return false
			}
			qg := nd.QueueGroup(sid)
			if qg == nil || qg.AppliedLSN() < targetLSN || qg.HasPendingApply() {
				return false
			}
		}
		return true
	})
}

func qv2AssertRF3LogicalParity(
	t *testing.T,
	ctx context.Context,
	label string,
	nodes map[string]*Node,
	nodeOrder []string,
	sid uint32,
	partID partition.PartitionID,
	primaryID string,
	ptrs []stqueue.PointerKey,
	inProgKeys []stqueue.ItemKey,
	allowLazyColdUpperBound bool,
) {
	t.Helper()
	priQG := nodes[primaryID].QueueGroup(sid)
	require.NotNil(t, priQG, "%s: primary QueueGroup missing", label)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
	priPart := priQG.Partition(partID)
	require.NotNil(t, priPart, "%s: primary Partition missing", label)
	priStats := priPart.Stats()
	require.Zero(t, priStats.ColdSegmentMissing, "%s: primary ColdSegmentMissing must be 0", label)
	require.Zero(t, priQG.ApplyErrors(), "%s: primary ApplyErrors must be 0", label)
	require.NoError(t, priQG.UnhealthyError(), "%s: primary must be healthy", label)

	priPeek := make(map[stqueue.PointerKey][]stqueue.StoredItem, len(ptrs))
	exactLiveColdByPtr := make(map[stqueue.PointerKey]int64, len(ptrs))
	var totalExactLiveCold int64
	for _, ptr := range ptrs {
		items, err := priPart.PeekPointer(ctx, stqueue.PeekPointerReq{Pointer: ptr, MaxItems: 512})
		require.NoError(t, err, "%s: primary PeekPointer", label)
		priPeek[ptr] = items
		pHot, _, _, _, _, _ := priPart.PointerCounts(ptr)
		exactCold := max(int64(0), int64(len(items))-int64(pHot))
		exactLiveColdByPtr[ptr] = exactCold
		totalExactLiveCold += exactCold
	}

	for _, nid := range nodeOrder {
		if nid == primaryID {
			continue
		}
		folQG := nodes[nid].QueueGroup(sid)
		require.NotNil(t, folQG, "%s: follower %s QueueGroup missing", label, nid)
		require.NoError(t, folQG.FlushPendingReplicatedContext(ctx))
		require.Zero(t, folQG.ApplyErrors(), "%s: follower %s ApplyErrors must be 0", label, nid)
		require.NoError(t, folQG.UnhealthyError(), "%s: follower %s must be healthy", label, nid)
		require.Zero(t, folQG.FollowerColdPayloadReads(), "%s: follower %s must have 0 cold payload reads", label, nid)
		require.Zero(t, folQG.FollowerExactIndexProbes(), "%s: follower %s must have 0 exact-index probes", label, nid)

		folPart := folQG.Partition(partID)
		require.NotNil(t, folPart, "%s: follower %s Partition missing", label, nid)
		folStats := folPart.Stats()
		require.Zero(t, folStats.ColdSegmentMissing, "%s: follower %s ColdSegmentMissing must be 0", label, nid)
		require.Equal(t, priStats.AppliedSeq, folStats.AppliedSeq, "%s: follower %s AppliedSeq mismatch", label, nid)
		require.Equal(t, priStats.HotItems, folStats.HotItems, "%s: follower %s HotItems mismatch", label, nid)
		if allowLazyColdUpperBound {
			// Either primary or follower may reconcile lazy CancelGroup / BulkCancel
			// tombstones via Checkpoint ahead of the other, so both replicas hold
			// valid upper bounds >= exact live cold count while exact live items
			// match below.
			require.GreaterOrEqual(t, priStats.ColdItems, totalExactLiveCold,
				"%s: primary ColdItems must not undercount exact live cold items", label)
			require.GreaterOrEqual(t, folStats.ColdItems, totalExactLiveCold,
				"%s: follower %s ColdItems must not undercount exact live cold items", label, nid)
		} else {
			require.Equal(t, priStats.ColdItems, folStats.ColdItems, "%s: follower %s ColdItems mismatch", label, nid)
		}
		require.Equal(t, priStats.InProgItems, folStats.InProgItems, "%s: follower %s InProgItems mismatch", label, nid)
		if !allowLazyColdUpperBound {
			if priStats.LivePointers != folStats.LivePointers {
				for i, ptr := range ptrs {
					pH, pC, pI, pP, pPk, pOK := priPart.PointerCounts(ptr)
					fH, fC, fI, fP, fPk, fOK := folPart.PointerCounts(ptr)
					t.Logf("%s ptr[%d] pri=(ok=%v h=%d c=%d ip=%d pr=%d pk=%v) fol[%s]=(ok=%v h=%d c=%d ip=%d pr=%d pk=%v)",
						label, i, pOK, pH, pC, pI, pP, pPk, nid, fOK, fH, fC, fI, fP, fPk)
				}
			}
			require.Equal(t, priStats.LivePointers, folStats.LivePointers, "%s: follower %s LivePointers mismatch", label, nid)
		}

		for _, ptr := range ptrs {
			pHot, pCold, pInProg, _, pParked, pOK := priPart.PointerCounts(ptr)
			fHot, fCold, fInProg, _, fParked, fOK := folPart.PointerCounts(ptr)
			if !allowLazyColdUpperBound {
				require.Equal(t, pOK, fOK, "%s: follower %s ptr presence mismatch", label, nid)
				require.Equal(t, pCold, fCold, "%s: follower %s ptr coldCount mismatch", label, nid)
			} else {
				exactCold := exactLiveColdByPtr[ptr]
				require.GreaterOrEqual(t, int64(pCold), exactCold, "%s: primary ptr coldCount undercount", label)
				require.GreaterOrEqual(t, int64(fCold), exactCold, "%s: follower %s ptr coldCount undercount", label, nid)
			}
			require.Equal(t, pHot, fHot, "%s: follower %s ptr hotLen mismatch", label, nid)
			require.Equal(t, pInProg, fInProg, "%s: follower %s ptr inProgCount mismatch", label, nid)
			require.Equal(t, pParked, fParked, "%s: follower %s ptr parked mismatch", label, nid)
		}

		for _, k := range inProgKeys {
			pe, pok := priPart.GetInProg(k)
			fe, fok := folPart.GetInProg(k)
			require.Equal(t, pok, fok, "%s: follower %s inProg presence mismatch for %x", label, nid, k)
			if pok {
				require.Equal(t, pe.Pointer, fe.Pointer, "%s: follower %s inProg pointer mismatch", label, nid)
				require.Equal(t, pe.GroupID, fe.GroupID, "%s: follower %s inProg group mismatch", label, nid)
				require.Equal(t, pe.AtMS, fe.AtMS, "%s: follower %s inProg AtMS mismatch", label, nid)
				require.Equal(t, pe.EnqueueSeq, fe.EnqueueSeq, "%s: follower %s inProg EnqueueSeq mismatch", label, nid)
				require.Equal(t, pe.Token, fe.Token, "%s: follower %s inProg Token mismatch", label, nid)
			}
		}

		// Temporarily inspect quiescent follower via primary read path without
		// altering steady-state follower counters, then restore RoleFollower.
		origRole := folPart.Role()
		folPart.SetRole(queuev2.RolePrimary)
		for _, ptr := range ptrs {
			fItems, err := folPart.PeekPointer(ctx, stqueue.PeekPointerReq{Pointer: ptr, MaxItems: 512})
			require.NoError(t, err, "%s: follower %s PeekPointer", label, nid)
			pItems := priPeek[ptr]
			require.Len(t, fItems, len(pItems), "%s: follower %s due-order item count mismatch", label, nid)
			for i := range pItems {
				require.Equal(t, pItems[i].ItemIDHash, fItems[i].ItemIDHash, "%s: follower %s item[%d] key mismatch", label, nid, i)
				require.Equal(t, pItems[i].AtMS, fItems[i].AtMS, "%s: follower %s item[%d] AtMS mismatch", label, nid, i)
				require.Equal(t, pItems[i].Payload, fItems[i].Payload, "%s: follower %s item[%d] payload mismatch", label, nid, i)
			}
		}
		folPart.SetRole(origRole)
	}
}

// TestQueueV2ClusterCrashMatrix_PebbleAheadOfCheckpoint exercises a 3-node RF3
// Queue v2 cluster (DeferEngineApply=true, real Pebble + coldlog) across hot
// and direct-to-cold enqueues (1.5 KiB payloads), ConfirmLease, hot/cold
// Requeue with backoff AtMS and payload replacement, item/group/bulk cancels,
// and AckLease. It runs mid-stream FlushIndex and RunColdGC BEFORE Checkpoint
// advances, appends further un-flushed mutations, and abruptly crashes and
// reopens followers, primary, and the entire cluster without pre-crash flushes.
func TestQueueV2ClusterCrashMatrix_PebbleAheadOfCheckpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	cc := newQV2CrashCluster(t, clk, func(_ string, cfg *NodeConfig) {
		cfg.QueueDirectColdLeadMS = 60_000
		cfg.QueueColdLogSegmentBytes = 32 << 10
		cfg.QueueColdLogSealIdleAge = 10 * time.Millisecond
		cfg.QueueMaintInterval = time.Hour
	})

	tbl := cc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	parts := tbl.PartitionsForGroup(sid)
	require.Len(t, parts, 1)
	partID := parts[0].PartitionID

	for _, nid := range cc.nodeOrder {
		qg := cc.nodes[nid].QueueGroup(sid)
		require.NotNil(t, qg)
		require.True(t, qg.deferEngineApply, "node %s must run with DeferEngineApply=true", nid)
	}

	groupScope := findQueueGroupForShard(t, tbl, sid, 0xC4A5)
	ptrHot := makeQueuePointerForGroup(groupScope, 1, 101)
	ptrCold := makeQueuePointerForGroup(groupScope, 2, 202)
	ptrRequeue := makeQueuePointerForGroup(groupScope, 3, 303)
	ptrCancel := makeQueuePointerForGroup(groupScope, 4, 404)
	ptrBulk := makeQueuePointerForGroup(groupScope, 5, 505)
	ptrInProg := makeQueuePointerForGroup(groupScope, 6, 606)
	allPtrs := []stqueue.PointerKey{ptrHot, ptrCold, ptrRequeue, ptrCancel, ptrBulk, ptrInProg}

	nowMS := clk.NowMS()
	liveGrp := qv2MakeULIDGroup(nowMS-60_000, 1)
	cancelGrp := qv2MakeULIDGroup(nowMS-60_000, 2)
	bulkGrp := qv2MakeULIDGroup(nowMS+5_000, 3)

	type expectedItem struct {
		key     stqueue.ItemKey
		ptr     stqueue.PointerKey
		atMS    int64
		payload []byte
	}
	expectedLive := make(map[stqueue.ItemKey]expectedItem)
	canceledKeys := make(map[stqueue.ItemKey]struct{})
	var activeInProgKeys []stqueue.ItemKey

	// Wave 0: seed a small baseline batch and take an initial Checkpoint so
	// qgroup_ckpt.bin exists on disk at an early LSN; all subsequent mutations
	// will intentionally run without advancing Checkpoint.
	for i := range 4 {
		payload := qv2MakeRealisticPayload('S', uint64(i+1), 1)
		atMS := nowMS + 180_000 + int64(i*10)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrCold,
			ItemID:  fmt.Appendf(nil, "seed-cold-%02d", i),
			GroupID: liveGrp,
			AtMS:    atMS,
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = expectedItem{key: enq.ItemIDHash, ptr: ptrCold, atMS: atMS, payload: payload}
	}

	// this item is leased when the checkpoint is written.  it is then requeued
	// to cold storage and cancelled, so replay meets its own durable cancel.
	// the sibling keeps the queue alive and shows a wrong ColdCount.
	_, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrCancel,
		ItemID:  []byte("requeue-then-cancel"),
		GroupID: liveGrp,
		AtMS:    nowMS - 10,
		Payload: qv2MakeRealisticPayload('Z', 1234, 1),
	})
	require.NoError(t, err)
	siblingPayload := qv2MakeRealisticPayload('Y', 1235, 1)
	sibling, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrCancel,
		ItemID:  []byte("requeue-then-cancel-sibling"),
		GroupID: liveGrp,
		AtMS:    nowMS + 240_000,
		Payload: siblingPayload,
	})
	require.NoError(t, err)
	expectedLive[sibling.ItemIDHash] = expectedItem{
		key:     sibling.ItemIDHash,
		ptr:     ptrCancel,
		atMS:    nowMS + 240_000,
		payload: siblingPayload,
	}
	retryClaim, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrCancel,
		MaxItems:    1,
		LeaseTTLMS:  600_000,
		Provisional: true,
		ClientID:    "crash-w-retry",
	})
	require.NoError(t, err)
	require.Len(t, retryClaim.Items, 1)
	retried := retryClaim.Items[0]
	require.Equal(t, stqueue.HashItemID([]byte("requeue-then-cancel")), retried.ItemIDHash)
	_, err = cc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   retried.ItemIDHash,
		LeaseToken:   retried.LeaseToken,
		LogicalToken: retried.LogicalToken,
		LeaseTTLMS:   600_000,
		ClientID:     "crash-w-retry",
	})
	require.NoError(t, err)

	priID := cc.coord.Table().Shards[sid].Primary
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, cc.nodes[priID].QueueGroup(sid).CommittedLSN())
	ckptLSNBefore := make(map[string]uint64, len(cc.nodeOrder))
	for _, nid := range cc.nodeOrder {
		qg := cc.nodes[nid].QueueGroup(sid)
		_, err := qg.Checkpoint(ctx)
		require.NoError(t, err)
		require.NoError(t, qg.ReclaimWALContext(ctx))
		ckptLSNBefore[nid] = qg.LastCheckpointLSN()
	}

	// Wave 1: hot + direct-to-cold enqueues (1.5 KiB payloads), confirm leases,
	// requeues with backoff AtMS changes (both hot and cold), cancels (item,
	// group, bulk), and acks.
	for i := range 10 {
		payload := qv2MakeRealisticPayload('H', uint64(i+1), 1)
		atMS := nowMS + int64(i)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrHot,
			ItemID:  fmt.Appendf(nil, "wave1-hot-%02d", i),
			GroupID: liveGrp,
			AtMS:    atMS,
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = expectedItem{key: enq.ItemIDHash, ptr: ptrHot, atMS: atMS, payload: payload}
	}

	// Direct-to-cold wave-1 items: first 8 are due at +90s (claimed & requeued
	// or acked before crash), next 16 remain direct-to-cold at +240s.
	wave1ColdSoonAt := nowMS + 90_000
	wave1ColdFarAt := nowMS + 240_000
	for i := range 8 {
		payload := qv2MakeRealisticPayload('C', uint64(100+i), 1)
		atMS := wave1ColdSoonAt + int64(i)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrRequeue,
			ItemID:  fmt.Appendf(nil, "wave1-cold-requeue-%02d", i),
			GroupID: liveGrp,
			AtMS:    atMS,
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = expectedItem{key: enq.ItemIDHash, ptr: ptrRequeue, atMS: atMS, payload: payload}
	}
	for i := range 16 {
		payload := qv2MakeRealisticPayload('F', uint64(200+i), 1)
		atMS := wave1ColdFarAt + int64(i*10)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrCold,
			ItemID:  fmt.Appendf(nil, "wave1-cold-far-%02d", i),
			GroupID: liveGrp,
			AtMS:    atMS,
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = expectedItem{key: enq.ItemIDHash, ptr: ptrCold, atMS: atMS, payload: payload}
	}

	// Seed items destined for item cancel, group cancel, and bulk cancel
	// (both hot and direct-to-cold).
	var itemCancelKeys []stqueue.ItemKey
	for i := range 4 {
		atMS := nowMS + int64(i)
		if i >= 2 {
			atMS = wave1ColdFarAt + int64(i)
		}
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrCancel,
			ItemID:  fmt.Appendf(nil, "cancel-item-%02d", i),
			GroupID: liveGrp,
			AtMS:    atMS,
			Payload: qv2MakeRealisticPayload('X', uint64(300+i), 1),
		})
		require.NoError(t, err)
		itemCancelKeys = append(itemCancelKeys, enq.ItemIDHash)
		canceledKeys[enq.ItemIDHash] = struct{}{}
	}
	for i := range 14 {
		atMS := nowMS + int64(i)
		if i >= 4 {
			atMS = wave1ColdFarAt + 500 + int64(i)
		}
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrCancel,
			ItemID:  fmt.Appendf(nil, "cancel-group-%02d", i),
			GroupID: cancelGrp,
			AtMS:    atMS,
			Payload: qv2MakeRealisticPayload('G', uint64(400+i), 1),
		})
		require.NoError(t, err)
		canceledKeys[enq.ItemIDHash] = struct{}{}
	}
	for i := range 12 {
		atMS := wave1ColdFarAt + 2_000 + int64(i)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrBulk,
			ItemID:  fmt.Appendf(nil, "cancel-bulk-%02d", i),
			GroupID: bulkGrp,
			AtMS:    atMS,
			Payload: qv2MakeRealisticPayload('B', uint64(500+i), 1),
		})
		require.NoError(t, err)
		canceledKeys[enq.ItemIDHash] = struct{}{}
	}

	// Seed 4 items on ptrInProg whose confirmed leases remain active across the crashes.
	for i := range 4 {
		payload := qv2MakeRealisticPayload('L', uint64(600+i), 1)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrInProg,
			ItemID:  fmt.Appendf(nil, "inprog-item-%02d", i),
			GroupID: liveGrp,
			AtMS:    nowMS + int64(i),
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = expectedItem{key: enq.ItemIDHash, ptr: ptrInProg, atMS: nowMS + int64(i), payload: payload}
	}

	// Claim & ConfirmLease 4 items on ptrHot: ack 2, requeue 1 to hot backoff,
	// requeue 1 to far-future cold backoff with replaced 1.5 KiB payload.
	cbHot, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrHot,
		MaxItems:    4,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "crash-w-hot",
	})
	require.NoError(t, err)
	require.Len(t, cbHot.Items, 4)
	for idx, it := range cbHot.Items {
		_, err := cc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   30_000,
			ClientID:     "crash-w-hot",
		})
		require.NoError(t, err)
		switch idx {
		case 0, 1:
			require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash:   it.ItemIDHash,
				LeaseToken:   it.LeaseToken,
				LogicalToken: it.LogicalToken,
				ClientID:     "crash-w-hot",
			}))
			delete(expectedLive, it.ItemIDHash)
		case 2:
			newAt := clk.NowMS() + 15_000
			newPayload := qv2MakeRealisticPayload('R', uint64(700+idx), 2)
			require.NoError(t, cc.client.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash:     it.ItemIDHash,
				LeaseToken:     it.LeaseToken,
				LogicalToken:   it.LogicalToken,
				NewAtMS:        newAt,
				Payload:        newPayload,
				ReplacePayload: true,
				ClientID:       "crash-w-hot",
			}))
			expectedLive[it.ItemIDHash] = expectedItem{key: it.ItemIDHash, ptr: ptrHot, atMS: newAt, payload: newPayload}
		case 3:
			// Hot -> direct-to-cold backoff requeue.
			newAt := clk.NowMS() + 300_000
			newPayload := qv2MakeRealisticPayload('R', uint64(700+idx), 3)
			require.NoError(t, cc.client.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash:     it.ItemIDHash,
				LeaseToken:     it.LeaseToken,
				LogicalToken:   it.LogicalToken,
				NewAtMS:        newAt,
				Payload:        newPayload,
				ReplacePayload: true,
				ClientID:       "crash-w-hot",
			}))
			expectedLive[it.ItemIDHash] = expectedItem{key: it.ItemIDHash, ptr: ptrHot, atMS: newAt, payload: newPayload}
		}
	}

	// Claim & confirm leases on ptrInProg (kept held across crashes, TTL = 60s
	// relative to current clock after we advance wall clock below).
	// Advance clock by 95s so wave1ColdSoonAt (+90s) becomes due for cold claim+requeue.
	clk.AdvanceWall(95 * time.Second)
	cbColdSoon, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrRequeue,
		MaxItems:    8,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "crash-w-cold",
	})
	require.NoError(t, err)
	require.Len(t, cbColdSoon.Items, 8)
	for idx, it := range cbColdSoon.Items {
		_, err := cc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   30_000,
			ClientID:     "crash-w-cold",
		})
		require.NoError(t, err)
		switch {
		case idx < 2:
			require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash:   it.ItemIDHash,
				LeaseToken:   it.LeaseToken,
				LogicalToken: it.LogicalToken,
				ClientID:     "crash-w-cold",
			}))
			delete(expectedLive, it.ItemIDHash)
		case idx < 6:
			// Cold -> cold backoff requeue with updated AtMS and 1.5 KiB payload.
			newAt := clk.NowMS() + 250_000 + int64(idx*25)
			newPayload := qv2MakeRealisticPayload('K', uint64(800+idx), 2)
			require.NoError(t, cc.client.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash:     it.ItemIDHash,
				LeaseToken:     it.LeaseToken,
				LogicalToken:   it.LogicalToken,
				NewAtMS:        newAt,
				Payload:        newPayload,
				ReplacePayload: true,
				ClientID:       "crash-w-cold",
			}))
			expectedLive[it.ItemIDHash] = expectedItem{key: it.ItemIDHash, ptr: ptrRequeue, atMS: newAt, payload: newPayload}
		default:
			// Cold -> hot nearer backoff requeue with updated payload.
			newAt := clk.NowMS() + 10_000 + int64(idx)
			newPayload := qv2MakeRealisticPayload('M', uint64(800+idx), 2)
			require.NoError(t, cc.client.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash:     it.ItemIDHash,
				LeaseToken:     it.LeaseToken,
				LogicalToken:   it.LogicalToken,
				NewAtMS:        newAt,
				Payload:        newPayload,
				ReplacePayload: true,
				ClientID:       "crash-w-cold",
			}))
			expectedLive[it.ItemIDHash] = expectedItem{key: it.ItemIDHash, ptr: ptrRequeue, atMS: newAt, payload: newPayload}
		}
	}

	// Claim & confirm ptrInProg leases with a long TTL so they stay inProg across crashes.
	cbInProg, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrInProg,
		MaxItems:    4,
		LeaseTTLMS:  120_000,
		Provisional: true,
		ClientID:    "crash-w-inprog",
	})
	require.NoError(t, err)
	require.Len(t, cbInProg.Items, 4)
	for _, it := range cbInProg.Items {
		_, err := cc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   120_000,
			ClientID:     "crash-w-inprog",
		})
		require.NoError(t, err)
		activeInProgKeys = append(activeInProgKeys, it.ItemIDHash)
	}

	require.NoError(t, cc.client.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash:   retried.ItemIDHash,
		LeaseToken:   retried.LeaseToken,
		LogicalToken: retried.LogicalToken,
		NewAtMS:      clk.NowMS() + 300_000,
		ClientID:     "crash-w-retry",
	}))
	itemCancelKeys = append(itemCancelKeys, retried.ItemIDHash)
	canceledKeys[retried.ItemIDHash] = struct{}{}

	// Issue item cancel, group cancel, and bulk cancel.
	for _, k := range itemCancelKeys {
		require.NoError(t, cc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{
			Pointer:    ptrCancel,
			ItemIDHash: k,
			GroupID:    liveGrp,
		}))
	}
	require.NoError(t, cc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
		GroupScope: groupScope,
		GroupID:    cancelGrp,
	}))
	require.NoError(t, cc.client.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
		GroupScope: groupScope,
		StartMS:    nowMS + 4_000,
		EndMS:      nowMS + 6_000,
	}))

	// Wait for all 3 replicas to apply Wave 1, then run FlushIndex + RunColdGC
	// on all 3 replicas BEFORE Checkpoint() advances (creating the Pebble-ahead-of-checkpoint state).
	priID = cc.coord.Table().Shards[sid].Primary
	wave1LSN := cc.nodes[priID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, wave1LSN)

	for _, nid := range cc.nodeOrder {
		qg := cc.nodes[nid].QueueGroup(sid)
		p := qg.partition(partID)
		require.NotNil(t, p)
		require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))
		_, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)
		require.NoError(t, p.coldStore.FlushIndex(ctx))
		_, err = qg.SealIdleOlderThan(0)
		require.NoError(t, err)
		_, err = qg.RunColdGC(ctx, 0)
		require.NoError(t, err)
		require.NoError(t, p.coldStore.FlushIndex(ctx))

		// Confirm Checkpoint has NOT advanced past the initial baseline.
		require.LessOrEqual(t, qg.LastCheckpointLSN(), ckptLSNBefore[nid],
			"node %s Checkpoint LSN must stay behind Pebble FlushIndex/RunColdGC", nid)
		require.Greater(t, qg.AppliedLSN(), qg.LastCheckpointLSN(),
			"node %s AppliedLSN must be strictly ahead of Checkpoint LSN", nid)
	}

	// Wave 2: append additional committed mutations (hot + direct-to-cold + cancel)
	// WITHOUT calling FlushIndex or Checkpoint so Pebble memtables also hold
	// un-flushed state that CrashClone drops on crash.
	for i := range 6 {
		payload := qv2MakeRealisticPayload('W', uint64(900+i), 1)
		atMS := clk.NowMS() + 260_000 + int64(i*15)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrCold,
			ItemID:  fmt.Appendf(nil, "wave2-unflushed-cold-%02d", i),
			GroupID: liveGrp,
			AtMS:    atMS,
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = expectedItem{key: enq.ItemIDHash, ptr: ptrCold, atMS: atMS, payload: payload}
	}
	unflushedCancelEnq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrCancel,
		ItemID:  []byte("wave2-unflushed-cancel"),
		GroupID: liveGrp,
		AtMS:    clk.NowMS() + 260_500,
		Payload: qv2MakeRealisticPayload('U', 999, 1),
	})
	require.NoError(t, err)
	canceledKeys[unflushedCancelEnq.ItemIDHash] = struct{}{}
	require.NoError(t, cc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{
		Pointer:    ptrCancel,
		ItemIDHash: unflushedCancelEnq.ItemIDHash,
		GroupID:    liveGrp,
	}))

	// Ensure Wave 2 WAL records are replicated to all 3 replicas before crashing.
	wave2LSN := cc.nodes[priID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, wave2LSN)

	// Crash phase 1: abruptly crash & reopen one follower (no pre-crash flush).
	var firstFollower string
	for _, nid := range cc.nodeOrder {
		if nid != priID {
			firstFollower = nid
			break
		}
	}
	require.NotEmpty(t, firstFollower)
	cc.crashNode(firstFollower)
	cc.reopenNode(firstFollower)
	cc.waitAllOpenAndSynced(12 * time.Second)
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, wave2LSN)
	qv2AssertRF3LogicalParity(t, ctx, "after-follower-crash", cc.nodes, cc.nodeOrder, sid, partID, priID, allPtrs, activeInProgKeys, true)

	// Crash phase 2: abruptly crash the primary, elect a surviving follower,
	// reopen the old primary as follower.
	oldPrimary := priID
	cc.crashNode(oldPrimary)
	var nextPrimary string
	for _, nid := range cc.nodeOrder {
		if nid != oldPrimary {
			nextPrimary = nid
			break
		}
	}
	srBefore := cc.coord.Table().Shards[sid]
	_, err = cc.coord.Propose(ctx, Command{
		Type:          CmdElectPrimary,
		ShardID:       sid,
		ExpectedEpoch: srBefore.Epoch,
		ExpectedTerm:  srBefore.Term,
		NodeID:        nextPrimary,
		Force:         true,
	})
	require.NoError(t, err)
	queueTCPWaitUntil(t, 10*time.Second, "new primary open after primary crash", func() bool {
		tNow := cc.coord.Table()
		sr := tNow.Shards[sid]
		if sr.Primary != nextPrimary || sr.MinCommittedTerm < sr.Term {
			return false
		}
		rep := cc.nodes[nextPrimary].Replica(sid)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
	})
	cc.reopenNode(oldPrimary)
	cc.waitAllOpenAndSynced(12 * time.Second)
	priID = cc.coord.Table().Shards[sid].Primary
	postFailLSN := cc.nodes[priID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, postFailLSN)
	qv2AssertRF3LogicalParity(t, ctx, "after-primary-crash", cc.nodes, cc.nodeOrder, sid, partID, priID, allPtrs, activeInProgKeys, true)

	// Crash phase 3: abruptly crash ALL 3 replicas simultaneously (no pre-crash flush)
	// and reopen all 3 from crashed Pebble + OS WAL + coldlog.
	for _, nid := range cc.nodeOrder {
		cc.crashNode(nid)
	}
	for _, nid := range cc.nodeOrder {
		cc.reopenNode(nid)
	}
	srAll := cc.coord.Table().Shards[sid]
	_, err = cc.coord.Propose(ctx, Command{
		Type:          CmdElectPrimary,
		ShardID:       sid,
		ExpectedEpoch: srAll.Epoch,
		ExpectedTerm:  srAll.Term,
		NodeID:        cc.nodeOrder[0],
		Force:         true,
	})
	require.NoError(t, err)
	cc.waitAllOpenAndSynced(15 * time.Second)
	priID = cc.coord.Table().Shards[sid].Primary
	allCrashLSN := cc.nodes[priID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, allCrashLSN)
	qv2AssertRF3LogicalParity(t, ctx, "after-all-3-crash", cc.nodes, cc.nodeOrder, sid, partID, priID, allPtrs, activeInProgKeys, true)

	// Verify backoff AtMS enforcement before advancing clock: far-future cold
	// items (due at +180s/+240s/+250s/+260s/+300s relative to earlier clocks)
	// must NOT be delivered early.
	_, err = cc.client.RefreshTable(ctx)
	require.NoError(t, err)
	earlyCold, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrCold,
		MaxItems:    32,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "early-check",
	})
	require.NoError(t, err)
	require.Empty(t, earlyCold.Items, "far-future cold items must not be delivered before their AtMS")

	// Ack the 4 surviving inProg leases via real client using their original tokens.
	for _, it := range cbInProg.Items {
		require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			ClientID:     "crash-w-inprog",
		}))
		delete(expectedLive, it.ItemIDHash)
	}

	// Verify hot and cold requeued items are delivered ONLY once the wall clock
	// reaches their updated backoff AtMS, with exact 1.5 KiB payloads, and zero
	// canceled items are ever delivered.
	delivered := make(map[stqueue.ItemKey]expectedItem, len(expectedLive))

	// Step A: advance by 20s to deliver hot items and the nearer hot-backoff requeues,
	// while far-future cold backoff items remain undelivered.
	clk.AdvanceWall(20 * time.Second)
	drainDue := func(label string, maxWall time.Duration) {
		t.Helper()
		curNow := clk.NowMS()
		deadline := time.Now().Add(maxWall)
		for time.Now().Before(deadline) {
			progressed := false
			for _, ptr := range allPtrs {
				cb, cerr := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:     ptr,
					MaxItems:    32,
					LeaseTTLMS:  15_000,
					Provisional: true,
					ClientID:    "crash-drain-" + label,
				})
				require.NoError(t, cerr)
				for _, it := range cb.Items {
					progressed = true
					_, wasCanceled := canceledKeys[it.ItemIDHash]
					require.False(t, wasCanceled, "%s: canceled item %x resurrected after crash", label, it.ItemIDHash)

					want, ok := expectedLive[it.ItemIDHash]
					require.True(t, ok, "%s: unexpected item %x delivered", label, it.ItemIDHash)
					require.LessOrEqual(t, want.atMS, curNow+5_000,
						"%s: item %x delivered early before backoff AtMS (atMS=%d now=%d)", label, it.ItemIDHash, want.atMS, curNow)
					require.Equal(t, want.atMS, it.AtMS, "%s: item %x AtMS mismatch", label, it.ItemIDHash)
					require.Equal(t, want.payload, it.Payload, "%s: item %x 1.5 KiB payload mismatch", label, it.ItemIDHash)

					_, confErr := cc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
						ItemIDHash:   it.ItemIDHash,
						LeaseToken:   it.LeaseToken,
						LogicalToken: it.LogicalToken,
						LeaseTTLMS:   15_000,
						ClientID:     "crash-drain-" + label,
					})
					require.NoError(t, confErr)
					require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
						ItemIDHash:   it.ItemIDHash,
						LeaseToken:   it.LeaseToken,
						LogicalToken: it.LogicalToken,
						ClientID:     "crash-drain-" + label,
					}))
					delivered[it.ItemIDHash] = want
				}
			}
			if !progressed {
				break
			}
		}
	}

	drainDue("hot-and-near-requeue", 10*time.Second)

	// Confirm far-future cold items have not been delivered yet.
	for k, want := range expectedLive {
		if want.atMS > clk.NowMS()+10_000 {
			_, already := delivered[k]
			require.False(t, already, "far-future cold item %x must not deliver early", k)
		}
	}

	// Step B: advance past all remaining cold backoff deadlines (+350s) and drain 100%.
	clk.AdvanceWall(350 * time.Second)
	for _, nid := range cc.nodeOrder {
		if nd := cc.nodes[nid]; nd != nil {
			if ms := nd.mountedShardFast(sid); ms != nil {
				nd.runQueueGroupLeaderTick(ctx, ms)
			}
		}
	}
	drainDue("all-cold-and-backoff", 20*time.Second)

	require.Len(t, delivered, len(expectedLive), "every committed live hot and cold item must be delivered exactly once")
	for k := range expectedLive {
		_, ok := delivered[k]
		require.True(t, ok, "missing committed item %x after crash recovery", k)
	}

	// Final check: zero ColdSegmentMissing and exact empty parity across all 3 replicas.
	priID = cc.coord.Table().Shards[sid].Primary
	finalLSN := cc.nodes[priID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, finalLSN)
	// Run two maintenance GC + checkpoint passes on all 3 replicas after final
	// drain so sealed dead segments recycle and lazy cancel counters reconcile
	// to exact 0 across primary and both followers.
	for range 2 {
		for _, nid := range cc.nodeOrder {
			qg := cc.nodes[nid].QueueGroup(sid)
			_, err := qg.Checkpoint(ctx)
			require.NoError(t, err)
			_, err = qg.SealIdleOlderThan(0)
			require.NoError(t, err)
			_, err = qg.RunColdGC(ctx, 0)
			require.NoError(t, err)
			_, err = qg.Checkpoint(ctx)
			require.NoError(t, err)
		}
	}
	qv2AssertRF3LogicalParity(t, ctx, "post-final-drain", cc.nodes, cc.nodeOrder, sid, partID, priID, allPtrs, nil, false)
	for _, nid := range cc.nodeOrder {
		vm := cc.nodes[nid].QueueGroup(sid).V2MetricsSnapshot()
		require.Zero(t, vm.ColdSegmentMissingTotal, "node %s ColdSegmentMissingTotal must be 0", nid)
	}
}

// TestQueueV2ClusterPostDrainResourceReturn runs sustained hot and direct-to-cold
// churn (1.5 KiB payloads, payload-replacing requeues, item/group/bulk cancels,
// acks) on an RF3 Queue v2 cluster, verifies obsolete groupCancels and
// bulkCancels prune to 0 even with an unrelated long-lived cold item present,
// then drains to 100% empty and asserts coldlog disk bytes, sealed segments,
// live/garbage bytes, in-memory trackers, and WALReclaimFloor return to 0 across
// all 3 replicas under normal production maintenance ticks.
func TestQueueV2ClusterPostDrainResourceReturn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueDirectColdLeadMS = 60_000
			cfg.QueueColdLogSegmentBytes = 32 << 10
			cfg.QueueColdLogSealIdleAge = 15 * time.Millisecond
			cfg.QueueLeaderInterval = 25 * time.Millisecond
			cfg.QueueMaintInterval = time.Hour
		},
	})

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	partID := tbl.PartitionsForGroup(sid)[0].PartitionID
	priID := tbl.Shards[sid].Primary

	groupScope := findQueueGroupForShard(t, tbl, sid, 0xD4A1)
	nowMS := clk.NowMS()

	ptrHot := makeQueuePointerForGroup(groupScope, 1, 1)
	ptrColdLive := makeQueuePointerForGroup(groupScope, 2, 2)
	ptrColdCancelGrp := makeQueuePointerForGroup(groupScope, 3, 3)
	ptrColdBulkCancel := makeQueuePointerForGroup(groupScope, 4, 4)
	ptrLongLived := makeQueuePointerForGroup(groupScope, 9, 9)

	liveGrp := makeQueueV2Scope16(0xD501, 1)
	cancelGrpA := makeQueueV2Scope16(0xD502, 1)
	cancelGrpB := makeQueueV2Scope16(0xD502, 2)
	bulkGrp := makeQueueV2Scope16(0xD503, 1)
	longLivedGrp := makeQueueV2Scope16(0xD509, 1)

	// 1. Sustained churn: 30 hot items + 60 direct-to-cold sleeps (1.5 KiB payloads).
	hotReqs := make([]stqueue.EnqueueReq, 30)
	for i := range hotReqs {
		hotReqs[i] = stqueue.EnqueueReq{
			Pointer: ptrHot,
			ItemID:  fmt.Appendf(nil, "churn-hot-%03d", i),
			GroupID: liveGrp,
			AtMS:    nowMS + int64(i),
			Payload: qv2MakeRealisticPayload('H', uint64(i), 1),
		}
	}
	resHot, err := tc.client.QueueEnqueueBatch(ctx, hotReqs)
	require.NoError(t, err)
	for i, r := range resHot {
		require.NoError(t, r.Err, "hot enqueue %d", i)
	}

	coldAtMS := nowMS + 120_000
	coldReqs := make([]stqueue.EnqueueReq, 0, 60)
	for i := range 20 {
		coldReqs = append(coldReqs, stqueue.EnqueueReq{
			Pointer: ptrColdLive,
			ItemID:  fmt.Appendf(nil, "churn-cold-live-%03d", i),
			GroupID: liveGrp,
			AtMS:    coldAtMS + int64(i),
			Payload: qv2MakeRealisticPayload('C', uint64(i), 1),
		})
	}
	for i := range 20 {
		grp := cancelGrpA
		if i >= 10 {
			grp = cancelGrpB
		}
		coldReqs = append(coldReqs, stqueue.EnqueueReq{
			Pointer: ptrColdCancelGrp,
			ItemID:  fmt.Appendf(nil, "churn-cold-grpcancel-%03d", i),
			GroupID: grp,
			AtMS:    coldAtMS + 100 + int64(i),
			Payload: qv2MakeRealisticPayload('G', uint64(i), 1),
		})
	}
	for i := range 20 {
		coldReqs = append(coldReqs, stqueue.EnqueueReq{
			Pointer: ptrColdBulkCancel,
			ItemID:  fmt.Appendf(nil, "churn-cold-bulkcancel-%03d", i),
			GroupID: bulkGrp,
			AtMS:    coldAtMS + 200 + int64(i),
			Payload: qv2MakeRealisticPayload('B', uint64(i), 1),
		})
	}
	resCold, err := tc.client.QueueEnqueueBatch(ctx, coldReqs)
	require.NoError(t, err)
	for i, r := range resCold {
		require.NoError(t, r.Err, "cold enqueue %d", i)
	}

	// Materialize sealed segments on all 3 replicas before issuing cancels.
	qv2WaitAllReplicasApplied(t, tc.nodes, tc.nodeOrder, sid, tc.nodes[priID].QueueGroup(sid).CommittedLSN())
	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(sid)
		p := qg.partition(partID)
		require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))
		_, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)
		_, err = qg.SealIdleOlderThan(0)
		require.NoError(t, err)
		vm := qg.V2MetricsSnapshot()
		require.Greater(t, vm.ColdLogDiskBytes, uint64(0), "replica %s must materialize coldlog bytes", nid)
		require.Equal(t, 10, qv2CountColdGroupRows(t, p, cancelGrpA), "replica %s must materialize 0x78 rows for cancelGrpA before cancel", nid)
		require.Equal(t, 10, qv2CountColdGroupRows(t, p, cancelGrpB), "replica %s must materialize 0x78 rows for cancelGrpB before cancel", nid)
	}

	// 2. Issue group cancels + pointer/bulk cancel.
	// With A11/C7 exact 0x78 group index and Single-Cut Step 2a eager sweep,
	// CancelGroup sweeps the canceled groups' cold rows immediately on checkpoint
	// and persists 0 legacy 0x7C|0x02 groupCancels tombstones, while
	// QueueCancelPointer persists a 0x7C|0x03 bulkCancels tombstone until prune.
	require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupScope: groupScope, GroupID: cancelGrpA}))
	require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupScope: groupScope, GroupID: cancelGrpB}))
	require.NoError(t, tc.client.QueueCancelPointer(ctx, ptrColdBulkCancel))
	// Also cancel 4 individual cold items on ptrColdLive.
	for i := range 4 {
		require.NoError(t, tc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{
			Pointer:    ptrColdLive,
			ItemIDHash: resCold[i].Resp.ItemIDHash,
			GroupID:    liveGrp,
		}))
	}

	qv2WaitAllReplicasApplied(t, tc.nodes, tc.nodeOrder, sid, tc.nodes[priID].QueueGroup(sid).CommittedLSN())
	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(sid)
		_, err := qg.Checkpoint(ctx)
		require.NoError(t, err)
		p := qg.partition(partID)
		gcCnt, bcCnt := qv2CountColdCancelTombstones(t, p)
		require.Equal(t, 0, gcCnt, "replica %s A11/C7 eager 0x78 sweep must produce 0 groupCancels tombstones on checkpoint", nid)
		require.Equal(t, 0, qv2CountColdGroupRows(t, p, cancelGrpA), "replica %s eager 0x78 sweep must remove cancelGrpA cold items on checkpoint", nid)
		require.Equal(t, 0, qv2CountColdGroupRows(t, p, cancelGrpB), "replica %s eager 0x78 sweep must remove cancelGrpB cold items on checkpoint", nid)
		require.GreaterOrEqual(t, bcCnt, 1, "replica %s must persist bulkCancels before prune", nid)
	}

	// 3. Enqueue one unrelated long-lived far-future cold item on a new segment
	// (higher EnqueueSeq than all cancel tombstones).
	longLivedAtMS := nowMS + 600_000
	longLivedPayload := qv2MakeRealisticPayload('Z', 9999, 1)
	longLivedEnq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrLongLived,
		ItemID:  []byte("unrelated-long-lived-cold-item"),
		GroupID: longLivedGrp,
		AtMS:    longLivedAtMS,
		Payload: longLivedPayload,
	})
	require.NoError(t, err)

	// 4. Requeue 10 hot items replacing their 1.5 KiB payloads (half hot, half
	// pushed far-future cold), then ack the remaining hot items in steady batches
	// and verify WALReclaimFloor advances cleanly under steady acks.
	cbReq, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrHot,
		MaxItems:    10,
		LeaseTTLMS:  15_000,
		Provisional: true,
		ClientID:    "churn-requeue",
	})
	require.NoError(t, err)
	require.Len(t, cbReq.Items, 10)
	for i, it := range cbReq.Items {
		_, err := tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   15_000,
			ClientID:     "churn-requeue",
		})
		require.NoError(t, err)
		newAt := nowMS + int64(i)
		if i%2 == 1 {
			newAt = coldAtMS + 300 + int64(i)
		}
		require.NoError(t, tc.client.QueueRequeue(ctx, stqueue.RequeueReq{
			ItemIDHash:     it.ItemIDHash,
			LeaseToken:     it.LeaseToken,
			LogicalToken:   it.LogicalToken,
			NewAtMS:        newAt,
			Payload:        qv2MakeRealisticPayload('R', uint64(i), 2),
			ReplacePayload: true,
			ClientID:       "churn-requeue",
		}))
	}

	// Drain all hot + churn cold items (leaving ONLY longLivedEnq alive).
	clk.AdvanceWall(150 * time.Second)
	for _, nid := range tc.nodeOrder {
		if ms := tc.nodes[nid].mountedShardFast(sid); ms != nil {
			tc.nodes[nid].runQueueGroupLeaderTick(ctx, ms)
		}
	}

	churnDrained := 0
	for _, ptr := range []stqueue.PointerKey{ptrHot, ptrColdLive, ptrColdCancelGrp, ptrColdBulkCancel} {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			cb, cerr := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    16,
				LeaseTTLMS:  15_000,
				Provisional: true,
				ClientID:    "churn-drain",
			})
			require.NoError(t, cerr)
			if len(cb.Items) == 0 {
				break
			}
			confReqs := make([]stqueue.ConfirmLeaseReq, len(cb.Items))
			ackReqs := make([]stqueue.AckLeaseReq, len(cb.Items))
			for i, it := range cb.Items {
				require.Equal(t, 1536, len(it.Payload))
				confReqs[i] = stqueue.ConfirmLeaseReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					LeaseTTLMS:   15_000,
					ClientID:     "churn-drain",
				}
				ackReqs[i] = stqueue.AckLeaseReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					ClientID:     "churn-drain",
				}
			}
			cRes, cerr := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confReqs})
			require.NoError(t, cerr)
			for _, r := range cRes.Results {
				require.NoError(t, r.Err)
			}
			aRes, aerr := tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackReqs})
			require.NoError(t, aerr)
			for _, r := range aRes.Results {
				require.NoError(t, r.Err)
			}
			churnDrained += len(cb.Items)
		}
	}
	// 30 hot + (20 - 4) live cold = 46 items drained; 40 canceled items never delivered.
	require.Equal(t, 46, churnDrained, "must drain all 46 non-canceled churn items")

	// Steady-ack WAL reclaim check while the unrelated long-lived cold item still exists.
	qv2WaitAllReplicasApplied(t, tc.nodes, tc.nodeOrder, sid, tc.nodes[priID].QueueGroup(sid).CommittedLSN())
	runMaintAll := func(rounds int) {
		for r := range rounds {
			if r > 0 {
				time.Sleep(25 * time.Millisecond)
			}
			for _, nid := range tc.nodeOrder {
				nd := tc.nodes[nid]
				ms := nd.mountedShardFast(sid)
				require.NotNil(t, ms)
				require.NoError(t, nd.reclaimShardWAL(ctx, ms.queueGroup))
				nd.queueMaintDirty.MarkDirty(sid)
				nd.runQueueMaintPass(ctx)
			}
		}
	}

	time.Sleep(30 * time.Millisecond)
	runMaintAll(5)

	// Assert obsolete groupCancels and bulkCancels pruned to 0 on ALL 3 replicas
	// EVEN WHILE the unrelated long-lived cold item is still alive in cold storage!
	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(sid)
		p := qg.partition(partID)
		gcCnt, bcCnt := qv2CountColdCancelTombstones(t, p)
		require.Equal(t, 0, gcCnt, "replica %s obsolete groupCancels must prune to 0 despite unrelated long-lived cold item", nid)
		require.Equal(t, 0, bcCnt, "replica %s obsolete bulkCancels must prune to 0 despite unrelated long-lived cold item", nid)
		require.Equal(t, int64(1), p.qv2.Stats().ColdItems, "replica %s unrelated long-lived cold item must remain alive", nid)
		// WALReclaimFloor must be unpinned (0) after checkpoint + reclaim under steady acks.
		require.Equal(t, uint64(0), qg.WALReclaimFloor(), "replica %s WALReclaimFloor must advance cleanly under steady acks", nid)
	}

	// 5. Advance wall clock past the unrelated long-lived cold item, drain it to 100% empty.
	clk.AdvanceWall(500 * time.Second)
	for _, nid := range tc.nodeOrder {
		if ms := tc.nodes[nid].mountedShardFast(sid); ms != nil {
			tc.nodes[nid].runQueueGroupLeaderTick(ctx, ms)
		}
	}
	cbLong, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrLongLived,
		MaxItems:    4,
		LeaseTTLMS:  15_000,
		Provisional: true,
		ClientID:    "long-lived-drain",
	})
	require.NoError(t, err)
	require.Len(t, cbLong.Items, 1)
	require.Equal(t, longLivedEnq.ItemIDHash, cbLong.Items[0].ItemIDHash)
	require.Equal(t, longLivedPayload, cbLong.Items[0].Payload)
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   cbLong.Items[0].ItemIDHash,
		LeaseToken:   cbLong.Items[0].LeaseToken,
		LogicalToken: cbLong.Items[0].LogicalToken,
		LeaseTTLMS:   15_000,
		ClientID:     "long-lived-drain",
	})
	require.NoError(t, err)
	require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:   cbLong.Items[0].ItemIDHash,
		LeaseToken:   cbLong.Items[0].LeaseToken,
		LogicalToken: cbLong.Items[0].LogicalToken,
		ClientID:     "long-lived-drain",
	}))

	qStats, err := tc.client.QueueStats(ctx)
	require.NoError(t, err)
	require.Zero(t, qStats.BacklogSize)
	require.Zero(t, qStats.InProgCount)

	// 6. Wait for all 3 replicas to apply the final ack, run production maintenance
	// passes (runQueueMaintPass + RunColdGC + reclaimShardWAL), and assert full
	// post-drain resource return to 0 baseline across ALL 3 replicas.
	qv2WaitAllReplicasApplied(t, tc.nodes, tc.nodeOrder, sid, tc.nodes[priID].QueueGroup(sid).CommittedLSN())
	time.Sleep(30 * time.Millisecond)
	runMaintAll(5)

	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(sid)
		p := qg.partition(partID)
		vm := qg.V2MetricsSnapshot()
		require.Equal(t, uint64(0), vm.ColdLogDiskBytes, "replica %s ColdLogDiskBytes must return to 0", nid)
		require.Equal(t, int64(0), vm.ColdLogSealedSegments, "replica %s ColdLogSealedSegments must return to 0", nid)
		require.Equal(t, uint64(0), vm.ColdLogLiveBytes, "replica %s ColdLogLiveBytes must return to 0", nid)
		require.Equal(t, uint64(0), vm.ColdLogGarbageBytes, "replica %s ColdLogGarbageBytes must return to 0", nid)
		require.Equal(t, int64(0), vm.PendingDeltaEntries, "replica %s PendingDeltaEntries must return to 0", nid)
		require.Equal(t, int64(0), vm.ArenaLiveBytes, "replica %s ArenaLiveBytes must return to 0", nid)
		require.Equal(t, 0, qg.QueueIDPointerCacheLen(), "replica %s QueueIDPointerCacheLen must return to 0", nid)
		require.Greater(t, vm.ColdLogRecycledTotal, uint64(0), "replica %s must have recycled dead coldlog segments", nid)

		gcCnt, bcCnt := qv2CountColdCancelTombstones(t, p)
		require.Equal(t, 0, gcCnt, "replica %s groupCancels must be 0 after full drain", nid)
		require.Equal(t, 0, bcCnt, "replica %s bulkCancels must be 0 after full drain", nid)
		require.Equal(t, 0, qv2CountColdGroupRows(t, p, [16]byte{}), "replica %s 0x78 group index rows must be 0 after full drain", nid)

		require.Equal(t, uint64(0), qg.WALReclaimFloor(), "replica %s WALReclaimFloor must be 0 (unpinned) after drain", nid)
		head := max(qg.DurableLSN(), qg.CommittedLSN(), qg.AppliedLSN())
		require.Equal(t, uint64(0), qg.WALReclaimLag(head), "replica %s WALReclaimLag must be 0 after drain", nid)

		if nid != priID {
			require.Zero(t, vm.FollowerColdPayloadReads, "follower %s must have 0 cold payload reads", nid)
			require.Zero(t, vm.FollowerExactIndexProbes, "follower %s must have 0 exact-index probes", nid)
		}
	}
}
