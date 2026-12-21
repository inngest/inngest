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
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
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

type blockingPreadFS struct {
	sys.FileStore
	mu           sync.Mutex
	targetName   string
	preadStarted chan struct{}
	releasePread chan struct{}
	closedEarly  bool
}

func (b *blockingPreadFS) armPreadBlock(name string) (started <-chan struct{}, release chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := make(chan struct{}, 1)
	rel := make(chan struct{})
	b.targetName = name
	b.preadStarted = st
	b.releasePread = rel
	return st, rel
}

func (b *blockingPreadFS) Open(name string) (sys.File, error) {
	f, err := b.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &blockingPreadFile{File: f, parent: b, name: name}, nil
}

type blockingPreadFile struct {
	sys.File
	parent  *blockingPreadFS
	name    string
	inPread bool
}

func (f *blockingPreadFile) Pread(p []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	var started chan struct{}
	var release chan struct{}
	if f.parent.targetName == f.name {
		f.parent.targetName = ""
		started = f.parent.preadStarted
		release = f.parent.releasePread
		f.inPread = true
	}
	f.parent.mu.Unlock()

	if started != nil {
		started <- struct{}{}
		<-release
		f.parent.mu.Lock()
		f.inPread = false
		f.parent.mu.Unlock()
	}
	return f.File.Pread(p, off)
}

func (f *blockingPreadFile) Close() error {
	f.parent.mu.Lock()
	if f.inPread {
		f.parent.closedEarly = true
	}
	f.parent.mu.Unlock()
	return f.File.Close()
}

func TestSharedFDCacheMultiStoreBoundedAndPinSafe(t *testing.T) {
	const (
		numStores = 4
		segsEach  = 5
		globalCap = 4
	)

	shared := NewSharedFDCache(globalCap)
	if shared.MaxOpenFDs() != globalCap {
		t.Fatalf("MaxOpenFDs = %d, want %d", shared.MaxOpenFDs(), globalCap)
	}

	simFSs := make([]*sim.SimFS, numStores)
	stores := make([]*Store, numStores)
	refs := make([][]PayloadRef, numStores)
	wants := make([][][]byte, numStores)

	var blockFS *blockingPreadFS

	for sIdx := 0; sIdx < numStores; sIdx++ {
		sfs := sim.NewSimFS(sim.NewRand(uint64(5000 + sIdx)))
		sfs.SetRequireAlignedIO(PageSize)
		simFSs[sIdx] = sfs

		var fs sys.FileStore = sfs
		if sIdx == 0 {
			blockFS = &blockingPreadFS{FileStore: sfs}
			fs = blockFS
		}

		st, err := Open(Config{
			FS:                 fs,
			IOPoolSyncMode:     true,
			SharedFDCache:      shared,
			SegmentTargetBytes: 16 * PageSize,
		})
		if err != nil {
			t.Fatalf("Open store %d: %v", sIdx, err)
		}
		stores[sIdx] = st
		refs[sIdx] = make([]PayloadRef, segsEach)
		wants[sIdx] = make([][]byte, segsEach)

		for j := 0; j < segsEach; j++ {
			payload := bytes.Repeat([]byte(fmt.Sprintf("store-%d-seg-%d-", sIdx, j)), 60)
			r, err := st.Append(1, uint64(j+1), 0, []byte("m"), payload)
			if err != nil {
				t.Fatalf("store %d Append %d: %v", sIdx, j, err)
			}
			if _, _, err := st.Seal(1); err != nil {
				t.Fatalf("store %d Seal %d: %v", sIdx, j, err)
			}
			refs[sIdx][j] = r
			wants[sIdx][j] = payload
		}
	}

	// 1. Concurrent reads across all 4 stores (20 distinct segment files sharing
	// identical seg-000001..000005 names) must never collide or use-after-close.
	var wg sync.WaitGroup
	const workers = 16
	const iters = 80
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(8000 + id)))
			for i := 0; i < iters; i++ {
				sIdx := rng.Intn(numStores)
				j := rng.Intn(segsEach)
				got, err := stores[sIdx].ReadPayload(context.Background(), 0, refs[sIdx][j])
				if err != nil {
					t.Errorf("worker %d store %d seg %d read error: %v", id, sIdx, j, err)
					return
				}
				if !bytes.Equal(got, wants[sIdx][j]) {
					t.Errorf("worker %d store %d seg %d payload mismatch (cross-store collision)", id, sIdx, j)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	// At quiescence, global open FDs must strictly obey globalCap.
	if open := shared.OpenCount(); open > globalCap {
		t.Fatalf("SharedFDCache.OpenCount() = %d, exceeds global cap %d", open, globalCap)
	}
	totalHandles := 0
	for sIdx := 0; sIdx < numStores; sIdx++ {
		totalHandles += simFSs[sIdx].Stats().OpenHandles
	}
	if totalHandles > globalCap {
		t.Fatalf("total SimFS OpenHandles across all stores = %d, exceeds global cap %d", totalHandles, globalCap)
	}

	// 2. Pin safety: block an active pread on store 0 seg 1 while hammering
	// other stores/segments to force LRU eviction. The pinned FD must not close
	// until the pread completes.
	seg1Name := segmentFileName(refs[0][0].SegmentID)
	stores[0].fdCache.evictAndWait(seg1Name)
	preadStarted, releasePread := blockFS.armPreadBlock(seg1Name)

	pinnedReadDone := make(chan error, 1)
	go func() {
		got, err := stores[0].ReadPayload(context.Background(), 0, refs[0][0])
		if err == nil && !bytes.Equal(got, wants[0][0]) {
			err = fmt.Errorf("pinned read payload mismatch")
		}
		pinnedReadDone <- err
	}()

	select {
	case <-preadStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pinned pread to enter Pread")
	}

	// Force heavy eviction across stores 1..3 while store 0's FD is pinned.
	for sIdx := 1; sIdx < numStores; sIdx++ {
		for j := 0; j < segsEach; j++ {
			got, err := stores[sIdx].ReadPayload(context.Background(), 0, refs[sIdx][j])
			if err != nil || !bytes.Equal(got, wants[sIdx][j]) {
				close(releasePread)
				t.Fatalf("eviction read store %d seg %d: err=%v", sIdx, j, err)
			}
		}
	}

	close(releasePread)
	if err := <-pinnedReadDone; err != nil {
		t.Fatalf("pinned pread failed under eviction: %v", err)
	}
	blockFS.mu.Lock()
	closedEarly := blockFS.closedEarly
	blockFS.mu.Unlock()
	if closedEarly {
		t.Fatal("pinned FD was closed while Pread was active")
	}
	if open := shared.OpenCount(); open > globalCap {
		t.Fatalf("OpenCount after pinned pread release = %d, exceeds cap %d", open, globalCap)
	}

	// 3. Closing store 0 releases only store 0's FDs while stores 1..3 keep working.
	if err := stores[0].Close(); err != nil {
		t.Fatalf("Close store 0: %v", err)
	}
	if h := simFSs[0].Stats().OpenHandles; h != 0 {
		t.Fatalf("store 0 leaked %d open handles after Close", h)
	}
	for sIdx := 1; sIdx < numStores; sIdx++ {
		got, err := stores[sIdx].ReadPayload(context.Background(), 0, refs[sIdx][0])
		if err != nil || !bytes.Equal(got, wants[sIdx][0]) {
			t.Fatalf("store %d read after store 0 close failed: err=%v", sIdx, err)
		}
	}

	// 4. Closing remaining stores and shared cache leaves zero open handles.
	for sIdx := 1; sIdx < numStores; sIdx++ {
		if err := stores[sIdx].Close(); err != nil {
			t.Fatalf("Close store %d: %v", sIdx, err)
		}
	}
	shared.Close()
	if open := shared.OpenCount(); open != 0 {
		t.Fatalf("SharedFDCache.OpenCount() after Close = %d, want 0", open)
	}
	for sIdx := 0; sIdx < numStores; sIdx++ {
		if h := simFSs[sIdx].Stats().OpenHandles; h != 0 {
			t.Fatalf("store %d leaked %d open handles", sIdx, h)
		}
	}
}
