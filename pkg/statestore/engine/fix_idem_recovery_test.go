package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
)

func (h *replayDiffHarness) mustOpen() {
	h.t.Helper()
	if err := h.open(); err != nil {
		h.t.Fatalf("open: %v", err)
	}
}

func (h *replayDiffHarness) crashAndReopen() {
	h.t.Helper()
	h.crash()
	h.mustOpen()
}

func (h *replayDiffHarness) mustCreate(id statev2.ID, key string, fnVer int) {
	h.t.Helper()
	if _, err := h.eng.Create(h.ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: fnVer, Idempotency: key}),
		},
		Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"v":%d}`, fnVer))},
	}); err != nil {
		h.t.Fatalf("Create(%s, %q): %v", h.runName(id), key, err)
	}
}

func (h *replayDiffHarness) mustMigrate(id statev2.ID, key string, fnVer int) {
	h.t.Helper()
	if err := h.eng.Migrate(h.ctx, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: fnVer, Idempotency: key}),
		},
		Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"m":%d}`, fnVer))},
	}); err != nil {
		h.t.Fatalf("Migrate(%s, %q): %v", h.runName(id), key, err)
	}
}

// sealWAL writes and deletes filler runs so the WAL segments with every
// earlier record are sealed and ReclaimWAL can drop them.
func (h *replayDiffHarness) sealWAL() {
	h.t.Helper()
	for i := 0; i < 8; i++ {
		pad := json.RawMessage(`{"pad":` + string(makeIncompressibleJSONString(h.rng, 1500)) + `}`)
		id := h.newRunID()
		if _, err := h.eng.Create(h.ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: fmt.Sprintf("filler-%d", h.opSeq)}),
			},
			Events: []json.RawMessage{pad},
		}); err != nil {
			h.t.Fatalf("filler Create: %v", err)
		}
		h.opSeq++
		if err := h.eng.Delete(h.ctx, id); err != nil {
			h.t.Fatalf("filler Delete: %v", err)
		}
	}
}

func (h *replayDiffHarness) implicitOf(id statev2.ID) replayDiffIdem {
	h.t.Helper()
	got, err := lookupIdemDigest(h.eng, implicitIdemKey(id.Tenant.AccountID, id.FunctionID, id.RunID))
	if err != nil {
		h.t.Fatalf("implicit lookup: %v", err)
	}
	return got
}

func (h *replayDiffHarness) explicitOf(key string) replayDiffIdem {
	h.t.Helper()
	ie, err := h.eng.LookupIdempotency(h.ctx, h.allIDs[0], key)
	if err != nil {
		h.t.Fatalf("LookupIdempotency(%q): %v", key, err)
	}
	if ie == nil {
		return replayDiffIdem{}
	}
	return replayDiffIdem{
		present:     true,
		runID:       ie.RunID,
		isTombstone: ie.IsTombstone,
	}
}

// TestFixReplayCreateIgnoresLaterSpilledKey replays a Create whose key a
// later run took over after 24h and whose entry is on disk.  replay must build
// the first run under its own RunID and not under the RunID it finds on disk.
func TestFixReplayCreateIgnoresLaterSpilledKey(t *testing.T) {
	h := newReplayDiffHarness(t, 9101, false, true)
	h.mustOpen()
	first := h.newRunID()
	h.mustCreate(first, "K", 1)
	if _, err := h.eng.SaveStep(h.ctx, first, "a", []byte(`"first"`)); err != nil {
		t.Fatalf("SaveStep(first): %v", err)
	}
	h.clock.Advance(25 * time.Hour)
	second := h.newRunID()
	h.mustCreate(second, "K", 2)
	if _, err := h.eng.SaveStep(h.ctx, second, "b", []byte(`"second"`)); err != nil {
		t.Fatalf("SaveStep(second): %v", err)
	}
	h.clock.Advance(2 * time.Millisecond)
	if _, _, err := h.eng.SpillAux(); err != nil {
		t.Fatalf("SpillAux: %v", err)
	}
	want, err := h.snapshot(h.eng)
	if err != nil {
		t.Fatalf("live snapshot: %v", err)
	}
	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	got, err := h.snapshot(h.eng)
	if err != nil {
		t.Fatalf("recovered snapshot: %v", err)
	}
	if d := h.diff(want, got); d != "" {
		t.Fatalf("recovered state differs from live state: %s", d)
	}
	if !got.runs[first.RunID].exists || got.runs[first.RunID].steps["a"] != `"first"` {
		t.Fatalf("first run after crash = %+v, want its own step", got.runs[first.RunID])
	}
}

// TestFixDeleteTombstoneKeepsLiveExpiryAfterCrash deletes a run whose
// implicit key already has a tombstone.  live Delete keeps that tombstone's
// expiry, and recovery must keep the same expiry.
func TestFixDeleteTombstoneKeepsLiveExpiryAfterCrash(t *testing.T) {
	h := newReplayDiffHarness(t, 9102, false, false)
	h.mustOpen()
	run := h.newRunID()
	h.mustMigrate(run, "", 1)
	if err := h.eng.Delete(h.ctx, run); err != nil {
		t.Fatalf("Delete #1: %v", err)
	}
	h.clock.Advance(10 * time.Hour)
	h.mustMigrate(run, "K", 2)
	if err := h.eng.Delete(h.ctx, run); err != nil {
		t.Fatalf("Delete #2: %v", err)
	}
	// the first tombstone expires here.  the tombstone for K does not.
	h.clock.Advance(20 * time.Hour)
	wantImp := h.implicitOf(run)
	wantK := h.explicitOf("K")
	if wantImp.present || !wantK.isTombstone {
		t.Fatalf("live implicit=%+v K=%+v, want implicit expired and K tombstoned", wantImp, wantK)
	}

	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	if got := h.implicitOf(run); got != wantImp {
		t.Fatalf("implicit key after crash = %s, live = %s", h.idemString(got), h.idemString(wantImp))
	}
	if got := h.explicitOf("K"); got != wantK {
		t.Fatalf("key K after crash = %s, live = %s", h.idemString(got), h.idemString(wantK))
	}
	if _, err := h.eng.Create(h.ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     run,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 3}),
		},
	}); err != nil {
		t.Fatalf("Create(run, \"\") after crash = %v, want nil as on the live engine", err)
	}
}

// TestFixMigrateKeepsImplicitKeyAfterReclaim migrates a run created without a
// key to an explicit key, then lets the WAL drop the Create record.  the
// implicit key still maps to the run, so after a crash a Delete must tombstone
// it and the deleted run must not come back through Create.
func TestFixMigrateKeepsImplicitKeyAfterReclaim(t *testing.T) {
	for _, withCold := range []bool{false, true} {
		name := "wal_only"
		if withCold {
			name = "wal_cold"
		}
		t.Run(name, func(t *testing.T) {
			h := newReplayDiffHarness(t, 9103, withCold, false)
			h.mustOpen()
			run := h.newRunID()
			h.mustCreate(run, "", 1)
			h.sealWAL()
			h.mustMigrate(run, "K", 2)
			if withCold {
				if err := h.eng.FlushRun(run.RunID); err != nil {
					t.Fatalf("FlushRun: %v", err)
				}
			}
			h.sealWAL()
			if n, err := h.eng.ReclaimWAL(0); err != nil || n == 0 {
				t.Fatalf("ReclaimWAL = (%d, %v), want the Create record dropped", n, err)
			}
			want := h.implicitOf(run)
			if !want.present || want.isTombstone || want.runID != run.RunID {
				t.Fatalf("live implicit key = %s, want live entry for the run", h.idemString(want))
			}

			h.crashAndReopen()
			defer func() { _ = h.eng.Close() }()
			if got := h.implicitOf(run); got != want {
				t.Fatalf("implicit key after crash = %s, live = %s", h.idemString(got), h.idemString(want))
			}
			if err := h.eng.Delete(h.ctx, run); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			h.clock.Advance(6 * time.Minute)
			_, err := h.eng.Create(h.ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     run,
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 3}),
				},
			})
			if !errors.Is(err, state.ErrIdentifierTombstone) {
				t.Fatalf("Create of the deleted run = %v, want ErrIdentifierTombstone", err)
			}
		})
	}
}

// waitForBlockedGoroutine waits until a goroutine whose stack has every
// frame in frames exists.
func waitForBlockedGoroutine(t *testing.T, frames ...string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			match := true
			for _, f := range frames {
				if !strings.Contains(g, f) {
					match = false
					break
				}
			}
			if match {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no goroutine blocked in %v", frames)
}

// TestFixDeleteRacingSpillKeepsTombstone moves a run's key to disk while
// Delete waits between its disk lookup and its locks.  Delete must still
// tombstone the key, live and after a crash, or Create brings the run back
// once its RunIndex tombstone ages out.
func TestFixDeleteRacingSpillKeepsTombstone(t *testing.T) {
	h := newReplayDiffHarness(t, 9104, false, true)
	h.mustOpen()
	run := h.newRunID()
	h.mustCreate(run, "K", 1)
	h.clock.Advance(2 * time.Millisecond)

	h.eng.walCkptMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- h.eng.Delete(h.ctx, run)
	}()
	waitForBlockedGoroutine(t, "(*Engine).Delete", "(*RWMutex).RLock")
	idemSpilled, _, err := h.eng.SpillAux()
	h.eng.walCkptMu.Unlock()
	if err != nil {
		t.Fatalf("SpillAux: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if idemSpilled == 0 {
		t.Fatalf("SpillAux moved no key to disk while Delete waited")
	}

	check := func(phase string) {
		t.Helper()
		got := h.explicitOf("K")
		if !got.present || !got.isTombstone || got.runID != run.RunID {
			t.Fatalf("%s: key K = %s, want tombstone for the deleted run", phase, h.idemString(got))
		}
		_, err := h.eng.Create(h.ctx, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     h.newRunID(),
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K"}),
			},
		})
		if !errors.Is(err, state.ErrIdentifierTombstone) {
			t.Fatalf("%s: Create with K = %v, want ErrIdentifierTombstone", phase, err)
		}
		if ex, err := h.eng.Exists(h.ctx, run); err != nil || ex {
			t.Fatalf("%s: Exists(deleted run) = (%v, %v), want (false, nil)", phase, ex, err)
		}
	}
	h.clock.Advance(6 * time.Minute)
	check("live")
	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()
	check("after crash")
}

// TestFixColdIdemRecoveryPreservesSpilledTombstoneOnRunIDReuse verifies that
// recoverFromDisk checks auxSpill before restoring deferred cold/WAL idempotency
// entries: Create(R1, "K1") -> Delete(R1) -> Create(R1, "K2") -> FlushRun(R1),
// with "K1"'s tombstone spilled into auxSpill during replay, must keep "K1"
// tombstoned after crash recovery instead of resurrecting it as live.
func TestFixColdIdemRecoveryPreservesSpilledTombstoneOnRunIDReuse(t *testing.T) {
	h := newFix2Env(t, 9105,
		WithMaxIdemEntries(64),
		WithAuxSpillAge(time.Millisecond),
	)
	h.open()

	r1 := h.newID()
	h.create(r1, "K1", []byte(`"v1"`))
	if err := h.eng.Delete(h.ctx, r1); err != nil {
		t.Fatalf("Delete(R1): %v", err)
	}
	// Advance past RunIndex tombstone TTL (5m) so R1 can be reused cleanly,
	// while K1's 24h idempotency tombstone remains active.
	h.clock.Advance(6 * time.Minute)
	h.create(r1, "K2", []byte(`"v2"`))
	if err := h.eng.FlushRun(r1.RunID); err != nil {
		t.Fatalf("FlushRun(R1): %v", err)
	}

	// Create 6 runs whose explicit keys hash to the same idemStripe as "K1" so
	// during WAL replay "K1"'s tombstone is forced to spill out of the 4-slot
	// hot stripe into auxSpill before recoverFromDisk processes coldIdems.
	k1Stripe := auxStripeIndex(explicitIdemKey(h.acct, "K1"))
	colliders := 0
	for n := 0; colliders < 6; n++ {
		cand := fmt.Sprintf("collide-%d", n)
		if auxStripeIndex(explicitIdemKey(h.acct, cand)) != k1Stripe {
			continue
		}
		h.clock.Advance(time.Millisecond)
		h.create(h.newID(), cand, []byte(`"c"`))
		colliders++
	}

	h.crashAndReopen()
	defer func() { _ = h.eng.Close() }()

	ie, err := h.eng.LookupIdempotency(h.ctx, r1, "K1")
	if err != nil {
		t.Fatalf("LookupIdempotency(K1): %v", err)
	}
	if ie == nil || !ie.IsTombstone || ie.RunID != r1.RunID {
		t.Fatalf("LookupIdempotency(K1) after crash = %+v, want tombstone for %s", ie, r1.RunID)
	}

	ie2, err := h.eng.LookupIdempotency(h.ctx, r1, "K2")
	if err != nil {
		t.Fatalf("LookupIdempotency(K2): %v", err)
	}
	if ie2 == nil || ie2.IsTombstone || ie2.RunID != r1.RunID {
		t.Fatalf("LookupIdempotency(K2) after crash = %+v, want live for %s", ie2, r1.RunID)
	}

	r2 := h.newID()
	_, err = h.eng.Create(h.ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     r2,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K1"}),
		},
	})
	if !errors.Is(err, state.ErrIdentifierTombstone) {
		t.Fatalf("Create(R2, K1) after crash = %v, want ErrIdentifierTombstone", err)
	}
}

// TestFixColdIdemRecoverySkipsStaleColdSnapshotAfterWALDeleteAndReuse covers
// the case where gen-1 (R1, "K1") is still live on cold disk while gen-2
// Delete(R1) and gen-3 Create(R1, "K2") exist only in the WAL. On recovery,
// recoverFromDisk must skip gen-1's stale cold idempotency key via the WAL
// delete set without probing auxSpill, keeping "K1" tombstoned while
// preserving "K2" as live.
func TestFixColdIdemRecoverySkipsStaleColdSnapshotAfterWALDeleteAndReuse(t *testing.T) {
	for _, isMigration := range []bool{false, true} {
		name := "regular_delete"
		if isMigration {
			name = "migration_delete"
		}
		t.Run(name, func(t *testing.T) {
			h := newFix2Env(t, 9106,
				WithMaxIdemEntries(64),
				WithAuxSpillAge(time.Millisecond),
			)
			h.open()

			r1 := h.newID()
			h.create(r1, "K1", []byte(`"v1"`))
			if err := h.eng.FlushRun(r1.RunID); err != nil {
				t.Fatalf("FlushRun(R1 gen-1): %v", err)
			}

			// Delete R1 without flushing cold tombstones so gen-1 stays live on
			// cold disk while the delete and subsequent reuse live only in WAL.
			var delOpts []statev2.DeleteOption
			if isMigration {
				delOpts = append(delOpts, statev2.WithIsMigration())
			}
			if err := h.eng.Delete(h.ctx, r1, delOpts...); err != nil {
				t.Fatalf("Delete(R1): %v", err)
			}

			// Advance past RunIndex tombstone TTL (5m) and reuse R1 with K2 in
			// hot memory only (do not flush gen-2 to cold).
			h.clock.Advance(6 * time.Minute)
			h.create(r1, "K2", []byte(`"v2"`))

			// Force K1's stripe to spill during WAL replay so K1 is not in hot
			// idemStore when recoverFromDisk filters coldIdems.
			k1Stripe := auxStripeIndex(explicitIdemKey(h.acct, "K1"))
			for n, colliders := 0, 0; colliders < 6; n++ {
				cand := fmt.Sprintf("wal-reuse-collide-%d", n)
				if auxStripeIndex(explicitIdemKey(h.acct, cand)) != k1Stripe {
					continue
				}
				h.clock.Advance(time.Millisecond)
				h.create(h.newID(), cand, []byte(`"c"`))
				colliders++
			}

			h.crashAndReopen()
			defer func() { _ = h.eng.Close() }()

			// Because gen-1 was deleted in WAL, recoverFromDisk must skip its
			// stale cold key without probing auxSpill (watermark is 0 here).
			if got := h.eng.AuxSpillStats().DiskReads; got != 0 {
				t.Fatalf("recovery DiskReads = %d, want 0 (stale gen-1 cold key skipped via WAL delete set)", got)
			}

			ie1, err := h.eng.LookupIdempotency(h.ctx, r1, "K1")
			if err != nil {
				t.Fatalf("LookupIdempotency(K1): %v", err)
			}
			if ie1 == nil || !ie1.IsTombstone || ie1.RunID != r1.RunID {
				t.Fatalf("LookupIdempotency(K1) after delete + reuse crash = %+v, want tombstone for %s", ie1, r1.RunID)
			}

			ie2, err := h.eng.LookupIdempotency(h.ctx, r1, "K2")
			if err != nil {
				t.Fatalf("LookupIdempotency(K2): %v", err)
			}
			if ie2 == nil || ie2.IsTombstone || ie2.RunID != r1.RunID {
				t.Fatalf("LookupIdempotency(K2) after crash = %+v, want live for %s", ie2, r1.RunID)
			}
			h.mustStep(r1, []byte(`"v2"`))

			_, err = h.eng.Create(h.ctx, statev2.CreateState{
				Metadata: statev2.Metadata{
					ID:     h.newID(),
					Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 2, Idempotency: "K1"}),
				},
			})
			if !errors.Is(err, state.ErrIdentifierTombstone) {
				t.Fatalf("Create(R3, K1) after crash = %v, want ErrIdentifierTombstone", err)
			}
		})
	}
}
