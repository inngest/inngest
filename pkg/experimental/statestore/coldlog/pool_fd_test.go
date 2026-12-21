package coldlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// 6. ReadBufferPool stress, tenant isolation, context cancel, panic safety, Close, and floor tiering.
func TestReadBufferPoolIsolationCancelPanicClose(t *testing.T) {
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   16 * PageSize, // 64 KiB
		MaxTenantBytes: 8 * PageSize,  // 32 KiB
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}

	// Tenant 1 saturates its 32 KiB per-tenant cap.
	lA, err := pool.Acquire(context.Background(), 1, 8*PageSize)
	if err != nil {
		t.Fatalf("Acquire tenant 1: %v", err)
	}
	if len(lA.Bytes()) != 8*PageSize || cap(lA.Bytes()) != 8*PageSize {
		t.Fatalf("unexpected leased slice len=%d cap=%d", len(lA.Bytes()), cap(lA.Bytes()))
	}
	if pool.TenantInUseBytes(1) != 8*PageSize || pool.InUseBytes() != 8*PageSize {
		t.Fatalf("unexpected accounting: node=%d t1=%d", pool.InUseBytes(), pool.TenantInUseBytes(1))
	}

	// Tenant 1 next Acquire must block; Tenant 2 MUST NOT be starved since node headroom exists!
	t1BlockedDone := make(chan error, 1)
	ctxT1, cancelT1 := context.WithCancel(context.Background())
	go func() {
		_, err := pool.Acquire(ctxT1, 1, PageSize)
		t1BlockedDone <- err
	}()

	// Wait briefly for tenant 1 to enqueue as a waiter.
	deadline := time.Now().Add(time.Second)
	for pool.Waits() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if pool.Waits() == 0 {
		t.Fatalf("expected tenant 1 to block and increment Waits")
	}

	// Tenant 2 acquires immediately despite tenant 1 being blocked.
	lB, err := pool.Acquire(context.Background(), 2, 4*PageSize)
	if err != nil {
		t.Fatalf("Acquire tenant 2 while tenant 1 saturated: %v", err)
	}
	if pool.TenantInUseBytes(2) != 4*PageSize || pool.InUseBytes() != 12*PageSize {
		t.Fatalf("unexpected accounting after t2: node=%d t2=%d", pool.InUseBytes(), pool.TenantInUseBytes(2))
	}

	// Cancel tenant 1's blocked Acquire -> wakes cleanly with context.Canceled and 0 leaked credits.
	cancelT1()
	if err := <-t1BlockedDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if pool.ContextCancels() != 1 {
		t.Fatalf("expected ContextCancels == 1, got %d", pool.ContextCancels())
	}

	// Panic inside caller with defer lease.Release() returns credits cleanly.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("expected panic to be recovered")
			}
		}()
		lPanic, err := pool.Acquire(context.Background(), 3, 2*PageSize)
		if err != nil {
			t.Fatalf("Acquire panic test: %v", err)
		}
		defer lPanic.Release()
		panic("simulated caller panic")
	}()
	if pool.TenantInUseBytes(3) != 0 {
		t.Fatalf("panic leaked tenant 3 credits: %d", pool.TenantInUseBytes(3))
	}

	// Oversized request fails immediately with ErrBufferTooLarge.
	if _, err := pool.Acquire(context.Background(), 3, 9*PageSize); !errors.Is(err, ErrBufferTooLarge) {
		t.Fatalf("expected ErrBufferTooLarge, got %v", err)
	}

	// Fill remaining node capacity (4*PageSize left) with tenant 3, then block tenant 4 and Close().
	lC, err := pool.Acquire(context.Background(), 3, 4*PageSize)
	if err != nil {
		t.Fatalf("Acquire tenant 3 fill: %v", err)
	}
	if pool.PeakBytes() != 16*PageSize {
		t.Fatalf("PeakBytes = %d, want %d", pool.PeakBytes(), 16*PageSize)
	}

	t4Done := make(chan error, 1)
	go func() {
		_, err := pool.Acquire(context.Background(), 4, PageSize)
		t4Done <- err
	}()
	prevWaits := pool.Waits()
	deadline = time.Now().Add(time.Second)
	for pool.Waits() == prevWaits && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	pool.Close()
	if err := <-t4Done; !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed on Close wakeup, got %v", err)
	}

	// Release all leases (including double-release idempotency) -> 0 bytes in use.
	lA.Release()
	lA.Release()
	lB.Release()
	lC.Release()
	if pool.InUseBytes() != 0 {
		t.Fatalf("leaked bytes after release: %d", pool.InUseBytes())
	}
}

func TestReadBufferPoolFloorTierClassification(t *testing.T) {
	// Verify floorTier never promotes an undersized capacity into a larger tier.
	for _, tc := range []struct {
		capBytes int
		wantTier int
	}{
		{4095, -1},
		{4096, 0},
		{4096 + 1, 0},
		{8191, 0},
		{8192, 1},
		{12288, 1}, // 12 KiB must floor to 8 KiB tier (1), never 16 KiB tier (2)!
		{16384, 2},
		{4 << 20, poolNumTiers - 1},
	} {
		got := floorTier(tc.capBytes)
		if got != tc.wantTier {
			t.Fatalf("floorTier(%d) = %d, want %d", tc.capBytes, got, tc.wantTier)
		}
		if got >= 0 && tierSize(got) > tc.capBytes {
			t.Fatalf("floorTier(%d) returned tier %d with size %d > cap", tc.capBytes, got, tierSize(got))
		}
	}
}

func TestReadBufferPoolConcurrentStressRace(t *testing.T) {
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   32 * PageSize,
		MaxTenantBytes: 12 * PageSize,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	const (
		numWorkers = 16
		iters      = 80
	)
	var wg sync.WaitGroup
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(900 + id)))
			tenant := uint64(id%4 + 1)
			for i := 0; i < iters; i++ {
				sz := (rng.Intn(4) + 1) * PageSize
				ctx := context.Background()
				var cancel context.CancelFunc
				if i%5 == 0 {
					ctx, cancel = context.WithTimeout(ctx, 2*time.Millisecond)
				}
				lease, err := pool.Acquire(ctx, tenant, sz)
				if cancel != nil {
					cancel()
				}
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
						continue
					}
					t.Errorf("worker %d Acquire: %v", id, err)
					return
				}
				b := lease.Bytes()
				if len(b) != sz || cap(b) != sz {
					t.Errorf("worker %d bad slice len=%d cap=%d want=%d", id, len(b), cap(b), sz)
				}
				b[0] = byte(id)
				b[len(b)-1] = byte(i)
				if i%7 == 0 {
					time.Sleep(time.Microsecond * 100)
				}
				lease.Release()
			}
		}(w)
	}
	wg.Wait()

	if pool.InUseBytes() != 0 {
		t.Fatalf("credit leak after stress: InUseBytes=%d", pool.InUseBytes())
	}
	for tenant := uint64(1); tenant <= 4; tenant++ {
		if got := pool.TenantInUseBytes(tenant); got != 0 {
			t.Fatalf("tenant %d credit leak: %d", tenant, got)
		}
	}
	if pool.PeakBytes() > 32*PageSize {
		t.Fatalf("PeakBytes %d exceeded node cap %d", pool.PeakBytes(), 32*PageSize)
	}
}

// 7. FD LRU cache eviction under concurrent reads (-race) with MaxOpenFDs = 2 across 10 segments.
func TestFDLRUCacheEvictionUnderConcurrentReads(t *testing.T) {
	for _, syncMode := range []bool{true, false} {
		name := "SyncIOPool"
		if !syncMode {
			name = "WorkerIOPool"
		}
		t.Run(name, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(777))
			fs.SetRequireAlignedIO(PageSize)

			pool, err := NewReadBufferPool(ReadBufferPoolConfig{
				MaxNodeBytes:   64 * PageSize,
				MaxTenantBytes: 32 * PageSize,
			})
			if err != nil {
				t.Fatalf("NewReadBufferPool: %v", err)
			}
			defer pool.Close()

			st, err := Open(Config{
				FS:                 fs,
				IOPoolWorkers:      4,
				IOPoolSyncMode:     syncMode,
				ReadPool:           pool,
				SegmentTargetBytes: 16 * PageSize,
				MaxOpenFDs:         2, // strict cap of 2 cached FDs across 10 segments!
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			const numSegs = 10
			refs := make([]PayloadRef, numSegs)
			want := make([][]byte, numSegs)
			for i := 0; i < numSegs; i++ {
				payload := bytes.Repeat([]byte(fmt.Sprintf("seg-%02d-", i)), 120)
				r, err := st.Append(1, uint64(i+1), 0, []byte("m"), payload)
				if err != nil {
					t.Fatalf("Append %d: %v", i, err)
				}
				if _, _, err := st.Seal(1); err != nil {
					t.Fatalf("Seal %d: %v", i, err)
				}
				refs[i] = r
				want[i] = payload
			}

			var wg sync.WaitGroup
			const readers = 16
			const readsPerReader = 60
			for g := 0; g < readers; g++ {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					rng := rand.New(rand.NewSource(int64(1000 + id)))
					for i := 0; i < readsPerReader; i++ {
						idx := rng.Intn(numSegs)
						got, err := st.ReadPayload(context.Background(), uint64(id%4+1), refs[idx])
						if err != nil {
							t.Errorf("reader %d seg %d read error (possible use-after-close): %v", id, idx, err)
							return
						}
						if !bytes.Equal(got, want[idx]) {
							t.Errorf("reader %d seg %d payload mismatch", id, idx)
							return
						}
					}
				}(g)
			}
			wg.Wait()

			if open := st.fdCache.openCount(); open > 2 {
				t.Fatalf("expected at most 2 open FDs at quiescence, got %d", open)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if stats := fs.Stats(); stats.OpenHandles != 0 {
				t.Fatalf("expected 0 leaked open handles after Close, got %d", stats.OpenHandles)
			}
			if pool.InUseBytes() != 0 {
				t.Fatalf("expected 0 leaked read pool bytes, got %d", pool.InUseBytes())
			}
		})
	}
}
