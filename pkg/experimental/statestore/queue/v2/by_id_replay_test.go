package queuev2

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// byIDRemovals contains the operations that end a job.  ack claims the job
// first, so the job must be the first one in the queue.
var byIDRemovals = map[string]func(r *replayTest, it *oracleItem){
	"ack": func(r *replayTest, it *oracleItem) {
		r.claim(it)
		r.ack(it)
	},
	"delete": func(r *replayTest, it *oracleItem) {
		r.mutate(it, queue.MutateItemByIDReq{Delete: true})
	},
	"cancel": func(r *replayTest, it *oracleItem) {
		r.ok(r.pri.part.CancelItem(r.ctx, queue.CancelItemReq{
			Pointer:    it.ptr,
			ItemIDHash: it.key(),
			GroupID:    it.req.GroupID,
		}))
		r.remove(it)
	},
	"cancel group": func(r *replayTest, it *oracleItem) {
		r.ok(r.pri.part.CancelGroup(r.ctx, queue.CancelGroupReq{GroupID: it.req.GroupID}))
		r.remove(it)
		r.stats["cancelgroup"]++
	},
}

// crashBothAfterFlush restarts the follower and then the primary.  their
// indexes contain all writes, but the last checkpoint is older.
func (r *replayTest) crashBothAfterFlush() {
	r.t.Helper()
	_, err := r.fol.cstore.FlushPendingSST(r.ctx)
	r.ok(err)
	r.ok(r.fol.memPool.DBForGroup(1).FlushContext(r.ctx))
	r.ok(r.crash(r.fol, 1, -1))
	r.crashAfterFlush()
}

func (r *replayTest) checkpointBoth() {
	r.t.Helper()
	_, err := r.fol.part.Checkpoint(r.ctx)
	r.ok(err)
	r.checkpoint()
}

// recovery deletes the row of the changed job, and replay then removes the last
// other job of the queue.  the record of the change contains the only copy.
func TestReplayKeepsJobChangedByIDWhenQueueBecomesEmpty(t *testing.T) {
	for _, change := range []string{"to hot", "to cold", "reset attempt"} {
		for name, removeSibling := range byIDRemovals {
			t.Run(change+" after sibling "+name, func(t *testing.T) {
				r := newReplayTest(t)
				job := r.enqueue("job", 1, 0)
				r.claim(job)
				r.requeue(job, 600_000)
				sibling := r.enqueue("sibling", 2, 500_000)
				r.checkpointBoth()
				removeSibling(r, sibling)
				req := queue.MutateItemByIDReq{
					HasAtMS: true,
					NewAtMS: r.clk.NowMS(),
				}
				switch change {
				case "to cold":
					req.NewAtMS += 550_000
				case "reset attempt":
					req.NewAtMS, req.ResetAttempt = job.at, true
					job.attempt = 0
				}
				r.mutate(job, req)
				r.crashBothAfterFlush()
				r.finish()
			})
		}
	}
}

// the job moves to cold and ends after the checkpoint.  the index then contains
// its tombstone but not its row, and replay writes the row again.
func TestReplayDoesNotRunEndedJobThatMovedToCold(t *testing.T) {
	for _, move := range []string{"requeue", "reschedule"} {
		for _, withSibling := range []bool{false, true} {
			for name, end := range byIDRemovals {
				if name == "ack" && withSibling {
					// the claim takes the sibling, which is due earlier.
					continue
				}
				where := " alone"
				if withSibling {
					where = " beside a sibling"
				}
				t.Run(move+" then "+name+where, func(t *testing.T) {
					r := newReplayTest(t)
					job := r.enqueue("job", 1, 0)
					if move == "requeue" {
						r.claim(job)
					}
					if withSibling {
						r.enqueue("sibling", 2, 500_000)
					}
					r.checkpointBoth()
					if move == "requeue" {
						r.requeue(job, 600_000)
					} else {
						r.mutate(job, queue.MutateItemByIDReq{
							HasAtMS: true,
							NewAtMS: r.clk.NowMS() + 600_000,
						})
					}
					end(r, job)
					r.crashBothAfterFlush()
					r.ok(r.compare())
					// the checkpoint removes the tombstone.
					r.checkpointBoth()
					r.crashBothAfterFlush()
					r.finish()
				})
			}
		}
	}
}

// a sibling keeps ColdCount above zero, so only the lookup of the job can tell
// that it is gone.
func TestChangeByIDDoesNotRestoreEndedJob(t *testing.T) {
	for name, end := range byIDRemovals {
		t.Run(name, func(t *testing.T) {
			r := newReplayTest(t)
			job := r.enqueue("job", 1, 400_000)
			r.enqueue("sibling", 2, 500_000)
			r.checkpointBoth()
			r.mutate(job, queue.MutateItemByIDReq{
				HasAtMS: true,
				NewAtMS: r.clk.NowMS() + 450_000,
			})
			end(r, job)
			refused := func(when string) {
				t.Helper()
				records := len(r.wal)
				for _, rep := range []*oracleReplica{r.pri, r.fol} {
					role := rep.part.Role()
					rep.part.role.Store(uint32(RolePrimary))
					for _, req := range []queue.MutateItemByIDReq{
						{
							HasAtMS: true,
							NewAtMS: r.clk.NowMS(),
						},
						{
							HasAtMS: true,
							NewAtMS: r.clk.NowMS() + 700_000,
						},
						{
							ResetAttempt: true,
						},
						{
							Delete: true,
						},
					} {
						req.ItemIDHash, req.Pointer = job.key(), &job.ptr
						if err := rep.part.MutateItemByID(r.ctx, req); !errors.Is(err, queue.ErrNotFound) {
							t.Fatalf("%s: replica %s returned %v, want ErrNotFound", when, rep.name, err)
						}
					}
					rep.part.role.Store(uint32(role))
				}
				if len(r.wal) != records {
					t.Fatalf("%s: a refused change is in the WAL", when)
				}
				r.ok(r.compare())
			}
			refused("live")
			r.crashBothAfterFlush()
			refused("after replay")
			r.checkpointBoth()
			refused("after the tombstone is removed")
			r.crashBothAfterFlush()
			refused("after a restart without a tombstone")
			r.finish()
		})
	}
}

// the record of a change contains the whole job.  if the change does not wait
// for the staged operation that ends the job, apply restores the job.
func TestChangeByIDWaitsForStagedEndOfJob(t *testing.T) {
	for _, name := range []string{"ack", "delete", "cancel", "cancel group"} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
			defer stop()
			var envs []partition.MutationEnvelope
			staged, release := make(chan struct{}, 4), make(chan struct{})
			blocking := false
			pri := newTestReplica(t, 61, nil, 1, 1, RolePrimary, func(c *Config) {
				c.OnStageEnvelope = func(_ context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
					envs = append(envs, env)
					if !blocking {
						return nil, false, nil
					}
					staged <- struct{}{}
					return func(context.Context) error {
						<-release
						return nil
					}, false, nil
				}
			})
			ptr := makeTestPtr(1, 1, 1, 1, 1, 1)
			group := makeGroupID(pri.clk.NowMS(), 1)
			for i, id := range []string{"job", "sibling"} {
				_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(id),
					GroupID: makeGroupID(pri.clk.NowMS(), uint64(i+1)),
					AtMS:    pri.clk.NowMS() + int64(i+4)*100_000,
					Payload: []byte(id),
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			key := queue.HashItemID([]byte("job"))
			var tok queue.LogicalLeaseToken
			if name == "ack" {
				got, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     ptr,
					MaxItems:    1,
					LookaheadMS: 450_000,
					LeaseTTLMS:  60_000,
				})
				if err != nil || len(got.Items) != 1 {
					t.Fatal(len(got.Items), err)
				}
				tok = got.Items[0].Token
			}
			blocking = true
			ended, changed := make(chan error, 1), make(chan error, 1)
			go func() {
				switch name {
				case "ack":
					ended <- pri.part.AckLease(ctx, AckLeaseReq{
						ItemKey: key,
						Token:   tok,
					})
				case "delete":
					ended <- pri.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
						ItemIDHash: key,
						Delete:     true,
					})
				case "cancel":
					ended <- pri.part.CancelItem(ctx, queue.CancelItemReq{
						Pointer:    ptr,
						ItemIDHash: key,
					})
				case "cancel group":
					ended <- pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: group})
				}
			}()
			<-staged
			records := len(envs)
			go func() {
				changed <- pri.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: key,
					HasAtMS:    true,
					NewAtMS:    pri.clk.NowMS(),
				})
			}()
			select {
			case <-staged:
				t.Error("the change was staged before the job ended")
			case err := <-changed:
				t.Errorf("the change returned %v before the job ended", err)
			case <-time.After(50 * time.Millisecond):
			}
			close(release)
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
			if t.Failed() {
				return
			}
			if err := <-changed; !errors.Is(err, queue.ErrNotFound) {
				t.Fatalf("change returned %v, want ErrNotFound", err)
			}
			if len(envs) != records {
				t.Fatal("a refused change is in the WAL")
			}
		})
	}
}
