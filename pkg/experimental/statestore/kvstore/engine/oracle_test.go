package engine

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

var (
	oracleSeedsFlag = flag.Int("kvstore.oracle.seeds", 300, "number of seeds for TestOracle")
	oracleSeedFlag  = flag.Uint64("kvstore.oracle.seed", 0, "run only this seed of TestOracle")
	oracleOpsFlag   = flag.Int("kvstore.oracle.ops", 1500, "steps per seed of TestOracle")
)

// TestOracle runs random operations on a Table and on the reference model
// and compares every answer and the final state.  the fake log stops
// committing at random times, and the records it then has are later
// committed or truncated at a random point.  a second Table gets the
// recorded payloads as a follower, with its own commit points, its own
// crashes and a clock that reads another time, and must end with the same
// engine content.  at the end the first engine crashes and the WAL replay
// must restore it.
//
// each seed is a subtest, so a failure prints its seed.  run one seed with
// -kvstore.oracle.seed=N.
func TestOracle(t *testing.T) {
	if *oracleSeedFlag != 0 {
		runOracle(t, *oracleSeedFlag, *oracleOpsFlag)
		return
	}
	for seed := uint64(1); seed <= uint64(*oracleSeedsFlag); seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			runOracle(t, seed, *oracleOpsFlag)
		})
	}
}

// modelAt is the model after the record at lsn.
type modelAt struct {
	lsn uint64
	m   *model
}

type oracle struct {
	t    *testing.T
	seed uint64
	rng  *rand.Rand
	step int

	clk *fakeClock
	log *fakeLog
	eng *MemEngine
	tbl *Table
	// applied is the highest LSN that the test gave to tbl.Commit.
	applied uint64

	// mdl is the model after every staged record, committed or not.
	mdl *model
	// base is the model at the commit point of a stalled log, and hist has
	// the model after each record staged since.  a truncate takes the model
	// back to one of them.
	base *model
	hist []modelAt
	// opBase is the last LSN of the log before the running operation
	// staged a record.
	opBase uint64

	// the follower.
	rclk     *fakeClock
	reng     *MemEngine
	rtbl     *Table
	fed      uint64
	rapplied uint64

	vkeys  []kvstore.Key
	lkeys  []kvstore.Key
	cursor []byte

	stats struct {
		stalls, truncates, waits, overlayFull, sweeps, swept, crashes, unknown int
	}
}

func (o *oracle) fatalf(format string, args ...any) {
	o.t.Helper()
	o.t.Fatalf("seed %d step %d: %s", o.seed, o.step, fmt.Sprintf(format, args...))
}

func runOracle(t *testing.T, seed uint64, steps int) {
	o := &oracle{
		t:    t,
		seed: seed,
		rng:  rand.New(rand.NewPCG(seed, 0x6b76)),
		clk:  newFakeClock(1_700_000_000_000),
		log:  newFakeLog(),
		eng:  NewMemEngine(),
		mdl:  newModel(),
		// the follower clock is years away from the primary clock.
		rclk: newFakeClock(42),
		reng: NewMemEngine(),
	}
	// half of the seeds have an overlay that fills up.
	budget := int64(DefaultOverlayBytes)
	if o.rng.IntN(2) == 0 {
		budget = int64(4+o.rng.IntN(12)) * (recCost + 1<<minBufShift)
	}
	var err error
	o.tbl, err = NewTable(TableOptions{
		Engine:          o.eng,
		Log:             o.log,
		Clock:           o.clk,
		OverlayBytes:    budget,
		ApplyBatchBytes: 1 + o.rng.IntN(600),
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	o.newFollower()
	o.log.onWait = o.onWait
	for i := range 6 {
		o.vkeys = append(o.vkeys, valueKey(t, byte(1+i%2), fmt.Sprintf("v%d", i)))
	}
	for i := range 4 {
		o.lkeys = append(o.lkeys, listKey(t, byte(1+i%2), fmt.Sprintf("v%d", i)))
	}

	for o.step = 0; o.step < steps; o.step++ {
		o.oneStep()
	}
	o.finish()
}

func (o *oracle) newFollower() {
	var err error
	o.rtbl, err = NewTable(TableOptions{
		Engine:          o.reng,
		Log:             newFakeLog(),
		Clock:           o.rclk,
		ApplyBatchBytes: 1 + o.rng.IntN(600),
	})
	if err != nil {
		o.fatalf("NewTable for the follower: %v", err)
	}
	o.fed = o.reng.AppliedLSN()
	o.rapplied = o.fed
}

func (o *oracle) oneStep() {
	switch n := o.rng.IntN(100); {
	case n < 12:
		o.clk.advance(time.Duration(o.rng.IntN(400)) * time.Millisecond)
	case n < 15:
		if !o.log.stalled {
			o.log.stalled = true
			o.base = o.mdl.clone()
			o.hist = o.hist[:0]
			o.stats.stalls++
		}
	case n < 19:
		if o.log.stalled {
			o.resolve(0)
		}
	case n < 27:
		o.commitPrimary(o.between(o.applied, o.log.committedLSN()))
	case n < 30:
		if _, err := o.eng.Flush(); err != nil {
			o.fatalf("Flush: %v", err)
		}
	case n < 38:
		o.feedFollower(o.between(o.fed, o.log.last()))
	case n < 44:
		o.commitFollower(o.between(o.rapplied, min(o.fed, o.log.committedLSN())))
	case n < 46:
		if _, err := o.reng.Flush(); err != nil {
			o.fatalf("Flush of the follower: %v", err)
		}
	case n < 47:
		// the follower process crashes.  its engine keeps the flushed
		// records, and a new Table gets the rest from the log again.
		o.reng.Crash()
		o.newFollower()
		o.stats.crashes++
	case n < 51:
		o.sweep()
	default:
		o.kvOp()
	}
}

// between returns a random LSN above lo and up to hi, or lo when hi is not
// above it.
func (o *oracle) between(lo, hi uint64) uint64 {
	if hi <= lo {
		return lo
	}
	return lo + 1 + o.rng.Uint64N(hi-lo)
}

func (o *oracle) commitPrimary(lsn uint64) {
	if err := o.tbl.Commit(lsn); err != nil {
		o.fatalf("Commit(%d): %v", lsn, err)
	}
	o.applied = max(o.applied, lsn)
	if got := o.eng.AppliedLSN(); got > o.log.committedLSN() {
		o.fatalf("the engine has LSN %d and the commit point is %d", got, o.log.committedLSN())
	}
}

func (o *oracle) feedFollower(to uint64) {
	for o.fed < to {
		o.fed++
		// the follower gets a buffer that the caller uses again.
		buf := bytes.Clone(o.log.record(o.fed).payload)
		if err := o.rtbl.AddReplicated(o.fed, buf); err != nil {
			o.fatalf("AddReplicated(%d): %v", o.fed, err)
		}
		clear(buf)
	}
}

func (o *oracle) commitFollower(lsn uint64) {
	if err := o.rtbl.Commit(lsn); err != nil {
		o.fatalf("follower Commit(%d): %v", lsn, err)
	}
	o.rapplied = max(o.rapplied, lsn)
}

// resolve ends a stall.  it commits the staged records up to a random
// point and truncates the rest.  need is the LSN that a waiting operation
// asked for, or zero.  it returns true when need is committed.
func (o *oracle) resolve(need uint64) bool {
	last := o.log.last()
	cut := last
	if o.rng.IntN(100) < 45 {
		cut = o.log.committedLSN() + o.rng.Uint64N(last-o.log.committedLSN()+1)
	}
	o.log.commitTo(cut)
	if cut < last {
		o.stats.truncates++
		o.log.truncateTo(cut)
		o.tbl.Truncate(cut)
		if o.fed > cut {
			o.rtbl.Truncate(cut)
			o.fed = cut
		}
		// the model goes back to the state after the last record that
		// stays.
		m := o.base
		for _, h := range o.hist {
			if h.lsn <= cut {
				m = h.m
			}
		}
		o.mdl = m
	}
	o.log.stalled = false
	o.base = nil
	o.hist = o.hist[:0]
	o.opBase = o.log.last()
	return need <= cut
}

// onWait is the commit wait of the fake log.  the Table calls it for an
// LSN that is not committed, which happens only while the log is stalled.
func (o *oracle) onWait(lsn uint64) error {
	o.stats.waits++
	if !o.log.stalled {
		o.fatalf("the Table waited for LSN %d, and the log is not stalled", lsn)
	}
	if lsn <= o.log.committedLSN() || lsn > o.log.last() {
		o.fatalf("the Table waited for LSN %d, commit point %d, last LSN %d", lsn, o.log.committedLSN(), o.log.last())
	}
	if o.resolve(lsn) {
		return nil
	}
	// the record is gone.  a real log returns an error.  half of the time
	// this one returns no error, and the Table must then answer from the
	// state without the record.
	if o.rng.IntN(2) == 0 {
		return nil
	}
	return errLogTruncated
}

func (o *oracle) sweep() {
	limit := 1 + o.rng.IntN(6)
	before := o.log.last()
	next, n, err := o.tbl.Sweep(bg, o.cursor, limit)
	staged := int(o.log.last() - before)
	switch {
	case err == nil:
		o.cursor = next
		if n != staged {
			o.fatalf("Sweep returned %d deletes and staged %d records", n, staged)
		}
	case errors.Is(err, errLogStalled), errors.Is(err, kvstore.ErrOverlayFull):
	default:
		o.fatalf("Sweep: %v", err)
	}
	if staged > limit {
		o.fatalf("Sweep with limit %d staged %d records", limit, staged)
	}
	o.stats.sweeps++
	o.stats.swept += staged
	// the model treats an expired entry as missing, so a delete of one
	// does not change it.  the records still take LSNs, one per staged delete.
	for i := 1; i <= staged; i++ {
		o.mdl.lastLSN++
		if o.log.stalled {
			o.hist = append(o.hist, modelAt{
				lsn: before + uint64(i),
				m:   o.mdl.clone(),
			})
		}
	}
}

func (o *oracle) ttl() time.Duration {
	switch o.rng.IntN(6) {
	case 0, 1:
		return 0
	case 2:
		return time.Duration(1+o.rng.IntN(300)) * time.Millisecond
	case 3:
		return time.Duration(1+o.rng.IntN(3000)) * time.Millisecond
	case 4:
		return time.Hour
	default:
		return time.Duration(o.rng.IntN(2000)) * time.Microsecond
	}
}

func (o *oracle) value() []byte {
	n := o.rng.IntN(40)
	if o.rng.IntN(8) == 0 {
		n = 100 + o.rng.IntN(500)
	}
	v := make([]byte, n)
	for i := range v {
		v[i] = byte(o.rng.IntN(256))
	}
	return v
}

// expected returns an expected version.  it is often the version that the
// model has for the key.
func (o *oracle) expected(k kvstore.Key) *uint64 {
	var cur uint64
	if v := o.mdl.value(o.clk.ms.Load(), k); v != nil {
		cur = v.version
	}
	switch n := o.rng.IntN(10); {
	case n < 4:
		return nil
	case n < 8:
		return new(cur)
	case n < 9:
		return new(cur + 1)
	default:
		return new(uint64(0))
	}
}

// expectedExpiry returns an expected expiry in ms.  it often matches the
// model's expiry for the key.
func (o *oracle) expectedExpiry(k kvstore.Key) *int64 {
	var cur int64
	if v := o.mdl.value(o.clk.ms.Load(), k); v != nil {
		cur = v.exp
	}
	switch n := o.rng.IntN(10); {
	case n < 5:
		return nil
	case n < 8:
		return new(cur)
	case n < 9:
		return new(cur + 100)
	default:
		return new(int64(0))
	}
}

func (o *oracle) itemID() string {
	return fmt.Sprintf("i%d", o.rng.IntN(7))
}

// kvOp runs one random operation on the Table and then on the model.
func (o *oracle) kvOp() {
	vk := o.vkeys[o.rng.IntN(len(o.vkeys))]
	lk := o.lkeys[o.rng.IntN(len(o.lkeys))]
	var run func(s kvAPI) (string, error)
	n := o.rng.IntN(100)
	isList := n >= 53
	noRead := false
	switch {
	case n < 14:
		run = func(s kvAPI) (string, error) {
			meta, val, err := s.Get(bg, vk, nil)
			return fmt.Sprintf("%+v %x", meta, val), err
		}
	case n < 34:
		req := kvstore.SetReq{
			Key:      vk,
			Value:    o.value(),
			Expected: o.expected(vk),
			TTL:      o.ttl(),
		}
		if o.rng.IntN(4) == 0 {
			req.ExpiresAtMS = o.clk.ms.Load() + int64(1+o.rng.IntN(3000))
		}
		run = func(s kvAPI) (string, error) {
			meta, err := s.Set(bg, req)
			return fmt.Sprintf("%+v", meta), err
		}
	case n < 41:
		req := kvstore.DeleteReq{
			Key:                 vk,
			Expected:            o.expected(vk),
			ExpectedExpiresAtMS: o.expectedExpiry(vk),
		}
		run = func(s kvAPI) (string, error) {
			return "", s.Delete(bg, req)
		}
	case n < 53:
		var expiresAtMS int64
		switch o.rng.IntN(10) {
		case 0:
			expiresAtMS = -1
		case 1:
			expiresAtMS = 0
		default:
			expiresAtMS = o.clk.ms.Load() + o.ttl().Milliseconds()
		}
		// a negative expiry is rejected before reading the key.
		noRead = expiresAtMS < 0
		run = func(s kvAPI) (string, error) {
			return "", s.Extend(bg, vk, expiresAtMS)
		}
	case n < 73:
		req := kvstore.PushReq{
			Key: lk,
			Item: kvstore.Item{
				ID:    o.itemID(),
				Value: o.value(),
			},
			Overwrite: o.rng.IntN(3) == 0,
			MaxItems:  []int{0, 0, 3, 5}[o.rng.IntN(4)],
			MaxBytes:  []int64{0, 0, 60, 900}[o.rng.IntN(4)],
			TTL:       o.ttl(),
		}
		run = func(s kvAPI) (string, error) {
			added, err := s.Push(bg, req)
			return fmt.Sprint(added), err
		}
	case n < 82:
		limit := o.rng.IntN(5) - 1
		maxSeq := kvstore.NoMaxSeq
		if o.rng.IntN(2) == 0 {
			hi := o.mdl.lastLSN + 5
			if l := o.mdl.list(o.clk.ms.Load(), lk); l != nil && len(l.items) > 0 && o.rng.IntN(2) == 0 {
				maxSeq = l.items[o.rng.IntN(len(l.items))].Seq
			} else {
				maxSeq = o.rng.Uint64N(hi + 1)
			}
		}
		noRead = maxSeq == 0
		run = func(s kvAPI) (string, error) {
			items, err := s.Peek(bg, lk, limit, maxSeq)
			out := ""
			for _, it := range items {
				out += fmt.Sprintf("%s/%d/%x ", it.ID, it.Seq, it.Value)
			}
			return out, err
		}
	case n < 91:
		req := kvstore.RemoveReq{
			Key: lk,
			TTL: o.ttl(),
		}
		for range o.rng.IntN(4) {
			req.IDs = append(req.IDs, o.itemID())
		}
		// a remove of no ids does not read the list.
		noRead = len(req.IDs) == 0
		run = func(s kvAPI) (string, error) {
			return "", s.Remove(bg, req)
		}
	case n < 94:
		run = func(s kvAPI) (string, error) {
			return "", s.Clear(bg, lk)
		}
	default:
		run = func(s kvAPI) (string, error) {
			st, err := s.Stat(bg, lk)
			return fmt.Sprintf("%+v", st), err
		}
	}

	// the Table runs first.  its commit wait can truncate the log, and the
	// model must then decide on the state that is left, as the Table does.
	o.opBase = o.log.last()
	opKey := vk
	if isList {
		opKey = lk
	}
	pending := !noRead && o.uncommitted(opKey)
	waits := o.stats.waits
	got, gotErr := run(o.tbl)
	staged := int(o.log.last() - o.opBase)
	if staged < 0 || staged > 1 {
		o.fatalf("one operation staged %d records", staged)
	}

	switch {
	case errors.Is(gotErr, errLogTruncated):
		// the operation staged nothing and has no answer.
		if staged != 0 {
			o.fatalf("an operation that failed in its commit wait staged a record")
		}
		return
	case errors.Is(gotErr, kvstore.ErrOverlayFull):
		if staged != 0 {
			o.fatalf("an operation that got ErrOverlayFull staged a record")
		}
		o.stats.overlayFull++
		return
	}

	writes := o.mdl.writes
	want, wantErr := run(&modelStore{
		m:   o.mdl,
		clk: o.clk,
	})
	wrote := o.mdl.writes - writes
	if staged != wrote {
		o.fatalf("the Table staged %d records and the model made %d writes (Table: %q, %v; model: %q, %v)",
			staged, wrote, got, gotErr, want, wantErr)
	}
	if staged == 1 && o.log.stalled {
		o.hist = append(o.hist, modelAt{
			lsn: o.log.last(),
			m:   o.mdl.clone(),
		})
	}
	if errors.Is(gotErr, errLogStalled) {
		// the record is staged and its outcome is not known.  the model
		// has it, and a truncate takes it out again.
		if staged != 1 || wantErr != nil {
			o.fatalf("a stalled write staged %d records, and the model answered %v", staged, wantErr)
		}
		o.stats.unknown++
		return
	}
	if gotErr != wantErr || got != want {
		o.fatalf("the Table answered %q, %v and the model %q, %v", got, gotErr, want, wantErr)
	}
	// an answer with no record of its own is a read.  when the newest
	// record of the key was not committed, the Table must have waited for
	// it.  without the wait the answer can come from a record that a
	// truncate removes.
	if staged == 0 && pending && o.stats.waits == waits {
		o.fatalf("the Table answered %q, %v from an uncommitted record with no commit wait", got, gotErr)
	}
}

// uncommitted reports whether the log has a record for k above its commit
// point.
func (o *oracle) uncommitted(k kvstore.Key) bool {
	for lsn := o.log.last(); lsn > o.log.committedLSN(); lsn-- {
		muts, err := DecodeMutations(nil, o.log.record(lsn).payload)
		if err != nil {
			o.fatalf("payload at LSN %d: %v", lsn, err)
		}
		for i := range muts {
			if muts[i].Key == k {
				return true
			}
		}
	}
	return false
}

// finish settles every record and compares the final states.
func (o *oracle) finish() {
	o.step = -1
	if o.log.stalled {
		o.resolve(0)
	}
	last := o.log.last()
	if o.log.committedLSN() != last {
		o.fatalf("commit point %d and last LSN %d with no stall", o.log.committedLSN(), last)
	}
	o.commitPrimary(last)
	o.feedFollower(last)
	o.commitFollower(last)
	if o.tbl.OverlayBytes() != 0 || o.rtbl.OverlayBytes() != 0 {
		o.fatalf("overlay bytes after the last Commit: primary %d, follower %d", o.tbl.OverlayBytes(), o.rtbl.OverlayBytes())
	}
	for i := range o.tbl.stripes {
		if n := len(o.tbl.stripes[i].recs) + len(o.rtbl.stripes[i].recs); n != 0 {
			o.fatalf("%d keys have overlay records after the last Commit", n)
		}
	}

	// replica determinism.  the same records give the same engine content,
	// byte for byte, with other commit points and another clock.
	prows := dumpEngine(o.t, o.eng)
	requireSameRows(o.t, fmt.Sprintf("seed %d: follower engine", o.seed), prows, dumpEngine(o.t, o.reng))
	if n := o.rclk.reads.Load(); n != 0 {
		o.fatalf("the follower read its clock %d times", n)
	}

	// the engine has what the model has.
	o.compareWithModel(prows)

	// crash.  the engine loses what it did not flush, and the records
	// above its applied LSN come from the log again.
	o.eng.Crash()
	from := o.eng.AppliedLSN()
	tbl, err := NewTable(TableOptions{
		Engine:          o.eng,
		Log:             newFakeLog(),
		Clock:           o.rclk,
		ApplyBatchBytes: 1 + o.rng.IntN(600),
	})
	if err != nil {
		o.fatalf("NewTable after the crash: %v", err)
	}
	for lsn := from + 1; lsn <= last; lsn++ {
		if err := tbl.AddReplicated(lsn, o.log.record(lsn).payload); err != nil {
			o.fatalf("replay of LSN %d: %v", lsn, err)
		}
		if o.rng.IntN(4) == 0 {
			if err := tbl.Commit(lsn); err != nil {
				o.fatalf("Commit(%d) in the replay: %v", lsn, err)
			}
		}
	}
	if err := tbl.Commit(last); err != nil {
		o.fatalf("Commit(%d) in the replay: %v", last, err)
	}
	requireSameRows(o.t, fmt.Sprintf("seed %d: engine after crash at LSN %d and replay", o.seed, from), prows, dumpEngine(o.t, o.eng))

	if testing.Verbose() {
		o.t.Logf("seed %d: %d records, %d keys, stats %+v", o.seed, last, len(prows), o.stats)
	}
}

func (o *oracle) compareWithModel(rows map[kvstore.Key]engineRow) {
	now := o.clk.ms.Load()
	live := 0
	for k, row := range rows {
		if expired(row.meta.ExpiresAtMS, now) {
			continue
		}
		live++
		if k.Kind == kvstore.KindValue {
			v := o.mdl.value(now, k)
			if v == nil {
				o.fatalf("the engine has value %q that the model does not have", k.PartName())
			}
			if row.meta.Version != v.version || row.meta.ExpiresAtMS != v.exp || !bytes.Equal(row.val, v.val) {
				o.fatalf("value %q is version %d expiry %d in the engine, and version %d expiry %d in the model, or the bytes differ",
					k.PartName(), row.meta.Version, row.meta.ExpiresAtMS, v.version, v.exp)
			}
			continue
		}
		l := o.mdl.list(now, k)
		if l == nil {
			o.fatalf("the engine has list %q that the model does not have", k.PartName())
		}
		items := row.items
		wantMeta := kvstore.Meta{
			Version:     row.meta.Version,
			ExpiresAtMS: l.exp,
			Count:       uint32(len(l.items)),
			Bytes:       uint64(modelListBytes(l.items)),
			LastSeq:     l.lastSeq,
		}
		if row.meta != wantMeta || len(items) != len(l.items) {
			o.fatalf("list %q has meta %+v and %d items in the engine, want meta %+v and %d items",
				k.PartName(), row.meta, len(items), wantMeta, len(l.items))
		}
		for i, it := range l.items {
			if items[i].ID != it.ID || items[i].Seq != it.Seq || !bytes.Equal(items[i].Value, it.Value) {
				o.fatalf("list %q item %d is %s/%d in the engine and %s/%d in the model, or the bytes differ",
					k.PartName(), i, items[i].ID, items[i].Seq, it.ID, it.Seq)
			}
		}
	}
	want := 0
	for k := range o.mdl.vals {
		if o.mdl.value(now, k) != nil {
			want++
		}
	}
	for k := range o.mdl.lists {
		if o.mdl.list(now, k) != nil {
			want++
		}
	}
	if live != want {
		o.fatalf("the engine has %d live entries and the model %d", live, want)
	}
}
