package coldlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func newAlignedSimFS(seed uint64) *sim.SimFS {
	fs := sim.NewSimFS(sim.NewRand(seed))
	fs.SetRequireAlignedIO(PageSize)
	return fs
}

func openTestStore(t *testing.T, fs sys.FileStore, clk sys.Clock, targetBytes uint64, readPool *ReadBufferPool) *Store {
	t.Helper()
	if clk == nil {
		clk = sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	}
	if targetBytes == 0 {
		targetBytes = 32 * PageSize
	}
	st, err := Open(Config{
		FS:                 fs,
		Clock:              clk,
		IOPoolSyncMode:     true,
		ReadPool:           readPool,
		PartitionID:        7,
		Epoch:              3,
		SegmentTargetBytes: targetBytes,
		FlushThreshold:     2 * PageSize,
		MaxOpenFDs:         8,
		RecoveryWorkers:    4,
	})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	return st
}

// 1. SimFS aligned-I/O round-trip, multi-stream, active+sealed reads, reopen,
// torn-tail truncation (mid-header, mid-record, mid-footer), and CRC32C bitflips.
func TestAlignedRoundTripMultiStreamAndReopen(t *testing.T) {
	fs := newAlignedSimFS(101)
	clk := sim.NewSimClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   256 << 10,
		MaxTenantBytes: 128 << 10,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	st := openTestStore(t, fs, clk, 8*PageSize, pool)

	const (
		streamQueue StreamKind = 1
		streamRuns  StreamKind = 2
	)

	type savedRec struct {
		ref     PayloadRef
		walSeq  uint64
		flags   uint32
		meta    []byte
		payload []byte
	}
	var saved []savedRec

	// Append records across both streams, interleaving flushes, reads from
	// unflushed active buffer, flushed active segments, and auto-sealed segments.
	for i := 0; i < 40; i++ {
		kind := streamQueue
		if i%2 == 1 {
			kind = streamRuns
		}
		walSeq := uint64(100 + i)
		meta := []byte(fmt.Sprintf("meta-%d", i))
		payload := bytes.Repeat([]byte{byte('a' + (i % 26))}, 500+(i*137)%3000)

		ref, err := st.Append(kind, walSeq, uint32(i), meta, payload)
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		saved = append(saved, savedRec{
			ref:     ref,
			walSeq:  walSeq,
			flags:   uint32(i),
			meta:    meta,
			payload: payload,
		})

		// Immediately read back from active buffer (before Flush/Sync).
		got, err := st.ReadRecord(context.Background(), uint64(kind), ref)
		if err != nil {
			t.Fatalf("ReadRecord active %d: %v", i, err)
		}
		if got.WALSeq != walSeq || got.Flags != uint32(i) || !bytes.Equal(got.Meta, meta) || !bytes.Equal(got.Payload, payload) {
			t.Fatalf("active record %d mismatch", i)
		}

		// Periodically flush partial tail sectors to exercise aligned RMW.
		if i%5 == 0 {
			if err := st.Flush(kind); err != nil {
				t.Fatalf("Flush %d: %v", i, err)
			}
			gotAfterFlush, err := st.ReadPayload(context.Background(), uint64(kind), ref)
			if err != nil {
				t.Fatalf("ReadPayload after flush %d: %v", i, err)
			}
			if !bytes.Equal(gotAfterFlush, payload) {
				t.Fatalf("flushed payload %d mismatch", i)
			}
		}
	}

	// Sync active segments without sealing streamRuns so we reopen with both
	// sealed and unsealed segments.
	if _, _, err := st.Seal(streamQueue); err != nil {
		t.Fatalf("Seal streamQueue: %v", err)
	}
	if err := st.Sync(streamRuns); err != nil {
		t.Fatalf("Sync streamRuns: %v", err)
	}

	segsBefore := st.ListSegments()
	if len(segsBefore) < 3 {
		t.Fatalf("expected multiple segments, got %d", len(segsBefore))
	}
	maxIDBefore := segsBefore[len(segsBefore)-1].SegmentID

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify every single record across sealed and recovered unsealed segments.
	st2 := openTestStore(t, fs, clk, 8*PageSize, pool)
	defer st2.Close()

	for i, srec := range saved {
		got, err := st2.ReadRecord(context.Background(), 1, srec.ref)
		if err != nil {
			t.Fatalf("reopened ReadRecord %d (seg=%d off=%d): %v", i, srec.ref.SegmentID, srec.ref.Offset, err)
		}
		if got.WALSeq != srec.walSeq || !bytes.Equal(got.Meta, srec.meta) || !bytes.Equal(got.Payload, srec.payload) {
			t.Fatalf("reopened record %d mismatch", i)
		}
	}

	// Appending to recovered unsealed streamRuns continues cleanly; new segment ID > maxIDBefore.
	extraRef, err := st2.Append(streamRuns, 999, 0, []byte("m"), []byte("after-reopen"))
	if err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	if _, _, err := st2.Seal(streamRuns); err != nil {
		t.Fatalf("Seal after reopen: %v", err)
	}
	newSegRef, err := st2.Append(streamQueue, 1000, 0, []byte("m2"), []byte("new-seg"))
	if err != nil {
		t.Fatalf("Append new seg: %v", err)
	}
	if newSegRef.SegmentID <= maxIDBefore {
		t.Fatalf("expected nextSegID > %d, got %d", maxIDBefore, newSegRef.SegmentID)
	}
	gotExtra, err := st2.ReadPayload(context.Background(), 1, extraRef)
	if err != nil || string(gotExtra) != "after-reopen" {
		t.Fatalf("extra read failed: %q err=%v", gotExtra, err)
	}
	if pool.InUseBytes() != 0 {
		t.Fatalf("leaked pool bytes: %d", pool.InUseBytes())
	}
}

func TestTornTailTruncation(t *testing.T) {
	t.Run("MidHeader", func(t *testing.T) {
		fs := newAlignedSimFS(201)
		st := openTestStore(t, fs, nil, 16*PageSize, nil)
		ref1, err := st.Append(1, 10, 0, nil, []byte("good-segment"))
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		if _, _, err := st.Seal(1); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Create an incomplete segment file truncated mid-header (20 bytes).
		fs.SetRequireAlignedIO(0)
		f, err := fs.Open(segmentFileName(2))
		if err != nil {
			t.Fatalf("Open seg-2: %v", err)
		}
		if _, err := f.Pwrite([]byte("CLOG\x01\x00\x00\x00partial-hdr!"), 0); err != nil {
			t.Fatalf("Pwrite partial hdr: %v", err)
		}
		_ = f.Fdatasync()
		_ = f.Close()
		_ = fs.SyncDir()
		fs.SetRequireAlignedIO(PageSize)

		st2 := openTestStore(t, fs, nil, 16*PageSize, nil)
		defer st2.Close()

		// Good segment survives; truncated mid-header segment is cleanly discarded.
		got, err := st2.ReadPayload(context.Background(), 0, ref1)
		if err != nil || string(got) != "good-segment" {
			t.Fatalf("good segment read: %q err=%v", got, err)
		}
		if _, ok := st2.SegmentInfo(2); ok {
			t.Fatalf("mid-header segment 2 should have been discarded")
		}
	})

	t.Run("MidRecord", func(t *testing.T) {
		fs := newAlignedSimFS(202)
		st := openTestStore(t, fs, nil, 32*PageSize, nil)
		ref1, err := st.Append(1, 11, 0, []byte("m1"), bytes.Repeat([]byte("A"), 1200))
		if err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		ref2, err := st.Append(1, 12, 0, []byte("m2"), bytes.Repeat([]byte("B"), 1200))
		if err != nil {
			t.Fatalf("Append 2: %v", err)
		}
		ref3, err := st.Append(1, 13, 0, []byte("m3"), bytes.Repeat([]byte("C"), 2500))
		if err != nil {
			t.Fatalf("Append 3: %v", err)
		}
		if err := st.Sync(1); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Truncate right in the middle of record 3.
		f, err := fs.Open(segmentFileName(ref1.SegmentID))
		if err != nil {
			t.Fatalf("Open raw: %v", err)
		}
		midRec3 := int64(ref3.Offset) + int64(ref3.Length)/2
		if err := f.Truncate(midRec3); err != nil {
			t.Fatalf("Truncate: %v", err)
		}
		_ = f.Fdatasync()
		_ = f.Close()

		st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
		defer st2.Close()

		// Records 1 and 2 must be intact; record 3 must be truncated away cleanly.
		p1, err := st2.ReadPayload(context.Background(), 0, ref1)
		if err != nil || !bytes.Equal(p1, bytes.Repeat([]byte("A"), 1200)) {
			t.Fatalf("rec1 failed: err=%v len=%d", err, len(p1))
		}
		p2, err := st2.ReadPayload(context.Background(), 0, ref2)
		if err != nil || !bytes.Equal(p2, bytes.Repeat([]byte("B"), 1200)) {
			t.Fatalf("rec2 failed: err=%v len=%d", err, len(p2))
		}
		if _, err := st2.ReadPayload(context.Background(), 0, ref3); !errors.Is(err, ErrOffsetOutOfRange) {
			t.Fatalf("expected ErrOffsetOutOfRange for truncated rec3, got %v", err)
		}
		info, ok := st2.SegmentInfo(ref1.SegmentID)
		if !ok || info.RecordCount != 2 || info.FileSize%PageSize != 0 {
			t.Fatalf("unexpected recovered info: %+v", info)
		}

		// Subsequent append + seal on the recovered segment must succeed and verify cleanly.
		ref4, err := st2.Append(1, 14, 0, []byte("m4"), []byte("post-truncate"))
		if err != nil {
			t.Fatalf("Append post-truncate: %v", err)
		}
		if _, _, err := st2.Seal(1); err != nil {
			t.Fatalf("Seal post-truncate: %v", err)
		}
		p4, err := st2.ReadPayload(context.Background(), 0, ref4)
		if err != nil || string(p4) != "post-truncate" {
			t.Fatalf("read rec4 failed: %q err=%v", p4, err)
		}
	})

	t.Run("MidFooter", func(t *testing.T) {
		fs := newAlignedSimFS(203)
		st := openTestStore(t, fs, nil, 32*PageSize, nil)
		ref1, err := st.Append(1, 21, 0, nil, bytes.Repeat([]byte("X"), 900))
		if err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		ref2, err := st.Append(1, 22, 0, nil, bytes.Repeat([]byte("Y"), 900))
		if err != nil {
			t.Fatalf("Append 2: %v", err)
		}
		info, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Truncate mid-footer (keep header + data + 32 bytes of footer).
		f, err := fs.Open(segmentFileName(info.SegmentID))
		if err != nil {
			t.Fatalf("Open raw: %v", err)
		}
		footerOff := int64(info.FileSize) - FooterSize
		if err := f.Truncate(footerOff + 32); err != nil {
			t.Fatalf("Truncate mid-footer: %v", err)
		}
		_ = f.Fdatasync()
		_ = f.Close()

		st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
		defer st2.Close()

		// Both valid records must be recovered cleanly as an unsealed segment.
		p1, err := st2.ReadPayload(context.Background(), 0, ref1)
		if err != nil || !bytes.Equal(p1, bytes.Repeat([]byte("X"), 900)) {
			t.Fatalf("rec1 failed: err=%v", err)
		}
		p2, err := st2.ReadPayload(context.Background(), 0, ref2)
		if err != nil || !bytes.Equal(p2, bytes.Repeat([]byte("Y"), 900)) {
			t.Fatalf("rec2 failed: err=%v", err)
		}
		recInfo, ok := st2.SegmentInfo(info.SegmentID)
		wantRecoveredSize := alignUpU64(info.ValidEndOff, PageSize)
		if !ok || recInfo.RecordCount != 2 || recInfo.Sealed || recInfo.FileSize != wantRecoveredSize {
			t.Fatalf("unexpected recovered mid-footer info: %+v (want FileSize=%d)", recInfo, wantRecoveredSize)
		}
	})
}

func TestCRC32CBitflipDetection(t *testing.T) {
	cases := []struct {
		name      string
		offsetFn  func(info SegmentInfo, ref PayloadRef) int64
		checkRead bool
	}{
		{
			name:     "HeaderByte",
			offsetFn: func(info SegmentInfo, ref PayloadRef) int64 { return 10 },
		},
		{
			name:      "RecordHeaderByte",
			offsetFn:  func(info SegmentInfo, ref PayloadRef) int64 { return int64(ref.Offset) + 12 },
			checkRead: true,
		},
		{
			name:      "PayloadByte",
			offsetFn:  func(info SegmentInfo, ref PayloadRef) int64 { return int64(ref.Offset) + RecordHeaderSize + 10 },
			checkRead: true,
		},
		{
			name:     "FooterPayloadByte",
			offsetFn: func(info SegmentInfo, ref PayloadRef) int64 { return int64(info.FileSize) - FooterSize + 20 },
		},
		{
			name:     "FooterMagicByte",
			offsetFn: func(info SegmentInfo, ref PayloadRef) int64 { return int64(info.FileSize) - FooterSize },
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newAlignedSimFS(300 + uint64(idx))
			st := openTestStore(t, fs, nil, 16*PageSize, nil)
			ref, err := st.Append(1, 50, 0, []byte("meta"), bytes.Repeat([]byte("Z"), 200))
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			info, sealed, err := st.Seal(1)
			if err != nil || !sealed {
				t.Fatalf("Seal: %v", err)
			}

			bitOff := tc.offsetFn(info, ref)
			fs.InjectBitRot(segmentFileName(info.SegmentID), bitOff, 0x04)

			if tc.checkRead {
				if _, err := st.ReadRecord(context.Background(), 0, ref); !errors.Is(err, ErrCorruptRecord) {
					t.Fatalf("expected ErrCorruptRecord on live read, got %v", err)
				}
				if !errors.Is(st.HaltedErr(), ErrColdHalted) {
					t.Fatalf("expected ErrColdHalted latched after corrupt sealed read, got %v", st.HaltedErr())
				}
			}
			_ = st.Close()

			// Reopening a sealed segment with header or footer bitflips must fail
			// closed immediately on Open; record/payload bitflips are caught on
			// VerifySegment and ReadRecord without scanning every byte on Open.
			st2, err := Open(Config{
				FS:                 fs,
				IOPoolSyncMode:     true,
				SegmentTargetBytes: 16 * PageSize,
			})
			if !tc.checkRead {
				if !errors.Is(err, ErrCorruptSegment) {
					t.Fatalf("expected ErrCorruptSegment on reopen for %s, got %v", tc.name, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected fast Open to succeed for payload/record bitflip %s, got %v", tc.name, err)
			}
			defer st2.Close()
			if verr := st2.VerifySegment(info.SegmentID); !errors.Is(verr, ErrCorruptSegment) {
				t.Fatalf("expected ErrCorruptSegment from VerifySegment for %s, got %v", tc.name, verr)
			}
			if _, rerr := st2.ReadRecord(context.Background(), 0, ref); !errors.Is(rerr, ErrCorruptRecord) {
				t.Fatalf("expected ErrCorruptRecord on reopened ReadRecord for %s, got %v", tc.name, rerr)
			}
			if !errors.Is(st2.HaltedErr(), ErrColdHalted) {
				t.Fatalf("expected ErrColdHalted after corrupt reopened read for %s, got %v", tc.name, st2.HaltedErr())
			}
		})
	}
}

// 2. CrashClone / PowerLoss matrix across PowerLossDropAll, PowerLossReorderSubset, PowerLossTornPage.
func TestCrashMatrix(t *testing.T) {
	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"DropAll", sim.PowerLossDropAll},
		{"ReorderSubset", sim.PowerLossReorderSubset},
		{"TornPage", sim.PowerLossTornPage},
	}

	for _, m := range modes {
		t.Run("CrashBeforeSync/"+m.name, func(t *testing.T) {
			fs := newAlignedSimFS(401)
			st := openTestStore(t, fs, nil, 32*PageSize, nil)
			ref1, err := st.Append(1, 1, 0, nil, []byte("durable-first"))
			if err != nil {
				t.Fatalf("Append 1: %v", err)
			}
			if err := st.Sync(1); err != nil {
				t.Fatalf("Sync 1: %v", err)
			}
			// Append and flush WITHOUT Sync, then crash.
			ref2, err := st.Append(1, 2, 0, nil, bytes.Repeat([]byte("u"), 3000))
			if err != nil {
				t.Fatalf("Append 2: %v", err)
			}
			if err := st.Flush(1); err != nil {
				t.Fatalf("Flush 2: %v", err)
			}

			// Abrupt crash (do not Close cleanly).
			fs.Crash(m.mode)

			st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
			defer st2.Close()

			// Record 1 MUST survive intact under every power-loss mode.
			got1, err := st2.ReadPayload(context.Background(), 0, ref1)
			if err != nil || string(got1) != "durable-first" {
				t.Fatalf("durable record 1 lost/corrupt: %q err=%v", got1, err)
			}
			// Record 2 either disappeared cleanly (ErrOffsetOutOfRange) or survived intact (under ReorderSubset).
			got2, err := st2.ReadPayload(context.Background(), 0, ref2)
			if err == nil {
				if !bytes.Equal(got2, bytes.Repeat([]byte("u"), 3000)) {
					t.Fatalf("unsynced record 2 returned corrupt bytes")
				}
			} else if !errors.Is(err, ErrOffsetOutOfRange) {
				t.Fatalf("unexpected error reading unsynced rec2: %v", err)
			}
		})

		t.Run("CrashAfterSyncBeforeSeal/"+m.name, func(t *testing.T) {
			fs := newAlignedSimFS(402)
			st := openTestStore(t, fs, nil, 32*PageSize, nil)
			var refs []PayloadRef
			for i := 0; i < 6; i++ {
				r, err := st.Append(1, uint64(10+i), 0, nil, []byte(fmt.Sprintf("synced-%d", i)))
				if err != nil {
					t.Fatalf("Append %d: %v", i, err)
				}
				refs = append(refs, r)
			}
			if err := st.Sync(1); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			fs.Crash(m.mode)

			st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
			defer st2.Close()
			for i, r := range refs {
				got, err := st2.ReadPayload(context.Background(), 0, r)
				if err != nil || string(got) != fmt.Sprintf("synced-%d", i) {
					t.Fatalf("synced record %d failed after crash: %q err=%v", i, got, err)
				}
			}
		})

		t.Run("CrashMidSeal/"+m.name, func(t *testing.T) {
			fs := newAlignedSimFS(403)
			st := openTestStore(t, fs, nil, 32*PageSize, nil)
			ref1, err := st.Append(1, 30, 0, nil, bytes.Repeat([]byte("S"), 1500))
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			if err := st.Sync(1); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			// Inject sync error on the 2nd Fdatasync inside Seal (after data sync, during footer sync)
			// so the footer page is written to live state but not fdatasynced before power loss.
			fs.InjectSyncError(nil, 0)
			// First Fdatasync (data) succeeds; write footer; fail second Fdatasync -> crash!
			wfs := &failNthSyncFS{FileStore: fs, failOn: 2}
			st.fs = wfs
			st.fdCache.evictAndWait(segmentFileName(ref1.SegmentID))
			st.fdCache.fs = wfs

			_, _, sealErr := st.Seal(1)
			if sealErr == nil {
				t.Fatalf("expected injected error mid-seal")
			}

			fs.Crash(m.mode)

			st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
			defer st2.Close()
			got, err := st2.ReadPayload(context.Background(), 0, ref1)
			if err != nil || !bytes.Equal(got, bytes.Repeat([]byte("S"), 1500)) {
				t.Fatalf("record lost after mid-seal crash (%s): err=%v", m.name, err)
			}
		})

		t.Run("CrashMidInstall/"+m.name, func(t *testing.T) {
			fs := newAlignedSimFS(404)
			st := openTestStore(t, fs, nil, 16*PageSize, nil)
			if _, err := st.Append(1, 1, 0, nil, []byte("old-data")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if _, _, err := st.Seal(1); err != nil {
				t.Fatalf("Seal: %v", err)
			}
			if err := st.BeginInstall(); err != nil {
				t.Fatalf("BeginInstall: %v", err)
			}
			// Crash before CommitInstall!
			fs.Crash(m.mode)

			_, err := Open(Config{
				FS:                 fs,
				IOPoolSyncMode:     true,
				SegmentTargetBytes: 16 * PageSize,
			})
			if !errors.Is(err, ErrNeedsCatchup) {
				t.Fatalf("expected ErrNeedsCatchup after mid-install crash (%s), got %v", m.name, err)
			}
		})

		t.Run("CrashMidRelocation/"+m.name, func(t *testing.T) {
			fs := newAlignedSimFS(405)
			st := openTestStore(t, fs, nil, 16*PageSize, nil)
			ref, err := st.Append(1, 70, 0, []byte("k"), []byte("relocate-me"))
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			info, _, err := st.Seal(1)
			if err != nil {
				t.Fatalf("Seal: %v", err)
			}
			h, err := st.BeginRelocate(info.SegmentID)
			if err != nil {
				t.Fatalf("BeginRelocate: %v", err)
			}
			var seen int
			if err := h.ForEachRecord(func(r PayloadRef, seq uint64, meta, payload []byte) error {
				seen++
				return nil
			}); err != nil {
				t.Fatalf("ForEachRecord: %v", err)
			}
			if seen != 1 {
				t.Fatalf("expected 1 record in relocation scan, got %d", seen)
			}
			// Crash before CommitRelocate!
			fs.Crash(m.mode)

			st2 := openTestStore(t, fs, nil, 16*PageSize, nil)
			defer st2.Close()
			got, err := st2.ReadPayload(context.Background(), 0, ref)
			if err != nil || string(got) != "relocate-me" {
				t.Fatalf("relocating segment lost after crash: %q err=%v", got, err)
			}
		})

		t.Run("CrashMidRecycle/"+m.name, func(t *testing.T) {
			fs := newAlignedSimFS(406)
			st := openTestStore(t, fs, nil, 16*PageSize, nil)
			ref, err := st.Append(1, 80, 0, nil, []byte("recycle-me"))
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			info, _, err := st.Seal(1)
			if err != nil {
				t.Fatalf("Seal: %v", err)
			}
			// Fail SyncDir during physical delete so fs.Remove happened without SyncDir.
			fs.InjectSyncError(sim.ErrInjectedIO, 1)
			_, err = st.MarkEligibleForRecycle(info.SegmentID)
			if !errors.Is(err, ErrColdHalted) {
				t.Fatalf("expected ErrColdHalted on SyncDir failure during recycle, got %v", err)
			}
			fs.ClearFaults()
			fs.Crash(m.mode)

			// Reopen must recover cleanly (segment still present since Remove wasn't SyncDired).
			st2 := openTestStore(t, fs, nil, 16*PageSize, nil)
			defer st2.Close()
			got, err := st2.ReadPayload(context.Background(), 0, ref)
			if err != nil || string(got) != "recycle-me" {
				t.Fatalf("segment failed recovery after mid-recycle crash: %q err=%v", got, err)
			}
		})
	}
}

type failNthSyncFS struct {
	sys.FileStore
	count  atomic.Int32
	failOn int32
}

func (f *failNthSyncFS) Open(name string) (sys.File, error) {
	file, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &failNthSyncFile{File: file, parent: f}, nil
}

type failNthSyncFile struct {
	sys.File
	parent *failNthSyncFS
}

func (f *failNthSyncFile) Fdatasync() error {
	if f.parent.count.Add(1) == f.parent.failOn {
		return sim.ErrInjectedIO
	}
	return f.File.Fdatasync()
}

// 3. Refcounted pins & concurrent GC (-race).
func TestRefcountedPinsAndConcurrentGC(t *testing.T) {
	fs := newAlignedSimFS(501)
	st := openTestStore(t, fs, nil, 16*PageSize, nil)
	defer st.Close()

	ref, err := st.Append(1, 10, 0, []byte("m"), []byte("pinned-payload"))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	info, _, err := st.Seal(1)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	segID := info.SegmentID

	// Acquire: 2 read pins + 1 snapshot pin + 1 move pin + 1 relocation pin.
	rp1, err := st.AcquireReadPin(segID)
	if err != nil {
		t.Fatalf("AcquireReadPin 1: %v", err)
	}
	rp2, err := st.AcquireReadPin(segID)
	if err != nil {
		t.Fatalf("AcquireReadPin 2: %v", err)
	}
	sp, err := st.BeginPinSnapshot()
	if err != nil {
		t.Fatalf("BeginPinSnapshot: %v", err)
	}
	mp, err := st.BeginMovePin([]uint64{segID})
	if err != nil {
		t.Fatalf("BeginMovePin: %v", err)
	}
	reloc, err := st.BeginRelocate(segID)
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}
	// Duplicate BeginRelocate on same segment must be rejected.
	if _, err := st.BeginRelocate(segID); !errors.Is(err, ErrSegmentRelocating) {
		t.Fatalf("expected ErrSegmentRelocating, got %v", err)
	}

	checkExists := func(wantRead, wantSnap, wantMove, wantReloc int32) {
		t.Helper()
		si, ok := st.SegmentInfo(segID)
		if !ok {
			t.Fatalf("segment %d unexpectedly deleted", segID)
		}
		if si.ReadPins != wantRead || si.SnapPins != wantSnap || si.MovePins != wantMove || si.RelocPins != wantReloc {
			t.Fatalf("pins mismatch: got (%d,%d,%d,%d) want (%d,%d,%d,%d)",
				si.ReadPins, si.SnapPins, si.MovePins, si.RelocPins,
				wantRead, wantSnap, wantMove, wantReloc)
		}
		deleted, err := st.RecycleSegment(segID)
		if err != nil || deleted {
			t.Fatalf("RecycleSegment while pinned: deleted=%v err=%v", deleted, err)
		}
	}

	checkExists(2, 1, 1, 1)

	// CommitRelocate marks eligible and drops relocPins to 0, but other pins remain.
	if err := st.CommitRelocate(reloc); err != nil {
		t.Fatalf("CommitRelocate: %v", err)
	}
	checkExists(2, 1, 1, 0)

	// Releasing 1 of 2 read pins MUST NOT allow recycle.
	rp1.Release()
	rp1.Release() // idempotent
	checkExists(1, 1, 1, 0)

	// Release snapshot pin and move pin; 1 read pin still holds it alive.
	st.FinishPinSnapshot(sp)
	sp.Release() // idempotent
	checkExists(1, 0, 1, 0)

	mp.Release()
	mp.Release() // idempotent
	checkExists(1, 0, 0, 0)

	// Segment is still readable while the final read pin is held.
	got, err := st.ReadPayload(context.Background(), 0, ref)
	if err != nil || string(got) != "pinned-payload" {
		t.Fatalf("read under final pin failed: %q err=%v", got, err)
	}

	// Releasing the final read pin does not perform synchronous unlink/SyncDir
	// on the read path; RecycleEligible performs physical deletion off-path.
	syncDirBeforeRelease := fs.Stats().SyncDirCount
	rp2.Release()
	if fs.Stats().SyncDirCount != syncDirBeforeRelease {
		t.Fatalf("ReadPin.Release must not call SyncDir on the hot read path")
	}
	if _, ok := st.SegmentInfo(segID); !ok {
		t.Fatalf("segment %d should remain until RecycleEligible runs", segID)
	}
	if recycled, err := st.RecycleEligible(); err != nil || recycled != 1 {
		t.Fatalf("RecycleEligible after final ReadPin release: recycled=%d err=%v", recycled, err)
	}
	if _, ok := st.SegmentInfo(segID); ok {
		t.Fatalf("segment %d should be deleted after RecycleEligible", segID)
	}
	names, _ := fs.List()
	for _, n := range names {
		if n == segmentFileName(segID) {
			t.Fatalf("file %s still exists on disk after recycle", n)
		}
	}

	// Verify AbortRelocate does NOT mark segment eligible for recycle.
	ref2, err := st.Append(1, 20, 0, nil, []byte("stay-alive"))
	if err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	info2, _, err := st.Seal(1)
	if err != nil {
		t.Fatalf("Seal 2: %v", err)
	}
	h2, err := st.BeginRelocate(info2.SegmentID)
	if err != nil {
		t.Fatalf("BeginRelocate 2: %v", err)
	}
	h2.Abort()
	deleted, err := st.RecycleSegment(info2.SegmentID)
	if err != nil || deleted {
		t.Fatalf("aborted relocation should not be recyclable: deleted=%v err=%v", deleted, err)
	}
	if got2, err := st.ReadPayload(context.Background(), 0, ref2); err != nil || string(got2) != "stay-alive" {
		t.Fatalf("read after AbortRelocate failed: %q err=%v", got2, err)
	}
}

func TestConcurrentPinsAndGCSweepRace(t *testing.T) {
	fs := newAlignedSimFS(502)
	st := openTestStore(t, fs, nil, 16*PageSize, nil)
	defer st.Close()

	const numSegs = 12
	refs := make([]PayloadRef, numSegs)
	segIDs := make([]uint64, numSegs)
	for i := 0; i < numSegs; i++ {
		r, err := st.Append(1, uint64(i+1), 0, nil, []byte(fmt.Sprintf("payload-%d", i)))
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		info, _, err := st.Seal(1)
		if err != nil {
			t.Fatalf("Seal %d: %v", i, err)
		}
		refs[i] = r
		segIDs[i] = info.SegmentID
	}

	var wg sync.WaitGroup
	// Concurrent readers acquiring pins and reading.
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				idx := (id + i) % numSegs
				rp, err := st.AcquireReadPin(segIDs[idx])
				if err != nil {
					if errors.Is(err, ErrSegmentNotFound) {
						continue
					}
					t.Errorf("AcquireReadPin: %v", err)
					return
				}
				got, err := st.ReadPayload(context.Background(), uint64(id), refs[idx])
				rp.Release()
				if err != nil {
					t.Errorf("ReadPayload under pin: %v", err)
					return
				}
				if string(got) != fmt.Sprintf("payload-%d", idx) {
					t.Errorf("payload mismatch")
					return
				}
			}
		}(g)
	}

	// Concurrent snapshot & move pinners.
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				sp, err := st.BeginPinSnapshot()
				if err != nil {
					t.Errorf("BeginPinSnapshot: %v", err)
					return
				}
				mp, err := st.PinAllDurableForMove()
				if err != nil {
					sp.Release()
					t.Errorf("PinAllDurableForMove: %v", err)
					return
				}
				mp.Release()
				sp.Release()
			}
		}()
	}

	// Concurrent GC marking segments eligible and sweeping.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, id := range segIDs {
			_, _ = st.MarkEligibleForRecycle(id)
			_, _ = st.RecycleEligible()
		}
	}()

	wg.Wait()
	if _, err := st.RecycleEligible(); err != nil {
		t.Fatalf("final RecycleEligible: %v", err)
	}
	if rem := st.ListSegments(); len(rem) != 0 {
		t.Fatalf("expected 0 remaining segments after all pins dropped, got %d", len(rem))
	}
}

// 4. Resumable chunked segment transfer & full install lifecycle.
func TestResumableChunkedSegmentTransferAndInstall(t *testing.T) {
	srcFS := newAlignedSimFS(601)
	dstFS := newAlignedSimFS(602)

	src := openTestStore(t, srcFS, nil, 16*PageSize, nil)
	defer src.Close()
	dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)

	var refs []PayloadRef
	for i := 0; i < 12; i++ {
		r, err := src.Append(1, uint64(100+i), uint32(i), []byte("meta"), bytes.Repeat([]byte{byte('a' + i)}, 1500))
		if err != nil {
			t.Fatalf("src Append %d: %v", i, err)
		}
		refs = append(refs, r)
	}
	if _, _, err := src.Seal(1); err != nil {
		t.Fatalf("src Seal: %v", err)
	}

	mp, err := src.PinAllDurableForMove()
	if err != nil {
		t.Fatalf("PinAllDurableForMove: %v", err)
	}
	manifest := mp.Manifest()
	if len(manifest) == 0 {
		t.Fatalf("expected non-empty move manifest")
	}

	// Mark source segments eligible for recycle while MovePin is held; they must NOT delete yet.
	for _, m := range manifest {
		deleted, err := src.MarkEligibleForRecycle(m.SegmentID)
		if err != nil || deleted {
			t.Fatalf("segment %d deleted while MovePin held: deleted=%v err=%v", m.SegmentID, deleted, err)
		}
	}

	// BeginInstall on dst, then stream each segment with non-aligned chunk sizes,
	// pausing mid-stream to exercise Sync + ResumeImportSegmentWriter + overlap idempotency.
	if err := dst.BeginInstall(); err != nil {
		t.Fatalf("dst BeginInstall: %v", err)
	}
	// Normal Append must be rejected while installing.
	if _, err := dst.Append(1, 1, 0, nil, []byte("blocked")); !errors.Is(err, ErrInstallInProgress) {
		t.Fatalf("expected ErrInstallInProgress, got %v", err)
	}

	for _, m := range manifest {
		// First test corrupt chunk rejection: flip 1 byte and verify Finalize rejects cleanly.
		badW, err := dst.NewImportSegmentWriter(m.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter corrupt test: %v", err)
		}
		var off int64
		for {
			chunk, eof, err := src.ReadSegmentChunk(m.SegmentID, off, 5000)
			if err != nil {
				t.Fatalf("ReadSegmentChunk: %v", err)
			}
			if off == 0 && len(chunk) > 100 {
				chunk[100] ^= 0xFF // corrupt header/crc
			}
			if err := badW.WriteChunk(off, chunk); err != nil {
				t.Fatalf("WriteChunk corrupt: %v", err)
			}
			off += int64(len(chunk))
			if eof {
				break
			}
		}
		if _, err := badW.Finalize(); !errors.Is(err, ErrCorruptSegment) {
			t.Fatalf("expected ErrCorruptSegment on corrupted import, got %v", err)
		}
		if dst.HaltedErr() != nil {
			t.Fatalf("corrupt network chunk must not halt target store: %v", dst.HaltedErr())
		}

		// Now perform a genuine resumable transfer with non-aligned chunks (3000 B, then resume).
		w1, err := dst.NewImportSegmentWriter(m.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter: %v", err)
		}
		// Stream first ~6000 bytes (crosses 1 full 4 KiB page + partial buffer), then Sync & drop w1.
		c1, _, err := src.ReadSegmentChunk(m.SegmentID, 0, 3000)
		if err != nil {
			t.Fatalf("ReadSegmentChunk c1: %v", err)
		}
		if err := w1.WriteChunk(0, c1); err != nil {
			t.Fatalf("WriteChunk c1: %v", err)
		}
		c2, _, err := src.ReadSegmentChunk(m.SegmentID, 3000, 3000)
		if err != nil {
			t.Fatalf("ReadSegmentChunk c2: %v", err)
		}
		if err := w1.WriteChunk(3000, c2); err != nil {
			t.Fatalf("WriteChunk c2: %v", err)
		}
		if err := w1.Sync(); err != nil {
			t.Fatalf("w1 Sync: %v", err)
		}
		// Close writer without removing temp file to simulate a resumable disconnect.
		if err := w1.Close(); err != nil {
			t.Fatalf("w1 Close: %v", err)
		}

		// Resume from durable aligned offset on temp file!
		w2, err := dst.ResumeImportSegmentWriter(m.SegmentID)
		if err != nil {
			t.Fatalf("ResumeImportSegmentWriter: %v", err)
		}
		if w2.Offset() != PageSize {
			t.Fatalf("expected resumed aligned offset %d, got %d", PageSize, w2.Offset())
		}
		// Send an overlapping chunk (starting before w2.Offset()) to verify idempotent overlap handling.
		overlapChunk, eof, err := src.ReadSegmentChunk(m.SegmentID, 2000, 5500)
		if err != nil {
			t.Fatalf("ReadSegmentChunk overlap: %v", err)
		}
		if err := w2.WriteChunk(2000, overlapChunk); err != nil {
			t.Fatalf("WriteChunk overlap: %v", err)
		}
		// Gap must be rejected.
		if err := w2.WriteChunk(w2.Offset()+100, []byte("gap")); !errors.Is(err, ErrOffsetOutOfRange) {
			t.Fatalf("expected ErrOffsetOutOfRange on gap, got %v", err)
		}
		for !eof {
			curOff := w2.Offset()
			chunk, done, err := src.ReadSegmentChunk(m.SegmentID, curOff, 4500)
			if err != nil {
				t.Fatalf("ReadSegmentChunk resume: %v", err)
			}
			if err := w2.WriteChunk(curOff, chunk); err != nil {
				t.Fatalf("WriteChunk resume: %v", err)
			}
			eof = done
		}
		gotInfo, err := w2.Finalize()
		if err != nil {
			t.Fatalf("Finalize seg %d: %v", m.SegmentID, err)
		}
		if gotInfo.FullFileCRC32C != m.FullFileCRC32C || gotInfo.FileSize != m.FileSize || !gotInfo.Sealed {
			t.Fatalf("imported info mismatch: got=%+v want manifest=%+v", gotInfo, m)
		}
	}

	if err := dst.CommitInstall(); err != nil {
		t.Fatalf("CommitInstall: %v", err)
	}
	if err := dst.Close(); err != nil {
		t.Fatalf("dst Close: %v", err)
	}

	// Reopen dst cleanly and verify all records.
	dst2 := openTestStore(t, dstFS, nil, 16*PageSize, nil)
	defer dst2.Close()
	for i, r := range refs {
		got, err := dst2.ReadPayload(context.Background(), 0, r)
		if err != nil || !bytes.Equal(got, bytes.Repeat([]byte{byte('a' + i)}, 1500)) {
			t.Fatalf("dst reopened record %d mismatch: err=%v", i, err)
		}
	}

	// Releasing MovePin on src unpins and physically deletes all eligible source segments.
	mp.Release()
	if rem := src.ListSegments(); len(rem) != 0 {
		t.Fatalf("expected 0 segments remaining on src after MovePin.Release, got %d", len(rem))
	}
}

// 5. Seal-by-age & WAL reclaim lag with sim.SimClock.
func TestSealByAgeAndWALReclaimLag(t *testing.T) {
	fs := newAlignedSimFS(701)
	clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	st := openTestStore(t, fs, clk, 32*PageSize, nil)
	defer st.Close()

	if floor := st.WALReclaimFloor(); floor != 0 {
		t.Fatalf("empty store floor = %d, want 0", floor)
	}
	if lag := st.WALReclaimLag(500); lag != 0 {
		t.Fatalf("empty store lag = %d, want 0", lag)
	}

	// Sparse append on stream 1 at t=0 (WALSeq=100).
	if _, err := st.Append(1, 100, 0, nil, []byte("sparse-1")); err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	if floor := st.WALReclaimFloor(); floor != 100 {
		t.Fatalf("floor = %d, want 100", floor)
	}
	if lag := st.WALReclaimLag(500); lag != 400 {
		t.Fatalf("lag = %d, want 400", lag)
	}
	// Flush does not release WALReclaimFloor, while page-padded Sync releases it
	// without sealing the active segment.
	if err := st.Flush(1); err != nil {
		t.Fatalf("Flush 1: %v", err)
	}
	if floor := st.WALReclaimFloor(); floor != 100 {
		t.Fatalf("floor after Flush = %d, want 100", floor)
	}
	if err := st.Sync(1); err != nil {
		t.Fatalf("Sync 1: %v", err)
	}
	if floor := st.WALReclaimFloor(); floor != 0 {
		t.Fatalf("floor after Sync = %d, want 0", floor)
	}
	segs := st.ListSegments()
	if len(segs) != 1 || segs[0].Sealed {
		t.Fatalf("expected 1 open active segment after Sync, got %+v", segs)
	}

	// Subsequent unsynced append on stream 1 pins WALReclaimFloor again on the same segment.
	ref1b, err := st.Append(1, 150, 0, nil, []byte("sparse-1b"))
	if err != nil {
		t.Fatalf("Append 1b: %v", err)
	}
	if ref1b.SegmentID != segs[0].SegmentID {
		t.Fatalf("expected append after Sync to stay in segment %d, got %d", segs[0].SegmentID, ref1b.SegmentID)
	}
	if floor := st.WALReclaimFloor(); floor != 150 {
		t.Fatalf("floor after second append = %d, want 150", floor)
	}

	// Advance 5s and append on stream 2 (WALSeq=250).
	clk.Advance(5 * time.Second)
	if _, err := st.Append(2, 250, 0, nil, []byte("sparse-2")); err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	if floor := st.WALReclaimFloor(); floor != 150 {
		t.Fatalf("floor = %d, want 150", floor)
	}

	// Advance 6s (stream 1 age=11s >= 10s, stream 2 age=6s < 10s).
	clk.Advance(6 * time.Second)
	sealed, err := st.SealIdleOlderThan(10 * time.Second)
	if err != nil {
		t.Fatalf("SealIdleOlderThan 1: %v", err)
	}
	if sealed != 1 {
		t.Fatalf("sealed = %d, want 1", sealed)
	}
	if floor := st.WALReclaimFloor(); floor != 250 {
		t.Fatalf("floor after sealing stream 1 = %d, want 250", floor)
	}
	if lag := st.WALReclaimLag(500); lag != 250 {
		t.Fatalf("lag after sealing stream 1 = %d, want 250", lag)
	}

	// Advance 5s (stream 2 age=11s >= 10s).
	clk.Advance(5 * time.Second)
	sealed, err = st.SealIdleOlderThan(10 * time.Second)
	if err != nil {
		t.Fatalf("SealIdleOlderThan 2: %v", err)
	}
	if sealed != 1 {
		t.Fatalf("sealed = %d, want 1", sealed)
	}
	if floor := st.WALReclaimFloor(); floor != 0 {
		t.Fatalf("floor after sealing all = %d, want 0", floor)
	}
	if lag := st.WALReclaimLag(500); lag != 0 {
		t.Fatalf("lag after sealing all = %d, want 0", lag)
	}
}

func TestMonotonicNextSegIDAndLocationBoundRecordCRC(t *testing.T) {
	fs := newAlignedSimFS(1801)
	st := openTestStore(t, fs, nil, 16*PageSize, nil)

	ref1, err := st.Append(1, 10, 0, []byte("m1"), []byte("payload-one"))
	if err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	info1, _, err := st.Seal(1)
	if err != nil {
		t.Fatalf("Seal 1: %v", err)
	}
	nextAfter1 := st.NextSegID()
	if nextAfter1 <= info1.SegmentID {
		t.Fatalf("NextSegID() = %d, want > %d", nextAfter1, info1.SegmentID)
	}

	// Copy raw record bytes from segment 1 into a forged verify check at a different
	// SegmentID and a different Offset -> location-bound CRC must reject both!
	rawSeg1, _, err := st.ReadSegmentChunk(info1.SegmentID, int64(ref1.Offset), int(ref1.Length))
	if err != nil {
		t.Fatalf("ReadSegmentChunk: %v", err)
	}
	if _, err := decodeAndVerifyRecord(rawSeg1, info1.SegmentID+1, ref1.Offset); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("expected ErrCorruptRecord for wrong SegmentID, got %v", err)
	}
	if _, err := decodeAndVerifyRecord(rawSeg1, info1.SegmentID, ref1.Offset+64); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("expected ErrCorruptRecord for wrong Offset, got %v", err)
	}
	if _, _, _, _, _, err := VerifyRecordView(rawSeg1, info1.SegmentID+1, ref1.Offset); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("expected VerifyRecordView ErrCorruptRecord for wrong SegmentID, got %v", err)
	}

	// Recycle all segments, then BeginInstall + CommitInstall: NextSegID must never reset to 1.
	if deleted, err := st.MarkEligibleForRecycle(info1.SegmentID); err != nil || !deleted {
		t.Fatalf("MarkEligibleForRecycle: deleted=%v err=%v", deleted, err)
	}
	if err := st.BeginInstall(); err != nil {
		t.Fatalf("BeginInstall: %v", err)
	}
	if err := st.CommitInstall(); err != nil {
		t.Fatalf("CommitInstall: %v", err)
	}
	if got := st.NextSegID(); got < nextAfter1 {
		t.Fatalf("BeginInstall regressed NextSegID from %d to %d", nextAfter1, got)
	}
	refAfterInstall, err := st.Append(1, 20, 0, []byte("m2"), []byte("after-install"))
	if err != nil {
		t.Fatalf("Append after install: %v", err)
	}
	if refAfterInstall.SegmentID < nextAfter1 {
		t.Fatalf("allocated SegmentID %d < %d after BeginInstall", refAfterInstall.SegmentID, nextAfter1)
	}
	info2, _, err := st.Seal(1)
	if err != nil {
		t.Fatalf("Seal 2: %v", err)
	}
	persistedNext := st.NextSegID()
	if deleted, err := st.MarkEligibleForRecycle(info2.SegmentID); err != nil || !deleted {
		t.Fatalf("MarkEligibleForRecycle 2: deleted=%v err=%v", deleted, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen with MinNextSegID after all segments were deleted -> strictly monotonic allocation.
	st2, err := Open(Config{
		FS:                 fs,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 16 * PageSize,
		MinNextSegID:       persistedNext,
	})
	if err != nil {
		t.Fatalf("Open with MinNextSegID: %v", err)
	}
	defer st2.Close()

	ref3, err := st2.Append(1, 30, 0, []byte("m3"), []byte("after-restart"))
	if err != nil {
		t.Fatalf("Append 3: %v", err)
	}
	if ref3.SegmentID < persistedNext {
		t.Fatalf("reopened SegmentID %d < persistedNext %d", ref3.SegmentID, persistedNext)
	}

	// Verify fast O(1) Open on a multi-page sealed segment reads only header + footer pages.
	if _, err := st2.Append(1, 31, 0, nil, bytes.Repeat([]byte("F"), 8*PageSize)); err != nil {
		t.Fatalf("Append large: %v", err)
	}
	largeInfo, _, err := st2.Seal(1)
	if err != nil {
		t.Fatalf("Seal large: %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}

	ioPool := sys.NewIOPool(0, true)
	defer ioPool.Close()
	readsBefore := ioPool.PreadCount()
	st3, err := Open(Config{
		FS:                 fs,
		IOPool:             ioPool,
		SegmentTargetBytes: 16 * PageSize,
		MinNextSegID:       largeInfo.SegmentID + 1,
	})
	if err != nil {
		t.Fatalf("Open fast-open: %v", err)
	}
	defer st3.Close()
	readsDelta := ioPool.PreadCount() - readsBefore
	if readsDelta != 2 {
		t.Fatalf("fast Open on sealed segment performed %d Preads, want 2 (header + footer only)", readsDelta)
	}
	if err := st3.VerifySegment(largeInfo.SegmentID); err != nil {
		t.Fatalf("VerifySegment on healthy segment: %v", err)
	}
}

func TestSyncPagePaddedCrashMatrix(t *testing.T) {
	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"DropAll", sim.PowerLossDropAll},
		{"ReorderSubset", sim.PowerLossReorderSubset},
		{"TornPage", sim.PowerLossTornPage},
	}

	// Payload lengths chosen to exercise all page-end padding cases after RecordHeaderSize (32) + len(meta) (4):
	// - 500 bytes (normal PadMagic tail)
	// - 4096-36-3 = 4057 bytes (3 bytes left < 4 -> zero pad)
	// - 4096-36-2 = 4058 bytes (2 bytes left < 4 -> zero pad)
	// - 4096-36-1 = 4059 bytes (1 byte left < 4 -> zero pad)
	// - 4096-36   = 4060 bytes (exact page boundary -> 0 pad bytes)
	// - 4096-36-4 = 4056 bytes (exact 4-byte PadMagic with 0 trailing zeros)
	// - 5500 bytes (multi-page record + PadMagic tail)
	payloadSizes := []int{500, 4057, 4058, 4059, 4060, 4056, 5500, 128}

	for _, m := range modes {
		for seedIdx, seed := range []uint64{1701, 1702, 1703} {
			name := fmt.Sprintf("%s/seed-%d", m.name, seedIdx)
			t.Run(name, func(t *testing.T) {
				fs := newAlignedSimFS(seed)
				st := openTestStore(t, fs, nil, 64*PageSize, nil)

				type savedRec struct {
					ref     PayloadRef
					walSeq  uint64
					meta    []byte
					payload []byte
				}
				var synced []savedRec
				var firstSegID uint64

				for i, sz := range payloadSizes {
					seq := uint64(100 + i)
					meta := []byte(fmt.Sprintf("m%03d", i))
					payload := bytes.Repeat([]byte{byte('a' + (i % 26))}, sz)
					ref, err := st.Append(1, seq, uint32(i), meta, payload)
					if err != nil {
						t.Fatalf("Append %d: %v", i, err)
					}
					if i == 0 {
						firstSegID = ref.SegmentID
					} else if ref.SegmentID != firstSegID {
						t.Fatalf("cycle %d created new segment %d, want single active segment %d", i, ref.SegmentID, firstSegID)
					}
					if floor := st.WALReclaimFloor(); floor != seq {
						t.Fatalf("cycle %d WALReclaimFloor before Sync = %d, want %d", i, floor, seq)
					}
					if err := st.SyncAll(); err != nil {
						t.Fatalf("SyncAll %d: %v", i, err)
					}
					if floor := st.WALReclaimFloor(); floor != 0 {
						t.Fatalf("cycle %d WALReclaimFloor after SyncAll = %d, want 0", i, floor)
					}
					info, ok := st.SegmentInfo(firstSegID)
					if !ok || info.Sealed {
						t.Fatalf("cycle %d expected open unsealed segment %d, got ok=%v info=%+v", i, firstSegID, ok, info)
					}
					synced = append(synced, savedRec{ref: ref, walSeq: seq, meta: meta, payload: payload})

					// Verify ReadRecord and ReadRangeInto work on synced records in open active segment.
					got, err := st.ReadRecord(context.Background(), 0, ref)
					if err != nil || !bytes.Equal(got.Payload, payload) || !bytes.Equal(got.Meta, meta) {
						t.Fatalf("live active ReadRecord %d failed: err=%v", i, err)
					}
				}

				// Trailing unsynced Append + Flush (without Sync) before abrupt power loss.
				unsyncedPayload := bytes.Repeat([]byte("U"), 3300)
				unsyncedRef, err := st.Append(1, 999, 0, []byte("u999"), unsyncedPayload)
				if err != nil {
					t.Fatalf("unsynced Append: %v", err)
				}
				if err := st.Flush(1); err != nil {
					t.Fatalf("unsynced Flush: %v", err)
				}
				if floor := st.WALReclaimFloor(); floor != 999 {
					t.Fatalf("WALReclaimFloor with unsynced tail = %d, want 999", floor)
				}

				// Crash abruptly without Close.
				fs.Crash(m.mode)

				st2 := openTestStore(t, fs, nil, 64*PageSize, nil)
				// Every synced record must recover 100% intact.
				for i, rec := range synced {
					got, err := st2.ReadRecord(context.Background(), 0, rec.ref)
					if err != nil {
						t.Fatalf("recovered ReadRecord %d (off=%d len=%d): %v", i, rec.ref.Offset, rec.ref.Length, err)
					}
					if got.WALSeq != rec.walSeq || !bytes.Equal(got.Meta, rec.meta) || !bytes.Equal(got.Payload, rec.payload) {
						t.Fatalf("recovered record %d content mismatch", i)
					}
				}
				// Unsynced tail either survived intact (ReorderSubset) or was cleanly truncated away.
				unsyncedSurvived := false
				if gotU, err := st2.ReadRecord(context.Background(), 0, unsyncedRef); err == nil {
					if !bytes.Equal(gotU.Payload, unsyncedPayload) {
						t.Fatalf("unsynced record returned corrupt payload")
					}
					unsyncedSurvived = true
				} else if !errors.Is(err, ErrOffsetOutOfRange) {
					t.Fatalf("unexpected error reading unsynced record: %v", err)
				}

				// Append one post-recovery record, Sync, then Seal, and verify FullFileCRC32C
				// on reopen plus ForEachRecord iteration across all page-pad boundaries.
				postPayload := []byte("post-recovery-payload")
				postMeta := []byte("post")
				postRef, err := st2.Append(1, 1000, 0, postMeta, postPayload)
				if err != nil {
					t.Fatalf("post-recovery Append: %v", err)
				}
				if err := st2.Sync(1); err != nil {
					t.Fatalf("post-recovery Sync: %v", err)
				}
				sealInfo, sealed, err := st2.Seal(1)
				if err != nil || !sealed {
					t.Fatalf("post-recovery Seal: sealed=%v err=%v", sealed, err)
				}
				if err := st2.Close(); err != nil {
					t.Fatalf("st2 Close: %v", err)
				}

				// Reopen sealed segment to verify FullFileCRC32C across all page-padded pages.
				st3 := openTestStore(t, fs, nil, 64*PageSize, nil)
				defer st3.Close()

				expected := append([]savedRec(nil), synced...)
				if unsyncedSurvived {
					expected = append(expected, savedRec{ref: unsyncedRef, walSeq: 999, meta: []byte("u999"), payload: unsyncedPayload})
				}
				expected = append(expected, savedRec{ref: postRef, walSeq: 1000, meta: postMeta, payload: postPayload})

				h, err := st3.BeginRelocate(sealInfo.SegmentID)
				if err != nil {
					t.Fatalf("BeginRelocate: %v", err)
				}
				defer h.Abort()

				var iterated []savedRec
				if err := h.ForEachRecord(func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
					iterated = append(iterated, savedRec{
						ref:     ref,
						walSeq:  walSeq,
						meta:    append([]byte(nil), meta...),
						payload: append([]byte(nil), payload...),
					})
					return nil
				}); err != nil {
					t.Fatalf("ForEachRecord across page-pad boundaries: %v", err)
				}
				if len(iterated) != len(expected) {
					t.Fatalf("ForEachRecord count = %d, want %d", len(iterated), len(expected))
				}
				for i, want := range expected {
					got := iterated[i]
					if got.ref != want.ref || got.walSeq != want.walSeq || !bytes.Equal(got.meta, want.meta) || !bytes.Equal(got.payload, want.payload) {
						t.Fatalf("ForEachRecord[%d] mismatch: got ref=%+v seq=%d want ref=%+v seq=%d", i, got.ref, got.walSeq, want.ref, want.walSeq)
					}
				}
			})
		}
	}
}

// 8. Health latching, directory lock exclusivity, PageCacheAdviser, and OSFileStore smoke test.
func TestHealthLatchDirLockAndOSFileStore(t *testing.T) {
	t.Run("HealthLatchOnWriteAndSyncErrors", func(t *testing.T) {
		fs := newAlignedSimFS(801)
		st := openTestStore(t, fs, nil, 16*PageSize, nil)
		defer st.Close()

		fs.InjectWriteError(sim.ErrInjectedIO, 1)
		if _, err := st.Append(1, 1, 0, nil, []byte("fail")); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted on header write error, got %v", err)
		}
		fs.ClearFaults()
		// Subsequent mutating calls fail closed immediately.
		if _, err := st.Append(1, 2, 0, nil, []byte("after-halt")); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("expected latched ErrColdHalted on Append, got %v", err)
		}
		if err := st.SyncAll(); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("expected latched ErrColdHalted on SyncAll, got %v", err)
		}
		if _, err := st.SealAll(); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("expected latched ErrColdHalted on SealAll, got %v", err)
		}
	})

	t.Run("DirectoryLockExclusivity", func(t *testing.T) {
		fs := newAlignedSimFS(802)
		st1 := openTestStore(t, fs, nil, 16*PageSize, nil)
		defer st1.Close()

		_, err := Open(Config{
			FS:                 fs,
			IOPoolSyncMode:     true,
			SegmentTargetBytes: 16 * PageSize,
		})
		if !errors.Is(err, sys.ErrLocked) {
			t.Fatalf("expected sys.ErrLocked on second Open, got %v", err)
		}
	})

	t.Run("PageCacheAdviserInvoked", func(t *testing.T) {
		baseFS := newAlignedSimFS(803)
		advFS := &advisingFS{FileStore: baseFS}
		st := openTestStore(t, advFS, nil, 16*PageSize, nil)
		defer st.Close()

		ref, err := st.Append(1, 10, 0, nil, []byte("advise-me"))
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		info, _, err := st.Seal(1)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if advFS.adviseCalls.Load() < 1 {
			t.Fatalf("expected AdviseDontNeed called on Seal")
		}
		before := advFS.adviseCalls.Load()
		if _, _, err := st.ReadRangeInto(context.Background(), ref.SegmentID, uint64(ref.Offset), uint64(ref.Length), make([]byte, PageSize)); err != nil {
			t.Fatal(err)
		}
		if advFS.adviseCalls.Load() != before {
			t.Fatal("range read evicted a shared page")
		}
		if _, err := st.ReadPayload(context.Background(), 0, ref); err != nil {
			t.Fatalf("ReadPayload: %v", err)
		}
		if _, _, err := st.ReadSegmentChunk(info.SegmentID, 0, 4096); err != nil {
			t.Fatalf("ReadSegmentChunk: %v", err)
		}
		if advFS.adviseCalls.Load() < before+2 {
			t.Fatalf("expected AdviseDontNeed called on ReadPayload and ReadSegmentChunk")
		}
	})

	t.Run("OSFileStoreRoundTrip", func(t *testing.T) {
		dir := t.TempDir()
		ofs, err := sys.NewOSFileStore(dir)
		if err != nil {
			t.Fatalf("NewOSFileStore: %v", err)
		}
		st, err := Open(Config{
			FS:                 ofs,
			IOPoolWorkers:      2,
			SegmentTargetBytes: 16 * PageSize,
			MaxOpenFDs:         4,
		})
		if err != nil {
			t.Fatalf("Open OSFileStore: %v", err)
		}
		ref, err := st.Append(1, 42, 0, []byte("os-meta"), []byte("os-payload"))
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		if _, _, err := st.Seal(1); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		st2, err := Open(Config{
			FS:                 ofs,
			IOPoolWorkers:      2,
			SegmentTargetBytes: 16 * PageSize,
		})
		if err != nil {
			t.Fatalf("Reopen OSFileStore: %v", err)
		}
		defer st2.Close()
		rec, err := st2.ReadRecord(context.Background(), 0, ref)
		if err != nil || string(rec.Payload) != "os-payload" || string(rec.Meta) != "os-meta" || rec.WALSeq != 42 {
			t.Fatalf("OSFileStore reopened record mismatch: %+v err=%v", rec, err)
		}
		// Verify temp file cleanup on reopen.
		if err := os.WriteFile(dir+"/seg-999999.tmp", []byte("orphan"), 0o644); err != nil {
			t.Fatalf("write orphan tmp: %v", err)
		}
		_ = st2.Close()
		st3, err := Open(Config{FS: ofs, IOPoolSyncMode: true, SegmentTargetBytes: 16 * PageSize})
		if err != nil {
			t.Fatalf("Reopen after orphan tmp: %v", err)
		}
		defer st3.Close()
		if _, statErr := os.Stat(dir + "/seg-999999.tmp"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("orphan temp file was not cleaned up on Open: %v", statErr)
		}
	})
}

type advisingFS struct {
	sys.FileStore
	adviseCalls atomic.Int64
}

func (a *advisingFS) Open(name string) (sys.File, error) {
	f, err := a.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &advisingFile{File: f, parent: a}, nil
}

type advisingFile struct {
	sys.File
	parent *advisingFS
}

func (f *advisingFile) AdviseDontNeed(off, length int64) error {
	f.parent.adviseCalls.Add(1)
	return nil
}

// TestRecoverUnsealedMidPageTailPadsToPageBoundary verifies that recovering an
// unsealed segment whose last valid record ends mid-page writes PadMagic to the
// remainder of that page and advances writeOff to the next 4 KiB page boundary
// so subsequent appends never perform in-place RMW on a durable page.
func TestRecoverUnsealedMidPageTailPadsToPageBoundary(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(91))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Unix(1700000000, 0))

	st, err := Open(Config{
		FS:                 fs,
		Clock:              clk,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 16 * PageSize,
		FlushThreshold:     PageSize,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Record 1 (~4500 bytes) ends mid-page on page 2; Record 2 (~5000 bytes)
	// flushes page 2 (with Record 1 complete + partial Record 2) while leaving
	// Record 2's tail on page 3 unflushed in memory.
	p1 := make([]byte, 4500)
	for i := range p1 {
		p1[i] = byte(i*13 + 5)
	}
	ref1, err := st.Append(StreamKind(1), 10, 0, []byte("m1"), p1)
	if err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	p2 := make([]byte, 5000)
	for i := range p2 {
		p2[i] = byte(i*7 + 3)
	}
	if _, err := st.Append(StreamKind(1), 11, 0, []byte("m2"), p2); err != nil {
		t.Fatalf("Append 2: %v", err)
	}

	// Flush dirty pages + dir entry to durable storage on SimFS without Sync/Seal,
	// simulating an OS page-cache writeback of pages 1..2 before power loss (Record 2 torn).
	if rawFile, oerr := fs.Open(segmentFileName(ref1.SegmentID)); oerr == nil {
		_ = rawFile.Fdatasync()
		_ = rawFile.Close()
	}
	_ = fs.SyncDir()
	fs.Crash(sim.PowerLossDropAll)

	// Reopen without closing st (abrupt crash).
	st2, err := Open(Config{
		FS:                 fs,
		Clock:              clk,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 16 * PageSize,
		FlushThreshold:     PageSize,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer st2.Close()

	// Record 1 must survive intact.
	got1, err := st2.ReadRecord(context.Background(), 0, ref1)
	if err != nil {
		t.Fatalf("ReadRecord(ref1) after recovery: %v", err)
	}
	if !bytes.Equal(got1.Payload, p1) {
		t.Fatalf("ref1 payload mismatch after recovery")
	}

	// Subsequent Append into the recovered active segment must start on a fresh
	// 4 KiB page boundary (never RMW over ref1's tail page).
	p3 := []byte("post-recovery-aligned-record")
	ref3, err := st2.Append(StreamKind(1), 12, 0, []byte("m3"), p3)
	if err != nil {
		t.Fatalf("Append 3 after recovery: %v", err)
	}
	if ref3.SegmentID != ref1.SegmentID {
		t.Fatalf("expected Append 3 in recovered active segment %d, got %d", ref1.SegmentID, ref3.SegmentID)
	}
	if ref3.Offset%PageSize != 0 {
		t.Fatalf("Append 3 offset = %d, want 4 KiB page-aligned (no RMW on recovered tail page)", ref3.Offset)
	}

	// Seal must succeed with exact FullFileCRC32C and VerifySegment must pass.
	if _, _, err := st2.Seal(StreamKind(1)); err != nil {
		t.Fatalf("Seal after mid-page recovery + append: %v", err)
	}
	if err := st2.VerifySegment(ref1.SegmentID); err != nil {
		t.Fatalf("VerifySegment after mid-page recovery + seal: %v", err)
	}
	got3, err := st2.ReadRecord(context.Background(), 0, ref3)
	if err != nil || !bytes.Equal(got3.Payload, p3) {
		t.Fatalf("ReadRecord(ref3) after seal: got=%q err=%v", got3.Payload, err)
	}
}

func TestReadCountersByCaller(t *testing.T) {
	var claim, transfer, relocation ReadCounter
	st, err := Open(Config{
		FS: sim.NewSimFS(sim.NewRand(321)), IOPoolSyncMode: true,
		TransferReads: &transfer, RelocationReads: &relocation,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ref, err := st.Append(1, 10, 0, nil, []byte("read"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Seal(1); err != nil {
		t.Fatal(err)
	}
	ctx := WithRangeReadCounter(context.Background(), &claim)
	if _, _, err := st.ReadRangeInto(ctx, ref.SegmentID, uint64(ref.Offset), uint64(ref.Length), make([]byte, PageSize)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ReadSegmentChunkContext(ctx, ref.SegmentID, 0, PageSize); err != nil {
		t.Fatal(err)
	}
	h, err := st.BeginRelocate(ref.SegmentID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Abort()
	if err := h.ForEachRecordContext(ctx, 0, func(PayloadRef, uint64, []byte, []byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for name, counter := range map[string]*ReadCounter{"claim": &claim, "transfer": &transfer, "relocation": &relocation} {
		if counter.Calls.Load() != 1 || counter.Bytes.Load() < PageSize {
			t.Fatalf("%s got %d reads, %d bytes", name, counter.Calls.Load(), counter.Bytes.Load())
		}
	}
}

type gatingSyncFS struct {
	sys.FileStore
	mu          sync.Mutex
	gateNext    bool
	syncStarted chan struct{}
	releaseSync chan struct{}
}

func (g *gatingSyncFS) armNextSyncGate() (started <-chan struct{}, release chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := make(chan struct{}, 1)
	rel := make(chan struct{})
	g.gateNext = true
	g.syncStarted = st
	g.releaseSync = rel
	return st, rel
}

func (g *gatingSyncFS) Open(name string) (sys.File, error) {
	f, err := g.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &gatingSyncFile{File: f, parent: g}, nil
}

type gatingSyncFile struct {
	sys.File
	parent *gatingSyncFS
}

func (f *gatingSyncFile) Fdatasync() error {
	f.parent.mu.Lock()
	var started chan struct{}
	var release chan struct{}
	if f.parent.gateNext {
		f.parent.gateNext = false
		started = f.parent.syncStarted
		release = f.parent.releaseSync
	}
	f.parent.mu.Unlock()

	if started != nil {
		started <- struct{}{}
		<-release
	}
	return f.File.Fdatasync()
}

func TestSyncAllOffWriteMuConcurrentAppendAndWALFloor(t *testing.T) {
	t.Run("ConcurrentAppendsProceedAndKeepWALFloorPinned", func(t *testing.T) {
		simFS := newAlignedSimFS(9101)
		gfs := &gatingSyncFS{FileStore: simFS}
		st := openTestStore(t, gfs, nil, 32*PageSize, nil)
		defer st.Close()

		ref1, err := st.Append(1, 10, 0, []byte("m1"), bytes.Repeat([]byte("A"), 1200))
		if err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		if floor := st.WALReclaimFloor(); floor != 10 {
			t.Fatalf("WALReclaimFloor before SyncAll = %d, want 10", floor)
		}

		// Gate the Fdatasync inside SyncAll #1.
		syncStarted, releaseSync := gfs.armNextSyncGate()
		sync1Done := make(chan error, 1)
		go func() {
			sync1Done <- st.SyncAll()
		}()

		select {
		case <-syncStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for SyncAll Fdatasync to start")
		}

		// While SyncAll #1 is blocked in Fdatasync, concurrent Appends must NOT block on writeMu.
		appendDone := make(chan struct{})
		var ref2, ref3 PayloadRef
		var appendErr error
		go func() {
			defer close(appendDone)
			ref2, appendErr = st.Append(1, 20, 0, []byte("m2"), bytes.Repeat([]byte("B"), 1400))
			if appendErr != nil {
				return
			}
			ref3, appendErr = st.Append(2, 25, 0, []byte("m3"), bytes.Repeat([]byte("C"), 900))
		}()

		select {
		case <-appendDone:
		case <-time.After(5 * time.Second):
			close(releaseSync)
			t.Fatal("Append blocked while SyncAll was executing Fdatasync")
		}
		if appendErr != nil {
			close(releaseSync)
			t.Fatalf("concurrent Append failed: %v", appendErr)
		}

		// Verify concurrent appends are immediately readable and WAL floor is still 10.
		if got, err := st.ReadPayload(context.Background(), 0, ref2); err != nil || !bytes.Equal(got, bytes.Repeat([]byte("B"), 1400)) {
			close(releaseSync)
			t.Fatalf("ReadPayload ref2 while sync in-flight: err=%v len=%d", err, len(got))
		}
		if floor := st.WALReclaimFloor(); floor != 10 {
			close(releaseSync)
			t.Fatalf("WALReclaimFloor while SyncAll #1 in-flight = %d, want 10", floor)
		}

		// SyncAll #2 syncs ref2/ref3, gated separately.  it waits for SyncAll #1,
		// because the kernel reports a failed fsync to one of them only.
		sync2Started, releaseSync2 := gfs.armNextSyncGate()
		sync2Done := make(chan error, 1)
		go func() {
			sync2Done <- st.SyncAll()
		}()
		select {
		case <-sync2Started:
			close(releaseSync)
			close(releaseSync2)
			t.Fatal("two fsyncs of one segment ran at the same time")
		case <-time.After(50 * time.Millisecond):
		}

		// Release SyncAll #1 first. WALReclaimFloor MUST advance from 10 to 20 (never 0!).
		close(releaseSync)
		if err := <-sync1Done; err != nil {
			close(releaseSync2)
			t.Fatalf("SyncAll #1 failed: %v", err)
		}
		if floor := st.WALReclaimFloor(); floor != 20 {
			close(releaseSync2)
			t.Fatalf("WALReclaimFloor after SyncAll #1 with unsynced concurrent appends = %d, want 20", floor)
		}

		select {
		case <-sync2Started:
		case <-time.After(5 * time.Second):
			close(releaseSync2)
			t.Fatal("timed out waiting for SyncAll #2 Fdatasync to start")
		}

		// Release SyncAll #2; now all spans are synced and WALReclaimFloor drops to 0.
		close(releaseSync2)
		if err := <-sync2Done; err != nil {
			t.Fatalf("SyncAll #2 failed: %v", err)
		}
		if floor := st.WALReclaimFloor(); floor != 0 {
			t.Fatalf("WALReclaimFloor after SyncAll #2 = %d, want 0", floor)
		}

		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen and verify all three records survived cleanly.
		st2 := openTestStore(t, simFS, nil, 32*PageSize, nil)
		defer st2.Close()
		for i, tc := range []struct {
			ref  PayloadRef
			want []byte
		}{
			{ref1, bytes.Repeat([]byte("A"), 1200)},
			{ref2, bytes.Repeat([]byte("B"), 1400)},
			{ref3, bytes.Repeat([]byte("C"), 900)},
		} {
			got, err := st2.ReadPayload(context.Background(), 0, tc.ref)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("reopened record %d mismatch: err=%v len=%d", i, err, len(got))
			}
		}
	})

	t.Run("CrashAfterSync1WhileConcurrentAppendUnsynced", func(t *testing.T) {
		simFS := newAlignedSimFS(9102)
		gfs := &gatingSyncFS{FileStore: simFS}
		st := openTestStore(t, gfs, nil, 32*PageSize, nil)

		ref1, err := st.Append(1, 100, 0, []byte("m1"), bytes.Repeat([]byte("X"), 1500))
		if err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		syncStarted, releaseSync := gfs.armNextSyncGate()
		syncDone := make(chan error, 1)
		go func() {
			syncDone <- st.SyncAll()
		}()
		<-syncStarted

		// Concurrent append during off-lock Fdatasync.
		ref2, err := st.Append(1, 200, 0, []byte("m2"), bytes.Repeat([]byte("Y"), 1600))
		if err != nil {
			close(releaseSync)
			t.Fatalf("concurrent Append 2: %v", err)
		}
		close(releaseSync)
		if err := <-syncDone; err != nil {
			t.Fatalf("SyncAll: %v", err)
		}

		// WALReclaimFloor must remain pinned at 200 before crash.
		if floor := st.WALReclaimFloor(); floor != 200 {
			t.Fatalf("WALReclaimFloor = %d, want 200", floor)
		}

		// Simulate abrupt power loss dropping unsynced writes.
		simFS.Crash(sim.PowerLossDropAll)

		st2 := openTestStore(t, simFS, nil, 32*PageSize, nil)
		defer st2.Close()

		// Synced record 1 must survive 100% intact.
		got1, err := st2.ReadPayload(context.Background(), 0, ref1)
		if err != nil || !bytes.Equal(got1, bytes.Repeat([]byte("X"), 1500)) {
			t.Fatalf("synced record 1 lost after crash: err=%v", err)
		}
		// Unsynced record 2 was dropped cleanly (not torn/corrupt).
		if _, err := st2.ReadPayload(context.Background(), 0, ref2); !errors.Is(err, ErrOffsetOutOfRange) {
			t.Fatalf("expected ErrOffsetOutOfRange for dropped unsynced ref2, got %v", err)
		}
	})
}

type partialWriteENOSPCFS struct {
	sys.FileStore
	mu          sync.Mutex
	failCount   int
	failErr     error
	partialOnce bool
	truncErr    error
}

func (p *partialWriteENOSPCFS) Open(name string) (sys.File, error) {
	f, err := p.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &partialWriteENOSPCFile{File: f, parent: p}, nil
}

type partialWriteENOSPCFile struct {
	sys.File
	parent *partialWriteENOSPCFS
}

func (f *partialWriteENOSPCFile) Pwrite(b []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	fail := f.parent.failCount > 0
	ferr := f.parent.failErr
	partial := f.parent.partialOnce
	if fail {
		f.parent.failCount--
		f.parent.partialOnce = false
	}
	f.parent.mu.Unlock()

	if fail {
		if partial && len(b) > PageSize {
			n, err := f.File.Pwrite(b[:PageSize], off)
			if err != nil {
				return n, err
			}
			return n, ferr
		}
		return 0, ferr
	}
	return f.File.Pwrite(b, off)
}

func (f *partialWriteENOSPCFile) Truncate(size int64) error {
	f.parent.mu.Lock()
	terr := f.parent.truncErr
	f.parent.mu.Unlock()
	if terr != nil {
		return terr
	}
	return f.File.Truncate(size)
}

func TestENOSPCRecoverableWithoutHaltAndRecycleResume(t *testing.T) {
	t.Run("CapLimitFlushENOSPCAndRecycleRecovery", func(t *testing.T) {
		fs := newAlignedSimFS(9201)
		st := openTestStore(t, fs, nil, 8*PageSize, nil)

		// Write and seal 2 full segments (each 32 KiB -> 64 KiB total).
		var seg1Refs, seg2Refs []PayloadRef
		for i := 0; i < 5; i++ {
			r, err := st.Append(1, uint64(i+1), 0, []byte("m"), bytes.Repeat([]byte{byte('a' + i)}, 3500))
			if err != nil {
				t.Fatalf("Append seg1 %d: %v", i, err)
			}
			seg1Refs = append(seg1Refs, r)
		}
		seg1Info, sealed1, err := st.Seal(1)
		if err != nil || !sealed1 {
			t.Fatalf("Seal seg1: sealed=%v err=%v", sealed1, err)
		}
		for i := 0; i < 5; i++ {
			r, err := st.Append(1, uint64(10+i), 0, []byte("m"), bytes.Repeat([]byte{byte('A' + i)}, 3500))
			if err != nil {
				t.Fatalf("Append seg2 %d: %v", i, err)
			}
			seg2Refs = append(seg2Refs, r)
		}
		seg2Info, sealed2, err := st.Seal(1)
		if err != nil || !sealed2 {
			t.Fatalf("Seal seg2: sealed=%v err=%v", sealed2, err)
		}

		// Cap disk so active seg3 header (4 KiB) + 1 small buffered record fits,
		// but the flush triggered by the 2nd record hits ENOSPC.
		usedBytes := int64(seg1Info.FileSize + seg2Info.FileSize)
		fs.SetCapacityLimit(usedBytes + 2*PageSize)

		pKeep := bytes.Repeat([]byte("K"), 1500)
		refKeep, err := st.Append(1, 30, 0, []byte("keep"), pKeep)
		if err != nil {
			t.Fatalf("Append small buffered record: %v", err)
		}

		// Large record pushes buffer over FlushThreshold (2*PageSize) -> hits ENOSPC.
		pBig := bytes.Repeat([]byte("Z"), 3*PageSize)
		_, err = st.Append(1, 31, 0, []byte("big"), pBig)
		if !errors.Is(err, ErrNoSpace) {
			t.Fatalf("expected ErrNoSpace on Append flush, got %v", err)
		}
		if halt := st.HaltedErr(); halt != nil {
			t.Fatalf("ENOSPC must not latch HaltedErr, got %v", halt)
		}

		// Reads of both sealed and buffered active records must still work.
		if got, err := st.ReadPayload(context.Background(), 0, seg2Refs[0]); err != nil || len(got) != 3500 {
			t.Fatalf("ReadPayload sealed seg2 during ENOSPC: err=%v len=%d", err, len(got))
		}
		if got, err := st.ReadPayload(context.Background(), 0, refKeep); err != nil || !bytes.Equal(got, pKeep) {
			t.Fatalf("ReadPayload buffered active record during ENOSPC: err=%v", err)
		}

		// Hold a read pin on seg1, mark eligible, then drop pin and RecycleEligible.
		rpin, err := st.AcquireReadPin(seg1Info.SegmentID)
		if err != nil {
			t.Fatalf("AcquireReadPin seg1: %v", err)
		}
		deletedNow, err := st.MarkEligibleForRecycle(seg1Info.SegmentID)
		if err != nil || deletedNow {
			t.Fatalf("MarkEligibleForRecycle while pinned: deletedNow=%v err=%v", deletedNow, err)
		}
		rpin.Release()
		recycled, err := st.RecycleEligible()
		if err != nil || recycled != 1 {
			t.Fatalf("RecycleEligible during ENOSPC: recycled=%d err=%v", recycled, err)
		}

		// Space is now free: retry the large Append, SyncAll, and Seal.
		refBig, err := st.Append(1, 31, 0, []byte("big"), pBig)
		if err != nil {
			t.Fatalf("Append after RecycleEligible failed: %v", err)
		}
		if err := st.SyncAll(); err != nil {
			t.Fatalf("SyncAll after recovery: %v", err)
		}
		seg3Info, sealed3, err := st.Seal(1)
		if err != nil || !sealed3 {
			t.Fatalf("Seal seg3 after recovery: sealed=%v err=%v", sealed3, err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen and verify all surviving segments and records cleanly.
		st2 := openTestStore(t, fs, nil, 8*PageSize, nil)
		defer st2.Close()

		if err := st2.VerifySegment(seg2Info.SegmentID); err != nil {
			t.Fatalf("VerifySegment seg2: %v", err)
		}
		if err := st2.VerifySegment(seg3Info.SegmentID); err != nil {
			t.Fatalf("VerifySegment seg3: %v", err)
		}
		if got, err := st2.ReadPayload(context.Background(), 0, refKeep); err != nil || !bytes.Equal(got, pKeep) {
			t.Fatalf("reopened refKeep mismatch: err=%v", err)
		}
		if got, err := st2.ReadPayload(context.Background(), 0, refBig); err != nil || !bytes.Equal(got, pBig) {
			t.Fatalf("reopened refBig mismatch: err=%v", err)
		}
		_ = seg1Refs
	})

	t.Run("CreateSegmentENOSPCAndPartialWriteSyscallENOSPC", func(t *testing.T) {
		simFS := newAlignedSimFS(9202)
		pfs := &partialWriteENOSPCFS{FileStore: simFS}
		st := openTestStore(t, pfs, nil, 8*PageSize, nil)

		// Create and seal seg1 first.
		ref1, err := st.Append(1, 1, 0, nil, bytes.Repeat([]byte("1"), 2000))
		if err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		seg1Info, _, err := st.Seal(1)
		if err != nil {
			t.Fatalf("Seal 1: %v", err)
		}

		// Inject syscall.ENOSPC during new segment header creation.
		pfs.mu.Lock()
		pfs.failCount = 1
		pfs.failErr = syscall.ENOSPC
		pfs.mu.Unlock()

		_, err = st.Append(1, 2, 0, nil, []byte("new-seg-fail"))
		if !errors.Is(err, ErrNoSpace) || !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("expected wrapped ErrNoSpace+syscall.ENOSPC, got %v", err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("create ENOSPC must not halt store, got %v", st.HaltedErr())
		}

		// Next Append succeeds cleanly and starts a fresh segment.
		pFirst := bytes.Repeat([]byte("F"), 1000)
		refFirst, err := st.Append(1, 2, 0, nil, pFirst)
		if err != nil {
			t.Fatalf("Append after create ENOSPC: %v", err)
		}
		if err := st.Flush(1); err != nil {
			t.Fatalf("Flush partial page: %v", err)
		}

		// Inject partial-write + syscall.ENOSPC on multi-page flush in Append,
		// AND fail the immediate restore pwrite (simulating persistent/CoW ENOSPC).
		pfs.mu.Lock()
		pfs.failCount = 2
		pfs.partialOnce = true
		pfs.failErr = syscall.ENOSPC
		pfs.mu.Unlock()

		pSecond := bytes.Repeat([]byte("S"), 3*PageSize)
		_, err = st.Append(1, 3, 0, nil, pSecond)
		if !errors.Is(err, ErrNoSpace) || !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("expected partial-write ENOSPC, got %v", err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("partial-write ENOSPC must not halt store, got %v", st.HaltedErr())
		}

		// Seal IMMEDIATELY without another Append: dirtyTailPage must force a
		// clean rewrite of the tail page so FullFileCRC32C and tail padding match.
		seg2Info, sealed2, err := st.Seal(1)
		if err != nil || !sealed2 {
			t.Fatalf("Seal seg2 after partial-write ENOSPC with failed restore: sealed=%v err=%v", sealed2, err)
		}
		if err := st.VerifySegment(seg2Info.SegmentID); err != nil {
			t.Fatalf("VerifySegment seg2 after dirtyTailPage seal: %v", err)
		}
		scrubRes, err := st.ScrubNextSegment(context.Background(), 1<<20)
		if err != nil || scrubRes.Corrupt {
			t.Fatalf("ScrubNextSegment seg1: res=%+v err=%v", scrubRes, err)
		}
		scrubRes, err = st.ScrubNextSegment(context.Background(), 1<<20)
		if err != nil || scrubRes.Corrupt || !scrubRes.SegmentCompleted || scrubRes.SegmentID != seg2Info.SegmentID {
			t.Fatalf("ScrubNextSegment seg2 after dirtyTailPage seal: res=%+v err=%v", scrubRes, err)
		}

		// Retry Append on a new segment, Seal, Close, Reopen -> zero torn bytes.
		refSecond, err := st.Append(1, 3, 0, nil, pSecond)
		if err != nil {
			t.Fatalf("retry Append after partial-write ENOSPC: %v", err)
		}
		seg3Info, _, err := st.Seal(1)
		if err != nil {
			t.Fatalf("Seal seg3: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		st2 := openTestStore(t, simFS, nil, 8*PageSize, nil)
		defer st2.Close()
		if err := st2.VerifySegment(seg1Info.SegmentID); err != nil {
			t.Fatalf("VerifySegment seg1: %v", err)
		}
		if err := st2.VerifySegment(seg2Info.SegmentID); err != nil {
			t.Fatalf("VerifySegment seg2: %v", err)
		}
		if err := st2.VerifySegment(seg3Info.SegmentID); err != nil {
			t.Fatalf("VerifySegment seg3: %v", err)
		}
		for _, tc := range []struct {
			ref  PayloadRef
			want []byte
		}{
			{ref1, bytes.Repeat([]byte("1"), 2000)},
			{refFirst, pFirst},
			{refSecond, pSecond},
		} {
			got, err := st2.ReadPayload(context.Background(), 0, tc.ref)
			if err != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("reopened record mismatch: err=%v", err)
			}
		}
	})

	t.Run("SyncAllENOSPCKeepsWALFloorPinnedWhileEIOLatchesHalt", func(t *testing.T) {
		fs := newAlignedSimFS(9203)
		st := openTestStore(t, fs, nil, 16*PageSize, nil)
		defer st.Close()

		if _, err := st.Append(1, 50, 0, nil, []byte("sync-enospc")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		fs.InjectWriteError(syscall.ENOSPC, 1)
		if err := st.SyncAll(); !errors.Is(err, ErrNoSpace) {
			t.Fatalf("expected ErrNoSpace on SyncAll, got %v", err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("SyncAll ENOSPC must not halt store, got %v", st.HaltedErr())
		}
		if floor := st.WALReclaimFloor(); floor != 50 {
			t.Fatalf("WALReclaimFloor after failed SyncAll = %d, want 50", floor)
		}

		// Retry SyncAll after space returns -> succeeds and clears WAL floor.
		if err := st.SyncAll(); err != nil {
			t.Fatalf("SyncAll retry: %v", err)
		}
		if floor := st.WALReclaimFloor(); floor != 0 {
			t.Fatalf("WALReclaimFloor after SyncAll retry = %d, want 0", floor)
		}

		// Contrast: fatal EIO still latches ErrColdHalted permanently.
		if _, err := st.Append(1, 51, 0, nil, []byte("sync-eio")); err != nil {
			t.Fatalf("Append 2: %v", err)
		}
		fs.InjectWriteError(syscall.EIO, 1)
		if err := st.SyncAll(); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted on EIO, got %v", err)
		}
		if !errors.Is(st.HaltedErr(), ErrColdHalted) {
			t.Fatalf("expected HaltedErr latched on EIO, got %v", st.HaltedErr())
		}
	})

	t.Run("FailedRollbackTruncateOnENOSPCLatchesHalt", func(t *testing.T) {
		simFS := newAlignedSimFS(9204)
		pfs := &partialWriteENOSPCFS{FileStore: simFS}
		st := openTestStore(t, pfs, nil, 8*PageSize, nil)
		defer st.Close()

		if _, err := st.Append(1, 60, 0, nil, bytes.Repeat([]byte("T"), 1000)); err != nil {
			t.Fatalf("Append 1: %v", err)
		}

		// Inject ENOSPC on flush Pwrite AND EIO on the rollback Truncate:
		// a failed rollback Truncate must latch ErrColdHalted.
		pfs.mu.Lock()
		pfs.failCount = 1
		pfs.partialOnce = true
		pfs.failErr = syscall.ENOSPC
		pfs.truncErr = syscall.EIO
		pfs.mu.Unlock()

		_, err := st.Append(1, 61, 0, nil, bytes.Repeat([]byte("U"), 3*PageSize))
		if !errors.Is(err, ErrColdHalted) || !errors.Is(err, syscall.EIO) {
			t.Fatalf("expected ErrColdHalted wrapping EIO on failed rollback Truncate, got %v", err)
		}
		if !errors.Is(st.HaltedErr(), ErrColdHalted) {
			t.Fatalf("expected HaltedErr latched on failed rollback Truncate, got %v", st.HaltedErr())
		}
	})
}
