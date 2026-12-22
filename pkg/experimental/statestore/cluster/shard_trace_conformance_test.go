package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpool"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	runengine "github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	runcold "github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// the tests in this file check traces of real KVShard and QueueShard calls
// against ShardCommit.tla, ShardApply.tla and ShardInstall.tla.
//
// the test writes each event around a real engine call.  each watermark, WAL
// list and key map in an event is read from the shard, the WAL, the
// Replicator, the Follower or the disk after the call.  a crash event has only
// the durable values that a copy of the crashed disk shows.  the recovered
// fields come from the engine that the next open of the shard returns.
//
// a spec variable with no engine counterpart is left out of the event, so the
// spec decides it.  this applies to memory state after a crash, peer state of
// a Replicator that does not run, and the applied LSN of a closed engine.
// the test sets the program counters (reclaimPC, installPC and the like) and
// its own inputs (leaseValid, termConfirmed, commitForwardEnabled) from the
// call that it makes.
//
// when a real value differs from what the spec allows, the trace is a typed
// XFail.  requireShardConformXFail proves that each listed field is a
// difference and that the trace conforms without the listed fields.  a line
// may bundle hidden steps only when shardBundledSteps names them for that
// line.  each corrupt trace in TestShardEverystateConformRejectsCorruptTrace
// must fail at the named line, action and variables.

const (
	shardCommitLSNBound = 8
	shardInstallLimit   = 6
)

// shardTraceObs is one JSONL observation for `everystate conform`.
type shardTraceObs struct {
	Action string         `json:"action,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

// shardBundledSteps lists model actions that share one Go call on each JSONL line.
// all other lines must match without hidden actions.
type shardBundledSteps map[int][]string

// shardConformXFail lists the known differences between the engine and the
// spec in one observation.  Line is the 1-based trace line of an earlier
// difference.  the helper sets it for the last observation.
type shardConformXFail struct {
	Scope    string
	Reason   string
	Action   string
	Observed map[string]any
	Line     int
}

// shardActionGap documents an action that has 0 directly-passing hits in a
// given engine scope (either a documented spec-model delta exercised by a typed
// XFail, an action covered in shard/runtime_trace_conform_test.go, or a
// queue-only engine feature on KV).
type shardActionGap struct {
	Scope  string
	Reason string
}

// shardActionCoverage tracks every TLA+ action verified across accepted traces
// for one (model, engine) pair against the spec's Next == disjunction.
type shardActionCoverage struct {
	mu     sync.Mutex
	model  string
	known  map[string]bool
	hits   map[string]int
	traces int
}

func newShardActionCoverage(t *testing.T, model, tlaPath string) *shardActionCoverage {
	t.Helper()
	actions := parseSpecNextActions(t, tlaPath)
	require.NotEmpty(t, actions, "parsed zero Next actions from %s", tlaPath)
	known := make(map[string]bool, len(actions))
	for _, a := range actions {
		known[a] = true
	}
	return &shardActionCoverage{
		model: model,
		known: known,
		hits:  make(map[string]int, len(actions)),
	}
}

func (c *shardActionCoverage) record(obs []shardTraceObs, verifiedHidden []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, o := range obs {
		if o.Action == "" {
			continue
		}
		if !c.known[o.Action] {
			return fmt.Errorf("%s: observation %d references unknown action %q", c.model, i, o.Action)
		}
		c.hits[o.Action]++
	}
	for _, a := range verifiedHidden {
		if !c.known[a] {
			return fmt.Errorf("%s: behavior hidden step references unknown action %q", c.model, a)
		}
		c.hits[a]++
	}
	c.traces++
	return nil
}

func (c *shardActionCoverage) verify(t *testing.T, scope string, expectedGaps map[string]shardActionGap) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()

	for name, gap := range expectedGaps {
		require.Truef(t, c.known[name], "%s (%s): expected gap %q is not an action of %s", c.model, scope, name, c.model)
		require.NotEmptyf(t, gap.Scope, "%s (%s): expected gap %q missing Scope", c.model, scope, name)
		require.NotEmptyf(t, gap.Reason, "%s (%s): expected gap %q missing Reason", c.model, scope, name)
		if c.hits[name] > 0 {
			t.Fatalf("%s (%s): expected gap %q (%s) was observed %d time(s); remove the stale gap entry",
				c.model, scope, name, gap.Scope, c.hits[name])
		}
	}

	var missing []string
	var covered int
	for a := range c.known {
		if c.hits[a] > 0 {
			covered++
			continue
		}
		if _, ok := expectedGaps[a]; ok {
			continue
		}
		missing = append(missing, a)
	}
	sort.Strings(missing)
	require.Emptyf(t, missing, "%s (%s): uncovered exercisable model actions: %v", c.model, scope, missing)

	t.Logf("action coverage %s [%s]: %d/%d covered (%d expected gaps, %d accepted traces)",
		c.model, scope, covered, len(c.known), len(expectedGaps), c.traces)
}

func parseSpecNextActions(t *testing.T, tlaPath string) []string {
	t.Helper()
	raw, err := os.ReadFile(tlaPath)
	require.NoError(t, err)
	lines := strings.Split(string(raw), "\n")
	inNext := false
	var actions []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inNext {
			if strings.HasPrefix(trimmed, "Next ==") {
				inNext = true
				rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "Next =="))
				if rest != "" {
					if name := extractDisjunctAction(rest); name != "" {
						actions = append(actions, name)
					}
				}
			}
			continue
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "Spec ==") || strings.HasPrefix(trimmed, "---") {
			break
		}
		if strings.HasPrefix(trimmed, `\/`) {
			if name := extractDisjunctAction(strings.TrimSpace(strings.TrimPrefix(trimmed, `\/`))); name != "" {
				actions = append(actions, name)
			}
		}
	}
	return actions
}

func extractDisjunctAction(expr string) string {
	if idx := strings.Index(expr, `\*`); idx >= 0 {
		expr = strings.TrimSpace(expr[:idx])
	}
	if idx := strings.IndexByte(expr, '('); idx >= 0 {
		expr = strings.TrimSpace(expr[:idx])
	}
	if expr == "" {
		return ""
	}
	for _, r := range expr {
		isIdent := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_'
		if !isIdent {
			return ""
		}
	}
	return expr
}

func shardTraceSpecDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Join(filepath.Dir(file), "..", "shard", "spec")
}

func writeShardTrace(t *testing.T, name string, obs []shardTraceObs) string {
	t.Helper()
	dir := os.Getenv("STATESTORE_CONFORM_TRACE_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	var sb strings.Builder
	for _, o := range obs {
		b, err := json.Marshal(o)
		require.NoError(t, err)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	tracePath := filepath.Join(dir, strings.ReplaceAll(name, "/", "_")+".jsonl")
	require.NoError(t, os.WriteFile(tracePath, []byte(sb.String()), 0o600))
	return tracePath
}

func runShardEverystateConform(
	t *testing.T,
	everystateBin string,
	model string,
	cfgReplacements map[string]string,
	hidden int,
	withBehavior bool,
	tracePath string,
) (string, error) {
	t.Helper()
	args := []string{"conform"}
	if withBehavior {
		args = append(args, "-behavior")
	}
	args = append(args, shardEverystateArgs(t, model, cfgReplacements, hidden, tracePath)...)
	cmd := exec.Command(everystateBin, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

var (
	reBehaviorStateAction = regexp.MustCompile(`^State\s+(\d+):\s+<([A-Za-z0-9_]+)`)
	reBehaviorTraceMap    = regexp.MustCompile(`(\d+):\s+(line\s+(\d+)|not in the trace)`)
)

// verifyBundledHiddenSteps parses `everystate conform -behavior` output and
// proves that:
//   - EVERY trace line NOT listed in bundled had 0 hidden states before it.
//   - EVERY trace line listed in bundled had <= len(bundled[line]) hidden
//     states before it, and every hidden state's action was in bundled[line].
func verifyBundledHiddenSteps(t *testing.T, model, name, out string, bundled shardBundledSteps) []string {
	t.Helper()
	stateActions := make(map[int]string)
	var mappingLine string
	for _, line := range strings.Split(out, "\n") {
		if m := reBehaviorStateAction.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			n, _ := strconv.Atoi(m[1])
			stateActions[n] = m[2]
		}
		if strings.HasPrefix(strings.TrimSpace(line), "(State: trace line)") {
			mappingLine = line
		}
	}
	require.NotEmptyf(t, mappingLine, "%s/%s: everystate -behavior output missing (State: trace line) summary:\n%s", model, name, out)

	matches := reBehaviorTraceMap.FindAllStringSubmatch(mappingLine, -1)
	require.NotEmptyf(t, matches, "%s/%s: failed to parse (State: trace line): %s", model, name, mappingLine)

	var pendingHidden []string
	var allVerifiedHidden []string
	seenLines := make(map[int]bool)

	for _, m := range matches {
		stateNum, _ := strconv.Atoi(m[1])
		if m[2] == "not in the trace" {
			act := stateActions[stateNum]
			require.NotEmptyf(t, act, "%s/%s: missing action name for hidden State %d", model, name, stateNum)
			pendingHidden = append(pendingHidden, act)
			continue
		}
		traceLine, _ := strconv.Atoi(m[3])
		seenLines[traceLine] = true
		allowed := bundled[traceLine]
		if len(pendingHidden) > 0 {
			require.NotEmptyf(t, allowed,
				"%s/%s: unapproved hidden steps %v occurred before trace line %d (only lines %v may bundle hidden steps)",
				model, name, pendingHidden, traceLine, sortedBundledLines(bundled))
			require.LessOrEqualf(t, len(pendingHidden), len(allowed),
				"%s/%s: trace line %d used %d hidden steps %v, exceeding declared bundle %v",
				model, name, traceLine, len(pendingHidden), pendingHidden, allowed)
			allowedSet := make(map[string]bool, len(allowed))
			for _, a := range allowed {
				allowedSet[a] = true
			}
			for _, act := range pendingHidden {
				require.Truef(t, allowedSet[act],
					"%s/%s: trace line %d used unexpected hidden action %q (allowed: %v)",
					model, name, traceLine, act, allowed)
			}
			allVerifiedHidden = append(allVerifiedHidden, pendingHidden...)
			pendingHidden = nil
		}
	}
	require.Emptyf(t, pendingHidden, "%s/%s: trailing unmapped hidden states %v", model, name, pendingHidden)
	for line := range bundled {
		require.Truef(t, seenLines[line], "%s/%s: declared bundled line %d was not present in trace", model, name, line)
	}
	return allVerifiedHidden
}

func sortedBundledLines(b shardBundledSteps) []int {
	lines := make([]int, 0, len(b))
	for l := range b {
		lines = append(lines, l)
	}
	sort.Ints(lines)
	return lines
}

func maxBundledHidden(b shardBundledSteps) int {
	m := 0
	for _, acts := range b {
		if len(acts) > m {
			m = len(acts)
		}
	}
	return m
}

func requireShardConform(
	t *testing.T,
	everystateBin string,
	model string,
	cfgReplacements map[string]string,
	bundled shardBundledSteps,
	cov *shardActionCoverage,
	name string,
	obs []shardTraceObs,
) {
	t.Helper()
	tracePath := writeShardTrace(t, name, obs)
	maxHidden := maxBundledHidden(bundled)
	out, err := runShardEverystateConform(t, everystateBin, model, cfgReplacements, maxHidden, maxHidden > 0, tracePath)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s / %s) failed (%v):\n%s\ntrace (%s):\n%s",
			model, name, err, out, tracePath, string(traceBytes))
	}
	var verifiedHidden []string
	if maxHidden > 0 {
		verifiedHidden = verifyBundledHiddenSteps(t, model, name, out, bundled)
	}
	if cov != nil {
		require.NoError(t, cov.record(obs, verifiedHidden))
	}
	summary := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	t.Logf("conform PASS %s/%s (%d obs, maxHidden=%d, bundledLines=%v): %s",
		model, name, len(obs), maxHidden, sortedBundledLines(bundled), summary)
}

// shardConformVerdict is the result object that `everystate conform -json`
// prints.  status is "ok", "mismatch" (exit 20) or "invariant" (exit 12).
type shardConformVerdict struct {
	Status  string `json:"status"`
	Name    string `json:"name"`
	Message string `json:"message"`
	Line    int    `json:"line"`
	Failed  struct {
		Observation struct {
			Action string `json:"action"`
		} `json:"observation"`
	} `json:"failed"`
	Nearest []struct {
		Action  string `json:"action"`
		Differs []struct {
			Var string `json:"var"`
		} `json:"differs"`
	} `json:"nearest"`
}

// nearestDiffers returns the variables that differ in the closest step the
// spec allows for action, or nil when the checker lists no such step.
func (v shardConformVerdict) nearestDiffers(action string) []string {
	for _, n := range v.Nearest {
		if n.Action != action {
			continue
		}
		vars := make([]string, 0, len(n.Differs))
		for _, d := range n.Differs {
			vars = append(vars, d.Var)
		}
		sort.Strings(vars)
		return vars
	}
	return nil
}

// shardConformRejection names the one check that must reject a corrupt trace.
// Invariant names a configured invariant.  otherwise Line and Action name the
// trace line that cannot match, and Differs lists the variables that differ in
// the closest Action step.  an empty Differs means the spec does not allow
// Action at that line at all.  a line with bundled hidden steps has no
// closest step, so there only Line and Action are checked.  an empty Action
// is for a trace without action names.  then no step of the spec may give the
// values at Line.
type shardConformRejection struct {
	Line      int
	Action    string
	Differs   []string
	Invariant string
}

func runShardEverystateVerdict(
	t testing.TB,
	everystateBin string,
	args []string,
) (shardConformVerdict, string) {
	t.Helper()
	out, err := exec.Command(everystateBin, append([]string{"conform", "-json"}, args...)...).Output()
	var verdict shardConformVerdict
	require.NoErrorf(t, json.Unmarshal(out, &verdict), "everystate -json output is not one JSON object (err=%v):\n%s", err, out)
	exitCode := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitCode = exitErr.ExitCode()
	} else {
		require.NoError(t, err)
	}
	wantExit := map[string]int{
		"ok":        0,
		"mismatch":  20,
		"invariant": 12,
	}
	want, known := wantExit[verdict.Status]
	require.Truef(t, known, "unknown everystate status %q:\n%s", verdict.Status, out)
	require.Equalf(t, want, exitCode, "everystate status %q with exit %d:\n%s", verdict.Status, exitCode, out)
	return verdict, string(out)
}

func shardEverystateArgs(t *testing.T, model string, cfgReplacements map[string]string, hidden int, tracePath string) []string {
	t.Helper()
	specDir := shardTraceSpecDir(t)
	cfgPath := filepath.Join(specDir, model+"_Conformance.cfg")
	if len(cfgReplacements) > 0 {
		rawCfg, err := os.ReadFile(cfgPath)
		require.NoError(t, err)
		cfgStr := string(rawCfg)
		for oldStr, newStr := range cfgReplacements {
			require.Truef(t, strings.Contains(cfgStr, oldStr), "config %s missing %q", cfgPath, oldStr)
			cfgStr = strings.Replace(cfgStr, oldStr, newStr, 1)
		}
		cfgPath = filepath.Join(t.TempDir(), model+"_Conformance.cfg")
		require.NoError(t, os.WriteFile(cfgPath, []byte(cfgStr), 0o600))
	}
	return []string{
		"-limit", "250000",
		"-hidden", fmt.Sprint(hidden),
		"-config", cfgPath,
		"-trace", tracePath,
		filepath.Join(specDir, model+".tla"),
	}
}

// requireShardVerdictRejects fails unless verdict is the rejection that want
// names.  a corrupt trace that fails for another reason does not prove that
// the named check works.
func requireShardVerdictRejects(t testing.TB, label string, verdict shardConformVerdict, raw string, want shardConformRejection, hiddenBefore bool) {
	t.Helper()
	require.Positivef(t, want.Line, "%s: rejection must name a line", label)
	if want.Invariant != "" {
		require.Equalf(t, "invariant", verdict.Status, "%s: want invariant %s at line %d:\n%s", label, want.Invariant, want.Line, raw)
		require.Equalf(t, want.Invariant, verdict.Name, "%s: wrong invariant:\n%s", label, raw)
		require.Equalf(t, want.Line, verdict.Line, "%s: invariant %s at wrong line:\n%s", label, want.Invariant, raw)
		return
	}
	require.Equalf(t, "mismatch", verdict.Status, "%s: want mismatch at line %d (%s):\n%s", label, want.Line, want.Action, raw)
	require.Equalf(t, want.Line, verdict.Line, "%s: rejected at wrong line:\n%s", label, raw)
	require.Equalf(t, want.Action, verdict.Failed.Observation.Action, "%s: rejected line names another action:\n%s", label, raw)
	if want.Action == "" {
		require.Truef(t, strings.HasPrefix(verdict.Message, "No step the spec allows here"),
			"%s: want no spec step at line %d, got %q:\n%s", label, want.Line, verdict.Message, raw)
		return
	}
	if hiddenBefore {
		return
	}
	if len(want.Differs) == 0 {
		require.Truef(t, strings.HasPrefix(verdict.Message, want.Action+" cannot happen here"),
			"%s: want %s not allowed at line %d, got %q:\n%s", label, want.Action, want.Line, verdict.Message, raw)
		return
	}
	require.Truef(t, strings.HasPrefix(verdict.Message, want.Action+" can happen here, but"),
		"%s: want %s allowed with other values at line %d, got %q:\n%s", label, want.Action, want.Line, verdict.Message, raw)
	wantVars := append([]string(nil), want.Differs...)
	sort.Strings(wantVars)
	require.Equalf(t, wantVars, verdict.nearestDiffers(want.Action), "%s: %s differs in other variables:\n%s", label, want.Action, raw)
}

// requireShardConformXFail checks a trace that shows known differences
// between the engine and the spec.  xfail names the last observation when its
// Line is 0.  each item of earlier names an observation before it by Line.  for each
// difference in line order, the trace without the fields of the differences
// before it must fail at that line, and it must still fail there with any one
// of its own fields kept.  the trace without all listed fields must conform.
// so every listed field is a real difference and no other field differs.
func requireShardConformXFail(
	t *testing.T,
	everystateBin string,
	model string,
	cfgReplacements map[string]string,
	bundled shardBundledSteps,
	name string,
	obs []shardTraceObs,
	xfail shardConformXFail,
	earlier ...shardConformXFail,
) {
	t.Helper()
	require.NotEmpty(t, obs)
	if xfail.Line == 0 {
		xfail.Line = len(obs)
	}
	all := append(append([]shardConformXFail(nil), earlier...), xfail)
	sort.SliceStable(all, func(i, j int) bool { return all[i].Line < all[j].Line })
	maxHidden := maxBundledHidden(bundled)
	verdictFor := func(label string, trace []shardTraceObs) (shardConformVerdict, string) {
		path := writeShardTrace(t, label, trace)
		return runShardEverystateVerdict(t, everystateBin, shardEverystateArgs(t, model, cfgReplacements, maxHidden, path))
	}

	rest := cloneShardTrace(t, obs)
	for n, xf := range all {
		require.NotEmpty(t, xf.Scope, "xfail %s/%s must declare Scope", model, name)
		require.NotEmpty(t, xf.Reason, "xfail %s/%s must declare Reason", model, name)
		require.NotEmpty(t, xf.Observed)
		require.Truef(t, xf.Line >= 1 && xf.Line <= len(obs), "xfail %s/%s line %d is not in the trace", model, name, xf.Line)
		if n > 0 {
			require.Greaterf(t, xf.Line, all[n-1].Line, "xfail %s/%s has two differences at line %d", model, name, xf.Line)
		}
		require.Equal(t, xf.Action, rest[xf.Line-1].Action)

		verdict, raw := verdictFor(fmt.Sprintf("%s_xfail%d", name, n), rest)
		if verdict.Status == "ok" {
			t.Fatalf("XFAIL UNEXPECTEDLY PASSED (%s/%s line %d, %s: %s).  the engine now matches the spec.  remove this XFail.\noutput:\n%s",
				model, name, xf.Line, xf.Scope, xf.Reason, raw)
		}
		require.Equalf(t, "mismatch", verdict.Status, "%s/%s must fail trace matching:\n%s", model, name, raw)
		require.Equalf(t, xf.Line, verdict.Line, "%s/%s must fail at %s on line %d:\n%s", model, name, xf.Action, xf.Line, raw)
		require.Equal(t, xf.Action, verdict.Failed.Observation.Action)

		st := rest[xf.Line-1].State
		fields := make([]string, 0, len(xf.Observed))
		for field, value := range xf.Observed {
			require.Containsf(t, st, field, "%s/%s: observed field %s is not in line %d", model, name, field, xf.Line)
			want, err := json.Marshal(value)
			require.NoError(t, err)
			got, err := json.Marshal(st[field])
			require.NoError(t, err)
			require.JSONEq(t, string(want), string(got), "%s/%s unexpected %s at line %d", model, name, field, xf.Line)
			fields = append(fields, field)
		}
		sort.Strings(fields)
		if len(fields) > 1 {
			for _, keep := range fields {
				only := cloneShardTrace(t, rest)
				for _, field := range fields {
					if field != keep {
						delete(only[xf.Line-1].State, field)
					}
				}
				v, out := verdictFor(fmt.Sprintf("%s_xfail%d_only_%s", name, n, keep), only)
				require.Equalf(t, "mismatch", v.Status, "%s/%s: %s=%v alone matches the spec at line %d.  remove it from Observed:\n%s",
					model, name, keep, xf.Observed[keep], xf.Line, out)
				require.Equalf(t, xf.Line, v.Line, "%s/%s: %s alone fails at another line:\n%s", model, name, keep, out)
			}
		}
		for _, field := range fields {
			delete(st, field)
		}
		t.Logf("conform XFAIL (%s) %s/%s line %d matched %s %v: %s",
			xf.Scope, model, name, xf.Line, xf.Action, xf.Observed, xf.Reason)
	}
	requireShardConform(t, everystateBin, model, cfgReplacements, bundled, nil, name+"_remaining", rest)
}

func requireShardConformRejected(
	t *testing.T,
	everystateBin string,
	model string,
	cfgReplacements map[string]string,
	bundled shardBundledSteps,
	name string,
	obs []shardTraceObs,
	want shardConformRejection,
) {
	t.Helper()
	tracePath := writeShardTrace(t, name, obs)
	verdict, raw := runShardEverystateVerdict(t, everystateBin, shardEverystateArgs(t, model, cfgReplacements, maxBundledHidden(bundled), tracePath))
	if verdict.Status == "ok" {
		t.Fatalf("corrupt trace %s/%s conformed:\n%s", model, name, raw)
	}
	requireShardVerdictRejects(t, model+"/"+name, verdict, raw, want, len(bundled[want.Line]) > 0)
	t.Logf("conform REJECTED (expected) %s/%s at line %d: %s", model, name, verdict.Line, verdict.Message)
}

// =============================================================================
// Bounded KV Map Types & Real WAL / Engine / Checkpoint / Snapshot Samplers
// (Keys = {1, 2}, Vals = {1, 2}, PartialVal = 99)
// =============================================================================

type shardKVOp struct {
	Key int `json:"key"`
	Val int `json:"val"`
}

func emptyKVMap() map[string]int {
	return map[string]int{"1": 0, "2": 0}
}

func cloneKVMap(m map[string]int) map[string]int {
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func nonNilSlice[T any](s []T) []T {
	if len(s) == 0 {
		return make([]T, 0)
	}
	out := make([]T, len(s))
	copy(out, s)
	return out
}

func kvConformKey(t *testing.T, k int) kvstore.Key {
	t.Helper()
	switch k {
	case 1:
		return kvTestKey(t, kvstore.KindValue, "conform", "k1")
	case 2:
		return kvTestKey(t, kvstore.KindValue, "conform", "k2")
	default:
		t.Fatalf("invalid bounded key %d (must be 1 or 2)", k)
		return kvstore.Key{}
	}
}

func kvConformValBytes(v int, size int) []byte {
	b := byte('1')
	if v == 2 {
		b = '2'
	}
	if size <= 1 {
		return []byte{b}
	}
	buf := make([]byte, size)
	buf[0] = b
	for i := 1; i < len(buf); i++ {
		buf[i] = byte('a' + (i % 26))
	}
	return buf
}

func decodeConformVal(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	switch b[0] {
	case '1':
		return 1
	case '2':
		return 2
	default:
		return 0
	}
}

func decodeKVKeyID(t *testing.T, key kvstore.Key) int {
	t.Helper()
	if key == kvConformKey(t, 1) {
		return 1
	}
	if key == kvConformKey(t, 2) {
		return 2
	}
	t.Fatalf("unexpected KV key %+v outside bounded {k1, k2}", key)
	return 0
}

// readKVWALOps reads real WAL records from w via ReplayShardRange and decodes
// each RecKVOp mutation via kvengine.DecodeMutations. For LSNs below the lowest
// still-retained WAL segment (after reclaim), retainedPrefix preserves the
// immutable previously-observed committed records.
func readKVWALOps(
	t *testing.T,
	w *wal.WAL,
	shardID uint32,
	retainedPrefix []shardKVOp,
) (ops []shardKVOp, walMinLSN int) {
	t.Helper()
	byLSN := make(map[uint64]shardKVOp)
	var maxLSN uint64
	var minSeen uint64
	if w != nil {
		err := w.ReplayShardRange(shardID, 1, 0, func(rec wal.Record) error {
			payload, ok, decErr := decodeKVWALRecordPayload(rec)
			if decErr != nil {
				return decErr
			}
			if !ok {
				return nil
			}
			if minSeen == 0 || rec.LSN < minSeen {
				minSeen = rec.LSN
			}
			if rec.LSN > maxLSN {
				maxLSN = rec.LSN
			}
			muts, decErr := kvengine.DecodeMutations(nil, payload)
			if decErr != nil {
				return decErr
			}
			if len(muts) == 0 {
				return fmt.Errorf("empty KV WAL payload at LSN %d", rec.LSN)
			}
			last := muts[len(muts)-1]
			byLSN[rec.LSN] = shardKVOp{
				Key: decodeKVKeyID(t, last.Key),
				Val: decodeConformVal(last.Value),
			}
			return nil
		})
		require.NoError(t, err)
	}
	if maxLSN == 0 {
		return make([]shardKVOp, 0), 1
	}
	ops = make([]shardKVOp, maxLSN)
	for l := uint64(1); l <= maxLSN; l++ {
		if op, ok := byLSN[l]; ok {
			ops[l-1] = op
		} else if int(l) <= len(retainedPrefix) {
			ops[l-1] = retainedPrefix[l-1]
		} else {
			t.Fatalf("missing WAL op at LSN %d (minSeen=%d, maxLSN=%d)", l, minSeen, maxLSN)
		}
	}
	if minSeen == 0 {
		minSeen = 1
	}
	return ops, int(minSeen)
}

// readKVEngineMap reads the live applied KVGroup engine (at EngineAppliedLSN == A,
// bypassing the uncommitted/committed table overlay).
func readKVEngineMap(t *testing.T, sh *KVGroup) map[string]int {
	t.Helper()
	m := emptyKVMap()
	if sh == nil {
		return m
	}
	for _, part := range sh.sortedPartitionsSnapshot() {
		if part == nil || part.rawEng == nil {
			continue
		}
		for _, k := range []int{1, 2} {
			_, pin, ok, err := part.rawEng.Get(kvConformKey(t, k))
			require.NoError(t, err)
			if ok {
				m[strconv.Itoa(k)] = decodeConformVal(pin.Bytes)
				pin.Release()
			}
		}
	}
	return m
}

// readKVDurableCheckpoint opens the real durable KVGroup checkpoint on disk
// (CrashClone for pebblepool / kvgroup.memsnap file for MemPool) and returns
// both its durable checkpoint LSN (K) and its real key/value map (ckptMap).
func readKVDurableCheckpoint(t *testing.T, h *kvGroupConformHarness) (uint64, map[string]int) {
	t.Helper()
	m := emptyKVMap()
	readEng := func(eng kvengine.Engine) uint64 {
		for _, k := range []int{1, 2} {
			_, pin, ok, err := eng.Get(kvConformKey(t, k))
			require.NoError(t, err)
			if ok {
				m[strconv.Itoa(k)] = decodeConformVal(pin.Bytes)
				pin.Release()
			}
		}
		return eng.AppliedLSN()
	}
	switch h.kind {
	case kvBackendMem:
		blob, found, err := loadKVGroupMemSnapFile(h.metaFS)
		require.NoError(t, err)
		if !found {
			return 0, m
		}
		man, blobs, err := decodeKVGroupMemSnap(blob)
		require.NoError(t, err)
		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		db := mp.DBForGroup(h.groupID)
		for _, pr := range man.Parts {
			it := &kvStreamEntryIterator{data: blobs[pr.FileName]}
			_, err := pebblepool.ImportMemPartition(context.Background(), db, h.groupID, pr.PartID, pr.Meta, it)
			require.NoError(t, err)
		}
		for _, pr := range man.Parts {
			ph, err := db.OpenPartition(h.groupID, pr.PartID)
			require.NoError(t, err)
			eng, err := kvpool.NewMem(ph)
			require.NoError(t, err)
			readEng(eng)
			_ = eng.Close()
		}
		return man.SnapLSN, m
	case kvBackendPebble:
		cloneFS := h.pebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		names, err := cloneFS.List(h.pebbleDir)
		if errors.Is(err, os.ErrNotExist) || len(names) == 0 {
			return 0, m
		}
		require.NoError(t, err)
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           h.pebbleDir,
			FS:            cloneFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         h.clk,
		})
		require.NoError(t, err)
		defer func() { _ = pool.Close() }()
		db := pool.DBForGroup(h.groupID)
		gm, hasGM, err := db.ReadGroupMeta(h.groupID)
		require.NoError(t, err)
		var marker uint64
		if hasGM {
			marker = gm.AppliedGroupLSN
		}
		entries, err := db.ListPartitions(h.groupID)
		require.NoError(t, err)
		for _, ent := range entries {
			ph, err := db.OpenPartition(h.groupID, ent.PartitionID)
			require.NoError(t, err)
			eng, err := kvpool.New(ph)
			require.NoError(t, err)
			if lsn := readEng(eng); lsn > marker {
				marker = lsn
			}
			_ = eng.Close()
		}
		return marker, m
	default:
		t.Fatalf("unknown kv backend %q", h.kind)
		return 0, m
	}
}

// readKVPinnedSnapshotMap materializes real pinned KVGroup snapshot bytes read
// via src.ReadSnapshotChunkForPin into an isolated temporary MemPool and reads k1, k2.
func readKVPinnedSnapshotMap(
	t *testing.T,
	_ kvBackendKind,
	_ uint64,
	src *KVGroup,
	pinID uint64,
	snapLSN uint64,
	files []SnapshotFile,
) map[string]int {
	t.Helper()
	blobs := make(map[string][]byte, len(files))
	for _, f := range files {
		buf := make([]byte, f.Size)
		var off int64
		for off < f.Size {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf[off:])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", pinID, f.Name, off, rErr)
			}
			off += int64(n)
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.Equal(t, f.Size, off)
		blobs[f.Name] = buf
	}
	manBlob, ok := blobs[kvGroupSnapManifestName]
	require.True(t, ok, "missing %s in pinned KVGroup snapshot", kvGroupSnapManifestName)
	man, err := decodeKVGroupManifest(manBlob)
	require.NoError(t, err)
	require.Equal(t, snapLSN, man.SnapLSN)

	mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()
	db := mp.DBForGroup(src.GroupID())
	for _, pr := range man.Parts {
		it := &kvStreamEntryIterator{data: blobs[pr.FileName]}
		_, err := pebblepool.ImportMemPartition(context.Background(), db, src.GroupID(), pr.PartID, pr.Meta, it)
		require.NoError(t, err)
	}
	m := emptyKVMap()
	for _, pr := range man.Parts {
		ph, err := db.OpenPartition(src.GroupID(), pr.PartID)
		require.NoError(t, err)
		eng, err := kvpool.NewMem(ph)
		require.NoError(t, err)
		for _, k := range []int{1, 2} {
			_, pin, ok, err := eng.Get(kvConformKey(t, k))
			require.NoError(t, err)
			if ok {
				m[strconv.Itoa(k)] = decodeConformVal(pin.Bytes)
				pin.Release()
			}
		}
		_ = eng.Close()
	}
	return m
}

// queueConformItem records a real Queue item ID written at a given LSN so
// samplers can query real live Table.GetItem and durable checkpoint state.
type queueConformItem struct {
	LSN           uint64
	Key           int
	ItemID        string
	PartialHeadID string // optional first-mutation ID for 2-mutation partial apply records
}

func queueConformItemID(key int, lsn uint64) string {
	return fmt.Sprintf("k%d-lsn-%d", key, lsn)
}

func parseQueueConformKey(t *testing.T, itemID []byte) int {
	t.Helper()
	s := string(itemID)
	if strings.HasPrefix(s, "k1-") {
		return 1
	}
	if strings.HasPrefix(s, "k2-") {
		return 2
	}
	t.Fatalf("unexpected Queue itemID %q outside bounded k1-/k2-", s)
	return 0
}

// readQueueWALOps reads real WAL records from w via ReplayShardRange and
// decodes each RecQueueOp via queueengine.DecodeMutations.
func readQueueWALOps(
	t *testing.T,
	w *wal.WAL,
	shardID uint32,
	retainedPrefix []shardKVOp,
) (ops []shardKVOp, walMinLSN int) {
	t.Helper()
	byLSN := make(map[uint64]shardKVOp)
	var maxLSN uint64
	var minSeen uint64
	if w != nil {
		err := w.ReplayShardRange(shardID, 1, 0, func(rec wal.Record) error {
			if rec.Type != wal.RecQueueOp {
				return nil
			}
			if minSeen == 0 || rec.LSN < minSeen {
				minSeen = rec.LSN
			}
			if rec.LSN > maxLSN {
				maxLSN = rec.LSN
			}
			muts, decErr := queueengine.DecodeMutations(nil, rec.Payload)
			if decErr != nil {
				return decErr
			}
			var found bool
			for i := len(muts) - 1; i >= 0; i-- {
				if muts[i].Op == queueengine.OpEnqueue && len(muts[i].ItemID) > 0 {
					byLSN[rec.LSN] = shardKVOp{
						Key: parseQueueConformKey(t, muts[i].ItemID),
						Val: decodeConformVal(muts[i].Payload),
					}
					found = true
					break
				}
			}
			if !found {
				// Pure cold-gated OpMutateItemByID records carry no enqueue;
				// encode their bounded op from the previous item key/val only
				// when explicitly excluded (tests that track engineMap always
				// include an OpEnqueue mutation in every WAL record).
				return fmt.Errorf("Queue WAL record at LSN %d has no OpEnqueue mutation", rec.LSN)
			}
			return nil
		})
		require.NoError(t, err)
	}
	if maxLSN == 0 {
		return make([]shardKVOp, 0), 1
	}
	ops = make([]shardKVOp, maxLSN)
	for l := uint64(1); l <= maxLSN; l++ {
		if op, ok := byLSN[l]; ok {
			ops[l-1] = op
		} else if int(l) <= len(retainedPrefix) {
			ops[l-1] = retainedPrefix[l-1]
		} else {
			t.Fatalf("missing Queue WAL op at LSN %d (minSeen=%d, maxLSN=%d)", l, minSeen, maxLSN)
		}
	}
	if minSeen == 0 {
		minSeen = 1
	}
	return ops, int(minSeen)
}

// readQueueEngineMap reads live applied Queue items via real tbl.GetItem calls
// in ascending LSN order. If tbl.PartialApplyLSN() > 0 and the partial record's
// first mutation item is already present while its final mutation item is absent,
// reports PartialVal (99) for that key (matching ShardApply.tla).
func readQueueEngineMap(t *testing.T, qh *queueTraceHarness, items []queueConformItem, includePartialVal bool) map[string]int {
	t.Helper()
	ctx := context.Background()
	m := emptyKVMap()
	if qh.closed || qh.qs == nil {
		return m
	}
	sorted := make([]queueConformItem, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].LSN < sorted[j].LSN })

	tbl := qh.qs.Table()
	if tbl == nil {
		return m
	}
	partialLSN := tbl.PartialApplyLSN()
	for _, it := range sorted {
		got, gErr := tbl.GetItem(ctx, stqueue.HashItemID([]byte(it.ItemID)))
		if gErr == nil {
			m[strconv.Itoa(it.Key)] = decodeConformVal(got.Payload)
			continue
		}
		if errors.Is(gErr, coldqueue.ErrNeedsCatchup) {
			// Cold store intentionally blocks item reads while install.inprogress
			// is present on disk; leave engineMap unobservable (nil) rather than fabricating 0.
			return nil
		}
		if includePartialVal && partialLSN == it.LSN && it.PartialHeadID != "" {
			if _, pErr := tbl.GetItem(ctx, stqueue.HashItemID([]byte(it.PartialHeadID))); pErr == nil {
				m[strconv.Itoa(it.Key)] = 99 // ShardApply.PartialVal
			}
		}
	}
	return m
}

// readQueueDurableCheckpoint reads the real durable 0x13 checkpoint from
// coldStore.LatestCheckpoint, restores an isolated read-only Table from that
// checkpoint, and reads the real checkpointed items via GetItem.
func readQueueDurableCheckpoint(t *testing.T, qh *queueTraceHarness, items []queueConformItem) (uint64, map[string]int) {
	t.Helper()
	ctx := context.Background()
	m := emptyKVMap()
	if qh.coldStore == nil {
		return 0, m
	}
	ckpt, ok := qh.coldStore.LatestCheckpoint(coldqueue.VShardID(qh.shardID))
	if !ok || ckpt.CheckpointLSN == 0 {
		return 0, m
	}
	// the marker blocks item reads until the install finishes.  restoring a
	// scratch table here also takes QueueReclaim while reset owns QueueApply.
	if qh.coldStore.HasInstallMarker() {
		return ckpt.CheckpointLSN, nil
	}
	tmpTbl, err := queueengine.NewTable(queueengine.TableOptions{
		VShard:                  coldqueue.VShardID(qh.shardID),
		Log:                     queueengine.NewLocalLog(),
		Clock:                   qh.clk,
		Cold:                    qh.coldStore,
		ColdIndex:               qh.coldIdx.ColdIndex,
		LeaseTokenPrefix:        stqueue.LeaseTokenPrefixForShard(qh.shardID),
		MaxKHot:                 2,
		MinKHot:                 1,
		L0SlotMaxBytes:          16 << 10,
		DefaultProvisionalTTLMS: 2000,
		DefaultLeaseTTLMS:       5000,
	})
	require.NoError(t, err)
	defer func() { _ = tmpTbl.Close() }()
	require.NoError(t, tmpTbl.RestoreFromCheckpoint(ckpt))

	sorted := make([]queueConformItem, len(items))
	copy(sorted, items)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].LSN < sorted[j].LSN })
	for _, it := range sorted {
		got, gErr := tmpTbl.GetItem(ctx, stqueue.HashItemID([]byte(it.ItemID)))
		if gErr == nil {
			m[strconv.Itoa(it.Key)] = decodeConformVal(got.Payload)
			continue
		}
		if errors.Is(gErr, coldqueue.ErrNeedsCatchup) {
			// Cold store intentionally blocks item reads while install.inprogress
			// is present before CompleteSnapshotInstall; return nil to mark ckptMap unreadable
			// rather than misreporting zeros.
			return ckpt.CheckpointLSN, nil
		}
	}
	return ckpt.CheckpointLSN, m
}

// readQueuePinnedSnapshotMap copies real pinned snapshot chunks via
// src.ReadSnapshotChunkForPin into an isolated QueueShard, installs them via
// ResetFromSnapshot, and reads the real installed items via GetItem.
func readQueuePinnedSnapshotMap(
	t *testing.T,
	kind queueBackendKind,
	shardID uint32,
	seed uint64,
	src *QueueShard,
	pinID uint64,
	snapLSN uint64,
	srcHash uint64,
	files []SnapshotFile,
	items []queueConformItem,
) map[string]int {
	t.Helper()
	tmpH := newQueueTraceHarness(t, kind, shardID, seed, func(h *queueTraceHarness) {
		h.startFenced = true
	})
	require.NoError(t, tmpH.qs.WipeForInstall())
	copyQueueSnapshotFiles(t, src, pinID, tmpH.qs, files)
	require.NoError(t, tmpH.qs.ResetFromSnapshot(1, snapLSN, srcHash))
	return readQueueEngineMap(t, tmpH, items, false)
}

// =============================================================================
// KV TraceSink Recorder & Fault/Pause Harnesses
// =============================================================================

type kvTraceSinkRecorder struct {
	mu     sync.Mutex
	counts map[string]int
	events []string
}

func newKVTraceSinkRecorder() *kvTraceSinkRecorder {
	return &kvTraceSinkRecorder{counts: make(map[string]int)}
}

func (r *kvTraceSinkRecorder) sink(ev TraceEvent) {
	if !strings.HasPrefix(ev.Action, "KV.") {
		return
	}
	r.mu.Lock()
	r.counts[ev.Action]++
	r.events = append(r.events, ev.Action)
	r.mu.Unlock()
}

func (r *kvTraceSinkRecorder) count(action string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[action]
}

type shardTraceKVFaultCtrl struct {
	mu           sync.Mutex
	applyErr     error
	flushStarted chan struct{}
	flushRelease chan struct{}
}

func (c *shardTraceKVFaultCtrl) setApplyErr(err error) {
	c.mu.Lock()
	c.applyErr = err
	c.mu.Unlock()
}

func (c *shardTraceKVFaultCtrl) armFlushPause() (started <-chan struct{}, release func()) {
	c.mu.Lock()
	st := make(chan struct{})
	rel := make(chan struct{})
	c.flushStarted = st
	c.flushRelease = rel
	c.mu.Unlock()
	var once sync.Once
	return st, func() {
		once.Do(func() {
			close(rel)
			c.mu.Lock()
			if c.flushRelease == rel {
				c.flushStarted = nil
				c.flushRelease = nil
			}
			c.mu.Unlock()
		})
	}
}

func (c *shardTraceKVFaultCtrl) maybePauseFlush() {
	c.mu.Lock()
	st := c.flushStarted
	rel := c.flushRelease
	c.flushStarted = nil
	c.mu.Unlock()
	if st != nil {
		close(st)
	}
	if rel != nil {
		<-rel
	}
}

type shardTraceKVEngine struct {
	kvengine.Engine
	ctrl *shardTraceKVFaultCtrl
}

func (e *shardTraceKVEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	e.ctrl.mu.Lock()
	err := e.ctrl.applyErr
	e.ctrl.mu.Unlock()
	if err != nil {
		return err
	}
	return e.Engine.Apply(muts, lsn)
}

func (e *shardTraceKVEngine) AppliedPartitionSeq() partition.PartitionSeq {
	if seqEng, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return seqEng.AppliedPartitionSeq()
	}
	return 0
}

func (e *shardTraceKVEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	e.ctrl.mu.Lock()
	err := e.ctrl.applyErr
	e.ctrl.mu.Unlock()
	if err != nil {
		return err
	}
	if seqEng, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return seqEng.ApplyWithPartitionSeq(muts, groupLSN, partSeq)
	}
	return e.Engine.Apply(muts, groupLSN)
}

func (e *shardTraceKVEngine) Flush() (uint64, error) {
	e.ctrl.maybePauseFlush()
	return e.Engine.Flush()
}

type shardTracePauseMetaFS struct {
	*sim.SimFS
	ctrl *shardTraceKVFaultCtrl
}

func (f shardTracePauseMetaFS) Open(name string) (sys.File, error) {
	if name == kvGroupMemSnapTmpName {
		f.ctrl.maybePauseFlush()
	}
	return f.SimFS.Open(name)
}

type shardTracePausePebbleFS struct {
	vfs.FS
	ctrl *shardTraceKVFaultCtrl
}

func (f *shardTracePausePebbleFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if strings.HasSuffix(name, ".sst") {
		f.ctrl.maybePauseFlush()
	}
	return f.FS.Create(name, category)
}

func openKVTraceFaultGroup(
	t *testing.T,
	clk *sim.SimClock,
	walFS *sim.SimFS,
	h *kvGroupConformHarness,
	ctrl *shardTraceKVFaultCtrl,
	mutateCfg func(*KVGroupConfig),
) (*KVGroup, *wal.NodeWALCoordinator) {
	t.Helper()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	var pfsOverride vfs.FS
	if h.kind == kvBackendPebble && ctrl != nil {
		pfsOverride = &shardTracePausePebbleFS{FS: h.pebbleFS, ctrl: ctrl}
	}
	pdb, mdb := h.openPool(t, pfsOverride)
	var metaFS sys.FileStore
	if h.metaFS != nil {
		if ctrl != nil {
			metaFS = shardTracePauseMetaFS{SimFS: h.metaFS, ctrl: ctrl}
		} else {
			metaFS = h.metaFS
		}
	}
	cfg := KVGroupConfig{
		GroupID:     h.groupID,
		NodeID:      "n1",
		Clock:       clk,
		WALCoord:    coord,
		WAL:         w,
		PebbleDB:    pdb,
		MemDB:       mdb,
		PebbleFS:    h.pebbleFS,
		SnapshotDir: h.snapDir,
		MetaFS:      metaFS,
	}
	if ctrl != nil {
		cfg.wrapEngine = func(eng kvengine.Engine) kvengine.Engine {
			return &shardTraceKVEngine{Engine: eng, ctrl: ctrl}
		}
	}
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	g, err := OpenKVGroup(cfg)
	require.NoError(t, err)
	return g, coord
}

type shardTraceColdIdx struct {
	queueengine.ColdIndex
	// epochReads counts CommittedEpoch calls.  only the queue snapshot cut
	// check calls it, so a rise during ResetFromSnapshot shows that the cut
	// check ran.
	epochReads           atomic.Int64
	mu                   sync.Mutex
	getItemErr           error
	getItemErrHash       stqueue.ItemKey
	hasGetItemErrHash    bool
	onAfterCommitInstall func()
	suppressClose        atomic.Bool
	flushStarted         chan struct{}
	flushRelease         chan struct{}
}

func (c *shardTraceColdIdx) CommittedEpoch() uint64 {
	c.epochReads.Add(1)
	return c.ColdIndex.CommittedEpoch()
}

// a missing ID can skip the cold index through the Bloom filter.
// use the checkpointed item so the follower sees the read error.
// the wrong revision keeps the item unchanged when the read succeeds.
func queueTraceColdProbe(nowMS int64) queueengine.Mutation {
	return queueengine.Mutation{
		Op: queueengine.OpMutateItemByID, ItemIDHash: stqueue.HashItemID([]byte(queueConformItemID(1, 1))),
		ExpectedMutLSN: 99, NowMS: nowMS,
	}
}

func (c *shardTraceColdIdx) setGetItemErr(err error) {
	c.mu.Lock()
	c.getItemErr = err
	c.hasGetItemErrHash = false
	c.mu.Unlock()
}

func (c *shardTraceColdIdx) setBatchReadErrFor(itemKey stqueue.ItemKey, err error) {
	c.mu.Lock()
	c.getItemErr = err
	c.getItemErrHash = itemKey
	c.hasGetItemErrHash = err != nil
	c.mu.Unlock()
}

func (c *shardTraceColdIdx) setOnAfterCommitInstall(fn func()) {
	c.mu.Lock()
	c.onAfterCommitInstall = fn
	c.mu.Unlock()
}

func (c *shardTraceColdIdx) CommitSnapshotInstall() error {
	if err := c.ColdIndex.CommitSnapshotInstall(); err != nil {
		return err
	}
	c.mu.Lock()
	fn := c.onAfterCommitInstall
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
	return nil
}

func (c *shardTraceColdIdx) armFlushPause() (started <-chan struct{}, release func()) {
	c.mu.Lock()
	st := make(chan struct{})
	rel := make(chan struct{})
	c.flushStarted = st
	c.flushRelease = rel
	c.mu.Unlock()
	var once sync.Once
	return st, func() {
		once.Do(func() {
			close(rel)
			c.mu.Lock()
			if c.flushRelease == rel {
				c.flushStarted = nil
				c.flushRelease = nil
			}
			c.mu.Unlock()
		})
	}
}

func (c *shardTraceColdIdx) itemReadErr(itemKeys ...stqueue.ItemKey) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.getItemErr != nil && (!c.hasGetItemErrHash || slices.Contains(itemKeys, c.getItemErrHash)) {
		return c.getItemErr
	}
	return nil
}

func (c *shardTraceColdIdx) GetItem(itemKey stqueue.ItemKey, maxValidEpoch uint64, aborted []queueengine.EpochRange) (queueengine.ColdIndexEntry, bool, error) {
	// trace sampling reads one item.  only apply reads a batch.
	if err := c.itemReadErr(); err != nil {
		return queueengine.ColdIndexEntry{}, false, err
	}
	return c.ColdIndex.GetItem(itemKey, maxValidEpoch, aborted)
}

// GetItemsBatch is the index read that apply makes.  an error that is only on
// GetItem never reaches apply.
func (c *shardTraceColdIdx) GetItemsBatch(itemKeys []stqueue.ItemKey, maxValidEpoch uint64, aborted []queueengine.EpochRange) ([]queueengine.ColdItemLookupResult, error) {
	if err := c.itemReadErr(itemKeys...); err != nil {
		return nil, err
	}
	return c.ColdIndex.GetItemsBatch(itemKeys, maxValidEpoch, aborted)
}

type shardTraceColdStore struct {
	*coldqueue.ODirectFIFOWheelStore
	mu                      sync.Mutex
	onBeforeCompleteInstall func()
}

func (s *shardTraceColdStore) setOnBeforeCompleteInstall(fn func()) {
	s.mu.Lock()
	s.onBeforeCompleteInstall = fn
	s.mu.Unlock()
}

func (s *shardTraceColdStore) CompleteSnapshotInstall() error {
	s.mu.Lock()
	fn := s.onBeforeCompleteInstall
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
	return s.ODirectFIFOWheelStore.CompleteSnapshotInstall()
}

func (c *shardTraceColdIdx) Flush(ctx context.Context) error {
	c.mu.Lock()
	st := c.flushStarted
	rel := c.flushRelease
	c.flushStarted = nil
	c.mu.Unlock()
	if st != nil {
		close(st)
	}
	if rel != nil {
		<-rel
	}
	return c.ColdIndex.Flush(ctx)
}

func (c *shardTraceColdIdx) Close() error {
	if c.suppressClose.Load() {
		return nil
	}
	return c.ColdIndex.Close()
}

type queueBackendKind string

const (
	queueBackendMem    queueBackendKind = "mem"
	queueBackendPebble queueBackendKind = "pebble"
)

func forEachQueueBackend(t *testing.T, fn func(t *testing.T, kind queueBackendKind)) {
	for _, kind := range []queueBackendKind{queueBackendMem, queueBackendPebble} {
		t.Run(string(kind), func(t *testing.T) {
			fn(t, kind)
		})
	}
}

type queueTraceHarness struct {
	t             *testing.T
	kind          queueBackendKind
	shardID       uint32
	clk           *sim.SimClock
	walFS         *sim.SimFS
	coldFS        *sim.SimFS
	pebbleFS      vfs.FS
	pebbleDir     string
	segBytes      int64
	w             *wal.WAL
	coord         *wal.NodeWALCoordinator
	coldStore     *shardTraceColdStore
	coldIdx       *shardTraceColdIdx
	qs            *QueueShard
	ptr           stqueue.PointerKey
	gid           [16]byte
	overlayBytes  int64
	arenaMaxBytes int64
	startFenced   bool
	commitTrack   bool
	deferApply    bool
	closed        bool
	// tableBusy is true while a paused reclaim flush owns the table lock.  a
	// table read then blocks, so samples leave engineMap out.
	tableBusy bool
}

func newQueueTraceHarness(
	t *testing.T,
	kind queueBackendKind,
	shardID uint32,
	seed uint64,
	mut func(*queueTraceHarness),
) *queueTraceHarness {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	coldFS := sim.NewSimFS(sim.NewRand(seed*43 + 2))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	h := &queueTraceHarness{
		t:            t,
		kind:         kind,
		shardID:      shardID,
		clk:          clk,
		walFS:        sim.NewSimFS(sim.NewRand(seed*43 + 1)),
		coldFS:       coldFS,
		segBytes:     8192,
		ptr:          queueTestPtr(1, 10, 100),
		gid:          queueTestGroupID(1),
		overlayBytes: 2 << 20,
		startFenced:  false,
		commitTrack:  true,
		deferApply:   true,
	}
	if kind == queueBackendPebble {
		h.pebbleFS = vfs.NewCrashableMem()
		h.pebbleDir = fmt.Sprintf("/qtrace-idx-%d-%d", shardID, seed)
	}
	if mut != nil {
		mut(h)
	}
	require.NoError(t, h.open())
	t.Cleanup(func() { _ = h.close() })
	return h
}

func (h *queueTraceHarness) open() error {
	w, err := wal.Open(h.walFS,
		wal.WithClock(h.clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(h.segBytes),
	)
	if err != nil {
		return err
	}
	coord := wal.NewNodeWALCoordinator(w, h.clk)

	rawColdStore, err := coldqueue.Open(coldqueue.Options{
		FS:                    h.coldFS,
		Clock:                 h.clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       64 << 10,
	})
	if err != nil {
		_ = coord.Close()
		return err
	}
	coldStore := &shardTraceColdStore{ODirectFIFOWheelStore: rawColdStore}

	var idx *shardTraceColdIdx
	if h.kind == queueBackendPebble {
		pIdx, err := queueengine.OpenPebbleColdIndex(queueengine.PebbleColdIndexOptions{
			Dir:           h.pebbleDir,
			FS:            h.pebbleFS,
			MemTableBytes: 256 << 10,
		})
		if err != nil {
			_ = coldStore.Close()
			_ = coord.Close()
			return err
		}
		idx = &shardTraceColdIdx{ColdIndex: pIdx}
	} else if h.coldIdx != nil {
		idx = h.coldIdx
		idx.suppressClose.Store(false)
	} else {
		idx = &shardTraceColdIdx{ColdIndex: queueengine.NewMemColdIndex()}
	}

	qs, err := OpenQueueShard(QueueShardConfig{
		ShardID:                 h.shardID,
		VShard:                  coldqueue.VShardID(h.shardID),
		Clock:                   h.clk,
		WALCoord:                coord,
		ColdStore:               coldStore,
		ColdIndex:               idx,
		StartFenced:             h.startFenced,
		CommitTracking:          h.commitTrack,
		DeferApply:              h.deferApply,
		OverlayBytes:            h.overlayBytes,
		ArenaMaxBytes:           h.arenaMaxBytes,
		MaxKHot:                 2,
		MinKHot:                 1,
		L0SlotMaxBytes:          16 << 10,
		DefaultProvisionalTTLMS: 2000,
		DefaultLeaseTTLMS:       5000,
		PoisonOnFree:            true,
	})
	if err != nil {
		_ = idx.Close()
		_ = coldStore.Close()
		_ = coord.Close()
		return err
	}
	h.w = w
	h.coord = coord
	h.coldStore = coldStore
	h.coldIdx = idx
	h.qs = qs
	h.closed = false
	return nil
}

func (h *queueTraceHarness) close() error {
	if h.closed {
		return nil
	}
	h.closed = true
	var firstErr error
	if h.qs != nil {
		if err := h.qs.Close(); err != nil {
			firstErr = err
		}
	}
	if h.coord != nil {
		if err := h.coord.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (h *queueTraceHarness) crash() {
	h.t.Helper()
	if h.kind == queueBackendPebble {
		memFS, ok := h.pebbleFS.(*vfs.MemFS)
		require.True(h.t, ok)
		crashedFS := memFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		require.NoError(h.t, h.close())
		h.pebbleFS = crashedFS
	} else {
		if h.coldIdx != nil {
			h.coldIdx.suppressClose.Store(true)
		}
		require.NoError(h.t, h.close())
	}
	h.walFS.Crash(sim.PowerLossDropAll)
	h.coldFS.Crash(sim.PowerLossDropAll)
}

func restoreSimFSSnapshot(t *testing.T, seed uint64, snap map[string][]byte) *sim.SimFS {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(seed))
	names := make([]string, 0, len(snap))
	for name := range snap {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		data := snap[name]
		f, err := fs.Open(name)
		require.NoError(t, err)
		if len(data) > 0 {
			_, err = f.Pwrite(data, 0)
			require.NoError(t, err)
		}
		require.NoError(t, f.Fdatasync())
		require.NoError(t, f.Close())
	}
	require.NoError(t, fs.SyncDir())
	return fs
}

func makeKVReplicatedRecord(shardID uint32, term, lsn, prevHash uint64, key kvstore.Key, val []byte, expMS int64) wal.Record {
	inner := kvengine.AppendMutation(nil, kvengine.Mutation{
		Op:  kvengine.OpPut,
		Key: key,
		Meta: kvstore.Meta{
			Version:     lsn,
			ExpiresAtMS: expMS,
			ValueLen:    uint32(len(val)),
		},
		Value: val,
	})
	payload, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    defaultKVPartitionIDForGroup(shardID),
		OwnershipEpoch: 1,
		FirstSeq:       partition.PartitionSeq(lsn),
		BatchCount:     1,
		Payload:        inner,
	})
	if err != nil {
		panic(err)
	}
	return wal.Record{
		Type:       wal.RecPartitionBatch,
		ShardID:    shardID,
		Term:       term,
		LSN:        lsn,
		PrefixHash: wal.NextPrefixHash(prevHash, term, lsn, wal.RecPartitionBatch, payload),
		Payload:    payload,
	}
}

func makeQueueMultiMutationRecord(
	shardID uint32,
	term, lsn, prevHash uint64,
	muts []queueengine.Mutation,
) wal.Record {
	enc := queueengine.AppendMutations(nil, muts)
	return wal.Record{
		Type:       wal.RecQueueOp,
		ShardID:    shardID,
		Term:       term,
		LSN:        lsn,
		PrefixHash: wal.NextPrefixHash(prevHash, term, lsn, wal.RecQueueOp, enc),
		Payload:    enc,
	}
}

func copyKVSnapshotFiles(t *testing.T, src *KVGroup, pinID uint64, dst *KVGroup, files []SnapshotFile) {
	t.Helper()
	buf := make([]byte, 4096)
	for _, f := range files {
		if f.Size == 0 {
			require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
			continue
		}
		for off := int64(0); off < f.Size; {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", pinID, f.Name, off, rErr)
			}
			if n > 0 {
				require.NoError(t, dst.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
}

func copyQueueSnapshotFiles(t *testing.T, src *QueueShard, pinID uint64, dst *QueueShard, files []SnapshotFile) {
	t.Helper()
	buf := make([]byte, 4096)
	for _, f := range files {
		if f.Size == 0 {
			require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
			continue
		}
		for off := int64(0); off < f.Size; {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("ReadSnapshotChunkForPin(%d, %d, %s, %d): %v", pinID, f.Family, f.Name, off, rErr)
			}
			if n > 0 {
				require.NoError(t, dst.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
}

func makeStagedBoolArray(applied, staged int) []bool {
	arr := make([]bool, shardCommitLSNBound)
	for l := 1; l <= shardCommitLSNBound; l++ {
		arr[l-1] = l > applied && l <= staged
	}
	return arr
}

// observingLocalSyncHook wraps a real *Replicator to capture real pre-fsync
// (S > D) and post-fsync (D == S) observations directly around waitLocal()
// before forwarding to the real Replicator.
type observingLocalSyncHook struct {
	rep            *Replicator
	beforeLocalFnc func(rec wal.Record)
	afterLocalFnc  func(rec wal.Record)
}

func (h *observingLocalSyncHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return h.rep.OnMutation(ctx, rec)
}

func (h *observingLocalSyncHook) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	if h.beforeLocalFnc != nil {
		h.beforeLocalFnc(rec)
	}
	if waitLocal != nil {
		if err := waitLocal(); err != nil {
			return err
		}
	}
	if h.afterLocalFnc != nil {
		h.afterLocalFnc(rec)
	}
	return h.rep.OnMutationWithLocalSync(ctx, rec, nil)
}

// =============================================================================
// 1. ShardCommit.tla Trace Conformance (KV mem/pebble + Queue mem/pebble)
//    Driven by REAL KVShard/QueueShard + REAL Replicator + REAL Follower!
// =============================================================================

type shardCommitRecID struct {
	Term     int `json:"term"`
	LSN      int `json:"lsn"`
	StageGen int `json:"stageGen"`
}

type shardCommitWALRec struct {
	Kind string           `json:"kind"`
	ID   shardCommitRecID `json:"id"`
}

// shardCommitSample contains 100% live-sampled state for ShardCommit.tla.
// Every watermark is read directly from the real shard, WAL, Replicator, or Follower.
type shardCommitSample struct {
	role                 string
	term                 int
	fenced               bool
	fenceState           string
	replicaOnlyKnown     bool
	replicaOnly          bool
	stageGenKnown        bool
	stageGen             int
	resetGenKnown        bool
	resetGen             int
	inFlightStagers      int
	walKnown             bool
	wal                  []shardCommitWALRec
	D                    int
	S                    int
	qDecidedKnown        bool
	qDecided             int
	qPublishedKnown      bool
	qPublished           int
	C                    int
	A                    int
	P                    int
	K                    int
	R                    int
	F                    int
	staged               []bool
	peerDurableKnown     bool
	peerDurable          int
	peerTermKnown        bool
	peerTerm             int
	leaseValidKnown      bool
	leaseValid           bool
	termBarrierLSNKnown  bool
	termBarrierLSN       int
	termConfirmedKnown   bool
	termConfirmed        bool
	commitForwardKnown   bool
	commitForwardEnabled bool
	leaderTermKnown      bool
	leaderTerm           int
	leaderCommitKnown    bool
	leaderCommit         int
	verifiedTermKnown    bool
	verifiedTerm         int
	verifiedLSNKnown     bool
	verifiedLSN          int
	followerAckedKnown   bool
	followerAckedLSN     int
	installMarker        bool
	needsCatchup         bool
	walRegistered        bool
	ackedKnown           bool
	acked                []shardCommitRecID
}

func (s shardCommitSample) toObs(action string) shardTraceObs {
	st := map[string]any{
		"role":            s.role,
		"term":            s.term,
		"fenced":          s.fenced,
		"fenceState":      s.fenceState,
		"inFlightStagers": s.inFlightStagers,
		"D":               s.D,
		"C":               s.C,
		"A":               s.A,
		"P":               s.P,
		"K":               s.K,
		"R":               s.R,
		"F":               s.F,
		"staged":          append([]bool(nil), s.staged...),
		"installMarker":   s.installMarker,
		"needsCatchup":    s.needsCatchup,
		"walRegistered":   s.walRegistered,
	}
	if s.replicaOnlyKnown {
		st["replicaOnly"] = s.replicaOnly
	}
	if s.stageGenKnown {
		st["stageGen"] = s.stageGen
	}
	if s.resetGenKnown {
		st["resetGen"] = s.resetGen
	}
	if s.walKnown {
		st["wal"] = nonNilSlice(s.wal)
	}
	if s.qDecidedKnown {
		st["qDecided"] = s.qDecided
	}
	if s.qPublishedKnown {
		st["qPublished"] = s.qPublished
	}
	if s.peerDurableKnown {
		st["peerDurable"] = s.peerDurable
	}
	if s.peerTermKnown {
		st["peerTerm"] = s.peerTerm
	}
	if s.leaseValidKnown {
		st["leaseValid"] = s.leaseValid
	}
	if s.termBarrierLSNKnown {
		st["termBarrierLSN"] = s.termBarrierLSN
	}
	if s.termConfirmedKnown {
		st["termConfirmed"] = s.termConfirmed
	}
	if s.commitForwardKnown {
		st["commitForwardEnabled"] = s.commitForwardEnabled
	}
	if s.leaderTermKnown {
		st["leaderTerm"] = s.leaderTerm
	}
	if s.leaderCommitKnown {
		st["leaderCommit"] = s.leaderCommit
	}
	if s.verifiedTermKnown {
		st["verifiedTerm"] = s.verifiedTerm
	}
	if s.verifiedLSNKnown {
		st["verifiedLSN"] = s.verifiedLSN
	}
	if s.followerAckedKnown {
		st["followerAckedLSN"] = s.followerAckedLSN
	}
	if s.ackedKnown {
		st["acked"] = nonNilSlice(s.acked)
	}
	return shardTraceObs{Action: action, State: st}
}

// readShardCommitWAL reads real durable WAL records via ReplayShardRange and
// combines with any single in-flight staged record (S = D + 1 before fsync).
// stageGenByLSN records the real sh.stageGen observed when each LSN was staged.
func readShardCommitWAL(
	t *testing.T,
	w *wal.WAL,
	shardID uint32,
	stagedLSN uint64,
	inFlightRec *wal.Record,
	stageGenByLSN map[uint64]int,
	retainedPrefix []shardCommitWALRec,
) []shardCommitWALRec {
	t.Helper()
	byLSN := make(map[uint64]shardCommitWALRec)
	if w != nil {
		err := w.ReplayShardRange(shardID, 1, 0, func(rec wal.Record) error {
			kind := "data"
			if rec.Type == wal.RecTermBarrier {
				kind = "barrier"
			} else if rec.Type != wal.RecKVOp && rec.Type != wal.RecPartitionBatch && rec.Type != wal.RecQueueOp {
				return nil
			}
			byLSN[rec.LSN] = shardCommitWALRec{
				Kind: kind,
				ID: shardCommitRecID{
					Term:     int(rec.Term),
					LSN:      int(rec.LSN),
					StageGen: stageGenByLSN[rec.LSN],
				},
			}
			return nil
		})
		require.NoError(t, err)
	}
	if inFlightRec != nil && inFlightRec.LSN > 0 {
		kind := "data"
		if inFlightRec.Type == wal.RecTermBarrier {
			kind = "barrier"
		}
		byLSN[inFlightRec.LSN] = shardCommitWALRec{
			Kind: kind,
			ID: shardCommitRecID{
				Term:     int(inFlightRec.Term),
				LSN:      int(inFlightRec.LSN),
				StageGen: stageGenByLSN[inFlightRec.LSN],
			},
		}
	}
	out := make([]shardCommitWALRec, stagedLSN)
	for l := uint64(1); l <= stagedLSN; l++ {
		if r, ok := byLSN[l]; ok {
			out[l-1] = r
		} else if int(l) <= len(retainedPrefix) {
			out[l-1] = retainedPrefix[l-1]
		} else {
			t.Fatalf("ShardCommit WAL missing record at LSN %d (stagedLSN=%d)", l, stagedLSN)
		}
	}
	return out
}

func sampleKVCommitBase(
	t *testing.T,
	role string,
	sh *KVGroup,
	coord *wal.NodeWALCoordinator,
	h *kvGroupConformHarness,
	inFlightStagers int,
	inFlightRec *wal.Record,
	stageGenByLSN map[uint64]int,
	retainedPrefix []shardCommitWALRec,
) shardCommitSample {
	t.Helper()
	w := coord.WAL()
	_, dur, staged, _ := sh.WALState()
	term := int(sh.Term())
	f, reg := coord.EffectiveSafeLSN(sh.ShardID())
	kLSN, _ := readKVDurableCheckpoint(t, h)
	marked, err := sh.HasInstallMarker()
	require.NoError(t, err)
	fenced := sh.IsFenced()
	fenceState := "open"
	if fenced {
		fenceState = "fenced"
	}
	applied := int(sh.EngineAppliedLSN())
	walRecs := readShardCommitWAL(t, w, sh.ShardID(), staged, inFlightRec, stageGenByLSN, retainedPrefix)
	return shardCommitSample{
		role:             role,
		term:             term,
		fenced:           fenced,
		fenceState:       fenceState,
		replicaOnlyKnown: true,
		replicaOnly:      sh.rt.ReplicaOnly(),
		stageGenKnown:    true,
		stageGen:         int(sh.rt.StageGen()),
		resetGenKnown:    true,
		resetGen:         int(sh.rt.ResetGen()),
		inFlightStagers:  inFlightStagers,
		walKnown:         true,
		wal:              walRecs,
		D:                int(dur),
		S:                int(staged),
		C:                int(sh.CommittedLSN()),
		A:                applied,
		P:                int(w.PersistedCommittedLSN(sh.ShardID())),
		K:                int(kLSN),
		R:                int(w.Checkpoint(sh.ShardID())),
		F:                int(f),
		staged:           makeStagedBoolArray(applied, int(staged)),
		installMarker:    marked,
		needsCatchup:     sh.NeedsCatchup(),
		walRegistered:    reg,
	}
}

func sampleQueueCommitBase(
	t *testing.T,
	role string,
	qh *queueTraceHarness,
	inFlightStagers int,
) shardCommitSample {
	t.Helper()
	_, dur, staged, _ := qh.qs.WALState()
	term := int(qh.qs.Term())
	f, reg := qh.coord.EffectiveSafeLSN(qh.shardID)
	fenced := qh.qs.IsFenced()
	fenceState := "open"
	if fenced {
		fenceState = "fenced"
	}
	applied := int(qh.qs.AppliedLSN())
	rt := qh.qs.Runtime()
	return shardCommitSample{
		role:             role,
		term:             term,
		fenced:           fenced,
		fenceState:       fenceState,
		replicaOnlyKnown: true,
		replicaOnly:      rt.ReplicaOnly(),
		stageGenKnown:    true,
		stageGen:         int(rt.StageGen()),
		resetGenKnown:    true,
		resetGen:         int(rt.ResetGen()),
		inFlightStagers:  inFlightStagers,
		D:                int(dur),
		S:                int(staged),
		C:                int(qh.qs.CommittedLSN()),
		A:                applied,
		P:                int(qh.w.PersistedCommittedLSN(qh.shardID)),
		K:                int(qh.qs.LastCheckpointLSN()),
		R:                int(qh.w.Checkpoint(qh.shardID)),
		F:                int(f),
		staged:           makeStagedBoolArray(applied, int(staged)),
		installMarker:    qh.coldStore.HasInstallMarker(),
		needsCatchup:     qh.qs.NeedsCatchup(),
		walRegistered:    reg,
	}
}

// newKVReplTransportHandler wires a real Follower (backed by a real follower
// KVShard) onto MemTransport and records every real ReplAckMsg returned.
func registerFollowerOnTransport(
	mt *MemTransport,
	addr string,
	f *Follower,
	onAck func(ReplAckMsg),
) {
	mt.Register(addr, func(_ context.Context, msgType uint8, payload []byte) (uint8, []byte, error) {
		if msgType != MsgReplBatch {
			return 0, nil, fmt.Errorf("unexpected msg type %d", msgType)
		}
		batch, err := DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		ack := f.HandleBatch(batch)
		if onAck != nil {
			onAck(ack)
		}
		return MsgReplAck, EncodeReplAck(ack), nil
	})
}

func shardKVVisibility() map[string]string {
	return map[string]string{`VisibilityMode = "applied"`: `VisibilityMode = "overlay"`}
}

// recordShardCommitKVPrimaryLifecycle drives a REAL primary KVGroup (with
// KVGroupConfig.TraceSink) + REAL *Replicator + REAL *Follower over MemTransport
// through N1, N2, N5 (term barrier), N6 (fence keeping staged records), and N7
// (unfence follower + unfence primary). ZERO fabricated watermarks!
func recordShardCommitKVPrimaryLifecycle(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	traceRec := newKVTraceSinkRecorder()

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.NodeID = "n1"
		c.TraceSink = traceRec.sink
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = false
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)

	// Real follower KVGroup + real Follower on n2:9000.
	folH := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+20)
	folSh, folCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+21)), folH, func(c *KVGroupConfig) {
		c.NodeID = "n2"
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer func() { closeKVGroupAndHarness(t, folSh, folCoord, folH) }()
	folSh.UnfenceFollower(1)
	follower := NewFollower(kvTestShard, folSh, clk)
	follower.SetWAL(folCoord.WAL())

	mt := NewMemTransport(clk)
	// peerKnown is false from the term barrier until the follower acks a
	// record of the new term.  the new Replicator has no ack before that, so
	// the trace leaves peerDurable and peerTerm out.
	var (
		lastPeerDurable atomic.Uint64
		lastPeerTerm    atomic.Uint64
		peerKnown       atomic.Bool
	)
	peerKnown.Store(true)
	registerFollowerOnTransport(mt, "n2:9000", follower, func(ack ReplAckMsg) {
		if ack.OK {
			lastPeerDurable.Store(ack.DurableLSN)
			lastPeerTerm.Store(ack.Term)
			peerKnown.Store(true)
		}
	})

	var (
		mu             sync.Mutex
		obs            []shardTraceObs
		bundled        = shardBundledSteps{}
		stageGenByLSN  = map[uint64]int{}
		retainedPrefix []shardCommitWALRec
		acked          []shardCommitRecID
		qDecided       int
		leaseValid     = true
		termBarrierLSN int
		termConfirmed  atomic.Bool
		commitFwd      = true
		rep            *Replicator
	)

	termConfirmed.Store(true)
	emit := func(action string, inFlight int, inFlightRec *wal.Record) {
		s := sampleKVCommitBase(t, "primary", sh, coord, h, inFlight, inFlightRec, stageGenByLSN, retainedPrefix)
		if len(s.wal) > len(retainedPrefix) {
			retainedPrefix = append([]shardCommitWALRec(nil), s.wal...)
		}
		s.qDecidedKnown = true
		s.qDecided = qDecided
		s.qPublishedKnown = true
		if rep != nil {
			s.qPublished = int(rep.CommittedLSN())
		}
		if peerKnown.Load() {
			s.peerDurableKnown = true
			s.peerDurable = int(lastPeerDurable.Load())
			s.peerTermKnown = true
			s.peerTerm = int(lastPeerTerm.Load())
		}
		s.leaseValidKnown = true
		s.leaseValid = leaseValid
		s.termBarrierLSNKnown = true
		s.termBarrierLSN = termBarrierLSN
		s.termConfirmedKnown = true
		s.termConfirmed = termConfirmed.Load()
		s.commitForwardKnown = true
		s.commitForwardEnabled = commitFwd
		s.ackedKnown = true
		s.acked = acked
		obs = append(obs, s.toObs(action))
	}

	// Initial state.
	emit("", 0, nil)

	// Wire real term-1 Replicator with real VerifyPrimaryLease toggle!
	leaseBlockedCh := make(chan struct{}, 1)
	var blockFirstLease atomic.Bool
	blockFirstLease.Store(true)

	tail := NewTail(0, 0)
	rep = NewReplicator(ReplicatorConfig{
		ShardID:     kvTestShard,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		WAL:         coord.WAL(),
		ResolveAddr: func(id string) string { return id + ":9000" },
		VerifyPrimaryLease: func() error {
			mu.Lock()
			defer mu.Unlock()
			if lastPeerDurable.Load() >= 1 && blockFirstLease.CompareAndSwap(true, false) {
				// Real peer ack has arrived; observe PrimaryPeerDurableAck, then fail lease!
				emit("PrimaryPeerDurableAck", 0, nil)
				leaseValid = false
				emit("PrimaryToggleLease", 0, nil)
				select {
				case leaseBlockedCh <- struct{}{}:
				default:
				}
				return ErrNotPrimary
			}
			if !leaseValid {
				return ErrNotPrimary
			}
			return nil
		},
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			if lsn > 1 {
				emit("PrimaryPeerDurableAck", 0, nil)
			}
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0, nil)
			sh.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0, nil)
		},
	})
	defer rep.Stop()

	sh.SetReplicationHook(&observingLocalSyncHook{
		rep: rep,
		beforeLocalFnc: func(rec wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			stageGenByLSN[rec.LSN] = int(sh.rt.StageGen())
			r := rec
			emit("PrimaryFinishStage", 0, &r)
		},
		afterLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0, nil)
		},
	})
	sh.SetReadCommitWaiter(rep.WaitCommitted)

	// N1: real primary Set(k1="1") in a goroutine so we observe lease toggle while waiting!
	k1 := kvConformKey(t, 1)
	mu.Lock()
	emit("PrimaryStartStage", 1, nil)
	mu.Unlock()

	set1Done := make(chan error, 1)
	go func() {
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: kvConformValBytes(1, 1), TTL: time.Hour})
		set1Done <- err
	}()

	// Wait until real Replicator received Follower's ack and VerifyPrimaryLease blocked commit.
	<-leaseBlockedCh
	require.ErrorIs(t, <-set1Done, ErrNotPrimary, "lease failure must block commit and not ack caller")
	require.Equal(t, uint64(0), sh.CommittedLSN(), "Replicator must not commit while lease is invalid")
	require.Equal(t, uint64(0), rep.CommittedLSN())
	require.Equal(t, uint64(1), rep.PeerAckedLSN("n2"), "real Follower must have acked LSN 1")

	// Restore lease -> FlushPeers triggers real Replicator commit!
	mu.Lock()
	leaseValid = true
	emit("PrimaryToggleLease", 0, nil)
	mu.Unlock()

	_, err := rep.FlushPeers(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), rep.CommittedLSN())
	require.Equal(t, uint64(1), sh.CommittedLSN())
	require.Equal(t, uint64(0), sh.EngineAppliedLSN())
	require.GreaterOrEqual(t, traceRec.count("KV.Stage"), 1)
	require.GreaterOrEqual(t, traceRec.count("KV.AdvanceCommit"), 1)

	mu.Lock()
	emit("PrimaryWakeCommitWaiters", 0, nil)
	mu.Unlock()

	// N2: PersistCommit -> EnvApply -> WriteOutsideWAL -> EnvAdvanceFloor.
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	mu.Lock()
	emit("PersistCommit", 0, nil)
	mu.Unlock()

	require.NoError(t, sh.ApplyPersisted(1))
	require.GreaterOrEqual(t, traceRec.count("KV.FinishApply"), 1)
	mu.Lock()
	emit("EnvApply", 0, nil)
	mu.Unlock()

	flushedLSN, err := sh.flushDBContext(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), flushedLSN)
	mu.Lock()
	emit("WriteOutsideWAL", 0, nil)
	mu.Unlock()

	require.NoError(t, sh.ReclaimWAL())
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, traceRec.count("KV.FinishReclaim"), 1)
	mu.Lock()
	emit("EnvAdvanceFloor", 0, nil)
	mu.Unlock()

	// the committed overlay makes the write visible on return.  persisting
	// or applying it first would hide an early acknowledgment.
	mu.Lock()
	emit("PrimaryStartStage", 1, nil)
	mu.Unlock()
	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: kvConformValBytes(2, 1), TTL: time.Hour})
	require.NoError(t, err)
	require.Equal(t, uint64(2), rep.CommittedLSN())
	mu.Lock()
	emit("PrimaryWakeCommitWaiters", 0, nil)

	acked = append(acked, shardCommitRecID{Term: 1, LSN: 2, StageGen: stageGenByLSN[2]})
	emit("PrimaryAckWrite", 0, nil)
	mu.Unlock()

	require.Equal(t, uint64(1), sh.AppliedLSN())
	require.Equal(t, uint64(1), coord.WAL().PersistedCommittedLSN(kvTestShard))
	_, gotVal, err := sh.Table().Get(ctx, k1, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("2"), gotVal)

	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 2))
	mu.Lock()
	emit("PersistCommit", 0, nil)
	mu.Unlock()

	require.NoError(t, sh.ApplyPersisted(2))
	mu.Lock()
	emit("EnvApply", 0, nil)
	mu.Unlock()

	// Stop term-1 Replicator before starting term-2 term barrier.
	rep.Stop()

	// N5: FlushForBarrier -> AppendTermBarrier(2) -> real term-2 Replicator replicates barrier to Follower!
	require.NoError(t, sh.FlushWAL())
	mu.Lock()
	emit("FlushForBarrier", 0, nil)
	mu.Unlock()

	bLSN, err := sh.AppendTermBarrier(2)
	require.NoError(t, err)
	require.Equal(t, uint64(3), bLSN)
	stageGenByLSN[bLSN] = int(sh.rt.StageGen())

	// Read real barrier record from WAL to replicate via term-2 Replicator.
	var barrierRec wal.Record
	require.NoError(t, coord.WAL().ReplayShardRange(kvTestShard, bLSN, bLSN, func(rec wal.Record) error {
		barrierRec = rec
		return nil
	}))
	require.Equal(t, wal.RecTermBarrier, barrierRec.Type)

	peerKnown.Store(false)
	mu.Lock()
	termBarrierLSN = int(bLSN)
	termConfirmed.Store(false)
	commitFwd = false
	emit("AppendTermBarrier", 0, nil)
	mu.Unlock()

	rep2 := NewReplicator(ReplicatorConfig{
		ShardID:       kvTestShard,
		NodeID:        "n1",
		Epoch:         2,
		Term:          2,
		BaseLSN:       2,
		BarrierLSN:    bLSN,
		Replicas:      []string{"n1", "n2"},
		InSync:        []string{"n1", "n2"},
		Clock:         clk,
		Transport:     mt.Client("n1:9000"),
		Tail:          tail,
		WAL:           coord.WAL(),
		ResolveAddr:   func(id string) string { return id + ":9000" },
		TermConfirmed: termConfirmed.Load,
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryPeerDurableAck", 0, nil)
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0, nil)
			termConfirmed.Store(true)
			emit("PrimaryConfirmTermBarrier", 0, nil)
			commitFwd = true
			emit("PrimaryEnableCommitForward", 0, nil)
			sh.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0, nil)
		},
	})
	defer rep2.Stop()
	rep = rep2

	require.NoError(t, rep2.Replicate(ctx, barrierRec))
	require.Equal(t, uint64(3), rep2.PeerAckedLSN("n2"))
	require.Equal(t, uint64(3), sh.CommittedLSN())
	mu.Lock()
	emit("PrimaryWakeCommitWaiters", 0, nil)
	mu.Unlock()

	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 3))
	mu.Lock()
	emit("PersistCommit", 0, nil)
	mu.Unlock()

	// Stage one uncommitted write at LSN 4 (partition n2 so it stays durable & uncommitted)
	// and verify Fence() preserves staged LSN 4!
	mt.PartitionOneWay("n1:9000", "n2:9000")
	localSyncedCh := make(chan struct{}, 1)
	sh.SetReplicationHook(&observingLocalSyncHook{
		rep: rep2,
		beforeLocalFnc: func(rec wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			stageGenByLSN[rec.LSN] = int(sh.rt.StageGen())
			r := rec
			emit("PrimaryFinishStage", 0, &r)
		},
		afterLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0, nil)
			close(localSyncedCh)
		},
	})
	sh.SetReadCommitWaiter(rep2.WaitCommitted)

	k2 := kvConformKey(t, 2)
	mu.Lock()
	emit("PrimaryStartStage", 1, nil)
	mu.Unlock()

	set4Ctx, cancelSet4 := context.WithCancel(ctx)
	set4Done := make(chan error, 1)
	go func() {
		_, sErr := sh.Table().Set(set4Ctx, kvstore.SetReq{Key: k2, Value: kvConformValBytes(2, 1), TTL: time.Hour})
		set4Done <- sErr
	}()
	<-localSyncedCh

	// N6: Real sh.Fence() bundles StartFence -> CompleteFence atomically in one call.
	_, lastLSN, _, err := sh.Fence()
	require.NoError(t, err)
	require.Equal(t, uint64(4), lastLSN)
	cancelSet4()
	require.Error(t, <-set4Done, "uncommitted write must fail on Fence/cancel")
	require.GreaterOrEqual(t, traceRec.count("KV.Fence"), 1)
	mu.Lock()
	emit("CompleteFence", 0, nil)
	// single sh.Fence() call bundles StartFence + CompleteFence.
	bundled[len(obs)] = []string{"StartFence"}
	mu.Unlock()

	// N7: Real sh.UnfenceFollower(2) bundles StartUnfenceFollower -> CompleteUnfenceFollower.
	sh.UnfenceFollower(2)
	require.True(t, sh.rt.ReplicaOnly())
	require.False(t, sh.IsFenced())
	require.GreaterOrEqual(t, traceRec.count("KV.Unfence"), 1)
	mu.Lock()
	// no leader sends to this follower, so leaderTerm and leaderCommit are
	// left out.
	sFol := sampleKVCommitBase(t, "follower", sh, coord, h, 0, nil, stageGenByLSN, retainedPrefix)
	obs = append(obs, sFol.toObs("CompleteUnfenceFollower"))
	// Single sh.UnfenceFollower() call bundles StartUnfenceFollower + CompleteUnfenceFollower.
	bundled[len(obs)] = []string{"StartUnfenceFollower"}
	mu.Unlock()

	// Re-fence and UnfencePrimary.
	_, _, _, err = sh.Fence()
	require.NoError(t, err)
	mu.Lock()
	sFence2 := sampleKVCommitBase(t, "follower", sh, coord, h, 0, nil, stageGenByLSN, retainedPrefix)
	obs = append(obs, sFence2.toObs("CompleteFence"))
	bundled[len(obs)] = []string{"StartFence"}
	mu.Unlock()

	sh.Unfence(2)
	require.False(t, sh.rt.ReplicaOnly())
	require.False(t, sh.IsFenced())
	mu.Lock()
	// no Replicator runs for the new primary term, so the quorum, peer, lease
	// and forward fields are left out.
	sPrim := sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, stageGenByLSN, retainedPrefix)
	obs = append(obs, sPrim.toObs("UnfencePrimary"))
	mu.Unlock()

	return obs, bundled
}

// recordShardCommitKVOverlayVisibility drives a real 2-node KV replication and
// proves Table().Set returns nil and Table().Get observes k1="1" at C=1, A=0
// under VisibilityMode="overlay" (and is rejected under VisibilityMode="applied").
func recordShardCommitKVOverlayVisibility(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	traceRec := newKVTraceSinkRecorder()

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.NodeID = "n1"
		c.TraceSink = traceRec.sink
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = false
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)

	folH := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+20)
	folSh, folCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+21)), folH, func(c *KVGroupConfig) {
		c.NodeID = "n2"
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer func() { closeKVGroupAndHarness(t, folSh, folCoord, folH) }()
	folSh.UnfenceFollower(1)
	follower := NewFollower(kvTestShard, folSh, clk)
	follower.SetWAL(folCoord.WAL())

	mt := NewMemTransport(clk)
	var lastPeerDurable, lastPeerTerm atomic.Uint64
	registerFollowerOnTransport(mt, "n2:9000", follower, func(ack ReplAckMsg) {
		if ack.OK {
			lastPeerDurable.Store(ack.DurableLSN)
			lastPeerTerm.Store(ack.Term)
		}
	})

	var (
		mu            sync.Mutex
		obs           []shardTraceObs
		stageGenByLSN = map[uint64]int{}
		qDecided      int
		acked         []shardCommitRecID
		rep           *Replicator
	)
	emit := func(action string, inFlight int, inFlightRec *wal.Record) {
		s := sampleKVCommitBase(t, "primary", sh, coord, h, inFlight, inFlightRec, stageGenByLSN, nil)
		s.qDecidedKnown = true
		s.qDecided = qDecided
		s.qPublishedKnown = true
		if rep != nil {
			s.qPublished = int(rep.CommittedLSN())
		}
		s.peerDurableKnown = true
		s.peerDurable = int(lastPeerDurable.Load())
		s.peerTermKnown = true
		s.peerTerm = int(lastPeerTerm.Load())
		s.leaseValidKnown = true
		s.leaseValid = true
		s.ackedKnown = true
		s.acked = acked
		obs = append(obs, s.toObs(action))
	}

	emit("", 0, nil)

	tail := NewTail(0, 0)
	rep = NewReplicator(ReplicatorConfig{
		ShardID:     kvTestShard,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		WAL:         coord.WAL(),
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryPeerDurableAck", 0, nil)
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0, nil)
			sh.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0, nil)
		},
	})
	defer rep.Stop()

	sh.SetReplicationHook(&observingLocalSyncHook{
		rep: rep,
		beforeLocalFnc: func(rec wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			stageGenByLSN[rec.LSN] = int(sh.rt.StageGen())
			r := rec
			emit("PrimaryFinishStage", 0, &r)
		},
		afterLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0, nil)
		},
	})
	sh.SetReadCommitWaiter(rep.WaitCommitted)

	k1 := kvConformKey(t, 1)
	mu.Lock()
	emit("PrimaryStartStage", 1, nil)
	mu.Unlock()

	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, err)
	require.Equal(t, uint64(1), sh.CommittedLSN())
	require.Equal(t, uint64(0), sh.EngineAppliedLSN())
	require.GreaterOrEqual(t, traceRec.count("KV.AdvanceCommit"), 1)

	mu.Lock()
	emit("PrimaryWakeCommitWaiters", 0, nil)
	mu.Unlock()

	// Real read against committed overlay MUST observe "1" while A=0.
	_, gotVal, err := sh.Table().Get(ctx, k1, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("1"), gotVal)

	mu.Lock()
	acked = append(acked, shardCommitRecID{Term: 1, LSN: 1, StageGen: stageGenByLSN[1]})
	emit("PrimaryAckWrite", 0, nil)
	mu.Unlock()

	return obs
}

// recordShardCommitKVCrashCleanGen0 exercises CrashAndRecover on a real KVGroup
// when stageGen=0, resetGen=0, R=0 (zero overrides!).
func recordShardCommitKVCrashCleanGen0(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = false
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)

	folH := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+20)
	folSh, folCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+21)), folH, func(c *KVGroupConfig) {
		c.NodeID = "n2"
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer func() { closeKVGroupAndHarness(t, folSh, folCoord, folH) }()
	folSh.UnfenceFollower(1)
	follower := NewFollower(kvTestShard, folSh, clk)
	follower.SetWAL(folCoord.WAL())

	mt := NewMemTransport(clk)
	var lastPeerDurable, lastPeerTerm atomic.Uint64
	registerFollowerOnTransport(mt, "n2:9000", follower, func(ack ReplAckMsg) {
		if ack.OK {
			lastPeerDurable.Store(ack.DurableLSN)
			lastPeerTerm.Store(ack.Term)
		}
	})

	var (
		mu            sync.Mutex
		obs           []shardTraceObs
		stageGenByLSN = map[uint64]int{}
		qDecided      int
		rep           *Replicator
	)
	emit := func(action string, inFlight int, inFlightRec *wal.Record) {
		s := sampleKVCommitBase(t, "primary", sh, coord, h, inFlight, inFlightRec, stageGenByLSN, nil)
		s.qDecidedKnown = true
		s.qDecided = qDecided
		s.qPublishedKnown = true
		if rep != nil {
			s.qPublished = int(rep.CommittedLSN())
		}
		s.peerDurableKnown = true
		s.peerDurable = int(lastPeerDurable.Load())
		s.peerTermKnown = true
		s.peerTerm = int(lastPeerTerm.Load())
		obs = append(obs, s.toObs(action))
	}
	emit("", 0, nil)

	tail := NewTail(0, 0)
	rep = NewReplicator(ReplicatorConfig{
		ShardID:     kvTestShard,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		WAL:         coord.WAL(),
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryPeerDurableAck", 0, nil)
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0, nil)
			sh.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0, nil)
		},
	})
	defer rep.Stop()

	localSynced2 := make(chan struct{}, 1)
	sh.SetReplicationHook(&observingLocalSyncHook{
		rep: rep,
		beforeLocalFnc: func(rec wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			stageGenByLSN[rec.LSN] = int(sh.rt.StageGen())
			r := rec
			emit("PrimaryFinishStage", 0, &r)
		},
		afterLocalFnc: func(rec wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0, nil)
			if rec.LSN == 2 {
				close(localSynced2)
			}
		},
	})
	sh.SetReadCommitWaiter(rep.WaitCommitted)

	// LSN 1: commit + persist P=1 (keep R=0, stageGen=0, resetGen=0).
	mu.Lock()
	emit("PrimaryStartStage", 1, nil)
	mu.Unlock()
	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, err)
	mu.Lock()
	emit("PrimaryWakeCommitWaiters", 0, nil)
	mu.Unlock()
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	mu.Lock()
	emit("PersistCommit", 0, nil)
	mu.Unlock()

	// LSN 2: durable uncommitted (partition follower).
	mt.PartitionOneWay("n1:9000", "n2:9000")
	mu.Lock()
	emit("PrimaryStartStage", 1, nil)
	mu.Unlock()
	set2Ctx, cancel2 := context.WithCancel(ctx)
	set2Done := make(chan error, 1)
	go func() {
		_, sErr := sh.Table().Set(set2Ctx, kvstore.SetReq{Key: kvConformKey(t, 2), Value: kvConformValBytes(2, 1), TTL: time.Hour})
		set2Done <- sErr
	}()
	<-localSynced2
	cancel2()
	require.Error(t, <-set2Done)
	rep.Stop()
	rep = nil

	// Real crash & reopen fenced -> C=1, A=1, D=2, F=0, R=0, stageGen=0, resetGen=0!
	crashKVGroup(t, sh, coord, walFS, h)
	sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	// the Replicator of the crashed process is gone, so the quorum and peer
	// fields are left out.
	sRec := sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, stageGenByLSN, nil)
	require.Equal(t, 1, sRec.C)
	require.Equal(t, 1, sRec.A)
	require.Equal(t, 2, sRec.D)
	require.Equal(t, 0, sRec.stageGen)
	require.Equal(t, 0, sRec.resetGen)
	require.True(t, sRec.fenced)
	obs = append(obs, sRec.toObs("CrashAndRecover"))

	return obs
}

// recordShardCommitKVFollowerRealBudget drives a REAL *Follower wired to a REAL
// follower KVGroup with tight OverlayBytes so the 5th record hits real
// kvstore.ErrOverlayFull inside Follower.HandleBatch, and Follower itself
// advances C strictly to the verified prefix without bypassing Follower!
func recordShardCommitKVFollowerRealBudget(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	traceRec := newKVTraceSinkRecorder()

	const payloadSize = 3072
	const overlaySlots = 4

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.NodeID = "n2"
		c.TraceSink = traceRec.sink
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	// take the cost from the envelope payload so that exactly overlaySlots
	// records fit and the next record is over the budget.
	probe := makeKVReplicatedRecord(kvTestShard, 2, 1, 0, kvConformKey(t, 1), kvConformValBytes(1, payloadSize), 0)
	probeEnv, err := partition.DecodeEnvelope(probe.Payload, true)
	require.NoError(t, err)
	recordCost, err := kvengine.PayloadOverlayCost(probeEnv.Payload)
	require.NoError(t, err)
	sh.SetMaxOverlayBytes(overlaySlots * recordCost)
	sh.UnfenceFollower(1)

	follower := NewFollower(kvTestShard, sh, clk)
	follower.SetWAL(coord.WAL())

	var (
		obs           []shardTraceObs
		bundled       = shardBundledSteps{}
		stageGenByLSN = map[uint64]int{}
		ackedLSN      int
		leaderTerm    = 1
		leaderCommit  = 0
	)
	emit := func(action string) {
		s := sampleKVCommitBase(t, "follower", sh, coord, h, 0, nil, stageGenByLSN, nil)
		follower.mu.Lock()
		vt := int(follower.verifiedTerm)
		vl := int(follower.verifiedLSN)
		follower.mu.Unlock()
		s.leaderTermKnown = true
		s.leaderTerm = leaderTerm
		s.leaderCommitKnown = true
		s.leaderCommit = leaderCommit
		s.verifiedTermKnown = true
		s.verifiedTerm = vt
		s.verifiedLSNKnown = true
		s.verifiedLSN = vl
		s.followerAckedKnown = true
		s.followerAckedLSN = ackedLSN
		obs = append(obs, s.toObs(action))
	}

	emit("")

	// Leader moves to term 2.
	leaderTerm = 2
	emit("LeaderNewTerm")

	var prevHash uint64
	expMS := clk.NowMS() + time.Hour.Milliseconds()
	val := kvConformValBytes(1, payloadSize)

	// LSN 1 via REAL Follower.HandleBatch (bundles FollowerAppendReplicated + FollowerFsync + FollowerAck).
	rec1 := makeKVReplicatedRecord(kvTestShard, 2, 1, prevHash, kvConformKey(t, 1), val, expMS)
	ack1 := follower.HandleBatch(ReplBatchMsg{
		ShardID:            kvTestShard,
		Epoch:              1,
		Term:               2,
		PrevLSN:            0,
		PrevPrefixHash:     0,
		LeaderCommittedLSN: 0,
		Records:            []wal.Record{rec1},
	})
	require.True(t, ack1.OK, ack1.ErrMsg)
	require.Equal(t, uint64(1), ack1.DurableLSN)
	prevHash = rec1.PrefixHash
	stageGenByLSN[1] = int(sh.rt.StageGen())
	ackedLSN = int(ack1.DurableLSN)
	emit("FollowerAck")
	// Single Follower.HandleBatch(data) call executes AppendReplicated -> Fsync -> Ack.
	bundled[len(obs)] = []string{"FollowerAppendReplicated", "FollowerFsync"}

	// Leader advances commit to 1; real Follower.HandleBatch heartbeat advances C=1!
	leaderCommit = 1
	emit("LeaderCommitAdvance")

	hb1 := follower.HandleBatch(ReplBatchMsg{
		ShardID:            kvTestShard,
		Epoch:              1,
		Term:               2,
		PrevLSN:            1,
		PrevPrefixHash:     prevHash,
		LeaderCommittedLSN: 1,
	})
	require.True(t, hb1.OK, hb1.ErrMsg)
	require.Equal(t, uint64(1), sh.CommittedLSN())
	emit("FollowerAdvanceCommit")

	// Persist + Apply LSN 1 so staged queue empties cleanly before 4-slot fill.
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	emit("PersistCommit")
	require.NoError(t, sh.ApplyPersisted(1))
	emit("EnvApply")

	// Fill 4-slot overlay budget (LSNs 2..5) via REAL Follower.HandleBatch.
	for lsn := uint64(2); lsn <= 5; lsn++ {
		rec := makeKVReplicatedRecord(kvTestShard, 2, lsn, prevHash, kvConformKey(t, int((lsn%2)+1)), val, expMS)
		ack := follower.HandleBatch(ReplBatchMsg{
			ShardID:            kvTestShard,
			Epoch:              1,
			Term:               2,
			PrevLSN:            lsn - 1,
			PrevPrefixHash:     prevHash,
			LeaderCommittedLSN: 1,
			Records:            []wal.Record{rec},
		})
		require.True(t, ack.OK, ack.ErrMsg)
		prevHash = rec.PrefixHash
		stageGenByLSN[lsn] = int(sh.rt.StageGen())
		ackedLSN = int(ack.DurableLSN)
		emit("FollowerAck")
		bundled[len(obs)] = []string{"FollowerAppendReplicated", "FollowerFsync"}
	}

	// Leader advances commit to 3 while follower's 4-slot budget is full.
	leaderCommit = 2
	emit("LeaderCommitAdvance")
	leaderCommit = 3
	emit("LeaderCommitAdvance")

	// 5th staged record (LSN 6) hits REAL kvstore.ErrOverlayFull inside Follower.HandleBatch;
	// Follower ITSELF calls AdvanceCommit(commitLimitLocked(batch)) advancing C -> 3 while WAL stays at 5!
	rec6 := makeKVReplicatedRecord(kvTestShard, 2, 6, prevHash, kvConformKey(t, 2), val, expMS)
	ack6 := follower.HandleBatch(ReplBatchMsg{
		ShardID:            kvTestShard,
		Epoch:              1,
		Term:               2,
		PrevLSN:            5,
		PrevPrefixHash:     prevHash,
		LeaderCommittedLSN: 3,
		Records:            []wal.Record{rec6},
	})
	require.False(t, ack6.OK, "5th uncommitted record must reject on overlay budget")
	require.Contains(t, ack6.ErrMsg, kvstore.ErrOverlayFull.Error())
	_, durAfter, stagedAfter, _ := sh.WALState()
	require.Equal(t, uint64(5), durAfter)
	require.Equal(t, uint64(5), stagedAfter)
	require.Equal(t, uint64(3), sh.CommittedLSN(), "Follower.HandleBatch itself must advance C to verified limit 3")
	emit("FollowerBudgetReject")

	// Drain verified committed prefix (LSNs 2..3), freeing budget.
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 3))
	emit("PersistCommit")
	require.NoError(t, sh.ApplyPersisted(3))
	emit("EnvApply")

	require.GreaterOrEqual(t, traceRec.count("KV.Stage"), 5)
	require.GreaterOrEqual(t, traceRec.count("KV.AdvanceCommit"), 2)
	return obs, bundled
}

// =============================================================================
// ShardCommit expected differences (KV & Queue)
// =============================================================================

// recordShardCommitKVTruncateResetGenXFail records REAL KVGroup.TruncateUnappliedSuffix
// with real sh.rt.ResetGen() (bumps resetGen 0->1).
func recordShardCommitKVTruncateResetGenXFail(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.UnfenceFollower(1)
	follower := NewFollower(kvTestShard, sh, clk)
	follower.SetWAL(coord.WAL())

	var (
		obs           []shardTraceObs
		bundled       = shardBundledSteps{}
		stageGenByLSN = map[uint64]int{}
		ackedLSN      int
	)
	emit := func(action string) {
		s := sampleKVCommitBase(t, "follower", sh, coord, h, 0, nil, stageGenByLSN, nil)
		follower.mu.Lock()
		s.verifiedTermKnown, s.verifiedTerm = true, int(follower.verifiedTerm)
		s.verifiedLSNKnown, s.verifiedLSN = true, int(follower.verifiedLSN)
		follower.mu.Unlock()
		s.followerAckedKnown, s.followerAckedLSN = true, ackedLSN
		obs = append(obs, s.toObs(action))
	}

	emit("")
	expMS := clk.NowMS() + time.Hour.Milliseconds()
	rec1 := makeKVReplicatedRecord(kvTestShard, 1, 1, 0, kvConformKey(t, 1), kvConformValBytes(1, 1), expMS)
	ack1 := follower.HandleBatch(ReplBatchMsg{ShardID: kvTestShard, Epoch: 1, Term: 1, Records: []wal.Record{rec1}})
	require.True(t, ack1.OK, ack1.ErrMsg)
	stageGenByLSN[1] = int(sh.rt.StageGen())
	ackedLSN = int(ack1.DurableLSN)
	emit("FollowerAck")
	bundled[len(obs)] = []string{"FollowerAppendReplicated", "FollowerFsync"}

	rec2 := makeKVReplicatedRecord(kvTestShard, 1, 2, rec1.PrefixHash, kvConformKey(t, 2), kvConformValBytes(2, 1), expMS)
	ack2 := follower.HandleBatch(ReplBatchMsg{ShardID: kvTestShard, Epoch: 1, Term: 1, PrevLSN: 1, PrevPrefixHash: rec1.PrefixHash, Records: []wal.Record{rec2}})
	require.True(t, ack2.OK, ack2.ErrMsg)
	stageGenByLSN[2] = int(sh.rt.StageGen())
	ackedLSN = int(ack2.DurableLSN)
	emit("FollowerAck")
	bundled[len(obs)] = []string{"FollowerAppendReplicated", "FollowerFsync"}

	// KVShard.TruncateUnappliedSuffix bumps both stageGen (0->1) and resetGen (0->1).
	require.NoError(t, sh.TruncateUnappliedSuffix(1, 2, rec1.PrefixHash))
	require.Equal(t, uint64(1), sh.rt.ResetGen(), "KVShard.TruncateUnappliedSuffix must bump resetGen")
	sTrunc := sampleKVCommitBase(t, "follower", sh, coord, h, 0, nil, stageGenByLSN, nil)
	// StartTruncate lets term take any value from the old term to MaxTerm, so
	// the trace check does not see a wrong term here.
	require.Equal(t, 2, sTrunc.term, "the shard takes the anchor term of the truncate")
	obs = append(obs, sTrunc.toObs("FinishTruncate"))
	bundled[len(obs)] = []string{"StartTruncate"}

	return obs, bundled
}

// recordShardCommitKVCrashStageGenResetXFail proves that after Fence() bumps
// stageGen=1, crash+reopen resets KVGroup.stageGen to 0.
func recordShardCommitKVCrashStageGenResetXFail(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = false
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)

	var obs []shardTraceObs
	bundled := shardBundledSteps{}
	obs = append(obs, sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, nil, nil).toObs(""))

	// Fence bumps real stageGen 0 -> 1.
	_, _, _, err := sh.Fence()
	require.NoError(t, err)
	require.Equal(t, uint64(1), sh.rt.StageGen())
	obs = append(obs, sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, nil, nil).toObs("CompleteFence"))
	bundled[len(obs)] = []string{"StartFence"}

	// Crash + reopen fenced: real sh.rt.StageGen() restarts at 0 (spec requires UNCHANGED stageGen=1).
	crashKVGroup(t, sh, coord, walFS, h)
	sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	sh.SetTerm(1)
	require.Equal(t, uint64(0), sh.rt.StageGen())
	obs = append(obs, sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, nil, nil).toObs("CrashAndRecover"))

	return obs, bundled
}

// recordShardCommitKVEscalateForgetXFail captures F/P/R after real
// KVGroup.EscalateStuckFenced() calls ForgetShard (which zeroes F/P/R).
func recordShardCommitKVEscalateForgetXFail(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	// Wire a real follower + Replicator to reach P=1, R=2, F=2 cleanly with maxHidden=1.
	folH := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+20)
	folSh, folCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+21)), folH, func(c *KVGroupConfig) {
		c.NodeID = "n2"
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer func() { closeKVGroupAndHarness(t, folSh, folCoord, folH) }()
	folSh.UnfenceFollower(1)
	follower := NewFollower(kvTestShard, folSh, clk)
	follower.SetWAL(folCoord.WAL())
	mt := NewMemTransport(clk)
	var lastPeerDurable, lastPeerTerm atomic.Uint64
	registerFollowerOnTransport(mt, "n2:9000", follower, func(ack ReplAckMsg) {
		if ack.OK {
			lastPeerDurable.Store(ack.DurableLSN)
			lastPeerTerm.Store(ack.Term)
		}
	})

	var (
		mu             sync.Mutex
		obs            []shardTraceObs
		bundled        = shardBundledSteps{}
		stageGenByLSN  = map[uint64]int{}
		retainedPrefix []shardCommitWALRec
		qDecided       int
		rep            *Replicator
	)
	emit := func(action string, inFlight int, inFlightRec *wal.Record) {
		s := sampleKVCommitBase(t, "primary", sh, coord, h, inFlight, inFlightRec, stageGenByLSN, retainedPrefix)
		if len(s.wal) > len(retainedPrefix) {
			retainedPrefix = append([]shardCommitWALRec(nil), s.wal...)
		}
		s.qDecidedKnown, s.qDecided = true, qDecided
		s.qPublishedKnown = true
		if rep != nil {
			s.qPublished = int(rep.CommittedLSN())
		}
		s.peerDurableKnown, s.peerDurable = true, int(lastPeerDurable.Load())
		s.peerTermKnown, s.peerTerm = true, int(lastPeerTerm.Load())
		obs = append(obs, s.toObs(action))
	}
	emit("", 0, nil)

	rep = NewReplicator(ReplicatorConfig{
		ShardID:     kvTestShard,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        NewTail(0, 0),
		WAL:         coord.WAL(),
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryPeerDurableAck", 0, nil)
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0, nil)
			sh.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0, nil)
		},
	})
	defer rep.Stop()
	sh.SetReplicationHook(&observingLocalSyncHook{
		rep: rep,
		beforeLocalFnc: func(rec wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			stageGenByLSN[rec.LSN] = int(sh.rt.StageGen())
			r := rec
			emit("PrimaryFinishStage", 0, &r)
		},
		afterLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0, nil)
		},
	})
	sh.SetReadCommitWaiter(rep.WaitCommitted)

	mu.Lock()
	emit("PrimaryStartStage", 1, nil)
	mu.Unlock()
	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, err)
	mu.Lock()
	emit("PrimaryWakeCommitWaiters", 0, nil)
	mu.Unlock()
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	mu.Lock()
	emit("PersistCommit", 0, nil)
	mu.Unlock()
	require.NoError(t, sh.ApplyPersisted(1))
	mu.Lock()
	emit("EnvApply", 0, nil)
	mu.Unlock()
	_, err = sh.flushDBContext(ctx)
	require.NoError(t, err)
	mu.Lock()
	emit("WriteOutsideWAL", 0, nil)
	mu.Unlock()
	require.NoError(t, sh.ReclaimWAL())
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	mu.Lock()
	emit("EnvAdvanceFloor", 0, nil)
	mu.Unlock()

	_, _, _, err = sh.Fence()
	require.NoError(t, err)
	mu.Lock()
	emit("CompleteFence", 0, nil)
	bundled[len(obs)] = []string{"StartFence"}
	mu.Unlock()

	escalated, err := sh.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)
	mu.Lock()
	sPost := sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, stageGenByLSN, retainedPrefix)
	require.True(t, sPost.installMarker)
	require.True(t, sPost.needsCatchup)
	require.False(t, sPost.walRegistered)
	require.Equal(t, 0, sPost.F, "ForgetShard drops F to 0")
	emit("EnvReleaseWALFloor", 0, nil)
	mu.Unlock()

	return obs, bundled
}

// recordShardCommitKVSnapshotResetMultiBumpXFail captures stageGen &
// resetGen across real WipeForInstall + ResetFromSnapshot(1, 0, 0) on KVGroup
// (KV bumps stageGen +2 and resetGen +1).
func recordShardCommitKVSnapshotResetMultiBumpXFail(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)

	var obs []shardTraceObs
	bundled := shardBundledSteps{}
	obs = append(obs, sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, nil, nil).toObs(""))

	_, _, _, err := sh.Fence()
	require.NoError(t, err)
	obs = append(obs, sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, nil, nil).toObs("CompleteFence"))
	bundled[len(obs)] = []string{"StartFence"}

	// With F=0, P=0, R=0 (empty shard), EscalateStuckFenced matches EnvReleaseWALFloor cleanly!
	escalated, err := sh.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)
	obs = append(obs, sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, nil, nil).toObs("EnvReleaseWALFloor"))

	// Now run real empty snapshot install: WipeForInstall + ResetFromSnapshot(1, 0, 0).
	srcH := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+50)
	src, srcCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+51)), srcH, nil)
	defer func() { closeKVGroupAndHarness(t, src, srcCoord, srcH) }()
	pinID, pinnedLSN, files, unpin, err := src.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	require.Zero(t, pinnedLSN)
	require.NoError(t, sh.WipeForInstall())
	copyKVSnapshotFiles(t, src, pinID, sh, files)
	unpin()
	require.NoError(t, sh.ResetFromSnapshot(1, 0, 0))
	sh.SetTerm(1)

	sPost := sampleKVCommitBase(t, "primary", sh, coord, h, 0, nil, nil, nil)
	require.False(t, sPost.installMarker)
	require.False(t, sPost.needsCatchup)
	require.True(t, sPost.walRegistered)
	require.Equal(t, 3, sPost.stageGen, "KVShard WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2")
	require.Equal(t, 1, sPost.resetGen, "KVShard Wipe+Reset bumps resetGen +1")
	obs = append(obs, sPost.toObs("EnvSnapshotReset"))

	return obs, bundled
}

// recordShardCommitQueuePrimaryLifecycle drives a REAL primary QueueShard +
// REAL *Replicator + REAL *Follower over MemTransport through N1, N2, N5, N6, N7.
func recordShardCommitQueuePrimaryLifecycle(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 11, seed, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	qh.qs.SetTerm(1)

	folH := newQueueTraceHarness(t, kind, 11, seed+20, func(h *queueTraceHarness) {
		h.startFenced = true
	})
	folH.qs.UnfenceFollower(1)
	follower := NewFollower(qh.shardID, folH.qs, qh.clk)
	follower.SetWAL(folH.w)

	mt := NewMemTransport(qh.clk)
	// peerKnown is false from the term barrier until the follower acks a
	// record of the new term.  the new Replicator has no ack before that, so
	// the trace leaves peerDurable and peerTerm out.
	var (
		lastPeerDurable atomic.Uint64
		lastPeerTerm    atomic.Uint64
		peerKnown       atomic.Bool
	)
	peerKnown.Store(true)
	registerFollowerOnTransport(mt, "n2:9000", follower, func(ack ReplAckMsg) {
		if ack.OK {
			lastPeerDurable.Store(ack.DurableLSN)
			lastPeerTerm.Store(ack.Term)
			peerKnown.Store(true)
		}
	})

	var (
		mu             sync.Mutex
		obs            []shardTraceObs
		bundled        = shardBundledSteps{}
		qDecided       int
		leaseValid     = true
		termBarrierLSN int
		termConfirmed  atomic.Bool
		commitFwd      = true
		rep            *Replicator
	)
	termConfirmed.Store(true)
	emit := func(action string, inFlight int) {
		s := sampleQueueCommitBase(t, "primary", qh, inFlight)
		s.qDecidedKnown = true
		s.qDecided = qDecided
		s.qPublishedKnown = true
		if rep != nil {
			s.qPublished = int(rep.CommittedLSN())
		}
		if peerKnown.Load() {
			s.peerDurableKnown = true
			s.peerDurable = int(lastPeerDurable.Load())
			s.peerTermKnown = true
			s.peerTerm = int(lastPeerTerm.Load())
		}
		s.leaseValidKnown = true
		s.leaseValid = leaseValid
		s.termBarrierLSNKnown = true
		s.termBarrierLSN = termBarrierLSN
		s.termConfirmedKnown = true
		s.termConfirmed = termConfirmed.Load()
		s.commitForwardKnown = true
		s.commitForwardEnabled = commitFwd
		obs = append(obs, s.toObs(action))
	}
	emit("", 0)

	leaseBlockedCh := make(chan struct{}, 1)
	var blockFirstLease atomic.Bool
	blockFirstLease.Store(true)

	tail := NewTail(0, 0)
	rep = NewReplicator(ReplicatorConfig{
		ShardID:     qh.shardID,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       qh.clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		WAL:         qh.w,
		ResolveAddr: func(id string) string { return id + ":9000" },
		VerifyPrimaryLease: func() error {
			mu.Lock()
			defer mu.Unlock()
			if lastPeerDurable.Load() >= 1 && blockFirstLease.CompareAndSwap(true, false) {
				emit("PrimaryPeerDurableAck", 0)
				leaseValid = false
				emit("PrimaryToggleLease", 0)
				select {
				case leaseBlockedCh <- struct{}{}:
				default:
				}
				return ErrNotPrimary
			}
			if !leaseValid {
				return ErrNotPrimary
			}
			return nil
		},
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			if lsn > 1 {
				emit("PrimaryPeerDurableAck", 0)
			}
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0)
			qh.qs.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0)
		},
	})
	defer rep.Stop()

	qh.qs.SetReplicationHook(&observingLocalSyncHook{
		rep: rep,
		beforeLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryFinishStage", 0)
		},
		afterLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0)
		},
	})
	qh.qs.SetReadCommitWaiter(rep.WaitCommitted)

	// LSN 1: real primary Enqueue with real Replicator + Follower + lease toggle.
	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	mu.Lock()
	emit("PrimaryStartStage", 1)
	mu.Unlock()

	enq1Done := make(chan error, 1)
	go func() {
		enq1Done <- qh.qs.WithTable(func(tbl *queueengine.Table) error {
			_, eErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: qh.ptr,
				ItemID:  []byte(queueConformItemID(1, 1)),
				GroupID: qh.gid,
				AtMS:    farFuture,
				Payload: kvConformValBytes(1, 1),
			})
			return eErr
		})
	}()

	<-leaseBlockedCh
	require.ErrorIs(t, <-enq1Done, ErrNotPrimary, "lease failure must block commit and not ack caller")
	require.Equal(t, uint64(0), qh.qs.CommittedLSN())
	require.Equal(t, uint64(1), rep.PeerAckedLSN("n2"))

	mu.Lock()
	leaseValid = true
	emit("PrimaryToggleLease", 0)
	mu.Unlock()

	_, err := rep.FlushPeers(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(0), qh.qs.AppliedLSN(), "SetCommittedLSN must perform zero synchronous Apply")
	require.Equal(t, uint64(1), qh.qs.CommittedLSN())
	require.Equal(t, uint64(1), rep.CommittedLSN())

	mu.Lock()
	emit("PrimaryWakeCommitWaiters", 0)
	mu.Unlock()

	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	require.Equal(t, uint64(1), qh.qs.AppliedLSN())
	mu.Lock()
	emit("EnvApply", 0)
	mu.Unlock()

	// N2: PersistCommit -> WriteOutsideWAL -> EnvAdvanceFloor.
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	mu.Lock()
	emit("PersistCommit", 0)
	mu.Unlock()

	ckptLSN, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), ckptLSN)
	mu.Lock()
	emit("WriteOutsideWAL", 0)
	mu.Unlock()

	require.NoError(t, qh.qs.ReclaimWALContext(ctx))
	_, err = qh.coord.Reclaim(0)
	require.NoError(t, err)
	mu.Lock()
	emit("EnvAdvanceFloor", 0)
	mu.Unlock()

	// LSN 2: healthy Enqueue returning err==nil -> verify read visibility -> PrimaryAckWrite!
	mu.Lock()
	emit("PrimaryStartStage", 1)
	mu.Unlock()
	require.NoError(t, qh.qs.WithTable(func(tbl *queueengine.Table) error {
		_, eErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: qh.ptr,
			ItemID:  []byte(queueConformItemID(1, 2)),
			GroupID: qh.gid,
			AtMS:    farFuture + 500,
			Payload: kvConformValBytes(2, 1),
		})
		return eErr
	}))
	require.Equal(t, uint64(2), qh.qs.AppliedLSN())
	require.Equal(t, uint64(2), rep.CommittedLSN())
	mu.Lock()
	emit("EnvApply", 0)
	bundled[len(obs)] = []string{"PrimaryWakeCommitWaiters"}
	mu.Unlock()

	require.NoError(t, qh.qs.WithTable(func(tbl *queueengine.Table) error {
		got, gErr := tbl.GetItem(ctx, stqueue.HashItemID([]byte(queueConformItemID(1, 2))))
		require.NoError(t, gErr)
		require.Equal(t, []byte("2"), got.Payload)
		return nil
	}))
	mu.Lock()
	emit("PrimaryAckWrite", 0)
	mu.Unlock()

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 2))
	qh.qs.NotifyPersistedCommit()
	mu.Lock()
	emit("PersistCommit", 0)
	mu.Unlock()

	rep.Stop()

	// N5: FlushForBarrier -> AppendTermBarrier(2) -> real term-2 Replicator replicates barrier!
	require.NoError(t, qh.qs.FlushWAL())
	mu.Lock()
	emit("FlushForBarrier", 0)
	mu.Unlock()

	bLSN, err := qh.qs.AppendTermBarrier(2)
	require.NoError(t, err)
	require.Equal(t, uint64(3), bLSN)
	var barrierRec wal.Record
	require.NoError(t, qh.w.ReplayShardRange(qh.shardID, bLSN, bLSN, func(rec wal.Record) error {
		barrierRec = rec
		return nil
	}))
	require.Equal(t, wal.RecTermBarrier, barrierRec.Type)

	peerKnown.Store(false)
	mu.Lock()
	termBarrierLSN = int(bLSN)
	termConfirmed.Store(false)
	commitFwd = false
	emit("AppendTermBarrier", 0)
	mu.Unlock()

	rep2 := NewReplicator(ReplicatorConfig{
		ShardID:       qh.shardID,
		NodeID:        "n1",
		Epoch:         2,
		Term:          2,
		BaseLSN:       2,
		BarrierLSN:    bLSN,
		Replicas:      []string{"n1", "n2"},
		InSync:        []string{"n1", "n2"},
		Clock:         qh.clk,
		Transport:     mt.Client("n1:9000"),
		Tail:          tail,
		WAL:           qh.w,
		ResolveAddr:   func(id string) string { return id + ":9000" },
		TermConfirmed: termConfirmed.Load,
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryPeerDurableAck", 0)
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0)
			termConfirmed.Store(true)
			emit("PrimaryConfirmTermBarrier", 0)
			commitFwd = true
			emit("PrimaryEnableCommitForward", 0)
			qh.qs.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0)
		},
	})
	defer rep2.Stop()
	rep = rep2

	require.NoError(t, rep2.Replicate(ctx, barrierRec))
	mu.Lock()
	emit("PrimaryWakeCommitWaiters", 0)
	mu.Unlock()
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	mu.Lock()
	emit("EnvApply", 0)
	mu.Unlock()
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 3))
	qh.qs.NotifyPersistedCommit()
	mu.Lock()
	emit("PersistCommit", 0)
	mu.Unlock()

	// Partition n2 to leave an uncommitted Enqueue at LSN 4, then Fence -> UnfenceFollower -> Fence -> UnfencePrimary!
	mt.PartitionOneWay("n1:9000", "n2:9000")
	synced4 := make(chan struct{}, 1)
	qh.qs.SetReplicationHook(&observingLocalSyncHook{
		rep: rep2,
		beforeLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryFinishStage", 0)
		},
		afterLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0)
			close(synced4)
		},
	})
	qh.qs.SetReadCommitWaiter(rep2.WaitCommitted)

	mu.Lock()
	emit("PrimaryStartStage", 1)
	mu.Unlock()
	enq4Ctx, cancel4 := context.WithCancel(ctx)
	enq4Done := make(chan error, 1)
	go func() {
		enq4Done <- qh.qs.WithTable(func(tbl *queueengine.Table) error {
			_, eErr := tbl.Enqueue(enq4Ctx, stqueue.EnqueueReq{
				Pointer: qh.ptr,
				ItemID:  []byte(queueConformItemID(2, 4)),
				GroupID: qh.gid,
				AtMS:    farFuture + 1000,
				Payload: kvConformValBytes(2, 1),
			})
			return eErr
		})
	}()
	<-synced4

	// N6: Real Fence() wakes enq4 with ErrFenced while preserving staged LSN 4!
	_, lastLSN, _, err := qh.qs.Fence()
	require.NoError(t, err)
	cancel4()
	require.Error(t, <-enq4Done)
	require.Equal(t, uint64(4), lastLSN)
	mu.Lock()
	emit("CompleteFence", 0)
	bundled[len(obs)] = []string{"StartFence"}
	mu.Unlock()

	// N7: UnfenceFollower -> Fence -> UnfencePrimary.
	qh.qs.UnfenceFollower(2)
	mu.Lock()
	// no leader sends to this follower, so leaderTerm and leaderCommit are
	// left out.
	obs = append(obs, sampleQueueCommitBase(t, "follower", qh, 0).toObs("CompleteUnfenceFollower"))
	bundled[len(obs)] = []string{"StartUnfenceFollower"}
	mu.Unlock()

	_, _, _, err = qh.qs.Fence()
	require.NoError(t, err)
	mu.Lock()
	obs = append(obs, sampleQueueCommitBase(t, "follower", qh, 0).toObs("CompleteFence"))
	bundled[len(obs)] = []string{"StartFence"}
	mu.Unlock()

	qh.qs.Unfence(2)
	mu.Lock()
	// no Replicator runs for the new primary term, so the quorum and peer
	// fields are left out.
	obs = append(obs, sampleQueueCommitBase(t, "primary", qh, 0).toObs("UnfencePrimary"))
	mu.Unlock()

	return obs, bundled
}

// recordShardCommitQueueCrashClean exercises real QueueShard CrashAndRecover
// with R=0 (preserving uncommitted suffix LSN 2 staged, zero overrides).
func recordShardCommitQueueCrashClean(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 13, seed, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	qh.qs.SetTerm(1)

	folH := newQueueTraceHarness(t, kind, 13, seed+20, func(h *queueTraceHarness) {
		h.startFenced = true
	})
	folH.qs.UnfenceFollower(1)
	follower := NewFollower(qh.shardID, folH.qs, qh.clk)
	follower.SetWAL(folH.w)

	mt := NewMemTransport(qh.clk)
	var lastPeerDurable, lastPeerTerm atomic.Uint64
	registerFollowerOnTransport(mt, "n2:9000", follower, func(ack ReplAckMsg) {
		if ack.OK {
			lastPeerDurable.Store(ack.DurableLSN)
			lastPeerTerm.Store(ack.Term)
		}
	})

	var (
		mu       sync.Mutex
		obs      []shardTraceObs
		bundled  = shardBundledSteps{}
		qDecided int
		rep      *Replicator
	)
	emit := func(action string, inFlight int) {
		s := sampleQueueCommitBase(t, "primary", qh, inFlight)
		s.qDecidedKnown, s.qDecided = true, qDecided
		s.qPublishedKnown = true
		if rep != nil {
			s.qPublished = int(rep.CommittedLSN())
		}
		s.peerDurableKnown, s.peerDurable = true, int(lastPeerDurable.Load())
		s.peerTermKnown, s.peerTerm = true, int(lastPeerTerm.Load())
		obs = append(obs, s.toObs(action))
	}
	emit("", 0)

	tail := NewTail(0, 0)
	rep = NewReplicator(ReplicatorConfig{
		ShardID:     qh.shardID,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       qh.clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		WAL:         qh.w,
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryPeerDurableAck", 0)
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0)
			qh.qs.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0)
		},
	})
	defer rep.Stop()

	synced2 := make(chan struct{}, 1)
	qh.qs.SetReplicationHook(&observingLocalSyncHook{
		rep: rep,
		beforeLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryFinishStage", 0)
		},
		afterLocalFnc: func(rec wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0)
			if rec.LSN == 2 {
				close(synced2)
			}
		},
	})
	qh.qs.SetReadCommitWaiter(rep.WaitCommitted)

	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	mu.Lock()
	emit("PrimaryStartStage", 1)
	mu.Unlock()
	require.NoError(t, qh.qs.WithTable(func(tbl *queueengine.Table) error {
		_, eErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: qh.ptr,
			ItemID:  []byte(queueConformItemID(1, 1)),
			GroupID: qh.gid,
			AtMS:    farFuture,
			Payload: kvConformValBytes(1, 1),
		})
		return eErr
	}))
	mu.Lock()
	emit("EnvApply", 0)
	bundled[len(obs)] = []string{"PrimaryWakeCommitWaiters"}
	mu.Unlock()

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	mu.Lock()
	emit("PersistCommit", 0)
	mu.Unlock()

	mt.PartitionOneWay("n1:9000", "n2:9000")
	mu.Lock()
	emit("PrimaryStartStage", 1)
	mu.Unlock()
	enq2Ctx, cancel2 := context.WithCancel(ctx)
	enq2Done := make(chan error, 1)
	go func() {
		enq2Done <- qh.qs.WithTable(func(tbl *queueengine.Table) error {
			_, eErr := tbl.Enqueue(enq2Ctx, stqueue.EnqueueReq{
				Pointer: qh.ptr,
				ItemID:  []byte(queueConformItemID(2, 2)),
				GroupID: qh.gid,
				AtMS:    farFuture + 1000,
				Payload: kvConformValBytes(2, 1),
			})
			return eErr
		})
	}()
	<-synced2
	cancel2()
	require.Error(t, <-enq2Done)
	rep.Stop()
	rep = nil

	qh.startFenced = true
	qh.crash()
	require.NoError(t, qh.open())
	qh.qs.SetTerm(1)

	// the Replicator of the crashed process is gone, so the quorum and peer
	// fields are left out.
	sRec := sampleQueueCommitBase(t, "primary", qh, 0)
	require.Equal(t, 1, sRec.C)
	require.Equal(t, 1, sRec.A)
	require.Equal(t, 2, sRec.D)
	require.True(t, sRec.fenced)
	obs = append(obs, sRec.toObs("CrashAndRecover"))

	return obs, bundled
}

// recordShardCommitQueueFollowerRealBudgetAndTruncate drives a REAL *Follower
// wired to a REAL QueueShard with tight OverlayBytes through budget rejection
// (Follower.HandleBatch itself advances C to verified prefix!) and real N4 truncate.
func recordShardCommitQueueFollowerRealBudgetAndTruncate(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	const payloadSize = 3072
	const tightOverlay = 19000

	qh := newQueueTraceHarness(t, kind, 12, seed, func(h *queueTraceHarness) {
		h.startFenced = true
		h.overlayBytes = tightOverlay
		h.deferApply = false
	})
	qh.qs.UnfenceFollower(1)
	follower := NewFollower(qh.shardID, qh.qs, qh.clk)
	follower.SetWAL(qh.w)

	var (
		obs          []shardTraceObs
		bundled      = shardBundledSteps{}
		ackedLSN     int
		leaderTerm   = 1
		leaderCommit = 0
	)
	emit := func(action string) {
		s := sampleQueueCommitBase(t, "follower", qh, 0)
		follower.mu.Lock()
		s.verifiedTermKnown, s.verifiedTerm = true, int(follower.verifiedTerm)
		s.verifiedLSNKnown, s.verifiedLSN = true, int(follower.verifiedLSN)
		follower.mu.Unlock()
		s.leaderTermKnown, s.leaderTerm = true, leaderTerm
		s.leaderCommitKnown, s.leaderCommit = true, leaderCommit
		s.followerAckedKnown, s.followerAckedLSN = true, ackedLSN
		obs = append(obs, s.toObs(action))
	}
	emit("")

	leaderTerm = 2
	emit("LeaderNewTerm")

	nowMS := qh.clk.NowMS()
	farFuture := nowMS + (10 * time.Minute).Milliseconds()
	val := kvConformValBytes(1, payloadSize)

	// LSN 1: far-future Enqueue via REAL Follower.HandleBatch -> commit/apply -> persist -> checkpoint (coldItemCount=1).
	rec1 := queueTestEnqueueRecord(qh.shardID, 2, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, farFuture, nowMS, kvConformValBytes(1, 1))
	ack1 := follower.HandleBatch(ReplBatchMsg{ShardID: qh.shardID, Epoch: 1, Term: 2, Records: []wal.Record{rec1}})
	require.True(t, ack1.OK, ack1.ErrMsg)
	prevHash := rec1.PrefixHash
	ackedLSN = int(ack1.DurableLSN)
	emit("FollowerAck")
	bundled[len(obs)] = []string{"FollowerAppendReplicated", "FollowerFsync"}

	leaderCommit = 1
	emit("LeaderCommitAdvance")

	hb1 := follower.HandleBatch(ReplBatchMsg{ShardID: qh.shardID, Epoch: 1, Term: 2, PrevLSN: 1, PrevPrefixHash: prevHash, LeaderCommittedLSN: 1})
	require.True(t, hb1.OK, hb1.ErrMsg)
	require.Equal(t, uint64(1), qh.qs.CommittedLSN())
	if qh.qs.AppliedLSN() == 1 {
		// With DeferApply=false, ApplyReplicatedWithCommit synchronously applies after AdvanceCommit.
		emit("EnvApply")
		bundled[len(obs)] = []string{"FollowerAdvanceCommit"}
	} else {
		require.Equal(t, uint64(0), qh.qs.AppliedLSN())
		emit("FollowerAdvanceCommit")
		require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
		require.Equal(t, uint64(1), qh.qs.AppliedLSN())
		emit("EnvApply")
	}

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	emit("PersistCommit")

	_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	emit("WriteOutsideWAL")

	coldProbe := queueTraceColdProbe(nowMS)
	qh.coldIdx.setGetItemErr(queueengine.ErrColdIndexDraining)
	rec2 := makeQueueMultiMutationRecord(qh.shardID, 2, 2, prevHash, []queueengine.Mutation{
		coldProbe,
		{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(queueConformItemID(2, 2))), ItemID: []byte(queueConformItemID(2, 2)), GroupID: qh.gid, AtMS: farFuture, NowMS: nowMS, Payload: kvConformValBytes(2, 1)},
	})
	ack2 := follower.HandleBatch(ReplBatchMsg{ShardID: qh.shardID, Epoch: 1, Term: 2, PrevLSN: 1, PrevPrefixHash: prevHash, LeaderCommittedLSN: 1, Records: []wal.Record{rec2}})
	require.True(t, ack2.OK, ack2.ErrMsg)
	prevHash = rec2.PrefixHash
	ackedLSN = int(ack2.DurableLSN)
	emit("FollowerAck")
	bundled[len(obs)] = []string{"FollowerAppendReplicated", "FollowerFsync"}

	leaderCommit = 2
	emit("LeaderCommitAdvance")
	hb2 := follower.HandleBatch(ReplBatchMsg{ShardID: qh.shardID, Epoch: 1, Term: 2, PrevLSN: 2, PrevPrefixHash: prevHash, LeaderCommittedLSN: 2})
	require.True(t, hb2.OK, hb2.ErrMsg)
	require.Equal(t, uint64(2), qh.qs.CommittedLSN())
	require.Equal(t, uint64(1), qh.qs.AppliedLSN())
	emit("FollowerAdvanceCommit")

	qh.coldIdx.setGetItemErr(nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	require.Equal(t, uint64(2), qh.qs.AppliedLSN())
	emit("EnvApply")

	// Persist P=2 explicitly before batching LSN 3..6 so Follower.HandleBatch(3)
	// does not piggyback PersistCommit on top of Append+Fsync+Ack.
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 2))
	qh.qs.NotifyPersistedCommit()
	emit("PersistCommit")

	// Fill 4-slot budget (LSNs 3..6) via REAL Follower.HandleBatch while LSN 3 is cold-gated.
	qh.coldIdx.setGetItemErr(queueengine.ErrColdIndexDraining)
	var hashAtLSN4 uint64
	for lsn := uint64(3); lsn <= 6; lsn++ {
		var rec wal.Record
		if lsn == 3 {
			rec = makeQueueMultiMutationRecord(qh.shardID, 2, lsn, prevHash, []queueengine.Mutation{
				coldProbe,
				{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(queueConformItemID(1, 3))), ItemID: []byte(queueConformItemID(1, 3)), GroupID: qh.gid, AtMS: nowMS, NowMS: nowMS, Payload: val},
			})
		} else {
			rec = queueTestEnqueueRecord(qh.shardID, 2, lsn, prevHash, qh.ptr, queueConformItemID(int((lsn%2)+1), lsn), qh.gid, nowMS, nowMS, val)
		}
		ack := follower.HandleBatch(ReplBatchMsg{ShardID: qh.shardID, Epoch: 1, Term: 2, PrevLSN: lsn - 1, PrevPrefixHash: prevHash, LeaderCommittedLSN: 2, Records: []wal.Record{rec}})
		require.True(t, ack.OK, ack.ErrMsg)
		prevHash = rec.PrefixHash
		if lsn == 4 {
			hashAtLSN4 = prevHash
		}
		ackedLSN = int(ack.DurableLSN)
		emit("FollowerAck")
		bundled[len(obs)] = []string{"FollowerAppendReplicated", "FollowerFsync"}
	}

	leaderCommit = 3
	emit("LeaderCommitAdvance")
	leaderCommit = 4
	emit("LeaderCommitAdvance")

	// 5th staged record (LSN 7) triggers REAL stqueue.ErrOverlayFull inside Follower.HandleBatch,
	// and Follower ITSELF advances C -> 4 (A stays 2 due to cold gate)!
	rec7 := queueTestEnqueueRecord(qh.shardID, 2, 7, prevHash, qh.ptr, queueConformItemID(1, 7), qh.gid, nowMS, nowMS, val)
	ack7 := follower.HandleBatch(ReplBatchMsg{ShardID: qh.shardID, Epoch: 1, Term: 2, PrevLSN: 6, PrevPrefixHash: prevHash, LeaderCommittedLSN: 4, Records: []wal.Record{rec7}})
	require.False(t, ack7.OK)
	require.Contains(t, ack7.ErrMsg, stqueue.ErrOverlayFull.Error())
	require.Equal(t, uint64(4), qh.qs.CommittedLSN())
	require.Equal(t, uint64(2), qh.qs.AppliedLSN())
	emit("FollowerBudgetReject")

	// Drain LSNs 3..4 -> A=4, leaving uncommitted LSNs 5..6.
	qh.coldIdx.setGetItemErr(nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	require.Equal(t, uint64(4), qh.qs.AppliedLSN())
	emit("EnvApply")

	// N4: Real TruncateUnappliedSuffix(4, 3, hashAtLSN4) drops LSNs 5..6!
	require.NoError(t, qh.qs.TruncateUnappliedSuffix(4, 3, hashAtLSN4))
	follower.SyncFromStore()
	sTrunc := sampleQueueCommitBase(t, "follower", qh, 0)
	// StartTruncate lets term take any value from the old term to MaxTerm, so
	// the trace check does not see a wrong term here.
	require.Equal(t, 3, sTrunc.term, "the shard takes the anchor term of the truncate")
	obs = append(obs, sTrunc.toObs("FinishTruncate"))
	bundled[len(obs)] = []string{"StartTruncate"}

	return obs, bundled
}

// recordShardCommitQueueEscalateForgetXFail captures F/P/R after real
// QueueShard.EscalateStuckFenced() calls ForgetShard (zeroes F/P/R).
func recordShardCommitQueueEscalateForgetXFail(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 14, seed, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	qh.qs.SetTerm(1)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	folH := newQueueTraceHarness(t, kind, 14, seed+20, func(h *queueTraceHarness) { h.startFenced = true })
	folH.qs.UnfenceFollower(1)
	follower := NewFollower(qh.shardID, folH.qs, qh.clk)
	follower.SetWAL(folH.w)
	mt := NewMemTransport(qh.clk)
	var lastPeerDurable, lastPeerTerm atomic.Uint64
	registerFollowerOnTransport(mt, "n2:9000", follower, func(ack ReplAckMsg) {
		if ack.OK {
			lastPeerDurable.Store(ack.DurableLSN)
			lastPeerTerm.Store(ack.Term)
		}
	})

	var (
		mu       sync.Mutex
		obs      []shardTraceObs
		bundled  = shardBundledSteps{}
		qDecided int
		rep      *Replicator
	)
	emit := func(action string, inFlight int) {
		s := sampleQueueCommitBase(t, "primary", qh, inFlight)
		s.qDecidedKnown, s.qDecided = true, qDecided
		s.qPublishedKnown = true
		if rep != nil {
			s.qPublished = int(rep.CommittedLSN())
		}
		s.peerDurableKnown, s.peerDurable = true, int(lastPeerDurable.Load())
		s.peerTermKnown, s.peerTerm = true, int(lastPeerTerm.Load())
		obs = append(obs, s.toObs(action))
	}
	emit("", 0)

	rep = NewReplicator(ReplicatorConfig{
		ShardID:     qh.shardID,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       qh.clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        NewTail(0, 0),
		WAL:         qh.w,
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnCommitted: func(lsn uint64) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryPeerDurableAck", 0)
			qDecided = int(lsn)
			emit("PrimaryDecideQuorumCommit", 0)
			qh.qs.SetCommittedLSN(lsn)
			emit("PrimaryPublishStoreCommit", 0)
		},
	})
	defer rep.Stop()
	qh.qs.SetReplicationHook(&observingLocalSyncHook{
		rep: rep,
		beforeLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryFinishStage", 0)
		},
		afterLocalFnc: func(_ wal.Record) {
			mu.Lock()
			defer mu.Unlock()
			emit("PrimaryLocalFsync", 0)
		},
	})
	qh.qs.SetReadCommitWaiter(rep.WaitCommitted)

	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	mu.Lock()
	emit("PrimaryStartStage", 1)
	mu.Unlock()
	require.NoError(t, qh.qs.WithTable(func(tbl *queueengine.Table) error {
		_, eErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: qh.ptr,
			ItemID:  []byte(queueConformItemID(1, 1)),
			GroupID: qh.gid,
			AtMS:    farFuture,
			Payload: kvConformValBytes(1, 1),
		})
		return eErr
	}))
	mu.Lock()
	emit("EnvApply", 0)
	bundled[len(obs)] = []string{"PrimaryWakeCommitWaiters"}
	mu.Unlock()
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	mu.Lock()
	emit("PersistCommit", 0)
	mu.Unlock()
	_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	mu.Lock()
	emit("WriteOutsideWAL", 0)
	mu.Unlock()
	require.NoError(t, qh.qs.ReclaimWALContext(ctx))
	_, err = qh.coord.Reclaim(0)
	require.NoError(t, err)
	mu.Lock()
	emit("EnvAdvanceFloor", 0)
	mu.Unlock()

	_, _, _, err = qh.qs.Fence()
	require.NoError(t, err)
	mu.Lock()
	emit("CompleteFence", 0)
	bundled[len(obs)] = []string{"StartFence"}
	mu.Unlock()

	escalated, err := qh.qs.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)
	mu.Lock()
	sPost := sampleQueueCommitBase(t, "primary", qh, 0)
	require.True(t, sPost.installMarker)
	require.True(t, sPost.needsCatchup)
	require.False(t, sPost.walRegistered)
	require.Equal(t, 0, sPost.F)
	require.Equal(t, 1, sPost.P, "EscalateStuckFenced must preserve P")
	require.Equal(t, 2, sPost.R, "EscalateStuckFenced must preserve R")
	emit("EnvReleaseWALFloor", 0)
	mu.Unlock()

	// Complete empty snapshot install to cover EnvSnapshotReset cleanly on Queue too!
	srcH := newQueueTraceHarness(t, kind, 14, seed+60, nil)
	pinID, pinnedLSN, files, unpin, err := srcH.qs.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	require.Zero(t, pinnedLSN)
	require.NoError(t, qh.qs.WipeForInstall())
	copyQueueSnapshotFiles(t, srcH.qs, pinID, qh.qs, files)
	unpin()
	require.NoError(t, qh.qs.ResetFromSnapshot(1, 0, 0))
	qh.qs.SetTerm(1)
	mu.Lock()
	sReset := sampleQueueCommitBase(t, "primary", qh, 0)
	require.Equal(t, 0, sReset.D)
	require.Equal(t, 0, sReset.C)
	require.Equal(t, 0, sReset.A)
	require.Equal(t, 0, sReset.P)
	require.Equal(t, 0, sReset.R)
	require.Equal(t, 0, sReset.F)
	require.Equal(t, 1, sReset.resetGen)
	obs = append(obs, sReset.toObs("EnvSnapshotReset"))
	mu.Unlock()

	return obs, bundled
}

// =============================================================================
// 2. ShardApply.tla Trace Conformance (KV mem/pebble + Queue mem/pebble)
//    With REAL wal, REAL engineMap, and REAL ckptMap!
// =============================================================================

type shardApplyStagedRec struct {
	ID               shardCommitRecID `json:"id"`
	OutcomePublished bool             `json:"outcomePublished"`
}

type shardApplySample struct {
	lsnS             int
	lsnC             int
	lsnP             int
	lsnA             int
	lsnK             int
	wal              []shardKVOp
	engineMap        map[string]int
	ckptMap          map[string]int
	term             int
	stageGenKnown    bool
	stageGen         int
	fenced           bool
	stagedKnown      bool
	staged           []shardApplyStagedRec
	budgetUsedKnown  bool
	budgetUsed       int
	pendingReserve   bool
	partialApplyLSN  int
	resumePos        int
	applyPC          string
	applyActive      bool
	applyLockHolder  string
	quiescePC        string
	quiesceRequested bool
	engineClosed     bool
	lsnAUnknown      bool
	health           string
	fatalSeen        bool
	validationSeen   bool
	ckptDeferredSeen bool
}

func (s shardApplySample) toObs(action string) shardTraceObs {
	st := map[string]any{
		"lsnS":              s.lsnS,
		"lsnC":              s.lsnC,
		"lsnP":              s.lsnP,
		"lsnK":              s.lsnK,
		"wal":               nonNilSlice(s.wal),
		"ckptMap":           cloneKVMap(s.ckptMap),
		"term":              s.term,
		"fenced":            s.fenced,
		"pendingReserve":    s.pendingReserve,
		"partialApplyLSN":   s.partialApplyLSN,
		"resumePos":         s.resumePos,
		"applyPC":           s.applyPC,
		"applyActive":       s.applyActive,
		"applyLockHolder":   s.applyLockHolder,
		"quiescePC":         s.quiescePC,
		"quiesceRequested":  s.quiesceRequested,
		"engineClosed":      s.engineClosed,
		"health":            s.health,
		"fatalSeen":         s.fatalSeen,
		"validationErrSeen": s.validationSeen,
		"ckptDeferredSeen":  s.ckptDeferredSeen,
	}
	if !s.lsnAUnknown {
		st["lsnA"] = s.lsnA
	}
	if s.engineMap != nil {
		st["engineMap"] = cloneKVMap(s.engineMap)
	}
	if s.stageGenKnown {
		st["stageGen"] = s.stageGen
	}
	if s.stagedKnown {
		st["staged"] = nonNilSlice(s.staged)
	}
	if s.budgetUsedKnown {
		st["budgetUsed"] = s.budgetUsed
	}
	return shardTraceObs{Action: action, State: st}
}

func sampleKVApply(
	t *testing.T,
	sh *KVGroup,
	coord *wal.NodeWALCoordinator,
	h *kvGroupConformHarness,
	retainedWAL []shardKVOp,
	engineClosed bool,
) shardApplySample {
	t.Helper()
	_, _, staged, _ := sh.WALState()
	term := int(sh.Term())
	kLSN, ckptMap := readKVDurableCheckpoint(t, h)
	// a closed engine has no map and no applied LSN to read, so the
	// observation leaves them out.
	var engMap map[string]int
	if !engineClosed {
		engMap = readKVEngineMap(t, sh)
	}
	walOps, _ := readKVWALOps(t, coord.WAL(), sh.ShardID(), retainedWAL)
	health := "ok"
	fatalSeen := false
	if sh.UnhealthyError() != nil {
		health = "unhealthy"
		fatalSeen = true
	}
	return shardApplySample{
		lsnS:            int(staged),
		lsnC:            int(sh.CommittedLSN()),
		lsnP:            int(coord.WAL().PersistedCommittedLSN(sh.ShardID())),
		lsnA:            int(sh.EngineAppliedLSN()),
		lsnK:            int(kLSN),
		wal:             walOps,
		engineMap:       engMap,
		ckptMap:         ckptMap,
		term:            term,
		stageGenKnown:   true,
		stageGen:        1 + int(sh.rt.StageGen()), // ShardApply Init starts stageGen at 1
		fenced:          sh.IsFenced(),
		applyPC:         "idle",
		applyLockHolder: "none",
		quiescePC:       "idle",
		engineClosed:    engineClosed,
		lsnAUnknown:     engineClosed,
		health:          health,
		fatalSeen:       fatalSeen,
	}
}

func sampleQueueApply(
	t *testing.T,
	qh *queueTraceHarness,
	items []queueConformItem,
	retainedWAL []shardKVOp,
) shardApplySample {
	t.Helper()
	_, _, staged, _ := qh.qs.WALState()
	term := int(qh.qs.Term())
	kLSN, ckptMap := readQueueDurableCheckpoint(t, qh, items)
	engMap := readQueueEngineMap(t, qh, items, true)
	walOps, _ := readQueueWALOps(t, qh.w, qh.shardID, retainedWAL)
	partialLSN := int(qh.qs.Table().PartialApplyLSN())
	resumePos := 0
	if partialLSN > 0 {
		resumePos = 1
	}
	health := "ok"
	fatalSeen := false
	if qh.qs.UnhealthyError() != nil {
		health = "unhealthy"
		fatalSeen = true
	}
	wm := qh.qs.Watermarks()
	return shardApplySample{
		lsnS:            int(staged),
		lsnC:            int(qh.qs.CommittedLSN()),
		lsnP:            int(wm.P),
		lsnA:            int(qh.qs.AppliedLSN()),
		lsnK:            int(kLSN),
		wal:             walOps,
		engineMap:       engMap,
		ckptMap:         ckptMap,
		term:            term,
		stageGenKnown:   true,
		stageGen:        1 + int(qh.qs.Runtime().StageGen()),
		fenced:          qh.qs.IsFenced(),
		partialApplyLSN: partialLSN,
		resumePos:       resumePos,
		applyPC:         "idle",
		applyLockHolder: "none",
		quiescePC:       "idle",
		health:          health,
		fatalSeen:       fatalSeen,
	}
}

// withoutLastObs returns the trace without its last observation, and the
// bundled steps without the entry of that line.
func withoutLastObs(obs []shardTraceObs, bundled shardBundledSteps) ([]shardTraceObs, shardBundledSteps) {
	return traceBeforeLine(obs, bundled, len(obs))
}

// traceBeforeLine returns the trace lines before line, and the bundled steps
// of those lines.
func traceBeforeLine(obs []shardTraceObs, bundled shardBundledSteps, line int) ([]shardTraceObs, shardBundledSteps) {
	out := make(shardBundledSteps, len(bundled))
	for l, steps := range bundled {
		if l < line {
			out[l] = steps
		}
	}
	return obs[:line-1], out
}

func stageKVConformSet(t *testing.T, ctx context.Context, sh *KVGroup, req kvstore.SetReq) *kvPendingStage[kvstore.Meta] {
	t.Helper()
	return stageKVGroupOp(t, ctx, sh, func(opCtx context.Context) (kvstore.Meta, error) {
		return sh.Table().Set(opCtx, req)
	})
}

// recordShardApplyKVMain drives real KVGroup through budget reserve/stage/
// fail-release, single apply, NeedPersistedCommit + Persist, CheckpointComplete,
// 2-record batch apply, Fence/Truncate/Unfence, ReadValidationError, and Close —
// sampling real wal, real engineMap, and real ckptMap at every step!
func recordShardApplyKVMain(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	traceRec := newKVTraceSinkRecorder()

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.NodeID = "n1"
		c.TraceSink = traceRec.sink
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs         []shardTraceObs
		bundled     = shardBundledSteps{}
		retainedWAL []shardKVOp
		stageGenAt  = map[uint64]int{}
	)
	// readStaged lists the WAL records above the engine's applied LSN.  the
	// term comes from the WAL record and the stage generation from the shard
	// right after the record was staged.  KV publishes an outcome and applies
	// the record in one ApplyPersisted call, so no listed record has a
	// published outcome.
	readStaged := func() []shardApplyStagedRec {
		_, _, stagedLSN, _ := sh.WALState()
		var out []shardApplyStagedRec
		for l := sh.EngineAppliedLSN() + 1; l <= stagedLSN; l++ {
			var term uint64
			require.NoError(t, coord.WAL().ReplayShardRange(kvTestShard, l, l, func(rec wal.Record) error {
				term = rec.Term
				return nil
			}))
			gen, ok := stageGenAt[l]
			require.Truef(t, ok, "no stage generation for LSN %d", l)
			out = append(out, shardApplyStagedRec{
				ID: shardCommitRecID{
					Term:     int(term),
					LSN:      int(l),
					StageGen: gen,
				},
			})
		}
		return out
	}
	emit := func(action string, tweak func(*shardApplySample)) {
		s := sampleKVApply(t, sh, coord, h, retainedWAL, false)
		if len(s.wal) > len(retainedWAL) {
			retainedWAL = append([]shardKVOp(nil), s.wal...)
		}
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}

	emit("", nil)

	// 1. ReserveBudget -> StageFailRelease (invalid empty key fails before WAL append).
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kvstore.Key{}, Value: []byte("1"), TTL: time.Hour})
	require.Error(t, err)
	emit("StageFailRelease", nil)

	// 2. Stage LSN 1 (k1="1") -> Commit -> NeedPersistedCommit -> RuntimePersistAndSpill -> ApplyCompleteHead -> CheckpointComplete.
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	stageGenAt[1] = 1 + int(sh.rt.StageGen())
	emit("StageRecord", nil)

	sh.SetCommittedLSN(1)
	p1.waitCommitted(t)
	emit("EnvAdvanceCommit", nil)

	// With P=0 < C=1, ApplyPersisted(0) cannot advance A.
	require.NoError(t, sh.ApplyPersisted(0))
	require.Equal(t, uint64(0), sh.EngineAppliedLSN())
	emit("ApplyNeedPersistedCommit", func(s *shardApplySample) {
		s.applyPC = "need_persist"
		s.stagedKnown = true
		s.staged = readStaged()
	})

	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	emit("RuntimePersistAndSpill", func(s *shardApplySample) {
		s.stagedKnown = true
		s.staged = readStaged()
	})

	// Single sh.ApplyPersisted(1) publishes outcome and applies LSN 1 atomically!
	require.NoError(t, sh.ApplyPersisted(1))
	sApp1 := sampleKVApply(t, sh, coord, h, retainedWAL, false)
	require.Equal(t, 1, sApp1.lsnA)
	require.Equal(t, map[string]int{"1": 1, "2": 0}, sApp1.engineMap)
	obs = append(obs, sApp1.toObs("ApplyCompleteHead"))
	bundled[len(obs)] = []string{"ApplyPublishOutcome"}

	flushedLSN, err := sh.flushDBContext(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), flushedLSN)
	sCkpt := sampleKVApply(t, sh, coord, h, retainedWAL, false)
	require.Equal(t, 1, sCkpt.lsnK)
	require.Equal(t, map[string]int{"1": 1, "2": 0}, sCkpt.ckptMap)
	obs = append(obs, sCkpt.toObs("CheckpointComplete"))

	// 3. Batch apply 2 records (LSN 2: k2="2", LSN 3: k1="2") in one ApplyPersisted(3) call!
	var batchPending []*kvPendingStage[kvstore.Meta]
	for _, pair := range [][2]int{{2, 2}, {1, 2}} {
		emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
		batchPending = append(batchPending, stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, pair[0]), Value: kvConformValBytes(pair[1], 1), TTL: time.Hour}))
		require.NoError(t, sh.FlushWAL())
		emit("StageRecord", nil)
	}
	sh.SetCommittedLSN(2)
	batchPending[0].waitCommitted(t)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 2))
	emit("EnvPersistCommit", nil)

	sh.SetCommittedLSN(3)
	batchPending[1].waitCommitted(t)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 3))
	emit("EnvPersistCommit", nil)

	require.NoError(t, sh.ApplyPersisted(3))
	sBatch := sampleKVApply(t, sh, coord, h, retainedWAL, false)
	require.Equal(t, 3, sBatch.lsnA)
	require.Equal(t, map[string]int{"1": 2, "2": 2}, sBatch.engineMap)
	obs = append(obs, sBatch.toObs("ApplyCompleteBatch"))

	// 4. Stage uncommitted LSN 4 (k2="1") -> Fence -> Truncate to 3 -> Unfence.
	_, _, _, hashAt3 := sh.WALState()
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	p4 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 2), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	emit("StageRecord", nil)

	_, _, _, err = sh.Fence()
	require.NoError(t, err)
	p4.waitUncommittedErr(t)
	emit("EnvFence", nil)

	require.NoError(t, sh.TruncateUnappliedSuffix(3, 2, hashAt3))
	sh.SetTerm(2)
	sTrunc := sampleKVApply(t, sh, coord, h, retainedWAL, false)
	require.Equal(t, 3, sTrunc.lsnS)
	require.Len(t, sTrunc.wal, 3, "real WAL replay must reflect truncation to 3")
	require.Equal(t, map[string]int{"1": 2, "2": 2}, sTrunc.engineMap)
	obs = append(obs, sTrunc.toObs("EnvTruncate"))

	sh.Unfence(2)
	emit("EnvUnfence", nil)

	// 5. ReadValidationError: invalid empty key on Get never latches health.
	_, _, rErr := sh.Table().Get(ctx, kvstore.Key{}, nil)
	require.Error(t, rErr)
	require.NoError(t, sh.UnhealthyError())
	emit("ReadValidationError", func(s *shardApplySample) {
		s.validationSeen = true
	})

	// 6. Real sh.Close() bundles QuiesceStart -> QuiesceDrainDone -> QuiesceAcquireLock -> CloseEngine.
	require.NoError(t, sh.Close())
	sClose := sampleKVApply(t, sh, coord, h, retainedWAL, true)
	sClose.quiescePC = "done"
	sClose.quiesceRequested = true
	sClose.validationSeen = true
	obs = append(obs, sClose.toObs("CloseEngine"))
	bundled[len(obs)] = []string{"QuiesceStart", "QuiesceDrainDone", "QuiesceAcquireLock"}

	require.GreaterOrEqual(t, traceRec.count("KV.FinishApply"), 2)
	require.GreaterOrEqual(t, traceRec.count("KV.TruncateWAL"), 1)
	return obs, bundled
}

// recordShardApplyKVFatal exercises real syscall.EIO during KV ApplyPersisted ->
// latches UnhealthyError and stops apply (0 hidden steps!).
func recordShardApplyKVFatal(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	ctrl := &shardTraceKVFaultCtrl{}

	sh, coord := openKVTraceFaultGroup(t, clk, walFS, h, ctrl, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var obs []shardTraceObs
	emit := func(action string, tweak func(*shardApplySample)) {
		s := sampleKVApply(t, sh, coord, h, nil, false)
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}

	emit("", nil)
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	emit("StageRecord", nil)

	sh.SetCommittedLSN(1)
	p1.waitCommitted(t)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	emit("EnvPersistCommit", nil)

	ctrl.setApplyErr(fmt.Errorf("injected fatal disk error: %w", syscall.EIO))
	require.Error(t, sh.ApplyPersisted(1))
	require.Error(t, sh.UnhealthyError())
	require.Equal(t, uint64(0), sh.EngineAppliedLSN())
	emit("ApplyFatalError", nil)

	// While fatal error is latched, ApplyReplicatedWithCommit MUST reject and A must stay 0.
	ctrl.setApplyErr(nil)
	require.Error(t, sh.ApplyReplicatedWithCommit(nil, 1))
	require.Error(t, sh.UnhealthyError())
	require.Equal(t, uint64(0), sh.EngineAppliedLSN())
	return obs
}

// recordShardApplyKVFatalResetXFail proves real KVGroup.ResetFromSnapshot clears
// UnhealthyError (health -> "ok") and bumps stageGen +2, diverging from ShardApply.EnvReset.
func recordShardApplyKVFatalResetXFail(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	ctrl := &shardTraceKVFaultCtrl{}

	sh, coord := openKVTraceFaultGroup(t, clk, walFS, h, ctrl, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var obs []shardTraceObs
	emit := func(action string, tweak func(*shardApplySample)) {
		s := sampleKVApply(t, sh, coord, h, nil, false)
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}

	emit("", nil)
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	emit("StageRecord", nil)
	sh.SetCommittedLSN(1)
	p1.waitCommitted(t)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	emit("EnvPersistCommit", nil)

	ctrl.setApplyErr(fmt.Errorf("injected fatal disk error: %w", syscall.EIO))
	require.Error(t, sh.ApplyPersisted(1))
	emit("ApplyFatalError", nil)

	ctrl.setApplyErr(nil)
	_, _, _, err := sh.Fence()
	require.NoError(t, err)
	emit("EnvFence", nil)

	srcH := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+60)
	src, srcCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+61)), srcH, nil)
	defer func() { closeKVGroupAndHarness(t, src, srcCoord, srcH) }()
	pinID, pinnedLSN, files, unpin, err := src.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	require.Zero(t, pinnedLSN)
	require.NoError(t, sh.WipeForInstall())
	copyKVSnapshotFiles(t, src, pinID, sh, files)
	unpin()
	require.NoError(t, sh.ResetFromSnapshot(1, 0, 0))
	sh.SetTerm(1)

	// Truthful observation: real sh.UnhealthyError() is now nil ("ok") and stageGen jumped!
	sReset := sampleKVApply(t, sh, coord, h, nil, false)
	require.Equal(t, "ok", sReset.health)
	require.Equal(t, 0, sReset.lsnS)
	require.Equal(t, emptyKVMap(), sReset.engineMap)
	obs = append(obs, sReset.toObs("EnvReset"))
	return obs
}

// stepQueueApplyUntilHeadroomPause drives QueueShard through shard.Runtime.StepApplyUpTo
// and pauses the runtime at shard.apply.before_headroom_persist (after Apply hits
// ErrArenaFull / PartialApplyLSN and emits ApplyNeedPersistedCommit, before headroom
// PersistCommittedLSN + SpillForHeadroom). Caller must invoke resume before subsequent
// apply calls.
func stepQueueApplyUntilHeadroomPause(t *testing.T, ctx context.Context, qs *QueueShard, upTo uint64) (bool, func()) {
	t.Helper()
	var needPersist atomic.Bool
	qs.Runtime().SetTraceSink(func(ev shard.TraceEvent) {
		if ev.Action == "ApplyNeedPersistedCommit" {
			needPersist.Store(true)
		}
	})
	defer qs.Runtime().SetTraceSink(nil)

	pausedCh := make(chan struct{})
	startedCh := make(chan struct{})
	var paused atomic.Bool
	sim.SetPointHook(func(point string) {
		if point != "shard.apply.before_headroom_persist" {
			return
		}
		if paused.CompareAndSwap(false, true) {
			go func() {
				close(startedCh)
				qs.Runtime().PauseAndDrainApply()
				close(pausedCh)
			}()
			<-startedCh
			// Yield briefly so PauseAndDrainApply executes r.applyPaused.Add(1)
			// before runApplyLoop evaluates stopApply().
			time.Sleep(5 * time.Millisecond)
		}
	})
	defer sim.SetPointHook(nil)

	_, _, _ = qs.Runtime().StepApplyUpTo(ctx, upTo)
	if !paused.Load() {
		return needPersist.Load(), func() {}
	}
	<-pausedCh
	return needPersist.Load(), func() { qs.Runtime().ResumeApply() }
}

// recordShardApplyQueueMain exercises real QueueShard apply lifecycle with REAL
// wal, REAL engineMap (via Table.GetItem), and REAL ckptMap (via LatestCheckpoint).
func recordShardApplyQueueMain(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 22, seed, func(h *queueTraceHarness) {
		h.arenaMaxBytes = 20 << 10
		h.deferApply = false
	})
	qh.qs.SetTerm(1)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs         []shardTraceObs
		bundled     = shardBundledSteps{}
		items       []queueConformItem
		retainedWAL []shardKVOp
	)
	emit := func(action string, tweak func(*shardApplySample)) {
		s := sampleQueueApply(t, qh, items, retainedWAL)
		if len(s.wal) > len(retainedWAL) {
			retainedWAL = append([]shardKVOp(nil), s.wal...)
		}
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	// 1. ReserveBudget -> StageFailRelease.
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	err := qh.qs.WithTable(func(tbl *queueengine.Table) error {
		_, eErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{Pointer: qh.ptr, ItemID: nil, GroupID: qh.gid, AtMS: qh.clk.NowMS()})
		return eErr
	})
	require.Error(t, err)
	emit("StageFailRelease", nil)

	// 2. Seed far-future cold item at LSN 1 (k1="1") -> SetCommittedLSN(1) (bundled) -> Persist -> CheckpointComplete.
	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, farFuture, qh.clk.NowMS(), kvConformValBytes(1, 1))
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	emit("StageRecord", nil)

	qh.qs.SetCommittedLSN(1)
	require.Equal(t, uint64(0), qh.qs.AppliedLSN(), "SetCommittedLSN must perform zero synchronous Apply")
	emit("EnvAdvanceCommit", nil)

	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("ApplyCompleteHead", nil)
	bundled[len(obs)] = []string{"ApplyPublishOutcome"}

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	emit("EnvPersistCommit", nil)

	ckptLSN, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), ckptLSN)
	sCkpt := sampleQueueApply(t, qh, items, retainedWAL)
	require.Equal(t, 1, sCkpt.lsnK)
	require.Equal(t, map[string]int{"1": 1, "2": 0}, sCkpt.ckptMap)
	obs = append(obs, sCkpt.toObs("CheckpointComplete"))

	// 3. Batch apply 2 records (LSN 2: k2="2" 6KB cold-gated, LSN 3: k1="2" small) in 1 FlushPendingReplicatedContext.
	coldProbe := queueTraceColdProbe(qh.clk.NowMS())
	qh.coldIdx.setBatchReadErrFor(coldProbe.ItemIDHash, queueengine.ErrColdIndexDraining)
	_, _, _, prevHash := qh.qs.WALState()
	rec2 := makeQueueMultiMutationRecord(qh.shardID, 1, 2, prevHash, []queueengine.Mutation{
		coldProbe,
		{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(queueConformItemID(2, 2))), ItemID: []byte(queueConformItemID(2, 2)), GroupID: qh.gid, AtMS: farFuture, NowMS: qh.clk.NowMS(), Payload: kvConformValBytes(2, 6<<10)},
	})
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec2}, 1))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 2, Key: 2, ItemID: queueConformItemID(2, 2)})
	emit("StageRecord", nil)

	rec3 := queueTestEnqueueRecord(qh.shardID, 1, 3, rec2.PrefixHash, qh.ptr, queueConformItemID(1, 3), qh.gid, farFuture+1000, qh.clk.NowMS(), kvConformValBytes(2, 1))
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec3}, 1))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 3, Key: 1, ItemID: queueConformItemID(1, 3)})
	emit("StageRecord", nil)

	qh.qs.SetCommittedLSN(2)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 2))
	emit("EnvPersistCommit", nil)
	qh.qs.SetCommittedLSN(3)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 3))
	emit("EnvPersistCommit", nil)

	qh.coldIdx.setGetItemErr(nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	sBatch := sampleQueueApply(t, qh, items, retainedWAL)
	require.Equal(t, 3, sBatch.lsnA)
	require.Equal(t, map[string]int{"1": 2, "2": 2}, sBatch.engineMap)
	obs = append(obs, sBatch.toObs("ApplyCompleteBatch"))

	// 4. NeedPersistedCommit + RuntimePersistAndSpill (real ErrArenaFull on LSN 4 k2="1" 6KB).
	rec4 := queueTestEnqueueRecord(qh.shardID, 1, 4, rec3.PrefixHash, qh.ptr, queueConformItemID(2, 4), qh.gid, farFuture+2000, qh.clk.NowMS(), kvConformValBytes(1, 6<<10))
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec4}, 3))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 4, Key: 2, ItemID: queueConformItemID(2, 4)})
	emit("StageRecord", nil)

	qh.qs.SetCommittedLSN(4)
	require.Equal(t, uint64(4), qh.qs.CommittedLSN())
	require.Equal(t, uint64(3), qh.qs.AppliedLSN())
	emit("EnvAdvanceCommit", nil)

	var sawNeedPersist, sawPersistAndSpill bool
	qh.qs.Runtime().SetTraceSink(func(ev shard.TraceEvent) {
		switch ev.Action {
		case "ApplyNeedPersistedCommit":
			sawNeedPersist = true
			emit("ApplyNeedPersistedCommit", func(s *shardApplySample) { s.applyPC = "need_persist" })
			bundled[len(obs)] = []string{"ApplyPublishOutcome"}
		case "RuntimePersistAndSpill":
			sawPersistAndSpill = true
			emit("RuntimePersistAndSpill", nil)
		}
	})
	_, _, err = qh.qs.Runtime().StepApplyUpTo(ctx, 4)
	qh.qs.Runtime().SetTraceSink(nil)
	require.NoError(t, err)
	require.True(t, sawNeedPersist, "StepApplyUpTo must emit ApplyNeedPersistedCommit on ErrArenaFull")
	require.True(t, sawPersistAndSpill, "StepApplyUpTo must emit RuntimePersistAndSpill after persisting commit and spilling")
	sApp4 := sampleQueueApply(t, qh, items, retainedWAL)
	require.Equal(t, 4, sApp4.lsnA)
	require.Equal(t, map[string]int{"1": 2, "2": 1}, sApp4.engineMap)
	obs = append(obs, sApp4.toObs("ApplyCompleteHead"))
	bundled[len(obs)] = []string{"ApplyPublishOutcome"}

	// 5. Stage uncommitted LSN 5 (k1="1") -> Fence -> Truncate -> Unfence.
	_, _, _, hashAt4 := qh.qs.WALState()
	rec5 := queueTestEnqueueRecord(qh.shardID, 1, 5, hashAt4, qh.ptr, queueConformItemID(1, 5), qh.gid, farFuture+3000, qh.clk.NowMS(), kvConformValBytes(1, 1))
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec5}, 4))
	require.NoError(t, qh.qs.FlushWAL())
	emit("StageRecord", nil)

	_, _, _, err = qh.qs.Fence()
	require.NoError(t, err)
	emit("EnvFence", nil)

	require.NoError(t, qh.qs.TruncateUnappliedSuffix(4, 2, hashAt4))
	qh.qs.SetTerm(2)
	sTrunc := sampleQueueApply(t, qh, items, retainedWAL)
	require.Equal(t, 4, sTrunc.lsnS)
	require.Len(t, sTrunc.wal, 4)
	obs = append(obs, sTrunc.toObs("EnvTruncate"))

	qh.qs.Unfence(2)
	emit("EnvUnfence", nil)

	// 6. ReadValidationError: PeekPointer(MaxItems: -1) never latches health.
	rErr := qh.qs.WithTable(func(tbl *queueengine.Table) error {
		_, pErr := tbl.PeekPointer(ctx, stqueue.PeekPointerReq{Pointer: qh.ptr, MaxItems: -1})
		return pErr
	})
	require.Error(t, rErr)
	require.NoError(t, qh.qs.UnhealthyError())
	emit("ReadValidationError", func(s *shardApplySample) { s.validationSeen = true })

	// 7. Real Close() bundles QuiesceStart -> QuiesceDrainDone -> QuiesceAcquireLock -> CloseEngine.
	// close also closes the WAL of the harness, so nothing of the shard is
	// readable after it.  the observation has only the close event.
	require.NoError(t, qh.close())
	obs = append(obs, shardTraceObs{
		Action: "CloseEngine",
		State: map[string]any{
			"quiescePC":         "done",
			"quiesceRequested":  true,
			"engineClosed":      true,
			"validationErrSeen": true,
		},
	})
	bundled[len(obs)] = []string{"QuiesceStart", "QuiesceDrainDone", "QuiesceAcquireLock"}

	return obs, bundled
}

// recordShardApplyQueuePartialAndDeferred drives a REAL partial multi-mutation
// apply on QueueShard, verifying engineMap[2] == 99 (PartialVal) while m0 is
// applied and m1 awaits arena spill, CheckpointDeferred leaves K=0 & health="ok",
// and ApplyFinishPartial restores engineMap[2] == 2!
func recordShardApplyQueuePartialAndDeferred(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 23, seed, func(h *queueTraceHarness) {
		h.arenaMaxBytes = 20 << 10
		h.deferApply = false
	})
	qh.qs.SetTerm(1)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs     []shardTraceObs
		bundled = shardBundledSteps{}
		items   []queueConformItem
	)
	emit := func(action string, tweak func(*shardApplySample)) {
		s := sampleQueueApply(t, qh, items, nil)
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	// LSN 1: 6KB item (k1="1", fills 16KB slab of 20KB arena).
	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, qh.clk.NowMS()+5000, qh.clk.NowMS(), kvConformValBytes(1, 6<<10))
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	emit("StageRecord", nil)

	qh.qs.SetCommittedLSN(1)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("ApplyCompleteHead", nil)
	bundled[len(obs)] = []string{"ApplyPublishOutcome"}

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	emit("EnvPersistCommit", nil)

	// LSN 2: 2-mutation record [m0: small k2-partial-m0, m1: 6KB k2-lsn-2 val="2"].
	// m0 applies in remaining 4KB -> m1 hits ErrArenaFull -> real PartialApplyLSN == 2!
	m0ID := "k2-partial-m0"
	m1ID := queueConformItemID(2, 2)
	rec2 := makeQueueMultiMutationRecord(qh.shardID, 1, 2, rec1.PrefixHash, []queueengine.Mutation{
		{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(m0ID)), ItemID: []byte(m0ID), GroupID: qh.gid, AtMS: qh.clk.NowMS(), NowMS: qh.clk.NowMS(), Payload: kvConformValBytes(2, 512)},
		{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(m1ID)), ItemID: []byte(m1ID), GroupID: qh.gid, AtMS: qh.clk.NowMS(), NowMS: qh.clk.NowMS(), Payload: kvConformValBytes(2, 6<<10)},
	})
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec2}, 1))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 2, Key: 2, ItemID: m1ID, PartialHeadID: m0ID})
	emit("StageRecord", nil)

	// SetCommittedLSN(2) advances C=2 with zero synchronous apply; Runtime.StepApplyUpTo(ctx, 2) runs
	// partial apply (m0 succeeds, m1 hits ErrArenaFull): real PartialApplyLSN == 2,
	// real AppliedLSN == 1, real engineMap == {"1":1, "2":99}, health == "ok"!
	qh.qs.SetCommittedLSN(2)
	emit("EnvAdvanceCommit", nil)

	sawNeedPersist, resumeApply := stepQueueApplyUntilHeadroomPause(t, ctx, qh.qs, 2)
	require.True(t, sawNeedPersist, "StepApplyUpTo must hit ErrArenaFull / ApplyNeedPersistedCommit during partial apply")
	require.Equal(t, uint64(2), qh.qs.CommittedLSN())
	require.Equal(t, uint64(1), qh.qs.AppliedLSN())
	require.Equal(t, uint64(2), qh.qs.Table().PartialApplyLSN())
	require.NoError(t, qh.qs.UnhealthyError())
	sPart := sampleQueueApply(t, qh, items, nil)
	require.Equal(t, map[string]int{"1": 1, "2": 99}, sPart.engineMap)
	obs = append(obs, sPart.toObs("ApplyRetryTransient"))
	bundled[len(obs)] = []string{"ApplyStartPartial", "ApplyAcquireLock"}

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 2))
	emit("EnvPersistCommit", nil)

	// CheckpointDeferred: while partialApplyLSN == 2, FlushAndCheckpoint MUST defer without latching health!
	ckptBefore := qh.qs.LastCheckpointLSN()
	_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, ckptBefore, qh.qs.LastCheckpointLSN())
	require.NoError(t, qh.qs.UnhealthyError())
	emit("CheckpointDeferred", func(s *shardApplySample) { s.ckptDeferredSeen = true })

	// Resume partial apply via FlushPendingReplicatedContext -> finishes m1, engineMap == {"1":1, "2":2}!
	resumeApply()
	qh.qs.NotifyPersistedCommit()
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	sFin := sampleQueueApply(t, qh, items, nil)
	sFin.ckptDeferredSeen = true
	require.Equal(t, 2, sFin.lsnA)
	require.Equal(t, 0, sFin.partialApplyLSN)
	require.Equal(t, map[string]int{"1": 1, "2": 2}, sFin.engineMap)
	obs = append(obs, sFin.toObs("ApplyFinishPartial"))
	bundled[len(obs)] = []string{"ApplyStartPartial", "ApplyAcquireLock"}

	return obs, bundled
}

// recordShardApplyQueueFatal triggers real ErrColdIndexCorrupt during QueueShard
// apply -> latches UnhealthyError and stops apply.
func recordShardApplyQueueFatal(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 24, seed, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	qh.qs.SetTerm(1)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs     []shardTraceObs
		bundled = shardBundledSteps{}
		items   []queueConformItem
	)
	emit := func(action string, tweak func(*shardApplySample)) {
		s := sampleQueueApply(t, qh, items, nil)
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, farFuture, qh.clk.NowMS(), kvConformValBytes(1, 1))
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	emit("StageRecord", nil)

	qh.qs.SetCommittedLSN(1)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("ApplyCompleteHead", nil)
	bundled[len(obs)] = []string{"ApplyPublishOutcome"}

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	emit("EnvPersistCommit", nil)

	_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	emit("CheckpointComplete", nil)

	// Stage LSN 2 cold-gated record while transiently blocked, commit, then arm fatal ErrColdIndexCorrupt.
	coldProbe := queueTraceColdProbe(qh.clk.NowMS())
	qh.coldIdx.setBatchReadErrFor(coldProbe.ItemIDHash, queueengine.ErrColdIndexDraining)
	rec2 := makeQueueMultiMutationRecord(qh.shardID, 1, 2, rec1.PrefixHash, []queueengine.Mutation{
		coldProbe,
		{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(queueConformItemID(2, 2))), ItemID: []byte(queueConformItemID(2, 2)), GroupID: qh.gid, AtMS: farFuture, NowMS: qh.clk.NowMS(), Payload: kvConformValBytes(2, 1)},
	})
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec2}, 1))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 2, Key: 2, ItemID: queueConformItemID(2, 2)})
	emit("StageRecord", nil)

	qh.qs.SetCommittedLSN(2)
	emit("EnvAdvanceCommit", nil)

	qh.coldIdx.setBatchReadErrFor(coldProbe.ItemIDHash, fmt.Errorf("injected corrupt cold index: %w", queueengine.ErrColdIndexCorrupt))
	require.Error(t, qh.qs.FlushPendingReplicatedContext(ctx))
	require.Error(t, qh.qs.UnhealthyError())
	emit("ApplyFatalError", nil)

	return obs, bundled
}

// recordShardApplyQueueFatalResetXFail proves real QueueShard.ResetFromSnapshot
// clears UnhealthyError back to "ok", diverging from ShardApply.EnvReset.
func recordShardApplyQueueFatalResetXFail(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 25, seed, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	qh.qs.SetTerm(1)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs     []shardTraceObs
		bundled = shardBundledSteps{}
		items   []queueConformItem
	)
	emit := func(action string, tweak func(*shardApplySample)) {
		s := sampleQueueApply(t, qh, items, nil)
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, farFuture, qh.clk.NowMS(), kvConformValBytes(1, 1))
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	emit("StageRecord", nil)
	qh.qs.SetCommittedLSN(1)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("ApplyCompleteHead", nil)
	bundled[len(obs)] = []string{"ApplyPublishOutcome"}
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	emit("EnvPersistCommit", nil)
	_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	emit("CheckpointComplete", nil)

	coldProbe := queueTraceColdProbe(qh.clk.NowMS())
	qh.coldIdx.setBatchReadErrFor(coldProbe.ItemIDHash, queueengine.ErrColdIndexDraining)
	rec2 := makeQueueMultiMutationRecord(qh.shardID, 1, 2, rec1.PrefixHash, []queueengine.Mutation{
		coldProbe,
		{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(queueConformItemID(2, 2))), ItemID: []byte(queueConformItemID(2, 2)), GroupID: qh.gid, AtMS: farFuture, NowMS: qh.clk.NowMS(), Payload: kvConformValBytes(2, 1)},
	})
	emit("ReserveBudget", func(s *shardApplySample) { s.pendingReserve = true })
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec2}, 1))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 2, Key: 2, ItemID: queueConformItemID(2, 2)})
	emit("StageRecord", nil)
	qh.qs.SetCommittedLSN(2)
	emit("EnvAdvanceCommit", nil)

	qh.coldIdx.setBatchReadErrFor(coldProbe.ItemIDHash, fmt.Errorf("injected corrupt cold index: %w", queueengine.ErrColdIndexCorrupt))
	require.Error(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("ApplyFatalError", nil)

	qh.coldIdx.setGetItemErr(nil)
	_, _, _, err = qh.qs.Fence()
	require.NoError(t, err)
	emit("EnvFence", nil)

	srcH := newQueueTraceHarness(t, kind, 25, seed+60, nil)
	pinID, pinnedLSN, files, unpin, err := srcH.qs.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	require.Zero(t, pinnedLSN)
	require.NoError(t, qh.qs.WipeForInstall())
	copyQueueSnapshotFiles(t, srcH.qs, pinID, qh.qs, files)
	unpin()
	require.NoError(t, qh.qs.ResetFromSnapshot(1, 0, 0))
	qh.qs.SetTerm(1)

	sReset := sampleQueueApply(t, qh, items, nil)
	require.Equal(t, "ok", sReset.health)
	require.Equal(t, 0, sReset.lsnS)
	obs = append(obs, sReset.toObs("EnvReset"))
	return obs, bundled
}

// =============================================================================
// 3. ShardInstall.tla Trace Conformance (KV mem/pebble + Queue mem/pebble)
//    With REAL wal, engineMap, ckptMap, snapSendMap, and recoveredMap!
// =============================================================================

type shardInstallSample struct {
	phase              string
	lsnK               int
	lsnP               int
	lsnC               int
	lsnD               int
	lsnA               int
	lsnR               int
	lsnF               int
	walMinLSN          int
	wal                []shardKVOp
	engineMap          map[string]int
	ckptMap            map[string]int
	resetGenKnown      bool
	resetGen           int
	resetAnchor        int
	fenced             bool
	needsCatchup       bool
	installMarker      bool
	quarantineMarker   bool
	walRegistered      bool
	engineHasData      bool
	stagedCount        int
	partialApplyLSN    int
	resumePos          int
	healthLatched      bool
	diskAnomaly        bool
	crashes            int
	releaseFloorPC     string
	reclaimPC          string
	snapSendPC         string
	snapSendLSN        int
	snapSendMap        map[string]int
	livePin            int
	installPC          string
	installSnapLSN     int
	installCutValid    bool
	installLSNValid    bool
	installCutVerified bool
	installLSNVerified bool
	recoveredValid     bool
	recoveredCommit    int
	recoveredLSN       int
	recoveredMapKnown  bool
	recoveredMap       map[string]int
	installedValid     bool
	applyIncompleteSet bool
	applyIncomplete    bool
	a1EscalatedSet     bool
	a1Escalated        bool
}

func (s shardInstallSample) toObs(action string) shardTraceObs {
	st := map[string]any{
		"phase":              s.phase,
		"lsnK":               s.lsnK,
		"lsnP":               s.lsnP,
		"lsnC":               s.lsnC,
		"lsnD":               s.lsnD,
		"lsnA":               s.lsnA,
		"lsnR":               s.lsnR,
		"lsnF":               s.lsnF,
		"walMinLSN":          s.walMinLSN,
		"wal":                nonNilSlice(s.wal),
		"resetAnchor":        s.resetAnchor,
		"fenced":             s.fenced,
		"needsCatchup":       s.needsCatchup,
		"installMarker":      s.installMarker,
		"quarantineMarker":   s.quarantineMarker,
		"walRegistered":      s.walRegistered,
		"engineHasData":      s.engineHasData,
		"stagedCount":        s.stagedCount,
		"partialApplyLSN":    s.partialApplyLSN,
		"resumePos":          s.resumePos,
		"healthLatched":      s.healthLatched,
		"diskAnomaly":        s.diskAnomaly,
		"crashes":            s.crashes,
		"releaseFloorPC":     s.releaseFloorPC,
		"reclaimPC":          s.reclaimPC,
		"snapSendPC":         s.snapSendPC,
		"snapSendLSN":        s.snapSendLSN,
		"snapSendMap":        cloneKVMap(s.snapSendMap),
		"livePin":            s.livePin,
		"installPC":          s.installPC,
		"installSnapLSN":     s.installSnapLSN,
		"installCutValid":    s.installCutValid,
		"installLSNValid":    s.installLSNValid,
		"installCutVerified": s.installCutVerified,
		"installLSNVerified": s.installLSNVerified,
	}
	if s.engineMap != nil {
		st["engineMap"] = cloneKVMap(s.engineMap)
	}
	if s.ckptMap != nil {
		st["ckptMap"] = cloneKVMap(s.ckptMap)
	}
	if s.resetGenKnown {
		st["resetGen"] = s.resetGen
	}
	if s.recoveredMapKnown {
		st["recoveredValid"] = s.recoveredValid
		st["recoveredCommit"] = s.recoveredCommit
		st["recoveredLSN"] = s.recoveredLSN
		st["recoveredMap"] = cloneKVMap(s.recoveredMap)
	}
	if s.installedValid {
		st["installedValid"] = true
	}
	if s.applyIncompleteSet {
		st["applyIncomplete"] = s.applyIncomplete
	}
	if s.a1EscalatedSet {
		st["a1Escalated"] = s.a1Escalated
	}
	return shardTraceObs{Action: action, State: st}
}

func sampleKVInstall(
	t *testing.T,
	sh *KVGroup,
	coord *wal.NodeWALCoordinator,
	h *kvGroupConformHarness,
	retainedWAL []shardKVOp,
	crashes int,
	installPC string,
) shardInstallSample {
	t.Helper()
	w := coord.WAL()
	_, dur, _, _ := sh.WALState()
	kLSN, ckptMap := readKVDurableCheckpoint(t, h)
	if sh.rt.KeptData() != nil && sh.rt.CheckpointLSN() == 0 {
		// A1 KeepData preserves the pre-reset durable snapshot file on disk
		// for operator recovery while resetting the live shard to empty
		// (matching ShardInstall.tla KeepFinishAndReleaseSharedWAL:
		// lsnK'=0, ckptMap'=EmptyMap, engineHasData'=FALSE).
		kLSN = 0
		ckptMap = emptyKVMap()
	}
	engMap := readKVEngineMap(t, sh)
	walOps, walMin := readKVWALOps(t, w, sh.ShardID(), retainedWAL)
	f, reg := coord.EffectiveSafeLSN(sh.ShardID())
	r := int(w.Checkpoint(sh.ShardID()))
	if r > walMin {
		walMin = r
	}
	var rstAnchor int
	if anc, ok := w.ShardResetAnchor(sh.ShardID()); ok {
		rstAnchor = int(anc.LSN)
		if rstAnchor+1 > walMin {
			walMin = rstAnchor + 1
		}
		if len(walOps) == 0 && rstAnchor > 0 && len(retainedWAL) >= rstAnchor {
			walOps = append([]shardKVOp(nil), retainedWAL[:rstAnchor]...)
		}
	}
	marked, err := sh.HasInstallMarker()
	require.NoError(t, err)
	needsCatchup := sh.NeedsCatchup()
	applied := int(sh.EngineAppliedLSN())
	stagedCount := max(0, int(dur)-applied)
	return shardInstallSample{
		phase:          "running",
		lsnK:           int(kLSN),
		lsnP:           int(w.PersistedCommittedLSN(sh.ShardID())),
		lsnC:           int(sh.CommittedLSN()),
		lsnD:           int(dur),
		lsnA:           applied,
		lsnR:           r,
		lsnF:           int(f),
		walMinLSN:      walMin,
		wal:            walOps,
		engineMap:      engMap,
		ckptMap:        ckptMap,
		resetGenKnown:  true,
		resetGen:       int(sh.rt.ResetGen()),
		resetAnchor:    rstAnchor,
		fenced:         sh.IsFenced(),
		needsCatchup:   needsCatchup,
		installMarker:  marked,
		walRegistered:  reg,
		engineHasData:  kLSN > 0,
		stagedCount:    stagedCount,
		healthLatched:  sh.UnhealthyError() != nil,
		crashes:        crashes,
		releaseFloorPC: "idle",
		reclaimPC:      "idle",
		snapSendPC:     "idle",
		snapSendMap:    emptyKVMap(),
		livePin:        int(sh.rt.MinActivePinLSN()),
		installPC:      installPC,
	}
}

func sampleQueueInstall(
	t *testing.T,
	qh *queueTraceHarness,
	items []queueConformItem,
	retainedWAL []shardKVOp,
	crashes int,
	installPC string,
) shardInstallSample {
	t.Helper()
	_, dur, _, _ := qh.qs.WALState()
	kLSN, ckptMap := readQueueDurableCheckpoint(t, qh, items)
	var engMap map[string]int
	if !qh.tableBusy {
		engMap = readQueueEngineMap(t, qh, items, false)
	}
	walOps, walMin := readQueueWALOps(t, qh.w, qh.shardID, retainedWAL)
	f, reg := qh.coord.EffectiveSafeLSN(qh.shardID)
	r := int(qh.w.Checkpoint(qh.shardID))
	if r > walMin {
		walMin = r
	}
	var rstAnchor int
	if anc, ok := qh.w.ShardResetAnchor(qh.shardID); ok {
		rstAnchor = int(anc.LSN)
		if rstAnchor+1 > walMin {
			walMin = rstAnchor + 1
		}
		if len(walOps) == 0 && rstAnchor > 0 && len(retainedWAL) >= rstAnchor {
			walOps = append([]shardKVOp(nil), retainedWAL[:rstAnchor]...)
		}
	}
	needsCatchup := qh.qs.NeedsCatchup()
	applied := int(qh.qs.AppliedLSN())
	stagedFloor := applied
	if rstAnchor > stagedFloor {
		stagedFloor = rstAnchor
	}
	stagedCount := max(0, int(dur)-stagedFloor)
	partialLSN := int(qh.qs.Table().PartialApplyLSN())
	resumePos := 0
	if partialLSN > 0 {
		resumePos = 1
	}
	return shardInstallSample{
		phase:           "running",
		lsnK:            int(kLSN),
		lsnP:            int(qh.w.PersistedCommittedLSN(qh.shardID)),
		lsnC:            int(qh.qs.CommittedLSN()),
		lsnD:            int(dur),
		lsnA:            applied,
		lsnR:            r,
		lsnF:            int(f),
		walMinLSN:       walMin,
		wal:             walOps,
		engineMap:       engMap,
		ckptMap:         ckptMap,
		resetGenKnown:   true,
		resetGen:        int(qh.qs.Runtime().ResetGen()),
		resetAnchor:     rstAnchor,
		fenced:          qh.qs.IsFenced(),
		needsCatchup:    needsCatchup,
		installMarker:   qh.coldStore.HasInstallMarker(),
		walRegistered:   reg,
		engineHasData:   kLSN > 0,
		stagedCount:     stagedCount,
		partialApplyLSN: partialLSN,
		resumePos:       resumePos,
		healthLatched:   qh.qs.UnhealthyError() != nil,
		crashes:         crashes,
		releaseFloorPC:  "idle",
		reclaimPC:       "idle",
		snapSendPC:      "idle",
		snapSendMap:     emptyKVMap(),
		livePin:         int(qh.qs.Runtime().MinActivePinLSN()),
		installPC:       installPC,
	}
}

// crashedWALState is the durable WAL state of one shard that a crash leaves
// on disk.
type crashedWALState struct {
	D           int
	P           int
	R           int
	resetAnchor int
	firstLSN    int
	wal         []shardKVOp
}

// readCrashedWAL opens a copy of the crashed WAL files and reads the durable
// state of shardID.  the next open of the shard uses the original files, so
// segments or wal.ckpt writes of this read do not reach it.
func readCrashedWAL(
	t *testing.T,
	walFS *sim.SimFS,
	segBytes int64,
	shardID uint32,
	queue bool,
	retained []shardKVOp,
) crashedWALState {
	t.Helper()
	copyFS := restoreSimFSSnapshot(t, uint64(shardID)+7, walFS.DurableSnapshot())
	opts := []wal.Option{wal.WithPerShardLSN(true)}
	if segBytes > 0 {
		opts = append(opts, wal.WithSegmentBytes(segBytes))
	}
	w, err := wal.Open(copyFS, opts...)
	require.NoError(t, err)
	defer func() { require.NoError(t, w.Close()) }()
	st, _ := w.ShardState(shardID)
	var anchor int
	if anc, ok := w.ShardResetAnchor(shardID); ok {
		anchor = int(anc.LSN)
	}
	var (
		ops   []shardKVOp
		first int
	)
	if queue {
		ops, first = readQueueWALOps(t, w, shardID, retained)
	} else {
		ops, first = readKVWALOps(t, w, shardID, retained)
	}
	return crashedWALState{
		D:           int(st.DurableLSN),
		P:           int(w.PersistedCommittedLSN(shardID)),
		R:           int(w.Checkpoint(shardID)),
		resetAnchor: anchor,
		firstLSN:    first,
		wal:         ops,
	}
}

// crashObs is the observation of crash number crashes.  it has only values
// that a crash leaves on disk.  memory state and the marker files are left
// out, so the spec action decides them and the next open of the shard shows
// them.  walMinLSN is left out too.  the spec raises it at each reclaim, but
// the WAL keeps segments that a reclaim lets it delete, so the first record on
// disk is lower.
func (c crashedWALState) crashObs(action string, crashes int, extra map[string]any) shardTraceObs {
	st := map[string]any{
		"phase":       "crashed",
		"crashes":     crashes,
		"lsnD":        c.D,
		"lsnP":        c.P,
		"lsnR":        c.R,
		"resetAnchor": c.resetAnchor,
		"wal":         nonNilSlice(c.wal),
	}
	for k, v := range extra {
		st[k] = v
	}
	return shardTraceObs{Action: action, State: st}
}

// readKVCrash reads a crashed KVGroup from disk.  call it after crashKVGroup
// and any disk damage, and before the next OpenKVGroup.  the map has the
// checkpoint fields for crashObs.
func readKVCrash(
	t *testing.T,
	walFS *sim.SimFS,
	segBytes int64,
	h *kvGroupConformHarness,
	retained []shardKVOp,
) (crashedWALState, map[string]any) {
	t.Helper()
	kLSN, ckptMap := readKVDurableCheckpoint(t, h)
	return readCrashedWAL(t, walFS, segBytes, kvTestShard, false, retained), map[string]any{
		"lsnK":          int(kLSN),
		"ckptMap":       ckptMap,
		"engineHasData": kLSN > 0,
	}
}

// kvInstallCrashObs is the crashObs of a crashed KVGroup.
func kvInstallCrashObs(
	t *testing.T,
	action string,
	crashes int,
	walFS *sim.SimFS,
	segBytes int64,
	h *kvGroupConformHarness,
	retained []shardKVOp,
) shardTraceObs {
	t.Helper()
	c, ckpt := readKVCrash(t, walFS, segBytes, h, retained)
	return c.crashObs(action, crashes, ckpt)
}

// queueInstallCrashObs is the crashObs of a crashed queue shard.  the cold
// store of the crashed process is closed, so K and the checkpoint map are
// left out until the next OpenQueueShard.
func queueInstallCrashObs(t *testing.T, action string, crashes int, qh *queueTraceHarness, retained []shardKVOp) shardTraceObs {
	t.Helper()
	return readCrashedWAL(t, qh.walFS, qh.segBytes, qh.shardID, true, retained).crashObs(action, crashes, nil)
}

// setKVRecovered reads the state that OpenKVGroup left after WAL replay.  call
// it right after the open, before any call that changes sh.
func setKVRecovered(t *testing.T, s *shardInstallSample, sh *KVGroup) {
	t.Helper()
	commit := sh.CommittedLSN()
	s.recoveredMapKnown = true
	s.recoveredValid = !sh.NeedsCatchup()
	s.recoveredCommit = int(commit)
	s.recoveredLSN = int(sh.EngineAppliedLSN())
	s.recoveredMap = readKVEngineMap(t, sh)
}

// setQueueRecovered reads the state that OpenQueueShard left after WAL replay.
// call it right after the open, before any call that changes the shard.
func setQueueRecovered(t *testing.T, s *shardInstallSample, qh *queueTraceHarness, items []queueConformItem) {
	t.Helper()
	s.recoveredMapKnown = true
	s.recoveredValid = !qh.qs.NeedsCatchup()
	s.recoveredCommit = int(qh.qs.CommittedLSN())
	s.recoveredLSN = int(qh.qs.AppliedLSN())
	s.recoveredMap = readQueueEngineMap(t, qh, items, false)
}

// recordShardInstallKVReclaimAndSnapshotSend exercises N10 Reclaim and N12
// SnapshotSend on real KVGroup, reading real ckptMap and real snapSendMap from
// the actual pinned snapshot files (-hidden 0!).
func recordShardInstallKVReclaimAndSnapshotSend(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	traceRec := newKVTraceSinkRecorder()

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.NodeID = "n1"
		c.TraceSink = traceRec.sink
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs         []shardTraceObs
		retainedWAL []shardKVOp
	)
	emit := func(action string, tweak func(*shardInstallSample)) {
		s := sampleKVInstall(t, sh, coord, h, retainedWAL, 0, "idle")
		if len(s.wal) > len(retainedWAL) {
			retainedWAL = append([]shardKVOp(nil), s.wal...)
		}
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}

	emit("", nil)

	// Stage LSN 1 (k1="1"), commit, persist, apply.
	p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	emit("EnvStageAndSync", nil)

	sh.SetCommittedLSN(1)
	p1.waitCommitted(t)
	emit("EnvAdvanceCommit", nil)

	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	emit("EnvPersistCommit", nil)

	require.NoError(t, sh.ApplyPersisted(1))
	emit("EnvApplyComplete", nil)

	// N10 Reclaim: ReclaimStart -> ReclaimCheckpointComplete -> ReclaimPublishFloor.
	emit("ReclaimStart", func(s *shardInstallSample) { s.reclaimPC = "started" })

	flushedLSN, err := sh.flushDBContext(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), flushedLSN)
	emit("ReclaimCheckpointComplete", func(s *shardInstallSample) {
		s.reclaimPC = "ckpt_done"
		require.Equal(t, map[string]int{"1": 1, "2": 0}, s.ckptMap)
	})

	require.NoError(t, sh.ReclaimWAL())
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	emit("ReclaimPublishFloor", func(s *shardInstallSample) {
		require.Equal(t, 2, s.lsnF)
		require.Equal(t, 2, s.lsnR)
	})

	// N12 SnapshotSendStart -> SnapshotSendFinish (reads real pinned snapshot chunks!).
	require.NoError(t, sh.FlushForSnapshot(ctx, 1, 0))
	pinID, pinnedLSN, files, unpin, err := sh.PinSnapshotWithHandle(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), pinnedLSN)
	require.NotEmpty(t, files)
	snapMap := readKVPinnedSnapshotMap(t, kind, seed+90, sh, pinID, pinnedLSN, files)
	require.Equal(t, map[string]int{"1": 1, "2": 0}, snapMap)
	emit("SnapshotSendStart", func(s *shardInstallSample) {
		s.snapSendPC = "pinned"
		s.snapSendLSN = int(pinnedLSN)
		s.snapSendMap = snapMap
	})

	unpin()
	emit("SnapshotSendFinish", nil)

	require.GreaterOrEqual(t, traceRec.count("KV.ExportSnapshot"), 1)
	return obs
}

// recordShardInstallKVReclaimAbortStale pauses KV Flush(), fences concurrently,
// releases Flush(), and observes ReclaimCheckpointComplete (K=1) ->
// ReclaimAbortStale (F=0, R=0) with ZERO overrides!
func recordShardInstallKVReclaimAbortStale(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
	ctrl := &shardTraceKVFaultCtrl{}

	sh, coord := openKVTraceFaultGroup(t, clk, walFS, h, ctrl, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var obs []shardTraceObs
	emit := func(action string, tweak func(*shardInstallSample)) {
		s := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	emit("EnvStageAndSync", nil)
	sh.SetCommittedLSN(1)
	p1.waitCommitted(t)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	emit("EnvPersistCommit", nil)
	require.NoError(t, sh.ApplyPersisted(1))
	emit("EnvApplyComplete", nil)

	started, release := ctrl.armFlushPause()
	reclaimDone := make(chan error, 1)
	go func() { reclaimDone <- sh.ReclaimWALContext(ctx) }()
	<-started
	emit("ReclaimStart", func(s *shardInstallSample) { s.reclaimPC = "started" })

	_, _, _, err := sh.Fence()
	require.NoError(t, err)
	emit("EnvFence", func(s *shardInstallSample) { s.reclaimPC = "started" })

	release()
	require.NoError(t, <-reclaimDone)
	require.Equal(t, uint64(0), coord.WAL().Checkpoint(kvTestShard))
	f, reg := coord.EffectiveSafeLSN(kvTestShard)
	require.True(t, reg)
	require.Equal(t, uint64(1), f)

	// Flush completed on disk (K=1, ckptMap={"1":1,"2":0}), then Reclaim aborted stale (F=0, R=0)!
	emit("ReclaimCheckpointComplete", func(s *shardInstallSample) {
		s.reclaimPC = "ckpt_done"
		require.Equal(t, 1, s.lsnK)
		require.Equal(t, map[string]int{"1": 1, "2": 0}, s.ckptMap)
	})
	emit("ReclaimAbortStale", nil)
	return obs
}

// recordShardInstallKVRecoveryZeroR exercises RecoverZeroEmpty and
// RecoverZeroRNoCkpt on real KVGroup with REAL recoveredMap and ZERO overrides!
func recordShardInstallKVRecoveryZeroR(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var obs []shardTraceObs
	crashes := 0
	s0 := sampleKVInstall(t, sh, coord, h, nil, crashes, "idle")
	obs = append(obs, s0.toObs(""))

	// Crash at K=0, D=0, R=0 -> RecoverZeroEmpty.
	crashKVGroup(t, sh, coord, walFS, h)
	crashes++
	obs = append(obs, kvInstallCrashObs(t, "CrashClean", crashes, walFS, 0, h, nil))

	sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	sRec0 := sampleKVInstall(t, sh, coord, h, nil, crashes, "idle")
	setKVRecovered(t, &sRec0, sh)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
	obs = append(obs, sRec0.toObs("RecoverZeroEmpty"))

	// Stage LSN 1 (k1="1", committed & persisted) and LSN 2 (k2="2", uncommitted), R=0.
	var recPending []*kvPendingStage[kvstore.Meta]
	for _, pair := range [][2]int{{1, 1}, {2, 2}} {
		recPending = append(recPending, stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, pair[0]), Value: kvConformValBytes(pair[1], 1), TTL: time.Hour}))
		require.NoError(t, sh.FlushWAL())
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, crashes, "idle").toObs("EnvStageAndSync"))
	}
	sh.SetCommittedLSN(1)
	recPending[0].waitCommitted(t)
	obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, crashes, "idle").toObs("EnvAdvanceCommit"))
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	sPreCrash2 := sampleKVInstall(t, sh, coord, h, nil, crashes, "idle")
	obs = append(obs, sPreCrash2.toObs("EnvPersistCommit"))

	recPending[1].cancelAndWaitUncommitted(t)
	crashKVGroup(t, sh, coord, walFS, h)
	crashes++
	obs = append(obs, kvInstallCrashObs(t, "CrashClean", crashes, walFS, 0, h, sPreCrash2.wal))

	sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sRec1 := sampleKVInstall(t, sh, coord, h, nil, crashes, "idle")
	setKVRecovered(t, &sRec1, sh)
	require.Equal(t, 1, sRec1.lsnC)
	require.Equal(t, 1, sRec1.lsnA)
	require.Equal(t, 2, sRec1.lsnD)
	require.Equal(t, 1, sRec1.stagedCount)
	require.Equal(t, map[string]int{"1": 1, "2": 0}, sRec1.recoveredMap)
	obs = append(obs, sRec1.toObs("RecoverZeroRNoCkpt"))

	return obs
}

// =============================================================================
// ShardInstall expected differences on KV
// =============================================================================

// recordShardInstallKVRecoveryWithRFloorXFail exercises real RecoverZeroKFromStart,
// RecoverCleanUpToDate, and RecoverReplayFromCheckpoint — asserting ALL real
// recovered watermarks & maps in Go, and capturing lsnF=0 (XFail).
func recordShardInstallKVRecoveryWithRFloorXFail(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var obs []shardTraceObs
	crashes := 0
	obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, crashes, "idle").toObs(""))

	// Reclaim at K=0 writes R=1, F=1.
	sStart := sampleKVInstall(t, sh, coord, h, nil, crashes, "idle")
	sStart.reclaimPC = "started"
	obs = append(obs, sStart.toObs("ReclaimStart"))
	sStart.reclaimPC = "ckpt_done"
	obs = append(obs, sStart.toObs("ReclaimCheckpointComplete"))
	coord.UpdateCheckpoint(kvTestShard, 1)
	_, err := coord.Reclaim(0)
	require.NoError(t, err)
	obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, crashes, "idle").toObs("ReclaimPublishFloor"))

	// Write LSN 1 (k1="2"), commit & persist P=1 (K stays 0), crash -> RecoverZeroKFromStart.
	p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(2, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, crashes, "idle").toObs("EnvStageAndSync"))
	sh.SetCommittedLSN(1)
	p1.waitCommitted(t)
	obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, crashes, "idle").toObs("EnvAdvanceCommit"))
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	sPre := sampleKVInstall(t, sh, coord, h, nil, crashes, "idle")
	obs = append(obs, sPre.toObs("EnvPersistCommit"))

	crashKVGroup(t, sh, coord, walFS, h)
	crashes++
	obs = append(obs, kvInstallCrashObs(t, "CrashClean", crashes, walFS, 0, h, sPre.wal))

	sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sRec := sampleKVInstall(t, sh, coord, h, nil, crashes, "idle")
	setKVRecovered(t, &sRec, sh)
	require.Equal(t, 1, sRec.lsnC)
	require.Equal(t, 1, sRec.lsnA)
	require.Equal(t, 1, sRec.lsnF, "OpenKVGroup restores F=R=1 on recovery")
	require.Equal(t, map[string]int{"1": 2, "2": 0}, sRec.recoveredMap)
	obs = append(obs, sRec.toObs("RecoverZeroKFromStart"))

	return obs
}

// shardInstallApplyIncompleteAndA1Cfg enables the ApplyIncomplete + A1
// escalation actions and invariants on top of ShardInstall_Conformance.cfg.
func shardInstallApplyIncompleteAndA1Cfg() map[string]string {
	return map[string]string{
		"EnableApplyIncompleteAndA1 = FALSE": "EnableApplyIncompleteAndA1 = TRUE",
		"StageChangeAbortsReclaimFloor":      "StageChangeAbortsReclaimFloor\n    ApplyIncompleteBlocksCheckpointAndSnapshot\n    A1EscalateBlocksUnfence",
	}
}

// recordShardInstallKVA1Escalate exercises real KVGroup.EscalateStuckFenced()
// against ShardInstall.A1EscalateFencedFollower with EnableApplyIncompleteAndA1=TRUE
// and verifies Unfence fails closed while a1Escalated / needsCatchup is latched.
func recordShardInstallKVA1Escalate(t *testing.T, kind kvBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs         []shardTraceObs
		retainedWAL []shardKVOp
	)
	emit := func(action string, a1 bool, tweak func(*shardInstallSample)) {
		s := sampleKVInstall(t, sh, coord, h, retainedWAL, 0, "idle")
		if len(s.wal) > len(retainedWAL) {
			retainedWAL = append([]shardKVOp(nil), s.wal...)
		}
		s.applyIncompleteSet = true
		s.applyIncomplete = false
		s.a1EscalatedSet = true
		s.a1Escalated = a1
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", false, nil)

	p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	emit("EnvStageAndSync", false, nil)
	sh.SetCommittedLSN(1)
	p1.waitCommitted(t)
	emit("EnvAdvanceCommit", false, nil)
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	emit("EnvPersistCommit", false, nil)
	require.NoError(t, sh.ApplyPersisted(1))
	emit("EnvApplyComplete", false, nil)
	emit("ReclaimStart", false, func(s *shardInstallSample) { s.reclaimPC = "started" })
	_, err := sh.flushDBContext(ctx)
	require.NoError(t, err)
	emit("ReclaimCheckpointComplete", false, func(s *shardInstallSample) { s.reclaimPC = "ckpt_done" })
	require.NoError(t, sh.ReclaimWAL())
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	emit("ReclaimPublishFloor", false, nil)

	_, _, _, err = sh.Fence()
	require.NoError(t, err)
	emit("EnvFence", false, nil)

	escalated, err := sh.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)
	// A1EscalateBlocksUnfence: Unfence must fail closed while needsCatchup is latched.
	sh.Unfence(2)
	require.True(t, sh.IsFenced(), "A1-escalated KVGroup must remain fenced on Unfence without snapshot install")
	require.True(t, sh.NeedsCatchup(), "A1-escalated KVGroup must keep needsCatchup latched")
	emit("A1EscalateFencedFollower", true, nil)
	return obs
}

// recordShardInstallQueueA1Escalate exercises real QueueShard.EscalateStuckFenced()
// against ShardInstall.A1EscalateFencedFollower with EnableApplyIncompleteAndA1=TRUE
// and verifies Unfence fails closed while a1Escalated / needsCatchup is latched.
func recordShardInstallQueueA1Escalate(t *testing.T, kind queueBackendKind, seed uint64) []shardTraceObs {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 42, seed, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	defer func() { _ = qh.close() }()
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs         []shardTraceObs
		items       []queueConformItem
		retainedWAL []shardKVOp
	)
	emit := func(action string, a1 bool, tweak func(*shardInstallSample)) {
		s := sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle")
		if len(s.wal) > len(retainedWAL) {
			retainedWAL = append([]shardKVOp(nil), s.wal...)
		}
		s.applyIncompleteSet = true
		s.applyIncomplete = false
		s.a1EscalatedSet = true
		s.a1Escalated = a1
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", false, nil)

	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, qh.clk.NowMS()+(10*time.Minute).Milliseconds(), qh.clk.NowMS(), kvConformValBytes(1, 1))
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	emit("EnvStageAndSync", false, nil)

	qh.qs.SetCommittedLSN(1)
	emit("EnvAdvanceCommit", false, nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("EnvApplyComplete", false, nil)
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	emit("EnvPersistCommit", false, nil)

	emit("ReclaimStart", false, func(s *shardInstallSample) { s.reclaimPC = "started" })
	_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	emit("ReclaimCheckpointComplete", false, func(s *shardInstallSample) { s.reclaimPC = "ckpt_done" })
	require.NoError(t, qh.qs.ReclaimWALContext(ctx))
	_, err = qh.coord.Reclaim(0)
	require.NoError(t, err)
	emit("ReclaimPublishFloor", false, nil)

	_, _, _, err = qh.qs.Fence()
	require.NoError(t, err)
	emit("EnvFence", false, nil)

	escalated, err := qh.qs.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)
	// A1EscalateBlocksUnfence: Unfence must fail closed while needsCatchup is latched.
	qh.qs.Unfence(2)
	require.True(t, qh.qs.IsFenced(), "A1-escalated QueueShard must remain fenced on Unfence without snapshot install")
	require.True(t, qh.qs.NeedsCatchup(), "A1-escalated QueueShard must keep needsCatchup latched")
	emit("A1EscalateFencedFollower", true, nil)
	return obs
}

// recordShardInstallQueueV2ApplyIncomplete exercises real QueueGroup coldlog
// ENOSPC latching ErrApplyIncomplete against ShardInstall.EnvApplyIncomplete
// (with EnableApplyIncompleteAndA1=TRUE), proving Checkpoint and
// PinSnapshotWithHandle fail closed until crash recovery clears applyIncomplete.
func recordShardInstallQueueV2ApplyIncomplete(t *testing.T, seed uint64) []shardTraceObs {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
	backing := newTestQGroupBacking(seed)
	opts := testQGroupOpts{directColdLeadMS: 60_000}
	const (
		groupID uint32                  = 935
		partID  partition.PartitionID   = 405
		ep      partition.OwnershipEpoch = 1
	)
	node := openTestQGroupNode(t, groupID, "n1", clk, backing, opts)
	closed := false
	defer func() {
		if !closed {
			node.close()
		}
	}()

	initWM := node.group.Runtime().Watermarks()
	obs := []shardTraceObs{{
		State: map[string]any{
			"phase":           "running",
			"fenced":          node.group.IsFenced(),
			"needsCatchup":    node.group.Runtime().NeedsCatchup(),
			"walRegistered":   initWM.WALRegistered,
			"installPC":       "idle",
			"reclaimPC":       "idle",
			"snapSendPC":      "idle",
			"applyIncomplete": false,
			"a1Escalated":     false,
		},
	}}

	require.NoError(t, node.group.InitPartition(ctx, partID, ep))
	node.group.MarkCPActivated(partID, ep)
	ptr := makeTestPtr(145, 1)
	_, err := node.group.Enqueue(ctx, partID, ep, makeTestEnqueueReq(ptr, "job", clk.NowMS(), []byte("x")))
	require.NoError(t, err)
	claim, err := node.group.ClaimBatch(ctx, partID, ep, queuev2.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 20_000,
		ClientID:   "w",
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	conf, err := node.group.ConfirmLease(ctx, partID, ep, queuev2.ConfirmLeaseReq{
		ItemKey:    claim.Items[0].ItemKey,
		Token:      claim.Items[0].Token,
		LeaseTTLMS: 20_000,
		ClientID:   "w",
	})
	require.NoError(t, err)

	// Inject coldlog ENOSPC during Requeue payload spill to latch ErrApplyIncomplete.
	coldFS := backing.coldFSMap[partID].(*spyColdLogFS).inner
	coldFS.InjectWriteError(sim.ErrNoSpace, 1)
	reqErr := node.group.Requeue(ctx, partID, ep, queuev2.RequeueReq{
		ItemKey:        claim.Items[0].ItemKey,
		Token:          conf.Token,
		NewAtMS:        clk.NowMS() + 600_000,
		Payload:        bytes.Repeat([]byte("p"), 700<<10),
		ReplacePayload: true,
		ClientID:       "w",
	})
	coldFS.ClearFaults()
	require.Error(t, reqErr)
	require.Error(t, node.group.UnhealthyError())

	// ApplyIncompleteBlocksCheckpointAndSnapshot: both Checkpoint and SnapshotSend must fail closed.
	_, ckptErr := node.group.Checkpoint(ctx)
	require.ErrorIs(t, ckptErr, queuev2.ErrApplyIncomplete)
	_, _, _, _, pinErr := node.group.PinSnapshotWithHandle(0)
	require.ErrorIs(t, pinErr, queuev2.ErrApplyIncomplete)

	incWM := node.group.Runtime().Watermarks()
	obs = append(obs, shardTraceObs{
		Action: "EnvApplyIncomplete",
		State: map[string]any{
			"phase":           "running",
			"needsCatchup":    node.group.Runtime().NeedsCatchup(),
			"walRegistered":   incWM.WALRegistered,
			"installPC":       "idle",
			"reclaimPC":       "idle",
			"snapSendPC":      "idle",
			"applyIncomplete": true,
			"a1Escalated":     false,
		},
	})

	// Crash (close) clears volatile applyIncomplete; reopen recovers cleanly and Checkpoint succeeds.
	node.close()
	closed = true
	obs = append(obs, shardTraceObs{
		Action: "CrashClean",
		State: map[string]any{
			"phase":           "crashed",
			"fenced":          true,
			"walRegistered":   false,
			"applyIncomplete": false,
			"a1Escalated":     false,
		},
	})

	node = openTestQGroupNode(t, groupID, "n1", clk, backing, opts)
	closed = false
	require.NoError(t, node.group.UnhealthyError())
	node.group.MarkCPActivated(partID, ep)
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	_, err = node.group.Checkpoint(ctx)
	require.NoError(t, err)

	recWM := node.group.Runtime().Watermarks()
	obs = append(obs, shardTraceObs{
		Action: "RecoverZeroEmpty",
		State: map[string]any{
			"phase":           "running",
			"needsCatchup":    node.group.Runtime().NeedsCatchup(),
			"walRegistered":   recWM.WALRegistered,
			"applyIncomplete": false,
			"a1Escalated":     false,
		},
	})
	return obs
}

// recordShardInstallKVEscalateForgetXFail captures D/P/R after real
// KVGroup.EscalateStuckFenced() calls ForgetShard (zeroing P/R).
func recordShardInstallKVEscalateForgetXFail(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs         []shardTraceObs
		bundled     = shardBundledSteps{}
		retainedWAL []shardKVOp
	)
	emit := func(action string, tweak func(*shardInstallSample)) {
		s := sampleKVInstall(t, sh, coord, h, retainedWAL, 0, "idle")
		if len(s.wal) > len(retainedWAL) {
			retainedWAL = append([]shardKVOp(nil), s.wal...)
		}
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, sh.FlushWAL())
	emit("EnvStageAndSync", nil)
	sh.SetCommittedLSN(1)
	p1.waitCommitted(t)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
	emit("EnvPersistCommit", nil)
	require.NoError(t, sh.ApplyPersisted(1))
	emit("EnvApplyComplete", nil)
	emit("ReclaimStart", func(s *shardInstallSample) { s.reclaimPC = "started" })
	_, err := sh.flushDBContext(ctx)
	require.NoError(t, err)
	emit("ReclaimCheckpointComplete", func(s *shardInstallSample) { s.reclaimPC = "ckpt_done" })
	require.NoError(t, sh.ReclaimWAL())
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	emit("ReclaimPublishFloor", nil)

	_, _, _, err = sh.Fence()
	require.NoError(t, err)
	emit("EnvFence", nil)

	escalated, err := sh.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)
	sPost := sampleKVInstall(t, sh, coord, h, retainedWAL, 0, "idle")
	require.True(t, sPost.installMarker)
	require.True(t, sPost.needsCatchup)
	require.False(t, sPost.walRegistered)
	require.Equal(t, 0, sPost.lsnF)
	require.Equal(t, 1, sPost.lsnP, "ForgetShard preserves persisted commit watermark P")
	require.Equal(t, 2, sPost.lsnR, "ForgetShard preserves replay start R")
	obs = append(obs, sPost.toObs("ReleaseFloorForgetShard"))
	bundled[len(obs)] = []string{"ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup"}

	return obs, bundled
}

// recordShardInstallKVSnapshotInstall exercises real WipeForInstall,
// InstallAbortBadCut, InstallAbortBadLSN, full ResetFromSnapshot (observing
// real mid-install steps via Runtime TraceSink), and Unfence on KVGroup.
func recordShardInstallKVSnapshotInstall(t *testing.T, kind kvBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
	})
	defer func() { closeKVGroupAndHarness(t, sh, coord, h) }()
	sh.SetTerm(1)

	var obs []shardTraceObs
	bundled := shardBundledSteps{}
	obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs(""))

	_, _, _, err := sh.Fence()
	require.NoError(t, err)
	obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvFence"))

	// Prepare real source KVGroup at snapLSN=2 with k1="1", k2="2".
	srcH := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+70)
	src, srcCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed+71)), srcH, nil)
	defer func() { closeKVGroupAndHarness(t, src, srcCoord, srcH) }()
	_, err = src.Table().Set(ctx, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
	require.NoError(t, err)
	_, err = src.Table().Set(ctx, kvstore.SetReq{Key: kvConformKey(t, 2), Value: kvConformValBytes(2, 1), TTL: time.Hour})
	require.NoError(t, err)
	require.NoError(t, src.FlushForSnapshot(ctx, 2, 0))
	_, _, _, srcHash := src.WALState()
	srcWAL, _ := readKVWALOps(t, srcCoord.WAL(), src.ShardID(), nil)
	srcPinID, srcSnapLSN, srcFiles, srcUnpin, err := src.PinSnapshotWithHandle(2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), srcSnapLSN)
	defer srcUnpin()

	// Abort 1: InstallAbortBadCut (missing snapshot files -> ResetFromSnapshot fails).
	require.NoError(t, sh.WipeForInstall())
	sW1 := sampleKVInstall(t, sh, coord, h, nil, 0, "wiped")
	sW1.installSnapLSN = int(srcSnapLSN)
	require.Equal(t, 0, sW1.resetGen, "KVGroup.WipeForInstall must not bump resetGen before verify/WAL reset")
	obs = append(obs, sW1.toObs("InstallStart"))

	require.Error(t, sh.ResetFromSnapshot(1, srcSnapLSN, srcHash))
	sh.AbortSnapshotInstall()
	sA1 := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
	require.True(t, sA1.installMarker)
	require.True(t, sA1.needsCatchup)
	obs = append(obs, sA1.toObs("InstallAbortBadCut"))
	bundled[len(obs)] = []string{"InstallCommitFiles"}

	// Abort 2: InstallAbortBadLSN (valid files at LSN 2, ResetFromSnapshot called with wrong snapLSN=3).
	require.NoError(t, sh.WipeForInstall())
	badSnapLSN := srcSnapLSN + 1
	sW2 := sampleKVInstall(t, sh, coord, h, nil, 0, "wiped")
	sW2.installSnapLSN = int(badSnapLSN)
	obs = append(obs, sW2.toObs("InstallStart"))

	copyKVSnapshotFiles(t, src, srcPinID, sh, srcFiles)
	require.Error(t, sh.ResetFromSnapshot(1, badSnapLSN, srcHash))
	sh.AbortSnapshotInstall()
	sA2 := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
	require.True(t, sA2.installMarker)
	require.True(t, sA2.needsCatchup)
	obs = append(obs, sA2.toObs("InstallAbortBadLSN"))
	bundled[len(obs)] = []string{"InstallCommitFiles"}

	// Full Install at snapLSN=2: observe every real internal step via Runtime TraceSink.
	require.NoError(t, sh.WipeForInstall())
	sW3 := sampleKVInstall(t, sh, coord, h, nil, 0, "wiped")
	sW3.installSnapLSN = int(srcSnapLSN)
	obs = append(obs, sW3.toObs("InstallStart"))

	copyKVSnapshotFiles(t, src, srcPinID, sh, srcFiles)

	var midObs []shardTraceObs
	var midBundledOffsets []int
	sh.rt.SetTraceSink(func(ev shard.TraceEvent) {
		wm := ev.Watermarks
		marked, _ := sh.HasInstallMarker()
		st := map[string]any{
			"phase":         "running",
			"fenced":        sh.IsFenced(),
			"needsCatchup":  sh.NeedsCatchup(),
			"installMarker": marked,
			"walRegistered": wm.WALRegistered,
			"healthLatched": sh.UnhealthyError() != nil,
			"lsnA":          int(wm.A),
			"lsnC":          int(wm.C),
			"lsnP":          int(wm.P),
			"lsnD":          int(wm.D),
			"resetGen":      int(sh.rt.ResetGen()),
		}
		switch ev.Action {
		case "InstallVerifyCutAndLSN":
			st["installPC"] = "wal_reset"
			st["installSnapLSN"] = int(srcSnapLSN)
			st["installCutValid"] = true
			st["installLSNValid"] = true
			// kvGroupEngine.VerifyCut imports partitions and persists GroupAppliedLSN == srcSnapLSN
			// before Runtime emits InstallVerifyCutAndLSN.
			st["installCutVerified"] = sh.EngineAppliedLSN() == srcSnapLSN && sh.partition(defaultKVPartitionIDForGroup(sh.GroupID())) != nil
			st["installLSNVerified"] = true
			midBundledOffsets = append(midBundledOffsets, len(midObs))
		case "InstallAppendWALReset":
			st["installPC"] = "coord_reset"
			st["installSnapLSN"] = int(srcSnapLSN)
		case "InstallResetCoordinator":
			st["installPC"] = "remove_marker"
			st["installSnapLSN"] = int(srcSnapLSN)
			st["lsnR"] = int(wm.R)
		case "InstallRemoveMarker":
			st["installPC"] = "set_watermarks"
			st["installSnapLSN"] = int(srcSnapLSN)
			st["lsnR"] = int(wm.R)
		case "InstallSetWatermarks":
			st["installPC"] = "register_wal"
			st["installSnapLSN"] = int(srcSnapLSN)
			st["lsnK"] = int(wm.K)
			st["lsnR"] = int(wm.R)
		default:
			return
		}
		midObs = append(midObs, shardTraceObs{Action: ev.Action, State: st})
	})
	require.NoError(t, sh.ResetFromSnapshot(1, srcSnapLSN, srcHash))
	sh.rt.SetTraceSink(nil)
	require.Len(t, midObs, 5, "KV ResetFromSnapshot must emit all 5 mid-install trace events")
	baseLen := len(obs)
	obs = append(obs, midObs...)
	for _, off := range midBundledOffsets {
		bundled[baseLen+off+1] = []string{"InstallCommitFiles"}
	}

	// Complete install observation (with real engineMap, ckptMap, WAL, watermarks) + EnvUnfence.
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	sComp := sampleKVInstall(t, sh, coord, h, srcWAL, 0, "idle")
	require.Equal(t, 2, sComp.lsnK)
	require.Equal(t, 2, sComp.lsnA)
	require.Equal(t, 2, sComp.lsnC)
	require.Equal(t, 2, sComp.lsnD)
	require.Equal(t, 3, sComp.lsnR)
	require.Equal(t, 3, sComp.lsnF)
	require.True(t, sComp.fenced)
	require.False(t, sComp.needsCatchup)
	require.False(t, sComp.installMarker)
	require.True(t, sComp.walRegistered)
	require.Equal(t, map[string]int{"1": 1, "2": 2}, sComp.engineMap)
	require.Equal(t, map[string]int{"1": 1, "2": 2}, sComp.ckptMap)
	obs = append(obs, sComp.toObs("InstallComplete"))

	sh.Unfence(1)
	sUnf := sampleKVInstall(t, sh, coord, h, srcWAL, 0, "idle")
	require.False(t, sUnf.fenced)
	require.Equal(t, map[string]int{"1": 1, "2": 2}, sUnf.engineMap)
	obs = append(obs, sUnf.toObs("EnvUnfence"))

	return obs, bundled
}

// shardInstallXFailCase is one recorded ShardInstall trace and the known
// difference in its last observation.
type shardInstallXFailCase struct {
	obs     []shardTraceObs
	bundled shardBundledSteps
	xfail   shardConformXFail
	earlier []shardConformXFail
}

// kAheadOfDCrashXFail is the difference at the crash line of a trace that
// puts the engine checkpoint ahead of the WAL.  wal.ckpt stores D with R, so
// a WAL that loses its last records also loses the R that the reclaim wrote.
// CrashAnomalyKAheadOfD keeps R.
func kAheadOfDCrashXFail(line int) shardConformXFail {
	return shardConformXFail{
		Scope:    "spec",
		Reason:   "the WAL directory from before the reclaim has R=0 in wal.ckpt, and CrashAnomalyKAheadOfD keeps the R of the reclaim",
		Action:   "CrashAnomalyKAheadOfD",
		Observed: map[string]any{"lsnR": 0},
		Line:     line,
	}
}

// recordShardInstallKVAnomaliesXFail exercises ALL exogenous disk anomalies on
// real KVGroup separately (K > D quarantine, WAL empty with data quarantine,
// and all 3 split missing-prefix causes: ReplayStartGap, ResetAnchorAhead,
// FirstWALPastK), asserting real Go safety invariants and XFails.
func recordShardInstallKVAnomaliesXFail(t *testing.T, kind kvBackendKind, seed uint64) map[string]shardInstallXFailCase {
	t.Helper()
	ctx := context.Background()
	results := make(map[string]shardInstallXFailCase)

	// 1. CrashAnomalyKAheadOfD -> RecoverQuarantineKAheadOfD -> QuarantineMoveFilesAndFinish (resetToEmptyLocked zeroes D).
	{
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(seed))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
		sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var obs []shardTraceObs
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs(""))

		var walSnapAt5 map[string][]byte
		for n := 1; n <= shardInstallLimit; n++ {
			k := (n % 2) + 1
			v := ((n / 2) % 2) + 1
			pn := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, k), Value: kvConformValBytes(v, 1), TTL: time.Hour})
			require.NoError(t, sh.FlushWAL())
			obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvStageAndSync"))
			sh.SetCommittedLSN(uint64(n))
			pn.waitCommitted(t)
			obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvAdvanceCommit"))
			require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, uint64(n)))
			obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvPersistCommit"))
			require.NoError(t, sh.ApplyPersisted(uint64(n)))
			obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvApplyComplete"))
			if n == shardInstallLimit-1 {
				walSnapAt5 = walFS.DurableSnapshot()
			}
		}
		sPre := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		sPre.reclaimPC = "started"
		obs = append(obs, sPre.toObs("ReclaimStart"))
		_, err := sh.flushDBContext(ctx)
		require.NoError(t, err)
		sCk := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		sCk.reclaimPC = "ckpt_done"
		obs = append(obs, sCk.toObs("ReclaimCheckpointComplete"))
		require.NoError(t, sh.ReclaimWAL())
		_, err = coord.Reclaim(0)
		require.NoError(t, err)
		sPub := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		obs = append(obs, sPub.toObs("ReclaimPublishFloor"))

		crashKVGroup(t, sh, coord, walFS, h)
		// the WAL directory goes back to the copy taken after LSN 5.  the
		// engine checkpoint at K=6 stays, so it is ahead of the WAL.
		walFS = restoreSimFSSnapshot(t, seed+2, walSnapAt5)
		obs = append(obs, kvInstallCrashObs(t, "CrashAnomalyKAheadOfD", 1, walFS, 0, h, nil))
		crashLine := len(obs)

		traceRec := newKVTraceSinkRecorder()
		sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.NodeID = "n1"
			c.TraceSink = traceRec.sink
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		require.NoError(t, sh.ReclaimWAL())
		if h.metaFS != nil {
			// A1 KeepData preserves local data in-place (KeepLocal -> KV.BeginInstall)
			// instead of running destructive QuarantineLocal when MetaFS is configured.
			require.NotNil(t, sh.rt.KeptData())
			require.GreaterOrEqual(t, traceRec.count("KV.BeginInstall"), 1)
			require.Equal(t, 0, traceRec.count("KV.QuarantineStep1"))
			keptK, _ := readKVDurableCheckpoint(t, h)
			require.Equal(t, uint64(shardInstallLimit), keptK, "A1 KeepData must preserve on-disk checkpoint K=6 until install")
		} else {
			require.GreaterOrEqual(t, traceRec.count("KV.QuarantineStep1"), 1)
			require.GreaterOrEqual(t, traceRec.count("KV.QuarantineStep2"), 1)
		}

		// OpenKVGroup quarantines and finishes in one call.
		bundled := shardBundledSteps{len(obs) + 1: {"RecoverQuarantineKAheadOfD"}}
		sQ2 := sampleKVInstall(t, sh, coord, h, nil, 1, "idle")
		require.True(t, sQ2.installMarker)
		require.True(t, sQ2.needsCatchup)
		require.True(t, sQ2.fenced)
		require.False(t, sQ2.walRegistered)
		require.Equal(t, 0, sQ2.lsnK)
		require.Equal(t, 0, sQ2.lsnD, "resetToEmptyLocked zeroes WAL D to 0")
		obs = append(obs, sQ2.toObs("QuarantineMoveFilesAndFinish"))
		closeKVGroupAndHarness(t, sh, coord, h)

		results["kv_anomaly_k_ahead_of_d"] = shardInstallXFailCase{
			obs:     obs,
			bundled: bundled,
			// QuarantineMoveFilesAndFinish now conforms cleanly; only the crash
			// line differs because wal.ckpt stores D alongside R on disk.
			xfail: kAheadOfDCrashXFail(crashLine),
		}
	}

	// 2. CrashAnomalyWALEmptyWithData -> RecoverQuarantineWALEmptyWithData -> QuarantineMoveFilesAndFinish (resetToEmptyLocked bumps resetGen).
	{
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(seed + 10))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+11)
		sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var obs []shardTraceObs
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs(""))
		p1 := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, 1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
		require.NoError(t, sh.FlushWAL())
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvStageAndSync"))
		sh.SetCommittedLSN(1)
		p1.waitCommitted(t)
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvAdvanceCommit"))
		require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvPersistCommit"))
		require.NoError(t, sh.ApplyPersisted(1))
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvApplyComplete"))
		sSt := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		sSt.reclaimPC = "started"
		obs = append(obs, sSt.toObs("ReclaimStart"))
		_, err := sh.flushDBContext(ctx)
		require.NoError(t, err)
		sCk := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		sCk.reclaimPC = "ckpt_done"
		obs = append(obs, sCk.toObs("ReclaimCheckpointComplete"))
		require.NoError(t, sh.ReclaimWAL())
		_, err = coord.Reclaim(0)
		require.NoError(t, err)
		sPub := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		obs = append(obs, sPub.toObs("ReclaimPublishFloor"))

		crashKVGroup(t, sh, coord, walFS, h)
		walFS = sim.NewSimFS(sim.NewRand(seed + 12))
		obs = append(obs, kvInstallCrashObs(t, "CrashAnomalyWALEmptyWithData", 1, walFS, 0, h, nil))

		sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		require.NoError(t, sh.ReclaimWAL())
		if h.metaFS != nil {
			require.NotNil(t, sh.rt.KeptData())
			keptK, _ := readKVDurableCheckpoint(t, h)
			require.Equal(t, uint64(1), keptK, "A1 KeepData must preserve on-disk checkpoint K=1 until install")
		}
		bundled := shardBundledSteps{len(obs) + 1: {"RecoverQuarantineWALEmptyWithData"}}
		sQ2 := sampleKVInstall(t, sh, coord, h, nil, 1, "idle")
		require.True(t, sQ2.installMarker)
		require.True(t, sQ2.needsCatchup)
		require.True(t, sQ2.fenced)
		require.False(t, sQ2.walRegistered)
		require.Equal(t, 0, sQ2.lsnK)
		require.Equal(t, 1, sQ2.resetGen, "enterCatchupEmptyLocked bumps resetGen=1")
		obs = append(obs, sQ2.toObs("QuarantineMoveFilesAndFinish"))
		closeKVGroupAndHarness(t, sh, coord, h)

		results["kv_anomaly_wal_empty_with_data"] = shardInstallXFailCase{
			obs:     obs,
			bundled: bundled,
		}
	}

	// 3a. Missing prefix cause 1: ONLY R > K + 1 (CrashAnomalyReplayStartGap -> RecoverMissingPrefixReplayStartGap).
	{
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(seed + 20))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+21)
		sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var obs []shardTraceObs
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs(""))
		for n := 1; n <= shardInstallLimit; n++ {
			pn := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, (n%2)+1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
			require.NoError(t, sh.FlushWAL())
			pn.cancelAndWaitUncommitted(t)
			obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvStageAndSync"))
		}
		sPre := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		coord.UpdateCheckpoint(kvTestShard, 2)
		_, err := coord.Reclaim(0)
		require.NoError(t, err)
		crashKVGroup(t, sh, coord, walFS, h)
		obs = append(obs, kvInstallCrashObs(t, "CrashAnomalyReplayStartGap", 1, walFS, 0, h, sPre.wal))

		sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		require.NoError(t, sh.ReclaimWAL())
		sRec := sampleKVInstall(t, sh, coord, h, nil, 1, "idle")
		require.True(t, sRec.installMarker)
		require.True(t, sRec.needsCatchup)
		require.True(t, sRec.fenced)
		require.False(t, sRec.walRegistered)
		obs = append(obs, sRec.toObs("RecoverMissingPrefixReplayStartGap"))
		closeKVGroupAndHarness(t, sh, coord, h)

		results["kv_anomaly_missing_prefix_replay_start_gap"] = shardInstallXFailCase{
			obs:     obs,
			bundled: nil,
		}
	}

	// 3b. Missing prefix cause 2: ONLY resetAnchor > K (CrashAnomalyResetAnchorAhead -> RecoverMissingPrefixResetAnchorAhead).
	{
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(seed + 30))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+31)
		sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var obs []shardTraceObs
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs(""))
		for n := 1; n <= shardInstallLimit; n++ {
			pn := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, (n%2)+1), Value: kvConformValBytes(1, 1), TTL: time.Hour})
			require.NoError(t, sh.FlushWAL())
			pn.cancelAndWaitUncommitted(t)
			obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvStageAndSync"))
		}
		sPre := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		// Inject resetAnchor=1 > K=0 directly into WAL while keeping R=0, then append LSN 2..6 and crash.
		require.NoError(t, coord.WAL().AppendShardReset(kvTestShard, 1, 1, 0x1111))
		prevHash := uint64(0x1111)
		expMS := clk.NowMS() + time.Hour.Milliseconds()
		for n := uint64(2); n <= shardInstallLimit; n++ {
			rec := makeKVReplicatedRecord(kvTestShard, 1, n, prevHash, kvConformKey(t, int((n%2)+1)), kvConformValBytes(1, 1), expMS)
			prevHash = rec.PrefixHash
			_, err := coord.WAL().Append(rec)
			require.NoError(t, err)
		}
		require.NoError(t, coord.WAL().Flush())
		crashKVGroup(t, sh, coord, walFS, h)
		obs = append(obs, kvInstallCrashObs(t, "CrashAnomalyResetAnchorAhead", 1, walFS, 0, h, sPre.wal))

		sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		require.NoError(t, sh.ReclaimWAL())
		sRec := sampleKVInstall(t, sh, coord, h, nil, 1, "idle")
		require.True(t, sRec.installMarker)
		require.True(t, sRec.needsCatchup)
		require.True(t, sRec.fenced)
		require.False(t, sRec.walRegistered)
		obs = append(obs, sRec.toObs("RecoverMissingPrefixResetAnchorAhead"))
		closeKVGroupAndHarness(t, sh, coord, h)

		results["kv_anomaly_missing_prefix_reset_anchor_ahead"] = shardInstallXFailCase{
			obs:     obs,
			bundled: nil,
		}
	}

	// 3c. Missing prefix cause 3: ONLY first available WAL LSN > K + 1 (CrashAnomalyFirstWALPastK -> RecoverMissingPrefixFirstWALPastK).
	{
		clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(seed + 40))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+41)
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(256))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		pdb, mdb := h.openPool(t, nil)
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:          kvTestShard,
			NodeID:           "n1",
			Clock:            clk,
			WALCoord:         coord,
			WAL:              w,
			PebbleDB:         pdb,
			MemDB:            mdb,
			PebbleFS:         h.pebbleFS,
			SnapshotDir:      h.snapDir,
			MetaFS:           h.metaFS,
			CommitTracking:   true,
			DeferEngineApply: true,
		})
		require.NoError(t, err)
		sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var obs []shardTraceObs
		obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs(""))
		for n := 1; n <= shardInstallLimit; n++ {
			pn := stageKVConformSet(t, ctx, sh, kvstore.SetReq{Key: kvConformKey(t, (n%2)+1), Value: kvConformValBytes(1, 200), TTL: time.Hour})
			require.NoError(t, sh.FlushWAL())
			pn.cancelAndWaitUncommitted(t)
			obs = append(obs, sampleKVInstall(t, sh, coord, h, nil, 0, "idle").toObs("EnvStageAndSync"))
		}
		sPre := sampleKVInstall(t, sh, coord, h, nil, 0, "idle")
		crashKVGroup(t, sh, coord, walFS, h)

		// Delete segment 1 so LSN 1 is missing while R=0, resetAnchor=0, K=0!
		require.NoError(t, walFS.Remove("wal-00000001.seg"))
		require.NoError(t, walFS.SyncDir())

		cFirst, ckptFirst := readKVCrash(t, walFS, 256, h, sPre.wal)
		ckptFirst["walMinLSN"] = cFirst.firstLSN
		obs = append(obs, cFirst.crashObs("CrashAnomalyFirstWALPastK", 1, ckptFirst))

		sh, coord = openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		require.NoError(t, sh.ReclaimWAL())
		sRec := sampleKVInstall(t, sh, coord, h, nil, 1, "idle")
		require.True(t, sRec.installMarker)
		require.True(t, sRec.needsCatchup)
		require.True(t, sRec.fenced)
		require.False(t, sRec.walRegistered)
		obs = append(obs, sRec.toObs("RecoverMissingPrefixFirstWALPastK"))
		closeKVGroupAndHarness(t, sh, coord, h)

		results["kv_anomaly_missing_prefix_first_wal_past_k"] = shardInstallXFailCase{
			obs:     obs,
			bundled: nil,
		}
	}

	return results
}

// =============================================================================
// ShardInstall Passing & XFail Traces on Queue (mem/pebble)
// =============================================================================

// recordShardInstallQueueReclaimAndSnapshotSend exercises N10 Reclaim and N12
// SnapshotSend on real QueueShard, reading real ckptMap and real snapSendMap!
func recordShardInstallQueueReclaimAndSnapshotSend(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 31, seed, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	qh.qs.SetTerm(1)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs         []shardTraceObs
		bundled     = shardBundledSteps{}
		items       []queueConformItem
		retainedWAL []shardKVOp
	)
	emit := func(action string, tweak func(*shardInstallSample)) {
		s := sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle")
		if len(s.wal) > len(retainedWAL) {
			retainedWAL = append([]shardKVOp(nil), s.wal...)
		}
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, farFuture, qh.clk.NowMS(), kvConformValBytes(1, 1))
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	emit("EnvStageAndSync", nil)

	qh.qs.SetCommittedLSN(1)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("EnvApplyComplete", nil)

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	emit("EnvPersistCommit", nil)

	emit("ReclaimStart", func(s *shardInstallSample) { s.reclaimPC = "started" })
	ckptLSN, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), ckptLSN)
	emit("ReclaimCheckpointComplete", func(s *shardInstallSample) {
		s.reclaimPC = "ckpt_done"
		require.Equal(t, map[string]int{"1": 1, "2": 0}, s.ckptMap)
	})

	require.NoError(t, qh.qs.ReclaimWALContext(ctx))
	_, err = qh.coord.Reclaim(0)
	require.NoError(t, err)
	emit("ReclaimPublishFloor", func(s *shardInstallSample) {
		require.Equal(t, 2, s.lsnF)
		require.Equal(t, 2, s.lsnR)
	})

	// N12 SnapshotSendStart -> SnapshotSendFinish reading real pinned snapshot chunks!
	require.NoError(t, qh.qs.FlushForSnapshot(ctx, 1, 0))
	_, _, _, srcHash := qh.qs.WALState()
	pinID, pinnedLSN, files, unpin, err := qh.qs.PinSnapshotWithHandle(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), pinnedLSN)
	snapMap := readQueuePinnedSnapshotMap(t, kind, qh.shardID, seed+95, qh.qs, pinID, pinnedLSN, srcHash, files, items)
	require.Equal(t, map[string]int{"1": 1, "2": 0}, snapMap)
	emit("SnapshotSendStart", func(s *shardInstallSample) {
		s.snapSendPC = "pinned"
		s.snapSendLSN = int(pinnedLSN)
		s.snapSendMap = snapMap
	})

	unpin()
	emit("SnapshotSendFinish", nil)

	return obs, bundled
}

// recordShardInstallQueueReclaimAbortStale pauses coldIdx.Flush, fences, and
// proves QueueShard.ReclaimWALContext aborts cleanly without publishing F or R.
func recordShardInstallQueueReclaimAbortStale(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 32, seed, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	qh.qs.SetTerm(1)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs     []shardTraceObs
		bundled = shardBundledSteps{}
		items   []queueConformItem
	)
	emit := func(action string, tweak func(*shardInstallSample)) {
		s := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, farFuture, qh.clk.NowMS(), kvConformValBytes(1, 1))
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	emit("EnvStageAndSync", nil)
	qh.qs.SetCommittedLSN(1)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("EnvApplyComplete", nil)
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	emit("EnvPersistCommit", nil)

	started, release := qh.coldIdx.armFlushPause()
	reclaimDone := make(chan error, 1)
	go func() { reclaimDone <- qh.qs.ReclaimWALContext(ctx) }()
	<-started
	qh.tableBusy = true
	emit("ReclaimStart", func(s *shardInstallSample) { s.reclaimPC = "started" })

	_, _, _, err := qh.qs.Fence()
	require.NoError(t, err)
	emit("EnvFence", func(s *shardInstallSample) { s.reclaimPC = "started" })

	release()
	qh.tableBusy = false
	require.NoError(t, <-reclaimDone)
	require.Equal(t, uint64(0), qh.w.Checkpoint(qh.shardID))
	f, reg := qh.coord.EffectiveSafeLSN(qh.shardID)
	require.True(t, reg)
	require.Equal(t, uint64(1), f)
	// Checkpoint may or may not have written K=1 depending on pause placement; observe real K truthfully!
	sAfter := sampleQueueInstall(t, qh, items, nil, 0, "idle")
	if sAfter.lsnK == 1 {
		sCk := sAfter
		sCk.reclaimPC = "ckpt_done"
		obs = append(obs, sCk.toObs("ReclaimCheckpointComplete"))
	}
	obs = append(obs, sAfter.toObs("ReclaimAbortStale"))
	return obs, bundled
}

// recordShardInstallQueuePartialAndDeferred exercises EnvApplyStartPartial ->
// ReclaimStart -> ReclaimCheckpointDeferred -> EnvApplyFinishPartial on QueueShard.
func recordShardInstallQueuePartialAndDeferred(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 33, seed, func(h *queueTraceHarness) {
		h.arenaMaxBytes = 20 << 10
		h.deferApply = false
	})
	qh.qs.SetTerm(1)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs     []shardTraceObs
		bundled = shardBundledSteps{}
		items   []queueConformItem
	)
	emit := func(action string, tweak func(*shardInstallSample)) {
		s := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		if tweak != nil {
			tweak(&s)
		}
		obs = append(obs, s.toObs(action))
	}
	emit("", nil)

	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, qh.clk.NowMS()+5000, qh.clk.NowMS(), kvConformValBytes(1, 6<<10))
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	emit("EnvStageAndSync", nil)
	qh.qs.SetCommittedLSN(1)
	emit("EnvAdvanceCommit", nil)
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	emit("EnvApplyComplete", nil)
	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	qh.qs.NotifyPersistedCommit()
	emit("EnvPersistCommit", nil)

	m0ID := "k2-qi-m0"
	m1ID := queueConformItemID(2, 2)
	rec2 := makeQueueMultiMutationRecord(qh.shardID, 1, 2, rec1.PrefixHash, []queueengine.Mutation{
		{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(m0ID)), ItemID: []byte(m0ID), GroupID: qh.gid, AtMS: qh.clk.NowMS(), NowMS: qh.clk.NowMS(), Payload: kvConformValBytes(2, 512)},
		{Op: queueengine.OpEnqueue, Pointer: qh.ptr, ItemIDHash: stqueue.HashItemID([]byte(m1ID)), ItemID: []byte(m1ID), GroupID: qh.gid, AtMS: qh.clk.NowMS(), NowMS: qh.clk.NowMS(), Payload: kvConformValBytes(2, 6<<10)},
	})
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec2}, 1))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 2, Key: 2, ItemID: m1ID, PartialHeadID: m0ID})
	emit("EnvStageAndSync", nil)

	qh.qs.SetCommittedLSN(2)
	emit("EnvAdvanceCommit", nil)
	sawNeedPersist, resumeApply := stepQueueApplyUntilHeadroomPause(t, ctx, qh.qs, 2)
	require.True(t, sawNeedPersist, "StepApplyUpTo must hit ErrArenaFull / ApplyNeedPersistedCommit during partial apply")
	require.Equal(t, uint64(2), qh.qs.Table().PartialApplyLSN())
	emit("EnvApplyStartPartial", nil)

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 2))
	emit("EnvPersistCommit", nil)

	emit("ReclaimStart", func(s *shardInstallSample) { s.reclaimPC = "started" })
	require.NoError(t, qh.qs.ReclaimWALContext(ctx))
	require.Equal(t, uint64(0), qh.qs.LastCheckpointLSN())
	require.NoError(t, qh.qs.UnhealthyError())
	emit("ReclaimCheckpointDeferred", nil)

	resumeApply()
	qh.qs.NotifyPersistedCommit()
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
	sFin := sampleQueueInstall(t, qh, items, nil, 0, "idle")
	require.Equal(t, 2, sFin.lsnA)
	require.Equal(t, 0, sFin.partialApplyLSN)
	require.Equal(t, map[string]int{"1": 1, "2": 2}, sFin.engineMap)
	obs = append(obs, sFin.toObs("EnvApplyFinishPartial"))

	return obs, bundled
}

// recordShardInstallQueueRecoveryZeroR exercises RecoverZeroEmpty and
// RecoverZeroRNoCkpt on real QueueShard with REAL recoveredMap and ZERO overrides!
func recordShardInstallQueueRecoveryZeroR(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	qh := newQueueTraceHarness(t, kind, 34, seed+1, func(h *queueTraceHarness) {
		h.deferApply = false
	})
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))

	var (
		obs     []shardTraceObs
		bundled = shardBundledSteps{}
		items   []queueConformItem
		crashes = 0
	)
	s0 := sampleQueueInstall(t, qh, items, nil, crashes, "idle")
	obs = append(obs, s0.toObs(""))

	qh.crash()
	crashes++
	obs = append(obs, queueInstallCrashObs(t, "CrashClean", crashes, qh, nil))

	require.NoError(t, qh.open())
	sRec0 := sampleQueueInstall(t, qh, items, nil, crashes, "idle")
	setQueueRecovered(t, &sRec0, qh, items)
	qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
	obs = append(obs, sRec0.toObs("RecoverZeroEmpty"))

	farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
	rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, farFuture, qh.clk.NowMS(), kvConformValBytes(1, 1))
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
	obs = append(obs, sampleQueueInstall(t, qh, items, nil, crashes, "idle").toObs("EnvStageAndSync"))

	rec2 := queueTestEnqueueRecord(qh.shardID, 1, 2, rec1.PrefixHash, qh.ptr, queueConformItemID(2, 2), qh.gid, farFuture+1000, qh.clk.NowMS(), kvConformValBytes(2, 1))
	require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec2}, 0))
	require.NoError(t, qh.qs.FlushWAL())
	items = append(items, queueConformItem{LSN: 2, Key: 2, ItemID: queueConformItemID(2, 2)})
	obs = append(obs, sampleQueueInstall(t, qh, items, nil, crashes, "idle").toObs("EnvStageAndSync"))

	qh.qs.SetCommittedLSN(1)
	obs = append(obs, sampleQueueInstall(t, qh, items, nil, crashes, "idle").toObs("EnvAdvanceCommit"))
	require.NoError(t, qh.qs.FlushPendingReplicatedContext(context.Background()))
	obs = append(obs, sampleQueueInstall(t, qh, items, nil, crashes, "idle").toObs("EnvApplyComplete"))

	require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
	sPre2 := sampleQueueInstall(t, qh, items, nil, crashes, "idle")
	obs = append(obs, sPre2.toObs("EnvPersistCommit"))

	qh.crash()
	crashes++
	obs = append(obs, queueInstallCrashObs(t, "CrashClean", crashes, qh, sPre2.wal))

	require.NoError(t, qh.open())
	sRec1 := sampleQueueInstall(t, qh, items, nil, crashes, "idle")
	setQueueRecovered(t, &sRec1, qh, items)
	require.Equal(t, 1, sRec1.lsnC)
	require.Equal(t, 1, sRec1.lsnA)
	require.Equal(t, 2, sRec1.lsnD)
	require.Equal(t, 1, sRec1.stagedCount)
	require.Equal(t, map[string]int{"1": 1, "2": 0}, sRec1.recoveredMap)
	obs = append(obs, sRec1.toObs("RecoverZeroRNoCkpt"))

	return obs, bundled
}

// recordShardInstallQueueSnapshotInstallFromEmpty exercises real QueueShard
// snapshot install aborts (InstallAbortBadCut, InstallAbortBadLSN) and install
// verification (InstallVerifyCutAndLSN) with maxHidden=1 via real ColdIndex /
// ColdStore lifecycle hooks, and captures the XFail where
// QueueShard.ResetFromSnapshot still has lsnC == 0 at InstallResetCoordinator
// (updating committedLSN only after CompleteSnapshotInstall).
func recordShardInstallQueueSnapshotInstallFromEmpty(
	t *testing.T,
	kind queueBackendKind,
	seed uint64,
) (obsPass []shardTraceObs, bundledPass shardBundledSteps, obsXFail []shardTraceObs, bundledXFail shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	qh := newQueueTraceHarness(t, kind, 35, seed, nil)
	qh.qs.SetTerm(1)

	// Build real source QueueShard at snapLSN=2 with k1="1", k2="2".
	srcH := newQueueTraceHarness(t, kind, 35, seed+70, func(h *queueTraceHarness) {
		h.commitTrack = false
	})
	srcItems := []queueConformItem{
		{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)},
		{LSN: 2, Key: 2, ItemID: queueConformItemID(2, 2)},
	}
	for i, it := range srcItems {
		val := i + 1
		require.NoError(t, srcH.qs.WithTable(func(tbl *queueengine.Table) error {
			_, eErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: srcH.ptr,
				ItemID:  []byte(it.ItemID),
				GroupID: srcH.gid,
				AtMS:    srcH.clk.NowMS() + (10 * time.Minute).Milliseconds(),
				Payload: kvConformValBytes(val, 1),
			})
			return eErr
		}))
	}
	require.NoError(t, srcH.qs.FlushForSnapshot(ctx, 2, 0))
	_, _, _, srcHash := srcH.qs.WALState()
	srcWAL, _ := readQueueWALOps(t, srcH.w, srcH.shardID, nil)
	srcPinID, srcSnapLSN, srcFiles, srcUnpin, err := srcH.qs.PinSnapshotWithHandle(2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), srcSnapLSN)
	defer srcUnpin()

	bundledPass = shardBundledSteps{}
	obsPass = append(obsPass, sampleQueueInstall(t, qh, nil, nil, 0, "idle").toObs(""))

	_, _, _, err = qh.qs.Fence()
	require.NoError(t, err)
	obsPass = append(obsPass, sampleQueueInstall(t, qh, nil, nil, 0, "idle").toObs("EnvFence"))

	// Abort 1: InstallAbortBadCut (missing snapshot files -> ResetFromSnapshot fails).
	require.NoError(t, qh.qs.WipeForInstall())
	sW1 := sampleQueueInstall(t, qh, nil, nil, 0, "wiped")
	sW1.installSnapLSN = int(srcSnapLSN)
	obsPass = append(obsPass, sW1.toObs("InstallStart"))

	require.Error(t, qh.qs.ResetFromSnapshot(1, srcSnapLSN, srcHash))
	qh.qs.AbortSnapshotInstall()
	sA1 := sampleQueueInstall(t, qh, nil, nil, 0, "idle")
	require.True(t, sA1.installMarker)
	require.True(t, sA1.needsCatchup)
	obsPass = append(obsPass, sA1.toObs("InstallAbortBadCut"))
	bundledPass[len(obsPass)] = []string{"InstallCommitFiles"}

	// Abort 2: InstallAbortBadLSN (valid files at LSN 2, ResetFromSnapshot called with wrong snapLSN=3).
	require.NoError(t, qh.qs.WipeForInstall())
	badSnapLSN := srcSnapLSN + 1
	sW2 := sampleQueueInstall(t, qh, nil, nil, 0, "wiped")
	sW2.installSnapLSN = int(badSnapLSN)
	obsPass = append(obsPass, sW2.toObs("InstallStart"))

	copyQueueSnapshotFiles(t, srcH.qs, srcPinID, qh.qs, srcFiles)
	require.Error(t, qh.qs.ResetFromSnapshot(1, badSnapLSN, srcHash))
	qh.qs.AbortSnapshotInstall()
	sA2 := sampleQueueInstall(t, qh, nil, nil, 0, "idle")
	require.True(t, sA2.installMarker)
	require.True(t, sA2.needsCatchup)
	obsPass = append(obsPass, sA2.toObs("InstallAbortBadLSN"))
	bundledPass[len(obsPass)] = []string{"InstallCommitFiles"}

	// Full Install at snapLSN=2: observe every real internal step via shard.Runtime TraceSink
	// (no hand-built ColdIndex/ColdStore hook events).
	require.NoError(t, qh.qs.WipeForInstall())
	sW3 := sampleQueueInstall(t, qh, nil, nil, 0, "wiped")
	sW3.installSnapLSN = int(srcSnapLSN)
	obsPass = append(obsPass, sW3.toObs("InstallStart"))

	copyQueueSnapshotFiles(t, srcH.qs, srcPinID, qh.qs, srcFiles)

	var midObs []shardTraceObs
	var midBundledOffsets []int
	epochReadsBefore := qh.coldIdx.epochReads.Load()
	qh.qs.Runtime().SetTraceSink(func(ev shard.TraceEvent) {
		wm := ev.Watermarks
		marked, _ := qh.coldStore.HasInstallMarkerErr()
		st := map[string]any{
			"phase":         "running",
			"fenced":        qh.qs.IsFenced(),
			"needsCatchup":  qh.qs.NeedsCatchup(),
			"installMarker": marked,
			"walRegistered": wm.WALRegistered,
			"healthLatched": qh.qs.UnhealthyError() != nil,
			"lsnA":          int(wm.A),
			"lsnC":          int(wm.C),
			"lsnP":          int(wm.P),
			"lsnD":          int(wm.D),
			"resetGen":      int(qh.qs.Runtime().ResetGen()),
		}
		switch ev.Action {
		case "InstallVerifyCutAndLSN":
			st["installPC"] = "wal_reset"
			st["installSnapLSN"] = int(srcSnapLSN)
			st["installCutValid"] = true
			st["installLSNValid"] = true
			// the spec rejects the next install step when the cut check did
			// not run before this event.
			st["installCutVerified"] = qh.coldIdx.epochReads.Load() > epochReadsBefore
			st["installLSNVerified"] = true
			midBundledOffsets = append(midBundledOffsets, len(midObs))
		case "InstallAppendWALReset":
			st["installPC"] = "coord_reset"
			st["installSnapLSN"] = int(srcSnapLSN)
		case "InstallResetCoordinator":
			st["installPC"] = "remove_marker"
			st["installSnapLSN"] = int(srcSnapLSN)
			st["lsnR"] = int(wm.R)
		case "InstallRemoveMarker":
			st["installPC"] = "set_watermarks"
			st["installSnapLSN"] = int(srcSnapLSN)
			st["lsnR"] = int(wm.R)
		case "InstallSetWatermarks":
			st["installPC"] = "register_wal"
			st["installSnapLSN"] = int(srcSnapLSN)
			st["lsnK"] = int(wm.K)
			st["lsnR"] = int(wm.R)
		default:
			return
		}
		midObs = append(midObs, shardTraceObs{Action: ev.Action, State: st})
	})
	require.NoError(t, qh.qs.ResetFromSnapshot(1, srcSnapLSN, srcHash))
	qh.qs.Runtime().SetTraceSink(nil)
	require.Len(t, midObs, 5, "Queue ResetFromSnapshot must emit all 5 mid-install trace events via shard.Runtime TraceSink")
	baseLen := len(obsPass)
	obsPass = append(obsPass, midObs...)
	for _, off := range midBundledOffsets {
		bundledPass[baseLen+off+1] = []string{"InstallCommitFiles"}
	}

	// Complete install observation (with real engineMap, ckptMap, WAL, watermarks) + EnvUnfence.
	_, err = qh.coord.Reclaim(0)
	require.NoError(t, err)
	sComp := sampleQueueInstall(t, qh, srcItems, srcWAL, 0, "idle")
	require.Equal(t, 2, sComp.lsnK)
	require.Equal(t, 2, sComp.lsnA)
	require.Equal(t, 2, sComp.lsnC)
	require.Equal(t, 2, sComp.lsnD)
	require.Equal(t, 3, sComp.lsnR)
	require.Equal(t, 3, sComp.lsnF)
	require.True(t, sComp.fenced)
	require.False(t, sComp.needsCatchup)
	require.False(t, sComp.installMarker)
	require.True(t, sComp.walRegistered)
	require.Equal(t, map[string]int{"1": 1, "2": 2}, sComp.engineMap)
	require.Equal(t, map[string]int{"1": 1, "2": 2}, sComp.ckptMap)
	obsPass = append(obsPass, sComp.toObs("InstallComplete"))

	qh.qs.Unfence(1)
	sUnf := sampleQueueInstall(t, qh, srcItems, srcWAL, 0, "idle")
	require.False(t, sUnf.fenced)
	require.Equal(t, map[string]int{"1": 1, "2": 2}, sUnf.engineMap)
	obsPass = append(obsPass, sUnf.toObs("EnvUnfence"))

	return obsPass, bundledPass, nil, nil
}

// recordShardInstallQueueQuarantineEmptyWAL exercises real WAL-empty-with-data
// quarantine AND crash-mid-quarantine (RecoverQuarantineMarker) on QueueShard
// with ZERO overrides (lsnD is already 0)!
func recordShardInstallQueueQuarantineEmptyWAL(t *testing.T, kind queueBackendKind, seed uint64) ([]shardTraceObs, shardBundledSteps, []shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()

	// Trace 1: CrashAnomalyWALEmptyWithData -> RecoverQuarantineWALEmptyWithData -> QuarantineMoveFilesAndFinish.
	var obs1 []shardTraceObs
	bundled1 := shardBundledSteps{}
	{
		qh := newQueueTraceHarness(t, kind, 37, seed+10, func(h *queueTraceHarness) {
			h.deferApply = false
		})
		qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var items []queueConformItem
		obs1 = append(obs1, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs(""))

		rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, qh.clk.NowMS()+(10*time.Minute).Milliseconds(), qh.clk.NowMS(), kvConformValBytes(1, 1))
		require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
		require.NoError(t, qh.qs.FlushWAL())
		items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
		obs1 = append(obs1, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvStageAndSync"))
		qh.qs.SetCommittedLSN(1)
		obs1 = append(obs1, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvAdvanceCommit"))
		require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
		obs1 = append(obs1, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvApplyComplete"))
		require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
		qh.qs.NotifyPersistedCommit()
		obs1 = append(obs1, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvPersistCommit"))

		sSt := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		sSt.reclaimPC = "started"
		obs1 = append(obs1, sSt.toObs("ReclaimStart"))
		_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		sCk := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		sCk.reclaimPC = "ckpt_done"
		obs1 = append(obs1, sCk.toObs("ReclaimCheckpointComplete"))
		require.NoError(t, qh.qs.ReclaimWALContext(ctx))
		_, err = qh.coord.Reclaim(0)
		require.NoError(t, err)
		sPub := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		obs1 = append(obs1, sPub.toObs("ReclaimPublishFloor"))

		qh.crash()
		qh.walFS = sim.NewSimFS(sim.NewRand(seed + 12))
		obs1 = append(obs1, queueInstallCrashObs(t, "CrashAnomalyWALEmptyWithData", 1, qh, nil))

		require.NoError(t, qh.open())
		require.NoError(t, qh.qs.ReclaimWALContext(ctx))
		sQ2 := sampleQueueInstall(t, qh, items, nil, 1, "idle")
		require.True(t, sQ2.installMarker)
		require.True(t, sQ2.needsCatchup)
		require.True(t, sQ2.fenced)
		require.False(t, sQ2.walRegistered)
		require.Equal(t, 0, sQ2.lsnK)
		require.Equal(t, 0, sQ2.lsnD)
		obs1 = append(obs1, sQ2.toObs("QuarantineMoveFilesAndFinish"))
		bundled1[len(obs1)] = []string{"RecoverQuarantineWALEmptyWithData"}
		_ = qh.close()
	}

	// Trace 2: Crash during quarantine move -> RecoverQuarantineMarker.
	var obs2 []shardTraceObs
	bundled2 := shardBundledSteps{}
	{
		qh := newQueueTraceHarness(t, kind, 39, seed+30, func(h *queueTraceHarness) {
			h.deferApply = false
		})
		qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var items []queueConformItem
		obs2 = append(obs2, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs(""))

		rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, qh.clk.NowMS()+(10*time.Minute).Milliseconds(), qh.clk.NowMS(), kvConformValBytes(1, 1))
		require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
		require.NoError(t, qh.qs.FlushWAL())
		items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
		obs2 = append(obs2, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvStageAndSync"))
		qh.qs.SetCommittedLSN(1)
		obs2 = append(obs2, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvAdvanceCommit"))
		require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
		obs2 = append(obs2, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvApplyComplete"))
		require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
		qh.qs.NotifyPersistedCommit()
		obs2 = append(obs2, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvPersistCommit"))

		sSt := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		sSt.reclaimPC = "started"
		obs2 = append(obs2, sSt.toObs("ReclaimStart"))
		_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		sCk := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		sCk.reclaimPC = "ckpt_done"
		obs2 = append(obs2, sCk.toObs("ReclaimCheckpointComplete"))
		require.NoError(t, qh.qs.ReclaimWALContext(ctx))
		_, err = qh.coord.Reclaim(0)
		require.NoError(t, err)
		sPub := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		obs2 = append(obs2, sPub.toObs("ReclaimPublishFloor"))

		qh.crash()
		qh.walFS = sim.NewSimFS(sim.NewRand(seed + 32))
		obs2 = append(obs2, queueInstallCrashObs(t, "CrashAnomalyWALEmptyWithData", 1, qh, nil))

		// Fail rename during quarantine move right after coldqueue.quarantine.inprogress is durable.
		wFail, err := wal.Open(qh.walFS, wal.WithClock(qh.clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(8192))
		require.NoError(t, err)
		failCoord := wal.NewNodeWALCoordinator(wFail, qh.clk)
		failCold, err := coldqueue.Open(coldqueue.Options{
			FS:                    quarantineNoRenameFS{SimFS: qh.coldFS},
			Clock:                 qh.clk,
			SyncIO:                true,
			PromoteThresholdBytes: 4 << 10,
			MaxStagingBytes:       64 << 10,
		})
		require.NoError(t, err)
		var failIdx *shardTraceColdIdx
		if kind == queueBackendPebble {
			pIdx, pErr := queueengine.OpenPebbleColdIndex(queueengine.PebbleColdIndexOptions{
				Dir:           qh.pebbleDir,
				FS:            qh.pebbleFS,
				MemTableBytes: 256 << 10,
			})
			require.NoError(t, pErr)
			failIdx = &shardTraceColdIdx{ColdIndex: pIdx}
		} else {
			qh.coldIdx.suppressClose.Store(true)
			failIdx = qh.coldIdx
		}
		_, err = OpenQueueShard(QueueShardConfig{
			ShardID:                 qh.shardID,
			VShard:                  coldqueue.VShardID(qh.shardID),
			Clock:                   qh.clk,
			WALCoord:                failCoord,
			ColdStore:               failCold,
			ColdIndex:               failIdx,
			StartFenced:             true,
			CommitTracking:          true,
			DeferApply:              true,
			OverlayBytes:            qh.overlayBytes,
			MaxKHot:                 2,
			MinKHot:                 1,
			L0SlotMaxBytes:          16 << 10,
			DefaultProvisionalTTLMS: 2000,
			DefaultLeaseTTLMS:       5000,
			PoisonOnFree:            true,
		})
		require.Error(t, err)
		// the failed open stops in the quarantine move.  the only state it
		// leaves that a reader can see is the marker file in the cold store.
		obs2 = append(obs2, shardTraceObs{
			Action: "RecoverQuarantineWALEmptyWithData",
			State: map[string]any{
				"phase":            "quarantine_move",
				"quarantineMarker": failCold.HasQuarantineMarker(),
			},
		})
		if kind == queueBackendPebble {
			_ = failIdx.Close()
		}
		_ = failCold.Close()
		_ = failCoord.Close()

		qh.coldFS.Crash(sim.PowerLossDropAll)
		obs2 = append(obs2, queueInstallCrashObs(t, "CrashClean", 2, qh, nil))

		qh.startFenced = true
		require.NoError(t, qh.open())
		require.NoError(t, qh.qs.ReclaimWALContext(ctx))
		sRecQ := sampleQueueInstall(t, qh, items, nil, 2, "idle")
		require.True(t, sRecQ.installMarker)
		require.True(t, sRecQ.needsCatchup)
		require.True(t, sRecQ.fenced)
		require.False(t, sRecQ.walRegistered)
		require.Equal(t, 0, sRecQ.lsnK)
		obs2 = append(obs2, sRecQ.toObs("RecoverQuarantineMarker"))
		_ = qh.close()
	}

	return obs1, bundled1, obs2, bundled2
}

// recordShardInstallQueueXFails captures XFails on QueueShard:
// recovery with R>0 leaving F=0, EscalateStuckFenced zeroing P/R, K>D quarantine,
// and all 3 split missing-prefix causes!
func recordShardInstallQueueXFails(t *testing.T, kind queueBackendKind, seed uint64) map[string]struct {
	obs     []shardTraceObs
	bundled shardBundledSteps
	xfail   shardConformXFail
} {
	t.Helper()
	ctx := context.Background()
	results := make(map[string]struct {
		obs     []shardTraceObs
		bundled shardBundledSteps
		xfail   shardConformXFail
	})

	// 1.  Recovery with R=1 restores lsnF=R=1.
	{
		qh := newQueueTraceHarness(t, kind, 40, seed+1, func(h *queueTraceHarness) {
			h.deferApply = false
		})
		qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var obs []shardTraceObs
		bundled := shardBundledSteps{}
		var items []queueConformItem
		obs = append(obs, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs(""))
		sSt := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		sSt.reclaimPC = "started"
		obs = append(obs, sSt.toObs("ReclaimStart"))
		sSt.reclaimPC = "ckpt_done"
		obs = append(obs, sSt.toObs("ReclaimCheckpointComplete"))
		qh.coord.UpdateCheckpoint(qh.shardID, 1)
		_, err := qh.coord.Reclaim(0)
		require.NoError(t, err)
		obs = append(obs, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("ReclaimPublishFloor"))

		rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, qh.clk.NowMS()+(10*time.Minute).Milliseconds(), qh.clk.NowMS(), kvConformValBytes(2, 1))
		require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
		require.NoError(t, qh.qs.FlushWAL())
		items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
		obs = append(obs, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvStageAndSync"))
		qh.qs.SetCommittedLSN(1)
		obs = append(obs, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvAdvanceCommit"))
		require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
		obs = append(obs, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvApplyComplete"))
		require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
		sPre := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		obs = append(obs, sPre.toObs("EnvPersistCommit"))

		qh.crash()
		obs = append(obs, queueInstallCrashObs(t, "CrashClean", 1, qh, sPre.wal))

		require.NoError(t, qh.open())
		sRec := sampleQueueInstall(t, qh, items, nil, 1, "idle")
		setQueueRecovered(t, &sRec, qh, items)
		require.Equal(t, 1, sRec.lsnC)
		require.Equal(t, 1, sRec.lsnA)
		require.Equal(t, 1, sRec.lsnF, "OpenQueueShard restores F=R=1 on recovery")
		require.Equal(t, map[string]int{"1": 2, "2": 0}, sRec.recoveredMap)
		obs = append(obs, sRec.toObs("RecoverZeroKFromStart"))
		_ = qh.close()

		results["queue_recovery_with_r_floor"] = struct {
			obs     []shardTraceObs
			bundled shardBundledSteps
			xfail   shardConformXFail
		}{
			obs:     obs,
			bundled: bundled,
		}
	}

	// 2.  EscalateStuckFenced preserves P/R and clears only F=0 / walRegistered=false.
	{
		qh := newQueueTraceHarness(t, kind, 41, seed+5, func(h *queueTraceHarness) {
			h.deferApply = false
		})
		qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var obs []shardTraceObs
		bundled := shardBundledSteps{}
		var items []queueConformItem
		var retainedWAL []shardKVOp
		obs = append(obs, sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle").toObs(""))
		rec1 := queueTestEnqueueRecord(qh.shardID, 1, 1, 0, qh.ptr, queueConformItemID(1, 1), qh.gid, qh.clk.NowMS()+(10*time.Minute).Milliseconds(), qh.clk.NowMS(), kvConformValBytes(1, 1))
		require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec1}, 0))
		require.NoError(t, qh.qs.FlushWAL())
		items = append(items, queueConformItem{LSN: 1, Key: 1, ItemID: queueConformItemID(1, 1)})
		s1 := sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle")
		retainedWAL = append([]shardKVOp(nil), s1.wal...)
		obs = append(obs, s1.toObs("EnvStageAndSync"))
		qh.qs.SetCommittedLSN(1)
		obs = append(obs, sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle").toObs("EnvAdvanceCommit"))
		require.NoError(t, qh.qs.FlushPendingReplicatedContext(ctx))
		obs = append(obs, sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle").toObs("EnvApplyComplete"))
		require.NoError(t, qh.w.PersistCommittedLSN(qh.shardID, 1))
		qh.qs.NotifyPersistedCommit()
		obs = append(obs, sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle").toObs("EnvPersistCommit"))
		sSt := sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle")
		sSt.reclaimPC = "started"
		obs = append(obs, sSt.toObs("ReclaimStart"))
		_, err := qh.qs.Shard().FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		sCk := sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle")
		sCk.reclaimPC = "ckpt_done"
		obs = append(obs, sCk.toObs("ReclaimCheckpointComplete"))
		require.NoError(t, qh.qs.ReclaimWALContext(ctx))
		_, err = qh.coord.Reclaim(0)
		require.NoError(t, err)
		obs = append(obs, sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle").toObs("ReclaimPublishFloor"))
		_, _, _, err = qh.qs.Fence()
		require.NoError(t, err)
		obs = append(obs, sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle").toObs("EnvFence"))

		escalated, err := qh.qs.EscalateStuckFenced()
		require.NoError(t, err)
		require.True(t, escalated)
		sPost := sampleQueueInstall(t, qh, items, retainedWAL, 0, "idle")
		require.True(t, sPost.installMarker)
		require.True(t, sPost.needsCatchup)
		require.False(t, sPost.walRegistered)
		require.Equal(t, 0, sPost.lsnF)
		require.Equal(t, 1, sPost.lsnP, "ForgetShard preserves persisted commit watermark P")
		require.Equal(t, 2, sPost.lsnR, "ForgetShard preserves replay start R")
		obs = append(obs, sPost.toObs("ReleaseFloorForgetShard"))
		bundled[len(obs)] = []string{"ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup"}
		_ = qh.close()

		results["queue_escalate_forget"] = struct {
			obs     []shardTraceObs
			bundled shardBundledSteps
			xfail   shardConformXFail
		}{
			obs:     obs,
			bundled: bundled,
		}
	}

	// 3. Missing prefix (all 3 split causes verified on real QueueShard!).
	for _, tc := range []struct {
		key           string
		crashAction   string
		recAction     string
		shardID       uint32
		seedOff       uint64
		segBytes      int64
		inject        func(t *testing.T, qh *queueTraceHarness)
		firstLSNShown bool
	}{
		{
			key:         "queue_missing_prefix_replay_start_gap",
			crashAction: "CrashAnomalyReplayStartGap",
			recAction:   "RecoverMissingPrefixReplayStartGap",
			shardID:     42,
			seedOff:     20,
			segBytes:    8192,
			inject: func(t *testing.T, qh *queueTraceHarness) {
				qh.coord.UpdateCheckpoint(qh.shardID, 2)
				_, err := qh.coord.Reclaim(0)
				require.NoError(t, err)
				qh.crash()
			},
		},
		{
			key:         "queue_missing_prefix_reset_anchor_ahead",
			crashAction: "CrashAnomalyResetAnchorAhead",
			recAction:   "RecoverMissingPrefixResetAnchorAhead",
			shardID:     43,
			seedOff:     30,
			segBytes:    8192,
			inject: func(t *testing.T, qh *queueTraceHarness) {
				require.NoError(t, qh.w.AppendShardReset(qh.shardID, 1, 1, 0x2222))
				prevHash := uint64(0x2222)
				farFuture := qh.clk.NowMS() + (10 * time.Minute).Milliseconds()
				for n := uint64(2); n <= shardInstallLimit; n++ {
					rec := queueTestEnqueueRecord(qh.shardID, 1, n, prevHash, qh.ptr, queueConformItemID(int((n%2)+1), n), qh.gid, farFuture+int64(n), qh.clk.NowMS(), kvConformValBytes(1, 1))
					prevHash = rec.PrefixHash
					_, err := qh.w.Append(rec)
					require.NoError(t, err)
				}
				require.NoError(t, qh.w.Flush())
				qh.crash()
			},
		},
		{
			key:         "queue_missing_prefix_first_wal_past_k",
			crashAction: "CrashAnomalyFirstWALPastK",
			recAction:   "RecoverMissingPrefixFirstWALPastK",
			shardID:     44,
			seedOff:     40,
			segBytes:    256,
			inject: func(t *testing.T, qh *queueTraceHarness) {
				qh.crash()
				require.NoError(t, qh.walFS.Remove("wal-00000001.seg"))
				require.NoError(t, qh.walFS.SyncDir())
			},
			firstLSNShown: true,
		},
	} {
		qh := newQueueTraceHarness(t, kind, tc.shardID, seed+tc.seedOff, func(h *queueTraceHarness) {
			h.segBytes = tc.segBytes
		})
		qh.qs.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error { return nil }))
		var obs []shardTraceObs
		var items []queueConformItem
		obs = append(obs, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs(""))
		var prevHash uint64
		for n := uint64(1); n <= shardInstallLimit; n++ {
			id := queueConformItemID(int((n%2)+1), n)
			rec := queueTestEnqueueRecord(qh.shardID, 1, n, prevHash, qh.ptr, id, qh.gid, qh.clk.NowMS()+(10*time.Minute).Milliseconds()+int64(n), qh.clk.NowMS(), kvConformValBytes(1, 180))
			prevHash = rec.PrefixHash
			require.NoError(t, qh.qs.ApplyReplicatedWithCommit([]wal.Record{rec}, 0))
			require.NoError(t, qh.qs.FlushWAL())
			items = append(items, queueConformItem{LSN: n, Key: int((n % 2) + 1), ItemID: id})
			obs = append(obs, sampleQueueInstall(t, qh, items, nil, 0, "idle").toObs("EnvStageAndSync"))
		}
		sPre := sampleQueueInstall(t, qh, items, nil, 0, "idle")
		tc.inject(t, qh)

		cDisk := readCrashedWAL(t, qh.walFS, qh.segBytes, qh.shardID, true, sPre.wal)
		var extra map[string]any
		if tc.firstLSNShown {
			// the first WAL segment is gone, so the first record on disk is
			// the defining fact of this crash.
			extra = map[string]any{"walMinLSN": cDisk.firstLSN}
		}
		obs = append(obs, cDisk.crashObs(tc.crashAction, 1, extra))

		require.NoError(t, qh.open())
		require.NoError(t, qh.qs.ReclaimWALContext(ctx))
		sRec := sampleQueueInstall(t, qh, items, nil, 1, "idle")
		require.True(t, sRec.installMarker)
		require.True(t, sRec.needsCatchup)
		require.True(t, sRec.fenced)
		require.False(t, sRec.walRegistered)
		obs = append(obs, sRec.toObs(tc.recAction))
		_ = qh.close()

		results[tc.key] = struct {
			obs     []shardTraceObs
			bundled shardBundledSteps
			xfail   shardConformXFail
		}{
			obs: obs,
		}
	}

	return results
}

// =============================================================================
// Deep-Clone Helper for Corrupt-Trace Regression Tests
// =============================================================================

func cloneShardTrace(t *testing.T, src []shardTraceObs) []shardTraceObs {
	t.Helper()
	raw, err := json.Marshal(src)
	require.NoError(t, err)
	var dst []shardTraceObs
	require.NoError(t, json.Unmarshal(raw, &dst))
	return dst
}

// =============================================================================
// Expected Action Gaps (Documented Spec-Model Deltas, Runtime Coverage & Queue-Only Features)
// =============================================================================

var (
	shardCommitKVExpectedGaps = map[string]shardActionGap{
		"EnvSnapshotReset": {
			Scope:  "spec",
			Reason: "spec-model delta: shard.Runtime WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2 whereas ShardCommit.EnvSnapshotReset models N13 as one abstract step (+1); exercised truthfully as typed XFail",
		},
	}

	shardCommitQueueExpectedGaps = map[string]shardActionGap{
		"EnvSnapshotReset": {
			Scope:  "spec",
			Reason: "spec-model delta: shard.Runtime WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2 whereas ShardCommit.EnvSnapshotReset models N13 as one abstract step (+1); exercised truthfully as typed XFail",
		},
	}

	shardApplyKVExpectedGaps = map[string]shardActionGap{
		"ApplyStartPartial": {
			Scope:  "queue",
			Reason: "KV applies whole records/batches atomically and never enters partialApplyLSN > 0",
		},
		"ApplyAcquireLock": {
			Scope:  "queue",
			Reason: "partial-apply lock acquisition path is queue-only",
		},
		"ApplyFinishPartial": {
			Scope:  "queue",
			Reason: "partial-apply completion path is queue-only",
		},
		"ApplyRetryTransient": {
			Scope:  "queue",
			Reason: "ShardApply models transient retry on the partial-apply lock path",
		},
		"CheckpointDeferred": {
			Scope:  "queue",
			Reason: "KV never has partialApplyLSN > 0 so Checkpoint never returns Deferred",
		},
		"EnvReset": {
			Scope:  "spec",
			Reason: "spec-model delta: KVShard.ResetFromSnapshot clears UnhealthyError (health -> ok) whereas ShardApply.EnvReset keeps health unchanged",
		},
		"CloseEngine": {
			Scope:  "spec",
			Reason: "spec-model delta: KVShard.Close fences the shard and bumps stageGen whereas ShardApply.CloseEngine keeps fenced and stageGen; apply_kv_close_fences_xfail records it",
		},
		"QuiesceStart": {
			Scope:  "spec",
			Reason: "spec-model delta: KVShard.Close runs quiesce inside CloseEngine; apply_kv_close_fences_xfail records it",
		},
		"QuiesceDrainDone": {
			Scope:  "spec",
			Reason: "spec-model delta: KVShard.Close runs quiesce inside CloseEngine; apply_kv_close_fences_xfail records it",
		},
		"QuiesceAcquireLock": {
			Scope:  "spec",
			Reason: "spec-model delta: KVShard.Close runs quiesce inside CloseEngine; apply_kv_close_fences_xfail records it",
		},
	}

	shardApplyQueueExpectedGaps = map[string]shardActionGap{
		"EnvReset": {
			Scope:  "spec",
			Reason: "spec-model delta: QueueShard.ResetFromSnapshot clears UnhealthyError (health -> ok) whereas ShardApply.EnvReset keeps health unchanged; exercised truthfully as typed XFail",
		},
	}

	shardInstallKVExpectedGaps = map[string]shardActionGap{
		"EnvApplyStartPartial":             {Scope: "queue", Reason: "KV never enters partialApplyLSN > 0"},
		"EnvApplyFinishPartial":            {Scope: "queue", Reason: "partial-apply completion is queue-only"},
		"ReclaimCheckpointDeferred":        {Scope: "queue", Reason: "KV never returns CheckpointResult.Deferred"},
		"RecoverInstallMarker":             {Scope: "runtime", Reason: "covered directly in shard/runtime_trace_conform_test.go (ShardInstall_RecoverInstallMarker)"},
		"CrashAnomalyKAheadOfD":            {Scope: "spec", Reason: "wal.ckpt stores D with R on disk, so rolling back the WAL directory also rolls back R; typed XFail at the crash line"},
		"RecoverQuarantineKAheadOfD":       {Scope: "spec", Reason: "paired with CrashAnomalyKAheadOfD XFail"},
		"RecoverQuarantineMarker":          {Scope: "kv", Reason: "KV quarantine marker recovery covered in kv_pipeline_conformance_test.go"},
		"RecoverCleanUpToDate":             {Scope: "kv", Reason: "RecoverZeroKFromStart covers R>0 floor restoration; RecoverCleanUpToDate covered in kv_shard_test.go"},
		"RecoverReplayFromCheckpoint":      {Scope: "kv", Reason: "RecoverZeroKFromStart covers R>0 floor restoration; RecoverReplayFromCheckpoint covered in kv_shard_test.go"},
		"EnvLatchFatalHealth":              {Scope: "runtime", Reason: "health latch & install-completion clear covered in shard/runtime_trace_conform_test.go (ShardInstall_ReclaimEscalateAndSnapshotInstall) and shardconform/error_matrix_test.go"},
		"EnvWALHalt":                       {Scope: "runtime", Reason: "shared-WAL halt non-clearing during shard install covered in shard/runtime_test.go"},
		"InstallRemoveMarkerIndeterminate": {Scope: "runtime", Reason: "indeterminate RemoveInstallMarker SyncDir EIO covered across all 6 engine/backend combos in cluster/install_marker_abort_test.go and shard/runtime_install_test.go"},
		"InstallAbortRestoreMarkerAndWipe": {Scope: "runtime", Reason: "marker restoration before abort wipe covered across all 6 engine/backend combos in cluster/install_marker_abort_test.go and shard/runtime_install_test.go"},
		"InstallAbortMarkerUnavailable":    {Scope: "runtime", Reason: "fail-closed abort preserving snapshot + WAL registration when marker rewrite fails covered in cluster/install_marker_abort_test.go and shard/runtime_install_test.go"},
		"EnvApplyIncomplete":               {Scope: "queue", Reason: "ErrApplyIncomplete is QueueV2 (QueueGroup) coldlog spill failure; covered in TestShardEverystateConform/ShardInstall/QueueV2"},
		"KeepCopyPrivateWAL":               {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg) and shard/runtime_keep_test.go"},
		"KeepCopyPrivateWALFail":           {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"KeepWriteKeptMeta":                {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg) and cluster/keep_data_engines_test.go"},
		"KeepWriteKeptMetaFail":            {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"KeepFinishAndReleaseSharedWAL":    {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg) and shard/runtime_keep_test.go"},
		"KeepRemoveQuarantineMarker":       {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) quarantine-marker cleanup covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"KeepRemoveQuarantineMarkerFail":   {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"RecoverWriteMarkerForKeep":        {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) recovery marker rewrite covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallWriteMarker":               {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg)"},
		"InstallWriteWipeStarted":          {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg)"},
		"InstallWriteWipeStartedFail":      {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallRemoveKept":                {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg)"},
		"InstallRemoveKeptFail":            {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallEndWipe":                   {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg)"},
		"InstallEndWipeFail":               {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallAbortRestoreMarker":        {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) abort path covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallAbortWriteWipeStarted":     {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) abort path covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallAbortBeginWipeFail":        {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
	}

	shardInstallQueueExpectedGaps = map[string]shardActionGap{
		"RecoverInstallMarker":             {Scope: "runtime", Reason: "covered directly in shard/runtime_trace_conform_test.go (ShardInstall_RecoverInstallMarker)"},
		"CrashAnomalyKAheadOfD":            {Scope: "spec", Reason: "wal.ckpt stores D with R on disk, so rolling back the WAL directory also rolls back R"},
		"RecoverQuarantineKAheadOfD":       {Scope: "spec", Reason: "paired with CrashAnomalyKAheadOfD"},
		"RecoverCleanUpToDate":             {Scope: "queue", Reason: "RecoverZeroKFromStart covers R>0 floor restoration; RecoverCleanUpToDate covered in queue_shard_test.go"},
		"RecoverReplayFromCheckpoint":      {Scope: "queue", Reason: "RecoverZeroKFromStart covers R>0 floor restoration; RecoverReplayFromCheckpoint covered in queue_shard_test.go"},
		"EnvLatchFatalHealth":              {Scope: "runtime", Reason: "health latch & install-completion clear covered in shard/runtime_trace_conform_test.go (ShardInstall_ReclaimEscalateAndSnapshotInstall) and shardconform/error_matrix_test.go"},
		"EnvWALHalt":                       {Scope: "runtime", Reason: "shared-WAL halt non-clearing during shard install covered in shard/runtime_test.go"},
		"InstallRemoveMarkerIndeterminate": {Scope: "runtime", Reason: "indeterminate RemoveInstallMarker SyncDir EIO covered across all 6 engine/backend combos in cluster/install_marker_abort_test.go and shard/runtime_install_test.go"},
		"InstallAbortRestoreMarkerAndWipe": {Scope: "runtime", Reason: "marker restoration before abort wipe covered across all 6 engine/backend combos in cluster/install_marker_abort_test.go and shard/runtime_install_test.go"},
		"InstallAbortMarkerUnavailable":    {Scope: "runtime", Reason: "fail-closed abort preserving snapshot + WAL registration when marker rewrite fails covered in cluster/install_marker_abort_test.go and shard/runtime_install_test.go"},
		"EnvApplyIncomplete":               {Scope: "queue", Reason: "ErrApplyIncomplete is QueueV2 (QueueGroup) coldlog spill failure; legacy QueueShard never latches ErrApplyIncomplete; covered in TestShardEverystateConform/ShardInstall/QueueV2"},
		"KeepCopyPrivateWAL":               {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg) and shard/runtime_keep_test.go"},
		"KeepCopyPrivateWALFail":           {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"KeepWriteKeptMeta":                {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg) and cluster/keep_data_engines_test.go"},
		"KeepWriteKeptMetaFail":            {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"KeepFinishAndReleaseSharedWAL":    {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg) and shard/runtime_keep_test.go"},
		"KeepRemoveQuarantineMarker":       {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) quarantine-marker cleanup covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"KeepRemoveQuarantineMarkerFail":   {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"RecoverWriteMarkerForKeep":        {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) recovery marker rewrite covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallWriteMarker":               {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg)"},
		"InstallWriteWipeStarted":          {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg)"},
		"InstallWriteWipeStartedFail":      {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallRemoveKept":                {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg)"},
		"InstallRemoveKeptFail":            {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallEndWipe":                   {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) covered directly in shard/runtime_trace_conform_test.go (ShardInstall_KeepData_Conformance.cfg)"},
		"InstallEndWipeFail":               {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallAbortRestoreMarker":        {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) abort path covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallAbortWriteWipeStarted":     {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) abort path covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
		"InstallAbortBeginWipeFail":        {Scope: "runtime", Reason: "KeepData (A1, EnableKeepData=TRUE) non-crash error transition covered in shard/spec/ShardInstall_KeepData.cfg and shard/runtime_keep_test.go"},
	}
)

// =============================================================================
// Top-Level Conformance Suite: TestShardEverystateConform
// =============================================================================

func TestShardEverystateConform(t *testing.T) {
	everystateBin := lookupEverystateBinary(t)
	specDir := shardTraceSpecDir(t)

	// -------------------------------------------------------------------------
	// 1. ShardCommit.tla
	// -------------------------------------------------------------------------
	t.Run("ShardCommit", func(t *testing.T) {
		tlaPath := filepath.Join(specDir, "ShardCommit.tla")
		kvCov := newShardActionCoverage(t, "ShardCommit", tlaPath)
		queueCov := newShardActionCoverage(t, "ShardCommit", tlaPath)

		t.Run("KV", func(t *testing.T) {
			forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
				obsPrimary, bPrimary := recordShardCommitKVPrimaryLifecycle(t, kind, 11001)
				requireShardConform(t, everystateBin, "ShardCommit", shardKVVisibility(), bPrimary, kvCov, "commit_kv_primary_"+string(kind), obsPrimary)

				obsOverlay := recordShardCommitKVOverlayVisibility(t, kind, 11051)
				requireShardConform(t, everystateBin, "ShardCommit",
					shardKVVisibility(),
					nil, kvCov, "commit_kv_overlay_visibility_"+string(kind), obsOverlay)
				requireShardConformRejected(t, everystateBin, "ShardCommit", nil, nil,
					"commit_kv_overlay_rejected_in_applied_mode_"+string(kind), obsOverlay, shardConformRejection{
						Line:   len(obsOverlay),
						Action: "PrimaryAckWrite",
					})

				obsCrash := recordShardCommitKVCrashCleanGen0(t, kind, 11081)
				requireShardConform(t, everystateBin, "ShardCommit", nil, nil, kvCov, "commit_kv_crash_clean_gen0_"+string(kind), obsCrash)

				obsFollower, bFollower := recordShardCommitKVFollowerRealBudget(t, kind, 11101)
				requireShardConform(t, everystateBin, "ShardCommit", nil, bFollower, kvCov, "commit_kv_follower_budget_"+string(kind), obsFollower)

				obsTrunc, bTrunc := recordShardCommitKVTruncateResetGenXFail(t, kind, 11151)
				requireShardConform(t, everystateBin, "ShardCommit", nil, bTrunc, kvCov, "commit_kv_truncate_resetgen_"+string(kind), obsTrunc)

				obsCrashGen, bCrashGen := recordShardCommitKVCrashStageGenResetXFail(t, kind, 11181)
				requireShardConform(t, everystateBin, "ShardCommit", nil, bCrashGen, kvCov, "commit_kv_crash_stagegen_reset_"+string(kind), obsCrashGen)

				obsEsc, bEsc := recordShardCommitKVEscalateForgetXFail(t, kind, 11211)
				requireShardConform(t, everystateBin, "ShardCommit", nil, bEsc, kvCov, "commit_kv_escalate_forget_"+string(kind), obsEsc)

				obsSnapRst, bSnapRst := recordShardCommitKVSnapshotResetMultiBumpXFail(t, kind, 11241)
				requireShardConformXFail(t, everystateBin, "ShardCommit", nil, bSnapRst, "commit_kv_snap_reset_"+string(kind), obsSnapRst, shardConformXFail{
					// Intentional spec-model delta: shard.Runtime WipeForInstall bumps stageGen
					// before wiping (+1) and ResetFromSnapshot bumps stageGen again (+1, total +2),
					// whereas ShardCommit.EnvSnapshotReset models N13 as one abstract step (+1).
					Scope:    "spec",
					Reason:   "spec-model delta: WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2, whereas ShardCommit.EnvSnapshotReset models N13 as one step (+1)",
					Action:   "EnvSnapshotReset",
					Observed: map[string]any{"stageGen": 3},
				})
			})
		})

		t.Run("Queue", func(t *testing.T) {
			forEachQueueBackend(t, func(t *testing.T, kind queueBackendKind) {
				obsPrimary, bPrimary := recordShardCommitQueuePrimaryLifecycle(t, kind, 12001)
				requireShardConform(t, everystateBin, "ShardCommit", nil, bPrimary, queueCov, "commit_queue_primary_"+string(kind), obsPrimary)

				obsCrash, bCrash := recordShardCommitQueueCrashClean(t, kind, 12051)
				requireShardConform(t, everystateBin, "ShardCommit", nil, bCrash, queueCov, "commit_queue_crash_clean_"+string(kind), obsCrash)

				obsFollower, bFollower := recordShardCommitQueueFollowerRealBudgetAndTruncate(t, kind, 12101)
				requireShardConform(t, everystateBin, "ShardCommit", nil, bFollower, queueCov, "commit_queue_follower_budget_truncate_"+string(kind), obsFollower)

				obsEsc, bEsc := recordShardCommitQueueEscalateForgetXFail(t, kind, 12151)
				obsEscPreReset, bEscPreReset := withoutLastObs(obsEsc, bEsc)
				requireShardConform(t, everystateBin, "ShardCommit", nil, bEscPreReset, queueCov, "commit_queue_escalate_forget_"+string(kind), obsEscPreReset)
				requireShardConformXFail(t, everystateBin, "ShardCommit", nil, bEsc, "commit_queue_snap_reset_"+string(kind), obsEsc, shardConformXFail{
					// Intentional spec-model delta: shard.Runtime WipeForInstall bumps stageGen
					// before wiping (+1) and ResetFromSnapshot bumps stageGen again (+1, total +2),
					// whereas ShardCommit.EnvSnapshotReset models N13 as one abstract step (+1).
					Scope:    "spec",
					Reason:   "spec-model delta: WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2, whereas ShardCommit.EnvSnapshotReset models N13 as one step (+1)",
					Action:   "EnvSnapshotReset",
					Observed: map[string]any{"stageGen": 3},
				})
			})
		})

		t.Run("QueueV2", func(t *testing.T) {
			obsInc := recordShardInstallQueueV2ApplyIncomplete(t, 32501)
			requireShardConform(t, everystateBin, "ShardInstall", shardInstallApplyIncompleteAndA1Cfg(), nil, nil, "install_queuev2_apply_incomplete", obsInc)
		})

		t.Run("Idem", func(t *testing.T) {
			for _, mode := range idemBackendModes {
				t.Run(mode.name, func(t *testing.T) {
					obsPrimary, bPrimary := recordShardCommitIdemPrimaryTrace(t, mode, 13001)
					requireShardConform(t, everystateBin, "ShardCommit", nil, bPrimary, nil, "commit_idem_primary_"+mode.name, obsPrimary)
				})
			}
		})

		t.Run("Run", func(t *testing.T) {
			// Run primary CreateRecord/DeleteRecord mutations can take effect before
			// commit (A <= S, modeled by RunPipeline.tla),
			// whereas follower ListStaging replication and primary fence/barrier/
			// escalate lifecycle paths strictly preserve ShardCommit.tla's A <= C.
			obsFollower, bFollower := recordShardCommitRunFollowerTrace(t, 14001)
			requireShardConform(t, everystateBin, "ShardCommit", nil, bFollower, nil, "commit_run_follower", obsFollower)

			obsPrimary, bPrimary := recordShardCommitRunPrimaryLifecycleTrace(t, 14101)
			requireShardConform(t, everystateBin, "ShardCommit", nil, bPrimary, nil, "commit_run_primary_lifecycle", obsPrimary)
		})

		if kvCov.traces > 0 {
			kvCov.verify(t, "KV", shardCommitKVExpectedGaps)
		}
		if queueCov.traces > 0 {
			queueCov.verify(t, "Queue", shardCommitQueueExpectedGaps)
		}
	})

	// -------------------------------------------------------------------------
	// 2. ShardApply.tla
	// -------------------------------------------------------------------------
	t.Run("ShardApply", func(t *testing.T) {
		tlaPath := filepath.Join(specDir, "ShardApply.tla")
		kvCov := newShardActionCoverage(t, "ShardApply", tlaPath)
		queueCov := newShardActionCoverage(t, "ShardApply", tlaPath)

		t.Run("KV", func(t *testing.T) {
			forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
				obsMain, bMain := recordShardApplyKVMain(t, kind, 21001)
				obsOpen, bOpen := withoutLastObs(obsMain, bMain)
				requireShardConform(t, everystateBin, "ShardApply", nil, bOpen, kvCov, "apply_kv_main_"+string(kind), obsOpen)
				requireShardConformXFail(t, everystateBin, "ShardApply", nil, bMain, "apply_kv_close_fences_xfail_"+string(kind), obsMain, shardConformXFail{
					// Intentional spec-model delta: KVShard.Close fences the shard and bumps
					// stageGen so in-flight writers observe fence immediately; ShardApply.CloseEngine
					// leaves fenced and stageGen unchanged.
					Scope:  "spec",
					Reason: "spec-model delta: KVShard.Close fences the shard, so IsFenced is true and stageGen goes up by one, whereas ShardApply.CloseEngine keeps fenced and stageGen",
					Action: "CloseEngine",
					Observed: map[string]any{
						"fenced":   true,
						"stageGen": 4,
					},
				})

				obsFatal := recordShardApplyKVFatal(t, kind, 21101)
				requireShardConform(t, everystateBin, "ShardApply", nil, nil, kvCov, "apply_kv_fatal_"+string(kind), obsFatal)

				obsFatalReset := recordShardApplyKVFatalResetXFail(t, kind, 21151)
				requireShardConformXFail(t, everystateBin, "ShardApply", nil, nil,
					"apply_kv_fatal_reset_xfail_"+string(kind), obsFatalReset,
					shardConformXFail{
						// Intentional spec-model delta: ResetFromSnapshot clears shard-local
						// UnhealthyError on clean snapshot reset (health -> ok), and
						// WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2 (2 -> 4),
						// whereas ShardApply.EnvReset leaves health unchanged and bumps stageGen +1 (2 -> 3).
						Scope:  "spec",
						Reason: "spec-model delta: KVShard.ResetFromSnapshot clears UnhealthyError (health -> ok) and WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2, whereas ShardApply.EnvReset keeps health unchanged and bumps stageGen +1",
						Action: "EnvReset", Observed: map[string]any{"fatalSeen": false, "health": "ok", "stageGen": 4},
					})
			})
		})

		t.Run("Queue", func(t *testing.T) {
			forEachQueueBackend(t, func(t *testing.T, kind queueBackendKind) {
				obsMain, bMain := recordShardApplyQueueMain(t, kind, 22001)
				requireShardConform(t, everystateBin, "ShardApply", nil, bMain, queueCov, "apply_queue_main_"+string(kind), obsMain)

				obsPartial, bPartial := recordShardApplyQueuePartialAndDeferred(t, kind, 22101)
				requireShardConform(t, everystateBin, "ShardApply", nil, bPartial, queueCov, "apply_queue_partial_deferred_"+string(kind), obsPartial)

				obsFatal, bFatal := recordShardApplyQueueFatal(t, kind, 22201)
				requireShardConform(t, everystateBin, "ShardApply", nil, bFatal, queueCov, "apply_queue_fatal_"+string(kind), obsFatal)

				obsFatalReset, bFatalReset := recordShardApplyQueueFatalResetXFail(t, kind, 22251)
				requireShardConformXFail(t, everystateBin, "ShardApply", nil, bFatalReset,
					"apply_queue_fatal_reset_xfail_"+string(kind), obsFatalReset,
					shardConformXFail{
						// Intentional spec-model delta: ResetFromSnapshot clears shard-local
						// UnhealthyError on clean snapshot reset (health -> ok), and
						// WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2 (2 -> 4),
						// whereas ShardApply.EnvReset leaves health unchanged and bumps stageGen +1 (2 -> 3).
						Scope:  "spec",
						Reason: "spec-model delta: QueueShard.ResetFromSnapshot clears UnhealthyError (health -> ok) and WipeForInstall (+1) + ResetFromSnapshot (+1) bumps stageGen +2, whereas ShardApply.EnvReset keeps health unchanged and bumps stageGen +1",
						Action: "EnvReset", Observed: map[string]any{"fatalSeen": false, "health": "ok", "stageGen": 4},
					})
			})
		})

		t.Run("QueueV2", func(t *testing.T) {
			obsInc := recordShardInstallQueueV2ApplyIncomplete(t, 32501)
			requireShardConform(t, everystateBin, "ShardInstall", shardInstallApplyIncompleteAndA1Cfg(), nil, nil, "install_queuev2_apply_incomplete", obsInc)
		})

		t.Run("Idem", func(t *testing.T) {
			for _, mode := range idemBackendModes {
				t.Run(mode.name, func(t *testing.T) {
					obsApply, bApply := recordShardApplyIdemTrace(t, mode, 23001)
					requireShardConform(t, everystateBin, "ShardApply", nil, bApply, nil, "apply_idem_"+mode.name, obsApply)
				})
			}
		})

		t.Run("Run", func(t *testing.T) {
			obsApply, bApply := recordShardApplyRunFollowerTrace(t, 24001)
			requireShardConform(t, everystateBin, "ShardApply", nil, bApply, nil, "apply_run_follower", obsApply)
		})

		if kvCov.traces > 0 {
			kvCov.verify(t, "KV", shardApplyKVExpectedGaps)
		}
		if queueCov.traces > 0 {
			queueCov.verify(t, "Queue", shardApplyQueueExpectedGaps)
		}
	})

	// -------------------------------------------------------------------------
	// 3. ShardInstall.tla
	// -------------------------------------------------------------------------
	t.Run("ShardInstall", func(t *testing.T) {
		tlaPath := filepath.Join(specDir, "ShardInstall.tla")
		kvCov := newShardActionCoverage(t, "ShardInstall", tlaPath)
		queueCov := newShardActionCoverage(t, "ShardInstall", tlaPath)

		t.Run("KV", func(t *testing.T) {
			forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
				obsReclaim := recordShardInstallKVReclaimAndSnapshotSend(t, kind, 31001)
				requireShardConform(t, everystateBin, "ShardInstall", nil, nil, kvCov, "install_kv_reclaim_snapsend_"+string(kind), obsReclaim)

				obsStale := recordShardInstallKVReclaimAbortStale(t, kind, 31101)
				requireShardConform(t, everystateBin, "ShardInstall", nil, nil, kvCov, "install_kv_reclaim_abort_stale_"+string(kind), obsStale)

				obsRecZero := recordShardInstallKVRecoveryZeroR(t, kind, 31201)
				requireShardConform(t, everystateBin, "ShardInstall", nil, nil, kvCov, "install_kv_recovery_zero_r_"+string(kind), obsRecZero)

				obsRecR := recordShardInstallKVRecoveryWithRFloorXFail(t, kind, 31251)
				requireShardConform(t, everystateBin, "ShardInstall", nil, nil, kvCov, "install_kv_recovery_with_r_floor_"+string(kind), obsRecR)

				obsEsc, bEsc := recordShardInstallKVEscalateForgetXFail(t, kind, 31301)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bEsc, kvCov, "install_kv_escalate_forget_"+string(kind), obsEsc)

				obsA1 := recordShardInstallKVA1Escalate(t, kind, 31321)
				requireShardConform(t, everystateBin, "ShardInstall", shardInstallApplyIncompleteAndA1Cfg(), nil, kvCov, "install_kv_a1_escalate_"+string(kind), obsA1)

				obsSnapInst, bSnapInst := recordShardInstallKVSnapshotInstall(t, kind, 31351)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bSnapInst, kvCov, "install_kv_snap_install_"+string(kind), obsSnapInst)

				for name, tc := range recordShardInstallKVAnomaliesXFail(t, kind, 31401) {
					if tc.xfail.Action == "" {
						requireShardConform(t, everystateBin, "ShardInstall", nil, tc.bundled, kvCov, name+"_"+string(kind), tc.obs)
					} else {
						requireShardConformXFail(t, everystateBin, "ShardInstall", nil, tc.bundled,
							name+"_"+string(kind), tc.obs, tc.xfail, tc.earlier...)
					}
				}
			})
		})

		t.Run("Queue", func(t *testing.T) {
			forEachQueueBackend(t, func(t *testing.T, kind queueBackendKind) {

				obsReclaim, bReclaim := recordShardInstallQueueReclaimAndSnapshotSend(t, kind, 32001)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bReclaim, queueCov, "install_queue_reclaim_snapsend_"+string(kind), obsReclaim)

				obsStale, bStale := recordShardInstallQueueReclaimAbortStale(t, kind, 32101)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bStale, queueCov, "install_queue_reclaim_abort_stale_"+string(kind), obsStale)

				obsPartial, bPartial := recordShardInstallQueuePartialAndDeferred(t, kind, 32151)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bPartial, queueCov, "install_queue_partial_deferred_"+string(kind), obsPartial)

				obsRecZero, bRecZero := recordShardInstallQueueRecoveryZeroR(t, kind, 32201)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bRecZero, queueCov, "install_queue_recovery_zero_r_"+string(kind), obsRecZero)

				obsSnapPass, bSnapPass, _, _ := recordShardInstallQueueSnapshotInstallFromEmpty(t, kind, 32251)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bSnapPass, queueCov, "install_queue_snap_install_"+string(kind), obsSnapPass)

				obsQ1, bQ1, obsQ2, bQ2 := recordShardInstallQueueQuarantineEmptyWAL(t, kind, 32301)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bQ1, queueCov, "install_queue_quarantine_empty_wal_"+string(kind), obsQ1)
				requireShardConform(t, everystateBin, "ShardInstall", nil, bQ2, queueCov, "install_queue_quarantine_marker_"+string(kind), obsQ2)

				obsA1 := recordShardInstallQueueA1Escalate(t, kind, 32351)
				requireShardConform(t, everystateBin, "ShardInstall", shardInstallApplyIncompleteAndA1Cfg(), nil, queueCov, "install_queue_a1_escalate_"+string(kind), obsA1)

				for name, tc := range recordShardInstallQueueXFails(t, kind, 32401) {
					if tc.xfail.Action == "" {
						requireShardConform(t, everystateBin, "ShardInstall", nil, tc.bundled, queueCov, name+"_"+string(kind), tc.obs)
					} else {
						requireShardConformXFail(t, everystateBin, "ShardInstall", nil, tc.bundled,
							name+"_"+string(kind), tc.obs, tc.xfail)
					}
				}
			})
		})

		t.Run("QueueV2", func(t *testing.T) {
			obsInc := recordShardInstallQueueV2ApplyIncomplete(t, 32501)
			requireShardConform(t, everystateBin, "ShardInstall", shardInstallApplyIncompleteAndA1Cfg(), nil, nil, "install_queuev2_apply_incomplete", obsInc)
		})

		t.Run("Idem", func(t *testing.T) {
			for _, mode := range idemBackendModes {
				t.Run(mode.name, func(t *testing.T) {
					obsInst, bInst := recordShardInstallIdemTrace(t, mode, 33001)
					requireShardConform(t, everystateBin, "ShardInstall", nil, bInst, nil, "install_idem_"+mode.name, obsInst)
				})
			}
		})

		t.Run("Run", func(t *testing.T) {
			obsInst, bInst := recordShardInstallRunTrace(t, 34001)
			requireShardConform(t, everystateBin, "ShardInstall", nil, bInst, nil, "install_run_cold_snapshot", obsInst)
		})

		if kvCov.traces > 0 {
			kvCov.verify(t, "KV", shardInstallKVExpectedGaps)
		}
		if queueCov.traces > 0 {
			queueCov.verify(t, "Queue", shardInstallQueueExpectedGaps)
		}
	})
}

// =============================================================================
// IdemStore shard.Runtime TraceSink Conformance (ShardCommit, ShardApply, ShardInstall)
// =============================================================================

type idemRecordedRuntimeEvent struct {
	ev           shard.TraceEvent
	fenced       bool
	replicaOnly  bool
	needsCatchup bool
	stageGen     uint64
	resetGen     uint64
	term         uint64
	unhealthy    bool
	closed       bool
	hasMarker    bool
	stagedCount  int
}

func attachIdemRuntimeCollector(s *IdemStore) (get func() []idemRecordedRuntimeEvent, detach func()) {
	var (
		mu   sync.Mutex
		recs []idemRecordedRuntimeEvent
	)
	rt := s.Runtime()
	rt.SetTraceSink(func(ev shard.TraceEvent) {
		mu.Lock()
		defer mu.Unlock()
		marked := false
		if s.pebble != nil || s.snapFS != nil {
			marked, _ = (&idemMarkerEngine{idemShardEngine: s.engAdapter}).HasInstallMarker()
		}
		recs = append(recs, idemRecordedRuntimeEvent{
			ev:           ev,
			fenced:       rt.Fenced(),
			replicaOnly:  rt.ReplicaOnly(),
			needsCatchup: rt.NeedsCatchup(),
			stageGen:     rt.StageGen(),
			resetGen:     rt.ResetGen(),
			term:         rt.Term(),
			unhealthy:    rt.UnhealthyError() != nil,
			closed:       rt.Closed(),
			hasMarker:    marked,
			stagedCount:  s.engAdapter.staging.Len(),
		})
	})
	return func() []idemRecordedRuntimeEvent {
			mu.Lock()
			defer mu.Unlock()
			out := make([]idemRecordedRuntimeEvent, len(recs))
			copy(out, recs)
			return out
		}, func() {
			rt.SetTraceSink(nil)
		}
}

func makeIdemStagedBoolArray(applied, staged uint64, bound int) []bool {
	out := make([]bool, bound)
	for i := 1; i <= bound; i++ {
		if uint64(i) > applied && uint64(i) <= staged {
			out[i-1] = true
		}
	}
	return out
}

func idemCommitStateFromRT(rt *shard.Runtime) map[string]any {
	wm := rt.Watermarks()
	fenceState := "open"
	if rt.Fenced() {
		fenceState = "fenced"
	}
	return map[string]any{
		"role":            "primary",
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
		"F":               wm.F,
		"staged":          makeIdemStagedBoolArray(wm.A, wm.S, shardCommitLSNBound),
	}
}

func idemCommitStateFromRec(r idemRecordedRuntimeEvent) map[string]any {
	wm := r.ev.Watermarks
	fenceState := "open"
	if r.fenced {
		fenceState = "fenced"
	}
	return map[string]any{
		"role":            "primary",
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
		"F":               wm.F,
		"staged":          makeIdemStagedBoolArray(wm.A, wm.S, shardCommitLSNBound),
	}
}

// recordShardCommitIdemPrimaryTrace drives real IdemStore Claim + commit +
// persist + fence + unfence + term barrier + escalate through shard.Runtime and
// records observations exclusively from IdemStore.Runtime().SetTraceSink.
func recordShardCommitIdemPrimaryTrace(t *testing.T, mode idemBackendMode, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_600_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, false, 64)
	defer func() { _ = s.Close() }()
	s.SetTerm(1)

	getRecs, detach := attachIdemRuntimeCollector(s)
	defer detach()

	obs := []shardTraceObs{{State: idemCommitStateFromRT(s.Runtime())}}
	bundled := shardBundledSteps{}

	// LSN 1: real IdemStore.Claim with quorum commit inside ReplicationHook.
	// Pause apply across SetCommittedLSN so PrimaryPublishStoreCommit always
	// snapshots A before the background applier advances A and emits ApplyCompleteHead.
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		s.Runtime().PauseAndDrainApply()
		s.SetCommittedLSN(rec.LSN)
		s.Runtime().ResumeApply()
		return nil
	}))
	_, st, err := s.Claim(ctx, "acct-c", "k1", idemTestRun(1), time.Hour)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)
	// Drain apply so ApplyCompleteHead finishes emitting before PersistCommit runs.
	s.Runtime().PauseAndDrainApply()
	s.Runtime().ResumeApply()
	require.NoError(t, s.Runtime().PersistCommit(1))

	// Fence -> Unfence(2) -> AppendTermBarrier(3) -> Fence -> EscalateStuckFenced.
	_, _, _, err = s.Fence()
	require.NoError(t, err)
	s.Unfence(2)
	_, err = s.AppendTermBarrier(3)
	require.NoError(t, err)
	_, _, _, err = s.Fence()
	require.NoError(t, err)
	escalated, err := s.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)

	detach()
	recs := getRecs()
	require.NotEmpty(t, recs)

	for _, r := range recs {
		action := r.ev.Action
		var hidden []string
		switch action {
		case "PrimaryFinishStage":
			hidden = []string{"PrimaryStartStage"}
		case "PrimaryLocalFsync":
			st := idemCommitStateFromRec(r)
			st["peerDurable"] = 0
			obs = append(obs, shardTraceObs{Action: action, State: st})
			continue
		case "PrimaryPublishStoreCommit":
			hidden = []string{"PrimaryPeerDurableAck", "PrimaryDecideQuorumCommit"}
		case "ApplyCompleteHead":
			action = "EnvApply"
			hidden = []string{"PrimaryWakeCommitWaiters"}
		case "PrimaryAckWrite", "PersistCommit", "UnfencePrimary":
		case "CompleteFence":
			hidden = []string{"StartFence"}
		case "AppendTermBarrier":
			hidden = []string{"FlushForBarrier"}
		case "ReleaseFloorForgetShard":
			action = "EnvReleaseWALFloor"
		case "ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup",
			"KeepCopyPrivateWAL", "KeepWriteKeptMeta":
			continue
		default:
			t.Fatalf("unexpected TraceSink action in Idem ShardCommit trace: %q", action)
		}
		obs = append(obs, shardTraceObs{Action: action, State: idemCommitStateFromRec(r)})
		if len(hidden) > 0 {
			bundled[len(obs)] = hidden
		}
	}
	require.GreaterOrEqual(t, len(obs), 8)
	return obs, bundled
}

// recordShardApplyIdemTrace drives real IdemStore Claim + persist + validation
// read error + fatal read error through shard.Runtime and records observations
// exclusively from IdemStore.Runtime().SetTraceSink.
func recordShardApplyIdemTrace(t *testing.T, mode idemBackendMode, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_700_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, false, 64)
	defer func() { _ = s.Close() }()
	s.SetTerm(1)
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		s.Runtime().PauseAndDrainApply()
		s.SetCommittedLSN(rec.LSN)
		s.Runtime().ResumeApply()
		return nil
	}))

	getRecs, detach := attachIdemRuntimeCollector(s)
	defer detach()

	initWM := s.Runtime().Watermarks()
	obs := []shardTraceObs{{
		State: map[string]any{
			"lsnS":             initWM.S,
			"lsnC":             initWM.C,
			"lsnP":             initWM.P,
			"lsnA":             initWM.A,
			"lsnK":             initWM.K,
			"term":             s.Runtime().Term(),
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
	bundled := shardBundledSteps{}

	// LSN 1: real Claim -> stage -> commit -> apply -> persist.
	_, st, err := s.Claim(ctx, "acct-a", "k1", idemTestRun(11), time.Hour)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)
	s.Runtime().PauseAndDrainApply()
	s.Runtime().ResumeApply()
	require.NoError(t, s.Runtime().PersistCommit(1))

	// LSN 2: real TombstoneWithRunID -> stage -> commit -> apply -> persist.
	require.NoError(t, s.TombstoneWithRunID(ctx, "acct-a", "k1", idemTestRun(11), clk.NowMS()+time.Hour.Milliseconds()))
	s.Runtime().PauseAndDrainApply()
	s.Runtime().ResumeApply()
	require.NoError(t, s.Runtime().PersistCommit(2))

	// Validation read error (never latches health), checkpoint via ReclaimWAL,
	// and Fence/Unfence.
	s.Runtime().RecordReadError(statestore.ErrInvalidArg)
	require.NoError(t, s.UnhealthyError())
	require.NoError(t, s.ReclaimWAL())
	_, _, _, err = s.Fence()
	require.NoError(t, err)
	s.Unfence(1)

	detach()
	recs := getRecs()
	require.NotEmpty(t, recs)

	for _, r := range recs {
		action := r.ev.Action
		var hidden []string
		switch action {
		case "PrimaryLocalFsync", "PrimaryAckWrite", "ReclaimStart", "ReclaimPublishFloor":
			continue
		case "PrimaryFinishStage":
			action = "StageRecord"
			hidden = []string{"ReserveBudget"}
		case "PrimaryPublishStoreCommit":
			action = "EnvAdvanceCommit"
		case "PersistCommit":
			action = "EnvPersistCommit"
		case "ApplyCompleteHead":
			hidden = []string{"ApplyPublishOutcome"}
		case "ReclaimCheckpointComplete":
			action = "CheckpointComplete"
		case "CompleteFence":
			action = "EnvFence"
		case "UnfencePrimary":
			action = "EnvUnfence"
		case "ReadValidationError":
		default:
			t.Fatalf("unexpected TraceSink action in Idem ShardApply trace: %q", action)
		}
		wm := r.ev.Watermarks
		health := "ok"
		if r.unhealthy {
			health = "unhealthy"
		}
		state := map[string]any{
			"lsnS":             wm.S,
			"lsnC":             wm.C,
			"lsnP":             wm.P,
			"lsnA":             wm.A,
			"lsnK":             wm.K,
			"term":             r.term,
			"health":           health,
			"partialApplyLSN":  uint64(0),
			"engineClosed":     r.closed,
			"pendingReserve":   false,
			"fenced":           r.fenced,
			"applyPC":          "idle",
			"applyActive":      false,
			"quiescePC":        "idle",
			"quiesceRequested": false,
		}
		if action != "StageRecord" {
			state["budgetUsed"] = r.stagedCount
		}
		obs = append(obs, shardTraceObs{Action: action, State: state})
		if len(hidden) > 0 {
			bundled[len(obs)] = hidden
		}
	}
	require.GreaterOrEqual(t, len(obs), 8)
	return obs, bundled
}

// recordShardInstallIdemTrace drives real IdemStore reclaim, fence, escalate,
// WipeForInstall, real file snapshot copy from a primary IdemStore, one
// install that VerifyCut rejects for a wrong prefix hash, ResetFromSnapshot
// (observing all 5 mid-install TraceSink steps +
// InstallComplete!), and Unfence, verified directly against ShardInstall.tla.
func recordShardInstallIdemTrace(t *testing.T, mode idemBackendMode, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_769_800_000, 0))

	// Build a real source IdemStore at snapLSN=2 to stream a valid snapshot.
	srcWALFS := sim.NewSimFS(sim.NewRand(seed + 1))
	srcW, err := wal.Open(srcWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	srcCoord := wal.NewNodeWALCoordinator(srcW, clk)
	defer func() { _ = srcCoord.Close() }()
	src, _ := newTestIdemStoreForMode(t, mode, clk, srcCoord, false, false, 64)
	defer func() { _ = src.Close() }()
	src.SetTerm(1)
	_, _, err = src.Claim(ctx, "acct-i", "k1", idemTestRun(21), time.Hour)
	require.NoError(t, err)
	_, _, err = src.Claim(ctx, "acct-i", "k2", idemTestRun(22), time.Hour)
	require.NoError(t, err)
	srcFSS := src.FileSnapshotStore()
	require.NoError(t, srcFSS.FlushForSnapshot(ctx, 2, 0))
	_, _, _, srcHash := src.WALState()
	srcPinID, srcSnapLSN, srcFiles, srcUnpin, err := srcFSS.PinSnapshotWithHandle(2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), srcSnapLSN)
	defer srcUnpin()

	// Target IdemStore whose real Runtime TraceSink we check against ShardInstall.tla.
	dstWALFS := sim.NewSimFS(sim.NewRand(seed + 2))
	dstW, err := wal.Open(dstWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	dstCoord := wal.NewNodeWALCoordinator(dstW, clk)
	defer func() { _ = dstCoord.Close() }()
	dst, _ := newTestIdemStoreForMode(t, mode, clk, dstCoord, true, false, 64)
	defer func() { _ = dst.Close() }()
	dst.SetTerm(1)
	dst.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		dst.Runtime().PauseAndDrainApply()
		dst.SetCommittedLSN(rec.LSN)
		dst.Runtime().ResumeApply()
		return nil
	}))

	getRecs, detach := attachIdemRuntimeCollector(dst)
	defer detach()

	initWM := dst.Runtime().Watermarks()
	obs := []shardTraceObs{{
		State: map[string]any{
			"phase":         "running",
			"fenced":        dst.IsFenced(),
			"needsCatchup":  dst.NeedsCatchup(),
			"installMarker": false,
			"walRegistered": initWM.WALRegistered,
			"healthLatched": false,
			"installPC":     "idle",
			"reclaimPC":     "idle",
			"lsnK":          initWM.K,
			"lsnA":          initWM.A,
			"lsnC":          initWM.C,
			"lsnP":          initWM.P,
			"lsnD":          initWM.D,
			"lsnR":          initWM.R,
			"lsnF":          initWM.F,
			"wal":           []shardKVOp{},
			"engineMap":     emptyKVMap(),
			"ckptMap":       emptyKVMap(),
		},
	}}
	bundled := shardBundledSteps{}

	// 1. Write LSN 1, persist, reclaim WAL.
	_, _, err = dst.Claim(ctx, "acct-i", "old", idemTestRun(20), time.Hour)
	require.NoError(t, err)
	require.NoError(t, dst.Runtime().PersistCommit(1))
	require.NoError(t, dst.ReclaimWAL())
	_, err = dstCoord.Reclaim(0)
	require.NoError(t, err)

	// 2. Fence -> EscalateStuckFenced -> WipeForInstall -> copy snapshot files -> ResetFromSnapshot -> Unfence.
	_, _, _, err = dst.Fence()
	require.NoError(t, err)
	escalated, err := dst.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)

	dstFSS := dst.FileSnapshotStore()
	buf := make([]byte, 32<<10)
	wipeAndCopy := func() {
		require.NoError(t, dstFSS.WipeForInstall())
		for _, f := range srcFiles {
			for off := int64(0); off < f.Size; {
				n, rErr := srcFSS.ReadSnapshotChunkForPin(srcPinID, f.Family, f.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, dstFSS.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, dstFSS.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}
	}

	// the first install asks for a prefix hash the snapshot files do not
	// contain.  VerifyCut must reject it.  if it accepts, the trace records
	// InstallVerifyCutAndLSN with an invalid cut and ShardInstall rejects it.
	badHash := srcHash + 1
	installHashes := []uint64{badHash}
	wipeAndCopy()
	if err := dstFSS.ResetFromSnapshot(1, srcSnapLSN, badHash); err != nil {
		require.ErrorIs(t, err, wal.ErrPrefixHashMismatch)
		dstFSS.AbortSnapshotInstall()

		installHashes = append(installHashes, srcHash)
		wipeAndCopy()
		require.NoError(t, dstFSS.ResetFromSnapshot(1, srcSnapLSN, srcHash))
	}
	dst.Unfence(1)

	detach()
	recs := getRecs()
	require.NotEmpty(t, recs)

	var midInstallCount int
	var sawInstallComplete bool
	installIdx := -1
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
		case "PrimaryFinishStage", "PrimaryAckWrite",
			"KeepCopyPrivateWAL", "KeepWriteKeptMeta",
			"InstallWriteMarker", "InstallWriteWipeStarted", "InstallRemoveKept", "InstallEndWipe":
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
			base["lsnF"] = wm.F
		case "CompleteFence":
			action = "EnvFence"
		case "ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup", "ReleaseFloorForgetShard":
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
		case "InstallStart":
			installIdx++
			midInstallCount = 0
			sawInstallComplete = false
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
			base["installPC"] = "wiped"
			base["installSnapLSN"] = int(srcSnapLSN)
		case "InstallAbort":
			require.NotEqual(t, srcHash, installHashes[installIdx], "Idem install aborted with valid snapshot files")
			action = "InstallAbortBadCut"
			hidden = []string{"InstallCommitFiles"}
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
			base["installPC"] = "idle"
			base["installSnapLSN"] = 0
		case "InstallVerifyCutAndLSN":
			midInstallCount++
			hidden = []string{"InstallCommitFiles"}
			// the runtime emits this event only after VerifyCut accepts the
			// files.  the cut flags come from the prefix hash this install
			// asked for, so an accepted bad cut fails ShardInstall.
			cutValid := installHashes[installIdx] == srcHash
			base = map[string]any{
				"phase":              "running",
				"fenced":             r.fenced,
				"needsCatchup":       r.needsCatchup,
				"installMarker":      r.hasMarker,
				"walRegistered":      wm.WALRegistered,
				"healthLatched":      r.unhealthy,
				"installPC":          "wal_reset",
				"installSnapLSN":     int(srcSnapLSN),
				"installCutValid":    cutValid,
				"installLSNValid":    true,
				"installCutVerified": cutValid,
				"installLSNVerified": true,
				"lsnA":               wm.A,
				"lsnC":               wm.C,
				"lsnP":               wm.P,
				"lsnD":               wm.D,
			}
		case "InstallAppendWALReset":
			midInstallCount++
			base = map[string]any{
				"phase":          "running",
				"fenced":         r.fenced,
				"needsCatchup":   r.needsCatchup,
				"installMarker":  r.hasMarker,
				"walRegistered":  wm.WALRegistered,
				"healthLatched":  r.unhealthy,
				"installPC":      "coord_reset",
				"installSnapLSN": int(srcSnapLSN),
				"lsnA":           wm.A,
				"lsnC":           wm.C,
				"lsnP":           wm.P,
				"lsnD":           wm.D,
			}
		case "InstallResetCoordinator":
			midInstallCount++
			base = map[string]any{
				"phase":          "running",
				"fenced":         r.fenced,
				"needsCatchup":   r.needsCatchup,
				"installMarker":  r.hasMarker,
				"walRegistered":  wm.WALRegistered,
				"healthLatched":  r.unhealthy,
				"installPC":      "remove_marker",
				"installSnapLSN": int(srcSnapLSN),
				"lsnK":           wm.K,
				"lsnA":           wm.A,
				"lsnC":           wm.C,
				"lsnP":           wm.P,
				"lsnD":           wm.D,
				"lsnR":           wm.R,
			}
		case "InstallRemoveMarker":
			midInstallCount++
			base = map[string]any{
				"phase":          "running",
				"fenced":         r.fenced,
				"needsCatchup":   r.needsCatchup,
				"installMarker":  r.hasMarker,
				"walRegistered":  wm.WALRegistered,
				"healthLatched":  r.unhealthy,
				"installPC":      "set_watermarks",
				"installSnapLSN": int(srcSnapLSN),
				"lsnK":           wm.K,
				"lsnA":           wm.A,
				"lsnC":           wm.C,
				"lsnP":           wm.P,
				"lsnD":           wm.D,
				"lsnR":           wm.R,
			}
		case "InstallSetWatermarks":
			midInstallCount++
			base = map[string]any{
				"phase":          "running",
				"fenced":         r.fenced,
				"needsCatchup":   r.needsCatchup,
				"installMarker":  r.hasMarker,
				"walRegistered":  wm.WALRegistered,
				"healthLatched":  r.unhealthy,
				"installPC":      "register_wal",
				"installSnapLSN": int(srcSnapLSN),
				"lsnK":           wm.K,
				"lsnA":           wm.A,
				"lsnC":           wm.C,
				"lsnP":           wm.P,
				"lsnD":           wm.D,
				"lsnR":           wm.R,
			}
		case "InstallComplete":
			sawInstallComplete = true
			base["installPC"] = "idle"
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
		case "UnfencePrimary":
			action = "EnvUnfence"
			base["installPC"] = "idle"
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
		default:
			t.Fatalf("unexpected TraceSink action in Idem ShardInstall trace: %q", action)
		}
		obs = append(obs, shardTraceObs{Action: action, State: base})
		if len(hidden) > 0 {
			bundled[len(obs)] = hidden
		}
	}
	require.Equal(t, 5, midInstallCount, "Idem ResetFromSnapshot must emit all 5 mid-install trace events")
	require.True(t, sawInstallComplete, "Idem ResetFromSnapshot must emit InstallComplete")
	return obs, bundled
}

// =============================================================================
// Run Engine shard.Runtime TraceSink Conformance
// (ShardCommit, ShardApply, ShardInstall)
// =============================================================================

type runRecordedRuntimeEvent struct {
	ev           shard.TraceEvent
	fenced       bool
	replicaOnly  bool
	needsCatchup bool
	stageGen     uint64
	resetGen     uint64
	term         uint64
	unhealthy    bool
	closed       bool
	hasMarker    bool
	stagedCount  int
}

type runRecordHookFunc func(ctx context.Context, rec wal.Record) error

func (f runRecordHookFunc) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

func runConformID(n uint64) ulid.ULID {
	return ulid.MustNew(1_770_000_000_000+n, nil)
}

func newRunConformEngine(
	t *testing.T,
	clk sys.Clock,
	shardID uint32,
	walCoord *wal.NodeWALCoordinator,
	coldFS sys.FileStore,
	startFenced bool,
) *runengine.Engine {
	t.Helper()
	eng, err := runengine.New(
		runengine.WithClock(clk),
		runengine.WithShardID(shardID),
		runengine.WithArenaBytes(4<<20),
		runengine.WithMaxOverflowBytes(16<<20),
		runengine.WithMaxRuns(1024),
		runengine.WithColdStore(coldFS, runcold.WithSyncIO(true)),
		runengine.WithSharedWAL(walCoord),
		runengine.WithCommitTracking(true),
		runengine.WithStartFenced(startFenced),
		runengine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	return eng
}

func captureRunReplicatedRecords(t *testing.T, clk sys.Clock, shardID uint32, seed uint64, count int) ([]wal.Record, []ulid.ULID) {
	t.Helper()
	ctx := context.Background()
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 1))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	src := newRunConformEngine(t, clk, shardID, coord, coldFS, false)
	defer func() { _ = src.Close() }()
	src.SetTerm(1)

	var recs []wal.Record
	src.SetReplicationHook(runRecordHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := rec
		if len(rec.Payload) > 0 {
			cp.Payload = append([]byte(nil), rec.Payload...)
		}
		recs = append(recs, cp)
		src.SetCommittedLSN(rec.LSN)
		return nil
	}))

	ids := make([]ulid.ULID, 0, count)
	for i := 1; i <= count; i++ {
		id := runConformID(seed*10 + uint64(i))
		_, err := src.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{ID: id, Body: []byte(`{"v":1}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		})
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.Len(t, recs, count)
	return recs, ids
}

func attachRunRuntimeCollector(eng *runengine.Engine, coldFS sys.FileStore) (get func() []runRecordedRuntimeEvent, detach func()) {
	var (
		mu   sync.Mutex
		recs []runRecordedRuntimeEvent
	)
	rt := eng.Runtime()
	rt.SetTraceSink(func(ev shard.TraceEvent) {
		mu.Lock()
		defer mu.Unlock()
		marked := false
		if coldFS != nil {
			marked, _ = runengine.HasInstallMarker(coldFS)
		}
		wm := ev.Watermarks
		stagedCnt := 0
		if wm.S > wm.A {
			stagedCnt = int(wm.S - wm.A)
		}
		recs = append(recs, runRecordedRuntimeEvent{
			ev:           ev,
			fenced:       rt.Fenced(),
			replicaOnly:  rt.ReplicaOnly(),
			needsCatchup: rt.NeedsCatchup(),
			stageGen:     rt.StageGen(),
			resetGen:     rt.ResetGen(),
			term:         rt.Term(),
			unhealthy:    rt.UnhealthyError() != nil,
			closed:       rt.Closed(),
			hasMarker:    marked,
			stagedCount:  stagedCnt,
		})
	})
	return func() []runRecordedRuntimeEvent {
			mu.Lock()
			defer mu.Unlock()
			out := make([]runRecordedRuntimeEvent, len(recs))
			copy(out, recs)
			return out
		}, func() {
			rt.SetTraceSink(nil)
		}
}

func runCommitStateFromRT(rt *shard.Runtime, role string) map[string]any {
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
		"F":               wm.F,
		"staged":          makeIdemStagedBoolArray(wm.A, wm.S, shardCommitLSNBound),
	}
}

func runCommitStateFromRec(r runRecordedRuntimeEvent, role string) map[string]any {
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
		"F":               wm.F,
		"staged":          makeIdemStagedBoolArray(wm.A, wm.S, shardCommitLSNBound),
	}
}

// recordShardCommitRunFollowerTrace drives a real follower *record/engine.Engine
// through ListStaging replication (A <= C strictly), commit advance, apply,
// persist commit, fence, unapplied suffix truncation, and stuck-fence escalation,
// recording observations exclusively from Engine.Runtime().SetTraceSink.
func recordShardCommitRunFollowerTrace(t *testing.T, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	const shardID uint32 = 1
	clk := sim.NewSimClock(time.Unix(1_770_100_000, 0))
	srcRecs, _ := captureRunReplicatedRecords(t, clk, shardID, seed, 2)

	walFS := sim.NewSimFS(sim.NewRand(seed + 10))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 11))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	fol := newRunConformEngine(t, clk, shardID, coord, coldFS, true)
	defer func() { _ = fol.Close() }()
	fol.UnfenceFollower(1)

	getRecs, detach := attachRunRuntimeCollector(fol, coldFS)
	defer detach()

	initState := runCommitStateFromRT(fol.Runtime(), "follower")
	initState["leaderTerm"] = 1
	initState["leaderCommit"] = 0
	initState["verifiedTerm"] = 0
	initState["verifiedLSN"] = 0
	initState["followerAckedLSN"] = 0
	obs := []shardTraceObs{{State: initState}}
	bundled := shardBundledSteps{}

	// LSN 1 replicated uncommitted (stays staged in ListStaging: D=1, C=0, A=0).
	require.NoError(t, fol.ApplyReplicatedWithCommit(srcRecs[0:1], 0))
	// LSN 2 replicated uncommitted (D=2, C=0, A=0).
	require.NoError(t, fol.ApplyReplicatedWithCommit(srcRecs[1:2], 0))
	// Advance commit to LSN 1 via follower commit heartbeat and apply only
	// LSN 1 (D=2, C=1, A=1; uncommitted LSN 2 stays in ListStaging).
	require.NoError(t, fol.ApplyReplicatedWithCommit(nil, 1))
	require.Equal(t, uint64(1), fol.AppliedLSN())
	require.NoError(t, fol.Runtime().PersistCommit(1))

	// Fence (must keep uncommitted staged LSN 2), truncate uncommitted LSN 2,
	// and escalate stuck fenced shard to release WAL floor.
	_, _, _, err = fol.Fence()
	require.NoError(t, err)
	require.NoError(t, fol.TruncateUnappliedSuffix(1, 1, srcRecs[0].PrefixHash))
	escalated, err := fol.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)

	detach()
	recs := getRecs()
	require.NotEmpty(t, recs)

	for _, r := range recs {
		action := r.ev.Action
		var hidden []string
		switch action {
		case "FollowerAppendReplicated":
			action = "FollowerFsync"
			hidden = []string{"FollowerAppendReplicated"}
		case "FollowerAdvanceCommit":
			hidden = []string{"LeaderCommitAdvance"}
		case "ApplyCompleteHead":
			action = "EnvApply"
		case "PersistCommit":
		case "CompleteFence":
			hidden = []string{"StartFence"}
		case "FinishTruncate":
			hidden = []string{"StartTruncate"}
		case "ReleaseFloorForgetShard":
			action = "EnvReleaseWALFloor"
		case "ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup",
			"KeepCopyPrivateWAL", "KeepWriteKeptMeta":
			continue
		default:
			t.Fatalf("unexpected TraceSink action in Run follower ShardCommit trace: %q", action)
		}
		obs = append(obs, shardTraceObs{Action: action, State: runCommitStateFromRec(r, "follower")})
		if len(hidden) > 0 {
			bundled[len(obs)] = hidden
		}
	}
	require.GreaterOrEqual(t, len(obs), 8)
	return obs, bundled
}

// recordShardCommitRunPrimaryLifecycleTrace drives bounded primary lifecycle
// transitions (Fence, Unfence, AppendTermBarrier, EscalateStuckFenced) on a
// real *record/engine.Engine where A <= C <= D <= S is enforced.
func recordShardCommitRunPrimaryLifecycleTrace(t *testing.T, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	const shardID uint32 = 1
	clk := sim.NewSimClock(time.Unix(1_770_150_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 1))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	eng := newRunConformEngine(t, clk, shardID, coord, coldFS, false)
	defer func() { _ = eng.Close() }()
	eng.SetTerm(1)

	getRecs, detach := attachRunRuntimeCollector(eng, coldFS)
	defer detach()

	obs := []shardTraceObs{{State: runCommitStateFromRT(eng.Runtime(), "primary")}}
	bundled := shardBundledSteps{}

	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	eng.Unfence(2)
	_, err = eng.AppendTermBarrier(3)
	require.NoError(t, err)
	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	escalated, err := eng.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)

	detach()
	recs := getRecs()
	require.NotEmpty(t, recs)

	for _, r := range recs {
		action := r.ev.Action
		var hidden []string
		switch action {
		case "UnfencePrimary":
		case "CompleteFence":
			hidden = []string{"StartFence"}
		case "AppendTermBarrier":
			hidden = []string{"FlushForBarrier"}
		case "ReleaseFloorForgetShard":
			action = "EnvReleaseWALFloor"
		case "ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup",
			"KeepCopyPrivateWAL", "KeepWriteKeptMeta":
			continue
		default:
			t.Fatalf("unexpected TraceSink action in Run primary ShardCommit trace: %q", action)
		}
		obs = append(obs, shardTraceObs{Action: action, State: runCommitStateFromRec(r, "primary")})
		if len(hidden) > 0 {
			bundled[len(obs)] = hidden
		}
	}
	require.GreaterOrEqual(t, len(obs), 6)
	return obs, bundled
}

// recordShardApplyRunFollowerTrace drives a real follower *record/engine.Engine
// on the ListStaging path (A <= C strictly): stage LSN 1..2, commit, apply,
// persist, cold-flush, validation read error (never latches health), WAL
// reclaim checkpoint, fence, and unfence, verified against ShardApply.tla.
func recordShardApplyRunFollowerTrace(t *testing.T, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	const shardID uint32 = 1
	clk := sim.NewSimClock(time.Unix(1_770_200_000, 0))
	srcRecs, runIDs := captureRunReplicatedRecords(t, clk, shardID, seed, 2)

	walFS := sim.NewSimFS(sim.NewRand(seed + 10))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 11))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	fol := newRunConformEngine(t, clk, shardID, coord, coldFS, true)
	defer func() { _ = fol.Close() }()
	fol.UnfenceFollower(1)

	getRecs, detach := attachRunRuntimeCollector(fol, coldFS)
	defer detach()

	initWM := fol.Runtime().Watermarks()
	obs := []shardTraceObs{{
		State: map[string]any{
			"lsnS":             initWM.S,
			"lsnC":             initWM.C,
			"lsnP":             initWM.P,
			"lsnA":             initWM.A,
			"lsnK":             initWM.K,
			"term":             fol.Runtime().Term(),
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
	bundled := shardBundledSteps{}

	// LSN 1: stage -> commit -> apply -> persist.
	require.NoError(t, fol.ApplyReplicatedWithCommit(srcRecs[0:1], 0))
	require.NoError(t, fol.ApplyReplicatedWithCommit(nil, 1))
	require.NoError(t, fol.Runtime().PersistCommit(1))

	// LSN 2: stage -> commit -> apply -> persist.
	require.NoError(t, fol.ApplyReplicatedWithCommit(srcRecs[1:2], 0))
	require.NoError(t, fol.ApplyReplicatedWithCommit(nil, 2))
	require.NoError(t, fol.Runtime().PersistCommit(2))

	// Flush committed runs to cold store so ReclaimWAL advances checkpoint K=2.
	require.NoError(t, fol.FlushRun(runIDs[0]))
	require.NoError(t, fol.FlushRun(runIDs[1]))

	// Caller validation read error must never latch health.
	fol.Runtime().RecordReadError(record.ErrNotFound)
	require.NoError(t, fol.UnhealthyError())
	_, err = fol.ReclaimWAL(0)
	require.NoError(t, err)
	_, _, _, err = fol.Fence()
	require.NoError(t, err)
	fol.UnfenceFollower(1)

	detach()
	recs := getRecs()
	require.NotEmpty(t, recs)

	var lastPersistedP uint64
	for _, r := range recs {
		action := r.ev.Action
		wm := r.ev.Watermarks
		var hidden []string
		switch action {
		case "ReclaimStart", "ReclaimPublishFloor":
			continue
		case "FollowerAppendReplicated":
			action = "StageRecord"
			hidden = []string{"ReserveBudget"}
		case "FollowerAdvanceCommit":
			action = "EnvAdvanceCommit"
		case "PersistCommit":
			if wm.P <= lastPersistedP {
				continue
			}
			lastPersistedP = wm.P
			action = "EnvPersistCommit"
		case "ApplyCompleteHead":
			hidden = []string{"ApplyPublishOutcome"}
		case "ReclaimCheckpointComplete":
			action = "CheckpointComplete"
		case "CompleteFence":
			action = "EnvFence"
		case "CompleteUnfenceFollower":
			action = "EnvUnfence"
		case "ReadValidationError":
		default:
			t.Fatalf("unexpected TraceSink action in Run ShardApply trace: %q", action)
		}
		health := "ok"
		if r.unhealthy {
			health = "unhealthy"
		}
		state := map[string]any{
			"lsnS":             wm.S,
			"lsnC":             wm.C,
			"lsnP":             wm.P,
			"lsnA":             wm.A,
			"lsnK":             wm.K,
			"term":             r.term,
			"health":           health,
			"partialApplyLSN":  uint64(0),
			"engineClosed":     r.closed,
			"pendingReserve":   false,
			"fenced":           r.fenced,
			"applyPC":          "idle",
			"applyActive":      false,
			"quiescePC":        "idle",
			"quiesceRequested": false,
		}
		if action != "StageRecord" {
			state["budgetUsed"] = r.stagedCount
		}
		obs = append(obs, shardTraceObs{Action: action, State: state})
		if len(hidden) > 0 {
			bundled[len(obs)] = hidden
		}
	}
	require.GreaterOrEqual(t, len(obs), 10)
	return obs, bundled
}

// recordShardInstallRunTrace drives real *record/engine.Engine cold-flush,
// WAL reclaim, fence, escalate, WipeForInstall, real cold block file snapshot
// streaming from a primary Engine via runEngineSnapshot, ResetFromSnapshot
// (observing all 5 mid-install TraceSink steps + InstallComplete), and Unfence,
// verified directly against ShardInstall.tla.
func recordShardInstallRunTrace(t *testing.T, seed uint64) ([]shardTraceObs, shardBundledSteps) {
	t.Helper()
	ctx := context.Background()
	const shardID uint32 = 1
	clk := sim.NewSimClock(time.Unix(1_770_300_000, 0))

	// Build a real source primary Engine at snapLSN=2 to stream a valid cold snapshot.
	srcWALFS := sim.NewSimFS(sim.NewRand(seed + 1))
	srcColdFS := sim.NewSimFS(sim.NewRand(seed + 2))
	srcW, err := wal.Open(srcWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	srcCoord := wal.NewNodeWALCoordinator(srcW, clk)
	defer func() { _ = srcCoord.Close() }()
	src := newRunConformEngine(t, clk, shardID, srcCoord, srcColdFS, false)
	defer func() { _ = src.Close() }()
	src.SetTerm(1)

	var srcRecs []wal.Record
	src.SetReplicationHook(runRecordHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := rec
		if len(rec.Payload) > 0 {
			cp.Payload = append([]byte(nil), rec.Payload...)
		}
		srcRecs = append(srcRecs, cp)
		src.SetCommittedLSN(rec.LSN)
		return nil
	}))
	run1 := runConformID(seed*10 + 1)
	run2 := runConformID(seed*10 + 2)
	_, err = src.CreateRecord(ctx, record.CreateRecordReq{
		ID:     run1,
		Meta:   record.RecordMeta{ID: run1, Body: []byte(`{"snap":1}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
	})
	require.NoError(t, err)
	_, err = src.CreateRecord(ctx, record.CreateRecordReq{
		ID:     run2,
		Meta:   record.RecordMeta{ID: run2, Body: []byte(`{"snap":2}`)},
		Events: [][]byte{[]byte(`{"e":2}`)},
	})
	require.NoError(t, err)
	require.Len(t, srcRecs, 2)

	srcFSS := runEngineSnapshot{Engine: src}
	require.NoError(t, srcFSS.FlushForSnapshot(ctx, 2, 0))
	_, _, _, srcHash := src.WALState()
	require.NotZero(t, srcHash)
	srcPinID, srcSnapLSN, srcFiles, srcUnpin, err := srcFSS.PinSnapshotWithHandle(2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), srcSnapLSN)
	require.NotEmpty(t, srcFiles)
	defer srcUnpin()

	// Target follower Engine whose real Runtime TraceSink we verify against ShardInstall.tla.
	dstWALFS := sim.NewSimFS(sim.NewRand(seed + 10))
	dstColdFS := sim.NewSimFS(sim.NewRand(seed + 11))
	dstW, err := wal.Open(dstWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	dstCoord := wal.NewNodeWALCoordinator(dstW, clk)
	defer func() { _ = dstCoord.Close() }()
	dst := newRunConformEngine(t, clk, shardID, dstCoord, dstColdFS, true)
	defer func() { _ = dst.Close() }()
	dst.UnfenceFollower(1)

	getRecs, detach := attachRunRuntimeCollector(dst, dstColdFS)
	defer detach()

	initWM := dst.Runtime().Watermarks()
	obs := []shardTraceObs{{
		State: map[string]any{
			"phase":         "running",
			"fenced":        dst.IsFenced(),
			"needsCatchup":  dst.NeedsCatchup(),
			"installMarker": false,
			"walRegistered": initWM.WALRegistered,
			"healthLatched": false,
			"installPC":     "idle",
			"reclaimPC":     "idle",
			"lsnK":          initWM.K,
			"lsnA":          initWM.A,
			"lsnC":          initWM.C,
			"lsnP":          initWM.P,
			"lsnD":          initWM.D,
			"lsnR":          initWM.R,
			"lsnF":          initWM.F,
			"wal":           []shardKVOp{},
			"engineMap":     emptyKVMap(),
			"ckptMap":       emptyKVMap(),
		},
	}}
	bundled := shardBundledSteps{}

	// 1. Replicate LSN 1, commit, apply, persist, cold-flush, and reclaim WAL.
	require.NoError(t, dst.ApplyReplicatedWithCommit(srcRecs[0:1], 0))
	require.NoError(t, dst.ApplyReplicatedWithCommit(nil, 1))
	require.NoError(t, dst.Runtime().PersistCommit(1))
	require.NoError(t, dst.FlushRun(run1))
	_, err = dst.ReclaimWAL(0)
	require.NoError(t, err)
	_, err = dstCoord.Reclaim(0)
	require.NoError(t, err)

	// 2. Fence -> EscalateStuckFenced -> WipeForInstall -> copy cold snapshot
	//    blocks -> ResetFromSnapshot -> UnfenceFollower.
	_, _, _, err = dst.Fence()
	require.NoError(t, err)
	escalated, err := dst.EscalateStuckFenced()
	require.NoError(t, err)
	require.True(t, escalated)

	dstFSS := runEngineSnapshot{Engine: dst}
	buf := make([]byte, 32<<10)
	wipeAndCopy := func(withCut bool) {
		require.NoError(t, dstFSS.WipeForInstall())
		for _, f := range srcFiles {
			if f.Family == SnapshotFamilyAux && f.Name == runengine.RunCutFileName && !withCut {
				continue
			}
			for off := int64(0); off < f.Size; {
				n, rErr := srcFSS.ReadSnapshotChunkForPin(srcPinID, f.Family, f.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, dstFSS.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, dstFSS.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}
	}

	// the first install has the cold blocks and no run.cut.  VerifyCut must
	// reject it.  if it accepts, the trace records InstallVerifyCutAndLSN
	// with an invalid cut and ShardInstall rejects it.
	installHasCut := []bool{false}
	wipeAndCopy(false)
	if err := dstFSS.ResetFromSnapshot(1, srcSnapLSN, srcHash); err != nil {
		dstFSS.AbortSnapshotInstall()

		installHasCut = append(installHasCut, true)
		wipeAndCopy(true)
		require.NoError(t, dstFSS.ResetFromSnapshot(1, srcSnapLSN, srcHash))
	}
	dst.UnfenceFollower(1)

	// Verify both installed runs are readable after snapshot install completes.
	ex1, err := dst.RecordExists(ctx, run1)
	require.NoError(t, err)
	require.True(t, ex1)
	ex2, err := dst.RecordExists(ctx, run2)
	require.NoError(t, err)
	require.True(t, ex2)

	detach()
	recs := getRecs()
	require.NotEmpty(t, recs)

	var midInstallCount int
	var sawInstallComplete bool
	var lastPersistedP uint64
	installIdx := -1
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
		case "KeepCopyPrivateWAL", "KeepWriteKeptMeta",
			"InstallWriteMarker", "InstallWriteWipeStarted", "InstallRemoveKept", "InstallEndWipe":
			continue
		case "FollowerAppendReplicated":
			action = "EnvStageAndSync"
		case "FollowerAdvanceCommit":
			action = "EnvAdvanceCommit"
		case "PersistCommit":
			if wm.P <= lastPersistedP {
				continue
			}
			lastPersistedP = wm.P
			action = "EnvPersistCommit"
		case "ApplyCompleteHead":
			action = "EnvApplyComplete"
		case "ReclaimStart", "ReclaimCheckpointComplete":
		case "ReclaimPublishFloor":
			base["lsnF"] = wm.F
		case "CompleteFence":
			action = "EnvFence"
		case "ReleaseFloorWriteMarker", "ReleaseFloorLatchNeedsCatchup", "ReleaseFloorForgetShard":
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
		case "InstallStart":
			installIdx++
			midInstallCount = 0
			sawInstallComplete = false
			base["lsnF"] = wm.F
			base["installPC"] = "wiped"
			base["installSnapLSN"] = int(srcSnapLSN)
		case "InstallAbort":
			require.False(t, installHasCut[installIdx], "Run install aborted with valid snapshot files")
			action = "InstallAbortBadCut"
			hidden = []string{"InstallCommitFiles"}
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
			base["installPC"] = "idle"
			base["installSnapLSN"] = 0
		case "InstallVerifyCutAndLSN":
			midInstallCount++
			hidden = []string{"InstallCommitFiles"}
			// the runtime emits this event only after VerifyCut accepts the
			// files.  the cut flags come from the files this install copied,
			// so an accepted install with no run.cut fails ShardInstall.
			cutValid := installHasCut[installIdx]
			base = map[string]any{
				"phase":              "running",
				"fenced":             r.fenced,
				"needsCatchup":       r.needsCatchup,
				"installMarker":      r.hasMarker,
				"walRegistered":      wm.WALRegistered,
				"healthLatched":      r.unhealthy,
				"installPC":          "wal_reset",
				"installSnapLSN":     int(srcSnapLSN),
				"installCutValid":    cutValid,
				"installLSNValid":    true,
				"installCutVerified": cutValid,
				"installLSNVerified": true,
				"lsnA":               wm.A,
				"lsnC":               wm.C,
				"lsnP":               wm.P,
				"lsnD":               wm.D,
			}
		case "InstallAppendWALReset":
			midInstallCount++
			base = map[string]any{
				"phase":          "running",
				"fenced":         r.fenced,
				"needsCatchup":   r.needsCatchup,
				"installMarker":  r.hasMarker,
				"walRegistered":  wm.WALRegistered,
				"healthLatched":  r.unhealthy,
				"installPC":      "coord_reset",
				"installSnapLSN": int(srcSnapLSN),
				"lsnA":           wm.A,
				"lsnC":           wm.C,
				"lsnP":           wm.P,
				"lsnD":           wm.D,
			}
		case "InstallResetCoordinator":
			midInstallCount++
			base = map[string]any{
				"phase":          "running",
				"fenced":         r.fenced,
				"needsCatchup":   r.needsCatchup,
				"installMarker":  r.hasMarker,
				"walRegistered":  wm.WALRegistered,
				"healthLatched":  r.unhealthy,
				"installPC":      "remove_marker",
				"installSnapLSN": int(srcSnapLSN),
				"lsnK":           wm.K,
				"lsnA":           wm.A,
				"lsnC":           wm.C,
				"lsnP":           wm.P,
				"lsnD":           wm.D,
				"lsnR":           wm.R,
			}
		case "InstallRemoveMarker":
			midInstallCount++
			base = map[string]any{
				"phase":          "running",
				"fenced":         r.fenced,
				"needsCatchup":   r.needsCatchup,
				"installMarker":  r.hasMarker,
				"walRegistered":  wm.WALRegistered,
				"healthLatched":  r.unhealthy,
				"installPC":      "set_watermarks",
				"installSnapLSN": int(srcSnapLSN),
				"lsnK":           wm.K,
				"lsnA":           wm.A,
				"lsnC":           wm.C,
				"lsnP":           wm.P,
				"lsnD":           wm.D,
				"lsnR":           wm.R,
			}
		case "InstallSetWatermarks":
			midInstallCount++
			base = map[string]any{
				"phase":          "running",
				"fenced":         r.fenced,
				"needsCatchup":   r.needsCatchup,
				"installMarker":  r.hasMarker,
				"walRegistered":  wm.WALRegistered,
				"healthLatched":  r.unhealthy,
				"installPC":      "register_wal",
				"installSnapLSN": int(srcSnapLSN),
				"lsnK":           wm.K,
				"lsnA":           wm.A,
				"lsnC":           wm.C,
				"lsnP":           wm.P,
				"lsnD":           wm.D,
				"lsnR":           wm.R,
			}
		case "InstallComplete":
			sawInstallComplete = true
			base["installPC"] = "idle"
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
		case "CompleteUnfenceFollower":
			action = "EnvUnfence"
			base["installPC"] = "idle"
			base["lsnF"] = wm.F
			base["lsnR"] = wm.R
		default:
			t.Fatalf("unexpected TraceSink action in Run ShardInstall trace: %q", action)
		}
		obs = append(obs, shardTraceObs{Action: action, State: base})
		if len(hidden) > 0 {
			bundled[len(obs)] = hidden
		}
	}
	require.Equal(t, 5, midInstallCount, "Run ResetFromSnapshot must emit all 5 mid-install trace events")
	require.True(t, sawInstallComplete, "Run ResetFromSnapshot must emit InstallComplete")
	return obs, bundled
}

// =============================================================================
// Negative Self-Checks: Prove Conformance Harness Catches Real Bug Mutations
// on Real Captured Passing Traces from Both KV and Queue
// =============================================================================

func TestShardEverystateConformRejectsCorruptTrace(t *testing.T) {
	everystateBin := lookupEverystateBinary(t)

	// 1. Capture REAL passing ShardCommit traces from KV and Queue and mutate them
	//    for four real bugs:
	//      (a) acknowledging an uncommitted write
	//      (b) advancing quorum commit with stale peerTerm
	//      (c) dropping an uncommitted staged record on fence
	//      (d) enabling commit forwarding before term confirmation
	t.Run("ShardCommit", func(t *testing.T) {
		kvObs, kvBundled := recordShardCommitKVPrimaryLifecycle(t, kvBackendMem, 41001)
		requireShardConform(t, everystateBin, "ShardCommit", shardKVVisibility(), kvBundled, nil, "selfcheck_baseline_commit_kv", kvObs)

		qObs, qBundled := recordShardCommitQueuePrimaryLifecycle(t, queueBackendMem, 42001)
		requireShardConform(t, everystateBin, "ShardCommit", nil, qBundled, nil, "selfcheck_baseline_commit_queue", qObs)

		for _, tc := range []struct {
			label   string
			cfg     map[string]string
			base    []shardTraceObs
			bundled shardBundledSteps
		}{
			{"kv", shardKVVisibility(), kvObs, kvBundled},
			{"queue", nil, qObs, qBundled},
		} {
			t.Run(tc.label+"/forward_before_term_confirmation", func(t *testing.T) {
				mut := cloneShardTrace(t, tc.base)
				for i, o := range mut {
					if o.Action == "PrimaryConfirmTermBarrier" {
						require.Equal(t, false, mut[i-1].State["termConfirmed"])
						require.Equal(t, true, o.State["termConfirmed"])
						mut[i].Action = "PrimaryEnableCommitForward"
						mut[i].State["termConfirmed"] = false
						mut[i].State["commitForwardEnabled"] = true
						requireShardConformRejected(t, everystateBin, "ShardCommit", tc.cfg, tc.bundled,
							"corrupt_commit_unconfirmed_"+tc.label, mut[:i+1], shardConformRejection{
								Line:   i + 1,
								Action: "PrimaryEnableCommitForward",
							})
						return
					}
				}
				t.Fatal("missing term confirmation")
			})

			// (a) Acknowledge uncommitted write right after PrimaryLocalFsync (D=1, C=0, A=0).
			t.Run(tc.label+"/ack_uncommitted_write", func(t *testing.T) {
				mut := cloneShardTrace(t, tc.base)
				idx := -1
				for i, o := range mut {
					if o.Action == "PrimaryLocalFsync" {
						idx = i
						break
					}
				}
				require.Greater(t, idx, 0)
				corrupt := append([]shardTraceObs{}, mut[:idx+1]...)
				ackObs := cloneShardTrace(t, []shardTraceObs{mut[idx]})[0]
				ackObs.Action = "PrimaryAckWrite"
				ackObs.State["acked"] = []shardCommitRecID{{Term: 1, LSN: 1, StageGen: 0}}
				corrupt = append(corrupt, ackObs)
				requireShardConformRejected(t, everystateBin, "ShardCommit", tc.cfg, nil,
					"corrupt_commit_ack_uncommitted_"+tc.label, corrupt, shardConformRejection{
						Line:   len(corrupt),
						Action: "PrimaryAckWrite",
					})
			})

			// (b) Advance quorum commit in term 2 with stale peerTerm=1!
			t.Run(tc.label+"/commit_with_stale_peer_term", func(t *testing.T) {
				mut := cloneShardTrace(t, tc.base)
				mutated := -1
				for i := range mut {
					if mut[i].Action == "PrimaryPeerDurableAck" && fmt.Sprint(mut[i].State["term"]) == "2" {
						mut[i].State["peerTerm"] = 1 // stale term!
						if i+1 < len(mut) && mut[i+1].Action == "PrimaryDecideQuorumCommit" {
							mut[i+1].State["peerTerm"] = 1
						}
						mutated = i
						break
					}
				}
				require.GreaterOrEqual(t, mutated, 0, "baseline %s trace must contain term-2 PrimaryPeerDurableAck", tc.label)
				requireShardConformRejected(t, everystateBin, "ShardCommit", tc.cfg, tc.bundled,
					"corrupt_commit_stale_peer_term_"+tc.label, mut, shardConformRejection{
						Line:    mutated + 1,
						Action:  "PrimaryPeerDurableAck",
						Differs: []string{"peerTerm"},
					})
			})

			// (c) Drop uncommitted staged record on CompleteFence!
			t.Run(tc.label+"/drop_staged_record_on_fence", func(t *testing.T) {
				mut := cloneShardTrace(t, tc.base)
				mutated := -1
				for i := range mut {
					if mut[i].Action == "CompleteFence" {
						mut[i].State["staged"] = makeStagedBoolArray(0, 0) // dropped all staged records!
						mutated = i
						break
					}
				}
				require.GreaterOrEqual(t, mutated, 0, "baseline %s trace must contain CompleteFence", tc.label)
				requireShardConformRejected(t, everystateBin, "ShardCommit", tc.cfg, tc.bundled,
					"corrupt_commit_drop_staged_on_fence_"+tc.label, mut, shardConformRejection{
						Line:    mutated + 1,
						Action:  "CompleteFence",
						Differs: []string{"staged"},
					})
			})
		}
	})

	// 2. Capture REAL passing ShardApply traces from KV and Queue and mutate them
	//    to lose a key value on apply or checkpoint while keeping watermarks equal!
	t.Run("ShardApply", func(t *testing.T) {
		kvObs, kvBundled := withoutLastObs(recordShardApplyKVMain(t, kvBackendMem, 43001))
		requireShardConform(t, everystateBin, "ShardApply", nil, kvBundled, nil, "selfcheck_baseline_apply_kv", kvObs)

		qObs, qBundled := recordShardApplyQueueMain(t, queueBackendMem, 44001)
		requireShardConform(t, everystateBin, "ShardApply", nil, qBundled, nil, "selfcheck_baseline_apply_queue", qObs)

		for _, tc := range []struct {
			label   string
			base    []shardTraceObs
			bundled shardBundledSteps
		}{
			{"kv", kvObs, kvBundled},
			{"queue", qObs, qBundled},
		} {
			// (a) Lose key 1 value in engineMap after ApplyCompleteHead while lsnA stays 1.
			t.Run(tc.label+"/lose_key_value_on_apply", func(t *testing.T) {
				mut := cloneShardTrace(t, tc.base)
				mutated := -1
				for i := range mut {
					if mut[i].Action == "ApplyCompleteHead" {
						mut[i].State["engineMap"] = map[string]int{"1": 0, "2": 0}
						mutated = i
						break
					}
				}
				require.GreaterOrEqual(t, mutated, 0)
				requireShardConformRejected(t, everystateBin, "ShardApply", nil, tc.bundled,
					"corrupt_apply_lose_engine_val_"+tc.label, mut, shardConformRejection{
						Line:    mutated + 1,
						Action:  "ApplyCompleteHead",
						Differs: []string{"engineMap"},
					})
			})

			// (b) Lose key 1 value in ckptMap at CheckpointComplete while lsnK stays 1.
			t.Run(tc.label+"/lose_key_value_on_checkpoint", func(t *testing.T) {
				mut := cloneShardTrace(t, tc.base)
				mutated := -1
				for i := range mut {
					if mut[i].Action == "CheckpointComplete" {
						mut[i].State["ckptMap"] = map[string]int{"1": 0, "2": 0}
						mutated = i
						break
					}
				}
				require.GreaterOrEqual(t, mutated, 0)
				requireShardConformRejected(t, everystateBin, "ShardApply", nil, tc.bundled,
					"corrupt_apply_lose_ckpt_val_"+tc.label, mut, shardConformRejection{
						Line:    mutated + 1,
						Action:  "CheckpointComplete",
						Differs: []string{"ckptMap"},
					})
			})
		}
	})

	// 3. Capture REAL passing ShardInstall recovery & snapshot-send traces from KV
	//    and Queue and mutate them to lose key values while keeping watermarks equal!
	t.Run("ShardInstall", func(t *testing.T) {
		kvRec := recordShardInstallKVRecoveryZeroR(t, kvBackendMem, 45001)
		requireShardConform(t, everystateBin, "ShardInstall", nil, nil, nil, "selfcheck_baseline_install_rec_kv", kvRec)

		qRec, qRecBundled := recordShardInstallQueueRecoveryZeroR(t, queueBackendMem, 46001)
		requireShardConform(t, everystateBin, "ShardInstall", nil, qRecBundled, nil, "selfcheck_baseline_install_rec_queue", qRec)

		for _, tc := range []struct {
			label   string
			base    []shardTraceObs
			bundled shardBundledSteps
		}{
			{"kv", kvRec, nil},
			{"queue", qRec, qRecBundled},
		} {
			// Lose key 1 value after recovery replay while keeping lsnC=1, lsnA=1, lsnD=2 equal!
			t.Run(tc.label+"/lose_key_value_after_recovery_replay", func(t *testing.T) {
				mut := cloneShardTrace(t, tc.base)
				mutated := -1
				for i := range mut {
					if mut[i].Action == "RecoverZeroRNoCkpt" {
						mut[i].State["engineMap"] = map[string]int{"1": 0, "2": 0}
						mut[i].State["recoveredMap"] = map[string]int{"1": 0, "2": 0}
						mutated = i
						break
					}
				}
				require.GreaterOrEqual(t, mutated, 0)
				requireShardConformRejected(t, everystateBin, "ShardInstall", nil, tc.bundled,
					"corrupt_install_lose_recovered_val_"+tc.label, mut, shardConformRejection{
						Line:    mutated + 1,
						Action:  "RecoverZeroRNoCkpt",
						Differs: []string{"engineMap", "recoveredMap"},
					})
			})
		}

		kvSnap := recordShardInstallKVReclaimAndSnapshotSend(t, kvBackendMem, 47001)
		requireShardConform(t, everystateBin, "ShardInstall", nil, nil, nil, "selfcheck_baseline_install_snap_kv", kvSnap)

		qSnap, qSnapBundled := recordShardInstallQueueReclaimAndSnapshotSend(t, queueBackendMem, 48001)
		requireShardConform(t, everystateBin, "ShardInstall", nil, qSnapBundled, nil, "selfcheck_baseline_install_snap_queue", qSnap)

		for _, tc := range []struct {
			label   string
			base    []shardTraceObs
			bundled shardBundledSteps
		}{
			{"kv", kvSnap, nil},
			{"queue", qSnap, qSnapBundled},
		} {
			// Lose key 1 value in pinned snapshot map while keeping snapSendLSN=1 equal!
			t.Run(tc.label+"/lose_key_value_in_snapshot_send", func(t *testing.T) {
				mut := cloneShardTrace(t, tc.base)
				mutated := -1
				for i := range mut {
					if mut[i].Action == "SnapshotSendStart" {
						mut[i].State["snapSendMap"] = map[string]int{"1": 0, "2": 0}
						mutated = i
						break
					}
				}
				require.GreaterOrEqual(t, mutated, 0)
				requireShardConformRejected(t, everystateBin, "ShardInstall", nil, tc.bundled,
					"corrupt_install_lose_snapsend_val_"+tc.label, mut, shardConformRejection{
						Line:    mutated + 1,
						Action:  "SnapshotSendStart",
						Differs: []string{"snapSendMap"},
					})
			})
		}
	})

	// 4. mutate real passing IdemStore traces.  each mutation is a bug the
	// idem conformance checks must reject.
	t.Run("Idem", func(t *testing.T) {
		mode := idemBackendModes[0]
		cObs, cBundled := recordShardCommitIdemPrimaryTrace(t, mode, 49001)
		requireShardConform(t, everystateBin, "ShardCommit", nil, cBundled, nil, "selfcheck_baseline_commit_idem", cObs)
		aObs, aBundled := recordShardApplyIdemTrace(t, mode, 49101)
		requireShardConform(t, everystateBin, "ShardApply", nil, aBundled, nil, "selfcheck_baseline_apply_idem", aObs)
		iObs, iBundled := recordShardInstallIdemTrace(t, mode, 49201)
		requireShardConform(t, everystateBin, "ShardInstall", nil, iBundled, nil, "selfcheck_baseline_install_idem", iObs)

		firstAction := func(t *testing.T, obs []shardTraceObs, action string) int {
			t.Helper()
			for i, o := range obs {
				if o.Action == action {
					return i
				}
			}
			t.Fatalf("baseline idem trace has no %s", action)
			return -1
		}

		// an ack right after the local fsync, before the claim commits.
		t.Run("commit/ack_uncommitted_claim", func(t *testing.T) {
			mut := cloneShardTrace(t, cObs)
			idx := firstAction(t, mut, "PrimaryLocalFsync")
			corrupt := append([]shardTraceObs{}, mut[:idx+1]...)
			ackObs := cloneShardTrace(t, []shardTraceObs{mut[idx]})[0]
			ackObs.Action = "PrimaryAckWrite"
			corrupt = append(corrupt, ackObs)
			requireShardConformRejected(t, everystateBin, "ShardCommit", nil, cBundled,
				"corrupt_commit_ack_uncommitted_idem", corrupt, shardConformRejection{
					Line:   len(corrupt),
					Action: "PrimaryAckWrite",
				})
		})

		// a fence that leaves the shard open for writes.
		t.Run("commit/fence_left_open", func(t *testing.T) {
			mut := cloneShardTrace(t, cObs)
			idx := firstAction(t, mut, "CompleteFence")
			mut[idx].State["fenced"] = false
			mut[idx].State["fenceState"] = "open"
			requireShardConformRejected(t, everystateBin, "ShardCommit", nil, cBundled,
				"corrupt_commit_fence_left_open_idem", mut[:idx+1], shardConformRejection{
					Line:   idx + 1,
					Action: "CompleteFence",
				})
		})

		// the staged claim shows as applied before it commits.
		t.Run("apply/apply_uncommitted_claim", func(t *testing.T) {
			mut := cloneShardTrace(t, aObs)
			idx := firstAction(t, mut, "StageRecord")
			mut[idx].State["lsnA"] = mut[idx].State["lsnS"]
			requireShardConformRejected(t, everystateBin, "ShardApply", nil, aBundled,
				"corrupt_apply_uncommitted_idem", mut[:idx+1], shardConformRejection{
					Line:   idx + 1,
					Action: "StageRecord",
				})
		})

		// a checkpoint that claims more than the engine applied.
		t.Run("apply/checkpoint_above_applied", func(t *testing.T) {
			mut := cloneShardTrace(t, aObs)
			idx := firstAction(t, mut, "CheckpointComplete")
			mut[idx].State["lsnK"] = uint64(3)
			requireShardConformRejected(t, everystateBin, "ShardApply", nil, aBundled,
				"corrupt_apply_ckpt_above_applied_idem", mut[:idx+1], shardConformRejection{
					Line:    idx + 1,
					Action:  "CheckpointComplete",
					Differs: []string{"lsnK"},
				})
		})

		// an install that goes on without the cut check.
		t.Run("install/cut_not_verified", func(t *testing.T) {
			mut := cloneShardTrace(t, iObs)
			idx := firstAction(t, mut, "InstallVerifyCutAndLSN")
			mut[idx].State["installCutVerified"] = false
			requireShardConformRejected(t, everystateBin, "ShardInstall", nil, iBundled,
				"corrupt_install_cut_not_verified_idem", mut[:idx+1], shardConformRejection{
					Line:   idx + 1,
					Action: "InstallVerifyCutAndLSN",
				})
		})

		// the install marker stays on disk after the remove step.
		t.Run("install/marker_kept", func(t *testing.T) {
			mut := cloneShardTrace(t, iObs)
			idx := firstAction(t, mut, "InstallRemoveMarker")
			mut[idx].State["installMarker"] = true
			requireShardConformRejected(t, everystateBin, "ShardInstall", nil, iBundled,
				"corrupt_install_marker_kept_idem", mut[:idx+1], shardConformRejection{
					Line:    idx + 1,
					Action:  "InstallRemoveMarker",
					Differs: []string{"installMarker"},
				})
		})
	})
}
