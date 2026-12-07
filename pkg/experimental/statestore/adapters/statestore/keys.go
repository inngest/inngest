package statestore

import (
	"crypto/sha256"
	"encoding/binary"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	rootstatestore "github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/oklog/ulid/v2"
)

const (
	// Domain separation tags:
	// - Input domain bytes distinguish every key namespace before hashing.
	// - 2-bit output tags in digest[0] (bits 0..1) make explicit (SHA-256) and
	//   implicit (xxhash) key domains mathematically disjoint from each other
	//   and from storage-internal deleted-record markers (tag 0x02).
	auxDomainIdemExplicit  byte = 0x01
	auxDomainIdemImplicit  byte = 0x02
	auxDomainClaimExplicit byte = 0x03
	auxDomainClaimImplicit byte = 0x04

	auxDigestTagMask     byte = 0xFC
	auxDigestTagExplicit byte = 0x00
	auxDigestTagImplicit byte = 0x01

	// Stack buffer size for zero-allocation key digesting:
	// 1B domain + 16B accountID + up to 256B key string.
	auxDigestStackBufSize = 1 + 16 + 256
)

// digestExplicitKey computes a deterministic, collision-free 128-bit digest for
// an explicit key: SHA-256(domain || accountID[16] || keyBytes)[:16] with
// 2-bit domain tag 0x00 in digest[0].
// Zero heap allocations for keys up to 256 bytes.
func digestExplicitKey(domain byte, accountID uuid.UUID, key string) rootstatestore.Key128 {
	needed := 1 + 16 + len(key)
	var sum [32]byte
	if needed <= auxDigestStackBufSize {
		var buf [auxDigestStackBufSize]byte
		buf[0] = domain
		copy(buf[1:17], accountID[:])
		copy(buf[17:needed], key)
		sum = sha256.Sum256(buf[:needed])
	} else {
		buf := make([]byte, needed)
		buf[0] = domain
		copy(buf[1:17], accountID[:])
		copy(buf[17:], key)
		sum = sha256.Sum256(buf)
	}
	var out rootstatestore.Key128
	copy(out[:], sum[:16])
	out[0] = (out[0] & auxDigestTagMask) | auxDigestTagExplicit
	return out
}

// digestImplicitKey computes a deterministic, fast 128-bit digest for an
// empty-key run namespace using 2-pass xxhash.Sum64 over
// (domain || accountID[16] || fnID[16] || runID[16]) with 2-bit domain tag
// 0x01 in digest[0]. Always zero heap allocations.
func digestImplicitKey(domain byte, accountID uuid.UUID, fnID uuid.UUID, runID ulid.ULID) rootstatestore.Key128 {
	var buf [1 + 16 + 16 + 16]byte
	buf[0] = domain
	copy(buf[1:17], accountID[:])
	copy(buf[17:33], fnID[:])
	copy(buf[33:49], runID[:])
	h1 := xxhash.Sum64(buf[:])
	buf[0] = domain ^ 0x80
	h2 := xxhash.Sum64(buf[:])
	var out rootstatestore.Key128
	binary.LittleEndian.PutUint64(out[0:8], h1)
	binary.LittleEndian.PutUint64(out[8:16], h2)
	out[0] = (out[0] & auxDigestTagMask) | auxDigestTagImplicit
	return out
}

// ExplicitIdemKey derives the 128-bit local idempotency key for an explicit
// (accountID, key) pair.
func ExplicitIdemKey(accountID uuid.UUID, key string) rootstatestore.Key128 {
	return digestExplicitKey(auxDomainIdemExplicit, accountID, key)
}

// ImplicitIdemKey derives the 128-bit local idempotency key for a run with an
// empty Config.Idempotency string.
func ImplicitIdemKey(accountID, fnID uuid.UUID, runID ulid.ULID) rootstatestore.Key128 {
	return digestImplicitKey(auxDomainIdemImplicit, accountID, fnID, runID)
}

// ClaimKeyForMetadata derives the 128-bit lease key for a run's finalization
// claim, matching Redis Identifier.IdempotencyKey() scoping.
func ClaimKeyForMetadata(md statev2.Metadata) rootstatestore.Key128 {
	if md.Config.Idempotency != "" {
		return digestExplicitKey(auxDomainClaimExplicit, md.ID.Tenant.AccountID, md.Config.Idempotency)
	}
	return digestImplicitKey(auxDomainClaimImplicit, md.ID.Tenant.AccountID, md.ID.FunctionID, md.ID.RunID)
}

// RecordKeysForCreate constructs the local and optional global TTL keys for
// creating or migrating a run.
func RecordKeysForCreate(id statev2.ID, idemKey string) rootstatestore.RecordKeys {
	if idemKey != "" {
		return rootstatestore.RecordKeys{
			LocalKeys: []rootstatestore.Key128{ExplicitIdemKey(id.Tenant.AccountID, idemKey)},
			GlobalKey: &rootstatestore.GlobalKeyRef{
				Namespace: id.Tenant.AccountID.String(),
				Key:       idemKey,
			},
		}
	}
	return rootstatestore.RecordKeys{
		LocalKeys: []rootstatestore.Key128{ImplicitIdemKey(id.Tenant.AccountID, id.FunctionID, id.RunID)},
	}
}
