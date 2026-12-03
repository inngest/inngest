package statestore

import "github.com/oklog/ulid/v2"

// Key128 is an opaque 128-bit digest used for local TTL-keyed dedup/tombstone
// entries and token-fenced leases.
type Key128 [16]byte

// GlobalKeyRef identifies a cluster-wide TTL key routed to an authoritative
// key shard by (Namespace, Key).
type GlobalKeyRef struct {
	Namespace string
	Key       string
}

// LocalKeyFallback identifies a local TTL key on a specific record shard when a
// global key lookup misses or no global key shards are configured.
type LocalKeyFallback struct {
	RouteID ulid.ULID
	Key     Key128
}

// RecordKeys carries the caller-derived local and optional global TTL keys
// associated with a record on Create or Migrate.
type RecordKeys struct {
	LocalKeys []Key128
	GlobalKey *GlobalKeyRef
}

// Lease is the outcome of a first-writer-wins AcquireLease operation.
type Lease struct {
	Token       uint64
	Acquired    bool
	ExpiresAtMS int64
}

// TTLKeyStatus classifies the state of a TTL-keyed entry.
type TTLKeyStatus uint8

const (
	TTLKeyNotFound  TTLKeyStatus = 0
	TTLKeyCreated   TTLKeyStatus = 1
	TTLKeyExists    TTLKeyStatus = 2
	TTLKeyTombstone TTLKeyStatus = 3
)

// TTLKeyResult is the outcome of looking up or claiming a TTL key.
type TTLKeyResult struct {
	Status      TTLKeyStatus
	Value       ulid.ULID
	ExpiresAtMS int64
}

// --- SubRecord ---

// SubRecord is a keyed child entry attached to a parent record that splits
// small, hot metadata from an optional large payload.
//
// Storage layout and performance:
//   - All sub-records for a parent record share a compact directory blob
//     (storing Key, Label, Status, inline Meta, Payload length, and an
//     independent off-heap slab handle for Payload).
//   - Each non-empty Payload is stored in its own slab chain in hot memory and
//     isolated in the cold sub-record section on disk. Metadata-only reads
//     (LoadSubRecordsMeta and masked composite snapshots) read only the
//     directory and skip multi-MiB payloads entirely.
//   - Status transitions via SetSubRecordStatus(..., dropPayload=true)
//     immediately free the Payload slab chain and decrement the parent record's
//     aggregate payload byte counter while preserving inline Meta.
//
// Limits, idempotency, and lifecycle:
//   - Sub-records are scoped to and share the lifecycle of their parent record:
//     deleting the parent record atomically reclaims all sub-record directories
//     and payload chains, and migrating or tiering a record moves its
//     sub-records with it.
//   - PutSubRecord checks duplicate Key first (idempotent no-op returning nil),
//     then enforces PutSubRecordReq.MaxCount (ErrLimitExceeded), then enforces
//     PutSubRecordReq.MaxAggPayload against the parent record's live aggregate
//     payload bytes (ErrAggregateExceeded).
type SubRecord struct {
	// Key uniquely identifies this sub-record within its parent record.
	Key string
	// Label is an opaque caller-defined namespace or classifier stored with the
	// sub-record directory entry.
	Label string
	// Status is an opaque caller-defined status byte updated atomically via
	// SetSubRecordStatus.
	Status uint8
	// Meta is small hot metadata kept inline in the sub-record directory. It is
	// not counted toward MaxAggPayload and is preserved when Payload is dropped.
	Meta []byte
	// Payload is an optional large opaque body stored in a separate slab chain
	// and counted toward the parent record's aggregate payload budget.
	Payload []byte
}

// SubRecordMeta is the metadata-only view of a SubRecord returned by
// LoadSubRecordsMeta and composite snapshots without reading Payload chains.
type SubRecordMeta struct {
	Key     string
	Label   string
	Status  uint8
	HasMeta bool
	Meta    []byte
}

// PutSubRecordReq writes a SubRecord onto an existing parent record under
// explicit per-request count and aggregate-payload caps.
//
// Evaluation order under the parent record's exclusive lock:
//  1. Duplicate Key check: if a sub-record with Record.Key already exists
//     (including a previously persisted overflow sentinel), returns nil without
//     modifying state.
//  2. Count cap: if MaxCount > 0 and the parent record already holds at least
//     MaxCount sub-records, returns ErrLimitExceeded.
//  3. Aggregate payload cap: if len(Record.Payload) > 0, MaxAggPayload > 0, and
//     (live aggregate payload bytes + len(Record.Payload)) > MaxAggPayload:
//       - When RejectOnOverflow is true, storage atomically persists a
//         zero-payload sentinel entry (same Key and Label, Status set to
//         OverflowStatus, empty Meta and Payload, consuming 1 count slot and 0
//         payload bytes) to WAL and memory, then returns ErrAggregateExceeded.
//       - When RejectOnOverflow is false, storage leaves the record unchanged
//         and returns ErrAggregateExceeded.
type PutSubRecordReq struct {
	Record           SubRecord
	MaxCount         int
	MaxAggPayload    int64
	OverflowStatus   uint8
	RejectOnOverflow bool
}

// --- Mailbox ---

// MailboxAppendReq appends an item to a parent record and evaluates whether it
// satisfies an active single-reader MailboxWait on Mailbox.
//
// Mailbox overview and relationship to the parent record:
//   - A Mailbox is a named, single-reader coordination channel scoped to a
//     parent record. It shares the parent record's ordered item stack, pending
//     set, WAL stream, cold tiering, and deletion lifecycle.
//   - Rather than inspecting item payload bytes, storage tracks an opaque
//     caller-supplied ItemTag string per item (persisted inside the record's
//     mailbox state blob only when non-empty, adding zero overhead for untagged
//     items). When scanning the parent record's item stack after a waiter's
//     SeenItemID, an item matches Mailbox iff its recorded ItemTag == Mailbox.
//   - SaveMailboxItem enforces closed-mailbox rejection (ErrMailboxClosed),
//     duplicate/idempotent ItemID checks (ErrDuplicateItem on payload mismatch;
//     idempotent wait re-evaluation on identical payload), and explicit
//     MaxItems (ErrLimitExceeded) and MaxStateSize (ErrAggregateExceeded) caps
//     in a single atomic critical section.
type MailboxAppendReq struct {
	// Mailbox names the target mailbox within the parent record.
	Mailbox string
	// ItemID is the unique item key written to the parent record's item map and
	// ordered stack.
	ItemID string
	// Value is the opaque item payload stored under ItemID.
	Value []byte
	// ItemTag is an opaque mailbox tag associated with ItemID for mailbox stack
	// matching. Empty means the item is stored normally but does not match any
	// mailbox scan.
	ItemTag string
	// MaxItems bounds the parent record's total item count before inserting a
	// new item. Values <= 0 mean unlimited.
	MaxItems int
	// MaxStateSize bounds the parent record's aggregate item payload byte size
	// after inserting a new item. Values <= 0 mean unlimited.
	MaxStateSize int
}

// MailboxBatch configures batch-cut semantics on a MailboxWait.
//
// Unlike single-item waits (which return the first matching ItemID and record a
// MailboxAnswer), a batch wait computes a cutoff ItemID along the parent
// record's stack and atomically persists a cutoff item under MailboxWait.WaitID
// containing {"cut":"<itemID>"} (or {"cut":null} when no matching item exists).
type MailboxBatch struct {
	// Drain wakes immediately even when no matching unread items exist, writing
	// a {"cut":null} item under WaitID.
	Drain bool
	// Unread indicates the caller already holds unread items; if no matching
	// items appear after SeenItemID, storage falls back to scanning from the
	// start of the stack and wakes immediately.
	Unread bool
	// Max caps the number of matching items covered by the batch cutoff. Nil
	// covers all matching items after SeenItemID.
	Max *int
}

// MailboxWait registers at most one active single-reader wait for Mailbox on a
// parent record.
//
// Atomic 1-RTT semantics (RecordMailboxWait):
//   - If Mailbox is already closed, WaitID is removed from the parent record's
//     pending set and a MailboxWake with Closed=true is returned immediately.
//   - If RequirePending is true and WaitID is no longer in the parent record's
//     pending set, the wait is not registered; storage returns any already-saved
//     batch cut or MailboxAnswer, or a MailboxWake with Ended=true.
//   - Otherwise, storage records the wait under Mailbox and immediately scans
//     the parent record's stack after SeenItemID for items tagged with Mailbox.
//     If satisfied immediately, storage removes WaitID from pending, records
//     the cutoff item (batch) or MailboxAnswer (single-item), and returns the
//     MailboxWake in the same round trip.
type MailboxWait struct {
	// Mailbox names the mailbox being waited on (at most one active wait per
	// mailbox on a parent record).
	Mailbox string
	// WaitID identifies this wait operation in the parent record's pending set,
	// cutoff/timeout item key, and answered-wait table.
	WaitID string
	// SeenItemID is the last stack item ID already observed by the reader. Only
	// items appearing strictly after SeenItemID in stack order are considered
	// unread (empty scans from the beginning of the stack).
	SeenItemID string
	// RequirePending guards wait registration against concurrent completion by
	// requiring WaitID to still be present in the parent record's pending set.
	RequirePending bool
	// Batch enables batch-cut mode when non-nil; nil selects single-item mode.
	Batch *MailboxBatch
	// Meta is opaque caller-owned metadata persisted with the wait and echoed
	// back verbatim on MailboxWake and LoadMailboxWaits.
	Meta []byte
}

// MailboxClose permanently closes Mailbox on a parent record and records a
// cutoff item under ItemID covering the last matching item on the stack.
// Subsequent SaveMailboxItem calls for Mailbox fail with ErrMailboxClosed, and
// any active wait on Mailbox is woken with Closed=true.
type MailboxClose struct {
	Mailbox string
	ItemID  string
}

// MailboxAnswer records the matching ItemID that satisfied a single-item wait.
// It is retained in the parent record's mailbox state until DeleteMailboxWait
// so retries after a lost response receive the same ItemID rather than Ended.
type MailboxAnswer struct {
	Mailbox string
	WaitID  string
	ItemID  string
}

// MailboxWaitSet is the persisted mailbox coordination snapshot for a parent
// record (active waits, closed mailbox names, and pending single-item answers).
// Internal item tags are omitted from MailboxWaitSet.
type MailboxWaitSet struct {
	Waits    []MailboxWait
	Closed   []string
	Answered []MailboxAnswer
}

// MailboxWake describes a MailboxWait satisfied by SaveMailboxItem,
// RecordMailboxWait, TimeoutMailboxWait, or CloseMailbox.
type MailboxWake struct {
	// Wait is a deep copy of the satisfied MailboxWait (including opaque Meta).
	Wait MailboxWait
	// ItemID is the matching item ID that satisfied a single-item wait (empty
	// for batch cuts, timeouts, closures, and Ended wakes).
	ItemID string
	// TimedOut is true when TimeoutMailboxWait satisfied the wait.
	TimedOut bool
	// Closed is true when CloseMailbox (or registering on an already-closed
	// mailbox) satisfied the wait.
	Closed bool
	// HasPending reports whether the parent record still has other items in its
	// pending set after WaitID was removed.
	HasPending bool
	// Ended is true when RecordMailboxWait with RequirePending=true observed
	// that WaitID had already left the pending set via another path without a
	// recorded cutoff or MailboxAnswer.
	Ended bool
}
