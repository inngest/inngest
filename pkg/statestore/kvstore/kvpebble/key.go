package kvpebble

import (
	"encoding/binary"
	"errors"

	"github.com/inngest/inngest/pkg/statestore/kvstore"
)

// the physical key of a record is
//
//	slot       u16, big endian
//	kind       u8
//	tenant     32 bytes
//	namespace  1 to 32 bytes, then a zero byte
//	name       1 to 32 bytes, then a zero byte
//	suffix     u8, suffixMeta or suffixValue
//
// a namespace and a name never contain a zero byte, so no physical key is
// a prefix of another one.  the two records of one key are neighbors in key
// order, the meta record first.
const (
	suffixMeta  byte = 0
	suffixValue byte = 1

	keyHeaderLen = 2 + 1 + 32
	// maxKeyLen is the length of a physical key with a 32 byte namespace and
	// a 32 byte name.
	maxKeyLen = keyHeaderLen + kvstore.MaxPartLen + 1 + kvstore.MaxPartLen + 1 + 1
	// minKeyLen is the length of a physical key with a 1 byte namespace and
	// a 1 byte name.
	minKeyLen = keyHeaderLen + 1 + 1 + 1 + 1 + 1

	// metaLen is the length of an encoded kvstore.Meta.
	metaLen = 8 + 8 + 4 + 4 + 8 + 8

	// lsnLen is the length of the value of the marker record.
	lsnLen = 8
)

var (
	// markerKey is the key of the record that contains the applied LSN.  a
	// slot is at most 4095, so the first byte of a record of a key is at most
	// 0x0f and the marker sorts after every one of them.
	markerKey = []byte("\xffapplied-lsn")

	// keysEnd is the first physical key that is not a record of a key.
	// ScanMeta stops there, which keeps the marker out of the scan.
	keysEnd = []byte{kvstore.SlotCount >> 8}

	errBadKey  = errors.New("statestore/kvpebble: malformed physical key")
	errBadMeta = errors.New("statestore/kvpebble: malformed meta record")
	errBadLSN  = errors.New("statestore/kvpebble: malformed applied LSN record")
)

// encodeKey writes the physical key of k without its suffix byte to buf and
// returns the index of the suffix byte.  the caller sets buf[n] and uses
// buf[:n+1].
func encodeKey(buf *[maxKeyLen]byte, k kvstore.Key) int {
	binary.BigEndian.PutUint16(buf[0:2], k.Slot())
	buf[2] = byte(k.Kind)
	n := 3
	n += copy(buf[n:], k.Tenant[:])
	n += copy(buf[n:], k.NS[:k.NSLen])
	buf[n] = 0
	n++
	n += copy(buf[n:], k.Name[:k.NameLen])
	buf[n] = 0
	n++
	return n
}

// decodeKey reads a physical key and returns the Key and the suffix byte.
func decodeKey(p []byte) (kvstore.Key, byte, error) {
	var k kvstore.Key
	if len(p) < minKeyLen || len(p) > maxKeyLen {
		return k, 0, errBadKey
	}
	k.Kind = kvstore.Kind(p[2])
	copy(k.Tenant[:], p[3:keyHeaderLen])
	rest := p[keyHeaderLen : len(p)-1]

	ns := indexZero(rest)
	if ns < 1 || ns > kvstore.MaxPartLen {
		return k, 0, errBadKey
	}
	k.NSLen = uint8(ns)
	copy(k.NS[:], rest[:ns])
	rest = rest[ns+1:]

	name := indexZero(rest)
	if name < 1 || name > kvstore.MaxPartLen || name != len(rest)-1 {
		return k, 0, errBadKey
	}
	k.NameLen = uint8(name)
	copy(k.Name[:], rest[:name])

	suffix := p[len(p)-1]
	if suffix != suffixMeta && suffix != suffixValue {
		return k, 0, errBadKey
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

// encodeMeta writes m in a fixed little endian layout.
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
