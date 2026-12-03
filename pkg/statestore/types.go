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

// SubRecordLimits bounds the count and aggregate payload size of sub-records
// attached to a single record. Zero or negative values mean no limit.
type SubRecordLimits struct {
	MaxCount    int
	MaxAggBytes int64
}
