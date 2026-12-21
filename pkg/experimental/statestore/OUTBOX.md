# Durable Cross-Partition Outbox Guide

This document defines the reusable **durable outbox** pattern in
`pkg/experimental/statestore/outbox/` so feature engineers can add atomic
cross-partition operations (for example `SaveStep + SavePause`,
`CreateRun + Enqueue`, external-RunID `IdemClaim + CreateRun`, or
`DeleteRun + IdemTombstone`) without touching WAL framing, `PartitionSeq`
allocation, `RetiredThroughOpID` watermarks, sparse-outcome pruning, retry
loops, failover, or live partition migration.

See also:
- [TRANSACTIONS.md](TRANSACTIONS.md): cross-partition transaction semantics (`CreateRun + Enqueue`, `PendingEnqueue`, compensation)
- [cluster/spec/OutboxOutcome.tla](cluster/spec/OutboxOutcome.tla): formal TLA+ safety/liveness specification and negative `*_Bug*.cfg` controls
- [cluster/spec/IdemColocation.tla](cluster/spec/IdemColocation.tla): unified Run+Idem slot routing and external-RunID outbox integration

---

## Core Design Principles

1. **Embedded partition-component libraries, never a second WAL:**
   - Both `outbox.Source` and `outbox.Dest` are pure mutation-codec + `Apply`
     helpers invoked inside the owning partition's **single `RecPartitionBatch`
     envelope and single atomic `Apply` batch**.
   - All outbox state lives under disjoint logical key prefixes inside the
     partition's `pebblepool` keyspace (`nsData`), so `ExportPartition` /
     `ImportPartition` automatically migrates pending intents, resolution
     watermarks, `RetiredThroughOpID`, and sparse outcomes atomically across
     live partition moves.
2. **Replicated `SourceOperationID == PartitionSeq`:**
   - Every outbox intent derives its `SourceOpID` strictly from the committed
     `PartitionSeq` of the source WAL record, never from a primary-local
     counter that could reset on failover and retire the wrong operation.
3. **Exactly-once destination side effects independent of volatile `seenRing`:**
   - Every destination partition persists a monotonic per-source
     `RetiredThroughOpID` watermark plus a sparse outcome table strictly for
     unresolved operations `> RetiredThroughOpID`.
   - Delayed duplicates `<= RetiredThroughOpID` are recognized in O(1) with
     zero handler invocation, even after failover, live migration, or
     `seenRing` eviction.
4. **Optional guarded compensation (`PendingEnqueue` / implicit commit):**
   - Fire-and-deliver actions (e.g. `SaveStep + SavePause`,
     `DeleteRun + IdemTombstone`) set no `Compensator` and retry until
     accepted.
   - Rollback-capable actions (e.g. `CreateRun + Enqueue`, external
     `IdemClaim + CreateRun`) attach an `AnchorKey` and a `Compensator`; any
     first normal mutation on `AnchorKey` calls `ApplyImplicitCommit` so a late
     `AbortPending` can never delete a live record.

---

## Proposed Go API (`pkg/experimental/statestore/outbox/`)

### Shared Identity & Envelope Types

```go
package outbox

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// OpKind identifies a registered cross-partition outbox action.
// Built-in kinds are reserved below 1000; OpKindNoop is the reference action.
type OpKind uint16

const (
	OpKindNoop          OpKind = 1 // Reference / smoke-test action (no domain side effect)
	OpKindCreateRun     OpKind = 2 // External-RunID IdemClaim -> Run partition CreateRun
	OpKindEnqueue       OpKind = 3 // CreateRun -> Queue partition Enqueue
	OpKindIdemTombstone OpKind = 4 // DeleteRun -> Idem partition TombstoneIfOwner
	OpKindSavePause     OpKind = 5 // Example: SaveStep -> Pause/KV partition SavePause
)

// OpKey uniquely identifies one cross-partition intent across failovers and
// live partition moves. SourceOpID must be the committed PartitionSeq of the
// source WAL record that emitted the intent.
type OpKey struct {
	SourcePartID partition.PartitionID
	SourceOpID   partition.PartitionSeq
}

// Intent is the durable cross-partition record persisted atomically alongside
// the source mutation.
type Intent struct {
	Key        OpKey
	DestPartID partition.PartitionID
	Kind       OpKind
	AnchorKey  []byte // Optional: e.g. RunID for guarded AbortPending / implicit commit
	Payload    []byte // Opaque domain payload owned by Kind
}

type OutcomeCode uint8

const (
	OutcomeAccepted OutcomeCode = 1
	OutcomeRejected OutcomeCode = 2
)

// Outcome records the deterministic terminal result of delivering an Intent.
type Outcome struct {
	Code   OutcomeCode
	Reason uint16 // Domain rejection code (e.g. ErrSingletonExists, ErrDuplicate)
	Meta   []byte // Optional small result metadata (e.g. existing owner RunID)
}

func Accepted(meta ...[]byte) Outcome {
	var m []byte
	if len(meta) > 0 {
		m = meta[0]
	}
	return Outcome{Code: OutcomeAccepted, Meta: m}
}

func Rejected(reason uint16, meta ...[]byte) Outcome {
	var m []byte
	if len(meta) > 0 {
		m = meta[0]
	}
	return Outcome{Code: OutcomeRejected, Reason: reason, Meta: m}
}
```

### Source Embedded Helpers (Called Inside Source Partition's `Apply`)

```go
// BatchWriter abstracts the owning partition's atomic storage batch
// (implemented by *pebblepool.PartitionWriter, MemPartitionWriter, or
// outbox.Overlay for read-your-own-writes batching). On any error returned by
// an outbox helper, callers must discard the batch without committing it.
type BatchWriter interface {
	Set(logicalKey, value []byte) error
	Delete(logicalKey []byte) error
	DeleteRange(startLogical, endLogical []byte) error
}

// PartitionReader abstracts read-only lookups against the owning partition.
// Slices passed to ScanPrefix/ScanRange/ScanKeys callbacks may be borrowed from
// the underlying iterator and must be copied if retained past callback return.
// Readers built directly on Pebble handles see committed state only (non-RYOW);
// wrap with outbox.NewOverlay(r, w) when composing multiple outbox operations
// in a single atomic batch.
type PartitionReader interface {
	Get(logicalKey []byte) ([]byte, bool, error)
	ScanPrefix(prefix []byte, fn func(key, val []byte) error) error
	ScanRange(startLogical, endLogical []byte, fn func(key, val []byte) error) error
	ScanKeys(startLogical, endLogical []byte, fn func(key []byte) error) error
}

// ApplyStageIntent writes intent atomically into the source mutation's batch.
// Fails closed with ErrDuplicateIntent if (DestPartID, SourceOpID) already
// exists, ErrAnchorAlreadyPending if AnchorKey already holds a pending guard,
// or ErrInvalidIntent if len(AnchorKey) > MaxAnchorKeyBytes (256).
func ApplyStageIntent(r PartitionReader, w BatchWriter, intent Intent) error

// ApplyImplicitCommit clears any pending-anchor guard for anchorKey when the
// first normal domain mutation (e.g. SaveStep) commits on that anchor.
func ApplyImplicitCommit(w BatchWriter, anchorKey []byte) error

// ApplyAbortPending atomically resolves a rejected/aborted intent in one WAL
// record: requires outcome.Code == OutcomeRejected, reads the authoritative
// AnchorKey from the stored pending intent, invokes onAbort(w) only if the
// pending-anchor guard still matches opID (safe no-op if already implicitly
// committed or reused by a newer op), deletes the intent and matching guard,
// and advances AckedThroughOpID.
func ApplyAbortPending(
	r PartitionReader,
	w BatchWriter,
	destPartID partition.PartitionID,
	opID partition.PartitionSeq,
	outcome Outcome,
	onAbort func(BatchWriter) error,
) (aborted bool, retiredThrough partition.PartitionSeq, err error)

// ApplyResolution records terminal resolution of (destPartID, opID) on the
// source partition: deletes the pending intent, advances the durable
// per-destination AckedThroughOpID watermark in O(1) (bridging non-outbox
// PartitionSeq gaps via a bounded [curAcked+1, minPending) key scan), and
// returns the new contiguous retiredThrough proof to send to the destination.
// Rejects OutcomeRejected on anchored intents with ErrAnchorRequiresAbort.
func ApplyResolution(
	r PartitionReader,
	w BatchWriter,
	destPartID partition.PartitionID,
	opID partition.PartitionSeq,
	outcome Outcome,
) (retiredThrough partition.PartitionSeq, err error)

// PendingIntentsFair scans unresolved intents round-robin across destinations
// starting from startDestPartID so one unavailable destination never starves
// sibling destinations.
func PendingIntentsFair(
	r PartitionReader,
	startDestPartID partition.PartitionID,
	perDestLimit, totalLimit int,
) ([]Intent, partition.PartitionID, error)
```

### Destination Embedded Helpers & Handler Registry

```go
// DestHandler executes one domain outbox action inside the destination
// partition's atomic Apply batch.
//
// Rules for handlers:
//   - Write all domain mutations exclusively through w (backed by a read-through
//     outbox.Overlay so handlers observe their own writes and may stage chained
//     outbox intents using destPartSeq, e.g. CreateRun -> Enqueue).
//   - Return Accepted(...) to commit domain writes + chained intents + sparse
//     Accepted outcome atomically.
//   - Return Rejected(reason, ...) on permanent domain rejection; any buffered
//     handler writes and trace events are discarded and only the Rejected
//     sparse outcome commits.
//   - Return a non-nil error only for transient/retryable failures (e.g.
//     ErrOverlayFull, ErrFenced); buffered writes are discarded and retried.
type DestHandler func(
	ctx context.Context,
	r PartitionReader,
	w BatchWriter,
	destPartSeq partition.PartitionSeq,
	intent Intent,
) (Outcome, error)

// DestRegistry maps OpKind -> DestHandler on a destination partition.
type DestRegistry struct { /* ... */ }

func NewDestRegistry() *DestRegistry
func (reg *DestRegistry) Register(kind OpKind, h DestHandler) error
func (reg *DestRegistry) SetHandlerTimeout(d time.Duration) // defaults to DefaultHandlerTimeout (2s)
func (reg *DestRegistry) SetSlowHandlerWarn(d time.Duration, logger *slog.Logger, onSlow func(OpKind, OpKey, time.Duration)) // defaults to DefaultSlowHandlerWarn (50ms)

type DeliveryStatus uint8

const (
	DeliveryApplied        DeliveryStatus = 1 // Fresh execution committed
	DeliveryCachedOutcome  DeliveryStatus = 2 // Dedup hit in sparse outcomes (> RetiredThroughOpID)
	DeliveryAlreadyRetired DeliveryStatus = 3 // Dedup hit via opID <= RetiredThroughOpID (zero Outcome)
)

type DeliveryResult struct {
	Status  DeliveryStatus
	Outcome Outcome
}

// ApplyDelivery executes intent with exactly-once semantics inside the
// destination partition's atomic batch (relying on the cluster invariant that
// PartitionIDs are never reused across distinct logical partitions):
//  0. Rejects misrouted intents where intent.DestPartID != localPartID with
//     ErrWrongPartition.
//  1. If intent.Key.SourceOpID <= RetiredThroughOpID(SourcePartID): returns
//     DeliveryAlreadyRetired without calling the handler.
//  2. If a sparse outcome exists for intent.Key: returns DeliveryCachedOutcome
//     with the exact persisted Outcome without calling the handler.
//  3. Otherwise invokes reg's DestHandler on an RYOW Overlay and atomically
//     flushes handler writes + sparse Outcome on Accepted (or only sparse
//     Outcome on Rejected).
func ApplyDelivery(
	ctx context.Context,
	localPartID partition.PartitionID,
	destPartSeq partition.PartitionSeq,
	r PartitionReader,
	w BatchWriter,
	intent Intent,
	reg *DestRegistry,
) (DeliveryResult, error)

// ApplyRetire validates targetPartID == localPartID (else ErrWrongPartition),
// monotonically advances RetiredThroughOpID(srcPartID) to
// max(current, retiredThrough), and atomically prunes all sparse outcomes for
// srcPartID with SourceOpID <= retiredThrough via a single DeleteRange.
func ApplyRetire(
	r PartitionReader,
	w BatchWriter,
	localPartID partition.PartitionID,
	targetPartID partition.PartitionID,
	srcPartID partition.PartitionID,
	retiredThrough partition.PartitionSeq,
) error
```

### Optional Compensation & Shared Dispatcher

```go
// Compensator handles permanent OutcomeRejected responses on the source
// partition (for example aborting a PendingEnqueue run or releasing an
// external-RunID Idem claim). Fire-and-deliver actions omit a compensator.
type Compensator func(ctx context.Context, intent Intent, outcome Outcome) error
```

One shared per-node `outbox.Dispatcher`:
1. Reads `PendingIntents` from active source partitions (plus fast-path
   immediate wakeups when a primary commits an intent).
2. Resolves `intent.DestPartID` through the cluster `Table` (following
   `PartitionMovedError` redirects automatically).
3. Sends generic `MsgOutboxDeliver`, triggers any registered `Compensator` on
   `OutcomeRejected`, commits `ApplyResolution` on the source partition, wakes
   any in-memory primary waiter (`WaiterHub`), and sends `MsgOutboxRetire` with
   the returned `retiredThrough` watermark.

---

## Reference Action Example: `OpKindNoop`

Below is the minimal complete reference pattern for adding a new outbox action.
`OpKindNoop` validates its payload, performs no domain mutations (or optionally
echoes metadata), and exercises the full exactly-once delivery, failover,
delayed-duplicate, retirement, and live-migration path.

```go
package outboxexample

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

const ReasonBadNoopPayload uint16 = 1

// NoopPayload is the domain payload carried by OpKindNoop.
// Engineers replace this struct with e.g. SavePausePayload or EnqueuePayload.
type NoopPayload struct {
	Tag uint64
}

func EncodeNoopPayload(p NoopPayload) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], p.Tag)
	return b[:]
}

func DecodeNoopPayload(b []byte) (NoopPayload, error) {
	if len(b) != 8 {
		return NoopPayload{}, fmt.Errorf("noop payload: want 8 bytes, got %d", len(b))
	}
	return NoopPayload{Tag: binary.LittleEndian.Uint64(b)}, nil
}

// 1. Source side: called inside the source partition's single atomic Apply
//    alongside the source domain write (using the WAL record's PartitionSeq).
func ApplySourceWithNoopOutbox(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	srcPartID partition.PartitionID,
	partSeq partition.PartitionSeq,
	destPartID partition.PartitionID,
	tag uint64,
) error {
	// ... apply source domain mutation to w here (e.g. SaveStep) ...

	return outbox.ApplyStageIntent(r, w, outbox.Intent{
		Key: outbox.OpKey{
			SourcePartID: srcPartID,
			SourceOpID:   partSeq, // must be the committed PartitionSeq
		},
		DestPartID: destPartID,
		Kind:       outbox.OpKindNoop,
		Payload:    EncodeNoopPayload(NoopPayload{Tag: tag}),
	})
}

// 2. Destination side: register the pure DestHandler once at startup.
func RegisterNoopHandler(reg *outbox.DestRegistry) error {
	return reg.Register(outbox.OpKindNoop, func(
		_ context.Context,
		_ outbox.PartitionReader,
		_ outbox.BatchWriter,
		_ partition.PartitionSeq,
		intent outbox.Intent,
	) (outbox.Outcome, error) {
		p, err := DecodeNoopPayload(intent.Payload)
		if err != nil {
			// Permanent validation error: buffered writes are discarded;
			// outbox.ApplyDelivery persists OutcomeRejected atomically.
			return outbox.Rejected(ReasonBadNoopPayload), nil
		}
		// Domain handlers write their destination mutations into w here
		// (e.g. pauseStore.ApplyPut(w, pause), or chained outbox.ApplyStageIntent
		// using destPartSeq). Returning Accepted commits everything atomically.
		return outbox.Accepted(EncodeNoopPayload(p)), nil
	})
}
```

### Checklist for Adding a Real Domain Action (e.g. `SaveStep + SavePause`)

1. Reserve a new `OpKind` constant and define a versioned binary payload codec.
2. Emit `outbox.ApplyStageIntent(w, ...)` inside the source mutation's `Apply`
   using that WAL record's committed `PartitionSeq` as `SourceOpID`.
3. Register the pure `DestHandler` in `outbox.DestRegistry` (writing all
   destination mutations through `w`; returning `Accepted`, `Rejected`, or a
   transient retry error).
4. If permanent rejection requires rolling back the source anchor, set
   `Intent.AnchorKey`, call `outbox.ApplyImplicitCommit(w, anchorKey)` on first
   normal mutation of that anchor, and register a `Compensator`.
5. Add a unit test + fault/duplicate/migration test exercising your `OpKind`
   through `ApplyStageIntent` -> `ApplyDelivery` -> `ApplyResolution` ->
   `ApplyRetire`.
