package queuev2

import (
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// a restart with less arena memory than the checkpoint needs writes hot jobs to
// the cold store buffer.  the queue must still be announced at the due time of
// its first job, or due jobs wait for a later one.
func TestRestoreWithSmallArenaKeepsDueTime(t *testing.T) {
	cancel := func(r *replayTest, it *oracleItem) {
		r.ok(r.pri.part.CancelItem(r.ctx, queue.CancelItemReq{
			Pointer:    it.ptr,
			ItemIDHash: it.key(),
			GroupID:    it.req.GroupID,
		}))
		r.remove(it)
	}
	for _, tc := range []struct {
		name   string
		before func(r *replayTest, jobs []*oracleItem)
		after  func(r *replayTest, jobs []*oracleItem)
	}{
		{
			name: "no newer job",
		},
		{
			name: "newer job",
			after: func(r *replayTest, _ []*oracleItem) {
				r.enqueue("late", 9, 400_000)
			},
		},
		{
			name: "newer job that is canceled",
			after: func(r *replayTest, _ []*oracleItem) {
				cancel(r, r.enqueue("late", 9, 400_000))
			},
		},
		{
			name: "newer job with an earlier due time",
			after: func(r *replayTest, _ []*oracleItem) {
				it := r.enqueue("early", 9, 700_000)
				r.mutate(it, queue.MutateItemByIDReq{
					HasAtMS: true,
					NewAtMS: r.clk.NowMS() + 500,
				})
			},
		},
		{
			name: "same job enqueued again",
			after: func(r *replayTest, jobs []*oracleItem) {
				r.cancelScope(0, math.MaxInt64)
				for _, it := range jobs {
					r.remove(it)
				}
				r.clk.Advance(time.Millisecond)
				r.enqueue("c", 13, jobs[2].at-r.clk.NowMS())
				r.enqueue("late", 9, 400_000)
			},
		},
		{
			name: "first job is canceled before the checkpoint",
			before: func(r *replayTest, jobs []*oracleItem) {
				cancel(r, jobs[0])
			},
			after: func(r *replayTest, _ []*oracleItem) {
				r.enqueue("late", 9, 400_000)
			},
		},
		{
			name: "first job is canceled after the checkpoint",
			after: func(r *replayTest, jobs []*oracleItem) {
				r.enqueue("late", 9, 400_000)
				cancel(r, jobs[0])
			},
		},
		{
			name: "first job is leased",
			before: func(r *replayTest, jobs []*oracleItem) {
				r.claim(jobs[0])
			},
			after: func(r *replayTest, _ []*oracleItem) {
				r.enqueue("late", 9, 400_000)
			},
		},
		{
			name: "all jobs are canceled after the checkpoint",
			after: func(r *replayTest, jobs []*oracleItem) {
				r.cancelScope(0, math.MaxInt64)
				for _, it := range jobs {
					r.remove(it)
				}
				r.enqueue("late", 9, 400_000)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReplayTest(t)
			var jobs []*oracleItem
			for i := range 4 {
				jobs = append(jobs, r.enqueue(string(rune('a'+i)), uint64(i+1), int64(1000+i*10)))
			}
			if tc.before != nil {
				tc.before(r, jobs)
			}
			r.checkpoint()
			if tc.after != nil {
				tc.after(r, jobs)
			}
			r.pri.arenaMax = 1
			r.crashAfterFlush()
			r.ok(r.compare())
			check := func(when string) {
				t.Helper()
				want, n := int64(0), int64(0)
				for _, it := range r.model {
					if it.leased {
						continue
					}
					if n++; want == 0 || it.at < want {
						want = it.at
					}
				}
				evs := r.pri.part.ReadyPointers()
				if len(evs) != 1 {
					t.Fatalf("%s: %d queues are ready, want 1", when, len(evs))
				}
				if evs[0].MinAtMS > want {
					t.Errorf("%s: the queue is announced %d ms late", when, evs[0].MinAtMS-want)
				}
				// a bulk cancel leaves the count too high until the next checkpoint.
				if evs[0].Count < n || when != "after replay" && evs[0].Count > n {
					t.Errorf("%s: the queue has %d jobs, want %d", when, evs[0].Count, n)
				}
			}
			check("after replay")
			r.checkpoint()
			check("after a checkpoint")
			r.ok(r.compare())
			r.ok(r.drain())
		})
	}
}
