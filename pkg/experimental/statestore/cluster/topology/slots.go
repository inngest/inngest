package topology

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"slices"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/oklog/ulid/v2"
)

// SlotCount is the number of hash slots in a SlotTable.  a route key always
// has the same slot, so a change of this value moves every key.
const SlotCount = 4096

// maxULIDTime is the maximum 48-bit millisecond timestamp representable in a ULID.
const maxULIDTime uint64 = (1 << 48) - 1

// Compile-time checks that cluster.SlotCount, kvstore.SlotCount, and the 12-bit
// slot width (4096) assumed by RunSlot / NewColocatedRunID stay equal.
const (
	_ = uint(SlotCount - kvstore.SlotCount)
	_ = uint(kvstore.SlotCount - SlotCount)
	_ = uint(SlotCount - 4096)
	_ = uint(4096 - SlotCount)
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

// runSlotMask computes the 12-bit cluster-salted mask from salt and the upper
// 116 bits of runID: salt_le8 || runID[0:14] || (runID[14] & 0xF0).
//
// Because the mask depends only on the upper 116 bits, NewColocatedRunID can
// steer RunSlot(id, salt) to any target slot by overwriting only the lowest 12
// bits without altering the 48-bit timestamp or the upper 68 bits of entropy.
func runSlotMask(runID ulid.ULID, salt uint64) uint16 {
	var buf [23]byte
	binary.LittleEndian.PutUint64(buf[0:8], salt)
	copy(buf[8:22], runID[0:14])
	buf[22] = runID[14] & 0xF0
	return uint16(xxhash.Sum64(buf[:]) & (SlotCount - 1))
}

// RunSlot returns the cluster-salted routing slot in [0, SlotCount) for runID.
//
// It preserves runID[0:6] (48-bit millisecond timestamp) and the high 68 bits of
// entropy (runID[6:14] plus the high 4 bits of runID[14]), deriving the 12-bit
// slot by XORing the lowest 12 bits of runID with runSlotMask(runID, salt).
// Generated RunIDs created via NewColocatedRunID land on the exact target
// idemSlot, while external or monotonic ULIDs distribute uniformly across all
// 4096 slots and cannot be aimed at a hot slot without knowing salt.
func RunSlot(runID ulid.ULID, salt uint64) uint16 {
	low12 := uint16(runID[14]&0x0F)<<8 | uint16(runID[15])
	mask12 := runSlotMask(runID, salt)
	return (low12 ^ mask12) & (SlotCount - 1)
}

func readEntropy10(rng io.Reader) ([10]byte, error) {
	if rng == nil || rng == rand.Reader {
		var ent [10]byte
		if _, err := rand.Read(ent[:]); err != nil {
			return [10]byte{}, err
		}
		return ent, nil
	}
	if r, ok := rng.(*randv2.ChaCha8); ok && r != nil {
		var ent [10]byte
		_, _ = r.Read(ent[:])
		return ent, nil
	}
	var ent [10]byte
	if _, err := io.ReadFull(rng, ent[:]); err != nil {
		return [10]byte{}, err
	}
	return ent, nil
}

// NewColocatedRunID constructs a ULID with timestamp nowMS whose RunSlot under
// salt equals idemSlot. It reads 80 bits of entropy from rng (defaulting to
// crypto/rand when rng is nil), preserves the 48-bit big-endian timestamp in
// id[0:6] and the high 68 bits of entropy, and overwrites only the lowest 12
// bits with idemSlot ^ runSlotMask(id, salt).
func NewColocatedRunID(nowMS uint64, idemSlot uint16, salt uint64, rng io.Reader) (ulid.ULID, error) {
	if idemSlot >= SlotCount {
		return ulid.ULID{}, fmt.Errorf("%w: idemSlot %d out of range [0, %d)", statestore.ErrInvalidArg, idemSlot, SlotCount)
	}
	if nowMS > maxULIDTime {
		return ulid.ULID{}, fmt.Errorf("%w: nowMS %d exceeds max ULID timestamp %d", statestore.ErrInvalidArg, nowMS, maxULIDTime)
	}

	ent, err := readEntropy10(rng)
	if err != nil {
		return ulid.ULID{}, fmt.Errorf("cluster: read run ID entropy: %w", err)
	}

	var id ulid.ULID
	// 48-bit big-endian millisecond timestamp matching ulid.ULID.SetTime.
	id[0] = byte(nowMS >> 40)
	id[1] = byte(nowMS >> 32)
	id[2] = byte(nowMS >> 24)
	id[3] = byte(nowMS >> 16)
	id[4] = byte(nowMS >> 8)
	id[5] = byte(nowMS)
	copy(id[6:16], ent[:])

	mask12 := runSlotMask(id, salt)
	steered := (idemSlot ^ mask12) & (SlotCount - 1)
	id[14] = (id[14] & 0xF0) | byte(steered>>8)
	id[15] = byte(steered)
	return id, nil
}

// NewRunSlotSalt generates a non-zero random 64-bit cluster salt for
// Table.RunSlotSalt. When rng is nil, crypto/rand is used.
func NewRunSlotSalt(rng io.Reader) (uint64, error) {
	const maxAttempts = 16
	for range maxAttempts {
		var buf [8]byte
		var err error
		if rng == nil || rng == rand.Reader {
			_, err = rand.Read(buf[:])
		} else {
			_, err = io.ReadFull(rng, buf[:])
		}
		if err != nil {
			return 0, fmt.Errorf("cluster: generate run slot salt: %w", err)
		}
		if v := binary.LittleEndian.Uint64(buf[:]); v != 0 {
			return v, nil
		}
	}
	return 0, fmt.Errorf("%w: run slot salt entropy source returned zero repeatedly", statestore.ErrInvalidArg)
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

// MapSlots returns a new SlotTable whose entries are fn(id) for each slot in s.
// An empty SlotTable returns the zero value.
func (s SlotTable) MapSlots(fn func(uint32) uint32) SlotTable {
	if len(s.shards) == 0 {
		return SlotTable{}
	}
	out := make([]uint32, len(s.shards))
	for slot, id := range s.shards {
		out[slot] = fn(id)
	}
	return SlotTable{shards: out}
}

// SetSlotsMatching sets s.shards[slot] = newValue for every slot where
// match.shards[slot] == target.
func (s *SlotTable) SetSlotsMatching(match SlotTable, target, newValue uint32) {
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
