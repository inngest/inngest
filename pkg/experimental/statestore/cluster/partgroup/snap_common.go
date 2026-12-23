package partgroup

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"slices"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	GroupSnapMagic     = "KVGS"
	GroupSnapVersionV1 = uint8(1)
	GroupSnapVersion   = uint8(2)

	GroupSnapFlagActive        uint8 = 1 << 0
	GroupSnapFlagSnapInstalled uint8 = 1 << 1

	GroupMemSnapMagic   = uint32(0x4B56474D) // "KVGM"
	GroupMemSnapVersion = uint32(1)
)

var groupMemSnapCRCTable = crc32.MakeTable(crc32.Castagnoli)

// -----------------------------------------------------------------------------
// Shared Install Marker Helper (pebblesnap.Manager / MetaFS / in-memory fallback)
// -----------------------------------------------------------------------------

type InstallMarkerHelper struct {
	MarkerMgr *pebblesnap.Manager
	MetaFS    sys.FileStore
	memMu     sync.Mutex
	memMarker bool
}

func (h *InstallMarkerHelper) Has() (bool, error) {
	if h.MarkerMgr != nil {
		return h.MarkerMgr.HasInstallMarker()
	}
	if h.MetaFS != nil {
		return installmarker.Has(h.MetaFS)
	}
	h.memMu.Lock()
	m := h.memMarker
	h.memMu.Unlock()
	return m, nil
}

func (h *InstallMarkerHelper) Write() error {
	if h.MarkerMgr != nil {
		err := h.MarkerMgr.WriteInstallMarker()
		if err != nil && errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
			return fmt.Errorf("%w: %w", shard.ErrInstallMarkerIndeterminate, err)
		}
		return err
	}
	if h.MetaFS != nil {
		err := installmarker.Write(h.MetaFS)
		if err != nil && errors.Is(err, engine.ErrInstallMarkerIndeterminate) {
			return fmt.Errorf("%w: %w", shard.ErrInstallMarkerIndeterminate, err)
		}
		return err
	}
	h.memMu.Lock()
	h.memMarker = true
	h.memMu.Unlock()
	return nil
}

func (h *InstallMarkerHelper) Remove() error {
	if h.MarkerMgr != nil {
		return h.MarkerMgr.RemoveInstallMarker()
	}
	if h.MetaFS != nil {
		return installmarker.Remove(h.MetaFS)
	}
	h.memMu.Lock()
	h.memMarker = false
	h.memMu.Unlock()
	return nil
}

func (h *InstallMarkerHelper) Close() error {
	if h.MarkerMgr != nil {
		return h.MarkerMgr.Close()
	}
	return nil
}

// -----------------------------------------------------------------------------
// Shared Block-Family Catchup Snapshot Helpers
// -----------------------------------------------------------------------------

func ValidateBlockSnapWriteArgs(name string, off int64, dataLen int) error {
	if !pebblesnap.ValidFilename(name) {
		return fmt.Errorf("cluster: invalid snapshot filename %q", name)
	}
	if off < 0 || int64(dataLen) > math.MaxInt64-off {
		return fmt.Errorf("cluster: invalid snapshot write offset %d len %d", off, dataLen)
	}
	return nil
}

func WriteIncomingBlockChunkLocked(
	incoming map[string][]byte,
	finalized map[string]bool,
	name string,
	off int64,
	data []byte,
) error {
	delete(finalized, name)
	buf := incoming[name]
	if off == 0 && len(data) == 0 {
		if buf == nil {
			incoming[name] = []byte{}
		}
		return nil
	}
	end := off + int64(len(data))
	if end > int64(math.MaxInt) {
		return fmt.Errorf("cluster: snapshot chunk end %d exceeds max slice size", end)
	}
	if end > int64(cap(buf)) {
		newCap := max(int64(cap(buf))*2, end)
		if newCap > int64(math.MaxInt) {
			newCap = end
		}
		grown := make([]byte, end, newCap)
		copy(grown, buf)
		buf = grown
	} else if end > int64(len(buf)) {
		buf = buf[:end]
	}
	copy(buf[off:], data)
	incoming[name] = buf
	return nil
}

func FinalizeIncomingBlockFileLocked(
	groupLabel string,
	incoming map[string][]byte,
	finalized map[string]bool,
	name string,
	expectedChecksum uint32,
) error {
	data, ok := incoming[name]
	if !ok {
		data = []byte{}
		incoming[name] = data
	}
	gotCRC := crc32.Checksum(data, groupMemSnapCRCTable)
	if (len(data) > 0 && expectedChecksum == 0) || gotCRC != expectedChecksum {
		delete(incoming, name)
		delete(finalized, name)
		return fmt.Errorf("%w: %s snapshot %q checksum mismatch (got 0x%08x, want 0x%08x)",
			wire.ErrInvalidMessage, groupLabel, name, gotCRC, expectedChecksum)
	}
	finalized[name] = true
	return nil
}

// -----------------------------------------------------------------------------
// Shared Group Manifest, KV Stream Codec, and MemDB Group Snapshot Store
// -----------------------------------------------------------------------------

type GroupSnapPartRecord struct {
	PartID        partition.PartitionID
	Meta          pebblepool.PartitionMeta
	Active        bool
	SnapInstalled bool
	SnapEpoch     partition.OwnershipEpoch
	SnapSeq       partition.PartitionSeq
	FileName      string
}

type GroupSnapTombstone struct {
	PartID              partition.PartitionID
	ReclaimedBelowEpoch partition.OwnershipEpoch
}

type GroupSnapManifest struct {
	SnapLSN    uint64
	Parts      []GroupSnapPartRecord
	Tombstones []GroupSnapTombstone
}

func EncodeGroupManifest(m GroupSnapManifest) []byte {
	w := wire.NewBinWriter(32 + len(m.Parts)*112 + len(m.Tombstones)*16)
	w.Buf = append(w.Buf, GroupSnapMagic...)
	w.PutUint8(GroupSnapVersion)
	w.PutUint64(m.SnapLSN)
	w.PutUint32(uint32(len(m.Parts)))
	for _, p := range m.Parts {
		w.PutUint64(uint64(p.PartID))
		w.PutUint8(uint8(p.Meta.State))
		w.PutUint64(p.Meta.Incarnation)
		w.PutUint64(p.Meta.AppliedGroupLSN)
		w.PutUint64(p.Meta.AppliedPartitionSeq)
		w.PutUint64(p.Meta.OwnershipEpoch)
		w.PutUint64(p.Meta.FrozenAtSeq)
		w.PutUint64(p.Meta.FrozenEpoch)
		w.PutUint64(p.Meta.ReclaimedBelowEpoch)
		w.PutUint64(p.Meta.StagingTargetGen)
		w.PutUint64(p.Meta.SnapDigest)
		var flags uint8
		if p.Active {
			flags |= GroupSnapFlagActive
		}
		if p.SnapInstalled {
			flags |= GroupSnapFlagSnapInstalled
		}
		w.PutUint8(flags)
		w.PutUint64(uint64(p.SnapEpoch))
		w.PutUint64(uint64(p.SnapSeq))
		w.PutString(p.FileName)
	}
	w.PutUint32(uint32(len(m.Tombstones)))
	for _, ts := range m.Tombstones {
		w.PutUint64(uint64(ts.PartID))
		w.PutUint64(uint64(ts.ReclaimedBelowEpoch))
	}
	return w.Buf
}

func DecodeGroupManifest(raw []byte) (GroupSnapManifest, error) {
	var m GroupSnapManifest
	if len(raw) < 4+1+8+4 {
		return m, fmt.Errorf("%w: truncated kvgroup snapshot manifest", wire.ErrInvalidMessage)
	}
	if string(raw[0:4]) != GroupSnapMagic {
		return m, fmt.Errorf("%w: invalid kvgroup snapshot manifest magic", wire.ErrInvalidMessage)
	}
	r := wire.NewBinReader(raw[4:])
	ver, err := r.GetUint8()
	if err != nil {
		return m, err
	}
	if ver != GroupSnapVersionV1 && ver != GroupSnapVersion {
		return m, fmt.Errorf("%w: unsupported kvgroup snapshot version %d", topology.ErrIncompatibleFormat, ver)
	}
	if m.SnapLSN, err = r.GetUint64(); err != nil {
		return m, err
	}
	n, err := r.GetUint32()
	if err != nil {
		return m, err
	}
	if uint64(n) > uint64(r.Remaining()/64+1) || n > math.MaxInt32 {
		return m, fmt.Errorf("%w: implausible kvgroup snapshot partition count %d", wire.ErrInvalidMessage, n)
	}
	if n > 0 {
		m.Parts = make([]GroupSnapPartRecord, n)
	}
	for i := range n {
		var rec GroupSnapPartRecord
		pid, err := r.GetUint64()
		if err != nil {
			return m, err
		}
		rec.PartID = partition.PartitionID(pid)
		if !rec.PartID.Valid() {
			return m, fmt.Errorf("%w: invalid partition ID in snapshot manifest", wire.ErrInvalidMessage)
		}
		st, err := r.GetUint8()
		if err != nil {
			return m, err
		}
		rec.Meta.Version = pebblepool.PartitionMetaVersion
		rec.Meta.State = pebblepool.PartitionState(st)
		if !rec.Meta.State.Valid() || rec.Meta.State == pebblepool.StateDeleted {
			return m, fmt.Errorf("%w: invalid partition state %d in snapshot manifest", wire.ErrInvalidMessage, st)
		}
		if rec.Meta.Incarnation, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.AppliedGroupLSN, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.AppliedPartitionSeq, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.OwnershipEpoch, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.FrozenAtSeq, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.FrozenEpoch, err = r.GetUint64(); err != nil {
			return m, err
		}
		if rec.Meta.ReclaimedBelowEpoch, err = r.GetUint64(); err != nil {
			return m, err
		}
		if ver >= GroupSnapVersion {
			if rec.Meta.StagingTargetGen, err = r.GetUint64(); err != nil {
				return m, err
			}
			if rec.Meta.SnapDigest, err = r.GetUint64(); err != nil {
				return m, err
			}
		}
		flags, err := r.GetUint8()
		if err != nil {
			return m, err
		}
		rec.Active = (flags & GroupSnapFlagActive) != 0
		rec.SnapInstalled = (flags & GroupSnapFlagSnapInstalled) != 0
		se, err := r.GetUint64()
		if err != nil {
			return m, err
		}
		rec.SnapEpoch = partition.OwnershipEpoch(se)
		ss, err := r.GetUint64()
		if err != nil {
			return m, err
		}
		rec.SnapSeq = partition.PartitionSeq(ss)
		if rec.FileName, err = r.GetString(); err != nil {
			return m, err
		}
		if !pebblesnap.ValidFilename(rec.FileName) {
			return m, fmt.Errorf("%w: invalid snapshot partition filename %q", wire.ErrInvalidMessage, rec.FileName)
		}
		m.Parts[i] = rec
	}
	if r.Remaining() > 0 {
		nt, err := r.GetUint32()
		if err != nil {
			return m, err
		}
		if uint64(nt) > uint64(r.Remaining()/16+1) || nt > math.MaxInt32 {
			return m, fmt.Errorf("%w: implausible kvgroup snapshot tombstone count %d", wire.ErrInvalidMessage, nt)
		}
		if nt > 0 {
			m.Tombstones = make([]GroupSnapTombstone, nt)
		}
		for i := range nt {
			pid, err := r.GetUint64()
			if err != nil {
				return m, err
			}
			rb, err := r.GetUint64()
			if err != nil {
				return m, err
			}
			m.Tombstones[i] = GroupSnapTombstone{
				PartID:              partition.PartitionID(pid),
				ReclaimedBelowEpoch: partition.OwnershipEpoch(rb),
			}
		}
	}
	if err := r.CheckDone(); err != nil {
		return m, err
	}
	return m, nil
}

type KVStreamEntryIterator struct {
	Data []byte
	off  int
	key  []byte
	val  []byte
	err  error
}

func (it *KVStreamEntryIterator) Next() bool {
	if it.err != nil || it.off >= len(it.Data) {
		return false
	}
	if len(it.Data)-it.off < 4 {
		it.err = fmt.Errorf("%w: truncated kv stream key length", wire.ErrInvalidMessage)
		return false
	}
	kLen := int(binary.BigEndian.Uint32(it.Data[it.off : it.off+4]))
	it.off += 4
	if kLen < 0 || len(it.Data)-it.off < kLen+4 {
		it.err = fmt.Errorf("%w: truncated kv stream key body", wire.ErrInvalidMessage)
		return false
	}
	it.key = it.Data[it.off : it.off+kLen : it.off+kLen]
	it.off += kLen
	vLen := int(binary.BigEndian.Uint32(it.Data[it.off : it.off+4]))
	it.off += 4
	if vLen < 0 || len(it.Data)-it.off < vLen {
		it.err = fmt.Errorf("%w: truncated kv stream value body", wire.ErrInvalidMessage)
		return false
	}
	it.val = it.Data[it.off : it.off+vLen : it.off+vLen]
	it.off += vLen
	return true
}

func (it *KVStreamEntryIterator) Key() []byte   { return it.key }
func (it *KVStreamEntryIterator) Value() []byte { return it.val }
func (it *KVStreamEntryIterator) Err() error    { return it.err }

func AppendKVStreamEntry(dst, k, v []byte) []byte {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(k)))
	dst = append(dst, lenBuf[:]...)
	dst = append(dst, k...)
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(v)))
	dst = append(dst, lenBuf[:]...)
	dst = append(dst, v...)
	return dst
}

func EncodeGroupMemSnap(manifest GroupSnapManifest, blobs map[string][]byte) []byte {
	manBytes := EncodeGroupManifest(manifest)
	size := 4 + 4 + 4 + len(manBytes) + 4 + 4
	for _, pr := range manifest.Parts {
		size += 8 + 4 + len(blobs[pr.FileName])
	}
	w := wire.NewBinWriter(size)
	w.PutUint32(GroupMemSnapMagic)
	w.PutUint32(GroupMemSnapVersion)
	w.PutBytes(manBytes)
	w.PutUint32(uint32(len(manifest.Parts)))
	for _, pr := range manifest.Parts {
		w.PutUint64(uint64(pr.PartID))
		w.PutBytes(blobs[pr.FileName])
	}
	crc := crc32.Checksum(w.Buf, groupMemSnapCRCTable)
	w.PutUint32(crc)
	return w.Buf
}

func DecodeGroupMemSnap(data []byte) (GroupSnapManifest, map[string][]byte, error) {
	if len(data) < 16 {
		return GroupSnapManifest{}, nil, fmt.Errorf("%w: kvgroup memsnap truncated", wire.ErrInvalidMessage)
	}
	body := data[:len(data)-4]
	wantCRC := binary.LittleEndian.Uint32(data[len(data)-4:])
	if gotCRC := crc32.Checksum(body, groupMemSnapCRCTable); gotCRC != wantCRC {
		return GroupSnapManifest{}, nil, fmt.Errorf("%w: kvgroup memsnap crc mismatch", wire.ErrInvalidMessage)
	}
	r := wire.NewBinReader(body)
	magic, err := r.GetUint32()
	if err != nil {
		return GroupSnapManifest{}, nil, err
	}
	if magic != GroupMemSnapMagic {
		return GroupSnapManifest{}, nil, fmt.Errorf("%w: bad kvgroup memsnap magic", wire.ErrInvalidMessage)
	}
	ver, err := r.GetUint32()
	if err != nil {
		return GroupSnapManifest{}, nil, err
	}
	if ver != GroupMemSnapVersion {
		return GroupSnapManifest{}, nil, fmt.Errorf("%w: unsupported kvgroup memsnap version %d", wire.ErrInvalidMessage, ver)
	}
	manBytes, err := r.GetBytes()
	if err != nil {
		return GroupSnapManifest{}, nil, err
	}
	man, err := DecodeGroupManifest(manBytes)
	if err != nil {
		return GroupSnapManifest{}, nil, err
	}
	count, err := r.GetUint32()
	if err != nil {
		return GroupSnapManifest{}, nil, err
	}
	if int(count) != len(man.Parts) {
		return GroupSnapManifest{}, nil, fmt.Errorf("%w: kvgroup memsnap part count mismatch", wire.ErrInvalidMessage)
	}
	blobs := make(map[string][]byte, len(man.Parts))
	for i := range man.Parts {
		pid, err := r.GetUint64()
		if err != nil {
			return GroupSnapManifest{}, nil, err
		}
		if partition.PartitionID(pid) != man.Parts[i].PartID {
			return GroupSnapManifest{}, nil, fmt.Errorf("%w: kvgroup memsnap part id mismatch", wire.ErrInvalidMessage)
		}
		blob, err := r.GetBytes()
		if err != nil {
			return GroupSnapManifest{}, nil, err
		}
		blobs[man.Parts[i].FileName] = blob
	}
	if err := r.CheckDone(); err != nil {
		return GroupSnapManifest{}, nil, err
	}
	return man, blobs, nil
}

// MemGroupSnapStore serializes atomic MemDB group-snapshot Persist, Load,
// and Remove operations on MetaFS under lockrank.PartGroupMemSnap.
type MemGroupSnapStore struct {
	mu      lockrank.Mutex[lockrank.PartGroupMemSnap]
	GroupID uint32
	MemDB   *pebblepool.MemDB
	MetaFS  sys.FileStore
	Name    string
	TmpName string
}

// Persist exports the group's immutable durable snapshot from MemDB and writes
// it atomically to MetaFS (tmp -> Fdatasync -> Close -> Rename -> SyncDir).
func (s *MemGroupSnapStore) Persist(ctx context.Context, snapLSN uint64) error {
	if s.MemDB == nil || s.MetaFS == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	gm, durableParts, tombstones, err := s.MemDB.ExportMemGroupDurable(ctx, s.GroupID)
	if err != nil {
		return err
	}
	if gm.AppliedGroupLSN > 0 {
		snapLSN = gm.AppliedGroupLSN
	}
	manifest := GroupSnapManifest{
		SnapLSN:    snapLSN,
		Parts:      make([]GroupSnapPartRecord, 0, len(durableParts)),
		Tombstones: make([]GroupSnapTombstone, 0, len(tombstones)),
	}
	blobs := make(map[string][]byte, len(durableParts))
	for _, part := range durableParts {
		var stream []byte
		for _, kv := range part.Entries {
			stream = AppendKVStreamEntry(stream, kv.Key, kv.Value)
		}
		if stream == nil {
			stream = []byte{}
		}
		fileName := fmt.Sprintf("part-%d.bin", part.PartitionID)
		rec := GroupSnapPartRecord{
			PartID:        part.PartitionID,
			Meta:          part.Meta,
			FileName:      fileName,
			Active:        part.Meta.State == pebblepool.StateActive || part.Meta.State == pebblepool.StateFrozen,
			SnapInstalled: part.Meta.State == pebblepool.StateStaging,
		}
		if part.Meta.State == pebblepool.StateStaging {
			rec.SnapEpoch = partition.OwnershipEpoch(part.Meta.OwnershipEpoch)
			rec.SnapSeq = partition.PartitionSeq(part.Meta.AppliedPartitionSeq)
		}
		manifest.Parts = append(manifest.Parts, rec)
		blobs[fileName] = stream
	}
	for _, ts := range tombstones {
		if ts.Meta.ReclaimedBelowEpoch > 0 {
			manifest.Tombstones = append(manifest.Tombstones, GroupSnapTombstone{
				PartID:              ts.PartitionID,
				ReclaimedBelowEpoch: partition.OwnershipEpoch(ts.Meta.ReclaimedBelowEpoch),
			})
		}
	}
	encoded := EncodeGroupMemSnap(manifest, blobs)
	f, err := s.MetaFS.Open(s.TmpName)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		_ = s.MetaFS.Remove(s.TmpName)
		return err
	}
	if _, err := f.Pwrite(encoded, 0); err != nil {
		_ = f.Close()
		_ = s.MetaFS.Remove(s.TmpName)
		return err
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		_ = s.MetaFS.Remove(s.TmpName)
		return err
	}
	if err := f.Close(); err != nil {
		_ = s.MetaFS.Remove(s.TmpName)
		return err
	}
	if err := s.MetaFS.Rename(s.TmpName, s.Name); err != nil {
		_ = s.MetaFS.Remove(s.TmpName)
		return err
	}
	return s.MetaFS.SyncDir()
}

func LoadMemGroupSnapFile(fs sys.FileStore, name, tmpName string) ([]byte, bool, error) {
	if fs == nil {
		return nil, false, nil
	}
	names, err := fs.List()
	if err != nil {
		return nil, false, err
	}
	if slices.Contains(names, tmpName) {
		_ = fs.Remove(tmpName)
	}
	if !slices.Contains(names, name) {
		return nil, false, nil
	}
	f, err := fs.Open(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	sz, err := f.Size()
	if err != nil {
		return nil, false, err
	}
	if sz == 0 {
		return nil, false, nil
	}
	data := make([]byte, sz)
	var readTotal int64
	for readTotal < sz {
		n, rerr := f.Pread(data[readTotal:], readTotal)
		readTotal += int64(n)
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return nil, false, rerr
		}
		if n == 0 {
			break
		}
	}
	if readTotal != sz {
		return nil, false, fmt.Errorf("%w: short read %s (%d < %d)", wire.ErrInvalidMessage, name, readTotal, sz)
	}
	return data, true, nil
}

// Load restores MemDB from the MetaFS group snapshot when MemDB does not yet
// hold a positive AppliedGroupLSN for GroupID, returning any valid reclaimed
// partition tombstones AFTER releasing PartGroupMemSnap so callers can record
// them under PartGroupMu without rank inversion.
func (s *MemGroupSnapStore) Load(ctx context.Context) ([]GroupSnapTombstone, error) {
	if s.MemDB == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if gm, ok, err := s.MemDB.ReadGroupMeta(s.GroupID); err != nil {
		return nil, err
	} else if ok && gm.AppliedGroupLSN > 0 {
		return nil, nil
	}
	data, found, err := LoadMemGroupSnapFile(s.MetaFS, s.Name, s.TmpName)
	if err != nil || !found {
		return nil, err
	}
	man, blobs, err := DecodeGroupMemSnap(data)
	if err != nil {
		return nil, err
	}
	for _, pr := range man.Parts {
		it := &KVStreamEntryIterator{Data: blobs[pr.FileName]}
		if _, err := pebblepool.ImportMemPartition(ctx, s.MemDB, s.GroupID, pr.PartID, pr.Meta, it); err != nil {
			return nil, err
		}
	}
	var tombstones []GroupSnapTombstone
	for _, ts := range man.Tombstones {
		if !ts.PartID.Valid() || !ts.ReclaimedBelowEpoch.Valid() {
			continue
		}
		if err := s.MemDB.RecordPartitionTombstone(ctx, s.GroupID, ts.PartID, uint64(ts.ReclaimedBelowEpoch)); err != nil {
			return nil, err
		}
		tombstones = append(tombstones, ts)
	}
	if err := s.MemDB.SetGroupAppliedLSN(s.GroupID, man.SnapLSN); err != nil {
		return nil, err
	}
	if err := s.MemDB.FlushContext(ctx); err != nil {
		return nil, err
	}
	return tombstones, nil
}

// Remove deletes both the committed and temporary memsnap files from MetaFS.
func (s *MemGroupSnapStore) Remove() error {
	if s.MetaFS == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range []string{s.Name, s.TmpName} {
		if err := s.MetaFS.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return s.MetaFS.SyncDir()
}
