package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// RunCutFileName is the cut file of a run snapshot in the cold directory.  a
// follower gets it from the primary with the cold blocks of the snapshot.
const RunCutFileName = "run.cut"

const runCutFileName = RunCutFileName

// runCutFileSize is one 4 KiB page, so the file works with aligned I/O.
const runCutFileSize = 4096

const (
	runCutVersion   = 2
	runCutHeaderLen = 38
)

var runCutMagic = [4]byte{'R', 'C', 'U', 'T'}

// errRunCutMissing tells that the cold directory has no run.cut file.
var errRunCutMissing = errors.New("engine: run snapshot cut file is missing")

// runSnapshotCut tells which cut the cold blocks of a run snapshot belong to.
// MaxFlushedLSN is at or above the flushed LSN of every run in the blocks.
// cold blocks can contain runs flushed above SnapLSN, but never above
// MaxFlushedLSN.
type runSnapshotCut struct {
	ShardID        uint32
	SnapLSN        uint64
	MaxFlushedLSN  uint64
	BlockCount     uint32
	SegmentsDigest uint64
}

// EncodeEmptyRunSnapshotCut encodes a valid empty run.cut v2 page for shardID
// at SnapLSN 0 (zero cold segments).
func EncodeEmptyRunSnapshotCut(shardID uint32) []byte {
	return encodeRunSnapshotCut(runSnapshotCut{ShardID: shardID})
}

func encodeRunSnapshotCut(c runSnapshotCut) []byte {
	buf := make([]byte, runCutFileSize)
	copy(buf[0:4], runCutMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], runCutVersion)
	binary.LittleEndian.PutUint32(buf[6:10], c.ShardID)
	binary.LittleEndian.PutUint64(buf[10:18], c.SnapLSN)
	binary.LittleEndian.PutUint64(buf[18:26], c.MaxFlushedLSN)
	binary.LittleEndian.PutUint32(buf[26:30], c.BlockCount)
	binary.LittleEndian.PutUint64(buf[30:38], c.SegmentsDigest)
	binary.LittleEndian.PutUint32(buf[38:42], crc32.Checksum(buf[:runCutHeaderLen], runSnapCRC32Table))
	return buf
}

func decodeRunSnapshotCut(buf []byte) (runSnapshotCut, error) {
	if len(buf) != runCutFileSize {
		return runSnapshotCut{}, fmt.Errorf("%w: run cut file is %d bytes, want %d", cold.ErrCorruptData, len(buf), runCutFileSize)
	}
	if [4]byte(buf[0:4]) != runCutMagic {
		return runSnapshotCut{}, fmt.Errorf("%w: run cut file has a bad magic", cold.ErrCorruptData)
	}
	if v := binary.LittleEndian.Uint16(buf[4:6]); v != runCutVersion {
		return runSnapshotCut{}, fmt.Errorf("%w: run cut file version %d", cold.ErrCorruptData, v)
	}
	if got, want := crc32.Checksum(buf[:runCutHeaderLen], runSnapCRC32Table), binary.LittleEndian.Uint32(buf[38:42]); got != want {
		return runSnapshotCut{}, fmt.Errorf("%w: run cut file checksum 0x%08x != 0x%08x", cold.ErrCorruptData, got, want)
	}
	return runSnapshotCut{
		ShardID:        binary.LittleEndian.Uint32(buf[6:10]),
		SnapLSN:        binary.LittleEndian.Uint64(buf[10:18]),
		MaxFlushedLSN:  binary.LittleEndian.Uint64(buf[18:26]),
		BlockCount:     binary.LittleEndian.Uint32(buf[26:30]),
		SegmentsDigest: binary.LittleEndian.Uint64(buf[30:38]),
	}, nil
}

// readRunSnapshotCut reads run.cut from fs.  it returns errRunCutMissing when
// the file does not exist.
func readRunSnapshotCut(fs sys.FileStore) (runSnapshotCut, error) {
	if fs == nil {
		return runSnapshotCut{}, errRunCutMissing
	}
	ok, err := installmarker.HasNamed(fs, runCutFileName)
	if err != nil {
		return runSnapshotCut{}, err
	}
	if !ok {
		return runSnapshotCut{}, errRunCutMissing
	}
	f, err := fs.Open(runCutFileName)
	if err != nil {
		return runSnapshotCut{}, err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return runSnapshotCut{}, err
	}
	if sz != runCutFileSize {
		return runSnapshotCut{}, fmt.Errorf("%w: run cut file is %d bytes, want %d", cold.ErrCorruptData, sz, runCutFileSize)
	}
	buf := make([]byte, runCutFileSize)
	for off := 0; off < len(buf); {
		n, rErr := f.Pread(buf[off:], int64(off))
		off += n
		if rErr != nil && (!errors.Is(rErr, io.EOF) || off != len(buf)) {
			return runSnapshotCut{}, rErr
		}
		if n == 0 && off < len(buf) {
			return runSnapshotCut{}, io.ErrUnexpectedEOF
		}
	}
	return decodeRunSnapshotCut(buf)
}

// countColdBlockFiles returns the number of cold block files in fs.  it counts
// only the names that the cold store opens and wipes, so a foreign blk-*.dat
// file does not make every install fail the run.cut block count.
func countColdBlockFiles(fs sys.FileStore) (int, error) {
	if fs == nil {
		return 0, nil
	}
	names, err := fs.List()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, name := range names {
		if cold.IsBlockFileName(name) {
			n++
		}
	}
	return n, nil
}

// removeRunSnapshotCut durably deletes run.cut.  a cut file left from an
// earlier install would let the next startup keep cold data that the WAL
// cannot replay.
func (e *Engine) removeRunSnapshotCut() error {
	if e.coldFS == nil {
		return nil
	}
	return installmarker.RemoveNamed(e.coldFS, runCutFileName)
}

// ReadRunCutChunkForPin reads the run.cut bytes of the snapshot pin pinID at
// off.  the primary keeps these bytes in memory and never writes them to disk.
func (e *Engine) ReadRunCutChunkForPin(pinID uint64, off int64, buf []byte) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", cold.ErrInvalidColdLoc, off)
	}
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	e.snapPinMu.Lock()
	pin := e.snapPins[pinID]
	if pin == nil || pin.released || pin.pending {
		e.snapPinMu.Unlock()
		return 0, fmt.Errorf("engine: snapshot pin %d is not active", pinID)
	}
	data := pin.cut
	e.snapPinMu.Unlock()
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	return copy(buf, data[off:]), nil
}

// WriteRunCutChunk writes a chunk of run.cut during a snapshot install.
func (e *Engine) WriteRunCutChunk(off int64, data []byte) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkInstallChunkWrite(); err != nil {
		return err
	}
	if e.coldFS == nil {
		return ErrColdNotConfigured
	}
	if off < 0 || off > runCutFileSize || int64(len(data)) > runCutFileSize-off {
		return fmt.Errorf("%w: run cut chunk at %d with %d bytes", cold.ErrInvalidColdLoc, off, len(data))
	}
	if len(data) == 0 {
		return nil
	}
	f, err := e.coldFS.Open(runCutFileName)
	if err != nil {
		return err
	}
	for written := 0; written < len(data); {
		n, wErr := f.Pwrite(data[written:], off+int64(written))
		if wErr != nil {
			_ = f.Close()
			return wErr
		}
		if n == 0 {
			_ = f.Close()
			return io.ErrShortWrite
		}
		written += n
	}
	return f.Close()
}

// FinalizeRunCut checks the size, full-page CRC32C, and header encoding of
// run.cut against expectedCRC32C and makes the file durable.  a file that fails
// validation or durability sync is deleted, so the install fails at VerifyCut.
func (e *Engine) FinalizeRunCut(expectedCRC32C uint32) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkInstallChunkWrite(); err != nil {
		return err
	}
	if e.coldFS == nil {
		return ErrColdNotConfigured
	}
	cleanupRunCut := func(origErr error) error {
		if rmErr := e.removeRunSnapshotCut(); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return errors.Join(origErr, rmErr)
		}
		return origErr
	}

	f, err := e.coldFS.Open(runCutFileName)
	if err != nil {
		return err
	}
	sz, err := f.Size()
	if err != nil {
		_ = f.Close()
		return err
	}
	if sz != runCutFileSize {
		_ = f.Close()
		return cleanupRunCut(fmt.Errorf("%w: run cut file is %d bytes, want %d", cold.ErrCorruptData, sz, runCutFileSize))
	}
	buf := make([]byte, runCutFileSize)
	for off := 0; off < len(buf); {
		n, rErr := f.Pread(buf[off:], int64(off))
		off += n
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				if off == len(buf) {
					break
				}
				_ = f.Close()
				return cleanupRunCut(io.ErrUnexpectedEOF)
			}
			_ = f.Close()
			return rErr
		}
		if n == 0 && off < len(buf) {
			_ = f.Close()
			return cleanupRunCut(io.ErrUnexpectedEOF)
		}
	}
	if got := crc32.Checksum(buf, runSnapCRC32Table); got != expectedCRC32C {
		_ = f.Close()
		return cleanupRunCut(fmt.Errorf("%w: run cut checksum 0x%08x != expected 0x%08x", cold.ErrCorruptData, got, expectedCRC32C))
	}
	if _, err := decodeRunSnapshotCut(buf); err != nil {
		_ = f.Close()
		return cleanupRunCut(err)
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return cleanupRunCut(err)
	}
	if err := f.Close(); err != nil {
		return cleanupRunCut(err)
	}
	if err := e.coldFS.SyncDir(); err != nil {
		return cleanupRunCut(err)
	}
	return nil
}
