package idem_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/idem"
	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type idemConformObs struct {
	Action string         `json:"action,omitempty"`
	Params []any          `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func findIdemEverystate(t testing.TB) string {
	t.Helper()
	if p, err := exec.LookPath("everystate"); err == nil && p != "" {
		return p
	}
	const brewPath = "/opt/homebrew/bin/everystate"
	if _, err := os.Stat(brewPath); err == nil {
		return brewPath
	}
	if os.Getenv("CI") != "" || os.Getenv("REQUIRE_EVERYSTATE") != "" {
		t.Fatalf("everystate binary not found in PATH (required when CI or REQUIRE_EVERYSTATE is set)")
		return ""
	}
	t.Skipf("everystate binary not found in PATH; install everystate or set REQUIRE_EVERYSTATE=1")
	return ""
}

func idemClusterSpecDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "..", "cluster", "spec")
}

func writeIdemConformTrace(t testing.TB, name string, obs []idemConformObs) string {
	t.Helper()
	dir := t.TempDir()
	var sb strings.Builder
	for _, o := range obs {
		b, err := json.Marshal(o)
		require.NoError(t, err)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	p := filepath.Join(dir, strings.ReplaceAll(name, "/", "_")+".jsonl")
	require.NoError(t, os.WriteFile(p, []byte(sb.String()), 0o600))
	return p
}

// runIdemConform invokes `everystate conform -hidden 0` (zero hidden steps,
// zero -stutter) against cluster/spec/IdemColocation.tla.
func runIdemConform(t testing.TB, everystateBin, cfgFile, tracePath string) (string, error) {
	t.Helper()
	specDir := idemClusterSpecDir(t)
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-hidden", "0",
		"-limit", "250000",
		"-config", filepath.Join(specDir, cfgFile),
		"-trace", tracePath,
		filepath.Join(specDir, "IdemColocation.tla"),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireIdemConform(t testing.TB, everystateBin, name, cfgFile string, obs []idemConformObs) {
	t.Helper()
	tracePath := writeIdemConformTrace(t, name, obs)
	out, err := runIdemConform(t, everystateBin, cfgFile, tracePath)
	if err != nil {
		raw, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform -hidden 0 failed for %s (%v):\n%s\ntrace:\n%s",
			name, err, out, string(raw))
	}
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("%s (%d real observations, -hidden 0): %s", name, len(obs), summary)
}

const (
	conformAcct           = "acct"
	conformClaimTTL int64 = 2
	conformRunTag   byte  = 0x20

	conformPartP1 partition.PartitionID = 1
	conformPartP2 partition.PartitionID = 2

	conformGroupG1 uint32 = 1
	conformGroupG2 uint32 = 2
)

func encodeConformRunKey(runName, idemKey string) []byte {
	return []byte(string(conformRunTag) + runName + "|" + idemKey)
}

func decodeConformRunKey(raw []byte) (runName, idemKey string, ok bool) {
	if len(raw) < 4 || raw[0] != conformRunTag {
		return "", "", false
	}
	parts := strings.SplitN(string(raw[1:]), "|", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func encodeClaimMeta(claimTime, exp int64) []byte {
	var b [16]byte
	binary.BigEndian.PutUint64(b[0:8], uint64(claimTime))
	binary.BigEndian.PutUint64(b[8:16], uint64(exp))
	return b[:]
}

func decodeClaimMeta(raw []byte) (claimTime, exp int64) {
	if len(raw) != 16 {
		return 0, 0
	}
	return int64(binary.BigEndian.Uint64(raw[0:8])), int64(binary.BigEndian.Uint64(raw[8:16]))
}

func conformRunULID(runName string) ulid.ULID {
	switch runName {
	case "GR1":
		return makeULID(1)
	case "ER1":
		return makeULID(2)
	case "ER2":
		return makeULID(3)
	default:
		panic("unknown run name: " + runName)
	}
}

func conformULIDName(id ulid.ULID) string {
	switch id {
	case makeULID(1):
		return "GR1"
	case makeULID(2):
		return "ER1"
	case makeULID(3):
		return "ER2"
	default:
		return "None"
	}
}

func conformPartID(p string) partition.PartitionID {
	if p == "P1" {
		return conformPartP1
	}
	return conformPartP2
}

func conformGroupID(g string) uint32 {
	if g == "G1" {
		return conformGroupG1
	}
	return conformGroupG2
}

func tlaOutcome(code outbox.OutcomeCode) string {
	if code == outbox.OutcomeAccepted {
		return "applied"
	}
	return "rejected"
}

// idemConformHarness drives real pebblepool.Pool partitions ("P1" and "P2")
// across groups ("G1" and "G2"), capturing code-emitted idem.TraceEvent and
// outbox.TraceEvent notifications directly from idem/ and outbox/ Apply calls
// and reconstructing IdemColocation.tla state directly from Pebble storage.
type idemConformHarness struct {
	t    *testing.T
	ctx  context.Context
	pool *pebblepool.Pool

	owner     map[string]string
	epoch     map[string]int
	activated map[string]bool
	migPhase  string
	now       int64

	handles map[string]map[string]*pebblepool.PartitionHandle
	partSeq map[string]map[string]uint64

	reg           *outbox.DestRegistry
	rejectRun     map[string]bool
	appliedCount  map[partition.PartitionSeq]int
	stagedIntents map[partition.PartitionSeq]outbox.Intent

	idemEvents   []idem.TraceEvent
	outboxEvents []outbox.TraceEvent
	obs          []idemConformObs
}

func newIdemConformHarness(t *testing.T) *idemConformHarness {
	t.Helper()
	ctx := context.Background()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 2,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	h := &idemConformHarness{
		t:    t,
		ctx:  ctx,
		pool: pool,
		owner: map[string]string{
			"P1": "G1",
			"P2": "G2",
		},
		epoch: map[string]int{
			"P1": 1,
			"P2": 1,
		},
		activated: map[string]bool{
			"P1": true,
			"P2": true,
		},
		migPhase: "idle",
		now:      1,
		handles: map[string]map[string]*pebblepool.PartitionHandle{
			"P1": {},
			"P2": {},
		},
		partSeq: map[string]map[string]uint64{
			"P1": {"G1": 0, "G2": 0},
			"P2": {"G1": 0, "G2": 0},
		},
		reg:           outbox.NewDestRegistry(),
		rejectRun:     make(map[string]bool),
		appliedCount:  make(map[partition.PartitionSeq]int),
		stagedIntents: make(map[partition.PartitionSeq]outbox.Intent),
	}

	p1g1, err := pool.CreatePartition(ctx, conformGroupG1, conformPartP1, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p1g1.Close() })
	h.handles["P1"]["G1"] = p1g1

	p2g2, err := pool.CreatePartition(ctx, conformGroupG2, conformPartP2, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p2g2.Close() })
	h.handles["P2"]["G2"] = p2g2

	require.NoError(t, idem.RegisterExternalCreateHandler(h.reg, func(
		_ context.Context,
		tx outbox.Txn,
		_ partition.PartitionSeq,
		p idem.ExternalCreatePayload,
	) (outbox.Outcome, error) {
		runName := conformULIDName(p.RunID)
		if h.rejectRun[runName] {
			// Verify outbox atomicity guard discards accidental writes on rejection.
			if err := tx.Set(encodeConformRunKey(runName, p.IdemKey), []byte("must-discard")); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Rejected(1), nil
		}
		if err := tx.Set(encodeConformRunKey(runName, p.IdemKey), []byte("ext-run")); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(), nil
	}))

	// Initial state observation (line 1, no action).
	h.obs = append(h.obs, idemConformObs{State: h.readState()})
	return h
}

func (h *idemConformHarness) RecordIdemEvent(ev idem.TraceEvent) {
	h.idemEvents = append(h.idemEvents, ev)
}

func (h *idemConformHarness) RecordOutboxEvent(ev outbox.TraceEvent) {
	h.outboxEvents = append(h.outboxEvents, ev)
}

func (h *idemConformHarness) popIdemEvent() idem.TraceEvent {
	h.t.Helper()
	require.Len(h.t, h.idemEvents, 1, "expected exactly one code-emitted idem.TraceEvent")
	ev := h.idemEvents[0]
	h.idemEvents = h.idemEvents[:0]
	return ev
}

func (h *idemConformHarness) popOutboxEvent() outbox.TraceEvent {
	h.t.Helper()
	require.Len(h.t, h.outboxEvents, 1, "expected exactly one code-emitted outbox.TraceEvent")
	ev := h.outboxEvents[0]
	h.outboxEvents = h.outboxEvents[:0]
	return ev
}

// readState reconstructs IdemColocation.tla state variables directly from real
// pebblepool partition storage via idem/ and outbox/ read helpers.
func (h *idemConformHarness) readState() map[string]any {
	h.t.Helper()

	emptyIdem := func() map[string]any {
		return map[string]any{
			"present": false,
			"owner":   "None",
			"exp":     0,
			"origExp": 0,
			"tomb":    false,
		}
	}

	readPartIdem := func(p, g string) map[string]any {
		handle := h.handles[p][g]
		if handle == nil {
			return map[string]any{"K1": emptyIdem()}
		}
		ent, found, err := idem.GetRawEntry(outbox.NewPebbleReader(handle), idem.Key{AccountID: conformAcct, Key: "K1"})
		require.NoError(h.t, err)
		if !found {
			return map[string]any{"K1": emptyIdem()}
		}
		return map[string]any{
			"K1": map[string]any{
				"present": true,
				"owner":   conformULIDName(ent.RunID),
				"exp":     int(ent.ExpiresAtMS),
				"origExp": int(ent.OrigExpiresAtMS),
				"tomb":    ent.Status == idem.StatusTombstone,
			},
		}
	}

	readPartRuns := func(p, g string) []any {
		handle := h.handles[p][g]
		if handle == nil {
			return []any{}
		}
		var pairs [][2]string
		err := outbox.NewPebbleReader(handle).ScanPrefix([]byte{conformRunTag}, func(k, _ []byte) error {
			rn, ik, ok := decodeConformRunKey(k)
			if ok {
				pairs = append(pairs, [2]string{rn, ik})
			}
			return nil
		})
		require.NoError(h.t, err)
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i][0] != pairs[j][0] {
				return pairs[i][0] < pairs[j][0]
			}
			return pairs[i][1] < pairs[j][1]
		})
		out := make([]any, len(pairs))
		for i, pair := range pairs {
			out[i] = []any{pair[0], pair[1]}
		}
		return out
	}

	readPartOutbox := func(p, g string) []any {
		handle := h.handles[p][g]
		if handle == nil {
			return []any{}
		}
		intents, err := outbox.PendingIntents(outbox.NewPebbleReader(handle), 0)
		require.NoError(h.t, err)
		out := make([]any, 0, len(intents))
		for _, intent := range intents {
			payload, pErr := idem.DecodeExternalCreatePayload(intent.Payload)
			require.NoError(h.t, pErr)
			claimTime, exp := decodeClaimMeta(payload.RunPayload)
			out = append(out, map[string]any{
				"opID":      int(intent.Key.SourceOpID),
				"key":       payload.IdemKey,
				"runID":     conformULIDName(payload.RunID),
				"claimTime": int(claimTime),
				"exp":       int(exp),
			})
		}
		return out
	}

	readSrcResolvedThrough := func(p, g string) int {
		handle := h.handles[p][g]
		if handle == nil {
			return 0
		}
		ack, err := outbox.SourceAckedThrough(outbox.NewPebbleReader(handle), conformPartP2)
		require.NoError(h.t, err)
		return int(ack)
	}

	readSrcResolvedOps := func(p, g string) []int {
		handle := h.handles[p][g]
		if handle == nil {
			return []int{}
		}
		ops, err := outbox.SourceSparseResolved(outbox.NewPebbleReader(handle), conformPartP2)
		require.NoError(h.t, err)
		out := make([]int, len(ops))
		for i, op := range ops {
			out[i] = int(op)
		}
		return out
	}

	readDstRetiredThrough := func(p, g string) int {
		handle := h.handles[p][g]
		if handle == nil {
			return 0
		}
		rt, err := outbox.RetiredThrough(outbox.NewPebbleReader(handle), conformPartP1)
		require.NoError(h.t, err)
		return int(rt)
	}

	readDstOutcomes := func(p, g string) []any {
		handle := h.handles[p][g]
		if handle == nil {
			return []any{}
		}
		outcomes, err := outbox.SparseOutcomes(outbox.NewPebbleReader(handle), conformPartP1)
		require.NoError(h.t, err)
		ids := make([]int, 0, len(outcomes))
		for id := range outcomes {
			ids = append(ids, int(id))
		}
		sort.Ints(ids)
		out := make([]any, len(ids))
		for i, id := range ids {
			out[i] = []any{id, tlaOutcome(outcomes[partition.PartitionSeq(id)].Code)}
		}
		return out
	}

	perPartGroup := func(fn func(p, g string) any) map[string]any {
		return map[string]any{
			"P1": map[string]any{"G1": fn("P1", "G1"), "G2": fn("P1", "G2")},
			"P2": map[string]any{"G1": fn("P2", "G1"), "G2": fn("P2", "G2")},
		}
	}

	return map[string]any{
		"cpOwnerGroup": map[string]any{
			"P1": h.owner["P1"],
			"P2": h.owner["P2"],
		},
		"cpEpoch": map[string]any{
			"P1": h.epoch["P1"],
			"P2": h.epoch["P2"],
		},
		"cpOwnerActivated": map[string]any{
			"P1": h.activated["P1"],
			"P2": h.activated["P2"],
		},
		"migPhase": h.migPhase,
		"partSeq": perPartGroup(func(p, g string) any {
			return int(h.partSeq[p][g])
		}),
		"partIdem": perPartGroup(func(p, g string) any {
			return readPartIdem(p, g)
		}),
		"partRuns": perPartGroup(func(p, g string) any {
			return readPartRuns(p, g)
		}),
		"partOutbox": perPartGroup(func(p, g string) any {
			return readPartOutbox(p, g)
		}),
		"partSrcResolvedThrough": perPartGroup(func(p, g string) any {
			return readSrcResolvedThrough(p, g)
		}),
		"partSrcResolvedOps": perPartGroup(func(p, g string) any {
			return readSrcResolvedOps(p, g)
		}),
		"partDstRetiredThrough": perPartGroup(func(p, g string) any {
			return readDstRetiredThrough(p, g)
		}),
		"partDstOutcomes": perPartGroup(func(p, g string) any {
			return readDstOutcomes(p, g)
		}),
		"now": int(h.now),
	}
}

func (h *idemConformHarness) emitStep(action string, params ...any) {
	h.obs = append(h.obs, idemConformObs{
		Action: action,
		Params: params,
		State:  h.readState(),
	})
}

func (h *idemConformHarness) emitStateOnly() {
	h.obs = append(h.obs, idemConformObs{
		State: h.readState(),
	})
}

func (h *idemConformHarness) claimGenerated(keyName, runName string) {
	g := h.owner["P1"]
	handle := h.handles["P1"][g]
	nextSeq := partition.PartitionSeq(h.partSeq["P1"][g] + 1)
	k := idem.Key{AccountID: conformAcct, Key: keyName}
	runID := conformRunULID(runName)

	var res idem.ClaimResult
	require.NoError(h.t, applyPebbleTxn(handle, uint64(nextSeq), func(tx outbox.Txn) error {
		var err error
		res, err = idem.ApplyColocatedClaimAndCreate(
			idem.WithTraceSink(tx, h),
			k, runID, h.now, conformClaimTTL, nextSeq,
			func(subTx outbox.Txn) error {
				return subTx.Set(encodeConformRunKey(runName, keyName), []byte("gen-run"))
			},
		)
		return err
	}))

	require.True(h.t, res.Created)
	ev := h.popIdemEvent()
	require.Equal(h.t, idem.TraceColocatedClaimAndCreate, ev.Kind)
	require.Equal(h.t, runID, ev.RunID)
	require.Equal(h.t, nextSeq, ev.PartitionSeq)
	require.True(h.t, ev.Created)
	h.partSeq["P1"][g] = uint64(ev.PartitionSeq)
	h.emitStep("ClaimGenerated", keyName, runName)
}

func (h *idemConformHarness) retryClaimAfterLostReply(keyName string) idem.ClaimResult {
	g := h.owner["P1"]
	handle := h.handles["P1"][g]
	seq := h.partSeq["P1"][g]
	k := idem.Key{AccountID: conformAcct, Key: keyName}

	var res idem.ClaimResult
	require.NoError(h.t, applyPebbleTxn(handle, seq, func(tx outbox.Txn) error {
		var err error
		res, err = idem.ApplyColocatedClaimAndCreate(
			idem.WithTraceSink(tx, h),
			k, conformRunULID("ER1"), h.now, conformClaimTTL, partition.PartitionSeq(seq+1),
			func(_ outbox.Txn) error {
				h.t.Fatal("retry on existing active claim must not invoke createRun")
				return nil
			},
		)
		return err
	}))

	require.False(h.t, res.Created)
	ev := h.popIdemEvent()
	require.Equal(h.t, idem.TraceClaimHit, ev.Kind)
	require.Equal(h.t, partition.PartitionSeq(0), ev.PartitionSeq)
	require.False(h.t, ev.Created)
	h.emitStep("RetryClaimAfterLostReply", keyName)
	return res
}

func (h *idemConformHarness) claimExternal(keyName, runName string) outbox.Intent {
	g := h.owner["P1"]
	handle := h.handles["P1"][g]
	nextSeq := partition.PartitionSeq(h.partSeq["P1"][g] + 1)
	k := idem.Key{AccountID: conformAcct, Key: keyName}
	runID := conformRunULID(runName)
	exp := h.now + conformClaimTTL

	var res idem.ClaimResult
	var intent outbox.Intent
	require.NoError(h.t, applyPebbleTxn(handle, uint64(nextSeq), func(tx outbox.Txn) error {
		traced := idem.WithTraceSink(outbox.WithTraceSink(tx, h), h)
		var err error
		res, intent, err = idem.ApplyExternalClaimWithOutbox(
			traced,
			conformPartP1, conformPartP2,
			k, runID, h.now, conformClaimTTL, nextSeq,
			encodeClaimMeta(h.now, exp),
		)
		return err
	}))

	require.True(h.t, res.Created)
	ev := h.popIdemEvent()
	require.Equal(h.t, idem.TraceExternalClaimWithOutbox, ev.Kind)
	require.Equal(h.t, nextSeq, ev.PartitionSeq)
	require.Equal(h.t, nextSeq, ev.OpID)
	require.Equal(h.t, conformPartP2, ev.DestPartID)
	require.Equal(h.t, runID, ev.RunID)

	obEv := h.popOutboxEvent()
	require.Equal(h.t, outbox.TraceStageIntent, obEv.Kind)
	require.Equal(h.t, nextSeq, obEv.OpID)
	require.Equal(h.t, nextSeq, obEv.PartSeq)
	require.Equal(h.t, intent.Key, obEv.Key)
	require.Equal(h.t, conformPartP2, obEv.DestPartID)

	h.partSeq["P1"][g] = uint64(ev.PartitionSeq)
	h.stagedIntents[ev.OpID] = intent
	h.emitStep("ClaimExternal", keyName, runName)
	return intent
}

func (h *idemConformHarness) sendOutboxMsg(opID partition.PartitionSeq) {
	// SendOutboxMsg(o) in IdemColocation.tla is quantified over a TLA+ record
	// variable partOutbox["P1"][g]; omit action name so everystate matches it
	// directly via Next with -hidden 0 and zero -stutter while pinning state.
	_ = opID
	h.emitStateOnly()
}

func (h *idemConformHarness) deliverOutboxCreate(opID partition.PartitionSeq) outbox.DeliveryResult {
	g := h.owner["P2"]
	handle := h.handles["P2"][g]
	dstR := outbox.NewPebbleReader(handle)
	intent, ok := h.stagedIntents[opID]
	require.True(h.t, ok)

	retired, err := outbox.RetiredThrough(dstR, conformPartP1)
	require.NoError(h.t, err)
	_, hasCached, err := outbox.SparseOutcome(dstR, intent.Key)
	require.NoError(h.t, err)
	isFresh := opID > retired && !hasCached

	applySeq := h.partSeq["P2"][g]
	nextSeq := partition.PartitionSeq(h.partSeq["P2"][g] + 1)
	if isFresh {
		applySeq = uint64(nextSeq)
	}

	var res outbox.DeliveryResult
	require.NoError(h.t, applyPebbleTxn(handle, applySeq, func(tx outbox.Txn) error {
		var dErr error
		res, dErr = outbox.ApplyDelivery(
			h.ctx,
			conformPartP2,
			nextSeq,
			outbox.WithTraceSink(tx, h),
			intent,
			h.reg,
		)
		return dErr
	}))

	ev := h.popOutboxEvent()
	require.Equal(h.t, opID, ev.OpID)
	require.Equal(h.t, nextSeq, ev.PartSeq)
	require.Equal(h.t, intent.Key, ev.Key)
	require.Equal(h.t, conformPartP2, ev.DestPartID)
	switch ev.Kind {
	case outbox.TraceDeliveryFresh:
		require.True(h.t, isFresh)
		h.partSeq["P2"][g] = uint64(ev.PartSeq)
		h.appliedCount[ev.OpID]++
		h.emitStateOnly() // matches DeliverOutboxCreate(o, outcome)
	case outbox.TraceDeliveryCached:
		require.False(h.t, isFresh)
		h.emitStateOnly() // matches RetryLostOutboxReply(o)
	case outbox.TraceDeliveryAlreadyRetired:
		require.False(h.t, isFresh)
		require.Equal(h.t, retired, ev.RetiredThrough)
		h.emitStateOnly() // matches DropPostRetireDuplicate(o)
	default:
		h.t.Fatalf("unexpected outbox delivery trace event %v", ev.Kind)
	}
	return res
}

func (h *idemConformHarness) resolveOutboxReply(opID partition.PartitionSeq, keyName, runName string, outcome outbox.Outcome) (bool, partition.PartitionSeq) {
	g := h.owner["P1"]
	handle := h.handles["P1"][g]
	h.partSeq["P1"][g]++
	seq := h.partSeq["P1"][g]

	var released bool
	var retThrough partition.PartitionSeq
	require.NoError(h.t, applyPebbleTxn(handle, seq, func(tx outbox.Txn) error {
		traced := idem.WithTraceSink(outbox.WithTraceSink(tx, h), h)
		var err error
		released, retThrough, err = idem.ApplyExternalCreateResolution(
			traced,
			conformPartP1, conformPartP2, outbox.OpKey{SourcePartID: conformPartP1, SourceOpID: opID},
			idem.Key{AccountID: conformAcct, Key: keyName},
			conformRunULID(runName),
			h.now,
			outcome,
		)
		return err
	}))

	ev := h.popIdemEvent()
	require.Equal(h.t, idem.TraceExternalResolve, ev.Kind)
	require.Equal(h.t, opID, ev.OpID)
	require.Equal(h.t, conformPartP2, ev.DestPartID)
	require.Equal(h.t, released, ev.Released)
	require.Equal(h.t, retThrough, ev.RetiredThrough)

	obEv := h.popOutboxEvent()
	require.Equal(h.t, outbox.TraceResolution, obEv.Kind)
	require.Equal(h.t, opID, obEv.OpID)
	require.Equal(h.t, conformPartP1, obEv.Key.SourcePartID)
	require.Equal(h.t, opID, obEv.Key.SourceOpID)
	require.Equal(h.t, conformPartP2, obEv.DestPartID)
	require.Equal(h.t, retThrough, obEv.RetiredThrough)

	h.emitStateOnly() // matches ResolveOutboxReply(o, outcome)
	return released, retThrough
}

func (h *idemConformHarness) srcSendRetire() {
	h.emitStep("SrcSendRetire")
}

func (h *idemConformHarness) dstApplyRetire(w partition.PartitionSeq) {
	g := h.owner["P2"]
	handle := h.handles["P2"][g]
	h.partSeq["P2"][g]++
	seq := h.partSeq["P2"][g]

	require.NoError(h.t, applyPebbleTxn(handle, seq, func(tx outbox.Txn) error {
		return outbox.ApplyRetire(outbox.WithTraceSink(tx, h), conformPartP2, conformPartP2, conformPartP1, w)
	}))

	ev := h.popOutboxEvent()
	require.Equal(h.t, outbox.TraceRetire, ev.Kind)
	require.Equal(h.t, conformPartP1, ev.Key.SourcePartID)
	require.Equal(h.t, conformPartP2, ev.DestPartID)
	require.Equal(h.t, w, ev.RetiredThrough)
	// DstApplyRetire(w) in IdemColocation.tla is quantified over state variable
	// retireMsgs, so omit action name to match via Next with -hidden 0.
	h.emitStateOnly()
}

func (h *idemConformHarness) tombstoneIfOwner(keyName, runName string, origExp int64) idem.TombstoneResult {
	g := h.owner["P1"]
	handle := h.handles["P1"][g]
	nextSeq := partition.PartitionSeq(h.partSeq["P1"][g] + 1)

	var res idem.TombstoneResult
	require.NoError(h.t, applyPebbleTxn(handle, uint64(nextSeq), func(tx outbox.Txn) error {
		var err error
		res, err = idem.ApplyTombstoneIfOwner(
			idem.WithTraceSink(tx, h),
			idem.Key{AccountID: conformAcct, Key: keyName},
			conformRunULID(runName),
			h.now, origExp, nextSeq,
		)
		return err
	}))

	require.True(h.t, res.Tombstoned)
	ev := h.popIdemEvent()
	require.Equal(h.t, idem.TraceTombstone, ev.Kind)
	require.Equal(h.t, nextSeq, ev.PartitionSeq)
	require.Equal(h.t, res.ExpiresAtMS, ev.ExpiresAtMS)
	h.partSeq["P1"][g] = uint64(ev.PartitionSeq)
	h.emitStep("TombstoneIfOwner", keyName, runName, int(origExp))
	return res
}

func (h *idemConformHarness) deleteRun(runName, keyName string) {
	p := "P1"
	if runName != "GR1" {
		p = "P2"
	}
	g := h.owner[p]
	handle := h.handles[p][g]
	h.partSeq[p][g]++
	seq := h.partSeq[p][g]

	require.NoError(h.t, applyPebbleTxn(handle, seq, func(tx outbox.Txn) error {
		return tx.Delete(encodeConformRunKey(runName, keyName))
	}))

	h.emitStep("DeleteRun", runName, keyName)
}

func (h *idemConformHarness) advanceClock(delta int64) {
	h.now += delta
	h.emitStep("AdvanceClock")
}

func (h *idemConformHarness) sweepExpired(p, keyName string) {
	g := h.owner[p]
	handle := h.handles[p][g]
	h.partSeq[p][g]++
	seq := h.partSeq[p][g]

	var res idem.SweepResult
	require.NoError(h.t, applyPebbleTxn(handle, seq, func(tx outbox.Txn) error {
		var err error
		res, err = idem.ApplySweepExpired(
			idem.WithTraceSink(tx, h),
			h.now, 10,
		)
		return err
	}))

	require.Equal(h.t, 1, res.Deleted)
	ev := h.popIdemEvent()
	require.Equal(h.t, idem.TraceSweepExpired, ev.Kind)
	require.Equal(h.t, keyName, ev.Key.Key)
	h.emitStep("SweepExpired", p, keyName)
}

func (h *idemConformHarness) migratePartition(p, toGroup string) {
	fromGroup := h.owner[p]
	fromHandle := h.handles[p][fromGroup]
	require.NotNil(h.t, fromHandle)
	curEpoch := h.epoch[p]

	// Step 1a: StartMigration
	h.migPhase = "preparing"
	h.emitStep("StartMigration", p, toGroup)

	// Step 1b: Real pebblepool ExportPartition -> ImportPartition.
	var entries []pebblepool.Entry
	meta, err := pebblepool.ExportPartition(h.ctx, fromHandle, func(lk, val []byte) error {
		entries = append(entries, pebblepool.Entry{
			Key:   append([]byte(nil), lk...),
			Value: append([]byte(nil), val...),
		})
		return nil
	})
	require.NoError(h.t, err)
	meta.State = pebblepool.StateActive
	meta.OwnershipEpoch = uint64(curEpoch + 1)

	toGID := conformGroupID(toGroup)
	partID := conformPartID(p)
	_, err = pebblepool.ImportPartition(h.ctx, h.pool.DBForGroup(toGID), toGID, partID, meta, pebblepool.NewSliceEntryIterator(entries))
	require.NoError(h.t, err)
	toHandle, err := h.pool.OpenPartition(toGID, partID)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = toHandle.Close() })
	h.handles[p][toGroup] = toHandle
	h.migPhase = "snapshotted"
	h.emitStep("InstallSnap")

	// Step 3a..3d: Freeze protocol
	h.migPhase = "freezing"
	h.emitStep("SendFreezeCmd")
	h.emitStep("DeliverFreezeCmd", p, fromGroup, curEpoch)
	h.emitStep("CommitFreeze", p, fromGroup)
	h.migPhase = "frozen"
	h.emitStep("ObserveFreeze")

	// Step 4b: VerifyDestDurable
	h.migPhase = "dest_ready"
	h.emitStep("VerifyDestDurable")

	// Step 5: PublishOwner
	nextEpoch := curEpoch + 1
	h.owner[p] = toGroup
	h.epoch[p] = nextEpoch
	h.activated[p] = false
	h.migPhase = "published"
	h.emitStep("PublishOwner")

	// Step 6a: ActivateDest
	h.partSeq[p][toGroup] = h.partSeq[p][fromGroup]
	h.emitStep("ActivateDest", p, toGroup, nextEpoch)

	// Step 6b: AckActivated
	h.activated[p] = true
	h.migPhase = "active"
	h.emitStep("AckActivated", p, toGroup, nextEpoch)

	// Step 7: ReclaimSource (real pebblepool HideAndScheduleReclaim; note
	// IdemColocation.tla leaves partSeq[p][fromGroup] unchanged).
	require.NoError(h.t, fromHandle.HideAndScheduleReclaim(h.ctx))
	require.NoError(h.t, fromHandle.Close())
	delete(h.handles[p], fromGroup)
	h.migPhase = "idle"
	h.emitStep("ReclaimSource")
}

func (h *idemConformHarness) done() {
	require.Empty(h.t, h.idemEvents, "unexpected unconsumed idem trace events")
	require.Empty(h.t, h.outboxEvents, "unexpected unconsumed outbox trace events")
	h.emitStep("Done")
}

// TestIdemConform validates direct code-emitted traces from idem/ + outbox/
// backed by real pebblepool partitions against cluster/spec/IdemColocation.tla
// using `everystate conform -hidden 0` (zero hidden steps, zero -stutter).
func TestIdemConform(t *testing.T) {
	everystateBin := findIdemEverystate(t)

	t.Run("colocated_generated_tombstone_delete_sweep", func(t *testing.T) {
		h := newIdemConformHarness(t)

		// Single-WAL colocated ClaimIfAbsent + CreateRun on P1.
		h.claimGenerated("K1", "GR1")

		// Retry after lost reply returns GR1 idempotently with zero mutation.
		retryRes := h.retryClaimAfterLostReply("K1")
		require.Equal(t, conformRunULID("GR1"), retryRes.OwnerRunID)

		// Genuine tombstone expiry shortening: exp 3 -> Min(3, 2) = 2.
		tombRes := h.tombstoneIfOwner("K1", "GR1", 2)
		require.Equal(t, int64(2), tombRes.ExpiresAtMS)

		// DeleteRun deletes GR1 while preserving unexpired tombstone on P1 (IndependentTombstoneRetention).
		h.deleteRun("GR1", "K1")
		ent, ok, err := idem.Lookup(outbox.NewPebbleReader(h.handles["P1"]["G1"]), idem.Key{AccountID: conformAcct, Key: "K1"}, h.now)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, idem.StatusTombstone, ent.Status)

		// Advance clock to exp=2 and WAL-logged SweepExpired.
		h.advanceClock(1)
		h.sweepExpired("P1", "K1")

		h.done()
		requireIdemConform(t, everystateBin, "colocated_generated_tombstone_delete_sweep", "IdemColocation.cfg", h.obs)
	})

	t.Run("external_outbox_happy_path_and_post_retire_dup", func(t *testing.T) {
		h := newIdemConformHarness(t)

		intent := h.claimExternal("K1", "ER1")
		h.sendOutboxMsg(intent.Key.SourceOpID)
		delRes := h.deliverOutboxCreate(intent.Key.SourceOpID)
		require.Equal(t, outbox.DeliveryApplied, delRes.Status)
		require.Equal(t, outbox.OutcomeAccepted, delRes.Outcome.Code)

		released, retThrough := h.resolveOutboxReply(intent.Key.SourceOpID, "K1", "ER1", delRes.Outcome)
		require.False(t, released)
		require.Equal(t, intent.Key.SourceOpID, retThrough)

		h.srcSendRetire()
		h.dstApplyRetire(retThrough)

		// Delayed post-retire duplicate -> DeliveryAlreadyRetired (zero re-execution).
		dupRes := h.deliverOutboxCreate(intent.Key.SourceOpID)
		require.Equal(t, outbox.DeliveryAlreadyRetired, dupRes.Status)
		require.Equal(t, 1, h.appliedCount[intent.Key.SourceOpID])

		h.done()
		requireIdemConform(t, everystateBin, "external_outbox_happy_path_and_post_retire_dup", "IdemColocation.cfg", h.obs)
	})

	t.Run("external_rejection_atomic_release_active_claim", func(t *testing.T) {
		h := newIdemConformHarness(t)
		h.rejectRun["ER1"] = true

		intent := h.claimExternal("K1", "ER1")
		h.sendOutboxMsg(intent.Key.SourceOpID)
		delRes := h.deliverOutboxCreate(intent.Key.SourceOpID)
		require.Equal(t, outbox.DeliveryApplied, delRes.Status)
		require.Equal(t, outbox.OutcomeRejected, delRes.Outcome.Code)

		// Atomic single-WAL ResolveOutboxReply(rejected) releases active claim via owner CAS.
		released, retThrough := h.resolveOutboxReply(intent.Key.SourceOpID, "K1", "ER1", delRes.Outcome)
		require.True(t, released)
		require.Equal(t, intent.Key.SourceOpID, retThrough)

		h.srcSendRetire()
		h.dstApplyRetire(retThrough)

		// Now K1 is released and can be claimed by colocated generated run GR1.
		h.claimGenerated("K1", "GR1")

		h.done()
		requireIdemConform(t, everystateBin, "external_rejection_atomic_release_active_claim", "IdemColocation.cfg", h.obs)
	})

	t.Run("external_rejection_owner_cas_preserves_tombstone", func(t *testing.T) {
		h := newIdemConformHarness(t)
		h.rejectRun["ER1"] = true

		intent := h.claimExternal("K1", "ER1")
		h.sendOutboxMsg(intent.Key.SourceOpID)
		delRes := h.deliverOutboxCreate(intent.Key.SourceOpID)
		require.Equal(t, outbox.DeliveryApplied, delRes.Status)
		require.Equal(t, outbox.OutcomeRejected, delRes.Outcome.Code)

		// Tombstone K1 before rejected outbox reply resolves on P1.
		tombRes := h.tombstoneIfOwner("K1", "ER1", 3)
		require.Equal(t, int64(3), tombRes.ExpiresAtMS)

		// ResolveOutboxReply(rejected) sees tombstone -> strict owner CAS leaves tombstone intact.
		released, retThrough := h.resolveOutboxReply(intent.Key.SourceOpID, "K1", "ER1", delRes.Outcome)
		require.False(t, released, "owner-CAS release must not erase an unexpired tombstone")
		require.Equal(t, intent.Key.SourceOpID, retThrough)

		h.srcSendRetire()
		h.dstApplyRetire(retThrough)

		h.done()
		requireIdemConform(t, everystateBin, "external_rejection_owner_cas_preserves_tombstone", "IdemColocation.cfg", h.obs)
	})

	t.Run("live_migration_p_idem_and_p_run_pebblepool", func(t *testing.T) {
		h := newIdemConformHarness(t)

		// Claim external run ER1 on P1@G1 -> migrate P1 G1 -> G2 mid-flight.
		intent := h.claimExternal("K1", "ER1")
		h.migratePartition("P1", "G2")

		// Migrated P1@G2 sends outbox intent -> P2@G2 applies -> migrate P2 G2 -> G1 mid-flight.
		h.sendOutboxMsg(intent.Key.SourceOpID)
		delRes := h.deliverOutboxCreate(intent.Key.SourceOpID)
		require.Equal(t, outbox.DeliveryApplied, delRes.Status)
		require.Equal(t, outbox.OutcomeAccepted, delRes.Outcome.Code)

		h.migratePartition("P2", "G1")

		// Migrated P1@G2 resolves Accepted and retires migrated P2@G1.
		released, retThrough := h.resolveOutboxReply(intent.Key.SourceOpID, "K1", "ER1", delRes.Outcome)
		require.False(t, released)
		require.Equal(t, intent.Key.SourceOpID, retThrough)
		h.srcSendRetire()
		h.dstApplyRetire(retThrough)

		// Post-retire duplicate on migrated P2@G1 is cleanly suppressed.
		dupRes := h.deliverOutboxCreate(intent.Key.SourceOpID)
		require.Equal(t, outbox.DeliveryAlreadyRetired, dupRes.Status)
		require.Equal(t, 1, h.appliedCount[intent.Key.SourceOpID])

		h.done()
		requireIdemConform(t, everystateBin, "live_migration_p_idem_and_p_run_pebblepool", "IdemColocation.cfg", h.obs)
	})

	t.Run("negative_controls", func(t *testing.T) {
		// 1. Split-brain external claim on P_run (P2) while GR1 owns K1 on P_idem (P1) must be rejected.
		t.Run("split_brain_external_claim_on_p_run_rejected", func(t *testing.T) {
			h := newIdemConformHarness(t)
			h.claimGenerated("K1", "GR1")

			badObs := append([]idemConformObs(nil), h.obs...)
			badState := h.readState()
			partSeq := badState["partSeq"].(map[string]any)
			partSeq["P2"].(map[string]any)["G2"] = 1
			partIdem := badState["partIdem"].(map[string]any)
			partIdem["P2"].(map[string]any)["G2"] = map[string]any{
				"K1": map[string]any{
					"present": true,
					"owner":   "ER1",
					"exp":     3,
					"origExp": 3,
					"tomb":    false,
				},
			}
			partRuns := badState["partRuns"].(map[string]any)
			partRuns["P2"].(map[string]any)["G2"] = []any{[]any{"ER1", "K1"}}
			badObs = append(badObs, idemConformObs{
				Action: "ClaimExternal",
				Params: []any{"K1", "ER1"},
				State:  badState,
			})
			p := writeIdemConformTrace(t, "neg_split_brain", badObs)
			out, err := runIdemConform(t, everystateBin, "IdemColocation.cfg", p)
			require.Error(t, err, "expected everystate conform -hidden 0 to reject split-brain external claim on P_run, got:\n%s", out)
		})

		// 2. Tombstone extending expiry (exp=4 > origExp=3) must be rejected.
		t.Run("tombstone_extending_expiry_rejected", func(t *testing.T) {
			h := newIdemConformHarness(t)
			h.claimGenerated("K1", "GR1")

			badObs := append([]idemConformObs(nil), h.obs...)
			badState := h.readState()
			partSeq := badState["partSeq"].(map[string]any)
			partSeq["P1"].(map[string]any)["G1"] = 2
			partIdem := badState["partIdem"].(map[string]any)
			partIdem["P1"].(map[string]any)["G1"] = map[string]any{
				"K1": map[string]any{
					"present": true,
					"owner":   "GR1",
					"exp":     4, // illegal extension past origExp=3
					"origExp": 3,
					"tomb":    true,
				},
			}
			badObs = append(badObs, idemConformObs{
				Action: "TombstoneIfOwner",
				Params: []any{"K1", "GR1", 4},
				State:  badState,
			})
			p := writeIdemConformTrace(t, "neg_tombstone_extend", badObs)
			out, err := runIdemConform(t, everystateBin, "IdemColocation.cfg", p)
			require.Error(t, err, "expected everystate conform -hidden 0 to reject tombstone extending expiry, got:\n%s", out)
		})

		// 3. Unchecked ReleaseClaim erasing a tombstone during ResolveOutboxReply(rejected) must be rejected.
		t.Run("unchecked_release_claim_erasing_tombstone_rejected", func(t *testing.T) {
			h := newIdemConformHarness(t)
			h.rejectRun["ER1"] = true

			intent := h.claimExternal("K1", "ER1")
			h.sendOutboxMsg(intent.Key.SourceOpID)
			_ = h.deliverOutboxCreate(intent.Key.SourceOpID)
			_ = h.tombstoneIfOwner("K1", "ER1", 3)

			badObs := append([]idemConformObs(nil), h.obs...)
			badState := h.readState()
			partSeq := badState["partSeq"].(map[string]any)
			partSeq["P1"].(map[string]any)["G1"] = 3
			partIdem := badState["partIdem"].(map[string]any)
			// Illegal: unchecked ReleaseClaim wiped the unexpired tombstone.
			partIdem["P1"].(map[string]any)["G1"] = map[string]any{
				"K1": map[string]any{
					"present": false,
					"owner":   "None",
					"exp":     0,
					"origExp": 0,
					"tomb":    false,
				},
			}
			partOutbox := badState["partOutbox"].(map[string]any)
			partOutbox["P1"].(map[string]any)["G1"] = []any{}
			srcRes := badState["partSrcResolvedThrough"].(map[string]any)
			srcRes["P1"].(map[string]any)["G1"] = 1
			badObs = append(badObs, idemConformObs{State: badState})

			p := writeIdemConformTrace(t, "neg_unchecked_release", badObs)
			out, err := runIdemConform(t, everystateBin, "IdemColocation.cfg", p)
			require.Error(t, err, "expected everystate conform -hidden 0 to reject unchecked ReleaseClaim erasing tombstone, got:\n%s", out)
		})

		// 4. DeleteRun dropping an unexpired tombstone on P_idem must be rejected.
		t.Run("delete_run_dropping_tombstone_rejected", func(t *testing.T) {
			h := newIdemConformHarness(t)
			h.claimGenerated("K1", "GR1")
			_ = h.tombstoneIfOwner("K1", "GR1", 3)

			badObs := append([]idemConformObs(nil), h.obs...)
			badState := h.readState()
			partSeq := badState["partSeq"].(map[string]any)
			partSeq["P1"].(map[string]any)["G1"] = 3
			partRuns := badState["partRuns"].(map[string]any)
			partRuns["P1"].(map[string]any)["G1"] = []any{}
			partIdem := badState["partIdem"].(map[string]any)
			// Illegal: DeleteRun wiped the unexpired tombstone.
			partIdem["P1"].(map[string]any)["G1"] = map[string]any{
				"K1": map[string]any{
					"present": false,
					"owner":   "None",
					"exp":     0,
					"origExp": 0,
					"tomb":    false,
				},
			}
			badObs = append(badObs, idemConformObs{
				Action: "DeleteRun",
				Params: []any{"GR1", "K1"},
				State:  badState,
			})
			p := writeIdemConformTrace(t, "neg_delete_run_drop_tomb", badObs)
			out, err := runIdemConform(t, everystateBin, "IdemColocation.cfg", p)
			require.Error(t, err, "expected everystate conform -hidden 0 to reject DeleteRun dropping unexpired tombstone, got:\n%s", out)
		})
	})
}
