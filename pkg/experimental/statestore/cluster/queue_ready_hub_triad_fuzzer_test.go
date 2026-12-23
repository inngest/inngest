package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// -----------------------------------------------------------------------------
// Deliverable 1: Focused Regression Tests for reconcileHubAfterClaim Pause Check
// and ReadyHub No-Spin / No-Strand Transitions
// -----------------------------------------------------------------------------

type triadSingleHarness struct {
	t         *testing.T
	clk       *sim.SimClock
	groupID   uint32
	nodeID    string
	walFS     *sim.SimFS
	metaFS    *sim.SimFS
	pebbleFS  *vfs.MemFS
	coldFSMu  sync.Mutex
	coldFSMap map[partition.PartitionID]*sim.SimFS
	seed      uint64

	wal      *wal.WAL
	wc       *wal.NodeWALCoordinator
	pool     *pebblepool.Pool
	readPool *coldlog.ReadBufferPool
	budget   *queueengine.ElasticArenaBudget
	group    *QueueGroup
	partIDs  []partition.PartitionID
	hubOpts  *queueengine.ReadyHubOptions
}

func newTriadSingleHarness(
	t *testing.T,
	seed uint64,
	clk *sim.SimClock,
	hubOpts *queueengine.ReadyHubOptions,
	partIDs ...partition.PartitionID,
) *triadSingleHarness {
	t.Helper()
	if clk == nil {
		clk = sim.NewSimClock(time.Unix(1766200000, 0))
	}
	if len(partIDs) == 0 {
		partIDs = []partition.PartitionID{1, 2, 3}
	}
	if hubOpts == nil {
		hubOpts = &queueengine.ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               6,
			MaxEntriesPerScope:       2,
			MaxEntriesPerL1:          4,
			OverflowProbeInterval:    2,
			RotationDispatchInterval: 2,
		}
	}
	h := &triadSingleHarness{
		t:         t,
		clk:       clk,
		groupID:   1,
		nodeID:    fmt.Sprintf("triad-n-%d", seed),
		walFS:     sim.NewSimFS(sim.NewRand(seed + 1)),
		metaFS:    sim.NewSimFS(sim.NewRand(seed + 2)),
		pebbleFS:  vfs.NewCrashableMem(),
		coldFSMap: make(map[partition.PartitionID]*sim.SimFS),
		seed:      seed,
		partIDs:   partIDs,
		hubOpts:   hubOpts,
	}
	h.open(true)
	t.Cleanup(h.close)
	return h
}

func (h *triadSingleHarness) coldFSFor(partID partition.PartitionID) (sys.FileStore, error) {
	h.coldFSMu.Lock()
	defer h.coldFSMu.Unlock()
	if fs, ok := h.coldFSMap[partID]; ok {
		return fs, nil
	}
	fs := sim.NewSimFS(sim.NewRand(h.seed + 100 + uint64(partID)*17))
	h.coldFSMap[partID] = fs
	return fs, nil
}

func (h *triadSingleHarness) open(initParts bool) {
	h.t.Helper()
	ctx := context.Background()
	w, err := wal.Open(h.walFS, wal.WithClock(h.clk), wal.WithPerShardLSN(true))
	require.NoError(h.t, err)
	wc := wal.NewNodeWALCoordinator(w, h.clk)

	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           fmt.Sprintf("qpool-%s", h.nodeID),
		FS:            h.pebbleFS,
		Class:         pebblepool.ClassQueue,
		NumDBs:        1,
		MemTableBytes: 1 << 20,
		Clock:         h.clk,
	})
	require.NoError(h.t, err)

	readPool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   4 << 20,
		MaxTenantBytes: 2 << 20,
	})
	require.NoError(h.t, err)
	budget := queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{TotalBytes: 4 << 20})

	hubOptsCopy := *h.hubOpts
	hubOptsCopy.Clock = h.clk

	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:                    h.groupID,
		NodeID:                     h.nodeID,
		Clock:                      h.clk,
		WALCoord:                   wc,
		WAL:                        w,
		PebbleDB:                   pool.DBForGroup(h.groupID),
		PebbleFS:                   h.pebbleFS,
		SnapshotDir:                fmt.Sprintf("shard-%d/queue", h.groupID),
		MetaFS:                     h.metaFS,
		ColdLogFSFactory:           h.coldFSFor,
		ColdLogSegmentSize:         32 << 10,
		ColdLogDisableAdvise:       true,
		DirectColdLeadMS:           5_000,
		HotHeadMaxItems:            4,
		InitialRole:                queueengine.RolePrimary,
		CommitTracking:             false,
		DeferEngineApply:           false,
		ArenaBudget:                budget,
		ReadBufferPool:             readPool,
		ReadyHubOpts:               &hubOptsCopy,
		ColdStoreMaxSegmentsPerSST: 4,
		ColdStoreMaxSSTDueSpanMS:   5_000,
	})
	require.NoError(h.t, err)

	h.wal = w
	h.wc = wc
	h.pool = pool
	h.readPool = readPool
	h.budget = budget
	h.group = qg

	for _, pid := range h.partIDs {
		if initParts {
			require.NoError(h.t, qg.InitPartition(ctx, pid, 1))
		}
		qg.MarkCPActivated(pid, 1)
	}
	require.NoError(h.t, qg.SyncReadyHub(ctx))
}

func (h *triadSingleHarness) close() {
	if h.group != nil {
		_ = h.group.Close()
		h.group = nil
	}
	if h.pool != nil {
		_ = h.pool.Close()
		h.pool = nil
	}
	if h.wc != nil {
		_ = h.wc.Close()
		h.wc = nil
	}
	if h.wal != nil {
		_ = h.wal.Close()
		h.wal = nil
	}
	if h.readPool != nil {
		h.readPool.Close()
		h.readPool = nil
	}
	if h.budget != nil {
		h.budget.Close()
		h.budget = nil
	}
}

// crashAndReopen simulates an abrupt crash dropping unsynced Pebble state
// (via CrashClone) without calling Checkpoint or FlushIndex, then reopens the
// QueueGroup with a fresh empty bounded ReadyHub.
func (h *triadSingleHarness) crashAndReopen() {
	h.t.Helper()
	crashedPebble := h.pebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	h.close()
	h.pebbleFS = crashedPebble
	h.open(false)
}

func triadScope16(tag uint32, id uint64) [16]byte {
	var b [16]byte
	binary.BigEndian.PutUint32(b[0:4], tag)
	binary.BigEndian.PutUint64(b[8:16], id)
	return b
}

func triadMakePtr(l1, l2, l3, l4, key uint64) stqueue.PointerKey {
	return stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: triadScope16(0x1111, l1),
			L2: triadScope16(0x2222, l2),
			L3: triadScope16(0x3333, l3),
			L4: triadScope16(0x4444, l4),
		},
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   key,
	}
}

func triadMakePayload(seed uint64, seq uint64, size int) []byte {
	if size < 16 {
		size = 16
	}
	buf := make([]byte, size)
	binary.LittleEndian.PutUint64(buf[0:8], seed)
	binary.LittleEndian.PutUint64(buf[8:16], seq)
	for i := 16; i < len(buf); i++ {
		buf[i] = byte((seed*31 + seq*17 + uint64(i)*13) % 251)
	}
	return buf
}

// TestQueueGroupReconcileHubAfterClaimPausedNoReannounceAndUnpauseNoStrand is
// the focused regression test for the FOLLOWUP.md reconcileHubAfterClaim pause
// check across every branch:
//  1. Provisional claim with RemainingCount == 0 while paused concurrently
//     (must NOT re-insert AwaitingConfirm deferred entry into ReadyHub).
//  2. Claim with RemainingCount > 0 && NextAtMS > cutoffMS while paused
//     concurrently (both snapVer > 0 and snapVer == 0 must NOT re-insert/keep).
//  3. Claim with RemainingCount > 0 && NextAtMS <= cutoffMS while paused
//     concurrently (must evict paused entry and NOT spuriously wake workers).
//  4. ItemFlagFinalize pointer bypasses scope pause so finalizers are never
//     suppressed or stranded when their scope is paused.
func TestQueueGroupReconcileHubAfterClaimPausedNoReannounceAndUnpauseNoStrand(t *testing.T) {
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)

	t.Run("ProvisionalRemainingZero_NoReinsertAndNoSpin", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1766200000, 0))
		h := newTriadSingleHarness(t, 9101, clk, &queueengine.ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         16,
			MaxEntriesPerScope: 8,
		}, partID)
		g := h.group
		ptr := triadMakePtr(1, 1, 1, 1, 1)

		enq, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("pause-prov-1"),
			GroupID: triadScope16(0x9101, 1),
			AtMS:    clk.NowMS(),
			Payload: triadMakePayload(9101, 1, 1280),
		})
		require.NoError(t, err)
		require.Equal(t, 1, g.ReadyHub().Len())

		// Pause L4 strictly between ClaimBatch succeeding and reconcileHubAfterClaim.
		resp, err := g.ClaimWorkVerified(ctx, partID, epoch, stqueue.ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  2_000,
			ClientID:    "w-prov",
		}, func() error {
			return g.PauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
				Level:   stqueue.ScopeLevelL4,
				ScopeID: ptr.Scope.L4,
				Version: 1,
			})
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, enq.ItemKey, resp.Items[0].ItemIDHash)

		// reconcileHubAfterClaim MUST NOT re-insert paused ptr as AwaitingConfirm.
		require.Equal(t, 0, g.ReadyHub().Len(), "paused pointer must not be re-inserted into ReadyHub")
		require.False(t, g.ReadyHub().HasDeferrals(), "paused pointer must not create a deferred ReadyHub entry")
		require.NoError(t, g.ReadyHub().VerifyInvariants())

		// Advance past provisional TTL and scavenge so the item returns to queued state
		// while still paused; consecutive ClaimWork calls must NOT spin.
		clk.Advance(3 * time.Second)
		_, err = g.Scavenge(ctx, partID, epoch, stqueue.ScavengeReq{MaxItems: 16})
		require.NoError(t, err)
		require.Equal(t, 0, g.ReadyHub().Len())

		selBefore := g.ReadyHub().SelectSeq()
		for range 5 {
			empty, cerr := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
				MaxItems: 1,
				ClientID: "w-spin-check",
			})
			require.NoError(t, cerr)
			require.Empty(t, empty.Items)
		}
		require.Equal(t, selBefore, g.ReadyHub().SelectSeq(), "ClaimWork must not spin on paused pointer")

		// UnpauseScope must promptly re-announce and deliver the item (zero strand!).
		require.NoError(t, g.UnpauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: ptr.Scope.L4,
			Version: 2,
		}))
		require.Equal(t, 1, g.ReadyHub().Len())
		got, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
			MaxItems:    1,
			Provisional: false,
			LeaseTTLMS:  10_000,
			ClientID:    "w-unpaused",
		})
		require.NoError(t, err)
		require.Len(t, got.Items, 1)
		require.Equal(t, enq.ItemKey, got.Items[0].ItemIDHash)
		_, err = g.AckLeaseWire(ctx, partID, epoch, got.Items[0].ItemIDHash, got.Items[0].LeaseToken, "w-unpaused", 0)
		require.NoError(t, err)
		require.Equal(t, 0, g.ReadyHub().Len())
	})

	t.Run("RemainingFuture_SnapVerZeroAndNonZero_NoReinsertAndNoStrand", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1766200000, 0))
		h := newTriadSingleHarness(t, 9102, clk, &queueengine.ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         16,
			MaxEntriesPerScope: 8,
		}, partID)
		g := h.group
		ptr := triadMakePtr(2, 2, 2, 2, 1)
		t0 := clk.NowMS()

		_, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("pause-fut-1"),
			GroupID: triadScope16(0x9102, 1),
			AtMS:    t0,
			Payload: triadMakePayload(9102, 1, 1024),
		})
		require.NoError(t, err)
		enq2, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("pause-fut-2"),
			GroupID: triadScope16(0x9102, 2),
			AtMS:    t0 + 3_000,
			Payload: triadMakePayload(9102, 2, 1024),
		})
		require.NoError(t, err)

		// Pause L2 right before reconcileHubAfterClaim (snapVer > 0 path).
		resp, err := g.ClaimWorkVerified(ctx, partID, epoch, stqueue.ClaimWorkReq{
			MaxItems:    1,
			Provisional: false,
			LeaseTTLMS:  10_000,
			ClientID:    "w-fut",
		}, func() error {
			return g.PauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
				Level:   stqueue.ScopeLevelL2,
				ScopeID: ptr.Scope.L2,
				Version: 1,
			})
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, 0, g.ReadyHub().Len())

		// Also exercise snapVer == 0 (directPick) path directly while paused:
		// must NOT call OnReadyEvent and re-insert the paused future pointer.
		g.reconcileHubAfterClaim(g.partition(partID), ptr, stqueue.DefaultScopePriority, 0, stqueue.ClaimWorkReq{
			MaxItems: 1,
		}, queueengine.ClaimBatchResp{
			RemainingCount: 1,
			NextAtMS:       t0 + 3_000,
		}, t0)
		require.Equal(t, 0, g.ReadyHub().Len(), "directPick reconcileHubAfterClaim must not re-insert paused future pointer")

		// Advance past future item's due time: must stay out of ReadyHub and not spin.
		clk.Advance(5 * time.Second)
		selBefore := g.ReadyHub().SelectSeq()
		for range 5 {
			empty, cerr := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, ClientID: "w-spin"})
			require.NoError(t, cerr)
			require.Empty(t, empty.Items)
		}
		require.Equal(t, selBefore, g.ReadyHub().SelectSeq())

		// Unpause L2 -> remaining future item (now due) is delivered promptly.
		require.NoError(t, g.UnpauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL2,
			ScopeID: ptr.Scope.L2,
			Version: 2,
		}))
		got2, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-fut2"})
		require.NoError(t, err)
		require.Len(t, got2.Items, 1)
		require.Equal(t, enq2.ItemKey, got2.Items[0].ItemIDHash)
	})

	t.Run("RemainingDue_EvictsPreEvictionAndDoesNotSpuriouslyWake", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1766200000, 0))
		h := newTriadSingleHarness(t, 9103, clk, &queueengine.ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         16,
			MaxEntriesPerScope: 8,
		}, partID)
		g := h.group
		ptr := triadMakePtr(3, 3, 3, 3, 1)
		t0 := clk.NowMS()

		var keys []stqueue.ItemKey
		for i := range 3 {
			e, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "pause-due-%d", i),
				GroupID: triadScope16(0x9103, uint64(i+1)),
				AtMS:    t0 + int64(i),
				Payload: triadMakePayload(9103, uint64(i), 1024),
			})
			require.NoError(t, err)
			keys = append(keys, e.ItemKey)
		}

		// Pause directly in qv2 BEFORE evictPausedPointersFromHub so the entry is
		// still resident in ReadyHub at snapVer when reconcileHubAfterClaim runs:
		// reconcileHubAfterClaim must evict it via EvictIfVersion and must NOT
		// pass force=true to WakeOneIfDue.
		_, _, _, snapVer, ok := g.ReadyHub().SelectNext(t0, 0)
		require.True(t, ok)
		require.Greater(t, snapVer, uint64(0))
		require.NoError(t, g.partition(partID).qv2.PauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL3,
			ScopeID: ptr.Scope.L3,
			Version: 1,
		}))
		g.reconcileHubAfterClaim(g.partition(partID), ptr, stqueue.DefaultScopePriority, snapVer, stqueue.ClaimWorkReq{
			MaxItems: 1,
		}, queueengine.ClaimBatchResp{
			RemainingCount: 2,
			NextAtMS:       t0 + 1,
		}, t0)
		require.Equal(t, 0, g.ReadyHub().Len(), "reconcileHubAfterClaim must evict paused pointer still in ReadyHub")

		// Unpause L3 -> advance past t0+2ms so all 3 due items drain cleanly via ClaimWork.
		clk.Advance(10 * time.Millisecond)
		require.NoError(t, g.UnpauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL3,
			ScopeID: ptr.Scope.L3,
			Version: 2,
		}))
		claimed := make(map[stqueue.ItemKey]bool)
		for len(claimed) < len(keys) {
			resp, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-due"})
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			claimed[resp.Items[0].ItemIDHash] = true
			_, err = g.AckLeaseWire(ctx, partID, epoch, resp.Items[0].ItemIDHash, resp.Items[0].LeaseToken, "w-due", 0)
			require.NoError(t, err)
		}
		for _, k := range keys {
			require.True(t, claimed[k])
		}
		require.Equal(t, 0, g.ReadyHub().Len())
	})

	t.Run("DirectPickSnapVerZero_DoesNotEvictReAdmittedUnpausedPointer", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1766200000, 0))
		h := newTriadSingleHarness(t, 9109, clk, &queueengine.ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         16,
			MaxEntriesPerScope: 8,
		}, partID)
		g := h.group
		ptr := triadMakePtr(9, 9, 9, 9, 1)
		t0 := clk.NowMS()

		_, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("pause-direct-1"),
			GroupID: triadScope16(0x9109, 1),
			AtMS:    t0,
			Payload: triadMakePayload(9109, 1, 1024),
		})
		require.NoError(t, err)
		require.NoError(t, g.PauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: ptr.Scope.L4,
			Version: 1,
		}))
		require.Equal(t, 0, g.ReadyHub().Len())

		// While paused and absent from ReadyHub, snapVer == 0 must not re-announce
		// or spuriously wake workers.
		g.reconcileHubAfterClaim(g.partition(partID), ptr, stqueue.DefaultScopePriority, 0, stqueue.ClaimWorkReq{
			MaxItems: 1,
		}, queueengine.ClaimBatchResp{
			RemainingCount: 1,
			NextAtMS:       t0,
		}, t0)
		require.Equal(t, 0, g.ReadyHub().Len())

		// Simulate the TOCTOU where UnpauseScope concurrently re-admits ptr into
		// ReadyHub right after isPointerPausedPinned observed paused=true:
		// snapVer == 0 must NOT unconditionally evict the re-admitted entry via OnPointerEmpty.
		g.ReadyHub().OnReadyEvent(stqueue.ReadyEvent{
			Kind:     stqueue.ReadyEventReady,
			Pointer:  ptr,
			MinAtMS:  t0,
			Count:    1,
			Priority: stqueue.DefaultScopePriority,
		})
		require.Equal(t, 1, g.ReadyHub().Len())
		g.reconcileHubAfterClaim(g.partition(partID), ptr, stqueue.DefaultScopePriority, 0, stqueue.ClaimWorkReq{
			MaxItems: 1,
		}, queueengine.ClaimBatchResp{
			RemainingCount: 1,
			NextAtMS:       t0,
		}, t0)
		require.Equal(t, 1, g.ReadyHub().Len(), "directPick (snapVer==0) must not unconditionally evict a concurrently re-admitted pointer")
	})

	t.Run("FinalizePointerBypassesScopePause", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1766200000, 0))
		h := newTriadSingleHarness(t, 9104, clk, &queueengine.ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         16,
			MaxEntriesPerScope: 8,
		}, partID)
		g := h.group
		ptr := triadMakePtr(4, 4, 4, 4, 1)
		grp := triadScope16(0x9104, 1)

		// Enqueue 2 FinalizeOnEmpty items so draining triggers a finalize item.
		_, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer:         ptr,
			ItemID:          []byte("fin-norm-1"),
			GroupID:         grp,
			AtMS:            clk.NowMS(),
			FinalizeOnEmpty: true,
			Payload:         triadMakePayload(9104, 1, 1024),
		})
		require.NoError(t, err)

		// Pause L4 AFTER claiming & acking (which spawns the ItemFlagFinalize item).
		c1, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-fin"})
		require.NoError(t, err)
		require.Len(t, c1.Items, 1)
		require.NoError(t, g.PauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: ptr.Scope.L4,
			Version: 1,
		}))
		_, err = g.AckLeaseWire(ctx, partID, epoch, c1.Items[0].ItemIDHash, c1.Items[0].LeaseToken, "w-fin", 0)
		require.NoError(t, err)

		// Even though L4 is paused, the finalize item MUST be ready and claimable.
		cFin, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, Provisional: true, LeaseTTLMS: 10_000, ClientID: "w-fin"})
		require.NoError(t, err)
		require.Len(t, cFin.Items, 1)
		require.True(t, cFin.Items[0].Flags&stqueue.ItemFlagFinalize != 0, "finalize item must bypass L4 pause")
		_, _, err = g.ConfirmLeaseWire(ctx, partID, epoch, cFin.Items[0].ItemIDHash, cFin.Items[0].LeaseToken, 10_000, "w-fin")
		require.NoError(t, err)
		_, err = g.AckLeaseWire(ctx, partID, epoch, cFin.Items[0].ItemIDHash, cFin.Items[0].LeaseToken, "w-fin", 0)
		require.NoError(t, err)
		require.Equal(t, 0, g.ReadyHub().Len())
	})
}

// TestQueueGroupProbeReadyIntoHubFIFOProvisionalNoSpin verifies that a
// FIFO/Sequential pointer head-locked by a provisional lease does not spin
// through probeReadyIntoHub on subsequent ClaimWork calls, and promptly
// delivers the next item once the head lease completes or is scavenged.
func TestQueueGroupProbeReadyIntoHubFIFOProvisionalNoSpin(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	h := newTriadSingleHarness(t, 9105, clk, &queueengine.ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         16,
		MaxEntriesPerScope: 8,
	}, partID)
	g := h.group
	ptr := triadMakePtr(5, 5, 5, 5, 1)
	t0 := clk.NowMS()

	e1, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("fifo-1"),
		GroupID:    triadScope16(0x9105, 1),
		AtMS:       t0,
		Sequential: true,
		Payload:    triadMakePayload(9105, 1, 1024),
	})
	require.NoError(t, err)
	e2, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("fifo-2"),
		GroupID:    triadScope16(0x9105, 2),
		AtMS:       t0,
		Sequential: true,
		Payload:    triadMakePayload(9105, 2, 1024),
	})
	require.NoError(t, err)

	// Provisionally claim head item 1 (now FIFO-head-locked with ProvisionalCount=1, InProgCount=0).
	// A-P1-1: pointerRemainingAndNextAt reports RemainingCount=0 for head-locked FIFO pointers
	// so reconcileHubAfterClaim immediately transitions ptr into AwaitingConfirm deferral.
	c1, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
		MaxItems:    2,
		Provisional: true,
		LeaseTTLMS:  3_000,
		ClientID:    "w-fifo",
	})
	require.NoError(t, err)
	require.Len(t, c1.Items, 1)
	require.Equal(t, e1.ItemKey, c1.Items[0].ItemIDHash)
	require.Equal(t, int64(0), c1.RemainingCount)
	require.Equal(t, 1, g.ReadyHub().Len())
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptr), "provisional claim on >=2-item FIFO must set AwaitingConfirm=true")

	// Concurrent empty ClaimWork does 0 SelectNext picks (zero spin!) and preserves
	// the AwaitingConfirm deferral instead of evicting ptr.
	sel0 := g.ReadyHub().SelectSeq()
	empty1, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, ClientID: "w-fifo-2"})
	require.NoError(t, err)
	require.Empty(t, empty1.Items)
	require.Equal(t, sel0, g.ReadyHub().SelectSeq(), "awaiting-confirm FIFO pointer must not be selected or spun")
	require.Equal(t, 1, g.ReadyHub().Len())
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptr))

	// Subsequent ClaimWork calls must also do 0 SelectNext picks (zero spin!).
	sel1 := g.ReadyHub().SelectSeq()
	for range 5 {
		emptyN, cerr := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, ClientID: "w-fifo-3"})
		require.NoError(t, cerr)
		require.Empty(t, emptyN.Items)
	}
	require.Equal(t, sel1, g.ReadyHub().SelectSeq(), "subsequent ClaimWork calls must not spin on provisional-head-locked FIFO pointer")

	// Verify ReadyPointers() and ProbeReadyPointers() both report the
	// provisionally head-locked FIFO pointer as AwaitingConfirm (Count=0) with
	// accurate ProvisionalLeaseUntilMS (P2 #5).
	readyEvs := g.partition(partID).qv2.ReadyPointers()
	require.Len(t, readyEvs, 1)
	require.Equal(t, ptr, readyEvs[0].Pointer)
	require.True(t, readyEvs[0].AwaitingConfirm)
	require.Equal(t, int64(0), readyEvs[0].Count)
	require.Equal(t, int64(1), readyEvs[0].ProvisionalCount)
	require.Equal(t, t0+3_000, readyEvs[0].ProvisionalLeaseUntilMS)

	probeEvs, _, _ := g.partition(partID).qv2.ProbeReadyPointers(0, 256, 256)
	require.Len(t, probeEvs, 1)
	require.Equal(t, readyEvs[0], probeEvs[0])

	// Verify probeReadyIntoHub guards seqBlocked nextWakeMS by ScopeFilter (P2 #4).
	unrelatedProbe := g.probeReadyIntoHub(ctx, g.partition(partID), t0, 0, t0, stqueue.ScopeFilter{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: triadScope16(0x1111, 99),
	}, nil)
	require.Equal(t, int64(0), unrelatedProbe.nextWakeMS, "unrelated ScopeFilter must not inherit seqBlocked provisional expiry")
	matchingProbe := g.probeReadyIntoHub(ctx, g.partition(partID), t0, 0, t0, stqueue.ScopeFilter{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: ptr.Scope.L1,
	}, nil)
	require.Equal(t, t0+3_000, matchingProbe.nextWakeMS, "matching ScopeFilter must observe seqBlocked provisional expiry")

	// Confirm item 1 -> head-locked confirmed FIFO emits notifyEmpty (evicting
	// AwaitingConfirm from ReadyHub); Ack item 1 -> item 2 is immediately delivered.
	_, _, err = g.ConfirmLeaseWire(ctx, partID, epoch, c1.Items[0].ItemIDHash, c1.Items[0].LeaseToken, 10_000, "w-fifo")
	require.NoError(t, err)
	require.Equal(t, 0, g.ReadyHub().Len(), "confirmed head-locked FIFO must be evicted from ReadyHub")
	require.False(t, g.ReadyHub().IsAwaitingConfirm(ptr))
	_, err = g.AckLeaseWire(ctx, partID, epoch, c1.Items[0].ItemIDHash, c1.Items[0].LeaseToken, "w-fifo", 0)
	require.NoError(t, err)

	c2, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-fifo"})
	require.NoError(t, err)
	require.Len(t, c2.Items, 1)
	require.Equal(t, e2.ItemKey, c2.Items[0].ItemIDHash)
}

// TestQueueGroupFIFOProvisionalAwaitingConfirmAndScavengeWake is the A-P1-1
// regression test verifying:
//  1. Provisional claim on a FIFO pointer with >=2 items sets AwaitingConfirm=true
//     and concurrent ClaimWork does not evict or spin.
//  2. Enqueue onto a provisionally head-locked FIFO pointer does not clobber
//     AwaitingConfirm=true.
//  3. Provisional Scavenge expiry dispatches a ready notification that wakes and
//     delivers the pointer cleanly.
//  4. Enqueue onto a confirmed head-locked FIFO pointer does not re-insert it into
//     ReadyHub until the head lease completes.
func TestQueueGroupFIFOProvisionalAwaitingConfirmAndScavengeWake(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	h := newTriadSingleHarness(t, 9111, clk, &queueengine.ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         16,
		MaxEntriesPerScope: 8,
	}, partID)
	g := h.group
	ptr := triadMakePtr(11, 11, 11, 11, 1)
	t0 := clk.NowMS()

	e1, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("fifo-scav-1"),
		GroupID:    triadScope16(0x9111, 1),
		AtMS:       t0,
		Sequential: true,
		Payload:    triadMakePayload(9111, 1, 512),
	})
	require.NoError(t, err)
	e2, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("fifo-scav-2"),
		GroupID:    triadScope16(0x9111, 2),
		AtMS:       t0 + 1,
		Sequential: true,
		Payload:    triadMakePayload(9111, 2, 512),
	})
	require.NoError(t, err)

	// 1. Provisional claim on head item 1 sets AwaitingConfirm=true.
	c1, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
		MaxItems:    2,
		Provisional: true,
		LeaseTTLMS:  3_000,
		ClientID:    "w-prov-1",
	})
	require.NoError(t, err)
	require.Len(t, c1.Items, 1)
	require.Equal(t, e1.ItemKey, c1.Items[0].ItemIDHash)
	require.Equal(t, int64(0), c1.RemainingCount)
	require.Equal(t, 1, g.ReadyHub().Len())
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptr))

	// Concurrent ClaimWork must not evict ptr or spin.
	sel0 := g.ReadyHub().SelectSeq()
	empty, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, ClientID: "w-prov-2"})
	require.NoError(t, err)
	require.Empty(t, empty.Items)
	require.Equal(t, sel0, g.ReadyHub().SelectSeq())
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptr))

	// 2. Enqueue onto provisionally head-locked FIFO must NOT clobber AwaitingConfirm=true.
	e3, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("fifo-scav-3"),
		GroupID:    triadScope16(0x9111, 3),
		AtMS:       t0 + 2,
		Sequential: true,
		Payload:    triadMakePayload(9111, 3, 512),
	})
	require.NoError(t, err)
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptr), "Enqueue onto provisionally head-locked FIFO must preserve AwaitingConfirm")
	emptyAfterEnq, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, ClientID: "w-prov-3"})
	require.NoError(t, err)
	require.Empty(t, emptyAfterEnq.Items)
	require.Equal(t, sel0, g.ReadyHub().SelectSeq())

	// 3. Advance past provisional TTL and run Scavenge: provisional expiry must
	// dispatch notifyReady so ReadyHub clears AwaitingConfirm and delivers item 1.
	clk.Advance(4 * time.Second)
	sresp, err := g.Scavenge(ctx, partID, epoch, stqueue.ScavengeReq{MaxItems: 16})
	require.NoError(t, err)
	require.Equal(t, 1, sresp.ProvisionalRequeued)
	require.False(t, g.ReadyHub().IsAwaitingConfirm(ptr), "provisional Scavenge must clear AwaitingConfirm via notifyReady")
	require.Equal(t, 1, g.ReadyHub().Len())

	// ClaimWork now delivers item 1 (confirmed) and evicts ptr from ReadyHub.
	c1Confirmed, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
		MaxItems:   1,
		LeaseTTLMS: 10_000,
		ClientID:   "w-conf-1",
	})
	require.NoError(t, err)
	require.Len(t, c1Confirmed.Items, 1)
	require.Equal(t, e1.ItemKey, c1Confirmed.Items[0].ItemIDHash)
	require.Equal(t, 0, g.ReadyHub().Len(), "confirmed head-locked FIFO must not be resident in ReadyHub")

	// 4. Enqueue onto confirmed head-locked FIFO must NOT re-insert ptr into ReadyHub.
	_, err = g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("fifo-scav-4"),
		GroupID:    triadScope16(0x9111, 4),
		AtMS:       t0 + 3,
		Sequential: true,
		Payload:    triadMakePayload(9111, 4, 512),
	})
	require.NoError(t, err)
	require.Equal(t, 0, g.ReadyHub().Len(), "Enqueue onto confirmed head-locked FIFO must not re-insert into ReadyHub")
	selConf := g.ReadyHub().SelectSeq()
	emptyConf, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, ClientID: "w-conf-2"})
	require.NoError(t, err)
	require.Empty(t, emptyConf.Items)
	require.Equal(t, selConf, g.ReadyHub().SelectSeq())

	// Ack item 1 -> item 2 is immediately delivered; Ack item 2 -> item 3 is delivered.
	_, err = g.AckLeaseWire(ctx, partID, epoch, c1Confirmed.Items[0].ItemIDHash, c1Confirmed.Items[0].LeaseToken, "w-conf-1", 0)
	require.NoError(t, err)
	c2, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-conf-1"})
	require.NoError(t, err)
	require.Len(t, c2.Items, 1)
	require.Equal(t, e2.ItemKey, c2.Items[0].ItemIDHash)
	_, err = g.AckLeaseWire(ctx, partID, epoch, c2.Items[0].ItemIDHash, c2.Items[0].LeaseToken, "w-conf-1", 0)
	require.NoError(t, err)
	c3, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-conf-1"})
	require.NoError(t, err)
	require.Len(t, c3.Items, 1)
	require.Equal(t, e3.ItemKey, c3.Items[0].ItemIDHash)
}

// TestQueueGroupColdFIFOHeadLockedSkippedByPromoteAndRotate is the A-P1-2
// regression test verifying that PromoteDueColdPointers and
// RotateProbeOverflowIntoHub skip head-locked cold FIFO pointers (both
// provisional and confirmed), never clobbering AwaitingConfirm=true, never
// waking workers to spin, and never evicting claimable sibling pointers.
func TestQueueGroupColdFIFOHeadLockedSkippedByPromoteAndRotate(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	h := newTriadSingleHarness(t, 9112, clk, &queueengine.ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         2,
		MaxEntriesPerScope: 2,
	}, partID)
	g := h.group
	ptrFIFO := triadMakePtr(12, 12, 12, 12, 1)
	ptrSib := triadMakePtr(13, 13, 13, 13, 2)
	t0 := clk.NowMS()
	dueAt := t0 + 20_000 // > DirectColdLeadMS (5_000) so all items land direct-cold

	e1, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptrFIFO,
		ItemID:     []byte("cold-fifo-1"),
		GroupID:    triadScope16(0x9112, 1),
		AtMS:       dueAt,
		Sequential: true,
		Payload:    triadMakePayload(9112, 1, 512),
	})
	require.NoError(t, err)
	require.True(t, e1.DirectCold)
	e2, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer:    ptrFIFO,
		ItemID:     []byte("cold-fifo-2"),
		GroupID:    triadScope16(0x9112, 2),
		AtMS:       dueAt + 10,
		Sequential: true,
		Payload:    triadMakePayload(9112, 2, 512),
	})
	require.NoError(t, err)
	require.True(t, e2.DirectCold)
	eSib, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: ptrSib,
		ItemID:  []byte("cold-sib-1"),
		GroupID: triadScope16(0x9112, 3),
		AtMS:    dueAt + 20,
		Payload: triadMakePayload(9112, 3, 512),
	})
	require.NoError(t, err)
	require.True(t, eSib.DirectCold)

	// Flush cold items to SST and checkpoint so cold eligibility rows (0x7A) are live.
	_, err = g.Checkpoint(ctx)
	require.NoError(t, err)

	// Advance clock past dueAt and promote due cold pointers.
	clk.Advance(25 * time.Second)
	nowMS := clk.NowMS()
	promoted, err := g.PromoteDueColdPointers(ctx, nowMS)
	require.NoError(t, err)
	require.Equal(t, 2, promoted)

	// Provisionally claim head item of cold FIFO pointer (dueAt < dueAt+20 so ptrFIFO is picked first).
	c1, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
		MaxItems:    2,
		Provisional: true,
		LeaseTTLMS:  5_000,
		ClientID:    "w-cold-fifo",
	})
	require.NoError(t, err)
	require.Equal(t, ptrFIFO, c1.Pointer)
	require.Len(t, c1.Items, 1)
	require.Equal(t, e1.ItemKey, c1.Items[0].ItemIDHash)
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptrFIFO))

	// Case 1: PromoteDueColdPointers & ProbeOverflowIntoHub MUST skip
	// provisionally head-locked ptrFIFO and MUST NOT clobber AwaitingConfirm=true.
	g.partition(partID).resetQueueIDPointerCache()
	promoted2, err := g.PromoteDueColdPointers(ctx, nowMS)
	require.NoError(t, err)
	require.Equal(t, 1, promoted2, "PromoteDueColdPointers must skip provisionally head-locked cold FIFO pointer")
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptrFIFO), "PromoteDueColdPointers must not clobber AwaitingConfirm on cold FIFO pointer")

	g.partition(partID).resetQueueIDPointerCache()
	g.ProbeOverflowIntoHub(ctx, nowMS, 0, true)
	require.True(t, g.ReadyHub().IsAwaitingConfirm(ptrFIFO), "ProbeOverflowIntoHub must not clobber AwaitingConfirm on cold FIFO pointer")

	// Case 2: Confirm head item of ptrFIFO (now confirmed InProg=1, evicted from ReadyHub).
	_, _, err = g.ConfirmLeaseWire(ctx, partID, epoch, c1.Items[0].ItemIDHash, c1.Items[0].LeaseToken, 10_000, "w-cold-fifo")
	require.NoError(t, err)
	require.False(t, g.ReadyHub().IsAwaitingConfirm(ptrFIFO))
	require.Equal(t, 1, g.ReadyHub().Len(), "only claimable sibling ptrSib should remain in ReadyHub")

	// PromoteDueColdPointers and ProbeOverflowIntoHub MUST skip confirmed
	// head-locked cold FIFO ptrFIFO (never re-inserting it or evicting ptrSib).
	g.partition(partID).resetQueueIDPointerCache()
	promoted3, err := g.PromoteDueColdPointers(ctx, nowMS)
	require.NoError(t, err)
	require.Equal(t, 1, promoted3, "PromoteDueColdPointers must skip confirmed head-locked cold FIFO pointer")
	require.Equal(t, 1, g.ReadyHub().Len())

	g.partition(partID).resetQueueIDPointerCache()
	g.ProbeOverflowIntoHub(ctx, nowMS, 0, true)
	require.Equal(t, 1, g.ReadyHub().Len(), "ProbeOverflowIntoHub must not re-insert confirmed head-locked cold FIFO pointer")

	// Claimable sibling is delivered cleanly on the first pick with zero spin on ptrFIFO.
	cSib, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-sib"})
	require.NoError(t, err)
	require.Len(t, cSib.Items, 1)
	require.Equal(t, eSib.ItemKey, cSib.Items[0].ItemIDHash)

	// Ack head item of ptrFIFO -> item 2 is immediately delivered.
	_, err = g.AckLeaseWire(ctx, partID, epoch, c1.Items[0].ItemIDHash, c1.Items[0].LeaseToken, "w-cold-fifo", 0)
	require.NoError(t, err)
	c2, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{MaxItems: 1, LeaseTTLMS: 10_000, ClientID: "w-cold-fifo"})
	require.NoError(t, err)
	require.Len(t, c2.Items, 1)
	require.Equal(t, e2.ItemKey, c2.Items[0].ItemIDHash)
}

// TestQueueGroupUnpauseExpiredParkedPointerWakesClaimWork verifies that when a
// pointer's park expires while its scope is paused, UnpauseScope immediately
// publishes it into ReadyHub and wakes parked ClaimWorkAnyPartition waiters.
func TestQueueGroupUnpauseExpiredParkedPointerWakesClaimWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	h := newTriadSingleHarness(t, 9106, clk, &queueengine.ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         16,
		MaxEntriesPerScope: 8,
	}, partID)
	g := h.group
	ptr := triadMakePtr(6, 6, 6, 6, 1)
	t0 := clk.NowMS()

	enq, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("park-pause-unpause-1"),
		GroupID: triadScope16(0x9106, 1),
		AtMS:    t0,
		Payload: triadMakePayload(9106, 1, 1024),
	})
	require.NoError(t, err)

	require.NoError(t, g.ParkBucket(ctx, partID, epoch, stqueue.ParkBucketReq{
		Pointer:  ptr,
		WakeAtMS: t0 + 1_000,
	}))
	require.NoError(t, g.PauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: ptr.Scope.L4,
		Version: 1,
	}))
	// Park expires while scope is still paused.
	clk.Advance(2 * time.Second)
	require.Equal(t, 0, g.ReadyHub().Len())

	type claimRes struct {
		resp stqueue.ClaimWorkResp
		err  error
	}
	resCh := make(chan claimRes, 1)
	go func() {
		_, resp, cerr := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
			MaxItems:   1,
			MaxWait:    2 * time.Second,
			LeaseTTLMS: 10_000,
			ClientID:   "w-park-wake",
		})
		resCh <- claimRes{resp: resp, err: cerr}
	}()

	require.Eventually(t, func() bool { return g.ReadyHub().WaiterCount() == 1 }, time.Second, time.Millisecond)
	require.NoError(t, g.UnpauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: ptr.Scope.L4,
		Version: 2,
	}))

	select {
	case r := <-resCh:
		require.NoError(t, r.err)
		require.Len(t, r.resp.Items, 1)
		require.Equal(t, enq.ItemKey, r.resp.Items[0].ItemIDHash)
	case <-time.After(2 * time.Second):
		t.Fatal("UnpauseScope failed to wake ClaimWorkAnyPartition waiter for expired-parked pointer")
	}
}

// TestQueueGroupUnpauseFutureParkedPointerWakesAtParkExpiry verifies P1 #2:
// when a pointer is both future-parked (now+500ms) and paused, a blocking
// ClaimWorkAnyPartition(MaxWait: 5s) waiter that initially parks with
// nextWakeMS=0 is woken once by UnpauseScope at now+100ms, re-probes
// nextWakeMS=now+500ms, sleeps cleanly without spinning, and wakes promptly
// at now+500ms (NOT the 5s MaxWait timeout).
func TestQueueGroupUnpauseFutureParkedPointerWakesAtParkExpiry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	h := newTriadSingleHarness(t, 9110, clk, &queueengine.ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         16,
		MaxEntriesPerScope: 8,
	}, partID)
	g := h.group
	ptr := triadMakePtr(10, 10, 10, 10, 1)
	t0 := clk.NowMS()

	enq, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("future-park-pause-unpause-1"),
		GroupID: triadScope16(0x9110, 1),
		AtMS:    t0,
		Payload: triadMakePayload(9110, 1, 1024),
	})
	require.NoError(t, err)

	require.NoError(t, g.ParkBucket(ctx, partID, epoch, stqueue.ParkBucketReq{
		Pointer:  ptr,
		WakeAtMS: t0 + 500,
	}))
	require.NoError(t, g.PauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: ptr.Scope.L4,
		Version: 1,
	}))
	require.Equal(t, 0, g.ReadyHub().Len())

	type claimRes struct {
		resp stqueue.ClaimWorkResp
		err  error
	}
	resCh := make(chan claimRes, 1)
	go func() {
		_, resp, cerr := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
			MaxItems:   1,
			MaxWait:    5 * time.Second,
			LeaseTTLMS: 10_000,
			ClientID:   "w-future-park-wake",
		})
		resCh <- claimRes{resp: resp, err: cerr}
	}()

	require.Eventually(t, func() bool { return g.ReadyHub().WaiterCount() == 1 }, time.Second, time.Millisecond)

	// Unpause at now+100ms while pointer is still future-parked until now+500ms.
	clk.Advance(100 * time.Millisecond)
	selBefore := g.ReadyHub().SelectSeq()
	extBefore := g.ReadyHub().ExternalGen()
	require.NoError(t, g.UnpauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: ptr.Scope.L4,
		Version: 2,
	}))
	require.Greater(t, g.ReadyHub().ExternalGen(), extBefore, "UnpauseScope with future-parked pointer must notify external ready")

	// Waiter must wake once, re-probe nextWakeMS=t0+500, and re-park cleanly (zero spin).
	require.Eventually(t, func() bool { return g.ReadyHub().WaiterCount() == 1 }, time.Second, time.Millisecond)
	require.Equal(t, selBefore, g.ReadyHub().SelectSeq(), "re-probing future-parked pointer must not spin SelectNext")
	select {
	case r := <-resCh:
		t.Fatalf("waiter returned prematurely before park expiry: resp=%+v err=%v", r.resp, r.err)
	default:
	}

	// Advance clock to exact park expiry (t0+500ms, 4.5s before 5s MaxWait timeout):
	// waiter MUST wake immediately and claim the item!
	clk.Advance(400 * time.Millisecond)
	select {
	case r := <-resCh:
		require.NoError(t, r.err)
		require.Len(t, r.resp.Items, 1)
		require.Equal(t, enq.ItemKey, r.resp.Items[0].ItemIDHash)
		require.Equal(t, t0+500, clk.NowMS())
	case <-time.After(2 * time.Second):
		t.Fatal("ClaimWorkAnyPartition failed to wake promptly at park expiry (t0+500ms) after UnpauseScope")
	}
}

// TestQueueGroupClaimWorkSkipEmptyOverflowWakeAndNextWakeMS verifies P1 #1:
// (a) Under an overflowed ReadyHub, if ptrA is added to skipEmpty and a
// concurrent Enqueue(ptrA) arrives (and is cap-rejected by ReadyHub), the
// blocking ClaimWorkAnyPartition loop detects the readyNotifyGen/ExternalGen
// advance, clears skipEmpty, and claims ptrA immediately instead of parking
// for the full MaxWait timeout.
// (b) When a future-dated or AwaitingConfirm pointer is in skipEmpty,
// probeReadyIntoHub still preserves its accurate nextWakeMS.
func TestQueueGroupClaimWorkSkipEmptyOverflowWakeAndNextWakeMS(t *testing.T) {
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)

	t.Run("OverflowSkipEmpty_ConcurrentEnqueueWakesImmediately", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		clk := sim.NewSimClock(time.Unix(1766200000, 0))
		h := newTriadSingleHarness(t, 9111, clk, &queueengine.ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               2,
			MaxEntriesPerScope:       1,
			MaxEntriesPerL1:          2,
			OverflowProbeInterval:    2,
			RotationDispatchInterval: 2,
		}, partID)
		g := h.group
		t0 := clk.NowMS()

		canceledGrp := triadScope16(0x9111, 1)
		liveGrp := triadScope16(0x9111, 2)

		// ptrA (L4=1, earliest) + ptrC (L4=2) fill MaxEntries=2; ptrB1..ptrB8
		// on L4=1 overflow MaxEntriesPerScope=1 so ReadyHub stays overflowed
		// while ClaimWork prunes them one by one.
		ptrA := triadMakePtr(1, 1, 1, 1, 1)
		ptrC := triadMakePtr(2, 2, 2, 2, 1)
		for _, tc := range []struct {
			ptr  stqueue.PointerKey
			id   string
			atMS int64
		}{
			{ptrA, "skip-canceled-a", t0 + 10_000},
			{ptrC, "skip-canceled-c", t0 + 10_000},
		} {
			res, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: tc.ptr,
				ItemID:  []byte(tc.id),
				GroupID: canceledGrp,
				AtMS:    tc.atMS,
				Payload: triadMakePayload(9111, 1, 1024),
			})
			require.NoError(t, err)
			require.True(t, res.DirectCold)
		}
		for i := uint64(1); i <= 8; i++ {
			ptrB := triadMakePtr(1, 1, 1, 1, 100+i)
			res, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptrB,
				ItemID:  fmt.Appendf(nil, "skip-canceled-b-%d", i),
				GroupID: canceledGrp,
				AtMS:    t0 + 10_000 + int64(i),
				Payload: triadMakePayload(9111, 100+i, 1024),
			})
			require.NoError(t, err)
			require.True(t, res.DirectCold)
		}
		_, err := g.FlushColdPendingSST(ctx)
		require.NoError(t, err)
		require.NoError(t, g.CancelGroup(ctx, partID, epoch, stqueue.CancelGroupReq{GroupID: canceledGrp}))

		clk.Advance(60 * time.Second)
		_, err = g.PromoteDueColdPointers(ctx, clk.NowMS())
		require.NoError(t, err)
		require.True(t, g.ReadyHub().IsOverflowed())

		sel0 := g.ReadyHub().SelectSeq()
		type claimRes struct {
			resp stqueue.ClaimWorkResp
			err  error
		}
		resCh := make(chan claimRes, 1)
		go func() {
			_, resp, cerr := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
				MaxItems:   1,
				MaxWait:    5 * time.Second,
				LeaseTTLMS: 10_000,
				ClientID:   "w-skip-empty",
			})
			resCh <- claimRes{resp: resp, err: cerr}
		}()

		// Wait until at least 2 selections have occurred (ptrA + ptrC picked, so
		// ptrA is already in skipEmpty while ptrB1..ptrB8 keep L4=1 at cap),
		// then enqueue a due item on ptrA with AtMS slightly later than ptrB_i
		// so ReadyHub cap-rejects it.
		require.Eventually(t, func() bool { return g.ReadyHub().SelectSeq() >= sel0+2 }, time.Second, 100*time.Microsecond)
		liveEnq, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrA,
			ItemID:  []byte("skip-live-a"),
			GroupID: liveGrp,
			AtMS:    t0 + 10_050,
			Payload: triadMakePayload(9111, 999, 1024),
		})
		require.NoError(t, err)

		// SimClock is never advanced past the 5s MaxWait: if the wakeup were
		// lost, ClaimWorkAnyPartition would hang until test timeout.
		select {
		case r := <-resCh:
			require.NoError(t, r.err)
			require.Len(t, r.resp.Items, 1)
			require.Equal(t, liveEnq.ItemKey, r.resp.Items[0].ItemIDHash)
		case <-time.After(2 * time.Second):
			t.Fatal("ClaimWorkAnyPartition lost wakeup on concurrent Enqueue(ptrA) while ptrA was in skipEmpty under overflow")
		}
	})

	t.Run("SkipEmpty_PreservesNextWakeMSForFutureAndAwaitingConfirm", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1766200000, 0))
		h := newTriadSingleHarness(t, 9112, clk, &queueengine.ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         8,
			MaxEntriesPerScope: 4,
		}, partID)
		g := h.group
		t0 := clk.NowMS()

		ptrFut := triadMakePtr(11, 11, 11, 11, 1)
		ptrProv := triadMakePtr(12, 12, 12, 12, 1)

		_, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrFut,
			ItemID:  []byte("skip-future-1"),
			GroupID: triadScope16(0x9112, 1),
			AtMS:    t0 + 500,
			Payload: triadMakePayload(9112, 1, 1024),
		})
		require.NoError(t, err)
		_, err = g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrProv,
			ItemID:  []byte("skip-prov-1"),
			GroupID: triadScope16(0x9112, 2),
			AtMS:    t0,
			Payload: triadMakePayload(9112, 2, 1024),
		})
		require.NoError(t, err)

		// Provisionally claim ptrProv so it becomes AwaitingConfirm until t0+700.
		cResp, err := g.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  700,
			ClientID:    "w-prov-skip",
		})
		require.NoError(t, err)
		require.Len(t, cResp.Items, 1)

		skip := map[stqueue.PointerKey]struct{}{
			ptrFut:  {},
			ptrProv: {},
		}
		probeFut := g.probeReadyIntoHub(ctx, g.partition(partID), t0, 0, t0, stqueue.ScopeFilter{
			Level:   stqueue.ScopeLevelL1,
			ScopeID: ptrFut.Scope.L1,
		}, skip)
		require.Zero(t, probeFut.seeded)
		require.False(t, probeFut.hasDirect)
		require.Equal(t, t0+500, probeFut.nextWakeMS, "skipped future pointer must still set nextWakeMS")

		probeProv := g.probeReadyIntoHub(ctx, g.partition(partID), t0, 0, t0, stqueue.ScopeFilter{
			Level:   stqueue.ScopeLevelL1,
			ScopeID: ptrProv.Scope.L1,
		}, skip)
		require.Zero(t, probeProv.seeded)
		require.False(t, probeProv.hasDirect)
		require.Equal(t, t0+700, probeProv.nextWakeMS, "skipped AwaitingConfirm pointer must still set nextWakeMS")
	})
}

// TestQueueGroupProbeReadyIntoHubSkipsEmptyCanceledColdSiblingsNoStrand is the
// promoted permanent regression test for the P0 stranding bug caught by triad
// fuzzer seed_42057: when multiple canceled-cold pointers with earlier MinAtMS
// saturate MaxEntriesPerScope on an L4 scope, probeReadyIntoHub must skip
// pointers that already returned empty in this ClaimWork call so a live sibling
// pointer with a later MinAtMS on the same L4 scope is never stranded.
func TestQueueGroupProbeReadyIntoHubSkipsEmptyCanceledColdSiblingsNoStrand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	h := newTriadSingleHarness(t, 9107, clk, &queueengine.ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               6,
		MaxEntriesPerScope:       2,
		MaxEntriesPerL1:          4,
		OverflowProbeInterval:    2,
		RotationDispatchInterval: 2,
	}, partID)
	g := h.group
	t0 := clk.NowMS()

	canceledGroup := triadScope16(0x9107, 1)
	liveGroup := triadScope16(0x9107, 2)

	// 4 earlier direct-cold pointers on L4=1 belonging to canceledGroup.
	for i := uint64(1); i <= 4; i++ {
		ptr := triadMakePtr(1, 1, 1, 1, 100+i)
		res, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "canceled-cold-%d", i),
			GroupID: canceledGroup,
			AtMS:    t0 + 10_000 + int64(i*100),
			Payload: triadMakePayload(9107, i, 1024),
		})
		require.NoError(t, err)
		require.True(t, res.DirectCold)
	}

	// 1 later direct-cold pointer on the SAME L4=1 belonging to liveGroup.
	livePtr := triadMakePtr(1, 1, 1, 1, 999)
	liveEnq, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: livePtr,
		ItemID:  []byte("live-cold-later"),
		GroupID: liveGroup,
		AtMS:    t0 + 30_000,
		Payload: triadMakePayload(9107, 999, 1024),
	})
	require.NoError(t, err)
	require.True(t, liveEnq.DirectCold)

	_, err = g.FlushColdPendingSST(ctx)
	require.NoError(t, err)

	// Cancel canceledGroup (leaving ColdCount > 0 on the 4 earlier pointers until GC).
	require.NoError(t, g.CancelGroup(ctx, partID, epoch, stqueue.CancelGroupReq{GroupID: canceledGroup}))

	// Advance clock past all 5 pointers and promote cold pointers into bounded ReadyHub.
	clk.Advance(60 * time.Second)
	_, err = g.PromoteDueColdPointers(ctx, clk.NowMS())
	require.NoError(t, err)
	require.True(t, g.ReadyHub().IsOverflowed())

	// ClaimWorkAnyPartition MUST skip past the 4 earlier canceled-cold pointers
	// and deliver live-cold-later in a single call (zero stranding!).
	winPID, resp, err := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
		MaxItems:   1,
		LeaseTTLMS: 10_000,
		ClientID:   "w-live-sibling",
	})
	require.NoError(t, err)
	require.Equal(t, partID, winPID)
	require.Len(t, resp.Items, 1)
	require.Equal(t, liveEnq.ItemKey, resp.Items[0].ItemIDHash)
	_, err = g.AckLeaseWire(ctx, partID, epoch, resp.Items[0].ItemIDHash, resp.Items[0].LeaseToken, "w-live-sibling", 0)
	require.NoError(t, err)
}

// TestQueueGroupQueueIDPointerCachePrunedOnCanceledColdDrain is the promoted
// regression test for the Rule #2 QueueIDPointerCacheLen leak caught by triad
// fuzzer seeds 42001..42012: canceled-cold pointers drained by RunColdGC and
// pruned on empty claims / cold probes must return QueueIDPointerCacheLen to 0.
func TestQueueGroupQueueIDPointerCachePrunedOnCanceledColdDrain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	const (
		partID = partition.PartitionID(1)
		epoch  = partition.OwnershipEpoch(1)
	)
	h := newTriadSingleHarness(t, 9108, clk, &queueengine.ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         8,
		MaxEntriesPerScope: 4,
	}, partID)
	g := h.group
	t0 := clk.NowMS()

	grp := triadScope16(0x9108, 1)
	for i := uint64(1); i <= 4; i++ {
		ptr := triadMakePtr(1, 1, 1, i, i)
		res, err := g.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "leak-cold-%d", i),
			GroupID: grp,
			AtMS:    t0 + 10_000 + int64(i),
			Payload: triadMakePayload(9108, i, 1024),
		})
		require.NoError(t, err)
		require.True(t, res.DirectCold)
	}
	_, err := g.FlushColdPendingSST(ctx)
	require.NoError(t, err)
	require.NoError(t, g.CancelGroup(ctx, partID, epoch, stqueue.CancelGroupReq{GroupID: grp}))

	clk.Advance(30 * time.Second)
	_, err = g.PromoteDueColdPointers(ctx, clk.NowMS())
	require.NoError(t, err)
	require.Greater(t, g.QueueIDPointerCacheLen(), 0)

	_, err = g.Checkpoint(ctx)
	require.NoError(t, err)
	_, err = g.RunColdGC(ctx, 0)
	require.NoError(t, err)
	_, err = g.Checkpoint(ctx)
	require.NoError(t, err)
	_, err = g.RunColdGC(ctx, 0)
	require.NoError(t, err)

	clk.Advance(time.Second)
	g.ReadyHub().ReleaseExpiredDeferrals(clk.NowMS())
	_, resp, err := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{MaxItems: 8, ClientID: "w-prune"})
	require.NoError(t, err)
	require.Empty(t, resp.Items)
	require.Equal(t, 0, g.ReadyHub().Len())
	require.Zero(t, g.QueueIDPointerCacheLen(), "QueueIDPointerCacheLen must return to 0 after canceled cold drain")
}

// -----------------------------------------------------------------------------
// Deliverable 2: ReadyHub <-> QueueGroup <-> Partition Triad Fuzzer
// -----------------------------------------------------------------------------

func triadFuzzEnvInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func triadFuzzTraceEnabled() bool {
	v := os.Getenv("QV2_READYHUB_FUZZ_TRACE")
	return v == "1" || v == "true"
}

type triadLeaseState struct {
	partID      partition.PartitionID
	ptr         stqueue.PointerKey
	itemKey     stqueue.ItemKey
	groupID     [16]byte
	rawToken    uint64
	logicalTok  stqueue.LogicalLeaseToken
	clientID    string
	provisional bool
	expiresAtMS int64
	isFinalize  bool
}

type triadScopeKey struct {
	partID  partition.PartitionID
	level   uint8
	scopeID [16]byte
}

type triadPtrKey struct {
	partID partition.PartitionID
	ptr    stqueue.PointerKey
}

// triadFuzzDriver executes randomized adversarial workloads against any
// QueueGroup (single-node multi-partition or RF3 cluster) while tracking
// active leases, pauses, parks, payloads, and trace logs for instant replay.
type triadFuzzDriver struct {
	t           *testing.T
	seed        uint64
	rng         *rand.Rand
	trace       bool
	traceLines  []string
	partIDs     []partition.PartitionID
	ptrs        []stqueue.PointerKey
	ptrOwner    map[stqueue.PointerKey]partition.PartitionID
	l4Owner     map[[16]byte]partition.PartitionID
	fifoPtrs    map[stqueue.PointerKey]bool
	groupIDs    [][16]byte
	l1Scopes    [][16]byte
	l2Scopes    [][16]byte
	l3Scopes    [][16]byte
	l4Scopes    [][16]byte
	nextItemSeq uint64
	pauseVer    map[triadScopeKey]uint64
	paused      map[triadScopeKey]bool
	parked      map[triadPtrKey]int64
	leases      map[stqueue.ItemKey]*triadLeaseState
	payloads    map[stqueue.ItemKey][]byte
	itemPart    map[stqueue.ItemKey]partition.PartitionID
	itemPtr     map[stqueue.ItemKey]stqueue.PointerKey
	itemGroup   map[stqueue.ItemKey][16]byte
	maxAtMS     int64
	maxLeaseMS  int64
}

func newTriadFuzzDriver(t *testing.T, seed uint64, partIDs []partition.PartitionID, nowMS int64) *triadFuzzDriver {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	d := &triadFuzzDriver{
		t:         t,
		seed:      seed,
		rng:       rng,
		trace:     triadFuzzTraceEnabled(),
		partIDs:   slices.Clone(partIDs),
		ptrOwner:  make(map[stqueue.PointerKey]partition.PartitionID),
		l4Owner:   make(map[[16]byte]partition.PartitionID),
		fifoPtrs:  make(map[stqueue.PointerKey]bool),
		pauseVer:  make(map[triadScopeKey]uint64),
		paused:    make(map[triadScopeKey]bool),
		parked:    make(map[triadPtrKey]int64),
		leases:    make(map[stqueue.ItemKey]*triadLeaseState),
		payloads:  make(map[stqueue.ItemKey][]byte),
		itemPart:  make(map[stqueue.ItemKey]partition.PartitionID),
		itemPtr:   make(map[stqueue.ItemKey]stqueue.PointerKey),
		itemGroup: make(map[stqueue.ItemKey][16]byte),
		maxAtMS:   nowMS,
	}

	// Build a rich multi-tenant scope hierarchy (3 L1s x 2 L2s x 2 L3s x 2 L4s
	// plus whale pointers on L1=1/L4=1 to aggressively overflow bounded ReadyHub).
	seenL1 := make(map[[16]byte]bool)
	seenL2 := make(map[[16]byte]bool)
	seenL3 := make(map[[16]byte]bool)
	seenL4 := make(map[[16]byte]bool)
	addPtr := func(p stqueue.PointerKey, fifo bool, l4Idx uint64) {
		owner := d.partIDs[int((l4Idx-1)%uint64(len(d.partIDs)))]
		d.ptrs = append(d.ptrs, p)
		d.ptrOwner[p] = owner
		d.l4Owner[p.Scope.L4] = owner
		if fifo {
			d.fifoPtrs[p] = true
		}
		if !seenL1[p.Scope.L1] {
			seenL1[p.Scope.L1] = true
			d.l1Scopes = append(d.l1Scopes, p.Scope.L1)
		}
		if !seenL2[p.Scope.L2] {
			seenL2[p.Scope.L2] = true
			d.l2Scopes = append(d.l2Scopes, p.Scope.L2)
		}
		if !seenL3[p.Scope.L3] {
			seenL3[p.Scope.L3] = true
			d.l3Scopes = append(d.l3Scopes, p.Scope.L3)
		}
		if !seenL4[p.Scope.L4] {
			seenL4[p.Scope.L4] = true
			d.l4Scopes = append(d.l4Scopes, p.Scope.L4)
		}
	}

	// 12 regular multi-tenant pointers (3 FIFO + 9 normal). Each L4 scope maps
	// deterministically to one owning PartitionID (matching production slot-table
	// routing), while L1/L2/L3 tenants span across all partitions.
	for i := uint64(1); i <= 12; i++ {
		l1 := (i-1)%3 + 1
		l2 := (i-1)%4 + 1
		l3 := (i-1)%6 + 1
		l4 := (i-1)%6 + 1
		addPtr(triadMakePtr(l1, l2, l3, l4, i), i%4 == 0, l4)
	}
	// 8 whale pointers sharing L1=1, L4=1 (on partIDs[0]) to force
	// MaxEntriesPerScope & MaxEntries eviction!
	for k := uint64(100); k < 108; k++ {
		addPtr(triadMakePtr(1, 1, 1, 1, k), false, 1)
	}

	for g := uint64(1); g <= 10; g++ {
		d.groupIDs = append(d.groupIDs, qv2MakeULIDGroup(nowMS+int64(g*100), g))
	}
	return d
}

func (d *triadFuzzDriver) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	d.traceLines = append(d.traceLines, line)
	if len(d.traceLines) > 256 {
		d.traceLines = d.traceLines[len(d.traceLines)-256:]
	}
	if d.trace {
		d.t.Logf("[seed=%d] %s", d.seed, line)
	}
}

func (d *triadFuzzDriver) dumpTrace() string {
	var b bytes.Buffer
	for _, line := range d.traceLines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func (d *triadFuzzDriver) randPart(qg *QueueGroup) (partition.PartitionID, partition.OwnershipEpoch) {
	pid := d.partIDs[d.rng.IntN(len(d.partIDs))]
	ep, ok := qg.partition(pid).activePrimaryEpoch()
	require.True(d.t, ok, "partition %d must be active primary", pid)
	return pid, ep
}

func (d *triadFuzzDriver) isPausedLocal(partID partition.PartitionID, ptr stqueue.PointerKey) bool {
	if stqueue.IsFinalizePointer(ptr) {
		return false
	}
	return d.paused[triadScopeKey{partID, stqueue.ScopeLevelL1, ptr.Scope.L1}] ||
		d.paused[triadScopeKey{partID, stqueue.ScopeLevelL2, ptr.Scope.L2}] ||
		d.paused[triadScopeKey{partID, stqueue.ScopeLevelL3, ptr.Scope.L3}] ||
		d.paused[triadScopeKey{partID, stqueue.ScopeLevelL4, ptr.Scope.L4}]
}

func (d *triadFuzzDriver) pickLease(wantProv *bool) *triadLeaseState {
	if len(d.leases) == 0 {
		return nil
	}
	keys := make([]stqueue.ItemKey, 0, len(d.leases))
	for k, ls := range d.leases {
		if wantProv != nil && ls.provisional != *wantProv {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil
	}
	slices.SortFunc(keys, func(a, b stqueue.ItemKey) int { return a.Compare(b) })
	return d.leases[keys[d.rng.IntN(len(keys))]]
}

func (d *triadFuzzDriver) clearVolatileProvisionalLeases() {
	for k, ls := range d.leases {
		if ls.provisional {
			delete(d.leases, k)
		}
	}
}

func (d *triadFuzzDriver) runStep(
	ctx context.Context,
	step int,
	qg *QueueGroup,
	nowMSFn func() int64,
	advanceWallFn func(time.Duration),
	onCrashOrFailover func(),
) {
	nowMS := nowMSFn()
	roll := d.rng.IntN(100)

	switch {
	case roll < 24:
		// Enqueue (hot, near-future, direct-cold, FIFO, FinalizeOnEmpty, or whale burst).
		count := 1
		if d.rng.IntN(4) == 0 {
			count = 2 + d.rng.IntN(3)
		}
		whaleBurst := d.rng.IntN(5) == 0
		for j := range count {
			var ptr stqueue.PointerKey
			if whaleBurst {
				ptr = d.ptrs[12+d.rng.IntN(8)]
			} else {
				ptr = d.ptrs[d.rng.IntN(len(d.ptrs))]
			}
			pid := d.ptrOwner[ptr]
			ep, ok := qg.partition(pid).activePrimaryEpoch()
			require.True(d.t, ok, "partition %d must be active primary", pid)
			d.nextItemSeq++
			seq := d.nextItemSeq
			gid := d.groupIDs[d.rng.IntN(len(d.groupIDs))]
			var atMS int64
			switch d.rng.IntN(4) {
			case 0:
				atMS = nowMS - int64(d.rng.IntN(50))
			case 1:
				atMS = nowMS + int64(500+d.rng.IntN(2_000)) // near-future hot
			case 2:
				atMS = nowMS + int64(10_000+d.rng.IntN(25_000)) // direct-cold (> 5s lead)
			default:
				atMS = nowMS
			}
			if atMS > d.maxAtMS {
				d.maxAtMS = atMS
			}
			foe := !d.fifoPtrs[ptr] && d.rng.IntN(6) == 0
			pay := triadMakePayload(d.seed, seq, 1024+d.rng.IntN(512))
			req := stqueue.EnqueueReq{
				Pointer:         ptr,
				ItemID:          fmt.Appendf(nil, "triad-%d-%d-%d", d.seed, seq, j),
				GroupID:         gid,
				AtMS:            atMS,
				Sequential:      d.fifoPtrs[ptr],
				FinalizeOnEmpty: foe,
				Payload:         pay,
			}
			resp, err := qg.Enqueue(ctx, pid, ep, req)
			require.NoError(d.t, err, "step %d Enqueue\n%s", step, d.dumpTrace())
			d.payloads[resp.ItemKey] = pay
			d.itemPart[resp.ItemKey] = pid
			d.itemPtr[resp.ItemKey] = ptr
			d.itemGroup[resp.ItemKey] = gid
			d.logf("step=%d ENQ part=%d key=%x fifo=%v foe=%v cold=%v at=%d",
				step, pid, resp.ItemKey[:4], req.Sequential, foe, resp.DirectCold, atMS)
		}

	case roll < 44:
		// ClaimWork (AnyPartition, Partition-specific, or Scoped; provisional & confirmed).
		provisional := d.rng.IntN(2) == 0
		maxItems := 1 + d.rng.IntN(3)
		ttlMS := int64(3_000 + d.rng.IntN(5_000))
		clientID := fmt.Sprintf("w-%d", d.rng.IntN(3))
		req := stqueue.ClaimWorkReq{
			MaxItems:    maxItems,
			Provisional: provisional,
			LeaseTTLMS:  ttlMS,
			ClientID:    clientID,
		}
		var (
			winPID partition.PartitionID
			resp   stqueue.ClaimWorkResp
			err    error
		)
		mode := d.rng.IntN(3)
		switch mode {
		case 0:
			winPID, resp, err = qg.ClaimWorkAnyPartition(ctx, req)
		case 1:
			pid, ep := d.randPart(qg)
			winPID = pid
			resp, err = qg.ClaimWork(ctx, pid, ep, req)
		default:
			pid, ep := d.randPart(qg)
			winPID = pid
			l1 := d.l1Scopes[d.rng.IntN(len(d.l1Scopes))]
			resp, err = qg.ClaimWorkScoped(ctx, pid, ep, stqueue.ScopeFilter{
				Level:   stqueue.ScopeLevelL1,
				ScopeID: l1,
			}, req)
		}
		require.NoError(d.t, err, "step %d ClaimWork mode=%d\n%s", step, mode, d.dumpTrace())
		for _, it := range resp.Items {
			isFin := it.Flags&stqueue.ItemFlagFinalize != 0
			if !isFin {
				require.False(d.t, d.isPausedLocal(winPID, it.Pointer),
					"step %d claimed normal item from paused pointer! part=%d ptr=%+v\n%s", step, winPID, it.Pointer, d.dumpTrace())
				if wantPay, ok := d.payloads[it.ItemIDHash]; ok {
					require.Equal(d.t, wantPay, it.Payload,
						"step %d payload mismatch for key=%x\n%s", step, it.ItemIDHash[:4], d.dumpTrace())
				}
			}
			if it.LeaseExpiresAtMS > d.maxLeaseMS {
				d.maxLeaseMS = it.LeaseExpiresAtMS
			}
			d.leases[it.ItemIDHash] = &triadLeaseState{
				partID:      winPID,
				ptr:         it.Pointer,
				itemKey:     it.ItemIDHash,
				groupID:     it.GroupID,
				rawToken:    it.LeaseToken,
				logicalTok:  it.LogicalToken,
				clientID:    clientID,
				provisional: it.Provisional,
				expiresAtMS: it.LeaseExpiresAtMS,
				isFinalize:  isFin,
			}
		}
		d.logf("step=%d CLAIM mode=%d prov=%v got=%d part=%d", step, mode, provisional, len(resp.Items), winPID)

	case roll < 52:
		// ConfirmLease for a provisional lease.
		wantProv := true
		ls := d.pickLease(&wantProv)
		if ls == nil {
			return
		}
		ep, ok := qg.partition(ls.partID).activePrimaryEpoch()
		require.True(d.t, ok)
		expMS, _, err := gConfirmWire(ctx, qg, ls.partID, ep, ls)
		if err == nil {
			ls.provisional = false
			ls.expiresAtMS = expMS
			if expMS > d.maxLeaseMS {
				d.maxLeaseMS = expMS
			}
		} else {
			require.True(d.t, isExpectedLeaseErr(err), "step %d unexpected ConfirmLease err: %v\n%s", step, err, d.dumpTrace())
			delete(d.leases, ls.itemKey)
		}
		d.logf("step=%d CONFIRM part=%d key=%x err=%v", step, ls.partID, ls.itemKey[:4], err)

	case roll < 60:
		// AckLease for a confirmed lease.
		wantProv := false
		ls := d.pickLease(&wantProv)
		if ls == nil {
			return
		}
		ep, ok := qg.partition(ls.partID).activePrimaryEpoch()
		require.True(d.t, ok)
		_, err := qg.AckLeaseLogicalWire(ctx, ls.partID, ep, ls.itemKey, ls.rawToken, ls.logicalTok, ls.clientID, 0)
		if err != nil {
			require.True(d.t, isExpectedLeaseErr(err), "step %d unexpected AckLease err: %v\n%s", step, err, d.dumpTrace())
		}
		delete(d.leases, ls.itemKey)
		d.logf("step=%d ACK part=%d key=%x err=%v", step, ls.partID, ls.itemKey[:4], err)

	case roll < 66:
		// Requeue a confirmed lease (with optional ReplacePayload).
		wantProv := false
		ls := d.pickLease(&wantProv)
		if ls == nil {
			return
		}
		ep, ok := qg.partition(ls.partID).activePrimaryEpoch()
		require.True(d.t, ok)
		newAt := nowMS + int64(d.rng.IntN(12_000))
		if newAt > d.maxAtMS {
			d.maxAtMS = newAt
		}
		replacePay := !ls.isFinalize && d.rng.IntN(2) == 0
		var newPay []byte
		if replacePay {
			d.nextItemSeq++
			newPay = triadMakePayload(d.seed^0x55, d.nextItemSeq, 1152)
		}
		attemptOne := uint32(1)
		_, err := qg.RequeueLogicalWire(ctx, ls.partID, ep, stqueue.RequeueReq{
			ItemIDHash:     ls.itemKey,
			NewAtMS:        newAt,
			Attempt:        &attemptOne,
			ReplacePayload: replacePay,
			Payload:        newPay,
			ClientID:       ls.clientID,
		}, ls.rawToken, ls.logicalTok)
		if err == nil && replacePay {
			d.payloads[ls.itemKey] = newPay
		} else if err != nil {
			require.True(d.t, isExpectedLeaseErr(err), "step %d unexpected Requeue err: %v\n%s", step, err, d.dumpTrace())
		}
		delete(d.leases, ls.itemKey)
		d.logf("step=%d REQUEUE part=%d key=%x newAt=%d err=%v", step, ls.partID, ls.itemKey[:4], newAt, err)

	case roll < 71:
		// UnclaimAndPark (provisional or confirmed).
		ls := d.pickLease(nil)
		if ls == nil || ls.isFinalize {
			return
		}
		ep, ok := qg.partition(ls.partID).activePrimaryEpoch()
		require.True(d.t, ok)
		parkWake := int64(0)
		if d.rng.IntN(2) == 0 {
			parkWake = nowMS + int64(1_000+d.rng.IntN(5_000))
			if parkWake > d.maxAtMS {
				d.maxAtMS = parkWake
			}
		}
		err := qg.UnclaimAndPark(ctx, ls.partID, ep, stqueue.UnclaimAndParkReq{
			Pointer: ls.ptr,
			Items: []stqueue.AckLeaseReq{{
				ItemIDHash:   ls.itemKey,
				LeaseToken:   ls.rawToken,
				LogicalToken: ls.logicalTok,
				ClientID:     ls.clientID,
			}},
			ParkWakeAtMS: parkWake,
		})
		if err == nil && parkWake > 0 {
			d.parked[triadPtrKey{ls.partID, ls.ptr}] = parkWake
		} else if err != nil {
			require.True(d.t, isExpectedLeaseErr(err), "step %d unexpected UnclaimAndPark err: %v\n%s", step, err, d.dumpTrace())
		}
		delete(d.leases, ls.itemKey)
		d.logf("step=%d UNCLAIM_PARK part=%d key=%x parkWake=%d err=%v", step, ls.partID, ls.itemKey[:4], parkWake, err)

	case roll < 79:
		// PauseScope / UnpauseScope across L1..L4.
		pid, ep := d.randPart(qg)
		level := uint8(1 + d.rng.IntN(4))
		var scopeID [16]byte
		switch level {
		case stqueue.ScopeLevelL1:
			scopeID = d.l1Scopes[d.rng.IntN(len(d.l1Scopes))]
		case stqueue.ScopeLevelL2:
			scopeID = d.l2Scopes[d.rng.IntN(len(d.l2Scopes))]
		case stqueue.ScopeLevelL3:
			scopeID = d.l3Scopes[d.rng.IntN(len(d.l3Scopes))]
		default:
			scopeID = d.l4Scopes[d.rng.IntN(len(d.l4Scopes))]
		}
		sk := triadScopeKey{partID: pid, level: level, scopeID: scopeID}
		d.pauseVer[sk]++
		ver := d.pauseVer[sk]
		if !d.paused[sk] {
			require.NoError(d.t, qg.PauseScope(ctx, pid, ep, stqueue.PauseScopeReq{
				Level: level, ScopeID: scopeID, Version: ver,
			}), "step %d PauseScope\n%s", step, d.dumpTrace())
			d.paused[sk] = true
			d.logf("step=%d PAUSE part=%d L%d ver=%d", step, pid, level, ver)
		} else {
			require.NoError(d.t, qg.UnpauseScope(ctx, pid, ep, stqueue.PauseScopeReq{
				Level: level, ScopeID: scopeID, Version: ver,
			}), "step %d UnpauseScope\n%s", step, d.dumpTrace())
			delete(d.paused, sk)
			d.logf("step=%d UNPAUSE part=%d L%d ver=%d", step, pid, level, ver)
		}

	case roll < 84:
		// ParkBucket / WakeGroup / UnparkExpired (RunPartitionLeaderMaint).
		ptr := d.ptrs[d.rng.IntN(len(d.ptrs))]
		pid := d.ptrOwner[ptr]
		ep, ok := qg.partition(pid).activePrimaryEpoch()
		require.True(d.t, ok)
		pk := triadPtrKey{pid, ptr}
		switch d.rng.IntN(3) {
		case 0:
			// Include short (100..600ms) and longer (1..6s) deadlines, plus
			// repeated re-parks on already-parked pointers.
			var wakeAt int64
			if d.rng.IntN(2) == 0 {
				wakeAt = nowMS + int64(100+d.rng.IntN(500))
			} else {
				wakeAt = nowMS + int64(1_000+d.rng.IntN(6_000))
			}
			if wakeAt > d.maxAtMS {
				d.maxAtMS = wakeAt
			}
			require.NoError(d.t, qg.ParkBucket(ctx, pid, ep, stqueue.ParkBucketReq{
				Pointer: ptr, WakeAtMS: wakeAt,
			}), "step %d ParkBucket\n%s", step, d.dumpTrace())
			d.parked[pk] = wakeAt
			d.logf("step=%d PARK part=%d wakeAt=%d", step, pid, wakeAt)
		case 1:
			// Deadline-driven conditional unpark via shared leader maintenance.
			_, unpRes, scavErr, unpErr := qg.RunPartitionLeaderMaint(ctx, pid, ep, nowMS, stqueue.ScavengeReq{MaxItems: 32}, 64)
			require.NoError(d.t, scavErr, "step %d RunPartitionLeaderMaint scavenge\n%s", step, d.dumpTrace())
			require.NoError(d.t, unpErr, "step %d RunPartitionLeaderMaint unpark\n%s", step, d.dumpTrace())
			for k, wakeAt := range d.parked {
				if k.partID == pid && wakeAt <= nowMS {
					delete(d.parked, k)
				}
			}
			d.logf("step=%d UNPARK_EXPIRED part=%d unparked=%d", step, pid, unpRes.Unparked)
		default:
			req := stqueue.WakeGroupReq{GroupScope: ptr.Scope.L4}
			if d.rng.IntN(2) == 0 {
				pCopy := ptr
				req.Pointer = &pCopy
			}
			require.NoError(d.t, qg.WakeGroup(ctx, pid, ep, req), "step %d WakeGroup\n%s", step, d.dumpTrace())
			if req.Pointer != nil {
				delete(d.parked, pk)
			} else {
				for k := range d.parked {
					if k.partID == pid && k.ptr.Scope.L4 == ptr.Scope.L4 {
						delete(d.parked, k)
					}
				}
			}
			d.logf("step=%d WAKE part=%d byPtr=%v", step, pid, req.Pointer != nil)
		}

	case roll < 90:
		// CancelItem / CancelGroup / BulkCancel (windowed & full) / CancelPointer.
		pid, ep := d.randPart(qg)
		switch d.rng.IntN(4) {
		case 0:
			// CancelItem on a random known item in pid.
			var target stqueue.ItemKey
			var found bool
			for k, p := range d.itemPart {
				if p == pid {
					target = k
					found = true
					break
				}
			}
			if found {
				ptr := d.itemPtr[target]
				_ = qg.CancelItem(ctx, pid, ep, stqueue.CancelItemReq{
					Pointer:    ptr,
					ItemIDHash: target,
					GroupID:    d.itemGroup[target],
				})
				delete(d.leases, target)
				d.logf("step=%d CANCEL_ITEM part=%d key=%x", step, pid, target[:4])
			}
		case 1:
			gid := d.groupIDs[d.rng.IntN(len(d.groupIDs))]
			require.NoError(d.t, qg.CancelGroup(ctx, pid, ep, stqueue.CancelGroupReq{GroupID: gid}),
				"step %d CancelGroup\n%s", step, d.dumpTrace())
			for k, ls := range d.leases {
				if ls.partID == pid && ls.groupID == gid && !ls.isFinalize {
					delete(d.leases, k)
				}
			}
			d.logf("step=%d CANCEL_GROUP part=%d gid=%x", step, pid, gid[:4])
		case 2:
			l4 := d.l4Scopes[d.rng.IntN(len(d.l4Scopes))]
			pid = d.l4Owner[l4]
			ep, _ = qg.partition(pid).activePrimaryEpoch()
			req := stqueue.BulkCancelReq{GroupScope: l4}
			if d.rng.IntN(2) == 0 {
				// Windowed BulkCancel.
				req.StartMS = nowMS - 10_000
				req.EndMS = nowMS + 5_000
			}
			require.NoError(d.t, qg.BulkCancel(ctx, pid, ep, req),
				"step %d BulkCancel\n%s", step, d.dumpTrace())
			if req.StartMS == 0 && req.EndMS == 0 {
				for k, ls := range d.leases {
					if ls.partID == pid && ls.ptr.Scope.L4 == l4 && !ls.isFinalize {
						delete(d.leases, k)
					}
				}
			}
			d.logf("step=%d BULK_CANCEL part=%d windowed=%v", step, pid, req.EndMS > 0)
		default:
			ptr := d.ptrs[d.rng.IntN(len(d.ptrs))]
			pid = d.ptrOwner[ptr]
			ep, _ = qg.partition(pid).activePrimaryEpoch()
			require.NoError(d.t, qg.CancelPointer(ctx, pid, ep, ptr),
				"step %d CancelPointer\n%s", step, d.dumpTrace())
			for k, ls := range d.leases {
				if ls.partID == pid && ls.ptr == ptr && !ls.isFinalize {
					delete(d.leases, k)
				}
			}
			d.logf("step=%d CANCEL_PTR part=%d keyHash=%d", step, pid, ptr.KeyHash)
		}

	case roll < 95:
		// Advance clock + PromoteDueColdPointers + RunPartitionLeaderMaint (Scavenge + UnparkExpired).
		adv := time.Duration(1+d.rng.IntN(8)) * time.Second
		advanceWallFn(adv)
		curMS := nowMSFn()
		for _, pid := range d.partIDs {
			ep, ok := qg.partition(pid).activePrimaryEpoch()
			if !ok {
				continue
			}
			_, _, scavErr, unpErr := qg.RunPartitionLeaderMaint(ctx, pid, ep, curMS, stqueue.ScavengeReq{MaxItems: 64}, 256)
			require.NoError(d.t, scavErr, "step %d RunPartitionLeaderMaint scavenge\n%s", step, d.dumpTrace())
			require.NoError(d.t, unpErr, "step %d RunPartitionLeaderMaint unpark\n%s", step, d.dumpTrace())
			for k, wakeAt := range d.parked {
				if k.partID == pid && wakeAt <= curMS {
					delete(d.parked, k)
				}
			}
		}
		_, err := qg.PromoteDueColdPointers(ctx, curMS)
		require.NoError(d.t, err, "step %d PromoteDueColdPointers\n%s", step, d.dumpTrace())
		// Prune expired local leases so oracle stays in sync with scavenged leases.
		for k, ls := range d.leases {
			if ls.expiresAtMS <= curMS {
				delete(d.leases, k)
			}
		}
		d.logf("step=%d TICK adv=%v now=%d", step, adv, curMS)

	case roll < 98:
		// Spill via TryReclaimBytes + FlushColdPendingSST + Checkpoint + RunColdGC.
		for _, pid := range d.partIDs {
			if part := qg.partition(pid); part != nil && part.qv2 != nil {
				part.qv2.TryReclaimBytes(64 << 10)
			}
		}
		_, err := qg.FlushColdPendingSST(ctx)
		require.NoError(d.t, err, "step %d FlushColdPendingSST\n%s", step, d.dumpTrace())
		_, err = qg.Checkpoint(ctx)
		require.NoError(d.t, err, "step %d Checkpoint\n%s", step, d.dumpTrace())
		_, err = qg.RunColdGC(ctx, 0)
		require.NoError(d.t, err, "step %d RunColdGC\n%s", step, d.dumpTrace())
		d.logf("step=%d SPILL_CKPT_GC", step)

	default:
		// Crash+reopen OR RF3 primary failover.
		if onCrashOrFailover != nil {
			onCrashOrFailover()
		}
	}

	// Per-step parkedIndex <-> descriptor <-> ReadyHub invariant check.
	if qg.Role() == queueengine.RolePrimary && !qg.IsFenced() {
		d.assertParkedAndReadyHubInvariants(qg, step)
	}
}

func (d *triadFuzzDriver) assertParkedAndReadyHubInvariants(qg *QueueGroup, step int) {
	d.t.Helper()
	var totalParked int64
	for _, pid := range d.partIDs {
		part := qg.partition(pid)
		if part == nil || part.retired.Load() || part.qv2 == nil {
			continue
		}
		snap := part.qv2.ParkedPointersSnapshot()
		require.Equal(d.t, int64(len(snap)), part.qv2.ParkedPointerCount(),
			"step %d part=%d parked snapshot len != atomic count\n%s", step, pid, d.dumpTrace())
		totalParked += int64(len(snap))
		for _, info := range snap {
			_, _, _, _, parked, exists := part.qv2.PointerCounts(info.Pointer)
			require.True(d.t, exists && parked,
				"step %d part=%d parkedIndex entry not parked on descriptor (exists=%v parked=%v)\n%s",
				step, pid, exists, parked, d.dumpTrace())
		}
	}
	if !qg.HasPendingApply() {
		require.Equal(d.t, totalParked, qg.MetricsSnapshot().ParkedPointers,
			"step %d MetricsSnapshot.ParkedPointers mismatch\n%s", step, d.dumpTrace())
	}
}

func gConfirmWire(
	ctx context.Context,
	qg *QueueGroup,
	partID partition.PartitionID,
	ep partition.OwnershipEpoch,
	ls *triadLeaseState,
) (int64, stqueue.ScopePath, error) {
	return qg.ConfirmLeaseLogicalWire(ctx, partID, ep, ls.itemKey, ls.rawToken, ls.logicalTok, 6_000, ls.clientID)
}

func isExpectedLeaseErr(err error) bool {
	return errors.Is(err, stqueue.ErrInvalidLease) ||
		errors.Is(err, stqueue.ErrNotFound) ||
		errors.Is(err, stqueue.ErrCanceled)
}

// assertNoSpinWhileAllBlocked verifies the No-Spin Gate:
// Pause all L1 scopes across all partitions (draining any already-due finalize
// items first, since finalize items intentionally bypass scope pauses), then
// run 5 consecutive ClaimWorkAnyPartition(MaxWait=0) calls and verify they
// return 0 items and stop spinning on ReadyHub.
func (d *triadFuzzDriver) assertNoSpinWhileAllBlocked(ctx context.Context, qg *QueueGroup, nowMS int64) {
	d.t.Helper()
	// Pause every L1 scope on every active partition.
	for _, pid := range d.partIDs {
		ep, ok := qg.partition(pid).activePrimaryEpoch()
		require.True(d.t, ok)
		for _, l1 := range d.l1Scopes {
			sk := triadScopeKey{partID: pid, level: stqueue.ScopeLevelL1, scopeID: l1}
			if !d.paused[sk] {
				d.pauseVer[sk]++
				require.NoError(d.t, qg.PauseScope(ctx, pid, ep, stqueue.PauseScopeReq{
					Level: stqueue.ScopeLevelL1, ScopeID: l1, Version: d.pauseVer[sk],
				}))
				d.paused[sk] = true
			}
		}
	}

	// Drain any due ItemFlagFinalize items (which legitimately bypass scope pauses).
	for i := range 64 {
		winPID, resp, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
			MaxItems:   8,
			LeaseTTLMS: 10_000,
			ClientID:   "no-spin-fin-drain",
		})
		require.NoError(d.t, err, "no-spin fin drain iter %d\n%s", i, d.dumpTrace())
		if len(resp.Items) == 0 {
			break
		}
		ep, ok := qg.partition(winPID).activePrimaryEpoch()
		require.True(d.t, ok)
		for _, it := range resp.Items {
			require.True(d.t, it.Flags&stqueue.ItemFlagFinalize != 0,
				"claimed non-finalize item while all L1 scopes are paused! key=%x ptr=%+v\n%s",
				it.ItemIDHash[:4], it.Pointer, d.dumpTrace())
			_, err := qg.AckLeaseLogicalWire(ctx, winPID, ep, it.ItemIDHash, it.LeaseToken, it.LogicalToken, "no-spin-fin-drain", 0)
			require.NoError(d.t, err)
			delete(d.leases, it.ItemIDHash)
		}
	}

	// One pruning probe to evict any stale/deferred entry, then 5 consecutive
	// calls must return empty with zero SelectNext spin.
	_, resp0, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{MaxItems: 4, ClientID: "no-spin-0"})
	require.NoError(d.t, err)
	require.Empty(d.t, resp0.Items, "expected 0 items when all scopes paused\n%s", d.dumpTrace())

	selBefore := qg.ReadyHub().SelectSeq()
	for i := range 5 {
		_, resp, cerr := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{MaxItems: 4, ClientID: "no-spin-check"})
		require.NoError(d.t, cerr)
		require.Empty(d.t, resp.Items, "no-spin iter %d returned unexpected items\n%s", i, d.dumpTrace())
	}
	require.Equal(d.t, selBefore, qg.ReadyHub().SelectSeq(),
		"ReadyHub spun while all live items were paused/blocked! now=%d hubLen=%d\n%s",
		nowMS, qg.ReadyHub().Len(), d.dumpTrace())
	require.NoError(d.t, qg.ReadyHub().VerifyInvariants())
}

// unblockAndDrainAll verifies BOTH the No-Strand Gate (100% delivery of every
// remaining live item across hot, cold, overflowed ReadyHub, FIFO, and
// FinalizeOnEmpty) AND the Post-Drain Resource Return Gate (Rule #2).
func (d *triadFuzzDriver) unblockAndDrainAll(
	ctx context.Context,
	qg *QueueGroup,
	nowMSFn func() int64,
	advanceWallFn func(time.Duration),
) {
	d.t.Helper()

	// 1. Unpause EVERY paused scope across all partitions and levels.
	for sk := range d.paused {
		ep, ok := qg.partition(sk.partID).activePrimaryEpoch()
		require.True(d.t, ok)
		d.pauseVer[sk]++
		require.NoError(d.t, qg.UnpauseScope(ctx, sk.partID, ep, stqueue.PauseScopeReq{
			Level: sk.level, ScopeID: sk.scopeID, Version: d.pauseVer[sk],
		}))
		delete(d.paused, sk)
	}

	// 2. Advance clock well past ALL future AtMS, ParkWakeAtMS, and LeaseExpiresAtMS,
	// then run deadline-driven leader maintenance (Scavenge + UnparkExpired) so
	// expired parks drain through the real production path rather than explicit WakeGroup.
	targetMS := max(d.maxAtMS, d.maxLeaseMS) + 60_000
	if cur := nowMSFn(); targetMS > cur {
		advanceWallFn(time.Duration(targetMS-cur) * time.Millisecond)
	}

	// 3. Scavenge all active leases and expire all parked pointers via production
	// RunPartitionLeaderMaint + flush cold SSTs + promote cold.
	for _, pid := range d.partIDs {
		ep, ok := qg.partition(pid).activePrimaryEpoch()
		require.True(d.t, ok)
		for range 16 {
			sc, unpRes, scavErr, unpErr := qg.RunPartitionLeaderMaint(ctx, pid, ep, nowMSFn(), stqueue.ScavengeReq{MaxItems: 256}, 4096)
			require.NoError(d.t, scavErr)
			require.NoError(d.t, unpErr)
			if sc.Requeued == 0 && sc.DroppedCanceled == 0 && sc.ScavengeDropped == 0 && unpRes.Unparked == 0 && !unpRes.HasMore {
				break
			}
		}
		require.Zero(d.t, qg.partition(pid).qv2.ParkedPointerCount(), "partition %d must have 0 parked pointers after deadline-driven expiry", pid)
	}
	clear(d.parked)
	clear(d.leases)
	_, err := qg.FlushColdPendingSST(ctx)
	require.NoError(d.t, err)
	_, err = qg.PromoteDueColdPointers(ctx, nowMSFn())
	require.NoError(d.t, err)

	// 5. Snapshot exact remaining live items via SnapshotLogicalState BEFORE drain
	// so we assert ClaimWorkAnyPartition delivers 100% of them (zero stranded!).
	expectedKeys := make(map[stqueue.ItemKey]bool)
	for _, pid := range d.partIDs {
		snap, serr := qg.SnapshotLogicalState(ctx, pid, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(d.t, serr)
		require.Empty(d.t, snap.Leases, "partition %d must have 0 leases after scavenge", pid)
		for _, it := range snap.Items {
			expectedKeys[it.ItemKey] = false
		}
	}

	// 6. Drain 100% of remaining live items (including any finalize items
	// triggered as FinalizeOnEmpty runs empty!) via ClaimWorkAnyPartition.
	deliveredTotal := 0
	emptyPromotes := 0
	const maxDrainIters = 2000
	for iter := range maxDrainIters {
		winPID, resp, cerr := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
			MaxItems:    8,
			Provisional: false,
			LeaseTTLMS:  30_000,
			ClientID:    "drain-worker",
		})
		require.NoError(d.t, cerr, "drain iter %d\n%s", iter, d.dumpTrace())
		if len(resp.Items) == 0 {
			// Check if any cold items still need promotion (e.g. cold > 256 batch or newly flushed).
			promoted, perr := qg.PromoteDueColdPointers(ctx, nowMSFn())
			require.NoError(d.t, perr)
			if promoted > 0 && emptyPromotes < 16 {
				emptyPromotes++
				continue
			}
			// Check whether ANY partition still has live items (which would be a STRAND bug!).
			var stranded int
			var detail bytes.Buffer
			for _, pid := range d.partIDs {
				snap, serr := qg.SnapshotLogicalState(ctx, pid, queueengine.LogicalSnapshotOpts{})
				require.NoError(d.t, serr)
				stranded += len(snap.Items) + len(snap.Leases)
				if len(snap.Items) > 0 || len(snap.Leases) > 0 {
					fmt.Fprintf(&detail, "part=%d items=%d leases=%d pauses=%+v parked=%+v ptrs=%+v\n",
						pid, len(snap.Items), len(snap.Leases), snap.ScopePauses, snap.ParkedPointers,
						qg.partition(pid).qv2.ListPointers(stqueue.ScopePath{}, 0))
				}
			}
			require.Zero(d.t, stranded,
				"STRANDED ITEMS DETECTED! ClaimWorkAnyPartition returned empty (promoted=%d emptyPromotes=%d) with %d live items remaining (hubLen=%d overflow=%v hasDeferrals=%v)\n%s\n%s",
				promoted, emptyPromotes, stranded, qg.ReadyHub().Len(), qg.ReadyHub().IsOverflowed(), qg.ReadyHub().HasDeferrals(), detail.String(), d.dumpTrace())
			break
		}
		emptyPromotes = 0
		ep, ok := qg.partition(winPID).activePrimaryEpoch()
		require.True(d.t, ok)
		for _, it := range resp.Items {
			deliveredTotal++
			if _, tracked := expectedKeys[it.ItemIDHash]; tracked {
				expectedKeys[it.ItemIDHash] = true
			}
			if it.Flags&stqueue.ItemFlagFinalize == 0 {
				if wantPay, okPay := d.payloads[it.ItemIDHash]; okPay {
					require.Equal(d.t, wantPay, it.Payload, "drain payload mismatch key=%x", it.ItemIDHash[:4])
				}
			}
			_, aerr := qg.AckLeaseLogicalWire(ctx, winPID, ep, it.ItemIDHash, it.LeaseToken, it.LogicalToken, "drain-worker", 0)
			require.NoError(d.t, aerr, "drain AckLease key=%x", it.ItemIDHash[:4])
		}
	}

	for k, got := range expectedKeys {
		require.True(d.t, got, "expected live item %x was never delivered by ClaimWork!\n%s", k[:4], d.dumpTrace())
	}

	// 7. Post-Drain Resource Return Gate (Rule #2):
	// Run Checkpoint + RunColdGC (twice so newly sealed empty segments recycle)
	// + one final ClaimWorkAnyPartition prune check.
	_, err = qg.FlushColdPendingSST(ctx)
	require.NoError(d.t, err)
	_, err = qg.Checkpoint(ctx)
	require.NoError(d.t, err)
	_, err = qg.RunColdGC(ctx, 0)
	require.NoError(d.t, err)
	_, err = qg.Checkpoint(ctx)
	require.NoError(d.t, err)
	_, err = qg.RunColdGC(ctx, 0)
	require.NoError(d.t, err)

	// One final non-blocking ClaimWork to prune any transient entry left by
	// canceled cold pointers before GC reclaimed them.
	advanceWallFn(time.Second)
	qg.ReadyHub().ReleaseExpiredDeferrals(nowMSFn())
	_, finalResp, err := qg.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{MaxItems: 8, ClientID: "drain-final"})
	require.NoError(d.t, err)
	require.Empty(d.t, finalResp.Items)

	require.Equal(d.t, 0, qg.ReadyHub().Len(), "post-drain ReadyHub must have 0 stale entries\n%s", d.dumpTrace())
	require.False(d.t, qg.ReadyHub().HasDeferrals(), "post-drain ReadyHub must have 0 deferrals\n%s", d.dumpTrace())
	require.NoError(d.t, qg.ReadyHub().VerifyInvariants())

	for _, pid := range d.partIDs {
		part := qg.partition(pid)
		require.NotNil(d.t, part)
		st := part.qv2.Stats()
		require.Zero(d.t, st.HotItems, "post-drain part %d HotItems must be 0", pid)
		require.Zero(d.t, st.ColdItems, "post-drain part %d ColdItems must be 0", pid)
		require.Zero(d.t, st.InProgItems, "post-drain part %d InProgItems must be 0", pid)
		require.Zero(d.t, st.ProvisionalItems, "post-drain part %d ProvisionalItems must be 0", pid)
		require.Zero(d.t, part.qv2.PendingCutSize(), "post-drain part %d PendingCutSize must be 0", pid)

		snap, serr := qg.SnapshotLogicalState(ctx, pid, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(d.t, serr)
		require.Empty(d.t, snap.Items, "post-drain part %d logical Items must be empty", pid)
		require.Empty(d.t, snap.Leases, "post-drain part %d logical Leases must be empty", pid)
	}
	require.Zero(d.t, qg.QueueIDPointerCacheLen(), "post-drain QueueIDPointerCacheLen must be 0")
	d.logf("DRAIN_OK delivered=%d expected=%d", deliveredTotal, len(expectedKeys))
}

// TestQueueReadyHubTriadFuzzerSingleNode runs an always-on fast deterministic
// multi-seed battery fuzzing a 3-partition QueueGroup wired to a tiny bounded
// ReadyHub (MaxEntries=6, MaxEntriesPerScope=2, MaxEntriesPerL1=4) with real
// crash+reopen, spills, cold GC, pauses, parks, FIFO, FinalizeOnEmpty, and
// strict No-Spin, No-Strand, and Rule #2 Post-Drain invariants.
func TestQueueReadyHubTriadFuzzerSingleNode(t *testing.T) {
	seeds := triadFuzzEnvInt("QV2_READYHUB_FUZZ_SEEDS", 16)
	steps := triadFuzzEnvInt("QV2_READYHUB_FUZZ_STEPS", 100)

	for s := range seeds {
		seed := uint64(42001 + s)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			clk := sim.NewSimClock(time.Unix(1766200000+int64(s*1000), 0))
			partIDs := []partition.PartitionID{1, 2, 3}
			h := newTriadSingleHarness(t, seed, clk, &queueengine.ReadyHubOptions{
				Clock:                    clk,
				MaxEntries:               6,
				MaxEntriesPerScope:       2,
				MaxEntriesPerL1:          4,
				OverflowProbeInterval:    2,
				RotationDispatchInterval: 2,
			}, partIDs...)

			drv := newTriadFuzzDriver(t, seed, partIDs, clk.NowMS())
			crashes := 0

			advanceFn := func(d time.Duration) { clk.Advance(d) }
			for step := range steps {
				drv.runStep(ctx, step, h.group, clk.NowMS, advanceFn, func() {
					drv.logf("step=%d CRASH_REOPEN", step)
					h.crashAndReopen()
					drv.clearVolatileProvisionalLeases()
					crashes++
				})
				if step%15 == 14 {
					require.NoError(t, h.group.ReadyHub().VerifyInvariants(),
						"step %d ReadyHub invariants\n%s", step, drv.dumpTrace())
				}
			}

			// Guarantee at least one real crash+reopen per seed even if RNG didn't hit the 2% bucket.
			if crashes == 0 {
				drv.logf("FORCED_CRASH_REOPEN")
				h.crashAndReopen()
				drv.clearVolatileProvisionalLeases()
			}

			// Mid-end No-Spin gate while all scopes are paused, then full unblock +
			// 100% No-Strand delivery + Rule #2 post-drain resource return!
			drv.assertNoSpinWhileAllBlocked(ctx, h.group, clk.NowMS())
			drv.unblockAndDrainAll(ctx, h.group, clk.NowMS, advanceFn)
		})
	}
}

// TestQueueReadyHubTriadFuzzerRF3Cluster drives a real 3-node RF3 TCP cluster
// hosting a 2-partition QueueGroup with asymmetric hot/cold tiers and a tiny
// bounded ReadyHub, combining randomized ReadyHub/QueueGroup/Partition ops with
// live RF3 primary failovers and strict Option C CompareLogicalState parity,
// No-Spin, No-Strand, and Rule #2 post-drain checks.
func TestQueueReadyHubTriadFuzzerRF3Cluster(t *testing.T) {
	rf3Seeds := 1
	if os.Getenv("QV2_READYHUB_FUZZ_SEEDS") != "" {
		rf3Seeds = min(triadFuzzEnvInt("QV2_READYHUB_FUZZ_SEEDS", 1), 6)
	}
	steps := triadFuzzEnvInt("QV2_READYHUB_FUZZ_STEPS", 55)

	for s := range rf3Seeds {
		seed := uint64(53001 + s)
		t.Run(fmt.Sprintf("rf3_seed_%d", seed), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()

			clk := newOffsetWallClock()
			tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
				numNodes:       3,
				numQueueShards: 1,
				queuePartCount: 2,
				rf:             3,
				clk:            clk,
				leaseTTL:       400 * time.Millisecond,
				mutateNodeCfg: func(nid string, cfg *NodeConfig) {
					cfg.QueueColdLogSegmentBytes = 32 << 10
					cfg.QueueColdLogSealIdleAge = 20 * time.Millisecond
					// Drive ticks deterministically from the fuzzer loop.
					cfg.QueueLeaderInterval = time.Hour
					cfg.QueueMaintInterval = time.Hour
					cfg.KVCommitPersistInterval = 20 * time.Millisecond
					// Tiny bounded ReadyHub to force whale eviction & overflow probes.
					cfg.QueueReadyHubMaxEntries = 6
					cfg.QueueReadyHubMaxEntriesPerScope = 2
					cfg.QueueReadyHubMaxEntriesPerL1 = 4
					cfg.QueueReadyHubOverflowProbeInterval = 2
					cfg.QueueReadyHubRotationDispatchInterval = 2
					switch nid {
					case "qv2n1":
						cfg.QueueDirectColdLeadMS = 5_000
						cfg.QueueArenaMaxBytes = 4 << 20
					case "qv2n2":
						cfg.QueueDirectColdLeadMS = 5_000
						cfg.QueueArenaMaxBytes = 4 << 10
					default:
						cfg.QueueDirectColdLeadMS = 1
						cfg.QueueArenaMaxBytes = 4 << 20
					}
				},
			})

			tbl := tc.coord.Table()
			sid := tbl.QueueShardIDs[0]
			pRows := tbl.PartitionsForGroup(sid)
			require.Len(t, pRows, 2)
			partIDs := []partition.PartitionID{pRows[0].PartitionID, pRows[1].PartitionID}

			curPrimary := func() (string, *QueueGroup) {
				priID := findQueueV2PrimaryNode(t, tc, sid)
				qg := tc.nodes[priID].QueueGroup(sid)
				require.NotNil(t, qg)
				return priID, qg
			}

			assertRF3Parity := func(label string) {
				t.Helper()
				priID, priQG := curPrimary()
				for _, pid := range partIDs {
					require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))
					wantSeq := priQG.partition(pid).qv2.AppliedSeq()
					waitQueueV2RF3Converged(t, ctx, tc, sid, pid, wantSeq)
					priSnap, serr := priQG.SnapshotLogicalState(ctx, pid, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
					require.NoError(t, serr, "%s primary snapshot part %d", label, pid)
					for _, nid := range tc.nodeOrder {
						if nid == priID {
							continue
						}
						folQG := tc.nodes[nid].QueueGroup(sid)
						folSnap, ferr := folQG.SnapshotLogicalState(ctx, pid, queueengine.LogicalSnapshotOpts{IncludePayloads: true})
						require.NoError(t, ferr, "%s follower %s snapshot part %d", label, nid, pid)
						diffs := queueengine.CompareLogicalState(priSnap, folSnap)
						require.Nil(t, diffs, "%s Option C parity diff primary(%s) vs follower(%s) part=%d: %v",
							label, priID, nid, pid, diffs)
					}
				}
			}

			drv := newTriadFuzzDriver(t, seed, partIDs, clk.NowMS())
			failovers := 0

			advanceRF3Wall := func(d time.Duration) {
				clk.AdvanceWall(d)
				for _, nid := range tc.nodeOrder {
					_, _ = tc.nodes[nid].SendReport(ctx)
				}
			}

			doRF3Failover := func(reason string) {
				// Ensure all 3 replicas are InSync before proposing failover.
				queueTCPWaitUntil(t, 8*time.Second, "RF3 InSync before failover", func() bool {
					for _, nid := range tc.nodeOrder {
						_, _ = tc.nodes[nid].SendReport(ctx)
					}
					sr := tc.coord.Table().Shards[sid]
					return len(sr.InSync) >= 2
				})
				oldPri, oldQG := curPrimary()
				for _, pid := range partIDs {
					require.NoError(t, oldQG.FlushPendingReplicatedContext(ctx))
					waitQueueV2RF3Converged(t, ctx, tc, sid, pid, oldQG.partition(pid).qv2.AppliedSeq())
				}
				assertRF3Parity("pre-" + reason)

				// Elect next InSync follower as the new primary.
				srBefore := tc.coord.Table().Shards[sid]
				var newPri string
				for _, peer := range srBefore.InSync {
					if peer != oldPri {
						newPri = peer
						break
					}
				}
				require.NotEmpty(t, newPri, "must have an InSync follower to promote")
				_, err := tc.coord.Propose(ctx, Command{
					Type:          CmdElectPrimary,
					ShardID:       sid,
					ExpectedEpoch: srBefore.Epoch,
					ExpectedTerm:  srBefore.Term,
					NodeID:        newPri,
					Force:         true,
				})
				require.NoError(t, err, "CmdElectPrimary -> %s", newPri)

				queueTCPWaitUntil(t, 12*time.Second, "new RF3 primary open after failover", func() bool {
					for _, nid := range tc.nodeOrder {
						_, _ = tc.nodes[nid].SendReport(ctx)
					}
					sr := tc.coord.Table().Shards[sid]
					if sr.Primary != newPri || sr.MinCommittedTerm < sr.Term {
						return false
					}
					rep := tc.nodes[newPri].Replica(sid)
					if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary {
						return false
					}
					qg := tc.nodes[newPri].QueueGroup(sid)
					if qg == nil || qg.IsFenced() || qg.Role() != queueengine.RolePrimary {
						return false
					}
					for _, pid := range partIDs {
						if p := qg.partition(pid); p == nil {
							return false
						} else if _, active := p.activePrimaryEpoch(); !active {
							return false
						}
					}
					return true
				})
				newQG := tc.nodes[newPri].QueueGroup(sid)
				require.NoError(t, newQG.SyncReadyHub(ctx))
				drv.clearVolatileProvisionalLeases()
				failovers++
				drv.logf("FAILOVER %s -> %s (total=%d)", oldPri, newPri, failovers)
				assertRF3Parity("post-" + reason)
			}

			for step := range steps {
				_, priQG := curPrimary()
				drv.runStep(ctx, step, priQG, clk.NowMS, advanceRF3Wall, func() {
					doRF3Failover(fmt.Sprintf("step_%d", step))
				})
				if step == steps/2 && failovers == 0 {
					doRF3Failover("mid")
				}
			}
			if failovers < 2 {
				doRF3Failover("end")
			}

			_, priQG := curPrimary()
			drv.assertNoSpinWhileAllBlocked(ctx, priQG, clk.NowMS())
			drv.unblockAndDrainAll(ctx, priQG, clk.NowMS, advanceRF3Wall)
			assertRF3Parity("post-drain")
		})
	}
}

// TestQueueReadyHubTriadConcurrentRaceStress races concurrent ClaimWork workers
// against concurrent PauseScope/UnpauseScope/ParkBucket/WakeGroup/Enqueue/Cancel*
// mutators on a multi-partition QueueGroup with a bounded ReadyHub under -race
// and -tags=lockrank,invariants, then verifies zero stranding and clean Rule #2
// post-drain resource return.
func TestQueueReadyHubTriadConcurrentRaceStress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	partIDs := []partition.PartitionID{1, 2}
	h := newTriadSingleHarness(t, 64001, clk, &queueengine.ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               8,
		MaxEntriesPerScope:       2,
		MaxEntriesPerL1:          4,
		OverflowProbeInterval:    2,
		RotationDispatchInterval: 2,
	}, partIDs...)
	g := h.group

	var ptrs []stqueue.PointerKey
	ptrOwner := make(map[stqueue.PointerKey]partition.PartitionID)
	for i := uint64(1); i <= 10; i++ {
		l4 := (i-1)%6 + 1
		p := triadMakePtr((i-1)%3+1, (i-1)%3+1, (i-1)%4+1, l4, i)
		ptrs = append(ptrs, p)
		ptrOwner[p] = partIDs[int((l4-1)%uint64(len(partIDs)))]
	}
	var groups [][16]byte
	for i := uint64(1); i <= 6; i++ {
		groups = append(groups, triadScope16(0x6400, i))
	}

	var (
		stopFlag     atomic.Bool
		enqueued     atomic.Int64
		claimedAcked atomic.Int64
		wg           sync.WaitGroup
		pauseVerMu   sync.Mutex
		pauseVer     = make(map[triadScopeKey]uint64)
	)
	nextPauseVer := func(sk triadScopeKey) uint64 {
		pauseVerMu.Lock()
		pauseVer[sk]++
		v := pauseVer[sk]
		pauseVerMu.Unlock()
		return v
	}

	// 4 concurrent ClaimWork / ClaimWorkAnyPartition workers.
	for w := range 4 {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(7000+workerID), uint64(8000+workerID)))
			clientID := fmt.Sprintf("race-w-%d", workerID)
			for !stopFlag.Load() {
				prov := r.IntN(2) == 0
				pid, resp, err := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
					MaxItems:    2,
					Provisional: prov,
					LeaseTTLMS:  5_000,
					ClientID:    clientID,
				})
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					continue
				}
				if len(resp.Items) == 0 {
					time.Sleep(time.Millisecond)
					continue
				}
				for _, it := range resp.Items {
					if it.Provisional {
						if r.IntN(4) == 0 {
							_ = g.UnclaimAndPark(ctx, pid, 1, stqueue.UnclaimAndParkReq{
								Pointer: it.Pointer,
								Items: []stqueue.AckLeaseReq{{
									ItemIDHash:   it.ItemIDHash,
									LeaseToken:   it.LeaseToken,
									LogicalToken: it.LogicalToken,
									ClientID:     clientID,
								}},
							})
							continue
						}
						if _, _, cerr := g.ConfirmLeaseLogicalWire(ctx, pid, 1, it.ItemIDHash, it.LeaseToken, it.LogicalToken, 5_000, clientID); cerr != nil {
							continue
						}
					}
					if r.IntN(5) == 0 {
						_, _ = g.RequeueLogicalWire(ctx, pid, 1, stqueue.RequeueReq{
							ItemIDHash: it.ItemIDHash,
							NewAtMS:    clk.NowMS() + int64(r.IntN(2_000)),
							ClientID:   clientID,
						}, it.LeaseToken, it.LogicalToken)
						continue
					}
					if _, aerr := g.AckLeaseLogicalWire(ctx, pid, 1, it.ItemIDHash, it.LeaseToken, it.LogicalToken, clientID, 0); aerr == nil {
						claimedAcked.Add(1)
					}
				}
			}
		}(w)
	}

	// 2 concurrent Enqueue + Cancel mutators.
	for m := range 2 {
		wg.Add(1)
		go func(mutID int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(9000+mutID), uint64(10000+mutID)))
			for i := range 90 {
				ptr := ptrs[r.IntN(len(ptrs))]
				pid := ptrOwner[ptr]
				gid := groups[r.IntN(len(groups))]
				atMS := clk.NowMS()
				if r.IntN(3) == 0 {
					atMS += 8_000 // direct cold
				}
				_, err := g.Enqueue(ctx, pid, 1, stqueue.EnqueueReq{
					Pointer:         ptr,
					ItemID:          fmt.Appendf(nil, "race-%d-%d", mutID, i),
					GroupID:         gid,
					AtMS:            atMS,
					Sequential:      ptr.KeyHash%4 == 0,
					FinalizeOnEmpty: ptr.KeyHash%4 != 0 && r.IntN(8) == 0,
					Payload:         triadMakePayload(64001, uint64(mutID*1000+i), 1024),
				})
				if err == nil {
					enqueued.Add(1)
				}
				if i%17 == 0 {
					_ = g.CancelGroup(ctx, pid, 1, stqueue.CancelGroupReq{GroupID: gid})
				}
				if i%23 == 0 {
					_ = g.BulkCancel(ctx, pid, 1, stqueue.BulkCancelReq{
						GroupScope: ptr.Scope.L4,
						StartMS:    clk.NowMS() - 5_000,
						EndMS:      clk.NowMS() + 1_000,
					})
				}
				if i%29 == 0 {
					_ = g.CancelPointer(ctx, pid, 1, ptr)
				}
			}
		}(m)
	}

	// 1 concurrent PauseScope / UnpauseScope / ParkBucket / WakeGroup / Spill / Scavenge mutator.
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := rand.New(rand.NewPCG(64001, 64002))
		for i := range 80 {
			ptr := ptrs[r.IntN(len(ptrs))]
			pid := ptrOwner[ptr]
			switch r.IntN(6) {
			case 0:
				lvl := uint8(1 + r.IntN(4))
				var sid [16]byte
				switch lvl {
				case stqueue.ScopeLevelL1:
					sid = ptr.Scope.L1
				case stqueue.ScopeLevelL2:
					sid = ptr.Scope.L2
				case stqueue.ScopeLevelL3:
					sid = ptr.Scope.L3
				default:
					sid = ptr.Scope.L4
				}
				sk := triadScopeKey{pid, lvl, sid}
				_ = g.PauseScope(ctx, pid, 1, stqueue.PauseScopeReq{Level: lvl, ScopeID: sid, Version: nextPauseVer(sk)})
				_ = g.UnpauseScope(ctx, pid, 1, stqueue.PauseScopeReq{Level: lvl, ScopeID: sid, Version: nextPauseVer(sk)})
			case 1:
				_ = g.ParkBucket(ctx, pid, 1, stqueue.ParkBucketReq{Pointer: ptr, WakeAtMS: clk.NowMS() + 200 + int64(r.IntN(1800))})
			case 2:
				_ = g.WakeGroup(ctx, pid, 1, stqueue.WakeGroupReq{GroupScope: ptr.Scope.L4})
			case 3:
				if part := g.partition(pid); part != nil && part.qv2 != nil {
					part.qv2.TryReclaimBytes(32 << 10)
				}
				_, _ = g.PromoteDueColdPointers(ctx, clk.NowMS())
			case 4:
				_, _, _, _ = g.RunPartitionLeaderMaint(ctx, pid, 1, clk.NowMS(), stqueue.ScavengeReq{MaxItems: 32}, 64)
			default:
				_, _ = g.Scavenge(ctx, pid, 1, stqueue.ScavengeReq{MaxItems: 32})
			}
			if i%10 == 0 {
				clk.Advance(500 * time.Millisecond)
			}
		}
		stopFlag.Store(true)
	}()

	wg.Wait()
	require.Greater(t, enqueued.Load(), int64(0))
	require.NoError(t, g.ReadyHub().VerifyInvariants())

	// Unpause all scopes, wake all buckets, advance clock past everything, scavenge,
	// and assert 100% drain with zero stranded items & clean Rule #2 resource return!
	for _, pid := range partIDs {
		for _, ptr := range ptrs {
			for _, pair := range []struct {
				lvl uint8
				id  [16]byte
			}{
				{stqueue.ScopeLevelL1, ptr.Scope.L1},
				{stqueue.ScopeLevelL2, ptr.Scope.L2},
				{stqueue.ScopeLevelL3, ptr.Scope.L3},
				{stqueue.ScopeLevelL4, ptr.Scope.L4},
			} {
				sk := triadScopeKey{pid, pair.lvl, pair.id}
				require.NoError(t, g.UnpauseScope(ctx, pid, 1, stqueue.PauseScopeReq{
					Level: pair.lvl, ScopeID: pair.id, Version: nextPauseVer(sk),
				}))
			}
			require.NoError(t, g.WakeGroup(ctx, pid, 1, stqueue.WakeGroupReq{GroupScope: ptr.Scope.L4}))
		}
	}

	clk.Advance(120 * time.Second)
	for _, pid := range partIDs {
		for range 8 {
			sc, err := g.Scavenge(ctx, pid, 1, stqueue.ScavengeReq{MaxItems: 256})
			require.NoError(t, err)
			if sc.Requeued == 0 && sc.DroppedCanceled == 0 && sc.ScavengeDropped == 0 {
				break
			}
		}
	}
	_, err := g.FlushColdPendingSST(ctx)
	require.NoError(t, err)
	_, err = g.PromoteDueColdPointers(ctx, clk.NowMS())
	require.NoError(t, err)

	for iter := range 1000 {
		pid, resp, cerr := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
			MaxItems:   8,
			LeaseTTLMS: 30_000,
			ClientID:   "race-drain",
		})
		require.NoError(t, cerr, "race drain iter %d", iter)
		if len(resp.Items) == 0 {
			promoted, perr := g.PromoteDueColdPointers(ctx, clk.NowMS())
			require.NoError(t, perr)
			if promoted > 0 {
				continue
			}
			break
		}
		for _, it := range resp.Items {
			_, aerr := g.AckLeaseLogicalWire(ctx, pid, 1, it.ItemIDHash, it.LeaseToken, it.LogicalToken, "race-drain", 0)
			require.NoError(t, aerr)
		}
	}

	_, err = g.FlushColdPendingSST(ctx)
	require.NoError(t, err)
	_, err = g.Checkpoint(ctx)
	require.NoError(t, err)
	_, err = g.RunColdGC(ctx, 0)
	require.NoError(t, err)
	_, err = g.Checkpoint(ctx)
	require.NoError(t, err)
	_, err = g.RunColdGC(ctx, 0)
	require.NoError(t, err)

	clk.Advance(time.Second)
	g.ReadyHub().ReleaseExpiredDeferrals(clk.NowMS())
	_, empty, err := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{MaxItems: 8, ClientID: "race-drain-final"})
	require.NoError(t, err)
	require.Empty(t, empty.Items)

	require.Equal(t, 0, g.ReadyHub().Len())
	require.False(t, g.ReadyHub().HasDeferrals())
	require.NoError(t, g.ReadyHub().VerifyInvariants())
	for _, pid := range partIDs {
		part := g.partition(pid)
		st := part.qv2.Stats()
		require.Zero(t, st.HotItems)
		require.Zero(t, st.ColdItems)
		require.Zero(t, st.InProgItems)
		require.Zero(t, st.ProvisionalItems)
		require.Zero(t, part.qv2.PendingCutSize())
	}
	require.Zero(t, g.QueueIDPointerCacheLen())
}

// TestQueueReadyHubMidClaimConcurrentMutationFuzzer closes the blind spot that
// sequential single-goroutine triad fuzzers and end-only-drain concurrent tests
// miss: mid-RPC concurrent mutations arriving between ClaimBatch and
// reconcileHubAfterClaim (both normal snapVer > 0 ReadyHub selection AND real
// 2-partition siblingBusy snapVer == 0 direct selection), checked immediately
// against a strict busy-ReadyHub ordering oracle (32 newer competing jobs).
func TestQueueReadyHubMidClaimConcurrentMutationFuzzer(t *testing.T) {
	seeds := triadFuzzEnvInt("STATESTORE_MIDCLAIM_FUZZ_SEEDS", 16)
	stepsPerSeed := triadFuzzEnvInt("STATESTORE_MIDCLAIM_FUZZ_STEPS", 16)

	for s := range seeds {
		seed := uint64(68001 + s)
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			rng := rand.New(rand.NewPCG(seed, seed^0x5a5a5a5a))
			clk := sim.NewSimClock(time.Unix(1766390000+int64(s*1000), 0))
			const (
				part1 = partition.PartitionID(1)
				part2 = partition.PartitionID(2)
				epoch = partition.OwnershipEpoch(1)
			)
			h := newTriadSingleHarness(t, seed, clk, &queueengine.ReadyHubOptions{
				Clock:              clk,
				MaxEntries:         128,
				MaxEntriesPerScope: 128,
			}, part1, part2)
			g := h.group

			var itemSeq uint64
			var pauseVer uint64

			for step := range stepsPerSeed {
				t0 := clk.NowMS()
				useDirectPick := rng.IntN(2) == 0
				provisional := rng.IntN(2) == 0
				addFuture := rng.IntN(2) == 0
				sequential := rng.IntN(4) == 0 // 25% FIFO, 75% non-FIFO
				midMut := rng.IntN(6)          // 0=EnqueueDue, 1=ParkBucket, 2=PauseScope, 3=CancelPointer, 4=None, 5=Pause+StaleEvict+Unpause+EnqueueDue

				ptrA := triadMakePtr(1, 1, uint64(step+1), uint64(step+1), 1)
				ptrSib := triadMakePtr(99, 99, uint64(step+1), 99, 1)

				// Keep 32 newer competing pointers resident in ReadyHub on part1.
				compPtrs := make([]stqueue.PointerKey, 32)
				for i := range 32 {
					cp := triadMakePtr(50, uint64(step+1), 50, uint64(i+1), 1)
					compPtrs[i] = cp
					itemSeq++
					_, err := g.Enqueue(ctx, part1, epoch, stqueue.EnqueueReq{
						Pointer: cp,
						ItemID:  []byte(fmt.Sprintf("comp-%d-%d-%d", seed, step, itemSeq)),
						GroupID: triadScope16(0x6800, itemSeq),
						AtMS:    t0 + 500 + int64(i),
						Payload: triadMakePayload(seed, itemSeq, 48),
					})
					require.NoError(t, err)
				}

				if useDirectPick {
					// Earlier item on part2 forces siblingBusy -> real directPick (snapVer == 0).
					itemSeq++
					_, err := g.Enqueue(ctx, part2, epoch, stqueue.EnqueueReq{
						Pointer: ptrSib,
						ItemID:  []byte(fmt.Sprintf("sib-%d-%d-%d", seed, step, itemSeq)),
						GroupID: triadScope16(0x6899, itemSeq),
						AtMS:    t0 - 1_000,
						Payload: triadMakePayload(seed, itemSeq, 48),
					})
					require.NoError(t, err)
				}

				itemSeq++
				e1, err := g.Enqueue(ctx, part1, epoch, stqueue.EnqueueReq{
					Pointer:    ptrA,
					ItemID:     []byte(fmt.Sprintf("a1-%d-%d-%d", seed, step, itemSeq)),
					GroupID:    triadScope16(0x6810, itemSeq),
					AtMS:       t0,
					Sequential: sequential,
					Payload:    triadMakePayload(seed, itemSeq, 48),
				})
				require.NoError(t, err)

				if addFuture {
					itemSeq++
					_, err := g.Enqueue(ctx, part1, epoch, stqueue.EnqueueReq{
						Pointer:    ptrA,
						ItemID:     []byte(fmt.Sprintf("af-%d-%d-%d", seed, step, itemSeq)),
						GroupID:    triadScope16(0x6810, itemSeq),
						AtMS:       t0 + 60_000,
						Sequential: sequential,
						Payload:    triadMakePayload(seed, itemSeq, 48),
					})
					require.NoError(t, err)
				}

				var (
					e2           queueengine.EnqueueResp
					injectedDue  bool
					blockedAfter bool
					staleSnap    []stqueue.ReadyEvent
					staleEvict   stqueue.ReadyEvent
					hasStaleEv   bool
				)
				// Occasionally capture a pre-mutation ReadyPointers snapshot to
				// replay AFTER ClaimWorkVerified + mid-claim Enqueue (exercising
				// SyncReadyHub / UnpauseScope / SetScopePriority snapshot races).
				if rng.IntN(2) == 0 {
					staleSnap = g.partition(part1).qv2.ReadyPointers()
				}
				cl1, err := g.ClaimWorkVerified(ctx, part1, epoch, stqueue.ClaimWorkReq{
					MaxItems:    1,
					Provisional: provisional,
					LeaseTTLMS:  10_000,
					ClientID:    "w-midfuzz-1",
				}, func() error {
					switch midMut {
					case 0: // Concurrent Enqueue of immediate due item A-2 at t0+1
						itemSeq++
						var eErr error
						e2, eErr = g.Enqueue(ctx, part1, epoch, stqueue.EnqueueReq{
							Pointer:    ptrA,
							ItemID:     []byte(fmt.Sprintf("a2-%d-%d-%d", seed, step, itemSeq)),
							GroupID:    triadScope16(0x6810, itemSeq),
							AtMS:       t0 + 1,
							Sequential: sequential,
							Payload:    triadMakePayload(seed, itemSeq, 48),
						})
						if eErr == nil {
							injectedDue = true
						}
						return eErr
					case 1: // Concurrent ParkBucket
						blockedAfter = true
						return g.ParkBucket(ctx, part1, epoch, stqueue.ParkBucketReq{Pointer: ptrA, TTLMS: 30_000})
					case 2: // Concurrent PauseScope
						blockedAfter = true
						pauseVer++
						return g.PauseScope(ctx, part1, epoch, stqueue.PauseScopeReq{
							Level: stqueue.ScopeLevelL4, ScopeID: ptrA.Scope.L4, Version: pauseVer,
						})
					case 3: // Concurrent CancelPointer
						blockedAfter = true
						return g.CancelPointer(ctx, part1, epoch, ptrA)
					case 5: // Pause -> capture stale evict -> Unpause + Enqueue due item
						pauseVer++
						if err := g.PauseScope(ctx, part1, epoch, stqueue.PauseScopeReq{
							Level: stqueue.ScopeLevelL4, ScopeID: ptrA.Scope.L4, Version: pauseVer,
						}); err != nil {
							return err
						}
						staleEvict, hasStaleEv = g.partition(part1).qv2.PointerReadinessEvent(ptrA)
						pauseVer++
						if err := g.UnpauseScope(ctx, part1, epoch, stqueue.PauseScopeReq{
							Level: stqueue.ScopeLevelL4, ScopeID: ptrA.Scope.L4, Version: pauseVer,
						}); err != nil {
							return err
						}
						itemSeq++
						var eErr error
						e2, eErr = g.Enqueue(ctx, part1, epoch, stqueue.EnqueueReq{
							Pointer:    ptrA,
							ItemID:     []byte(fmt.Sprintf("a2-%d-%d-%d", seed, step, itemSeq)),
							GroupID:    triadScope16(0x6810, itemSeq),
							AtMS:       t0 + 1,
							Sequential: sequential,
							Payload:    triadMakePayload(seed, itemSeq, 48),
						})
						if eErr == nil {
							injectedDue = true
						}
						return eErr
					default:
						return nil
					}
				})
				require.NoError(t, err, "seed=%d step=%d direct=%v prov=%v future=%v seq=%v midMut=%d",
					seed, step, useDirectPick, provisional, addFuture, sequential, midMut)
				require.Len(t, cl1.Items, 1)
				require.Equal(t, e1.ItemKey, cl1.Items[0].ItemIDHash)
				// Replay any delayed stale snapshots after the concurrent mutation
				// across ALL paths (OnReadyEvent, SeedColdReady, and delayed Pause
				// eviction) to prove neither stale readiness nor pre-deletion
				// snapshots can starve newly enqueued work or resurrect removed pointers.
				if injectedDue && !sequential {
					if hasStaleEv {
						g.ReadyHub().OnReadyEvent(staleEvict)
					}
					for _, ev := range staleSnap {
						if ev.Pointer == ptrA {
							g.ReadyHub().OnReadyEvent(ev)
							g.ReadyHub().SeedColdReady([]stqueue.ReadyEvent{ev})
						}
					}
				} else if blockedAfter && len(staleSnap) > 0 {
					for _, ev := range staleSnap {
						if ev.Pointer == ptrA {
							g.ReadyHub().OnReadyEvent(ev)
							g.ReadyHub().SeedColdReady([]stqueue.ReadyEvent{ev})
						}
					}
				}
				require.NoError(t, g.ReadyHub().VerifyInvariants())

				// Remove sibling trigger so next ClaimWork(part1) tests ReadyHub ordering directly.
				if useDirectPick {
					require.NoError(t, g.CancelPointer(ctx, part2, epoch, ptrSib))
				}

				clk.Advance(10 * time.Millisecond)

				// Immediate busy-ReadyHub ordering oracle:
				// - If a due Enqueue raced on a non-FIFO pointer, A-2 MUST be delivered
				//   IMMEDIATELY ahead of all 32 newer competing jobs!
				// - If FIFO and A-1 is still leased (provisional or confirmed), A-2 must
				//   stay head-locked until A-1 finishes (never delivered early).
				// - If Park/Pause/Cancel raced, ptrA must NOT be delivered ahead of competing jobs.
				if injectedDue && !sequential {
					require.False(t, g.ReadyHub().IsAwaitingConfirm(ptrA),
						"seed=%d step=%d direct=%v prov=%v future=%v: non-FIFO ptrA must not be AwaitingConfirm after concurrent Enqueue",
						seed, step, useDirectPick, provisional, addFuture)
					cl2, err := g.ClaimWork(ctx, part1, epoch, stqueue.ClaimWorkReq{
						MaxItems:   1,
						LeaseTTLMS: 10_000,
						ClientID:   "w-midfuzz-2",
					})
					require.NoError(t, err)
					require.Len(t, cl2.Items, 1)
					require.Equal(t, e2.ItemKey, cl2.Items[0].ItemIDHash,
						"seed=%d step=%d direct=%v prov=%v future=%v: newly enqueued A-2 was passed by competing newer jobs!",
						seed, step, useDirectPick, provisional, addFuture)
				} else if blockedAfter {
					cl2, err := g.ClaimWork(ctx, part1, epoch, stqueue.ClaimWorkReq{
						MaxItems:   1,
						LeaseTTLMS: 10_000,
						ClientID:   "w-midfuzz-2",
					})
					require.NoError(t, err)
					if len(cl2.Items) > 0 {
						require.NotEqual(t, ptrA, cl2.Pointer,
							"seed=%d step=%d midMut=%d: blocked ptrA must not be resurrected as claimable", seed, step, midMut)
					}
				}

				// Clean up step pointers and advance clock cleanly for next iteration.
				if midMut == 2 {
					pauseVer++
					require.NoError(t, g.UnpauseScope(ctx, part1, epoch, stqueue.PauseScopeReq{
						Level: stqueue.ScopeLevelL4, ScopeID: ptrA.Scope.L4, Version: pauseVer,
					}))
				}
				require.NoError(t, g.CancelPointer(ctx, part1, epoch, ptrA))
				for _, cp := range compPtrs {
					require.NoError(t, g.CancelPointer(ctx, part1, epoch, cp))
				}
				clk.Advance(15 * time.Second)
				_, _, _, _ = g.RunPartitionLeaderMaint(ctx, part1, epoch, clk.NowMS(), stqueue.ScavengeReq{MaxItems: 256}, 256)
				g.ReadyHub().ReleaseExpiredDeferrals(clk.NowMS())
			}

			require.Equal(t, 0, g.ReadyHub().Len())
			require.NoError(t, g.ReadyHub().VerifyInvariants())
		})
	}
}
