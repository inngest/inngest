package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// RunCkptFileName is the durable engine-local checkpoint file in the cold
// directory recording the highest WAL LSN durably covered by cold storage.
const RunCkptFileName = "run.ckpt"

const (
	runCkptFileName    = RunCkptFileName
	runCkptTmpFileName = "run.ckpt.tmp"

	// runCkptFileSize is one 4 KiB page so Pread/Pwrite satisfy O_DIRECT /
	// aligned-I/O filesystems (e.g. SimFS with SetRequireAlignedIO(4096)).
	runCkptFileSize = 4096

	runCkptVersionV1 = 1
	runCkptVersion   = 2
	runCkptHeaderLen = 18
)

var runCkptMagic = [4]byte{'R', 'C', 'K', 'P'}

// errRunCkptMissing reports that the cold directory has no run.ckpt file.
var errRunCkptMissing = errors.New("engine: run checkpoint file is missing")

// runCheckpoint records the engine-local covered LSN and PartitionSeq persisted in coldFS.
type runCheckpoint struct {
	ShardID    uint32
	CoveredLSN uint64
	CoveredSeq partition.PartitionSeq
}

func runCkptChecksum(buf []byte) uint32 {
	h := crc32.Checksum(buf[:runCkptHeaderLen], runSnapCRC32Table)
	return crc32.Update(h, runSnapCRC32Table, buf[runCkptHeaderLen+4:])
}

func encodeRunCheckpoint(c runCheckpoint) []byte {
	buf := make([]byte, runCkptFileSize)
	copy(buf[0:4], runCkptMagic[:])
	binary.LittleEndian.PutUint16(buf[4:6], runCkptVersion)
	binary.LittleEndian.PutUint32(buf[6:10], c.ShardID)
	binary.LittleEndian.PutUint64(buf[10:18], c.CoveredLSN)
	binary.LittleEndian.PutUint64(buf[22:30], uint64(c.CoveredSeq))
	binary.LittleEndian.PutUint32(buf[18:22], runCkptChecksum(buf))
	return buf
}

func decodeRunCheckpoint(buf []byte) (runCheckpoint, error) {
	if len(buf) != runCkptFileSize {
		return runCheckpoint{}, fmt.Errorf("%w: run checkpoint file is %d bytes, want %d", cold.ErrCorruptData, len(buf), runCkptFileSize)
	}
	if [4]byte(buf[0:4]) != runCkptMagic {
		return runCheckpoint{}, fmt.Errorf("%w: run checkpoint file has a bad magic", cold.ErrCorruptData)
	}
	v := binary.LittleEndian.Uint16(buf[4:6])
	if v != runCkptVersionV1 && v != runCkptVersion {
		return runCheckpoint{}, fmt.Errorf("%w: run checkpoint file version %d", cold.ErrCorruptData, v)
	}
	if got, want := runCkptChecksum(buf), binary.LittleEndian.Uint32(buf[18:22]); got != want {
		return runCheckpoint{}, fmt.Errorf("%w: run checkpoint file checksum 0x%08x != 0x%08x", cold.ErrCorruptData, got, want)
	}
	var coveredSeq partition.PartitionSeq
	if v >= runCkptVersion {
		coveredSeq = partition.PartitionSeq(binary.LittleEndian.Uint64(buf[22:30]))
	}
	return runCheckpoint{
		ShardID:    binary.LittleEndian.Uint32(buf[6:10]),
		CoveredLSN: binary.LittleEndian.Uint64(buf[10:18]),
		CoveredSeq: coveredSeq,
	}, nil
}

// readRunCheckpoint reads and validates run.ckpt from fs. It returns
// errRunCkptMissing when the file does not exist, a wrapped cold.ErrCorruptData
// when the file is truncated or corrupted, or the underlying I/O error.
func readRunCheckpoint(fs sys.FileStore) (runCheckpoint, error) {
	if fs == nil {
		return runCheckpoint{}, errRunCkptMissing
	}
	ok, err := installmarker.HasNamed(fs, runCkptFileName)
	if err != nil {
		return runCheckpoint{}, err
	}
	if !ok {
		return runCheckpoint{}, errRunCkptMissing
	}
	f, err := fs.Open(runCkptFileName)
	if err != nil {
		return runCheckpoint{}, err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return runCheckpoint{}, err
	}
	if sz != runCkptFileSize {
		return runCheckpoint{}, fmt.Errorf("%w: run checkpoint file is %d bytes, want %d", cold.ErrCorruptData, sz, runCkptFileSize)
	}
	buf := make([]byte, runCkptFileSize)
	for off := 0; off < len(buf); {
		n, rErr := f.Pread(buf[off:], int64(off))
		off += n
		if rErr != nil && (!errors.Is(rErr, io.EOF) || off != len(buf)) {
			if errors.Is(rErr, io.EOF) || errors.Is(rErr, io.ErrUnexpectedEOF) {
				return runCheckpoint{}, fmt.Errorf("%w: truncated run checkpoint at %d/%d bytes: %w", cold.ErrCorruptData, off, len(buf), rErr)
			}
			return runCheckpoint{}, rErr
		}
		if n == 0 && off < len(buf) {
			return runCheckpoint{}, fmt.Errorf("%w: truncated run checkpoint at %d/%d bytes: %w", cold.ErrCorruptData, off, len(buf), io.ErrUnexpectedEOF)
		}
	}
	return decodeRunCheckpoint(buf)
}

// writeRunCheckpoint durably atomically writes run.ckpt into fs using a 4 KiB
// aligned page, Fdatasync, Rename, and SyncDir.
func writeRunCheckpoint(fs sys.FileStore, c runCheckpoint) error {
	if fs == nil {
		return nil
	}
	buf := encodeRunCheckpoint(c)
	f, err := fs.Open(runCkptTmpFileName)
	if err != nil {
		return fmt.Errorf("engine: open %s: %w", runCkptTmpFileName, err)
	}
	writeErr := func() error {
		for written := 0; written < len(buf); {
			n, wErr := f.Pwrite(buf[written:], int64(written))
			if wErr != nil {
				return wErr
			}
			if n == 0 {
				return io.ErrShortWrite
			}
			written += n
		}
		if err := f.Truncate(runCkptFileSize); err != nil {
			return err
		}
		return f.Fdatasync()
	}()
	closeErr := f.Close()
	if writeErr != nil {
		_ = fs.Remove(runCkptTmpFileName)
		return fmt.Errorf("engine: write %s: %w", runCkptTmpFileName, writeErr)
	}
	if closeErr != nil {
		_ = fs.Remove(runCkptTmpFileName)
		return fmt.Errorf("engine: close %s: %w", runCkptTmpFileName, closeErr)
	}
	if err := fs.Rename(runCkptTmpFileName, runCkptFileName); err != nil {
		_ = fs.Remove(runCkptTmpFileName)
		return fmt.Errorf("engine: rename %s -> %s: %w", runCkptTmpFileName, runCkptFileName, err)
	}
	if err := fs.SyncDir(); err != nil {
		return fmt.Errorf("engine: sync dir for %s: %w", runCkptFileName, err)
	}
	return nil
}

// removeRunCheckpoint durably deletes run.ckpt (and any leftover run.ckpt.tmp)
// from fs.
func removeRunCheckpoint(fs sys.FileStore) error {
	if fs == nil {
		return nil
	}
	if rmErr := fs.Remove(runCkptTmpFileName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("engine: remove %s: %w", runCkptTmpFileName, rmErr)
	}
	return installmarker.RemoveNamed(fs, runCkptFileName)
}
