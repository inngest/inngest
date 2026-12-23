package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// Test harnesses
// -----------------------------------------------------------------------------

// spyColdLogFile wraps a sys.File and counts Pread calls on sealed segment files.
type spyColdLogFile struct {
	sys.File
	isSeg   bool
	counter *atomic.Uint64
}

func (f *spyColdLogFile) Pread(p []byte, off int64) (int, error) {
	if f.isSeg && f.counter != nil {
		f.counter.Add(1)
	}
	return f.File.Pread(p, off)
}

// spyColdLogFS wraps *sim.SimFS to count Pread calls on seg-*.dat files
// independently of QueueGroup internal metrics.
type spyColdLogFS struct {
	inner     *sim.SimFS
	segPreads *atomic.Uint64
}

func (s *spyColdLogFS) Open(name string) (sys.File, error) {
	f, err := s.inner.Open(name)
	if err != nil {
		return nil, err
	}
	isSeg := strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".dat")
	return &spyColdLogFile{File: f, isSeg: isSeg, counter: s.segPreads}, nil
}

func (s *spyColdLogFS) Remove(name string) error     { return s.inner.Remove(name) }
func (s *spyColdLogFS) Rename(old, new string) error { return s.inner.Rename(old, new) }
func (s *spyColdLogFS) List() ([]string, error)      { return s.inner.List() }
func (s *spyColdLogFS) SyncDir() error               { return s.inner.SyncDir() }

type testQGroupBacking struct {
	walFS            sys.FileStore
	metaFS           sys.FileStore
	pebbleFS         vfs.FS
	coldFSMap        map[partition.PartitionID]sys.FileStore
	coldFSMu         sync.Mutex
	seed             uint64
	requireAlignedIO bool
	segPreads        atomic.Uint64
}

func newTestQGroupBacking(seed uint64) *testQGroupBacking {
	return &testQGroupBacking{
		walFS:     sim.NewSimFS(sim.NewRand(seed + 1)),
		metaFS:    sim.NewSimFS(sim.NewRand(seed + 2)),
		pebbleFS:  vfs.NewMem(),
		coldFSMap: make(map[partition.PartitionID]sys.FileStore),
		seed:      seed,
	}
}

func (b *testQGroupBacking) coldFSFor(partID partition.PartitionID) (sys.FileStore, error) {
	b.coldFSMu.Lock()
	defer b.coldFSMu.Unlock()
	if fs, ok := b.coldFSMap[partID]; ok {
		return fs, nil
	}
	inner := sim.NewSimFS(sim.NewRand(b.seed + 100 + uint64(partID)*17))
	if b.requireAlignedIO {
		inner.SetRequireAlignedIO(coldlog.PageSize)
	}
	fs := &spyColdLogFS{inner: inner, segPreads: &b.segPreads}
	b.coldFSMap[partID] = fs
	return fs, nil
}

type testQGroupNode struct {
	nodeID  string
	groupID uint32
	backing *testQGroupBacking
	wal     *wal.WAL
	wc      *wal.NodeWALCoordinator
	pool    *pebblepool.Pool
	memPool *pebblepool.MemPool
	group   *QueueGroup
	fol     *Follower
}

type testQGroupOpts struct {
	usePebble          bool
	deferEngineApply   bool
	commitTracking     bool
	startFenced        bool
	requireAlignedIO   bool
	initialRole        queueengine.Role
	coldLogSegmentSize uint64
	directColdLeadMS   int64
	hotHeadMaxItems    int
	readyHub           *queueengine.ReadyHub
}

func openTestQGroupNode(
	t *testing.T,
	groupID uint32,
	nodeID string,
	clk sys.Clock,
	backing *testQGroupBacking,
	opts testQGroupOpts,
) *testQGroupNode {
	t.Helper()
	if backing == nil {
		backing = newTestQGroupBacking(uint64(groupID)*1000 + uint64(len(nodeID))*37 + 7)
	}
	w, err := wal.Open(backing.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)

	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{MaxNodeBytes: 4 << 20})
	require.NoError(t, err)
	cfg := QueueGroupConfig{
		GroupID:            groupID,
		NodeID:             nodeID,
		Clock:              clk,
		WALCoord:           wc,
		WAL:                w,
		MetaFS:             backing.metaFS,
		ColdLogFSFactory:   backing.coldFSFor,
		ColdLogSegmentSize: opts.coldLogSegmentSize,
		DirectColdLeadMS:   opts.directColdLeadMS,
		HotHeadMaxItems:    opts.hotHeadMaxItems,
		DeferEngineApply:   opts.deferEngineApply,
		CommitTracking:     opts.commitTracking,
		StartFenced:        opts.startFenced,
		InitialRole:        opts.initialRole,
		ReadyHub:           opts.readyHub,
		ArenaBudget:        queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{TotalBytes: 64 << 20}),
		ReadBufferPool:     readPool,
	}

	var (
		pool    *pebblepool.Pool
		memPool *pebblepool.MemPool
	)
	if opts.usePebble {
		pool, err = pebblepool.Open(pebblepool.PoolConfig{
			Dir:           fmt.Sprintf("qpool-%s-%d", nodeID, groupID),
			FS:            backing.pebbleFS,
			Class:         pebblepool.ClassQueue,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		cfg.PebbleDB = pool.DBForGroup(groupID)
		cfg.PebbleFS = backing.pebbleFS
		cfg.SnapshotDir = fmt.Sprintf("shard-%d/queue", groupID)
	} else {
		memPool, err = pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		cfg.MemDB = memPool.DBForGroup(groupID)
	}

	g, err := OpenQueueGroup(cfg)
	require.NoError(t, err)

	return &testQGroupNode{
		nodeID:  nodeID,
		groupID: groupID,
		backing: backing,
		wal:     w,
		wc:      wc,
		pool:    pool,
		memPool: memPool,
		group:   g,
	}
}

func (n *testQGroupNode) close() {
	if n == nil {
		return
	}
	if n.group != nil {
		_ = n.group.Close()
		n.group = nil
	}
	if n.wc != nil {
		_ = n.wc.Close()
		n.wc = nil
	}
	if n.wal != nil {
		_ = n.wal.Close()
		n.wal = nil
	}
	if n.pool != nil {
		_ = n.pool.Close()
		n.pool = nil
	}
	if n.memPool != nil {
		_ = n.memPool.Close()
		n.memPool = nil
	}
}

type testRF3QueueGroup struct {
	t       *testing.T
	groupID uint32
	clk     sys.Clock
	mt      *MemTransport
	nodes   []*testQGroupNode
	primary int
	term    uint64
	rep     *Replicator
	tail    *Tail

	gateMu sync.Mutex
	gateCh chan struct{}
}

func newTestRF3QueueGroup(
	t *testing.T,
	groupID uint32,
	clk sys.Clock,
	opts testQGroupOpts,
	seedBase uint64,
) *testRF3QueueGroup {
	t.Helper()
	mt := NewMemTransport(clk)
	nodes := make([]*testQGroupNode, 3)
	for i := range 3 {
		nid := fmt.Sprintf("g%d-n%d", groupID, i+1)
		nOpts := opts
		nOpts.commitTracking = true
		nOpts.startFenced = true
		if i == 0 {
			nOpts.initialRole = queueengine.RolePrimary
		} else {
			nOpts.initialRole = queueengine.RoleFollower
		}
		backing := newTestQGroupBacking(seedBase + uint64(i)*100)
		backing.requireAlignedIO = opts.requireAlignedIO
		nodes[i] = openTestQGroupNode(t, groupID, nid, clk, backing, nOpts)
	}

	gate := make(chan struct{})
	close(gate)
	rf3 := &testRF3QueueGroup{
		t:       t,
		groupID: groupID,
		clk:     clk,
		mt:      mt,
		nodes:   nodes,
		primary: 0,
		term:    1,
		gateCh:  gate,
	}
	rf3.startTerm(0, 1)
	t.Cleanup(rf3.close)
	return rf3
}

func (r *testRF3QueueGroup) pauseRepl() {
	r.gateMu.Lock()
	select {
	case <-r.gateCh:
		r.gateCh = make(chan struct{})
	default:
	}
	r.gateMu.Unlock()
}

func (r *testRF3QueueGroup) resumeRepl() {
	r.gateMu.Lock()
	select {
	case <-r.gateCh:
	default:
		close(r.gateCh)
	}
	r.gateMu.Unlock()
}

func (r *testRF3QueueGroup) startTerm(primaryIdx int, term uint64) {
	r.t.Helper()
	if r.rep != nil {
		r.rep.Stop()
		r.rep = nil
	}
	r.primary = primaryIdx
	r.term = term

	replicas := make([]string, len(r.nodes))
	for i, n := range r.nodes {
		replicas[i] = n.nodeID
	}

	pri := r.nodes[primaryIdx]
	for i, n := range r.nodes {
		if i == primaryIdx {
			n.group.SetReplicationHook(nil)
			n.group.SetReadCommitWaiter(nil)
			continue
		}
		n.group.SetReplicationHook(nil)
		n.group.SetReadCommitWaiter(nil)
		n.group.OnSteppedDown()
		// Mirror Replica: unfence follower with its own durable walTerm so WALState
		// preserves the term of already-durable records, and inform Follower of the
		// new membership (epoch, term).
		walTerm, _, _, _ := n.group.WALState()
		if n.group.IsFenced() {
			n.group.UnfenceFollower(walTerm)
		}
		if n.fol == nil {
			fol := NewFollower(n.group.ShardID(), n.group, r.clk)
			fol.SetWAL(n.wal)
			n.fol = fol
		} else {
			n.fol.SyncFromStore()
		}
		n.fol.UpdateMembership(term, term)
		node := n
		r.mt.Register(node.nodeID+":9000", func(reqCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			r.gateMu.Lock()
			ch := r.gateCh
			r.gateMu.Unlock()
			select {
			case <-ch:
			case <-reqCtx.Done():
				return 0, nil, reqCtx.Err()
			}
			if msgID != MsgReplBatch {
				return 0, nil, fmt.Errorf("unexpected msg %d", msgID)
			}
			batch, err := DecodeReplBatch(payload)
			if err != nil {
				return 0, nil, err
			}
			ack := node.fol.HandleBatch(batch)
			return MsgReplAck, EncodeReplAck(ack), nil
		})
	}

	// Promote primary and append term barrier.
	_, preBarrierLSN, _, _ := pri.group.WALState()
	pri.group.Unfence(term)
	pri.group.OnBecamePrimary()
	bLSN, err := pri.group.AppendTermBarrier(term)
	require.NoError(r.t, err)

	tail := NewTail(4<<20, 4096)
	_, _, stagedLSN, _ := pri.group.WALState()
	if stagedLSN > 0 {
		err = pri.wal.ReplayShardRange(pri.group.ShardID(), 1, stagedLSN, func(rec wal.Record) error {
			tail.Append(rec)
			return nil
		})
		require.NoError(r.t, err)
	}
	r.tail = tail

	rep := NewReplicator(ReplicatorConfig{
		ShardID:     pri.group.ShardID(),
		NodeID:      pri.nodeID,
		Epoch:       term,
		Term:        term,
		BaseLSN:     preBarrierLSN,
		BarrierLSN:  bLSN,
		Replicas:    replicas,
		InSync:      replicas,
		Clock:       r.clk,
		Transport:   r.mt.Client(pri.nodeID + ":9000"),
		Tail:        tail,
		WAL:         pri.wal,
		ResolveAddr: func(id string) string { return id + ":9000" },
		AckTimeout:  5 * time.Second,
		OnCommitted: func(lsn uint64) {
			pri.group.SetCommittedLSN(lsn)
		},
	})
	rep.SetHeadLSN(bLSN)
	pri.group.SetReplicationHook(rep)
	pri.group.SetReadCommitWaiter(rep.WaitCommitted)
	r.rep = rep

	// Wait for term barrier to quorum-commit and replicate to all followers.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(r.t, rep.WaitCommitted(ctx, bLSN))
	r.waitFollowersCaughtUp(ctx, bLSN)
}

func (r *testRF3QueueGroup) primaryNode() *testQGroupNode {
	return r.nodes[r.primary]
}

func (r *testRF3QueueGroup) followerNodes() []*testQGroupNode {
	out := make([]*testQGroupNode, 0, len(r.nodes)-1)
	for i, n := range r.nodes {
		if i != r.primary {
			out = append(out, n)
		}
	}
	return out
}

func (r *testRF3QueueGroup) waitFollowersCaughtUp(ctx context.Context, targetLSN uint64) {
	r.t.Helper()
	require.Eventually(r.t, func() bool {
		if ctx.Err() != nil {
			return false
		}
		for _, f := range r.followerNodes() {
			if f.group.DurableLSN() < targetLSN || f.group.CommittedLSN() < targetLSN {
				return false
			}
			_ = f.group.FlushPendingReplicatedContext(ctx)
			if f.group.EngineAppliedLSN() < targetLSN {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond, "followers did not catch up to LSN %d", targetLSN)
}

func (r *testRF3QueueGroup) flushAll(ctx context.Context) {
	r.t.Helper()
	pri := r.primaryNode()
	commitLSN := pri.group.CommittedLSN()
	if commitLSN > 0 {
		require.NoError(r.t, pri.wal.PersistCommittedLSN(pri.group.ShardID(), commitLSN))
		pri.group.OnCommitPersisted(commitLSN)
		require.NoError(r.t, pri.group.FlushPendingReplicatedContext(ctx))
		r.waitFollowersCaughtUp(ctx, commitLSN)
	}
}

func (r *testRF3QueueGroup) failoverTo(newPrimaryIdx int) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.flushAll(ctx)

	oldPri := r.primaryNode()
	if r.rep != nil {
		r.rep.Stop()
		r.rep = nil
	}
	oldPri.group.SetReplicationHook(nil)
	oldPri.group.SetReadCommitWaiter(nil)
	_, _, _, err := oldPri.group.Fence()
	require.NoError(r.t, err)
	oldPri.group.OnSteppedDown()

	newPri := r.nodes[newPrimaryIdx]
	_, _, _, err = newPri.group.Fence()
	require.NoError(r.t, err)
	r.startTerm(newPrimaryIdx, r.term+1)
}

func (r *testRF3QueueGroup) syncTable(tbl *Table) {
	r.t.Helper()
	for _, n := range r.nodes {
		require.NoError(r.t, n.group.SyncPartitionsFromTable(tbl))
	}
}

func (r *testRF3QueueGroup) markCPActivated(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	for _, n := range r.nodes {
		n.group.MarkCPActivated(partID, epoch)
	}
}

func (r *testRF3QueueGroup) close() {
	r.resumeRepl()
	if r.rep != nil {
		r.rep.Stop()
		r.rep = nil
	}
	for _, n := range r.nodes {
		n.close()
	}
}

func makeQueueGroupTestTable(groupID uint32, primaryID string, replicas []string, parts map[partition.PartitionID]partition.OwnershipEpoch, activated bool) *Table {
	tbl := NewTable()
	tbl.Version = 1
	tbl.RF = len(replicas)
	tbl.Shards[groupID] = ShardRow{
		ShardID:          groupID,
		Kind:             ShardKindQueue,
		Primary:          primaryID,
		Replicas:         replicas,
		InSync:           replicas,
		Term:             1,
		MinCommittedTerm: 1,
		Epoch:            1,
	}
	tbl.QueueShardIDs = []uint32{groupID}
	tbl.Partitions = make(map[partition.PartitionID]PartitionRow, len(parts))
	for pid, ep := range parts {
		tbl.Partitions[pid] = PartitionRow{
			PartitionID:    pid,
			Kind:           ShardKindQueue,
			OwnerGroupID:   groupID,
			OwnershipEpoch: ep,
			OwnerActivated: activated,
		}
	}
	return tbl
}

func makeTestPtr(tenantByte byte, scopeByte byte) stqueue.PointerKey {
	var p stqueue.PointerKey
	p.Scope.L1[0] = tenantByte
	p.Scope.L2[0] = scopeByte
	p.BucketVer = 1
	p.BucketID = uint64(tenantByte)<<8 | uint64(scopeByte)
	p.KeyHash = uint64(tenantByte)*31 + uint64(scopeByte)
	return p
}

func makeTestGroup(b byte) [16]byte {
	var g [16]byte
	g[0] = b
	g[15] = 0xAA
	return g
}

func makeTestEnqueueReq(ptr stqueue.PointerKey, id string, atMS int64, payload []byte) stqueue.EnqueueReq {
	return stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(id),
		GroupID: makeTestGroup(ptr.Scope.L1[0]),
		AtMS:    atMS,
		Payload: payload,
	}
}

// -----------------------------------------------------------------------------
// Test 1: Multi-partition RF3 Replication & Zero Follower Cold Hydration
// -----------------------------------------------------------------------------

func TestQueueGroupRF3ReplicationAndZeroFollowerHydration(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			hub := queueengine.NewReadyHub(clk, 16, 1024)

			rf3 := newTestRF3QueueGroup(t, 100, clk, testQGroupOpts{
				usePebble:        usePebble,
				directColdLeadMS: 60_000,
				hotHeadMaxItems:  4,
				readyHub:         hub,
			}, 1000)

			const (
				part1 partition.PartitionID    = 1
				part2 partition.PartitionID    = 2
				ep1   partition.OwnershipEpoch = 1
			)

			// Initialize both partitions via replicated control ops and activate in CP table.
			pri := rf3.primaryNode().group
			for _, pid := range []partition.PartitionID{part1, part2} {
				require.NoError(t, pri.InitPartition(ctx, pid, ep1))
			}
			rf3.markCPActivated(part1, ep1)
			rf3.markCPActivated(part2, ep1)
			rf3.flushAll(ctx)

			ptr1 := makeTestPtr(1, 1)
			ptr2 := makeTestPtr(2, 1)
			nowMS := clk.NowMS()
			farFutureMS := nowMS + 5*60_000 // > 60s direct-to-cold threshold

			// Enqueue hot items + far-future direct-to-cold items on both partitions.
			hotPayload1 := []byte("part1-hot-payload-1")
			hotPayload2 := []byte("part1-hot-payload-2")
			hotPayload3 := []byte("part1-hot-payload-3")
			coldPayload1 := bytes.Repeat([]byte("COLD-P1-A-"), 64)
			coldPayload2 := bytes.Repeat([]byte("COLD-P1-B-"), 64)
			p2ColdPayload := bytes.Repeat([]byte("COLD-P2-X-"), 64)

			r1, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptr1, "p1-hot-1", nowMS-3, hotPayload1))
			require.NoError(t, err)
			r2, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptr1, "p1-hot-2", nowMS-2, hotPayload2))
			require.NoError(t, err)
			r3, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptr1, "p1-hot-3", nowMS-1, hotPayload3))
			require.NoError(t, err)
			require.NotEqual(t, r1.ItemKey, r2.ItemKey)

			batchResps, err := pri.EnqueueBatch(ctx, part1, ep1, []stqueue.EnqueueReq{
				makeTestEnqueueReq(ptr1, "p1-cold-1", farFutureMS, coldPayload1),
				makeTestEnqueueReq(ptr1, "p1-cold-2", farFutureMS+10, coldPayload2),
			})
			require.NoError(t, err)
			require.Len(t, batchResps, 2)

			p2Hot, err := pri.Enqueue(ctx, part2, ep1, makeTestEnqueueReq(ptr2, "p2-hot-1", nowMS, []byte("part2-hot-1")))
			require.NoError(t, err)
			p2Cold, err := pri.Enqueue(ctx, part2, ep1, makeTestEnqueueReq(ptr2, "p2-cold-1", farFutureMS, p2ColdPayload))
			require.NoError(t, err)
			require.NotZero(t, p2Hot.Seq)
			require.NotZero(t, p2Cold.Seq)

			// Exercise provisional claim -> confirm -> extend -> requeue -> ack -> commit-lease -> cancel.
			provClaim, err := pri.ClaimBatch(ctx, part1, ep1, queueengine.ClaimBatchReq{
				Pointer:     ptr1,
				MaxItems:    1,
				LeaseTTLMS:  30_000,
				Provisional: true,
				ClientID:    "worker-1",
			})
			require.NoError(t, err)
			require.Len(t, provClaim.Items, 1)
			require.True(t, provClaim.Items[0].Provisional)
			require.Equal(t, hotPayload1, provClaim.Items[0].Payload)

			confResp, err := pri.ConfirmLease(ctx, part1, ep1, queueengine.ConfirmLeaseReq{
				ItemKey:    provClaim.Items[0].ItemKey,
				Token:      provClaim.Items[0].Token,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-1",
			})
			require.NoError(t, err)

			require.NoError(t, pri.ExtendLease(ctx, part1, ep1, queueengine.ExtendLeaseReq{
				ItemKey:       provClaim.Items[0].ItemKey,
				Token:         confResp.Token,
				NewLeaseTTLMS: 60_000,
				ClientID:      "worker-1",
			}))

			require.NoError(t, pri.Requeue(ctx, part1, ep1, queueengine.RequeueReq{
				ItemKey:  provClaim.Items[0].ItemKey,
				Token:    confResp.Token,
				NewAtMS:  nowMS + 100,
				ClientID: "worker-1",
			}))

			// Claim p1-hot-2 with confirmed lease and CommitLease (ack + enqueue follow-up).
			claim2, err := pri.ClaimBatch(ctx, part1, ep1, queueengine.ClaimBatchReq{
				Pointer:    ptr1,
				MaxItems:   1,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-2",
			})
			require.NoError(t, err)
			require.Len(t, claim2.Items, 1)
			require.Equal(t, r2.ItemKey, claim2.Items[0].ItemKey)

			followUpPayload := []byte("commit-lease-followup")
			followResps, err := pri.CommitLease(ctx, part1, ep1, queueengine.CommitLeaseReq{
				Ack: queueengine.AckLeaseReq{
					ItemKey:  claim2.Items[0].ItemKey,
					Token:    claim2.Items[0].Token,
					ClientID: "worker-2",
				},
				Next: []stqueue.EnqueueReq{
					makeTestEnqueueReq(ptr1, "p1-followup", nowMS+200, followUpPayload),
				},
			})
			require.NoError(t, err)
			require.Len(t, followResps, 1)

			// Cancel p1-hot-3.
			require.NoError(t, pri.CancelItem(ctx, part1, ep1, stqueue.CancelItemReq{
				Pointer:    ptr1,
				ItemIDHash: r3.ItemKey,
			}))

			// Seal cold segments on disk and exercise ConfirmLease, ExtendLease,
			// Requeue, CommitLease, and CancelItem on sealed cold items on part2.
			ptrColdOps := makeTestPtr(2, 9)
			coldOpsBatch, err := pri.EnqueueBatch(ctx, part2, ep1, []stqueue.EnqueueReq{
				makeTestEnqueueReq(ptrColdOps, "cold-op-1", farFutureMS+50, bytes.Repeat([]byte("CO1-"), 128)),
				makeTestEnqueueReq(ptrColdOps, "cold-op-2", farFutureMS+51, bytes.Repeat([]byte("CO2-"), 128)),
				makeTestEnqueueReq(ptrColdOps, "cold-op-cancel", farFutureMS+52, bytes.Repeat([]byte("COC-"), 128)),
			})
			require.NoError(t, err)
			require.Len(t, coldOpsBatch, 3)
			rf3.flushAll(ctx)
			_, err = pri.Checkpoint(ctx)
			require.NoError(t, err)
			for _, f := range rf3.followerNodes() {
				_, ferr := f.group.Checkpoint(ctx)
				require.NoError(t, ferr)
			}

			// Cancel sealed cold item cold-op-cancel.
			require.NoError(t, pri.CancelItem(ctx, part2, ep1, stqueue.CancelItemReq{
				Pointer:    ptrColdOps,
				ItemIDHash: coldOpsBatch[2].ItemKey,
			}))

			// Advance clock to farFutureMS so cold items become due, claim p1-cold-1 mid-lease before failover.
			clk.Advance(6 * time.Minute)

			// Exercise provisional claim -> ConfirmLease -> ExtendLease -> Requeue -> CommitLease on sealed cold items.
			coldProv, err := pri.ClaimBatch(ctx, part2, ep1, queueengine.ClaimBatchReq{
				Pointer:     ptrColdOps,
				MaxItems:    1,
				LeaseTTLMS:  30_000,
				Provisional: true,
				ClientID:    "worker-cold-ops",
			})
			require.NoError(t, err)
			require.Len(t, coldProv.Items, 1)
			require.Equal(t, coldOpsBatch[0].ItemKey, coldProv.Items[0].ItemKey)
			coldConf, err := pri.ConfirmLease(ctx, part2, ep1, queueengine.ConfirmLeaseReq{
				ItemKey:    coldProv.Items[0].ItemKey,
				Token:      coldProv.Items[0].Token,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-cold-ops",
			})
			require.NoError(t, err)
			require.NoError(t, pri.ExtendLease(ctx, part2, ep1, queueengine.ExtendLeaseReq{
				ItemKey:       coldProv.Items[0].ItemKey,
				Token:         coldConf.Token,
				NewLeaseTTLMS: 60_000,
				ClientID:      "worker-cold-ops",
			}))
			require.NoError(t, pri.Requeue(ctx, part2, ep1, queueengine.RequeueReq{
				ItemKey:  coldProv.Items[0].ItemKey,
				Token:    coldConf.Token,
				NewAtMS:  clk.NowMS() - 1,
				ClientID: "worker-cold-ops",
			}))
			coldReclaim, err := pri.ClaimBatch(ctx, part2, ep1, queueengine.ClaimBatchReq{
				Pointer:    ptrColdOps,
				MaxItems:   2,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-cold-ops",
			})
			require.NoError(t, err)
			require.Len(t, coldReclaim.Items, 2)
			for _, cit := range coldReclaim.Items {
				_, cerr := pri.CommitLease(ctx, part2, ep1, queueengine.CommitLeaseReq{
					Ack: queueengine.AckLeaseReq{
						ItemKey:  cit.ItemKey,
						Token:    cit.Token,
						ClientID: "worker-cold-ops",
					},
				})
				require.NoError(t, cerr)
			}

			coldClaim, err := pri.ClaimBatch(ctx, part1, ep1, queueengine.ClaimBatchReq{
				Pointer:    ptr1,
				MaxItems:   3, // drains requeued hot-1 + followup + cold-1
				LeaseTTLMS: 60_000,
				ClientID:   "worker-cold",
			})
			require.NoError(t, err)
			require.Len(t, coldClaim.Items, 3)

			var leasedColdItem queueengine.ClaimedItem
			foundCold := false
			for _, it := range coldClaim.Items {
				if it.ItemKey == batchResps[0].ItemKey {
					leasedColdItem = it
					foundCold = true
				} else {
					require.NoError(t, pri.AckLease(ctx, part1, ep1, queueengine.AckLeaseReq{
						ItemKey:  it.ItemKey,
						Token:    it.Token,
						ClientID: "worker-cold",
					}))
				}
			}
			require.True(t, foundCold, "expected p1-cold-1 to be claimed before failover")
			require.Equal(t, coldPayload1, leasedColdItem.Payload)

			// Flush all followers and verify zero follower cold hydration, zero
			// exact-index probes, and zero seg-*.dat disk Preads on followers.
			rf3.flushAll(ctx)
			for _, f := range rf3.followerNodes() {
				require.Equal(t, queueengine.RoleFollower, f.group.Role())
				require.Zero(t, f.group.FollowerColdPayloadReads(), "follower %s must have 0 cold payload reads", f.nodeID)
				require.Zero(t, f.group.FollowerExactIndexProbes(), "follower %s must have 0 exact-index probes", f.nodeID)
				require.Zero(t, f.backing.segPreads.Load(), "follower %s must have 0 seg-*.dat Preads", f.nodeID)
			}

			// Fail over Primary -> Follower 1 mid-lease!
			rf3.failoverTo(1)
			newPri := rf3.primaryNode().group
			require.Equal(t, queueengine.RolePrimary, newPri.Role())

			// Lazy resolution of actively leased cold item on the newly promoted primary.
			gotLeasedPayload, err := newPri.ReadLeasedPayload(ctx, part1, ep1, leasedColdItem.ItemKey)
			require.NoError(t, err)
			require.Equal(t, coldPayload1, gotLeasedPayload)

			// Ack the carried-over lease on new primary.
			require.NoError(t, newPri.AckLease(ctx, part1, ep1, queueengine.AckLeaseReq{
				ItemKey:  leasedColdItem.ItemKey,
				Token:    leasedColdItem.Token,
				ClientID: "worker-cold",
			}))

			// Drain remaining cold item on part1 (p1-cold-2).
			remP1, err := newPri.ClaimBatch(ctx, part1, ep1, queueengine.ClaimBatchReq{
				Pointer:    ptr1,
				MaxItems:   10,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-post-failover",
			})
			require.NoError(t, err)
			require.Len(t, remP1.Items, 1)
			require.Equal(t, batchResps[1].ItemKey, remP1.Items[0].ItemKey)
			require.Equal(t, coldPayload2, remP1.Items[0].Payload)
			require.NoError(t, newPri.AckLease(ctx, part1, ep1, queueengine.AckLeaseReq{
				ItemKey:  remP1.Items[0].ItemKey,
				Token:    remP1.Items[0].Token,
				ClientID: "worker-post-failover",
			}))

			// Drain part2 (p2-hot-1 + p2-cold-1).
			remP2, err := newPri.ClaimBatch(ctx, part2, ep1, queueengine.ClaimBatchReq{
				Pointer:    ptr2,
				MaxItems:   10,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-p2",
			})
			require.NoError(t, err)
			require.Len(t, remP2.Items, 2)
			payloadsP2 := map[stqueue.ItemKey][]byte{}
			for _, it := range remP2.Items {
				payloadsP2[it.ItemKey] = it.Payload
				require.NoError(t, newPri.AckLease(ctx, part2, ep1, queueengine.AckLeaseReq{
					ItemKey:  it.ItemKey,
					Token:    it.Token,
					ClientID: "worker-p2",
				}))
			}
			require.Equal(t, []byte("part2-hot-1"), payloadsP2[p2Hot.ItemKey])
			require.Equal(t, p2ColdPayload, payloadsP2[p2Cold.ItemKey])

			// Verify both partitions are now empty and followers still have zero cold hydration.
			emptyP1, err := newPri.ClaimBatch(ctx, part1, ep1, queueengine.ClaimBatchReq{Pointer: ptr1, MaxItems: 5, LeaseTTLMS: 10_000, ClientID: "check"})
			require.NoError(t, err)
			require.Empty(t, emptyP1.Items)
			emptyP2, err := newPri.ClaimBatch(ctx, part2, ep1, queueengine.ClaimBatchReq{Pointer: ptr2, MaxItems: 5, LeaseTTLMS: 10_000, ClientID: "check"})
			require.NoError(t, err)
			require.Empty(t, emptyP2.Items)

			rf3.flushAll(ctx)
			for _, f := range rf3.followerNodes() {
				require.Zero(t, f.group.FollowerColdPayloadReads(), "follower %s must have 0 cold payload reads after failover", f.nodeID)
				require.Zero(t, f.group.FollowerExactIndexProbes(), "follower %s must have 0 exact-index probes after failover", f.nodeID)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Test 2: Live 7-Step PartitionMove with Multi-Segment coldlog/ Transfer & Resume
// -----------------------------------------------------------------------------

func TestQueueGroupLivePartitionMoveWithColdlogSegments(t *testing.T) {
	for _, usePebble := range []bool{true, false} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))

			opts := testQGroupOpts{
				usePebble:          usePebble,
				requireAlignedIO:   true,
				coldLogSegmentSize: 8 << 10, // small 8 KiB segments so 24 cold items seal multiple segments
				directColdLeadMS:   60_000,
				hotHeadMaxItems:    8,
			}
			srcRF3 := newTestRF3QueueGroup(t, 200, clk, opts, 2000)
			dstRF3 := newTestRF3QueueGroup(t, 201, clk, opts, 3000)

			const (
				partID    partition.PartitionID    = 10
				srcEpoch  partition.OwnershipEpoch = 1
				dstEpoch  partition.OwnershipEpoch = 2
				targetGen uint64                   = 42
			)

			srcPri := srcRF3.primaryNode().group
			dstPri := dstRF3.primaryNode().group

			require.NoError(t, srcPri.InitPartition(ctx, partID, srcEpoch))
			srcRF3.markCPActivated(partID, srcEpoch)
			srcRF3.flushAll(ctx)

			ptr := makeTestPtr(10, 1)
			nowMS := clk.NowMS()
			farFutureMS := nowMS + 10*60_000

			expectedPayloads := make(map[string][]byte)

			// Seed hot items.
			for i := range 5 {
				id := fmt.Sprintf("hot-%02d", i)
				payload := []byte(fmt.Sprintf("hot-payload-%02d", i))
				_, err := srcPri.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, id, nowMS+int64(i), payload))
				require.NoError(t, err)
				expectedPayloads[id] = payload
			}

			// Seed 24 far-future cold items (~2 KiB each = ~48 KiB -> >= 5 sealed coldlog segments).
			for i := range 24 {
				id := fmt.Sprintf("cold-%02d", i)
				payload := bytes.Repeat([]byte(fmt.Sprintf("C%02d-", i)), 512)
				_, err := srcPri.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, id, farFutureMS+int64(i), payload))
				require.NoError(t, err)
				expectedPayloads[id] = payload
			}

			// Flush & checkpoint source so coldlog seals active segments cleanly.
			srcRF3.flushAll(ctx)
			_, err := srcPri.Checkpoint(ctx)
			require.NoError(t, err)

			srcPart := srcPri.partition(partID)
			require.NotNil(t, srcPart)
			srcSegsBefore := srcPart.coldLog.ListSegments()
			require.GreaterOrEqual(t, len(srcSegsBefore), 3, "expected at least 3 sealed coldlog segments")

			// Step 1: Begin streaming snapshot chunks from source with small MaxBytes so we span many chunks.
			readReq := PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: srcEpoch,
				MaxBytes:       4 << 10,
			}
			firstChunk, err := srcPri.ReadPartitionSnapshotChunk(ctx, readReq)
			require.NoError(t, err)
			require.NotZero(t, firstChunk.SnapID)
			require.NotEmpty(t, firstChunk.Entries)

			// Verify movePins pin source segments while read session is open!
			firstSegID := srcSegsBefore[0].SegmentID
			_, err = srcPart.coldLog.MarkEligibleForRecycle(firstSegID)
			require.NoError(t, err)
			recycled, err := srcPart.coldLog.RecycleEligible()
			require.NoError(t, err)
			require.Zero(t, recycled, "pinned segment must not be recycled while move read session is active")

			// Install helper replicating chunks to dst followers before primary commits final chunk.
			replicateChunkToDstFollowers := func(fctx context.Context, freq PartSnapInstallReq) error {
				for _, f := range dstRF3.followerNodes() {
					if _, serr := f.group.StagePartitionSnapshotChunk(fctx, freq); serr != nil {
						return serr
					}
				}
				return nil
			}

			// Install chunk 0 onto dstRF3.
			inst0, err := dstPri.InstallPartitionSnapshotChunkWithFollowers(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: dstEpoch,
				TargetGen:     targetGen,
				SnapID:        firstChunk.SnapID,
				SnapSeq:       firstChunk.SnapSeq,
				ChunkIndex:    0,
				Entries:       firstChunk.Entries,
				Final:         firstChunk.Done,
			}, replicateChunkToDstFollowers)
			require.NoError(t, err)
			require.False(t, inst0.SnapInstalled)

			// Verify idempotent retry of chunk 0 succeeds cleanly (simulating mid-transfer disconnect/retry).
			inst0Retry, err := dstPri.InstallPartitionSnapshotChunkWithFollowers(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: dstEpoch,
				TargetGen:     targetGen,
				SnapID:        firstChunk.SnapID,
				SnapSeq:       firstChunk.SnapSeq,
				ChunkIndex:    0,
				Entries:       firstChunk.Entries,
				Final:         firstChunk.Done,
			}, replicateChunkToDstFollowers)
			require.NoError(t, err)
			require.Equal(t, inst0.DurableSeq, inst0Retry.DurableSeq)

			// Stream remaining chunks, injecting one corrupt CRC chunk mid-stream and resuming cleanly!
			cursor := firstChunk.NextCursor
			done := firstChunk.Done
			chunkIdx := uint64(1)
			testedCorruptChunk := false
			var snapSeq partition.PartitionSeq = firstChunk.SnapSeq

			for !done {
				chunkResp, err := srcPri.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
					PartitionID:    partID,
					OwnershipEpoch: srcEpoch,
					SnapID:         firstChunk.SnapID,
					Cursor:         cursor,
					MaxBytes:       4 << 10,
				})
				require.NoError(t, err)

				// Inject corruption into the first coldlog chunk we see and verify CRC rejection + resumability.
				if !testedCorruptChunk && len(chunkResp.Entries) > 0 && len(chunkResp.Entries[0].Key) > 0 && chunkResp.Entries[0].Key[0] == qSnapSecColdLogSeg {
					testedCorruptChunk = true
					badEntries := make([]PartSnapEntry, len(chunkResp.Entries))
					for i, e := range chunkResp.Entries {
						badVal := append([]byte(nil), e.Value...)
						if len(badVal) > 0 {
							badVal[len(badVal)-1] ^= 0xFF
						}
						badEntries[i] = PartSnapEntry{Key: append([]byte(nil), e.Key...), Value: badVal}
					}
					_, badErr := dstPri.InstallPartitionSnapshotChunkWithFollowers(ctx, PartSnapInstallReq{
						PartitionID:   partID,
						ExpectedEpoch: dstEpoch,
						TargetGen:     targetGen,
						SnapID:        firstChunk.SnapID,
						SnapSeq:       snapSeq,
						ChunkIndex:    chunkIdx,
						Entries:       badEntries,
						Final:         chunkResp.Done,
					}, replicateChunkToDstFollowers)
					require.ErrorIs(t, badErr, ErrInvalidMessage, "corrupt coldlog chunk must be rejected")
				}

				// Now send the valid chunk (simulating reconnect + resume from exact cursor & chunkIdx).
				instResp, err := dstPri.InstallPartitionSnapshotChunkWithFollowers(ctx, PartSnapInstallReq{
					PartitionID:   partID,
					ExpectedEpoch: dstEpoch,
					TargetGen:     targetGen,
					SnapID:        firstChunk.SnapID,
					SnapSeq:       snapSeq,
					ChunkIndex:    chunkIdx,
					Entries:       chunkResp.Entries,
					Final:         chunkResp.Done,
				}, replicateChunkToDstFollowers)
				require.NoError(t, err)

				// Simulate mid-transfer duplicate retry of a coldlog chunk before advancing.
				if !chunkResp.Done && chunkIdx == 3 {
					_, retryErr := dstPri.InstallPartitionSnapshotChunkWithFollowers(ctx, PartSnapInstallReq{
						PartitionID:   partID,
						ExpectedEpoch: dstEpoch,
						TargetGen:     targetGen,
						SnapID:        firstChunk.SnapID,
						SnapSeq:       snapSeq,
						ChunkIndex:    chunkIdx,
						Entries:       chunkResp.Entries,
						Final:         chunkResp.Done,
					}, replicateChunkToDstFollowers)
					require.NoError(t, retryErr)
				}

				if chunkResp.Done {
					require.True(t, instResp.SnapInstalled)
					require.Equal(t, snapSeq, instResp.DurableSeq)
				}
				cursor = chunkResp.NextCursor
				done = chunkResp.Done
				chunkIdx++
			}
			require.True(t, testedCorruptChunk, "must have observed and verified corrupt coldlog chunk rejection")
			srcPri.ClosePartitionSnapshotSession(firstChunk.SnapID)
			// Verify movePins released and firstSegID was physically recycled
			// (either immediately upon movePin.Release() or on RecycleEligible).
			_, err = srcPart.coldLog.RecycleEligible()
			require.NoError(t, err)
			_, segStillExists := srcPart.coldLog.SegmentInfo(firstSegID)
			require.False(t, segStillExists, "eligible segment must be physically deleted once move session closes")
			dstRF3.flushAll(ctx)

			// Verify stale (Epoch, TargetGen) install is rejected.
			_, staleGenErr := dstPri.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: dstEpoch,
				TargetGen:     targetGen - 1,
				SnapID:        99999,
				SnapSeq:       snapSeq,
				Final:         true,
			})
			require.ErrorIs(t, staleGenErr, ErrPartStaleEpoch)

			// Verify destination serves zero reads or writes in StateStaging.
			_, stagingWriteErr := dstPri.Enqueue(ctx, partID, dstEpoch, makeTestEnqueueReq(ptr, "blocked-staging", nowMS, []byte("no")))
			require.ErrorIs(t, stagingWriteErr, ErrPartFutureEpoch)
			_, _, stagingReadErr := dstPri.GetItemPayload(ctx, partID, dstEpoch, ptr, stqueue.HashItemID([]byte("hot-00")))
			require.ErrorIs(t, stagingReadErr, ErrPartFutureEpoch)

			// Step 2: Live writes on source after snapshot cut, then FreezePartition.
			for i := range 3 {
				id := fmt.Sprintf("tail-%02d", i)
				payload := []byte(fmt.Sprintf("tail-payload-%02d", i))
				_, err := srcPri.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, id, nowMS+100+int64(i), payload))
				require.NoError(t, err)
				expectedPayloads[id] = payload
			}
			// Also enqueue a far-future tail item to exercise cold tail replay.
			tailColdPayload := bytes.Repeat([]byte("TAIL-COLD-"), 128)
			_, err = srcPri.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, "tail-cold-00", farFutureMS+500, tailColdPayload))
			require.NoError(t, err)
			expectedPayloads["tail-cold-00"] = tailColdPayload
			srcRF3.flushAll(ctx)

			freezeResp, err := srcPri.FreezePartition(ctx, PartFreezeReq{
				PartitionID:   partID,
				ExpectedEpoch: srcEpoch,
			})
			require.NoError(t, err)
			require.True(t, freezeResp.Committed)
			require.Greater(t, freezeResp.FrozenAtSeq, snapSeq)

			// Verify frozen source rejects both writes and reads with ErrPartFrozen.
			_, frozenWErr := srcPri.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, "after-freeze", nowMS, []byte("x")))
			require.ErrorIs(t, frozenWErr, ErrPartFrozen)
			_, _, frozenRErr := srcPri.GetItemPayload(ctx, partID, srcEpoch, ptr, stqueue.HashItemID([]byte("hot-00")))
			require.ErrorIs(t, frozenRErr, ErrPartFrozen)

			// Step 3: FetchPartitionTail -> InstallPartitionTail.
			afterSeq := snapSeq
			for {
				tailResp, err := srcPri.FetchPartitionTail(ctx, PartTailFetchReq{
					PartitionID:    partID,
					OwnershipEpoch: srcEpoch,
					AfterSeq:       afterSeq,
					MaxBytes:       1 << 20,
				})
				require.NoError(t, err)
				if len(tailResp.Batches) > 0 {
					instTailResp, err := dstPri.InstallPartitionTail(ctx, PartTailInstallReq{
						PartitionID:   partID,
						ExpectedEpoch: dstEpoch,
						TargetGen:     targetGen,
						Batches:       tailResp.Batches,
					})
					require.NoError(t, err)
					afterSeq = instTailResp.DurableSeq
				}
				if afterSeq >= freezeResp.FrozenAtSeq || len(tailResp.Batches) == 0 {
					break
				}
			}
			dstRF3.flushAll(ctx)

			// Step 4: ActivatePartition on destination, verify still gated until CP activation.
			actResp, err := dstPri.ActivatePartition(ctx, PartActivateReq{
				PartitionID: partID,
				Epoch:       dstEpoch,
				TargetGen:   targetGen,
				ExpectedSeq: freezeResp.FrozenAtSeq,
			}, nil)
			require.NoError(t, err)
			require.True(t, actResp.Activated)
			dstRF3.flushAll(ctx)

			// Serve-only-after-OwnerActivated rule: before CP activation, reads and writes must still fail.
			_, preCPWErr := dstPri.Enqueue(ctx, partID, dstEpoch, makeTestEnqueueReq(ptr, "pre-cp", nowMS, []byte("no")))
			require.ErrorIs(t, preCPWErr, ErrPartFutureEpoch)
			_, _, preCPRErr := dstPri.GetItemPayload(ctx, partID, dstEpoch, ptr, stqueue.HashItemID([]byte("hot-00")))
			require.ErrorIs(t, preCPRErr, ErrPartFutureEpoch)

			// Post-activate snapshot install must be rejected.
			_, postActInstallErr := dstPri.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: dstEpoch,
				TargetGen:     targetGen + 1,
				SnapID:        77777,
				SnapSeq:       snapSeq,
				Final:         true,
			})
			require.ErrorIs(t, postActInstallErr, ErrPartStaleEpoch)

			// Publish CP activation -> destination now serves reads and writes!
			dstRF3.markCPActivated(partID, dstEpoch)
			dstRF3.flushAll(ctx)

			// Step 5: ReclaimPartition on source; verify fencing rejects wrong ExpectedLocalEpoch first.
			_, badReclaimErr := srcPri.ReclaimPartition(ctx, PartReclaimReq{
				PartitionID:        partID,
				ReclaimBelowEpoch:  dstEpoch,
				ExpectedLocalEpoch: srcEpoch + 99,
			})
			require.ErrorIs(t, badReclaimErr, ErrPartStaleEpoch)

			recResp, err := srcPri.ReclaimPartition(ctx, PartReclaimReq{
				PartitionID:        partID,
				ReclaimBelowEpoch:  dstEpoch,
				ExpectedLocalEpoch: srcEpoch,
			})
			require.NoError(t, err)
			require.True(t, recResp.Reclaimed)
			srcRF3.flushAll(ctx)

			// Verify source coldlog directory is empty / removed and partition status shows reclaimed.
			srcStatus, err := srcPri.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
			require.NoError(t, err)
			require.True(t, srcStatus.Reclaimed)
			srcColdFS, err := srcRF3.primaryNode().backing.coldFSFor(partID)
			require.NoError(t, err)
			leftoverFiles, err := srcColdFS.List()
			require.NoError(t, err)
			require.Empty(t, leftoverFiles, "reclaimed source coldlog directory must have no leftover files")

			// Verify follower fail-closed check: a fresh group without local snapshot must reject qPartOpSnapInstall with ErrNeedsCatchup.
			missingFolNode := openTestQGroupNode(t, 201, "missing-fol", clk, nil, testQGroupOpts{
				usePebble:      usePebble,
				commitTracking: true,
				initialRole:    queueengine.RoleFollower,
			})
			defer missingFolNode.close()
			_, _, dstStagedLSN, _ := dstPri.WALState()
			var dstWALRecs []wal.Record
			require.NoError(t, dstRF3.primaryNode().wal.ReplayShardRange(dstPri.ShardID(), 1, dstStagedLSN, func(rec wal.Record) error {
				dstWALRecs = append(dstWALRecs, rec)
				return nil
			}))
			err = missingFolNode.group.ApplyReplicatedWithCommit(dstWALRecs, dstPri.CommittedLSN())
			if err == nil {
				err = missingFolNode.group.FlushPendingReplicatedContext(ctx)
			}
			require.ErrorIs(t, err, shard.ErrNeedsCatchup, "follower without local snapshot must fail closed to ErrNeedsCatchup")

			// Exercise group-level FileSnapshotStore catchup onto missingFolNode!
			snapLSN := dstPri.CommittedLSN()
			require.NoError(t, dstPri.FlushForSnapshot(ctx, snapLSN, 0))
			pinID, pinnedLSN, snapFiles, releasePin, err := dstPri.PinSnapshotWithHandle(snapLSN)
			require.NoError(t, err)
			require.GreaterOrEqual(t, pinnedLSN, snapLSN)
			require.NoError(t, missingFolNode.group.WipeForInstall())
			for _, sf := range snapFiles {
				buf := make([]byte, 8<<10)
				var off int64
				for {
					n, rerr := dstPri.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
					if n > 0 {
						require.NoError(t, missingFolNode.group.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
						off += int64(n)
					}
					if rerr != nil {
						break
					}
					if n == 0 {
						break
					}
				}
				require.NoError(t, missingFolNode.group.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
			}
			releasePin()
			term, _, _, prefixHash := dstPri.WALState()
			require.NoError(t, missingFolNode.group.ResetFromSnapshot(term, pinnedLSN, prefixHash))
			catchedPart := missingFolNode.group.Partition(partID)
			require.NotNil(t, catchedPart, "catchup follower must mount partition after group snapshot install")

			// Verify Group 2 (and after failing over to Group 2 Follower 1!) drains 100% of hot + cold + tail items!
			dstRF3.failoverTo(1)
			dstNewPri := dstRF3.primaryNode().group
			dstNewPri.MarkCPActivated(partID, dstEpoch)

			// Advance clock so all far-future cold items become due.
			clk.Advance(15 * time.Minute)

			gotPayloads := make(map[string][]byte)
			for {
				claim, err := dstNewPri.ClaimBatch(ctx, partID, dstEpoch, queueengine.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   10,
					LeaseTTLMS: 30_000,
					ClientID:   "dst-drainer",
				})
				require.NoError(t, err)
				if len(claim.Items) == 0 {
					break
				}
				for _, it := range claim.Items {
					id := string(it.ItemID)
					_, dup := gotPayloads[id]
					require.False(t, dup, "duplicate item %s drained on destination", id)
					gotPayloads[id] = append([]byte(nil), it.Payload...)
					require.NoError(t, dstNewPri.AckLease(ctx, partID, dstEpoch, queueengine.AckLeaseReq{
						ItemKey:  it.ItemKey,
						Token:    it.Token,
						ClientID: "dst-drainer",
					}))
				}
			}
			require.Equal(t, len(expectedPayloads), len(gotPayloads), "all hot, cold, and tail items must arrive with zero loss")
			for id, want := range expectedPayloads {
				require.Equal(t, want, gotPayloads[id], "payload mismatch for item %s", id)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Test 3: Paused Applier (DeferEngineApply=true) + Crash + G1 -> G2 -> G1 Bounce-Back
// -----------------------------------------------------------------------------

func TestQueueGroupDeferApplyCrashAndBounceBack(t *testing.T) {
	for _, usePebble := range []bool{true, false} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
			const partID partition.PartitionID = 7
			const srcOutboxPart partition.PartitionID = 99
			ptr := makeTestPtr(7, 1)

			g1Backing := newTestQGroupBacking(4000)
			g2Backing := newTestQGroupBacking(5000)

			openG := func(groupID uint32, backing *testQGroupBacking, deferApply bool) *testQGroupNode {
				return openTestQGroupNode(t, groupID, fmt.Sprintf("node-%d", groupID), clk, backing, testQGroupOpts{
					usePebble:        usePebble,
					deferEngineApply: deferApply,
					directColdLeadMS: 60_000,
					hotHeadMaxItems:  4,
				})
			}

			// Step 1: Open G1 with DeferEngineApply=true, init partition at epoch 1.
			g1 := openG(301, g1Backing, true)
			require.NoError(t, g1.group.InitPartition(ctx, partID, 1))
			g1.group.MarkCPActivated(partID, 1)
			require.NoError(t, g1.group.FlushPendingReplicatedContext(ctx))

			nowMS := clk.NowMS()
			expected := make(map[string][]byte)

			// Interleave multiple Enqueue writes + DeliverOutbox while DeferEngineApply=true lags behind!
			for i := range 3 {
				id := fmt.Sprintf("e1-direct-%d", i)
				payload := []byte(fmt.Sprintf("direct-payload-%d", i))
				_, err := g1.group.Enqueue(ctx, partID, 1, makeTestEnqueueReq(ptr, id, nowMS+int64(i), payload))
				require.NoError(t, err)
				expected[id] = payload
			}

			obReq1 := makeTestEnqueueReq(ptr, "e1-outbox-1", nowMS+10, []byte("outbox-payload-1"))
			obPayload1, err := EncodeEnqueueOutboxPayload(obReq1)
			require.NoError(t, err)
			obKey1 := outbox.OpKey{SourcePartID: srcOutboxPart, SourceOpID: 1}
			res1, err := g1.group.DeliverOutbox(ctx, partID, 1, outbox.Intent{
				Key:        obKey1,
				DestPartID: partID,
				Kind:       outbox.OpKindEnqueue,
				Payload:    obPayload1,
			})
			require.NoError(t, err)
			require.Equal(t, outbox.DeliveryApplied, res1.Status)
			require.Equal(t, outbox.OutcomeAccepted, res1.Outcome.Code)
			expected["e1-outbox-1"] = []byte("outbox-payload-1")

			// Verify applier genuinely lagged behind CommittedLSN!
			require.Less(t, g1.group.EngineAppliedLSN(), g1.group.CommittedLSN(), "DeferEngineApply must leave EngineAppliedLSN < CommittedLSN")

			// Step 2: Crash G1 (close without flushing apply or checkpointing) and reopen on same WAL/Pebble/ColdLog.
			g1.close()
			g1 = openG(301, g1Backing, true)
			g1.group.MarkCPActivated(partID, 1)

			// Verify WAL replay recovered all items and outbox sparse outcome!
			gotOut, foundOut, err := g1.group.OutboxSparseOutcome(partID, obKey1)
			require.NoError(t, err)
			require.True(t, foundOut)
			require.Equal(t, outbox.OutcomeAccepted, gotOut.Code)

			// Checkpoint G1 and verify WALReclaimFloor is 0 (everything checkpointed).
			_, err = g1.group.Checkpoint(ctx)
			require.NoError(t, err)
			require.Zero(t, g1.group.WALReclaimFloor())

			// Step 3: Move partID G1 (epoch 1) -> G2 (epoch 2).
			g2 := openG(302, g2Backing, true)
			defer g2.close()

			movePartition := func(src, dst *QueueGroup, srcEp, dstEp partition.OwnershipEpoch, tgen uint64) {
				readResp, rerr := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
					PartitionID:    partID,
					OwnershipEpoch: srcEp,
					MaxBytes:       64 << 10,
				})
				require.NoError(t, rerr)
				snapID := readResp.SnapID
				snapSeq := readResp.SnapSeq
				chunkIdx := uint64(0)
				for {
					_, ierr := dst.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
						PartitionID:   partID,
						ExpectedEpoch: dstEp,
						TargetGen:     tgen,
						SnapID:        snapID,
						SnapSeq:       snapSeq,
						ChunkIndex:    chunkIdx,
						Entries:       readResp.Entries,
						Final:         readResp.Done,
					})
					require.NoError(t, ierr)
					if readResp.Done {
						break
					}
					chunkIdx++
					readResp, rerr = src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
						PartitionID:    partID,
						OwnershipEpoch: srcEp,
						SnapID:         snapID,
						Cursor:         readResp.NextCursor,
						MaxBytes:       64 << 10,
					})
					require.NoError(t, rerr)
				}
				src.ClosePartitionSnapshotSession(snapID)

				fResp, ferr := src.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: srcEp})
				require.NoError(t, ferr)
				require.True(t, fResp.Committed)

				if fResp.FrozenAtSeq > snapSeq {
					afterSeq := snapSeq
					for {
						tResp, terr := src.FetchPartitionTail(ctx, PartTailFetchReq{
							PartitionID:    partID,
							OwnershipEpoch: srcEp,
							AfterSeq:       afterSeq,
							MaxBytes:       1 << 20,
						})
						require.NoError(t, terr)
						if len(tResp.Batches) > 0 {
							itResp, iterr := dst.InstallPartitionTail(ctx, PartTailInstallReq{
								PartitionID:   partID,
								ExpectedEpoch: dstEp,
								TargetGen:     tgen,
								Batches:       tResp.Batches,
							})
							require.NoError(t, iterr)
							afterSeq = itResp.DurableSeq
						}
						if afterSeq >= fResp.FrozenAtSeq || len(tResp.Batches) == 0 {
							break
						}
					}
				}

				_, aerr := dst.ActivatePartition(ctx, PartActivateReq{
					PartitionID: partID,
					Epoch:       dstEp,
					TargetGen:   tgen,
					ExpectedSeq: fResp.FrozenAtSeq,
				}, nil)
				require.NoError(t, aerr)
				dst.MarkCPActivated(partID, dstEp)
				require.NoError(t, dst.FlushPendingReplicatedContext(ctx))

				_, rcErr := src.ReclaimPartition(ctx, PartReclaimReq{
					PartitionID:        partID,
					ReclaimBelowEpoch:  dstEp,
					ExpectedLocalEpoch: srcEp,
				})
				require.NoError(t, rcErr)
				require.NoError(t, src.FlushPendingReplicatedContext(ctx))
			}

			movePartition(g1.group, g2.group, 1, 2, 10)

			// Write epoch 2 items on G2 (with DeferEngineApply=true!).
			_, err = g2.group.Enqueue(ctx, partID, 2, makeTestEnqueueReq(ptr, "e2-item-1", nowMS+20, []byte("epoch2-payload")))
			require.NoError(t, err)
			expected["e2-item-1"] = []byte("epoch2-payload")

			// Step 4: Bounce-back G2 (epoch 2) -> G1 (epoch 3)!
			movePartition(g2.group, g1.group, 2, 3, 20)

			// Write epoch 3 item on G1 while DeferEngineApply=true lags behind!
			_, err = g1.group.Enqueue(ctx, partID, 3, makeTestEnqueueReq(ptr, "e3-item-1", nowMS+30, []byte("epoch3-payload")))
			require.NoError(t, err)
			expected["e3-item-1"] = []byte("epoch3-payload")

			// Record watermarks before crash.
			stBeforeCrash, err := g1.group.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
			require.NoError(t, err)
			require.Equal(t, partition.OwnershipEpoch(3), stBeforeCrash.LocalEpoch)
			appliedBeforeCrash := stBeforeCrash.DurableSeq

			// Crash G1 & reopen: shared WAL still has old epoch-1 records!
			// Reopening must skip stale epoch-1 records, replay epoch-3 records, and never roll back watermarks.
			g1.close()
			g1 = openG(301, g1Backing, true)
			defer g1.close()
			g1.group.MarkCPActivated(partID, 3)

			stAfterCrash, err := g1.group.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
			require.NoError(t, err)
			require.Equal(t, partition.OwnershipEpoch(3), stAfterCrash.LocalEpoch)
			require.GreaterOrEqual(t, stAfterCrash.DurableSeq, appliedBeforeCrash, "watermarks must never roll back on bounce-back crash replay")

			// Drain all items from G1 at epoch 3 and verify exact parity!
			clk.Advance(time.Second)
			got := make(map[string][]byte)
			for {
				claim, err := g1.group.ClaimBatch(ctx, partID, 3, queueengine.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   10,
					LeaseTTLMS: 30_000,
					ClientID:   "bounce-drainer",
				})
				require.NoError(t, err)
				if len(claim.Items) == 0 {
					break
				}
				for _, it := range claim.Items {
					id := string(it.ItemID)
					_, dup := got[id]
					require.False(t, dup, "duplicate item %s after bounce-back crash", id)
					got[id] = append([]byte(nil), it.Payload...)
					require.NoError(t, g1.group.AckLease(ctx, partID, 3, queueengine.AckLeaseReq{
						ItemKey:  it.ItemKey,
						Token:    it.Token,
						ClientID: "bounce-drainer",
					}))
				}
			}
			require.Equal(t, expected, got)
		})
	}
}

// -----------------------------------------------------------------------------
// Test 4: End-to-End outbox.Dest (OpKindEnqueue) + Dedup + Retire + Live Move
// -----------------------------------------------------------------------------

func TestQueueGroupOutboxDestAndMove(t *testing.T) {
	for _, usePebble := range []bool{true, false} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))

			const (
				destPartID partition.PartitionID    = 21
				srcPartID  partition.PartitionID    = 55
				ep1        partition.OwnershipEpoch = 1
				ep2        partition.OwnershipEpoch = 2
				customKind outbox.OpKind            = 77
			)

			g1 := openTestQGroupNode(t, 401, "g1-n1", clk, nil, testQGroupOpts{
				usePebble:        usePebble,
				deferEngineApply: true,
			})
			defer g1.close()

			g2 := openTestQGroupNode(t, 402, "g2-n1", clk, nil, testQGroupOpts{
				usePebble:        usePebble,
				deferEngineApply: true,
			})
			defer g2.close()

			// Register a custom handler counter to verify custom registration + single-execution semantics.
			var customRuns atomic.Int64
			require.NoError(t, g1.group.RegisterOutboxHandler(customKind, func(hctx context.Context, _ outbox.Txn, _ partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
				customRuns.Add(1)
				req, err := DecodeEnqueueOutboxPayload(intent.Payload)
				if err != nil {
					return outbox.Rejected(OutboxReasonInvalidEnqueueReq, nil), nil
				}
				ik := stqueue.HashItemID(req.ItemID)
				AppendOutboxQueueOp(hctx, buildQueueWALEnqueueOp(req, ik, clk.NowMS()))
				return outbox.Accepted(nil), nil
			}))

			require.NoError(t, g1.group.InitPartition(ctx, destPartID, ep1))
			g1.group.MarkCPActivated(destPartID, ep1)
			require.NoError(t, g1.group.FlushPendingReplicatedContext(ctx))

			ptr := makeTestPtr(21, 1)
			nowMS := clk.NowMS()

			// Intent 1: OpKindEnqueue delivered twice inside the DeferEngineApply=true window!
			req1 := makeTestEnqueueReq(ptr, "ob-item-1", nowMS, []byte("outbox-enqueue-1"))
			raw1, err := EncodeEnqueueOutboxPayload(req1)
			require.NoError(t, err)
			key1 := outbox.OpKey{SourcePartID: srcPartID, SourceOpID: 10}
			intent1 := outbox.Intent{
				Key:        key1,
				DestPartID: destPartID,
				Kind:       outbox.OpKindEnqueue,
				Payload:    raw1,
			}

			res1a, err := g1.group.DeliverOutbox(ctx, destPartID, ep1, intent1)
			require.NoError(t, err)
			require.Equal(t, outbox.DeliveryApplied, res1a.Status)
			require.Equal(t, outbox.OutcomeAccepted, res1a.Outcome.Code)

			// Verify apply has NOT flushed yet, then deliver identical duplicate inside deferred window!
			require.Less(t, g1.group.EngineAppliedLSN(), g1.group.CommittedLSN())

			res1b, err := g1.group.DeliverOutbox(ctx, destPartID, ep1, intent1)
			require.NoError(t, err)
			require.Equal(t, outbox.DeliveryCachedOutcome, res1b.Status, "duplicate inside deferred window must hit StagingQueue RYOW cache")
			require.Equal(t, outbox.OutcomeAccepted, res1b.Outcome.Code)

			// Intent 2: customKind delivered twice inside deferred window; handler runs once.
			req2 := makeTestEnqueueReq(ptr, "ob-item-2", nowMS+1, []byte("outbox-custom-2"))
			raw2, err := EncodeEnqueueOutboxPayload(req2)
			require.NoError(t, err)
			key2 := outbox.OpKey{SourcePartID: srcPartID, SourceOpID: 20}
			intent2 := outbox.Intent{
				Key:        key2,
				DestPartID: destPartID,
				Kind:       customKind,
				Payload:    raw2,
			}
			res2a, err := g1.group.DeliverOutbox(ctx, destPartID, ep1, intent2)
			require.NoError(t, err)
			require.Equal(t, outbox.DeliveryApplied, res2a.Status)
			res2b, err := g1.group.DeliverOutbox(ctx, destPartID, ep1, intent2)
			require.NoError(t, err)
			require.Equal(t, outbox.DeliveryCachedOutcome, res2b.Status)
			require.Equal(t, int64(1), customRuns.Load(), "handler must run strictly ONCE even across deferred retries")

			// Intent 3: malformed payload -> OutcomeRejected, no item enqueued.
			key3 := outbox.OpKey{SourcePartID: srcPartID, SourceOpID: 30}
			res3, err := g1.group.DeliverOutbox(ctx, destPartID, ep1, outbox.Intent{
				Key:        key3,
				DestPartID: destPartID,
				Kind:       outbox.OpKindEnqueue,
				Payload:    []byte("corrupt-payload"),
			})
			require.NoError(t, err)
			require.Equal(t, outbox.DeliveryApplied, res3.Status)
			require.Equal(t, outbox.OutcomeRejected, res3.Outcome.Code)
			require.Equal(t, OutboxReasonInvalidEnqueueReq, res3.Outcome.Reason)

			// Move destPartID from G1 -> G2 mid-flight!
			readResp, err := g1.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    destPartID,
				OwnershipEpoch: ep1,
				MaxBytes:       64 << 10,
			})
			require.NoError(t, err)
			snapID := readResp.SnapID
			snapSeq := readResp.SnapSeq
			chunkIdx := uint64(0)
			for {
				_, ierr := g2.group.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
					PartitionID:   destPartID,
					ExpectedEpoch: ep2,
					TargetGen:     5,
					SnapID:        snapID,
					SnapSeq:       snapSeq,
					ChunkIndex:    chunkIdx,
					Entries:       readResp.Entries,
					Final:         readResp.Done,
				})
				require.NoError(t, ierr)
				if readResp.Done {
					break
				}
				chunkIdx++
				readResp, err = g1.group.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
					PartitionID:    destPartID,
					OwnershipEpoch: ep1,
					SnapID:         snapID,
					Cursor:         readResp.NextCursor,
					MaxBytes:       64 << 10,
				})
				require.NoError(t, err)
			}
			g1.group.ClosePartitionSnapshotSession(snapID)

			fResp, err := g1.group.FreezePartition(ctx, PartFreezeReq{PartitionID: destPartID, ExpectedEpoch: ep1})
			require.NoError(t, err)
			require.True(t, fResp.Committed)

			_, err = g2.group.ActivatePartition(ctx, PartActivateReq{
				PartitionID: destPartID,
				Epoch:       ep2,
				TargetGen:   5,
				ExpectedSeq: fResp.FrozenAtSeq,
			}, nil)
			require.NoError(t, err)
			g2.group.MarkCPActivated(destPartID, ep2)
			require.NoError(t, g2.group.FlushPendingReplicatedContext(ctx))

			// Retry already-delivered key1 on G2 -> returns cached OutcomeAccepted without duplicating item!
			res1AfterMove, err := g2.group.DeliverOutbox(ctx, destPartID, ep2, intent1)
			require.NoError(t, err)
			require.Equal(t, outbox.DeliveryCachedOutcome, res1AfterMove.Status, "outbox sparse outcome must travel with snapshot across live move")
			require.Equal(t, outbox.OutcomeAccepted, res1AfterMove.Outcome.Code)

			// Call RetireOutbox on G2 through SourceOpID=30 -> prunes sparse outcomes and advances RetiredThrough!
			retireRes, err := g2.group.RetireOutbox(ctx, destPartID, ep2, srcPartID, 30, 100)
			require.NoError(t, err)
			require.Equal(t, partition.PartitionSeq(30), retireRes.AppliedThrough)
			require.False(t, retireRes.HasMore)

			require.NoError(t, g2.group.FlushPendingReplicatedContext(ctx))
			rt, err := g2.group.OutboxRetiredThrough(destPartID, srcPartID)
			require.NoError(t, err)
			require.Equal(t, partition.PartitionSeq(30), rt)

			// Sparse outcome for key1 was pruned by RetireOutbox.
			_, stillThere, err := g2.group.OutboxSparseOutcome(destPartID, key1)
			require.NoError(t, err)
			require.False(t, stillThere, "retired sparse outcome should be pruned")

			// Delayed duplicate of key1 on G2 now returns DeliveryAlreadyRetired!
			res1Retired, err := g2.group.DeliverOutbox(ctx, destPartID, ep2, intent1)
			require.NoError(t, err)
			require.Equal(t, outbox.DeliveryAlreadyRetired, res1Retired.Status)

			// Claim all items on G2: expect ob-item-1 and ob-item-2 (zero duplicates, zero rejected items).
			clk.Advance(time.Second)
			claim, err := g2.group.ClaimBatch(ctx, destPartID, ep2, queueengine.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   10,
				LeaseTTLMS: 30_000,
				ClientID:   "outbox-drainer",
			})
			require.NoError(t, err)
			require.Len(t, claim.Items, 2)
			got := map[string][]byte{}
			for _, it := range claim.Items {
				got[string(it.ItemID)] = it.Payload
			}
			require.Equal(t, []byte("outbox-enqueue-1"), got["ob-item-1"])
			require.Equal(t, []byte("outbox-custom-2"), got["ob-item-2"])

			// Sanity check: unknown OpKind returns error cleanly.
			_, unkErr := g2.group.DeliverOutbox(ctx, destPartID, ep2, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPartID, SourceOpID: 40},
				DestPartID: destPartID,
				Kind:       outbox.OpKind(999),
				Payload:    raw1,
			})
			require.True(t, errors.Is(unkErr, outbox.ErrUnknownOpKind))
		})
	}
}

// -----------------------------------------------------------------------------
// Part C Adversarial Regression Tests
// -----------------------------------------------------------------------------

type rf1CommitHook struct{ g *QueueGroup }

func (h rf1CommitHook) OnMutation(_ context.Context, rec wal.Record) error {
	h.g.SetCommittedLSN(rec.LSN)
	return nil
}

// TestQueueGroupRegression_LiveMoveColdTailLeasesCancelAndCatchup exercises:
//   - Snap P0-1: concurrent writes during ReadPartitionSnapshotChunk(SnapID: 0) atomic cut
//   - Snap P0-2: active leases in tail + TokenEpoch preserved for post-cutover AckLease
//   - Snap P0-3: lazy-canceled sealed cold segment moved without ErrNeedsCatchup
//   - Snap P0-4: Chunk-0 retarget / abort leaves previous staging copy intact
//   - Snap P0-5: group catchup streams SnapshotFamilyAux, recovers from corrupt
//     FinalizeSnapshotFile(Aux), and recovers after crash mid-catchup
func TestQueueGroupRegression_LiveMoveColdTailLeasesCancelAndCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_400_000, 0))

	opts := testQGroupOpts{
		usePebble:          true,
		requireAlignedIO:   true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
		hotHeadMaxItems:    4,
	}
	srcRF3 := newTestRF3QueueGroup(t, 500, clk, opts, 6000)
	dstRF3 := newTestRF3QueueGroup(t, 501, clk, opts, 7000)

	const (
		partID   partition.PartitionID    = 31
		srcEpoch partition.OwnershipEpoch = 1
		dstEpoch partition.OwnershipEpoch = 2
	)
	srcPri := srcRF3.primaryNode().group
	dstPri := dstRF3.primaryNode().group
	require.NoError(t, srcPri.InitPartition(ctx, partID, srcEpoch))
	srcRF3.markCPActivated(partID, srcEpoch)
	srcRF3.flushAll(ctx)

	ptr := makeTestPtr(31, 1)
	nowMS := clk.NowMS()
	farFutureMS := nowMS + 10*60_000

	expected := make(map[string][]byte)

	// Seed a lazy-canceled group in its own sealed cold segment (Snap P0-3).
	cancelGroup := makeTestGroup(0xCC)
	for i := range 6 {
		req := makeTestEnqueueReq(ptr, fmt.Sprintf("cancel-cold-%d", i), farFutureMS+int64(i), bytes.Repeat([]byte("X"), 2048))
		req.GroupID = cancelGroup
		_, err := srcPri.Enqueue(ctx, partID, srcEpoch, req)
		require.NoError(t, err)
	}
	_, err := srcPri.Checkpoint(ctx)
	require.NoError(t, err)
	require.NoError(t, srcPri.CancelGroup(ctx, partID, srcEpoch, stqueue.CancelGroupReq{GroupID: cancelGroup}))

	// Seed live cold items across multiple sealed segments.
	for i := range 12 {
		id := fmt.Sprintf("live-cold-%02d", i)
		payload := bytes.Repeat([]byte(fmt.Sprintf("LC%02d", i)), 512)
		_, err := srcPri.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, id, farFutureMS+100+int64(i), payload))
		require.NoError(t, err)
		expected[id] = payload
	}
	// Seed hot items so we can lease them in the tail window.
	for i := range 4 {
		id := fmt.Sprintf("hot-tail-lease-%d", i)
		payload := []byte(fmt.Sprintf("hot-lease-payload-%d", i))
		_, err := srcPri.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, id, nowMS-10+int64(i), payload))
		require.NoError(t, err)
		expected[id] = payload
	}
	srcRF3.flushAll(ctx)

	// Concurrent writer during ReadPartitionSnapshotChunk(SnapID: 0) (Snap P0-1).
	var writerWG sync.WaitGroup
	var writerMu sync.Mutex
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := range 8 {
			id := fmt.Sprintf("conc-%02d", i)
			payload := []byte(fmt.Sprintf("conc-payload-%02d", i))
			if _, werr := srcPri.Enqueue(ctx, partID, srcEpoch, makeTestEnqueueReq(ptr, id, nowMS-5+int64(i), payload)); werr == nil {
				writerMu.Lock()
				expected[id] = payload
				writerMu.Unlock()
			}
		}
	}()

	// Stream initial snapshot at targetGen = 10 to dstRF3.
	streamSnap := func(tgen uint64) partition.PartitionSeq {
		readResp, rerr := srcPri.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: srcEpoch,
			MaxBytes:       4 << 10,
		})
		require.NoError(t, rerr)
		snapID := readResp.SnapID
		snapSeq := readResp.SnapSeq
		chunkIdx := uint64(0)
		replicateChunk := func(fctx context.Context, freq PartSnapInstallReq) error {
			for _, f := range dstRF3.followerNodes() {
				if _, serr := f.group.StagePartitionSnapshotChunk(fctx, freq); serr != nil {
					return serr
				}
			}
			return nil
		}
		for {
			_, ierr := dstPri.InstallPartitionSnapshotChunkWithFollowers(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: dstEpoch,
				TargetGen:     tgen,
				SnapID:        snapID,
				SnapSeq:       snapSeq,
				ChunkIndex:    chunkIdx,
				Entries:       readResp.Entries,
				Final:         readResp.Done,
			}, replicateChunk)
			require.NoError(t, ierr)
			if readResp.Done {
				break
			}
			chunkIdx++
			readResp, rerr = srcPri.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: srcEpoch,
				SnapID:         snapID,
				Cursor:         readResp.NextCursor,
				MaxBytes:       4 << 10,
			})
			require.NoError(t, rerr)
		}
		srcPri.ClosePartitionSnapshotSession(snapID)
		dstRF3.flushAll(ctx)
		return snapSeq
	}

	snapSeq := streamSnap(10)
	writerWG.Wait()
	srcRF3.flushAll(ctx)

	// Snap P0-4: Start a retarget attempt at targetGen = 11 with chunk 0 only,
	// then abort it by sending a corrupt chunk 1; verify previously installed
	// staging copy at targetGen 10 on dstPri is completely intact!
	readAborted, err := srcPri.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: srcEpoch,
		MaxBytes:       4 << 10,
	})
	require.NoError(t, err)
	if !readAborted.Done {
		_, err = dstPri.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: dstEpoch,
			TargetGen:     11,
			SnapID:        readAborted.SnapID,
			SnapSeq:       readAborted.SnapSeq,
			ChunkIndex:    0,
			Entries:       readAborted.Entries,
			Final:         false,
		})
		require.NoError(t, err)
		// Abort by passing mismatched chunk index -> detaches buffer cleanly.
		_, abortErr := dstPri.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: dstEpoch,
			TargetGen:     11,
			SnapID:        readAborted.SnapID,
			SnapSeq:       readAborted.SnapSeq,
			ChunkIndex:    99,
			Entries:       nil,
			Final:         false,
		})
		require.Error(t, abortErr)
	}
	srcPri.ClosePartitionSnapshotSession(readAborted.SnapID)
	// Previous staging copy must still be mounted and readable by PartitionStatus.
	dstStAfterAbort, err := dstPri.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.True(t, dstStAfterAbort.SnapInstalled)
	require.Equal(t, snapSeq, dstStAfterAbort.DurableSeq)

	// Re-stream cleanly at targetGen = 12 so tail continues from a fresh cut.
	snapSeq = streamSnap(12)

	// Snap P0-2: Take live confirmed leases in the tail window (after snapSeq),
	// extend one, commit-lease one, and leave one actively leased across cutover!
	claimTail, err := srcPri.ClaimBatch(ctx, partID, srcEpoch, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   2,
		LeaseTTLMS: 60_000,
		ClientID:   "tail-worker",
	})
	require.NoError(t, err)
	require.Len(t, claimTail.Items, 2)

	// CommitLease item 0 in the tail (acks item 0 and enqueues follow-up).
	delete(expected, string(claimTail.Items[0].ItemID))
	followPayload := []byte("tail-commit-lease-next")
	_, err = srcPri.CommitLease(ctx, partID, srcEpoch, queueengine.CommitLeaseReq{
		Ack: queueengine.AckLeaseReq{
			ItemKey:  claimTail.Items[0].ItemKey,
			Token:    claimTail.Items[0].Token,
			ClientID: "tail-worker",
		},
		Next: []stqueue.EnqueueReq{
			makeTestEnqueueReq(ptr, "tail-followup", nowMS, followPayload),
		},
	})
	require.NoError(t, err)
	expected["tail-followup"] = followPayload

	// Extend item 1 in the tail and keep its epoch-1 LogicalLeaseToken active!
	carriedLease := claimTail.Items[1]
	require.Equal(t, srcEpoch, carriedLease.Token.OwnershipEpoch)
	require.NoError(t, srcPri.ExtendLease(ctx, partID, srcEpoch, queueengine.ExtendLeaseReq{
		ItemKey:       carriedLease.ItemKey,
		Token:         carriedLease.Token,
		NewLeaseTTLMS: 120_000,
		ClientID:      "tail-worker",
	}))
	srcRF3.flushAll(ctx)

	// Freeze source, transfer tail, activate destination, publish CP activation.
	fResp, err := srcPri.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: srcEpoch})
	require.NoError(t, err)
	require.True(t, fResp.Committed)

	afterSeq := snapSeq
	for afterSeq < fResp.FrozenAtSeq {
		tResp, terr := srcPri.FetchPartitionTail(ctx, PartTailFetchReq{
			PartitionID:    partID,
			OwnershipEpoch: srcEpoch,
			AfterSeq:       afterSeq,
			MaxBytes:       1 << 20,
		})
		require.NoError(t, terr)
		if len(tResp.Batches) == 0 {
			break
		}
		itResp, iterr := dstPri.InstallPartitionTail(ctx, PartTailInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: dstEpoch,
			TargetGen:     12,
			Batches:       tResp.Batches,
		})
		require.NoError(t, iterr)
		afterSeq = itResp.DurableSeq
	}
	dstRF3.flushAll(ctx)

	_, err = dstPri.ActivatePartition(ctx, PartActivateReq{
		PartitionID: partID,
		Epoch:       dstEpoch,
		TargetGen:   12,
		ExpectedSeq: fResp.FrozenAtSeq,
	}, nil)
	require.NoError(t, err)
	dstRF3.markCPActivated(partID, dstEpoch)
	dstRF3.flushAll(ctx)

	// Snap P0-2 verification: Ack the tail-leased item on destination using its
	// epoch-1 LogicalLeaseToken (must succeed because TokenEpoch was preserved)!
	gotCarriedPayload, err := dstPri.ReadLeasedPayload(ctx, partID, dstEpoch, carriedLease.ItemKey)
	require.NoError(t, err)
	require.Equal(t, expected[string(carriedLease.ItemID)], gotCarriedPayload)
	require.NoError(t, dstPri.AckLease(ctx, partID, dstEpoch, queueengine.AckLeaseReq{
		ItemKey:  carriedLease.ItemKey,
		Token:    carriedLease.Token,
		ClientID: "tail-worker",
	}))
	delete(expected, string(carriedLease.ItemID))

	// Snap P0-5: Strengthened group-level FileSnapshotStore catchup:
	// 1. Assert SnapshotFamilyAux files are present in PinSnapshotWithHandle.
	// 2. Inject corrupt FinalizeSnapshotFile(Aux) and verify clean retry.
	// 3. Simulate crash mid-catchup -> reopen reports NeedsCatchup() == true.
	// 4. Complete clean catchup on reopened node -> promote & drain 100% of items!
	dstRF3.flushAll(ctx)
	snapLSN := dstPri.CommittedLSN()
	require.NoError(t, dstPri.FlushForSnapshot(ctx, snapLSN, 0))
	pinID, pinnedLSN, snapFiles, releasePin, err := dstPri.PinSnapshotWithHandle(snapLSN)
	require.NoError(t, err)
	defer releasePin()

	var auxCount int
	for _, sf := range snapFiles {
		if sf.Family == SnapshotFamilyAux {
			auxCount++
		}
	}
	require.GreaterOrEqual(t, auxCount, 1, "group snapshot must include SnapshotFamilyAux coldlog files")

	catchupBacking := newTestQGroupBacking(8888)
	catchupBacking.requireAlignedIO = true
	catchupNode := openTestQGroupNode(t, 501, "catchup-fol", clk, catchupBacking, testQGroupOpts{
		usePebble:        true,
		requireAlignedIO: true,
		commitTracking:   true,
		initialRole:      queueengine.RoleFollower,
	})

	// Test crash mid-catchup: WipeForInstall + write 1 file + close without ResetFromSnapshot.
	require.NoError(t, catchupNode.group.WipeForInstall())
	require.NoError(t, catchupNode.group.WriteSnapshotChunk(snapFiles[0].Family, snapFiles[0].Name, 0, []byte("partial")))
	catchupNode.close()

	// Reopen after crash mid-catchup -> install marker must force NeedsCatchup() == true!
	catchupNode = openTestQGroupNode(t, 501, "catchup-fol", clk, catchupBacking, testQGroupOpts{
		usePebble:        true,
		requireAlignedIO: true,
		commitTracking:   true,
		initialRole:      queueengine.RoleFollower,
	})
	defer catchupNode.close()
	require.True(t, catchupNode.group.NeedsCatchup(), "crash mid-catchup must latch NeedsCatchup on reopen")

	// Retry full catchup, injecting one corrupt Aux Finalize checksum first!
	require.NoError(t, catchupNode.group.WipeForInstall())
	testedCorruptAux := false
	for _, sf := range snapFiles {
		streamOne := func(corruptChecksum bool) error {
			buf := make([]byte, 8<<10)
			var off int64
			for {
				n, rerr := dstPri.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
				if n > 0 {
					if werr := catchupNode.group.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]); werr != nil {
						return werr
					}
					off += int64(n)
				}
				if rerr != nil || n == 0 {
					break
				}
			}
			wantCRC := sf.Checksum
			if corruptChecksum {
				wantCRC ^= 0xDEADBEEF
			}
			return catchupNode.group.FinalizeSnapshotFile(sf.Family, sf.Name, wantCRC)
		}
		if sf.Family == SnapshotFamilyAux && !testedCorruptAux {
			testedCorruptAux = true
			require.ErrorIs(t, streamOne(true), ErrInvalidMessage, "corrupt aux checksum must fail FinalizeSnapshotFile")
		}
		require.NoError(t, streamOne(false), "clean retry of %s must succeed", sf.Name)
	}
	require.True(t, testedCorruptAux)

	term, _, _, prefixHash := dstPri.WALState()
	require.NoError(t, catchupNode.group.ResetFromSnapshot(term, pinnedLSN, prefixHash))
	require.False(t, catchupNode.group.NeedsCatchup())

	// Promote catchupNode to standalone RF1 primary and drain 100% of remaining expected items!
	catchupNode.group.SetReplicationHook(rf1CommitHook{g: catchupNode.group})
	catchupNode.group.Unfence(term + 1)
	catchupNode.group.OnBecamePrimary()
	catchupNode.group.MarkCPActivated(partID, dstEpoch)
	clk.Advance(15 * time.Minute)

	got := make(map[string][]byte)
	for {
		claim, err := catchupNode.group.ClaimBatch(ctx, partID, dstEpoch, queueengine.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   10,
			LeaseTTLMS: 30_000,
			ClientID:   "catchup-drainer",
		})
		require.NoError(t, err)
		if len(claim.Items) == 0 {
			break
		}
		for _, it := range claim.Items {
			got[string(it.ItemID)] = append([]byte(nil), it.Payload...)
			require.NoError(t, catchupNode.group.AckLease(ctx, partID, dstEpoch, queueengine.AckLeaseReq{
				ItemKey:  it.ItemKey,
				Token:    it.Token,
				ClientID: "catchup-drainer",
			}))
		}
	}
	require.Equal(t, expected, got)
}

// TestQueueGroupRegression_PostWALReclaimNewPartCrash verifies Core P0-4:
// creating a brand-new partition after WAL reclamation and crashing before
// checkpointing never wipes the healthy group on reopen.
func TestQueueGroupRegression_PostWALReclaimNewPartCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	backing := newTestQGroupBacking(9100)
	backing.requireAlignedIO = true

	openNode := func() *testQGroupNode {
		return openTestQGroupNode(t, 601, "n1", clk, backing, testQGroupOpts{
			usePebble:        true,
			requireAlignedIO: true,
			deferEngineApply: true,
		})
	}

	n := openNode()
	const (
		p1  partition.PartitionID    = 1
		p2  partition.PartitionID    = 2
		ep1 partition.OwnershipEpoch = 1
	)
	ptr1 := makeTestPtr(1, 1)
	ptr2 := makeTestPtr(2, 1)
	nowMS := clk.NowMS()

	require.NoError(t, n.group.InitPartition(ctx, p1, ep1))
	n.group.MarkCPActivated(p1, ep1)
	_, err := n.group.Enqueue(ctx, p1, ep1, makeTestEnqueueReq(ptr1, "p1-before-reclaim", nowMS-5, []byte("p1-data")))
	require.NoError(t, err)
	require.NoError(t, n.group.FlushPendingReplicatedContext(ctx))
	_, err = n.group.Checkpoint(ctx)
	require.NoError(t, err)
	require.NoError(t, n.group.ReclaimWALContext(ctx))

	// Now create p2 after WAL reclamation, enqueue an item, flush apply (without
	// checkpointing p2), and crash!
	require.NoError(t, n.group.InitPartition(ctx, p2, ep1))
	n.group.MarkCPActivated(p2, ep1)
	_, err = n.group.Enqueue(ctx, p2, ep1, makeTestEnqueueReq(ptr2, "p2-after-reclaim", nowMS-5, []byte("p2-data")))
	require.NoError(t, err)
	require.NoError(t, n.group.FlushPendingReplicatedContext(ctx))
	n.close()

	// Reopen: must not fail or latch NeedsCatchup, and both p1 and p2 must survive.
	n = openNode()
	defer n.close()
	require.False(t, n.group.NeedsCatchup())
	n.group.MarkCPActivated(p1, ep1)
	n.group.MarkCPActivated(p2, ep1)

	c1, err := n.group.ClaimBatch(ctx, p1, ep1, queueengine.ClaimBatchReq{Pointer: ptr1, MaxItems: 5, LeaseTTLMS: 10_000, ClientID: "c"})
	require.NoError(t, err)
	require.Len(t, c1.Items, 1)
	require.Equal(t, []byte("p1-data"), c1.Items[0].Payload)

	c2, err := n.group.ClaimBatch(ctx, p2, ep1, queueengine.ClaimBatchReq{Pointer: ptr2, MaxItems: 5, LeaseTTLMS: 10_000, ClientID: "c"})
	require.NoError(t, err)
	require.Len(t, c2.Items, 1)
	require.Equal(t, []byte("p2-data"), c2.Items[0].Payload)
}

// TestQueueGroupRegression_PebbleFlushedFreezeUnfreezeAndCkptOrderCrash verifies
// Core P0-5 and Core P0-6:
// - Pebble-flushed Freeze + Unfreeze ahead of qv2.Checkpoint recovers cleanly
// - Crash before flushDBContext preserves Pebble outbox outcomes via WAL replay
func TestQueueGroupRegression_PebbleFlushedFreezeUnfreezeAndCkptOrderCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_600_000, 0))
	backing := newTestQGroupBacking(9200)
	backing.requireAlignedIO = true

	openNode := func() *testQGroupNode {
		return openTestQGroupNode(t, 602, "n1", clk, backing, testQGroupOpts{
			usePebble:        true,
			requireAlignedIO: true,
			deferEngineApply: true,
		})
	}

	n := openNode()
	const (
		partID    partition.PartitionID    = 5
		srcPartID partition.PartitionID    = 88
		ep1       partition.OwnershipEpoch = 1
		ep2       partition.OwnershipEpoch = 2
	)
	ptr := makeTestPtr(5, 1)
	nowMS := clk.NowMS()

	require.NoError(t, n.group.InitPartition(ctx, partID, ep1))
	n.group.MarkCPActivated(partID, ep1)
	require.NoError(t, n.group.FlushPendingReplicatedContext(ctx))

	// Enqueue an item + deliver an outbox item at ep1, then Freeze + Unfreeze -> ep2.
	_, err := n.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "pre-freeze-item", nowMS-5, []byte("pre-freeze")))
	require.NoError(t, err)
	obRaw, err := EncodeEnqueueOutboxPayload(makeTestEnqueueReq(ptr, "pre-freeze-ob", nowMS-4, []byte("pre-freeze-ob-val")))
	require.NoError(t, err)
	obKey := outbox.OpKey{SourcePartID: srcPartID, SourceOpID: 1}
	_, err = n.group.DeliverOutbox(ctx, partID, ep1, outbox.Intent{
		Key:        obKey,
		DestPartID: partID,
		Kind:       outbox.OpKindEnqueue,
		Payload:    obRaw,
	})
	require.NoError(t, err)

	fResp, err := n.group.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: ep1})
	require.NoError(t, err)
	require.True(t, fResp.Committed)
	_, err = n.group.UnfreezePartition(ctx, PartUnfreezeReq{PartitionID: partID, ExpectedEpoch: ep1, NewEpoch: ep2})
	require.NoError(t, err)
	require.NoError(t, n.group.FlushPendingReplicatedContext(ctx))

	// Write one more item at ep2 without calling Checkpoint (so Pebble may flush
	// ahead of qgroup_ckpt.bin) and crash!
	_, err = n.group.Enqueue(ctx, partID, ep2, makeTestEnqueueReq(ptr, "post-unfreeze-item", nowMS-3, []byte("post-unfreeze")))
	require.NoError(t, err)
	require.NoError(t, n.group.FlushPendingReplicatedContext(ctx))
	_, err = n.group.flushDBContext(ctx)
	require.NoError(t, err)
	n.close()

	// Reopen: must recover cleanly with zero ErrStaleEpoch / ErrPartitionFrozen.
	n = openNode()
	defer n.close()
	require.False(t, n.group.NeedsCatchup())
	n.group.MarkCPActivated(partID, ep2)

	out, found, err := n.group.OutboxSparseOutcome(partID, obKey)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, outbox.OutcomeAccepted, out.Code)

	claim, err := n.group.ClaimBatch(ctx, partID, ep2, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   10,
		LeaseTTLMS: 30_000,
		ClientID:   "recover-check",
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, 3)
}

// TestQueueGroupRegression_ReclaimUnderActiveSnapPinAndPreStageRewind verifies:
//   - Core P0-7 / Snap P1-2 & P1-3: ReclaimPartition while PinSnapshotWithHandle
//     holds a coldlog.SnapshotPin completes with zero race and cleans up coldlog
//     once releasePin() runs.
//   - Core P0-2: pre-stage abort rewinds queuev2 PartitionSeq without leaving a gap.
func TestQueueGroupRegression_ReclaimUnderActiveSnapPinAndPreStageRewind(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_700_000, 0))
	backing := newTestQGroupBacking(9300)
	n := openTestQGroupNode(t, 603, "n1", clk, backing, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
	})
	defer n.close()

	const (
		partID partition.PartitionID    = 12
		ep1    partition.OwnershipEpoch = 1
	)
	ptr := makeTestPtr(12, 1)
	nowMS := clk.NowMS()
	farFutureMS := nowMS + 10*60_000

	require.NoError(t, n.group.InitPartition(ctx, partID, ep1))
	n.group.MarkCPActivated(partID, ep1)

	for i := range 6 {
		_, err := n.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, fmt.Sprintf("cold-%d", i), farFutureMS+int64(i), bytes.Repeat([]byte("P"), 2048)))
		require.NoError(t, err)
	}
	seqBeforeAbort := n.group.Partition(partID).AppliedSeq()

	// P0-2: Trigger pre-stage abort via canceled context on Enqueue -> must NOT
	// advance PartitionSeq!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err := n.group.Enqueue(canceledCtx, partID, ep1, makeTestEnqueueReq(ptr, "aborted-item", nowMS, []byte("x")))
	require.Error(t, err)
	respNext, err := n.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "after-abort", nowMS, []byte("ok")))
	require.NoError(t, err)
	require.Equal(t, seqBeforeAbort+1, respNext.Seq, "pre-stage abort must not leave a PartitionSeq gap")

	// Pin a group snapshot holding a coldlog.SnapshotPin on partID.
	snapLSN := n.group.CommittedLSN()
	require.NoError(t, n.group.FlushForSnapshot(ctx, snapLSN, 0))
	pinID, _, snapFiles, releasePin, err := n.group.PinSnapshotWithHandle(snapLSN)
	require.NoError(t, err)

	// Reclaim partID while the group snapshot pin is still active!
	recResp, err := n.group.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:        partID,
		ReclaimBelowEpoch:  ep1 + 1,
		ExpectedLocalEpoch: ep1,
	})
	require.NoError(t, err)
	require.True(t, recResp.Reclaimed)

	// Reading pinned aux coldlog files must still succeed cleanly while pinned.
	auxReads := 0
	for _, sf := range snapFiles {
		if sf.Family != SnapshotFamilyAux {
			continue
		}
		buf := make([]byte, 4096)
		rn, rerr := n.group.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, 0, buf)
		require.NoError(t, rerr)
		require.Greater(t, rn, 0)
		auxReads++
	}
	require.GreaterOrEqual(t, auxReads, 1)

	// Releasing the pin must close the deferred coldLog and remove part-<id> files!
	releasePin()
	partFS, err := backing.coldFSFor(partID)
	require.NoError(t, err)
	leftover, err := partFS.List()
	require.NoError(t, err)
	require.Empty(t, leftover, "deferred reclaimed coldlog files must be removed once snapshot pin releases")
}

// TestQueueGroupRegression_RF3OutboxUncommittedRetryAndTailPagination exercises:
//   - Outbox P0-1: uncommitted outboxStaging retry blocks on WaitCommittedSinceReset
//   - Outbox P0-3: cold duplicate delivered via OpKindEnqueue persists OutboxReasonDuplicateItem
//     without emitting a diverging OpEnqueue WALOp
//   - RF3 follower replay of 0xF1 outbox records + failover inside DeferEngineApply window
//   - Outbox delivery & paginated RetireOutbox (HasMore == true) in snapshot and tail (S, F]
//   - Crash & reopen preserving durable RetiredThroughOpID
func TestQueueGroupRegression_RF3OutboxUncommittedRetryAndTailPagination(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))

	opts := testQGroupOpts{
		usePebble:        true,
		deferEngineApply: true,
		directColdLeadMS: 60_000,
		hotHeadMaxItems:  4,
	}
	srcRF3 := newTestRF3QueueGroup(t, 700, clk, opts, 9400)
	dstRF3 := newTestRF3QueueGroup(t, 701, clk, opts, 9500)

	const (
		destPart partition.PartitionID    = 41
		srcPart  partition.PartitionID    = 77
		ep1      partition.OwnershipEpoch = 1
		ep2      partition.OwnershipEpoch = 2
	)
	pri := srcRF3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, destPart, ep1))
	srcRF3.markCPActivated(destPart, ep1)
	srcRF3.flushAll(ctx)

	ptr := makeTestPtr(41, 1)
	nowMS := clk.NowMS()
	farFutureMS := nowMS + 10*60_000

	// Seed a cold item via direct Enqueue, flush, then deliver an outbox OpKindEnqueue
	// with the same ItemID -> must persist OutboxReasonDuplicateItem without diverging!
	coldDupReq := makeTestEnqueueReq(ptr, "cold-dup-item", farFutureMS, bytes.Repeat([]byte("D"), 512))
	_, err := pri.Enqueue(ctx, destPart, ep1, coldDupReq)
	require.NoError(t, err)
	srcRF3.flushAll(ctx)

	coldDupRaw, err := EncodeEnqueueOutboxPayload(coldDupReq)
	require.NoError(t, err)
	dupKey := outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}
	dupRes, err := pri.DeliverOutbox(ctx, destPart, ep1, outbox.Intent{
		Key:        dupKey,
		DestPartID: destPart,
		Kind:       outbox.OpKindEnqueue,
		Payload:    coldDupRaw,
	})
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryApplied, dupRes.Status)
	require.Equal(t, outbox.OutcomeRejected, dupRes.Outcome.Code)
	require.Equal(t, OutboxReasonDuplicateItem, dupRes.Outcome.Reason)

	// Outbox P0-1: Pause replication so a new DeliverOutbox stages into WAL and
	// outboxStaging but CANNOT quorum-commit yet; verify a concurrent retry does
	// NOT return an uncommitted DeliveryCachedOutcome before commit!
	item1Req := makeTestEnqueueReq(ptr, "uncommitted-ob-1", nowMS-5, []byte("uncommitted-val"))
	item1Raw, err := EncodeEnqueueOutboxPayload(item1Req)
	require.NoError(t, err)
	key1 := outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}
	intent1 := outbox.Intent{Key: key1, DestPartID: destPart, Kind: outbox.OpKindEnqueue, Payload: item1Raw}

	srcRF3.pauseRepl()
	firstDone := make(chan error, 1)
	go func() {
		_, derr := pri.DeliverOutbox(ctx, destPart, ep1, intent1)
		firstDone <- derr
	}()
	// Wait until intent1 is staged in outboxStaging (still uncommitted!).
	require.Eventually(t, func() bool {
		_, ok, _ := pri.OutboxSparseOutcome(destPart, key1)
		return ok
	}, 2*time.Second, 5*time.Millisecond)

	// Retry with short timeout while replication is paused: must time out waiting
	// for commit, never returning uncommitted DeliveryCachedOutcome.
	shortCtx, shortCancel := context.WithTimeout(ctx, 80*time.Millisecond)
	_, retryBlockedErr := pri.DeliverOutbox(shortCtx, destPart, ep1, intent1)
	shortCancel()
	require.Error(t, retryBlockedErr, "uncommitted staged outcome must not be returned before quorum commit")

	// Resume replication -> original delivery AND retry both succeed cleanly!
	srcRF3.resumeRepl()
	require.NoError(t, <-firstDone)

	retryOK, err := pri.DeliverOutbox(ctx, destPart, ep1, intent1)
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryCachedOutcome, retryOK.Status)
	require.Equal(t, outbox.OutcomeAccepted, retryOK.Outcome.Code)

	// Deliver 3 more outbox items inside the DeferEngineApply window and fail over!
	for i := 3; i <= 5; i++ {
		raw, rerr := EncodeEnqueueOutboxPayload(makeTestEnqueueReq(ptr, fmt.Sprintf("ob-batch-%d", i), nowMS-4+int64(i), []byte(fmt.Sprintf("val-%d", i))))
		require.NoError(t, rerr)
		res, derr := pri.DeliverOutbox(ctx, destPart, ep1, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: partition.PartitionSeq(i)},
			DestPartID: destPart,
			Kind:       outbox.OpKindEnqueue,
			Payload:    raw,
		})
		require.NoError(t, derr)
		require.Equal(t, outbox.DeliveryApplied, res.Status)
	}

	// Fail over to Follower 1 and verify RF3 followers replayed 0xF1 outbox records!
	srcRF3.failoverTo(1)
	pri2 := srcRF3.primaryNode().group
	pri2.MarkCPActivated(destPart, ep1)
	srcRF3.flushAll(ctx)

	// Snapshot destPart -> dstRF3, then deliver 1 more outbox item AND paginated
	// RetireOutbox (maxPrune=2 -> HasMore == true!) in the tail window (S, F]!
	dstPri := dstRF3.primaryNode().group
	readResp, err := pri2.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		PartitionID:    destPart,
		OwnershipEpoch: ep1,
		MaxBytes:       64 << 10,
	})
	require.NoError(t, err)
	snapID := readResp.SnapID
	snapSeq := readResp.SnapSeq
	chunkIdx := uint64(0)
	for {
		_, ierr := dstPri.InstallPartitionSnapshotChunkWithFollowers(ctx, PartSnapInstallReq{
			PartitionID:   destPart,
			ExpectedEpoch: ep2,
			TargetGen:     3,
			SnapID:        snapID,
			SnapSeq:       snapSeq,
			ChunkIndex:    chunkIdx,
			Entries:       readResp.Entries,
			Final:         readResp.Done,
		}, func(fctx context.Context, freq PartSnapInstallReq) error {
			for _, f := range dstRF3.followerNodes() {
				if _, serr := f.group.StagePartitionSnapshotChunk(fctx, freq); serr != nil {
					return serr
				}
			}
			return nil
		})
		require.NoError(t, ierr)
		if readResp.Done {
			break
		}
		chunkIdx++
		readResp, err = pri2.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    destPart,
			OwnershipEpoch: ep1,
			SnapID:         snapID,
			Cursor:         readResp.NextCursor,
			MaxBytes:       64 << 10,
		})
		require.NoError(t, err)
	}
	pri2.ClosePartitionSnapshotSession(snapID)

	// Tail outbox delivery + paginated RetireOutbox (maxPrune=2 -> HasMore==true).
	tailRaw, err := EncodeEnqueueOutboxPayload(makeTestEnqueueReq(ptr, "ob-tail-6", nowMS, []byte("val-tail-6")))
	require.NoError(t, err)
	tailRes, err := pri2.DeliverOutbox(ctx, destPart, ep1, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 6},
		DestPartID: destPart,
		Kind:       outbox.OpKindEnqueue,
		Payload:    tailRaw,
	})
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryApplied, tailRes.Status)

	retPage1, err := pri2.RetireOutbox(ctx, destPart, ep1, srcPart, 6, 2)
	require.NoError(t, err)
	require.True(t, retPage1.HasMore, "maxPrune=2 over 6 sparse outcomes must paginate with HasMore=true")
	retPage2, err := pri2.RetireOutbox(ctx, destPart, ep1, srcPart, 6, 10)
	require.NoError(t, err)
	require.False(t, retPage2.HasMore)
	require.Equal(t, partition.PartitionSeq(6), retPage2.AppliedThrough)

	fResp, err := pri2.FreezePartition(ctx, PartFreezeReq{PartitionID: destPart, ExpectedEpoch: ep1})
	require.NoError(t, err)
	afterSeq := snapSeq
	for afterSeq < fResp.FrozenAtSeq {
		tResp, terr := pri2.FetchPartitionTail(ctx, PartTailFetchReq{
			PartitionID:    destPart,
			OwnershipEpoch: ep1,
			AfterSeq:       afterSeq,
			MaxBytes:       1 << 20,
		})
		require.NoError(t, terr)
		if len(tResp.Batches) == 0 {
			break
		}
		itResp, iterr := dstPri.InstallPartitionTail(ctx, PartTailInstallReq{
			PartitionID:   destPart,
			ExpectedEpoch: ep2,
			TargetGen:     3,
			Batches:       tResp.Batches,
		})
		require.NoError(t, iterr)
		afterSeq = itResp.DurableSeq
	}
	_, err = dstPri.ActivatePartition(ctx, PartActivateReq{
		PartitionID: destPart,
		Epoch:       ep2,
		TargetGen:   3,
		ExpectedSeq: fResp.FrozenAtSeq,
	}, nil)
	require.NoError(t, err)
	dstRF3.markCPActivated(destPart, ep2)
	dstRF3.flushAll(ctx)

	// Verify dstRF3 primary AND follower 1 (after failover!) hold RetiredThrough=6
	// and reject delayed duplicates with DeliveryAlreadyRetired!
	dstRF3.failoverTo(1)
	dstNewPri := dstRF3.primaryNode().group
	dstNewPri.MarkCPActivated(destPart, ep2)

	rt, err := dstNewPri.OutboxRetiredThrough(destPart, srcPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(6), rt)
	delayed, err := dstNewPri.DeliverOutbox(ctx, destPart, ep2, intent1)
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryAlreadyRetired, delayed.Status)

	// Crash & reopen dstNewPri on same backing and nodeID and verify RetiredThrough=6 survives!
	dstNode := dstRF3.primaryNode()
	dstNodeID := dstNode.nodeID
	dstBacking := dstNode.backing
	dstRF3.rep.Stop()
	dstRF3.rep = nil
	dstNode.close()
	reopened := openTestQGroupNode(t, 701, dstNodeID, clk, dstBacking, testQGroupOpts{
		usePebble:        true,
		deferEngineApply: true,
	})
	defer reopened.close()
	rtAfterCrash, err := reopened.group.OutboxRetiredThrough(destPart, srcPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(6), rtAfterCrash)
}

// TestQueueGroupRegression_ConcurrentWriterReclaimNoDeadlock verifies Pass-2 P0-1:
// ReclaimPartition drains in-flight primary writers BEFORE staging qPartOpReclaim
// (rejecting new entrants via reclaimFencing), so applyUpTo never deadlocks
// waiting on inFlightWrites while applying qPartOpReclaim.
func TestQueueGroupRegression_ConcurrentWriterReclaimNoDeadlock(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))
	rf3 := newTestRF3QueueGroup(t, 800, clk, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
	}, 9500)
	defer rf3.close()

	const (
		partID partition.PartitionID    = 15
		ep1    partition.OwnershipEpoch = 1
	)
	ptr := makeTestPtr(15, 1)
	nowMS := clk.NowMS()

	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, partID, ep1))
	rf3.markCPActivated(partID, ep1)
	rf3.flushAll(ctx)

	// Pause RF3 replication so an in-flight Enqueue holds inFlightWrites while
	// blocked waiting for quorum commit.
	rf3.pauseRepl()

	writerErrCh := make(chan error, 1)
	go func() {
		_, err := pri.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "in-flight-item", nowMS, []byte("payload")))
		writerErrCh <- err
	}()

	// Wait until the concurrent writer enters beginWrite (inFlightWrites > 0).
	part := pri.partition(partID)
	require.NotNil(t, part)
	deadline := time.Now().Add(5 * time.Second)
	for {
		part.mu.RLock()
		inFlight := part.inFlightWrites
		part.mu.RUnlock()
		if inFlight > 0 {
			break
		}
		if time.Now().After(deadline) {
			rf3.resumeRepl()
			t.Fatal("timed out waiting for concurrent writer to enter inFlightWrites")
		}
		time.Sleep(time.Millisecond)
	}

	// Launch ReclaimPartition concurrently while the writer is still in flight.
	type reclaimRes struct {
		resp PartReclaimResp
		err  error
	}
	reclaimCh := make(chan reclaimRes, 1)
	go func() {
		resp, err := pri.ReclaimPartition(ctx, PartReclaimReq{
			PartitionID:        partID,
			ReclaimBelowEpoch:  ep1 + 1,
			ExpectedLocalEpoch: ep1,
		})
		reclaimCh <- reclaimRes{resp: resp, err: err}
	}()

	// Wait until ReclaimPartition engages reclaimFencing, then verify new writers
	// are rejected immediately with ErrPartReclaimed rather than starving drain.
	deadline = time.Now().Add(5 * time.Second)
	for {
		part.mu.RLock()
		fencing := part.reclaimFencing
		part.mu.RUnlock()
		if fencing {
			break
		}
		if time.Now().After(deadline) {
			rf3.resumeRepl()
			t.Fatal("timed out waiting for ReclaimPartition to engage reclaimFencing")
		}
		time.Sleep(time.Millisecond)
	}
	_, fencedErr := pri.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "rejected-during-reclaim", nowMS, []byte("no")))
	require.ErrorIs(t, fencedErr, ErrPartReclaimed)

	// Resume replication: the in-flight writer commits and exits beginWrite,
	// unblocking ReclaimPartition cleanly with zero deadlock.
	rf3.resumeRepl()

	select {
	case werr := <-writerErrCh:
		require.NoError(t, werr)
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight writer deadlocked after resuming replication")
	}

	select {
	case r := <-reclaimCh:
		require.NoError(t, r.err)
		require.True(t, r.resp.Reclaimed)
	case <-time.After(10 * time.Second):
		t.Fatal("ReclaimPartition deadlocked waiting on inFlightWrites")
	}

	rf3.flushAll(ctx)
	for _, n := range rf3.nodes {
		st, err := n.group.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
		require.NoError(t, err)
		require.True(t, st.Reclaimed, "node %s must have reclaimed partition", n.nodeID)
	}
}

// TestQueueGroupRegression_PinReclaimBounceBackPreservesLiveColdlog verifies
// Pass-2 P0-2: releasing an old catchup snapshot pin after a partition was
// reclaimed and then bounced back to the same group must close the old coldlog
// handle WITHOUT removing the live bounced-back partition's coldlog directory.
func TestQueueGroupRegression_PinReclaimBounceBackPreservesLiveColdlog(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	g1Backing := newTestQGroupBacking(9600)
	g2Backing := newTestQGroupBacking(9650)

	g1Node := openTestQGroupNode(t, 810, "g1-n1", clk, g1Backing, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
	})
	defer func() {
		if g1Node != nil {
			g1Node.close()
		}
	}()
	g2Node := openTestQGroupNode(t, 811, "g2-n1", clk, g2Backing, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
	})
	defer g2Node.close()

	const (
		partID partition.PartitionID    = 16
		ep1    partition.OwnershipEpoch = 1
		ep2    partition.OwnershipEpoch = 2
		ep3    partition.OwnershipEpoch = 3
	)
	ptr := makeTestPtr(16, 1)
	nowMS := clk.NowMS()
	farFutureMS := nowMS + 10*60_000

	require.NoError(t, g1Node.group.InitPartition(ctx, partID, ep1))
	g1Node.group.MarkCPActivated(partID, ep1)

	expectedPayloads := make(map[stqueue.ItemKey][]byte)
	for i := range 6 {
		key := fmt.Sprintf("ep1-cold-%d", i)
		val := bytes.Repeat([]byte{byte('A' + i)}, 2048)
		expectedPayloads[stqueue.HashItemID([]byte(key))] = val
		_, err := g1Node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, key, farFutureMS+int64(i), val))
		require.NoError(t, err)
	}

	// Pin a group catchup snapshot on g1 while partID is at ep1.
	snapLSN := g1Node.group.CommittedLSN()
	require.NoError(t, g1Node.group.FlushForSnapshot(ctx, snapLSN, 0))
	_, _, _, releasePin, err := g1Node.group.PinSnapshotWithHandle(snapLSN)
	require.NoError(t, err)

	// Helper to move partID from src to dst at targetEpoch/targetGen.
	movePart := func(src, dst *QueueGroup, srcEp, dstEp partition.OwnershipEpoch, targetGen uint64) {
		readResp, rerr := src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: srcEp,
			MaxBytes:       32 << 10,
		})
		require.NoError(t, rerr)
		snapID := readResp.SnapID
		snapSeq := readResp.SnapSeq
		chunkIdx := uint64(0)
		for {
			_, ierr := dst.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: dstEp,
				TargetGen:     targetGen,
				SnapID:        snapID,
				SnapSeq:       snapSeq,
				ChunkIndex:    chunkIdx,
				Entries:       readResp.Entries,
				Final:         readResp.Done,
			})
			require.NoError(t, ierr)
			if readResp.Done {
				break
			}
			chunkIdx++
			readResp, rerr = src.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: srcEp,
				SnapID:         snapID,
				Cursor:         readResp.NextCursor,
				MaxBytes:       32 << 10,
			})
			require.NoError(t, rerr)
		}
		src.ClosePartitionSnapshotSession(snapID)

		fResp, ferr := src.FreezePartition(ctx, PartFreezeReq{
			PartitionID:   partID,
			ExpectedEpoch: srcEp,
		})
		require.NoError(t, ferr)
		afterSeq := snapSeq
		for afterSeq < fResp.FrozenAtSeq {
			tResp, terr := src.FetchPartitionTail(ctx, PartTailFetchReq{
				PartitionID:    partID,
				OwnershipEpoch: srcEp,
				AfterSeq:       afterSeq,
				MaxBytes:       1 << 20,
			})
			require.NoError(t, terr)
			if len(tResp.Batches) == 0 {
				break
			}
			itResp, iterr := dst.InstallPartitionTail(ctx, PartTailInstallReq{
				PartitionID:   partID,
				ExpectedEpoch: dstEp,
				TargetGen:     targetGen,
				Batches:       tResp.Batches,
			})
			require.NoError(t, iterr)
			afterSeq = itResp.DurableSeq
		}
		_, aerr := dst.ActivatePartition(ctx, PartActivateReq{
			PartitionID: partID,
			Epoch:       dstEp,
			TargetGen:   targetGen,
			ExpectedSeq: fResp.FrozenAtSeq,
		}, nil)
		require.NoError(t, aerr)
		dst.MarkCPActivated(partID, dstEp)
	}

	// Move G1 (ep1) -> G2 (ep2) and enqueue more cold items on G2.
	movePart(g1Node.group, g2Node.group, ep1, ep2, 1)
	for i := range 6 {
		key := fmt.Sprintf("ep2-cold-%d", i)
		val := bytes.Repeat([]byte{byte('a' + i)}, 2048)
		expectedPayloads[stqueue.HashItemID([]byte(key))] = val
		_, err := g2Node.group.Enqueue(ctx, partID, ep2, makeTestEnqueueReq(ptr, key, farFutureMS+100+int64(i), val))
		require.NoError(t, err)
	}

	// Reclaim partID on G1 while the ep1 group snapshot pin is still active!
	recResp, err := g1Node.group.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:        partID,
		ReclaimBelowEpoch:  ep2,
		ExpectedLocalEpoch: ep1,
	})
	require.NoError(t, err)
	require.True(t, recResp.Reclaimed)

	// Bounce partID BACK from G2 (ep2) -> G1 (ep3) BEFORE releasing the old pin!
	movePart(g2Node.group, g1Node.group, ep2, ep3, 2)

	// Release the old ep1 catchup pin: must NOT delete G1's live ep3 coldlog dir!
	releasePin()

	partFS, err := g1Backing.coldFSFor(partID)
	require.NoError(t, err)
	liveFiles, err := partFS.List()
	require.NoError(t, err)
	require.NotEmpty(t, liveFiles, "releasing old pin after bounce-back must preserve live coldlog files")

	// Crash & reopen G1 and verify all 12 cold items drain with exact payloads!
	g1Node.close()
	g1Node = nil
	reopened := openTestQGroupNode(t, 810, "g1-n1", clk, g1Backing, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
	})
	defer reopened.close()
	reopened.group.MarkCPActivated(partID, ep3)

	clk.Advance(15 * time.Minute)
	drained := make(map[stqueue.ItemKey][]byte)
	for len(drained) < len(expectedPayloads) {
		clResp, cerr := reopened.group.ClaimBatch(ctx, partID, ep3, queueengine.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   16,
			LeaseTTLMS: 30_000,
			ClientID:   "bounce-verify",
		})
		require.NoError(t, cerr)
		if len(clResp.Items) == 0 {
			break
		}
		for _, item := range clResp.Items {
			payload, perr := reopened.group.ReadLeasedPayload(ctx, partID, ep3, item.ItemKey)
			require.NoError(t, perr)
			drained[item.ItemKey] = payload
			aerr := reopened.group.AckLease(ctx, partID, ep3, queueengine.AckLeaseReq{
				ItemKey:  item.ItemKey,
				Token:    item.Token,
				ClientID: "bounce-verify",
			})
			require.NoError(t, aerr)
		}
	}
	require.Equal(t, len(expectedPayloads), len(drained), "all bounced-back cold items must survive pin release and crash/reopen")
	for k, want := range expectedPayloads {
		require.Equal(t, want, drained[k], "payload mismatch for %x", k)
	}
}

// TestQueueGroupCheckpointSidecarNeverAheadOfQv2 verifies that qgroup_ckpt.bin
// records info.CheckpointSeq (never max(info.CheckpointSeq, partAppliedSeq)
// ahead of queue_v2_checkpoint.bin) and WALReclaimFloor never truncates past
// an uncheckpointed partition sequence.
func TestQueueGroupCheckpointSidecarNeverAheadOfQv2(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
	backing := newTestQGroupBacking(9101)
	node := openTestQGroupNode(t, 910, "ckpt-seq-n1", clk, backing, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 16 << 10,
		directColdLeadMS:   60_000,
	})
	defer node.close()

	const partID partition.PartitionID = 101
	const ep1 partition.OwnershipEpoch = 1
	require.NoError(t, node.group.InitPartition(ctx, partID, ep1))
	node.group.MarkCPActivated(partID, ep1)

	ptr := makeTestPtr(101, 1)
	_, err := node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "ckpt-item-1", clk.NowMS(), []byte("v1")))
	require.NoError(t, err)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))

	part := node.group.partition(partID)
	require.NotNil(t, part)

	// Simulate an outbox-only or lagging sequence where part.appliedPartSeq is
	// ahead of qv2's CheckpointSeq. Checkpoint must write qv2's durable
	// CheckpointSeq into qgroup_ckpt.bin and keep WALReclaimFloor pinned.
	qv2Applied := part.qv2.AppliedSeq()
	part.mu.Lock()
	part.appliedPartSeq = qv2Applied + 5
	part.lastAppliedGroupLSN = node.group.AppliedLSN() + 5
	part.minUncheckpointedGroupLSN = node.group.AppliedLSN() + 1
	part.mu.Unlock()

	_, err = node.group.Checkpoint(ctx)
	require.NoError(t, err)

	_, sidecarSeq, _, ok, rerr := readQGroupCkptMeta(part.partFS)
	require.NoError(t, rerr)
	require.True(t, ok)
	require.Equal(t, part.qv2.CheckpointSeq(), sidecarSeq,
		"qgroup_ckpt.bin must record info.CheckpointSeq and never exceed queue_v2_checkpoint.bin")
	require.NotZero(t, node.group.WALReclaimFloor(),
		"WALReclaimFloor must remain pinned when appliedPartSeq exceeds CheckpointSeq")
}

// TestQueueGroupHasLeaderWorkO1 verifies that QueueGroup.HasLeaderWork uses
// the O(1) lock-free partition counters across hot, inProg, cold, parked, and
// drained states.
func TestQueueGroupHasLeaderWorkO1(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	backing := newTestQGroupBacking(9111)
	node := openTestQGroupNode(t, 911, "hlw-n1", clk, backing, testQGroupOpts{
		usePebble:        false,
		directColdLeadMS: 60_000,
	})
	defer node.close()

	const partID partition.PartitionID = 201
	const ep1 partition.OwnershipEpoch = 1
	require.NoError(t, node.group.InitPartition(ctx, partID, ep1))
	node.group.MarkCPActivated(partID, ep1)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))

	require.False(t, node.group.HasLeaderWork(), "empty group must report HasLeaderWork=false")

	ptr := makeTestPtr(201, 1)
	_, err := node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "hlw-hot-1", clk.NowMS(), []byte("hot")))
	require.NoError(t, err)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	require.True(t, node.group.HasLeaderWork(), "hot item must report HasLeaderWork=true")

	cb, err := node.group.ClaimBatch(ctx, partID, ep1, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "hlw-w",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)
	require.True(t, node.group.HasLeaderWork(), "inProg lease must report HasLeaderWork=true")

	require.NoError(t, node.group.AckLease(ctx, partID, ep1, queueengine.AckLeaseReq{
		ItemKey:  cb.Items[0].ItemKey,
		Token:    cb.Items[0].Token,
		ClientID: "hlw-w",
	}))
	require.False(t, node.group.HasLeaderWork(), "drained group must return to HasLeaderWork=false")

	_, err = node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "hlw-cold-1", clk.NowMS()+180_000, bytes.Repeat([]byte{'c'}, 512)))
	require.NoError(t, err)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	require.True(t, node.group.HasLeaderWork(), "cold item must report HasLeaderWork=true")
}

// TestQueueGroupRunColdGCCoalescesSingleDBFlush verifies that RunColdGC across
// multiple partitions with dead sealed segments coalesces Pebble flushing and
// recycles dead segments across every partition cleanly.
func TestQueueGroupRunColdGCCoalescesSingleDBFlush(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	backing := newTestQGroupBacking(9121)
	node := openTestQGroupNode(t, 912, "gc-coalesce-n1", clk, backing, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
	})
	defer node.close()

	partIDs := []partition.PartitionID{301, 302, 303}
	const ep1 partition.OwnershipEpoch = 1
	for _, pid := range partIDs {
		require.NoError(t, node.group.InitPartition(ctx, pid, ep1))
		node.group.MarkCPActivated(pid, ep1)
	}

	// Enqueue enough far-future cold items per partition to seal segments on all 3 partitions.
	ptrs := make(map[partition.PartitionID]stqueue.PointerKey, len(partIDs))
	payload := bytes.Repeat([]byte{'g'}, 1024)
	for _, pid := range partIDs {
		ptr := makeTestPtr(byte(pid), 1)
		ptrs[pid] = ptr
		for i := range 12 {
			_, err := node.group.Enqueue(ctx, pid, ep1, makeTestEnqueueReq(
				ptr,
				fmt.Sprintf("gc-p%d-i%02d", pid, i),
				clk.NowMS()+120_000+int64(i),
				payload,
			))
			require.NoError(t, err)
		}
	}
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	_, err := node.group.Checkpoint(ctx)
	require.NoError(t, err)

	// Advance clock so all cold items become due, claim & ack all of them so
	// every partition has dead sealed segments awaiting recycle.
	clk.Advance(130 * time.Second)
	for _, pid := range partIDs {
		for {
			cb, cerr := node.group.ClaimBatch(ctx, pid, ep1, queueengine.ClaimBatchReq{
				Pointer:    ptrs[pid],
				MaxItems:   16,
				LeaseTTLMS: 30_000,
				ClientID:   "gc-drain",
			})
			require.NoError(t, cerr)
			if len(cb.Items) == 0 {
				break
			}
			for _, it := range cb.Items {
				require.NoError(t, node.group.AckLease(ctx, pid, ep1, queueengine.AckLeaseReq{
					ItemKey:  it.ItemKey,
					Token:    it.Token,
					ClientID: "gc-drain",
				}))
			}
		}
	}

	// Advance past sealIdleAge so active segments seal, then run coalesced RunColdGC.
	clk.Advance(time.Minute)
	var totalRecycled int
	for range 3 {
		st, gerr := node.group.RunColdGC(ctx, time.Second)
		require.NoError(t, gerr)
		totalRecycled += st.RecycledSegments
	}
	require.GreaterOrEqual(t, totalRecycled, len(partIDs),
		"coalesced RunColdGC must recycle dead segments across all 3 partitions")

	for _, pid := range partIDs {
		p := node.group.partition(pid)
		require.NotNil(t, p)
		ds := p.coldStore.DiskStats()
		require.Zero(t, ds.LiveBytes, "partition %d must have 0 live cold bytes after drain+GC", pid)
		require.Zero(t, ds.GarbageBytes, "partition %d must have 0 garbage cold bytes after coalesced GC", pid)
	}
}

// TestQueueGroupRunColdGCPerPartitionPreGCCheckpoint verifies that RunColdGC
// performs per-partition pre-GC checkpointing rather than group-wide checkpoints:
//   - An active partition with SealedSegments > 0, ColdItems > 0, and
//     0 < PendingCutSize < threshold does NOT checkpoint during RunColdGC.
//   - A sibling drained partition (ColdItems == 0, PendingCutSize > 0,
//     SealedSegments > 0) DOES checkpoint and recycle its sealed segments
//     without checkpointing active siblings.
//   - A partition whose PendingCutSize >= threshold DOES checkpoint ONLY itself
//     without checkpointing active siblings below threshold.
func TestQueueGroupRunColdGCPerPartitionPreGCCheckpoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_250_000, 0))
	backing := newTestQGroupBacking(9125)
	node := openTestQGroupNode(t, 9125, "gc-per-part-n1", clk, backing, testQGroupOpts{
		usePebble:          true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
	})
	defer node.close()

	const (
		partActive  partition.PartitionID    = 311
		partDrained partition.PartitionID    = 312
		partThresh  partition.PartitionID    = 313
		ep1         partition.OwnershipEpoch = 1
	)
	partIDs := []partition.PartitionID{partActive, partDrained, partThresh}
	for _, pid := range partIDs {
		require.NoError(t, node.group.InitPartition(ctx, pid, ep1))
		node.group.MarkCPActivated(pid, ep1)
	}

	ptrs := map[partition.PartitionID]stqueue.PointerKey{
		partActive:  makeTestPtr(111, 1),
		partDrained: makeTestPtr(112, 1),
		partThresh:  makeTestPtr(113, 1),
	}
	payload := bytes.Repeat([]byte{'p'}, 1024)
	baseNow := clk.NowMS()
	for _, pid := range partIDs {
		for i := range 12 {
			atMS := baseNow + 120_000 + int64(i)
			if pid != partDrained && i >= 8 {
				// Keep 4 far-future live cold items so active/thresh partitions stay non-empty.
				atMS = baseNow + 600_000 + int64(i)
			}
			_, err := node.group.Enqueue(ctx, pid, ep1, makeTestEnqueueReq(
				ptrs[pid],
				fmt.Sprintf("perpart-p%d-i%02d", pid, i),
				atMS,
				payload,
			))
			require.NoError(t, err)
		}
	}
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	_, err := node.group.Checkpoint(ctx)
	require.NoError(t, err)

	pActive := node.group.partition(partActive)
	pDrained := node.group.partition(partDrained)
	pThresh := node.group.partition(partThresh)
	require.NotNil(t, pActive)
	require.NotNil(t, pDrained)
	require.NotNil(t, pThresh)
	for _, pid := range partIDs {
		p := node.group.partition(pid)
		require.Greater(t, p.coldStore.DiskStats().SealedSegments, 0,
			"partition %d must have sealed cold segments after initial checkpoint", pid)
	}

	claimAndAck := func(pid partition.PartitionID, maxItems int) int {
		cb, cerr := node.group.ClaimBatch(ctx, pid, ep1, queueengine.ClaimBatchReq{
			Pointer:    ptrs[pid],
			MaxItems:   maxItems,
			LeaseTTLMS: 30_000,
			ClientID:   "perpart-worker",
		})
		require.NoError(t, cerr)
		for _, it := range cb.Items {
			require.NoError(t, node.group.AckLease(ctx, pid, ep1, queueengine.AckLeaseReq{
				ItemKey:  it.ItemKey,
				Token:    it.Token,
				ClientID: "perpart-worker",
			}))
		}
		return len(cb.Items)
	}

	ckptActive0 := pActive.qv2.CheckpointSeq()
	ckptDrained0 := pDrained.qv2.CheckpointSeq()
	ckptThresh0 := pThresh.qv2.CheckpointSeq()

	// 1. Advance clock so initial wave is due; ack 2 items on partActive and 2 on partThresh
	//    so both have SealedSegments > 0, ColdItems > 0, and 0 < PendingCutSize < thresh.
	clk.Advance(130 * time.Second)
	require.Equal(t, 2, claimAndAck(partActive, 2))
	require.Equal(t, 2, claimAndAck(partThresh, 2))
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))

	require.Greater(t, pActive.qv2.Stats().ColdItems, int64(0))
	require.Greater(t, pActive.qv2.PendingCutSize(), 0)
	require.Less(t, pActive.qv2.PendingCutSize(), node.group.pendingCutThreshold())
	require.Greater(t, pActive.coldStore.DiskStats().SealedSegments, 0)

	_, err = node.group.RunColdGC(ctx, time.Hour)
	require.NoError(t, err)
	require.Equal(t, ckptActive0, pActive.qv2.CheckpointSeq(),
		"active partition with ColdItems > 0 and PendingCutSize < threshold must NOT checkpoint during RunColdGC")
	require.Equal(t, ckptThresh0, pThresh.qv2.CheckpointSeq(),
		"active sibling below threshold must NOT checkpoint during RunColdGC")
	require.Equal(t, ckptDrained0, pDrained.qv2.CheckpointSeq(),
		"unmodified sibling must NOT checkpoint during RunColdGC")
	require.Greater(t, pActive.qv2.PendingCutSize(), 0)

	// 2. Completely drain partDrained (ColdItems == 0, PendingCutSize > 0, SealedSegments > 0).
	//    RunColdGC must checkpoint and recycle ONLY partDrained, leaving active siblings uncheckpointed.
	drainedCount := 0
	for {
		n := claimAndAck(partDrained, 16)
		if n == 0 {
			break
		}
		drainedCount += n
	}
	require.Equal(t, 12, drainedCount)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	require.Zero(t, pDrained.qv2.Stats().ColdItems)
	require.Greater(t, pDrained.qv2.PendingCutSize(), 0)
	require.Greater(t, pDrained.coldStore.DiskStats().SealedSegments, 0)
	require.True(t, node.group.HasMaintenanceWork(),
		"drained partition with PendingCutSize > 0 and SealedSegments > 0 must signal HasMaintenanceWork")

	// Advance past sealIdleAge so partDrained's active segment seals and recycles too
	// (remaining active/thresh far-future items at +600s stay cold and live).
	clk.Advance(2 * time.Second)
	var recycled int
	for range 3 {
		st, gerr := node.group.RunColdGC(ctx, time.Second)
		require.NoError(t, gerr)
		recycled += st.RecycledSegments
	}
	require.Greater(t, recycled, 0, "drained partition must recycle its dead sealed segments")
	require.Greater(t, pDrained.qv2.CheckpointSeq(), ckptDrained0,
		"drained partition must checkpoint during RunColdGC")
	require.Zero(t, pDrained.qv2.PendingCutSize())
	require.Zero(t, pDrained.coldStore.DiskStats().SealedSegments)
	require.Zero(t, pDrained.coldStore.DiskStats().LiveBytes)
	require.Zero(t, pDrained.coldStore.DiskStats().GarbageBytes)

	require.Equal(t, ckptActive0, pActive.qv2.CheckpointSeq(),
		"draining sibling must NOT checkpoint active partition")
	require.Equal(t, ckptThresh0, pThresh.qv2.CheckpointSeq(),
		"draining sibling must NOT checkpoint other active partition")
	require.NotZero(t, node.group.WALReclaimFloor(),
		"WALReclaimFloor must remain pinned by uncheckpointed active siblings")

	ckptDrained1 := pDrained.qv2.CheckpointSeq()

	// 3. Lower PendingCutSize threshold and push ONLY partThresh over threshold while
	//    keeping ColdItems > 0. RunColdGC must checkpoint ONLY partThresh.
	node.group.pendingCutCheckpointThreshold = 6
	require.Equal(t, 5, claimAndAck(partThresh, 5))
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	require.GreaterOrEqual(t, pThresh.qv2.PendingCutSize(), 6)
	require.Greater(t, pThresh.qv2.Stats().ColdItems, int64(0))
	require.Greater(t, pActive.qv2.PendingCutSize(), 0)
	require.Less(t, pActive.qv2.PendingCutSize(), 6)
	require.True(t, node.group.HasMaintenanceWork(),
		"partition with PendingCutSize >= threshold must signal HasMaintenanceWork")

	_, err = node.group.RunColdGC(ctx, time.Hour)
	require.NoError(t, err)
	require.Greater(t, pThresh.qv2.CheckpointSeq(), ckptThresh0,
		"partition with PendingCutSize >= threshold must checkpoint during RunColdGC")
	require.Zero(t, pThresh.qv2.PendingCutSize())
	require.Equal(t, ckptActive0, pActive.qv2.CheckpointSeq(),
		"threshold checkpoint on sibling must NOT checkpoint partActive below threshold")
	require.Equal(t, ckptDrained1, pDrained.qv2.CheckpointSeq(),
		"threshold checkpoint on sibling must NOT re-checkpoint idle drained partition")
	require.NotZero(t, node.group.WALReclaimFloor(),
		"WALReclaimFloor must remain pinned until uncheckpointed partActive checkpoints")

	// 4. Full group checkpoint still succeeds cleanly and unpins WALReclaimFloor.
	_, err = node.group.Checkpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, pActive.qv2.CheckpointSeq(), ckptActive0)
	require.Zero(t, node.group.WALReclaimFloor())

	// 5. CancelGroup pre-GC checkpointing is rate-limited to 30s per partition,
	//    while HasMaintenanceWork stays true during cooldown so dead sealed
	//    segments are never stranded once cooldown expires.
	g1 := [16]byte{0x70, 0x01}
	g2 := [16]byte{0x70, 0x02}
	for i := range 10 {
		req := makeTestEnqueueReq(ptrs[partActive], fmt.Sprintf("cg-a-%02d", i), clk.NowMS()+120_000+int64(i), payload)
		req.GroupID = g1
		_, err := node.group.Enqueue(ctx, partActive, ep1, req)
		require.NoError(t, err)
		req2 := makeTestEnqueueReq(ptrs[partActive], fmt.Sprintf("cg-b-%02d", i), clk.NowMS()+120_000+int64(i), payload)
		req2.GroupID = g2
		_, err = node.group.Enqueue(ctx, partActive, ep1, req2)
		require.NoError(t, err)
	}
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	_, err = node.group.Checkpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, pActive.coldStore.DiskStats().SealedSegments, 0)

	// First CancelGroup fires immediately on RunColdGC and arms the 30s cooldown.
	ckptBeforeCG1 := pActive.qv2.CheckpointSeq()
	require.NoError(t, node.group.CancelGroup(ctx, partActive, ep1, stqueue.CancelGroupReq{GroupID: g1}))
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	_, err = node.group.RunColdGC(ctx, time.Hour)
	require.NoError(t, err)
	ckptAfterCG1 := pActive.qv2.CheckpointSeq()
	require.Greater(t, ckptAfterCG1, ckptBeforeCG1, "first CancelGroup must trigger pre-GC checkpoint")

	// Second CancelGroup 5s later is throttled by the 30s cooldown, but
	// HasMaintenanceWork stays true so the shard is NOT dropped from queueMaintDirty!
	clk.Advance(5 * time.Second)
	require.NoError(t, node.group.CancelGroup(ctx, partActive, ep1, stqueue.CancelGroupReq{GroupID: g2}))
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	_, err = node.group.RunColdGC(ctx, time.Hour)
	require.NoError(t, err)
	require.Equal(t, ckptAfterCG1, pActive.qv2.CheckpointSeq(),
		"second CancelGroup inside 30s cooldown must NOT trigger pre-GC checkpoint")
	require.True(t, node.group.HasMaintenanceWork(),
		"HasMaintenanceWork must remain true during cancel cooldown so dead segments are not stranded")

	// At exact 30s cooldown expiry (+25s more), RunColdGC checkpoints and clears PendingCutSize.
	clk.Advance(defaultPreGCCancelCheckpointCooldown - 5*time.Second)
	_, err = node.group.RunColdGC(ctx, time.Hour)
	require.NoError(t, err)
	require.Greater(t, pActive.qv2.CheckpointSeq(), ckptAfterCG1,
		"CancelGroup must checkpoint cleanly once 30s cooldown elapses")
	require.Zero(t, pActive.qv2.PendingCutSize())
}

// TestQueueGroupRecoverableNoSpaceKeepsMaintenanceWorkAlive verifies that
// coldlog.ErrNoSpace and syscall.ENOSPC do not latch coldHalted and that
// HasMaintenanceWork stays true under recoverable space-pressure errors so GC
// ticks keep recycling dead segments.
func TestQueueGroupRecoverableNoSpaceKeepsMaintenanceWorkAlive(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	backing := newTestQGroupBacking(9131)
	node := openTestQGroupNode(t, 913, "enospc-n1", clk, backing, testQGroupOpts{
		usePebble:        false,
		directColdLeadMS: 60_000,
	})
	defer node.close()

	const partID partition.PartitionID = 401
	const ep1 partition.OwnershipEpoch = 1
	require.NoError(t, node.group.InitPartition(ctx, partID, ep1))
	node.group.MarkCPActivated(partID, ep1)

	ptr := makeTestPtr(141, 1)
	_, err := node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "enospc-cold-1", clk.NowMS()+120_000, bytes.Repeat([]byte{'e'}, 1024)))
	require.NoError(t, err)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	p := node.group.partition(partID)
	require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))

	// observeColdErr must NOT latch coldHalted or unhealthy on ErrNoSpace or ENOSPC.
	_ = node.group.observeColdErr(fmt.Errorf("wrapped: %w", coldlog.ErrNoSpace))
	require.False(t, node.group.ColdHalted(), "coldlog.ErrNoSpace must not latch coldHalted")
	require.NoError(t, node.group.UnhealthyError(), "coldlog.ErrNoSpace must not mark runtime unhealthy")

	_ = node.group.observeColdErr(fmt.Errorf("wrapped: %w", syscall.ENOSPC))
	require.False(t, node.group.ColdHalted(), "ENOSPC must not latch coldHalted")
	require.NoError(t, node.group.UnhealthyError(), "ENOSPC must not mark runtime unhealthy")

	// Even if Runtime has a recoverable ENOSPC error recorded, HasMaintenanceWork
	// must allow maintenance ticks through to recycle dead segments.
	node.group.rt.RecordReadError(fmt.Errorf("disk full: %w", coldlog.ErrNoSpace))
	require.True(t, node.group.HasMaintenanceWork(),
		"HasMaintenanceWork must remain true under recoverable ErrNoSpace so GC can reclaim space")
}

// TestQueueGroupScrubColdSegmentsDetectsCorruptionAndNodeSharedResources verifies:
//   - Node lazily initializes and shares bounded SharedFDCache and SpillPoolBudget
//     across mounted QueueGroups and closes SharedFDCache on Node.Close().
//   - mountQueueGroup wires rotateProbeTrigger onto QueueGroup when using real clock.
//   - ScrubColdSegments verifies clean sealed segments and latches coldHalted
//     via observeColdErr when a sealed coldlog segment is corrupted on disk.
func TestQueueGroupScrubColdSegmentsDetectsCorruptionAndNodeSharedResources(t *testing.T) {
	ctx := context.Background()

	// Part 1: Verify Node-wide SharedFDCache, SpillPoolBudget, and rotateProbeTrigger wiring.
	t.Run("NodeSharedPoolsAndRotateProbeWiring", func(t *testing.T) {
		clk := newOffsetWallClock()
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "coord-1",
			LeaderAddr: "coord-1:9000",
			LeaseTTL:   time.Hour,
			MaxDrift:   50 * time.Millisecond,
		})
		mt := NewMemTransport(clk)
		_, err := coord.Propose(ctx, Command{
			Type:           CmdInit,
			Nodes:          []NodeRow{{ID: "shared-n1", Addr: "shared-n1:9000", AZ: "az-a", BootID: "b1", Voter: true}},
			RF:             1,
			NumQueueShards: 2,
			LeaseTTLMS:     time.Hour.Milliseconds(),
			MaxDriftMS:     (50 * time.Millisecond).Milliseconds(),
		})
		require.NoError(t, err)

		node, err := NewNode(NodeConfig{
			NodeID:      "shared-n1",
			Addr:        "shared-n1:9000",
			AZ:          "az-a",
			BootID:      "b1",
			Clock:       clk,
			Coordinator: coord,
			Transport:   mt.Client("shared-n1:9000"),
			WALFS:       sim.NewSimFS(sim.NewRand(9141)),
			ShardFSFactory: func(shardID uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				s := uint64(9141) + uint64(shardID)*19
				return sim.NewSimFS(sim.NewRand(s + 1)), sim.NewSimFS(sim.NewRand(s + 2)), sim.NewSimFS(sim.NewRand(s + 3)), nil
			},
			ReportInterval:              24 * time.Hour,
			KVCommitPersistInterval:     24 * time.Hour,
			KVSweepInterval:             24 * time.Hour,
			QueueLeaderInterval:         24 * time.Hour,
			QueueMaintInterval:          24 * time.Hour,
			RunMaintInterval:            -1,
			KeyTTL:                      24 * time.Hour,
			KVCacheBytes:                32 << 20,
			KVMinBlockCacheBytes:        4 << 20,
			KVMemTableBytes:             2 << 20,
			QueueUseMemCold:             true,
			QueueUseMemColdIndex:        true,
			QueueColdIndexMemTableBytes: 2 << 20,
			QueueColdLogMaxOpenFDs:      64,
			QueueSpillPoolNodeMaxBytes:  48 << 20,
		})
		require.NoError(t, err)

		tbl := coord.Table()
		require.Len(t, tbl.QueueShardIDs, 2)

		fc := node.QueueColdFDCache()
		require.NotNil(t, fc, "Node must lazily initialize QueueColdFDCache on QueueGroup mount")
		require.Equal(t, 64, fc.MaxOpenFDs())

		sb, capBytes := node.QueueSpillPoolBudget()
		require.NotNil(t, sb, "Node must lazily initialize QueueSpillPoolBudget on QueueGroup mount")
		require.Equal(t, int64(48<<20), capBytes)

		for _, sid := range tbl.QueueShardIDs {
			qg := node.QueueGroup(sid)
			require.NotNil(t, qg)
			require.Same(t, fc, qg.cfg.ColdLogSharedFDCache, "shard %d must share node SharedFDCache", sid)
			require.Same(t, sb, qg.cfg.ColdStoreSpillPoolBudget, "shard %d must share node SpillPoolBudget", sid)
			require.Equal(t, int64(48<<20), qg.cfg.ColdStoreSpillPoolNodeMaxBytes)
			require.NotNil(t, qg.rotateProbeTrigger.Load(), "real-clock QueueGroup must have rotateProbeTrigger wired")
		}

		require.NoError(t, node.Close())
		require.Nil(t, node.QueueColdFDCache(), "Close must clear QueueColdFDCache")
		require.Zero(t, fc.OpenCount(), "Close must close all FDs in SharedFDCache")
	})

	// Part 2: Verify ScrubColdSegments & MaybeScrubColdSegments detect on-disk corruption.
	t.Run("ScrubColdSegmentsDetectsCorruption", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_400_000, 0))
		backing := newTestQGroupBacking(9151)
		node := openTestQGroupNode(t, 915, "scrub-n1", clk, backing, testQGroupOpts{
			usePebble:          false,
			coldLogSegmentSize: 8 << 10,
			directColdLeadMS:   60_000,
		})
		defer node.close()

		const partID partition.PartitionID = 501
		const ep1 partition.OwnershipEpoch = 1
		require.NoError(t, node.group.InitPartition(ctx, partID, ep1))
		node.group.MarkCPActivated(partID, ep1)

		ptr := makeTestPtr(151, 1)
		payload := bytes.Repeat([]byte{'k'}, 1024)
		for i := range 10 {
			_, err := node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(
				ptr,
				fmt.Sprintf("scrub-item-%02d", i),
				clk.NowMS()+120_000+int64(i),
				payload,
			))
			require.NoError(t, err)
		}
		require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
		_, err := node.group.Checkpoint(ctx)
		require.NoError(t, err)

		// Seal active segment so ScrubColdSegments has a sealed segment to verify.
		clk.Advance(time.Minute)
		_, err = node.group.SealIdleOlderThan(time.Second)
		require.NoError(t, err)

		// First clean scrub via MaybeScrubColdSegments (interval elapsed) must pass.
		res, err := node.group.MaybeScrubColdSegments(ctx)
		require.NoError(t, err)
		require.Positive(t, res.BytesRead, "scrub must read sealed segment bytes")
		require.False(t, node.group.ColdHalted())

		// Corrupt a byte inside the sealed segment file on disk.
		partFS, err := backing.coldFSFor(partID)
		require.NoError(t, err)
		names, err := partFS.List()
		require.NoError(t, err)
		var segName string
		for _, name := range names {
			if strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".dat") {
				segName = name
				break
			}
		}
		require.NotEmpty(t, segName, "expected sealed segment file")
		f, err := partFS.Open(segName)
		require.NoError(t, err)
		var b [1]byte
		_, err = f.Pread(b[:], int64(coldlog.HeaderSize+32))
		require.NoError(t, err)
		b[0] ^= 0xFF
		_, err = f.Pwrite(b[:], int64(coldlog.HeaderSize+32))
		require.NoError(t, err)
		require.NoError(t, f.Close())

		// Scrubbing across all sealed segments (plus wrap-around) must reach the
		// corrupted segment, return an error, and latch coldHalted + UnhealthyError.
		var scrubErr error
		for range len(names) + 2 {
			_, scrubErr = node.group.ScrubColdSegments(ctx, coldlog.DefaultScrubBudgetBytes)
			if scrubErr != nil {
				break
			}
		}
		require.Error(t, scrubErr)
		require.True(t, node.group.ColdHalted(), "corrupt segment detected by scrub must latch coldHalted")
		require.Error(t, node.group.UnhealthyError(), "corrupt segment detected by scrub must mark runtime unhealthy")
	})
}

func TestQueueGroupStagedKeysPartialTruncatePreservesSurvivingLSN(t *testing.T) {
	p := &queueGroupPartition{partLifecycleState: partLifecycleState{partID: 701}}
	ptr := makeTestPtr(201, 1)
	ikSurvive := stqueue.HashItemID([]byte("survive-lsn-5"))
	ikTrunc := stqueue.HashItemID([]byte("trunc-lsn-9"))
	opsSurvive := []queueengine.WALOp{{
		Kind:       queueengine.OpEnqueue,
		ItemKey:    ikSurvive,
		GroupID:    [16]byte{1},
		Pointer:    ptr,
		Sequential: true,
	}}
	opsTrunc := []queueengine.WALOp{{
		Kind:       queueengine.OpEnqueue,
		ItemKey:    ikTrunc,
		GroupID:    [16]byte{2},
		Pointer:    ptr,
		Sequential: false,
	}}

	// Capture truncGen at stage time for LSN 5, then run a partial truncate
	// keeping LSN <= 7 before recordStagedEnqueueOps runs. LSN 5 survived and
	// must still be recorded.
	genAtStage := p.beginStagedRecord()
	p.truncateStagedItemKeysAfter(7)
	p.recordStagedEnqueueOps(opsSurvive, 5, 1, genAtStage)

	ent, ok := p.lookupStagedItemKey(ikSurvive)
	require.True(t, ok, "surviving LSN 5 must be recorded after partial Truncate(7)")
	require.Equal(t, uint64(5), ent.lsn)
	require.Equal(t, uint64(5), p.pendingPointer(ptr, 0).latest)
	require.Equal(t, uint64(5), p.pendingPointer(ptr, 0).sequential)

	// Recording LSN 9 with a publisher registered before Truncate(7) must be
	// dropped because Truncate(7) truncated 9.
	genBeforeTrunc7 := p.beginStagedRecord()
	p.truncateStagedItemKeysAfter(7)
	p.recordStagedEnqueueOps(opsTrunc, 9, 1, genBeforeTrunc7)
	_, ok = p.lookupStagedItemKey(ikTrunc)
	require.False(t, ok, "truncated LSN 9 must be dropped after Truncate(7)")

	// Partial truncate below LSN 5 drops future late recordings for genAtStage2.
	genAtStage2 := p.beginStagedRecord()
	p.truncateStagedItemKeysAfter(4)
	ikLate := stqueue.HashItemID([]byte("late-lsn-5"))
	p.recordStagedEnqueueOps([]queueengine.WALOp{{
		Kind:    queueengine.OpEnqueue,
		ItemKey: ikLate,
		GroupID: [16]byte{3},
		Pointer: ptr,
	}}, 5, 1, genAtStage2)
	_, ok = p.lookupStagedItemKey(ikLate)
	require.False(t, ok, "LSN 5 must be dropped once Truncate(4) ran after genAtStage2")

	// Clear resets all history; any older truncGen must drop.
	genBeforeClear := p.beginStagedRecord()
	p.clearStagedItemKeys()
	ikCleared := stqueue.HashItemID([]byte("after-clear"))
	p.recordStagedEnqueueOps([]queueengine.WALOp{{
		Kind:    queueengine.OpEnqueue,
		ItemKey: ikCleared,
		GroupID: [16]byte{4},
		Pointer: ptr,
	}}, 1, 1, genBeforeClear)
	_, ok = p.lookupStagedItemKey(ikCleared)
	require.False(t, ok, "clearStagedItemKeys must invalidate all prior truncGens")

	// Exact active-publisher tracking across >64 truncations drops LSN 12
	// truncated by keepLSN=10 while preserving LSN 8 <= 10 and freeing history
	// once publishers complete.
	genOld1 := p.beginStagedRecord()
	genOld2 := p.beginStagedRecord()
	p.truncateStagedItemKeysAfter(10)
	for i := 0; i < 100; i++ {
		p.truncateStagedItemKeysAfter(100)
	}
	ikFoldDrop := stqueue.HashItemID([]byte("fold-drop-12"))
	p.recordStagedEnqueueOps([]queueengine.WALOp{{
		Kind:    queueengine.OpEnqueue,
		ItemKey: ikFoldDrop,
		GroupID: [16]byte{5},
		Pointer: ptr,
	}}, 12, 1, genOld1)
	_, ok = p.lookupStagedItemKey(ikFoldDrop)
	require.False(t, ok, "exact history must retain keepLSN=10 and drop LSN 12")

	ikFoldKeep := stqueue.HashItemID([]byte("fold-keep-8"))
	p.recordStagedEnqueueOps([]queueengine.WALOp{{
		Kind:    queueengine.OpEnqueue,
		ItemKey: ikFoldKeep,
		GroupID: [16]byte{6},
		Pointer: ptr,
	}}, 8, 1, genOld2)
	_, ok = p.lookupStagedItemKey(ikFoldKeep)
	require.True(t, ok, "exact history must still preserve LSN 8 <= keepLSN=10")

	p.stagedKeysMu.Lock()
	require.Empty(t, p.activeStagedTruncGens)
	require.Empty(t, p.stagedTruncHistory)
	p.stagedKeysMu.Unlock()
}

func TestReviewTruncationAfterReusedLSN(t *testing.T) {
	p := &queueGroupPartition{partLifecycleState: partLifecycleState{partID: 701}}
	ptr := makeTestPtr(201, 1)
	key := stqueue.HashItemID([]byte("surviving"))
	p.truncateStagedItemKeysAfter(10)
	gen := p.beginStagedRecord()
	for range 120 {
		p.truncateStagedItemKeysAfter(12)
	}
	p.recordStagedEnqueueOps([]queueengine.WALOp{{Kind: queueengine.OpEnqueue, ItemKey: key, Pointer: ptr, Sequential: true}}, 12, 1, gen)
	_, ok := p.lookupStagedItemKey(key)
	require.True(t, ok, "prior truncate must not hide surviving staged record after 120 truncations")
	require.Equal(t, uint64(12), p.pendingPointer(ptr, 0).sequential)

	p.stagedKeysMu.Lock()
	require.Empty(t, p.activeStagedTruncGens, "activeStagedTruncGens must drain after recordStagedEnqueueOps")
	require.Empty(t, p.stagedTruncHistory, "stagedTruncHistory must prune to empty when no active publishers remain")
	p.stagedKeysMu.Unlock()
}

func TestQueueGroupManualApplyWaitAndFlush(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_530_000, 0))
	backing := newTestQGroupBacking(9261)
	node := openTestQGroupNode(t, 926, "manual-n1", clk, backing, testQGroupOpts{
		usePebble:        false,
		deferEngineApply: false,
	})
	defer node.close()

	const partID partition.PartitionID = 621
	const ep1 partition.OwnershipEpoch = 1
	require.NoError(t, node.group.InitPartition(ctx, partID, ep1))
	node.group.MarkCPActivated(partID, ep1)

	ptr := makeTestPtr(221, 1)
	_, err := node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, "manual-1", clk.NowMS(), []byte("v1")))
	require.NoError(t, err)
	require.NoError(t, node.group.FlushPendingUpToContext(ctx, node.group.rt.CommittedLSN()))

	cl, err := node.group.ClaimBatch(ctx, partID, ep1, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 10_000,
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.NoError(t, node.group.AckLease(ctx, partID, ep1, queueengine.AckLeaseReq{
		ItemKey: cl.Items[0].ItemKey,
		Token:   cl.Items[0].Token,
	}))
	require.NoError(t, node.group.FlushPendingUpToContext(ctx, node.group.rt.CommittedLSN()))
}

func TestQueueGroupEnsureEngineEpochReadyFailsClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_540_000, 0))
	backing := newTestQGroupBacking(9262)
	node := openTestQGroupNode(t, 927, "epoch-fc-n1", clk, backing, testQGroupOpts{
		usePebble:        false,
		deferEngineApply: true,
	})
	defer node.close()

	const partID partition.PartitionID = 622
	const ep1 partition.OwnershipEpoch = 1
	require.NoError(t, node.group.InitPartition(ctx, partID, ep1))
	node.group.MarkCPActivated(partID, ep1)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))

	part := node.group.partition(partID)
	require.NotNil(t, part)

	// Simulate localEpoch ahead of qv2.OwnershipEpoch() with no pending
	// committed WAL records (appliedGroupLSN == CommittedLSN).
	part.mu.Lock()
	part.localEpoch = 2
	part.cpActivatedEpoch = 2
	part.epochControlLSN = 0
	part.mu.Unlock()

	err := node.group.ensureEngineEpochReady(ctx, part)
	require.ErrorIs(t, err, ErrPartFutureEpoch)

	_, err = node.group.preparePrimaryWrite(ctx, partID, 2)
	require.ErrorIs(t, err, ErrPartFutureEpoch)

	_, _, err = node.group.preparePrimaryRead(ctx, partID, 2)
	require.ErrorIs(t, err, ErrPartFutureEpoch)

	_, _, err = node.group.partitionForAccessContext(ctx, partID, 2, false)
	require.ErrorIs(t, err, ErrPartFutureEpoch)
}

func TestQueueGroupApplyUpToWaitingOnStageAndParallelDBMetaErr(t *testing.T) {
	ctx := context.Background()

	t.Run("WaitingOnStageWhenClampedByStagingInFlight", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_500_000, 0))
		backing := newTestQGroupBacking(9201)
		node := openTestQGroupNode(t, 920, "waitstage-n1", clk, backing, testQGroupOpts{
			usePebble:        false,
			deferEngineApply: true,
		})
		defer node.close()

		const partID partition.PartitionID = 601
		const ep1 partition.OwnershipEpoch = 1
		require.NoError(t, node.group.InitPartition(ctx, partID, ep1))
		node.group.MarkCPActivated(partID, ep1)
		require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))

		baseLSN := node.group.appliedGroupLSN.Load()
		targetLSN := baseLSN + 3
		node.group.stagingInFlightLSN.Store(baseLSN + 2)

		res := node.group.staging.Apply(targetLSN)
		require.NoError(t, res.Err)
		require.True(t, res.WaitingOnStage, "clamped applyUpTo must report WaitingOnStage=true")
		require.Equal(t, baseLSN+1, res.AppliedThrough)

		node.group.stagingInFlightLSN.Store(0)
		res = node.group.staging.Apply(targetLSN)
		require.NoError(t, res.Err)
		require.False(t, res.WaitingOnStage, "unclamped applyUpTo must report WaitingOnStage=false")
		require.Equal(t, targetLSN, res.AppliedThrough)
	})

	t.Run("ParallelWindowMarksSkipOnDBMetaErr", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_510_000, 0))
		backing := newTestQGroupBacking(9202)
		node := openTestQGroupNode(t, 921, "parerr-n1", clk, backing, testQGroupOpts{
			usePebble:        false,
			deferEngineApply: true,
		})
		defer node.close()

		const p1 partition.PartitionID = 611
		const p2 partition.PartitionID = 612
		const ep1 partition.OwnershipEpoch = 1
		require.NoError(t, node.group.InitPartition(ctx, p1, ep1))
		require.NoError(t, node.group.InitPartition(ctx, p2, ep1))
		node.group.MarkCPActivated(p1, ep1)
		node.group.MarkCPActivated(p2, ep1)
		require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))

		// Pause background applier so P1 and P2 enqueues queue into a single
		// multi-partition window in g.applyQueue.
		node.group.rt.PauseAndDrainApply()
		defer node.group.rt.ResumeApply()

		_, err := node.group.Enqueue(ctx, p1, ep1, makeTestEnqueueReq(makeTestPtr(211, 1), "par-p1", clk.NowMS(), []byte("v1")))
		require.NoError(t, err)
		_, err = node.group.Enqueue(ctx, p2, ep1, makeTestEnqueueReq(makeTestPtr(212, 1), "par-p2", clk.NowMS(), []byte("v2")))
		require.NoError(t, err)

		beforeApplied := node.group.appliedGroupLSN.Load()
		node.group.applyQ.Lock()
		entries := node.group.applyQ.EntriesLocked()
		require.Len(t, entries, 2)
		window := append([]queueGroupApplyEntry(nil), entries...)
		node.group.applyQ.Unlock()

		// Swap g.memDB to a closed MemDB while keeping partition handles on the
		// live DB so per-partition parallel applies succeed while the final
		// setDBGroupAppliedLSN fails with pebblepool.ErrClosed.
		closedPool, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		closedDB := closedPool.DBForGroup(9999)
		require.NoError(t, closedDB.Close())

		origDB := node.group.memDB
		node.group.memDB = closedDB
		err = node.group.applyParallelQueueWindow(ctx, window)
		node.group.memDB = origDB

		require.ErrorIs(t, err, pebblepool.ErrClosed)
		require.Equal(t, beforeApplied, node.group.appliedGroupLSN.Load(), "appliedGroupLSN must not advance on setDBGroupAppliedLSN error")

		node.group.applyQ.Lock()
		entries = node.group.applyQ.EntriesLocked()
		require.Len(t, entries, 2, "applyQueue heads must not be popped on setDBGroupAppliedLSN error")
		require.True(t, entries[0].skip, "already-applied entry 0 must be marked skip=true")
		require.True(t, entries[1].skip, "already-applied entry 1 must be marked skip=true")
		node.group.applyQ.Unlock()
		require.Equal(t, 0, node.group.applyQ.PendingForPartition(p1), "marking skip=true must decrement pendingByPart for p1")
		require.Equal(t, 0, node.group.applyQ.PendingForPartition(p2), "marking skip=true must decrement pendingByPart for p2")

		// Subsequent applyUpTo retry on the healthy DB drains the skip=true entries
		// cleanly without re-applying them.
		require.NoError(t, node.group.applyUpTo(window[len(window)-1].lsn))
		require.Equal(t, window[len(window)-1].lsn, node.group.appliedGroupLSN.Load())
	})
}

func TestNodeDormantQueueGroupScrubWakeup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_520_000, 0))
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "coord-1",
		LeaderAddr: "coord-1:9000",
		LeaseTTL:   time.Hour,
		MaxDrift:   50 * time.Millisecond,
	})
	mt := NewMemTransport(clk)
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          []NodeRow{{ID: "dormant-scrub-n1", Addr: "dormant-scrub-n1:9000", AZ: "az-a", BootID: "b1", Voter: true}},
		RF:             1,
		NumQueueShards: 1,
		LeaseTTLMS:     time.Hour.Milliseconds(),
		MaxDriftMS:     (50 * time.Millisecond).Milliseconds(),
	})
	require.NoError(t, err)

	node, err := NewNode(NodeConfig{
		NodeID:      "dormant-scrub-n1",
		Addr:        "dormant-scrub-n1:9000",
		AZ:          "az-a",
		BootID:      "b1",
		Clock:       clk,
		Coordinator: coord,
		Transport:   mt.Client("dormant-scrub-n1:9000"),
		WALFS:       sim.NewSimFS(sim.NewRand(9251)),
		ShardFSFactory: func(shardID uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			s := uint64(9251) + uint64(shardID)*19
			return sim.NewSimFS(sim.NewRand(s + 1)), sim.NewSimFS(sim.NewRand(s + 2)), sim.NewSimFS(sim.NewRand(s + 3)), nil
		},
		ReportInterval:              24 * time.Hour,
		KVCommitPersistInterval:     24 * time.Hour,
		KVSweepInterval:             24 * time.Hour,
		QueueLeaderInterval:         24 * time.Hour,
		QueueMaintInterval:          24 * time.Hour,
		RunMaintInterval:            -1,
		KeyTTL:                      24 * time.Hour,
		KVCacheBytes:                32 << 20,
		KVMinBlockCacheBytes:        4 << 20,
		KVMemTableBytes:             2 << 20,
		QueueUseMemCold:             true,
		QueueUseMemColdIndex:        true,
		QueueColdIndexMemTableBytes: 2 << 20,
		QueueDirectColdLeadMS:       60_000,
		QueueColdLogSegmentBytes:    8 << 10,
	})
	require.NoError(t, err)
	defer func() { _ = node.Close() }()
	mt.Register(node.Addr(), node.HandleRPC)
	require.NoError(t, node.Start(ctx))

	tbl := coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]

	require.Eventually(t, func() bool {
		ms := node.mountedShardFast(sid)
		return ms != nil && ms.replica != nil && ms.replica.Mode() == ModePrimary && ms.replica.IsOpen()
	}, 5*time.Second, 5*time.Millisecond)

	qg := node.QueueGroup(sid)
	require.NotNil(t, qg)
	qg.OnBecamePrimary()
	parts := qg.sortedPartitionsSnapshot()
	require.NotEmpty(t, parts)
	partID := parts[0].partID
	ep, ok := parts[0].activePrimaryEpoch()
	require.True(t, ok)

	// Enqueue direct-to-cold items and seal the segment so the shard becomes
	// dormant with a sealed coldlog segment on disk.
	ptr := makeTestPtr(251, 1)
	payload := bytes.Repeat([]byte{'s'}, 1024)
	for i := range 8 {
		_, err := qg.Enqueue(ctx, partID, ep, makeTestEnqueueReq(
			ptr, fmt.Sprintf("dormant-item-%02d", i), clk.NowMS()+120_000+int64(i), payload,
		))
		require.NoError(t, err)
	}
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	_, err = qg.Checkpoint(ctx)
	require.NoError(t, err)
	clk.Advance(time.Minute)
	_, err = qg.SealIdleOlderThan(time.Second)
	require.NoError(t, err)
	require.True(t, qg.HasSealedColdSegments())

	// Wait for background apply to finish marking runtimeDirty, then drain
	// runtimeDirty and queueMaintDirty so the shard is genuinely dormant.
	require.Eventually(t, func() bool {
		return qg.rt.AppliedLSN() >= qg.rt.CommittedLSN()
	}, 5*time.Second, time.Millisecond)
	node.fanoutRuntimeDirty()
	node.queueMaintDirty.Remove(sid)
	node.queueMaintVisitedShards.Store(0)
	nowMono := int64(clk.MonoNow())
	node.lastQueueScrubCheckMono.Store(nowMono)
	qg.lastScrubMono.Store(nowMono)

	// Corrupt a byte inside the sealed segment file on disk.
	partFS := parts[0].partFS
	names, err := partFS.List()
	require.NoError(t, err)
	var segName string
	for _, name := range names {
		if strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".dat") {
			segName = name
			break
		}
	}
	require.NotEmpty(t, segName)
	f, err := partFS.Open(segName)
	require.NoError(t, err)
	var b [1]byte
	_, err = f.Pread(b[:], int64(coldlog.HeaderSize+32))
	require.NoError(t, err)
	b[0] ^= 0xFF
	_, err = f.Pwrite(b[:], int64(coldlog.HeaderSize+32))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Short advance (< 30s): idle runQueueMaintPass stays O(1), visits 0 shards,
	// and does not trigger dormant scrubbing yet.
	clk.Advance(5 * time.Second)
	node.runQueueMaintPass(ctx)
	require.Zero(t, node.queueMaintVisitedShards.Load())
	require.False(t, qg.ColdHalted())

	// Coarse advance (> 30s per pass across all sealed segments): dormant shard
	// wakes up via runQueueMaintPass and catches the corrupt segment.
	for range len(names) + 2 {
		clk.Advance(defaultQueueColdScrubInterval + time.Second)
		node.runQueueMaintPass(ctx)
		if qg.ColdHalted() {
			break
		}
	}
	require.True(t, qg.ColdHalted(), "coarse dormant scrub wakeup must detect corruption on idle shard")
	require.Zero(t, node.queueMaintVisitedShards.Load(), "dormant scrub must not inflate dirty maint visited counter")
}

func TestQueueGroupPersistCommitCoalescesConcurrentWaiters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 2, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mp.Close() })

	g, ps := openIsolationGroup(t, 7821, 1, clk, mp, 1)
	partID := ps[0]
	ptr := makeTestPtr(252, 1)
	payload := bytes.Repeat([]byte{'p'}, 128)

	// Stage and commit 32 deferred enqueues without forcing per-item PersistCommit yet.
	const n = 32
	for i := range n {
		_, err := g.Enqueue(ctx, partID, 1, makeTestEnqueueReq(
			ptr, fmt.Sprintf("coalesce-item-%02d", i), clk.NowMS()+int64(i), payload,
		))
		require.NoError(t, err)
	}
	committed := g.rt.CommittedLSN()
	require.GreaterOrEqual(t, committed, uint64(n))

	// Fan out 32 concurrent persistCommitCoalesced callers targeting ascending
	// LSNs up to committed and verify all complete cleanly and reach committed.
	var wg sync.WaitGroup
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := range n {
		target := committed - uint64(n-1-i)
		wg.Add(1)
		go func(lsn uint64) {
			defer wg.Done()
			<-start
			errs <- g.persistCommitCoalesced(ctx, lsn)
		}(target)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.GreaterOrEqual(t, g.rt.PersistedCommittedLSN(), committed)

	// Verify context cancellation unblocks a waiter waiting on an in-flight leader
	// without disturbing the leader's flight.
	g.persistCommitMu.Lock()
	blocker := &partPersistFlight{done: make(chan struct{})}
	g.persistCommitFlight = blocker
	g.persistCommitMu.Unlock()

	waitCtx, waitCancel := context.WithCancel(ctx)
	waitErr := make(chan error, 1)
	go func() {
		waitErr <- g.persistCommitCoalesced(waitCtx, committed+1)
	}()
	waitCancel()
	select {
	case err := <-waitErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter did not unblock from persistCommitCoalesced")
	}

	g.persistCommitMu.Lock()
	if g.persistCommitFlight == blocker {
		g.persistCommitFlight = nil
	}
	g.persistCommitMu.Unlock()
	close(blocker.done)
}

// TestQueueGroupScavengeMissingColdRowLatchesNeedsCatchupAndFences is the
// C-P1-1 regression test proving that QueueGroup.Scavenge returning
// ErrMissingColdRow latches NeedsCatchup()==true and IsFenced()==true on the
// shard runtime and wakes node status reporting via runQueueGroupLeaderTick.
func TestQueueGroupScavengeMissingColdRowLatchesNeedsCatchupAndFences(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_500_000, 0))
	backing := newTestQGroupBacking(9141)
	node := openTestQGroupNode(t, 9141, "scav-catchup-n1", clk, backing, testQGroupOpts{
		usePebble:        true,
		directColdLeadMS: 1_000,
	})
	defer node.close()

	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	require.NoError(t, node.group.InitPartition(ctx, partID, epoch))
	node.group.MarkCPActivated(partID, epoch)

	ptr := makeTestPtr(141, 1)
	t0 := clk.NowMS()
	enq, err := node.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("corrupt-cold-scav-1"),
		GroupID: [16]byte{0x91, 0x41, 0x01},
		AtMS:    t0 + 5_000, // > directColdLeadMS -> direct-cold
		Payload: bytes.Repeat([]byte{'c'}, 256),
	})
	require.NoError(t, err)
	require.True(t, enq.DirectCold)

	clk.Advance(10 * time.Second)
	cb, err := node.group.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 5_000,
		ClientID:   "w-corrupt",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)

	part := node.group.partition(partID)
	require.NotNil(t, part)
	ip, ok := part.qv2.GetInProg(enq.ItemKey)
	require.True(t, ok)
	require.True(t, ip.IsCold)
	require.NotZero(t, ip.QueueID)

	// Corrupt ONLY the 0x7B exact-item row directly while the confirmed cold lease is live.
	require.NoError(t, part.coldStore.DeleteDirectForRestore(ctx, ip.QueueID, ip.AtMS, enq.ItemKey, ip.EnqueueSeq))

	// Advance past lease expiry and invoke QueueGroup.Scavenge:
	// must return ErrMissingColdRow (wrapping shard.ErrNeedsCatchup), latch
	// NeedsCatchup()==true and IsFenced()==true, and block subsequent writes.
	clk.Advance(10 * time.Second)
	require.False(t, node.group.NeedsCatchup())
	require.False(t, node.group.IsFenced())

	_, err = node.group.Scavenge(ctx, partID, epoch, stqueue.ScavengeReq{})
	require.ErrorIs(t, err, queueengine.ErrMissingColdRow)
	require.ErrorIs(t, err, shard.ErrNeedsCatchup)
	require.True(t, node.group.NeedsCatchup(), "QueueGroup.Scavenge on ErrMissingColdRow must latch NeedsCatchup")
	require.True(t, node.group.IsFenced(), "QueueGroup.Scavenge on ErrMissingColdRow must fence the shard")
	require.True(t, node.group.rt.NeedsCatchup())
	require.True(t, node.group.rt.Fenced())

	// Subsequent primary writes must be rejected cleanly as fenced.
	_, werr := node.group.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("after-latch-1"),
		GroupID: [16]byte{0x91, 0x41, 0x02},
		AtMS:    clk.NowMS(),
		Payload: []byte("blocked"),
	})
	require.Error(t, werr)
}

// TestQueueGroupSetRoleFollowerAndOnPointerEmptyClearPtrToPart is the C-P2-1
// regression test verifying that SetRole(RoleFollower) clears ptrToPart and
// that queueGroupReadySink.OnPointerEmpty removes ptrToPart entries even when
// the group is a follower.
func TestQueueGroupSetRoleFollowerAndOnPointerEmptyClearPtrToPart(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_500_000, 0))
	backing := newTestQGroupBacking(9142)
	node := openTestQGroupNode(t, 9142, "ptr-part-clear-n1", clk, backing, testQGroupOpts{
		usePebble: true,
	})
	defer node.close()

	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	require.NoError(t, node.group.InitPartition(ctx, partID, epoch))
	node.group.MarkCPActivated(partID, epoch)

	g := node.group
	part := g.partition(partID)
	ptr1 := makeTestPtr(142, 1)
	ptr2 := makeTestPtr(142, 2)

	g.notePointerPartition(ptr1, partID)
	g.notePointerPartition(ptr2, partID)
	g.ptrPartMu.RLock()
	require.Equal(t, 2, len(g.ptrToPart))
	g.ptrPartMu.RUnlock()

	// Stepping down to RoleFollower must clear ptrToPart immediately.
	g.SetRole(queueengine.RoleFollower)
	g.ptrPartMu.RLock()
	require.Equal(t, 0, len(g.ptrToPart), "SetRole(RoleFollower) must clear ptrToPart")
	g.ptrPartMu.RUnlock()

	// Even while RoleFollower, queueGroupReadySink.OnPointerEmpty must remove
	// any ptrToPart entry for the emptied pointer.
	g.notePointerPartition(ptr1, partID)
	sink := queueGroupReadySink{group: g, part: part, hub: g.readyHub}
	sink.OnPointerEmpty(ptr1)
	g.ptrPartMu.RLock()
	_, stillPresent := g.ptrToPart[ptr1]
	require.False(t, stillPresent, "OnPointerEmpty must delete ptrToPart even when RoleFollower")
	require.Equal(t, 0, len(g.ptrToPart))
	g.ptrPartMu.RUnlock()
}

// TestQueueGroupWindowedBulkCancelSweepsAcrossMaintTicksToZeroAndRecycle is the
// C-P1-2 regression test proving that a >4,096-row windowed BulkCancel on a
// sealed segment with >=50% post-tick-1 live ratio keeps HasMaintenanceWork()==true
// and queueMaintDirty scheduled, and finishes sweeping across subsequent
// production runQueueGroupMaintTick ticks all the way to 0 rows and a recycled
// segment.
func TestQueueGroupWindowedBulkCancelSweepsAcrossMaintTicksToZeroAndRecycle(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_600_000, 0))
	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "coord-1",
		LeaderAddr: "coord-1:9000",
		LeaseTTL:   time.Hour,
		MaxDrift:   50 * time.Millisecond,
	})
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          []NodeRow{{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true}},
		RF:             1,
		NumQueueShards: 1,
		LeaseTTLMS:     time.Hour.Milliseconds(),
		MaxDriftMS:     (50 * time.Millisecond).Milliseconds(),
	})
	require.NoError(t, err)
	tbl := coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]

	node, err := NewNode(NodeConfig{
		NodeID:      "n1",
		Addr:        "n1:9000",
		AZ:          "az-a",
		BootID:      "b1",
		Clock:       clk,
		Coordinator: coord,
		Transport:   mt.Client("n1:9000"),
		WALFS:       sim.NewSimFS(sim.NewRand(9143)),
		ShardFSFactory: func(shardID uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			s := uint64(9145) + uint64(shardID)*17
			return sim.NewSimFS(sim.NewRand(s + 1)), sim.NewSimFS(sim.NewRand(s + 2)), sim.NewSimFS(sim.NewRand(s + 3)), nil
		},
		ReportInterval:              24 * time.Hour,
		KVCommitPersistInterval:     24 * time.Hour,
		KVSweepInterval:             24 * time.Hour,
		QueueLeaderInterval:         24 * time.Hour,
		QueueMaintInterval:          24 * time.Hour,
		RunMaintInterval:            -1,
		KeyTTL:                      24 * time.Hour,
		KVCacheBytes:                32 << 20,
		KVMinBlockCacheBytes:        4 << 20,
		KVMemTableBytes:             2 << 20,
		QueueUseMemCold:             true,
		QueueUseMemColdIndex:        true,
		QueueColdIndexMemTableBytes: 2 << 20,
		QueueDirectColdLeadMS:       1_000,
		QueueColdLogSegmentBytes:    16 << 20, // single sealed segment holds all 9,000 rows
		QueueColdLogSealIdleAge:     50 * time.Millisecond,
	})
	require.NoError(t, err)
	mt.Register("n1:9000", node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })
	require.NoError(t, node.Start(ctx))

	require.Eventually(t, func() bool {
		clk.Advance(5 * time.Millisecond)
		rep := node.Replica(sid)
		qg := node.QueueGroup(sid)
		return rep != nil && rep.IsOpen() && qg != nil && !qg.IsFenced()
	}, 10*time.Second, 5*time.Millisecond)

	ms := node.mountedShardFast(sid)
	require.NotNil(t, ms)
	qg := ms.queueGroup
	require.NotNil(t, qg)
	parts := qg.sortedPartitionsSnapshot()
	require.NotEmpty(t, parts)
	part := parts[0]
	ep, ok := part.activePrimaryEpoch()
	require.True(t, ok)

	// 15,000 direct-cold rows across 10 pointers under the same L4 scope split
	// across 3 sealed segments (5,000 rows per segment, 500 rows/ptr per segment,
	// well above the 256 inline BulkCancel threshold and below heavy-queue
	// promotion):
	//  - BulkCancel deletes 10*256 = 2,560 rows inline, leaving 12,440 live rows
	//    across 3 sealed segments (overall live ratio > 50%, well above 25%).
	//  - Immediately after reclaimShardWAL (coldGCDirty==false), HasMaintenanceWork()
	//    MUST be true solely due to HasUnsweptWindowedBulkCancels().
	//  - Tick 1 sweeps 4,096 rows and relocates at most DefaultGCMaxRelocateSegments(2),
	//    leaving >=1 sealed segment still live + HasUnsweptWindowedBulkCancels()==true
	//    + HasMaintenanceWork()==true + shard still in queueMaintDirty.
	//  - Subsequent production runQueueMaintPass ticks finish sweeping all rows,
	//    recycle all 3 sealed segments to 0 segments/0 bytes, and drop the shard
	//    cleanly from queueMaintDirty.
	const (
		numSegs      = 3
		numPtrs      = 10
		perPtrPerSeg = 500
		totalRows    = numSegs * numPtrs * perPtrPerSeg
		batchSize    = 250
		winStartMS   = int64(1_767_600_000_000)
		winEndMS     = int64(1_767_600_100_000)
	)
	basePtr := makeTestPtr(143, 1)
	t0 := clk.NowMS()
	payload := bytes.Repeat([]byte{'w'}, 64)
	globalIdx := 0
	for range numSegs {
		for pIdx := range numPtrs {
			ptr := basePtr
			ptr.KeyHash = uint64(pIdx + 1)
			for base := 0; base < perPtrPerSeg; base += batchSize {
				reqs := make([]stqueue.EnqueueReq, 0, batchSize)
				for range batchSize {
					idx := globalIdx
					globalIdx++
					// Encode ULID timestamp inside [winStartMS, winEndMS] into bytes[0:6].
					ts := uint64(winStartMS + int64(idx))
					var gid [16]byte
					gid[0] = byte(ts >> 40)
					gid[1] = byte(ts >> 32)
					gid[2] = byte(ts >> 24)
					gid[3] = byte(ts >> 16)
					gid[4] = byte(ts >> 8)
					gid[5] = byte(ts)
					gid[14] = byte(idx >> 8)
					gid[15] = byte(idx)
					reqs = append(reqs, stqueue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(fmt.Sprintf("wbc-item-%05d", idx)),
						GroupID: gid,
						AtMS:    t0 + 60_000,
						Payload: payload,
					})
				}
				_, err := qg.EnqueueBatch(ctx, part.partID, ep, reqs)
				require.NoError(t, err)
			}
		}
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		_, err = qg.Checkpoint(ctx)
		require.NoError(t, err)
		clk.Advance(time.Second)
		sealed, err := qg.SealIdleOlderThan(50 * time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, 1, sealed)
	}
	ptr := basePtr

	dsBefore := part.coldStore.DiskStats()
	require.Equal(t, numSegs, dsBefore.SealedSegments, "expected 3 sealed segments holding all 15,000 rows")
	var liveBefore uint32
	for _, s := range part.coldLog.ListSegments() {
		if s.Sealed {
			m, ok := part.coldStore.SegmentManifest(s.SegmentID)
			require.True(t, ok)
			liveBefore += m.LiveCount
		}
	}
	require.Equal(t, uint32(totalRows), liveBefore)

	// Run one clean maintenance pass before BulkCancel to establish idle baseline
	// (coldGCDirty==false, HasMaintenanceWork()==false, queueMaintDirty empty).
	node.queueMaintDirty.TakeDirty(nil)
	node.queueMaintDirty.MarkDirty(sid)
	node.runQueueMaintPass(ctx)
	require.False(t, part.coldGCDirty.Load())
	require.False(t, qg.HasMaintenanceWork())
	require.Zero(t, node.queueMaintDirty.Len())

	// Issue a windowed BulkCancel covering all 15,000 rows, then checkpoint it
	// through reclaimShardWAL + verify HasUnsweptWindowedBulkCancels & HasMaintenanceWork.
	require.NoError(t, qg.BulkCancel(ctx, part.partID, ep, stqueue.BulkCancelReq{
		GroupScope: ptr.Scope.L4,
		StartMS:    winStartMS,
		EndMS:      winEndMS,
	}))
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	require.NoError(t, node.reclaimShardWAL(ctx, qg))
	part.coldGCDirty.Store(false)
	// With coldlog v2 Meta Index Block framing on 64 B payloads, 12,440/15,000
	// live rows yields ~0.40 LiveRatio — still well above DefaultGCRelocateLiveRatio
	// (0.25), so HasMaintenanceWork depends solely on HasUnsweptWindowedBulkCancels.
	require.GreaterOrEqual(t, part.coldStore.DiskStats().LiveRatio, 0.35, "post-reclaim live ratio must stay well above 0.25 DefaultGCRelocateLiveRatio so HasMaintenanceWork depends on HasUnsweptWindowedBulkCancels")
	require.True(t, part.coldStore.HasUnsweptWindowedBulkCancels(), "committed >256-row windowed BulkCancel must report HasUnsweptWindowedBulkCancels()==true")
	require.True(t, qg.HasMaintenanceWork(), "HasMaintenanceWork() must be true for unswept windowed BulkCancel even when coldGCDirty is false")

	// Clear dirty set, mark once, and run Tick 1 via production runQueueGroupMaintTick.
	node.queueMaintDirty.TakeDirty(nil)
	node.queueMaintDirty.MarkDirty(sid)
	node.runQueueMaintPass(ctx)

	// After Tick 1: at least 1 sealed segment remains unrecycled,
	// HasUnsweptWindowedBulkCancels()==true, HasMaintenanceWork()==true, and shard
	// MUST remain scheduled in queueMaintDirty!
	require.GreaterOrEqual(t, part.coldStore.DiskStats().SealedSegments, 1, "at least 1 sealed segment must remain after tick 1")
	require.True(t, part.coldStore.HasUnsweptWindowedBulkCancels())
	require.True(t, qg.HasMaintenanceWork())
	require.Equal(t, 1, node.queueMaintDirty.Len(), "shard must remain in queueMaintDirty after partial windowed BulkCancel sweep")

	// Drive subsequent production runQueueMaintPass ticks with ZERO manual MarkDirty
	// calls until all 15,000 rows are swept, all sealed segments are recycled, and
	// the shard drops cleanly from queueMaintDirty!
	for tick := 2; tick <= 12; tick++ {
		if node.queueMaintDirty.Len() == 0 {
			break
		}
		node.runQueueMaintPass(ctx)
	}
	require.False(t, part.coldStore.HasUnsweptWindowedBulkCancels(), "all windowed BulkCancel rows must be swept")
	require.Zero(t, part.coldStore.DiskStats().SealedSegments, "all sealed segments must be physically recycled to 0 segments")
	require.Zero(t, part.coldStore.DiskStats().TotalSegmentBytes, "total segment bytes must return to 0")
	require.False(t, qg.HasMaintenanceWork(), "HasMaintenanceWork must return to false once swept and recycled")
	require.Zero(t, node.queueMaintDirty.Len(), "shard must drop cleanly from queueMaintDirty when idle")
}

// TestQueueGroupRunColdGCSparseSegmentRelocateIdleAgeAndSpacePressure verifies:
//  1. A sealed sparse segment with < 5% live ratio waits for RelocateIdleAge (10s)
//     under normal operation, keeping coldGCDirty, HasMaintenanceWork, and
//     queueMaintDirty alive until it relocates, then drops cleanly to idle.
//  2. A < 5%-live sealed segment that keeps draining before RelocateIdleAge elapses
//     reaches LiveCount == 0 and recycles for free with 0 relocations.
//  3. Under recoverable space pressure (ENOSPC/EDQUOT), QueueGroup.RunColdGC passes
//     RelocateIdleAge == 0 and relocates a < 5%-live sealed segment immediately.
func TestQueueGroupRunColdGCSparseSegmentRelocateIdleAgeAndSpacePressure(t *testing.T) {
	type sparseEnv struct {
		ctx  context.Context
		clk  *sim.SimClock
		node *Node
		sid  uint32
		qg   *QueueGroup
		part *queueGroupPartition
		ep   partition.OwnershipEpoch
		ptr  stqueue.PointerKey
	}

	setupSparse := func(t *testing.T, seed uint64, liveKeep int) *sparseEnv {
		t.Helper()
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_767_700_000, 0))
		mt := NewMemTransport(clk)
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "coord-1",
			LeaderAddr: "coord-1:9000",
			LeaseTTL:   time.Hour,
			MaxDrift:   50 * time.Millisecond,
		})
		_, err := coord.Propose(ctx, Command{
			Type:           CmdInit,
			Nodes:          []NodeRow{{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true}},
			RF:             1,
			NumQueueShards: 1,
			LeaseTTLMS:     time.Hour.Milliseconds(),
			MaxDriftMS:     (50 * time.Millisecond).Milliseconds(),
		})
		require.NoError(t, err)
		tbl := coord.Table()
		require.Len(t, tbl.QueueShardIDs, 1)
		sid := tbl.QueueShardIDs[0]

		node, err := NewNode(NodeConfig{
			NodeID:      "n1",
			Addr:        "n1:9000",
			AZ:          "az-a",
			BootID:      "b1",
			Clock:       clk,
			Coordinator: coord,
			Transport:   mt.Client("n1:9000"),
			WALFS:       sim.NewSimFS(sim.NewRand(seed)),
			ShardFSFactory: func(shardID uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				s := seed + 10 + uint64(shardID)*17
				return sim.NewSimFS(sim.NewRand(s + 1)), sim.NewSimFS(sim.NewRand(s + 2)), sim.NewSimFS(sim.NewRand(s + 3)), nil
			},
			ReportInterval:              24 * time.Hour,
			KVCommitPersistInterval:     24 * time.Hour,
			KVSweepInterval:             24 * time.Hour,
			QueueLeaderInterval:         24 * time.Hour,
			QueueMaintInterval:          24 * time.Hour,
			RunMaintInterval:            -1,
			KeyTTL:                      24 * time.Hour,
			KVCacheBytes:                32 << 20,
			KVMinBlockCacheBytes:        4 << 20,
			KVMemTableBytes:             2 << 20,
			QueueUseMemCold:             true,
			QueueUseMemColdIndex:        true,
			QueueColdIndexMemTableBytes: 2 << 20,
			QueueDirectColdLeadMS:       1_000,
			QueueColdLogSegmentBytes:    1 << 20,
			QueueColdLogSealIdleAge:     50 * time.Millisecond,
		})
		require.NoError(t, err)
		mt.Register("n1:9000", node.HandleRPC)
		t.Cleanup(func() { _ = node.Close() })
		require.NoError(t, node.Start(ctx))

		require.Eventually(t, func() bool {
			clk.Advance(5 * time.Millisecond)
			rep := node.Replica(sid)
			qg := node.QueueGroup(sid)
			return rep != nil && rep.IsOpen() && qg != nil && !qg.IsFenced()
		}, 10*time.Second, 5*time.Millisecond)

		ms := node.mountedShardFast(sid)
		require.NotNil(t, ms)
		qg := ms.queueGroup
		require.NotNil(t, qg)
		parts := qg.sortedPartitionsSnapshot()
		require.NotEmpty(t, parts)
		part := parts[0]
		ep, ok := part.activePrimaryEpoch()
		require.True(t, ok)

		ptr := makeTestPtr(149, 1)
		baseNow := clk.NowMS()
		payload := bytes.Repeat([]byte{'s'}, 512)
		reqs := make([]stqueue.EnqueueReq, 100)
		for i := range reqs {
			reqs[i] = makeTestEnqueueReq(ptr, fmt.Sprintf("sparse-%03d", i), baseNow+10_000+int64(i), payload)
		}
		_, err = qg.EnqueueBatch(ctx, part.partID, ep, reqs)
		require.NoError(t, err)
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		_, err = qg.Checkpoint(ctx)
		require.NoError(t, err)
		clk.Advance(100 * time.Millisecond)
		sealed, err := qg.SealIdleOlderThan(50 * time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, 1, sealed)

		// Advance clock so all 100 items are due, then claim & ack 100-liveKeep items.
		clk.Advance(20 * time.Second)
		toAck := 100 - liveKeep
		acked := 0
		for acked < toAck {
			batch := min(32, toAck-acked)
			cb, cerr := qg.ClaimBatch(ctx, part.partID, ep, queueengine.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   batch,
				LeaseTTLMS: 30_000,
				ClientID:   "sparse-worker",
			})
			require.NoError(t, cerr)
			require.NotEmpty(t, cb.Items)
			for _, it := range cb.Items {
				require.NoError(t, qg.AckLease(ctx, part.partID, ep, queueengine.AckLeaseReq{
					ItemKey:  it.ItemKey,
					Token:    it.Token,
					ClientID: "sparse-worker",
				}))
				acked++
			}
		}
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		_, err = qg.Checkpoint(ctx)
		require.NoError(t, err)

		segs := part.coldLog.ListSegments()
		require.Len(t, segs, 1)
		require.True(t, segs[0].Sealed)
		m, ok := part.coldStore.SegmentManifest(segs[0].SegmentID)
		require.True(t, ok)
		require.Equal(t, uint32(liveKeep), m.LiveCount)
		require.Equal(t, uint32(toAck), m.DeadCount)
		ratio := float64(m.LiveBytes) / float64(segs[0].FileSize)
		require.Less(t, ratio, 0.05, "test segment must have live ratio < 0.05")

		return &sparseEnv{
			ctx: ctx, clk: clk, node: node, sid: sid,
			qg: qg, part: part, ep: ep, ptr: ptr,
		}
	}

	t.Run("IdleBelow5PctWaitsForRelocateIdleAgeThenRelocatesAndReturnsToIdle", func(t *testing.T) {
		env := setupSparse(t, 9201, 2)

		env.node.queueMaintDirty.TakeDirty(nil)
		env.node.queueMaintDirty.MarkDirty(env.sid)

		// Tick 1 (T=0): <5%-live segment is deferred, NOT relocated, and stays scheduled.
		env.node.runQueueMaintPass(env.ctx)
		require.Zero(t, env.part.coldStore.DiskStats().RelocatedTotal, "must not relocate before RelocateIdleAge")
		require.True(t, env.part.coldGCDirty.Load(), "coldGCDirty must remain true while relocation is deferred")
		require.True(t, env.qg.HasMaintenanceWork(), "HasMaintenanceWork must remain true while waiting for RelocateIdleAge")
		require.Equal(t, 1, env.node.queueMaintDirty.Len(), "shard must remain in queueMaintDirty while waiting for RelocateIdleAge")

		// Tick 2 (T+5s): still deferred, NO manual MarkDirty needed.
		env.clk.Advance(5 * time.Second)
		env.node.runQueueMaintPass(env.ctx)
		require.Zero(t, env.part.coldStore.DiskStats().RelocatedTotal, "must not relocate at 5s < 10s")
		require.True(t, env.part.coldGCDirty.Load())
		require.True(t, env.qg.HasMaintenanceWork())
		require.Equal(t, 1, env.node.queueMaintDirty.Len())

		// Tick 3 (T+10s): RelocateIdleAge elapsed -> relocates & recycles old sparse segment!
		env.clk.Advance(5 * time.Second)
		env.node.runQueueMaintPass(env.ctx)
		ds := env.part.coldStore.DiskStats()
		require.Equal(t, uint64(1), ds.RelocatedTotal, "must relocate once 10s RelocateIdleAge elapses")
		require.Equal(t, uint64(1), ds.RecycledTotal, "must recycle old sparse segment after relocation")

		// Advance past sealIdleAge so the compacted destination segment seals, then
		// drive maintenance ticks with zero manual MarkDirty until idle.
		env.clk.Advance(100 * time.Millisecond)
		for range 6 {
			if env.node.queueMaintDirty.Len() == 0 {
				break
			}
			env.node.runQueueMaintPass(env.ctx)
		}
		require.False(t, env.part.coldGCDirty.Load(), "coldGCDirty must clear once compacted segment settles")
		require.False(t, env.qg.HasMaintenanceWork(), "HasMaintenanceWork must return false once idle")
		require.Zero(t, env.node.queueMaintDirty.Len(), "shard must drop cleanly from queueMaintDirty once idle")
	})

	t.Run("DrainingBelow5PctRecyclesForFreeWithoutRelocation", func(t *testing.T) {
		env := setupSparse(t, 9211, 3)

		env.node.queueMaintDirty.TakeDirty(nil)
		env.node.queueMaintDirty.MarkDirty(env.sid)

		// Tick 1 (T=0): 3 live (<5%) -> deferred.
		env.node.runQueueMaintPass(env.ctx)
		require.Zero(t, env.part.coldStore.DiskStats().RelocatedTotal)
		require.True(t, env.qg.HasMaintenanceWork())
		require.Equal(t, 1, env.node.queueMaintDirty.Len())

		ackOne := func() {
			t.Helper()
			cb, err := env.qg.ClaimBatch(env.ctx, env.part.partID, env.ep, queueengine.ClaimBatchReq{
				Pointer:    env.ptr,
				MaxItems:   1,
				LeaseTTLMS: 30_000,
				ClientID:   "sparse-drain",
			})
			require.NoError(t, err)
			require.Len(t, cb.Items, 1)
			require.NoError(t, env.qg.AckLease(env.ctx, env.part.partID, env.ep, queueengine.AckLeaseReq{
				ItemKey:  cb.Items[0].ItemKey,
				Token:    cb.Items[0].Token,
				ClientID: "sparse-drain",
			}))
			require.NoError(t, env.qg.FlushPendingReplicatedContext(env.ctx))
			_, err = env.qg.Checkpoint(env.ctx)
			require.NoError(t, err)
		}

		// Drain 1 item every 5s (< 10s RelocateIdleAge): must never relocate.
		for range 2 {
			env.clk.Advance(5 * time.Second)
			ackOne()
			env.node.runQueueMaintPass(env.ctx)
			require.Zero(t, env.part.coldStore.DiskStats().RelocatedTotal, "actively draining <5%%-live segment must not relocate")
			require.True(t, env.qg.HasMaintenanceWork())
			require.Equal(t, 1, env.node.queueMaintDirty.Len())
		}

		// Drain the final item: segment reaches LiveCount == 0 and recycles for free!
		env.clk.Advance(5 * time.Second)
		ackOne()
		env.node.runQueueMaintPass(env.ctx)
		ds := env.part.coldStore.DiskStats()
		require.Zero(t, ds.RelocatedTotal, "drained <5%%-live segment must incur 0 relocations")
		require.Equal(t, uint64(1), ds.RecycledTotal, "drained segment must recycle for free")
		require.Zero(t, ds.TotalSegmentBytes)

		// Next tick settles to idle.
		for range 4 {
			if env.node.queueMaintDirty.Len() == 0 {
				break
			}
			env.node.runQueueMaintPass(env.ctx)
		}
		require.False(t, env.qg.HasMaintenanceWork())
		require.Zero(t, env.node.queueMaintDirty.Len())
	})

	t.Run("RecoverableSpacePressureRelocatesBelow5PctImmediately", func(t *testing.T) {
		env := setupSparse(t, 9221, 2)

		// Inject recoverable ENOSPC error on the runtime.
		env.qg.Runtime().RecordReadError(fmt.Errorf("coldlog write: %w", syscall.ENOSPC))
		require.ErrorIs(t, env.qg.UnhealthyError(), syscall.ENOSPC)

		// With zero clock advance, RunColdGC must use RelocateIdleAge == 0 and
		// relocate + recycle the <5%-live segment immediately.
		st, err := env.qg.RunColdGC(env.ctx, 50*time.Millisecond)
		require.NoError(t, err)
		require.Equal(t, 1, st.RelocatedSegments, "space pressure GC must relocate <5%%-live segment immediately")
		require.Zero(t, st.DeferredRelocations, "space pressure GC must not defer relocations")
		require.Equal(t, 1, st.RecycledSegments, "space pressure GC must recycle old sparse segment immediately")
	})
}

func TestQueueGroupDeferredPreEncodePatchFirstSeqAndTiming(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_767_540_000, 0))
	backing := newTestQGroupBacking(9291)
	node := openTestQGroupNode(t, 929, "preenc-n1", clk, backing, testQGroupOpts{
		usePebble:        false,
		deferEngineApply: true,
	})
	defer node.close()

	const partID partition.PartitionID = 629
	const ep1 partition.OwnershipEpoch = 1
	require.NoError(t, node.group.InitPartition(ctx, partID, ep1))
	node.group.MarkCPActivated(partID, ep1)
	node.group.ResetStageTiming()

	ptr := makeTestPtr(229, 1)
	const workers = 6
	const perWorker = 8

	// Drive concurrent single Enqueue, EnqueueBatch, and duplicate-item
	// collisions through stageDeferredQueueOps to verify off-lock pre-encode +
	// in-place PatchEnvelopeFirstSeq produces valid contiguous envelopes.
	var (
		wg        sync.WaitGroup
		seqMu     sync.Mutex
		seqs      = make(map[partition.PartitionSeq]struct{}, workers*perWorker)
		dupKey    = "preenc-shared-dup"
		dupOKs    atomic.Int32
		dupErrs   atomic.Int32
		errCh     = make(chan error, workers*(perWorker+2))
	)
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			// Concurrent duplicate race hitting lookupAnyStagedItemKey / needWait.
			_, derr := node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, dupKey, clk.NowMS(), []byte("dup-payload")))
			if derr == nil {
				dupOKs.Add(1)
			} else if errors.Is(derr, stqueue.ErrDuplicateItem) {
				dupErrs.Add(1)
			} else {
				errCh <- fmt.Errorf("worker %d dup enqueue: %w", worker, derr)
				return
			}

			for i := range perWorker {
				id := fmt.Sprintf("w%d-item-%d", worker, i)
				payload := bytes.Repeat([]byte{byte('a' + (worker+i)%26)}, 1024)
				if i%4 == 0 {
					reqs := []stqueue.EnqueueReq{
						makeTestEnqueueReq(ptr, id+"-b0", clk.NowMS(), payload),
						makeTestEnqueueReq(ptr, id+"-b1", clk.NowMS(), payload),
					}
					resps, err := node.group.EnqueueBatch(ctx, partID, ep1, reqs)
					if err != nil {
						errCh <- fmt.Errorf("worker %d batch %d: %w", worker, i, err)
						return
					}
					if len(resps) != 2 || resps[0].Seq != resps[1].Seq || !resps[0].Seq.Valid() {
						errCh <- fmt.Errorf("worker %d batch %d invalid seqs: %+v", worker, i, resps)
						return
					}
					seqMu.Lock()
					if _, exists := seqs[resps[0].Seq]; exists {
						seqMu.Unlock()
						errCh <- fmt.Errorf("duplicate partition seq %d", resps[0].Seq)
						return
					}
					seqs[resps[0].Seq] = struct{}{}
					seqMu.Unlock()
					continue
				}
				resp, err := node.group.Enqueue(ctx, partID, ep1, makeTestEnqueueReq(ptr, id, clk.NowMS(), payload))
				if err != nil {
					errCh <- fmt.Errorf("worker %d enqueue %d: %w", worker, i, err)
					return
				}
				if !resp.Seq.Valid() {
					errCh <- fmt.Errorf("worker %d enqueue %d invalid seq %d", worker, i, resp.Seq)
					return
				}
				seqMu.Lock()
				if _, exists := seqs[resp.Seq]; exists {
					seqMu.Unlock()
					errCh <- fmt.Errorf("duplicate partition seq %d", resp.Seq)
					return
				}
				seqs[resp.Seq] = struct{}{}
				seqMu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	require.Equal(t, int32(1), dupOKs.Load(), "exactly one concurrent duplicate enqueue must succeed")
	require.Equal(t, int32(workers-1), dupErrs.Load(), "remaining concurrent duplicates must fail with ErrDuplicateItem")
	require.Len(t, seqs, workers*perWorker)

	// Flush all deferred ops and drain every enqueued item via primary Claim + Ack.
	require.NoError(t, node.group.FlushPendingUpToContext(ctx, node.group.rt.CommittedLSN()))

	wantItems := 1 + workers*(perWorker+perWorker/4) // 1 shared dup + singles + 2-item batches
	drained := 0
	for drained < wantItems {
		cl, err := node.group.ClaimBatch(ctx, partID, ep1, queueengine.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   32,
			LeaseTTLMS: 30_000,
			ClientID:   "preenc-drain",
		})
		require.NoError(t, err)
		require.NotEmpty(t, cl.Items)
		for _, it := range cl.Items {
			require.NoError(t, node.group.AckLease(ctx, partID, ep1, queueengine.AckLeaseReq{
				ItemKey:  it.ItemKey,
				Token:    it.Token,
				ClientID: "preenc-drain",
			}))
			drained++
		}
	}
	require.Equal(t, wantItems, drained)
	require.NoError(t, node.group.FlushPendingUpToContext(ctx, node.group.rt.CommittedLSN()))

	// Verify stage timing diagnostics remain populated and no staged-trunc tokens leaked.
	timing := node.group.StageTimingSnapshot()
	require.GreaterOrEqual(t, timing.StageOpsCount, uint64(workers*(perWorker+1)))
	require.Positive(t, timing.StageMuHoldNS)
	require.Positive(t, timing.PrevalidateNS)
	require.Positive(t, timing.StageWALNS)

	part := node.group.partition(partID)
	require.NotNil(t, part)
	part.stagedKeysMu.Lock()
	require.Empty(t, part.activeStagedTruncGens)
	require.Empty(t, part.stagedTruncHistory)
	part.stagedKeysMu.Unlock()
}

// TestQueueGroupDeferredFarFutureDoesNotSuppressDueWake verifies that a
// far-future direct-cold deferred enqueue never suppresses the authoritative
// ReadyHub wake when an unrelated due-now item subsequently becomes ready
// (regression test for deferredWakeCredits + OnReadyEventQuiet lost wakes).
func TestQueueGroupDeferredFarFutureDoesNotSuppressDueWake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	tc := newQueueTCPCluster(t, 1, 1, 1)
	sid := tc.client.QueueShardIDs()[0]
	tbl := tc.coord.Table()
	sr, ok := tbl.Shard(sid)
	require.True(t, ok)

	node := tc.nodes[sr.Primary]
	qg := node.QueueGroup(sid)
	require.NotNil(t, qg)

	g0 := findQueueGroupForShard(t, tbl, sid, 811)
	ptrFar := makeQueuePointerForGroup(g0, 1, 1)
	ptrDue := makeQueuePointerForGroup(g0, 1, 2)
	pid, ep := queueGroupPartitionForScope(t, tbl, qg, g0)

	// Enqueue and claim an item on ptrDue so we can later trigger a Requeue
	// (which fires ReadySink.OnPointerReady without going through stageDeferredQueueOps).
	nowMS := tc.clk.NowMS()
	enqDue, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrDue,
		ItemID:  []byte("due-requeue-item"),
		GroupID: testBytes16(0x91),
		AtMS:    nowMS - 10,
		Payload: []byte("due"),
	})
	require.NoError(t, err)
	cl, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:    ptrDue,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "requeue-holder",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)

	// Enqueue a far-future direct-cold item under DeferEngineApply (without
	// flushing apply yet) before parking a ClaimWorkNode long-poll waiter.
	_, err = qg.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
		Pointer: ptrFar,
		ItemID:  []byte("far-future-cold"),
		GroupID: testBytes16(0x92),
		AtMS:    nowMS + 10*60_000, // far beyond DirectColdLeadMS
		Payload: []byte("cold"),
	})
	require.NoError(t, err)

	// Start a long-polling ClaimWorkNode waiter with a long MaxWait (5s).
	type claimRes struct {
		resp stqueue.ClaimWorkResp
		err  error
	}
	resCh := make(chan claimRes, 1)
	go func() {
		resp, cerr := tc.client.QueueClaimWorkNode(ctx, sr.Primary, stqueue.ClaimWorkNodeReq{
			ShardIDs:   []uint32{sid},
			ClientID:   "wake-waiter",
			MaxItems:   1,
			LeaseTTLMS: 10_000,
			MaxWait:    5 * time.Second,
		})
		resCh <- claimRes{resp: resp.Resp, err: cerr}
	}()

	// Wait until the waiter is actually parked in nodeQueueWakeHub.
	waitCondReal(t, 2*time.Second, "ClaimWorkNode waiter parked", func() bool {
		return node.ClaimWorkNodeWaiters() == 1
	})

	// Requeue the leased item on ptrDue to be due immediately; the parked
	// ClaimWorkNode waiter MUST wake up promptly (well before the 5s MaxWait).
	start := clk.MonoNow()
	require.NoError(t, tc.client.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash: enqDue.ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
		NewAtMS:    tc.clk.NowMS() - 10,
		ClientID:   "requeue-holder",
	}))

	select {
	case got := <-resCh:
		elapsed := clk.MonoNow() - start
		require.NoError(t, got.err)
		require.Len(t, got.resp.Items, 1)
		require.Equal(t, enqDue.ItemIDHash, got.resp.Items[0].ItemIDHash)
		require.Less(t, elapsed, 2*time.Second, "ClaimWorkNode waiter must wake promptly on due-now Requeue after far-future enqueue")
	case <-time.After(3 * time.Second):
		t.Fatal("ClaimWorkNode waiter hung: far-future deferred enqueue suppressed due-now ReadyHub wake")
	}
}
