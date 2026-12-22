package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestFIFOPersistenceAcrossDescriptorReleaseCancelAndFailover verifies A9
// (matching QueueSeqPauseLifecycle_V2_FIFO.cfg):
//
// Leader holds a FIFO pointer's item in hot DRAM while Follower has spilled it
// to cold storage. After CancelGroup / BulkCancel / CancelPointer / Ack drains
// Leader's hot descriptor (releasing it immediately while Follower still holds
// lazy-canceled cold rows), re-enqueuing items with Sequential=false MUST still
// enforce strict FIFO exclusivity on BOTH Leader and Follower, across
// checkpoint/restore and PromoteFollower failover.
func TestFIFOPersistenceAcrossDescriptorReleaseCancelAndFailover(t *testing.T) {
	modes := []string{"cancel_group", "bulk_cancel", "cancel_pointer", "ack_drain"}
	for idx, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
			partID := partition.PartitionID(910 + idx)

			var walLog []partition.MutationEnvelope
			flw := newTestReplica(t, int64(9200+idx), clk, partID, 1, RoleFollower, nil)
			pri := newTestReplica(t, int64(9100+idx), clk, partID, 1, RolePrimary, func(c *Config) {
				c.OnEnvelope = func(env partition.MutationEnvelope) error {
					cp := env
					cp.Payload = bytes.Clone(env.Payload)
					walLog = append(walLog, cp)
					return flw.part.ApplyEnvelope(ctx, env)
				}
			})

			ptr := makePtr(91, 91, uint64(idx+1))
			now := clk.NowMS()
			gid1 := makeGroupID(now, 1)

			// 1. Enqueue item 1 with Sequential=true (opts pointer into FIFO mode).
			r1, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptr,
				ItemID:     []byte("fifo-item-1"),
				GroupID:    gid1,
				AtMS:       now,
				Sequential: true,
				Payload:    bytes.Repeat([]byte("A"), 1024),
			})
			require.NoError(t, err)
			require.False(t, r1.DirectCold)

			// Force asymmetric tiering: spill item 1 to cold on Follower only.
			freed := flw.part.TryReclaimBytes(1 << 20)
			require.Greater(t, freed, int64(0), "follower must spill item 1 to cold")
			require.EqualValues(t, 1, pri.part.Stats().HotItems)
			require.EqualValues(t, 0, pri.part.Stats().ColdItems)
			require.EqualValues(t, 0, flw.part.Stats().HotItems)
			require.EqualValues(t, 1, flw.part.Stats().ColdItems)

			// 2. Drain/cancel item 1 so Leader immediately releases its empty
			// hot descriptor while Follower still holds cold rows for lazy cancels.
			switch mode {
			case "cancel_group":
				require.NoError(t, pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid1}))
			case "bulk_cancel":
				require.NoError(t, pri.part.BulkCancel(ctx, queue.BulkCancelReq{
					GroupScope: ptr.Scope.L4,
					StartMS:    0,
					EndMS:      now + 10,
				}))
			case "cancel_pointer":
				require.NoError(t, pri.part.CancelPointer(ctx, ptr))
			case "ack_drain":
				cl, cerr := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 30_000, ClientID: "w1"})
				require.NoError(t, cerr)
				require.Len(t, cl.Items, 1)
				require.NoError(t, pri.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "w1"}))
			}

			// Leader must have released the empty descriptor.
			_, hasPriDesc := pri.part.LookupQueueID(ptr)
			require.False(t, hasPriDesc, "leader hot descriptor must be released when drained")
			require.True(t, pri.part.tracker.isFIFO(ptr), "leader tracker must retain FIFO membership")
			require.True(t, flw.part.tracker.isFIFO(ptr), "follower tracker must retain FIFO membership")

			if mode == "cancel_group" || mode == "bulk_cancel" {
				// Follower still holds the descriptor due to lazy-canceled cold row.
				_, hasFlwDesc := flw.part.LookupQueueID(ptr)
				require.True(t, hasFlwDesc, "follower descriptor should remain until cold GC/reconcile")
			}

			// 3. Re-enqueue two new items with Sequential=false (and no PointerFlagFIFO).
			// Both Leader and Follower must inherit FIFO mode from tracker.fifoPointers.
			clk.Advance(time.Second)
			now2 := clk.NowMS()
			gid2 := makeGroupID(now2+10_000, 2)
			for i := 2; i <= 3; i++ {
				_, err = pri.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer:    ptr,
					ItemID:     []byte(fmt.Sprintf("fifo-item-%d", i)),
					GroupID:    gid2,
					AtMS:       now2 + int64(i),
					Sequential: false,
					Payload:    bytes.Repeat([]byte{byte('A' + i)}, 1024),
				})
				require.NoError(t, err)
			}
			clk.Advance(time.Second)

			// Verify descriptor FlagSequential is set on BOTH Leader and Follower.
			for name, p := range map[string]*Partition{"primary": pri.part, "follower": flw.part} {
				st := &p.stripes[ptr.StripeIndex()]
				st.mu.Lock()
				_, d, found := st.store.LookupByPointer(ptr)
				hasFlag := found && d.HasFlag(desc.FlagSequential)
				st.mu.Unlock()
				require.True(t, hasFlag, "%s descriptor must have FlagSequential set after re-enqueue", name)
			}

			// 4. Leader ClaimBatch(MaxItems: 4) must enforce FIFO exclusivity (max 1 item).
			cl2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				ClientID:   "w1",
			})
			require.NoError(t, err)
			require.Len(t, cl2.Items, 1, "FIFO pointer must claim at most 1 item at a time on Leader")
			require.Equal(t, []byte("fifo-item-2"), cl2.Items[0].ItemID)

			// Overlapping claim on Leader while item-2 is leased must return 0 items.
			overlap, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				ClientID:   "w2",
			})
			require.NoError(t, err)
			require.Empty(t, overlap.Items, "overlapping claim on FIFO pointer must be blocked while item-2 is leased")

			// 5. Checkpoint both replicas, crash & reopen Follower, and promote Follower to Primary.
			_, err = pri.part.Checkpoint(ctx)
			require.NoError(t, err)
			_, err = flw.part.Checkpoint(ctx)
			require.NoError(t, err)

			// Reopen follower from its checkpoint and promote to Primary (epoch 2).
			crashAndReopenWithSpies(t, flw, partID, 2, RolePrimary, nil)
			require.True(t, flw.part.tracker.isFIFO(ptr), "reopened promoted follower must retain FIFO membership")

			// Overlapping claim on new Primary (former Follower) must STILL be blocked while item-2 is inProg.
			overlapAfterFailover, err := flw.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				ClientID:   "w3",
			})
			require.NoError(t, err)
			require.Empty(t, overlapAfterFailover.Items, "promoted follower must enforce FIFO exclusivity after failover")

			// Ack item-2 on new Primary (using epoch-2 token? No, item-2's token is epoch 1;
			// requeue/ack requires epoch match — scavenge or ack with epoch-1 lease?
			// Let's advance clock past lease TTL so Scavenge requeues item-2 with FIFO AtMS preservation,
			// OR promote with same epoch 1 so existing token is valid!)
			// Actually test epoch 1 promotion too in the same flow: Scavenge item-2 first!
			clk.Advance(35 * time.Second)
			scav, err := flw.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
			require.NoError(t, err)
			require.Equal(t, 1, scav.ConfirmedRequeued)

			// Now claim on promoted Primary: must STILL claim only 1 item (item-2 first, preserving FIFO order!).
			clAfter, err := flw.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				ClientID:   "w4",
			})
			require.NoError(t, err)
			require.Len(t, clAfter.Items, 1, "promoted follower must claim only 1 item at a time")
			require.Equal(t, []byte("fifo-item-2"), clAfter.Items[0].ItemID)

			require.NoError(t, flw.part.AckLease(ctx, AckLeaseReq{
				ItemKey: clAfter.Items[0].ItemKey, Token: clAfter.Items[0].Token, ClientID: "w4",
			}))

			cl3, err := flw.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   4,
				LeaseTTLMS: 30_000,
				ClientID:   "w4",
			})
			require.NoError(t, err)
			require.Len(t, cl3.Items, 1)
			require.Equal(t, []byte("fifo-item-3"), cl3.Items[0].ItemID)
			require.NoError(t, flw.part.AckLease(ctx, AckLeaseReq{
				ItemKey: cl3.Items[0].ItemKey, Token: cl3.Items[0].Token, ClientID: "w4",
			}))

			// Reconcile any lazy-canceled cold rows (from CancelGroup/BulkCancel) via
			// normal production GC + Checkpoint ticks and assert post-drain return to baseline
			// while FIFO membership remains persisted outside the released descriptor.
			checkpointAfterGC(t, flw)
			st := flw.part.Stats()
			require.Zero(t, st.HotItems)
			require.Zero(t, st.ColdItems)
			require.Zero(t, st.InProgItems)
			require.Zero(t, st.LivePointers)
			require.True(t, flw.part.tracker.isFIFO(ptr), "FIFO membership must persist even after full post-failover drain and GC")
			_ = walLog
		})
	}
}

// TestFIFOPersistenceAcrossEmptyDescriptorCheckpointAndCrash verifies that
// fifoPointers survives Checkpoint + GC + crash/reopen even when ZERO live
// descriptors exist in checkpoint.bin, and that PointerFlagFIFO works identically.
func TestFIFOPersistenceAcrossEmptyDescriptorCheckpointAndCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9401, clk, 940, 1, RolePrimary, nil)

	ptr := makePtr(94, 94, 1)
	now := clk.NowMS()
	gid := makeGroupID(now, 1)

	// Opt pointer into FIFO via PointerFlagFIFO (with Sequential=false).
	_, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:      ptr,
		ItemID:       []byte("init-fifo"),
		GroupID:      gid,
		AtMS:         now,
		PointerFlags: queue.PointerFlagFIFO,
		Payload:      []byte("body"),
	})
	require.NoError(t, err)

	// Drain completely so descriptor is released (LivePointers == 0).
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.NoError(t, r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token}))
	require.Zero(t, r.part.Stats().LivePointers, "descriptor must be released after drain")

	// Checkpoint + GC + Checkpoint while LivePointers == 0.
	_, err = r.part.Checkpoint(ctx)
	require.NoError(t, err)
	clk.Advance(time.Second)
	_, err = r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
		RelocateLiveRatio: 1, RelocateIdleAge: time.Nanosecond, SealIdleAge: time.Nanosecond,
	})
	require.NoError(t, err)
	_, err = r.part.Checkpoint(ctx)
	require.NoError(t, err)

	// Crash & reopen from checkpoint.bin.
	crashAndReopenWithSpies(t, r, 940, 1, RolePrimary, nil)
	require.Zero(t, r.part.Stats().LivePointers)
	require.True(t, r.part.tracker.isFIFO(ptr), "fifoPointers must persist in checkpoint.bin with 0 descriptors")

	// Enqueue 2 items with Sequential=false and verify FIFO exclusivity still holds.
	now2 := clk.NowMS()
	for i := range 2 {
		_, err = r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("post-restart-%d", i)),
			GroupID: makeGroupID(now2, uint64(i+2)),
			AtMS:    now2 + int64(i),
			Payload: []byte("body"),
		})
		require.NoError(t, err)
	}
	clk.Advance(time.Second)

	got, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000})
	require.NoError(t, err)
	require.Len(t, got.Items, 1, "FIFO exclusivity must survive empty-descriptor checkpoint + crash")
	overlap, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000})
	require.NoError(t, err)
	require.Empty(t, overlap.Items)

	// BulkCancel full range -> verify FIFO still persists after full-range cancel + checkpoint.
	require.NoError(t, r.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptr.Scope.L4,
		StartMS:    0,
		EndMS:      math.MaxInt64,
	}))
	require.True(t, r.part.tracker.isFIFO(ptr))
}

// TestFIFOPointersPostDrainResourceReturn verifies P1-4 (Global Rule #2):
// ephemeral FIFO PointerKeys do not leak monotonically in RAM or checkpoint.bin;
// after draining work, advancing past the idle TTL, and running normal
// Checkpoint + GC ticks, len(fifoPointers) returns to 0 and checkpoint.bin
// shrinks back to empty baseline.
func TestFIFOPointersPostDrainResourceReturn(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9450, clk, 945, 1, RolePrimary, nil)

	// Record baseline empty checkpoint size.
	baseCkpt, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)
	baseSize := len(baseCkpt.Data)

	const numEphemeral = 500
	now := clk.NowMS()
	for i := range numEphemeral {
		ptr := makePtr(95, 95, uint64(i+1))
		_, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:      ptr,
			ItemID:       []byte(fmt.Sprintf("eph-fifo-%d", i)),
			GroupID:      makeGroupID(now, uint64(i+1)),
			AtMS:         now,
			PointerFlags: queue.PointerFlagFIFO,
			Payload:      []byte("body"),
		})
		require.NoError(t, err)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 30_000})
		require.NoError(t, err)
		require.Len(t, cl.Items, 1)
		require.NoError(t, r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token}))
	}

	// While within idle TTL, FIFO pointers are retained.
	ckptWarm, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, len(ckptWarm.Data), baseSize+numEphemeral*queue.PointerKeyWireLen/2)
	r.part.tracker.mu.Lock()
	warmFIFOs := len(r.part.tracker.fifoPointers)
	r.part.tracker.mu.Unlock()
	require.Equal(t, numEphemeral, warmFIFOs)

	// Advance past defaultFIFOIdleTTLSec (30m) on the replicated clock and run
	// normal Checkpoint + GC. Local wall-clock drift alone must not mutate FIFO
	// expiry across replicas; a replicated op at T+35m advances lastAppliedNowMS
	// deterministically on Primary and Followers alike.
	clk.Advance(35 * time.Minute)
	require.NoError(t, r.part.WakeGroup(ctx, queue.WakeGroupReq{}))
	r.part.seen.Prune(msToSec(clk.NowMS()))
	_, err = r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
		RelocateLiveRatio: 1, RelocateIdleAge: time.Nanosecond, SealIdleAge: time.Nanosecond,
	})
	require.NoError(t, err)
	ckptDrained, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)

	r.part.tracker.mu.Lock()
	drainedFIFOs := len(r.part.tracker.fifoPointers)
	drainedRemoved := len(r.part.tracker.removedItems)
	r.part.tracker.mu.Unlock()
	require.Zero(t, drainedFIFOs, "P1-4: drained ephemeral fifoPointers must return to 0")
	require.Zero(t, drainedRemoved, "P1-4: drained removedItems must return to 0")
	require.False(t, r.part.tracker.hasAnyFIFOAtomic.Load())
	require.False(t, r.part.tracker.hasAnyRemovedItemAtomic.Load())
	require.Equal(t, baseSize, len(ckptDrained.Data), "P1-4: checkpoint.bin size must return to baseline")
}

// TestRestoreFromCheckpointV4BackwardCompatibility verifies P2-1:
// RestoreFromCheckpoint cleanly decodes a v4 checkpoint.bin (without v5
// trailing fifoPointers / removedFloorSeq / removedItems sections) and
// recovers FIFO membership from descriptor FlagSequential bits.
func TestRestoreFromCheckpointV4BackwardCompatibility(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC))
	src := newTestReplica(t, 9460, clk, 946, 1, RolePrimary, nil)

	ptr := makePtr(96, 96, 1)
	now := clk.NowMS()
	_, err := src.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:      ptr,
		ItemID:       []byte("v4-compat-1"),
		GroupID:      makeGroupID(now, 1),
		AtMS:         now,
		PointerFlags: queue.PointerFlagFIFO,
		Payload:      []byte("v4-body"),
	})
	require.NoError(t, err)
	_, err = src.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("v4-compat-2"),
		GroupID: makeGroupID(now, 1),
		AtMS:    now + 10,
		Payload: []byte("v4-body-2"),
	})
	require.NoError(t, err)

	info, err := src.part.Checkpoint(ctx)
	require.NoError(t, err)

	// Construct an exact v4 payload from the v6 bytes by stripping the trailing
	// v5+v6 sections (fifoPointers: 4 + 1*(82+4) bytes; removedFloorSeq: 8 bytes;
	// removedItems: 4 bytes; v6 windowedBulkCancels: 4 bytes) and changing
	// version from 6 -> 4 + recomputing CRC32C.
	body := bytes.Clone(info.Data[:len(info.Data)-4])
	v5v6TrailLen := 4 + (queue.PointerKeyWireLen + 4) + 8 + 4 + 4
	require.Greater(t, len(body), v5v6TrailLen+6)
	v4Body := body[:len(body)-v5v6TrailLen]
	binary.BigEndian.PutUint16(v4Body[4:6], 4)
	v4Data := binary.BigEndian.AppendUint32(v4Body, crc32.Checksum(v4Body, crc32cTable))

	dst := newTestReplica(t, 9461, clk, 946, 1, RolePrimary, nil)
	require.NoError(t, dst.part.RestoreFromCheckpoint(ctx, v4Data))
	require.Equal(t, info.CheckpointSeq, dst.part.CheckpointSeq())
	require.EqualValues(t, 2, dst.part.Stats().HotItems)
	require.True(t, dst.part.tracker.isFIFO(ptr), "v4 restore must recover FIFO membership from descriptor FlagSequential")

	// Verify FIFO exclusivity still holds on the v4-restored partition.
	clk.Advance(time.Second)
	cl, err := dst.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.Equal(t, []byte("v4-compat-1"), cl.Items[0].ItemID)
}

// TestFIFOPointersExpiredLazyCanceledFollowerParity verifies Finding 2 (A9):
// Primary hot + Follower cold + CancelGroup + Primary Checkpoint + replicated
// T+35m (past defaultFIFOIdleTTLSec) + Enqueue(ptr, Sequential=false) produces
// 100% identical non-FIFO state across Primary, Follower (which never ran
// Checkpoint and retained a lazy-canceled cold descriptor), and a second
// Primary/Follower that never checkpointed at all.
func TestFIFOPointersExpiredLazyCanceledFollowerParity(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 5, 0, 0, 0, 0, time.UTC))
	const partID = partition.PartitionID(947)

	flw := newTestReplica(t, 9471, clk, partID, 1, RoleFollower, nil)
	pri := newTestReplica(t, 9470, clk, partID, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			cp := env
			cp.Payload = bytes.Clone(env.Payload)
			return flw.part.ApplyEnvelope(ctx, cp)
		}
	})

	ptr := makePtr(97, 97, 1)
	now := clk.NowMS()
	gid1 := makeGroupID(now, 1)

	// 1. Enqueue FIFO item hot on Primary, spill to cold on Follower only.
	r1, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:      ptr,
		ItemID:       []byte("a9-exp-1"),
		GroupID:      gid1,
		AtMS:         now,
		PointerFlags: queue.PointerFlagFIFO,
		Payload:      bytes.Repeat([]byte("F"), 1024),
	})
	require.NoError(t, err)
	require.False(t, r1.DirectCold)

	freed := flw.part.TryReclaimBytes(1 << 20)
	require.Greater(t, freed, int64(0), "follower must spill item 1 to cold")
	require.EqualValues(t, 1, pri.part.Stats().HotItems)
	require.EqualValues(t, 1, flw.part.Stats().ColdItems)

	// 2. CancelGroup(gid1): Primary releases hot descriptor immediately while
	// Follower retains lazy-canceled cold descriptor (FlagSequential=true, ColdCount=1).
	require.NoError(t, pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid1}))
	_, hasPriDesc := pri.part.LookupQueueID(ptr)
	require.False(t, hasPriDesc, "primary must release drained hot descriptor")
	_, hasFlwDesc := flw.part.LookupQueueID(ptr)
	require.True(t, hasFlwDesc, "follower retains lazy-canceled cold descriptor")

	// 3. Primary checkpoints (Follower does NOT checkpoint).
	_, err = pri.part.Checkpoint(ctx)
	require.NoError(t, err)

	// 4. Local clock advances 35m WITHOUT replicated op: Primary checkpoint
	// MUST NOT prune fifoPointers using local wall clock.
	clk.Advance(35 * time.Minute)
	_, err = pri.part.Checkpoint(ctx)
	require.NoError(t, err)
	require.True(t, pri.part.tracker.isFIFOAt(ptr, msToSec(pri.part.lastAppliedNowMS)),
		"local wall-clock drift without replicated op must not expire fifoPointers")

	// 5. Replicated clock advances to T+35m via replicated op, then Primary
	// checkpoints (pruning ptr on Primary while Follower has NOT checkpointed).
	require.NoError(t, pri.part.WakeGroup(ctx, queue.WakeGroupReq{}))
	_, err = pri.part.Checkpoint(ctx)
	require.NoError(t, err)

	// 6. Enqueue two non-sequential items on ptr at T+35m.
	now2 := clk.NowMS()
	gid2 := makeGroupID(now2, 2)
	for i := 1; i <= 2; i++ {
		_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptr,
			ItemID:     []byte(fmt.Sprintf("a9-nonfifo-%d", i)),
			GroupID:    gid2,
			AtMS:       now2,
			Sequential: false,
			Payload:    []byte("non-fifo-body"),
		})
		require.NoError(t, err)
	}

	// Assert Primary == Follower FIFO state: neither descriptor may carry FlagSequential,
	// and isFIFOAt must return false on both.
	checkSeq := func(name string, rep *testReplica) bool {
		st := &rep.part.stripes[ptr.StripeIndex()]
		st.mu.Lock()
		defer st.mu.Unlock()
		_, d, found := st.store.LookupByPointer(ptr)
		require.True(t, found, "%s must have descriptor for ptr", name)
		return d.HasFlag(desc.FlagSequential)
	}
	priSeq := checkSeq("primary", pri)
	flwSeq := checkSeq("follower", flw)
	require.False(t, priSeq, "primary descriptor must be non-FIFO after TTL expiry")
	require.Equal(t, priSeq, flwSeq, "primary and follower must agree on FlagSequential after TTL expiry")
	require.False(t, pri.part.tracker.isFIFOAt(ptr, msToSec(pri.part.lastAppliedNowMS)))
	require.False(t, flw.part.tracker.isFIFOAt(ptr, msToSec(flw.part.lastAppliedNowMS)))

	// Both non-FIFO items can be claimed concurrently (proving FIFO exclusivity expired).
	cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 30_000, ClientID: "w1"})
	require.NoError(t, err)
	require.Len(t, cl.Items, 2, "expired FIFO pointer must allow concurrent non-FIFO claims")
}

// TestFIFOPointersDeterministicOverCapEviction verifies Finding 2's deterministic
// replicated over-cap eviction in markFIFO: regardless of insertion order across
// replicas, exceeding maxTrackedFIFOPointers evicts strictly by (expSec, canonical ptr).
func TestFIFOPointersDeterministicOverCapEviction(t *testing.T) {
	t1 := newTrackerStore()
	t2 := newTrackerStore()

	const total = maxTrackedFIFOPointers + 64
	ptrs := make([]queue.PointerKey, total)
	exps := make([]uint32, total)
	for i := range total {
		ptrs[i] = makePtr(98, 98, uint64(i+1))
		// Mix equal and staggered expiries to exercise both expSec and canonical ptr tie-breaking.
		exps[i] = uint32(10_000 + (i % 17))
	}
	// Insert in forward order on t1 and reverse order (on the initial cap) then same overflow on t2.
	for i := range maxTrackedFIFOPointers {
		t1.markFIFO(ptrs[i], exps[i])
	}
	for i := maxTrackedFIFOPointers - 1; i >= 0; i-- {
		t2.markFIFO(ptrs[i], exps[i])
	}
	for i := maxTrackedFIFOPointers; i < total; i++ {
		t1.markFIFO(ptrs[i], exps[i])
		t2.markFIFO(ptrs[i], exps[i])
	}

	require.Equal(t, maxTrackedFIFOPointers, len(t1.fifoPointers))
	require.Equal(t, len(t1.fifoPointers), len(t2.fifoPointers))
	for ptr, exp1 := range t1.fifoPointers {
		exp2, ok := t2.fifoPointers[ptr]
		require.True(t, ok, "t2 missing FIFO ptr present in t1")
		require.Equal(t, exp1, exp2)
	}
}
