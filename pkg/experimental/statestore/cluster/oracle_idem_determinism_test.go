package cluster

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

var (
	idemDetSeedsFlag = flag.Int("statestore.det.seeds", 64, "number of seeds for TestOracleIdemDeterminism")
	idemDetSeedFlag  = flag.Uint64("statestore.det.seed", 0, "run only this seed of TestOracleIdemDeterminism")
	idemDetOpsFlag   = flag.Int("statestore.det.ops", 0, "operations per seed of TestOracleIdemDeterminism, 0 picks 300 to 600")
)

// idemDetMaxSkew is the largest skew of a follower clock.
const idemDetMaxSkew = 90 * time.Second

// idemDetClock is the clock of one idempotency store.  its wall time is the
// shared sim clock plus the skew of the node.
type idemDetClock struct {
	parent *sim.SimClock
	node   *idemDetNode
}

func (c *idemDetClock) Now() time.Time {
	return c.parent.Now().Add(c.node.skew)
}

func (c *idemDetClock) NowMS() int64 {
	return c.Now().UnixMilli()
}

func (c *idemDetClock) MonoNow() time.Duration {
	return c.parent.MonoNow()
}

func (c *idemDetClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	return c.parent.AfterFunc(d, fn)
}

type idemDetNode struct {
	name   string
	skew   time.Duration
	walFS  *sim.SimFS
	snapFS *sim.SimFS
	coord  *wal.NodeWALCoordinator
	s      *IdemStore
	sent   uint64
	commit uint64
}

// idemDetHarness drives one primary idempotency store that takes client
// writes and two or three followers that apply its records.  each follower
// has its own clock skew, restarts, reclaims and sweeps.  at each checkpoint
// every follower must store the same live entries as the primary, and the
// primary must store the entries that the records carry.
type idemDetHarness struct {
	t     *testing.T
	seed  uint64
	ctx   context.Context
	rng   *sim.Rand
	clk   *sim.SimClock
	P     *idemDetNode
	F     []*idemDetNode
	recs  map[uint64]wal.Record
	tail  uint64
	model map[string]oracleIdemVal
	keys  []string
	runs  []ulid.ULID
	hist  []string
	opN   int
	ops   int
	// bandSeen is set after the first entry that a follower clock dropped
	// early was reported.
	bandSeen bool
}

func (h *idemDetHarness) note(format string, args ...any) {
	h.hist = append(h.hist, fmt.Sprintf("op=%d ", h.opN)+fmt.Sprintf(format, args...))
}

func (h *idemDetHarness) fail(format string, args ...any) {
	h.t.Helper()
	start := max(0, len(h.hist)-50)
	h.t.Fatalf("seed %d op %d: %s\nrerun: go test ./pkg/statestore/cluster -run TestOracleIdemDeterminism -statestore.det.seed=%d\nlast operations:\n  %s",
		h.seed, h.opN, fmt.Sprintf(format, args...), h.seed, strings.Join(h.hist[start:], "\n  "))
}

func (h *idemDetHarness) open(n *idemDetNode, primary bool) {
	h.t.Helper()
	clk := &idemDetClock{
		parent: h.clk,
		node:   n,
	}
	w, err := wal.Open(n.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(512))
	if err != nil {
		h.fail("%s: wal.Open: %v", n.name, err)
	}
	n.coord = wal.NewNodeWALCoordinator(w, clk)
	cfg := IdemStoreConfig{
		ShardID:        oracleIdemShard,
		Clock:          clk,
		WALCoord:       n.coord,
		CommitTracking: !primary,
		StartFenced:    !primary,

		DefaultTTL: 24 * time.Hour,
	}
	if !primary {
		cfg.SnapFS = n.snapFS
	}
	s, err := NewIdemStore(cfg)
	if err != nil {
		h.fail("%s: NewIdemStore: %v", n.name, err)
	}
	n.s = s
}

func newIdemDetHarness(t *testing.T, seed uint64) *idemDetHarness {
	rng := sim.NewRand(seed)
	h := &idemDetHarness{
		t:     t,
		seed:  seed,
		ctx:   context.Background(),
		rng:   rng,
		clk:   sim.NewSimClock(time.Unix(1_700_000_000, 0)),
		recs:  make(map[uint64]wal.Record),
		model: make(map[string]oracleIdemVal),
	}
	for i := 0; i < 6; i++ {
		h.keys = append(h.keys, fmt.Sprintf("k%d", i))
	}
	for i := 0; i < 4; i++ {
		h.runs = append(h.runs, rng.NewULID(uint64(h.clk.NowMS())))
	}
	h.P = &idemDetNode{
		name:  "P",
		walFS: sim.NewSimFS(rng.Derive("p-wal")),
	}
	h.open(h.P, true)
	h.P.s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		cp := rec
		cp.Payload = append([]byte(nil), rec.Payload...)
		h.recs[rec.LSN] = cp
		h.tail = rec.LSN
		return nil
	}))
	if _, err := h.P.s.AppendTermBarrier(oracleIdemTerm); err != nil {
		h.fail("AppendTermBarrier on P: %v", err)
	}
	h.P.s.Unfence(oracleIdemTerm)
	_, h.tail, _, _ = h.P.s.WALState()
	for i := 0; i < 2+rng.IntN(2); i++ {
		n := &idemDetNode{
			name:   fmt.Sprintf("F%d", i+1),
			walFS:  sim.NewSimFS(rng.Derive(fmt.Sprintf("f%d-wal", i))),
			snapFS: sim.NewSimFS(rng.Derive(fmt.Sprintf("f%d-snap", i))),
		}
		h.open(n, false)
		if _, err := n.s.AppendTermBarrier(oracleIdemTerm); err != nil {
			h.fail("AppendTermBarrier on %s: %v", n.name, err)
		}
		n.s.UnfenceFollower(oracleIdemTerm)
		_, n.sent, _, _ = n.s.WALState()
		n.commit = n.sent
		h.F = append(h.F, n)
	}
	t.Cleanup(func() {
		for _, n := range append([]*idemDetNode{h.P}, h.F...) {
			if n.s != nil {
				_ = n.s.Close()
				_ = n.coord.Close()
			}
		}
	})
	return h
}

// client runs one write on the primary and applies its record to the model.
// the record carries the entry that the primary decided on, so a replica
// that applies it must store that entry.
func (h *idemDetHarness) client() {
	key := h.keys[h.rng.IntN(len(h.keys))]
	run := h.runs[h.rng.IntN(len(h.runs))]
	before := h.tail
	var err error
	var desc string
	if h.rng.IntN(3) > 0 {
		ttl := time.Duration(1+h.rng.IntN(120)) * time.Second
		if h.rng.IntN(4) == 0 {
			ttl = time.Duration(1+h.rng.IntN(24)) * time.Hour
		}
		desc = fmt.Sprintf("P Claim(%s,%s,%v)", key, run.String()[22:], ttl)
		_, _, err = h.P.s.Claim(h.ctx, oracleIdemAcct, key, run, ttl)
	} else {
		exp := h.clk.NowMS() + int64(1+h.rng.IntN(180))*1000
		desc = fmt.Sprintf("P Tombstone(%s,%s,+%ds)", key, run.String()[22:], (exp-h.clk.NowMS())/1000)
		err = h.P.s.TombstoneWithRunID(h.ctx, oracleIdemAcct, key, run, exp)
	}
	if err != nil && !errors.Is(err, engine.ErrMutationOutcomeUnknown) {
		h.fail("%s: %v", desc, err)
	}
	if h.tail == before {
		h.note("%s = %v, no record", desc, err)
		return
	}
	rec := h.recs[h.tail]
	op, _, rkey, rrun, exp, dErr := decodeIdemWALPayload(rec.Payload)
	if dErr != nil {
		h.fail("decode record %d: %v", rec.LSN, dErr)
	}
	h.model[rkey] = oracleIdemVal{
		runID:       rrun,
		tombstoned:  op == idemWALOpTombstone,
		expiresAtMS: exp,
	}
	h.P.s.SetCommittedLSN(rec.LSN)
	h.note("%s = %v @%d", desc, err, rec.LSN)
}

// ship sends n a prefix of the records it does not have, with a leader
// commit point that can lag, then raises its commit point as
// Follower.HandleBatch does.
func (h *idemDetHarness) ship(n *idemDetNode, all bool) {
	if n.sent >= h.tail && n.commit >= h.tail {
		return
	}
	last := h.tail
	if !all && n.sent < h.tail {
		last = n.sent + 1 + uint64(h.rng.IntN(int(min(h.tail-n.sent, 20))))
	}
	commit := last
	if !all && h.rng.IntN(2) == 0 && last > n.commit {
		commit = n.commit + uint64(h.rng.IntN(int(last-n.commit)+1))
	}
	var batch []wal.Record
	for l := n.sent + 1; l <= last; l++ {
		batch = append(batch, h.recs[l])
	}
	err := n.s.ApplyReplicatedWithCommit(batch, commit)
	h.note("%s ship %d..%d commit %d = %v", n.name, n.sent+1, last, commit, err)
	if err != nil {
		h.fail("%s ApplyReplicatedWithCommit: %v", n.name, err)
	}
	n.sent = last
	n.commit = max(n.commit, commit)
	if c := min(n.commit, n.s.AppliedLSN()); c > n.s.CommittedLSN() {
		n.s.SetCommittedLSN(c)
	}
}

func (h *idemDetHarness) restart(n *idemDetNode) {
	hard := h.rng.IntN(2) == 0
	if hard {
		n.walFS.Crash(sim.PowerLossDropAll)
		n.snapFS.Crash(sim.PowerLossDropAll)
	} else {
		_ = n.s.Close()
		_ = n.coord.Close()
	}
	n.s = nil
	h.open(n, false)
	n.s.UnfenceFollower(oracleIdemTerm)
	_, durable, _, _ := n.s.WALState()
	h.note("%s restart hard=%v durable=%d committed=%d", n.name, hard, durable, n.s.CommittedLSN())
	if durable < n.sent {
		h.fail("%s after restart: WAL ends at %d, but the follower acked records up to %d", n.name, durable, n.sent)
	}
	n.sent = durable
	n.commit = min(n.commit, n.s.CommittedLSN())
}

// stored returns the entries of s that are live at refMS.  every node is
// read at the same reference time.
func (h *idemDetHarness) stored(n *idemDetNode, refMS int64) map[string]oracleIdemVal {
	out := make(map[string]oracleIdemVal)
	for i := range n.s.stripes {
		st := &n.s.stripes[i]
		st.mu.RLock()
		for mk, ent := range st.entries {
			if ent.expiresAtMS > refMS {
				out[mk.key] = oracleIdemVal{
					runID:       ent.runID,
					tombstoned:  ent.tombstoned,
					expiresAtMS: ent.expiresAtMS,
				}
			}
		}
		st.mu.RUnlock()
	}
	return out
}

func idemDetDescribe(v oracleIdemVal, ok bool) string {
	if !ok {
		return "absent"
	}
	return oracleIdemDescribe(v, true)
}

// diff reports the first key whose entry differs between want and got.  a
// fatal diff stops the seed.
func (h *idemDetHarness) diff(what string, n *idemDetNode, refMS int64, want, got map[string]oracleIdemVal, fatal bool) {
	h.t.Helper()
	keys := append([]string(nil), h.keys...)
	sort.Strings(keys)
	for _, k := range keys {
		w, wok := want[k]
		g, gok := got[k]
		if wok == gok && w == g {
			continue
		}
		re := regexp.MustCompile(`\b` + k + `\b|\b` + n.name + `\b`)
		var rel []string
		for _, ln := range h.hist {
			if re.MatchString(ln) {
				rel = append(rel, ln)
			}
		}
		if len(rel) > 60 {
			rel = rel[len(rel)-60:]
		}
		report := h.t.Fatalf
		if !fatal {
			report = h.t.Errorf
		}
		report("seed %d op %d: %s at lsn %d, reference time %d (skew %v)\nfirst diverging key: %s\n  want: %s\n  %s: %s\nrerun: go test ./pkg/statestore/cluster -run TestOracleIdemDeterminism -statestore.det.seed=%d\nhistory of %s and the local events of %s:\n  %s",
			h.seed, h.opN, what, h.tail, refMS, n.skew, k, idemDetDescribe(w, wok), n.name, idemDetDescribe(g, gok), h.seed, k, n.name, strings.Join(rel, "\n  "))
		return
	}
}

// checkpoint sends every follower all records with the commit point at the
// WAL tail.  the primary must store the entries of the model, and every
// follower the entries of the primary.  the check reads the entries that are
// live idemDetMaxSkew after the primary time, so no node clock had a reason
// to drop them.  the entries that expire before then are checked at the
// primary time.  a difference there means that a
// follower clock ahead of the primary dropped or changed a live entry.  it
// is reported once for each seed and does not stop the seed.
func (h *idemDetHarness) checkpoint(where string) {
	h.t.Helper()
	for _, n := range h.F {
		h.ship(n, true)
	}
	refMS := h.clk.NowMS()
	latestMS := refMS + idemDetMaxSkew.Milliseconds()
	live := func(at int64) map[string]oracleIdemVal {
		out := make(map[string]oracleIdemVal)
		for k, v := range h.model {
			if v.expiresAtMS > at {
				out[k] = v
			}
		}
		return out
	}
	p := h.stored(h.P, latestMS)
	h.diff(where+": P differs from the records", h.P, latestMS, live(latestMS), p, true)
	for _, n := range h.F {
		h.diff(where+": "+n.name+" differs from the primary", n, latestMS, p, h.stored(n, latestMS), true)
	}
	if !h.bandSeen {
		p = h.stored(h.P, refMS)
		for _, n := range h.F {
			if got := h.stored(n, refMS); !maps.EqualFunc(p, got, func(a, b oracleIdemVal) bool { return a == b }) {
				h.bandSeen = true
				h.diff(where+": "+n.name+" dropped or changed an entry that is live at the primary time, with a clock ahead of the primary", n, refMS, p, got, false)
				break
			}
		}
	}
	h.note("checkpoint ok at %d (%s)", h.tail, where)
}

func (h *idemDetHarness) step() {
	h.opN++
	h.clk.Advance(time.Duration(1+h.rng.IntN(400)) * time.Millisecond)
	if h.rng.IntN(100) == 0 {
		h.clk.Advance(time.Duration(1+h.rng.IntN(90)) * time.Minute)
		h.note("clock jump")
	}
	r := h.rng.IntN(100)
	switch {
	case r < 50:
		h.client()
		return
	case r < 53:
		h.checkpoint("periodic")
		return
	}
	n := h.F[h.rng.IntN(len(h.F))]
	switch r := h.rng.IntN(100); {
	case r < 50:
		h.ship(n, false)
	case r < 60:
		err := n.s.ReclaimWAL()
		if err == nil && h.rng.IntN(2) == 0 {
			_, err = n.coord.Reclaim(0)
		}
		h.note("%s ReclaimWAL = %v", n.name, err)
		if err != nil {
			h.fail("%s ReclaimWAL: %v", n.name, err)
		}
	case r < 70:
		h.note("%s SweepExpired = %d", n.name, n.s.SweepExpired())
	case r < 80:
		h.ship(n, false)
		h.restart(n)
		h.ship(n, true)
		h.checkpoint("after " + n.name + " restart")
	default:
		limit := 500 * time.Millisecond
		if h.rng.IntN(4) == 0 {
			limit = idemDetMaxSkew
		}
		n.skew = time.Duration(h.rng.IntN(int(2*limit/time.Millisecond)+1))*time.Millisecond - limit
		h.note("%s clock skew %v", n.name, n.skew)
	}
}

// TestOracleIdemDeterminism checks that every idempotency store replica that
// applies the same committed log stores the same entries, whatever its own
// clock skew, restarts, reclaims and sweeps.  entries are compared as stored,
// at one reference time for every node, so a skewed clock does not change a
// read.  an entry that a replica dropped or changed with its own clock shows
// as a difference.
func TestOracleIdemDeterminism(t *testing.T) {
	var seeds []uint64
	if *idemDetSeedFlag != 0 {
		seeds = append(seeds, *idemDetSeedFlag)
	} else {
		for i := 0; i < *idemDetSeedsFlag; i++ {
			seeds = append(seeds, uint64(0x1DE70000+i))
		}
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			h := newIdemDetHarness(t, seed)
			h.ops = 300 + h.rng.IntN(301)
			if *idemDetOpsFlag > 0 {
				h.ops = *idemDetOpsFlag
			}
			for i := 0; i < h.ops; i++ {
				h.step()
			}
			h.checkpoint("final")
		})
	}
}
