package queue

import (
	"encoding/binary"
	"errors"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
)

const (
	ckptMagic   uint32 = 0x51434B50 // "QCKP"
	ckptVersion uint16 = 3
)

var errBadCheckpoint = errors.New("statestore/queue: corrupt checkpoint payload")

type ckptPointerMeta struct {
	Pointer          PointerKey
	ColdCount        int64
	ColdFloorMS      int64
	ColdTailMaxAtMS  int64
	Parked           bool
	WakeAtMS         int64
	LastUnparkedAtMS int64
	Sequential       bool
}

type ckptHotItem struct {
	Pointer             PointerKey
	AtMS                int64
	ItemIDHash          uint64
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
	Pointer             PointerKey
	AtMS                int64
	ItemIDHash          uint64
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

type ckptColdRef struct {
	GroupID [16]byte
	Ref     JobRef
}

type ckptSnapshot struct {
	NextLeaseToken   uint64
	TombEpochSeq     uint64
	GroupTombs       []GroupTombstone
	ItemTombs        []U64Tombstone
	PointerTombs     []U64Tombstone
	BulkRules        []BulkCancelRule
	Pointers         []ckptPointerMeta
	HeadItems        []ckptHotItem
	L0Items          []ckptHotItem
	InProgItems      []ckptInProgItem
	ColdRefs         []ckptColdRef
}

func encodeCheckpointPayload(s *ckptSnapshot) []byte {
	var dst []byte
	var ptrBuf [pointerKeyWireLen]byte

	dst = binary.LittleEndian.AppendUint32(dst, ckptMagic)
	dst = binary.LittleEndian.AppendUint16(dst, ckptVersion)
	dst = binary.LittleEndian.AppendUint64(dst, s.NextLeaseToken)
	dst = binary.LittleEndian.AppendUint64(dst, s.TombEpochSeq)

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
		dst = binary.LittleEndian.AppendUint64(dst, it.Key)
		dst = binary.LittleEndian.AppendUint64(dst, it.CancelLSN)
		dst = binary.LittleEndian.AppendUint64(dst, it.Epoch)
	}

	// Pointer tombstones
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.PointerTombs)))
	for _, pt := range s.PointerTombs {
		dst = binary.LittleEndian.AppendUint64(dst, pt.Key)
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

	// Pointers metadata
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.Pointers)))
	for _, p := range s.Pointers {
		p.Pointer.encodeCanonical(&ptrBuf)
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
		dst = append(dst, bits)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.WakeAtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.LastUnparkedAtMS))
		dst = binary.LittleEndian.AppendUint64(dst, uint64(p.ColdTailMaxAtMS))
	}

	encodeHotList := func(items []ckptHotItem) {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(items)))
		for _, it := range items {
			it.Pointer.encodeCanonical(&ptrBuf)
			dst = append(dst, ptrBuf[:]...)
			dst = binary.LittleEndian.AppendUint64(dst, uint64(it.AtMS))
			dst = binary.LittleEndian.AppendUint64(dst, it.ItemIDHash)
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
		it.Pointer.encodeCanonical(&ptrBuf)
		dst = append(dst, ptrBuf[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(it.AtMS))
		dst = binary.LittleEndian.AppendUint64(dst, it.ItemIDHash)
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
		cidLen := min(len(it.ClientID), MaxClientIDBytes)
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

	// Tracked cold JobRefs
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(s.ColdRefs)))
	var refBuf [trackerJobRefBytes]byte
	for _, cr := range s.ColdRefs {
		dst = append(dst, cr.GroupID[:]...)
		encodeJobRef(refBuf[:], cr.Ref)
		dst = append(dst, refBuf[:]...)
	}

	return dst
}

func decodeCheckpointPayload(p []byte) (*ckptSnapshot, error) {
	if len(p) < 4+2+8+8 {
		return nil, errBadCheckpoint
	}
	if binary.LittleEndian.Uint32(p[0:4]) != ckptMagic {
		return nil, errBadCheckpoint
	}
	ver := binary.LittleEndian.Uint16(p[4:6])
	if ver != 1 && ver != 2 && ver != ckptVersion {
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

	// Group tombstones
	n, ok := readU32()
	if !ok {
		return nil, errBadCheckpoint
	}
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

	// Item tombstones
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	s.ItemTombs = make([]U64Tombstone, n)
	for i := range s.ItemTombs {
		if s.ItemTombs[i].Key, ok = readU64(); !ok {
			return nil, errBadCheckpoint
		}
		if s.ItemTombs[i].CancelLSN, ok = readU64(); !ok {
			return nil, errBadCheckpoint
		}
		if s.ItemTombs[i].Epoch, ok = readU64(); !ok {
			return nil, errBadCheckpoint
		}
	}

	// Pointer tombstones
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	s.PointerTombs = make([]U64Tombstone, n)
	for i := range s.PointerTombs {
		if s.PointerTombs[i].Key, ok = readU64(); !ok {
			return nil, errBadCheckpoint
		}
		if s.PointerTombs[i].CancelLSN, ok = readU64(); !ok {
			return nil, errBadCheckpoint
		}
		if s.PointerTombs[i].Epoch, ok = readU64(); !ok {
			return nil, errBadCheckpoint
		}
	}

	// Bulk rules
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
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

	// Pointers metadata
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	s.Pointers = make([]ckptPointerMeta, n)
	for i := range s.Pointers {
		pb, ok := readBytes(pointerKeyWireLen)
		if !ok {
			return nil, errBadCheckpoint
		}
		s.Pointers[i].Pointer = decodePointerKey(pb)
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
		s.Pointers[i].ColdCount = int64(cc)
		s.Pointers[i].ColdFloorMS = int64(cf)
		s.Pointers[i].Parked = bitsB[0]&(1<<0) != 0
		s.Pointers[i].Sequential = bitsB[0]&(1<<1) != 0
		s.Pointers[i].WakeAtMS = int64(wk)
		s.Pointers[i].LastUnparkedAtMS = int64(lu)
		if ver >= 2 {
			ctm, ok := readU64()
			if !ok {
				return nil, errBadCheckpoint
			}
			s.Pointers[i].ColdTailMaxAtMS = int64(ctm)
		} else {
			s.Pointers[i].ColdTailMaxAtMS = emptyColdTailMaxMS
		}
	}

	decodeHotList := func() ([]ckptHotItem, bool) {
		cnt, ok := readU32()
		if !ok {
			return nil, false
		}
		list := make([]ckptHotItem, cnt)
		for i := range list {
			pb, ok := readBytes(pointerKeyWireLen)
			if !ok {
				return nil, false
			}
			list[i].Pointer = decodePointerKey(pb)
			atU, ok := readU64()
			if !ok {
				return nil, false
			}
			list[i].AtMS = int64(atU)
			if list[i].ItemIDHash, ok = readU64(); !ok {
				return nil, false
			}
			gid, ok := readBytes(16)
			if !ok {
				return nil, false
			}
			copy(list[i].GroupID[:], gid)
			if list[i].EnqueueLSN, ok = readU64(); !ok {
				return nil, false
			}
			if ver >= 3 {
				if list[i].LastMutLSN, ok = readU64(); !ok {
					return nil, false
				}
			} else {
				list[i].LastMutLSN = list[i].EnqueueLSN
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
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	s.InProgItems = make([]ckptInProgItem, n)
	for i := range s.InProgItems {
		pb, ok := readBytes(pointerKeyWireLen)
		if !ok {
			return nil, errBadCheckpoint
		}
		s.InProgItems[i].Pointer = decodePointerKey(pb)
		atU, ok := readU64()
		if !ok {
			return nil, errBadCheckpoint
		}
		s.InProgItems[i].AtMS = int64(atU)
		if s.InProgItems[i].ItemIDHash, ok = readU64(); !ok {
			return nil, errBadCheckpoint
		}
		gid, ok := readBytes(16)
		if !ok {
			return nil, errBadCheckpoint
		}
		copy(s.InProgItems[i].GroupID[:], gid)
		if s.InProgItems[i].EnqueueLSN, ok = readU64(); !ok {
			return nil, errBadCheckpoint
		}
		if ver >= 3 {
			if s.InProgItems[i].LastMutLSN, ok = readU64(); !ok {
				return nil, errBadCheckpoint
			}
		} else {
			s.InProgItems[i].LastMutLSN = s.InProgItems[i].EnqueueLSN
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
		if ver >= 3 {
			if s.InProgItems[i].LeaseVersion, ok = readU32(); !ok {
				return nil, errBadCheckpoint
			}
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

	// Tracked cold JobRefs
	if n, ok = readU32(); !ok {
		return nil, errBadCheckpoint
	}
	s.ColdRefs = make([]ckptColdRef, n)
	refLen := trackerJobRefBytesV1
	if ver >= 3 {
		refLen = trackerJobRefBytes
	}
	for i := range s.ColdRefs {
		gid, ok := readBytes(16)
		if !ok {
			return nil, errBadCheckpoint
		}
		copy(s.ColdRefs[i].GroupID[:], gid)
		rb, ok := readBytes(refLen)
		if !ok {
			return nil, errBadCheckpoint
		}
		if ver >= 3 {
			s.ColdRefs[i].Ref = decodeJobRef(rb)
		} else {
			s.ColdRefs[i].Ref = decodeJobRefV1(rb)
		}
	}

	if off != len(p) {
		return nil, errBadCheckpoint
	}
	return s, nil
}

// collectColdRefsLocked snapshots all cold JobRefs from GroupJobTracker.
// Caller holds trackerMu.
func (g *groupJobTracker) collectColdRefsLocked() []ckptColdRef {
	var out []ckptColdRef
	for i := 0; i < g.tbl.slots; i++ {
		sl := g.tbl.slot(i)
		if sl[0] != trackerSlotOccupied {
			continue
		}
		var gid [16]byte
		copy(gid[:], sl[8:24])
		inlineN := int(sl[1])
		for k := 0; k < inlineN; k++ {
			off := trackerJob0Off + k*trackerJobRefBytes
			ref := decodeJobRef(sl[off : off+trackerJobRefBytes])
			if ref.StateFlags&jobFlagInCold != 0 {
				out = append(out, ckptColdRef{GroupID: gid, Ref: ref})
			}
		}
		ovfIdx := binary.LittleEndian.Uint32(sl[4:8])
		if ovfIdx > 0 {
			for _, ref := range g.overflows[ovfIdx-1] {
				if ref.StateFlags&jobFlagInCold != 0 {
					out = append(out, ckptColdRef{GroupID: gid, Ref: ref})
				}
			}
		}
	}
	return out
}

// Ensure coldqueue is referenced consistently.
var _ = coldqueue.EmptyWatermarkMS
