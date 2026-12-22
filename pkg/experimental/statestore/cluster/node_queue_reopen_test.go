package cluster

import (
	"context"
	"fmt"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const reopenTestDiskBytes = 1000

type reopenFaultPebbleVFS struct {
	vfs.FS
	compactErr atomic.Pointer[error]
	flushErr   atomic.Pointer[error]
}

func (f *reopenFaultPebbleVFS) setCompactErr(err error) {
	if err == nil {
		f.compactErr.Store(nil)
		return
	}
	f.compactErr.Store(&err)
}

func (f *reopenFaultPebbleVFS) setFlushErr(err error) {
	if err == nil {
		f.flushErr.Store(nil)
		return
	}
	f.flushErr.Store(&err)
}

func (f *reopenFaultPebbleVFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if strings.HasSuffix(name, ".sst") {
		if strings.Contains(string(category), "compact") {
			if ep := f.compactErr.Load(); ep != nil {
				time.Sleep(10 * time.Millisecond)
				return nil, *ep
			}
		} else if ep := f.flushErr.Load(); ep != nil {
			time.Sleep(10 * time.Millisecond)
			return nil, *ep
		}
	}
	return f.FS.Create(name, category)
}

// reopenTestDisk is the disk of one node. Its files outlive an unmount and a
// restart of the node.
type reopenTestDisk struct {
	free        atomic.Uint64
	pebble      *advFaultPebbleVFS
	pebbleFault *reopenFaultPebbleVFS
	walFS       *sim.SimFS
	mu          sync.Mutex
	cold        map[string]*sim.SimFS
	seed        uint64
	coldFault   func(*sim.SimFS)
	opens       atomic.Int64
}

func (d *reopenTestDisk) coldFS(group uint32) (func(partition.PartitionID) (sys.FileStore, error), func(partition.PartitionID) error) {
	d.opens.Add(1)
	return func(p partition.PartitionID) (sys.FileStore, error) {
			d.mu.Lock()
			defer d.mu.Unlock()
			key := fmt.Sprintf("%d/%d", group, p)
			fs := d.cold[key]
			if fs == nil {
				d.seed++
				fs = sim.NewSimFS(sim.NewRand(d.seed))
				d.cold[key] = fs
				if d.coldFault != nil {
					d.coldFault(fs)
				}
			}
			return fs, nil
		}, func(partition.PartitionID) error {
			return nil
		}
}

// fail applies fault to the coldlog files of group, or of each group when
// group is zero. A nil fault repairs them.
func (d *reopenTestDisk) fail(group uint32, fault func(*sim.SimFS)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if group == 0 {
		d.coldFault = fault
	}
	for key, fs := range d.cold {
		if group != 0 && !strings.HasPrefix(key, fmt.Sprintf("%d/", group)) {
			continue
		}
		fs.ClearFaults()
		if fault != nil {
			fault(fs)
		}
	}
}

type reopenTestCluster struct {
	*qv2CrashCluster
	clk   *offsetWallClock
	disks map[string]*reopenTestDisk
	sid   uint32
	ptr   stqueue.PointerKey
	acked map[string]bool
	next  int
	size  int
	dueMS int64
}

func newReopenTestCluster(t *testing.T, nodes, groups int) *reopenTestCluster {
	c := &reopenTestCluster{
		clk:   newOffsetWallClock(),
		disks: map[string]*reopenTestDisk{},
		acked: map[string]bool{},
		size:  1500,
	}
	c.qv2CrashCluster = newQV2CrashClusterSized(t, c.clk, nodes, groups, func(id string, cfg *NodeConfig) {
		d := c.disks[id]
		if d == nil {
			d = &reopenTestDisk{
				walFS: sim.NewSimFS(sim.NewRand(uint64(len(c.disks) + 1))),
				cold:  map[string]*sim.SimFS{},
				seed:  uint64(100 * (len(c.disks) + 1)),
			}
			d.free.Store(reopenTestDiskBytes / 2)
			c.disks[id] = d
		}
		cfg.WALFS = d.walFS
		cfg.queueColdLogFS = d.coldFS
		d.pebble = &advFaultPebbleVFS{FS: cfg.QueuePebbleFS}
		d.pebbleFault = &reopenFaultPebbleVFS{FS: d.pebble}
		cfg.QueuePebbleFS = d.pebbleFault
		cfg.DiskRejectUsedPct = 90
		cfg.DiskRecoverUsedPct = 85
		cfg.DiskProbeInterval = 20 * time.Millisecond
		cfg.DataDirDiskSpaceFn = func() (uint64, uint64, bool) {
			return d.free.Load(), reopenTestDiskBytes, true
		}
	})
	tbl := c.coord.Table()
	c.sid = tbl.QueueShardIDs[0]
	c.ptr = makeQueuePointerForGroup(findQueueGroupForShard(t, tbl, c.sid, 0xC4A5), 1, 101)
	c.ctrl.Start(c.ctx)
	t.Cleanup(c.ctrl.Stop)
	c.dueMS = c.clk.NowMS() + 600_000
	return c
}

func (c *reopenTestCluster) setFree(pct uint64) {
	for _, d := range c.disks {
		d.free.Store(reopenTestDiskBytes * pct / 100)
	}
}

func (c *reopenTestCluster) enqueue(ctx context.Context, n int) error {
	for range n {
		id := fmt.Sprintf("job-%04d", c.next)
		c.next++
		_, err := c.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: c.ptr,
			ItemID:  []byte(id),
			GroupID: qv2MakeULIDGroup(c.clk.NowMS()-60_000, 1),
			AtMS:    c.dueMS,
			Payload: append([]byte(id), make([]byte, c.size)...),
		})
		if err != nil {
			return err
		}
		c.acked[id] = true
	}
	return nil
}

func (c *reopenTestCluster) drain(ctx context.Context) {
	c.t.Helper()
	if d := c.dueMS - c.clk.NowMS(); d > 0 {
		c.clk.AdvanceWall(time.Duration(d+1000) * time.Millisecond)
	}
	got := map[string]int{}
	deadline := time.Now().Add(20 * time.Second)
	idle := 0
	for idle < 5 {
		require.True(c.t, time.Now().Before(deadline), "drain got %d of %d jobs", len(got), len(c.acked))
		resp, err := c.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    c.ptr,
			MaxItems:   32,
			LeaseTTLMS: 600_000,
			ClientID:   "w",
		})
		if err != nil || len(resp.Items) == 0 {
			if len(got) >= len(c.acked) {
				idle++
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		for _, it := range resp.Items {
			got[string(it.Payload[:8])]++
			require.NoError(c.t, c.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash:   it.ItemIDHash,
				LeaseToken:   it.LeaseToken,
				LogicalToken: it.LogicalToken,
				ClientID:     "w",
			}))
		}
	}
	for id := range c.acked {
		require.Contains(c.t, got, id)
	}
	for id, n := range got {
		require.Equal(c.t, 1, n, "job %s", id)
	}
	c.acked = map[string]bool{}
}

func (c *reopenTestCluster) waitStopped(id string, qg *QueueGroup) {
	c.t.Helper()
	queueTCPWaitUntil(c.t, 10*time.Second, "the full disk stops the group on "+id, func() bool {
		return qg.UnhealthyError() != nil
	})
}

func (c *reopenTestCluster) state(id string) string {
	n := c.nodes[id]
	n.mu.RLock()
	defer n.mu.RUnlock()
	if r := n.queueReopens[c.sid]; r != nil {
		return r.state
	}
	return ""
}

func coldFsyncFault(err error) func(*sim.SimFS) {
	return func(fs *sim.SimFS) { fs.InjectPermanentSyncError(err) }
}

func coldPwriteFault(err error) func(*sim.SimFS) {
	return func(fs *sim.SimFS) { fs.InjectPermanentWriteError(err) }
}

func (c *reopenTestCluster) stop(ctx context.Context, fault string, ids ...string) map[string]*QueueGroup {
	c.t.Helper()
	old := map[string]*QueueGroup{}
	for _, id := range ids {
		old[id] = c.nodes[id].QueueGroup(c.sid)
		d := c.disks[id]
		switch fault {
		case "fsync":
			d.fail(0, coldFsyncFault(syscall.ENOSPC))
		case "pwrite":
			d.fail(0, coldPwriteFault(syscall.ENOSPC))
		case "pebble":
			d.pebble.setWriteErr(syscall.ENOSPC)
		case "eio":
			d.fail(0, coldFsyncFault(syscall.EIO))
		}
	}
	if fault == "pwrite" {
		c.size = 700 << 10
	}
	defer func() { c.size = 1500 }()
	for range 40 {
		ectx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_ = c.enqueue(ectx, 1)
		cancel()
		all := true
		for _, id := range ids {
			qg := old[id]
			cctx, cancel := context.WithTimeout(ctx, time.Second)
			_ = qg.FlushPendingReplicatedContext(cctx)
			if fault == "pebble" {
				_, _ = qg.flushDBContext(cctx)
			}
			_, _ = qg.Checkpoint(cctx)
			cancel()
			all = all && qg.UnhealthyError() != nil
		}
		if all {
			break
		}
	}
	for _, id := range ids {
		c.waitStopped(id, old[id])
	}
	return old
}

func (c *reopenTestCluster) repair() {
	for _, d := range c.disks {
		d.fail(0, nil)
		d.pebble.setWriteErr(nil)
		if d.pebbleFault != nil {
			d.pebbleFault.setCompactErr(nil)
			d.pebbleFault.setFlushErr(nil)
		}
	}
}

func (c *reopenTestCluster) waitReopened(old map[string]*QueueGroup) {
	c.t.Helper()
	reopenedNew := 0
	for id, prev := range old {
		queueTCPWaitUntil(c.t, 20*time.Second, "group recovers on "+id, func() bool {
			qg := c.nodes[id].QueueGroup(c.sid)
			return qg != nil && qg.UnhealthyError() == nil && c.state(id) == queueReopenDone
		})
		if c.nodes[id].QueueGroup(c.sid) != prev {
			reopenedNew++
		}
	}
	// At least one stopped replica must have reopened in-process to break the
	// all-replicas-stopped state (in RF=3, once the first InSync replica reopens
	// in-process and is elected primary by the controller, trailing unhealthy
	// followers may legitimately heal in-place via snapshot catchup from it).
	require.GreaterOrEqual(c.t, reopenedNew, 1, "expected at least one in-process reopen")
	c.waitAllOpenAndSynced(20 * time.Second)
}

func TestQueueGroupReopensAfterFullDisk(t *testing.T) {
	for _, nodes := range []int{1, 3} {
		for _, fault := range []string{"fsync", "pwrite", "pebble"} {
			t.Run(fmt.Sprintf("rf=%d/%s", nodes, fault), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				c := newReopenTestCluster(t, nodes, 1)
				require.NoError(t, c.enqueue(ctx, 20))
				term := c.coord.Table().Shards[c.sid].Term

				var old map[string]*QueueGroup
				for same := false; !same; {
					if fault == "pwrite" {
						c.setFree(50)
					} else {
						c.setFree(4)
					}
					for _, id := range c.nodeOrder {
						c.nodes[id].refreshDiskSpace()
					}
					old = c.stop(ctx, fault, c.nodeOrder...)
					c.setFree(4)
					for _, id := range c.nodeOrder {
						c.nodes[id].refreshDiskSpace()
					}
					time.Sleep(100 * time.Millisecond)
					same = true
					for id, qg := range old {
						same = same && qg != nil && c.nodes[id].QueueGroup(c.sid) == qg
					}
					if !same {
						c.repair()
						c.setFree(50)
						c.waitAllOpenAndSynced(20 * time.Second)
					}
				}
				c.repair()
				time.Sleep(1500 * time.Millisecond)
				for id, qg := range old {
					require.Same(t, qg, c.nodes[id].QueueGroup(c.sid))
					require.Equal(t, queueReopenWaiting, c.state(id))
				}

				c.setFree(6)
				c.waitReopened(old)
				require.Greater(t, c.coord.Table().Shards[c.sid].Term, term)
				ectx, ecancel := context.WithTimeout(ctx, time.Second)
				require.Error(t, c.enqueue(ectx, 1))
				ecancel()

				c.setFree(50)
				queueTCPWaitUntil(t, 5*time.Second, "new jobs are accepted", func() bool {
					return c.enqueue(ctx, 1) == nil
				})
				require.NoError(t, c.enqueue(ctx, 10))
				c.drain(ctx)
			})
		}
	}
}

func (c *reopenTestCluster) powerLoss() {
	c.t.Helper()
	for _, id := range c.nodeOrder {
		c.handlerMu.Lock()
		delete(c.handlers, id)
		var gate *nodeRPCGate
		if c.rpcGates != nil {
			gate = c.rpcGates[id]
			delete(c.rpcGates, id)
		}
		c.handlerMu.Unlock()
		if gate != nil {
			gate.closeAndCancel()
		}

		c.closedMu.Lock()
		n := c.nodes[id]
		c.nodes[id] = nil
		c.closedNodes[id] = true
		var wrapper *crashableNodePebbleFS
		if c.pebbleWrappers != nil {
			wrapper = c.pebbleWrappers[id]
			delete(c.pebbleWrappers, id)
		}
		c.closedMu.Unlock()

		// Crash and freeze WAL/coldlog SimFSs before Node.Close() and take an
		// isolated Pebble CrashClone without freezing wrapper.inner (avoiding
		// Pebble's os.Exit(1) on MANIFEST EIO during discarded Node.Close()).
		d := c.disks[id]
		d.walFS.Crash(sim.PowerLossDropAll)
		d.walFS.InjectPermanentWriteError(syscall.EIO)
		d.walFS.InjectPermanentSyncError(syscall.EIO)
		d.mu.Lock()
		for _, fs := range d.cold {
			fs.Crash(sim.PowerLossDropAll)
			fs.InjectPermanentWriteError(syscall.EIO)
			fs.InjectPermanentSyncError(syscall.EIO)
		}
		d.mu.Unlock()

		var crashedFS *vfs.MemFS
		if wrapper != nil {
			wrapper.mu.Lock()
			crashedFS = wrapper.inner.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
			wrapper.mu.Unlock()
		} else {
			crashedFS = c.pebbleFS[id].CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		}

		if n != nil {
			_ = n.Close()
		}
		if gate != nil {
			gate.wg.Wait()
		}
		d.walFS.ClearFaults()
		d.mu.Lock()
		for _, fs := range d.cold {
			fs.ClearFaults()
		}
		d.mu.Unlock()
		c.pebbleFS[id] = crashedFS
	}
	for _, id := range c.nodeOrder {
		c.reopenNode(id)
	}
	c.waitAllOpenAndSynced(20 * time.Second)
}

func TestQueueGroupReopenSurvivesPowerLoss(t *testing.T) {
	for _, nodes := range []int{1, 3} {
		for _, fault := range []string{"fsync", "pwrite", "pebble"} {
			t.Run(fmt.Sprintf("rf=%d/%s", nodes, fault), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				c := newReopenTestCluster(t, nodes, 1)
				require.NoError(t, c.enqueue(ctx, 20))
				old := c.stop(ctx, fault, c.nodeOrder...)
				c.repair()
				c.waitReopened(old)
				require.NoError(t, c.enqueue(ctx, 10))
				for _, id := range c.nodeOrder {
					qg := c.nodes[id].QueueGroup(c.sid)
					require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
					_, err := qg.Checkpoint(ctx)
					require.NoError(t, err)
					require.NoError(t, qg.ReclaimWAL())
				}
				require.NoError(t, c.enqueue(ctx, 5))
				c.powerLoss()
				c.drain(ctx)
			})
		}
	}
}

func TestQueueGroupReopenAfterFailover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := newReopenTestCluster(t, 3, 1)
	require.NoError(t, c.enqueue(ctx, 20))
	was := c.coord.Table().Shards[c.sid].Primary
	c.disks[was].free.Store(0)
	c.stop(ctx, "fsync", was)
	queueTCPWaitUntil(t, 10*time.Second, "a peer becomes primary", func() bool {
		return c.coord.Table().Shards[c.sid].Primary != was
	})
	require.NoError(t, c.enqueue(ctx, 10))
	c.setFree(50)
	c.repair()
	c.waitAllOpenAndSynced(20 * time.Second)
	require.NoError(t, c.nodes[was].QueueGroup(c.sid).UnhealthyError())
	c.drain(ctx)
}

func TestQueueGroupReopenFindsDiskFullAgain(t *testing.T) {
	for _, fault := range []string{"fsync", "pwrite"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			c := newReopenTestCluster(t, 1, 2)
			id := c.nodeOrder[0]
			tbl := c.coord.Table()
			other := *c
			other.acked = map[string]bool{}
			other.sid = tbl.QueueShardIDs[1]
			other.ptr = makeQueuePointerForGroup(findQueueGroupForShard(t, tbl, other.sid, 0xB1B1), 1, 102)

			require.NoError(t, c.enqueue(ctx, 20))
			require.NoError(t, other.enqueue(ctx, 5))
			otherGroup := c.nodes[id].QueueGroup(other.sid)
			qg := c.nodes[id].QueueGroup(c.sid)
			require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
			for key, fs := range c.disks[id].cold {
				if strings.HasPrefix(key, fmt.Sprintf("%d/", c.sid)) {
					fs.InjectPermanentSyncError(syscall.ENOSPC)
					if fault == "pwrite" {
						fs.InjectPermanentWriteError(syscall.ENOSPC)
					}
				}
			}
			if fault == "pwrite" {
				c.size = 700 << 10
				_ = c.enqueue(ctx, 1)
				c.size = 1500
			} else {
				_, _ = qg.Checkpoint(ctx)
			}
			c.waitStopped(id, qg)

			opens := c.disks[id].opens.Load()
			queueTCPWaitUntil(t, 20*time.Second, "two attempts fail", func() bool {
				require.NoError(t, other.enqueue(ctx, 1))
				return c.disks[id].opens.Load() >= opens+2
			})
			require.Same(t, otherGroup, c.nodes[id].QueueGroup(other.sid))
			c.repair()
			c.waitReopened(map[string]*QueueGroup{id: qg})
			require.NoError(t, c.enqueue(ctx, 5))
			c.drain(ctx)
			other.drain(ctx)
		})
	}
}

func TestQueueGroupDoesNotReopenAfterIOError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := newReopenTestCluster(t, 1, 1)
	id := c.nodeOrder[0]
	require.NoError(t, c.enqueue(ctx, 5))
	old := c.stop(ctx, "eio", id)
	c.repair()
	time.Sleep(2500 * time.Millisecond)
	require.Same(t, old[id], c.nodes[id].QueueGroup(c.sid))
	require.Error(t, old[id].UnhealthyError())
	require.Empty(t, c.state(id))
}

func TestQueueGroupReopenWaitsForNewTerm(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := newReopenTestCluster(t, 1, 1)
	id := c.nodeOrder[0]
	require.NoError(t, c.enqueue(ctx, 5))
	c.ctrl.Stop()
	term := c.coord.Table().Shards[c.sid].Term
	old := c.stop(ctx, "fsync", id)
	c.repair()
	queueTCPWaitUntil(t, 10*time.Second, "the group reopens", func() bool {
		return c.state(id) == queueReopenDone
	})
	for range 100 {
		require.Equal(t, term, c.coord.Table().Shards[c.sid].Term)
		require.False(t, c.nodes[id].Replica(c.sid).IsOpen())
		time.Sleep(10 * time.Millisecond)
	}
	c.ctrl.Start(c.ctx)
	c.waitReopened(old)
	require.Greater(t, c.coord.Table().Shards[c.sid].Term, term)
	c.drain(ctx)
}

func TestQueueGroupReopenCyclesDoNotLeak(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c := newReopenTestCluster(t, 1, 1)
	id := c.nodeOrder[0]
	n := c.nodes[id]
	cycle := func() {
		require.NoError(t, c.enqueue(ctx, 3))
		old := c.stop(ctx, "fsync", id)
		c.repair()
		c.waitReopened(old)
	}
	cycle()
	base := runtime.NumGoroutine()
	files := n.queueColdFDCache.OpenCount()
	for range 4 {
		cycle()
	}
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > base+3 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if runtime.NumGoroutine() > base+3 {
		var buf strings.Builder
		_ = pprof.Lookup("goroutine").WriteTo(&buf, 1)
		t.Fatalf("goroutines leaked: got=%d base=%d\n%s", runtime.NumGoroutine(), base, buf.String())
	}
	require.LessOrEqual(t, n.queueColdFDCache.OpenCount(), files+4)
	require.Len(t, n.queueReopens, 1)
	c.drain(ctx)
}

func TestQueueGroupReopenReplaysPastCheckpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := newReopenTestCluster(t, 1, 1)
	id := c.nodeOrder[0]
	n := c.nodes[id]
	qg := n.QueueGroup(c.sid)
	require.NoError(t, c.enqueue(ctx, 10))
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	require.NoError(t, qg.ReclaimWAL())

	require.NoError(t, c.enqueue(ctx, 10))
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	part := qg.sortedPartitionsSnapshot()[0]
	st, err := part.qv2.ColdStore().FlushPendingSST(ctx)
	require.NoError(t, err)
	require.NotZero(t, st.SSTCount)
	require.Greater(t, part.qv2.AppliedSeq(), part.qv2.CheckpointSeq())

	coord := n.WALCoordinatorForShard(c.sid)
	type reclaim struct {
		behind uint64
		err    error
	}
	var mu sync.Mutex
	var reclaims []reclaim
	sim.SetPointHook(func(point string) {
		if point != "shard.recover.start" && point != "shard.recover.before_replay" {
			return
		}
		rerr := coord.WAL().SealActiveSegment()
		if perr := coord.PersistCheckpoints(); perr != nil {
			rerr = perr
		}
		if _, cerr := coord.Reclaim(0); cerr != nil {
			rerr = cerr
		}
		mu.Lock()
		defer mu.Unlock()
		reclaims = append(reclaims, reclaim{
			behind: uint64(part.qv2.AppliedSeq() - part.qv2.CheckpointSeq()),
			err:    rerr,
		})
	})
	defer sim.SetPointHook(nil)
	old := c.stop(ctx, "fsync", id)
	c.repair()
	c.waitReopened(old)
	mu.Lock()
	require.GreaterOrEqual(t, len(reclaims), 2)
	for _, r := range reclaims {
		require.NoError(t, r.err)
		require.GreaterOrEqual(t, r.behind, uint64(10))
	}
	mu.Unlock()
	require.False(t, n.QueueGroup(c.sid).NeedsCatchup())
	c.drain(ctx)
}

// TestQueueGroupReopenMoveWaitAndPebbleFlushRetry verifies guards 3 (partition
// move wait) and 4 (Pebble background flush-retry wait) explicitly.
func TestQueueGroupReopenMoveWaitAndPebbleFlushRetry(t *testing.T) {
	t.Run("move_wait", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c := newReopenTestCluster(t, 1, 1)
		id := c.nodeOrder[0]
		require.NoError(t, c.enqueue(ctx, 10))
		qg := c.nodes[id].QueueGroup(c.sid)

		// Pin an active partition move read session before triggering full disk.
		const fakeSnapID uint64 = 999
		qg.partMigMu.Lock()
		if qg.partSnapReads == nil {
			qg.partSnapReads = make(map[uint64]*qPartSnapReadSession)
		}
		qg.partSnapReads[fakeSnapID] = &qPartSnapReadSession{
			id:         fakeSnapID,
			lastAccess: c.clk.MonoNow(),
		}
		qg.partMigMu.Unlock()

		old := c.stop(ctx, "fsync", id)
		c.repair()
		require.True(t, qg.reopenBlocked())
		time.Sleep(1500 * time.Millisecond)
		require.Same(t, old[id], c.nodes[id].QueueGroup(c.sid), "must not reopen while partition move session is active")
		require.Equal(t, queueReopenWaiting, c.state(id))

		// Release the move session; reopen proceeds automatically.
		qg.partMigMu.Lock()
		delete(qg.partSnapReads, fakeSnapID)
		qg.partMigMu.Unlock()
		c.waitReopened(old)
		c.drain(ctx)
	})

	t.Run("pebble_flush_retry_wait", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c := newReopenTestCluster(t, 1, 1)
		id := c.nodeOrder[0]
		require.NoError(t, c.enqueue(ctx, 10))

		old := c.stop(ctx, "pebble", id)
		qg := old[id]
		require.NotNil(t, qg.pebbleDB.BackgroundError(), "pebble background error should be latched while write fault active")
		require.True(t, qg.pebbleDB.FlushRetrying(), "pebble should report active FlushRetrying while immutable memtable flush retries")
		require.True(t, qg.reopenBlocked())
		time.Sleep(1500 * time.Millisecond)
		require.Same(t, qg, c.nodes[id].QueueGroup(c.sid), "must wait for pebble background flush retry to clear")
		require.Equal(t, queueReopenWaiting, c.state(id))

		// Clearing the Pebble fault lets Pebble retry and clear BackgroundError,
		// unblocking automatic reopen.
		c.repair()
		c.waitReopened(old)
		c.drain(ctx)
	})
}

// TestQueueGroupReopenWALAndManifestENOSPCTrackedSeparately verifies that WAL
// and Pebble MANIFEST ENOSPC are explicitly tracked as non-reopenable states
// instead of being silently dropped or triggering unsafe per-group unmounts.
func TestQueueGroupReopenWALAndManifestENOSPCTrackedSeparately(t *testing.T) {
	t.Run("wal_enospc", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c := newReopenTestCluster(t, 1, 1)
		id := c.nodeOrder[0]
		require.NoError(t, c.enqueue(ctx, 5))
		qg := c.nodes[id].QueueGroup(c.sid)

		// Inject ENOSPC on the node WAL so the WAL halts.
		c.disks[id].walFS.InjectPermanentSyncError(syscall.ENOSPC)
		for range 10 {
			ectx, ecancel := context.WithTimeout(ctx, 200*time.Millisecond)
			_ = c.enqueue(ectx, 1)
			ecancel()
			if qg.wal.Halted() {
				break
			}
		}
		require.True(t, qg.wal.Halted(), "WAL must halt on sync ENOSPC")

		queueTCPWaitUntil(t, 5*time.Second, "node tracks wal_enospc state", func() bool {
			return c.state(id) == queueReopenWALFull
		})
		state, cause := qg.classifyFullDisk()
		require.Equal(t, queueReopenWALFull, state)
		require.ErrorIs(t, cause, syscall.ENOSPC)

		// Even after clearing WAL fault with ample free space, per-group reopen
		// must NOT unmount/reopen a halted-WAL group.
		c.disks[id].walFS.ClearFaults()
		time.Sleep(1500 * time.Millisecond)
		require.Same(t, qg, c.nodes[id].QueueGroup(c.sid))
		require.Equal(t, queueReopenWALFull, c.state(id))
	})

	t.Run("manifest_enospc", func(t *testing.T) {
		c := newReopenTestCluster(t, 1, 1)
		id := c.nodeOrder[0]
		qg := c.nodes[id].QueueGroup(c.sid)

		manifestErr := fmt.Errorf("pebble: write MANIFEST-000001: %w", syscall.ENOSPC)
		qg.rt.RecordEngineOpError(manifestErr)

		queueTCPWaitUntil(t, 5*time.Second, "node tracks manifest_enospc state", func() bool {
			return c.state(id) == queueReopenManifestFull
		})
		state, cause := qg.classifyFullDisk()
		require.Equal(t, queueReopenManifestFull, state)
		require.ErrorIs(t, cause, syscall.ENOSPC)

		time.Sleep(1500 * time.Millisecond)
		require.Same(t, qg, c.nodes[id].QueueGroup(c.sid))
		require.Equal(t, queueReopenManifestFull, c.state(id))
	})
}

// TestQueueGroupReopenStaleSnapRaceAndUnmountedWaitingRecovery is a regression
// test for Finding 1 [P0]:
//  1. A stale replicasSnap entry in reopenFullDiskQueueGroups must not overwrite
//     reopen state after reconcileTable has already unmounted/replaced ms.
//  2. Defense-in-depth: an unmounted assigned shard whose state is waiting must
//     never be permanently stranded in waiting.
func TestQueueGroupReopenStaleSnapRaceAndUnmountedWaitingRecovery(t *testing.T) {
	t.Run("stale_ms_does_not_overwrite_unmounted_state", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c := newReopenTestCluster(t, 1, 1)
		id := c.nodeOrder[0]
		n := c.nodes[id]
		require.NoError(t, c.enqueue(ctx, 10))

		c.setFree(4)
		n.refreshDiskSpace()
		old := c.stop(ctx, "fsync", id)
		queueTCPWaitUntil(t, 5*time.Second, "group enters waiting", func() bool {
			return c.state(id) == queueReopenWaiting
		})

		// Pause concurrent reconcile/probe interference by keeping free space low
		// while reproducing the exact stale-replicasSnap TOCTOU:
		//   1. Capture staleSnap containing oldMS (still unhealthy with ENOSPC).
		//   2. Close oldMS via closeForQueueReopen -> n.replicas[sid] == nil,
		//      r.state == queueReopenReopening, then consume due (simulating
		//      takeQueueReopenMount before mount fails).
		//   3. Restore staleSnap and invoke reopenFullDiskQueueGroups().
		// Without the n.replicas[sid] != ms guard, loop 1 overwrites r.state
		// back from failed/reopening to waiting using the stale oldMS!
		staleSnap := n.replicasSnap.Load()
		oldMS := (*staleSnap)[c.sid]
		require.NotNil(t, oldMS)

		n.mu.Lock()
		n.queueReopens[c.sid].due = true
		n.mu.Unlock()
		require.True(t, n.closeForQueueReopen(oldMS))
		require.True(t, n.takeQueueReopenMount(c.sid))
		n.noteQueueReopenFailed(c.sid, syscall.ENOSPC)

		n.replicasSnap.Store(staleSnap)
		n.reopenFullDiskQueueGroups()
		n.mu.Lock()
		n.publishReplicasSnapshotLocked()
		gotState := n.queueReopens[c.sid].state
		n.mu.Unlock()
		require.Equal(t, queueReopenFailed, gotState, "stale ms snapshot must not overwrite unmounted reopen state back to waiting")

		// Repair disk and restore free space; shard must recover cleanly.
		c.repair()
		c.setFree(50)
		c.waitReopened(old)
		c.drain(ctx)
	})

	t.Run("unmounted_waiting_shard_recovers", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c := newReopenTestCluster(t, 1, 1)
		id := c.nodeOrder[0]
		n := c.nodes[id]
		require.NoError(t, c.enqueue(ctx, 10))

		c.setFree(4)
		n.refreshDiskSpace()
		old := c.stop(ctx, "fsync", id)
		queueTCPWaitUntil(t, 5*time.Second, "group enters waiting", func() bool {
			return c.state(id) == queueReopenWaiting
		})

		// Force the exact stranded state: unmounted (n.replicas[sid] == nil)
		// while n.queueReopens[sid] is in waiting with due == false.
		n.mu.RLock()
		ms := n.replicas[c.sid]
		n.mu.RUnlock()
		require.NotNil(t, ms)
		n.unmountShard(ms, false)
		n.mu.Lock()
		n.queueReopens[c.sid] = &queueReopen{
			state: queueReopenWaiting,
			due:   false,
		}
		n.mu.Unlock()

		// Repair disk and restore space; reopenFullDiskQueueGroups must retry
		// an unmounted waiting shard and remount it cleanly.
		c.repair()
		c.setFree(50)
		c.waitReopened(old)
		c.drain(ctx)
	})
}

// TestQueueGroupReopenRemoveAndImmediateReassign is a regression test for
// Finding 2 [P1]: removing a shard from the table while in waiting/manifest_enospc/
// failed must immediately clear n.queueReopens[sid] so an immediate re-assignment
// before the next diskProbeLoop tick remounts cleanly.
func TestQueueGroupReopenRemoveAndImmediateReassign(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setupMode string
	}{
		{name: "waiting", setupMode: "waiting"},
		{name: "manifest_enospc", setupMode: "manifest"},
		{name: "unmounted_failed", setupMode: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			clk := newOffsetWallClock()
			var disk *reopenTestDisk
			cc := newQV2CrashClusterSized(t, clk, 1, 1, func(id string, cfg *NodeConfig) {
				if disk == nil {
					disk = &reopenTestDisk{
						walFS: sim.NewSimFS(sim.NewRand(11)),
						cold:  map[string]*sim.SimFS{},
						seed:  1100,
					}
					disk.free.Store(reopenTestDiskBytes / 2)
				}
				cfg.WALFS = disk.walFS
				cfg.queueColdLogFS = disk.coldFS
				disk.pebble = &advFaultPebbleVFS{FS: cfg.QueuePebbleFS}
				disk.pebbleFault = &reopenFaultPebbleVFS{FS: disk.pebble}
				cfg.QueuePebbleFS = disk.pebbleFault
				cfg.DiskRejectUsedPct = 90
				cfg.DiskRecoverUsedPct = 85
				// Disable background diskProbeLoop ticks so remove + immediate
				// re-assign happens strictly before any diskProbeLoop tick!
				cfg.DiskProbeInterval = time.Hour
				cfg.DataDirDiskSpaceFn = func() (uint64, uint64, bool) {
					return disk.free.Load(), reopenTestDiskBytes, true
				}
			})
			id := cc.nodeOrder[0]
			n := cc.nodes[id]
			baseTbl := cc.coord.Table()
			sid := baseTbl.QueueShardIDs[0]

			// Put shard into target reopen state without relying on diskProbeLoop.
			switch tc.setupMode {
			case "waiting":
				disk.free.Store(reopenTestDiskBytes * 4 / 100)
				n.refreshDiskSpace()
				n.QueueGroup(sid).rt.RecordEngineOpError(syscall.ENOSPC)
				n.reopenFullDiskQueueGroups()
				n.mu.RLock()
				require.NotNil(t, n.queueReopens[sid])
				require.Equal(t, queueReopenWaiting, n.queueReopens[sid].state)
				require.False(t, n.queueReopens[sid].due)
				n.mu.RUnlock()
			case "manifest":
				n.QueueGroup(sid).rt.RecordEngineOpError(fmt.Errorf("pebble: write MANIFEST-000001: %w", syscall.ENOSPC))
				n.reopenFullDiskQueueGroups()
				n.mu.RLock()
				require.NotNil(t, n.queueReopens[sid])
				require.Equal(t, queueReopenManifestFull, n.queueReopens[sid].state)
				n.mu.RUnlock()
			case "failed":
				n.mu.RLock()
				ms := n.replicas[sid]
				n.mu.RUnlock()
				require.NotNil(t, ms)
				n.unmountShard(ms, false)
				n.mu.Lock()
				n.queueReopens[sid] = &queueReopen{
					state:    queueReopenFailed,
					due:      false,
					nextMono: n.clock.MonoNow() + time.Minute,
				}
				n.mu.Unlock()
			}

			// Restore healthy space (still no diskProbeLoop tick).
			disk.free.Store(reopenTestDiskBytes / 2)
			n.refreshDiskSpace()

			// 1. Reconcile a table that removes sid from this node.
			tblRemoved := baseTbl.Clone()
			tblRemoved.Version = baseTbl.Version + 1
			srRemoved := tblRemoved.Shards[sid]
			srRemoved.Replicas = []string{"other-node"}
			srRemoved.Primary = "other-node"
			srRemoved.InSync = []string{"other-node"}
			tblRemoved.Shards[sid] = srRemoved
			require.NoError(t, n.ReconcileTable(ctx, tblRemoved))

			require.Nil(t, n.QueueGroup(sid), "shard must be unmounted after removal")
			n.mu.RLock()
			_, stillTracked := n.queueReopens[sid]
			n.mu.RUnlock()
			require.False(t, stillTracked, "reopen state must be deleted immediately on shard removal")

			// 2. Immediately re-assign sid to this node BEFORE any diskProbeLoop tick.
			// Assign as follower of "other-node" with allowCatchup=false so
			// reconcileTable exercises the exact mount path (takeQueueReopenMount ->
			// mountShardsParallel -> ApplyTable) without needing a live peer primary.
			tblReassigned := baseTbl.Clone()
			tblReassigned.Version = tblRemoved.Version + 1
			srReassigned := tblReassigned.Shards[sid]
			srReassigned.Replicas = []string{"other-node", id}
			srReassigned.Primary = "other-node"
			srReassigned.InSync = []string{"other-node"}
			tblReassigned.Shards[sid] = srReassigned
			require.NoError(t, n.reconcileTable(ctx, tblReassigned, false))

			remounted := n.QueueGroup(sid)
			require.NotNil(t, remounted, "shard must remount cleanly on immediate re-assignment")
			require.NoError(t, remounted.UnhealthyError())
		})
	}
}

// TestQueueGroupReopenPebbleFlushRetryingAndManifestShadowing is a regression
// test for Finding 3 [P1 + P2]:
//  1. A stale lastCompactionErr (when no memtable flush is retrying) must NOT
//     wedge reopenBlocked() or block full-disk reopen.
//  2. A MANIFEST error in lastFlushErr must NOT be shadowed by a non-nil
//     lastCompactionErr in classifyFullDisk().
func TestQueueGroupReopenPebbleFlushRetryingAndManifestShadowing(t *testing.T) {
	triggerCompactionErr := func(t *testing.T, ctx context.Context, c *reopenTestCluster, id string) {
		t.Helper()
		qg := c.nodes[id].QueueGroup(c.sid)
		// Build 3 L0 SSTs first while healthy (below L0CompactionThreshold=4).
		for range 3 {
			require.NoError(t, c.enqueue(ctx, 2))
			require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
			_, err := qg.flushDBContext(ctx)
			require.NoError(t, err)
		}
		// Enqueue one more batch before dropping free space below reopen reserve,
		// so diskProbeLoop won't prematurely reopen qg during test setup.
		require.NoError(t, c.enqueue(ctx, 2))
		c.setFree(4)
		c.nodes[id].refreshDiskSpace()

		// Inject compaction-only ENOSPC and flush L0 tables until Pebble's
		// background compaction fails and latches lastCompactionErr.
		c.disks[id].pebbleFault.setCompactErr(syscall.ENOSPC)
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		_, err := qg.flushDBContext(ctx)
		require.NoError(t, err)

		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if qg.pebbleDB.HealthStats().CompactionErrors > 0 && qg.pebbleDB.BackgroundError() != nil {
				return
			}
			// Add another L0 SST directly via Pebble metadata write if L0 threshold wasn't crossed yet.
			lsn, _ := qg.pebbleDB.CachedGroupAppliedLSN(c.sid)
			_ = qg.pebbleDB.SetGroupAppliedLSN(c.sid, lsn)
			_ = qg.pebbleDB.FlushContext(ctx)
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("expected Pebble compaction error to latch (compactionErrors=%d bgErr=%v)",
			qg.pebbleDB.HealthStats().CompactionErrors, qg.pebbleDB.BackgroundError())
	}

	t.Run("stale_compaction_err_does_not_wedge_reopen", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c := newReopenTestCluster(t, 1, 1)
		id := c.nodeOrder[0]
		qg := c.nodes[id].QueueGroup(c.sid)

		triggerCompactionErr(t, ctx, c, id)
		require.NotNil(t, qg.pebbleDB.BackgroundError(), "stale compaction error should be latched")
		require.False(t, qg.pebbleDB.FlushRetrying(), "stale compaction error must not report FlushRetrying")
		require.False(t, qg.reopenBlocked(), "stale compaction error must not block reopen")

		// Wait until runtime marks the group unhealthy and node tracks waiting
		// while free space is below reserve.
		c.waitStopped(id, qg)
		queueTCPWaitUntil(t, 5*time.Second, "group enters waiting with latched compaction err", func() bool {
			return c.state(id) == queueReopenWaiting
		})
		require.NotNil(t, qg.pebbleDB.BackgroundError())
		require.False(t, qg.reopenBlocked())

		// Restore free space WHILE stale lastCompactionErr is still latched on
		// the old pebbleDB: reopen MUST proceed (not wedge on BackgroundError!).
		c.setFree(50)
		queueTCPWaitUntil(t, 10*time.Second, "old group unmounts despite latched compaction error", func() bool {
			cur := c.nodes[id].QueueGroup(c.sid)
			return cur != nil && cur != qg
		})
		// Clear compaction fault and trigger a clean L0 compaction on the shared
		// pebbleDB so Pebble's real onCompactionEnd(Err==nil) clears lastCompactionErr.
		c.disks[id].pebbleFault.setCompactErr(nil)
		queueTCPWaitUntil(t, 10*time.Second, "clean compaction clears latched compaction error", func() bool {
			cur := c.nodes[id].QueueGroup(c.sid)
			if cur == nil || cur.pebbleDB == nil {
				return false
			}
			if cur.pebbleDB.BackgroundError() == nil {
				return true
			}
			lsn, _ := cur.pebbleDB.CachedGroupAppliedLSN(c.sid)
			_ = cur.pebbleDB.SetGroupAppliedLSN(c.sid, lsn)
			_ = cur.pebbleDB.FlushContext(ctx)
			return cur.pebbleDB.BackgroundError() == nil
		})
		c.waitReopened(map[string]*QueueGroup{id: qg})
		c.drain(ctx)
	})

	t.Run("manifest_err_not_shadowed_by_compaction_err", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c := newReopenTestCluster(t, 1, 1)
		id := c.nodeOrder[0]
		qg := c.nodes[id].QueueGroup(c.sid)

		// 1. Latch a non-MANIFEST compaction ENOSPC into lastCompactionErr.
		triggerCompactionErr(t, ctx, c, id)
		bgErr := qg.pebbleDB.BackgroundError()
		require.NotNil(t, bgErr)
		require.NotContains(t, bgErr.Error(), "MANIFEST")

		// 2. Latch a MANIFEST ENOSPC into lastFlushErr via a flush SST creation fault.
		manifestFlushErr := fmt.Errorf("pebble: write MANIFEST-000001: %w", syscall.ENOSPC)
		c.disks[id].pebbleFault.setFlushErr(manifestFlushErr)
		lsn, err := qg.pebbleDB.CachedGroupAppliedLSN(c.sid)
		require.NoError(t, err)
		require.NoError(t, qg.pebbleDB.SetGroupAppliedLSN(c.sid, lsn))
		fctx, fcancel := context.WithTimeout(ctx, 2*time.Second)
		_ = qg.pebbleDB.FlushContext(fctx)
		fcancel()

		queueTCPWaitUntil(t, 5*time.Second, "pebble latches manifest error in flush slot", func() bool {
			return qg.pebbleDB.HasManifestError()
		})

		// BackgroundError() still returns lastCompactionErr (no "MANIFEST"),
		// proving the old code would have shadowed the MANIFEST error.
		require.NotContains(t, qg.pebbleDB.BackgroundError().Error(), "MANIFEST")
		require.True(t, qg.pebbleDB.HasManifestError())
		require.Contains(t, qg.pebbleDB.ManifestError().Error(), "MANIFEST")

		// Record a generic ENOSPC on the runtime (without "MANIFEST" in its text)
		// and verify classifyFullDisk() still classifies it as manifest_enospc!
		qg.rt.RecordEngineOpError(syscall.ENOSPC)
		state, cause := qg.classifyFullDisk()
		require.Equal(t, queueReopenManifestFull, state)
		require.Contains(t, cause.Error(), "MANIFEST")

		queueTCPWaitUntil(t, 5*time.Second, "node tracks manifest_enospc despite compaction error", func() bool {
			return c.state(id) == queueReopenManifestFull
		})
		// Restore free space and clear VFS faults: manifest_enospc must NEVER auto-reopen.
		c.setFree(50)
		c.disks[id].pebbleFault.setFlushErr(nil)
		c.disks[id].pebbleFault.setCompactErr(nil)
		time.Sleep(1500 * time.Millisecond)
		require.Same(t, qg, c.nodes[id].QueueGroup(c.sid), "manifest_enospc must never auto-reopen")
		require.Equal(t, queueReopenManifestFull, c.state(id))
	})
}

// TestQueueGroupReopenDueDoesNotDoubleBackoff is a regression test for
// Finding 4 [P2]: if triggerAsyncReconcile collides with an in-flight reconcile
// while r.due is already true, subsequent diskProbeLoop ticks must re-trigger
// reconcile without doubling r.backoff.
func TestQueueGroupReopenDueDoesNotDoubleBackoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	var disk *reopenTestDisk
	cc := newQV2CrashClusterSized(t, clk, 1, 1, func(id string, cfg *NodeConfig) {
		if disk == nil {
			disk = &reopenTestDisk{
				walFS: sim.NewSimFS(sim.NewRand(22)),
				cold:  map[string]*sim.SimFS{},
				seed:  2200,
			}
			disk.free.Store(reopenTestDiskBytes / 2)
		}
		cfg.WALFS = disk.walFS
		cfg.queueColdLogFS = disk.coldFS
		disk.pebble = &advFaultPebbleVFS{FS: cfg.QueuePebbleFS}
		disk.pebbleFault = &reopenFaultPebbleVFS{FS: disk.pebble}
		cfg.QueuePebbleFS = disk.pebbleFault
		cfg.DiskRejectUsedPct = 90
		cfg.DiskRecoverUsedPct = 85
		cfg.DiskProbeInterval = time.Hour
		cfg.DataDirDiskSpaceFn = func() (uint64, uint64, bool) {
			return disk.free.Load(), reopenTestDiskBytes, true
		}
	})
	id := cc.nodeOrder[0]
	n := cc.nodes[id]
	sid := cc.coord.Table().QueueShardIDs[0]

	n.QueueGroup(sid).rt.RecordEngineOpError(syscall.ENOSPC)

	// Hold reconcileRunning=true to simulate an in-flight reconcile collision.
	n.reconcileRunning.Store(true)
	defer n.reconcileRunning.Store(false)

	// First probe transitions to waiting, sets due=true, and initializes backoff.
	n.reopenFullDiskQueueGroups()
	n.mu.RLock()
	r := n.queueReopens[sid]
	require.NotNil(t, r)
	require.True(t, r.due)
	require.Equal(t, minQueueReopenBackoff, r.backoff)
	n.mu.RUnlock()

	// Subsequent probes after nextMono while r.due is still true must NOT double backoff.
	for range 5 {
		n.mu.Lock()
		r.nextMono = n.clock.MonoNow() - time.Second
		n.mu.Unlock()
		n.reopenFullDiskQueueGroups()
		n.mu.RLock()
		require.True(t, r.due)
		require.Equal(t, minQueueReopenBackoff, r.backoff, "r.backoff must not double while r.due is already true")
		n.mu.RUnlock()
	}

	// Same check for the unmounted-shard loop (loop 2) when r.due is already true.
	n.mu.RLock()
	ms := n.replicas[sid]
	n.mu.RUnlock()
	n.unmountShard(ms, false)
	n.mu.Lock()
	r.state = queueReopenFailed
	r.due = true
	r.backoff = minQueueReopenBackoff
	n.mu.Unlock()
	for range 5 {
		n.mu.Lock()
		r.nextMono = n.clock.MonoNow() - time.Second
		n.mu.Unlock()
		n.reopenFullDiskQueueGroups()
		n.mu.RLock()
		require.True(t, r.due)
		require.Equal(t, minQueueReopenBackoff, r.backoff, "unmounted r.backoff must not double while r.due is already true")
		n.mu.RUnlock()
	}

	// Release reconcileRunning and verify the next probe actually triggers reopen.
	n.reconcileRunning.Store(false)
	n.reopenFullDiskQueueGroups()
	queueTCPWaitUntil(t, 10*time.Second, "group remounts once reconcile is free", func() bool {
		qg := n.QueueGroup(sid)
		return qg != nil && qg.UnhealthyError() == nil
	})
	_ = ctx
}
