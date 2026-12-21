// Package outbox implements the embedded durable cross-partition outbox
// library for statestore partitions.
//
// Primary-only staging contract:
//   - Invoke outbox mutation helpers once, on the partition primary, at stage
//     time while holding the partition staging lock.
//   - Pass a Txn whose PartitionReader reflects committed Pebble state plus
//     all earlier unapplied staged records (under DeferEngineApply) and all
//     earlier writes in the current atomic batch (for example via StagingQueue
//     or a layered Overlay). Never pair a committed-only Pebble reader with a
//     deferred staging writer across multiple unapplied records.
//   - Any WAL append or commit failure must immediately discard the failed
//     record and every record staged after it from the staging view (for
//     example via StagingQueue.TruncateFrom or DiscardAll) so retries never
//     observe uncommitted state such as a cached destination outcome.
//   - Runtimes that already maintain their own per-record staging queue (such
//     as KVGroup) should expose a PartitionReader directly from that queue
//     instead of double-buffering, or use StagingQueue together with
//     PopAppliedThrough and TruncateFrom.
//   - Replicate only the resulting low-level Set/Delete mutations in the WAL
//     record; followers and WAL recovery apply those raw mutations without
//     re-running outbox helpers.
//
// Source and destination helpers own no standalone WAL, replication group, or
// network transport: all outbox state lives under disjoint logical key prefixes
// (0x50..0x55) inside pebblepool's nsData keyspace so ExportPartition and
// ImportPartition migrate outbox state atomically across live partition moves.
//
// PartitionID values are assumed never to be reused for unrelated logical
// partitions. If any Apply helper returns an error, the caller must discard
// the owning storage batch.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

const (
	// MaxAnchorKeyBytes is the maximum permitted length of Intent.AnchorKey.
	MaxAnchorKeyBytes = 256
	// DefaultHandlerTimeout is the default deadline enforced on each DestHandler invocation.
	DefaultHandlerTimeout = 2 * time.Second
	// DefaultSlowHandlerWarn is the default elapsed-time threshold above which
	// ApplyDelivery emits a slow-handler warning callback or log entry.
	DefaultSlowHandlerWarn = 50 * time.Millisecond

	// ReasonHandlerPanic is the reserved permanent OutcomeRejected reason code
	// persisted by ApplyDelivery when a DestHandler panics, preventing a
	// deterministic poison panic from wedging AckedThroughOpID.
	ReasonHandlerPanic uint16 = 65534
	// ReasonInvalidOutcome is the reserved permanent OutcomeRejected reason code
	// persisted by ApplyDelivery when a DestHandler returns a nil error with an
	// invalid Outcome (for example Outcome{Code: 0}).
	ReasonInvalidOutcome uint16 = 65535
)

// OpKind identifies a registered cross-partition outbox action.
// Built-in kinds are reserved in [1..999]; OpKindNoop is the reference action.
type OpKind uint16

const (
	// OpKindNoop is the built-in reference and smoke-test action with no domain
	// side effects.
	OpKindNoop OpKind = 1
	// OpKindCreateRun is reserved for external-RunID IdemClaim -> Run partition CreateRun.
	OpKindCreateRun OpKind = 2
	// OpKindEnqueue is reserved for CreateRun -> Queue partition Enqueue.
	OpKindEnqueue OpKind = 3
	// OpKindIdemTombstone is reserved for DeleteRun -> Idem partition TombstoneIfOwner.
	OpKindIdemTombstone OpKind = 4
	// OpKindSavePause is reserved for SaveStep -> Pause/KV partition SavePause.
	OpKindSavePause OpKind = 5

	// MaxBuiltinOpKind is the upper bound (inclusive) of built-in reserved OpKinds.
	MaxBuiltinOpKind OpKind = 999
)

// Valid reports whether k is a non-zero OpKind.
func (k OpKind) Valid() bool {
	return k != 0
}

// OpKey uniquely identifies one cross-partition intent across failovers and
// live partition moves. SourceOpID must be the committed PartitionSeq of the
// source WAL record that emitted the intent.
type OpKey struct {
	SourcePartID partition.PartitionID
	SourceOpID   partition.PartitionSeq
}

// Valid reports whether both SourcePartID and SourceOpID are non-zero.
func (k OpKey) Valid() bool {
	return k.SourcePartID.Valid() && k.SourceOpID.Valid()
}

// Intent is the durable cross-partition record persisted atomically alongside
// the source mutation.
type Intent struct {
	Key        OpKey
	DestPartID partition.PartitionID
	Kind       OpKind
	AnchorKey  []byte // Optional (<= MaxAnchorKeyBytes): e.g. RunID for guarded AbortPending / implicit commit
	Payload    []byte // Opaque domain payload owned by Kind
}

// Validate checks that intent carries a valid OpKey, valid DestPartID, valid
// OpKind, and bounded AnchorKey and Payload lengths.
func (i Intent) Validate() error {
	if !i.Key.Valid() {
		return ErrInvalidOpKey
	}
	if !i.DestPartID.Valid() {
		return fmt.Errorf("%w: invalid destination partition ID", ErrInvalidIntent)
	}
	if !i.Kind.Valid() {
		return fmt.Errorf("%w: zero op kind", ErrInvalidIntent)
	}
	if len(i.AnchorKey) > MaxAnchorKeyBytes {
		return fmt.Errorf("%w: anchor key length %d exceeds max %d", ErrInvalidIntent, len(i.AnchorKey), MaxAnchorKeyBytes)
	}
	if uint64(len(i.Payload)) > math.MaxUint32 {
		return fmt.Errorf("%w: payload too large (%d bytes)", ErrInvalidIntent, len(i.Payload))
	}
	return nil
}

// OutcomeCode classifies the deterministic terminal result of delivering an Intent.
type OutcomeCode uint8

const (
	// OutcomeAccepted indicates the destination handler succeeded and committed
	// its domain mutations atomically with this outcome.
	OutcomeAccepted OutcomeCode = 1
	// OutcomeRejected indicates a permanent domain rejection; no destination
	// domain mutations were committed.
	OutcomeRejected OutcomeCode = 2
)

// Valid reports whether c is a defined OutcomeCode.
func (c OutcomeCode) Valid() bool {
	return c == OutcomeAccepted || c == OutcomeRejected
}

// String returns a human-readable name for c.
func (c OutcomeCode) String() string {
	switch c {
	case OutcomeAccepted:
		return "Accepted"
	case OutcomeRejected:
		return "Rejected"
	default:
		return fmt.Sprintf("OutcomeCode(%d)", uint8(c))
	}
}

// Outcome records the deterministic terminal result of delivering an Intent.
type Outcome struct {
	Code   OutcomeCode
	Reason uint16 // Domain rejection code (e.g. ErrSingletonExists, ErrDuplicate)
	Meta   []byte // Optional small result metadata (e.g. existing owner RunID)
}

// Validate checks that o has a valid OutcomeCode and codec-bounded Meta length.
func (o Outcome) Validate() error {
	if !o.Code.Valid() {
		return fmt.Errorf("%w: invalid code %d", ErrInvalidOutcome, o.Code)
	}
	if uint64(len(o.Meta)) > math.MaxUint32 {
		return fmt.Errorf("%w: meta too large (%d bytes)", ErrInvalidOutcome, len(o.Meta))
	}
	return nil
}

// Accepted constructs an OutcomeAccepted result with optional result metadata.
func Accepted(meta ...[]byte) Outcome {
	var m []byte
	if len(meta) > 0 && len(meta[0]) > 0 {
		m = make([]byte, len(meta[0]))
		copy(m, meta[0])
	}
	return Outcome{Code: OutcomeAccepted, Meta: m}
}

// Rejected constructs an OutcomeRejected result with a domain reason code and
// optional result metadata.
func Rejected(reason uint16, meta ...[]byte) Outcome {
	var m []byte
	if len(meta) > 0 && len(meta[0]) > 0 {
		m = make([]byte, len(meta[0]))
		copy(m, meta[0])
	}
	return Outcome{Code: OutcomeRejected, Reason: reason, Meta: m}
}

func cloneOutcome(o Outcome) Outcome {
	out := Outcome{
		Code:   o.Code,
		Reason: o.Reason,
	}
	if len(o.Meta) > 0 {
		out.Meta = make([]byte, len(o.Meta))
		copy(out.Meta, o.Meta)
	}
	return out
}

// BatchWriter abstracts the owning partition's atomic storage batch
// (implemented by *pebblepool.PartitionWriter, *pebblepool.MemPartitionWriter,
// *Overlay, or a partition-local applier). If an Apply helper returns an error,
// the caller must discard the underlying batch.
type BatchWriter interface {
	Set(logicalKey, value []byte) error
	Delete(logicalKey []byte) error
	DeleteRange(startLogical, endLogical []byte) error
}

// PartitionReader abstracts read-only lookups and ordered scans against the
// owning partition's logical keyspace.
//
// Readers backed directly by pebblepool (NewPebbleReader / NewMemReader) read
// committed state and are not read-your-own-writes (non-RYOW) with respect to
// an uncommitted BatchWriter. Wrap a reader and writer with NewOverlay when
// issuing multiple dependent outbox operations within one atomic batch.
//
// ScanPrefix, ScanRange, and ScanKeys visit matching keys in strictly ascending
// lexicographical order. The key and val slices passed to callbacks may be
// borrowed from the underlying iterator and are valid only until the callback
// returns; callers must copy them if retained.
type PartitionReader interface {
	Get(logicalKey []byte) ([]byte, bool, error)
	ScanPrefix(prefix []byte, fn func(key, val []byte) error) error
	ScanRange(start, end []byte, fn func(key, val []byte) error) error
	ScanKeys(start, end []byte, fn func(key []byte) error) error
}

// Txn combines a PartitionReader reflecting committed state plus all earlier
// unapplied staged mutations (under DeferEngineApply) and earlier writes in
// the current atomic batch, together with a BatchWriter for the current WAL
// record. All outbox and idem mutation helpers accept a Txn so callers cannot
// accidentally pair a committed-only Pebble reader with a deferred staging
// writer. *Overlay implements Txn directly.
type Txn interface {
	PartitionReader
	BatchWriter
}

// DeliveryStatus describes how ApplyDelivery handled an incoming Intent.
type DeliveryStatus uint8

const (
	// DeliveryApplied indicates fresh handler execution committed alongside the
	// sparse durable outcome.
	DeliveryApplied DeliveryStatus = 1
	// DeliveryCachedOutcome indicates a duplicate hit in the sparse outcome
	// table (> RetiredThroughOpID); the handler was not invoked.
	DeliveryCachedOutcome DeliveryStatus = 2
	// DeliveryAlreadyRetired indicates a delayed duplicate with
	// SourceOpID <= RetiredThroughOpID; the handler was not invoked.
	DeliveryAlreadyRetired DeliveryStatus = 3
)

// String returns a human-readable name for s.
func (s DeliveryStatus) String() string {
	switch s {
	case DeliveryApplied:
		return "Applied"
	case DeliveryCachedOutcome:
		return "CachedOutcome"
	case DeliveryAlreadyRetired:
		return "AlreadyRetired"
	default:
		return fmt.Sprintf("DeliveryStatus(%d)", uint8(s))
	}
}

// DeliveryResult is returned by ApplyDelivery to distinguish fresh execution,
// cached outcome replay, and post-retirement duplicate suppression.
type DeliveryResult struct {
	Status  DeliveryStatus
	Outcome Outcome
}

// Compensator handles permanent OutcomeRejected responses on the source
// partition (for example aborting a PendingEnqueue run or releasing an
// external-RunID Idem claim). Fire-and-deliver actions omit a compensator.
type Compensator func(ctx context.Context, intent Intent, outcome Outcome) error

// Sentinel errors returned by package outbox.
var (
	ErrInvalidOpKey           = errors.New("statestore/outbox: invalid op key")
	ErrInvalidIntent          = errors.New("statestore/outbox: invalid intent")
	ErrUnknownOpKind          = errors.New("statestore/outbox: unknown op kind")
	ErrDuplicateOpKind        = errors.New("statestore/outbox: duplicate op kind")
	ErrDuplicateIntent        = errors.New("statestore/outbox: duplicate pending intent")
	ErrOpAlreadyResolved      = errors.New("statestore/outbox: op already resolved or retired")
	ErrAnchorAlreadyPending   = errors.New("statestore/outbox: anchor already has pending intent")
	ErrAnchorRequiresAbort    = errors.New("statestore/outbox: rejected anchored intent requires ApplyAbortPending")
	ErrInvalidOutcome         = errors.New("statestore/outbox: invalid outcome")
	ErrCorruptRecord          = errors.New("statestore/outbox: corrupt record")
	ErrAnchorAlreadyCommitted = errors.New("statestore/outbox: anchor already committed")
	ErrPendingIntentNotFound  = errors.New("statestore/outbox: pending intent not found")
	ErrHandlerTimeout         = errors.New("statestore/outbox: destination handler timed out")
	ErrHandlerPanic           = errors.New("statestore/outbox: destination handler panicked")
	ErrStopScan               = errors.New("statestore/outbox: stop scan")
	ErrWrongPartition         = partition.ErrWrongPartition
)
