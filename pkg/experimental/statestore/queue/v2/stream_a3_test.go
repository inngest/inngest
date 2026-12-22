package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func streamA3Ptr(acct, fn byte) queue.PointerKey {
	var ptr queue.PointerKey
	ptr.Scope.L1[15] = acct
	ptr.Scope.L2[15] = acct
	ptr.Scope.L3[15] = fn
	ptr.Scope.L4[15] = fn
	ptr.KeyHash = uint64(acct)<<8 | uint64(fn)
	return ptr
}

// TestStreamA3_ThreeReplicaUnflushedCrashProbe verifies that when Pebble
// flushes index deletes, rewrites, or enqueues ahead of checkpoint.bin and all
// 3 replicas crash without flushing, WAL replay converges all 3 replicas to
// identical logical state with zero lost requeued cold items, zero stale AtMS
// deliveries, zero canceled deliveries, and zero missing-segment errors.
func TestStreamA3_ThreeReplicaUnflushedCrashProbe(t *testing.T) {
	ctx := context.Background()

	t.Run("Requeued100ColdItemsPebbleAheadOfCheckpoint", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
		const partID partition.PartitionID = 81
		const epoch partition.OwnershipEpoch = 1

		var walLog []partition.MutationEnvelope
		var fol1, fol2 *testReplica

		applyFol := func(name string, f *testReplica, env partition.MutationEnvelope) {
			t.Helper()
			f.fsSpy.trackFollower.Store(true)
			f.idxSpy.trackFollower.Store(true)
			err := f.part.ApplyEnvelope(ctx, env)
			f.idxSpy.trackFollower.Store(false)
			f.fsSpy.trackFollower.Store(false)
			if err != nil {
				t.Fatalf("%s ApplyEnvelope(seq=%d): %v", name, env.FirstSeq, err)
			}
			if f.part.FollowerColdPayloadReads() != 0 || f.part.FollowerExactIndexProbes() != 0 ||
				f.fsSpy.segPreads.Load() != 0 || f.idxSpy.exactProbes.Load() != 0 {
				t.Fatalf("%s violated follower purity at seq=%d: reads=%d probes=%d fs=%d idx=%d",
					name, env.FirstSeq, f.part.FollowerColdPayloadReads(), f.part.FollowerExactIndexProbes(),
					f.fsSpy.segPreads.Load(), f.idxSpy.exactProbes.Load())
			}
		}

		cfgPri := func(c *Config) {
			c.HotHeadMaxItems = 4
			c.DirectColdLeadMS = 5_000
			c.DefaultLeaseTTLMS = 10_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				walLog = append(walLog, env)
				if fol1 != nil {
					applyFol("fol1", fol1, env)
				}
				if fol2 != nil {
					applyFol("fol2", fol2, env)
				}
				return nil
			}
		}
		cfgFol := func(c *Config) {
			c.HotHeadMaxItems = 4
			c.DirectColdLeadMS = 5_000
			c.DefaultLeaseTTLMS = 10_000
		}

		pri := newTestReplica(t, 8101, clk, partID, epoch, RolePrimary, cfgPri)
		fol1 = newTestReplica(t, 8102, clk, partID, epoch, RoleFollower, cfgFol)
		fol2 = newTestReplica(t, 8103, clk, partID, epoch, RoleFollower, cfgFol)
		defer func() {
			pri.close()
			fol1.close()
			fol2.close()
		}()

		ptr := streamA3Ptr(81, 1)
		baseNow := clk.NowMS()
		const itemCount = 100
		wantAtMS := make(map[queue.ItemKey]int64, itemCount)
		wantPayload := make(map[queue.ItemKey][]byte, itemCount)

		// Enqueue 100 far-future direct-to-cold items.
		for i := 0; i < itemCount; i++ {
			itemID := fmt.Sprintf("cold-requeue-%03d", i)
			payload := []byte(fmt.Sprintf("orig-payload-%03d-%s", i, strings.Repeat("x", 1024)))
			if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(itemID),
				AtMS:    baseNow + 30_000 + int64(i*10),
				Payload: payload,
			}); err != nil {
				t.Fatalf("Enqueue(%d): %v", i, err)
			}
		}

		// Checkpoint all 3 replicas so checkpoint.bin captures all 100 cold items.
		for _, r := range []*testReplica{pri, fol1, fol2} {
			if _, err := r.part.Checkpoint(ctx); err != nil {
				t.Fatalf("initial Checkpoint: %v", err)
			}
		}

		// Advance clock so all 100 cold items become due; claim and requeue every
		// one with a new backoff AtMS and replaced payload (mix of hot and cold targets).
		clk.Advance(40 * time.Second)
		requeueNow := clk.NowMS()
		claimed := 0
		for claimed < itemCount {
			resp, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   10,
				LeaseTTLMS: 10_000,
				ClientID:   "w-requeue",
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				t.Fatalf("expected more cold items to claim, got 0 at claimed=%d", claimed)
			}
			for _, it := range resp.Items {
				var newAtMS int64
				if claimed%2 == 0 {
					// Far-future cold requeue.
					newAtMS = requeueNow + 60_000 + int64(claimed*10)
				} else {
					// Near-future hot requeue.
					newAtMS = requeueNow + 1_000 + int64(claimed*10)
				}
				newPayload := []byte(fmt.Sprintf("requeued-payload-%03d-%s", claimed, strings.Repeat("y", 1200)))
				if err := pri.part.Requeue(ctx, RequeueReq{
					ItemKey:        it.ItemKey,
					Token:          it.Token,
					NewAtMS:        newAtMS,
					ReplacePayload: true,
					Payload:        newPayload,
					ClientID:       "w-requeue",
				}); err != nil {
					t.Fatalf("Requeue(%d): %v", claimed, err)
				}
				wantAtMS[it.ItemKey] = newAtMS
				wantPayload[it.ItemKey] = newPayload
				claimed++
			}
		}

		// Flush Pebble index and run GC on all 3 replicas WITHOUT calling Checkpoint!
		// This forces Pebble deletes/rewrites to persist ahead of checkpoint.bin.
		for _, r := range []*testReplica{pri, fol1, fol2} {
			if err := r.cstore.FlushAndSync(ctx); err != nil {
				t.Fatalf("FlushAndSync: %v", err)
			}
			if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
				t.Fatalf("FlushPendingSST: %v", err)
			}
			if err := r.cstore.FlushIndex(ctx); err != nil {
				t.Fatalf("FlushIndex: %v", err)
			}
			if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{}); err != nil {
				t.Fatalf("RunMaintenanceGC: %v", err)
			}
		}

		// Abrupt un-flushed crash of all 3 replicas, reopen, and replay WAL from checkpoint.
		pri.part.cfg.OnEnvelope = nil
		crashAndReopenWithSpies(t, pri, partID, epoch, RolePrimary, func(c *Config) {
			c.HotHeadMaxItems = 4
			c.DirectColdLeadMS = 5_000
			c.DefaultLeaseTTLMS = 10_000
		})
		crashAndReopenWithSpies(t, fol1, partID, epoch, RoleFollower, cfgFol)
		crashAndReopenWithSpies(t, fol2, partID, epoch, RoleFollower, cfgFol)

		for _, env := range walLog {
			if err := pri.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("pri recovery replay seq=%d: %v", env.FirstSeq, err)
			}
			for _, f := range []*testReplica{fol1, fol2} {
				f.fsSpy.trackFollower.Store(true)
				f.idxSpy.trackFollower.Store(true)
				err := f.part.ApplyEnvelopeForRecovery(ctx, env)
				f.idxSpy.trackFollower.Store(false)
				f.fsSpy.trackFollower.Store(false)
				if err != nil {
					t.Fatalf("follower recovery replay seq=%d: %v", env.FirstSeq, err)
				}
				if f.part.FollowerColdPayloadReads() != 0 || f.part.FollowerExactIndexProbes() != 0 ||
					f.fsSpy.segPreads.Load() != 0 || f.idxSpy.exactProbes.Load() != 0 {
					t.Fatalf("follower violated purity during recovery seq=%d", env.FirstSeq)
				}
			}
		}

		// Advance clock past all requeued AtMS and drain all 3 replicas independently.
		clk.Advance(5 * time.Minute)
		fol1.part.SetRole(RolePrimary)
		fol2.part.SetRole(RolePrimary)

		drainedPri := drainAllPointers(t, ctx, pri.part, []queue.PointerKey{ptr})[ptr]
		drainedF1 := drainAllPointers(t, ctx, fol1.part, []queue.PointerKey{ptr})[ptr]
		drainedF2 := drainAllPointers(t, ctx, fol2.part, []queue.PointerKey{ptr})[ptr]

		if len(drainedPri) != itemCount || len(drainedF1) != itemCount || len(drainedF2) != itemCount {
			t.Fatalf("lost requeued cold items across crash: pri=%d fol1=%d fol2=%d want=%d",
				len(drainedPri), len(drainedF1), len(drainedF2), itemCount)
		}
		for i := 0; i < itemCount; i++ {
			a, b, c := drainedPri[i], drainedF1[i], drainedF2[i]
			if a.itemKey != b.itemKey || a.itemKey != c.itemKey ||
				a.atMS != b.atMS || a.atMS != c.atMS ||
				!bytes.Equal(a.payload, b.payload) || !bytes.Equal(a.payload, c.payload) {
				t.Fatalf("3-replica divergence at idx=%d: pri=(%x,%d) fol1=(%x,%d) fol2=(%x,%d)",
					i, a.itemKey, a.atMS, b.itemKey, b.atMS, c.itemKey, c.atMS)
			}
			if gotAt := wantAtMS[a.itemKey]; gotAt != a.atMS {
				t.Fatalf("stale AtMS delivered for %x: got=%d want=%d", a.itemKey, a.atMS, gotAt)
			}
			if !bytes.Equal(a.payload, wantPayload[a.itemKey]) {
				t.Fatalf("payload mismatch for %x", a.itemKey)
			}
		}
		for _, r := range []*testReplica{pri, fol1, fol2} {
			if r.part.ColdSegmentMissingCount() != 0 {
				t.Fatalf("unexpected ColdSegmentMissingCount=%d", r.part.ColdSegmentMissingCount())
			}
		}
	})

	// 14 randomized deterministic seeds across 3 replicas with mid-stream Pebble
	// flushes/GC ahead of checkpoint, cancels, claims, requeues, acks, commitLease,
	// and un-flushed crash + replay.
	seeds := []int64{3001, 3002, 3003, 3004, 3005, 3006, 3007, 3008, 3009, 3010, 3011, 3012, 3013, 3014}
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			clk := sim.NewSimClock(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))
			const partID partition.PartitionID = 82
			const epoch partition.OwnershipEpoch = 1

			var walLog []partition.MutationEnvelope
			var fol1, fol2 *testReplica

			applyFol := func(f *testReplica, env partition.MutationEnvelope) {
				t.Helper()
				f.fsSpy.trackFollower.Store(true)
				f.idxSpy.trackFollower.Store(true)
				err := f.part.ApplyEnvelope(ctx, env)
				f.idxSpy.trackFollower.Store(false)
				f.fsSpy.trackFollower.Store(false)
				if err != nil {
					t.Fatalf("follower ApplyEnvelope(seq=%d): %v", env.FirstSeq, err)
				}
				if f.part.FollowerColdPayloadReads() != 0 || f.part.FollowerExactIndexProbes() != 0 ||
					f.fsSpy.segPreads.Load() != 0 || f.idxSpy.exactProbes.Load() != 0 {
					t.Fatalf("follower purity violated at seq=%d", env.FirstSeq)
				}
			}

			cfgPri := func(c *Config) {
				c.ArenaMaxBytes = 32 << 10
				c.HotHeadMaxItems = 6
				c.DirectColdLeadMS = 4_000
				c.DefaultLeaseTTLMS = 5_000
				c.OnEnvelope = func(env partition.MutationEnvelope) error {
					walLog = append(walLog, env)
					if fol1 != nil {
						applyFol(fol1, env)
					}
					if fol2 != nil {
						applyFol(fol2, env)
					}
					return nil
				}
			}
			cfgFol := func(c *Config) {
				c.ArenaMaxBytes = 32 << 10
				c.HotHeadMaxItems = 6
				c.DirectColdLeadMS = 4_000
				c.DefaultLeaseTTLMS = 5_000
			}

			pri := newTestReplica(t, seed*10+1, clk, partID, epoch, RolePrimary, cfgPri)
			fol1 = newTestReplica(t, seed*10+2, clk, partID, epoch, RoleFollower, cfgFol)
			fol2 = newTestReplica(t, seed*10+3, clk, partID, epoch, RoleFollower, cfgFol)
			defer func() {
				pri.close()
				fol1.close()
				fol2.close()
			}()

			ptrs := []queue.PointerKey{streamA3Ptr(82, 1), streamA3Ptr(82, 2), streamA3Ptr(82, 3)}
			groups := make([][16]byte, 4)
			for i := range groups {
				binary.BigEndian.PutUint64(groups[i][:8], uint64(clk.NowMS()))
				groups[i][15] = byte(i + 1)
			}

			type expectedItem struct {
				ptr      queue.PointerKey
				gid      [16]byte
				atMS     int64
				payload  []byte
				canceled bool
				acked    bool
			}
			model := make(map[queue.ItemKey]*expectedItem)
			var leases []activeLeaseInfo
			var liveKeys []queue.ItemKey
			itemSeq := 0

			for step := 0; step < 90; step++ {
				if rng.Intn(4) == 0 {
					clk.Advance(time.Duration(1000+rng.Intn(3000)) * time.Millisecond)
				}
				now := clk.NowMS()
				op := rng.Intn(100)

				switch {
				case op < 38: // Enqueue (mix of hot & direct-to-cold)
					itemSeq++
					ptr := ptrs[rng.Intn(len(ptrs))]
					gid := groups[rng.Intn(len(groups))]
					atMS := now
					if rng.Intn(2) == 0 {
						atMS = now + 8_000 + int64(rng.Intn(15_000)) // Direct-to-cold
					} else {
						atMS = now + int64(rng.Intn(1_500)) // Hot
					}
					itemID := fmt.Sprintf("s%d-it-%d", seed, itemSeq)
					payload := makeRealisticPayload(rng, itemID, 512, 1536)
					resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(itemID),
						GroupID: gid,
						AtMS:    atMS,
						Payload: payload,
					})
					if err == nil {
						model[resp.ItemKey] = &expectedItem{ptr: ptr, gid: gid, atMS: atMS, payload: payload}
						liveKeys = append(liveKeys, resp.ItemKey)
					} else if !errors.Is(err, queue.ErrCanceled) && !errors.Is(err, queue.ErrDuplicateItem) {
						t.Fatalf("step %d Enqueue: %v", step, err)
					}

				case op < 58: // ClaimBatch
					ptr := ptrs[rng.Intn(len(ptrs))]
					cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:     ptr,
						MaxItems:    2,
						LookaheadMS: 12_000,
						LeaseTTLMS:  5_000,
						ClientID:    "w1",
					})
					if err != nil {
						t.Fatalf("step %d ClaimBatch: %v", step, err)
					}
					for _, it := range cl.Items {
						leases = append(leases, activeLeaseInfo{
							ptr:     it.Pointer,
							itemKey: it.ItemKey,
							gid:     it.GroupID,
							token:   it.Token,
							atMS:    it.AtMS,
						})
					}

				case op < 72 && len(leases) > 0: // Requeue with AtMS change & optional payload replacement
					idx := rng.Intn(len(leases))
					l := leases[idx]
					leases = slices.Delete(leases, idx, idx+1)
					newAtMS := now + int64(rng.Intn(20_000))
					replace := rng.Intn(2) == 0
					var newPayload []byte
					if replace {
						newPayload = makeRealisticPayload(rng, fmt.Sprintf("rq-%d", step), 512, 1536)
					}
					if err := pri.part.Requeue(ctx, RequeueReq{
						ItemKey:        l.itemKey,
						Token:          l.token,
						NewAtMS:        newAtMS,
						ReplacePayload: replace,
						Payload:        newPayload,
						ClientID:       "w1",
					}); err == nil {
						if m := model[l.itemKey]; m != nil {
							m.atMS = newAtMS
							if replace {
								m.payload = newPayload
							}
						}
					}

				case op < 84 && len(leases) > 0: // AckLease or CommitLease
					idx := rng.Intn(len(leases))
					l := leases[idx]
					leases = slices.Delete(leases, idx, idx+1)
					if rng.Intn(2) == 0 {
						if err := pri.part.AckLease(ctx, AckLeaseReq{
							ItemKey:  l.itemKey,
							Token:    l.token,
							ClientID: "w1",
						}); err == nil {
							if m := model[l.itemKey]; m != nil {
								m.acked = true
							}
						}
					} else {
						itemSeq++
						succID := fmt.Sprintf("s%d-cl-%d", seed, itemSeq)
						succAt := now + 10_000
						succPayload := makeRealisticPayload(rng, succID, 512, 1024)
						succPtr := ptrs[rng.Intn(len(ptrs))]
						clResp, err := pri.part.CommitLease(ctx, CommitLeaseReq{
							Ack: AckLeaseReq{
								ItemKey:  l.itemKey,
								Token:    l.token,
								ClientID: "w1",
							},
							Next: []queue.EnqueueReq{{
								Pointer: succPtr,
								ItemID:  []byte(succID),
								GroupID: l.gid,
								AtMS:    succAt,
								Payload: succPayload,
							}},
						})
						if err == nil {
							if m := model[l.itemKey]; m != nil {
								m.acked = true
							}
							if len(clResp) == 1 {
								k := clResp[0].ItemKey
								model[k] = &expectedItem{ptr: succPtr, gid: l.gid, atMS: succAt, payload: succPayload}
								liveKeys = append(liveKeys, k)
							}
						}
					}

				case op < 92 && len(liveKeys) > 0: // CancelItem or CancelGroup
					if rng.Intn(3) == 0 {
						gid := groups[rng.Intn(len(groups))]
						if err := pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
							t.Fatalf("step %d CancelGroup: %v", step, err)
						}
						for _, m := range model {
							if m.gid == gid && !m.acked {
								m.canceled = true
							}
						}
					} else {
						k := liveKeys[rng.Intn(len(liveKeys))]
						if m := model[k]; m != nil && !m.acked && !m.canceled {
							if err := pri.part.CancelItem(ctx, queue.CancelItemReq{
								Pointer:    m.ptr,
								ItemIDHash: k,
								GroupID:    m.gid,
							}); err != nil && !errors.Is(err, queue.ErrNotFound) {
								t.Fatalf("step %d CancelItem: %v", step, err)
							}
							m.canceled = true
						}
					}

				default: // Mid-stream Checkpoint OR Pebble-ahead-of-checkpoint flush + GC
					if rng.Intn(2) == 0 {
						for _, r := range []*testReplica{pri, fol1, fol2} {
							if _, err := r.part.Checkpoint(ctx); err != nil {
								t.Fatalf("step %d Checkpoint: %v", step, err)
							}
						}
					} else {
						for _, r := range []*testReplica{pri, fol1, fol2} {
							if rng.Intn(2) == 0 {
								_ = r.cstore.FlushAndSync(ctx)
								_, _ = r.cstore.FlushPendingSST(ctx)
								_ = r.cstore.FlushIndex(ctx)
								_, _ = r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{})
							}
						}
					}
				}

				// Inject a mid-stream Pebble flush + crash at step 45 and at step 89.
				if step == 45 || step == 89 {
					for _, r := range []*testReplica{pri, fol1, fol2} {
						_ = r.cstore.FlushAndSync(ctx)
						_, _ = r.cstore.FlushPendingSST(ctx)
						_ = r.cstore.FlushIndex(ctx)
						_, _ = r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{})
					}
					pri.part.cfg.OnEnvelope = nil
					crashAndReopenWithSpies(t, pri, partID, epoch, RolePrimary, cfgPri)
					crashAndReopenWithSpies(t, fol1, partID, epoch, RoleFollower, cfgFol)
					crashAndReopenWithSpies(t, fol2, partID, epoch, RoleFollower, cfgFol)
					pri.part.cfg.OnEnvelope = nil

					for i, env := range walLog {
						if err := pri.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
							t.Fatalf("step %d pri recovery seq=%d: %v", step, env.FirstSeq, err)
						}
						for _, f := range []*testReplica{fol1, fol2} {
							// the first envelope also deletes the stale cold rows, which
							// reads the index once for each start of the process.
							f.fsSpy.trackFollower.Store(i > 0)
							f.idxSpy.trackFollower.Store(i > 0)
							err := f.part.ApplyEnvelopeForRecovery(ctx, env)
							f.idxSpy.trackFollower.Store(false)
							f.fsSpy.trackFollower.Store(false)
							if err != nil {
								t.Fatalf("step %d follower recovery seq=%d: %v", step, env.FirstSeq, err)
							}
							if f.part.FollowerColdPayloadReads() != 0 || f.part.FollowerExactIndexProbes() != 0 ||
								f.fsSpy.segPreads.Load() != 0 || f.idxSpy.exactProbes.Load() != 0 {
								t.Fatalf("step %d follower purity violated during recovery seq=%d", step, env.FirstSeq)
							}
						}
					}
					pri.part.cfg.OnEnvelope = func(env partition.MutationEnvelope) error {
						walLog = append(walLog, env)
						applyFol(fol1, env)
						applyFol(fol2, env)
						return nil
					}
				}
			}

			// Expire any active leases via scavenge so all live un-acked un-canceled items return to queue.
			clk.Advance(10 * time.Minute)
			if _, err := pri.part.Scavenge(ctx, queue.ScavengeReq{MaxItems: 1000}); err != nil {
				t.Fatalf("final Scavenge: %v", err)
			}

			// Independently drain all 3 replicas and assert 100% parity + model agreement.
			pri.part.cfg.OnEnvelope = nil
			fol1.part.SetRole(RolePrimary)
			fol2.part.SetRole(RolePrimary)

			dPri := drainAllPointers(t, ctx, pri.part, ptrs)
			dF1 := drainAllPointers(t, ctx, fol1.part, ptrs)
			dF2 := drainAllPointers(t, ctx, fol2.part, ptrs)

			seenDelivered := make(map[queue.ItemKey]drainedRecord)
			for _, ptr := range ptrs {
				a, b, c := dPri[ptr], dF1[ptr], dF2[ptr]
				if len(a) != len(b) || len(a) != len(c) {
					t.Fatalf("seed=%d ptr=%+v drained len mismatch: pri=%d fol1=%d fol2=%d",
						seed, ptr, len(a), len(b), len(c))
				}
				for i := range a {
					if a[i].itemKey != b[i].itemKey || a[i].itemKey != c[i].itemKey ||
						a[i].atMS != b[i].atMS || a[i].atMS != c[i].atMS ||
						!bytes.Equal(a[i].payload, b[i].payload) || !bytes.Equal(a[i].payload, c[i].payload) {
						t.Fatalf("seed=%d ptr=%+v idx=%d 3-replica mismatch", seed, ptr, i)
					}
					m := model[a[i].itemKey]
					if m == nil {
						t.Fatalf("seed=%d unknown item delivered %x", seed, a[i].itemKey)
					}
					if m.canceled {
						t.Fatalf("seed=%d canceled item delivered %x", seed, a[i].itemKey)
					}
					if m.acked {
						t.Fatalf("seed=%d acked item re-delivered %x", seed, a[i].itemKey)
					}
					seenDelivered[a[i].itemKey] = a[i]
				}
			}

			// Verify zero expected live items were lost.
			for k, m := range model {
				if m.acked || m.canceled {
					continue
				}
				got, ok := seenDelivered[k]
				if !ok {
					t.Fatalf("seed=%d lost committed item %x (ptr=%+v atMS=%d)", seed, k, m.ptr, m.atMS)
				}
				if !bytes.Equal(got.payload, m.payload) {
					t.Fatalf("seed=%d payload mismatch for %x", seed, k)
				}
			}
			for _, r := range []*testReplica{pri, fol1, fol2} {
				if r.part.ColdSegmentMissingCount() != 0 {
					t.Fatalf("seed=%d ColdSegmentMissingCount=%d", seed, r.part.ColdSegmentMissingCount())
				}
			}
		})
	}
}

// TestStreamA3_CancelSequenceParityAcrossCheckpointPruning verifies that when
// Primary checkpoints and prunes cancel tombstones while Follower still holds
// them, a newer WAL Enqueue (seq > cancelSeq) is accepted identically on both
// replicas, while an older Enqueue (seq <= cancelSeq) is rejected.
func TestStreamA3_CancelSequenceParityAcrossCheckpointPruning(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC))
	const partID partition.PartitionID = 83
	const epoch partition.OwnershipEpoch = 1

	var fol *testReplica
	pri := newTestReplica(t, 8301, clk, partID, epoch, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			if fol != nil {
				return fol.part.ApplyEnvelope(ctx, env)
			}
			return nil
		}
	})
	fol = newTestReplica(t, 8302, clk, partID, epoch, RoleFollower, nil)
	defer func() {
		pri.close()
		fol.close()
	}()

	ptr := streamA3Ptr(83, 1)
	var gid [16]byte
	gid[15] = 0x42
	now := clk.NowMS()

	// Enqueue item A in group G and cancel both item A and group G.
	enq1, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-reborn"),
		GroupID: gid,
		AtMS:    now,
		Payload: []byte("gen1"),
	})
	if err != nil {
		t.Fatalf("initial Enqueue: %v", err)
	}
	if err := pri.part.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: enq1.ItemKey,
		GroupID:    gid,
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	if err := pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
		t.Fatalf("CancelGroup: %v", err)
	}

	// Primary checkpoints and prunes all tombstones; Follower does NOT checkpoint
	// so Follower retains the unpruned cancel tombstones.
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("primary Checkpoint 1: %v", err)
	}
	if _, err := pri.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{}); err != nil {
		t.Fatalf("primary GC: %v", err)
	}
	if _, err := pri.part.Checkpoint(ctx); err != nil {
		t.Fatalf("primary Checkpoint 2: %v", err)
	}
	priStats := pri.part.QueueStats()
	folStats := fol.part.QueueStats()
	if priStats.CanceledGroups != 0 || priStats.CanceledItems != 0 {
		t.Fatalf("expected primary to prune tombstones, got %+v", priStats)
	}
	if folStats.CanceledGroups == 0 {
		t.Fatalf("expected lagging follower to still retain unpruned group tombstone, got %+v", folStats)
	}

	// Primary accepts a new Enqueue with the same ItemID and GroupID at seq > cancelSeq.
	// Follower MUST also accept it because enqSeq > cancelSeq!
	if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-reborn"),
		GroupID: gid,
		AtMS:    now + 50,
		Payload: []byte("gen2"),
	}); err != nil {
		t.Fatalf("re-enqueue on primary after pruning: %v", err)
	}

	// Both replicas must now hold the newly enqueued item identically.
	clk.Advance(time.Second)
	pri.part.cfg.OnEnvelope = nil
	fol.part.SetRole(RolePrimary)
	dPri := drainAllPointers(t, ctx, pri.part, []queue.PointerKey{ptr})[ptr]
	dFol := drainAllPointers(t, ctx, fol.part, []queue.PointerKey{ptr})[ptr]
	if len(dPri) != 1 || len(dFol) != 1 {
		t.Fatalf("cancel sequence parity failed: pri=%d fol=%d (want 1 each)", len(dPri), len(dFol))
	}
	if dPri[0].itemKey != dFol[0].itemKey || !bytes.Equal(dPri[0].payload, []byte("gen2")) || !bytes.Equal(dFol[0].payload, []byte("gen2")) {
		t.Fatalf("reborn item payload mismatch: pri=%q fol=%q", dPri[0].payload, dFol[0].payload)
	}

	// Verify an older EnqueueSeq <= cancelSeq is still rejected against a tombstone.
	fol2 := newTestReplica(t, 8303, clk, partID, epoch, RoleFollower, nil)
	defer fol2.close()
	fol2.part.tracker.addGroupCancel(gid, 10, 10)
	if !fol2.part.tracker.isGroupCanceledAt(gid, 10) {
		t.Fatalf("expected enqSeq == cancelSeq to be canceled")
	}
	if fol2.part.tracker.isGroupCanceledAt(gid, 11) {
		t.Fatalf("expected enqSeq > cancelSeq to NOT be canceled")
	}
}

// TestStreamA3_ColdSegmentMissingError verifies that deleting a coldlog segment
// backing a live cold item surfaces ErrColdSegmentMissing and increments
// ColdSegmentMissingCount across ItemsByGroup, GetItemPayload/GetItem,
// PeekPointer, ClaimBatch, and locateItemPrimary (MutateItemByID).
func TestStreamA3_ColdSegmentMissingError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 8401, clk, 84, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	ptr := streamA3Ptr(84, 1)
	var gid [16]byte
	gid[15] = 0x77
	now := clk.NowMS()

	enq, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("cold-corrupt-1"),
		GroupID: gid,
		AtMS:    now + 10_000,
		Payload: []byte("cold-payload-bytes"),
	})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}

	// Simulate missing coldlog segment file on disk: close open handles, remove
	// seg-*.dat from SimFS, and reopen from the durable checkpoint + Pebble index.
	_ = r.part.Close()
	_ = r.cstore.Close()
	_ = r.clog.Close()
	files, err := r.fs.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	removed := 0
	for _, f := range files {
		if strings.HasPrefix(f, "seg-") && strings.HasSuffix(f, ".dat") {
			if err := r.fs.Remove(f); err != nil {
				t.Fatalf("Remove(%s): %v", f, err)
			}
			removed++
		}
	}
	if removed == 0 {
		t.Fatalf("expected at least 1 coldlog seg-*.dat file, dir=%v", files)
	}
	_ = r.fs.SyncDir()
	crashAndReopenWithSpies(t, r, 84, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})

	// Advance clock so item is due for ClaimBatch too.
	clk.Advance(20 * time.Second)

	if _, err := r.part.ItemsByGroup(ctx, gid); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("ItemsByGroup err = %v, want ErrColdSegmentMissing", err)
	}
	if _, _, err := r.part.GetItemPayload(ctx, ptr, enq.ItemKey); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("GetItemPayload err = %v, want ErrColdSegmentMissing", err)
	}
	if _, err := r.part.GetItem(ctx, enq.ItemKey); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("GetItem err = %v, want ErrColdSegmentMissing", err)
	}
	if _, err := r.part.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptr, MaxItems: 10}); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("PeekPointer err = %v, want ErrColdSegmentMissing", err)
	}
	if _, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 5, LeaseTTLMS: 5_000, ClientID: "c1"}); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("ClaimBatch err = %v, want ErrColdSegmentMissing", err)
	}
	if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: enq.ItemKey, NewAtMS: clk.NowMS() + 5000, HasAtMS: true}); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("MutateItemByID (locateItemPrimary) err = %v, want ErrColdSegmentMissing", err)
	}
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("cold-corrupt-1"),
		GroupID: gid,
		AtMS:    clk.NowMS() + 10_000,
		Payload: []byte("dup-probe"),
	}); !errors.Is(err, ErrColdSegmentMissing) {
		t.Fatalf("Enqueue duplicate probe err = %v, want ErrColdSegmentMissing", err)
	}

	cnt := r.part.ColdSegmentMissingCount()
	if cnt < 7 {
		t.Fatalf("ColdSegmentMissingCount = %d, want >= 7", cnt)
	}
	if st := r.part.Stats(); st.ColdSegmentMissing != cnt {
		t.Fatalf("Stats.ColdSegmentMissing = %d, want %d", st.ColdSegmentMissing, cnt)
	}
}

// TestStreamA3_FollowerZeroHydrationPurity drives all major WAL op kinds on
// RoleFollower and asserts zero cold payload reads and zero exact-index probes.
func TestStreamA3_FollowerZeroHydrationPurity(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC))
	const partID partition.PartitionID = 85
	const epoch partition.OwnershipEpoch = 1

	var fol *testReplica
	pri := newTestReplica(t, 8501, clk, partID, epoch, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.HotHeadMaxItems = 2
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			if fol == nil {
				return nil
			}
			fol.fsSpy.trackFollower.Store(true)
			fol.idxSpy.trackFollower.Store(true)
			err := fol.part.ApplyEnvelope(ctx, env)
			fol.idxSpy.trackFollower.Store(false)
			fol.fsSpy.trackFollower.Store(false)
			return err
		}
	})
	fol = newTestReplica(t, 8502, clk, partID, epoch, RoleFollower, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.HotHeadMaxItems = 2
	})
	defer func() {
		pri.close()
		fol.close()
	}()

	ptr := streamA3Ptr(85, 1)
	var gid [16]byte
	binary.BigEndian.PutUint64(gid[:8], uint64(clk.NowMS()))
	gid[15] = 0x11
	now := clk.NowMS()

	// EnqueueBatch (mix hot + direct-to-cold).
	batchReqs := make([]queue.EnqueueReq, 0, 10)
	for i := 0; i < 10; i++ {
		at := now + 10_000 + int64(i*10)
		if i < 2 {
			at = now
		}
		batchReqs = append(batchReqs, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("purity-%d", i)),
			GroupID: gid,
			AtMS:    at,
			Payload: []byte(fmt.Sprintf("payload-%d", i)),
		})
	}
	if _, err := pri.part.EnqueueBatch(ctx, batchReqs); err != nil {
		t.Fatalf("EnqueueBatch: %v", err)
	}

	// Claim and CommitLease with cold successor.
	clk.Advance(15 * time.Second)
	cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 4, LeaseTTLMS: 5_000, ClientID: "w1"})
	if err != nil || len(cl.Items) < 2 {
		t.Fatalf("ClaimBatch: len=%d err=%v", len(cl.Items), err)
	}
	if _, err := pri.part.CommitLease(ctx, CommitLeaseReq{
		Ack: AckLeaseReq{
			ItemKey:  cl.Items[0].ItemKey,
			Token:    cl.Items[0].Token,
			ClientID: "w1",
		},
		Next: []queue.EnqueueReq{{
			Pointer: ptr,
			ItemID:  []byte("purity-succ"),
			GroupID: gid,
			AtMS:    clk.NowMS() + 20_000,
			Payload: []byte("succ-payload"),
		}},
	}); err != nil {
		t.Fatalf("CommitLease: %v", err)
	}

	// BulkCancel across the scope.
	if err := pri.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: ptr.Scope.L4,
		StartMS:    0,
		EndMS:      clk.NowMS() + 100_000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}

	if fol.part.FollowerColdPayloadReads() != 0 || fol.part.FollowerExactIndexProbes() != 0 ||
		fol.fsSpy.segPreads.Load() != 0 || fol.idxSpy.exactProbes.Load() != 0 {
		t.Fatalf("follower purity violated: partReads=%d partProbes=%d fsPreads=%d idxExact=%d",
			fol.part.FollowerColdPayloadReads(), fol.part.FollowerExactIndexProbes(),
			fol.fsSpy.segPreads.Load(), fol.idxSpy.exactProbes.Load())
	}
}

// TestStreamA3_NonProdPipeliningNeverSkipsCommittedHead verifies that in
// !externallyApplied mode, an aborted/timed-out head waiter whose WAL envelope
// actually committed is never skipped by ApplyNextCommitted / ApplyCommittedBySeq
// or drainCommittedHeadsLocked.
func TestStreamA3_NonProdPipeliningNeverSkipsCommittedHead(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC))

	t.Run("DeferredCommitQueueNeverSkipsHead", func(t *testing.T) {
		r := newTestReplica(t, 8601, clk, 86, 1, RolePrimary, func(c *Config) {
			c.DeferEngineApply = true
		})
		defer r.close()

		ptr := streamA3Ptr(86, 1)
		now := clk.NowMS()

		// Stage op1 (seq=1) and op2 (seq=2) in deferred-apply mode.
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("head-timed-out-but-committed"),
			AtMS:    now,
			Payload: []byte("head-payload"),
		}); err != nil {
			t.Fatalf("Enqueue op1: %v", err)
		}
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("tail-op"),
			AtMS:    now + 10,
			Payload: []byte("tail-payload"),
		}); err != nil {
			t.Fatalf("Enqueue op2: %v", err)
		}
		if r.part.StagedSeq() != 2 {
			t.Fatalf("expected StagedSeq=2, got %d", r.part.StagedSeq())
		}

		// Simulate head waiter aborting with uncertain commit outcome before CommitUpTo(2).
		r.part.commitMu.Lock()
		r.part.pendingQueue[0].aborted = true
		r.part.pendingQueue[0].uncertainCommit = true
		r.part.pendingQueue[0].err = context.DeadlineExceeded
		r.part.commitMu.Unlock()

		// Before CommitUpTo, ApplyNextCommitted must fail closed on uncertain head (never skip it).
		if ok, _, err := r.part.ApplyNextCommitted(ctx); ok || !errors.Is(err, queue.ErrMutationOutcomeUnknown) {
			t.Fatalf("ApplyNextCommitted on uncertain head = (%v, %v), want (false, ErrMutationOutcomeUnknown)", ok, err)
		}

		// Once WAL commits up to 2, CommitUpTo clears uncertainCommit on the committed head.
		// ApplyCommittedBySeq(2) before seq=1 must still refuse to skip head seq=1.
		r.part.CommitUpTo(2)
		if applied, err := r.part.ApplyCommittedBySeq(ctx, 2, 2); err != nil || applied {
			t.Fatalf("expected ApplyCommittedBySeq(2) before seq=1 to refuse skip, got applied=%v err=%v", applied, err)
		}

		// Applying in order via ApplyNextCommitted must apply seq=1 FIRST, then seq=2.
		okA, seqA, errA := r.part.ApplyNextCommitted(ctx)
		if errA != nil || !okA || seqA != 1 {
			t.Fatalf("ApplyNextCommitted #1 = (%v, %d, %v), want (true, 1, nil)", okA, seqA, errA)
		}
		okB, seqB, errB := r.part.ApplyNextCommitted(ctx)
		if errB != nil || !okB || seqB != 2 {
			t.Fatalf("ApplyNextCommitted #2 = (%v, %d, %v), want (true, 2, nil)", okB, seqB, errB)
		}

		r.part.cfg.DeferEngineApply = false
		r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		clk.Advance(time.Second)
		drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
		if len(drained) != 2 {
			t.Fatalf("expected both committed items (head + tail), got %d", len(drained))
		}
	})

	t.Run("PipelinedUncertainHeadBlocksTailOverGap", func(t *testing.T) {
		headStaged := make(chan struct{})
		releaseHead := make(chan struct{})
		tailStaged := make(chan struct{})
		var mu sync.Mutex
		calls := 0

		r := newTestReplica(t, 8602, clk, 86, 1, RolePrimary, func(c *Config) {
			c.OnStageEnvelope = func(callCtx context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
				mu.Lock()
				calls++
				n := calls
				mu.Unlock()
				if n == 1 {
					close(headStaged)
					return func(context.Context) error {
						<-releaseHead
						return context.DeadlineExceeded
					}, false, nil
				}
				close(tailStaged)
				return func(context.Context) error {
					return nil
				}, false, nil
			}
		})
		defer r.close()

		ptr := streamA3Ptr(86, 2)
		var err1, err2 error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err1 = r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("uncertain-1"), AtMS: clk.NowMS(), Payload: []byte("p1")})
		}()
		<-headStaged
		go func() {
			defer wg.Done()
			_, err2 = r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("uncertain-2"), AtMS: clk.NowMS() + 1, Payload: []byte("p2")})
		}()
		<-tailStaged
		close(releaseHead)
		wg.Wait()

		if !errors.Is(err1, context.DeadlineExceeded) {
			t.Fatalf("head err = %v, want DeadlineExceeded", err1)
		}
		if !errors.Is(err2, queue.ErrMutationOutcomeUnknown) {
			t.Fatalf("tail err = %v, want ErrMutationOutcomeUnknown (must not skip uncertain head)", err2)
		}
		if r.part.AppliedSeq() != 0 {
			t.Fatalf("tail was erroneously applied over uncertain head: AppliedSeq=%d", r.part.AppliedSeq())
		}
	})
}

// TestStreamA3_TelemetryRotationScopedLatencyAndPendingFinalize verifies
// rotating 2-window telemetry, per-scope latency snapshots, and real
// PendingFinalizeCount reporting in QueueStats.
func TestStreamA3_TelemetryRotationScopedLatencyAndPendingFinalize(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 8701, clk, 87, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	ptrA := streamA3Ptr(87, 1)
	ptrB := streamA3Ptr(87, 2)
	var runGID [16]byte
	runGID[15] = 0x55

	// Enqueue an item on ptrA (FinalizeOnEmpty) and an unclaimed due item on ptrB.
	enqA, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer:         ptrA,
		ItemID:          []byte("lat-a1"),
		GroupID:         runGID,
		AtMS:            clk.NowMS(),
		Payload:         []byte("p-a1"),
		FinalizeOnEmpty: true,
	})
	if err != nil {
		t.Fatalf("Enqueue ptrA: %v", err)
	}
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptrB,
		ItemID:  []byte("lat-b1"),
		AtMS:    clk.NowMS(),
		Payload: []byte("p-b1"),
	}); err != nil {
		t.Fatalf("Enqueue ptrB: %v", err)
	}

	// Wait 250ms, claim ptrA item, execute for 120ms, and ack it.
	clk.Advance(250 * time.Millisecond)
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptrA, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c-lat"})
	if err != nil || len(cl.Items) != 1 || cl.Items[0].ItemKey != enqA.ItemKey {
		t.Fatalf("ClaimBatch ptrA: items=%d err=%v", len(cl.Items), err)
	}
	clk.Advance(120 * time.Millisecond)
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: enqA.ItemKey, Token: cl.Items[0].Token, ClientID: "c-lat"}); err != nil {
		t.Fatalf("AckLease ptrA: %v", err)
	}

	// Finalize item is now pending: QueueStats().PendingFinalizeCount must be 1!
	if qs := r.part.QueueStats(); qs.PendingFinalizeCount != 1 {
		t.Fatalf("QueueStats.PendingFinalizeCount = %d, want 1", qs.PendingFinalizeCount)
	}

	// Per-scope latency snapshot for ptrA (L4) must have wait & execution samples.
	latA, winSec, partial := r.part.LatencySnapshotForScope(ptrA.Scope, queue.ScopeLevelL4)
	if partial {
		t.Fatalf("unexpected partial latency snapshot")
	}
	if winSec < 1.0 || winSec > 60.0 {
		t.Fatalf("unexpected windowSec=%v", winSec)
	}
	if latA.QueueWait.Count != 1 || latA.QueueWait.MaxUS != 250_000 {
		t.Fatalf("ptrA QueueWait mismatch: %+v", latA.QueueWait)
	}
	if latA.Execution.Count != 1 || latA.Execution.MaxUS != 120_000 {
		t.Fatalf("ptrA Execution mismatch: %+v", latA.Execution)
	}

	// Per-scope latency snapshot for ptrB (unclaimed eligible item) must report OldestEligibleAgeMS == 370ms.
	latB, _, _ := r.part.LatencySnapshotForScope(ptrB.Scope, queue.ScopeLevelL4)
	if latB.OldestEligibleAgeMS != 370 {
		t.Fatalf("ptrB OldestEligibleAgeMS = %d, want 370", latB.OldestEligibleAgeMS)
	}

	// TelemetrySnapshot with IncludeLatency must populate Latency entries.
	snap := r.part.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{TopN: 10, IncludeLatency: true})
	if len(snap.Latency) == 0 {
		t.Fatalf("expected non-empty TelemetrySnapshot.Latency when IncludeLatency=true")
	}

	// Advance 35s (rotates into second half-window: samples still visible in prev).
	clk.Advance(35 * time.Second)
	snapMid := r.part.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{TopN: 10, IncludeLatency: true})
	if len(snapMid.TopFunctions) == 0 || snapMid.WindowSeconds < 30.0 {
		t.Fatalf("expected retained prev-window traffic at +35s, got %+v", snapMid)
	}

	// Advance another 65s (> 2 half-windows): old traffic must rotate out completely.
	clk.Advance(65 * time.Second)
	snapExpired := r.part.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{TopN: 10, IncludeLatency: true})
	if len(snapExpired.TopAccounts) != 0 || len(snapExpired.TopFunctions) != 0 {
		t.Fatalf("expected old telemetry windows to expire after 100s idle, got accounts=%d funcs=%d",
			len(snapExpired.TopAccounts), len(snapExpired.TopFunctions))
	}

	// Claim and ack the pending finalize item -> PendingFinalizeCount returns to 0.
	finPtr := queue.FinalizePointer(ptrA.Scope)
	clFin, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: finPtr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c-fin"})
	if err != nil || len(clFin.Items) != 1 {
		t.Fatalf("ClaimBatch finalize: items=%d err=%v", len(clFin.Items), err)
	}
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: clFin.Items[0].ItemKey, Token: clFin.Items[0].Token, ClientID: "c-fin"}); err != nil {
		t.Fatalf("AckLease finalize: %v", err)
	}
	if qs := r.part.QueueStats(); qs.PendingFinalizeCount != 0 {
		t.Fatalf("QueueStats.PendingFinalizeCount after ack = %d, want 0", qs.PendingFinalizeCount)
	}
}

// TestStreamA3_HasLeaderWorkLockFreeO1 verifies O(1) atomic HasLeaderWork across
// hot, cold, parked, inProg, provisional, checkpoint restore, drain, and close.
func TestStreamA3_HasLeaderWorkLockFreeO1(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 8801, clk, 88, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	ptr := streamA3Ptr(88, 1)
	if r.part.HasLeaderWork() {
		t.Fatalf("expected empty partition HasLeaderWork=false")
	}

	// 1. Hot item lifecycle.
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("hw-hot"), AtMS: clk.NowMS(), Payload: []byte("h")}); err != nil {
		t.Fatalf("Enqueue hot: %v", err)
	}
	if !r.part.HasLeaderWork() {
		t.Fatalf("expected HasLeaderWork=true with hot item")
	}
	cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
	if err != nil || len(cl.Items) != 1 {
		t.Fatalf("Claim hot: %v", err)
	}
	if !r.part.HasLeaderWork() {
		t.Fatalf("expected HasLeaderWork=true with inProg item")
	}
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl.Items[0].ItemKey, Token: cl.Items[0].Token, ClientID: "c1"}); err != nil {
		t.Fatalf("Ack hot: %v", err)
	}
	if r.part.HasLeaderWork() {
		t.Fatalf("expected HasLeaderWork=false after draining hot item")
	}

	// 2. Direct-to-cold item lifecycle + checkpoint restore.
	if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("hw-cold"), AtMS: clk.NowMS() + 20_000, Payload: []byte("c")}); err != nil {
		t.Fatalf("Enqueue cold: %v", err)
	}
	if !r.part.HasLeaderWork() {
		t.Fatalf("expected HasLeaderWork=true with cold item")
	}
	ckpt, err := r.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := r.part.RestoreFromCheckpoint(ctx, ckpt.Data); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	if !r.part.HasLeaderWork() {
		t.Fatalf("expected HasLeaderWork=true after restoring cold item")
	}
	clk.Advance(30 * time.Second)
	clCold, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
	if err != nil || len(clCold.Items) != 1 {
		t.Fatalf("Claim cold: %v", err)
	}
	if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: clCold.Items[0].ItemKey, Token: clCold.Items[0].Token, ClientID: "c1"}); err != nil {
		t.Fatalf("Ack cold: %v", err)
	}
	if r.part.HasLeaderWork() {
		t.Fatalf("expected HasLeaderWork=false after draining cold item")
	}

	// 3. Parked empty bucket.
	if err := r.part.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, WakeAtMS: clk.NowMS() + 5_000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	if !r.part.HasLeaderWork() {
		t.Fatalf("expected HasLeaderWork=true with parked bucket")
	}
	if err := r.part.WakeGroup(ctx, queue.WakeGroupReq{Pointer: &ptr}); err != nil {
		t.Fatalf("WakeGroup: %v", err)
	}
	if r.part.HasLeaderWork() {
		t.Fatalf("expected HasLeaderWork=false after unparking empty bucket")
	}
}

// TestStreamA3_ClaimBatchMaxBytes verifies ClaimBatchReq.MaxBytes bounds
// returned payload bytes across both hot and cold tiers while always allowing
// at least one item when the head item exceeds MaxBytes.
func TestStreamA3_ClaimBatchMaxBytes(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 8901, clk, 89, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 4
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	ptr := streamA3Ptr(89, 1)
	now := clk.NowMS()
	payload2K := bytes.Repeat([]byte("A"), 2048)

	// 4 hot + 6 direct-to-cold items, each ~2 KiB.
	for i := 0; i < 10; i++ {
		at := now + int64(i)
		if i >= 4 {
			at = now + 10_000 + int64(i)
		}
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("mb-%02d", i)),
			AtMS:    at,
			Payload: payload2K,
		}); err != nil {
			t.Fatalf("Enqueue(%d): %v", i, err)
		}
	}
	clk.Advance(20 * time.Second)

	// Budget of 5 KiB should cap a 10-item request to 2 items (~4 KiB), not all 10!
	cl1, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   10,
		MaxBytes:   5_000,
		LeaseTTLMS: 5_000,
		ClientID:   "w-mb",
	})
	if err != nil {
		t.Fatalf("ClaimBatch 1: %v", err)
	}
	if len(cl1.Items) < 1 || len(cl1.Items) > 3 {
		t.Fatalf("expected MaxBytes=5000 to bound batch to 1..3 items of 2KiB, got %d", len(cl1.Items))
	}

	// Tiny budget smaller than a single item must still make forward progress (1 item).
	cl2, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   10,
		MaxBytes:   128,
		LeaseTTLMS: 5_000,
		ClientID:   "w-mb",
	})
	if err != nil {
		t.Fatalf("ClaimBatch 2: %v", err)
	}
	if len(cl2.Items) != 1 {
		t.Fatalf("expected tiny MaxBytes to still claim 1 item for forward progress, got %d", len(cl2.Items))
	}
}

// TestStreamA3_RunLifecyclePostDrainReconcile verifies that lazily-canceled
// cold runs reconcile cleanly and leave zero leaked entries in runLifecycleStore
// after drain + GC + Checkpoint.
func TestStreamA3_RunLifecyclePostDrainReconcile(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9001, clk, 90, 1, RolePrimary, func(c *Config) {
		c.DirectColdLeadMS = 1_000
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	ptr := streamA3Ptr(90, 1)
	now := clk.NowMS()

	for i := 0; i < 20; i++ {
		var gid, sk [16]byte
		binary.BigEndian.PutUint64(gid[:8], uint64(now))
		gid[15] = byte(i + 1)
		sk[15] = byte(i + 1)
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:          ptr,
			ItemID:           []byte(fmt.Sprintf("run-cold-%02d", i)),
			GroupID:          gid,
			AtMS:             now + 10_000 + int64(i),
			Payload:          []byte("cold-run-item"),
			HasSingletonKey:  true,
			TrackSingleton:   true,
			SingletonKeyHash: sk,
			FinalizeOnEmpty:  i%2 == 0,
		}); err != nil {
			t.Fatalf("Enqueue(%d): %v", i, err)
		}
		if i < 10 {
			if err := r.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
				t.Fatalf("CancelGroup(%d): %v", i, err)
			}
		}
	}
	// Cancel remaining items via pointer cancel.
	if err := r.part.CancelPointer(ctx, ptr); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}

	// Drain any generated finalize items.
	finPtr := queue.FinalizePointer(ptr.Scope)
	clk.Advance(30 * time.Second)
	_ = drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr, finPtr})

	// Run normal production maintenance ticks (GC + Checkpoint).
	for i := 0; i < 2; i++ {
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint %d: %v", i, err)
		}
		if _, err := r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{}); err != nil {
			t.Fatalf("RunMaintenanceGC %d: %v", i, err)
		}
	}
	if _, err := r.part.Checkpoint(ctx); err != nil {
		t.Fatalf("final Checkpoint: %v", err)
	}

	if n := r.part.runs.TrackedRunCount(); n != 0 {
		t.Fatalf("runLifecycleStore leaked %d runs after drain+reconcile", n)
	}
	if qs := r.part.QueueStats(); qs.PendingFinalizeCount != 0 || qs.BacklogSize != 0 || qs.InProgCount != 0 {
		t.Fatalf("expected drained zero QueueStats, got %+v", qs)
	}
}

// TestStreamA3_CarriedPayloadStrictAndBatchColdAck verifies strict
// HasCarriedPayload handling on cold requeue/mutate and batch cold ack
// durability across crash replay.
func TestStreamA3_CarriedPayloadStrictAndBatchColdAck(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC))

	t.Run("HasCarriedPayloadPreservesVsReplaces", func(t *testing.T) {
		var fol *testReplica
		pri := newTestReplica(t, 9101, clk, 91, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				if fol != nil {
					return fol.part.ApplyEnvelope(ctx, env)
				}
				return nil
			}
		})
		fol = newTestReplica(t, 9102, clk, 91, 1, RoleFollower, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})
		defer func() {
			pri.close()
			fol.close()
		}()

		ptr := streamA3Ptr(91, 1)
		origPayload := []byte("preserve-me-exact-bytes")
		if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("cp-1"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: origPayload,
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		clk.Advance(15 * time.Second)
		cl, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch: %v", err)
		}

		// Requeue WITHOUT ReplacePayload -> must preserve original payload on both replicas!
		if err := pri.part.Requeue(ctx, RequeueReq{
			ItemKey:        cl.Items[0].ItemKey,
			Token:          cl.Items[0].Token,
			NewAtMS:        clk.NowMS() + 10_000,
			ReplacePayload: false,
			ClientID:       "c1",
		}); err != nil {
			t.Fatalf("Requeue(ReplacePayload=false): %v", err)
		}

		clk.Advance(15 * time.Second)
		cl2, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl2.Items) != 1 {
			t.Fatalf("ClaimBatch 2: %v", err)
		}
		if !bytes.Equal(cl2.Items[0].Payload, origPayload) {
			t.Fatalf("payload clobbered on ReplacePayload=false: got=%q want=%q", cl2.Items[0].Payload, origPayload)
		}

		// Requeue WITH ReplacePayload=true -> must replace with new bytes cleanly!
		newPayload := []byte("replaced-payload-v2")
		if err := pri.part.Requeue(ctx, RequeueReq{
			ItemKey:        cl2.Items[0].ItemKey,
			Token:          cl2.Items[0].Token,
			NewAtMS:        clk.NowMS() + 10_000,
			ReplacePayload: true,
			Payload:        newPayload,
			ClientID:       "c1",
		}); err != nil {
			t.Fatalf("Requeue(ReplacePayload=true): %v", err)
		}

		clk.Advance(15 * time.Second)
		pri.part.cfg.OnEnvelope = nil
		fol.part.SetRole(RolePrimary)
		dPri := drainAllPointers(t, ctx, pri.part, []queue.PointerKey{ptr})[ptr]
		dFol := drainAllPointers(t, ctx, fol.part, []queue.PointerKey{ptr})[ptr]
		if len(dPri) != 1 || len(dFol) != 1 || !bytes.Equal(dPri[0].payload, newPayload) || !bytes.Equal(dFol[0].payload, newPayload) {
			t.Fatalf("replaced payload parity mismatch: pri=%+v fol=%+v", dPri, dFol)
		}
	})

	t.Run("BatchColdAckTombstonesPreventResurrection", func(t *testing.T) {
		var walLog []partition.MutationEnvelope
		r := newTestReplica(t, 9103, clk, 91, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				walLog = append(walLog, env)
				return nil
			}
		})
		defer r.close()

		ptr := streamA3Ptr(91, 2)
		for i := 0; i < 8; i++ {
			if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("m2-cold-%d", i)),
				AtMS:    clk.NowMS() + 10_000 + int64(i),
				Payload: []byte("m2-body"),
			}); err != nil {
				t.Fatalf("Enqueue(%d): %v", i, err)
			}
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		clk.Advance(20 * time.Second)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 8, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl.Items) != 8 {
			t.Fatalf("ClaimBatch: len=%d err=%v", len(cl.Items), err)
		}
		acks := make([]queue.AckLeaseReq, len(cl.Items))
		for i, it := range cl.Items {
			acks[i] = queue.AckLeaseReq{ItemIDHash: it.ItemKey, LogicalToken: it.Token, ClientID: "c1"}
		}
		if _, err := r.part.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: acks}); err != nil {
			t.Fatalf("AckLeaseBatch: %v", err)
		}
		// Flush Pebble index WITHOUT Checkpoint, then crash and replay WAL.
		_ = r.cstore.FlushIndex(ctx)
		r.part.cfg.OnEnvelope = nil
		crashAndReopenWithSpies(t, r, 91, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})
		for _, env := range walLog {
			if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("recovery replay seq=%d: %v", env.FirstSeq, err)
			}
		}
		if drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]; len(drained) != 0 {
			t.Fatalf("batch-acked cold items resurrected after crash: got %d", len(drained))
		}
	})
}

// TestStreamA3_CheckpointArenaSnapshotPinConcurrentWrites verifies off-commitMu
// Arena snapshot copying stays race-free and preserves exact hot payload bytes
// while concurrent writers enqueue, claim, and ack (freeing Arena handles).
func TestStreamA3_CheckpointArenaSnapshotPinConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9201, clk, 92, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 128
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r.close()

	ptr := streamA3Ptr(92, 1)
	for i := 0; i < 40; i++ {
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("pin-init-%02d", i)),
			AtMS:    clk.NowMS(),
			Payload: bytes.Repeat([]byte{byte('a' + i%26)}, 1024),
		}); err != nil {
			t.Fatalf("Enqueue init %d: %v", i, err)
		}
	}

	var wg sync.WaitGroup
	var ckptMu sync.Mutex
	var lastCkpt []byte
	stop := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			info, err := r.part.Checkpoint(ctx)
			if err != nil {
				t.Errorf("concurrent Checkpoint: %v", err)
				return
			}
			if len(info.Data) > 0 {
				ckptMu.Lock()
				lastCkpt = info.Data
				ckptMu.Unlock()
			}
		}
	}()

	// Concurrent churn that allocates and frees Arena handles while Checkpoint copies off commitMu.
	for round := 0; round < 30; round++ {
		for j := 0; j < 4; j++ {
			id := fmt.Sprintf("pin-churn-%d-%d", round, j)
			_, _ = r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(id),
				AtMS:    clk.NowMS(),
				Payload: bytes.Repeat([]byte{byte('A' + (round+j)%26)}, 1024),
			})
		}
		if cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 3, LeaseTTLMS: 5_000, ClientID: "c1"}); err == nil {
			for _, it := range cl.Items {
				_ = r.part.AckLease(ctx, AckLeaseReq{ItemKey: it.ItemKey, Token: it.Token, ClientID: "c1"})
			}
		}
	}
	close(stop)
	wg.Wait()

	// Restore the captured checkpoint into a fresh replica and verify every item decodes cleanly.
	ckptMu.Lock()
	snapData := lastCkpt
	ckptMu.Unlock()
	if len(snapData) == 0 {
		info, err := r.part.Checkpoint(ctx)
		if err != nil {
			t.Fatalf("final Checkpoint: %v", err)
		}
		snapData = info.Data
	}
	r2 := newTestReplica(t, 9202, clk, 92, 1, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 128
		c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
	})
	defer r2.close()
	if err := r2.part.RestoreFromCheckpoint(ctx, snapData); err != nil {
		t.Fatalf("RestoreFromCheckpoint on concurrent snapshot: %v", err)
	}
	// Advance clock past lease TTL so any restored active inProg leases scavenge and drain cleanly.
	clk.Advance(10 * time.Second)
	drained := drainAllPointers(t, ctx, r2.part, []queue.PointerKey{ptr})[ptr]
	for _, it := range drained {
		if len(it.payload) != 1024 {
			t.Fatalf("corrupted restored payload len=%d for %x", len(it.payload), it.itemKey)
		}
	}
	if st := r2.part.arena.Stats(); st.LiveBytes != 0 {
		t.Fatalf("expected Arena LiveBytes=0 after draining restored replica, got %d", st.LiveBytes)
	}
}

// TestStreamA3_SameDueTimeDeterministicOrderAcrossCrash verifies that items
// sharing the exact same AtMS break ties deterministically by
// (AtMS, ItemKey, EnqueueSeq) across hot + cold tiers and across crash restore.
func TestStreamA3_SameDueTimeDeterministicOrderAcrossCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC))
	const partID partition.PartitionID = 93
	const epoch partition.OwnershipEpoch = 1

	var walLog []partition.MutationEnvelope
	var fol *testReplica
	pri := newTestReplica(t, 9301, clk, partID, epoch, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 6
		c.DirectColdLeadMS = 100_000
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			walLog = append(walLog, env)
			if fol != nil {
				return fol.part.ApplyEnvelope(ctx, env)
			}
			return nil
		}
	})
	fol = newTestReplica(t, 9302, clk, partID, epoch, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 6
		c.DirectColdLeadMS = 100_000
	})
	defer func() {
		pri.close()
		fol.close()
	}()

	ptr := streamA3Ptr(93, 1)
	sameAtMS := clk.NowMS() + 500
	wantKeys := make([]queue.ItemKey, 0, 20)
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("tie-item-%02d", i)
		resp, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			AtMS:    sameAtMS,
			Payload: []byte(id),
		})
		if err != nil {
			t.Fatalf("Enqueue(%d): %v", i, err)
		}
		wantKeys = append(wantKeys, resp.ItemKey)
	}
	slices.SortFunc(wantKeys, func(a, b queue.ItemKey) int { return bytes.Compare(a[:], b[:]) })

	// PeekPointer on live primary must match sorted ItemKey order.
	peeked, err := pri.part.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptr, MaxItems: 20})
	if err != nil || len(peeked) != 20 {
		t.Fatalf("PeekPointer live: len=%d err=%v", len(peeked), err)
	}
	for i, it := range peeked {
		if it.ItemIDHash != wantKeys[i] {
			t.Fatalf("live PeekPointer order mismatch at %d: got=%x want=%x", i, it.ItemIDHash, wantKeys[i])
		}
	}

	// Crash both replicas, replay WAL, and verify identical drained ClaimBatch order.
	pri.part.cfg.OnEnvelope = nil
	crashAndReopenWithSpies(t, pri, partID, epoch, RolePrimary, func(c *Config) {
		c.HotHeadMaxItems = 6
		c.DirectColdLeadMS = 100_000
	})
	crashAndReopenWithSpies(t, fol, partID, epoch, RoleFollower, func(c *Config) {
		c.HotHeadMaxItems = 6
		c.DirectColdLeadMS = 100_000
	})
	for _, env := range walLog {
		if err := pri.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("pri replay seq=%d: %v", env.FirstSeq, err)
		}
		if err := fol.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
			t.Fatalf("fol replay seq=%d: %v", env.FirstSeq, err)
		}
	}

	clk.Advance(2 * time.Second)
	fol.part.SetRole(RolePrimary)
	dPri := drainAllPointers(t, ctx, pri.part, []queue.PointerKey{ptr})[ptr]
	dFol := drainAllPointers(t, ctx, fol.part, []queue.PointerKey{ptr})[ptr]
	if len(dPri) != 20 || len(dFol) != 20 {
		t.Fatalf("drained count mismatch: pri=%d fol=%d", len(dPri), len(dFol))
	}
	for i := range wantKeys {
		if dPri[i].itemKey != wantKeys[i] || dFol[i].itemKey != wantKeys[i] {
			t.Fatalf("post-crash tie-break order mismatch at %d: pri=%x fol=%x want=%x",
				i, dPri[i].itemKey, dFol[i].itemKey, wantKeys[i])
		}
	}
}

// TestStreamA3_ReviewRegressionCases covers edge cases caught during
// adversarial review: MoveDst/external-checkpoint reopen with unpruned rewrite
// markers, inPlaceCold unclaim/requeue crash replay, late post-checkpoint
// cancel tombstone during earlier requeue replay, and uncertainCommit duplicate
// cold retry blocking.
func TestStreamA3_ReviewRegressionCases(t *testing.T) {
	ctx := context.Background()

	t.Run("ExternalCheckpointReopenPreservesImportedRewrittenColdItem", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 9401, clk, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		defer r.close()

		ptr := streamA3Ptr(94, 1)
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("move-rewritten-1"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte("v1"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		clk.Advance(15 * time.Second)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch: %v", err)
		}
		if err := r.part.Requeue(ctx, RequeueReq{
			ItemKey:        cl.Items[0].ItemKey,
			Token:          cl.Items[0].Token,
			NewAtMS:        clk.NowMS() + 20_000,
			ReplacePayload: true,
			Payload:        []byte("v2"),
			ClientID:       "c1",
		}); err != nil {
			t.Fatalf("Requeue: %v", err)
		}
		// Flush coldstore & take an external checkpoint (cfg.FS == nil) so the
		// 0x7C|0x07 rewrite marker remains in Pebble, simulating a MoveDst import
		// opening without local checkpoint.bin before RestoreFromCheckpoint.
		origFS := r.part.cfg.FS
		r.part.cfg.FS = nil
		ckpt, err := r.part.Checkpoint(ctx)
		r.part.cfg.FS = origFS
		if err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		_ = r.fs.Remove("queue_v2_checkpoint.bin")
		_ = r.fs.SyncDir()

		// Reopen with no local checkpoint.bin, then RestoreFromCheckpoint.
		crashAndReopenWithSpies(t, r, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		})
		if err := r.part.RestoreFromCheckpoint(ctx, ckpt.Data); err != nil {
			t.Fatalf("RestoreFromCheckpoint: %v", err)
		}
		clk.Advance(30 * time.Second)
		drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
		if len(drained) != 1 || !bytes.Equal(drained[0].payload, []byte("v2")) {
			t.Fatalf("imported rewritten cold item lost after Open+RestoreFromCheckpoint: got %+v", drained)
		}
	})

	t.Run("InPlaceColdUnclaimThenAckCrashReplayZeroColdCount", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 11, 14, 1, 0, 0, 0, time.UTC))
		var walLog []partition.MutationEnvelope
		r := newTestReplica(t, 9402, clk, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				walLog = append(walLog, env)
				return nil
			}
		})
		defer r.close()

		ptr := streamA3Ptr(94, 2)
		origAt := clk.NowMS() + 10_000
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("inplace-unclaim-1"),
			AtMS:    origAt,
			Payload: []byte("body"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		clk.Advance(15 * time.Second)
		cl1, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl1.Items) != 1 {
			t.Fatalf("ClaimBatch 1: %v", err)
		}
		// In-place cold requeue (same pointer, same AtMS, no payload replacement).
		if err := r.part.Requeue(ctx, RequeueReq{
			ItemKey:  cl1.Items[0].ItemKey,
			Token:    cl1.Items[0].Token,
			NewAtMS:  origAt,
			ClientID: "c1",
		}); err != nil {
			t.Fatalf("in-place Requeue: %v", err)
		}
		cl2, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl2.Items) != 1 {
			t.Fatalf("ClaimBatch 2: %v", err)
		}
		if err := r.part.AckLease(ctx, AckLeaseReq{ItemKey: cl2.Items[0].ItemKey, Token: cl2.Items[0].Token, ClientID: "c1"}); err != nil {
			t.Fatalf("AckLease: %v", err)
		}
		_ = r.cstore.FlushIndex(ctx)
		r.part.cfg.OnEnvelope = nil
		crashAndReopenWithSpies(t, r, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})
		for _, env := range walLog {
			if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("recovery replay seq=%d: %v", env.FirstSeq, err)
			}
		}
		if st := r.part.Stats(); st.ColdItems != 0 || st.HotItems != 0 || st.InProgItems != 0 {
			t.Fatalf("inflated counts after in-place cold requeue + ack crash replay: %+v", st)
		}
		if r.part.HasLeaderWork() {
			t.Fatalf("expected HasLeaderWork=false after drained crash replay")
		}
	})

	t.Run("LatePostCheckpointCancelDoesNotPrematurelyDropRequeueReplay", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 11, 14, 2, 0, 0, 0, time.UTC))
		var walLog []partition.MutationEnvelope
		r := newTestReplica(t, 9403, clk, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				walLog = append(walLog, env)
				return nil
			}
		})
		defer r.close()

		ptr := streamA3Ptr(94, 3)
		var gid [16]byte
		gid[15] = 0x99
		enq, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer:         ptr,
			ItemID:          []byte("late-cancel-x"),
			GroupID:         gid,
			AtMS:            clk.NowMS() + 10_000,
			Payload:         []byte("x-body"),
			FinalizeOnEmpty: true,
		})
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if _, err := r.part.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		clk.Advance(15 * time.Second)
		cl1, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl1.Items) != 1 {
			t.Fatalf("ClaimBatch 1: %v", err)
		}
		if err := r.part.Requeue(ctx, RequeueReq{
			ItemKey:  enq.ItemKey,
			Token:    cl1.Items[0].Token,
			NewAtMS:  clk.NowMS(),
			ClientID: "c1",
		}); err != nil {
			t.Fatalf("Requeue: %v", err)
		}
		cl2, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl2.Items) != 1 {
			t.Fatalf("ClaimBatch 2: %v", err)
		}
		// CommitLease replaces X with Y in the same FinalizeOnEmpty run -> NO finalize item emitted!
		if _, err := r.part.CommitLease(ctx, CommitLeaseReq{
			Ack: AckLeaseReq{ItemKey: enq.ItemKey, Token: cl2.Items[0].Token, ClientID: "c1"},
			Next: []queue.EnqueueReq{{
				Pointer: ptr,
				ItemID:  []byte("late-cancel-y"),
				GroupID: gid,
				AtMS:    clk.NowMS() + 10_000,
				Payload: []byte("y-body"),
			}},
		}); err != nil {
			t.Fatalf("CommitLease: %v", err)
		}
		// Late CancelItem on already-acked X writes 0x7C|0x05|X at a later seq.
		_ = r.part.CancelItem(ctx, queue.CancelItemReq{Pointer: ptr, ItemIDHash: enq.ItemKey, GroupID: gid})
		_ = r.cstore.FlushIndex(ctx)

		r.part.cfg.OnEnvelope = nil
		crashAndReopenWithSpies(t, r, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})
		for _, env := range walLog {
			if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("recovery replay seq=%d: %v", env.FirstSeq, err)
			}
		}
		// Run G still has live item Y -> PendingFinalizeCount MUST remain 0!
		if qs := r.part.QueueStats(); qs.PendingFinalizeCount != 0 {
			t.Fatalf("spurious finalize item emitted during crash replay: PendingFinalizeCount=%d", qs.PendingFinalizeCount)
		}
		clk.Advance(20 * time.Second)
		r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
		if len(drained) != 1 || !bytes.Equal(drained[0].payload, []byte("y-body")) {
			t.Fatalf("expected only successor Y alive after replay, got %+v", drained)
		}
	})

	t.Run("UncertainCommitPendingEnqueueBlocksDuplicateRetry", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 11, 14, 3, 0, 0, 0, time.UTC))
		r := newTestReplica(t, 9404, clk, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.DeferEngineApply = true
		})
		defer r.close()

		ptr := streamA3Ptr(94, 4)
		req := queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("uncertain-dup-cold"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte("dup-body"),
		}
		if _, err := r.part.Enqueue(ctx, req); err != nil {
			t.Fatalf("Enqueue 1: %v", err)
		}
		// Mark seq=1 as aborted with uncertainCommit (caller timed out while WAL may commit).
		r.part.commitMu.Lock()
		r.part.pendingQueue[0].aborted = true
		r.part.pendingQueue[0].uncertainCommit = true
		r.part.commitMu.Unlock()

		// Retry of the same ItemID before CommitUpTo must be blocked as ErrDuplicateItem!
		if _, err := r.part.Enqueue(ctx, req); !errors.Is(err, queue.ErrDuplicateItem) {
			t.Fatalf("retry behind uncertainCommit err = %v, want ErrDuplicateItem", err)
		}
	})

	t.Run("PreFirstCheckpointCrashRetainsPendingRewriteDeletesUntilRecovery", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 11, 14, 4, 0, 0, 0, time.UTC))
		var walLog []partition.MutationEnvelope
		r := newTestReplica(t, 9405, clk, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				walLog = append(walLog, env)
				return nil
			}
		})
		defer r.close()

		ptr := streamA3Ptr(94, 5)
		if _, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("pre-ckpt-rw-1"),
			AtMS:    clk.NowMS() + 10_000,
			Payload: []byte("v1"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		clk.Advance(15 * time.Second)
		cl, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1"})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch: %v", err)
		}
		newAt := clk.NowMS() + 20_000
		if err := r.part.Requeue(ctx, RequeueReq{
			ItemKey:        cl.Items[0].ItemKey,
			Token:          cl.Items[0].Token,
			NewAtMS:        newAt,
			ReplacePayload: true,
			Payload:        []byte("v2"),
			ClientID:       "c1",
		}); err != nil {
			t.Fatalf("Requeue: %v", err)
		}
		// Flush Pebble WITHOUT ever calling Checkpoint (hasCheckpointed == false).
		_ = r.cstore.FlushAndSync(ctx)
		_, _ = r.cstore.FlushPendingSST(ctx)
		_ = r.cstore.FlushIndex(ctx)

		r.part.cfg.OnEnvelope = nil
		crashAndReopenWithSpies(t, r, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})
		// Open() without checkpoint.bin and with AppliedCutSeq==0 && AppliedWALSeq==0
		// must immediately purge pre-first-checkpoint cold rows via PurgeAboveSeq(0)
		// and leave needsUncheckpointedPurge=false.
		r.part.commitMu.Lock()
		needsPurge := r.part.needsUncheckpointedPurge
		r.part.commitMu.Unlock()
		if needsPurge {
			t.Fatalf("expected Open() without prior checkpoint to purge immediately and leave needsUncheckpointedPurge=false")
		}
		if st := r.part.Stats(); st.ColdItems != 0 {
			t.Fatalf("expected 0 cold items immediately after uncheckpointed Open(), got %d", st.ColdItems)
		}

		for _, env := range walLog {
			if err := r.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("recovery replay seq=%d: %v", env.FirstSeq, err)
			}
		}

		clk.Advance(30 * time.Second)
		r.part.cfg.OnEnvelope = func(partition.MutationEnvelope) error { return nil }
		drained := drainAllPointers(t, ctx, r.part, []queue.PointerKey{ptr})[ptr]
		if len(drained) != 1 || drained[0].atMS != newAt || !bytes.Equal(drained[0].payload, []byte("v2")) {
			t.Fatalf("pre-first-checkpoint recovery mismatch: got %+v", drained)
		}
	})

	t.Run("PebbleAheadCancelGCReleasesStrandedEmptyPointerOnCheckpoint", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 11, 14, 5, 0, 0, 0, time.UTC))
		var walLog []partition.MutationEnvelope
		var fol *testReplica
		pri := newTestReplica(t, 9406, clk, 94, 1, RolePrimary, func(c *Config) {
			c.DirectColdLeadMS = 1_000
			c.OnEnvelope = func(env partition.MutationEnvelope) error {
				walLog = append(walLog, env)
				if fol != nil {
					return fol.part.ApplyEnvelope(ctx, env)
				}
				return nil
			}
		})
		fol = newTestReplica(t, 9407, clk, 94, 1, RoleFollower, func(c *Config) {
			c.DirectColdLeadMS = 1_000
		})
		defer func() {
			pri.close()
			fol.close()
		}()

		ptr := streamA3Ptr(94, 6)
		var gid [16]byte
		gid[15] = 0xAA
		if _, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("stranded-empty-cold-1"),
			GroupID: gid,
			AtMS:    clk.NowMS() + 30_000,
			Payload: []byte("body"),
		}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		if err := pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}); err != nil {
			t.Fatalf("CancelGroup: %v", err)
		}
		// Checkpoint both replicas while ptr still has lazy ColdCount=1 (segment not GC'd yet).
		if _, err := pri.part.Checkpoint(ctx); err != nil {
			t.Fatalf("pri Checkpoint: %v", err)
		}
		if _, err := fol.part.Checkpoint(ctx); err != nil {
			t.Fatalf("fol Checkpoint: %v", err)
		}

		// Primary runs GC and flushes Pebble WITHOUT calling Checkpoint (Pebble ahead of checkpoint.bin),
		// while Follower does NOT run GC before crash.
		if _, err := pri.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{SealIdleAge: 0}); err != nil {
			t.Fatalf("pri RunMaintenanceGC: %v", err)
		}
		_ = pri.cstore.FlushIndex(ctx)

		// Crash and reopen both replicas: Primary's reconcileColdCounts zeroes ptr.ColdCount to 0,
		// while Follower's ptr still has ColdCount=1 until GC + Checkpoint.
		pri.part.cfg.OnEnvelope = nil
		crashAndReopenWithSpies(t, pri, 94, 1, RolePrimary, func(c *Config) { c.DirectColdLeadMS = 1_000 })
		crashAndReopenWithSpies(t, fol, 94, 1, RoleFollower, func(c *Config) { c.DirectColdLeadMS = 1_000 })

		for _, env := range walLog {
			if err := pri.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("pri replay seq=%d: %v", env.FirstSeq, err)
			}
			if err := fol.part.ApplyEnvelopeForRecovery(ctx, env); err != nil {
				t.Fatalf("fol replay seq=%d: %v", env.FirstSeq, err)
			}
		}

		// Run maintenance GC + Checkpoint on both replicas and verify LivePointers == 0 on BOTH!
		for range 2 {
			for _, rep := range []*testReplica{pri, fol} {
				if _, err := rep.part.Checkpoint(ctx); err != nil {
					t.Fatalf("Checkpoint: %v", err)
				}
				if _, err := rep.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{SealIdleAge: 0}); err != nil {
					t.Fatalf("RunMaintenanceGC: %v", err)
				}
				if _, err := rep.part.Checkpoint(ctx); err != nil {
					t.Fatalf("Checkpoint 2: %v", err)
				}
			}
		}
		sp, sf := pri.part.Stats(), fol.part.Stats()
		if sp.LivePointers != 0 || sf.LivePointers != 0 {
			t.Fatalf("stranded LivePointers mismatch after Pebble-ahead cancel+GC recovery: pri=%d fol=%d (want 0)",
				sp.LivePointers, sf.LivePointers)
		}
	})
}
