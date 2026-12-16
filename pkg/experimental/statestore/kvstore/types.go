package kvstore

import (
	"errors"
	"math"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storeerr"
)

const (
	// MaxNamespaceLen is the most bytes a namespace can have.
	MaxNamespaceLen = 32

	// MaxDirectoryLen is the most bytes a key directory can have.
	MaxDirectoryLen = 64

	// MaxNameLen is the most bytes a key name can have.
	MaxNameLen = 128

	// MaxItemIDLen is the most bytes a list item id can have.
	MaxItemIDLen = 32

	// MaxPartLen is the most bytes a namespace or list item id can have.
	MaxPartLen = MaxNamespaceLen

	// MaxValueBytes is the most bytes one value or one list item value can
	// have.  the store rejects a larger write with ErrTooLarge whatever limits
	// the caller passes.  it must stay under the 40 MiB bulk frame of the
	// cluster transport.
	MaxValueBytes = 8 << 20

	// MaxRemoveIDs is the maximum number of item IDs accepted in a single
	// RemoveReq.
	MaxRemoveIDs = 4096

	// DefaultRangeLimit is the default maximum number of entries returned by a
	// directory range scan when RangeReq.Limit is not set.
	DefaultRangeLimit = 100

	// MaxRangeLimit is the maximum number of entries returned by a single
	// directory range scan page.
	MaxRangeLimit = 1000

	// MaxRangeWireBytes is the maximum byte budget for a single directory range
	// scan response.
	MaxRangeWireBytes = 4 << 20

	// SlotCount is the number of routing slots.  it is a power of two.
	SlotCount = 4096

	// NoMaxSeq is the upper bound that includes every list item.
	NoMaxSeq uint64 = math.MaxUint64
)

var (
	// ErrNotFound means the key has no entry, or its entry is expired.
	ErrNotFound = storeerr.ErrNotFound
	// ErrInvalidArg means the request has a value outside the supported range.
	ErrInvalidArg = storeerr.ErrInvalidArg
	// ErrConflict means the expected version did not match.  nothing is
	// written.
	ErrConflict = errors.New("statestore/kvstore: version conflict")
	// ErrFull means a push would take the list past the caller's item or
	// byte limit.  nothing is written.
	ErrFull = errors.New("statestore/kvstore: list full")
	// ErrTooLarge means a value or list item value is larger than
	// MaxValueBytes.  nothing is written.
	ErrTooLarge = errors.New("statestore/kvstore: value too large")
	// ErrOverlayFull means the records that wait for the engine use the whole
	// byte budget.  nothing is written and the caller can try again.
	ErrOverlayFull = errors.New("statestore/kvstore: overlay full")
	// ErrInvalidKey means a namespace, directory, name, or item id is invalid:
	// namespace and item id must be 1..MaxNamespaceLen / MaxItemIDLen bytes of
	// letters, digits, '-' and '_'; directory (when non-empty) must be
	// 1..MaxDirectoryLen bytes and name must be 1..MaxNameLen bytes of letters,
	// digits, '-', '_' and ':'.
	ErrInvalidKey = errors.New("statestore/kvstore: invalid key")
)

// Kind separates values from lists.  the same tenant, namespace and name
// with two kinds are two different keys.
type Kind uint8

const (
	KindValue Kind = 1
	KindList  Kind = 2
)

// Key names one entry.  it is a fixed-size comparable value with no
// pointers, so it is a map key and stays on the stack.  build it with NewKey
// or NewDirKey.
type Key struct {
	Tenant  [32]byte
	Kind    Kind
	NSLen   uint8
	DirLen  uint8
	NameLen uint8
	NS      [MaxNamespaceLen]byte
	Dir     [MaxDirectoryLen]byte
	Name    [MaxNameLen]byte
}

// Meta is the small record of an entry.  Extend, a version check and Stat
// read and write it without the value.
type Meta struct {
	// Version is a non-zero version that never repeats for a key, even across
	// deletes and restarts.  a newly created key starts above every earlier
	// LSN of its shard (lastLSN + 1), and every later overwrite of a live key
	// raises it by one.  Extend does not change it.
	Version uint64
	// ExpiresAtMS is the unix time in milliseconds at which the entry reads
	// as missing.  zero means no expiry.  the primary sets it and followers
	// apply it as written.
	ExpiresAtMS int64
	// ValueLen is the byte length of the value record.
	ValueLen uint32

	// Count, Bytes and LastSeq describe a list and are zero for a value.
	// Count is the number of items, Bytes is the total length of the item
	// values, and LastSeq is the arrival number of the last item pushed.
	Count   uint32
	Bytes   uint64
	LastSeq uint64
}

// Entry is one value with its meta.
type Entry struct {
	Key   Key
	Meta  Meta
	Value []byte
}

// SetReq writes one value.
type SetReq struct {
	Key   Key
	Value []byte
	// Expected is the version the key must have.  zero means the key must
	// not exist.  nil means no check.
	Expected *uint64
	// TTL is how long the entry lives after the write when ExpiresAtMS is
	// zero.  zero means no expiry, and removes an expiry the entry had.
	TTL time.Duration
	// ExpiresAtMS is an absolute expiry in unix milliseconds.  when positive,
	// it is used directly instead of TTL.  zero falls back to TTL.  a
	// negative value is rejected with ErrInvalidArg.
	ExpiresAtMS int64
}

// DeleteReq removes one value.  without Expected or ExpectedExpiresAtMS, a
// missing key is not an error.
type DeleteReq struct {
	Key      Key
	Expected *uint64
	// ExpectedExpiresAtMS, when non-nil, requires the live entry's
	// Meta.ExpiresAtMS to equal *ExpectedExpiresAtMS (zero for a missing or
	// expired key, or a live key with no expiry).  a mismatch returns
	// ErrConflict without deleting.
	ExpectedExpiresAtMS *int64
}

// Item is one element of a list.
type Item struct {
	// ID names the item in its list.  it follows the rules of a key part.
	ID string
	// Seq is the arrival number of the item.  it is set by the store.
	Seq   uint64
	Value []byte
}

// PushReq adds one item to the end of a list.
type PushReq struct {
	Key  Key
	Item Item
	// Overwrite replaces the value of an item with the same ID and keeps its
	// position.  MaxItems is not checked for a replacement.
	Overwrite bool
	// MaxItems and MaxBytes are the caller's limits.  zero means no limit.
	// MaxBytes counts item values only.
	MaxItems int
	MaxBytes int64
	// TTL is set on the list when the push adds or replaces an item and
	// ExpiresAtMS is zero.  zero means no expiry, and removes an expiry the
	// list had.
	TTL time.Duration
	// ExpiresAtMS is an absolute expiry in unix milliseconds.  when positive,
	// it is used directly instead of TTL.  zero falls back to TTL.  a
	// negative value is rejected with ErrInvalidArg.
	ExpiresAtMS int64
}

// RemoveReq removes items by ID.  IDs that are not in the list are ignored.
type RemoveReq struct {
	Key Key
	IDs []string
	// TTL is set on the list when at least one item is removed and
	// ExpiresAtMS is zero.  zero means no expiry, and removes an expiry the
	// list had.
	TTL time.Duration
	// ExpiresAtMS is an absolute expiry in unix milliseconds.  when positive,
	// it is used directly instead of TTL.  zero falls back to TTL.  a
	// negative value is rejected with ErrInvalidArg.
	ExpiresAtMS int64
}

// ListStat describes a list without its items.  a missing list is the zero
// value.
type ListStat struct {
	Count       uint32
	Bytes       uint64
	LastSeq     uint64
	ExpiresAtMS int64
}

// RangeReq scans keys in a single non-empty directory in lexicographical
// Name order (ascending by default, or descending when Reverse is true).
type RangeReq struct {
	Tenant    [32]byte
	Kind      Kind
	Namespace string
	Directory string
	Prefix    string
	Start     string
	End       string
	After     string
	Limit     int
	MaxBytes  int
	KeysOnly  bool
	Reverse   bool
}

// RangeResp is one page of entries from a directory range scan.
type RangeResp struct {
	Entries    []Entry
	NextCursor string
	HasMore    bool
}
