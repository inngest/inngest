package engine

import (
	"errors"
	"strings"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func init() {
	shard.RegisterErrorClassifier(ClassifyError)
}

// ClassifyError maps KV store and engine errors to their shard.ErrorClass.
func ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if errors.Is(err, ErrBadPayload) || errors.Is(err, errOverlayState) || isKVPebbleDecodeError(err) {
		return shard.ClassFatalStorage, true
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
// kvstore/engine/kvpebble (which imports this package, so sentinels cannot be
// imported directly without creating an import cycle).
func isKVPebbleDecodeError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "statestore/kvpebble: malformed ") ||
		strings.Contains(msg, "statestore/kvpebble: meta record without a value record") ||
		strings.Contains(msg, "statestore/kvpebble: invalid list item")
}

// ShardStaging keeps committed writes visible in the KV overlay until the
// engine applies them.
type ShardStaging struct {
	tbl                *Table
	eng                Engine
	maxOverlayBytes    int64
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
	return &ShardStaging{
		tbl:             tbl,
		eng:             eng,
		maxOverlayBytes: maxOverlayBytes,
	}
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
		if s.maxOverlayBytes < 0 {
			return true, nil
		}
		used := s.tbl.OverlayBytes()
		return cost <= s.maxOverlayBytes && used <= s.maxOverlayBytes-cost, nil
	}

	type batchOverlayItem struct {
		lsn  uint64
		cost int64
	}
	var (
		baseUsed    = s.tbl.OverlayBytes()
		budget      = s.maxOverlayBytes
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
			onePayload[0] = it.Payload
			cost, err := s.tbl.ReplicatedBatchOverlayCost(onePayload[:])
			if err != nil {
				return false, err
			}
			if budget >= 0 {
				if cost > budget || baseUsed > budget-cost || inBatchCost > budget-cost-baseUsed {
					return false, nil
				}
				inBatch = append(inBatch, batchOverlayItem{lsn: it.LSN, cost: cost})
				inBatchCost += cost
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
