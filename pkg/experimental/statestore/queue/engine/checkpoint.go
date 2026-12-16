package engine

import (
	"encoding/binary"
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	ckptMagic   uint32 = 0x51434B50 // "QCKP"
	ckptVersion uint16 = 1

	ckptPtrMetaWireLen        = queue.PointerKeyWireLen + 1 + 7*8
	ckptHotItemMinWireLen     = queue.PointerKeyWireLen + 81
	ckptInProgMinWireLen      = queue.PointerKeyWireLen + 126
	ckptPendingFinalizeWireLen = 16 + 64 + 8 + 8
)

var errBadCheckpoint = errors.New("statestore/queue: corrupt checkpoint payload")

type ckptPointerMeta struct {
	Pointer          queue.PointerKey
	ColdCount        int64
	ColdFloorMS      int64
	ColdTailMaxAtMS  int64
	ColdWheelCount   int64
	ColdWheelMinAtMS int64
	Parked           bool
	WakeAtMS         int64
	LastUnparkedAtMS int64
	Sequential       bool
	StorageTier      ColdStorageTier
	ShallowFIFOBytes int64
}

type ckptHotItem struct {
	Pointer             queue.PointerKey
	AtMS                int64
	ItemIDHash          queue.ItemKey
	GroupID             [16]byte
	EnqueueLSN          uint64
	LastMutLSN          uint64
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	FarFuture           bool
	ItemID              []byte
	ConstraintKeys      []byte
	Payload             []byte
}

type ckptInProgItem struct {
	Pointer             queue.PointerKey
	AtMS                int64
	ItemIDHash          queue.ItemKey
	GroupID             [16]byte
	EnqueueLSN          uint64
	LastMutLSN          uint64
	Flags               uint16
	Attempt             uint32
	ScavengeCount       uint32
	ProvisionalExpiries uint32
	LeaseToken          uint64
	LeaseVersion        uint32
	ClaimedAtMS         int64
	LeaseExpiresAtMS    int64
	OwnerID             [16]byte
	ClientID            []byte
	Provisional         bool
	ItemID              []byte
	ConstraintKeys      []byte
	Payload             []byte
}

type ckptSnapshot struct {
	NextLeaseToken        uint64
	TombEpochSeq          uint64
	LastAppliedNowMS      int64
	GroupTombs            []GroupTombstone
	ItemTombs             []ItemTombstone
	PointerTombs          []PointerTombstone
	BulkRules             []BulkCancelRule
	ColdSuperseded        []Key16LSN
	Pointers              []ckptPointerMeta
	HeadItems             []ckptHotItem
	L0Items               []ckptHotItem
	InProgItems           []ckptInProgItem
	ColdIdxCommittedEpoch uint64
	ColdIdxAbortedEpochs  []EpochRange
	UnscrubbedDropLSN     uint64
	SeenMaxSec            uint32
	SeenEntries           []seenRingEntry
	ScopePriorities       []ckptScopePriority
	PausedScopes          []ckptPausedScope
	TrackedRuns               []RunTrackerSnapshotEntry
	EvictedColdItemCount      int64
	EvictedColdWheelCount     int64
	EvictedColdPtrCount       int64
	ColdIdxCutID              [16]byte
	EvictedReadyPtrCount      int64
	EvictedShallowPtrCount    int64
	EvictedShallowItemCount   int64
	EvictedShallowTombSafeLSN  uint64
	PendingFinalizes           []PendingFinalizeEntry
	EvictedRunCount            int64
	EvictedRunItemCount        int64
	EvictedRunFOECount         int64
	EvictedRunUnfinalizedCount int64
	EvictedSingletonLockCount  int64
	EvictedPendingFinCount     int64
	EvictedRunDigest           [16]byte
}

// checkpointPayloadCapacity estimates the buffer size to avoid copying the
// payload as it grows.  only the bytes appended by the encoder go to disk.
func checkpointPayloadCapacity(s *ckptSnapshot, shallowCount int) int {
	const fixedBytes = 256
	size := fixedBytes + ckptPtrMetaWireLen*len(s.Pointers) + 12*shallowCount
	size += 20*len(s.SeenEntries) + ckptPendingFinalizeWireLen*len(s.PendingFinalizes)
	for _, list := range [][]ckptHotItem{s.HeadItems, s.L0Items} {
		for i := range list {
			it := &list[i]
			size += ckptHotItemMinWireLen + len(it.ItemID) + len(it.Payload) + len(it.ConstraintKeys)
		}
	}
	for i := range s.InProgItems {
		it := &s.InProgItems[i]
		size += ckptInProgMinWireLen + len(it.ItemID) + len(it.Payload) + len(it.ConstraintKeys) + len(it.ClientID)
	}
	for i := range s.TrackedRuns {
		size += 101 + 32*len(s.TrackedRuns[i].Items)
	}
	size += 32*(len(s.GroupTombs)+len(s.ItemTombs)+len(s.PointerTombs)) + 48*len(s.BulkRules) + 24*len(s.ColdSuperseded)
	size += 16*len(s.ColdIdxAbortedEpochs) + 26*len(s.PausedScopes) + (12+queue.PointerKeyWireLen)*len(s.ScopePriorities)
	return size
}

func encodeCheckpointPayload(s *ckptSnapshot) []byte {
	var ptrBuf [queue.PointerKeyWireLen]byte

	var shallowPtrIndices []int
	for i := range s.Pointers {
		if s.Pointers[i].StorageTier == ColdStorageTierPebble || s.Pointers[i].ShallowFIFOBytes > 0 {
			shallowPtrIndices = append(shallowPtrIndices, i)
		}
	}
	dst := make([]byte, 0, checkpointPayloadCapacity(s, len(shallowPtrIndices)))
	dst = binary.LittleEndian.AppendUint32(dst, ckptMagic)
	dst = binary.LittleEndian.AppendUint16(dst, ckptVersion)
	dst = binary.LittleEndian.AppendUint64(dst, s.NextLeaseToken)
	dst = binary.LittleEndian.AppendUint64(dst, s.TombEpochSeq)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.LastAppliedNowMS))

	// Group tombstones
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.GroupTombs)))
	for _, gt := range s.GroupTombs {
		dst = append(dst, gt.GroupID[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, gt.CancelLSN)
		dst = binary.LittleEndian.AppendUint64(dst, gt.Epoch)
	}

	// Item tombstones
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.ItemTombs)))
	for _, it := range s.ItemTombs {
		dst = append(dst, it.Key[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, it.CancelLSN)
		dst = binary.LittleEndian.AppendUint64(dst, it.Epoch)
	}

	// Pointer tombstones
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.PointerTombs)))
	for _, pt := range s.PointerTombs {
		dst = append(dst, pt.Key[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, pt.CancelLSN)
		dst = binary.LittleEndian.AppendUint64(dst, pt.Epoch)
	}

	// Bulk cancel rules
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.BulkRules)))
	for _, r := range s.BulkRules {
		dst = append(dst, r.GroupScope[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(r.StartMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(r.EndMS))
		dst = binary.LittleEndian.AppendUint64(dst, r.CancelLSN)
		dst = binary.LittleEndian.AppendUint64(dst, r.Epoch)
	}

	// ColdSuperseded (ItemKey -> maxDeadLSN)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.ColdSuperseded)))
	for _, cs := range s.ColdSuperseded {
		dst = append(dst, cs.Key[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, cs.LSN)
	}

	// Pointers metadata
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.Pointers)))
	for _, p := range s.Pointers {
		p.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.ColdCount))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.ColdFloorMS))
		var bits uint8
		if p.Parked {
			bits |= 1 << 0
		}
		if p.Sequential {
			bits |= 1 << 1
		}
		bits |= (uint8(p.StorageTier) & 0x3) << 2
		dst = append(dst, bits)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.WakeAtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.LastUnparkedAtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.ColdTailMaxAtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.ColdWheelCount))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.ColdWheelMinAtMS))
	}

	encodeHotList := func(items []ckptHotItem) {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(items)))
		for _, it := range items {
			it.Pointer.EncodeCanonical(&ptrBuf)
			dst = append(dst, ptrBuf[:]...)
			dst = binary.LittleEndian.AppendUint64(dst, uint64(it.AtMS))
			dst = append(dst, it.ItemIDHash[:]...)
			dst = append(dst, it.GroupID[:]...)
			dst = binary.LittleEndian.AppendUint64(dst, it.EnqueueLSN)
			dst = binary.LittleEndian.AppendUint64(dst, it.LastMutLSN)
			dst = binary.LittleEndian.AppendUint16(dst, it.Flags)
			dst = binary.LittleEndian.AppendUint32(dst, it.Attempt)
			dst = binary.LittleEndian.AppendUint32(dst, it.ScavengeCount)
			dst = binary.LittleEndian.AppendUint32(dst, it.ProvisionalExpiries)
			if it.FarFuture {
				dst = append(dst, 1)
			} else {
				dst = append(dst, 0)
			}
			dst = binary.LittleEndian.AppendUint16(dst, uint16(len(it.ItemID)))
			dst = append(dst, it.ItemID...)
			dst = binary.LittleEndian.AppendUint32(dst, uint32(len(it.ConstraintKeys)))
			dst = append(dst, it.ConstraintKeys...)
			dst = binary.LittleEndian.AppendUint32(dst, uint32(len(it.Payload)))
			dst = append(dst, it.Payload...)
		}
	}

	encodeHotList(s.HeadItems)
	encodeHotList(s.L0Items)

	// InProg items
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.InProgItems)))
	for _, it := range s.InProgItems {
		it.Pointer.EncodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(it.AtMS))
		dst = append(dst, it.ItemIDHash[:]...)
		dst = append(dst, it.GroupID[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, it.EnqueueLSN)
		dst = binary.LittleEndian.AppendUint64(dst, it.LastMutLSN)
		dst = binary.LittleEndian.AppendUint16(dst, it.Flags)
		dst = binary.LittleEndian.AppendUint32(dst, it.Attempt)
		dst = binary.LittleEndian.AppendUint32(dst, it.ScavengeCount)
		dst = binary.LittleEndian.AppendUint32(dst, it.ProvisionalExpiries)
		dst = binary.LittleEndian.AppendUint64(dst, it.LeaseToken)
		dst = binary.LittleEndian.AppendUint32(dst, it.LeaseVersion)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(it.ClaimedAtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(it.LeaseExpiresAtMS))
		dst = append(dst, it.OwnerID[:]...)
		cidLen := min(len(it.ClientID), queue.MaxClientIDBytes)
		dst = append(dst, uint8(cidLen))
		dst = append(dst, it.ClientID[:cidLen]...)
		if it.Provisional {
			dst = append(dst, 1)
		} else {
			dst = append(dst, 0)
		}
		dst = binary.LittleEndian.AppendUint16(dst, uint16(len(it.ItemID)))
		dst = append(dst, it.ItemID...)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(it.ConstraintKeys)))
		dst = append(dst, it.ConstraintKeys...)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(it.Payload)))
		dst = append(dst, it.Payload...)
	}

	// ColdIndex committed epoch + aborted epoch ranges + unscrubbed drop LSN
	dst = binary.LittleEndian.AppendUint64(dst, s.ColdIdxCommittedEpoch)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.ColdIdxAbortedEpochs)))
	for _, er := range s.ColdIdxAbortedEpochs {
		dst = binary.LittleEndian.AppendUint64(dst, er.From)
		dst = binary.LittleEndian.AppendUint64(dst, er.To)
	}
	dst = binary.LittleEndian.AppendUint64(dst, s.UnscrubbedDropLSN)

	// SeenRing maxSeenSec + entries
	dst = binary.LittleEndian.AppendUint32(dst, s.SeenMaxSec)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.SeenEntries)))
	for _, se := range s.SeenEntries {
		dst = append(dst, se.ItemIDHash[:]...)
		dst = binary.LittleEndian.AppendUint32(dst, se.ExpSec)
	}

	// Scope priorities
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.ScopePriorities)))
	for _, sp := range s.ScopePriorities {
		dst = append(dst, sp.Level)
		dst = binary.LittleEndian.AppendUint16(dst, sp.Priority)
		dst = binary.LittleEndian.AppendUint64(dst, sp.Version)
		if sp.Explicit {
			dst = append(dst, 1)
		} else {
			dst = append(dst, 0)
		}
		if sp.Level == queue.ScopeLevelPointer {
			sp.Pointer.EncodeCanonical(&ptrBuf)
			dst = append(dst, ptrBuf[:]...)
		} else {
			dst = append(dst, sp.ScopeID[:]...)
		}
	}

	// Paused scopes (26 bytes/entry: level(1) + scopeID(16) + paused(1) + version(8))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.PausedScopes)))
	for _, ps := range s.PausedScopes {
		dst = append(dst, ps.Level)
		dst = append(dst, ps.ScopeID[:]...)
		if ps.Paused {
			dst = append(dst, 1)
		} else {
			dst = append(dst, 0)
		}
		dst = binary.LittleEndian.AppendUint64(dst, ps.Version)
	}

	// Tracked runs (FinalizeOnEmpty, Finalizing, and atomic singleton locks):
	// min 85 bytes/header: groupID(16) + scope(64) + flags(1) + [sglKey(16)] + itemCount(4) + 32 bytes/item.
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.TrackedRuns)))
	for _, re := range s.TrackedRuns {
		dst = append(dst, re.GroupID[:]...)
		dst = append(dst, re.Scope.L1[:]...)
		dst = append(dst, re.Scope.L2[:]...)
		dst = append(dst, re.Scope.L3[:]...)
		dst = append(dst, re.Scope.L4[:]...)
		var flags uint8
		if re.FinalizeOnEmpty {
			flags |= 1 << 0
		}
		if re.Finalizing {
			flags |= 1 << 1
		}
		if re.HasSingleton {
			flags |= 1 << 2
		}
		if re.SawEnqueueWhileFinalizing {
			flags |= 1 << 3
		}
		dst = append(dst, flags)
		if re.HasSingleton {
			dst = append(dst, re.SingletonKey[:]...)
		}
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(re.Items)))
		for _, it := range re.Items {
			dst = append(dst, it.ItemIDHash[:]...)
			dst = append(dst, it.PointerHash[:]...)
		}
	}

	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedColdItemCount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedColdWheelCount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedColdPtrCount))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(shallowPtrIndices)))
	for _, idx := range shallowPtrIndices {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(idx))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(s.Pointers[idx].ShallowFIFOBytes))
	}
	dst = append(dst, s.ColdIdxCutID[:]...)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedReadyPtrCount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedShallowPtrCount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedShallowItemCount))
	dst = binary.LittleEndian.AppendUint64(dst, s.EvictedShallowTombSafeLSN)

	// Pending finalizes (96 bytes/entry: groupID(16) + scope(64) + enqueueLSN(8) + atMS(8))
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.PendingFinalizes)))
	for _, pe := range s.PendingFinalizes {
		dst = append(dst, pe.GroupID[:]...)
		dst = append(dst, pe.Scope.L1[:]...)
		dst = append(dst, pe.Scope.L2[:]...)
		dst = append(dst, pe.Scope.L3[:]...)
		dst = append(dst, pe.Scope.L4[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, pe.EnqueueLSN)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(pe.AtMS))
	}

	// Evicted runTracker and spilled pendingFinalizes counters + digest (64 bytes).
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedRunCount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedRunItemCount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedRunFOECount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedRunUnfinalizedCount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedSingletonLockCount))
	dst = binary.LittleEndian.AppendUint64(dst, uint64(s.EvictedPendingFinCount))
	dst = append(dst, s.EvictedRunDigest[:]...)

	return dst
}

func decodeCheckpointPayload(p []byte) (*ckptSnapshot, error) {
	if len(p) < 4+2+8+8+8 {
		return nil, errBadCheckpoint
	}
	if binary.LittleEndian.Uint32(p[0:4]) != ckptMagic {
		return nil, errBadCheckpoint
	}
	ver := binary.LittleEndian.Uint16(p[4:6])
	if ver != ckptVersion {
		return nil, errBadCheckpoint
	}
	off := 6
	readU16 := func() (uint16, bool) {
		if len(p)-off < 2 {
			return 0, false
		}
		v := binary.LittleEndian.Uint16(p[off:])
		off += 2
		return v, true
	}
	readU32 := func() (uint32, bool) {
		if len(p)-off < 4 {
			return 0, false
		}
		v := binary.LittleEndian.Uint32(p[off:])
		off += 4
		return v, true
	}
	readU64 := func() (uint64, bool) {
		if len(p)-off < 8 {
			return 0, false
		}
		v := binary.LittleEndian.Uint64(p[off:])
		off += 8
		return v, true
	}
	readBytes := func(n int) ([]byte, bool) {
		if n < 0 || len(p)-off < n {
			return nil, false
		}
		b := p[off : off+n : off+n]
		off += n
		return b, true
	}

	s := &ckptSnapshot{}
	var ok bool
	if s.NextLeaseToken, ok = readU64(); !ok {
		return nil, errBadCheckpoint
	}
	if s.TombEpochSeq, ok = readU64(); !ok {
		return nil, errBadCheckpoint
	}
	lastNowU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	s.LastAppliedNowMS = int64(lastNowU)

	// Group tombstones (32 bytes/entry: groupID(16) + cancelLSN(8) + epoch(8))
	n, ok := readU32()
	if !ok || uint64(n)*32 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.GroupTombs = make([]GroupTombstone, n)
		for i := range s.GroupTombs {
			gid, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.GroupTombs[i].GroupID[:], gid)
			if s.GroupTombs[i].CancelLSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			if s.GroupTombs[i].Epoch, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
		}
	}

	// Item tombstones (32 bytes/entry: key(16) + cancelLSN(8) + epoch(8))
	if n, ok = readU32(); !ok || uint64(n)*32 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.ItemTombs = make([]ItemTombstone, n)
		for i := range s.ItemTombs {
			kb, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.ItemTombs[i].Key[:], kb)
			if s.ItemTombs[i].CancelLSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			if s.ItemTombs[i].Epoch, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
		}
	}

	// Pointer tombstones (32 bytes/entry: key(16) + cancelLSN(8) + epoch(8))
	if n, ok = readU32(); !ok || uint64(n)*32 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.PointerTombs = make([]PointerTombstone, n)
		for i := range s.PointerTombs {
			kb, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.PointerTombs[i].Key[:], kb)
			if s.PointerTombs[i].CancelLSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			if s.PointerTombs[i].Epoch, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
		}
	}

	// Bulk rules (48 bytes/entry: scope(16) + start(8) + end(8) + cancelLSN(8) + epoch(8))
	if n, ok = readU32(); !ok || uint64(n)*48 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.BulkRules = make([]BulkCancelRule, n)
		for i := range s.BulkRules {
			sc, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.BulkRules[i].GroupScope[:], sc)
			startU, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			endU, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			s.BulkRules[i].StartMS = int64(startU)
			s.BulkRules[i].EndMS = int64(endU)
			if s.BulkRules[i].CancelLSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			if s.BulkRules[i].Epoch, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
		}
	}

	// ColdSuperseded (24 bytes/entry: key(16) + lsn(8))
	if n, ok = readU32(); !ok || uint64(n)*24 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.ColdSuperseded = make([]Key16LSN, n)
		for i := range s.ColdSuperseded {
			kb, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.ColdSuperseded[i].Key[:], kb)
			if s.ColdSuperseded[i].LSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
		}
	}

	// Pointers metadata
	if n, ok = readU32(); !ok || uint64(n)*ckptPtrMetaWireLen > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.Pointers = make([]ckptPointerMeta, n)
		for i := range s.Pointers {
			pb, ok := readBytes(queue.PointerKeyWireLen)
			if !ok {
				return nil, errBadCheckpoint
			}
			s.Pointers[i].Pointer = queue.DecodePointerKey(pb)
			cc, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			cf, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			bitsB, ok := readBytes(1)
			if !ok {
				return nil, errBadCheckpoint
			}
			wk, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			lu, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			ctm, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			cwc, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			cwm, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			s.Pointers[i].ColdCount = int64(cc)
			s.Pointers[i].ColdFloorMS = int64(cf)
			s.Pointers[i].Parked = bitsB[0]&(1<<0) != 0
			s.Pointers[i].Sequential = bitsB[0]&(1<<1) != 0
			tier := ColdStorageTier((bitsB[0] >> 2) & 0x3)
			if tier > ColdStorageTierODirect {
				return nil, errBadCheckpoint
			}
			s.Pointers[i].StorageTier = tier
			s.Pointers[i].WakeAtMS = int64(wk)
			s.Pointers[i].LastUnparkedAtMS = int64(lu)
			s.Pointers[i].ColdTailMaxAtMS = int64(ctm)
			s.Pointers[i].ColdWheelCount = int64(cwc)
			s.Pointers[i].ColdWheelMinAtMS = int64(cwm)
		}
	}

	decodeHotList := func() ([]ckptHotItem, bool) {
		cnt, ok := readU32()
		if !ok || uint64(cnt)*ckptHotItemMinWireLen > uint64(len(p)-off) {
			return nil, false
		}
		if cnt == 0 {
			return nil, true
		}
		list := make([]ckptHotItem, cnt)
		for i := range list {
			pb, ok := readBytes(queue.PointerKeyWireLen)
			if !ok {
				return nil, false
			}
			list[i].Pointer = queue.DecodePointerKey(pb)
			atU, ok := readU64()
			if !ok {
				return nil, false
			}
			list[i].AtMS = int64(atU)
			ik, ok := readBytes(16)
			if !ok {
				return nil, false
			}
			copy(list[i].ItemIDHash[:], ik)
			gid, ok := readBytes(16)
			if !ok {
				return nil, false
			}
			copy(list[i].GroupID[:], gid)
			if list[i].EnqueueLSN, ok = readU64(); !ok {
				return nil, false
			}
			if list[i].LastMutLSN, ok = readU64(); !ok {
				return nil, false
			}
			if list[i].Flags, ok = readU16(); !ok {
				return nil, false
			}
			if list[i].Attempt, ok = readU32(); !ok {
				return nil, false
			}
			if list[i].ScavengeCount, ok = readU32(); !ok {
				return nil, false
			}
			if list[i].ProvisionalExpiries, ok = readU32(); !ok {
				return nil, false
			}
			ff, ok := readBytes(1)
			if !ok {
				return nil, false
			}
			list[i].FarFuture = ff[0] != 0
			idLen, ok := readU16()
			if !ok {
				return nil, false
			}
			if list[i].ItemID, ok = readBytes(int(idLen)); !ok {
				return nil, false
			}
			ckLen, ok := readU32()
			if !ok {
				return nil, false
			}
			if list[i].ConstraintKeys, ok = readBytes(int(ckLen)); !ok {
				return nil, false
			}
			plLen, ok := readU32()
			if !ok {
				return nil, false
			}
			if list[i].Payload, ok = readBytes(int(plLen)); !ok {
				return nil, false
			}
		}
		return list, true
	}

	if s.HeadItems, ok = decodeHotList(); !ok {
		return nil, errBadCheckpoint
	}
	if s.L0Items, ok = decodeHotList(); !ok {
		return nil, errBadCheckpoint
	}

	// InProg items
	if n, ok = readU32(); !ok || uint64(n)*ckptInProgMinWireLen > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.InProgItems = make([]ckptInProgItem, n)
		for i := range s.InProgItems {
			pb, ok := readBytes(queue.PointerKeyWireLen)
			if !ok {
				return nil, errBadCheckpoint
			}
			s.InProgItems[i].Pointer = queue.DecodePointerKey(pb)
			atU, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			s.InProgItems[i].AtMS = int64(atU)
			ik, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.InProgItems[i].ItemIDHash[:], ik)
			gid, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.InProgItems[i].GroupID[:], gid)
			if s.InProgItems[i].EnqueueLSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].LastMutLSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].Flags, ok = readU16(); !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].Attempt, ok = readU32(); !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].ScavengeCount, ok = readU32(); !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].ProvisionalExpiries, ok = readU32(); !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].LeaseToken, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].LeaseVersion, ok = readU32(); !ok {
				return nil, errBadCheckpoint
			}
			clmAtU, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			s.InProgItems[i].ClaimedAtMS = int64(clmAtU)
			expU, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			s.InProgItems[i].LeaseExpiresAtMS = int64(expU)
			own, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.InProgItems[i].OwnerID[:], own)
			cidLenB, ok := readBytes(1)
			if !ok {
				return nil, errBadCheckpoint
			}
			if cidLenB[0] > 0 {
				if s.InProgItems[i].ClientID, ok = readBytes(int(cidLenB[0])); !ok {
					return nil, errBadCheckpoint
				}
			}
			prov, ok := readBytes(1)
			if !ok {
				return nil, errBadCheckpoint
			}
			s.InProgItems[i].Provisional = prov[0] != 0
			idLen, ok := readU16()
			if !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].ItemID, ok = readBytes(int(idLen)); !ok {
				return nil, errBadCheckpoint
			}
			ckLen, ok := readU32()
			if !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].ConstraintKeys, ok = readBytes(int(ckLen)); !ok {
				return nil, errBadCheckpoint
			}
			plLen, ok := readU32()
			if !ok {
				return nil, errBadCheckpoint
			}
			if s.InProgItems[i].Payload, ok = readBytes(int(plLen)); !ok {
				return nil, errBadCheckpoint
			}
		}
	}

	// ColdIndex committed epoch + aborted epoch ranges (16 bytes/entry: from(8) + to(8))
	if s.ColdIdxCommittedEpoch, ok = readU64(); !ok {
		return nil, errBadCheckpoint
	}
	if n, ok = readU32(); !ok || uint64(n)*16 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.ColdIdxAbortedEpochs = make([]EpochRange, n)
		for i := range s.ColdIdxAbortedEpochs {
			if s.ColdIdxAbortedEpochs[i].From, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			if s.ColdIdxAbortedEpochs[i].To, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
		}
	}
	if s.UnscrubbedDropLSN, ok = readU64(); !ok {
		return nil, errBadCheckpoint
	}

	// SeenRing maxSeenSec (4 bytes) + entries (20 bytes/entry: itemIDHash(16) + expSec(4))
	if s.SeenMaxSec, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	if uint64(n)*20 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.SeenEntries = make([]seenRingEntry, n)
		for i := range s.SeenEntries {
			ik, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.SeenEntries[i].ItemIDHash[:], ik)
			if s.SeenEntries[i].ExpSec, ok = readU32(); !ok {
				return nil, errBadCheckpoint
			}
		}
	}

	// Scope priorities (min 28 bytes/entry: level(1) + prio(2) + ver(8) + exp(1) + scopeID(16))
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	if uint64(n)*28 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.ScopePriorities = make([]ckptScopePriority, n)
		for i := range s.ScopePriorities {
			lvlB, ok := readBytes(1)
			if !ok || !isValidPriorityLevel(lvlB[0]) {
				return nil, errBadCheckpoint
			}
			s.ScopePriorities[i].Level = lvlB[0]
			if s.ScopePriorities[i].Priority, ok = readU16(); !ok {
				return nil, errBadCheckpoint
			}
			if s.ScopePriorities[i].Version, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			expB, ok := readBytes(1)
			if !ok || expB[0] > 1 {
				return nil, errBadCheckpoint
			}
			s.ScopePriorities[i].Explicit = expB[0] != 0
			if s.ScopePriorities[i].Level == queue.ScopeLevelPointer {
				pb, ok := readBytes(queue.PointerKeyWireLen)
				if !ok {
					return nil, errBadCheckpoint
				}
				s.ScopePriorities[i].Pointer = queue.DecodePointerKey(pb)
			} else {
				sb, ok := readBytes(16)
				if !ok {
					return nil, errBadCheckpoint
				}
				copy(s.ScopePriorities[i].ScopeID[:], sb)
			}
		}
	}

	// Paused scopes (26 bytes/entry: level(1) + scopeID(16) + paused(1) + version(8))
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	if uint64(n)*26 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.PausedScopes = make([]ckptPausedScope, n)
		for i := range s.PausedScopes {
			lvlB, ok := readBytes(1)
			if !ok || !isValidScopeLevel(lvlB[0]) {
				return nil, errBadCheckpoint
			}
			s.PausedScopes[i].Level = lvlB[0]
			sb, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.PausedScopes[i].ScopeID[:], sb)
			pb, ok := readBytes(1)
			if !ok || pb[0] > 1 {
				return nil, errBadCheckpoint
			}
			s.PausedScopes[i].Paused = pb[0] == 1
			ver, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			s.PausedScopes[i].Version = ver
		}
	}

	// Tracked runs (min 85 bytes/entry: groupID(16) + scope(64) + flags(1) + itemCount(4), +16 if singleton, +32/item)
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	if uint64(n)*85 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if n > 0 {
		s.TrackedRuns = make([]RunTrackerSnapshotEntry, n)
		for i := range s.TrackedRuns {
			gid, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.TrackedRuns[i].GroupID[:], gid)
			l1, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.TrackedRuns[i].Scope.L1[:], l1)
			l2, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.TrackedRuns[i].Scope.L2[:], l2)
			l3, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.TrackedRuns[i].Scope.L3[:], l3)
			l4, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.TrackedRuns[i].Scope.L4[:], l4)
			fb, ok := readBytes(1)
			if !ok || fb[0]&^0x0f != 0 {
				return nil, errBadCheckpoint
			}
			s.TrackedRuns[i].FinalizeOnEmpty = fb[0]&(1<<0) != 0
			s.TrackedRuns[i].Finalizing = fb[0]&(1<<1) != 0
			s.TrackedRuns[i].HasSingleton = fb[0]&(1<<2) != 0
			s.TrackedRuns[i].SawEnqueueWhileFinalizing = fb[0]&(1<<3) != 0
			if s.TrackedRuns[i].HasSingleton {
				sk, ok := readBytes(16)
				if !ok {
					return nil, errBadCheckpoint
				}
				copy(s.TrackedRuns[i].SingletonKey[:], sk)
			}
			itemCnt, ok := readU32()
			if !ok || uint64(itemCnt)*32 > uint64(len(p)-off) {
				return nil, errBadCheckpoint
			}
			if itemCnt > 0 {
				items := make([]RunTrackerSnapshotItem, itemCnt)
				for j := range items {
					ih, ok := readBytes(16)
					if !ok {
						return nil, errBadCheckpoint
					}
					copy(items[j].ItemIDHash[:], ih)
					ph, ok := readBytes(16)
					if !ok {
						return nil, errBadCheckpoint
					}
					copy(items[j].PointerHash[:], ph)
				}
				s.TrackedRuns[i].Items = items
			}
		}
	}

	evItemsU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evWheelU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evPtrsU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	s.EvictedColdItemCount = int64(evItemsU)
	s.EvictedColdWheelCount = int64(evWheelU)
	s.EvictedColdPtrCount = int64(evPtrsU)
	if s.EvictedColdItemCount < 0 || s.EvictedColdWheelCount < 0 || s.EvictedColdPtrCount < 0 ||
		s.EvictedColdWheelCount > s.EvictedColdItemCount ||
		(s.EvictedColdPtrCount == 0 && s.EvictedColdItemCount > 0) {
		return nil, errBadCheckpoint
	}

	sc, ok := readU32()
	if !ok || uint64(sc)*12 > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	for range sc {
		idxU, ok := readU32()
		if !ok || uint64(idxU) >= uint64(len(s.Pointers)) {
			return nil, errBadCheckpoint
		}
		sbU, ok := readU64()
		if !ok {
			return nil, errBadCheckpoint
		}
		sb := int64(sbU)
		if sb < 0 {
			return nil, errBadCheckpoint
		}
		s.Pointers[idxU].ShallowFIFOBytes = sb
	}

	cid, ok := readBytes(16)
	if !ok {
		return nil, errBadCheckpoint
	}
	copy(s.ColdIdxCutID[:], cid)

	evReadyU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evShallowPtrsU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evShallowItemsU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evShallowSafeLSN, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	s.EvictedReadyPtrCount = int64(evReadyU)
	s.EvictedShallowPtrCount = int64(evShallowPtrsU)
	s.EvictedShallowItemCount = int64(evShallowItemsU)
	s.EvictedShallowTombSafeLSN = evShallowSafeLSN
	evictedFIFOItems := s.EvictedColdItemCount - s.EvictedColdWheelCount
	if s.EvictedReadyPtrCount < 0 || s.EvictedShallowPtrCount < 0 || s.EvictedShallowItemCount < 0 ||
		s.EvictedReadyPtrCount > s.EvictedColdPtrCount ||
		s.EvictedReadyPtrCount > evictedFIFOItems ||
		s.EvictedShallowPtrCount > s.EvictedColdPtrCount ||
		s.EvictedShallowPtrCount > s.EvictedShallowItemCount ||
		s.EvictedShallowItemCount > evictedFIFOItems ||
		(s.EvictedShallowPtrCount == 0 && s.EvictedShallowItemCount > 0) ||
		((s.EvictedColdPtrCount > 0 || s.EvictedReadyPtrCount > 0 || s.EvictedShallowPtrCount > 0) && s.ColdIdxCutID == ([16]byte{})) {
		return nil, errBadCheckpoint
	}

	// Pending finalizes (96 bytes/entry)
	pfCnt, ok := readU32()
	if !ok || uint64(pfCnt)*ckptPendingFinalizeWireLen > uint64(len(p)-off) {
		return nil, errBadCheckpoint
	}
	if pfCnt > 0 {
		s.PendingFinalizes = make([]PendingFinalizeEntry, pfCnt)
		for i := range s.PendingFinalizes {
			gid, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.PendingFinalizes[i].GroupID[:], gid)
			l1, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.PendingFinalizes[i].Scope.L1[:], l1)
			l2, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.PendingFinalizes[i].Scope.L2[:], l2)
			l3, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.PendingFinalizes[i].Scope.L3[:], l3)
			l4, ok := readBytes(16)
			if !ok {
				return nil, errBadCheckpoint
			}
			copy(s.PendingFinalizes[i].Scope.L4[:], l4)
			if s.PendingFinalizes[i].EnqueueLSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
			atU, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			s.PendingFinalizes[i].AtMS = int64(atU)
		}
	}

	evRunU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evRunItemU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evRunFOEU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evRunUnfinU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evRunLocksU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evPendFinU, ok := readU64()
	if !ok {
		return nil, errBadCheckpoint
	}
	evDigBytes, ok := readBytes(16)
	if !ok {
		return nil, errBadCheckpoint
	}
	s.EvictedRunCount = int64(evRunU)
	s.EvictedRunItemCount = int64(evRunItemU)
	s.EvictedRunFOECount = int64(evRunFOEU)
	s.EvictedRunUnfinalizedCount = int64(evRunUnfinU)
	s.EvictedSingletonLockCount = int64(evRunLocksU)
	s.EvictedPendingFinCount = int64(evPendFinU)
	copy(s.EvictedRunDigest[:], evDigBytes)
	if s.EvictedRunCount < 0 || s.EvictedRunItemCount < 0 || s.EvictedRunFOECount < 0 ||
		s.EvictedRunUnfinalizedCount < 0 || s.EvictedSingletonLockCount < 0 || s.EvictedPendingFinCount < 0 ||
		s.EvictedRunFOECount > s.EvictedRunCount ||
		s.EvictedRunUnfinalizedCount > s.EvictedRunFOECount ||
		s.EvictedSingletonLockCount > s.EvictedRunCount ||
		(s.EvictedRunCount == 0 && (s.EvictedRunItemCount > 0 || s.EvictedRunDigest != ([16]byte{}))) ||
		((s.EvictedRunCount > 0 || s.EvictedPendingFinCount > 0) && s.ColdIdxCutID == ([16]byte{})) {
		return nil, errBadCheckpoint
	}

	if off != len(p) {
		return nil, errBadCheckpoint
	}
	return s, nil
}
