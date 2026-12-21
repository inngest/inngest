package queuev2_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type diffLease struct {
	ptr         queue.PointerKey
	itemKey     queue.ItemKey
	provisional bool
	legacyTok   uint64
	v2Tok       queue.LogicalLeaseToken
}

type diffKnownItem struct {
	ptr        queue.PointerKey
	id         []byte
	key        queue.ItemKey
	groupID    [16]byte
	sequential bool
}

func assertSameErrorClass(t *testing.T, seed int64, step int, op string, errL, errV error) {
	t.Helper()
	if (errL != nil) != (errV != nil) {
		t.Fatalf("seed %d step %d %s err presence mismatch: legacy=%v v2=%v", seed, step, op, errL, errV)
	}
	if errL == nil {
		return
	}
	classes := []error{
		queue.ErrDuplicateItem,
		queue.ErrCanceled,
		queue.ErrInvalidLease,
		queue.ErrItemLeased,
		queue.ErrNotFound,
		queue.ErrInvalidArg,
	}
	for _, c := range classes {
		if errors.Is(errL, c) != errors.Is(errV, c) {
			t.Fatalf("seed %d step %d %s error class mismatch (%v): legacy=%v v2=%v",
				seed, step, op, c, errL, errV)
		}
	}
}

func pickRandomMatchingLease(rng *rand.Rand, leases []diffLease, wantProvisional bool) int {
	var indices []int
	for i, l := range leases {
		if l.provisional == wantProvisional {
			indices = append(indices, i)
		}
	}
	if len(indices) == 0 {
		return -1
	}
	return indices[rng.Intn(len(indices))]
}

// TestLegacyVsV2DifferentialFuzz runs 60 seeded randomized operation streams
// against BOTH legacy queue/engine.Table and queue/v2.Partition, verifying
// identical observable delivery order (AtMS, ItemKey), full ClaimedItem fields,
// exact error-class parity, ScavengeResp parity, duplicate/stale fencing,
// BulkCancel, Sequential pointers, far-future/cross-pointer Requeue, and zero
// leaked state/Arena bytes after final drain.
func TestLegacyVsV2DifferentialFuzz(t *testing.T) {
	const numSeeds = 60
	const stepsPerSeed = 130

	for seed := int64(1); seed <= numSeeds; seed++ {
		runDifferentialSeed(t, seed, stepsPerSeed)
	}
}

func runDifferentialSeed(t *testing.T, seed int64, steps int) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(seed))
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))

	// Construct legacy queue/engine.Table.
	localLog := queueengine.NewLocalLog()
	legacy, err := queueengine.NewTable(queueengine.TableOptions{
		Log:   localLog,
		Clock: clk,
	})
	if err != nil {
		t.Fatalf("seed %d: NewTable: %v", seed, err)
	}
	localLog.BindTable(legacy)
	defer func() { _ = legacy.Close() }()

	// Construct queue/v2.Partition with tight HotHeadMaxItems so both hot and
	// cold paths are exercised on every seed.
	fs := sim.NewSimFS(sim.NewRand(uint64(seed + 1000)))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	defer ioPool.Close()
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("seed %d: NewReadBufferPool: %v", seed, err)
	}
	defer rp.Close()
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fs,
		Clock:              clk,
		IOPool:             ioPool,
		ReadPool:           rp,
		PartitionID:        1,
		Epoch:              1,
		SegmentTargetBytes: 128 << 10,
		FlushThreshold:     32 << 10,
	})
	if err != nil {
		t.Fatalf("seed %d: coldlog.Open: %v", seed, err)
	}
	defer func() { _ = clog.Close() }()
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("seed %d: OpenMemPool: %v", seed, err)
	}
	defer func() { _ = mp.Close() }()
	mh, err := mp.CreatePartition(ctx, 1, partition.PartitionID(1), 1)
	if err != nil {
		t.Fatalf("seed %d: CreatePartition: %v", seed, err)
	}
	defer func() { _ = mh.Close() }()
	idx := coldstore.NewMemBackend(mh)
	cstore, err := coldstore.Open(coldstore.Config{
		ColdLog:          clog,
		Index:            idx,
		Clock:            clk,
		DirectColdLeadMS: 30_000,
	})
	if err != nil {
		t.Fatalf("seed %d: coldstore.Open: %v", seed, err)
	}
	defer func() { _ = cstore.Close() }()

	v2, err := queuev2.Open(ctx, queuev2.Config{
		PartitionID:       1,
		OwnershipEpoch:    1,
		Role:              queuev2.RolePrimary,
		ColdStore:         cstore,
		Index:             idx,
		Clock:             clk,
		HotHeadMaxItems:   3,
		DirectColdLeadMS:  30_000,
		ScavengeDropLimit: queueengine.ScavengeDropLimit,
	})
	if err != nil {
		t.Fatalf("seed %d: queuev2.Open: %v", seed, err)
	}
	defer func() { _ = v2.Close() }()

	// ptrs[0] and ptrs[1] are normal concurrent pointers; ptrs[2] is a Sequential pointer.
	ptrs := make([]queue.PointerKey, 3)
	for i := range ptrs {
		binary.BigEndian.PutUint64(ptrs[i].Scope.L1[0:8], 1)
		binary.BigEndian.PutUint64(ptrs[i].Scope.L4[0:8], uint64(i+1))
		ptrs[i].BucketVer = 1
		ptrs[i].BucketID = 1
		ptrs[i].KeyHash = uint64(i + 1)
	}
	isSeqPtr := func(ptr queue.PointerKey) bool { return ptr == ptrs[2] }

	groups := make([][16]byte, 5)
	for i := range groups {
		now := uint64(clk.NowMS() + int64(i*2000))
		groups[i][0] = byte(now >> 40)
		groups[i][1] = byte(now >> 32)
		groups[i][2] = byte(now >> 24)
		groups[i][3] = byte(now >> 16)
		groups[i][4] = byte(now >> 8)
		groups[i][5] = byte(now)
		binary.BigEndian.PutUint64(groups[i][8:16], uint64(i+1))
	}

	var (
		nextItemID  int
		activeLease []diffLease
		staleLeases []diffLease
		knownItems  []diffKnownItem
		canceledGrp = make(map[[16]byte]bool)
	)

	removeLeaseAt := func(idx int) diffLease {
		l := activeLease[idx]
		activeLease = append(activeLease[:idx], activeLease[idx+1:]...)
		staleLeases = append(staleLeases, l)
		if len(staleLeases) > 24 {
			staleLeases = staleLeases[1:]
		}
		return l
	}

	for step := 0; step < steps; step++ {
		op := rng.Intn(100)
		now := clk.NowMS()

		switch {
		case op < 22: // Enqueue (fresh or ~8% duplicate of a known live/prior item)
			var req queue.EnqueueReq
			if len(knownItems) > 0 && rng.Intn(100) < 35 {
				// ~8% overall step probability of duplicate Enqueue attempt.
				dup := knownItems[rng.Intn(len(knownItems))]
				req = queue.EnqueueReq{
					Pointer:    dup.ptr,
					ItemID:     dup.id,
					GroupID:    dup.groupID,
					AtMS:       now + int64(rng.Intn(3000)),
					Flags:      uint16(rng.Intn(8)),
					Attempt:    uint32(rng.Intn(4)),
					Sequential: dup.sequential,
					Payload:    []byte("dup-payload"),
				}
			} else {
				ptrIdx := rng.Intn(len(ptrs))
				ptr := ptrs[ptrIdx]
				gid := groups[rng.Intn(len(groups))]
				nextItemID++
				id := []byte(fmt.Sprintf("s%d-item-%04d", seed, nextItemID))
				var delayMS int64
				switch rng.Intn(3) {
				case 0:
					delayMS = 0
				case 1:
					delayMS = int64(rng.Intn(5000))
				case 2:
					delayMS = 35_000 + int64(rng.Intn(20_000)) // direct-to-cold!
				}
				req = queue.EnqueueReq{
					Pointer:    ptr,
					ItemID:     id,
					GroupID:    gid,
					AtMS:       now + delayMS,
					Flags:      uint16(rng.Intn(8)),
					Attempt:    uint32(rng.Intn(4)),
					Sequential: isSeqPtr(ptr),
					Payload:    []byte(fmt.Sprintf("pay-%d-%d", seed, nextItemID)),
				}
			}
			_, errL := legacy.Enqueue(ctx, req)
			_, errV := v2.Enqueue(ctx, req)
			assertSameErrorClass(t, seed, step, "Enqueue", errL, errV)
			if errL == nil {
				knownItems = append(knownItems, diffKnownItem{
					ptr:        req.Pointer,
					id:         req.ItemID,
					key:        queue.HashItemID(req.ItemID),
					groupID:    req.GroupID,
					sequential: req.Sequential,
				})
			}

		case op < 27: // EnqueueBatch (2-3 fresh non-canceled items)
			var gid [16]byte
			foundLiveGroup := false
			for _, g := range groups {
				if !canceledGrp[g] {
					gid = g
					foundLiveGroup = true
					break
				}
			}
			if foundLiveGroup {
				ptr := ptrs[rng.Intn(len(ptrs))]
				batchN := 2 + rng.Intn(2)
				reqs := make([]queue.EnqueueReq, batchN)
				for i := range reqs {
					nextItemID++
					id := []byte(fmt.Sprintf("s%d-batch-%04d", seed, nextItemID))
					delayMS := int64(rng.Intn(3000))
					if rng.Intn(3) == 0 {
						delayMS = 35_000 + int64(rng.Intn(10_000))
					}
					reqs[i] = queue.EnqueueReq{
						Pointer:    ptr,
						ItemID:     id,
						GroupID:    gid,
						AtMS:       now + delayMS,
						Flags:      uint16(i + 1),
						Attempt:    uint32(i),
						Sequential: isSeqPtr(ptr),
						Payload:    []byte(fmt.Sprintf("bpay-%d-%d", seed, nextItemID)),
					}
				}
				var errL error
				for _, r := range reqs {
					if _, e := legacy.Enqueue(ctx, r); e != nil {
						errL = e
						break
					}
				}
				_, errV := v2.EnqueueBatch(ctx, reqs)
				assertSameErrorClass(t, seed, step, "EnqueueBatch", errL, errV)
				if errL == nil {
					for _, r := range reqs {
						knownItems = append(knownItems, diffKnownItem{
							ptr:        r.Pointer,
							id:         r.ItemID,
							key:        queue.HashItemID(r.ItemID),
							groupID:    r.GroupID,
							sequential: r.Sequential,
						})
					}
				}
			}

		case op < 43: // ClaimBatch (provisional or confirmed, normal or Sequential)
			ptr := ptrs[rng.Intn(len(ptrs))]
			prov := rng.Intn(2) == 0
			maxItems := 1 + rng.Intn(3)
			ttl := int64(2000 + rng.Intn(4000))
			seq := isSeqPtr(ptr)

			resL, errL := legacy.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    maxItems,
				Provisional: prov,
				Sequential:  seq,
				LeaseTTLMS:  ttl,
				ClientID:    "w",
			})
			resV, errV := v2.ClaimBatch(ctx, queuev2.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    maxItems,
				Provisional: prov,
				Sequential:  seq,
				LeaseTTLMS:  ttl,
				ClientID:    "w",
			})
			assertSameErrorClass(t, seed, step, "ClaimBatch", errL, errV)
			if resL.Parked != resV.Parked || resL.WakeAtMS != resV.WakeAtMS {
				t.Fatalf("seed %d step %d ClaimBatch park mismatch: legacy=(%v,%d) v2=(%v,%d)",
					seed, step, resL.Parked, resL.WakeAtMS, resV.Parked, resV.WakeAtMS)
			}
			if len(resL.Items) != len(resV.Items) {
				t.Fatalf("seed %d step %d ClaimBatch count mismatch: legacy=%d v2=%d (prov=%v seq=%v)",
					seed, step, len(resL.Items), len(resV.Items), prov, seq)
			}
			for i := range resL.Items {
				il, iv := resL.Items[i], resV.Items[i]
				if il.AtMS != iv.AtMS || il.ItemIDHash != iv.ItemKey ||
					!bytes.Equal(il.ItemID, iv.ItemID) || il.GroupID != iv.GroupID ||
					il.Attempt != iv.Attempt || il.Flags != iv.Flags ||
					il.ScavengeCount != iv.ScavengeCount || !bytes.Equal(il.Payload, iv.Payload) {
					t.Fatalf("seed %d step %d ClaimBatch item[%d] mismatch:\n  legacy=%+v\n  v2    =%+v",
						seed, step, i, il, iv)
				}
				activeLease = append(activeLease, diffLease{
					ptr:         ptr,
					itemKey:     iv.ItemKey,
					provisional: prov,
					legacyTok:   il.LeaseToken,
					v2Tok:       iv.Token,
				})
			}

		case op < 52 && len(activeLease) > 0: // ConfirmLease (random provisional lease)
			idx := pickRandomMatchingLease(rng, activeLease, true)
			if idx >= 0 {
				l := activeLease[idx]
				errL := legacy.ConfirmLease(ctx, queue.ConfirmLeaseReq{
					ItemIDHash: l.itemKey, LeaseToken: l.legacyTok, LeaseTTLMS: 5000, ClientID: "w",
				})
				respV, errV := v2.ConfirmLease(ctx, queuev2.ConfirmLeaseReq{
					ItemKey: l.itemKey, Token: l.v2Tok, LeaseTTLMS: 5000, ClientID: "w",
				})
				assertSameErrorClass(t, seed, step, "ConfirmLease", errL, errV)
				if errL == nil {
					activeLease[idx].provisional = false
					activeLease[idx].v2Tok = respV.Token
				} else {
					removeLeaseAt(idx)
				}
			}

		case op < 59 && len(activeLease) > 0: // ExtendLease (random confirmed lease)
			idx := pickRandomMatchingLease(rng, activeLease, false)
			if idx >= 0 {
				l := activeLease[idx]
				errL := legacy.ExtendLease(ctx, queue.ExtendLeaseReq{
					ItemIDHash: l.itemKey, LeaseToken: l.legacyTok, NewLeaseTTLMS: 6000, ClientID: "w",
				})
				errV := v2.ExtendLease(ctx, queuev2.ExtendLeaseReq{
					ItemKey: l.itemKey, Token: l.v2Tok, NewLeaseTTLMS: 6000, ClientID: "w",
				})
				assertSameErrorClass(t, seed, step, "ExtendLease", errL, errV)
				if errL != nil {
					removeLeaseAt(idx)
				}
			}

		case op < 68 && len(activeLease) > 0: // Requeue (random confirmed; includes far-future & cross-pointer)
			idx := pickRandomMatchingLease(rng, activeLease, false)
			if idx >= 0 {
				l := removeLeaseAt(idx)
				newAt := now + int64(rng.Intn(4000))
				if rng.Intn(3) == 0 {
					newAt = now + 40_000 + int64(rng.Intn(15_000)) // far-future direct-to-cold requeue!
				}
				replace := rng.Intn(2) == 0
				var newPayload []byte
				if replace {
					newPayload = []byte(fmt.Sprintf("requeued-%d-%d", seed, step))
				}
				var newPtr *queue.PointerKey
				// Cross-pointer move between normal pointers ptrs[0] <-> ptrs[1].
				if !isSeqPtr(l.ptr) && rng.Intn(3) == 0 {
					var target queue.PointerKey
					if l.ptr == ptrs[0] {
						target = ptrs[1]
					} else {
						target = ptrs[0]
					}
					newPtr = &target
				}
				var newAttempt *uint32
				if rng.Intn(2) == 0 {
					v := uint32(1 + rng.Intn(5))
					newAttempt = &v
				}
				var newFlags *uint16
				if rng.Intn(2) == 0 {
					v := uint16(rng.Intn(16))
					newFlags = &v
				}

				errL := legacy.Requeue(ctx, queue.RequeueReq{
					ItemIDHash: l.itemKey, LeaseToken: l.legacyTok, NewAtMS: newAt,
					NewPointer: newPtr,
					Payload:    newPayload, ReplacePayload: replace,
					Flags: newFlags, Attempt: newAttempt,
					ClientID: "w",
				})
				errV := v2.Requeue(ctx, queuev2.RequeueReq{
					ItemKey: l.itemKey, Token: l.v2Tok, NewAtMS: newAt,
					NewPointer: newPtr,
					Payload:    newPayload, ReplacePayload: replace,
					Flags: newFlags, Attempt: newAttempt,
					ClientID: "w",
				})
				assertSameErrorClass(t, seed, step, "Requeue", errL, errV)
				if errL == nil && newPtr != nil {
					for i := range knownItems {
						if knownItems[i].key == l.itemKey {
							knownItems[i].ptr = *newPtr
						}
					}
				}
			}

		case op < 78 && len(activeLease) > 0: // AckLease or CommitLease (random confirmed; includes dup follow-ups)
			idx := pickRandomMatchingLease(rng, activeLease, false)
			if idx >= 0 {
				l := activeLease[idx]
				if rng.Intn(2) == 0 {
					errL := legacy.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: l.itemKey, LeaseToken: l.legacyTok, ClientID: "w",
					})
					errV := v2.AckLease(ctx, queuev2.AckLeaseReq{
						ItemKey: l.itemKey, Token: l.v2Tok, ClientID: "w",
					})
					assertSameErrorClass(t, seed, step, "AckLease", errL, errV)
					if errL == nil || errors.Is(errL, queue.ErrInvalidLease) {
						removeLeaseAt(idx)
					}
				} else {
					var fReq queue.EnqueueReq
					if len(knownItems) > 0 && rng.Intn(5) == 0 {
						// Attempt duplicate CommitLease follow-up!
						dup := knownItems[rng.Intn(len(knownItems))]
						fReq = queue.EnqueueReq{
							Pointer:    dup.ptr,
							ItemID:     dup.id,
							GroupID:    dup.groupID,
							AtMS:       now + 1000,
							Sequential: dup.sequential,
							Payload:    []byte("dup-commit-pay"),
						}
					} else {
						nextItemID++
						fID := []byte(fmt.Sprintf("s%d-commit-%04d", seed, nextItemID))
						fReq = queue.EnqueueReq{
							Pointer:    l.ptr,
							ItemID:     fID,
							GroupID:    groups[rng.Intn(len(groups))],
							AtMS:       now + int64(rng.Intn(2000)),
							Sequential: isSeqPtr(l.ptr),
							Payload:    []byte(fmt.Sprintf("commit-pay-%d", nextItemID)),
						}
					}
					_, errL := legacy.CommitLease(ctx, queue.CommitLeaseReq{
						Ack:  queue.AckLeaseReq{ItemIDHash: l.itemKey, LeaseToken: l.legacyTok, ClientID: "w"},
						Next: []queue.EnqueueReq{fReq},
					})
					_, errV := v2.CommitLease(ctx, queuev2.CommitLeaseReq{
						Ack:  queuev2.AckLeaseReq{ItemKey: l.itemKey, Token: l.v2Tok, ClientID: "w"},
						Next: []queue.EnqueueReq{fReq},
					})
					assertSameErrorClass(t, seed, step, "CommitLease", errL, errV)
					if errL == nil {
						knownItems = append(knownItems, diffKnownItem{
							ptr:        fReq.Pointer,
							id:         fReq.ItemID,
							key:        queue.HashItemID(fReq.ItemID),
							groupID:    fReq.GroupID,
							sequential: fReq.Sequential,
						})
						removeLeaseAt(idx)
					} else if errors.Is(errL, queue.ErrInvalidLease) {
						removeLeaseAt(idx)
					}
				}
			}

		case op < 83 && len(knownItems) > 0: // CancelItem
			k := knownItems[rng.Intn(len(knownItems))]
			errL := legacy.CancelItem(ctx, queue.CancelItemReq{Pointer: k.ptr, ItemIDHash: k.key})
			errV := v2.CancelItem(ctx, queue.CancelItemReq{Pointer: k.ptr, ItemIDHash: k.key})
			assertSameErrorClass(t, seed, step, "CancelItem", errL, errV)

		case op < 86: // CancelGroup
			gid := groups[rng.Intn(len(groups))]
			errL := legacy.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid})
			errV := v2.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid})
			assertSameErrorClass(t, seed, step, "CancelGroup", errL, errV)
			if errL == nil {
				canceledGrp[gid] = true
			}

		case op < 88: // BulkCancel
			ptr := ptrs[rng.Intn(len(ptrs))]
			baseTS := clk.NowMS() - 10_000
			req := queue.BulkCancelReq{
				GroupScope: ptr.Scope.L4,
				StartMS:    baseTS,
				EndMS:      baseTS + int64(rng.Intn(15_000)),
			}
			errL := legacy.BulkCancel(ctx, req)
			errV := v2.BulkCancel(ctx, req)
			assertSameErrorClass(t, seed, step, "BulkCancel", errL, errV)

		case op < 92: // Scavenge (assert FULL ScavengeResp parity)
			scavL, errL := legacy.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10, RequeueDelayMS: 0})
			scavV, errV := v2.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10, RequeueDelayMS: 0})
			assertSameErrorClass(t, seed, step, "Scavenge", errL, errV)
			if scavL != scavV {
				t.Fatalf("seed %d step %d ScavengeResp mismatch: legacy=%+v v2=%+v", seed, step, scavL, scavV)
			}

		case op < 95: // ParkBucket / WakeGroup
			ptr := ptrs[rng.Intn(len(ptrs))]
			if rng.Intn(2) == 0 {
				errL := legacy.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 3000})
				errV := v2.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptr, TTLMS: 3000})
				assertSameErrorClass(t, seed, step, "ParkBucket", errL, errV)
			} else {
				errL := legacy.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4})
				errV := v2.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4})
				assertSameErrorClass(t, seed, step, "WakeGroup", errL, errV)
			}

		case op < 98 && len(staleLeases) > 0: // Stale lease fencing across ALL lease mutators!
			st := staleLeases[rng.Intn(len(staleLeases))]
			switch rng.Intn(5) {
			case 0:
				errL := legacy.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: st.itemKey, LeaseToken: st.legacyTok})
				errV := v2.AckLease(ctx, queuev2.AckLeaseReq{ItemKey: st.itemKey, Token: st.v2Tok})
				assertSameErrorClass(t, seed, step, "stale AckLease", errL, errV)
				if !errors.Is(errV, queue.ErrInvalidLease) {
					t.Fatalf("seed %d step %d stale AckLease expected ErrInvalidLease, got %v", seed, step, errV)
				}
			case 1:
				errL := legacy.ExtendLease(ctx, queue.ExtendLeaseReq{ItemIDHash: st.itemKey, LeaseToken: st.legacyTok, NewLeaseTTLMS: 3000})
				errV := v2.ExtendLease(ctx, queuev2.ExtendLeaseReq{ItemKey: st.itemKey, Token: st.v2Tok, NewLeaseTTLMS: 3000})
				assertSameErrorClass(t, seed, step, "stale ExtendLease", errL, errV)
				if !errors.Is(errV, queue.ErrInvalidLease) && !errors.Is(errV, queue.ErrCanceled) {
					t.Fatalf("seed %d step %d stale ExtendLease expected ErrInvalidLease/ErrCanceled, got %v", seed, step, errV)
				}
			case 2:
				errL := legacy.Requeue(ctx, queue.RequeueReq{ItemIDHash: st.itemKey, LeaseToken: st.legacyTok, NewAtMS: now})
				errV := v2.Requeue(ctx, queuev2.RequeueReq{ItemKey: st.itemKey, Token: st.v2Tok, NewAtMS: now})
				assertSameErrorClass(t, seed, step, "stale Requeue", errL, errV)
				if !errors.Is(errV, queue.ErrInvalidLease) {
					t.Fatalf("seed %d step %d stale Requeue expected ErrInvalidLease, got %v", seed, step, errV)
				}
			case 3:
				errL := legacy.ConfirmLease(ctx, queue.ConfirmLeaseReq{ItemIDHash: st.itemKey, LeaseToken: st.legacyTok, LeaseTTLMS: 3000})
				_, errV := v2.ConfirmLease(ctx, queuev2.ConfirmLeaseReq{ItemKey: st.itemKey, Token: st.v2Tok, LeaseTTLMS: 3000})
				if !errors.Is(errL, queue.ErrInvalidLease) && !errors.Is(errL, queue.ErrCanceled) {
					t.Fatalf("seed %d step %d stale ConfirmLease legacy expected ErrInvalidLease/ErrCanceled, got %v", seed, step, errL)
				}
				if !errors.Is(errV, queue.ErrInvalidLease) && !errors.Is(errV, queue.ErrCanceled) {
					t.Fatalf("seed %d step %d stale ConfirmLease v2 expected ErrInvalidLease/ErrCanceled, got %v", seed, step, errV)
				}
				if st.provisional {
					assertSameErrorClass(t, seed, step, "stale ConfirmLease(prov)", errL, errV)
				}
			case 4:
				_, errL := legacy.CommitLease(ctx, queue.CommitLeaseReq{
					Ack: queue.AckLeaseReq{ItemIDHash: st.itemKey, LeaseToken: st.legacyTok},
				})
				_, errV := v2.CommitLease(ctx, queuev2.CommitLeaseReq{
					Ack: queuev2.AckLeaseReq{ItemKey: st.itemKey, Token: st.v2Tok},
				})
				assertSameErrorClass(t, seed, step, "stale CommitLease", errL, errV)
				if !errors.Is(errV, queue.ErrInvalidLease) {
					t.Fatalf("seed %d step %d stale CommitLease expected ErrInvalidLease, got %v", seed, step, errV)
				}
			}

		default: // Advance clock
			clk.Advance(time.Duration(1000+rng.Intn(5000)) * time.Millisecond)
		}
	}

	// Final drain comparison: advance clock far enough to expire all leases,
	// unpark all buckets, scavenge, and drain every remaining live item in exact
	// ascending (AtMS, ItemKey) order!
	clk.Advance(180 * time.Second)
	for _, ptr := range ptrs {
		_ = legacy.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4})
		_ = v2.WakeGroup(ctx, queue.WakeGroupReq{GroupScope: ptr.Scope.L4})
	}
	for {
		sL, errL := legacy.Scavenge(ctx, queue.ScavengeReq{MaxItems: 64, RequeueDelayMS: 0})
		sV, errV := v2.Scavenge(ctx, queue.ScavengeReq{MaxItems: 64, RequeueDelayMS: 0})
		if errL != nil || errV != nil {
			t.Fatalf("seed %d final scavenge err: legacy=%v v2=%v", seed, errL, errV)
		}
		if sL != sV {
			t.Fatalf("seed %d final scavenge mismatch: legacy=%+v v2=%+v", seed, sL, sV)
		}
		if sL.Requeued == 0 && sL.DroppedCanceled == 0 && sL.ScavengeDropped == 0 {
			break
		}
	}

	for _, ptr := range ptrs {
		seq := isSeqPtr(ptr)
		for {
			cL, errL := legacy.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 16, Sequential: seq})
			cV, errV := v2.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: ptr, MaxItems: 16, Sequential: seq})
			if errL != nil || errV != nil {
				t.Fatalf("seed %d final drain err: legacy=%v v2=%v", seed, errL, errV)
			}
			if len(cL.Items) != len(cV.Items) {
				t.Fatalf("seed %d final drain count mismatch on ptr %v: legacy=%d v2=%d",
					seed, ptr.KeyHash, len(cL.Items), len(cV.Items))
			}
			if len(cL.Items) == 0 {
				break
			}
			for i := range cL.Items {
				il, iv := cL.Items[i], cV.Items[i]
				if il.AtMS != iv.AtMS || il.ItemIDHash != iv.ItemKey ||
					!bytes.Equal(il.ItemID, iv.ItemID) || il.GroupID != iv.GroupID ||
					il.Attempt != iv.Attempt || il.Flags != iv.Flags ||
					il.ScavengeCount != iv.ScavengeCount || !bytes.Equal(il.Payload, iv.Payload) {
					t.Fatalf("seed %d final drain item[%d] mismatch:\n  legacy=%+v\n  v2    =%+v",
						seed, i, il, iv)
				}
				if err := legacy.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: il.ItemIDHash, LeaseToken: il.LeaseToken}); err != nil {
					t.Fatalf("seed %d final legacy ack: %v", seed, err)
				}
				if err := v2.AckLease(ctx, queuev2.AckLeaseReq{ItemKey: iv.ItemKey, Token: iv.Token}); err != nil {
					t.Fatalf("seed %d final v2 ack: %v", seed, err)
				}
			}
		}
	}

	st := v2.Stats()
	if legacy.Stats().InProgCount != 0 || st.InProgItems != 0 ||
		st.HotItems != 0 || st.ProvisionalItems != 0 {
		t.Fatalf("seed %d non-empty hot/lease state after drain: legacyInProg=%d v2=%+v",
			seed, legacy.Stats().InProgCount, st)
	}
	if live := v2.Arena().Stats().LiveBytes; live != 0 {
		t.Fatalf("seed %d leaked Arena bytes after drain: LiveBytes=%d", seed, live)
	}
	// Verify zero deliverable items remain even far into the future (any remaining
	// ColdItems count reflects only O(1) lazy CancelGroup/BulkCancel tombstones).
	clk.Advance(24 * time.Hour)
	for _, ptr := range ptrs {
		cL, errL := legacy.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 16, Sequential: isSeqPtr(ptr)})
		cV, errV := v2.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: ptr, MaxItems: 16, Sequential: isSeqPtr(ptr)})
		if errL != nil || errV != nil || len(cL.Items) != 0 || len(cV.Items) != 0 {
			t.Fatalf("seed %d unexpected live items after drain on ptr %d: legacy=%d(%v) v2=%d(%v)",
				seed, ptr.KeyHash, len(cL.Items), errL, len(cV.Items), errV)
		}
	}
}

// TestLegacyVsV2ParityBatchMutateSingletonFinalize compares legacy
// queue/engine.Table and queue/v2.Partition side-by-side on ConfirmLeaseBatch,
// AckLeaseBatch, UnclaimAndPark, CancelPointer, MutateItemByID, Singleton, and
// FinalizeOnEmpty.
func TestLegacyVsV2ParityBatchMutateSingletonFinalize(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC))

	localLog := queueengine.NewLocalLog()
	legacy, err := queueengine.NewTable(queueengine.TableOptions{
		Log:   localLog,
		Clock: clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	localLog.BindTable(legacy)
	defer func() { _ = legacy.Close() }()

	fs := sim.NewSimFS(sim.NewRand(777))
	fs.SetRequireAlignedIO(coldlog.PageSize)
	ioPool := sys.NewIOPool(0, true)
	defer ioPool.Close()
	rp, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer rp.Close()
	clog, err := coldlog.Open(coldlog.Config{
		FS:                 fs,
		Clock:              clk,
		IOPool:             ioPool,
		ReadPool:           rp,
		PartitionID:        1,
		Epoch:              1,
		SegmentTargetBytes: 128 << 10,
		FlushThreshold:     32 << 10,
	})
	if err != nil {
		t.Fatalf("coldlog.Open: %v", err)
	}
	defer func() { _ = clog.Close() }()
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	if err != nil {
		t.Fatalf("NewMemPool: %v", err)
	}
	defer func() { _ = mp.Close() }()
	mh, err := mp.CreatePartition(ctx, 1, partition.PartitionID(1), 1)
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	defer func() { _ = mh.Close() }()
	idx := coldstore.NewMemBackend(mh)
	cstore, err := coldstore.Open(coldstore.Config{
		ColdLog:          clog,
		Index:            idx,
		Clock:            clk,
		DirectColdLeadMS: 10_000,
	})
	if err != nil {
		t.Fatalf("coldstore.Open: %v", err)
	}
	defer func() { _ = cstore.Close() }()
	v2, err := queuev2.Open(ctx, queuev2.Config{
		PartitionID:      1,
		OwnershipEpoch:   1,
		Role:             queuev2.RolePrimary,
		ColdStore:        cstore,
		Index:            idx,
		Clock:            clk,
		HotHeadMaxItems:  3,
		DirectColdLeadMS: 10_000,
	})
	if err != nil {
		t.Fatalf("queuev2.Open: %v", err)
	}
	defer func() { _ = v2.Close() }()

	mkPtr := func(l4, kh uint64) queue.PointerKey {
		var p queue.PointerKey
		binary.BigEndian.PutUint64(p.Scope.L1[0:8], 1)
		binary.BigEndian.PutUint64(p.Scope.L4[0:8], l4)
		p.BucketVer = 1
		p.BucketID = 1
		p.KeyHash = kh
		return p
	}
	mkGrp := func(tsMS int64, seq uint64) [16]byte {
		var g [16]byte
		u := uint64(tsMS)
		g[0] = byte(u >> 40)
		g[1] = byte(u >> 32)
		g[2] = byte(u >> 24)
		g[3] = byte(u >> 16)
		g[4] = byte(u >> 8)
		g[5] = byte(u)
		binary.BigEndian.PutUint64(g[8:16], seq)
		return g
	}
	assertErrParity := func(label string, errL, errV error) {
		t.Helper()
		if (errL != nil) != (errV != nil) {
			t.Fatalf("%s error presence mismatch: legacy=%v v2=%v", label, errL, errV)
		}
		for _, c := range []error{
			queue.ErrDuplicateItem,
			queue.ErrIdempotentDuplicate,
			queue.ErrSingletonExists,
			queue.ErrCanceled,
			queue.ErrInvalidLease,
			queue.ErrItemLeased,
			queue.ErrNotFound,
			queue.ErrInvalidArg,
			queue.ErrRunNotTracked,
		} {
			if errors.Is(errL, c) != errors.Is(errV, c) {
				t.Fatalf("%s error class %v mismatch: legacy=%v v2=%v", label, c, errL, errV)
			}
		}
	}

	now := clk.NowMS()
	ptr1 := mkPtr(10, 100)
	ptr2 := mkPtr(10, 200)
	ptr3 := mkPtr(10, 300)

	// 1. ConfirmLeaseBatch + AckLeaseBatch + IdempotencyTTLMS parity.
	for _, spec := range []struct {
		id   string
		atMS int64
	}{
		{"b-hot", now},
		{"b-cold", now + 20_000},
	} {
		req := queue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  []byte(spec.id),
			GroupID: mkGrp(now, 1),
			AtMS:    spec.atMS,
			Payload: []byte("p-" + spec.id),
		}
		_, eL := legacy.Enqueue(ctx, req)
		_, eV := v2.Enqueue(ctx, req)
		assertErrParity("enqueue "+spec.id, eL, eV)
	}
	clk.Advance(25 * time.Second)
	cL, eL := legacy.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr1, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
	cV, eV := v2.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: ptr1, MaxItems: 4, LeaseTTLMS: 5_000, Provisional: true})
	assertErrParity("claim prov batch", eL, eV)
	if len(cL.Items) != 2 || len(cV.Items) != 2 {
		t.Fatalf("claim prov count mismatch: L=%d V=%d", len(cL.Items), len(cV.Items))
	}
	confL, eL := legacy.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{
			{ItemIDHash: cL.Items[0].ItemIDHash, LeaseToken: cL.Items[0].LeaseToken, LeaseTTLMS: 8_000},
			{ItemIDHash: cL.Items[1].ItemIDHash, LeaseToken: cL.Items[1].LeaseToken, LeaseTTLMS: 8_000},
			{ItemIDHash: queue.HashItemID([]byte("none")), LeaseToken: 123, LeaseTTLMS: 8_000},
		},
	})
	confV, eV := v2.ConfirmLeaseBatch(ctx, queue.ConfirmLeaseBatchReq{
		Items: []queue.ConfirmLeaseReq{
			{ItemIDHash: cV.Items[0].ItemKey, LeaseToken: cV.Items[0].Token.Token, LeaseTTLMS: 8_000},
			{ItemIDHash: cV.Items[1].ItemKey, LeaseToken: cV.Items[1].Token.Token, LeaseTTLMS: 8_000},
			{ItemIDHash: queue.HashItemID([]byte("none")), LeaseToken: 123, LeaseTTLMS: 8_000},
		},
	})
	assertErrParity("ConfirmLeaseBatch", eL, eV)
	for i := range confL.Results {
		assertErrParity(fmt.Sprintf("ConfirmLeaseBatch[%d]", i), confL.Results[i].Err, confV.Results[i].Err)
		if confL.Results[i].LeaseExpiresAtMS != confV.Results[i].LeaseExpiresAtMS {
			t.Fatalf("ConfirmLeaseBatch[%d] expires mismatch: L=%d V=%d", i, confL.Results[i].LeaseExpiresAtMS, confV.Results[i].LeaseExpiresAtMS)
		}
	}

	ackL, eL := legacy.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{
		Items: []queue.AckLeaseReq{
			{ItemIDHash: cL.Items[0].ItemIDHash, LeaseToken: cL.Items[0].LeaseToken, IdempotencyTTLMS: 60_000},
			{ItemIDHash: cL.Items[1].ItemIDHash, LeaseToken: cL.Items[1].LeaseToken, IdempotencyTTLMS: 60_000},
			{ItemIDHash: queue.HashItemID([]byte("none")), LeaseToken: 456},
		},
	})
	ackV, eV := v2.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{
		Items: []queue.AckLeaseReq{
			{ItemIDHash: cV.Items[0].ItemKey, LeaseToken: cV.Items[0].Token.Token, IdempotencyTTLMS: 60_000},
			{ItemIDHash: cV.Items[1].ItemKey, LeaseToken: cV.Items[1].Token.Token, IdempotencyTTLMS: 60_000},
			{ItemIDHash: queue.HashItemID([]byte("none")), LeaseToken: 456},
		},
	})
	assertErrParity("AckLeaseBatch", eL, eV)
	for i := range ackL.Results {
		assertErrParity(fmt.Sprintf("AckLeaseBatch[%d]", i), ackL.Results[i].Err, ackV.Results[i].Err)
	}
	dupReq := queue.EnqueueReq{Pointer: ptr1, ItemID: []byte("b-hot"), GroupID: mkGrp(clk.NowMS(), 2), AtMS: clk.NowMS()}
	_, eL = legacy.Enqueue(ctx, dupReq)
	_, eV = v2.Enqueue(ctx, dupReq)
	assertErrParity("re-enqueue within IdempotencyTTLMS", eL, eV)
	if !errors.Is(eV, queue.ErrIdempotentDuplicate) {
		t.Fatalf("expected ErrIdempotentDuplicate, got %v", eV)
	}

	// 2. UnclaimAndPark + MutateItemByID + CancelPointer parity.
	now = clk.NowMS()
	for _, spec := range []struct {
		id      string
		atMS    int64
		attempt uint32
	}{
		{"u-1", now, 2},
		{"u-2", now + 20_000, 3},
	} {
		req := queue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  []byte(spec.id),
			GroupID: mkGrp(now, 3),
			AtMS:    spec.atMS,
			Attempt: spec.attempt,
			Payload: []byte("body-" + spec.id),
		}
		_, _ = legacy.Enqueue(ctx, req)
		_, _ = v2.Enqueue(ctx, req)
	}
	clk.Advance(25 * time.Second)
	uL, _ := legacy.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 4, LeaseTTLMS: 5_000})
	uV, _ := v2.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: ptr2, MaxItems: 4, LeaseTTLMS: 5_000})
	requeueAt := clk.NowMS() + 2_000
	eL = legacy.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr2,
		Items: []queue.AckLeaseReq{
			{ItemIDHash: uL.Items[0].ItemIDHash, LeaseToken: uL.Items[0].LeaseToken},
			{ItemIDHash: uL.Items[1].ItemIDHash, LeaseToken: uL.Items[1].LeaseToken},
		},
		ParkTTLMS:   4_000,
		RequeueAtMS: requeueAt,
	})
	eV = v2.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
		Pointer: ptr2,
		Items: []queue.AckLeaseReq{
			{ItemIDHash: uV.Items[0].ItemKey, LeaseToken: uV.Items[0].Token.Token},
			{ItemIDHash: uV.Items[1].ItemKey, LeaseToken: uV.Items[1].Token.Token},
		},
		ParkTTLMS:   4_000,
		RequeueAtMS: requeueAt,
	})
	assertErrParity("UnclaimAndPark", eL, eV)

	// MutateItemByID: reschedule + ResetAttempt on u-2, delete on u-1.
	u2Key := queue.HashItemID([]byte("u-2"))
	u1Key := queue.HashItemID([]byte("u-1"))
	mutReq := queue.MutateItemByIDReq{
		ItemIDHash:   u2Key,
		Pointer:      &ptr2,
		HasAtMS:      true,
		NewAtMS:      clk.NowMS() + 5_000,
		ResetAttempt: true,
		UnleasedOnly: true,
	}
	assertErrParity("MutateItemByID reschedule", legacy.MutateItemByID(ctx, mutReq), v2.MutateItemByID(ctx, mutReq))
	delReq := queue.MutateItemByIDReq{
		ItemIDHash:       u1Key,
		Pointer:          &ptr2,
		Delete:           true,
		IdempotencyTTLMS: 30_000,
	}
	assertErrParity("MutateItemByID delete", legacy.MutateItemByID(ctx, delReq), v2.MutateItemByID(ctx, delReq))

	gL, eL := legacy.GetItem(ctx, u2Key)
	gV, eV := v2.GetItem(ctx, u2Key)
	assertErrParity("GetItem after mutate", eL, eV)
	if gL.AtMS != gV.AtMS || gL.Attempt != gV.Attempt || !bytes.Equal(gL.Payload, gV.Payload) {
		t.Fatalf("GetItem after mutate mismatch:\n  L=%+v\n  V=%+v", gL, gV)
	}

	// CancelPointer parity.
	assertErrParity("CancelPointer", legacy.CancelPointer(ctx, ptr2), v2.CancelPointer(ctx, ptr2))
	postCancelReq := queue.EnqueueReq{Pointer: ptr2, ItemID: []byte("after-ptr-cancel"), GroupID: mkGrp(clk.NowMS(), 4), AtMS: clk.NowMS()}
	_, eL = legacy.Enqueue(ctx, postCancelReq)
	_, eV = v2.Enqueue(ctx, postCancelReq)
	assertErrParity("enqueue after CancelPointer", eL, eV)
	if !errors.Is(eV, queue.ErrCanceled) {
		t.Fatalf("expected ErrCanceled after CancelPointer, got %v", eV)
	}

	// 3. Singleton + FinalizeOnEmpty differential parity.
	now = clk.NowMS()
	var singKey [16]byte
	binary.BigEndian.PutUint64(singKey[0:8], 8888)
	g1 := mkGrp(now, 10)
	g2 := mkGrp(now, 11)

	reqStart := queue.EnqueueReq{
		Pointer:          ptr3,
		ItemID:           []byte("diff-foe-start"),
		GroupID:          g1,
		AtMS:             now,
		FinalizeOnEmpty:  true,
		SingletonKeyHash: singKey,
		HasSingletonKey:  true,
		Payload:          []byte("start"),
	}
	_, eL = legacy.Enqueue(ctx, reqStart)
	_, eV = v2.Enqueue(ctx, reqStart)
	assertErrParity("singleton start enqueue", eL, eV)

	// Conflicting singleton.
	reqConflict := queue.EnqueueReq{
		Pointer:          ptr3,
		ItemID:           []byte("diff-sing-conflict"),
		GroupID:          g2,
		AtMS:             now,
		SingletonKeyHash: singKey,
		HasSingletonKey:  true,
	}
	_, eL = legacy.Enqueue(ctx, reqConflict)
	_, eV = v2.Enqueue(ctx, reqConflict)
	assertErrParity("singleton conflict", eL, eV)
	if !errors.Is(eV, queue.ErrSingletonExists) {
		t.Fatalf("expected ErrSingletonExists, got %v", eV)
	}

	oL, okL, eL := legacy.GetSingletonRunID(ptr3.Scope.L4, singKey)
	oV, okV, eV := v2.GetSingletonRunID(ptr3.Scope.L4, singKey)
	assertErrParity("GetSingletonRunID", eL, eV)
	if okL != okV || oL != oV {
		t.Fatalf("GetSingletonRunID mismatch: L=(%x,%v) V=(%x,%v)", oL, okL, oV, okV)
	}

	// Claim & Confirm Start job -> activates FinalizeOnEmpty.
	scL, _ := legacy.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr3, MaxItems: 1})
	scV, _ := v2.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: ptr3, MaxItems: 1})
	if len(scL.Items) != 1 || len(scV.Items) != 1 {
		t.Fatalf("claim foe start mismatch: L=%d V=%d", len(scL.Items), len(scV.Items))
	}

	// Enqueue child step.
	reqChild := queue.EnqueueReq{
		Pointer: ptr3,
		ItemID:  []byte("diff-foe-child"),
		GroupID: g1,
		AtMS:    now + 10,
	}
	_, eL = legacy.Enqueue(ctx, reqChild)
	_, eV = v2.Enqueue(ctx, reqChild)
	assertErrParity("foe child enqueue", eL, eV)

	if irL, irV := legacy.InspectRun(ptr3.Scope.L4, g1), v2.InspectRun(ptr3.Scope.L4, g1); irL != irV {
		t.Fatalf("InspectRun mid-run mismatch: L=%+v V=%+v", irL, irV)
	}

	// Ack start, then claim & ack child -> both engines must atomically enqueue F!
	_ = legacy.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: scL.Items[0].ItemIDHash, LeaseToken: scL.Items[0].LeaseToken})
	_ = v2.AckLease(ctx, queuev2.AckLeaseReq{ItemKey: scV.Items[0].ItemKey, Token: scV.Items[0].Token})

	clk.Advance(20 * time.Millisecond)
	ccL, _ := legacy.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr3, MaxItems: 1})
	ccV, _ := v2.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: ptr3, MaxItems: 1})
	_ = legacy.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: ccL.Items[0].ItemIDHash, LeaseToken: ccL.Items[0].LeaseToken})
	_ = v2.AckLease(ctx, queuev2.AckLeaseReq{ItemKey: ccV.Items[0].ItemKey, Token: ccV.Items[0].Token})

	if irL, irV := legacy.InspectRun(ptr3.Scope.L4, g1), v2.InspectRun(ptr3.Scope.L4, g1); irL != irV {
		t.Fatalf("InspectRun finalizing mismatch: L=%+v V=%+v", irL, irV)
	}
	oL, okL, _ = legacy.GetSingletonRunID(ptr3.Scope.L4, singKey)
	oV, okV, _ = v2.GetSingletonRunID(ptr3.Scope.L4, singKey)
	if okL != okV || oL != oV || okV {
		t.Fatalf("singleton should be released on both engines: L=(%x,%v) V=(%x,%v)", oL, okL, oV, okV)
	}

	// Claim and ack finalize job F on both engines.
	finPtr := queue.FinalizePointer(ptr3.Scope)
	fcL, eL := legacy.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: finPtr, MaxItems: 1})
	fcV, eV := v2.ClaimBatch(ctx, queuev2.ClaimBatchReq{Pointer: finPtr, MaxItems: 1})
	assertErrParity("claim finalize job F", eL, eV)
	if len(fcL.Items) != 1 || len(fcV.Items) != 1 {
		t.Fatalf("claim finalize job F count mismatch: L=%d V=%d", len(fcL.Items), len(fcV.Items))
	}
	if fcL.Items[0].ItemIDHash != fcV.Items[0].ItemKey || !bytes.Equal(fcL.Items[0].ItemID, fcV.Items[0].ItemID) || fcL.Items[0].Flags != fcV.Items[0].Flags {
		t.Fatalf("finalize job F mismatch:\n  L=%+v\n  V=%+v", fcL.Items[0], fcV.Items[0])
	}
	_ = legacy.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: fcL.Items[0].ItemIDHash, LeaseToken: fcL.Items[0].LeaseToken})
	_ = v2.AckLease(ctx, queuev2.AckLeaseReq{ItemKey: fcV.Items[0].ItemKey, Token: fcV.Items[0].Token})

	if irL, irV := legacy.InspectRun(ptr3.Scope.L4, g1), v2.InspectRun(ptr3.Scope.L4, g1); irL != irV || irV.Tracked {
		t.Fatalf("InspectRun post-F mismatch: L=%+v V=%+v", irL, irV)
	}
	if live := v2.Arena().Stats().LiveBytes; live != 0 {
		t.Fatalf("v2 leaked Arena bytes: %d", live)
	}
}
