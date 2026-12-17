package shard

import (
	"bytes"
	"context"
	"errors"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// finishPauseWait limits the wait for a goroutine that must already be able
// to continue.
const finishPauseWait = 10 * time.Second

// stepHookEngine runs onStep inside each apply step.  runApplyLoop calls
// Staging after it counts the step in applyInFlight and before it checks for a
// pause, so onStep can start a pause that stops exactly this step.
type stepHookEngine struct {
	*mapEngine
	onStep atomic.Pointer[func()]
}

func (e *stepHookEngine) Staging() Staging {
	if fn := e.onStep.Load(); fn != nil {
		(*fn)()
	}
	return e.mapEngine.Staging()
}

type finishPauseEnv struct {
	*testRuntimeEnv
	hook *stepHookEngine
	st   Staged
	// steps is the number of apply steps that began before the record was
	// applied.
	steps atomic.Int64
}

// newFinishPauseEnv stages one write on a shard with no apply worker.  onStep
// runs in each apply step of that write.
func newFinishPauseEnv(t *testing.T, onStep func(e *finishPauseEnv, step int64)) *finishPauseEnv {
	t.Helper()
	e := &finishPauseEnv{
		hook: &stepHookEngine{},
	}
	e.testRuntimeEnv = newTestRuntimeEnv(t, 1, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = false
		e.hook.mapEngine = c.Engine.(*mapEngine)
		c.Engine = e.hook
	})
	st, err := e.eng.StageOnly(e.rt, mapOp{
		Key: "k",
		Val: "v",
	})
	require.NoError(t, err)
	e.st = st
	fn := func() {
		if e.rt.inFlightApplies() == 0 || e.rt.AppliedLSN() >= st.ID.LSN {
			return
		}
		onStep(e, e.steps.Add(1))
	}
	e.hook.onStep.Store(&fn)
	return e
}

func (r *Runtime) inFlightApplies() int {
	r.applyStateMu.Lock()
	defer r.applyStateMu.Unlock()
	return r.applyInFlight
}

// pauseThisStep starts a pause that stops the current apply step.  it returns
// after the pause is counted.  paused is closed when the pause owns the shard,
// which is after the step ended.
func (e *finishPauseEnv) pauseThisStep() (paused chan struct{}) {
	paused = make(chan struct{})
	go func() {
		e.rt.PauseAndDrainApply()
		close(paused)
	}()
	for {
		e.rt.applyStateMu.Lock()
		n := e.rt.applyPauseCount
		e.rt.applyStateMu.Unlock()
		if n > 0 {
			return paused
		}
		time.Sleep(10 * time.Microsecond)
	}
}

// blockStepEnd stops Finish between the end of an apply step and its check for
// a pause.  a step that leaves a committed record wakes the apply waiters, and
// that needs applyWaitMu.  call the returned function to let Finish continue.
func (e *finishPauseEnv) blockStepEnd() (release func()) {
	locked, done := make(chan struct{}), make(chan struct{})
	go func() {
		e.rt.registerApplyWaiter(math.MaxUint64)
		e.rt.applyWaitMu.Lock()
		close(locked)
		<-done
		e.rt.applyWaitMu.Unlock()
	}()
	<-locked
	return func() { close(done) }
}

// TestFinishRetriesAfterPauseEnded stops each of the first steps with a pause
// that ends before Finish checks for it.  only applyPauseSeq still shows the
// pause.  Finish must take one more step per pause and no others.
func TestFinishRetriesAfterPauseEnded(t *testing.T) {
	const pauses = 5
	var endedBeforeCheck atomic.Int64
	e := newFinishPauseEnv(t, func(e *finishPauseEnv, step int64) {
		if step > pauses {
			return
		}
		release := e.blockStepEnd()
		paused := e.pauseThisStep()
		go func() {
			defer release()
			<-paused
			e.rt.ResumeApply()
			if e.rt.applyPaused.Load() == 0 {
				endedBeforeCheck.Add(1)
			}
		}()
	})
	require.NoError(t, e.rt.Finish(context.Background(), e.st))
	require.GreaterOrEqual(t, e.rt.AppliedLSN(), e.st.ID.LSN)
	require.Equal(t, int64(pauses), endedBeforeCheck.Load())
	require.Equal(t, int64(pauses+1), e.steps.Load())
}

// TestFinishRetriesBeforePauseIsCounted stops a step after PauseAndDrainApply
// changed applyPaused and before it locked applyStateMu.  applyPauseSeq does
// not show that pause.
func TestFinishRetriesBeforePauseIsCounted(t *testing.T) {
	const stopped = 3
	e := newFinishPauseEnv(t, func(e *finishPauseEnv, step int64) {
		switch step {
		case 1:
			e.rt.applyPaused.Add(1)
		case stopped + 1:
			e.rt.applyPaused.Add(-1)
		}
	})
	require.NoError(t, e.rt.Finish(context.Background(), e.st))
	require.Equal(t, int64(stopped+1), e.steps.Load())
}

// finishExit changes the shard or the caller while a pause stops Finish.
type finishExit struct {
	name  string
	event func(t *testing.T, e *finishPauseEnv, cancel context.CancelFunc)
	want  error // nil when the write must succeed
}

var errFinishPauseDisk = errors.New("disk failed")

func finishExits() []finishExit {
	return []finishExit{
		{
			name: "ctx canceled",
			event: func(_ *testing.T, _ *finishPauseEnv, cancel context.CancelFunc) {
				cancel()
			},
			want: context.Canceled,
		},
		{
			// Close waits for the apply step, so it cannot run in the step.
			name: "closed",
			event: func(t *testing.T, e *finishPauseEnv, _ context.CancelFunc) {
				done := make(chan error, 1)
				go func() { done <- e.rt.Close() }()
				t.Cleanup(func() { require.NoError(t, <-done) })
				for !e.rt.closing.Load() {
					time.Sleep(10 * time.Microsecond)
				}
			},
			want: ErrClosed,
		},
		{
			name: "unhealthy",
			event: func(_ *testing.T, e *finishPauseEnv, _ context.CancelFunc) {
				e.rt.latchHealthErr(errFinishPauseDisk)
			},
			want: errFinishPauseDisk,
		},
		{
			name: "needs catchup",
			event: func(_ *testing.T, e *finishPauseEnv, _ context.CancelFunc) {
				e.rt.unfenceMu.Lock()
				e.rt.latchNeedsCatchupAndFenceLocked()
				e.rt.unfenceMu.Unlock()
			},
			want: ErrNeedsCatchup,
		},
		{
			name: "installing",
			event: func(_ *testing.T, e *finishPauseEnv, _ context.CancelFunc) {
				e.rt.installing.Store(true)
			},
			want: ErrNeedsCatchup,
		},
		{
			name: "reset",
			event: func(_ *testing.T, e *finishPauseEnv, _ context.CancelFunc) {
				e.rt.resetGen.Add(1)
			},
			want: ErrFenced,
		},
		{
			// the record is committed, so a fence does not stop its apply.
			name: "fenced",
			event: func(t *testing.T, e *finishPauseEnv, _ context.CancelFunc) {
				_, _, _, err := e.rt.Fence()
				require.NoError(t, err)
			},
		},
	}
}

func waitFinish(t *testing.T, finished <-chan error) error {
	t.Helper()
	select {
	case err := <-finished:
		return err
	case <-time.After(finishPauseWait):
		t.Fatal("Finish did not return after the pause ended")
		return nil
	}
}

// TestFinishRetryReportsExit changes the shard during an apply step that a
// pause stops.  Finish must check the shard again before the next step and
// return the exact error.
func TestFinishRetryReportsExit(t *testing.T) {
	for _, tc := range finishExits() {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			paused := make(chan chan struct{}, 1)
			e := newFinishPauseEnv(t, func(e *finishPauseEnv, step int64) {
				if step == 1 {
					p := e.pauseThisStep()
					tc.event(t, e, cancel)
					paused <- p
				}
			})
			finished := make(chan error, 1)
			go func() { finished <- e.rt.Finish(ctx, e.st) }()
			<-<-paused
			require.Less(t, e.rt.AppliedLSN(), e.st.ID.LSN)
			e.rt.ResumeApply()
			err := waitFinish(t, finished)
			if tc.want == nil {
				require.NoError(t, err)
				require.Equal(t, int64(2), e.steps.Load())
				return
			}
			require.ErrorIs(t, err, tc.want)
			require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
			require.Equal(t, int64(1), e.steps.Load(), "Finish applied after the exit condition")
		})
	}
}

// finishWaitsForPause reports whether a Finish is blocked in waitVisible until
// a pause ends.
func finishWaitsForPause() bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range bytes.Split(buf, []byte("\n\n")) {
		if bytes.Contains(g, []byte("sync.(*Cond).Wait")) && bytes.Contains(g, []byte("waitVisible")) {
			return true
		}
	}
	return false
}

// TestFinishExitDuringPauseWait changes the shard while Finish waits for a
// pause to end.  Finish must return, must report success only for an applied
// record, and must not apply on a shard that is closed, reset or unhealthy.
func TestFinishExitDuringPauseWait(t *testing.T) {
	for _, tc := range finishExits() {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			paused := make(chan chan struct{}, 1)
			e := newFinishPauseEnv(t, func(e *finishPauseEnv, step int64) {
				if step == 1 {
					paused <- e.pauseThisStep()
				}
			})
			finished := make(chan error, 1)
			go func() { finished <- e.rt.Finish(ctx, e.st) }()
			<-<-paused
			for deadline := time.Now().Add(finishPauseWait); !finishWaitsForPause(); time.Sleep(time.Millisecond) {
				if len(finished) > 0 || time.Now().After(deadline) {
					e.rt.ResumeApply()
					t.Fatal("Finish did not wait for the pause to end")
				}
			}
			tc.event(t, e, cancel)
			e.rt.ResumeApply()
			err := waitFinish(t, finished)
			switch {
			case tc.want == nil || errors.Is(tc.want, context.Canceled):
				// the write is committed, so success after a cancel is correct.
				require.NoError(t, err)
				require.GreaterOrEqual(t, e.rt.AppliedLSN(), e.st.ID.LSN)
			default:
				require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
				require.Less(t, e.rt.AppliedLSN(), e.st.ID.LSN)
			}
		})
	}
}

// TestFinishEndlessPausesStopAtCancel pauses every step, so Finish never
// applies.  a canceled ctx must end the retries at the next check.
func TestFinishEndlessPausesStopAtCancel(t *testing.T) {
	const cancelAt = 20
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var pauses sync.WaitGroup
	e := newFinishPauseEnv(t, func(e *finishPauseEnv, step int64) {
		if step == cancelAt {
			cancel()
		}
		paused := e.pauseThisStep()
		pauses.Go(func() {
			<-paused
			e.rt.ResumeApply()
		})
	})
	err := e.rt.Finish(ctx, e.st)
	pauses.Wait()
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int64(cancelAt), e.steps.Load())
}

// TestResumeApplyEndsPauseUnderLock checks that a goroutine with applyStateMu
// never sees applyPaused set after the last pause is no longer counted.  an
// apply step that starts in that state stops, and Finish cannot see why.
func TestResumeApplyEndsPauseUnderLock(t *testing.T) {
	const (
		observers = 3
		// an observer proves something only if it locks after ResumeApply
		// unlocks and before ResumeApply returns.  a busy machine needs more
		// rounds to reach wantReached.
		wantReached = 100
		minRounds   = 5000
	)
	env := newTestRuntimeEnv(t, 1, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
	})
	rt := env.rt
	var beforeReturn, late atomic.Int64
	rounds := 0
	for deadline := time.Now().Add(finishPauseWait); rounds < minRounds || beforeReturn.Load() < wantReached; rounds++ {
		if late.Load() > 0 || time.Now().After(deadline) {
			break
		}
		rt.PauseAndDrainApply()
		var (
			returned atomic.Bool
			ready    sync.WaitGroup
			done     sync.WaitGroup
		)
		ready.Add(observers)
		for range observers {
			done.Go(func() {
				ready.Done()
				for {
					rt.applyStateMu.Lock()
					n, paused := rt.applyPauseCount, rt.applyPaused.Load()
					inResume := !returned.Load()
					rt.applyStateMu.Unlock()
					if n > 0 {
						continue
					}
					if inResume {
						beforeReturn.Add(1)
					}
					if paused != 0 {
						late.Add(1)
					}
					return
				}
			})
		}
		ready.Wait()
		rt.ResumeApply()
		returned.Store(true)
		done.Wait()
	}
	require.Zero(t, late.Load(), "applyPaused was still set after the pause ended")
	require.GreaterOrEqual(t, beforeReturn.Load(), int64(wantReached), "too few observers locked before ResumeApply returned")
	t.Logf("%d of %d observers locked before ResumeApply returned", beforeReturn.Load(), rounds*observers)
}
