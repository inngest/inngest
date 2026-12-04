package kvstore

import (
	"encoding/binary"
	"errors"
)

// ErrBadPayload means a WAL payload is not a valid sequence of mutations.
var ErrBadPayload = errors.New("statestore/kvstore: malformed mutation payload")

const (
	// metaWireLen is the byte length of version, expiresAtMS, count, bytes
	// and lastSeq in a payload.
	metaWireLen = 8 + 8 + 4 + 8 + 8

	// maxMutationHead is the most bytes one mutation has before its value.
	maxMutationHead = 1 + 1 + 32 + 1 + MaxPartLen + 1 + MaxPartLen + metaWireLen + 4
)

// AppendMutation appends the payload form of m to dst and returns the
// longer slice.  it does not allocate when dst has room.  the value length
// in the payload is len(m.Value).  an OpSetMeta payload has no value length,
// so m.Meta.ValueLen does not reach a replica.
func AppendMutation(dst []byte, m Mutation) []byte {
	dst = appendMutationHead(dst, m.Op, &m.Key, &m.Meta, len(m.Value))
	if m.Op == OpPut {
		dst = append(dst, m.Value...)
	}
	return dst
}

// appendMutationHead appends every byte of a mutation that comes before the
// value.  for an OpPut the caller must append exactly valueLen bytes next.
func appendMutationHead(dst []byte, op Op, k *Key, meta *Meta, valueLen int) []byte {
	dst = append(dst, byte(op), byte(k.Kind))
	dst = append(dst, k.Tenant[:]...)
	nsLen := min(k.NSLen, MaxPartLen)
	dst = append(dst, nsLen)
	dst = append(dst, k.NS[:nsLen]...)
	nameLen := min(k.NameLen, MaxPartLen)
	dst = append(dst, nameLen)
	dst = append(dst, k.Name[:nameLen]...)
	if op == OpDelete {
		return dst
	}
	dst = binary.LittleEndian.AppendUint64(dst, meta.Version)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(meta.ExpiresAtMS))
	dst = binary.LittleEndian.AppendUint32(dst, meta.Count)
	dst = binary.LittleEndian.AppendUint64(dst, meta.Bytes)
	dst = binary.LittleEndian.AppendUint64(dst, meta.LastSeq)
	if op == OpPut {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(valueLen))
	}
	return dst
}

// DecodeMutations appends the mutations of one payload to dst.  the Value
// of each mutation is a slice of payload and is not copied, so it is valid
// only while payload is.  a payload that is empty, cut short, or has a field
// that no Table writes returns ErrBadPayload and dst with its first length.
func DecodeMutations(dst []Mutation, payload []byte) ([]Mutation, error) {
	start := len(dst)
	if len(payload) == 0 {
		return dst, ErrBadPayload
	}
	for len(payload) > 0 {
		dst = append(dst, Mutation{})
		n, ok := decodeMutation(&dst[len(dst)-1], payload)
		if !ok {
			clear(dst[start:])
			return dst[:start], ErrBadPayload
		}
		payload = payload[n:]
	}
	return dst, nil
}

// decodeMutation reads one mutation from the front of p into m.  it returns
// the number of bytes it read.
func decodeMutation(m *Mutation, p []byte) (int, bool) {
	if len(p) < 2+32+1 {
		return 0, false
	}
	m.Op = Op(p[0])
	if m.Op != OpPut && m.Op != OpDelete && m.Op != OpSetMeta {
		return 0, false
	}
	m.Key.Kind = Kind(p[1])
	if m.Key.Kind != KindValue && m.Key.Kind != KindList {
		return 0, false
	}
	copy(m.Key.Tenant[:], p[2:34])
	off := 34

	n, ok := decodePart(&m.Key.NS, p[off:])
	if !ok {
		return 0, false
	}
	m.Key.NSLen = uint8(n)
	off += 1 + n

	n, ok = decodePart(&m.Key.Name, p[off:])
	if !ok {
		return 0, false
	}
	m.Key.NameLen = uint8(n)
	off += 1 + n

	if m.Op == OpDelete {
		return off, true
	}
	if len(p)-off < metaWireLen {
		return 0, false
	}
	m.Meta.Version = binary.LittleEndian.Uint64(p[off:])
	m.Meta.ExpiresAtMS = int64(binary.LittleEndian.Uint64(p[off+8:]))
	m.Meta.Count = binary.LittleEndian.Uint32(p[off+16:])
	m.Meta.Bytes = binary.LittleEndian.Uint64(p[off+20:])
	m.Meta.LastSeq = binary.LittleEndian.Uint64(p[off+28:])
	off += metaWireLen
	if m.Op == OpSetMeta {
		return off, true
	}

	if len(p)-off < 4 {
		return 0, false
	}
	valueLen := binary.LittleEndian.Uint32(p[off:])
	off += 4
	if valueLen > MaxValueBytes || uint64(len(p)-off) < uint64(valueLen) {
		return 0, false
	}
	end := off + int(valueLen)
	m.Meta.ValueLen = valueLen
	m.Value = p[off:end:end]
	return end, true
}

// decodePart reads a length byte and that many bytes of a key part from the
// front of p into dst.  it returns the length of the part.
func decodePart(dst *[MaxPartLen]byte, p []byte) (int, bool) {
	if len(p) < 1 {
		return 0, false
	}
	n := int(p[0])
	if len(p) < 1+n || !ValidPart(string(p[1:1+n])) {
		return 0, false
	}
	copy(dst[:], p[1:1+n])
	return n, true
}
