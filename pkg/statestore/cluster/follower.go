package cluster

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// followerStore is the minimal replication apply interface shared by
// *engine.Engine and *IdemStore.
type followerStore interface {
	ApplyReplicated(recs []wal.Record) error
	WALState() (term, durableLSN, stagedLSN, prefixHash uint64)
	CommittedLSN() uint64
}

const followerHistoryLimit = 4096

type appliedMeta struct {
	term       uint64
	prefixHash uint64
}

// Follower handles inbound ReplBatchMsg frames on a follower replica, enforcing
// shard, term, LSN contiguity, and rolling PrefixHash integrity before applying
// mutations to the local shard store.
type Follower struct {
	shardID uint32
	clock   sys.Clock
	store   followerStore

	mu            sync.Mutex
	wal           *wal.WAL
	epoch         uint64
	term          uint64
	lastTerm      uint64
	durableLSN    uint64
	appliedLSN    uint64
	prefixHash    uint64
	needsCatchup  bool
	applyDiverged bool
	applyLat      *latencyWindow
	recentHistory map[uint64]appliedMeta
	historyRing   []uint64
	historyNext   int
}

// NewFollower creates a Follower receiver bound to store and clock.
func NewFollower(shardID uint32, store followerStore, clock sys.Clock) *Follower {
	if clock == nil {
		clock = sys.NewRealClock()
	}
	f := &Follower{
		shardID:       shardID,
		clock:         clock,
		store:         store,
		applyLat:      newLatencyWindow(defaultLatencyWindowDuration),
		recentHistory: make(map[uint64]appliedMeta),
	}
	f.SyncFromStore()
	return f
}

// SetWAL attaches the shard's WAL so overlapping replication batches older than
// the in-memory history ring can still be verified against durable WAL records.
func (f *Follower) SetWAL(w *wal.WAL) {
	f.mu.Lock()
	f.wal = w
	f.mu.Unlock()
}

func (f *Follower) recordAppliedLocked(lsn, term, prefixHash uint64) {
	if lsn == 0 {
		return
	}
	if f.recentHistory == nil {
		f.recentHistory = make(map[uint64]appliedMeta)
	}
	if _, exists := f.recentHistory[lsn]; !exists {
		if len(f.historyRing) < followerHistoryLimit {
			f.historyRing = append(f.historyRing, lsn)
		} else {
			evict := f.historyRing[f.historyNext]
			delete(f.recentHistory, evict)
			f.historyRing[f.historyNext] = lsn
			f.historyNext++
			if f.historyNext >= len(f.historyRing) {
				f.historyNext = 0
			}
		}
	}
	f.recentHistory[lsn] = appliedMeta{term: term, prefixHash: prefixHash}
}

func (f *Follower) resetHistoryLocked() {
	clear(f.recentHistory)
	f.historyRing = f.historyRing[:0]
	f.historyNext = 0
	if f.appliedLSN > 0 {
		f.recordAppliedLocked(f.appliedLSN, f.lastTerm, f.prefixHash)
	}
}

func (f *Follower) verifyOverlapRecordLocked(rec wal.Record, anchorVerified bool) (bool, string) {
	if rec.ShardID != f.shardID {
		return false, fmt.Sprintf("overlap record shard mismatch: %d != %d", rec.ShardID, f.shardID)
	}
	if rec.LSN == f.appliedLSN {
		if f.lastTerm != 0 && rec.Term != f.lastTerm {
			return false, fmt.Sprintf("overlap term mismatch at lsn %d: got %d, local %d", rec.LSN, rec.Term, f.lastTerm)
		}
		if rec.PrefixHash != 0 && f.prefixHash != 0 && rec.PrefixHash != f.prefixHash {
			return false, fmt.Sprintf("overlap prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", rec.LSN, rec.PrefixHash, f.prefixHash)
		}
		return true, ""
	}
	if hist, ok := f.recentHistory[rec.LSN]; ok {
		if hist.term != 0 && rec.Term != hist.term {
			return false, fmt.Sprintf("overlap term mismatch at lsn %d: got %d, local %d", rec.LSN, rec.Term, hist.term)
		}
		if rec.PrefixHash != 0 && hist.prefixHash != 0 && rec.PrefixHash != hist.prefixHash {
			return false, fmt.Sprintf("overlap prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", rec.LSN, rec.PrefixHash, hist.prefixHash)
		}
		return true, ""
	}
	if rec.Term > f.lastTerm {
		return false, fmt.Sprintf("overlap term %d exceeds local last term %d at lsn %d", rec.Term, f.lastTerm, rec.LSN)
	}
	if f.wal != nil {
		found := false
		var walRec wal.Record
		err := f.wal.ReplayShardRange(f.shardID, rec.LSN, rec.LSN, func(r wal.Record) error {
			if r.LSN == rec.LSN {
				walRec = r
				found = true
			}
			return nil
		})
		if err == nil && found {
			if walRec.Term != rec.Term {
				return false, fmt.Sprintf("overlap wal term mismatch at lsn %d: got %d, local %d", rec.LSN, rec.Term, walRec.Term)
			}
			if rec.PrefixHash != 0 && walRec.PrefixHash != 0 && rec.PrefixHash != walRec.PrefixHash {
				return false, fmt.Sprintf("overlap wal prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", rec.LSN, rec.PrefixHash, walRec.PrefixHash)
			}
			return true, ""
		}
	}
	if anchorVerified {
		return true, ""
	}
	return false, fmt.Sprintf("unable to verify overlapping record at lsn %d against local history", rec.LSN)
}

// SyncFromStore refreshes cached WAL watermarks from the backing store (for
// example after startup recovery, RebuildFromWAL, or ResetFromColdSnapshot).
func (f *Follower) SyncFromStore() {
	if f.store == nil {
		return
	}
	term, durableLSN, stagedLSN, prefixHash := f.store.WALState()
	applied := max(durableLSN, stagedLSN)
	f.mu.Lock()
	f.lastTerm = term
	if term > f.term {
		f.term = term
	}
	f.durableLSN = durableLSN
	f.appliedLSN = applied
	if stagedLSN == durableLSN {
		f.prefixHash = prefixHash
	} else {
		f.prefixHash = 0
	}
	f.needsCatchup = false
	f.applyDiverged = false
	f.resetHistoryLocked()
	f.mu.Unlock()
}

// UpdateMembership updates the follower's expected routing table epoch and term.
func (f *Follower) UpdateMembership(epoch, term uint64) {
	f.mu.Lock()
	if epoch > f.epoch {
		f.epoch = epoch
	}
	if term > f.term {
		f.term = term
	}
	f.mu.Unlock()
}

// State returns the follower's latest tracked (lastTerm, durableLSN,
// appliedLSN, prefixHash).
func (f *Follower) State() (lastTerm, durableLSN, appliedLSN, prefixHash uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastTerm, f.durableLSN, f.appliedLSN, f.prefixHash
}

// NeedsCatchup reports whether the follower latched a gap or divergence
// requiring catchup.
func (f *Follower) NeedsCatchup() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.needsCatchup || f.applyDiverged
}

// SetNeedsCatchup explicitly sets or clears the follower's catchup-required
// latch. When set to true, inbound replication batches are also rejected until
// state is rebuilt or caught up.
func (f *Follower) SetNeedsCatchup(v bool) {
	f.mu.Lock()
	f.needsCatchup = v
	f.applyDiverged = v
	f.mu.Unlock()
}

// ApplyP99US returns the follower's recent P99 local apply latency in
// microseconds.
func (f *Follower) ApplyP99US() uint64 {
	nowMono := f.clock.MonoNow()
	f.mu.Lock()
	p99, _ := f.applyLat.p99(nowMono)
	f.mu.Unlock()
	return p99
}

// HandleBatch validates and applies one ReplBatchMsg, returning a structured
// ReplAckMsg.
func (f *Follower) HandleBatch(batch ReplBatchMsg) ReplAckMsg {
	f.mu.Lock()
	defer f.mu.Unlock()

	if batch.ShardID != f.shardID {
		return ReplAckMsg{
			ShardID:    f.shardID,
			Epoch:      f.epoch,
			Term:       f.term,
			OK:         false,
			LastTerm:   f.lastTerm,
			DurableLSN: f.durableLSN,
			AppliedLSN: f.appliedLSN,
			PrefixHash: f.prefixHash,
			ErrMsg:     fmt.Sprintf("wrong shard %d, expected %d", batch.ShardID, f.shardID),
		}
	}

	if f.applyDiverged {
		return ReplAckMsg{
			ShardID:     f.shardID,
			Epoch:       f.epoch,
			Term:        f.term,
			OK:          false,
			NeedCatchup: true,
			LastTerm:    f.lastTerm,
			DurableLSN:  f.durableLSN,
			AppliedLSN:  f.appliedLSN,
			PrefixHash:  f.prefixHash,
			ErrMsg:      "follower WAL and in-memory state diverged; catchup required",
		}
	}

	// Refresh baseline from store so out-of-band resets or rebuilds are visible,
	// without ever advancing appliedLSN past the store's actually-applied
	// CommittedLSN if a prior ApplyReplicated wrote WAL but failed in-memory apply.
	if f.store != nil {
		stTerm, stDur, stStaged, stHash := f.store.WALState()
		stComm := f.store.CommittedLSN()
		curApplied := min(max(stDur, stStaged), stComm)
		if stTerm > f.lastTerm {
			f.lastTerm = stTerm
		}
		f.durableLSN = stDur
		if curApplied != f.appliedLSN {
			f.appliedLSN = curApplied
			if stStaged == stDur && curApplied == stDur {
				f.prefixHash = stHash
			} else {
				f.prefixHash = 0
			}
			f.resetHistoryLocked()
		} else if stStaged == stDur && curApplied == stDur {
			f.prefixHash = stHash
			if f.appliedLSN > 0 {
				f.recordAppliedLocked(f.appliedLSN, f.lastTerm, f.prefixHash)
			}
		}
	}

	if batch.Term < f.term || batch.Term < f.lastTerm {
		return ReplAckMsg{
			ShardID:    f.shardID,
			Epoch:      f.epoch,
			Term:       f.term,
			OK:         false,
			LastTerm:   max(f.term, f.lastTerm),
			DurableLSN: f.durableLSN,
			AppliedLSN: f.appliedLSN,
			PrefixHash: f.prefixHash,
			ErrMsg:     ErrTermStale.Error(),
		}
	}

	// Membership-only table updates (such as AddReplica or ExpandInSync) advance
	// ShardRow.Epoch without changing the shard primary or Term, so same-term
	// batches with a slightly older Epoch remain valid and must not stall
	// replication or planned primary handoffs.

	if len(batch.Records) == 0 {
		if batch.Term > f.term {
			f.term = batch.Term
		}
		if batch.Epoch > f.epoch {
			f.epoch = batch.Epoch
		}
		return ReplAckMsg{
			ShardID:    f.shardID,
			Epoch:      f.epoch,
			Term:       f.term,
			OK:         true,
			LastTerm:   f.lastTerm,
			DurableLSN: f.durableLSN,
			AppliedLSN: f.appliedLSN,
			PrefixHash: f.prefixHash,
		}
	}

	firstLSN := batch.Records[0].LSN
	// Check for LSN gap above local applied state.
	if firstLSN > f.appliedLSN+1 {
		f.needsCatchup = true
		return ReplAckMsg{
			ShardID:     f.shardID,
			Epoch:       f.epoch,
			Term:        f.term,
			OK:          false,
			NeedCatchup: true,
			LastTerm:    f.lastTerm,
			DurableLSN:  f.durableLSN,
			AppliedLSN:  f.appliedLSN,
			PrefixHash:  f.prefixHash,
			ErrMsg:      fmt.Sprintf("lsn gap: got %d, local applied %d", firstLSN, f.appliedLSN),
		}
	}

	// Check exact prefix hash match when the batch starts right at appliedLSN+1.
	if firstLSN == f.appliedLSN+1 && batch.PrevLSN == f.appliedLSN && batch.PrevPrefixHash != 0 && f.prefixHash != 0 && batch.PrevPrefixHash != f.prefixHash {
		f.needsCatchup = true
		return ReplAckMsg{
			ShardID:     f.shardID,
			Epoch:       f.epoch,
			Term:        f.term,
			OK:          false,
			NeedCatchup: true,
			LastTerm:    f.lastTerm,
			DurableLSN:  f.durableLSN,
			AppliedLSN:  f.appliedLSN,
			PrefixHash:  f.prefixHash,
			ErrMsg:      fmt.Sprintf("prefix hash mismatch at lsn %d: got 0x%x, local 0x%x", f.appliedLSN, batch.PrevPrefixHash, f.prefixHash),
		}
	}

	// Verify every already-applied overlapping record against our local term
	// and prefix-hash history before deduplicating it so a diverged follower
	// never silently skips conflicting records.
	applyStart := 0
	for applyStart < len(batch.Records) && batch.Records[applyStart].LSN <= f.appliedLSN {
		applyStart++
	}
	if applyStart > 0 {
		// Check whether the overlapping prefix is anchored by an exact match on
		// (f.appliedLSN, f.lastTerm, f.prefixHash), which cryptographically
		// binds the contiguous prefix chain even when older records were
		// compacted away by a snapshot or WAL reset.
		anchorVerified := false
		lastOverlap := batch.Records[applyStart-1]
		if lastOverlap.LSN == f.appliedLSN &&
			lastOverlap.ShardID == f.shardID &&
			lastOverlap.PrefixHash != 0 &&
			f.prefixHash != 0 &&
			lastOverlap.PrefixHash == f.prefixHash &&
			(f.lastTerm == 0 || lastOverlap.Term == f.lastTerm) {
			contiguous := true
			for i := 0; i < applyStart; i++ {
				r := batch.Records[i]
				if r.ShardID != f.shardID || r.Term > lastOverlap.Term {
					contiguous = false
					break
				}
				if i > 0 && r.LSN != batch.Records[i-1].LSN+1 {
					contiguous = false
					break
				}
			}
			anchorVerified = contiguous
		}

		for i := 0; i < applyStart; i++ {
			rec := batch.Records[i]
			if ok, reason := f.verifyOverlapRecordLocked(rec, anchorVerified); !ok {
				f.needsCatchup = true
				return ReplAckMsg{
					ShardID:     f.shardID,
					Epoch:       f.epoch,
					Term:        f.term,
					OK:          false,
					NeedCatchup: true,
					LastTerm:    f.lastTerm,
					DurableLSN:  f.durableLSN,
					AppliedLSN:  f.appliedLSN,
					PrefixHash:  f.prefixHash,
					ErrMsg:      reason,
				}
			}
		}
	}
	if applyStart >= len(batch.Records) {
		f.needsCatchup = false
		if batch.Term > f.term {
			f.term = batch.Term
		}
		if batch.Epoch > f.epoch {
			f.epoch = batch.Epoch
		}
		return ReplAckMsg{
			ShardID:    f.shardID,
			Epoch:      f.epoch,
			Term:       f.term,
			OK:         true,
			LastTerm:   f.lastTerm,
			DurableLSN: f.durableLSN,
			AppliedLSN: f.appliedLSN,
			PrefixHash: f.prefixHash,
		}
	}
	toApply := batch.Records[applyStart:]

	// Verify internal contiguity of the slice to apply.
	expectedLSN := f.appliedLSN + 1
	for _, rec := range toApply {
		if rec.ShardID != f.shardID {
			return ReplAckMsg{
				ShardID:    f.shardID,
				Epoch:      f.epoch,
				Term:       f.term,
				OK:         false,
				LastTerm:   f.lastTerm,
				DurableLSN: f.durableLSN,
				AppliedLSN: f.appliedLSN,
				PrefixHash: f.prefixHash,
				ErrMsg:     fmt.Sprintf("batch record shard mismatch: %d != %d", rec.ShardID, f.shardID),
			}
		}
		if rec.LSN != expectedLSN {
			f.needsCatchup = true
			return ReplAckMsg{
				ShardID:     f.shardID,
				Epoch:       f.epoch,
				Term:        f.term,
				OK:          false,
				NeedCatchup: true,
				LastTerm:    f.lastTerm,
				DurableLSN:  f.durableLSN,
				AppliedLSN:  f.appliedLSN,
				PrefixHash:  f.prefixHash,
				ErrMsg:      fmt.Sprintf("non-contiguous lsn %d, expected %d", rec.LSN, expectedLSN),
			}
		}
		expectedLSN++
	}

	startMono := f.clock.MonoNow()
	if f.store != nil {
		if err := f.store.ApplyReplicated(toApply); err != nil {
			needCatchup := errors.Is(err, wal.ErrPrefixHashMismatch) ||
				errors.Is(err, wal.ErrNonMonotonicLSN) ||
				errors.Is(err, wal.ErrInvalidTermBarrier)
			_, stDur, stStaged, _ := f.store.WALState()
			if max(stDur, stStaged) > f.appliedLSN {
				// Step 1 appended records to the local WAL before Step 2 failed
				// in-memory apply; refuse subsequent batches until state is
				// rebuilt or caught up so retries can never silently skip records.
				f.applyDiverged = true
				needCatchup = true
			}
			if needCatchup {
				f.needsCatchup = true
			}
			return ReplAckMsg{
				ShardID:     f.shardID,
				Epoch:       f.epoch,
				Term:        f.term,
				OK:          false,
				NeedCatchup: needCatchup,
				LastTerm:    f.lastTerm,
				DurableLSN:  f.durableLSN,
				AppliedLSN:  f.appliedLSN,
				PrefixHash:  f.prefixHash,
				ErrMsg:      err.Error(),
			}
		}
	}
	endMono := f.clock.MonoNow()
	applyUS := uint64(max(endMono-startMono, 0) / time.Microsecond)
	f.applyLat.add(endMono, applyUS)
	f.needsCatchup = false

	if batch.Term > f.term {
		f.term = batch.Term
	}
	if batch.Epoch > f.epoch {
		f.epoch = batch.Epoch
	}

	for _, rec := range toApply {
		f.recordAppliedLocked(rec.LSN, rec.Term, rec.PrefixHash)
	}
	last := toApply[len(toApply)-1]
	f.lastTerm = max(f.lastTerm, last.Term)
	f.appliedLSN = last.LSN
	f.prefixHash = last.PrefixHash
	if f.store != nil {
		stTerm, stDur, stStaged, stHash := f.store.WALState()
		if stTerm > f.lastTerm {
			f.lastTerm = stTerm
		}
		f.durableLSN = stDur
		if stStaged > f.appliedLSN {
			f.appliedLSN = stStaged
		}
		if stStaged == stDur && stHash != 0 {
			f.prefixHash = stHash
		}
		if f.appliedLSN > 0 {
			f.recordAppliedLocked(f.appliedLSN, f.lastTerm, f.prefixHash)
		}
	} else {
		f.durableLSN = last.LSN
	}

	return ReplAckMsg{
		ShardID:        f.shardID,
		Epoch:          f.epoch,
		Term:           f.term,
		OK:             true,
		LastTerm:       f.lastTerm,
		DurableLSN:     f.durableLSN,
		AppliedLSN:     f.appliedLSN,
		PrefixHash:     f.prefixHash,
		ApplyLatencyUS: applyUS,
	}
}
