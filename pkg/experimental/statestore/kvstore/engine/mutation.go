package engine

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// Op is the kind of change one Mutation makes.
type Op uint8

const (
	// OpPut writes the meta record and the value record of a key.
	OpPut Op = 1
	// OpDelete removes the meta record and value record of a key.
	OpDelete Op = 2
	// OpSetMeta writes the meta record only.  Extend uses it for values, and
	// list operations use it for the list header meta record.
	OpSetMeta Op = 3
	// OpPutListItem writes one list item by arrival number and, when ItemIDLen
	// is non-zero, its ID-to-arrival index entry.
	OpPutListItem Op = 4
	// OpDeleteListItem removes one list item by arrival number and, when
	// ItemIDLen is non-zero, its ID-to-arrival index entry.
	OpDeleteListItem Op = 5
	// OpDeleteListItems removes every item and ID index entry of a list.
	OpDeleteListItems Op = 6
)

// Mutation is one resolved change to one key or list item.  the primary
// computes the result, and every replica and every Engine applies it without
// a read and without a clock.
//
// a WAL payload contains one or more mutations that apply together.  the
// layout of one mutation is little endian.
//
//	op          u8
//	kind        u8
//	tenant      32 bytes
//	nsLen       u8, then nsLen bytes
//	dirLen      u8, then dirLen bytes
//	nameLen     u8, then nameLen bytes
//	OpPut and OpSetMeta only
//	  version     u64
//	  expiresAtMS i64
//	  count       u32
//	  bytes       u64
//	  lastSeq     u64
//	  valueLen    u32
//	OpPut only
//	  value       valueLen bytes
//	OpPutListItem and OpDeleteListItem only (kind must be KindList)
//	  itemSeq     u64 (must be >= 1)
//	  idLen       u8, then idLen bytes (0 or valid part)
//	OpPutListItem only
//	  valueLen    u32
//	  value       valueLen bytes
//	OpDelete and OpDeleteListItems have no trailing fields.
type Mutation struct {
	Op  Op
	Key kvstore.Key
	// Meta is the meta record after the change.  OpPut and OpSetMeta use it.
	Meta kvstore.Meta
	// ItemSeq is the arrival number of a list item.  OpPutListItem and
	// OpDeleteListItem use it.
	ItemSeq uint64
	// ItemIDLen and ItemID store the item identifier for OpPutListItem and
	// OpDeleteListItem.  zero length means an item without an ID index entry.
	ItemIDLen uint8
	ItemID    [kvstore.MaxItemIDLen]byte
	// Value is the value record after the change.  OpPut and OpPutListItem
	// use it.
	Value []byte
}

// SetItemID sets ItemID and ItemIDLen from id.  the caller must ensure
// len(id) <= MaxItemIDLen.
func (m *Mutation) SetItemID(id string) {
	n := min(len(id), kvstore.MaxItemIDLen)
	m.ItemIDLen = uint8(n)
	copy(m.ItemID[:n], id)
}

// ItemIDBytes returns the active item ID bytes without allocating.
func (m *Mutation) ItemIDBytes() []byte {
	return m.ItemID[:m.ItemIDLen]
}
