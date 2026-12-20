package engine

import (
	"encoding/binary"
	"errors"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// bytesAsString returns a zero-allocation read-only string view of b for
// transient validation calls that never retain the string.
func bytesAsString(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// ErrBadPayload means a WAL payload is not a valid sequence of mutations.
var ErrBadPayload = errors.New("statestore/kvstore: malformed mutation payload")

const (
	// metaWireLen is the byte length of version, expiresAtMS, count, bytes,
	// lastSeq and valueLen in a payload.
	metaWireLen = 8 + 8 + 4 + 8 + 8 + 4

	// maxSmallMutationHead is the most bytes an OpDelete, OpDeleteListItems, or
	// OpSetMeta mutation encodes (used for rec.head inline storage without
	// allocating an overlay buffer).
	maxSmallMutationHead = 1 + 1 + 32 + 1 + kvstore.MaxNamespaceLen + 1 + kvstore.MaxDirectoryLen + 1 + kvstore.MaxNameLen + metaWireLen

	// maxMutationHead is the most bytes one mutation has before its value.
	// OpPutListItem has the largest header: op(1) + kind(1) + tenant(32) +
	// nsLen(1) + ns(32) + dirLen(1) + dir(64) + nameLen(1) + name(128) +
	// itemSeq(8) + idLen(1) + id(32) + valueLen(4) = 306 bytes.
	maxMutationHead = 1 + 1 + 32 + 1 + kvstore.MaxNamespaceLen + 1 + kvstore.MaxDirectoryLen + 1 + kvstore.MaxNameLen + 8 + 1 + kvstore.MaxItemIDLen + 4
)

// AppendMutation appends the payload form of m to dst and returns the
// longer slice.  it does not allocate when dst has room.  for OpPut and
// OpPutListItem the value length in the payload is len(m.Value); for
// OpSetMeta it is m.Meta.ValueLen.
func AppendMutation(dst []byte, m Mutation) []byte {
	dst = appendMutationKeyHead(dst, m.Op, &m.Key)
	switch m.Op {
	case OpDelete, OpDeleteListItems:
		return dst
	case OpPut, OpSetMeta:
		dst = appendMetaWire(dst, &m.Meta, m.Op == OpPut, len(m.Value))
		if m.Op == OpPut {
			dst = append(dst, m.Value...)
		}
		return dst
	case OpPutListItem:
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemSeq)
		idLen := min(m.ItemIDLen, kvstore.MaxItemIDLen)
		dst = append(dst, idLen)
		dst = append(dst, m.ItemID[:idLen]...)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(m.Value)))
		return append(dst, m.Value...)
	case OpDeleteListItem:
		dst = binary.LittleEndian.AppendUint64(dst, m.ItemSeq)
		idLen := min(m.ItemIDLen, kvstore.MaxItemIDLen)
		dst = append(dst, idLen)
		return append(dst, m.ItemID[:idLen]...)
	default:
		return dst
	}
}

func appendMutationKeyHead(dst []byte, op Op, k *kvstore.Key) []byte {
	dst = append(dst, byte(op), byte(k.Kind))
	dst = append(dst, k.Tenant[:]...)
	nsLen := min(k.NSLen, kvstore.MaxNamespaceLen)
	dst = append(dst, nsLen)
	dst = append(dst, k.NS[:nsLen]...)
	dirLen := min(k.DirLen, kvstore.MaxDirectoryLen)
	dst = append(dst, dirLen)
	dst = append(dst, k.Dir[:dirLen]...)
	nameLen := min(k.NameLen, kvstore.MaxNameLen)
	dst = append(dst, nameLen)
	dst = append(dst, k.Name[:nameLen]...)
	return dst
}

func appendMetaWire(dst []byte, meta *kvstore.Meta, isPut bool, valueLen int) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, meta.Version)
	dst = binary.LittleEndian.AppendUint64(dst, uint64(meta.ExpiresAtMS))
	dst = binary.LittleEndian.AppendUint32(dst, meta.Count)
	dst = binary.LittleEndian.AppendUint64(dst, meta.Bytes)
	dst = binary.LittleEndian.AppendUint64(dst, meta.LastSeq)
	if isPut {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(valueLen))
	} else {
		dst = binary.LittleEndian.AppendUint32(dst, meta.ValueLen)
	}
	return dst
}

// appendMutationHead appends every byte of an OpPut, OpDelete or OpSetMeta
// mutation that comes before the value.  for an OpPut the caller must append
// exactly valueLen bytes next.
func appendMutationHead(dst []byte, op Op, k *kvstore.Key, meta *kvstore.Meta, valueLen int) []byte {
	dst = appendMutationKeyHead(dst, op, k)
	if op == OpDelete || op == OpDeleteListItems {
		return dst
	}
	return appendMetaWire(dst, meta, op == OpPut, valueLen)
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
	switch m.Op {
	case OpPut, OpDelete, OpSetMeta, OpPutListItem, OpDeleteListItem, OpDeleteListItems:
	default:
		return 0, false
	}
	m.Key.Kind = kvstore.Kind(p[1])
	if m.Key.Kind != kvstore.KindValue && m.Key.Kind != kvstore.KindList {
		return 0, false
	}
	if (m.Op == OpPutListItem || m.Op == OpDeleteListItem || m.Op == OpDeleteListItems) && m.Key.Kind != kvstore.KindList {
		return 0, false
	}
	copy(m.Key.Tenant[:], p[2:34])
	off := 34

	n, ok := decodePart(m.Key.NS[:], p[off:], kvstore.ValidPart)
	if !ok {
		return 0, false
	}
	m.Key.NSLen = uint8(n)
	off += 1 + n

	n, ok = decodeOptionalDir(m.Key.Dir[:], p[off:])
	if !ok {
		return 0, false
	}
	m.Key.DirLen = uint8(n)
	off += 1 + n

	n, ok = decodePart(m.Key.Name[:], p[off:], kvstore.ValidName)
	if !ok {
		return 0, false
	}
	m.Key.NameLen = uint8(n)
	off += 1 + n

	switch m.Op {
	case OpDelete, OpDeleteListItems:
		return off, true
	case OpPut, OpSetMeta:
		if len(p)-off < metaWireLen {
			return 0, false
		}
		m.Meta.Version = binary.LittleEndian.Uint64(p[off:])
		m.Meta.ExpiresAtMS = int64(binary.LittleEndian.Uint64(p[off+8:]))
		m.Meta.Count = binary.LittleEndian.Uint32(p[off+16:])
		m.Meta.Bytes = binary.LittleEndian.Uint64(p[off+20:])
		m.Meta.LastSeq = binary.LittleEndian.Uint64(p[off+28:])
		valueLen := binary.LittleEndian.Uint32(p[off+36:])
		off += metaWireLen
		if valueLen > kvstore.MaxValueBytes {
			return 0, false
		}
		m.Meta.ValueLen = valueLen
		if m.Op == OpSetMeta {
			return off, true
		}
		if uint64(len(p)-off) < uint64(valueLen) {
			return 0, false
		}
		end := off + int(valueLen)
		m.Value = p[off:end:end]
		return end, true
	case OpPutListItem, OpDeleteListItem:
		if len(p)-off < 8+1 {
			return 0, false
		}
		m.ItemSeq = binary.LittleEndian.Uint64(p[off:])
		if m.ItemSeq == 0 {
			return 0, false
		}
		off += 8
		idLen, ok := decodeOptionalPart(m.ItemID[:], p[off:])
		if !ok {
			return 0, false
		}
		m.ItemIDLen = uint8(idLen)
		off += 1 + idLen
		if m.Op == OpDeleteListItem {
			return off, true
		}
		if len(p)-off < 4 {
			return 0, false
		}
		valueLen := binary.LittleEndian.Uint32(p[off:])
		off += 4
		if valueLen > kvstore.MaxValueBytes || uint64(len(p)-off) < uint64(valueLen) {
			return 0, false
		}
		end := off + int(valueLen)
		m.Value = p[off:end:end]
		return end, true
	default:
		return 0, false
	}
}

// decodePart reads a length byte and that many bytes of a key part from the
// front of p into dst.  it returns the length of the part.
func decodePart(dst []byte, p []byte, valid func(string) bool) (int, bool) {
	if len(p) < 1 {
		return 0, false
	}
	n := int(p[0])
	if n > len(dst) || len(p) < 1+n || !valid(bytesAsString(p[1:1+n])) {
		return 0, false
	}
	copy(dst, p[1:1+n])
	return n, true
}

// decodeOptionalDir reads a length byte (0 or a valid directory) into dst.
func decodeOptionalDir(dst []byte, p []byte) (int, bool) {
	if len(p) < 1 {
		return 0, false
	}
	n := int(p[0])
	if n == 0 {
		return 0, true
	}
	if n > len(dst) || len(p) < 1+n || !kvstore.ValidDir(bytesAsString(p[1:1+n])) {
		return 0, false
	}
	copy(dst, p[1:1+n])
	return n, true
}

// decodeOptionalPart reads a length byte (0 or a valid part) into dst.
func decodeOptionalPart(dst []byte, p []byte) (int, bool) {
	if len(p) < 1 {
		return 0, false
	}
	n := int(p[0])
	if n == 0 {
		return 0, true
	}
	if n > len(dst) || len(p) < 1+n || !kvstore.ValidPart(bytesAsString(p[1:1+n])) {
		return 0, false
	}
	copy(dst, p[1:1+n])
	return n, true
}
