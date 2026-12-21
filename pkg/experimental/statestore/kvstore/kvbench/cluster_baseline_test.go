package kvbench

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// ClusterRunner adapts *cluster.Client to kvbench.Runner so the reusable loop
// lifecycle Workload generator can drive a live multi-node cluster over TCP.
// When retryOverlayFull is enabled, transient kvstore.ErrOverlayFull rejections
// are counted, timed, and retried after a short backoff until the write lands.
type ClusterRunner struct {
	client           *cluster.Client
	retryOverlayFull bool

	overlayFullCount  atomic.Int64
	overlayFullWaitNS atomic.Int64
}

var _ Runner = (*ClusterRunner)(nil)

// NewClusterRunner constructs a ClusterRunner wrapping client.
func NewClusterRunner(client *cluster.Client, retryOverlayFull bool) *ClusterRunner {
	return &ClusterRunner{
		client:           client,
		retryOverlayFull: retryOverlayFull,
	}
}

// OverlayFullCount returns how many write RPCs returned kvstore.ErrOverlayFull.
func (r *ClusterRunner) OverlayFullCount() int64 {
	return r.overlayFullCount.Load()
}

// OverlayFullDuration returns the cumulative time callers spent backing off
// after kvstore.ErrOverlayFull rejections.
func (r *ClusterRunner) OverlayFullDuration() time.Duration {
	return time.Duration(r.overlayFullWaitNS.Load())
}

// ResetOverlayMetrics zeros the ErrOverlayFull counters.
func (r *ClusterRunner) ResetOverlayMetrics() {
	r.overlayFullCount.Store(0)
	r.overlayFullWaitNS.Store(0)
}

func (r *ClusterRunner) waitOverlayBackoff(ctx context.Context) error {
	r.overlayFullCount.Add(1)
	start := time.Now()
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		r.overlayFullWaitNS.Add(time.Since(start).Nanoseconds())
		return ctx.Err()
	case <-timer.C:
		r.overlayFullWaitNS.Add(time.Since(start).Nanoseconds())
		return nil
	}
}

func (r *ClusterRunner) Get(ctx context.Context, k kvstore.Key, dst []byte) (kvstore.Meta, []byte, error) {
	meta, val, err := r.client.KVGet(ctx, k)
	if err != nil {
		return kvstore.Meta{}, dst[:0], err
	}
	return meta, val, nil
}

func (r *ClusterRunner) Set(ctx context.Context, req kvstore.SetReq) (kvstore.Meta, error) {
	for {
		meta, err := r.client.KVSet(ctx, req)
		if !r.retryOverlayFull || !errors.Is(err, kvstore.ErrOverlayFull) {
			return meta, err
		}
		if waitErr := r.waitOverlayBackoff(ctx); waitErr != nil {
			return kvstore.Meta{}, waitErr
		}
	}
}

func (r *ClusterRunner) Delete(ctx context.Context, req kvstore.DeleteReq) error {
	for {
		err := r.client.KVDelete(ctx, req)
		if !r.retryOverlayFull || !errors.Is(err, kvstore.ErrOverlayFull) {
			return err
		}
		if waitErr := r.waitOverlayBackoff(ctx); waitErr != nil {
			return waitErr
		}
	}
}

func (r *ClusterRunner) Extend(ctx context.Context, k kvstore.Key, expiresAtMS int64) error {
	for {
		err := r.client.KVExtend(ctx, k, expiresAtMS)
		if !r.retryOverlayFull || !errors.Is(err, kvstore.ErrOverlayFull) {
			return err
		}
		if waitErr := r.waitOverlayBackoff(ctx); waitErr != nil {
			return waitErr
		}
	}
}

func (r *ClusterRunner) Push(ctx context.Context, req kvstore.PushReq) (bool, error) {
	for {
		added, err := r.client.KVListPush(ctx, req)
		if !r.retryOverlayFull || !errors.Is(err, kvstore.ErrOverlayFull) {
			return added, err
		}
		if waitErr := r.waitOverlayBackoff(ctx); waitErr != nil {
			return false, waitErr
		}
	}
}

func (r *ClusterRunner) Peek(ctx context.Context, k kvstore.Key, limit int, maxSeq uint64) ([]kvstore.Item, error) {
	return r.client.KVListPeek(ctx, k, limit, maxSeq)
}

func (r *ClusterRunner) Stat(ctx context.Context, k kvstore.Key) (kvstore.ListStat, error) {
	return r.client.KVListStat(ctx, k)
}

func (r *ClusterRunner) Remove(ctx context.Context, req kvstore.RemoveReq) error {
	for {
		err := r.client.KVListRemove(ctx, req)
		if !r.retryOverlayFull || !errors.Is(err, kvstore.ErrOverlayFull) {
			return err
		}
		if waitErr := r.waitOverlayBackoff(ctx); waitErr != nil {
			return waitErr
		}
	}
}

func (r *ClusterRunner) Clear(ctx context.Context, k kvstore.Key) error {
	for {
		err := r.client.KVListClear(ctx, k)
		if !r.retryOverlayFull || !errors.Is(err, kvstore.ErrOverlayFull) {
			return err
		}
		if waitErr := r.waitOverlayBackoff(ctx); waitErr != nil {
			return waitErr
		}
	}
}

type benchClusterOpts struct {
	rf                      int
	numRunShards            int
	numIdemShards           int
	numKVShards             int
	kvCacheBytes            int64
	kvMemTableBytes         int
	kvMinBlockCacheBytes    int64
	kvOverlayBytes          int64
	kvCommitPersistInterval time.Duration
	kvSweepInterval         time.Duration
	leaseTTL                time.Duration
	maxDrift                time.Duration
	ackTimeout              time.Duration
	reportInterval          time.Duration
	controlStreams          int
	bulkStreams             int
	startController         bool
}

type benchPebbleCluster struct {
	t    *testing.T
	opts benchClusterOpts
	clk  sys.Clock

	coord      *cluster.MemCoordinator
	ctrl       *cluster.Controller
	nodeOrder  []string
	azs        map[string]string
	dataDirs   map[string]string
	pebbleFS   map[string]*CountingFS
	addrs      map[string]string
	transports map[string]*tcp.Transport
	nodes      map[string]*cluster.Node

	handlerMu sync.RWMutex
	handlers  map[string]cluster.Handler

	clientTr *tcp.Transport
	client   *cluster.Client

	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
	closedMu  sync.Mutex
	stopped   map[string]bool
}

func newBenchPebbleCluster(t *testing.T, opts benchClusterOpts) *benchPebbleCluster {
	t.Helper()

	if opts.rf == 0 {
		opts.rf = 2
	}
	if opts.numRunShards == 0 {
		opts.numRunShards = 1
	}
	if opts.numKVShards == 0 {
		opts.numKVShards = 6
	}
	if opts.kvCacheBytes == 0 {
		opts.kvCacheBytes = 512 << 20
	}
	if opts.kvMemTableBytes == 0 {
		opts.kvMemTableBytes = 20 << 20
	}
	if opts.kvMinBlockCacheBytes == 0 {
		opts.kvMinBlockCacheBytes = 64 << 20
	}
	if opts.kvOverlayBytes == 0 {
		opts.kvOverlayBytes = 64 << 20
	}
	if opts.kvCommitPersistInterval == 0 {
		opts.kvCommitPersistInterval = cluster.DefaultKVCommitPersistInterval
	}
	if opts.kvSweepInterval == 0 {
		opts.kvSweepInterval = 10 * time.Minute
	}
	if opts.reportInterval == 0 {
		opts.reportInterval = 80 * time.Millisecond
	}
	if opts.leaseTTL == 0 {
		opts.leaseTTL = 10 * time.Second
	}
	if opts.ackTimeout == 0 {
		opts.ackTimeout = 5 * time.Second
	}
	if opts.controlStreams == 0 {
		opts.controlStreams = 4
	}
	if opts.bulkStreams == 0 {
		opts.bulkStreams = 4
	}

	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "bench-coord",
		LeaderAddr: "bench-coord",
		LeaseTTL:   opts.leaseTTL,
		MaxDrift:   opts.maxDrift,
	})

	nodeOrder := []string{"n1", "n2", "n3"}
	defaultAZs := []string{"az-a", "az-b", "az-c"}
	azs := make(map[string]string, len(nodeOrder))
	dataDirs := make(map[string]string, len(nodeOrder))
	pebbleFS := make(map[string]*CountingFS, len(nodeOrder))
	addrs := make(map[string]string, len(nodeOrder))
	transports := make(map[string]*tcp.Transport, len(nodeOrder))
	nodes := make(map[string]*cluster.Node, len(nodeOrder))
	handlers := make(map[string]cluster.Handler, len(nodeOrder))

	ctx, cancel := context.WithCancel(context.Background())
	bc := &benchPebbleCluster{
		t:          t,
		opts:       opts,
		clk:        clk,
		coord:      coord,
		nodeOrder:  nodeOrder,
		azs:        azs,
		dataDirs:   dataDirs,
		pebbleFS:   pebbleFS,
		addrs:      addrs,
		transports: transports,
		nodes:      nodes,
		handlers:   handlers,
		ctx:        ctx,
		cancel:     cancel,
		stopped:    make(map[string]bool),
	}

	for i, id := range nodeOrder {
		azs[id] = defaultAZs[i]
		dataDirs[id] = t.TempDir()
		pebbleFS[id] = NewCountingFS(vfs.Default)

		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: opts.controlStreams,
			BulkStreamsPerNode:    opts.bulkStreams,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(callCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			bc.handlerMu.RLock()
			h := bc.handlers[nodeID]
			bc.handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(callCtx, msgID, payload)
		})
		if err != nil {
			cancel()
			t.Fatalf("tcp listen %s: %v", id, err)
		}
		transports[id] = tr
		addrs[id] = addr
	}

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

	initCmd := cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         initNodes,
		RF:            opts.rf,
		NumRunShards:  opts.numRunShards,
		NumIdemShards: opts.numIdemShards,
		NumKVShards:   opts.numKVShards,
	}
	if opts.leaseTTL > 0 {
		initCmd.LeaseTTLMS = opts.leaseTTL.Milliseconds()
	}
	if opts.maxDrift > 0 {
		initCmd.MaxDriftMS = opts.maxDrift.Milliseconds()
	}
	if _, err := coord.Propose(ctx, initCmd); err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	for _, id := range nodeOrder {
		n, err := bc.openNode(id, id+"-boot-1", opts.kvCacheBytes)
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = n
		bc.handlerMu.Lock()
		bc.handlers[id] = n.HandleRPC
		bc.handlerMu.Unlock()
	}

	for _, id := range nodeOrder {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	bc.waitAllOpen(15 * time.Second)
	for _, id := range nodeOrder {
		if _, err := nodes[id].SendReport(ctx); err != nil {
			cancel()
			t.Fatalf("initial SendReport %s: %v", id, err)
		}
	}

	if opts.startController {
		deadAfter := 500 * time.Millisecond
		if opts.leaseTTL > 0 && opts.leaseTTL < deadAfter {
			deadAfter = opts.leaseTTL
		}
		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock:         clk,
			LeaseTTL:      opts.leaseTTL,
			MaxDrift:      opts.maxDrift,
			NodeDeadAfter: deadAfter,
			StepInterval:  40 * time.Millisecond,
		})
		ctrl.Start(ctx)
		bc.ctrl = ctrl
	}

	seeds := make([]string, len(nodeOrder))
	for i, id := range nodeOrder {
		seeds[i] = addrs[id]
	}
	bc.clientTr = tcp.New(tcp.Config{
		ControlStreamsPerNode: opts.controlStreams,
		BulkStreamsPerNode:    opts.bulkStreams,
	})
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    bc.clientTr,
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   16,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}
	bc.client = client

	t.Cleanup(bc.close)
	return bc
}

func (bc *benchPebbleCluster) openNode(id, bootID string, cacheBytes int64) (*cluster.Node, error) {
	return cluster.NewNode(cluster.NodeConfig{
		NodeID:                     id,
		Addr:                       bc.addrs[id],
		AZ:                         bc.azs[id],
		BootID:                     bootID,
		DataDir:                    bc.dataDirs[id],
		Clock:                      bc.clk,
		Coordinator:                bc.coord,
		Transport:                  bc.transports[id],
		ReportInterval:             bc.opts.reportInterval,
		AckTimeout:                 bc.opts.ackTimeout,
		KeyTTL:                     24 * time.Hour,
		ClaimTTL:                   24 * time.Hour,
		KVUseMemEngine:             false,
		KVCacheBytes:               cacheBytes,
		KVMemTableBytes:            bc.opts.kvMemTableBytes,
		KVMinBlockCacheBytes:       bc.opts.kvMinBlockCacheBytes,
		KVOverlayBytes:             bc.opts.kvOverlayBytes,
		KVCommitPersistInterval:    bc.opts.kvCommitPersistInterval,
		KVCommitPersistMinInterval: 10 * time.Millisecond,
		KVSweepInterval:            bc.opts.kvSweepInterval,
		KVPebbleFS:                 bc.pebbleFS[id],
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxOverflowBytes(8 << 20),
			engine.WithMaxRuns(128),
		},
	})
}

func (bc *benchPebbleCluster) waitUntil(timeout time.Duration, desc string, cond func() bool) {
	bc.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cond() {
		return
	}
	bc.t.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

func (bc *benchPebbleCluster) waitAllOpen(timeout time.Duration) {
	bc.t.Helper()
	bc.waitUntil(timeout, "all shard primaries open and InSync peers synced", func() bool {
		tbl := bc.coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			pNode := bc.nodes[sr.Primary]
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
				fNode := bc.nodes[peer]
				if fNode == nil || fNode.Replica(sr.ShardID) == nil {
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

// stopNodeOnly closes the Node (WAL + Pebble + shared cache) while keeping its
// loopback TCP listener bound and its DataDir intact on disk so the node can be
// reopened cleanly at the exact same address.
func (bc *benchPebbleCluster) stopNodeOnly(id string) {
	bc.handlerMu.Lock()
	bc.handlers[id] = nil
	bc.handlerMu.Unlock()

	bc.closedMu.Lock()
	n := bc.nodes[id]
	bc.nodes[id] = nil
	bc.closedMu.Unlock()
	if n != nil {
		_ = n.Close()
	}
}

// restartNodeOnly reopens a previously stopped node on the same DataDir and
// returns the NewNode open+WAL-replay duration.
func (bc *benchPebbleCluster) restartNodeOnly(id, bootID string, cacheBytes int64) (time.Duration, error) {
	t0 := time.Now()
	n, err := bc.openNode(id, bootID, cacheBytes)
	openDur := time.Since(t0)
	if err != nil {
		return openDur, err
	}
	bc.closedMu.Lock()
	bc.nodes[id] = n
	bc.closedMu.Unlock()

	bc.handlerMu.Lock()
	bc.handlers[id] = n.HandleRPC
	bc.handlerMu.Unlock()

	if err := n.Start(bc.ctx); err != nil {
		return openDur, err
	}
	return openDur, nil
}

func (bc *benchPebbleCluster) close() {
	bc.closeOnce.Do(func() {
		if bc.ctrl != nil {
			bc.ctrl.Stop()
		}
		bc.cancel()
		if bc.clientTr != nil {
			_ = bc.clientTr.Close()
		}
		for _, id := range bc.nodeOrder {
			bc.closedMu.Lock()
			if bc.stopped[id] {
				bc.closedMu.Unlock()
				continue
			}
			bc.stopped[id] = true
			n := bc.nodes[id]
			bc.nodes[id] = nil
			bc.closedMu.Unlock()

			bc.handlerMu.Lock()
			bc.handlers[id] = nil
			bc.handlerMu.Unlock()

			if tr := bc.transports[id]; tr != nil {
				_ = tr.Close()
			}
			if n != nil {
				_ = n.Close()
			}
		}
		_ = bc.coord.Close()
	})
}

func (bc *benchPebbleCluster) drainAndFlushKV(ctx context.Context, flushPebble bool) {
	bc.t.Helper()
	bc.waitUntil(30*time.Second, "all KV shards persist and apply committed records", func() bool {
		for _, id := range bc.nodeOrder {
			if n := bc.nodes[id]; n != nil {
				_ = n.PersistKVCommitsNow()
			}
		}
		tbl := bc.coord.Table()
		for _, sid := range tbl.KVShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok {
				return false
			}
			pNode := bc.nodes[sr.Primary]
			if pNode == nil {
				return false
			}
			pKV := pNode.KVShard(sid)
			if pKV == nil {
				return false
			}
			want := pKV.CommittedLSN()
			for _, nid := range sr.InSync {
				n := bc.nodes[nid]
				if n == nil {
					return false
				}
				kv := n.KVShard(sid)
				if kv == nil {
					return false
				}
				if kv.CommittedLSN() < want || kv.EngineAppliedLSN() < want || kv.HasPendingApply() {
					return false
				}
			}
		}
		return true
	})

	if !flushPebble {
		return
	}
	tbl := bc.coord.Table()
	for _, sid := range tbl.KVShardIDs {
		sr, ok := tbl.Shard(sid)
		if !ok {
			continue
		}
		for _, nid := range sr.InSync {
			n := bc.nodes[nid]
			if n == nil {
				continue
			}
			kv := n.KVShard(sid)
			if kv == nil {
				continue
			}
			if err := kv.FlushForSnapshot(ctx, kv.CommittedLSN(), 0); err != nil {
				bc.t.Fatalf("FlushForSnapshot node=%s shard=%d: %v", nid, sid, err)
			}
		}
	}
}

func (bc *benchPebbleCluster) totalVFSStats() VFSStats {
	var out VFSStats
	for _, id := range bc.nodeOrder {
		st := bc.pebbleFS[id].Stats()
		out.WrittenTotal += st.WrittenTotal
		out.WrittenSST += st.WrittenSST
		out.WrittenBlob += st.WrittenBlob
		out.WrittenOther += st.WrittenOther
		out.WriteOps += st.WriteOps
		out.ReadTotal += st.ReadTotal
		out.ReadOps += st.ReadOps
		out.SyncOps += st.SyncOps
	}
	return out
}

func (bc *benchPebbleCluster) resetVFSStats() {
	for _, id := range bc.nodeOrder {
		bc.pebbleFS[id].Reset()
	}
}

func (bc *benchPebbleCluster) diskUsageBytes() (pebbleBytes, walBytes, totalBytes int64) {
	for _, id := range bc.nodeOrder {
		root := bc.dataDirs[id]
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			info, statErr := d.Info()
			if statErr != nil {
				return nil
			}
			sz := info.Size()
			totalBytes += sz
			rel, relErr := filepath.Rel(root, p)
			if relErr != nil {
				return nil
			}
			slash := filepath.ToSlash(rel)
			switch {
			case strings.HasPrefix(slash, "wal/"):
				walBytes += sz
			case strings.HasPrefix(slash, "kvpool/") || strings.Contains(slash, "/kv/"):
				pebbleBytes += sz
			}
			return nil
		})
	}
	return pebbleBytes, walBytes, totalBytes
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, statErr := d.Info(); statErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func (bc *benchPebbleCluster) startOverlayPeakSampler() func() (maxShard, maxCluster int64) {
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	var maxShard atomic.Int64
	var maxCluster atomic.Int64

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		sample := func() {
			tbl := bc.coord.Table()
			var clusterSum int64
			for _, id := range bc.nodeOrder {
				bc.closedMu.Lock()
				n := bc.nodes[id]
				bc.closedMu.Unlock()
				if n == nil {
					continue
				}
				for _, sid := range tbl.KVShardIDs {
					kv := n.KVShard(sid)
					if kv == nil {
						continue
					}
					kt := kv.Table()
					if kt == nil {
						continue
					}
					used := kt.OverlayBytes()
					clusterSum += used
					for {
						cur := maxShard.Load()
						if used <= cur || maxShard.CompareAndSwap(cur, used) {
							break
						}
					}
				}
			}
			for {
				cur := maxCluster.Load()
				if clusterSum <= cur || maxCluster.CompareAndSwap(cur, clusterSum) {
					break
				}
			}
		}
		for {
			select {
			case <-stopCh:
				sample()
				return
			case <-ticker.C:
				sample()
			}
		}
	}()

	return func() (int64, int64) {
		close(stopCh)
		<-doneCh
		return maxShard.Load(), maxCluster.Load()
	}
}

// sendIdemClaim sends a MsgIdemClaim RPC directly to the owning IdemShard
// primary over the real client TCP transport.
func (bc *benchPebbleCluster) sendIdemClaim(ctx context.Context, accountID, idemKey string, runID ulid.ULID) (cluster.IdemClaimStatus, error) {
	tbl := bc.coord.Table()
	sr, ok := tbl.RouteIdem(accountID, idemKey)
	if !ok {
		return 0, cluster.ErrShardNotFound
	}
	nr, ok := tbl.Node(sr.Primary)
	if !ok {
		return 0, cluster.ErrPeerUnavailable
	}
	payload := cluster.EncodeIdemClaimReq(cluster.IdemClaimReq{
		Header: cluster.ClientHeader{
			ShardID:      sr.ShardID,
			Epoch:        sr.Epoch,
			TableVersion: tbl.Version,
		},
		AccountID: accountID,
		IdemKey:   idemKey,
		RunID:     runID,
	})
	_, respBytes, err := bc.clientTr.Call(ctx, nr.Addr, cluster.MsgIdemClaim, payload)
	if err != nil {
		return 0, err
	}
	resp, err := cluster.DecodeIdemClaimResp(respBytes)
	if err != nil {
		return 0, err
	}
	if wErr := cluster.DecodeWireError(resp.Err); wErr != nil {
		return 0, wErr
	}
	return resp.Status, nil
}

func seedWorkloadParallel(ctx context.Context, w *Workload, r Runner, workers int) error {
	n := w.LoopCount()
	if workers < 1 {
		workers = 1
	}
	if workers > n {
		workers = n
	}
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for wid := range workers {
		lo := (wid * n) / workers
		hi := ((wid + 1) * n) / workers
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			for i := start; i < end; i++ {
				sk, _, sz := w.LoopKeys(i)
				val := w.Pool().Slice(sz, uint64(i))
				if _, err := r.Set(ctx, kvstore.SetReq{
					Key:   sk,
					Value: val,
					TTL:   w.Config().BaseTTL,
				}); err != nil {
					errCh <- fmt.Errorf("seed loop %d: %w", i, err)
					return
				}
			}
		}(lo, hi)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		return err
	}
	return nil
}

func runConcurrentWorkload(ctx context.Context, w *Workload, r Runner, runs, workers int) (*Stats, time.Duration, error) {
	if workers < 1 {
		workers = 1
	}
	if workers > w.LoopCount() {
		workers = w.LoopCount()
	}
	runsPerWorker := runs / workers
	rem := runs % workers
	workerStats := make([]*Stats, workers)

	start := time.Now()
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for wid := range workers {
		nRuns := runsPerWorker
		if wid < rem {
			nRuns++
		}
		lo := (wid * w.LoopCount()) / workers
		hi := ((wid + 1) * w.LoopCount()) / workers
		wg.Add(1)
		go func(id, count, startIdx, endIdx int) {
			defer wg.Done()
			wk := w.NewWorker(uint64(id), count)
			span := endIdx - startIdx
			for range count {
				loopIdx := startIdx + wk.rng.IntN(span)
				if err := wk.RunOneOnLoop(ctx, r, loopIdx); err != nil {
					errCh <- err
					return
				}
			}
			workerStats[id] = wk.Stats()
		}(wid, nRuns, lo, hi)
	}
	wg.Wait()
	close(errCh)
	elapsed := time.Since(start)
	for err := range errCh {
		return nil, elapsed, err
	}

	merged := NewStats(0, w.Config().ExtendsPerRun)
	for _, ws := range workerStats {
		merged.Merge(ws)
	}
	return merged, elapsed, nil
}

// TestClusterBaselineSmoke verifies ClusterRunner, the 3-node loopback TCP
// Pebble cluster harness, the loop lifecycle Workload generator, and concurrent
// IdemClaim execution on shared nodes in normal `go test -race`.
func TestClusterBaselineSmoke(t *testing.T) {
	ctx := context.Background()
	bc := newBenchPebbleCluster(t, benchClusterOpts{
		rf:                      2,
		numRunShards:            1,
		numIdemShards:           2,
		numKVShards:             4,
		kvCacheBytes:            96 << 20,
		kvMemTableBytes:         4 << 20,
		kvMinBlockCacheBytes:    8 << 20,
		kvOverlayBytes:          32 << 20,
		kvCommitPersistInterval: 25 * time.Millisecond,
		controlStreams:          2,
		bulkStreams:             2,
	})

	runner := NewClusterRunner(bc.client, true)
	w, err := NewWorkload(Config{
		Seed:            101,
		NumLoops:        32,
		NumTenants:      8,
		ExtendsPerRun:   2,
		SizeMode:        SizeModeMixed,
		InboxItemBytes:  512,
		BaseTTL:         10 * time.Minute,
		RecordLatencies: true,
	})
	if err != nil {
		t.Fatalf("NewWorkload: %v", err)
	}
	if err := seedWorkloadParallel(ctx, w, runner, 4); err != nil {
		t.Fatalf("seedWorkloadParallel: %v", err)
	}

	stats, elapsed, err := runConcurrentWorkload(ctx, w, runner, 50, 4)
	if err != nil {
		t.Fatalf("runConcurrentWorkload: %v", err)
	}
	if stats.Runs != 50 {
		t.Fatalf("Runs = %d, want 50", stats.Runs)
	}
	if stats.Conflicts != 0 {
		t.Fatalf("Conflicts = %d, want 0", stats.Conflicts)
	}

	// Verify IdemClaim operates cleanly alongside KV shards on the same nodes.
	for i := range 20 {
		status, err := bc.sendIdemClaim(ctx, fmt.Sprintf("acct-%d", i%4), fmt.Sprintf("smoke-idem-%d", i), ulid.Make())
		if err != nil {
			t.Fatalf("sendIdemClaim #%d: %v", i, err)
		}
		if status != cluster.IdemClaimCreated {
			t.Fatalf("sendIdemClaim #%d status = %v, want IdemClaimCreated", i, status)
		}
	}

	bc.drainAndFlushKV(ctx, true)
	pebBytes, walBytes, _ := bc.diskUsageBytes()
	if pebBytes == 0 || walBytes == 0 {
		t.Fatalf("expected non-zero Pebble (%d) and WAL (%d) disk bytes", pebBytes, walBytes)
	}
	t.Logf("smoke passed: runs=%d ops=%d elapsed=%s overlayFull=%d pebble=%s wal=%s",
		stats.Runs, stats.TotalOps(), elapsed.Round(time.Millisecond),
		runner.OverlayFullCount(), fmtMiB(pebBytes), fmtMiB(walBytes))
}

type clusterWorkloadSpec struct {
	name    string
	cfg     Config
	runs    int
	workers int
}

func baselineClusterWorkloadSpecs() []clusterWorkloadSpec {
	return []clusterWorkloadSpec{
		{
			name: "Mixed(2KiB/512KiB/8MiB)",
			cfg: Config{
				Seed:            42,
				NumLoops:        512,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeMixed,
				InboxItemBytes:  1 << 10,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:    1000,
			workers: 16,
		},
		{
			name: "Fixed-512B",
			cfg: Config{
				Seed:            43,
				NumLoops:        512,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       512,
				InboxItemBytes:  512,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:    2000,
			workers: 16,
		},
		{
			name: "Fixed-64KiB",
			cfg: Config{
				Seed:            44,
				NumLoops:        256,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       64 << 10,
				InboxItemBytes:  1 << 10,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:    500,
			workers: 16,
		},
		{
			name: "Fixed-8MiB",
			cfg: Config{
				Seed:            45,
				NumLoops:        32,
				NumTenants:      16,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       8 << 20,
				InboxItemBytes:  1 << 10,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:    32,
			workers: 4,
		},
	}
}

type clusterBaselineRow struct {
	RF                int
	Workload          string
	Workers           int
	Runs              int64
	TotalOps          int64
	Elapsed           time.Duration
	BytesWritten      int64
	LiveLogicalBytes  int64
	VFSWrittenTotal   int64
	VFSWrittenSST     int64
	VFSWrittenBlob    int64
	PebbleDiskBytes   int64
	WALDiskBytes      int64
	WALDiskDeltaBytes int64
	RSSMiB            float64
	HeapAllocMiB      float64
	PeakOverlayShard  int64
	PeakOverlayTotal  int64
	OverlayFullCount  int64
	OverlayFullWait   time.Duration
	Stats             *Stats
}

type coldGetReport struct {
	KeyCount          int
	IdleLat           LatencySummary
	IdleDiskReadOps   int64
	IdleDiskReadBytes int64
	LoadLat           LatencySummary
	LoadWriteCount    int64
	LoadDiskReadOps   int64
	LoadDiskReadBytes int64
}

func runClusterWorkloadMeasurement(t *testing.T, rf int, spec clusterWorkloadSpec, measureCold bool) (clusterBaselineRow, *coldGetReport) {
	t.Helper()
	ctx := context.Background()

	opts := benchClusterOpts{
		rf:                      rf,
		numRunShards:            1,
		numKVShards:             6,
		kvCacheBytes:            512 << 20,
		kvMemTableBytes:         20 << 20,
		kvMinBlockCacheBytes:    64 << 20,
		kvOverlayBytes:          64 << 20,
		kvCommitPersistInterval: cluster.DefaultKVCommitPersistInterval,
		controlStreams:          4,
		bulkStreams:             4,
	}
	if measureCold {
		opts.leaseTTL = 400 * time.Millisecond
		opts.maxDrift = 20 * time.Millisecond
		opts.reportInterval = 60 * time.Millisecond
		opts.startController = true
	}

	bc := newBenchPebbleCluster(t, opts)
	runner := NewClusterRunner(bc.client, true)

	w, err := NewWorkload(spec.cfg)
	if err != nil {
		t.Fatalf("NewWorkload %s: %v", spec.name, err)
	}
	if err := seedWorkloadParallel(ctx, w, runner, min(spec.workers, 8)); err != nil {
		t.Fatalf("seed %s: %v", spec.name, err)
	}
	bc.drainAndFlushKV(ctx, true)

	var liveLogical int64
	for i := range w.LoopCount() {
		_, _, sz := w.LoopKeys(i)
		liveLogical += int64(sz)
	}

	bc.resetVFSStats()
	runner.ResetOverlayMetrics()
	_, walBefore, _ := bc.diskUsageBytes()
	stopOverlay := bc.startOverlayPeakSampler()

	stats, elapsed, err := runConcurrentWorkload(ctx, w, runner, spec.runs, spec.workers)
	if err != nil {
		stopOverlay()
		t.Fatalf("runConcurrentWorkload RF=%d %s: %v", rf, spec.name, err)
	}
	peakShard, peakCluster := stopOverlay()

	bc.drainAndFlushKV(ctx, true)
	vfsStats := bc.totalVFSStats()
	pebDisk, walDisk, _ := bc.diskUsageBytes()
	walDelta := walDisk - walBefore
	if walDelta < 0 {
		walDelta = walDisk
	}

	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	row := clusterBaselineRow{
		RF:                rf,
		Workload:          spec.name,
		Workers:           spec.workers,
		Runs:              stats.Runs,
		TotalOps:          stats.TotalOps(),
		Elapsed:           elapsed,
		BytesWritten:      stats.BytesWritten,
		LiveLogicalBytes:  liveLogical,
		VFSWrittenTotal:   vfsStats.WrittenTotal,
		VFSWrittenSST:     vfsStats.WrittenSST,
		VFSWrittenBlob:    vfsStats.WrittenBlob,
		PebbleDiskBytes:   pebDisk,
		WALDiskBytes:      walDisk,
		WALDiskDeltaBytes: walDelta,
		RSSMiB:            currentRSSMiB(),
		HeapAllocMiB:      float64(ms.HeapAlloc) / (1024.0 * 1024.0),
		PeakOverlayShard:  peakShard,
		PeakOverlayTotal:  peakCluster,
		OverlayFullCount:  runner.OverlayFullCount(),
		OverlayFullWait:   runner.OverlayFullDuration(),
		Stats:             stats,
	}

	var coldRep *coldGetReport
	if measureCold {
		coldRep = measureColdGetsAfterRestart(t, bc, w)
	}
	bc.close()
	return row, coldRep
}

func restartAllNodesColdCache(t *testing.T, bc *benchPebbleCluster, bootTag string, cacheBytes int64) {
	t.Helper()
	ctx := context.Background()
	for _, id := range bc.nodeOrder {
		bc.stopNodeOnly(id)
	}
	for _, id := range bc.nodeOrder {
		if _, err := bc.restartNodeOnly(id, id+"-"+bootTag, cacheBytes); err != nil {
			t.Fatalf("restartNodeOnly %s (%s): %v", id, bootTag, err)
		}
	}
	bc.waitUntil(20*time.Second, "restarted cluster elects primaries and opens all shards", func() bool {
		for _, id := range bc.nodeOrder {
			if n := bc.nodes[id]; n != nil {
				_, _ = n.SendReport(ctx)
			}
		}
		tbl := bc.coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			pNode := bc.nodes[sr.Primary]
			if pNode == nil {
				return false
			}
			rep := pNode.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	})
	if _, err := bc.client.RefreshTable(ctx); err != nil {
		t.Fatalf("RefreshTable after restart: %v", err)
	}
}

func measureColdGetsAfterRestart(t *testing.T, bc *benchPebbleCluster, w *Workload) *coldGetReport {
	t.Helper()
	ctx := context.Background()
	nKeys := w.LoopCount()

	// idle cold Get after full cluster restart with empty Pebble caches.
	restartAllNodesColdCache(t, bc, "cold-idle", 512<<20)
	bc.resetVFSStats()

	idleRec := NewLatencyRecorder(nKeys)
	for i := range nKeys {
		sk, _, _ := w.LoopKeys(i)
		t0 := time.Now()
		_, _, err := bc.client.KVGet(ctx, sk)
		idleRec.Record(time.Since(t0))
		if err != nil {
			t.Fatalf("cold idle KVGet #%d: %v", i, err)
		}
	}
	idleVFS := bc.totalVFSStats()

	// cold Get under concurrent write + compaction/blob-rewrite load.
	restartAllNodesColdCache(t, bc, "cold-load", 256<<20)
	bc.resetVFSStats()

	stopLoad := make(chan struct{})
	var loadWG sync.WaitGroup
	var loadWrites atomic.Int64
	loadErrCh := make(chan error, 4)

	runner := NewClusterRunner(bc.client, true)
	pool := NewPayloadPool(777, 512<<10)
	for wid := range 4 {
		loadWG.Add(1)
		go func(id int) {
			defer loadWG.Done()
			var tenant [32]byte
			binary.BigEndian.PutUint64(tenant[:8], uint64(9000+id))
			seq := uint64(0)
			for {
				select {
				case <-stopLoad:
					return
				default:
				}
				seq++
				k, err := kvstore.NewKey(tenant, kvstore.KindValue, "compaction_load", fmt.Sprintf("bg-%d-%d", id, seq%16))
				if err != nil {
					loadErrCh <- err
					return
				}
				if _, err := runner.Set(ctx, kvstore.SetReq{
					Key:   k,
					Value: pool.Slice(512<<10, seq),
					TTL:   10 * time.Minute,
				}); err != nil {
					loadErrCh <- err
					return
				}
				loadWrites.Add(1)
			}
		}(wid)
	}

	bc.waitUntil(10*time.Second, "background writers active before cold Get under load", func() bool {
		return loadWrites.Load() >= 8
	})
	bc.resetVFSStats()

	loadRec := NewLatencyRecorder(nKeys)
	for i := range nKeys {
		sk, _, _ := w.LoopKeys(i)
		t0 := time.Now()
		_, _, err := bc.client.KVGet(ctx, sk)
		loadRec.Record(time.Since(t0))
		if err != nil {
			close(stopLoad)
			loadWG.Wait()
			t.Fatalf("cold under-load KVGet #%d: %v", i, err)
		}
	}
	loadVFS := bc.totalVFSStats()
	close(stopLoad)
	loadWG.Wait()
	close(loadErrCh)
	for err := range loadErrCh {
		t.Fatalf("cold-load background writer error: %v", err)
	}

	return &coldGetReport{
		KeyCount:          nKeys,
		IdleLat:           idleRec.Summary(),
		IdleDiskReadOps:   idleVFS.ReadOps,
		IdleDiskReadBytes: idleVFS.ReadTotal,
		LoadLat:           loadRec.Summary(),
		LoadWriteCount:    loadWrites.Load(),
		LoadDiskReadOps:   loadVFS.ReadOps,
		LoadDiskReadBytes: loadVFS.ReadTotal,
	}
}

type idemInterferenceReport struct {
	ClaimsPerPhase int
	Workers        int
	BaseLat        LatencySummary
	BaseElapsed    time.Duration
	BaseOver100ms  int64
	LoadLat        LatencySummary
	LoadElapsed    time.Duration
	LoadOver100ms  int64
	KVWrites8MiB   int64
	KVOverlayFull  int64
}

func measureSharedNodeIdemInterference(t *testing.T) idemInterferenceReport {
	t.Helper()
	ctx := context.Background()

	bc := newBenchPebbleCluster(t, benchClusterOpts{
		rf:                      2,
		numRunShards:            1,
		numIdemShards:           3,
		numKVShards:             6,
		kvCacheBytes:            512 << 20,
		kvMemTableBytes:         20 << 20,
		kvMinBlockCacheBytes:    64 << 20,
		kvOverlayBytes:          64 << 20,
		kvCommitPersistInterval: cluster.DefaultKVCommitPersistInterval,
		leaseTTL:                10 * time.Second,
		ackTimeout:              5 * time.Second,
		controlStreams:          4,
		bulkStreams:             4,
	})
	defer bc.close()

	const (
		totalClaims = 2000
		idemWorkers = 8
	)

	runIdemBatch := func(prefix string) (LatencySummary, time.Duration, int64) {
		perWorker := totalClaims / idemWorkers
		recs := make([]LatencyRecorder, idemWorkers)
		var over100ms atomic.Int64
		errCh := make(chan error, idemWorkers)
		var wg sync.WaitGroup
		start := time.Now()
		for wid := range idemWorkers {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				rec := NewLatencyRecorder(perWorker)
				acct := fmt.Sprintf("acct-%d", id)
				for i := range perWorker {
					t0 := time.Now()
					status, err := bc.sendIdemClaim(ctx, acct, fmt.Sprintf("%s-%d-%d", prefix, id, i), ulid.Make())
					d := time.Since(t0)
					rec.Record(d)
					if d > 100*time.Millisecond {
						over100ms.Add(1)
					}
					if err != nil {
						errCh <- fmt.Errorf("idem worker %d #%d: %w", id, i, err)
						return
					}
					if status != cluster.IdemClaimCreated {
						errCh <- fmt.Errorf("idem worker %d #%d unexpected status %v", id, i, status)
						return
					}
				}
				recs[id] = rec
			}(wid)
		}
		wg.Wait()
		elapsed := time.Since(start)
		close(errCh)
		for err := range errCh {
			t.Fatalf("%v", err)
		}
		merged := NewLatencyRecorder(totalClaims)
		for i := range recs {
			merged.Merge(&recs[i])
		}
		return merged.Summary(), elapsed, over100ms.Load()
	}

	// baseline IdemClaim with zero KV traffic.
	baseLat, baseElapsed, baseOver100 := runIdemBatch("base")

	// concurrent 8 MiB KV loop writes hammering all 3 shared nodes/WALs.
	runner := NewClusterRunner(bc.client, true)
	pool := NewPayloadPool(505, 8<<20)
	kvKeys := make([]kvstore.Key, 24)
	for i := range kvKeys {
		var tenant [32]byte
		binary.BigEndian.PutUint64(tenant[:8], uint64(i+1))
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "loop_state", fmt.Sprintf("big-%04d", i))
		if err != nil {
			t.Fatalf("NewKey: %v", err)
		}
		kvKeys[i] = k
	}

	stopKV := make(chan struct{})
	var kvWG sync.WaitGroup
	var kvWrites atomic.Int64
	kvErrCh := make(chan error, 4)

	for wid := range 4 {
		kvWG.Add(1)
		go func(id int) {
			defer kvWG.Done()
			seq := uint64(0)
			for {
				select {
				case <-stopKV:
					return
				default:
				}
				seq++
				k := kvKeys[(id*6+int(seq)%6)%len(kvKeys)]
				if _, err := runner.Set(ctx, kvstore.SetReq{
					Key:   k,
					Value: pool.Slice(8<<20, seq),
					TTL:   10 * time.Minute,
				}); err != nil {
					kvErrCh <- fmt.Errorf("kv writer %d #%d: %w", id, seq, err)
					return
				}
				kvWrites.Add(1)
			}
		}(wid)
	}

	bc.waitUntil(15*time.Second, "8 MiB KV writers active before IdemClaim load test", func() bool {
		return kvWrites.Load() >= 4
	})

	kvBefore := kvWrites.Load()
	loadLat, loadElapsed, loadOver100 := runIdemBatch("under8m")
	kvDuring := kvWrites.Load() - kvBefore

	close(stopKV)
	kvWG.Wait()
	close(kvErrCh)
	for err := range kvErrCh {
		t.Fatalf("%v", err)
	}

	return idemInterferenceReport{
		ClaimsPerPhase: totalClaims,
		Workers:        idemWorkers,
		BaseLat:        baseLat,
		BaseElapsed:    baseElapsed,
		BaseOver100ms:  baseOver100,
		LoadLat:        loadLat,
		LoadElapsed:    loadElapsed,
		LoadOver100ms:  loadOver100,
		KVWrites8MiB:   kvDuring,
		KVOverlayFull:  runner.OverlayFullCount(),
	}
}

type operationalTimingsReport struct {
	CleanRestartOpen      time.Duration
	CleanRestartShards    int
	CleanRestartDiskBytes int64

	ReplayRestartOpen    time.Duration
	ReplayUnappliedRecs  uint64
	ReplayUnappliedBytes int64
	ReplayRestartShards  int

	CatchupSnapBytes      int64
	CatchupElapsed        time.Duration
	CatchupLive8MiBWrites int64
	CatchupBaseSetLat     LatencySummary
	CatchupDuringSetLat   LatencySummary

	SweepTotalKeys   int
	SweepExpiredKeys int
	SweepDeletedKeys int
	SweepElapsed     time.Duration
	SweepReadOps     int64
	SweepReadBytes   int64
}

func measureOperationalTimings(t *testing.T) operationalTimingsReport {
	t.Helper()
	var rep operationalTimingsReport

	// C1a: Clean restart (drained Pebble) on a 3-node RF=2 cluster with 6 KV shards.
	{
		ctx := context.Background()
		bc := newBenchPebbleCluster(t, benchClusterOpts{
			rf:                      2,
			numRunShards:            1,
			numKVShards:             6,
			kvCacheBytes:            512 << 20,
			kvMemTableBytes:         20 << 20,
			kvMinBlockCacheBytes:    64 << 20,
			kvOverlayBytes:          64 << 20,
			kvCommitPersistInterval: 50 * time.Millisecond,
			controlStreams:          4,
			bulkStreams:             4,
		})
		runner := NewClusterRunner(bc.client, true)
		w, err := NewWorkload(Config{
			Seed:      301,
			NumLoops:  512,
			SizeMode:  SizeModeFixed,
			FixedSize: 64 << 10, // 32 MiB logical -> ~21 MiB per node across 4 shards
			BaseTTL:   10 * time.Minute,
		})
		if err != nil {
			t.Fatalf("NewWorkload C1a: %v", err)
		}
		if err := seedWorkloadParallel(ctx, w, runner, 8); err != nil {
			t.Fatalf("seed C1a: %v", err)
		}
		bc.drainAndFlushKV(ctx, true)

		target := "n2"
		for _, sid := range bc.coord.Table().KVShardIDs {
			if bc.nodes[target].KVShard(sid) != nil {
				rep.CleanRestartShards++
			}
		}
		rep.CleanRestartDiskBytes = dirSizeBytes(bc.dataDirs[target])

		bc.stopNodeOnly(target)
		openDur, err := bc.restartNodeOnly(target, target+"-clean-restart", 512<<20)
		if err != nil {
			t.Fatalf("clean restartNodeOnly %s: %v", target, err)
		}
		rep.CleanRestartOpen = openDur
		bc.close()
	}

	// C1b: Unapplied WAL replay restart. Keep KVCommitPersistInterval long so
	// committed writes accumulate in the WAL without applying to Pebble, then
	// persist wal.ckpt right before closing n2 so openAndRecover replays and
	// applies the full WAL tail into Pebble on reopen.
	{
		ctx := context.Background()
		bc := newBenchPebbleCluster(t, benchClusterOpts{
			rf:                      2,
			numRunShards:            1,
			numKVShards:             6,
			kvCacheBytes:            512 << 20,
			kvMemTableBytes:         20 << 20,
			kvMinBlockCacheBytes:    64 << 20,
			kvOverlayBytes:          128 << 20,
			kvCommitPersistInterval: 10 * time.Minute,
			controlStreams:          4,
			bulkStreams:             4,
		})
		runner := NewClusterRunner(bc.client, true)
		pool := NewPayloadPool(302, 64<<10)

		const (
			numKeys = 768
			valSize = 64 << 10 // 48 MiB logical across cluster -> ~32 MiB on n2
		)
		target := "n2"
		for i := range numKeys {
			var tenant [32]byte
			binary.BigEndian.PutUint64(tenant[:8], uint64(i%32+1))
			k, err := kvstore.NewKey(tenant, kvstore.KindValue, "wal_replay", fmt.Sprintf("k-%06d", i))
			if err != nil {
				t.Fatalf("NewKey: %v", err)
			}
			if _, err := runner.Set(ctx, kvstore.SetReq{
				Key:   k,
				Value: pool.Slice(valSize, uint64(i)),
				TTL:   10 * time.Minute,
			}); err != nil {
				t.Fatalf("Set replay key %d: %v", i, err)
			}
		}

		// Persist committed LSNs to wal.ckpt on n2 WITHOUT waking apply workers,
		// so openAndRecover must replay + commit the full unapplied WAL tail.
		targetNode := bc.nodes[target]
		tbl := bc.coord.Table()
		bc.waitUntil(5*time.Second, "n2 receives replicated WAL tail", func() bool {
			for _, sid := range tbl.KVShardIDs {
				sr, ok := tbl.Shard(sid)
				if !ok || !slices.Contains(sr.InSync, target) {
					continue
				}
				pKV := bc.nodes[sr.Primary].KVShard(sid)
				nKV := targetNode.KVShard(sid)
				if pKV == nil || nKV == nil || nKV.CommittedLSN() < pKV.CommittedLSN() {
					return false
				}
			}
			return true
		})

		if err := targetNode.WALCoordinator().WAL().PersistCommittedAll(); err != nil {
			t.Fatalf("PersistCommittedAll on %s: %v", target, err)
		}
		for _, sid := range tbl.KVShardIDs {
			kv := targetNode.KVShard(sid)
			if kv == nil {
				continue
			}
			rep.ReplayRestartShards++
			if kv.CommittedLSN() > kv.EngineAppliedLSN() {
				rep.ReplayUnappliedRecs += kv.CommittedLSN() - kv.EngineAppliedLSN()
			}
			rep.ReplayUnappliedBytes += kv.Table().OverlayBytes()
		}

		bc.stopNodeOnly(target)
		openDur, err := bc.restartNodeOnly(target, target+"-wal-replay", 512<<20)
		if err != nil {
			t.Fatalf("wal-replay restartNodeOnly %s: %v", target, err)
		}
		rep.ReplayRestartOpen = openDur
		bc.close()
	}

	// measure full catchup throughput in MiB/s and s/GB and primary 8 MiB write latency
	// before vs during catchup flush under live 8 MiB writes.
	{
		ctx := context.Background()
		bc := newBenchPebbleCluster(t, benchClusterOpts{
			rf:                      2,
			numRunShards:            1,
			numKVShards:             1,
			kvCacheBytes:            512 << 20,
			kvMemTableBytes:         20 << 20,
			kvMinBlockCacheBytes:    64 << 20,
			kvOverlayBytes:          64 << 20,
			kvCommitPersistInterval: 100 * time.Millisecond,
			controlStreams:          4,
			bulkStreams:             4,
		})
		runner := NewClusterRunner(bc.client, true)
		tbl := bc.coord.Table()
		sid := tbl.KVShardIDs[0]
		origRow, ok := tbl.Shard(sid)
		if !ok {
			t.Fatalf("KV shard %d missing", sid)
		}
		primaryID := origRow.Primary
		var followerID, thirdNodeID string
		for _, r := range origRow.InSync {
			if r != primaryID {
				followerID = r
			}
		}
		for _, nid := range bc.nodeOrder {
			if !slices.Contains(origRow.Replicas, nid) {
				thirdNodeID = nid
			}
		}

		// Seed 256 MiB of semi-compressible values on the single KV shard and
		// flush to Pebble SST + blob files on disk.
		seedPool := NewPayloadPool(303, 4<<20, 8<<20)
		const seedCount = 64
		const seedValSize = 4 << 20
		for i := range seedCount {
			var tenant [32]byte
			binary.BigEndian.PutUint64(tenant[:8], uint64(i%16+1))
			k, err := kvstore.NewKey(tenant, kvstore.KindValue, "catchup_seed", fmt.Sprintf("s-%04d", i))
			if err != nil {
				t.Fatalf("NewKey seed: %v", err)
			}
			if _, err := runner.Set(ctx, kvstore.SetReq{
				Key:   k,
				Value: seedPool.Slice(seedValSize, uint64(i)),
				TTL:   30 * time.Minute,
			}); err != nil {
				t.Fatalf("seed catchup key %d: %v", i, err)
			}
		}
		bc.drainAndFlushKV(ctx, true)
		rep.CatchupSnapBytes = dirSizeBytes(filepath.Join(bc.dataDirs[primaryID], fmt.Sprintf("shard-%d", sid), "kv"))

		// Start a live writer issuing continuous 8 MiB writes paced so queued
		// catchup live-stream batches stay below TCP MaxBulkFrameBytes,
		// recording client-side Set latencies separately before vs during catchup.
		var inCatchup atomic.Bool
		var baseLatMu sync.Mutex
		baseRec := NewLatencyRecorder(64)
		duringRec := NewLatencyRecorder(128)
		var liveWritesBefore atomic.Int64
		var liveWritesDuring atomic.Int64
		stopWriters := make(chan struct{})
		var writersWG sync.WaitGroup
		writerErrCh := make(chan error, 1)

		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			var tenant [32]byte
			binary.BigEndian.PutUint64(tenant[:8], 501)
			seq := uint64(0)
			for {
				select {
				case <-stopWriters:
					return
				default:
				}
				seq++
				k, err := kvstore.NewKey(tenant, kvstore.KindValue, "catchup_live", fmt.Sprintf("w0-%d", seq%4))
				if err != nil {
					writerErrCh <- err
					return
				}
				during := inCatchup.Load()
				t0 := time.Now()
				_, err = runner.Set(ctx, kvstore.SetReq{
					Key:   k,
					Value: seedPool.Slice(8<<20, seq),
					TTL:   30 * time.Minute,
				})
				dur := time.Since(t0)
				if err != nil {
					writerErrCh <- fmt.Errorf("catchup writer #%d: %w", seq, err)
					return
				}
				baseLatMu.Lock()
				if during || inCatchup.Load() {
					duringRec.Record(dur)
					liveWritesDuring.Add(1)
				} else {
					baseRec.Record(dur)
					liveWritesBefore.Add(1)
				}
				baseLatMu.Unlock()

				paceTimer := time.NewTimer(500 * time.Millisecond)
				select {
				case <-stopWriters:
					paceTimer.Stop()
					return
				case <-paceTimer.C:
				}
			}
		}()

		// Collect baseline 8 MiB write latencies before triggering catchup.
		bc.waitUntil(20*time.Second, "baseline 8 MiB writes before catchup", func() bool {
			return liveWritesBefore.Load() >= 6
		})

		ctrl := cluster.NewController(bc.coord, bc.nodes[primaryID].ControllerConfig(cluster.ControllerConfig{
			Clock: bc.clk,
		}))
		addCmd, planned := ctrl.PlanMoveShard(bc.coord.Table(), sid, followerID, thirdNodeID)
		if !planned || addCmd.Type != cluster.CmdAddReplica {
			close(stopWriters)
			writersWG.Wait()
			t.Fatalf("PlanMoveShard did not emit CmdAddReplica: planned=%v type=%v", planned, addCmd.Type)
		}

		inCatchup.Store(true)
		catchupStart := time.Now()
		if _, err := bc.coord.Propose(ctx, addCmd); err != nil {
			close(stopWriters)
			writersWG.Wait()
			t.Fatalf("Propose CmdAddReplica: %v", err)
		}
		bc.waitUntil(60*time.Second, "thirdNodeID completes full Pebble catchup and joins InSync", func() bool {
			sr, exists := bc.coord.Table().Shard(sid)
			return exists && slices.Contains(sr.InSync, thirdNodeID) && len(sr.InSync) == 3
		})
		rep.CatchupElapsed = time.Since(catchupStart)
		inCatchup.Store(false)

		close(stopWriters)
		writersWG.Wait()
		close(writerErrCh)
		for err := range writerErrCh {
			t.Fatalf("%v", err)
		}

		baseLatMu.Lock()
		rep.CatchupBaseSetLat = baseRec.Summary()
		rep.CatchupDuringSetLat = duringRec.Summary()
		baseLatMu.Unlock()
		rep.CatchupLive8MiBWrites = liveWritesDuring.Load()
		bc.close()
	}

	// measure a primary Table.Sweep pass over expired keys flushed to Pebble.
	{
		ctx := context.Background()
		bc := newBenchPebbleCluster(t, benchClusterOpts{
			rf:                      2,
			numRunShards:            1,
			numKVShards:             1,
			kvCacheBytes:            512 << 20,
			kvMemTableBytes:         20 << 20,
			kvMinBlockCacheBytes:    64 << 20,
			kvOverlayBytes:          64 << 20,
			kvCommitPersistInterval: 50 * time.Millisecond,
			kvSweepInterval:         10 * time.Minute,
			controlStreams:          4,
			bulkStreams:             4,
		})
		runner := NewClusterRunner(bc.client, true)
		pool := NewPayloadPool(304, 2<<10)

		const (
			expiredCount = 2000
			liveCount    = 500
		)
		rep.SweepExpiredKeys = expiredCount
		rep.SweepTotalKeys = expiredCount + liveCount

		// Seed in parallel with a short TTL so all expired keys expire cleanly
		// after being flushed into Pebble SSTs.
		shortTTL := 2 * time.Second
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for wid := range 8 {
			lo := (wid * rep.SweepTotalKeys) / 8
			hi := ((wid + 1) * rep.SweepTotalKeys) / 8
			wg.Add(1)
			go func(start, end int) {
				defer wg.Done()
				for i := start; i < end; i++ {
					var tenant [32]byte
					binary.BigEndian.PutUint64(tenant[:8], uint64(i%32+1))
					k, err := kvstore.NewKey(tenant, kvstore.KindValue, "sweep_bench", fmt.Sprintf("k-%06d", i))
					if err != nil {
						errCh <- err
						return
					}
					ttl := shortTTL
					if i >= expiredCount {
						ttl = time.Hour
					}
					if _, err := runner.Set(ctx, kvstore.SetReq{
						Key:   k,
						Value: pool.Slice(2<<10, uint64(i)),
						TTL:   ttl,
					}); err != nil {
						errCh <- err
						return
					}
				}
			}(lo, hi)
		}
		wg.Wait()
		seedEnd := time.Now()
		close(errCh)
		for err := range errCh {
			t.Fatalf("sweep seed: %v", err)
		}

		bc.drainAndFlushKV(ctx, true)
		if rem := shortTTL + 300*time.Millisecond - time.Since(seedEnd); rem > 0 {
			time.Sleep(rem)
		}

		tbl := bc.coord.Table()
		sid := tbl.KVShardIDs[0]
		sr, ok := tbl.Shard(sid)
		if !ok {
			t.Fatalf("sweep shard %d missing", sid)
		}
		pKV := bc.nodes[sr.Primary].KVShard(sid)
		kvTbl := pKV.Table()

		bc.pebbleFS[sr.Primary].Reset()
		sweepStart := time.Now()
		var cursor []byte
		totalDeleted := 0
		for {
			next, deleted, err := kvTbl.Sweep(ctx, cursor, cluster.DefaultKVSweepBatchLimit)
			if err != nil {
				t.Fatalf("Table.Sweep: %v", err)
			}
			totalDeleted += deleted
			if next == nil {
				break
			}
			cursor = next
		}
		rep.SweepElapsed = time.Since(sweepStart)
		rep.SweepDeletedKeys = totalDeleted
		pVFS := bc.pebbleFS[sr.Primary].Stats()
		rep.SweepReadOps = pVFS.ReadOps
		rep.SweepReadBytes = pVFS.ReadTotal
		bc.close()
	}

	return rep
}

// TestMeasureClusterBaseline runs the full 3-node Pebble TCP cluster baseline
// suite gated behind KVBENCH_CLUSTER=1 so regular `go test ./...` stays fast.
//
// Example:
//
//	CGO_ENABLED=0 KVBENCH_CLUSTER=1 go test -v -count=1 -timeout 10m -run TestMeasureClusterBaseline ./pkg/statestore/kvstore/kvbench
func TestMeasureClusterBaseline(t *testing.T) {
	if os.Getenv("KVBENCH_CLUSTER") != "1" {
		t.Skip("set KVBENCH_CLUSTER=1 to run 3-node Pebble cluster baseline suite")
	}
	raiseNoFileLimit(4096)

	t.Run("A_LoopLifecycle", func(t *testing.T) {
		specs := baselineClusterWorkloadSpecs()
		var rows []clusterBaselineRow
		var mixedCold *coldGetReport

		for _, rf := range []int{2, 3} {
			for _, spec := range specs {
				measureCold := rf == 2 && spec.cfg.SizeMode == SizeModeMixed
				row, cold := runClusterWorkloadMeasurement(t, rf, spec, measureCold)
				t.Logf("[Section A] RF=%d %s done in %s (%.1f runs/s, Set p50/p99=%s/%s)",
					rf, spec.name, row.Elapsed.Round(time.Millisecond),
					float64(row.Runs)/row.Elapsed.Seconds(),
					fmtShortDur(row.Stats.Ops[OpSet].Summary().P50),
					fmtShortDur(row.Stats.Ops[OpSet].Summary().P99))
				rows = append(rows, row)
				if cold != nil {
					mixedCold = cold
				}
			}
		}

		var sb strings.Builder
		sb.WriteString("\n## 3-Node Pebble TCP Cluster Baseline (CGO_ENABLED=0)\n")
		sb.WriteString("Config: 3 nodes, 6 KV shards, `KVCacheBytes=512 MiB`, `KVMemTableBytes=20 MiB`, `KVMinBlockCacheBytes=64 MiB`, `KVOverlayBytes=64 MiB`, real WAL (LZ4) + real Pebble + loopback TCP.\n")

		sb.WriteString("\n### A1. Loop Lifecycle Throughput, Write Amp, Space Amp & Memory\n")
		sb.WriteString("| RF | Workload | Workers | Runs | Runs/s | Ops/s | Logical Wr (MiB/s) | Pebble VFS Wr (SST / Blob) | Per-Replica Pebble WA | Disk (Pebble / WAL) | Space Amp (vs RF*Live) | RSS / HeapAlloc (MiB) | Peak Overlay (Shard / Cluster) | OverlayFull (cnt / wait) |\n")
		sb.WriteString("|---:|---|---:|---:|---:|---:|---:|---|---:|---|---:|---|---|---|\n")
		for _, r := range rows {
			sec := r.Elapsed.Seconds()
			runsPerSec := float64(r.Runs) / sec
			opsPerSec := float64(r.TotalOps) / sec
			wrMiBs := (float64(r.BytesWritten) / (1024.0 * 1024.0)) / sec
			perReplicaWA := float64(r.VFSWrittenTotal) / (float64(r.RF) * float64(r.BytesWritten))
			spaceAmp := float64(r.PebbleDiskBytes+r.WALDiskBytes) / (float64(r.RF) * float64(r.LiveLogicalBytes))
			fmt.Fprintf(&sb,
				"| %d | %s | %d | %d | %.1f | %.0f | %.1f | %s (%s / %s) | %.2fx | %s / %s | %.2fx | %.1f / %.1f | %s / %s | %d / %s |\n",
				r.RF, r.Workload, r.Workers, r.Runs,
				runsPerSec, opsPerSec, wrMiBs,
				fmtMiB(r.VFSWrittenTotal), fmtMiB(r.VFSWrittenSST), fmtMiB(r.VFSWrittenBlob),
				perReplicaWA,
				fmtMiB(r.PebbleDiskBytes), fmtMiB(r.WALDiskBytes),
				spaceAmp,
				r.RSSMiB, r.HeapAllocMiB,
				fmtMiB(r.PeakOverlayShard), fmtMiB(r.PeakOverlayTotal),
				r.OverlayFullCount, fmtShortDur(r.OverlayFullWait),
			)
		}

		sb.WriteString("\n### A2. Loop Lifecycle Client-Side Latencies (p50 / p99 / p99.9)\n")
		sb.WriteString("| RF | Workload | Get (hot) | Extend | Set | Push | Stat | Remove |\n")
		sb.WriteString("|---:|---|---|---|---|---|---|---|\n")
		for _, r := range rows {
			fmt.Fprintf(&sb,
				"| %d | %s | %s | %s | %s | %s | %s | %s |\n",
				r.RF, r.Workload,
				fmtLatTriple(r.Stats.Ops[OpGet].Summary()),
				fmtLatTriple(r.Stats.Ops[OpExtend].Summary()),
				fmtLatTriple(r.Stats.Ops[OpSet].Summary()),
				fmtLatTriple(r.Stats.Ops[OpPush].Summary()),
				fmtLatTriple(r.Stats.Ops[OpStat].Summary()),
				fmtLatTriple(r.Stats.Ops[OpRemove].Summary()),
			)
		}

		if mixedCold != nil {
			idleOpsPerGet := float64(mixedCold.IdleDiskReadOps) / float64(mixedCold.KeyCount)
			idleKiBPerGet := (float64(mixedCold.IdleDiskReadBytes) / 1024.0) / float64(mixedCold.KeyCount)
			loadOpsPerGet := float64(mixedCold.LoadDiskReadOps) / float64(mixedCold.KeyCount)
			sb.WriteString("\n### A3. Cold Get Latency & Disk Reads After Cache Eviction Restart (RF=2, Mixed 512 keys)\n")
			sb.WriteString("| Phase | Keys | Client Cold Get (p50 / p99 / p99.9) | VFS Read Ops / Get | VFS Bytes / Get | Background 512 KiB Writes |\n")
			sb.WriteString("|---|---:|---|---:|---:|---:|\n")
			fmt.Fprintf(&sb, "| Idle (empty block cache) | %d | %s | %.2f | %.1f KiB | 0 |\n",
				mixedCold.KeyCount, fmtLatTriple(mixedCold.IdleLat), idleOpsPerGet, idleKiBPerGet)
			fmt.Fprintf(&sb, "| Under write/compaction load | %d | %s | %.2f | %.1f KiB | %d |\n",
				mixedCold.KeyCount, fmtLatTriple(mixedCold.LoadLat), loadOpsPerGet,
				(float64(mixedCold.LoadDiskReadBytes)/1024.0)/float64(mixedCold.KeyCount),
				mixedCold.LoadWriteCount)
		}
		t.Log(sb.String())
	})

	t.Run("B_SharedNodeIdem", func(t *testing.T) {
		idemRep := measureSharedNodeIdemInterference(t)

		var sb strings.Builder
		sb.WriteString("\n### B. Shared-Node IdemClaim Latency Under Concurrent 8 MiB Loop Writes (RF=2, 3 Idem + 6 KV Shards on Same Nodes/WAL)\n")
		baseClaimsPerSec := float64(idemRep.ClaimsPerPhase) / idemRep.BaseElapsed.Seconds()
		loadClaimsPerSec := float64(idemRep.ClaimsPerPhase) / idemRep.LoadElapsed.Seconds()
		p99Ratio := float64(idemRep.LoadLat.P99) / float64(max(idemRep.BaseLat.P99, 1))
		kvMiBs := (float64(idemRep.KVWrites8MiB) * 8.0) / idemRep.LoadElapsed.Seconds()
		sb.WriteString("| Scenario | Workers | Claims | Claims/s | IdemClaim p50 / p99 / p99.9 | Max | >100ms | Concurrent 8 MiB KV Writes |\n")
		sb.WriteString("|---|---:|---:|---:|---|---|---:|---|\n")
		fmt.Fprintf(&sb, "| Baseline (no KV load) | %d | %d | %.0f | %s | %s | %d | 0 |\n",
			idemRep.Workers, idemRep.ClaimsPerPhase, baseClaimsPerSec,
			fmtLatTriple(idemRep.BaseLat), fmtShortDur(idemRep.BaseLat.Max), idemRep.BaseOver100ms)
		fmt.Fprintf(&sb, "| Under 8 MiB KV writes | %d | %d | %.0f | %s | %s | %d | %d (%.1f MiB/s, overlayFull=%d) |\n",
			idemRep.Workers, idemRep.ClaimsPerPhase, loadClaimsPerSec,
			fmtLatTriple(idemRep.LoadLat), fmtShortDur(idemRep.LoadLat.Max), idemRep.LoadOver100ms,
			idemRep.KVWrites8MiB, kvMiBs, idemRep.KVOverlayFull)
		fmt.Fprintf(&sb, "IdemClaim p99 ratio (under 8 MiB KV load / baseline): **%.2fx** (%s vs %s)\n",
			p99Ratio, fmtShortDur(idemRep.LoadLat.P99), fmtShortDur(idemRep.BaseLat.P99))
		t.Log(sb.String())
	})

	t.Run("C_OperationalTimings", func(t *testing.T) {
		opsRep := measureOperationalTimings(t)

		var sb strings.Builder
		sb.WriteString("\n### C. Operational Timings (3-Node Pebble TCP Cluster, RF=2)\n")
		sb.WriteString("| Operation | Measurement | Details |\n")
		sb.WriteString("|---|---|---|\n")
		fmt.Fprintf(&sb, "| Restart (clean, drained Pebble) | %s | %d KV shards mounted, %s on disk |\n",
			fmtShortDur(opsRep.CleanRestartOpen), opsRep.CleanRestartShards, fmtMiB(opsRep.CleanRestartDiskBytes))
		replayMiBs := (float64(opsRep.ReplayUnappliedBytes) / (1024.0 * 1024.0)) / max(opsRep.ReplayRestartOpen.Seconds(), 1e-6)
		fmt.Fprintf(&sb, "| Restart + WAL replay (unapplied tail) | %s (%.1f MiB/s) | %d shards, %d unapplied records (%s overlay) |\n",
			fmtShortDur(opsRep.ReplayRestartOpen), replayMiBs,
			opsRep.ReplayRestartShards, opsRep.ReplayUnappliedRecs, fmtMiB(opsRep.ReplayUnappliedBytes))
		catchupMiB := float64(opsRep.CatchupSnapBytes) / (1024.0 * 1024.0)
		catchupMiBs := catchupMiB / max(opsRep.CatchupElapsed.Seconds(), 1e-6)
		secPerGiB := 1024.0 / max(catchupMiBs, 1e-6)
		fmt.Fprintf(&sb, "| Full Pebble catchup under live 8 MiB writes | %.1f MiB/s (%.2f s/GiB) | snap=%s in %s, %d live 8 MiB writes during catchup |\n",
			catchupMiBs, secPerGiB, fmtMiB(opsRep.CatchupSnapBytes), fmtShortDur(opsRep.CatchupElapsed), opsRep.CatchupLive8MiBWrites)
		fmt.Fprintf(&sb, "| Primary 8 MiB Set latency (before vs during catchup) | before: %s (max %s) / during: %s (max %s) | n_before=%d, n_during=%d |\n",
			fmtLatTriple(opsRep.CatchupBaseSetLat), fmtShortDur(opsRep.CatchupBaseSetLat.Max),
			fmtLatTriple(opsRep.CatchupDuringSetLat), fmtShortDur(opsRep.CatchupDuringSetLat.Max),
			opsRep.CatchupBaseSetLat.Count, opsRep.CatchupDuringSetLat.Count)
		sweepKeysPerSec := float64(opsRep.SweepTotalKeys) / max(opsRep.SweepElapsed.Seconds(), 1e-6)
		fmt.Fprintf(&sb, "| Primary Table.Sweep pass | %s (%.0f keys/s) | scanned=%d expired=%d deleted=%d, VFS reads=%d (%s) |\n",
			fmtShortDur(opsRep.SweepElapsed), sweepKeysPerSec,
			opsRep.SweepTotalKeys, opsRep.SweepExpiredKeys, opsRep.SweepDeletedKeys,
			opsRep.SweepReadOps, fmtMiB(opsRep.SweepReadBytes))
		t.Log(sb.String())
	})
}

// TestMeasureClusterScaling measures 3-node Pebble TCP cluster RF=2 Fixed-512B
// throughput and latency across 16, 64, and 256 concurrent workers plus Sweep
// throughput. Gated behind KVBENCH_SCALING=1 so normal `go test` stays fast.
func TestMeasureClusterScaling(t *testing.T) {
	if os.Getenv("KVBENCH_SCALING") != "1" {
		t.Skip("set KVBENCH_SCALING=1 to run 16/64/256-worker cluster scaling measurements")
	}

	specs := []clusterWorkloadSpec{
		{
			name: "Fixed-512B-w16",
			cfg: Config{
				Seed:            43,
				NumLoops:        512,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       512,
				InboxItemBytes:  512,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:    2000,
			workers: 16,
		},
		{
			name: "Fixed-512B-w64",
			cfg: Config{
				Seed:            43,
				NumLoops:        512,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       512,
				InboxItemBytes:  512,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:    4000,
			workers: 64,
		},
		{
			name: "Fixed-512B-w256",
			cfg: Config{
				Seed:            43,
				NumLoops:        512,
				NumTenants:      64,
				ExtendsPerRun:   4,
				SizeMode:        SizeModeFixed,
				FixedSize:       512,
				InboxItemBytes:  512,
				BaseTTL:         10 * time.Minute,
				RecordLatencies: true,
			},
			runs:    8000,
			workers: 256,
		},
	}

	var sb strings.Builder
	sb.WriteString("\n### Cluster Scaling (3-Node Pebble TCP, RF=2, Fixed-512B, Strict Fsyncs)\n")
	sb.WriteString("| Workers | Runs | Runs/s | Ops/s | Get (p50/p99/p99.9) | Extend (p50/p99/p99.9) | Set (p50/p99/p99.9) | Push (p50/p99/p99.9) | Remove (p50/p99/p99.9) | OverlayFull |\n")
	sb.WriteString("|---:|---:|---:|---:|---|---|---|---|---|---:|\n")
	for _, spec := range specs {
		r, _ := runClusterWorkloadMeasurement(t, 2, spec, false)
		sec := max(r.Elapsed.Seconds(), 1e-6)
		fmt.Fprintf(&sb, "| %d | %d | %.1f | %.0f | %s | %s | %s | %s | %s | %d |\n",
			r.Workers, r.Runs,
			float64(r.Runs)/sec, float64(r.TotalOps)/sec,
			fmtLatTriple(r.Stats.Ops[OpGet].Summary()),
			fmtLatTriple(r.Stats.Ops[OpExtend].Summary()),
			fmtLatTriple(r.Stats.Ops[OpSet].Summary()),
			fmtLatTriple(r.Stats.Ops[OpPush].Summary()),
			fmtLatTriple(r.Stats.Ops[OpRemove].Summary()),
			r.OverlayFullCount,
		)
	}

	opsRep := measureOperationalTimings(t)
	sweepKeysPerSec := float64(opsRep.SweepTotalKeys) / max(opsRep.SweepElapsed.Seconds(), 1e-6)
	fmt.Fprintf(&sb, "\nSweep pass: %s (%.0f keys/s; scanned=%d expired=%d deleted=%d)\n",
		fmtShortDur(opsRep.SweepElapsed), sweepKeysPerSec,
		opsRep.SweepTotalKeys, opsRep.SweepExpiredKeys, opsRep.SweepDeletedKeys)
	t.Log(sb.String())
}
