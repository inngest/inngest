package outbox

import (
	"bytes"
	"errors"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// ApplyStageIntent validates intent against localPartID and writes it
// atomically into the source mutation's Txn.
//
// Rejects foreign intents (intent.Key.SourcePartID != localPartID) with
// ErrWrongPartition, already-resolved or retired opIDs (SourceOpID <=
// SourceAckedThrough or present in the sparse resolved set) with
// ErrOpAlreadyResolved, duplicate pending intents at (DestPartID, SourceOpID)
// with ErrDuplicateIntent, and staging over an active pending-anchor guard
// with ErrAnchorAlreadyPending.
func ApplyStageIntent(tx Txn, localPartID partition.PartitionID, intent Intent) error {
	if tx == nil {
		return fmt.Errorf("%w: nil txn", ErrInvalidIntent)
	}
	if !localPartID.Valid() {
		return partition.ErrInvalidPartitionID
	}
	encoded, err := EncodeIntent(intent)
	if err != nil {
		return err
	}
	if intent.Key.SourcePartID != localPartID {
		return fmt.Errorf("%w: intent source %d != local partition %d", ErrWrongPartition, intent.Key.SourcePartID, localPartID)
	}

	curAcked, err := SourceAckedThrough(tx, intent.DestPartID)
	if err != nil {
		return err
	}
	if intent.Key.SourceOpID <= curAcked {
		return fmt.Errorf("%w: dest=%d op=%d ackedThrough=%d", ErrOpAlreadyResolved, intent.DestPartID, intent.Key.SourceOpID, curAcked)
	}
	var skBuf [srcResolvedSparseKeyLen]byte
	rawSparse, inSparse, err := tx.Get(encodeSrcResolvedSparseKey(&skBuf, intent.DestPartID, intent.Key.SourceOpID))
	if err != nil {
		return err
	}
	if inSparse {
		if len(rawSparse) != 1 || rawSparse[0] != 1 {
			return fmt.Errorf("%w: invalid sparse resolved marker value", ErrCorruptRecord)
		}
		return fmt.Errorf("%w: dest=%d op=%d", ErrOpAlreadyResolved, intent.DestPartID, intent.Key.SourceOpID)
	}

	var pkBuf [pendingIntentKeyLen]byte
	pk := encodePendingKey(&pkBuf, intent.DestPartID, intent.Key.SourceOpID)
	_, exists, err := tx.Get(pk)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%w: dest=%d op=%d", ErrDuplicateIntent, intent.DestPartID, intent.Key.SourceOpID)
	}

	var akBuf [1 + MaxAnchorKeyBytes]byte
	var ak []byte
	if len(intent.AnchorKey) > 0 {
		ak = encodeAnchorKey(&akBuf, intent.AnchorKey)
		_, hasGuard, gErr := HasPendingAnchor(tx, intent.AnchorKey)
		if gErr != nil {
			return gErr
		}
		if hasGuard {
			return fmt.Errorf("%w: op=%d", ErrAnchorAlreadyPending, intent.Key.SourceOpID)
		}
	}

	dst := unwrapBatchWriter(tx)
	if err := dst.Set(pk, encoded); err != nil {
		return err
	}
	if len(ak) > 0 {
		var gvBuf [anchorGuardValueLen]byte
		if err := dst.Set(ak, encodeAnchorGuardValue(&gvBuf, intent.DestPartID, intent.Key.SourceOpID)); err != nil {
			return err
		}
	}
	emitTrace(tx, TraceEvent{
		Kind:       TraceStageIntent,
		Key:        intent.Key,
		OpID:       intent.Key.SourceOpID,
		PartSeq:    intent.Key.SourceOpID,
		DestPartID: intent.DestPartID,
		AnchorKey:  intent.AnchorKey,
	})
	return nil
}

// ApplyImplicitCommit clears any pending-anchor guard for anchorKey without
// resolving the attached outbox intent, emitting TraceGuardCleared.
//
// Non-delivery-proving writes on a pending anchor (such as UpdateMeta) should
// wait on WaiterHub until resolution or return a retryable pending error rather
// than clearing the guard early, so a destination rejection cannot leave an
// orphaned live anchor. Only delivery-proving writes (such as worker SaveStep)
// should call ApplyImplicitCommitResolve.
func ApplyImplicitCommit(tx Txn, anchorKey []byte) error {
	if tx == nil {
		return fmt.Errorf("%w: nil txn", ErrInvalidIntent)
	}
	if len(anchorKey) == 0 {
		return nil
	}
	if len(anchorKey) > MaxAnchorKeyBytes {
		return fmt.Errorf("%w: anchor key length %d exceeds max %d", ErrInvalidIntent, len(anchorKey), MaxAnchorKeyBytes)
	}
	var akBuf [1 + MaxAnchorKeyBytes]byte
	if err := unwrapBatchWriter(tx).Delete(encodeAnchorKey(&akBuf, anchorKey)); err != nil {
		return err
	}
	emitTrace(tx, TraceEvent{
		Kind:      TraceGuardCleared,
		AnchorKey: anchorKey,
	})
	return nil
}

// ApplyImplicitCommitResolve atomically clears the pending-anchor guard for
// anchorKey and resolves its attached pending outbox intent in a single batch,
// matching FirstAnchorMutation in OutboxOutcome.tla.
//
// Callers may invoke ApplyImplicitCommitResolve only on mutations that prove
// the destination accepted the intent (for example a worker SaveStep that
// could only execute after the start job was enqueued). Non-delivery-proving
// writes on a pending anchor should wait on WaiterHub until resolution or
// return a retryable pending error.
//
// Requires outcome.Code == OutcomeAccepted (returning ErrInvalidOutcome
// otherwise) and verifies intent.Key.SourcePartID == localPartID (else
// ErrWrongPartition). If no pending-anchor guard exists for anchorKey or the
// guard belongs to a different (destPartID, opID), returns (false, curAcked,
// nil) with no mutations. If a matching guard exists but the pending intent
// was already resolved (an orphaned guard), fails closed with ErrCorruptRecord.
func ApplyImplicitCommitResolve(
	tx Txn,
	localPartID partition.PartitionID,
	destPartID partition.PartitionID,
	key OpKey,
	anchorKey []byte,
	outcome Outcome,
) (committed bool, retiredThrough partition.PartitionSeq, err error) {
	if tx == nil {
		return false, 0, fmt.Errorf("%w: nil txn", ErrInvalidIntent)
	}
	if !localPartID.Valid() || !destPartID.Valid() {
		return false, 0, partition.ErrInvalidPartitionID
	}
	if !key.Valid() {
		return false, 0, ErrInvalidOpKey
	}
	if key.SourcePartID != localPartID {
		return false, 0, fmt.Errorf("%w: op source %d != local partition %d", ErrWrongPartition, key.SourcePartID, localPartID)
	}
	opID := key.SourceOpID
	if err := outcome.Validate(); err != nil {
		return false, 0, err
	}
	if outcome.Code != OutcomeAccepted {
		return false, 0, fmt.Errorf("%w: ApplyImplicitCommitResolve requires OutcomeAccepted", ErrInvalidOutcome)
	}
	if len(anchorKey) > MaxAnchorKeyBytes {
		return false, 0, fmt.Errorf("%w: anchor key length %d exceeds max %d", ErrInvalidIntent, len(anchorKey), MaxAnchorKeyBytes)
	}
	curAcked, err := SourceAckedThrough(tx, destPartID)
	if err != nil {
		return false, 0, err
	}
	if len(anchorKey) == 0 {
		return false, curAcked, nil
	}
	guardDest, guardOpID, hasGuard, err := PendingAnchor(tx, anchorKey)
	if err != nil {
		return false, 0, err
	}
	if !hasGuard || guardDest != destPartID || guardOpID != opID {
		return false, curAcked, nil
	}

	ov := NewOverlay(tx, tx)
	defer ov.Discard()

	intent, newAcked, newlyResolved, err := resolveOpStaged(tx, ov, localPartID, destPartID, opID, outcome, true, false, anchorKey)
	if err != nil {
		return false, 0, err
	}
	if !newlyResolved {
		return false, 0, fmt.Errorf("%w: orphan anchor guard for already-resolved opID %d dest %d", ErrCorruptRecord, opID, destPartID)
	}
	if err := ov.Flush(); err != nil {
		return false, 0, err
	}

	evKey := intent.Key
	if !evKey.Valid() {
		evKey = key
	}
	emitTrace(tx, TraceEvent{
		Kind:           TraceImplicitCommit,
		Key:            evKey,
		OpID:           opID,
		DestPartID:     destPartID,
		AnchorKey:      anchorKey,
		Outcome:        outcome,
		RetiredThrough: newAcked,
	})
	return true, newAcked, nil
}

// ApplyAbortPending executes a single-batch guarded abort matching
// SrcAbortPending in OutboxOutcome.tla:
//
//   - Requires outcome.Code == OutcomeRejected (returning ErrInvalidOutcome
//     otherwise) and verifies intent.Key.SourcePartID == localPartID (else
//     ErrWrongPartition).
//   - Reads the authoritative anchor key directly from the stored pending
//     intent (0x50|dest|op) and invokes onAbort only if the pending-anchor
//     guard currently exists and still matches (destPartID, opID) (setting
//     aborted = true). If the guard was already cleared or reused by a newer
//     opID, onAbort is not invoked and the newer guard is preserved.
//   - Resolves the pending intent (deleting 0x50|dest|op and advancing durable
//     AckedThroughOpID) atomically in the same batch.
func ApplyAbortPending(
	tx Txn,
	localPartID partition.PartitionID,
	destPartID partition.PartitionID,
	key OpKey,
	outcome Outcome,
	onAbort func(Txn) error,
) (aborted bool, retiredThrough partition.PartitionSeq, err error) {
	if tx == nil {
		return false, 0, fmt.Errorf("%w: nil txn", ErrInvalidIntent)
	}
	if !localPartID.Valid() || !destPartID.Valid() {
		return false, 0, partition.ErrInvalidPartitionID
	}
	if !key.Valid() {
		return false, 0, ErrInvalidOpKey
	}
	if key.SourcePartID != localPartID {
		return false, 0, fmt.Errorf("%w: op source %d != local partition %d", ErrWrongPartition, key.SourcePartID, localPartID)
	}
	opID := key.SourceOpID
	if err := outcome.Validate(); err != nil {
		return false, 0, err
	}
	if outcome.Code != OutcomeRejected {
		return false, 0, fmt.Errorf("%w: ApplyAbortPending requires OutcomeRejected", ErrInvalidOutcome)
	}

	resOv := NewOverlay(tx, tx)
	defer resOv.Discard()

	// Validate and stage pending-intent resolution first so validation failures
	// never invoke onAbort, and read the authoritative anchorKey from the
	// stored pending intent.
	intent, newAcked, newlyResolved, err := resolveOpStaged(tx, resOv, localPartID, destPartID, opID, outcome, false, true, nil)
	if err != nil {
		return false, 0, err
	}

	var canAbort bool
	if newlyResolved && len(intent.AnchorKey) > 0 {
		guardDest, guardOpID, hasGuard, gErr := PendingAnchor(tx, intent.AnchorKey)
		if gErr != nil {
			return false, 0, gErr
		}
		canAbort = hasGuard && guardDest == destPartID && guardOpID == opID
	}

	abortOv := NewOverlay(tx, tx)
	defer abortOv.Discard()
	if canAbort {
		if onAbort != nil {
			if err := onAbort(abortOv); err != nil {
				return false, 0, err
			}
		}
		aborted = true
	}

	if err := abortOv.Flush(); err != nil {
		return false, 0, err
	}
	if err := resOv.Flush(); err != nil {
		return false, 0, err
	}

	evKey := intent.Key
	if !evKey.Valid() {
		evKey = key
	}
	emitTrace(tx, TraceEvent{
		Kind:           TraceAbortPending,
		Key:            evKey,
		OpID:           opID,
		DestPartID:     destPartID,
		AnchorKey:      intent.AnchorKey,
		Outcome:        outcome,
		Aborted:        aborted,
		RetiredThrough: newAcked,
	})
	return aborted, newAcked, nil
}

// ApplyResolution records terminal resolution of (destPartID, opID) on the
// source partition:
//   - Verifies intent.Key.SourcePartID == localPartID (else ErrWrongPartition).
//   - Deletes the pending intent (0x50|dest|op) and any matching pending-anchor
//     guard (0x51|intent.AnchorKey).
//   - Advances durable per-destination AckedThroughOpID (0x52) across
//     non-outbox PartitionSeq gaps strictly below the smallest remaining pending
//     intent for destPartID in O(log N + k), coalescing and point-deleting
//     covered sparse resolved IDs (0x53) in the same batch with zero Pebble
//     range tombstones.
//   - Rejects OutcomeRejected on anchored intents with ErrAnchorRequiresAbort;
//     callers must use ApplyAbortPending for rejected anchored intents.
//
// Applying resolution for an already-resolved opID is an idempotent no-op.
func ApplyResolution(
	tx Txn,
	localPartID partition.PartitionID,
	destPartID partition.PartitionID,
	key OpKey,
	outcome Outcome,
) (retiredThrough partition.PartitionSeq, err error) {
	if tx == nil {
		return 0, fmt.Errorf("%w: nil txn", ErrInvalidIntent)
	}
	if !localPartID.Valid() || !destPartID.Valid() {
		return 0, partition.ErrInvalidPartitionID
	}
	if !key.Valid() {
		return 0, ErrInvalidOpKey
	}
	if key.SourcePartID != localPartID {
		return 0, fmt.Errorf("%w: op source %d != local partition %d", ErrWrongPartition, key.SourcePartID, localPartID)
	}
	opID := key.SourceOpID
	if err := outcome.Validate(); err != nil {
		return 0, err
	}

	ov := NewOverlay(tx, tx)
	defer ov.Discard()

	intent, newAcked, newlyResolved, err := resolveOpStaged(tx, ov, localPartID, destPartID, opID, outcome, false, false, nil)
	if err != nil {
		return 0, err
	}
	if newlyResolved {
		if err := ov.Flush(); err != nil {
			return 0, err
		}
		emitTrace(tx, TraceEvent{
			Kind:           TraceResolution,
			Key:            intent.Key,
			OpID:           opID,
			DestPartID:     destPartID,
			AnchorKey:      intent.AnchorKey,
			Outcome:        outcome,
			RetiredThrough: newAcked,
		})
	}
	return newAcked, nil
}

// resolveOpStaged validates and stages source resolution mutations for
// (destPartID, opID) using key-only scans and point deletes (zero Pebble range
// tombstones).
func resolveOpStaged(
	r PartitionReader,
	dst BatchWriter,
	localPartID partition.PartitionID,
	destPartID partition.PartitionID,
	opID partition.PartitionSeq,
	outcome Outcome,
	checkAnchor bool,
	allowAnchoredReject bool,
	expectedAnchor []byte,
) (intent Intent, newAcked partition.PartitionSeq, newlyResolved bool, err error) {
	curAcked, err := SourceAckedThrough(r, destPartID)
	if err != nil {
		return Intent{}, 0, false, err
	}

	var pkBuf [pendingIntentKeyLen]byte
	pendingKey := encodePendingKey(&pkBuf, destPartID, opID)
	rawPending, found, err := r.Get(pendingKey)
	if err != nil {
		return Intent{}, 0, false, err
	}
	if !found {
		if opID <= curAcked {
			return Intent{}, curAcked, false, nil
		}
		var skBuf [srcResolvedSparseKeyLen]byte
		rawSparse, inSparse, sErr := r.Get(encodeSrcResolvedSparseKey(&skBuf, destPartID, opID))
		if sErr != nil {
			return Intent{}, 0, false, sErr
		}
		if inSparse {
			if len(rawSparse) != 1 || rawSparse[0] != 1 {
				return Intent{}, 0, false, fmt.Errorf("%w: invalid sparse resolved marker value", ErrCorruptRecord)
			}
			return Intent{}, curAcked, false, nil
		}
		return Intent{}, curAcked, false, fmt.Errorf("%w: opID=%d dest=%d", ErrPendingIntentNotFound, opID, destPartID)
	}

	intent, err = DecodeIntent(rawPending)
	if err != nil {
		return Intent{}, 0, false, err
	}
	if intent.Key.SourcePartID != localPartID {
		return Intent{}, 0, false, fmt.Errorf("%w: pending intent source %d != local partition %d", ErrWrongPartition, intent.Key.SourcePartID, localPartID)
	}
	if intent.Key.SourceOpID != opID {
		return Intent{}, 0, false, fmt.Errorf("%w: pending intent opID %d != key opID %d", ErrCorruptRecord, intent.Key.SourceOpID, opID)
	}
	if intent.DestPartID != destPartID {
		return Intent{}, 0, false, fmt.Errorf("%w: pending intent dest %d != %d", ErrCorruptRecord, intent.DestPartID, destPartID)
	}
	if checkAnchor && !bytes.Equal(expectedAnchor, intent.AnchorKey) {
		return Intent{}, 0, false, fmt.Errorf("%w: anchor key mismatch for opID %d", ErrInvalidIntent, opID)
	}
	if !allowAnchoredReject && outcome.Code == OutcomeRejected && len(intent.AnchorKey) > 0 {
		return Intent{}, 0, false, fmt.Errorf("%w: opID=%d", ErrAnchorRequiresAbort, opID)
	}

	// Delete the pending intent and any pending-anchor guard still owned by (destPartID, opID).
	if err := dst.Delete(pendingKey); err != nil {
		return Intent{}, 0, false, err
	}
	if len(intent.AnchorKey) > 0 {
		guardDest, guardOpID, hasGuard, gErr := PendingAnchor(r, intent.AnchorKey)
		if gErr != nil {
			return Intent{}, 0, false, gErr
		}
		if hasGuard && guardDest == destPartID && guardOpID == opID {
			var akBuf [1 + MaxAnchorKeyBytes]byte
			if err := dst.Delete(encodeAnchorKey(&akBuf, intent.AnchorKey)); err != nil {
				return Intent{}, 0, false, err
			}
		}
	}

	// Find minPending targeting destPartID via key-only scan starting at
	// 0x50 | destPartID | (curAcked+1). Visits at most 2 keys (opID itself
	// and the smallest remaining pending opID for destPartID) without touching
	// any other destination or reading values.
	var minPending partition.PartitionSeq
	hasPending := false
	if curAcked < math.MaxUint64 {
		var pStartBuf [pendingIntentKeyLen]byte
		var pPfxBuf [pendingPrefixLen]byte
		pStart := encodePendingKey(&pStartBuf, destPartID, curAcked+1)
		pEnd := prefixUpperBound(encodePendingPrefix(&pPfxBuf, destPartID))
		scanErr := r.ScanKeys(pStart, pEnd, func(k []byte) error {
			dPart, pOpID, kErr := decodePendingKey(k)
			if kErr != nil {
				return kErr
			}
			if dPart != destPartID {
				return fmt.Errorf("%w: pending key dest %d != %d", ErrCorruptRecord, dPart, destPartID)
			}
			if pOpID == opID {
				return nil
			}
			minPending = pOpID
			hasPending = true
			return ErrStopScan
		})
		if scanErr != nil && !errors.Is(scanErr, ErrStopScan) {
			return Intent{}, 0, false, scanErr
		}
	}

	// Compute the new contiguous watermark using only sparse resolved keys
	// strictly inside [curAcked+1, minPending) (or [curAcked+1, +inf) when no
	// pending intents remain for destPartID) and collect them for point deletion.
	newAcked = curAcked
	if (!hasPending || opID < minPending) && opID > newAcked {
		newAcked = opID
	}

	var sparseToDelete [][]byte
	if curAcked < math.MaxUint64 && (!hasPending || curAcked+1 < minPending) {
		var sStartBuf [srcResolvedSparseKeyLen]byte
		var sEndBuf [srcResolvedSparseKeyLen]byte
		var sPfxBuf [srcResolvedPrefixLen]byte
		sparseStart := encodeSrcResolvedSparseKey(&sStartBuf, destPartID, curAcked+1)
		var sparseEnd []byte
		if hasPending {
			sparseEnd = encodeSrcResolvedSparseKey(&sEndBuf, destPartID, minPending)
		} else {
			sparseEnd = prefixUpperBound(encodeSrcResolvedSparsePrefix(&sPfxBuf, destPartID))
		}
		scanErr := r.ScanKeys(sparseStart, sparseEnd, func(k []byte) error {
			dPart, rOpID, kErr := decodeSrcResolvedSparseKey(k)
			if kErr != nil {
				return kErr
			}
			if dPart != destPartID {
				return fmt.Errorf("%w: sparse resolved dest %d != %d", ErrCorruptRecord, dPart, destPartID)
			}
			kc := make([]byte, len(k))
			copy(kc, k)
			sparseToDelete = append(sparseToDelete, kc)
			if rOpID > newAcked {
				newAcked = rOpID
			}
			return nil
		})
		if scanErr != nil {
			return Intent{}, 0, false, scanErr
		}
	}

	if newAcked > curAcked {
		var ackKeyBuf [ackedThroughKeyLen]byte
		var ackValBuf [seqValueLen]byte
		if err := dst.Set(encodeAckedThroughKey(&ackKeyBuf, destPartID), encodeSeqValue(&ackValBuf, newAcked)); err != nil {
			return Intent{}, 0, false, err
		}
	}
	for _, k := range sparseToDelete {
		if err := dst.Delete(k); err != nil {
			return Intent{}, 0, false, err
		}
	}
	if opID > newAcked {
		var skBuf [srcResolvedSparseKeyLen]byte
		if err := dst.Set(encodeSrcResolvedSparseKey(&skBuf, destPartID, opID), sparseResolvedMarker); err != nil {
			return Intent{}, 0, false, err
		}
	}

	return intent, newAcked, true, nil
}

// PendingIntent reads a single pending outbox intent by (destPartID, opID) in
// O(1) without scanning other pending intents. Returns (Intent{}, false, nil)
// if no pending intent exists at that key.
func PendingIntent(r PartitionReader, destPartID partition.PartitionID, opID partition.PartitionSeq) (Intent, bool, error) {
	if r == nil {
		return Intent{}, false, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if !destPartID.Valid() {
		return Intent{}, false, partition.ErrInvalidPartitionID
	}
	if !opID.Valid() {
		return Intent{}, false, ErrInvalidOpKey
	}
	var pkBuf [pendingIntentKeyLen]byte
	raw, found, err := r.Get(encodePendingKey(&pkBuf, destPartID, opID))
	if err != nil || !found {
		return Intent{}, false, err
	}
	intent, err := DecodeIntent(raw)
	if err != nil {
		return Intent{}, false, err
	}
	if intent.DestPartID != destPartID || intent.Key.SourceOpID != opID {
		return Intent{}, false, fmt.Errorf("%w: pending intent (%d,%d) != key (%d,%d)", ErrCorruptRecord, intent.DestPartID, intent.Key.SourceOpID, destPartID, opID)
	}
	return intent, true, nil
}

// PendingIntents returns up to limit unresolved intents in ascending
// (DestPartID, SourceOpID) order. When limit <= 0, all pending intents are
// returned.
func PendingIntents(r PartitionReader, limit int) ([]Intent, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	var out []Intent
	err := r.ScanPrefix(srcPendingPrefixAll, func(k, v []byte) error {
		dPart, opID, kErr := decodePendingKey(k)
		if kErr != nil {
			return kErr
		}
		intent, dErr := DecodeIntent(v)
		if dErr != nil {
			return dErr
		}
		if intent.DestPartID != dPart || intent.Key.SourceOpID != opID {
			return fmt.Errorf("%w: pending intent (%d,%d) != key (%d,%d)", ErrCorruptRecord, intent.DestPartID, intent.Key.SourceOpID, dPart, opID)
		}
		out = append(out, intent)
		if limit > 0 && len(out) >= limit {
			return ErrStopScan
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrStopScan) {
		return nil, err
	}
	return out, nil
}

// PendingIntentsForDest returns up to limit unresolved intents targeting
// destPartID in strictly ascending SourceOpID order. When limit <= 0, all
// pending intents for destPartID are returned.
func PendingIntentsForDest(r PartitionReader, destPartID partition.PartitionID, limit int) ([]Intent, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if !destPartID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	var pfxBuf [pendingPrefixLen]byte
	var out []Intent
	err := r.ScanPrefix(encodePendingPrefix(&pfxBuf, destPartID), func(k, v []byte) error {
		dPart, opID, kErr := decodePendingKey(k)
		if kErr != nil {
			return kErr
		}
		intent, dErr := DecodeIntent(v)
		if dErr != nil {
			return dErr
		}
		if dPart != destPartID || intent.DestPartID != destPartID || intent.Key.SourceOpID != opID {
			return fmt.Errorf("%w: pending intent (%d,%d) != key (%d,%d)", ErrCorruptRecord, intent.DestPartID, intent.Key.SourceOpID, dPart, opID)
		}
		out = append(out, intent)
		if limit > 0 && len(out) >= limit {
			return ErrStopScan
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrStopScan) {
		return nil, err
	}
	return out, nil
}

// PendingIntentsFair scans pending intents fairly across destinations starting
// at startDestPartID (wrapping around once if needed), taking at most
// perDestLimit intents per destination and at most totalLimit intents overall.
// Returns the collected intents and the next destination cursor for round-robin
// scheduling so one backlogged destination cannot starve others.
func PendingIntentsFair(
	r PartitionReader,
	startDestPartID partition.PartitionID,
	perDestLimit int,
	totalLimit int,
) (intents []Intent, nextStartDest partition.PartitionID, err error) {
	if r == nil {
		return nil, 0, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if perDestLimit <= 0 {
		perDestLimit = 1
	}

	allEnd := prefixUpperBound(srcPendingPrefixAll)
	var out []Intent
	var lastDest partition.PartitionID
	wrapped := false

	scanSegment := func(segStart, segEnd []byte) error {
		cursor := segStart
		for {
			if totalLimit > 0 && len(out) >= totalLimit {
				return nil
			}
			var curDest partition.PartitionID
			foundDest := false
			kErr := r.ScanKeys(cursor, segEnd, func(k []byte) error {
				dPart, _, dErr := decodePendingKey(k)
				if dErr != nil {
					return dErr
				}
				curDest = dPart
				foundDest = true
				return ErrStopScan
			})
			if kErr != nil && !errors.Is(kErr, ErrStopScan) {
				return kErr
			}
			if !foundDest {
				return nil
			}

			want := perDestLimit
			if totalLimit > 0 && totalLimit-len(out) < want {
				want = totalLimit - len(out)
			}
			destIntents, dErr := PendingIntentsForDest(r, curDest, want)
			if dErr != nil {
				return dErr
			}
			out = append(out, destIntents...)
			lastDest = curDest

			if curDest == math.MaxUint64 {
				return nil
			}
			var nextBuf [pendingPrefixLen]byte
			cursor = encodePendingPrefix(&nextBuf, curDest+1)
			if segEnd != nil && bytes.Compare(cursor, segEnd) >= 0 {
				return nil
			}
		}
	}

	if startDestPartID == 0 {
		if err := scanSegment(srcPendingPrefixAll, allEnd); err != nil {
			return nil, 0, err
		}
	} else {
		var startBuf [pendingPrefixLen]byte
		startKey := encodePendingPrefix(&startBuf, startDestPartID)
		if err := scanSegment(startKey, allEnd); err != nil {
			return nil, 0, err
		}
		if totalLimit <= 0 || len(out) < totalLimit {
			wrapped = true
			if err := scanSegment(srcPendingPrefixAll, startKey); err != nil {
				return nil, 0, err
			}
		}
	}

	if lastDest == 0 || lastDest == math.MaxUint64 {
		return out, 0, nil
	}
	if wrapped && lastDest+1 >= startDestPartID {
		return out, 0, nil
	}
	return out, lastDest + 1, nil
}

// SourceAckedThrough returns the durable contiguous resolution watermark for
// destPartID on the source partition (0 if no op has been resolved yet).
func SourceAckedThrough(r PartitionReader, destPartID partition.PartitionID) (partition.PartitionSeq, error) {
	if r == nil {
		return 0, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if !destPartID.Valid() {
		return 0, partition.ErrInvalidPartitionID
	}
	var kBuf [ackedThroughKeyLen]byte
	raw, found, err := r.Get(encodeAckedThroughKey(&kBuf, destPartID))
	if err != nil || !found {
		return 0, err
	}
	return decodeSeqValue(raw)
}

// SourceSparseResolved returns all sparse resolved opIDs (> AckedThroughOpID)
// persisted for destPartID in ascending order.
func SourceSparseResolved(r PartitionReader, destPartID partition.PartitionID) ([]partition.PartitionSeq, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if !destPartID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	var pfxBuf [srcResolvedPrefixLen]byte
	var out []partition.PartitionSeq
	err := r.ScanPrefix(encodeSrcResolvedSparsePrefix(&pfxBuf, destPartID), func(k, v []byte) error {
		dPart, rOpID, kErr := decodeSrcResolvedSparseKey(k)
		if kErr != nil {
			return kErr
		}
		if dPart != destPartID {
			return fmt.Errorf("%w: sparse resolved dest %d != %d", ErrCorruptRecord, dPart, destPartID)
		}
		if len(v) != 1 || v[0] != 1 {
			return fmt.Errorf("%w: invalid sparse resolved marker value", ErrCorruptRecord)
		}
		out = append(out, rOpID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// PendingAnchor reports whether anchorKey currently has an active
// pending-anchor guard and returns the authoritative (destPartID, opID)
// required for ApplyImplicitCommitResolve.
func PendingAnchor(r PartitionReader, anchorKey []byte) (destPartID partition.PartitionID, opID partition.PartitionSeq, found bool, err error) {
	if r == nil {
		return 0, 0, false, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if len(anchorKey) == 0 {
		return 0, 0, false, nil
	}
	if len(anchorKey) > MaxAnchorKeyBytes {
		return 0, 0, false, fmt.Errorf("%w: anchor key length %d exceeds max %d", ErrInvalidIntent, len(anchorKey), MaxAnchorKeyBytes)
	}
	var akBuf [1 + MaxAnchorKeyBytes]byte
	raw, found, err := r.Get(encodeAnchorKey(&akBuf, anchorKey))
	if err != nil || !found {
		return 0, 0, false, err
	}
	destPartID, opID, err = decodeAnchorGuardValue(raw)
	if err != nil {
		return 0, 0, false, err
	}
	return destPartID, opID, true, nil
}

// HasPendingAnchor reports whether anchorKey currently has an active
// pending-anchor guard and returns the owning SourceOpID.
func HasPendingAnchor(r PartitionReader, anchorKey []byte) (partition.PartitionSeq, bool, error) {
	_, opID, found, err := PendingAnchor(r, anchorKey)
	return opID, found, err
}
