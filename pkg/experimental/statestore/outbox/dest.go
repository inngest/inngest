package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// DestHandler executes one domain outbox action inside the destination
// partition's atomic Apply batch.
//
// Rules for handlers:
//   - Read and write all domain mutations (including any chained
//     ApplyStageIntent using destPartSeq as SourceOpID) through tx.
//     ApplyDelivery wraps the caller's Txn in a child RYOW Overlay so handlers
//     observe their own staged writes, and staged writes plus buffered chained
//     trace events commit only on OutcomeAccepted.
//   - Return Accepted(...) when domain mutations should commit atomically with
//     the Accepted sparse outcome.
//   - Return Rejected(reason, ...) on permanent domain rejection; any writes
//     staged to tx are discarded and only the Rejected sparse outcome commits.
//   - Return a non-nil error only for transient/retryable failures; nothing is
//     written to the destination batch and the delivery may be retried.
type DestHandler func(
	ctx context.Context,
	tx Txn,
	destPartSeq partition.PartitionSeq,
	intent Intent,
) (Outcome, error)

// DestRegistry maps OpKind -> DestHandler on a destination partition and holds
// optional handler timeout and slow-handler observability settings.
// Safe for concurrent Register, configuration, and Lookup calls.
type DestRegistry struct {
	mu             sync.RWMutex
	handlers       map[OpKind]DestHandler
	handlerTimeout time.Duration
	slowWarn       time.Duration
	slowLogger     *slog.Logger
	onSlow         func(kind OpKind, key OpKey, elapsed time.Duration)
}

// NewDestRegistry creates an empty DestRegistry with DefaultHandlerTimeout and
// DefaultSlowHandlerWarn.
func NewDestRegistry() *DestRegistry {
	return &DestRegistry{
		handlers:       make(map[OpKind]DestHandler),
		handlerTimeout: DefaultHandlerTimeout,
		slowWarn:       DefaultSlowHandlerWarn,
	}
}

// SetHandlerTimeout overrides the per-handler execution timeout. Non-positive
// durations reset the timeout to DefaultHandlerTimeout.
func (reg *DestRegistry) SetHandlerTimeout(d time.Duration) {
	if reg == nil {
		return
	}
	if d <= 0 {
		d = DefaultHandlerTimeout
	}
	reg.mu.Lock()
	reg.handlerTimeout = d
	reg.mu.Unlock()
}

// SetSlowHandlerWarn configures the slow-handler threshold, optional injected
// *slog.Logger, and optional callback invoked when a DestHandler takes at least
// d to complete. Non-positive durations reset the threshold to
// DefaultSlowHandlerWarn.
func (reg *DestRegistry) SetSlowHandlerWarn(
	d time.Duration,
	logger *slog.Logger,
	onSlow func(kind OpKind, key OpKey, elapsed time.Duration),
) {
	if reg == nil {
		return
	}
	if d <= 0 {
		d = DefaultSlowHandlerWarn
	}
	reg.mu.Lock()
	reg.slowWarn = d
	reg.slowLogger = logger
	reg.onSlow = onSlow
	reg.mu.Unlock()
}

// Register binds kind to h. Rejects zero OpKind, nil handler, or duplicate kind.
func (reg *DestRegistry) Register(kind OpKind, h DestHandler) error {
	if !kind.Valid() {
		return fmt.Errorf("%w: zero op kind", ErrUnknownOpKind)
	}
	if h == nil {
		return fmt.Errorf("%w: nil handler for kind %d", ErrInvalidIntent, kind)
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.handlers == nil {
		reg.handlers = make(map[OpKind]DestHandler)
	}
	if _, exists := reg.handlers[kind]; exists {
		return fmt.Errorf("%w: kind=%d", ErrDuplicateOpKind, kind)
	}
	reg.handlers[kind] = h
	return nil
}

// Lookup returns the registered handler for kind, if present.
func (reg *DestRegistry) Lookup(kind OpKind) (DestHandler, bool) {
	if reg == nil || !kind.Valid() {
		return nil, false
	}
	reg.mu.RLock()
	h, ok := reg.handlers[kind]
	reg.mu.RUnlock()
	return h, ok
}

func (reg *DestRegistry) lookupWithOpts(kind OpKind) (
	h DestHandler,
	ok bool,
	timeout time.Duration,
	slowWarn time.Duration,
	logger *slog.Logger,
	onSlow func(kind OpKind, key OpKey, elapsed time.Duration),
) {
	if reg == nil || !kind.Valid() {
		return nil, false, DefaultHandlerTimeout, DefaultSlowHandlerWarn, nil, nil
	}
	reg.mu.RLock()
	h, ok = reg.handlers[kind]
	timeout = reg.handlerTimeout
	slowWarn = reg.slowWarn
	logger = reg.slowLogger
	onSlow = reg.onSlow
	reg.mu.RUnlock()
	if timeout <= 0 {
		timeout = DefaultHandlerTimeout
	}
	if slowWarn <= 0 {
		slowWarn = DefaultSlowHandlerWarn
	}
	return h, ok, timeout, slowWarn, logger, onSlow
}

func invokeDestHandler(
	ctx context.Context,
	h DestHandler,
	tx Txn,
	destPartSeq partition.PartitionSeq,
	intent Intent,
) (outcome Outcome, panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			outcome = Outcome{}
			panicked = true
			err = fmt.Errorf("%w: kind=%d op=(%d,%d): %v", ErrHandlerPanic, intent.Kind, intent.Key.SourcePartID, intent.Key.SourceOpID, r)
		}
	}()
	outcome, err = h(ctx, tx, destPartSeq, intent)
	return outcome, false, err
}

// ApplyDelivery executes intent with exactly-once semantics inside the
// destination partition's atomic Txn:
//
//  1. Verifies intent.DestPartID == localPartID (failing with ErrWrongPartition
//     on misrouted deliveries).
//  2. Checks RetiredThrough(tx, intent.Key.SourcePartID): if
//     intent.Key.SourceOpID <= retired, returns DeliveryAlreadyRetired with
//     zero handler invocation and zero writes.
//  3. Checks sparse outcome (0x55|srcPartID|opID): if present, returns
//     DeliveryCachedOutcome with the exact persisted Outcome and zero handler
//     invocation.
//  4. Invokes reg's DestHandler against a child RYOW Overlay backed by tx:
//     - On unknown op kind (ErrUnknownOpKind), handler timeout
//     (ErrHandlerTimeout), or transient error: discards overlay writes and
//     trace events and leaves tx untouched so the dispatcher can retry.
//     - On handler panic or invalid Outcome (for example Outcome{Code: 0}):
//     discards overlay writes and trace events and atomically persists a
//     terminal OutcomeRejected (ReasonHandlerPanic or ReasonInvalidOutcome) so
//     a deterministic handler bug cannot wedge AckedThroughOpID.
//     - On OutcomeRejected: discards overlay writes and trace events and
//     persists only the sparse Rejected outcome into tx.
//     - On OutcomeAccepted: flushes overlay writes and chained trace events
//     into tx and persists the sparse Accepted outcome atomically.
func ApplyDelivery(
	ctx context.Context,
	localPartID partition.PartitionID,
	destPartSeq partition.PartitionSeq,
	tx Txn,
	intent Intent,
	reg *DestRegistry,
) (DeliveryResult, error) {
	if !localPartID.Valid() {
		return DeliveryResult{}, partition.ErrInvalidPartitionID
	}
	if !destPartSeq.Valid() {
		return DeliveryResult{}, partition.ErrInvalidPartitionSeq
	}
	if tx == nil {
		return DeliveryResult{}, fmt.Errorf("%w: nil txn", ErrInvalidIntent)
	}
	if err := intent.Validate(); err != nil {
		return DeliveryResult{}, err
	}
	if intent.DestPartID != localPartID {
		return DeliveryResult{}, fmt.Errorf("%w: intent dest %d != local partition %d", ErrWrongPartition, intent.DestPartID, localPartID)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	retired, err := RetiredThrough(tx, intent.Key.SourcePartID)
	if err != nil {
		return DeliveryResult{}, err
	}
	if intent.Key.SourceOpID <= retired {
		emitTrace(tx, TraceEvent{
			Kind:           TraceDeliveryAlreadyRetired,
			Key:            intent.Key,
			OpID:           intent.Key.SourceOpID,
			PartSeq:        destPartSeq,
			DestPartID:     intent.DestPartID,
			RetiredThrough: retired,
		})
		return DeliveryResult{Status: DeliveryAlreadyRetired}, nil
	}

	saved, found, err := SparseOutcome(tx, intent.Key)
	if err != nil {
		return DeliveryResult{}, err
	}
	if found {
		emitTrace(tx, TraceEvent{
			Kind:       TraceDeliveryCached,
			Key:        intent.Key,
			OpID:       intent.Key.SourceOpID,
			PartSeq:    destPartSeq,
			DestPartID: intent.DestPartID,
			Outcome:    saved,
		})
		return DeliveryResult{
			Status:  DeliveryCachedOutcome,
			Outcome: saved,
		}, nil
	}

	h, ok, timeout, slowWarn, slowLogger, onSlow := reg.lookupWithOpts(intent.Kind)
	if !ok {
		return DeliveryResult{}, fmt.Errorf("%w: kind=%d", ErrUnknownOpKind, intent.Kind)
	}

	ov := NewOverlay(tx, tx)
	defer ov.Discard()

	handlerCtx, cancel := context.WithTimeout(ctx, timeout)
	start := time.Now()
	outcome, panicked, err := invokeDestHandler(handlerCtx, h, ov, destPartSeq, intent)
	elapsed := time.Since(start)
	// Capture handler-timeout status and release the timer before slow-handler
	// callbacks or logging run so slow observability hooks cannot falsely flip
	// a completed handler into ErrHandlerTimeout.
	handlerTimedOut := handlerCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil
	cancel()
	if elapsed >= slowWarn {
		if onSlow != nil {
			onSlow(intent.Kind, intent.Key, elapsed)
		}
		if slowLogger != nil {
			slowLogger.Warn(
				"statestore/outbox: slow destination handler",
				"op_kind", intent.Kind,
				"source_part_id", intent.Key.SourcePartID,
				"source_op_id", intent.Key.SourceOpID,
				"elapsed", elapsed,
			)
		}
	}

	if handlerTimedOut {
		return DeliveryResult{}, fmt.Errorf("%w: %w", ErrHandlerTimeout, context.DeadlineExceeded)
	}
	if panicked {
		if slowLogger != nil {
			slowLogger.Error(
				"statestore/outbox: destination handler panicked; persisting permanent rejection",
				"op_kind", intent.Kind,
				"source_part_id", intent.Key.SourcePartID,
				"source_op_id", intent.Key.SourceOpID,
				"err", err,
			)
		}
		ov.Discard()
		outcome = Rejected(ReasonHandlerPanic)
	} else if err != nil {
		return DeliveryResult{}, err
	} else if outcome.Validate() != nil {
		ov.Discard()
		outcome = Rejected(ReasonInvalidOutcome)
	}
	encodedOutcome, err := EncodeOutcome(outcome)
	if err != nil {
		return DeliveryResult{}, err
	}

	if outcome.Code == OutcomeAccepted {
		if err := ov.Flush(); err != nil {
			return DeliveryResult{}, err
		}
	} else {
		ov.Discard()
	}

	var okBuf [dstOutcomeKeyLen]byte
	if err := unwrapBatchWriter(tx).Set(encodeDstOutcomeKey(&okBuf, intent.Key.SourcePartID, intent.Key.SourceOpID), encodedOutcome); err != nil {
		return DeliveryResult{}, err
	}

	ownedOutcome := cloneOutcome(outcome)
	emitTrace(tx, TraceEvent{
		Kind:       TraceDeliveryFresh,
		Key:        intent.Key,
		OpID:       intent.Key.SourceOpID,
		PartSeq:    destPartSeq,
		DestPartID: intent.DestPartID,
		Outcome:    ownedOutcome,
	})
	return DeliveryResult{
		Status:  DeliveryApplied,
		Outcome: ownedOutcome,
	}, nil
}

// ApplyRetire verifies targetPartID == localPartID, monotonically advances
// RetiredThroughOpID(srcPartID) to max(current, retiredThrough), and atomically
// prunes all sparse outcomes for srcPartID with SourceOpID <= retiredThrough
// using key-only scans and point deletes (zero Pebble range tombstones).
//
// Stale or duplicate retire proofs (retiredThrough <= current) are no-ops.
// For bounded batch sizes after a prolonged outage, use ApplyRetireBounded.
func ApplyRetire(
	tx Txn,
	localPartID partition.PartitionID,
	targetPartID partition.PartitionID,
	srcPartID partition.PartitionID,
	retiredThrough partition.PartitionSeq,
) error {
	_, _, err := ApplyRetireBounded(tx, localPartID, targetPartID, srcPartID, retiredThrough, 0)
	return err
}

// ApplyRetireBounded prunes at most maxPrune sparse outcomes (unlimited when
// maxPrune <= 0) for srcPartID with SourceOpID <= retiredThrough using point
// deletes (zero Pebble range tombstones), advancing RetiredThroughOpID
// monotonically through the chunk boundary so no sparse outcome <=
// RetiredThroughOpID ever remains.
//
// Returns the durable appliedThrough watermark and hasMore == true when
// additional sparse outcomes <= retiredThrough remain to be pruned in a
// subsequent batch. Callers must loop calling ApplyRetireBounded while
// hasMore == true until the retire proof is fully drained. Partial chunks are
// a runtime batching optimization outside single-step OutboxOutcome.tla
// conformance traces.
func ApplyRetireBounded(
	tx Txn,
	localPartID partition.PartitionID,
	targetPartID partition.PartitionID,
	srcPartID partition.PartitionID,
	retiredThrough partition.PartitionSeq,
	maxPrune int,
) (appliedThrough partition.PartitionSeq, hasMore bool, err error) {
	if tx == nil {
		return 0, false, fmt.Errorf("%w: nil txn", ErrInvalidIntent)
	}
	if !localPartID.Valid() || !targetPartID.Valid() || !srcPartID.Valid() {
		return 0, false, partition.ErrInvalidPartitionID
	}
	if targetPartID != localPartID {
		return 0, false, fmt.Errorf("%w: retire target %d != local partition %d", ErrWrongPartition, targetPartID, localPartID)
	}

	curRetired, err := RetiredThrough(tx, srcPartID)
	if err != nil {
		return 0, false, err
	}
	if retiredThrough <= curRetired {
		return curRetired, false, nil
	}

	var sBuf [dstOutcomeKeyLen]byte
	var eBuf [dstOutcomeKeyLen]byte
	var pBuf [dstOutcomePrefixLen]byte
	start := encodeDstOutcomeKey(&sBuf, srcPartID, 0)
	var end []byte
	if retiredThrough < math.MaxUint64 {
		end = encodeDstOutcomeKey(&eBuf, srcPartID, retiredThrough+1)
	} else {
		end = prefixUpperBound(encodeDstOutcomePrefix(&pBuf, srcPartID))
	}

	var toDelete [][]byte
	var lastPrunedOp partition.PartitionSeq
	scanErr := tx.ScanKeys(start, end, func(k []byte) error {
		sPart, opID, kErr := decodeDstOutcomeKey(k)
		if kErr != nil {
			return kErr
		}
		if sPart != srcPartID {
			return fmt.Errorf("%w: sparse outcome srcPart %d != %d", ErrCorruptRecord, sPart, srcPartID)
		}
		if maxPrune > 0 && len(toDelete) >= maxPrune {
			hasMore = true
			return ErrStopScan
		}
		kc := make([]byte, len(k))
		copy(kc, k)
		toDelete = append(toDelete, kc)
		lastPrunedOp = opID
		return nil
	})
	if scanErr != nil && !errors.Is(scanErr, ErrStopScan) {
		return 0, false, scanErr
	}

	appliedThrough = retiredThrough
	if hasMore {
		if lastPrunedOp > curRetired {
			appliedThrough = lastPrunedOp
		} else {
			appliedThrough = curRetired
		}
	}

	dst := unwrapBatchWriter(tx)
	if appliedThrough > curRetired {
		var rkBuf [dstRetiredThroughKeyLen]byte
		var rvBuf [seqValueLen]byte
		if err := dst.Set(encodeDstRetiredThroughKey(&rkBuf, srcPartID), encodeSeqValue(&rvBuf, appliedThrough)); err != nil {
			return 0, false, err
		}
	}
	for _, k := range toDelete {
		if err := dst.Delete(k); err != nil {
			return 0, false, err
		}
	}

	if appliedThrough > curRetired {
		emitTrace(tx, TraceEvent{
			Kind:           TraceRetire,
			Key:            OpKey{SourcePartID: srcPartID},
			DestPartID:     localPartID,
			RetiredThrough: appliedThrough,
		})
	}
	return appliedThrough, hasMore, nil
}

// RetiredThrough returns the durable monotonic RetiredThroughOpID watermark for
// srcPartID on the destination partition (0 if never retired).
func RetiredThrough(r PartitionReader, srcPartID partition.PartitionID) (partition.PartitionSeq, error) {
	if r == nil {
		return 0, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if !srcPartID.Valid() {
		return 0, partition.ErrInvalidPartitionID
	}
	var rkBuf [dstRetiredThroughKeyLen]byte
	raw, found, err := r.Get(encodeDstRetiredThroughKey(&rkBuf, srcPartID))
	if err != nil || !found {
		return 0, err
	}
	return decodeSeqValue(raw)
}

// SparseOutcome reads the persisted sparse outcome for key, if present.
func SparseOutcome(r PartitionReader, key OpKey) (Outcome, bool, error) {
	if r == nil {
		return Outcome{}, false, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if !key.Valid() {
		return Outcome{}, false, ErrInvalidOpKey
	}
	var okBuf [dstOutcomeKeyLen]byte
	raw, found, err := r.Get(encodeDstOutcomeKey(&okBuf, key.SourcePartID, key.SourceOpID))
	if err != nil || !found {
		return Outcome{}, false, err
	}
	outcome, err := DecodeOutcome(raw)
	if err != nil {
		return Outcome{}, false, err
	}
	return outcome, true, nil
}

// SparseOutcomeCount returns the number of sparse outcomes currently retained
// for srcPartID on the destination partition without reading outcome values.
func SparseOutcomeCount(r PartitionReader, srcPartID partition.PartitionID) (int, error) {
	if r == nil {
		return 0, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if !srcPartID.Valid() {
		return 0, partition.ErrInvalidPartitionID
	}
	var pfxBuf [dstOutcomePrefixLen]byte
	pfx := encodeDstOutcomePrefix(&pfxBuf, srcPartID)
	count := 0
	err := r.ScanKeys(pfx, prefixUpperBound(pfx), func(k []byte) error {
		sPart, _, kErr := decodeDstOutcomeKey(k)
		if kErr != nil {
			return kErr
		}
		if sPart != srcPartID {
			return fmt.Errorf("%w: sparse outcome srcPart %d != %d", ErrCorruptRecord, sPart, srcPartID)
		}
		count++
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// SparseOutcomes returns all sparse outcomes currently retained for srcPartID
// keyed by SourceOpID.
func SparseOutcomes(r PartitionReader, srcPartID partition.PartitionID) (map[partition.PartitionSeq]Outcome, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil partition reader", ErrInvalidIntent)
	}
	if !srcPartID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	var pfxBuf [dstOutcomePrefixLen]byte
	out := make(map[partition.PartitionSeq]Outcome)
	err := r.ScanPrefix(encodeDstOutcomePrefix(&pfxBuf, srcPartID), func(k, v []byte) error {
		sPart, opID, kErr := decodeDstOutcomeKey(k)
		if kErr != nil {
			return kErr
		}
		if sPart != srcPartID {
			return fmt.Errorf("%w: sparse outcome srcPart %d != %d", ErrCorruptRecord, sPart, srcPartID)
		}
		outcome, dErr := DecodeOutcome(v)
		if dErr != nil {
			return dErr
		}
		out[opID] = outcome
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
