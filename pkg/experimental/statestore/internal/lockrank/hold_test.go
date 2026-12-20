package lockrank

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestHoldMax(t *testing.T) {
	FlushHoldMax(func(string, time.Duration) {})
	var mu TimedMutex[QueueReady]
	mu.Lock()
	if mu.TryLock() {
		t.Fatal("double lock")
	}
	mu.start -= time.Second
	mu.Unlock()
	if !mu.TryLock() {
		t.Fatal("try lock")
	}
	mu.Unlock()
	var gate TimedContextMutex[QueueColdGate]
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if gate.LockContext(ctx) == nil {
		t.Fatal("canceled wait")
	}
	var w WALMutex
	w.RLock()
	if w.TryLock() {
		t.Fatal("writer bypassed reader")
	}
	w.RUnlock()
	FlushHoldMax(func(name string, d time.Duration) {
		if name == "ready_hub" {
			if d < time.Second {
				t.Fatal(d)
			}
		} else if d != 0 {
			t.Fatal(name, d)
		}
	})
	FlushHoldMax(func(name string, d time.Duration) {
		if d != 0 {
			t.Fatal(name, d)
		}
	})
}

func TestHoldConcurrentFlush(t *testing.T) {
	var gate TimedContextMutex[QueueColdGate]
	var wal WALMutex
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				if err := gate.LockContext(context.Background()); err != nil {
					t.Error(err)
					return
				}
				gate.Unlock()
				wal.Lock()
				wal.Unlock()
				FlushHoldMax(func(name string, d time.Duration) {
					if d < 0 {
						t.Error(name, d)
					}
				})
			}
		})
	}
	wg.Wait()
}

func BenchmarkHold(b *testing.B) {
	b.Run("mutex", func(b *testing.B) {
		var mu Mutex[QueueReady]
		for b.Loop() {
			mu.Lock()
			mu.Unlock()
		}
	})
	b.Run("timed", func(b *testing.B) {
		var mu TimedMutex[QueueReady]
		for b.Loop() {
			mu.Lock()
			mu.Unlock()
		}
	})
}
