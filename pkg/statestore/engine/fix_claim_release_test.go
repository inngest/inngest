package engine

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// writeClaimRenewRecord appends a RecClaimFinalization for a token that
// already has the claim, with a later expiry.  WAL files can contain this
// record, and replay must renew the claim from it.  the claim table does not
// change until a replay reads the record.
func writeClaimRenewRecord(ctx context.Context, eng *Engine, md statev2.Metadata, token uint64, expiresAtMS int64) error {
	ck := claimKeyForMetadata(md)
	eng.walCkptMu.RLock()
	sa, err := eng.stageWAL(nil, md.ID.RunID, wal.RecClaimFinalization, encodeWALClaimFinalization(ck, token, expiresAtMS))
	eng.walCkptMu.RUnlock()
	if err != nil {
		return err
	}
	return eng.finishWAL(ctx, nil, sa)
}

// hotClaimEntry returns a copy of the hot claim table entry for md.
func hotClaimEntry(t *testing.T, eng *Engine, md statev2.Metadata) (claimEntry, bool) {
	t.Helper()
	ck := claimKeyForMetadata(md)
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
func requireClaimHeld(t *testing.T, eng *Engine, md statev2.Metadata, when string) {
	t.Helper()
	other, err := eng.ClaimFinalization(context.Background(), md)
	if err != nil {
		t.Fatalf("ClaimFinalization %s: %v", when, err)
	}
	if other.Claimed() {
		t.Fatalf("a second ClaimFinalization took the committed claim %s", when)
	}
}

// TestFixClaimRelease_ReplayOfRenewRecord checks that a restart replays a
// second RecClaimFinalization for the same token as a renew of the claim.
func TestFixClaimRelease_ReplayOfRenewRecord(t *testing.T) {
	for _, committed := range []bool{true, false} {
		name := "uncommitted"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			m := newLeftoverTestEngine(t, 9700)
			md := statev2.Metadata{ID: makeFenceTestRunID(9701)}
			claim, err := m.eng.ClaimFinalization(ctx, md)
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
func requireAuxClaimActive(t *testing.T, eng *Engine, md statev2.Metadata, token uint64, when string) {
	t.Helper()
	ck := claimKeyForMetadata(md)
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
func releaseWaiting(m *markerTestEngine, md statev2.Metadata, token uint64) (finish func() error) {
	staged := make(chan uint64, 1)
	gate := make(chan struct{})
	m.holdUncommitted(staged, gate)
	m.commit.Store(false)
	relErr := make(chan error, 1)
	go func() {
		relErr <- m.eng.ReleaseFinalizationByID(context.Background(), md, token)
	}()
	<-staged
	return func() error {
		close(gate)
		return <-relErr
	}
}

// markSpilling marks the hot claim of md as part of a spill to the aux spill
// store that has not finished, and returns the entry that the spill writes.
func markSpilling(t *testing.T, eng *Engine, md statev2.Metadata) spilledClaimEntry {
	t.Helper()
	ck := claimKeyForMetadata(md)
	st := eng.claims.stripeFor(ck)
	st.mu.Lock()
	defer st.mu.Unlock()
	slot := st.findSlotLocked(ck)
	if slot == NilSlot {
		t.Fatalf("no hot claim for run %s", md.ID.RunID)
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
func waitLifecycleWriter(t *testing.T, eng *Engine, md statev2.Metadata) {
	t.Helper()
	mu := &eng.lifecycleMu.stripes[uint32(eng.index.SprigFor(md.ID.RunID))&lifecycleStripeMask].mu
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

// TestFixClaimRelease_ReleaseDuringSpillWaitsForCommit checks that a release
// of a claim with a spill in flight, or with an override of an older token in
// flight, keeps the committed claim until the release record commits.  a
// snapshot and a WAL reclaim during the wait keep the claim, and a truncate of
// the release record leaves the claim taken.
func TestFixClaimRelease_ReleaseDuringSpillWaitsForCommit(t *testing.T) {
	t.Run("spilling", func(t *testing.T) {
		ctx := context.Background()
		m := newLeftoverTestEngine(t, 9720)
		md := statev2.Metadata{ID: makeFenceTestRunID(9721)}
		claim, err := m.eng.ClaimFinalization(ctx, md)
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
		m := newLeftoverTestEngine(t, 9730)
		md := statev2.Metadata{ID: makeFenceTestRunID(9731)}
		first, err := m.eng.ClaimFinalization(ctx, md)
		if err != nil || !first.Claimed() {
			t.Fatalf("ClaimFinalization: claimed=%v err=%v", first.Claimed(), err)
		}
		firstToken := m.claimToken(t, md)
		firstCand := markSpilling(t, m.eng, md)
		if err := m.eng.ReleaseFinalizationByID(ctx, md, firstToken); err != nil {
			t.Fatalf("ReleaseFinalizationByID: %v", err)
		}
		claim, err := m.eng.ClaimFinalization(ctx, md)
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
		m := newLeftoverTestEngine(t, 9740)
		md := statev2.Metadata{ID: makeFenceTestRunID(9741)}
		claim, err := m.eng.ClaimFinalization(ctx, md)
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
			relErr <- m.eng.ReleaseFinalizationByID(ctx, md, token)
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

// TestFixClaimRelease_BoundedRebuildKeepsTailUncommitted checks that a bounded
// rebuild replays a release or a renew record above the commit point as an
// uncommitted record.  it does not write the aux spill store, and a WAL
// reclaim and a truncate of the record leave the committed claim.
func TestFixClaimRelease_BoundedRebuildKeepsTailUncommitted(t *testing.T) {
	cases := []struct {
		name  string
		spill bool
		op    func(ctx context.Context, m *markerTestEngine, md statev2.Metadata, token uint64) error
	}{
		{
			name: "release of a hot claim",
			op: func(ctx context.Context, m *markerTestEngine, md statev2.Metadata, token uint64) error {
				return m.eng.ReleaseFinalizationByID(ctx, md, token)
			},
		},
		{
			name:  "release of a spilled claim",
			spill: true,
			op: func(ctx context.Context, m *markerTestEngine, md statev2.Metadata, token uint64) error {
				return m.eng.ReleaseFinalizationByID(ctx, md, token)
			},
		},
		{
			name: "renew record",
			op: func(ctx context.Context, m *markerTestEngine, md statev2.Metadata, token uint64) error {
				return writeClaimRenewRecord(ctx, m.eng, md, token, m.clk.NowMS()+(3*time.Hour).Milliseconds())
			},
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(9750 + 10*i)
			m := newLeftoverTestEngine(t, seed)
			md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}
			claim, err := m.eng.ClaimFinalization(ctx, md)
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

// TestFixClaimRelease_RestartReplaysUncommittedRelease checks that a restart
// replays a release above the commit point the same as a release that waits
// for its commit.  the claim stays taken until the record commits, and a
// truncate of the record leaves the claim taken.
func TestFixClaimRelease_RestartReplaysUncommittedRelease(t *testing.T) {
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
			m := newLeftoverTestEngine(t, seed)
			md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}
			claim, err := m.eng.ClaimFinalization(ctx, md)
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
			requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseFinalizationByID(ctx, md, token))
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
				again, err := m.eng.ClaimFinalization(ctx, md)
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

// TestFixClaimRelease_CommittedReleasePinsRecordUntilApplied checks that a
// release record stays above the WAL checkpoint after it commits and before the
// release reaches the claim table.  without that, a WAL reclaim in that time
// spills the claim as active, and a restart from the new checkpoint does not
// replay the release, so the released claim is taken again.
func TestFixClaimRelease_CommittedReleasePinsRecordUntilApplied(t *testing.T) {
	ctx := context.Background()
	m := newLeftoverTestEngine(t, 9860)
	md := statev2.Metadata{ID: makeFenceTestRunID(9861)}
	claim, err := m.eng.ClaimFinalization(ctx, md)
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
	if err := m.eng.ReleaseFinalizationByID(ctx, md, token); err != nil {
		t.Fatalf("ReleaseFinalizationByID: %v", err)
	}
	if relLSN == 0 || cpLSN > relLSN {
		t.Fatalf("CheckpointLSN = %d after the release record %d committed and before the release applied it, want <= %d", cpLSN, relLSN, relLSN)
	}
	if got := m.eng.CheckpointLSN(); got <= relLSN {
		t.Fatalf("CheckpointLSN = %d after the release applied its record, want > %d", got, relLSN)
	}
	again, err := m.eng.ClaimFinalization(ctx, md)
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

// TestFixClaimRelease_FailedWaitKeepsClaim checks that a release whose wait
// for the commit fails changes nothing outside the WAL.  the claim stays
// taken, and the aux spill store gets no release for the token.  a truncate
// of the release record leaves the claim, and a later commit of the record
// frees the claim at the next ClaimFinalization.
func TestFixClaimRelease_FailedWaitKeepsClaim(t *testing.T) {
	type fixture struct {
		m      *markerTestEngine
		md     statev2.Metadata
		token  uint64
		finish func()
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, m *markerTestEngine, md statev2.Metadata, seed uint64) (token uint64, finish func())
	}{
		{
			name: "hot",
			setup: func(t *testing.T, m *markerTestEngine, md statev2.Metadata, seed uint64) (uint64, func()) {
				return m.claimToken(t, md), func() {}
			},
		},
		{
			name: "spilling",
			setup: func(t *testing.T, m *markerTestEngine, md statev2.Metadata, seed uint64) (uint64, func()) {
				cand := markSpilling(t, m.eng, md)
				return cand.Token, func() {
					finishSpill(t, m.eng, cand)
					requireAuxClaimActive(t, m.eng, md, cand.Token, "after the spill ended")
				}
			},
		},
		{
			name: "override pending",
			setup: func(t *testing.T, m *markerTestEngine, md statev2.Metadata, seed uint64) (uint64, func()) {
				ctx := context.Background()
				firstCand := markSpilling(t, m.eng, md)
				if err := m.eng.ReleaseFinalizationByID(ctx, md, firstCand.Token); err != nil {
					t.Fatalf("ReleaseFinalizationByID: %v", err)
				}
				claim, err := m.eng.ClaimFinalization(ctx, md)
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
			setup: func(t *testing.T, m *markerTestEngine, md statev2.Metadata, seed uint64) (uint64, func()) {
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
	start := func(t *testing.T, seed uint64, setup func(*testing.T, *markerTestEngine, statev2.Metadata, uint64) (uint64, func())) fixture {
		ctx := context.Background()
		m := newLeftoverTestEngine(t, seed)
		md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}
		claim, err := m.eng.ClaimFinalization(ctx, md)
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
				requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseFinalizationByID(ctx, f.md, f.token))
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
				other, err := m.eng.ClaimFinalization(ctx, f.md)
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
		requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseFinalizationByID(ctx, f.md, f.token))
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

// TestFixClaimRelease_FailedWaitThenReclaimKeepsClaim checks that a WAL
// reclaim after a release with a failed wait keeps the committed claim, so a
// truncate of the release record leaves the claim taken.
func TestFixClaimRelease_FailedWaitThenReclaimKeepsClaim(t *testing.T) {
	ctx := context.Background()
	seed := uint64(13100)
	m := newLeftoverTestEngine(t, seed)
	md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}
	claim, err := m.eng.ClaimFinalization(ctx, md)
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, seed+2)
	term, committed, _, hash := m.eng.WALState()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseFinalizationByID(ctx, md, token))
	if got := m.eng.CommittedLSN(); got != committed {
		t.Fatalf("CommittedLSN = %d, want %d", got, committed)
	}
	if _, err := m.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}

	m.rollBackTo(t, term, committed, hash)
	requireClaimHeld(t, m.eng, md, "after rollback of the uncommitted release")
}

// TestFixClaimRelease_FailedWaitThenSnapshotKeepsClaim checks that a snapshot
// at the commit point after a release with a failed wait has the committed
// claim.  a follower that installs the snapshot then has the claim.
func TestFixClaimRelease_FailedWaitThenSnapshotKeepsClaim(t *testing.T) {
	ctx := context.Background()
	seed := uint64(13150)
	m := newLeftoverTestEngine(t, seed)
	md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}
	claim, err := m.eng.ClaimFinalization(ctx, md)
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, seed+2)
	_, committed, _, _ := m.eng.WALState()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseFinalizationByID(ctx, md, token))
	if got := m.eng.CommittedLSN(); got != committed {
		t.Fatalf("CommittedLSN = %d, want %d", got, committed)
	}
	if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	requireAuxClaimActive(t, m.eng, md, token, "in the snapshot at the commit point")
}

// TestFixClaimRelease_ReplayUncommittedReclaimPreservesCommittedClaim checks
// that replaying [Claim(tok1)@1, Release(tok1)@2, Claim(tok2)@3] with persisted
// commit = 1 keeps the committed claim (tok1, walLSN=1) intact for snapshots,
// WAL reclaim, and truncation, and applies Release(tok1) then Claim(tok2) in
// LSN order if the tail later commits.
func TestFixClaimRelease_ReplayUncommittedReclaimPreservesCommittedClaim(t *testing.T) {
	for _, outcome := range []string{"snapshot_and_truncate", "commit_advances_in_order"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(13200)
			if outcome == "commit_advances_in_order" {
				seed = 13250
			}
			m := newLeftoverTestEngine(t, seed)
			md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}

			claim1, err := m.eng.ClaimFinalization(ctx, md)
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
			requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseFinalizationByID(ctx, md, tok1))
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
			if err := m.eng.ReleaseFinalizationByID(ctx, md, tok2); err != nil {
				t.Fatalf("ReleaseFinalizationByID(tok2): %v", err)
			}
			claim3, err := m.eng.ClaimFinalization(ctx, md)
			if err != nil || !claim3.Claimed() {
				t.Fatalf("ClaimFinalization after releasing tok2: claimed=%v err=%v", claim3.Claimed(), err)
			}
		})
	}
}

// requireNoActiveAuxClaim checks that the aux spill store does not have the
// claim of md with token as active.
func requireNoActiveAuxClaim(t *testing.T, eng *Engine, md statev2.Metadata, token uint64, when string) {
	t.Helper()
	ck := claimKeyForMetadata(md)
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

// TestFixClaimRelease_SnapshotWaitsForCommittedRelease checks that a snapshot
// at the LSN of a committed release waits until the release reaches the claim
// table.  without that, the snapshot seals the released claim as active.
func TestFixClaimRelease_SnapshotWaitsForCommittedRelease(t *testing.T) {
	ctx := context.Background()
	m := newLeftoverTestEngine(t, 9600)
	md := statev2.Metadata{ID: makeFenceTestRunID(9601)}
	claim, err := m.eng.ClaimFinalization(ctx, md)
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
	if err := m.eng.ReleaseFinalizationByID(ctx, md, token); err != nil {
		t.Fatalf("ReleaseFinalizationByID: %v", err)
	}
	if !sealedEarly {
		if err := <-snapErr; err != nil {
			t.Fatalf("FlushDirtyForSnapshot: %v", err)
		}
	}
	requireNoActiveAuxClaim(t, m.eng, md, token, "after the release")
}

// TestFixClaimRelease_SpillKeepsReleasePendingClaimHot checks that a spill of a
// claim whose release waits for its commit keeps the claim in the claim table,
// so the release applies to the hot claim after the commit.
func TestFixClaimRelease_SpillKeepsReleasePendingClaimHot(t *testing.T) {
	ctx := context.Background()
	m := newLeftoverTestEngine(t, 9620)
	md := statev2.Metadata{ID: makeFenceTestRunID(9621)}
	claim, err := m.eng.ClaimFinalization(ctx, md)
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
	other, err := m.eng.ClaimFinalization(ctx, md)
	if err != nil || !other.Claimed() {
		t.Fatalf("ClaimFinalization after the release committed: claimed=%v err=%v", other.Claimed(), err)
	}
	requireNoActiveAuxClaim(t, m.eng, md, token, "after the release applied")
}

// TestFixClaimRelease_AuxErrorAfterCommitParksRelease checks that a committed
// release whose write to the aux spill store fails keeps its WAL pin and
// stays parked, so a later call writes the release to the aux spill store.
func TestFixClaimRelease_AuxErrorAfterCommitParksRelease(t *testing.T) {
	errInjected := errors.New("injected aux write error")
	cases := []struct {
		name  string
		setup func(t *testing.T, m *markerTestEngine, md statev2.Metadata)
	}{
		{
			name: "aux only",
			setup: func(t *testing.T, m *markerTestEngine, md statev2.Metadata) {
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
			setup: func(t *testing.T, m *markerTestEngine, md statev2.Metadata) {
				_, committed, _, _ := m.eng.WALState()
				if err := m.eng.FlushDirtyForSnapshot(context.Background(), committed, 0); err != nil {
					t.Fatalf("FlushDirtyForSnapshot: %v", err)
				}
			},
		},
		{
			name: "spilled while the release waits",
			setup: func(t *testing.T, m *markerTestEngine, md statev2.Metadata) {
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
			m := newLeftoverTestEngine(t, seed)
			md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}
			claim, err := m.eng.ClaimFinalization(ctx, md)
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}
			token := m.claimToken(t, md)
			m.fillCommittedWAL(t, ctx, seed+2)
			tc.setup(t, m, md)
			if i < 2 {
				m.auxFS.InjectWriteError(errInjected, 1)
			}

			if err := m.eng.ReleaseFinalizationByID(ctx, md, token); !errors.Is(err, errInjected) {
				t.Fatalf("ReleaseFinalizationByID = %v, want the aux write error", err)
			}
			_, relLSN, _, _ := m.eng.WALState()
			if m.eng.CommittedLSN() < relLSN {
				t.Fatalf("release record %d did not commit", relLSN)
			}
			if parked, pins := parkedRelease(m.eng, relLSN); !parked || pins != 1 {
				t.Fatalf("release record %d after the aux write error: parked=%v pins=%d, want parked with 1 pin", relLSN, parked, pins)
			}

			other, err := m.eng.ClaimFinalization(ctx, md)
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

// TestFixClaimRelease_SnapshotSeesReleaseCommittedBeforeItsPin checks that a
// snapshot waits for a release record that commits after the release stages it
// and before the release adds its pin.  the test holds the same locks as the
// release between those two steps.
func TestFixClaimRelease_SnapshotSeesReleaseCommittedBeforeItsPin(t *testing.T) {
	ctx := context.Background()
	m := newLeftoverTestEngine(t, 9680)
	md := statev2.Metadata{ID: makeFenceTestRunID(9681)}
	claim, err := m.eng.ClaimFinalization(ctx, md)
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, 9682)

	ck := claimKeyForMetadata(md)
	st := m.eng.claims.stripeFor(ck)
	m.eng.walCkptMu.RLock()
	st.mu.Lock()
	sa, err := m.eng.stageWAL(nil, md.ID.RunID, wal.RecReleaseFinalization, encodeWALReleaseFinalization(ck, token))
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
	if err := m.eng.releaseFinalizationOnce(ctx, md.ID.RunID, ck, token, &staged); err != nil {
		t.Fatalf("apply the release: %v", err)
	}
	m.eng.removePendingClaimRelease(relLSN)
	if err := <-snapErr; err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	requireNoActiveAuxClaim(t, m.eng, md, token, "after the release")
}

// TestFixClaimRelease_SnapshotWakesOnParkedClaimCommit verifies that
// FlushDirtyForSnapshot wakes up when a parked claim release commits rather
// than blocking indefinitely on claimReleaseWaitCh.
func TestFixClaimRelease_SnapshotWakesOnParkedClaimCommit(t *testing.T) {
	ctx := context.Background()
	m := newLeftoverTestEngine(t, 9720)
	md := statev2.Metadata{ID: makeFenceTestRunID(9721)}
	claim, err := m.eng.ClaimFinalization(ctx, md)
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	m.fillCommittedWAL(t, ctx, 9722)

	m.commit.Store(false)
	requireOutcomeUnknown(t, "ReleaseFinalizationByID", m.eng.ReleaseFinalizationByID(ctx, md, token))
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

// TestFixClaimRelease_FailedSpillOverrideRetried verifies that when the
// IsReleased:true override write fails after an initial SpillClaims persisted
// IsReleased:false, the override is retained and drained on retry.
func TestFixClaimRelease_FailedSpillOverrideRetried(t *testing.T) {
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
			m := newLeftoverTestEngine(t, seed)
			md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}
			claim, err := m.eng.ClaimFinalization(ctx, md)
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}
			cand := markSpilling(t, m.eng, md)

			if tc.name == "commitSpilledClaimsLocked" {
				if err := m.eng.ReleaseFinalizationByID(ctx, md, cand.Token); err != nil {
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
