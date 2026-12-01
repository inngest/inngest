package engine

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
)

// parkFS stops the first Rename of a file whose name starts with an armed
// prefix until the test resumes it.  the spill store renames a segment into
// place after it writes the snapshot of hot entries, so a parked Rename stops
// the spill between its snapshot and its publish.
type parkFS struct {
	sys.FileStore
	mu     sync.Mutex
	prefix string
	parked chan struct{}
	resume chan struct{}
}

func (p *parkFS) arm(prefix string) {
	p.mu.Lock()
	p.prefix = prefix
	p.parked = make(chan struct{})
	p.resume = make(chan struct{})
	p.mu.Unlock()
}

func (p *parkFS) Rename(oldName, newName string) error {
	p.mu.Lock()
	park := p.prefix != "" && strings.HasPrefix(oldName, p.prefix)
	parked, resume := p.parked, p.resume
	if park {
		p.prefix = ""
	}
	p.mu.Unlock()
	if park {
		close(parked)
		<-resume
	}
	return p.FileStore.Rename(oldName, newName)
}

func (h *replayDiffHarness) mustClaim(md statev2.Metadata, phase string) {
	h.t.Helper()
	cl, err := h.eng.ClaimFinalization(h.ctx, md)
	if err != nil {
		h.t.Fatalf("%s: ClaimFinalization: %v", phase, err)
	}
	if !cl.Claimed() {
		h.t.Fatalf("%s: ClaimFinalization claimed nothing for a released claim", phase)
	}
	if err := cl.Release(h.ctx); err != nil {
		h.t.Fatalf("%s: Release: %v", phase, err)
	}
}

// TestFixClaimReleasedDuringSpillIsNotStuck releases a claim while a spill
// that snapshotted it is writing its segment.  the released claim must be
// claimable at once, for the rest of its TTL, and after a crash.
func TestFixClaimReleasedDuringSpillIsNotStuck(t *testing.T) {
	for _, path := range []string{"spill_aux", "reclaim_wal"} {
		t.Run(path, func(t *testing.T) {
			h := newReplayDiffHarness(t, 9201, false, true)
			pfs := &parkFS{FileStore: h.spillFS}
			h.spill = pfs
			h.mustOpen()
			md := statev2.Metadata{
				ID:     h.newRunID(),
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "claim-K"}),
			}
			cl, err := h.eng.ClaimFinalization(h.ctx, md)
			if err != nil || !cl.Claimed() {
				t.Fatalf("ClaimFinalization = (%v, %v), want a claim", cl.Claimed(), err)
			}
			if path == "reclaim_wal" {
				h.sealWAL()
			}
			h.clock.Advance(2 * time.Millisecond)

			pfs.arm(auxSpillClaimPrefix)
			done := make(chan error, 1)
			go func() {
				if path == "spill_aux" {
					_, _, err := h.eng.SpillAux()
					done <- err
					return
				}
				_, err := h.eng.ReclaimWAL(0)
				done <- err
			}()
			select {
			case <-pfs.parked:
			case err := <-done:
				t.Fatalf("spill finished without writing a claim segment: %v", err)
			}
			if err := cl.Release(h.ctx); err != nil {
				t.Fatalf("Release during spill: %v", err)
			}
			close(pfs.resume)
			if err := <-done; err != nil {
				t.Fatalf("spill: %v", err)
			}
			if st := h.eng.AuxSpillStats(); st.ClaimEntries == 0 {
				t.Fatalf("spill wrote no claim entry: %+v", st)
			}

			h.mustClaim(md, "after spill")
			h.clock.Advance(23 * time.Hour)
			h.mustClaim(md, "23h later")
			h.crashAndReopen()
			defer func() { _ = h.eng.Close() }()
			h.mustClaim(md, "after crash")
		})
	}
}

// TestFixClaimReleaseMarkerCrash cuts power after a spill wrote a segment
// that shows a released claim as held and before it wrote the release marker.
// the WAL release record must still free the claim after recovery.
func TestFixClaimReleaseMarkerCrash(t *testing.T) {
	h := newReplayDiffHarness(t, 9203, false, true)
	pfs := &parkFS{FileStore: h.spillFS}
	h.spill = pfs
	h.mustOpen()
	md := statev2.Metadata{
		ID:     h.newRunID(),
		Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "claim-K"}),
	}
	cl, err := h.eng.ClaimFinalization(h.ctx, md)
	if err != nil || !cl.Claimed() {
		t.Fatalf("ClaimFinalization = (%v, %v), want a claim", cl.Claimed(), err)
	}
	h.clock.Advance(2 * time.Millisecond)

	pfs.arm(auxSpillClaimPrefix)
	done := make(chan error, 1)
	go func() {
		_, _, err := h.eng.SpillAux()
		done <- err
	}()
	<-pfs.parked
	if err := cl.Release(h.ctx); err != nil {
		t.Fatalf("Release during spill: %v", err)
	}
	snapshotResume := pfs.resume
	pfs.arm(auxSpillClaimPrefix)
	close(snapshotResume)
	<-pfs.parked

	old := h.eng
	h.pclk.Kill()
	h.walFS.Crash(sim.PowerLossDropAll)
	h.spillFS.Crash(sim.PowerLossDropAll)
	h.mustOpen()
	h.mustClaim(md, "after crash")
	h.clock.Advance(23 * time.Hour)
	h.mustClaim(md, "23h after crash")
	if err := h.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// the spill of the dead engine may now finish.  its files are no longer read.
	close(pfs.resume)
	if err := <-done; err != nil {
		t.Logf("dead engine spill after crash: %v", err)
	}
	old.AbandonAfterCrash()
}

// TestFixConcurrentClaimReleaseDuringSpill runs 400 claim and release cycles
// against a loop of SpillAux and ReclaimWAL that spills every claim older than
// 1ms.  no released claim may stay claimed, live or after a crash.
func TestFixConcurrentClaimReleaseDuringSpill(t *testing.T) {
	const (
		totalClaims = 400
		workers     = 16
	)
	h := newReplayDiffHarness(t, 9202, false, true)
	h.mustOpen()
	mds := make([]statev2.Metadata, totalClaims)
	for i := range mds {
		mds[i] = statev2.Metadata{
			ID:     h.newRunID(),
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("race-claim-%03d", i)}),
		}
	}

	stop := make(chan struct{})
	spillErr := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				spillErr <- nil
				return
			default:
			}
			h.clock.Advance(time.Millisecond)
			if _, _, err := h.eng.SpillAux(); err != nil {
				spillErr <- err
				return
			}
			if _, err := h.eng.ReclaimWAL(0); err != nil {
				spillErr <- err
				return
			}
		}
	}()

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < totalClaims; i += workers {
				cl, err := h.eng.ClaimFinalization(h.ctx, mds[i])
				if err != nil || !cl.Claimed() {
					errs <- fmt.Errorf("claim %d = (%v, %v)", i, cl.Claimed(), err)
					return
				}
				runtime.Gosched()
				if err := cl.Release(h.ctx); err != nil {
					errs <- fmt.Errorf("release %d: %w", i, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	if err := <-spillErr; err != nil {
		t.Fatalf("spill loop: %v", err)
	}
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if st := h.eng.AuxSpillStats(); st.ClaimEntries == 0 {
		t.Fatalf("the spill loop wrote no claim entry: %+v", st)
	}

	stuck := func(phase string) {
		t.Helper()
		n := 0
		for i := range mds {
			cl, err := h.eng.ClaimFinalization(h.ctx, mds[i])
			if err != nil {
				t.Fatalf("%s: ClaimFinalization(%d): %v", phase, i, err)
			}
			if !cl.Claimed() {
				n++
				continue
			}
			if err := cl.Release(h.ctx); err != nil {
				t.Fatalf("%s: Release(%d): %v", phase, i, err)
			}
		}
		if n > 0 {
			t.Fatalf("%s: %d of %d released claims are stuck", phase, n, totalClaims)
		}
	}
	stuck("live")
	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	stuck("after crash")
}

// TestFixSpilledClaimReleasePinsWALUntilOverrideDurable verifies Race A:
// when Release on an already-spilled claim has written RecReleaseFinalization
// to the WAL and is parked before persisting IsReleased:true to auxSpill,
// CheckpointLSN / ReclaimWAL must NOT advance past that release LSN, so a
// hard crash before SpillClaims completes still replays the release and frees
// the claim.
func TestFixSpilledClaimReleasePinsWALUntilOverrideDurable(t *testing.T) {
	h := newReplayDiffHarness(t, 9204, false, true)
	h.mustOpen()
	md := statev2.Metadata{
		ID:     h.newRunID(),
		Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "race-a-claim"}),
	}
	cl, err := h.eng.ClaimFinalization(h.ctx, md)
	if err != nil || !cl.Claimed() {
		t.Fatalf("ClaimFinalization = (%v, %v), want a claim", cl.Claimed(), err)
	}
	h.clock.Advance(2 * time.Millisecond)
	if _, claimsSpilled, err := h.eng.SpillAux(); err != nil || claimsSpilled == 0 {
		t.Fatalf("SpillAux = (%d, %v), want spilled claim", claimsSpilled, err)
	}

	beforeReleaseLSN := h.eng.wal.LastLSN()

	// Lock-step Release past hot-lookup (step 1) and auxSpill LookupClaim
	// (step 2) so it parks deterministically at step 5 (auxSpillMu.Lock right
	// AFTER stageWAL + addPendingClaimRelease + waitWAL, BEFORE SpillClaims).
	h.eng.walCkptMu.Lock()
	relDone := make(chan error, 1)
	go func() {
		relDone <- cl.Release(h.ctx)
	}()
	waitForBlockedGoroutine(t, "ClaimFinalization", "(*RWMutex).RLock")

	// Advance past step 1 (hot claimStore lookup) to step 2 (auxSpill LookupClaim).
	h.eng.auxSpillMu.Lock()
	h.eng.walCkptMu.Unlock()
	waitForBlockedGoroutine(t, "ClaimFinalization", "(*Mutex).Lock")

	// Advance past step 2 (LookupClaim) to step 3 (walCkptMu.RLock before stageWAL).
	h.eng.walCkptMu.Lock()
	h.eng.auxSpillMu.Unlock()
	waitForBlockedGoroutine(t, "ClaimFinalization", "(*RWMutex).RLock")

	// Advance past step 3 (stageWAL + addPendingClaimRelease) and step 4 (waitWAL)
	// to step 5 (auxSpillMu.Lock before SpillClaims).
	h.eng.auxSpillMu.Lock()
	h.eng.walCkptMu.Unlock()
	waitForBlockedGoroutine(t, "ClaimFinalization", "(*Mutex).Lock")

	releaseLSN := h.eng.wal.LastLSN()
	if releaseLSN <= beforeReleaseLSN {
		h.eng.auxSpillMu.Unlock()
		t.Fatalf("expected RecReleaseFinalization LSN > %d, got %d", beforeReleaseLSN, releaseLSN)
	}

	// Step 3: seal the WAL segment containing RecReleaseFinalization and verify
	// CheckpointLSN remains pinned at releaseLSN so WAL reclaim cannot drop it.
	h.sealWAL()
	if err := h.eng.wal.SealActiveSegment(); err != nil {
		h.eng.auxSpillMu.Unlock()
		t.Fatalf("SealActiveSegment: %v", err)
	}
	cp := h.eng.CheckpointLSN()
	if cp != releaseLSN {
		h.eng.auxSpillMu.Unlock()
		t.Fatalf("CheckpointLSN = %d, want %d (pinned by pending spilled-claim Release)", cp, releaseLSN)
	}
	if err := h.eng.wal.SetCheckpoint(h.eng.shardID, cp); err != nil {
		h.eng.auxSpillMu.Unlock()
		t.Fatalf("SetCheckpoint: %v", err)
	}
	if _, err := h.eng.wal.Reclaim(func(uint32) uint64 { return cp }, 0); err != nil {
		h.eng.auxSpillMu.Unlock()
		t.Fatalf("wal.Reclaim: %v", err)
	}

	// Step 4: hard crash BEFORE SpillClaims(IsReleased:true) ever runs.
	old := h.eng
	h.pclk.Kill()
	h.walFS.Crash(sim.PowerLossDropAll)
	h.spillFS.Crash(sim.PowerLossDropAll)

	h.mustOpen()
	h.mustClaim(md, "after crash")
	h.clock.Advance(23 * time.Hour)
	h.mustClaim(md, "23h after crash")
	if err := h.eng.Close(); err != nil {
		old.auxSpillMu.Unlock()
		t.Fatalf("Close: %v", err)
	}

	// Unblock the dead engine's Release goroutine now that reopened engine is closed.
	old.auxSpillMu.Unlock()
	if err := <-relDone; err != nil {
		t.Logf("dead engine release after crash: %v", err)
	}
	old.AbandonAfterCrash()
}

// TestFixClaimReacquireAndReleaseDuringS2Override verifies Race B:
// while the S2 IsReleased:true override write for T1 is parked in flight,
// ClaimFinalization #2 (T2) -> Release(T2) -> ClaimFinalization #3 (T3) must
// all succeed live without exposing S1's un-overridden T1 on disk, and once S2
// completes any released slot must be cleaned up cleanly.
func TestFixClaimReacquireAndReleaseDuringS2Override(t *testing.T) {
	h := newReplayDiffHarness(t, 9205, false, true)
	pfs := &parkFS{FileStore: h.spillFS}
	h.spill = pfs
	h.mustOpen()
	md := statev2.Metadata{
		ID:     h.newRunID(),
		Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "race-b-claim"}),
	}
	cl1, err := h.eng.ClaimFinalization(h.ctx, md)
	if err != nil || !cl1.Claimed() {
		t.Fatalf("ClaimFinalization #1 = (%v, %v), want a claim", cl1.Claimed(), err)
	}
	h.clock.Advance(2 * time.Millisecond)

	// Park S1 (snapshot of T1).
	pfs.arm(auxSpillClaimPrefix)
	spillDone := make(chan error, 1)
	go func() {
		_, _, err := h.eng.SpillAux()
		spillDone <- err
	}()
	select {
	case <-pfs.parked:
	case err := <-spillDone:
		t.Fatalf("SpillAux finished without S1 write: %v", err)
	}

	// Release T1 while S1 is in flight -> triggers S2 releasedOverrides write.
	if err := cl1.Release(h.ctx); err != nil {
		t.Fatalf("Release #1 during S1: %v", err)
	}
	s1Resume := pfs.resume
	pfs.arm(auxSpillClaimPrefix) // park S2
	close(s1Resume)
	select {
	case <-pfs.parked:
	case err := <-spillDone:
		t.Fatalf("SpillAux finished without S2 write: %v", err)
	}

	// S2 is now parked in flight while S1's T1 is already visible in auxSpill.
	// Claim #2 -> Release #2 -> Claim #3 -> Release #3 must all stay shielded
	// by overridePending in hot claimStore.
	cl2, err := h.eng.ClaimFinalization(h.ctx, md)
	if err != nil || !cl2.Claimed() {
		t.Fatalf("ClaimFinalization #2 during S2 = (%v, %v), want claimed", cl2.Claimed(), err)
	}
	if err := cl2.Release(h.ctx); err != nil {
		t.Fatalf("Release #2 during S2: %v", err)
	}
	cl3, err := h.eng.ClaimFinalization(h.ctx, md)
	if err != nil || !cl3.Claimed() {
		t.Fatalf("ClaimFinalization #3 during S2 = (%v, %v), want claimed (must not see stale S1 T1)", cl3.Claimed(), err)
	}
	if err := cl3.Release(h.ctx); err != nil {
		t.Fatalf("Release #3 during S2: %v", err)
	}

	// Let S2 finish; it must free the pinned released slot cleanly.
	close(pfs.resume)
	if err := <-spillDone; err != nil {
		t.Fatalf("SpillAux: %v", err)
	}
	if got := h.eng.claims.LiveCount(); got != 0 {
		t.Fatalf("hot claimStore LiveCount after S2 = %d, want 0", got)
	}

	h.mustClaim(md, "after S2")
	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	h.mustClaim(md, "after crash")
}
