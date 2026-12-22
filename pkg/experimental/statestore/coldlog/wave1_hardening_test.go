package coldlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// partialPwriteFS wraps a *sim.SimFS to simulate multi-page partial writes,
// targeted Truncate errors, and targeted Pread errors for Wave 1 tests.
type partialPwriteFS struct {
	sys.FileStore
	disk *sim.SimFS

	mu                 sync.Mutex
	partialWriteAfter  int   // bytes to write before returning partialWriteErr (0 = disabled)
	partialWriteErr    error // error returned after writing partialWriteAfter bytes
	partialWriteRemain int
	truncateErr        error
	truncateRemain     int
	preadErr           error
	preadSkip          int
	preadRemain        int
}

func newPartialPwriteFS(disk *sim.SimFS) *partialPwriteFS {
	return &partialPwriteFS{FileStore: disk, disk: disk}
}

func (f *partialPwriteFS) Open(name string) (sys.File, error) {
	inner, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &partialPwriteFile{File: inner, fs: f}, nil
}

func (f *partialPwriteFS) InjectPartialPwrite(writeBytes int, err error, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.partialWriteAfter = writeBytes
	f.partialWriteErr = err
	f.partialWriteRemain = count
}

func (f *partialPwriteFS) InjectTruncate(err error, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.truncateErr = err
	f.truncateRemain = count
}

func (f *partialPwriteFS) InjectPread(err error, skip, count int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.preadErr = err
	f.preadSkip = skip
	f.preadRemain = count
}

func (f *partialPwriteFS) Clear() {
	f.mu.Lock()
	f.partialWriteAfter = 0
	f.partialWriteErr = nil
	f.partialWriteRemain = 0
	f.truncateErr = nil
	f.truncateRemain = 0
	f.preadErr = nil
	f.preadSkip = 0
	f.preadRemain = 0
	f.mu.Unlock()
	f.disk.ClearFaults()
}

type partialPwriteFile struct {
	sys.File
	fs *partialPwriteFS
}

func (f *partialPwriteFile) Pwrite(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	if f.fs.partialWriteErr != nil && f.fs.partialWriteRemain > 0 {
		writeBytes := f.fs.partialWriteAfter
		err := f.fs.partialWriteErr
		f.fs.partialWriteRemain--
		f.fs.mu.Unlock()
		if writeBytes > 0 && writeBytes < len(p) {
			n, werr := f.File.Pwrite(p[:writeBytes], off)
			if werr != nil {
				return n, werr
			}
			return n, err
		}
		return 0, err
	}
	f.fs.mu.Unlock()
	return f.File.Pwrite(p, off)
}

func (f *partialPwriteFile) Truncate(size int64) error {
	f.fs.mu.Lock()
	if f.fs.truncateErr != nil && f.fs.truncateRemain > 0 {
		err := f.fs.truncateErr
		f.fs.truncateRemain--
		f.fs.mu.Unlock()
		return err
	}
	f.fs.mu.Unlock()
	return f.File.Truncate(size)
}

func (f *partialPwriteFile) Pread(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	if f.fs.preadErr != nil && f.fs.preadRemain > 0 {
		if f.fs.preadSkip > 0 {
			f.fs.preadSkip--
		} else {
			err := f.fs.preadErr
			f.fs.preadRemain--
			f.fs.mu.Unlock()
			return 0, err
		}
	}
	f.fs.mu.Unlock()
	return f.File.Pread(p, off)
}

func buildTestSealedSegment(t *testing.T, seed uint64, payloadBytes int) (SegmentInfo, PayloadRef, []byte, []byte) {
	t.Helper()
	srcFS := newAlignedSimFS(seed)
	src := openTestStore(t, srcFS, nil, 32*PageSize, nil)
	defer src.Close()

	payload := bytes.Repeat([]byte("W"), payloadBytes)
	ref, err := src.Append(1, 100, 0, []byte("m"), payload)
	if err != nil {
		t.Fatalf("src Append: %v", err)
	}
	info, sealed, err := src.Seal(1)
	if err != nil || !sealed {
		t.Fatalf("src Seal: sealed=%v err=%v", sealed, err)
	}
	raw, eof, err := src.ReadSegmentChunk(info.SegmentID, 0, int(info.FileSize))
	if err != nil || !eof || uint64(len(raw)) != info.FileSize {
		t.Fatalf("ReadSegmentChunk: len=%d want=%d eof=%v err=%v", len(raw), info.FileSize, eof, err)
	}
	return info, ref, payload, raw
}

// TestWave1P1_ImportWriteChunkPartialErrorTruncatesAndFinalizeVerifiesSize verifies:
//   - On a partial pwriteAligned ENOSPC failure in ImportSegmentWriter.WriteChunk,
//     w.buf is rolled back AND w.file is truncated back to w.bufBaseOff without
//     halting the store, so both live retry and ResumeImportSegmentWriter see the
//     exact aligned prefix.
//   - On non-ENOSPC write error or rollback Truncate failure, WriteChunk latches
//     ErrColdHalted.
//   - Finalize rejects an oversized .tmp file (file.Size() != w.writtenOff) strictly
//     before Rename, and latches ErrColdHalted on local .tmp read EIO inside Finalize
//     and verifySealedFile.
func TestWave1P1_ImportWriteChunkPartialErrorTruncatesAndFinalizeVerifiesSize(t *testing.T) {
	info, ref, payload, raw := buildTestSealedSegment(t, 20100, 3*PageSize)
	if len(raw) < 5*PageSize {
		t.Fatalf("expected multi-page segment >= 5 pages, got %d", len(raw))
	}

	t.Run("PartialENOSPCTruncatesAndAllowsLiveRetryAndResume", func(t *testing.T) {
		disk := newAlignedSimFS(20101)
		fs := newPartialPwriteFS(disk)
		dst := openTestStore(t, fs, nil, 32*PageSize, nil)
		defer dst.Close()

		w, err := dst.NewImportSegmentWriter(info.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter: %v", err)
		}
		// Write first page cleanly so bufBaseOff = PageSize.
		if err := w.WriteChunk(0, raw[:PageSize]); err != nil {
			t.Fatalf("WriteChunk page 0: %v", err)
		}
		if err := w.Sync(); err != nil {
			t.Fatalf("Sync: %v", err)
		}

		// Inject a partial multi-page ENOSPC: 1 page is written past bufBaseOff,
		// then Pwrite fails with ENOSPC.
		fs.InjectPartialPwrite(PageSize, syscall.ENOSPC, 1)
		err = w.WriteChunk(PageSize, raw[PageSize:])
		fs.Clear()
		if !errors.Is(err, ErrNoSpace) || !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("expected wrapped ErrNoSpace/ENOSPC, got %v", err)
		}
		if dst.HaltedErr() != nil {
			t.Fatalf("recoverable ENOSPC WriteChunk must not halt store: %v", dst.HaltedErr())
		}
		if w.Offset() != PageSize {
			t.Fatalf("expected w.Offset() == %d after rollback, got %d", PageSize, w.Offset())
		}

		// Verify raw .tmp file on disk was truncated back to bufBaseOff (PageSize).
		tmpFile, oerr := disk.Open(segmentTempName(info.SegmentID))
		if oerr != nil {
			t.Fatalf("open tmp: %v", oerr)
		}
		sz, serr := tmpFile.Size()
		_ = tmpFile.Close()
		if serr != nil || sz != PageSize {
			t.Fatalf("expected .tmp truncated back to %d, got size=%d err=%v", PageSize, sz, serr)
		}

		// Close and resume: ResumeImportSegmentWriter must resume at PageSize (not 2*PageSize!).
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		w2, err := dst.ResumeImportSegmentWriter(info.SegmentID)
		if err != nil {
			t.Fatalf("ResumeImportSegmentWriter: %v", err)
		}
		if w2.Offset() != PageSize {
			t.Fatalf("expected resumed offset %d, got %d", PageSize, w2.Offset())
		}
		if err := w2.WriteChunk(PageSize, raw[PageSize:]); err != nil {
			t.Fatalf("resumed WriteChunk: %v", err)
		}
		if _, err := w2.Finalize(); err != nil {
			t.Fatalf("Finalize after resume: %v", err)
		}
		got, err := dst.ReadPayload(context.Background(), 0, ref)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("ReadPayload after resumed import failed: err=%v len=%d", err, len(got))
		}
	})

	t.Run("NonENOSPCWriteAndTruncateFailureLatchHalt", func(t *testing.T) {
		// Case 1: non-ENOSPC write error latches halt after truncating temp file.
		disk1 := newAlignedSimFS(20102)
		fs1 := newPartialPwriteFS(disk1)
		dst1 := openTestStore(t, fs1, nil, 32*PageSize, nil)
		defer dst1.Close()

		w1, err := dst1.NewImportSegmentWriter(info.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter: %v", err)
		}
		fs1.InjectPartialPwrite(PageSize, sim.ErrInjectedIO, 1)
		err = w1.WriteChunk(0, raw)
		fs1.Clear()
		if !errors.Is(err, ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted on non-ENOSPC WriteChunk error, got %v", err)
		}
		if !errors.Is(dst1.HaltedErr(), ErrColdHalted) {
			t.Fatalf("expected store halted, got %v", dst1.HaltedErr())
		}
		tmpFile, _ := disk1.Open(segmentTempName(info.SegmentID))
		sz, _ := tmpFile.Size()
		_ = tmpFile.Close()
		if sz != 0 {
			t.Fatalf("expected .tmp truncated back to 0 on non-ENOSPC partial write, got %d", sz)
		}
		_ = w1.Abort()

		// Case 2: ENOSPC write error whose rollback Truncate fails latches halt.
		disk2 := newAlignedSimFS(20103)
		fs2 := newPartialPwriteFS(disk2)
		dst2 := openTestStore(t, fs2, nil, 32*PageSize, nil)
		defer dst2.Close()

		w2, err := dst2.NewImportSegmentWriter(info.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter: %v", err)
		}
		fs2.InjectPartialPwrite(PageSize, syscall.ENOSPC, 1)
		fs2.InjectTruncate(sim.ErrInjectedIO, 1)
		err = w2.WriteChunk(0, raw)
		fs2.Clear()
		if !errors.Is(err, ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted when rollback Truncate fails, got %v", err)
		}
		if !errors.Is(dst2.HaltedErr(), ErrColdHalted) {
			t.Fatalf("expected store halted on Truncate failure, got %v", dst2.HaltedErr())
		}
		_ = w2.Abort()
	})

	t.Run("FinalizeRejectsOversizedTempFileBeforeRename", func(t *testing.T) {
		disk := newAlignedSimFS(20104)
		dst := openTestStore(t, disk, nil, 32*PageSize, nil)
		defer dst.Close()

		w, err := dst.NewImportSegmentWriter(info.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter: %v", err)
		}
		if err := w.WriteChunk(0, raw); err != nil {
			t.Fatalf("WriteChunk: %v", err)
		}

		// Externally extend the .tmp file by one extra 4 KiB page so disk size > w.writtenOff.
		tf, err := disk.Open(segmentTempName(info.SegmentID))
		if err != nil {
			t.Fatalf("open tmp: %v", err)
		}
		var extraPage [PageSize]byte
		if _, err := tf.Pwrite(extraPage[:], int64(len(raw))); err != nil {
			_ = tf.Close()
			t.Fatalf("extend tmp: %v", err)
		}
		_ = tf.Close()

		if _, err := w.Finalize(); !errors.Is(err, ErrCorruptSegment) {
			t.Fatalf("expected ErrCorruptSegment for oversized .tmp file, got %v", err)
		}
		if _, exists := dst.SegmentInfo(info.SegmentID); exists {
			t.Fatalf("oversized segment must never be registered")
		}
		names, _ := disk.List()
		for _, name := range names {
			if name == segmentFileName(info.SegmentID) || name == segmentTempName(info.SegmentID) {
				t.Fatalf("unexpected file %q left after rejected oversized Finalize", name)
			}
		}
	})

	t.Run("FinalizeLocalTmpReadEIOLatchesHalt", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			skip int
		}{
			{"HeaderReadEIO", 0},
			{"FooterReadEIO", 1},
			{"VerifySealedFileBodyReadEIO", 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				disk := newAlignedSimFS(20110 + uint64(tc.skip))
				fs := newPartialPwriteFS(disk)
				dst := openTestStore(t, fs, nil, 32*PageSize, nil)
				defer dst.Close()

				w, err := dst.NewImportSegmentWriter(info.SegmentID)
				if err != nil {
					t.Fatalf("NewImportSegmentWriter: %v", err)
				}
				if err := w.WriteChunk(0, raw); err != nil {
					t.Fatalf("WriteChunk: %v", err)
				}
				fs.InjectPread(sim.ErrInjectedIO, tc.skip, 1)
				_, ferr := w.Finalize()
				fs.Clear()
				if !errors.Is(ferr, ErrColdHalted) {
					t.Fatalf("%s: expected ErrColdHalted, got %v", tc.name, ferr)
				}
				if !errors.Is(dst.HaltedErr(), ErrColdHalted) {
					t.Fatalf("%s: expected store halted, got %v", tc.name, dst.HaltedErr())
				}
			})
		}
	})
}

// TestWave1P1_TornPageCFTRPayloadDoesNotBrickOpen verifies that an unsealed
// segment whose unsynced multi-page record has a torn/zeroed record header page
// and arbitrary payload bytes starting with "CFTR" at the last 4 KiB page
// boundary recovers cleanly on Open() (instead of bricking with ErrCorruptSegment),
// while legitimately corrupted sealed footers STILL fail closed with ErrCorruptSegment.
func TestWave1P1_TornPageCFTRPayloadDoesNotBrickOpen(t *testing.T) {
	t.Run("DeterministicTornHeaderWithCFTRLastPageRecovers", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			payloadTail byte
		}{
			{"NonZeroPayloadTail", 'X'},
			{"ZeroPayloadTail", 0x00},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fs := newAlignedSimFS(20201)
				st := openTestStore(t, fs, nil, 32*PageSize, nil)

				p1 := bytes.Repeat([]byte("A"), 500)
				ref1, err := st.Append(1, 10, 0, nil, p1)
				if err != nil {
					t.Fatalf("Append 1: %v", err)
				}
				if err := st.Sync(1); err != nil {
					t.Fatalf("Sync 1: %v", err)
				}

				// Record 2 starts at offset 8192 (after Sync pad). Payload starts at 8192+32=8224.
				// Place "CFTR" at exact offset 12288 (last 4 KiB page start of 16 KiB file).
				p2 := bytes.Repeat([]byte{tc.payloadTail}, 5000)
				copy(p2[12288-(2*PageSize+RecordHeaderSize):], []byte("CFTR"))
				ref2, err := st.Append(1, 20, 0, nil, p2)
				if err != nil {
					t.Fatalf("Append 2: %v", err)
				}
				if err := st.Flush(1); err != nil {
					t.Fatalf("Flush 2: %v", err)
				}
				if err := st.Sync(1); err != nil {
					t.Fatalf("Sync 2: %v", err)
				}
				if err := st.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				// Simulate PowerLossTornPage zeroing page 2 (record 2's header at offset 8192)
				// while page 3 (starting with "CFTR" at offset 12288) remains on disk.
				f, err := fs.Open(segmentFileName(ref1.SegmentID))
				if err != nil {
					t.Fatalf("Open raw: %v", err)
				}
				var zeroPage [PageSize]byte
				if _, err := f.Pwrite(zeroPage[:], 2*PageSize); err != nil {
					_ = f.Close()
					t.Fatalf("zero page 2: %v", err)
				}
				_ = f.Close()

				st2 := openTestStore(t, fs, nil, 32*PageSize, nil)
				defer st2.Close()

				got1, err := st2.ReadPayload(context.Background(), 0, ref1)
				if err != nil || !bytes.Equal(got1, p1) {
					t.Fatalf("record 1 lost/corrupt after recovery: err=%v len=%d", err, len(got1))
				}
				if _, err := st2.ReadPayload(context.Background(), 0, ref2); !errors.Is(err, ErrOffsetOutOfRange) {
					t.Fatalf("expected torn record 2 truncated away, got %v", err)
				}
			})
		}
	})

	t.Run("PowerLossTornPageMatrixWithCFTRPayloads", func(t *testing.T) {
		for seed := uint64(1); seed <= 64; seed++ {
			fs := newAlignedSimFS(20250 + seed)
			st := openTestStore(t, fs, nil, 32*PageSize, nil)

			p1 := bytes.Repeat([]byte("S"), 600)
			ref1, err := st.Append(1, 1, 0, nil, p1)
			if err != nil {
				t.Fatalf("seed=%d Append 1: %v", seed, err)
			}
			if err := st.Sync(1); err != nil {
				t.Fatalf("seed=%d Sync 1: %v", seed, err)
			}

			// Multi-page unsynced record with "CFTR" at exact 4 KiB page boundaries.
			p2 := bytes.Repeat([]byte("U"), 2*PageSize+400)
			copy(p2[PageSize-RecordHeaderSize:], []byte("CFTR"))
			copy(p2[2*PageSize-RecordHeaderSize:], []byte("CFTR"))
			if _, err := st.Append(1, 2, 0, nil, p2); err != nil {
				t.Fatalf("seed=%d Append 2: %v", seed, err)
			}
			if err := st.Flush(1); err != nil {
				t.Fatalf("seed=%d Flush 2: %v", seed, err)
			}

			fs.Crash(sim.PowerLossTornPage)
			_ = st.Close()

			st2, err := Open(Config{
				FS:                 fs,
				IOPoolSyncMode:     true,
				SegmentTargetBytes: 32 * PageSize,
			})
			if err != nil {
				t.Fatalf("seed=%d Open after PowerLossTornPage with CFTR payload failed: %v", seed, err)
			}
			got1, err := st2.ReadPayload(context.Background(), 0, ref1)
			if err != nil || !bytes.Equal(got1, p1) {
				_ = st2.Close()
				t.Fatalf("seed=%d durable record 1 missing after torn-page crash: err=%v", seed, err)
			}
			_ = st2.Close()
		}
	})

	t.Run("RealCorruptSealedFooterStillFailsClosed", func(t *testing.T) {
		cases := []struct {
			name    string
			relOff  int64
			xorMask byte
		}{
			{"MagicByte", 0, 0x01},
			{"FormatVersionByte", 4, 0x02},
			{"SegmentIDByte", 8, 0x01},
			{"RecordCountByte", 20, 0x04},
			{"ValidEndOffByte", 24, 0x10},
			{"CRCByte", 60, 0x80},
			{"PaddingByte", FooterPayloadSize + 17, 0x01},
		}
		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fs := newAlignedSimFS(20400 + uint64(idx))
				st := openTestStore(t, fs, nil, 16*PageSize, nil)
				if _, err := st.Append(1, 1, 0, nil, bytes.Repeat([]byte("Z"), 500)); err != nil {
					t.Fatalf("Append: %v", err)
				}
				info, sealed, err := st.Seal(1)
				if err != nil || !sealed {
					t.Fatalf("Seal: sealed=%v err=%v", sealed, err)
				}
				if err := st.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}

				bitOff := int64(info.FileSize) - FooterSize + tc.relOff
				fs.InjectBitRot(segmentFileName(info.SegmentID), bitOff, tc.xorMask)

				_, err = Open(Config{
					FS:                 fs,
					IOPoolSyncMode:     true,
					SegmentTargetBytes: 16 * PageSize,
				})
				if !errors.Is(err, ErrCorruptSegment) {
					t.Fatalf("%s: expected ErrCorruptSegment on reopen, got %v", tc.name, err)
				}
			})
		}

		t.Run("SwappedFooterFromOtherSegment", func(t *testing.T) {
			fs := newAlignedSimFS(20450)
			st := openTestStore(t, fs, nil, 16*PageSize, nil)
			if _, err := st.Append(1, 1, 0, nil, bytes.Repeat([]byte("A"), 500)); err != nil {
				t.Fatalf("Append 1: %v", err)
			}
			info1, _, err := st.Seal(1)
			if err != nil {
				t.Fatalf("Seal 1: %v", err)
			}
			// Make segment 2 a different size (more records) so both SegmentID and
			// ValidEndOff differ from segment 1.
			if _, err := st.Append(1, 2, 0, nil, bytes.Repeat([]byte("B"), 2*PageSize+100)); err != nil {
				t.Fatalf("Append 2: %v", err)
			}
			info2, _, err := st.Seal(1)
			if err != nil {
				t.Fatalf("Seal 2: %v", err)
			}
			raw2, _, err := st.ReadSegmentChunk(info2.SegmentID, int64(info2.FileSize)-FooterSize, FooterSize)
			if err != nil || len(raw2) != FooterSize {
				t.Fatalf("read seg2 footer: len=%d err=%v", len(raw2), err)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			// Overwrite segment 1's footer page with segment 2's valid footer page.
			f1, err := fs.Open(segmentFileName(info1.SegmentID))
			if err != nil {
				t.Fatalf("open seg1: %v", err)
			}
			if _, err := f1.Pwrite(raw2, int64(info1.FileSize)-FooterSize); err != nil {
				_ = f1.Close()
				t.Fatalf("overwrite seg1 footer: %v", err)
			}
			_ = f1.Close()

			if _, err := Open(Config{
				FS:                 fs,
				IOPoolSyncMode:     true,
				SegmentTargetBytes: 16 * PageSize,
			}); !errors.Is(err, ErrCorruptSegment) {
				t.Fatalf("expected ErrCorruptSegment for swapped footer, got %v", err)
			}
		})
	})
}

// TestWave1P1_UnsealedReadEIOAndCorruptionLatchHaltAndBlockExports verifies:
//   - Fatal disk EIO and on-disk CRC/ref-CRC corruption on UNSEALED segments latch
//     ErrColdHalted across ReadRecord, ReadRangeInto, and VerifyRecordInRange.
//   - Once halted, BeginMovePin, PinAllDurableForMove, ReadSegmentChunkContext, and
//     BeginPinSnapshot all fail closed with ErrColdHalted.
//   - Benign caller errors (context.Canceled, ErrOffsetOutOfRange, ErrSegmentNotFound)
//     do NOT latch halt.
func TestWave1P1_UnsealedReadEIOAndCorruptionLatchHaltAndBlockExports(t *testing.T) {
	assertExportsBlocked := func(t *testing.T, st *Store, sealedSegID uint64) {
		t.Helper()
		if !errors.Is(st.HaltedErr(), ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted latched, got %v", st.HaltedErr())
		}
		if _, err := st.BeginMovePin([]uint64{sealedSegID}); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("BeginMovePin while halted = %v, want ErrColdHalted", err)
		}
		if _, err := st.PinAllDurableForMove(); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("PinAllDurableForMove while halted = %v, want ErrColdHalted", err)
		}
		if _, _, err := st.ReadSegmentChunkContext(context.Background(), sealedSegID, 0, PageSize); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("ReadSegmentChunkContext while halted = %v, want ErrColdHalted", err)
		}
		if _, err := st.BeginPinSnapshot(); !errors.Is(err, ErrColdHalted) {
			t.Fatalf("BeginPinSnapshot while halted = %v, want ErrColdHalted", err)
		}
	}

	t.Run("UnsealedReadRecordEIOHaltsAndBlocksExports", func(t *testing.T) {
		fs := newAlignedSimFS(20501)
		st := openTestStore(t, fs, nil, 16*PageSize, nil)
		defer st.Close()

		// Create one sealed segment for export calls + one unsealed flushed segment.
		if _, err := st.Append(1, 1, 0, nil, []byte("sealed-data")); err != nil {
			t.Fatalf("Append sealed: %v", err)
		}
		sealedInfo, _, err := st.Seal(1)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		ref, err := st.Append(1, 2, 0, nil, bytes.Repeat([]byte("U"), 500))
		if err != nil {
			t.Fatalf("Append unsealed: %v", err)
		}
		if err := st.Flush(1); err != nil {
			t.Fatalf("Flush: %v", err)
		}

		fs.InjectReadError(sim.ErrInjectedIO, 1)
		_, rerr := st.ReadRecord(context.Background(), 0, ref)
		fs.ClearFaults()
		if !errors.Is(rerr, sim.ErrInjectedIO) {
			t.Fatalf("expected ErrInjectedIO, got %v", rerr)
		}
		assertExportsBlocked(t, st, sealedInfo.SegmentID)
	})

	t.Run("UnsealedReadRecordBitRotAndRefCRCMismatchHalt", func(t *testing.T) {
		// On-disk bit-rot on an unsealed flushed segment.
		fs1 := newAlignedSimFS(20502)
		st1 := openTestStore(t, fs1, nil, 16*PageSize, nil)
		defer st1.Close()

		if _, err := st1.Append(1, 1, 0, nil, []byte("sealed")); err != nil {
			t.Fatalf("Append sealed: %v", err)
		}
		sealedInfo, _, err := st1.Seal(1)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		ref, err := st1.Append(1, 2, 0, nil, bytes.Repeat([]byte("B"), 500))
		if err != nil {
			t.Fatalf("Append unsealed: %v", err)
		}
		if err := st1.Flush(1); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		fs1.InjectBitRot(segmentFileName(ref.SegmentID), int64(ref.Offset)+RecordHeaderSize+10, 0x08)
		if _, err := st1.ReadRecord(context.Background(), 0, ref); !errors.Is(err, ErrCorruptRecord) {
			t.Fatalf("expected ErrCorruptRecord on bit-rotted unsealed read, got %v", err)
		}
		assertExportsBlocked(t, st1, sealedInfo.SegmentID)

		// Ref CRC mismatch on unsealed segment.
		fs2 := newAlignedSimFS(20503)
		st2 := openTestStore(t, fs2, nil, 16*PageSize, nil)
		defer st2.Close()

		if _, err := st2.Append(1, 1, 0, nil, []byte("sealed")); err != nil {
			t.Fatalf("Append sealed: %v", err)
		}
		sealedInfo2, _, err := st2.Seal(1)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		ref2, err := st2.Append(1, 2, 0, nil, bytes.Repeat([]byte("C"), 500))
		if err != nil {
			t.Fatalf("Append unsealed: %v", err)
		}
		badRef := ref2
		badRef.CRC32C ^= 0x1
		if _, err := st2.ReadRecord(context.Background(), 0, badRef); !errors.Is(err, ErrCorruptRecord) {
			t.Fatalf("expected ErrCorruptRecord on unsealed ref CRC mismatch, got %v", err)
		}
		assertExportsBlocked(t, st2, sealedInfo2.SegmentID)
	})

	t.Run("UnsealedReadRangeIntoAndVerifyRecordInRangeHalt", func(t *testing.T) {
		// Case 1: ReadRangeInto disk EIO on unsealed flushed segment.
		fs1 := newAlignedSimFS(20504)
		st1 := openTestStore(t, fs1, nil, 16*PageSize, nil)
		defer st1.Close()

		if _, err := st1.Append(1, 1, 0, nil, []byte("sealed")); err != nil {
			t.Fatalf("Append sealed: %v", err)
		}
		sealedInfo, _, err := st1.Seal(1)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		ref, err := st1.Append(1, 2, 0, nil, bytes.Repeat([]byte("R"), 500))
		if err != nil {
			t.Fatalf("Append unsealed: %v", err)
		}
		if err := st1.Flush(1); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		fs1.InjectReadError(sim.ErrInjectedIO, 1)
		_, sealed, err := st1.ReadRangeInto(context.Background(), ref.SegmentID, uint64(ref.Offset), uint64(ref.Length), make([]byte, PageSize))
		fs1.ClearFaults()
		if sealed || !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("expected unsealed ErrInjectedIO, got sealed=%v err=%v", sealed, err)
		}
		assertExportsBlocked(t, st1, sealedInfo.SegmentID)

		// Case 2: VerifyRecordInRange corruption with sealed=false latches halt.
		fs2 := newAlignedSimFS(20505)
		st2 := openTestStore(t, fs2, nil, 16*PageSize, nil)
		defer st2.Close()

		if _, err := st2.Append(1, 1, 0, nil, []byte("sealed")); err != nil {
			t.Fatalf("Append sealed: %v", err)
		}
		sealedInfo2, _, err := st2.Seal(1)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		ref2, err := st2.Append(1, 2, 0, nil, bytes.Repeat([]byte("V"), 500))
		if err != nil {
			t.Fatalf("Append unsealed: %v", err)
		}
		dstBuf := make([]byte, PageSize)
		view, isSealed, err := st2.ReadRangeInto(context.Background(), ref2.SegmentID, uint64(ref2.Offset), uint64(ref2.Length), dstBuf)
		if err != nil || isSealed {
			t.Fatalf("ReadRangeInto: sealed=%v err=%v", isSealed, err)
		}
		// Flip a byte in the view and verify sealed=false still latches halt.
		corruptView := append([]byte(nil), view...)
		corruptView[RecordHeaderSize+5] ^= 0xFF
		if _, _, err := st2.VerifyRecordInRange(corruptView, ref2.SegmentID, ref2.Offset, ref2.CRC32C, false); !errors.Is(err, ErrCorruptRecord) {
			t.Fatalf("expected ErrCorruptRecord, got %v", err)
		}
		assertExportsBlocked(t, st2, sealedInfo2.SegmentID)

		// Case 3: VerifyRecordInRange expectedCRC mismatch with sealed=false latches halt.
		fs3 := newAlignedSimFS(20506)
		st3 := openTestStore(t, fs3, nil, 16*PageSize, nil)
		defer st3.Close()

		if _, err := st3.Append(1, 1, 0, nil, []byte("sealed")); err != nil {
			t.Fatalf("Append sealed: %v", err)
		}
		sealedInfo3, _, err := st3.Seal(1)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		ref3, err := st3.Append(1, 2, 0, nil, bytes.Repeat([]byte("K"), 500))
		if err != nil {
			t.Fatalf("Append unsealed: %v", err)
		}
		view3, isSealed3, err := st3.ReadRangeInto(context.Background(), ref3.SegmentID, uint64(ref3.Offset), uint64(ref3.Length), make([]byte, PageSize))
		if err != nil || isSealed3 {
			t.Fatalf("ReadRangeInto: sealed=%v err=%v", isSealed3, err)
		}
		if _, _, err := st3.VerifyRecordInRange(view3, ref3.SegmentID, ref3.Offset, ref3.CRC32C^0x1, false); !errors.Is(err, ErrCorruptRecord) {
			t.Fatalf("expected ErrCorruptRecord on expectedCRC mismatch, got %v", err)
		}
		assertExportsBlocked(t, st3, sealedInfo3.SegmentID)
	})

	t.Run("BenignCallerErrorsDoNotHalt", func(t *testing.T) {
		fs := newAlignedSimFS(20507)
		st := openTestStore(t, fs, nil, 16*PageSize, nil)
		defer st.Close()

		ref, err := st.Append(1, 1, 0, nil, []byte("ok"))
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := st.Flush(1); err != nil {
			t.Fatalf("Flush: %v", err)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := st.ReadRecord(canceledCtx, 0, ref); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if _, _, err := st.ReadRangeInto(canceledCtx, ref.SegmentID, uint64(ref.Offset), uint64(ref.Length), make([]byte, PageSize)); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on ReadRangeInto, got %v", err)
		}
		if _, err := st.ReadRecord(context.Background(), 0, PayloadRef{SegmentID: 999, Offset: HeaderSize, Length: RecordHeaderSize}); !errors.Is(err, ErrSegmentNotFound) {
			t.Fatalf("expected ErrSegmentNotFound, got %v", err)
		}
		if _, err := st.ReadRecord(context.Background(), 0, PayloadRef{SegmentID: ref.SegmentID, Offset: HeaderSize, Length: 99999}); !errors.Is(err, ErrOffsetOutOfRange) {
			t.Fatalf("expected ErrOffsetOutOfRange, got %v", err)
		}
		if st.HaltedErr() != nil {
			t.Fatalf("benign caller errors must not halt store, got %v", st.HaltedErr())
		}
	})
}

// TestWave1P2_CommitInstallRejectsActiveImporterAndCleansOrphanTmp verifies that
// CommitInstall rejects when any ImportSegmentWriter is still active and sweeps
// all orphan seg-*.tmp files before removing install.inprogress.
func TestWave1P2_CommitInstallRejectsActiveImporterAndCleansOrphanTmp(t *testing.T) {
	info, ref, payload, raw := buildTestSealedSegment(t, 20600, 1500)

	dstFS := newAlignedSimFS(20601)
	dst := openTestStore(t, dstFS, nil, 32*PageSize, nil)
	defer dst.Close()

	if err := dst.BeginInstall(); err != nil {
		t.Fatalf("BeginInstall: %v", err)
	}

	// Open active importer w1 and leave it open: CommitInstall must reject!
	w1, err := dst.NewImportSegmentWriter(info.SegmentID)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter w1: %v", err)
	}
	if err := w1.WriteChunk(0, raw); err != nil {
		t.Fatalf("w1 WriteChunk: %v", err)
	}
	if err := dst.CommitInstall(); !errors.Is(err, ErrInstallInProgress) {
		t.Fatalf("expected ErrInstallInProgress with active importer, got %v", err)
	}
	if dst.HaltedErr() != nil {
		t.Fatalf("rejected CommitInstall must not halt store: %v", dst.HaltedErr())
	}

	// Open a second importer w2, write a partial page, and Close() it so it
	// releases its importingSegs slot while leaving an orphan seg-*.tmp on disk.
	w2, err := dst.NewImportSegmentWriter(info.SegmentID + 1)
	if err != nil {
		t.Fatalf("NewImportSegmentWriter w2: %v", err)
	}
	if err := w2.WriteChunk(0, raw[:PageSize]); err != nil {
		t.Fatalf("w2 WriteChunk: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("w2 Close: %v", err)
	}

	// Create an additional stray orphan .tmp file directly in FS.
	stray, err := dstFS.Open("seg-000999.tmp")
	if err != nil {
		t.Fatalf("open stray tmp: %v", err)
	}
	var zeroPage [PageSize]byte
	if _, err := stray.Pwrite(zeroPage[:], 0); err != nil {
		_ = stray.Close()
		t.Fatalf("write stray tmp: %v", err)
	}
	_ = stray.Close()

	// Finalize w1 so no importers remain active, then CommitInstall.
	if _, err := w1.Finalize(); err != nil {
		t.Fatalf("w1 Finalize: %v", err)
	}
	if err := dst.CommitInstall(); err != nil {
		t.Fatalf("CommitInstall: %v", err)
	}

	// Verify zero .tmp files remain on disk.
	names, err := dstFS.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, name := range names {
		if isTempFileName(name) {
			t.Fatalf("orphan temp file %q was not swept by CommitInstall", name)
		}
	}

	got, err := dst.ReadPayload(context.Background(), 0, ref)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("ReadPayload after CommitInstall: err=%v len=%d", err, len(got))
	}
	if err := dst.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen cleanly to verify install.inprogress was removed and state is durable.
	reopened := openTestStore(t, dstFS, nil, 32*PageSize, nil)
	defer reopened.Close()
	got2, err := reopened.ReadPayload(context.Background(), 0, ref)
	if err != nil || !bytes.Equal(got2, payload) {
		t.Fatalf("ReadPayload after reopen: err=%v len=%d", err, len(got2))
	}
}

// TestWave1P2_WALReclaimFloorAndRecycleEligibleO1Indexes verifies O(1) index
// maintenance and exact parity for unsealedSegs (WALReclaimFloor) and
// eligibleSegs (RecycleEligible) with 500 sealed segments, pins, relocation,
// reopen, and BeginInstall ABA isolation.
func TestWave1P2_WALReclaimFloorAndRecycleEligibleO1Indexes(t *testing.T) {
	fs := newAlignedSimFS(20700)
	st := openTestStore(t, fs, nil, 8*PageSize, nil)
	defer st.Close()

	assertIndexParity := func(label string) {
		t.Helper()
		st.metaMu.Lock()
		defer st.metaMu.Unlock()
		var wantUnsealed, wantEligible int
		var bruteFloor uint64
		for id, seg := range st.segments {
			if !seg.sealed && !seg.deleting && !seg.deleted {
				wantUnsealed++
				if st.unsealedSegs[id] != seg {
					t.Fatalf("%s: unsealed seg %d missing from unsealedSegs", label, id)
				}
				if seg.openMinWALSeq > 0 && (bruteFloor == 0 || seg.openMinWALSeq < bruteFloor) {
					bruteFloor = seg.openMinWALSeq
				}
				for _, sp := range seg.unsyncedSpans {
					if sp.minWALSeq > 0 && (bruteFloor == 0 || sp.minWALSeq < bruteFloor) {
						bruteFloor = sp.minWALSeq
					}
				}
			}
			if seg.sealed && seg.liveRefEligible && !seg.deleting && !seg.deleted {
				wantEligible++
				if st.eligibleSegs[id] != seg {
					t.Fatalf("%s: eligible seg %d missing from eligibleSegs", label, id)
				}
			}
		}
		if len(st.unsealedSegs) != wantUnsealed {
			t.Fatalf("%s: unsealedSegs len=%d want %d", label, len(st.unsealedSegs), wantUnsealed)
		}
		if len(st.eligibleSegs) != wantEligible {
			t.Fatalf("%s: eligibleSegs len=%d want %d", label, len(st.eligibleSegs), wantEligible)
		}
		// Compute WALReclaimFloor using unsealedSegs and compare to brute-force scan.
		var idxFloor uint64
		for _, seg := range st.unsealedSegs {
			if seg.sealed || seg.deleting || seg.deleted {
				continue
			}
			if seg.openMinWALSeq > 0 && (idxFloor == 0 || seg.openMinWALSeq < idxFloor) {
				idxFloor = seg.openMinWALSeq
			}
			for _, sp := range seg.unsyncedSpans {
				if sp.minWALSeq > 0 && (idxFloor == 0 || sp.minWALSeq < idxFloor) {
					idxFloor = sp.minWALSeq
				}
			}
		}
		if idxFloor != bruteFloor {
			t.Fatalf("%s: indexed floor=%d != brute floor=%d", label, idxFloor, bruteFloor)
		}
	}

	// Create 500 sealed segments.
	const numSealed = 500
	sealedIDs := make([]uint64, 0, numSealed)
	var seq uint64
	for i := 0; i < numSealed; i++ {
		seq++
		if _, err := st.Append(1, seq, 0, nil, []byte(fmt.Sprintf("seg-%d", i))); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		info, sealed, err := st.Seal(1)
		if err != nil || !sealed {
			t.Fatalf("Seal %d: sealed=%v err=%v", i, sealed, err)
		}
		sealedIDs = append(sealedIDs, info.SegmentID)
	}

	// Open 2 active unsealed segments on stream 1 and stream 2.
	seq++
	seqStream1 := seq
	if _, err := st.Append(1, seqStream1, 0, nil, []byte("active-1")); err != nil {
		t.Fatalf("Append active 1: %v", err)
	}
	seq++
	seqStream2 := seq
	if _, err := st.Append(2, seqStream2, 0, nil, []byte("active-2")); err != nil {
		t.Fatalf("Append active 2: %v", err)
	}

	assertIndexParity("500-sealed-2-active")
	if got := st.WALReclaimFloor(); got != seqStream1 {
		t.Fatalf("WALReclaimFloor = %d, want %d", got, seqStream1)
	}
	// Idle RecycleEligible must be O(1) and delete 0.
	if n, err := st.RecycleEligible(); err != nil || n != 0 {
		t.Fatalf("idle RecycleEligible = (%d, %v), want (0, nil)", n, err)
	}

	// Sync stream 1 -> floor advances to stream 2's unsynced seq.
	if err := st.Sync(1); err != nil {
		t.Fatalf("Sync(1): %v", err)
	}
	assertIndexParity("after-sync-1")
	if got := st.WALReclaimFloor(); got != seqStream2 {
		t.Fatalf("WALReclaimFloor after Sync(1) = %d, want %d", got, seqStream2)
	}

	// Pin 3 sealed segments with ReadPin and mark eligible; pin a 4th with ReadPin + RelocateHandle.
	var rpins []*ReadPin
	for i := 0; i < 3; i++ {
		rp, err := st.AcquireReadPin(sealedIDs[i])
		if err != nil {
			t.Fatalf("AcquireReadPin %d: %v", i, err)
		}
		rpins = append(rpins, rp)
		del, err := st.MarkEligibleForRecycle(sealedIDs[i])
		if err != nil || del {
			t.Fatalf("MarkEligibleForRecycle(%d): del=%v err=%v", sealedIDs[i], del, err)
		}
	}
	rpReloc, err := st.AcquireReadPin(sealedIDs[3])
	if err != nil {
		t.Fatalf("AcquireReadPin reloc: %v", err)
	}
	rh, err := st.BeginRelocate(sealedIDs[3])
	if err != nil {
		t.Fatalf("BeginRelocate: %v", err)
	}
	if err := st.CommitRelocate(rh); err != nil {
		t.Fatalf("CommitRelocate: %v", err)
	}
	assertIndexParity("4-eligible-pinned")

	// While pinned, RecycleEligible deletes 0.
	if n, err := st.RecycleEligible(); err != nil || n != 0 {
		t.Fatalf("pinned RecycleEligible = (%d, %v), want (0, nil)", n, err)
	}

	// Release all 4 read pins -> segments stay in eligibleSegs until RecycleEligible runs.
	for _, rp := range rpins {
		rp.Release()
	}
	rpReloc.Release()
	assertIndexParity("4-eligible-unpinned")

	if n, err := st.RecycleEligible(); err != nil || n != 4 {
		t.Fatalf("RecycleEligible = (%d, %v), want (4, nil)", n, err)
	}
	assertIndexParity("after-recycle-4")

	// Seal stream 2 -> unsealedSegs drops to 1; seal stream 1 -> unsealedSegs drops to 0.
	if _, _, err := st.Seal(2); err != nil {
		t.Fatalf("Seal(2): %v", err)
	}
	if _, _, err := st.Seal(1); err != nil {
		t.Fatalf("Seal(1): %v", err)
	}
	assertIndexParity("all-sealed")
	if got := st.WALReclaimFloor(); got != 0 {
		t.Fatalf("WALReclaimFloor all sealed = %d, want 0", got)
	}

	// Reopen with an unsealed segment and verify unsealedSegs is populated cleanly.
	seq++
	if _, err := st.Append(1, seq, 0, nil, []byte("reopen-unsealed")); err != nil {
		t.Fatalf("Append reopen-unsealed: %v", err)
	}
	if err := st.Sync(1); err != nil {
		t.Fatalf("Sync reopen-unsealed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st = openTestStore(t, fs, nil, 8*PageSize, nil)
	assertIndexParity("after-reopen")

	// Verify BeginInstall resets both indexes and stale CommitRelocate does not
	// resurrect a pre-install segment into eligibleSegs.
	staleReloc, err := st.BeginRelocate(sealedIDs[10])
	if err != nil {
		t.Fatalf("BeginRelocate stale: %v", err)
	}
	if err := st.BeginInstall(); err != nil {
		t.Fatalf("BeginInstall: %v", err)
	}
	if err := st.CommitInstall(); err != nil {
		t.Fatalf("CommitInstall: %v", err)
	}
	if err := st.CommitRelocate(staleReloc); err != nil {
		t.Fatalf("stale CommitRelocate: %v", err)
	}
	assertIndexParity("after-install-and-stale-reloc")
}

type commitListHookFS struct {
	sys.FileStore
	onList func()
}

func (f *commitListHookFS) List() ([]string, error) {
	if f.onList != nil {
		f.onList()
	}
	return f.FileStore.List()
}

// TestWave1P1_CommitInstallConcurrentImportWriterRace verifies that CommitInstall
// sets committingInstall atomically under metaMu so concurrent
// NewImportSegmentWriter / ResumeImportSegmentWriter callers cannot race into
// creating new .tmp files during CommitInstall's sweep and marker removal.
func TestWave1P1_CommitInstallConcurrentImportWriterRace(t *testing.T) {
	info, _, _, raw := buildTestSealedSegment(t, 20800, 1500)

	t.Run("DeterministicMidCommitFence", func(t *testing.T) {
		disk := newAlignedSimFS(20801)
		entered := make(chan struct{})
		release := make(chan struct{})
		hookActive := false
		var hookMu sync.Mutex
		hfs := &commitListHookFS{
			FileStore: disk,
			onList: func() {
				hookMu.Lock()
				active := hookActive
				hookMu.Unlock()
				if active {
					close(entered)
					<-release
				}
			},
		}
		dst := openTestStore(t, hfs, nil, 32*PageSize, nil)
		defer dst.Close()

		if err := dst.BeginInstall(); err != nil {
			t.Fatalf("BeginInstall: %v", err)
		}
		w, err := dst.NewImportSegmentWriter(info.SegmentID)
		if err != nil {
			t.Fatalf("NewImportSegmentWriter: %v", err)
		}
		if err := w.WriteChunk(0, raw); err != nil {
			t.Fatalf("WriteChunk: %v", err)
		}
		if _, err := w.Finalize(); err != nil {
			t.Fatalf("Finalize: %v", err)
		}

		hookMu.Lock()
		hookActive = true
		hookMu.Unlock()

		commitDone := make(chan error, 1)
		go func() {
			commitDone <- dst.CommitInstall()
		}()
		<-entered

		// While CommitInstall is paused mid-sweep, both New and Resume must be
		// rejected with ErrInstallInProgress and create zero .tmp files.
		if _, err := dst.NewImportSegmentWriter(info.SegmentID + 1); !errors.Is(err, ErrInstallInProgress) {
			t.Errorf("NewImportSegmentWriter during CommitInstall = %v, want ErrInstallInProgress", err)
		}
		if _, err := dst.ResumeImportSegmentWriter(info.SegmentID + 2); !errors.Is(err, ErrInstallInProgress) {
			t.Errorf("ResumeImportSegmentWriter during CommitInstall = %v, want ErrInstallInProgress", err)
		}

		hookMu.Lock()
		hookActive = false
		hookMu.Unlock()
		close(release)

		if err := <-commitDone; err != nil {
			t.Fatalf("CommitInstall: %v", err)
		}
		names, err := disk.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, name := range names {
			if isTempFileName(name) {
				t.Fatalf("unexpected temp file %q after CommitInstall", name)
			}
		}
	})

	t.Run("ConcurrentRace", func(t *testing.T) {
		for iter := 0; iter < 20; iter++ {
			dstFS := newAlignedSimFS(20810 + uint64(iter))
			dst := openTestStore(t, dstFS, nil, 32*PageSize, nil)

			if err := dst.BeginInstall(); err != nil {
				t.Fatalf("iter %d BeginInstall: %v", iter, err)
			}
			w, err := dst.NewImportSegmentWriter(info.SegmentID)
			if err != nil {
				t.Fatalf("iter %d NewImportSegmentWriter: %v", iter, err)
			}
			if err := w.WriteChunk(0, raw); err != nil {
				t.Fatalf("iter %d WriteChunk: %v", iter, err)
			}
			if _, err := w.Finalize(); err != nil {
				t.Fatalf("iter %d Finalize: %v", iter, err)
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			var commitErr error
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				commitErr = dst.CommitInstall()
			}()
			go func() {
				defer wg.Done()
				<-start
				w2, oerr := dst.NewImportSegmentWriter(info.SegmentID + 1)
				if oerr == nil {
					_ = w2.Abort()
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				w3, oerr := dst.ResumeImportSegmentWriter(info.SegmentID + 2)
				if oerr == nil {
					_ = w3.Abort()
				}
			}()
			close(start)
			wg.Wait()

			if commitErr != nil && !errors.Is(commitErr, ErrInstallInProgress) {
				t.Fatalf("iter %d unexpected CommitInstall err: %v", iter, commitErr)
			}
			if commitErr != nil {
				if err := dst.CommitInstall(); err != nil {
					t.Fatalf("iter %d retry CommitInstall: %v", iter, err)
				}
			}
			if dst.HaltedErr() != nil {
				t.Fatalf("iter %d store halted: %v", iter, dst.HaltedErr())
			}

			names, err := dstFS.List()
			if err != nil {
				t.Fatalf("iter %d List: %v", iter, err)
			}
			for _, name := range names {
				if isTempFileName(name) {
					t.Fatalf("iter %d leaked temp file %q after concurrent CommitInstall", iter, name)
				}
			}
			if err := dst.Close(); err != nil {
				t.Fatalf("iter %d Close: %v", iter, err)
			}
		}
	})
}

// TestWave1P1_LiveImportSealsOlderActiveBeforeHigherSegID reproduces the P1-3
// scenario: local active segment seg-1 (with walSeq=0 or walSeq <= imported)
// exists on stream 1 when a higher-ID segment seg-100 on stream 1 is live-imported.
// Finalize must seal seg-1 first so seg-1 never seals *after* seg-100 with an
// un-fsynced footer that recovery's lastSealed[kind] would skip.
func TestWave1P1_LiveImportSealsOlderActiveBeforeHigherSegID(t *testing.T) {
	// Build a higher-ID (seg-100) sealed segment on stream 1 with maxWALSeq=500.
	srcFS := newAlignedSimFS(20900)
	src, err := Open(Config{
		FS:                 srcFS,
		IOPoolSyncMode:     true,
		MinNextSegID:       100,
		SegmentTargetBytes: 32 * PageSize,
	})
	if err != nil {
		t.Fatalf("open src: %v", err)
	}
	impPayload := bytes.Repeat([]byte("I"), 1200)
	impRef, err := src.Append(1, 500, 0, nil, impPayload)
	if err != nil {
		t.Fatalf("src Append: %v", err)
	}
	impInfo, _, err := src.Seal(1)
	if err != nil {
		t.Fatalf("src Seal: %v", err)
	}
	impRaw, _, err := src.ReadSegmentChunk(impInfo.SegmentID, 0, int(impInfo.FileSize))
	if err != nil {
		t.Fatalf("src ReadSegmentChunk: %v", err)
	}
	_ = src.Close()

	for _, localWALSeq := range []uint64{0, 10} {
		t.Run(fmt.Sprintf("localWALSeq_%d", localWALSeq), func(t *testing.T) {
			disk := newAlignedSimFS(20910 + localWALSeq)
			st := openTestStore(t, disk, nil, 32*PageSize, nil)

			localPayload := bytes.Repeat([]byte("L"), 600)
			localRef, err := st.Append(1, localWALSeq, 0, nil, localPayload)
			if err != nil {
				t.Fatalf("local Append: %v", err)
			}
			if localRef.SegmentID >= impInfo.SegmentID {
				t.Fatalf("expected local segID %d < imported segID %d", localRef.SegmentID, impInfo.SegmentID)
			}

			// Live-import seg-100 on stream 1 without BeginInstall.
			w, err := st.NewImportSegmentWriter(impInfo.SegmentID)
			if err != nil {
				t.Fatalf("NewImportSegmentWriter: %v", err)
			}
			if err := w.WriteChunk(0, impRaw); err != nil {
				t.Fatalf("WriteChunk: %v", err)
			}
			if _, err := w.Finalize(); err != nil {
				t.Fatalf("Finalize: %v", err)
			}

			// Local seg-1 must already be durably sealed by Finalize!
			seg1Info, ok := st.SegmentInfo(localRef.SegmentID)
			if !ok || !seg1Info.Sealed {
				t.Fatalf("expected older active seg %d sealed on live import of seg %d, got ok=%v info=%+v",
					localRef.SegmentID, impInfo.SegmentID, ok, seg1Info)
			}

			// A subsequent append on stream 1 must allocate segID > 100 (101),
			// never reopening an older segID.
			nextRef, err := st.Append(1, 501, 0, nil, []byte("after-import"))
			if err != nil {
				t.Fatalf("post-import Append: %v", err)
			}
			if nextRef.SegmentID <= impInfo.SegmentID {
				t.Fatalf("expected post-import segID > %d, got %d", impInfo.SegmentID, nextRef.SegmentID)
			}
			if _, _, err := st.Seal(1); err != nil {
				t.Fatalf("Seal post-import: %v", err)
			}

			// Kill (page cache intact) -> Reopen -> immediate PowerLossDropAll -> Reopen.
			disk.Kill()
			_ = st.Close()

			st2 := openTestStore(t, disk, nil, 32*PageSize, nil)
			disk.Crash(sim.PowerLossDropAll)
			_ = st2.Close()

			st3 := openTestStore(t, disk, nil, 32*PageSize, nil)
			defer st3.Close()

			for _, check := range []struct {
				name string
				ref  PayloadRef
				want []byte
			}{
				{"local", localRef, localPayload},
				{"imported", impRef, impPayload},
				{"post-import", nextRef, []byte("after-import")},
			} {
				info, ok := st3.SegmentInfo(check.ref.SegmentID)
				if !ok || !info.Sealed {
					t.Fatalf("%s seg %d not sealed after reopen+powerloss: ok=%v info=%+v", check.name, check.ref.SegmentID, ok, info)
				}
				got, err := st3.ReadPayload(context.Background(), 0, check.ref)
				if err != nil || !bytes.Equal(got, check.want) {
					t.Fatalf("%s ReadPayload failed: err=%v len=%d", check.name, err, len(got))
				}
			}
		})
	}
}
