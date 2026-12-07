package storemetrics

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWarnLimiterFirstFailureThrottlingAndRecovery(t *testing.T) {
	wl := NewWarnLimiter(5 * time.Second)

	// Fresh snapshot has zero values.
	consec, lastErr, lastErrAt := wl.Snapshot()
	require.Zero(t, consec)
	require.Empty(t, lastErr)
	require.Zero(t, lastErrAt)

	// Succeed while healthy is a no-op.
	recovered, prevConsec, sup := wl.Succeed()
	require.False(t, recovered)
	require.Zero(t, prevConsec)
	require.Zero(t, sup)

	wall0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	err1 := errors.New("disk full")
	err2 := errors.New("io timeout")

	// First failure logs immediately even when nowMono == 0.
	shouldLog, consec, sup := wl.Fail(0, wall0, err1)
	require.True(t, shouldLog)
	require.Equal(t, int64(1), consec)
	require.Equal(t, int64(0), sup)

	snapConsec, snapErr, snapAt := wl.Snapshot()
	require.Equal(t, int64(1), snapConsec)
	require.Equal(t, "disk full", snapErr)
	require.Equal(t, wall0.UnixMilli(), snapAt)

	// Subsequent failures within the interval are suppressed and counted.
	shouldLog, consec, sup = wl.Fail(1*time.Second, wall0.Add(1*time.Second), err2)
	require.False(t, shouldLog)
	require.Equal(t, int64(2), consec)
	require.Equal(t, int64(1), sup)

	shouldLog, consec, sup = wl.Fail(4*time.Second+999*time.Millisecond, wall0.Add(4*time.Second), err2)
	require.False(t, shouldLog)
	require.Equal(t, int64(3), consec)
	require.Equal(t, int64(2), sup)

	// Snapshot reflects the latest error even while suppressed.
	snapConsec, snapErr, snapAt = wl.Snapshot()
	require.Equal(t, int64(3), snapConsec)
	require.Equal(t, "io timeout", snapErr)
	require.Equal(t, wall0.Add(4*time.Second).UnixMilli(), snapAt)

	// At exact interval boundary, failure logs again and reports suppressed count.
	shouldLog, consec, sup = wl.Fail(5*time.Second, wall0.Add(5*time.Second), err1)
	require.True(t, shouldLog)
	require.Equal(t, int64(4), consec)
	require.Equal(t, int64(2), sup)

	// Another suppressed failure before recovery.
	shouldLog, consec, sup = wl.Fail(6*time.Second, wall0.Add(6*time.Second), err2)
	require.False(t, shouldLog)
	require.Equal(t, int64(5), consec)
	require.Equal(t, int64(1), sup)

	// Recovery reports total consecutive failures and trailing suppressed count.
	recovered, prevConsec, sup = wl.Succeed()
	require.True(t, recovered)
	require.Equal(t, int64(5), prevConsec)
	require.Equal(t, int64(1), sup)

	// Second Succeed immediately after recovery is a no-op.
	recovered, prevConsec, sup = wl.Succeed()
	require.False(t, recovered)
	require.Zero(t, prevConsec)
	require.Zero(t, sup)

	// Snapshot after recovery resets consecutive to 0 while retaining lastErr history.
	snapConsec, snapErr, snapAt = wl.Snapshot()
	require.Zero(t, snapConsec)
	require.Equal(t, "io timeout", snapErr)
	require.Equal(t, wall0.Add(6*time.Second).UnixMilli(), snapAt)

	// A new failure after recovery logs immediately even if within 5s of previous log.
	shouldLog, consec, sup = wl.Fail(7*time.Second, wall0.Add(7*time.Second), err1)
	require.True(t, shouldLog)
	require.Equal(t, int64(1), consec)
	require.Equal(t, int64(0), sup)
}

func TestWarnLimiterDefaultsAndNilError(t *testing.T) {
	// Non-positive interval defaults to 5s.
	wl := NewWarnLimiter(0)
	wall := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	shouldLog, consec, sup := wl.Fail(10*time.Second, wall, nil)
	require.True(t, shouldLog)
	require.Equal(t, int64(1), consec)
	require.Zero(t, sup)

	snapConsec, snapErr, snapAt := wl.Snapshot()
	require.Equal(t, int64(1), snapConsec)
	require.Empty(t, snapErr)
	require.Equal(t, wall.UnixMilli(), snapAt)

	// Within 5s default interval is suppressed; at +5s logs again.
	shouldLog, _, _ = wl.Fail(14*time.Second, wall, errors.New("still bad"))
	require.False(t, shouldLog)
	shouldLog, consec, sup = wl.Fail(15*time.Second, wall, errors.New("still bad"))
	require.True(t, shouldLog)
	require.Equal(t, int64(3), consec)
	require.Equal(t, int64(1), sup)

	// Zero-value WarnLimiter also uses the 5s default safely.
	var zeroWL WarnLimiter
	shouldLog, _, _ = zeroWL.Fail(0, wall, errors.New("boom"))
	require.True(t, shouldLog)
	shouldLog, _, _ = zeroWL.Fail(4*time.Second, wall, errors.New("boom"))
	require.False(t, shouldLog)
	shouldLog, _, _ = zeroWL.Fail(5*time.Second, wall, errors.New("boom"))
	require.True(t, shouldLog)
}

func TestWarnLimiterZeroAlloc(t *testing.T) {
	wl := NewWarnLimiter(5 * time.Second)
	err := errors.New("transient failure")
	wall := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// Healthy Succeed path must allocate nothing.
	succeedAllocs := testing.AllocsPerRun(1000, func() {
		_, _, _ = wl.Succeed()
	})
	require.Zero(t, succeedAllocs)

	// Prime first failure, then verify suppressed Fail allocates nothing.
	wl.Fail(0, wall, err)
	suppressedAllocs := testing.AllocsPerRun(1000, func() {
		_, _, _ = wl.Fail(1*time.Second, wall, err)
	})
	require.Zero(t, suppressedAllocs)
}

func TestWarnLimiterConcurrentRace(t *testing.T) {
	wl := NewWarnLimiter(10 * time.Millisecond)
	err := errors.New("concurrent error")
	baseWall := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	var failLogs atomic.Int64
	var recoveries atomic.Int64

	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 500 {
				mono := time.Duration(i) * time.Millisecond
				wall := baseWall.Add(mono)
				switch (id + i) % 5 {
				case 0:
					if rec, _, _ := wl.Succeed(); rec {
						recoveries.Add(1)
					}
				case 1:
					_, _, _ = wl.Snapshot()
				default:
					if shouldLog, _, _ := wl.Fail(mono, wall, err); shouldLog {
						failLogs.Add(1)
					}
				}
			}
		}(g)
	}
	wg.Wait()

	require.Greater(t, failLogs.Load(), int64(0))
	require.Greater(t, recoveries.Load(), int64(0))
}
