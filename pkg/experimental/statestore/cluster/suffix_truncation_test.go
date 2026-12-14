package cluster_test

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestIdemStoreDeferredApplyAndWALOnlyTruncation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_100_000, 0))

	// Primary 1 (Term 1) writes LSN 1..3 (k1, k2, k3).
	p1FS := sim.NewSimFS(sim.NewRand(9701))
	p1WAL, err := wal.Open(p1FS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = p1WAL.Close() }()
	p1Coord := wal.NewNodeWALCoordinator(p1WAL, clk)
	p1, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  30,
		Clock:    clk,
		WALCoord: p1Coord,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = p1.Close() }()
	p1.SetTerm(1)

	var term1Recs []wal.Record
	p1.SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		term1Recs = append(term1Recs, rec)
		p1.SetCommittedLSN(rec.LSN)
		return nil
	}))

	run1 := ulid.MustNew(1_760_100_000_001, nil)
	run2 := ulid.MustNew(1_760_100_000_002, nil)
	run3 := ulid.MustNew(1_760_100_000_003, nil)
	for _, tc := range []struct {
		key string
		id  ulid.ULID
	}{
		{"k1", run1},
		{"k2", run2},
		{"k3", run3},
	} {
		_, st, err := p1.Claim(ctx, "acct", tc.key, tc.id, time.Hour)
		require.NoError(t, err)
		require.Equal(t, cluster.IdemClaimCreated, st)
	}
	require.Len(t, term1Recs, 3)

	// Follower IdemStore with SnapFS + WALCoord.
	folWALFS := sim.NewSimFS(sim.NewRand(9702))
	folSnapFS := sim.NewSimFS(sim.NewRand(9703))
	folWAL, err := wal.Open(folWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4096))
	require.NoError(t, err)
	defer func() { _ = folWAL.Close() }()
	folCoord := wal.NewNodeWALCoordinator(folWAL, clk)
	fol, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  30,
		Clock:    clk,
		WALCoord: folCoord,
		SnapFS:   folSnapFS,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = fol.Close() }()
	fol.UnfenceFollower(1)

	// Replicate LSN 1..3 with leaderCommittedLSN=1: LSN 2..3 must be durable in
	// WAL yet absent from in-memory stripes and excluded from idem.snap.
	require.NoError(t, fol.ApplyReplicatedWithCommit(term1Recs, 1))
	require.Equal(t, uint64(3), fol.DurableLSN())
	require.Equal(t, uint64(1), fol.AppliedLSN())
	require.Equal(t, uint64(1), fol.CommittedLSN())

	got1, st1 := fol.Lookup("acct", "k1")
	require.Equal(t, cluster.IdemClaimExists, st1)
	require.Equal(t, run1, got1)
	_, st2 := fol.Lookup("acct", "k2")
	require.Equal(t, cluster.IdemClaimNotFound, st2)
	_, st3 := fol.Lookup("acct", "k3")
	require.Equal(t, cluster.IdemClaimNotFound, st3)

	// ReclaimWAL must write idem.snap ONLY up to LSN 1 (never including k2/k3)
	// and never advance the WAL checkpoint past AppliedLSN+1.
	require.NoError(t, fol.ReclaimWAL())
	snapCheckStore, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID: 30,
		Clock:   clk,
		SnapFS:  folSnapFS,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = snapCheckStore.Close() }()
	gotSnap1, stSnap1 := snapCheckStore.Lookup("acct", "k1")
	require.Equal(t, cluster.IdemClaimExists, stSnap1)
	require.Equal(t, run1, gotSnap1)
	_, stSnap2 := snapCheckStore.Lookup("acct", "k2")
	require.Equal(t, cluster.IdemClaimNotFound, stSnap2, "idem.snap must never include uncommitted k2")
	_, stSnap3 := snapCheckStore.Lookup("acct", "k3")
	require.Equal(t, cluster.IdemClaimNotFound, stSnap3, "idem.snap must never include uncommitted k3")

	// Truncating below AppliedLSN must return ErrSuffixAlreadyApplied.
	require.ErrorIs(t, fol.TruncateUnappliedSuffix(0, 0, 0), engine.ErrSuffixAlreadyApplied)

	// Truncate unapplied suffix 2..3 back to LSN 1 via WAL-only path.
	anchor := term1Recs[0]
	require.NoError(t, fol.TruncateUnappliedSuffix(anchor.LSN, anchor.Term, anchor.PrefixHash))
	gotTerm, gotDur, gotStaged, gotHash := fol.WALState()
	require.Equal(t, anchor.Term, gotTerm)
	require.Equal(t, anchor.LSN, gotDur)
	require.Equal(t, anchor.LSN, gotStaged)
	require.Equal(t, anchor.PrefixHash, gotHash)

	// Primary 2 (Term 2) forks from anchor LSN 1 with Term 2 barrier (LSN 2),
	// k2Prime (LSN 3), k3Prime (LSN 4), and k4Prime (LSN 5).
	p2FS := sim.NewSimFS(sim.NewRand(9704))
	p2WAL, err := wal.Open(p2FS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = p2WAL.Close() }()
	p2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  30,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(p2WAL, clk),

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = p2.Close() }()
	require.NoError(t, p2.ApplyReplicated(term1Recs[:1]))
	bLSN, err := p2.AppendTermBarrier(2)
	require.NoError(t, err)
	_, _, _, bHash := p2.WALState()
	barrierRec := wal.Record{
		Type:       wal.RecTermBarrier,
		ShardID:    30,
		Term:       2,
		LSN:        bLSN,
		PrefixHash: bHash,
		Payload:    wal.EncodeTermBarrier(wal.TermBarrierPayload{Term: 2, PrevTerm: 1, PrevLSN: 1}),
	}
	p2.SetCommittedLSN(bLSN)

	var term2Recs []wal.Record
	p2.SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		term2Recs = append(term2Recs, rec)
		p2.SetCommittedLSN(rec.LSN)
		return nil
	}))
	run2P := ulid.MustNew(1_760_100_000_012, nil)
	run3P := ulid.MustNew(1_760_100_000_013, nil)
	run4P := ulid.MustNew(1_760_100_000_014, nil)
	for _, tc := range []struct {
		key string
		id  ulid.ULID
	}{
		{"k2-prime", run2P},
		{"k3-prime", run3P},
		{"k4-prime", run4P},
	} {
		_, st, err := p2.Claim(ctx, "acct", tc.key, tc.id, time.Hour)
		require.NoError(t, err)
		require.Equal(t, cluster.IdemClaimCreated, st)
	}

	// Replicate Term 2 barrier + k2-prime + k3-prime buffered (commit=1), then
	// advance via empty commit-advance call to LSN 4.
	batchTerm2 := append([]wal.Record{barrierRec}, term2Recs[:2]...)
	require.NoError(t, fol.ApplyReplicatedWithCommit(batchTerm2, 1))
	require.Equal(t, uint64(4), fol.DurableLSN())
	require.Equal(t, uint64(1), fol.AppliedLSN())
	_, st2P := fol.Lookup("acct", "k2-prime")
	require.Equal(t, cluster.IdemClaimNotFound, st2P)

	require.NoError(t, fol.ApplyReplicatedWithCommit(nil, 4))
	require.Equal(t, uint64(4), fol.AppliedLSN())
	require.Equal(t, uint64(4), fol.CommittedLSN())

	got2P, st2P := fol.Lookup("acct", "k2-prime")
	require.Equal(t, cluster.IdemClaimExists, st2P)
	require.Equal(t, run2P, got2P)
	got3P, st3P := fol.Lookup("acct", "k3-prime")
	require.Equal(t, cluster.IdemClaimExists, st3P)
	require.Equal(t, run3P, got3P)
	_, st2 = fol.Lookup("acct", "k2")
	require.Equal(t, cluster.IdemClaimNotFound, st2)
	_, st3 = fol.Lookup("acct", "k3")
	require.Equal(t, cluster.IdemClaimNotFound, st3)

	// Verify FlushPendingReplicated does not apply uncommitted LSN 5, then drains
	// LSN 5 (k4-prime) once committed.
	require.NoError(t, fol.ApplyReplicatedWithCommit(term2Recs[2:3], 4))
	require.Equal(t, uint64(5), fol.DurableLSN())
	require.Equal(t, uint64(4), fol.AppliedLSN())
	require.NoError(t, fol.FlushPendingReplicated())
	require.Equal(t, uint64(4), fol.AppliedLSN())
	fol.SetCommittedLSN(5)
	require.NoError(t, fol.FlushPendingReplicated())
	require.Equal(t, uint64(5), fol.AppliedLSN())
	got4P, st4P := fol.Lookup("acct", "k4-prime")
	require.Equal(t, cluster.IdemClaimExists, st4P)
	require.Equal(t, run4P, got4P)
}

func TestRF3StaleTermSuffixTruncatedInBandWithoutFullCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	pNode := newTestReplicaNode(t, "node-1", 9801, clk, coord, mt, testNodeOpts{
		ackTimeout: 150 * time.Millisecond,
	})
	defer pNode.close()
	f1Node := newTestReplicaNode(t, "node-2", 9802, clk, coord, mt, testNodeOpts{
		ackTimeout: 150 * time.Millisecond,
	})
	defer f1Node.close()

	var f2NeedCatchup atomic.Int32
	var f2CatchupStarts atomic.Int32
	f2Node := newTestReplicaNode(t, "node-3", 9803, clk, coord, mt, testNodeOpts{
		ackTimeout: 150 * time.Millisecond,
	})
	defer f2Node.close()

	// Wrap f2's RPC handler to assert ZERO MsgCatchupStartReq RPCs ever happen.
	mt.Register(f2Node.addr, func(c context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == cluster.MsgCatchupStartReq {
			f2CatchupStarts.Add(1)
		}
		return f2Node.replica.HandleRPC(c, msgID, payload)
	})
	// Re-create f2 replica with OnPeerNeedCatchup observer while keeping its exact disks/engine.
	f2Node.replica.Stop()
	var err error
	f2Node.replica, err = cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:           1,
		Kind:              cluster.ShardKindRun,
		NodeID:            f2Node.id,
		BootID:            "b3",
		SelfAddr:          f2Node.addr,
		Clock:             clk,
		WALCoord:          f2Node.walCoord,
		Coordinator:       coord,
		Transport:         mt.Client(f2Node.addr),
		Engine:            f2Node.eng,
		DeferredReclaimer: f2Node.reclaimer,
		AckTimeout:        150 * time.Millisecond,
		OnPeerNeedCatchup: func(_ string, _ cluster.ReplAckMsg) {
			f2NeedCatchup.Add(1)
		},
	})
	require.NoError(t, err)

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: pNode.id, Addr: pNode.addr, AZ: "az-1", BootID: "b1"},
			{ID: f1Node.id, Addr: f1Node.addr, AZ: "az-2", BootID: "b2"},
			{ID: f2Node.id, Addr: f2Node.addr, AZ: "az-3", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	for _, n := range []*testReplicaNode{f1Node, f2Node, pNode} {
		grantLease(n.replica, clk, cluster.DefaultLeaseTTL)
		require.NoError(t, n.replica.ApplyTable(ctx, tbl))
	}
	grantLease(pNode.replica, clk, cluster.DefaultLeaseTTL)
	require.True(t, pNode.replica.IsOpen())

	// Commit LSN 1 (Term 1 barrier), LSN 2 (run1), LSN 3 (run2) across all 3 replicas.
	run1 := makeClusterRunID(9801)
	run2 := makeClusterRunID(9802)
	_, err = extCreate(ctx, pNode.eng, makeClusterCreateState(run1, "rf3-k1"))
	require.NoError(t, err)
	_, err = extCreate(ctx, pNode.eng, makeClusterCreateState(run2, "rf3-k2"))
	require.NoError(t, err)

	committedLSN := pNode.eng.CommittedLSN()
	require.Equal(t, uint64(3), committedLSN)
	waitUntil(t, 2*time.Second, "f1 and f2 apply committed LSN 3", func() bool {
		return f1Node.eng.AppliedLSN() >= committedLSN && f2Node.eng.AppliedLSN() >= committedLSN
	})

	// Partition P from F2 while keeping P <-> F1 open, then write uncommitted
	// LSN 4 and LSN 5 on P. Under CommitLevelAll, they replicate durably into
	// F1's WAL but NEVER commit and NEVER apply into F1's memory!
	mt.Partition(pNode.addr, f2Node.addr)

	uncommRun4 := makeClusterRunID(9804)
	uncommRun5 := makeClusterRunID(9805)
	uncommErr4 := make(chan error, 1)
	uncommErr5 := make(chan error, 1)
	go func() {
		_, e := extCreate(ctx, pNode.eng, makeClusterCreateState(uncommRun4, "rf3-uncomm-4"))
		uncommErr4 <- e
	}()
	waitUntil(t, 2*time.Second, "F1 durably persists uncommitted LSN 4", func() bool {
		return f1Node.eng.DurableLSN() >= 4
	})
	go func() {
		_, e := extCreate(ctx, pNode.eng, makeClusterCreateState(uncommRun5, "rf3-uncomm-5"))
		uncommErr5 <- e
	}()
	waitUntil(t, 2*time.Second, "F1 durably persists uncommitted LSN 5", func() bool {
		return f1Node.eng.DurableLSN() >= 5
	})

	// Verify uncommitted LSN 4..5 are in F1's WAL yet invisible in F1's memory!
	require.Equal(t, uint64(5), f1Node.eng.DurableLSN())
	require.Equal(t, uint64(3), f1Node.eng.AppliedLSN())
	ex4, err := f1Node.eng.RecordExists(ctx, uncommRun4.RunID)
	require.NoError(t, err)
	require.False(t, ex4, "uncommitted LSN 4 must not be applied in F1 memory")
	ex5, err := f1Node.eng.RecordExists(ctx, uncommRun5.RunID)
	require.NoError(t, err)
	require.False(t, ex5, "uncommitted LSN 5 must not be applied in F1 memory")
	require.Equal(t, uint64(3), f2Node.eng.DurableLSN())

	// P dies (fully isolated and stopped); elect F2 at Term 2 with
	// NewInSync = [F2, F1] (preserving F1 in InSync — non-shrinking!).
	mt.Partition(pNode.addr, f1Node.addr)
	pNode.replica.Stop()
	require.Error(t, <-uncommErr4)
	require.Error(t, <-uncommErr5)

	curRow, ok := coord.Table().Shard(1)
	require.True(t, ok)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curRow.Epoch,
		ExpectedTerm:    curRow.Term,
		NodeID:          f2Node.id,
		CandidateBootID: "b3",
		CandidateTerm:   1,
		NewInSync:       []string{f2Node.id, f1Node.id},
	})
	require.NoError(t, err)

	// Reconcile F1 and F2 onto Term 2. F2 appends RecTermBarrier(Term 2) at
	// LSN 4 and replicates to F1 -> F1 truncates uncommitted Term 1 LSN 4..5
	// in-band WITHOUT full catchup and WITHOUT shrinking InSync!
	require.NoError(t, f1Node.replica.ApplyTable(ctx, tbl2))
	require.NoError(t, f2Node.replica.ApplyTable(ctx, tbl2))

	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 10*time.Millisecond)
	waitUntil(t, 5*time.Second, "F2 confirms Term 2 barrier with F1 in-band and opens", func() bool {
		grantLease(f2Node.replica, clk, cluster.DefaultLeaseTTL)
		sr, _ := coord.Table().Shard(1)
		return f2Node.replica.Mode() == cluster.ModePrimary &&
			f2Node.replica.IsOpen() &&
			sr.Term == 2 &&
			sr.MinCommittedTerm == 2
	})

	// Verify InSync was NOT shrunk and ZERO catchup was triggered!
	srAfter, _ := coord.Table().Shard(1)
	require.True(t, slices.Equal([]string{f2Node.id, f1Node.id}, srAfter.InSync),
		"InSync must remain [F2, F1] without shrinking, got %v", srAfter.InSync)
	require.Zero(t, f2NeedCatchup.Load(), "F1 must truncate in-band without NeedCatchup")
	require.Zero(t, f2CatchupStarts.Load(), "F1 must truncate in-band without full snapshot catchup")
	require.False(t, f1Node.replica.NeedsCatchup(), "F1 must not latch NeedsCatchup")

	// Commit new Term 2 writes across {F2, F1} and verify full parity!
	term2RunA := makeClusterRunID(9810)
	term2RunB := makeClusterRunID(9811)
	_, err = extCreate(ctx, f2Node.eng, makeClusterCreateState(term2RunA, "rf3-t2-a"))
	require.NoError(t, err)
	_, err = extCreate(ctx, f2Node.eng, makeClusterCreateState(term2RunB, "rf3-t2-b"))
	require.NoError(t, err)

	finalCommitted := f2Node.eng.CommittedLSN()
	waitUntil(t, 3*time.Second, "F1 applies all Term 2 committed writes", func() bool {
		return f1Node.eng.AppliedLSN() >= finalCommitted
	})

	f2Term, f2Dur, _, f2Hash := f2Node.eng.WALState()
	f1Term, f1Dur, _, f1Hash := f1Node.eng.WALState()
	require.Equal(t, f2Term, f1Term)
	require.Equal(t, f2Dur, f1Dur)
	require.Equal(t, f2Hash, f1Hash)

	for _, tc := range []struct {
		name string
		id   statev2.ID
		want bool
	}{
		{"run1", run1, true},
		{"run2", run2, true},
		{"uncommRun4", uncommRun4, false},
		{"uncommRun5", uncommRun5, false},
		{"term2RunA", term2RunA, true},
		{"term2RunB", term2RunB, true},
	} {
		exF2, err := f2Node.eng.RecordExists(ctx, tc.id.RunID)
		require.NoError(t, err)
		require.Equal(t, tc.want, exF2, "F2 Exists(%s)", tc.name)
		exF1, err := f1Node.eng.RecordExists(ctx, tc.id.RunID)
		require.NoError(t, err)
		require.Equal(t, tc.want, exF1, "F1 Exists(%s)", tc.name)
	}
}

func TestPostRestartDivergedSuffixTruncatedCleanly(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_300_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	pNode := newTestReplicaNode(t, "node-1", 9901, clk, coord, mt, testNodeOpts{
		ackTimeout: 150 * time.Millisecond,
	})
	defer pNode.close()
	f1Node := newTestReplicaNode(t, "node-2", 9902, clk, coord, mt, testNodeOpts{
		ackTimeout: 150 * time.Millisecond,
	})
	f2Node := newTestReplicaNode(t, "node-3", 9903, clk, coord, mt, testNodeOpts{
		ackTimeout: 150 * time.Millisecond,
	})
	defer f2Node.close()

	var f2NeedCatchup atomic.Int32
	var f2CatchupStarts atomic.Int32
	mt.Register(f2Node.addr, func(c context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == cluster.MsgCatchupStartReq {
			f2CatchupStarts.Add(1)
		}
		return f2Node.replica.HandleRPC(c, msgID, payload)
	})
	f2Node.replica.Stop()
	var err error
	f2Node.replica, err = cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:           1,
		Kind:              cluster.ShardKindRun,
		NodeID:            f2Node.id,
		BootID:            "b3",
		SelfAddr:          f2Node.addr,
		Clock:             clk,
		WALCoord:          f2Node.walCoord,
		Coordinator:       coord,
		Transport:         mt.Client(f2Node.addr),
		Engine:            f2Node.eng,
		DeferredReclaimer: f2Node.reclaimer,
		AckTimeout:        150 * time.Millisecond,
		OnPeerNeedCatchup: func(_ string, _ cluster.ReplAckMsg) {
			f2NeedCatchup.Add(1)
		},
	})
	require.NoError(t, err)

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: pNode.id, Addr: pNode.addr, AZ: "az-1", BootID: "b1"},
			{ID: f1Node.id, Addr: f1Node.addr, AZ: "az-2", BootID: "b2"},
			{ID: f2Node.id, Addr: f2Node.addr, AZ: "az-3", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	for _, n := range []*testReplicaNode{f1Node, f2Node, pNode} {
		grantLease(n.replica, clk, cluster.DefaultLeaseTTL)
		require.NoError(t, n.replica.ApplyTable(ctx, tbl))
	}
	grantLease(pNode.replica, clk, cluster.DefaultLeaseTTL)
	require.True(t, pNode.replica.IsOpen())

	// Commit LSN 1 (Term 1 barrier), LSN 2 (run1), LSN 3 (run2) across all 3 replicas.
	run1 := makeClusterRunID(9901)
	run2 := makeClusterRunID(9902)
	_, err = extCreate(ctx, pNode.eng, makeClusterCreateState(run1, "restart-k1"))
	require.NoError(t, err)
	_, err = extCreate(ctx, pNode.eng, makeClusterCreateState(run2, "restart-k2"))
	require.NoError(t, err)

	committedLSN := pNode.eng.CommittedLSN()
	require.Equal(t, uint64(3), committedLSN)
	waitUntil(t, 2*time.Second, "f1 and f2 apply committed LSN 3", func() bool {
		return f1Node.eng.AppliedLSN() >= committedLSN && f2Node.eng.AppliedLSN() >= committedLSN
	})

	// Partition P from F2 and write uncommitted LSN 4..5 into F1's WAL.
	mt.Partition(pNode.addr, f2Node.addr)
	uncommRun4 := makeClusterRunID(9904)
	uncommRun5 := makeClusterRunID(9905)
	uncommErr4 := make(chan error, 1)
	uncommErr5 := make(chan error, 1)
	go func() {
		_, e := extCreate(ctx, pNode.eng, makeClusterCreateState(uncommRun4, "restart-uncomm-4"))
		uncommErr4 <- e
	}()
	waitUntil(t, 2*time.Second, "F1 persists uncommitted LSN 4", func() bool {
		return f1Node.eng.DurableLSN() >= 4
	})
	go func() {
		_, e := extCreate(ctx, pNode.eng, makeClusterCreateState(uncommRun5, "restart-uncomm-5"))
		uncommErr5 <- e
	}()
	waitUntil(t, 2*time.Second, "F1 persists uncommitted LSN 5", func() bool {
		return f1Node.eng.DurableLSN() >= 5
	})

	// Isolate/stop P and crash+restart F1 from its durable SimFS disks so F1's
	// local WAL recovery applies uncommitted LSN 4..5 into memory!
	mt.Partition(pNode.addr, f1Node.addr)
	pNode.replica.Stop()
	require.Error(t, <-uncommErr4)
	require.Error(t, <-uncommErr5)

	savedWALFS := f1Node.walFS
	savedColdFS := f1Node.coldFS
	savedAuxFS := f1Node.auxFS
	f1Node.close()

	wRestart, err := wal.Open(savedWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<10))
	require.NoError(t, err)
	wcRestart := wal.NewNodeWALCoordinator(wRestart, clk)
	recRestart := cluster.NewDeferredReclaimer()
	engRestart, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(1),
		engine.WithArenaBytes(4<<20),
		engine.WithMaxRuns(1024),
		engine.WithColdStore(savedColdFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(wcRestart),
		engine.WithReclaimHookWithLSN(recRestart.Hook),
		engine.WithCommitTracking(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	repRestart, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:           1,
		Kind:              cluster.ShardKindRun,
		NodeID:            f1Node.id,
		BootID:            "b2-restarted",
		SelfAddr:          f1Node.addr,
		Clock:             clk,
		WALCoord:          wcRestart,
		Coordinator:       coord,
		Transport:         mt.Client(f1Node.addr),
		Engine:            engRestart,
		DeferredReclaimer: recRestart,
		AckTimeout:        150 * time.Millisecond,
	})
	require.NoError(t, err)
	f1Restarted := &testReplicaNode{
		id:        f1Node.id,
		addr:      f1Node.addr,
		walFS:     savedWALFS,
		coldFS:    savedColdFS,
		auxFS:     savedAuxFS,
		walCoord:  wcRestart,
		eng:       engRestart,
		reclaimer: recRestart,
		replica:   repRestart,
	}
	defer f1Restarted.close()
	mt.Register(f1Restarted.addr, f1Restarted.replica.HandleRPC)

	// Confirm restart replayed uncommitted LSN 4..5 into memory while keeping
	// CommittedLSN at the persisted commit point (3) so uncommitted reads wait!
	require.Equal(t, uint64(5), f1Restarted.eng.DurableLSN())
	require.Equal(t, uint64(5), f1Restarted.eng.AppliedLSN())
	require.Equal(t, uint64(3), f1Restarted.eng.CommittedLSN())
	shortCtx, shortCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err = f1Restarted.eng.RecordExists(shortCtx, uncommRun4.RunID)
	shortCancel()
	require.ErrorIs(t, err, context.DeadlineExceeded, "restart WAL replay must have applied uncommitted LSN 4 to memory (and gated reads on commit)")

	// Elect F2 at Term 2 with NewInSync = [F2, F1]. When F2 replicates Term 2
	// barrier, restarted F1 hits ErrSuffixAlreadyApplied and cleanly truncates
	// via RebuildFromWAL(3) + resetWALToWithAnchor without losing LSN 1..3!
	curRow, ok := coord.Table().Shard(1)
	require.True(t, ok)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   curRow.Epoch,
		ExpectedTerm:    curRow.Term,
		NodeID:          f2Node.id,
		CandidateBootID: "b3",
		CandidateTerm:   1,
		NewInSync:       []string{f2Node.id, f1Restarted.id},
	})
	require.NoError(t, err)

	require.NoError(t, f1Restarted.replica.ApplyTable(ctx, tbl2))
	require.NoError(t, f2Node.replica.ApplyTable(ctx, tbl2))

	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 10*time.Millisecond)
	waitUntil(t, 5*time.Second, "F2 reconciles restarted F1 in-band and opens at Term 2", func() bool {
		grantLease(f2Node.replica, clk, cluster.DefaultLeaseTTL)
		sr, _ := coord.Table().Shard(1)
		return f2Node.replica.Mode() == cluster.ModePrimary &&
			f2Node.replica.IsOpen() &&
			sr.Term == 2 &&
			sr.MinCommittedTerm == 2
	})

	require.Zero(t, f2NeedCatchup.Load(), "restarted F1 must reconcile in-band without NeedCatchup")
	require.Zero(t, f2CatchupStarts.Load(), "restarted F1 must reconcile without full catchup")

	// Write a new Term 2 run on F2 and verify parity across {F2, F1}.
	term2Run := makeClusterRunID(9910)
	_, err = extCreate(ctx, f2Node.eng, makeClusterCreateState(term2Run, "restart-t2-run"))
	require.NoError(t, err)

	finalCommitted := f2Node.eng.CommittedLSN()
	waitUntil(t, 3*time.Second, "restarted F1 applies Term 2 write", func() bool {
		return f1Restarted.eng.AppliedLSN() >= finalCommitted
	})

	for _, tc := range []struct {
		name string
		id   statev2.ID
		want bool
	}{
		{"run1", run1, true},
		{"run2", run2, true},
		{"uncommRun4", uncommRun4, false},
		{"uncommRun5", uncommRun5, false},
		{"term2Run", term2Run, true},
	} {
		exF2, err := f2Node.eng.RecordExists(ctx, tc.id.RunID)
		require.NoError(t, err)
		require.Equal(t, tc.want, exF2, "F2 Exists(%s)", tc.name)
		exF1, err := f1Restarted.eng.RecordExists(ctx, tc.id.RunID)
		require.NoError(t, err)
		require.Equal(t, tc.want, exF1, "F1 Exists(%s)", tc.name)
	}
}
