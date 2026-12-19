package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// LocalWALRecord is one staged WAL entry retained by LocalLog for replay tests.
type LocalWALRecord struct {
	LSN     uint64
	Payload []byte
}

// LocalLog is a standalone, thread-safe in-memory Log implementation for
// single-node operation, unit tests, and deterministic conformance/replay tests.
//
// When AutoCommit is true (default in NewLocalLog), Finish immediately invokes
// Table.AdvanceCommit(s.LSN) (and SetPersistedCommitLSN when AutoPersist is
// true). Set AutoCommit = false to test uncommitted overlay staging,
// invisibility to ClaimBatch, and Truncate rollback.
type LocalLog struct {
	stageMu lockrank.Mutex[lockrank.QueueStage]

	mu                 sync.Mutex
	nextLSN            uint64
	committedLSN       uint64
	persistedCommitLSN uint64
	records            []LocalWALRecord
	table              *Table
	AutoCommit         bool
	AutoPersist        bool
	StageErr           error
	FinishErr          error
	// commitWaitCh is closed when the commit point moves or a truncate
	// drops records.  WaitCommitted makes it, so it is nil when no caller
	// waits.
	commitWaitCh chan struct{}
	// truncating counts the TruncateToStrict calls that dropped records and
	// whose Table.Truncate has not cleared the pending entries yet.  WaitCommitted does not
	// report a truncate in this window, so a waiting Enqueue never finds the
	// dropped pending enqueue still in the table.
	truncating int
}

// errLocalLogTruncated tells a WaitCommitted caller that a truncate dropped
// the record it waits for.
var errLocalLogTruncated = errors.New("statestore/queue: local log truncated the record")

// NewLocalLog creates a standalone LocalLog with AutoCommit and AutoPersist enabled.
func NewLocalLog() *LocalLog {
	return &LocalLog{
		AutoCommit:  true,
		AutoPersist: true,
	}
}

// BindTable attaches t so LocalLog.Finish can auto-promote commits.
func (l *LocalLog) BindTable(t *Table) {
	l.mu.Lock()
	l.table = t
	l.mu.Unlock()
}

// SetBaseLSN advances the log's starting LSN (used after restoring a checkpoint).
func (l *LocalLog) SetBaseLSN(lsn uint64) {
	l.stageMu.Lock()
	l.mu.Lock()
	if lsn > l.nextLSN {
		l.nextLSN = lsn
	}
	if lsn > l.committedLSN {
		l.committedLSN = lsn
	}
	if lsn > l.persistedCommitLSN {
		l.persistedCommitLSN = lsn
	}
	l.wakeCommitWaitersLocked()
	l.mu.Unlock()
	l.stageMu.Unlock()
}

var _ stageHookLog = (*LocalLog)(nil)

// Stage appends payload and assigns the next monotonic LSN under QueueStage.
func (l *LocalLog) Stage(payload []byte) (Staged, error) {
	return l.stageWithHook(payload, false, nil, nil)
}

// stageWithHook runs onStaged before it unlocks stageMu, so TruncateTo cannot
// drop the LSN before the record is in the overlay.  it calls onLSN under mu
// when it gives the LSN.
func (l *LocalLog) stageWithHook(payload []byte, _ bool, onLSN func(lsn uint64), onStaged func(lsn uint64) bool) (Staged, error) {
	l.stageMu.Lock()
	defer l.stageMu.Unlock()

	l.mu.Lock()
	if l.StageErr != nil {
		err := l.StageErr
		l.mu.Unlock()
		return Staged{}, err
	}
	l.nextLSN++
	lsn := l.nextLSN
	if onLSN != nil {
		onLSN(lsn)
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	l.records = append(l.records, LocalWALRecord{LSN: lsn, Payload: cp})
	l.mu.Unlock()
	sim.BuggifyYield("queue.locallog.before_hook")
	if onStaged != nil {
		onStaged(lsn)
	}
	return Staged{LSN: lsn}, nil
}

// wakeApplier does nothing.  LocalLog applies in Finish.
func (l *LocalLog) wakeApplier() {}

// Finish completes a staged write. If AutoCommit is enabled and a Table is
// bound, Finish immediately calls table.AdvanceCommit(s.LSN) (with zero Table
// locks taken).
func (l *LocalLog) Finish(ctx context.Context, s Staged) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	finErr := l.FinishErr
	autoCommit := l.AutoCommit
	autoPersist := l.AutoPersist
	tbl := l.table
	if finErr == nil && autoCommit && s.LSN > l.committedLSN {
		l.committedLSN = s.LSN
	}
	if finErr == nil && autoCommit && autoPersist && s.LSN > l.persistedCommitLSN {
		l.persistedCommitLSN = s.LSN
	}
	l.wakeCommitWaitersLocked()
	l.mu.Unlock()

	if finErr != nil {
		return finErr
	}
	if autoCommit && tbl != nil {
		// Raise persistedCommitLSN BEFORE AdvanceCommit (matching Shard.Finish)
		// so concurrent SpillAndCheckpoint never observes appliedLSN > persistedCommitLSN
		// and starves under continuous load.
		if autoPersist {
			tbl.SetPersistedCommitLSN(s.LSN)
		}
		tbl.AdvanceCommit(s.LSN)
	}
	return nil
}

// WaitCommitted blocks until lsn is committed.  it returns errLocalLogTruncated
// when a truncate dropped lsn and no later Stage reused it, and ctx.Err() when
// ctx ends first.
func (l *LocalLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	l.mu.Lock()
	for {
		if lsn <= l.committedLSN {
			l.mu.Unlock()
			return nil
		}
		if lsn > l.nextLSN && l.truncating == 0 {
			l.mu.Unlock()
			return errLocalLogTruncated
		}
		if err := ctx.Err(); err != nil {
			l.mu.Unlock()
			return err
		}
		if l.commitWaitCh == nil {
			l.commitWaitCh = make(chan struct{})
		}
		ch := l.commitWaitCh
		l.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		l.mu.Lock()
	}
}

// wakeCommitWaitersLocked wakes every WaitCommitted caller so it checks the
// log again.  the caller locks l.mu.
func (l *LocalLog) wakeCommitWaitersLocked() {
	if l.commitWaitCh != nil {
		close(l.commitWaitCh)
		l.commitWaitCh = nil
	}
}

// CommitUpTo manually advances the LocalLog's committed LSN and promotes on the
// bound Table (used when AutoCommit == false).
func (l *LocalLog) CommitUpTo(lsn uint64, persist bool) {
	l.mu.Lock()
	if lsn > l.committedLSN {
		l.committedLSN = lsn
	}
	if persist && lsn > l.persistedCommitLSN {
		l.persistedCommitLSN = lsn
	}
	tbl := l.table
	l.wakeCommitWaitersLocked()
	l.mu.Unlock()
	if tbl != nil {
		if persist {
			tbl.SetPersistedCommitLSN(lsn)
		}
		tbl.AdvanceCommit(lsn)
	}
}

// TruncateTo drops all uncommitted records with LSN > lsn from the local log
// and calls Table.Truncate(lsn) if bound. Never truncates below committedLSN
// or persistedCommitLSN (clamping lsn to the floor).
func (l *LocalLog) TruncateTo(lsn uint64) {
	_ = l.truncateToImpl(lsn, false)
}

// TruncateToStrict drops all uncommitted records with LSN > lsn, returning
// ErrTruncateBelowCommitted if lsn is below committedLSN or persistedCommitLSN.
func (l *LocalLog) TruncateToStrict(lsn uint64) error {
	return l.truncateToImpl(lsn, true)
}

func (l *LocalLog) truncateToImpl(lsn uint64, strict bool) error {
	l.stageMu.Lock()
	l.mu.Lock()
	floor := max(l.committedLSN, l.persistedCommitLSN)
	tbl := l.table
	if tbl != nil {
		floor = max(floor, tbl.persistedCommitLSN.Load(), tbl.appliedLSN.Load(), tbl.checkpointLSN.Load())
	}
	if lsn < floor {
		if strict {
			l.mu.Unlock()
			l.stageMu.Unlock()
			return fmt.Errorf("%w: local log truncate %d < floor %d", queue.ErrTruncateBelowCommitted, lsn, floor)
		}
		lsn = floor
	}
	n := len(l.records)
	for n > 0 && l.records[n-1].LSN > lsn {
		n--
	}
	l.records = l.records[:n]
	if l.nextLSN > lsn {
		l.nextLSN = lsn
	}
	l.truncating++
	l.mu.Unlock()
	l.stageMu.Unlock()

	if tbl != nil {
		tbl.Truncate(lsn)
	}
	// wake waiters after Table.Truncate so a waiting Enqueue finds the dropped
	// pending enqueue gone when it checks the table again.
	l.mu.Lock()
	l.truncating--
	l.wakeCommitWaitersLocked()
	l.mu.Unlock()
	return nil
}

// RecordsAfter returns a copy of all committed WAL records with LSN > afterLSN.
func (l *LocalLog) RecordsAfter(afterLSN uint64) []LocalWALRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []LocalWALRecord
	for _, r := range l.records {
		if r.LSN > afterLSN && r.LSN <= l.committedLSN {
			cp := make([]byte, len(r.Payload))
			copy(cp, r.Payload)
			out = append(out, LocalWALRecord{LSN: r.LSN, Payload: cp})
		}
	}
	return out
}

// LastLSN returns the highest staged LSN.
func (l *LocalLog) LastLSN() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nextLSN
}
