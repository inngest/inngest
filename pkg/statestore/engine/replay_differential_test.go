package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/statestore"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

type replayDiffIdem struct {
	present     bool
	runID       ulid.ULID
	isTombstone bool
}

type replayDiffRun struct {
	exists   bool
	idem     string
	fnVer    int
	steps    map[string]string
	implicit replayDiffIdem
}

type replayDiffSnapshot struct {
	runs  map[ulid.ULID]replayDiffRun
	idems map[string]replayDiffIdem
}

// replayDiffHarness drives one seeded crash-differential run against a WAL
// engine with an optional cold tier and an optional aux spill store.
type replayDiffHarness struct {
	t        *testing.T
	ctx      context.Context
	clock    *sim.SimClock
	rng      *sim.Rand
	walFS    *sim.SimFS
	coldFS   *sim.SimFS
	spillFS  *sim.SimFS
	spill    sys.FileStore
	withCold bool
	acct     uuid.UUID
	env      uuid.UUID
	fn       uuid.UUID
	keys     []string
	pool     []statev2.ID
	allIDs   []statev2.ID
	history  []string
	stepSeq  int
	opSeq    int
	eng      *Engine
	pclk     *processClock
}

func (h *replayDiffHarness) open() error {
	pclk := newProcessClock(h.clock)
	opts := []Option{
		WithClock(pclk),
		WithArenaBytes(16 << 20),
		WithMaxRuns(512),
		WithKeyTTL(24 * time.Hour),
		WithClaimTTL(24 * time.Hour),
		WithWALStore(h.walFS, wal.WithSegmentBytes(4<<10)),
		WithWALDelay(0),
	}
	if h.withCold {
		opts = append(opts, WithColdStore(h.coldFS, cold.WithSyncIO(true)))
	}
	if h.spillFS != nil {
		spill := h.spill
		if spill == nil {
			spill = h.spillFS
		}
		opts = append(opts, WithAuxSpillStore(spill), WithAuxSpillAge(time.Millisecond))
	}
	eng, err := New(opts...)
	if err != nil {
		return err
	}
	h.eng = eng
	h.pclk = pclk
	return nil
}

func (h *replayDiffHarness) crash() {
	var coldFS *sim.SimFS
	if h.withCold {
		coldFS = h.coldFS
	}
	hardCrash(h.t, h.eng, h.pclk, h.walFS, coldFS, sim.PowerLossDropAll)
	if h.spillFS != nil {
		h.spillFS.Crash(sim.PowerLossDropAll)
	}
}

func (h *replayDiffHarness) newRunID() statev2.ID {
	id := statev2.ID{
		RunID:      h.rng.NewULID(uint64(h.clock.NowMS())),
		FunctionID: h.fn,
		Tenant: statev2.Tenant{
			AccountID: h.acct,
			EnvID:     h.env,
		},
	}
	h.allIDs = append(h.allIDs, id)
	return id
}

func (h *replayDiffHarness) runName(id statev2.ID) string {
	for i, cur := range h.allIDs {
		if cur.RunID == id.RunID {
			return fmt.Sprintf("r%d", i)
		}
	}
	return id.RunID.String()
}

// step runs one random operation and returns an error only for results the
// engine must never produce.
func (h *replayDiffHarness) step() error {
	h.opSeq++
	op := h.opSeq
	h.clock.Advance(10 * time.Millisecond)
	id := h.pool[h.rng.IntN(len(h.pool))]
	k := h.keys[h.rng.IntN(len(h.keys))]
	roll := h.rng.IntN(100)
	switch {
	case roll < 14:
		_, err := testCreate(h.ctx, h.eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: op, Idempotency: k}),
			},
			Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"op":%d}`, op))},
		})
		h.history = append(h.history, fmt.Sprintf("op=%d Create(%s,%q)=%v", op, h.runName(id), k, err))
		if err != nil && !errors.Is(err, statestore.ErrAlreadyExists) && !errors.Is(err, statestore.ErrTombstoned) {
			return err
		}
	case roll < 26:
		// create a fresh run with a key that other runs used before.
		fresh := h.newRunID()
		_, err := testCreate(h.ctx, h.eng, statev2.CreateState{
			Metadata: statev2.Metadata{
				ID:     fresh,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: op, Idempotency: k}),
			},
			Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"fresh":%d}`, op))},
		})
		h.history = append(h.history, fmt.Sprintf("op=%d CreateFresh(%s,%q)=%v", op, h.runName(fresh), k, err))
		if err != nil && !errors.Is(err, statestore.ErrAlreadyExists) && !errors.Is(err, statestore.ErrTombstoned) {
			return err
		}
		if err == nil && h.rng.IntN(2) == 0 {
			h.pool[h.rng.IntN(len(h.pool))] = fresh
		}
	case roll < 46:
		err := testMigrate(h.ctx, h.eng, statev2.MigrateState{
			Metadata: statev2.Metadata{
				ID:     id,
				Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: op, Idempotency: k}),
			},
			Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"mig":%d}`, op))},
			Steps: map[string]json.RawMessage{
				"m": json.RawMessage(fmt.Sprintf(`{"mig":%d}`, op)),
			},
			Stack: []string{"m"},
		})
		h.history = append(h.history, fmt.Sprintf("op=%d Migrate(%s,%q)=%v", op, h.runName(id), k, err))
		if err != nil {
			return err
		}
	case roll < 60:
		h.stepSeq++
		sid := fmt.Sprintf("s%d", h.stepSeq)
		pad := makeIncompressibleJSONString(h.rng, 2+h.rng.IntN(900))
		_, err := h.eng.SaveStep(h.ctx, id, sid, []byte(fmt.Sprintf(`{"v":%d,"p":%s}`, h.stepSeq, pad)), 0, "")
		h.history = append(h.history, fmt.Sprintf("op=%d SaveStep(%s,%s)=%v", op, h.runName(id), sid, err))
		if err != nil && !errors.Is(err, statestore.ErrNotFound) {
			return err
		}
	case roll < 72:
		err := h.eng.Delete(h.ctx, id)
		h.history = append(h.history, fmt.Sprintf("op=%d Delete(%s)=%v", op, h.runName(id), err))
		if err != nil {
			return err
		}
	case roll < 79:
		if h.withCold {
			err := h.eng.FlushRun(id.RunID)
			h.history = append(h.history, fmt.Sprintf("op=%d FlushRun(%s)=%v", op, h.runName(id), err))
			if err != nil && !errors.Is(err, statestore.ErrNotFound) {
				return err
			}
		}
	case roll < 81:
		if h.withCold {
			h.history = append(h.history, fmt.Sprintf("op=%d FlushTombstones", op))
			if err := h.eng.FlushTombstones(); err != nil {
				return err
			}
		}
	case roll < 88:
		h.history = append(h.history, fmt.Sprintf("op=%d SpillAux", op))
		if _, _, err := h.eng.SpillAux(); err != nil {
			return err
		}
	case roll < 95:
		h.history = append(h.history, fmt.Sprintf("op=%d ReclaimWAL", op))
		if _, err := h.eng.ReclaimWAL(0); err != nil {
			return err
		}
	default:
		advances := []time.Duration{
			time.Minute,
			6 * time.Minute,
			3 * time.Hour,
			13 * time.Hour,
		}
		d := advances[h.rng.IntN(len(advances))]
		h.clock.Advance(d)
		h.history = append(h.history, fmt.Sprintf("op=%d Advance(%s)", op, d))
	}
	return nil
}

func (h *replayDiffHarness) snapshot(eng *Engine) (replayDiffSnapshot, error) {
	snap := replayDiffSnapshot{
		runs:  make(map[ulid.ULID]replayDiffRun, len(h.allIDs)),
		idems: make(map[string]replayDiffIdem, len(h.keys)),
	}
	for _, id := range h.allIDs {
		ex, err := eng.Exists(h.ctx, id)
		if err != nil {
			return snap, err
		}
		rs := replayDiffRun{exists: ex}
		if ex {
			md, err := eng.LoadMetadata(h.ctx, id)
			if err != nil {
				return snap, err
			}
			rs.idem = md.Config.Idempotency
			rs.fnVer = md.Config.FunctionVersion
			steps, err := eng.LoadSteps(h.ctx, id)
			if err != nil {
				return snap, err
			}
			rs.steps = make(map[string]string, len(steps))
			for sk, sv := range steps {
				rs.steps[sk] = string(sv)
			}
		}
		imp, err := lookupIdemDigest(eng, implicitIdemKey(id.Tenant.AccountID, id.FunctionID, id.RunID))
		if err != nil {
			return snap, err
		}
		rs.implicit = imp
		snap.runs[id.RunID] = rs
	}
	for _, k := range h.keys {
		if k == "" {
			continue
		}
		ie, err := testLookupIdem(h.ctx, eng, h.allIDs[0], k)
		if err != nil {
			return snap, err
		}
		if ie != nil {
			snap.idems[k] = replayDiffIdem{
				present:     true,
				runID:       ie.RunID,
				isTombstone: ie.IsTombstone,
			}
		}
	}
	return snap, nil
}

func (h *replayDiffHarness) diff(want, got replayDiffSnapshot) string {
	var out []string
	for _, id := range h.allIDs {
		w, g := want.runs[id.RunID], got.runs[id.RunID]
		if w.exists != g.exists || w.idem != g.idem || w.fnVer != g.fnVer || w.implicit != g.implicit || !stepMapsEqual(w.steps, g.steps) {
			out = append(out, fmt.Sprintf("%s live=%+v recovered=%+v", h.runName(id), w, g))
		}
	}
	for _, k := range h.keys {
		if k == "" {
			continue
		}
		if want.idems[k] != got.idems[k] {
			out = append(out, fmt.Sprintf("key %q live=%s recovered=%s", k, h.idemString(want.idems[k]), h.idemString(got.idems[k])))
		}
	}
	sort.Strings(out)
	return strings.Join(out, "; ")
}

func (h *replayDiffHarness) idemString(s replayDiffIdem) string {
	if !s.present {
		return "none"
	}
	if s.isTombstone {
		return "tomb:" + h.runName(statev2.ID{RunID: s.runID})
	}
	return "live:" + h.runName(statev2.ID{RunID: s.runID})
}

// lookupIdemDigest reads one key from the hot table and then the spill tier,
// the same order Create uses.
func lookupIdemDigest(eng *Engine, ik idemKey) (replayDiffIdem, error) {
	nowMS := eng.nowMS()
	st := eng.idem.stripeForKey(ik)
	st.mu.Lock()
	ent := st.getActiveLocked(ik, nowMS)
	var out replayDiffIdem
	if ent != nil {
		out = replayDiffIdem{
			present:     true,
			runID:       ent.runID,
			isTombstone: ent.isTombstone,
		}
	}
	st.mu.Unlock()
	if ent != nil || eng.auxSpill == nil || !eng.auxSpill.MayContainIdem(ik, nowMS) {
		return out, nil
	}
	spilled, found, err := eng.auxSpill.LookupIdem(ik, nowMS)
	if err != nil || !found {
		return out, err
	}
	return replayDiffIdem{
		present:     true,
		runID:       spilled.RunID,
		isTombstone: spilled.IsTombstone,
	}, nil
}

func stepMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func newReplayDiffHarness(t *testing.T, seed uint64, withCold, withSpill bool) *replayDiffHarness {
	h := &replayDiffHarness{
		t:        t,
		ctx:      context.Background(),
		clock:    sim.NewSimClock(time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)),
		rng:      sim.NewRand(seed),
		withCold: withCold,
		keys: []string{
			"",
			"k1",
			"k2",
			"k3",
			"k4",
		},
	}
	h.walFS, h.coldFS = newTieredSimFS(h.rng)
	if withSpill {
		h.spillFS = sim.NewSimFS(h.rng.Derive("spill"))
	}
	h.acct = h.rng.NewUUID()
	h.env = h.rng.NewUUID()
	h.fn = h.rng.NewUUID()
	return h
}

// runReplayDifferentialSeed returns a description of the first divergence
// between live state and recovered state, or "" when both match.
func runReplayDifferentialSeed(t *testing.T, seed uint64, withCold, withSpill bool) string {
	h := newReplayDiffHarness(t, seed, withCold, withSpill)
	for i := 0; i < 5; i++ {
		h.pool = append(h.pool, h.newRunID())
	}
	if err := h.open(); err != nil {
		return fmt.Sprintf("open: %v", err)
	}

	for round := 0; round < 2; round++ {
		for i := 0; i < 70; i++ {
			if err := h.step(); err != nil {
				_ = h.eng.Close()
				return fmt.Sprintf("round %d op error: %v\n%s", round, err, strings.Join(h.history, "\n"))
			}
		}
		want, err := h.snapshot(h.eng)
		if err != nil {
			_ = h.eng.Close()
			return fmt.Sprintf("round %d live snapshot: %v", round, err)
		}
		h.crash()
		h.history = append(h.history, "CRASH")
		if err := h.open(); err != nil {
			return fmt.Sprintf("round %d reopen: %v\n%s", round, err, strings.Join(h.history, "\n"))
		}
		got, err := h.snapshot(h.eng)
		if err != nil {
			_ = h.eng.Close()
			return fmt.Sprintf("round %d recovered snapshot: %v", round, err)
		}
		if d := h.diff(want, got); d != "" {
			_ = h.eng.Close()
			return fmt.Sprintf("round %d: %s\n%s", round, d, strings.Join(h.history, "\n"))
		}
	}
	_ = h.eng.Close()
	return ""
}

// TestReplayDifferential compares live state with the state recovered after
// a hard crash over seeded random Create, Migrate, SaveStep and Delete runs.
// keys move between runs through Migrate and come back through Create, so any
// replay that gives a key to the wrong run drops an acknowledged Create.
func TestReplayDifferential(t *testing.T) {
	const seeds = 200
	modes := []struct {
		name  string
		cold  bool
		spill bool
	}{
		{"wal_only", false, false},
		{"wal_spill", false, true},
		{"wal_cold", true, false},
		{"wal_cold_spill", true, true},
	}
	for mi, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			diverged := 0
			first := ""
			for seed := uint64(1); seed <= seeds; seed++ {
				msg := runReplayDifferentialSeed(t, 424200+uint64(mi)*1000+seed, m.cold, m.spill)
				if msg == "" {
					continue
				}
				diverged++
				if first == "" {
					first = fmt.Sprintf("seed %d: %s", seed, msg)
				}
			}
			if diverged > 0 {
				t.Fatalf("%d of %d seeds diverged after crash; first %s", diverged, seeds, first)
			}
		})
	}
}
