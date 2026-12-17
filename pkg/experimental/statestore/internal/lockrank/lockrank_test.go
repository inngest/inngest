package lockrank

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// TestLockUnlock runs in both builds.  it locks in rank order, so it passes
// with the tag too.
func TestLockUnlock(t *testing.T) {
	var mu Mutex[RuntimeApply]
	var rw RWMutex[RuntimeStage]
	var _ sync.Locker = &mu

	mu.Lock()
	if mu.TryLock() {
		t.Fatal("TryLock got a locked Mutex")
	}
	rw.RLock()
	rw.RUnlock() //nolint:staticcheck // intentional lock-order check
	rw.Lock()
	rw.Unlock() //nolint:staticcheck // intentional lock-order check
	mu.Unlock()

	if !mu.TryLock() {
		t.Fatal("TryLock did not get an unlocked Mutex")
	}
	mu.Unlock()
}

// TestRanksAreInOrder reads ranks.go and checks that the array lengths are
// 1, 2, 3 and so on in declaration order.  without it, a rank added in the
// wrong place gives a file order that is not the order the checker uses.
func TestRanksAreInOrder(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "ranks.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := 1
	ast.Inspect(f, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		arr, ok := ts.Type.(*ast.ArrayType)
		if !ok {
			t.Errorf("%s is not an array type", ts.Name.Name)
			return false
		}
		lit, ok := arr.Len.(*ast.BasicLit)
		if !ok {
			t.Errorf("%s has no literal length", ts.Name.Name)
			return false
		}
		if got, _ := strconv.Atoi(lit.Value); got != want {
			t.Errorf("%s has length %s, want %d", ts.Name.Name, lit.Value, want)
		}
		want++
		return false
	})
	if want == 1 {
		t.Fatal("ranks.go declares no rank")
	}
}

func TestContextMutexCancelWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu ContextMutex[RuntimeReclaim]
		mu.Lock()
		ctx, cancel := context.WithCancelCause(t.Context())
		done := make(chan error, 1)
		go func() { done <- mu.LockContext(ctx) }()
		synctest.Wait()
		cancel(context.DeadlineExceeded)
		if err := <-done; err != context.DeadlineExceeded {
			t.Fatalf("lock returned %v", err)
		}
		mu.Unlock()
		if err := mu.LockContext(ctx); err != context.DeadlineExceeded {
			t.Fatalf("lock with expired deadline returned %v", err)
		}
		if err := mu.LockContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		mu.Unlock()
	})
}

func TestContextMutexPreCanceledDoesNotDisturbTryLock(t *testing.T) {
	var early ContextMutex[RuntimeReclaim]
	var mu ContextMutex[RuntimeApply]

	wantCause := errors.New("pre-canceled cause")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(wantCause)

	// Pre-canceled LockContext must return context.Cause(ctx) and release its
	// lockrank state so subsequent locks (including earlier ranks) succeed.
	if err := mu.LockContext(ctx); err != wantCause {
		t.Fatalf("LockContext(canceled) = %v, want %v", err, wantCause)
	}
	early.Lock()
	early.Unlock()
	mu.Lock()
	mu.Unlock()

	// Concurrent pre-canceled LockContext calls must never transiently fill
	// mu.gate and cause TryLock on an unlocked mutex to fail.
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if err := mu.LockContext(ctx); err != wantCause {
					t.Errorf("LockContext(canceled) = %v, want %v", err, wantCause)
					return
				}
			}
		}()
	}
	for i := range 2000 {
		if !mu.TryLock() {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("TryLock failed spuriously at iteration %d during concurrent pre-canceled LockContext", i)
		}
		mu.Unlock()
	}
	stop.Store(true)
	wg.Wait()
}

func TestContextMutexTryLockAndRankOrder(t *testing.T) {
	var early ContextMutex[RuntimeReclaim]
	var late ContextMutex[RuntimeApply]

	if !late.TryLock() {
		t.Fatal("TryLock did not get an unlocked ContextMutex")
	}
	if late.TryLock() {
		t.Fatal("TryLock got an already-locked ContextMutex")
	}
	if Enabled {
		var got any
		func() {
			defer func() { got = recover() }()
			early.Lock()
		}()
		if got == nil {
			t.Fatal("expected lockrank panic when locking earlier rank while holding later ContextMutex via TryLock")
		}
		msg := fmt.Sprint(got)
		if !strings.Contains(msg, "lock order") {
			t.Fatalf("unexpected panic message: %s", msg)
		}
	}
	late.Unlock()

	if !early.TryLock() {
		t.Fatal("TryLock did not get an unlocked early ContextMutex")
	}
	late.Lock()
	late.Unlock()
	early.Unlock()
}
