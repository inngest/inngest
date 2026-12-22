package queuev2

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func ccrEnv(k string, d int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return d
}

// TestStagedCancelStructSize ensures stagedCancel stays compact (48 bytes vs
// 576 bytes for WALOp) so pendingQueue cancel scans remain cache-friendly.
func TestStagedCancelStructSize(t *testing.T) {
	require.LessOrEqual(t, unsafe.Sizeof(stagedCancel{}), uintptr(48),
		"stagedCancel grew beyond 48 bytes")
}

// TestWALRequeueRejectsWakePointerBit verifies A6/A10 at the WAL codec layer:
// OpWakeGroup accepts HasWakePointer, while OpRequeue rejects HasWakePointer
// on both encode and decode so a requeue can never move an item across pointers.
func TestWALRequeueRejectsWakePointerBit(t *testing.T) {
	ptr1 := makePtr(61, 61, 1)
	ptr2 := makePtr(61, 61, 2)

	// OpWakeGroup with HasWakePointer round-trips cleanly.
	rawWake, err := EncodeBatchOps([]WALOp{{
		Kind:           OpWakeGroup,
		ScopeID:        ptr1.Scope.L4,
		HasWakePointer: true,
		WakePointer:    ptr2,
	}})
	require.NoError(t, err)
	decodedWake, err := DecodeBatchOps(rawWake)
	require.NoError(t, err)
	require.Len(t, decodedWake, 1)
	require.True(t, decodedWake[0].HasWakePointer)
	require.Equal(t, ptr2, decodedWake[0].WakePointer)

	// Encoding OpRequeue with HasWakePointer must fail with ErrCorruptOp.
	_, err = EncodeBatchOps([]WALOp{{
		Kind:           OpRequeue,
		Pointer:        ptr1,
		HasWakePointer: true,
		WakePointer:    ptr2,
	}})
	require.ErrorIs(t, err, ErrCorruptOp)

	// Forging opBitHasWakePointer onto a serialized OpRequeue must fail decode.
	rawReq, err := EncodeBatchOps([]WALOp{{
		Kind:    OpRequeue,
		Pointer: ptr1,
	}})
	require.NoError(t, err)
	// Batch header: version(1) + count(4) = 5; op header: kind(1) + bodyLen(4) = 5;
	// bits uint16 is at offset 10..12.
	forged := bytes.Clone(rawReq)
	bits := binary.BigEndian.Uint16(forged[10:12])
	binary.BigEndian.PutUint16(forged[10:12], bits|opBitHasWakePointer)
	_, err = DecodeBatchOps(forged)
	require.ErrorIs(t, err, ErrCorruptOp)
}

// TestStagedCancelDoesNotHideNewerEnqueue verifies A13:
// A staged unapplied cancel at cancelSeq blocks ClaimBatch (and sets
// RetrySelection) for jobs with enqSeq <= cancelSeq, and NEVER hides a newer
// job enqueued after the cancel (enqSeq > cancelSeq).
func TestStagedCancelDoesNotHideNewerEnqueue(t *testing.T) {
	ctx := context.Background()
	ptr := makePtr(62, 62, 1)
	now := int64(1_766_000_000_000)
	gid := makeGroupID(now, 1)
	key := queue.HashItemID([]byte("job-a13"))

	t.Run("MatchesOnlyEnqSeqAtOrBelowCancelSeq", func(t *testing.T) {
		cases := []struct {
			name string
			op   WALOp
		}{
			{"item", WALOp{Kind: OpCancelItem, ItemKey: key}},
			{"group", WALOp{Kind: OpCancelGroup, GroupID: gid}},
			{"pointer", WALOp{Kind: OpCancelPointer, Pointer: ptr}},
			{"bulk", WALOp{Kind: OpBulkCancel, ScopeID: ptr.Scope.L4, StartMS: 0, EndMS: math.MaxInt64}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fp := footprintOf([]WALOp{tc.op})
				fp.stampFirstSeq(10)
				p := &Partition{
					appliedSeq: 5,
					pendingQueue: []*queuedEnvelope{{
						lastSeq:   10,
						footprint: fp,
					}},
				}
				ptrHash := ptr.PointerHash()
				require.True(t, p.isPendingCanceledLocked(ptr, ptrHash, key, gid, 0, 5), "enqSeq < cancelSeq must match")
				require.True(t, p.isPendingCanceledLocked(ptr, ptrHash, key, gid, 0, 10), "enqSeq == cancelSeq must match")
				require.False(t, p.isPendingCanceledLocked(ptr, ptrHash, key, gid, 0, 11), "enqSeq > cancelSeq must NOT be hidden")
				require.False(t, p.isPendingCanceledLocked(ptr, ptrHash, key, gid, queue.ItemFlagFinalize, 5), "finalize item must never match")
			})
		}
	})

	// End-to-end ClaimBatch (provisional & confirmed): older job (enqSeq <= cancelSeq)
	// is skipped with RetrySelection=true while newer job (enqSeq > cancelSeq)
	// in the same pointer/group/scope is claimed immediately!
	for _, provisional := range []bool{true, false} {
		for _, kind := range []string{"group", "pointer", "bulk"} {
			t.Run(fmt.Sprintf("ClaimBatch/%s/provisional=%v", kind, provisional), func(t *testing.T) {
				clk := sim.NewSimClock(time.UnixMilli(now))
				r := newTestReplica(t, 6201, clk, 62, 1, RolePrimary, nil)
				p := r.part

				// Enqueue old job (seq=1) and new job (seq=2) on the same pointer & group.
				oldResp, err := p.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: []byte("old-job"), GroupID: gid, AtMS: now, Payload: []byte("old"),
				})
				require.NoError(t, err)
				newResp, err := p.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr, ItemID: []byte("new-job"), GroupID: gid, AtMS: now + 1, Payload: []byte("new"),
				})
				require.NoError(t, err)
				require.Less(t, oldResp.Seq, newResp.Seq)

				// Inject an unapplied staged cancel with cancelSeq == oldResp.Seq
				// (covers oldResp.Seq, strictly below newResp.Seq) into pendingQueue.
				var cancelOp WALOp
				switch kind {
				case "group":
					cancelOp = WALOp{Kind: OpCancelGroup, GroupID: gid}
				case "pointer":
					cancelOp = WALOp{Kind: OpCancelPointer, Pointer: ptr}
				case "bulk":
					cancelOp = WALOp{Kind: OpBulkCancel, ScopeID: ptr.Scope.L4, StartMS: 0, EndMS: math.MaxInt64}
				}
				fp := footprintOf([]WALOp{cancelOp})
				fp.stampFirstSeq(oldResp.Seq)

				p.commitMu.Lock()
				// Keep q.lastSeq > p.appliedSeq so the entry is treated as an active
				// unapplied envelope in pendingQueue while its cancel op carries exact
				// seq == oldResp.Seq (modeling an earlier op inside a multi-op envelope).
				q := &queuedEnvelope{
					lastSeq:   p.appliedSeq + 1,
					footprint: fp,
				}
				p.pendingQueue = append(p.pendingQueue, q)
				p.setStagedSeqLocked(p.appliedSeq + 1)
				p.commitMu.Unlock()

				clk.Advance(time.Second)
				resp, err := p.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     ptr,
					MaxItems:    2,
					Provisional: provisional,
					LeaseTTLMS:  30_000,
					ClientID:    "w1",
				})
				require.NoError(t, err)
				require.True(t, resp.RetrySelection, "skipping candidate due to pending cancel must set RetrySelection")
				require.Len(t, resp.Items, 1, "newer job (enqSeq > cancelSeq) must be claimed immediately")
				require.Equal(t, newResp.ItemKey, resp.Items[0].ItemKey)
				require.NotEqual(t, oldResp.ItemKey, resp.Items[0].ItemKey)
			})
		}
	}
}

// TestMustFollowNarrowsCancelAndMutateScope verifies B9:
// OpMutateItemByID and OpCancelItem only wait on unapplied group/bulk/pointer
// cancels that can actually overlap their target, while still waiting on
// overlapping cancels and failing closed when target coordinates are unknown.
func TestMustFollowNarrowsCancelAndMutateScope(t *testing.T) {
	ptr1 := makePtr(63, 63, 1)
	ptr2 := makePtr(63, 64, 2) // distinct Scope.L4 and distinct Pointer
	now := int64(1_766_000_000_000)
	gid1 := makeGroupID(now, 1)
	gid2 := makeGroupID(now+60_000, 2)
	k1 := queue.HashItemID([]byte("k1"))
	k2 := queue.HashItemID([]byte("k2"))

	makePrev := func(op WALOp) *itemFootprint {
		fp := footprintOf([]WALOp{op})
		fp.stampFirstSeq(10)
		return fp
	}

	prevPtr1 := makePrev(WALOp{Kind: OpCancelPointer, Pointer: ptr1})
	prevBulk1 := makePrev(WALOp{Kind: OpBulkCancel, ScopeID: ptr1.Scope.L4, StartMS: 0, EndMS: math.MaxInt64})
	prevBulkWin := makePrev(WALOp{Kind: OpBulkCancel, ScopeID: ptr2.Scope.L4, StartMS: 0, EndMS: now + 1000})
	prevGrp1 := makePrev(WALOp{Kind: OpCancelGroup, GroupID: gid1})

	// 1. OpMutateItemByID on (ptr2, gid2, k2) does NOT overlap ptr1, scope1, gid1, or out-of-window bulk cancel.
	mutOther := footprintOf([]WALOp{{Kind: OpMutateItemByID, Pointer: ptr2, GroupID: gid2, ItemKey: k2, EnqueueSeq: 1}})
	require.False(t, mutOther.mustFollow(prevPtr1), "different pointer must not wait")
	require.False(t, mutOther.mustFollow(prevBulk1), "different scope must not wait")
	require.False(t, mutOther.mustFollow(prevBulkWin), "group timestamp outside bulk window must not wait")
	require.False(t, mutOther.mustFollow(prevGrp1), "different group must not wait")

	// Overlapping OpMutateItemByID MUST wait.
	mutSame := footprintOf([]WALOp{{Kind: OpMutateItemByID, Pointer: ptr1, GroupID: gid1, ItemKey: k1, EnqueueSeq: 1}})
	require.True(t, mutSame.mustFollow(prevPtr1))
	require.True(t, mutSame.mustFollow(prevBulk1))
	require.True(t, mutSame.mustFollow(prevGrp1))

	// 2. OpCancelItem with Pointer+GroupID skips non-overlapping cancels; omits fail closed.
	cancelOtherFull := footprintOf([]WALOp{{Kind: OpCancelItem, Pointer: ptr2, GroupID: gid2, ItemKey: k2}})
	require.False(t, cancelOtherFull.mustFollow(prevPtr1))
	require.False(t, cancelOtherFull.mustFollow(prevBulk1))
	require.False(t, cancelOtherFull.mustFollow(prevBulkWin))
	require.False(t, cancelOtherFull.mustFollow(prevGrp1))

	cancelOtherNoGroup := footprintOf([]WALOp{{Kind: OpCancelItem, Pointer: ptr2, ItemKey: k2}})
	require.False(t, cancelOtherNoGroup.mustFollow(prevPtr1))
	require.False(t, cancelOtherNoGroup.mustFollow(prevBulk1))
	require.True(t, cancelOtherNoGroup.mustFollow(prevBulkWin), "unknown GroupID against windowed bulk on same scope must fail closed")
	require.True(t, cancelOtherNoGroup.mustFollow(prevGrp1), "unknown GroupID against CancelGroup must fail closed")

	cancelPointerless := footprintOf([]WALOp{{Kind: OpCancelItem, ItemKey: k2}})
	require.True(t, cancelPointerless.mustFollow(prevPtr1), "pointerless CancelItem must fail closed")
	require.True(t, cancelPointerless.mustFollow(prevBulk1), "pointerless CancelItem must fail closed")

	// 3. Live staging test: stuck unapplied CancelPointer(ptr1) / BulkCancel(scope1) / CancelGroup(gid1)
	// must NOT stall MutateItemByID or CancelItem on unrelated (ptr2, gid2, k2).
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	for _, cancelKind := range []string{"pointer", "bulk", "group"} {
		t.Run("LivePipeline/"+cancelKind, func(t *testing.T) {
			gate := &commitGate{}
			clk := sim.NewSimClock(time.UnixMilli(now))
			r := newTestReplica(t, 6301, clk, 63, 1, RolePrimary, gate.configure)
			p := r.part

			_, err := p.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, ItemID: []byte("item-1"), GroupID: gid1, AtMS: now, Payload: []byte("a")})
			require.NoError(t, err)
			r2, err := p.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr2, ItemID: []byte("item-2"), GroupID: gid2, AtMS: now + 5_000, Payload: []byte("b")})
			require.NoError(t, err)
			r3, err := p.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr2, ItemID: []byte("item-3"), GroupID: gid2, AtMS: now + 6_000, Payload: []byte("c")})
			require.NoError(t, err)

			staged := gate.staged()
			gate.block()

			cancelDone := make(chan error, 1)
			go func() {
				switch cancelKind {
				case "pointer":
					cancelDone <- p.CancelPointer(ctx, ptr1)
				case "bulk":
					cancelDone <- p.BulkCancel(ctx, queue.BulkCancelReq{GroupScope: ptr1.Scope.L4, StartMS: 0, EndMS: math.MaxInt64})
				case "group":
					cancelDone <- p.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid1})
				}
			}()
			require.True(t, gate.waitStaged(staged+1, 5*time.Second))

			// Both MutateItemByID and CancelItem on unrelated (ptr2, gid2) must stage immediately
			// without waiting for the blocked cancel on (ptr1, gid1).
			mutDone := make(chan error, 1)
			go func() {
				mutDone <- p.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: r2.ItemKey,
					Pointer:    &ptr2,
					HasAtMS:    true,
					NewAtMS:    now + 10_000,
				})
			}()
			require.True(t, gate.waitStaged(staged+2, 5*time.Second), "MutateItemByID on unrelated scope/pointer stalled behind %s cancel", cancelKind)

			ciDone := make(chan error, 1)
			go func() {
				ciDone <- p.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    ptr2,
					ItemIDHash: r3.ItemKey,
					GroupID:    gid2,
				})
			}()
			require.True(t, gate.waitStaged(staged+3, 5*time.Second), "CancelItem on unrelated scope/pointer/group stalled behind %s cancel", cancelKind)

			gate.release()
			require.NoError(t, <-cancelDone)
			require.NoError(t, <-mutDone)
			require.NoError(t, <-ciDone)
		})
	}
}

// TestRetriedConfirmMixedBatchAndAbortedCancel verifies B10:
//  1. A mixed batch containing [OpAckLease(K), OpCancelItem(other)] still makes
//     retried OpConfirmLease(K) wait (cannot slip behind the ack).
//  2. If a pending cancel rejects a retried ConfirmLease (while K is already
//     confirmed in inProg) and the cancel subsequently aborts, K's confirmed
//     lease remains intact and ackable.
func TestRetriedConfirmMixedBatchAndAbortedCancel(t *testing.T) {
	k1 := queue.HashItemID([]byte("b10-k1"))
	k2 := queue.HashItemID([]byte("b10-k2"))
	mixedPrev := footprintOf([]WALOp{
		{Kind: OpAckLease, ItemKey: k1},
		{Kind: OpCancelItem, ItemKey: k2},
	})
	mixedPrev.stampFirstSeq(10)
	conf := footprintOf([]WALOp{{Kind: OpConfirmLease, ItemKey: k1}})
	require.True(t, conf.mustFollow(mixedPrev), "retried ConfirmLease must wait on mixed batch containing AckLease of same item")

	pureCancelPrev := footprintOf([]WALOp{{Kind: OpCancelItem, ItemKey: k1}})
	pureCancelPrev.stampFirstSeq(11)
	require.False(t, conf.mustFollow(pureCancelPrev), "ConfirmLease must not wait on pure CancelItem (prevalidation rejects it)")

	// Live test: K is confirmed in inProg; a pending CancelItem(K) is staged,
	// a retried ConfirmLease(K) hits prevalidation and gets ErrCanceled, then
	// CancelItem(K) aborts via TruncateUncommitted — K's confirmed lease must
	// remain valid and ackable!
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	f := newStaleClaimFixture(t, 1, 0, false)
	p := f.rep.part
	job := f.claim(t, ctx, 1, true).Items[0]

	conf1, err := p.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey:    job.ItemKey,
		Token:      job.Token,
		LeaseTTLMS: 3_600_000,
	})
	require.NoError(t, err)

	staged := f.gate.staged()
	f.gate.block()
	cancelCtx, abandon := context.WithCancel(ctx)
	cancelErr := make(chan error, 1)
	go func() {
		cancelErr <- p.CancelItem(cancelCtx, queue.CancelItemReq{
			Pointer:    f.ptr,
			ItemIDHash: job.ItemKey,
		})
	}()
	require.True(t, f.gate.waitStaged(staged+1, 5*time.Second))

	// Exercise prevalidation directly with a retried OpConfirmLease while the
	// unapplied cancel is in pendingQueue.
	p.commitMu.Lock()
	out, perr := p.prevalidatePrimaryOpsLocked(ctx, []WALOp{{
		Kind:       OpConfirmLease,
		Pointer:    f.ptr,
		ItemKey:    job.ItemKey,
		GroupID:    job.GroupID,
		EnqueueSeq: job.EnqueueSeq,
		HasToken:   true,
		Token:      job.Token,
	}}, nil)
	p.commitMu.Unlock()
	require.NoError(t, perr)
	require.NotNil(t, out)
	require.ErrorIs(t, out.err, queue.ErrCanceled)

	// Abort the pending cancel.
	abandon()
	require.Error(t, <-cancelErr)
	f.gate.release()
	p.TruncateUncommitted()

	// Original confirmed lease must still be intact and retry ConfirmLease / AckLease must succeed.
	retryResp, err := p.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey:    job.ItemKey,
		Token:      job.Token,
		LeaseTTLMS: 3_600_000,
	})
	require.NoError(t, err)
	require.Equal(t, conf1.Token, retryResp.Token)
	require.NoError(t, p.AckLease(ctx, AckLeaseReq{
		ItemKey: job.ItemKey,
		Token:   conf1.Token,
	}))
	require.Zero(t, p.inProg.Len())
}

// TestStagedCancelScanZeroAllocs verifies C5:
// Scanning pendingQueue in place via isPendingCanceledLocked performs 0 heap
// allocations per call even with 1024 unapplied cancels queued.
func TestStagedCancelScanZeroAllocs(t *testing.T) {
	ptr := makePtr(3, 3, 1)
	ptrHash := ptr.PointerHash()
	key := queue.HashItemID([]byte("probe-zero-alloc"))
	gid := makeGroupID(5, 999999)

	for _, pend := range []int{0, 64, 1024} {
		t.Run(fmt.Sprintf("pending=%d", pend), func(t *testing.T) {
			p := &Partition{}
			for i := range pend {
				fp := footprintOf([]WALOp{{Kind: OpCancelGroup, GroupID: makeGroupID(1000, uint64(i+1))}})
				fp.stampFirstSeq(partition.PartitionSeq(i + 1))
				p.pendingQueue = append(p.pendingQueue, &queuedEnvelope{
					lastSeq:   partition.PartitionSeq(i + 1),
					footprint: fp,
				})
			}
			allocs := testing.AllocsPerRun(200, func() {
				if p.isPendingCanceledLocked(ptr, ptrHash, key, gid, 0, 1) {
					t.Fatal("unexpected cancel match")
				}
			})
			require.Zero(t, allocs, "in-place pending cancel scan must allocate 0 times (pending=%d)", pend)
		})
	}
}

// BenchmarkStagedCancelScan measures the in-place pending cancel scan cost
// (C5: 0 B/op, 0 allocs/op regardless of pendingQueue depth).
func BenchmarkStagedCancelScan(b *testing.B) {
	for _, pend := range []int{0, 64, 1024, 8192} {
		for _, items := range []int{32, 2048} {
			b.Run(fmt.Sprintf("pending=%d/items=%d", pend, items), func(b *testing.B) {
				p := &Partition{}
				for i := range pend {
					fp := footprintOf([]WALOp{{Kind: OpCancelGroup, GroupID: makeGroupID(1000, uint64(i+1))}})
					fp.stampFirstSeq(partition.PartitionSeq(i + 1))
					p.pendingQueue = append(p.pendingQueue, &queuedEnvelope{
						lastSeq:   partition.PartitionSeq(i + 1),
						footprint: fp,
					})
				}
				ptr := makePtr(3, 3, 1)
				ptrHash := ptr.PointerHash()
				gid := makeGroupID(5, 999999)
				b.ReportAllocs()
				for b.Loop() {
					for i := range items {
						p.isPendingCanceledLocked(ptr, ptrHash, queue.ItemKey{byte(i)}, gid, 0, 1)
					}
				}
			})
		}
	}
}

// batchFailOnNthErrCtx returns nil for the first (failOn-1) Err() calls, then
// invokes onBefore (off all coldstore/coldlog locks!) and returns context.Canceled.
type batchFailOnNthErrCtx struct {
	context.Context
	calls    atomic.Int32
	failOn   int32
	onBefore func()
}

func (c *batchFailOnNthErrCtx) Err() error {
	n := c.calls.Add(1)
	if n == c.failOn {
		if c.onBefore != nil {
			c.onBefore()
		}
		return context.Canceled
	}
	if n > c.failOn {
		return context.Canceled
	}
	return c.Context.Err()
}

// TestEnqueueBatchRollbackBumpsColdMutateGen verifies A12:
// When an OpEnqueueBatch materializes child 0 into cold storage and then child
// 1 fails, rollback deletes child 0 from coldstore and MUST bump p.coldMutateGen
// so any concurrent off-commitMu ClaimBatch that scanned child 0 before rollback
// detects staleness and NEVER claims/reserves the rolled-back item (even when a
// pre-existing sibling cold item keeps ColdCount > 0).
func TestEnqueueBatchRollbackBumpsColdMutateGen(t *testing.T) {
	for _, provisional := range []bool{true, false} {
		t.Run(fmt.Sprintf("provisional=%v", provisional), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			clk := sim.NewSimClock(time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC))
			r := newTestReplica(t, 7601, clk, 76, 1, RolePrimary, nil)
			part := r.part

			ptr := makePtr(76, 76, 1)
			now := clk.NowMS()
			gid := makeGroupID(now, 1)

			// 1. Pre-populate 1 future direct-cold sibling so ColdCount remains > 0 after rollback.
			sibResp, err := part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("sibling-cold"),
				GroupID: gid,
				AtMS:    now + 600_050,
				Payload: bytes.Repeat([]byte("S"), 256),
			})
			require.NoError(t, err)
			require.True(t, sibResp.DirectCold)

			// 2. Build an OpEnqueueBatch (op.NowMS = now) with two direct-cold children:
			//    - child 0: AtMS = now+600_010 (sorts BEFORE sibling!)
			//    - child 1: AtMS = now+600_020 (fails PutDirectCold via batchFailOnNthErrCtx!)
			child0Req := queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("rolled-back-child-0"),
				GroupID: gid,
				AtMS:    now + 600_010,
				Payload: bytes.Repeat([]byte("R"), 256),
			}
			child0Key := queue.HashItemID(child0Req.ItemID)
			child1Req := queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("failing-child-1"),
				GroupID: gid,
				AtMS:    now + 600_020,
				Payload: bytes.Repeat([]byte("F"), 256),
			}
			child1Key := queue.HashItemID(child1Req.ItemID)
			env, err := EncodeEnvelope(76, 1, 2, []WALOp{{
				Kind:  OpEnqueueBatch,
				NowMS: now,
				Items: []WALOp{
					makeEnqueueWALOp(child0Req, child0Key, now),
					makeEnqueueWALOp(child1Req, child1Key, now),
				},
			}})
			require.NoError(t, err)

			// Advance clock past now+600_050 so both child 0 and sibling are due for ClaimBatch.
			// env carries op.NowMS = now, so applyEnqueueOneInternalLocked still routes both
			// children direct-to-cold!
			clk.Advance(610 * time.Second)

			claimScanned := make(chan struct{})
			rollbackDone := make(chan struct{})
			claimDone := make(chan ClaimBatchResp, 1)
			claimErr := make(chan error, 1)

			// child 0's PutDirectCold calls ctx.Err() once (call 1 -> nil, succeeds!).
			// child 1's PutDirectCold calls ctx.Err() before taking any coldstore/coldlog
			// lock (call 2 -> fires onBefore, then returns context.Canceled!).
			bctx := &batchFailOnNthErrCtx{
				Context: ctx,
				failOn:  2,
				onBefore: func() {
					// Flush spill buffers so child 0 is readable from coldlog & index
					// before ClaimBatch scans it, while holding zero coldstore locks.
					require.NoError(t, r.cstore.FlushSpillBuffers(ctx))
					go func() {
						claimCtx := &interruptReadCtx{
							Context: ctx,
							before: func() {
								close(claimScanned)
								<-rollbackDone
							},
						}
						resp, cerr := part.ClaimBatch(claimCtx, ClaimBatchReq{
							Pointer:     ptr,
							MaxItems:    1,
							Provisional: provisional,
							LeaseTTLMS:  30_000,
							ClientID:    "racer",
						})
						claimErr <- cerr
						claimDone <- resp
					}()
					select {
					case <-claimScanned:
					case <-time.After(5 * time.Second):
						t.Errorf("timed out waiting for ClaimBatch to scan child 0")
					}
				},
			}

			genBefore := part.coldMutateGenFor(ptr)
			applyErr := part.ApplyEnvelope(bctx, env)
			require.ErrorIs(t, applyErr, context.Canceled)
			genAfter := part.coldMutateGenFor(ptr)

			close(rollbackDone)

			resp := <-claimDone
			cerr := <-claimErr
			if provisional {
				require.NoError(t, cerr)
				for _, it := range resp.Items {
					require.NotEqual(t, child0Key, it.ItemKey, "provisional ClaimBatch must NEVER reserve rolled-back child 0")
				}
				require.Zero(t, part.Stats().ProvisionalItems, "rolled-back child 0 must not leave a provisional reservation")
			} else {
				for _, it := range resp.Items {
					require.NotEqual(t, child0Key, it.ItemKey, "confirmed ClaimBatch must NEVER claim rolled-back child 0")
				}
				// Verify dropStaleClaimsLocked directly with the pre-rollback coldMutGen
				// to prove coldMutateGen invalidation drops child 0 independently of applyIncomplete!
				part.commitMu.Lock()
				sel := &claimSelection{
					qid:        func() uint64 { q, _ := part.LookupQueueID(ptr); return q }(),
					coldMutGen: genBefore,
					live: []dueCandidate{{
						atMS:       child0Req.AtMS,
						itemKey:    child0Key,
						enqueueSeq: 2,
						isCold:     true,
					}},
				}
				ops := []WALOp{{Kind: OpClaim, Pointer: ptr, ItemKey: child0Key, AtMS: child0Req.AtMS, EnqueueSeq: 2}}
				derr := part.dropStaleClaimsLocked(ctx, ops, sel)
				part.commitMu.Unlock()
				require.NoError(t, derr)
				require.Empty(t, sel.live, "dropStaleClaimsLocked must drop rolled-back child 0 via coldMutateGen")
			}
			require.Greater(t, genAfter, genBefore, "EnqueueBatch cold rollback must bump coldMutateGen (A12)")
		})
	}
}

type ccrJob struct {
	key   queue.ItemKey
	group [16]byte
	ptr   queue.PointerKey
}

// TestClaimCancelRecheckStress (ported from R5 CCR stress with fixed drain-loop
// TOCTOU): workers, cancels, by-ID mutations, requeues, and checkpoints run
// concurrently; the recorded WAL is then audited and replayed onto two
// followers (one pruning aggressively, one never pruning) asserting parity.
func TestClaimCancelRecheckStress(t *testing.T) {
	seeds := ccrEnv("QV2_CCR_SEEDS", 2)
	seed0 := ccrEnv("QV2_CCR_SEED0", 0)
	for seed := range seeds {
		t.Run(fmt.Sprint(seed+seed0), func(t *testing.T) {
			runClaimCancelRecheckStress(t, uint64(seed+seed0))
		})
	}
}

func runClaimCancelRecheckStress(t *testing.T, seed uint64) {
	ctx, stop := context.WithTimeout(context.Background(), 120*time.Second)
	defer stop()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	var stage, emu sync.Mutex
	var envs []partition.MutationEnvelope
	r := newTestReplica(t, 7, clk, 1, 1, RolePrimary, func(c *Config) {
		c.StageLocker = &stage
		c.DefaultLeaseTTLMS = 36_000_000
		c.DefaultProvisionalTTLMS = 36_000_000
		c.OnStageEnvelope = func(_ context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
			env.Payload = slices.Clone(env.Payload)
			emu.Lock()
			envs = append(envs, env)
			emu.Unlock()
			d := time.Duration(rand.IntN(2000)) * time.Microsecond
			return func(context.Context) error { time.Sleep(d); return nil }, false, nil
		}
	})
	p := r.part
	ptrs := []queue.PointerKey{makePtr(31, 31, 1), makePtr(31, 31, 2), makePtr(32, 32, 1)}
	var jmu sync.Mutex
	var jobs []ccrJob
	acked := map[queue.ItemKey]int{}
	canceled := map[queue.ItemKey]bool{}
	hot := make(chan ccrJob, 64)
	byKey := map[queue.ItemKey]ccrJob{}
	var nConf, nConfCancel, nRetry, nCancels int64
	bad := func(what string, err error) {
		if err == nil || errors.Is(err, queue.ErrNotFound) || errors.Is(err, queue.ErrInvalidLease) || errors.Is(err, queue.ErrCanceled) || errors.Is(err, queue.ErrItemLeased) {
			return
		}
		t.Errorf("%s: %v", what, err)
	}
	rounds := ccrEnv("QV2_CCR_ROUNDS", 3)
	jobsPerRound := ccrEnv("QV2_CCR_JOBS", 120)
	cnt := 0
	for round := range rounds {
		rng := rand.New(rand.NewPCG(seed, uint64(round)))
		for range jobsPerRound {
			cnt++
			ptr := ptrs[rng.IntN(3)]
			at := clk.NowMS() + int64(rng.IntN(1000))
			if rng.IntN(3) > 0 {
				at = clk.NowMS() + DefaultDirectColdLeadMS + 5_000 + int64(rng.IntN(1000))
			}
			g := makeGroupID(clk.NowMS(), uint64(1+cnt/2))
			res, err := p.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "s%d", cnt),
				GroupID: g,
				AtMS:    at,
				Payload: []byte("payload"),
			})
			require.NoError(t, err)
			j := ccrJob{res.ItemKey, g, ptr}
			jobs = append(jobs, j)
			byKey[res.ItemKey] = j
		}
		clk.Advance(time.Duration(DefaultDirectColdLeadMS+10_000) * time.Millisecond)
		var halt atomic.Bool
		var wg sync.WaitGroup
		var cancelWG sync.WaitGroup
		ackJob := func(key queue.ItemKey, tok queue.LogicalLeaseToken, rg *rand.Rand) {
			if rg.IntN(4) == 0 {
				att := uint32(1)
				bad("requeue", p.Requeue(ctx, RequeueReq{
					ItemKey: key,
					Token:   tok,
					NewAtMS: clk.NowMS() - int64(rg.IntN(100)),
					Attempt: &att,
				}))
				return
			}
			if rg.IntN(6) == 0 {
				bad("reset", p.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: key, ResetAttempt: true}))
			}
			err := p.AckLease(ctx, AckLeaseReq{ItemKey: key, Token: tok})
			bad("ack", err)
			if err == nil {
				jmu.Lock()
				acked[key]++
				if acked[key] > 1 {
					t.Errorf("acked twice")
				}
				jmu.Unlock()
			}
		}
		for w := range 6 {
			wg.Go(func() {
				rg := rand.New(rand.NewPCG(seed+99, uint64(round*100+w)))
				for !halt.Load() {
					ptr := ptrs[rg.IntN(3)]
					prov := rg.IntN(3) > 0
					resp, err := p.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 1 + rg.IntN(6), Provisional: prov})
					bad("claim", err)
					if resp.RetrySelection {
						atomic.AddInt64(&nRetry, 1)
					}
					if len(resp.Items) == 0 {
						time.Sleep(time.Duration(rg.IntN(300)) * time.Microsecond)
						continue
					}
					if !prov {
						for _, it := range resp.Items {
							ackJob(it.ItemKey, it.Token, rg)
						}
						continue
					}
					for _, it := range resp.Items {
						if rg.IntN(3) == 0 {
							select {
							case hot <- byKey[it.ItemKey]:
							default:
							}
						}
					}
					time.Sleep(time.Duration(rg.IntN(1500)) * time.Microsecond)
					if rg.IntN(8) == 0 {
						var rel []queue.ClaimedItem
						for _, it := range resp.Items {
							rel = append(rel, queue.ClaimedItem{ItemIDHash: it.ItemKey, LeaseToken: it.Token.Token})
						}
						p.ReleaseVolatileTokens(rel)
						continue
					}
					if rg.IntN(2) == 0 {
						for _, it := range resp.Items {
							req := ConfirmLeaseReq{ItemKey: it.ItemKey, Token: it.Token, LeaseTTLMS: 36_000_000}
							if rg.IntN(4) == 0 {
								wg.Go(func() { _, err := p.ConfirmLease(ctx, req); bad("confirm retry", err) })
							}
							c, err := p.ConfirmLease(ctx, req)
							bad("confirm", err)
							atomic.AddInt64(&nConf, 1)
							if errors.Is(err, queue.ErrCanceled) {
								atomic.AddInt64(&nConfCancel, 1)
							}
							if err == nil {
								ackJob(it.ItemKey, c.Token, rg)
							}
						}
						continue
					}
					var req queue.ConfirmLeaseBatchReq
					for _, it := range resp.Items {
						req.Items = append(req.Items, queue.ConfirmLeaseReq{ItemIDHash: it.ItemKey, LeaseToken: it.Token.Token})
					}
					c, err := p.ConfirmLeaseBatch(ctx, req)
					bad("confirm batch", err)
					for i, res := range c.Results {
						bad("confirm item", res.Err)
						atomic.AddInt64(&nConf, 1)
						if errors.Is(res.Err, queue.ErrCanceled) {
							atomic.AddInt64(&nConfCancel, 1)
						}
						if res.Err == nil {
							if e, ok := p.inProg.Get(resp.Items[i].ItemKey); ok {
								ackJob(resp.Items[i].ItemKey, e.Token, rg)
							}
						}
					}
				}
			})
		}
		for w := range 8 {
			cancelWG.Go(func() {
				rg := rand.New(rand.NewPCG(seed+7, uint64(round*100+w)))
				for range 12 {
					j := jobs[len(jobs)-1-rg.IntN(jobsPerRound)]
					if rg.IntN(4) > 0 {
						select {
						case j = <-hot:
						case <-time.After(5 * time.Millisecond):
						}
					}
					switch k := rg.IntN(12); {
					case k < 4:
						bad("cancel item", p.CancelItem(ctx, queue.CancelItemReq{Pointer: j.ptr, ItemIDHash: j.key}))
					case k < 8:
						bad("cancel group", p.CancelGroup(ctx, queue.CancelGroupReq{GroupID: j.group}))
					case k < 9 && w == 0 && round%2 == 1:
						bad("bulk", p.BulkCancel(ctx, queue.BulkCancelReq{GroupScope: j.ptr.Scope.L4, StartMS: 0, EndMS: groupTimestampMS(j.group) - 1}))
					case k < 10:
						bad("by id move", p.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: j.key, NewAtMS: clk.NowMS() - 5, HasAtMS: true}))
					default:
						if err := p.MutateItemByID(ctx, queue.MutateItemByIDReq{ItemIDHash: j.key, Delete: true}); err == nil {
							jmu.Lock()
							canceled[j.key] = true
							jmu.Unlock()
						} else {
							bad("by id delete", err)
						}
					}
					atomic.AddInt64(&nCancels, 1)
					time.Sleep(time.Duration(rg.IntN(500)) * time.Microsecond)
				}
			})
		}
		wg.Go(func() {
			for !halt.Load() {
				_, err := p.Checkpoint(ctx)
				bad("checkpoint", err)
				time.Sleep(2 * time.Millisecond)
			}
		})

		// Wait for all cancel/mutate goroutines first, then drain with a single
		// consistent Stats snapshot (eliminating the R5 drain-loop TOCTOU).
		cancelWG.Wait()
		dl := time.Now().Add(20 * time.Second)
		for {
			time.Sleep(10 * time.Millisecond)
			st := p.Stats()
			if st.HotItems == 0 && st.ColdItems == 0 && st.ProvisionalItems == 0 && st.InProgItems == 0 && st.AppliedSeq == st.StagedSeq {
				break
			}
			if time.Now().After(dl) {
				t.Errorf("round %d did not drain: stats %+v", round, st)
				break
			}
		}
		halt.Store(true)
		wg.Wait()
	}

	// Audit of the recorded WAL.
	type state struct{ enq int }
	pos := map[queue.ItemKey]*state{}
	meta := map[queue.ItemKey]ccrJob{}
	for _, j := range jobs {
		meta[j.key] = j
	}
	gone := map[queue.ItemKey]string{}
	viol := 0
	claims := 0
	end := func(f func(j ccrJob) bool, why string) {
		for k, j := range meta {
			if pos[k] != nil && gone[k] == "" && f(j) {
				gone[k] = why
			}
		}
	}
	model := newTestReplica(t, 5, sim.NewSimClock(time.UnixMilli(clk.NowMS())), 1, 1, RoleFollower, nil)
	staleAcks := 0
	for i, env := range envs {
		ops, err := DecodeEnvelopeOps(env)
		require.NoError(t, err)
		valid := map[queue.ItemKey]bool{}
		for _, op := range ops {
			if op.Kind == OpAckLease {
				_, valid[op.ItemKey] = model.part.inProg.Validate(op.ItemKey, op.Token)
			}
		}
		_ = model.part.ApplyEnvelope(ctx, env)
		for _, op := range ops {
			switch op.Kind {
			case OpEnqueue:
				pos[op.ItemKey] = &state{enq: i}
			case OpClaim, OpConfirmLease:
				claims++
				if why := gone[op.ItemKey]; why != "" {
					viol++
					if viol < 6 {
						t.Errorf("env %d kind %v of a job that ended by %s", i, op.Kind, why)
					}
				}
			case OpAckLease:
				if valid[op.ItemKey] {
					gone[op.ItemKey] = "ack"
				} else {
					staleAcks++
				}
			case OpMutateItemByID:
				if op.MutateDelete {
					gone[op.ItemKey] = "delete"
				}
			case OpCancelItem:
				end(func(j ccrJob) bool { return j.key == op.ItemKey }, "cancel item")
			case OpCancelGroup:
				end(func(j ccrJob) bool { return j.group == op.GroupID }, "cancel group")
			case OpBulkCancel:
				end(func(j ccrJob) bool {
					ts := groupTimestampMS(j.group)
					return j.ptr.Scope.L4 == op.ScopeID && ts >= op.StartMS && ts <= op.EndMS
				}, "bulk")
			}
		}
	}
	for _, j := range jobs {
		if gone[j.key] == "" {
			t.Errorf("job lost: neither acked nor canceled")
		}
	}

	// Replay the exact WAL onto two followers (one pruning aggressively, one never pruning).
	keep := newTestReplica(t, 8, sim.NewSimClock(time.UnixMilli(clk.NowMS())), 1, 1, RoleFollower, nil)
	prune := newTestReplica(t, 9, sim.NewSimClock(time.UnixMilli(clk.NowMS())), 1, 1, RoleFollower, nil)
	diverged := 0
	for i, env := range envs {
		e1 := keep.part.ApplyEnvelope(ctx, env)
		e2 := prune.part.ApplyEnvelope(ctx, env)
		if (e1 == nil) != (e2 == nil) && diverged < 5 {
			t.Errorf("env %d apply errors differ: %v / %v", i, e1, e2)
			diverged++
		}
		if i%23 == 0 {
			checkpointAfterGC(t, prune)
		} else {
			_, err := prune.part.Checkpoint(ctx)
			require.NoError(t, err)
		}
		a, b := keep.part.inProg.SnapshotAll(), prune.part.inProg.SnapshotAll()
		if len(a) != len(b) {
			diverged++
			if diverged < 5 {
				t.Errorf("env %d leases differ %d / %d", i, len(a), len(b))
			}
		}
	}
	for _, x := range []*testReplica{keep, prune} {
		if l := x.part.inProg.Len(); l != p.inProg.Len() {
			t.Errorf("leases at the end %d, primary %d", l, p.inProg.Len())
		}
	}
	t.Logf("jobs=%d acked=%d envs=%d claims=%d confirms=%d confirm-canceled=%d retry-selection=%d cancels=%d stale-acks=%d violations=%d",
		len(jobs), len(acked), len(envs), claims, nConf, nConfCancel, nRetry, nCancels, staleAcks, viol)
}
