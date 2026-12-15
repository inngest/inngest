package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

func encodeColdIdxRunKey(dst *[coldIdxRunKeyLen]byte, groupID [16]byte, spillEpoch uint64) {
	dst[0] = coldIdxPrefixRun
	copy(dst[1:17], groupID[:])
	binary.BigEndian.PutUint64(dst[17:25], ^spillEpoch)
}

func encodeColdIdxSingletonLockKey(dst *[coldIdxSingletonLockKeyLen]byte, scopeL4, keyHash [16]byte, spillEpoch uint64) {
	dst[0] = coldIdxPrefixSingletonLock
	copy(dst[1:17], scopeL4[:])
	copy(dst[17:33], keyHash[:])
	binary.BigEndian.PutUint64(dst[33:41], ^spillEpoch)
}

func encodeColdIdxRunItemKey(dst *[coldIdxRunItemKeyLen]byte, itemKey queue.ItemKey, spillEpoch uint64) {
	dst[0] = coldIdxPrefixRunItem
	copy(dst[1:17], itemKey[:])
	binary.BigEndian.PutUint64(dst[17:25], ^spillEpoch)
}

func encodeColdIdxRunPtrKey(dst *[coldIdxRunPtrKeyLen]byte, ptrHash coldqueue.PointerHash, groupID [16]byte, spillEpoch uint64) {
	dst[0] = coldIdxPrefixRunPtr
	copy(dst[1:17], ptrHash[:])
	copy(dst[17:33], groupID[:])
	binary.BigEndian.PutUint64(dst[33:41], ^spillEpoch)
}

func encodeColdIdxRunScopeTSKey(dst *[coldIdxRunScopeTSKeyLen]byte, scopeL4 [16]byte, groupTS int64, groupID [16]byte, spillEpoch uint64) {
	dst[0] = coldIdxPrefixRunScopeTS
	copy(dst[1:17], scopeL4[:])
	encodeOrderInt64(dst[17:25], groupTS)
	copy(dst[25:41], groupID[:])
	binary.BigEndian.PutUint64(dst[41:49], ^spillEpoch)
}

func encodeColdIdxPendingFinKey(dst *[coldIdxPendingFinKeyLen]byte, enqueueLSN uint64, groupID [16]byte, spillEpoch uint64) {
	dst[0] = coldIdxPrefixPendingFin
	binary.BigEndian.PutUint64(dst[1:9], enqueueLSN)
	copy(dst[9:25], groupID[:])
	binary.BigEndian.PutUint64(dst[25:33], ^spillEpoch)
}

func encodeColdIdxPendingFinItemKey(dst *[coldIdxPendingFinItemKeyLen]byte, itemKey queue.ItemKey, spillEpoch uint64) {
	dst[0] = coldIdxPrefixPendingFinItem
	copy(dst[1:17], itemKey[:])
	binary.BigEndian.PutUint64(dst[17:25], ^spillEpoch)
}

func encodeColdIdxPendingFinScopeKey(dst *[coldIdxPendingFinScopeKeyLen]byte, scopeL4 [16]byte, atMS int64, itemKey queue.ItemKey, enqueueLSN uint64, spillEpoch uint64) {
	dst[0] = coldIdxPrefixPendingFinScope
	copy(dst[1:17], scopeL4[:])
	encodeOrderInt64(dst[17:25], atMS)
	copy(dst[25:41], itemKey[:])
	binary.BigEndian.PutUint64(dst[41:49], enqueueLSN)
	binary.BigEndian.PutUint64(dst[49:57], ^spillEpoch)
}

func encodeColdIdxRunVal(dst []byte, r *ColdRunMeta, deleted bool) []byte {
	if deleted {
		if cap(dst) < 1 {
			dst = make([]byte, 1)
		} else {
			dst = dst[:1]
		}
		dst[0] = coldIdxRunFlagDeleted
		return dst
	}
	need := coldIdxRunValHeaderLen + len(r.Items)*coldIdxRunValItemLen
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	var flags uint8
	if r.FinalizeOnEmpty {
		flags |= coldIdxRunFlagFinalizeOnEmpty
	}
	if r.Finalizing {
		flags |= coldIdxRunFlagFinalizing
	}
	if r.PendingFinalize {
		flags |= coldIdxRunFlagPendingFinalize
	}
	if r.HasSingleton {
		flags |= coldIdxRunFlagHasSingleton
	}
	if r.SawEnqueueWhileFinalizing {
		flags |= coldIdxRunFlagSawEnqueueWhileFinalizing
	}
	dst[0] = flags
	dst[1] = coldIdxRunValVersion
	copy(dst[2:18], r.Scope.L1[:])
	copy(dst[18:34], r.Scope.L2[:])
	copy(dst[34:50], r.Scope.L3[:])
	copy(dst[50:66], r.Scope.L4[:])
	copy(dst[66:82], r.SingletonKey[:])
	binary.LittleEndian.PutUint64(dst[82:90], r.PendingFinLSN)
	binary.LittleEndian.PutUint32(dst[90:94], r.NormalJobs)
	binary.LittleEndian.PutUint32(dst[94:98], uint32(len(r.Items)))
	off := coldIdxRunValHeaderLen
	for i := range r.Items {
		copy(dst[off:off+16], r.Items[i].ItemIDHash[:])
		copy(dst[off+16:off+32], r.Items[i].PointerHash[:])
		off += coldIdxRunValItemLen
	}
	return dst
}

func decodeColdIdxRunVal(groupID [16]byte, spillEpoch uint64, v []byte) (ColdRunMeta, bool, error) {
	if len(v) == 1 {
		if v[0] != coldIdxRunFlagDeleted {
			return ColdRunMeta{}, false, fmt.Errorf("%w: run delete marker flags 0x%02x", ErrColdIndexCorrupt, v[0])
		}
		return ColdRunMeta{}, true, nil
	}
	if len(v) < coldIdxRunValHeaderLen {
		return ColdRunMeta{}, false, fmt.Errorf("%w: run value length %d", ErrColdIndexCorrupt, len(v))
	}
	flags := v[0]
	if (flags & ^coldIdxRunLiveFlagsMask) != 0 {
		return ColdRunMeta{}, false, fmt.Errorf("%w: run live flags 0x%02x", ErrColdIndexCorrupt, flags)
	}
	if v[1] != coldIdxRunValVersion {
		return ColdRunMeta{}, false, fmt.Errorf("%w: unsupported run value version %d", ErrColdIndexCorrupt, v[1])
	}
	normalJobs := binary.LittleEndian.Uint32(v[90:94])
	itemCountU := binary.LittleEndian.Uint32(v[94:98])
	if itemCountU > MaxEvictableRunItems {
		return ColdRunMeta{}, false, fmt.Errorf("%w: run item count %d exceeds max %d", ErrColdIndexCorrupt, itemCountU, MaxEvictableRunItems)
	}
	itemCount := int(itemCountU)
	wantLen := coldIdxRunValHeaderLen + itemCount*coldIdxRunValItemLen
	if len(v) != wantLen {
		return ColdRunMeta{}, false, fmt.Errorf("%w: run value length %d != %d", ErrColdIndexCorrupt, len(v), wantLen)
	}

	var meta ColdRunMeta
	meta.GroupID = groupID
	copy(meta.Scope.L1[:], v[2:18])
	copy(meta.Scope.L2[:], v[18:34])
	copy(meta.Scope.L3[:], v[34:50])
	copy(meta.Scope.L4[:], v[50:66])
	copy(meta.SingletonKey[:], v[66:82])
	meta.FinalizeOnEmpty = (flags & coldIdxRunFlagFinalizeOnEmpty) != 0
	meta.Finalizing = (flags & coldIdxRunFlagFinalizing) != 0
	meta.PendingFinalize = (flags & coldIdxRunFlagPendingFinalize) != 0
	meta.HasSingleton = (flags & coldIdxRunFlagHasSingleton) != 0
	meta.SawEnqueueWhileFinalizing = (flags & coldIdxRunFlagSawEnqueueWhileFinalizing) != 0
	meta.PendingFinLSN = binary.LittleEndian.Uint64(v[82:90])
	meta.NormalJobs = normalJobs
	meta.SpillEpoch = spillEpoch

	if itemCount > 0 {
		meta.Items = make([]ColdRunItem, itemCount)
		off := coldIdxRunValHeaderLen
		for i := range itemCount {
			copy(meta.Items[i].ItemIDHash[:], v[off:off+16])
			copy(meta.Items[i].PointerHash[:], v[off+16:off+32])
			if i > 0 && meta.Items[i-1].ItemIDHash.Compare(meta.Items[i].ItemIDHash) >= 0 {
				return ColdRunMeta{}, false, fmt.Errorf("%w: run items not in strictly ascending ItemIDHash order", ErrColdIndexCorrupt)
			}
			off += coldIdxRunValItemLen
		}
	}

	if _, err := validateColdRunMeta(&meta, ErrColdIndexCorrupt); err != nil {
		return ColdRunMeta{}, false, err
	}
	return meta, false, nil
}

func encodeColdIdxOwnerVal(dst *[coldIdxSingletonLockLiveValLen]byte, groupID [16]byte, deleted bool) []byte {
	if deleted {
		dst[0] = coldIdxFlagDeleted
		return dst[:1]
	}
	dst[0] = 0
	copy(dst[1:17], groupID[:])
	return dst[:coldIdxSingletonLockLiveValLen]
}

func decodeColdIdxOwnerVal(v []byte) (groupID [16]byte, deleted bool, err error) {
	if len(v) == 1 {
		if v[0] != coldIdxFlagDeleted {
			return [16]byte{}, false, fmt.Errorf("%w: owner delete marker flags 0x%02x", ErrColdIndexCorrupt, v[0])
		}
		return [16]byte{}, true, nil
	}
	if len(v) != coldIdxSingletonLockLiveValLen || v[0] != 0 {
		return [16]byte{}, false, fmt.Errorf("%w: owner value length %d", ErrColdIndexCorrupt, len(v))
	}
	copy(groupID[:], v[1:17])
	var zero16 [16]byte
	if groupID == zero16 {
		return [16]byte{}, false, fmt.Errorf("%w: owner GroupID must be non-zero", ErrColdIndexCorrupt)
	}
	return groupID, false, nil
}

func encodeColdIdxPresenceVal(dst *[1]byte, deleted bool) []byte {
	if deleted {
		dst[0] = coldIdxFlagDeleted
	} else {
		dst[0] = 0
	}
	return dst[:1]
}

func decodeColdIdxPresenceVal(v []byte) (deleted bool, err error) {
	if len(v) != 1 {
		return false, fmt.Errorf("%w: presence value length %d", ErrColdIndexCorrupt, len(v))
	}
	switch v[0] {
	case 0:
		return false, nil
	case coldIdxFlagDeleted:
		return true, nil
	default:
		return false, fmt.Errorf("%w: presence value flags 0x%02x", ErrColdIndexCorrupt, v[0])
	}
}

func encodeColdIdxPendingFinVal(dst *[coldIdxPendingFinLiveValLen]byte, pf *ColdPendingFinalize, deleted bool) []byte {
	if deleted {
		dst[0] = coldIdxFlagDeleted
		return dst[:1]
	}
	dst[0] = 0
	copy(dst[1:17], pf.Scope.L1[:])
	copy(dst[17:33], pf.Scope.L2[:])
	copy(dst[33:49], pf.Scope.L3[:])
	copy(dst[49:65], pf.Scope.L4[:])
	binary.LittleEndian.PutUint64(dst[65:73], uint64(pf.AtMS))
	return dst[:coldIdxPendingFinLiveValLen]
}

func decodeColdIdxPendingFinVal(enqueueLSN uint64, groupID [16]byte, spillEpoch uint64, v []byte) (ColdPendingFinalize, bool, error) {
	if len(v) == 1 {
		if v[0] != coldIdxFlagDeleted {
			return ColdPendingFinalize{}, false, fmt.Errorf("%w: pending finalize delete marker flags 0x%02x", ErrColdIndexCorrupt, v[0])
		}
		return ColdPendingFinalize{}, true, nil
	}
	if len(v) != coldIdxPendingFinLiveValLen || v[0] != 0 {
		return ColdPendingFinalize{}, false, fmt.Errorf("%w: pending finalize value length %d", ErrColdIndexCorrupt, len(v))
	}
	var pf ColdPendingFinalize
	pf.EnqueueLSN = enqueueLSN
	pf.GroupID = groupID
	copy(pf.Scope.L1[:], v[1:17])
	copy(pf.Scope.L2[:], v[17:33])
	copy(pf.Scope.L3[:], v[33:49])
	copy(pf.Scope.L4[:], v[49:65])
	pf.AtMS = int64(binary.LittleEndian.Uint64(v[65:73]))
	pf.SpillEpoch = spillEpoch
	if err := validateColdPendingFinalize(&pf, ErrColdIndexCorrupt); err != nil {
		return ColdPendingFinalize{}, false, err
	}
	return pf, false, nil
}

func encodeColdIdxPendingFinItemVal(dst *[coldIdxPendingFinItemLiveValLen]byte, pf *ColdPendingFinalize, deleted bool) []byte {
	if deleted {
		dst[0] = coldIdxFlagDeleted
		return dst[:1]
	}
	dst[0] = 0
	copy(dst[1:17], pf.GroupID[:])
	binary.LittleEndian.PutUint64(dst[17:25], pf.EnqueueLSN)
	copy(dst[25:41], pf.Scope.L1[:])
	copy(dst[41:57], pf.Scope.L2[:])
	copy(dst[57:73], pf.Scope.L3[:])
	copy(dst[73:89], pf.Scope.L4[:])
	binary.LittleEndian.PutUint64(dst[89:97], uint64(pf.AtMS))
	return dst[:coldIdxPendingFinItemLiveValLen]
}

func decodeColdIdxPendingFinItemVal(itemKey queue.ItemKey, spillEpoch uint64, v []byte) (ColdPendingFinalize, bool, error) {
	if len(v) == 1 {
		if v[0] != coldIdxFlagDeleted {
			return ColdPendingFinalize{}, false, fmt.Errorf("%w: pending finalize item delete marker flags 0x%02x", ErrColdIndexCorrupt, v[0])
		}
		return ColdPendingFinalize{}, true, nil
	}
	if len(v) != coldIdxPendingFinItemLiveValLen || v[0] != 0 {
		return ColdPendingFinalize{}, false, fmt.Errorf("%w: pending finalize item value length %d", ErrColdIndexCorrupt, len(v))
	}
	var pf ColdPendingFinalize
	copy(pf.GroupID[:], v[1:17])
	pf.EnqueueLSN = binary.LittleEndian.Uint64(v[17:25])
	copy(pf.Scope.L1[:], v[25:41])
	copy(pf.Scope.L2[:], v[41:57])
	copy(pf.Scope.L3[:], v[57:73])
	copy(pf.Scope.L4[:], v[73:89])
	pf.AtMS = int64(binary.LittleEndian.Uint64(v[89:97]))
	pf.SpillEpoch = spillEpoch
	if err := validateColdPendingFinalize(&pf, ErrColdIndexCorrupt); err != nil {
		return ColdPendingFinalize{}, false, err
	}
	if queue.FinalizeItemKey(pf.GroupID) != itemKey {
		return ColdPendingFinalize{}, false, fmt.Errorf("%w: pending finalize item key mismatch", ErrColdIndexCorrupt)
	}
	return pf, false, nil
}

func resolvePebbleRunWithIter(it *pebble.Iterator, seekKey *[coldIdxRunKeyLen]byte, groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdRunMeta, bool, error) {
	encodeColdIdxRunKey(seekKey, groupID, maxValidEpoch)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunKeyLen || pk[0] != coldIdxPrefixRun || !bytes.Equal(pk[1:17], groupID[:]) {
			return ColdRunMeta{}, false, fmt.Errorf("%w: unexpected run key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdRunMeta{}, false, valErr
		}
		meta, isDel, decErr := decodeColdIdxRunVal(groupID, ep, val)
		if decErr != nil {
			return ColdRunMeta{}, false, decErr
		}
		if isDel {
			return ColdRunMeta{}, false, nil
		}
		if err := it.Error(); err != nil {
			return ColdRunMeta{}, false, err
		}
		return meta, true, nil
	}
	if err := it.Error(); err != nil {
		return ColdRunMeta{}, false, err
	}
	return ColdRunMeta{}, false, nil
}

func resolvePebbleSingletonLockWithIter(it *pebble.Iterator, seekKey *[coldIdxSingletonLockKeyLen]byte, scopeL4, keyHash [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	encodeColdIdxSingletonLockKey(seekKey, scopeL4, keyHash, maxValidEpoch)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxSingletonLockKeyLen || pk[0] != coldIdxPrefixSingletonLock ||
			!bytes.Equal(pk[1:17], scopeL4[:]) || !bytes.Equal(pk[17:33], keyHash[:]) {
			return [16]byte{}, false, fmt.Errorf("%w: unexpected singleton lock key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return [16]byte{}, false, valErr
		}
		gid, isDel, decErr := decodeColdIdxOwnerVal(val)
		if decErr != nil {
			return [16]byte{}, false, decErr
		}
		if isDel {
			return [16]byte{}, false, nil
		}
		if err := it.Error(); err != nil {
			return [16]byte{}, false, err
		}
		return gid, true, nil
	}
	if err := it.Error(); err != nil {
		return [16]byte{}, false, err
	}
	return [16]byte{}, false, nil
}

func resolvePebbleRunByItemWithIter(it *pebble.Iterator, seekKey *[coldIdxRunItemKeyLen]byte, itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	encodeColdIdxRunItemKey(seekKey, itemKey, maxValidEpoch)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunItemKeyLen || pk[0] != coldIdxPrefixRunItem || !bytes.Equal(pk[1:17], itemKey[:]) {
			return [16]byte{}, false, fmt.Errorf("%w: unexpected run item key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return [16]byte{}, false, valErr
		}
		gid, isDel, decErr := decodeColdIdxOwnerVal(val)
		if decErr != nil {
			return [16]byte{}, false, decErr
		}
		if isDel {
			return [16]byte{}, false, nil
		}
		if err := it.Error(); err != nil {
			return [16]byte{}, false, err
		}
		return gid, true, nil
	}
	if err := it.Error(); err != nil {
		return [16]byte{}, false, err
	}
	return [16]byte{}, false, nil
}

func resolvePebblePendingFinWithIter(it *pebble.Iterator, seekKey *[coldIdxPendingFinKeyLen]byte, enqueueLSN uint64, groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	encodeColdIdxPendingFinKey(seekKey, enqueueLSN, groupID, maxValidEpoch)
	for ok := it.SeekGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPendingFinKeyLen || pk[0] != coldIdxPrefixPendingFin {
			return ColdPendingFinalize{}, false, fmt.Errorf("%w: unexpected pending finalize key length %d", ErrColdIndexCorrupt, len(pk))
		}
		if !bytes.Equal(pk[1:25], seekKey[1:25]) {
			break
		}
		ep := ^binary.BigEndian.Uint64(pk[25:33])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdPendingFinalize{}, false, valErr
		}
		pf, isDel, decErr := decodeColdIdxPendingFinVal(enqueueLSN, groupID, ep, val)
		if decErr != nil {
			return ColdPendingFinalize{}, false, decErr
		}
		if isDel {
			return ColdPendingFinalize{}, false, nil
		}
		if err := it.Error(); err != nil {
			return ColdPendingFinalize{}, false, err
		}
		return pf, true, nil
	}
	if err := it.Error(); err != nil {
		return ColdPendingFinalize{}, false, err
	}
	return ColdPendingFinalize{}, false, nil
}

func resolvePebblePendingFinByItemKeyWithIter(it *pebble.Iterator, seekKey *[coldIdxPendingFinItemKeyLen]byte, itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	encodeColdIdxPendingFinItemKey(seekKey, itemKey, maxValidEpoch)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPendingFinItemKeyLen || pk[0] != coldIdxPrefixPendingFinItem || !bytes.Equal(pk[1:17], itemKey[:]) {
			return ColdPendingFinalize{}, false, fmt.Errorf("%w: unexpected pending finalize item key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdPendingFinalize{}, false, valErr
		}
		pf, isDel, decErr := decodeColdIdxPendingFinItemVal(itemKey, ep, val)
		if decErr != nil {
			return ColdPendingFinalize{}, false, decErr
		}
		if isDel {
			return ColdPendingFinalize{}, false, nil
		}
		if err := it.Error(); err != nil {
			return ColdPendingFinalize{}, false, err
		}
		return pf, true, nil
	}
	if err := it.Error(); err != nil {
		return ColdPendingFinalize{}, false, err
	}
	return ColdPendingFinalize{}, false, nil
}

func hasPebbleInterveningRunWithIter(it *pebble.Iterator, seekKey *[coldIdxRunKeyLen]byte, groupID [16]byte, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
	if beforeEpoch <= afterEpoch+1 {
		return false, nil
	}
	encodeColdIdxRunKey(seekKey, groupID, beforeEpoch-1)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunKeyLen || pk[0] != coldIdxPrefixRun || !bytes.Equal(pk[1:17], groupID[:]) {
			return false, fmt.Errorf("%w: unexpected run key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if ep <= afterEpoch {
			break
		}
		if !IsEpochAborted(ep, aborted) {
			return true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	return false, nil
}

func hasPebbleInterveningLockWithIter(it *pebble.Iterator, seekKey *[coldIdxSingletonLockKeyLen]byte, key ColdSingletonLockKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
	if beforeEpoch <= afterEpoch+1 {
		return false, nil
	}
	encodeColdIdxSingletonLockKey(seekKey, key.ScopeL4, key.KeyHash, beforeEpoch-1)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxSingletonLockKeyLen || pk[0] != coldIdxPrefixSingletonLock ||
			!bytes.Equal(pk[1:17], key.ScopeL4[:]) || !bytes.Equal(pk[17:33], key.KeyHash[:]) {
			return false, fmt.Errorf("%w: unexpected singleton lock key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if ep <= afterEpoch {
			break
		}
		if !IsEpochAborted(ep, aborted) {
			return true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	return false, nil
}

func hasPebbleInterveningItemWithIter(it *pebble.Iterator, seekKey *[coldIdxRunItemKeyLen]byte, itemKey queue.ItemKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
	if beforeEpoch <= afterEpoch+1 {
		return false, nil
	}
	encodeColdIdxRunItemKey(seekKey, itemKey, beforeEpoch-1)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunItemKeyLen || pk[0] != coldIdxPrefixRunItem || !bytes.Equal(pk[1:17], itemKey[:]) {
			return false, fmt.Errorf("%w: unexpected run item key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if ep <= afterEpoch {
			break
		}
		if !IsEpochAborted(ep, aborted) {
			return true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	return false, nil
}

func hasPebbleInterveningPtrWithIter(it *pebble.Iterator, seekKey *[coldIdxRunPtrKeyLen]byte, key ColdRunPtrKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
	if beforeEpoch <= afterEpoch+1 {
		return false, nil
	}
	encodeColdIdxRunPtrKey(seekKey, key.PointerHash, key.GroupID, beforeEpoch-1)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunPtrKeyLen || pk[0] != coldIdxPrefixRunPtr || !bytes.Equal(pk[1:17], key.PointerHash[:]) {
			return false, fmt.Errorf("%w: unexpected run pointer key length %d", ErrColdIndexCorrupt, len(pk))
		}
		if !bytes.Equal(pk[17:33], key.GroupID[:]) {
			break
		}
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if ep <= afterEpoch {
			break
		}
		if !IsEpochAborted(ep, aborted) {
			return true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	return false, nil
}

func hasPebbleInterveningScopeTSWithIter(it *pebble.Iterator, seekKey *[coldIdxRunScopeTSKeyLen]byte, key ColdRunScopeTSKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
	if beforeEpoch <= afterEpoch+1 {
		return false, nil
	}
	encodeColdIdxRunScopeTSKey(seekKey, key.ScopeL4, key.GroupTS, key.GroupID, beforeEpoch-1)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunScopeTSKeyLen || pk[0] != coldIdxPrefixRunScopeTS || !bytes.Equal(pk[1:17], key.ScopeL4[:]) {
			return false, fmt.Errorf("%w: unexpected run scope-ts key length %d", ErrColdIndexCorrupt, len(pk))
		}
		if !bytes.Equal(pk[17:41], seekKey[17:41]) {
			break
		}
		ep := ^binary.BigEndian.Uint64(pk[41:49])
		if ep <= afterEpoch {
			break
		}
		if !IsEpochAborted(ep, aborted) {
			return true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	return false, nil
}

func hasPebbleInterveningFinWithIter(it *pebble.Iterator, seekKey *[coldIdxPendingFinKeyLen]byte, key coldPendingFinSlotKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
	if beforeEpoch <= afterEpoch+1 {
		return false, nil
	}
	encodeColdIdxPendingFinKey(seekKey, key.EnqueueLSN, key.GroupID, beforeEpoch-1)
	for ok := it.SeekGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPendingFinKeyLen || pk[0] != coldIdxPrefixPendingFin {
			return false, fmt.Errorf("%w: unexpected pending finalize key length %d", ErrColdIndexCorrupt, len(pk))
		}
		if !bytes.Equal(pk[1:25], seekKey[1:25]) {
			break
		}
		ep := ^binary.BigEndian.Uint64(pk[25:33])
		if ep <= afterEpoch {
			break
		}
		if !IsEpochAborted(ep, aborted) {
			return true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	return false, nil
}

func hasPebbleInterveningFinItemWithIter(it *pebble.Iterator, seekKey *[coldIdxPendingFinItemKeyLen]byte, itemKey queue.ItemKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
	if beforeEpoch <= afterEpoch+1 {
		return false, nil
	}
	encodeColdIdxPendingFinItemKey(seekKey, itemKey, beforeEpoch-1)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPendingFinItemKeyLen || pk[0] != coldIdxPrefixPendingFinItem || !bytes.Equal(pk[1:17], itemKey[:]) {
			return false, fmt.Errorf("%w: unexpected pending finalize item key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if ep <= afterEpoch {
			break
		}
		if !IsEpochAborted(ep, aborted) {
			return true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	return false, nil
}

func hasPebbleInterveningFinScopeWithIter(it *pebble.Iterator, seekKey *[coldIdxPendingFinScopeKeyLen]byte, key coldPendingFinScopeKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
	if beforeEpoch <= afterEpoch+1 {
		return false, nil
	}
	encodeColdIdxPendingFinScopeKey(seekKey, key.ScopeL4, key.AtMS, key.ItemIDHash, key.EnqueueLSN, beforeEpoch-1)
	for ok := it.SeekPrefixGE(seekKey[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPendingFinScopeKeyLen || pk[0] != coldIdxPrefixPendingFinScope || !bytes.Equal(pk[1:17], key.ScopeL4[:]) {
			return false, fmt.Errorf("%w: unexpected pending finalize scope key length %d", ErrColdIndexCorrupt, len(pk))
		}
		if !bytes.Equal(pk[17:49], seekKey[17:49]) {
			break
		}
		ep := ^binary.BigEndian.Uint64(pk[49:57])
		if ep <= afterEpoch {
			break
		}
		if !IsEpochAborted(ep, aborted) {
			return true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, err
	}
	return false, nil
}

func (p *PebbleColdIndex) checkKeyAbsentLocked(key []byte, spillEpoch uint64) error {
	_, closer, err := p.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = closer.Close()
	return fmt.Errorf("statestore/queue: duplicate write to run/pending-finalize key prefix %q at epoch %d: %w", key[0], spillEpoch, ErrColdIndexInvalidArg)
}

// stageRunBatchLocked validates, fences against RunView, checks same-epoch DB
// collisions, and stages all 't'/'l'/'u'/'v'/'w'/'f'/'k' mutations into b.
// the caller locks p.mu.  On any error, the caller discards b so no mutations occur.
func (p *PebbleColdIndex) stageRunBatchLocked(b *pebble.Batch, spillEpoch uint64, batch *ColdSpillBatch, checkExistingSameEpoch bool) error {
	if len(batch.Runs) == 0 && len(batch.UpdateRuns) == 0 && len(batch.RetireRuns) == 0 &&
		len(batch.PendingFinalizes) == 0 && len(batch.RetirePendingFinalizes) == 0 {
		return nil
	}

	var (
		viewIt *pebble.Iterator
		finIt  *pebble.Iterator
	)
	defer func() {
		if viewIt != nil {
			_ = viewIt.Close()
		}
		if finIt != nil {
			_ = finIt.Close()
		}
	}()
	ensureViewIter := func() error {
		if viewIt == nil {
			var err error
			viewIt, err = p.db.NewIter(&coldIdxIterOptions)
			if err != nil {
				return err
			}
		}
		return nil
	}
	ensureFinIter := func() error {
		if finIt == nil {
			var err error
			finIt, err = p.db.NewIter(&pebble.IterOptions{
				LowerBound: []byte{coldIdxPrefixPendingFin},
				UpperBound: []byte{coldIdxPrefixPendingFin + 1},
			})
			if err != nil {
				return err
			}
		}
		return nil
	}

	var (
		runSeek  [coldIdxRunKeyLen]byte
		lockSeek [coldIdxSingletonLockKeyLen]byte
		itemSeek [coldIdxRunItemKeyLen]byte
		ptrSeek  [coldIdxRunPtrKeyLen]byte
		tsSeek   [coldIdxRunScopeTSKeyLen]byte
		finSeek  [coldIdxPendingFinKeyLen]byte
		finKSeek [coldIdxPendingFinItemKeyLen]byte
		finXSeek [coldIdxPendingFinScopeKeyLen]byte
	)
	view := coldRunViewLookup{
		getRun: func(groupID [16]byte) (ColdRunMeta, bool, error) {
			if err := ensureViewIter(); err != nil {
				return ColdRunMeta{}, false, err
			}
			return resolvePebbleRunWithIter(viewIt, &runSeek, groupID, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
		},
		getLock: func(scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
			if err := ensureViewIter(); err != nil {
				return [16]byte{}, false, err
			}
			return resolvePebbleSingletonLockWithIter(viewIt, &lockSeek, scopeL4, keyHash, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
		},
		getRunByItem: func(itemKey queue.ItemKey) ([16]byte, bool, error) {
			if err := ensureViewIter(); err != nil {
				return [16]byte{}, false, err
			}
			return resolvePebbleRunByItemWithIter(viewIt, &itemSeek, itemKey, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
		},
		getFinByItem: func(itemKey queue.ItemKey) (ColdPendingFinalize, bool, error) {
			if err := ensureViewIter(); err != nil {
				return ColdPendingFinalize{}, false, err
			}
			return resolvePebblePendingFinByItemKeyWithIter(viewIt, &finKSeek, itemKey, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
		},
		hasInterveningRun: func(groupID [16]byte, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			if err := ensureViewIter(); err != nil {
				return false, err
			}
			return hasPebbleInterveningRunWithIter(viewIt, &runSeek, groupID, afterEpoch, beforeEpoch, aborted)
		},
		hasInterveningLock: func(key ColdSingletonLockKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			if err := ensureViewIter(); err != nil {
				return false, err
			}
			return hasPebbleInterveningLockWithIter(viewIt, &lockSeek, key, afterEpoch, beforeEpoch, aborted)
		},
		hasInterveningItem: func(itemKey queue.ItemKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			if err := ensureViewIter(); err != nil {
				return false, err
			}
			return hasPebbleInterveningItemWithIter(viewIt, &itemSeek, itemKey, afterEpoch, beforeEpoch, aborted)
		},
		hasInterveningPtr: func(key ColdRunPtrKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			if err := ensureViewIter(); err != nil {
				return false, err
			}
			return hasPebbleInterveningPtrWithIter(viewIt, &ptrSeek, key, afterEpoch, beforeEpoch, aborted)
		},
		hasInterveningScopeTS: func(key ColdRunScopeTSKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			if err := ensureViewIter(); err != nil {
				return false, err
			}
			return hasPebbleInterveningScopeTSWithIter(viewIt, &tsSeek, key, afterEpoch, beforeEpoch, aborted)
		},
		hasInterveningFin: func(key coldPendingFinSlotKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			if err := ensureFinIter(); err != nil {
				return false, err
			}
			return hasPebbleInterveningFinWithIter(finIt, &finSeek, key, afterEpoch, beforeEpoch, aborted)
		},
		hasInterveningFinItem: func(itemKey queue.ItemKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			if err := ensureViewIter(); err != nil {
				return false, err
			}
			return hasPebbleInterveningFinItemWithIter(viewIt, &finKSeek, itemKey, afterEpoch, beforeEpoch, aborted)
		},
		hasInterveningFinScope: func(key coldPendingFinScopeKey, afterEpoch, beforeEpoch uint64, aborted []EpochRange) (bool, error) {
			if err := ensureViewIter(); err != nil {
				return false, err
			}
			return hasPebbleInterveningFinScopeWithIter(viewIt, &finXSeek, key, afterEpoch, beforeEpoch, aborted)
		},
	}

	plan, err := buildColdRunBatchPlan(spillEpoch, p.maxWrittenEpoch, batch, view)
	if err != nil {
		return err
	}
	if viewIt != nil {
		if err := viewIt.Close(); err != nil {
			return err
		}
		viewIt = nil
	}
	if finIt != nil {
		if err := finIt.Close(); err != nil {
			return err
		}
		finIt = nil
	}
	if plan == nil {
		return nil
	}

	var (
		runKeyBuf   [coldIdxRunKeyLen]byte
		lockKeyBuf  [coldIdxSingletonLockKeyLen]byte
		itemKeyBuf  [coldIdxRunItemKeyLen]byte
		ptrKeyBuf   [coldIdxRunPtrKeyLen]byte
		tsKeyBuf    [coldIdxRunScopeTSKeyLen]byte
		finKeyBuf   [coldIdxPendingFinKeyLen]byte
		finKKeyBuf  [coldIdxPendingFinItemKeyLen]byte
		finXKeyBuf  [coldIdxPendingFinScopeKeyLen]byte
		ownerValBuf [coldIdxSingletonLockLiveValLen]byte
		presValBuf  [1]byte
		finValBuf   [coldIdxPendingFinLiveValLen]byte
		finKValBuf  [coldIdxPendingFinItemLiveValLen]byte
	)
	runValBuf := p.runValBuf
	defer func() {
		if cap(runValBuf) <= 64<<10 {
			p.runValBuf = runValBuf[:0]
		} else {
			p.runValBuf = nil
		}
	}()

	// 't' live runs
	for i := range plan.liveRuns {
		r := &plan.liveRuns[i]
		encodeColdIdxRunKey(&runKeyBuf, r.GroupID, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(runKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		runValBuf = encodeColdIdxRunVal(runValBuf, r, false)
		if err := b.Set(runKeyBuf[:], runValBuf, nil); err != nil {
			return err
		}
	}
	// 't' retire runs
	for i := range plan.retireRuns {
		encodeColdIdxRunKey(&runKeyBuf, plan.retireRuns[i], spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(runKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		runValBuf = encodeColdIdxRunVal(runValBuf, nil, true)
		if err := b.Set(runKeyBuf[:], runValBuf, nil); err != nil {
			return err
		}
	}

	// 'l' live singleton locks
	for i := range plan.liveLocks {
		ll := &plan.liveLocks[i]
		encodeColdIdxSingletonLockKey(&lockKeyBuf, ll.Key.ScopeL4, ll.Key.KeyHash, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(lockKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		lv := encodeColdIdxOwnerVal(&ownerValBuf, ll.GroupID, false)
		if err := b.Set(lockKeyBuf[:], lv, nil); err != nil {
			return err
		}
	}
	// 'l' retire singleton locks
	for i := range plan.retireLocks {
		lk := &plan.retireLocks[i]
		encodeColdIdxSingletonLockKey(&lockKeyBuf, lk.ScopeL4, lk.KeyHash, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(lockKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		lv := encodeColdIdxOwnerVal(&ownerValBuf, [16]byte{}, true)
		if err := b.Set(lockKeyBuf[:], lv, nil); err != nil {
			return err
		}
	}

	// 'u' live run items
	for i := range plan.liveItems {
		li := &plan.liveItems[i]
		encodeColdIdxRunItemKey(&itemKeyBuf, li.ItemIDHash, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(itemKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		uv := encodeColdIdxOwnerVal(&ownerValBuf, li.GroupID, false)
		if err := b.Set(itemKeyBuf[:], uv, nil); err != nil {
			return err
		}
	}
	// 'u' retire run items
	for i := range plan.retireItems {
		encodeColdIdxRunItemKey(&itemKeyBuf, plan.retireItems[i], spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(itemKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		uv := encodeColdIdxOwnerVal(&ownerValBuf, [16]byte{}, true)
		if err := b.Set(itemKeyBuf[:], uv, nil); err != nil {
			return err
		}
	}

	// 'v' live pointer-to-run
	for i := range plan.livePtrs {
		vk := &plan.livePtrs[i]
		encodeColdIdxRunPtrKey(&ptrKeyBuf, vk.PointerHash, vk.GroupID, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(ptrKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		vv := encodeColdIdxPresenceVal(&presValBuf, false)
		if err := b.Set(ptrKeyBuf[:], vv, nil); err != nil {
			return err
		}
	}
	// 'v' retire pointer-to-run
	for i := range plan.retirePtrs {
		vk := &plan.retirePtrs[i]
		encodeColdIdxRunPtrKey(&ptrKeyBuf, vk.PointerHash, vk.GroupID, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(ptrKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		vv := encodeColdIdxPresenceVal(&presValBuf, true)
		if err := b.Set(ptrKeyBuf[:], vv, nil); err != nil {
			return err
		}
	}

	// 'w' live scope-ts-to-run
	for i := range plan.liveScopeTS {
		wk := &plan.liveScopeTS[i]
		encodeColdIdxRunScopeTSKey(&tsKeyBuf, wk.ScopeL4, wk.GroupTS, wk.GroupID, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(tsKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		wv := encodeColdIdxPresenceVal(&presValBuf, false)
		if err := b.Set(tsKeyBuf[:], wv, nil); err != nil {
			return err
		}
	}
	// 'w' retire scope-ts-to-run
	for i := range plan.retireScopeTS {
		wk := &plan.retireScopeTS[i]
		encodeColdIdxRunScopeTSKey(&tsKeyBuf, wk.ScopeL4, wk.GroupTS, wk.GroupID, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(tsKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		wv := encodeColdIdxPresenceVal(&presValBuf, true)
		if err := b.Set(tsKeyBuf[:], wv, nil); err != nil {
			return err
		}
	}

	// 'f', 'k', and 'x' live pending finalizes
	for i := range plan.livePendingFin {
		pf := &plan.livePendingFin[i]
		encodeColdIdxPendingFinKey(&finKeyBuf, pf.EnqueueLSN, pf.GroupID, spillEpoch)
		finItemKey := queue.FinalizeItemKey(pf.GroupID)
		encodeColdIdxPendingFinItemKey(&finKKeyBuf, finItemKey, spillEpoch)
		encodeColdIdxPendingFinScopeKey(&finXKeyBuf, pf.Scope.L4, pf.AtMS, finItemKey, pf.EnqueueLSN, spillEpoch)
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(finKeyBuf[:], spillEpoch); err != nil {
				return err
			}
			if err := p.checkKeyAbsentLocked(finKKeyBuf[:], spillEpoch); err != nil {
				return err
			}
			if err := p.checkKeyAbsentLocked(finXKeyBuf[:], spillEpoch); err != nil {
				return err
			}
		}
		fv := encodeColdIdxPendingFinVal(&finValBuf, pf, false)
		if err := b.Set(finKeyBuf[:], fv, nil); err != nil {
			return err
		}
		kv := encodeColdIdxPendingFinItemVal(&finKValBuf, pf, false)
		if err := b.Set(finKKeyBuf[:], kv, nil); err != nil {
			return err
		}
		if err := b.Set(finXKeyBuf[:], kv, nil); err != nil {
			return err
		}
	}

	// 'f', 'k', and 'x' retire pending finalizes
	var zero16 [16]byte
	for i := range plan.retirePending {
		pk := &plan.retirePending[i]
		encodeColdIdxPendingFinKey(&finKeyBuf, pk.EnqueueLSN, pk.GroupID, spillEpoch)
		finItemKey := queue.FinalizeItemKey(pk.GroupID)
		encodeColdIdxPendingFinItemKey(&finKKeyBuf, finItemKey, spillEpoch)
		hasScope := pk.ScopeL4 != zero16 && pk.HasAtMS
		if hasScope {
			encodeColdIdxPendingFinScopeKey(&finXKeyBuf, pk.ScopeL4, pk.AtMS, finItemKey, pk.EnqueueLSN, spillEpoch)
		}
		if checkExistingSameEpoch {
			if err := p.checkKeyAbsentLocked(finKeyBuf[:], spillEpoch); err != nil {
				return err
			}
			if err := p.checkKeyAbsentLocked(finKKeyBuf[:], spillEpoch); err != nil {
				return err
			}
			if hasScope {
				if err := p.checkKeyAbsentLocked(finXKeyBuf[:], spillEpoch); err != nil {
					return err
				}
			}
		}
		fv := encodeColdIdxPendingFinVal(&finValBuf, nil, true)
		if err := b.Set(finKeyBuf[:], fv, nil); err != nil {
			return err
		}
		kv := encodeColdIdxPendingFinItemVal(&finKValBuf, nil, true)
		if err := b.Set(finKKeyBuf[:], kv, nil); err != nil {
			return err
		}
		if hasScope {
			if err := b.Set(finXKeyBuf[:], kv, nil); err != nil {
				return err
			}
		}
	}

	return nil
}

// DeleteRunKeys physically purges 't', 'l', 'u', 'v', 'w', 'f', and derived
// 'k' records with spillEpoch <= maxSpillEpoch without modifying MaxWrittenEpoch.
// 'l', 'u', and derived 'k' purges are owner/LSN-scoped and retain delete
// markers whenever an older unmatched live version remains beneath them.
// Callers queuing deferred purges should also cap maxSpillEpoch at the original
// retireEpoch (not a later checkpoint epoch) so same-GroupID re-evictions at
// newer epochs remain protected.
func (p *PebbleColdIndex) DeleteRunKeys(maxSpillEpoch uint64, keys ColdRunDeleteKeys) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.db == nil {
		return ErrColdIndexClosed
	}
	if err := validateColdRunDeleteKeys(&keys); err != nil {
		return err
	}
	if maxSpillEpoch == 0 || (len(keys.Runs) == 0 && len(keys.SingletonLocks) == 0 &&
		len(keys.Items) == 0 && len(keys.Ptrs) == 0 && len(keys.ScopeTS) == 0 && len(keys.PendingFinalizes) == 0) {
		return nil
	}

	b := p.batch
	b.Reset()
	defer b.Reset()

	needPrefixIter := len(keys.Runs) > 0 || len(keys.SingletonLocks) > 0 ||
		len(keys.Items) > 0 || len(keys.Ptrs) > 0 || len(keys.ScopeTS) > 0 || len(keys.PendingFinalizes) > 0
	if needPrefixIter {
		it, err := p.db.NewIter(&coldIdxIterOptions)
		if err != nil {
			return err
		}
		var iterErr error

		var seekT [coldIdxRunKeyLen]byte
		for _, gid := range keys.Runs {
			encodeColdIdxRunKey(&seekT, gid, maxSpillEpoch)
			for ok := it.SeekPrefixGE(seekT[:]); ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxRunKeyLen || pk[0] != coldIdxPrefixRun || !bytes.Equal(pk[1:17], gid[:]) {
					iterErr = fmt.Errorf("%w: unexpected run key length %d", ErrColdIndexCorrupt, len(pk))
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

		type pebbleOwnerVer struct {
			key   []byte
			owner [16]byte
			isDel bool
		}

		// Owner-scoped 'l' purge: preserve any live owner whose GroupID does not
		// match a target, and retain delete markers whenever an older unmatched
		// live owner remains beneath them.
		var seekL [coldIdxSingletonLockKeyLen]byte
		lTargets := groupSingletonLockDeleteTargets(keys.SingletonLocks)
		for i := range lTargets {
			if iterErr != nil {
				break
			}
			tgt := &lTargets[i]
			encodeColdIdxSingletonLockKey(&seekL, tgt.key.ScopeL4, tgt.key.KeyHash, maxSpillEpoch)
			var lVers []pebbleOwnerVer
			for ok := it.SeekPrefixGE(seekL[:]); ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxSingletonLockKeyLen || pk[0] != coldIdxPrefixSingletonLock ||
					!bytes.Equal(pk[1:17], tgt.key.ScopeL4[:]) || !bytes.Equal(pk[17:33], tgt.key.KeyHash[:]) {
					iterErr = fmt.Errorf("%w: unexpected singleton lock key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				ep := ^binary.BigEndian.Uint64(pk[33:41])
				if ep <= maxSpillEpoch {
					val, valErr := it.ValueAndErr()
					if valErr != nil {
						iterErr = valErr
						break
					}
					owner, isDel, decErr := decodeColdIdxOwnerVal(val)
					if decErr != nil {
						iterErr = decErr
						break
					}
					lVers = append(lVers, pebbleOwnerVer{
						key:   bytes.Clone(pk),
						owner: owner,
						isDel: isDel,
					})
				}
			}
			if iterErr == nil {
				iterErr = it.Error()
			}
			if iterErr != nil {
				break
			}
			hasOlderUnmatchedLive := false
			for j := len(lVers) - 1; j >= 0; j-- {
				v := &lVers[j]
				if v.isDel {
					if !hasOlderUnmatchedLive {
						if err := b.Delete(v.key, nil); err != nil {
							iterErr = err
							break
						}
					}
					continue
				}
				if tgt.matches(v.owner) {
					if err := b.Delete(v.key, nil); err != nil {
						iterErr = err
						break
					}
				} else {
					hasOlderUnmatchedLive = true
				}
			}
		}

		// Owner-scoped 'u' purge: preserve any live owner whose GroupID does not
		// match a target, and retain delete markers whenever an older unmatched
		// live owner remains beneath them.
		var seekU [coldIdxRunItemKeyLen]byte
		uTargets := groupRunItemDeleteTargets(keys.Items)
		for i := range uTargets {
			if iterErr != nil {
				break
			}
			tgt := &uTargets[i]
			encodeColdIdxRunItemKey(&seekU, tgt.itemKey, maxSpillEpoch)
			var uVers []pebbleOwnerVer
			for ok := it.SeekPrefixGE(seekU[:]); ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxRunItemKeyLen || pk[0] != coldIdxPrefixRunItem || !bytes.Equal(pk[1:17], tgt.itemKey[:]) {
					iterErr = fmt.Errorf("%w: unexpected run item key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				ep := ^binary.BigEndian.Uint64(pk[17:25])
				if ep <= maxSpillEpoch {
					val, valErr := it.ValueAndErr()
					if valErr != nil {
						iterErr = valErr
						break
					}
					owner, isDel, decErr := decodeColdIdxOwnerVal(val)
					if decErr != nil {
						iterErr = decErr
						break
					}
					uVers = append(uVers, pebbleOwnerVer{
						key:   bytes.Clone(pk),
						owner: owner,
						isDel: isDel,
					})
				}
			}
			if iterErr == nil {
				iterErr = it.Error()
			}
			if iterErr != nil {
				break
			}
			hasOlderUnmatchedLive := false
			for j := len(uVers) - 1; j >= 0; j-- {
				v := &uVers[j]
				if v.isDel {
					if !hasOlderUnmatchedLive {
						if err := b.Delete(v.key, nil); err != nil {
							iterErr = err
							break
						}
					}
					continue
				}
				if tgt.matches(v.owner) {
					if err := b.Delete(v.key, nil); err != nil {
						iterErr = err
						break
					}
				} else {
					hasOlderUnmatchedLive = true
				}
			}
		}

		var seekV [coldIdxRunPtrKeyLen]byte
		for i := range keys.Ptrs {
			if iterErr != nil {
				break
			}
			vk := &keys.Ptrs[i]
			encodeColdIdxRunPtrKey(&seekV, vk.PointerHash, vk.GroupID, maxSpillEpoch)
			for ok := it.SeekPrefixGE(seekV[:]); ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxRunPtrKeyLen || pk[0] != coldIdxPrefixRunPtr || !bytes.Equal(pk[1:17], vk.PointerHash[:]) {
					iterErr = fmt.Errorf("%w: unexpected run pointer key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				if !bytes.Equal(pk[17:33], vk.GroupID[:]) {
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
		}

		var seekW [coldIdxRunScopeTSKeyLen]byte
		for i := range keys.ScopeTS {
			if iterErr != nil {
				break
			}
			wk := &keys.ScopeTS[i]
			encodeColdIdxRunScopeTSKey(&seekW, wk.ScopeL4, wk.GroupTS, wk.GroupID, maxSpillEpoch)
			for ok := it.SeekPrefixGE(seekW[:]); ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxRunScopeTSKeyLen || pk[0] != coldIdxPrefixRunScopeTS || !bytes.Equal(pk[1:17], wk.ScopeL4[:]) {
					iterErr = fmt.Errorf("%w: unexpected run scope-ts key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				if !bytes.Equal(pk[17:41], seekW[17:41]) {
					break
				}
				ep := ^binary.BigEndian.Uint64(pk[41:49])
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
		}

		// Derived 'k' keys for PendingFinalizes: respect EnqueueLSN so purging a
		// retired pending finalize never destroys a live re-enqueued finalize for
		// the same GroupID, and retain delete markers whenever an older un-purged
		// live finalize with a different EnqueueLSN remains beneath them.
		type pebblePendingFinKVer struct {
			key        []byte
			enqueueLSN uint64
			scopeL4    [16]byte
			atMS       int64
			isDel      bool
		}
		var zero16 [16]byte
		var xTargets []coldPendingFinScopeKey
		var seenXTarget map[coldPendingFinScopeKey]struct{}
		addXTarget := func(xk coldPendingFinScopeKey) {
			if xk.ScopeL4 == zero16 {
				return
			}
			if seenXTarget == nil {
				seenXTarget = make(map[coldPendingFinScopeKey]struct{}, len(keys.PendingFinalizes))
			}
			if _, dup := seenXTarget[xk]; dup {
				return
			}
			seenXTarget[xk] = struct{}{}
			xTargets = append(xTargets, xk)
		}
		for i := range keys.PendingFinalizes {
			fk := &keys.PendingFinalizes[i]
			if fk.ScopeL4 != zero16 && (fk.HasAtMS || fk.AtMS != 0) {
				addXTarget(coldPendingFinScopeKey{
					ScopeL4:    fk.ScopeL4,
					AtMS:       fk.AtMS,
					ItemIDHash: queue.FinalizeItemKey(fk.GroupID),
					EnqueueLSN: fk.EnqueueLSN,
				})
			}
		}
		var seekK [coldIdxPendingFinItemKeyLen]byte
		kTargets := groupPendingFinalizeDeleteTargets(keys.PendingFinalizes)
		for i := range kTargets {
			if iterErr != nil {
				break
			}
			tgt := &kTargets[i]
			encodeColdIdxPendingFinItemKey(&seekK, tgt.itemKey, maxSpillEpoch)
			var kVers []pebblePendingFinKVer
			for ok := it.SeekPrefixGE(seekK[:]); ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxPendingFinItemKeyLen || pk[0] != coldIdxPrefixPendingFinItem || !bytes.Equal(pk[1:17], tgt.itemKey[:]) {
					iterErr = fmt.Errorf("%w: unexpected pending finalize item key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				ep := ^binary.BigEndian.Uint64(pk[17:25])
				if ep <= maxSpillEpoch {
					val, valErr := it.ValueAndErr()
					if valErr != nil {
						iterErr = valErr
						break
					}
					pf, isDel, decErr := decodeColdIdxPendingFinItemVal(tgt.itemKey, ep, val)
					if decErr != nil {
						iterErr = decErr
						break
					}
					kVers = append(kVers, pebblePendingFinKVer{
						key:        bytes.Clone(pk),
						enqueueLSN: pf.EnqueueLSN,
						scopeL4:    pf.Scope.L4,
						atMS:       pf.AtMS,
						isDel:      isDel,
					})
				}
			}
			if iterErr == nil {
				iterErr = it.Error()
			}
			if iterErr != nil {
				break
			}
			// Walk oldest-to-newest (kVers is descending by epoch) to know whether
			// an older unmatched live version lies beneath each delete marker.
			hasOlderUnmatchedLive := false
			for j := len(kVers) - 1; j >= 0; j-- {
				v := &kVers[j]
				if v.isDel {
					if !hasOlderUnmatchedLive {
						if err := b.Delete(v.key, nil); err != nil {
							iterErr = err
							break
						}
					}
					continue
				}
				if tgt.matches(v.enqueueLSN) {
					addXTarget(coldPendingFinScopeKey{
						ScopeL4:    v.scopeL4,
						AtMS:       v.atMS,
						ItemIDHash: tgt.itemKey,
						EnqueueLSN: v.enqueueLSN,
					})
					if err := b.Delete(v.key, nil); err != nil {
						iterErr = err
						break
					}
				} else {
					hasOlderUnmatchedLive = true
				}
			}
		}

		// Scope-indexed 'x' keys for PendingFinalizes.
		var seekX [coldIdxPendingFinScopeKeyLen]byte
		for i := range xTargets {
			if iterErr != nil {
				break
			}
			xk := &xTargets[i]
			encodeColdIdxPendingFinScopeKey(&seekX, xk.ScopeL4, xk.AtMS, xk.ItemIDHash, xk.EnqueueLSN, maxSpillEpoch)
			for ok := it.SeekPrefixGE(seekX[:]); ok; ok = it.Next() {
				pk := it.Key()
				if len(pk) != coldIdxPendingFinScopeKeyLen || pk[0] != coldIdxPrefixPendingFinScope || !bytes.Equal(pk[1:17], xk.ScopeL4[:]) {
					iterErr = fmt.Errorf("%w: unexpected pending finalize scope key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				if !bytes.Equal(pk[17:49], seekX[17:49]) {
					break
				}
				ep := ^binary.BigEndian.Uint64(pk[49:57])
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
		}

		closeErr := it.Close()
		if iterErr != nil {
			return iterErr
		}
		if closeErr != nil {
			return closeErr
		}
	}

	if len(keys.PendingFinalizes) > 0 {
		// 'f' uses full-key Split (no prefix bloom); scan with bounded SeekGE.
		fIt, err := p.db.NewIter(&pebble.IterOptions{
			LowerBound: []byte{coldIdxPrefixPendingFin},
			UpperBound: []byte{coldIdxPrefixPendingFin + 1},
		})
		if err != nil {
			return err
		}
		var seekF [coldIdxPendingFinKeyLen]byte
		var iterErr error
		for i := range keys.PendingFinalizes {
			fk := &keys.PendingFinalizes[i]
			encodeColdIdxPendingFinKey(&seekF, fk.EnqueueLSN, fk.GroupID, maxSpillEpoch)
			for ok := fIt.SeekGE(seekF[:]); ok; ok = fIt.Next() {
				pk := fIt.Key()
				if len(pk) != coldIdxPendingFinKeyLen || pk[0] != coldIdxPrefixPendingFin {
					iterErr = fmt.Errorf("%w: unexpected pending finalize key length %d", ErrColdIndexCorrupt, len(pk))
					break
				}
				if !bytes.Equal(pk[1:25], seekF[1:25]) {
					break
				}
				ep := ^binary.BigEndian.Uint64(pk[25:33])
				if ep <= maxSpillEpoch {
					if err := b.Delete(pk, nil); err != nil {
						iterErr = err
						break
					}
				}
			}
			if iterErr == nil {
				iterErr = fIt.Error()
			}
			if iterErr != nil {
				break
			}
		}
		closeErr := fIt.Close()
		if iterErr != nil {
			return iterErr
		}
		if closeErr != nil {
			return closeErr
		}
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

// GetColdRun returns the live evicted run record ('t') for groupID under
// (maxValidEpoch, aborted).
func (p *PebbleColdIndex) GetColdRun(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdRunMeta, bool, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return ColdRunMeta{}, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdRunMeta{}, false, nil
	}
	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return ColdRunMeta{}, false, err
	}
	defer func() { _ = it.Close() }()
	var seekKey [coldIdxRunKeyLen]byte
	return resolvePebbleRunWithIter(it, &seekKey, groupID, maxValidEpoch, aborted)
}

// GetColdSingletonLock returns the owning GroupID for an evicted singleton
// lock ('l') under (maxValidEpoch, aborted).
func (p *PebbleColdIndex) GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return [16]byte{}, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return [16]byte{}, false, nil
	}
	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return [16]byte{}, false, err
	}
	defer func() { _ = it.Close() }()
	var seekKey [coldIdxSingletonLockKeyLen]byte
	return resolvePebbleSingletonLockWithIter(it, &seekKey, scopeL4, keyHash, maxValidEpoch, aborted)
}

// GetColdRunByItem returns the owning GroupID for an evicted run item ('u')
// under (maxValidEpoch, aborted).
func (p *PebbleColdIndex) GetColdRunByItem(itemIDHash queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return [16]byte{}, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return [16]byte{}, false, nil
	}
	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return [16]byte{}, false, err
	}
	defer func() { _ = it.Close() }()
	var seekKey [coldIdxRunItemKeyLen]byte
	return resolvePebbleRunByItemWithIter(it, &seekKey, itemIDHash, maxValidEpoch, aborted)
}

// GetColdPendingFinalize returns the live pending-finalize record ('f') for
// (enqueueLSN, groupID) under (maxValidEpoch, aborted).
func (p *PebbleColdIndex) GetColdPendingFinalize(enqueueLSN uint64, groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return ColdPendingFinalize{}, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdPendingFinalize{}, false, nil
	}
	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{coldIdxPrefixPendingFin},
		UpperBound: []byte{coldIdxPrefixPendingFin + 1},
	})
	if err != nil {
		return ColdPendingFinalize{}, false, err
	}
	defer func() { _ = it.Close() }()
	var seekKey [coldIdxPendingFinKeyLen]byte
	return resolvePebblePendingFinWithIter(it, &seekKey, enqueueLSN, groupID, maxValidEpoch, aborted)
}

// GetColdPendingFinalizeByItemKey returns the live pending-finalize record ('k')
// for itemKey (queue.FinalizeItemKey(groupID)) under (maxValidEpoch, aborted).
func (p *PebbleColdIndex) GetColdPendingFinalizeByItemKey(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	db, err := p.enterReadIO()
	if err != nil {
		return ColdPendingFinalize{}, false, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdPendingFinalize{}, false, nil
	}
	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return ColdPendingFinalize{}, false, err
	}
	defer func() { _ = it.Close() }()
	var seekKey [coldIdxPendingFinItemKeyLen]byte
	return resolvePebblePendingFinByItemKeyWithIter(it, &seekKey, itemKey, maxValidEpoch, aborted)
}

// ListColdRunsByPointer scans 'v' for opts.PointerHash in ascending GroupID
// order, bounded by opts.Limit and opts.MaxPhysicalKeys (<= 0 unlimited).
func (p *PebbleColdIndex) ListColdRunsByPointer(opts ColdRunByPointerListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByPointerListResult, error) {
	if err := validateColdRunByPointerListOptions(&opts); err != nil {
		return ColdRunByPointerListResult{}, err
	}
	db, err := p.enterReadIO()
	if err != nil {
		return ColdRunByPointerListResult{}, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdRunByPointerListResult{}, nil
	}

	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return ColdRunByPointerListResult{}, err
	}
	defer func() { _ = it.Close() }()

	maxPhys := opts.MaxPhysicalKeys
	var seekKey []byte
	if opts.HasCursor {
		var buf [coldIdxRunPtrKeyLen]byte
		if opts.HasEpochCursor && opts.BeforeEpoch > 1 {
			encodeColdIdxRunPtrKey(&buf, opts.PointerHash, opts.AfterGroupID, opts.BeforeEpoch-1)
		} else {
			encodeColdIdxRunPtrKey(&buf, opts.PointerHash, opts.AfterGroupID, 0)
		}
		seekKey = buf[:]
	} else {
		var buf [coldIdxPrefixLen]byte
		buf[0] = coldIdxPrefixRunPtr
		copy(buf[1:17], opts.PointerHash[:])
		seekKey = buf[:]
	}

	initCap := min(opts.Limit, 64)
	res := ColdRunByPointerListResult{
		Entries: make([]ColdRunByPointerEntry, 0, initCap),
	}
	var (
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ok := it.SeekPrefixGE(seekKey); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunPtrKeyLen || pk[0] != coldIdxPrefixRunPtr || !bytes.Equal(pk[1:17], opts.PointerHash[:]) {
			return ColdRunByPointerListResult{}, fmt.Errorf("%w: unexpected run pointer key length %d", ErrColdIndexCorrupt, len(pk))
		}
		var gid [16]byte
		copy(gid[:], pk[17:33])
		ep := ^binary.BigEndian.Uint64(pk[33:41])
		if opts.HasCursor {
			cmp := bytes.Compare(gid[:], opts.AfterGroupID[:])
			if cmp < 0 {
				continue
			}
			if cmp == 0 {
				if !opts.HasEpochCursor || opts.BeforeEpoch <= 1 || ep >= opts.BeforeEpoch {
					continue
				}
			}
		}
		if hasCur && gid != curGID {
			hasLastCompleted = true
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
			res.HitPhysicalBudget = true
			res.HasMore = true
			if hasCur && !resolvedCur {
				if lastExaminedEpoch > 1 {
					res.HasNextCursor = true
					res.NextAfterGroupID = curGID
					res.HasNextEpochCursor = true
					res.NextBeforeEpoch = lastExaminedEpoch
				} else {
					hasLastCompleted = true
					lastCompGID = curGID
					setNextCursor()
				}
			} else {
				setNextCursor()
			}
			break
		}
		res.PhysicalKeysExamined++

		if !hasCur || gid != curGID {
			curGID = gid
			hasCur = true
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if resolvedCur {
			continue
		}
		lastExaminedEpoch = ep
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdRunByPointerListResult{}, valErr
		}
		isDel, decErr := decodeColdIdxPresenceVal(val)
		if decErr != nil {
			return ColdRunByPointerListResult{}, decErr
		}
		resolvedCur = true
		if isDel {
			hasLastCompleted = true
			lastCompGID = gid
			continue
		}
		if len(res.Entries) == opts.Limit {
			res.HasMore = true
			setNextCursor()
			break
		}
		res.Entries = append(res.Entries, ColdRunByPointerEntry{
			PointerHash: opts.PointerHash,
			GroupID:     gid,
			SpillEpoch:  ep,
		})
		hasLastCompleted = true
		lastCompGID = gid
	}
	if err := it.Error(); err != nil {
		return ColdRunByPointerListResult{}, err
	}
	if len(res.Entries) == 0 {
		res.Entries = nil
	}
	return res, nil
}

// ListColdRunsByScopeTS scans 'w' for opts.ScopeL4 in ascending (GroupTS, GroupID)
// order within inclusive [StartMS, EndMS], bounded by opts.Limit and opts.MaxPhysicalKeys.
func (p *PebbleColdIndex) ListColdRunsByScopeTS(opts ColdRunByScopeTSListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByScopeTSListResult, error) {
	if err := validateColdRunByScopeTSListOptions(&opts); err != nil {
		return ColdRunByScopeTSListResult{}, err
	}
	if opts.HasStartMS && opts.HasEndMS && opts.StartMS > opts.EndMS {
		return ColdRunByScopeTSListResult{}, nil
	}
	db, err := p.enterReadIO()
	if err != nil {
		return ColdRunByScopeTSListResult{}, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdRunByScopeTSListResult{}, nil
	}

	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return ColdRunByScopeTSListResult{}, err
	}
	defer func() { _ = it.Close() }()

	maxPhys := opts.MaxPhysicalKeys
	var seekKey []byte
	var seekBuf [coldIdxRunScopeTSKeyLen]byte
	if opts.HasCursor {
		useStart := opts.HasStartMS && opts.AfterGroupTS < opts.StartMS
		if useStart {
			encodeColdIdxRunScopeTSKey(&seekBuf, opts.ScopeL4, opts.StartMS, [16]byte{}, math.MaxUint64)
		} else if opts.HasEpochCursor && opts.BeforeEpoch > 1 {
			encodeColdIdxRunScopeTSKey(&seekBuf, opts.ScopeL4, opts.AfterGroupTS, opts.AfterGroupID, opts.BeforeEpoch-1)
		} else {
			encodeColdIdxRunScopeTSKey(&seekBuf, opts.ScopeL4, opts.AfterGroupTS, opts.AfterGroupID, 0)
		}
		seekKey = seekBuf[:]
	} else if opts.HasStartMS {
		encodeColdIdxRunScopeTSKey(&seekBuf, opts.ScopeL4, opts.StartMS, [16]byte{}, math.MaxUint64)
		seekKey = seekBuf[:]
	} else {
		seekBuf[0] = coldIdxPrefixRunScopeTS
		copy(seekBuf[1:17], opts.ScopeL4[:])
		seekKey = seekBuf[:coldIdxPrefixLen]
	}

	initCap := min(opts.Limit, 64)
	res := ColdRunByScopeTSListResult{
		Entries: make([]ColdRunByScopeTSEntry, 0, initCap),
	}
	var (
		curTS             int64
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompTS        int64
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupTS = lastCompTS
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupTS = opts.AfterGroupTS
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ok := it.SeekPrefixGE(seekKey); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunScopeTSKeyLen || pk[0] != coldIdxPrefixRunScopeTS || !bytes.Equal(pk[1:17], opts.ScopeL4[:]) {
			return ColdRunByScopeTSListResult{}, fmt.Errorf("%w: unexpected run scope-ts key length %d", ErrColdIndexCorrupt, len(pk))
		}
		groupTS := decodeOrderInt64(pk[17:25])
		if opts.HasEndMS && groupTS > opts.EndMS {
			break
		}
		if opts.HasStartMS && groupTS < opts.StartMS {
			continue
		}
		var gid [16]byte
		copy(gid[:], pk[25:41])
		ep := ^binary.BigEndian.Uint64(pk[41:49])
		if opts.HasCursor {
			cmp := compareRunScopeTSSlot(groupTS, gid, opts.AfterGroupTS, opts.AfterGroupID)
			if cmp < 0 {
				continue
			}
			if cmp == 0 {
				if !opts.HasEpochCursor || opts.BeforeEpoch <= 1 || ep >= opts.BeforeEpoch {
					continue
				}
			}
		}
		if hasCur && (groupTS != curTS || gid != curGID) {
			hasLastCompleted = true
			lastCompTS = curTS
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
			res.HitPhysicalBudget = true
			res.HasMore = true
			if hasCur && !resolvedCur {
				if lastExaminedEpoch > 1 {
					res.HasNextCursor = true
					res.NextAfterGroupTS = curTS
					res.NextAfterGroupID = curGID
					res.HasNextEpochCursor = true
					res.NextBeforeEpoch = lastExaminedEpoch
				} else {
					hasLastCompleted = true
					lastCompTS = curTS
					lastCompGID = curGID
					setNextCursor()
				}
			} else {
				setNextCursor()
			}
			break
		}
		res.PhysicalKeysExamined++

		if !hasCur || groupTS != curTS || gid != curGID {
			curTS = groupTS
			curGID = gid
			hasCur = true
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if resolvedCur {
			continue
		}
		lastExaminedEpoch = ep
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdRunByScopeTSListResult{}, valErr
		}
		isDel, decErr := decodeColdIdxPresenceVal(val)
		if decErr != nil {
			return ColdRunByScopeTSListResult{}, decErr
		}
		resolvedCur = true
		if isDel {
			hasLastCompleted = true
			lastCompTS = groupTS
			lastCompGID = gid
			continue
		}
		if len(res.Entries) == opts.Limit {
			res.HasMore = true
			setNextCursor()
			break
		}
		res.Entries = append(res.Entries, ColdRunByScopeTSEntry{
			ScopeL4:    opts.ScopeL4,
			GroupTS:    groupTS,
			GroupID:    gid,
			SpillEpoch: ep,
		})
		hasLastCompleted = true
		lastCompTS = groupTS
		lastCompGID = gid
	}
	if err := it.Error(); err != nil {
		return ColdRunByScopeTSListResult{}, err
	}
	if len(res.Entries) == 0 {
		res.Entries = nil
	}
	return res, nil
}

// ListColdRunsAll scans 't' across the shard in ascending GroupID order,
// bounded by opts.Limit and opts.MaxPhysicalKeys (<= 0 unlimited).
func (p *PebbleColdIndex) ListColdRunsAll(opts ColdRunListAllOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunListAllResult, error) {
	if err := validateColdRunListAllOptions(&opts); err != nil {
		return ColdRunListAllResult{}, err
	}
	db, err := p.enterReadIO()
	if err != nil {
		return ColdRunListAllResult{}, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdRunListAllResult{}, nil
	}

	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{coldIdxPrefixRun},
		UpperBound: []byte{coldIdxPrefixRun + 1},
	})
	if err != nil {
		return ColdRunListAllResult{}, err
	}
	defer func() { _ = it.Close() }()

	maxPhys := opts.MaxPhysicalKeys
	var ok bool
	if opts.HasCursor {
		var buf [coldIdxRunKeyLen]byte
		if opts.HasEpochCursor && opts.BeforeEpoch > 1 {
			encodeColdIdxRunKey(&buf, opts.AfterGroupID, opts.BeforeEpoch-1)
		} else {
			encodeColdIdxRunKey(&buf, opts.AfterGroupID, 0)
		}
		ok = it.SeekGE(buf[:])
	} else {
		ok = it.First()
	}

	initCap := min(opts.Limit, 64)
	res := ColdRunListAllResult{
		Runs: make([]ColdRunMeta, 0, initCap),
	}
	var (
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ; ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxRunKeyLen || pk[0] != coldIdxPrefixRun {
			return ColdRunListAllResult{}, fmt.Errorf("%w: unexpected run key length %d", ErrColdIndexCorrupt, len(pk))
		}
		var gid [16]byte
		copy(gid[:], pk[1:17])
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		if opts.HasCursor {
			cmp := bytes.Compare(gid[:], opts.AfterGroupID[:])
			if cmp < 0 {
				continue
			}
			if cmp == 0 {
				if !opts.HasEpochCursor || opts.BeforeEpoch <= 1 || ep >= opts.BeforeEpoch {
					continue
				}
			}
		}
		if hasCur && gid != curGID {
			hasLastCompleted = true
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
			res.HitPhysicalBudget = true
			res.HasMore = true
			if hasCur && !resolvedCur {
				if lastExaminedEpoch > 1 {
					res.HasNextCursor = true
					res.NextAfterGroupID = curGID
					res.HasNextEpochCursor = true
					res.NextBeforeEpoch = lastExaminedEpoch
				} else {
					hasLastCompleted = true
					lastCompGID = curGID
					setNextCursor()
				}
			} else {
				setNextCursor()
			}
			break
		}
		res.PhysicalKeysExamined++

		if !hasCur || gid != curGID {
			curGID = gid
			hasCur = true
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if resolvedCur {
			continue
		}
		lastExaminedEpoch = ep
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdRunListAllResult{}, valErr
		}
		meta, isDel, decErr := decodeColdIdxRunVal(gid, ep, val)
		if decErr != nil {
			return ColdRunListAllResult{}, decErr
		}
		resolvedCur = true
		if isDel {
			hasLastCompleted = true
			lastCompGID = gid
			continue
		}
		if len(res.Runs) == opts.Limit {
			res.HasMore = true
			setNextCursor()
			break
		}
		res.Runs = append(res.Runs, meta)
		hasLastCompleted = true
		lastCompGID = gid
	}
	if err := it.Error(); err != nil {
		return ColdRunListAllResult{}, err
	}
	if len(res.Runs) == 0 {
		res.Runs = nil
	}
	return res, nil
}

// ListColdPendingFinalizes scans 'f' across the shard in ascending
// (EnqueueLSN, GroupID) FIFO order, bounded by opts.Limit and opts.MaxPhysicalKeys.
func (p *PebbleColdIndex) ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if err := validateColdPendingFinalizeListOptions(&opts); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	db, err := p.enterReadIO()
	if err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdPendingFinalizeListResult{}, nil
	}

	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{coldIdxPrefixPendingFin},
		UpperBound: []byte{coldIdxPrefixPendingFin + 1},
	})
	if err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	defer func() { _ = it.Close() }()

	maxPhys := opts.MaxPhysicalKeys
	var ok bool
	if opts.HasCursor {
		var buf [coldIdxPendingFinKeyLen]byte
		if opts.HasEpochCursor && opts.BeforeEpoch > 1 {
			encodeColdIdxPendingFinKey(&buf, opts.AfterEnqueueLSN, opts.AfterGroupID, opts.BeforeEpoch-1)
		} else {
			encodeColdIdxPendingFinKey(&buf, opts.AfterEnqueueLSN, opts.AfterGroupID, 0)
		}
		ok = it.SeekGE(buf[:])
	} else {
		ok = it.First()
	}

	initCap := min(opts.Limit, 64)
	res := ColdPendingFinalizeListResult{
		Entries: make([]ColdPendingFinalize, 0, initCap),
	}
	var (
		curLSN            uint64
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompLSN       uint64
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterEnqueueLSN = lastCompLSN
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterEnqueueLSN = opts.AfterEnqueueLSN
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ; ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPendingFinKeyLen || pk[0] != coldIdxPrefixPendingFin {
			return ColdPendingFinalizeListResult{}, fmt.Errorf("%w: unexpected pending finalize key length %d", ErrColdIndexCorrupt, len(pk))
		}
		enqLSN := binary.BigEndian.Uint64(pk[1:9])
		var gid [16]byte
		copy(gid[:], pk[9:25])
		ep := ^binary.BigEndian.Uint64(pk[25:33])
		if opts.HasCursor {
			cmp := comparePendingFinSlot(enqLSN, gid, opts.AfterEnqueueLSN, opts.AfterGroupID)
			if cmp < 0 {
				continue
			}
			if cmp == 0 {
				if !opts.HasEpochCursor || opts.BeforeEpoch <= 1 || ep >= opts.BeforeEpoch {
					continue
				}
			}
		}
		if hasCur && (enqLSN != curLSN || gid != curGID) {
			hasLastCompleted = true
			lastCompLSN = curLSN
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
			res.HitPhysicalBudget = true
			res.HasMore = true
			if hasCur && !resolvedCur {
				if lastExaminedEpoch > 1 {
					res.HasNextCursor = true
					res.NextAfterEnqueueLSN = curLSN
					res.NextAfterGroupID = curGID
					res.HasNextEpochCursor = true
					res.NextBeforeEpoch = lastExaminedEpoch
				} else {
					hasLastCompleted = true
					lastCompLSN = curLSN
					lastCompGID = curGID
					setNextCursor()
				}
			} else {
				setNextCursor()
			}
			break
		}
		res.PhysicalKeysExamined++

		if !hasCur || enqLSN != curLSN || gid != curGID {
			curLSN = enqLSN
			curGID = gid
			hasCur = true
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if resolvedCur {
			continue
		}
		lastExaminedEpoch = ep
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdPendingFinalizeListResult{}, valErr
		}
		pf, isDel, decErr := decodeColdIdxPendingFinVal(enqLSN, gid, ep, val)
		if decErr != nil {
			return ColdPendingFinalizeListResult{}, decErr
		}
		resolvedCur = true
		if isDel {
			hasLastCompleted = true
			lastCompLSN = enqLSN
			lastCompGID = gid
			continue
		}
		if len(res.Entries) == opts.Limit {
			res.HasMore = true
			setNextCursor()
			break
		}
		res.Entries = append(res.Entries, pf)
		hasLastCompleted = true
		lastCompLSN = enqLSN
		lastCompGID = gid
	}
	if err := it.Error(); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	if len(res.Entries) == 0 {
		res.Entries = nil
	}
	return res, nil
}

func resolvePebblePendingFinFromItemKey(it *pebble.Iterator, itemKey queue.ItemKey, enqueueLSN uint64, maxValidEpoch uint64) (ColdPendingFinalize, bool, error) {
	var kSeek [coldIdxPendingFinItemKeyLen]byte
	encodeColdIdxPendingFinItemKey(&kSeek, itemKey, maxValidEpoch)
	for ok := it.SeekPrefixGE(kSeek[:]); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPendingFinItemKeyLen || pk[0] != coldIdxPrefixPendingFinItem || !bytes.Equal(pk[1:17], itemKey[:]) {
			return ColdPendingFinalize{}, false, fmt.Errorf("%w: unexpected pending finalize item key length %d", ErrColdIndexCorrupt, len(pk))
		}
		ep := ^binary.BigEndian.Uint64(pk[17:25])
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdPendingFinalize{}, false, valErr
		}
		pf, isDel, decErr := decodeColdIdxPendingFinItemVal(itemKey, ep, val)
		if decErr != nil {
			return ColdPendingFinalize{}, false, decErr
		}
		if !isDel && pf.EnqueueLSN == enqueueLSN {
			return pf, true, nil
		}
	}
	if err := it.Error(); err != nil {
		return ColdPendingFinalize{}, false, err
	}
	return ColdPendingFinalize{}, false, nil
}

// ListColdPendingFinalizesByScope scans 'x' for opts.Scope.L4 using the 17-byte
// Bloom prefix ('x' + Scope.L4) in ascending (AtMS, FinalizeItemKey, EnqueueLSN)
// order, filtering exact Scope (L1..L3) and bounding by opts.Limit and
// opts.MaxPhysicalKeys.
func (p *PebbleColdIndex) ListColdPendingFinalizesByScope(opts ColdPendingFinalizeScopeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if err := validateColdPendingFinalizeScopeListOptions(&opts); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	db, err := p.enterReadIO()
	if err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	defer p.leaveReadIO()
	if maxValidEpoch == 0 {
		return ColdPendingFinalizeListResult{}, nil
	}

	it, err := db.NewIter(&coldIdxIterOptions)
	if err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	defer func() { _ = it.Close() }()

	var zero16 [16]byte
	var zeroItem queue.ItemKey
	afterAtMS := opts.AfterAtMS
	afterItemKey := opts.AfterItemIDHash
	afterLSN := opts.AfterEnqueueLSN
	afterGID := opts.AfterGroupID
	if opts.HasCursor && !opts.HasAfterAtMS && afterItemKey == zeroItem && afterGID != zero16 {
		afterItemKey = queue.FinalizeItemKey(afterGID)
		if pf, found, rErr := resolvePebblePendingFinFromItemKey(it, afterItemKey, afterLSN, maxValidEpoch); rErr != nil {
			return ColdPendingFinalizeListResult{}, rErr
		} else if found {
			afterAtMS = pf.AtMS
		}
	}

	maxPhys := opts.MaxPhysicalKeys
	var seekKey []byte
	if opts.HasCursor {
		var buf [coldIdxPendingFinScopeKeyLen]byte
		if opts.HasEpochCursor && opts.BeforeEpoch > 1 {
			encodeColdIdxPendingFinScopeKey(&buf, opts.Scope.L4, afterAtMS, afterItemKey, afterLSN, opts.BeforeEpoch-1)
		} else {
			encodeColdIdxPendingFinScopeKey(&buf, opts.Scope.L4, afterAtMS, afterItemKey, afterLSN, 0)
		}
		seekKey = buf[:]
	} else if opts.HasFromMS {
		var buf [coldIdxPendingFinScopeKeyLen]byte
		encodeColdIdxPendingFinScopeKey(&buf, opts.Scope.L4, opts.FromMS, zeroItem, 0, math.MaxUint64)
		seekKey = buf[:]
	} else {
		var buf [coldIdxPrefixLen]byte
		buf[0] = coldIdxPrefixPendingFinScope
		copy(buf[1:17], opts.Scope.L4[:])
		seekKey = buf[:]
	}

	initCap := min(opts.Limit, 64)
	res := ColdPendingFinalizeListResult{
		Entries: make([]ColdPendingFinalize, 0, initCap),
	}
	var (
		curAtMS           int64
		curItemKey        queue.ItemKey
		curLSN            uint64
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompAtMS      int64
		lastCompItemKey   queue.ItemKey
		lastCompLSN       uint64
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterAtMS = lastCompAtMS
			res.NextAfterItemIDHash = lastCompItemKey
			res.NextAfterEnqueueLSN = lastCompLSN
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterAtMS = afterAtMS
			res.NextAfterItemIDHash = afterItemKey
			res.NextAfterEnqueueLSN = afterLSN
			res.NextAfterGroupID = afterGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for ok := it.SeekPrefixGE(seekKey); ok; ok = it.Next() {
		pk := it.Key()
		if len(pk) != coldIdxPendingFinScopeKeyLen || pk[0] != coldIdxPrefixPendingFinScope || !bytes.Equal(pk[1:17], opts.Scope.L4[:]) {
			return ColdPendingFinalizeListResult{}, fmt.Errorf("%w: unexpected pending finalize scope key length %d", ErrColdIndexCorrupt, len(pk))
		}
		atMS := decodeOrderInt64(pk[17:25])
		var itemKey queue.ItemKey
		copy(itemKey[:], pk[25:41])
		enqLSN := binary.BigEndian.Uint64(pk[41:49])
		ep := ^binary.BigEndian.Uint64(pk[49:57])
		if opts.HasFromMS && atMS < opts.FromMS {
			continue
		}
		if opts.HasUntilMS && atMS > opts.UntilMS {
			break
		}
		if opts.HasCursor {
			cmp := comparePendingFinScopeSlot(atMS, itemKey, enqLSN, afterAtMS, afterItemKey, afterLSN)
			if cmp < 0 {
				continue
			}
			if cmp == 0 {
				if !opts.HasEpochCursor || opts.BeforeEpoch <= 1 || ep >= opts.BeforeEpoch {
					continue
				}
			}
		}
		if hasCur && (atMS != curAtMS || itemKey != curItemKey || enqLSN != curLSN) {
			hasLastCompleted = true
			lastCompAtMS = curAtMS
			lastCompItemKey = curItemKey
			lastCompLSN = curLSN
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
			curGID = zero16
		}
		if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
			res.HitPhysicalBudget = true
			res.HasMore = true
			if hasCur && !resolvedCur {
				if lastExaminedEpoch > 1 {
					res.HasNextCursor = true
					res.NextAfterAtMS = curAtMS
					res.NextAfterItemIDHash = curItemKey
					res.NextAfterEnqueueLSN = curLSN
					res.NextAfterGroupID = curGID
					res.HasNextEpochCursor = true
					res.NextBeforeEpoch = lastExaminedEpoch
				} else {
					hasLastCompleted = true
					lastCompAtMS = curAtMS
					lastCompItemKey = curItemKey
					lastCompLSN = curLSN
					lastCompGID = curGID
					setNextCursor()
				}
			} else {
				setNextCursor()
			}
			break
		}
		res.PhysicalKeysExamined++

		if !hasCur || atMS != curAtMS || itemKey != curItemKey || enqLSN != curLSN {
			curAtMS = atMS
			curItemKey = itemKey
			curLSN = enqLSN
			curGID = zero16
			hasCur = true
			resolvedCur = false
			lastExaminedEpoch = 0
		}
		if resolvedCur {
			continue
		}
		lastExaminedEpoch = ep
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		val, valErr := it.ValueAndErr()
		if valErr != nil {
			return ColdPendingFinalizeListResult{}, valErr
		}
		pf, isDel, decErr := decodeColdIdxPendingFinItemVal(itemKey, ep, val)
		if decErr != nil {
			return ColdPendingFinalizeListResult{}, decErr
		}
		resolvedCur = true
		if isDel {
			hasLastCompleted = true
			lastCompAtMS = atMS
			lastCompItemKey = itemKey
			lastCompLSN = enqLSN
			lastCompGID = zero16
			continue
		}
		if pf.Scope.L4 != opts.Scope.L4 || pf.AtMS != atMS || pf.EnqueueLSN != enqLSN {
			return ColdPendingFinalizeListResult{}, fmt.Errorf("%w: pending finalize scope record key/value mismatch", ErrColdIndexCorrupt)
		}
		curGID = pf.GroupID
		if pf.Scope != opts.Scope {
			hasLastCompleted = true
			lastCompAtMS = atMS
			lastCompItemKey = itemKey
			lastCompLSN = enqLSN
			lastCompGID = pf.GroupID
			continue
		}
		if len(res.Entries) == opts.Limit {
			res.HasMore = true
			setNextCursor()
			break
		}
		res.Entries = append(res.Entries, pf)
		hasLastCompleted = true
		lastCompAtMS = atMS
		lastCompItemKey = itemKey
		lastCompLSN = enqLSN
		lastCompGID = pf.GroupID
	}
	if err := it.Error(); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	if res.HasNextCursor && res.NextAfterGroupID == zero16 && res.NextAfterItemIDHash != zeroItem {
		if pf, found, rErr := resolvePebblePendingFinFromItemKey(it, res.NextAfterItemIDHash, res.NextAfterEnqueueLSN, maxValidEpoch); rErr != nil {
			return ColdPendingFinalizeListResult{}, rErr
		} else if found {
			res.NextAfterGroupID = pf.GroupID
		}
	}
	if len(res.Entries) == 0 {
		res.Entries = nil
	}
	return res, nil
}

// scrubPebbleRunPhase performs crash-safe bounded scrub for one run/pending-finalize
// prefix ('t', 'l', 'u', 'v', 'w', 'f', 'k'). When the maxKeys budget runs out
// mid-group while older versions still remain behind a committed delete marker,
// only the older/aborted versions scanned so far are deleted and the masking
// delete marker is retained on disk so a crash between steps never resurrects
// dead records.
func scrubPebbleRunPhase(
	ctx context.Context,
	db *pebble.DB,
	b *pebble.Batch,
	phase uint8,
	nextKey []byte,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	stats *ColdIndexScrubStats,
) (hitBudget bool, outNextKey []byte, deleted int, err error) {
	var (
		prefixByte  byte
		keyLen      int
		groupPreLen int
	)
	switch phase {
	case coldIdxScrubPhaseRun:
		prefixByte = coldIdxPrefixRun
		keyLen = coldIdxRunKeyLen
		groupPreLen = 1 + 16
	case coldIdxScrubPhaseSingletonLock:
		prefixByte = coldIdxPrefixSingletonLock
		keyLen = coldIdxSingletonLockKeyLen
		groupPreLen = 1 + 16 + 16
	case coldIdxScrubPhaseRunItem:
		prefixByte = coldIdxPrefixRunItem
		keyLen = coldIdxRunItemKeyLen
		groupPreLen = 1 + 16
	case coldIdxScrubPhaseRunPtr:
		prefixByte = coldIdxPrefixRunPtr
		keyLen = coldIdxRunPtrKeyLen
		groupPreLen = 1 + 16 + 16
	case coldIdxScrubPhaseRunScopeTS:
		prefixByte = coldIdxPrefixRunScopeTS
		keyLen = coldIdxRunScopeTSKeyLen
		groupPreLen = 1 + 16 + 8 + 16
	case coldIdxScrubPhasePendingFin:
		prefixByte = coldIdxPrefixPendingFin
		keyLen = coldIdxPendingFinKeyLen
		groupPreLen = 1 + 8 + 16
	case coldIdxScrubPhasePendingFinItem:
		prefixByte = coldIdxPrefixPendingFinItem
		keyLen = coldIdxPendingFinItemKeyLen
		groupPreLen = 1 + 16
	case coldIdxScrubPhasePendingFinScope:
		prefixByte = coldIdxPrefixPendingFinScope
		keyLen = coldIdxPendingFinScopeKeyLen
		groupPreLen = 1 + 16 + 8 + 16 + 8
	default:
		return false, nil, 0, nil
	}

	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{prefixByte},
		UpperBound: []byte{prefixByte + 1},
	})
	if err != nil {
		return false, nil, 0, err
	}
	iterClosed := false
	defer func() {
		if !iterClosed {
			_ = it.Close()
		}
	}()

	var ok bool
	if len(nextKey) > 0 {
		ok = it.SeekGE(nextKey)
	} else {
		ok = it.First()
	}

	var curGroupPrefix [64]byte
	hasCurGroup := false
	sawValidInRange := false
	var retainedDeleteMarker []byte
	var olderDeletes [][]byte

	flushDeletes := func(includeMarker bool) error {
		for _, dk := range olderDeletes {
			if err := b.Delete(dk, nil); err != nil {
				return err
			}
			deleted++
		}
		olderDeletes = olderDeletes[:0]
		if includeMarker && len(retainedDeleteMarker) > 0 {
			if err := b.Delete(retainedDeleteMarker, nil); err != nil {
				return err
			}
			deleted++
		}
		retainedDeleteMarker = nil
		hasCurGroup = false
		sawValidInRange = false
		return nil
	}

	makeGroupMaxEpochKey := func() []byte {
		k := make([]byte, keyLen)
		copy(k[:groupPreLen], curGroupPrefix[:groupPreLen])
		binary.BigEndian.PutUint64(k[groupPreLen:keyLen], ^maxEpoch)
		return k
	}

	decodeIsDeleted := func(pk, val []byte, ep uint64) (bool, error) {
		switch phase {
		case coldIdxScrubPhaseRun:
			var gid [16]byte
			copy(gid[:], pk[1:17])
			_, isDel, decErr := decodeColdIdxRunVal(gid, ep, val)
			return isDel, decErr
		case coldIdxScrubPhaseSingletonLock, coldIdxScrubPhaseRunItem:
			_, isDel, decErr := decodeColdIdxOwnerVal(val)
			return isDel, decErr
		case coldIdxScrubPhaseRunPtr, coldIdxScrubPhaseRunScopeTS:
			return decodeColdIdxPresenceVal(val)
		case coldIdxScrubPhasePendingFin:
			enqLSN := binary.BigEndian.Uint64(pk[1:9])
			var gid [16]byte
			copy(gid[:], pk[9:25])
			_, isDel, decErr := decodeColdIdxPendingFinVal(enqLSN, gid, ep, val)
			return isDel, decErr
		case coldIdxScrubPhasePendingFinItem:
			var ik queue.ItemKey
			copy(ik[:], pk[1:17])
			_, isDel, decErr := decodeColdIdxPendingFinItemVal(ik, ep, val)
			return isDel, decErr
		case coldIdxScrubPhasePendingFinScope:
			var ik queue.ItemKey
			copy(ik[:], pk[25:41])
			_, isDel, decErr := decodeColdIdxPendingFinItemVal(ik, ep, val)
			return isDel, decErr
		default:
			return false, nil
		}
	}

	for ok {
		pk := it.Key()
		if len(pk) != keyLen || pk[0] != prefixByte {
			return false, nil, 0, fmt.Errorf("%w: unexpected scrub key length %d for prefix %q", ErrColdIndexCorrupt, len(pk), prefixByte)
		}

		if !hasCurGroup || !bytes.Equal(pk[:groupPreLen], curGroupPrefix[:groupPreLen]) {
			if hasCurGroup {
				if err := flushDeletes(true); err != nil {
					return false, nil, 0, err
				}
				if stats.Scanned >= maxKeys {
					nk := bytes.Clone(pk[:groupPreLen])
					if err := it.Error(); err != nil {
						return false, nil, 0, err
					}
					iterClosed = true
					if err := it.Close(); err != nil {
						return false, nil, 0, err
					}
					return true, nk, deleted, nil
				}
			}
			if err := ctx.Err(); err != nil {
				return false, nil, 0, err
			}
			copy(curGroupPrefix[:groupPreLen], pk[:groupPreLen])
			hasCurGroup = true
			sawValidInRange = false
			retainedDeleteMarker = nil
			olderDeletes = olderDeletes[:0]
		}

		stats.Scanned++
		ep := ^binary.BigEndian.Uint64(pk[groupPreLen:keyLen])

		if ep > maxEpoch {
			if stats.Scanned >= maxKeys {
				// Skip any remaining > maxEpoch versions of this group on next step.
				nk := makeGroupMaxEpochKey()
				if err := it.Error(); err != nil {
					return false, nil, 0, err
				}
				iterClosed = true
				if err := it.Close(); err != nil {
					return false, nil, 0, err
				}
				return true, nk, deleted, nil
			}
			ok = it.Next()
			continue
		}

		if IsEpochAborted(ep, aborted) {
			olderDeletes = append(olderDeletes, bytes.Clone(pk))
		} else {
			val, valErr := it.ValueAndErr()
			if valErr != nil {
				return false, nil, 0, valErr
			}
			isDel, decErr := decodeIsDeleted(pk, val, ep)
			if decErr != nil {
				return false, nil, 0, decErr
			}
			if sawValidInRange {
				olderDeletes = append(olderDeletes, bytes.Clone(pk))
			} else {
				sawValidInRange = true
				if isDel {
					retainedDeleteMarker = bytes.Clone(pk)
				}
			}
		}

		// Mid-group bounded stop: only stop once at least one older/aborted
		// version is queued for deletion so even maxKeys == 1 makes strict
		// forward progress while keeping retainedDeleteMarker intact on disk.
		if stats.Scanned >= maxKeys && len(olderDeletes) > 0 {
			ok = it.Next()
			if err := it.Error(); err != nil {
				return false, nil, 0, err
			}
			if ok {
				nextPK := it.Key()
				if len(nextPK) != keyLen || nextPK[0] != prefixByte {
					return false, nil, 0, fmt.Errorf("%w: unexpected scrub key length %d for prefix %q", ErrColdIndexCorrupt, len(nextPK), prefixByte)
				}
				if bytes.Equal(nextPK[:groupPreLen], curGroupPrefix[:groupPreLen]) {
					// More older versions remain in this group: delete only
					// olderDeletes, RETAIN retainedDeleteMarker, and resume at G + ^maxEpoch.
					nk := makeGroupMaxEpochKey()
					if err := flushDeletes(false); err != nil {
						return false, nil, 0, err
					}
					iterClosed = true
					if err := it.Close(); err != nil {
						return false, nil, 0, err
					}
					return true, nk, deleted, nil
				}
				// Group is complete: delete olderDeletes AND retainedDeleteMarker atomically.
				nk := bytes.Clone(nextPK[:groupPreLen])
				if err := flushDeletes(true); err != nil {
					return false, nil, 0, err
				}
				iterClosed = true
				if err := it.Close(); err != nil {
					return false, nil, 0, err
				}
				return true, nk, deleted, nil
			}
			// End of prefix: delete olderDeletes AND retainedDeleteMarker atomically.
			if err := flushDeletes(true); err != nil {
				return false, nil, 0, err
			}
			iterClosed = true
			if err := it.Close(); err != nil {
				return false, nil, 0, err
			}
			return false, nil, deleted, nil
		}

		ok = it.Next()
	}

	if err := it.Error(); err != nil {
		return false, nil, 0, err
	}
	if hasCurGroup {
		if err := flushDeletes(true); err != nil {
			return false, nil, 0, err
		}
	}
	iterClosed = true
	if err := it.Close(); err != nil {
		return false, nil, 0, err
	}
	return false, nil, deleted, nil
}
