package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// gateLog gives LSNs in order and calls gate after it gives one, before
// Stage returns.  the table puts the record in the overlay after Stage
// returns, so a stage that gate stops is in flight with an LSN.  nothing
// commits until the test calls AdvanceCommit.
type gateLog struct {
	mu   sync.Mutex
	next uint64
	gate func(lsn uint64)
}

func (l *gateLog) Stage([]byte) (Staged, error) {
	l.mu.Lock()
	l.next++
	lsn := l.next
	gate := l.gate
	l.mu.Unlock()
	if gate != nil {
		gate(lsn)
	}
	return Staged{LSN: lsn}, nil
}

// control gives the next LSN to a record that is not a queue record.
func (l *gateLog) control() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next++
	return l.next
}

func (l *gateLog) Finish(context.Context, Staged) error { return nil }

func (l *gateLog) WaitCommitted(context.Context, uint64) error { return nil }

func newGateTable(t *testing.T) (*Table, *gateLog) {
	t.Helper()
	gl := &gateLog{}
	tbl, _, _, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Log = gl
	})
	return tbl, gl
}

// stageRawRecord stages one scope priority record and returns its LSN.
func stageRawRecord(t *testing.T, tbl *Table, ver uint64) uint64 {
	t.Helper()
	rec, err := tbl.prepareOverlayRec([]Mutation{{
		Op:              OpSetScopePriority,
		ScopeLevel:      queue.ScopeLevelPointer,
		Pointer:         makePtr(9, 90, ver),
		Priority:        1,
		PriorityVersion: ver,
		Explicit:        true,
	}}, false)
	require.NoError(t, err)
	s, err := tbl.stagePreparedBypassLocked(rec)
	require.NoError(t, err)
	return s.LSN
}

// pausedStage starts a stage that stops in the WAL after it gets its LSN.
// it returns the LSN, a function that lets the stage go on, and a channel
// that closes when the record is in the overlay.
func pausedStage(t *testing.T, tbl *Table, gl *gateLog, ver uint64) (uint64, func(), <-chan struct{}) {
	t.Helper()
	got := make(chan uint64, 1)
	release := make(chan struct{})
	var once sync.Once
	gl.mu.Lock()
	gl.gate = func(lsn uint64) {
		gl.mu.Lock()
		gl.gate = nil
		gl.mu.Unlock()
		got <- lsn
		<-release
	}
	gl.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		stageRawRecord(t, tbl, ver)
	}()
	lsn := <-got
	releaseOnce := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseOnce()
		<-done
	})
	return lsn, releaseOnce, done
}

func overlayLSNs(tbl *Table) []uint64 {
	tbl.omu.Lock()
	defer tbl.omu.Unlock()
	var out []uint64
	for r := tbl.overlayHead; r != nil; r = r.next {
		out = append(out, r.lsn)
	}
	return out
}

// a batch of committed records must stop below a stage in flight.  the
// record after the gap must not apply before the record in the gap.
func TestStageOrder_DrainBatchStopsAtStageInFlight(t *testing.T) {
	tbl, gl := newGateTable(t)
	l1 := stageRawRecord(t, tbl, 1)
	l2, release, done := pausedStage(t, tbl, gl, 2)
	l3 := stageRawRecord(t, tbl, 3)
	require.Equal(t, []uint64{1, 2, 3}, []uint64{l1, l2, l3})
	require.Equal(t, []uint64{1, 3}, overlayLSNs(tbl))

	tbl.AdvanceCommit(l3)
	require.Equal(t, l1, tbl.AppliedLSN(), "apply passed LSN %d while it was in flight", l2)
	require.Equal(t, []uint64{3}, overlayLSNs(tbl))

	release()
	<-done
	require.Equal(t, []uint64{2, 3}, overlayLSNs(tbl))
	require.NoError(t, tbl.Apply(l3))
	require.Equal(t, l3, tbl.AppliedLSN())
	require.Empty(t, overlayLSNs(tbl))
}

// the trailing advance moves appliedLSN over records with no overlay
// record.  it must stop below a stage in flight.
func TestStageOrder_TrailingAdvanceStopsAtStageInFlight(t *testing.T) {
	tbl, gl := newGateTable(t)
	l1 := stageRawRecord(t, tbl, 1)
	l2, release, done := pausedStage(t, tbl, gl, 2)
	l3 := gl.control()
	tbl.AdvanceCommit(l3)
	require.NoError(t, tbl.Apply(l3))
	require.Equal(t, l1, tbl.AppliedLSN(), "trailing advance passed LSN %d while it was in flight", l2)

	release()
	<-done
	require.NoError(t, tbl.Apply(l3))
	require.Equal(t, l3, tbl.AppliedLSN())
	require.Empty(t, overlayLSNs(tbl))
}

// a stage can put its record in the overlay after the drain finds the
// overlay empty and before the trailing advance.  the trailing advance must
// stop below that record.
func TestStageOrder_TrailingAdvanceStopsBelowOverlayHead(t *testing.T) {
	tbl, gl := newGateTable(t)
	l1, release, done := pausedStage(t, tbl, gl, 1)
	l2 := gl.control()
	tbl.AdvanceCommit(l2)
	require.Zero(t, tbl.AppliedLSN())

	var fired atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "queue.apply.before_trail" && fired.CompareAndSwap(false, true) {
			release()
			<-done
		}
	})
	defer sim.SetPointHook(nil)
	require.NoError(t, tbl.Apply(l2))
	require.True(t, fired.Load())
	require.Less(t, tbl.AppliedLSN(), l1, "trailing advance passed LSN %d in the overlay", l1)
	require.Equal(t, []uint64{l1}, overlayLSNs(tbl))

	require.NoError(t, tbl.Apply(l2))
	require.Equal(t, l2, tbl.AppliedLSN())
}

// a stage can put its record in the overlay after a stage with a higher LSN.
// the overlay must keep LSN order and the links in both directions.
func TestStageOrder_LateInsertKeepsLSNOrder(t *testing.T) {
	tbl, gl := newGateTable(t)
	l1, release, done := pausedStage(t, tbl, gl, 1)
	l2 := stageRawRecord(t, tbl, 2)
	l3 := stageRawRecord(t, tbl, 3)
	require.Equal(t, []uint64{l2, l3}, overlayLSNs(tbl))
	release()
	<-done
	require.Equal(t, []uint64{l1, l2, l3}, overlayLSNs(tbl))

	tbl.omu.Lock()
	var prev *overlayRec
	for r := tbl.overlayHead; r != nil; r = r.next {
		if r.prev != prev {
			tbl.omu.Unlock()
			t.Fatalf("record %d has the wrong prev link", r.lsn)
		}
		prev = r
	}
	tail := tbl.overlayTail
	tbl.omu.Unlock()
	require.Same(t, prev, tail)

	tbl.AdvanceCommit(l3)
	require.Equal(t, l3, tbl.AppliedLSN())
	require.Empty(t, overlayLSNs(tbl))
}

// pauseFirstStageBeforeLog stops the first stage that reaches the WAL
// append after the call.  that stage already has the order lock.
func pauseFirstStageBeforeLog(t *testing.T) (paused <-chan struct{}, release func()) {
	t.Helper()
	p := make(chan struct{})
	r := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	sim.SetPointHook(func(point string) {
		if point == "queue.stage.before_log" && armed.CompareAndSwap(true, false) {
			close(p)
			<-r
		}
	})
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() { close(r) })
		sim.SetPointHook(nil)
	})
	return p, func() { once.Do(func() { close(r) }) }
}

// a cancel must not get an LSN between the cancel check of an Enqueue or a
// Move and the stage of that write.  the write would then skip a cancel
// that comes before it in the WAL.
func TestStageOrder_CancelWaitsForEnqueueAndMoveStage(t *testing.T) {
	for _, tc := range []string{"enqueue", "move"} {
		t.Run(tc, func(t *testing.T) {
			tbl, log, clk, _, _ := newTestTable(t)
			ctx := context.Background()
			now := clk.NowMS()
			ptr := makePtr(31, 310, 1)
			dst := makePtr(31, 311, 2)
			gid := makeGroupIDWithTS(now, 1)

			var write func() error
			switch tc {
			case "enqueue":
				write = func() error {
					_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte("cancel-window"),
						GroupID: gid,
						AtMS:    now,
						Payload: []byte("p"),
					})
					return err
				}
			case "move":
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte("cancel-window"),
					GroupID: gid,
					AtMS:    now,
					Payload: []byte("p"),
				})
				require.NoError(t, err)
				cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   1,
					LeaseTTLMS: 60_000,
				})
				require.NoError(t, err)
				require.Len(t, cl.Items, 1)
				item := cl.Items[0]
				write = func() error {
					return tbl.Requeue(ctx, queue.RequeueReq{
						ItemIDHash: item.ItemIDHash,
						LeaseToken: item.LeaseToken,
						NewAtMS:    now,
						NewPointer: &dst,
					})
				}
			}

			paused, release := pauseFirstStageBeforeLog(t)
			writeErr := make(chan error, 1)
			go func() { writeErr <- write() }()
			<-paused
			before := log.LastLSN()

			cancelErr := make(chan error, 1)
			go func() {
				cancelErr <- tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid})
			}()
			time.Sleep(100 * time.Millisecond)
			staged := log.LastLSN()
			release()
			require.Equal(t, before, staged, "cancel staged while the %s was between its cancel check and its stage", tc)

			require.NoError(t, <-cancelErr)
			if err := <-writeErr; err != nil && !errors.Is(err, queue.ErrCanceled) {
				t.Fatalf("%s: %v", tc, err)
			}
			_, err := tbl.GetItem(ctx, queue.HashItemID([]byte("cancel-window")))
			require.ErrorIs(t, err, queue.ErrNotFound, "the item of a canceled group is live")
		})
	}
}

// an ack must not get an LSN between the overlay scan of AddMissing and the
// stage of AddMissing.  the pass would count a job that the ack removes.
func TestStageOrder_AckWaitsForAddMissingStage(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(48, 1, 1, 948)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 18)
	start, startTok := h.startRun(ptr, runID, "window-start")
	a := h.enqueueStep(ptr, runID, "window-a", h.clk.NowMS())
	b := h.enqueueStep(ptr, runID, "window-b", h.clk.NowMS())
	h.ack(start, startTok)
	toks := h.claimAll(ptr, 2)
	h.both(func(tbl *Table) { dropTrackerJob(t, tbl, b) })
	tbl := h.leader

	paused := make(chan struct{})
	release := make(chan struct{})
	var armed, fired atomic.Bool
	hook := func() { armed.Store(true) }
	tbl.addMissingBeforeStageHook.Store(&hook)
	sim.SetPointHook(func(point string) {
		if point == "queue.stage.before_log" && armed.Load() && fired.CompareAndSwap(false, true) {
			close(paused)
			<-release
		}
	})
	var once sync.Once
	releaseOnce := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseOnce()
		sim.SetPointHook(nil)
		tbl.addMissingBeforeStageHook.Store(nil)
	})

	passDone := make(chan ReconcileStats, 1)
	go func() {
		stats, err := tbl.ReconcileRunTracker(context.Background(), ReconcileOptions{
			StripesPerPass: queue.StripeCount,
		})
		if err != nil {
			t.Errorf("ReconcileRunTracker: %v", err)
		}
		passDone <- stats
	}()
	<-paused
	before := h.log.LastLSN()

	ackErr := make(chan error, 1)
	go func() {
		ackErr <- tbl.AckLease(context.Background(), queue.AckLeaseReq{
			ItemIDHash: b,
			LeaseToken: toks[b],
			ClientID:   "w1",
		})
	}()
	time.Sleep(100 * time.Millisecond)
	staged := h.log.LastLSN()
	releaseOnce()
	require.Equal(t, before, staged, "ack staged inside the AddMissing window")

	stats := <-passDone
	require.NoError(t, <-ackErr)
	require.Equal(t, 1, stats.Staged[ReconcileKindAddMissing])
	h.replicate()
	h.assertConverged()
	h.ack(a, toks[a])
	fTok := h.claimFinalize(sc, runID)
	h.ack(queue.FinalizeItemKey(runID), fTok)
	h.assertConverged()
}

// with a shard runtime the stage hook can run after the hook of a higher
// LSN.  apply must not pass the lower LSN.  with a background applier the
// late hook must wake it.  with no background applier Finish must wait for
// the late hook and must not report an unknown outcome.
func TestStageOrder_ShardLateHookBlocksApply(t *testing.T) {
	for _, deferApply := range []bool{true, false} {
		t.Run(fmt.Sprintf("defer_apply_%v", deferApply), func(t *testing.T) {
			testShardLateHookBlocksApply(t, deferApply)
		})
	}
}

func testShardLateHookBlocksApply(t *testing.T, deferApply bool) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(7001)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:    70,
		VShard:     70,
		WAL:        w,
		Clock:      clk,
		Term:       1,
		DeferApply: deferApply,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sh.Close() })
	tbl := sh.Table()
	now := clk.NowMS()

	// the first stage stops before its hook.  with a background applier it
	// stops again after its hook, before Finish, so only the hook can wake
	// the applier.
	paused := make(chan struct{})
	release := make(chan struct{})
	afterPaused := make(chan struct{})
	afterRelease := make(chan struct{})
	var armed, armedAfter atomic.Bool
	armed.Store(true)
	sim.SetPointHook(func(point string) {
		if point == "shard.stage.before_hook" && armed.CompareAndSwap(true, false) {
			close(paused)
			<-release
		}
		if point == "queue.stage.after_log" && armedAfter.CompareAndSwap(true, false) {
			close(afterPaused)
			<-afterRelease
		}
	})
	var once, afterOnce sync.Once
	releaseOnce := func() { once.Do(func() { close(release) }) }
	afterReleaseOnce := func() { afterOnce.Do(func() { close(afterRelease) }) }
	t.Cleanup(func() {
		releaseOnce()
		afterReleaseOnce()
		sim.SetPointHook(nil)
	})

	enqueue := func(id string) error {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: makePtr(41, 410, 1),
			ItemID:  []byte(id),
			GroupID: makeGroupIDWithTS(now, 1),
			AtMS:    now,
			Payload: []byte("p"),
		})
		return err
	}
	firstErr := make(chan error, 1)
	go func() { firstErr <- enqueue("late-hook") }()
	<-paused
	secondErr := make(chan error, 1)
	go func() { secondErr <- enqueue("early-hook") }()

	waitUntil(t, 10*time.Second, nil, func() bool {
		return len(overlayLSNs(tbl)) == 1
	}, "second record in the overlay")
	second := overlayLSNs(tbl)[0]
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-secondErr:
		releaseOnce()
		t.Fatalf("second enqueue returned (%v) while a lower LSN was in flight", err)
	default:
	}
	applied := tbl.AppliedLSN()
	armedAfter.Store(deferApply)
	releaseOnce()
	require.Less(t, applied, second, "apply passed LSN %d below a stage in flight", second-1)

	if deferApply {
		<-afterPaused
		select {
		case err := <-secondErr:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			afterReleaseOnce()
			t.Fatal("the late hook did not wake the applier")
		}
		afterReleaseOnce()
		secondErr <- nil
	}
	for _, ch := range []chan error{firstErr, secondErr} {
		select {
		case err := <-ch:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("enqueue did not finish after the late hook: applied=%d committed=%d overlay=%v floor=%d last=%d rtStaged=%d", tbl.AppliedLSN(), tbl.committed.Load(), overlayLSNs(tbl), tbl.stageFloorMin.Load(), tbl.lastLSN.Load(), sh.rt.StagedLSN())
		}
	}
	require.GreaterOrEqual(t, tbl.AppliedLSN(), second)
	for _, id := range []string{"late-hook", "early-hook"} {
		_, err := tbl.GetItem(ctx, queue.HashItemID([]byte(id)))
		require.NoError(t, err, id)
	}
}

// a stage that waits before the log gives its LSN must not stop apply of the
// LSNs that later stages get first.  that stage gets an LSN above them, so
// the later Enqueue must apply and return while the first stage waits.
func TestStageOrder_WaitBeforeLSNDoesNotBlockApply(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withWAL    bool
		deferApply bool
		localLog   bool
	}{
		{name: "shard_wal_defer_apply", withWAL: true, deferApply: true},
		{name: "shard_wal_sync_apply", withWAL: true},
		{name: "shard_no_wal", deferApply: true},
		{name: "local_log", localLog: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
			var tbl *Table
			if tc.localLog {
				tbl, _, _, _, _ = newTestTable(t, func(o *TableOptions) {
					o.Clock = clk
				})
			} else {
				opts := ShardOptions{
					ShardID:    72,
					VShard:     72,
					Clock:      clk,
					Term:       1,
					DeferApply: tc.deferApply,
				}
				if tc.withWAL {
					w, err := wal.Open(sim.NewSimFS(sim.NewRand(7003)), wal.WithClock(clk), wal.WithPerShardLSN(true))
					require.NoError(t, err)
					t.Cleanup(func() { _ = w.Close() })
					opts.WAL = w
				}
				sh, err := OpenShard(ctx, opts)
				require.NoError(t, err)
				t.Cleanup(func() { _ = sh.Close() })
				tbl = sh.Table()
			}
			now := clk.NowMS()
			enqueue := func(id string) (uint64, error) {
				resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: makePtr(43, 430, 1),
					ItemID:  []byte(id),
					GroupID: makeGroupIDWithTS(now, 1),
					AtMS:    now,
					Payload: []byte("p"),
				})
				return resp.LSN, err
			}
			_, err := enqueue("warm")
			require.NoError(t, err)

			paused, release := pauseFirstStageBeforeLog(t)
			firstErr := make(chan error, 1)
			go func() {
				_, err := enqueue("waits-before-lsn")
				firstErr <- err
			}()
			<-paused

			type result struct {
				lsn uint64
				err error
			}
			second := make(chan result, 1)
			go func() {
				lsn, err := enqueue("gets-lsn-first")
				second <- result{lsn: lsn, err: err}
			}()
			select {
			case res := <-second:
				require.NoError(t, res.err)
				require.GreaterOrEqual(t, tbl.AppliedLSN(), res.lsn)
			case <-time.After(5 * time.Second):
				release()
				t.Fatalf("an Enqueue did not return while a stage waited before its LSN: applied=%d committed=%d overlay=%v floor=%d", tbl.AppliedLSN(), tbl.committed.Load(), overlayLSNs(tbl), tbl.stageFloorMin.Load())
			}
			release()
			require.NoError(t, <-firstErr)
			for _, id := range []string{"waits-before-lsn", "gets-lsn-first"} {
				_, err := tbl.GetItem(ctx, queue.HashItemID([]byte(id)))
				require.NoError(t, err, id)
			}
		})
	}
}
