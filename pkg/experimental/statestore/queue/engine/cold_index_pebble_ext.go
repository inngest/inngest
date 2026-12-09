package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

func encodeOrderInt64(dst []byte, v int64) {
	binary.BigEndian.PutUint64(dst, uint64(v)^(uint64(1)<<63))
}

func decodeOrderInt64(src []byte) int64 {
	return int64(binary.BigEndian.Uint64(src) ^ (uint64(1) << 63))
}

func encodeColdIdxHashKey(dst *[coldIdxHashKeyLen]byte, ptrHash coldqueue.PointerHash, spillEpoch uint64) {
	dst[0] = coldIdxPrefixHash
	copy(dst[1:17], ptrHash[:])
	binary.BigEndian.PutUint64(dst[17:25], ^spillEpoch)
}

func encodeColdIdxPtrKey(dst *[coldIdxPtrKeyLen]byte, scopeL4 [16]byte, ptrHash coldqueue.PointerHash, spillEpoch uint64) {
	dst[0] = coldIdxPrefixPtr
	copy(dst[1:17], scopeL4[:])
	copy(dst[17:33], ptrHash[:])
	binary.BigEndian.PutUint64(dst[33:41], ^spillEpoch)
}

func encodeColdIdxQueueKey(dst *[coldIdxQueueKeyLen]byte, ptrHash coldqueue.PointerHash, lane coldqueue.LaneID, atMS int64, itemKey queue.ItemKey, spillEpoch uint64) {
	dst[0] = coldIdxPrefixQueue
	copy(dst[1:17], ptrHash[:])
	dst[17] = byte(lane)
	encodeOrderInt64(dst[18:26], atMS)
	copy(dst[26:42], itemKey[:])
	binary.BigEndian.PutUint64(dst[42:50], ^spillEpoch)
}

func encodeColdIdxHashVal(dst *[coldIdxHashLiveValLen]byte, ptr queue.PointerKey, deleted bool) []byte {
	if deleted {
		dst[0] = coldIdxFlagDeleted
		return dst[:1]
	}
	dst[0] = 0
	var pbuf [queue.PointerKeyWireLen]byte
	ptr.EncodeCanonical(&pbuf)
	copy(dst[1:coldIdxHashLiveValLen], pbuf[:])
	return dst[:coldIdxHashLiveValLen]
}

func decodeColdIdxHashVal(v []byte) (queue.PointerKey, bool, error) {
	if len(v) == 1 && (v[0]&coldIdxFlagDeleted) != 0 {
		return queue.PointerKey{}, true, nil
	}
	if len(v) != coldIdxHashLiveValLen || (v[0]&coldIdxFlagDeleted) != 0 {
		return queue.PointerKey{}, false, fmt.Errorf("%w: hash value length %d", ErrColdIndexCorrupt, len(v))
	}
	return queue.DecodePointerKey(v[1:coldIdxHashLiveValLen]), false, nil
}

func encodeColdIdxPtrVal(dst *[coldIdxPtrLiveValLen]byte, m *ColdPointerMeta) []byte {
	if m.deleted {
		dst[0] = coldIdxPtrFlagDeleted
		return dst[:1]
	}
	var flags uint8
	if m.Parked {
		flags |= coldIdxPtrFlagParked
	}
	if m.Sequential {
		flags |= coldIdxPtrFlagSequential
	}
	flags |= (uint8(m.StorageTier) << coldIdxPtrFlagTierShift) & coldIdxPtrFlagTierMask
	dst[0] = flags
	dst[1] = coldIdxPtrValVersion
	binary.LittleEndian.PutUint64(dst[2:10], uint64(m.ColdCount))
	binary.LittleEndian.PutUint64(dst[10:18], uint64(m.ColdWheelCount))
	binary.LittleEndian.PutUint64(dst[18:26], uint64(m.ColdFloorMS))
	binary.LittleEndian.PutUint64(dst[26:34], uint64(m.ColdTailMaxAtMS))
	binary.LittleEndian.PutUint64(dst[34:42], uint64(m.ColdWheelMinAtMS))
	binary.LittleEndian.PutUint64(dst[42:50], uint64(m.WakeAtMS))
	binary.LittleEndian.PutUint64(dst[50:58], uint64(m.LastUnparkedAtMS))
	binary.LittleEndian.PutUint64(dst[58:66], uint64(m.ShallowFIFOBytes))
	binary.LittleEndian.PutUint64(dst[66:74], uint64(m.NormPoppedMaxAtMS))
	return dst[:coldIdxPtrLiveValLen]
}

func decodeColdIdxPtrVal(ptrHash coldqueue.PointerHash, spillEpoch uint64, v []byte) (ColdPointerMeta, error) {
	if len(v) == 1 && (v[0]&coldIdxPtrFlagDeleted) != 0 {
		return ColdPointerMeta{
			PointerHash: ptrHash,
			SpillEpoch:  spillEpoch,
			deleted:     true,
		}, nil
	}
	if len(v) != coldIdxPtrLiveValLen || (v[0]&coldIdxPtrFlagDeleted) != 0 {
		return ColdPointerMeta{}, fmt.Errorf("%w: pointer meta value length %d", ErrColdIndexCorrupt, len(v))
	}
	if v[1] != coldIdxPtrValVersion {
		return ColdPointerMeta{}, fmt.Errorf("%w: unsupported pointer meta value version %d", ErrColdIndexCorrupt, v[1])
	}
	flags := v[0]
	tier := ColdStorageTier((flags & coldIdxPtrFlagTierMask) >> coldIdxPtrFlagTierShift)
	if tier > ColdStorageTierODirect {
		return ColdPointerMeta{}, fmt.Errorf("%w: invalid cold storage tier %d", ErrColdIndexCorrupt, tier)
	}
	return ColdPointerMeta{
		PointerHash:       ptrHash,
		ColdCount:         int64(binary.LittleEndian.Uint64(v[2:10])),
		ColdWheelCount:    int64(binary.LittleEndian.Uint64(v[10:18])),
		ColdFloorMS:       int64(binary.LittleEndian.Uint64(v[18:26])),
		ColdTailMaxAtMS:   int64(binary.LittleEndian.Uint64(v[26:34])),
		ColdWheelMinAtMS:  int64(binary.LittleEndian.Uint64(v[34:42])),
		Parked:            (flags & coldIdxPtrFlagParked) != 0,
		WakeAtMS:          int64(binary.LittleEndian.Uint64(v[42:50])),
		LastUnparkedAtMS:  int64(binary.LittleEndian.Uint64(v[50:58])),
		Sequential:        (flags & coldIdxPtrFlagSequential) != 0,
		StorageTier:       tier,
		ShallowFIFOBytes:  int64(binary.LittleEndian.Uint64(v[58:66])),
		NormPoppedMaxAtMS: int64(binary.LittleEndian.Uint64(v[66:74])),
		SpillEpoch:        spillEpoch,
	}, nil
}

func encodeColdIdxQueueDeleteVal(dst *[coldIdxQueueDelValLen]byte, maxMutLSN uint64) []byte {
	dst[0] = coldIdxFlagDeleted
	binary.LittleEndian.PutUint64(dst[1:9], maxMutLSN)
	return dst[:coldIdxQueueDelValLen]
}

func encodeColdIdxQueueLiveVal(dst []byte, ci *coldqueue.ColdItem) []byte {
	need := coldIdxQueueValFixedLen + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload)
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	dst[0] = 0
	copy(dst[1:17], ci.GroupID[:])
	binary.LittleEndian.PutUint64(dst[17:25], ci.EnqueueLSN)
	binary.LittleEndian.PutUint64(dst[25:33], effectiveColdItemMutLSN(ci.EnqueueLSN, ci.LastMutLSN))
	binary.LittleEndian.PutUint16(dst[33:35], ci.Flags)
	binary.LittleEndian.PutUint32(dst[35:39], ci.Attempt)
	binary.LittleEndian.PutUint32(dst[39:43], ci.ScavengeCount)
	binary.LittleEndian.PutUint32(dst[43:47], ci.ProvisionalExpiries)
	binary.LittleEndian.PutUint16(dst[47:49], uint16(len(ci.ItemID)))
	binary.LittleEndian.PutUint32(dst[49:53], uint32(len(ci.ConstraintKeys)))
	binary.LittleEndian.PutUint32(dst[53:57], uint32(len(ci.Payload)))
	off := coldIdxQueueValFixedLen
	copy(dst[off:], ci.ItemID)
	off += len(ci.ItemID)
	copy(dst[off:], ci.ConstraintKeys)
	off += len(ci.ConstraintKeys)
	copy(dst[off:], ci.Payload)
	return dst
}

func decodeColdIdxQueueVal(
	ptrHash coldqueue.PointerHash,
	lane coldqueue.LaneID,
	atMS int64,
	itemKey queue.ItemKey,
	spillEpoch uint64,
	v []byte,
) (item ShallowFIFOItem, delMaxMut uint64, isDeleted bool, err error) {
	if len(v) == 0 {
		return ShallowFIFOItem{}, 0, false, fmt.Errorf("%w: empty shallow FIFO value", ErrColdIndexCorrupt)
	}
	if (v[0] & coldIdxFlagDeleted) != 0 {
		if len(v) != coldIdxQueueDelValLen {
			return ShallowFIFOItem{}, 0, false, fmt.Errorf("%w: shallow FIFO delete marker length %d", ErrColdIndexCorrupt, len(v))
		}
		return ShallowFIFOItem{
			Lane:       lane,
			SpillEpoch: spillEpoch,
			deleted:    true,
		}, binary.LittleEndian.Uint64(v[1:9]), true, nil
	}
	if len(v) < coldIdxQueueValFixedLen {
		return ShallowFIFOItem{}, 0, false, fmt.Errorf("%w: shallow FIFO value length %d", ErrColdIndexCorrupt, len(v))
	}
	idLenU := uint32(binary.LittleEndian.Uint16(v[47:49]))
	ckLenU := binary.LittleEndian.Uint32(v[49:53])
	plLenU := binary.LittleEndian.Uint32(v[53:57])
	if idLenU > queue.MaxItemIDBytes || ckLenU > queue.MaxConstraintKeysBytes || plLenU > queue.MaxItemPayloadBytes {
		return ShallowFIFOItem{}, 0, false, fmt.Errorf("%w: shallow FIFO field lengths (%d,%d,%d) exceed limits", ErrColdIndexCorrupt, idLenU, ckLenU, plLenU)
	}
	idLen := int(idLenU)
	ckLen := int(ckLenU)
	plLen := int(plLenU)
	wantLen := coldIdxQueueValFixedLen + idLen + ckLen + plLen
	if len(v) != wantLen {
		return ShallowFIFOItem{}, 0, false, fmt.Errorf("%w: shallow FIFO value length %d != %d", ErrColdIndexCorrupt, len(v), wantLen)
	}

	var ci coldqueue.ColdItem
	ci.ItemIDHash = itemKey
	ci.PointerHash = ptrHash
	ci.AtMS = atMS
	copy(ci.GroupID[:], v[1:17])
	ci.EnqueueLSN = binary.LittleEndian.Uint64(v[17:25])
	ci.LastMutLSN = binary.LittleEndian.Uint64(v[25:33])
	ci.Flags = binary.LittleEndian.Uint16(v[33:35])
	ci.Attempt = binary.LittleEndian.Uint32(v[35:39])
	ci.ScavengeCount = binary.LittleEndian.Uint32(v[39:43])
	ci.ProvisionalExpiries = binary.LittleEndian.Uint32(v[43:47])
	off := coldIdxQueueValFixedLen
	totalVar := idLen + ckLen + plLen
	if totalVar > 0 {
		// Pack ItemID, ConstraintKeys, and Payload into one contiguous allocation
		// with capped slice capacities so appending to one field never aliases the next.
		buf := make([]byte, totalVar)
		copy(buf, v[off:off+totalVar])
		pos := 0
		if idLen > 0 {
			ci.ItemID = buf[pos : pos+idLen : pos+idLen]
			pos += idLen
		}
		if ckLen > 0 {
			ci.ConstraintKeys = buf[pos : pos+ckLen : pos+ckLen]
			pos += ckLen
		}
		if plLen > 0 {
			ci.Payload = buf[pos : pos+plLen : pos+plLen]
		}
	}
	return ShallowFIFOItem{
		Lane:       lane,
		Item:       ci,
		SpillEpoch: spillEpoch,
	}, 0, false, nil
}

// inspectExistingFlag0Locked looks up key in p.db and reports whether a value
// exists, whether v[0] carries coldIdxFlagDeleted, and (for 'q' markers) its
// stored MaxMutLSN.
func (p *PebbleColdIndex) inspectExistingFlag0Locked(key []byte, isQueue bool) (exists bool, isDeleted bool, markerMaxMut uint64, err error) {
	v, closer, getErr := p.db.Get(key)
	if errors.Is(getErr, pebble.ErrNotFound) {
		return false, false, 0, nil
	}
	if getErr != nil {
		return false, false, 0, getErr
	}
	defer func() { _ = closer.Close() }()
	if len(v) == 0 {
		return false, false, 0, fmt.Errorf("%w: empty value for key prefix %q", ErrColdIndexCorrupt, key[0])
	}
	isDeleted = (v[0] & coldIdxFlagDeleted) != 0
	if isQueue && isDeleted {
		if len(v) != coldIdxQueueDelValLen {
			return false, false, 0, fmt.Errorf("%w: shallow FIFO delete marker length %d", ErrColdIndexCorrupt, len(v))
		}
		markerMaxMut = binary.LittleEndian.Uint64(v[1:9])
	}
	return true, isDeleted, markerMaxMut, nil
}

func (p *PebbleColdIndex) inspectExistingItemOrGroupLocked(key []byte, isGroup bool) (exists bool, isDeleted bool, markerMaxMut uint64, err error) {
	v, closer, getErr := p.db.Get(key)
	if errors.Is(getErr, pebble.ErrNotFound) {
		return false, false, 0, nil
	}
	if getErr != nil {
		return false, false, 0, getErr
	}
	defer func() { _ = closer.Close() }()
	if isGroup {
		if len(v) != coldIdxGroupValLen {
			return false, false, 0, fmt.Errorf("%w: group value length %d", ErrColdIndexCorrupt, len(v))
		}
		isDeleted = (v[55] & coldIdxFlagDeleted) != 0
		markerMaxMut = binary.LittleEndian.Uint64(v[coldIdxGroupValMutLSNOff : coldIdxGroupValMutLSNOff+8])
		return true, isDeleted, markerMaxMut, nil
	}
	if len(v) < coldIdxItemValFixedLen {
		return false, false, 0, fmt.Errorf("%w: item value length %d", ErrColdIndexCorrupt, len(v))
	}
	isDeleted = (v[71] & coldIdxFlagDeleted) != 0
	markerMaxMut = binary.LittleEndian.Uint64(v[coldIdxItemValMutLSNOff : coldIdxItemValMutLSNOff+8])
	return true, isDeleted, markerMaxMut, nil
}

// validatePointerHashScopeMatchesLocked checks that no existing live 'h'
// record for ptrHash belongs to a different ScopeL4 than expectedScopeL4 so
// retiring or deleting 'h' with a mismatched ScopeL4 can never orphan a live
// 'p' record under the real ScopeL4.
func (p *PebbleColdIndex) validatePointerHashScopeMatchesLocked(ptrHash coldqueue.PointerHash, expectedScopeL4 [16]byte) error {
	it, err := p.db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()

	var seek [coldIdxPrefixLen]byte
	seek[0] = coldIdxPrefixHash
	copy(seek[1:17], ptrHash[:])
	for ok := it.SeekPrefixGE(seek[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxHashKeyLen || pk[0] != coldIdxPrefixHash || !bytes.Equal(pk[1:17], ptrHash[:]) {
			return fmt.Errorf("%w: unexpected pointer hash key length %d", ErrColdIndexCorrupt, len(pk))
		}
		val, vErr := it.ValueAndErr()
		if vErr != nil {
			return vErr
		}
		ptrKey, isDel, decErr := decodeColdIdxHashVal(val)
		if decErr != nil {
			return decErr
		}
		if !isDel && ptrKey.Scope.L4 != expectedScopeL4 {
			return fmt.Errorf("statestore/queue: pointer hash %x belongs to different ScopeL4: %w", ptrHash, ErrColdIndexInvalidArg)
		}
	}
	return it.Error()
}

// PutPointerMeta writes 'h' and 'p' records under spillEpoch and advances
// MaxWrittenEpoch (upgrading 'm' to v2 on first v2 prefix write).
func (p *PebbleColdIndex) PutPointerMeta(spillEpoch uint64, metas []ColdPointerMeta) error {
	return p.WriteSpillBatch(spillEpoch, ColdSpillBatch{PtrMetas: metas})
}

// MarkPointerMetaDeleted writes MVCC delete markers at retireEpoch for 'p'
// (and 'h' when includeHash is true) and advances MaxWrittenEpoch.
func (p *PebbleColdIndex) MarkPointerMetaDeleted(retireEpoch uint64, refs []ColdPointerKeyRef, includeHash bool) error {
	return p.WriteSpillBatch(retireEpoch, ColdSpillBatch{
		RetirePtrRefs: refs,
		RetirePtrHash: includeHash,
	})
}

// PutShallowFIFO writes shallow cold FIFO items into 'q' under spillEpoch.
func (p *PebbleColdIndex) PutShallowFIFO(spillEpoch uint64, items []ShallowFIFOItem) error {
	return p.WriteSpillBatch(spillEpoch, ColdSpillBatch{ShallowItems: items})
}

// MarkShallowFIFODeleted writes MVCC delete markers at retireEpoch for 'q' slots.
func (p *PebbleColdIndex) MarkShallowFIFODeleted(retireEpoch uint64, keys []ShallowFIFOKey) error {
	return p.WriteSpillBatch(retireEpoch, ColdSpillBatch{RetireShallowKeys: keys})
}

// WriteSpillBatch atomically writes live entries and retirement markers across
// 'i', 'g', 'h', 'p', and 'q' at spillEpoch.
func (p *PebbleColdIndex) WriteSpillBatch(spillEpoch uint64, batch ColdSpillBatch) error {
	if spillEpoch == 0 {
		return fmt.Errorf("statestore/queue: cold index spillEpoch must be > 0: %w", ErrColdIndexInvalidArg)
	}
	derivedPtrHashes, itemMarkers, groupMarkers, shallowMarkers, err := validateColdSpillBatch(&batch)
	if err != nil {
		return err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}
	if err := p.checkWritableEpochLocked(spillEpoch); err != nil {
		return err
	}
	if batch.isEmpty() {
		return nil
	}

	b := p.batch
	b.Reset()
	defer b.Reset()

	var (
		itemKeyBuf  [coldIdxItemKeyLen]byte
		groupKeyBuf [coldIdxGroupKeyLen]byte
		groupValBuf [coldIdxGroupValLen]byte
		hashKeyBuf  [coldIdxHashKeyLen]byte
		hashValBuf  [coldIdxHashLiveValLen]byte
		ptrKeyBuf   [coldIdxPtrKeyLen]byte
		ptrValBuf   [coldIdxPtrLiveValLen]byte
		queueKeyBuf [coldIdxQueueKeyLen]byte
		queueDelBuf [coldIdxQueueDelValLen]byte
	)
	itemValBuf := p.itemValBuf
	queueLiveBuf := p.queueValBuf
	defer func() {
		if cap(itemValBuf) <= 64<<10 {
			p.itemValBuf = itemValBuf[:0]
		} else {
			p.itemValBuf = nil
		}
		if cap(queueLiveBuf) <= 64<<10 {
			p.queueValBuf = queueLiveBuf[:0]
		} else {
			p.queueValBuf = nil
		}
	}()

	// Since every write updates MaxWrittenEpoch in the same atomic Pebble batch,
	// no record can already exist at spillEpoch when spillEpoch > p.maxWrittenEpoch.
	checkExistingSameEpoch := spillEpoch <= p.maxWrittenEpoch

	// 1. Live 'i' & 'g' records (reject colliding with an existing delete marker at spillEpoch).
	for i := range batch.Items {
		e := batch.Items[i]
		e.deleted = false
		encodeColdIdxItemKey(&itemKeyBuf, e.ItemIDHash, spillEpoch)
		encodeColdIdxGroupKey(&groupKeyBuf, e.GroupID, e.ItemIDHash, spillEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, _, gErr := p.inspectExistingItemOrGroupLocked(itemKeyBuf[:], false); gErr != nil {
				return gErr
			} else if exists && isDel {
				return fmt.Errorf("statestore/queue: cannot overwrite item delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
			if exists, isDel, _, gErr := p.inspectExistingItemOrGroupLocked(groupKeyBuf[:], true); gErr != nil {
				return gErr
			} else if exists && isDel {
				return fmt.Errorf("statestore/queue: cannot overwrite group delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		itemValBuf = encodeColdIdxItemVal(itemValBuf, &e)
		if err := b.Set(itemKeyBuf[:], itemValBuf, nil); err != nil {
			return err
		}
		encodeColdIdxGroupVal(&groupValBuf, &e)
		if err := b.Set(groupKeyBuf[:], groupValBuf[:], nil); err != nil {
			return err
		}
	}

	// 2. Retire 'i' & 'g' markers (reject colliding with live record; merge retries).
	for i := range itemMarkers {
		im := itemMarkers[i]
		encodeColdIdxItemKey(&itemKeyBuf, im.ItemIDHash, spillEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, existingMut, gErr := p.inspectExistingItemOrGroupLocked(itemKeyBuf[:], false); gErr != nil {
				return gErr
			} else if exists {
				if !isDel {
					return fmt.Errorf("statestore/queue: cannot overwrite live item record with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
				im.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(existingMut, im.MaxMutLSN)
			}
		}
		marker := ColdIndexEntry{
			ItemIDHash: im.ItemIDHash,
			GroupID:    im.GroupID,
			MutLSN:     im.MaxMutLSN,
			SpillEpoch: spillEpoch,
			deleted:    true,
		}
		itemValBuf = encodeColdIdxItemVal(itemValBuf, &marker)
		if err := b.Set(itemKeyBuf[:], itemValBuf, nil); err != nil {
			return err
		}
	}
	for i := range groupMarkers {
		gm := groupMarkers[i]
		encodeColdIdxGroupKey(&groupKeyBuf, gm.GroupID, gm.ItemIDHash, spillEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, existingMut, gErr := p.inspectExistingItemOrGroupLocked(groupKeyBuf[:], true); gErr != nil {
				return gErr
			} else if exists {
				if !isDel {
					return fmt.Errorf("statestore/queue: cannot overwrite live group record with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
				gm.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(existingMut, gm.MaxMutLSN)
			}
		}
		marker := ColdIndexEntry{
			ItemIDHash: gm.ItemIDHash,
			GroupID:    gm.GroupID,
			MutLSN:     gm.MaxMutLSN,
			SpillEpoch: spillEpoch,
			deleted:    true,
		}
		encodeColdIdxGroupVal(&groupValBuf, &marker)
		if err := b.Set(groupKeyBuf[:], groupValBuf[:], nil); err != nil {
			return err
		}
	}

	touchedV2 := len(batch.PtrMetas) > 0 || len(batch.RetirePtrRefs) > 0 || len(batch.ShallowItems) > 0 || len(shallowMarkers) > 0

	// 3. Live 'h' & 'p' records.
	for i := range batch.PtrMetas {
		m := batch.PtrMetas[i]
		ptrHash := derivedPtrHashes[i]
		m.PointerHash = ptrHash
		m.deleted = false

		encodeColdIdxHashKey(&hashKeyBuf, ptrHash, spillEpoch)
		encodeColdIdxPtrKey(&ptrKeyBuf, m.Pointer.Scope.L4, ptrHash, spillEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, _, gErr := p.inspectExistingFlag0Locked(hashKeyBuf[:], false); gErr != nil {
				return gErr
			} else if exists && isDel {
				return fmt.Errorf("statestore/queue: cannot overwrite pointer hash delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
			if exists, isDel, _, gErr := p.inspectExistingFlag0Locked(ptrKeyBuf[:], false); gErr != nil {
				return gErr
			} else if exists && isDel {
				return fmt.Errorf("statestore/queue: cannot overwrite pointer meta delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}

		hv := encodeColdIdxHashVal(&hashValBuf, m.Pointer, false)
		if err := b.Set(hashKeyBuf[:], hv, nil); err != nil {
			return err
		}
		pv := encodeColdIdxPtrVal(&ptrValBuf, &m)
		if err := b.Set(ptrKeyBuf[:], pv, nil); err != nil {
			return err
		}
	}

	// 4. Retire 'p' (and optionally 'h') markers.
	for i := range batch.RetirePtrRefs {
		ref := batch.RetirePtrRefs[i]
		encodeColdIdxPtrKey(&ptrKeyBuf, ref.ScopeL4, ref.PointerHash, spillEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, _, gErr := p.inspectExistingFlag0Locked(ptrKeyBuf[:], false); gErr != nil {
				return gErr
			} else if exists && !isDel {
				return fmt.Errorf("statestore/queue: cannot overwrite live pointer meta with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		delMeta := ColdPointerMeta{deleted: true}
		pv := encodeColdIdxPtrVal(&ptrValBuf, &delMeta)
		if err := b.Set(ptrKeyBuf[:], pv, nil); err != nil {
			return err
		}
		if batch.RetirePtrHash {
			if err := p.validatePointerHashScopeMatchesLocked(ref.PointerHash, ref.ScopeL4); err != nil {
				return err
			}
			encodeColdIdxHashKey(&hashKeyBuf, ref.PointerHash, spillEpoch)
			if checkExistingSameEpoch {
				if exists, isDel, _, gErr := p.inspectExistingFlag0Locked(hashKeyBuf[:], false); gErr != nil {
					return gErr
				} else if exists && !isDel {
					return fmt.Errorf("statestore/queue: cannot overwrite live pointer hash with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
			hv := encodeColdIdxHashVal(&hashValBuf, queue.PointerKey{}, true)
			if err := b.Set(hashKeyBuf[:], hv, nil); err != nil {
				return err
			}
		}
	}

	// 5. Live 'q' shallow FIFO records.
	for i := range batch.ShallowItems {
		it := &batch.ShallowItems[i]
		encodeColdIdxQueueKey(&queueKeyBuf, it.Item.PointerHash, it.Lane, it.Item.AtMS, it.Item.ItemIDHash, spillEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, _, gErr := p.inspectExistingFlag0Locked(queueKeyBuf[:], true); gErr != nil {
				return gErr
			} else if exists && isDel {
				return fmt.Errorf("statestore/queue: cannot overwrite shallow FIFO delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		queueLiveBuf = encodeColdIdxQueueLiveVal(queueLiveBuf, &it.Item)
		if err := b.Set(queueKeyBuf[:], queueLiveBuf, nil); err != nil {
			return err
		}
	}

	// 6. Retire 'q' markers (reject live collision; merge retries with broadest fence).
	for i := range shallowMarkers {
		sm := shallowMarkers[i]
		encodeColdIdxQueueKey(&queueKeyBuf, sm.PointerHash, sm.Lane, sm.AtMS, sm.ItemIDHash, spillEpoch)
		if checkExistingSameEpoch {
			if exists, isDel, existingMut, gErr := p.inspectExistingFlag0Locked(queueKeyBuf[:], true); gErr != nil {
				return gErr
			} else if exists {
				if !isDel {
					return fmt.Errorf("statestore/queue: cannot overwrite live shallow FIFO record with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
				sm.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(existingMut, sm.MaxMutLSN)
			}
		}
		qv := encodeColdIdxQueueDeleteVal(&queueDelBuf, sm.MaxMutLSN)
		if err := b.Set(queueKeyBuf[:], qv, nil); err != nil {
			return err
		}
	}

	newMax := p.maxWrittenEpoch
	if spillEpoch > newMax {
		newMax = spillEpoch
	}
	newFmtVer := p.formatVersion
	if touchedV2 && newFmtVer < coldIdxFormatV2 {
		newFmtVer = coldIdxFormatV2
	}
	if newMax != p.maxWrittenEpoch || newFmtVer != p.formatVersion {
		var metaBuf [coldIdxMetaValLenV2]byte
		metaVal := encodeColdIdxMeta(&metaBuf, newMax, p.committedEpoch, newFmtVer, p.scrubSealedEpoch)
		if err := b.Set(coldIdxMetaKey, metaVal, nil); err != nil {
			return err
		}
	}

	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	if newMax != p.maxWrittenEpoch {
		p.maxWrittenEpoch = newMax
		p.maxWrittenEpochAtomic.Store(newMax)
	}
	p.formatVersion = newFmtVer
	p.writeSeq++
	return nil
}

// DeletePointerMetaKeys physically removes 'p' (and optionally 'h') records
// with spillEpoch <= maxSpillEpoch without modifying MaxWrittenEpoch.
func (p *PebbleColdIndex) DeletePointerMetaKeys(maxSpillEpoch uint64, refs []ColdPointerKeyRef, includeHash bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}
	if maxSpillEpoch == 0 || len(refs) == 0 {
		return nil
	}

	if includeHash {
		for i := range refs {
			if err := p.validatePointerHashScopeMatchesLocked(refs[i].PointerHash, refs[i].ScopeL4); err != nil {
				return err
			}
		}
	}

	it, err := p.db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return err
	}

	b := p.batch
	b.Reset()
	defer b.Reset()

	var seekPtr [coldIdxPtrKeyLen]byte
	var seekHash [coldIdxHashKeyLen]byte
	var iterErr error

	for i := range refs {
		ref := &refs[i]
		encodeColdIdxPtrKey(&seekPtr, ref.ScopeL4, ref.PointerHash, maxSpillEpoch)
		for ok := it.SeekPrefixGE(seekPtr[:]); ok; ok = it.Next() {
			pk := it.Key()
			if len(pk) != coldIdxPtrKeyLen || pk[0] != coldIdxPrefixPtr || !bytes.Equal(pk[1:17], ref.ScopeL4[:]) {
				iterErr = fmt.Errorf("%w: unexpected pointer meta key length %d", ErrColdIndexCorrupt, len(pk))
				break
			}
			if !bytes.Equal(pk[17:33], ref.PointerHash[:]) {
				break
			}
			ep := ^binary.BigEndian.Uint64(pk[33:41])
			if ep <= maxSpillEpoch {
				if err := b.Delete(pk, nil); err != nil {
					iterErr = err
					break
				}
			}
		}
		if iterErr == nil {
			iterErr = it.Error()
		}
		if iterErr != nil {
			break
		}

		if includeHash {
			encodeColdIdxHashKey(&seekHash, ref.PointerHash, maxSpillEpoch)
			for ok := it.SeekPrefixGE(seekHash[:]); ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxHashKeyLen || pk[0] != coldIdxPrefixHash || !bytes.Equal(pk[1:17], ref.PointerHash[:]) {
					iterErr = fmt.Errorf("%w: unexpected pointer hash key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				ep := ^binary.BigEndian.Uint64(pk[17:25])
				if ep <= maxSpillEpoch {
					if err := b.Delete(pk, nil); err != nil {
						iterErr = err
						break
					}
				}
			}
			if iterErr == nil {
				iterErr = it.Error()
			}
			if iterErr != nil {
				break
			}
		}
	}

	closeErr := it.Close()
	if iterErr != nil {
		return iterErr
	}
	if closeErr != nil {
		return closeErr
	}
	if b.Empty() {
		return nil
	}
	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	p.writeSeq++
	return nil
}

// DeleteShallowFIFOKeys physically removes 'q' records with
// spillEpoch <= maxSpillEpoch (respecting MaxMutLSN against effectiveMutLSN)
// without modifying MaxWrittenEpoch.
func (p *PebbleColdIndex) DeleteShallowFIFOKeys(maxSpillEpoch uint64, keys []ShallowFIFOKey) error {
	for i := range keys {
		if err := validateShallowFIFOKey(&keys[i]); err != nil {
			return err
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}
	if maxSpillEpoch == 0 || len(keys) == 0 {
		return nil
	}

	it, err := p.db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return err
	}

	b := p.batch
	b.Reset()
	defer b.Reset()

	var seekKey [coldIdxQueueKeyLen]byte
	var iterErr error

	for i := range keys {
		k := &keys[i]
		encodeColdIdxQueueKey(&seekKey, k.PointerHash, k.Lane, k.AtMS, k.ItemIDHash, maxSpillEpoch)
		for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
			pk := it.Key()
			if len(pk) != coldIdxQueueKeyLen || pk[0] != coldIdxPrefixQueue || !bytes.Equal(pk[1:17], k.PointerHash[:]) {
				iterErr = fmt.Errorf("%w: unexpected shallow FIFO key length %d", ErrColdIndexCorrupt, len(pk))
				break
			}
			if !bytes.Equal(pk[17:42], seekKey[17:42]) {
				break
			}
			ep := ^binary.BigEndian.Uint64(pk[42:50])
			if ep <= maxSpillEpoch {
				if k.MaxMutLSN > 0 {
					val, valErr := it.ValueAndErr()
					if valErr != nil {
						iterErr = valErr
						break
					}
					qItem, delMaxMut, isDel, decErr := decodeColdIdxQueueVal(k.PointerHash, k.Lane, k.AtMS, k.ItemIDHash, ep, val)
					if decErr != nil {
						iterErr = decErr
						break
					}
					if isDel {
						// Never let a narrow physical delete strip a broader (or delete-all) marker.
						if delMaxMut == 0 || delMaxMut > k.MaxMutLSN {
							continue
						}
					} else if effectiveColdItemMutLSN(qItem.Item.EnqueueLSN, qItem.Item.LastMutLSN) > k.MaxMutLSN {
						continue
					}
				}
				if err := b.Delete(pk, nil); err != nil {
					iterErr = err
					break
				}
			}
		}
		if iterErr == nil {
			iterErr = it.Error()
		}
		if iterErr != nil {
			break
		}
	}

	closeErr := it.Close()
	if iterErr != nil {
		return iterErr
	}
	if closeErr != nil {
		return closeErr
	}
	if b.Empty() {
		return nil
	}
	if err := p.db.Apply(b, pebble.NoSync); err != nil {
		return err
	}
	p.writeSeq++
	return nil
}

func resolvePebblePtrMetaWithIter(it *pebble.Iterator, seekKey *[coldIdxPtrKeyLen]byte, scopeL4 [16]byte, ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (ColdPointerMeta, bool, error) {
	encodeColdIdxPtrKey(seekKey, scopeL4, ptrHash, maxValidEpoch)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPtrKeyLen || pk[0] != coldIdxPrefixPtr || !bytes.Equal(pk[1:17], scopeL4[:]) {
			return ColdPointerMeta{}, false, fmt.Errorf("%w: unexpected pointer meta key length %d", ErrColdIndexCorrupt, len(pk))
		}
		if !bytes.Equal(pk[17:33], ptrHash[:]) {
			break
		}
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdPointerMeta{}, false, valErr
		}
		meta, decErr := decodeColdIdxPtrVal(ptrHash, ep, val)
		if decErr != nil {
			return ColdPointerMeta{}, false, decErr
		}
		if meta.deleted {
			return ColdPointerMeta{}, false, nil
		}
		if err := it.Error(); err != nil {
			return ColdPointerMeta{}, false, err
		}
		return meta, true, nil
	}
	if err := it.Error(); err != nil {
		return ColdPointerMeta{}, false, err
	}
	return ColdPointerMeta{}, false, nil
}

func resolvePebblePointerKeyWithIter(it *pebble.Iterator, seekKey *[coldIdxHashKeyLen]byte, ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (queue.PointerKey, bool, error) {
	encodeColdIdxHashKey(seekKey, ptrHash, maxValidEpoch)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxHashKeyLen || pk[0] != coldIdxPrefixHash || !bytes.Equal(pk[1:17], ptrHash[:]) {
			return queue.PointerKey{}, false, fmt.Errorf("%w: unexpected pointer hash key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return queue.PointerKey{}, false, valErr
		}
		ptr, isDel, decErr := decodeColdIdxHashVal(val)
		if decErr != nil {
			return queue.PointerKey{}, false, decErr
		}
		if isDel {
			return queue.PointerKey{}, false, nil
		}
		if err := it.Error(); err != nil {
			return queue.PointerKey{}, false, err
		}
		return ptr, true, nil
	}
	if err := it.Error(); err != nil {
		return queue.PointerKey{}, false, err
	}
	return queue.PointerKey{}, false, nil
}

func resolvePebblePointerKey(r pebble.Reader, ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (queue.PointerKey, bool, error) {
	it, err := r.NewIter(&coldIdxIterOptions)
	if err != nil {
		return queue.PointerKey{}, false, err
	}
	defer func() { _ = it.Close() }()
	var seekKey [coldIdxHashKeyLen]byte
	return resolvePebblePointerKeyWithIter(it, &seekKey, ptrHash, maxValidEpoch, aborted)
}

// GetPointerKey resolves ptrHash -> PointerKey under (maxValidEpoch, aborted).
func (p *PebbleColdIndex) GetPointerKey(ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (queue.PointerKey, bool, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return queue.PointerKey{}, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return queue.PointerKey{}, false, nil
	}
	return resolvePebblePointerKey(db, ptrHash, maxValidEpoch, aborted)
}

// GetPointerMeta resolves 'p' and 'h' from a single Pebble Snapshot read view
// outside p.mu (guarded by activeReadIO) so reads never block writers while
// preserving strict cross-prefix atomicity.
func (p *PebbleColdIndex) GetPointerMeta(scopeL4 [16]byte, ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (ColdPointerMeta, bool, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return ColdPointerMeta{}, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdPointerMeta{}, false, nil
	}

	snap := db.NewSnapshot()
	defer func() { _ = snap.Close() }()

	it, err := snap.NewIter(&coldIdxIterOptions)
	if err != nil {
		return ColdPointerMeta{}, false, err
	}
	defer func() { _ = it.Close() }()

	var seekKey [coldIdxPtrKeyLen]byte
	var hashSeek [coldIdxHashKeyLen]byte
	encodeColdIdxPtrKey(&seekKey, scopeL4, ptrHash, maxValidEpoch)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPtrKeyLen || pk[0] != coldIdxPrefixPtr || !bytes.Equal(pk[1:17], scopeL4[:]) {
			return ColdPointerMeta{}, false, fmt.Errorf("%w: unexpected pointer meta key length %d", ErrColdIndexCorrupt, len(pk))
		}
		if !bytes.Equal(pk[17:33], ptrHash[:]) {
			break
		}
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdPointerMeta{}, false, valErr
		}
		meta, decErr := decodeColdIdxPtrVal(ptrHash, ep, val)
		if decErr != nil {
			return ColdPointerMeta{}, false, decErr
		}
		if meta.deleted {
			return ColdPointerMeta{}, false, nil
		}
		if err := it.Error(); err != nil {
			return ColdPointerMeta{}, false, err
		}
		// Reuse the same snapshot iterator for the 'h' lookup.
		ptrKey, hasHash, hErr := resolvePebblePointerKeyWithIter(it, &hashSeek, ptrHash, maxValidEpoch, aborted)
		if hErr != nil {
			return ColdPointerMeta{}, false, hErr
		}
		if !hasHash {
			return ColdPointerMeta{}, false, fmt.Errorf("%w: live pointer meta %x missing 'h' record", ErrColdIndexCorrupt, ptrHash)
		}
		if ptrKey.Scope.L4 != scopeL4 || ptrKey.PointerHash() != ptrHash {
			return ColdPointerMeta{}, false, fmt.Errorf("%w: pointer meta %x mismatched 'h' record", ErrColdIndexCorrupt, ptrHash)
		}
		meta.Pointer = ptrKey
		return meta, true, nil
	}
	if err := it.Error(); err != nil {
		return ColdPointerMeta{}, false, err
	}
	return ColdPointerMeta{}, false, nil
}

// ListPointerMetaByScope returns up to opts.Limit live ColdPointerMeta records
// under opts.ScopeL4 ordered by PointerHash ascending, resolving each canonical
// PointerKey from 'h' within a Pebble Snapshot outside p.mu (guarded by
// activeReadIO) so multi-pointer scans never stall concurrent writers.
func (p *PebbleColdIndex) ListPointerMetaByScope(opts ColdPointerListOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	if err := validateColdPointerListOptions(&opts); err != nil {
		return nil, false, err
	}

	db, err := p.enterReadIO()
	if err != nil {
		return nil, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return nil, false, nil
	}

	snap := db.NewSnapshot()
	defer func() { _ = snap.Close() }()

	it, err := snap.NewIter(&coldIdxIterOptions)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = it.Close() }()

	// Reusable snapshot iterator for 'h' lookups, lazily opened on first live 'p'.
	var hashIt *pebble.Iterator
	defer func() {
		if hashIt != nil {
			_ = hashIt.Close()
		}
	}()
	var hashSeek [coldIdxHashKeyLen]byte

	var seekKey []byte
	if opts.HasCursor {
		var buf [coldIdxPtrKeyLen]byte
		buf[0] = coldIdxPrefixPtr
		copy(buf[1:17], opts.ScopeL4[:])
		copy(buf[17:33], opts.CursorAfter[:])
		// Every valid epoch > 0 has ^epoch < 0xFFFF_FFFF_FFFF_FFFF, so seeking to
		// ^uint64(0) (0xFF*8) skips past all MVCC versions of CursorAfter in O(1).
		binary.BigEndian.PutUint64(buf[33:41], ^uint64(0))
		seekKey = buf[:]
	} else {
		var buf [coldIdxPrefixLen]byte
		buf[0] = coldIdxPrefixPtr
		copy(buf[1:17], opts.ScopeL4[:])
		seekKey = buf[:]
	}

	initCap := opts.Limit
	if initCap > 64 {
		initCap = 64
	}
	out := make([]ColdPointerMeta, 0, initCap)
	var curHash coldqueue.PointerHash
	hasCur := false
	resolvedCur := false

	for ok := it.SeekPrefixGE(seekKey); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPtrKeyLen || pk[0] != coldIdxPrefixPtr || !bytes.Equal(pk[1:17], opts.ScopeL4[:]) {
			return nil, false, fmt.Errorf("%w: unexpected pointer meta key length %d", ErrColdIndexCorrupt, len(pk))
		}
		var ptrHash coldqueue.PointerHash
		copy(ptrHash[:], pk[17:33])
		if opts.HasCursor && ptrHash.Compare(opts.CursorAfter) <= 0 {
			continue
		}
		if !hasCur || ptrHash != curHash {
			curHash = ptrHash
			hasCur = true
			resolvedCur = false
		}
		if resolvedCur {
			continue
		}
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return nil, false, valErr
		}
		meta, decErr := decodeColdIdxPtrVal(ptrHash, ep, val)
		if decErr != nil {
			return nil, false, decErr
		}
		resolvedCur = true
		if meta.deleted {
			continue
		}
		if hashIt == nil {
			hashIt, err = snap.NewIter(&coldIdxIterOptions)
			if err != nil {
				return nil, false, err
			}
		}
		ptrKey, hasHash, hErr := resolvePebblePointerKeyWithIter(hashIt, &hashSeek, ptrHash, maxValidEpoch, aborted)
		if hErr != nil {
			return nil, false, hErr
		}
		if !hasHash {
			return nil, false, fmt.Errorf("%w: live pointer meta %x missing 'h' record", ErrColdIndexCorrupt, ptrHash)
		}
		if ptrKey.Scope.L4 != opts.ScopeL4 || ptrKey.PointerHash() != ptrHash {
			return nil, false, fmt.Errorf("%w: pointer meta %x mismatched 'h' record", ErrColdIndexCorrupt, ptrHash)
		}
		if opts.ScopeLevel != 0 && !pointerMatchesScopePath(ptrKey, opts.ScopeFilter, opts.ScopeLevel) {
			continue
		}
		if len(out) == opts.Limit {
			if err := it.Error(); err != nil {
				return nil, false, err
			}
			return out, true, nil
		}
		meta.Pointer = ptrKey
		out = append(out, meta)
	}
	if err := it.Error(); err != nil {
		return nil, false, err
	}
	if len(out) == 0 {
		return nil, false, nil
	}
	return out, false, nil
}

// ListPointerMetaAll returns up to opts.Limit live ColdPointerMeta records
// across all ScopeL4 values in canonical (ScopeL4 ASC, PointerHash ASC) order,
// resolving each canonical PointerKey from 'h' within a single Pebble Snapshot
// outside p.mu (guarded by activeReadIO).
func (p *PebbleColdIndex) ListPointerMetaAll(opts ColdPointerListAllOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	if err := validateColdPointerListAllOptions(&opts); err != nil {
		return nil, false, err
	}

	db, err := p.enterReadIO()
	if err != nil {
		return nil, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return nil, false, nil
	}

	snap := db.NewSnapshot()
	defer func() { _ = snap.Close() }()

	it, err := snap.NewIter(&pebble.IterOptions{
		LowerBound: []byte{coldIdxPrefixPtr},
		UpperBound: []byte{coldIdxPrefixPtr + 1},
	})
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = it.Close() }()

	var hashIt *pebble.Iterator
	defer func() {
		if hashIt != nil {
			_ = hashIt.Close()
		}
	}()
	var hashSeek [coldIdxHashKeyLen]byte

	var ok bool
	if opts.HasCursor {
		var seekBuf [coldIdxPtrKeyLen]byte
		seekBuf[0] = coldIdxPrefixPtr
		copy(seekBuf[1:17], opts.CursorAfterScopeL4[:])
		copy(seekBuf[17:33], opts.CursorAfterPointerHash[:])
		// ^uint64(0) (0xFF*8) sorts strictly after all valid epochs > 0 for this pointer.
		binary.BigEndian.PutUint64(seekBuf[33:41], ^uint64(0))
		ok = it.SeekGE(seekBuf[:])
	} else {
		ok = it.First()
	}

	initCap := opts.Limit
	if initCap > 64 {
		initCap = 64
	}
	out := make([]ColdPointerMeta, 0, initCap)
	var curScopeL4 [16]byte
	var curHash coldqueue.PointerHash
	hasCur := false
	resolvedCur := false

	for ; ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPtrKeyLen || pk[0] != coldIdxPrefixPtr {
			return nil, false, fmt.Errorf("%w: unexpected pointer meta key length %d", ErrColdIndexCorrupt, len(pk))
		}
		var scopeL4 [16]byte
		var ptrHash coldqueue.PointerHash
		copy(scopeL4[:], pk[1:17])
		copy(ptrHash[:], pk[17:33])
		if opts.HasCursor {
			if c := bytes.Compare(scopeL4[:], opts.CursorAfterScopeL4[:]); c < 0 || (c == 0 && ptrHash.Compare(opts.CursorAfterPointerHash) <= 0) {
				continue
			}
		}
		if !hasCur || scopeL4 != curScopeL4 || ptrHash != curHash {
			curScopeL4 = scopeL4
			curHash = ptrHash
			hasCur = true
			resolvedCur = false
		}
		if resolvedCur {
			continue
		}
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return nil, false, valErr
		}
		meta, decErr := decodeColdIdxPtrVal(ptrHash, ep, val)
		if decErr != nil {
			return nil, false, decErr
		}
		resolvedCur = true
		if meta.deleted {
			continue
		}
		if hashIt == nil {
			hashIt, err = snap.NewIter(&coldIdxIterOptions)
			if err != nil {
				return nil, false, err
			}
		}
		ptrKey, hasHash, hErr := resolvePebblePointerKeyWithIter(hashIt, &hashSeek, ptrHash, maxValidEpoch, aborted)
		if hErr != nil {
			return nil, false, hErr
		}
		if !hasHash {
			return nil, false, fmt.Errorf("%w: live pointer meta %x missing 'h' record", ErrColdIndexCorrupt, ptrHash)
		}
		if ptrKey.Scope.L4 != scopeL4 || ptrKey.PointerHash() != ptrHash {
			return nil, false, fmt.Errorf("%w: pointer meta %x mismatched 'h' record", ErrColdIndexCorrupt, ptrHash)
		}
		if opts.ScopeLevel != 0 && !pointerMatchesScopePath(ptrKey, opts.ScopeFilter, opts.ScopeLevel) {
			continue
		}
		if len(out) == opts.Limit {
			if err := it.Error(); err != nil {
				return nil, false, err
			}
			return out, true, nil
		}
		meta.Pointer = ptrKey
		out = append(out, meta)
	}
	if err := it.Error(); err != nil {
		return nil, false, err
	}
	if len(out) == 0 {
		return nil, false, nil
	}
	return out, false, nil
}

// ScanShallowFIFO returns up to opts.Limit live shallow cold FIFO items in
// strict (AtMS ASC, ItemIDHash ASC) order for (opts.PointerHash, opts.Lane).
func (p *PebbleColdIndex) ScanShallowFIFO(opts ShallowFIFOScanOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ShallowFIFOItem, error) {
	if err := validateShallowFIFOScanOptions(&opts); err != nil {
		return nil, err
	}
	if opts.HasFromMS && opts.HasUntilMS && opts.FromMS > opts.UntilMS {
		return nil, nil
	}

	db, err := p.enterReadIO()
	if err != nil {
		return nil, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return nil, nil
	}

	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return nil, err
	}
	defer func() { _ = it.Close() }()

	var seekBuf [1 + 16 + 1 + 8]byte
	seekBuf[0] = coldIdxPrefixQueue
	copy(seekBuf[1:17], opts.PointerHash[:])
	seekBuf[17] = byte(opts.Lane)
	seekKey := seekBuf[:18]
	if opts.HasFromMS {
		encodeOrderInt64(seekBuf[18:26], opts.FromMS)
		seekKey = seekBuf[:26]
	}

	initCap := opts.Limit
	if initCap > 64 {
		initCap = 64
	}
	out := make([]ShallowFIFOItem, 0, initCap)
	var curSlot [24]byte // orderInt64(AtMS)(8) + ItemKey(16)
	hasCur := false
	acceptedCur := false
	deletedAllCur := false
	var maxDeletedMutCur uint64

	for ok := it.SeekPrefixGE(seekKey); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxQueueKeyLen || pk[0] != coldIdxPrefixQueue || !bytes.Equal(pk[1:17], opts.PointerHash[:]) {
			return nil, fmt.Errorf("%w: unexpected shallow FIFO key length %d", ErrColdIndexCorrupt, len(pk))
		}
		if coldqueue.LaneID(pk[17]) != opts.Lane {
			break
		}
		atMS := decodeOrderInt64(pk[18:26])
		if opts.HasUntilMS && atMS > opts.UntilMS {
			break
		}
		if opts.HasFromMS && atMS < opts.FromMS {
			continue
		}
		if !hasCur || !bytes.Equal(pk[18:42], curSlot[:]) {
			copy(curSlot[:], pk[18:42])
			hasCur = true
			acceptedCur = false
			deletedAllCur = false
			maxDeletedMutCur = 0
		}
		if acceptedCur || deletedAllCur {
			continue
		}
		ep := ^binary.BigEndian.Uint64(pk[42:50])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return nil, valErr
		}
		var itemKey queue.ItemKey
		copy(itemKey[:], pk[26:42])
		qItem, delMaxMut, isDel, decErr := decodeColdIdxQueueVal(opts.PointerHash, opts.Lane, atMS, itemKey, ep, val)
		if decErr != nil {
			return nil, decErr
		}
		if isDel {
			if delMaxMut == 0 {
				deletedAllCur = true
			} else if delMaxMut > maxDeletedMutCur {
				maxDeletedMutCur = delMaxMut
			}
			continue
		}
		effMut := effectiveColdItemMutLSN(qItem.Item.EnqueueLSN, qItem.Item.LastMutLSN)
		if maxDeletedMutCur > 0 && effMut <= maxDeletedMutCur {
			continue
		}
		out = append(out, qItem)
		acceptedCur = true
		if len(out) >= opts.Limit {
			break
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return out, nil
}

const (
	coldIdxPrefixCutBinding   byte = 'b'
	coldIdxCutBindingKeyLen        = 1 + 8 // 'b'(1) + ^CutEpoch(8, BE)
	coldIdxCutBindingValLenV1      = 32    // CheckpointLSN(8) + EvictedPtrs(8) + EvictedItems(8) + EvictedWheel(8)
	coldIdxCutBindingValLenV2      = 48    // + ShallowFIFOPtrs(8) + ShallowFIFOItems(8)
	coldIdxCutBindingValLen        = 64    // + CutID(16)
)

func encodeColdIdxCutBindingKey(dst *[coldIdxCutBindingKeyLen]byte, cutEpoch uint64) {
	dst[0] = coldIdxPrefixCutBinding
	binary.BigEndian.PutUint64(dst[1:9], ^cutEpoch)
}

func encodeColdIdxCutBindingVal(dst *[coldIdxCutBindingValLen]byte, b ColdCheckpointCutBinding) {
	binary.LittleEndian.PutUint64(dst[0:8], b.CheckpointLSN)
	binary.LittleEndian.PutUint64(dst[8:16], uint64(b.EvictedPtrCount))
	binary.LittleEndian.PutUint64(dst[16:24], uint64(b.EvictedItemCount))
	binary.LittleEndian.PutUint64(dst[24:32], uint64(b.EvictedWheelCount))
	binary.LittleEndian.PutUint64(dst[32:40], uint64(b.ShallowFIFOPtrCount))
	binary.LittleEndian.PutUint64(dst[40:48], uint64(b.ShallowFIFOItemCount))
	copy(dst[48:64], b.CutID[:])
}

func decodeColdIdxCutBindingVal(cutEpoch uint64, val []byte) (ColdCheckpointCutBinding, error) {
	if len(val) != coldIdxCutBindingValLen && len(val) != coldIdxCutBindingValLenV2 && len(val) != coldIdxCutBindingValLenV1 {
		return ColdCheckpointCutBinding{}, fmt.Errorf("%w: checkpoint cut binding length %d", ErrColdIndexCorrupt, len(val))
	}
	b := ColdCheckpointCutBinding{
		CutEpoch:          cutEpoch,
		CheckpointLSN:     binary.LittleEndian.Uint64(val[0:8]),
		EvictedPtrCount:   int64(binary.LittleEndian.Uint64(val[8:16])),
		EvictedItemCount:  int64(binary.LittleEndian.Uint64(val[16:24])),
		EvictedWheelCount: int64(binary.LittleEndian.Uint64(val[24:32])),
	}
	if len(val) >= coldIdxCutBindingValLenV2 {
		b.ShallowFIFOPtrCount = int64(binary.LittleEndian.Uint64(val[32:40]))
		b.ShallowFIFOItemCount = int64(binary.LittleEndian.Uint64(val[40:48]))
	}
	if len(val) == coldIdxCutBindingValLen {
		copy(b.CutID[:], val[48:64])
	}
	if b.EvictedPtrCount < 0 || b.EvictedItemCount < 0 || b.EvictedWheelCount < 0 || b.EvictedWheelCount > b.EvictedItemCount ||
		b.ShallowFIFOPtrCount < 0 || b.ShallowFIFOItemCount < 0 {
		return ColdCheckpointCutBinding{}, fmt.Errorf("%w: invalid checkpoint cut binding counts", ErrColdIndexCorrupt)
	}
	return b, nil
}

// RecordCheckpointCut durably records a 'b' cut binding key and advances
// committedEpoch to at least binding.CutEpoch in one atomic batch (made durable
// by the subsequent Flush).
func (p *PebbleColdIndex) RecordCheckpointCut(binding ColdCheckpointCutBinding) error {
	if binding.CutEpoch == 0 || binding.EvictedPtrCount < 0 || binding.EvictedItemCount < 0 || binding.EvictedWheelCount < 0 ||
		binding.EvictedWheelCount > binding.EvictedItemCount ||
		binding.ShallowFIFOPtrCount < 0 || binding.ShallowFIFOItemCount < 0 {
		return fmt.Errorf("statestore/queue: invalid cold index checkpoint cut binding: %w", ErrColdIndexInvalidArg)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}

	var k [coldIdxCutBindingKeyLen]byte
	var v [coldIdxCutBindingValLen]byte
	encodeColdIdxCutBindingKey(&k, binding.CutEpoch)
	encodeColdIdxCutBindingVal(&v, binding)

	p.batch.Reset()
	if err := p.batch.Set(k[:], v[:], nil); err != nil {
		p.batch.Reset()
		return err
	}
	newCommitted := p.committedEpoch
	if binding.CutEpoch > newCommitted {
		newCommitted = binding.CutEpoch
	}
	if newCommitted != p.committedEpoch {
		var metaBuf [coldIdxMetaValLenV2]byte
		metaVal := encodeColdIdxMeta(&metaBuf, p.maxWrittenEpoch, newCommitted, p.formatVersion, p.scrubSealedEpoch)
		if err := p.batch.Set(coldIdxMetaKey, metaVal, nil); err != nil {
			p.batch.Reset()
			return err
		}
	}
	if err := p.db.Apply(p.batch, pebble.NoSync); err != nil {
		p.batch.Reset()
		return err
	}
	p.batch.Reset()
	p.committedEpoch = newCommitted
	p.writeSeq++
	return nil
}

// GetCheckpointCut returns the durable cut binding recorded for cutEpoch.
func (p *PebbleColdIndex) GetCheckpointCut(cutEpoch uint64) (ColdCheckpointCutBinding, bool, error) {
	if cutEpoch == 0 {
		return ColdCheckpointCutBinding{}, false, nil
	}
	db, err := p.enterReadIO()
	if err != nil {
		return ColdCheckpointCutBinding{}, false, err
	}
	defer p.leaveReadIO()

	var k [coldIdxCutBindingKeyLen]byte
	encodeColdIdxCutBindingKey(&k, cutEpoch)
	val, closer, getErr := db.Get(k[:])
	if errors.Is(getErr, pebble.ErrNotFound) {
		return ColdCheckpointCutBinding{}, false, nil
	}
	if getErr != nil {
		return ColdCheckpointCutBinding{}, false, getErr
	}
	binding, decErr := decodeColdIdxCutBindingVal(cutEpoch, val)
	_ = closer.Close()
	if decErr != nil {
		return ColdCheckpointCutBinding{}, false, decErr
	}
	return binding, true, nil
}
