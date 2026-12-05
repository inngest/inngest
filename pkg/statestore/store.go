package statestore

import (
	"context"

	"github.com/oklog/ulid/v2"
)

// KeyedBlob is an opaque byte value associated with a string item ID and an
// optional opaque mailbox tag.
type KeyedBlob struct {
	ID   string
	Data []byte
	// Tag is an optional opaque mailbox tag associated with this item (empty for
	// normal items).
	Tag string
}

// RecordMeta holds a record's storage-managed header fields alongside an opaque
// caller-encoded metadata body.
//
// Hot scalar fields (AuxVersion, UserFlags, StartedAtMS, MetaSize, EventSize,
// StateSize, StepCount) stay typed in off-heap headers and cold Page 0 so
// hot-path metadata reads and updates avoid decoding Body.
type RecordMeta struct {
	ID           ulid.ULID
	Body         []byte // opaque caller-encoded metadata
	MetaSize     int64
	AuxVersion   int64 // caller-defined mutable version
	UserFlags    uint8 // caller-defined hot flags bitmask
	StartedAtSet bool
	StartedAtMS  int64 // write-once unix milliseconds
	// Storage-computed metrics populated on read:
	EventSize int
	StateSize int
	StepCount int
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

// SectionMask selects which sections of a record LoadSections populates in a
// single tear-free snapshot.
type SectionMask uint32

const (
	SectionMeta SectionMask = 1 << iota
	SectionEvents
	SectionItems
	SectionItemInputs
	SectionOrder
	SectionPending
	SectionSubRecordsMeta
	SectionMailboxWaits
	SectionSubRecords

	// SectionAll selects all record sections.
	SectionAll SectionMask = SectionMeta | SectionEvents | SectionItems | SectionItemInputs | SectionOrder | SectionPending | SectionSubRecordsMeta | SectionMailboxWaits | SectionSubRecords
)

// RecordSections holds a tear-free subset of a record's stored sections.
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

// Store is the record-oriented storage interface implemented by the statestore
// cluster client and single-shard adapters. All payloads (RecordMeta.Body,
// Events, Items, ItemInputs, SubRecord Meta/Payload, Mailbox items/wait Meta)
// are opaque byte slices to storage.
type Store interface {
	CreateRecord(ctx context.Context, req CreateRecordReq) (RecordSections, error)
	DeleteRecord(ctx context.Context, req DeleteRecordReq) error
	RecordExists(ctx context.Context, id ulid.ULID) (bool, error)
	UpdateRecordMeta(ctx context.Context, id ulid.ULID, patch MetaPatch) error
	IncrementMetaSize(ctx context.Context, id ulid.ULID, delta int64) error
	LoadSections(ctx context.Context, id ulid.ULID, mask SectionMask) (RecordSections, error)
	LoadItemsByID(ctx context.Context, id ulid.ULID, itemIDs []string) (map[string][]byte, error)
	AppendItem(ctx context.Context, req AppendItemReq) (AppendItemResult, error)
	SetPending(ctx context.Context, id ulid.ULID, pending []string) error
	PutSubRecord(ctx context.Context, id ulid.ULID, req PutSubRecordReq) error
	SetSubRecordStatus(ctx context.Context, id ulid.ULID, key string, status uint8, dropPayload bool) error
	SaveMailboxItem(ctx context.Context, id ulid.ULID, req MailboxAppendReq) (*MailboxWake, error)
	RecordMailboxWait(ctx context.Context, id ulid.ULID, wait MailboxWait) (*MailboxWake, error)
	TimeoutMailboxWait(ctx context.Context, id ulid.ULID, mailbox, waitID string, data []byte) (*MailboxWake, error)
	CloseMailbox(ctx context.Context, id ulid.ULID, closing MailboxClose) (*MailboxWake, bool, error)
	DeleteMailboxWait(ctx context.Context, id ulid.ULID, mailbox, waitID string) error
	AcquireLease(ctx context.Context, routeID ulid.ULID, key Key128) (Lease, error)
	ReleaseLease(ctx context.Context, routeID ulid.ULID, key Key128, token uint64) error
	LookupKey(ctx context.Context, ref GlobalKeyRef, fallback *LocalKeyFallback) (TTLKeyResult, error)
	Close() error
}
