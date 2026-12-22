package coldlog

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type readCountingFS struct {
	sys.FileStore
	preadCalls atomic.Uint64
	preadBytes atomic.Uint64
}

func (f *readCountingFS) Open(name string) (sys.File, error) {
	file, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &readCountingFile{File: file, fs: f}, nil
}

type readCountingFile struct {
	sys.File
	fs *readCountingFS
}

func (f *readCountingFile) Pread(p []byte, off int64) (int, error) {
	n, err := f.File.Pread(p, off)
	if n > 0 {
		f.fs.preadCalls.Add(1)
		f.fs.preadBytes.Add(uint64(n))
	}
	return n, err
}

func assertMetaEntriesEqual(t *testing.T, got, want []RecordMetaEntry) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("entry count mismatch: got=%d want=%d", len(got), len(want))
	}
	for i := range want {
		if got[i].Ref != want[i].Ref {
			t.Fatalf("entry %d Ref mismatch: got=%+v want=%+v", i, got[i].Ref, want[i].Ref)
		}
		if got[i].WALSeq != want[i].WALSeq {
			t.Fatalf("entry %d WALSeq mismatch: got=%d want=%d", i, got[i].WALSeq, want[i].WALSeq)
		}
		if got[i].Flags != want[i].Flags {
			t.Fatalf("entry %d Flags mismatch: got=%#x want=%#x", i, got[i].Flags, want[i].Flags)
		}
		if !bytes.Equal(got[i].Meta, want[i].Meta) {
			t.Fatalf("entry %d Meta mismatch: got=%q want=%q", i, got[i].Meta, want[i].Meta)
		}
	}
}

func collectStoreRecordMeta(t *testing.T, st *Store, ctx context.Context, segID uint64) []RecordMetaEntry {
	t.Helper()
	var out []RecordMetaEntry
	if err := st.ForEachRecordMeta(ctx, segID, func(e RecordMetaEntry) error {
		out = append(out, e)
		return nil
	}); err != nil {
		t.Fatalf("Store.ForEachRecordMeta(%d): %v", segID, err)
	}
	return out
}

func collectRelocRecordMeta(t *testing.T, st *Store, ctx context.Context, segID uint64) ([]RecordMetaEntry, []RecordMetaEntry) {
	t.Helper()
	rh, err := st.BeginRelocate(segID)
	if err != nil {
		t.Fatalf("BeginRelocate(%d): %v", segID, err)
	}
	defer rh.Abort()

	var fromIndex []RecordMetaEntry
	if err := rh.ForEachRecordMeta(ctx, func(e RecordMetaEntry) error {
		fromIndex = append(fromIndex, e)
		return nil
	}); err != nil {
		t.Fatalf("RelocateHandle.ForEachRecordMeta(%d): %v", segID, err)
	}

	var fromRecords []RecordMetaEntry
	if err := rh.ForEachRecordContext(ctx, 0, func(ref PayloadRef, walSeq uint64, meta, _ []byte) error {
		rec, rerr := st.ReadRecord(ctx, 0, ref)
		if rerr != nil {
			return rerr
		}
		fromRecords = append(fromRecords, RecordMetaEntry{
			Ref:    ref,
			WALSeq: walSeq,
			Flags:  rec.Flags,
			Meta:   meta,
		})
		return nil
	}); err != nil {
		t.Fatalf("RelocateHandle.ForEachRecordContext(%d): %v", segID, err)
	}
	return fromIndex, fromRecords
}

func TestV2MetaIndexRoundTripAndEquivalence(t *testing.T) {
	t.Run("SingleAndVariableMetaAndSyncPad", func(t *testing.T) {
		fs := newAlignedSimFS(30101)
		st := openTestStore(t, fs, nil, 64*PageSize, nil)
		defer st.Close()

		// Segment 1: single record with empty meta & empty payload.
		refEmpty, err := st.Append(1, 1, 0x11, nil, nil)
		if err != nil {
			t.Fatalf("Append empty: %v", err)
		}
		info1, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal 1: sealed=%v err=%v", sealed, err)
		}
		if info1.MetaIndexLen != metaIndexEntryFixedSize {
			t.Fatalf("seg1 MetaIndexLen=%d want %d", info1.MetaIndexLen, metaIndexEntryFixedSize)
		}
		want1 := []RecordMetaEntry{{Ref: refEmpty, WALSeq: 1, Flags: 0x11, Meta: nil}}
		assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st, context.Background(), info1.SegmentID), want1)
		gotReloc1, fromRecs1 := collectRelocRecordMeta(t, st, context.Background(), info1.SegmentID)
		assertMetaEntriesEqual(t, gotReloc1, want1)
		assertMetaEntriesEqual(t, fromRecs1, want1)

		// Segment 2: variable meta lengths, multi-page payload, mid-segment Sync (PadMagic).
		var want2 []RecordMetaEntry
		specs := []struct {
			walSeq     uint64
			flags      uint32
			meta       []byte
			payloadLen int
			syncAfter  bool
		}{
			{10, 0x00000001, nil, 0, false},
			{11, 0x00000002, []byte("a"), 512, true},
			{12, 0xdeadbeef, bytes.Repeat([]byte("M"), 17), 5000, false},
			{13, 0x0000c0de, bytes.Repeat([]byte("K"), 128), 100, true},
			{14, 0xffffffff, bytes.Repeat([]byte("V"), 2000), 9000, false},
		}
		for i, sp := range specs {
			payload := bytes.Repeat([]byte{byte('A' + i)}, sp.payloadLen)
			ref, err := st.Append(1, sp.walSeq, sp.flags, sp.meta, payload)
			if err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			want2 = append(want2, RecordMetaEntry{
				Ref:    ref,
				WALSeq: sp.walSeq,
				Flags:  sp.flags,
				Meta:   append([]byte(nil), sp.meta...),
			})
			if sp.syncAfter {
				if err := st.Sync(1); err != nil {
					t.Fatalf("Sync after %d: %v", i, err)
				}
			}
		}
		info2, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal 2: sealed=%v err=%v", sealed, err)
		}
		if info2.MetaIndexOff != alignUpU64(info2.ValidEndOff, PageSize) {
			t.Fatalf("seg2 MetaIndexOff=%d want %d", info2.MetaIndexOff, alignUpU64(info2.ValidEndOff, PageSize))
		}
		if alignUpU64(info2.MetaIndexOff+uint64(info2.MetaIndexLen), PageSize)+FooterSize != info2.FileSize {
			t.Fatalf("seg2 FileSize=%d inconsistent with MetaIndexOff=%d MetaIndexLen=%d",
				info2.FileSize, info2.MetaIndexOff, info2.MetaIndexLen)
		}

		assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st, context.Background(), info2.SegmentID), want2)
		gotReloc2, fromRecs2 := collectRelocRecordMeta(t, st, context.Background(), info2.SegmentID)
		assertMetaEntriesEqual(t, gotReloc2, want2)
		assertMetaEntriesEqual(t, fromRecs2, want2)

		// Verify callback can safely call Store methods without deadlocking ioWG/pool.
		var saw int
		err = st.ForEachRecordMeta(context.Background(), info2.SegmentID, func(e RecordMetaEntry) error {
			rec, rerr := st.ReadRecord(context.Background(), 0, e.Ref)
			if rerr != nil {
				return rerr
			}
			if rec.Flags != e.Flags || rec.WALSeq != e.WALSeq || !bytes.Equal(rec.Meta, e.Meta) {
				t.Fatalf("record mismatch inside callback: rec=%+v entry=%+v", rec, e)
			}
			saw++
			return nil
		})
		if err != nil || saw != len(want2) {
			t.Fatalf("callback Store.ReadRecord: saw=%d want=%d err=%v", saw, len(want2), err)
		}

		// Verify early error stop from callback does not halt store.
		stopErr := errors.New("stop-iteration")
		seenBeforeStop := 0
		err = st.ForEachRecordMeta(context.Background(), info2.SegmentID, func(e RecordMetaEntry) error {
			seenBeforeStop++
			if seenBeforeStop == 2 {
				return stopErr
			}
			return nil
		})
		if !errors.Is(err, stopErr) || seenBeforeStop != 2 {
			t.Fatalf("early stop: seen=%d err=%v", seenBeforeStop, err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("callback error unexpectedly halted store: %v", st.HaltedErr())
		}

		// Verify ScrubNextSegment and VerifySegment pass cleanly on both segments.
		for _, id := range []uint64{info1.SegmentID, info2.SegmentID} {
			if err := st.VerifySegment(id); err != nil {
				t.Fatalf("VerifySegment(%d): %v", id, err)
			}
		}
		for completed := 0; completed < 2; {
			res, serr := st.ScrubNextSegment(context.Background(), PageSize)
			if serr != nil || res.Corrupt {
				t.Fatalf("ScrubNextSegment: res=%+v err=%v", res, serr)
			}
			if res.SegmentCompleted {
				completed++
			}
		}

		// Reopen and re-verify.
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		st2 := openTestStore(t, fs, nil, 64*PageSize, nil)
		defer st2.Close()
		assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st2, context.Background(), info1.SegmentID), want1)
		assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st2, context.Background(), info2.SegmentID), want2)
	})

	t.Run("MultiPageMetaIndexWithSmallReadBufferPool", func(t *testing.T) {
		fs := newAlignedSimFS(30102)
		// MaxTenantBytes == 2*PageSize forces multi-chunk Meta Index reads when MetaIndexLen > 8 KiB.
		pool, err := NewReadBufferPool(ReadBufferPoolConfig{
			MaxNodeBytes:   4 * PageSize,
			MaxTenantBytes: 2 * PageSize,
		})
		if err != nil {
			t.Fatalf("NewReadBufferPool: %v", err)
		}
		st, err := Open(Config{
			FS:                 fs,
			IOPoolSyncMode:     true,
			ReadPool:           pool,
			SegmentTargetBytes: 64 * PageSize,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		// 120 records * (28 + 100) = 15,360 bytes -> 4 pages of Meta Index Block (> 2-page lease cap).
		var want []RecordMetaEntry
		for i := 0; i < 120; i++ {
			meta := bytes.Repeat([]byte{byte(i % 251)}, 100)
			payload := bytes.Repeat([]byte{byte((i + 7) % 251)}, 64)
			ref, err := st.Append(1, uint64(i+1), uint32(i), meta, payload)
			if err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			want = append(want, RecordMetaEntry{Ref: ref, WALSeq: uint64(i + 1), Flags: uint32(i), Meta: meta})
		}
		info, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
		}
		if info.MetaIndexLen <= 2*PageSize {
			t.Fatalf("expected multi-page MetaIndexLen > %d, got %d", 2*PageSize, info.MetaIndexLen)
		}

		assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st, context.Background(), info.SegmentID), want)
		gotReloc, fromRecs := collectRelocRecordMeta(t, st, context.Background(), info.SegmentID)
		assertMetaEntriesEqual(t, gotReloc, want)
		assertMetaEntriesEqual(t, fromRecs, want)
		if pool.InUseBytes() != 0 {
			t.Fatalf("ReadBufferPool leaked %d bytes", pool.InUseBytes())
		}
	})

	t.Run("ENOSPCAfterAppendRollsBackMetaIndexBuf", func(t *testing.T) {
		fs := newAlignedSimFS(30103)
		st, err := Open(Config{
			FS:                 fs,
			IOPoolSyncMode:     true,
			SegmentTargetBytes: 16 * PageSize,
			FlushThreshold:     2 * PageSize,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		ref1, err := st.Append(1, 1, 7, []byte("m1"), bytes.Repeat([]byte("A"), 1000))
		if err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		// Force ENOSPC on the next flush (triggered by a record pushing buf >= FlushThreshold).
		fs.SetCapacityLimit(2 * PageSize)
		_, err = st.Append(1, 2, 8, []byte("m2-fail"), bytes.Repeat([]byte("B"), 3*PageSize))
		if !errors.Is(err, ErrNoSpace) {
			t.Fatalf("expected ErrNoSpace, got %v", err)
		}
		fs.SetCapacityLimit(0) // remove limit

		ref3, err := st.Append(1, 3, 9, []byte("m3"), bytes.Repeat([]byte("C"), 500))
		if err != nil {
			t.Fatalf("Append 3: %v", err)
		}
		info, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
		}
		want := []RecordMetaEntry{
			{Ref: ref1, WALSeq: 1, Flags: 7, Meta: []byte("m1")},
			{Ref: ref3, WALSeq: 3, Flags: 9, Meta: []byte("m3")},
		}
		assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st, context.Background(), info.SegmentID), want)
	})
}

func TestV2UserFooterLifecycleAndImmutability(t *testing.T) {
	t.Run("BuildRoundTripMaxSizeAndDefensiveCopy", func(t *testing.T) {
		fs := newAlignedSimFS(30201)
		var capturedSealMeta SealMeta
		var nextFooter []byte
		var nextErr error
		var callerOwned []byte

		openWith := func() *Store {
			st, err := Open(Config{
				FS:                 fs,
				IOPoolSyncMode:     true,
				PartitionID:        42,
				Epoch:              7,
				SegmentTargetBytes: 16 * PageSize,
				BuildUserFooter: func(sm SealMeta) ([]byte, error) {
					capturedSealMeta = sm
					if nextErr != nil {
						return nil, nextErr
					}
					callerOwned = make([]byte, len(nextFooter))
					copy(callerOwned, nextFooter)
					return callerOwned, nil
				},
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			return st
		}

		st := openWith()

		// 1. Empty UserFooter.
		if _, err := st.Append(1, 10, 1, []byte("m0"), []byte("p0")); err != nil {
			t.Fatalf("Append 1: %v", err)
		}
		nextFooter = nil
		infoEmpty, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal empty footer: sealed=%v err=%v", sealed, err)
		}
		if len(infoEmpty.UserFooter) != 0 {
			t.Fatalf("expected empty UserFooter, got %d bytes", len(infoEmpty.UserFooter))
		}
		if capturedSealMeta.PartitionID != 42 || capturedSealMeta.Epoch != 7 || capturedSealMeta.RecordCount != 1 || len(capturedSealMeta.Entries) != 1 {
			t.Fatalf("unexpected SealMeta: %+v", capturedSealMeta)
		}

		// 2. Reject > MaxUserFooterBytes cleanly without halting store.
		if _, err := st.Append(1, 20, 2, []byte("m1"), []byte("p1")); err != nil {
			t.Fatalf("Append 2: %v", err)
		}
		nextFooter = bytes.Repeat([]byte("X"), MaxUserFooterBytes+1)
		if _, _, err := st.Seal(1); !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ErrUserFooterTooLarge) {
			t.Fatalf("expected ErrInvalidConfig+ErrUserFooterTooLarge, got %v", err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("oversized UserFooter must not halt store: %v", st.HaltedErr())
		}

		// 3. Reject callback error cleanly without halting store.
		cbErr := errors.New("custom-build-err")
		nextFooter = nil
		nextErr = cbErr
		if _, _, err := st.Seal(1); !errors.Is(err, cbErr) {
			t.Fatalf("expected custom callback error, got %v", err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("BuildUserFooter error must not halt store: %v", st.HaltedErr())
		}
		nextErr = nil

		// 4. Max-size 2048 B UserFooter succeeds and is immune to caller mutation.
		maxFooter := make([]byte, MaxUserFooterBytes)
		for i := range maxFooter {
			maxFooter[i] = byte((i*31 + 13) & 0xff)
		}
		nextFooter = maxFooter
		infoMax, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal max footer: sealed=%v err=%v", sealed, err)
		}
		// Mutate the slice returned by BuildUserFooter.
		for i := range callerOwned {
			callerOwned[i] ^= 0xff
		}
		if !bytes.Equal(infoMax.UserFooter, maxFooter) {
			t.Fatalf("infoMax.UserFooter mutated or mismatched")
		}

		// Mutate slices returned by SegmentInfo, ListSegments, and RelocateHandle.Info.
		infoMax.UserFooter[0] ^= 0xaa
		gotInfo, ok := st.SegmentInfo(infoMax.SegmentID)
		if !ok || !bytes.Equal(gotInfo.UserFooter, maxFooter) {
			t.Fatalf("SegmentInfo UserFooter corrupted by caller mutation")
		}
		gotInfo.UserFooter[1] ^= 0x55

		listed := st.ListSegments()
		for _, li := range listed {
			if li.SegmentID == infoMax.SegmentID {
				if !bytes.Equal(li.UserFooter, maxFooter) {
					t.Fatalf("ListSegments UserFooter corrupted by caller mutation")
				}
				li.UserFooter[2] ^= 0x77
			}
		}

		rh, err := st.BeginRelocate(infoMax.SegmentID)
		if err != nil {
			t.Fatalf("BeginRelocate: %v", err)
		}
		rhInfo1 := rh.Info()
		if !bytes.Equal(rhInfo1.UserFooter, maxFooter) {
			t.Fatalf("RelocateHandle.Info #1 mismatch")
		}
		rhInfo1.UserFooter[3] ^= 0x99
		rhInfo2 := rh.Info()
		if !bytes.Equal(rhInfo2.UserFooter, maxFooter) {
			t.Fatalf("RelocateHandle.Info #2 mutated by caller")
		}
		rh.Abort()

		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen and verify UserFooter survives cleanly.
		st2 := openWith()
		defer st2.Close()
		reopened, ok := st2.SegmentInfo(infoMax.SegmentID)
		if !ok || !bytes.Equal(reopened.UserFooter, maxFooter) {
			t.Fatalf("reopened UserFooter mismatch: ok=%v len=%d", ok, len(reopened.UserFooter))
		}
		reopenedEmpty, ok := st2.SegmentInfo(infoEmpty.SegmentID)
		if !ok || len(reopenedEmpty.UserFooter) != 0 {
			t.Fatalf("reopened empty UserFooter mismatch: ok=%v len=%d", ok, len(reopenedEmpty.UserFooter))
		}
	})

	t.Run("SaveFooterPreservesV2UserFooterAndMetaIndexAcrossPowerLoss", func(t *testing.T) {
		disk := newAlignedSimFS(30202)
		fs := &syncHookFS{FileStore: disk}
		wantUF := []byte("v2-user-footer-survives-saveFooter")
		st, err := Open(Config{
			FS:             fs,
			IOPoolSyncMode: true,
			BuildUserFooter: func(sm SealMeta) ([]byte, error) {
				return wantUF, nil
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		ref, err := st.Append(1, 5, 0x33, []byte("meta-5"), []byte("payload-5"))
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := st.SyncAll(); err != nil {
			t.Fatalf("SyncAll: %v", err)
		}
		calls := 0
		fs.hook = func() error {
			calls++
			if calls == 2 {
				disk.InjectSyncError(syscall.EIO, 1)
			}
			return nil
		}
		if _, _, err := st.Seal(1); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("Seal = %v, want ErrColdHalted", err)
		}
		fs.hook = nil
		disk.Kill()
		_ = st.Close()

		// Reopen calls saveFooter on the last sealed segment.
		st2, err := Open(Config{FS: fs, IOPoolSyncMode: true})
		if err != nil {
			t.Fatalf("Open #2: %v", err)
		}
		disk.Crash(sim.PowerLossDropAll)
		_ = st2.Close()

		st3, err := Open(Config{FS: fs, IOPoolSyncMode: true})
		if err != nil {
			t.Fatalf("Open #3: %v", err)
		}
		defer st3.Close()
		info, ok := st3.SegmentInfo(ref.SegmentID)
		if !ok || !info.Sealed || !bytes.Equal(info.UserFooter, wantUF) || info.MetaIndexLen == 0 {
			t.Fatalf("post-crash segment info mismatch: ok=%v info=%+v", ok, info)
		}
		assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st3, context.Background(), ref.SegmentID), []RecordMetaEntry{
			{Ref: ref, WALSeq: 5, Flags: 0x33, Meta: []byte("meta-5")},
		})
		if err := st3.VerifySegment(ref.SegmentID); err != nil {
			t.Fatalf("VerifySegment after saveFooter power loss: %v", err)
		}
	})
}

func TestV2CrashBeforeSealRebuildsMetaIndexAndInvokesBuildUserFooter(t *testing.T) {
	fs := newAlignedSimFS(30301)
	st := openTestStore(t, fs, nil, 32*PageSize, nil)

	ref1, err := st.Append(1, 100, 0x01, []byte("pre-1"), bytes.Repeat([]byte("A"), 1200))
	if err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	ref2, err := st.Append(1, 101, 0x02, []byte("pre-2"), bytes.Repeat([]byte("B"), 1500))
	if err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	if err := st.Sync(1); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	// Crash before Seal!
	fs.Crash(sim.PowerLossDropAll)
	_ = st.Close()

	var seenEntries []RecordMetaEntry
	st2, err := Open(Config{
		FS:                 fs,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 32 * PageSize,
		BuildUserFooter: func(sm SealMeta) ([]byte, error) {
			seenEntries = append([]RecordMetaEntry(nil), sm.Entries...)
			var out [8]byte
			binary.LittleEndian.PutUint64(out[:], sm.RecordCount)
			return out[:], nil
		},
	})
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	defer st2.Close()

	ref3, err := st2.Append(1, 102, 0x03, []byte("post-3"), bytes.Repeat([]byte("C"), 900))
	if err != nil {
		t.Fatalf("Append post-crash: %v", err)
	}
	info, sealed, err := st2.Seal(1)
	if err != nil || !sealed {
		t.Fatalf("Seal post-crash: sealed=%v err=%v", sealed, err)
	}
	if info.SegmentID != ref1.SegmentID {
		t.Fatalf("expected recovered segment %d to be sealed, got %d", ref1.SegmentID, info.SegmentID)
	}

	want := []RecordMetaEntry{
		{Ref: ref1, WALSeq: 100, Flags: 0x01, Meta: []byte("pre-1")},
		{Ref: ref2, WALSeq: 101, Flags: 0x02, Meta: []byte("pre-2")},
		{Ref: ref3, WALSeq: 102, Flags: 0x03, Meta: []byte("post-3")},
	}
	assertMetaEntriesEqual(t, seenEntries, want)
	if len(info.UserFooter) != 8 || binary.LittleEndian.Uint64(info.UserFooter) != 3 {
		t.Fatalf("unexpected UserFooter: %x", info.UserFooter)
	}
	assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st2, context.Background(), info.SegmentID), want)
	gotReloc, fromRecs := collectRelocRecordMeta(t, st2, context.Background(), info.SegmentID)
	assertMetaEntriesEqual(t, gotReloc, want)
	assertMetaEntriesEqual(t, fromRecs, want)
	if err := st2.VerifySegment(info.SegmentID); err != nil {
		t.Fatalf("VerifySegment: %v", err)
	}
}

func TestV2CorruptionDetectionOpenScrubVerifyAndMetaRead(t *testing.T) {
	t.Run("MetaIndexAndPaddingCorruptionCaughtByMetaReadScrubAndVerify", func(t *testing.T) {
		cases := []struct {
			name   string
			offFn  func(info SegmentInfo) int64
			inMeta bool
		}{
			{
				name:   "MetaIndexPayloadByte",
				offFn:  func(info SegmentInfo) int64 { return int64(info.MetaIndexOff) + 12 },
				inMeta: true,
			},
			{
				name:   "MetaIndexTrailingZeroPadByte",
				offFn:  func(info SegmentInfo) int64 { return int64(info.MetaIndexOff) + int64(info.MetaIndexLen) + 5 },
				inMeta: true,
			},
			{
				name:   "DataTailZeroPadByte",
				offFn:  func(info SegmentInfo) int64 { return int64(info.ValidEndOff) + 7 },
				inMeta: false,
			},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fs := newAlignedSimFS(30400 + uint64(idx))
				st := openTestStore(t, fs, nil, 16*PageSize, nil)
				if _, err := st.Append(1, 1, 0x05, []byte("m1"), bytes.Repeat([]byte("A"), 500)); err != nil {
					t.Fatalf("Append 1: %v", err)
				}
				if _, err := st.Append(1, 2, 0x06, []byte("m2"), bytes.Repeat([]byte("B"), 500)); err != nil {
					t.Fatalf("Append 2: %v", err)
				}
				info, sealed, err := st.Seal(1)
				if err != nil || !sealed {
					t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
				}
				_ = st.Close()

				bitOff := tc.offFn(info)
				fs.InjectBitRot(segmentFileName(info.SegmentID), bitOff, 0x04)

				// 1. VerifySegment catches it.
				stVerify := openTestStore(t, fs, nil, 16*PageSize, nil)
				if verr := stVerify.VerifySegment(info.SegmentID); !errors.Is(verr, ErrCorruptSegment) {
					_ = stVerify.Close()
					t.Fatalf("%s: VerifySegment=%v, want ErrCorruptSegment", tc.name, verr)
				}
				_ = stVerify.Close()

				// 2. ScrubNextSegment catches it and latches ErrColdHalted.
				stScrub := openTestStore(t, fs, nil, 16*PageSize, nil)
				var scrubErr error
				var scrubRes ScrubResult
				for step := 0; step < 16; step++ {
					scrubRes, scrubErr = stScrub.ScrubNextSegment(context.Background(), PageSize)
					if scrubErr != nil {
						break
					}
					if scrubRes.SegmentCompleted {
						t.Fatalf("%s: ScrubNextSegment completed without detecting corruption", tc.name)
					}
				}
				if !errors.Is(scrubErr, ErrColdHalted) || !errors.Is(scrubErr, ErrCorruptSegment) || !scrubRes.Corrupt {
					_ = stScrub.Close()
					t.Fatalf("%s: ScrubNextSegment res=%+v err=%v, want ErrColdHalted+ErrCorruptSegment", tc.name, scrubRes, scrubErr)
				}
				_ = stScrub.Close()

				// 3. ForEachRecordMeta catches Meta Index / Meta Padding corruption and latches ErrColdHalted.
				if tc.inMeta {
					stMeta := openTestStore(t, fs, nil, 16*PageSize, nil)
					merr := stMeta.ForEachRecordMeta(context.Background(), info.SegmentID, func(RecordMetaEntry) error {
						t.Fatalf("%s: callback must not be invoked on corrupt meta index", tc.name)
						return nil
					})
					if !errors.Is(merr, ErrColdHalted) || !errors.Is(merr, ErrCorruptSegment) {
						_ = stMeta.Close()
						t.Fatalf("%s: ForEachRecordMeta=%v, want ErrColdHalted+ErrCorruptSegment", tc.name, merr)
					}
					if !errors.Is(stMeta.HaltedErr(), ErrColdHalted) {
						_ = stMeta.Close()
						t.Fatalf("%s: expected store halted after corrupt meta index", tc.name)
					}
					_ = stMeta.Close()
				}
			})
		}
	})

	t.Run("FooterV2BitflipsCaughtOnOpenAndScrub", func(t *testing.T) {
		uf := bytes.Repeat([]byte("U"), 300)
		cases := []struct {
			name    string
			relOff  int64
			xorMask byte
		}{
			{"MagicByte", 0, 0x01},
			{"VersionByte", 4, 0x02},
			{"SegmentIDByte", 8, 0x01},
			{"MetaIndexOffByte", 52, 0x10},
			{"MetaIndexLenByte", 60, 0x04},
			{"MetaIndexCRCByte", 64, 0x08},
			{"UserFooterLenShrinkByte", 68, 0x40},
			{"UserFooterLenOverflowByte", 70, 0x01},
			{"ReservedByte", 72, 0x01},
			{"FooterCRCByte", 76, 0x80},
			{"UserFooterByte", FooterV2FixedSize + 150, 0x01},
			{"UserFooterTrailingPadByte", FooterV2FixedSize + int64(len(uf)) + 13, 0x01},
			{"FarTailPadByte", FooterV2FixedSize + MaxUserFooterBytes + 17, 0x01},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fs := newAlignedSimFS(30500 + uint64(idx))
				st, err := Open(Config{
					FS:                 fs,
					IOPoolSyncMode:     true,
					SegmentTargetBytes: 16 * PageSize,
					BuildUserFooter:    func(SealMeta) ([]byte, error) { return uf, nil },
				})
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				if _, err := st.Append(1, 1, 0, []byte("m"), bytes.Repeat([]byte("Z"), 400)); err != nil {
					t.Fatalf("Append: %v", err)
				}
				info, sealed, err := st.Seal(1)
				if err != nil || !sealed {
					t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
				}

				bitOff := int64(info.FileSize) - FooterSize + tc.relOff
				fs.InjectBitRot(segmentFileName(info.SegmentID), bitOff, tc.xorMask)

				// Live ScrubNextSegment detects corruption and halts.
				var scrubErr error
				for step := 0; step < 16; step++ {
					res, serr := st.ScrubNextSegment(context.Background(), PageSize)
					if serr != nil {
						scrubErr = serr
						break
					}
					if res.SegmentCompleted {
						t.Fatalf("%s: ScrubNextSegment missed footer bitflip", tc.name)
					}
				}
				if !errors.Is(scrubErr, ErrColdHalted) || !errors.Is(scrubErr, ErrCorruptSegment) {
					_ = st.Close()
					t.Fatalf("%s: ScrubNextSegment=%v, want ErrColdHalted+ErrCorruptSegment", tc.name, scrubErr)
				}
				_ = st.Close()

				// Reopen fails closed immediately with ErrCorruptSegment.
				if _, err := Open(Config{
					FS:                 fs,
					IOPoolSyncMode:     true,
					SegmentTargetBytes: 16 * PageSize,
				}); !errors.Is(err, ErrCorruptSegment) {
					t.Fatalf("%s: Open=%v, want ErrCorruptSegment", tc.name, err)
				}
			})
		}
	})
}

func TestV1BackwardsCompatibility(t *testing.T) {
	fs := newAlignedSimFS(30601)
	const segID uint64 = 1
	segName := segmentFileName(segID)

	// Build a genuine v1 sealed segment on disk (Header + 2 records + v1 64-byte footer).
	hdrPage := encodeHeaderPage(segmentHeader{
		Version:     FormatVersion,
		SegmentID:   segID,
		PartitionID: 9,
		StreamKind:  1,
		Flags:       0,
		CreatedMS:   123456,
		Epoch:       3,
	})

	meta1, payload1 := []byte("v1-m1"), bytes.Repeat([]byte("1"), 600)
	meta2, payload2 := []byte("v1-m2"), bytes.Repeat([]byte("2"), 700)
	len1 := uint32(RecordHeaderSize + len(meta1) + len(payload1))
	len2 := uint32(RecordHeaderSize + len(meta2) + len(payload2))

	dataPage := make([]byte, PageSize)
	off1 := uint32(HeaderSize)
	crc1 := encodeRecordInto(dataPage[0:len1], segID, off1, 10, 0xaa, meta1, payload1)
	off2 := off1 + len1
	crc2 := encodeRecordInto(dataPage[len1:len1+len2], segID, off2, 20, 0xbb, meta2, payload2)
	validEndOff := uint64(off2 + len2)

	fullCRC := crc32.Checksum(hdrPage[:], crc32cTable)
	fullCRC = crc32.Update(fullCRC, crc32cTable, dataPage)

	ftrPage := encodeFooterPage(segmentFooter{
		Version:        FormatVersion,
		SegmentID:      segID,
		RecordCount:    2,
		ValidEndOff:    validEndOff,
		MinWALSeq:      10,
		MaxWALSeq:      20,
		FullFileCRC32C: fullCRC,
	})

	f, err := fs.Open(segName)
	if err != nil {
		t.Fatalf("fs.Open: %v", err)
	}
	raw := make([]byte, 0, HeaderSize+len(dataPage)+FooterSize)
	raw = append(raw, hdrPage[:]...)
	raw = append(raw, dataPage...)
	raw = append(raw, ftrPage[:]...)
	if _, err := f.Pwrite(raw, 0); err != nil {
		t.Fatalf("Pwrite v1 seg: %v", err)
	}
	if err := f.Fdatasync(); err != nil {
		t.Fatalf("Fdatasync: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := fs.SyncDir(); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	// Open must succeed (and saveFooter must preserve v1 format cleanly).
	st := openTestStore(t, fs, nil, 16*PageSize, nil)
	info, ok := st.SegmentInfo(segID)
	if !ok || !info.Sealed || info.MetaIndexLen != 0 || len(info.UserFooter) != 0 || info.RecordCount != 2 {
		t.Fatalf("unexpected v1 SegmentInfo: ok=%v info=%+v", ok, info)
	}
	if err := st.VerifySegment(segID); err != nil {
		t.Fatalf("VerifySegment v1: %v", err)
	}

	// ScrubNextSegment must pass cleanly on v1.
	for {
		res, serr := st.ScrubNextSegment(context.Background(), PageSize)
		if serr != nil || res.Corrupt {
			t.Fatalf("ScrubNextSegment v1: res=%+v err=%v", res, serr)
		}
		if res.SegmentCompleted {
			break
		}
	}

	// ForEachRecordMeta (Store & RelocateHandle) must transparently fall back to scanning records.
	want := []RecordMetaEntry{
		{Ref: PayloadRef{SegmentID: segID, Offset: off1, Length: len1, CRC32C: crc1}, WALSeq: 10, Flags: 0xaa, Meta: meta1},
		{Ref: PayloadRef{SegmentID: segID, Offset: off2, Length: len2, CRC32C: crc2}, WALSeq: 20, Flags: 0xbb, Meta: meta2},
	}
	assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st, context.Background(), segID), want)
	gotReloc, fromRecs := collectRelocRecordMeta(t, st, context.Background(), segID)
	assertMetaEntriesEqual(t, gotReloc, want)
	assertMetaEntriesEqual(t, fromRecs, want)

	// PowerLossDropAll after Open's saveFooter must keep v1 segment intact.
	fs.Crash(sim.PowerLossDropAll)
	_ = st.Close()
	st2 := openTestStore(t, fs, nil, 16*PageSize, nil)
	defer st2.Close()
	assertMetaEntriesEqual(t, collectStoreRecordMeta(t, st2, context.Background(), segID), want)
}

func TestV2ZeroRecordSegmentZeroIO(t *testing.T) {
	disk := newAlignedSimFS(30602)
	cFS := &readCountingFS{FileStore: disk}
	const segID uint64 = 1

	hdrPage := encodeHeaderPage(segmentHeader{
		Version:     FormatVersion,
		SegmentID:   segID,
		PartitionID: 1,
		StreamKind:  1,
	})
	fullCRC := crc32.Checksum(hdrPage[:], crc32cTable)
	ftrPage := encodeFooterPage(segmentFooter{
		Version:        FooterFormatVersionV2,
		SegmentID:      segID,
		RecordCount:    0,
		ValidEndOff:    HeaderSize,
		FullFileCRC32C: fullCRC,
		UserFooter:     []byte("empty-seg-footer"),
	})
	f, err := disk.Open(segmentFileName(segID))
	if err != nil {
		t.Fatalf("Open raw: %v", err)
	}
	raw := append(append([]byte(nil), hdrPage[:]...), ftrPage[:]...)
	if _, err := f.Pwrite(raw, 0); err != nil {
		t.Fatalf("Pwrite: %v", err)
	}
	_ = f.Fdatasync()
	_ = f.Close()
	_ = disk.SyncDir()

	st := openTestStore(t, cFS, nil, 16*PageSize, nil)
	defer st.Close()

	cFS.preadCalls.Store(0)
	cFS.preadBytes.Store(0)
	if err := st.ForEachRecordMeta(context.Background(), segID, func(RecordMetaEntry) error {
		t.Fatal("callback invoked for 0-record segment")
		return nil
	}); err != nil {
		t.Fatalf("Store.ForEachRecordMeta(0 records): %v", err)
	}
	rh, err := st.BeginRelocate(segID)
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}
	defer rh.Abort()
	if err := rh.ForEachRecordMeta(context.Background(), func(RecordMetaEntry) error {
		t.Fatal("reloc callback invoked for 0-record segment")
		return nil
	}); err != nil {
		t.Fatalf("RelocateHandle.ForEachRecordMeta(0 records): %v", err)
	}
	if calls := cFS.preadCalls.Load(); calls != 0 {
		t.Fatalf("expected 0 preads for 0-record segment, got %d", calls)
	}
}

func TestV2TransferPreservesMetaIndexAndUserFooter(t *testing.T) {
	srcFS := newAlignedSimFS(30701)
	wantUF := []byte("transfer-preserved-user-footer-v2-payload")
	src, err := Open(Config{
		FS:                 srcFS,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 16 * PageSize,
		BuildUserFooter:    func(SealMeta) ([]byte, error) { return wantUF, nil },
	})
	if err != nil {
		t.Fatalf("Open src: %v", err)
	}
	defer src.Close()

	var wantEntries []RecordMetaEntry
	for i := 0; i < 4; i++ {
		meta := []byte{byte('a' + i), byte('0' + i)}
		ref, err := src.Append(1, uint64(100+i), uint32(i+1), meta, bytes.Repeat([]byte{byte('P' + i)}, 1200))
		if err != nil {
			t.Fatalf("src Append %d: %v", i, err)
		}
		wantEntries = append(wantEntries, RecordMetaEntry{Ref: ref, WALSeq: uint64(100 + i), Flags: uint32(i + 1), Meta: meta})
	}
	srcInfo, sealed, err := src.Seal(1)
	if err != nil || !sealed {
		t.Fatalf("src Seal: sealed=%v err=%v", sealed, err)
	}

	pin, err := src.BeginMovePin([]uint64{srcInfo.SegmentID})
	if err != nil {
		t.Fatalf("BeginMovePin: %v", err)
	}
	defer pin.Release()

	raw, eof, err := src.ReadSegmentChunk(srcInfo.SegmentID, 0, int(srcInfo.FileSize))
	if err != nil || !eof || uint64(len(raw)) != srcInfo.FileSize {
		t.Fatalf("ReadSegmentChunk: len=%d want=%d eof=%v err=%v", len(raw), srcInfo.FileSize, eof, err)
	}

	// Import into destination store.
	dstFS := newAlignedSimFS(30702)
	dst := openTestStore(t, dstFS, nil, 16*PageSize, nil)

	imp, err := dst.NewImportSegmentWriter(srcInfo.SegmentID)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter: %v", err)
	}
	if err := imp.WriteChunk(0, raw); err != nil {
		t.Fatalf("WriteChunk: %v", err)
	}
	dstInfo, err := imp.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if dstInfo.MetaIndexOff != srcInfo.MetaIndexOff ||
		dstInfo.MetaIndexLen != srcInfo.MetaIndexLen ||
		dstInfo.FullFileCRC32C != srcInfo.FullFileCRC32C ||
		dstInfo.FileSize != srcInfo.FileSize ||
		!bytes.Equal(dstInfo.UserFooter, wantUF) {
		t.Fatalf("imported SegmentInfo mismatch:\ngot =%+v\nwant=%+v", dstInfo, srcInfo)
	}

	assertMetaEntriesEqual(t, collectStoreRecordMeta(t, dst, context.Background(), dstInfo.SegmentID), wantEntries)
	for {
		res, serr := dst.ScrubNextSegment(context.Background(), PageSize)
		if serr != nil || res.Corrupt {
			t.Fatalf("dst ScrubNextSegment: res=%+v err=%v", res, serr)
		}
		if res.SegmentCompleted {
			break
		}
	}

	// Reopen destination and verify again.
	if err := dst.Close(); err != nil {
		t.Fatalf("dst Close: %v", err)
	}
	dst2 := openTestStore(t, dstFS, nil, 16*PageSize, nil)
	defer dst2.Close()
	gotInfo2, ok := dst2.SegmentInfo(dstInfo.SegmentID)
	if !ok || !bytes.Equal(gotInfo2.UserFooter, wantUF) || gotInfo2.MetaIndexLen != srcInfo.MetaIndexLen {
		t.Fatalf("reopened dst SegmentInfo mismatch: ok=%v info=%+v", ok, gotInfo2)
	}
	assertMetaEntriesEqual(t, collectStoreRecordMeta(t, dst2, context.Background(), dstInfo.SegmentID), wantEntries)

	// Corrupting a Meta Index byte in the transfer stream must be rejected by Finalize.
	dstBadFS := newAlignedSimFS(30703)
	dstBad := openTestStore(t, dstBadFS, nil, 16*PageSize, nil)
	defer dstBad.Close()
	corruptRaw := append([]byte(nil), raw...)
	corruptRaw[srcInfo.MetaIndexOff+4] ^= 0x01
	impBad, err := dstBad.NewImportSegmentWriter(srcInfo.SegmentID)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter bad: %v", err)
	}
	if err := impBad.WriteChunk(0, corruptRaw); err != nil {
		t.Fatalf("WriteChunk bad: %v", err)
	}
	if _, err := impBad.Finalize(); !errors.Is(err, ErrCorruptSegment) {
		t.Fatalf("expected ErrCorruptSegment importing corrupt meta index, got %v", err)
	}
}

func TestV2ForEachRecordMetaSingleAlignedPreadLowReadAmp(t *testing.T) {
	disk := newAlignedSimFS(30801)
	cFS := &readCountingFS{FileStore: disk}
	var relocCounter ReadCounter
	st, err := Open(Config{
		FS:                 cFS,
		IOPoolSyncMode:     true,
		SegmentTargetBytes: 128 * PageSize,
		RelocationReads:    &relocCounter,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// 64 records * 4 KiB payload + 32 B meta -> > 256 KiB FileSize, while MetaIndexBlock is 64*(28+32) = 3840 B (1 page!).
	const numRecs = 64
	var want []RecordMetaEntry
	for i := 0; i < numRecs; i++ {
		meta := bytes.Repeat([]byte{byte(i)}, 32)
		payload := bytes.Repeat([]byte{byte(255 - i)}, PageSize)
		ref, err := st.Append(1, uint64(i+1), uint32(i*3), meta, payload)
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		want = append(want, RecordMetaEntry{Ref: ref, WALSeq: uint64(i + 1), Flags: uint32(i * 3), Meta: meta})
	}
	info, sealed, err := st.Seal(1)
	if err != nil || !sealed {
		t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
	}
	if info.FileSize < 64*PageSize {
		t.Fatalf("expected large FileSize >= 256 KiB, got %d", info.FileSize)
	}
	if info.MetaIndexLen != numRecs*(metaIndexEntryFixedSize+32) {
		t.Fatalf("unexpected MetaIndexLen=%d", info.MetaIndexLen)
	}

	// 1. Measure Store.ForEachRecordMeta via both SimFS counter and ReadCounter.
	cFS.preadCalls.Store(0)
	cFS.preadBytes.Store(0)
	var storeCounter ReadCounter
	ctx := WithRangeReadCounter(context.Background(), &storeCounter)
	got := collectStoreRecordMeta(t, st, ctx, info.SegmentID)
	assertMetaEntriesEqual(t, got, want)

	if calls := cFS.preadCalls.Load(); calls != 1 {
		t.Fatalf("Store.ForEachRecordMeta pread calls = %d, want 1", calls)
	}
	if bytesRead := cFS.preadBytes.Load(); bytesRead != PageSize {
		t.Fatalf("Store.ForEachRecordMeta bytes read = %d, want %d (FileSize=%d)", bytesRead, PageSize, info.FileSize)
	}
	if storeCounter.Calls.Load() != 1 || storeCounter.Bytes.Load() != PageSize {
		t.Fatalf("ReadCounter = (%d calls, %d bytes), want (1, %d)",
			storeCounter.Calls.Load(), storeCounter.Bytes.Load(), PageSize)
	}
	if cFS.preadBytes.Load()*32 >= info.FileSize {
		t.Fatalf("expected read bytes (%d) << FileSize (%d)", cFS.preadBytes.Load(), info.FileSize)
	}

	// 2. Measure RelocateHandle.ForEachRecordMeta via SimFS counter and Config.RelocationReads.
	cFS.preadCalls.Store(0)
	cFS.preadBytes.Store(0)
	relocCounter.Calls.Store(0)
	relocCounter.Bytes.Store(0)
	rh, err := st.BeginRelocate(info.SegmentID)
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}
	defer rh.Abort()
	var gotReloc []RecordMetaEntry
	if err := rh.ForEachRecordMeta(context.Background(), func(e RecordMetaEntry) error {
		gotReloc = append(gotReloc, e)
		return nil
	}); err != nil {
		t.Fatalf("RelocateHandle.ForEachRecordMeta: %v", err)
	}
	assertMetaEntriesEqual(t, gotReloc, want)
	if calls := cFS.preadCalls.Load(); calls != 1 {
		t.Fatalf("RelocateHandle.ForEachRecordMeta pread calls = %d, want 1", calls)
	}
	if bytesRead := cFS.preadBytes.Load(); bytesRead != PageSize {
		t.Fatalf("RelocateHandle.ForEachRecordMeta bytes read = %d, want %d", bytesRead, PageSize)
	}
	if relocCounter.Calls.Load() != 1 || relocCounter.Bytes.Load() != PageSize {
		t.Fatalf("RelocationReads = (%d calls, %d bytes), want (1, %d)",
			relocCounter.Calls.Load(), relocCounter.Bytes.Load(), PageSize)
	}
}
