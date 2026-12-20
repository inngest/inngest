package kvpool

import (
	"encoding/binary"
	"errors"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// Logical KV key layout (identical to kvpebble/key.go so kvengine.SweepStartCursor
// works directly as a logical ScanMeta cursor):
//
//	slot       u16, big endian
//	kind       u8
//	tenant     32 bytes
//	namespace  1 to 32 bytes, then a zero byte
//	directory  0 to 64 bytes, then a zero byte
//	name       1 to 128 bytes, then a zero byte
//
// followed by a suffix byte and optional record-family fields:
//
//	suffixMeta     (0) no trailing bytes -> encoded Meta (40 bytes LE)
//	suffixValue    (1) no trailing bytes -> value bytes (KindValue)
//	suffixListItem (2) big-endian u64 seq + itemID -> value bytes (KindList)
//	suffixListID   (3) [idLen:1B][id] -> big-endian u64 seq + u32 valLen (KindList)
//
// pebblepool automatically prepends the 17-byte physical partition prefix
// [0x03][partID:8B BE][incarnation:8B BE] on every write/read/iterator and
// strips it on LogicalKey().
const (
	suffixMeta     byte = 0
	suffixValue    byte = 1
	suffixListItem byte = 2
	suffixListID   byte = 3
	suffixListEnd  byte = 4

	keyHeaderLen = 2 + 1 + 32
	// maxDirPrefixLen is the length of a directory prefix with a 32-byte
	// namespace and a 64-byte directory.
	maxDirPrefixLen = keyHeaderLen + kvstore.MaxNamespaceLen + 1 + kvstore.MaxDirectoryLen + 1
	// maxKeyLen is the length of a meta or value logical key with a 32-byte
	// namespace, a 64-byte directory, and a 128-byte name.
	maxKeyLen = maxDirPrefixLen + kvstore.MaxNameLen + 1 + 1
	// minKeyLen is the length of a meta or value logical key with a 1-byte
	// namespace, an empty directory, and a 1-byte name.
	minKeyLen = keyHeaderLen + 1 + 1 + 1 + 1 + 1 + 1

	// seqLen is the length of an encoded big-endian uint64 arrival number.
	seqLen = 8

	// listIDValLen is the length of an encoded list ID index value (seq + valLen).
	listIDValLen = seqLen + 4

	// maxListItemKeyLen is the max length of a list item logical key.
	maxListItemKeyLen = maxKeyLen + seqLen + kvstore.MaxItemIDLen
	// maxPhysKeyLen is the largest logical key of any KV record family.
	maxPhysKeyLen = maxListItemKeyLen

	// metaLen is the length of an encoded kvstore.Meta (40 bytes LE).
	metaLen = 8 + 8 + 4 + 4 + 8 + 8
)

var (
	// keysEnd is the exclusive logical upper bound above all valid routing slots
	// (0..SlotCount-1). ScanMeta passes keysEnd as upperLogical.
	keysEnd = []byte{kvstore.SlotCount >> 8}

	errBadKey     = errors.New("statestore/kvpool: malformed physical key")
	errBadMeta    = errors.New("statestore/kvpool: malformed meta record")
	errBadListSeq = errors.New("statestore/kvpool: malformed list ID index record")
	errNoValue    = errors.New("statestore/kvpool: meta record without a value record")
)

func encodeDirPrefix(buf []byte, dirKey kvstore.Key) int {
	binary.BigEndian.PutUint16(buf[0:2], dirKey.Slot())
	buf[2] = byte(dirKey.Kind)
	n := 3
	n += copy(buf[n:], dirKey.Tenant[:])
	n += copy(buf[n:], dirKey.NS[:dirKey.NSLen])
	buf[n] = 0
	n++
	n += copy(buf[n:], dirKey.Dir[:dirKey.DirLen])
	buf[n] = 0
	n++
	return n
}

func encodeKeyPrefix(buf []byte, k kvstore.Key) int {
	n := encodeDirPrefix(buf, k)
	n += copy(buf[n:], k.Name[:k.NameLen])
	buf[n] = 0
	n++
	return n
}

func encodeListItemKey(buf *[maxPhysKeyLen]byte, k kvstore.Key, seq uint64, id []byte) []byte {
	n := encodeKeyPrefix(buf[:], k)
	buf[n] = suffixListItem
	binary.BigEndian.PutUint64(buf[n+1:n+1+seqLen], seq)
	m := copy(buf[n+1+seqLen:], id)
	return buf[:n+1+seqLen+m]
}

func encodeListIDKey(buf *[maxPhysKeyLen]byte, k kvstore.Key, id []byte) []byte {
	n := encodeKeyPrefix(buf[:], k)
	buf[n] = suffixListID
	buf[n+1] = uint8(len(id))
	m := copy(buf[n+2:], id)
	return buf[:n+2+m]
}

func encodeListIDKeyString(buf *[maxPhysKeyLen]byte, k kvstore.Key, id string) []byte {
	n := encodeKeyPrefix(buf[:], k)
	buf[n] = suffixListID
	buf[n+1] = uint8(len(id))
	m := copy(buf[n+2:], id)
	return buf[:n+2+m]
}

func encodeListItemsRange(startBuf, endBuf *[maxPhysKeyLen]byte, k kvstore.Key) (start, end []byte) {
	n := encodeKeyPrefix(startBuf[:], k)
	copy(endBuf[:n], startBuf[:n])
	startBuf[n] = suffixListItem
	endBuf[n] = suffixListEnd
	return startBuf[:n+1], endBuf[:n+1]
}

func encodeListIDValue(buf *[listIDValLen]byte, seq uint64, valLen uint32) {
	binary.BigEndian.PutUint64(buf[0:8], seq)
	binary.BigEndian.PutUint32(buf[8:12], valLen)
}

func decodeListIDValue(p []byte) (seq uint64, valLen uint32, err error) {
	if len(p) != listIDValLen {
		return 0, 0, errBadListSeq
	}
	return binary.BigEndian.Uint64(p[0:8]), binary.BigEndian.Uint32(p[8:12]), nil
}

// decodeKeyPrefix parses the shared prefix and suffix byte of any logical key.
func decodeKeyPrefix(p []byte) (k kvstore.Key, prefixLen int, suffix byte, err error) {
	if len(p) < minKeyLen {
		return k, 0, 0, errBadKey
	}
	k.Kind = kvstore.Kind(p[2])
	if k.Kind != kvstore.KindValue && k.Kind != kvstore.KindList {
		return k, 0, 0, errBadKey
	}
	copy(k.Tenant[:], p[3:keyHeaderLen])
	rest := p[keyHeaderLen:]

	ns := indexZero(rest)
	if ns < 1 || ns > kvstore.MaxNamespaceLen {
		return k, 0, 0, errBadKey
	}
	k.NSLen = uint8(ns)
	copy(k.NS[:], rest[:ns])
	rest = rest[ns+1:]

	dir := indexZero(rest)
	if dir < 0 || dir > kvstore.MaxDirectoryLen {
		return k, 0, 0, errBadKey
	}
	k.DirLen = uint8(dir)
	copy(k.Dir[:], rest[:dir])
	rest = rest[dir+1:]

	name := indexZero(rest)
	if name < 1 || name > kvstore.MaxNameLen {
		return k, 0, 0, errBadKey
	}
	k.NameLen = uint8(name)
	copy(k.Name[:], rest[:name])

	prefixLen = keyHeaderLen + ns + 1 + dir + 1 + name + 1
	if prefixLen >= len(p) {
		return k, 0, 0, errBadKey
	}
	return k, prefixLen, p[prefixLen], nil
}

// decodeKey reads a meta or value logical key and returns the Key and suffix.
func decodeKey(p []byte) (kvstore.Key, byte, error) {
	if len(p) < minKeyLen || len(p) > maxKeyLen {
		return kvstore.Key{}, 0, errBadKey
	}
	k, prefixLen, suffix, err := decodeKeyPrefix(p)
	if err != nil {
		return kvstore.Key{}, 0, err
	}
	if len(p) != prefixLen+1 || (suffix != suffixMeta && suffix != suffixValue) {
		return kvstore.Key{}, 0, errBadKey
	}
	return k, suffix, nil
}

func indexZero(p []byte) int {
	for i, c := range p {
		if c == 0 {
			return i
		}
	}
	return -1
}

// encodeMeta writes m in a fixed 40-byte little-endian layout.
//
//	version     u64
//	expiresAtMS i64
//	valueLen    u32
//	count       u32
//	bytes       u64
//	lastSeq     u64
func encodeMeta(buf *[metaLen]byte, m kvstore.Meta) {
	binary.LittleEndian.PutUint64(buf[0:8], m.Version)
	binary.LittleEndian.PutUint64(buf[8:16], uint64(m.ExpiresAtMS))
	binary.LittleEndian.PutUint32(buf[16:20], m.ValueLen)
	binary.LittleEndian.PutUint32(buf[20:24], m.Count)
	binary.LittleEndian.PutUint64(buf[24:32], m.Bytes)
	binary.LittleEndian.PutUint64(buf[32:40], m.LastSeq)
}

func decodeMeta(p []byte) (kvstore.Meta, error) {
	if len(p) != metaLen {
		return kvstore.Meta{}, errBadMeta
	}
	return kvstore.Meta{
		Version:     binary.LittleEndian.Uint64(p[0:8]),
		ExpiresAtMS: int64(binary.LittleEndian.Uint64(p[8:16])),
		ValueLen:    binary.LittleEndian.Uint32(p[16:20]),
		Count:       binary.LittleEndian.Uint32(p[20:24]),
		Bytes:       binary.LittleEndian.Uint64(p[24:32]),
		LastSeq:     binary.LittleEndian.Uint64(p[32:40]),
	}, nil
}
