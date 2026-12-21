package idem

import (
	"context"
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/oklog/ulid/v2"
)

// ApplyColocatedClaimAndCreate executes a single-WAL-record atomic
// ClaimIfAbsent + CreateRun on P_idem == P_run (matching ClaimGenerated in
// IdemColocation.tla).
//
// createRun is invoked strictly iff ClaimResult.Created == true, against an
// RYOW outbox.Overlay so createRun can read the just-staged claim and stage
// chained outbox intents (such as OpKindEnqueue) with zero write or trace
// leakage on error or panic.
func ApplyColocatedClaimAndCreate(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	k Key,
	runID ulid.ULID,
	nowMS, ttlMS int64,
	partSeq partition.PartitionSeq,
	createRun func(r outbox.PartitionReader, w outbox.BatchWriter) error,
) (ClaimResult, error) {
	if r == nil || w == nil {
		return ClaimResult{}, fmt.Errorf("%w: nil reader or writer", ErrInvalidKey)
	}

	ov := outbox.NewOverlay(r, w)
	defer ov.Discard()

	res, entry, err := applyClaimIfAbsentStaged(ov, ov, k, runID, nowMS, ttlMS, partSeq)
	if err != nil {
		return ClaimResult{}, err
	}
	if !res.Created {
		emitTrace(w, TraceEvent{
			Kind:        TraceClaimHit,
			Key:         k,
			RunID:       res.OwnerRunID,
			Status:      res.Status,
			ExpiresAtMS: res.ExpiresAtMS,
			Created:     false,
		})
		return res, nil
	}
	if createRun != nil {
		if err := createRun(ov, ov); err != nil {
			return ClaimResult{}, err
		}
	}
	if err := ov.Flush(); err != nil {
		return ClaimResult{}, err
	}
	emitTrace(w, TraceEvent{
		Kind:            TraceColocatedClaimAndCreate,
		Key:             k,
		RunID:           runID,
		Status:          StatusActive,
		ExpiresAtMS:     entry.ExpiresAtMS,
		OrigExpiresAtMS: entry.OrigExpiresAtMS,
		PartitionSeq:    partSeq,
		Created:         true,
	})
	return res, nil
}

// ApplyExternalClaimWithOutbox executes a single-WAL-record atomic
// ClaimIfAbsent + durable outbox OpKindCreateRun intent staging on P_idem
// (matching ClaimExternal in IdemColocation.tla).
//
// The outbox intent is staged strictly iff ClaimResult.Created == true, with
// OpKey = {SourcePartID: srcPartID, SourceOpID: partSeq} and encoded
// ExternalCreatePayload.
func ApplyExternalClaimWithOutbox(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	srcPartID, destRunPartID partition.PartitionID,
	k Key,
	runID ulid.ULID,
	nowMS, ttlMS int64,
	partSeq partition.PartitionSeq,
	runPayload []byte,
) (ClaimResult, outbox.Intent, error) {
	if r == nil || w == nil {
		return ClaimResult{}, outbox.Intent{}, fmt.Errorf("%w: nil reader or writer", ErrInvalidKey)
	}
	if !srcPartID.Valid() || !destRunPartID.Valid() {
		return ClaimResult{}, outbox.Intent{}, partition.ErrInvalidPartitionID
	}
	encodedPayload, err := EncodeExternalCreatePayload(ExternalCreatePayload{
		RunID:      runID,
		AccountID:  k.AccountID,
		IdemKey:    k.Key,
		RunPayload: runPayload,
	})
	if err != nil {
		return ClaimResult{}, outbox.Intent{}, err
	}

	ov := outbox.NewOverlay(r, w)
	defer ov.Discard()

	res, entry, err := applyClaimIfAbsentStaged(ov, ov, k, runID, nowMS, ttlMS, partSeq)
	if err != nil {
		return ClaimResult{}, outbox.Intent{}, err
	}
	if !res.Created {
		emitTrace(w, TraceEvent{
			Kind:        TraceClaimHit,
			Key:         k,
			RunID:       res.OwnerRunID,
			Status:      res.Status,
			ExpiresAtMS: res.ExpiresAtMS,
			Created:     false,
		})
		return res, outbox.Intent{}, nil
	}

	intent := outbox.Intent{
		Key: outbox.OpKey{
			SourcePartID: srcPartID,
			SourceOpID:   partSeq,
		},
		DestPartID: destRunPartID,
		Kind:       outbox.OpKindCreateRun,
		Payload:    encodedPayload,
	}
	if err := outbox.ApplyStageIntent(ov, ov, intent); err != nil {
		return ClaimResult{}, outbox.Intent{}, err
	}
	if err := ov.Flush(); err != nil {
		return ClaimResult{}, outbox.Intent{}, err
	}
	emitTrace(w, TraceEvent{
		Kind:            TraceExternalClaimWithOutbox,
		Key:             k,
		RunID:           runID,
		Status:          StatusActive,
		ExpiresAtMS:     entry.ExpiresAtMS,
		OrigExpiresAtMS: entry.OrigExpiresAtMS,
		PartitionSeq:    partSeq,
		OpID:            partSeq,
		DestPartID:      destRunPartID,
		Created:         true,
	})
	return res, intent, nil
}

// ApplyExternalCreateResolution atomically resolves an external CreateRun
// outbox intent on P_idem (matching ResolveOutboxReply in IdemColocation.tla):
//   - On OutcomeRejected: executes strict owner-CAS ApplyReleaseClaim (safe
//     no-op if already tombstoned, expired, or re-claimed by another owner) AND
//     outbox.ApplyResolution in the exact same atomic batch.
//   - On OutcomeAccepted: executes outbox.ApplyResolution.
//
// Duplicate resolution calls for an already-resolved opID are idempotent no-ops
// returning (false, currentRetiredThrough, nil).
func ApplyExternalCreateResolution(
	r outbox.PartitionReader,
	w outbox.BatchWriter,
	destRunPartID partition.PartitionID,
	opID partition.PartitionSeq,
	k Key,
	runID ulid.ULID,
	nowMS int64,
	outcome outbox.Outcome,
) (released bool, retiredThrough partition.PartitionSeq, err error) {
	if r == nil || w == nil {
		return false, 0, fmt.Errorf("%w: nil reader or writer", ErrInvalidKey)
	}
	if err := k.Validate(); err != nil {
		return false, 0, err
	}
	if runID == (ulid.ULID{}) {
		return false, 0, ErrInvalidRunID
	}
	if err := outcome.Validate(); err != nil {
		return false, 0, err
	}

	ov := outbox.NewOverlay(r, w)
	defer ov.Discard()

	// Verify the stored pending intent (when still pending) matches OpKindCreateRun
	// and (k, runID) before mutating either outbox or idempotency state.
	intent, foundPending, err := outbox.PendingIntent(ov, destRunPartID, opID)
	if err != nil {
		return false, 0, err
	}
	if foundPending {
		if intent.Kind != outbox.OpKindCreateRun {
			return false, 0, fmt.Errorf("%w: pending intent op=%d has kind %d, want OpKindCreateRun", outbox.ErrInvalidIntent, opID, intent.Kind)
		}
		payload, pErr := DecodeExternalCreatePayload(intent.Payload)
		if pErr != nil {
			return false, 0, pErr
		}
		if payload.AccountID != k.AccountID || payload.IdemKey != k.Key || payload.RunID != runID {
			return false, 0, fmt.Errorf("%w: pending intent op=%d payload does not match (%s,%s,%s)", outbox.ErrInvalidIntent, opID, k.AccountID, k.Key, runID)
		}
	}

	// Stage outbox resolution first so validation failures (e.g. unknown opID or
	// destRunPartID mismatch) never mutate idempotency state.
	retiredThrough, err = outbox.ApplyResolution(ov, ov, destRunPartID, opID, outcome)
	if err != nil {
		return false, 0, err
	}
	if !foundPending {
		return false, retiredThrough, nil
	}

	if outcome.Code == outbox.OutcomeRejected {
		relRes, rErr := applyReleaseClaimStaged(ov, ov, k, runID, nowMS)
		if rErr != nil {
			return false, 0, rErr
		}
		released = relRes.Released
	}

	if err := ov.Flush(); err != nil {
		return false, 0, err
	}
	emitTrace(w, TraceEvent{
		Kind:           TraceExternalResolve,
		Key:            k,
		RunID:          runID,
		OpID:           opID,
		DestPartID:     destRunPartID,
		Outcome:        outcome,
		Released:       released,
		RetiredThrough: retiredThrough,
	})
	return released, retiredThrough, nil
}

// RegisterExternalCreateHandler registers outbox.OpKindCreateRun on reg,
// decoding ExternalCreatePayload before invoking onCreate inside the
// destination Run partition's atomic ApplyDelivery batch. destPartSeq is
// forwarded so onCreate can immediately stage a chained outbox intent (such as
// OpKindEnqueue) using destPartSeq as SourceOpID.
func RegisterExternalCreateHandler(
	reg *outbox.DestRegistry,
	onCreate func(ctx context.Context, r outbox.PartitionReader, w outbox.BatchWriter, destPartSeq partition.PartitionSeq, p ExternalCreatePayload) (outbox.Outcome, error),
) error {
	if reg == nil {
		return fmt.Errorf("%w: nil destination registry", outbox.ErrInvalidIntent)
	}
	if onCreate == nil {
		return fmt.Errorf("%w: nil external create handler", outbox.ErrInvalidIntent)
	}
	return reg.Register(outbox.OpKindCreateRun, func(
		ctx context.Context,
		r outbox.PartitionReader,
		w outbox.BatchWriter,
		destPartSeq partition.PartitionSeq,
		intent outbox.Intent,
	) (outbox.Outcome, error) {
		p, err := DecodeExternalCreatePayload(intent.Payload)
		if err != nil {
			return outbox.Rejected(ReasonBadExternalCreatePayload), nil
		}
		return onCreate(ctx, r, w, destPartSeq, p)
	})
}
