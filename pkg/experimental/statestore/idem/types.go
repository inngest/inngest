// Package idem implements the embedded, partition-colocated idempotency state
// library for statestore partitions (Layer 2).
//
// Primary-only staging contract:
//   - All mutation helpers accept an outbox.Txn whose PartitionReader reflects
//     committed Pebble state plus all earlier unapplied staged mutations (under
//     DeferEngineApply) and earlier writes within the current atomic WAL batch.
//   - Invoke idem helpers once, on the partition primary, at stage time;
//     followers and WAL recovery apply only the resulting raw Set/Delete writes.
//
// Package idem owns no standalone WAL, replication runtime, or network
// transport: all durable idempotency state lives under disjoint logical key
// prefixes (0x40..0x41) inside pebblepool's nsData keyspace so ExportPartition
// and ImportPartition migrate Idem, Run, and Outbox state atomically together.
package idem

import (
	"errors"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/oklog/ulid/v2"
)

const (
	// MaxAccountIDLen is the maximum byte length of Key.AccountID (bounded well
	// within the 2-byte big-endian length prefix).
	MaxAccountIDLen = 4096

	// MaxKeyLen is the maximum byte length of Key.Key (bounded well within the
	// 2-byte big-endian length prefix).
	MaxKeyLen = 4096

	// ReasonBadExternalCreatePayload is the permanent outbox rejection code
	// returned by RegisterExternalCreateHandler when an OpKindCreateRun payload
	// fails strict decoding.
	ReasonBadExternalCreatePayload uint16 = 1
)

// ClaimStatus classifies the state of an idempotency key.
type ClaimStatus uint8

const (
	// StatusNotFound indicates no unexpired claim or tombstone exists for the key.
	StatusNotFound ClaimStatus = 0
	// StatusActive indicates an unexpired active claim owned by RunID.
	StatusActive ClaimStatus = 1
	// StatusTombstone indicates an unexpired tombstone owned by RunID.
	StatusTombstone ClaimStatus = 2
)

// ValidPersisted reports whether s is a valid persisted record status
// (StatusActive or StatusTombstone).
func (s ClaimStatus) ValidPersisted() bool {
	return s == StatusActive || s == StatusTombstone
}

// String returns a human-readable name for s.
func (s ClaimStatus) String() string {
	switch s {
	case StatusNotFound:
		return "NotFound"
	case StatusActive:
		return "Active"
	case StatusTombstone:
		return "Tombstone"
	default:
		return fmt.Sprintf("ClaimStatus(%d)", uint8(s))
	}
}

// Key uniquely identifies an idempotency entry within an account.
type Key struct {
	AccountID string
	Key       string
}

// Validate checks that AccountID and Key are non-empty and within length bounds.
func (k Key) Validate() error {
	if len(k.AccountID) == 0 || len(k.AccountID) > MaxAccountIDLen {
		return fmt.Errorf("%w: account ID length %d out of range [1..%d]", ErrInvalidKey, len(k.AccountID), MaxAccountIDLen)
	}
	if len(k.Key) == 0 || len(k.Key) > MaxKeyLen {
		return fmt.Errorf("%w: key length %d out of range [1..%d]", ErrInvalidKey, len(k.Key), MaxKeyLen)
	}
	return nil
}

// Entry is the durable persisted idempotency record stored at prefix 0x40.
type Entry struct {
	Status          ClaimStatus
	RunID           ulid.ULID
	ExpiresAtMS     int64
	OrigExpiresAtMS int64
	PartitionSeq    partition.PartitionSeq
}

// Validate checks that e is a well-formed persisted Entry honoring
// TombstoneNeverExtendsExpiry (ExpiresAtMS <= OrigExpiresAtMS).
func (e Entry) Validate() error {
	if !e.Status.ValidPersisted() {
		return fmt.Errorf("%w: invalid entry status %d", ErrCorruptRecord, e.Status)
	}
	if e.RunID == (ulid.ULID{}) {
		return fmt.Errorf("%w: zero runID in entry", ErrInvalidRunID)
	}
	if !e.PartitionSeq.Valid() {
		return fmt.Errorf("%w: zero partition seq in entry", ErrCorruptRecord)
	}
	if e.Status == StatusActive && e.ExpiresAtMS != e.OrigExpiresAtMS {
		return fmt.Errorf("%w: active entry expiresAtMS %d != origExpiresAtMS %d", ErrCorruptRecord, e.ExpiresAtMS, e.OrigExpiresAtMS)
	}
	if e.ExpiresAtMS > e.OrigExpiresAtMS {
		return fmt.Errorf("%w: expiresAtMS %d exceeds origExpiresAtMS %d", ErrCorruptRecord, e.ExpiresAtMS, e.OrigExpiresAtMS)
	}
	return nil
}

// ClaimResult reports the deterministic outcome of ApplyClaimIfAbsent.
type ClaimResult struct {
	Status      ClaimStatus
	OwnerRunID  ulid.ULID
	ExpiresAtMS int64
	Created     bool
}

// TombstoneResult reports the outcome of ApplyTombstoneIfOwner.
// Tombstoned is true when a tombstone write was applied to the batch.
type TombstoneResult struct {
	Tombstoned  bool
	ExpiresAtMS int64
}

// ReleaseResult reports the outcome of ApplyReleaseClaim.
type ReleaseResult struct {
	Released      bool
	CurrentStatus ClaimStatus
	CurrentOwner  ulid.ULID
}

// SweepResult reports progress of a bounded ApplySweepExpired pass.
type SweepResult struct {
	Scanned int
	Deleted int
	HasMore bool
}

// ExternalCreatePayload is the domain payload embedded in an outbox
// OpKindCreateRun intent emitted by ApplyExternalClaimWithOutbox.
type ExternalCreatePayload struct {
	RunID      ulid.ULID
	AccountID  string
	IdemKey    string
	RunPayload []byte
}

// Validate checks that p carries a non-zero RunID, valid (AccountID, IdemKey),
// and codec-bounded RunPayload length.
func (p ExternalCreatePayload) Validate() error {
	if p.RunID == (ulid.ULID{}) {
		return ErrInvalidRunID
	}
	if err := (Key{AccountID: p.AccountID, Key: p.IdemKey}).Validate(); err != nil {
		return err
	}
	if uint64(len(p.RunPayload)) > math.MaxUint32 {
		return fmt.Errorf("%w: run payload too large (%d bytes)", ErrCorruptRecord, len(p.RunPayload))
	}
	return nil
}

// Sentinel errors returned by package idem.
var (
	ErrInvalidKey    = errors.New("statestore/idem: invalid key")
	ErrInvalidRunID  = errors.New("statestore/idem: invalid run ID")
	ErrInvalidTTL    = errors.New("statestore/idem: invalid TTL")
	ErrCorruptRecord = errors.New("statestore/idem: corrupt record")
	ErrOwnerMismatch = errors.New("statestore/idem: owner mismatch")
	ErrTombstoned    = errors.New("statestore/idem: key is tombstoned")
)
