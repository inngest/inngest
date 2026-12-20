package engine

import (
	"errors"
	"io"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// ErrClosed is returned when an Engine operation is invoked after Close.
var ErrClosed = errors.New("statestore/kvstore: engine is closed")

// Engine stores committed records for one shard.  the Table is its only
// caller.  Apply is called from one goroutine at a time, in LSN order.
// reads can run at the same time as Apply.
type Engine interface {
	// Apply writes the mutations and records lsn as the applied LSN, as one
	// atomic change.  after a crash the engine contains every mutation up to
	// the applied LSN it reports and none after it.
	Apply(muts []Mutation, lsn uint64) error
	// AppliedLSN returns the LSN of the last Apply the engine contains.  a
	// new engine returns zero.
	AppliedLSN() uint64
	// Flush makes every applied mutation durable.  it returns the applied
	// LSN that is durable when it returns.  the WAL can be reclaimed up to
	// that LSN and not past it.
	Flush() (uint64, error)

	// GetMeta reads the meta record of a key.  it does not read the value.
	// it does not check the expiry.
	GetMeta(k kvstore.Key) (kvstore.Meta, bool, error)
	// Get reads the meta record and the value of a key.  the caller must
	// call Release on the returned value when it is done with the bytes.
	// it does not check the expiry.
	Get(k kvstore.Key) (kvstore.Meta, Pinned, bool, error)

	// GetListItemSeq looks up the arrival number and value byte length of
	// itemID in list k using the ID index.
	GetListItemSeq(k kvstore.Key, itemID string) (seq uint64, valLen uint32, ok bool, err error)
	// ScanListItems calls fn for each item of list k with minSeq <= seq <=
	// maxSeq in ascending arrival order.  when maxSeq is zero or minSeq
	// exceeds maxSeq it returns nil without reading.  val is valid only for
	// the duration of fn.  returning false from fn stops the scan early.
	ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error

	// ScanMeta calls fn for meta records in the engine's key order, from
	// the position in cursor, until fn returns false or limit records were
	// read.  it returns the cursor for the next call, or nil at the end.  a
	// nil cursor starts at the first key.  the sweeper uses it.
	ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) ([]byte, error)

	Close() error
}

// PartitionSeqEngine is implemented by backing engines that persist
// partition-local logical PartitionSeq alongside physical GroupLSN.
type PartitionSeqEngine interface {
	AppliedPartitionSeq() partition.PartitionSeq
	ApplyWithPartitionSeq(muts []Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error
}

// LogicalSnapshotListItem is one committed list item in a logical partition snapshot.
type LogicalSnapshotListItem struct {
	Seq   uint64
	ID    string
	Value []byte
}

// LogicalSnapshotEntry is one committed key (value or list header plus its items)
// in a logical partition snapshot exported or imported across partition migration.
type LogicalSnapshotEntry struct {
	Key   kvstore.Key
	Meta  kvstore.Meta
	Value []byte
	Items []LogicalSnapshotListItem
}

// PartitionSnapshotter is an optional Engine capability for exporting and
// importing a logical partition snapshot keyed by PartitionSeq (decoupled from
// physical GroupLSN).
type PartitionSnapshotter interface {
	ExportLogicalSnapshot() (partition.PartitionSeq, []LogicalSnapshotEntry, error)
	ImportLogicalSnapshot(partSeq partition.PartitionSeq, entries []LogicalSnapshotEntry) error
}

// ListMetaScanner is an optional Engine capability that reads a list's header
// metadata and scans its items from one consistent committed snapshot.
type ListMetaScanner interface {
	// ScanListWithMeta reads the meta record of list k and, if present and
	// checkMeta returns true (or checkMeta is nil), calls fn for each item
	// with minSeq <= seq <= maxSeq in ascending arrival order from the same
	// committed snapshot.  When checkMeta returns false, ScanListWithMeta
	// returns (meta, true, nil) without calling fn.  val is valid only for
	// the duration of fn.
	ScanListWithMeta(
		k kvstore.Key,
		minSeq, maxSeq uint64,
		checkMeta func(kvstore.Meta) bool,
		fn func(seq uint64, itemID string, val []byte) bool,
	) (kvstore.Meta, bool, error)
}

// ListSnapshot is an immutable point-in-time read view of committed list items
// in an Engine. Callers must call Close when done.
type ListSnapshot interface {
	ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error
	Close() error
}

// ListSnapshotter is an optional Engine capability that captures an immutable
// point-in-time snapshot of committed list items so Table can snapshot the
// engine under the stripe lock alongside the overlay and scan off-lock without
// retrying on concurrent writes.
type ListSnapshotter interface {
	NewListSnapshot(k kvstore.Key) (ListSnapshot, error)
}

// RangeSnapshot is an immutable point-in-time read view of committed
// directory entries in an Engine. Callers must call Close when done.
type RangeSnapshot interface {
	// ScanRange visits committed entries in (tenant, kind, ns, dir) whose
	// Name satisfies lower <= Name < upper (or lower < Name < upper when
	// lowerExclusive is true). When keysOnly is true, val is nil and the
	// engine avoids reading value blobs. When wantValue is non-nil (and
	// keysOnly is false), the engine calls wantValue(name, meta) before
	// reading the value blob when supported (e.g. Pebble scan); returning
	// false skips the value read and passes val=nil to fn.
	ScanRange(
		dirKey kvstore.Key,
		lower, upper string,
		lowerExclusive, keysOnly, reverse bool,
		wantValue func(name string, meta kvstore.Meta) bool,
		fn func(name string, meta kvstore.Meta, val []byte) bool,
	) error
	Close() error
}

// RangeSnapshotter is an optional Engine capability that captures an immutable
// point-in-time snapshot of committed directory entries so Table.Range can
// snapshot the engine under the stripe lock alongside the overlay and scan
// off-lock.
type RangeSnapshotter interface {
	NewRangeSnapshot() (RangeSnapshot, error)
}

// ValueGetterWithMaxBytes is an optional Engine capability that checks
// Meta.ValueLen from the metadata record before loading the value record in
// the same snapshot. When maxValBytes >= 0 and Meta.ValueLen > uint32(maxValBytes),
// it returns (meta, Pinned{}, true, ErrTooLarge) without reading the value blob.
type ValueGetterWithMaxBytes interface {
	GetWithMaxBytes(k kvstore.Key, maxValBytes int) (kvstore.Meta, Pinned, bool, error)
}

// Pinned lets Pebble return a value directly from its iterator without a
// copy.  Bytes is read-only and is valid until Release.  call Release when
// finished so the iterator and the files it references can be released.
type Pinned struct {
	Bytes  []byte
	closer io.Closer
}

// NewPinned returns a Pinned that closes c on Release.  c can be nil.
func NewPinned(b []byte, c io.Closer) Pinned {
	return Pinned{
		Bytes:  b,
		closer: c,
	}
}

// Release ends the use of Bytes.
func (p Pinned) Release() {
	if p.closer != nil {
		_ = p.closer.Close()
	}
}
