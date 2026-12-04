package engine

import (
	"crypto/sha256"
	"encoding/binary"

	"github.com/cespare/xxhash/v2"
	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
)

const (
	auxDomainIdemExplicit  byte = 0x01
	auxDomainIdemImplicit  byte = 0x02
	auxDomainClaimExplicit byte = 0x03
	auxDomainClaimImplicit byte = 0x04

	auxDigestTagMask      byte = 0xFC
	testDigestTagExplicit byte = 0x00
	testDigestTagImplicit byte = 0x01
	testDigestStackBuf         = 1 + 16 + 256
)

func digestExplicitKey(domain byte, accountID uuid.UUID, key string) [16]byte {
	needed := 1 + 16 + len(key)
	var sum [32]byte
	if needed <= testDigestStackBuf {
		var buf [testDigestStackBuf]byte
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
	var out [16]byte
	copy(out[:], sum[:16])
	out[0] = (out[0] & auxDigestTagMask) | testDigestTagExplicit
	return out
}

func digestImplicitKey(domain byte, accountID, fnID uuid.UUID, runID ulid.ULID) [16]byte {
	var buf [1 + 16 + 16 + 16]byte
	buf[0] = domain
	copy(buf[1:17], accountID[:])
	copy(buf[17:33], fnID[:])
	copy(buf[33:49], runID[:])
	h1 := xxhash.Sum64(buf[:])
	buf[0] = domain ^ 0x80
	h2 := xxhash.Sum64(buf[:])
	var out [16]byte
	binary.LittleEndian.PutUint64(out[0:8], h1)
	binary.LittleEndian.PutUint64(out[8:16], h2)
	out[0] = (out[0] & auxDigestTagMask) | testDigestTagImplicit
	return out
}

func testExplicitIdemKey(accountID uuid.UUID, key string) idemKey {
	return idemKey(digestExplicitKey(auxDomainIdemExplicit, accountID, key))
}

func testImplicitIdemKey(accountID, fnID uuid.UUID, runID ulid.ULID) idemKey {
	return idemKey(digestImplicitKey(auxDomainIdemImplicit, accountID, fnID, runID))
}

func testIdemKeyForRun(accountID, fnID uuid.UUID, runID ulid.ULID, key string) idemKey {
	if key != "" {
		return testExplicitIdemKey(accountID, key)
	}
	return testImplicitIdemKey(accountID, fnID, runID)
}

func explicitIdemKey(accountID uuid.UUID, key string) idemKey {
	return testExplicitIdemKey(accountID, key)
}

func implicitIdemKey(accountID, fnID uuid.UUID, runID ulid.ULID) idemKey {
	return testImplicitIdemKey(accountID, fnID, runID)
}

func explicitClaimKey(accountID uuid.UUID, key string) claimKey {
	return claimKey(digestExplicitKey(auxDomainClaimExplicit, accountID, key))
}

func implicitClaimKey(accountID, fnID uuid.UUID, runID ulid.ULID) claimKey {
	return claimKey(digestImplicitKey(auxDomainClaimImplicit, accountID, fnID, runID))
}

func (s *idemStore) lockStripe(accountID uuid.UUID, key string) (*idemStripe, idemKey) {
	ik := explicitIdemKey(accountID, key)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) lockEmptyStripe(accountID, fnID uuid.UUID, runID ulid.ULID) (*idemStripe, idemKey) {
	ik := implicitIdemKey(accountID, fnID, runID)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) lockStripeForRun(accountID, fnID uuid.UUID, runID ulid.ULID, key string) (*idemStripe, idemKey) {
	ik := testIdemKeyForRun(accountID, fnID, runID, key)
	return s.lockStripeKey(ik), ik
}

func (s *idemStore) tombstoneLocked(st *idemStripe, accountID uuid.UUID, key string, runID ulid.ULID, nowMS int64) bool {
	if key == "" {
		return false
	}
	return s.tombstoneKeyLocked(st, explicitIdemKey(accountID, key), runID, nowMS)
}

func (s *idemStore) tombstoneEmptyLocked(st *idemStripe, accountID, fnID uuid.UUID, runID ulid.ULID, nowMS int64) bool {
	return s.tombstoneKeyLocked(st, implicitIdemKey(accountID, fnID, runID), runID, nowMS)
}

func (s *idemStore) seedClaim(accountID uuid.UUID, key string, runID ulid.ULID, nowMS int64) {
	if key == "" {
		return
	}
	s.seedClaimKey(explicitIdemKey(accountID, key), runID, nowMS)
}
