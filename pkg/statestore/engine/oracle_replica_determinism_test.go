package engine

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/statestore"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

var (
	detSeedsFlag  = flag.Int("statestore.det.seeds", 64, "number of seeds for TestOracleReplicaDeterminism")
	detSeedFlag   = flag.Uint64("statestore.det.seed", 0, "run only this seed of TestOracleReplicaDeterminism")
	detOpsFlag    = flag.Int("statestore.det.ops", 0, "operations per seed of TestOracleReplicaDeterminism, 0 picks 400 to 1000")
	detFaultsFlag = flag.Bool("statestore.det.faults", true, "inject I/O errors and crash points into the followers of TestOracleReplicaDeterminism")
	detNoClaims   = flag.Bool("statestore.det.noclaims", false, "leave claims out of the compared state, to find other differences")
	detTraceFlag  = flag.String("statestore.det.trace", "", "key, such as k2, or run, such as r11, whose state on every node is logged after each operation")
	detSkipFlag   = flag.String("statestore.det.skip", "", "comma list of follower actions to leave out: restart, snapshot, skew, inbatch, background")
)

// detSkip reports whether the -statestore.det.skip flag leaves out action.
// the random choices stay the same, so the rest of a seed does not move.
func detSkip(action string) bool {
	return strings.Contains(","+*detSkipFlag+",", ","+action+",")
}

// detClock is the clock of one process.  its wall time is the shared sim
// clock plus the skew of the node.  while the harness reads the state of the
// node, it returns the reference time, so every node is read at one time.
type detClock struct {
	*processClock
	node *detNode
}

func (c *detClock) Now() time.Time {
	if c.node.pinMS != 0 {
		return time.UnixMilli(c.node.pinMS)
	}
	return c.parent.Now().Add(c.node.skew)
}

func (c *detClock) NowMS() int64 {
	return c.Now().UnixMilli()
}

// detNode is one replica with its process, its files and its local schedule.
type detNode struct {
	name    string
	primary bool
	eng     *Engine
	coord   *wal.NodeWALCoordinator
	clk     *detClock
	skew    time.Duration
	pinMS   int64

	walFS, coldFS, auxFS *sim.SimFS
	plan                 *faultPlan

	// sent is the last LSN in the WAL of a follower.  commit is the leader
	// commit point that the follower got.
	sent   uint64
	commit uint64
	// inBatch runs once after the inBatchAt-th record of the next batch
	// applies, as a background pass that runs at the same time as the apply.
	inBatch   func()
	inBatchAt int
}

// detHarness drives one primary and two or three followers.  the primary
// takes random client writes and commits each record.  each follower gets
// the records through the follower apply path and runs its own local
// schedule.  at each checkpoint every replica must show the same state as
// the primary, and the primary must match the oracle model.
type detHarness struct {
	t        *testing.T
	seed     uint64
	ctx      context.Context
	rng      *sim.Rand
	faultRNG *sim.Rand
	clk      *sim.SimClock
	term     uint64
	long     bool
	ops      int
	stats    map[string]int

	P *detNode
	F []*detNode
	// applying is the follower whose batch applies now.
	applying *detNode

	recs   map[uint64]wal.Record
	tail   uint64
	opLSNs []uint64
	log    []oracleEffect
	// prefixHash records the hash of stateAt(lsn) when lsn is first appended,
	// so checkModel can verify later ops never mutate an earlier prefix's model.
	prefixHash map[uint64]uint64

	ids     []statev2.ID
	keys    []string
	acct    uuid.UUID
	fn      uuid.UUID
	hist    []string
	opN     int
	stepSeq int
}

func newDetHarness(t *testing.T, seed uint64) *detHarness {
	rng := sim.NewRand(seed)
	h := &detHarness{
		t:          t,
		seed:       seed,
		ctx:        context.Background(),
		rng:        rng,
		faultRNG:   rng.Derive("faults"),
		clk:        sim.NewSimClock(time.Unix(1_760_900_000, 0)),
		term:       1,
		long:       seed%2 == 1,
		stats:      make(map[string]int),
		recs:       make(map[uint64]wal.Record),
		prefixHash: make(map[uint64]uint64),
		acct:       uuid.NewSHA1(uuid.NameSpaceOID, []byte("det-acct")),
		fn:         uuid.NewSHA1(uuid.NameSpaceOID, []byte("det-fn")),
	}
	for i := 0; i < 5; i++ {
		h.keys = append(h.keys, fmt.Sprintf("k%d", i))
	}
	h.P = h.newNode("P", true)
	h.openNode(h.P)
	h.P.eng.Unfence(h.term)
	for i := 0; i < 2+rng.IntN(2); i++ {
		f := h.newNode(fmt.Sprintf("F%d", i+1), false)
		h.openNode(f)
		f.eng.UnfenceFollower(h.term)
		h.F = append(h.F, f)
	}
	// the follower apply reaches this point after each record of a batch.
	sim.SetPointHook(func(point string) {
		n := h.applying
		if point != "engine.apply.after_record" || n == nil || n.inBatch == nil {
			return
		}
		if n.inBatchAt--; n.inBatchAt <= 0 {
			fn := n.inBatch
			n.inBatch = nil
			fn()
		}
	})
	t.Cleanup(func() {
		sim.SetPointHook(nil)
		for _, n := range append([]*detNode{h.P}, h.F...) {
			if n.eng != nil {
				_ = n.eng.Close()
				_ = n.coord.Close()
			}
		}
	})
	return h
}

func (h *detHarness) newNode(name string, primary bool) *detNode {
	return &detNode{
		name:    name,
		primary: primary,
		walFS:   sim.NewSimFS(h.rng.Derive(name + "-wal")),
		coldFS:  sim.NewSimFS(h.rng.Derive(name + "-cold")),
		auxFS:   sim.NewSimFS(h.rng.Derive(name + "-aux")),
		plan:    &faultPlan{},
	}
}

// openNode opens the engine of n the way cluster/node.go opens a run shard:
// a WAL coordinator, a reclaim hook, commit tracking, a fenced start, a cold
// store and an aux spill store.
func (h *detHarness) openNode(n *detNode) {
	h.t.Helper()
	n.plan.reset()
	n.clk = &detClock{
		processClock: newProcessClock(h.clk),
		node:         n,
	}
	w, err := wal.Open(newFaultFS(n.walFS, "wal", n.plan), wal.WithPerShardLSN(true), wal.WithClock(n.clk), wal.WithSegmentBytes(2048))
	if err != nil {
		h.fail("%s: wal.Open: %v", n.name, err)
	}
	n.coord = wal.NewNodeWALCoordinator(w, n.clk)
	spillAge := time.Second
	if h.long {
		spillAge = time.Hour
	}
	opts := []Option{
		WithClock(n.clk),
		WithShardID(1),
		WithSharedWAL(n.coord),
		WithReclaimHookWithLSN(func(_ ulid.ULID, _ uint32, _ uint64, release func()) {
			release()
		}),
		WithCommitTracking(true),
		WithStartFenced(true),
		WithColdStore(newFaultFS(n.coldFS, "cold", n.plan), cold.WithSyncIO(true)),
		WithAuxSpillStore(newFaultFS(n.auxFS, "aux", n.plan)),
		WithArenaBytes(16 << 20),
		WithMaxRuns(512),
		WithAuxMaxEntries(1024),
		WithAuxSpillAge(spillAge),
		WithKeyTTL(24 * time.Hour),
		WithClaimTTL(2 * time.Hour),
		WithFlushAge(time.Second),
	}
	if n.primary {
		opts = append(opts,
			WithReplicationHook(fenceTestRepHook(h.onMutation)),
			WithReadCommitWaiter(h.waitCommit),
		)
	}
	eng, err := New(opts...)
	if err != nil {
		h.fail("%s: open engine: %v", n.name, err)
	}
	// the harness runs every background action itself, so a seed gives the
	// same schedule on every run.
	eng.stopMaintenance()
	n.eng = eng
}

func (h *detHarness) onMutation(_ context.Context, rec wal.Record) error {
	cp := rec
	cp.Payload = append([]byte(nil), rec.Payload...)
	h.recs[rec.LSN] = cp
	h.tail = rec.LSN
	h.opLSNs = append(h.opLSNs, rec.LSN)
	h.P.eng.SetCommittedLSN(rec.LSN)
	return nil
}

func (h *detHarness) waitCommit(_ context.Context, lsn uint64) error {
	if h.P.eng.CommittedLSN() >= lsn {
		return nil
	}
	if lsn <= h.tail {
		h.P.eng.SetCommittedLSN(lsn)
		return nil
	}
	return errOracleWouldBlock
}

func (h *detHarness) note(format string, args ...any) {
	h.hist = append(h.hist, fmt.Sprintf("op=%d ", h.opN)+fmt.Sprintf(format, args...))
}

func (h *detHarness) rerun() string {
	if h.ops == 0 {
		return "rerun: go test ./pkg/statestore/engine -run " + h.t.Name()
	}
	return fmt.Sprintf("rerun: go test ./pkg/statestore/engine -run TestOracleReplicaDeterminism -statestore.det.seed=%d -statestore.det.ops=%d -statestore.det.faults=%v -statestore.det.noclaims=%v -statestore.det.skip=%q",
		h.seed, h.ops, *detFaultsFlag, *detNoClaims, *detSkipFlag)
}

func (h *detHarness) fail(format string, args ...any) {
	h.t.Helper()
	start := max(0, len(h.hist)-60)
	h.t.Fatalf("seed %d op %d: %s\n%s\nlast operations:\n  %s", h.seed, h.opN, fmt.Sprintf(format, args...),
		h.rerun(), strings.Join(h.hist[start:], "\n  "))
}

// failDiverged reports a divergence with the history of the diverging keys
// and the local events of the diverging node.
func (h *detHarness) failDiverged(n *detNode, keys []string, msg string) {
	h.t.Helper()
	quoted := make([]string, 0, len(keys))
	for _, k := range keys {
		quoted = append(quoted, regexp.QuoteMeta(k))
	}
	re := regexp.MustCompile(`\b(` + strings.Join(quoted, "|") + `)\b`)
	var rel []string
	for _, ln := range h.hist {
		local := n != nil && strings.Contains(ln, " "+n.name+" ")
		if re.MatchString(ln) || local {
			rel = append(rel, ln)
		}
	}
	if len(rel) > 80 {
		rel = rel[len(rel)-80:]
	}
	h.t.Fatalf("seed %d op %d: %s\n%s\nhistory of %s and the local events of the node:\n  %s",
		h.seed, h.opN, msg, h.rerun(), strings.Join(keys, " "), strings.Join(rel, "\n  "))
}

// --- the oracle model ---

func (h *detHarness) stateAt(lsn uint64) *oracleState {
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

func hashOracleState(s *oracleState) uint64 {
	f := fnv.New64a()
	runIDs := make([]string, 0, len(s.runs))
	runByStr := make(map[string]*oracleRun, len(s.runs))
	for id, r := range s.runs {
		k := id.String()
		runIDs = append(runIDs, k)
		runByStr[k] = r
	}
	sort.Strings(runIDs)
	for _, k := range runIDs {
		r := runByStr[k]
		_, _ = fmt.Fprintf(f, "run %s live=%v mig=%v fv=%d key=%q\n", k, r.live, r.migrated, r.fnVer, r.key)
		for _, sk := range sortedKeys(r.steps) {
			_, _ = fmt.Fprintf(f, "  step %s=%s\n", sk, r.steps[sk])
		}
	}
	for _, k := range sortedKeys(s.idem) {
		im := s.idem[k]
		_, _ = fmt.Fprintf(f, "idem %s run=%s tomb=%v exp=%d\n", k, im.runID.String(), im.tomb, im.expiresAtMS)
	}
	claimIDs := make([]string, 0, len(s.claims))
	claimByStr := make(map[string]oracleClaim, len(s.claims))
	for id, c := range s.claims {
		k := id.String()
		claimIDs = append(claimIDs, k)
		claimByStr[k] = c
	}
	sort.Strings(claimIDs)
	for _, k := range claimIDs {
		c := claimByStr[k]
		_, _ = fmt.Fprintf(f, "claim %s tok=%d exp=%d rel=%v\n", k, c.token, c.expiresAtMS, c.released)
	}
	return f.Sum64()
}

// endOp checks that a client write wrote at most one record and logs its
// effect on the model.
func (h *detHarness) endOp(desc string, apply func(*oracleState)) (uint64, bool) {
	h.t.Helper()
	switch len(h.opLSNs) {
	case 0:
		return 0, false
	case 1:
	default:
		h.fail("%s: one operation wrote %d records %v", desc, len(h.opLSNs), h.opLSNs)
	}
	lsn := h.opLSNs[0]
	h.opLSNs = h.opLSNs[:0]
	if n := len(h.hist); n > 0 {
		h.hist[n-1] += fmt.Sprintf(" @%d", lsn)
	}
	if apply != nil {
		h.log = append(h.log, oracleEffect{
			lsn:   lsn,
			desc:  desc,
			apply: apply,
		})
	}
	h.prefixHash[lsn] = hashOracleState(h.stateAt(lsn))
	return lsn, true
}

func (h *detHarness) runName(runID ulid.ULID) string {
	for i, id := range h.ids {
		if id.RunID == runID {
			return fmt.Sprintf("r%d", i)
		}
	}
	return runID.String()
}

func (h *detHarness) newID() statev2.ID {
	id := statev2.ID{
		RunID:      h.rng.NewULID(uint64(h.clk.NowMS())),
		FunctionID: h.fn,
		Tenant: statev2.Tenant{
			AccountID: h.acct,
			EnvID:     h.acct,
			AppID:     h.fn,
		},
	}
	h.ids = append(h.ids, id)
	return id
}

// pick returns a known run, a recent one in most cases.
func (h *detHarness) pick() (statev2.ID, bool) {
	if len(h.ids) == 0 {
		return statev2.ID{}, false
	}
	i := h.rng.IntN(len(h.ids))
	if h.rng.IntN(100) < 70 {
		i = len(h.ids) - 1 - h.rng.IntN(min(len(h.ids), 8))
	}
	return h.ids[i], true
}

func (h *detHarness) stepData() string {
	size := 16 + h.rng.IntN(200)
	if h.rng.IntN(100) < 20 {
		size = 1<<10 + h.rng.IntN(4<<10)
	}
	return string(makeIncompressibleJSONString(h.rng, size))
}

// --- client writes on the primary ---

func (h *detHarness) clientOp() {
	e := h.P.eng
	ctx := h.ctx
	h.opLSNs = h.opLSNs[:0]
	switch r := h.rng.IntN(1000); {
	case r < 120:
		key := h.keys[h.rng.IntN(len(h.keys))]
		if h.rng.IntN(100) < 20 {
			key = ""
		}
		var id statev2.ID
		if h.rng.IntN(100) < 8 && len(h.ids) > 0 {
			id, _ = h.pick()
		} else {
			id = h.newID()
		}
		h.opCreate(id, key)
	case r < 300:
		id, ok := h.pick()
		if !ok {
			return
		}
		h.opSaveStep(id)
	case r < 340:
		id, ok := h.pick()
		if !ok {
			return
		}
		var p []string
		for j := 0; j < h.rng.IntN(4); j++ {
			p = append(p, fmt.Sprintf("p%d", h.rng.IntN(6)))
		}
		err := e.SavePending(ctx, id, p)
		h.clientDone(fmt.Sprintf("SavePending(%s,%v)", h.runName(id.RunID), p), err, []error{statestore.ErrNotFound}, nil)
	case r < 380:
		id, ok := h.pick()
		if !ok {
			return
		}
		err := e.UpdateMetadata(ctx, id, statev2.MutableConfig{
			StartedAt:      time.Unix(1_700_000_000+int64(h.rng.IntN(1000)), 0).UTC(),
			RequestVersion: h.rng.IntN(3),
			ForceStepPlan:  h.rng.IntN(2) == 0,
			HasAI:          h.rng.IntN(2) == 0,
		})
		h.clientDone(fmt.Sprintf("UpdateMetadata(%s)", h.runName(id.RunID)), err, []error{statestore.ErrNotFound}, nil)
	case r < 410:
		id, ok := h.pick()
		if !ok {
			return
		}
		d := h.rng.IntN(200) - 50
		err := e.IncrementMetadataSize(ctx, id, d)
		h.clientDone(fmt.Sprintf("IncrementMetadataSize(%s,%d)", h.runName(id.RunID), d), err, []error{statestore.ErrNotFound}, nil)
	case r < 470:
		id, ok := h.pick()
		if !ok {
			return
		}
		h.opDelete(id)
	case r < 530:
		id, ok := h.pick()
		if !ok {
			return
		}
		hid := fmt.Sprintf("d%d", h.rng.IntN(4))
		st := []enums.DeferStatus{enums.DeferStatusAfterRun, enums.DeferStatusScheduled, enums.DeferStatusAborted}[h.rng.IntN(3)]
		var err error
		switch h.rng.IntN(3) {
		case 0:
			err = testSaveDefer(ctx, e, id, statev2.Defer{
				FnSlug:         "app-fn",
				HashedID:       hid,
				ScheduleStatus: st,
				Input:          json.RawMessage(fmt.Sprintf(`{"op":%d}`, h.opN)),
			})
		case 1:
			err = testSetDeferStatus(ctx, e, id, hid, st)
		default:
			err = testSaveRejectedDefer(ctx, e, id, "app-fn", hid)
		}
		h.clientDone(fmt.Sprintf("Defer(%s,%s,%v)", h.runName(id.RunID), hid, st), err, []error{statestore.ErrNotFound}, nil)
	case r < 610:
		id, ok := h.pick()
		if !ok {
			return
		}
		ib := fmt.Sprintf("ib%d", h.rng.IntN(2))
		wid := fmt.Sprintf("w%d", h.rng.IntN(3))
		var err error
		switch h.rng.IntN(5) {
		case 0:
			h.stepSeq++
			msg := statev2.InboxMessage{
				StepID: fmt.Sprintf("im%d", h.stepSeq),
				Inbox:  ib,
				Value:  []byte(fmt.Sprintf(`{"m":%d}`, h.stepSeq)),
			}
			if h.rng.IntN(5) == 0 {
				msg.MaxSteps = 3 + h.rng.IntN(5)
			}
			_, err = testSaveInboxMessage(ctx, e, id, msg)
		case 1:
			w := statev2.InboxWait{
				ID:    wid,
				Inbox: ib,
				Timer: h.rng.IntN(2) == 0,
			}
			if h.rng.IntN(3) == 0 {
				w.Seen = fmt.Sprintf("im%d", max(1, h.stepSeq-h.rng.IntN(3)))
			}
			_, err = testRecordInboxWait(ctx, e, id, w)
		case 2:
			_, err = testTimeoutInboxWait(ctx, e, id, ib, wid, []byte(`null`))
		case 3:
			h.stepSeq++
			_, _, err = testCloseInbox(ctx, e, id, statev2.InboxClose{
				StepID: fmt.Sprintf("ic%d", h.stepSeq),
				Inbox:  ib,
			})
		default:
			err = e.DeleteMailboxWait(ctx, id.RunID, ib, wid)
		}
		h.clientDone(fmt.Sprintf("Inbox(%s,%s,%s)", h.runName(id.RunID), ib, wid), err, []error{statestore.ErrNotFound}, nil)
	case r < 740:
		id, ok := h.pick()
		if !ok {
			return
		}
		_, _, err := testAcquireClaim(ctx, e, statev2.Metadata{ID: id})
		var (
			token uint64
			exp   int64
		)
		if len(h.opLSNs) == 1 {
			_, tok, expMS, dErr := decodeWALClaimFinalization(h.recs[h.opLSNs[0]].Payload)
			if dErr != nil {
				h.fail("decode claim record: %v", dErr)
			}
			token, exp = tok, expMS
		}
		runID := id.RunID
		h.clientDone(fmt.Sprintf("Claim(%s) token %d", h.runName(runID), token), err, nil, func(s *oracleState) {
			s.claims[runID] = oracleClaim{
				token:       token,
				expiresAtMS: exp,
			}
		})
	case r < 840:
		tail := h.stateAt(h.tail)
		var held []statev2.ID
		for _, id := range h.ids {
			if _, ok := tail.claimHeld(id.RunID); ok {
				held = append(held, id)
			}
		}
		if len(held) == 0 {
			return
		}
		id := held[h.rng.IntN(len(held))]
		token, _ := tail.claimHeld(id.RunID)
		err := testReleaseClaim(ctx, e, statev2.Metadata{ID: id}, token)
		runID := id.RunID
		h.clientDone(fmt.Sprintf("Release(%s,%d)", h.runName(runID), token), err, nil, func(s *oracleState) {
			if c, ok := s.claims[runID]; ok && c.token == token {
				c.released = true
				s.claims[runID] = c
			}
		})
	default:
		tail := h.stateAt(h.tail)
		id, ok := h.pick()
		if !ok || h.rng.IntN(4) == 0 {
			id = h.newID()
		}
		key := h.keys[h.rng.IntN(len(h.keys))]
		if r := tail.runs[id.RunID]; r != nil {
			key = r.key
		}
		h.opMigrate(id, key)
	}
}

func (h *detHarness) opCreate(id statev2.ID, key string) {
	fnVer := h.opN
	cfg := statev2.Config{
		FunctionVersion: fnVer,
		Idempotency:     key,
		StartedAt:       time.Unix(1_700_000_000, 0).UTC(),
	}
	statev2.InitConfig(&cfg)
	h.opLSNs = h.opLSNs[:0]
	_, err := testCreate(h.ctx, h.P.eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"det/create","data":{"op":%d}}`, h.opN))},
	})
	var idemExpMS int64
	if len(h.opLSNs) == 1 && key != "" {
		dec, dErr := decodeWALCreateRun(h.recs[h.opLSNs[0]].Payload)
		if dErr != nil {
			h.fail("decode create record: %v", dErr)
		}
		idemExpMS = dec.IdemExpiresAtMS
	}
	desc := fmt.Sprintf("Create(%s,%q)", h.runName(id.RunID), key)
	h.clientDone(desc, err, []error{statestore.ErrAlreadyExists, statestore.ErrTombstoned}, func(s *oracleState) {
		s.runs[id.RunID] = &oracleRun{
			live:  true,
			fnVer: fnVer,
			key:   key,
			steps: map[string]string{},
		}
		if key != "" {
			s.idem[key] = oracleIdem{
				runID:       id.RunID,
				expiresAtMS: idemExpMS,
			}
		}
	})
}

func (h *detHarness) opSaveStep(id statev2.ID) {
	h.stepSeq++
	sid := fmt.Sprintf("s%d", h.stepSeq)
	data := h.stepData()
	h.opLSNs = h.opLSNs[:0]
	_, err := h.P.eng.SaveStep(h.ctx, id, sid, []byte(data), 0, "")
	h.clientDone(fmt.Sprintf("SaveStep(%s,%s,%dB)", h.runName(id.RunID), sid, len(data)), err, []error{statestore.ErrNotFound}, func(s *oracleState) {
		if r := s.runs[id.RunID]; r != nil && r.live {
			r.steps[sid] = data
		}
	})
}

func (h *detHarness) opDelete(id statev2.ID) {
	h.opLSNs = h.opLSNs[:0]
	err := h.P.eng.Delete(h.ctx, id)
	var (
		delNowMS int64
		delExpMS int64
	)
	if len(h.opLSNs) == 1 {
		dec, dErr := decodeWALDeleteRun(h.recs[h.opLSNs[0]].Payload)
		if dErr != nil {
			h.fail("decode delete record: %v", dErr)
		}
		delNowMS = dec.NowMS
		delExpMS = dec.IdemExpiresAtMS
		if dec.GlobalKey.Key != "" {
			ik := explicitIdemKey(h.acct, dec.GlobalKey.Key)
			for _, tb := range dec.Tombs {
				if tb.Key == ik && tb.ExpiresAtMS > 0 {
					delExpMS = tb.ExpiresAtMS
					break
				}
			}
		}
	}
	runID := id.RunID
	h.clientDone(fmt.Sprintf("Delete(%s)", h.runName(runID)), err, nil, func(s *oracleState) {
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
		case ok && cur.runID == runID && delNowMS < cur.expiresAtMS:
			cur.tomb = true
			s.idem[r.key] = cur
		case r.migrated && (!ok || delNowMS >= cur.expiresAtMS):
			s.idem[r.key] = oracleIdem{
				runID:       runID,
				tomb:        true,
				expiresAtMS: delExpMS,
			}
		}
	})
}

func (h *detHarness) opMigrate(id statev2.ID, key string) {
	fnVer := h.opN
	data := h.stepData()
	cfg := statev2.Config{
		FunctionVersion: fnVer,
		Idempotency:     key,
		StartedAt:       time.Unix(1_700_000_000, 0).UTC(),
	}
	statev2.InitConfig(&cfg)
	h.opLSNs = h.opLSNs[:0]
	err := testMigrate(h.ctx, h.P.eng, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"name":"det/migrate","data":{"op":%d}}`, fnVer))},
		Steps: map[string]json.RawMessage{
			"m": json.RawMessage(data),
		},
		Stack: []string{"m"},
	})
	runID := id.RunID
	h.clientDone(fmt.Sprintf("Migrate(%s,%q)", h.runName(runID), key), err, nil, func(s *oracleState) {
		s.runs[runID] = &oracleRun{
			live:     true,
			migrated: true,
			fnVer:    fnVer,
			key:      key,
			steps: map[string]string{
				"m": data,
			},
		}
	})
}

func (h *detHarness) clientDone(desc string, err error, allowed []error, apply func(*oracleState)) bool {
	h.t.Helper()
	h.note("P %s = %v", desc, err)
	// the operations outside the model can fail in many ways, for example on
	// a defer that does not exist.  the record they write is what counts.
	if apply != nil && !allowedErr(err, allowed...) {
		h.fail("%s: unexpected error %v", desc, err)
	}
	_, wrote := h.endOp(desc, apply)
	h.stats["client"]++
	return wrote
}

// --- local work on one node ---

// background runs one maintenance action on n.  it returns the action name
// and its error.
func (h *detHarness) background(n *detNode) (string, error) {
	e := n.eng
	switch r := h.rng.IntN(100); {
	case r < 20:
		id, ok := h.pick()
		if !ok {
			return "FlushRun", nil
		}
		err := e.FlushRun(id.RunID)
		if errors.Is(err, statestore.ErrNotFound) || errors.Is(err, errOracleWouldBlock) {
			err = nil
		}
		return fmt.Sprintf("FlushRun(%s)", h.runName(id.RunID)), err
	case r < 30:
		_, err := e.FlushAgedRuns()
		return "FlushAgedRuns", err
	case r < 50:
		n1, err := e.ReclaimWAL(0)
		if err == nil {
			_, err = n.coord.Reclaim(0)
		}
		return fmt.Sprintf("ReclaimWAL=%d", n1), err
	case r < 65:
		i, c, err := e.SpillAux()
		return fmt.Sprintf("SpillAux=%d,%d", i, c), err
	case r < 77:
		return "FlushTombstones", e.FlushTombstones()
	case r < 85:
		_, err := e.DefragStep()
		if errors.Is(err, cold.ErrNoEligibleBlock) || errors.Is(err, cold.ErrDefragAborted) {
			err = nil
		}
		return "DefragStep", err
	case r < 92:
		return "SealActiveColdBlock", e.SealActiveColdBlock()
	default:
		_, err := e.FlushForPressure()
		return "FlushForPressure", err
	}
}

// armFaults gives the next action on a follower an I/O error or a crash
// point at random.
func (h *detHarness) armFaults(n *detNode) {
	if !*detFaultsFlag || n.primary || h.faultRNG.IntN(100) >= 25 {
		return
	}
	if h.faultRNG.IntN(2) == 0 {
		kind := []string{"aux-write", "cold-write", "fsync", "rename"}[h.faultRNG.IntN(4)]
		n.plan.arm(kind, 1, 0)
		return
	}
	n.plan.arm("", 0, 1+h.faultRNG.IntN(6))
}

// endFaults clears the faults of n.  after a crash point it restarts n from
// its files and checks the committed prefix.
func (h *detHarness) endFaults(n *detNode, action string) bool {
	hits, crashed := n.plan.disarm()
	if len(hits) > 0 {
		h.note("%s faults in %s: %v", n.name, action, hits)
		h.stats["fault"]++
	}
	if crashed {
		h.stats["crash-point"]++
		h.crashRestart(n, "crash point in "+action)
	}
	return crashed
}

func (h *detHarness) followerBackground(n *detNode) {
	h.armFaults(n)
	name, err := h.background(n)
	h.note("%s %s = %v", n.name, name, err)
	h.stats["bg"]++
	if h.endFaults(n, name) {
		return
	}
	if detHalted(err) || storeHalted(n.eng) {
		h.crashRestart(n, "store halted")
		return
	}
	if err != nil && !errors.Is(err, sim.ErrInjectedIO) && !errors.Is(err, errFaultCrash) {
		h.fail("%s %s: %v", n.name, name, err)
	}
}

// detHalted reports whether err comes from a store that stopped after a
// failed sync.  the process must restart.
func detHalted(err error) bool {
	return errors.Is(err, cold.ErrColdHalted) || errors.Is(err, wal.ErrWALHalted)
}

func (h *detHarness) primaryBackground() {
	name, err := h.background(h.P)
	h.note("P %s = %v", name, err)
	if err != nil && !errors.Is(err, errOracleWouldBlock) {
		h.fail("P %s: %v", name, err)
	}
	h.endOp(name, nil)
}

// ship sends n a prefix of the records it does not have, with a leader
// commit point that can lag, as Follower.HandleBatch does.
func (h *detHarness) ship(n *detNode, all bool) {
	if n.sent >= h.tail && n.commit >= h.tail {
		return
	}
	last := h.tail
	if !all && n.sent < h.tail {
		last = n.sent + 1 + uint64(h.rng.IntN(int(min(h.tail-n.sent, 40))))
	}
	commit := last
	if !all && h.rng.IntN(2) == 0 && last > n.commit {
		commit = n.commit + uint64(h.rng.IntN(int(last-n.commit)+1))
	}
	var batch []wal.Record
	for l := n.sent + 1; l <= last; l++ {
		rec, ok := h.recs[l]
		if !ok {
			h.fail("no record at %d", l)
		}
		batch = append(batch, rec)
	}
	if !all {
		h.armFaults(n)
	}
	h.applying = n
	err := n.eng.ApplyReplicatedWithCommit(batch, commit)
	h.applying = nil
	h.note("%s ship %d..%d commit %d = %v", n.name, n.sent+1, last, commit, err)
	h.stats["ship"]++
	if h.endFaults(n, "ApplyReplicatedWithCommit") {
		return
	}
	if err == nil && storeHalted(n.eng) {
		err = wal.ErrWALHalted
	}
	if err != nil {
		if !errors.Is(err, sim.ErrInjectedIO) && !detHalted(err) {
			h.fail("%s ApplyReplicatedWithCommit(%d..%d): %v", n.name, n.sent+1, last, err)
		}
		// the follower acks no batch after a failed apply, and a new
		// process catches up from its WAL.
		h.crashRestart(n, "failed apply")
		return
	}
	n.sent = last
	n.commit = max(n.commit, commit)
	if c := min(n.commit, n.eng.AppliedLSN()); c > n.eng.CommittedLSN() {
		n.eng.SetCommittedLSN(c)
	}
}

// heartbeat raises the commit point of n with an empty batch.
func (h *detHarness) heartbeat(n *detNode) {
	if n.commit >= n.sent {
		return
	}
	c := n.commit + 1 + uint64(h.rng.IntN(int(n.sent-n.commit)))
	err := n.eng.ApplyReplicatedWithCommit(nil, c)
	h.note("%s heartbeat commit %d = %v", n.name, c, err)
	if err != nil {
		h.fail("%s heartbeat: %v", n.name, err)
	}
	n.commit = c
	if c := min(c, n.eng.AppliedLSN()); c > n.eng.CommittedLSN() {
		n.eng.SetCommittedLSN(c)
	}
}

// armInBatch makes a background action run while the next batch of n
// applies, after one of its first records.
func (h *detHarness) armInBatch(n *detNode) {
	which := h.rng.IntN(10)
	n.inBatchAt = 1 + h.rng.IntN(4)
	n.inBatch = func() {
		var name string
		var err error
		switch {
		case which < 6:
			name, err = "FlushTombstones", n.eng.FlushTombstones()
		case which < 8:
			_, _, err = n.eng.SpillAux()
			name = "SpillAux"
		default:
			_, err = n.eng.FlushAgedRuns()
			name = "FlushAgedRuns"
		}
		h.note("%s in-batch %s = %v", n.name, name, err)
		h.stats["in-batch"]++
	}
	h.note("%s arm in-batch action", n.name)
}

// syncNode sends n every record with the commit point at the WAL tail.
func (h *detHarness) syncNode(n *detNode) {
	h.ship(n, true)
}

// restart stops n with a clean close or a power loss and opens it again.
func (h *detHarness) restart(n *detNode) {
	if h.rng.IntN(2) == 0 {
		h.note("%s Close", n.name)
		if err := n.eng.Close(); err != nil {
			h.fail("%s Close: %v", n.name, err)
		}
		_ = n.coord.Close()
		h.reopen(n, "clean restart")
		return
	}
	h.crashRestart(n, "power loss")
}

func (h *detHarness) crashRestart(n *detNode, why string) {
	h.note("%s hard crash (%s)", n.name, why)
	h.stats["crash"]++
	hardCrash(h.t, n.eng, n.clk.processClock, n.walFS, n.coldFS, sim.PowerLossDropAll)
	n.auxFS.Crash(sim.PowerLossDropAll)
	h.reopen(n, why)
}

// reopen opens n from its files.  the primary commits every record it gets
// back.  a follower gets the commit point of the records in its WAL, which
// every one of them reached on the primary, and must then match the model at
// that point.
func (h *detHarness) reopen(n *detNode, why string) {
	n.eng = nil
	h.openNode(n)
	_, durable, staged, _ := n.eng.WALState()
	h.note("%s reopen (%s): durable %d staged %d committed %d persisted %d", n.name, why, durable, staged,
		n.eng.CommittedLSN(), n.eng.wal.PersistedCommittedLSN(n.eng.shardID))
	if n.primary {
		if durable != h.tail {
			h.fail("P after restart: WAL ends at %d, the hook saw records up to %d", durable, h.tail)
		}
		n.eng.Unfence(h.term)
		n.eng.SetCommittedLSN(h.tail)
		return
	}
	if durable > h.tail || durable < n.sent {
		h.fail("%s after restart: WAL ends at %d, but the follower acked records up to %d", n.name, durable, n.sent)
	}
	n.eng.UnfenceFollower(h.term)
	n.sent = durable
	n.commit = durable
	if err := n.eng.ApplyReplicatedWithCommit(nil, durable); err != nil {
		h.fail("%s commit after restart: %v", n.name, err)
	}
	if durable > n.eng.CommittedLSN() {
		n.eng.SetCommittedLSN(durable)
	}
	// claims are left out here.  a read of a claim applies the parked claim
	// operations, and that would hide a release that arrives later.
	h.checkModel(n, durable, false, "after "+why)
}

// snapshot replaces n with a fresh engine that installs a catchup snapshot of
// the primary and replays the records that committed during the flush.
func (h *detHarness) snapshot(n *detNode) {
	src := h.P.eng
	snapLSN := src.CommittedLSN()
	if snapLSN == 0 {
		return
	}
	snapRec, ok := h.recs[snapLSN]
	if !ok {
		h.fail("no record at %d", snapLSN)
	}
	if err := src.FlushDirtyForSnapshot(h.ctx, snapLSN, 0); err != nil {
		h.fail("FlushDirtyForSnapshot(%d): %v", snapLSN, err)
	}
	upTo := src.CommittedLSN()
	snap, err := src.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		h.fail("PinCatchupSnapshotUpTo(%d): %v", snapLSN, err)
	}
	defer snap.Unpin()
	_ = n.eng.Close()
	_ = n.coord.Close()
	n.walFS = sim.NewSimFS(h.rng.Derive(fmt.Sprintf("%s-wal-%d", n.name, h.opN)))
	n.coldFS = sim.NewSimFS(h.rng.Derive(fmt.Sprintf("%s-cold-%d", n.name, h.opN)))
	n.auxFS = sim.NewSimFS(h.rng.Derive(fmt.Sprintf("%s-aux-%d", n.name, h.opN)))
	h.openNode(n)
	fresh := n.eng
	if err := fresh.WipeColdAndAuxForInstall(); err != nil {
		h.fail("WipeColdAndAuxForInstall: %v", err)
	}
	copyFile := func(size int64, read func(int64, []byte) (int, error), write func(int64, []byte) error) error {
		buf := make([]byte, size)
		var off int64
		for off < size {
			k, rErr := read(off, buf[off:])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				return rErr
			}
			if k == 0 {
				break
			}
			off += int64(k)
		}
		return write(0, buf[:off])
	}
	for _, blk := range snap.ColdBlocks {
		name := blk.Filename
		if err := copyFile(blk.Size, func(off int64, b []byte) (int, error) { return src.ReadColdBlockChunk(name, off, b) },
			func(off int64, b []byte) error { return fresh.WriteColdBlockChunk(name, off, b) }); err != nil {
			h.fail("copy cold block %s: %v", name, err)
		}
		if err := fresh.FinalizeColdBlock(name); err != nil {
			h.fail("FinalizeColdBlock %s: %v", name, err)
		}
	}
	for _, seg := range snap.AuxSegments {
		name := seg.Filename
		if err := copyFile(seg.Size, func(off int64, b []byte) (int, error) { return src.ReadAuxSegmentChunk(name, off, b) },
			func(off int64, b []byte) error { return fresh.WriteAuxSegmentChunk(name, off, b) }); err != nil {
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
	n.sent, n.commit = snapLSN, snapLSN
	fresh.UnfenceFollower(h.term)
	h.note("%s snapshot install at %d (%d cold blocks, %d aux segments), replay to %d", n.name, snapLSN, len(snap.ColdBlocks), len(snap.AuxSegments), upTo)
	h.stats["snapshot"]++
	h.syncNode(n)
	h.compareNode(n, "after snapshot install")
}

// detMaxSkew is the largest skew of a follower clock.
const detMaxSkew = 10 * time.Minute

var detExpRE = regexp.MustCompile(`exp=(\d+)`)

// setSkew moves the wall clock of a follower.  most moves stay within 90 s
// of the primary.  some jump up to detMaxSkew, in either direction.
func (h *detHarness) setSkew(n *detNode) {
	limit := 90 * time.Second
	if h.rng.IntN(5) == 0 {
		limit = detMaxSkew
	}
	n.skew = time.Duration(h.rng.IntN(int(2*limit/time.Millisecond)+1))*time.Millisecond - limit
	h.note("%s clock skew %v", n.name, n.skew)
	h.stats["skew"]++
}

// --- checkpoints ---

func stepHash(v []byte) string {
	f := fnv.New64a()
	_, _ = f.Write(v)
	return fmt.Sprintf("%dB:%x", len(v), f.Sum64())
}

// detClaim is the claim of md at refMS as ClaimFinalization sees it, with
// its stored token and expiry.
func detClaim(e *Engine, md statev2.Metadata, refMS int64) string {
	if err := e.applyCommittedClaimReleases(); err != nil {
		return fmt.Sprintf("claim err=%v", err)
	}
	if ent, ok := oracleHotClaim(e, md); ok {
		if ent.released || refMS >= ent.expiresAtMS {
			return "claim free"
		}
		return fmt.Sprintf("claim token=%d exp=%d", ent.token, ent.expiresAtMS)
	}
	if e.auxSpill == nil {
		return "claim free"
	}
	sp, found, err := e.auxSpill.LookupClaim(claimKeyForMetadata(md), refMS)
	switch {
	case err != nil:
		return fmt.Sprintf("claim err=%v", err)
	case !found:
		return "claim free"
	}
	return fmt.Sprintf("claim token=%d exp=%d", sp.Token, sp.ExpiresAtMS)
}

// detIdem is the stored idempotency entry of key at refMS.
func (h *detHarness) detIdem(e *Engine, key string, refMS int64) string {
	ik := explicitIdemKey(h.acct, key)
	st := e.idem.stripeForKey(ik)
	st.mu.Lock()
	hot := st.getActiveLocked(ik, refMS)
	var s string
	if hot != nil {
		s = fmt.Sprintf("run=%s tomb=%v exp=%d", h.runName(hot.runID), hot.isTombstone, hot.expiresAtMS)
	}
	st.mu.Unlock()
	if s != "" {
		return s
	}
	if e.auxSpill != nil {
		sp, found, err := e.auxSpill.LookupIdem(ik, refMS)
		if err != nil {
			return fmt.Sprintf("err=%v", err)
		}
		if found {
			return fmt.Sprintf("run=%s tomb=%v exp=%d", h.runName(sp.RunID), sp.IsTombstone, sp.ExpiresAtMS)
		}
	}
	probe := statev2.ID{
		FunctionID: h.fn,
		Tenant: statev2.Tenant{
			AccountID: h.acct,
		},
	}
	ent, err := testLookupIdem(h.ctx, e, probe, key)
	switch {
	case err != nil:
		return fmt.Sprintf("err=%v", err)
	case ent == nil:
		return "none"
	}
	return fmt.Sprintf("run=%s tomb=%v exp=?", h.runName(ent.RunID), ent.IsTombstone)
}

// dump returns the committed state of n at refMS, one block for each run and
// each key.  every node is read at the same reference time.
func (h *detHarness) dump(n *detNode, refMS int64) ([]string, map[string]string) {
	e := n.eng
	if _, d, _, _ := e.WALState(); e.CommittedLSN() < e.AppliedLSN() || e.CommittedLSN() < d {
		h.fail("%s: dump with applied %d durable %d above committed %d", n.name, e.AppliedLSN(), d, e.CommittedLSN())
	}
	n.pinMS = refMS
	defer func() {
		n.pinMS = 0
	}()
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	var order []string
	blocks := make(map[string]string)
	for i, id := range h.ids {
		name := fmt.Sprintf("r%d", i)
		order = append(order, name)
		var b strings.Builder
		live, err := e.Exists(ctx, id)
		fmt.Fprintf(&b, "exists=%v err=%v", live, err)
		if !*detNoClaims {
			fmt.Fprintf(&b, "; %s", detClaim(e, statev2.Metadata{ID: id}, refMS))
		}
		if live {
			md, err := e.LoadMetadata(ctx, id)
			fmt.Fprintf(&b, "; md fv=%d key=%q rv=%d fsp=%v ai=%v start=%d msz=%d err=%v", md.Config.FunctionVersion, md.Config.Idempotency,
				md.Config.RequestVersion, md.Config.ForceStepPlan, md.Config.HasAI, md.Config.StartedAt.UnixMilli(), md.Metrics.MetadataSize, err)
			stack, err := e.LoadStack(ctx, id)
			fmt.Fprintf(&b, "; stack=%v err=%v", stack, err)
			steps, err := e.LoadSteps(ctx, id)
			for _, k := range sortedKeys(steps) {
				fmt.Fprintf(&b, "; step %s=%s", k, stepHash(steps[k]))
			}
			if err != nil {
				fmt.Fprintf(&b, "; steps err=%v", err)
			}
			pend, err := e.LoadPending(ctx, id)
			sort.Strings(pend)
			fmt.Fprintf(&b, "; pending=%v err=%v", pend, err)
			defs, err := testLoadDefers(ctx, e, id)
			for _, k := range sortedKeys(defs) {
				d := defs[k]
				fmt.Fprintf(&b, "; defer %s slug=%s st=%v in=%s", k, d.FnSlug, d.ScheduleStatus, d.Input)
			}
			if err != nil {
				fmt.Fprintf(&b, "; defers err=%v", err)
			}
			ws, err := testLoadInboxWaits(ctx, e, id)
			wj, _ := json.Marshal(normalizeInboxWaitSet(ws))
			fmt.Fprintf(&b, "; inbox=%s err=%v", wj, err)
			evs, err := e.LoadEvents(ctx, id)
			fmt.Fprintf(&b, "; events=%d err=%v", len(evs), err)
		}
		blocks[name] = b.String()
	}
	for _, k := range h.keys {
		name := "key " + k
		order = append(order, name)
		blocks[name] = h.detIdem(e, k, refMS)
	}
	return order, blocks
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func detHash(order []string, blocks map[string]string) uint64 {
	f := fnv.New64a()
	for _, k := range order {
		_, _ = f.Write([]byte(k + "=" + blocks[k] + "\n"))
	}
	return f.Sum64()
}

// compareNode checks that n shows the same state as the primary.  both must
// be at the WAL tail with every record committed.
func (h *detHarness) compareNode(n *detNode, where string) {
	h.t.Helper()
	refMS := h.clk.NowMS()
	pOrder, pBlocks := h.dump(h.P, refMS)
	h.compareDump(n, where, refMS, pOrder, pBlocks)
}

func (h *detHarness) compareDump(n *detNode, where string, refMS int64, pOrder []string, pBlocks map[string]string) {
	h.t.Helper()
	order, blocks := h.dump(n, refMS)
	h.stats["compare"]++
	if detHash(order, blocks) == detHash(pOrder, pBlocks) {
		h.note("%s compare ok at %d (%s)", n.name, h.tail, where)
		return
	}
	for _, k := range pOrder {
		if pBlocks[k] != blocks[k] {
			var detail string
			for i, id := range h.ids {
				if k == fmt.Sprintf("r%d", i) {
					md := statev2.Metadata{ID: id}
					h.P.pinMS, n.pinMS = refMS, refMS
					detail = fmt.Sprintf("\n  claim detail: primary %s\n  claim detail: %s %s", claimDebug(h.P.eng, md), n.name, claimDebug(n.eng, md))
					h.P.pinMS, n.pinMS = 0, 0
				}
			}
			for _, m := range detExpRE.FindAllStringSubmatch(pBlocks[k]+" "+blocks[k], -1) {
				if exp, _ := strconv.ParseInt(m[1], 10, 64); exp > refMS && exp <= refMS+detMaxSkew.Milliseconds() {
					detail += "\n  the entry expires within the largest follower skew of the reference time, so a follower clock decided it"
					break
				}
			}
			h.failDiverged(n, []string{strings.TrimPrefix(k, "key ")}, fmt.Sprintf(
				"%s: %s differs from the primary at lsn %d, reference time %d (skew %v)\nfirst diverging key: %s\n  primary: %s\n  %s: %s%s",
				where, n.name, h.tail, refMS, n.skew, k, pBlocks[k], n.name, blocks[k], detail))
		}
	}
	h.fail("%s: %s differs from the primary, but no block differs", where, n.name)
}

// checkpoint brings every follower to the WAL tail and compares each of them
// and the primary with each other and with the model.
func (h *detHarness) checkpoint(where string) {
	h.t.Helper()
	for _, n := range h.F {
		h.syncNode(n)
	}
	refMS := h.clk.NowMS()
	h.checkModel(h.P, h.tail, true, where)
	pOrder, pBlocks := h.dump(h.P, refMS)
	for _, n := range h.F {
		h.compareDump(n, where, refMS, pOrder, pBlocks)
	}
	h.stats["checkpoint"]++
}

// checkModel compares the runs, steps, idempotency keys and, with claims,
// the claims of n with the model at lsn using exact WAL-recorded expiries.
func (h *detHarness) checkModel(n *detNode, lsn uint64, claims bool, where string) {
	h.t.Helper()
	want := h.stateAt(lsn)
	if wantHash, recorded := h.prefixHash[lsn]; recorded {
		if gotHash := hashOracleState(want); gotHash != wantHash {
			h.fail("%s: oracle model stateAt(%d) changed after later ops (hash %x != %x)", where, lsn, gotHash, wantHash)
		}
	}
	refMS := h.clk.NowMS()
	n.pinMS = refMS
	defer func() {
		n.pinMS = 0
	}()
	e := n.eng
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	for _, id := range h.ids {
		name := h.runName(id.RunID)
		w := want.runs[id.RunID]
		wantLive := w != nil && w.live
		live, err := e.Exists(ctx, id)
		if err != nil || live != wantLive {
			h.failDiverged(n, []string{name}, fmt.Sprintf("%s: %s %s exists=%v err=%v, model %v at lsn %d", where, n.name, name, live, err, wantLive, lsn))
		}
		if live {
			md, err := e.LoadMetadata(ctx, id)
			if err != nil || md.Config.FunctionVersion != w.fnVer || md.Config.Idempotency != w.key {
				h.failDiverged(n, []string{name}, fmt.Sprintf("%s: %s %s metadata fv=%d key=%q err=%v, model fv=%d key=%q at lsn %d",
					where, n.name, name, md.Config.FunctionVersion, md.Config.Idempotency, err, w.fnVer, w.key, lsn))
			}
			steps, err := e.LoadSteps(ctx, id)
			got := make(map[string]string, len(steps))
			for k, v := range steps {
				// inbox operations save steps too.  the model has only the
				// steps of SaveStep and Migrate.
				if strings.HasPrefix(k, "s") || k == "m" {
					got[k] = string(v)
				}
			}
			if err != nil || !maps.Equal(got, w.steps) {
				h.failDiverged(n, []string{name}, fmt.Sprintf("%s: %s %s steps %v err=%v, model %v at lsn %d",
					where, n.name, name, stepSummary(got), err, stepSummary(w.steps), lsn))
			}
		}
		if !claims || *detNoClaims {
			continue
		}
		got := detClaim(e, statev2.Metadata{ID: id}, refMS)
		wantClaim := "claim free"
		if c, ok := want.claims[id.RunID]; ok && !c.released && refMS < c.expiresAtMS {
			wantClaim = fmt.Sprintf("claim token=%d exp=%d", c.token, c.expiresAtMS)
		}
		if got != wantClaim {
			h.failDiverged(n, []string{name}, fmt.Sprintf("%s: %s %s %s, model %s at lsn %d (%s)", where, n.name, name, got, wantClaim, lsn, claimDebug(e, statev2.Metadata{ID: id})))
		}
	}
	probe := statev2.ID{
		FunctionID: h.fn,
		Tenant: statev2.Tenant{
			AccountID: h.acct,
		},
	}
	for _, k := range h.keys {
		w, ok := want.idem[k]
		wantLive := ok && refMS < w.expiresAtMS
		ent, err := testLookupIdem(ctx, e, probe, k)
		switch {
		case err != nil:
			h.failDiverged(n, []string{k}, fmt.Sprintf("%s: %s key %s: %v", where, n.name, k, err))
		case ent == nil && wantLive:
			h.failDiverged(n, []string{k, h.runName(w.runID)}, fmt.Sprintf("%s: %s key %s missing, model %s tomb=%v exp=%d at lsn %d (ref %d, idem spill watermark %d)",
				where, n.name, k, h.runName(w.runID), w.tomb, w.expiresAtMS, lsn, refMS, e.auxSpill.IdemWatermarkExpMS()))
		case ent != nil && !wantLive:
			h.failDiverged(n, []string{k, h.runName(ent.RunID)}, fmt.Sprintf("%s: %s key %s is %s tomb=%v, model has none at lsn %d (ref %d)",
				where, n.name, k, h.runName(ent.RunID), ent.IsTombstone, lsn, refMS))
		case ent != nil && (ent.RunID != w.runID || ent.IsTombstone != w.tomb):
			h.failDiverged(n, []string{k, h.runName(ent.RunID), h.runName(w.runID)}, fmt.Sprintf("%s: %s key %s is %s tomb=%v, model %s tomb=%v at lsn %d", where, n.name, k,
				h.runName(ent.RunID), ent.IsTombstone, h.runName(w.runID), w.tomb, lsn))
		}
	}
	h.stats["model"]++
}

// --- driver ---

func (h *detHarness) advanceClock() {
	h.clk.Advance(time.Duration(1+h.rng.IntN(50)) * time.Millisecond)
	r := h.rng.IntN(1000)
	switch {
	case h.long && r < 8:
		h.clk.Advance(25 * time.Hour)
		h.note("clock +25h")
	case h.long && r < 25:
		h.clk.Advance(time.Hour + time.Duration(h.rng.IntN(3600))*time.Second)
		h.note("clock +1-2h")
	case r < 40:
		h.clk.Advance(2 * time.Second)
	}
}

// trace logs the state of the traced key or run on every node that has no
// record above its commit point.
func (h *detHarness) trace() {
	if *detTraceFlag == "" {
		return
	}
	refMS := h.clk.NowMS()
	for _, n := range append([]*detNode{h.P}, h.F...) {
		if n.eng.CommittedLSN() < n.eng.AppliedLSN() {
			continue
		}
		n.pinMS = refMS
		for i, id := range h.ids {
			if fmt.Sprintf("r%d", i) == *detTraceFlag {
				ent, _ := n.eng.IndexLookup(id.RunID)
				h.note("trace %s %s: tier=%d gen=%d maxTombGen=%d %s", n.name, *detTraceFlag, ent.TierState, ent.Generation,
					n.eng.cold.MaxTombstoneGen(id.RunID), detClaim(n.eng, statev2.Metadata{ID: id}, refMS))
			}
		}
		if slices.Contains(h.keys, *detTraceFlag) {
			h.note("trace %s %s: %s", n.name, *detTraceFlag, h.detIdem(n.eng, *detTraceFlag, refMS))
		}
		n.pinMS = 0
	}
}

func (h *detHarness) step() {
	h.opN++
	defer h.trace()
	h.advanceClock()
	r := h.rng.IntN(1000)
	switch {
	case r < 520:
		h.clientOp()
		return
	case r < 600:
		h.primaryBackground()
		return
	case r < 612:
		h.restart(h.P)
		return
	case r < 640:
		h.checkpoint("periodic")
		return
	}
	n := h.F[h.rng.IntN(len(h.F))]
	switch r := h.rng.IntN(100); {
	case r < 40:
		h.ship(n, false)
	case r < 48:
		h.heartbeat(n)
	case r < 75:
		if !detSkip("background") {
			h.followerBackground(n)
		}
	case r < 82:
		if !detSkip("inbatch") {
			h.armInBatch(n)
		}
	case r < 88:
		if !detSkip("restart") {
			h.ship(n, false)
			h.restart(n)
			h.syncNode(n)
			h.compareNode(n, "after restart")
		}
	case r < 91:
		if !detSkip("snapshot") {
			h.snapshot(n)
		}
	default:
		if !detSkip("skew") {
			h.setSkew(n)
		}
	}
}

func (h *detHarness) finish() {
	h.opN++
	h.checkpoint("final")
	for _, n := range h.F {
		h.restart(n)
	}
	h.restart(h.P)
	h.checkpoint("final after restart")
}

// TestOracleReplicaDeterminism checks that every replica that applies the
// same committed log reaches the same state, whatever happens on the node
// itself.  that includes flushes, spills, reclaims, defrag, tombstone
// flushes, restarts, snapshot installs, clock skew and I/O faults.  one primary takes random
// writes.  two or three followers apply its records through the follower
// path, each with its own local schedule and clock.  at each checkpoint every
// follower must show the same state as the primary, and the primary must
// match the oracle model.  odd seeds run for many hours of clock time, so
// keys and claims expire and the aux spill store compacts.
func TestOracleReplicaDeterminism(t *testing.T) {
	var seeds []uint64
	if *detSeedFlag != 0 {
		seeds = append(seeds, *detSeedFlag)
	} else {
		for i := 0; i < *detSeedsFlag; i++ {
			seeds = append(seeds, uint64(0xDE7E0000+i))
		}
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			h := newDetHarness(t, seed)
			h.ops = 400 + h.rng.IntN(601)
			if *detOpsFlag > 0 {
				h.ops = *detOpsFlag
			}
			for i := 0; i < h.ops; i++ {
				h.step()
			}
			h.finish()
			if testing.Verbose() {
				t.Logf("seed %d: %d ops, %d followers, long=%v, stats %v", seed, h.ops, len(h.F), h.long, h.stats)
			}
		})
	}
}

// TestOracleReplicaDeterminismTombstonePin runs one fixed follower schedule
// through the harness.  a run has two cold deletes in flight on the follower:
// the one of a Migrate and the one of a Delete.  a tombstone flush pass runs
// while the batch with the Delete applies.  the WAL reclaim then moves past
// the Delete, and the follower loses power before the next flush pass.  after
// the restart the follower must still show the committed Delete.
func TestOracleReplicaDeterminismTombstonePin(t *testing.T) {
	h := newDetHarness(t, 0xDE7E4000)
	f := h.F[0]
	flush := func(id statev2.ID) {
		h.t.Helper()
		err := f.eng.FlushRun(id.RunID)
		h.note("%s FlushRun(%s) = %v", f.name, h.runName(id.RunID), err)
		if err != nil {
			h.fail("FlushRun(%s): %v", h.runName(id.RunID), err)
		}
	}
	r := h.newID()
	hot := h.newID()
	h.opCreate(r, "")
	h.opCreate(hot, "")
	h.syncNode(f)
	flush(r)
	h.opMigrate(r, "")
	h.syncNode(f)
	flush(r)
	h.opDelete(r)
	h.opDelete(hot)
	// the flush pass runs after the Delete of r applied and before the batch
	// ends.
	f.inBatchAt = 1
	f.inBatch = func() {
		err := f.eng.FlushTombstones()
		h.note("%s in-batch FlushTombstones = %v", f.name, err)
	}
	h.syncNode(f)
	var fillers []statev2.ID
	for i := 0; i < 6; i++ {
		id := h.newID()
		h.opCreate(id, "")
		h.opSaveStep(id)
		h.opSaveStep(id)
		fillers = append(fillers, id)
	}
	h.syncNode(f)
	for _, id := range fillers {
		flush(id)
	}
	n, err := f.eng.ReclaimWAL(0)
	if err == nil {
		_, err = f.coord.Reclaim(0)
	}
	h.note("%s ReclaimWAL=%d = %v, checkpoint %d", f.name, n, err, f.coord.WAL().Checkpoint(1))
	if err != nil {
		h.fail("ReclaimWAL: %v", err)
	}
	h.crashRestart(f, "power loss before the next tombstone flush")
	h.checkpoint("after the crash")
	if testing.Verbose() {
		t.Logf("history:\n  %s", strings.Join(h.hist, "\n  "))
	}
}
