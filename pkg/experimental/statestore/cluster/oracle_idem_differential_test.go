package cluster

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

var (
	flagOracleIdemSeeds = flag.Int("statestore.oracle.idem.seeds", 50, "number of seeds for TestOracleIdemDifferential")
	flagOracleIdemSeed  = flag.Uint64("statestore.oracle.idem.seed", 0, "run only this seed in TestOracleIdemDifferential")
	flagOracleIdemOps   = flag.Int("statestore.oracle.idem.ops", 0, "operations per seed in TestOracleIdemDifferential, 0 picks 200 to 500")
)

const (
	oracleIdemShard uint32 = 12
	oracleIdemAcct         = "acct"
	oracleIdemTerm  uint64 = 1
)

var errOracleIdemNoCommit = errors.New("oracle: the commit wait ended without a commit")

// oracleIdemVal is the state of one key in the oracle.
type oracleIdemVal struct {
	runID       ulid.ULID
	tombstoned  bool
	expiresAtMS int64
}

// oracleIdemEffect is one claim or tombstone record of the WAL.
type oracleIdemEffect struct {
	lsn         uint64
	op          uint8
	key         string
	runID       ulid.ULID
	expiresAtMS int64
}

// oracleIdemApply applies one record to the map.  it matches applyRecordMemory
// for keys that do not expire.
func oracleIdemApply(m map[string]oracleIdemVal, e oracleIdemEffect) {
	cur, ok := m[e.key]
	switch e.op {
	case idemWALOpClaim:
		if ok && cur.tombstoned {
			return
		}
		m[e.key] = oracleIdemVal{
			runID:       e.runID,
			tombstoned:  false,
			expiresAtMS: e.expiresAtMS,
		}
	case idemWALOpTombstone:
		exp := e.expiresAtMS
		run := e.runID
		if ok {
			if cur.expiresAtMS < exp {
				exp = cur.expiresAtMS
			}
			if run == (ulid.ULID{}) {
				run = cur.runID
			}
		}
		m[e.key] = oracleIdemVal{
			runID:       run,
			tombstoned:  true,
			expiresAtMS: exp,
		}
	}
}

// oracleIdemAnchor is the term and prefix hash of the record at an LSN.
type oracleIdemAnchor struct {
	term uint64
	hash uint64
}

// oracleIdemNode is one store process and its files.
type oracleIdemNode struct {
	walFS  *sim.SimFS
	snapFS *sim.SimFS
	w      *wal.WAL
	coord  *wal.NodeWALCoordinator
	s      *IdemStore
}

type oracleIdemHarness struct {
	t        *testing.T
	seed     uint64
	ctx      context.Context
	rng      *sim.Rand
	clk      *sim.SimClock
	follower bool

	// f is the store under test.  in follower mode p writes the records and
	// f gets them with ApplyReplicatedWithCommit.  in primary mode f takes
	// the client writes.
	f oracleIdemNode
	p oracleIdemNode

	// log has one effect for each claim or tombstone record, in LSN order.
	// in follower mode it also has the records that p did not send yet.
	log     []oracleIdemEffect
	recs    map[uint64]wal.Record
	anchors map[uint64]oracleIdemAnchor
	// tail is the last LSN in the WAL of f.  sent is the last LSN of p that
	// f has.  leaderCommit is the commit point that p sends to f.
	tail         uint64
	sent         uint64
	pTail        uint64
	leaderCommit uint64
	opRecs       []wal.Record

	pCommit   int
	weights   []int
	weightSum int
	keys      []string
	runs      []ulid.ULID
	history   []string
	opN       int
	stats     map[string]int
	quiet     bool
}

func (h *oracleIdemHarness) logf(format string, args ...any) {
	h.history = append(h.history, fmt.Sprintf("op=%d ", h.opN)+fmt.Sprintf(format, args...))
}

func (h *oracleIdemHarness) fail(format string, args ...any) {
	h.t.Helper()
	tail := h.history
	if len(tail) > 40 {
		tail = tail[len(tail)-40:]
	}
	mode := "primary"
	if h.follower {
		mode = "follower"
	}
	h.t.Fatalf("seed=%d mode=%s op=%d: %s\nrerun: go test ./pkg/statestore/cluster -run TestOracleIdemDifferential -statestore.oracle.idem.seed=%d\nlast ops:\n  %s",
		h.seed, mode, h.opN, fmt.Sprintf(format, args...), h.seed, strings.Join(tail, "\n  "))
}

func (h *oracleIdemHarness) openNode(n *oracleIdemNode, commitTracking bool, snap bool) {
	h.t.Helper()
	w, err := wal.Open(n.walFS, wal.WithClock(h.clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(512))
	if err != nil {
		h.fail("wal.Open: %v", err)
	}
	n.w = w
	n.coord = wal.NewNodeWALCoordinator(w, h.clk)
	cfg := IdemStoreConfig{
		ShardID:        oracleIdemShard,
		Clock:          h.clk,
		WALCoord:       n.coord,
		CommitTracking: commitTracking,
		StartFenced:    commitTracking,

		DefaultTTL: 24 * time.Hour,
	}
	if snap {
		cfg.SnapFS = n.snapFS
	}
	s, err := NewIdemStore(cfg)
	if err != nil {
		h.fail("NewIdemStore: %v", err)
	}
	n.s = s
}

func (h *oracleIdemHarness) closeNode(n *oracleIdemNode) {
	if n.s != nil {
		_ = n.s.Close()
	}
	if n.coord != nil {
		_ = n.coord.Close()
	}
	n.s = nil
	n.coord = nil
	n.w = nil
}

// installHooks gives f in primary mode a replication hook and a commit
// waiter that commit or refuse at random.
func (h *oracleIdemHarness) installHooks() {
	if h.follower {
		return
	}
	s := h.f.s
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		h.capture(rec)
		if h.rng.IntN(100) < h.pCommit {
			s.SetCommittedLSN(rec.LSN)
			return nil
		}
		return context.Canceled
	}))
	s.SetReadCommitWaiter(func(_ context.Context, lsn uint64) error {
		if s.CommittedLSN() >= lsn {
			return nil
		}
		if !h.quiet && lsn <= h.tail && h.rng.IntN(100) < 50 {
			h.stats["wait-commit"]++
			s.SetCommittedLSN(lsn)
			return nil
		}
		h.stats["wait-refused"]++
		return errOracleIdemNoCommit
	})
}

// capture keeps a copy of rec for the current client write.  it runs in the
// hook of the store that takes client writes.
func (h *oracleIdemHarness) capture(rec wal.Record) {
	cp := rec
	cp.Payload = append([]byte(nil), rec.Payload...)
	h.opRecs = append(h.opRecs, cp)
}

func (h *oracleIdemHarness) addRecord(rec wal.Record) {
	op, acct, key, runID, exp, err := decodeIdemWALPayload(rec.Payload)
	if err != nil {
		h.fail("decode record at lsn %d: %v", rec.LSN, err)
	}
	if acct != oracleIdemAcct {
		h.fail("record at lsn %d has account %q", rec.LSN, acct)
	}
	if n := len(h.log); n > 0 && h.log[n-1].lsn >= rec.LSN {
		h.fail("record lsn %d is not above the last record lsn %d", rec.LSN, h.log[n-1].lsn)
	}
	h.recs[rec.LSN] = rec
	h.anchors[rec.LSN] = oracleIdemAnchor{
		term: rec.Term,
		hash: rec.PrefixHash,
	}
	h.log = append(h.log, oracleIdemEffect{
		lsn:         rec.LSN,
		op:          op,
		key:         key,
		runID:       runID,
		expiresAtMS: exp,
	})
}

func (h *oracleIdemHarness) stateAt(lsn uint64) map[string]oracleIdemVal {
	m := make(map[string]oracleIdemVal)
	for _, e := range h.log {
		if e.lsn > lsn {
			break
		}
		oracleIdemApply(m, e)
	}
	return m
}

func (h *oracleIdemHarness) truncateLog(lsn uint64) {
	i := sort.Search(len(h.log), func(i int) bool { return h.log[i].lsn > lsn })
	h.log = h.log[:i]
	for l := range h.recs {
		if l > lsn {
			delete(h.recs, l)
			delete(h.anchors, l)
		}
	}
}

func oracleIdemDescribe(v oracleIdemVal, ok bool) string {
	if !ok {
		return "absent"
	}
	kind := "claim"
	if v.tombstoned {
		kind = "tombstone"
	}
	return fmt.Sprintf("%s run=%s exp=%d", kind, v.runID, v.expiresAtMS)
}

// compareStore checks that every key of s equals the oracle at lsn.  the
// caller makes sure that lsn is the commit point and the WAL tip of s.
func (h *oracleIdemHarness) compareStore(s *IdemStore, lsn uint64, where string) {
	h.t.Helper()
	h.stats["compare"]++
	want := h.stateAt(lsn)
	if got := s.CommittedLSN(); got != lsn {
		h.fail("%s: committed lsn %d, want %d", where, got, lsn)
	}
	h.quiet = true
	defer func() { h.quiet = false }()
	var diffs []string
	for _, key := range h.keys {
		w, ok := want[key]
		runID, st, err := s.LookupContext(h.ctx, oracleIdemAcct, key)
		if err != nil {
			diffs = append(diffs, fmt.Sprintf("key %s: lookup error %v, want %s", key, err, oracleIdemDescribe(w, ok)))
			continue
		}
		wantSt := IdemClaimNotFound
		var wantRun ulid.ULID
		if ok {
			wantRun = w.runID
			wantSt = IdemClaimExists
			if w.tombstoned {
				wantSt = IdemClaimTombstone
			}
		}
		if st != wantSt || runID != wantRun {
			diffs = append(diffs, fmt.Sprintf("key %s: lookup status=%d run=%s, want %s", key, st, runID, oracleIdemDescribe(w, ok)))
		}
	}
	seen := make(map[string]bool)
	for i := range s.stripes {
		st := &s.stripes[i]
		st.mu.RLock()
		for mk, ent := range st.entries {
			seen[mk.key] = true
			w, ok := want[mk.key]
			got := oracleIdemVal{
				runID:       ent.runID,
				tombstoned:  ent.tombstoned,
				expiresAtMS: ent.expiresAtMS,
			}
			if ent.walLSN > lsn {
				diffs = append(diffs, fmt.Sprintf("key %s: entry walLSN %d is above lsn %d", mk.key, ent.walLSN, lsn))
			}
			if !ok || got != w {
				diffs = append(diffs, fmt.Sprintf("key %s: entry %s, want %s", mk.key, oracleIdemDescribe(got, true), oracleIdemDescribe(w, ok)))
			}
		}
		st.mu.RUnlock()
	}
	for key, w := range want {
		if !seen[key] {
			diffs = append(diffs, fmt.Sprintf("key %s: no entry, want %s", key, oracleIdemDescribe(w, true)))
		}
	}
	if len(diffs) > 0 {
		sort.Strings(diffs)
		h.fail("%s: store differs from the oracle at lsn %d:\n  %s", where, lsn, strings.Join(diffs, "\n  "))
	}
}

// checkSnapFile checks that idem.snap contains the oracle state at its own LSN
// and that its LSN is not above the persisted commit point.
func (h *oracleIdemHarness) checkSnapFile(where string) {
	h.t.Helper()
	names, err := h.f.snapFS.List()
	if err != nil {
		h.fail("%s: list snap dir: %v", where, err)
	}
	found := false
	for _, n := range names {
		if n == idemSnapFilename {
			found = true
		}
	}
	if !found {
		return
	}
	h.stats["snapfile-check"]++
	_, snapLSN, _, items, err := h.f.s.readDiskSnapshotFileLocked(idemSnapFilename)
	if err != nil {
		h.fail("%s: read idem.snap: %v", where, err)
	}
	if persisted := h.f.w.PersistedCommittedLSN(oracleIdemShard); snapLSN > persisted {
		h.fail("%s: idem.snap lsn %d is above the persisted commit point %d", where, snapLSN, persisted)
	}
	if snapLSN > h.tail {
		h.fail("%s: idem.snap lsn %d is above the WAL tip %d", where, snapLSN, h.tail)
	}
	want := h.stateAt(snapLSN)
	got := make(map[string]oracleIdemVal, len(items))
	for _, it := range items {
		got[it.mk.key] = oracleIdemVal{
			runID:       it.ent.runID,
			tombstoned:  it.ent.tombstoned,
			expiresAtMS: it.ent.expiresAtMS,
		}
	}
	var diffs []string
	for key, g := range got {
		if w, ok := want[key]; !ok || w != g {
			diffs = append(diffs, fmt.Sprintf("key %s: idem.snap has %s, want %s", key, oracleIdemDescribe(g, true), oracleIdemDescribe(w, ok)))
		}
	}
	for key, w := range want {
		if _, ok := got[key]; !ok {
			diffs = append(diffs, fmt.Sprintf("key %s: idem.snap has no entry, want %s", key, oracleIdemDescribe(w, true)))
		}
	}
	if len(diffs) > 0 {
		sort.Strings(diffs)
		h.fail("%s: idem.snap at lsn %d differs from the oracle:\n  %s", where, snapLSN, strings.Join(diffs, "\n  "))
	}
}

func (h *oracleIdemHarness) unfenceF() {
	if h.follower {
		h.f.s.UnfenceFollower(oracleIdemTerm)
		return
	}
	h.f.s.Unfence(oracleIdemTerm)
}

func (h *oracleIdemHarness) setup() {
	h.f = oracleIdemNode{
		walFS:  sim.NewSimFS(h.rng.Derive("f-wal")),
		snapFS: sim.NewSimFS(h.rng.Derive("f-snap")),
	}
	h.openNode(&h.f, true, true)
	if _, err := h.f.s.AppendTermBarrier(oracleIdemTerm); err != nil {
		h.fail("AppendTermBarrier: %v", err)
	}
	term, durable, _, hash := h.f.s.WALState()
	h.anchors[durable] = oracleIdemAnchor{
		term: term,
		hash: hash,
	}
	h.tail = durable
	h.sent = durable
	if h.follower {
		h.p = oracleIdemNode{
			walFS: sim.NewSimFS(h.rng.Derive("p-wal")),
		}
		h.openNode(&h.p, false, false)
		h.p.s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
			h.capture(rec)
			return nil
		}))
		if _, err := h.p.s.AppendTermBarrier(oracleIdemTerm); err != nil {
			h.fail("AppendTermBarrier on p: %v", err)
		}
		if _, pd, _, ph := h.p.s.WALState(); pd != durable || ph != hash {
			h.fail("barrier of p at lsn %d hash %x, f at lsn %d hash %x", pd, ph, durable, hash)
		}
		h.pTail = durable
	}
	h.installHooks()
	h.unfenceF()
}

// client runs one client write and records the record it wrote, if any.
func (h *oracleIdemHarness) client(name string, call func(s *IdemStore) error) {
	h.opRecs = h.opRecs[:0]
	s := h.f.s
	if h.follower {
		s = h.p.s
	}
	err := call(s)
	recs := append([]wal.Record(nil), h.opRecs...)
	h.opRecs = h.opRecs[:0]
	if len(recs) > 1 {
		h.fail("%s wrote %d records", name, len(recs))
	}
	lsnNote := "no record"
	if len(recs) == 1 {
		rec := recs[0]
		h.addRecord(rec)
		lsnNote = fmt.Sprintf("lsn=%d", rec.LSN)
		if h.follower {
			h.pTail = rec.LSN
		} else {
			h.tail = rec.LSN
			h.sent = rec.LSN
		}
	}
	h.logf("%s %s err=%v", name, lsnNote, err)
	if err != nil && !errors.Is(err, engine.ErrMutationOutcomeUnknown) && !errors.Is(err, errOracleIdemNoCommit) {
		h.fail("%s: unexpected error %v", name, err)
	}
	if !h.follower {
		_, _, staged, _ := s.WALState()
		if staged != h.tail {
			h.fail("%s: WAL staged lsn %d, the hook saw lsn %d", name, staged, h.tail)
		}
	}
}

func (h *oracleIdemHarness) opClaim() {
	key := h.keys[h.rng.IntN(len(h.keys))]
	run := h.runs[h.rng.IntN(len(h.runs))]
	ttl := time.Duration(1+h.rng.IntN(24)) * time.Hour
	h.stats["claim"]++
	h.client(fmt.Sprintf("Claim(%s,%s,%s)", key, run.String()[20:], ttl), func(s *IdemStore) error {
		_, _, err := s.Claim(h.ctx, oracleIdemAcct, key, run, ttl)
		return err
	})
}

func (h *oracleIdemHarness) opTombstone() {
	key := h.keys[h.rng.IntN(len(h.keys))]
	run := h.runs[h.rng.IntN(len(h.runs))]
	exp := h.clk.NowMS() + (time.Duration(1+h.rng.IntN(23)) * time.Hour).Milliseconds()
	h.stats["tombstone"]++
	h.client(fmt.Sprintf("Tombstone(%s,%s,exp=%d)", key, run.String()[20:], exp), func(s *IdemStore) error {
		return s.TombstoneWithRunID(h.ctx, oracleIdemAcct, key, run, exp)
	})
}

// opShip sends a prefix of the records that f does not have, with a leader
// commit point that can lag.
func (h *oracleIdemHarness) opShip() {
	if !h.follower {
		return
	}
	var pending []wal.Record
	for _, e := range h.log {
		if e.lsn > h.sent {
			pending = append(pending, h.recs[e.lsn])
		}
	}
	n := 0
	if len(pending) > 0 {
		n = 1 + h.rng.IntN(len(pending))
	}
	batch := pending[:n]
	last := h.sent
	if n > 0 {
		last = batch[n-1].LSN
	}
	commit := h.leaderCommit
	if last > commit && h.rng.IntN(100) < h.pCommit {
		commit += uint64(1 + h.rng.IntN(int(last-commit)))
	}
	h.leaderCommit = commit
	h.stats["ship"]++
	err := h.f.s.ApplyReplicatedWithCommit(batch, commit)
	h.logf("ApplyReplicatedWithCommit(%d recs up to lsn %d, commit=%d) err=%v", n, last, commit, err)
	if err != nil {
		h.fail("ApplyReplicatedWithCommit: %v", err)
	}
	h.sent = last
	h.tail = last
	h.heartbeat()
}

// heartbeat raises the commit point of f toward the leader commit point.
// this also commits records that a restart put in memory.  half of the raises
// stop below the leader commit point, as on a follower that did not get the
// last heartbeat yet.
func (h *oracleIdemHarness) heartbeat() {
	c := min(h.leaderCommit, h.f.s.AppliedLSN())
	cur := h.f.s.CommittedLSN()
	if c <= cur {
		return
	}
	if h.rng.IntN(2) == 0 {
		c = cur + uint64(1+h.rng.IntN(int(c-cur)))
	}
	h.f.s.SetCommittedLSN(c)
}

// opCommit raises the commit point of f by a random amount.
func (h *oracleIdemHarness) opCommit() {
	cur := h.f.s.CommittedLSN()
	if h.follower {
		top := max(h.pTail, h.leaderCommit)
		if top <= h.leaderCommit {
			return
		}
		h.leaderCommit += uint64(1 + h.rng.IntN(int(top-h.leaderCommit)))
		h.stats["commit"]++
		err := h.f.s.ApplyReplicatedWithCommit(nil, h.leaderCommit)
		h.heartbeat()
		h.logf("leader commit %d -> f committed %d err=%v", h.leaderCommit, h.f.s.CommittedLSN(), err)
		if err != nil {
			h.fail("ApplyReplicatedWithCommit(commit only): %v", err)
		}
		return
	}
	if cur >= h.tail {
		return
	}
	to := cur + uint64(1+h.rng.IntN(int(h.tail-cur)))
	h.stats["commit"]++
	h.f.s.SetCommittedLSN(to)
	h.logf("SetCommittedLSN(%d)", to)
}

func (h *oracleIdemHarness) opReclaim() {
	h.stats["reclaim"]++
	// count the reclaims that run while one key has two or more records in
	// memory above the commit point.
	committed, applied := h.f.s.CommittedLSN(), h.f.s.AppliedLSN()
	perKey := make(map[string]int)
	for _, e := range h.log {
		if e.lsn > committed && e.lsn <= applied {
			perKey[e.key]++
		}
	}
	for _, n := range perKey {
		if n >= 2 {
			h.stats["reclaim-with-2-uncommitted"]++
			break
		}
	}
	err := h.f.s.ReclaimWAL()
	h.logf("ReclaimWAL committed=%d err=%v", h.f.s.CommittedLSN(), err)
	if err != nil {
		h.fail("ReclaimWAL: %v", err)
	}
	h.checkSnapFile("after ReclaimWAL")
	if h.rng.IntN(2) == 0 {
		n, err := h.f.coord.Reclaim(0)
		h.logf("coord.Reclaim reclaimed=%d err=%v", n, err)
		if err != nil {
			h.fail("coord.Reclaim: %v", err)
		}
	}
}

func (h *oracleIdemHarness) opSweep() {
	h.stats["sweep"]++
	n := h.f.s.SweepExpired()
	h.logf("SweepExpired removed=%d", n)
}

// opRestart stops f with a clean close or a power loss and opens it again.
func (h *oracleIdemHarness) opRestart() {
	hard := h.rng.IntN(2) == 0
	if hard {
		h.stats["crash"]++
		h.f.walFS.Crash(sim.PowerLossDropAll)
		h.f.snapFS.Crash(sim.PowerLossDropAll)
		// the old process is gone.  its store and WAL get no more calls.
		h.f.s = nil
		h.f.coord = nil
		h.f.w = nil
	} else {
		h.stats["restart"]++
		h.closeNode(&h.f)
	}
	h.openNode(&h.f, true, true)
	h.installHooks()
	_, durable, _, _ := h.f.s.WALState()
	h.logf("restart hard=%v durable=%d committed=%d persisted=%d", hard, durable, h.f.s.CommittedLSN(), h.f.w.PersistedCommittedLSN(oracleIdemShard))
	if durable != h.tail {
		h.fail("after restart the WAL tip is %d, want %d", durable, h.tail)
	}
	if h.f.s.NeedsCatchup() {
		h.fail("after restart the store needs catchup")
	}
	h.checkSnapFile("after restart")
	switch r := h.rng.IntN(10); {
	case r < 3:
		h.truncate("after restart")
	case r < 5:
		h.unfenceF()
		h.f.s.SetCommittedLSN(h.tail)
		h.leaderCommit = max(h.leaderCommit, h.tail)
		h.compareStore(h.f.s, h.tail, "restart then commit of the WAL tip")
	default:
		h.unfenceF()
	}
}

// opReplayReclaim restarts f, so the records above the persisted commit point
// come back as uncommitted, then raises the commit point part of the way and
// runs ReclaimWAL.  this is the state of a follower whose commit lags.
func (h *oracleIdemHarness) opReplayReclaim() {
	h.stats["replay-reclaim"]++
	h.closeNode(&h.f)
	h.openNode(&h.f, true, true)
	h.installHooks()
	h.unfenceF()
	cur := h.f.s.CommittedLSN()
	if h.tail > cur {
		to := cur + uint64(h.rng.IntN(int(h.tail-cur)+1))
		h.f.s.SetCommittedLSN(to)
	}
	h.logf("restart then commit to %d of tail %d", h.f.s.CommittedLSN(), h.tail)
	h.opReclaim()
	if h.rng.IntN(2) == 0 {
		h.truncate("replay-reclaim")
	}
}

// truncate rolls f back to a random target at or above its persisted
// commit point, as a deposed replica does, and compares it with the oracle.
func (h *oracleIdemHarness) truncate(where string) {
	if _, _, _, err := h.f.s.Fence(); err != nil {
		h.fail("Fence: %v", err)
	}
	// the WAL refuses a target below the commit point it recorded, and after
	// a restart that is the persisted commit point.
	persisted := max(h.f.w.PersistedCommittedLSN(oracleIdemShard), h.f.w.CommittedLSN(oracleIdemShard))
	if persisted > h.tail {
		h.fail("persisted commit point %d is above the WAL tip %d", persisted, h.tail)
	}
	var cands []uint64
	for l := range h.anchors {
		if l >= persisted && l <= h.tail {
			cands = append(cands, l)
		}
	}
	if len(cands) == 0 {
		h.fail("no known record between the persisted commit point %d and the WAL tip %d", persisted, h.tail)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i] < cands[j] })
	target := cands[0]
	if h.rng.IntN(3) > 0 {
		target = cands[h.rng.IntN(len(cands))]
	}
	a := h.anchors[target]
	h.stats["truncate"]++
	err := h.f.s.TruncateWAL(a.term, target, a.hash)
	h.logf("%s: TruncateWAL(%d) persisted=%d tail=%d err=%v", where, target, persisted, h.tail, err)
	if err != nil {
		h.fail("TruncateWAL(%d) with persisted commit point %d: %v", target, persisted, err)
	}
	if err := h.f.s.RebuildFromWAL(target); err != nil {
		h.fail("RebuildFromWAL(%d) with persisted commit point %d: %v", target, persisted, err)
	}
	if h.f.s.NeedsCatchup() {
		h.fail("RebuildFromWAL(%d) set needs-catchup", target)
	}
	h.truncateLog(target)
	h.tail = target
	h.sent = target
	if h.follower {
		h.closeNode(&h.p)
		h.p = oracleIdemNode{
			walFS: sim.NewSimFS(h.rng.Derive("p-wal-reset")),
		}
		h.openNode(&h.p, false, false)
		if _, err := h.p.s.AppendTermBarrier(oracleIdemTerm); err != nil {
			h.fail("AppendTermBarrier on p after truncate: %v", err)
		}
		if target > 1 {
			prefix := make([]wal.Record, 0, target-1)
			for l := uint64(2); l <= target; l++ {
				rec, ok := h.recs[l]
				if !ok {
					h.fail("missing primary record at lsn %d for p reset", l)
				}
				prefix = append(prefix, rec)
			}
			if err := h.p.s.ApplyReplicatedWithCommit(prefix, target); err != nil {
				h.fail("ApplyReplicatedWithCommit on p (%d): %v", target, err)
			}
		}
		h.p.s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
			h.capture(rec)
			return nil
		}))
		h.p.s.EnableCommitTracking(false)
		h.p.s.Unfence(oracleIdemTerm)
		h.pTail = target
		h.leaderCommit = min(h.leaderCommit, target)
	}
	h.unfenceF()
	if h.rng.IntN(10) < 7 {
		h.f.s.SetCommittedLSN(target)
		h.leaderCommit = max(h.leaderCommit, target)
		h.compareStore(h.f.s, target, where+": truncate")
	}
}

// opSnapshot sends a snapshot of f at its commit point to a new store and
// compares the new store with the oracle at that point.
func (h *oracleIdemHarness) opSnapshot() {
	c := h.f.s.CommittedLSN()
	a, ok := h.anchors[c]
	if c == 0 || !ok {
		return
	}
	h.stats["snapshot"]++
	data, err := h.f.s.SnapshotUpTo(c)
	if err != nil {
		h.fail("SnapshotUpTo(%d): %v", c, err)
	}
	g := oracleIdemNode{
		walFS:  sim.NewSimFS(h.rng.Derive(fmt.Sprintf("g-wal-%d", h.opN))),
		snapFS: sim.NewSimFS(h.rng.Derive(fmt.Sprintf("g-snap-%d", h.opN))),
	}
	h.openNode(&g, true, true)
	defer h.closeNode(&g)
	if err := g.s.Restore(data, a.term, c, a.hash); err != nil {
		h.fail("Restore(%d): %v", c, err)
	}
	g.s.UnfenceFollower(oracleIdemTerm)
	h.logf("snapshot at %d into a new store", c)
	h.compareStore(g.s, c, "snapshot install")
	// a restart of the new store reads its idem.snap and its WAL.
	h.closeNode(&g)
	h.openNode(&g, true, true)
	g.s.UnfenceFollower(oracleIdemTerm)
	h.compareStore(g.s, c, "snapshot install then restart")
}

// opWALLost deletes the WAL of f while idem.snap stays.  the open must
// quarantine idem.snap and set needs-catchup, and a catchup from p brings f
// back.
func (h *oracleIdemHarness) opWALLost() {
	if !h.follower {
		return
	}
	names, err := h.f.snapFS.List()
	if err != nil {
		h.fail("list snap dir: %v", err)
	}
	hasSnap := false
	for _, n := range names {
		if n == idemSnapFilename {
			hasSnap = true
		}
	}
	if !hasSnap {
		return
	}
	_, snapLSN, _, _, err := h.f.s.readDiskSnapshotFileLocked(idemSnapFilename)
	if err != nil || snapLSN == 0 {
		return
	}
	h.stats["wal-lost"]++
	h.closeNode(&h.f)
	h.f.walFS = sim.NewSimFS(h.rng.Derive(fmt.Sprintf("f-wal-%d", h.opN)))
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.openNode(&h.f, true, true)
	slog.SetDefault(prev)
	h.logf("WAL lost with idem.snap at %d", snapLSN)
	if !h.f.s.NeedsCatchup() {
		h.fail("open with idem.snap at %d and no WAL does not set needs-catchup", snapLSN)
	}
	if _, d, _, _ := h.f.s.WALState(); d != 0 {
		h.fail("open with no WAL has WAL tip %d", d)
	}
	// catchup from p at its WAL tip.
	data, err := h.p.s.SnapshotUpTo(0)
	if err != nil {
		h.fail("p SnapshotUpTo: %v", err)
	}
	a, ok := h.anchors[h.pTail]
	if !ok {
		h.fail("no anchor for the tip %d of p", h.pTail)
	}
	if err := h.f.s.Restore(data, a.term, h.pTail, a.hash); err != nil {
		h.fail("Restore after WAL loss: %v", err)
	}
	if h.f.s.NeedsCatchup() {
		h.fail("Restore does not clear needs-catchup")
	}
	h.tail = h.pTail
	h.sent = h.pTail
	h.leaderCommit = max(h.leaderCommit, h.pTail)
	h.f.s.UnfenceFollower(oracleIdemTerm)
	h.compareStore(h.f.s, h.tail, "catchup after WAL loss")
}

// oracleIdemOps lists the operations and their default weights.  each seed
// draws its own weights from these, so some seeds run many restarts and few
// truncates, and other seeds run the opposite.
var oracleIdemOps = []struct {
	name   string
	weight int
	run    func(h *oracleIdemHarness)
}{
	{
		name:   "claim",
		weight: 25,
		run:    (*oracleIdemHarness).opClaim,
	},
	{
		name:   "tombstone",
		weight: 25,
		run:    (*oracleIdemHarness).opTombstone,
	},
	{
		name:   "ship",
		weight: 12,
		run:    (*oracleIdemHarness).opShip,
	},
	{
		name:   "commit",
		weight: 6,
		run:    (*oracleIdemHarness).opCommit,
	},
	{
		name:   "reclaim",
		weight: 10,
		run:    (*oracleIdemHarness).opReclaim,
	},
	{
		name:   "sweep",
		weight: 2,
		run:    (*oracleIdemHarness).opSweep,
	},
	{
		name:   "restart",
		weight: 6,
		run:    (*oracleIdemHarness).opRestart,
	},
	{
		name:   "replay-reclaim",
		weight: 4,
		run:    (*oracleIdemHarness).opReplayReclaim,
	},
	{
		name:   "truncate",
		weight: 6,
		run: func(h *oracleIdemHarness) {
			h.truncate("live")
		},
	},
	{
		name:   "snapshot",
		weight: 5,
		run:    (*oracleIdemHarness).opSnapshot,
	},
	{
		name:   "wal-lost",
		weight: 3,
		run:    (*oracleIdemHarness).opWALLost,
	},
}

func (h *oracleIdemHarness) pickWeights() {
	h.weights = make([]int, len(oracleIdemOps))
	for i, op := range oracleIdemOps {
		w := op.weight
		if h.rng.IntN(2) == 0 {
			// half of the weights are 0 to 3 times their default.
			w = op.weight * h.rng.IntN(4)
		}
		if op.name == "claim" || op.name == "tombstone" {
			w = max(w, op.weight/2)
		}
		if op.name == "ship" && !h.follower {
			w = 0
		}
		h.weights[i] = w
		h.weightSum += w
	}
}

func (h *oracleIdemHarness) step() {
	h.opN++
	h.clk.Advance(time.Duration(h.rng.IntN(50)) * time.Millisecond)
	r := h.rng.IntN(h.weightSum)
	for i, w := range h.weights {
		if r < w {
			oracleIdemOps[i].run(h)
			return
		}
		r -= w
	}
}

func (h *oracleIdemHarness) finish() {
	if h.follower {
		// send every record and commit all of them.
		var pending []wal.Record
		for _, e := range h.log {
			if e.lsn > h.sent {
				pending = append(pending, h.recs[e.lsn])
			}
		}
		h.leaderCommit = max(h.leaderCommit, h.pTail)
		if err := h.f.s.ApplyReplicatedWithCommit(pending, h.leaderCommit); err != nil {
			h.fail("final ApplyReplicatedWithCommit: %v", err)
		}
		if len(pending) > 0 {
			h.tail = pending[len(pending)-1].LSN
			h.sent = h.tail
		}
	}
	h.f.s.SetCommittedLSN(h.tail)
	h.compareStore(h.f.s, h.tail, "final")
	h.opReclaim()
	h.closeNode(&h.f)
	h.openNode(&h.f, true, true)
	h.installHooks()
	h.f.s.SetCommittedLSN(h.tail)
	h.unfenceF()
	h.compareStore(h.f.s, h.tail, "final restart")
}

func runOracleIdemSeed(t *testing.T, seed uint64) map[string]int {
	rng := sim.NewRand(seed)
	h := &oracleIdemHarness{
		t:        t,
		seed:     seed,
		ctx:      context.Background(),
		rng:      rng,
		clk:      sim.NewSimClock(time.Unix(1_700_000_000, 0)),
		follower: seed%2 == 0,
		recs:     make(map[uint64]wal.Record),
		anchors:  make(map[uint64]oracleIdemAnchor),
		pCommit:  30 + rng.IntN(60),
		stats:    make(map[string]int),
	}
	for i := 0; i < 3+rng.IntN(4); i++ {
		h.keys = append(h.keys, fmt.Sprintf("k%d", i))
	}
	for i := 0; i < 5; i++ {
		h.runs = append(h.runs, ulid.MustNew(uint64(1_700_000_000_000+i+1), nil))
	}
	h.pickWeights()
	h.setup()
	t.Cleanup(func() {
		h.closeNode(&h.f)
		h.closeNode(&h.p)
	})
	ops := *flagOracleIdemOps
	if ops <= 0 {
		ops = 200 + rng.IntN(301)
	}
	for i := 0; i < ops; i++ {
		h.step()
	}
	h.finish()
	return h.stats
}

// TestOracleIdemDifferential drives an idempotency store with random claims,
// tombstones, lagging commits, WAL reclaims, restarts, truncates and catchup
// snapshots, and compares it with a map of the committed records.  odd seeds
// run the store as a primary, even seeds as a follower.
func TestOracleIdemDifferential(t *testing.T) {
	seeds := make([]uint64, 0, *flagOracleIdemSeeds)
	if *flagOracleIdemSeed != 0 {
		seeds = append(seeds, *flagOracleIdemSeed)
	} else {
		for i := 0; i < *flagOracleIdemSeeds; i++ {
			seeds = append(seeds, uint64(7_300_001+i))
		}
	}
	total := make(map[string]int)
	var failed []uint64
	for _, seed := range seeds {
		ok := t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			for k, v := range runOracleIdemSeed(t, seed) {
				total[k] += v
			}
		})
		if !ok {
			failed = append(failed, seed)
		}
	}
	keys := make([]string, 0, len(total))
	for k := range total {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, total[k]))
	}
	t.Logf("seeds=%d failed=%v ops: %s", len(seeds), failed, strings.Join(parts, " "))
}
