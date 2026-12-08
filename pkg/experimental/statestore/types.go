package statestore

import "github.com/oklog/ulid/v2"

// Key128 is a 128-bit digest for a record's local expiring key.
type Key128 [16]byte

// GlobalKeyRef identifies an expiring key across the cluster.  the client uses
// Namespace and Key together to find the shard that owns the key.
type GlobalKeyRef struct {
	Namespace string
	Key       string
}

// LocalKeyFallback identifies a local key by a record ID and a key digest.
// the cluster client and single-shard adapter ignore it in LookupKey.
type LocalKeyFallback struct {
	RouteID ulid.ULID
	Key     Key128
}

// RecordKeys lists the local keys and optional cluster-wide key the caller
// supplies to CreateRecord, including when replacing a record during migration.
type RecordKeys struct {
	LocalKeys []Key128
	GlobalKey *GlobalKeyRef
}

// Lease is the result of AcquireLease.  the cluster client and single-shard
// adapter return Acquired as true and leave Token and ExpiresAtMS at zero, so
// callers get no exclusive access.
type Lease struct {
	Token       uint64
	Acquired    bool
	ExpiresAtMS int64
}

// TTLKeyStatus reports whether an expiring key is missing, was just claimed,
// was already claimed, or marks a deleted record.
type TTLKeyStatus uint8

const (
	TTLKeyNotFound  TTLKeyStatus = 0
	TTLKeyCreated   TTLKeyStatus = 1
	TTLKeyExists    TTLKeyStatus = 2
	TTLKeyTombstone TTLKeyStatus = 3
)

// TTLKeyResult reports the outcome of looking up or claiming an expiring key.
// for an existing key or a tombstone, Value is the associated record ID.
type TTLKeyResult struct {
	Status      TTLKeyStatus
	Value       ulid.ULID
	ExpiresAtMS int64
}

// --- SubRecord ---

// SubRecord is a child entry with its own key, status, metadata, and optional
// payload.  the execution adapter uses it to save a deferred function call and
// its input.
//
// in memory, a parent record has one directory for its sub-records.  each
// entry stores Key, Label, Status, and Meta, plus the length and handle of any
// nonempty Payload.  each payload has its own off-heap slab chain, so
// SectionSubRecordsMeta reads only the directory for a record in memory.
//
// on disk, the record's sub-record section contains both the entry fields
// and payload bytes, so a metadata-only read still reads that section.
// SetSubRecordStatus with dropPayload set frees the payload's slab chain and
// reduces the parent's payload byte count in the same write, preserving Meta.
//
// deleting a parent record removes its sub-record directory and payloads.
// moving a record between shards or from memory to disk moves its sub-records
// with it.
//
// PutSubRecord checks Key first and returns nil without changing an existing
// entry.  for a new key, it checks MaxCount before MaxAggPayload and returns
// ErrLimitExceeded or ErrAggregateExceeded when the corresponding limit is
// exceeded.
type SubRecord struct {
	// Key uniquely identifies this sub-record within its parent record.
	Key string
	// Label is a caller-defined name for grouping entries.  the execution
	// adapter stores the deferred function's slug here.
	Label string
	// Status is a caller-defined byte.  the execution adapter uses it for
	// deferred call states such as scheduled, aborted, and rejected.
	Status uint8
	// Meta contains caller-defined bytes that do not count toward MaxAggPayload.
	Meta []byte
	// Payload contains optional data in the caller's format and counts toward
	// MaxAggPayload.
	Payload []byte
}

// SubRecordMeta is the view returned by LoadSections with SectionSubRecordsMeta.
// it includes the sub-record's key, label, status, and metadata so callers can
// inspect entries without receiving their payloads.
type SubRecordMeta struct {
	Key     string
	Label   string
	Status  uint8
	HasMeta bool
	Meta    []byte
}

// PutSubRecordReq supplies a child entry and limits for a write to an existing
// parent record.  PutSubRecord keeps the parent record locked from the checks
// through the write so another insert cannot change the count or byte total.
//
// if adding a payload would exceed MaxAggPayload with RejectOnOverflow set,
// the store saves the rejected entry before returning ErrAggregateExceeded.
// the entry counts as one sub-record and uses zero payload bytes.  when the
// WAL is enabled, it records the request so replay restores the rejected entry.
type PutSubRecordReq struct {
	Record SubRecord
	// MaxCount limits the number of sub-records on the parent.  if the parent
	// is at or above a positive limit, PutSubRecord returns ErrLimitExceeded
	// before checking MaxAggPayload.  zero or less disables the count limit.
	MaxCount int
	// MaxAggPayload limits the total payload bytes on the parent.  adding a
	// nonempty payload that takes the total above a positive limit returns
	// ErrAggregateExceeded.  zero or less disables the byte limit.
	MaxAggPayload  int64
	OverflowStatus uint8
	// RejectOnOverflow tells PutSubRecord to save the rejected entry's key and
	// label with OverflowStatus and empty Meta and Payload.  a retry of the
	// same key returns nil because the entry already exists.  when false,
	// ErrAggregateExceeded leaves the parent record unchanged.
	RejectOnOverflow bool
}

// --- Mailbox ---

// MailboxAppendReq describes an item to save on a parent record and names the
// mailbox to check for a wait in the same write.  a mailbox has a name within
// that record and one reader.  it uses the record's item order, pending set,
// and WAL, and moves or is deleted with the record.
//
// a wait matches an item when its ItemTag equals the mailbox name.  this
// lets the store check for matches without decoding the item payloads.
type MailboxAppendReq struct {
	// Mailbox names the target mailbox.  a closed mailbox returns
	// ErrMailboxClosed before the store checks the item.
	Mailbox string
	// ItemID is the key added to the parent record's item map and order.
	// reusing the ID with the same bytes checks the wait again without
	// saving a second item.  different bytes return ErrDuplicateItem.
	ItemID string
	// Value is the caller's payload stored under ItemID.
	Value []byte
	// ItemTag names the mailbox that can match this item.  the store saves
	// only nonempty tags in the record's mailbox state, since untagged
	// items cannot match a wait.
	ItemTag string
	// MaxItems limits the parent record's item count.  if the record is at or
	// above a positive limit, an append with a new ID returns ErrLimitExceeded.
	// zero or less disables the item limit.
	MaxItems int
	// MaxStateSize limits the parent record's StateSize after adding Value.
	// exceeding a positive limit returns ErrAggregateExceeded.  zero or less
	// disables the size limit.
	MaxStateSize int
}

// MailboxBatch sets how a mailbox wait marks a group of matching items.
// the store saves the batch result under MailboxWait.WaitID.  the result is a
// JSON object whose cut field contains the last matching item ID in the batch,
// or null for an empty batch.
type MailboxBatch struct {
	// Drain completes the wait at registration even if the batch is empty.
	Drain bool
	// Unread tells the store the reader already has unread items, so
	// RecordMailboxWait completes the wait at registration.  if no item
	// matches after SeenItemID, it scans from the start without a Max limit.
	Unread bool
	// Max limits the number of matches after SeenItemID in the batch.
	// a nil Max includes all matches, and zero or less selects none.
	Max *int
}

// MailboxWait describes one reader's wait on a named mailbox.  RecordMailboxWait
// saves the wait and checks for matching items in one operation so an item
// saved before registration can still wake the reader.  if the mailbox is
// closed, it removes WaitID from the pending set and returns a wake with Closed
// set to true.
//
// when matching items satisfy the wait at registration, the store removes
// WaitID from the pending set and saves the result in the same write.  a
// batch wait saves the cutoff item under WaitID, and a single-item wait saves
// the first matching item ID as a MailboxAnswer.
type MailboxWait struct {
	// Mailbox names the mailbox.  the store registers one wait per mailbox.
	Mailbox string
	// WaitID identifies the wait in the pending set and in a saved answer.
	// it is also the key for a batch result or timeout item.
	WaitID string
	// SeenItemID is the last item the reader saw.  scans begin after that
	// ID, or at the start if it is empty or missing from the item order.
	SeenItemID string
	// RequirePending requires WaitID in the pending set before registration.
	// if the ID is missing, RecordMailboxWait returns a wake for a saved batch
	// result or MailboxAnswer if present.  otherwise it returns a wake with
	// Ended set to true.
	RequirePending bool
	// Batch selects a batch wait when set.  a nil Batch selects one item.
	Batch *MailboxBatch
	// Meta contains bytes supplied by the caller.  the store returns them
	// with MailboxWake and with the wait in SectionMailboxWaits.
	Meta []byte
}

// MailboxClose permanently closes a named mailbox on a parent record.
// CloseMailbox saves the last matching item ID, or null if no item matches,
// as the cutoff under ItemID if that key is free.  later appends to the
// mailbox return ErrMailboxClosed, and a wait registered when the mailbox
// closes receives a wake with Closed set.
type MailboxClose struct {
	Mailbox string
	ItemID  string
}

// MailboxAnswer records the item ID that RecordMailboxWait found for a
// single-item wait.  the record keeps the answer until DeleteMailboxWait so a
// retry after a lost response can return the same item ID.
type MailboxAnswer struct {
	Mailbox string
	WaitID  string
	ItemID  string
}

// MailboxWaitSet contains the registered waits, closed mailbox names, and
// saved single-item answers from LoadSections with SectionMailboxWaits.
// item tags stay with the record and are omitted from this result.
type MailboxWaitSet struct {
	Waits    []MailboxWait
	Closed   []string
	Answered []MailboxAnswer
}

// MailboxWake reports why a mailbox wait ended or what item woke the reader.
// SaveMailboxItem, RecordMailboxWait, TimeoutMailboxWait, and CloseMailbox
// return it when the caller has a wait result to act on.
type MailboxWake struct {
	// Wait is a copy of the wait, including its batch settings and Meta bytes.
	Wait MailboxWait
	// ItemID is the item ID passed to SaveMailboxItem or the first match
	// returned by RecordMailboxWait for a single-item wait.  a batch result
	// from RecordMailboxWait, a timeout, a close, or an Ended wake leaves
	// ItemID empty.
	ItemID string
	// TimedOut is true when TimeoutMailboxWait completed the wait.
	TimedOut bool
	// Closed is true when the mailbox closed or was already closed at
	// registration.
	Closed bool
	// HasPending reports whether the record has pending IDs after a wait
	// completes.  a wake with Ended set leaves HasPending false.
	HasPending bool
	// Ended is true when RecordMailboxWait requires a pending WaitID and
	// finds that the ID is gone and there is no saved result for the wait.
	Ended bool
}
