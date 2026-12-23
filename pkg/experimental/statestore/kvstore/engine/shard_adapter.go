package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func init() {
	shard.RegisterErrorClassifier(ClassifyError)
}

// IsStorageCorruptionError reports whether err is a KV-specific storage
// corruption or decode error (excluding shared partition envelope errors).
func IsStorageCorruptionError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrBadPayload) ||
		errors.Is(err, errOverlayState) ||
		isKVPebbleDecodeError(err)
}

// ClassifyError maps KV store and engine errors to their shard.ErrorClass.
func ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if IsStorageCorruptionError(err) ||
		errors.Is(err, partition.ErrInvalidEnvelope) ||
		errors.Is(err, partition.ErrWrongPartition) ||
		errors.Is(err, partition.ErrNonContiguousSeq) ||
		errors.Is(err, partition.ErrPartitionSeqOverflow) {
		return shard.ClassFatalStorage, true
	}
	if errors.Is(err, ErrClosed) {
		return shard.ClassRuntimeControl, true
	}
	if errors.Is(err, kvstore.ErrOverlayFull) {
		return shard.ClassTransient, true
	}
	if errors.Is(err, kvstore.ErrNotFound) ||
		errors.Is(err, kvstore.ErrInvalidArg) ||
		errors.Is(err, kvstore.ErrConflict) ||
		errors.Is(err, kvstore.ErrFull) ||
		errors.Is(err, kvstore.ErrTooLarge) ||
		errors.Is(err, kvstore.ErrInvalidKey) {
		return shard.ClassCallerValidation, true
	}
	return shard.ClassNone, false
}

// isKVPebbleDecodeError matches on-disk corruption/decode sentinels returned by
// kvstore/engine/kvpebble and kvstore/engine/kvpool (which import this package,
// so sentinels cannot be imported directly without creating an import cycle).
func isKVPebbleDecodeError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "statestore/kvpebble: malformed ") ||
		strings.Contains(msg, "statestore/kvpebble: meta record without a value record") ||
		strings.Contains(msg, "statestore/kvpebble: invalid list item") ||
		strings.Contains(msg, "statestore/kvpool: malformed ") ||
		strings.Contains(msg, "statestore/kvpool: meta record without a value record") ||
		strings.Contains(msg, "statestore/kvpool: invalid list item")
}

// ShardLogAdapter adapts a *shard.Runtime to the Log and BypassAdmissionLog
// interfaces. Growth writes call Stage (enforcing write admission), while
// deletes and expiry sweeps call StageBypassAdmission so space-reclaiming
// writes proceed even under disk-full or WAL-pending load shedding.
type ShardLogAdapter struct {
	rt *shard.Runtime
}

var (
	_ Log                = (*ShardLogAdapter)(nil)
	_ BypassAdmissionLog = (*ShardLogAdapter)(nil)
)

// NewShardLogAdapter returns a ShardLogAdapter backed by rt.
func NewShardLogAdapter(rt *shard.Runtime) *ShardLogAdapter {
	return &ShardLogAdapter{rt: rt}
}

// Stage appends payload via rt.Stage (enforcing primary ownership, fencing,
// health, and write admission).
func (a *ShardLogAdapter) Stage(payload []byte) (Staged, error) {
	return a.stageWithHook(payload, nil, false)
}

// StageBypassAdmission appends payload via rt.StageBypassAdmission (enforcing
// primary ownership, fencing, and health while bypassing write-admission
// overload checks).
func (a *ShardLogAdapter) StageBypassAdmission(payload []byte) (Staged, error) {
	return a.stageWithHook(payload, nil, true)
}

// StageWithHook appends payload via rt.StageWithHook.
func (a *ShardLogAdapter) StageWithHook(payload []byte, onStaged func(id shard.RecordID) error) (Staged, error) {
	return a.stageWithHook(payload, onStaged, false)
}

// StageWithHookBypassAdmission appends payload via rt.StageWithHookBypassAdmission.
func (a *ShardLogAdapter) StageWithHookBypassAdmission(payload []byte, onStaged func(id shard.RecordID) error) (Staged, error) {
	return a.stageWithHook(payload, onStaged, true)
}

func (a *ShardLogAdapter) stageWithHook(payload []byte, onStaged func(id shard.RecordID) error, bypassAdmission bool) (Staged, error) {
	if a == nil || a.rt == nil {
		return Staged{}, shard.ErrClosed
	}
	var (
		st  shard.Staged
		err error
	)
	switch {
	case onStaged != nil && bypassAdmission:
		st, err = a.rt.StageWithHookBypassAdmission(payload, onStaged)
	case onStaged != nil:
		st, err = a.rt.StageWithHook(payload, onStaged)
	case bypassAdmission:
		st, err = a.rt.StageBypassAdmission(payload)
	default:
		st, err = a.rt.Stage(payload)
	}
	if err != nil {
		return Staged{}, err
	}
	return Staged{
		LSN:    st.ID.LSN,
		Gen:    (st.ID.StageGen << 32) | (st.ResetGen & 0xffffffff),
		Append: st.Append,
		Record: st.Record,
	}, nil
}

// Finish waits for st to commit via rt.Finish.
func (a *ShardLogAdapter) Finish(ctx context.Context, st Staged) error {
	if st.LSN == 0 {
		return nil
	}
	if a == nil || a.rt == nil {
		return shard.ErrClosed
	}
	shardStaged := shard.Staged{
		ID: shard.RecordID{
			Term:     st.Record.Term,
			LSN:      st.LSN,
			StageGen: st.Gen >> 32,
		},
		ResetGen: st.Gen & 0xffffffff,
		Append:   st.Append,
		Record:   st.Record,
	}
	return a.rt.Finish(ctx, shardStaged)
}

// WaitCommitted waits until lsn is committed via rt.WaitCommitted.
func (a *ShardLogAdapter) WaitCommitted(ctx context.Context, lsn uint64) error {
	if a == nil || a.rt == nil {
		return shard.ErrClosed
	}
	return a.rt.WaitCommitted(ctx, lsn)
}

// ShardStaging keeps committed writes visible in the KV overlay until the
// engine applies them.
type ShardStaging struct {
	tbl                *Table
	eng                Engine
	maxOverlayBytes    atomic.Int64
	persistedCommitLSN atomic.Uint64
}

var _ shard.Staging = (*ShardStaging)(nil)

// NewShardStaging uses the table's engine when eng is nil.  zero selects the
// table's overlay budget.  a negative limit skips the size check but still
// requires valid records.
func NewShardStaging(tbl *Table, eng Engine, maxOverlayBytes int64) shard.Staging {
	if eng == nil && tbl != nil {
		eng = tbl.eng
	}
	if maxOverlayBytes == 0 && tbl != nil {
		maxOverlayBytes = tbl.OverlayBudget()
	}
	s := &ShardStaging{
		tbl: tbl,
		eng: eng,
	}
	s.maxOverlayBytes.Store(maxOverlayBytes)
	return s
}

// SetMaxOverlayBytes dynamically updates the overlay byte cap enforced by
// Admit. Zero selects the table's overlay budget when available; negative
// values disable the byte cap while still validating records.
func (s *ShardStaging) SetMaxOverlayBytes(maxBytes int64) {
	if s == nil {
		return
	}
	if maxBytes == 0 && s.tbl != nil {
		maxBytes = s.tbl.OverlayBudget()
	}
	s.maxOverlayBytes.Store(maxBytes)
}

// MaxOverlayBytes returns the current overlay byte cap enforced by Admit
// (negative means unbounded).
func (s *ShardStaging) MaxOverlayBytes() int64 {
	if s == nil {
		return 0
	}
	return s.maxOverlayBytes.Load()
}

// Admit checks the budget in WAL order.  a truncate in the batch can free
// space for later records.
func (s *ShardStaging) Admit(items []shard.AdmitItem) (bool, error) {
	if len(items) == 0 {
		return true, nil
	}

	hasResetOrTrunc := false
	for i := range items {
		if items[i].Kind == shard.AdmitShardReset || items[i].Kind == shard.AdmitShardTruncate {
			hasResetOrTrunc = true
			break
		}
	}

	if !hasResetOrTrunc {
		var payloadBuf [64][]byte
		payloads := payloadBuf[:0]
		useEnv := s.tbl.usePartitionEnvelope
		prevSeq := partition.PartitionSeq(s.tbl.lastPartSeq.Load())
		for i := range items {
			it := &items[i]
			switch it.Kind {
			case shard.AdmitTermBarrier:
				if len(it.Payload) > 0 {
					if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
						return false, err
					}
				}
			case shard.AdmitEngineRecord:
				if useEnv {
					env, err := partition.DecodeEnvelopeHeader(it.Payload)
					if err != nil {
						return false, err
					}
					if err := s.tbl.validateEnvelope(env); err != nil {
						return false, err
					}
					if err := partition.ValidateContiguousNextSeq(prevSeq, env.FirstSeq); err != nil {
						return false, fmt.Errorf("statestore/kvstore: admit PartitionSeq %d after %d at LSN %d: %w", env.FirstSeq, prevSeq, it.LSN, err)
					}
					lastSeq, err := env.LastSeq()
					if err != nil {
						return false, err
					}
					prevSeq = lastSeq
				}
				payloads = append(payloads, it.Payload)
			}
		}
		if len(payloads) == 0 {
			return true, nil
		}
		cost, err := s.tbl.ReplicatedBatchOverlayCost(payloads)
		if err != nil {
			return false, err
		}
		budget := s.maxOverlayBytes.Load()
		if budget < 0 {
			return true, nil
		}
		used := s.tbl.OverlayBytes()
		return cost <= budget && used <= budget-cost, nil
	}

	type batchOverlayItem struct {
		lsn     uint64
		cost    int64
		lastSeq partition.PartitionSeq
	}
	var (
		baseUsed    = s.tbl.OverlayBytes()
		budget      = s.maxOverlayBytes.Load()
		useEnv      = s.tbl.usePartitionEnvelope
		prevSeq     = partition.PartitionSeq(s.tbl.lastPartSeq.Load())
		inBatchBuf  [32]batchOverlayItem
		inBatch     = inBatchBuf[:0]
		inBatchCost int64
		onePayload  [1][]byte
	)

	truncateTracked := func(anchorLSN uint64) {
		kept := inBatch[:0]
		var keptCost int64
		for _, item := range inBatch {
			if item.lsn <= anchorLSN {
				kept = append(kept, item)
				keptCost += item.cost
			}
		}
		inBatch = kept
		inBatchCost = keptCost
		// only a zero anchor discards the entire existing overlay.  keep its
		// full cost for other anchors to avoid admitting more than will fit.
		if anchorLSN == 0 {
			baseUsed = 0
			prevSeq = partition.PartitionSeq(s.tbl.appliedPartSeq.Load())
		} else if len(inBatch) > 0 {
			prevSeq = inBatch[len(inBatch)-1].lastSeq
		} else if useEnv {
			prevSeq = s.tbl.partSeqAtLSN(anchorLSN)
		}
	}

	for i := range items {
		it := &items[i]
		switch it.Kind {
		case shard.AdmitShardReset, shard.AdmitShardTruncate:
			truncateTracked(it.AnchorLSN)
		case shard.AdmitTermBarrier:
			if len(it.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
					return false, err
				}
			}
		case shard.AdmitEngineRecord:
			var lastSeq partition.PartitionSeq
			if useEnv {
				env, err := partition.DecodeEnvelopeHeader(it.Payload)
				if err != nil {
					return false, err
				}
				if err := s.tbl.validateEnvelope(env); err != nil {
					return false, err
				}
				if err := partition.ValidateContiguousNextSeq(prevSeq, env.FirstSeq); err != nil {
					return false, fmt.Errorf("statestore/kvstore: admit PartitionSeq %d after %d at LSN %d: %w", env.FirstSeq, prevSeq, it.LSN, err)
				}
				lastSeq, err = env.LastSeq()
				if err != nil {
					return false, err
				}
			}
			onePayload[0] = it.Payload
			cost, err := s.tbl.ReplicatedBatchOverlayCost(onePayload[:])
			if err != nil {
				return false, err
			}
			if useEnv {
				prevSeq = lastSeq
			}
			if budget >= 0 {
				if cost > budget || baseUsed > budget-cost || inBatchCost > budget-cost-baseUsed {
					return false, nil
				}
				inBatchCost += cost
			}
			if budget >= 0 || useEnv {
				inBatch = append(inBatch, batchOverlayItem{lsn: it.LSN, cost: cost, lastSeq: lastSeq})
			}
		}
	}
	return true, nil
}

// Add decodes and enqueues one replicated or replayed KV WAL record at lsn.
func (s *ShardStaging) Add(lsn uint64, payload []byte) error {
	return s.tbl.AddReplicated(lsn, payload)
}

// SetLastLSN includes term barriers and resets so the table cannot reuse their
// LSNs.
func (s *ShardStaging) SetLastLSN(lsn uint64) {
	s.tbl.SetLastLSN(lsn)
}

// SetPersistedCommitLSN protects records that are already committed on disk
// from truncation.
func (s *ShardStaging) SetPersistedCommitLSN(lsn uint64) {
	for {
		cur := s.persistedCommitLSN.Load()
		if lsn <= cur || s.persistedCommitLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// MinNonTruncatableLSN includes changes the engine cannot undo.
func (s *ShardStaging) MinNonTruncatableLSN() uint64 {
	return max(s.eng.AppliedLSN(), s.persistedCommitLSN.Load())
}

// AdvanceCommit makes the overlay visible without blocking replication on a
// storage write.
func (s *ShardStaging) AdvanceCommit(lsn uint64) {
	s.tbl.AdvanceCommit(lsn)
}

// Apply batches complete records through upTo so the engine can merge writes
// to the same key.
func (s *ShardStaging) Apply(upTo uint64) shard.ApplyResult {
	err := s.tbl.Apply(upTo)
	return shard.ApplyResult{
		AppliedThrough: s.eng.AppliedLSN(),
		Err:            err,
	}
}

// Truncate drops every uncommitted overlay record with LSN > lsn.
func (s *ShardStaging) Truncate(lsn uint64) {
	s.tbl.Truncate(lsn)
}

// Bytes returns the current overlay memory usage in bytes.
func (s *ShardStaging) Bytes() int64 {
	return s.tbl.OverlayBytes()
}
