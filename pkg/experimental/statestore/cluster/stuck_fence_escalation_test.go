package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

var errOneRecord = errors.New("one record")

// replayNext applies the next record of shard sid from the WAL of src, as a
// catchup replay does.  it reports false when src has no later record.
func (n *stuckWALNode) replayNext(src *stuckWALNode, sid uint32) (bool, error) {
	return n.replayNextCommitted(src, sid, nil)
}

// replayNextCommitted is replayNext with the leader commit point that
// committed returns for the LSN of the record.  a nil committed commits the
// record.
func (n *stuckWALNode) replayNextCommitted(src *stuckWALNode, sid uint32, committed func(lsn uint64) uint64) (bool, error) {
	ms := n.mounted(sid)
	store := ms.mountedStore()
	_, durable, _, _ := store.WALState()
	err := src.wal().ReplayShardRange(sid, durable+1, 0, func(rec wal.Record) error {
		commit := rec.LSN
		if committed != nil {
			commit = committed(rec.LSN)
		}
		if err := ms.replica.applyCatchupBatchWithDrain(n.ctx, []wal.Record{rec}, commit, nil); err != nil {
			return err
		}
		if err := ms.replica.drainCatchupOverlay(n.ctx, commit); err != nil {
			return err
		}
		return errOneRecord
	})
	if errors.Is(err, errOneRecord) {
		return true, nil
	}
	return false, err
}

// fenceTraceObs is one observation for everystate conform.
type fenceTraceObs struct {
	Action string         `json:"action,omitempty"`
	Params []any          `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

// fenceConformRun runs one escalation on a real node and records each step
// with the action name of spec/StuckFenceEscalation.tla.
type fenceConformRun struct {
	t       *testing.T
	n, src  *stuckWALNode
	sid     uint32
	ms      *mountedShard
	st      fencedShardAssessment
	applied uint64
	byteCap int64
	timeCap time.Duration
	trace   []fenceTraceObs
}

func (r *fenceConformRun) observe(action string, params []any, state map[string]any) {
	r.ms.catchupMu.Lock()
	state["restarted"] = r.ms.fenceTimerGen != r.st.fenceTimerGen
	r.ms.catchupMu.Unlock()
	r.trace = append(r.trace, fenceTraceObs{
		Action: action,
		Params: params,
		State:  state,
	})
}

func (r *fenceConformRun) assess() fencedShardAssessment {
	return r.n.node.assessFencedShard(r.ms, r.n.node.tablePtr.Load(), r.n.clk.MonoNow(), r.byteCap, r.timeCap)
}

func (r *fenceConformRun) event(name string) {
	t, n, store := r.t, r.n, r.ms.mountedStore()
	moved := func() map[string]any {
		return map[string]any{"moved": store.AppliedLSN() > r.applied}
	}
	// the byte trigger reads the pin at the current WAL floor.  an install
	// moves the floor, so the spec must see the pin after it.
	replayed := func() map[string]any {
		state := moved()
		safeLSN, _ := n.node.walCoord.EffectiveSafeLSN(r.sid)
		state["pinned"] = n.node.isShardPinningWALAbove(r.sid, safeLSN, r.byteCap)
		return state
	}
	switch name {
	case "replay":
		require.NoError(t, r.src.writeShard(r.sid, false))
		ok, err := n.replayNext(r.src, r.sid)
		require.NoError(t, err)
		require.True(t, ok, "the source has no record to replay")
		r.observe("Replay", nil, replayed())
	case "report":
		r.assess()
		r.observe("Report", nil, map[string]any{})
	case "fence":
		store.UnfenceFollower(stuckNodeTerm)
		n.node.resetFencedTracking(r.ms)
		_, _, _, err := store.Fence()
		require.NoError(t, err)
		r.ms.recordCatchupFailure()
		r.observe("NewFence", nil, map[string]any{})
	case "wipe":
		require.NoError(t, r.ms.snap.WipeForInstall())
		r.observe("StartInstall", nil, map[string]any{"installing": true})
	case "install":
		n.installFrom(r.src, r.sid, func() {
			r.observe("StartInstall", nil, map[string]any{"installing": true})
			r.observe("FinishInstall", nil, moved())
		})
		r.observe("Replay", nil, replayed())
	case "protect":
		next := n.node.tablePtr.Load().Clone()
		next.Version++
		row := next.Shards[r.sid]
		protected := len(row.Expanding) == 0
		row.Expanding = nil
		if protected {
			row.Expanding = []string{n.node.cfg.NodeID}
		}
		next.Shards[r.sid] = row
		_, installed := n.node.advanceTable(next, false)
		require.True(t, installed)
		r.observe("Protect", nil, map[string]any{"protected": protected})
	}
}

func runFenceConform(t *testing.T, trigger string, beforeCancel, afterCancel []string) (trace []fenceTraceObs, canceled, released bool) {
	n := newStuckWALNode(t, 5970)
	src := newStuckWALNode(t, 5971)
	sid := n.queues[0]
	require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(sid)))
	r := &fenceConformRun{
		t:   t,
		n:   n,
		src: src,
		sid: sid,
		ms:  n.mounted(sid),
	}
	n.installFrom(src, sid, func() {})
	require.NoError(t, n.wal().SealActiveSegment())
	r.ms.recordCatchupFailure()
	if trigger == "bytes" {
		r.byteCap = 1
	} else {
		r.timeCap = time.Minute
		n.clk.Advance(r.timeCap)
	}
	n.heartbeat(sid)
	r.st = r.assess()
	require.Equal(t, trigger, r.st.triggerReason)
	require.True(t, r.st.eligibleForEscalate)
	r.applied = r.ms.mountedStore().AppliedLSN()
	r.trace = []fenceTraceObs{{State: map[string]any{"pinned": trigger == "bytes"}}}
	r.observe("Assess", []any{trigger}, map[string]any{"pc": "assessed", "trigger": trigger})

	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	r.ms.catchupMu.Lock()
	r.ms.catchupCancel = cancel
	r.ms.catchupWG.Add(1)
	r.ms.catchupMu.Unlock()
	stopCatchup := sync.OnceFunc(r.ms.catchupWG.Done)
	defer stopCatchup()

	for _, name := range beforeCancel {
		r.event(name)
	}
	result := make(chan bool, 1)
	go func() { result <- n.node.escalateStuckFencedShard(r.ms, r.st) }()
	select {
	case released = <-result:
		require.False(t, released, "the node released the WAL before the catchup stopped")
		require.NoError(t, ctx.Err())
		r.observe("Cancel", nil, map[string]any{"pc": "idle", "forgotten": false})
	case <-ctx.Done():
		canceled = true
		r.observe("Cancel", nil, map[string]any{"pc": "canceled", "catchup": "stopping"})
		for _, name := range afterCancel {
			r.event(name)
		}
		r.observe("CatchupStops", nil, map[string]any{})
		stopCatchup()
		released = <-result
		// the release clears the timer, so the last step has no restarted value.
		r.trace = append(r.trace, fenceTraceObs{
			Action: "Release",
			State:  map[string]any{"pc": "idle", "forgotten": released},
		})
	}
	if released {
		require.True(t, n.wal().IsShardForgotten(sid))
		require.True(t, r.ms.snap.NeedsCatchup())
	}
	return r.trace, canceled, released
}

// TestStuckFenceEscalationConform runs every pair of events at each point of
// an escalation where the node does not lock the shard.  everystate checks
// that the node cancels and releases exactly when the spec does.
func TestStuckFenceEscalationConform(t *testing.T) {
	bin := lookupEverystateBinary(t)
	spec := filepath.Join("spec", "StuckFenceEscalation.tla")
	conform := func(t *testing.T, trace []fenceTraceObs, want int) {
		t.Helper()
		data, err := json.Marshal(trace)
		require.NoError(t, err)
		path := filepath.Join(t.TempDir(), "trace.json")
		require.NoError(t, os.WriteFile(path, data, 0o600))
		out, err := exec.Command(bin, "conform", "-trace", path, spec).CombinedOutput()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, want, code, "%s\n%s", out, data)
	}

	events := []string{"replay", "report", "fence", "wipe", "install", "protect"}
	schedules := [][]string{nil}
	for _, a := range events {
		schedules = append(schedules, []string{a})
		for _, b := range events {
			// the store refuses records, fences and installs during an install.
			if a == "wipe" && b != "report" && b != "protect" {
				continue
			}
			schedules = append(schedules, []string{a, b})
		}
	}
	var mu sync.Mutex
	reach := make(map[string]int)
	t.Run("schedules", func(t *testing.T) {
		for _, trigger := range []string{"bytes", "time"} {
			for _, events := range schedules {
				for split := range len(events) + 1 {
					before, after := events[:split], events[split:]
					name := trigger + "/" + strings.Join(before, "+") + "|" + strings.Join(after, "+")
					t.Run(name, func(t *testing.T) {
						t.Parallel()
						trace, canceled, released := runFenceConform(t, trigger, before, after)
						conform(t, trace, 0)
						// the opposite result must not conform.
						last := &trace[len(trace)-1]
						if canceled {
							last.State["forgotten"] = !released
						} else {
							last.State["pc"] = "canceled"
						}
						conform(t, trace, 20)
						mu.Lock()
						defer mu.Unlock()
						switch {
						case !canceled:
							reach[trigger+" declined"]++
						case !released:
							reach[trigger+" declined after cancel"]++
						case slices.Contains(events, "replay"):
							reach[trigger+" released after replay"]++
						default:
							reach[trigger+" released"]++
						}
					})
				}
			}
		}
	})
	t.Logf("results %v", reach)
	for _, trigger := range []string{"bytes", "time"} {
		for _, result := range []string{" declined", " declined after cancel", " released"} {
			require.Positive(t, reach[trigger+result], "no schedule reached %s%s", trigger, result)
		}
	}
	require.Positive(t, reach["bytes released after replay"])
	require.Zero(t, reach["time released after replay"])
}

// TestNodeSharedWALEndlessReplayBoundedGrowth replays records into a fenced
// follower for as long as the node runs.  each round the follower receives
// two records and the commit of one, so its WAL floor moves and its records
// above the commit point pin more WAL.  each cancel lets one more batch
// finish, and status reports assess the shard during the escalation.  the
// node must release the WAL of the follower each time, also after failed
// marker writes, and the other shards must keep their data after a crash.
func TestNodeSharedWALEndlessReplayBoundedGrowth(t *testing.T) {
	for _, kind := range stuckNodeKinds() {
		for _, fault := range []int32{stuckMarkerNoFault, stuckMarkerWriteFault, stuckMarkerSyncFault} {
			// run shards keep the marker in a different file system.
			if kind.kind == ShardKindRun && fault != stuckMarkerNoFault {
				continue
			}
			name := map[int32]string{
				stuckMarkerNoFault:    "no_fault",
				stuckMarkerWriteFault: "marker_write_error",
				stuckMarkerSyncFault:  "marker_sync_error",
			}[fault]
			t.Run(kind.name+"/"+name, func(t *testing.T) {
				testEndlessReplayBoundedGrowth(t, kind, fault)
			})
		}
	}
}

func testEndlessReplayBoundedGrowth(t *testing.T, kind stuckNodeKind, fault int32) {
	const rounds, faultRounds = 40, 2
	n := newStuckWALNode(t, 5980)
	src := newStuckWALNode(t, 5981)
	stuck := kind.shard(n)
	// the follower writes one round per pass.  an install adds four rounds, and
	// a failed marker write keeps the records of its round.
	shardRound := int64(stuckNodeWritesPerRnd * (stuckNodeBlobBytes + stuckNodeRecOverhead))
	if kind.kind == ShardKindIdem {
		shardRound = stuckNodeClaimsPerRnd * stuckNodeRecOverhead
	}
	healthy := stuckNodeGrowthBound(len(n.runs), len(n.kvs), len(n.idems), len(n.queues))
	bound := healthy + 4*shardRound
	if fault != stuckMarkerNoFault {
		bound += faultRounds * (healthy - stuckNodeKeepReplay - 3*stuckNodeSegBytes)
	}
	n.disks.walFS.SetCapacityLimit(4 * bound)
	require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(stuck)))
	n.installFrom(src, stuck, func() {})
	ms := n.mounted(stuck)
	assess := func() {
		n.node.assessFencedShard(ms, n.node.tablePtr.Load(), n.clk.MonoNow(), n.node.stuckFenceByteCap(), n.node.stuckFenceTimeCap())
	}

	n.maxDisk = 0
	var lateApplies, refused, installs, floorMoves int
	var lastFloor uint64
	for round := range rounds {
		if ms.snap.NeedsCatchup() {
			n.installFrom(src, stuck, func() {})
			installs++
			lastFloor = 0
		}
		require.NoError(t, src.writeShard(stuck, false))
		ctx, cancel := context.WithCancel(n.ctx)
		ms.catchupMu.Lock()
		ms.catchupCancel = cancel
		ms.catchupWG.Add(1)
		ms.catchupMu.Unlock()
		late := make(chan int, 1)
		failed := make(chan error, 1)
		go func() {
			defer ms.catchupWG.Done()
			applied := 0
			// each round the follower receives two records and the commit of
			// one record.  the records above its commit point grow by one
			// each round, so its WAL floor moves and still falls behind.
			_, err := n.replayNextCommitted(src, stuck, func(uint64) uint64 {
				return ms.mountedStore().CommittedLSN() + 1
			})
			<-ctx.Done()
			if err == nil {
				// one more batch finishes after the cancel.  it does not move
				// the commit point.
				var more bool
				more, err = n.replayNextCommitted(src, stuck, func(uint64) uint64 {
					return ms.mountedStore().CommittedLSN()
				})
				if more {
					applied++
				}
			}
			assess()
			late <- applied
			failed <- err
		}()
		stopReports := make(chan struct{})
		var reports sync.WaitGroup
		reports.Go(func() {
			for {
				select {
				case <-stopReports:
					return
				case <-time.After(100 * time.Microsecond):
					assess()
				}
			}
		})

		faulty := fault != stuckMarkerNoFault && n.node.metrics.stuckFencedEscalations.Load() == 1 && refused < faultRounds
		if faulty {
			n.disks.markerFault.Store(fault)
		}
		n.churn(stuck, 1, bound)
		n.disks.markerFault.Store(stuckMarkerNoFault)
		canceled := ctx.Err() != nil
		cancel()
		ms.catchupWG.Wait()
		close(stopReports)
		reports.Wait()
		require.NoError(t, <-failed, "round %d", round)
		applied := <-late
		escalated := ms.snap.NeedsCatchup()
		if !escalated {
			// the WAL floor of the follower moves with its commit point and
			// stops at the first record above it.
			floor, registered := n.node.WALCoordinator().EffectiveSafeLSN(stuck)
			require.True(t, registered, "round %d", round)
			require.LessOrEqual(t, floor, ms.mountedStore().CommittedLSN()+1,
				"round %d moved the WAL floor past a record that is not committed", round)
			if lastFloor > 0 && floor > lastFloor {
				floorMoves++
			}
			lastFloor = floor
		}
		switch {
		case canceled && faulty:
			require.False(t, escalated, "round %d released the WAL without a marker", round)
			refused++
		case canceled:
			require.True(t, escalated, "round %d canceled the catchup and kept the WAL", round)
			require.True(t, n.wal().IsShardForgotten(stuck))
			lateApplies += applied
		}
	}
	escalations := int(n.node.metrics.stuckFencedEscalations.Load())
	t.Logf("max WAL %d of bound %d, escalations %d, installs %d, late applies %d, refused %d, floor moves %d",
		n.maxDisk, bound, escalations, installs, lateApplies, refused, floorMoves)
	require.LessOrEqual(t, n.maxDisk, bound)
	require.GreaterOrEqual(t, escalations, 3)
	require.Positive(t, floorMoves, "the fenced follower never moved its WAL floor")
	require.Positive(t, lateApplies, "no batch finished after a cancel")
	if fault != stuckMarkerNoFault {
		require.Equal(t, faultRounds, refused)
	}

	others := slices.DeleteFunc(n.shardIDs(), func(sid uint32) bool { return sid == stuck })
	n.crashAndReopen(stuck)
	n.requireData(n, others)
	n.installFrom(src, stuck, func() {})
	// the primary accepts CatchupDone, and the next table apply ends the fence.
	n.mounted(stuck).replica.Follower().SetNeedsCatchup(false)
	require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(stuck)))
	require.False(t, n.mounted(stuck).mountedStore().IsFenced())
	n.churn(stuck, 2, bound)
	n.crashAndReopen(stuck)
	require.False(t, n.mounted(stuck).snap.NeedsCatchup())
	n.requireData(n, others)
	n.requireData(src, []uint32{stuck})
}

// TestNodeSharedWALProgressingReplayKeepsShard replays every new record of
// the source into a fenced follower in each round, as a slow catchup does.
// the follower writes more WAL than the byte trigger in total.  it must keep
// its data and its WAL use must stay as small as that of a healthy shard,
// so the node must not escalate it to a new snapshot.
func TestNodeSharedWALProgressingReplayKeepsShard(t *testing.T) {
	for _, kind := range stuckNodeKinds() {
		t.Run(kind.name, func(t *testing.T) {
			testProgressingReplayKeepsShard(t, kind, false)
		})
		if kind.kind == ShardKindIdem {
			t.Run(kind.name+"_memory", func(t *testing.T) {
				testProgressingReplayKeepsShard(t, kind, true)
			})
		}
	}
}

func testProgressingReplayKeepsShard(t *testing.T, kind stuckNodeKind, memIdem bool) {
	const rounds = 40
	n := newStuckWALNodeWith(t, 5990, memIdem)
	src := newStuckWALNodeWith(t, 5991, memIdem)
	stuck := kind.shard(n)
	shardRound := int64(stuckNodeWritesPerRnd * (stuckNodeBlobBytes + stuckNodeRecOverhead))
	if kind.kind == ShardKindIdem {
		shardRound = stuckNodeClaimsPerRnd * stuckNodeRecOverhead
	}
	byteCap := n.node.stuckFenceByteCap()
	require.Greater(t, rounds*shardRound, 2*byteCap, "the replay must write more than the byte trigger")
	// the follower writes like a healthy shard, so it counts as one.
	bound := stuckNodeGrowthBound(len(n.runs), len(n.kvs), len(n.idems), len(n.queues))
	n.disks.walFS.SetCapacityLimit(4 * bound)
	require.NoError(t, n.node.ReconcileTable(n.ctx, n.tableFor(stuck)))
	n.installFrom(src, stuck, func() {})
	ms := n.mounted(stuck)
	require.True(t, ms.mountedStore().IsFenced())

	n.maxDisk = 0
	startApplied := ms.mountedStore().AppliedLSN()
	for round := range rounds {
		require.NoError(t, src.writeShard(stuck, false))
		replayed := 0
		for {
			more, err := n.replayNext(src, stuck)
			require.NoError(t, err, "round %d", round)
			if !more {
				break
			}
			replayed++
		}
		require.Positive(t, replayed, "round %d replayed no record", round)
		n.churn(stuck, 1, bound)
		n.node.assessFencedShard(ms, n.node.tablePtr.Load(), n.clk.MonoNow(), byteCap, n.node.stuckFenceTimeCap())
		require.False(t, ms.snap.NeedsCatchup(),
			"round %d escalated a follower that replayed %d records in the round (escalations %d)",
			round, replayed, n.node.metrics.stuckFencedEscalations.Load())
		require.True(t, ms.mountedStore().IsFenced(), "round %d ended the fence", round)
	}
	applied := ms.mountedStore().AppliedLSN() - startApplied
	safe, _ := n.node.WALCoordinator().EffectiveSafeLSN(stuck)
	t.Logf("max WAL %d of bound %d, byte trigger %d, follower applied %d records, follower WAL floor %d",
		n.maxDisk, bound, byteCap, applied, safe)
	require.Zero(t, n.node.metrics.stuckFencedEscalations.Load())
	require.LessOrEqual(t, n.maxDisk, bound)

	others := slices.DeleteFunc(n.shardIDs(), func(sid uint32) bool { return sid == stuck })
	n.crashAndReopen(stuck)
	require.False(t, n.mounted(stuck).snap.NeedsCatchup(), "the follower reopened without the records it applied")
	n.requireData(n, others)
	n.requireData(src, []uint32{stuck})
}
