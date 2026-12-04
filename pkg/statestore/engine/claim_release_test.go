package engine

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// writeClaimRenewRecord appends a RecClaimFinalization for a token that
// already has the claim, with a later expiry.  WAL files can contain this
// record, and replay must renew the claim from it.  the claim table does not
// change until a replay reads the record.
func writeClaimRenewRecord(ctx context.Context, eng *Engine, md ulid.ULID, token uint64, expiresAtMS int64) error {
	ck := claimKey(makeFenceTestClaimKey(md, ""))
	eng.walCkptMu.RLock()
	sa, err := eng.stageWAL(nil, md, wal.RecClaimFinalization, encodeWALClaimFinalization(ck, token, expiresAtMS))
	eng.walCkptMu.RUnlock()
	if err != nil {
		return err
	}
	return eng.finishWAL(ctx, nil, sa)
}

// hotClaimEntry returns a copy of the hot claim table entry for md.
func hotClaimEntry(t *testing.T, eng *Engine, md ulid.ULID) (claimEntry, bool) {
	t.Helper()
	ck := claimKey(makeFenceTestClaimKey(md, ""))
	st := eng.claims.stripeFor(ck)
	st.mu.Lock()
	defer st.mu.Unlock()
	slot := st.findSlotLocked(ck)
	if slot == NilSlot {
		return claimEntry{}, false
	}
	return st.slots[slot], true
}

// requireClaimHeld checks that a second ClaimFinalization for md does not get
// the claim.
func requireClaimHeld(t *testing.T, eng *Engine, md ulid.ULID, when string) {
	t.Helper()
	other, err := engClaim(context.Background(), eng, makeFenceTestClaimKey(md, ""))
	if err != nil {
		t.Fatalf("ClaimFinalization %s: %v", when, err)
	}
	if other.Claimed() {
		t.Fatalf("a second ClaimFinalization took the committed claim %s", when)
	}
}

// TestClaimReleaseReplayOfRenewRecord checks that a restart replays a
// second RecClaimFinalization for the same token as a renew of the claim.
func TestClaimReleaseReplayOfRenewRecord(t *testing.T) {
	for _, committed := range []bool{true, false} {
		name := "uncommitted"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			m := newFencedMarkerTestEngine(t, 9700)
			md := makeFenceTestRunID(9701)
			claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}
			_, claimLSN, _, _ := m.eng.WALState()
			before, _ := hotClaimEntry(t, m.eng, md)
			term := m.eng.term.Load()

			m.clk.Advance(time.Minute)
			renewedExp := m.clk.NowMS() + (3 * time.Hour).Milliseconds()
			m.commit.Store(committed)
			err = writeClaimRenewRecord(ctx, m.eng, md, before.token, renewedExp)
			if committed && err != nil {
				t.Fatalf("write renew record: %v", err)
			}
			if !committed {
				requireOutcomeUnknown(t, "write renew record", err)
			}

			m.restart(t)
			got, ok := hotClaimEntry(t, m.eng, md)
			if !ok {
				t.Fatalf("no hot claim after restart")
			}
			// the persisted commit point at restart is below the renew record,
			// so the claim keeps the walLSN of its first record.
			if got.token != before.token || got.expiresAtMS != renewedExp || got.walLSN != claimLSN || got.released || got.releasePending {
				t.Fatalf("replayed claim = token %d exp %d walLSN %d released %v releasePending %v, want token %d exp %d walLSN %d",
					got.token, got.expiresAtMS, got.walLSN, got.released, got.releasePending, before.token, renewedExp, claimLSN)
			}
			m.commit.Store(true)
			m.eng.Unfence(term)
			m.clk.Advance(2*time.Hour + time.Minute)
			requireClaimHeld(t, m.eng, md, "after the first expiry and before the renewed expiry")
		})
	}
}

// requireAuxClaimActive checks that the aux spill store has the claim of md
// with token and not released.
func requireAuxClaimActive(t *testing.T, eng *Engine, md ulid.ULID, token uint64, when string) {
	t.Helper()
	ck := claimKey(makeFenceTestClaimKey(md, ""))
	eng.auxSpillMu.Lock()
	spilled, found, err := eng.auxSpill.LookupClaim(ck, eng.nowMS())
	eng.auxSpillMu.Unlock()
	if err != nil || !found || spilled.Token != token || spilled.IsReleased {
		t.Errorf("aux spill store %s: found=%v token=%d released=%v err=%v, want token %d active",
			when, found, spilled.Token, spilled.IsReleased, err, token)
	}
}

// releaseWaiting starts a release of token and returns when its record is
// staged and the release waits for the commit.  finish ends the wait without
// a commit and returns the release error.
func releaseWaiting(m *markerTestEngine, md ulid.ULID, token uint64) (finish func() error) {
	staged := make(chan uint64, 1)
	gate := make(chan struct{})
	m.holdUncommitted(staged, gate)
	m.commit.Store(false)
	relErr := make(chan error, 1)
	go func() {
		relErr <- m.eng.ReleaseLease(context.Background(), makeFenceTestClaimKey(md, ""), token)
	}()
	<-staged
	return func() error {
		close(gate)
		return <-relErr
	}
}

// markSpilling marks the hot claim of md as part of a spill to the aux spill
// store that has not finished, and returns the entry that the spill writes.
func markSpilling(t *testing.T, eng *Engine, md ulid.ULID) spilledClaimEntry {
	t.Helper()
	ck := claimKey(makeFenceTestClaimKey(md, ""))
	st := eng.claims.stripeFor(ck)
	st.mu.Lock()
	defer st.mu.Unlock()
	slot := st.findSlotLocked(ck)
	if slot == NilSlot {
		t.Fatalf("no hot claim for run %s", md)
	}
	st.slots[slot].spilling = true
	return spilledClaimEntry{
		Key:         ck,
		Token:       st.slots[slot].token,
		ExpiresAtMS: st.slots[slot].expiresAtMS,
	}
}

// finishSpill writes cand to the aux spill store and ends the spill that
// markSpilling started.
func finishSpill(t *testing.T, eng *Engine, cand spilledClaimEntry) {
	t.Helper()
	eng.auxSpillMu.Lock()
	_, _, err := eng.commitSpilledClaimsLocked([]spilledClaimEntry{cand}, nil)
	eng.auxSpillMu.Unlock()
	if err != nil {
		t.Fatalf("commitSpilledClaimsLocked: %v", err)
	}
}

// waitLifecycleWriter returns when a writer waits for the lifecycle lock
// stripe of runID.
func waitLifecycleWriter(t *testing.T, eng *Engine, md ulid.ULID) {
	t.Helper()
	mu := &eng.lifecycleMu.stripes[uint32(eng.index.SprigFor(md))&lifecycleStripeMask].mu
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !mu.TryRLock() {
			return
		}
		mu.RUnlock()
		runtime.Gosched()
	}
	t.Fatalf("no writer waits for the lifecycle lock")
}

// TestClaimReleaseDuringSpillWaitsForCommit checks that a release
// of a claim with a spill in flight, or with an override of an older token in
// flight, keeps the committed claim until the release record commits.  a
// snapshot and a WAL reclaim during the wait keep the claim, and a truncate of
// the release record leaves the claim taken.
func TestClaimReleaseDuringSpillWaitsForCommit(t *testing.T) {
	t.Run("spilling", func(t *testing.T) {
		ctx := context.Background()
		m := newFencedMarkerTestEngine(t, 9720)
		md := makeFenceTestRunID(9721)
		claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !claim.Claimed() {
			t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
		}
		token := m.claimToken(t, md)
		m.fillCommittedWAL(t, ctx, 9722)
		term, committed, _, hash := m.eng.WALState()

		cand := markSpilling(t, m.eng, md)
		finish := releaseWaiting(m, md, token)
		finishSpill(t, m.eng, cand)
		if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
		requireAuxClaimActive(t, m.eng, md, token, "after a snapshot while the release waits")
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
		requireOutcomeUnknown(t, "ReleaseFinalizationByID", finish())

		m.rollBackTo(t, term, committed, hash)
		requireClaimHeld(t, m.eng, md, "after rollback of its release")
	})

	t.Run("override pending", func(t *testing.T) {
		ctx := context.Background()
		m := newFencedMarkerTestEngine(t, 9730)
		md := makeFenceTestRunID(9731)
		first, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !first.Claimed() {
			t.Fatalf("ClaimFinalization: claimed=%v err=%v", first.Claimed(), err)
		}
		firstToken := m.claimToken(t, md)
		firstCand := markSpilling(t, m.eng, md)
		if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), firstToken); err != nil {
			t.Fatalf("ReleaseFinalizationByID: %v", err)
		}
		claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !claim.Claimed() {
			t.Fatalf("second ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
		}
		token := m.claimToken(t, md)
		if ent, _ := hotClaimEntry(t, m.eng, md); ent.overridePending != 1 {
			t.Fatalf("overridePending = %d, want 1 while the spill of the first token is in flight", ent.overridePending)
		}
		m.fillCommittedWAL(t, ctx, 9732)
		term, committed, _, hash := m.eng.WALState()

		finish := releaseWaiting(m, md, token)
		finishSpill(t, m.eng, firstCand)
		if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
		requireAuxClaimActive(t, m.eng, md, token, "after a snapshot while the release waits")
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
		requireOutcomeUnknown(t, "ReleaseFinalizationByID", finish())

		m.rollBackTo(t, term, committed, hash)
		requireClaimHeld(t, m.eng, md, "after rollback of its release")
	})

	t.Run("rebuild during the wait", func(t *testing.T) {
		ctx := context.Background()
		m := newFencedMarkerTestEngine(t, 9740)
		md := makeFenceTestRunID(9741)
		claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !claim.Claimed() {
			t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
		}
		token := m.claimToken(t, md)
		term, committed, _, hash := m.eng.WALState()

		staged := make(chan uint64, 1)
		gate := make(chan struct{})
		m.holdUncommitted(staged, gate)
		m.commit.Store(false)
		relErr := make(chan error, 1)
		go func() {
			relErr <- m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token)
		}()
		<-staged
		if _, _, _, err := m.eng.Fence(); err != nil {
			t.Fatalf("Fence: %v", err)
		}
		if err := m.eng.TruncateWAL(term, committed, hash); err != nil {
			t.Fatalf("TruncateWAL(%d): %v", committed, err)
		}
		rebuildErr := make(chan error, 1)
		go func() {
			rebuildErr <- m.eng.RebuildFromWAL(committed)
		}()
		// the rebuild starts when the release ends its wait, before the
		// release applies its record.
		waitLifecycleWriter(t, m.eng, md)
		close(gate)
		if err := <-rebuildErr; err != nil {
			t.Fatalf("RebuildFromWAL(%d): %v", committed, err)
		}
		requireOutcomeUnknown(t, "ReleaseFinalizationByID", <-relErr)

		m.commit.Store(true)
		m.eng.Unfence(term)
		requireClaimHeld(t, m.eng, md, "after a rebuild removed its release")
	})
}

// TestClaimReleaseBoundedRebuildKeepsTailUncommitted checks that a bounded
// rebuild replays a release or a renew record above the commit point as an
// uncommitted record.  it does not write the aux spill store, and a WAL
// reclaim and a truncate of the record leave the committed claim.
func TestClaimReleaseBoundedRebuildKeepsTailUncommitted(t *testing.T) {
	cases := []struct {
		name  string
		spill bool
		op    func(ctx context.Context, m *markerTestEngine, md ulid.ULID, token uint64) error
	}{
		{
			name: "release of a hot claim",
			op: func(ctx context.Context, m *markerTestEngine, md ulid.ULID, token uint64) error {
				return m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token)
			},
		},
		{
			name:  "release of a spilled claim",
			spill: true,
			op: func(ctx context.Context, m *markerTestEngine, md ulid.ULID, token uint64) error {
				return m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token)
			},
		},
		{
			name: "renew record",
			op: func(ctx context.Context, m *markerTestEngine, md ulid.ULID, token uint64) error {
				return writeClaimRenewRecord(ctx, m.eng, md, token, m.clk.NowMS()+(3*time.Hour).Milliseconds())
			},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(9750 + 10*i)
			m := newFencedMarkerTestEngine(t, seed)
			md := makeFenceTestRunID(seed + 1)
			claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}
			token := m.claimToken(t, md)
			m.fillCommittedWAL(t, ctx, seed+2)
			if tc.spill {
				if _, err := m.eng.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL: %v", err)
				}
				if _, hot := hotClaimEntry(t, m.eng, md); hot {
					t.Fatalf("claim is still hot after ReclaimWAL")
				}
				requireAuxClaimActive(t, m.eng, md, token, "after ReclaimWAL")
			}
			term, committed, _, hash := m.eng.WALState()

			m.commit.Store(false)
			requireOutcomeUnknown(t, tc.name, tc.op(ctx, m, md, token))
			opTerm, opLSN, _, opHash := m.eng.WALState()
			if _, _, _, err := m.eng.Fence(); err != nil {
				t.Fatalf("Fence: %v", err)
			}
			if err := m.eng.TruncateWAL(opTerm, opLSN, opHash); err != nil {
				t.Fatalf("TruncateWAL(%d): %v", opLSN, err)
			}
			if err := m.eng.RebuildFromWAL(opLSN); err != nil {
				t.Fatalf("RebuildFromWAL(%d): %v", opLSN, err)
			}
			if got := m.eng.CommittedLSN(); got != committed {
				t.Fatalf("CommittedLSN after rebuild = %d, want %d", got, committed)
			}
			if tc.spill {
				requireAuxClaimActive(t, m.eng, md, token, "after a rebuild replayed the uncommitted release")
			}
			m.eng.Unfence(term)
			requireClaimHeld(t, m.eng, md, "while its "+tc.name+" is not committed")
			if _, err := m.eng.ReclaimWAL(0); err != nil {
				t.Fatalf("ReclaimWAL: %v", err)
			}

			m.rollBackTo(t, term, committed, hash)
			requireClaimHeld(t, m.eng, md, "after rollback of its "+tc.name)
		})
	}
}

// TestClaimReleaseRestartReplaysUncommittedRelease checks that a restart
// replays a release above the commit point the same as a release that waits
// for its commit.  the claim stays taken until the record commits, and a
// truncate of the record leaves the claim taken.
func TestClaimReleaseRestartReplaysUncommittedRelease(t *testing.T) {
	cases := []struct {
		name   string
		spill  bool
		commit bool
	}{
		{
			name: "hot claim then truncate",
		},
		{
			name:   "hot claim then commit",
			commit: true,
		},
		{
			name:  "spilled claim then truncate",
			spill: true,
		},
		{
			name:   "spilled claim then commit",
			spill:  true,
			commit: true,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(9800 + 10*i)
			m := newFencedMarkerTestEngine(t, seed)
			md := makeFenceTestRunID(seed + 1)
			claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}
			token := m.claimToken(t, md)
			m.fillCommittedWAL(t, ctx, seed+2)
			if tc.spill {
				if _, err := m.eng.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL: %v", err)
				}
				requireAuxClaimActive(t, m.eng, md, token, "after ReclaimWAL")
			}
			term, committed, _, hash := m.eng.WALState()

			m.commit.Store(false)
			requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token))
			_, relLSN, _, _ := m.eng.WALState()
			m.restart(t)
			if got := m.eng.CommittedLSN(); got != committed {
				t.Fatalf("CommittedLSN after restart = %d, want %d", got, committed)
			}
			m.eng.Unfence(term)
			requireClaimHeld(t, m.eng, md, "after a restart replayed its uncommitted release")

			if tc.commit {
				m.commit.Store(true)
				m.eng.SetCommittedLSN(relLSN)
				again, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
				if err != nil || !again.Claimed() {
					t.Fatalf("ClaimFinalization after the release committed: claimed=%v err=%v", again.Claimed(), err)
				}
				m.eng.pendingClaimReleaseMu.Lock()
				pins := len(m.eng.pendingClaimReleases)
				m.eng.pendingClaimReleaseMu.Unlock()
				if pins != 0 {
					t.Fatalf("%d release records still pin the WAL after the release committed", pins)
				}
				return
			}

			if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
				t.Fatalf("FlushDirtyForSnapshot: %v", err)
			}
			requireAuxClaimActive(t, m.eng, md, token, "after a snapshot at the commit point")
			if _, err := m.eng.ReclaimWAL(0); err != nil {
				t.Fatalf("ReclaimWAL: %v", err)
			}
			m.rollBackTo(t, term, committed, hash)
			requireClaimHeld(t, m.eng, md, "after rollback of its release")
		})
	}
}

// TestClaimReleaseCommittedReleasePinsRecordUntilApplied checks that a
// release record stays above the WAL checkpoint after it commits and before the
// release reaches the claim table.  without that, a WAL reclaim in that time
// spills the claim as active, and a restart from the new checkpoint does not
// replay the release, so the released claim is taken again.
func TestClaimReleaseCommittedReleasePinsRecordUntilApplied(t *testing.T) {
	ctx := context.Background()
	m := newFencedMarkerTestEngine(t, 9860)
	md := makeFenceTestRunID(9861)
	claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, 9862)

	var (
		relLSN uint64
		cpLSN  uint64
	)
	m.eng.SetReplicationHook(fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		m.eng.SetCommittedLSN(rec.LSN)
		if rec.Type == wal.RecReleaseFinalization {
			relLSN = rec.LSN
			cpLSN = m.eng.CheckpointLSN()
		}
		return nil
	}))
	if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token); err != nil {
		t.Fatalf("ReleaseFinalizationByID: %v", err)
	}
	if relLSN == 0 || cpLSN > relLSN {
		t.Fatalf("CheckpointLSN = %d after the release record %d committed and before the release applied it, want <= %d", cpLSN, relLSN, relLSN)
	}
	if got := m.eng.CheckpointLSN(); got <= relLSN {
		t.Fatalf("CheckpointLSN = %d after the release applied its record, want > %d", got, relLSN)
	}
	again, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !again.Claimed() {
		t.Fatalf("ClaimFinalization after the release: claimed=%v err=%v", again.Claimed(), err)
	}
}

// parkedRelease reports whether claimReleasesAwaitingCommit has lsn and how
// many pins pendingClaimReleases has for lsn.
func parkedRelease(eng *Engine, lsn uint64) (bool, int) {
	eng.pendingClaimReleaseMu.Lock()
	defer eng.pendingClaimReleaseMu.Unlock()
	_, parked := eng.claimReleasesAwaitingCommit[lsn]
	return parked, eng.pendingClaimReleases[lsn]
}

// TestClaimReleaseFailedWaitKeepsClaim checks that a release whose wait
// for the commit fails changes nothing outside the WAL.  the claim stays
// taken, and the aux spill store gets no release for the token.  a truncate
// of the release record leaves the claim, and a later commit of the record
// frees the claim at the next ClaimFinalization.
func TestClaimReleaseFailedWaitKeepsClaim(t *testing.T) {
	type fixture struct {
		m      *markerTestEngine
		md     ulid.ULID
		token  uint64
		finish func()
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, m *markerTestEngine, md ulid.ULID, seed uint64) (token uint64, finish func())
	}{
		{
			name: "hot",
			setup: func(t *testing.T, m *markerTestEngine, md ulid.ULID, seed uint64) (uint64, func()) {
				return m.claimToken(t, md), func() {}
			},
		},
		{
			name: "spilling",
			setup: func(t *testing.T, m *markerTestEngine, md ulid.ULID, seed uint64) (uint64, func()) {
				cand := markSpilling(t, m.eng, md)
				return cand.Token, func() {
					finishSpill(t, m.eng, cand)
					requireAuxClaimActive(t, m.eng, md, cand.Token, "after the spill ended")
				}
			},
		},
		{
			name: "override pending",
			setup: func(t *testing.T, m *markerTestEngine, md ulid.ULID, seed uint64) (uint64, func()) {
				ctx := context.Background()
				firstCand := markSpilling(t, m.eng, md)
				if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), firstCand.Token); err != nil {
					t.Fatalf("ReleaseFinalizationByID: %v", err)
				}
				claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
				if err != nil || !claim.Claimed() {
					t.Fatalf("second ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
				}
				if ent, _ := hotClaimEntry(t, m.eng, md); ent.overridePending != 1 {
					t.Fatalf("overridePending = %d, want 1", ent.overridePending)
				}
				m.fillCommittedWALAgain(t, ctx, seed+2)
				return m.claimToken(t, md), func() {
					finishSpill(t, m.eng, firstCand)
				}
			},
		},
		{
			name: "aux only",
			setup: func(t *testing.T, m *markerTestEngine, md ulid.ULID, seed uint64) (uint64, func()) {
				token := m.claimToken(t, md)
				if _, err := m.eng.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL: %v", err)
				}
				if _, hot := hotClaimEntry(t, m.eng, md); hot {
					t.Fatalf("claim is still hot after ReclaimWAL")
				}
				return token, func() {}
			},
		},
	}
	start := func(t *testing.T, seed uint64, setup func(*testing.T, *markerTestEngine, ulid.ULID, uint64) (uint64, func())) fixture {
		ctx := context.Background()
		m := newFencedMarkerTestEngine(t, seed)
		md := makeFenceTestRunID(seed + 1)
		claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !claim.Claimed() {
			t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
		}
		m.fillCommittedWAL(t, ctx, seed+2)
		token, finish := setup(t, m, md, seed)
		return fixture{
			m:      m,
			md:     md,
			token:  token,
			finish: finish,
		}
	}
	for i, tc := range cases {
		for j, then := range []string{"truncate", "commit"} {
			t.Run(tc.name+" then "+then, func(t *testing.T) {
				ctx := context.Background()
				f := start(t, uint64(9900+20*i+10*j), tc.setup)
				m := f.m
				term, committed, _, hash := m.eng.WALState()

				m.commit.Store(false)
				requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(f.md, ""), f.token))
				_, relLSN, _, _ := m.eng.WALState()
				requireClaimHeld(t, m.eng, f.md, "after a release with a failed wait")
				f.finish()
				if parked, pins := parkedRelease(m.eng, relLSN); !parked || pins != 1 {
					t.Fatalf("release record %d after the failed wait: parked=%v pins=%d, want parked with 1 pin", relLSN, parked, pins)
				}
				if _, err := m.eng.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL: %v", err)
				}
				requireAuxClaimActive(t, m.eng, f.md, f.token, "after ReclaimWAL while the release is not committed")
				requireClaimHeld(t, m.eng, f.md, "after ReclaimWAL while the release is not committed")

				if then == "truncate" {
					m.rollBackTo(t, term, committed, hash)
					if parked, pins := parkedRelease(m.eng, relLSN); parked || pins != 0 {
						t.Fatalf("release record %d after the truncate: parked=%v pins=%d, want none", relLSN, parked, pins)
					}
					requireClaimHeld(t, m.eng, f.md, "after rollback of its release")
					return
				}

				m.eng.SetCommittedLSN(relLSN)
				if cp := m.eng.CheckpointLSN(); cp > relLSN {
					t.Fatalf("CheckpointLSN = %d after the release record %d committed and before the release applied it, want <= %d", cp, relLSN, relLSN)
				}
				m.commit.Store(true)
				other, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(f.md, ""))
				if err != nil || !other.Claimed() {
					t.Fatalf("ClaimFinalization after the release record committed: claimed=%v err=%v", other.Claimed(), err)
				}
				if parked, pins := parkedRelease(m.eng, relLSN); parked || pins != 0 {
					t.Fatalf("release record %d after it applied: parked=%v pins=%d, want none", relLSN, parked, pins)
				}
			})
		}
	}

	// after a truncate and a rebuild, new records take the LSN of the removed
	// release record.  their commit must not apply the removed release.
	t.Run("rebuild drops the parked release", func(t *testing.T) {
		ctx := context.Background()
		f := start(t, 9990, cases[3].setup)
		m := f.m
		term, committed, _, hash := m.eng.WALState()

		m.commit.Store(false)
		requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(f.md, ""), f.token))
		_, relLSN, _, _ := m.eng.WALState()
		m.rollBackTo(t, term, committed, hash)
		m.fillCommittedWALAgain(t, ctx, 9992)
		if _, tip, _, _ := m.eng.WALState(); m.eng.CommittedLSN() < relLSN || tip < relLSN {
			t.Fatalf("committed LSN %d after the new records, want >= %d", m.eng.CommittedLSN(), relLSN)
		}
		requireClaimHeld(t, m.eng, f.md, "after new records reused the LSN of its removed release")
		requireAuxClaimActive(t, m.eng, f.md, f.token, "after new records reused the LSN of its removed release")
	})
}

// TestClaimReleaseFailedWaitThenReclaimKeepsClaim checks that a WAL
// reclaim after a release with a failed wait keeps the committed claim, so a
// truncate of the release record leaves the claim taken.
func TestClaimReleaseFailedWaitThenReclaimKeepsClaim(t *testing.T) {
	ctx := context.Background()
	seed := uint64(13100)
	m := newFencedMarkerTestEngine(t, seed)
	md := makeFenceTestRunID(seed + 1)
	claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, seed+2)
	term, committed, _, hash := m.eng.WALState()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token))
	if got := m.eng.CommittedLSN(); got != committed {
		t.Fatalf("CommittedLSN = %d, want %d", got, committed)
	}
	if _, err := m.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}

	m.rollBackTo(t, term, committed, hash)
	requireClaimHeld(t, m.eng, md, "after rollback of the uncommitted release")
}

// TestClaimReleaseFailedWaitThenSnapshotKeepsClaim checks that a snapshot
// at the commit point after a release with a failed wait has the committed
// claim.  a follower that installs the snapshot then has the claim.
func TestClaimReleaseFailedWaitThenSnapshotKeepsClaim(t *testing.T) {
	ctx := context.Background()
	seed := uint64(13150)
	m := newFencedMarkerTestEngine(t, seed)
	md := makeFenceTestRunID(seed + 1)
	claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, seed+2)
	_, committed, _, _ := m.eng.WALState()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token))
	if got := m.eng.CommittedLSN(); got != committed {
		t.Fatalf("CommittedLSN = %d, want %d", got, committed)
	}
	if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	requireAuxClaimActive(t, m.eng, md, token, "in the snapshot at the commit point")
}

// TestClaimReleaseReplayUncommittedReclaimPreservesCommittedClaim checks
// that replaying [Claim(tok1)@1, Release(tok1)@2, Claim(tok2)@3] with persisted
// commit = 1 keeps the committed claim (tok1, walLSN=1) intact for snapshots,
// WAL reclaim, and truncation, and applies Release(tok1) then Claim(tok2) in
// LSN order if the tail later commits.
func TestClaimReleaseReplayUncommittedReclaimPreservesCommittedClaim(t *testing.T) {
	for _, outcome := range []string{"snapshot_and_truncate", "commit_advances_in_order"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(13200)
			if outcome == "commit_advances_in_order" {
				seed = 13250
			}
			m := newFencedMarkerTestEngine(t, seed)
			md := makeFenceTestRunID(seed + 1)

			claim1, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			if err != nil || !claim1.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim1.Claimed(), err)
			}
			tok1 := m.claimToken(t, md)
			term, claimLSN, _, claimHash := m.eng.WALState()
			if err := m.eng.wal.PersistCommittedLSN(m.eng.shardID, claimLSN); err != nil {
				t.Fatalf("PersistCommittedLSN: %v", err)
			}

			// Stage an uncommitted Release(tok1) and a subsequent uncommitted
			// Claim(tok2) on the same key above the persisted commit point.
			m.commit.Store(false)
			requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1))
			_, relLSN, _, _ := m.eng.WALState()

			tok2 := tok1 + 10
			exp2 := m.clk.NowMS() + (2 * time.Hour).Milliseconds()
			requireOutcomeUnknown(t, "write uncommitted re-claim", writeClaimRenewRecord(ctx, m.eng, md, tok2, exp2))
			_, reclaimLSN, _, _ := m.eng.WALState()
			if claimLSN >= relLSN || relLSN >= reclaimLSN {
				t.Fatalf("expected claimLSN(%d) < relLSN(%d) < reclaimLSN(%d)", claimLSN, relLSN, reclaimLSN)
			}

			m.restart(t)
			if got := m.eng.CommittedLSN(); got != claimLSN {
				t.Fatalf("CommittedLSN after restart = %d, want %d", got, claimLSN)
			}
			got, ok := hotClaimEntry(t, m.eng, md)
			if !ok {
				t.Fatalf("committed hot claim missing after restart")
			}
			if got.token != tok1 || got.walLSN != claimLSN || !got.releasePending || got.released {
				t.Fatalf("hot claim after restart = token %d walLSN %d releasePending %v released %v, want token %d walLSN %d releasePending true",
					got.token, got.walLSN, got.releasePending, got.released, tok1, claimLSN)
			}
			if parked, pins := parkedRelease(m.eng, relLSN); !parked || pins != 1 {
				t.Fatalf("relLSN %d: parked=%v pins=%d, want parked with 1 pin", relLSN, parked, pins)
			}
			if parked, pins := parkedRelease(m.eng, reclaimLSN); !parked || pins != 1 {
				t.Fatalf("reclaimLSN %d: parked=%v pins=%d, want parked with 1 pin", reclaimLSN, parked, pins)
			}

			m.eng.Unfence(term)
			if outcome == "snapshot_and_truncate" {
				if err := m.eng.FlushDirtyForSnapshot(ctx, claimLSN, 0); err != nil {
					t.Fatalf("FlushDirtyForSnapshot: %v", err)
				}
				requireAuxClaimActive(t, m.eng, md, tok1, "in snapshot at persisted commit point")
				if _, err := m.eng.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL: %v", err)
				}
				if cp := m.eng.CheckpointLSN(); cp > relLSN {
					t.Fatalf("CheckpointLSN = %d while relLSN %d uncommitted, want <= %d", cp, relLSN, relLSN)
				}
				m.rollBackTo(t, term, claimLSN, claimHash)
				requireClaimHeld(t, m.eng, md, "after rollback to claimLSN")
				requireAuxClaimActive(t, m.eng, md, tok1, "after rollback to claimLSN")
				return
			}

			// Commit the uncommitted tail and verify Release(tok1) then
			// Claim(tok2) apply in ascending LSN order.
			m.eng.SetCommittedLSN(reclaimLSN)
			m.commit.Store(true)
			requireClaimHeld(t, m.eng, md, "after re-claim committed")
			got2, ok := hotClaimEntry(t, m.eng, md)
			if !ok || got2.token != tok2 || got2.walLSN != reclaimLSN || got2.releasePending || got2.released {
				t.Fatalf("hot claim after commit = ok=%v token=%d walLSN=%d releasePending=%v released=%v, want token=%d walLSN=%d",
					ok, got2.token, got2.walLSN, got2.releasePending, got2.released, tok2, reclaimLSN)
			}
			if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok2); err != nil {
				t.Fatalf("ReleaseFinalizationByID(tok2): %v", err)
			}
			claim3, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			if err != nil || !claim3.Claimed() {
				t.Fatalf("ClaimFinalization after releasing tok2: claimed=%v err=%v", claim3.Claimed(), err)
			}
		})
	}
}

// requireNoActiveAuxClaim checks that the aux spill store does not have the
// claim of md with token as active.
func requireNoActiveAuxClaim(t *testing.T, eng *Engine, md ulid.ULID, token uint64, when string) {
	t.Helper()
	ck := claimKey(makeFenceTestClaimKey(md, ""))
	eng.auxSpillMu.Lock()
	spilled, found, err := eng.auxSpill.LookupClaim(ck, eng.nowMS())
	eng.auxSpillMu.Unlock()
	if err != nil {
		t.Fatalf("LookupClaim %s: %v", when, err)
	}
	if found && spilled.Token == token && !spilled.IsReleased {
		t.Fatalf("aux spill store %s has the released claim %d as active", when, token)
	}
}

// TestClaimReleaseSnapshotWaitsForCommittedRelease checks that a snapshot
// at the LSN of a committed release waits until the release reaches the claim
// table.  without that, the snapshot seals the released claim as active.
func TestClaimReleaseSnapshotWaitsForCommittedRelease(t *testing.T) {
	ctx := context.Background()
	m := newFencedMarkerTestEngine(t, 9600)
	md := makeFenceTestRunID(9601)
	claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, 9602)

	snapErr := make(chan error, 1)
	sealedEarly := false
	m.eng.SetReplicationHook(fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
		m.eng.SetCommittedLSN(rec.LSN)
		if rec.Type != wal.RecReleaseFinalization {
			return nil
		}
		go func() {
			snapErr <- m.eng.FlushDirtyForSnapshot(context.Background(), rec.LSN, 0)
		}()
		select {
		case err := <-snapErr:
			sealedEarly = true
			if err != nil {
				t.Errorf("FlushDirtyForSnapshot: %v", err)
			}
			requireNoActiveAuxClaim(t, m.eng, md, token, "in a snapshot at the committed release LSN")
		case <-time.After(200 * time.Millisecond):
		}
		return nil
	}))
	if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token); err != nil {
		t.Fatalf("ReleaseFinalizationByID: %v", err)
	}
	if !sealedEarly {
		if err := <-snapErr; err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
	}
	requireNoActiveAuxClaim(t, m.eng, md, token, "after the release")
}

// TestClaimReleaseSpillKeepsReleasePendingClaimHot checks that a spill of a
// claim whose release waits for its commit keeps the claim in the claim table,
// so the release applies to the hot claim after the commit.
func TestClaimReleaseSpillKeepsReleasePendingClaimHot(t *testing.T) {
	ctx := context.Background()
	m := newFencedMarkerTestEngine(t, 9620)
	md := makeFenceTestRunID(9621)
	claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, 9622)

	finish := releaseWaiting(m, md, token)
	if _, err := m.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	requireAuxClaimActive(t, m.eng, md, token, "after ReclaimWAL while the release waits")
	ent, hot := hotClaimEntry(t, m.eng, md)
	if !hot || ent.token != token || !ent.releasePending || !ent.everSpilled {
		t.Errorf("claim after the spill: hot=%v token=%d releasePending=%v everSpilled=%v, want the hot claim with releasePending and everSpilled",
			hot, ent.token, ent.releasePending, ent.everSpilled)
	}
	requireOutcomeUnknown(t, "ReleaseFinalizationByID", finish())
	_, relLSN, _, _ := m.eng.WALState()

	m.commit.Store(true)
	m.eng.SetCommittedLSN(relLSN)
	other, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !other.Claimed() {
		t.Fatalf("ClaimFinalization after the release committed: claimed=%v err=%v", other.Claimed(), err)
	}
	requireNoActiveAuxClaim(t, m.eng, md, token, "after the release applied")
}

// TestClaimReleaseAuxErrorAfterCommitParksRelease checks that a committed
// release whose write to the aux spill store fails keeps its WAL pin and
// stays parked, so a later call writes the release to the aux spill store.
func TestClaimReleaseAuxErrorAfterCommitParksRelease(t *testing.T) {
	errInjected := errors.New("injected aux write error")
	cases := []struct {
		name  string
		setup func(t *testing.T, m *markerTestEngine, md ulid.ULID)
	}{
		{
			name: "aux only",
			setup: func(t *testing.T, m *markerTestEngine, md ulid.ULID) {
				if _, err := m.eng.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL: %v", err)
				}
				if _, hot := hotClaimEntry(t, m.eng, md); hot {
					t.Fatalf("claim is still hot after ReclaimWAL")
				}
			},
		},
		{
			name: "mirrored",
			setup: func(t *testing.T, m *markerTestEngine, md ulid.ULID) {
				_, committed, _, _ := m.eng.WALState()
				if err := m.eng.FlushDirtyForSnapshot(context.Background(), committed, 0); err != nil {
					t.Fatalf("FlushDirtyForSnapshot: %v", err)
				}
			},
		},
		{
			name: "spilled while the release waits",
			setup: func(t *testing.T, m *markerTestEngine, md ulid.ULID) {
				m.eng.SetReplicationHook(fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
					if rec.Type == wal.RecReleaseFinalization {
						if _, err := m.eng.ReclaimWAL(0); err != nil {
							t.Errorf("ReclaimWAL: %v", err)
						}
					}
					m.eng.SetCommittedLSN(rec.LSN)
					if rec.Type == wal.RecReleaseFinalization {
						m.auxFS.InjectWriteError(errInjected, 1)
					}
					return nil
				}))
			},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(9640 + 10*i)
			m := newFencedMarkerTestEngine(t, seed)
			md := makeFenceTestRunID(seed + 1)
			claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}
			token := m.claimToken(t, md)
			m.fillCommittedWAL(t, ctx, seed+2)
			tc.setup(t, m, md)
			if i < 2 {
				m.auxFS.InjectWriteError(errInjected, 1)
			}

			if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token); !errors.Is(err, errInjected) {
				t.Fatalf("ReleaseFinalizationByID = %v, want the aux write error", err)
			}
			_, relLSN, _, _ := m.eng.WALState()
			if m.eng.CommittedLSN() < relLSN {
				t.Fatalf("release record %d did not commit", relLSN)
			}
			if parked, pins := parkedRelease(m.eng, relLSN); !parked || pins != 1 {
				t.Fatalf("release record %d after the aux write error: parked=%v pins=%d, want parked with 1 pin", relLSN, parked, pins)
			}

			other, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			if err != nil || !other.Claimed() {
				t.Fatalf("ClaimFinalization after the aux write error: claimed=%v err=%v", other.Claimed(), err)
			}
			requireNoActiveAuxClaim(t, m.eng, md, token, "after the parked release applied")
			if parked, pins := parkedRelease(m.eng, relLSN); parked || pins != 0 {
				t.Fatalf("release record %d after it applied: parked=%v pins=%d, want none", relLSN, parked, pins)
			}
		})
	}
}

// TestClaimReleaseSnapshotSeesReleaseCommittedBeforeItsPin checks that a
// snapshot waits for a release record that commits after the release stages it
// and before the release adds its pin.  the test holds the same locks as the
// release between those two steps.
func TestClaimReleaseSnapshotSeesReleaseCommittedBeforeItsPin(t *testing.T) {
	ctx := context.Background()
	m := newFencedMarkerTestEngine(t, 9680)
	md := makeFenceTestRunID(9681)
	claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, 9682)

	ck := claimKey(makeFenceTestClaimKey(md, ""))
	st := m.eng.claims.stripeFor(ck)
	m.eng.walCkptMu.RLock()
	st.mu.Lock()
	sa, err := m.eng.stageWAL(nil, md, wal.RecReleaseFinalization, encodeWALReleaseFinalization(ck, token))
	if err != nil {
		st.mu.Unlock()
		m.eng.walCkptMu.RUnlock()
		t.Fatalf("stageWAL: %v", err)
	}
	relLSN := sa.LSN()
	m.eng.SetCommittedLSN(relLSN)
	snapErr := make(chan error, 1)
	go func() {
		snapErr <- m.eng.FlushDirtyForSnapshot(context.Background(), relLSN, 0)
	}()
	time.Sleep(100 * time.Millisecond)
	st.slots[st.findSlotLocked(ck)].releasePending = true
	m.eng.addPendingClaimRelease(relLSN)
	st.mu.Unlock()
	m.eng.walCkptMu.RUnlock()

	select {
	case err := <-snapErr:
		if err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
		requireNoActiveAuxClaim(t, m.eng, md, token, "in a snapshot at the committed release LSN")
		t.Fatalf("snapshot at %d finished before the committed release applied", relLSN)
	case <-time.After(200 * time.Millisecond):
	}
	staged := stagedWAL{sa: wal.StagedAppend{LSN: relLSN}}
	if err := m.eng.releaseFinalizationOnce(ctx, md, ck, token, &staged); err != nil {
		t.Fatalf("apply the release: %v", err)
	}
	m.eng.removePendingClaimRelease(relLSN)
	if err := <-snapErr; err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	requireNoActiveAuxClaim(t, m.eng, md, token, "after the release")
}

// TestClaimReleaseSnapshotWakesOnParkedClaimCommit verifies that
// FlushDirtyForSnapshot wakes up when a parked claim release commits rather
// than blocking indefinitely on claimReleaseWaitCh.
func TestClaimReleaseSnapshotWakesOnParkedClaimCommit(t *testing.T) {
	ctx := context.Background()
	m := newFencedMarkerTestEngine(t, 9720)
	md := makeFenceTestRunID(9721)
	claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, 9722)

	m.commit.Store(false)
	requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token))
	_, relLSN, _, _ := m.eng.WALState()
	if parked, pins := parkedRelease(m.eng, relLSN); !parked || pins != 1 {
		t.Fatalf("release record %d: parked=%v pins=%d, want parked with 1 pin", relLSN, parked, pins)
	}

	// Start FlushDirtyForSnapshot at relLSN while relLSN is not yet committed,
	// then advance committedLSN and verify FlushDirtyForSnapshot wakes, applies
	// the parked release, and finishes promptly.
	snapCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snapErr := make(chan error, 1)
	go func() {
		snapErr <- m.eng.FlushDirtyForSnapshot(snapCtx, relLSN, 0)
	}()
	time.Sleep(50 * time.Millisecond)
	m.commit.Store(true)
	m.eng.SetCommittedLSN(relLSN)

	select {
	case err := <-snapErr:
		if err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("FlushDirtyForSnapshot deadlocked waiting for parked release %d", relLSN)
	}
	requireNoActiveAuxClaim(t, m.eng, md, token, "after snapshot woke on parked release commit")
	if parked, pins := parkedRelease(m.eng, relLSN); parked || pins != 0 {
		t.Fatalf("release record %d after snapshot: parked=%v pins=%d, want none", relLSN, parked, pins)
	}
}

type failSecondSpillAuxFS struct {
	sys.FileStore
	renames int
	onFirst func()
	err     error
}

func (f *failSecondSpillAuxFS) Open(name string) (sys.File, error) {
	if f.renames >= 1 && strings.HasSuffix(name, ".tmp") {
		return nil, f.err
	}
	return f.FileStore.Open(name)
}

func (f *failSecondSpillAuxFS) Rename(oldName, newName string) error {
	if err := f.FileStore.Rename(oldName, newName); err != nil {
		return err
	}
	f.renames++
	if f.renames == 1 && f.onFirst != nil {
		f.onFirst()
	}
	return nil
}

// TestClaimReleaseFailedSpillOverrideRetried verifies that when the
// IsReleased:true override write fails after an initial SpillClaims persisted
// IsReleased:false, the override is retained and drained on retry.
func TestClaimReleaseFailedSpillOverrideRetried(t *testing.T) {
	errInjected := errors.New("injected aux spill override error")
	cases := []struct {
		name string
		run  func(t *testing.T, m *markerTestEngine, cand spilledClaimEntry) error
	}{
		{
			name: "commitSpilledClaimsLocked",
			run: func(t *testing.T, m *markerTestEngine, cand spilledClaimEntry) error {
				origFS := m.eng.auxSpill.fs
				m.eng.auxSpill.fs = &failSecondSpillAuxFS{
					FileStore: origFS,
					err:       errInjected,
				}
				m.eng.auxSpillMu.Lock()
				_, _, err := m.eng.commitSpilledClaimsLocked([]spilledClaimEntry{cand}, nil)
				m.eng.auxSpillMu.Unlock()
				m.eng.auxSpill.fs = origFS
				return err
			},
		},
		{
			name: "mirrorSnapshotClaimsLocked",
			run: func(t *testing.T, m *markerTestEngine, cand spilledClaimEntry) error {
				ck := cand.Key
				st := m.eng.claims.stripeFor(ck)
				st.mu.Lock()
				slot := st.findSlotLocked(ck)
				st.slots[slot].spilling = false
				st.slots[slot].released = false
				st.mu.Unlock()

				origFS := m.eng.auxSpill.fs
				// Mark the hot slot released right after the first SpillClaims
				// durably renames its segment so mirrorSnapshotClaimsLocked
				// emits releasedOverrides and hits errInjected on the second
				// SpillClaims.
				m.eng.auxSpill.fs = &failSecondSpillAuxFS{
					FileStore: origFS,
					err:       errInjected,
					onFirst: func() {
						st.mu.Lock()
						if s := st.findSlotLocked(ck); s != NilSlot && st.slots[s].token == cand.Token {
							st.slots[s].released = true
						}
						st.mu.Unlock()
					},
				}
				m.eng.auxSpillMu.Lock()
				err := m.eng.mirrorSnapshotClaimsLocked([]spilledClaimEntry{cand})
				m.eng.auxSpillMu.Unlock()
				m.eng.auxSpill.fs = origFS
				return err
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(9740 + 10*i)
			m := newFencedMarkerTestEngine(t, seed)
			md := makeFenceTestRunID(seed + 1)
			claim, err := engClaim(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}
			cand := markSpilling(t, m.eng, md)

			if tc.name == "commitSpilledClaimsLocked" {
				if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), cand.Token); err != nil {
					t.Fatalf("ReleaseFinalizationByID while spilling: %v", err)
				}
			}
			err = tc.run(t, m, cand)

			if !errors.Is(err, errInjected) {
				t.Fatalf("%s = %v, want injected error", tc.name, err)
			}
			requireAuxClaimActive(t, m.eng, md, cand.Token, "immediately after failed override write")
			if ent, hot := hotClaimEntry(t, m.eng, md); !hot || !ent.everSpilled {
				t.Fatalf("hot slot after failed override: hot=%v everSpilled=%v, want hot with everSpilled=true", hot, ent.everSpilled)
			}
			if !m.eng.hasPendingClaimReleaseOverrides() {
				t.Fatalf("expected failed release override to be retained")
			}

			// FlushDirtyForSnapshot must drain the retained override so auxSpill
			// marks the claim released and frees the hot slot.
			_, committed, _, _ := m.eng.WALState()
			if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
				t.Fatalf("FlushDirtyForSnapshot retry: %v", err)
			}
			requireNoActiveAuxClaim(t, m.eng, md, cand.Token, "after FlushDirtyForSnapshot drained failed override")
			if m.eng.hasPendingClaimReleaseOverrides() {
				t.Fatalf("pendingClaimReleaseOverrides not cleared after retry")
			}
			if _, hot := hotClaimEntry(t, m.eng, md); hot {
				t.Fatalf("released hot slot was not freed after override retry")
			}
		})
	}
}

// When a claim with everSpilled=true is released while spilling and the first
// SpillClaims fails, rollbackSpillingClaims must retain the override and keep
// the release WAL LSN pinned until ReclaimWAL or Close drains it.
func TestClaimReleaseSpillRollbackEverSpilledRetainsOverrideAndPin(t *testing.T) {
	ctx := context.Background()
	errInjected := errors.New("injected first spill error")

	t.Run("drain_on_reclaim", func(t *testing.T) {
		seed := uint64(9810)
		m := newFencedMarkerTestEngine(t, seed)
		md := makeFenceTestRunID(seed + 1)
		claim, token, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !claim.Claimed() {
			t.Fatalf("ClaimFinalizationWithToken: claimed=%v err=%v", claim.Claimed(), err)
		}
		_, committed, _, _ := m.eng.WALState()
		if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
		requireAuxClaimActive(t, m.eng, md, token, "after snapshot mirror")
		if ent, hot := hotClaimEntry(t, m.eng, md); !hot || !ent.everSpilled {
			t.Fatalf("expected hot claim with everSpilled=true: hot=%v everSpilled=%v", hot, ent.everSpilled)
		}

		cand := markSpilling(t, m.eng, md)
		if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token); err != nil {
			t.Fatalf("ReleaseFinalizationByID while spilling: %v", err)
		}
		_, relLSN, _, _ := m.eng.WALState()

		origFS := m.eng.auxSpill.fs
		m.eng.auxSpill.fs = &failFirstSpillAuxFS{FileStore: origFS, err: errInjected}
		m.eng.auxSpillMu.Lock()
		_, _, spillErr := m.eng.commitSpilledClaimsLocked([]spilledClaimEntry{cand}, nil)
		m.eng.auxSpillMu.Unlock()
		m.eng.auxSpill.fs = origFS
		if !errors.Is(spillErr, errInjected) {
			t.Fatalf("commitSpilledClaimsLocked = %v, want %v", spillErr, errInjected)
		}

		if !m.eng.hasPendingClaimReleaseOverrides() {
			t.Fatalf("expected rollback of everSpilled released claim to retain override")
		}
		if _, pins := parkedRelease(m.eng, relLSN); pins == 0 {
			t.Fatalf("expected release LSN %d to remain pinned in pendingClaimReleases", relLSN)
		}
		if ent, hot := hotClaimEntry(t, m.eng, md); !hot || !ent.released || !ent.everSpilled {
			t.Fatalf("hot slot after rollback = (hot=%v released=%v everSpilled=%v), want all true", hot, ent.released, ent.everSpilled)
		}

		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
		requireNoActiveAuxClaim(t, m.eng, md, token, "after ReclaimWAL drained retained override")
		if m.eng.hasPendingClaimReleaseOverrides() {
			t.Fatalf("pendingClaimReleaseOverrides not cleared by ReclaimWAL")
		}
		if _, pins := parkedRelease(m.eng, relLSN); pins != 0 {
			t.Fatalf("release LSN %d pin = %d after drain, want 0", relLSN, pins)
		}
		if _, hot := hotClaimEntry(t, m.eng, md); hot {
			t.Fatalf("released hot slot was not freed after ReclaimWAL drain")
		}
	})

	t.Run("drain_on_close", func(t *testing.T) {
		seed := uint64(9820)
		m := newFencedMarkerTestEngine(t, seed)
		md := makeFenceTestRunID(seed + 1)
		claim, token, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !claim.Claimed() {
			t.Fatalf("ClaimFinalizationWithToken: claimed=%v err=%v", claim.Claimed(), err)
		}
		_, committed, _, _ := m.eng.WALState()
		if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
		cand := markSpilling(t, m.eng, md)
		if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), token); err != nil {
			t.Fatalf("ReleaseFinalizationByID while spilling: %v", err)
		}
		origFS := m.eng.auxSpill.fs
		m.eng.auxSpill.fs = &failFirstSpillAuxFS{FileStore: origFS, err: errInjected}
		m.eng.auxSpillMu.Lock()
		_, _, spillErr := m.eng.commitSpilledClaimsLocked([]spilledClaimEntry{cand}, nil)
		m.eng.auxSpillMu.Unlock()
		m.eng.auxSpill.fs = origFS
		if !errors.Is(spillErr, errInjected) {
			t.Fatalf("commitSpilledClaimsLocked = %v, want %v", spillErr, errInjected)
		}
		if err := m.eng.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		m.eng = m.open(t, true)
		m.eng.Unfence(1)
		requireNoActiveAuxClaim(t, m.eng, md, token, "after Close drained retained override and reopen")
	})
}

type failFirstSpillAuxFS struct {
	sys.FileStore
	err    error
	failed bool
}

func (f *failFirstSpillAuxFS) Open(name string) (sys.File, error) {
	if !f.failed && strings.HasSuffix(name, ".tmp") {
		f.failed = true
		return nil, f.err
	}
	return f.FileStore.Open(name)
}

// A primary calling ReleaseFinalizationByID on a claim currently parked in
// claimReleasesAwaitingCommit must write RecReleaseFinalization and release it
// once committed rather than returning nil without writing a record.
func TestClaimReleasePrimaryReleasesParkedClaim(t *testing.T) {
	ctx := context.Background()
	seed := uint64(9830)
	m := newFencedMarkerTestEngine(t, seed)
	md := makeFenceTestRunID(seed + 1)

	// Claim T1, release T1, and re-claim T2 without writing to auxSpill/cold so
	// persisted commit stays at 0 across reopen.
	claim1, tok1, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim1.Claimed() {
		t.Fatalf("ClaimFinalizationWithToken(1): claimed=%v err=%v", claim1.Claimed(), err)
	}
	if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1); err != nil {
		t.Fatalf("ReleaseFinalizationByID(tok1): %v", err)
	}
	claim2, tok2, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim2.Claimed() {
		t.Fatalf("ClaimFinalizationWithToken(2): claimed=%v err=%v", claim2.Claimed(), err)
	}
	if err := m.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen: persisted commit is 0, so Release(T1) and Claim(T2) are parked in
	// claimReleasesAwaitingCommit.
	m.eng = m.open(t, true)
	m.eng.Unfence(1)
	if !m.eng.hasPendingParkedClaim(claimKey(makeFenceTestClaimKey(md, "")), tok2) {
		t.Fatalf("expected tok2=%d to be parked in claimReleasesAwaitingCommit after reopen", tok2)
	}

	// Releasing tok2 on the primary must stage RecReleaseFinalization and drain
	// the parked claim + release once committed.
	if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok2); err != nil {
		t.Fatalf("ReleaseFinalizationByID(tok2): %v", err)
	}
	if ent, hot := hotClaimEntry(t, m.eng, md); hot && !ent.released {
		t.Fatalf("expected claim to be free after releasing parked tok2, got hot token=%d", ent.token)
	}
	claim3, _, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !claim3.Claimed() {
		t.Fatalf("re-claim after releasing parked tok2: claimed=%v err=%v", claim3.Claimed(), err)
	}
}

// A follower with parked claim ops after restart must materialize committed
// parked ops before applying newer replicated RecReleaseFinalization records so
// a released re-claim is never resurrected.
func TestClaimReleaseFollowerApplyDrainsParkedClaimBeforeRelease(t *testing.T) {
	ctx := context.Background()
	seed := uint64(9840)

	m := newFencedMarkerTestEngine(t, seed)

	md := makeFenceTestRunID(seed + 1)
	c1, tok1, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !c1.Claimed() {
		t.Fatalf("Claim(1): claimed=%v err=%v", c1.Claimed(), err)
	}
	if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1); err != nil {
		t.Fatalf("Release(1): %v", err)
	}
	c2, tok2, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !c2.Claimed() {
		t.Fatalf("Claim(2): claimed=%v err=%v", c2.Claimed(), err)
	}
	if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok2); err != nil {
		t.Fatalf("Release(2): %v", err)
	}
	var recs []wal.Record
	if err := m.eng.wal.ReplayShardRange(m.eng.shardID, 1, 0, func(rec wal.Record) error {
		recs = append(recs, cloneEngineWALRecord(rec))
		return nil
	}); err != nil {
		t.Fatalf("ReplayShardRange: %v", err)
	}
	if len(recs) != 4 {
		t.Fatalf("recorded %d WAL records, want 4", len(recs))
	}

	// Open a follower, ship records 1..3 (Claim1, Release1, Claim2), then close
	// and reopen with persisted commit == 0 so Release1 and Claim2 are parked.
	fol := newFencedMarkerTestEngine(t, seed+100)
	if err := fol.eng.ApplyReplicatedWithCommit(recs[:3], recs[2].LSN); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(1..3): %v", err)
	}
	if err := fol.eng.Close(); err != nil {
		t.Fatalf("follower Close: %v", err)
	}
	fol.eng = fol.open(t, true)
	fol.eng.UnfenceFollower(1)

	// Ship record 4 (Release2) with leaderCommittedLSN covering all 4 records.
	if err := fol.eng.ApplyReplicatedWithCommit(recs[3:4], recs[3].LSN); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(4): %v", err)
	}
	if err := fol.eng.applyCommittedClaimReleases(); err != nil {
		t.Fatalf("applyCommittedClaimReleases: %v", err)
	}
	if ent, hot := hotClaimEntry(t, fol.eng, md); hot && !ent.released {
		t.Fatalf("follower resurrected released claim tok=%d after ApplyReplicatedWithCommit", ent.token)
	}
}

// Concurrent ApplyReplicated(RecReleaseFinalization) racing with
// applyCommittedClaimReleases applying a parked re-claim must not drop the
// release or resurrect the re-claim.
func TestClaimReleaseConcurrentApplyCommittedAndApplyReplicated(t *testing.T) {
	ctx := context.Background()
	seed := uint64(9850)

	m := newFencedMarkerTestEngine(t, seed)
	md := makeFenceTestRunID(seed + 1)
	c1, tok1, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !c1.Claimed() {
		t.Fatalf("Claim(1): claimed=%v err=%v", c1.Claimed(), err)
	}
	if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1); err != nil {
		t.Fatalf("Release(1): %v", err)
	}
	c2, tok2, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
	if err != nil || !c2.Claimed() {
		t.Fatalf("Claim(2): claimed=%v err=%v", c2.Claimed(), err)
	}
	if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok2); err != nil {
		t.Fatalf("Release(2): %v", err)
	}
	var recs []wal.Record
	if err := m.eng.wal.ReplayShardRange(m.eng.shardID, 1, 0, func(rec wal.Record) error {
		recs = append(recs, cloneEngineWALRecord(rec))
		return nil
	}); err != nil {
		t.Fatalf("ReplayShardRange: %v", err)
	}
	if len(recs) != 4 {
		t.Fatalf("recorded %d WAL records, want 4", len(recs))
	}

	fol := newFencedMarkerTestEngine(t, seed+100)
	if err := fol.eng.ApplyReplicatedWithCommit(recs[:3], recs[2].LSN); err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(1..3): %v", err)
	}
	if err := fol.eng.Close(); err != nil {
		t.Fatalf("follower Close: %v", err)
	}
	fol.eng = fol.open(t, true)
	fol.eng.UnfenceFollower(1)
	fol.eng.SetCommittedLSN(recs[2].LSN)

	// Pause applyCommittedClaimReleases right before applying the parked re-claim
	// (2nd yield: 1st is Release(tok1), 2nd is Claim(tok2)).
	var hits atomic.Int32
	paused := make(chan struct{})
	release := make(chan struct{})
	sim.SetPointHook(func(point string) {
		if point == "engine.apply_committed_claim.before_apply" && hits.Add(1) == 2 {
			close(paused)
			<-release
		}
	})
	defer sim.SetPointHook(nil)

	applyDone := make(chan error, 1)
	go func() {
		applyDone <- fol.eng.applyCommittedClaimReleases()
	}()
	<-paused

	// While Claim(tok2) is paused before apply, it must STILL remain visible in
	// claimReleasesAwaitingCommit so hasAwaitingClaimOpBefore sees it.
	ck := claimKey(makeFenceTestClaimKey(md, ""))
	if !fol.eng.hasAwaitingClaimOpBefore(ck, recs[3].LSN) {
		close(release)
		t.Fatalf("expected parked Claim(tok2) LSN=%d to remain in claimReleasesAwaitingCommit while applying (applyErr=%v)", recs[2].LSN, <-applyDone)
	}

	// Race ApplyReplicatedWithCommit(Release(tok2)) concurrently with the paused
	// applyCommittedClaimReleases.
	repDone := make(chan error, 1)
	go func() {
		repDone <- fol.eng.ApplyReplicatedWithCommit(recs[3:4], recs[3].LSN)
	}()

	// Give the racing ApplyReplicatedWithCommit goroutine time to enter and block
	// on applyClaimReleasesMu, then unblock applyCommittedClaimReleases.
	runtime.Gosched()
	time.Sleep(10 * time.Millisecond)
	close(release)

	if err := <-applyDone; err != nil {
		t.Fatalf("applyCommittedClaimReleases: %v", err)
	}
	if err := <-repDone; err != nil {
		t.Fatalf("ApplyReplicatedWithCommit(4): %v", err)
	}
	if err := fol.eng.applyCommittedClaimReleases(); err != nil {
		t.Fatalf("final applyCommittedClaimReleases: %v", err)
	}
	if ent, hot := hotClaimEntry(t, fol.eng, md); hot && !ent.released {
		t.Fatalf("follower resurrected released claim tok=%d after concurrent applyCommittedClaimReleases + ApplyReplicated", ent.token)
	}
}

// Concurrent ClaimFinalizationWithToken and ReleaseFinalizationByID racing with
// applyCommittedClaimReleases must serialize cleanly without falsely denying a
// claim after a committed release or silently dropping a release of a parked
// re-claim.
func TestClaimReleaseConcurrentApplyCommittedAndClaimOrRelease(t *testing.T) {
	t.Run("claim waits for in-flight committed release", func(t *testing.T) {
		ctx := context.Background()
		seed := uint64(9860)
		m := newFencedMarkerTestEngine(t, seed)
		md := makeFenceTestRunID(seed + 1)

		c1, tok1, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c1.Claimed() {
			t.Fatalf("Claim(1): claimed=%v err=%v", c1.Claimed(), err)
		}
		if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1); err != nil {
			t.Fatalf("Release(1): %v", err)
		}
		_, relLSN, _, _ := m.eng.WALState()
		if err := m.eng.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen with persisted commit == 0 so Release(tok1) is parked.
		m.eng = m.open(t, true)
		m.eng.Unfence(1)
		m.eng.SetCommittedLSN(relLSN)

		paused := make(chan struct{})
		release := make(chan struct{})
		var once atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "engine.apply_committed_claim.before_apply" && once.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
		})
		defer sim.SetPointHook(nil)

		applyDone := make(chan error, 1)
		go func() {
			applyDone <- m.eng.applyCommittedClaimReleases()
		}()
		<-paused

		type claimRes struct {
			claimed bool
			err     error
		}
		claimDone := make(chan claimRes, 1)
		go func() {
			c, _, cErr := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
			claimDone <- claimRes{claimed: c.Claimed(), err: cErr}
		}()

		// ClaimFinalizationWithToken must wait on applyClaimReleasesMu rather than
		// returning claimed=false while Release(tok1) has not finished applying.
		select {
		case res := <-claimDone:
			close(release)
			t.Fatalf("ClaimFinalizationWithToken returned early while committed release was mid-apply: claimed=%v err=%v (applyErr=%v)", res.claimed, res.err, <-applyDone)
		case <-time.After(15 * time.Millisecond):
		}

		close(release)
		if err := <-applyDone; err != nil {
			t.Fatalf("applyCommittedClaimReleases: %v", err)
		}
		res := <-claimDone
		if res.err != nil || !res.claimed {
			t.Fatalf("ClaimFinalizationWithToken after committed release: claimed=%v err=%v, want claimed=true", res.claimed, res.err)
		}
	})

	t.Run("release sees parked re-claim mid-apply", func(t *testing.T) {
		ctx := context.Background()
		seed := uint64(9870)
		m := newFencedMarkerTestEngine(t, seed)
		md := makeFenceTestRunID(seed + 1)

		c1, tok1, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c1.Claimed() {
			t.Fatalf("Claim(1): claimed=%v err=%v", c1.Claimed(), err)
		}
		if err := m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1); err != nil {
			t.Fatalf("Release(1): %v", err)
		}
		c2, tok2, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c2.Claimed() {
			t.Fatalf("Claim(2): claimed=%v err=%v", c2.Claimed(), err)
		}
		_, claim2LSN, _, _ := m.eng.WALState()
		if err := m.eng.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		m.eng = m.open(t, true)
		m.eng.Unfence(1)
		m.eng.SetCommittedLSN(claim2LSN)

		var hits atomic.Int32
		paused := make(chan struct{})
		release := make(chan struct{})
		sim.SetPointHook(func(point string) {
			if point == "engine.apply_committed_claim.before_apply" && hits.Add(1) == 2 {
				close(paused)
				<-release
			}
		})
		defer sim.SetPointHook(nil)

		applyDone := make(chan error, 1)
		go func() {
			applyDone <- m.eng.applyCommittedClaimReleases()
		}()
		<-paused

		// Even while Claim(tok2) is mid-apply, hasPendingParkedClaim must remain
		// true until Claim(tok2) is installed.
		if !m.eng.hasPendingParkedClaim(claimKey(makeFenceTestClaimKey(md, "")), tok2) {
			close(release)
			t.Fatalf("expected hasPendingParkedClaim(tok2=%d) == true while applying (applyErr=%v)", tok2, <-applyDone)
		}

		relDone := make(chan error, 1)
		go func() {
			relDone <- m.eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok2)
		}()

		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
		close(release)

		if err := <-applyDone; err != nil {
			t.Fatalf("applyCommittedClaimReleases: %v", err)
		}
		if err := <-relDone; err != nil {
			t.Fatalf("ReleaseFinalizationByID(tok2): %v", err)
		}
		c3, _, err := engAcquireLease(ctx, m.eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c3.Claimed() {
			t.Fatalf("Claim(3) after concurrent Release(tok2): claimed=%v err=%v, want claimed=true", c3.Claimed(), err)
		}
	})
}

// Verify releaseFinalizationOnce rollback when finishWAL fails under
// overridePending > 0, and verify hot slot cleanup when an older token's
// override finishes (including with an error) after a newer token replaced and
// released the slot.
func TestClaimReleaseOverridePendingFinishFailureRollbackAndTokenMismatchCleanup(t *testing.T) {
	openStandalone := func(t *testing.T, seed uint64, auxFS sys.FileStore) (*Engine, *sim.SimClock) {
		t.Helper()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS := sim.NewSimFS(sim.NewRand(seed + 2))
		if auxFS == nil {
			auxFS = sim.NewSimFS(sim.NewRand(seed + 1))
		}
		eng, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(4<<20),
			WithMaxRuns(128),
			WithAuxMaxEntries(128),
			WithWALStore(walFS, wal.WithPerShardLSN(true)),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithAuxSpillStore(auxFS),

			WithKeyTTL(24*time.Hour),
			WithClaimTTL(24*time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = eng.Close() })
		return eng, clk
	}

	t.Run("finishWAL failure rolls back without losing active tok2 even when tok1 override finishes", func(t *testing.T) {
		ctx := context.Background()
		eng, _ := openStandalone(t, 9880, nil)
		md := makeFenceTestRunID(9881)

		c1, tok1, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c1.Claimed() {
			t.Fatalf("Claim(1): claimed=%v err=%v", c1.Claimed(), err)
		}
		firstCand := markSpilling(t, eng, md)
		if err := eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1); err != nil {
			t.Fatalf("Release(1): %v", err)
		}
		c2, tok2, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c2.Claimed() {
			t.Fatalf("Claim(2): claimed=%v err=%v", c2.Claimed(), err)
		}
		if ent, hot := hotClaimEntry(t, eng, md); !hot || ent.token != tok2 || ent.overridePending != 1 {
			t.Fatalf("before Release(2): hot=%v token=%d overridePending=%d, want tok2=%d overridePending=1", hot, ent.token, ent.overridePending, tok2)
		}

		entered := make(chan struct{})
		gate := make(chan struct{})
		injErr := errors.New("injected wal finish failure")
		eng.SetMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if rec.Type == wal.RecReleaseFinalization {
				close(entered)
				<-gate
				return injErr
			}
			return waitLocal()
		})
		eng.commitTrackingEnabled.Store(false)

		relDone := make(chan error, 1)
		go func() {
			relDone <- eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok2)
		}()
		<-entered

		// While Release(tok2) is paused in finishWAL, tok2 must stay active and
		// finishing tok1's spill must NOT free tok2's slot.
		if c3, _, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, "")); err != nil || c3.Claimed() {
			close(gate)
			t.Fatalf("Claim(3) while Release(2) paused in finishWAL: claimed=%v err=%v (relErr=%v)", c3.Claimed(), err, <-relDone)
		}
		finishSpill(t, eng, firstCand)
		if ent, hot := hotClaimEntry(t, eng, md); !hot || ent.token != tok2 || ent.released {
			close(gate)
			t.Fatalf("after tok1 spill finished during Release(2) wait: hot=%v token=%d released=%v, want active tok2 (relErr=%v)", hot, ent.token, ent.released, <-relDone)
		}

		// Fail Release(tok2)'s finishWAL: tok2 must remain active with
		// overridePending==0 and released==false.
		close(gate)
		if err := <-relDone; !errors.Is(err, injErr) {
			t.Fatalf("Release(2) err = %v, want %v", err, injErr)
		}
		ent, hot := hotClaimEntry(t, eng, md)
		if !hot || ent.token != tok2 || ent.released || ent.releasePending || ent.overridePending != 0 {
			t.Fatalf("after failed Release(2): hot=%v ent=%+v, want active tok2=%d with released=false releasePending=false overridePending=0", hot, ent, tok2)
		}
		if c3, _, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, "")); err != nil || c3.Claimed() {
			t.Fatalf("Claim(3) after failed Release(2): claimed=%v err=%v, want claimed=false", c3.Claimed(), err)
		}
	})

	t.Run("finishWAL success frees slot when tok1 override already finished concurrently", func(t *testing.T) {
		ctx := context.Background()
		eng, _ := openStandalone(t, 9885, nil)
		md := makeFenceTestRunID(9886)

		c1, tok1, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c1.Claimed() {
			t.Fatalf("Claim(1): claimed=%v err=%v", c1.Claimed(), err)
		}
		firstCand := markSpilling(t, eng, md)
		if err := eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1); err != nil {
			t.Fatalf("Release(1): %v", err)
		}
		c2, tok2, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c2.Claimed() {
			t.Fatalf("Claim(2): claimed=%v err=%v", c2.Claimed(), err)
		}

		entered := make(chan struct{})
		gate := make(chan struct{})
		eng.SetMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if rec.Type == wal.RecReleaseFinalization {
				close(entered)
				<-gate
			}
			return waitLocal()
		})
		eng.commitTrackingEnabled.Store(false)

		relDone := make(chan error, 1)
		go func() {
			relDone <- eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok2)
		}()
		<-entered
		finishSpill(t, eng, firstCand)
		close(gate)

		if err := <-relDone; err != nil {
			t.Fatalf("Release(2): %v", err)
		}
		if ent, hot := hotClaimEntry(t, eng, md); hot {
			t.Fatalf("slot leaked after concurrent tok1 override + Release(2) success: %+v", ent)
		}
	})

	t.Run("older token override error frees replaced released slot instead of leaking", func(t *testing.T) {
		ctx := context.Background()
		baseAuxFS := sim.NewSimFS(sim.NewRand(9891))
		var failAux atomic.Bool
		auxFS := &toggleFailAuxFS{FileStore: baseAuxFS, fail: &failAux, err: errors.New("injected aux spill write failure")}
		eng, _ := openStandalone(t, 9890, auxFS)
		md := makeFenceTestRunID(9892)

		c1, tok1, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c1.Claimed() {
			t.Fatalf("Claim(1): claimed=%v err=%v", c1.Claimed(), err)
		}
		// Mirror tok1 to auxSpill while keeping it hot with everSpilled=true.
		_, snapLSN, _, _ := eng.WALState()
		if err := eng.FlushDirtyForSnapshot(ctx, snapLSN, 0); err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
		if ent, hot := hotClaimEntry(t, eng, md); !hot || !ent.everSpilled {
			t.Fatalf("expected tok1 hot with everSpilled=true: hot=%v everSpilled=%v", hot, ent.everSpilled)
		}

		// Pause Release(tok1) in finishWAL after it has set released=true and
		// overridePending=1, before it calls auxSpill.SpillClaims.
		tok1Paused := make(chan struct{})
		tok1Resume := make(chan struct{})
		eng.SetMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if err := waitLocal(); err != nil {
				return err
			}
			if rec.Type == wal.RecReleaseFinalization {
				_, tok, dErr := decodeWALReleaseFinalization(rec.Payload)
				if dErr == nil && tok == tok1 {
					close(tok1Paused)
					<-tok1Resume
				}
			}
			return nil
		})
		eng.commitTrackingEnabled.Store(false)

		rel1Done := make(chan error, 1)
		go func() {
			rel1Done <- eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok1)
		}()
		<-tok1Paused

		// Re-acquire tok2 in the hot slot (inheriting overridePending=1 from tok1)
		// and release tok2 cleanly (slot stays pinned with released=true while
		// tok1's overridePending==1).
		c2, tok2, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c2.Claimed() {
			close(tok1Resume)
			t.Fatalf("Claim(2): claimed=%v err=%v (rel1Err=%v)", c2.Claimed(), err, <-rel1Done)
		}
		if err := eng.ReleaseLease(ctx, makeFenceTestClaimKey(md, ""), tok2); err != nil {
			close(tok1Resume)
			t.Fatalf("Release(2): %v (rel1Err=%v)", err, <-rel1Done)
		}
		if ent, hot := hotClaimEntry(t, eng, md); !hot || ent.token != tok2 || !ent.released || ent.overridePending != 1 {
			close(tok1Resume)
			t.Fatalf("expected pinned released tok2: hot=%v ent=%+v (rel1Err=%v)", hot, ent, <-rel1Done)
		}

		// Now fail tok1's auxSpill override write (sErr != nil). Because the slot
		// now holds released tok2 (!everSpilled) and overridePending drops to 0,
		// tok1's failure path must free the slot instead of leaking it until TTL.
		failAux.Store(true)
		close(tok1Resume)
		if err := <-rel1Done; err == nil {
			t.Fatalf("expected Release(1) auxSpill override error, got nil")
		}
		if ent, hot := hotClaimEntry(t, eng, md); hot {
			t.Fatalf("tok2 slot leaked after tok1 override failed: %+v", ent)
		}

		// Once auxSpill recovers, a new Claim drains tok1's parked override and
		// acquires the claim cleanly.
		failAux.Store(false)
		eng.SetMutationObserver(nil)
		c3, _, err := engAcquireLease(ctx, eng, makeFenceTestClaimKey(md, ""))
		if err != nil || !c3.Claimed() {
			t.Fatalf("Claim(3) after auxSpill recovery: claimed=%v err=%v, want claimed=true", c3.Claimed(), err)
		}
	})
}

type toggleFailAuxFS struct {
	sys.FileStore
	fail *atomic.Bool
	err  error
}

func (f *toggleFailAuxFS) Open(name string) (sys.File, error) {
	if f.fail.Load() && strings.HasSuffix(name, ".tmp") {
		return nil, f.err
	}
	return f.FileStore.Open(name)
}
