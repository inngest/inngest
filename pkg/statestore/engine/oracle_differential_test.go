package engine

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

var (
	oracleSeedsFlag = flag.Int("statestore.oracle.seeds", 50, "number of seeds for TestOracleEngineDifferential")
	oracleSeedFlag  = flag.Uint64("statestore.oracle.seed", 0, "run only this seed of TestOracleEngineDifferential")
	oracleOpsFlag   = flag.Int("statestore.oracle.ops", 0, "operations per seed of TestOracleEngineDifferential, 0 picks 200 to 500")
	oracleNoClaims  = flag.Bool("statestore.oracle.noclaims", false, "skip the claim operations and checks, to find other differences")
	oracleTraceFlag = flag.String("statestore.oracle.trace", "", "run name, such as r0, whose claim state is logged after each operation")
	oracleFaults    = flag.Bool("statestore.oracle.faults", true, "inject I/O errors and crash points into background actions and claim spills")
)

// errOracleWouldBlock is what the test commit waiter returns when it does not
// commit the record that a caller waits for.  the caller then fails the same
// way it fails when its context ends.
var errOracleWouldBlock = errors.New("oracle: commit wait refused")

type oracleRun struct {
	live     bool
	migrated bool
	fnVer    int
	key      string
	steps    map[string]string
}

type oracleIdem struct {
	runID       ulid.ULID
	tomb        bool
	expiresAtMS int64
}

type oracleClaim struct {
	token       uint64
	expiresAtMS int64
	released    bool
}

// oracleState is the committed state that the oracle expects at one LSN.
type oracleState struct {
	runs   map[ulid.ULID]*oracleRun
	idem   map[string]oracleIdem
	claims map[ulid.ULID]oracleClaim
}

func (s *oracleState) claimHeld(runID ulid.ULID) (uint64, bool) {
	c, ok := s.claims[runID]
	if !ok || c.released {
		return 0, false
	}
	return c.token, true
}

// oracleEffect is the change that one WAL record makes to the oracle state.
type oracleEffect struct {
	lsn   uint64
	desc  string
	apply func(*oracleState)
}

// oracleEngineHarness drives one engine with a seeded operation sequence and
// keeps a log of the effect of every WAL record that the replication hook
// sees.  the state at an LSN is the log applied up to that LSN.
type oracleEngineHarness struct {
	t        *testing.T
	seed     uint64
	ctx      context.Context
	rng      *sim.Rand
	faultRNG *sim.Rand
	clk      *sim.SimClock
	pclk     *processClock
	eng      *Engine
	term     uint64

	walFS  *sim.SimFS
	coldFS *sim.SimFS
	auxFS  *sim.SimFS
	// plan injects I/O errors and crash points into the stores of eng.
	plan *faultPlan

	// pCommit is the chance in percent that the hook commits a record.
	pCommit int
	// spillAge is the age at which SpillAux moves idempotency keys and claims
	// to the aux spill store.  with the long age only a WAL reclaim moves
	// them.
	spillAge time.Duration
	// partitionOps is the number of operations left in which no record
	// commits, as on a primary that lost its quorum.  the window ends with a
	// truncate, a restart or a commit.
	partitionOps int
	// noCommitInWaiter makes the commit waiter refuse every wait.
	noCommitInWaiter bool

	recs         map[uint64]wal.Record
	tail         uint64
	opLSNs       []uint64
	log          []oracleEffect
	maxCommitted uint64

	ids     []ulid.ULID
	keys    []string
	acct    uuid.UUID
	fn      uuid.UUID
	history []string
	opN     int
	stepSeq int
	stats   map[string]int
}

func newOracleEngineHarness(t *testing.T, seed uint64) *oracleEngineHarness {
	rng := sim.NewRand(seed)
	h := &oracleEngineHarness{
		t:        t,
		seed:     seed,
		ctx:      context.Background(),
		rng:      rng,
		faultRNG: rng.Derive("faults"),
		clk:      sim.NewSimClock(time.Unix(1_760_900_000, 0)),
		walFS:    sim.NewSimFS(rng.Derive("wal")),
		coldFS:   sim.NewSimFS(rng.Derive("cold")),
		auxFS:    sim.NewSimFS(rng.Derive("aux")),
		plan:     &faultPlan{},
		term:     1,
		pCommit:  30 + rng.IntN(60),
		spillAge: []time.Duration{
			time.Millisecond,
			time.Hour,
		}[rng.IntN(2)],
		recs:  make(map[uint64]wal.Record),
		acct:  uuid.NewSHA1(uuid.NameSpaceOID, []byte("oracle-acct")),
		fn:    uuid.NewSHA1(uuid.NameSpaceOID, []byte("oracle-fn")),
		stats: make(map[string]int),
	}
	for i := 0; i < 6; i++ {
		h.keys = append(h.keys, fmt.Sprintf("k%d", i))
	}
	h.eng = h.open(t, h.walFS, h.coldFS, h.auxFS, true)
	h.eng.Unfence(h.term)
	t.Cleanup(func() {
		if h.eng != nil {
			_ = h.eng.Close()
		}
	})
	return h
}

func (h *oracleEngineHarness) open(t *testing.T, walFS, coldFS, auxFS *sim.SimFS, primary bool) *Engine {
	t.Helper()
	pclk := newProcessClock(h.clk)
	plan := &faultPlan{}
	if primary {
		plan = h.plan
		plan.reset()
	}
	opts := []Option{
		WithClock(pclk),
		WithShardID(1),
		WithArenaBytes(16 << 20),
		WithMaxRuns(512),
		WithAuxMaxEntries(1024),
		WithWALStore(newFaultFS(walFS, "wal", plan), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1024)),
		WithColdStore(newFaultFS(coldFS, "cold", plan), cold.WithSyncIO(true)),
		WithAuxSpillStore(newFaultFS(auxFS, "aux", plan)),
		WithAuxSpillAge(h.spillAge),
		WithKeyTTL(24 * time.Hour),
		WithClaimTTL(2 * time.Hour),
		WithCommitTracking(true),
		WithStartFenced(true),
	}
	if primary {
		opts = append(opts,
			WithReplicationHook(fenceTestRepHook(h.onMutation)),
			WithReadCommitWaiter(h.waitCommit),
		)
	}
	eng, err := New(opts...)
	if err != nil {
		h.fail("open engine: %v", err)
	}
	// the test runs every background action itself, so a seed gives the same
	// sequence on every run.
	eng.stopMaintenance()
	if primary {
		h.pclk = pclk
	}
	return eng
}

// onMutation is the replication hook.  it commits the record or leaves it
// uncommitted, as a quorum ack that comes or does not come before the caller
// stops waiting.
func (h *oracleEngineHarness) onMutation(_ context.Context, rec wal.Record) error {
	cp := rec
	cp.Payload = append([]byte(nil), rec.Payload...)
	h.recs[rec.LSN] = cp
	h.tail = rec.LSN
	h.opLSNs = append(h.opLSNs, rec.LSN)
	if h.partitionOps == 0 && h.rng.IntN(100) < h.pCommit {
		h.commit(rec.LSN)
		return nil
	}
	return context.Canceled
}

// waitCommit is the read commit waiter.  it either commits the records up to
// lsn, as an ack that arrives during the wait, or refuses the wait.
func (h *oracleEngineHarness) waitCommit(_ context.Context, lsn uint64) error {
	if h.eng.CommittedLSN() >= lsn {
		return nil
	}
	h.stats["commit-wait"]++
	if !h.noCommitInWaiter && h.partitionOps == 0 && lsn <= h.tail && h.rng.IntN(100) < 50 {
		h.commit(lsn)
		return nil
	}
	return errOracleWouldBlock
}

func (h *oracleEngineHarness) commit(lsn uint64) {
	h.eng.SetCommittedLSN(lsn)
	if lsn > h.maxCommitted {
		h.maxCommitted = lsn
	}
}

func (h *oracleEngineHarness) fail(format string, args ...any) {
	h.t.Helper()
	start := max(0, len(h.history)-60)
	h.t.Fatalf("seed %d op %d: %s\nlast operations:\n  %s", h.seed, h.opN, fmt.Sprintf(format, args...),
		strings.Join(h.history[start:], "\n  "))
}

func (h *oracleEngineHarness) note(format string, args ...any) {
	h.history = append(h.history, fmt.Sprintf("op=%d ", h.opN)+fmt.Sprintf(format, args...))
}

// stateAt applies the effect log up to lsn to an empty state.
func (h *oracleEngineHarness) stateAt(lsn uint64) *oracleState {
	s := &oracleState{
		runs:   make(map[ulid.ULID]*oracleRun),
		idem:   make(map[string]oracleIdem),
		claims: make(map[ulid.ULID]oracleClaim),
	}
	for _, ef := range h.log {
		if ef.lsn > lsn {
			break
		}
		ef.apply(s)
	}
	return s
}

// anyPrefix reports whether pred is true for the state at some LSN from lo to
// hi.  the engine keeps a key or a claim taken while a record that frees it
// is not committed, so a refusal is correct when some prefix takes it.
func (h *oracleEngineHarness) anyPrefix(lo, hi uint64, pred func(*oracleState) bool) bool {
	s := h.stateAt(lo)
	if pred(s) {
		return true
	}
	for _, ef := range h.log {
		if ef.lsn <= lo {
			continue
		}
		if ef.lsn > hi {
			break
		}
		ef.apply(s)
		if pred(s) {
			return true
		}
	}
	return false
}

// truncateLog drops the effects of records above lsn, as TruncateWAL drops
// the records.
func (h *oracleEngineHarness) truncateLog(lsn uint64) {
	n := sort.Search(len(h.log), func(i int) bool {
		return h.log[i].lsn > lsn
	})
	h.log = h.log[:n]
	for l := range h.recs {
		if l > lsn {
			delete(h.recs, l)
		}
	}
	h.tail = lsn
}

func (h *oracleEngineHarness) beginOp() {
	h.opLSNs = h.opLSNs[:0]
}

// endOp checks that the operation wrote at most one record and that the hook
// saw every record in the WAL, and logs the effect of the record.
func (h *oracleEngineHarness) endOp(desc string, apply func(*oracleState)) (uint64, bool) {
	h.t.Helper()
	_, _, staged, _ := h.eng.WALState()
	if staged != h.tail {
		h.fail("%s: WAL staged LSN %d, the hook saw records up to %d", desc, staged, h.tail)
	}
	switch len(h.opLSNs) {
	case 0:
		return 0, false
	case 1:
	default:
		h.fail("%s: one operation wrote %d records %v", desc, len(h.opLSNs), h.opLSNs)
	}
	lsn := h.opLSNs[0]
	if n := len(h.history); n > 0 {
		h.history[n-1] += fmt.Sprintf(" @%d committed=%d", lsn, h.eng.CommittedLSN())
	}
	if apply != nil {
		h.log = append(h.log, oracleEffect{
			lsn:   lsn,
			desc:  desc,
			apply: apply,
		})
	}
	return lsn, true
}

// allowedErr reports whether err is an outcome that the harness expects.
func allowedErr(err error, allowed ...error) bool {
	if err == nil || errors.Is(err, ErrMutationOutcomeUnknown) || errors.Is(err, errOracleWouldBlock) {
		return true
	}
	for _, a := range allowed {
		if errors.Is(err, a) {
			return true
		}
	}
	return false
}

func (h *oracleEngineHarness) newID() ulid.ULID {
	id := h.rng.NewULID(uint64(h.clk.NowMS()))
	h.ids = append(h.ids, id)
	return id
}

func (h *oracleEngineHarness) runName(runID ulid.ULID) string {
	for i, id := range h.ids {
		if id == runID {
			return fmt.Sprintf("r%d", i)
		}
	}
	return runID.String()
}

// pickID returns a known run, a live one in most cases.
func (h *oracleEngineHarness) pickID(tailState *oracleState) (ulid.ULID, bool) {
	if len(h.ids) == 0 {
		return ulid.ULID{}, false
	}
	if h.rng.IntN(100) < 75 {
		var live []ulid.ULID
		for _, id := range h.ids {
			if r := tailState.runs[id]; r != nil && r.live {
				live = append(live, id)
			}
		}
		if len(live) > 0 {
			return live[h.rng.IntN(len(live))], true
		}
	}
	return h.ids[h.rng.IntN(len(h.ids))], true
}

func (h *oracleEngineHarness) claimKey128(id ulid.ULID) statestore.Key128 {
	return testClaimKey128(h.acct, h.fn, id, "")
}

func (h *oracleEngineHarness) stepData() string {
	roll := h.rng.IntN(100)
	var size int
	switch {
	case roll < 2:
		size = 300 << 10
	case roll < 25:
		size = 1<<10 + h.rng.IntN(8<<10)
	default:
		size = 16 + h.rng.IntN(200)
	}
	return string(makeIncompressibleJSONString(h.rng, size))
}

// --- operations that write records ---

func (h *oracleEngineHarness) opCreate() {
	key := h.keys[h.rng.IntN(len(h.keys))]
	if h.rng.IntN(100) < 15 {
		key = ""
	}
	tailState := h.stateAt(h.tail)
	committed := h.eng.CommittedLSN()
	id := h.newID()
	fnVer := h.opN
	req := testCreateReqFor(id, h.acct, h.fn, key, []byte(fmt.Sprintf(`{"name":"oracle/create","data":{"op":%d}}`, fnVer)))
	req.Meta.AuxVersion = int64(fnVer)
	req.Meta.Body = []byte(key)
	req.Meta.StartedAtSet = true
	req.Meta.StartedAtMS = time.Unix(1_700_000_000, 0).UTC().UnixMilli()
	h.beginOp()
	_, err := h.eng.CreateRecord(h.ctx, req)
	desc := fmt.Sprintf("Create(%s,%q)", h.runName(id), key)
	h.note("%s = %v", desc, err)
	if !allowedErr(err, statestore.ErrAlreadyExists, statestore.ErrTombstoned) {
		h.fail("%s: unexpected error %v", desc, err)
	}
	runID := id
	_, wrote := h.endOp(desc, func(s *oracleState) {
		s.runs[runID] = &oracleRun{
			live:  true,
			fnVer: fnVer,
			key:   key,
			steps: map[string]string{},
		}
		if key != "" {
			s.idem[key] = oracleIdem{
				runID: runID,
			}
		}
	})
	if key == "" {
		return
	}
	_, takenTail := tailState.idem[key]
	if wrote && takenTail {
		h.fail("%s: Create wrote a record for a key that the WAL tail maps to %+v", desc, tailState.idem[key])
	}
	refused := errors.Is(err, statestore.ErrAlreadyExists) || errors.Is(err, statestore.ErrTombstoned)
	if refused && !h.anyPrefix(committed, h.tail, func(s *oracleState) bool {
		_, ok := s.idem[key]
		return ok
	}) {
		h.fail("%s: Create refused a key that no record from the commit point to the WAL tail maps", desc)
	}
}

func (h *oracleEngineHarness) opSaveStep() {
	tailState := h.stateAt(h.tail)
	id, ok := h.pickID(tailState)
	if !ok {
		return
	}
	h.stepSeq++
	sid := fmt.Sprintf("s%d", h.stepSeq)
	data := h.stepData()
	h.beginOp()
	_, err := engAppendItem(h.ctx, h.eng, id, sid, []byte(data), 0)
	desc := fmt.Sprintf("AppendItem(%s,%s,%dB)", h.runName(id), sid, len(data))
	h.note("%s = %v", desc, err)
	if !allowedErr(err, statestore.ErrNotFound) {
		h.fail("%s: unexpected error %v", desc, err)
	}
	runID := id
	_, wrote := h.endOp(desc, func(s *oracleState) {
		if r := s.runs[runID]; r != nil && r.live {
			r.steps[sid] = data
		}
	})
	r := tailState.runs[runID]
	if wrote && (r == nil || !r.live) {
		h.fail("%s: AppendItem wrote a record for a run that is not live at the WAL tail", desc)
	}
}

func (h *oracleEngineHarness) opDelete() {
	tailState := h.stateAt(h.tail)
	id, ok := h.pickID(tailState)
	if !ok {
		return
	}
	tier := TierEmpty
	if ent, ok := h.eng.index.Lookup(id); ok {
		tier = ent.TierState
	}
	h.beginOp()
	err := engDelete(h.ctx, h.eng, id)
	desc := fmt.Sprintf("Delete(%s)", h.runName(id))
	if errors.Is(err, ErrMutationOutcomeUnknown) {
		if tier == TierCold {
			h.stats["cov-uncommitted-cold-delete"]++
		}
		if r := tailState.runs[id]; r != nil && r.live && r.key != "" {
			if cur, ok := tailState.idem[r.key]; ok && cur.runID == id && cur.tomb {
				h.stats["cov-uncommitted-retombstone"]++
			}
		}
	}
	h.note("%s = %v", desc, err)
	if !allowedErr(err) {
		h.fail("%s: unexpected error %v", desc, err)
	}
	runID := id
	_, wrote := h.endOp(desc, func(s *oracleState) {
		r := s.runs[runID]
		if r == nil || !r.live {
			return
		}
		r.live = false
		if r.key == "" {
			return
		}
		cur, ok := s.idem[r.key]
		switch {
		case !ok:
			s.idem[r.key] = oracleIdem{
				runID: runID,
				tomb:  true,
			}
		case cur.runID == runID:
			cur.tomb = true
			s.idem[r.key] = cur
		}
	})
	r := tailState.runs[runID]
	if wrote && (r == nil || !r.live) {
		h.fail("%s: Delete wrote a record for a run that is not live at the WAL tail", desc)
	}
}

func (h *oracleEngineHarness) opMigrate() {
	tailState := h.stateAt(h.tail)
	var id ulid.ULID
	var dead []ulid.ULID
	for _, cur := range h.ids {
		if r := tailState.runs[cur]; r != nil && !r.live {
			dead = append(dead, cur)
		}
	}
	switch roll := h.rng.IntN(100); {
	case roll < 15:
		id = h.newID()
	case roll < 50 && len(dead) > 0:
		// a Migrate of a deleted run lets a later Delete tombstone its key
		// a second time.
		id = dead[h.rng.IntN(len(dead))]
	default:
		var ok bool
		if id, ok = h.pickID(tailState); !ok {
			return
		}
	}
	key := h.keys[h.rng.IntN(len(h.keys))]
	if r := tailState.runs[id]; r != nil {
		key = r.key
	}
	fnVer := h.opN
	data := h.stepData()
	req := testCreateReqFor(id, h.acct, h.fn, key, []byte(fmt.Sprintf(`{"name":"oracle/migrate","data":{"op":%d}}`, fnVer)))
	req.Meta.AuxVersion = int64(fnVer)
	req.Meta.Body = []byte(key)
	req.Meta.StartedAtSet = true
	req.Meta.StartedAtMS = time.Unix(1_700_000_000, 0).UTC().UnixMilli()
	req.Items = []statestore.KeyedBlob{{ID: "m", Data: []byte(data)}}
	req.Order = []string{"m"}
	req.ReplaceIfExists = true
	h.beginOp()
	_, err := h.eng.CreateRecord(h.ctx, req)
	desc := fmt.Sprintf("Migrate(%s,%q,%dB)", h.runName(id), key, len(data))
	h.note("%s = %v", desc, err)
	if !allowedErr(err) {
		h.fail("%s: unexpected error %v", desc, err)
	}
	runID := id
	h.endOp(desc, func(s *oracleState) {
		s.runs[runID] = &oracleRun{
			live:  true,
			fnVer: fnVer,
			key:   key,
			steps: map[string]string{
				"m": data,
			},
		}
	})
}

func (h *oracleEngineHarness) opClaim() {
	tailState := h.stateAt(h.tail)
	id, ok := h.pickID(tailState)
	if !ok {
		return
	}
	committed := h.eng.CommittedLSN()
	ck128 := h.claimKey128(id)
	h.beginOp()
	claim, _, err := engAcquireLease(h.ctx, h.eng, ck128)
	desc := fmt.Sprintf("Claim(%s)", h.runName(id))
	if !allowedErr(err) {
		h.note("%s = %v", desc, err)
		h.fail("%s: unexpected error %v", desc, err)
	}
	runID := id
	var token uint64
	if len(h.opLSNs) == 1 {
		_, tok, _, dErr := decodeWALClaimFinalization(h.recs[h.opLSNs[0]].Payload)
		if dErr != nil {
			h.fail("%s: decode claim record: %v", desc, dErr)
		}
		token = tok
	}
	h.note("%s = claimed %v token %d err %v", desc, claim.Claimed(), token, err)
	_, wrote := h.endOp(desc, func(s *oracleState) {
		s.claims[runID] = oracleClaim{
			token: token,
		}
	})
	_, heldTail := tailState.claimHeld(runID)
	if wrote && heldTail {
		h.fail("%s: a claim record was written while the WAL tail has an active claim", desc)
	}
	if err == nil && !claim.Claimed() && !h.anyPrefix(committed, h.tail, func(s *oracleState) bool {
		_, ok := s.claimHeld(runID)
		return ok
	}) {
		h.fail("%s: AcquireLease refused a claim that is free from the commit point to the WAL tail (%s)", desc, claimDebug(h.eng, claimKey(ck128)))
	}
}

// releaseToken picks the token of the active claim at the WAL tail, or an old
// token in some cases.
func (h *oracleEngineHarness) releaseToken(tailState *oracleState) (ulid.ULID, uint64, bool) {
	var held []ulid.ULID
	for _, id := range h.ids {
		if _, ok := tailState.claimHeld(id); ok {
			held = append(held, id)
		}
	}
	if len(held) == 0 || h.rng.IntN(100) < 8 {
		id, ok := h.pickID(tailState)
		if !ok {
			return ulid.ULID{}, 0, false
		}
		return id, 1 + uint64(h.rng.IntN(200)), true
	}
	id := held[h.rng.IntN(len(held))]
	tok, _ := tailState.claimHeld(id)
	return id, tok, true
}

func (h *oracleEngineHarness) releaseEffect(runID ulid.ULID, token uint64) func(*oracleState) {
	return func(s *oracleState) {
		if c, ok := s.claims[runID]; ok && c.token == token {
			c.released = true
			s.claims[runID] = c
		}
	}
}

func (h *oracleEngineHarness) opRelease() {
	tailState := h.stateAt(h.tail)
	id, token, ok := h.releaseToken(tailState)
	if !ok {
		return
	}
	h.beginOp()
	err := h.eng.ReleaseLease(h.ctx, h.claimKey128(id), token)
	desc := fmt.Sprintf("Release(%s,%d)", h.runName(id), token)
	h.note("%s = %v", desc, err)
	if !allowedErr(err) {
		h.fail("%s: unexpected error %v", desc, err)
	}
	h.endOp(desc, h.releaseEffect(id, token))
}

// opReleaseDuringSpill runs a release while a claim spill to the aux spill
// store is between its scan and its write, the same steps as
// spillClaimStripeIfConfigured for one committed claim.
func (h *oracleEngineHarness) opReleaseDuringSpill() {
	e := h.eng
	tailState := h.stateAt(h.tail)
	var cands []ulid.ULID
	committed := e.CommittedLSN()
	nowMS := e.nowMS()
	for _, id := range h.ids {
		if _, ok := tailState.claimHeld(id); !ok {
			continue
		}
		ent, ok := oracleHotClaim(e, claimKey(h.claimKey128(id)))
		if ok && ent.occupied && !ent.released && !ent.spilling && nowMS < ent.expiresAtMS && ent.walLSN <= committed {
			cands = append(cands, id)
		}
	}
	if len(cands) == 0 {
		return
	}
	id := cands[h.rng.IntN(len(cands))]
	ck128 := h.claimKey128(id)
	ck := claimKey(ck128)

	// Drain any pending claim release overrides before starting the simulated
	// spill so ReleaseLease does not contend on auxSpillMu while
	// ent.spilling is set.
	if err := e.applyCommittedClaimReleases(); err != nil {
		if !errors.Is(err, sim.ErrInjectedIO) {
			h.fail("ReleaseDuringSpill: applyCommittedClaimReleases: %v", err)
		}
		return
	}

	e.lifecycleMu.RLock(0)
	st := e.claims.stripeFor(ck)
	st.mu.Lock()
	slot := st.findSlotLocked(ck)
	if slot == NilSlot {
		st.mu.Unlock()
		e.lifecycleMu.RUnlock(0)
		return
	}
	ent := &st.slots[slot]
	if !ent.occupied || ent.released || ent.spilling || ent.walLSN > committed {
		st.mu.Unlock()
		e.lifecycleMu.RUnlock(0)
		return
	}
	ent.spilling = true
	maxLSN := ent.walLSN
	cand := spilledClaimEntry{
		Key:         ent.keyDigest,
		Token:       ent.token,
		ExpiresAtMS: ent.expiresAtMS,
	}
	st.mu.Unlock()
	e.lifecycleMu.RUnlock(0)

	token := cand.Token
	h.beginOp()
	relErr := e.ReleaseLease(h.ctx, ck128, token)

	e.lifecycleMu.RLock(0)
	e.auxSpillMu.Lock()
	spillErr := e.persistCommittedBeforeAuxWrite(maxLSN, committed)
	if spillErr != nil {
		e.rollbackSpillingClaims([]spilledClaimEntry{cand})
	} else {
		// with faults, the first SpillClaims fails in half of the cases, as
		// an aux disk error does.
		injected := *oracleFaults && h.faultRNG.IntN(2) == 0
		if injected {
			h.plan.arm("aux-write", 1, 0)
			h.stats["spill-write-error"]++
		}
		_, _, spillErr = e.commitSpilledClaimsLocked([]spilledClaimEntry{cand}, st)
		if injected {
			h.plan.disarm()
		}
		if spillErr == nil && maxLSN > 0 {
			advanceAtomicMax(&e.auxSpillMaxLSN, maxLSN)
		}
	}
	e.auxSpillMu.Unlock()
	e.lifecycleMu.RUnlock(0)
	desc := fmt.Sprintf("ReleaseDuringSpill(%s,%d)", h.runName(id), token)
	h.note("%s = %v spill=%v", desc, relErr, spillErr)
	if spillErr != nil && !errors.Is(spillErr, sim.ErrInjectedIO) {
		h.fail("%s: spill: %v", desc, spillErr)
	}
	if !allowedErr(relErr) {
		h.fail("%s: unexpected error %v", desc, relErr)
	}
	h.endOp(desc, h.releaseEffect(id, token))
}

// opCommit moves the commit point forward to a random LSN at or below the WAL
// tail, as acks that arrive after the callers stopped waiting.
func (h *oracleEngineHarness) opCommit() {
	committed := h.eng.CommittedLSN()
	if committed >= h.tail {
		return
	}
	lsn := committed + 1 + uint64(h.rng.IntN(int(h.tail-committed)))
	h.commit(lsn)
	h.note("SetCommittedLSN(%d) tail %d", lsn, h.tail)
}

// --- background actions ---

func (h *oracleEngineHarness) background() {
	e := h.eng
	var (
		name string
		err  error
	)
	h.beginOp()
	if *oracleFaults && h.faultRNG.IntN(100) < 20 {
		// an I/O error in one store, or a crash at one of the next writes,
		// syncs or renames of the action.
		if h.faultRNG.IntN(2) == 0 {
			h.plan.arm([]string{"aux-write", "cold-write", "fsync", "rename"}[h.faultRNG.IntN(4)], 1, 0)
		} else {
			h.plan.arm("", 0, 1+h.faultRNG.IntN(6))
		}
	}
	switch roll := h.rng.IntN(100); {
	case roll < 20:
		tailState := h.stateAt(h.tail)
		id, ok := h.pickID(tailState)
		if !ok {
			h.plan.disarm()
			return
		}
		name = fmt.Sprintf("FlushRun(%s)", h.runName(id))
		err = e.FlushRun(id)
		if errors.Is(err, errOracleWouldBlock) || errors.Is(err, statestore.ErrNotFound) {
			err = nil
		}
	case roll < 30:
		name = "FlushAgedRuns"
		_, err = e.FlushAgedRuns()
	case roll < 50:
		var n int
		n, err = e.ReclaimWAL(0)
		name = fmt.Sprintf("ReclaimWAL=%d ckpt=%d", n, e.CheckpointLSN())
	case roll < 65:
		var idems, claims int
		idems, claims, err = e.SpillAux()
		name = fmt.Sprintf("SpillAux=%d,%d", idems, claims)
	case roll < 75:
		name = "FlushTombstones"
		err = e.FlushTombstones()
	case roll < 82:
		name = "DefragStep"
		_, err = e.DefragStep()
		if errors.Is(err, cold.ErrNoEligibleBlock) || errors.Is(err, cold.ErrDefragAborted) {
			err = nil
		}
	case roll < 87:
		name = "SealActiveColdBlock"
		err = e.SealActiveColdBlock()
	case roll < 94:
		// flush every hot run, the cold tombstones and the aux entries, so the
		// WAL reclaim can move the checkpoint past every record whose state
		// is now on disk.
		tailState := h.stateAt(h.tail)
		flushed := 0
		for _, id := range h.ids {
			if r := tailState.runs[id]; r != nil && r.live {
				if e.FlushRun(id) == nil {
					flushed++
				}
			}
		}
		err = e.FlushTombstones()
		if err == nil {
			_, _, err = e.SpillAux()
		}
		var n int
		if err == nil {
			n, err = e.ReclaimWAL(0)
		}
		name = fmt.Sprintf("FlushAll=%d ReclaimWAL=%d ckpt=%d", flushed, n, e.CheckpointLSN())
	default:
		snapLSN := e.CommittedLSN()
		name = fmt.Sprintf("FlushDirtyForSnapshot(%d)", snapLSN)
		err = e.FlushDirtyForSnapshot(h.ctx, snapLSN, 0)
	}
	h.note("%s = %v", name, err)
	h.stats[strings.FieldsFunc(name, func(r rune) bool {
		return r == '(' || r == '='
	})[0]]++
	h.plan.mu.Lock()
	crashed := h.plan.crashed
	hits := append([]string(nil), h.plan.hits...)
	h.plan.mu.Unlock()
	if len(hits) > 0 {
		h.note("%s faults: %v", name, hits)
		h.stats["fault"]++
	}
	if crashed || storeHalted(e) {
		// the process died inside the action, or a store stopped after a
		// failed sync.  a new process starts from the files.
		h.stats["crash-point"]++
		if *oracleFaults && h.faultRNG.IntN(2) == 0 {
			// Exercise Close() while faultPlan is STILL armed/crashed without
			// calling plan.disarm() first, then power-loss crash and reopen.
			h.note("Close under active faultPlan (crashed=%v halted=%v)", crashed, storeHalted(e))
			h.closeEngineUnderWatchdog("background fault close", true)
			h.stats["close-under-fault"]++
			h.walFS.Crash(sim.PowerLossDropAll)
			h.coldFS.Crash(sim.PowerLossDropAll)
			h.auxFS.Crash(sim.PowerLossDropAll)
			h.reopenAfterStop()
			return
		}
		h.plan.disarm()
		h.restart(true)
		return
	}
	h.plan.disarm()
	if err != nil && !errors.Is(err, errOracleWouldBlock) && !errors.Is(err, sim.ErrInjectedIO) {
		h.fail("%s: unexpected error %v", name, err)
	}
	h.endOp(name, nil)
	if len(h.opLSNs) > 0 {
		h.fail("%s wrote WAL records %v", name, h.opLSNs)
	}
}

// --- restart, truncate and snapshot ---

func (h *oracleEngineHarness) crashOrClose() {
	if h.rng.IntN(4) == 0 {
		h.doubleCrash()
		return
	}
	h.restart(h.rng.IntN(2) != 0)
}

// storeHalted reports whether the WAL or the cold store of e stopped after a
// failed sync.  the process must restart.
func storeHalted(e *Engine) bool {
	return (e.wal != nil && e.wal.Halted()) || (e.cold != nil && e.cold.Halted())
}

// closeEngineUnderWatchdog calls h.eng.Close() and fails if it blocks beyond 5s.
func (h *oracleEngineHarness) closeEngineUnderWatchdog(label string, allowErr bool) {
	h.t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- h.eng.Close()
	}()
	select {
	case err := <-done:
		if err != nil && !allowErr {
			h.fail("%s: Close: %v", label, err)
		}
	case <-time.After(5 * time.Second):
		h.fail("%s: Close deadlocked (exceeded 5s watchdog)", label)
	}
}

// restart stops the engine with a power loss when hard, else with a clean
// close (or close under an active faultPlan on a subset of fault-enabled
// restarts), and opens it again from its files.
func (h *oracleEngineHarness) restart(hard bool) {
	if !hard {
		if *oracleFaults && h.faultRNG.IntN(3) == 0 {
			// Arm a sticky faultPlan without disarming before Close() to verify
			// Engine.Close() completes within 5s under active I/O failure.
			if h.faultRNG.IntN(2) == 0 {
				failOp := []string{"fsync", "cold-write", "aux-write", "rename"}[h.faultRNG.IntN(4)]
				h.plan.arm(failOp, 1<<20, 0)
				h.note("Close under active faultPlan(%s)", failOp)
			} else {
				h.plan.arm("", 0, 1)
				h.note("Close under active faultPlan(crashIn=1)")
			}
			h.closeEngineUnderWatchdog("restart close under active fault", true)
			h.stats["close-under-fault"]++
			h.walFS.Crash(sim.PowerLossDropAll)
			h.coldFS.Crash(sim.PowerLossDropAll)
			h.auxFS.Crash(sim.PowerLossDropAll)
		} else {
			h.note("Close")
			h.closeEngineUnderWatchdog("clean close", false)
			h.stats["close"]++
		}
	} else {
		h.note("hard crash")
		hardCrash(h.t, h.eng, h.pclk, h.walFS, h.coldFS, sim.PowerLossDropAll)
		h.auxFS.Crash(sim.PowerLossDropAll)
		h.stats["crash"]++
	}
	h.reopenAfterStop()
}

func (h *oracleEngineHarness) reopenAfterStop() {
	h.eng = nil
	h.eng = h.open(h.t, h.walFS, h.coldFS, h.auxFS, true)
	_, durable, staged, _ := h.eng.WALState()
	if staged != h.tail || durable != h.tail {
		h.fail("after restart the WAL ends at durable %d staged %d, the hook saw records up to %d", durable, staged, h.tail)
	}
	persisted := h.eng.wal.PersistedCommittedLSN(h.eng.shardID)
	h.note("restart: committed %d persisted %d tail %d", h.eng.CommittedLSN(), persisted, h.tail)
	if persisted > h.maxCommitted {
		h.fail("persisted commit point %d is above every commit point the test gave (%d)", persisted, h.maxCommitted)
	}
	switch roll := h.rng.IntN(100); {
	case roll < 40:
		h.truncate("restart")
	case roll < 75:
		h.eng.Unfence(h.term)
		h.commit(h.tail)
		h.compare(h.eng, h.tail, "restart then commit")
	default:
		h.eng.Unfence(h.term)
	}
}

// doubleCrash executes a 2-crash double-restart sequence:
// Crash #1 -> Reopen #1 -> short recovery/write/background burst -> Crash #2 -> Reopen #2.
func (h *oracleEngineHarness) doubleCrash() {
	h.note("double-crash: crash #1")
	h.restart(true)
	if h.eng.IsFenced() {
		h.eng.Unfence(h.term)
	}
	burst := 2 + h.rng.IntN(4)
	for i := 0; i < burst; i++ {
		h.opN++
		h.clk.Advance(time.Duration(1+h.rng.IntN(5)) * time.Millisecond)
		switch roll := h.rng.IntN(100); {
		case roll < 25:
			h.opCreate()
		case roll < 45:
			h.opSaveStep()
		case roll < 60:
			h.opDelete()
		case roll < 75:
			h.opCommit()
		default:
			h.background()
		}
		if h.eng.IsFenced() {
			h.eng.Unfence(h.term)
		}
	}
	h.note("double-crash: crash #2")
	h.restart(true)
	if h.eng.IsFenced() {
		h.eng.Unfence(h.term)
	}
	h.commit(h.tail)
	h.compare(h.eng, h.tail, "double crash")
	h.stats["double-crash"]++
}

// truncate fences the engine, truncates the WAL to a target at or above the
// persisted commit point and rebuilds, as a deposed primary does.
func (h *oracleEngineHarness) truncate(where string) {
	e := h.eng
	if _, _, _, err := e.Fence(); err != nil {
		h.fail("Fence: %v", err)
	}
	// the WAL refuses a target below the commit point in wal.ckpt or in
	// memory.  after a restart the two are the same.
	persisted := e.wal.PersistedCommittedLSN(e.shardID)
	floor := max(persisted, e.wal.CommittedLSN(e.shardID))
	if floor > h.tail {
		h.fail("commit point %d (persisted %d) is above the WAL tail %d", floor, persisted, h.tail)
	}
	// most truncates remove the whole uncommitted tail, as on a primary whose
	// records never reached the next primary.
	target := floor
	if h.tail > floor && h.rng.IntN(100) < 35 {
		target = floor + uint64(h.rng.IntN(int(h.tail-floor)+1))
	}
	var term, hash uint64
	if target > 0 {
		rec, ok := h.recs[target]
		if !ok {
			h.fail("no record at truncate target %d", target)
		}
		term, hash = rec.Term, rec.PrefixHash
	}
	h.note("%s: TruncateWAL(%d) persisted %d committed %d tail %d", where, target, persisted, e.CommittedLSN(), h.tail)
	if err := e.TruncateWAL(term, target, hash); err != nil {
		if errors.Is(err, ErrNeedCatchup) {
			h.stats["truncate-refused"]++
			h.fail("TruncateWAL(%d) refused at or above the persisted commit point %d: %v", target, persisted, err)
		}
		h.fail("TruncateWAL(%d): %v", target, err)
	}
	if err := e.RebuildFromWAL(target); err != nil {
		h.stats["rebuild-refused"]++
		h.fail("RebuildFromWAL(%d) after a truncate at or above the persisted commit point %d: %v", target, persisted, err)
	}
	h.truncateLog(target)
	h.stats["truncate"]++
	e.Unfence(h.term)
	if h.rng.IntN(100) < 75 {
		h.commit(target)
		h.compare(e, target, where+" then truncate")
	}
}

// snapshot takes a catchup snapshot at the commit point, installs it into a
// fresh engine, replays the records that committed during the flush and
// compares the fresh engine with the oracle.
func (h *oracleEngineHarness) snapshot() {
	e := h.eng
	snapLSN := e.CommittedLSN()
	if snapLSN == 0 {
		return
	}
	snapRec, ok := h.recs[snapLSN]
	if !ok {
		h.fail("no record at the commit point %d", snapLSN)
	}
	if err := e.FlushDirtyForSnapshot(h.ctx, snapLSN, 0); err != nil {
		h.note("snapshot at %d: FlushDirtyForSnapshot = %v", snapLSN, err)
		if errors.Is(err, errOracleWouldBlock) {
			h.stats["snapshot-wait-refused"]++
			return
		}
		h.fail("FlushDirtyForSnapshot(%d): %v", snapLSN, err)
	}
	upTo := e.CommittedLSN()
	snap, err := e.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		h.fail("PinCatchupSnapshotUpTo(%d): %v", snapLSN, err)
	}
	defer snap.Unpin()
	h.note("snapshot at %d: %d cold blocks, %d aux segments, replay to %d", snapLSN, len(snap.ColdBlocks), len(snap.AuxSegments), upTo)

	walFS := sim.NewSimFS(h.rng.Derive("snap-wal"))
	coldFS := sim.NewSimFS(h.rng.Derive("snap-cold"))
	auxFS := sim.NewSimFS(h.rng.Derive("snap-aux"))
	fresh := h.open(h.t, walFS, coldFS, auxFS, false)
	defer func() {
		_ = fresh.Close()
	}()
	if err := fresh.WipeColdAndAuxForInstall(); err != nil {
		h.fail("WipeColdAndAuxForInstall: %v", err)
	}
	// one write for each file, because a sim file copies its whole content on
	// each write.
	var buf []byte
	copyFile := func(size int64, read func(int64, []byte) (int, error), write func(int64, []byte) error) error {
		if int64(cap(buf)) < size {
			buf = make([]byte, size)
		}
		buf = buf[:cap(buf)]
		var off int64
		for off < size {
			n, rErr := read(off, buf[:min(int64(len(buf)), size-off)])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				return rErr
			}
			if n == 0 {
				return nil
			}
			if err := write(off, buf[:n]); err != nil {
				return err
			}
			off += int64(n)
		}
		return nil
	}
	for _, blk := range snap.ColdBlocks {
		name := blk.Filename
		if err := copyFile(blk.Size, func(off int64, b []byte) (int, error) {
			return e.ReadColdBlockChunk(name, off, b)
		}, func(off int64, b []byte) error {
			return fresh.WriteColdBlockChunk(name, off, b)
		}); err != nil {
			h.fail("copy cold block %s: %v", name, err)
		}
		if err := fresh.FinalizeColdBlock(name); err != nil {
			h.fail("FinalizeColdBlock %s: %v", name, err)
		}
	}
	for _, seg := range snap.AuxSegments {
		name := seg.Filename
		if err := copyFile(seg.Size, func(off int64, b []byte) (int, error) {
			return e.ReadAuxSegmentChunk(name, off, b)
		}, func(off int64, b []byte) error {
			return fresh.WriteAuxSegmentChunk(name, off, b)
		}); err != nil {
			h.fail("copy aux segment %s: %v", name, err)
		}
		if err := fresh.FinalizeAuxSegment(name); err != nil {
			h.fail("FinalizeAuxSegment %s: %v", name, err)
		}
	}
	snap.Unpin()
	if err := fresh.ResetFromColdSnapshot(snapRec.Term, snapLSN, snapRec.PrefixHash); err != nil {
		h.fail("ResetFromColdSnapshot(%d): %v", snapLSN, err)
	}
	if upTo > snapLSN {
		var recs []wal.Record
		for l := snapLSN + 1; l <= upTo; l++ {
			rec, ok := h.recs[l]
			if !ok {
				h.fail("no record at %d to replay after the snapshot", l)
			}
			recs = append(recs, rec)
		}
		if err := fresh.ApplyReplicatedWithCommit(recs, upTo); err != nil {
			h.fail("ApplyReplicatedWithCommit(%d..%d): %v", snapLSN+1, upTo, err)
		}
	}
	fresh.UnfenceFollower(h.term)
	h.stats["snapshot"]++
	h.compare(fresh, upTo, fmt.Sprintf("snapshot at %d installed", snapLSN))
}

// --- observation ---

func oracleHotClaim(e *Engine, ck claimKey) (claimEntry, bool) {
	st := e.claims.stripeFor(ck)
	st.mu.Lock()
	defer st.mu.Unlock()
	slot := st.findSlotLocked(ck)
	if slot == NilSlot {
		return claimEntry{}, false
	}
	return st.slots[slot], true
}

// claimView reads the claim of ck the same way AcquireLease decides
// whether a second caller gets it, without a write.
func claimView(e *Engine, ck claimKey) (uint64, bool, error) {
	if err := e.applyCommittedClaimReleases(); err != nil {
		return 0, false, err
	}
	nowMS := e.nowMS()
	if ent, ok := oracleHotClaim(e, ck); ok {
		if !ent.released && nowMS < ent.expiresAtMS {
			return ent.token, true, nil
		}
		return 0, false, nil
	}
	if e.auxSpill == nil {
		return 0, false, nil
	}
	if !e.auxSpill.MayContainClaim(ck, nowMS) {
		return 0, false, nil
	}
	spilled, found, err := e.auxSpill.LookupClaim(ck, nowMS)
	if err != nil || !found {
		return 0, false, err
	}
	return spilled.Token, true, nil
}

// claimDebug describes where e keeps the claim of ck.
func claimDebug(e *Engine, ck claimKey) string {
	var b strings.Builder
	if ent, ok := oracleHotClaim(e, ck); ok {
		fmt.Fprintf(&b, "hot token=%d walLSN=%d released=%v releasePending=%v spilling=%v everSpilled=%v overridePending=%d",
			ent.token, ent.walLSN, ent.released, ent.releasePending, ent.spilling, ent.everSpilled, ent.overridePending)
	} else {
		b.WriteString("not hot")
	}
	if e.auxSpill != nil {
		spilled, found, err := e.auxSpill.LookupClaim(ck, e.nowMS())
		fmt.Fprintf(&b, ", aux found=%v token=%d err=%v", found, spilled.Token, err)
	}
	e.pendingClaimReleaseMu.Lock()
	fmt.Fprintf(&b, ", parked=%d pins=%d", len(e.claimReleasesAwaitingCommit), len(e.pendingClaimReleases))
	e.pendingClaimReleaseMu.Unlock()
	return b.String()
}

// compare checks every run, claim and idempotency key of e against the oracle
// at lsn.  e must have no record above its commit point.
func (h *oracleEngineHarness) compare(e *Engine, lsn uint64, where string) {
	h.t.Helper()
	h.noCommitInWaiter = true
	defer func() {
		h.noCommitInWaiter = false
	}()
	want := h.stateAt(lsn)
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	var diffs []string
	add := func(format string, args ...any) {
		if len(diffs) < 12 {
			diffs = append(diffs, fmt.Sprintf(format, args...))
		}
	}
	for _, id := range h.ids {
		name := h.runName(id)
		w := want.runs[id]
		wantLive := w != nil && w.live
		live, err := e.RecordExists(ctx, id)
		if err != nil {
			add("%s: RecordExists: %v", name, err)
			continue
		}
		if live != wantLive {
			add("%s: exists=%v, oracle %v", name, live, wantLive)
			continue
		}
		if live {
			md, _, err := engLoadMeta(ctx, e, id)
			if err != nil {
				add("%s: LoadMeta: %v", name, err)
			} else if md.AuxVersion != int64(w.fnVer) || string(md.Body) != w.key {
				add("%s: metadata fnVer=%d key=%q, oracle fnVer=%d key=%q", name, md.AuxVersion, string(md.Body), w.fnVer, w.key)
			}
			steps, err := engLoadItems(ctx, e, id)
			if err != nil {
				add("%s: LoadItems: %v", name, err)
			} else {
				got := make(map[string]string, len(steps))
				for k, v := range steps {
					got[k] = string(v)
				}
				if !maps.Equal(got, w.steps) {
					add("%s: steps %v, oracle %v", name, stepSummary(got), stepSummary(w.steps))
				}
			}
		}
		ck := claimKey(h.claimKey128(id))
		tok, held, err := claimView(e, ck)
		wantTok, wantHeld := want.claimHeld(id)
		switch {
		case err != nil:
			add("%s: claim lookup: %v", name, err)
		case held != wantHeld || tok != wantTok:
			add("%s: claim held=%v token=%d, oracle held=%v token=%d (%s)", name, held, tok, wantHeld, wantTok, claimDebug(e, ck))
		}
	}
	for _, k := range h.keys {
		res, err := e.LookupLocalKey(ctx, testKey128Explicit(h.acct, k))
		w, wantOK := want.idem[k]
		present := res.Status != statestore.TTLKeyNotFound
		isTomb := res.Status == statestore.TTLKeyTombstone
		switch {
		case err != nil:
			add("key %s: LookupLocalKey: %v", k, err)
		case !present && wantOK:
			add("key %s: missing, oracle %s tomb=%v", k, h.runName(w.runID), w.tomb)
		case present && !wantOK:
			add("key %s: %s tomb=%v, oracle has no entry", k, h.runName(res.Value), isTomb)
		case present && (res.Value != w.runID || isTomb != w.tomb):
			add("key %s: %s tomb=%v, oracle %s tomb=%v", k, h.runName(res.Value), isTomb, h.runName(w.runID), w.tomb)
		}
	}
	h.stats["compare"]++
	h.note("compare at %d (%s): %d differences", lsn, where, len(diffs))
	if len(diffs) > 0 {
		h.fail("%s: engine differs from the oracle at LSN %d:\n    %s", where, lsn, strings.Join(diffs, "\n    "))
	}
}

func stepSummary(m map[string]string) string {
	keys := slices.Sorted(maps.Keys(m))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%dB", k, len(m[k])))
	}
	return "{" + strings.Join(parts, " ") + "}"
}

// --- driver ---

func (h *oracleEngineHarness) step() {
	h.opN++
	h.clk.Advance(time.Duration(1+h.rng.IntN(5)) * time.Millisecond)
	if h.rng.IntN(100) == 0 {
		// let runs and aux entries age past the flush and spill limits.
		h.clk.Advance(2 * time.Second)
	}
	if h.partitionOps > 0 {
		h.partitionStep()
		return
	}
	if h.rng.IntN(100) < 5 {
		h.partitionOps = 5 + h.rng.IntN(25)
		h.note("partition for %d operations", h.partitionOps)
	}
	switch roll := h.rng.IntN(1000); {
	case roll < 130:
		h.opCreate()
	case roll < 280:
		h.opSaveStep()
	case roll < 350:
		h.opDelete()
	case roll < 410:
		h.opMigrate()
	case roll < 500:
		if !*oracleNoClaims {
			h.opClaim()
		}
	case roll < 580:
		if !*oracleNoClaims {
			h.opRelease()
		}
	case roll < 610:
		if !*oracleNoClaims {
			h.opReleaseDuringSpill()
		}
	case roll < 680:
		h.opCommit()
	case roll < 880:
		h.background()
	case roll < 920:
		h.snapshot()
	case roll < 945:
		h.crashOrClose()
	default:
		h.truncate("live")
	}
	if *oracleTraceFlag != "" {
		for _, id := range h.ids {
			if h.runName(id) == *oracleTraceFlag {
				h.note("trace %s: %s", *oracleTraceFlag, claimDebug(h.eng, claimKey(h.claimKey128(id))))
			}
		}
	}
}

// partitionStep runs one operation while no record commits.  writes and
// background actions mix, so maintenance runs over the uncommitted tail.  the
// last operation ends the window.
func (h *oracleEngineHarness) partitionStep() {
	h.partitionOps--
	if h.partitionOps == 0 {
		switch roll := h.rng.IntN(100); {
		case roll < 60:
			h.truncate("partition end")
		case roll < 85:
			h.crashOrClose()
		default:
			h.commit(h.tail)
			h.note("partition end: SetCommittedLSN(%d)", h.tail)
		}
		return
	}
	switch roll := h.rng.IntN(100); {
	case roll < 10:
		h.opCreate()
	case roll < 20:
		h.opSaveStep()
	case roll < 30:
		h.opDelete()
	case roll < 40:
		h.opMigrate()
	case roll < 47:
		if !*oracleNoClaims {
			h.opClaim()
		}
	case roll < 55:
		if !*oracleNoClaims {
			h.opRelease()
		}
	case roll < 90:
		h.background()
	default:
		h.snapshot()
	}
}

func (h *oracleEngineHarness) finish() {
	h.partitionOps = 0
	h.opN++
	h.commit(h.tail)
	h.compare(h.eng, h.tail, "final commit")
	h.doubleCrash()
	if h.eng.IsFenced() {
		h.eng.Unfence(h.term)
	}
	h.truncate("final")
}

// TestOracleEngineDifferential drives an engine opened the way a replica
// opens it with random writes, commit lag, background actions, restarts,
// truncates and catchup snapshots.  after each truncate, restart and
// snapshot install it compares every run, claim and idempotency key with a
// map model that applies only the records up to the compared LSN.
func TestOracleEngineDifferential(t *testing.T) {
	seeds := make([]uint64, 0, *oracleSeedsFlag)
	if *oracleSeedFlag != 0 {
		seeds = append(seeds, *oracleSeedFlag)
	} else {
		for i := 0; i < *oracleSeedsFlag; i++ {
			seeds = append(seeds, uint64(0x0AC1E000+i))
		}
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			h := newOracleEngineHarness(t, seed)
			ops := *oracleOpsFlag
			if ops == 0 {
				ops = 200 + h.rng.IntN(301)
			}
			for i := 0; i < ops; i++ {
				h.step()
			}
			h.finish()
			if testing.Verbose() {
				t.Logf("seed %d: %d ops, pCommit %d%%, stats %v", seed, ops, h.pCommit, h.stats)
			}
		})
	}
}
