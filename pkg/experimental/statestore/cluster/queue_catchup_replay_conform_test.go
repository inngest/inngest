package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestQueueCatchupReplayConform records the fence timer of a fenced follower
// across failed catchup retries and escalations.  everystate checks each trace
// against spec/QueueCatchupReplay.tla, and rejects each trace with the
// opposite decision.
func TestQueueCatchupReplayConform(t *testing.T) {
	bin := lookupEverystateBinary(t)
	t.Run("timer", func(t *testing.T) {
		testQueueCatchupTimerConform(t, bin)
	})
	t.Run("escalation", func(t *testing.T) {
		testQueueCatchupEscalationConform(t, bin)
	})
}

// queueCatchupConform writes trace to a file and returns the exit code of
// everystate conform.  0 conforms and 20 does not.  other goroutines can call
// it, so it reports an error with t.Errorf and returns -1.
func queueCatchupConform(t *testing.T, bin string, trace []fenceTraceObs, args ...string) (int, string) {
	t.Helper()
	data, err := json.Marshal(trace)
	if err != nil {
		t.Errorf("marshal trace: %v", err)
		return -1, ""
	}
	path := filepath.Join(t.TempDir(), "trace.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Errorf("write trace: %v", err)
		return -1, ""
	}
	args = append([]string{"conform", "-trace", path}, args...)
	// a stuck child fails the test in a minute and does not stop the package.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), string(data) + "\n" + string(out)
	}
	if err != nil {
		t.Errorf("run everystate: %v", err)
		return -1, ""
	}
	return 0, string(data)
}

// testQueueCatchupTimerConform runs up to four snapshot installs that each
// fail.  the reclaim pass assesses the shard after an install or misses it.
// the timer must expire exactly when the spec says.
func testQueueCatchupTimerConform(t *testing.T, bin string) {
	n := newStuckWALNode(t, 5990)
	sid := n.queues[0]
	tbl := n.tableFor(sid)
	coord := n.node.WALCoordinator()
	store := newMockBoundShardStore(sid)
	_, _, _, err := store.Fence()
	require.NoError(t, err)
	r := &Replica{cfg: ReplicaConfig{Clock: n.clk}, store: store, snap: store}
	const limit = 2 * time.Second

	// skip has bit i-1 set when no assessment runs after install i.  the first
	// install is always assessed.
	run := func(lsns []uint64, skip int) []fenceTraceObs {
		ms := &mountedShard{shardID: sid, replica: r}
		trace := []fenceTraceObs{{
			State: map[string]any{
				"phase":   "first",
				"applied": 0,
				"high":    0,
				"age":     0,
			},
		}}
		age := func() int {
			return int((n.clk.MonoNow() - ms.fencedSinceMono) / time.Second)
		}
		for i, lsn := range lsns {
			require.NoError(t, store.ResetFromSnapshot(1, lsn, 0))
			coord.ResetShardCheckpoint(sid, lsn+1)
			trace = append(trace, fenceTraceObs{
				Action: "Install",
				State:  map[string]any{"applied": lsn},
			})
			if i == 0 || skip&(1<<(i-1)) == 0 {
				st := n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
				phase := "replay"
				if st.triggered {
					phase = "timeout"
				}
				obs := fenceTraceObs{
					Action: "Assess",
					State: map[string]any{
						"phase": phase,
						"age":   int(st.fencedDur / time.Second),
					},
				}
				// the first assessment starts the timer, so high has no value yet.
				if i > 0 {
					obs.State["high"] = ms.fencedRetryLSN
				}
				trace = append(trace, obs)
				if st.triggered {
					return trace
				}
			} else if age() >= int(limit/time.Second) {
				// the spec assesses an install that leaves no time.
				return trace[:len(trace)-1]
			}
			ms.recordCatchupFailure()
			n.clk.Advance(time.Second)
			trace = append(trace, fenceTraceObs{
				Action: "Fail",
				State: map[string]any{
					"applied": lsn,
					"high":    ms.fencedRetryLSN,
					"age":     age(),
				},
			})
		}
		return trace
	}

	// the mock store and the clock are shared, so record every trace first.
	// a timeout ends a trace early, so many runs give the same trace.
	var (
		runs   int
		traces [][]fenceTraceObs
	)
	seen := make(map[string]bool)
	for bits := range uint64(256) {
		lsns := []uint64{bits >> 6, bits >> 4 & 3, bits >> 2 & 3, bits & 3}
		for skip := range 8 {
			trace := run(lsns, skip)
			runs++
			data, err := json.Marshal(trace)
			require.NoError(t, err)
			if !seen[string(data)] {
				seen[string(data)] = true
				traces = append(traces, trace)
			}
		}
	}

	conform := []string{"-hidden", "2", "-config", filepath.Join("spec", "QueueCatchupReplay.cfg"), filepath.Join("spec", "QueueCatchupReplay.tla")}
	var (
		mu       sync.Mutex
		timeouts int
		wg       sync.WaitGroup
	)
	work := make(chan []fenceTraceObs)
	for range 4 {
		wg.Go(func() {
			for trace := range work {
				code, out := queueCatchupConform(t, bin, trace, conform...)
				if code != 0 {
					t.Errorf("trace does not conform, exit %d\n%s", code, out)
					continue
				}
				// end the trace at its last assessment and flip the decision.
				last := len(trace) - 1
				for trace[last].Action != "Assess" {
					last--
				}
				altered := append([]fenceTraceObs(nil), trace[:last+1]...)
				state := maps.Clone(altered[last].State)
				timeout := state["phase"] == "timeout"
				state["phase"] = map[bool]string{true: "replay", false: "timeout"}[timeout]
				altered[last].State = state
				if code, out := queueCatchupConform(t, bin, altered, conform...); code != 20 {
					t.Errorf("altered trace exit %d, want 20\n%s", code, out)
				}
				if timeout {
					mu.Lock()
					timeouts++
					mu.Unlock()
				}
			}
		})
	}
	for _, trace := range traces {
		work <- trace
	}
	close(work)
	wg.Wait()
	t.Logf("%d runs, %d distinct traces, %d timeouts", runs, len(traces), timeouts)
	require.Positive(t, timeouts)
	require.Less(t, timeouts, len(traces))
}

// testQueueCatchupEscalationConform runs the escalation after a timeout.  one
// event runs before the escalation locks the shard or after it cancels the
// catchup.  the spec trace starts at the timeout.
func testQueueCatchupEscalationConform(t *testing.T, bin string) {
	dir := t.TempDir()
	spec, err := os.ReadFile(filepath.Join("spec", "QueueCatchupReplay.tla"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "QueueCatchupReplay.tla"), spec, 0o600))
	module := `---- MODULE TimeoutStart ----
EXTENDS QueueCatchupReplay
TimeoutInit ==
    /\ phase = "timeout"
    /\ chunks = <<1>>
    /\ atomic = FALSE
    /\ part = 1
    /\ spillable = 0
    /\ free = 0
    /\ ioFault = FALSE
    /\ markerFault = FALSE
    /\ age = 2
    /\ applied = 1
    /\ high = 1
    /\ gen = 0
TimeoutSpec == TimeoutInit /\ [][Next]_vars
====
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "TimeoutStart.tla"), []byte(module), 0o600))
	cfg := "CONSTANT Bug = \"none\"\nSPECIFICATION TimeoutSpec\nINVARIANTS\n    ProgressGetsTime\n    CurrentTimer\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "TimeoutStart.cfg"), []byte(cfg), 0o600))
	specPath := filepath.Join(dir, "TimeoutStart.tla")

	lockParams := []any{"timeout", "cancel", "stale"}
	applyParams := []any{"cancel", "marker", "late"}
	// the follower forgets its WAL unless the event shows progress.
	escalates := map[string]bool{
		"none":     true,
		"failed":   true,
		"refenced": false,
		"progress": false,
	}
	for _, when := range []string{"lock", "cancel"} {
		for _, event := range []string{"none", "failed", "refenced", "progress"} {
			t.Run(when+"/"+event, func(t *testing.T) {
				n := newStuckWALNode(t, 5991)
				src := newStuckWALNode(t, 5992)
				sid := n.queues[0]
				tbl := n.tableFor(sid)
				require.NoError(t, n.node.ReconcileTable(n.ctx, tbl))
				ms := n.mounted(sid)
				store := ms.mountedStore()
				n.installFrom(src, sid, func() {})
				base := store.AppliedLSN()
				// the spec has LSN 1 for the snapshot and 2 for any later record.
				rel := func(lsn uint64) uint64 {
					if lsn > base {
						return 2
					}
					return 1
				}
				const limit = 2 * time.Second
				assess := func() fencedShardAssessment {
					return n.node.assessFencedShard(ms, tbl, n.clk.MonoNow(), 0, limit)
				}
				assess()
				ms.recordCatchupFailure()
				n.clk.Advance(limit)
				n.heartbeat(sid)
				st := assess()
				require.True(t, st.triggered)
				require.Equal(t, "time", st.triggerReason)
				gen0 := ms.fenceTimerGen
				ctx, cancel := context.WithCancel(n.ctx)
				defer cancel()
				ms.catchupMu.Lock()
				ms.catchupCancel = cancel
				ms.catchupMu.Unlock()

				snap := func() map[string]any {
					ms.catchupMu.Lock()
					defer ms.catchupMu.Unlock()
					return map[string]any{
						"gen":     ms.fenceTimerGen - gen0,
						"applied": rel(store.AppliedLSN()),
						"high":    rel(ms.fencedRetryLSN),
						"age":     int((n.clk.MonoNow() - ms.fencedSinceMono) / time.Second),
					}
				}
				apply := func() {
					require.NoError(t, src.writeShard(sid, false))
					require.NoError(t, src.wal().ReplayShardRange(sid, store.AppliedLSN()+1, 0, func(rec wal.Record) error {
						return ms.replica.applyCatchupBatchWithDrain(n.ctx, []wal.Record{rec}, rec.LSN, nil)
					}))
					_, durable, _, _ := store.WALState()
					require.NoError(t, ms.replica.drainCatchupOverlay(n.ctx, durable))
				}
				act := func() {
					switch event {
					case "failed":
						apply()
						ms.recordCatchupFailure()
					case "refenced":
						store.UnfenceFollower(stuckNodeTerm)
						n.node.resetFencedTracking(ms)
						_, _, _, _ = store.Fence()
						ms.recordCatchupFailure()
					case "progress":
						apply()
					}
				}

				before := map[string]any{
					"gen":     0,
					"applied": 1,
					"high":    1,
					"age":     2,
				}
				trace := []fenceTraceObs{{State: map[string]any{"phase": "timeout"}}}
				maps.Copy(trace[0].State, before)
				var during map[string]any
				if when == "lock" {
					act()
					during = snap()
				} else {
					// the canceled catchup runs the event before it stops.
					ms.catchupWG.Add(1)
					go func() {
						defer ms.catchupWG.Done()
						<-ctx.Done()
						act()
						during = snap()
					}()
				}
				escalated := n.node.escalateStuckFencedShard(ms, st)
				canceled := ctx.Err() != nil
				require.Equal(t, escalates[event], escalated)
				if when == "cancel" {
					require.True(t, canceled)
				}
				if escalated {
					require.True(t, n.wal().IsShardForgotten(sid))
				}
				phase := func(ok bool, next string) string {
					if ok {
						return next
					}
					return "assess"
				}
				with := func(state map[string]any, phase string) map[string]any {
					out := maps.Clone(state)
					out["phase"] = phase
					return out
				}
				if when == "lock" {
					trace = append(trace, fenceTraceObs{
						Action: "Wait",
						Params: lockParams,
						State:  with(during, phase(canceled, "cancel")),
					})
					if canceled {
						trace = append(trace, fenceTraceObs{
							Action: "Wait",
							Params: applyParams,
							State:  with(during, phase(escalated, "marker")),
						})
					}
				} else {
					trace = append(trace,
						fenceTraceObs{
							Action: "Wait",
							Params: lockParams,
							State:  with(before, "cancel"),
						},
						fenceTraceObs{
							Action: "Wait",
							Params: applyParams,
							State:  with(during, phase(escalated, "marker")),
						},
					)
				}
				if escalated {
					trace = append(trace, fenceTraceObs{
						Action: "WriteMarker",
						State:  map[string]any{"phase": "forgotten"},
					})
				}
				code, out := queueCatchupConform(t, bin, trace, specPath)
				require.Equal(t, 0, code, out)

				// the opposite decision at the last wait must not conform.
				last := len(trace) - 1
				for trace[last].Action != "Wait" {
					last--
				}
				altered := append([]fenceTraceObs(nil), trace[:last+1]...)
				flipped := "assess"
				if altered[last].State["phase"] == "assess" {
					flipped = map[bool]string{true: "cancel", false: "marker"}[altered[last].Params[0] == "timeout"]
				}
				altered[last].State = with(altered[last].State, "")
				altered[last].State["phase"] = flipped
				code, out = queueCatchupConform(t, bin, altered, specPath)
				require.Equal(t, 20, code, out)
			})
		}
	}
}
