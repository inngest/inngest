//go:build lockrank

package lockrank

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// the tests use their own ranks, so a change of ranks.go does not change
// them.
type (
	low  [1]struct{}
	mid  [2]struct{}
	high [3]struct{}
)

// mustPanic runs fn and fails the test unless fn panics with a message that
// contains every string of want.
func mustPanic(t *testing.T, fn func(), want ...string) {
	t.Helper()
	defer func() {
		t.Helper()
		r := recover()
		if r == nil {
			t.Fatal("no panic")
		}
		msg := fmt.Sprint(r)
		for _, w := range want {
			if !strings.Contains(msg, w) {
				t.Fatalf("panic message has no %q:\n%s", w, msg)
			}
		}
	}()
	fn()
}

func TestInOrderDoesNotPanic(t *testing.T) {
	var a Mutex[low]
	var b RWMutex[mid]
	var c Mutex[high]
	a.Lock()
	b.RLock()
	c.Lock()
	c.Unlock()
	b.RUnlock()
	b.Lock()
	b.Unlock()
	a.Unlock()
}

func TestOutOfOrderPanics(t *testing.T) {
	var a Mutex[low]
	var c Mutex[high]
	c.Lock()
	defer c.Unlock()
	mustPanic(t, a.Lock, "lock order", "low", "high", "TestOutOfOrderPanics")
}

func TestSameRankPanics(t *testing.T) {
	var a, b Mutex[mid]
	a.Lock()
	defer a.Unlock()
	mustPanic(t, b.Lock, "lock order", "mid")
}

func TestRLockIsChecked(t *testing.T) {
	var a Mutex[low]
	var b RWMutex[mid]
	var c Mutex[high]

	// RLock after a later rank.
	c.Lock()
	mustPanic(t, b.RLock, "lock order", "mid", "high")
	c.Unlock()

	// a lock of an earlier rank after RLock.
	b.RLock()
	mustPanic(t, a.Lock, "lock order", "low", "mid")
	// a second RLock of the same RWMutex.
	mustPanic(t, b.RLock, "lock order", "mid")
	b.RUnlock()

	a.Lock()
	a.Unlock()
}

func TestUnlockOutOfLockOrder(t *testing.T) {
	var a Mutex[low]
	var b Mutex[mid]
	var c Mutex[high]
	var b2 Mutex[mid]

	a.Lock()
	b.Lock()
	c.Lock()
	b.Unlock()
	// c is still locked, so mid is out of order.
	mustPanic(t, b2.Lock, "lock order", "mid", "high")
	a.Unlock()
	c.Unlock()

	// the goroutine has no lock now, so each rank is free.
	b2.Lock()
	b2.Unlock()
	a.Lock()
	a.Unlock()
}

func TestTryLockIsRecorded(t *testing.T) {
	var a Mutex[low]
	var c Mutex[high]
	c.Lock()
	if !a.TryLock() {
		t.Fatal("TryLock did not get an unlocked Mutex")
	}
	a.Unlock()
	c.Unlock()

	if !c.TryLock() {
		t.Fatal("TryLock did not get an unlocked Mutex")
	}
	mustPanic(t, a.Lock, "lock order", "low", "high")
	c.Unlock()
}

// TestCondWait checks that sync.Cond works on a Mutex.  Wait unlocks and
// locks the Mutex while the goroutine has a lock of an earlier rank.
func TestCondWait(t *testing.T) {
	var outer Mutex[low]
	var mu Mutex[high]
	cond := sync.NewCond(&mu)
	ready := false

	go func() {
		mu.Lock()
		ready = true
		mu.Unlock()
		cond.Broadcast()
	}()

	outer.Lock()
	mu.Lock()
	for !ready {
		cond.Wait()
	}
	mu.Unlock()
	outer.Unlock()

	// the bookkeeping is empty again, so the lowest rank is free.
	outer.Lock()
	outer.Unlock()
}

// TestGoroutinesAreSeparate locks a late rank on one goroutine and an early
// rank on another.  that is not a lock order violation.
func TestGoroutinesAreSeparate(t *testing.T) {
	var a Mutex[low]
	var c Mutex[high]

	c.Lock()
	done := make(chan any)
	go func() {
		defer func() { done <- recover() }()
		a.Lock()
		a.Unlock()
	}()
	if r := <-done; r != nil {
		t.Fatalf("the other goroutine panicked: %v", r)
	}
	c.Unlock()
}

func TestUnlockOnOtherGoroutinePanics(t *testing.T) {
	var a Mutex[low]
	a.Lock()
	done := make(chan any)
	go func() {
		defer func() { done <- recover() }()
		a.Unlock()
	}()
	if r := <-done; r == nil {
		t.Fatal("no panic")
	}
	a.Unlock()
}

func TestTypeThatIsNotARankPanics(t *testing.T) {
	var a Mutex[int]
	mustPanic(t, a.Lock, "not a rank")
}
