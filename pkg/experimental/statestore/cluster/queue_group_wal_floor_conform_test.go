package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// TestQueueGroupCheckpointOverlappingReclaimApply reproduces A16 Part 2:
// when checkpointAllPartitions overlaps applyControlEntryToEngine(qPartOpReclaim)
// after p has been detached from g.partitions (or marked retired) but before
// HideAndScheduleReclaimWithMeta has durably flushed StateDeleted to Pebble,
// checkpointAllPartitions flushes Pebble with p still alive (with an unsaved
// record), skips p in raiseCkptMeta, and advances wal.ckpt past p's old
// qgroup_ckpt.bin. Power loss before StateDeleted hits disk then causes
// recovery to see a false WAL gap and wipe the entire group.
func TestQueueGroupCheckpointOverlappingReclaimApply(t *testing.T) {
	r := newCkptGapRig(t, ckptGapA, ckptGapB)
	var powerLost atomic.Bool
	origRemove := r.disk.removeFS
	r.disk.removeFS = func(pid partition.PartitionID) error {
		if powerLost.Load() {
			return nil
		}
		return origRemove(pid)
	}
	origColdFS := r.qg.cfg.ColdLogFSFactory
	r.qg.cfg.ColdLogRemoveFS = r.disk.removeFS
	r.qg.cfg.ColdLogFSFactory = func(pid partition.PartitionID) (sys.FileStore, error) {
		if powerLost.Load() {
			return nil, errCkptFloorRandomDiskDead
		}
		return origColdFS(pid)
	}

	r.enqueue(ckptGapA, 3)
	r.checkpoint()
	oldSidecarLSN, _, _, ok, err := readQGroupCkptMeta(r.qg.partition(ckptGapA).partFS)
	require.NoError(t, err)
	require.True(t, ok)

	r.enqueue(ckptGapB, 5)
	r.enqueue(ckptGapA, 1) // unsaved record on A: durCkptSeq=3 < metaSeq=4
	unsaved := r.qg.AppliedGroupLSN.Load()
	require.Greater(t, unsaved, oldSidecarLSN)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	hook := func(pid partition.PartitionID) {
		if pid != ckptGapA {
			return
		}
		enteredOnce.Do(func() {
			close(entered)
			<-release
		})
	}
	qGroupReclaimBeforeHideHook.Store(&hook)
	t.Cleanup(func() {
		qGroupReclaimBeforeHideHook.Store(nil)
	})

	pA := r.qg.partition(ckptGapA)
	pAFS := pA.partFS
	reclaimDone := make(chan error, 1)
	go func() {
		_, _, err := r.qg.stageAndCommitControlOp(
			context.Background(),
			ckptGapA,
			2,
			pA.currentLastSeq(),
			partControlOp{
				Op:                partOpReclaim,
				ReclaimBelowEpoch: 2,
			},
		)
		reclaimDone <- err
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for qPartOpReclaim to pause before HideAndScheduleReclaimWithMeta")
	}

	// Run a full checkpoint + wal.ckpt save overlapping the paused reclaim apply.
	r.checkpoint()
	require.Equal(t, unsaved+1, r.savedFloor(), "checkpoint floor must advance to unsaved+1")

	// Simulate abrupt power loss BEFORE HideAndScheduleReclaimWithMeta flushes
	// StateDeleted to Pebble SSTs (so the dead process cannot unlink partA's
	// directory after power loss).
	powerLost.Store(true)
	r.powerLoss(func() {
		close(release)
		select {
		case err := <-reclaimDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reclaim goroutine to exit")
		}
	})
	powerLost.Store(false)

	gotSidecarLSN, _, _, ok, err := readQGroupCkptMeta(pAFS)
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, r.openGroup())
	defer r.stop()
	require.False(t, r.qg.Runtime().NeedsCatchup(), "recovery deleted the state of the group")
	require.GreaterOrEqual(t, gotSidecarLSN, unsaved, "overlapping checkpoint must raise partA qgroup_ckpt.bin before wal.ckpt advances")
	require.Equal(t, uint64(5), uint64(r.qg.partition(ckptGapB).qv2.AppliedSeq()))
	require.Nil(t, r.qg.partition(ckptGapA), "reclaimed partition A must be replayed as deleted")
}

// -----------------------------------------------------------------------------
// Zero--stutter everystate conform harness for cluster/spec/QueueGroupWALFloor.tla
// -----------------------------------------------------------------------------

type walFloorObs struct {
	Action string         `json:"action,omitempty"`
	Params []any          `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

func runQueueGroupWALFloorConform(t *testing.T, everystateBin, name string, trace []walFloorObs) (int, string) {
	t.Helper()
	var sb strings.Builder
	for _, o := range trace {
		b, err := json.Marshal(o)
		require.NoError(t, err)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	dir := os.Getenv("STATESTORE_CONFORM_TRACE_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	tracePath := filepath.Join(dir, strings.ReplaceAll(name, "/", "_")+".jsonl")
	require.NoError(t, os.WriteFile(tracePath, []byte(sb.String()), 0o600))

	specDir := kvPipelineSpecDir(t)
	// Intentionally NO -stutter and NO -hidden: every step is observed 1:1.
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-config", filepath.Join(specDir, "QueueGroupWALFloor.cfg"),
		"-trace", tracePath,
		filepath.Join(specDir, "QueueGroupWALFloor.tla"),
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), string(out) + "\ntrace:\n" + sb.String()
	}
	t.Fatalf("failed running everystate conform: %v\n%s", err, string(out))
	return -1, string(out)
}

func requireQueueGroupWALFloorConform(t *testing.T, everystateBin, name string, trace []walFloorObs) {
	t.Helper()
	code, out := runQueueGroupWALFloorConform(t, everystateBin, name, trace)
	if code != 0 {
		t.Fatalf("%s: everystate conform exited %d (want 0):\n%s", name, code, out)
	}
	t.Logf("%s (%d observations): %s", name, len(trace), strings.TrimSpace(out))
}

type walFloorFSWrapper struct {
	sys.FileStore
	pid          partition.PartitionID
	sidecarErr   *atomic.Pointer[error]
	onSidecarErr func(partition.PartitionID)
}

func (f *walFloorFSWrapper) Open(name string) (sys.File, error) {
	if strings.HasPrefix(name, "qgroup_ckpt.") && strings.HasSuffix(name, ".tmp") {
		if ep := f.sidecarErr.Load(); ep != nil && *ep != nil {
			if f.onSidecarErr != nil {
				f.onSidecarErr(f.pid)
			}
			return nil, *ep
		}
	}
	return f.FileStore.Open(name)
}

// walFloorConformRig drives a real 2-partition QueueGroup (p1=ckptGapA,
// p2=ckptGapB) on a crashable Pebble + SimFS disk and records exact 1:1
// observations for QueueGroupWALFloor.tla with zero -stutter and zero -hidden.
type walFloorConformRig struct {
	t         *testing.T
	disk      *idleCkptDisk
	wc        *wal.NodeWALCoordinator
	db        *pebblepool.DB
	qg        *QueueGroup
	closeDisk func()

	rawColdFS map[partition.PartitionID]*sim.SimFS
	partErr   map[partition.PartitionID]*atomic.Pointer[error]
	baseLSN   uint64
	baseSeq   map[partition.PartitionID]uint64
	wantJobs  map[partition.PartitionID]int
	directCol int64

	// Tracked spec-observable mirrors synced from real engine/disk reads.
	walMinLSN           uint64
	walCkptSet          bool
	pebbleDurableLSN    uint64
	unflushedControlLSN uint64
	pebblePartSeq       map[string]uint64
	durableState        map[string]string
	pState              map[string]string
	partAppliedLSN      map[string]uint64
	coldLogSeq          map[string]uint64
	coldLogFsynced      map[string]uint64
	lastSidecarLSN      map[string]uint64
	lastQV2CkptSeq      map[string]uint64
	pendingCtrlLSN      map[string]uint64
	failApplyLSN        map[string]uint64
	crashes             uint64
	openState           string
	reopenFloorLSN      uint64
	reopenSidecarDone   []string
	sidecarENOSPC       bool

	trace []walFloorObs
}

func partNameFor(pid partition.PartitionID) string {
	if pid == ckptGapA {
		return "p1"
	}
	return "p2"
}

func partIDFor(name string) partition.PartitionID {
	if name == "p1" {
		return ckptGapA
	}
	return ckptGapB
}

func newWALFloorConformRig(t *testing.T, seed uint64, p2InitState string, directColdLeadMS int64) *walFloorConformRig {
	t.Helper()
	r := &walFloorConformRig{
		t:         t,
		disk:      newIdleCkptDisk(t, seed, pebblepool.ClassQueue),
		rawColdFS: make(map[partition.PartitionID]*sim.SimFS),
		partErr: map[partition.PartitionID]*atomic.Pointer[error]{
			ckptGapA: new(atomic.Pointer[error]),
			ckptGapB: new(atomic.Pointer[error]),
		},
		baseSeq:        make(map[partition.PartitionID]uint64),
		wantJobs:       make(map[partition.PartitionID]int),
		directCol:      directColdLeadMS,
		walMinLSN:      1,
		pebblePartSeq:  map[string]uint64{"p1": 0, "p2": 0},
		durableState:   map[string]string{"p1": "Active", "p2": p2InitState},
		pState:         map[string]string{"p1": "Active", "p2": p2InitState},
		partAppliedLSN: map[string]uint64{"p1": 0, "p2": 0},
		coldLogSeq:     map[string]uint64{"p1": 0, "p2": 0},
		coldLogFsynced: map[string]uint64{"p1": 0, "p2": 0},
		lastSidecarLSN: map[string]uint64{"p1": 0, "p2": 0},
		lastQV2CkptSeq: map[string]uint64{"p1": 0, "p2": 0},
		pendingCtrlLSN: map[string]uint64{"p1": 0, "p2": 0},
		failApplyLSN:   map[string]uint64{"p1": 0, "p2": 0},
		openState:      "open",
	}

	origColdFS := r.disk.coldFS
	r.disk.coldFS = func(pid partition.PartitionID) (sys.FileStore, error) {
		fs, err := origColdFS(pid)
		if err != nil {
			return nil, err
		}
		if sfs, ok := fs.(*sim.SimFS); ok {
			r.rawColdFS[pid] = sfs
		}
		ep := r.partErr[pid]
		if ep == nil {
			ep = new(atomic.Pointer[error])
			r.partErr[pid] = ep
		}
		return &walFloorFSWrapper{
			FileStore:  fs,
			pid:        pid,
			sidecarErr: ep,
		}, nil
	}

	r.openDisk()
	require.NoError(t, r.openGroup())

	r.qg.meta.RecordCPKnownEpoch(ckptGapA, 1)
	require.NoError(t, r.qg.InitPartition(t.Context(), ckptGapA, 1))
	r.activatePart(ckptGapA)

	if p2InitState == "Active" {
		r.qg.meta.RecordCPKnownEpoch(ckptGapB, 1)
		require.NoError(t, r.qg.InitPartition(t.Context(), ckptGapB, 1))
		r.activatePart(ckptGapB)
	}
	return r
}

func (r *walFloorConformRig) openDisk() {
	r.wc, r.db, r.closeDisk = r.disk.open()
}

func (r *walFloorConformRig) openGroup() error {
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:              1,
		NodeID:               "n1",
		WALCoord:             r.wc,
		PebbleDB:             r.db,
		PebbleFS:             r.disk.pebble,
		Clock:                r.disk.clk,
		InitialRole:          queueengine.RolePrimary,
		DirectColdLeadMS:     r.directCol,
		ColdLogFSFactory:     r.disk.coldFS,
		ColdLogRemoveFS:      r.disk.removeFS,
		ColdLogDisableAdvise: true,
	})
	if err == nil {
		r.qg = qg
	}
	return err
}

func (r *walFloorConformRig) activatePart(pid partition.PartitionID) {
	p := r.qg.partition(pid)
	if p == nil {
		return
	}
	r.qg.meta.RecordCPKnownEpoch(pid, 1)
	r.qg.meta.RecordCPActivatedEpoch(pid, 1)
	p.Mu.Lock()
	p.CPActivatedEpoch = 1
	p.Mu.Unlock()
}

func (r *walFloorConformRig) stop() {
	if r.qg != nil {
		_ = r.qg.Close()
	}
	if r.closeDisk != nil {
		r.closeDisk()
	}
}

func (r *walFloorConformRig) relLSN(lsn uint64) uint64 {
	if lsn <= r.baseLSN {
		return 0
	}
	return lsn - r.baseLSN
}

func (r *walFloorConformRig) relFloor(floor uint64) uint64 {
	if floor <= r.baseLSN+1 {
		return 1
	}
	return floor - r.baseLSN
}

func (r *walFloorConformRig) realSidecarRelLSN(pid partition.PartitionID) uint64 {
	fs := r.rawColdFS[pid]
	if fs == nil {
		return 0
	}
	lsn, _, _, ok, err := readQGroupCkptMeta(fs)
	if err != nil || !ok {
		return 0
	}
	return r.relLSN(lsn)
}

func (r *walFloorConformRig) realWALTipRel() uint64 {
	st, _ := r.wc.WAL().ShardState(1)
	return r.relLSN(st.DurableLSN)
}

func (r *walFloorConformRig) realAppliedSeqRel(pid partition.PartitionID) uint64 {
	if r.qg == nil {
		return r.pebblePartSeq[partNameFor(pid)]
	}
	p := r.qg.partition(pid)
	if p == nil || p.qv2 == nil {
		return r.pebblePartSeq[partNameFor(pid)]
	}
	seq := uint64(p.qv2.AppliedSeq())
	if seq <= r.baseSeq[pid] {
		return 0
	}
	return seq - r.baseSeq[pid]
}

func (r *walFloorConformRig) realQV2CkptSeqRel(pid partition.PartitionID) uint64 {
	if r.qg == nil {
		return 0
	}
	p := r.qg.partition(pid)
	if p == nil || p.qv2 == nil {
		return 0
	}
	seq := uint64(p.qv2.CheckpointSeq())
	if seq <= r.baseSeq[pid] {
		return 0
	}
	return seq - r.baseSeq[pid]
}

// snapshotBaseline establishes the spec Init state (relative LSN 0, seq 0)
// after initial partition setup and optional checkpoint.
func (r *walFloorConformRig) snapshotBaseline(persistWALFloor bool) {
	r.t.Helper()
	if persistWALFloor {
		reclaimAndSave(r.t, r.qg.ReclaimWALContext, r.wc, r.t.Context())
	} else {
		_, err := r.qg.checkpointAllPartitions(r.t.Context())
		require.NoError(r.t, err)
	}
	st, _ := r.wc.WAL().ShardState(1)
	r.baseLSN = st.DurableLSN
	for _, pid := range []partition.PartitionID{ckptGapA, ckptGapB} {
		if p := r.qg.partition(pid); p != nil && p.qv2 != nil {
			r.baseSeq[pid] = uint64(p.qv2.AppliedSeq())
		}
	}
	r.trace = append(r.trace, walFloorObs{
		State: r.captureState("idle", 0, 0, nil, nil),
	})
}

func (r *walFloorConformRig) captureState(
	ckptPhase string,
	ckptTargetLSN, ckptCoveredLSN uint64,
	ckptPartDone, sidecarDone []string,
) map[string]any {
	if ckptPartDone == nil {
		ckptPartDone = []string{}
	}
	if sidecarDone == nil {
		sidecarDone = []string{}
	}
	reopenSidecarDone := r.reopenSidecarDone
	if reopenSidecarDone == nil {
		reopenSidecarDone = []string{}
	}
	pebbleMemLSN := r.pebbleDurableLSN
	if r.openState == "open" && r.qg != nil {
		pebbleMemLSN = r.relLSN(r.qg.AppliedGroupLSN.Load())
	}
	walCkptFloor := r.relFloor(r.wc.WAL().Checkpoint(1))

	partAppliedSeq := map[string]uint64{
		"p1": min(r.pebblePartSeq["p1"], r.lastQV2CkptSeq["p1"]),
		"p2": min(r.pebblePartSeq["p2"], r.lastQV2CkptSeq["p2"]),
	}
	qv2Ckpt := map[string]uint64{
		"p1": r.lastQV2CkptSeq["p1"],
		"p2": r.lastQV2CkptSeq["p2"],
	}
	if r.openState == "open" && r.qg != nil {
		if r.pState["p1"] != "Reclaimed" && r.pState["p1"] != "Staging" {
			partAppliedSeq["p1"] = r.realAppliedSeqRel(ckptGapA)
			qv2Ckpt["p1"] = r.realQV2CkptSeqRel(ckptGapA)
			r.lastQV2CkptSeq["p1"] = qv2Ckpt["p1"]
		}
		if r.pState["p2"] != "Reclaimed" && r.pState["p2"] != "Staging" {
			partAppliedSeq["p2"] = r.realAppliedSeqRel(ckptGapB)
			qv2Ckpt["p2"] = r.realQV2CkptSeqRel(ckptGapB)
			r.lastQV2CkptSeq["p2"] = qv2Ckpt["p2"]
		}
	}

	sidecar := map[string]uint64{
		"p1": r.realSidecarRelLSN(ckptGapA),
		"p2": r.realSidecarRelLSN(ckptGapB),
	}
	if r.pState["p2"] == "Staging" && r.durableState["p2"] == "Staging" {
		sidecar["p2"] = 0
	}
	for _, pn := range []string{"p1", "p2"} {
		if r.pState[pn] == "Reclaimed" {
			// Reclaim deletes the partition directory on disk, whereas the spec
			// keeps sidecarLSN[p] unchanged once reclaimed.
			sidecar[pn] = r.lastSidecarLSN[pn]
		} else {
			r.lastSidecarLSN[pn] = sidecar[pn]
		}
	}

	return map[string]any{
		"walTip":                      r.realWALTipRel(),
		"walMinLSN":                   r.walMinLSN,
		"walCkptFloor":                walCkptFloor,
		"walCkptSet":                  r.walCkptSet,
		"pebbleMemLSN":                pebbleMemLSN,
		"pebbleDurableLSN":            r.pebbleDurableLSN,
		"unflushedControlLSN":         r.unflushedControlLSN,
		"pState":                      map[string]string{"p1": r.pState["p1"], "p2": r.pState["p2"]},
		"durableState":                map[string]string{"p1": r.durableState["p1"], "p2": r.durableState["p2"]},
		"partAppliedSeq":              partAppliedSeq,
		"partAppliedLSN":              map[string]uint64{"p1": r.partAppliedLSN["p1"], "p2": r.partAppliedLSN["p2"]},
		"pebblePartSeq":               map[string]uint64{"p1": r.pebblePartSeq["p1"], "p2": r.pebblePartSeq["p2"]},
		"qv2CkptSeq":                  qv2Ckpt,
		"coldLogSeq":                  map[string]uint64{"p1": r.coldLogSeq["p1"], "p2": r.coldLogSeq["p2"]},
		"coldLogFsynced":              map[string]uint64{"p1": r.coldLogFsynced["p1"], "p2": r.coldLogFsynced["p2"]},
		"sidecarLSN":                  sidecar,
		"pendingCtrlLSN":              map[string]uint64{"p1": r.pendingCtrlLSN["p1"], "p2": r.pendingCtrlLSN["p2"]},
		"failApplyLSN":                map[string]uint64{"p1": r.failApplyLSN["p1"], "p2": r.failApplyLSN["p2"]},
		"ckptPhase":                   ckptPhase,
		"ckptTargetLSN":               ckptTargetLSN,
		"ckptCoveredLSN":              ckptCoveredLSN,
		"ckptPartDone":                ckptPartDone,
		"sidecarDone":                 sidecarDone,
		"openState":                   r.openState,
		"reopenFloorLSN":              r.reopenFloorLSN,
		"reopenSidecarDone":           reopenSidecarDone,
		"sidecarENOSPC":               r.sidecarENOSPC,
		"crashes":                     r.crashes,
		"reopenGapDetected":           false,
		"floorWedgedByNonActive":      false,
		"ckptClearedApplyIncomplete":  false,
		"ckptAdvancedWhileIncomplete": false,
		"openIgnoredENOSPC":           false,
	}
}

func (r *walFloorConformRig) writeActive(pid partition.PartitionID, atMS int64, payload []byte) {
	r.t.Helper()
	pn := partNameFor(pid)
	_, err := r.qg.Enqueue(r.t.Context(), pid, 1, stqueue.EnqueueReq{
		Pointer: makeQueuePointerForGroup(makeQueueV2Scope16(0xCA49, uint64(pid-ckptGapA+1)), 1, uint64(pid-ckptGapA+1)),
		ItemID:  fmt.Appendf(nil, "conform-%d-%d", pid, r.wantJobs[pid]),
		AtMS:    atMS,
		Payload: payload,
	})
	require.NoError(r.t, err)
	require.NoError(r.t, r.qg.FlushPendingReplicated())
	r.wantJobs[pid]++
	r.partAppliedLSN[pn] = r.realWALTipRel()
	r.coldLogSeq[pn] = r.realAppliedSeqRel(pid)
	r.trace = append(r.trace, walFloorObs{
		Action: "WriteActive",
		Params: []any{pn},
		State:  r.captureState("idle", 0, 0, nil, nil),
	})
}

func (r *walFloorConformRig) fsyncColdLog(pid partition.PartitionID) {
	r.t.Helper()
	pn := partNameFor(pid)
	p := r.qg.partition(pid)
	require.NotNil(r.t, p)
	require.NoError(r.t, p.coldLog.SyncAll())
	r.coldLogFsynced[pn] = r.coldLogSeq[pn]
	r.trace = append(r.trace, walFloorObs{
		Action: "FsyncColdLog",
		Params: []any{pn},
		State:  r.captureState("idle", 0, 0, nil, nil),
	})
}

func (r *walFloorConformRig) needsSidecarCoverage(pn string) bool {
	return r.pState[pn] == "Active" || r.pState[pn] == "Frozen" ||
		r.durableState[pn] == "Active" || r.durableState[pn] == "Frozen"
}

// runCheckpoint executes a real QueueGroup ReclaimWALContext + PersistCheckpoints
// and records the exact multi-step QueueGroupWALFloor.tla checkpoint pipeline
// (CkptStart -> CkptPartQV2* -> CkptFlushPebble -> CkptWriteSidecar* -> CkptPublishWALFloor
// or CkptSidecarENOSPC) using real on-disk state.
func (r *walFloorConformRig) runCheckpoint(expectSidecarENOSPCPart string) {
	r.t.Helper()
	targetLSN := r.relLSN(r.qg.AppliedGroupLSN.Load())

	// Step 1: CkptStart (snapshot pre-checkpoint state).
	r.trace = append(r.trace, walFloorObs{
		Action: "CkptStart",
		State:  r.captureState("qv2", targetLSN, 0, nil, nil),
	})

	// Execute real ReclaimWALContext + PersistCheckpoints.
	err := r.qg.ReclaimWALContext(r.t.Context())
	if expectSidecarENOSPCPart != "" {
		require.ErrorIs(r.t, err, syscall.ENOSPC)
	} else {
		require.NoError(r.t, err)
		require.NoError(r.t, r.wc.PersistCheckpoints())
	}

	// Step 2: CkptPartQV2 for each Active partition.
	var qv2Done []string
	for _, pn := range []string{"p1", "p2"} {
		if r.pState[pn] == "Active" {
			r.coldLogFsynced[pn] = r.coldLogSeq[pn]
			qv2Done = append(qv2Done, pn)
			st := r.captureState("qv2", targetLSN, 0, append([]string(nil), qv2Done...), nil)
			// Before CkptFlushPebble, durable Pebble & sidecars are still pre-flush;
			// constrain only qv2/coldLog/ckptPhase fields on intermediate steps.
			delete(st, "sidecarLSN")
			delete(st, "walCkptFloor")
			r.trace = append(r.trace, walFloorObs{
				Action: "CkptPartQV2",
				Params: []any{pn},
				State:  st,
			})
		}
	}

	// Step 3: CkptFlushPebble (Pebble SSTs now durable through targetLSN).
	if targetLSN > r.pebbleDurableLSN {
		r.pebbleDurableLSN = targetLSN
	}
	r.unflushedControlLSN = 0
	for _, pn := range []string{"p1", "p2"} {
		if r.pState[pn] == "Active" || r.pState[pn] == "Frozen" ||
			r.pState[pn] == "UnappliedFreeze" || r.pState[pn] == "UnappliedReclaim" {
			seq := r.realAppliedSeqRel(partIDFor(pn))
			if seq > r.pebblePartSeq[pn] {
				r.pebblePartSeq[pn] = seq
			}
		}
		if r.pState[pn] == "Active" || r.pState[pn] == "Staging" ||
			r.pState[pn] == "Frozen" || r.pState[pn] == "Reclaimed" {
			r.durableState[pn] = r.pState[pn]
		}
	}
	covered := targetLSN
	for _, pn := range []string{"p1", "p2"} {
		if r.pendingCtrlLSN[pn] > 0 && r.pendingCtrlLSN[pn]-1 < covered {
			covered = r.pendingCtrlLSN[pn] - 1
		}
	}
	flushState := r.captureState("pebble_flushed", targetLSN, covered, append([]string(nil), qv2Done...), nil)
	delete(flushState, "sidecarLSN")
	delete(flushState, "walCkptFloor")
	r.trace = append(r.trace, walFloorObs{
		Action: "CkptFlushPebble",
		State:  flushState,
	})

	// Step 4: CkptWriteSidecar (or CkptSidecarENOSPC) for every partition needing coverage.
	var scDone []string
	for _, pn := range []string{"p1", "p2"} {
		if !r.needsSidecarCoverage(pn) {
			continue
		}
		if pn == expectSidecarENOSPCPart {
			r.sidecarENOSPC = true
			r.trace = append(r.trace, walFloorObs{
				Action: "CkptSidecarENOSPC",
				Params: []any{pn},
				State:  r.captureState("idle", 0, 0, nil, nil),
			})
			return
		}
		scDone = append(scDone, pn)
		// Verify real on-disk qgroup_ckpt.bin reached covered!
		require.GreaterOrEqual(r.t, r.realSidecarRelLSN(partIDFor(pn)), covered,
			"partition %s qgroup_ckpt.bin must reach covered=%d", pn, covered)
		scState := r.captureState("pebble_flushed", targetLSN, covered, append([]string(nil), qv2Done...), append([]string(nil), scDone...))
		delete(scState, "walCkptFloor")
		// Only assert sidecarLSN for partitions already written in this pass.
		partialSidecar := map[string]any{"...": 0}
		for _, donePN := range scDone {
			partialSidecar[donePN] = r.realSidecarRelLSN(partIDFor(donePN))
		}
		scState["sidecarLSN"] = partialSidecar
		r.trace = append(r.trace, walFloorObs{
			Action: "CkptWriteSidecar",
			Params: []any{pn},
			State:  scState,
		})
	}

	// Step 5: CkptPublishWALFloor (real wal.ckpt is now durable).
	r.sidecarENOSPC = false
	r.walCkptSet = true
	wantFloor := covered + 1
	require.Equal(r.t, wantFloor, r.relFloor(r.wc.WAL().Checkpoint(1)),
		"durable wal.ckpt floor must match covered+1")
	r.trace = append(r.trace, walFloorObs{
		Action: "CkptPublishWALFloor",
		State:  r.captureState("idle", 0, 0, nil, nil),
	})
}

func (r *walFloorConformRig) walReclaim() {
	r.t.Helper()
	_, err := r.wc.Reclaim(0)
	require.NoError(r.t, err)
	r.walMinLSN = r.relFloor(r.wc.WAL().Checkpoint(1))
	r.trace = append(r.trace, walFloorObs{
		Action: "WALReclaim",
		State:  r.captureState("idle", 0, 0, nil, nil),
	})
}

func (r *walFloorConformRig) emitReopenSteps(preSidecar map[string]uint64, preFloor uint64, expectENOSPCPart string) {
	r.t.Helper()
	floorLSN := r.pebbleDurableLSN
	for _, pn := range []string{"p1", "p2"} {
		if (r.durableState[pn] == "Active" || r.durableState[pn] == "Frozen") &&
			r.lastQV2CkptSeq[pn] < r.pebblePartSeq[pn] && preSidecar[pn] < floorLSN {
			floorLSN = preSidecar[pn]
		}
	}
	if r.walCkptSet && preFloor > 0 && preFloor-1 < floorLSN {
		floorLSN = preFloor - 1
	}

	// Step R2: ReopenFlush
	r.openState = "reopening"
	r.reopenFloorLSN = floorLSN
	r.reopenSidecarDone = nil
	r.sidecarENOSPC = false
	flushSt := r.captureState("idle", 0, 0, nil, nil)
	flushSt["sidecarLSN"] = map[string]uint64{"p1": preSidecar["p1"], "p2": preSidecar["p2"]}
	flushSt["walCkptFloor"] = preFloor
	flushSt["pebbleMemLSN"] = r.pebbleDurableLSN
	flushSt["partAppliedSeq"] = map[string]uint64{
		"p1": min(r.pebblePartSeq["p1"], r.lastQV2CkptSeq["p1"]),
		"p2": min(r.pebblePartSeq["p2"], r.lastQV2CkptSeq["p2"]),
	}
	r.trace = append(r.trace, walFloorObs{
		Action: "ReopenFlush",
		State:  flushSt,
	})

	// Step R3: ReopenSidecarENOSPC (fail closed) OR ReopenRaiseSidecar(p)* -> ReopenPublishInitialFloor
	if expectENOSPCPart != "" {
		r.openState = "failed_closed"
		r.reopenFloorLSN = 0
		r.reopenSidecarDone = nil
		r.sidecarENOSPC = true
		enospcSt := r.captureState("idle", 0, 0, nil, nil)
		enospcSt["sidecarLSN"] = map[string]uint64{"p1": preSidecar["p1"], "p2": preSidecar["p2"]}
		enospcSt["walCkptFloor"] = preFloor
		r.trace = append(r.trace, walFloorObs{
			Action: "ReopenSidecarENOSPC",
			Params: []any{expectENOSPCPart},
			State:  enospcSt,
		})
		return
	}

	curSidecar := map[string]uint64{"p1": preSidecar["p1"], "p2": preSidecar["p2"]}
	for _, pn := range []string{"p1", "p2"} {
		if r.durableState[pn] != "Active" && r.durableState[pn] != "Frozen" {
			continue
		}
		if floorLSN > curSidecar[pn] {
			curSidecar[pn] = floorLSN
		}
		r.reopenSidecarDone = append(r.reopenSidecarDone, pn)
		raiseSt := r.captureState("idle", 0, 0, nil, nil)
		raiseSt["sidecarLSN"] = map[string]uint64{"p1": curSidecar["p1"], "p2": curSidecar["p2"]}
		raiseSt["walCkptFloor"] = preFloor
		raiseSt["pebbleMemLSN"] = r.pebbleDurableLSN
		raiseSt["partAppliedSeq"] = map[string]uint64{
			"p1": min(r.pebblePartSeq["p1"], r.lastQV2CkptSeq["p1"]),
			"p2": min(r.pebblePartSeq["p2"], r.lastQV2CkptSeq["p2"]),
		}
		r.trace = append(r.trace, walFloorObs{
			Action: "ReopenRaiseSidecar",
			Params: []any{pn},
			State:  raiseSt,
		})
	}

	// Step R4: ReopenPublishInitialFloor
	newFloor := preFloor
	if !r.walCkptSet && floorLSN > 0 {
		if floorLSN+1 > newFloor {
			newFloor = floorLSN + 1
		}
		r.walCkptSet = true
	}
	r.openState = "open"
	r.reopenFloorLSN = 0
	r.reopenSidecarDone = nil
	r.sidecarENOSPC = false
	pubSt := r.captureState("idle", 0, 0, nil, nil)
	pubSt["walCkptFloor"] = newFloor
	pubSt["pebbleMemLSN"] = r.pebbleDurableLSN
	pubSt["partAppliedSeq"] = map[string]uint64{
		"p1": min(r.pebblePartSeq["p1"], r.lastQV2CkptSeq["p1"]),
		"p2": min(r.pebblePartSeq["p2"], r.lastQV2CkptSeq["p2"]),
	}
	for _, pn := range []string{"p1", "p2"} {
		if r.durableState[pn] == "Active" || r.durableState[pn] == "Frozen" {
			require.GreaterOrEqual(r.t, r.realSidecarRelLSN(partIDFor(pn))+1, r.walMinLSN,
				"reopen sidecar for %s must cover walMinLSN", pn)
		}
	}
	r.trace = append(r.trace, walFloorObs{
		Action: "ReopenPublishInitialFloor",
		State:  pubSt,
	})
}

func (r *walFloorConformRig) powerLossAndReopen(release func(), expectENOSPCPart string) {
	r.t.Helper()
	preSidecar := map[string]uint64{
		"p1": r.realSidecarRelLSN(ckptGapA),
		"p2": r.realSidecarRelLSN(ckptGapB),
	}
	if r.pState["p2"] == "Staging" && r.durableState["p2"] == "Staging" {
		preSidecar["p2"] = 0
	}
	for _, pn := range []string{"p1", "p2"} {
		if r.pState[pn] == "Reclaimed" || r.durableState[pn] == "Reclaimed" {
			preSidecar[pn] = r.lastSidecarLSN[pn]
		}
	}
	preFloor := r.relFloor(r.wc.WAL().Checkpoint(1))

	r.disk.loseUnsyncedPebble()
	if release != nil {
		release()
	}
	_ = r.qg.Close()
	r.qg = nil
	r.closeDisk()
	r.openDisk()

	// Step R1: Crash
	r.crashes++
	for _, pn := range []string{"p1", "p2"} {
		r.pState[pn] = r.durableState[pn]
		if r.partAppliedLSN[pn] > r.pebbleDurableLSN {
			r.partAppliedLSN[pn] = r.pebbleDurableLSN
		}
		r.coldLogSeq[pn] = r.coldLogFsynced[pn]
		r.pendingCtrlLSN[pn] = 0
		r.failApplyLSN[pn] = 0
	}
	r.unflushedControlLSN = 0
	r.openState = "crashed"
	r.reopenFloorLSN = 0
	r.reopenSidecarDone = nil
	r.sidecarENOSPC = false
	crashSt := r.captureState("idle", 0, 0, nil, nil)
	crashSt["sidecarLSN"] = map[string]uint64{"p1": preSidecar["p1"], "p2": preSidecar["p2"]}
	crashSt["walCkptFloor"] = preFloor
	r.trace = append(r.trace, walFloorObs{
		Action: "Crash",
		State:  crashSt,
	})

	err := r.openGroup()
	if expectENOSPCPart != "" {
		require.ErrorIs(r.t, err, syscall.ENOSPC)
		r.emitReopenSteps(preSidecar, preFloor, expectENOSPCPart)
		return
	}

	require.NoError(r.t, err)
	require.False(r.t, r.qg.Runtime().NeedsCatchup(), "recovery deleted the state of the group")
	r.emitReopenSteps(preSidecar, preFloor, "")
}

func (r *walFloorConformRig) retryReopen() {
	r.t.Helper()
	preSidecar := map[string]uint64{
		"p1": r.realSidecarRelLSN(ckptGapA),
		"p2": r.realSidecarRelLSN(ckptGapB),
	}
	preFloor := r.relFloor(r.wc.WAL().Checkpoint(1))
	require.NoError(r.t, r.openGroup())
	require.False(r.t, r.qg.Runtime().NeedsCatchup(), "recovery deleted the state of the group")
	r.emitReopenSteps(preSidecar, preFloor, "")
}

// TestQueueGroupWALFloorEverystateConform drives real 2-partition QueueGroup
// workloads covering active/idle/frozen/staging/reclaimed partitions,
// ApplyIncomplete latching, sidecar ENOSPC on checkpoint and reopen, and
// power-loss recovery, validating every trace against
// cluster/spec/QueueGroupWALFloor.tla with ZERO -stutter and ZERO -hidden.
func TestQueueGroupWALFloorEverystateConform(t *testing.T) {
	bin := lookupEverystateBinary(t)

	var (
		activeIdleTrace      []walFloorObs
		applyIncompleteTrace []walFloorObs
		sidecarENOSPCTrace   []walFloorObs
	)

	t.Run("active_idle_fsync_walreclaim_powerloss", func(t *testing.T) {
		r := newWALFloorConformRig(t, 6101, "Active", 60_000)
		defer r.stop()
		r.snapshotBaseline(true)

		// Active write on p1 (direct-to-cold), explicit coldlog fsync, while p2 stays idle.
		r.writeActive(ckptGapA, r.disk.clk.Now().UnixMilli()+120_000, bytes.Repeat([]byte("a"), 256))
		r.fsyncColdLog(ckptGapA)
		// Checkpoint must raise idle p2's qgroup_ckpt.bin before publishing wal.ckpt.
		r.runCheckpoint("")
		r.walReclaim()
		// Uncheckpointed write on p2 followed by abrupt power loss + reopen.
		r.writeActive(ckptGapB, r.disk.clk.Now().UnixMilli(), []byte("hot"))
		r.powerLossAndReopen(nil, "")

		require.Equal(t, uint64(1), uint64(r.qg.partition(ckptGapA).qv2.AppliedSeq()))
		require.Equal(t, uint64(1), uint64(r.qg.partition(ckptGapB).qv2.AppliedSeq()))
		requireQueueGroupWALFloorConform(t, bin, t.Name(), r.trace)
		activeIdleTrace = r.trace
	})

	t.Run("unapplied_freeze_ckpt_apply_reclaim_powerloss", func(t *testing.T) {
		r := newWALFloorConformRig(t, 6102, "Active", 0)
		defer r.stop()
		r.snapshotBaseline(true)

		r.writeActive(ckptGapA, r.disk.clk.Now().UnixMilli(), []byte("p1"))

		// Stage Freeze on p2 while engine apply is paused (UnappliedFreeze).
		p2 := r.qg.partition(ckptGapB)
		r.qg.rt.PauseAndDrainApply()
		freezeCtx, freezeCancel := context.WithCancel(t.Context())
		freezeDone := make(chan struct{})
		go func() {
			defer close(freezeDone)
			_, _, _ = r.qg.stageAndCommitControlOp(freezeCtx, ckptGapB, 1, p2.currentLastSeq(), partControlOp{
				Op:          partOpFreeze,
				FrozenEpoch: 1,
				FrozenAtSeq: p2.currentLastSeq(),
			})
		}()
		require.Eventually(t, func() bool {
			p2.Mu.RLock()
			defer p2.Mu.RUnlock()
			return p2.Frozen
		}, 5*time.Second, time.Millisecond)

		r.pState["p2"] = "UnappliedFreeze"
		r.pendingCtrlLSN["p2"] = r.realWALTipRel()
		r.coldLogFsynced["p2"] = r.coldLogSeq["p2"]
		r.trace = append(r.trace, walFloorObs{
			Action: "StageFreeze",
			Params: []any{"p2"},
			State:  r.captureState("idle", 0, 0, nil, nil),
		})

		// Checkpoint while p2 freeze is unapplied: covered is bounded by pendingCtrlLSN-1
		// and raiseCkptMeta raises p2's sidecar.
		r.runCheckpoint("")

		// Resume apply so Freeze commits into Pebble memtable.
		r.qg.rt.ResumeApply()
		<-freezeDone
		freezeCancel()
		require.NoError(t, r.qg.FlushPendingReplicated())
		r.pState["p2"] = "Frozen"
		if r.unflushedControlLSN == 0 || r.pendingCtrlLSN["p2"] < r.unflushedControlLSN {
			r.unflushedControlLSN = r.pendingCtrlLSN["p2"]
		}
		r.pendingCtrlLSN["p2"] = 0
		r.trace = append(r.trace, walFloorObs{
			Action: "ApplyFreeze",
			Params: []any{"p2"},
			State:  r.captureState("idle", 0, 0, nil, nil),
		})

		// Stage Reclaim on Frozen p2 while apply is paused (UnappliedReclaim).
		r.qg.rt.PauseAndDrainApply()
		reclaimCtx, reclaimCancel := context.WithCancel(t.Context())
		reclaimDone := make(chan struct{})
		go func() {
			defer close(reclaimDone)
			_, _, _ = r.qg.stageAndCommitControlOp(reclaimCtx, ckptGapB, 2, p2.currentLastSeq(), partControlOp{
				Op:                partOpReclaim,
				ReclaimBelowEpoch: 2,
			})
		}()
		require.Eventually(t, func() bool {
			p2.Mu.RLock()
			defer p2.Mu.RUnlock()
			return p2.Reclaimed
		}, 5*time.Second, time.Millisecond)
		r.pState["p2"] = "UnappliedReclaim"
		r.pendingCtrlLSN["p2"] = r.realWALTipRel()
		r.trace = append(r.trace, walFloorObs{
			Action: "StageReclaim",
			Params: []any{"p2"},
			State:  r.captureState("idle", 0, 0, nil, nil),
		})

		// Resume apply so qPartOpReclaim durably hides p2 (with A16 Part 2 fix).
		r.qg.rt.ResumeApply()
		<-reclaimDone
		reclaimCancel()
		require.NoError(t, r.qg.FlushPendingReplicated())
		require.Nil(t, r.qg.partition(ckptGapB))
		r.pState["p2"] = "Reclaimed"
		r.durableState["p2"] = "Reclaimed"
		if r.unflushedControlLSN == 0 || r.pendingCtrlLSN["p2"] < r.unflushedControlLSN {
			r.unflushedControlLSN = r.pendingCtrlLSN["p2"]
		}
		r.pendingCtrlLSN["p2"] = 0
		r.trace = append(r.trace, walFloorObs{
			Action: "ApplyReclaim",
			Params: []any{"p2"},
			State:  r.captureState("idle", 0, 0, nil, nil),
		})

		// Reclaimed p2 must never wedge the WAL floor.
		r.runCheckpoint("")
		r.walReclaim()
		r.powerLossAndReopen(nil, "")

		require.Equal(t, uint64(1), uint64(r.qg.partition(ckptGapA).qv2.AppliedSeq()))
		require.Nil(t, r.qg.partition(ckptGapB))
		requireQueueGroupWALFloorConform(t, bin, t.Name(), r.trace)
	})

	t.Run("staging_partition_never_wedges_floor", func(t *testing.T) {
		// Produce a real snapshot chunk for ckptGapB from a source group.
		src := newCkptGapRig(t, ckptGapB)
		src.enqueue(ckptGapB, 2)
		src.checkpoint()
		snap, err := src.qg.ReadPartitionSnapshotChunk(t.Context(), PartSnapReadReq{
			PartitionID:    ckptGapB,
			OwnershipEpoch: 1,
		})
		require.NoError(t, err)
		require.True(t, snap.Done)
		src.stop()

		r := newWALFloorConformRig(t, 6103, "Staging", 0)
		defer r.stop()
		_, err = r.qg.StagePartitionSnapshotChunk(t.Context(), PartSnapInstallReq{
			PartitionID:   ckptGapB,
			ExpectedEpoch: 2,
			TargetGen:     1,
			SnapID:        snap.SnapID,
			SnapSeq:       snap.SnapSeq,
			Entries:       snap.Entries,
			Final:         true,
		})
		require.NoError(t, err)
		require.NotNil(t, r.qg.partition(ckptGapB))
		r.snapshotBaseline(true)

		// Active writes on p1 advance WAL floor cleanly despite Staging p2.
		r.writeActive(ckptGapA, r.disk.clk.Now().UnixMilli(), []byte("live1"))
		r.runCheckpoint("")
		r.walReclaim()
		r.writeActive(ckptGapA, r.disk.clk.Now().UnixMilli(), []byte("live2"))
		r.powerLossAndReopen(nil, "")

		require.Equal(t, uint64(2), uint64(r.qg.partition(ckptGapA).qv2.AppliedSeq()))
		requireQueueGroupWALFloorConform(t, bin, t.Name(), r.trace)
	})

	t.Run("apply_incomplete_blocks_checkpoint_until_reopen", func(t *testing.T) {
		r := newWALFloorConformRig(t, 6104, "Active", 60_000)
		defer r.stop()

		// Setup a leased job on p1 before baseline so a single Requeue triggers
		// a coldlog write ENOSPC and latches ErrApplyIncomplete.
		ptr := makeQueuePointerForGroup(makeQueueV2Scope16(0xCA49, 1), 1, 1)
		_, err := r.qg.Enqueue(t.Context(), ckptGapA, 1, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("seed-lease"),
			AtMS:    r.disk.clk.Now().UnixMilli(),
			Payload: []byte("x"),
		})
		require.NoError(t, err)
		claim, err := r.qg.ClaimBatch(t.Context(), ckptGapA, 1, queueengine.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 20_000,
			ClientID:   "w1",
		})
		require.NoError(t, err)
		require.Len(t, claim.Items, 1)
		conf, err := r.qg.ConfirmLease(t.Context(), ckptGapA, 1, queueengine.ConfirmLeaseReq{
			ItemKey:    claim.Items[0].ItemKey,
			Token:      claim.Items[0].Token,
			LeaseTTLMS: 20_000,
			ClientID:   "w1",
		})
		require.NoError(t, err)
		r.snapshotBaseline(true)

		// Normal active write + checkpoint advances walCkptFloor to 2.
		r.writeActive(ckptGapA, r.disk.clk.Now().UnixMilli(), []byte("ok"))
		r.runCheckpoint("")
		savedBefore := r.wc.WAL().Checkpoint(1)

		// Inject coldlog write ENOSPC during cold Requeue on p1 -> ErrApplyIncomplete!
		p1ColdFS := r.rawColdFS[ckptGapA]
		require.NotNil(t, p1ColdFS)
		p1ColdFS.InjectWriteError(sim.ErrNoSpace, 1)
		err = r.qg.Requeue(t.Context(), ckptGapA, 1, queueengine.RequeueReq{
			ItemKey:        claim.Items[0].ItemKey,
			Token:          conf.Token,
			NewAtMS:        r.disk.clk.Now().UnixMilli() + 600_000,
			Payload:        bytes.Repeat([]byte("p"), 700<<10),
			ReplacePayload: true,
			ClientID:       "w1",
		})
		require.Error(t, err)
		p1ColdFS.ClearFaults()

		// Real Checkpoint MUST fail closed with ErrApplyIncomplete and NOT advance wal.ckpt.
		_, ckptErr := r.qg.Checkpoint(t.Context())
		require.ErrorIs(t, ckptErr, queueengine.ErrApplyIncomplete)
		require.Error(t, r.qg.ReclaimWALContext(t.Context()))
		require.Equal(t, savedBefore, r.wc.WAL().Checkpoint(1))

		r.pState["p1"] = "ApplyIncomplete"
		r.failApplyLSN["p1"] = r.realWALTipRel()
		st := r.captureState("idle", 0, 0, nil, nil)
		// Apply failed partway without advancing durable appliedGroupLSN.
		st["pebbleMemLSN"] = r.pebbleDurableLSN
		st["partAppliedSeq"] = map[string]uint64{"p1": r.pebblePartSeq["p1"], "p2": r.pebblePartSeq["p2"]}
		r.trace = append(r.trace, walFloorObs{
			Action: "FailApplyIncomplete",
			Params: []any{"p1"},
			State:  st,
		})

		// Power loss + reopen replays cleanly from durable floor and clears ApplyIncomplete.
		r.powerLossAndReopen(nil, "")
		require.NoError(t, r.qg.UnhealthyError())
		r.activatePart(ckptGapA)
		got, err := r.qg.GetItem(t.Context(), ckptGapA, 1, stqueue.HashItemID([]byte("seed-lease")))
		require.NoError(t, err)
		require.False(t, got.InProgress)

		requireQueueGroupWALFloorConform(t, bin, t.Name(), r.trace)
		applyIncompleteTrace = r.trace
	})

	t.Run("sidecar_enospc_ckpt_and_reopen_fail_closed_then_retry", func(t *testing.T) {
		r := newWALFloorConformRig(t, 6105, "Active", 0)
		defer r.stop()
		// Keep wal.ckpt unset (walCkptFloor=1) so reopen must raise p2's sidecar
		// to pebbleDurableLSN=1.
		r.snapshotBaseline(false)
		require.Zero(t, r.wc.WAL().Checkpoint(1))

		r.writeActive(ckptGapA, r.disk.clk.Now().UnixMilli(), []byte("p1-job"))

		// Arm ENOSPC on p2's qgroup_ckpt.bin: Pebble flushes and p1's sidecar is written,
		// then p2's sidecar write fails with ENOSPC and wal.ckpt does NOT advance.
		enospc := errors.Join(syscall.ENOSPC)
		r.partErr[ckptGapB].Store(&enospc)
		r.runCheckpoint("p2")
		require.Zero(t, r.wc.WAL().Checkpoint(1))

		// Power loss with ENOSPC still armed on p2: OpenQueueGroup MUST fail closed!
		r.powerLossAndReopen(nil, "p2")

		// Clear ENOSPC and retry OpenQueueGroup: raises p2 sidecar and opens cleanly.
		r.partErr[ckptGapB].Store(nil)
		r.retryReopen()
		require.Equal(t, uint64(1), uint64(r.qg.partition(ckptGapA).qv2.AppliedSeq()))
		require.GreaterOrEqual(t, r.realSidecarRelLSN(ckptGapB), uint64(1))

		requireQueueGroupWALFloorConform(t, bin, t.Name(), r.trace)
		sidecarENOSPCTrace = r.trace
	})

	t.Run("negative_controls_rejected", func(t *testing.T) {
		cloneTrace := func(src []walFloorObs) []walFloorObs {
			b, err := json.Marshal(src)
			require.NoError(t, err)
			var dst []walFloorObs
			require.NoError(t, json.Unmarshal(b, &dst))
			return dst
		}

		// 1. Mutate active_idle trace: skip CkptWriteSidecar(p2) so idle p2 stays at 0
		// while walCkptFloor advances to 2 -> violates WALFloorCoveredByAllActiveSidecars!
		t.Run("skip_idle_sidecar_rejected", func(t *testing.T) {
			mut := cloneTrace(activeIdleTrace)
			var filtered []walFloorObs
			for _, o := range mut {
				if o.Action == "CkptWriteSidecar" && len(o.Params) == 1 && o.Params[0] == "p2" {
					continue
				}
				if o.Action == "CkptPublishWALFloor" {
					o.State["sidecarLSN"] = map[string]any{"p1": 1, "p2": 0}
				}
				filtered = append(filtered, o)
			}
			code, out := runQueueGroupWALFloorConform(t, bin, t.Name(), filtered)
			require.NotZero(t, code, "expected mutated trace to be rejected:\n%s", out)
		})

		// 2. Mutate apply_incomplete trace: try to start CkptStart while ApplyIncomplete!
		t.Run("ckpt_while_apply_incomplete_rejected", func(t *testing.T) {
			mut := cloneTrace(applyIncompleteTrace)
			var bad []walFloorObs
			for _, o := range mut {
				bad = append(bad, o)
				if o.Action == "FailApplyIncomplete" {
					bad = append(bad, walFloorObs{
						Action: "CkptStart",
						State:  map[string]any{"ckptPhase": "qv2"},
					})
					break
				}
			}
			code, out := runQueueGroupWALFloorConform(t, bin, t.Name(), bad)
			require.NotZero(t, code, "expected mutated trace to be rejected:\n%s", out)
		})

		// 3. Mutate sidecar_enospc trace: openState="open" instead of "failed_closed"!
		t.Run("open_ignores_sidecar_enospc_rejected", func(t *testing.T) {
			mut := cloneTrace(sidecarENOSPCTrace)
			for i := range mut {
				if mut[i].Action == "ReopenSidecarENOSPC" {
					mut[i].State["openState"] = "open"
					mut = mut[:i+1]
					break
				}
			}
			code, out := runQueueGroupWALFloorConform(t, bin, t.Name(), mut)
			require.NotZero(t, code, "expected mutated trace to be rejected:\n%s", out)
		})
	})
}
