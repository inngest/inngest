package cluster

import (
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLeaseTrackerLockFreeSemanticsAndZeroValue(t *testing.T) {
	// Zero value must behave identically to NewLeaseTracker().
	var lt LeaseTracker
	require.False(t, lt.Valid(0))
	require.Equal(t, time.Duration(0), lt.Remaining(0))
	exp, ok := lt.Expiry()
	require.False(t, ok)
	require.Equal(t, time.Duration(0), exp)

	// Non-positive TTL is ignored.
	lt.RecordRenewal(10*time.Second, 0)
	lt.RecordRenewal(10*time.Second, -time.Second)
	require.False(t, lt.Valid(0))

	// Zero-value expiry (reqStartMono = -1s, ttl = 1s -> expiry = 0) must still be tracked as active.
	lt.RecordRenewal(-time.Second, time.Second)
	exp, ok = lt.Expiry()
	require.True(t, ok)
	require.Equal(t, time.Duration(0), exp)
	require.True(t, lt.Valid(-time.Millisecond))
	require.False(t, lt.Valid(0))
	require.Equal(t, time.Millisecond, lt.Remaining(-time.Millisecond))

	// Monotonic extension: earlier expiry must not shorten active lease.
	lt.RecordRenewal(10*time.Second, 2*time.Second) // expiry 12s
	lt.RecordRenewal(9*time.Second, 2*time.Second)  // expiry 11s (ignored)
	exp, ok = lt.Expiry()
	require.True(t, ok)
	require.Equal(t, 12*time.Second, exp)
	require.True(t, lt.Valid(11*time.Second))
	require.Equal(t, time.Second, lt.Remaining(11*time.Second))
	require.False(t, lt.Valid(12*time.Second))
	require.Equal(t, time.Duration(0), lt.Remaining(12*time.Second))

	// Overflow saturation does not wrap negative.
	var sat LeaseTracker
	sat.RecordRenewal(time.Duration(math.MaxInt64-10), 100)
	exp, ok = sat.Expiry()
	require.True(t, ok)
	require.Equal(t, time.Duration(math.MaxInt64), exp)

	// Revoke invalidates immediately and allows subsequent lower-deadline renewals.
	lt.Revoke()
	require.False(t, lt.Valid(0))
	_, ok = lt.Expiry()
	require.False(t, ok)
	lt.RecordRenewal(1*time.Second, time.Second)
	exp, ok = lt.Expiry()
	require.True(t, ok)
	require.Equal(t, 2*time.Second, exp)

	// Concurrent readers + renewers + revokers under -race.
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 2000 {
				ts := time.Duration(i) * time.Millisecond
				if id == 0 {
					lt.RecordRenewal(ts, 50*time.Millisecond)
				} else if id == 1 && i%250 == 0 {
					lt.Revoke()
				} else {
					_ = lt.Valid(ts)
					_ = lt.Remaining(ts)
					_, _ = lt.Expiry()
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestLeaseTrackerHotPathZeroAlloc(t *testing.T) {
	lt := NewLeaseTracker()
	lt.RecordRenewal(10*time.Second, time.Hour)
	allocs := testing.AllocsPerRun(1000, func() {
		if !lt.Valid(20 * time.Second) {
			t.Fatal("expected valid lease")
		}
		_ = lt.Remaining(20 * time.Second)
		_, _ = lt.Expiry()
		lt.RecordRenewal(10*time.Second, time.Hour)
	})
	require.Zero(t, allocs)
}

func TestReplByteBudgetFastPathZeroAllocAndNoMissedWakeup(t *testing.T) {
	b := NewReplByteBudget(1<<20, 2)

	// Uncontended acquire/release + ReleaseGen must allocate 0 bytes and never
	// touch waitCh when no waiter is registered.
	allocs := testing.AllocsPerRun(1000, func() {
		gen := b.ReleaseGen()
		_ = gen
		if !b.TryAcquireNormal(1024) {
			t.Fatal("TryAcquireNormal failed")
		}
		b.ReleaseNormal(1024)
		if !b.TryAcquireOversized() {
			t.Fatal("TryAcquireOversized failed")
		}
		b.ReleaseOversized()
	})
	require.Zero(t, allocs)
	require.False(t, b.hasWaiter.Load())

	// Release between ReleaseGen() and WaitChAfter(gen) must return an already-closed
	// channel immediately (no missed wakeup).
	require.True(t, b.TryAcquireNormal(1<<20))
	gen := b.ReleaseGen()
	require.False(t, b.TryAcquireNormal(1))
	b.ReleaseNormal(1 << 20)
	select {
	case <-b.WaitChAfter(gen):
	default:
		t.Fatal("WaitChAfter missed release that occurred after ReleaseGen")
	}

	// Concurrent stress: waiter captures gen, blocks on WaitChAfter(gen), and
	// releaser frees bytes concurrently — must never miss a wakeup.
	for range 200 {
		require.True(t, b.TryAcquireNormal(1<<20))
		seen := b.ReleaseGen()
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.ReleaseNormal(1 << 20)
		}()
		ch := b.WaitChAfter(seen)
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("missed wakeup in concurrent WaitChAfter/ReleaseNormal")
		}
		<-done
	}
}

func TestNodeReplicasSnapshotLockFreeLookup(t *testing.T) {
	n := &Node{
		replicas: make(map[uint32]*mountedShard),
	}
	n.publishReplicasSnapshotLocked()
	require.Nil(t, n.Replica(7))

	rep := &Replica{}
	ms := &mountedShard{shardID: 7, replica: rep}
	n.mu.Lock()
	n.replicas[7] = ms
	n.publishReplicasSnapshotLocked()
	n.mu.Unlock()

	// Readers must succeed without acquiring n.mu even while n.mu is held for write.
	n.mu.Lock()
	got := n.Replica(7)
	n.mu.Unlock()
	require.Same(t, rep, got)

	allocs := testing.AllocsPerRun(1000, func() {
		if n.Replica(7) != rep {
			t.Fatal("unexpected replica")
		}
	})
	require.Zero(t, allocs)

	n.mu.Lock()
	delete(n.replicas, 7)
	n.publishReplicasSnapshotLocked()
	n.mu.Unlock()
	require.Nil(t, n.Replica(7))
}
