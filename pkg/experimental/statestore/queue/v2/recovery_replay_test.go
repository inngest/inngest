package queuev2

import (
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// replayTest runs the public operations on a primary with a follower, and
// keeps the plain map of the recovery oracle next to them.
type replayTest struct {
	*oracleRun
	t *testing.T
}

func newReplayTest(t *testing.T) *replayTest {
	t.Helper()
	run, err := newOracleRun(12, sim.PowerLossDropAll, t.Logf)
	t.Cleanup(run.close)
	r := &replayTest{
		oracleRun: run,
		t:         t,
	}
	r.ok(err)
	return r
}

func (r *replayTest) ok(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *replayTest) enqueue(id string, group uint64, delayMS int64) *oracleItem {
	r.t.Helper()
	now := r.clk.NowMS()
	req := queue.EnqueueReq{
		Pointer: r.ptrs[0],
		ItemID:  []byte(id),
		GroupID: makeGroupID(now, group),
		AtMS:    now + delayMS,
		Payload: []byte("payload of " + id),
	}
	_, err := r.pri.part.Enqueue(r.ctx, req)
	r.ok(err)
	r.ok(r.add(req))
	r.groups = append(r.groups, req.GroupID)
	return r.model[queue.HashItemID(req.ItemID)]
}

func (r *replayTest) claim(it *oracleItem) {
	r.t.Helper()
	resp, err := r.pri.part.ClaimBatch(r.ctx, ClaimBatchReq{
		Pointer:     it.ptr,
		MaxItems:    1,
		LookaheadMS: 1_000_000,
		LeaseTTLMS:  60_000,
		ClientID:    "w",
	})
	r.ok(err)
	if len(resp.Items) != 1 || resp.Items[0].ItemKey != it.key() {
		r.t.Fatalf("claim returned %d items, want %s", len(resp.Items), it.req.ItemID)
	}
	it.leased, it.token, it.expires = true, resp.Items[0].Token, resp.Items[0].LeaseExpiresAtMS
}

func (r *replayTest) requeue(it *oracleItem, delayMS int64) {
	r.t.Helper()
	at := r.clk.NowMS() + delayMS
	r.ok(r.pri.part.Requeue(r.ctx, RequeueReq{
		ItemKey:  it.key(),
		Token:    it.token,
		NewAtMS:  at,
		ClientID: "w",
	}))
	it.leased, it.at, it.attempt = false, at, it.attempt+1
}

func (r *replayTest) ack(it *oracleItem) {
	r.t.Helper()
	r.ok(r.pri.part.AckLease(r.ctx, AckLeaseReq{
		ItemKey:  it.key(),
		Token:    it.token,
		ClientID: "w",
	}))
	r.remove(it)
}

func (r *replayTest) mutate(it *oracleItem, req queue.MutateItemByIDReq) {
	r.t.Helper()
	req.ItemIDHash, req.Pointer = it.key(), &it.ptr
	r.ok(r.pri.part.MutateItemByID(r.ctx, req))
	if req.Delete {
		r.remove(it)
		return
	}
	it.at = req.NewAtMS
}

func (r *replayTest) cancelScope(startMS, endMS int64) {
	r.t.Helper()
	r.ok(r.pri.part.BulkCancel(r.ctx, queue.BulkCancelReq{
		GroupScope: r.ptrs[0].Scope.L4,
		StartMS:    startMS,
		EndMS:      endMS,
	}))
	r.stats["cancelbulk"]++
}

func (r *replayTest) checkpoint() {
	r.t.Helper()
	_, err := r.pri.part.Checkpoint(r.ctx)
	r.ok(err)
}

// crashAfterFlush makes the index durable ahead of the checkpoint file, stops
// the primary, and replays the WAL.
func (r *replayTest) crashAfterFlush() {
	r.t.Helper()
	_, err := r.pri.cstore.FlushPendingSST(r.ctx)
	r.ok(err)
	r.ok(r.pri.memPool.DBForGroup(1).FlushContext(r.ctx))
	r.ok(r.crash(r.pri, 1, -1))
}

// finish checks the live items, checkpoints, and delivers every item once.
func (r *replayTest) finish() {
	r.t.Helper()
	r.ok(r.compare())
	r.checkpoint()
	r.ok(r.compare())
	r.ok(r.drain())
}

func TestReplayCancelAfterBackoffRequeueStaysCanceled(t *testing.T) {
	r := newReplayTest(t)
	it := r.enqueue("x", 1, 0)
	r.claim(it)
	r.checkpoint()
	r.requeue(it, 600_000)
	r.ok(r.pri.part.CancelItem(r.ctx, queue.CancelItemReq{
		Pointer:    it.ptr,
		ItemIDHash: it.key(),
		GroupID:    it.req.GroupID,
	}))
	r.remove(it)
	r.crashAfterFlush()
	r.finish()
}

func TestReplayDeleteAfterBackoffRequeueStaysDeleted(t *testing.T) {
	r := newReplayTest(t)
	it := r.enqueue("x", 1, 0)
	r.claim(it)
	r.checkpoint()
	r.requeue(it, 600_000)
	r.mutate(it, queue.MutateItemByIDReq{Delete: true})
	r.crashAfterFlush()
	r.finish()
}

// Under Single-Cut, deleting/canceling a pre-checkpoint cold row defers the
// delete in activeCut until Checkpoint embeds pendingCut in checkpoint.bin and
// commits it to Pebble. If CommitCheckpointCut fails after checkpoint.bin is
// durable and the follower crashes, reopen must finish deleting the row.
func TestReplayFinishesDeleteWhenOnlyTombstoneIsDurable(t *testing.T) {
	for _, kind := range []string{"cancel", "delete"} {
		t.Run(kind, func(t *testing.T) {
			r := newReplayTest(t)
			it := r.enqueue("x", 1, 600_000)
			_, err := r.fol.part.Checkpoint(r.ctx)
			r.ok(err)
			if kind == "cancel" {
				r.ok(r.pri.part.CancelItem(r.ctx, queue.CancelItemReq{
					Pointer:    it.ptr,
					ItemIDHash: it.key(),
					GroupID:    it.req.GroupID,
				}))
				r.remove(it)
			} else {
				r.mutate(it, queue.MutateItemByIDReq{Delete: true})
			}
			// Persist checkpoint.bin (carrying pendingCut.Deletes) on the follower
			// while aborting strictly before CommitCheckpointCut leaves the pre-cut
			// Pebble row behind.
			hookErr := errors.New("injected beforeCommitCut failure")
			r.fol.part.SetBeforeCommitCutHookForTest(func() error { return hookErr })
			if _, err := r.fol.part.Checkpoint(r.ctx); !errors.Is(err, hookErr) {
				t.Fatalf("expected beforeCommitCut hook error, got %v", err)
			}
			r.fol.part.SetBeforeCommitCutHookForTest(nil)
			r.ok(r.fol.memPool.DBForGroup(1).FlushContext(r.ctx))
			r.ok(r.crash(r.fol, 1, -1))
			_, err = r.fol.part.Checkpoint(r.ctx)
			r.ok(err)
			r.finish()
		})
	}
}

// replay skips the reschedule, because the tombstone of the cancel covers the
// item.  the row then has an earlier due time than the cancel expects.
func TestReplayRemovesRescheduledRowAtItsDueTime(t *testing.T) {
	for _, kind := range []string{"cancel", "delete"} {
		t.Run(kind, func(t *testing.T) {
			r := newReplayTest(t)
			it := r.enqueue("x", 1, 0)
			r.claim(it)
			r.enqueue("y", 2, 500_000)
			r.checkpoint()
			r.requeue(it, 300_000)
			r.mutate(it, queue.MutateItemByIDReq{
				HasAtMS: true,
				NewAtMS: r.clk.NowMS() + 400_000,
			})
			if kind == "cancel" {
				r.ok(r.pri.part.CancelItem(r.ctx, queue.CancelItemReq{
					Pointer:    it.ptr,
					ItemIDHash: it.key(),
					GroupID:    it.req.GroupID,
				}))
				r.remove(it)
			} else {
				r.mutate(it, queue.MutateItemByIDReq{Delete: true})
			}
			r.crashAfterFlush()
			r.finish()
		})
	}
}

// Under Single-Cut, acking/committing a pre-checkpoint cold lease defers its
// row delete into checkpoint.bin's pendingCut. A crash strictly after
// checkpoint.bin rename and before CommitCheckpointCut leaves the Pebble row
// behind; recovery must finish deleting it and count it once.
func TestReplayFinishesAckWhenOnlyTombstoneIsDurable(t *testing.T) {
	for _, kind := range []string{"ack", "commit"} {
		t.Run(kind, func(t *testing.T) {
			r := newReplayTest(t)
			it := r.enqueue("x", 1, 300_000)
			r.enqueue("y", 2, 500_000)
			_, err := r.fol.part.Checkpoint(r.ctx)
			r.ok(err)
			r.claim(it)
			if kind == "ack" {
				r.ack(it)
			} else {
				_, err := r.pri.part.CommitLease(r.ctx, CommitLeaseReq{
					Ack: AckLeaseReq{
						ItemKey:  it.key(),
						Token:    it.token,
						ClientID: "w",
					},
				})
				r.ok(err)
				r.remove(it)
			}
			hookErr := errors.New("injected beforeCommitCut failure")
			r.fol.part.SetBeforeCommitCutHookForTest(func() error { return hookErr })
			if _, err := r.fol.part.Checkpoint(r.ctx); !errors.Is(err, hookErr) {
				t.Fatalf("expected beforeCommitCut hook error, got %v", err)
			}
			r.fol.part.SetBeforeCommitCutHookForTest(nil)
			r.ok(r.fol.memPool.DBForGroup(1).FlushContext(r.ctx))
			r.ok(r.crash(r.fol, 1, -1))
			_, err = r.fol.part.Checkpoint(r.ctx)
			r.ok(err)
			r.finish()
		})
	}
}

// the checkpoint contains the lease of a cold item, and the index does not
// contain its row.  an unclaim in place must not count the missing row.
func TestReplayUnclaimOfLeaseWithoutRowKeepsColdCount(t *testing.T) {
	r := newReplayTest(t)
	it := r.enqueue("x", 1, 300_000)
	r.enqueue("y", 2, 500_000)
	r.claim(it)
	r.checkpoint()
	r.ok(r.pri.part.UnclaimAndPark(r.ctx, queue.UnclaimAndParkReq{
		Pointer: it.ptr,
		Items: []queue.AckLeaseReq{
			{
				ItemIDHash:   it.key(),
				LeaseToken:   it.token.Token,
				LogicalToken: it.token,
			},
		},
		ClientID: "w",
	}))
	it.leased = false
	r.claim(it)
	r.requeue(it, 400_000)
	r.crashAfterFlush()
	r.finish()
}

// the group counts must stay exact when replay finds that the canceled row is
// already gone, or a cancel of the group misses the sibling.
func TestReplayCancelKeepsGroupSibling(t *testing.T) {
	r := newReplayTest(t)
	first := r.enqueue("x", 1, 600_000)
	r.enqueue("y", 1, 500_000)
	r.groups = r.groups[:1]
	r.ok(r.pri.part.CancelItem(r.ctx, queue.CancelItemReq{
		Pointer:    first.ptr,
		ItemIDHash: first.key(),
		GroupID:    first.req.GroupID,
	}))
	r.remove(first)
	r.crashAfterFlush()
	r.finish()
}

func TestReplayRequeueThenSpillLeavesOneRow(t *testing.T) {
	r := newReplayTest(t)
	r.enqueue("z", 1, 500_000)
	r.checkpoint()
	it := r.enqueue("x", 2, 0)
	r.claim(it)
	r.requeue(it, 2_000)
	r.pri.part.TryReclaimBytes(1 << 20)
	r.crashAfterFlush()
	r.ok(r.compare())
	r.claim(it)
	r.ack(it)
	r.finish()
}

func TestReplaySameIDEnqueueAfterBulkCancelIsNotLost(t *testing.T) {
	r := newReplayTest(t)
	r.enqueue("z", 1, 500_000)
	r.checkpoint()
	r.clk.Advance(10 * time.Second)
	now := r.clk.NowMS()
	it := r.enqueue("x", 2, 500_000)
	r.cancelScope(now, now)
	r.remove(it)
	r.clk.Advance(5 * time.Second)
	r.enqueue("x", 3, 495_000)
	r.crashAfterFlush()
	r.finish()
}

// the checkpoint contains the lease.  the requeue and the spill run before the
// checkpoint file is durable.
func TestReplaySpillDuringCheckpointLeavesOneRow(t *testing.T) {
	for _, by := range []string{"reclaim", "enqueue"} {
		t.Run(by, func(t *testing.T) {
			r := newReplayTest(t)
			r.enqueue("z", 1, 500_000)
			r.checkpoint()
			it := r.enqueue("x", 2, 0)
			r.claim(it)
			ran := false
			r.pri.during = func() {
				ran = true
				r.requeue(it, 2_000)
				if by == "reclaim" {
					r.pri.part.TryReclaimBytes(1 << 20)
					return
				}
				for i := range 8 {
					r.enqueue(string(rune('a'+i)), 3, 0)
				}
			}
			r.checkpoint()
			if !ran {
				t.Fatal("no operation ran during the checkpoint")
			}
			r.crashAfterFlush()
			r.finish()
		})
	}
}

// An ingested post-checkpoint SST table is durable immediately while the
// trailing metadata flush fails; crash recovery must purge seq > ckptSeq and
// replay cleanly leaving exactly one row.
func TestReplayRequeueWithLostMarkerLeavesOneRow(t *testing.T) {
	r := newReplayTest(t)
	r.enqueue("z", 1, 500_000)
	r.checkpoint()
	it := r.enqueue("x", 2, 0)
	r.claim(it)
	r.requeue(it, 500_000)
	r.pri.failFlushAfterIngest = true
	if _, err := r.pri.cstore.FlushPendingSST(r.ctx); err == nil {
		t.Fatal("the flush after the ingest did not fail")
	}
	r.ok(r.crash(r.pri, 1, -1))
	r.finish()
}

// recovery deletes the row of the rescheduled item, so its pointer is empty
// until replay reaches the operation that writes the item again.
func TestReplayKeepsPointerOfRescheduledItem(t *testing.T) {
	r := newReplayTest(t)
	it := r.enqueue("x", 1, 600_000)
	r.checkpoint()
	r.cancelScope(1, 2)
	r.mutate(it, queue.MutateItemByIDReq{
		HasAtMS: true,
		NewAtMS: r.clk.NowMS() + 5_000,
	})
	r.crashAfterFlush()
	r.finish()
}

func TestReplayKeepsGroupOfRequeuedItem(t *testing.T) {
	r := newReplayTest(t)
	first := r.enqueue("x", 1, 0)
	second := r.enqueue("y", 2, 100_000)
	r.checkpoint()
	r.claim(first)
	r.ack(first)
	r.claim(second)
	r.requeue(second, 2_000)
	r.crashAfterFlush()
	r.ok(r.pri.part.CancelGroup(r.ctx, queue.CancelGroupReq{GroupID: second.req.GroupID}))
	r.remove(second)
	r.finish()
}

// the index contains canceled rows until GC sweeps them.  a restart must not
// count them as live items.
func TestRestartDoesNotCountCanceledRows(t *testing.T) {
	r := newReplayTest(t)
	it := r.enqueue("x", 1, 600_000)
	now := r.clk.NowMS()
	r.clk.Advance(5 * time.Second)
	leased := r.enqueue("y", 2, 0)
	r.cancelScope(now, now)
	r.remove(it)
	r.claim(leased)
	// the second file no longer lists the pointer for a recount.
	r.checkpoint()
	r.checkpoint()
	r.crashAfterFlush()
	r.ack(leased)
	r.finish()
}

// replay skips the enqueue of a canceled item, so the item can be leased before
// its pointer exists.  the pointer must still count that lease when a later
// enqueue creates it.  without the count, the cancel releases the pointer while
// another item is leased, and ItemsByGroup loses the other item.
func TestReplayCountsLeaseTakenBeforeItsPointer(t *testing.T) {
	r := newReplayTest(t)
	x := r.enqueue("x", 1, 500_000)
	r.claim(x)
	y := r.enqueue("y", 2, 500_000)
	r.claim(y)
	r.ok(r.pri.part.CancelItem(r.ctx, queue.CancelItemReq{
		Pointer:    x.ptr,
		ItemIDHash: x.key(),
		GroupID:    x.req.GroupID,
	}))
	r.remove(x)
	r.crashAfterFlush()
	r.checkpoint()
	r.requeue(y, 400_000)
	r.finish()
}

// replay skips the enqueue of a deleted item, so its pointer does not exist
// when the delete is applied.  the delete must still record the item ID and
// remove the item from its run.  without them this replica accepts a repeated
// enqueue that the other replicas refuse, and the run stays open.
func TestReplayedDeleteWithoutPointerKeepsItsRecords(t *testing.T) {
	r := newReplayTest(t)
	now := r.clk.NowMS()
	req := queue.EnqueueReq{
		Pointer:          r.ptrs[0],
		ItemID:           []byte("x"),
		GroupID:          makeGroupID(now, 1),
		AtMS:             now + 500_000,
		Payload:          []byte("payload of x"),
		HasSingletonKey:  true,
		SingletonKeyHash: [16]byte{7},
	}
	_, err := r.pri.part.Enqueue(r.ctx, req)
	r.ok(err)
	key := queue.HashItemID(req.ItemID)
	r.known = append(r.known, req)
	r.ok(r.pri.part.MutateItemByID(r.ctx, queue.MutateItemByIDReq{
		ItemIDHash:       key,
		Pointer:          &req.Pointer,
		Delete:           true,
		IdempotencyTTLMS: 60_000,
	}))
	r.crashAfterFlush()
	r.ok(r.compareRecords())
	if _, err := r.pri.part.Enqueue(r.ctx, req); !errors.Is(err, queue.ErrIdempotentDuplicate) {
		r.t.Fatalf("a repeated enqueue returned %v", err)
	}
	other := req
	other.ItemID = []byte("y")
	other.GroupID = makeGroupID(now, 2)
	if _, err := r.pri.part.Enqueue(r.ctx, other); err != nil {
		r.t.Fatalf("the run of the deleted item still has the singleton key: %v", err)
	}
}
