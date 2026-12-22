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
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

const (
	// a budget seed has 2 sprigs of 128 slots.  each maps 8192 bytes, so
	// every sprig growth needs new budget bytes.  a 1s tombstone TTL lets
	// tombstones expire within one seed.
	oracleBudgetInitialRuns = 256
	oracleBudgetSprigs      = 2
	oracleBudgetTombTTL     = time.Second
)

var (
	oracleSeedsFlag = flag.Int("statestore.oracle.seeds", 50, "number of seeds for TestOracleEngineDifferential")
	oracleSeedFlag  = flag.Uint64("statestore.oracle.seed", 0, "run only this seed of TestOracleEngineDifferential")
	oracleOpsFlag   = flag.Int("statestore.oracle.ops", 0, "operations per seed of TestOracleEngineDifferential, 0 picks 200 to 500")
	oracleFaults    = flag.Bool("statestore.oracle.faults", true, "inject I/O errors and crash points into background actions")
	oracleBudgetDiv = flag.Int("statestore.oracle.budget.every", 4, "attach a RunIndexBudget at the soft watermark to seeds divisible by this number, 0 for none")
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
	runID ulid.ULID
	tomb  bool
}

// oracleState is the committed state that the oracle expects at one LSN.
type oracleState struct {
	runs map[ulid.ULID]*oracleRun
	idem map[string]oracleIdem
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
	// budgetLimit is the RunIndexBudget of each primary open, 0 for none.
	// the initial index is 88% of the limit, so the budget is at the soft
	// watermark from the start and a sprig growth passes the hard limit.
	budgetLimit int64
	budget      *RunIndexBudget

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
	if div := uint64(*oracleBudgetDiv); div > 0 && seed%div == 0 {
		initBytes, err := EstimateInitialRunIndexBytes(512, oracleBudgetInitialRuns, oracleBudgetSprigs)
		if err != nil {
			t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
		}
		h.budgetLimit = initBytes * 100 / 88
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
		WithWALStore(newFaultFS(walFS, "wal", plan), wal.WithPerShardLSN(true), wal.WithSegmentBytes(1024)),
		WithColdStore(newFaultFS(coldFS, "cold", plan), cold.WithSyncIO(true)),
		WithKeyTTL(24 * time.Hour),
		WithCommitTracking(true),
		WithStartFenced(true),
	}
	if primary {
		opts = append(opts,
			WithReplicationHook(fenceTestRepHook(h.onMutation)),
			WithReadCommitWaiter(h.waitCommit),
		)
		if h.budgetLimit > 0 {
			h.budget = NewRunIndexBudget(h.budgetLimit)
			opts = append(opts,
				WithRunIndexBudget(h.budget),
				WithInitialMaxRuns(oracleBudgetInitialRuns),
				WithNumSprigs(oracleBudgetSprigs),
				WithTombstoneTTL(oracleBudgetTombTTL),
			)
		}
	}
	eng, err := New(opts...)
	if err != nil {
		h.fail("open engine: %v", err)
	}
	if primary && h.budget != nil && !h.budget.SoftPressure() {
		h.fail("open engine: budget is below the soft watermark (used %d of %d)", h.budget.UsedBytes(), h.budget.LimitBytes())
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
		runs: make(map[ulid.ULID]*oracleRun),
		idem: make(map[string]oracleIdem),
	}
	for _, ef := range h.log {
		if ef.lsn > lsn {
			break
		}
		ef.apply(s)
	}
	return s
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
	_ = tailState
	id := h.newID()
	fnVer := h.opN
	req := testCreateReqFor(id, h.acct, h.fn, key, []byte(fmt.Sprintf(`{"name":"oracle/create","data":{"op":%d}}`, fnVer)))
	req.Meta.AuxVersion = int64(fnVer)
	req.Meta.Body = []byte(key)
	req.Meta.StartedAtSet = true
	req.Meta.StartedAtMS = time.Unix(1_700_000_000, 0).UTC().UnixMilli()
	var needsGrowth, full bool
	if h.budget != nil {
		// the runtime applier adds committed records to the index in the
		// background.  a record that it applies after this check takes the
		// slot that the check found empty.
		_ = h.eng.Runtime().DrainApply(h.ctx)
	}
	soft := h.budget != nil && h.budget.SoftPressure()
	if soft {
		needsGrowth, full = admissionNeedsGrowth(h.eng, id)
	}
	h.beginOp()
	_, err := h.eng.CreateRecord(h.ctx, req)
	desc := fmt.Sprintf("Create(%s,%q)", h.runName(id), key)
	h.note("%s = %v", desc, err)
	if errors.Is(err, ErrIndexBudgetSoftLimit) {
		// the budget may reject a create only when the run needs a sprig
		// growth that reserves new budget bytes.  the run stays in h.ids, so
		// each compare checks that it does not exist.
		if !soft || !needsGrowth {
			h.fail("%s: ErrIndexBudgetSoftLimit while the sprig has an empty slot, an expired tombstone or a growth that needs no new bytes", desc)
		}
		if len(h.opLSNs) != 0 {
			h.fail("%s: a rejected create wrote WAL records %v", desc, h.opLSNs)
		}
		h.stats["budget-soft-reject"]++
		h.endOp(desc, nil)
		return
	}
	if soft && len(h.opLSNs) > 0 {
		if needsGrowth {
			h.fail("%s: create admitted at the soft watermark while its sprig needs a growth that reserves new bytes", desc)
		}
		h.stats["budget-admit-under-soft"]++
		if full {
			h.stats["budget-expired-reuse-under-soft"]++
		}
	}
	if !allowedErr(err, statestore.ErrAlreadyExists, statestore.ErrTombstoned) {
		h.fail("%s: unexpected error %v", desc, err)
	}
	runID := id
	_, _ = h.endOp(desc, func(s *oracleState) {
		s.runs[runID] = &oracleRun{
			live:  true,
			fnVer: fnVer,
			key:   key,
			steps: map[string]string{},
		}
	})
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
		tier = ent.TierState()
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
	req.Items = []record.KeyedBlob{{ID: "m", Data: []byte(data)}}
	req.Order = []string{"m"}
	req.ReplaceIfExists = true
	needsGrowth := false
	if h.budget != nil {
		needsGrowth, _ = admissionNeedsGrowth(h.eng, id)
	}
	h.beginOp()
	_, err := h.eng.CreateRecord(h.ctx, req)
	desc := fmt.Sprintf("Migrate(%s,%q,%dB)", h.runName(id), key, len(data))
	h.note("%s = %v", desc, err)
	if errors.Is(err, ErrIndexFull) && needsGrowth && len(h.opLSNs) == 0 {
		// on a budget seed a sprig growth passes the hard limit.
		h.stats["budget-migrate-index-full"]++
		h.endOp(desc, nil)
		return
	}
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
	case roll < 65:
		var n int
		n, err = e.ReclaimWAL(0)
		name = fmt.Sprintf("ReclaimWAL=%d ckpt=%d", n, e.CheckpointLSN())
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

// storeHalted reports whether the WAL, the cold store, or the shard runtime of
// e stopped after a fatal storage error.  the process must restart.
func storeHalted(e *Engine) bool {
	return (e.hasWAL() && e.rt.WALHalted()) ||
		(e.cold != nil && e.cold.Halted()) ||
		(e.rt != nil && e.rt.UnhealthyError() != nil)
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
	persisted := h.eng.rt.WAL().PersistedCommittedLSN(h.eng.shardID)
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
	persisted := e.rt.WAL().PersistedCommittedLSN(e.shardID)
	floor := max(persisted, e.rt.WAL().CommittedLSN(e.shardID))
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
	h.note("snapshot at %d: %d cold blocks, replay to %d", snapLSN, len(snap.ColdBlocks), upTo)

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
			return e.readColdBlockChunk(name, off, b)
		}, func(off int64, b []byte) error {
			return fresh.WriteColdBlockChunk(name, off, b)
		}); err != nil {
			h.fail("copy cold block %s: %v", name, err)
		}
		if err := fresh.FinalizeColdBlock(name); err != nil {
			h.fail("FinalizeColdBlock %s: %v", name, err)
		}
	}
	snap.Unpin()
	fresh.CopyRunCutForTest(h.t, snap)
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

// compare checks every run of e against the oracle at lsn. e must have no
// record above its commit point.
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
	budgetTotals := make(map[string]int)
	budgetSeeds := 0
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			h := newOracleEngineHarness(t, seed)
			ops := *oracleOpsFlag
			if ops == 0 {
				ops = 200 + h.rng.IntN(301)
			}
			if h.budget != nil {
				// creates fill the fixed size index until its sprigs are
				// full.  a later delete then leaves a tombstone in a full
				// sprig, which a create can reuse once it expires.
				budgetSeeds++
				n := oracleBudgetInitialRuns + h.rng.Derive("prefill").IntN(8)
				for i := 0; i < n; i++ {
					h.opN++
					h.opCreate()
				}
			}
			for i := 0; i < ops; i++ {
				h.step()
			}
			h.finish()
			for k, v := range h.stats {
				if strings.HasPrefix(k, "budget-") {
					budgetTotals[k] += v
				}
			}
			if testing.Verbose() {
				t.Logf("seed %d: %d ops, pCommit %d%%, stats %v", seed, ops, h.pCommit, h.stats)
			}
		})
	}
	if t.Failed() || *oracleSeedFlag != 0 || budgetSeeds == 0 {
		return
	}
	for _, k := range []string{"budget-soft-reject", "budget-admit-under-soft", "budget-expired-reuse-under-soft"} {
		if budgetTotals[k] == 0 {
			t.Fatalf("no budget seed covered %q, totals %v", k, budgetTotals)
		}
	}
	t.Logf("%d budget seeds, totals %v", budgetSeeds, budgetTotals)
}
