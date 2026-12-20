package cluster

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// SlotCount is the number of hash slots in a SlotTable.  a route key always
// has the same slot, so a change of this value moves every key.
const SlotCount = 4096

// Compile-time check that cluster.SlotCount and kvstore.SlotCount stay equal.
const (
	_ = uint(SlotCount - kvstore.SlotCount)
	_ = uint(kvstore.SlotCount - SlotCount)
)

// SlotOf returns the slot of a route key.
func SlotOf(routeKey []byte) uint16 {
	return uint16(xxhash.Sum64(routeKey) & (SlotCount - 1))
}

// KVSlot returns the routing slot of k.  it hashes k's canonical route key
// through SlotOf with zero heap allocations and always equals k.Slot().
func KVSlot(k kvstore.Key) uint16 {
	var buf [kvstore.MaxRouteKeyLen]byte
	return SlotOf(k.AppendRouteKey(buf[:0]))
}

// QueueSlot returns the routing slot for a queue group scope (ScopePath.L4).
// It hashes the 16-byte group scope into [0, SlotCount) with zero heap
// allocations.
func QueueSlot(groupScope [16]byte) uint16 {
	return SlotOf(groupScope[:])
}

// IdemSlot returns the slot of an idempotency key.  the route key is
// accountID, one zero byte, then idemKey, and the result is equal to SlotOf
// on those bytes.
func IdemSlot(accountID, idemKey string) uint16 {
	var d xxhash.Digest
	// Reset sets the xxhash seeds.  without it, a route key of 32 bytes or
	// more gets a different slot from SlotOf.
	d.Reset()
	_, _ = d.WriteString(accountID)
	_, _ = d.WriteString("\x00")
	_, _ = d.WriteString(idemKey)
	return uint16(d.Sum64() & (SlotCount - 1))
}

// SlotTable maps each of the SlotCount slots to the shard that owns the keys
// of that slot.  the zero value has no slots and routes nothing.
type SlotTable struct {
	// shards is empty or has SlotCount entries.  the index is the slot.
	shards []uint32
}

// NewEvenSlotTable gives each shard in shardIDs one contiguous range of
// slots, in ascending shard ID order.  the range sizes differ by one slot at
// most, so more than SlotCount shards leaves some shards with no slot.  an
// empty shardIDs returns the zero value.
func NewEvenSlotTable(shardIDs []uint32) SlotTable {
	if len(shardIDs) == 0 {
		return SlotTable{}
	}
	ids := slices.Clone(shardIDs)
	slices.Sort(ids)
	shards := make([]uint32, SlotCount)
	for slot := range shards {
		shards[slot] = ids[slot*len(ids)/SlotCount]
	}
	return SlotTable{shards: shards}
}

// Route returns the shard ID that owns slot.
func (s SlotTable) Route(slot uint16) (uint32, bool) {
	if int(slot) >= len(s.shards) {
		return 0, false
	}
	return s.shards[slot], true
}

// IsZero reports whether s routes no slot.  a table field tagged omitzero
// leaves out such a slot table, and decode reads a missing field as empty.
func (s SlotTable) IsZero() bool {
	return len(s.shards) == 0
}

// Clone returns a copy that shares no memory with s.
func (s SlotTable) Clone() SlotTable {
	return SlotTable{shards: slices.Clone(s.shards)}
}

// mapSlots returns a new SlotTable whose entries are fn(id) for each slot in s.
// An empty SlotTable returns the zero value.
func (s SlotTable) mapSlots(fn func(uint32) uint32) SlotTable {
	if len(s.shards) == 0 {
		return SlotTable{}
	}
	out := make([]uint32, len(s.shards))
	for slot, id := range s.shards {
		out[slot] = fn(id)
	}
	return SlotTable{shards: out}
}

// setSlotsMatching sets s.shards[slot] = newValue for every slot where
// match.shards[slot] == target.
func (s *SlotTable) setSlotsMatching(match SlotTable, target, newValue uint32) {
	if len(s.shards) != SlotCount || len(match.shards) != SlotCount {
		return
	}
	for slot, id := range match.shards {
		if id == target {
			s.shards[slot] = newValue
		}
	}
}

// validate checks that s is empty when kindShards is empty, and that each
// slot points at a shard in kindShards when it is not.
func (s SlotTable) validate(kind ShardKind, kindShards map[uint32]bool) error {
	if len(kindShards) == 0 {
		if len(s.shards) != 0 {
			return fmt.Errorf("%s slot table has %d slots but there are no %s shards", kind, len(s.shards), kind)
		}
		return nil
	}
	if len(s.shards) != SlotCount {
		return fmt.Errorf("%s slot table has %d slots, expected %d", kind, len(s.shards), SlotCount)
	}
	for slot, id := range s.shards {
		if !kindShards[id] {
			return fmt.Errorf("%s slot %d points at shard %d, which is missing or of a different kind", kind, slot, id)
		}
	}
	return nil
}

// MarshalJSON encodes s as a list of [shard ID, slot count] pairs, one pair
// for each range of adjacent slots with the same shard.  a table from
// NewEvenSlotTable encodes as one pair for each shard.  the routing table
// that contains s must fit in one 256 KiB frame.
func (s SlotTable) MarshalJSON() ([]byte, error) {
	runs := make([][2]uint32, 0, 16)
	for _, id := range s.shards {
		if n := len(runs); n > 0 && runs[n-1][0] == id {
			runs[n-1][1]++
			continue
		}
		runs = append(runs, [2]uint32{id, 1})
	}
	return json.Marshal(runs)
}

// UnmarshalJSON decodes the pairs written by MarshalJSON.
func (s *SlotTable) UnmarshalJSON(b []byte) error {
	var runs [][2]uint32
	if err := json.Unmarshal(b, &runs); err != nil {
		return err
	}
	var total uint64
	for _, run := range runs {
		total += uint64(run[1])
		if total > SlotCount {
			return fmt.Errorf("slot table exceeds %d slots", SlotCount)
		}
	}
	if total != 0 && total != SlotCount {
		return fmt.Errorf("slot table has %d slots, expected 0 or %d", total, SlotCount)
	}
	var shards []uint32
	if total > 0 {
		shards = make([]uint32, 0, SlotCount)
		for _, run := range runs {
			for range run[1] {
				shards = append(shards, run[0])
			}
		}
	}
	s.shards = shards
	return nil
}
