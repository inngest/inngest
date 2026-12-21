package idem

import (
	"errors"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/oklog/ulid/v2"
)

// GetRawEntry reads the persisted Entry at 0x40|k without applying expiry
// filtering. Pure read; never mutates state.
func GetRawEntry(r outbox.PartitionReader, k Key) (Entry, bool, error) {
	if r == nil {
		return Entry{}, false, fmt.Errorf("%w: nil partition reader", ErrInvalidKey)
	}
	pk, err := EncodePrimaryKey(k)
	if err != nil {
		return Entry{}, false, err
	}
	raw, found, err := r.Get(pk)
	if err != nil || !found {
		return Entry{}, false, err
	}
	ent, err := DecodeEntry(raw)
	if err != nil {
		return Entry{}, false, err
	}
	return ent, true, nil
}

// Lookup performs a pure read lookup of k at wall-clock timestamp nowMS.
// Returns (Entry{Status: StatusNotFound}, false, nil) if absent or expired
// (nowMS >= entry.ExpiresAtMS). Never mutates state.
func Lookup(r outbox.PartitionReader, k Key, nowMS int64) (Entry, bool, error) {
	ent, found, err := GetRawEntry(r, k)
	if err != nil {
		return Entry{}, false, err
	}
	if !found || nowMS >= ent.ExpiresAtMS {
		return Entry{Status: StatusNotFound}, false, nil
	}
	return ent, true, nil
}

// ApplyClaimIfAbsent atomically claims k for runID if no unexpired claim or
// tombstone exists at nowMS:
//   - If an unexpired entry exists (nowMS < existing.ExpiresAtMS), returns it
//     with Created=false and performs ZERO writes to w.
//   - If an expired entry exists (nowMS >= existing.ExpiresAtMS), deletes its
//     stale 0x41 expiry index key before writing the new active claim and new
//     0x41 expiry index key so the expiry index never leaks orphan keys.
func ApplyClaimIfAbsent(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	k Key,
	runID ulid.ULID,
	nowMS, ttlMS int64,
	partSeq partition.PartitionSeq,
) (ClaimResult, error) {
	res, entry, err := applyClaimIfAbsentStaged(r, w, k, runID, nowMS, ttlMS, partSeq)
	if err != nil {
		return ClaimResult{}, err
	}
	if res.Created {
		emitTrace(w, TraceEvent{
			Kind:            TraceClaimCreated,
			Key:             k,
			RunID:           runID,
			Status:          StatusActive,
			ExpiresAtMS:     entry.ExpiresAtMS,
			OrigExpiresAtMS: entry.OrigExpiresAtMS,
			PartitionSeq:    partSeq,
			Created:         true,
		})
	} else {
		emitTrace(w, TraceEvent{
			Kind:        TraceClaimHit,
			Key:         k,
			RunID:       res.OwnerRunID,
			Status:      res.Status,
			ExpiresAtMS: res.ExpiresAtMS,
			Created:     false,
		})
	}
	return res, nil
}

func applyClaimIfAbsentStaged(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	k Key,
	runID ulid.ULID,
	nowMS, ttlMS int64,
	partSeq partition.PartitionSeq,
) (ClaimResult, Entry, error) {
	if r == nil || w == nil {
		return ClaimResult{}, Entry{}, fmt.Errorf("%w: nil reader or writer", ErrInvalidKey)
	}
	pk, err := EncodePrimaryKey(k)
	if err != nil {
		return ClaimResult{}, Entry{}, err
	}
	if runID == (ulid.ULID{}) {
		return ClaimResult{}, Entry{}, ErrInvalidRunID
	}
	if ttlMS <= 0 {
		return ClaimResult{}, Entry{}, fmt.Errorf("%w: ttlMS must be > 0 (got %d)", ErrInvalidTTL, ttlMS)
	}
	if nowMS > math.MaxInt64-ttlMS {
		return ClaimResult{}, Entry{}, fmt.Errorf("%w: expiresAtMS overflow (nowMS=%d, ttlMS=%d)", ErrInvalidTTL, nowMS, ttlMS)
	}
	if !partSeq.Valid() {
		return ClaimResult{}, Entry{}, fmt.Errorf("%w: invalid partition seq %d", ErrCorruptRecord, partSeq)
	}
	expMS := nowMS + ttlMS

	raw, found, err := r.Get(pk)
	if err != nil {
		return ClaimResult{}, Entry{}, err
	}
	var staleExpKey []byte
	if found {
		existing, dErr := DecodeEntry(raw)
		if dErr != nil {
			return ClaimResult{}, Entry{}, dErr
		}
		if nowMS < existing.ExpiresAtMS {
			return ClaimResult{
				Status:      existing.Status,
				OwnerRunID:  existing.RunID,
				ExpiresAtMS: existing.ExpiresAtMS,
				Created:     false,
			}, existing, nil
		}
		staleExpKey, err = EncodeExpiryKey(existing.ExpiresAtMS, k)
		if err != nil {
			return ClaimResult{}, Entry{}, err
		}
	}

	entry := Entry{
		Status:          StatusActive,
		RunID:           runID,
		ExpiresAtMS:     expMS,
		OrigExpiresAtMS: expMS,
		PartitionSeq:    partSeq,
	}
	encodedEntry, err := EncodeEntry(entry)
	if err != nil {
		return ClaimResult{}, Entry{}, err
	}
	newExpKey, err := EncodeExpiryKey(expMS, k)
	if err != nil {
		return ClaimResult{}, Entry{}, err
	}

	dst := unwrapBatchWriter(w)
	if len(staleExpKey) > 0 {
		if err := dst.Delete(staleExpKey); err != nil {
			return ClaimResult{}, Entry{}, err
		}
	}
	if err := dst.Set(pk, encodedEntry); err != nil {
		return ClaimResult{}, Entry{}, err
	}
	if err := dst.Set(newExpKey, nil); err != nil {
		return ClaimResult{}, Entry{}, err
	}

	return ClaimResult{
		Status:      StatusActive,
		OwnerRunID:  runID,
		ExpiresAtMS: expMS,
		Created:     true,
	}, entry, nil
}

// ApplyTombstoneIfOwner marks k as tombstoned while enforcing strict owner CAS
// and TombstoneNeverExtendsExpiry:
//   - If an unexpired entry exists and existing.RunID != runID, returns
//     ErrOwnerMismatch with ZERO writes to w.
//   - If an unexpired entry exists and existing.RunID == runID, computes
//     newExp = existing.ExpiresAtMS (shortened to origExpiresAtMS if
//     0 < origExpiresAtMS < newExp; NEVER extended). If nowMS >= newExp, deletes
//     both primary and expiry index keys and returns Tombstoned=false. If already
//     tombstoned at newExp, performs ZERO writes and returns Tombstoned=false.
//     Otherwise updates primary (preserving OrigExpiresAtMS) and updates the 0x41
//     expiry index if newExp changed.
//   - If absent or expired, cleans up any expired 0x41 index entry and writes a
//     tombstone strictly iff origExpiresAtMS > nowMS.
func ApplyTombstoneIfOwner(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	k Key,
	runID ulid.ULID,
	nowMS, origExpiresAtMS int64,
	partSeq partition.PartitionSeq,
) (TombstoneResult, error) {
	if r == nil || w == nil {
		return TombstoneResult{}, fmt.Errorf("%w: nil reader or writer", ErrInvalidKey)
	}
	pk, err := EncodePrimaryKey(k)
	if err != nil {
		return TombstoneResult{}, err
	}
	if runID == (ulid.ULID{}) {
		return TombstoneResult{}, ErrInvalidRunID
	}
	if !partSeq.Valid() {
		return TombstoneResult{}, fmt.Errorf("%w: invalid partition seq %d", ErrCorruptRecord, partSeq)
	}

	raw, found, err := r.Get(pk)
	if err != nil {
		return TombstoneResult{}, err
	}

	ov := outbox.NewOverlay(r, unwrapBatchWriter(w))
	defer ov.Discard()

	if found {
		existing, dErr := DecodeEntry(raw)
		if dErr != nil {
			return TombstoneResult{}, dErr
		}
		if nowMS < existing.ExpiresAtMS {
			if existing.RunID != runID {
				return TombstoneResult{}, ErrOwnerMismatch
			}
			newExp := existing.ExpiresAtMS
			if origExpiresAtMS > 0 && origExpiresAtMS < newExp {
				newExp = origExpiresAtMS
			}
			oldExpKey, kErr := EncodeExpiryKey(existing.ExpiresAtMS, k)
			if kErr != nil {
				return TombstoneResult{}, kErr
			}
			if nowMS >= newExp {
				if err := ov.Delete(pk); err != nil {
					return TombstoneResult{}, err
				}
				if err := ov.Delete(oldExpKey); err != nil {
					return TombstoneResult{}, err
				}
				if err := ov.Flush(); err != nil {
					return TombstoneResult{}, err
				}
				return TombstoneResult{Tombstoned: false, ExpiresAtMS: 0}, nil
			}
			if existing.Status == StatusTombstone && existing.ExpiresAtMS <= newExp {
				return TombstoneResult{Tombstoned: false, ExpiresAtMS: existing.ExpiresAtMS}, nil
			}

			updated := Entry{
				Status:          StatusTombstone,
				RunID:           runID,
				ExpiresAtMS:     newExp,
				OrigExpiresAtMS: existing.OrigExpiresAtMS,
				PartitionSeq:    partSeq,
			}
			encodedEntry, eErr := EncodeEntry(updated)
			if eErr != nil {
				return TombstoneResult{}, eErr
			}
			if newExp != existing.ExpiresAtMS {
				newExpKey, nkErr := EncodeExpiryKey(newExp, k)
				if nkErr != nil {
					return TombstoneResult{}, nkErr
				}
				if err := ov.Delete(oldExpKey); err != nil {
					return TombstoneResult{}, err
				}
				if err := ov.Set(newExpKey, nil); err != nil {
					return TombstoneResult{}, err
				}
			}
			if err := ov.Set(pk, encodedEntry); err != nil {
				return TombstoneResult{}, err
			}
			if err := ov.Flush(); err != nil {
				return TombstoneResult{}, err
			}
			emitTrace(w, TraceEvent{
				Kind:            TraceTombstone,
				Key:             k,
				RunID:           runID,
				Status:          StatusTombstone,
				ExpiresAtMS:     newExp,
				OrigExpiresAtMS: updated.OrigExpiresAtMS,
				PartitionSeq:    partSeq,
				Tombstoned:      true,
			})
			return TombstoneResult{Tombstoned: true, ExpiresAtMS: newExp}, nil
		}

		// Existing entry is already expired: delete its stale expiry index key.
		staleExpKey, kErr := EncodeExpiryKey(existing.ExpiresAtMS, k)
		if kErr != nil {
			return TombstoneResult{}, kErr
		}
		if err := ov.Delete(staleExpKey); err != nil {
			return TombstoneResult{}, err
		}
		if origExpiresAtMS <= nowMS {
			if err := ov.Delete(pk); err != nil {
				return TombstoneResult{}, err
			}
			if err := ov.Flush(); err != nil {
				return TombstoneResult{}, err
			}
			return TombstoneResult{Tombstoned: false, ExpiresAtMS: 0}, nil
		}
	}

	if origExpiresAtMS <= nowMS {
		return TombstoneResult{Tombstoned: false, ExpiresAtMS: 0}, nil
	}

	entry := Entry{
		Status:          StatusTombstone,
		RunID:           runID,
		ExpiresAtMS:     origExpiresAtMS,
		OrigExpiresAtMS: origExpiresAtMS,
		PartitionSeq:    partSeq,
	}
	encodedEntry, err := EncodeEntry(entry)
	if err != nil {
		return TombstoneResult{}, err
	}
	newExpKey, err := EncodeExpiryKey(origExpiresAtMS, k)
	if err != nil {
		return TombstoneResult{}, err
	}
	if err := ov.Set(pk, encodedEntry); err != nil {
		return TombstoneResult{}, err
	}
	if err := ov.Set(newExpKey, nil); err != nil {
		return TombstoneResult{}, err
	}
	if err := ov.Flush(); err != nil {
		return TombstoneResult{}, err
	}
	emitTrace(w, TraceEvent{
		Kind:            TraceTombstone,
		Key:             k,
		RunID:           runID,
		Status:          StatusTombstone,
		ExpiresAtMS:     origExpiresAtMS,
		OrigExpiresAtMS: origExpiresAtMS,
		PartitionSeq:    partSeq,
		Tombstoned:      true,
	})
	return TombstoneResult{Tombstoned: true, ExpiresAtMS: origExpiresAtMS}, nil
}

// ApplyReleaseClaim enforces strict owner CAS (ReleaseClaimOwnerCAS):
// deletes 0x40|k and 0x41|existing.ExpiresAtMS|k STRICTLY iff an entry exists,
// nowMS < existing.ExpiresAtMS, existing.Status == StatusActive, AND
// existing.RunID == expectedRunID.
//
// If absent/expired, already tombstoned, or owned by a different RunID,
// performs ZERO mutations and returns Released=false with the current status
// and owner.
func ApplyReleaseClaim(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	k Key,
	expectedRunID ulid.ULID,
	nowMS int64,
) (ReleaseResult, error) {
	res, err := applyReleaseClaimStaged(r, w, k, expectedRunID, nowMS)
	if err != nil {
		return ReleaseResult{}, err
	}
	emitTrace(w, TraceEvent{
		Kind:     TraceReleaseClaim,
		Key:      k,
		RunID:    expectedRunID,
		Status:   res.CurrentStatus,
		Released: res.Released,
	})
	return res, nil
}

func applyReleaseClaimStaged(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	k Key,
	expectedRunID ulid.ULID,
	nowMS int64,
) (ReleaseResult, error) {
	if r == nil || w == nil {
		return ReleaseResult{}, fmt.Errorf("%w: nil reader or writer", ErrInvalidKey)
	}
	pk, err := EncodePrimaryKey(k)
	if err != nil {
		return ReleaseResult{}, err
	}
	if expectedRunID == (ulid.ULID{}) {
		return ReleaseResult{}, ErrInvalidRunID
	}

	raw, found, err := r.Get(pk)
	if err != nil {
		return ReleaseResult{}, err
	}
	if !found {
		return ReleaseResult{Released: false, CurrentStatus: StatusNotFound}, nil
	}
	existing, err := DecodeEntry(raw)
	if err != nil {
		return ReleaseResult{}, err
	}
	if nowMS >= existing.ExpiresAtMS {
		return ReleaseResult{Released: false, CurrentStatus: StatusNotFound}, nil
	}
	if existing.Status != StatusActive || existing.RunID != expectedRunID {
		return ReleaseResult{
			Released:      false,
			CurrentStatus: existing.Status,
			CurrentOwner:  existing.RunID,
		}, nil
	}

	expKey, err := EncodeExpiryKey(existing.ExpiresAtMS, k)
	if err != nil {
		return ReleaseResult{}, err
	}
	dst := unwrapBatchWriter(w)
	if err := dst.Delete(pk); err != nil {
		return ReleaseResult{}, err
	}
	if err := dst.Delete(expKey); err != nil {
		return ReleaseResult{}, err
	}
	return ReleaseResult{
		Released:      true,
		CurrentStatus: StatusNotFound,
	}, nil
}

// ApplySweepExpired scans the 0x41 expiry index in ascending timestamp order up
// to cutoffMS (inclusive: exp <= cutoffMS), stopping after limit entries when
// limit > 0 (setting HasMore=true if another expired entry remains).
//
// For each expired index entry:
//   - Always deletes the 0x41 index entry.
//   - Looks up 0x40|k and deletes 0x40|k ONLY if its current ExpiresAtMS == exp,
//     protecting a re-claimed key if an older orphan expiry index key lingered.
//
// Scanned counts expired index keys processed; Deleted counts primary entries
// deleted. WAL-logged by the caller (advancing PartitionSeq per IdemColocation.tla).
func ApplySweepExpired(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	cutoffMS int64,
	limit int,
) (SweepResult, error) {
	if r == nil || w == nil {
		return SweepResult{}, fmt.Errorf("%w: nil reader or writer", ErrInvalidKey)
	}

	var (
		res       SweepResult
		toDelete  [][]byte
		sweptKeys []Key
	)

	scanErr := r.ScanKeys([]byte{prefixExpiry}, EncodeExpiryUpperBound(cutoffMS), func(rawKey []byte) error {
		expMS, k, err := DecodeExpiryKey(rawKey)
		if err != nil {
			return err
		}
		if expMS > cutoffMS {
			return outbox.ErrStopScan
		}
		if limit > 0 && res.Scanned >= limit {
			res.HasMore = true
			return outbox.ErrStopScan
		}
		res.Scanned++

		expKeyCopy := make([]byte, len(rawKey))
		copy(expKeyCopy, rawKey)
		toDelete = append(toDelete, expKeyCopy)

		pk, err := EncodePrimaryKey(k)
		if err != nil {
			return err
		}
		rawPrimary, found, err := r.Get(pk)
		if err != nil {
			return err
		}
		if found {
			cur, dErr := DecodeEntry(rawPrimary)
			if dErr != nil {
				return dErr
			}
			if cur.ExpiresAtMS == expMS {
				toDelete = append(toDelete, pk)
				sweptKeys = append(sweptKeys, k)
				res.Deleted++
			}
		}
		return nil
	})
	if scanErr != nil && !errors.Is(scanErr, outbox.ErrStopScan) {
		return SweepResult{}, scanErr
	}

	dst := unwrapBatchWriter(w)
	for _, k := range toDelete {
		if err := dst.Delete(k); err != nil {
			return SweepResult{}, err
		}
	}
	for _, sk := range sweptKeys {
		emitTrace(w, TraceEvent{
			Kind: TraceSweepExpired,
			Key:  sk,
		})
	}
	return res, nil
}
