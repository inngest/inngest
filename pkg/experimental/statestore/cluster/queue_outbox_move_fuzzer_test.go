package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// =============================================================================
// Wave D — S-Fuzz-5: Durable Outbox × Move × SingleCut × RetiredThroughOpID
// Per-Step Crash/Move Fuzzer
// =============================================================================
//
// Env knobs:
//   QV2_OUTBOX_FUZZ_SEEDS  (default 4)
//   QV2_OUTBOX_FUZZ_STEPS  (default 35)
//   QV2_OUTBOX_FUZZ_TRACE=1
//
// Topology per seed:
//   - Two RF3 source groups (srcG1, srcG2) hosting 2 source partitions
//     (srcPartA=101, srcPartB=102) running the real durable outbox source state
//     machine (0x50 pending intents, 0x51 anchor guards, 0x52 AckedThroughOpID,
//     0x53 sparse resolved, 0x02 anchor records) inside atomic 0xF1 WAL batches.
//   - Two RF3 destination groups (dstG1, dstG2) hosting 2 destination Queue v2
//     partitions (dstPart1=201, dstPart2=202) with Pebble + ColdLog + Single-Cut
//     + DeferEngineApply=true.
//   - Exercises live 7-step moves of BOTH source and destination partitions
//     (including multi-hop G1 -> G2 -> G1 bounce-back moves), mid-Single-Cut
//     power-loss crashes & failovers, paginated RetireOutbox (HasMore==true),
//     delayed/reordered post-retirement duplicates, interleaved CancelItem /
//     CancelGroup / windowed BulkCancel, FinalizeOnEmpty, raw Pebble cold
//     bijection, RF3 Option C CompareLogicalState parity, and full post-drain
//     resource-return gates.

const (
	fuzzSrcPartA      partition.PartitionID = 101
	fuzzSrcPartB      partition.PartitionID = 102
	fuzzDstPart1      partition.PartitionID = 201
	fuzzDstPart2      partition.PartitionID = 202
	fuzzClientSrcPart partition.PartitionID = 900

	// Source-side custom OpKinds executed atomically via 0xF1 WAL batches on
	// source partitions (srcPartA, srcPartB).
	fuzzOpSrcStage          outbox.OpKind = 301
	fuzzOpSrcResolve        outbox.OpKind = 302
	fuzzOpSrcAbort          outbox.OpKind = 303
	fuzzOpSrcImplicitCommit outbox.OpKind = 304
)

// -----------------------------------------------------------------------------
// Crashable RF3 QueueGroup Harness (PowerLossDropAll + PowerLossReorderSubset)
// -----------------------------------------------------------------------------

type outboxFuzzBacking struct {
	walFS     *sim.SimFS
	metaFS    *sim.SimFS
	pebbleFS  *vfs.MemFS
	coldFSMu  sync.Mutex
	coldFSMap map[partition.PartitionID]*sim.SimFS
	seed      uint64
	frozen    bool
}

func newOutboxFuzzBacking(seed uint64) *outboxFuzzBacking {
	return &outboxFuzzBacking{
		walFS:     sim.NewSimFS(sim.NewRand(seed + 1)),
		metaFS:    sim.NewSimFS(sim.NewRand(seed + 2)),
		pebbleFS:  vfs.NewCrashableMem(),
		coldFSMap: make(map[partition.PartitionID]*sim.SimFS),
		seed:      seed,
	}
}

func (b *outboxFuzzBacking) coldFSFor(partID partition.PartitionID) (sys.FileStore, error) {
	b.coldFSMu.Lock()
	defer b.coldFSMu.Unlock()
	if fs, ok := b.coldFSMap[partID]; ok {
		return fs, nil
	}
	fs := sim.NewSimFS(sim.NewRand(b.seed + 100 + uint64(partID)*17))
	if b.frozen {
		fs.InjectPermanentWriteError(syscall.EIO)
		fs.InjectPermanentSyncError(syscall.EIO)
	}
	b.coldFSMap[partID] = fs
	return fs, nil
}

// crashAndFreeze captures a linearizable power-loss snapshot of Pebble and
// crashes + freezes every SimFS so subsequent close() cannot flush post-crash
// state onto the crashed disk.
func (b *outboxFuzzBacking) crashAndFreeze(mode sim.PowerLossMode, unsyncedPct int, rng *rand.Rand) *vfs.MemFS {
	crashedPeb := b.pebbleFS.CrashClone(vfs.CrashCloneCfg{
		UnsyncedDataPercent: unsyncedPct,
		RNG:                 rng,
	})
	freeze := func(fs *sim.SimFS) {
		fs.Crash(mode)
		fs.InjectPermanentWriteError(syscall.EIO)
		fs.InjectPermanentSyncError(syscall.EIO)
	}
	freeze(b.walFS)
	freeze(b.metaFS)
	b.coldFSMu.Lock()
	b.frozen = true
	for _, fs := range b.coldFSMap {
		freeze(fs)
	}
	b.coldFSMu.Unlock()
	return crashedPeb
}

func (b *outboxFuzzBacking) restoreAfterCrash(crashedPeb *vfs.MemFS) {
	b.pebbleFS = crashedPeb
	b.walFS.ClearFaults()
	b.metaFS.ClearFaults()
	b.coldFSMu.Lock()
	b.frozen = false
	for _, fs := range b.coldFSMap {
		fs.ClearFaults()
	}
	b.coldFSMu.Unlock()
}

type outboxFuzzNode struct {
	nodeID  string
	groupID uint32
	backing *outboxFuzzBacking
	wal     *wal.WAL
	wc      *wal.NodeWALCoordinator
	pool    *pebblepool.Pool
	group   *QueueGroup
	fol     *Follower
}

type outboxFuzzGroupOpts struct {
	isSource           bool
	coldLogSegmentSize uint64
	directColdLeadMS   int64
	hotHeadMaxItems    int
}

func openOutboxFuzzNode(
	t *testing.T,
	groupID uint32,
	nodeID string,
	clk sys.Clock,
	backing *outboxFuzzBacking,
	role queueengine.Role,
	opts outboxFuzzGroupOpts,
) *outboxFuzzNode {
	t.Helper()
	w, err := wal.Open(backing.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)

	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{MaxNodeBytes: 4 << 20})
	require.NoError(t, err)

	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           fmt.Sprintf("qpool-%s-%d", nodeID, groupID),
		FS:            backing.pebbleFS,
		Class:         pebblepool.ClassQueue,
		NumDBs:        1,
		MemTableBytes: 1 << 20,
		Clock:         clk,
	})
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
		DeferEngineApply:   true,
		CommitTracking:     true,
		StartFenced:        true,
		InitialRole:        role,
		ArenaBudget:        queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{TotalBytes: 32 << 20}),
		ReadBufferPool:     readPool,
		PebbleDB:           pool.DBForGroup(groupID),
		PebbleFS:           backing.pebbleFS,
		SnapshotDir:        fmt.Sprintf("shard-%d/queue", groupID),
	}

	g, err := OpenQueueGroup(cfg)
	require.NoError(t, err)

	if opts.isSource {
		registerFuzzSourceHandlers(t, g)
	}

	return &outboxFuzzNode{
		nodeID:  nodeID,
		groupID: groupID,
		backing: backing,
		wal:     w,
		wc:      wc,
		pool:    pool,
		group:   g,
	}
}

func (n *outboxFuzzNode) close() {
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
}

type outboxFuzzRF3 struct {
	t       *testing.T
	groupID uint32
	clk     sys.Clock
	opts    outboxFuzzGroupOpts
	mt      *MemTransport
	nodes   []*outboxFuzzNode
	primary int
	term    uint64
	rep     *Replicator
	tail    *Tail

	gateMu sync.Mutex
	gateCh chan struct{}
}

func newOutboxFuzzRF3(
	t *testing.T,
	groupID uint32,
	clk sys.Clock,
	opts outboxFuzzGroupOpts,
	seedBase uint64,
) *outboxFuzzRF3 {
	t.Helper()
	mt := NewMemTransport(clk)
	nodes := make([]*outboxFuzzNode, 3)
	for i := range 3 {
		nid := fmt.Sprintf("g%d-n%d", groupID, i+1)
		role := queueengine.RoleFollower
		if i == 0 {
			role = queueengine.RolePrimary
		}
		backing := newOutboxFuzzBacking(seedBase + uint64(i)*100)
		nodes[i] = openOutboxFuzzNode(t, groupID, nid, clk, backing, role, opts)
	}

	gate := make(chan struct{})
	close(gate)
	rf3 := &outboxFuzzRF3{
		t:       t,
		groupID: groupID,
		clk:     clk,
		opts:    opts,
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

func (r *outboxFuzzRF3) pauseRepl() {
	r.gateMu.Lock()
	select {
	case <-r.gateCh:
		r.gateCh = make(chan struct{})
	default:
	}
	r.gateMu.Unlock()
}

func (r *outboxFuzzRF3) resumeRepl() {
	r.gateMu.Lock()
	select {
	case <-r.gateCh:
	default:
		close(r.gateCh)
	}
	r.gateMu.Unlock()
}

func (r *outboxFuzzRF3) startTerm(primaryIdx int, term uint64) {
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

	_, preBarrierLSN, _, _ := pri.group.WALState()
	pri.group.Unfence(term)
	pri.group.OnBecamePrimary()
	bLSN, err := pri.group.AppendTermBarrier(term)
	require.NoError(r.t, err)

	tail := NewTail(8<<20, 8192)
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

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(r.t, rep.WaitCommitted(ctx, bLSN))
	r.waitFollowersCaughtUp(ctx, bLSN)
}

func (r *outboxFuzzRF3) primaryNode() *outboxFuzzNode { return r.nodes[r.primary] }

func (r *outboxFuzzRF3) followerNodes() []*outboxFuzzNode {
	out := make([]*outboxFuzzNode, 0, len(r.nodes)-1)
	for i, n := range r.nodes {
		if i != r.primary {
			out = append(out, n)
		}
	}
	return out
}

func (r *outboxFuzzRF3) waitFollowersCaughtUp(ctx context.Context, targetLSN uint64) {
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
	}, 5*time.Second, 5*time.Millisecond, "group %d followers did not catch up to LSN %d", r.groupID, targetLSN)
}

func (r *outboxFuzzRF3) flushAll(ctx context.Context) {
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

func (r *outboxFuzzRF3) markCPActivated(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	for _, n := range r.nodes {
		n.group.MarkCPActivated(partID, epoch)
	}
}

func (r *outboxFuzzRF3) failoverTo(newPrimaryIdx int, activeParts map[partition.PartitionID]partition.OwnershipEpoch) {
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
	for pid, ep := range activeParts {
		r.markCPActivated(pid, ep)
	}
}

// crashAndReopenReplica simulates a power-loss crash of replica idx (primary or
// follower) WITHOUT calling Checkpoint() first, reopens it from its crashed
// disk, elects a surviving replica if idx was primary, and catches everyone up.
func (r *outboxFuzzRF3) crashAndReopenReplica(
	ctx context.Context,
	idx int,
	mode sim.PowerLossMode,
	unsyncedPct int,
	rng *rand.Rand,
	activeParts map[partition.PartitionID]partition.OwnershipEpoch,
) {
	r.t.Helper()
	// Stop replicator before crashing so we control exact crash boundary.
	if r.rep != nil {
		r.rep.Stop()
		r.rep = nil
	}
	for _, n := range r.nodes {
		n.group.SetReplicationHook(nil)
		n.group.SetReadCommitWaiter(nil)
		_, _, _, _ = n.group.Fence()
	}

	victim := r.nodes[idx]
	nid := victim.nodeID
	backing := victim.backing
	crashedPeb := backing.crashAndFreeze(mode, unsyncedPct, rng)
	victim.close()
	backing.restoreAfterCrash(crashedPeb)

	reopened := openOutboxFuzzNode(r.t, r.groupID, nid, r.clk, backing, queueengine.RoleFollower, r.opts)
	r.nodes[idx] = reopened

	// Pick the highest (term, durableLSN) surviving replica as new primary.
	bestIdx := -1
	var bestTerm, bestLSN uint64
	for i, n := range r.nodes {
		wt, dlsn, _, _ := n.group.WALState()
		if bestIdx == -1 || wt > bestTerm || (wt == bestTerm && dlsn > bestLSN) {
			bestIdx = i
			bestTerm = wt
			bestLSN = dlsn
		}
	}
	r.startTerm(bestIdx, r.term+1)
	for pid, ep := range activeParts {
		r.markCPActivated(pid, ep)
	}
	r.flushAll(ctx)
}

// crashAllAndReopen simulates a simultaneous full-group power-loss crash across
// all 3 RF3 replicas (mid-Single-Cut, before Checkpoint!), reopens all 3 from
// crashed disks, elects the highest (term, durableLSN) replica, and recovers.
func (r *outboxFuzzRF3) crashAllAndReopen(
	ctx context.Context,
	mode sim.PowerLossMode,
	unsyncedPct int,
	rng *rand.Rand,
	activeParts map[partition.PartitionID]partition.OwnershipEpoch,
) {
	r.t.Helper()
	if r.rep != nil {
		r.rep.Stop()
		r.rep = nil
	}
	for _, n := range r.nodes {
		n.group.SetReplicationHook(nil)
		n.group.SetReadCommitWaiter(nil)
		_, _, _, _ = n.group.Fence()
	}

	crashedPebs := make([]*vfs.MemFS, len(r.nodes))
	nids := make([]string, len(r.nodes))
	backings := make([]*outboxFuzzBacking, len(r.nodes))
	for i, n := range r.nodes {
		nids[i] = n.nodeID
		backings[i] = n.backing
		crashedPebs[i] = n.backing.crashAndFreeze(mode, unsyncedPct, rng)
	}
	for _, n := range r.nodes {
		n.close()
	}
	for i := range r.nodes {
		backings[i].restoreAfterCrash(crashedPebs[i])
		r.nodes[i] = openOutboxFuzzNode(r.t, r.groupID, nids[i], r.clk, backings[i], queueengine.RoleFollower, r.opts)
	}

	bestIdx := 0
	var bestTerm, bestLSN uint64
	for i, n := range r.nodes {
		wt, dlsn, _, _ := n.group.WALState()
		if i == 0 || wt > bestTerm || (wt == bestTerm && dlsn > bestLSN) {
			bestIdx = i
			bestTerm = wt
			bestLSN = dlsn
		}
	}
	r.startTerm(bestIdx, r.term+1)
	for pid, ep := range activeParts {
		r.markCPActivated(pid, ep)
	}
	r.flushAll(ctx)
}

func (r *outboxFuzzRF3) close() {
	r.resumeRepl()
	if r.rep != nil {
		r.rep.Stop()
		r.rep = nil
	}
	for _, n := range r.nodes {
		n.close()
	}
}

// -----------------------------------------------------------------------------
// Source-Side Outbox Command Codecs & Atomic Handlers (0xF1 on Source Group)
// -----------------------------------------------------------------------------

// Anchor keys in source partition Pebble storage use family prefix 0x02 so they
// never collide with outbox keys (0x50..0x55) or coldstore keys (0x78..0x7C).
func fuzzAnchorPebbleKey(anchorKey []byte) []byte {
	k := make([]byte, 1+len(anchorKey))
	k[0] = 0x02
	copy(k[1:], anchorKey)
	return k
}

type fuzzSrcStageCmd struct {
	DestPartID partition.PartitionID
	Kind       outbox.OpKind
	AnchorKey  []byte
	Payload    []byte
}

func encodeFuzzSrcStageCmd(c fuzzSrcStageCmd) []byte {
	w := newBinWriter(16 + len(c.AnchorKey) + len(c.Payload))
	w.PutUint64(uint64(c.DestPartID))
	w.PutUint16(uint16(c.Kind))
	w.PutBytes(c.AnchorKey)
	w.PutBytes(c.Payload)
	return w.Buf
}

func decodeFuzzSrcStageCmd(raw []byte) (fuzzSrcStageCmd, error) {
	r := newBinReader(raw)
	dp, err := r.GetUint64()
	if err != nil {
		return fuzzSrcStageCmd{}, err
	}
	kind, err := r.GetUint16()
	if err != nil {
		return fuzzSrcStageCmd{}, err
	}
	ak, err := r.GetBytes()
	if err != nil {
		return fuzzSrcStageCmd{}, err
	}
	pl, err := r.GetBytes()
	if err != nil {
		return fuzzSrcStageCmd{}, err
	}
	if err := r.CheckDone(); err != nil {
		return fuzzSrcStageCmd{}, err
	}
	return fuzzSrcStageCmd{
		DestPartID: partition.PartitionID(dp),
		Kind:       outbox.OpKind(kind),
		AnchorKey:  ak,
		Payload:    pl,
	}, nil
}

type fuzzSrcResolveCmd struct {
	DestPartID partition.PartitionID
	OpID       partition.PartitionSeq
	AnchorKey  []byte
	Outcome    outbox.Outcome
}

func encodeFuzzSrcResolveCmd(c fuzzSrcResolveCmd) ([]byte, error) {
	encOut, err := outbox.EncodeOutcome(c.Outcome)
	if err != nil {
		return nil, err
	}
	w := newBinWriter(24 + len(c.AnchorKey) + len(encOut))
	w.PutUint64(uint64(c.DestPartID))
	w.PutUint64(uint64(c.OpID))
	w.PutBytes(c.AnchorKey)
	w.PutBytes(encOut)
	return w.Buf, nil
}

func decodeFuzzSrcResolveCmd(raw []byte) (fuzzSrcResolveCmd, error) {
	r := newBinReader(raw)
	dp, err := r.GetUint64()
	if err != nil {
		return fuzzSrcResolveCmd{}, err
	}
	opID, err := r.GetUint64()
	if err != nil {
		return fuzzSrcResolveCmd{}, err
	}
	ak, err := r.GetBytes()
	if err != nil {
		return fuzzSrcResolveCmd{}, err
	}
	encOut, err := r.GetBytes()
	if err != nil {
		return fuzzSrcResolveCmd{}, err
	}
	if err := r.CheckDone(); err != nil {
		return fuzzSrcResolveCmd{}, err
	}
	outcome, err := outbox.DecodeOutcome(encOut)
	if err != nil {
		return fuzzSrcResolveCmd{}, err
	}
	return fuzzSrcResolveCmd{
		DestPartID: partition.PartitionID(dp),
		OpID:       partition.PartitionSeq(opID),
		AnchorKey:  ak,
		Outcome:    outcome,
	}, nil
}

func registerFuzzSourceHandlers(t *testing.T, g *QueueGroup) {
	t.Helper()
	// 1. Stage intent + anchor atomically, deriving SourceOpID = srcPartSeq!
	require.NoError(t, g.RegisterOutboxHandler(fuzzOpSrcStage, func(_ context.Context, tx outbox.Txn, srcPartSeq partition.PartitionSeq, cmdIntent outbox.Intent) (outbox.Outcome, error) {
		cmd, err := decodeFuzzSrcStageCmd(cmdIntent.Payload)
		if err != nil {
			return outbox.Rejected(1), nil
		}
		srcPartID := cmdIntent.DestPartID
		outIntent := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPartID, SourceOpID: srcPartSeq},
			DestPartID: cmd.DestPartID,
			Kind:       cmd.Kind,
			AnchorKey:  cmd.AnchorKey,
			Payload:    cmd.Payload,
		}
		if len(cmd.AnchorKey) > 0 {
			if err := tx.Set(fuzzAnchorPebbleKey(cmd.AnchorKey), []byte("pending")); err != nil {
				return outbox.Outcome{}, err
			}
		}
		if err := outbox.ApplyStageIntent(tx, srcPartID, outIntent); err != nil {
			return outbox.Rejected(2), nil
		}
		var meta [8]byte
		binary.BigEndian.PutUint64(meta[:], uint64(srcPartSeq))
		return outbox.Accepted(meta[:]), nil
	}))

	// 2. Resolve accepted intent on source (advances SourceAckedThrough).
	require.NoError(t, g.RegisterOutboxHandler(fuzzOpSrcResolve, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, cmdIntent outbox.Intent) (outbox.Outcome, error) {
		cmd, err := decodeFuzzSrcResolveCmd(cmdIntent.Payload)
		if err != nil {
			return outbox.Rejected(1), nil
		}
		srcPartID := cmdIntent.DestPartID
		retThrough, err := outbox.ApplyResolution(tx, srcPartID, cmd.DestPartID, outbox.OpKey{
			SourcePartID: srcPartID,
			SourceOpID:   cmd.OpID,
		}, cmd.Outcome)
		if err != nil {
			return outbox.Rejected(3), nil
		}
		if len(cmd.AnchorKey) > 0 {
			if err := tx.Set(fuzzAnchorPebbleKey(cmd.AnchorKey), []byte("committed")); err != nil {
				return outbox.Outcome{}, err
			}
		}
		var meta [8]byte
		binary.BigEndian.PutUint64(meta[:], uint64(retThrough))
		return outbox.Accepted(meta[:]), nil
	}))

	// 3. Guarded abort for rejected anchored intent (deletes anchor iff guard matches).
	require.NoError(t, g.RegisterOutboxHandler(fuzzOpSrcAbort, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, cmdIntent outbox.Intent) (outbox.Outcome, error) {
		cmd, err := decodeFuzzSrcResolveCmd(cmdIntent.Payload)
		if err != nil {
			return outbox.Rejected(1), nil
		}
		srcPartID := cmdIntent.DestPartID
		aborted, retThrough, err := outbox.ApplyAbortPending(tx, srcPartID, cmd.DestPartID, outbox.OpKey{
			SourcePartID: srcPartID,
			SourceOpID:   cmd.OpID,
		}, cmd.Outcome, func(atx outbox.Txn) error {
			if len(cmd.AnchorKey) == 0 {
				return nil
			}
			return atx.Delete(fuzzAnchorPebbleKey(cmd.AnchorKey))
		})
		if err != nil {
			return outbox.Rejected(4), nil
		}
		var meta [9]byte
		binary.BigEndian.PutUint64(meta[0:8], uint64(retThrough))
		if aborted {
			meta[8] = 1
		}
		return outbox.Accepted(meta[:]), nil
	}))

	// 4. Implicit commit + resolve (strictly after destination accepted).
	require.NoError(t, g.RegisterOutboxHandler(fuzzOpSrcImplicitCommit, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, cmdIntent outbox.Intent) (outbox.Outcome, error) {
		cmd, err := decodeFuzzSrcResolveCmd(cmdIntent.Payload)
		if err != nil {
			return outbox.Rejected(1), nil
		}
		srcPartID := cmdIntent.DestPartID
		committed, retThrough, err := outbox.ApplyImplicitCommitResolve(tx, srcPartID, cmd.DestPartID, outbox.OpKey{
			SourcePartID: srcPartID,
			SourceOpID:   cmd.OpID,
		}, cmd.AnchorKey, cmd.Outcome)
		if err != nil {
			return outbox.Rejected(5), nil
		}
		if committed && len(cmd.AnchorKey) > 0 {
			if err := tx.Set(fuzzAnchorPebbleKey(cmd.AnchorKey), []byte("implicit-committed")); err != nil {
				return outbox.Outcome{}, err
			}
		}
		var meta [9]byte
		binary.BigEndian.PutUint64(meta[0:8], uint64(retThrough))
		if committed {
			meta[8] = 1
		}
		return outbox.Accepted(meta[:]), nil
	}))
}

func fuzzSourceReader(t *testing.T, g *QueueGroup, partID partition.PartitionID) outbox.PartitionReader {
	t.Helper()
	part := g.partition(partID)
	require.NotNil(t, part, "missing source partition %d on group %d", partID, g.GroupID())
	part.outboxMu.Lock()
	require.NotNil(t, part.outboxStaging)
	snap, _ := part.outboxStaging.Snapshot()
	part.outboxMu.Unlock()
	return snap
}

// -----------------------------------------------------------------------------
// Reference Oracle & Fuzz Harness
// -----------------------------------------------------------------------------

type fuzzIntentState uint8

const (
	fuzzIntentPending fuzzIntentState = iota
	fuzzIntentDelivered
	fuzzIntentResolved
)

type fuzzTrackedIntent struct {
	key        outbox.OpKey
	intent     outbox.Intent
	req        stqueue.EnqueueReq
	validReq   bool
	expectDup  bool
	state      fuzzIntentState
	outcome    outbox.Outcome
	destEnqSeq uint64
}

type fuzzJobState uint8

const (
	fuzzJobQueued fuzzJobState = iota
	fuzzJobLeased
	fuzzJobAcked
	fuzzJobCanceled
)

type fuzzTrackedJob struct {
	itemID          string
	itemKey         stqueue.ItemKey
	dstPart         partition.PartitionID
	ptr             stqueue.PointerKey
	groupID         [16]byte
	groupTS         int64
	enqSeq          uint64
	atMS            int64
	flags           uint16
	finalizeOnEmpty bool
	payload         []byte
	state           fuzzJobState
	leaseToken      stqueue.LogicalLeaseToken
	leaseExpiresMS  int64
	ackedAtMS       int64
}

type fuzzTrackedRun struct {
	groupID                   [16]byte
	scope                     stqueue.ScopePath
	dstPart                   partition.PartitionID
	armed                     bool
	finalizing                bool
	sawEnqueueWhileFinalizing bool
	finalizePending           bool
	liveNormalKeys            map[stqueue.ItemKey]struct{}
}

type fuzzPartLoc struct {
	groupIdx int // 0 or 1
	epoch    partition.OwnershipEpoch
}

type outboxMoveFuzzHarness struct {
	t     *testing.T
	seed  uint64
	rng   *rand.Rand
	clk   *sim.SimClock
	trace bool

	srcGroups [2]*outboxFuzzRF3
	dstGroups [2]*outboxFuzzRF3
	srcLoc    map[partition.PartitionID]*fuzzPartLoc
	dstLoc    map[partition.PartitionID]*fuzzPartLoc

	clientCmdSeq map[partition.PartitionID]partition.PartitionSeq
	nextMoveGen  uint64
	nextJobSeq   int64
	nextGroupSeq int64

	// Pointers per destination partition.
	ptrs map[partition.PartitionID][]stqueue.PointerKey

	// Oracle state.
	intents       map[outbox.OpKey]*fuzzTrackedIntent
	intentList    []*fuzzTrackedIntent
	anchorAlive   map[partition.PartitionID]map[string]bool
	ackedThrough  map[[2]partition.PartitionID]partition.PartitionSeq // [src, dst]
	retiredThru   map[[2]partition.PartitionID]partition.PartitionSeq // [dst, src]
	jobsByKey     map[partition.PartitionID]map[stqueue.ItemKey]*fuzzTrackedJob
	jobsByID      map[partition.PartitionID]map[string]*fuzzTrackedJob
	runsByGroup   map[partition.PartitionID]map[[16]byte]*fuzzTrackedRun
	ackedSeenKeys map[partition.PartitionID]map[stqueue.ItemKey]int64 // itemKey -> expiryMS

	// Metrics for assertions.
	movesSrc           int
	movesDst           int
	failovers          int
	crashes            int
	cancels            int
	retiredDups        int
	cachedDups         int
	retirePages        int
	finalizeJobs       int
	singleCutMoveHits  int
	singleCutCrashHits int
}

func makeFuzzULIDGroup(tsMS int64, seq uint64) [16]byte {
	var g [16]byte
	u := uint64(tsMS)
	g[0] = byte(u >> 40)
	g[1] = byte(u >> 32)
	g[2] = byte(u >> 24)
	g[3] = byte(u >> 16)
	g[4] = byte(u >> 8)
	g[5] = byte(u)
	binary.BigEndian.PutUint64(g[8:16], seq)
	g[6] = 0x5A
	g[7] = 0xA5
	return g
}

func makeFuzzPtr(partByte, kindByte byte, scopeL4Byte byte) stqueue.PointerKey {
	var p stqueue.PointerKey
	p.Scope.L1[0] = partByte
	p.Scope.L2[0] = kindByte
	p.Scope.L4[0] = scopeL4Byte
	p.BucketVer = 1
	p.BucketID = uint64(partByte)<<16 | uint64(kindByte)<<8 | uint64(scopeL4Byte)
	p.KeyHash = uint64(partByte)*131 + uint64(kindByte)*17 + uint64(scopeL4Byte)
	return p
}

func makeFuzzPayload(r *rand.Rand, tag string, ver uint32) []byte {
	size := 512 + r.IntN(1536) // Realistic 512B..2KiB payloads (Rule #4)
	b := make([]byte, size)
	binary.BigEndian.PutUint32(b[0:4], ver)
	copy(b[4:], tag)
	for i := 4 + len(tag); i < len(b); i++ {
		b[i] = byte(ver*29 + uint32(i)*7 + uint32(len(tag)))
	}
	return b
}

func newOutboxMoveFuzzHarness(t *testing.T, seed uint64, trace bool) *outboxMoveFuzzHarness {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	srcOpts := outboxFuzzGroupOpts{
		isSource:           true,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   60_000,
		hotHeadMaxItems:    8,
	}
	dstOpts := outboxFuzzGroupOpts{
		isSource:           false,
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   30_000,
		hotHeadMaxItems:    4,
	}

	base := seed * 10000
	h := &outboxMoveFuzzHarness{
		t:     t,
		seed:  seed,
		rng:   rng,
		clk:   clk,
		trace: trace,
		srcGroups: [2]*outboxFuzzRF3{
			newOutboxFuzzRF3(t, 501, clk, srcOpts, base+1000),
			newOutboxFuzzRF3(t, 502, clk, srcOpts, base+2000),
		},
		dstGroups: [2]*outboxFuzzRF3{
			newOutboxFuzzRF3(t, 601, clk, dstOpts, base+3000),
			newOutboxFuzzRF3(t, 602, clk, dstOpts, base+4000),
		},
		srcLoc: map[partition.PartitionID]*fuzzPartLoc{
			fuzzSrcPartA: {groupIdx: 0, epoch: 1},
			fuzzSrcPartB: {groupIdx: 1, epoch: 1},
		},
		dstLoc: map[partition.PartitionID]*fuzzPartLoc{
			fuzzDstPart1: {groupIdx: 0, epoch: 1},
			fuzzDstPart2: {groupIdx: 1, epoch: 1},
		},
		clientCmdSeq: map[partition.PartitionID]partition.PartitionSeq{},
		nextMoveGen:  1,
		ptrs: map[partition.PartitionID][]stqueue.PointerKey{
			fuzzDstPart1: {
				makeFuzzPtr(1, 1, 10), // hot/mixed
				makeFuzzPtr(1, 2, 10), // cold-heavy
				makeFuzzPtr(1, 3, 11), // FinalizeOnEmpty + cancels
				makeFuzzPtr(1, 4, 12), // FIFO pointer
			},
			fuzzDstPart2: {
				makeFuzzPtr(2, 1, 20),
				makeFuzzPtr(2, 2, 20),
				makeFuzzPtr(2, 3, 21),
				makeFuzzPtr(2, 4, 22),
			},
		},
		intents:       map[outbox.OpKey]*fuzzTrackedIntent{},
		anchorAlive:   map[partition.PartitionID]map[string]bool{fuzzSrcPartA: {}, fuzzSrcPartB: {}},
		ackedThrough:  map[[2]partition.PartitionID]partition.PartitionSeq{},
		retiredThru:   map[[2]partition.PartitionID]partition.PartitionSeq{},
		jobsByKey:     map[partition.PartitionID]map[stqueue.ItemKey]*fuzzTrackedJob{fuzzDstPart1: {}, fuzzDstPart2: {}},
		jobsByID:      map[partition.PartitionID]map[string]*fuzzTrackedJob{fuzzDstPart1: {}, fuzzDstPart2: {}},
		runsByGroup:   map[partition.PartitionID]map[[16]byte]*fuzzTrackedRun{fuzzDstPart1: {}, fuzzDstPart2: {}},
		ackedSeenKeys: map[partition.PartitionID]map[stqueue.ItemKey]int64{fuzzDstPart1: {}, fuzzDstPart2: {}},
	}

	// Initialize source and destination partitions.
	for pid, loc := range h.srcLoc {
		g := h.srcGroups[loc.groupIdx]
		require.NoError(t, g.primaryNode().group.InitPartition(ctx, pid, loc.epoch))
		g.markCPActivated(pid, loc.epoch)
		g.flushAll(ctx)
	}
	for pid, loc := range h.dstLoc {
		g := h.dstGroups[loc.groupIdx]
		require.NoError(t, g.primaryNode().group.InitPartition(ctx, pid, loc.epoch))
		g.markCPActivated(pid, loc.epoch)
		g.flushAll(ctx)
	}
	return h
}

func (h *outboxMoveFuzzHarness) logf(format string, args ...any) {
	if h.trace {
		h.t.Logf("[seed=%d t=%d] "+format, append([]any{h.seed, h.clk.NowMS()}, args...)...)
	}
}

func (h *outboxMoveFuzzHarness) srcRF3(pid partition.PartitionID) (*outboxFuzzRF3, partition.OwnershipEpoch) {
	loc := h.srcLoc[pid]
	return h.srcGroups[loc.groupIdx], loc.epoch
}

func (h *outboxMoveFuzzHarness) dstRF3(pid partition.PartitionID) (*outboxFuzzRF3, partition.OwnershipEpoch) {
	loc := h.dstLoc[pid]
	return h.dstGroups[loc.groupIdx], loc.epoch
}

func (h *outboxMoveFuzzHarness) activePartsForGroup(isSource bool, groupIdx int) map[partition.PartitionID]partition.OwnershipEpoch {
	out := make(map[partition.PartitionID]partition.OwnershipEpoch)
	locs := h.dstLoc
	if isSource {
		locs = h.srcLoc
	}
	for pid, loc := range locs {
		if loc.groupIdx == groupIdx {
			out[pid] = loc.epoch
		}
	}
	return out
}

func (h *outboxMoveFuzzHarness) nextSrcCmdOpID(srcPart partition.PartitionID) partition.PartitionSeq {
	h.clientCmdSeq[srcPart]++
	return h.clientCmdSeq[srcPart]
}

// -----------------------------------------------------------------------------
// Step Actions
// -----------------------------------------------------------------------------

func (h *outboxMoveFuzzHarness) stepStageIntent(ctx context.Context, forceSrc, forceDst partition.PartitionID) *fuzzTrackedIntent {
	h.t.Helper()
	srcPart := forceSrc
	if srcPart == 0 {
		if h.rng.IntN(2) == 0 {
			srcPart = fuzzSrcPartA
		} else {
			srcPart = fuzzSrcPartB
		}
	}
	dstPart := forceDst
	if dstPart == 0 {
		if h.rng.IntN(2) == 0 {
			dstPart = fuzzDstPart1
		} else {
			dstPart = fuzzDstPart2
		}
	}

	rf3, ep := h.srcRF3(srcPart)
	pri := rf3.primaryNode().group

	h.nextJobSeq++
	jobNum := h.nextJobSeq
	nowMS := h.clk.NowMS()

	ptrs := h.ptrs[dstPart]
	ptrIdx := h.rng.IntN(len(ptrs))
	ptr := ptrs[ptrIdx]

	var (
		rawPayload []byte
		req        stqueue.EnqueueReq
		validReq   = true
		expectDup  = false
		anchorKey  = []byte(fmt.Sprintf("run-%d-%d", srcPart, jobNum))
	)

	// Decide adversarial payload kind:
	// - ~8% malformed payload -> OutcomeRejected(OutboxReasonInvalidEnqueueReq)
	// - ~10% duplicate ItemID of an existing live or seenRing item -> OutcomeRejected(OutboxReasonDuplicateItem)
	// - otherwise normal hot/cold/FinalizeOnEmpty/FIFO job.
	mode := h.rng.IntN(20)
	switch {
	case mode == 0:
		validReq = false
		rawPayload = []byte("corrupt-enqueue-payload")
	case mode == 1 || mode == 2:
		// Try to pick an existing live or recently-acked item on dstPart for duplicate testing.
		if dupTarget := h.pickExistingItemForDup(dstPart); dupTarget != nil {
			req = stqueue.EnqueueReq{
				Pointer: dupTarget.ptr,
				ItemID:  []byte(dupTarget.itemID),
				GroupID: dupTarget.groupID,
				AtMS:    nowMS + 1000,
				Payload: makeFuzzPayload(h.rng, "dup-"+dupTarget.itemID, 99),
			}
			var err error
			rawPayload, err = EncodeEnqueueOutboxPayload(req)
			require.NoError(h.t, err)
			expectDup = true
		}
	}

	if rawPayload == nil {
		var groupID [16]byte
		var flags uint16
		var ptrFlags uint16
		var finalizeOnEmpty bool

		// Reuse an armed or active group occasionally so CancelGroup / FinalizeOnEmpty
		// covers multi-item runs (including SawEnqueueWhileFinalizing)!
		if ptrIdx == 2 && h.rng.IntN(3) != 0 {
			if existingRun := h.pickActiveFOERun(dstPart); existingRun != nil && h.rng.IntN(2) == 0 {
				groupID = existingRun.groupID
			} else {
				h.nextGroupSeq++
				groupID = makeFuzzULIDGroup(nowMS, uint64(h.nextGroupSeq))
				finalizeOnEmpty = true
				// Exercise BOTH setting ItemFlagFinalizeOnEmpty in Flags AND setting
				// only FinalizeOnEmpty=true (regression coverage for EncodeEnqueueOutboxPayload).
				if h.rng.IntN(2) == 0 {
					flags |= stqueue.ItemFlagFinalizeOnEmpty
				}
			}
		} else {
			h.nextGroupSeq++
			groupID = makeFuzzULIDGroup(nowMS, uint64(h.nextGroupSeq))
		}
		if ptrIdx == 3 {
			ptrFlags = stqueue.PointerFlagFIFO
		}

		// Mix hot (<= 5s) and cold (45s..140s, exceeding DirectColdLeadMS=30s).
		atMS := nowMS + int64(h.rng.IntN(3000))
		if ptrIdx == 1 || h.rng.IntN(2) == 0 {
			atMS = nowMS + 45_000 + int64(h.rng.IntN(95_000))
		}

		itemID := fmt.Sprintf("ob-s%d-d%d-%d", srcPart, dstPart, jobNum)
		req = stqueue.EnqueueReq{
			Pointer:         ptr,
			ItemID:          []byte(itemID),
			GroupID:         groupID,
			AtMS:            atMS,
			Flags:           flags,
			PointerFlags:    ptrFlags,
			Sequential:      ptrFlags&stqueue.PointerFlagFIFO != 0,
			FinalizeOnEmpty: finalizeOnEmpty,
			Payload:         makeFuzzPayload(h.rng, itemID, 1),
		}
		var err error
		rawPayload, err = EncodeEnqueueOutboxPayload(req)
		require.NoError(h.t, err)
	}

	cmdPayload := encodeFuzzSrcStageCmd(fuzzSrcStageCmd{
		DestPartID: dstPart,
		Kind:       outbox.OpKindEnqueue,
		AnchorKey:  anchorKey,
		Payload:    rawPayload,
	})
	cmdOpID := h.nextSrcCmdOpID(srcPart)
	res, err := pri.DeliverOutbox(ctx, srcPart, ep, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: fuzzClientSrcPart, SourceOpID: cmdOpID},
		DestPartID: srcPart,
		Kind:       fuzzOpSrcStage,
		Payload:    cmdPayload,
	})
	require.NoError(h.t, err)
	require.Equal(h.t, outbox.DeliveryApplied, res.Status)
	require.Equal(h.t, outbox.OutcomeAccepted, res.Outcome.Code)
	require.Len(h.t, res.Outcome.Meta, 8)

	srcOpID := partition.PartitionSeq(binary.BigEndian.Uint64(res.Outcome.Meta))
	opKey := outbox.OpKey{SourcePartID: srcPart, SourceOpID: srcOpID}
	tr := &fuzzTrackedIntent{
		key: opKey,
		intent: outbox.Intent{
			Key:        opKey,
			DestPartID: dstPart,
			Kind:       outbox.OpKindEnqueue,
			AnchorKey:  anchorKey,
			Payload:    rawPayload,
		},
		req:       req,
		validReq:  validReq,
		expectDup: expectDup,
		state:     fuzzIntentPending,
	}
	h.intents[opKey] = tr
	h.intentList = append(h.intentList, tr)
	h.anchorAlive[srcPart][string(anchorKey)] = true

	h.logf("STAGE src=%d op=%d -> dst=%d item=%q valid=%v dup=%v foe=%v cold=%v",
		srcPart, srcOpID, dstPart, string(req.ItemID), validReq, expectDup, req.FinalizeOnEmpty, req.AtMS-nowMS >= 30_000)
	return tr
}

func (h *outboxMoveFuzzHarness) pickExistingItemForDup(dstPart partition.PartitionID) *fuzzTrackedJob {
	nowMS := h.clk.NowMS()
	var cands []*fuzzTrackedJob
	for _, j := range h.jobsByKey[dstPart] {
		if j.state == fuzzJobQueued || j.state == fuzzJobLeased {
			cands = append(cands, j)
		} else if j.state == fuzzJobAcked && h.ackedSeenKeys[dstPart][j.itemKey] > nowMS+5_000 {
			cands = append(cands, j)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	// Sort deterministically by itemID so seed replay is 100% deterministic.
	slices.SortFunc(cands, func(a, b *fuzzTrackedJob) int {
		if a.itemID < b.itemID {
			return -1
		}
		if a.itemID > b.itemID {
			return 1
		}
		return 0
	})
	return cands[h.rng.IntN(len(cands))]
}

func (h *outboxMoveFuzzHarness) pickActiveFOERun(dstPart partition.PartitionID) *fuzzTrackedRun {
	var cands []*fuzzTrackedRun
	for _, run := range h.runsByGroup[dstPart] {
		if len(run.liveNormalKeys) > 0 || run.finalizing {
			cands = append(cands, run)
		}
	}
	if len(cands) == 0 {
		return nil
	}
	slices.SortFunc(cands, func(a, b *fuzzTrackedRun) int {
		return bytes.Compare(a.groupID[:], b.groupID[:])
	})
	return cands[h.rng.IntN(len(cands))]
}

func (h *outboxMoveFuzzHarness) isCurrentlyDupOnDst(dstPart partition.PartitionID, itemKey stqueue.ItemKey) bool {
	if j, ok := h.jobsByKey[dstPart][itemKey]; ok {
		if j.state == fuzzJobQueued || j.state == fuzzJobLeased {
			return true
		}
	}
	if expMS, ok := h.ackedSeenKeys[dstPart][itemKey]; ok && h.clk.NowMS() < expMS {
		return true
	}
	return false
}

func (h *outboxMoveFuzzHarness) stepDispatchIntent(ctx context.Context, target *fuzzTrackedIntent) bool {
	h.t.Helper()
	if target == nil {
		// Pick a pending intent from actual source Pebble/staging state (out-of-order 50% of the time!).
		var pending []*fuzzTrackedIntent
		for _, srcPart := range []partition.PartitionID{fuzzSrcPartA, fuzzSrcPartB} {
			sRF3, _ := h.srcRF3(srcPart)
			rdr := fuzzSourceReader(h.t, sRF3.primaryNode().group, srcPart)
			pis, err := outbox.PendingIntents(rdr, 0)
			require.NoError(h.t, err)
			for _, pi := range pis {
				tr := h.intents[pi.Key]
				require.NotNil(h.t, tr, "source pending intent %+v missing from oracle", pi.Key)
				if tr.state == fuzzIntentPending || (tr.state == fuzzIntentDelivered && h.rng.IntN(3) == 0) {
					pending = append(pending, tr)
				}
			}
		}
		if len(pending) == 0 {
			return false
		}
		if h.rng.IntN(2) == 0 {
			target = pending[0]
		} else {
			target = pending[h.rng.IntN(len(pending))]
		}
	}

	dstPart := target.intent.DestPartID
	dRF3, dstEp := h.dstRF3(dstPart)
	dstPri := dRF3.primaryNode().group

	wasDelivered := target.state != fuzzIntentPending
	retired := h.retiredThru[[2]partition.PartitionID{dstPart, target.key.SourcePartID}]

	res, err := dstPri.DeliverOutbox(ctx, dstPart, dstEp, target.intent)
	require.NoError(h.t, err, "DeliverOutbox failed for %+v (dst=%d ep=%d)", target.key, dstPart, dstEp)

	if target.key.SourceOpID <= retired {
		require.Equal(h.t, outbox.DeliveryAlreadyRetired, res.Status,
			"op %+v <= retiredThrough=%d must return DeliveryAlreadyRetired", target.key, retired)
		h.retiredDups++
		return true
	}

	if wasDelivered {
		require.Equal(h.t, outbox.DeliveryCachedOutcome, res.Status,
			"retry of delivered op %+v (> retired=%d) must return DeliveryCachedOutcome", target.key, retired)
		require.Equal(h.t, target.outcome, res.Outcome)
		h.cachedDups++
		h.logf("DISPATCH-RETRY-CACHED op=%+v dst=%d code=%d", target.key, dstPart, res.Outcome.Code)
		return true
	}

	require.Equal(h.t, outbox.DeliveryApplied, res.Status, "fresh delivery of %+v must apply", target.key)

	if !target.validReq {
		require.Equal(h.t, outbox.OutcomeRejected, res.Outcome.Code)
		require.Equal(h.t, OutboxReasonInvalidEnqueueReq, res.Outcome.Reason)
	} else {
		itemKey := stqueue.HashItemID(target.req.ItemID)
		isDup := h.isCurrentlyDupOnDst(dstPart, itemKey)
		if isDup {
			require.Equal(h.t, outbox.OutcomeRejected, res.Outcome.Code,
				"duplicate item %q on dst=%d must be rejected with OutboxReasonDuplicateItem", string(target.req.ItemID), dstPart)
			require.Equal(h.t, OutboxReasonDuplicateItem, res.Outcome.Reason)
		} else {
			require.Equal(h.t, outbox.OutcomeAccepted, res.Outcome.Code,
				"valid non-dup item %q on dst=%d must be accepted (got reason=%d)", string(target.req.ItemID), dstPart, res.Outcome.Reason)
			require.Len(h.t, res.Outcome.Meta, 24)
			enqSeq := binary.BigEndian.Uint64(res.Outcome.Meta[0:8])
			target.destEnqSeq = enqSeq

			job := &fuzzTrackedJob{
				itemID:          string(target.req.ItemID),
				itemKey:         itemKey,
				dstPart:         dstPart,
				ptr:             target.req.Pointer,
				groupID:         target.req.GroupID,
				groupTS:         fuzzGroupTimestampMS(target.req.GroupID),
				enqSeq:          enqSeq,
				atMS:            target.req.AtMS,
				flags:           target.req.Flags,
				finalizeOnEmpty: target.req.FinalizeOnEmpty || (target.req.Flags&stqueue.ItemFlagFinalizeOnEmpty != 0),
				payload:         slices.Clone(target.req.Payload),
				state:           fuzzJobQueued,
			}
			h.jobsByKey[dstPart][itemKey] = job
			h.jobsByID[dstPart][job.itemID] = job

			if run, ok := h.runsByGroup[dstPart][job.groupID]; ok {
				if job.ptr.Scope.L4 == run.scope.L4 && (run.armed || len(run.liveNormalKeys) > 0 || run.finalizing) {
					run.liveNormalKeys[itemKey] = struct{}{}
					if run.finalizing {
						run.sawEnqueueWhileFinalizing = true
					}
				}
			} else if job.finalizeOnEmpty {
				h.runsByGroup[dstPart][job.groupID] = &fuzzTrackedRun{
					groupID:        job.groupID,
					scope:          job.ptr.Scope,
					dstPart:        dstPart,
					liveNormalKeys: map[stqueue.ItemKey]struct{}{itemKey: {}},
				}
			}
		}
	}

	target.state = fuzzIntentDelivered
	target.outcome = res.Outcome

	// Exercise immediate RYOW retry inside DeferEngineApply=true unapplied window!
	if h.rng.IntN(3) == 0 {
		retryRes, rerr := dstPri.DeliverOutbox(ctx, dstPart, dstEp, target.intent)
		require.NoError(h.t, rerr)
		require.Equal(h.t, outbox.DeliveryCachedOutcome, retryRes.Status,
			"immediate retry inside DeferEngineApply window must return DeliveryCachedOutcome")
		require.Equal(h.t, target.outcome, retryRes.Outcome)
		h.cachedDups++
	}

	h.logf("DISPATCH op=%+v -> dst=%d code=%d reason=%d enqSeq=%d",
		target.key, dstPart, res.Outcome.Code, res.Outcome.Reason, target.destEnqSeq)
	return true
}

func fuzzGroupTimestampMS(gid [16]byte) int64 {
	return int64(uint64(gid[0])<<40 |
		uint64(gid[1])<<32 |
		uint64(gid[2])<<24 |
		uint64(gid[3])<<16 |
		uint64(gid[4])<<8 |
		uint64(gid[5]))
}

func (h *outboxMoveFuzzHarness) stepResolveOnSource(ctx context.Context, target *fuzzTrackedIntent) bool {
	h.t.Helper()
	if target == nil {
		var cands []*fuzzTrackedIntent
		for _, tr := range h.intentList {
			if tr.state == fuzzIntentDelivered {
				cands = append(cands, tr)
			}
		}
		if len(cands) == 0 {
			return false
		}
		// Sometimes resolve out-of-order to exercise 0x53 sparse resolved coalescing!
		target = cands[h.rng.IntN(len(cands))]
	}

	srcPart := target.key.SourcePartID
	dstPart := target.intent.DestPartID
	sRF3, srcEp := h.srcRF3(srcPart)
	srcPri := sRF3.primaryNode().group

	var kind outbox.OpKind
	if target.outcome.Code == outbox.OutcomeRejected {
		kind = fuzzOpSrcAbort
	} else if h.rng.IntN(3) == 0 {
		kind = fuzzOpSrcImplicitCommit
	} else {
		kind = fuzzOpSrcResolve
	}

	cmdRaw, err := encodeFuzzSrcResolveCmd(fuzzSrcResolveCmd{
		DestPartID: dstPart,
		OpID:       target.key.SourceOpID,
		AnchorKey:  target.intent.AnchorKey,
		Outcome:    target.outcome,
	})
	require.NoError(h.t, err)

	cmdOpID := h.nextSrcCmdOpID(srcPart)
	res, err := srcPri.DeliverOutbox(ctx, srcPart, srcEp, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: fuzzClientSrcPart, SourceOpID: cmdOpID},
		DestPartID: srcPart,
		Kind:       kind,
		Payload:    cmdRaw,
	})
	require.NoError(h.t, err)
	require.Equal(h.t, outbox.DeliveryApplied, res.Status)
	require.Equal(h.t, outbox.OutcomeAccepted, res.Outcome.Code)
	require.GreaterOrEqual(h.t, len(res.Outcome.Meta), 8)

	newAcked := partition.PartitionSeq(binary.BigEndian.Uint64(res.Outcome.Meta[0:8]))
	pair := [2]partition.PartitionID{srcPart, dstPart}
	require.GreaterOrEqual(h.t, newAcked, h.ackedThrough[pair],
		"SourceAckedThrough regressed for (%d,%d): %d < %d", srcPart, dstPart, newAcked, h.ackedThrough[pair])
	h.ackedThrough[pair] = newAcked

	if kind == fuzzOpSrcAbort {
		require.Equal(h.t, byte(1), res.Outcome.Meta[8], "guarded abort for rejected anchored intent must abort anchor")
		h.anchorAlive[srcPart][string(target.intent.AnchorKey)] = false
	} else if kind == fuzzOpSrcImplicitCommit {
		require.Equal(h.t, byte(1), res.Outcome.Meta[8], "implicit commit for pending anchored intent must commit")
	}
	target.state = fuzzIntentResolved

	// Periodically retire fuzzClientSrcPart on srcPart so source partition doesn't accumulate client outcomes.
	if cmdOpID%8 == 0 {
		_, rerr := srcPri.RetireOutbox(ctx, srcPart, srcEp, fuzzClientSrcPart, cmdOpID, 32)
		require.NoError(h.t, rerr)
	}

	h.logf("RESOLVE src=%d op=%d dst=%d kind=%d ackedThrough=%d", srcPart, target.key.SourceOpID, dstPart, kind, newAcked)
	return true
}

func (h *outboxMoveFuzzHarness) stepRetireOnDest(ctx context.Context, forcePair *[2]partition.PartitionID, full bool) bool {
	h.t.Helper()
	var pairs [][2]partition.PartitionID
	if forcePair != nil {
		pairs = append(pairs, *forcePair)
	} else {
		for _, srcPart := range []partition.PartitionID{fuzzSrcPartA, fuzzSrcPartB} {
			for _, dstPart := range []partition.PartitionID{fuzzDstPart1, fuzzDstPart2} {
				acked := h.ackedThrough[[2]partition.PartitionID{srcPart, dstPart}]
				ret := h.retiredThru[[2]partition.PartitionID{dstPart, srcPart}]
				if acked > ret {
					pairs = append(pairs, [2]partition.PartitionID{srcPart, dstPart})
				}
			}
		}
	}
	if len(pairs) == 0 {
		return false
	}
	pair := pairs[h.rng.IntN(len(pairs))]
	srcPart, dstPart := pair[0], pair[1]
	acked := h.ackedThrough[[2]partition.PartitionID{srcPart, dstPart}]
	if acked == 0 {
		return false
	}

	dRF3, dstEp := h.dstRF3(dstPart)
	dstPri := dRF3.primaryNode().group

	maxPrune := 1 + h.rng.IntN(3) // Small page size to force HasMore == true pagination!
	if full {
		maxPrune = 256
	}
	for {
		retRes, err := dstPri.RetireOutbox(ctx, dstPart, dstEp, srcPart, acked, maxPrune)
		require.NoError(h.t, err)

		prev := h.retiredThru[[2]partition.PartitionID{dstPart, srcPart}]
		require.GreaterOrEqual(h.t, retRes.AppliedThrough, prev,
			"RetiredThroughOpID regressed on dst=%d src=%d: %d < %d", dstPart, srcPart, retRes.AppliedThrough, prev)
		require.LessOrEqual(h.t, retRes.AppliedThrough, acked)
		h.retiredThru[[2]partition.PartitionID{dstPart, srcPart}] = retRes.AppliedThrough

		if retRes.HasMore {
			h.retirePages++
		}
		h.logf("RETIRE dst=%d src=%d target=%d applied=%d hasMore=%v maxPrune=%d",
			dstPart, srcPart, acked, retRes.AppliedThrough, retRes.HasMore, maxPrune)
		if !full || !retRes.HasMore {
			break
		}
	}
	return true
}

func (h *outboxMoveFuzzHarness) stepReplayDelayedDuplicate(ctx context.Context) bool {
	h.t.Helper()
	// Prefer replaying an already-retired op (OpID <= RetiredThroughOpID), falling
	// back to an already-delivered unretired op.
	var retiredCands, cachedCands []*fuzzTrackedIntent
	for _, tr := range h.intentList {
		if tr.state == fuzzIntentPending {
			continue
		}
		rt := h.retiredThru[[2]partition.PartitionID{tr.intent.DestPartID, tr.key.SourcePartID}]
		if tr.key.SourceOpID <= rt {
			retiredCands = append(retiredCands, tr)
		} else {
			cachedCands = append(cachedCands, tr)
		}
	}
	var tr *fuzzTrackedIntent
	if len(retiredCands) > 0 && (len(cachedCands) == 0 || h.rng.IntN(4) != 0) {
		tr = retiredCands[h.rng.IntN(len(retiredCands))]
	} else if len(cachedCands) > 0 {
		tr = cachedCands[h.rng.IntN(len(cachedCands))]
	} else {
		return false
	}

	dstPart := tr.intent.DestPartID
	dRF3, dstEp := h.dstRF3(dstPart)
	dstPri := dRF3.primaryNode().group
	rt := h.retiredThru[[2]partition.PartitionID{dstPart, tr.key.SourcePartID}]

	res, err := dstPri.DeliverOutbox(ctx, dstPart, dstEp, tr.intent)
	require.NoError(h.t, err)
	if tr.key.SourceOpID <= rt {
		require.Equal(h.t, outbox.DeliveryAlreadyRetired, res.Status,
			"delayed duplicate op=%+v <= retiredThrough=%d must be DeliveryAlreadyRetired", tr.key, rt)
		h.retiredDups++
		h.logf("DELAYED-DUP-RETIRED op=%+v dst=%d retired=%d", tr.key, dstPart, rt)
	} else {
		require.Equal(h.t, outbox.DeliveryCachedOutcome, res.Status,
			"delayed duplicate op=%+v > retiredThrough=%d must be DeliveryCachedOutcome", tr.key, rt)
		require.Equal(h.t, tr.outcome, res.Outcome)
		h.cachedDups++
		h.logf("DELAYED-DUP-CACHED op=%+v dst=%d", tr.key, dstPart)
	}
	return true
}

func (h *outboxMoveFuzzHarness) onNormalItemRemovedFromRun(dstPart partition.PartitionID, groupID [16]byte, itemKey stqueue.ItemKey) {
	run, ok := h.runsByGroup[dstPart][groupID]
	if !ok {
		return
	}
	delete(run.liveNormalKeys, itemKey)
	if run.armed && !run.finalizing && len(run.liveNormalKeys) == 0 {
		run.finalizing = true
		run.finalizePending = true
	}
}

func (h *outboxMoveFuzzHarness) onFinalizeItemAcked(dstPart partition.PartitionID, groupID [16]byte) {
	run, ok := h.runsByGroup[dstPart][groupID]
	require.True(h.t, ok, "unexpected finalize item for unknown group %x", groupID)
	require.True(h.t, run.finalizePending, "unexpected/duplicate finalize item for group %x", groupID)

	if len(run.liveNormalKeys) == 0 {
		if run.sawEnqueueWhileFinalizing {
			run.sawEnqueueWhileFinalizing = false
			// queue/v2 re-enqueues a fresh finalize job atomically.
			run.finalizePending = true
			return
		}
		run.armed = false
		run.finalizing = false
		run.finalizePending = false
		return
	}
	// Normal items arrived while finalizing: run stays armed and exits finalizing
	// until liveNormalKeys drops back to 0.
	run.sawEnqueueWhileFinalizing = false
	run.finalizing = false
	run.finalizePending = false
}

func (h *outboxMoveFuzzHarness) scavengeDest(ctx context.Context, dstPart partition.PartitionID) {
	h.t.Helper()
	dRF3, dstEp := h.dstRF3(dstPart)
	resp, err := dRF3.primaryNode().group.Scavenge(ctx, dstPart, dstEp, stqueue.ScavengeReq{MaxItems: 128})
	require.NoError(h.t, err)
	if resp.Requeued > 0 || resp.DroppedCanceled > 0 {
		nowMS := h.clk.NowMS()
		for _, j := range h.jobsByKey[dstPart] {
			if j.state == fuzzJobLeased && j.leaseExpiresMS <= nowMS {
				j.state = fuzzJobQueued
			}
		}
		h.logf("SCAVENGE dst=%d requeued=%d droppedCanceled=%d", dstPart, resp.Requeued, resp.DroppedCanceled)
	}
}

func (h *outboxMoveFuzzHarness) stepClaimAndMutate(ctx context.Context) bool {
	h.t.Helper()
	dstPart := fuzzDstPart1
	if h.rng.IntN(2) == 1 {
		dstPart = fuzzDstPart2
	}
	// Advance clock modestly so some hot and cold items become due.
	h.clk.Advance(time.Duration(5+h.rng.IntN(55)) * time.Second)

	dRF3, dstEp := h.dstRF3(dstPart)
	dstPri := dRF3.primaryNode().group

	// Periodically scavenge expired abandoned leases on dstPart so FIFO pointers
	// and abandoned jobs redeliver cleanly!
	if h.rng.IntN(3) == 0 {
		h.scavengeDest(ctx, dstPart)
	}

	ptrs := h.ptrs[dstPart]
	ptr := ptrs[h.rng.IntN(len(ptrs))]
	// Also check finalize pointers for any pending FinalizeOnEmpty run!
	if h.rng.IntN(4) == 0 {
		for _, run := range h.runsByGroup[dstPart] {
			if run.finalizePending {
				ptr = stqueue.FinalizePointer(run.scope)
				break
			}
		}
	}

	const leaseTTLMS = 30_000
	claim, err := dstPri.ClaimBatch(ctx, dstPart, dstEp, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   4,
		LeaseTTLMS: leaseTTLMS,
		ClientID:   "fuzz-worker",
	})
	require.NoError(h.t, err)
	if len(claim.Items) == 0 {
		return false
	}

	nowMS := h.clk.NowMS()
	for _, ci := range claim.Items {
		if ci.Flags&stqueue.ItemFlagFinalize != 0 {
			require.NoError(h.t, dstPri.AckLease(ctx, dstPart, dstEp, queueengine.AckLeaseReq{
				ItemKey:  ci.ItemKey,
				Token:    ci.Token,
				ClientID: "fuzz-worker",
			}))
			h.onFinalizeItemAcked(dstPart, ci.GroupID)
			h.finalizeJobs++
			h.logf("FINALIZE-ACK dst=%d group=%x", dstPart, ci.GroupID)
			continue
		}

		job, ok := h.jobsByKey[dstPart][ci.ItemKey]
		require.True(h.t, ok, "claimed unknown item %q on dst=%d", string(ci.ItemID), dstPart)
		require.NotEqual(h.t, fuzzJobAcked, job.state, "RESURRECTION: already-acked item %q claimed on dst=%d", job.itemID, dstPart)
		require.NotEqual(h.t, fuzzJobCanceled, job.state, "RESURRECTION: canceled item %q claimed on dst=%d", job.itemID, dstPart)
		require.Equal(h.t, job.payload, ci.Payload, "PAYLOAD CORRUPTION for item %q on dst=%d", job.itemID, dstPart)

		job.state = fuzzJobLeased
		job.leaseToken = ci.Token
		job.leaseExpiresMS = nowMS + leaseTTLMS

		// Confirming a FinalizeOnEmpty Start item arms run tracking!
		if job.finalizeOnEmpty {
			if run, ok := h.runsByGroup[dstPart][job.groupID]; ok {
				run.armed = true
			}
		}

		act := h.rng.IntN(10)
		switch {
		case act < 6: // AckLease (populates Single-Cut delete + seenRing)
			const idemTTLMS = 60_000
			require.NoError(h.t, dstPri.AckLease(ctx, dstPart, dstEp, queueengine.AckLeaseReq{
				ItemKey:          ci.ItemKey,
				Token:            ci.Token,
				ClientID:         "fuzz-worker",
				IdempotencyTTLMS: idemTTLMS,
			}))
			job.state = fuzzJobAcked
			job.ackedAtMS = nowMS
			h.ackedSeenKeys[dstPart][job.itemKey] = nowMS + idemTTLMS
			h.onNormalItemRemovedFromRun(dstPart, job.groupID, job.itemKey)
		case act < 9: // Requeue with replaced payload (populates Single-Cut requeue!)
			newAt := nowMS + 45_000 + int64(h.rng.IntN(60_000))
			if h.rng.IntN(3) == 0 {
				newAt = nowMS + 1000
			}
			newPayload := makeFuzzPayload(h.rng, job.itemID, uint32(2+h.rng.IntN(50)))
			require.NoError(h.t, dstPri.Requeue(ctx, dstPart, dstEp, queueengine.RequeueReq{
				ItemKey:        ci.ItemKey,
				Token:          ci.Token,
				NewAtMS:        newAt,
				ReplacePayload: true,
				Payload:        newPayload,
				ClientID:       "fuzz-worker",
			}))
			job.state = fuzzJobQueued
			job.atMS = newAt
			job.payload = newPayload
		default:
			// Leave leased until lease expires or gets canceled.
		}
	}
	return true
}

func (h *outboxMoveFuzzHarness) stepCancel(ctx context.Context) bool {
	h.t.Helper()
	dstPart := fuzzDstPart1
	if h.rng.IntN(2) == 1 {
		dstPart = fuzzDstPart2
	}
	var live []*fuzzTrackedJob
	for _, j := range h.jobsByKey[dstPart] {
		if j.state == fuzzJobQueued || j.state == fuzzJobLeased {
			live = append(live, j)
		}
	}
	if len(live) == 0 {
		return false
	}
	slices.SortFunc(live, func(a, b *fuzzTrackedJob) int {
		if a.itemID < b.itemID {
			return -1
		}
		if a.itemID > b.itemID {
			return 1
		}
		return 0
	})
	victim := live[h.rng.IntN(len(live))]
	dRF3, dstEp := h.dstRF3(dstPart)
	dstPri := dRF3.primaryNode().group

	switch h.rng.IntN(3) {
	case 0: // CancelItem
		require.NoError(h.t, dstPri.CancelItem(ctx, dstPart, dstEp, stqueue.CancelItemReq{
			Pointer:    victim.ptr,
			ItemIDHash: victim.itemKey,
			GroupID:    victim.groupID,
		}))
		victim.state = fuzzJobCanceled
		h.onNormalItemRemovedFromRun(dstPart, victim.groupID, victim.itemKey)
		h.cancels++
		h.logf("CANCEL-ITEM dst=%d item=%q", dstPart, victim.itemID)
	case 1: // CancelGroup
		require.NoError(h.t, dstPri.CancelGroup(ctx, dstPart, dstEp, stqueue.CancelGroupReq{
			GroupID:    victim.groupID,
			GroupScope: victim.ptr.Scope.L4,
		}))
		cancelSeq := uint64(dstPri.partition(dstPart).currentLastSeq())
		for _, j := range h.jobsByKey[dstPart] {
			if (j.state == fuzzJobQueued || j.state == fuzzJobLeased) && j.groupID == victim.groupID && j.enqSeq <= cancelSeq {
				j.state = fuzzJobCanceled
				h.onNormalItemRemovedFromRun(dstPart, j.groupID, j.itemKey)
			}
		}
		h.cancels++
		h.logf("CANCEL-GROUP dst=%d group=%x seq=%d", dstPart, victim.groupID, cancelSeq)
	default: // Windowed BulkCancel
		startMS := victim.groupTS - 5_000
		endMS := victim.groupTS + 5_000
		scopeL4 := victim.ptr.Scope.L4
		require.NoError(h.t, dstPri.BulkCancel(ctx, dstPart, dstEp, stqueue.BulkCancelReq{
			GroupScope: scopeL4,
			StartMS:    startMS,
			EndMS:      endMS,
		}))
		cancelSeq := uint64(dstPri.partition(dstPart).currentLastSeq())
		for _, j := range h.jobsByKey[dstPart] {
			if (j.state == fuzzJobQueued || j.state == fuzzJobLeased) &&
				j.ptr.Scope.L4 == scopeL4 &&
				j.enqSeq <= cancelSeq &&
				j.groupTS >= startMS && j.groupTS <= endMS {
				j.state = fuzzJobCanceled
				h.onNormalItemRemovedFromRun(dstPart, j.groupID, j.itemKey)
			}
		}
		h.cancels++
		h.logf("BULK-CANCEL dst=%d scope=%x [%d..%d] seq=%d", dstPart, scopeL4, startMS, endMS, cancelSeq)
	}
	return true
}

// stepMovePartition performs a real 7-step live partition migration for either
// a source partition (srcG1 <-> srcG2) or a destination partition (dstG1 <-> dstG2),
// injecting live tail mutations in (S, F] while Single-Cut PendingCutSize > 0!
func (h *outboxMoveFuzzHarness) stepMovePartition(ctx context.Context, moveSource bool) {
	h.t.Helper()
	var (
		partID partition.PartitionID
		loc    *fuzzPartLoc
		groups [2]*outboxFuzzRF3
	)
	if moveSource {
		if h.rng.IntN(2) == 0 {
			partID = fuzzSrcPartA
		} else {
			partID = fuzzSrcPartB
		}
		loc = h.srcLoc[partID]
		groups = h.srcGroups
	} else {
		if h.rng.IntN(2) == 0 {
			partID = fuzzDstPart1
		} else {
			partID = fuzzDstPart2
		}
		loc = h.dstLoc[partID]
		groups = h.dstGroups
	}

	fromIdx := loc.groupIdx
	toIdx := 1 - fromIdx
	fromRF3 := groups[fromIdx]
	toRF3 := groups[toIdx]
	oldEp := loc.epoch
	newEp := oldEp + 1
	h.nextMoveGen++
	targetGen := h.nextMoveGen

	h.logf("MOVE-START isSrc=%v part=%d g%d -> g%d ep=%d->%d gen=%d",
		moveSource, partID, fromRF3.groupID, toRF3.groupID, oldEp, newEp, targetGen)

	fromPri := fromRF3.primaryNode().group
	toPri := toRF3.primaryNode().group

	if !moveSource {
		if p := fromPri.partition(partID); p != nil && p.qv2 != nil && p.qv2.PendingCutSize() > 0 {
			h.singleCutMoveHits++
		}
	}

	// Step 1-2: Stream snapshot chunks (16 KiB chunks) to ALL 3 target replicas!
	readReq := PartSnapReadReq{
		PartitionID:    partID,
		OwnershipEpoch: oldEp,
		MaxBytes:       16 << 10,
	}
	var (
		snapID   uint64
		snapSeq  partition.PartitionSeq
		chunkIdx uint64
	)
	for {
		resp, err := fromPri.ReadPartitionSnapshotChunk(ctx, readReq)
		require.NoError(h.t, err)
		snapID = resp.SnapID
		snapSeq = resp.SnapSeq
		_, err = toPri.InstallPartitionSnapshotChunkWithFollowers(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: newEp,
			TargetGen:     targetGen,
			SnapID:        resp.SnapID,
			SnapSeq:       resp.SnapSeq,
			ChunkIndex:    chunkIdx,
			Entries:       resp.Entries,
			Final:         resp.Done,
		}, func(fctx context.Context, freq PartSnapInstallReq) error {
			for _, f := range toRF3.followerNodes() {
				if _, serr := f.group.StagePartitionSnapshotChunk(fctx, freq); serr != nil {
					return serr
				}
			}
			return nil
		})
		require.NoError(h.t, err)
		chunkIdx++
		if resp.Done {
			break
		}
		readReq.SnapID = resp.SnapID
		readReq.Cursor = resp.NextCursor
	}
	fromPri.ClosePartitionSnapshotSession(snapID)

	// Step 3: Inject live mutations in tail window (S, F] BEFORE freezing!
	if moveSource {
		h.stepStageIntent(ctx, partID, 0)
		// Also resolve one delivered intent for this source partition if available.
		for _, tr := range h.intentList {
			if tr.key.SourcePartID == partID && tr.state == fuzzIntentDelivered {
				h.stepResolveOnSource(ctx, tr)
				break
			}
		}
	} else {
		// Dispatch one pending intent targeting this destination + paginated retire
		// + optional cancel/claim in the tail window (S, F]!
		for _, tr := range h.intentList {
			if tr.intent.DestPartID == partID && tr.state == fuzzIntentPending {
				h.stepDispatchIntent(ctx, tr)
				break
			}
		}
		for _, sp := range []partition.PartitionID{fuzzSrcPartA, fuzzSrcPartB} {
			if h.ackedThrough[[2]partition.PartitionID{sp, partID}] > h.retiredThru[[2]partition.PartitionID{partID, sp}] {
				p := [2]partition.PartitionID{sp, partID}
				h.stepRetireOnDest(ctx, &p, false)
				break
			}
		}
	}

	// Step 4: Freeze source partition.
	fResp, err := fromPri.FreezePartition(ctx, PartFreezeReq{
		PartitionID:   partID,
		ExpectedEpoch: oldEp,
	})
	require.NoError(h.t, err)
	require.True(h.t, fResp.Committed)

	// Step 5: Stream tail (snapSeq, FrozenAtSeq] to target group.
	afterSeq := snapSeq
	for afterSeq < fResp.FrozenAtSeq {
		tResp, terr := fromPri.FetchPartitionTail(ctx, PartTailFetchReq{
			PartitionID:    partID,
			OwnershipEpoch: oldEp,
			AfterSeq:       afterSeq,
			MaxBytes:       1 << 20,
		})
		require.NoError(h.t, terr)
		if len(tResp.Batches) == 0 {
			break
		}
		itResp, iterr := toPri.InstallPartitionTail(ctx, PartTailInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: newEp,
			TargetGen:     targetGen,
			Batches:       tResp.Batches,
		})
		require.NoError(h.t, iterr)
		afterSeq = itResp.DurableSeq
	}

	// Step 6: Activate on target RF3 group & flush all replicas.
	_, err = toPri.ActivatePartition(ctx, PartActivateReq{
		PartitionID: partID,
		Epoch:       newEp,
		TargetGen:   targetGen,
		ExpectedSeq: fResp.FrozenAtSeq,
	}, nil)
	require.NoError(h.t, err)
	toRF3.markCPActivated(partID, newEp)
	toRF3.flushAll(ctx)

	// Update routing oracle.
	loc.groupIdx = toIdx
	loc.epoch = newEp

	// Step 7: Reclaim source partition on old owner RF3 group!
	_, err = fromPri.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       partID,
		ReclaimBelowEpoch: newEp,
	})
	require.NoError(h.t, err)
	fromRF3.flushAll(ctx)

	if moveSource {
		h.movesSrc++
	} else {
		h.movesDst++
		// ~25% of destination moves: immediately inject a post-move, pre-checkpoint
		// mutation + power-loss crash on MoveDst to hammer Single-Cut recovery
		// before MoveDst has ever run Checkpoint()!
		if h.rng.IntN(4) == 0 {
			h.stepClaimAndMutate(ctx)
			if p := toRF3.primaryNode().group.partition(partID); p != nil && p.qv2 != nil && p.qv2.PendingCutSize() > 0 {
				h.singleCutCrashHits++
			}
			active := h.activePartsForGroup(false, toIdx)
			toRF3.crashAllAndReopen(ctx, sim.PowerLossDropAll, 0, h.rng, active)
			h.crashes++
		}
	}
	h.logf("MOVE-DONE isSrc=%v part=%d now g%d ep=%d snapSeq=%d frozenSeq=%d",
		moveSource, partID, toRF3.groupID, newEp, snapSeq, fResp.FrozenAtSeq)
}

func (h *outboxMoveFuzzHarness) stepFailover(ctx context.Context) {
	h.t.Helper()
	isSrc := h.rng.IntN(2) == 0
	gIdx := h.rng.IntN(2)
	var rf3 *outboxFuzzRF3
	if isSrc {
		rf3 = h.srcGroups[gIdx]
	} else {
		rf3 = h.dstGroups[gIdx]
	}
	newPri := (rf3.primary + 1 + h.rng.IntN(2)) % 3
	active := h.activePartsForGroup(isSrc, gIdx)
	h.logf("FAILOVER isSrc=%v g%d pri %d -> %d", isSrc, rf3.groupID, rf3.primary, newPri)
	rf3.failoverTo(newPri, active)
	h.failovers++
}

func (h *outboxMoveFuzzHarness) stepCrash(ctx context.Context) {
	h.t.Helper()
	isSrc := h.rng.IntN(3) == 0 // Bias crashes toward destination Single-Cut groups
	gIdx := h.rng.IntN(2)
	var rf3 *outboxFuzzRF3
	if isSrc {
		rf3 = h.srcGroups[gIdx]
	} else {
		rf3 = h.dstGroups[gIdx]
	}
	active := h.activePartsForGroup(isSrc, gIdx)

	mode := sim.PowerLossDropAll
	unsyncedPct := 0
	if h.rng.IntN(2) == 0 {
		mode = sim.PowerLossReorderSubset
		unsyncedPct = 30
	}

	if !isSrc {
		for pid := range active {
			if p := rf3.primaryNode().group.partition(pid); p != nil && p.qv2 != nil && p.qv2.PendingCutSize() > 0 {
				h.singleCutCrashHits++
				break
			}
		}
	}

	if h.rng.IntN(3) == 0 {
		// Full-group simultaneous power loss (mid-Single-Cut, before Checkpoint!).
		h.logf("CRASH-ALL isSrc=%v g%d mode=%v", isSrc, rf3.groupID, mode)
		rf3.crashAllAndReopen(ctx, mode, unsyncedPct, h.rng, active)
	} else {
		victim := h.rng.IntN(3)
		h.logf("CRASH-ONE isSrc=%v g%d idx=%d (pri=%d) mode=%v", isSrc, rf3.groupID, victim, rf3.primary, mode)
		rf3.crashAndReopenReplica(ctx, victim, mode, unsyncedPct, h.rng, active)
	}
	h.crashes++
}

func (h *outboxMoveFuzzHarness) stepCheckpointAndGC(ctx context.Context) {
	h.t.Helper()
	gIdx := h.rng.IntN(2)
	rf3 := h.dstGroups[gIdx]
	rf3.flushAll(ctx)
	for _, n := range rf3.nodes {
		_, err := n.group.Checkpoint(ctx)
		require.NoError(h.t, err)
		_, err = n.group.RunColdGC(ctx, 0)
		require.NoError(h.t, err)
	}
}

// -----------------------------------------------------------------------------
// Strict Per-Step & End-of-Seed Invariant Verification
// -----------------------------------------------------------------------------

func (h *outboxMoveFuzzHarness) verifyInvariants(ctx context.Context, checkOptionCParity bool) {
	h.t.Helper()

	// 1. Verify source partitions: monotonic SourceAckedThrough, pending intents,
	//    and anchor durability across primary (and followers when flushed).
	for _, srcPart := range []partition.PartitionID{fuzzSrcPartA, fuzzSrcPartB} {
		sRF3, _ := h.srcRF3(srcPart)
		if checkOptionCParity {
			sRF3.flushAll(ctx)
		}
		nodes := []*outboxFuzzNode{sRF3.primaryNode()}
		if checkOptionCParity {
			nodes = sRF3.nodes
		}
		for _, n := range nodes {
			rdr := fuzzSourceReader(h.t, n.group, srcPart)
			for _, dstPart := range []partition.PartitionID{fuzzDstPart1, fuzzDstPart2} {
				gotAcked, err := outbox.SourceAckedThrough(rdr, dstPart)
				require.NoError(h.t, err)
				wantAcked := h.ackedThrough[[2]partition.PartitionID{srcPart, dstPart}]
				require.Equal(h.t, wantAcked, gotAcked,
					"node %s src=%d dst=%d SourceAckedThrough mismatch", n.nodeID, srcPart, dstPart)
			}
			// Verify pending intents match oracle exactly.
			pis, err := outbox.PendingIntents(rdr, 0)
			require.NoError(h.t, err)
			gotPending := make(map[outbox.OpKey]bool, len(pis))
			for _, pi := range pis {
				gotPending[pi.Key] = true
			}
			for k, tr := range h.intents {
				if k.SourcePartID != srcPart {
					continue
				}
				if tr.state == fuzzIntentResolved {
					require.False(h.t, gotPending[k],
						"node %s src=%d resolved op %+v still present in PendingIntents", n.nodeID, srcPart, k)
				} else {
					require.True(h.t, gotPending[k],
						"node %s src=%d unresolved op %+v LOST from PendingIntents", n.nodeID, srcPart, k)
				}
			}
			// Verify anchor records on source match oracle (alive vs aborted).
			for ak, alive := range h.anchorAlive[srcPart] {
				_, found, err := rdr.Get(fuzzAnchorPebbleKey([]byte(ak)))
				require.NoError(h.t, err)
				require.Equal(h.t, alive, found,
					"node %s src=%d anchor %q presence mismatch", n.nodeID, srcPart, ak)
			}
		}
	}

	// 2. Verify destination partitions: monotonic RetiredThroughOpID, zero
	//    unpruned sparse outcomes <= RetiredThroughOpID, exact cached outcomes
	//    for delivered ops > RetiredThroughOpID, raw Pebble cold bijection, and
	//    RF3 Option C CompareLogicalState parity!
	for _, dstPart := range []partition.PartitionID{fuzzDstPart1, fuzzDstPart2} {
		dRF3, _ := h.dstRF3(dstPart)
		if checkOptionCParity {
			dRF3.flushAll(ctx)
		}
		nodes := []*outboxFuzzNode{dRF3.primaryNode()}
		if checkOptionCParity {
			nodes = dRF3.nodes
		}
		for _, n := range nodes {
			for _, srcPart := range []partition.PartitionID{fuzzSrcPartA, fuzzSrcPartB} {
				gotRet, err := n.group.OutboxRetiredThrough(dstPart, srcPart)
				require.NoError(h.t, err)
				wantRet := h.retiredThru[[2]partition.PartitionID{dstPart, srcPart}]
				require.Equal(h.t, wantRet, gotRet,
					"node %s dst=%d src=%d RetiredThroughOpID mismatch", n.nodeID, dstPart, srcPart)
			}
			for _, tr := range h.intentList {
				if tr.intent.DestPartID != dstPart || tr.state == fuzzIntentPending {
					continue
				}
				rt := h.retiredThru[[2]partition.PartitionID{dstPart, tr.key.SourcePartID}]
				gotOut, found, err := n.group.OutboxSparseOutcome(dstPart, tr.key)
				require.NoError(h.t, err)
				if tr.key.SourceOpID <= rt {
					require.False(h.t, found,
						"node %s dst=%d retired op %+v (<= %d) still has unpruned sparse outcome",
						n.nodeID, dstPart, tr.key, rt)
				} else {
					require.True(h.t, found,
						"node %s dst=%d unretired delivered op %+v (> %d) missing sparse outcome",
						n.nodeID, dstPart, tr.key, rt)
					require.Equal(h.t, tr.outcome, gotOut,
						"node %s dst=%d sparse outcome mismatch for %+v", n.nodeID, dstPart, tr.key)
				}
			}
		}

		if checkOptionCParity {
			// Option C full logical state parity across all 3 RF3 replicas (with payload CRC!).
			pri := dRF3.primaryNode()
			priSnap, err := pri.group.SnapshotLogicalState(ctx, dstPart, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
			require.NoError(h.t, err)
			for _, f := range dRF3.followerNodes() {
				fSnap, ferr := f.group.SnapshotLogicalState(ctx, dstPart, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
				require.NoError(h.t, ferr)
				diffs := queueengine.CompareLogicalState(priSnap, fSnap)
				require.Nil(h.t, diffs,
					"RF3 Option C parity diff on dst=%d between primary %s and follower %s", dstPart, pri.nodeID, f.nodeID)
			}
			// Raw Pebble cold bijection check on primary.
			p := pri.group.partition(dstPart)
			require.NotNil(h.t, p)
			requireRawPebbleColdBijection(h.t, p)
		}
	}
}

// drainAndVerifyResourceReturn drains every pending outbox intent, retires all
// outcomes, drains all remaining queue items (including triggered FinalizeOnEmpty
// jobs), runs Checkpoint + RunColdGC, and enforces Rule #2 post-drain resource
// return across all 3 RF3 replicas!
func (h *outboxMoveFuzzHarness) drainAndVerifyResourceReturn(ctx context.Context) {
	h.t.Helper()

	// 1. Dispatch all remaining pending outbox intents.
	for _, tr := range h.intentList {
		if tr.state == fuzzIntentPending {
			h.stepDispatchIntent(ctx, tr)
		}
	}
	// 2. Resolve/abort all delivered intents on source partitions.
	for _, tr := range h.intentList {
		if tr.state == fuzzIntentDelivered {
			h.stepResolveOnSource(ctx, tr)
		}
	}
	// 3. Fully retire all outcomes on destination partitions (and client commands on source).
	for _, srcPart := range []partition.PartitionID{fuzzSrcPartA, fuzzSrcPartB} {
		sRF3, srcEp := h.srcRF3(srcPart)
		if cmdSeq := h.clientCmdSeq[srcPart]; cmdSeq > 0 {
			_, err := sRF3.primaryNode().group.RetireOutbox(ctx, srcPart, srcEp, fuzzClientSrcPart, cmdSeq, 10000)
			require.NoError(h.t, err)
		}
		sRF3.flushAll(ctx)
		for _, dstPart := range []partition.PartitionID{fuzzDstPart1, fuzzDstPart2} {
			pair := [2]partition.PartitionID{srcPart, dstPart}
			h.stepRetireOnDest(ctx, &pair, true)
		}
	}

	// Verify 0 pending intents, 0 sparse resolved on source, and 0 sparse outcomes on destination!
	for _, srcPart := range []partition.PartitionID{fuzzSrcPartA, fuzzSrcPartB} {
		sRF3, _ := h.srcRF3(srcPart)
		sRF3.flushAll(ctx)
		for _, n := range sRF3.nodes {
			rdr := fuzzSourceReader(h.t, n.group, srcPart)
			pis, err := outbox.PendingIntents(rdr, 0)
			require.NoError(h.t, err)
			require.Empty(h.t, pis, "node %s src=%d must have 0 pending intents after drain", n.nodeID, srcPart)
			for _, dstPart := range []partition.PartitionID{fuzzDstPart1, fuzzDstPart2} {
				sparse, serr := outbox.SourceSparseResolved(rdr, dstPart)
				require.NoError(h.t, serr)
				require.Empty(h.t, sparse, "node %s src=%d dst=%d must have 0 sparse resolved keys after drain", n.nodeID, srcPart, dstPart)
			}
		}
	}
	for _, dstPart := range []partition.PartitionID{fuzzDstPart1, fuzzDstPart2} {
		dRF3, _ := h.dstRF3(dstPart)
		dRF3.flushAll(ctx)
		for _, n := range dRF3.nodes {
			p := n.group.partition(dstPart)
			require.NotNil(h.t, p)
			rdr := outbox.NewPebbleReader(p.pebbleHandle)
			for _, srcPart := range []partition.PartitionID{fuzzSrcPartA, fuzzSrcPartB} {
				cnt, err := outbox.SparseOutcomeCount(rdr, srcPart)
				require.NoError(h.t, err)
				require.Zero(h.t, cnt, "node %s dst=%d src=%d must have 0 sparse outcomes after full retire", n.nodeID, dstPart, srcPart)
				gotRet, err := n.group.OutboxRetiredThrough(dstPart, srcPart)
				require.NoError(h.t, err)
				require.Equal(h.t, h.ackedThrough[[2]partition.PartitionID{srcPart, dstPart}], gotRet)
			}
		}
	}

	// 4. Advance clock past all scheduled timestamps and lease expiries, scavenge
	//    any expired leases, then drain EVERY live queue item (including all
	//    triggered FinalizeOnEmpty jobs)!
	h.clk.Advance(10 * time.Minute)
	for _, dstPart := range []partition.PartitionID{fuzzDstPart1, fuzzDstPart2} {
		h.scavengeDest(ctx, dstPart)
		dRF3, dstEp := h.dstRF3(dstPart)
		dstPri := dRF3.primaryNode().group

		// Build list of pointers to drain: all normal pointers + all finalize pointers.
		drainPtrs := slices.Clone(h.ptrs[dstPart])
		seenFinPtr := map[stqueue.PointerHash]bool{}
		for _, run := range h.runsByGroup[dstPart] {
			fp := stqueue.FinalizePointer(run.scope)
			fh := fp.PointerHash()
			if !seenFinPtr[fh] {
				seenFinPtr[fh] = true
				drainPtrs = append(drainPtrs, fp)
			}
		}

		// Loop until a full pass across all pointers yields 0 items (handles
		// newly-triggered FinalizeOnEmpty items produced while draining normal jobs!).
		for {
			drainedAny := false
			for _, ptr := range drainPtrs {
				for {
					claim, err := dstPri.ClaimBatch(ctx, dstPart, dstEp, queueengine.ClaimBatchReq{
						Pointer:    ptr,
						MaxItems:   16,
						LeaseTTLMS: 30_000,
						ClientID:   "fuzz-drainer",
					})
					require.NoError(h.t, err)
					if len(claim.Items) == 0 {
						break
					}
					drainedAny = true
					for _, ci := range claim.Items {
						if ci.Flags&stqueue.ItemFlagFinalize != 0 {
							require.NoError(h.t, dstPri.AckLease(ctx, dstPart, dstEp, queueengine.AckLeaseReq{
								ItemKey:  ci.ItemKey,
								Token:    ci.Token,
								ClientID: "fuzz-drainer",
							}))
							h.onFinalizeItemAcked(dstPart, ci.GroupID)
							h.finalizeJobs++
							continue
						}

						job, ok := h.jobsByKey[dstPart][ci.ItemKey]
						require.True(h.t, ok, "drain claimed unknown item %q on dst=%d", string(ci.ItemID), dstPart)
						require.NotEqual(h.t, fuzzJobAcked, job.state, "DRAIN RESURRECTION: acked item %q", job.itemID)
						require.NotEqual(h.t, fuzzJobCanceled, job.state, "DRAIN RESURRECTION: canceled item %q", job.itemID)
						require.Equal(h.t, job.payload, ci.Payload, "DRAIN PAYLOAD MISMATCH for %q", job.itemID)

						if job.finalizeOnEmpty {
							if run, ok := h.runsByGroup[dstPart][job.groupID]; ok {
								run.armed = true
							}
						}
						require.NoError(h.t, dstPri.AckLease(ctx, dstPart, dstEp, queueengine.AckLeaseReq{
							ItemKey:  ci.ItemKey,
							Token:    ci.Token,
							ClientID: "fuzz-drainer",
						}))
						job.state = fuzzJobAcked
						h.onNormalItemRemovedFromRun(dstPart, job.groupID, job.itemKey)
					}
				}
			}
			if !drainedAny {
				break
			}
		}

		// Assert EVERY expected job was delivered (zero lost jobs!) and EVERY
		// armed FinalizeOnEmpty run emitted & acked its finalize job!
		for _, job := range h.jobsByKey[dstPart] {
			require.True(h.t, job.state == fuzzJobAcked || job.state == fuzzJobCanceled,
				"LOST JOB: item %q on dst=%d ended in state %d (atMS=%d now=%d)",
				job.itemID, dstPart, job.state, job.atMS, h.clk.NowMS())
		}
		for _, run := range h.runsByGroup[dstPart] {
			require.False(h.t, run.finalizePending,
				"MISSING FINALIZE JOB for armed FinalizeOnEmpty run %x on dst=%d", run.groupID, dstPart)
			require.False(h.t, run.armed,
				"UNTRACKED FINALIZE RUN still armed for %x on dst=%d", run.groupID, dstPart)
		}
	}

	// 5. Post-drain delayed duplicate check: replaying retired intents MUST
	//    return DeliveryAlreadyRetired and leave the drained queues completely empty!
	for _, tr := range h.intentList {
		if tr.state != fuzzIntentResolved {
			continue
		}
		dstPart := tr.intent.DestPartID
		dRF3, dstEp := h.dstRF3(dstPart)
		res, err := dRF3.primaryNode().group.DeliverOutbox(ctx, dstPart, dstEp, tr.intent)
		require.NoError(h.t, err)
		require.Equal(h.t, outbox.DeliveryAlreadyRetired, res.Status,
			"post-drain delayed duplicate %+v must be fenced as DeliveryAlreadyRetired", tr.key)
		break // verify at least one per seed after full drain
	}

	// 6. Run Checkpoint + RunColdGC ticks across all 3 RF3 replicas on both
	//    destination groups and enforce Rule #2 resource-return invariants!
	for _, dstPart := range []partition.PartitionID{fuzzDstPart1, fuzzDstPart2} {
		dRF3, _ := h.dstRF3(dstPart)
		dRF3.flushAll(ctx)
		for range 3 {
			h.clk.Advance(15 * time.Second)
			for _, n := range dRF3.nodes {
				_, err := n.group.Checkpoint(ctx)
				require.NoError(h.t, err)
				_, err = n.group.RunColdGC(ctx, 0)
				require.NoError(h.t, err)
			}
		}

		// Final Option C parity + zero live items/leases/runs/pendingCut/raw cold keys/sealed segments!
		pri := dRF3.primaryNode()
		priSnap, err := pri.group.SnapshotLogicalState(ctx, dstPart, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(h.t, err)
		require.Empty(h.t, priSnap.Items, "dst=%d must have 0 live items after drain", dstPart)
		require.Empty(h.t, priSnap.Leases, "dst=%d must have 0 active leases after drain", dstPart)
		require.Empty(h.t, priSnap.Runs, "dst=%d must have 0 tracked runs after drain", dstPart)

		for _, n := range dRF3.nodes {
			snap, serr := n.group.SnapshotLogicalState(ctx, dstPart, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
			require.NoError(h.t, serr)
			require.Nil(h.t, queueengine.CompareLogicalState(priSnap, snap),
				"post-drain RF3 Option C parity diff on dst=%d node=%s", dstPart, n.nodeID)

			p := n.group.partition(dstPart)
			require.NotNil(h.t, p)
			require.Zero(h.t, p.qv2.PendingCutSize(), "node %s dst=%d PendingCutSize must be 0 after drain", n.nodeID, dstPart)
			stats := requireRawPebbleColdBijection(h.t, p)
			require.Zero(h.t, stats.liveExactKeys, "node %s dst=%d live 0x7B keys must be 0 after drain", n.nodeID, dstPart)
			require.Zero(h.t, stats.orderKeys, "node %s dst=%d raw 0x79 keys must be 0 after drain", n.nodeID, dstPart)
			require.Zero(h.t, stats.exactKeys, "node %s dst=%d raw 0x7B keys must be 0 after drain", n.nodeID, dstPart)
			require.Zero(h.t, stats.eligibilityKeys, "node %s dst=%d raw 0x7A keys must be 0 after drain", n.nodeID, dstPart)
			require.Zero(h.t, p.coldStore.DiskStats().SealedSegments, "node %s dst=%d sealed coldlog segments must return to 0 after drain", n.nodeID, dstPart)
		}
	}
}

func runOutboxMoveFuzzSeed(t *testing.T, seed uint64, steps int, trace bool) {
	t.Helper()
	ctx := context.Background()
	h := newOutboxMoveFuzzHarness(t, seed, trace)

	// Seed initial intents across both source -> destination pairs.
	for range 4 {
		h.stepStageIntent(ctx, 0, 0)
	}
	h.stepDispatchIntent(ctx, nil)
	h.stepDispatchIntent(ctx, nil)

	for step := range steps {
		roll := h.rng.IntN(100)
		switch {
		case roll < 22: // Stage 1-2 new outbox intents
			h.stepStageIntent(ctx, 0, 0)
			if h.rng.IntN(3) == 0 {
				h.stepStageIntent(ctx, 0, 0)
			}
		case roll < 42: // Dispatch pending intent (in-order or out-of-order)
			h.stepDispatchIntent(ctx, nil)
		case roll < 54: // Resolve / Abort / ImplicitCommit on source
			h.stepResolveOnSource(ctx, nil)
		case roll < 64: // Paginated RetireOutbox on destination
			h.stepRetireOnDest(ctx, nil, false)
		case roll < 73: // Replay stale/delayed duplicate (retired or cached)
			h.stepReplayDelayedDuplicate(ctx)
		case roll < 83: // Claim / Ack / Requeue on destination (grows Single-Cut!)
			h.stepClaimAndMutate(ctx)
		case roll < 89: // Interleaved CancelItem / CancelGroup / windowed BulkCancel
			h.stepCancel(ctx)
		case roll < 93: // Live 7-step partition move (Source OR Destination!)
			h.stepMovePartition(ctx, h.rng.IntN(2) == 0)
		case roll < 96: // Primary failover (Source OR Destination!)
			h.stepFailover(ctx)
		case roll < 99: // Single-Cut power-loss crash & reopen!
			h.stepCrash(ctx)
		default: // Checkpoint + ColdGC
			h.stepCheckpointAndGC(ctx)
		}

		// Per-step lightweight invariant check; periodic full Option C RF3 parity check!
		fullCheck := (step+1)%8 == 0 || roll >= 89
		h.verifyInvariants(ctx, fullCheck)
	}

	// Ensure every seed exercised at least one source move, one dest move, one crash, and one failover.
	if h.movesSrc == 0 {
		h.stepMovePartition(ctx, true)
		h.verifyInvariants(ctx, true)
	}
	if h.movesDst == 0 {
		h.stepMovePartition(ctx, false)
		h.verifyInvariants(ctx, true)
	}
	if h.crashes == 0 {
		h.stepCrash(ctx)
		h.verifyInvariants(ctx, true)
	}
	if h.failovers == 0 {
		h.stepFailover(ctx)
		h.verifyInvariants(ctx, true)
	}

	h.drainAndVerifyResourceReturn(ctx)

	if trace {
		t.Logf("[seed=%d] SUMMARY intents=%d movesSrc=%d movesDst=%d scMoves=%d failovers=%d crashes=%d scCrashes=%d cancels=%d retDups=%d cachedDups=%d retPages=%d finalize=%d",
			seed, len(h.intentList), h.movesSrc, h.movesDst, h.singleCutMoveHits, h.failovers, h.crashes, h.singleCutCrashHits, h.cancels, h.retiredDups, h.cachedDups, h.retirePages, h.finalizeJobs)
	}
}

func parseFuzzEnvInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// TestQueueGroupOutboxMoveSingleCutFuzzer is Wave D S-Fuzz-5: always-on
// deterministic multi-seed fuzzer exercising the full cross-partition durable
// outbox transaction pipeline across live source/destination moves, Single-Cut
// power-loss crashes, failovers, paginated retirement, delayed duplicates, and
// interleaved cancels.
func TestQueueGroupOutboxMoveSingleCutFuzzer(t *testing.T) {
	seeds := parseFuzzEnvInt("QV2_OUTBOX_FUZZ_SEEDS", 4)
	steps := parseFuzzEnvInt("QV2_OUTBOX_FUZZ_STEPS", 35)
	trace := os.Getenv("QV2_OUTBOX_FUZZ_TRACE") == "1"

	for i := range seeds {
		seed := uint64(5001 + i)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			runOutboxMoveFuzzSeed(t, seed, steps, trace)
		})
	}
}

// -----------------------------------------------------------------------------
// Promoted Focused Regression Tests (caught by S-Fuzz-5)
// -----------------------------------------------------------------------------

// TestQueueGroupOutboxRegression_SeenRingIdempotentDuplicateRejected verifies
// the P1 bug caught by S-Fuzz-5 seed 5012: when a prior job was acked with
// IdempotencyTTLMS > 0 (populating queuev2's seenRing), delivering a brand-new
// outbox OpID targeting the same ItemID must persist OutcomeRejected with
// OutboxReasonDuplicateItem rather than failing with a transient
// queue.ErrIdempotentDuplicate error (which would stall outbox retirement and
// resurrect the job once seenRing TTL expires).
func TestQueueGroupOutboxRegression_SeenRingIdempotentDuplicateRejected(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	rf3 := newOutboxFuzzRF3(t, 650, clk, outboxFuzzGroupOpts{
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   30_000,
		hotHeadMaxItems:    4,
	}, 91001)

	const (
		srcPart partition.PartitionID    = 111
		dstPart partition.PartitionID    = 211
		ep      partition.OwnershipEpoch = 1
	)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, dstPart, ep))
	rf3.markCPActivated(dstPart, ep)
	rf3.flushAll(ctx)

	ptr := makeFuzzPtr(11, 1, 11)
	nowMS := clk.NowMS()
	req := stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("seen-ring-dup-item"),
		GroupID: makeFuzzULIDGroup(nowMS, 1),
		AtMS:    nowMS,
		Payload: bytes.Repeat([]byte("A"), 1024),
	}
	raw, err := EncodeEnqueueOutboxPayload(req)
	require.NoError(t, err)

	// 1. Deliver op 1 -> Accepted, claim, and Ack with 60s IdempotencyTTLMS.
	res1, err := pri.DeliverOutbox(ctx, dstPart, ep, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       outbox.OpKindEnqueue,
		Payload:    raw,
	})
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryApplied, res1.Status)
	require.Equal(t, outbox.OutcomeAccepted, res1.Outcome.Code)

	claim, err := pri.ClaimBatch(ctx, dstPart, ep, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   4,
		LeaseTTLMS: 30_000,
		ClientID:   "w1",
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	require.NoError(t, pri.AckLease(ctx, dstPart, ep, queueengine.AckLeaseReq{
		ItemKey:          claim.Items[0].ItemKey,
		Token:            claim.Items[0].Token,
		ClientID:         "w1",
		IdempotencyTTLMS: 60_000,
	}))
	rf3.flushAll(ctx)

	// 2. Deliver brand-new op 2 with the SAME ItemID while still within seenRing TTL:
	//    must persist OutcomeRejected(OutboxReasonDuplicateItem), NOT return an error!
	res2, err := pri.DeliverOutbox(ctx, dstPart, ep, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
		DestPartID: dstPart,
		Kind:       outbox.OpKindEnqueue,
		Payload:    raw,
	})
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryApplied, res2.Status)
	require.Equal(t, outbox.OutcomeRejected, res2.Outcome.Code)
	require.Equal(t, OutboxReasonDuplicateItem, res2.Outcome.Reason)

	// 3. Advance past seenRing TTL and retry op 2: cached OutcomeRejected must
	//    remain deterministic and NEVER resurrect the job!
	clk.Advance(2 * time.Minute)
	res2Retry, err := pri.DeliverOutbox(ctx, dstPart, ep, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
		DestPartID: dstPart,
		Kind:       outbox.OpKindEnqueue,
		Payload:    raw,
	})
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryCachedOutcome, res2Retry.Status)
	require.Equal(t, outbox.OutcomeRejected, res2Retry.Outcome.Code)
	require.Equal(t, OutboxReasonDuplicateItem, res2Retry.Outcome.Reason)

	// 4. Verify Option C RF3 parity and empty queue.
	rf3.flushAll(ctx)
	priSnap, err := pri.SnapshotLogicalState(ctx, dstPart, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
	require.NoError(t, err)
	require.Empty(t, priSnap.Items)
	for _, f := range rf3.followerNodes() {
		fSnap, ferr := f.group.SnapshotLogicalState(ctx, dstPart, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, ferr)
		require.Nil(t, queueengine.CompareLogicalState(priSnap, fSnap))
	}
}

// TestQueueGroupOutboxRegression_FinalizeOnEmptyFieldPreservedThroughOutbox
// verifies that EncodeEnqueueOutboxPayload / DecodeEnqueueOutboxPayload preserve
// EnqueueReq.FinalizeOnEmpty=true even when Flags does not manually include
// ItemFlagFinalizeOnEmpty, and that the triggered ItemFlagFinalize job survives
// a Single-Cut power-loss crash and delivers cleanly.
func TestQueueGroupOutboxRegression_FinalizeOnEmptyFieldPreservedThroughOutbox(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	rf3 := newOutboxFuzzRF3(t, 651, clk, outboxFuzzGroupOpts{
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   30_000,
		hotHeadMaxItems:    4,
	}, 92001)

	const (
		srcPart partition.PartitionID    = 112
		dstPart partition.PartitionID    = 212
		ep      partition.OwnershipEpoch = 1
	)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, dstPart, ep))
	rf3.markCPActivated(dstPart, ep)
	rf3.flushAll(ctx)

	ptr := makeFuzzPtr(12, 3, 12)
	nowMS := clk.NowMS()
	gid := makeFuzzULIDGroup(nowMS, 42)
	req := stqueue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("foe-via-outbox-field-only"),
		GroupID:         gid,
		AtMS:            nowMS,
		Flags:           0,    // intentionally 0; only FinalizeOnEmpty boolean is set
		FinalizeOnEmpty: true, // must be preserved across Encode/Decode!
		Payload:         bytes.Repeat([]byte("F"), 1024),
	}
	raw, err := EncodeEnqueueOutboxPayload(req)
	require.NoError(t, err)
	decoded, err := DecodeEnqueueOutboxPayload(raw)
	require.NoError(t, err)
	require.True(t, decoded.FinalizeOnEmpty)
	require.NotZero(t, decoded.Flags&stqueue.ItemFlagFinalizeOnEmpty)

	res, err := pri.DeliverOutbox(ctx, dstPart, ep, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       outbox.OpKindEnqueue,
		Payload:    raw,
	})
	require.NoError(t, err)
	require.Equal(t, outbox.OutcomeAccepted, res.Outcome.Code)

	// Claim and Ack the Start item -> must arm FinalizeOnEmpty and emit ItemFlagFinalize!
	claim, err := pri.ClaimBatch(ctx, dstPart, ep, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   4,
		LeaseTTLMS: 30_000,
		ClientID:   "w-foe",
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	require.NoError(t, pri.AckLease(ctx, dstPart, ep, queueengine.AckLeaseReq{
		ItemKey:  claim.Items[0].ItemKey,
		Token:    claim.Items[0].Token,
		ClientID: "w-foe",
	}))
	rf3.flushAll(ctx)

	// Full-group power-loss crash BEFORE Checkpoint, reopen, and verify ItemFlagFinalize delivers!
	rf3.crashAllAndReopen(ctx, sim.PowerLossDropAll, 0, rand.New(rand.NewPCG(77, 88)), map[partition.PartitionID]partition.OwnershipEpoch{dstPart: ep})
	pri2 := rf3.primaryNode().group

	finClaim, err := pri2.ClaimBatch(ctx, dstPart, ep, queueengine.ClaimBatchReq{
		Pointer:    stqueue.FinalizePointer(ptr.Scope),
		MaxItems:   4,
		LeaseTTLMS: 30_000,
		ClientID:   "w-foe-fin",
	})
	require.NoError(t, err)
	require.Len(t, finClaim.Items, 1, "expected ItemFlagFinalize job to fire and survive power-loss crash")
	require.NotZero(t, finClaim.Items[0].Flags&stqueue.ItemFlagFinalize)
	require.Equal(t, gid, finClaim.Items[0].GroupID)
	require.NoError(t, pri2.AckLease(ctx, dstPart, ep, queueengine.AckLeaseReq{
		ItemKey:  finClaim.Items[0].ItemKey,
		Token:    finClaim.Items[0].Token,
		ClientID: "w-foe-fin",
	}))
}

// TestQueueGroupOutboxRegression_PointInTimeCancelVsPreStagedOutboxIntent
// explicitly verifies point-in-time cancel semantics across outbox delivery,
// retirement, and delayed duplicates:
//  1. Item 1 delivered before CancelGroup is canceled and never delivered.
//  2. Item 2 staged on source before CancelGroup (same GroupID) and delivered
//     AFTER CancelGroup is accepted and runs normally.
//  3. After RetireOutbox advances RetiredThroughOpID past Item 1, replaying a
//     delayed duplicate of Item 1 returns DeliveryAlreadyRetired and never
//     resurrects the canceled job.
func TestQueueGroupOutboxRegression_PointInTimeCancelVsPreStagedOutboxIntent(t *testing.T) {
	ctx := context.Background()
	h := newOutboxMoveFuzzHarness(t, 7777, false)

	srcRF3, srcEp := h.srcRF3(fuzzSrcPartA)
	dstRF3, dstEp := h.dstRF3(fuzzDstPart1)
	ptr := h.ptrs[fuzzDstPart1][0]
	nowMS := h.clk.NowMS()
	gid := makeFuzzULIDGroup(nowMS, 999)

	stageOnSrc := func(itemID string, atMS int64) outbox.Intent {
		req := stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(itemID),
			GroupID: gid,
			AtMS:    atMS,
			Payload: bytes.Repeat([]byte(itemID[:1]), 1024),
		}
		raw, err := EncodeEnqueueOutboxPayload(req)
		require.NoError(t, err)
		cmd := encodeFuzzSrcStageCmd(fuzzSrcStageCmd{
			DestPartID: fuzzDstPart1,
			Kind:       outbox.OpKindEnqueue,
			AnchorKey:  []byte("anchor-" + itemID),
			Payload:    raw,
		})
		res, err := srcRF3.primaryNode().group.DeliverOutbox(ctx, fuzzSrcPartA, srcEp, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: fuzzClientSrcPart, SourceOpID: h.nextSrcCmdOpID(fuzzSrcPartA)},
			DestPartID: fuzzSrcPartA,
			Kind:       fuzzOpSrcStage,
			Payload:    cmd,
		})
		require.NoError(t, err)
		opID := partition.PartitionSeq(binary.BigEndian.Uint64(res.Outcome.Meta))
		return outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: fuzzSrcPartA, SourceOpID: opID},
			DestPartID: fuzzDstPart1,
			Kind:       outbox.OpKindEnqueue,
			AnchorKey:  []byte("anchor-" + itemID),
			Payload:    raw,
		}
	}

	// Stage BOTH intents on source before any cancel.
	intent1 := stageOnSrc("pre-cancel-job", nowMS+60_000)  // cold
	intent2 := stageOnSrc("post-cancel-job", nowMS+60_000) // cold

	// Deliver intent1 BEFORE CancelGroup.
	res1, err := dstRF3.primaryNode().group.DeliverOutbox(ctx, fuzzDstPart1, dstEp, intent1)
	require.NoError(t, err)
	require.Equal(t, outbox.OutcomeAccepted, res1.Outcome.Code)

	// CancelGroup on destination!
	require.NoError(t, dstRF3.primaryNode().group.CancelGroup(ctx, fuzzDstPart1, dstEp, stqueue.CancelGroupReq{
		GroupID:    gid,
		GroupScope: ptr.Scope.L4,
	}))

	// Now deliver pre-staged intent2 AFTER CancelGroup -> must be accepted!
	res2, err := dstRF3.primaryNode().group.DeliverOutbox(ctx, fuzzDstPart1, dstEp, intent2)
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryApplied, res2.Status)
	require.Equal(t, outbox.OutcomeAccepted, res2.Outcome.Code)

	// Retire through intent2's opID, then replay delayed duplicate of intent1.
	retRes, err := dstRF3.primaryNode().group.RetireOutbox(ctx, fuzzDstPart1, dstEp, fuzzSrcPartA, intent2.Key.SourceOpID, 10)
	require.NoError(t, err)
	require.Equal(t, intent2.Key.SourceOpID, retRes.AppliedThrough)

	dup1, err := dstRF3.primaryNode().group.DeliverOutbox(ctx, fuzzDstPart1, dstEp, intent1)
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryAlreadyRetired, dup1.Status)

	// Advance clock and claim: ONLY post-cancel-job must be delivered!
	h.clk.Advance(2 * time.Minute)
	claim, err := dstRF3.primaryNode().group.ClaimBatch(ctx, fuzzDstPart1, dstEp, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   10,
		LeaseTTLMS: 30_000,
		ClientID:   "w-pit",
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	require.Equal(t, "post-cancel-job", string(claim.Items[0].ItemID))
}

// TestQueueGroupOutboxConcurrentDeliverCancelRetireRace is a concurrent -race
// stress test racing DeliverOutbox (hot + cold + FinalizeOnEmpty + retries),
// CancelItem / CancelGroup / windowed BulkCancel, paginated RetireOutbox +
// post-retire delayed duplicates, ClaimBatch/AckLease/Requeue, and
// Checkpoint/RunColdGC on an RF3 QueueGroup, then asserting exact Option C
// replica parity and Rule #2 post-drain resource return.
func TestQueueGroupOutboxConcurrentDeliverCancelRetireRace(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	rf3 := newOutboxFuzzRF3(t, 652, clk, outboxFuzzGroupOpts{
		coldLogSegmentSize: 8 << 10,
		directColdLeadMS:   30_000,
		hotHeadMaxItems:    4,
	}, 93001)

	const (
		srcPart partition.PartitionID    = 113
		dstPart partition.PartitionID    = 213
		ep      partition.OwnershipEpoch = 1
		numOps                           = 60
	)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, dstPart, ep))
	rf3.markCPActivated(dstPart, ep)
	rf3.flushAll(ctx)

	ptrs := []stqueue.PointerKey{
		makeFuzzPtr(13, 1, 31),
		makeFuzzPtr(13, 2, 31),
		makeFuzzPtr(13, 3, 32),
	}
	baseMS := clk.NowMS()
	rng := rand.New(rand.NewPCG(93001, 93002))

	intents := make([]outbox.Intent, numOps)
	itemKeys := make([]stqueue.ItemKey, numOps)
	groups := make([][16]byte, numOps)
	itemPtrs := make([]stqueue.PointerKey, numOps)
	for i := range numOps {
		ptr := ptrs[i%len(ptrs)]
		gid := makeFuzzULIDGroup(baseMS+int64(i*100), uint64(i+1))
		atMS := baseMS + int64(i*10)
		if i%2 == 0 {
			atMS = baseMS + 60_000 + int64(i*10) // direct cold
		}
		itemID := fmt.Sprintf("race-ob-%03d", i)
		req := stqueue.EnqueueReq{
			Pointer:         ptr,
			ItemID:          []byte(itemID),
			GroupID:         gid,
			AtMS:            atMS,
			FinalizeOnEmpty: i%6 == 0,
			Payload:         makeFuzzPayload(rng, itemID, 1),
		}
		raw, err := EncodeEnqueueOutboxPayload(req)
		require.NoError(t, err)
		intents[i] = outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: partition.PartitionSeq(i + 1)},
			DestPartID: dstPart,
			Kind:       outbox.OpKindEnqueue,
			Payload:    raw,
		}
		itemKeys[i] = stqueue.HashItemID([]byte(itemID))
		groups[i] = gid
		itemPtrs[i] = ptr
	}

	var (
		wg          sync.WaitGroup
		errCh       = make(chan error, 8)
		deliveredUp = make(chan partition.PartitionSeq, numOps)
	)
	recordErr := func(err error) {
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
		}
	}

	// Goroutine 1: Deliver all intents + occasional immediate retries.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(deliveredUp)
		for i, intent := range intents {
			res, err := pri.DeliverOutbox(ctx, dstPart, ep, intent)
			if err != nil {
				recordErr(fmt.Errorf("deliver %d: %w", i, err))
				return
			}
			if res.Status != outbox.DeliveryApplied && res.Status != outbox.DeliveryCachedOutcome && res.Status != outbox.DeliveryAlreadyRetired {
				recordErr(fmt.Errorf("deliver %d unexpected status %v", i, res.Status))
				return
			}
			if i%3 == 0 {
				if _, rerr := pri.DeliverOutbox(ctx, dstPart, ep, intent); rerr != nil {
					recordErr(fmt.Errorf("retry %d: %w", i, rerr))
					return
				}
			}
			deliveredUp <- intent.Key.SourceOpID
		}
	}()

	// Goroutine 2: Concurrent CancelItem / CancelGroup / windowed BulkCancel.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range numOps {
			switch i % 9 {
			case 0:
				if err := pri.CancelItem(ctx, dstPart, ep, stqueue.CancelItemReq{
					Pointer:    itemPtrs[i],
					ItemIDHash: itemKeys[i],
					GroupID:    groups[i],
				}); err != nil {
					recordErr(fmt.Errorf("cancelItem %d: %w", i, err))
					return
				}
			case 3:
				if err := pri.CancelGroup(ctx, dstPart, ep, stqueue.CancelGroupReq{
					GroupID:    groups[i],
					GroupScope: itemPtrs[i].Scope.L4,
				}); err != nil {
					recordErr(fmt.Errorf("cancelGroup %d: %w", i, err))
					return
				}
			case 6:
				ts := baseMS + int64(i*100)
				if err := pri.BulkCancel(ctx, dstPart, ep, stqueue.BulkCancelReq{
					GroupScope: itemPtrs[i].Scope.L4,
					StartMS:    ts - 150,
					EndMS:      ts + 150,
				}); err != nil {
					recordErr(fmt.Errorf("bulkCancel %d: %w", i, err))
					return
				}
			}
		}
	}()

	// Goroutine 3: Paginated RetireOutbox + post-retire delayed duplicate replays.
	wg.Add(1)
	go func() {
		defer wg.Done()
		var maxRet partition.PartitionSeq
		for seq := range deliveredUp {
			if seq <= maxRet {
				continue
			}
			retRes, err := pri.RetireOutbox(ctx, dstPart, ep, srcPart, seq, 2)
			if err != nil {
				recordErr(fmt.Errorf("retire %d: %w", seq, err))
				return
			}
			if retRes.AppliedThrough < maxRet {
				recordErr(fmt.Errorf("retiredThrough regressed %d < %d", retRes.AppliedThrough, maxRet))
				return
			}
			maxRet = retRes.AppliedThrough
			if maxRet >= 1 {
				dupRes, derr := pri.DeliverOutbox(ctx, dstPart, ep, intents[0])
				if derr != nil {
					recordErr(fmt.Errorf("post-retire dup: %w", derr))
					return
				}
				if dupRes.Status != outbox.DeliveryAlreadyRetired {
					recordErr(fmt.Errorf("expected DeliveryAlreadyRetired for op 1 <= %d, got %v", maxRet, dupRes.Status))
					return
				}
			}
		}
	}()

	// Goroutine 4: Concurrent ClaimBatch + AckLease/Requeue + Checkpoint/RunColdGC.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for round := range 20 {
			ptr := ptrs[round%len(ptrs)]
			claim, err := pri.ClaimBatch(ctx, dstPart, ep, queueengine.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				ClientID:   "race-worker",
			})
			if err != nil {
				recordErr(fmt.Errorf("claim round %d: %w", round, err))
				return
			}
			for j, ci := range claim.Items {
				if j%2 == 0 {
					if err := pri.AckLease(ctx, dstPart, ep, queueengine.AckLeaseReq{
						ItemKey:          ci.ItemKey,
						Token:            ci.Token,
						ClientID:         "race-worker",
						IdempotencyTTLMS: 60_000,
					}); err != nil {
						recordErr(fmt.Errorf("ack %s: %w", string(ci.ItemID), err))
						return
					}
				} else {
					if err := pri.Requeue(ctx, dstPart, ep, queueengine.RequeueReq{
						ItemKey:  ci.ItemKey,
						Token:    ci.Token,
						NewAtMS:  baseMS + 5000,
						ClientID: "race-worker",
					}); err != nil {
						recordErr(fmt.Errorf("requeue %s: %w", string(ci.ItemID), err))
						return
					}
				}
			}
			if round%5 == 4 {
				if _, err := pri.Checkpoint(ctx); err != nil {
					recordErr(fmt.Errorf("checkpoint: %w", err))
					return
				}
				if _, err := pri.RunColdGC(ctx, 0); err != nil {
					recordErr(fmt.Errorf("gc: %w", err))
					return
				}
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	// Fully retire all sparse outcomes through numOps.
	for {
		retRes, err := pri.RetireOutbox(ctx, dstPart, ep, srcPart, numOps, 32)
		require.NoError(t, err)
		if !retRes.HasMore {
			require.Equal(t, partition.PartitionSeq(numOps), retRes.AppliedThrough)
			break
		}
	}

	// Drain all remaining items (normal + FinalizeOnEmpty) to empty.
	clk.Advance(5 * time.Minute)
	_, err := pri.Scavenge(ctx, dstPart, ep, stqueue.ScavengeReq{MaxItems: 256})
	require.NoError(t, err)

	drainPtrs := slices.Clone(ptrs)
	for _, p := range ptrs {
		drainPtrs = append(drainPtrs, stqueue.FinalizePointer(p.Scope))
	}
	for {
		drained := false
		for _, ptr := range drainPtrs {
			for {
				claim, cerr := pri.ClaimBatch(ctx, dstPart, ep, queueengine.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   16,
					LeaseTTLMS: 30_000,
					ClientID:   "race-drainer",
				})
				require.NoError(t, cerr)
				if len(claim.Items) == 0 {
					break
				}
				drained = true
				for _, ci := range claim.Items {
					require.NoError(t, pri.AckLease(ctx, dstPart, ep, queueengine.AckLeaseReq{
						ItemKey:  ci.ItemKey,
						Token:    ci.Token,
						ClientID: "race-drainer",
					}))
				}
			}
		}
		if !drained {
			break
		}
	}

	// Rule #2 post-drain resource return + RF3 Option C parity across all 3 replicas.
	rf3.flushAll(ctx)
	for range 3 {
		clk.Advance(15 * time.Second)
		for _, n := range rf3.nodes {
			_, err := n.group.Checkpoint(ctx)
			require.NoError(t, err)
			_, err = n.group.RunColdGC(ctx, 0)
			require.NoError(t, err)
		}
	}
	priSnap, err := pri.SnapshotLogicalState(ctx, dstPart, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
	require.NoError(t, err)
	require.Empty(t, priSnap.Items)
	require.Empty(t, priSnap.Leases)
	require.Empty(t, priSnap.Runs)
	for _, n := range rf3.nodes {
		snap, serr := n.group.SnapshotLogicalState(ctx, dstPart, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, serr)
		require.Nil(t, queueengine.CompareLogicalState(priSnap, snap))
		p := n.group.partition(dstPart)
		require.NotNil(t, p)
		require.Zero(t, p.qv2.PendingCutSize())
		cnt, cerr := outbox.SparseOutcomeCount(outbox.NewPebbleReader(p.pebbleHandle), srcPart)
		require.NoError(t, cerr)
		require.Zero(t, cnt)
		stats := requireRawPebbleColdBijection(t, p)
		require.Zero(t, stats.orderKeys)
		require.Zero(t, stats.exactKeys)
		require.Zero(t, stats.eligibilityKeys)
		require.Zero(t, p.coldStore.DiskStats().SealedSegments)
	}
}
