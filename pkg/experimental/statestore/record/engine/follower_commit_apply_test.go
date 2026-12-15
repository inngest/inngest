package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func newCapturingPrimary(t *testing.T, shardID uint32, clk *sim.SimClock, seed uint64, arena int) (*Engine, func() []wal.Record) {
	t.Helper()
	var mu sync.Mutex
	var captured []wal.Record
	var primary *Engine
	primary, err := New(
		WithShardID(shardID),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(seed))),
		WithKeyTTL(time.Hour),
		WithArenaBytes(arena),
		WithMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if err := waitLocal(); err != nil {
				return err
			}
			mu.Lock()
			captured = append(captured, rec)
			mu.Unlock()
			// the test is the only replica, so the record commits when the
			// local WAL has it.
			primary.SetCommittedLSN(rec.LSN)
			return nil
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = primary.Close() })
	return primary, func() []wal.Record {
		mu.Lock()
		defer mu.Unlock()
		return append([]wal.Record(nil), captured...)
	}
}

// the catchup drain in cluster/catchup.go and the promotion drain in
// cluster/replica.go call FlushPendingReplicatedContext with records above the
// leader commit in ListStaging.  the follower must keep its commit at the
// leader commit and must not apply the records above it.
func TestFollowerFlushPendingKeepsLeaderCommit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	primary, recs := newCapturingPrimary(t, 54, clk, 11, 4<<20)
	follower, err := New(
		WithShardID(54),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(12))),
		WithCommitTracking(true),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()
	_, _, _, err = follower.Fence()
	require.NoError(t, err)
	follower.UnfenceFollower(1)

	ids := []uint64{5401, 5402, 5403}
	for i, s := range ids {
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(s), "fp"+string(rune('a'+i))))
		require.NoError(t, err)
	}
	all := recs()
	leaderCommit := all[0].LSN
	require.NoError(t, follower.ApplyReplicatedWithCommit(all, leaderCommit))
	require.Equal(t, all[len(all)-1].LSN, follower.DurableLSN())

	require.NoError(t, follower.FlushPendingReplicatedContext(ctx))
	require.Equal(t, leaderCommit, follower.CommittedLSN())
	require.Equal(t, leaderCommit, follower.AppliedLSN())
	ok3, err := follower.RecordExists(ctx, makeFenceTestRunID(5403))
	require.NoError(t, err)
	require.False(t, ok3)

	// the leader truncates its uncommitted suffix.  the follower must be able
	// to drop the same records.
	require.NoError(t, follower.TruncateUnappliedSuffix(all[0].LSN, all[0].Term, all[0].PrefixHash))
	require.Equal(t, leaderCommit, follower.DurableLSN())
}

// a committed record that runs out of memory on a follower is in the local
// WAL already.  the follower must retry the apply and spill hot runs to cold.
// an error here makes cluster/follower.go request a snapshot.
func TestFollowerCommittedOOMRetriesWithSpill(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	primary, recs := newCapturingPrimary(t, 53, clk, 1, 64<<20)
	follower, err := New(
		WithShardID(53),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(2))),
		WithColdStore(sim.NewSimFS(sim.NewRand(3)), cold.WithSyncIO(true)),
		WithCommitTracking(true),
		WithKeyTTL(time.Hour),
		WithArenaBytes(8<<20),
	)
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()
	_, _, _, err = follower.Fence()
	require.NoError(t, err)
	follower.UnfenceFollower(1)

	const runs = 1500
	data := make([]byte, 4<<10)
	for i := 0; i < runs; i++ {
		id := makeFenceTestRunID(uint64(9000 + i))
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id, makeFenceTestRunID(uint64(7000+i)).String()))
		require.NoError(t, err)
		_, err = primary.AppendItem(ctx, record.AppendItemReq{
			ID:     id,
			ItemID: "s1",
			Data:   data,
		})
		require.NoError(t, err)
	}
	all := recs()
	last := all[len(all)-1].LSN
	require.NoError(t, follower.ApplyReplicatedWithCommit(all, last))
	require.Equal(t, last, follower.DurableLSN())
	require.Equal(t, last, follower.CommittedLSN())
	require.NoError(t, follower.UnhealthyError())
	require.False(t, follower.Runtime().NeedsCatchup())

	_, _, stepErr := follower.Runtime().StepApplyUpTo(ctx, last)
	t.Logf("step err=%v", stepErr)
	t.Logf("after apply A=%d C=%d stalled=%v", follower.AppliedLSN(), follower.CommittedLSN(), follower.Runtime().ApplyStalled())
	require.Eventually(t, func() bool {
		clk.Advance(10 * time.Millisecond)
		return follower.AppliedLSN() == last
	}, 20*time.Second, 5*time.Millisecond, "applied=%d committed=%d", follower.AppliedLSN(), follower.CommittedLSN())
	for _, i := range []int{0, runs / 2, runs - 1} {
		ok, err := follower.RecordExists(ctx, makeFenceTestRunID(uint64(9000+i)))
		require.NoError(t, err)
		require.True(t, ok, "run %d", i)
	}
}

// without cold storage a transient apply failure leaves the committed record
// staged.  ApplyReplicatedWithCommit must not return the failure, and the
// background applier must apply the record after the failure clears.
func TestFollowerCommittedTransientApplyRetries(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	primary, recs := newCapturingPrimary(t, 55, clk, 21, 4<<20)
	follower, err := New(
		WithShardID(55),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(22))),
		WithCommitTracking(true),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()
	_, _, _, err = follower.Fence()
	require.NoError(t, err)
	follower.UnfenceFollower(1)

	for _, s := range []uint64{5501, 5502} {
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(s), "tr"))
		require.NoError(t, err)
	}
	all := recs()
	last := all[len(all)-1].LSN

	var failing atomic.Bool
	failing.Store(true)
	follower.SetApplyHookForTest(func(rec wal.Record) error {
		if rec.LSN == last && failing.Load() {
			return ErrOutOfMemory
		}
		return nil
	})
	require.NoError(t, follower.ApplyReplicatedWithCommit(all, last))
	require.Equal(t, last, follower.DurableLSN())
	require.Equal(t, last-1, follower.AppliedLSN())
	require.False(t, follower.Runtime().NeedsCatchup())

	failing.Store(false)
	require.Eventually(t, func() bool {
		clk.Advance(10 * time.Millisecond)
		return follower.AppliedLSN() == last
	}, 10*time.Second, time.Millisecond)
	ok, err := follower.RecordExists(ctx, makeFenceTestRunID(5502))
	require.NoError(t, err)
	require.True(t, ok)
}
