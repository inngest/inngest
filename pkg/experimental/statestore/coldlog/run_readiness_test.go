package coldlog

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func deterministicPayload(size int, seed uint64) []byte {
	out := make([]byte, size)
	x := seed*0x9E3779B97F4A7C15 ^ 0xBF58476D1CE4E5B9
	for i := 0; i < size; i += 8 {
		x ^= x >> 12
		x ^= x << 25
		x ^= x >> 27
		v := x * 0x2545F4914F6CDD1D
		if size-i >= 8 {
			binary.LittleEndian.PutUint64(out[i:i+8], v)
		} else {
			var tmp [8]byte
			binary.LittleEndian.PutUint64(tmp[:], v)
			copy(out[i:], tmp[:size-i])
		}
	}
	return out
}

func TestOversizedSingleRecordSegment_DoesNotFragmentActiveAndAutoSeals(t *testing.T) {
	disk := newAlignedSimFS(101)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	var footerCalls []SealMeta
	st, err := Open(Config{
		FS:                 disk,
		Clock:              clk,
		IOPoolSyncMode:     true,
		PartitionID:        7,
		Epoch:              3,
		SegmentTargetBytes: 32 << 10, // 32 KiB
		FlushThreshold:     PageSize,
		BuildUserFooter: func(sm SealMeta) ([]byte, error) {
			footerCalls = append(footerCalls, sm)
			return []byte(fmt.Sprintf("seg=%d,flags=%d,n=%d", sm.SegmentID, sm.Flags, sm.RecordCount)), nil
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const kind StreamKind = 1
	// 1. Append a normal record -> opens active segment 1.
	ref1, err := st.Append(kind, 10, 1, []byte("m1"), bytes.Repeat([]byte("a"), 512))
	if err != nil {
		t.Fatalf("Append normal #1: %v", err)
	}
	if ref1.SegmentID != 1 {
		t.Fatalf("ref1.SegmentID = %d, want 1", ref1.SegmentID)
	}

	// 2. Append an oversized record (> 32 KiB) on the SAME StreamKind.
	bigPayload := deterministicPayload(48<<10+77, 1)
	bigMeta := []byte("big-meta-1")
	bigRef, err := st.Append(kind, 11, 2, bigMeta, bigPayload)
	if err != nil {
		t.Fatalf("Append oversized: %v", err)
	}
	if bigRef.SegmentID != 2 || bigRef.Offset != HeaderSize {
		t.Fatalf("bigRef = %+v, want seg=2 off=%d", bigRef, HeaderSize)
	}

	// Verify active segment 1 was NOT sealed or fragmented.
	info1, ok := st.SegmentInfo(1)
	if !ok || info1.Sealed || info1.RecordCount != 1 {
		t.Fatalf("active seg 1 disturbed by oversized write: ok=%v info=%+v", ok, info1)
	}
	// Verify oversized segment 2 IS immediately sealed with SegFlagOversizedSingle.
	info2, ok := st.SegmentInfo(2)
	if !ok || !info2.Sealed || info2.RecordCount != 1 || info2.Flags&SegFlagOversizedSingle == 0 {
		t.Fatalf("oversized seg 2 info unexpected: ok=%v info=%+v", ok, info2)
	}
	wantUF := fmt.Sprintf("seg=2,flags=%d,n=1", SegFlagOversizedSingle)
	if string(info2.UserFooter) != wantUF {
		t.Fatalf("oversized seg 2 UserFooter=%q, want %q", string(info2.UserFooter), wantUF)
	}
	if len(footerCalls) != 1 || footerCalls[0].Flags != SegFlagOversizedSingle {
		t.Fatalf("BuildUserFooter calls=%+v, want 1 call with SegFlagOversizedSingle", footerCalls)
	}
	if err := st.VerifySegment(2); err != nil {
		t.Fatalf("VerifySegment(2): %v", err)
	}

	// 3. Next normal append MUST continue on active segment 1!
	ref2, err := st.Append(kind, 12, 3, []byte("m2"), bytes.Repeat([]byte("b"), 512))
	if err != nil {
		t.Fatalf("Append normal #2: %v", err)
	}
	if ref2.SegmentID != 1 {
		t.Fatalf("normal #2 allocated seg %d instead of continuing active seg 1", ref2.SegmentID)
	}

	// 4. Sync normal segment 1 -> WALReclaimFloor must drop to 0 (oversized seg 2 never pins WAL floor).
	if err := st.Sync(kind); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if floor := st.WALReclaimFloor(); floor != 0 {
		t.Fatalf("WALReclaimFloor = %d, want 0", floor)
	}

	// 5. Read back oversized record via ReadRecord, ReadRecordAtOffset, and ForEachRecordMeta.
	ctx := context.Background()
	got, err := st.ReadRecord(ctx, 1, bigRef)
	if err != nil {
		t.Fatalf("ReadRecord(big): %v", err)
	}
	if !bytes.Equal(got.Meta, bigMeta) || !bytes.Equal(got.Payload, bigPayload) || got.WALSeq != 11 || got.Flags != 2 {
		t.Fatalf("ReadRecord(big) mismatch")
	}
	gotAt, err := st.ReadRecordAtOffset(ctx, 1, bigRef.SegmentID, bigRef.Offset)
	if err != nil {
		t.Fatalf("ReadRecordAtOffset(big): %v", err)
	}
	if gotAt.Ref != bigRef || !bytes.Equal(gotAt.Meta, bigMeta) || !bytes.Equal(gotAt.Payload, bigPayload) {
		t.Fatalf("ReadRecordAtOffset(big) mismatch")
	}
	var metaEntries []RecordMetaEntry
	if err := st.ForEachRecordMeta(ctx, bigRef.SegmentID, func(e RecordMetaEntry) error {
		metaEntries = append(metaEntries, e)
		return nil
	}); err != nil {
		t.Fatalf("ForEachRecordMeta(2): %v", err)
	}
	if len(metaEntries) != 1 || metaEntries[0].Ref != bigRef || !bytes.Equal(metaEntries[0].Meta, bigMeta) {
		t.Fatalf("ForEachRecordMeta(2) = %+v", metaEntries)
	}
}

func TestOversizedSingleRecordSegment_MaxRecordBytes(t *testing.T) {
	disk := newAlignedSimFS(102)
	const maxRec = uint64(64 << 10)
	st, err := Open(Config{
		FS:                 disk,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 32 << 10,
		MaxRecordBytes:     maxRec,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Seed active segment 1.
	ref1, err := st.Append(1, 1, 0, nil, []byte("hello"))
	if err != nil {
		t.Fatalf("Append normal: %v", err)
	}
	nextBefore := st.NextSegID()
	infoBefore, _ := st.SegmentInfo(ref1.SegmentID)

	// Record exceeding MaxRecordBytes by 1 byte must fail BEFORE mutating active or allocating segID.
	tooBigPayload := make([]byte, int(maxRec)-RecordHeaderSize+1)
	if _, err := st.Append(1, 2, 0, nil, tooBigPayload); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("Append(max+1) = %v, want ErrRecordTooLarge", err)
	}
	if _, err := st.AppendPageAligned(1, 2, 0, nil, tooBigPayload); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("AppendPageAligned(max+1) = %v, want ErrRecordTooLarge", err)
	}
	if st.NextSegID() != nextBefore {
		t.Fatalf("NextSegID mutated on ErrRecordTooLarge: got %d want %d", st.NextSegID(), nextBefore)
	}
	infoAfter, _ := st.SegmentInfo(ref1.SegmentID)
	if infoAfter.Sealed != infoBefore.Sealed || infoAfter.RecordCount != infoBefore.RecordCount {
		t.Fatalf("active segment mutated on ErrRecordTooLarge: before=%+v after=%+v", infoBefore, infoAfter)
	}

	// Exact MaxRecordBytes succeeds via oversized single-record segment.
	exactPayload := deterministicPayload(int(maxRec)-RecordHeaderSize, 9)
	bigRef, err := st.AppendPageAligned(1, 3, 7, nil, exactPayload)
	if err != nil {
		t.Fatalf("AppendPageAligned(exact max): %v", err)
	}
	if bigRef.Length != uint32(maxRec) || bigRef.Offset != HeaderSize {
		t.Fatalf("bigRef = %+v, want len=%d off=%d", bigRef, maxRec, HeaderSize)
	}
}

func TestOversizedSingleRecordSegment_ENOSPCLiveRetryAndFdatasyncHalt(t *testing.T) {
	disk := newAlignedSimFS(103)
	fs := newFaultInjectFS(disk)
	st, err := Open(Config{
		FS:                 fs,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Seed active segment 1 on kind 1.
	ref1, err := st.Append(1, 1, 0, []byte("m1"), []byte("active-payload"))
	if err != nil {
		t.Fatalf("Append normal: %v", err)
	}

	// Payload > 256 KiB forces multiple data Pwrites so skip=0,1,2,3 cover header, data chunk 1, data chunk 2, meta/footer.
	bigPayload := deterministicPayload(300<<10+19, 42)
	for _, skip := range []int{0, 1, 2, 3, 4} {
		fs.InjectPwrite(syscall.ENOSPC, skip, 1)
		_, err := st.AppendPageAligned(1, uint64(10+skip), 0, []byte("big"), bigPayload)
		fs.ClearFaults()
		if !errors.Is(err, ErrNoSpace) {
			t.Fatalf("skip=%d: got %v, want ErrNoSpace", skip, err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("skip=%d: ENOSPC must NOT halt store, got %v", skip, st.HaltedErr())
		}
		// Active segment 1 must remain intact and no zombie segment may exist in metadata or on disk.
		if segs := st.ListSegments(); len(segs) != 1 || segs[0].SegmentID != ref1.SegmentID || segs[0].Sealed {
			t.Fatalf("skip=%d: unexpected segments after ENOSPC: %+v", skip, segs)
		}
		files, _ := disk.List()
		segCount := 0
		for _, name := range files {
			if _, ok := parseSegmentFileName(name); ok {
				segCount++
			}
		}
		if segCount != 1 {
			t.Fatalf("skip=%d: zombie segment file left on disk: %v", skip, files)
		}
	}

	// Live retry without restart succeeds!
	bigRef, err := st.AppendPageAligned(1, 99, 5, []byte("big"), bigPayload)
	if err != nil {
		t.Fatalf("live retry oversized AppendPageAligned: %v", err)
	}
	got, err := st.ReadRecordAtOffset(context.Background(), 1, bigRef.SegmentID, bigRef.Offset)
	if err != nil {
		t.Fatalf("ReadRecordAtOffset after live retry: %v", err)
	}
	if !bytes.Equal(got.Payload, bigPayload) {
		t.Fatalf("payload mismatch after live retry")
	}

	// Fdatasync failure during oversized write MUST latch ErrColdHalted via fsyncOrHalt.
	fs.InjectFdatasync(syscall.EIO, 1, 1, false)
	_, err = st.Append(1, 100, 0, []byte("big2"), bigPayload)
	fs.ClearFaults()
	if !errors.Is(err, ErrColdHalted) || st.HaltedErr() == nil {
		t.Fatalf("Fdatasync failure = %v (halted=%v), want ErrColdHalted", err, st.HaltedErr())
	}
}

func TestOversizedSingleRecordSegment_FsyncGateRecoveryAndUnsealedCrash(t *testing.T) {
	t.Run("FsyncGateNormalNotMaskedByHigherOversizedSegID", func(t *testing.T) {
		disk := newAlignedSimFS(104)
		fs := newFaultInjectFS(disk)
		cfg := Config{
			FS:                 fs,
			IOPoolSyncMode:     true,
			SegmentTargetBytes: 32 << 10,
		}
		st, err := Open(cfg)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// 1. Open normal active segment 1 on StreamKind 1.
		normPayload := deterministicPayload(2048, 1)
		normRef, err := st.Append(1, 1, 0, []byte("n1"), normPayload)
		if err != nil {
			t.Fatalf("Append normal: %v", err)
		}
		if normRef.SegmentID != 1 {
			t.Fatalf("normRef.SegmentID = %d, want 1", normRef.SegmentID)
		}

		// 2. Write oversized segment 2 (> seg 1) on the SAME StreamKind 1.
		bigPayload := deterministicPayload(48<<10+31, 2)
		bigRef, err := st.Append(1, 2, 0, []byte("b1"), bigPayload)
		if err != nil {
			t.Fatalf("Append oversized: %v", err)
		}
		if bigRef.SegmentID != 2 {
			t.Fatalf("bigRef.SegmentID = %d, want 2", bigRef.SegmentID)
		}

		// 3. Seal normal segment 1 and fail its footer Fdatasync with fsyncgate
		// (data Fdatasync is skip=0, footer Fdatasync is skip=1).
		fs.InjectFdatasync(syscall.EIO, 1, 1, true)
		_, _, serr := st.Seal(1)
		fs.ClearFaults()
		if !errors.Is(serr, ErrColdHalted) {
			t.Fatalf("Seal(1) with footer fsyncgate = %v, want ErrColdHalted", serr)
		}

		// 4. Kill (page cache intact) -> Open (must run saveFooter on BOTH seg 1 and seg 2!)
		// -> immediate PowerLossDropAll -> Open.
		disk.Kill()
		_ = st.Close()

		st2, err := Open(cfg)
		if err != nil {
			t.Fatalf("Open after Kill: %v", err)
		}
		disk.Crash(sim.PowerLossDropAll)
		_ = st2.Close()

		st3, err := Open(cfg)
		if err != nil {
			t.Fatalf("Open after PowerLossDropAll: %v", err)
		}
		defer st3.Close()

		info1, ok1 := st3.SegmentInfo(1)
		info2, ok2 := st3.SegmentInfo(2)
		if !ok1 || !info1.Sealed || !ok2 || !info2.Sealed {
			t.Fatalf("expected both seg 1 and seg 2 sealed after fsyncgate recovery: seg1=(%v,%+v) seg2=(%v,%+v)", ok1, info1, ok2, info2)
		}
		if err := st3.VerifySegment(1); err != nil {
			t.Fatalf("VerifySegment(1): %v", err)
		}
		if err := st3.VerifySegment(2); err != nil {
			t.Fatalf("VerifySegment(2): %v", err)
		}
		gotN, err := st3.ReadRecord(context.Background(), 1, normRef)
		if err != nil || !bytes.Equal(gotN.Payload, normPayload) {
			t.Fatalf("ReadRecord(norm): err=%v match=%v", err, bytes.Equal(gotN.Payload, normPayload))
		}
		gotB, err := st3.ReadRecordAtOffset(context.Background(), 1, bigRef.SegmentID, bigRef.Offset)
		if err != nil || !bytes.Equal(gotB.Payload, bigPayload) {
			t.Fatalf("ReadRecordAtOffset(big): err=%v match=%v", err, bytes.Equal(gotB.Payload, bigPayload))
		}
	})

	t.Run("UnsealedOversizedCrashCompleteForceSealed", func(t *testing.T) {
		disk := newAlignedSimFS(105)
		fs := newFaultInjectFS(disk)
		buildUF := func(sm SealMeta) ([]byte, error) {
			return []byte(fmt.Sprintf("uf:%d:%d", sm.SegmentID, sm.Flags)), nil
		}
		cfg := Config{
			FS:                 fs,
			IOPoolSyncMode:     true,
			SegmentTargetBytes: 32 << 10,
			BuildUserFooter:    buildUF,
		}
		st, err := Open(cfg)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Keep a normal active segment 1 on kind 1 so recovery must NOT replace s.active[1] with seg 2.
		normRef, err := st.Append(1, 1, 0, nil, []byte("stay-active"))
		if err != nil {
			t.Fatalf("Append normal: %v", err)
		}
		if err := st.Sync(1); err != nil {
			t.Fatalf("Sync normal: %v", err)
		}

		// Fail Fdatasync #1 (skip=1: skip Page 0 fsync) after data+meta were written to page cache,
		// OR fail SyncDir right after Fdatasync #1 so seg 2 sits on disk with complete valid record and NO footer!
		bigPayload := deterministicPayload(40<<10+17, 7)
		fs.InjectSyncDir(syscall.EIO, 0, 1)
		_, err = st.Append(1, 2, 9, []byte("om"), bigPayload)
		fs.ClearFaults()
		if !errors.Is(err, ErrColdHalted) {
			t.Fatalf("Append oversized SyncDir EIO = %v, want ErrColdHalted", err)
		}

		// Kill leaves the unsealed oversized seg 2 file with complete valid record & no footer.
		disk.Kill()
		_ = st.Close()

		st2, err := Open(cfg)
		if err != nil {
			t.Fatalf("Open recovering unsealed oversized segment: %v", err)
		}
		defer st2.Close()

		info2, ok := st2.SegmentInfo(2)
		if !ok || !info2.Sealed || info2.Flags&SegFlagOversizedSingle == 0 || info2.RecordCount != 1 {
			t.Fatalf("recovered oversized seg 2 must be force-sealed: ok=%v info=%+v", ok, info2)
		}
		if string(info2.UserFooter) != fmt.Sprintf("uf:2:%d", SegFlagOversizedSingle) {
			t.Fatalf("recovered oversized seg 2 UserFooter=%q", string(info2.UserFooter))
		}
		if err := st2.VerifySegment(2); err != nil {
			t.Fatalf("VerifySegment(2): %v", err)
		}
		got, err := st2.ReadRecordAtOffset(context.Background(), 1, 2, HeaderSize)
		if err != nil || !bytes.Equal(got.Payload, bigPayload) || got.WALSeq != 2 || got.Flags != 9 {
			t.Fatalf("ReadRecordAtOffset(2): err=%v walSeq=%d flags=%d match=%v", err, got.WALSeq, got.Flags, bytes.Equal(got.Payload, bigPayload))
		}
		// Active normal segment 1 must STILL be open & unsealed!
		info1, ok := st2.SegmentInfo(normRef.SegmentID)
		if !ok || info1.Sealed {
			t.Fatalf("normal seg 1 should remain active unsealed: ok=%v info=%+v", ok, info1)
		}
	})

	t.Run("UnsealedOversizedCrashIncompleteUnlinked", func(t *testing.T) {
		disk := newAlignedSimFS(106)
		// Craft an unsealed SegFlagOversizedSingle segment on disk whose single record is truncated.
		f, err := disk.Open(segmentFileName(5))
		if err != nil {
			t.Fatalf("Open file: %v", err)
		}
		hdrPage := encodeHeaderPage(segmentHeader{
			Version:     FormatVersion,
			SegmentID:   5,
			PartitionID: 1,
			StreamKind:  1,
			Flags:       SegFlagOversizedSingle,
			Epoch:       1,
		})
		if _, err := f.Pwrite(hdrPage[:], 0); err != nil {
			t.Fatalf("Pwrite hdr: %v", err)
		}
		// Write only the first 4 KiB of a 48 KiB record (incomplete/torn).
		var partial [PageSize]byte
		binary.LittleEndian.PutUint32(partial[0:4], RecordMagic)
		binary.LittleEndian.PutUint32(partial[4:8], 48<<10)
		if _, err := f.Pwrite(partial[:], HeaderSize); err != nil {
			t.Fatalf("Pwrite partial: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync: %v", err)
		}
		_ = f.Close()
		if err := disk.SyncDir(); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}

		st, err := Open(Config{FS: disk, IOPoolSyncMode: true, SegmentTargetBytes: 32 << 10})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		if segs := st.ListSegments(); len(segs) != 0 {
			t.Fatalf("incomplete oversized segment not discarded: %+v", segs)
		}
		names, _ := disk.List()
		for _, name := range names {
			if _, isSeg := parseSegmentFileName(name); isSeg {
				t.Fatalf("incomplete oversized segment file not unlinked: %s", name)
			}
		}
	})
}

func TestOversizedSingleRecordSegment_ImportRoundTripDigestAndRecycleEligibleIDs(t *testing.T) {
	srcDisk := newAlignedSimFS(107)
	src, err := Open(Config{
		FS:                 srcDisk,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer src.Close()

	bigPayload := deterministicPayload(48<<10+123, 77)
	bigRef, err := src.AppendPageAligned(1, 55, 3, []byte("imp-meta"), bigPayload)
	if err != nil {
		t.Fatalf("src AppendPageAligned oversized: %v", err)
	}
	// Also append an unsealed normal record to verify SegmentsDigest ignores unsealed segments.
	if _, err := src.Append(1, 56, 0, nil, []byte("unsealed")); err != nil {
		t.Fatalf("src Append unsealed: %v", err)
	}

	// Stream raw bytes of the oversized segment.
	var raw []byte
	var off int64
	for {
		chunk, eof, rerr := src.ReadSegmentChunk(bigRef.SegmentID, off, 4096)
		if rerr != nil {
			t.Fatalf("ReadSegmentChunk: %v", rerr)
		}
		raw = append(raw, chunk...)
		off += int64(len(chunk))
		if eof {
			break
		}
	}

	// Destination store has an active normal segment 1 on StreamKind 1; live import
	// of oversized segment 2 must NOT seal destination's active segment 1!
	dstDisk := newAlignedSimFS(108)
	dst, err := Open(Config{
		FS:                 dstDisk,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("Open dst: %v", err)
	}
	defer dst.Close()

	// Create active seg 1 on dst.
	dstActiveRef, err := dst.Append(1, 1, 0, nil, []byte("dst-active"))
	if err != nil {
		t.Fatalf("dst Append: %v", err)
	}
	// Produce an oversized segment with segID=3 on a separate source store and live-import it into dst.
	src2Disk := newAlignedSimFS(1081)
	src2, err := Open(Config{
		FS:                 src2Disk,
		IOPoolSyncMode:     true,
		MinNextSegID:       3,
		SegmentTargetBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("Open src2: %v", err)
	}
	defer src2.Close()
	bigPayload2 := deterministicPayload(48<<10+7, 88)
	bigRef2, err := src2.AppendPageAligned(1, 88, 1, []byte("live-imp"), bigPayload2)
	if err != nil || bigRef2.SegmentID != 3 {
		t.Fatalf("src2 AppendPageAligned: ref=%+v err=%v", bigRef2, err)
	}
	var raw2 []byte
	for off2 := int64(0); ; {
		chunk, eof, rerr := src2.ReadSegmentChunk(3, off2, 4096)
		if rerr != nil {
			t.Fatalf("src2 ReadSegmentChunk: %v", rerr)
		}
		raw2 = append(raw2, chunk...)
		off2 += int64(len(chunk))
		if eof {
			break
		}
	}
	wLive, err := dst.NewImportSegmentWriter(3)
	if err != nil {
		t.Fatalf("dst NewImportSegmentWriter(3): %v", err)
	}
	if err := wLive.WriteChunk(0, raw2); err != nil {
		t.Fatalf("dst WriteChunk: %v", err)
	}
	if _, err := wLive.Finalize(); err != nil {
		t.Fatalf("dst Finalize(3): %v", err)
	}
	if activeInfo, ok := dst.SegmentInfo(dstActiveRef.SegmentID); !ok || activeInfo.Sealed {
		t.Fatalf("live import of oversized segment disturbed dst active seg 1: ok=%v info=%+v", ok, activeInfo)
	}

	// Import bigRef (segID=1) into a fresh dst2 to verify exact SegmentsDigest parity with src.
	dst2Disk := newAlignedSimFS(109)
	dst2, err := Open(Config{
		FS:                 dst2Disk,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("Open dst2: %v", err)
	}
	defer dst2.Close()

	w, err := dst2.NewImportSegmentWriter(bigRef.SegmentID)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter: %v", err)
	}
	if err := w.WriteChunk(0, raw); err != nil {
		t.Fatalf("WriteChunk: %v", err)
	}
	impInfo, err := w.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if !impInfo.Sealed || impInfo.Flags&SegFlagOversizedSingle == 0 {
		t.Fatalf("imported oversized info = %+v", impInfo)
	}
	if err := dst2.VerifySegment(bigRef.SegmentID); err != nil {
		t.Fatalf("dst2 VerifySegment: %v", err)
	}
	got, err := dst2.ReadRecordAtOffset(context.Background(), 1, bigRef.SegmentID, bigRef.Offset)
	if err != nil || !bytes.Equal(got.Payload, bigPayload) {
		t.Fatalf("dst2 ReadRecordAtOffset: err=%v match=%v", err, bytes.Equal(got.Payload, bigPayload))
	}

	// SegmentsDigest parity: src has 1 sealed + 1 unsealed, dst2 has the same 1 sealed -> identical digest!
	srcDigest := SegmentsDigest(src.ListSegments())
	dstDigest := SegmentsDigest(dst2.ListSegments())
	if srcDigest == 0 || srcDigest != dstDigest {
		t.Fatalf("SegmentsDigest mismatch: src=%#x dst=%#x", srcDigest, dstDigest)
	}
	// Reversed slice order must produce identical digest.
	segs := []SegmentInfo{
		{SegmentID: 2, Sealed: true, FileSize: 16384, FullFileCRC32C: 0x22222222},
		{SegmentID: 1, Sealed: true, FileSize: 8192, FullFileCRC32C: 0x11111111},
		{SegmentID: 3, Sealed: false, FileSize: 4096, FullFileCRC32C: 0},
	}
	rev := []SegmentInfo{segs[2], segs[1], segs[0]}
	if SegmentsDigest(segs) != SegmentsDigest(rev) {
		t.Fatalf("SegmentsDigest is not order-independent")
	}

	// Verify RecycleEligibleIDs tracks pin-deferred deletes and clears once recycled.
	pin, err := dst2.AcquireReadPin(bigRef.SegmentID)
	if err != nil {
		t.Fatalf("AcquireReadPin: %v", err)
	}
	deletedNow, err := dst2.MarkEligibleForRecycle(bigRef.SegmentID)
	if err != nil || deletedNow {
		t.Fatalf("MarkEligibleForRecycle while pinned: deletedNow=%v err=%v", deletedNow, err)
	}
	ids := dst2.RecycleEligibleIDs()
	if len(ids) != 1 || ids[0] != bigRef.SegmentID {
		t.Fatalf("RecycleEligibleIDs = %v, want [%d]", ids, bigRef.SegmentID)
	}
	pin.Release()
	n, err := dst2.RecycleEligible()
	if err != nil || n != 1 {
		t.Fatalf("RecycleEligible = (%d, %v), want (1, nil)", n, err)
	}
	if ids := dst2.RecycleEligibleIDs(); len(ids) != 0 {
		t.Fatalf("RecycleEligibleIDs after recycle = %v, want empty", ids)
	}
}

func TestAppendPageAlignedAndReadRecordAtOffset(t *testing.T) {
	disk := newAlignedSimFS(110)
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   64 << 10,
		MaxTenantBytes: 16 << 10,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	st, err := Open(Config{
		FS:                 disk,
		IOPoolSyncMode:     true,
		ReadPool:           pool,
		SegmentTargetBytes: 32 << 10,
		FlushThreshold:     2 * PageSize,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	type wantRec struct {
		ref     PayloadRef
		walSeq  uint64
		flags   uint32
		meta    []byte
		payload []byte
	}
	var alignedRecs []wantRec
	var allRecs []wantRec

	// Test padBytes = 1, 2, 3 (zero-fill tail < 4 bytes) AND padBytes >= 4 (PadMagic tail),
	// plus rotation before padding and multi-page + oversized records.
	padTargets := []int{1, 2, 3, 4, 17, 1024}
	seq := uint64(0)
	for i, rem := range padTargets {
		// Append an unaligned normal record whose end leaves exactly `rem` bytes in the page.
		seq++
		fillerLen := PageSize - RecordHeaderSize - rem
		filler := deterministicPayload(fillerLen, seq)
		r1, err := st.Append(1, seq, uint32(i), nil, filler)
		if err != nil {
			t.Fatalf("Append filler(rem=%d): %v", rem, err)
		}
		allRecs = append(allRecs, wantRec{ref: r1, walSeq: seq, flags: uint32(i), payload: filler})

		// Now AppendPageAligned: must start on exact 4 KiB page boundary!
		seq++
		pLen := 120 + i*1500 // spans single-page and multi-page records
		m := []byte(fmt.Sprintf("meta-%d", seq))
		p := deterministicPayload(pLen, seq)
		r2, err := st.AppendPageAligned(1, seq, uint32(100+i), m, p)
		if err != nil {
			t.Fatalf("AppendPageAligned(rem=%d): %v", rem, err)
		}
		if r2.Offset%PageSize != 0 {
			t.Fatalf("AppendPageAligned(rem=%d) returned unaligned offset %d", rem, r2.Offset)
		}
		rec := wantRec{ref: r2, walSeq: seq, flags: uint32(100 + i), meta: m, payload: p}
		alignedRecs = append(alignedRecs, rec)
		allRecs = append(allRecs, rec)
	}

	// Also append an oversized page-aligned record (> 32 KiB target AND > 16 KiB pool tenant cap).
	seq++
	bigP := deterministicPayload(48<<10+513, seq)
	bigM := []byte("oversized-aligned")
	rBig, err := st.AppendPageAligned(1, seq, 777, bigM, bigP)
	if err != nil {
		t.Fatalf("AppendPageAligned oversized: %v", err)
	}
	if rBig.Offset != HeaderSize {
		t.Fatalf("oversized offset=%d want %d", rBig.Offset, HeaderSize)
	}
	alignedRecs = append(alignedRecs, wantRec{ref: rBig, walSeq: seq, flags: 777, meta: bigM, payload: bigP})
	allRecs = append(allRecs, wantRec{ref: rBig, walSeq: seq, flags: 777, meta: bigM, payload: bigP})

	ctx := context.Background()
	verifyAll := func(label string, s *Store) {
		t.Helper()
		for _, w := range alignedRecs {
			got, rerr := s.ReadRecordAtOffset(ctx, 1, w.ref.SegmentID, w.ref.Offset)
			if rerr != nil {
				t.Fatalf("[%s] ReadRecordAtOffset(seg=%d off=%d): %v", label, w.ref.SegmentID, w.ref.Offset, rerr)
			}
			if got.Ref != w.ref || got.WALSeq != w.walSeq || got.Flags != w.flags ||
				!bytes.Equal(got.Meta, w.meta) || !bytes.Equal(got.Payload, w.payload) {
				t.Fatalf("[%s] ReadRecordAtOffset mismatch for seg=%d off=%d", label, w.ref.SegmentID, w.ref.Offset)
			}
		}
		for _, w := range allRecs {
			got, rerr := s.ReadRecord(ctx, 1, w.ref)
			if rerr != nil {
				t.Fatalf("[%s] ReadRecord(seg=%d off=%d): %v", label, w.ref.SegmentID, w.ref.Offset, rerr)
			}
			if !bytes.Equal(got.Payload, w.payload) {
				t.Fatalf("[%s] ReadRecord payload mismatch seg=%d off=%d", label, w.ref.SegmentID, w.ref.Offset)
			}
		}
		if pool.InUseBytes() != 0 {
			t.Fatalf("[%s] pool leaked %d bytes", label, pool.InUseBytes())
		}
	}

	// Verify while active segment is still unsealed (in-buffer + flushed + sealed).
	verifyAll("pre-seal", st)

	// Invalid offset checks must return ErrOffsetOutOfRange without halting.
	if _, err := st.ReadRecordAtOffset(ctx, 1, rBig.SegmentID, 0); !errors.Is(err, ErrOffsetOutOfRange) {
		t.Fatalf("offset=0: got %v, want ErrOffsetOutOfRange", err)
	}
	if _, err := st.ReadRecordAtOffset(ctx, 1, rBig.SegmentID, HeaderSize+1); !errors.Is(err, ErrOffsetOutOfRange) {
		t.Fatalf("unaligned offset: got %v, want ErrOffsetOutOfRange", err)
	}
	if st.HaltedErr() != nil {
		t.Fatalf("invalid offset halted store: %v", st.HaltedErr())
	}

	// Seal all, scrub all segments, and verify every segment passes VerifySegment.
	if _, err := st.SealAll(); err != nil {
		t.Fatalf("SealAll: %v", err)
	}
	verifyAll("post-seal", st)

	for _, info := range st.ListSegments() {
		if err := st.VerifySegment(info.SegmentID); err != nil {
			t.Fatalf("VerifySegment(%d): %v", info.SegmentID, err)
		}
		for {
			res, serr := st.ScrubNextSegment(ctx, 8<<10)
			if serr != nil || res.Corrupt {
				t.Fatalf("ScrubNextSegment: res=%+v err=%v", res, serr)
			}
			if res.SegmentCompleted {
				break
			}
		}
	}

	// Reopen and verify all records survive cleanly.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := Open(Config{
		FS:                 disk,
		IOPoolSyncMode:     true,
		ReadPool:           pool,
		SegmentTargetBytes: 32 << 10,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer st2.Close()
	verifyAll("post-reopen", st2)

	// Corrupt payload byte on disk and verify ReadRecordAtOffset returns ErrCorruptRecord and latches ErrColdHalted.
	f, err := disk.Open(segmentFileName(rBig.SegmentID))
	if err != nil {
		t.Fatalf("open seg for corruption: %v", err)
	}
	var page [PageSize]byte
	if _, err := f.Pread(page[:], HeaderSize+PageSize); err != nil {
		_ = f.Close()
		t.Fatalf("Pread corrupt target: %v", err)
	}
	page[0] ^= 0xFF
	if _, err := f.Pwrite(page[:], HeaderSize+PageSize); err != nil {
		_ = f.Close()
		t.Fatalf("Pwrite corrupt target: %v", err)
	}
	_ = f.Close()
	if _, err := st2.ReadRecordAtOffset(ctx, 1, rBig.SegmentID, rBig.Offset); !errors.Is(err, ErrCorruptRecord) {
		t.Fatalf("corrupted ReadRecordAtOffset = %v, want ErrCorruptRecord", err)
	}
	if st2.HaltedErr() == nil {
		t.Fatalf("corrupted ReadRecordAtOffset must latch ErrColdHalted")
	}
}

func TestScrubAndForEachRecordOversizedLinearAllocs(t *testing.T) {
	disk := newAlignedSimFS(111)
	// 1 MiB per-tenant cap << 16 MiB oversized record!
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   2 << 20,
		MaxTenantBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	st, err := Open(Config{
		FS:                 disk,
		IOPoolSyncMode:     true,
		ReadPool:           pool,
		SegmentTargetBytes: 4 << 20, // 4 MiB target -> 16 MiB record uses SegFlagOversizedSingle
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const payloadSize = 16 << 20 // 16 MiB
	meta := []byte("oversized-16mib-meta")
	payload := deterministicPayload(payloadSize, 2026)

	ref, err := st.AppendPageAligned(1, 42, 7, meta, payload)
	if err != nil {
		t.Fatalf("AppendPageAligned(16MiB): %v", err)
	}
	if ref.Offset != HeaderSize {
		t.Fatalf("ref.Offset = %d, want %d", ref.Offset, HeaderSize)
	}
	info, ok := st.SegmentInfo(ref.SegmentID)
	if !ok || !info.Sealed || info.Flags&SegFlagOversizedSingle == 0 {
		t.Fatalf("expected sealed oversized segment, got ok=%v info=%+v", ok, info)
	}

	ctx := context.Background()

	// 1. ReadRecord & ReadRecordAtOffset succeed via chunked ReadBufferPool (peak <= 1 MiB!).
	got, err := st.ReadRecord(ctx, 1, ref)
	if err != nil {
		t.Fatalf("ReadRecord(16MiB): %v", err)
	}
	if !bytes.Equal(got.Meta, meta) || !bytes.Equal(got.Payload, payload) {
		t.Fatalf("ReadRecord(16MiB) mismatch")
	}
	got = Record{}

	gotAt, err := st.ReadRecordAtOffset(ctx, 1, ref.SegmentID, ref.Offset)
	if err != nil {
		t.Fatalf("ReadRecordAtOffset(16MiB): %v", err)
	}
	if gotAt.Ref != ref || !bytes.Equal(gotAt.Meta, meta) || !bytes.Equal(gotAt.Payload, payload) {
		t.Fatalf("ReadRecordAtOffset(16MiB) mismatch")
	}
	gotAt = Record{}

	if pool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes", pool.InUseBytes())
	}
	if pool.PeakBytes() > 1<<20 {
		t.Fatalf("ReadBufferPool PeakBytes=%d exceeded 1 MiB tenant cap", pool.PeakBytes())
	}

	// 2. ScrubNextSegment across the entire 16 MiB segment must allocate O(1)/O(N), NOT O(N^2) (~2.1 GiB)!
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	var totalVerified uint64
	for {
		res, serr := st.ScrubNextSegment(ctx, 2<<20)
		if serr != nil || res.Corrupt {
			t.Fatalf("ScrubNextSegment: res=%+v err=%v", res, serr)
		}
		totalVerified += res.RecordsVerified
		if res.SegmentCompleted {
			break
		}
	}
	runtime.ReadMemStats(&mAfter)
	scrubAlloc := mAfter.TotalAlloc - mBefore.TotalAlloc
	if totalVerified != 1 {
		t.Fatalf("ScrubNextSegment verified %d records, want 1", totalVerified)
	}
	// Streaming CRC verification uses O(1) memory; allow generous headroom for test/race overhead (< 32 MiB << 2.1 GiB).
	const maxScrubAlloc = 32 << 20
	if scrubAlloc > maxScrubAlloc {
		t.Fatalf("ScrubNextSegment allocated %d bytes (> %d); O(N^2) carry regression!", scrubAlloc, maxScrubAlloc)
	}
	t.Logf("ScrubNextSegment(16MiB) TotalAlloc = %d bytes (%.2fx record size)", scrubAlloc, float64(scrubAlloc)/float64(payloadSize))

	// 3. RelocateHandle.ForEachRecord across the 16 MiB segment must allocate O(N) (<= 3x), NOT O(N^2) (~2.1 GiB)!
	rh, err := st.BeginRelocate(ref.SegmentID)
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}
	defer rh.Abort()

	runtime.GC()
	runtime.ReadMemStats(&mBefore)
	seen := 0
	if err := rh.ForEachRecordContext(ctx, 1, func(r PayloadRef, walSeq uint64, m, p []byte) error {
		seen++
		if r != ref || walSeq != 42 || !bytes.Equal(m, meta) || !bytes.Equal(p, payload) {
			return fmt.Errorf("ForEachRecord mismatch")
		}
		return nil
	}); err != nil {
		t.Fatalf("ForEachRecordContext(16MiB): %v", err)
	}
	runtime.ReadMemStats(&mAfter)
	forEachAlloc := mAfter.TotalAlloc - mBefore.TotalAlloc
	if seen != 1 {
		t.Fatalf("ForEachRecord yielded %d records, want 1", seen)
	}
	// Single pre-allocated record buffer + owned payload slice = ~1x (16 MiB); allow <= 3x (48 MiB) headroom.
	const maxForEachAlloc = 48 << 20
	if forEachAlloc > maxForEachAlloc {
		t.Fatalf("ForEachRecord allocated %d bytes (> %d); O(N^2) carry regression!", forEachAlloc, maxForEachAlloc)
	}
	t.Logf("ForEachRecord(16MiB) TotalAlloc = %d bytes (%.2fx record size)", forEachAlloc, float64(forEachAlloc)/float64(payloadSize))
}

func TestSharedFDCacheMultiStoreChurnRace(t *testing.T) {
	const (
		numStores = 16
		maxOpen   = 4
	)
	sharedFD := NewSharedFDCache(maxOpen)
	defer sharedFD.Close()

	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   512 << 10,
		MaxTenantBytes: 128 << 10,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	stores := make([]*Store, numStores)
	for i := 0; i < numStores; i++ {
		disk := newAlignedSimFS(uint64(500 + i))
		st, err := Open(Config{
			FS:                 disk,
			IOPoolSyncMode:     true,
			ReadPool:           pool,
			SharedFDCache:      sharedFD,
			PartitionID:        uint32(i + 1),
			Epoch:              1,
			SegmentTargetBytes: 24 << 10,
			FlushThreshold:     PageSize,
		})
		if err != nil {
			t.Fatalf("Open store %d: %v", i, err)
		}
		stores[i] = st
	}

	var errCount atomic.Int64
	reportErr := func(format string, args ...any) {
		errCount.Add(1)
		t.Errorf(format, args...)
	}

	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < numStores; i++ {
		wg.Add(1)
		go func(idx int, st *Store) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(idx*97 + 13)))
			tenantID := uint64(idx + 1)

			type recItem struct {
				ref     PayloadRef
				aligned bool
				payload []byte
			}
			var mu sync.Mutex
			var recs []recItem

			// Concurrent writer + reader + scrubber + relocator per store.
			var inner sync.WaitGroup
			inner.Add(3)

			// Goroutine 1: Append & AppendPageAligned (normal + oversized) + Seal.
			go func() {
				defer inner.Done()
				for step := 1; step <= 20; step++ {
					aligned := step%2 == 0
					var p []byte
					if step%7 == 0 {
						p = deterministicPayload(32<<10+step, uint64(idx*1000+step))
					} else {
						p = deterministicPayload(512+rng.Intn(3000), uint64(idx*1000+step))
					}
					var ref PayloadRef
					var aerr error
					if aligned {
						ref, aerr = st.AppendPageAligned(1, uint64(step), uint32(step), nil, p)
					} else {
						ref, aerr = st.Append(1, uint64(step), uint32(step), nil, p)
					}
					if aerr != nil {
						reportErr("store %d step %d Append: %v", idx, step, aerr)
						return
					}
					mu.Lock()
					recs = append(recs, recItem{ref: ref, aligned: aligned || ref.Offset%PageSize == 0, payload: p})
					mu.Unlock()
					if step%5 == 0 {
						if _, _, serr := st.Seal(1); serr != nil {
							reportErr("store %d Seal: %v", idx, serr)
							return
						}
					}
				}
				if _, _, serr := st.Seal(1); serr != nil {
					reportErr("store %d final Seal: %v", idx, serr)
				}
			}()

			// Goroutine 2: Concurrent ReadRecord + ReadRecordAtOffset + ScrubNextSegment.
			go func() {
				defer inner.Done()
				for iter := 0; iter < 30; iter++ {
					mu.Lock()
					var item recItem
					hasItem := len(recs) > 0
					if hasItem {
						item = recs[iter%len(recs)]
					}
					mu.Unlock()

					if hasItem {
						got, rerr := st.ReadRecord(ctx, tenantID, item.ref)
						if rerr != nil && !errors.Is(rerr, ErrSegmentNotFound) {
							reportErr("store %d ReadRecord: %v", idx, rerr)
							return
						}
						if rerr == nil && !bytes.Equal(got.Payload, item.payload) {
							reportErr("store %d ReadRecord payload mismatch", idx)
							return
						}
						if item.aligned {
							gotAt, rerr := st.ReadRecordAtOffset(ctx, tenantID, item.ref.SegmentID, item.ref.Offset)
							if rerr != nil && !errors.Is(rerr, ErrSegmentNotFound) {
								reportErr("store %d ReadRecordAtOffset: %v", idx, rerr)
								return
							}
							if rerr == nil && !bytes.Equal(gotAt.Payload, item.payload) {
								reportErr("store %d ReadRecordAtOffset payload mismatch", idx)
								return
							}
						}
					}
					if _, serr := st.ScrubNextSegment(ctx, 16<<10); serr != nil {
						reportErr("store %d ScrubNextSegment: %v", idx, serr)
						return
					}
				}
			}()

			// Goroutine 3: Relocate & CommitRelocate oldest sealed segments.
			go func() {
				defer inner.Done()
				for iter := 0; iter < 8; iter++ {
					segs := st.ListSegments()
					for _, info := range segs {
						if !info.Sealed {
							continue
						}
						rh, rerr := st.BeginRelocate(info.SegmentID)
						if rerr != nil {
							continue
						}
						_ = rh.ForEachRecordContext(ctx, tenantID, func(PayloadRef, uint64, []byte, []byte) error {
							return nil
						})
						if cerr := st.CommitRelocate(rh); cerr != nil {
							reportErr("store %d CommitRelocate(%d): %v", idx, info.SegmentID, cerr)
						}
						_, _ = st.RecycleEligible()
						break
					}
					runtime.Gosched()
				}
			}()

			inner.Wait()
		}(i, stores[i])
	}
	wg.Wait()

	if errCount.Load() > 0 {
		t.Fatalf("multi-store churn encountered %d errors", errCount.Load())
	}

	midStats := sharedFD.Stats()
	if midStats.Misses == 0 || midStats.Evictions == 0 {
		t.Fatalf("expected active LRU misses & evictions across 16 stores with maxOpen=4, got %+v", midStats)
	}

	// Close all 16 stores concurrently to race closeStore against draining entries!
	var closeWG sync.WaitGroup
	for _, st := range stores {
		closeWG.Add(1)
		go func(s *Store) {
			defer closeWG.Done()
			if cerr := s.Close(); cerr != nil {
				reportErr("Close: %v", cerr)
			}
		}(st)
	}
	closeWG.Wait()

	finalStats := sharedFD.Stats()
	if finalStats.OpenCount != 0 || finalStats.DrainingCount != 0 || finalStats.StoreCount != 0 {
		t.Fatalf("SharedFDCache leaked entries after closing all 16 stores: %+v", finalStats)
	}
	if pool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes after closing all stores", pool.InUseBytes())
	}
	t.Logf("SharedFDCache final stats: %+v", finalStats)
}

func TestOversizedSingleRecordSegment_ENOSPCFooterNoResurrectAndEIONoUnlink(t *testing.T) {
	t.Run("ENOSPCFooterWritePowerLossDoesNotResurrect", func(t *testing.T) {
		disk := newAlignedSimFS(201)
		fs := newFaultInjectFS(disk)
		cfg := Config{
			FS:                 fs,
			IOPoolSyncMode:     true,
			SegmentTargetBytes: 32 << 10,
		}
		st, err := Open(cfg)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Create & sync normal active seg 1 so it survives PowerLossDropAll.
		normRef, err := st.Append(1, 1, 0, []byte("m1"), []byte("keep-me"))
		if err != nil {
			t.Fatalf("Append normal: %v", err)
		}
		if err := st.Sync(1); err != nil {
			t.Fatalf("Sync normal: %v", err)
		}

		// 300 KiB payload -> Pwrites: 0=header, 1=data chunk 1 (256 KiB), 2=data chunk 2, 3=metaBlock, 4=ftrPage.
		// Failing skip=4 hits ftrPage AFTER Fdatasync #1 + SyncDir persisted seg-000002.dat!
		bigPayload := deterministicPayload(300<<10+19, 201)
		fs.InjectPwrite(syscall.ENOSPC, 4, 1)
		_, err = st.AppendPageAligned(1, 2, 0, []byte("big"), bigPayload)
		fs.ClearFaults()
		if !errors.Is(err, ErrNoSpace) {
			t.Fatalf("expected ErrNoSpace on ftrPage ENOSPC, got %v", err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("ENOSPC on ftrPage must NOT halt store: %v", st.HaltedErr())
		}
		if segs := st.ListSegments(); len(segs) != 1 || segs[0].SegmentID != normRef.SegmentID {
			t.Fatalf("unexpected segments before crash: %+v", segs)
		}

		// Abrupt power loss immediately after ENOSPC: SyncDir during cleanup must
		// prevent seg-000002.dat from resurrecting on reopen!
		disk.Crash(sim.PowerLossDropAll)
		_ = st.Close()

		st2, err := Open(cfg)
		if err != nil {
			t.Fatalf("Reopen after PowerLossDropAll: %v", err)
		}
		defer st2.Close()

		segs := st2.ListSegments()
		if len(segs) != 1 || segs[0].SegmentID != normRef.SegmentID {
			t.Fatalf("failed oversized segment resurrected after PowerLossDropAll! segs=%+v", segs)
		}
		files, _ := disk.List()
		for _, name := range files {
			if id, ok := parseSegmentFileName(name); ok && id != normRef.SegmentID {
				t.Fatalf("resurrected segment file %q found on disk after PowerLossDropAll", name)
			}
		}
	})

	t.Run("FatalEIOOnOversizedWriteDoesNotUnlinkFile", func(t *testing.T) {
		disk := newAlignedSimFS(202)
		fs := newFaultInjectFS(disk)
		st, err := Open(Config{
			FS:                 fs,
			IOPoolSyncMode:     true,
			SegmentTargetBytes: 32 << 10,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		bigPayload := deterministicPayload(48<<10+13, 202)
		// skip=1: Page 0 header write + fsync succeeds (seg-000001.dat created),
		// then data write fails with fatal EIO. Must halt WITHOUT unlinking.
		fs.InjectPwrite(syscall.EIO, 1, 1)
		_, err = st.AppendPageAligned(1, 1, 0, []byte("m"), bigPayload)
		fs.ClearFaults()
		if !errors.Is(err, ErrColdHalted) || st.HaltedErr() == nil {
			t.Fatalf("fatal EIO = %v (halted=%v), want ErrColdHalted", err, st.HaltedErr())
		}
		files, _ := disk.List()
		found := false
		for _, name := range files {
			if name == segmentFileName(1) {
				found = true
			}
		}
		if !found {
			t.Fatalf("fatal EIO unlinked %s after halt; files=%v", segmentFileName(1), files)
		}
	})
}

func TestOversizedSingleRecordSegment_RejectsInvalidRecordCount(t *testing.T) {
	buildCraftedOversized := func(segID uint64, recCount uint64) []byte {
		hdrPage := encodeHeaderPage(segmentHeader{
			Version:     FormatVersion,
			SegmentID:   segID,
			PartitionID: 1,
			StreamKind:  1,
			Flags:       SegFlagOversizedSingle,
			Epoch:       1,
		})

		var dataPages []byte
		var metaBuf []byte
		validEnd := uint64(HeaderSize)
		if recCount > 0 {
			for i := uint64(0); i < recCount; i++ {
				payload := []byte(fmt.Sprintf("payload-%d", i))
				recLen := uint32(RecordHeaderSize + len(payload))
				rec := make([]byte, recLen)
				off := uint32(validEnd)
				pcrc := encodeRecordInto(rec, segID, off, i+1, 0, nil, payload)
				dataPages = append(dataPages, rec...)
				metaBuf = appendRecordMetaEntry(metaBuf, off, recLen, pcrc, i+1, 0, nil)
				validEnd += uint64(recLen)
			}
			alignedData := alignUpInt(len(dataPages), PageSize)
			if alignedData > len(dataPages) {
				dataPages = append(dataPages, make([]byte, alignedData-len(dataPages))...)
			}
		}

		var metaBlock []byte
		var metaOff uint64
		var metaLen uint32
		var metaCRC uint32
		if len(metaBuf) > 0 {
			metaOff = uint64(HeaderSize + len(dataPages))
			metaLen = uint32(len(metaBuf))
			metaCRC = crc32.Checksum(metaBuf, crc32cTable)
			metaBlock = make([]byte, alignUpInt(len(metaBuf), PageSize))
			copy(metaBlock, metaBuf)
		}

		body := make([]byte, 0, HeaderSize+len(dataPages)+len(metaBlock)+FooterSize)
		body = append(body, hdrPage[:]...)
		body = append(body, dataPages...)
		body = append(body, metaBlock...)
		fullCRC := crc32.Checksum(body, crc32cTable)

		ftrPage := encodeFooterPage(segmentFooter{
			Version:         FooterFormatVersionV2,
			SegmentID:       segID,
			RecordCount:     recCount,
			ValidEndOff:     validEnd,
			MinWALSeq:       1,
			MaxWALSeq:       recCount,
			FullFileCRC32C:  fullCRC,
			MetaIndexOff:    metaOff,
			MetaIndexLen:    metaLen,
			MetaIndexCRC32C: metaCRC,
		})
		body = append(body, ftrPage[:]...)
		return body
	}

	for _, badCount := range []uint64{0, 2} {
		t.Run(fmt.Sprintf("RecordCount_%d", badCount), func(t *testing.T) {
			raw := buildCraftedOversized(1, badCount)

			// 1. ImportSegmentWriter.Finalize must reject with ErrCorruptSegment.
			impDisk := newAlignedSimFS(210 + badCount)
			st, err := Open(Config{FS: impDisk, IOPoolSyncMode: true})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer st.Close()
			w, err := st.NewImportSegmentWriter(1)
			if err != nil {
				t.Fatalf("NewImportSegmentWriter: %v", err)
			}
			if err := w.WriteChunk(0, raw); err != nil {
				t.Fatalf("WriteChunk: %v", err)
			}
			if _, err := w.Finalize(); !errors.Is(err, ErrCorruptSegment) {
				t.Fatalf("Import Finalize(recCount=%d) = %v, want ErrCorruptSegment", badCount, err)
			}

			// 2. Open recovery must also reject with ErrCorruptSegment.
			recDisk := newAlignedSimFS(220 + badCount)
			f, err := recDisk.Open(segmentFileName(1))
			if err != nil {
				t.Fatalf("disk.Open: %v", err)
			}
			if _, err := f.Pwrite(raw, 0); err != nil {
				t.Fatalf("Pwrite: %v", err)
			}
			if err := f.Fdatasync(); err != nil {
				t.Fatalf("Fdatasync: %v", err)
			}
			_ = f.Close()
			_ = recDisk.SyncDir()

			if _, err := Open(Config{FS: recDisk, IOPoolSyncMode: true}); !errors.Is(err, ErrCorruptSegment) {
				t.Fatalf("Open(recCount=%d) = %v, want ErrCorruptSegment", badCount, err)
			}
		})
	}
}

func TestScrubAndForEachRecord_ExactChunkBoundaries4KiB(t *testing.T) {
	// Force chunkBytes = PageSize (4096) in both ScrubNextSegment and
	// forEachSealedRecordChunked via a 4 KiB-capped ReadBufferPool.
	pool, err := NewReadBufferPool(ReadBufferPoolConfig{
		MaxNodeBytes:   PageSize,
		MaxTenantBytes: PageSize,
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	disk := newAlignedSimFS(230)
	st, err := Open(Config{
		FS:                 disk,
		IOPoolSyncMode:     true,
		ReadPool:           pool,
		SegmentTargetBytes: 128 << 10,
		FlushThreshold:     PageSize,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	type wantRec struct {
		ref     PayloadRef
		walSeq  uint64
		flags   uint32
		meta    []byte
		payload []byte
	}
	var want []wantRec
	seq := uint64(0)
	appendWant := func(aligned bool, meta, payload []byte) PayloadRef {
		t.Helper()
		seq++
		var ref PayloadRef
		var aerr error
		if aligned {
			ref, aerr = st.AppendPageAligned(1, seq, uint32(seq), meta, payload)
		} else {
			ref, aerr = st.Append(1, seq, uint32(seq), meta, payload)
		}
		if aerr != nil {
			t.Fatalf("append(seq=%d aligned=%v): %v", seq, aligned, aerr)
		}
		want = append(want, wantRec{ref: ref, walSeq: seq, flags: uint32(seq), meta: meta, payload: payload})
		return ref
	}

	// Case 1: 0-byte meta & 0-byte payload right at start of chunk 0 (offset 4096, len 32 -> end 4128).
	appendWant(false, nil, nil)

	// Case 2: Fill to 4096 - 12 (offset 8180) so the next 32 B header is split (12 B in chunk 0, 20 B in chunk 1),
	// with a 0-byte meta & 0-byte payload record!
	// Current offset = 4096 + 32 = 4128. Need to reach 8180 -> 4052 bytes -> payload = 4052 - 32 = 4020.
	rFill1 := appendWant(false, nil, deterministicPayload(4020, 1))
	if rFill1.Offset+rFill1.Length != 2*PageSize-12 {
		t.Fatalf("unexpected fill1 end: %d want %d", rFill1.Offset+rFill1.Length, 2*PageSize-12)
	}
	rSplitEmpty := appendWant(false, nil, nil)
	if rSplitEmpty.Offset != 2*PageSize-12 {
		t.Fatalf("split empty offset = %d, want %d", rSplitEmpty.Offset, 2*PageSize-12)
	}

	// Case 3: Split 32 B header WITH non-empty meta & payload spanning into next chunk.
	// Current offset = 2*PageSize + 20. Fill to 3*PageSize - 10 -> span = 4096 - 30 = 4066 -> payload = 4034.
	appendWant(false, nil, deterministicPayload(4034, 2))
	rSplitFull := appendWant(false, []byte("split-hdr-meta"), deterministicPayload(128, 3))
	if rSplitFull.Offset != 3*PageSize-10 {
		t.Fatalf("split full offset = %d, want %d", rSplitFull.Offset, 3*PageSize-10)
	}

	// Case 4: Meta spanning a 4 KiB chunk boundary (record starts at 4*PageSize - 48: 32 B hdr + 16 B meta in chunk 2,
	// remaining 32 B meta + 64 B payload in chunk 3).
	curEnd := rSplitFull.Offset + rSplitFull.Length
	fillToMetaSpan := (4*PageSize - 48) - curEnd
	appendWant(false, nil, deterministicPayload(int(fillToMetaSpan)-RecordHeaderSize, 4))
	rMetaSpan := appendWant(false, deterministicPayload(48, 5), deterministicPayload(64, 6))
	if rMetaSpan.Offset != 4*PageSize-48 {
		t.Fatalf("meta-span offset = %d, want %d", rMetaSpan.Offset, 4*PageSize-48)
	}

	// Case 5: < 4 B zero tail at a 4 KiB chunk boundary (end at 5*PageSize - 2, then AppendPageAligned).
	curEnd = rMetaSpan.Offset + rMetaSpan.Length
	fillToZeroTail := (5*PageSize - 2) - curEnd
	appendWant(false, nil, deterministicPayload(int(fillToZeroTail)-RecordHeaderSize, 7))
	rAfterZeroTail := appendWant(true, []byte("after-2b-zero"), deterministicPayload(100, 8))
	if rAfterZeroTail.Offset != 5*PageSize {
		t.Fatalf("after-2b-zero offset = %d, want %d", rAfterZeroTail.Offset, 5*PageSize)
	}

	// Case 6: PadMagic at a 4 KiB chunk boundary (end at 6*PageSize - 16, then AppendPageAligned).
	curEnd = rAfterZeroTail.Offset + rAfterZeroTail.Length
	fillToPadMagic := (6*PageSize - 16) - curEnd
	appendWant(false, nil, deterministicPayload(int(fillToPadMagic)-RecordHeaderSize, 9))
	rAfterPadMagic := appendWant(true, []byte("after-padmagic"), deterministicPayload(PageSize+333, 10))
	if rAfterPadMagic.Offset != 6*PageSize {
		t.Fatalf("after-padmagic offset = %d, want %d", rAfterPadMagic.Offset, 6*PageSize)
	}

	info, sealed, err := st.Seal(1)
	if err != nil || !sealed {
		t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
	}

	ctx := context.Background()
	// 1. Scrub incrementally 4 KiB at a time and verify exact record count.
	var scrubbed uint64
	for {
		res, serr := st.ScrubNextSegment(ctx, PageSize)
		if serr != nil || res.Corrupt {
			t.Fatalf("ScrubNextSegment: res=%+v err=%v", res, serr)
		}
		scrubbed += res.RecordsVerified
		if res.SegmentCompleted {
			break
		}
	}
	if scrubbed != uint64(len(want)) {
		t.Fatalf("ScrubNextSegment verified %d records, want %d", scrubbed, len(want))
	}

	// 2. ForEachRecord via RelocateHandle at 4 KiB chunks and verify every record byte-for-byte.
	rh, err := st.BeginRelocate(info.SegmentID)
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}
	idx := 0
	if err := rh.ForEachRecordContext(ctx, 1, func(ref PayloadRef, walSeq uint64, meta, payload []byte) error {
		if idx >= len(want) {
			return fmt.Errorf("extra record %d", idx)
		}
		w := want[idx]
		idx++
		if ref != w.ref || walSeq != w.walSeq || !bytes.Equal(meta, w.meta) || !bytes.Equal(payload, w.payload) {
			return fmt.Errorf("record %d mismatch: got ref=%+v seq=%d, want ref=%+v seq=%d", idx-1, ref, walSeq, w.ref, w.walSeq)
		}
		return nil
	}); err != nil {
		t.Fatalf("ForEachRecordContext: %v", err)
	}
	rh.Abort()
	if idx != len(want) {
		t.Fatalf("ForEachRecord yielded %d records, want %d", idx, len(want))
	}
	if pool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes", pool.InUseBytes())
	}

	// 3. Truncated tail rejection (both <32 B partial header and >32 B partial body)
	// on BOTH ScrubNextSegment and ForEachRecord.
	for _, tc := range []struct {
		name         string
		trailingData []byte
	}{
		{"TruncatedHeader12B", make([]byte, 12)},
		{"TruncatedBody64B", func() []byte {
			b := make([]byte, 64)
			binary.LittleEndian.PutUint32(b[0:4], RecordMagic)
			binary.LittleEndian.PutUint32(b[4:8], 256) // declares 256 B but ValidEndOff cuts at 64 B
			return b
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buildTruncatedSeg := func(d *sim.SimFS) {
				hdrPage := encodeHeaderPage(segmentHeader{
					Version:     FormatVersion,
					SegmentID:   1,
					PartitionID: 1,
					StreamKind:  1,
					Epoch:       1,
				})
				var dataPage [PageSize]byte
				copy(dataPage[:], tc.trailingData)
				validEnd := uint64(HeaderSize + len(tc.trailingData))
				body := append(hdrPage[:], dataPage[:]...)
				fullCRC := crc32.Checksum(body, crc32cTable)
				ftrPage := encodeFooterPage(segmentFooter{
					Version:        FormatVersion,
					SegmentID:      1,
					RecordCount:    0,
					ValidEndOff:    validEnd,
					FullFileCRC32C: fullCRC,
				})
				raw := append(body, ftrPage[:]...)
				f, ferr := d.Open(segmentFileName(1))
				if ferr != nil {
					t.Fatalf("disk.Open: %v", ferr)
				}
				if _, ferr := f.Pwrite(raw, 0); ferr != nil {
					t.Fatalf("Pwrite: %v", ferr)
				}
				_ = f.Fdatasync()
				_ = f.Close()
				_ = d.SyncDir()
			}

			// ScrubNextSegment must reject with ErrCorruptRecord and halt.
			d1 := newAlignedSimFS(240)
			buildTruncatedSeg(d1)
			s1, err := Open(Config{FS: d1, IOPoolSyncMode: true, ReadPool: pool})
			if err != nil {
				t.Fatalf("Open s1: %v", err)
			}
			defer s1.Close()
			res, serr := s1.ScrubNextSegment(ctx, 16<<10)
			if !errors.Is(serr, ErrCorruptRecord) || !res.Corrupt || s1.HaltedErr() == nil {
				t.Fatalf("ScrubNextSegment(%s): res=%+v err=%v halted=%v, want ErrCorruptRecord+halted",
					tc.name, res, serr, s1.HaltedErr())
			}

			// ForEachRecord must reject with ErrCorruptRecord and halt.
			d2 := newAlignedSimFS(241)
			buildTruncatedSeg(d2)
			s2, err := Open(Config{FS: d2, IOPoolSyncMode: true, ReadPool: pool})
			if err != nil {
				t.Fatalf("Open s2: %v", err)
			}
			defer s2.Close()
			rh2, err := s2.BeginRelocate(1)
			if err != nil {
				t.Fatalf("BeginRelocate: %v", err)
			}
			defer rh2.Abort()
			ferr := rh2.ForEachRecordContext(ctx, 1, func(PayloadRef, uint64, []byte, []byte) error { return nil })
			if !errors.Is(ferr, ErrCorruptRecord) || s2.HaltedErr() == nil {
				t.Fatalf("ForEachRecord(%s): err=%v halted=%v, want ErrCorruptRecord+halted",
					tc.name, ferr, s2.HaltedErr())
			}
		})
	}
}
