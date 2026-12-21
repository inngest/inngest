package outbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/stretchr/testify/require"
)

type outboxConformObs struct {
	Action string         `json:"action,omitempty"`
	Params []any          `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func lookupOutboxEverystateWith(
	t testing.TB,
	lookPath func(string) (string, error),
	stat func(string) (os.FileInfo, error),
	getenv func(string) string,
) string {
	t.Helper()
	if lookPath != nil {
		if p, err := lookPath("everystate"); err == nil && p != "" {
			return p
		}
	}
	const brewPath = "/opt/homebrew/bin/everystate"
	if stat != nil {
		if _, err := stat(brewPath); err == nil {
			return brewPath
		}
	}
	if getenv != nil && (getenv("CI") != "" || getenv("REQUIRE_EVERYSTATE") != "") {
		t.Fatalf("everystate binary not found in PATH (required when CI or REQUIRE_EVERYSTATE is set)")
		return ""
	}
	t.Skipf("everystate binary not found in PATH; install everystate or set REQUIRE_EVERYSTATE=1")
	return ""
}

func findOutboxEverystate(t testing.TB) string {
	t.Helper()
	return lookupOutboxEverystateWith(t, exec.LookPath, os.Stat, os.Getenv)
}

func outboxClusterSpecDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "..", "cluster", "spec")
}

func writeOutboxConformTrace(t testing.TB, name string, obs []outboxConformObs) string {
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

// runOutboxConform invokes `everystate conform -hidden 0` (zero hidden steps,
// zero -stutter) against cluster/spec/OutboxOutcome.tla.
func runOutboxConform(t testing.TB, everystateBin, cfgFile, tracePath string) (string, error) {
	t.Helper()
	specDir := outboxClusterSpecDir(t)
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-hidden", "0",
		"-limit", "250000",
		"-config", filepath.Join(specDir, cfgFile),
		"-trace", tracePath,
		filepath.Join(specDir, "OutboxOutcome.tla"),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireOutboxConform(t testing.TB, everystateBin, name, cfgFile string, obs []outboxConformObs) {
	t.Helper()
	tracePath := writeOutboxConformTrace(t, name, obs)
	out, err := runOutboxConform(t, everystateBin, cfgFile, tracePath)
	if err != nil {
		raw, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform -hidden 0 failed for %s (%v):\n%s\ntrace:\n%s",
			name, err, out, string(raw))
	}
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("%s (%d real observations, -hidden 0): %s", name, len(obs), summary)
}

// outboxConformHarness drives real pebblepool.Pool partitions for Src (S1/S2)
// and Dst (D1/D2) and captures code-emitted outbox.TraceEvents directly from
// outbox.Apply* calls to emit OutboxOutcome.tla observations.
type outboxConformHarness struct {
	t       *testing.T
	ctx     context.Context
	pool    *pebblepool.Pool
	maxOps  int
	srcPart partition.PartitionID
	dstPart partition.PartitionID

	srcOwner string
	dstOwner string
	srcH     map[string]*pebblepool.PartitionHandle
	dstH     map[string]*pebblepool.PartitionHandle
	srcSeq   map[string]uint64
	dstSeq   map[string]uint64

	reg           *outbox.DestRegistry
	rejectOps     map[partition.PartitionSeq]bool
	dstAppliedOps map[int]bool
	appliedCount  map[partition.PartitionSeq]int
	nextAnchor    int
	dropsSoFar    int
	anchorForOp   map[partition.PartitionSeq]int
	opForAnchor   map[int]partition.PartitionSeq
	stagedIntents map[partition.PartitionSeq]outbox.Intent

	events []outbox.TraceEvent
	obs    []outboxConformObs
}

const (
	conformSrcPartLabel               = "P1"
	conformKindAction   outbox.OpKind = 1001
	conformReasonReject uint16        = 7
	conformSrcGroupS1   uint32        = 1
	conformSrcGroupS2   uint32        = 2
	conformDstGroupD1   uint32        = 101
	conformDstGroupD2   uint32        = 102
	conformAnchorPrefix byte          = 0x02
	conformDstEffPrefix byte          = 0x03
)

func anchorLogicalKey(a int) []byte {
	return []byte{conformAnchorPrefix, byte(a)}
}

func anchorTag(a int) []byte {
	return []byte(strconv.Itoa(a))
}

func parseAnchorTag(b []byte) int {
	n, _ := strconv.Atoi(string(b))
	return n
}

func dstEffectKey(opID partition.PartitionSeq) []byte {
	return []byte{conformDstEffPrefix, byte(opID)}
}

type rawPairTxn struct {
	outbox.PartitionReader
	outbox.BatchWriter
}

func newTracedOverlay(r outbox.PartitionReader, w *pebblepool.PartitionWriter, sink outbox.TraceSink) *outbox.Overlay {
	base := outbox.WithTraceSink(rawPairTxn{PartitionReader: r, BatchWriter: outbox.NewPebbleWriter(w)}, sink)
	return outbox.NewOverlay(base, base)
}

func newOutboxConformHarness(t *testing.T, maxOps int) *outboxConformHarness {
	t.Helper()
	ctx := context.Background()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })

	h := &outboxConformHarness{
		t:             t,
		ctx:           ctx,
		pool:          pool,
		maxOps:        maxOps,
		srcPart:       10,
		dstPart:       20,
		srcOwner:      "S1",
		dstOwner:      "D1",
		srcH:          make(map[string]*pebblepool.PartitionHandle),
		dstH:          make(map[string]*pebblepool.PartitionHandle),
		srcSeq:        map[string]uint64{"S1": 0, "S2": 0},
		dstSeq:        map[string]uint64{"D1": 0, "D2": 0},
		reg:           outbox.NewDestRegistry(),
		rejectOps:     make(map[partition.PartitionSeq]bool),
		dstAppliedOps: make(map[int]bool),
		appliedCount:  make(map[partition.PartitionSeq]int),
		nextAnchor:    1,
		anchorForOp:   make(map[partition.PartitionSeq]int),
		opForAnchor:   make(map[int]partition.PartitionSeq),
		stagedIntents: make(map[partition.PartitionSeq]outbox.Intent),
	}

	s1, err := pool.CreatePartition(ctx, conformSrcGroupS1, h.srcPart, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s1.Close() })
	h.srcH["S1"] = s1

	d1, err := pool.CreatePartition(ctx, conformDstGroupD1, h.dstPart, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = d1.Close() })
	h.dstH["D1"] = d1

	require.NoError(t, h.reg.Register(conformKindAction, func(
		_ context.Context,
		tx outbox.Txn,
		_ partition.PartitionSeq,
		intent outbox.Intent,
	) (outbox.Outcome, error) {
		if h.rejectOps[intent.Key.SourceOpID] {
			// Exercise atomicity guard: write a scratch key that must be discarded on Rejected.
			if err := tx.Set(dstEffectKey(intent.Key.SourceOpID), []byte("must-discard")); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Rejected(conformReasonReject), nil
		}
		h.appliedCount[intent.Key.SourceOpID]++
		h.dstAppliedOps[int(intent.Key.SourceOpID)] = true
		if err := tx.Set(dstEffectKey(intent.Key.SourceOpID), []byte("applied")); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(), nil
	}))

	// Record initial state observation (line 1, no action).
	h.obs = append(h.obs, outboxConformObs{State: h.readState()})
	return h
}

func (h *outboxConformHarness) RecordOutboxEvent(ev outbox.TraceEvent) {
	h.events = append(h.events, ev)
}

func (h *outboxConformHarness) popEvent() outbox.TraceEvent {
	h.t.Helper()
	require.Len(h.t, h.events, 1, "expected exactly 1 code-emitted outbox.TraceEvent")
	ev := h.events[0]
	h.events = h.events[:0]
	return ev
}

// readState reconstructs the authoritative TLA+ state directly from the real
// pebblepool partitions via outbox read helpers.
func (h *outboxConformHarness) readState() map[string]any {
	h.t.Helper()

	readSrcPending := func(g string) map[string]any {
		m := make(map[string]any)
		handle := h.srcH[g]
		if handle == nil {
			return m
		}
		intents, err := outbox.PendingIntents(outbox.NewPebbleReader(handle), 0)
		require.NoError(h.t, err)
		for _, intent := range intents {
			m[strconv.FormatUint(uint64(intent.Key.SourceOpID), 10)] = map[string]any{
				"src":    conformSrcPartLabel,
				"dest":   "Dst",
				"anchor": parseAnchorTag(intent.AnchorKey),
				"state":  "Pending",
			}
		}
		return m
	}

	readSrcAcked := func(g string) int {
		handle := h.srcH[g]
		if handle == nil {
			return 0
		}
		ack, err := outbox.SourceAckedThrough(outbox.NewPebbleReader(handle), h.dstPart)
		require.NoError(h.t, err)
		return int(ack)
	}

	readSrcSparse := func(g string) []int {
		handle := h.srcH[g]
		if handle == nil {
			return []int{}
		}
		sp, err := outbox.SourceSparseResolved(outbox.NewPebbleReader(handle), h.dstPart)
		require.NoError(h.t, err)
		out := make([]int, len(sp))
		for i, v := range sp {
			out[i] = int(v)
		}
		return out
	}

	readSrcAnchors := func(g string) map[string]any {
		m := make(map[string]any, h.maxOps)
		handle := h.srcH[g]
		for a := 1; a <= h.maxOps; a++ {
			state := "Absent"
			if handle != nil {
				r := outbox.NewPebbleReader(handle)
				raw, found, err := r.Get(anchorLogicalKey(a))
				require.NoError(h.t, err)
				if found {
					state = string(raw)
				}
			}
			m[strconv.Itoa(a)] = state
		}
		return m
	}

	readSrcAnchorOps := func(g string) map[string]any {
		m := make(map[string]any, h.maxOps)
		handle := h.srcH[g]
		for a := 1; a <= h.maxOps; a++ {
			opVal := 0
			if handle != nil {
				r := outbox.NewPebbleReader(handle)
				opID, found, err := outbox.HasPendingAnchor(r, anchorTag(a))
				require.NoError(h.t, err)
				if found {
					opVal = int(opID)
				}
			}
			m[strconv.Itoa(a)] = opVal
		}
		return m
	}

	readDstRetired := func(g string) int {
		handle := h.dstH[g]
		if handle == nil {
			return 0
		}
		rt, err := outbox.RetiredThrough(outbox.NewPebbleReader(handle), h.srcPart)
		require.NoError(h.t, err)
		return int(rt)
	}

	readDstOutcomes := func(g string) map[string]any {
		m := make(map[string]any)
		handle := h.dstH[g]
		if handle == nil {
			return m
		}
		outs, err := outbox.SparseOutcomes(outbox.NewPebbleReader(handle), h.srcPart)
		require.NoError(h.t, err)
		for opID, out := range outs {
			m[strconv.FormatUint(uint64(opID), 10)] = out.Code.String()
		}
		return m
	}

	applied := make([][]any, 0, len(h.dstAppliedOps))
	appliedOps := make([]int, 0, len(h.dstAppliedOps))
	for op := range h.dstAppliedOps {
		appliedOps = append(appliedOps, op)
	}
	sort.Ints(appliedOps)
	for _, op := range appliedOps {
		applied = append(applied, []any{conformSrcPartLabel, op})
	}

	return map[string]any{
		"srcOwner": map[string]any{
			conformSrcPartLabel: h.srcOwner,
		},
		"dstOwner": h.dstOwner,
		"srcSeq": map[string]any{
			conformSrcPartLabel: map[string]any{
				"S1": int(h.srcSeq["S1"]),
				"S2": int(h.srcSeq["S2"]),
			},
		},
		"dstSeq": map[string]any{
			"D1": int(h.dstSeq["D1"]),
			"D2": int(h.dstSeq["D2"]),
		},
		"srcPending": map[string]any{
			conformSrcPartLabel: map[string]any{
				"S1": readSrcPending("S1"),
				"S2": readSrcPending("S2"),
			},
		},
		"srcAnchorState": map[string]any{
			conformSrcPartLabel: map[string]any{
				"S1": readSrcAnchors("S1"),
				"S2": readSrcAnchors("S2"),
			},
		},
		"srcAnchorOp": map[string]any{
			conformSrcPartLabel: map[string]any{
				"S1": readSrcAnchorOps("S1"),
				"S2": readSrcAnchorOps("S2"),
			},
		},
		"srcAckedThrough": map[string]any{
			conformSrcPartLabel: map[string]any{
				"S1": readSrcAcked("S1"),
				"S2": readSrcAcked("S2"),
			},
		},
		"srcResolvedSparse": map[string]any{
			conformSrcPartLabel: map[string]any{
				"S1": readSrcSparse("S1"),
				"S2": readSrcSparse("S2"),
			},
		},
		"dstRetiredThrough": map[string]any{
			"D1": map[string]any{conformSrcPartLabel: readDstRetired("D1")},
			"D2": map[string]any{conformSrcPartLabel: readDstRetired("D2")},
		},
		"dstOutcomes": map[string]any{
			"D1": map[string]any{conformSrcPartLabel: readDstOutcomes("D1")},
			"D2": map[string]any{conformSrcPartLabel: readDstOutcomes("D2")},
		},
		"dstAppliedOps": applied,
	}
}

func (h *outboxConformHarness) emitStep(action string, params ...any) {
	h.obs = append(h.obs, outboxConformObs{
		Action: action,
		Params: params,
		State:  h.readState(),
	})
}

func (h *outboxConformHarness) srcCommitIntent() (partition.PartitionSeq, int) {
	g := h.srcOwner
	handle := h.srcH[g]
	srcR := outbox.NewPebbleReader(handle)
	a := h.nextAnchor
	h.nextAnchor++
	h.srcSeq[g]++
	opID := partition.PartitionSeq(h.srcSeq[g])

	intent := outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: h.srcPart, SourceOpID: opID},
		DestPartID: h.dstPart,
		Kind:       conformKindAction,
		AnchorKey:  anchorTag(a),
	}
	require.NoError(h.t, handle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := newTracedOverlay(srcR, w, h)
		defer ov.Discard()
		if err := ov.Set(anchorLogicalKey(a), []byte("PendingEnqueue")); err != nil {
			return err
		}
		if err := outbox.ApplyStageIntent(ov, h.srcPart, intent); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: uint64(opID)}, uint64(opID)))

	ev := h.popEvent()
	require.Equal(h.t, outbox.TraceStageIntent, ev.Kind)
	require.Equal(h.t, opID, ev.Key.SourceOpID)
	require.Equal(h.t, opID, ev.OpID)
	require.Equal(h.t, opID, ev.PartSeq)

	h.anchorForOp[opID] = a
	h.opForAnchor[a] = opID
	h.stagedIntents[opID] = intent
	h.emitStep("SrcCommitIntent", conformSrcPartLabel, g, a)
	return opID, a
}

func (h *outboxConformHarness) srcSendDeliver(opID partition.PartitionSeq) {
	h.emitStep("SrcSendDeliver", conformSrcPartLabel, h.srcOwner, int(opID))
}

func (h *outboxConformHarness) dstDeliver(opID partition.PartitionSeq) outbox.DeliveryResult {
	g := h.dstOwner
	handle := h.dstH[g]
	dstR := outbox.NewPebbleReader(handle)
	intent, ok := h.stagedIntents[opID]
	require.True(h.t, ok)

	var res outbox.DeliveryResult
	nextSeq := h.dstSeq[g] + 1
	retired, err := outbox.RetiredThrough(dstR, h.srcPart)
	require.NoError(h.t, err)
	_, hasCached, err := outbox.SparseOutcome(dstR, intent.Key)
	require.NoError(h.t, err)
	isFresh := opID > retired && !hasCached

	applySeq := h.dstSeq[g]
	if isFresh {
		applySeq = nextSeq
	}
	require.NoError(h.t, handle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := newTracedOverlay(dstR, w, h)
		defer ov.Discard()
		var dErr error
		res, dErr = outbox.ApplyDelivery(h.ctx, h.dstPart, partition.PartitionSeq(nextSeq), ov, intent, h.reg)
		if dErr != nil {
			return dErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: applySeq}, applySeq))

	ev := h.popEvent()
	require.Equal(h.t, opID, ev.Key.SourceOpID)
	require.Equal(h.t, opID, ev.OpID)
	require.Equal(h.t, partition.PartitionSeq(nextSeq), ev.PartSeq)
	switch ev.Kind {
	case outbox.TraceDeliveryFresh:
		require.True(h.t, isFresh)
		h.dstSeq[g] = nextSeq
		h.emitStep("DstProcessFresh", g, conformSrcPartLabel, int(opID), ev.Outcome.Code.String())
	case outbox.TraceDeliveryCached:
		require.False(h.t, isFresh)
		h.emitStep("DstReplayCachedOutcome", g, conformSrcPartLabel, int(opID))
	case outbox.TraceDeliveryAlreadyRetired:
		require.False(h.t, isFresh)
		h.emitStep("DstIgnorePostRetireDup", g, conformSrcPartLabel, int(opID))
	default:
		h.t.Fatalf("unexpected delivery trace event %v", ev.Kind)
	}
	return res
}

func (h *outboxConformHarness) srcResolveAccepted(opID partition.PartitionSeq) partition.PartitionSeq {
	g := h.srcOwner
	handle := h.srcH[g]
	srcR := outbox.NewPebbleReader(handle)
	a := h.anchorForOp[opID]
	h.srcSeq[g]++
	seq := h.srcSeq[g]

	var retThrough partition.PartitionSeq
	require.NoError(h.t, handle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := newTracedOverlay(srcR, w, h)
		defer ov.Discard()
		if err := ov.Set(anchorLogicalKey(a), []byte("Committed")); err != nil {
			return err
		}
		var rErr error
		retThrough, rErr = outbox.ApplyResolution(ov, h.srcPart, h.dstPart, outbox.OpKey{SourcePartID: h.srcPart, SourceOpID: opID}, outbox.Accepted())
		if rErr != nil {
			return rErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))

	ev := h.popEvent()
	require.Equal(h.t, outbox.TraceResolution, ev.Kind)
	require.Equal(h.t, opID, ev.Key.SourceOpID)
	require.Equal(h.t, opID, ev.OpID)
	require.Equal(h.t, partition.PartitionSeq(0), ev.PartSeq)
	require.Equal(h.t, retThrough, ev.RetiredThrough)
	h.emitStep("SrcResolveAccepted", conformSrcPartLabel, g, int(opID))
	return retThrough
}

func (h *outboxConformHarness) firstAnchorMutation(a int) partition.PartitionSeq {
	g := h.srcOwner
	handle := h.srcH[g]
	srcR := outbox.NewPebbleReader(handle)
	h.srcSeq[g]++
	seq := h.srcSeq[g]
	opID := h.opForAnchor[a]

	var committed bool
	var retThrough partition.PartitionSeq
	require.NoError(h.t, handle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := newTracedOverlay(srcR, w, h)
		defer ov.Discard()
		var err error
		committed, retThrough, err = outbox.ApplyImplicitCommitResolve(ov, h.srcPart, h.dstPart, outbox.OpKey{SourcePartID: h.srcPart, SourceOpID: opID}, anchorTag(a), outbox.Accepted())
		if err != nil {
			return err
		}
		if committed {
			if err := ov.Set(anchorLogicalKey(a), []byte("Committed")); err != nil {
				return err
			}
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))

	require.True(h.t, committed)
	ev := h.popEvent()
	require.Equal(h.t, outbox.TraceImplicitCommit, ev.Kind)
	require.Equal(h.t, opID, ev.Key.SourceOpID)
	require.Equal(h.t, opID, ev.OpID)
	require.Equal(h.t, partition.PartitionSeq(0), ev.PartSeq)
	require.Equal(h.t, retThrough, ev.RetiredThrough)
	h.emitStep("FirstAnchorMutation", conformSrcPartLabel, g, a)
	return retThrough
}

func (h *outboxConformHarness) issueRacingAbort(a int) {
	h.emitStep("IssueRacingAbort", conformSrcPartLabel, int(h.opForAnchor[a]))
}

func (h *outboxConformHarness) srcAbortPending(opID partition.PartitionSeq) (bool, partition.PartitionSeq) {
	g := h.srcOwner
	handle := h.srcH[g]
	srcR := outbox.NewPebbleReader(handle)
	a := h.anchorForOp[opID]

	// Determine whether opID is still pending so srcSeq advances iff inPending (1:1 with OutboxOutcome.tla).
	intents, err := outbox.PendingIntentsForDest(srcR, h.dstPart, 0)
	require.NoError(h.t, err)
	stillPending := false
	for _, in := range intents {
		if in.Key.SourceOpID == opID {
			stillPending = true
			break
		}
	}
	applySeq := h.srcSeq[g]
	if stillPending {
		applySeq++
	}

	var aborted bool
	var retThrough partition.PartitionSeq
	require.NoError(h.t, handle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := newTracedOverlay(srcR, w, h)
		defer ov.Discard()
		var aErr error
		aborted, retThrough, aErr = outbox.ApplyAbortPending(
			ov,
			h.srcPart,
			h.dstPart,
			outbox.OpKey{SourcePartID: h.srcPart, SourceOpID: opID},
			outbox.Rejected(conformReasonReject),
			func(tx outbox.Txn) error {
				return tx.Set(anchorLogicalKey(a), []byte("Aborted"))
			},
		)
		if aErr != nil {
			return aErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: applySeq}, applySeq))

	if stillPending {
		h.srcSeq[g] = applySeq
	}
	ev := h.popEvent()
	require.Equal(h.t, outbox.TraceAbortPending, ev.Kind)
	require.Equal(h.t, opID, ev.Key.SourceOpID)
	require.Equal(h.t, opID, ev.OpID)
	require.Equal(h.t, partition.PartitionSeq(0), ev.PartSeq)
	require.Equal(h.t, aborted, ev.Aborted)
	require.Equal(h.t, retThrough, ev.RetiredThrough)
	h.emitStep("SrcAbortPending", conformSrcPartLabel, g, int(opID))
	return aborted, retThrough
}

func (h *outboxConformHarness) srcSendRetire() {
	h.emitStep("SrcSendRetire", conformSrcPartLabel, h.srcOwner)
}

func (h *outboxConformHarness) dstApplyRetire(k partition.PartitionSeq) {
	g := h.dstOwner
	handle := h.dstH[g]
	dstR := outbox.NewPebbleReader(handle)
	h.dstSeq[g]++
	seq := h.dstSeq[g]

	require.NoError(h.t, handle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := newTracedOverlay(dstR, w, h)
		defer ov.Discard()
		if err := outbox.ApplyRetire(ov, h.dstPart, h.dstPart, h.srcPart, k); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))

	ev := h.popEvent()
	require.Equal(h.t, outbox.TraceRetire, ev.Kind)
	require.Equal(h.t, k, ev.RetiredThrough)
	h.emitStep("DstApplyRetire", g, conformSrcPartLabel, int(k))
}

func (h *outboxConformHarness) dropReply(_ partition.PartitionSeq, _ string) {
	// DropReply(m) in OutboxOutcome.tla is quantified over state variable replyMsgs,
	// so everystate matches it via Next (omitting "action") while pinning dropsSoFar
	// with -hidden 0 and zero -stutter.
	h.dropsSoFar++
	st := h.readState()
	st["dropsSoFar"] = h.dropsSoFar
	h.obs = append(h.obs, outboxConformObs{State: st})
}

func (h *outboxConformHarness) migrateSrc(from, to string) {
	fromHandle := h.srcH[from]
	require.NotNil(h.t, fromHandle)
	toGroupID := conformSrcGroupS2
	if to == "S1" {
		toGroupID = conformSrcGroupS1
	}

	h.emitStep("SrcStartMigration", conformSrcPartLabel)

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
	meta.OwnershipEpoch++
	_, err = pebblepool.ImportPartition(h.ctx, h.pool.DBForGroup(toGroupID), toGroupID, h.srcPart, meta, pebblepool.NewSliceEntryIterator(entries))
	require.NoError(h.t, err)
	toHandle, err := h.pool.OpenPartition(toGroupID, h.srcPart)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = toHandle.Close() })
	h.srcH[to] = toHandle
	h.emitStep("SrcInstallSnap", conformSrcPartLabel)

	h.emitStep("SrcSendFreezeCmd", conformSrcPartLabel)
	h.emitStep("SrcDeliverFreezeCmd", conformSrcPartLabel)
	h.emitStep("SrcCommitFreeze", conformSrcPartLabel)
	h.emitStep("SrcObserveFreeze", conformSrcPartLabel)
	h.emitStep("SrcVerifyDestDurable", conformSrcPartLabel)

	h.srcOwner = to
	h.emitStep("SrcPublishOwner", conformSrcPartLabel)

	h.srcSeq[to] = h.srcSeq[from]
	h.emitStep("SrcActivateDest", conformSrcPartLabel)
	h.emitStep("SrcAckActivated", conformSrcPartLabel)

	require.NoError(h.t, fromHandle.HideAndScheduleReclaim(h.ctx))
	require.NoError(h.t, fromHandle.Close())
	delete(h.srcH, from)
	h.srcSeq[from] = 0
	h.emitStep("SrcReclaimSource", conformSrcPartLabel)
}

func (h *outboxConformHarness) migrateDst(from, to string) {
	fromHandle := h.dstH[from]
	require.NotNil(h.t, fromHandle)
	toGroupID := conformDstGroupD2
	if to == "D1" {
		toGroupID = conformDstGroupD1
	}

	h.emitStep("DstStartMigration")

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
	meta.OwnershipEpoch++
	_, err = pebblepool.ImportPartition(h.ctx, h.pool.DBForGroup(toGroupID), toGroupID, h.dstPart, meta, pebblepool.NewSliceEntryIterator(entries))
	require.NoError(h.t, err)
	toHandle, err := h.pool.OpenPartition(toGroupID, h.dstPart)
	require.NoError(h.t, err)
	h.t.Cleanup(func() { _ = toHandle.Close() })
	h.dstH[to] = toHandle
	h.emitStep("DstInstallSnap")

	h.emitStep("DstSendFreezeCmd")
	h.emitStep("DstDeliverFreezeCmd")
	h.emitStep("DstCommitFreeze")
	h.emitStep("DstObserveFreeze")
	h.emitStep("DstVerifyDestDurable")

	h.dstOwner = to
	h.emitStep("DstPublishOwner")

	h.dstSeq[to] = h.dstSeq[from]
	h.emitStep("DstActivateDest")
	h.emitStep("DstAckActivated")

	require.NoError(h.t, fromHandle.HideAndScheduleReclaim(h.ctx))
	require.NoError(h.t, fromHandle.Close())
	delete(h.dstH, from)
	h.dstSeq[from] = 0
	h.emitStep("DstReclaimSource")
}

func (h *outboxConformHarness) done() {
	h.emitStep("Done")
}

// TestOutboxConform validates code-emitted outbox execution traces backed by
// real pebblepool partitions directly against cluster/spec/OutboxOutcome.tla
// using `everystate conform -hidden 0` (zero hidden steps, zero -stutter).
func TestOutboxConform(t *testing.T) {
	everystateBin := findOutboxEverystate(t)

	t.Run("happy_path", func(t *testing.T) {
		h := newOutboxConformHarness(t, 2)
		op1, _ := h.srcCommitIntent()
		h.srcSendDeliver(op1)
		res := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryApplied, res.Status)
		require.Equal(t, outbox.OutcomeAccepted, res.Outcome.Code)
		ret := h.srcResolveAccepted(op1)
		require.Equal(t, op1, ret)
		h.srcSendRetire()
		h.dstApplyRetire(ret)
		h.done()
		requireOutboxConform(t, everystateBin, "happy_path", "OutboxOutcome.cfg", h.obs)
	})

	t.Run("implicit_commit_and_racing_abort", func(t *testing.T) {
		h := newOutboxConformHarness(t, 2)
		op1, a1 := h.srcCommitIntent()
		h.srcSendDeliver(op1)
		res := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryApplied, res.Status)
		require.Equal(t, outbox.OutcomeAccepted, res.Outcome.Code)

		ret := h.firstAnchorMutation(a1)
		require.Equal(t, op1, ret)

		h.issueRacingAbort(a1)
		aborted, retAfter := h.srcAbortPending(op1)
		require.False(t, aborted, "late abort after implicit commit must not abort anchor")
		require.Equal(t, op1, retAfter)

		h.srcSendRetire()
		h.dstApplyRetire(ret)
		h.done()
		requireOutboxConform(t, everystateBin, "implicit_commit_and_racing_abort", "OutboxOutcome.cfg", h.obs)
	})

	t.Run("rejection_and_guarded_abort", func(t *testing.T) {
		h := newOutboxConformHarness(t, 2)
		op1, _ := h.srcCommitIntent()
		h.rejectOps[op1] = true
		h.srcSendDeliver(op1)
		res := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryApplied, res.Status)
		require.Equal(t, outbox.OutcomeRejected, res.Outcome.Code)

		_, leaked, err := outbox.NewPebbleReader(h.dstH[h.dstOwner]).Get(dstEffectKey(op1))
		require.NoError(t, err)
		require.False(t, leaked)

		aborted, ret := h.srcAbortPending(op1)
		require.True(t, aborted)
		require.Equal(t, op1, ret)
		h.srcSendRetire()
		h.dstApplyRetire(ret)
		h.done()
		requireOutboxConform(t, everystateBin, "rejection_and_guarded_abort", "OutboxOutcome.cfg", h.obs)
	})

	t.Run("lost_reply_out_of_order_and_post_retire_dup", func(t *testing.T) {
		h := newOutboxConformHarness(t, 2)
		op1, _ := h.srcCommitIntent()
		op2, _ := h.srcCommitIntent()

		h.srcSendDeliver(op2)
		res2 := h.dstDeliver(op2)
		require.Equal(t, outbox.DeliveryApplied, res2.Status)
		ret2 := h.srcResolveAccepted(op2)
		require.Equal(t, partition.PartitionSeq(0), ret2)

		h.srcSendDeliver(op1)
		res1 := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryApplied, res1.Status)
		require.Equal(t, 1, h.appliedCount[op1])
		h.dropReply(op1, "Accepted")
		h.srcSendDeliver(op1)
		res1Dup := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryCachedOutcome, res1Dup.Status)
		require.Equal(t, 1, h.appliedCount[op1], "cached replay must not re-invoke handler")

		ret1 := h.srcResolveAccepted(op1)
		require.Equal(t, op2, ret1)
		h.srcSendRetire()
		h.dstApplyRetire(ret1)

		res1Late := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryAlreadyRetired, res1Late.Status)
		require.Equal(t, 1, h.appliedCount[op1])

		h.done()
		requireOutboxConform(t, everystateBin, "lost_reply_out_of_order_and_post_retire_dup", "OutboxOutcome.cfg", h.obs)
	})

	t.Run("live_migration_src_and_dst_pebblepool", func(t *testing.T) {
		h := newOutboxConformHarness(t, 1)
		op1, _ := h.srcCommitIntent()

		h.migrateSrc("S1", "S2")

		h.srcSendDeliver(op1)
		res1 := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryApplied, res1.Status)
		require.Equal(t, 1, h.appliedCount[op1])
		h.dropReply(op1, "Accepted")

		h.migrateDst("D1", "D2")

		h.srcSendDeliver(op1)
		res1Cached := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryCachedOutcome, res1Cached.Status)
		require.Equal(t, 1, h.appliedCount[op1])

		ret := h.srcResolveAccepted(op1)
		require.Equal(t, op1, ret)
		h.srcSendRetire()
		h.dstApplyRetire(ret)

		resLate := h.dstDeliver(op1)
		require.Equal(t, outbox.DeliveryAlreadyRetired, resLate.Status)
		require.Equal(t, 1, h.appliedCount[op1])

		h.done()
		requireOutboxConform(t, everystateBin, "live_migration_src_and_dst_pebblepool", "OutboxOutcome_ConcurrentMoves.cfg", h.obs)
	})

	t.Run("negative_controls", func(t *testing.T) {
		t.Run("premature_retire_rejected", func(t *testing.T) {
			h := newOutboxConformHarness(t, 2)
			op1, _ := h.srcCommitIntent()
			h.srcSendDeliver(op1)
			_ = h.dstDeliver(op1)
			badObs := append([]outboxConformObs(nil), h.obs...)
			badState := h.readState()
			badState["dstSeq"] = map[string]any{"D1": 2, "D2": 0}
			badState["dstRetiredThrough"] = map[string]any{
				"D1": map[string]any{conformSrcPartLabel: 1},
				"D2": map[string]any{conformSrcPartLabel: 0},
			}
			badState["dstOutcomes"] = map[string]any{
				"D1": map[string]any{conformSrcPartLabel: map[string]any{}},
				"D2": map[string]any{conformSrcPartLabel: map[string]any{}},
			}
			badObs = append(badObs, outboxConformObs{
				Action: "DstApplyRetire",
				Params: []any{"D1", conformSrcPartLabel, 1},
				State:  badState,
			})
			p := writeOutboxConformTrace(t, "neg_premature_retire", badObs)
			out, err := runOutboxConform(t, everystateBin, "OutboxOutcome.cfg", p)
			require.Error(t, err, "expected everystate conform -hidden 0 to reject premature retire, got:\n%s", out)
		})

		t.Run("double_delivery_post_retire_rejected", func(t *testing.T) {
			h := newOutboxConformHarness(t, 2)
			op1, _ := h.srcCommitIntent()
			h.srcSendDeliver(op1)
			_ = h.dstDeliver(op1)
			ret := h.srcResolveAccepted(op1)
			h.srcSendRetire()
			h.dstApplyRetire(ret)

			badObs := append([]outboxConformObs(nil), h.obs...)
			badState := h.readState()
			badState["dstSeq"] = map[string]any{"D1": 3, "D2": 0}
			badState["dstOutcomes"] = map[string]any{
				"D1": map[string]any{conformSrcPartLabel: map[string]any{"1": "Accepted"}},
				"D2": map[string]any{conformSrcPartLabel: map[string]any{}},
			}
			badObs = append(badObs, outboxConformObs{
				Action: "DstProcessFresh",
				Params: []any{"D1", conformSrcPartLabel, 1, "Accepted"},
				State:  badState,
			})
			p := writeOutboxConformTrace(t, "neg_double_delivery_post_retire", badObs)
			out, err := runOutboxConform(t, everystateBin, "OutboxOutcome.cfg", p)
			require.Error(t, err, "expected everystate conform -hidden 0 to reject double delivery post-retire, got:\n%s", out)
		})

		t.Run("unchecked_abort_after_commit_rejected", func(t *testing.T) {
			h := newOutboxConformHarness(t, 2)
			op1, a1 := h.srcCommitIntent()
			h.srcSendDeliver(op1)
			_ = h.dstDeliver(op1)
			_ = h.firstAnchorMutation(a1)
			h.issueRacingAbort(a1)

			badObs := append([]outboxConformObs(nil), h.obs...)
			badState := h.readState()
			badState["srcAnchorState"] = map[string]any{
				conformSrcPartLabel: map[string]any{
					"S1": map[string]any{"1": "Aborted", "2": "Absent"},
					"S2": map[string]any{"1": "Absent", "2": "Absent"},
				},
			}
			badState["abortedAfterCommit"] = true
			badObs = append(badObs, outboxConformObs{
				Action: "SrcAbortPending",
				Params: []any{conformSrcPartLabel, "S1", 1},
				State:  badState,
			})
			p := writeOutboxConformTrace(t, "neg_unchecked_abort_after_commit", badObs)
			out, err := runOutboxConform(t, everystateBin, "OutboxOutcome.cfg", p)
			require.Error(t, err, "expected everystate conform -hidden 0 to reject unchecked abort after implicit commit, got:\n%s", out)
		})
	})
}

type everystateSpyTB struct {
	testing.TB
	fatalMsg string
	skipMsg  string
}

func (s *everystateSpyTB) Helper() {}
func (s *everystateSpyTB) Fatalf(format string, args ...any) {
	s.fatalMsg = fmt.Sprintf(format, args...)
}
func (s *everystateSpyTB) Skipf(format string, args ...any) {
	s.skipMsg = fmt.Sprintf(format, args...)
}

func TestRequireEverystateFailsWhenBinaryMissing(t *testing.T) {
	t.Parallel()
	missingLook := func(string) (string, error) { return "", os.ErrNotExist }
	missingStat := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }

	spyReq := &everystateSpyTB{TB: t}
	lookupOutboxEverystateWith(spyReq, missingLook, missingStat, func(k string) string {
		if k == "REQUIRE_EVERYSTATE" {
			return "1"
		}
		return ""
	})
	require.NotEmpty(t, spyReq.fatalMsg, "REQUIRE_EVERYSTATE=1 must fail (not skip) when everystate is missing")
	require.Empty(t, spyReq.skipMsg)

	spyLocal := &everystateSpyTB{TB: t}
	lookupOutboxEverystateWith(spyLocal, missingLook, missingStat, func(string) string { return "" })
	require.Empty(t, spyLocal.fatalMsg)
	require.NotEmpty(t, spyLocal.skipMsg)
}

func TestOutboxConformTraceHelperSmoke(t *testing.T) {
	t.Parallel()
	require.Equal(t, "1", string(anchorTag(1)))
	require.Equal(t, 1, parseAnchorTag(anchorTag(1)))
	require.Equal(t, fmt.Sprintf("%d", 2), string(anchorTag(2)))
}
