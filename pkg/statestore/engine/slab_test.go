package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/inngest/inngest/pkg/statestore/sim"
)

func TestSlabAllocatorAllSizeClassesAndAccounting(t *testing.T) {
	sa, err := NewSlabAllocator(32<<20, true) // 8 slabs of 4 MB
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	defer func() {
		if err := sa.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	var handles []SlabHandle
	for c, sz := range SizeClasses {
		h, buf, err := sa.Alloc(sz)
		if err != nil {
			t.Fatalf("Alloc class %d (%d B): %v", c, sz, err)
		}
		if h == InvalidHandle || h.Class() != c || len(buf) != sz {
			t.Fatalf("Alloc class %d got handle=%x class=%d len=%d", c, h, h.Class(), len(buf))
		}
		// Write deterministic marker at start and end of chunk.
		buf[0] = byte(c + 1)
		buf[len(buf)-1] = byte(0xF0 + c)
		handles = append(handles, h)
	}

	if got := sa.AllocatedChunks(); got != NumSizeClasses {
		t.Fatalf("AllocatedChunks = %d, want %d", got, NumSizeClasses)
	}

	for c, h := range handles {
		buf, err := sa.Slice(h)
		if err != nil {
			t.Fatalf("Slice class %d: %v", c, err)
		}
		if buf[0] != byte(c+1) || buf[len(buf)-1] != byte(0xF0+c) {
			t.Fatalf("chunk %d data corrupted", c)
		}
	}

	for _, h := range handles {
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free(%x): %v", h, err)
		}
	}
	if got := sa.AllocatedChunks(); got != 0 {
		t.Fatalf("AllocatedChunks after free = %d, want 0", got)
	}
	sa.DrainLocalCaches()
	st := sa.Stats()
	if st.FreeSlabs != st.TotalSlabs {
		t.Fatalf("FreeSlabs = %d, want TotalSlabs = %d", st.FreeSlabs, st.TotalSlabs)
	}
}

func TestSlabReassignmentAcrossClasses(t *testing.T) {
	// Single 4 MB slab arena: forces user-space reassignment across classes.
	sa, err := NewSlabAllocator(SlabSize, true)
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	defer func() { _ = sa.Close() }()

	// Allocate 1024 x 4 KB chunks (fills the entire 4 MB slab).
	handles := make([]SlabHandle, 0, 1024)
	for i := 0; i < 1024; i++ {
		h, buf, err := sa.Alloc(4 << 10)
		if err != nil {
			t.Fatalf("Alloc 4KB #%d: %v", i, err)
		}
		buf[0] = byte(i)
		handles = append(handles, h)
	}
	// 1025th chunk must hit ErrOutOfMemory because all 4 MB are live.
	if _, _, err := sa.Alloc(4 << 10); !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("Alloc overflow err = %v, want ErrOutOfMemory", err)
	}

	// Free all 1024 chunks -> drain local caches so slab returns to free-slab pool (not reassigned yet).
	for _, h := range handles {
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free: %v", err)
		}
	}
	sa.DrainLocalCaches()
	if st := sa.Stats(); st.FreeSlabs != 1 || st.ReassignmentsCount != 0 {
		t.Fatalf("after freeing all 4KB chunks: stats=%+v, want FreeSlabs=1 ReassignmentsCount=0", st)
	}

	// Same-class reuse (Class 0 -> free -> Class 0) must NOT count as reassignment.
	hSame, _, err := sa.Alloc(4 << 10)
	if err != nil {
		t.Fatalf("Alloc 4KB same-class reuse: %v", err)
	}
	if err := sa.Free(hSame); err != nil {
		t.Fatalf("Free same-class reuse: %v", err)
	}
	sa.DrainLocalCaches()
	if st := sa.Stats(); st.FreeSlabs != 1 || st.ReassignmentsCount != 0 {
		t.Fatalf("after same-class reuse: stats=%+v, want FreeSlabs=1 ReassignmentsCount=0", st)
	}

	// Reassign the same 4 MB slab to Class 5 (single 4 MB chunk)!
	h4M, buf4M, err := sa.Alloc(4 << 20)
	if err != nil {
		t.Fatalf("Alloc 4MB after reassignment: %v", err)
	}
	if st := sa.Stats(); st.ReassignmentsCount != 1 {
		t.Fatalf("after Class 0 -> Class 5 reassignment: ReassignmentsCount = %d, want 1", st.ReassignmentsCount)
	}
	buf4M[0] = 0xAA
	buf4M[len(buf4M)-1] = 0xBB
	if _, err := sa.Slice(handles[0]); !errors.Is(err, ErrInvalidHandle) {
		t.Fatalf("stale 4KB handle after class reassignment err = %v, want ErrInvalidHandle", err)
	}
	if err := sa.Free(h4M); err != nil {
		t.Fatalf("Free 4MB: %v", err)
	}

	// Reassign again to Class 4 (4 x 1 MB chunks).
	var h1M [4]SlabHandle
	for i := range h1M {
		h, _, err := sa.Alloc(1 << 20)
		if err != nil {
			t.Fatalf("Alloc 1MB #%d: %v", i, err)
		}
		h1M[i] = h
	}
	if st := sa.Stats(); st.ReassignmentsCount != 2 {
		t.Fatalf("after Class 5 -> Class 4 reassignment: ReassignmentsCount = %d, want 2", st.ReassignmentsCount)
	}
	if _, _, err := sa.Alloc(1 << 20); !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("5th 1MB alloc err = %v, want ErrOutOfMemory", err)
	}
	for _, h := range h1M {
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free 1MB: %v", err)
		}
	}

	// Reassign Class 4 -> Class 1 (16 KB).
	h16K, _, err := sa.Alloc(16 << 10)
	if err != nil {
		t.Fatalf("Alloc 16KB after Class 4: %v", err)
	}
	if st := sa.Stats(); st.ReassignmentsCount != 3 {
		t.Fatalf("after Class 4 -> Class 1 reassignment: ReassignmentsCount = %d, want 3", st.ReassignmentsCount)
	}
	if err := sa.Free(h16K); err != nil {
		t.Fatalf("Free 16KB: %v", err)
	}
	if sa.AllocatedChunks() != 0 {
		t.Fatalf("AllocatedChunks = %d, want 0", sa.AllocatedChunks())
	}
}

func TestSlabGenerationDoubleFreeAndPoisonOnFree(t *testing.T) {
	sa, err := NewSlabAllocator(8<<20, true)
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	defer func() { _ = sa.Close() }()

	// Keep a sibling chunk alive so the slab stays assigned to Class 0.
	pin, _, err := sa.Alloc(4 << 10)
	if err != nil {
		t.Fatalf("Alloc pin: %v", err)
	}
	defer func() { _ = sa.Free(pin) }()

	h1, b1, err := sa.Alloc(4 << 10)
	if err != nil {
		t.Fatalf("Alloc h1: %v", err)
	}
	copy(b1, bytes.Repeat([]byte("Z"), len(b1)))

	if err := sa.Free(h1); err != nil {
		t.Fatalf("Free h1: %v", err)
	}
	// Double-free must be caught.
	if err := sa.Free(h1); !errors.Is(err, ErrInvalidHandle) {
		t.Fatalf("double Free err = %v, want ErrInvalidHandle", err)
	}
	// Stale Slice must be caught.
	if _, err := sa.Slice(h1); !errors.Is(err, ErrInvalidHandle) {
		t.Fatalf("stale Slice err = %v, want ErrInvalidHandle", err)
	}
	// Verify freed payload [8:] was poison-filled with 0xDEADBEEF.
	raw := sa.rawChunkForTest(h1)
	if !sim.IsPoisoned(raw[8:]) {
		t.Fatalf("freed chunk was not poisoned with 0xDEADBEEF")
	}

	// Re-allocating reuses the same physical chunk with a bumped generation.
	h2, _, err := sa.Alloc(4 << 10)
	if err != nil {
		t.Fatalf("Alloc h2: %v", err)
	}
	if h2 == h1 {
		t.Fatalf("reused chunk produced identical handle %x; generation did not bump", h2)
	}
	// Old handle h1 must STILL be rejected even though physical slot is live again!
	if _, err := sa.Slice(h1); !errors.Is(err, ErrInvalidHandle) {
		t.Fatalf("stale handle h1 after re-alloc err = %v, want ErrInvalidHandle", err)
	}
	if err := sa.Free(h1); !errors.Is(err, ErrInvalidHandle) {
		t.Fatalf("stale Free(h1) after re-alloc err = %v, want ErrInvalidHandle", err)
	}

	// Free h2, then simulate a write-after-free corrupting the poisoned payload.
	if err := sa.Free(h2); err != nil {
		t.Fatalf("Free h2: %v", err)
	}
	raw[128] = 0x42
	if _, _, err := sa.Alloc(4 << 10); !errors.Is(err, ErrCorruptFreeChunk) {
		t.Fatalf("Alloc after write-after-free err = %v, want ErrCorruptFreeChunk", err)
	}
}

func TestSlabPoisonOnFreeEmptySlabReuse(t *testing.T) {
	// Test 1: Same-class empty-slab reuse catches write-after-free on bumpIdx.
	t.Run("same-class", func(t *testing.T) {
		sa, err := NewSlabAllocator(SlabSize, true)
		if err != nil {
			t.Fatalf("NewSlabAllocator: %v", err)
		}
		defer func() { _ = sa.Close() }()

		h, buf, err := sa.Alloc(4 << 10)
		if err != nil {
			t.Fatalf("Alloc: %v", err)
		}
		buf[128] = 0x99
		raw := sa.rawChunkForTest(h)
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free: %v", err)
		}
		// Drain local cache so the slab returns to freeSlabHead (liveCount == 0).
		sa.DrainLocalCaches()
		if st := sa.Stats(); st.FreeSlabs != 1 {
			t.Fatalf("expected FreeSlabs=1, got %d", st.FreeSlabs)
		}

		// Simulate write-after-free to the emptied slab's chunk.
		raw[128] = 0x42
		if _, _, err := sa.Alloc(4 << 10); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("same-class realloc after empty-slab WAF err = %v, want ErrCorruptFreeChunk", err)
		}
	})

	// Test 2: Cross-class empty-slab reuse (Class 0 -> Class 5) catches WAF.
	t.Run("cross-class", func(t *testing.T) {
		sa, err := NewSlabAllocator(SlabSize, true)
		if err != nil {
			t.Fatalf("NewSlabAllocator: %v", err)
		}
		defer func() { _ = sa.Close() }()

		h, _, err := sa.Alloc(4 << 10)
		if err != nil {
			t.Fatalf("Alloc 4KB: %v", err)
		}
		raw := sa.rawChunkForTest(h)
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free 4KB: %v", err)
		}
		sa.DrainLocalCaches()

		// Corrupt previously freed 4KB chunk before slab is reassigned to 4MB.
		raw[256] = 0x77
		if _, _, err := sa.Alloc(4 << 20); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("cross-class realloc after empty-slab WAF err = %v, want ErrCorruptFreeChunk", err)
		}
	})

	// Test 3: Partial-slab empty & cross-class reuse without corruption has zero false positives.
	t.Run("clean-cross-class-roundtrip", func(t *testing.T) {
		sa, err := NewSlabAllocator(SlabSize, true)
		if err != nil {
			t.Fatalf("NewSlabAllocator: %v", err)
		}
		defer func() { _ = sa.Close() }()

		// Use only 2 chunks of Class 0, then free & reassign to Class 5 (4MB).
		h1, _, err := sa.Alloc(4 << 10)
		if err != nil {
			t.Fatalf("Alloc 4KB #1: %v", err)
		}
		h2, _, err := sa.Alloc(4 << 10)
		if err != nil {
			t.Fatalf("Alloc 4KB #2: %v", err)
		}
		if err := sa.Free(h1); err != nil {
			t.Fatalf("Free #1: %v", err)
		}
		if err := sa.Free(h2); err != nil {
			t.Fatalf("Free #2: %v", err)
		}
		// Do NOT call DrainLocalCaches explicitly; Alloc(4MB) must auto-drain on OOM.
		h4M, buf4M, err := sa.Alloc(4 << 20)
		if err != nil {
			t.Fatalf("Alloc 4MB after partial Class 0 slab: %v", err)
		}
		buf4M[len(buf4M)-1] = 0x55
		if err := sa.Free(h4M); err != nil {
			t.Fatalf("Free 4MB: %v", err)
		}
		// Now reassign back to Class 0 and allocate all 1024 chunks cleanly.
		hs := make([]SlabHandle, 0, 1024)
		for i := 0; i < 1024; i++ {
			h, _, err := sa.Alloc(4 << 10)
			if err != nil {
				t.Fatalf("Alloc 4KB #%d after 4MB: %v", i, err)
			}
			hs = append(hs, h)
		}
		for _, h := range hs {
			if err := sa.Free(h); err != nil {
				t.Fatalf("Free 4KB: %v", err)
			}
		}
		if sa.AllocatedChunks() != 0 {
			t.Fatalf("AllocatedChunks = %d, want 0", sa.AllocatedChunks())
		}
	})
}

func TestSlabFreeListCorruptHeaderAndBoundsValidation(t *testing.T) {
	newSlabWithFreedChunk := func(t *testing.T) (*SlabAllocator, SlabHandle, []byte) {
		t.Helper()
		sa, err := NewSlabAllocator(SlabSize, false)
		if err != nil {
			t.Fatalf("NewSlabAllocator: %v", err)
		}
		t.Cleanup(func() { _ = sa.Close() })

		pin, _, err := sa.Alloc(4 << 10)
		if err != nil {
			t.Fatalf("Alloc pin: %v", err)
		}
		t.Cleanup(func() { _ = sa.Free(pin) })

		h, _, err := sa.Alloc(4 << 10)
		if err != nil {
			t.Fatalf("Alloc h: %v", err)
		}
		raw := sa.rawChunkForTest(h)
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free h: %v", err)
		}
		// Drain local cache so h sits at sd.freeHead in central classPool.
		sa.DrainLocalCaches()
		return sa, h, raw
	}

	t.Run("bad-magic", func(t *testing.T) {
		sa, _, raw := newSlabWithFreedChunk(t)
		binary.LittleEndian.PutUint32(raw[0:4], 0x12345678)
		if _, _, err := sa.Alloc(4 << 10); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("bad magic err = %v, want ErrCorruptFreeChunk", err)
		}
	})

	t.Run("nonzero-reserved", func(t *testing.T) {
		sa, _, raw := newSlabWithFreedChunk(t)
		binary.LittleEndian.PutUint16(raw[6:8], 1)
		if _, _, err := sa.Alloc(4 << 10); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("nonzero reserved err = %v, want ErrCorruptFreeChunk", err)
		}
	})

	t.Run("oob-nextIdx", func(t *testing.T) {
		sa, _, raw := newSlabWithFreedChunk(t)
		// maxChunks for Class 0 is 1024; 1024 is out of bounds and != freeListNil.
		binary.LittleEndian.PutUint16(raw[4:6], 1024)
		if _, _, err := sa.Alloc(4 << 10); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("OOB nextIdx err = %v, want ErrCorruptFreeChunk", err)
		}
	})
}

func TestSlabConstructorOverflowAndNegativeSizes(t *testing.T) {
	if _, err := NewSlabAllocator(-1, false); !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("NewSlabAllocator(-1) err = %v, want ErrInvalidSize", err)
	}
	if _, err := NewSlabAllocator(math.MaxInt, false); err == nil {
		t.Fatalf("NewSlabAllocator(math.MaxInt) expected error, got nil")
	}
	if c := ClassForSize(-1); c != -1 {
		t.Fatalf("ClassForSize(-1) = %d, want -1", c)
	}

	sa, err := NewSlabAllocator(SlabSize, false)
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	defer func() { _ = sa.Close() }()

	if _, _, err := sa.Alloc(-1); !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("Alloc(-1) err = %v, want ErrInvalidSize", err)
	}
	if _, _, err := sa.Alloc(math.MinInt); !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("Alloc(MinInt) err = %v, want ErrInvalidSize", err)
	}
	// size == 0 allocates Class 0 (4 KB).
	h, buf, err := sa.Alloc(0)
	if err != nil || h.Class() != 0 || len(buf) != SizeClasses[0] {
		t.Fatalf("Alloc(0) = (%x, len=%d, err=%v), want class 0 len 4096", h, len(buf), err)
	}
	if err := sa.Free(h); err != nil {
		t.Fatalf("Free(0-size chunk): %v", err)
	}
}

func TestSlabTooLargeAndClosedErrors(t *testing.T) {
	sa, err := NewSlabAllocator(SlabSize, false)
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	if _, _, err := sa.Alloc(SlabSize + 1); !errors.Is(err, ErrChunkTooLarge) {
		t.Fatalf("Alloc(>4MB) err = %v, want ErrChunkTooLarge", err)
	}
	if err := sa.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close is idempotent.
	if err := sa.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, _, err := sa.Alloc(1024); !errors.Is(err, ErrArenaClosed) {
		t.Fatalf("Alloc after Close err = %v, want ErrArenaClosed", err)
	}
}

func TestSlabParallelStressWithPoisonOnFree(t *testing.T) {
	sa, err := NewSlabAllocator(64<<20, true) // 16 slabs of 4 MB
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	defer func() { _ = sa.Close() }()

	const workers = 12
	const iters = 200

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			rng := sim.NewRand(uint64(1000 + id))
			held := make([]SlabHandle, 0, 16)
			for i := 0; i < iters; i++ {
				// Favor cached classes 0..3 with occasional class 4/5 allocations.
				class := rng.IntN(4)
				if i%40 == 0 {
					class = 4 + rng.IntN(2)
				}
				h, buf, err := sa.AllocClass(class)
				if errors.Is(err, ErrOutOfMemory) {
					if len(held) > 0 {
						if ferr := sa.Free(held[0]); ferr != nil {
							errCh <- ferr
							return
						}
						held = held[1:]
					}
					continue
				}
				if err != nil {
					errCh <- err
					return
				}
				tag := byte((id*31 + i) & 0xFF)
				buf[0] = tag
				buf[len(buf)-1] = ^tag
				got, err := sa.Slice(h)
				if err != nil {
					errCh <- err
					return
				}
				if got[0] != tag || got[len(got)-1] != ^tag {
					errCh <- errors.New("slab chunk payload corrupted under concurrency")
					return
				}
				held = append(held, h)
				if len(held) > 8 || i%3 == 0 {
					idx := rng.IntN(len(held))
					if ferr := sa.Free(held[idx]); ferr != nil {
						errCh <- ferr
						return
					}
					held[idx] = held[len(held)-1]
					held = held[:len(held)-1]
				}
			}
			for _, h := range held {
				if ferr := sa.Free(h); ferr != nil {
					errCh <- ferr
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("parallel stress error: %v", err)
	}

	if got := sa.AllocatedChunks(); got != 0 {
		t.Fatalf("AllocatedChunks at quiescence = %d, want 0", got)
	}
	if got := sa.AllocatedBytes(); got != 0 {
		t.Fatalf("AllocatedBytes at quiescence = %d, want 0", got)
	}
	sa.DrainLocalCaches()
	st := sa.Stats()
	if st.FreeSlabs != st.TotalSlabs {
		t.Fatalf("FreeSlabs = %d, want TotalSlabs = %d", st.FreeSlabs, st.TotalSlabs)
	}
}

func TestSlabConcurrentCloseLifecycleSafety(t *testing.T) {
	sa, err := NewSlabAllocator(16<<20, false)
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for !stop.Load() {
				h, _, err := sa.AllocClass(id % 4)
				if errors.Is(err, ErrArenaClosed) {
					return
				}
				if err != nil {
					continue
				}
				_, _ = sa.Slice(h)
				_ = sa.Free(h)
				if id%2 == 0 {
					_ = sa.Stats()
				}
			}
		}(w)
	}

	// Close concurrently with active alloc/slice/free/stats goroutines.
	var closeWg sync.WaitGroup
	for i := 0; i < 3; i++ {
		closeWg.Add(1)
		go func() {
			defer closeWg.Done()
			_ = sa.Close()
		}()
	}
	closeWg.Wait()
	stop.Store(true)
	wg.Wait()

	if _, _, err := sa.Alloc(4 << 10); !errors.Is(err, ErrArenaClosed) {
		t.Fatalf("Alloc after concurrent Close err = %v, want ErrArenaClosed", err)
	}
}

func TestSlabWAFRollbackPreservesHealthyChunks(t *testing.T) {
	// Regression test for Critical #1: when a Class 0 chunk is freed, the slab
	// empties with sd.poisonedBytes = 4096, and a subsequent Class 4 (1 MB) alloc
	// detects a write-after-free and rolls back, returnBatchToCentral must poison
	// the unpoisoned tail [max(8, poisonEnd):1MB] before updating sd.poisonedBytes
	// so healthy future chunks never hit spurious ErrCorruptFreeChunk.
	t.Run("header-waf-empty-slab-then-clean-reuse", func(t *testing.T) {
		sa, err := NewSlabAllocator(SlabSize, true)
		if err != nil {
			t.Fatalf("NewSlabAllocator: %v", err)
		}
		defer func() { _ = sa.Close() }()

		h0, _, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("AllocClass(0): %v", err)
		}
		raw0 := sa.rawChunkForTest(h0)
		if err := sa.Free(h0); err != nil {
			t.Fatalf("Free(h0): %v", err)
		}
		sa.DrainLocalCaches()
		if st := sa.Stats(); st.FreeSlabs != 1 {
			t.Fatalf("FreeSlabs = %d, want 1", st.FreeSlabs)
		}

		// Corrupt byte 0 inside [0:4096] so Class 4 alloc catches WAF and rolls back.
		raw0[0] = 0x42
		if _, _, err := sa.AllocClass(4); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("AllocClass(4) after WAF err = %v, want ErrCorruptFreeChunk", err)
		}
		if st := sa.Stats(); st.FreeSlabs != 1 || st.AllocatedChunks != 0 {
			t.Fatalf("after WAF rollback: stats=%+v, want FreeSlabs=1 AllocatedChunks=0", st)
		}

		// Subsequent allocations of all 4 x 1 MB chunks must succeed with zero spurious WAF.
		var h1M [4]SlabHandle
		for i := range h1M {
			h, _, err := sa.AllocClass(4)
			if err != nil {
				t.Fatalf("AllocClass(4) #%d after rollback: %v", i, err)
			}
			h1M[i] = h
		}
		for _, h := range h1M {
			if err := sa.Free(h); err != nil {
				t.Fatalf("Free 1MB: %v", err)
			}
		}

		// And all 1024 x 4 KB chunks must allocate cleanly as well.
		hs := make([]SlabHandle, 0, 1024)
		for i := 0; i < 1024; i++ {
			h, _, err := sa.AllocClass(0)
			if err != nil {
				t.Fatalf("AllocClass(0) #%d after rollback: %v", i, err)
			}
			hs = append(hs, h)
		}
		for _, h := range hs {
			if err := sa.Free(h); err != nil {
				t.Fatalf("Free 4KB: %v", err)
			}
		}
	})

	t.Run("payload-waf-on-second-1mb-chunk-preserves-healthy-tail", func(t *testing.T) {
		sa, err := NewSlabAllocator(SlabSize, true)
		if err != nil {
			t.Fatalf("NewSlabAllocator: %v", err)
		}
		defer func() { _ = sa.Close() }()

		// Allocate 257 x 4 KB chunks covering [0 : 1MB + 4KB], then free and drain
		// so slab empties with sd.poisonedBytes = 1MB + 4KB.
		hs := make([]SlabHandle, 257)
		for i := range hs {
			h, _, err := sa.AllocClass(0)
			if err != nil {
				t.Fatalf("AllocClass(0) #%d: %v", i, err)
			}
			hs[i] = h
		}
		raw256 := sa.rawChunkForTest(hs[256])
		for _, h := range hs {
			if err := sa.Free(h); err != nil {
				t.Fatalf("Free #%x: %v", h, err)
			}
		}
		sa.DrainLocalCaches()

		// Corrupt payload byte inside chunk 256 ([1MB : 1MB+4KB]), which lies in
		// the poisoned prefix of Class 4 chunk 1 ([1MB : 2MB]).
		raw256[128] = 0x42

		// Class 4 chunk 0 ([0 : 1MB]) is clean and succeeds.
		h1M0, _, err := sa.AllocClass(4)
		if err != nil {
			t.Fatalf("AllocClass(4) #0: %v", err)
		}
		// Class 4 chunk 1 ([1MB : 2MB], poisonEnd = 4096) detects WAF and rolls back.
		if _, _, err := sa.AllocClass(4); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("AllocClass(4) #1 err = %v, want ErrCorruptFreeChunk", err)
		}
		// Free Class 4 chunk 0 -> slab empties with sd.poisonedBytes = 2MB.
		if err := sa.Free(h1M0); err != nil {
			t.Fatalf("Free(h1M0): %v", err)
		}
		if st := sa.Stats(); st.FreeSlabs != 1 {
			t.Fatalf("FreeSlabs = %d, want 1", st.FreeSlabs)
		}
		// Verify genuine WAF byte was preserved while the unpoisoned tail [1MB+4KB : 2MB]
		// was properly poisoned before sd.poisonedBytes advanced to 2MB.
		if raw256[128] != 0x42 {
			t.Fatalf("genuine WAF byte was overwritten: got %x, want 0x42", raw256[128])
		}

		// Clear only the single corrupted byte and verify ALL 1024 Class 0 chunks
		// (including the entire [1MB+4KB : 2MB] tail) allocate with zero spurious WAF.
		raw256[128] = sim.PoisonPattern[128&3]
		reallocated := make([]SlabHandle, 0, 1024)
		for i := 0; i < 1024; i++ {
			h, _, err := sa.AllocClass(0)
			if err != nil {
				t.Fatalf("AllocClass(0) #%d after rollback: %v", i, err)
			}
			reallocated = append(reallocated, h)
		}
		for _, h := range reallocated {
			if err := sa.Free(h); err != nil {
				t.Fatalf("Free reallocated: %v", err)
			}
		}
	})
}

func TestSlabLocalCacheHeaderPoisonAndMidBatchCorruption(t *testing.T) {
	t.Run("local-cache-first-8-bytes-waf", func(t *testing.T) {
		sa, err := NewSlabAllocator(SlabSize, true)
		if err != nil {
			t.Fatalf("NewSlabAllocator: %v", err)
		}
		defer func() { _ = sa.Close() }()

		pin, _, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("Alloc pin: %v", err)
		}
		defer func() { _ = sa.Free(pin) }()

		h, buf, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("Alloc h: %v", err)
		}
		clear(buf[:16])
		raw := sa.rawChunkForTest(h)
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free h: %v", err)
		}
		// Locally cached Class 0..3 chunks must be fully poisoned including [0:8].
		if !sim.IsPoisoned(raw) {
			t.Fatalf("locally cached chunk [0:chunkSize] was not fully poisoned")
		}

		// Corrupt byte 0 inside [0:8] while cached locally -> must catch WAF.
		raw[0] = 0x42
		if _, _, err := sa.AllocClass(0); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("Alloc after WAF to raw[0] err = %v, want ErrCorruptFreeChunk", err)
		}
		// Restore byte 0 and corrupt byte 7 -> must also catch WAF.
		raw[0] = sim.PoisonPattern[0]
		raw[7] = 0x99
		if _, _, err := sa.AllocClass(0); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("Alloc after WAF to raw[7] err = %v, want ErrCorruptFreeChunk", err)
		}
		// Restore byte 7 -> allocation succeeds cleanly.
		raw[7] = sim.PoisonPattern[7&3]
		h2, _, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("Alloc after restoring [0:8]: %v", err)
		}
		if err := sa.Free(h2); err != nil {
			t.Fatalf("Free h2: %v", err)
		}
	})

	t.Run("mid-batch-central-corruption-fails-fast", func(t *testing.T) {
		sa, err := NewSlabAllocator(SlabSize, false)
		if err != nil {
			t.Fatalf("NewSlabAllocator: %v", err)
		}
		defer func() { _ = sa.Close() }()

		pin, _, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("Alloc pin: %v", err)
		}
		hB, _, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("Alloc hB: %v", err)
		}
		hA, _, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("Alloc hA: %v", err)
		}
		rawB := sa.rawChunkForTest(hB)

		// Drain local caches first, then free B and A and drain so central
		// sd.freeHead is A -> B -> ... (A valid, B second in batch).
		sa.DrainLocalCaches()
		if err := sa.Free(hB); err != nil {
			t.Fatalf("Free hB: %v", err)
		}
		if err := sa.Free(hA); err != nil {
			t.Fatalf("Free hA: %v", err)
		}
		sa.DrainLocalCaches()

		// Corrupt B's intrusive header magic (node #2 in the batch).
		origMagic := binary.LittleEndian.Uint32(rawB[0:4])
		binary.LittleEndian.PutUint32(rawB[0:4], 0xBAD00000)

		// Batch pop from central must fail fast with ErrCorruptFreeChunk rather
		// than silently returning A and swallowing B's corruption, and must
		// permanently quarantine the corrupt slab.
		if _, _, err := sa.AllocClass(0); !errors.Is(err, ErrCorruptFreeChunk) {
			t.Fatalf("mid-batch corrupt node err = %v, want ErrCorruptFreeChunk", err)
		}
		if got := sa.AllocatedChunks(); got != 1 {
			t.Fatalf("AllocatedChunks after mid-batch rollback = %d, want 1 (pin only)", got)
		}
		if st := sa.Stats(); st.CorruptSlabs != 1 || st.FreeSlabs != 0 {
			t.Fatalf("after quarantine: stats=%+v, want CorruptSlabs=1 FreeSlabs=0", st)
		}

		// Even if B's header magic is restored, the quarantined slab is never
		// allocated from again (on this 1-slab arena, next alloc returns ErrOutOfMemory).
		binary.LittleEndian.PutUint32(rawB[0:4], origMagic)
		if _, _, err := sa.AllocClass(0); !errors.Is(err, ErrOutOfMemory) {
			t.Fatalf("Alloc on 1-slab arena after quarantine err = %v, want ErrOutOfMemory", err)
		}

		// Existing live chunk pin on the quarantined slab remains readable and
		// frees cleanly without returning the quarantined slab to freeSlabHead.
		if _, err := sa.Slice(pin); err != nil {
			t.Fatalf("Slice(pin) on quarantined slab: %v", err)
		}
		if err := sa.Free(pin); err != nil {
			t.Fatalf("Free pin on quarantined slab: %v", err)
		}
		if err := sa.Free(pin); !errors.Is(err, ErrInvalidHandle) {
			t.Fatalf("double Free pin err = %v, want ErrInvalidHandle", err)
		}
		if st := sa.Stats(); st.CorruptSlabs != 1 || st.FreeSlabs != 0 || st.AllocatedChunks != 0 {
			t.Fatalf("after cleanup: stats=%+v, want CorruptSlabs=1 FreeSlabs=0 AllocatedChunks=0", st)
		}
	})
}

func TestSlabHintedOperationsAndStructPadding(t *testing.T) {
	if sz := unsafe.Sizeof(paddedRWMutex{}); sz != 64 {
		t.Fatalf("unsafe.Sizeof(paddedRWMutex{}) = %d, want 64", sz)
	}
	if sz := unsafe.Sizeof(paddedUint32{}); sz != 64 {
		t.Fatalf("unsafe.Sizeof(paddedUint32{}) = %d, want 64", sz)
	}
	if sz := unsafe.Sizeof(classPool{}); sz != 64 {
		t.Fatalf("unsafe.Sizeof(classPool{}) = %d, want 64", sz)
	}
	if sz := unsafe.Sizeof(localClassCache{}); sz%64 != 0 {
		t.Fatalf("unsafe.Sizeof(localClassCache{}) = %d, want multiple of 64", sz)
	}
	if DefaultArenaBytes != 512<<20 {
		t.Fatalf("DefaultArenaBytes = %d, want %d", DefaultArenaBytes, 512<<20)
	}

	sa, err := NewSlabAllocator(32<<20, true)
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	defer func() { _ = sa.Close() }()

	if _, _, err := sa.AllocHint(-1, 3); !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("AllocHint(-1) err = %v, want ErrInvalidSize", err)
	}
	if _, _, err := sa.AllocHint(SlabSize+1, 3); !errors.Is(err, ErrChunkTooLarge) {
		t.Fatalf("AllocHint(>4MB) err = %v, want ErrChunkTooLarge", err)
	}
	if _, _, err := sa.AllocClassHint(NumSizeClasses, 3); !errors.Is(err, ErrChunkTooLarge) {
		t.Fatalf("AllocClassHint(oob) err = %v, want ErrChunkTooLarge", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(hint uint32) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				sz := SizeClasses[i%4]
				h, buf, err := sa.AllocHint(sz, hint)
				if err != nil {
					errCh <- err
					return
				}
				buf[0] = byte(hint)
				buf[len(buf)-1] = byte(i)
				got, err := sa.SliceHint(h, hint)
				if err != nil {
					errCh <- err
					return
				}
				if got[0] != byte(hint) || got[len(got)-1] != byte(i) {
					errCh <- errors.New("hinted chunk payload mismatch")
					return
				}
				if err := sa.FreeHint(h, hint); err != nil {
					errCh <- err
					return
				}
			}
		}(uint32(w * 7))
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("hinted parallel error: %v", err)
	}
	sa.DrainLocalCaches()
	if st := sa.Stats(); st.AllocatedChunks != 0 || st.FreeSlabs != st.TotalSlabs {
		t.Fatalf("post-hinted stress stats=%+v, want all slabs free", st)
	}
}

func TestSlabBoundedOverflowPool(t *testing.T) {
	// Default cap (MaxOverflowBytes == 0) on arenas >= 16 MiB caps overflow classes
	// to 50% of the arena (8 MiB = 2 slabs on a 16 MiB arena).
	t.Run("default-50pct-cap-on-large-arena", func(t *testing.T) {
		sa, err := NewSlabAllocatorWithConfig(SlabConfig{ArenaBytes: 16 << 20})
		if err != nil {
			t.Fatalf("NewSlabAllocatorWithConfig: %v", err)
		}
		defer func() { _ = sa.Close() }()

		h1, _, err := sa.AllocClass(5)
		if err != nil {
			t.Fatalf("AllocClass(5) #1: %v", err)
		}
		h2, _, err := sa.AllocClass(5)
		if err != nil {
			t.Fatalf("AllocClass(5) #2: %v", err)
		}
		if _, _, err := sa.AllocClass(5); !errors.Is(err, ErrOutOfMemory) {
			t.Fatalf("AllocClass(5) #3 exceeding default 50%% cap err = %v, want ErrOutOfMemory", err)
		}
		// Small classes can still use the remaining 50% of the arena.
		hSmall, _, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("AllocClass(0) while overflow at default cap: %v", err)
		}
		_ = sa.Free(hSmall)
		_ = sa.Free(h1)
		_ = sa.Free(h2)
	})

	// Negative MaxOverflowBytes explicitly disables the cap on any arena size.
	t.Run("negative-explicitly-unlimited", func(t *testing.T) {
		sa, err := NewSlabAllocatorWithConfig(SlabConfig{ArenaBytes: 16 << 20, MaxOverflowBytes: -1})
		if err != nil {
			t.Fatalf("NewSlabAllocatorWithConfig(MaxOverflowBytes=-1): %v", err)
		}
		defer func() { _ = sa.Close() }()

		var hs [4]SlabHandle
		for i := range hs {
			h, _, err := sa.AllocClass(5)
			if err != nil {
				t.Fatalf("AllocClass(5) #%d with unlimited overflow: %v", i, err)
			}
			hs[i] = h
		}
		for _, h := range hs {
			if err := sa.Free(h); err != nil {
				t.Fatalf("Free: %v", err)
			}
		}
	})

	// Tiny arenas (< 16 MiB) remain unlimited by default so small unit tests work cleanly.
	t.Run("small-arena-default-unlimited", func(t *testing.T) {
		sa, err := NewSlabAllocatorWithConfig(SlabConfig{ArenaBytes: 8 << 20})
		if err != nil {
			t.Fatalf("NewSlabAllocatorWithConfig(8MiB): %v", err)
		}
		defer func() { _ = sa.Close() }()

		h1, _, err := sa.AllocClass(5)
		if err != nil {
			t.Fatalf("AllocClass(5) #1: %v", err)
		}
		h2, _, err := sa.AllocClass(5)
		if err != nil {
			t.Fatalf("AllocClass(5) #2: %v", err)
		}
		_ = sa.Free(h1)
		_ = sa.Free(h2)
	})

	// 16 MB arena (4 slabs), cap overflow classes (1 MB / 4 MB) to 4 MB (1 slab).
	sa, err := NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes:       16 << 20,
		PoisonOnFree:     true,
		MaxOverflowBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewSlabAllocatorWithConfig: %v", err)
	}
	defer func() { _ = sa.Close() }()

	// First 4 x 1 MB chunks fit in the single allowed overflow slab.
	var h1M [4]SlabHandle
	for i := range h1M {
		h, _, err := sa.AllocClass(4)
		if err != nil {
			t.Fatalf("AllocClass(4) #%d: %v", i, err)
		}
		h1M[i] = h
	}
	// 5th 1 MB chunk and any 4 MB chunk exceed the 4 MB overflow cap.
	if _, _, err := sa.AllocClass(4); !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("5th 1MB alloc err = %v, want ErrOutOfMemory", err)
	}
	if _, _, err := sa.AllocClass(5); !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("4MB alloc when overflow capped err = %v, want ErrOutOfMemory", err)
	}

	// Non-overflow classes (0..3) can still allocate freely from the remaining 3 slabs.
	h256K, _, err := sa.AllocClass(3)
	if err != nil {
		t.Fatalf("AllocClass(3) while overflow capped: %v", err)
	}
	if err := sa.Free(h256K); err != nil {
		t.Fatalf("Free 256KB: %v", err)
	}

	// Free all 4 x 1 MB chunks -> overflow slab returns, freeing overflow quota.
	for _, h := range h1M {
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free 1MB: %v", err)
		}
	}

	// Now a 4 MB chunk succeeds, and a second 4 MB chunk hits the 4 MB cap.
	h4M1, _, err := sa.AllocClass(5)
	if err != nil {
		t.Fatalf("AllocClass(5) #1 after freeing 1MB slab: %v", err)
	}
	if _, _, err := sa.AllocClass(5); !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("AllocClass(5) #2 at 4MB cap err = %v, want ErrOutOfMemory", err)
	}

	// Raising the cap to 8 MB allows a second 4 MB slab.
	sa.SetMaxOverflowBytes(8 << 20)
	h4M2, _, err := sa.AllocClass(5)
	if err != nil {
		t.Fatalf("AllocClass(5) #2 after raising cap to 8MB: %v", err)
	}
	if _, _, err := sa.AllocClass(5); !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("AllocClass(5) #3 at 8MB cap err = %v, want ErrOutOfMemory", err)
	}

	// Setting cap to 0 disables the overflow bound.
	sa.SetMaxOverflowBytes(0)
	h4M3, _, err := sa.AllocClass(5)
	if err != nil {
		t.Fatalf("AllocClass(5) #3 after disabling cap: %v", err)
	}
	for _, h := range []SlabHandle{h4M1, h4M2, h4M3} {
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free 4MB: %v", err)
		}
	}
	sa.DrainLocalCaches()
	if st := sa.Stats(); st.FreeSlabs != st.TotalSlabs || st.AllocatedChunks != 0 {
		t.Fatalf("post-overflow test stats=%+v, want all slabs free", st)
	}
}

func TestSlabCorruptFreeListQuarantinesSlabAndRecovers(t *testing.T) {
	// 16-slab (64 MiB) arena: corrupting a freed 4 KB chunk in slab 0 must
	// quarantine slab 0 on the detecting call and allow subsequent allocations
	// to recover immediately on the remaining 15 healthy slabs.
	sa, err := NewSlabAllocator(16*SlabSize, false)
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	defer func() { _ = sa.Close() }()

	pin, pinBuf, err := sa.Alloc(4 << 10)
	if err != nil {
		t.Fatalf("Alloc pin: %v", err)
	}
	pinBuf[0] = 0xAB

	h, _, err := sa.Alloc(4 << 10)
	if err != nil {
		t.Fatalf("Alloc h: %v", err)
	}
	raw := sa.rawChunkForTest(h)
	if err := sa.Free(h); err != nil {
		t.Fatalf("Free h: %v", err)
	}
	// Drain local caches so h sits at slab 0's central sd.freeHead.
	sa.DrainLocalCaches()

	// Corrupt h's intrusive free-list magic in slab 0.
	binary.LittleEndian.PutUint32(raw[0:4], 0xDEADC0DE)

	// Detecting allocation must return ErrCorruptFreeChunk and quarantine slab 0.
	if _, _, err := sa.Alloc(4 << 10); !errors.Is(err, ErrCorruptFreeChunk) {
		t.Fatalf("detecting Alloc err = %v, want ErrCorruptFreeChunk", err)
	}
	if st := sa.Stats(); st.CorruptSlabs != 1 {
		t.Fatalf("CorruptSlabs = %d, want 1 (stats=%+v)", st.CorruptSlabs, st)
	}

	// The next 1,000 allocations must ALL succeed using the remaining 15 healthy slabs.
	const nextAllocs = 1000
	handles := make([]SlabHandle, 0, nextAllocs)
	for i := 0; i < nextAllocs; i++ {
		nh, buf, err := sa.Alloc(4 << 10)
		if err != nil {
			t.Fatalf("recovery Alloc #%d failed: %v", i, err)
		}
		buf[0] = byte(i)
		buf[len(buf)-1] = byte(i >> 8)
		handles = append(handles, nh)
	}
	for i, nh := range handles {
		got, err := sa.Slice(nh)
		if err != nil {
			t.Fatalf("Slice #%d: %v", i, err)
		}
		if got[0] != byte(i) || got[len(got)-1] != byte(i>>8) {
			t.Fatalf("chunk #%d payload mismatch", i)
		}
	}

	// Original pinned chunk on quarantined slab 0 is still intact and frees cleanly.
	if gotPin, err := sa.Slice(pin); err != nil || gotPin[0] != 0xAB {
		t.Fatalf("Slice(pin) on quarantined slab = (%x, %v), want 0xAB", gotPin[0], err)
	}
	if err := sa.Free(pin); err != nil {
		t.Fatalf("Free(pin) on quarantined slab: %v", err)
	}
	for _, nh := range handles {
		if err := sa.Free(nh); err != nil {
			t.Fatalf("Free recovery handle: %v", err)
		}
	}

	sa.DrainLocalCaches()
	st := sa.Stats()
	if st.AllocatedChunks != 0 || st.CorruptSlabs != 1 || st.FreeSlabs != 15 {
		t.Fatalf("post-recovery stats=%+v, want AllocatedChunks=0 CorruptSlabs=1 FreeSlabs=15", st)
	}
}

func TestSlabReleaseIdleSlabs(t *testing.T) {
	const numSlabs = 8
	sa, err := NewSlabAllocator(numSlabs*SlabSize, true)
	if err != nil {
		t.Fatalf("NewSlabAllocator: %v", err)
	}
	defer func() { _ = sa.Close() }()

	// Touch all 8 slabs using Class 3 (256 KB, 16 chunks/slab -> 128 chunks).
	const totalChunks = numSlabs * 16
	handles := make([]SlabHandle, 0, totalChunks)
	for i := 0; i < totalChunks; i++ {
		h, buf, err := sa.AllocClass(3)
		if err != nil {
			t.Fatalf("AllocClass(3) #%d: %v", i, err)
		}
		buf[0] = byte(i + 1)
		buf[len(buf)-1] = byte(^i)
		handles = append(handles, h)
	}
	if st := sa.Stats(); st.FreeSlabs != 0 || st.ClassSlabs[3] != numSlabs {
		t.Fatalf("full arena stats=%+v, want FreeSlabs=0 ClassSlabs[3]=%d", st, numSlabs)
	}

	// Free all chunks. Calling Stats() must be non-destructive (must NOT drain
	// local caches), so at least 1 slab stays held by localCaches before release.
	for _, h := range handles {
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free #%x: %v", h, err)
		}
	}
	stBefore := sa.Stats()
	if stBefore.AllocatedChunks != 0 {
		t.Fatalf("AllocatedChunks = %d, want 0", stBefore.AllocatedChunks)
	}
	if stBefore.FreeSlabs == numSlabs {
		t.Fatalf("Stats() appears to have drained local caches: FreeSlabs=%d == TotalSlabs=%d", stBefore.FreeSlabs, numSlabs)
	}

	// Release all idle slabs beyond keepFreeSlabs=1 -> should release N-1 = 7 slabs.
	if got := sa.ReleaseIdleSlabs(1); got != numSlabs-1 {
		t.Fatalf("ReleaseIdleSlabs(1) = %d, want %d", got, numSlabs-1)
	}
	if st := sa.Stats(); st.FreeSlabs != numSlabs || st.ReleasedSlabs != numSlabs-1 {
		t.Fatalf("after ReleaseIdleSlabs(1): stats=%+v, want FreeSlabs=%d ReleasedSlabs=%d", st, numSlabs, numSlabs-1)
	}

	// Repeated ReleaseIdleSlabs(1) must not re-advise already-released slabs.
	if got := sa.ReleaseIdleSlabs(1); got != 0 {
		t.Fatalf("repeated ReleaseIdleSlabs(1) = %d, want 0", got)
	}
	// Release the remaining 1 hot slab with keepFreeSlabs=0.
	if got := sa.ReleaseIdleSlabs(0); got != 1 {
		t.Fatalf("ReleaseIdleSlabs(0) = %d, want 1", got)
	}
	if st := sa.Stats(); st.ReleasedSlabs != numSlabs {
		t.Fatalf("after ReleaseIdleSlabs(0): ReleasedSlabs=%d, want %d", st.ReleasedSlabs, numSlabs)
	}

	// Re-allocate across all 8 released slabs with PoisonOnFree enabled: must
	// succeed with zero false ErrCorruptFreeChunk even if OS zeroed pages.
	handles = handles[:0]
	for i := 0; i < totalChunks; i++ {
		h, buf, err := sa.AllocClass(3)
		if err != nil {
			t.Fatalf("re-AllocClass(3) #%d after release: %v", i, err)
		}
		buf[0] = byte(i + 7)
		buf[len(buf)-1] = byte(i * 3)
		handles = append(handles, h)
	}
	if st := sa.Stats(); st.ReleasedSlabs != 0 {
		t.Fatalf("after reallocating all slabs: ReleasedSlabs=%d, want 0", st.ReleasedSlabs)
	}
	for _, h := range handles {
		if err := sa.Free(h); err != nil {
			t.Fatalf("re-Free: %v", err)
		}
	}

	// Release again, then cross-class reuse in Class 0 (4 KB) with PoisonOnFree.
	if got := sa.ReleaseIdleSlabs(0); got != numSlabs {
		t.Fatalf("second ReleaseIdleSlabs(0) = %d, want %d", got, numSlabs)
	}
	smallHandles := make([]SlabHandle, 0, 2048)
	for i := 0; i < 2048; i++ {
		h, buf, err := sa.AllocClass(0)
		if err != nil {
			t.Fatalf("AllocClass(0) #%d after release: %v", i, err)
		}
		buf[0] = byte(i)
		smallHandles = append(smallHandles, h)
	}
	for _, h := range smallHandles {
		if err := sa.Free(h); err != nil {
			t.Fatalf("Free small: %v", err)
		}
	}
	if sa.AllocatedChunks() != 0 {
		t.Fatalf("AllocatedChunks = %d, want 0", sa.AllocatedChunks())
	}
}
