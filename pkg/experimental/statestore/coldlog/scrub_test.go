package coldlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
)

func TestScrubNextSegmentIdleO1(t *testing.T) {
	fs := newAlignedSimFS(7001)
	st := openTestStore(t, fs, nil, 16*PageSize, nil)
	defer st.Close()

	// 1. Empty store: O(1), zero I/O, zero allocations.
	res, err := st.ScrubNextSegment(context.Background(), PageSize)
	if err != nil {
		t.Fatalf("ScrubNextSegment empty: %v", err)
	}
	if res != (ScrubResult{}) {
		t.Fatalf("expected zero ScrubResult on empty store, got %+v", res)
	}
	if got := st.ioPool.PreadCount(); got != 0 {
		t.Fatalf("expected 0 preads on empty store, got %d", got)
	}

	for i := 0; i < 100; i++ {
		res, err = st.ScrubNextSegment(context.Background(), PageSize)
		if err != nil || res != (ScrubResult{}) {
			t.Fatalf("idle ScrubNextSegment iter %d: res=%+v err=%v", i, res, err)
		}
	}
	if got := st.ioPool.PreadCount(); got != 0 {
		t.Fatalf("expected 0 preads after 100 idle ticks, got %d", got)
	}
	if got := fs.Stats().OpenHandles; got != 0 {
		t.Fatalf("expected 0 open handles on idle scrub, got %d", got)
	}

	// 2. Store with only active unsealed segments: still O(1) and zero disk reads.
	if _, err := st.Append(1, 1, 0, nil, []byte("unsealed-only")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := st.Append(2, 2, 0, nil, []byte("unsealed-stream-2")); err != nil {
		t.Fatalf("Append stream 2: %v", err)
	}
	res, err = st.ScrubNextSegment(context.Background(), PageSize)
	if err != nil {
		t.Fatalf("ScrubNextSegment unsealed-only: %v", err)
	}
	if res != (ScrubResult{}) {
		t.Fatalf("expected zero ScrubResult with no sealed segments, got %+v", res)
	}
	if got := st.ioPool.PreadCount(); got != 0 {
		t.Fatalf("expected 0 preads with no sealed segments, got %d", got)
	}
}

func TestScrubNextSegmentBudgetedRoundRobin(t *testing.T) {
	fs := newAlignedSimFS(7002)
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   32 * PageSize,
		MaxTenantBytes: 16 * PageSize,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	st := openTestStore(t, fs, nil, 16*PageSize, pool)
	defer st.Close()

	// Create 3 sealed segments containing sync padding and multi-page records.
	segIDs := make([]uint64, 0, 3)
	wantRecs := make(map[uint64]uint64)
	for s := 0; s < 3; s++ {
		if _, err := st.Append(1, uint64(s*10+1), 0, []byte("m1"), bytes.Repeat([]byte{byte('a' + s)}, 1200)); err != nil {
			t.Fatalf("Append seg %d rec 1: %v", s, err)
		}
		// Sync mid-segment to introduce PadMagic page padding.
		if err := st.Sync(1); err != nil {
			t.Fatalf("Sync seg %d: %v", s, err)
		}
		// Multi-page record straddling 4 KiB page boundaries.
		if _, err := st.Append(1, uint64(s*10+2), 0, []byte("m2"), bytes.Repeat([]byte{byte('A' + s)}, 2*PageSize+777)); err != nil {
			t.Fatalf("Append seg %d rec 2: %v", s, err)
		}
		if _, err := st.Append(1, uint64(s*10+3), 0, []byte("m3"), []byte("tail")); err != nil {
			t.Fatalf("Append seg %d rec 3: %v", s, err)
		}
		info, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal seg %d: sealed=%v err=%v", s, sealed, err)
		}
		segIDs = append(segIDs, info.SegmentID)
		wantRecs[info.SegmentID] = info.RecordCount
	}

	// Leave an active unsealed segment open too.
	if _, err := st.Append(1, 999, 0, nil, []byte("active")); err != nil {
		t.Fatalf("Append active: %v", err)
	}

	// Walk 1 page per tick through two full round-robin passes (seg1 -> seg2 -> seg3 -> seg1 -> seg2 -> seg3).
	var completedOrder []uint64
	recsByPass := make(map[uint64]uint64)
	ticksForCurrent := 0
	for len(completedOrder) < 6 {
		res, err := st.ScrubNextSegment(context.Background(), PageSize)
		if err != nil {
			t.Fatalf("ScrubNextSegment failed: %v", err)
		}
		if res.Corrupt {
			t.Fatalf("unexpected corruption: %+v", res)
		}
		if res.BytesRead != PageSize {
			t.Fatalf("expected budgeted read of %d bytes, got %d", PageSize, res.BytesRead)
		}
		recsByPass[res.SegmentID] += res.RecordsVerified
		ticksForCurrent++
		if res.SegmentCompleted {
			if ticksForCurrent < 4 {
				t.Fatalf("expected multi-tick incremental scrub for seg %d, took %d ticks", res.SegmentID, ticksForCurrent)
			}
			if recsByPass[res.SegmentID] != wantRecs[res.SegmentID] {
				t.Fatalf("seg %d verified %d records, want %d", res.SegmentID, recsByPass[res.SegmentID], wantRecs[res.SegmentID])
			}
			completedOrder = append(completedOrder, res.SegmentID)
			recsByPass[res.SegmentID] = 0
			ticksForCurrent = 0
		}
	}

	wantOrder := []uint64{segIDs[0], segIDs[1], segIDs[2], segIDs[0], segIDs[1], segIDs[2]}
	for i := range wantOrder {
		if completedOrder[i] != wantOrder[i] {
			t.Fatalf("round-robin order = %v, want %v", completedOrder, wantOrder)
		}
	}

	// Context cancellation mid-segment must not halt the store and must resume cleanly.
	res1, err := st.ScrubNextSegment(context.Background(), PageSize)
	if err != nil || res1.SegmentCompleted {
		t.Fatalf("partial scrub before cancel: res=%+v err=%v", res1, err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := st.ScrubNextSegment(canceledCtx, PageSize); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if st.HaltedErr() != nil {
		t.Fatalf("context cancel must not halt store, got %v", st.HaltedErr())
	}

	// Recycling the segment being scrubbed mid-way cleanly moves to the next segment.
	deleted, err := st.MarkEligibleForRecycle(res1.SegmentID)
	if err != nil || !deleted {
		t.Fatalf("MarkEligibleForRecycle mid-scrub: deleted=%v err=%v", deleted, err)
	}
	resNext, err := st.ScrubNextSegment(context.Background(), math.MaxInt64)
	if err != nil || !resNext.SegmentCompleted {
		t.Fatalf("scrub after mid-scrub recycle with MaxInt64 budget: res=%+v err=%v", resNext, err)
	}
	if resNext.SegmentID != segIDs[1] {
		t.Fatalf("expected scrub to advance to seg %d, got %d", segIDs[1], resNext.SegmentID)
	}
	if pool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes", pool.InUseBytes())
	}
}

func TestScrubNextSegmentDetectsCorruptionAndHalts(t *testing.T) {
	cases := []struct {
		name      string
		flipOff   func(segInfo SegmentInfo, recRef PayloadRef) int64
		wantErrIs error
	}{
		{
			name: "HeaderBitFlip",
			flipOff: func(segInfo SegmentInfo, recRef PayloadRef) int64 {
				return 12
			},
			wantErrIs: ErrCorruptSegment,
		},
		{
			name: "RecordHeaderBitFlip",
			flipOff: func(segInfo SegmentInfo, recRef PayloadRef) int64 {
				return int64(recRef.Offset) + 16
			},
			wantErrIs: ErrCorruptRecord,
		},
		{
			name: "RecordPayloadBitFlip",
			flipOff: func(segInfo SegmentInfo, recRef PayloadRef) int64 {
				return int64(recRef.Offset) + RecordHeaderSize + 100
			},
			wantErrIs: ErrCorruptRecord,
		},
		{
			name: "SyncPadBitFlip",
			flipOff: func(segInfo SegmentInfo, recRef PayloadRef) int64 {
				// First record ends well before 2*PageSize; sync pad fills tail of page 1.
				return 2*PageSize - 16
			},
			wantErrIs: ErrCorruptRecord,
		},
		{
			name: "FooterBitFlip",
			flipOff: func(segInfo SegmentInfo, recRef PayloadRef) int64 {
				return int64(segInfo.FileSize) - FooterSize + 20
			},
			wantErrIs: ErrCorruptSegment,
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newAlignedSimFS(uint64(7100 + idx))
			st := openTestStore(t, fs, nil, 16*PageSize, nil)
			defer st.Close()

			if _, err := st.Append(1, 1, 0, []byte("m1"), bytes.Repeat([]byte("P"), 800)); err != nil {
				t.Fatalf("Append 1: %v", err)
			}
			if err := st.Sync(1); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			ref2, err := st.Append(1, 2, 0, []byte("m2"), bytes.Repeat([]byte("Q"), 2500))
			if err != nil {
				t.Fatalf("Append 2: %v", err)
			}
			segInfo, sealed, err := st.Seal(1)
			if err != nil || !sealed {
				t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
			}

			flipOffset := tc.flipOff(segInfo, ref2)
			fs.InjectBitRot(segmentFileName(segInfo.SegmentID), flipOffset, 0x01)

			var lastRes ScrubResult
			var lastErr error
			for step := 0; step < 32; step++ {
				lastRes, lastErr = st.ScrubNextSegment(context.Background(), PageSize)
				if lastErr != nil {
					break
				}
				if lastRes.SegmentCompleted {
					t.Fatalf("scrub completed without detecting %s corruption at offset %d", tc.name, flipOffset)
				}
			}

			if lastErr == nil {
				t.Fatalf("expected corruption error for %s", tc.name)
			}
			if !lastRes.Corrupt {
				t.Fatalf("expected ScrubResult.Corrupt == true, got %+v", lastRes)
			}
			if lastRes.SegmentID != segInfo.SegmentID {
				t.Fatalf("ScrubResult.SegmentID = %d, want %d", lastRes.SegmentID, segInfo.SegmentID)
			}
			if !errors.Is(lastErr, ErrColdHalted) || !errors.Is(lastErr, tc.wantErrIs) {
				t.Fatalf("expected ErrColdHalted wrapping %v, got %v", tc.wantErrIs, lastErr)
			}
			if !errors.Is(lastRes.Err, ErrColdHalted) {
				t.Fatalf("expected ScrubResult.Err to match ErrColdHalted, got %v", lastRes.Err)
			}
			if !errors.Is(st.HaltedErr(), ErrColdHalted) {
				t.Fatalf("expected Store.HaltedErr() latched, got %v", st.HaltedErr())
			}

			// Store must fail closed on subsequent mutating and scrub calls.
			if _, err := st.Append(1, 99, 0, nil, []byte("after-corrupt")); !errors.Is(err, ErrColdHalted) {
				t.Fatalf("expected ErrColdHalted on Append after scrub corruption, got %v", err)
			}
			if _, err := st.ScrubNextSegment(context.Background(), PageSize); !errors.Is(err, ErrColdHalted) {
				t.Fatalf("expected ErrColdHalted on subsequent ScrubNextSegment, got %v", err)
			}
			_ = fmt.Sprint(lastRes.Offset)
		})
	}
}
