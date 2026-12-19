package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const replayFollowerShardID uint32 = 22

// replayFollower is a second follower of a reconcileHarness leader.  it keeps
// its WAL, cold storage and cold index files across a restart, so a restart
// recovers from its checkpoint and its WAL.
type replayFollower struct {
	t       *testing.T
	clk     *sim.SimClock
	walFS   *sim.SimFS
	coldFS  *sim.SimFS
	idxFS   vfs.FS
	w       *wal.WAL
	sh      *Shard
	sentTo  uint64
	hash    uint64
	commit  uint64
	opening int
}

func newReplayFollower(t *testing.T, clk *sim.SimClock) *replayFollower {
	t.Helper()
	coldFS := sim.NewSimFS(sim.NewRand(5244))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	f := &replayFollower{
		t:      t,
		clk:    clk,
		walFS:  sim.NewSimFS(sim.NewRand(5243)),
		coldFS: coldFS,
		idxFS:  vfs.NewMem(),
	}
	f.open()
	t.Cleanup(f.close)
	return f
}

func (f *replayFollower) open() {
	f.t.Helper()
	ctx := context.Background()
	f.opening++
	w, err := wal.Open(f.walFS, wal.WithClock(f.clk), wal.WithPerShardLSN(true))
	if err != nil {
		f.t.Fatalf("wal.Open: %v", err)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     f.coldFS,
		Clock:  f.clk,
		SyncIO: true,
	})
	if err != nil {
		f.t.Fatalf("coldqueue.Open: %v", err)
	}
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/replay-follower-idx",
		FS:            f.idxFS,
		MemTableBytes: 1 << 20,
	})
	if err != nil {
		f.t.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:       replayFollowerShardID,
		VShard:        coldqueue.VShardID(replayFollowerShardID),
		WAL:           w,
		Cold:          cold,
		ColdIndex:     idx,
		Clock:         f.clk,
		StartFenced:   true,
		DeferApply:    true,
		ArenaMaxBytes: reconcileArenaBytes,
		MaxKHot:       2,
		MinKHot:       1,
		PoisonOnFree:  true,
	})
	if err != nil {
		f.t.Fatalf("OpenShard (open %d): %v", f.opening, err)
	}
	sh.UnfenceFollower(reconcileFollowerTerm)
	f.w = w
	f.sh = sh
}

func (f *replayFollower) close() {
	if f.sh != nil {
		_ = f.sh.Close()
		f.sh = nil
	}
	if f.w != nil {
		_ = f.w.Close()
		f.w = nil
	}
}

// restart checkpoints when ckpt is set, closes the shard, and opens it again
// from its files.  it waits until the shard applied every committed record.
func (f *replayFollower) restart(ckpt bool) {
	f.t.Helper()
	if ckpt {
		if err := f.sh.PersistCommit(f.commit); err != nil {
			f.t.Fatalf("PersistCommit: %v", err)
		}
		lsn, err := f.sh.FlushAndCheckpoint(context.Background())
		if err != nil || lsn == 0 {
			f.t.Fatalf("FlushAndCheckpoint: lsn=%d err=%v", lsn, err)
		}
	}
	f.close()
	f.open()
	if f.commit > 0 {
		if err := f.sh.ApplyReplicatedWithCommit(nil, f.commit); err != nil {
			f.t.Fatalf("ApplyReplicatedWithCommit after restart: %v", err)
		}
		f.waitApplied(f.commit)
	}
}

func (f *replayFollower) waitApplied(lsn uint64) {
	f.t.Helper()
	waitUntil(f.t, 10*time.Second, nil, func() bool {
		return f.sh.AppliedLSN() >= lsn && !f.sh.HasPendingApply()
	}, fmt.Sprintf("replay follower apply to %d (applied=%d err=%v)", lsn, f.sh.AppliedLSN(), f.sh.Table().LastApplyError()))
}

// feed appends the leader records up to upTo and commits up to commit.
func (f *replayFollower) feed(log *LocalLog, upTo, commit uint64) {
	f.t.Helper()
	var walRecs []wal.Record
	for _, r := range log.RecordsAfter(f.sentTo) {
		if r.LSN > upTo {
			break
		}
		f.hash = wal.NextPrefixHash(f.hash, reconcileFollowerTerm, r.LSN, DefaultQueueRecordType, r.Payload)
		walRecs = append(walRecs, wal.Record{
			Type:       DefaultQueueRecordType,
			ShardID:    replayFollowerShardID,
			Term:       reconcileFollowerTerm,
			LSN:        r.LSN,
			Payload:    r.Payload,
			PrefixHash: f.hash,
		})
		f.sentTo = r.LSN
	}
	if commit > f.commit {
		f.commit = commit
	}
	if err := f.sh.ApplyReplicatedWithCommit(walRecs, f.commit); err != nil {
		f.t.Fatalf("ApplyReplicatedWithCommit: %v", err)
	}
	f.waitApplied(f.commit)
}

func assertTrackersEqual(t *testing.T, where string, a, b *Table) {
	t.Helper()
	if !RunTrackerSnapshotsEqual(a.RunTrackerSnapshot(), b.RunTrackerSnapshot()) {
		t.Fatalf("%s: trackers differ:\nleader   %+v\nfollower %+v", where, a.RunTrackerSnapshot(), b.RunTrackerSnapshot())
	}
	if a.RunTrackerDigest() != b.RunTrackerDigest() {
		t.Fatalf("%s: tracker digests differ", where)
	}
	if err := b.CheckRunTrackerAgainstTable(context.Background()); err != nil && where != "after race" {
		t.Fatalf("%s: follower CheckRunTrackerAgainstTable: %v", where, err)
	}
}

// P4.  a follower that restarts from its checkpoint after the AddMissing
// race, and again with the DropMissing record in its WAL and not committed,
// ends with the leader's tracker and the same finalize decision.
func TestReconcileRelaxed_FollowerRestartAgreesOnRepair(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	fx := overCountByAddMissingRace(t, h, 56, 60_000)
	f := newReplayFollower(t, h.clk)
	last := h.log.LastLSN()
	f.feed(h.log, last, last)
	assertTrackersEqual(t, "after race", h.leader, f.sh.Table())
	f.restart(true)
	assertTrackersEqual(t, "after race", h.leader, f.sh.Table())

	stats := h.reconcile()
	if stats.Staged[ReconcileKindDropMissing] != 1 {
		t.Fatalf("pass staged %+v, want one DropMissing", stats.Staged)
	}
	drop := h.log.LastLSN()
	// the DropMissing record is in the follower WAL and not committed when
	// the follower restarts.
	f.feed(h.log, drop, drop-1)
	f.restart(false)
	f.feed(h.log, drop, drop)
	assertTrackersEqual(t, "after DropMissing", h.leader, f.sh.Table())

	h.ack(fx.a, fx.toks[fx.a])
	last = h.log.LastLSN()
	f.feed(h.log, last, last)
	f.restart(true)
	assertTrackersEqual(t, "after the ack of a", h.leader, f.sh.Table())
	for name, r := range map[string]*Table{
		"leader":          h.leader,
		"replay follower": f.sh.Table(),
	} {
		v, ok, fLive := runState(r, fx.runID)
		if !ok || !v.Finalizing || !fLive || v.NormalJobs != 0 {
			t.Fatalf("%s: %+v tracked=%v fLive=%v, want Finalizing with F", name, v, ok, fLive)
		}
	}
	fTok := h.claimFinalize(fx.sc, fx.runID)
	h.ack(queue.FinalizeItemKey(fx.runID), fTok)
	last = h.log.LastLSN()
	f.feed(h.log, last, last)
	f.restart(true)
	assertTrackersEqual(t, "after the F ack", h.leader, f.sh.Table())
	if _, ok, _ := runState(f.sh.Table(), fx.runID); ok {
		t.Fatal("replay follower: the run must end after the F ack")
	}
	if err := h.leader.CheckRunTrackerAgainstTable(ctx); err != nil {
		t.Fatal(err)
	}
}
