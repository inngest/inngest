package cluster

import (
	"context"
	"encoding/binary"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

const (
	testQueueDefaultPartID partition.PartitionID    = 1
	testQueueDefaultEpoch  partition.OwnershipEpoch = 1
)

// openTestQueueGroup opens a single-partition in-memory/SimFS QueueGroup for
// unit and adversarial cluster tests (replacing legacy openTestQueueShard).
func openTestQueueGroup(
	tb testing.TB,
	clk sys.Clock,
	shardID uint32,
	seed uint64,
	startFenced bool,
	mutate func(*QueueGroupConfig),
) (*QueueGroup, *wal.WAL, *wal.NodeWALCoordinator) {
	tb.Helper()
	if clk == nil {
		clk = sim.NewSimClock(time.Unix(1_766_000_000, 0))
	}
	walFS := sim.NewSimFS(sim.NewRand(seed*31 + 1))
	metaFS := sim.NewSimFS(sim.NewRand(seed*31 + 2))
	w, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(64<<10),
	)
	require.NoError(tb, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	require.NoError(tb, err)

	var (
		fsMu   sync.Mutex
		coldFS = make(map[partition.PartitionID]*sim.SimFS)
	)
	initRole := queueengine.RolePrimary
	if startFenced {
		initRole = queueengine.RoleFollower
	}
	cfg := QueueGroupConfig{
		GroupID:          shardID,
		NodeID:           fmt.Sprintf("test-node-%d", shardID),
		Clock:            clk,
		WALCoord:         coord,
		MemDB:            mp.DBForGroup(shardID),
		MetaFS:           metaFS,
		StartFenced:      startFenced,
		InitialRole:      initRole,
		DeferEngineApply: true,
		OverlayBytes:     2 << 20,
		DirectColdLeadMS: 60_000,
		ColdLogFSFactory: func(partID partition.PartitionID) (sys.FileStore, error) {
			fsMu.Lock()
			defer fsMu.Unlock()
			if fs, ok := coldFS[partID]; ok {
				return fs, nil
			}
			fs := sim.NewSimFS(sim.NewRand(seed*31 + 3 + uint64(partID)*17))
			coldFS[partID] = fs
			return fs, nil
		},
		ColdLogRemoveFS: func(partID partition.PartitionID) error {
			fsMu.Lock()
			delete(coldFS, partID)
			fsMu.Unlock()
			return nil
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	qg, err := OpenQueueGroup(cfg)
	require.NoError(tb, err)

	require.NoError(tb, syncTestDefaultQueuePartition(qg))
	if !cfg.StartFenced {
		qg.OnBecamePrimary()
	}

	tb.Cleanup(func() {
		_ = qg.Close()
		_ = coord.Close()
		_ = mp.Close()
	})
	return qg, w, coord
}

func syncTestDefaultQueuePartition(qg *QueueGroup) error {
	shardID := qg.GroupID()
	tbl := &Table{
		Version: 1,
		Shards: map[uint32]ShardRow{
			shardID: {
				ShardID: shardID,
				Kind:    ShardKindQueue,
			},
		},
		QueueShardIDs: []uint32{shardID},
		Partitions: map[partition.PartitionID]PartitionRow{
			testQueueDefaultPartID: {
				PartitionID:    testQueueDefaultPartID,
				Kind:           ShardKindQueue,
				OwnerGroupID:   shardID,
				OwnershipEpoch: testQueueDefaultEpoch,
				OwnerActivated: true,
			},
		},
	}
	return qg.SyncPartitionsFromTable(tbl)
}

// queueGroupPrimaryPart returns the first primary partition ID and epoch mounted on qg.
func queueGroupPrimaryPart(tb testing.TB, qg *QueueGroup) (partition.PartitionID, partition.OwnershipEpoch) {
	tb.Helper()
	require.NotNil(tb, qg)
	pids := qg.PrimaryPartitionIDs()
	if len(pids) > 0 {
		ep, ok := qg.PartitionEpoch(pids[0])
		require.True(tb, ok)
		return pids[0], ep
	}
	return testQueueDefaultPartID, testQueueDefaultEpoch
}

// queueGroupPartitionForScope returns the (partID, epoch) owning scopeL4 on qg
// using table routing if available, falling back to qg's first primary partition.
func queueGroupPartitionForScope(tb testing.TB, tbl *Table, qg *QueueGroup, scopeL4 [16]byte) (partition.PartitionID, partition.OwnershipEpoch) {
	tb.Helper()
	require.NotNil(tb, qg)
	if tbl != nil {
		if pr, _, ok := tbl.RouteQueueGroupPartition(scopeL4); ok && pr.OwnerGroupID == qg.GroupID() {
			if ep, okEp := qg.PartitionEpoch(pr.PartitionID); okEp {
				return pr.PartitionID, ep
			}
			return pr.PartitionID, pr.OwnershipEpoch
		}
	}
	return queueGroupPrimaryPart(tb, qg)
}

// queueGroupEnqueueTestItem enqueues req on qg's matching partition.
func queueGroupEnqueueTestItem(ctx context.Context, tb testing.TB, tbl *Table, qg *QueueGroup, req stqueue.EnqueueReq) (queueengine.EnqueueResp, error) {
	tb.Helper()
	pid, ep := queueGroupPartitionForScope(tb, tbl, qg, req.Pointer.Scope.L4)
	return qg.Enqueue(ctx, pid, ep, req)
}

// queueGroupGetTestItem reads itemIDHash from qg (temporarily promoting if qg is
// an unfenced follower so test assertions can inspect follower state).
func queueGroupGetTestItem(ctx context.Context, tb testing.TB, tbl *Table, qg *QueueGroup, scopeL4 [16]byte, itemIDHash stqueue.ItemKey) (stqueue.StoredItem, error) {
	tb.Helper()
	pid, ep := queueGroupPartitionForScope(tb, tbl, qg, scopeL4)
	if qg.Role() == queueengine.RoleFollower && !qg.IsFenced() {
		term := qg.Term()
		qg.Unfence(term)
		defer qg.UnfenceFollower(term)
	}
	return qg.GetItem(ctx, pid, ep, itemIDHash)
}

// queueGroupAggStats sums queueengine.Stats across all mounted partitions of qg.
func queueGroupAggStats(qg *QueueGroup) queueengine.Stats {
	var total queueengine.Stats
	if qg == nil {
		return total
	}
	for _, p := range qg.sortedPartitionsSnapshot() {
		if p.Retired.Load() || p.qv2 == nil {
			continue
		}
		st := p.qv2.Stats()
		total.LivePointers += st.LivePointers
		total.HotItems += st.HotItems
		total.ColdItems += st.ColdItems
		total.InProgItems += st.InProgItems
		total.ProvisionalItems += st.ProvisionalItems
		total.PendingFinalizeCount += st.PendingFinalizeCount
	}
	return total
}

// queueGroupLogicalState captures a deterministic logical state snapshot across
// all mounted partitions of qg (verifying each partition's enumerable digest).
type queueGroupLogicalState struct {
	Runs       []queueengine.LogicalRunSnapshot
	Singletons []queueengine.LogicalRunSnapshot
	Digests    map[partition.PartitionID][2]uint64
}

func queueGroupSnapshotLogical(ctx context.Context, qg *QueueGroup) (queueGroupLogicalState, error) {
	out := queueGroupLogicalState{
		Digests: make(map[partition.PartitionID][2]uint64),
	}
	if qg == nil {
		return out, nil
	}
	for _, p := range qg.sortedPartitionsSnapshot() {
		if p.Retired.Load() || p.qv2 == nil {
			continue
		}
		snap, err := qg.SnapshotLogicalState(ctx, p.PartID, queueengine.LogicalSnapshotOpts{})
		if err != nil {
			return queueGroupLogicalState{}, err
		}
		out.Digests[p.PartID] = snap.Digest()
		out.Runs = append(out.Runs, snap.Runs...)
		for _, r := range snap.Runs {
			if r.HasSingleton {
				out.Singletons = append(out.Singletons, r)
			}
		}
	}
	sortRuns := func(rs []queueengine.LogicalRunSnapshot) {
		slices.SortFunc(rs, func(a, b queueengine.LogicalRunSnapshot) int {
			for i := range a.GroupID {
				if a.GroupID[i] != b.GroupID[i] {
					if a.GroupID[i] < b.GroupID[i] {
						return -1
					}
					return 1
				}
			}
			return 0
		})
	}
	sortRuns(out.Runs)
	sortRuns(out.Singletons)
	return out, nil
}

func queueGroupLogicalEqual(a, b queueGroupLogicalState) bool {
	return reflect.DeepEqual(a.Digests, b.Digests) && reflect.DeepEqual(a.Runs, b.Runs)
}

func queueTestPtr(scopeID, bucketID, keyHash uint64) stqueue.PointerKey {
	var l1, l4 [16]byte
	binary.LittleEndian.PutUint64(l1[:8], scopeID)
	binary.LittleEndian.PutUint64(l4[:8], bucketID)
	binary.LittleEndian.PutUint64(l4[8:], keyHash)
	return stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: l1,
			L4: l4,
		},
		BucketVer: 1,
		BucketID:  bucketID,
		KeyHash:   keyHash,
	}
}

func queueTestGroupID(id uint64) [16]byte {
	var g [16]byte
	binary.LittleEndian.PutUint64(g[:8], id)
	return g
}

func queueWaitUntil(tb testing.TB, timeout time.Duration, tick func(), cond func() bool, desc string) {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		if tick != nil {
			tick()
		}
		time.Sleep(2 * time.Millisecond)
	}
	if cond() {
		return
	}
	tb.Fatalf("timed out after %v waiting for: %s", timeout, desc)
}

type queueTestLocalSyncHook struct {
	onMutation     func(ctx context.Context, rec wal.Record, waitLocal func() error) error
	localSyncCalls atomic.Int32
}

func (h *queueTestLocalSyncHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return h.OnMutationWithLocalSync(ctx, rec, func() error { return nil })
}

func (h *queueTestLocalSyncHook) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	h.localSyncCalls.Add(1)
	if h.onMutation != nil {
		return h.onMutation(ctx, rec, waitLocal)
	}
	if waitLocal != nil {
		return waitLocal()
	}
	return nil
}

// queueTestEnqueueRecord constructs a valid wal.RecPartitionBatch record for
// testQueueDefaultPartID / testQueueDefaultEpoch carrying one OpEnqueue WALOp.
func queueTestEnqueueRecord(
	shardID uint32,
	term, lsn, prevHash uint64,
	ptr stqueue.PointerKey,
	itemID string,
	groupID [16]byte,
	atMS, nowMS int64,
	payload []byte,
) wal.Record {
	op := queueengine.WALOp{
		Kind:       queueengine.OpEnqueue,
		NowMS:      nowMS,
		Pointer:    ptr,
		ItemID:     []byte(itemID),
		ItemKey:    stqueue.HashItemID([]byte(itemID)),
		GroupID:    groupID,
		AtMS:       atMS,
		EnqueueSeq: lsn,
		Payload:    payload,
	}
	opsBytes, err := queueengine.EncodeBatchOps([]queueengine.WALOp{op})
	if err != nil {
		panic(fmt.Sprintf("queueTestEnqueueRecord: encode ops: %v", err))
	}
	envBytes, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    testQueueDefaultPartID,
		OwnershipEpoch: testQueueDefaultEpoch,
		FirstSeq:       partition.PartitionSeq(lsn),
		BatchCount:     1,
		Payload:        opsBytes,
	})
	if err != nil {
		panic(fmt.Sprintf("queueTestEnqueueRecord: encode envelope: %v", err))
	}
	rec := wal.Record{
		Type:    wal.RecPartitionBatch,
		ShardID: shardID,
		Term:    term,
		LSN:     lsn,
		Payload: envBytes,
	}
	rec.PrefixHash = wal.NextPrefixHash(prevHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
	return rec
}
