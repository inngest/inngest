//go:build lockrank

package lockrank

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
)

// Enabled is true in a build with the tag lockrank.  a test that counts
// allocations skips itself when it is true.
const Enabled = true

// Mutex is a sync.Mutex of rank R.  R is one of the types in ranks.go.
// Lock panics when the goroutine has a lock of rank R or of a later rank.
type Mutex[R any] struct {
	mu sync.Mutex
}

func (m *Mutex[R]) Lock() {
	acquire[R](m, true)
	m.mu.Lock()
}

func (m *Mutex[R]) Unlock() {
	release(m)
	m.mu.Unlock()
}

// TryLock does not check the order, because it never waits.  the checks of
// later locks include a lock that it got.
func (m *Mutex[R]) TryLock() bool {
	if !m.mu.TryLock() {
		return false
	}
	acquire[R](m, false)
	return true
}

// RWMutex is a sync.RWMutex of rank R.  R is one of the types in ranks.go.
// Lock and RLock panic when the goroutine has a lock of rank R or of a
// later rank.
type RWMutex[R any] struct {
	mu sync.RWMutex
}

func (m *RWMutex[R]) Lock() {
	acquire[R](m, true)
	m.mu.Lock()
}

func (m *RWMutex[R]) Unlock() {
	release(m)
	m.mu.Unlock()
}

func (m *RWMutex[R]) RLock() {
	acquire[R](m, true)
	m.mu.RLock()
}

func (m *RWMutex[R]) RUnlock() {
	release(m)
	m.mu.RUnlock()
}

// lockedAt is one lock that a goroutine has, and the call stack of its Lock.
type lockedAt struct {
	lock any
	rank int
	name string
	pcs  [8]uintptr
}

var (
	lockedMu sync.Mutex
	// locked maps a goroutine id to the locks that the goroutine has now.
	locked = map[uint64][]lockedAt{}
)

// acquire adds lock to the locks of the calling goroutine.  with check set
// it first panics when the goroutine has a lock of the same or a later rank.
func acquire[R any](lock any, check bool) {
	rt := reflect.TypeFor[R]()
	if rt.Kind() != reflect.Array || rt.Len() == 0 {
		panic("lockrank: " + rt.String() + " is not a rank of ranks.go")
	}
	e := lockedAt{
		lock: lock,
		rank: rt.Len(),
		name: rt.Name(),
	}
	// skip Callers, acquire and the Lock method.
	runtime.Callers(3, e.pcs[:])
	g := goroutineID()

	lockedMu.Lock()
	var top *lockedAt
	if check {
		for i, h := range locked[g] {
			if h.rank >= e.rank && (top == nil || h.rank > top.rank) {
				top = &locked[g][i]
			}
		}
	}
	if top != nil {
		h := *top
		lockedMu.Unlock()
		panic(fmt.Sprintf("lockrank: lock order violation: goroutine %d locks %s (rank %d) while it has %s (rank %d), which it locked at%s",
			g, e.name, e.rank, h.name, h.rank, frames(h.pcs[:])))
	}
	locked[g] = append(locked[g], e)
	lockedMu.Unlock()
}

// release removes lock from the locks of the calling goroutine.  the locks
// are not always unlocked in the reverse of the order they were locked in.
func release(lock any) {
	g := goroutineID()
	lockedMu.Lock()
	hs := locked[g]
	for i := len(hs) - 1; i >= 0; i-- {
		if hs[i].lock != lock {
			continue
		}
		hs = append(hs[:i], hs[i+1:]...)
		if len(hs) == 0 {
			delete(locked, g)
		} else {
			locked[g] = hs
		}
		lockedMu.Unlock()
		return
	}
	lockedMu.Unlock()
	panic(fmt.Sprintf("lockrank: goroutine %d unlocks a lock that it did not lock", g))
}

// goroutineID reads the id from the first line of the stack dump, which is
// "goroutine 123 [running]:".  runtime.Stack formats every frame of the
// stack, so each call costs some microseconds.
func goroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	var id uint64
	for _, c := range buf[len("goroutine "):n] {
		if c < '0' || c > '9' {
			break
		}
		id = id*10 + uint64(c-'0')
	}
	return id
}

// frames formats a call stack for the panic message.  unused entries of pcs
// are zero.
func frames(pcs []uintptr) string {
	n := 0
	for n < len(pcs) && pcs[n] != 0 {
		n++
	}
	var b strings.Builder
	fs := runtime.CallersFrames(pcs[:n])
	for more := n > 0; more; {
		var f runtime.Frame
		f, more = fs.Next()
		fmt.Fprintf(&b, "\n\t%s\n\t\t%s:%d", f.Function, f.File, f.Line)
	}
	return b.String()
}
