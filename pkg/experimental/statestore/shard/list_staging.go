package shard

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const defaultListMaxOutcomes = 4096

// ListEntry is one staged WAL payload held in WAL LSN order by ListStaging.
// Primary-staged entries carry a valid RecordID (LSN > 0) so waiting callers
// receive outcomes matched strictly by (Term, LSN, StageGen). Replicated and
// replayed entries have a zero RecordID and do not allocate outcome entries.
type ListEntry struct {
	LSN       uint64
	ID        RecordID
	Payload   []byte
	Bytes     int64
	hasWaiter bool
}

type listOutcomeValue struct {
	value any
	err   error
}

// ListOutcome records the deterministic result of applying one staged entry.
type ListOutcome struct {
	ID    RecordID
	Value any
	Err   error
}

// ListApplyResult reports the outcome of one ListStagingConfig.ApplyBatch call.
type ListApplyResult struct {
	// AppliedThrough is the highest contiguous LSN completely applied. It must
	// not advance past a failed, stalled, or partially applied head entry.
	AppliedThrough uint64
	// Outcomes supplies per-record results for entries applied through
	// AppliedThrough, matched strictly by full RecordID{Term, LSN, StageGen}.
	Outcomes []ListOutcome
	// Partial reports that the next head entry is only partially applied and
	// must stay in the staging list across retries.
	Partial bool
	// PartialLSN pins MinNonTruncatableLSN while a partial head entry is in
	// progress.
	PartialLSN uint64
	// NeedPersistedCommit requests a WAL commit sync through this LSN before
	// retrying apply.
	NeedPersistedCommit uint64
	// Stalled requests a retry after a delay while leaving the head entry
	// staged.
	Stalled bool
	// Err is the apply error, if any. Any entry after AppliedThrough stays in
	// the list.
	Err error
}

// ListStagingConfig configures a ListStaging instance.
type ListStagingConfig struct {
	// MaxBytes limits total staged payload bytes checked by Admit.
	// Values <= 0 disable the byte limit.
	MaxBytes int64
	// MaxItems limits total staged entry count checked by Admit.
	// Values <= 0 disable the item count limit.
	MaxItems int
	// PressureBytes sets the byte threshold for HasPressure. When <= 0 and
	// MaxBytes > 0, defaults to 75% of MaxBytes (at least 1).
	PressureBytes int64
	// PressureItems sets the item threshold for HasPressure. When <= 0 and
	// MaxItems > 0, defaults to 75% of MaxItems (at least 1).
	PressureItems int
	// MaxOutcomes bounds the number of retained primary outcomes so abandoned
	// callers (e.g., canceled before taking their outcome) cannot leak memory.
	// Values <= 0 default to 4096.
	MaxOutcomes int
	// ApplyLimit caps the number of committed entries passed to ApplyBatch per
	// Apply call. Values <= 0 pass all committed entries through upTo.
	ApplyLimit int
	// EntryCost computes the byte budget charge for a payload of length n.
	// Defaults to int64(n) when nil.
	EntryCost func(payloadLen int) int64
	// Validate checks an engine WAL payload during Admit, AddStaged, and AddRecord.
	// called without locking ListStaging's internal mutex.
	Validate func(payload []byte) error
	// ApplyBatch applies a contiguous prefix of committed entries in LSN order.
	// called without locking ListStaging's internal mutex so the engine may
	// acquire higher-rank locks freely.
	ApplyBatch func(entries []ListEntry) ListApplyResult
	// ApplyMarker advances engine state across trailing non-engine WAL records
	// (such as RecTermBarrier) when no staged engine entries remain <= upTo.
	// called without locking ListStaging's internal mutex.
	ApplyMarker func(upTo uint64) error
	// OnAdvanceCommit is notified outside ListStaging's mutex when committedLSN
	// rises. Must remain non-blocking (runs under the replicator lock).
	OnAdvanceCommit func(committedLSN uint64)
	// OnTruncate is notified outside ListStaging's mutex after Truncate drops
	// uncommitted entries above afterLSN.
	OnTruncate func(afterLSN uint64)
	// OnReset is notified outside ListStaging's mutex after Reset(baseLSN).
	OnReset func(baseLSN uint64)
}

type listOutcomeNode struct {
	id    RecordID
	value any
	err   error
	prev  *listOutcomeNode
	next  *listOutcomeNode
}

// ListStaging is the runtime-owned Staging and OutcomeProvider implementation
// for engines that apply committed records in WAL order (such as idempotency
// and runs). It maintains a single FIFO list of staged records without a buffer
// pool, enforces byte and item budgets across mixed control/engine batches, and
// matches per-record caller outcomes strictly by full RecordID{Term, LSN, StageGen}.
type ListStaging struct {
	maxBytes              atomic.Int64
	maxItems              int
	explicitPressureBytes bool
	pressureBytes         int64
	pressureItems         int
	maxOutcomes           int
	applyLimit            int
	entryCost             func(int) int64
	validate              func([]byte) error
	applyBatch            func([]ListEntry) ListApplyResult
	applyMarker           func(uint64) error
	onAdvanceCommit       func(uint64)
	onTruncate            func(uint64)
	onReset               func(uint64)

	// mu is a strict leaf mutex: no callbacks or Runtime methods are invoked
	// while mu is held.
	mu           sync.Mutex
	entries      []ListEntry
	applyScratch []ListEntry
	head         int
	bytes        int64
	committedLSN uint64
	appliedLSN   uint64
	persistedLSN uint64
	lastLSN      uint64
	partialLSN   uint64
	gen          uint64

	waiterOutcomes map[RecordID]listOutcomeValue
	outcomes       map[RecordID]*listOutcomeNode
	outcomeHead    *listOutcomeNode
	outcomeTail    *listOutcomeNode

	// bytesSnap is a copy of bytes that Bytes reads without mu.  every engine
	// write calls Bytes, and a shared mutex there makes parallel writes to
	// different runs wait for each other.
	bytesSnap atomic.Int64
}

var (
	_ Staging         = (*ListStaging)(nil)
	_ OutcomeProvider = (*ListStaging)(nil)
)

// NewListStaging creates a ListStaging with the supplied configuration.
func NewListStaging(cfg ListStagingConfig) *ListStaging {
	maxOutcomes := cfg.MaxOutcomes
	if maxOutcomes <= 0 {
		maxOutcomes = defaultListMaxOutcomes
	}
	maxBytes := cfg.MaxBytes
	if maxBytes < 0 {
		maxBytes = 0
	}
	explicitPressureBytes := cfg.PressureBytes > 0
	pressureBytes := cfg.PressureBytes
	if pressureBytes <= 0 && maxBytes > 0 {
		pressureBytes = max(1, (maxBytes*3)/4)
	}
	pressureItems := cfg.PressureItems
	if pressureItems <= 0 && cfg.MaxItems > 0 {
		pressureItems = max(1, (cfg.MaxItems*3)/4)
	}
	s := &ListStaging{
		maxItems:              cfg.MaxItems,
		explicitPressureBytes: explicitPressureBytes,
		pressureBytes:         pressureBytes,
		pressureItems:         pressureItems,
		maxOutcomes:           maxOutcomes,
		applyLimit:            cfg.ApplyLimit,
		entryCost:             cfg.EntryCost,
		validate:              cfg.Validate,
		applyBatch:            cfg.ApplyBatch,
		applyMarker:           cfg.ApplyMarker,
		onAdvanceCommit:       cfg.OnAdvanceCommit,
		onTruncate:            cfg.OnTruncate,
		onReset:               cfg.OnReset,
		waiterOutcomes:        make(map[RecordID]listOutcomeValue),
		outcomes:              make(map[RecordID]*listOutcomeNode),
	}
	s.maxBytes.Store(maxBytes)
	return s
}

// SetMaxBytes dynamically updates the staged payload byte cap enforced by
// Admit. Values <= 0 disable the byte cap (clamped to 0). If PressureBytes was
// not explicitly configured, the byte pressure threshold is adjusted to 75% of
// the new cap.
func (s *ListStaging) SetMaxBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	s.mu.Lock()
	s.maxBytes.Store(maxBytes)
	if !s.explicitPressureBytes {
		if maxBytes > 0 {
			s.pressureBytes = max(1, (maxBytes*3)/4)
		} else {
			s.pressureBytes = 0
		}
	}
	s.mu.Unlock()
}

// MaxBytes returns the current staged payload byte cap (0 = unbounded).
func (s *ListStaging) MaxBytes() int64 {
	return s.maxBytes.Load()
}

func (s *ListStaging) costOf(payloadLen int) int64 {
	if s.entryCost != nil {
		if c := s.entryCost(payloadLen); c >= 0 {
			return c
		}
		return 0
	}
	return int64(payloadLen)
}

func (s *ListStaging) activeLenLocked() int {
	return len(s.entries) - s.head
}

func (s *ListStaging) minNonTruncatableLocked() uint64 {
	return max(s.appliedLSN, s.persistedLSN, s.partialLSN)
}

// Admit checks whether items fit within the byte and item budgets in WAL order.
// Mid-batch shard resets and truncations reclaim earlier entries' cost before
// evaluating subsequent records. Malformed payloads return a non-nil error;
// budget exhaustion returns (false, nil) so the caller can retry.
func (s *ListStaging) Admit(items []AdmitItem) (bool, error) {
	if len(items) == 0 {
		return true, nil
	}

	// Validate payloads before taking mu so Validate never runs under lock.
	for i := range items {
		it := &items[i]
		switch it.Kind {
		case AdmitTermBarrier:
			if len(it.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
					return false, err
				}
			}
		case AdmitEngineRecord:
			if s.validate != nil {
				if err := s.validate(it.Payload); err != nil {
					return false, err
				}
			}
		}
	}

	maxBytes := s.maxBytes.Load()
	if maxBytes <= 0 && s.maxItems <= 0 {
		return true, nil
	}

	type simEntry struct {
		lsn  uint64
		cost int64
	}

	s.mu.Lock()
	maxBytes = s.maxBytes.Load()
	if maxBytes <= 0 && s.maxItems <= 0 {
		s.mu.Unlock()
		return true, nil
	}
	active := s.entries[s.head:]
	simEntries := make([]simEntry, len(active))
	for i, e := range active {
		simEntries[i] = simEntry{lsn: e.LSN, cost: e.Bytes}
	}
	simBytes := s.bytes
	appliedLSN := s.appliedLSN
	truncFloor := max(s.minNonTruncatableLocked(), s.committedLSN)
	s.mu.Unlock()

	for i := range items {
		it := &items[i]
		switch it.Kind {
		case AdmitShardReset:
			if it.AnchorLSN == 0 {
				simEntries = simEntries[:0]
				simBytes = 0
				appliedLSN = 0
				truncFloor = 0
			} else {
				kept := simEntries[:0]
				var nextBytes int64
				for _, se := range simEntries {
					if se.lsn <= it.AnchorLSN {
						kept = append(kept, se)
						nextBytes += se.cost
					}
				}
				simEntries = kept
				simBytes = nextBytes
				if appliedLSN > it.AnchorLSN {
					appliedLSN = it.AnchorLSN
				}
				if truncFloor > it.AnchorLSN {
					truncFloor = it.AnchorLSN
				}
			}
		case AdmitShardTruncate:
			effective := max(it.AnchorLSN, truncFloor)
			kept := simEntries[:0]
			var nextBytes int64
			for _, se := range simEntries {
				if se.lsn <= effective {
					kept = append(kept, se)
					nextBytes += se.cost
				}
			}
			simEntries = kept
			simBytes = nextBytes
		case AdmitTermBarrier:
			// Control records do not consume staging budget.
		case AdmitEngineRecord:
			if it.LSN > 0 && it.LSN <= appliedLSN {
				// Already covered by applied state; appendEntry skips duplicates
				// without charging staging budget.
				continue
			}
			cost := s.costOf(len(it.Payload))
			if maxBytes > 0 && (cost > maxBytes || simBytes > maxBytes-cost) {
				return false, nil
			}
			if s.maxItems > 0 && len(simEntries)+1 > s.maxItems {
				return false, nil
			}
			simEntries = append(simEntries, simEntry{lsn: it.LSN, cost: cost})
			simBytes += cost
		}
	}
	return true, nil
}

// Add stages a replicated or replayed WAL record at lsn with no waiting caller.
// Budget enforcement belongs in Admit because Add records are already in the WAL.
// Add does not call Validate.  Admit checked a replicated record before its WAL
// append, and ApplyBatch decodes the payload again and returns a bad payload
// as an apply error.
func (s *ListStaging) Add(lsn uint64, payload []byte) error {
	return s.appendEntry(lsn, RecordID{}, payload, true, false)
}

// AddStaged stages a primary WAL record identified by full RecordID{Term, LSN, StageGen}.
// Outcomes recorded for this entry via CompleteThrough are matched strictly by id.
func (s *ListStaging) AddStaged(id RecordID, payload []byte) error {
	if !id.Valid() {
		return fmt.Errorf("statestore/shard: ListStaging.AddStaged requires valid RecordID (LSN > 0)")
	}
	if s.validate != nil {
		if err := s.validate(payload); err != nil {
			return err
		}
	}
	return s.appendEntry(id.LSN, id, payload, true, false)
}

// AddStagedWithWaiter stages a primary WAL record with an active live waiter.
// Unlike unpinned AddStaged entries, its outcome is NEVER evicted by MaxOutcomes
// while the waiter is active and is removed immediately by TakeOutcome or
// ReleaseOutcome (even if ReleaseOutcome runs before Apply).
func (s *ListStaging) AddStagedWithWaiter(id RecordID, payload []byte) error {
	if !id.Valid() {
		return fmt.Errorf("statestore/shard: ListStaging.AddStagedWithWaiter requires valid RecordID (LSN > 0)")
	}
	if s.validate != nil {
		if err := s.validate(payload); err != nil {
			return err
		}
	}
	return s.appendEntry(id.LSN, id, payload, true, true)
}

// AddStagedOwnedWithWaiter is like AddStagedWithWaiter except the caller
// transfers ownership of an already-validated, immutable payload slice so
// ListStaging avoids an extra bytes.Clone allocation on the primary write path.
func (s *ListStaging) AddStagedOwnedWithWaiter(id RecordID, payload []byte) error {
	if !id.Valid() {
		return fmt.Errorf("statestore/shard: ListStaging.AddStagedOwnedWithWaiter requires valid RecordID (LSN > 0)")
	}
	return s.appendEntry(id.LSN, id, payload, false, true)
}

// AddRecord stages rec associated with id. When id is valid its LSN must match
// rec.LSN (or rec.LSN may be 0, in which case id.LSN is used). When id is zero
// the record is staged without a waiting caller.
func (s *ListStaging) AddRecord(rec wal.Record, id RecordID) error {
	lsn := rec.LSN
	if id.Valid() {
		if lsn == 0 {
			lsn = id.LSN
		} else if lsn != id.LSN {
			return fmt.Errorf("statestore/shard: ListStaging.AddRecord LSN mismatch: rec=%d id=%d", lsn, id.LSN)
		}
	}
	if s.validate != nil {
		if err := s.validate(rec.Payload); err != nil {
			return err
		}
	}
	return s.appendEntry(lsn, id, rec.Payload, true, false)
}

func (s *ListStaging) appendEntry(lsn uint64, id RecordID, payload []byte, clonePayload bool, hasWaiter bool) error {
	if lsn == 0 {
		return fmt.Errorf("statestore/shard: ListStaging requires non-zero LSN")
	}
	stored := payload
	if clonePayload {
		stored = bytes.Clone(payload)
	}
	cost := s.costOf(len(stored))

	s.mu.Lock()
	defer s.mu.Unlock()

	if lsn > s.lastLSN {
		s.lastLSN = lsn
	}
	if lsn <= s.appliedLSN {
		if id.Valid() {
			err := fmt.Errorf("statestore/shard: ListStaging primary staged record %s <= appliedLSN %d: %w",
				id, s.appliedLSN, wal.ErrNonMonotonicLSN)
			if InvariantsEnabled {
				panic(err)
			}
			return err
		}
		// Replicated/replayed record is already covered by applied state (e.g., duplicate replay).
		return nil
	}
	if n := len(s.entries); n > s.head {
		if tailLSN := s.entries[n-1].LSN; lsn <= tailLSN {
			return fmt.Errorf("statestore/shard: ListStaging non-monotonic LSN %d <= %d: %w",
				lsn, tailLSN, wal.ErrNonMonotonicLSN)
		}
	}
	s.entries = append(s.entries, ListEntry{
		LSN:       lsn,
		ID:        id,
		Payload:   stored,
		Bytes:     cost,
		hasWaiter: hasWaiter,
	})
	s.bytes += cost
	s.bytesSnap.Store(s.bytes)
	return nil
}

// SetLastLSN raises the highest known WAL LSN (including non-engine control
// records such as RecTermBarrier).
func (s *ListStaging) SetLastLSN(lsn uint64) {
	s.mu.Lock()
	if lsn > s.lastLSN {
		s.lastLSN = lsn
	}
	s.mu.Unlock()
}

// SetPersistedCommitLSN raises the persisted commit floor tracked by staging.
func (s *ListStaging) SetPersistedCommitLSN(lsn uint64) {
	s.mu.Lock()
	if lsn > s.persistedLSN {
		s.persistedLSN = lsn
	}
	s.mu.Unlock()
}

// MinNonTruncatableLSN returns the highest LSN that truncation cannot undo
// (applied records, persisted commits, and any partial apply head).
func (s *ListStaging) MinNonTruncatableLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.minNonTruncatableLocked()
}

// AdvanceCommit publishes a higher commit watermark without blocking or I/O.
func (s *ListStaging) AdvanceCommit(lsn uint64) {
	s.mu.Lock()
	raised := false
	if lsn > s.committedLSN {
		s.committedLSN = lsn
		raised = true
	}
	cb := s.onAdvanceCommit
	cur := s.committedLSN
	s.mu.Unlock()

	if raised && cb != nil {
		cb(cur)
	}
}

// PeekCommitted returns a snapshot of staged committed entries in WAL LSN order
// up to min(upTo, CommittedLSN()). Entries remain in the list until
// CompleteThrough pops them.
func (s *ListStaging) PeekCommitted(upTo uint64) []ListEntry {
	return s.PeekCommittedBounded(upTo, 0, 0)
}

// PeekCommittedBounded returns a snapshot of staged committed entries in WAL
// LSN order up to min(upTo, CommittedLSN()), stopping once maxItems or maxBytes
// would be exceeded (always returning at least the head entry when one is
// committed so a single large entry can still make progress).
func (s *ListStaging) PeekCommittedBounded(upTo uint64, maxItems int, maxBytes int64) []ListEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peekCommittedLocked(upTo, maxItems, maxBytes)
}

func (s *ListStaging) peekCommittedLocked(upTo uint64, maxItems int, maxBytes int64) []ListEntry {
	limit := min(upTo, s.committedLSN)
	return s.peekUpToLocked(nil, limit, maxItems, maxBytes)
}

func (s *ListStaging) peekUpToLocked(dst []ListEntry, limit uint64, maxItems int, maxBytes int64) []ListEntry {
	if limit == 0 || s.head >= len(s.entries) {
		return dst[:0]
	}
	active := s.entries[s.head:]
	count := 0
	var totalBytes int64
	for count < len(active) {
		e := active[count]
		if e.LSN > limit {
			break
		}
		if maxItems > 0 && count >= maxItems {
			break
		}
		if maxBytes > 0 && count > 0 && totalBytes+e.Bytes > maxBytes {
			break
		}
		totalBytes += e.Bytes
		count++
	}
	if count == 0 {
		return dst[:0]
	}
	if cap(dst) >= count {
		out := dst[:count]
		copy(out, active[:count])
		return out
	}
	out := make([]ListEntry, count)
	copy(out, active[:count])
	return out
}

// CompleteThrough advances AppliedLSN through appliedLSN, records outcomes for
// completed primary-staged entries matched strictly by full RecordID, pops
// applied entries from the list, and reduces byte usage.
func (s *ListStaging) CompleteThrough(appliedLSN uint64, outcomes []ListOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completeThroughLocked(appliedLSN, outcomes)
}

func (s *ListStaging) completeThroughLocked(appliedLSN uint64, outcomes []ListOutcome) {
	var outByID map[RecordID]ListOutcome
	if len(outcomes) > 8 {
		outByID = make(map[RecordID]ListOutcome, len(outcomes))
		for _, o := range outcomes {
			if o.ID.Valid() {
				outByID[o.ID] = o
			}
		}
	}

	popped := 0
	active := s.entries[s.head:]
	for popped < len(active) && active[popped].LSN <= appliedLSN {
		e := active[popped]
		if e.ID.Valid() {
			var val any
			var err error
			if outByID != nil {
				if o, ok := outByID[e.ID]; ok {
					val = o.Value
					err = o.Err
				}
			} else if len(outcomes) > 0 {
				for i := range outcomes {
					if outcomes[i].ID == e.ID {
						val = outcomes[i].Value
						err = outcomes[i].Err
						break
					}
				}
			}
			if e.hasWaiter {
				s.waiterOutcomes[e.ID] = listOutcomeValue{value: val, err: err}
			} else {
				s.putOutcomeLocked(e.ID, val, err)
			}
		}
		s.bytes -= e.Bytes
		if s.bytes < 0 {
			s.bytes = 0
		}
		s.bytesSnap.Store(s.bytes)
		popped++
	}

	if popped > 0 {
		clear(s.entries[s.head : s.head+popped])
		s.head += popped
		s.compactEntriesLocked()
	}

	if s.partialLSN > 0 && s.partialLSN <= appliedLSN {
		s.partialLSN = 0
	}
	if appliedLSN > s.appliedLSN {
		s.appliedLSN = appliedLSN
	}
}

func (s *ListStaging) compactEntriesLocked() {
	if s.head >= len(s.entries) {
		if cap(s.entries) > 1024 {
			s.entries = nil
		} else {
			s.entries = s.entries[:0]
		}
		s.head = 0
		return
	}
	if s.head >= 64 && s.head*2 >= len(s.entries) {
		rem := copy(s.entries, s.entries[s.head:])
		clear(s.entries[rem:])
		s.entries = s.entries[:rem]
		s.head = 0
	}
}

// RetryHead records a non-popping retry result for the current head entry so
// the next Apply pass retries the exact same head record.
func (s *ListStaging) RetryHead(err error, stalled bool, needPersisted uint64) ApplyResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ApplyResult{
		AppliedThrough:      s.appliedLSN,
		NeedPersistedCommit: needPersisted,
		Stalled:             stalled,
		Err:                 err,
	}
}

// Apply processes committed staged entries through min(upTo, CommittedLSN())
// using ListStagingConfig.ApplyBatch. It releases ListStaging's mutex before
// invoking engine callbacks and never pops a failed, stalled, or partial head
// entry.
func (s *ListStaging) Apply(upTo uint64) ApplyResult {
	s.mu.Lock()
	limit := min(upTo, s.committedLSN)
	if limit == 0 {
		res := ApplyResult{AppliedThrough: s.appliedLSN}
		s.mu.Unlock()
		return res
	}
	snapGen := s.gen
	scratch := s.applyScratch
	s.applyScratch = nil
	batch := s.peekUpToLocked(scratch[:0], limit, s.applyLimit, 0)
	curApplied := s.appliedLSN
	markerTarget := min(limit, s.lastLSN)
	if s.partialLSN > 0 && markerTarget >= s.partialLSN {
		markerTarget = s.partialLSN - 1
	}
	s.mu.Unlock()

	if len(batch) == 0 {
		if cap(batch) > 0 && cap(batch) <= 1024 {
			s.mu.Lock()
			if s.applyScratch == nil {
				s.applyScratch = batch[:0]
			}
			s.mu.Unlock()
		}
		// Advance past trailing committed non-engine WAL records (e.g., RecTermBarrier).
		if markerTarget > curApplied {
			if s.applyMarker != nil {
				if err := s.applyMarker(markerTarget); err != nil {
					return s.RetryHead(err, false, 0)
				}
			}
			s.mu.Lock()
			if s.gen == snapGen && markerTarget > s.appliedLSN {
				s.appliedLSN = markerTarget
			}
			res := ApplyResult{AppliedThrough: s.appliedLSN}
			s.mu.Unlock()
			return res
		}
		return ApplyResult{AppliedThrough: curApplied}
	}

	if s.applyBatch == nil {
		clear(batch)
		if cap(batch) <= 1024 {
			s.mu.Lock()
			if s.applyScratch == nil {
				s.applyScratch = batch[:0]
			}
			s.mu.Unlock()
		}
		return ApplyResult{AppliedThrough: curApplied}
	}

	res := s.applyBatch(batch)

	s.mu.Lock()
	defer func() {
		clear(batch)
		if cap(batch) <= 1024 && s.applyScratch == nil {
			s.applyScratch = batch[:0]
		}
		s.mu.Unlock()
	}()

	// Discard stale callback output if Truncate or Reset intervened while unlocked.
	if s.gen != snapGen {
		return ApplyResult{AppliedThrough: s.appliedLSN}
	}

	// Never advance AppliedThrough beyond the batch's last LSN or limit.
	maxBatchLSN := batch[len(batch)-1].LSN
	appliedThrough := min(res.AppliedThrough, maxBatchLSN, limit)

	// If a head error/stall/partial occurred without applying past the previous
	// appliedLSN, keep the head entry in the list untouched.
	if appliedThrough > s.appliedLSN {
		s.completeThroughLocked(appliedThrough, res.Outcomes)
	}

	if res.Partial {
		if res.PartialLSN > 0 {
			s.partialLSN = res.PartialLSN
		} else if s.head < len(s.entries) {
			s.partialLSN = s.entries[s.head].LSN
		}
	} else if s.partialLSN > 0 && s.partialLSN <= s.appliedLSN {
		s.partialLSN = 0
	}

	return ApplyResult{
		AppliedThrough:      s.appliedLSN,
		Partial:             res.Partial,
		NeedPersistedCommit: res.NeedPersistedCommit,
		Stalled:             res.Stalled,
		Err:                 res.Err,
	}
}

// Truncate drops staged entries with LSN > afterLSN, reduces byte usage, and
// clears any outcomes for truncated LSNs. When afterLSN == 0, Truncate performs
// a full reset to LSN 0 (used by WipeForInstall and empty recovery resets). For
// afterLSN > 0, applied, persisted, and partial-apply entries
// (MinNonTruncatableLSN) are never dropped, while volatile unapplied/unpersisted
// commits above effective are dropped and committedLSN is clamped to effective
// so RollbackOverlayOrCatchup can roll back volatile commits cleanly.
func (s *ListStaging) Truncate(afterLSN uint64) {
	s.mu.Lock()
	if afterLSN == 0 {
		s.resetLocked(0)
		cb := s.onTruncate
		s.mu.Unlock()
		if cb != nil {
			cb(0)
		}
		return
	}

	effective := max(afterLSN, s.minNonTruncatableLocked())
	if s.committedLSN > effective {
		s.committedLSN = effective
	}
	active := s.entries[s.head:]
	keepCount := 0
	var keptBytes int64
	for keepCount < len(active) && active[keepCount].LSN <= effective {
		keptBytes += active[keepCount].Bytes
		keepCount++
	}
	if keepCount < len(active) {
		clear(active[keepCount:])
		s.entries = s.entries[:s.head+keepCount]
	}
	s.bytes = keptBytes
	s.bytesSnap.Store(s.bytes)
	s.compactEntriesLocked()

	if s.lastLSN > effective {
		s.lastLSN = effective
	}
	s.dropOutcomesAboveLocked(effective)
	s.gen++
	cb := s.onTruncate
	s.mu.Unlock()

	if cb != nil {
		cb(effective)
	}
}

// Reset clears all staged entries and outcomes and sets all LSN watermarks to
// baseLSN (used when installing or recovering a snapshot at baseLSN).
func (s *ListStaging) Reset(baseLSN uint64) {
	s.mu.Lock()
	s.resetLocked(baseLSN)
	cb := s.onReset
	s.mu.Unlock()

	if cb != nil {
		cb(baseLSN)
	}
}

func (s *ListStaging) resetLocked(baseLSN uint64) {
	clear(s.entries)
	s.entries = nil
	s.head = 0
	s.bytes = 0
	s.bytesSnap.Store(0)
	s.committedLSN = baseLSN
	s.appliedLSN = baseLSN
	s.persistedLSN = baseLSN
	s.lastLSN = baseLSN
	s.partialLSN = 0
	clear(s.waiterOutcomes)
	clear(s.outcomes)
	s.outcomeHead = nil
	s.outcomeTail = nil
	s.gen++
}

// OutcomeFor implements OutcomeProvider. It matches strictly by full
// RecordID{Term, LSN, StageGen} and does not consume the outcome so callers
// may subsequently read the rich value via OutcomeValueFor or TakeOutcome.
func (s *ListStaging) OutcomeFor(id RecordID) (delivered bool, err error) {
	if !id.Valid() {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if out, ok := s.waiterOutcomes[id]; ok {
		return true, out.err
	}
	node, ok := s.outcomes[id]
	if !ok {
		return false, nil
	}
	return true, node.err
}

// OutcomeValueFor returns the stored value and error for exact id without
// removing it.
func (s *ListStaging) OutcomeValueFor(id RecordID) (val any, err error, delivered bool) {
	if !id.Valid() {
		return nil, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if out, ok := s.waiterOutcomes[id]; ok {
		return out.value, out.err, true
	}
	node, ok := s.outcomes[id]
	if !ok {
		return nil, nil, false
	}
	return node.value, node.err, true
}

// TakeOutcome returns and removes the stored outcome for exact id.
func (s *ListStaging) TakeOutcome(id RecordID) (val any, err error, delivered bool) {
	if !id.Valid() {
		return nil, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if out, ok := s.waiterOutcomes[id]; ok {
		delete(s.waiterOutcomes, id)
		return out.value, out.err, true
	}
	node, ok := s.outcomes[id]
	if !ok {
		return nil, nil, false
	}
	val, err = node.value, node.err
	s.unlinkOutcomeLocked(node)
	delete(s.outcomes, id)
	return val, err, true
}

// ReleaseOutcome removes any stored outcome for exact id (e.g., in a caller's
// defer when returning early on context cancellation). If the entry is still
// queued in ListStaging awaiting Apply, it also detaches the waiter so
// CompleteThrough will not retain an abandoned outcome for it.
func (s *ListStaging) ReleaseOutcome(id RecordID) {
	if !id.Valid() {
		return
	}
	s.mu.Lock()
	if _, ok := s.waiterOutcomes[id]; ok {
		delete(s.waiterOutcomes, id)
		s.mu.Unlock()
		return
	}
	if node, ok := s.outcomes[id]; ok {
		s.unlinkOutcomeLocked(node)
		delete(s.outcomes, id)
		s.mu.Unlock()
		return
	}
	active := s.entries[s.head:]
	if idx := binarySearchListEntryLSN(active, id.LSN); idx >= 0 && active[idx].ID == id {
		active[idx].hasWaiter = false
		active[idx].ID = RecordID{}
	}
	s.mu.Unlock()
}

func binarySearchListEntryLSN(entries []ListEntry, lsn uint64) int {
	lo, hi := 0, len(entries)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if entries[mid].LSN < lsn {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(entries) && entries[lo].LSN == lsn {
		return lo
	}
	return -1
}

func (s *ListStaging) putOutcomeLocked(id RecordID, val any, err error) {
	if existing, ok := s.outcomes[id]; ok {
		existing.value = val
		existing.err = err
		return
	}
	node := &listOutcomeNode{
		id:    id,
		value: val,
		err:   err,
	}
	if s.outcomeTail == nil {
		s.outcomeHead = node
		s.outcomeTail = node
	} else {
		node.prev = s.outcomeTail
		s.outcomeTail.next = node
		s.outcomeTail = node
	}
	s.outcomes[id] = node

	for len(s.outcomes) > s.maxOutcomes && s.outcomeHead != nil {
		oldest := s.outcomeHead
		s.unlinkOutcomeLocked(oldest)
		delete(s.outcomes, oldest.id)
	}
}

func (s *ListStaging) unlinkOutcomeLocked(node *listOutcomeNode) {
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		s.outcomeHead = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		s.outcomeTail = node.prev
	}
	node.prev = nil
	node.next = nil
}

func (s *ListStaging) dropOutcomesAboveLocked(lsn uint64) {
	for id := range s.waiterOutcomes {
		if id.LSN > lsn {
			delete(s.waiterOutcomes, id)
		}
	}
	for node := s.outcomeHead; node != nil; {
		next := node.next
		if node.id.LSN > lsn {
			s.unlinkOutcomeLocked(node)
			delete(s.outcomes, node.id)
		}
		node = next
	}
}

// Bytes returns the current staged payload memory usage in bytes.
func (s *ListStaging) Bytes() int64 {
	return s.bytesSnap.Load()
}

// Len returns the number of staged entries currently queued in the list.
func (s *ListStaging) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLenLocked()
}

// CommittedLSN returns the highest committed LSN published to ListStaging.
func (s *ListStaging) CommittedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committedLSN
}

// AppliedLSN returns the highest LSN completely applied through CompleteThrough.
func (s *ListStaging) AppliedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appliedLSN
}

// LastLSN returns the highest WAL LSN observed by ListStaging.
func (s *ListStaging) LastLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastLSN
}

// PersistedCommitLSN returns the highest persisted commit LSN published to ListStaging.
func (s *ListStaging) PersistedCommitLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persistedLSN
}

// OutcomeCount returns the number of primary outcomes currently retained.
func (s *ListStaging) OutcomeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.waiterOutcomes) + len(s.outcomes)
}

// PendingEntries returns a shallow copy of the currently queued ListEntry
// headers in LSN order. Payloads are immutable once staged.
func (s *ListStaging) PendingEntries() []ListEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.head >= len(s.entries) {
		return nil
	}
	out := make([]ListEntry, len(s.entries)-s.head)
	copy(out, s.entries[s.head:])
	return out
}

// HasPressure reports whether staged bytes or staged item count have reached
// the configured pressure threshold.
func (s *ListStaging) HasPressure() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pressureBytes > 0 && s.bytes >= s.pressureBytes {
		return true
	}
	if s.pressureItems > 0 && s.activeLenLocked() >= s.pressureItems {
		return true
	}
	return false
}
