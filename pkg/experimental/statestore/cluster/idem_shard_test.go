package cluster_test

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func TestIdemStoreClaimTombstoneExpiryAndWALRecovery(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	fs := sim.NewSimFS(sim.NewRand(101))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open wal: %v", err)
	}
	walCoord := wal.NewNodeWALCoordinator(w, clk)

	store, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  10,
		Clock:    clk,
		WALCoord: walCoord,

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewIdemStore: %v", err)
	}
	if _, err := store.AppendTermBarrier(1); err != nil {
		t.Fatalf("AppendTermBarrier: %v", err)
	}

	run1 := ulid.MustNew(1_700_000_000_001, nil)
	run2 := ulid.MustNew(1_700_000_000_002, nil)
	run3 := ulid.MustNew(1_700_000_000_003, nil)

	// New claim succeeds.
	gotRun, status, err := store.Claim(ctx, "acct-1", "key-a", run1, time.Hour)
	if err != nil || status != cluster.IdemClaimCreated || gotRun != run1 {
		t.Fatalf("Claim new = (%v, %v, %v), want (%v, Created, nil)", gotRun, status, err, run1)
	}

	// Duplicate claim returns existing runID for phantom-key recovery.
	gotRun, status, err = store.Claim(ctx, "acct-1", "key-a", run2, time.Hour)
	if err != nil || status != cluster.IdemClaimExists || gotRun != run1 {
		t.Fatalf("Claim dup = (%v, %v, %v), want (%v, Exists, nil)", gotRun, status, err, run1)
	}

	// Tombstone must NEVER extend an existing claim's expiry.
	origExp := clk.NowMS() + time.Hour.Milliseconds()
	farFutureExp := origExp + (24 * time.Hour).Milliseconds()
	if err := store.TombstoneWithRunID(ctx, "acct-1", "key-a", run1, farFutureExp); err != nil {
		t.Fatalf("TombstoneWithRunID: %v", err)
	}

	// Claim against active tombstone returns IdemClaimTombstone.
	_, status, err = store.Claim(ctx, "acct-1", "key-a", run2, time.Hour)
	if err != nil || status != cluster.IdemClaimTombstone {
		t.Fatalf("Claim tombstoned = (%v, %v), want (Tombstone, nil)", status, err)
	}
	if _, st := store.Lookup("acct-1", "key-a"); st != cluster.IdemClaimTombstone {
		t.Fatalf("Lookup tombstoned = %v, want Tombstone", st)
	}

	// Create another live claim to test crash recovery.
	if _, st, err := store.Claim(ctx, "acct-1", "key-b", run2, 2*time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("Claim key-b = (%v, %v)", st, err)
	}

	// Tombstoning an already-expired timestamp is a no-op.
	if err := store.TombstoneWithRunID(ctx, "acct-1", "key-expired", run3, clk.NowMS()-1000); err != nil {
		t.Fatalf("TombstoneWithRunID expired: %v", err)
	}
	if _, st := store.Lookup("acct-1", "key-expired"); st != cluster.IdemClaimNotFound {
		t.Fatalf("expired tombstone should be absent, got %v", st)
	}

	// Close and reopen WAL + IdemStore to verify durable WAL recovery.
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	if err := walCoord.Close(); err != nil {
		t.Fatalf("walCoord.Close: %v", err)
	}

	w2, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen wal: %v", err)
	}
	defer func() { _ = w2.Close() }()
	walCoord2 := wal.NewNodeWALCoordinator(w2, clk)
	store2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  10,
		Clock:    clk,
		WALCoord: walCoord2,

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("reopen IdemStore: %v", err)
	}
	defer func() { _ = store2.Close() }()

	if _, st := store2.Lookup("acct-1", "key-a"); st != cluster.IdemClaimTombstone {
		t.Fatalf("recovered key-a status = %v, want Tombstone", st)
	}
	if id, st := store2.Lookup("acct-1", "key-b"); st != cluster.IdemClaimExists || id != run2 {
		t.Fatalf("recovered key-b = (%v, %v), want (%v, Exists)", id, st, run2)
	}

	// Advance clock past key-a's ORIGINAL 1-hour expiry (proving farFutureExp did NOT extend it).
	clk.Advance(time.Hour + time.Second)
	if _, st := store2.Lookup("acct-1", "key-a"); st != cluster.IdemClaimNotFound {
		t.Fatalf("key-a after 1h = %v, want NotFound (tombstone must not extend expiry)", st)
	}
	// key-a can now be reclaimed cleanly.
	gotRun, status, err = store2.Claim(ctx, "acct-1", "key-a", run3, time.Hour)
	if err != nil || status != cluster.IdemClaimCreated || gotRun != run3 {
		t.Fatalf("reclaim key-a = (%v, %v, %v), want (%v, Created, nil)", gotRun, status, err, run3)
	}
	// key-b (2h TTL) is still live.
	if id, st := store2.Lookup("acct-1", "key-b"); st != cluster.IdemClaimExists || id != run2 {
		t.Fatalf("key-b after 1h = (%v, %v), want (%v, Exists)", id, st, run2)
	}
}

func TestIdemStoreReplicationSnapshotRestoreAndFence(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	fs1 := sim.NewSimFS(sim.NewRand(201))
	w1, err := wal.Open(fs1, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open w1: %v", err)
	}
	defer func() { _ = w1.Close() }()
	primary, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  20,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(w1, clk),

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("primary NewIdemStore: %v", err)
	}
	defer func() { _ = primary.Close() }()

	fs2 := sim.NewSimFS(sim.NewRand(202))
	w2, err := wal.Open(fs2, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open w2: %v", err)
	}
	defer func() { _ = w2.Close() }()
	follower, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  20,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(w2, clk),

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("follower NewIdemStore: %v", err)
	}
	defer func() { _ = follower.Close() }()

	// Capture staged primary records and replicate them to follower.
	var replicated []wal.Record
	primary.SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		replicated = append(replicated, rec)
		return follower.ApplyReplicated([]wal.Record{rec})
	}))

	// Write matching TermBarrier on primary and replicate it.
	if _, err := primary.AppendTermBarrier(1); err != nil {
		t.Fatalf("primary barrier: %v", err)
	}
	_, bLSN, _, bHash := primary.WALState()
	if err := follower.ApplyReplicated([]wal.Record{{
		Type:       wal.RecTermBarrier,
		ShardID:    20,
		Term:       1,
		LSN:        bLSN,
		PrefixHash: bHash,
		Payload:    wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 1, PrevTerm: 0, PrevLSN: 0}),
	}}); err != nil {
		t.Fatalf("follower apply barrier: %v", err)
	}

	run1 := ulid.MustNew(1_700_000_000_010, nil)
	run2 := ulid.MustNew(1_700_000_000_020, nil)
	if _, st, err := primary.Claim(ctx, "acct-x", "k1", run1, time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("Claim k1: st=%v err=%v", st, err)
	}
	if _, st, err := primary.Claim(ctx, "acct-x", "k2", run2, time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("Claim k2: st=%v err=%v", st, err)
	}
	if err := primary.TombstoneWithRunID(ctx, "acct-x", "k1", run1, clk.NowMS()+time.Hour.Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID k1: %v", err)
	}
	if len(replicated) != 3 {
		t.Fatalf("replicated count = %d, want 3", len(replicated))
	}

	// Verify exact parity on follower.
	if _, st := follower.Lookup("acct-x", "k1"); st != cluster.IdemClaimTombstone {
		t.Fatalf("follower k1 = %v, want Tombstone", st)
	}
	if id, st := follower.Lookup("acct-x", "k2"); st != cluster.IdemClaimExists || id != run2 {
		t.Fatalf("follower k2 = (%v, %v), want (%v, Exists)", id, st, run2)
	}

	// Snapshot primary and restore into a brand new third store.
	snapBytes, err := primary.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	pTerm, pLSN, _, pHash := primary.WALState()

	fs3 := sim.NewSimFS(sim.NewRand(203))
	w3, err := wal.Open(fs3, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open w3: %v", err)
	}
	defer func() { _ = w3.Close() }()
	restored, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  20,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(w3, clk),
		SnapFS:   sim.NewSimFS(sim.NewRand(204)),

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("restored NewIdemStore: %v", err)
	}
	defer func() { _ = restored.Close() }()

	if err := restored.Restore(snapBytes, pTerm, pLSN, pHash); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, st := restored.Lookup("acct-x", "k1"); st != cluster.IdemClaimTombstone {
		t.Fatalf("restored k1 = %v, want Tombstone", st)
	}
	if id, st := restored.Lookup("acct-x", "k2"); st != cluster.IdemClaimExists || id != run2 {
		t.Fatalf("restored k2 = (%v, %v), want (%v, Exists)", id, st, run2)
	}
	rTerm, rLSN, _, rHash := restored.WALState()
	if rTerm != pTerm || rLSN != pLSN || rHash != pHash {
		t.Fatalf("restored WALState = (%d,%d,0x%x), want (%d,%d,0x%x)", rTerm, rLSN, rHash, pTerm, pLSN, pHash)
	}

	// Fence rejects subsequent primary mutations until Unfence.
	if _, _, _, err := primary.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if _, _, err := primary.Claim(ctx, "acct-x", "k3", run1, time.Hour); !errors.Is(err, engine.ErrFenced) {
		t.Fatalf("Claim while fenced err = %v, want ErrFenced", err)
	}
	primary.Unfence(pTerm)
	if _, st, err := primary.Claim(ctx, "acct-x", "k3", run1, time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("Claim after Unfence: st=%v err=%v", st, err)
	}
}

type replicationHookFunc func(ctx context.Context, rec wal.Record) error

func (f replicationHookFunc) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

func TestIdemStoreDurableSnapRestoreAndReclaimWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// 1. Primary creates claims & tombstones and takes a snapshot.
	pWALFS := sim.NewSimFS(sim.NewRand(301))
	pSnapFS := sim.NewSimFS(sim.NewRand(302))
	pWAL, err := wal.Open(pWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096))
	if err != nil {
		t.Fatalf("open primary wal: %v", err)
	}
	pCoord := wal.NewNodeWALCoordinator(pWAL, clk)
	prim, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  10,
		Clock:    clk,
		WALCoord: pCoord,
		SnapFS:   pSnapFS,

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewIdemStore primary: %v", err)
	}
	if _, err := prim.AppendTermBarrier(1); err != nil {
		t.Fatalf("AppendTermBarrier: %v", err)
	}
	run1 := ulid.MustNew(1_700_000_000_001, nil)
	run2 := ulid.MustNew(1_700_000_000_002, nil)
	if _, st, err := prim.Claim(ctx, "acct", "key-a", run1, 24*time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("claim key-a: st=%v err=%v", st, err)
	}
	if _, st, err := prim.Claim(ctx, "acct", "key-b", run2, 24*time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("claim key-b: st=%v err=%v", st, err)
	}
	if err := prim.TombstoneWithRunID(ctx, "acct", "key-b", run2, clk.NowMS()+(24*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("tombstone key-b: %v", err)
	}

	// Write enough extra claims to roll sealed WAL segments, then ReclaimWAL
	// must snapshot live entries to idem.snap and reclaim sealed WAL segments!
	for i := range 80 {
		rid := ulid.MustNew(uint64(1_700_000_000_100+i), nil)
		if _, _, err := prim.Claim(ctx, "acct", "bulk-key-"+string(rune('A'+i%26))+rid.String(), rid, 24*time.Hour); err != nil {
			t.Fatalf("bulk claim %d: %v", i, err)
		}
	}
	if err := prim.ReclaimWAL(); err != nil {
		t.Fatalf("primary ReclaimWAL: %v", err)
	}
	reclaimed, err := pCoord.Reclaim(0)
	if err != nil {
		t.Fatalf("pCoord.Reclaim: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected ReclaimWAL with SnapFS to allow reclaiming >= 1 sealed WAL segment, got 0")
	}

	term, snapLSN, _, hash := prim.WALState()
	blob, err := prim.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	_ = prim.Close()
	_ = pCoord.Close()

	// Reopen primary after WAL reclamation: all live keys & tombstones survive via idem.snap!
	pWAL2, err := wal.Open(pWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096))
	if err != nil {
		t.Fatalf("reopen primary wal: %v", err)
	}
	defer func() { _ = pWAL2.Close() }()
	prim2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  10,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(pWAL2, clk),
		SnapFS:   pSnapFS,

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("reopen primary IdemStore: %v", err)
	}
	defer func() { _ = prim2.Close() }()
	if got, st := prim2.Lookup("acct", "key-a"); st != cluster.IdemClaimExists || got != run1 {
		t.Fatalf("reopened primary key-a = (%v, %v), want (%v, Exists)", got, st, run1)
	}
	if got, st := prim2.Lookup("acct", "key-b"); st != cluster.IdemClaimTombstone || got != run2 {
		t.Fatalf("reopened primary key-b = (%v, %v), want (%v, Tombstone)", got, st, run2)
	}

	// 2. Follower Restore persists idem.snap durably so keys survive crash/restart.
	fWALFS := sim.NewSimFS(sim.NewRand(303))
	fSnapFS := sim.NewSimFS(sim.NewRand(304))
	fWAL, err := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open follower wal: %v", err)
	}
	fCoord := wal.NewNodeWALCoordinator(fWAL, clk)
	foll, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  10,
		Clock:    clk,
		WALCoord: fCoord,
		SnapFS:   fSnapFS,

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewIdemStore follower: %v", err)
	}
	if err := foll.Restore(blob, term, snapLSN, hash); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	_ = foll.Close()
	_ = fCoord.Close()

	// Simulate power loss after durable Restore and reopen follower.
	fWALFS.Crash(sim.PowerLossDropAll)
	fSnapFS.Crash(sim.PowerLossDropAll)
	fWAL2, err := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("reopen follower wal: %v", err)
	}
	defer func() { _ = fWAL2.Close() }()
	foll2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  10,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(fWAL2, clk),
		SnapFS:   fSnapFS,

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("reopen follower IdemStore: %v", err)
	}
	defer func() { _ = foll2.Close() }()

	if got, st := foll2.Lookup("acct", "key-a"); st != cluster.IdemClaimExists || got != run1 {
		t.Fatalf("restarted follower key-a = (%v, %v), want (%v, Exists)", got, st, run1)
	}
	if got, st := foll2.Lookup("acct", "key-b"); st != cluster.IdemClaimTombstone || got != run2 {
		t.Fatalf("restarted follower key-b = (%v, %v), want (%v, Tombstone)", got, st, run2)
	}
}

func TestIdemStoreFollowerClockSkewDeterminism(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	pWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(401)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open primary wal: %v", err)
	}
	pCoord := wal.NewNodeWALCoordinator(pWAL, clk)
	defer func() { _ = pCoord.Close() }()
	primary, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  30,
		Clock:    clk,
		WALCoord: pCoord,

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("primary NewIdemStore: %v", err)
	}
	defer func() { _ = primary.Close() }()

	var recs []wal.Record
	primary.SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		cp := rec
		cp.Payload = append([]byte(nil), rec.Payload...)
		recs = append(recs, cp)
		return nil
	}))
	if _, err := primary.AppendTermBarrier(1); err != nil {
		t.Fatalf("primary barrier: %v", err)
	}

	run1 := ulid.MustNew(1_700_000_000_101, nil)
	run2 := ulid.MustNew(1_700_000_000_102, nil)
	run3 := ulid.MustNew(1_700_000_000_103, nil)

	// 1. Forward-skewed follower (+5m) must preserve short-TTL claims and
	// tombstones across apply, SweepExpired, ReclaimWAL, restart, and Restore.
	fwdClk := clk.NodeClock("fwd")
	fwdClk.SetWallSkew(5 * time.Minute)
	fwdWALFS := sim.NewSimFS(sim.NewRand(402))
	fwdSnapFS := sim.NewSimFS(sim.NewRand(403))
	openFollower := func(wfs, sfs *sim.SimFS, fClk *sim.NodeClock) (*cluster.IdemStore, *wal.NodeWALCoordinator) {
		t.Helper()
		w, err := wal.Open(wfs, wal.WithClock(fClk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("open follower wal: %v", err)
		}
		coord := wal.NewNodeWALCoordinator(w, fClk)
		st, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
			ShardID:        30,
			Clock:          fClk,
			WALCoord:       coord,
			SnapFS:         sfs,
			CommitTracking: true,
			StartFenced:    true,

			DefaultTTL: 24 * time.Hour,
		})
		if err != nil {
			t.Fatalf("follower NewIdemStore: %v", err)
		}
		return st, coord
	}

	fwd, fwdCoord := openFollower(fwdWALFS, fwdSnapFS, fwdClk)
	if _, err := fwd.AppendTermBarrier(1); err != nil {
		t.Fatalf("fwd barrier: %v", err)
	}
	fwd.UnfenceFollower(1)

	if _, st, err := primary.Claim(ctx, "acct", "k-claim", run1, 30*time.Second); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("primary Claim k-claim = (%v, %v)", st, err)
	}
	if err := primary.TombstoneWithRunID(ctx, "acct", "k-tomb", run2, clk.NowMS()+(30*time.Second).Milliseconds()); err != nil {
		t.Fatalf("primary Tombstone k-tomb: %v", err)
	}
	lastLSN := recs[len(recs)-1].LSN
	if err := fwd.ApplyReplicatedWithCommit(recs, lastLSN); err != nil {
		t.Fatalf("fwd ApplyReplicatedWithCommit: %v", err)
	}
	if swept := fwd.SweepExpired(); swept != 0 {
		t.Fatalf("fwd SweepExpired within skew grace removed %d entries, want 0", swept)
	}
	if err := fwd.ReclaimWAL(); err != nil {
		t.Fatalf("fwd ReclaimWAL: %v", err)
	}
	_ = fwd.Close()
	_ = fwdCoord.Close()

	// Reopen forward-skewed follower, then clear skew and promote to verify
	// both entries survived idem.snap + WAL recovery intact.
	fwd2, fwdCoord2 := openFollower(fwdWALFS, fwdSnapFS, fwdClk)
	defer func() {
		_ = fwd2.Close()
		_ = fwdCoord2.Close()
	}()
	fwdClk.SetWallSkew(0)
	fwd2.Unfence(1)
	if got, st, err := fwd2.LookupContext(ctx, "acct", "k-claim"); err != nil || st != cluster.IdemClaimExists || got != run1 {
		t.Fatalf("promoted fwd k-claim = (%v, %v, %v), want (%v, Exists, nil)", got, st, err, run1)
	}
	if got, st, err := fwd2.LookupContext(ctx, "acct", "k-tomb"); err != nil || st != cluster.IdemClaimTombstone || got != run2 {
		t.Fatalf("promoted fwd k-tomb = (%v, %v, %v), want (%v, Tombstone, nil)", got, st, err, run2)
	}

	// Restore into a separate forward-skewed follower must also keep all
	// entries present in the primary snapshot.
	snapBytes, err := primary.Snapshot()
	if err != nil {
		t.Fatalf("primary Snapshot: %v", err)
	}
	pTerm, pLSN, _, pHash := primary.WALState()
	restClk := clk.NodeClock("restore-fwd")
	restClk.SetWallSkew(5 * time.Minute)
	rest, restCoord := openFollower(sim.NewSimFS(sim.NewRand(404)), sim.NewSimFS(sim.NewRand(405)), restClk)
	defer func() {
		_ = rest.Close()
		_ = restCoord.Close()
	}()
	if err := rest.Restore(snapBytes, pTerm, pLSN, pHash); err != nil {
		t.Fatalf("Restore on forward-skewed follower: %v", err)
	}
	restClk.SetWallSkew(0)
	rest.Unfence(pTerm)
	if got, st, err := rest.LookupContext(ctx, "acct", "k-claim"); err != nil || st != cluster.IdemClaimExists || got != run1 {
		t.Fatalf("restored fwd k-claim = (%v, %v, %v), want (%v, Exists, nil)", got, st, err, run1)
	}
	if got, st, err := rest.LookupContext(ctx, "acct", "k-tomb"); err != nil || st != cluster.IdemClaimTombstone || got != run2 {
		t.Fatalf("restored fwd k-tomb = (%v, %v, %v), want (%v, Tombstone, nil)", got, st, err, run2)
	}

	// 2. Backward-skewed follower (-5m) must apply a newer claim after an
	// expired tombstone and a newer tombstone after an expired claim using the
	// WAL record's exact values rather than rejecting or clamping against stale
	// local state.
	bwdClk := clk.NodeClock("bwd")
	bwdClk.SetWallSkew(-5 * time.Minute)
	bwd, bwdCoord := openFollower(sim.NewSimFS(sim.NewRand(406)), sim.NewSimFS(sim.NewRand(407)), bwdClk)
	defer func() {
		_ = bwd.Close()
		_ = bwdCoord.Close()
	}()
	if _, err := bwd.AppendTermBarrier(1); err != nil {
		t.Fatalf("bwd barrier: %v", err)
	}
	bwd.UnfenceFollower(1)

	// Advance primary past the 30s expiry of k-claim and k-tomb, then re-claim
	// k-tomb with run3 (1h TTL) and tombstone k-claim with a distinct non-zero run4 (1h TTL).
	run4 := ulid.MustNew(1_700_000_000_004, nil)
	clk.Advance(45 * time.Second)
	if _, st, err := primary.Claim(ctx, "acct", "k-tomb", run3, time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("primary reclaim k-tomb = (%v, %v)", st, err)
	}
	if err := primary.TombstoneWithRunID(ctx, "acct", "k-claim", run4, clk.NowMS()+time.Hour.Milliseconds()); err != nil {
		t.Fatalf("primary tombstone k-claim: %v", err)
	}
	finalLSN := recs[len(recs)-1].LSN
	if err := bwd.ApplyReplicatedWithCommit(recs, finalLSN); err != nil {
		t.Fatalf("bwd ApplyReplicatedWithCommit: %v", err)
	}
	bwdClk.SetWallSkew(0)
	bwd.Unfence(1)
	if got, st, err := bwd.LookupContext(ctx, "acct", "k-tomb"); err != nil || st != cluster.IdemClaimExists || got != run3 {
		t.Fatalf("bwd k-tomb after reclaim = (%v, %v, %v), want (%v, Exists, nil)", got, st, err, run3)
	}
	if got, st, err := bwd.LookupContext(ctx, "acct", "k-claim"); err != nil || st != cluster.IdemClaimTombstone || got != run4 {
		t.Fatalf("bwd k-claim after expired-claim tombstone = (%v, %v, %v), want (%v, Tombstone, nil)", got, st, err, run4)
	}

	// 3. Past the follower skew grace, SweepExpired reclaims expired entries on
	// a follower so follower memory remains bounded.
	boundClk := clk.NodeClock("bound")
	boundClk.SetWallSkew(5 * time.Minute)
	bound, boundCoord := openFollower(sim.NewSimFS(sim.NewRand(408)), sim.NewSimFS(sim.NewRand(409)), boundClk)
	defer func() {
		_ = bound.Close()
		_ = boundCoord.Close()
	}()
	if _, err := bound.AppendTermBarrier(1); err != nil {
		t.Fatalf("bound barrier: %v", err)
	}
	bound.UnfenceFollower(1)
	if err := bound.ApplyReplicatedWithCommit(recs, finalLSN); err != nil {
		t.Fatalf("bound ApplyReplicatedWithCommit: %v", err)
	}
	clk.Advance(3 * time.Hour)
	if swept := bound.SweepExpired(); swept != 2 {
		t.Fatalf("bound SweepExpired past grace = %d, want 2", swept)
	}
}

func TestIdemStoreSnapshotRejectsImplausibleCount(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// 1. Wire snapshot Restore with huge entry count (0xffffffff) must return
	// ErrInvalidMessage immediately without allocating.
	snapFS := sim.NewSimFS(sim.NewRand(501))
	store, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID: 21,
		Clock:   clk,
		SnapFS:  snapFS,

		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewIdemStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	var wireBuf []byte
	wireBuf = binary.LittleEndian.AppendUint32(wireBuf, 0x4944454D) // "IDEM"
	wireBuf = append(wireBuf, 1)                                    // version 1
	wireBuf = binary.LittleEndian.AppendUint32(wireBuf, 0xffffffff)
	err = store.Restore(wireBuf, 1, 10, 0xabc)
	if !errors.Is(err, cluster.ErrInvalidMessage) {
		t.Fatalf("Restore(count=0xffffffff) err = %v, want ErrInvalidMessage", err)
	}

	// Even count=1 with truncated remaining bytes (< 33 bytes) must be rejected.
	var truncWire []byte
	truncWire = binary.LittleEndian.AppendUint32(truncWire, 0x4944454D)
	truncWire = append(truncWire, 1)
	truncWire = binary.LittleEndian.AppendUint32(truncWire, 1)
	truncWire = append(truncWire, make([]byte, 16)...)
	err = store.Restore(truncWire, 1, 10, 0xabc)
	if !errors.Is(err, cluster.ErrInvalidMessage) {
		t.Fatalf("Restore(truncated count=1) err = %v, want ErrInvalidMessage", err)
	}

	// 2. On-disk idem.snap with valid CRC32 but huge entry count (0xffffffff)
	// must fail cleanly in readDiskSnapshotFileLocked without allocating.
	corruptFS := sim.NewSimFS(sim.NewRand(502))
	var diskBody []byte
	diskBody = binary.LittleEndian.AppendUint32(diskBody, 0x49444D53) // "IDMS"
	diskBody = append(diskBody, 1)                                    // version 1
	diskBody = binary.LittleEndian.AppendUint64(diskBody, 1)          // term
	diskBody = binary.LittleEndian.AppendUint64(diskBody, 10)         // snapLSN
	diskBody = binary.LittleEndian.AppendUint64(diskBody, 0x1234)     // prefixHash
	diskBody = binary.LittleEndian.AppendUint32(diskBody, 0xffffffff) // implausible count
	crc := crc32.Checksum(diskBody, crc32.MakeTable(crc32.Castagnoli))
	diskBuf := binary.LittleEndian.AppendUint32(diskBody, crc)

	f, err := corruptFS.Open("idem.snap")
	if err != nil {
		t.Fatalf("open idem.snap: %v", err)
	}
	if _, err := f.Pwrite(diskBuf, 0); err != nil {
		t.Fatalf("write idem.snap: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close idem.snap: %v", err)
	}

	_, err = cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID: 22,
		Clock:   clk,
		SnapFS:  corruptFS,

		DefaultTTL: 24 * time.Hour,
	})
	if !errors.Is(err, cluster.ErrInvalidMessage) {
		t.Fatalf("NewIdemStore(corrupt idem.snap count=0xffffffff) err = %v, want ErrInvalidMessage", err)
	}
}

func TestNewIdemStoreRejectsNonPositiveDefaultTTL(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	for _, ttl := range []time.Duration{0, -time.Second, 500 * time.Microsecond} {
		store, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
			ShardID:    30,
			Clock:      clk,
			DefaultTTL: ttl,
		})
		if store != nil {
			_ = store.Close()
		}
		if !errors.Is(err, statestore.ErrInvalidArg) {
			t.Fatalf("NewIdemStore(DefaultTTL=%v) err = %v, want statestore.ErrInvalidArg", ttl, err)
		}
	}
}

func TestIdemStoreClaimRejectsZeroRunIDAndTombstoneOwnerCases(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	fs := sim.NewSimFS(sim.NewRand(601))

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("open wal: %v", err)
	}
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = walCoord.Close() }()

	store, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:    31,
		Clock:      clk,
		WALCoord:   walCoord,
		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewIdemStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	if _, err := store.AppendTermBarrier(1); err != nil {
		t.Fatalf("AppendTermBarrier: %v", err)
	}

	runA := ulid.MustNew(1_700_000_000_101, nil)
	runB := ulid.MustNew(1_700_000_000_102, nil)
	runC := ulid.MustNew(1_700_000_000_103, nil)

	// Claim rejects zero runID with statestore.ErrInvalidArg.
	if _, _, err := store.Claim(ctx, "acct", "k-zero-claim", ulid.ULID{}, time.Hour); !errors.Is(err, statestore.ErrInvalidArg) {
		t.Fatalf("Claim(zero runID) err = %v, want statestore.ErrInvalidArg", err)
	}

	// Case 1: TombstoneWithRunID rejects zero runID immediately with statestore.ErrInvalidArg.
	if err := store.TombstoneWithRunID(ctx, "acct", "k-zero-tomb", ulid.ULID{}, clk.NowMS()+time.Hour.Milliseconds()); !errors.Is(err, statestore.ErrInvalidArg) {
		t.Fatalf("TombstoneWithRunID(zero runID) err = %v, want statestore.ErrInvalidArg", err)
	}

	// Case 2a: Live entry owned by runB -> TombstoneWithRunID(runA) is a no-op; runB stays live.
	if _, st, err := store.Claim(ctx, "acct", "k-live-other", runB, time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("Claim k-live-other = (%v, %v)", st, err)
	}
	lsnBefore := store.AppliedLSN()
	if err := store.TombstoneWithRunID(ctx, "acct", "k-live-other", runA, clk.NowMS()+time.Hour.Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID(different live owner): %v", err)
	}
	if store.AppliedLSN() != lsnBefore {
		t.Fatalf("different-owner tombstone unexpectedly wrote WAL record")
	}
	if got, st := store.Lookup("acct", "k-live-other"); st != cluster.IdemClaimExists || got != runB {
		t.Fatalf("Lookup k-live-other = (%v, %v), want (%v, Exists)", got, st, runB)
	}

	// Case 2b: Tombstoned entry owned by runB -> TombstoneWithRunID(runA) is a no-op; runB tombstone & expiry preserved.
	origExpB := clk.NowMS() + (2 * time.Hour).Milliseconds()
	if _, st, err := store.Claim(ctx, "acct", "k-tomb-other", runB, 2*time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("Claim k-tomb-other = (%v, %v)", st, err)
	}
	if err := store.TombstoneWithRunID(ctx, "acct", "k-tomb-other", runB, origExpB); err != nil {
		t.Fatalf("TombstoneWithRunID(runB): %v", err)
	}
	lsnBefore = store.AppliedLSN()
	// Attempt to shorten or replace runB's tombstone using runA must be a no-op.
	if err := store.TombstoneWithRunID(ctx, "acct", "k-tomb-other", runA, clk.NowMS()+time.Minute.Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID(different tombstoned owner): %v", err)
	}
	if store.AppliedLSN() != lsnBefore {
		t.Fatalf("different-owner tombstone over tombstone unexpectedly wrote WAL record")
	}
	if got, st := store.Lookup("acct", "k-tomb-other"); st != cluster.IdemClaimTombstone || got != runB {
		t.Fatalf("Lookup k-tomb-other = (%v, %v), want (%v, Tombstone)", got, st, runB)
	}

	// Case 3: Unexpired entry owned by same runID -> tombstoned preserving min(cur.expiresAtMS, origExpiresAtMS)
	// (or cur.expiresAtMS when origExpiresAtMS <= 0), and idempotent early return once tombstoned.
	claimExp := clk.NowMS() + time.Hour.Milliseconds()
	if _, st, err := store.Claim(ctx, "acct", "k-same-owner-keep", runA, time.Hour); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("Claim k-same-owner-keep = (%v, %v)", st, err)
	}
	// origExpiresAtMS <= 0 keeps cur.expiresAtMS.
	if err := store.TombstoneWithRunID(ctx, "acct", "k-same-owner-keep", runA, 0); err != nil {
		t.Fatalf("TombstoneWithRunID(same owner, origExp=0): %v", err)
	}
	if got, st := store.Lookup("acct", "k-same-owner-keep"); st != cluster.IdemClaimTombstone || got != runA {
		t.Fatalf("Lookup k-same-owner-keep = (%v, %v), want (%v, Tombstone)", got, st, runA)
	}
	// Repeat tombstone with longer expiry is an idempotent no-op (no new WAL record).
	lsnBefore = store.AppliedLSN()
	if err := store.TombstoneWithRunID(ctx, "acct", "k-same-owner-keep", runA, claimExp+(10*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID(same owner repeat): %v", err)
	}
	if store.AppliedLSN() != lsnBefore {
		t.Fatalf("redundant same-owner tombstone unexpectedly wrote WAL record")
	}
	// Shortening expiry with origExpiresAtMS < cur.expiresAtMS clamps to origExpiresAtMS.
	shortExp := clk.NowMS() + (10 * time.Minute).Milliseconds()
	if err := store.TombstoneWithRunID(ctx, "acct", "k-same-owner-keep", runA, shortExp); err != nil {
		t.Fatalf("TombstoneWithRunID(same owner shorter exp): %v", err)
	}

	// Case 4: No unexpired entry -> writes tombstone recording runID if origExpiresAtMS > nowMS, else no-op.
	if err := store.TombstoneWithRunID(ctx, "acct", "k-absent-expired", runC, clk.NowMS()); err != nil {
		t.Fatalf("TombstoneWithRunID(absent expired): %v", err)
	}
	if _, st := store.Lookup("acct", "k-absent-expired"); st != cluster.IdemClaimNotFound {
		t.Fatalf("Lookup k-absent-expired = %v, want NotFound", st)
	}
	if err := store.TombstoneWithRunID(ctx, "acct", "k-absent-future", runC, clk.NowMS()+(30*time.Minute).Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID(absent future): %v", err)
	}
	if got, st := store.Lookup("acct", "k-absent-future"); st != cluster.IdemClaimTombstone || got != runC {
		t.Fatalf("Lookup k-absent-future = (%v, %v), want (%v, Tombstone)", got, st, runC)
	}

	// Verify shortened expiry on k-same-owner-keep took effect before the original 1h TTL.
	clk.Advance(11 * time.Minute)
	if _, st := store.Lookup("acct", "k-same-owner-keep"); st != cluster.IdemClaimNotFound {
		t.Fatalf("k-same-owner-keep should have expired at 10m, got %v", st)
	}
	// k-tomb-other (runB) must still be tombstoned (not shortened by runA's rejected 1m tombstone).
	if got, st := store.Lookup("acct", "k-tomb-other"); st != cluster.IdemClaimTombstone || got != runB {
		t.Fatalf("k-tomb-other at +11m = (%v, %v), want (%v, Tombstone)", got, st, runB)
	}

	// Case 2c: Unexpired entry with zero cur.runID (e.g. legacy snapshot entry, both live and tombstoned)
	// must be treated as cur.runID != runID and left untouched.
	var snapBuf []byte
	snapBuf = binary.LittleEndian.AppendUint32(snapBuf, 0x4944454D) // "IDEM"
	snapBuf = append(snapBuf, 1)                                    // version 1
	snapBuf = binary.LittleEndian.AppendUint32(snapBuf, 2)          // 2 items
	appendSnapItem := func(acct, key string, rid ulid.ULID, expMS int64, tomb bool) {
		snapBuf = binary.LittleEndian.AppendUint32(snapBuf, uint32(len(acct)))
		snapBuf = append(snapBuf, acct...)
		snapBuf = binary.LittleEndian.AppendUint32(snapBuf, uint32(len(key)))
		snapBuf = append(snapBuf, key...)
		snapBuf = append(snapBuf, rid[:]...)
		snapBuf = binary.LittleEndian.AppendUint64(snapBuf, uint64(expMS))
		if tomb {
			snapBuf = append(snapBuf, 1)
		} else {
			snapBuf = append(snapBuf, 0)
		}
	}
	zeroExp := clk.NowMS() + time.Hour.Milliseconds()
	appendSnapItem("acct", "k-zero-owner-live", ulid.ULID{}, zeroExp, false)
	appendSnapItem("acct", "k-zero-owner-tomb", ulid.ULID{}, zeroExp, true)

	snapStore, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:    32,
		Clock:      clk,
		SnapFS:     sim.NewSimFS(sim.NewRand(602)),
		DefaultTTL: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewIdemStore snapStore: %v", err)
	}
	defer func() { _ = snapStore.Close() }()
	if err := snapStore.Restore(snapBuf, 1, 10, 0x1234); err != nil {
		t.Fatalf("Restore zero-owner entries: %v", err)
	}
	if err := snapStore.TombstoneWithRunID(ctx, "acct", "k-zero-owner-live", runA, clk.NowMS()+time.Minute.Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID(zero-owner live): %v", err)
	}
	if got, st := snapStore.Lookup("acct", "k-zero-owner-live"); st != cluster.IdemClaimExists || got != (ulid.ULID{}) {
		t.Fatalf("k-zero-owner-live after non-zero tombstone = (%v, %v), want (zero, Exists)", got, st)
	}
	if err := snapStore.TombstoneWithRunID(ctx, "acct", "k-zero-owner-tomb", runA, clk.NowMS()+time.Minute.Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID(zero-owner tomb): %v", err)
	}
	if got, st := snapStore.Lookup("acct", "k-zero-owner-tomb"); st != cluster.IdemClaimTombstone || got != (ulid.ULID{}) {
		t.Fatalf("k-zero-owner-tomb after non-zero tombstone = (%v, %v), want (zero, Tombstone)", got, st)
	}
}
