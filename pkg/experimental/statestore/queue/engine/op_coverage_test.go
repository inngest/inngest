package engine

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// opCounts counts WAL mutations by the op byte written to the WAL.
type opCounts [256]int

func (c *opCounts) addPayload(p []byte) {
	for len(p) > 0 {
		wire := p[0]
		var m Mutation
		n, ok := decodeMutation(&m, p)
		if !ok {
			return
		}
		c[wire]++
		p = p[n:]
	}
}

func (c *opCounts) merge(o *opCounts) {
	for i := range c {
		c[i] += o[i]
	}
}

// walOpTail reads the queue records that a real WAL made durable since the
// last call.  the oracles call it before each checkpoint and crash, because
// ReclaimWAL and power loss remove records from the WAL files.
type walOpTail struct {
	next uint64
}

func (w *walOpTail) drain(l *wal.WAL, shardID uint32, c *opCounts) {
	st, ok := l.ShardState(shardID)
	if !ok || st.DurableLSN == 0 {
		return
	}
	if w.next == 0 {
		w.next = 1
	}
	if w.next > st.DurableLSN {
		// power loss dropped records after the last read.  the next read
		// starts after the new durable end.
		w.next = st.DurableLSN + 1
		return
	}
	_ = l.ReplayShardRange(shardID, w.next, st.DurableLSN, func(r wal.Record) error {
		if r.Type == DefaultQueueRecordType {
			c.addPayload(r.Payload)
		}
		return nil
	})
	w.next = st.DurableLSN + 1
}

// scopeControlModel is the reference model of replicated scope priorities and
// paused scopes.  the oracles compare it with Table.ResolvePriority and
// Table.IsScopePaused after every step, so a priority or pause that a
// checkpoint or WAL replay drops makes the oracle fail.
type scopeControlModel struct {
	prios    map[scopeKey]scopePriorityEntry
	ptrPrios map[queue.PointerKey]scopePriorityEntry
	paused   map[scopeKey]bool
}

func newScopeControlModel() *scopeControlModel {
	return &scopeControlModel{
		prios:    make(map[scopeKey]scopePriorityEntry),
		ptrPrios: make(map[queue.PointerKey]scopePriorityEntry),
		paused:   make(map[scopeKey]bool),
	}
}

// setPriority applies an explicit override or a non-explicit hint.  priority 0
// clears the entry.  a hint never replaces an explicit entry of the same or a
// newer version, and a hint older than the current hint is ignored.
func (m *scopeControlModel) setPriority(level uint8, scopeID [16]byte, ptr queue.PointerKey, prio uint16, version uint64, explicit bool) {
	var cur scopePriorityEntry
	var exists bool
	if level == queue.ScopeLevelPointer {
		cur, exists = m.ptrPrios[ptr]
	} else {
		cur, exists = m.prios[scopeKey{Level: level, ScopeID: scopeID}]
	}
	apply, del, next := priorityUpdateDecision(cur, exists, prio, version, explicit)
	if !apply {
		return
	}
	if level == queue.ScopeLevelPointer {
		if del {
			delete(m.ptrPrios, ptr)
		} else {
			m.ptrPrios[ptr] = next
		}
		return
	}
	k := scopeKey{Level: level, ScopeID: scopeID}
	if del {
		delete(m.prios, k)
	} else {
		m.prios[k] = next
	}
}

func (m *scopeControlModel) resolve(ptr queue.PointerKey) uint16 {
	if e, ok := m.ptrPrios[ptr]; ok && e.Priority > 0 {
		return e.Priority
	}
	for level := queue.ScopeLevelL4; level >= queue.ScopeLevelL1; level-- {
		if e, ok := m.prios[scopeKey{Level: level, ScopeID: scopeIDForLevel(ptr, level)}]; ok && e.Priority > 0 {
			return e.Priority
		}
	}
	return queue.DefaultScopePriority
}

func (m *scopeControlModel) pointerPaused(ptr queue.PointerKey) bool {
	for level := queue.ScopeLevelL1; level <= queue.ScopeLevelL4; level++ {
		if m.paused[scopeKey{Level: level, ScopeID: scopeIDForLevel(ptr, level)}] {
			return true
		}
	}
	return false
}

func (m *scopeControlModel) verify(t *testing.T, label string, tbl *Table, ptrs []queue.PointerKey) {
	t.Helper()
	for _, ptr := range ptrs {
		if got, want := tbl.ResolvePriority(ptr), m.resolve(ptr); got != want {
			t.Fatalf("%s: ResolvePriority(%x) = %d, model wants %d", label, ptr.Scope.L4[:1], got, want)
		}
		for level := queue.ScopeLevelL1; level <= queue.ScopeLevelL4; level++ {
			sid := scopeIDForLevel(ptr, level)
			if got, want := tbl.IsScopePaused(level, sid), m.paused[scopeKey{Level: level, ScopeID: sid}]; got != want {
				t.Fatalf("%s: IsScopePaused(L%d %x) = %v, model wants %v", label, level, sid[:1], got, want)
			}
		}
	}
}

// pauseOrUnpause takes pick in [0, 8).  when a scope is paused, an even pick
// unpauses the paused scope with the lowest level.  otherwise it toggles the
// pause of the L4 scope of ptr, or of the shared L1 scope when pick is 7.  a
// pause that lasts long starves every other operation of claimable items.
func (m *scopeControlModel) pauseOrUnpause(t *testing.T, label string, tbl *Table, ptr queue.PointerKey, pick int) {
	t.Helper()
	level := queue.ScopeLevelL4
	if pick == 7 {
		level = queue.ScopeLevelL1
	}
	k := scopeKey{Level: level, ScopeID: scopeIDForLevel(ptr, level)}
	if keys := m.pausedKeys(); len(keys) > 0 && pick%2 == 0 {
		k = keys[0]
	}
	req := queue.PauseScopeReq{
		Level:   k.Level,
		ScopeID: k.ScopeID,
	}
	if m.paused[k] {
		if err := tbl.UnpauseScope(t.Context(), req); err != nil {
			t.Fatalf("%s: UnpauseScope: %v", label, err)
		}
		delete(m.paused, k)
		return
	}
	if err := tbl.PauseScope(t.Context(), req); err != nil {
		t.Fatalf("%s: PauseScope: %v", label, err)
	}
	m.paused[k] = true
}

func (m *scopeControlModel) pausedKeys() []scopeKey {
	keys := make([]scopeKey, 0, len(m.paused))
	for k := range m.paused {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Level != keys[j].Level {
			return keys[i].Level < keys[j].Level
		}
		return string(keys[i].ScopeID[:]) < string(keys[j].ScopeID[:])
	})
	return keys
}

func (m *scopeControlModel) unpauseAll(t *testing.T, label string, tbl *Table) {
	t.Helper()
	for _, k := range m.pausedKeys() {
		if err := tbl.UnpauseScope(t.Context(), queue.PauseScopeReq{
			Level:   k.Level,
			ScopeID: k.ScopeID,
		}); err != nil {
			t.Fatalf("%s: UnpauseScope: %v", label, err)
		}
		delete(m.paused, k)
	}
}

// setRandomPriority issues an explicit SetScopePriority on the L4 scope or the
// pointer of ptr.  priority 0 clears the override.
func (m *scopeControlModel) setRandomPriority(t *testing.T, label string, tbl *Table, ptr queue.PointerKey, prio uint16, version uint64, pointerLevel bool) {
	t.Helper()
	req := queue.SetScopePriorityReq{
		Level:    queue.ScopeLevelL4,
		ScopeID:  ptr.Scope.L4,
		Priority: prio,
		Version:  version,
		Explicit: true,
	}
	if pointerLevel {
		req.Level = queue.ScopeLevelPointer
		req.ScopeID = [16]byte{}
		req.Pointer = ptr
	}
	if err := tbl.SetScopePriority(t.Context(), req); err != nil {
		t.Fatalf("%s: SetScopePriority: %v", label, err)
	}
	m.setPriority(req.Level, req.ScopeID, ptr, prio, version, true)
}

// scavengeDropLimit is the ScavengeCount at which Scavenge deletes an item
// with an expired confirmed lease instead of requeueing it.
const scavengeDropLimit = 20

// scavengeConfirmed returns the Attempt and ScavengeCount of an item after
// Scavenge handles its expired confirmed lease.  Attempt does not change.
// dropped is true when ScavengeCount reaches scavengeDropLimit.  the oracles
// then count the item as finished and not as requeued.  every confirmed
// scavenge in the three oracle models calls this function.
func scavengeConfirmed(attempt, scavengeCount uint32) (newAttempt, newScavengeCount uint32, dropped bool) {
	scavengeCount++
	return attempt, scavengeCount, scavengeCount >= scavengeDropLimit
}

// randomPriorityHint returns an Enqueue PriorityHint and PriorityVersion.  one
// hint in four reuses an older version, which the table must ignore when a
// newer hint or an explicit override exists.
func randomPriorityHint(r *rand.Rand, version *uint64) (uint16, uint64) {
	prio := uint16(1 + r.Intn(300))
	if *version > 2 && r.Intn(4) == 0 {
		return prio, *version - uint64(1+r.Intn(2))
	}
	*version++
	return prio, *version
}

// randomMutateReq returns a MutateItemByID request for itemHash.  one request
// in eight deletes the item, half of those with an IdempotencyTTLMS.  the
// others reschedule the item to newAtMS(), reset its Attempt, or both.  one
// request in three sets UnleasedOnly.
func randomMutateReq(r *rand.Rand, itemHash queue.ItemKey, newAtMS func() int64) queue.MutateItemByIDReq {
	req := queue.MutateItemByIDReq{
		ItemIDHash:   itemHash,
		UnleasedOnly: r.Intn(3) == 0,
	}
	switch k := r.Intn(8); {
	case k == 0:
		req.Delete = true
		if r.Intn(2) == 0 {
			req.IdempotencyTTLMS = 60_000
		}
	case k < 4:
		req.HasAtMS = true
		req.NewAtMS = newAtMS()
	case k < 6:
		req.ResetAttempt = true
	default:
		req.HasAtMS = true
		req.NewAtMS = newAtMS()
		req.ResetAttempt = true
	}
	return req
}

// ============================================================================
// Op coverage gate
// ============================================================================

// declaredOps type-checks mutation.go and returns every constant of type Op.
// when GOFLAGS carries -overlay, the file that the overlay names for
// mutation.go is read, so the gate sees the same constants as the compiler.
func declaredOps(t *testing.T) map[Op]string {
	t.Helper()
	path, err := filepath.Abs("mutation.go")
	if err != nil {
		t.Fatalf("abs mutation.go: %v", err)
	}
	src := path
	for _, f := range strings.Fields(os.Getenv("GOFLAGS")) {
		f = strings.TrimPrefix(strings.TrimPrefix(f, "-"), "-")
		if !strings.HasPrefix(f, "overlay=") {
			continue
		}
		raw, err := os.ReadFile(strings.TrimPrefix(f, "overlay="))
		if err != nil {
			t.Fatalf("read overlay: %v", err)
		}
		var ov struct {
			Replace map[string]string
		}
		if err := json.Unmarshal(raw, &ov); err != nil {
			t.Fatalf("parse overlay: %v", err)
		}
		if r, ok := ov.Replace[path]; ok && r != "" {
			src = r
		}
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, src, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", src, err)
	}
	conf := types.Config{Error: func(error) {}}
	pkg, _ := conf.Check("queue", fset, []*ast.File{file}, nil)
	out := make(map[Op]string)
	for _, name := range pkg.Scope().Names() {
		c, ok := pkg.Scope().Lookup(name).(*types.Const)
		if !ok {
			continue
		}
		named, ok := c.Type().(*types.Named)
		if !ok || named.Obj().Name() != "Op" {
			continue
		}
		v, exact := constant.Uint64Val(c.Val())
		if !exact || v == 0 || v > 255 {
			t.Fatalf("Op constant %s has value %v outside 1..255", name, c.Val())
		}
		out[Op(v)] = name
	}
	if len(out) == 0 {
		t.Fatalf("no Op constants found in %s", src)
	}
	return out
}

// opProbeMutation returns a mutation of op with every field that the codec
// validates set to a valid value, so it survives an encode and decode.
func opProbeMutation(op Op, itemHash queue.ItemKey, gid [16]byte, ptr queue.PointerKey) Mutation {
	return Mutation{
		Op:            op,
		Pointer:       ptr,
		GroupID:       gid,
		GroupScope:    ptr.Scope.L4,
		ItemIDHash:    itemHash,
		ItemID:        []byte("probe"),
		Payload:       []byte("probe"),
		AtMS:          1,
		NowMS:         1,
		EnqueueLSN:    1,
		LeaseToken:    1,
		StartMS:       1,
		EndMS:         2,
		WakeAtMS:      1,
		ScopeLevel:    queue.ScopeLevelL4,
		ScopeID:       ptr.Scope.L4,
		Priority:      1,
		MutateHasAtMS: op == OpMutateItemByID,
	}
}

// tableAPIOps lists the WAL ops that each Table method can write.  the gate
// uses it for the QueueSemantics.tla trace tests in semanticsTraceFiles, whose
// trace mapping observes Table method calls and not WAL records.
var tableAPIOps = map[string][]Op{
	"Enqueue":                 {OpEnqueue, OpSetScopePriority},
	"ClaimBatch":              {OpClaim, OpUnparkBucket},
	"ExtendLease":             {OpExtendLease},
	"ConfirmLease":            {OpExtendLease},
	"AckLease":                {OpAckLease},
	"CommitLease":             {OpAckLease, OpEnqueue},
	"UnclaimAndPark":          {OpUnclaim, OpParkBucket},
	"Requeue":                 {OpRequeue},
	"Scavenge":                {OpRequeue, OpAckLease},
	"CancelGroup":             {OpCancelGroup},
	"CancelItem":              {OpCancelItem},
	"CancelPointer":           {OpCancelPointer},
	"BulkCancel":              {OpBulkCancel},
	"UnparkExpired":           {OpUnparkBucket},
	"WakeGroup":               {OpUnparkBucket},
	"SetScopePriority":        {OpSetScopePriority},
	"PauseScope":              {OpPauseScope},
	"UnpauseScope":            {OpUnpauseScope},
	"MutateItemByID":          {OpMutateItemByID},
	"ReleaseSingleton":        {OpReleaseSingleton},
	"ReconcileRunTrackerTick": {OpReconcileRun, OpTrackerDigest},
	"ReconcileRunTracker":     {OpReconcileRun},
	"StageTrackerDigest":      {OpTrackerDigest},
}

// semanticsTraceFiles are the tests that check real Table traces against
// QueueSemantics.tla.  finalize_conformance_test.go and
// finalize_reconcile_conformance_test.go check FinSpec traces.
var semanticsTraceFiles = []string{
	"semantics_conformance_test.go",
	"finalize_conformance_test.go",
	"finalize_reconcile_conformance_test.go",
}

func parseTestFile(t *testing.T, name string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return f
}

// semanticsMappedOps returns the ops that the Table method calls in
// semanticsTraceFiles can write, read from the source.
func semanticsMappedOps(t *testing.T) map[Op]bool {
	out := make(map[Op]bool)
	for _, name := range semanticsTraceFiles {
		ast.Inspect(parseTestFile(t, name), func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				for _, op := range tableAPIOps[sel.Sel.Name] {
					out[op] = true
				}
			}
			return true
		})
	}
	return out
}

// workConservationMappedOps returns the ops named by the case clauses of
// wcReplicaHarness.decodeWAL in work_conservation_conformance_test.go.  its
// default clause fails the test, so the case clauses are the whole mapping.
func workConservationMappedOps(t *testing.T, names map[Op]string) map[Op]bool {
	byName := make(map[string]Op, len(names))
	for op, n := range names {
		byName[n] = op
	}
	out := make(map[Op]bool)
	found := false
	for _, d := range parseTestFile(t, "work_conservation_conformance_test.go").Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "decodeWAL" {
			continue
		}
		found = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			cc, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, e := range cc.List {
				if id, ok := e.(*ast.Ident); ok {
					if op, ok := byName[id.Name]; ok {
						out[op] = true
					}
				}
			}
			return true
		})
	}
	if !found {
		t.Fatalf("decodeWAL not found in work_conservation_conformance_test.go")
	}
	return out
}

// opCoverageWaivers lists the ops that a generator does not issue or a spec
// trace mapping does not map, each with the reason.  the gate fails on any
// other gap, and on a waiver for an op that is covered.
var opCoverageWaivers = map[string]map[Op]string{
	"differential": {
		OpCancelPointer:    "CancelPointer tombstones the whole pointer and every generator reuses a fixed set of pointers.  arena_test.go and provisional_lease_test.go test CancelPointer directly.",
		OpReleaseSingleton: "singleton lock operations are verified by singleton_test.go, semantics_conformance_test.go, and 3-node cluster parity tests.",
		OpReconcileRun:     genNoTracker,
		OpTrackerDigest:    genNoTracker,
	},
	"realcold": {
		OpCancelPointer:    "CancelPointer tombstones the whole pointer and every generator reuses a fixed set of pointers.  arena_test.go and provisional_lease_test.go test CancelPointer directly.",
		OpReleaseSingleton: "singleton lock operations are verified by singleton_test.go, semantics_conformance_test.go, and 3-node cluster parity tests.",
		OpReconcileRun:     genNoTracker,
		OpTrackerDigest:    genNoTracker,
	},
	"simfs": {
		OpCancelPointer:    "CancelPointer tombstones the whole pointer and every generator reuses a fixed set of pointers.  arena_test.go and provisional_lease_test.go test CancelPointer directly.",
		OpReleaseSingleton: "singleton lock operations are verified by singleton_test.go, semantics_conformance_test.go, and 3-node cluster parity tests.",
		OpReconcileRun:     genNoTracker,
		OpTrackerDigest:    genNoTracker,
	},
	"pipeline": {
		OpExtendLease:      "QueuePipeline.tla models the WAL record, overlay and cold copy of one item.  a lease extension changes no field that the spec tracks.",
		OpCancelPointer:    "QueuePipeline.tla has no pointer cancel action.  the harness never cancels a pointer, and readWAL fails if one touches the tracked item.",
		OpParkBucket:       "parking changes pointer readiness, which QueuePipeline.tla does not model.",
		OpUnparkBucket:     "unparking changes pointer readiness, which QueuePipeline.tla does not model.",
		OpSetScopePriority: "scope priority changes dispatch order between pointers, which QueuePipeline.tla does not model.",
		OpPauseScope:       "pausing changes pointer readiness, which QueuePipeline.tla does not model.",
		OpUnpauseScope:     "unpausing changes pointer readiness, which QueuePipeline.tla does not model.",
		OpMutateItemByID:   "QueuePipeline.tla has no mutate action.  QueueWorkConservation.tla models MutateItemByID against the cold copy.",
		OpReleaseSingleton: "QueuePipeline.tla does not model singleton locks; QueueSemantics.tla models singleton lock lifecycle and ReleaseSingleton.",
		OpReconcileRun:     "QueuePipeline.tla models the WAL record, overlay and cold copy of one customer item.  a reconcile record changes the run tracker and the run's finalize job.  QueueSemantics.tla models it as TrkReconcileStage and TrkReconcileApply.",
		OpTrackerDigest:    "a digest record changes no item.  it compares the run tracker digest of each replica, which QueuePipeline.tla does not model.",
	},
	"semantics": {},
	"workconservation": {
		OpExtendLease:      wcLeaseOnly,
		OpUnclaim:          wcLeaseOnly,
		OpCancelGroup:      wcNoCancel,
		OpCancelItem:       wcNoCancel,
		OpCancelPointer:    wcNoCancel,
		OpBulkCancel:       wcNoCancel,
		OpParkBucket:       wcReadinessOnly,
		OpUnparkBucket:     wcReadinessOnly,
		OpSetScopePriority: wcReadinessOnly,
		OpPauseScope:       wcReadinessOnly,
		OpUnpauseScope:     wcReadinessOnly,
		OpReleaseSingleton: "QueueWorkConservation.tla models item tiering and cold copies, not singleton locks.",
		OpReconcileRun:     "QueueWorkConservation.tla models item tiering and cold copies, not the run tracker.  QueueSemantics.tla models the reconcile record as TrkReconcileStage and TrkReconcileApply.",
		OpTrackerDigest:    "QueueWorkConservation.tla models item tiering and cold copies, not the run tracker digest.",
	},
}

const (
	wcLeaseOnly     = "QueueWorkConservation.tla models the tier and cold copy of each item.  this op changes only lease fields of an InProg item, and the trace never writes it."
	wcNoCancel      = "QueueWorkConservation.tla has no cancel action.  QueueSemantics.tla and QueuePipeline.tla model cancel."
	wcReadinessOnly = "this op changes pointer readiness or dispatch order, which QueueWorkConservation.tla does not model."
	genNoTracker    = "the generators enqueue no FinalizeOnEmpty job, so the run tracker is empty and a reconcile pass stages nothing.  finalize_reconcile_conformance_test.go checks this op against QueueSemantics.tla."
)

func TestOpCoverageGate(t *testing.T) {
	names := declaredOps(t)
	var maxOp Op
	for op := range names {
		if op > maxOp {
			maxOp = op
		}
	}
	for v := 1; v <= 255; v++ {
		op := Op(v)
		_, declared := names[op]
		known := mutationWireLen(&Mutation{Op: op}) > 1
		if declared != known {
			t.Errorf("op %d: declared in mutation.go=%v, encoded by codec.go=%v", v, declared, known)
		}
	}
	if mutationWireLen(&Mutation{Op: maxOp + 1}) > 1 {
		t.Errorf("codec.go encodes op %d, which mutation.go does not declare", maxOp+1)
	}

	generators := map[string]*opCounts{
		"differential": {},
		"realcold":     {},
		"simfs":        {},
	}
	okDiff := t.Run("differential", func(t *testing.T) {
		for _, seed := range differentialOracleSeeds {
			generators["differential"].merge(runDifferentialOracleSeed(t, seed, differentialOracleSteps))
		}
	})
	okCold := t.Run("realcold", func(t *testing.T) {
		for _, seed := range realColdOracleSeeds {
			generators["realcold"].merge(runRealColdOracleSeed(t, seed, realColdOracleSteps))
		}
	})
	okSimFS := t.Run("simfs", func(t *testing.T) {
		for _, seed := range endToEndFaultSeeds {
			generators["simfs"].merge(runEndToEndFaultSeed(t, seed, sim.PowerLossDropAll, endToEndFaultSteps))
		}
	})
	if !okDiff || !okCold || !okSimFS {
		t.FailNow()
	}

	ptr := makePtr(1, 0, 1)
	gid := [16]byte{9}
	consumers := map[string]func(op Op) bool{
		"pipeline": func(op Op) bool {
			probeKey := coldqueue.ItemKeyFromUint64(77)
			m := opProbeMutation(op, probeKey, gid, ptr)
			_, mapped, _ := qpSpecOpForMutation(&m, probeKey, gid, ptr)
			return mapped
		},
	}
	sem := semanticsMappedOps(t)
	consumers["semantics"] = func(op Op) bool { return sem[op] }
	wc := workConservationMappedOps(t, names)
	consumers["workconservation"] = func(op Op) bool { return wc[op] }
	for name, c := range generators {
		c := c
		consumers[name] = func(op Op) bool { return c[op] > 0 }
	}

	keys := make([]string, 0, len(consumers))
	for k := range consumers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var report []string
	for _, k := range keys {
		covered := consumers[k]
		var gaps []string
		for v := Op(1); v <= maxOp; v++ {
			name, ok := names[v]
			if !ok {
				continue
			}
			reason, waived := opCoverageWaivers[k][v]
			switch {
			case covered(v) && waived:
				t.Errorf("%s covers %s (op %d), remove its waiver", k, name, v)
			case !covered(v) && !waived:
				t.Errorf("%s does not cover %s (op %d).  issue or map the op, or add a waiver with a reason to opCoverageWaivers", k, name, v)
			case !covered(v):
				if strings.TrimSpace(reason) == "" {
					t.Errorf("%s waiver for %s (op %d) has no reason", k, name, v)
				}
				gaps = append(gaps, name)
			}
		}
		if c, ok := generators[k]; ok {
			var parts []string
			for v := Op(1); v <= maxOp; v++ {
				if c[v] > 0 {
					parts = append(parts, fmt.Sprintf("%d:%d", v, c[v]))
				}
			}
			report = append(report, fmt.Sprintf("%s ops=%s waived=%v", k, strings.Join(parts, " "), gaps))
		} else {
			report = append(report, fmt.Sprintf("%s waived=%v", k, gaps))
		}
	}
	for _, r := range report {
		t.Log(r)
	}
}
