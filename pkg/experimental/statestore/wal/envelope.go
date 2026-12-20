package wal

import (
	"fmt"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// NewPartitionBatchRecord validates env, encodes it with the compact 29-byte
// partition envelope header into a RecPartitionBatch WAL record payload
// (without duplicating RecordType, GroupLSN, or PayloadLen inside the payload),
// and returns a Record ready for WAL append.
//
// Callers on the zero-copy single-buffer hot path can alternatively reserve
// partition.EnvelopeHeaderSize bytes at the start of their encode buffer,
// serialize the batch payload after the header, stamp the header via
// partition.PutEnvelopeHeader, and pass Record{Type: RecPartitionBatch, ...}
// directly to WAL.AppendStaged.
//
// Record.LSN is always set to 0 regardless of env.GroupLSN so forwarding a
// decoded source envelope during live partition migration can never jump the
// destination WAL's physical LSN space or create LSN gaps; WAL.Append assigns
// the local group's physical LSN. Follower replication paths that write an
// explicit primary-assigned LSN stamp Record.LSN at the replication layer.
func NewPartitionBatchRecord(shardID uint32, term uint64, env partition.MutationEnvelope) (Record, error) {
	payload, err := partition.EncodeEnvelope(env)
	if err != nil {
		return Record{}, fmt.Errorf("%w: %w", ErrInvalidRecord, err)
	}
	return Record{
		Type:    RecPartitionBatch,
		ShardID: shardID,
		Term:    term,
		LSN:     0,
		Payload: payload,
	}, nil
}

// DecodePartitionBatchRecord decodes a persisted/replicated RecPartitionBatch
// WAL record into a partition.MutationEnvelope and stamps GroupLSN from rec.LSN.
// It fails closed with ErrInvalidRecord when rec.LSN == 0 (callers inspecting
// pre-append envelope payloads should use partition.DecodeEnvelope directly).
//
// When zeroCopy is true and the inner batch payload is non-empty, the returned
// MutationEnvelope.Payload is a 3-index slice (cap == len) aliasing rec.Payload;
// callers must not retain it past the lifetime of rec.Payload.
func DecodePartitionBatchRecord(rec Record, zeroCopy bool) (partition.MutationEnvelope, error) {
	if rec.Type != RecPartitionBatch {
		return partition.MutationEnvelope{}, fmt.Errorf("%w: record type %s, want %s", ErrInvalidRecord, rec.Type, RecPartitionBatch)
	}
	if rec.LSN == 0 {
		return partition.MutationEnvelope{}, fmt.Errorf("%w: record LSN is 0; use partition.DecodeEnvelope for pre-append payloads", ErrInvalidRecord)
	}
	env, err := partition.DecodeEnvelope(rec.Payload, zeroCopy)
	if err != nil {
		return partition.MutationEnvelope{}, fmt.Errorf("%w: %w", ErrInvalidRecord, err)
	}
	env.GroupLSN = partition.GroupLSN(rec.LSN)
	return env, nil
}
