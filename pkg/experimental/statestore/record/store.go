// Package record defines the storage API for records and their sections.
package record

import (
	"context"

	"github.com/oklog/ulid/v2"
)

// Store reads and writes records through the statestore cluster client or a
// single-shard adapter.  a record groups data into sections such as metadata,
// events, and items so callers can read them together or separately.  callers
// choose the byte format for payloads such as RecordMeta.Body and event data.
type Store interface {
	// CreateRecord returns the record's Meta, Events, Items, and Order on
	// creation or with ErrAlreadyExists.  a successful call with ReplaceIfExists
	// returns empty RecordSections.  ErrTombstoned includes the deleted record's
	// ID in TombstoneID.
	CreateRecord(ctx context.Context, req CreateRecordReq) (RecordSections, error)
	DeleteRecord(ctx context.Context, req DeleteRecordReq) error
	RecordExists(ctx context.Context, id ulid.ULID) (bool, error)
	// UpdateRecordMeta applies the fields selected by MetaPatch in one write.
	// a missing or deleted record returns ErrNotFound.
	UpdateRecordMeta(ctx context.Context, id ulid.ULID, patch MetaPatch) error
	// IncrementMetaSize adds a positive or negative byte count to
	// RecordMeta.MetaSize.  the checkpoint handler and metadata API use it to
	// save the byte count for new metadata spans.  later requests use the saved
	// total to check the run's metadata limit.
	IncrementMetaSize(ctx context.Context, id ulid.ULID, delta int64) error
	// LoadSections reads the sections selected by mask from one snapshot of the
	// record.  SectionMeta | SectionPending returns metadata and pending item
	// IDs together.  a zero mask returns only RunLSN for a live record, and a
	// missing or deleted record returns ErrNotFound for any mask.
	//
	// this allows you to query for single or many parts of a run's data in one
	// rtt call
	LoadSections(ctx context.Context, id ulid.ULID, mask SectionMask) (RecordSections, error)
	// LoadItemsByID reads saved payloads such as step results and mailbox
	// messages for the requested IDs.  it skips IDs without a saved payload,
	// including IDs with only an input.  a missing or deleted record returns
	// an empty map.
	LoadItemsByID(ctx context.Context, id ulid.ULID, itemIDs []string) (map[string][]byte, error)
	// AppendItem saves the item and removes its ID from the pending set in one
	// write.  an existing ID with matching bytes returns ErrIdempotentItem with
	// the current HasPending value.  different bytes return ErrDuplicateItem.
	AppendItem(ctx context.Context, req AppendItemReq) (AppendItemResult, error)
	// SetPending replaces the entire pending set.  an empty list clears it.
	// a missing or deleted record returns nil.
	SetPending(ctx context.Context, id ulid.ULID, pending []string) error
	// PutSubRecord adds a child entry with its own key, status, metadata, and
	// optional payload to an existing record.  the execution adapter uses a
	// sub-record for each deferred function call and stores its input in Payload.
	// if the key already exists on that parent, the call returns nil and leaves
	// the entry unchanged.
	PutSubRecord(ctx context.Context, id ulid.ULID, req PutSubRecordReq) error
	// SetSubRecordStatus removes Payload with the status update when dropPayload
	// is true.  Meta remains available, and the removed bytes no longer count
	// toward MaxAggPayload.
	SetSubRecordStatus(ctx context.Context, id ulid.ULID, key string, status uint8, dropPayload bool) error
	// SaveMailboxItem returns a nil wake when no wait is ready.
	SaveMailboxItem(ctx context.Context, id ulid.ULID, req MailboxAppendReq) (*MailboxWake, error)
	// RecordMailboxWait returns a nil wake when the new wait stays active.
	RecordMailboxWait(ctx context.Context, id ulid.ULID, wait MailboxWait) (*MailboxWake, error)
	// TimeoutMailboxWait returns a nil wake if the mailbox has no wait with
	// waitID.  this protects a newer wait on the same mailbox from a late timeout.
	TimeoutMailboxWait(ctx context.Context, id ulid.ULID, mailbox, waitID string, data []byte) (*MailboxWake, error)
	// CloseMailbox returns whether the record has pending item IDs after the
	// close, even when the wake is nil.
	CloseMailbox(ctx context.Context, id ulid.ULID, closing MailboxClose) (*MailboxWake, bool, error)
	DeleteMailboxWait(ctx context.Context, id ulid.ULID, mailbox, waitID string) error
	// AcquireLease sets Acquired to true for every caller, so callers can run
	// concurrently for the same key.  ReleaseLease changes no state.
	AcquireLease(ctx context.Context, routeID ulid.ULID, key Key128) (Lease, error)
	ReleaseLease(ctx context.Context, routeID ulid.ULID, key Key128, token uint64) error
	// LookupKey ignores fallback in both implementations.  the cluster client
	// requires a key shard for a non-empty key.  the single-shard adapter always
	// returns TTLKeyNotFound.
	LookupKey(ctx context.Context, ref GlobalKeyRef, fallback *LocalKeyFallback) (TTLKeyResult, error)
	// Close shuts down the engine in a single-shard adapter.  the cluster client
	// leaves its transport and coordinator open for their owner to close.
	Close() error
}

// KeyedBlob is an opaque byte value associated with a string item ID and an
// optional opaque mailbox tag.
type KeyedBlob struct {
	ID   string
	Data []byte
	// Tag is an optional opaque mailbox tag associated with this item (empty for
	// normal items).
	Tag string
}

// RecordMeta contains the fields returned in a record's Meta section.  the
// store keeps the counters, version, flags, and start time outside Body so it
// can update them without decoding the caller's metadata.  a replacement
// keeps the caller's nonzero EventSize, StateSize, and StepCount.
type RecordMeta struct {
	ID ulid.ULID
	// Body contains metadata bytes in the caller's format.
	Body []byte
	// MetaSize is the cumulative metadata byte count supplied by callers.  the
	// tracing code uses it to check the run's metadata limit.
	MetaSize int64
	// AuxVersion is a caller-defined version.  the execution adapter stores
	// the SDK request version here.
	AuxVersion int64
	// UserFlags stores caller-defined bits that MetaPatch can update separately.
	UserFlags uint8
	// StartedAtSet marks StartedAtMS as set, including when its value is zero.
	StartedAtSet bool
	// StartedAtMS is the start time in milliseconds since the unix epoch.
	// UpdateRecordMeta sets it only once.
	StartedAtMS int64
	// EventSize is the byte count for the record's events.
	EventSize int
	// StateSize tracks event and item bytes.  when AppendItem saves a payload,
	// it counts the payload bytes in place of the matching input bytes.
	StateSize int
	// StepCount counts saved item payloads such as step results and mailbox
	// messages.
	StepCount int
	// QueueRoutingKey is an immutable 16-byte routing key set on creation
	// (preserved across UpdateRecordMeta and across MigrateRecord when the
	// replacement leaves QueueRoutingKey zero).
	QueueRoutingKey [16]byte
}

// MetaPatch specifies an atomic partial update to a record's metadata.
type MetaPatch struct {
	// Body replaces RecordMeta.Body when ReplaceBody is true.
	Body        []byte
	ReplaceBody bool
	// UserFlagsMask selects which bits of RecordMeta.UserFlags are updated to
	// the corresponding bits in UserFlagsVal (0 leaves UserFlags unchanged).
	UserFlagsMask uint8
	UserFlagsVal  uint8
	// AuxVersion replaces RecordMeta.AuxVersion when non-nil.
	AuxVersion *int64
	// StartedAtMS sets RecordMeta.StartedAtMS once when non-nil and not yet set.
	StartedAtMS *int64
}

// SectionMask selects the record sections that LoadSections returns in one
// snapshot.  combine section flags with |, or use SectionAll to select every
// section.  a zero mask returns only RunLSN for a live record.
type SectionMask uint32

const (
	SectionMeta SectionMask = 1 << iota
	SectionEvents
	// SectionItems includes inputs for IDs without a saved item payload.
	// each input appears in the input field of a JSON object.
	SectionItems
	SectionItemInputs
	// SectionOrder selects the list of item IDs in their stored order.
	SectionOrder
	SectionPending
	// SectionSubRecordsMeta selects child entry details such as status and
	// metadata while leaving out the payload bytes.
	SectionSubRecordsMeta
	SectionMailboxWaits
	SectionSubRecords

	// SectionAll selects all record sections.
	SectionAll SectionMask = SectionMeta | SectionEvents | SectionItems | SectionItemInputs | SectionOrder | SectionPending | SectionSubRecordsMeta | SectionMailboxWaits | SectionSubRecords
)

// RecordSections contains data from one record, grouped into sections such as
// metadata, events, and item payloads.  LoadSections fills the section fields
// selected by SectionMask and leaves the other section fields at their zero
// values.  all requested sections show the record at the same point in time.
type RecordSections struct {
	// RunLSN is the shard WAL LSN observed atomically under the record's lock.
	RunLSN         uint64
	Meta           RecordMeta
	Events         [][]byte
	Items          map[string][]byte
	ItemInputs     map[string][]byte
	Order          []string
	Pending        []string
	SubRecords     []SubRecord
	SubRecordsMeta []SubRecordMeta
	MailboxWaits   MailboxWaitSet
	// TombstoneID is populated when CreateRecord returns ErrTombstoned,
	// identifying the tombstoned record ID associated with the colliding key.
	TombstoneID ulid.ULID
}

// CreateRecordReq creates a new record (ReplaceIfExists == false) or atomically
// replaces an existing record snapshot (ReplaceIfExists == true).
//
// When ReplaceIfExists is false:
//   - If Keys.GlobalKey is non-nil and global key shards are configured, the
//     cluster client claims Keys.GlobalKey before routing to the record shard.
//   - If a live record already owns one of Keys, CreateRecord returns
//     (existingRecordSections, ErrAlreadyExists).
//   - If a tombstone owns one of Keys, CreateRecord returns
//     (RecordSections{TombstoneID: origID}, ErrTombstoned).
//
// When ReplaceIfExists is true:
//   - If Keys.GlobalKey belongs to a deleted record, CreateRecord returns
//     (RecordSections{TombstoneID: origID}, ErrTombstoned).
//   - Otherwise the record is written on its record shard, preserving any
//     live local/global keys previously owned by the record for subsequent
//     deletion tombstoning.  a global key that another live record owns
//     stays with that record.
type CreateRecordReq struct {
	ID              ulid.ULID
	Meta            RecordMeta
	Events          [][]byte
	EventSize       int // caller-computed event byte size (if <= 0, computed from Events)
	Items           []KeyedBlob
	ItemInputs      []KeyedBlob
	Order           []string
	Pending         []string
	SubRecords      []SubRecord
	MailboxWaits    MailboxWaitSet
	Keys            RecordKeys
	ReplaceIfExists bool
}

// DeleteRecordReq deletes a record by ID.
type DeleteRecordReq struct {
	ID ulid.ULID
	// SkipOutbox skips enqueueing cross-shard GlobalKey tombstones (used for
	// migration deletes where ownership moved rather than the record ending).
	SkipOutbox bool
}

// AppendItemReq appends a single keyed item to a record's item map and order.
type AppendItemReq struct {
	ID            ulid.ULID
	ItemID        string
	Data          []byte
	Tag           string // optional opaque mailbox tag
	MetaSizeDelta int64
}

// AppendItemResult is the outcome of AppendItem.
type AppendItemResult struct {
	HasPending bool
}
