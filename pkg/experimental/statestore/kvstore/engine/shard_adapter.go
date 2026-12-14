package engine

import (
	"errors"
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
	if errors.Is(err, ErrBadPayload) || errors.Is(err, errOverlayState) {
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

// ShardStaging adapts a KV Table and Engine to shard.Staging while preserving
// multi-LSN Pebble batching, same-key value coalescing, and mixed reset/truncate
// batch budget admission.
type ShardStaging struct {
	tbl                *Table
	eng                Engine
	maxOverlayBytes    int64
	persistedCommitLSN atomic.Uint64
}

var _ shard.Staging = (*ShardStaging)(nil)

// NewShardStaging returns a shard.Staging backed by tbl and eng.
//
// maxOverlayBytes controls pre-WAL budget admission in Admit:
//   - > 0: enforce maxOverlayBytes as the overlay byte ceiling.
//   - == 0: default to tbl.OverlayBudget().
//   - < 0: unbounded budget (Admit validates payloads without rejecting on size).
//
// If eng is nil, tbl's configured Engine is used.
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

// Admit validates every payload in items and verifies that admitting the batch
// stays within the configured overlay budget before WAL append.
//
// Mixed batches containing AdmitShardReset or AdmitShardTruncate simulate the
// sequential drop of earlier in-batch records above AnchorLSN so dropped
// records do not falsely exhaust the budget.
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
		// Truncate/Reset to 0 drops every pre-existing overlay record. For
		// anchorLSN > 0, retain baseUsed as a conservative upper bound so
		// post-WAL Add never exceeds budget unexpectedly.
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

// SetLastLSN monotonically raises the Table's last-seen LSN floor for
// non-engine WAL records (RecTermBarrier, RecShardReset).
func (s *ShardStaging) SetLastLSN(lsn uint64) {
	s.tbl.SetLastLSN(lsn)
}

// SetPersistedCommitLSN monotonically raises the persisted commit watermark
// observed by this Staging instance.
func (s *ShardStaging) SetPersistedCommitLSN(lsn uint64) {
	for {
		cur := s.persistedCommitLSN.Load()
		if lsn <= cur || s.persistedCommitLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

// MinNonTruncatableLSN returns the lowest LSN below which KV engine state
// cannot be truncated.
func (s *ShardStaging) MinNonTruncatableLSN() uint64 {
	return max(s.eng.AppliedLSN(), s.persistedCommitLSN.Load())
}

// AdvanceCommit raises the Table's in-memory commit point to at least lsn
// without disk I/O or engine Apply work.
func (s *ShardStaging) AdvanceCommit(lsn uint64) {
	s.tbl.AdvanceCommit(lsn)
}

// Apply drains committed overlay records up to min(upTo, committed) into the
// underlying KV Engine in bounded multi-LSN batches with same-key coalescing.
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
