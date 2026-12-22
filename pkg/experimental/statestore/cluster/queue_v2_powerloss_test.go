package cluster

import (
	"bytes"
	"context"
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

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// powerLossNodeDisk backs every persistent layer of one RF3 cluster node with
// crashable filesystems (WAL SimFS, per-partition coldlog SimFS, per-shard
// MetaFS/catchupFS SimFS, and Pebble CrashableMemFS) so all 3 replicas can
// experience linearizable simultaneous power loss.
type powerLossNodeDisk struct {
	walFS  *sim.SimFS
	mu     sync.Mutex
	frozen bool
	cold   map[string]*sim.SimFS
	meta   map[uint32]*sim.SimFS
	catch  map[uint32]*sim.SimFS
	seed   uint64
}

func newPowerLossNodeDisk(seed uint64) *powerLossNodeDisk {
	return &powerLossNodeDisk{
		walFS: sim.NewSimFS(sim.NewRand(seed)),
		cold:  make(map[string]*sim.SimFS),
		meta:  make(map[uint32]*sim.SimFS),
		catch: make(map[uint32]*sim.SimFS),
		seed:  seed * 1009,
	}
}

func (d *powerLossNodeDisk) shardFSFactory(shardID uint32, _ ShardKind) (coldFS, auxFS, catchupFS sys.FileStore, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	mfs := d.meta[shardID]
	if mfs == nil {
		d.seed++
		mfs = sim.NewSimFS(sim.NewRand(d.seed))
		if d.frozen {
			mfs.InjectPermanentWriteError(syscall.EIO)
			mfs.InjectPermanentSyncError(syscall.EIO)
		}
		d.meta[shardID] = mfs
	}
	cfs := d.catch[shardID]
	if cfs == nil {
		d.seed++
		cfs = sim.NewSimFS(sim.NewRand(d.seed))
		if d.frozen {
			cfs.InjectPermanentWriteError(syscall.EIO)
			cfs.InjectPermanentSyncError(syscall.EIO)
		}
		d.catch[shardID] = cfs
	}
	return mfs, nil, cfs, nil
}

func (d *powerLossNodeDisk) coldFSFactory(group uint32) (func(partition.PartitionID) (sys.FileStore, error), func(partition.PartitionID) error) {
	return func(p partition.PartitionID) (sys.FileStore, error) {
			d.mu.Lock()
			defer d.mu.Unlock()
			key := fmt.Sprintf("%d/%d", group, p)
			fs := d.cold[key]
			if fs == nil {
				d.seed++
				fs = sim.NewSimFS(sim.NewRand(d.seed))
				if d.frozen {
					fs.InjectPermanentWriteError(syscall.EIO)
					fs.InjectPermanentSyncError(syscall.EIO)
				}
				d.cold[key] = fs
			}
			return fs, nil
		}, func(p partition.PartitionID) error {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.frozen {
				return syscall.EIO
			}
			delete(d.cold, fmt.Sprintf("%d/%d", group, p))
			return nil
		}
}

// crashAndFreeze executes a linearizable power loss on every SimFS of this
// node and injects permanent EIO faults so subsequent Node.Close() teardown
// cannot persist any post-crash writes before reopen clears the faults.
func (d *powerLossNodeDisk) crashAndFreeze(mode sim.PowerLossMode) {
	freeze := func(fs *sim.SimFS) {
		fs.Crash(mode)
		fs.InjectPermanentWriteError(syscall.EIO)
		fs.InjectPermanentSyncError(syscall.EIO)
	}
	freeze(d.walFS)
	d.mu.Lock()
	d.frozen = true
	for _, fs := range d.cold {
		freeze(fs)
	}
	for _, fs := range d.meta {
		freeze(fs)
	}
	for _, fs := range d.catch {
		freeze(fs)
	}
	d.mu.Unlock()
}

func (d *powerLossNodeDisk) clearFaults() {
	d.walFS.ClearFaults()
	d.mu.Lock()
	d.frozen = false
	for _, fs := range d.cold {
		fs.ClearFaults()
	}
	for _, fs := range d.meta {
		fs.ClearFaults()
	}
	for _, fs := range d.catch {
		fs.ClearFaults()
	}
	d.mu.Unlock()
}

type powerLossModelItem struct {
	id          string
	ptrIdx      int
	groupID     [16]byte
	createdAtMS int64
	dueMS       int64
	acked       bool
	canceled    bool
}

func powerLossULIDTimestampMS(g [16]byte) int64 {
	return int64(uint64(g[0])<<40 | uint64(g[1])<<32 | uint64(g[2])<<24 | uint64(g[3])<<16 | uint64(g[4])<<8 | uint64(g[5]))
}

func powerLossEncodePayload(id string, size int) []byte {
	payload := make([]byte, max(len(id)+1, size))
	copy(payload, id)
	return payload
}

func powerLossParseJobID(payload []byte) string {
	if idx := bytes.IndexByte(payload, 0); idx >= 0 {
		return string(payload[:idx])
	}
	return string(payload)
}

// TestQueueV2ClusterSimultaneousPowerLoss (S-Fuzz-6) kills ALL 3 RF3 replicas
// simultaneously under PowerLossDropAll and PowerLossReorderSubset across
// adversarial workload boundaries (hot+cold spills, claims, requeues, acks,
// active leases, CancelGroup, windowed BulkCancel, checkpoints, WAL reclaim),
// and asserts zero lost quorum-committed jobs, no empty-replica election (A14)
// or mutual wipe (A1/A2), and exact 3-replica convergence & post-drain return.
func TestQueueV2ClusterSimultaneousPowerLoss(t *testing.T) {
	seeds := 3
	if v := os.Getenv("QV2_POWERLOSS_SEEDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			seeds = n
		}
	}
	rounds := 3
	if v := os.Getenv("QV2_POWERLOSS_ROUNDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rounds = n
		}
	}

	modes := []struct {
		name              string
		simMode           sim.PowerLossMode
		pebbleUnsyncedPct int
		seedCount         int
		roundCount        int
	}{
		{
			name:              "PowerLossDropAll",
			simMode:           sim.PowerLossDropAll,
			pebbleUnsyncedPct: 0,
			seedCount:         seeds,
			roundCount:        rounds,
		},
		{
			name:              "PowerLossReorderSubset",
			simMode:           sim.PowerLossReorderSubset,
			pebbleUnsyncedPct: 50,
			seedCount:         max(1, seeds-1),
			roundCount:        max(2, rounds-1),
		},
	}

	for _, mc := range modes {
		t.Run(mc.name, func(t *testing.T) {
			for seedIdx := range mc.seedCount {
				seed := uint64(0x5F026000 + seedIdx*97 + int(mc.simMode)*13)
				t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
					runSimultaneousPowerLossSeed(t, seed, mc.simMode, mc.pebbleUnsyncedPct, mc.roundCount)
				})
			}
		})
	}
}

func runSimultaneousPowerLossSeed(t *testing.T, seed uint64, mode sim.PowerLossMode, pebbleUnsyncedPct, rounds int) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	rng := rand.New(rand.NewPCG(seed, seed^0xA5A55A5A))
	clk := newOffsetWallClock()
	disks := make(map[string]*powerLossNodeDisk, 3)

	cc := newQV2CrashClusterSized(t, clk, 3, 1, func(id string, cfg *NodeConfig) {
		d := disks[id]
		if d == nil {
			d = newPowerLossNodeDisk(seed + uint64(len(disks)+1)*31)
			disks[id] = d
		}
		cfg.WALFS = d.walFS
		cfg.ShardFSFactory = d.shardFSFactory
		cfg.queueColdLogFS = d.coldFSFactory
		// Small arena & segment sizes guarantee every round exercises hot arena,
		// coldlog spill/seal, and Pebble cold index SST ingest.
		cfg.QueueArenaMaxBytes = 128 << 10
		cfg.QueueColdLogSegmentBytes = 32 << 10
		cfg.QueueDirectColdLeadMS = 45_000
	})
	cc.ctrl.Start(cc.ctx)
	t.Cleanup(cc.ctrl.Stop)

	tbl := cc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	scope0 := findQueueGroupForShard(t, tbl, sid, uint64(0x7000+seed))
	scope1 := findQueueGroupForShard(t, tbl, sid, uint64(0x8000+seed))
	scope2 := findQueueGroupForShard(t, tbl, sid, uint64(0x9000+seed))
	ptrs := []stqueue.PointerKey{
		makeQueuePointerForGroup(scope0, 1, 101),
		makeQueuePointerForGroup(scope1, 1, 102),
		makeQueuePointerForGroup(scope2, 1, 103),
	}

	items := make(map[string]*powerLossModelItem)
	nextJobID := 0
	var maxDueMS int64 = clk.NowMS()

	// simultaneousPowerLoss kills all 3 RF3 replicas at the exact same instant
	// without any pre-crash flush, checkpoint, or graceful shutdown.
	simultaneousPowerLoss := func(round int) {
		t.Helper()
		prevMinCommittedTerm := cc.coord.Table().Shards[sid].MinCommittedTerm

		// 1. Freeze RPCs, capture crashed Pebble clones, and crash+freeze all SimFS layers
		//    across ALL 3 replicas simultaneously before calling Node.Close().
		crashedPebble := make(map[string]*vfs.MemFS, 3)
		closedNodes := make(map[string]*Node, 3)
		gates := make(map[string]*nodeRPCGate, 3)
		for _, id := range cc.nodeOrder {
			cc.handlerMu.Lock()
			delete(cc.handlers, id)
			gates[id] = cc.rpcGates[id]
			delete(cc.rpcGates, id)
			cc.handlerMu.Unlock()
			if gates[id] != nil {
				gates[id].closeAndCancel()
			}

			cc.closedMu.Lock()
			closedNodes[id] = cc.nodes[id]
			cc.nodes[id] = nil
			cc.closedNodes[id] = true
			wrapper := cc.pebbleWrappers[id]
			delete(cc.pebbleWrappers, id)
			cc.closedMu.Unlock()

			// Crash and freeze all SimFS layers first, then capture an isolated
			// CrashClone of Pebble. Leave wrapper.frozen=false so the discarded
			// old Pebble instance can finish Node.Close() without Pebble calling
			// Logger.Fatalf("MANIFEST flush/sync failed: EIO") -> os.Exit(1);
			// crashedPebble[id] is an independent deep clone untouched by Close().
			disks[id].crashAndFreeze(mode)
			if wrapper != nil {
				wrapper.mu.Lock()
				crashedPebble[id] = wrapper.inner.CrashClone(vfs.CrashCloneCfg{
					UnsyncedDataPercent: pebbleUnsyncedPct,
					RNG:                 rng,
				})
				wrapper.mu.Unlock()
			} else {
				crashedPebble[id] = cc.pebbleFS[id].CrashClone(vfs.CrashCloneCfg{
					UnsyncedDataPercent: pebbleUnsyncedPct,
					RNG:                 rng,
				})
			}
		}

		// 2. Tear down all 3 old Node processes (cannot persist to frozen FS).
		for _, id := range cc.nodeOrder {
			if closedNodes[id] != nil {
				_ = closedNodes[id].Close()
			}
			if gates[id] != nil {
				gates[id].wg.Wait()
			}
			cc.pebbleFS[id] = crashedPebble[id]
			disks[id].clearFaults()
		}

		// 3. Reopen all 3 replicas simultaneously on the power-lost disks.
		for _, id := range cc.nodeOrder {
			cc.reopenNode(id)
		}
		cc.waitAllOpenAndSynced(25 * time.Second)

		// 4. Assert no empty-replica election (A14) and no mutual wipe (A1/A2).
		afterTbl := cc.coord.Table()
		sr, ok := afterTbl.Shard(sid)
		require.True(t, ok, "round %d: shard missing after simultaneous power loss", round)
		require.GreaterOrEqual(t, sr.MinCommittedTerm, prevMinCommittedTerm,
			"round %d: MinCommittedTerm regressed after simultaneous power loss", round)
		require.Len(t, sr.InSync, 3, "round %d: expected RF=3 InSync convergence", round)

		priNode := cc.nodes[sr.Primary]
		require.NotNil(t, priNode)
		walTerm, walLSN, _ := priNode.Replica(sid).durableWALState()
		require.Greater(t, walTerm, uint64(0), "round %d: primary elected with empty WAL term (A14)", round)
		require.Greater(t, walLSN, uint64(0), "round %d: primary elected with empty WAL LSN (A14)", round)

		for _, id := range cc.nodeOrder {
			qg := cc.nodes[id].QueueGroup(sid)
			require.NotNil(t, qg)
			require.NoError(t, qg.UnhealthyError(), "round %d: replica %s unhealthy after recovery", round, id)
		}
	}

	for round := range rounds {
		nowMS := clk.NowMS()
		runGroupA := qv2MakeULIDGroup(nowMS-30_000, uint64(round*10+1))
		runGroupB := qv2MakeULIDGroup(nowMS-20_000, uint64(round*10+2))
		runGroupCancel := qv2MakeULIDGroup(nowMS-10_000, uint64(round*10+3))
		windowedGroup := qv2MakeULIDGroup(nowMS-5_000, uint64(round*10+4))

		// Enqueue a realistic mix of immediate hot jobs, cold-spilled future jobs,
		// CancelGroup-targeted jobs, and windowed-BulkCancel-targeted jobs.
		enqueueOne := func(ptrIdx int, gid [16]byte, dueMS int64, payloadSize int) {
			id := fmt.Sprintf("pl-%02d-%04d", round, nextJobID)
			nextJobID++
			payload := powerLossEncodePayload(id, payloadSize)
			_, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptrs[ptrIdx],
				ItemID:  []byte(id),
				GroupID: gid,
				AtMS:    dueMS,
				Payload: payload,
			})
			require.NoError(t, err, "round %d enqueue %s", round, id)
			if dueMS > maxDueMS {
				maxDueMS = dueMS
			}
			items[id] = &powerLossModelItem{
				id:          id,
				ptrIdx:      ptrIdx,
				groupID:     gid,
				createdAtMS: powerLossULIDTimestampMS(gid),
				dueMS:       dueMS,
			}
		}

		// Batch enqueue hot + cold jobs on ptr 0 and ptr 1.
		for range 8 {
			enqueueOne(0, runGroupA, nowMS-1000, 1200+rng.IntN(800))        // due hot
			enqueueOne(1, runGroupB, nowMS+120_000, 1400+rng.IntN(800))     // direct-to-cold
			enqueueOne(2, runGroupCancel, nowMS+90_000, 1024+rng.IntN(512)) // to be canceled via CancelGroup
		}
		// Enqueue batch into ptr 0 for windowed BulkCancel testing (timestamps inside window vs after).
		var batchReqs []stqueue.EnqueueReq
		var batchIDs []string
		for i := range 6 {
			id := fmt.Sprintf("pl-%02d-%04d", round, nextJobID)
			nextJobID++
			gid := windowedGroup
			if i >= 3 {
				gid = qv2MakeULIDGroup(nowMS+50_000, uint64(round*100+i))
			}
			due := nowMS + 100_000
			payload := powerLossEncodePayload(id, 1300)
			batchReqs = append(batchReqs, stqueue.EnqueueReq{
				Pointer: ptrs[0],
				ItemID:  []byte(id),
				GroupID: gid,
				AtMS:    due,
				Payload: payload,
			})
			batchIDs = append(batchIDs, id)
			if due > maxDueMS {
				maxDueMS = due
			}
			items[id] = &powerLossModelItem{
				id:          id,
				ptrIdx:      0,
				groupID:     gid,
				createdAtMS: powerLossULIDTimestampMS(gid),
				dueMS:       due,
			}
		}
		batchRes, err := cc.client.QueueEnqueueBatch(ctx, batchReqs)
		require.NoError(t, err, "round %d batch enqueue", round)
		for i, r := range batchRes {
			require.NoError(t, r.Err, "round %d batch item %s", round, batchIDs[i])
		}

		// Claim some hot jobs on ptr 0: ack some, requeue some to cold, leave 1-2 actively leased across the crash!
		claimResp, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    ptrs[0],
			MaxItems:   6,
			LeaseTTLMS: 15_000,
			ClientID:   "pl-worker",
		})
		require.NoError(t, err)
		for i, it := range claimResp.Items {
			jobID := powerLossParseJobID(it.Payload)
			m := items[jobID]
			require.NotNil(t, m, "claimed unknown job %q", jobID)
			switch i % 3 {
			case 0:
				require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					ClientID:     "pl-worker",
				}))
				m.acked = true
			case 1:
				newDue := nowMS + 150_000
				require.NoError(t, cc.client.QueueRequeue(ctx, stqueue.RequeueReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					NewAtMS:      newDue,
					ClientID:     "pl-worker",
				}))
				m.dueMS = newDue
				if newDue > maxDueMS {
					maxDueMS = newDue
				}
			case 2:
				// Intentionally leave actively leased across simultaneous power loss!
			}
		}

		// Exercise CancelGroup on runGroupCancel.
		require.NoError(t, cc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:    runGroupCancel,
			GroupScope: ptrs[2].Scope.L4,
		}))
		for _, m := range items {
			if m.ptrIdx == 2 && m.groupID == runGroupCancel && !m.acked {
				m.canceled = true
			}
		}

		// Exercise windowed BulkCancel covering windowedGroup (nowMS-5_000) but NOT runGroupA/B or future groups.
		winStart := nowMS - 7_000
		winEnd := nowMS - 1_000
		require.NoError(t, cc.client.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
			GroupScope: ptrs[0].Scope.L4,
			StartMS:    winStart,
			EndMS:      winEnd,
		}))
		for _, m := range items {
			if m.ptrIdx == 0 && !m.acked && m.createdAtMS >= winStart && m.createdAtMS <= winEnd {
				m.canceled = true
			}
		}

		// Vary adversarial crash boundary per round:
		// round 0: mid-write (no checkpoint before simultaneous power loss)
		// round 1: post-checkpoint + pre-next-cut with extra un-checkpointed cold writes
		// round 2+: post-checkpoint + WAL reclaim + fresh writes
		switch round % 3 {
		case 0:
			// Crash directly with un-checkpointed WAL, active leases, and buffered spills.
		case 1:
			for _, id := range cc.nodeOrder {
				qg := cc.nodes[id].QueueGroup(sid)
				require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
				_, err := qg.Checkpoint(ctx)
				require.NoError(t, err)
			}
			// Enqueue more cold + hot work after checkpoint before crashing.
			enqueueOne(1, runGroupB, nowMS+130_000, 1500)
			enqueueOne(0, runGroupA, nowMS-500, 1200)
		case 2:
			for _, id := range cc.nodeOrder {
				qg := cc.nodes[id].QueueGroup(sid)
				require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
				_, err := qg.Checkpoint(ctx)
				require.NoError(t, err)
				require.NoError(t, qg.ReclaimWAL())
			}
			enqueueOne(1, runGroupB, nowMS+140_000, 1500)
		}

		simultaneousPowerLoss(round)
	}

	// Final post-recovery drain: advance past all due times & active lease TTLs,
	// scavenge expired leases, and drain every remaining job across all pointers.
	if delta := (maxDueMS + 30_000) - clk.NowMS(); delta > 0 {
		clk.AdvanceWall(time.Duration(delta) * time.Millisecond)
	}
	_, err := cc.client.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 256})
	require.NoError(t, err)

	expectedLive := make(map[string]bool)
	for id, m := range items {
		if !m.acked && !m.canceled {
			expectedLive[id] = true
		}
	}

	delivered := make(map[string]int)
	deadline := time.Now().Add(30 * time.Second)
	idlePasses := 0
	for idlePasses < 4 {
		require.True(t, time.Now().Before(deadline),
			"post-powerloss drain timed out: got %d of %d expected live jobs", len(delivered), len(expectedLive))
		gotAny := false
		for _, ptr := range ptrs {
			resp, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   32,
				LeaseTTLMS: 60_000,
				ClientID:   "pl-drain",
			})
			if err != nil || len(resp.Items) == 0 {
				continue
			}
			gotAny = true
			for _, it := range resp.Items {
				jobID := powerLossParseJobID(it.Payload)
				delivered[jobID]++
				require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					ClientID:     "pl-drain",
				}))
			}
		}
		if gotAny {
			idlePasses = 0
		} else {
			_, _ = cc.client.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 256})
			if len(delivered) >= len(expectedLive) {
				idlePasses++
			}
			time.Sleep(25 * time.Millisecond)
		}
	}

	// Assert zero lost quorum-committed jobs and zero duplicates / resurrections.
	for id := range expectedLive {
		require.Equal(t, 1, delivered[id], "expected live job %s to be delivered exactly once", id)
	}
	for id, cnt := range delivered {
		require.Equal(t, 1, cnt, "job %s delivered %d times", id, cnt)
		m := items[id]
		require.NotNil(t, m, "unexpected unknown job %s", id)
		require.False(t, m.acked, "acked job %s resurrected after power loss", id)
		require.False(t, m.canceled, "canceled job %s resurrected after power loss", id)
	}

	// Run production checkpoint + GC + WAL reclaim across all 3 replicas and
	// assert exact 3-replica convergence & post-drain return to baseline.
	for _, id := range cc.nodeOrder {
		qg := cc.nodes[id].QueueGroup(sid)
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		_, err := qg.SealIdleOlderThan(0)
		require.NoError(t, err)
		_, err = qg.Checkpoint(ctx)
		require.NoError(t, err)
		for range 4 {
			st, gerr := qg.RunColdGC(ctx, 0)
			require.NoError(t, gerr)
			if st.RecycledSegments == 0 && st.RelocatedSegments == 0 {
				break
			}
		}
		require.NoError(t, qg.ReclaimWAL())
	}

	var partStats []string
	for _, id := range cc.nodeOrder {
		qg := cc.nodes[id].QueueGroup(sid)
		parts := qg.sortedPartitionsSnapshot()
		require.NotEmpty(t, parts)
		var hot, cold, inProg, prov int64
		for _, p := range parts {
			st := p.qv2.Stats()
			hot += st.HotItems
			cold += st.ColdItems
			inProg += st.InProgItems
			prov += st.ProvisionalItems
			require.Zero(t, p.qv2.PendingCutSize(), "replica %s part %d leaked PendingCutSize after drain", id, p.partID)
			if p.coldLog != nil {
				require.Empty(t, p.coldLog.ListSegments(), "replica %s part %d leaked coldlog segments after drain", id, p.partID)
			}
		}
		require.Zero(t, hot, "replica %s leaked hot items after drain", id)
		require.Zero(t, cold, "replica %s leaked cold items after drain", id)
		require.Zero(t, inProg, "replica %s leaked in-progress items after drain", id)
		require.Zero(t, prov, "replica %s leaked provisional items after drain", id)
		partStats = append(partStats, fmt.Sprintf("%s:h=%d,c=%d,i=%d", id, hot, cold, inProg))
	}
	require.True(t, slices.Equal(
		[]string{partStats[0][len(cc.nodeOrder[0]):], partStats[1][len(cc.nodeOrder[1]):], partStats[2][len(cc.nodeOrder[2]):]},
		[]string{":h=0,c=0,i=0", ":h=0,c=0,i=0", ":h=0,c=0,i=0"},
	))
}
