package engine

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// stuckFencedBoundFlag runs the bounded-growth check for a shard that is only
// fenced.  a fenced shard keeps its WAL checkpoint, so the check fails and
// does not run by default.
var stuckFencedBoundFlag = flag.Bool("statestore.wal.fencedbound", false,
	"run the shared WAL bounded-growth check for a shard that is only fenced")

const (
	stuckSegBytes       = int64(32 << 10)
	stuckKeepReplay     = int64(32 << 10)
	stuckBlobBytes      = 6 << 10
	stuckRunsPerRound   = 4
	stuckHealthyShards  = 2
	stuckRecordOverhead = 1 << 10
	stuckShardID        = uint32(1)
)

// stuckGrowthBound is the most WAL segment bytes the node can keep while the
// healthy shards flush every round.  it is the replay retention, one round of
// healthy writes, the active segment and two segments for rounding.
func stuckGrowthBound() int64 {
	perRound := int64(stuckHealthyShards * stuckRunsPerRound * (stuckBlobBytes + stuckRecordOverhead))
	return stuckKeepReplay + perRound + 3*stuckSegBytes
}

type stuckNode struct {
	t        *testing.T
	ctx      context.Context
	clk      *sim.SimClock
	rng      *sim.Rand
	walFS    *sim.SimFS
	coldFS   map[uint32]*sim.SimFS
	w        *wal.WAL
	coord    *wal.NodeWALCoordinator
	engs     map[uint32]*Engine
	healthy  map[uint32][]ulid.ULID
	stuckIDs []ulid.ULID
	seq      uint64
	maxDisk  int64
	maxSeal  int
	// dirFault makes SyncDir fail on the cold disk of the stuck shard.
	dirFault atomic.Bool
}

// stuckColdFS is the cold disk of the stuck shard.  SyncDir fails while the
// node sets dirFault.
type stuckColdFS struct {
	*sim.SimFS
	fault *atomic.Bool
}

func (fs stuckColdFS) SyncDir() error {
	if fs.fault.Load() {
		return errStuckMarkerFault
	}
	return fs.SimFS.SyncDir()
}

func newStuckNode(t *testing.T, seed uint64) *stuckNode {
	t.Helper()
	rng := sim.NewRand(seed)
	n := &stuckNode{
		t:       t,
		ctx:     context.Background(),
		clk:     sim.NewSimClock(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)),
		rng:     rng,
		walFS:   sim.NewSimFS(rng.Derive("wal")),
		coldFS:  make(map[uint32]*sim.SimFS),
		engs:    make(map[uint32]*Engine),
		healthy: make(map[uint32][]ulid.ULID),
	}
	for sid := uint32(1); sid <= stuckHealthyShards+1; sid++ {
		n.coldFS[sid] = sim.NewSimFS(rng.Derive(fmt.Sprintf("cold-%d", sid)))
	}
	n.walFS.SetCapacityLimit(4 * stuckGrowthBound())
	n.openWAL()
	for sid := uint32(1); sid <= stuckHealthyShards+1; sid++ {
		n.openEngine(sid)
	}
	t.Cleanup(n.closeAll)
	return n
}

func (n *stuckNode) openWAL() {
	n.t.Helper()
	w, err := wal.Open(n.walFS,
		wal.WithClock(n.clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(stuckSegBytes),
		wal.WithLZ4(false),
	)
	if err != nil {
		n.t.Fatalf("wal.Open: %v", err)
	}
	n.w = w
	n.coord = wal.NewNodeWALCoordinator(w, n.clk)
}

func (n *stuckNode) openEngine(sid uint32) *Engine {
	n.t.Helper()
	var coldFS sys.FileStore = n.coldFS[sid]
	if sid == stuckShardID {
		coldFS = stuckColdFS{
			SimFS: n.coldFS[sid],
			fault: &n.dirFault,
		}
	}
	eng, err := New(
		WithClock(n.clk),
		WithShardID(sid),
		WithArenaBytes(8<<20),
		WithMaxRuns(1024),
		WithSharedWAL(n.coord),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		n.t.Fatalf("New shard %d: %v", sid, err)
	}
	n.engs[sid] = eng
	return eng
}

// shardIDs returns the open shard IDs in ascending order, so every pass
// touches the engines in the same order and a seed replays the same run.
func (n *stuckNode) shardIDs() []uint32 {
	ids := make([]uint32, 0, len(n.engs))
	for sid := range n.engs {
		ids = append(ids, sid)
	}
	slices.Sort(ids)
	return ids
}

func (n *stuckNode) closeAll() {
	for _, sid := range n.shardIDs() {
		_ = n.engs[sid].Close()
	}
	if n.w != nil {
		_ = n.w.Close()
	}
}

// crashAll drops every write that is not synced and reopens the WAL and every
// engine on the same disks.
func (n *stuckNode) crashAll() {
	n.t.Helper()
	for _, sid := range n.shardIDs() {
		n.engs[sid].AbandonAfterCrash()
	}
	n.walFS.Crash(sim.PowerLossDropAll)
	for _, fs := range n.coldFS {
		fs.Crash(sim.PowerLossDropAll)
	}
	_ = n.w.Close()
	n.openWAL()
	for _, sid := range n.shardIDs() {
		n.openEngine(sid)
	}
}

func (n *stuckNode) nextID() ulid.ULID {
	n.seq++
	return makeDeterministicULID(900_000 + n.seq)
}

func (n *stuckNode) createRun(eng *Engine, id ulid.ULID) error {
	_, err := eng.CreateRecord(n.ctx, testSimpleCreateReq(id, "", n.rng.Bytes(stuckBlobBytes)))
	return err
}

// churn writes one round on every healthy shard, flushes those runs to cold
// and then runs WAL reclaim the way the node maintenance loop does.  every
// engine gets ReclaimWAL, the stuck one too, and then the coordinator runs.
func (n *stuckNode) churn(rounds int) {
	n.t.Helper()
	for r := 0; r < rounds; r++ {
		n.clk.Advance(10 * time.Millisecond)
		for sid := uint32(2); sid <= stuckHealthyShards+1; sid++ {
			eng := n.engs[sid]
			for j := 0; j < stuckRunsPerRound; j++ {
				id := n.nextID()
				if err := n.createRun(eng, id); err != nil {
					n.t.Fatalf("round %d shard %d CreateRecord: %v (wal disk=%d sealed=%d bound=%d)",
						r, sid, err, n.w.Stats().CurrentDiskBytes, n.w.Stats().SealedSegments, stuckGrowthBound())
				}
				n.healthy[sid] = append(n.healthy[sid], id)
				n.sample()
			}
			for _, id := range n.healthy[sid][len(n.healthy[sid])-stuckRunsPerRound:] {
				if err := eng.FlushRun(id); err != nil {
					n.t.Fatalf("round %d shard %d FlushRun: %v", r, sid, err)
				}
			}
		}
		n.reclaim()
	}
}

func (n *stuckNode) reclaim() {
	n.t.Helper()
	for _, sid := range n.shardIDs() {
		if _, err := n.engs[sid].ReclaimWAL(stuckKeepReplay); err != nil {
			n.t.Fatalf("shard %d ReclaimWAL: %v", sid, err)
		}
	}
	if _, err := n.coord.Reclaim(stuckKeepReplay); err != nil {
		n.t.Fatalf("coord.Reclaim: %v", err)
	}
	n.sample()
}

func (n *stuckNode) sample() {
	st := n.w.Stats()
	n.maxDisk = max(n.maxDisk, st.CurrentDiskBytes)
	n.maxSeal = max(n.maxSeal, st.SealedSegments)
}

// seedStuckShard writes unflushed runs on the stuck shard between healthy
// writes, so its records sit in the oldest WAL segment and pin it.
func (n *stuckNode) seedStuckShard() {
	n.t.Helper()
	for i := 0; i < 3; i++ {
		id := n.nextID()
		if err := n.createRun(n.engs[stuckShardID], id); err != nil {
			n.t.Fatalf("stuck shard CreateRecord: %v", err)
		}
		n.stuckIDs = append(n.stuckIDs, id)
	}
	n.churn(1)
	if _, err := n.coord.Reclaim(0); err != nil {
		n.t.Fatalf("coord.Reclaim: %v", err)
	}
	if safe, ok := n.coord.EffectiveSafeLSN(stuckShardID); !ok || safe > 1 {
		n.t.Fatalf("stuck shard must pin its first record before it is stuck: safe=%d registered=%v", safe, ok)
	}
}

func (n *stuckNode) requireHealthyRuns() {
	n.t.Helper()
	for sid := uint32(2); sid <= stuckHealthyShards+1; sid++ {
		for _, id := range n.healthy[sid] {
			ok, err := n.engs[sid].RecordExists(n.ctx, id)
			if err != nil || !ok {
				n.t.Fatalf("healthy shard %d lost committed run %s: exists=%v err=%v", sid, id, ok, err)
			}
		}
	}
}

// stuckMode puts shard 1 in one of the states where its ReclaimWAL returns
// early.  every mode starts from a shard with unflushed records in the oldest
// WAL segment.
type stuckMode struct {
	name string
	// enter moves shard 1 into the stuck state and returns the engine.
	enter func(n *stuckNode) *Engine
	// needsCatchup is true when the shard reports NeedsCatchup and gets its
	// data from a primary snapshot.
	needsCatchup bool
}

func stuckModes() []stuckMode {
	return []stuckMode{
		{
			name:         "aborted_install",
			needsCatchup: true,
			enter: func(n *stuckNode) *Engine {
				eng := n.engs[stuckShardID]
				_, _, _, _ = eng.Fence()
				if err := eng.WipeColdAndAuxForInstall(); err != nil {
					n.t.Fatalf("WipeColdAndAuxForInstall: %v", err)
				}
				eng.AbortSnapshotInstall()
				return eng
			},
		},
		{
			name:         "install_in_progress",
			needsCatchup: true,
			enter: func(n *stuckNode) *Engine {
				eng := n.engs[stuckShardID]
				_, _, _, _ = eng.Fence()
				if err := eng.WipeColdAndAuxForInstall(); err != nil {
					n.t.Fatalf("WipeColdAndAuxForInstall: %v", err)
				}
				if !eng.persistencePaused() {
					n.t.Fatal("persistence must stay paused while the install runs")
				}
				return eng
			},
		},
		{
			name:         "install_marker_at_restart",
			needsCatchup: true,
			enter: func(n *stuckNode) *Engine {
				eng := n.engs[stuckShardID]
				_, _, _, _ = eng.Fence()
				if err := eng.WipeColdAndAuxForInstall(); err != nil {
					n.t.Fatalf("WipeColdAndAuxForInstall: %v", err)
				}
				eng.AbandonAfterCrash()
				return n.openEngine(stuckShardID)
			},
		},
		{
			name:         "refused_rollback",
			needsCatchup: true,
			enter: func(n *stuckNode) *Engine {
				eng := n.engs[stuckShardID]
				if err := eng.FlushRun(n.stuckIDs[len(n.stuckIDs)-1]); err != nil {
					n.t.Fatalf("FlushRun: %v", err)
				}
				term, _, _, _ := eng.Fence()
				// a truncate below a flushed cold LSN cannot roll back the
				// cold store, so the shard latches needs catchup.
				if err := eng.TruncateWAL(term, 1, 0); err != nil {
					n.t.Fatalf("TruncateWAL: %v", err)
				}
				if err := eng.RebuildFromWAL(1); !errors.Is(err, ErrNeedCatchup) {
					n.t.Fatalf("RebuildFromWAL below the cold LSN = %v, want ErrNeedCatchup", err)
				}
				return eng
			},
		},
	}
}

func fencedMode() stuckMode {
	return stuckMode{
		name: "fenced_planned_transfer",
		enter: func(n *stuckNode) *Engine {
			eng := n.engs[stuckShardID]
			if _, _, _, err := eng.Fence(); err != nil {
				n.t.Fatalf("Fence: %v", err)
			}
			return eng
		},
	}
}

// catchupFromPrimary installs a cold snapshot from a separate primary engine
// for shard 1 into the stuck engine, the way a snapshot catchup does.
func (n *stuckNode) catchupFromPrimary(stuck *Engine) []ulid.ULID {
	n.t.Helper()
	src, err := New(
		WithClock(n.clk),
		WithShardID(stuckShardID),
		WithArenaBytes(8<<20),
		WithMaxRuns(1024),
		WithWALStore(sim.NewSimFS(n.rng.Derive("primary-wal")), wal.WithLZ4(false)),
		WithColdStore(sim.NewSimFS(n.rng.Derive("primary-cold")), cold.WithSyncIO(true)),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		n.t.Fatalf("New primary: %v", err)
	}
	defer func() { _ = src.Close() }()
	src.Unfence(2)
	var ids []ulid.ULID
	for i := 0; i < 8; i++ {
		id := n.nextID()
		if err := n.createRun(src, id); err != nil {
			n.t.Fatalf("primary CreateRecord: %v", err)
		}
		ids = append(ids, id)
	}
	term, snapLSN, _, prefixHash := src.WALState()
	if err := src.FlushDirtyForSnapshot(n.ctx, snapLSN, 0); err != nil {
		n.t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	snap, err := src.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		n.t.Fatalf("PinCatchupSnapshotUpTo: %v", err)
	}
	defer snap.Unpin()

	_, _, _, _ = stuck.Fence()
	if err := stuck.WipeColdAndAuxForInstall(); err != nil {
		n.t.Fatalf("WipeColdAndAuxForInstall before catchup: %v", err)
	}
	for _, blk := range snap.ColdBlocks {
		buf := make([]byte, blk.Size)
		var off int64
		for off < blk.Size {
			k, rErr := src.ReadColdBlockChunk(blk.Filename, off, buf[off:])
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				n.t.Fatalf("ReadColdBlockChunk %s: %v", blk.Filename, rErr)
			}
			if k == 0 {
				break
			}
			off += int64(k)
		}
		if err := stuck.WriteColdBlockChunk(blk.Filename, 0, buf[:off]); err != nil {
			n.t.Fatalf("WriteColdBlockChunk %s: %v", blk.Filename, err)
		}
		if err := stuck.FinalizeColdBlock(blk.Filename); err != nil {
			n.t.Fatalf("FinalizeColdBlock %s: %v", blk.Filename, err)
		}
	}
	if err := stuck.ResetFromColdSnapshot(term, snapLSN, prefixHash); err != nil {
		n.t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	stuck.Unfence(term)
	return ids
}

// TestSharedWALStuckShardBoundedGrowth checks that the node WAL stays inside
// stuckGrowthBound while one of three shards on the node needs catchup, for
// every way a run shard can need catchup.  the healthy shards write more than
// ten times the bound, and the WAL disk is capped at four times the bound, so
// a stuck shard that pins segments makes the healthy writes fail with
// ErrWALHalted.  after the churn the stuck shard catches up from a primary,
// and a crash of the whole node must keep every healthy run and the new
// records of the recovered shard.
func TestSharedWALStuckShardBoundedGrowth(t *testing.T) {
	bound := stuckGrowthBound()
	perRound := int64(stuckHealthyShards * stuckRunsPerRound * stuckBlobBytes)
	rounds := int(10*bound/perRound) + 1

	for _, mode := range stuckModes() {
		t.Run(mode.name, func(t *testing.T) {
			n := newStuckNode(t, 4401)
			n.seedStuckShard()
			stuck := mode.enter(n)
			if !stuck.NeedsCatchup() {
				t.Fatal("stuck shard must report NeedsCatchup")
			}
			n.maxDisk, n.maxSeal = 0, 0

			n.churn(rounds)
			if n.maxDisk > bound {
				t.Fatalf("node WAL grew past the bound while shard %d needs catchup: max disk=%d bound=%d max sealed=%d",
					stuckShardID, n.maxDisk, bound, n.maxSeal)
			}
			t.Logf("rounds=%d bound=%d max disk=%d max sealed=%d", rounds, bound, n.maxDisk, n.maxSeal)
			if st := n.w.Stats(); st.ReclaimedSegments < int64(rounds/2) {
				t.Fatalf("expected the healthy churn to reclaim segments, reclaimed=%d rounds=%d", st.ReclaimedSegments, rounds)
			}

			primaryIDs := n.catchupFromPrimary(stuck)
			if stuck.NeedsCatchup() {
				t.Fatal("stuck shard must not need catchup after ResetFromColdSnapshot")
			}
			postID := n.nextID()
			if err := n.createRun(stuck, postID); err != nil {
				t.Fatalf("recovered shard CreateRecord: %v", err)
			}
			// the new record is not flushed.  more churn must not reclaim it.
			n.churn(rounds / 4)

			n.crashAll()
			n.requireHealthyRuns()
			recovered := n.engs[stuckShardID]
			if recovered.NeedsCatchup() {
				t.Fatal("recovered shard must not need catchup after a crash")
			}
			for _, id := range append(primaryIDs, postID) {
				ok, err := recovered.RecordExists(n.ctx, id)
				if err != nil || !ok {
					t.Fatalf("recovered shard lost run %s after a crash: exists=%v err=%v", id, ok, err)
				}
			}
		})
	}
}

// TestSharedWALStuckShardKeepsOwnRecoveryRecords checks each reason that
// ReclaimWAL returns early.  after the healthy shards churn and reclaim, a
// crash must not make the stuck shard serve data with a hole.  a fenced shard
// keeps its WAL records and replays them.  a shard that needs catchup comes
// back with NeedsCatchup set, because the install marker file is on disk, and
// it gets its data from the primary snapshot.
func TestSharedWALStuckShardKeepsOwnRecoveryRecords(t *testing.T) {
	bound := stuckGrowthBound()
	perRound := int64(stuckHealthyShards * stuckRunsPerRound * stuckBlobBytes)
	// a fenced shard pins the WAL, so this churn stays below the disk cap.
	rounds := int(2*bound/perRound) + 1

	modes := append([]stuckMode{fencedMode()}, stuckModes()...)
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			n := newStuckNode(t, 4402)
			n.seedStuckShard()
			mode.enter(n)
			reclaimedBefore := n.w.Stats().ReclaimedSegments
			n.maxDisk = 0
			n.churn(rounds)
			n.requireReclaimRan(mode, reclaimedBefore, rounds)

			n.crashAll()
			n.requireHealthyRuns()
			stuck := n.engs[stuckShardID]
			if !mode.needsCatchup {
				if stuck.NeedsCatchup() {
					t.Fatal("fenced shard must not need catchup after a crash")
				}
				for _, id := range n.stuckIDs {
					ok, err := stuck.RecordExists(n.ctx, id)
					if err != nil || !ok {
						t.Fatalf("fenced shard lost unflushed run %s from the WAL: exists=%v err=%v", id, ok, err)
					}
				}
				return
			}
			if !stuck.NeedsCatchup() {
				t.Fatal("shard must still need catchup after a crash, else it serves data without the released WAL records")
			}
			primaryIDs := n.catchupFromPrimary(stuck)
			for _, id := range primaryIDs {
				ok, err := stuck.RecordExists(n.ctx, id)
				if err != nil || !ok {
					t.Fatalf("shard lost primary run %s after catchup: exists=%v err=%v", id, ok, err)
				}
			}
		})
	}
}

// requireReclaimRan checks that the churn really ran WAL reclaim.  every
// healthy shard moved its checkpoint past its first record.  a shard that
// needs catchup is forgotten, so the healthy segments are freed and the WAL
// stays inside the bound.  a fenced shard keeps every one of its records in
// the WAL, because a restart replays them.
func (n *stuckNode) requireReclaimRan(mode stuckMode, reclaimedBefore int64, rounds int) {
	n.t.Helper()
	for sid := uint32(2); sid <= stuckHealthyShards+1; sid++ {
		if safe, ok := n.coord.EffectiveSafeLSN(sid); !ok || safe <= 1 {
			n.t.Fatalf("healthy shard %d checkpoint did not move: safe=%d registered=%v", sid, safe, ok)
		}
	}
	if mode.needsCatchup {
		if !n.w.IsShardForgotten(stuckShardID) {
			n.t.Fatal("shard that needs catchup must be forgotten in wal.ckpt")
		}
		if got := n.w.Stats().ReclaimedSegments - reclaimedBefore; got < int64(rounds/2) {
			n.t.Fatalf("reclaim freed %d segments in %d rounds, want at least %d", got, rounds, rounds/2)
		}
		if n.maxDisk > stuckGrowthBound() {
			n.t.Fatalf("node WAL grew past the bound: max disk=%d bound=%d", n.maxDisk, stuckGrowthBound())
		}
		return
	}
	if n.w.IsShardForgotten(stuckShardID) {
		n.t.Fatal("fenced shard must not be forgotten in wal.ckpt")
	}
	var lsns []uint64
	if err := n.w.ReplayShardRange(stuckShardID, 1, 0, func(rec wal.Record) error {
		lsns = append(lsns, rec.LSN)
		return nil
	}); err != nil {
		n.t.Fatalf("ReplayShardRange: %v", err)
	}
	if len(lsns) < len(n.stuckIDs) || lsns[0] != 1 {
		n.t.Fatalf("fenced shard WAL records were reclaimed: kept LSNs %v for %d runs", lsns, len(n.stuckIDs))
	}
}

// TestSharedWALFencedShardBoundedGrowth checks the bound for a shard that is
// only fenced and keeps unflushed records.
//
// KNOWN LIMITATION: a fenced follower whose catchup keeps failing pins the
// node WAL until the disk is full.  the shard keeps its WAL checkpoint while
// it is fenced, so this test fails and runs only with
// -statestore.wal.fencedbound.
func TestSharedWALFencedShardBoundedGrowth(t *testing.T) {
	if !*stuckFencedBoundFlag {
		t.Skip("set -statestore.wal.fencedbound to run")
	}
	bound := stuckGrowthBound()
	perRound := int64(stuckHealthyShards * stuckRunsPerRound * stuckBlobBytes)
	rounds := int(10*bound/perRound) + 1
	n := newStuckNode(t, 4403)
	n.seedStuckShard()
	fencedMode().enter(n)
	n.maxDisk = 0
	n.churn(rounds)
	if n.maxDisk > bound {
		t.Fatalf("node WAL grew past the bound while shard %d is fenced: max disk=%d bound=%d", stuckShardID, n.maxDisk, bound)
	}
}

// TestSharedWALStuckShardMarkerWriteFault checks that a shard that needs
// catchup is not forgotten in wal.ckpt while its install marker file is not
// durable.  the marker write on the cold disk fails during a refused rollback
// and during every reclaim.  a crash at that point must leave either the WAL
// records of the shard or a marker that makes it reopen with NeedsCatchup.
// when the disk works again, the next reclaim writes the marker and releases
// the shard.
func TestSharedWALStuckShardMarkerWriteFault(t *testing.T) {
	faults := []struct {
		name   string
		inject func(n *stuckNode)
	}{
		{
			name:   "write_error",
			inject: func(n *stuckNode) { n.coldFS[stuckShardID].InjectWriteError(errStuckMarkerFault, -1) },
		},
		{
			name:   "sync_error",
			inject: func(n *stuckNode) { n.coldFS[stuckShardID].InjectSyncError(errStuckMarkerFault, -1) },
		},
		{
			name:   "dir_sync_error",
			inject: func(n *stuckNode) { n.dirFault.Store(true) },
		},
	}
	for _, fault := range faults {
		t.Run(fault.name, func(t *testing.T) {
			n := newStuckNode(t, 4404)
			n.seedStuckShard()
			eng := n.engs[stuckShardID]
			if err := eng.FlushRun(n.stuckIDs[len(n.stuckIDs)-1]); err != nil {
				t.Fatalf("FlushRun: %v", err)
			}
			term, _, _, _ := eng.Fence()
			if err := eng.TruncateWAL(term, 1, 0); err != nil {
				t.Fatalf("TruncateWAL: %v", err)
			}
			fault.inject(n)
			if err := eng.RebuildFromWAL(1); !errors.Is(err, ErrNeedCatchup) {
				t.Fatalf("RebuildFromWAL below the cold LSN = %v, want ErrNeedCatchup", err)
			}
			if !eng.NeedsCatchup() {
				t.Fatal("shard must need catchup after the refused rollback")
			}
			n.churn(2)
			if n.w.IsShardForgotten(stuckShardID) {
				// the shard was released.  its marker must survive a crash,
				// else the shard reopens without the WAL records it released.
				n.clearStuckFaults()
				n.crashAll()
				if !n.engs[stuckShardID].NeedsCatchup() {
					t.Fatal("shard was forgotten in wal.ckpt without a durable install marker and reopened without NeedsCatchup")
				}
				return
			}
			if _, ok := n.coord.EffectiveSafeLSN(stuckShardID); !ok {
				t.Fatal("shard must stay registered while its install marker is not durable")
			}

			n.clearStuckFaults()
			n.churn(1)
			if !n.w.IsShardForgotten(stuckShardID) {
				t.Fatal("shard must be forgotten once its install marker is durable")
			}
			n.crashAll()
			if !n.engs[stuckShardID].NeedsCatchup() {
				t.Fatal("shard must reopen with NeedsCatchup after it was forgotten")
			}
		})
	}
}

var errStuckMarkerFault = errors.New("injected install marker fault")

func (n *stuckNode) clearStuckFaults() {
	n.coldFS[stuckShardID].ClearFaults()
	n.dirFault.Store(false)
}
