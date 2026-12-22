package queuev2

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestReplicaDigestAsymmetricTiersFullOps verifies both Option A (O(1)
// incremental 128-bit enumerable digest via OpReplicaDigest) and Option C
// (SnapshotLogicalState + CompareLogicalState with payload CRC verification)
// across Primary + 2 Followers configured with deliberately asymmetric hot/cold
// tiering boundaries, exercising every queue operation plus checkpoint + reopen
// and asymmetric idle FIFO pruning.
func TestReplicaDigestAsymmetricTiersFullOps(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))

	// Follower 1: tight arena forces aggressive hot->cold spilling.
	f1 := newTestReplica(t, 201, clk, 1, 1, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 2
		c.DirectColdLeadMS = 60_000
		c.ArenaMaxBytes = 4 << 10
	})
	// Follower 2: tiny direct-cold lead routes almost everything directly to cold.
	f2 := newTestReplica(t, 202, clk, 1, 1, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 64
		c.DirectColdLeadMS = 1
		c.ArenaMaxBytes = 4 << 20
	})
	f1.fsSpy.trackFollower.Store(true)
	f1.idxSpy.trackFollower.Store(true)
	f2.fsSpy.trackFollower.Store(true)
	f2.idxSpy.trackFollower.Store(true)

	var appliedEnvs []partition.MutationEnvelope
	pri := newTestReplica(t, 200, clk, 1, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 64
		c.DirectColdLeadMS = 30_000
		c.ArenaMaxBytes = 4 << 20
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			appliedEnvs = append(appliedEnvs, env)
			if err := f1.part.ApplyEnvelope(ctx, env); err != nil {
				return fmt.Errorf("f1 apply seq=%d: %w", env.FirstSeq, err)
			}
			if err := f2.part.ApplyEnvelope(ctx, env); err != nil {
				return fmt.Errorf("f2 apply seq=%d: %w", env.FirstSeq, err)
			}
			return nil
		}
	})

	checkAllParity := func(label string) {
		t.Helper()
		pSnap, err := pri.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, err, "%s: primary snapshot", label)
		f1Snap, err := f1.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, err, "%s: f1 snapshot", label)
		f2Snap, err := f2.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, err, "%s: f2 snapshot", label)

		require.Nil(t, CompareLogicalState(pSnap, f1Snap), "%s: primary vs f1 diffs", label)
		require.Nil(t, CompareLogicalState(pSnap, f2Snap), "%s: primary vs f2 diffs", label)
		require.Equal(t, pSnap.Digest(), f1Snap.Digest(), "%s: primary vs f1 full digest", label)
		require.Equal(t, pSnap.Digest(), f2Snap.Digest(), "%s: primary vs f2 full digest", label)
		require.Zero(t, pri.part.DigestMismatches(), "%s: primary mismatches", label)
		require.Zero(t, f1.part.DigestMismatches(), "%s: f1 mismatches", label)
		require.Zero(t, f2.part.DigestMismatches(), "%s: f2 mismatches", label)
		require.Zero(t, f1.part.FollowerColdPayloadReads(), "%s: f1 follower cold reads", label)
		require.Zero(t, f1.part.FollowerExactIndexProbes(), "%s: f1 follower exact probes", label)
		require.Zero(t, f2.part.FollowerColdPayloadReads(), "%s: f2 follower cold reads", label)
		require.Zero(t, f2.part.FollowerExactIndexProbes(), "%s: f2 follower exact probes", label)
	}

	ptrMain := makeTestPtr(1, 2, 3, 4, 1, 10)
	ptrFIFO := makeTestPtr(1, 2, 3, 4, 1, 20)
	ptrPark := makeTestPtr(1, 2, 3, 4, 1, 30)
	ptrCancel := makeTestPtr(1, 2, 3, 5, 1, 40)

	grpFOE := makeTestGroup(clk.NowMS(), 1)
	grpSingleton := makeTestGroup(clk.NowMS()+1000, 2)
	grpCancel := makeTestGroup(clk.NowMS()+2000, 3)
	grpBulk := makeTestGroup(clk.NowMS()+5000, 4)
	singKey := makeTestKeyHash(42)
	payload1K := bytes.Repeat([]byte("Q"), 1200)

	// 1. Baseline OpReplicaDigest on non-empty state after initial enqueues.
	for i := range 6 {
		atMS := clk.NowMS() + 500
		if i%2 == 1 {
			atMS = clk.NowMS() + 120_000 // direct cold on primary & f1 & f2
		}
		_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrMain,
			ItemID:  fmt.Appendf(nil, "main-%d", i),
			GroupID: grpCancel,
			AtMS:    atMS,
			Payload: payload1K,
		})
		require.NoError(t, err)
	}
	// Enqueue FIFO item + Singleton + FinalizeOnEmpty start item.
	_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptrFIFO,
		ItemID:     []byte("fifo-1"),
		GroupID:    grpSingleton,
		AtMS:       clk.NowMS() + 200,
		Sequential: true,
		Payload:    payload1K,
	})
	require.NoError(t, err)

	singEnq, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:          ptrMain,
		ItemID:           []byte("sing-start"),
		GroupID:          grpSingleton,
		AtMS:             clk.NowMS(),
		HasSingletonKey:  true,
		SingletonKeyHash: singKey,
		FinalizeOnEmpty:  true,
		Payload:          payload1K,
	})
	require.NoError(t, err)
	_ = singEnq

	// Enqueue FOE run with 2 items.
	_, err = pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrMain,
		ItemID:          []byte("foe-start"),
		GroupID:         grpFOE,
		AtMS:            clk.NowMS(),
		FinalizeOnEmpty: true,
		Payload:         payload1K,
	})
	require.NoError(t, err)
	_, err = pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrMain,
		ItemID:  []byte("foe-child"),
		GroupID: grpFOE,
		AtMS:    clk.NowMS() + 10,
		Payload: payload1K,
	})
	require.NoError(t, err)

	// Emit digest #1 (baseline).
	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	checkAllParity("after-initial-enqueues")

	// 2. Claim, Extend, Requeue, CommitLease, FinalizeOnEmpty, Singleton.
	clk.Advance(time.Second)
	cb, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptrMain,
		MaxItems:   3,
		LeaseTTLMS: 30_000,
		ClientID:   "worker-1",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 3)

	// Extend first lease, requeue second, CommitLease third with a successor.
	err = pri.part.ExtendLease(ctx, ExtendLeaseReq{
		ItemKey:       cb.Items[0].ItemKey,
		Token:         cb.Items[0].Token,
		NewLeaseTTLMS: 60_000,
	})
	require.NoError(t, err)

	require.NoError(t, pri.part.Requeue(ctx, RequeueReq{
		ItemKey: cb.Items[1].ItemKey,
		Token:   cb.Items[1].Token,
		NewAtMS: clk.NowMS() + 5_000,
	}))

	_, err = pri.part.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{
			ItemKey: cb.Items[2].ItemKey,
			Token:   cb.Items[2].Token,
		},
		Next: []queue.EnqueueReq{{
			Pointer: ptrPark,
			ItemID:  []byte("commit-succ-1"),
			GroupID: grpFOE,
			AtMS:    clk.NowMS() + 100,
			Payload: []byte("succ-payload"),
		}},
	})
	require.NoError(t, err)

	// Emit digest #2 (verifies #1 -> DigestChecks == 1 on all 3 replicas!).
	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	checkAllParity("after-claim-extend-requeue-commitlease")
	require.EqualValues(t, 1, pri.part.DigestChecks())
	require.EqualValues(t, 1, f1.part.DigestChecks())
	require.EqualValues(t, 1, f2.part.DigestChecks())

	// 3. Pauses, Priorities, ParkBucket (including re-park), WakeGroup.
	require.NoError(t, pri.part.PauseScope(ctx, queue.PauseScopeReq{
		Level:   queue.ScopeLevelL4,
		ScopeID: ptrCancel.Scope.L4,
		Version: 1,
	}))
	require.NoError(t, pri.part.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  ptrMain.Scope.L4,
		Priority: 77,
		Version:  2,
	}))
	require.NoError(t, pri.part.SetScopePriority(ctx, queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelPointer,
		Pointer:  ptrPark,
		Priority: 99,
		Version:  3,
	}))
	require.NoError(t, pri.part.ParkBucket(ctx, queue.ParkBucketReq{
		Pointer:  ptrPark,
		WakeAtMS: clk.NowMS() + 10_000,
	}))
	// Re-park same pointer with updated WakeAtMS to exercise parkedDigest update!
	require.NoError(t, pri.part.ParkBucket(ctx, queue.ParkBucketReq{
		Pointer:  ptrPark,
		WakeAtMS: clk.NowMS() + 25_000,
	}))

	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	checkAllParity("after-pause-priority-park")

	require.NoError(t, pri.part.WakeGroup(ctx, queue.WakeGroupReq{
		Pointer: &ptrPark,
	}))
	require.NoError(t, pri.part.UnpauseScope(ctx, queue.PauseScopeReq{
		Level:   queue.ScopeLevelL4,
		ScopeID: ptrCancel.Scope.L4,
		Version: 2,
	}))

	// 4. ReleaseSingleton, CancelGroup, BulkCancel.
	_, released, err := pri.part.ReleaseSingleton(ctx, queue.ReleaseSingletonReq{
		ScopeL4: ptrMain.Scope.L4,
		KeyHash: singKey,
	})
	require.NoError(t, err)
	require.True(t, released)

	_, err = pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrCancel,
		ItemID:  []byte("bulk-victim-1"),
		GroupID: grpBulk,
		AtMS:    clk.NowMS() + 100_000,
		Payload: payload1K,
	})
	require.NoError(t, err)
	require.NoError(t, pri.part.CancelGroup(ctx, queue.CancelGroupReq{
		GroupID: grpCancel,
	}))
	require.NoError(t, pri.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptrCancel.Scope.L4,
		StartMS:    groupTimestampMS(grpBulk) - 100,
		EndMS:      groupTimestampMS(grpBulk) + 100,
	}))

	// 5. Asymmetric Checkpoint timing: checkpoint Primary ONLY, advance clock
	// past FIFO idle TTL so Primary prunes expired FIFO entry while Followers
	// still retain it unpruned in their maps -> digest must STILL match!
	_, err = pri.part.Checkpoint(ctx)
	require.NoError(t, err)
	clk.Advance(time.Duration(defaultFIFOIdleTTLSec+120) * time.Second)
	// Apply one real op so lastAppliedNowMS advances identically on all replicas.
	_, err = pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrMain,
		ItemID:  []byte("post-ttl-item"),
		GroupID: makeTestGroup(clk.NowMS(), 99),
		AtMS:    clk.NowMS() + 100,
		Payload: []byte("after-ttl"),
	})
	require.NoError(t, err)
	// Checkpoint Primary again to prune expired FIFO pointers on Primary only.
	_, err = pri.part.Checkpoint(ctx)
	require.NoError(t, err)

	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	checkAllParity("after-asymmetric-checkpoint-and-fifo-prune")

	// 6. Crash + RestoreFromCheckpoint on F1, then continue replicating & verify digest!
	ckptF1, err := f1.part.Checkpoint(ctx)
	require.NoError(t, err)
	require.NoError(t, f1.part.RestoreFromCheckpoint(ctx, ckptF1.Data))
	require.Zero(t, f1.part.DigestSeq(), "RestoreFromCheckpoint must reset digestSeq")

	_, err = pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrMain,
		ItemID:  []byte("post-restore-item"),
		GroupID: grpFOE,
		AtMS:    clk.NowMS() + 50,
		Payload: payload1K,
	})
	require.NoError(t, err)
	// First digest after F1 restore re-establishes F1 baseline (no false mismatch!).
	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	// Second digest verifies F1 against Primary after restore!
	f1ChecksBefore := f1.part.DigestChecks()
	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	require.Equal(t, f1ChecksBefore+1, f1.part.DigestChecks(), "f1 must resume digest checks after RestoreFromCheckpoint")
	checkAllParity("after-f1-restore-and-resume")

	// Confirm Primary and Followers had different hot/cold splits while maintaining 100% logical parity.
	pSt := pri.part.Stats()
	f2St := f2.part.Stats()
	require.Greater(t, pSt.DigestChecks, uint64(3))
	require.Zero(t, pSt.DigestMismatches)
	require.NotEqual(t, pSt.HotItems, f2St.HotItems, "test must exercise genuinely asymmetric hot/cold tiers")
}

// TestReplicaDigestNegativePerturbation proves that corrupting a follower's
// logical state in any of the 4 enumerable domains (confirmed leases, scope
// pauses, parked pointers, or tracked runs/singletons) causes OpReplicaDigest
// to increment DigestMismatches without halting WAL apply, and causes
// CompareLogicalState to report the exact diff.
func TestReplicaDigestNegativePerturbation(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name           string
		perturb        func(t *testing.T, f *testReplica, ptr queue.PointerKey, leaseKey queue.ItemKey, singKey [16]byte)
		wantDiffSubstr string
	}{
		{
			name: "drop_confirmed_lease",
			perturb: func(t *testing.T, f *testReplica, _ queue.PointerKey, leaseKey queue.ItemKey, _ [16]byte) {
				_, removed := f.part.inProg.Remove(leaseKey)
				require.True(t, removed)
			},
			wantDiffSubstr: "lease only in a",
		},
		{
			name: "flip_scope_pause",
			perturb: func(t *testing.T, f *testReplica, ptr queue.PointerKey, _ queue.ItemKey, _ [16]byte) {
				f.part.tracker.setScopePaused(queue.ScopeLevelL4, ptr.Scope.L4, true, 999)
			},
			wantDiffSubstr: "scope_pause only in b",
		},
		{
			name: "perturb_parked_wake_time",
			perturb: func(t *testing.T, f *testReplica, ptr queue.PointerKey, _ queue.ItemKey, _ [16]byte) {
				f.part.commitMu.Lock()
				st := &f.part.stripes[ptr.StripeIndex()]
				st.mu.Lock()
				h, d, ok := st.store.LookupByPointer(ptr)
				require.True(t, ok)
				f.part.setParkedLocked(st, h, d, 999_999_999)
				st.mu.Unlock()
				f.part.commitMu.Unlock()
			},
			wantDiffSubstr: "parked_pointer differs",
		},
		{
			name: "drop_singleton_lock",
			perturb: func(t *testing.T, f *testReplica, ptr queue.PointerKey, _ queue.ItemKey, singKey [16]byte) {
				_, released := f.part.runs.ReleaseSingleton(singletonLockKey{
					ScopeL4: ptr.Scope.L4,
					KeyHash: singKey,
				}, [16]byte{})
				require.True(t, released)
			},
			wantDiffSubstr: "run only in a",
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
			fBad := newTestReplica(t, int64(300+idx*10+1), clk, 1, 1, RoleFollower, nil)
			fGood := newTestReplica(t, int64(300+idx*10+2), clk, 1, 1, RoleFollower, nil)
			pri := newTestReplica(t, int64(300+idx*10), clk, 1, 1, RolePrimary, func(c *Config) {
				c.OnEnvelope = func(env partition.MutationEnvelope) error {
					if err := fBad.part.ApplyEnvelope(ctx, env); err != nil {
						return err
					}
					return fGood.part.ApplyEnvelope(ctx, env)
				}
			})

			ptr := makeTestPtr(10, 20, 30, 40, 1, uint64(idx+1))
			singKey := makeTestKeyHash(uint64(500 + idx))
			grp := makeTestGroup(clk.NowMS(), uint64(idx+1))

			_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer:          ptr,
				ItemID:           []byte("leased-job"),
				GroupID:          grp,
				AtMS:             clk.NowMS(),
				HasSingletonKey:  true,
				SingletonKeyHash: singKey,
				Payload:          []byte("body"),
			})
			require.NoError(t, err)
			cb, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   1,
				LeaseTTLMS: 60_000,
				ClientID:   "w1",
			})
			require.NoError(t, err)
			require.Len(t, cb.Items, 1)

			require.NoError(t, pri.part.ParkBucket(ctx, queue.ParkBucketReq{
				Pointer:  ptr,
				WakeAtMS: clk.NowMS() + 30_000,
			}))

			// Perturb fBad BEFORE the first digest so fBad captures a divergent
			// digest at seq S1, then the second digest at seq S2 compares S1!
			tc.perturb(t, fBad, ptr, cb.Items[0].ItemKey, singKey)

			require.NoError(t, pri.part.EmitReplicaDigest(ctx))
			require.NoError(t, pri.part.EmitReplicaDigest(ctx))

			require.EqualValues(t, 1, pri.part.DigestChecks())
			require.Zero(t, pri.part.DigestMismatches())
			require.EqualValues(t, 1, fGood.part.DigestChecks())
			require.Zero(t, fGood.part.DigestMismatches())

			require.EqualValues(t, 1, fBad.part.DigestChecks())
			require.EqualValues(t, 1, fBad.part.DigestMismatches(), "perturbed follower must detect digest mismatch")

			// Apply must NOT have halted: subsequent ops still replicate cleanly.
			_, err = pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("after-mismatch-job"),
				GroupID: makeTestGroup(clk.NowMS(), 999),
				AtMS:    clk.NowMS() + 1000,
				Payload: []byte("still-alive"),
			})
			require.NoError(t, err)
			require.Equal(t, pri.part.AppliedSeq(), fBad.part.AppliedSeq())

			// Option C comparator must report the exact logical diff!
			pSnap, err := pri.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: true})
			require.NoError(t, err)
			bSnap, err := fBad.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: true})
			require.NoError(t, err)
			diffs := CompareLogicalState(pSnap, bSnap)
			require.NotEmpty(t, diffs)
			foundSubstr := false
			for _, d := range diffs {
				if bytes.Contains([]byte(d), []byte(tc.wantDiffSubstr)) {
					foundSubstr = true
					break
				}
			}
			require.True(t, foundSubstr, "expected diff containing %q, got %v", tc.wantDiffSubstr, diffs)
		})
	}
}

// TestReplicaDigestProvisionalExpiriesAsymmetricTiers is a regression test for
// Option C SnapshotLogicalState(IncludePayloads: true) across asymmetric hot
// Primary vs cold Follower replicas:
//  1. A provisional reservation expiring on a Primary hot item bumps primary-
//     local hi.ProvisionalExpiries with zero WAL ops; SnapshotLogicalState must
//     NOT report a false-positive diff against Follower.
//  2. Confirming that item (replicating ProvisionalExpiries=1 onto the lease)
//     and then requeuing/unclaiming it across hot Primary vs cold Follower must
//     NOT report a false-positive diff from itemBody header bytes or
//     ProvisionalExpiries.
func TestReplicaDigestProvisionalExpiriesAsymmetricTiers(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))

	// Follower routes almost everything directly cold (DirectColdLeadMS=1).
	flw := newTestReplica(t, 401, clk, 1, 1, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 64
		c.DirectColdLeadMS = 1
		c.ArenaMaxBytes = 4 << 20
	})
	flw.fsSpy.trackFollower.Store(true)
	flw.idxSpy.trackFollower.Store(true)

	// Primary keeps items hot (DirectColdLeadMS=60s).
	pri := newTestReplica(t, 400, clk, 1, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 64
		c.DirectColdLeadMS = 60_000
		c.ArenaMaxBytes = 4 << 20
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			return flw.part.ApplyEnvelope(ctx, env)
		}
	})

	assertParity := func(label string) (LogicalStateSnapshot, LogicalStateSnapshot) {
		t.Helper()
		pSnap, err := pri.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, err, "%s: primary snapshot", label)
		fSnap, err := flw.part.SnapshotLogicalState(ctx, LogicalSnapshotOpts{IncludePayloads: true})
		require.NoError(t, err, "%s: follower snapshot", label)
		require.Nil(t, CompareLogicalState(pSnap, fSnap), "%s: primary vs follower diffs", label)
		require.Equal(t, pSnap.Digest(), fSnap.Digest(), "%s: primary vs follower full digest", label)
		require.Zero(t, flw.part.FollowerColdPayloadReads(), "%s: follower cold reads", label)
		require.Zero(t, flw.part.FollowerExactIndexProbes(), "%s: follower exact probes", label)
		return pSnap, fSnap
	}

	ptr := makeTestPtr(7, 8, 9, 10, 1, 1)
	origAtMS := clk.NowMS() + 100
	grp := makeTestGroup(clk.NowMS(), 1)
	for i := range 2 {
		_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:        ptr,
			ItemID:         fmt.Appendf(nil, "prov-item-%d", i),
			GroupID:        grp,
			AtMS:           origAtMS,
			ConstraintKeys: fmt.Appendf(nil, "ck-%d", i),
			Payload:        bytes.Repeat([]byte{byte('A' + i)}, 1024),
		})
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, pri.part.Stats().HotItems, "primary must keep items hot")
	require.Zero(t, flw.part.Stats().HotItems, "follower must route items directly cold")
	require.EqualValues(t, 2, flw.part.Stats().ColdItems, "follower must hold both items cold")

	// (a) Provisional reservation expires on Primary hot items via DRAM Scavenge
	// (0 WAL ops, bumping primary-local hi.ProvisionalExpiries from 0 -> 1).
	clk.Advance(200 * time.Millisecond)
	provClaim, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    2,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "prov-worker-1",
	})
	require.NoError(t, err)
	require.Len(t, provClaim.Items, 2)

	clk.Advance(6 * time.Second)
	scavResp, err := pri.part.Scavenge(ctx, queue.ScavengeReq{})
	require.NoError(t, err)
	require.Equal(t, 2, scavResp.ProvisionalRequeued)

	assertParity("after-primary-local-provisional-expiry")

	// (b) Re-reserve provisionally, confirm both leases (replicating
	// ProvisionalExpiries=1 onto InProgEntry), then requeue item 0 at the same
	// AtMS and unclaim+park item 1 without AtMS override.
	provClaim2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    2,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "prov-worker-2",
	})
	require.NoError(t, err)
	require.Len(t, provClaim2.Items, 2)
	require.EqualValues(t, 1, provClaim2.Items[0].ProvisionalExpiries)
	require.EqualValues(t, 1, provClaim2.Items[1].ProvisionalExpiries)

	conf0, err := pri.part.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey:    provClaim2.Items[0].ItemKey,
		Token:      provClaim2.Items[0].Token,
		LeaseTTLMS: 30_000,
		ClientID:   "prov-worker-2",
	})
	require.NoError(t, err)
	conf1, err := pri.part.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey:    provClaim2.Items[1].ItemKey,
		Token:      provClaim2.Items[1].Token,
		LeaseTTLMS: 30_000,
		ClientID:   "prov-worker-2",
	})
	require.NoError(t, err)

	// While leased, ProvisionalExpiries==1 is replicated on LogicalLeaseSnapshot.
	pLeased, _ := assertParity("while-confirmed-with-provisional-expiry")
	require.Len(t, pLeased.Leases, 2)
	for _, l := range pLeased.Leases {
		require.EqualValues(t, 1, l.ProvisionalExpiries)
	}

	// Requeue item 0 at origAtMS (cold Follower reuses existing coldlog record
	// with body.ProvisionalExpiries=0; hot Primary updates hot item/body).
	require.NoError(t, pri.part.Requeue(ctx, RequeueReq{
		ItemKey: provClaim2.Items[0].ItemKey,
		Token:   conf0.Token,
		NewAtMS: origAtMS,
	}))
	// UnclaimAndPark item 1 without AtMS override (same hot vs cold asymmetry).
	require.NoError(t, pri.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr,
		Items: []queue.AckLeaseReq{{
			ItemIDHash:   provClaim2.Items[1].ItemKey,
			LeaseToken:   conf1.Token.Token,
			LogicalToken: conf1.Token,
			ClientID:     "prov-worker-2",
		}},
		ParkWakeAtMS: clk.NowMS() + 10_000,
		ClientID:     "prov-worker-2",
	}))

	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	require.NoError(t, pri.part.EmitReplicaDigest(ctx))
	require.EqualValues(t, 1, pri.part.DigestChecks())
	require.EqualValues(t, 1, flw.part.DigestChecks())
	require.Zero(t, pri.part.DigestMismatches())
	require.Zero(t, flw.part.DigestMismatches())

	pAfter, _ := assertParity("after-requeue-and-unclaim-with-provisional-expiry")
	require.Len(t, pAfter.Items, 2)
	for _, it := range pAfter.Items {
		require.True(t, it.HasPayloadHash)
	}
}

// TestTrackerDigestAtDuplicateFIFOHeapEntries verifies that duplicate
// {ptr, expSec} entries in trackerStore.fifoHeap (e.g. from saturated uint32
// expiry timestamps or repeated identical heap pushes) never double-subtract
// fifoPointerDigest in DigestAt.
func TestTrackerDigestAtDuplicateFIFOHeapEntries(t *testing.T) {
	tr := newTrackerStore()
	ptrExp1 := makeTestPtr(1, 2, 3, 4, 1, 1)
	ptrExp2 := makeTestPtr(1, 2, 3, 4, 1, 2)
	ptrLive := makeTestPtr(1, 2, 3, 4, 1, 3)

	const expSec uint32 = 1000
	tr.markFIFO(ptrExp1, expSec)
	tr.markFIFO(ptrExp2, expSec)
	tr.markFIFO(ptrLive, expSec+500)

	// Inject duplicate {ptr, expSec} entries directly into fifoHeap (matching
	// what occurs when a saturated uint32 expiry is re-pushed).
	tr.mu.Lock()
	tr.fifoHeapPushLocked(fifoExpireCandidate{ptr: ptrExp1, expSec: expSec})
	tr.fifoHeapPushLocked(fifoExpireCandidate{ptr: ptrExp1, expSec: expSec})
	tr.fifoHeapPushLocked(fifoExpireCandidate{ptr: ptrExp2, expSec: expSec})
	tr.mu.Unlock()

	nowSec := expSec + 10
	want := tr.RecomputeDigestAt(nowSec)
	got1 := tr.DigestAt(nowSec)
	got2 := tr.DigestAt(nowSec)
	require.Equal(t, want, got1, "first DigestAt must match RecomputeDigestAt despite duplicate heap entries")
	require.Equal(t, want, got2, "repeated DigestAt must remain stable")
	require.NoError(t, tr.VerifyDigest())
}
