package idem

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/oklog/ulid/v2"
)

// Logical key prefix table inside pebblepool nsData (byte [0]):
//
//	0x00..0x0F  KV store
//	0x40..0x41  Idempotency store (this package):
//
//	  0x40 | [acctLen:2B BE][acct][key]
//	      -> encoded Entry (42B fixed binary record)
//	  0x41 | [expiresAtMS:8B ordered BE] | [acctLen:2B BE][acct][key]
//	      -> empty value (expiry index sorted ascending by ExpiresAtMS)
//
//	0x50..0x55  Outbox (pkg/experimental/statestore/outbox)
const (
	prefixPrimary byte = 0x40
	prefixExpiry  byte = 0x41

	entryCodecVersion          uint8 = 1
	externalCreateCodecVersion uint8 = 1

	// Entry binary layout:
	// [version:1][status:1][runID:16][expiresAtMS:8 BE][origExpiresAtMS:8 BE][partitionSeq:8 BE]
	entryEncodedLen = 1 + 1 + 16 + 8 + 8 + 8

	// ExternalCreatePayload header layout:
	// [version:1][runID:16][acctLen:2 BE][keyLen:2 BE][payloadLen:4 BE]
	externalCreateHeaderLen = 1 + 16 + 2 + 2 + 4
)

func encodeOrderedInt64(v int64) uint64 {
	return uint64(v) ^ (1 << 63)
}

func decodeOrderedInt64(u uint64) int64 {
	return int64(u ^ (1 << 63))
}

// EncodePrimaryKey encodes 0x40 | [acctLen:2B BE][acct][key].
func EncodePrimaryKey(k Key) ([]byte, error) {
	if err := k.Validate(); err != nil {
		return nil, err
	}
	buf := make([]byte, 1+2+len(k.AccountID)+len(k.Key))
	buf[0] = prefixPrimary
	binary.BigEndian.PutUint16(buf[1:3], uint16(len(k.AccountID)))
	copy(buf[3:3+len(k.AccountID)], k.AccountID)
	copy(buf[3+len(k.AccountID):], k.Key)
	return buf, nil
}

// DecodePrimaryKey strictly decodes 0x40 | [acctLen:2B BE][acct][key].
func DecodePrimaryKey(raw []byte) (Key, error) {
	if len(raw) < 3 || raw[0] != prefixPrimary {
		return Key{}, fmt.Errorf("%w: invalid primary key (len=%d)", ErrCorruptRecord, len(raw))
	}
	acctLen := int(binary.BigEndian.Uint16(raw[1:3]))
	if 3+acctLen > len(raw) {
		return Key{}, fmt.Errorf("%w: primary key account length %d exceeds key length %d", ErrCorruptRecord, acctLen, len(raw))
	}
	k := Key{
		AccountID: string(raw[3 : 3+acctLen]),
		Key:       string(raw[3+acctLen:]),
	}
	if err := k.Validate(); err != nil {
		return Key{}, fmt.Errorf("%w: %v", ErrCorruptRecord, err)
	}
	return k, nil
}

// EncodeExpiryKey encodes 0x41 | [expiresAtMS:8B ordered BE] | [acctLen:2B BE][acct][key].
// Signed int64 timestamps are mapped via v ^ (1<<63) so negative, zero, and
// positive timestamps sort in strict ascending order.
func EncodeExpiryKey(expiresAtMS int64, k Key) ([]byte, error) {
	if err := k.Validate(); err != nil {
		return nil, err
	}
	buf := make([]byte, 1+8+2+len(k.AccountID)+len(k.Key))
	buf[0] = prefixExpiry
	binary.BigEndian.PutUint64(buf[1:9], encodeOrderedInt64(expiresAtMS))
	binary.BigEndian.PutUint16(buf[9:11], uint16(len(k.AccountID)))
	copy(buf[11:11+len(k.AccountID)], k.AccountID)
	copy(buf[11+len(k.AccountID):], k.Key)
	return buf, nil
}

// DecodeExpiryKey strictly decodes 0x41 | [expiresAtMS:8B ordered BE] | [acctLen:2B BE][acct][key].
func DecodeExpiryKey(raw []byte) (int64, Key, error) {
	if len(raw) < 11 || raw[0] != prefixExpiry {
		return 0, Key{}, fmt.Errorf("%w: invalid expiry index key (len=%d)", ErrCorruptRecord, len(raw))
	}
	expMS := decodeOrderedInt64(binary.BigEndian.Uint64(raw[1:9]))
	acctLen := int(binary.BigEndian.Uint16(raw[9:11]))
	if 11+acctLen > len(raw) {
		return 0, Key{}, fmt.Errorf("%w: expiry key account length %d exceeds key length %d", ErrCorruptRecord, acctLen, len(raw))
	}
	k := Key{
		AccountID: string(raw[11 : 11+acctLen]),
		Key:       string(raw[11+acctLen:]),
	}
	if err := k.Validate(); err != nil {
		return 0, Key{}, fmt.Errorf("%w: %v", ErrCorruptRecord, err)
	}
	return expMS, k, nil
}

// EncodeExpiryUpperBound returns the exclusive upper bound key covering all
// 0x41 expiry index entries with ExpiresAtMS <= cutoffMS (i.e. [0x41, end)).
func EncodeExpiryUpperBound(cutoffMS int64) []byte {
	if cutoffMS == math.MaxInt64 {
		return []byte{prefixExpiry + 1}
	}
	var out [1 + 8]byte
	out[0] = prefixExpiry
	binary.BigEndian.PutUint64(out[1:9], encodeOrderedInt64(cutoffMS+1))
	return out[:]
}

// EncodeEntry validates and serializes e into a fixed-length versioned binary record.
func EncodeEntry(e Entry) ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	buf := make([]byte, entryEncodedLen)
	buf[0] = entryCodecVersion
	buf[1] = byte(e.Status)
	copy(buf[2:18], e.RunID[:])
	binary.BigEndian.PutUint64(buf[18:26], uint64(e.ExpiresAtMS))
	binary.BigEndian.PutUint64(buf[26:34], uint64(e.OrigExpiresAtMS))
	binary.BigEndian.PutUint64(buf[34:42], uint64(e.PartitionSeq))
	return buf, nil
}

// DecodeEntry strictly decodes a fixed-length binary Entry record, rejecting
// truncated, trailing, unknown-version, or invariant-violating payloads.
func DecodeEntry(raw []byte) (Entry, error) {
	if len(raw) != entryEncodedLen {
		return Entry{}, fmt.Errorf("%w: entry length mismatch (got %d, want %d)", ErrCorruptRecord, len(raw), entryEncodedLen)
	}
	if raw[0] != entryCodecVersion {
		return Entry{}, fmt.Errorf("%w: unsupported entry version %d", ErrCorruptRecord, raw[0])
	}
	var e Entry
	e.Status = ClaimStatus(raw[1])
	copy(e.RunID[:], raw[2:18])
	e.ExpiresAtMS = int64(binary.BigEndian.Uint64(raw[18:26]))
	e.OrigExpiresAtMS = int64(binary.BigEndian.Uint64(raw[26:34]))
	e.PartitionSeq = partition.PartitionSeq(binary.BigEndian.Uint64(raw[34:42]))
	if err := e.Validate(); err != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrCorruptRecord, err)
	}
	return e, nil
}

// EncodeExternalCreatePayload validates and serializes p into a strict versioned
// binary payload for outbox.OpKindCreateRun intents.
func EncodeExternalCreatePayload(p ExternalCreatePayload) ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	acctLen := len(p.AccountID)
	keyLen := len(p.IdemKey)
	payloadLen := len(p.RunPayload)
	buf := make([]byte, externalCreateHeaderLen+acctLen+keyLen+payloadLen)
	buf[0] = externalCreateCodecVersion
	copy(buf[1:17], p.RunID[:])
	binary.BigEndian.PutUint16(buf[17:19], uint16(acctLen))
	binary.BigEndian.PutUint16(buf[19:21], uint16(keyLen))
	binary.BigEndian.PutUint32(buf[21:25], uint32(payloadLen))
	off := externalCreateHeaderLen
	copy(buf[off:off+acctLen], p.AccountID)
	off += acctLen
	copy(buf[off:off+keyLen], p.IdemKey)
	off += keyLen
	copy(buf[off:], p.RunPayload)
	return buf, nil
}

// DecodeExternalCreatePayload strictly decodes an ExternalCreatePayload binary
// record. Returned RunPayload is an owned copy independent of raw (nil if empty).
func DecodeExternalCreatePayload(raw []byte) (ExternalCreatePayload, error) {
	if len(raw) < externalCreateHeaderLen {
		return ExternalCreatePayload{}, fmt.Errorf("%w: external create payload too short (%d < %d)", ErrCorruptRecord, len(raw), externalCreateHeaderLen)
	}
	if raw[0] != externalCreateCodecVersion {
		return ExternalCreatePayload{}, fmt.Errorf("%w: unsupported external create payload version %d", ErrCorruptRecord, raw[0])
	}
	var runID ulid.ULID
	copy(runID[:], raw[1:17])
	acctLen := uint64(binary.BigEndian.Uint16(raw[17:19]))
	keyLen := uint64(binary.BigEndian.Uint16(raw[19:21]))
	payloadLen := uint64(binary.BigEndian.Uint32(raw[21:25]))

	expectedLen := uint64(externalCreateHeaderLen) + acctLen + keyLen + payloadLen
	if uint64(len(raw)) != expectedLen {
		return ExternalCreatePayload{}, fmt.Errorf("%w: external create payload length mismatch (got %d, want %d)", ErrCorruptRecord, len(raw), expectedLen)
	}

	off := externalCreateHeaderLen
	acct := string(raw[off : off+int(acctLen)])
	off += int(acctLen)
	idemKey := string(raw[off : off+int(keyLen)])
	off += int(keyLen)

	var runPayload []byte
	if payloadLen > 0 {
		runPayload = make([]byte, payloadLen)
		copy(runPayload, raw[off:])
	}

	p := ExternalCreatePayload{
		RunID:      runID,
		AccountID:  acct,
		IdemKey:    idemKey,
		RunPayload: runPayload,
	}
	if err := p.Validate(); err != nil {
		return ExternalCreatePayload{}, fmt.Errorf("%w: %v", ErrCorruptRecord, err)
	}
	return p, nil
}
