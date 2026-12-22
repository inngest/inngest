package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// IdemMemSnapshotEngineTag identifies single-file ("idem.snap") snapshots for
// in-memory IdemStore shards.
const IdemMemSnapshotEngineTag = "idem-mem/1"

type idemMemPin struct {
	id   uint64
	lsn  uint64
	data []byte
}

type idemMemSnapshotState struct {
	mu         sync.Mutex
	nextPinID  uint64
	pinsByID   map[uint64]*idemMemPin
	installing bool
	wroteAny   bool
	finalized  bool
	incoming   []byte // used when snapFS == nil
}

func (m *idemMemSnapshotState) beginInstall() {
	m.mu.Lock()
	m.installing = true
	m.wroteAny = false
	m.finalized = false
	m.incoming = nil
	m.mu.Unlock()
}

func (m *idemMemSnapshotState) abortInstall() {
	m.mu.Lock()
	m.installing = false
	m.wroteAny = false
	m.finalized = false
	m.incoming = nil
	m.mu.Unlock()
}

func (m *idemMemSnapshotState) close() {
	m.mu.Lock()
	m.pinsByID = nil
	m.installing = false
	m.wroteAny = false
	m.finalized = false
	m.incoming = nil
	m.mu.Unlock()
}

// idemMemFileSnap adapts an in-memory *IdemStore to FileSnapshotStore using a
// single CRC32C-verified "idem.snap" file in SnapshotFamilyBlock.
type idemMemFileSnap struct {
	s *IdemStore
}

var _ FileSnapshotStore = idemMemFileSnap{}

func (a idemMemFileSnap) SnapshotEngineTag() string {
	return IdemMemSnapshotEngineTag
}

func (a idemMemFileSnap) NeedsCatchup() bool {
	return a.s.NeedsCatchup()
}

func (a idemMemFileSnap) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	s := a.s
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return err
	}
	if snapLSN > 0 {
		if s.rt.CommitTracking() && s.rt.CommittedLSN() < snapLSN {
			return fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, s.rt.CommittedLSN(), snapLSN)
		}
		if s.wal != nil && snapLSN > s.DurableLSN() {
			// Under WALDelay > 0 at RF>=2, a record can quorum-commit via peers
			// while still buffered in the primary's local WAL. Sync it before
			// failing on DurableLSN.
			if err := s.rt.FlushWAL(); err != nil {
				return mapIdemShardErr(err)
			}
			if snapLSN > s.DurableLSN() {
				return fmt.Errorf("%w: idem snap lsn %d exceeds durable wal lsn %d", ErrCatchupAborted, snapLSN, s.DurableLSN())
			}
		}
		if !s.rt.CommitTracking() && s.rt.CommittedLSN() < snapLSN {
			s.rt.AdvanceCommit(snapLSN)
		}
		if err := s.drainCommittedToApplied(ctx, snapLSN); err != nil {
			return mapIdemShardErr(err)
		}
		if s.rt.AppliedLSN() < snapLSN {
			return fmt.Errorf("%w: idem applied lsn %d < snap lsn %d", ErrCatchupAborted, s.rt.AppliedLSN(), snapLSN)
		}
	}
	return ctx.Err()
}

func (a idemMemFileSnap) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	s := a.s
	if s.rt.Closed() {
		return 0, 0, nil, nil, engine.ErrEngineClosed
	}
	if err := s.rt.UnhealthyError(); err != nil {
		return 0, 0, nil, nil, err
	}
	if minSnapLSN > 0 && s.rt.CommitTracking() && s.rt.CommittedLSN() < minSnapLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: idem committed lsn %d < snap lsn %d", ErrCatchupAborted, s.rt.CommittedLSN(), minSnapLSN)
	}
	if minSnapLSN > 0 {
		if !s.rt.CommitTracking() && s.rt.CommittedLSN() < minSnapLSN {
			s.rt.AdvanceCommit(minSnapLSN)
		}
		if err := s.drainCommittedToApplied(context.Background(), minSnapLSN); err != nil {
			return 0, 0, nil, nil, mapIdemShardErr(err)
		}
	}

	var (
		pinID     uint64
		actualLSN uint64
		blob      []byte
		walUnpin  func()
	)
	pinErr := s.rt.WithEnginePinned(true, func(shard.Engine) error {
		return s.rt.WithReclaim(func() error {
			if s.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if s.rt.Installing() || s.rt.NeedsCatchup() {
				return fmt.Errorf("%w: idem shard requires catchup", ErrCatchupAborted)
			}

			safeLSN, unpinFloor := s.pinSnapFloor()
			defer unpinFloor()

			if minSnapLSN > 0 && safeLSN < minSnapLSN {
				return fmt.Errorf("%w: idem applied lsn %d < snap lsn %d", ErrCatchupAborted, safeLSN, minSnapLSN)
			}
			if s.rt.CommitTracking() && safeLSN > s.rt.CommittedLSN() {
				return fmt.Errorf("%w: idem applied lsn %d exceeds committed lsn %d", ErrCatchupAborted, safeLSN, s.rt.CommittedLSN())
			}

			// Pin the WAL starting at safeLSN+1 BEFORE reading WAL metadata or
			// scanning stripes so concurrent reclamation cannot advance past
			// safeLSN+1 (even when safeLSN == 0).
			pinLSN := safeLSN + 1
			if safeLSN == math.MaxUint64 {
				pinLSN = math.MaxUint64
			}
			unpinWAL := s.rt.PinWAL(pinLSN)
			keepWALPin := false
			defer func() {
				if !keepWALPin && unpinWAL != nil {
					unpinWAL()
				}
			}()

			tipTerm, durableLSN, _, tipHash := s.WALState()
			metaTerm, metaHash, err := s.resolveWALMetaAtLSN(safeLSN, durableLSN, tipTerm, tipHash)
			if err != nil {
				return err
			}

			cutoffMS := s.sweepCutoffMS()
			var items []idemSnapItem
			for i := range s.stripes {
				st := &s.stripes[i]
				st.mu.RLock()
				for k, ent := range st.entries {
					eff, ok := effectiveCommittedIdemEntry(ent, safeLSN, true)
					if !ok || cutoffMS >= eff.expiresAtMS {
						continue
					}
					items = append(items, idemSnapItem{mk: k, ent: eff})
				}
				st.mu.RUnlock()
			}

			blob = encodeIdemDiskSnapshot(metaTerm, safeLSN, metaHash, items)
			actualLSN = safeLSN
			walUnpin = unpinWAL
			keepWALPin = true
			return nil
		})
	})
	if pinErr != nil {
		return 0, 0, nil, nil, mapIdemShardErr(pinErr)
	}

	m := &s.memSnap
	m.mu.Lock()
	m.nextPinID++
	pinID = m.nextPinID
	pin := &idemMemPin{
		id:   pinID,
		lsn:  actualLSN,
		data: blob,
	}
	if m.pinsByID == nil {
		m.pinsByID = make(map[uint64]*idemMemPin)
	}
	m.pinsByID[pinID] = pin
	m.mu.Unlock()

	files := []SnapshotFile{
		{
			Family:   SnapshotFamilyBlock,
			Name:     idemSnapFilename,
			Size:     int64(len(blob)),
			Checksum: crc32.Checksum(blob, idemSnapCRC32Table),
		},
	}

	var once sync.Once
	unpin := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.pinsByID, pin.id)
			m.mu.Unlock()
			if walUnpin != nil {
				walUnpin()
			}
		})
	}
	return pinID, actualLSN, files, unpin, nil
}

func (a idemMemFileSnap) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	s := a.s
	if s.rt.Closed() {
		return 0, engine.ErrEngineClosed
	}
	if family != SnapshotFamilyBlock || name != idemSnapFilename {
		return 0, fmt.Errorf("cluster: idem mem snapshot has no file %q in family %d", name, family)
	}
	if off < 0 {
		return 0, fmt.Errorf("cluster: negative snapshot read offset %d", off)
	}

	m := &s.memSnap
	m.mu.Lock()
	pin := m.pinsByID[pinID]
	var data []byte
	if pin != nil {
		data = pin.data
	}
	m.mu.Unlock()
	if data == nil {
		return 0, fmt.Errorf("cluster: snapshot pin %d is not active", pinID)
	}
	return copySnapshotChunk(data, off, buf)
}

func (a idemMemFileSnap) WipeForInstall() error {
	return mapIdemShardErr(a.s.rt.WipeForInstall())
}

func (a idemMemFileSnap) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	s := a.s
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Installing() {
		return errors.New("cluster: idem mem snapshot install is not active")
	}
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: idem mem snapshot has no family %d", family)
	}
	if name != idemSnapFilename {
		return fmt.Errorf("cluster: idem mem snapshot unexpected file %q", name)
	}
	if off < 0 {
		return fmt.Errorf("cluster: negative snapshot write offset %d", off)
	}

	m := &s.memSnap
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.installing {
		return errors.New("cluster: idem mem snapshot install is not active")
	}
	if s.snapFS != nil {
		f, err := s.snapFS.Open(idemSnapTmpFilename)
		if err != nil {
			return fmt.Errorf("cluster: open %s: %w", idemSnapTmpFilename, err)
		}
		if !m.wroteAny {
			if err := f.Truncate(0); err != nil {
				_ = f.Close()
				return fmt.Errorf("cluster: truncate %s: %w", idemSnapTmpFilename, err)
			}
			m.wroteAny = true
		}
		if len(data) > 0 {
			if err := pwriteAllFile(f, data, off); err != nil {
				_ = f.Close()
				return fmt.Errorf("cluster: write %s: %w", idemSnapTmpFilename, err)
			}
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("cluster: close %s: %w", idemSnapTmpFilename, err)
		}
		return nil
	}

	m.wroteAny = true
	if off == 0 && len(data) == 0 {
		if m.incoming == nil {
			m.incoming = []byte{}
		}
		return nil
	}
	end := off + int64(len(data))
	if end > int64(len(m.incoming)) {
		grown := make([]byte, end)
		copy(grown, m.incoming)
		m.incoming = grown
	}
	copy(m.incoming[off:], data)
	return nil
}

func (a idemMemFileSnap) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	s := a.s
	if s.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !s.rt.Installing() {
		return errors.New("cluster: idem mem snapshot install is not active")
	}
	if family != SnapshotFamilyBlock {
		return fmt.Errorf("cluster: idem mem snapshot has no family %d", family)
	}
	if name != idemSnapFilename {
		return fmt.Errorf("cluster: idem mem snapshot unexpected file %q", name)
	}

	m := &s.memSnap
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.installing {
		return errors.New("cluster: idem mem snapshot install is not active")
	}
	if s.snapFS != nil {
		f, err := s.snapFS.Open(idemSnapTmpFilename)
		if err != nil {
			return fmt.Errorf("cluster: open %s: %w", idemSnapTmpFilename, err)
		}
		if !m.wroteAny {
			if err := f.Truncate(0); err != nil {
				_ = f.Close()
				return fmt.Errorf("cluster: truncate %s: %w", idemSnapTmpFilename, err)
			}
			m.wroteAny = true
		}
		// Verify full-file Castagnoli CRC32C and binary integrity BEFORE
		// syncing/marking finalized so corrupt files are rejected and removed.
		sz, err := f.Size()
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("cluster: stat %s: %w", idemSnapTmpFilename, err)
		}
		buf := make([]byte, sz)
		if sz > 0 {
			if err := preadAllFile(f, buf, 0); err != nil {
				_ = f.Close()
				return fmt.Errorf("cluster: read %s: %w", idemSnapTmpFilename, err)
			}
		}
		gotCRC := crc32.Checksum(buf, idemSnapCRC32Table)
		if gotCRC != expectedChecksum {
			_ = f.Close()
			m.wroteAny = false
			m.finalized = false
			return s.discardIdemSnapTmp(fmt.Errorf("%w: %s checksum mismatch (got 0x%08x, want 0x%08x)", ErrInvalidMessage, name, gotCRC, expectedChecksum))
		}
		if _, _, _, _, err := decodeIdemDiskSnapshot(buf, idemSnapTmpFilename); err != nil {
			_ = f.Close()
			m.wroteAny = false
			m.finalized = false
			return s.discardIdemSnapTmp(err)
		}
		if err := f.Fdatasync(); err != nil {
			_ = f.Close()
			return fmt.Errorf("cluster: sync %s: %w", idemSnapTmpFilename, err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("cluster: close %s: %w", idemSnapTmpFilename, err)
		}
		if err := s.snapFS.SyncDir(); err != nil {
			return fmt.Errorf("cluster: sync dir for %s: %w", idemSnapTmpFilename, err)
		}
		m.finalized = true
		return nil
	}

	gotCRC := crc32.Checksum(m.incoming, idemSnapCRC32Table)
	if gotCRC != expectedChecksum {
		m.incoming = nil
		m.wroteAny = false
		m.finalized = false
		return fmt.Errorf("%w: %s checksum mismatch (got 0x%08x, want 0x%08x)", ErrInvalidMessage, name, gotCRC, expectedChecksum)
	}
	if _, _, _, _, err := decodeIdemDiskSnapshot(m.incoming, idemSnapFilename); err != nil {
		m.incoming = nil
		m.wroteAny = false
		m.finalized = false
		return err
	}
	m.finalized = true
	return nil
}

func (a idemMemFileSnap) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return mapIdemShardErr(a.s.rt.ResetFromSnapshot(context.Background(), term, snapLSN, prefixHash))
}

func (a idemMemFileSnap) stageEmptySnapshotForReset() error {
	blob := encodeIdemDiskSnapshot(0, 0, 0, nil)
	if err := a.WriteSnapshotChunk(SnapshotFamilyBlock, idemSnapFilename, 0, blob); err != nil {
		return err
	}
	return a.FinalizeSnapshotFile(SnapshotFamilyBlock, idemSnapFilename, crc32.Checksum(blob, idemSnapCRC32Table))
}

func (a idemMemFileSnap) AbortSnapshotInstall() {
	if !a.s.rt.Installing() {
		return
	}
	_ = a.s.rt.AbortSnapshotInstall()
}

func (s *IdemStore) commitMemSnapshotInstallLocked(expectedLSN, expectedPrefixHash uint64, staging *shard.ListStaging) (uint64, error) {
	m := &s.memSnap
	m.mu.Lock()
	if !m.installing {
		m.mu.Unlock()
		return 0, errors.New("cluster: idem mem snapshot install is not active")
	}
	if !m.finalized {
		m.mu.Unlock()
		return 0, fmt.Errorf("cluster: idem mem snapshot missing finalized %q", idemSnapFilename)
	}
	buf := bytes.Clone(m.incoming)
	m.mu.Unlock()

	var (
		gotLSN  uint64
		gotHash uint64
		items   []idemSnapItem
		err     error
	)
	if s.snapFS != nil {
		_, gotLSN, gotHash, items, err = s.readDiskSnapshotFileLocked(idemSnapTmpFilename)
		if err != nil {
			return 0, err
		}
		if gotLSN != expectedLSN {
			return gotLSN, fmt.Errorf("cluster: installed idem mem snapshot lsn %d does not match snap lsn %d", gotLSN, expectedLSN)
		}
		if expectedLSN > 0 && expectedPrefixHash != 0 {
			if s.wal != nil {
				if gotHash != expectedPrefixHash {
					return gotLSN, fmt.Errorf("cluster: installed idem mem snapshot prefix hash 0x%x does not match expected 0x%x: %w",
						gotHash, expectedPrefixHash, wal.ErrPrefixHashMismatch)
				}
			} else if gotHash != 0 && gotHash != expectedPrefixHash {
				return gotLSN, fmt.Errorf("cluster: installed idem mem snapshot prefix hash 0x%x does not match expected 0x%x: %w",
					gotHash, expectedPrefixHash, wal.ErrPrefixHashMismatch)
			}
		}
		if err := s.commitDiskSnapshotLocked(); err != nil {
			return 0, err
		}
	} else {
		_, gotLSN, gotHash, items, err = decodeIdemDiskSnapshot(buf, idemSnapFilename)
		if err != nil {
			return 0, err
		}
		if gotLSN != expectedLSN {
			return gotLSN, fmt.Errorf("cluster: installed idem mem snapshot lsn %d does not match snap lsn %d", gotLSN, expectedLSN)
		}
		if expectedLSN > 0 && expectedPrefixHash != 0 {
			if s.wal != nil {
				if gotHash != expectedPrefixHash {
					return gotLSN, fmt.Errorf("cluster: installed idem mem snapshot prefix hash 0x%x does not match expected 0x%x: %w",
						gotHash, expectedPrefixHash, wal.ErrPrefixHashMismatch)
				}
			} else if gotHash != 0 && gotHash != expectedPrefixHash {
				return gotLSN, fmt.Errorf("cluster: installed idem mem snapshot prefix hash 0x%x does not match expected 0x%x: %w",
					gotHash, expectedPrefixHash, wal.ErrPrefixHashMismatch)
			}
		}
	}

	m.mu.Lock()
	m.installing = false
	m.wroteAny = false
	m.finalized = false
	m.incoming = nil
	m.mu.Unlock()

	s.clearAllStripes()
	s.clearAllKeyGates()
	for _, it := range items {
		st := &s.stripes[idemStripeIndex(it.mk.accountID, it.mk.key)]
		st.mu.Lock()
		st.entries[it.mk] = it.ent
		st.mu.Unlock()
	}
	s.lastSnapLSN = gotLSN
	staging.Reset(gotLSN)
	if len(items) > 0 {
		s.markHasData()
	} else {
		s.hasData.Store(false)
	}
	return gotLSN, nil
}

func preadAllFile(f sys.File, buf []byte, off int64) error {
	for read := 0; read < len(buf); {
		n, err := f.Pread(buf[read:], off+int64(read))
		if n > 0 {
			read += n
		}
		if err != nil {
			if errors.Is(err, io.EOF) && read == len(buf) {
				return nil
			}
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func pwriteAllFile(f sys.File, data []byte, off int64) error {
	for written := 0; written < len(data); {
		n, err := f.Pwrite(data[written:], off+int64(written))
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		written += n
	}
	return nil
}

func encodeIdemDiskSnapshot(term, snapLSN, prefixHash uint64, items []idemSnapItem) []byte {
	sortIdemSnapItems(items)
	w := newBinWriter(40 + len(items)*64)
	w.putUint32(idemDiskSnapMagic)
	w.putUint8(idemDiskSnapVersion)
	w.putUint64(term)
	w.putUint64(snapLSN)
	w.putUint64(prefixHash)
	w.putUint32(uint32(len(items)))
	for _, it := range items {
		w.putString(it.mk.accountID)
		w.putString(it.mk.key)
		w.buf = append(w.buf, it.ent.runID[:]...)
		w.putInt64(it.ent.expiresAtMS)
		w.putBool(it.ent.tombstoned)
	}
	checksum := crc32.Checksum(w.buf, idemSnapCRC32Table)
	w.putUint32(checksum)
	return w.buf
}

func decodeIdemDiskSnapshot(buf []byte, filename string) (term, snapLSN, prefixHash uint64, items []idemSnapItem, err error) {
	const minSnapBytes = 4 + 1 + 8 + 8 + 8 + 4 + 4
	if len(buf) < minSnapBytes {
		return 0, 0, 0, nil, fmt.Errorf("%w: truncated %s (%d bytes)", ErrInvalidMessage, filename, len(buf))
	}
	body := buf[:len(buf)-4]
	wantCRC := binary.LittleEndian.Uint32(buf[len(buf)-4:])
	gotCRC := crc32.Checksum(body, idemSnapCRC32Table)
	if gotCRC != wantCRC {
		return 0, 0, 0, nil, fmt.Errorf("%w: %s checksum mismatch (got 0x%x, want 0x%x)", ErrInvalidMessage, filename, gotCRC, wantCRC)
	}

	r := newBinReader(body)
	magic, err := r.getUint32()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if magic != idemDiskSnapMagic {
		return 0, 0, 0, nil, fmt.Errorf("%w: bad %s magic 0x%x", ErrInvalidMessage, filename, magic)
	}
	ver, err := r.getUint8()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if ver != idemDiskSnapVersion {
		return 0, 0, 0, nil, fmt.Errorf("%w: unsupported %s version %d", ErrInvalidMessage, filename, ver)
	}
	if term, err = r.getUint64(); err != nil {
		return 0, 0, 0, nil, err
	}
	if snapLSN, err = r.getUint64(); err != nil {
		return 0, 0, 0, nil, err
	}
	if prefixHash, err = r.getUint64(); err != nil {
		return 0, 0, 0, nil, err
	}
	count, err := r.getUint32()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	if uint64(count) > uint64(r.remaining()/idemSnapMinItemBytes) || count > math.MaxInt32 {
		return 0, 0, 0, nil, fmt.Errorf("%w: implausible %s entry count %d (remaining=%d)", ErrInvalidMessage, filename, count, r.remaining())
	}
	items = make([]idemSnapItem, 0, count)
	for range count {
		acct, err := r.getString()
		if err != nil {
			return 0, 0, 0, nil, err
		}
		key, err := r.getString()
		if err != nil {
			return 0, 0, 0, nil, err
		}
		if r.remaining() < 16 {
			return 0, 0, 0, nil, fmt.Errorf("%w: truncated runID in %s", ErrInvalidMessage, filename)
		}
		var runID ulid.ULID
		copy(runID[:], r.b[r.off:r.off+16])
		r.off += 16
		expMS, err := r.getInt64()
		if err != nil {
			return 0, 0, 0, nil, err
		}
		tomb, err := r.getBool()
		if err != nil {
			return 0, 0, 0, nil, err
		}
		items = append(items, idemSnapItem{
			mk: idemMapKey{accountID: acct, key: key},
			ent: idemEntry{
				runID:       runID,
				expiresAtMS: expMS,
				tombstoned:  tomb,
			},
		})
	}
	if err := r.checkExact(); err != nil {
		return 0, 0, 0, nil, err
	}
	return term, snapLSN, prefixHash, items, nil
}

// stageMemSnapshotRestoreLocked encodes items into the IDMS disk snapshot
// format and stages it as if received via WriteSnapshotChunk + FinalizeSnapshotFile
// so legacy IdemStore.Restore runs through shard.Runtime.ResetFromSnapshot.
func (s *IdemStore) stageMemSnapshotRestoreLocked(term, snapLSN, prefixHash uint64, items []idemSnapItem) error {
	blob := encodeIdemDiskSnapshot(term, snapLSN, prefixHash, items)
	snap := idemMemFileSnap{s: s}
	if err := snap.WriteSnapshotChunk(SnapshotFamilyBlock, idemSnapFilename, 0, blob); err != nil {
		return err
	}
	return snap.FinalizeSnapshotFile(SnapshotFamilyBlock, idemSnapFilename, crc32.Checksum(blob, idemSnapCRC32Table))
}

// discardIdemSnapTmp removes idem.snap.tmp after a failed finalize check and
// returns cause joined with any remove or directory sync error.  without them
// the caller does not know that the rejected file can still be on disk.
func (s *IdemStore) discardIdemSnapTmp(cause error) error {
	var rmErr, syncErr error
	if err := s.snapFS.Remove(idemSnapTmpFilename); err != nil && !errors.Is(err, fs.ErrNotExist) {
		rmErr = fmt.Errorf("cluster: remove %s: %w", idemSnapTmpFilename, err)
	}
	if err := s.snapFS.SyncDir(); err != nil {
		syncErr = fmt.Errorf("cluster: sync dir for %s: %w", idemSnapTmpFilename, err)
	}
	return errors.Join(cause, rmErr, syncErr)
}
