package shard

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type conformObs struct {
	Action string         `json:"action,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

// runtimeBundledSteps maps 1-based JSONL trace line numbers to the exact
// hidden TLA+ actions permitted immediately before that line. Every trace line
// NOT listed in the map must have 0 hidden states before it.
type runtimeBundledSteps map[int][]string

type traceBarrierHook struct {
	onMutation func()
}

func (h traceBarrierHook) OnMutation(context.Context, wal.Record) error {
	if h.onMutation != nil {
		h.onMutation()
	}
	return nil
}

func findShardEverystate(t testing.TB) string {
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

func shardSpecDir(t testing.TB) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "spec")
}

func writeConformTrace(t testing.TB, name string, obs []conformObs) string {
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

func maxRuntimeBundledHidden(b runtimeBundledSteps) int {
	m := 0
	for _, acts := range b {
		if len(acts) > m {
			m = len(acts)
		}
	}
	return m
}

func sortedRuntimeBundledLines(b runtimeBundledSteps) []int {
	lines := make([]int, 0, len(b))
	for l := range b {
		lines = append(lines, l)
	}
	sort.Ints(lines)
	return lines
}

var (
	reRuntimeBehaviorStateAction = regexp.MustCompile(`^State\s+(\d+):\s+<([A-Za-z0-9_]+)`)
	reRuntimeBehaviorTraceMap    = regexp.MustCompile(`(\d+):\s+(line\s+(\d+)|not in the trace)`)
)

// checkRuntimeBundledHiddenSteps parses `everystate conform -behavior` output
// and verifies that:
//   - EVERY trace line NOT listed in bundled had 0 hidden states before it.
//   - EVERY trace line listed in bundled had <= len(bundled[line]) hidden
//     states before it, and every hidden state's action was in bundled[line].
func checkRuntimeBundledHiddenSteps(name, out string, bundled runtimeBundledSteps) error {
	stateActions := make(map[int]string)
	var mappingLine string
	for _, line := range strings.Split(out, "\n") {
		if m := reRuntimeBehaviorStateAction.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			n, _ := strconv.Atoi(m[1])
			stateActions[n] = m[2]
		}
		if strings.HasPrefix(strings.TrimSpace(line), "(State: trace line)") {
			mappingLine = line
		}
	}
	if mappingLine == "" {
		return fmt.Errorf("%s: everystate -behavior output missing (State: trace line) summary:\n%s", name, out)
	}

	matches := reRuntimeBehaviorTraceMap.FindAllStringSubmatch(mappingLine, -1)
	if len(matches) == 0 {
		return fmt.Errorf("%s: failed to parse (State: trace line): %s", name, mappingLine)
	}

	var pendingHidden []string
	seenLines := make(map[int]bool)

	for _, m := range matches {
		stateNum, _ := strconv.Atoi(m[1])
		if m[2] == "not in the trace" {
			act := stateActions[stateNum]
			if act == "" {
				return fmt.Errorf("%s: missing action name for hidden State %d", name, stateNum)
			}
			pendingHidden = append(pendingHidden, act)
			continue
		}
		traceLine, _ := strconv.Atoi(m[3])
		seenLines[traceLine] = true
		allowed := bundled[traceLine]
		if len(pendingHidden) > 0 {
			if len(allowed) == 0 {
				return fmt.Errorf("%s: unapproved hidden steps %v occurred before trace line %d (only lines %v may bundle hidden steps)",
					name, pendingHidden, traceLine, sortedRuntimeBundledLines(bundled))
			}
			if len(pendingHidden) > len(allowed) {
				return fmt.Errorf("%s: trace line %d used %d hidden steps %v, exceeding declared bundle %v",
					name, traceLine, len(pendingHidden), pendingHidden, allowed)
			}
			allowedSet := make(map[string]bool, len(allowed))
			for _, a := range allowed {
				allowedSet[a] = true
			}
			for _, act := range pendingHidden {
				if !allowedSet[act] {
					return fmt.Errorf("%s: trace line %d used unexpected hidden action %q (allowed: %v)",
						name, traceLine, act, allowed)
				}
			}
			pendingHidden = nil
		}
	}
	if len(pendingHidden) > 0 {
		return fmt.Errorf("%s: trailing unmapped hidden states %v", name, pendingHidden)
	}
	for line := range bundled {
		if !seenLines[line] {
			return fmt.Errorf("%s: declared bundled line %d was not present in trace", name, line)
		}
	}
	return nil
}

func verifyRuntimeBundledHiddenSteps(t testing.TB, name, out string, bundled runtimeBundledSteps) {
	t.Helper()
	require.NoError(t, checkRuntimeBundledHiddenSteps(name, out, bundled))
}

func runShardConform(t testing.TB, everystateBin, tlaFile, cfgFile, tracePath string, hidden int, withBehavior bool) (string, error) {
	t.Helper()
	specDir := shardSpecDir(t)
	args := []string{"conform"}
	if withBehavior {
		args = append(args, "-behavior")
	}
	args = append(args,
		"-limit", "250000",
		"-hidden", strconv.Itoa(hidden),
		"-config", filepath.Join(specDir, cfgFile),
		"-trace", tracePath,
		filepath.Join(specDir, tlaFile),
	)
	cmd := exec.Command(everystateBin, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireShardConform(t testing.TB, everystateBin, name, tlaFile, cfgFile string, obs []conformObs, bundled runtimeBundledSteps) {
	t.Helper()
	tracePath := writeConformTrace(t, name, obs)
	maxHidden := maxRuntimeBundledHidden(bundled)
	out, err := runShardConform(t, everystateBin, tlaFile, cfgFile, tracePath, maxHidden, maxHidden > 0)
	if err != nil {
		raw, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform failed for %s (%v):\n%s\ntrace:\n%s", name, err, out, string(raw))
	}
	if maxHidden > 0 {
		verifyRuntimeBundledHiddenSteps(t, name, out, bundled)
	}
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("%s (%d real TraceSink obs, maxHidden=%d, bundledLines=%v): %s",
		name, len(obs), maxHidden, sortedRuntimeBundledLines(bundled), summary)
}

type recordedTrace struct {
	ev            TraceEvent
	fenced        bool
	replicaOnly   bool
	needsCatchup  bool
	stageGen      uint64
	resetGen      uint64
	term          uint64
	reclaimFloor  uint64
	unhealthy     bool
	closed        bool
	partialLSN    uint64
	stagedCount   int
	hasMarker     bool
	walRegistered bool
}

type liveTraceCollector struct {
	mu      sync.Mutex
	rt      *Runtime
	eng     *mapEngine
	records []recordedTrace
}

func (c *liveTraceCollector) sink() TraceSink {
	return func(ev TraceEvent) {
		c.mu.Lock()
		defer c.mu.Unlock()
		rec := recordedTrace{
			ev:            ev,
			walRegistered: ev.Watermarks.WALRegistered,
		}
		if c.rt != nil {
			rec.fenced = c.rt.Fenced()
			rec.replicaOnly = c.rt.ReplicaOnly()
			rec.needsCatchup = c.rt.NeedsCatchup()
			rec.stageGen = c.rt.StageGen()
			rec.resetGen = c.rt.ResetGen()
			rec.term = c.rt.Term()
			// Read the raw unmasked reclaimFloor directly (and combine with WALCoord
			// floor if registered/non-zero) so a bug leaving reclaimFloor stale after
			// ForgetShard (e.g. F=99) is never masked by Watermarks()'s !registered gate.
			f := c.rt.reclaimFloor.Load()
			if c.rt.walCoord != nil {
				if cf, _ := c.rt.walCoord.EffectiveSafeLSN(c.rt.shardID); cf > f {
					f = cf
				}
			}
			rec.reclaimFloor = f
			rec.unhealthy = c.rt.UnhealthyError() != nil
			rec.closed = c.rt.Closed()
		}
		if c.eng != nil {
			rec.partialLSN = c.eng.PartialApplyLSN()
			rec.stagedCount = c.eng.StagedCount()
			rec.hasMarker, _ = c.eng.HasInstallMarker()
		}
		c.records = append(c.records, rec)
	}
}

func (c *liveTraceCollector) snapshot() []recordedTrace {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]recordedTrace, len(c.records))
	copy(out, c.records)
	return out
}

func makeStagedBoolArray(applied, staged uint64, bound int) []bool {
	out := make([]bool, bound)
	for i := 1; i <= bound; i++ {
		if uint64(i) > applied && uint64(i) <= staged {
			out[i-1] = true
		}
	}
	return out
}

func shardCommitStateFromRT(role string, rt *Runtime) map[string]any {
	wm := rt.Watermarks()
	fenceState := "open"
	if rt.Fenced() {
		fenceState = "fenced"
	}
	return map[string]any{
		"role":            role,
		"term":            rt.Term(),
		"fenced":          rt.Fenced(),
		"fenceState":      fenceState,
		"replicaOnly":     rt.ReplicaOnly(),
		"needsCatchup":    rt.NeedsCatchup(),
		"walRegistered":   wm.WALRegistered,
		"stageGen":        rt.StageGen(),
		"resetGen":        rt.ResetGen(),
		"inFlightStagers": 0,
		"D":               wm.D,
		"C":               wm.C,
		"A":               wm.A,
		"P":               wm.P,
		"K":               wm.K,
		"R":               wm.R,
		"F":               rt.reclaimFloor.Load(),
		"staged":          makeStagedBoolArray(wm.A, wm.S, 8),
	}
}

func shardCommitStateFromRec(role string, r recordedTrace) map[string]any {
	wm := r.ev.Watermarks
	fenceState := "open"
	if r.fenced {
		fenceState = "fenced"
	}
	return map[string]any{
		"role":            role,
		"term":            r.term,
		"fenced":          r.fenced,
		"fenceState":      fenceState,
		"replicaOnly":     r.replicaOnly,
		"needsCatchup":    r.needsCatchup,
		"walRegistered":   wm.WALRegistered,
		"stageGen":        r.stageGen,
		"resetGen":        r.resetGen,
		"inFlightStagers": 0,
		"D":               wm.D,
		"C":               wm.C,
		"A":               wm.A,
		"P":               wm.P,
		"K":               wm.K,
		"R":               wm.R,
		"F":               r.reclaimFloor,
		"staged":          makeStagedBoolArray(wm.A, wm.S, 8),
	}
}

// TestShardRuntimeTraceConform hooks shard.Runtime's real TraceSink on live
// Runtime + mapEngine executions (zero fabricated events) and verifies every
// recorded trace with strict `everystate conform -behavior` (no -stutter,
// explicit per-line bundled hidden-step allowlists) against
// ShardCommit_Conformance.cfg, ShardApply_Conformance.cfg, and
// ShardInstall_Conformance.cfg, plus negative controls proving mutated traces
// are rejected.
func TestShardRuntimeTraceConform(t *testing.T) {
	everystateBin := findShardEverystate(t)

	// 1a. ShardCommit_Conformance.cfg: real primary commit/apply/persist/fence/truncate/barrier/escalate.
	// Includes "F" in EVERY observation so ForgetShard leaving stale F (e.g. 99) is caught.
	t.Run("ShardCommit_PrimaryAndTruncateAndEscalate", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1001))
		engFS := sim.NewSimFS(sim.NewRand(1002))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

		collector := &liveTraceCollector{eng: eng}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  100,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Term:                     1,
		})
		require.NoError(t, err)
		defer rt.Close()
		collector.rt = rt
		rt.SetTraceSink(collector.sink())

		obs := []conformObs{{State: shardCommitStateFromRT("primary", rt)}}
		bundled := runtimeBundledSteps{}

		// LSN 1: stage -> local fsync (inside Finish) -> publish commit -> apply -> ack -> persist.
		fsyncDone := make(chan struct{})
		applyDone := make(chan struct{})
		rt.SetReplicationHook(traceBarrierHook{
			onMutation: func() {
				close(fsyncDone)
				<-applyDone
			},
		})
		st1, err := eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		fin1 := make(chan error, 1)
		go func() {
			fin1 <- rt.Finish(context.Background(), st1)
		}()
		<-fsyncDone
		rt.AdvanceCommit(1)
		require.NoError(t, rt.DrainApply(context.Background()))
		close(applyDone)
		require.NoError(t, <-fin1)
		rt.SetReplicationHook(nil)
		require.NoError(t, rt.PersistCommit(1))

		// LSN 2: stage uncommitted -> fence -> truncate back to anchor 1 in term 2.
		st2, err := eng.StageOnly(rt, mapOp{Key: "k2", Val: "v2"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st2.Append))
		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		require.NoError(t, rt.Truncate(2, 1, st1.Record.PrefixHash))

		// Unfence primary in term 2, append term barrier in term 3, then fence and release WAL floor.
		require.NoError(t, rt.Unfence(2))
		_, err = rt.AppendTermBarrier(3)
		require.NoError(t, err)
		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		escalated, err := rt.EscalateStuckFenced()
		require.NoError(t, err)
		require.True(t, escalated)

		recs := collector.snapshot()
		require.NotEmpty(t, recs)

		for _, r := range recs {
			action := r.ev.Action
			var hidden []string
			switch action {
			case "PrimaryFinishStage":
				hidden = []string{"PrimaryStartStage"}
			case "PrimaryLocalFsync":
				// Peer replication hook runs after local fsync, so peerDurable is still 0 here.
				// Pinning peerDurable=0 prevents everystate from shifting PrimaryPeerDurableAck early.
				st := shardCommitStateFromRec("primary", r)
				st["peerDurable"] = 0
				obs = append(obs, conformObs{Action: action, State: st})
				continue
			case "PrimaryPublishStoreCommit":
				hidden = []string{"PrimaryPeerDurableAck", "PrimaryDecideQuorumCommit"}
			case "ApplyCompleteHead":
				action = "EnvApply"
				// AdvanceCommit calls broadcastCommitWaiters() right after PrimaryPublishStoreCommit,
				// before DrainApply runs.
				hidden = []string{"PrimaryWakeCommitWaiters"}
			case "PrimaryAckWrite":
			case "PersistCommit":
			case "CompleteFence":
				hidden = []string{"StartFence"}
			case "FinishTruncate":
				hidden = []string{"StartTruncate"}
			case "UnfencePrimary":
			case "AppendTermBarrier":
				hidden = []string{"FlushForBarrier"}
			case "ReleaseFloorForgetShard":
				action = "EnvReleaseWALFloor"
			case "ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup":
				// N9 marker/latch steps are modeled in ShardInstall; ShardCommit abstracts N9 as EnvReleaseWALFloor.
				continue
			default:
				t.Fatalf("unexpected TraceSink action in ShardCommit primary trace: %q", action)
			}
			obs = append(obs, conformObs{
				Action: action,
				State:  shardCommitStateFromRec("primary", r),
			})
			if len(hidden) > 0 {
				bundled[len(obs)] = hidden
			}
		}
		require.GreaterOrEqual(t, len(obs), 12)
		requireShardConform(t, everystateBin, "shard_commit_primary", "ShardCommit.tla", "ShardCommit_Conformance.cfg", obs, bundled)

		// Negative control 1: mutating C > D MUST fail everystate conform.
		badObs := append([]conformObs(nil), obs...)
		badState := make(map[string]any, len(badObs[1].State))
		for k, v := range badObs[1].State {
			badState[k] = v
		}
		badState["C"] = 99
		badObs[1].State = badState
		badPath := writeConformTrace(t, "shard_commit_bad_c_gt_d", badObs)
		out, cErr := runShardConform(t, everystateBin, "ShardCommit.tla", "ShardCommit_Conformance.cfg", badPath, maxRuntimeBundledHidden(bundled), true)
		require.Error(t, cErr, "expected everystate conform to reject C > D trace, got:\n%s", out)

		// Negative control 2: mutating F = 99 on EnvReleaseWALFloor MUST fail everystate conform.
		badFObs := append([]conformObs(nil), obs...)
		last := len(badFObs) - 1
		require.Equal(t, "EnvReleaseWALFloor", badFObs[last].Action)
		badFState := make(map[string]any, len(badFObs[last].State))
		for k, v := range badFObs[last].State {
			badFState[k] = v
		}
		badFState["F"] = 99
		badFObs[last].State = badFState
		badFPath := writeConformTrace(t, "shard_commit_bad_forget_f", badFObs)
		out, cErr = runShardConform(t, everystateBin, "ShardCommit.tla", "ShardCommit_Conformance.cfg", badFPath, maxRuntimeBundledHidden(bundled), true)
		require.Error(t, cErr, "expected everystate conform to reject F=99 after ForgetShard, got:\n%s", out)
	})

	// 1b. ShardCommit_Conformance.cfg: real FOLLOWER trace exercising AppendReplicated,
	// FollowerBudgetReject, and AdvanceCommit capped strictly at DurableLSN (never > D).
	t.Run("ShardCommit_FollowerAppendAndAdvanceCommit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1011))
		engFS := sim.NewSimFS(sim.NewRand(1012))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)

		p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
		p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})

		// Produce real prefix hashes from a primary WAL.
		pWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(1013)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer pWAL.Close()
		sa1, err := pWAL.AppendStagedSync(wal.Record{Type: wal.RecKVOp, ShardID: 105, Term: 1, Payload: p1}, true)
		require.NoError(t, err)
		require.NoError(t, pWAL.WaitDurable(sa1))
		sa2, err := pWAL.AppendStagedSync(wal.Record{Type: wal.RecKVOp, ShardID: 105, Term: 1, Payload: p2}, true)
		require.NoError(t, err)
		require.NoError(t, pWAL.WaitDurable(sa2))
		rec1 := wal.Record{Type: wal.RecKVOp, ShardID: 105, Term: 1, LSN: sa1.LSN, PrefixHash: sa1.PrefixHash, Payload: p1}
		rec2 := wal.Record{Type: wal.RecKVOp, ShardID: 105, Term: 1, LSN: sa2.LSN, PrefixHash: sa2.PrefixHash, Payload: p2}

		eng := newMapEngine(mapEngineConfig{
			FS:          engFS,
			Mode:        VisibilityApplied,
			BudgetBytes: int64(len(p1) + 4),
		})
		collector := &liveTraceCollector{eng: eng}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  105,
			RecordType:               wal.RecKVOp,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			StartFenced:              true,
			DisableBackgroundApplier: true,
			Term:                     1,
		})
		require.NoError(t, err)
		defer rt.Close()
		require.NoError(t, rt.UnfenceFollower(1))
		collector.rt = rt
		rt.SetTraceSink(collector.sink())

		obs := []conformObs{{State: shardCommitStateFromRT("follower", rt)}}
		bundled := runtimeBundledSteps{}

		// Replicate LSN 1 (durably fsyncs to D=1, leaves C=0).
		require.NoError(t, rt.AppendReplicated([]wal.Record{rec1}))

		// Exceed budget on rec2 -> typed OverloadError (WAL & C untouched).
		budgetErr := rt.AppendReplicated([]wal.Record{rec2})
		_, isOL := IsOverload(budgetErr)
		require.True(t, isOL)

		// Ask AdvanceCommit for LSN 2 (> D=1): runtime MUST cap C strictly at D=1!
		// If AdvanceCommit failed to cap at D (Drift7), C=2 > D=1 would be emitted
		// and rejected by everystate conform.
		rt.AdvanceCommit(2)
		require.NoError(t, rt.DrainApply(context.Background()))
		require.NoError(t, rt.PersistCommit(1))

		// Now budget is free; replicate LSN 2 and advance commit (capped at D=2).
		require.NoError(t, rt.AppendReplicated([]wal.Record{rec2}))
		rt.AdvanceCommit(99)
		require.NoError(t, rt.DrainApply(context.Background()))

		recs := collector.snapshot()
		require.NotEmpty(t, recs)

		for _, r := range recs {
			action := r.ev.Action
			var hidden []string
			switch action {
			case "FollowerAppendReplicated":
				// AppendReplicated performs WAL append + local fsync atomically.
				action = "FollowerFsync"
				hidden = []string{"FollowerAppendReplicated"}
			case "FollowerBudgetReject":
				// Runtime's AppendReplicated budget reject does not advance C; Follower
				// follows up with AdvanceCommit(verifiedLimit) on the next step.
				continue
			case "FollowerAdvanceCommit":
				hidden = []string{"LeaderCommitAdvance"}
			case "ApplyCompleteHead":
				action = "EnvApply"
			case "PersistCommit":
			default:
				t.Fatalf("unexpected TraceSink action in ShardCommit follower trace: %q", action)
			}
			obs = append(obs, conformObs{
				Action: action,
				State:  shardCommitStateFromRec("follower", r),
			})
			if len(hidden) > 0 {
				bundled[len(obs)] = hidden
			}
		}
		require.GreaterOrEqual(t, len(obs), 7)
		requireShardConform(t, everystateBin, "shard_commit_follower", "ShardCommit.tla", "ShardCommit_Conformance.cfg", obs, bundled)

		// Also verify non-buffered primary AdvanceCommit(1) when S=1, D=0 leaves C=0
		// (catches Drift7 variant that caps at StagedLSN instead of DurableLSN).
		walFS2 := sim.NewSimFS(sim.NewRand(1014))
		w2, err := wal.Open(walFS2, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w2.Close()
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		eng2 := newMapEngine(mapEngineConfig{FS: sim.NewSimFS(sim.NewRand(1015)), Mode: VisibilityApplied})
		col2 := &liveTraceCollector{eng: eng2}
		rt2, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  106,
			RecordType:               wal.RecKVOp,
			Engine:                   eng2,
			WAL:                      w2,
			WALCoord:                 coord2,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Term:                     1,
		})
		require.NoError(t, err)
		defer rt2.Close()
		col2.rt = rt2
		rt2.SetTraceSink(col2.sink())
		w2.SetWALDelay(5 * time.Second)
		coord2.SetShardAutoSync(106, false)

		obs2 := []conformObs{{State: shardCommitStateFromRT("primary", rt2)}}
		bundled2 := runtimeBundledSteps{}
		stUnflushed, err := eng2.StageOnly(rt2, mapOp{Key: "x", Val: "y"})
		require.NoError(t, err)
		// Attempt AdvanceCommit while D=0 < S=1. Must NOT advance C above D!
		rt2.AdvanceCommit(stUnflushed.ID.LSN)
		for _, r := range col2.snapshot() {
			action := r.ev.Action
			var hidden []string
			switch action {
			case "PrimaryFinishStage":
				hidden = []string{"PrimaryStartStage"}
			case "PrimaryPublishStoreCommit":
				// Would only be emitted if AdvanceCommit illegally advanced C > D!
				hidden = []string{"PrimaryPeerDurableAck", "PrimaryDecideQuorumCommit"}
			default:
				t.Fatalf("unexpected action in delayed-WAL primary trace: %q", action)
			}
			obs2 = append(obs2, conformObs{
				Action: action,
				State:  shardCommitStateFromRec("primary", r),
			})
			if len(hidden) > 0 {
				bundled2[len(obs2)] = hidden
			}
		}
		requireShardConform(t, everystateBin, "shard_commit_no_commit_above_d", "ShardCommit.tla", "ShardCommit_Conformance.cfg", obs2, bundled2)
	})

	// 1d. ShardCommit_Conformance.cfg: two-phase staged follower replication
	// (StageReplicated -> coalesced WaitReplicatedDurable -> reverse-order
	// CompleteReplicatedWithCommit + fenced-before-complete) with ZERO hidden
	// steps for FollowerAppendReplicated and FollowerFsync.
	t.Run("ShardCommit_FollowerStagedPipelinedReverseCompleteAndFence", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1016))
		engFS := sim.NewSimFS(sim.NewRand(1017))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{
			FS:   engFS,
			Mode: VisibilityApplied,
		})

		collector := &liveTraceCollector{eng: eng}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  107,
			RecordType:               wal.RecKVOp,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			StartFenced:              true,
			Term:                     1,
		})
		require.NoError(t, err)
		defer rt.Close()
		require.NoError(t, rt.UnfenceFollower(1))
		collector.rt = rt
		rt.SetTraceSink(collector.sink())

		obs := []conformObs{{State: shardCommitStateFromRT("follower", rt)}}
		bundled := runtimeBundledSteps{}

		p1 := encodeMapOps(mapOp{Key: "s1", Val: "v1"})
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, p1)
		rec1 := wal.Record{Type: wal.RecKVOp, ShardID: 107, Term: 1, LSN: 1, PrefixHash: h1, Payload: p1}

		p2 := encodeMapOps(mapOp{Key: "s2", Val: "v2"})
		h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecKVOp, p2)
		rec2 := wal.Record{Type: wal.RecKVOp, ShardID: 107, Term: 1, LSN: 2, PrefixHash: h2, Payload: p2}

		p3 := encodeMapOps(mapOp{Key: "s3", Val: "v3"})
		h3 := wal.NextPrefixHash(h2, 1, 3, wal.RecKVOp, p3)
		rec3 := wal.Record{Type: wal.RecKVOp, ShardID: 107, Term: 1, LSN: 3, PrefixHash: h3, Payload: p3}

		// Stage two pipelined batches sequentially before fsync (S: 0 -> 1 -> 2, D: 0).
		st1, err := rt.StageReplicated([]wal.Record{rec1})
		require.NoError(t, err)
		st2, err := rt.StageReplicated([]wal.Record{rec2})
		require.NoError(t, err)
		require.Equal(t, uint64(2), rt.StagedLSN())
		require.Equal(t, uint64(0), rt.DurableLSN())

		// Coalesce both into a single WAL fsync (D: 0 -> 2).
		require.NoError(t, rt.WaitReplicatedDurable(st2))
		require.NoError(t, rt.WaitReplicatedDurable(st1))

		// Complete in REVERSE order (st2 BEFORE st1): FollowerFsync must emit
		// ONCE at D=2 (no stutter, no backwards LSN) and commit advances C: 0->1->2.
		require.NoError(t, rt.CompleteReplicatedWithCommit(st2, 1))
		require.NoError(t, rt.CompleteReplicatedWithCommit(st1, 1))
		rt.AdvanceCommit(2)
		require.NoError(t, rt.DrainApply(context.Background()))
		require.NoError(t, rt.PersistCommit(2))

		// Stage rec3 (S: 2 -> 3, D: 2), then Fence() before CompleteReplicated;
		// Fence flushes D: 2 -> 3 and bumps stageGen, so CompleteReplicated(st3)
		// must fail with ErrFenced without emitting any spurious trace event.
		st3, err := rt.StageReplicated([]wal.Record{rec3})
		require.NoError(t, err)
		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		require.ErrorIs(t, rt.CompleteReplicatedWithCommit(st3, 3), ErrFenced)
		require.Equal(t, uint64(2), rt.CommittedLSN())

		recs := collector.snapshot()
		require.NotEmpty(t, recs)

		var sawAppend, sawFsync, sawFence int
		for _, r := range recs {
			action := r.ev.Action
			var hidden []string
			switch action {
			case "FollowerAppendReplicated":
				sawAppend++
			case "FollowerFsync":
				sawFsync++
			case "FollowerAdvanceCommit":
				hidden = []string{"LeaderCommitAdvance"}
			case "ApplyCompleteHead":
				action = "EnvApply"
			case "PersistCommit":
			case "CompleteFence":
				sawFence++
				// Fence flushes rec3 (FollowerFsync) and opens+completes the fence.
				hidden = []string{"StartFence", "FollowerFsync"}
			default:
				t.Fatalf("unexpected TraceSink action in ShardCommit staged follower trace: %q", action)
			}
			obs = append(obs, conformObs{
				Action: action,
				State:  shardCommitStateFromRec("follower", r),
			})
			if len(hidden) > 0 {
				bundled[len(obs)] = hidden
			}
		}
		require.Equal(t, 3, sawAppend, "expected 3 FollowerAppendReplicated events (one per StageReplicated)")
		require.Equal(t, 1, sawFsync, "expected exactly 1 coalesced FollowerFsync event despite reverse CompleteReplicated")
		require.Equal(t, 1, sawFence)
		requireShardConform(t, everystateBin, "shard_commit_follower_staged_pipelined", "ShardCommit.tla", "ShardCommit_Conformance.cfg", obs, bundled)
	})

	// 2. ShardApply_Conformance.cfg: real partial apply, deferred checkpoint, transient retry,
	// NeedPersistedCommit + RuntimePersistAndSpill (via ArenaMaxOps), validation error, fatal error, quiesce+close.
	t.Run("ShardApply_PartialSpillTransientValidationFatalQuiesceClose", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1003))
		engFS := sim.NewSimFS(sim.NewRand(1004))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{
			FS:                engFS,
			Mode:              VisibilityApplied,
			PartialApplyLimit: 1,
			ArenaMaxOps:       2,
		})

		collector := &liveTraceCollector{eng: eng}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  101,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Term:                     1,
		})
		require.NoError(t, err)
		collector.rt = rt
		rt.SetTraceSink(collector.sink())

		initWM := rt.Watermarks()
		obs := []conformObs{{
			State: map[string]any{
				"lsnS":             initWM.S,
				"lsnC":             initWM.C,
				"lsnP":             initWM.P,
				"lsnA":             initWM.A,
				"lsnK":             initWM.K,
				"term":             rt.Term(),
				"health":           "ok",
				"partialApplyLSN":  uint64(0),
				"engineClosed":     false,
				"budgetUsed":       0,
				"pendingReserve":   false,
				"fenced":           false,
				"applyPC":          "idle",
				"applyActive":      false,
				"quiescePC":        "idle",
				"quiesceRequested": false,
			},
		}}
		bundled := runtimeBundledSteps{}

		// LSN 1 (2 ops): stage -> commit -> partial apply -> checkpoint deferred -> transient retry -> finish partial.
		// Completing LSN 1 fills arenaHotOps == 2 == ArenaMaxOps!
		st1, err := eng.StageOnly(rt, mapOp{Key: "1", Val: "1"}, mapOp{Key: "2", Val: "2"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st1.Append))
		rt.AdvanceCommit(1)
		_, _, err = rt.StepApply(context.Background())
		require.NoError(t, err)
		require.NoError(t, rt.ReclaimWAL(context.Background())) // Deferred!

		eng.mu.Lock()
		eng.applyErrQueue = []error{errMapTransient}
		eng.mu.Unlock()
		_, needRetry, err := rt.StepApply(context.Background())
		require.NoError(t, err)
		require.True(t, needRetry)

		// Finish partial LSN 1 (arenaHotOps becomes 2 == ArenaMaxOps), then explicitly persist P=1
		// so LSN 2 enters ApplyNeedPersistedCommit with P=1 < C=2 cleanly without implicit P advance.
		_, _, err = rt.StepApply(context.Background())
		require.NoError(t, err)
		require.NoError(t, rt.PersistCommit(1))

		// LSN 2 (1 op): stage -> commit -> StepApply hits ArenaMaxOps -> emits real
		// ApplyNeedPersistedCommit -> persists P=2 -> SpillForHeadroom -> emits real
		// RuntimePersistAndSpill -> applies LSN 2 (ApplyCompleteHead)!
		st2, err := eng.StageOnly(rt, mapOp{Key: "1", Val: "2"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st2.Append))
		rt.AdvanceCommit(2)
		progressed, _, err := rt.StepApply(context.Background())
		require.NoError(t, err)
		require.True(t, progressed)
		require.Equal(t, uint64(2), rt.AppliedLSN())
		require.Equal(t, uint64(2), rt.PersistedCommittedLSN())

		// LSN 3 (1 op): ReadValidationError -> ApplyFatalError -> Close (QuiesceStart -> QuiesceDrainDone -> CloseEngine).
		st3, err := eng.StageOnly(rt, mapOp{Key: "2", Val: "1"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st3.Append))
		rt.AdvanceCommit(3)

		require.Equal(t, ClassCallerValidation, rt.RecordReadError(errMapValidation))

		eng.mu.Lock()
		eng.partialApplyLimit = 0
		eng.applyErrQueue = []error{errMapFatalStorage}
		eng.mu.Unlock()

		_, _, err = rt.StepApply(context.Background())
		require.ErrorIs(t, err, errMapFatalStorage)

		require.NoError(t, rt.Close())

		recs := collector.snapshot()
		require.NotEmpty(t, recs)

		var sawNeedPersist, sawPersistAndSpill, sawQuiesceDrainDone bool
		partialActive := false
		for _, r := range recs {
			action := r.ev.Action
			var hidden []string
			switch action {
			case "PrimaryFinishStage":
				action = "StageRecord"
				hidden = []string{"ReserveBudget"}
			case "PrimaryPublishStoreCommit":
				action = "EnvAdvanceCommit"
			case "PersistCommit":
				action = "EnvPersistCommit"
			case "ApplyStartPartial":
				partialActive = true
			case "ReclaimStart":
				// ReclaimStart is modeled in ShardInstall; ShardApply observes CheckpointDeferred directly.
				continue
			case "ReclaimCheckpointDeferred":
				action = "CheckpointDeferred"
			case "ApplyRetryTransient":
				hidden = []string{"ApplyAcquireLock"}
			case "ApplyCompleteHead":
				if partialActive {
					action = "ApplyFinishPartial"
					hidden = []string{"ApplyStartPartial", "ApplyAcquireLock"}
					partialActive = false
				} else {
					hidden = []string{"ApplyPublishOutcome"}
				}
			case "ApplyNeedPersistedCommit":
				sawNeedPersist = true
				// ApplyPublishOutcome is unobserved in Go and may fire any time after EnvAdvanceCommit.
				hidden = []string{"ApplyPublishOutcome"}
			case "RuntimePersistAndSpill":
				sawPersistAndSpill = true
			case "ReadValidationError", "ApplyFatalError", "QuiesceStart":
			case "QuiesceDrainDone":
				sawQuiesceDrainDone = true
			case "CloseEngine":
				// STRICT allowlist: ONLY QuiesceAcquireLock may be hidden before CloseEngine.
				// Dropping QuiesceDrainDone (Drift8) is caught because QuiesceDrainDone is NOT allowed here!
				hidden = []string{"QuiesceAcquireLock"}
			default:
				t.Fatalf("unexpected TraceSink action in ShardApply trace: %q", action)
			}
			wm := r.ev.Watermarks
			health := "ok"
			if r.unhealthy {
				health = "unhealthy"
			}
			state := map[string]any{
				"lsnS":            wm.S,
				"lsnC":            wm.C,
				"lsnP":            wm.P,
				"lsnA":            wm.A,
				"lsnK":            wm.K,
				"term":            r.term,
				"health":          health,
				"partialApplyLSN": r.partialLSN,
				"engineClosed":    r.closed,
				"pendingReserve":  false,
			}
			if action != "StageRecord" {
				state["budgetUsed"] = r.stagedCount
			}
			switch action {
			case "ApplyStartPartial":
				state["applyPC"] = "wait_lock"
				state["applyActive"] = true
			case "ApplyNeedPersistedCommit":
				state["applyPC"] = "need_persist"
				state["applyActive"] = false
			case "CheckpointDeferred":
				// CheckpointDeferred runs while applyPC="wait_lock" after ApplyStartPartial.
				state["applyPC"] = "wait_lock"
				state["applyActive"] = true
			default:
				state["applyPC"] = "idle"
				state["applyActive"] = false
			}
			switch action {
			case "QuiesceStart":
				state["quiesceRequested"] = true
				state["quiescePC"] = "quiescing"
			case "QuiesceDrainDone":
				state["quiesceRequested"] = true
				state["quiescePC"] = "wait_lock"
			case "CloseEngine":
				state["quiesceRequested"] = true
				state["quiescePC"] = "done"
			default:
				state["quiesceRequested"] = false
				state["quiescePC"] = "idle"
				state["fenced"] = r.fenced
			}
			obs = append(obs, conformObs{
				Action: action,
				State:  state,
			})
			if len(hidden) > 0 {
				bundled[len(obs)] = hidden
			}
		}
		require.True(t, sawNeedPersist, "must exercise real ApplyNeedPersistedCommit via ArenaMaxOps")
		require.True(t, sawPersistAndSpill, "must exercise real RuntimePersistAndSpill via ArenaMaxOps")
		require.True(t, sawQuiesceDrainDone, "must emit real QuiesceDrainDone before CloseEngine")
		requireShardConform(t, everystateBin, "shard_apply_full", "ShardApply.tla", "ShardApply_Conformance.cfg", obs, bundled)

		// Negative control 1: mutating ApplyRetryTransient to latch health="unhealthy" MUST fail.
		badObs := append([]conformObs(nil), obs...)
		mutated := false
		for i := range badObs {
			if badObs[i].Action == "ApplyRetryTransient" {
				st := make(map[string]any, len(badObs[i].State))
				for k, v := range badObs[i].State {
					st[k] = v
				}
				st["health"] = "unhealthy"
				badObs[i].State = st
				mutated = true
				break
			}
		}
		require.True(t, mutated)
		badPath := writeConformTrace(t, "shard_apply_bad_transient_health", badObs)
		out, cErr := runShardConform(t, everystateBin, "ShardApply.tla", "ShardApply_Conformance.cfg", badPath, maxRuntimeBundledHidden(bundled), true)
		require.Error(t, cErr, "expected everystate conform to reject transient health latch, got:\n%s", out)

		// Negative control 2: dropping QuiesceDrainDone (Drift8) MUST fail strict bundled allowlist.
		var dropDrainObs []conformObs
		dropDrainBundled := runtimeBundledSteps{}
		for idx, o := range obs {
			if o.Action == "QuiesceDrainDone" {
				continue
			}
			dropDrainObs = append(dropDrainObs, o)
			if h, ok := bundled[idx+1]; ok {
				dropDrainBundled[len(dropDrainObs)] = h
			}
		}
		dropPath := writeConformTrace(t, "shard_apply_dropped_quiesce_drain", dropDrainObs)
		dropOut, dropErr := runShardConform(t, everystateBin, "ShardApply.tla", "ShardApply_Conformance.cfg", dropPath, maxRuntimeBundledHidden(dropDrainBundled), true)
		if dropErr == nil {
			// Even if everystate found a hidden QuiesceDrainDone under maxHidden=2,
			// checkRuntimeBundledHiddenSteps MUST reject it because CloseEngine only allows QuiesceAcquireLock!
			bErr := checkRuntimeBundledHiddenSteps("shard_apply_dropped_quiesce_drain", dropOut, dropDrainBundled)
			require.Error(t, bErr, "expected strict bundled check to reject dropped QuiesceDrainDone")
		}
	})

	// 3a. ShardInstall_Conformance.cfg: real reclaim -> fence -> fatal health latch -> escalate/forget
	// -> WipeForInstall -> ResetFromSnapshot (observing InstallComplete honestly!) -> Unfence (EnvUnfence).
	t.Run("ShardInstall_ReclaimEscalateAndSnapshotInstall", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1005))
		engFS := sim.NewSimFS(sim.NewRand(1006))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

		collector := &liveTraceCollector{eng: eng}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  102,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Term:                     1,
		})
		require.NoError(t, err)
		defer rt.Close()
		collector.rt = rt
		rt.SetTraceSink(collector.sink())

		initWM := rt.Watermarks()
		obs := []conformObs{{
			State: map[string]any{
				"phase":         "running",
				"fenced":        rt.Fenced(),
				"needsCatchup":  rt.NeedsCatchup(),
				"installMarker": false,
				"walRegistered": initWM.WALRegistered,
				"healthLatched": false,
				"lsnK":          initWM.K,
				"lsnA":          initWM.A,
				"lsnC":          initWM.C,
				"lsnP":          initWM.P,
				"lsnD":          initWM.D,
				"lsnR":          initWM.R,
				"lsnF":          initWM.F,
			},
		}}
		bundled := runtimeBundledSteps{}

		fsyncDone := make(chan struct{})
		applyDone := make(chan struct{})
		rt.SetReplicationHook(traceBarrierHook{
			onMutation: func() {
				close(fsyncDone)
				<-applyDone
			},
		})
		st1, err := eng.StageOnly(rt, mapOp{Key: "1", Val: "1"})
		require.NoError(t, err)
		finDone := make(chan error, 1)
		go func() {
			finDone <- rt.Finish(context.Background(), st1)
		}()
		<-fsyncDone

		rt.AdvanceCommit(1)
		require.NoError(t, rt.PersistCommit(1))
		require.NoError(t, rt.DrainApply(context.Background()))
		close(applyDone)
		require.NoError(t, <-finDone)
		rt.SetReplicationHook(nil)

		require.NoError(t, rt.ReclaimWAL(context.Background()))
		_, err = coord.Reclaim(0)
		require.NoError(t, err)

		// Fence -> latch shard-local fatal error BEFORE escalation -> EscalateStuckFenced
		// -> WipeForInstall (keeps health latched!) -> stage snapshot at LSN 2 -> ResetFromSnapshot -> Unfence!
		_, _, _, err = rt.Fence()
		require.NoError(t, err)

		rt.RecordReadError(errMapFatalStorage)
		require.ErrorIs(t, rt.UnhealthyError(), errMapFatalStorage)

		escalated, err := rt.EscalateStuckFenced()
		require.NoError(t, err)
		require.True(t, escalated)

		require.NoError(t, rt.WipeForInstall())
		require.NoError(t, eng.StageSnapshotFiles(2, map[string]string{"1": "2"}, true))
		require.NoError(t, rt.ResetFromSnapshot(context.Background(), 2, 2, 555))
		require.NoError(t, rt.Unfence(2))

		recs := collector.snapshot()
		require.NotEmpty(t, recs)

		var sawInstallComplete bool
		for _, r := range recs {
			action := r.ev.Action
			wm := r.ev.Watermarks
			base := map[string]any{
				"phase":         "running",
				"fenced":        r.fenced,
				"needsCatchup":  r.needsCatchup,
				"installMarker": r.hasMarker,
				"walRegistered": wm.WALRegistered,
				"healthLatched": r.unhealthy,
				"lsnK":          wm.K,
				"lsnA":          wm.A,
				"lsnC":          wm.C,
				"lsnP":          wm.P,
				"lsnD":          wm.D,
			}
			var hidden []string
			switch action {
			case "PrimaryFinishStage", "PrimaryAckWrite":
				// ShardInstall models stage+fsync as one EnvStageAndSync and omits acks.
				continue
			case "PrimaryLocalFsync":
				action = "EnvStageAndSync"
			case "PrimaryPublishStoreCommit":
				action = "EnvAdvanceCommit"
			case "PersistCommit":
				action = "EnvPersistCommit"
			case "ApplyCompleteHead":
				action = "EnvApplyComplete"
			case "ReclaimStart", "ReclaimCheckpointComplete":
			case "ReclaimPublishFloor":
				// ReclaimWAL publishes in-memory floor F immediately; coordinator Reclaim(0)
				// persists wal.ckpt R immediately afterward (verified on ReleaseFloorWriteMarker).
				base["lsnF"] = wm.F
			case "CompleteFence":
				action = "EnvFence"
			case "ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup", "ReleaseFloorForgetShard":
				base["lsnF"] = r.reclaimFloor
				base["lsnR"] = wm.R
			case "ReadFatalError":
				action = "EnvLatchFatalHealth"
			case "InstallStart":
				base["lsnF"] = wm.F
			case "InstallVerifyCutAndLSN":
				hidden = []string{"InstallCommitFiles"}
				base = map[string]any{
					"phase":          "running",
					"fenced":         r.fenced,
					"needsCatchup":   r.needsCatchup,
					"installMarker":  r.hasMarker,
					"walRegistered":  wm.WALRegistered,
					"healthLatched":  r.unhealthy,
					"installSnapLSN": r.ev.RecordID.LSN,
					"lsnA":           wm.A,
					"lsnC":           wm.C,
					"lsnP":           wm.P,
					"lsnD":           wm.D,
				}
			case "InstallAppendWALReset":
				base = map[string]any{
					"phase":          "running",
					"fenced":         r.fenced,
					"needsCatchup":   r.needsCatchup,
					"installMarker":  r.hasMarker,
					"walRegistered":  wm.WALRegistered,
					"healthLatched":  r.unhealthy,
					"installSnapLSN": r.ev.RecordID.LSN,
					"lsnA":           wm.A,
					"lsnC":           wm.C,
					"lsnP":           wm.P,
					"lsnD":           wm.D,
				}
			case "InstallResetCoordinator", "InstallRemoveMarker":
				base = map[string]any{
					"phase":          "running",
					"fenced":         r.fenced,
					"needsCatchup":   r.needsCatchup,
					"installMarker":  r.hasMarker,
					"walRegistered":  wm.WALRegistered,
					"healthLatched":  r.unhealthy,
					"installSnapLSN": r.ev.RecordID.LSN,
					"lsnK":           wm.K,
					"lsnA":           wm.A,
					"lsnC":           wm.C,
					"lsnP":           wm.P,
					"lsnD":           wm.D,
					"lsnR":           wm.R,
				}
			case "InstallSetWatermarks":
				base = map[string]any{
					"phase":          "running",
					"fenced":         r.fenced,
					"needsCatchup":   r.needsCatchup,
					"installMarker":  r.hasMarker,
					"walRegistered":  wm.WALRegistered,
					"healthLatched":  r.unhealthy,
					"installSnapLSN": r.ev.RecordID.LSN,
					"lsnK":           wm.K,
					"lsnA":           wm.A,
					"lsnC":           wm.C,
					"lsnP":           wm.P,
					"lsnD":           wm.D,
					"lsnR":           wm.R,
				}
			case "InstallComplete":
				// Observed honestly! fenced=true, walRegistered=true, needsCatchup=false, healthLatched=false.
				sawInstallComplete = true
				base["lsnF"] = wm.F
				base["lsnR"] = wm.R
			case "UnfencePrimary":
				action = "EnvUnfence"
				base["lsnF"] = wm.F
				base["lsnR"] = wm.R
			default:
				t.Fatalf("unexpected TraceSink action in ShardInstall trace: %q", action)
			}
			obs = append(obs, conformObs{Action: action, State: base})
			if len(hidden) > 0 {
				bundled[len(obs)] = hidden
			}
		}
		require.True(t, sawInstallComplete, "must observe InstallComplete without dropping it")
		requireShardConform(t, everystateBin, "shard_install_full", "ShardInstall.tla", "ShardInstall_Conformance.cfg", obs, bundled)

		// Negative control: clearing healthLatched=false at InstallStart MUST fail everystate conform.
		badObs := append([]conformObs(nil), obs...)
		mutated := false
		for i := range badObs {
			if badObs[i].Action == "InstallStart" {
				st := make(map[string]any, len(badObs[i].State))
				for k, v := range badObs[i].State {
					st[k] = v
				}
				st["healthLatched"] = false
				badObs[i].State = st
				mutated = true
				break
			}
		}
		require.True(t, mutated)
		badPath := writeConformTrace(t, "shard_install_bad_early_health_clear", badObs)
		out, cErr := runShardConform(t, everystateBin, "ShardInstall.tla", "ShardInstall_Conformance.cfg", badPath, maxRuntimeBundledHidden(bundled), true)
		require.Error(t, cErr, "expected everystate conform to reject early health clear, got:\n%s", out)
	})

	// 3b. ShardInstall_Conformance.cfg: real InstallAbortBadCut and InstallAbortBadLSN traces.
	t.Run("ShardInstall_AbortBadCutAndBadLSN", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1021))
		engFS := sim.NewSimFS(sim.NewRand(1022))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

		collector := &liveTraceCollector{eng: eng}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  107,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Term:                     1,
		})
		require.NoError(t, err)
		defer rt.Close()
		collector.rt = rt
		rt.SetTraceSink(collector.sink())

		initWM := rt.Watermarks()
		obs := []conformObs{{
			State: map[string]any{
				"phase":         "running",
				"fenced":        false,
				"needsCatchup":  false,
				"installMarker": false,
				"walRegistered": initWM.WALRegistered,
				"healthLatched": false,
				"lsnK":          initWM.K,
				"lsnA":          initWM.A,
				"lsnC":          initWM.C,
				"lsnP":          initWM.P,
				"lsnD":          initWM.D,
				"lsnR":          initWM.R,
				"lsnF":          initWM.F,
			},
		}}
		bundled := runtimeBundledSteps{}

		_, _, _, err = rt.Fence()
		require.NoError(t, err)

		// Abort 1: InstallAbortBadCut (staged snapshot with CutValid=false -> errMapBadCut).
		require.NoError(t, rt.WipeForInstall())
		require.NoError(t, eng.StageSnapshotFiles(2, map[string]string{"1": "1"}, false))
		require.ErrorIs(t, rt.ResetFromSnapshot(context.Background(), 2, 2, 111), errMapBadCut)
		require.NoError(t, rt.AbortSnapshotInstall())

		// Abort 2: InstallAbortBadLSN (staged snapshot with CutValid=true at LSN 2, expected LSN 3).
		require.NoError(t, rt.WipeForInstall())
		require.NoError(t, eng.StageSnapshotFiles(2, map[string]string{"1": "1"}, true))
		require.Error(t, rt.ResetFromSnapshot(context.Background(), 2, 3, 222))
		require.NoError(t, rt.AbortSnapshotInstall())

		abortNum := 0
		for _, r := range collector.snapshot() {
			action := r.ev.Action
			wm := r.ev.Watermarks
			var hidden []string
			switch action {
			case "CompleteFence":
				action = "EnvFence"
			case "InstallStart":
			case "InstallAbort":
				abortNum++
				if abortNum == 1 {
					action = "InstallAbortBadCut"
				} else {
					action = "InstallAbortBadLSN"
				}
				hidden = []string{"InstallCommitFiles"}
			default:
				t.Fatalf("unexpected TraceSink action in ShardInstall abort trace: %q", action)
			}
			obs = append(obs, conformObs{
				Action: action,
				State: map[string]any{
					"phase":         "running",
					"fenced":        r.fenced,
					"needsCatchup":  r.needsCatchup,
					"installMarker": r.hasMarker,
					"walRegistered": wm.WALRegistered,
					"healthLatched": r.unhealthy,
					"lsnK":          wm.K,
					"lsnA":          wm.A,
					"lsnC":          wm.C,
					"lsnP":          wm.P,
					"lsnD":          wm.D,
					"lsnR":          wm.R,
					"lsnF":          wm.F,
				},
			})
			if len(hidden) > 0 {
				bundled[len(obs)] = hidden
			}
		}
		require.Equal(t, 2, abortNum, "must observe both InstallAbortBadCut and InstallAbortBadLSN")
		requireShardConform(t, everystateBin, "shard_install_aborts", "ShardInstall.tla", "ShardInstall_Conformance.cfg", obs, bundled)
	})

	// 3c. ShardInstall_Conformance.cfg: real crash mid-install -> RecoverInstallMarker trace.
	t.Run("ShardInstall_RecoverInstallMarker", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(1031))
		engFS := sim.NewSimFS(sim.NewRand(1032))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

		collector := &liveTraceCollector{eng: eng}
		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  108,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Term:                     1,
		})
		require.NoError(t, err)
		collector.rt = rt
		rt.SetTraceSink(collector.sink())

		initWM := rt.Watermarks()
		obs := []conformObs{{
			State: map[string]any{
				"phase":         "running",
				"fenced":        false,
				"needsCatchup":  false,
				"installMarker": false,
				"walRegistered": initWM.WALRegistered,
				"healthLatched": false,
				"lsnK":          initWM.K,
				"lsnA":          initWM.A,
				"lsnC":          initWM.C,
				"lsnP":          initWM.P,
				"lsnD":          initWM.D,
				"lsnR":          initWM.R,
				"lsnF":          initWM.F,
			},
		}}
		bundled := runtimeBundledSteps{}

		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		// WipeForInstall writes the durable install marker; simulate a crash before ResetFromSnapshot.
		require.NoError(t, rt.WipeForInstall())
		require.NoError(t, w.Close())

		for _, r := range collector.snapshot() {
			action := r.ev.Action
			wm := r.ev.Watermarks
			switch action {
			case "CompleteFence":
				action = "EnvFence"
			case "InstallStart":
			default:
				t.Fatalf("unexpected pre-crash action in RecoverInstallMarker trace: %q", action)
			}
			obs = append(obs, conformObs{
				Action: action,
				State: map[string]any{
					"phase":         "running",
					"fenced":        r.fenced,
					"needsCatchup":  r.needsCatchup,
					"installMarker": r.hasMarker,
					"walRegistered": wm.WALRegistered,
					"healthLatched": r.unhealthy,
					"lsnK":          wm.K,
					"lsnA":          wm.A,
					"lsnC":          wm.C,
					"lsnP":          wm.P,
					"lsnD":          wm.D,
					"lsnR":          wm.R,
					"lsnF":          wm.F,
				},
			})
		}

		// Reopen after simulated crash with TraceSink wired in RuntimeConfig so
		// RecoverInstallMarker emits directly from recoverOnOpen!
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w2.Close()
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		eng2 := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

		var recEvents []TraceEvent
		rt2, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  108,
			Engine:                   eng2,
			WAL:                      w2,
			WALCoord:                 coord2,
			Clock:                    clk,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Term:                     1,
			TraceSink: func(ev TraceEvent) {
				recEvents = append(recEvents, ev)
			},
		})
		require.NoError(t, err)
		defer rt2.Close()

		require.Len(t, recEvents, 1)
		require.Equal(t, "RecoverInstallMarker", recEvents[0].Action)
		hasMarker, err := eng2.HasInstallMarker()
		require.NoError(t, err)
		wm2 := recEvents[0].Watermarks
		obs = append(obs, conformObs{
			Action: "RecoverInstallMarker",
			State: map[string]any{
				"phase":         "running",
				"fenced":        rt2.Fenced(),
				"needsCatchup":  rt2.NeedsCatchup(),
				"installMarker": hasMarker,
				"walRegistered": wm2.WALRegistered,
				"healthLatched": rt2.UnhealthyError() != nil,
				"lsnK":          wm2.K,
				"lsnA":          wm2.A,
				"lsnC":          wm2.C,
				"lsnP":          wm2.P,
				"lsnD":          wm2.D,
				"lsnR":          wm2.R,
				"lsnF":          wm2.F,
			},
		})
		bundled[len(obs)] = []string{"CrashClean"}

		requireShardConform(t, everystateBin, "shard_install_recover_marker", "ShardInstall.tla", "ShardInstall_Conformance.cfg", obs, bundled)
	})
}


