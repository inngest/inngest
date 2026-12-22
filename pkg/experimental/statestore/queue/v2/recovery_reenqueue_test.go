package queuev2

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// enqueueAt repeats an enqueue of the same item ID at a fixed due time.
func (r *replayTest) enqueueAt(id string, group [16]byte, atMS int64, payload string) *oracleItem {
	r.t.Helper()
	req := queue.EnqueueReq{
		Pointer: r.ptrs[0],
		ItemID:  []byte(id),
		GroupID: group,
		AtMS:    atMS,
		Payload: []byte(payload),
	}
	_, err := r.pri.part.Enqueue(r.ctx, req)
	if errors.Is(err, queue.ErrCanceled) {
		r.t.Skip("the cancel blocks this enqueue")
	}
	r.ok(err)
	r.ok(r.add(req))
	r.groups = append(r.groups, group)
	return r.model[queue.HashItemID(req.ItemID)]
}

func (r *replayTest) flushIndex(rep *oracleReplica) {
	r.t.Helper()
	_, err := rep.cstore.FlushPendingSST(r.ctx)
	r.ok(err)
	r.ok(rep.memPool.DBForGroup(1).FlushContext(r.ctx))
}

// the order key does not contain the enqueue sequence, so a second enqueue of
// the same item at the same due time uses the order row of the first one.
// replay of the first enqueue must not take the row from the second one.
func TestReplayKeepsSecondEnqueueAtSameDueTime(t *testing.T) {
	for _, kind := range []string{"item", "group", "bulk", "pointer", "delete"} {
		for _, side := range []string{"primary", "follower"} {
			for _, ckpt := range []string{"before", "between", "after_cancel"} {
				for _, crashes := range []int{1, 2} {
					t.Run(fmt.Sprintf("%s/%s/checkpoint_%s/crashes_%d", kind, side, ckpt, crashes), func(t *testing.T) {
						r := newReplayTest(t)
						rep := r.pri
						if side == "follower" {
							rep = r.fol
						}
						checkpoint := func(when string) {
							if when == ckpt {
								_, err := rep.part.Checkpoint(r.ctx)
								r.ok(err)
							}
						}
						now := r.clk.NowMS()
						r.enqueueAt("z", makeGroupID(now-50_000, 9), now+550_000, "z")
						checkpoint("before")
						it := r.enqueueAt("x", makeGroupID(now, 1), now+500_000, "first")
						checkpoint("between")
						second := makeGroupID(now, 2)
						switch kind {
						case "item":
							r.ok(r.pri.part.CancelItem(r.ctx, queue.CancelItemReq{
								Pointer:    it.ptr,
								ItemIDHash: it.key(),
								GroupID:    it.req.GroupID,
							}))
							r.remove(it)
						case "delete":
							r.mutate(it, queue.MutateItemByIDReq{Delete: true})
						case "group":
							r.ok(r.pri.part.CancelGroup(r.ctx, queue.CancelGroupReq{GroupID: it.req.GroupID}))
							r.stats["cancelgroup"]++
							r.remove(it)
						case "bulk":
							r.cancelScope(now, now)
							r.remove(it)
						case "pointer":
							r.ok(r.pri.part.CancelPointer(r.ctx, it.ptr))
							r.stats["cancelptr"]++
							clear(r.model)
						}
						checkpoint("after_cancel")
						r.clk.Advance(5 * time.Second)
						r.enqueueAt("x", second, now+500_000, "second")
						r.flushIndex(rep)
						for range crashes {
							r.ok(r.crash(rep, 0, -1))
							r.ok(r.compare())
							r.flushIndex(rep)
						}
						r.finish()
					})
				}
			}
		}
	}
}

// a parked pointer keeps its descriptor after a cancel.  the canceled rows must
// not come back after the cancel record is gone.
func TestRestartAfterPointerCancelOfParkedPointer(t *testing.T) {
	r := newReplayTest(t)
	it := r.enqueue("x", 1, 500_000)
	r.ok(r.pri.part.UnclaimAndPark(r.ctx, queue.UnclaimAndParkReq{
		Pointer:      it.ptr,
		ParkWakeAtMS: r.clk.NowMS() + 400_000,
		ClientID:     "w",
	}))
	r.ok(r.pri.part.CancelPointer(r.ctx, it.ptr))
	r.stats["cancelptr"]++
	r.remove(it)
	for range 3 {
		r.checkpoint()
		r.ok(r.gc(r.pri))
	}
	r.crashAfterFlush()
	r.finish()
}
