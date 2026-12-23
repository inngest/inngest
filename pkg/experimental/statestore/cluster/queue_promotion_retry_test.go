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
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// timeoutDrainStore makes the next promotion drain time out.  beforeFence runs
// after a transfer flushes its peers.
type timeoutDrainStore struct {
	*QueueGroup
	timeouts    atomic.Int32
	beforeFence func()
}

func (s *timeoutDrainStore) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if s.beforeFence != nil {
		s.beforeFence()
	}
	return s.QueueGroup.Fence()
}

func (s *timeoutDrainStore) FlushPendingReplicatedContext(ctx context.Context) error {
	if s.timeouts.Add(-1) >= 0 {
		return context.DeadlineExceeded
	}
	return s.QueueGroup.FlushPendingReplicatedContext(ctx)
}

// timeoutDrainKVStore makes the next promotion drain on a KVGroup time out.
type timeoutDrainKVStore struct {
	*KVGroup
	timeouts atomic.Int32
}

func (s *timeoutDrainKVStore) FlushPendingReplicatedContext(ctx context.Context) error {
	if s.timeouts.Add(-1) >= 0 {
		return context.DeadlineExceeded
	}
	return s.KVGroup.FlushPendingReplicatedContext(ctx)
}

// promotionRetry is a queue shard whose new primary failed a promotion after the
// table confirmed the term.  the WAL of next ends with records that next did
// not apply.  the third replica never runs and is not in InSync.
type promotionRetry struct {
	clk       sys.Clock
	coord     *MemCoordinator
	sid       uint32
	pid       partition.PartitionID
	epoch     partition.OwnershipEpoch
	oldID     string
	newID     string
	deadID    string
	old, next promotionRetryMember
	reqs      []stqueue.EnqueueReq
	// blockAcks stops the replies of the old primary until releaseAcks closes.
	blockAcks   atomic.Bool
	releaseAcks chan struct{}
	oldDown     atomic.Bool
	// rejectTransfer makes the table refuse a planned transfer.
	rejectTransfer atomic.Bool
}

type promotionRetryMember struct {
	store *timeoutDrainStore
	rep   *Replica
}

func (f *promotionRetry) grant(m promotionRetryMember) {
	r, _ := f.coord.Table().Shard(f.sid)
	m.rep.OnReportAckTagged(r.Term, r.Epoch, f.clk.MonoNow(), 5*time.Second, f.clk.NowMS())
}

// opensWithin reports whether next opens before d passes.
func (f *promotionRetry) opensWithin(d time.Duration) bool {
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		f.grant(f.next)
		if f.next.rep.IsOpen() {
			return true
		}
	}
	return false
}

// requireOpenWithReplicatedJobs checks that next opens and that it has every
// job that the old primary replicated.
func (f *promotionRetry) requireOpenWithReplicatedJobs(t *testing.T, ctx context.Context) {
	t.Helper()
	require.True(t, f.opensWithin(10*time.Second), "the primary did not open")
	for _, req := range f.reqs {
		_, err := f.next.store.Enqueue(ctx, f.pid, f.epoch, req)
		require.ErrorIs(t, err, stqueue.ErrDuplicateItem)
	}
}

func (f *promotionRetry) propose(t *testing.T, ctx context.Context, cmd Command) *Table {
	t.Helper()
	row, ok := f.coord.Table().Shard(f.sid)
	require.True(t, ok)
	cmd.ShardID = f.sid
	cmd.ExpectedEpoch = row.Epoch
	cmd.ExpectedTerm = row.Term
	cmd.ProposerNodeID = row.Primary
	cmd.ProposerBootID = row.PrimaryBootID
	tbl, err := f.coord.Propose(ctx, cmd)
	require.NoError(t, err)
	return tbl
}

func newPromotionRetry(t *testing.T, ctx context.Context) *promotionRetry {
	t.Helper()
	clk := sys.NewRealClock()
	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1:9000",
		LeaseTTL:   5 * time.Second,
		MaxDrift:   10 * time.Millisecond,
	})
	t.Cleanup(func() { _ = coord.Close() })
	ids := []string{"n1", "n2", "n3"}
	var nodes []NodeRow
	for _, id := range ids {
		nodes = append(nodes, NodeRow{
			ID:     id,
			Addr:   id + ":9000",
			AZ:     "az-" + id,
			BootID: "b" + id,
			Voter:  true,
		})
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          nodes,
		RF:             3,
		NumQueueShards: 1,
		LeaseTTLMS:     5_000,
		MaxDriftMS:     10,
	})
	require.NoError(t, err)
	f := &promotionRetry{
		clk:         clk,
		coord:       coord,
		sid:         tbl.QueueShardIDs[0],
		epoch:       1,
		releaseAcks: make(chan struct{}),
	}
	f.pid = defaultQueuePartitionIDForGroup(f.sid)
	row, ok := tbl.Shard(f.sid)
	require.True(t, ok)
	f.oldID = row.Primary
	others := slices.DeleteFunc(ids, func(id string) bool { return id == f.oldID })
	f.newID, f.deadID = others[0], others[1]

	// maxCommit hides later commit points from the next primary.
	var maxCommit atomic.Uint64
	for i, id := range []string{f.oldID, f.newID} {
		seed := uint64(8800 + i)
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		openFS, removeFS := newSimColdLogFSFactory(seed + 100)
		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:              f.sid,
			NodeID:               id,
			WALCoord:             wc,
			WAL:                  w,
			MemDB:                mp.DBForGroup(f.sid),
			Clock:                clk,
			StartFenced:          true,
			CommitTracking:       true,
			DeferEngineApply:     true,
			ColdLogFSFactory:     openFS,
			ColdLogRemoveFS:      removeFS,
			ColdLogSegmentSize:   64 << 10,
			DirectColdLeadMS:     60_000,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, err)
		qg.meta.RecordCPKnownEpoch(f.pid, f.epoch)
		qg.meta.RecordCPActivatedEpoch(f.pid, f.epoch)
		_, err = qg.ensurePartition(ctx, f.pid, f.epoch, true, f.epoch)
		require.NoError(t, err)
		m := promotionRetryMember{store: &timeoutDrainStore{QueueGroup: qg}}
		m.rep, err = NewReplica(ReplicaConfig{
			NodeID:      id,
			BootID:      "b" + id,
			ShardID:     f.sid,
			Kind:        ShardKindQueue,
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Transport:   mt.Client(id),
			Store:       m.store,
			ResolveAddr: func(id string) string { return id + ":9000" },
			AckTimeout:  10 * time.Second,
			ProposeFunc: func(ctx context.Context, cmd Command) (*Table, error) {
				if cmd.Type == CmdTransferPrimary && f.rejectTransfer.Load() {
					return nil, ErrInvalidCommand
				}
				return coord.Propose(ctx, cmd)
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			m.rep.Stop()
			_ = qg.Close()
			_ = wc.Close()
			_ = w.Close()
			_ = mp.Close()
		})
		if id == f.oldID {
			f.old = m
		} else {
			f.next = m
		}
		mt.Register(id+":9000", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if id == f.oldID && f.oldDown.Load() {
				return 0, nil, errors.New("node is down")
			}
			if msgID == MsgReplBatch {
				if id == f.oldID && f.blockAcks.Load() {
					select {
					case <-f.releaseAcks:
					case <-ctx.Done():
						return 0, nil, ctx.Err()
					}
				}
				if limit := maxCommit.Load(); id == f.newID && limit > 0 {
					if b, err := DecodeReplBatch(payload); err == nil && b.LeaderCommittedLSN > limit {
						b.LeaderCommittedLSN = limit
						payload = EncodeReplBatch(b)
					}
				}
			}
			return m.rep.HandleRPC(ctx, msgID, payload)
		})
	}

	tbl = f.propose(t, ctx, Command{
		Type:   CmdShrinkInSync,
		NodeID: f.deadID,
	})
	require.NoError(t, f.next.rep.ApplyTable(ctx, tbl))
	require.NoError(t, f.old.rep.ApplyTable(ctx, tbl))
	require.Eventually(t, func() bool {
		f.grant(f.old)
		return f.old.rep.IsOpen() && f.next.store.CommittedLSN() > 0 && f.next.store.CommittedLSN() >= f.old.store.CommittedLSN()
	}, 5*time.Second, time.Millisecond)

	nowMS := clk.NowMS()
	maxCommit.Store(f.next.store.CommittedLSN())
	payload := bytes.Repeat([]byte("job-payload-"), 128) // ~1.5 KiB realistic payload
	for i, leadMS := range []int64{-1_000, 3_600_000} {
		req := stqueue.EnqueueReq{
			Pointer: makeTestPtr(1, 1),
			ItemID:  []byte{'j', byte(i)},
			GroupID: testBytes16(0x31),
			AtMS:    nowMS + leadMS,
			Payload: payload,
		}
		_, err := f.old.store.Enqueue(ctx, f.pid, f.epoch, req)
		require.NoError(t, err)
		f.reqs = append(f.reqs, req)
	}
	require.Greater(t, f.next.store.DurableLSN(), f.next.store.CommittedLSN())

	// the first promotion confirms its term and then fails in the drain.
	tbl = f.propose(t, ctx, Command{
		Type:            CmdTransferPrimary,
		FromNode:        f.oldID,
		ToNode:          f.newID,
		CandidateBootID: "b" + f.newID,
	})
	require.NoError(t, f.old.rep.ApplyTable(ctx, tbl))
	f.next.store.timeouts.Store(1)
	require.ErrorIs(t, f.next.rep.ApplyTable(ctx, tbl), context.DeadlineExceeded)
	row, _ = coord.Table().Shard(f.sid)
	require.Equal(t, row.Term, row.MinCommittedTerm)
	maxCommit.Store(0)
	return f
}

// a promotion can fail after the table confirms its term.  the next promotion
// at that term must still wait for the jobs that the old primary replicated.
// if it does not, a client that repeats its enqueue adds the job a second time.
func TestPromotionRetryRejectsReplicatedEnqueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newPromotionRetry(t, ctx)
	tip := f.next.store.DurableLSN()

	// more than one promotion can fail at the same term.
	for range 2 {
		f.next.store.timeouts.Store(1)
		require.ErrorIs(t, f.next.rep.ApplyTable(ctx, f.coord.Table()), context.DeadlineExceeded)
	}

	f.blockAcks.Store(true)
	retried := make(chan error, 1)
	go func() { retried <- f.next.rep.ApplyTable(ctx, f.coord.Table()) }()
	require.False(t, f.opensWithin(60*time.Millisecond), "a primary opened with commit %d and WAL %d", f.next.store.CommittedLSN(), f.next.store.DurableLSN())
	close(f.releaseAcks)
	require.NoError(t, <-retried)
	f.requireOpenWithReplicatedJobs(t, ctx)
	require.Equal(t, tip, f.next.store.DurableLSN(), "a retry added a second barrier")
}

// the retry must open after a dead peer that it waits for leaves InSync.  if the
// peer stays, the shard has no primary.
func TestPromotionRetryOpensWithoutDeadPeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newPromotionRetry(t, ctx)
	f.oldDown.Store(true)
	require.NoError(t, f.next.rep.ApplyTable(ctx, f.coord.Table()))
	f.requireOpenWithReplicatedJobs(t, ctx)
	row, _ := f.coord.Table().Shard(f.sid)
	require.Equal(t, []string{f.newID}, row.InSync)
}

// a primary that a rejected transfer restores opens before its last records
// commit.  it still has them in memory, so it must reject a repeated enqueue.
func TestTransferRestoreRejectsStagedEnqueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newPromotionRetry(t, ctx)
	require.NoError(t, f.next.rep.ApplyTable(ctx, f.coord.Table()))
	f.requireOpenWithReplicatedJobs(t, ctx)

	jobs := slices.Clone(f.reqs)
	for i := range jobs {
		jobs[i].ItemID = []byte{'s', byte(i)}
	}
	f.next.store.beforeFence = func() {
		f.next.store.beforeFence = nil
		f.blockAcks.Store(true)
		for _, req := range jobs {
			writeCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
			_, err := f.next.store.Enqueue(writeCtx, f.pid, f.epoch, req)
			cancel()
			require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		}
	}
	f.rejectTransfer.Store(true)
	row, _ := f.coord.Table().Shard(f.sid)
	require.Error(t, f.next.rep.ExecuteTransferPrimary(ctx, f.oldID, row.Term))
	require.True(t, f.opensWithin(5*time.Second), "the restored primary waits for a follower")
	require.Less(t, f.next.store.CommittedLSN(), f.next.store.DurableLSN())
	// While the restored primary's own staged records are still uncommitted, a
	// repeated enqueue must neither accept a duplicate nor falsely reject
	// before commit: it blocks on WaitCommittedSinceReset and returns
	// ErrDuplicateItem once the follower acks commit the staged records.
	dupErrs := make([]chan error, len(jobs))
	for i, req := range jobs {
		ch := make(chan error, 1)
		dupErrs[i] = ch
		go func(r stqueue.EnqueueReq) {
			_, err := f.next.store.Enqueue(ctx, f.pid, f.epoch, r)
			ch <- err
		}(req)
	}
	for i, ch := range dupErrs {
		select {
		case err := <-ch:
			t.Fatalf("repeated enqueue %d returned before staged record committed: %v", i, err)
		case <-time.After(30 * time.Millisecond):
		}
	}
	close(f.releaseAcks)
	require.Eventually(t, func() bool {
		f.grant(f.next)
		return f.next.store.CommittedLSN() == f.next.store.DurableLSN()
	}, 5*time.Second, time.Millisecond)
	for _, ch := range dupErrs {
		require.ErrorIs(t, <-ch, stqueue.ErrDuplicateItem)
	}
	require.NoError(t, f.next.store.FlushPendingReplicatedContext(ctx))
	require.Equal(t, f.next.store.DurableLSN(), f.next.store.AppliedLSN())
	for _, req := range jobs {
		_, err := f.next.store.Enqueue(ctx, f.pid, f.epoch, req)
		require.ErrorIs(t, err, stqueue.ErrDuplicateItem)
	}
}

// a table that names another primary ends the wait of a retry.
func TestPromotionRetryStopsWhenSuperseded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newPromotionRetry(t, ctx)
	f.blockAcks.Store(true)
	defer close(f.releaseAcks)
	retried := make(chan error, 1)
	go func() { retried <- f.next.rep.ApplyTable(ctx, f.coord.Table()) }()
	require.False(t, f.opensWithin(20*time.Millisecond))
	tbl := f.propose(t, ctx, Command{
		Type:            CmdTransferPrimary,
		FromNode:        f.newID,
		ToNode:          f.oldID,
		CandidateBootID: "b" + f.oldID,
	})
	require.NoError(t, f.next.rep.ApplyTable(ctx, tbl))
	<-retried
	require.Equal(t, ModeFollower, f.next.rep.Mode())
	require.False(t, f.next.rep.IsOpen())
}

// TestPromotionRetryHonorsInheritedLeases verifies A3 for queue leases: when
// confirmed leases replicated from the old primary sit above CommittedLSN on
// the new primary and its first promotion fails after CmdConfirmTermBarrier,
// the retried promotion at the same term must commit and apply those inherited
// leases before opening so ExtendLease, Requeue, and AckLease all succeed
// instead of rejecting valid leases as invalid/expired.
func TestPromotionRetryHonorsInheritedLeases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1:9000",
		LeaseTTL:   5 * time.Second,
		MaxDrift:   10 * time.Millisecond,
	})
	t.Cleanup(func() { _ = coord.Close() })

	ids := []string{"n1", "n2", "n3"}
	var nodes []NodeRow
	for _, id := range ids {
		nodes = append(nodes, NodeRow{
			ID:     id,
			Addr:   id + ":9000",
			AZ:     "az-" + id,
			BootID: "b" + id,
			Voter:  true,
		})
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          nodes,
		RF:             3,
		NumQueueShards: 1,
		LeaseTTLMS:     5_000,
		MaxDriftMS:     10,
	})
	require.NoError(t, err)

	sid := tbl.QueueShardIDs[0]
	pid := defaultQueuePartitionIDForGroup(sid)
	epoch := partition.OwnershipEpoch(1)
	row, ok := tbl.Shard(sid)
	require.True(t, ok)
	oldID := row.Primary
	others := slices.DeleteFunc(ids, func(id string) bool { return id == oldID })
	newID, deadID := others[0], others[1]

	var maxCommit atomic.Uint64
	var oldM, nextM promotionRetryMember
	for i, id := range []string{oldID, newID} {
		seed := uint64(8900 + i)
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		openFS, removeFS := newSimColdLogFSFactory(seed + 100)
		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:              sid,
			NodeID:               id,
			WALCoord:             wc,
			WAL:                  w,
			MemDB:                mp.DBForGroup(sid),
			Clock:                clk,
			StartFenced:          true,
			CommitTracking:       true,
			DeferEngineApply:     true,
			ColdLogFSFactory:     openFS,
			ColdLogRemoveFS:      removeFS,
			ColdLogSegmentSize:   64 << 10,
			DirectColdLeadMS:     60_000,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, err)
		qg.meta.RecordCPKnownEpoch(pid, epoch)
		qg.meta.RecordCPActivatedEpoch(pid, epoch)
		_, err = qg.ensurePartition(ctx, pid, epoch, true, epoch)
		require.NoError(t, err)
		m := promotionRetryMember{store: &timeoutDrainStore{QueueGroup: qg}}
		m.rep, err = NewReplica(ReplicaConfig{
			NodeID:      id,
			BootID:      "b" + id,
			ShardID:     sid,
			Kind:        ShardKindQueue,
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Transport:   mt.Client(id),
			Store:       m.store,
			ResolveAddr: func(id string) string { return id + ":9000" },
			AckTimeout:  10 * time.Second,
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			m.rep.Stop()
			_ = qg.Close()
			_ = wc.Close()
			_ = w.Close()
			_ = mp.Close()
		})
		if id == oldID {
			oldM = m
		} else {
			nextM = m
		}
		mt.Register(id+":9000", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgReplBatch {
				if limit := maxCommit.Load(); id == newID && limit > 0 {
					if b, err := DecodeReplBatch(payload); err == nil && b.LeaderCommittedLSN > limit {
						b.LeaderCommittedLSN = limit
						payload = EncodeReplBatch(b)
					}
				}
			}
			return m.rep.HandleRPC(ctx, msgID, payload)
		})
	}

	grant := func(m promotionRetryMember) {
		r, _ := coord.Table().Shard(sid)
		m.rep.OnReportAckTagged(r.Term, r.Epoch, clk.MonoNow(), 5*time.Second, clk.NowMS())
	}

	tbl, err = coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         deadID,
	})
	require.NoError(t, err)
	require.NoError(t, nextM.rep.ApplyTable(ctx, tbl))
	require.NoError(t, oldM.rep.ApplyTable(ctx, tbl))
	require.Eventually(t, func() bool {
		grant(oldM)
		return oldM.rep.IsOpen() && nextM.store.CommittedLSN() > 0 && nextM.store.CommittedLSN() >= oldM.store.CommittedLSN()
	}, 5*time.Second, time.Millisecond)

	// Enqueue 3 due jobs and let them commit on both replicas first.
	ptr := makeTestPtr(2, 1)
	nowMS := clk.NowMS()
	payload := bytes.Repeat([]byte("lease-job-"), 150) // ~1.5 KiB
	for _, name := range []string{"lease-ack", "lease-requeue", "lease-confirm"} {
		_, err := oldM.store.Enqueue(ctx, pid, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(name),
			GroupID: testBytes16(0x41),
			AtMS:    nowMS - 1_000,
			Payload: payload,
		})
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		return nextM.store.CommittedLSN() >= oldM.store.CommittedLSN()
	}, 5*time.Second, time.Millisecond)

	// Hide further commit advances from nextM, then claim+confirm two jobs on oldM.
	// The confirmed lease WAL records replicate to nextM above nextM.CommittedLSN().
	maxCommit.Store(nextM.store.CommittedLSN())
	claimResp, err := oldM.store.ClaimBatch(ctx, pid, epoch, queueengine.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    2,
		MaxBytes:    1 << 20,
		LeaseTTLMS:  30_000,
		Provisional: false,
		ClientID:    "worker-old",
	})
	require.NoError(t, err)
	require.Len(t, claimResp.Items, 2)
	require.Greater(t, nextM.store.DurableLSN(), nextM.store.CommittedLSN())

	// Transfer primary to nextM; fail first promotion after CmdConfirmTermBarrier
	// via drain timeout, then retry at the same term.
	row, _ = coord.Table().Shard(sid)
	tbl, err = coord.Propose(ctx, Command{
		Type:            CmdTransferPrimary,
		ShardID:         sid,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		ProposerNodeID:  row.Primary,
		ProposerBootID:  row.PrimaryBootID,
		FromNode:        oldID,
		ToNode:          newID,
		CandidateBootID: "b" + newID,
	})
	require.NoError(t, err)
	require.NoError(t, oldM.rep.ApplyTable(ctx, tbl))
	nextM.store.timeouts.Store(1)
	require.ErrorIs(t, nextM.rep.ApplyTable(ctx, tbl), context.DeadlineExceeded)
	row, _ = coord.Table().Shard(sid)
	require.Equal(t, row.Term, row.MinCommittedTerm)

	maxCommit.Store(0)
	require.NoError(t, nextM.rep.ApplyTable(ctx, coord.Table()))
	require.Eventually(t, func() bool {
		grant(nextM)
		return nextM.rep.IsOpen()
	}, 5*time.Second, time.Millisecond)
	require.GreaterOrEqual(t, nextM.store.CommittedLSN(), nextM.store.DurableLSN())

	// Inherited confirmed lease #0: ExtendLease and AckLease must succeed.
	item0 := claimResp.Items[0]
	require.NoError(t, nextM.store.ExtendLease(ctx, pid, epoch, queueengine.ExtendLeaseReq{
		ItemKey:       item0.ItemKey,
		Token:         item0.Token,
		NewLeaseTTLMS: 30_000,
		ClientID:      "worker-old",
	}))
	require.NoError(t, nextM.store.AckLease(ctx, pid, epoch, queueengine.AckLeaseReq{
		ItemKey:  item0.ItemKey,
		Token:    item0.Token,
		ClientID: "worker-old",
	}))

	// Inherited confirmed lease #1: Requeue must succeed.
	item1 := claimResp.Items[1]
	require.NoError(t, nextM.store.Requeue(ctx, pid, epoch, queueengine.RequeueReq{
		ItemKey:  item1.ItemKey,
		Token:    item1.Token,
		NewAtMS:  clk.NowMS() - 500,
		ClientID: "worker-old",
	}))

	// The remaining unclaimed job (plus the requeued job) can be provisionally
	// claimed and confirmed cleanly on nextM.
	provResp, err := nextM.store.ClaimBatch(ctx, pid, epoch, queueengine.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    2,
		MaxBytes:    1 << 20,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "worker-next",
	})
	require.NoError(t, err)
	require.Len(t, provResp.Items, 2)
	for _, it := range provResp.Items {
		conf, err := nextM.store.ConfirmLease(ctx, pid, epoch, queueengine.ConfirmLeaseReq{
			ItemKey:    it.ItemKey,
			Token:      it.Token,
			LeaseTTLMS: 30_000,
			ClientID:   "worker-next",
		})
		require.NoError(t, err)
		require.NotZero(t, conf.LeaseExpiresAtMS)
		require.NoError(t, nextM.store.AckLease(ctx, pid, epoch, queueengine.AckLeaseReq{
			ItemKey:  it.ItemKey,
			Token:    conf.Token,
			ClientID: "worker-next",
		}))
	}
}

// TestPromotionRetryEnforcesInheritedKVFreeze verifies A17: when a KV partition
// freeze (kvPartOpFreeze) is replicated from the old primary to a follower
// above CommittedLSN and that follower fails its first promotion after
// CmdConfirmTermBarrier (e.g. drain timeout) and retries at the same term, it
// must NOT open before the inherited kvPartOpFreeze commits and applies. Once
// it opens, writes to that frozen partition must be rejected with ErrPartFrozen.
func TestPromotionRetryEnforcesInheritedKVFreeze(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1:9000",
		LeaseTTL:   5 * time.Second,
		MaxDrift:   10 * time.Millisecond,
	})
	t.Cleanup(func() { _ = coord.Close() })

	ids := []string{"n1", "n2", "n3"}
	var nodes []NodeRow
	for _, id := range ids {
		nodes = append(nodes, NodeRow{
			ID:     id,
			Addr:   id + ":9000",
			AZ:     "az-" + id,
			BootID: "b" + id,
			Voter:  true,
		})
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:        CmdInit,
		Nodes:       nodes,
		RF:          3,
		NumKVShards: 1,
		LeaseTTLMS:  5_000,
		MaxDriftMS:  10,
	})
	require.NoError(t, err)

	sid := tbl.KVShardIDs[0]
	pid := defaultKVPartitionIDForGroup(sid)
	epoch := partition.OwnershipEpoch(1)
	row, ok := tbl.Shard(sid)
	require.True(t, ok)
	oldID := row.Primary
	others := slices.DeleteFunc(ids, func(id string) bool { return id == oldID })
	newID, deadID := others[0], others[1]

	type kvMember struct {
		store *timeoutDrainKVStore
		rep   *Replica
	}
	var (
		oldM, nextM kvMember
		maxCommit   atomic.Uint64
		blockAcks   atomic.Bool
		releaseAcks = make(chan struct{})
	)
	for i, id := range []string{oldID, newID} {
		seed := uint64(9100 + i)
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		kvg, err := OpenKVGroup(KVGroupConfig{
			GroupID:          sid,
			NodeID:           id,
			WALCoord:         wc,
			WAL:              w,
			MemDB:            mp.DBForGroup(sid),
			Clock:            clk,
			StartFenced:      true,
			CommitTracking:   true,
			DeferEngineApply: true,
		})
		require.NoError(t, err)
		kvg.meta.RecordCPKnownEpoch(pid, epoch)
		kvg.meta.RecordCPActivatedEpoch(pid, epoch)
		_, err = kvg.ensurePartition(ctx, pid, epoch, true, epoch)
		require.NoError(t, err)
		m := kvMember{store: &timeoutDrainKVStore{KVGroup: kvg}}
		m.rep, err = NewReplica(ReplicaConfig{
			NodeID:      id,
			BootID:      "b" + id,
			ShardID:     sid,
			Kind:        ShardKindKV,
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Transport:   mt.Client(id),
			Store:       m.store,
			ResolveAddr: func(id string) string { return id + ":9000" },
			AckTimeout:  10 * time.Second,
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			m.rep.Stop()
			_ = kvg.Close()
			_ = wc.Close()
			_ = w.Close()
			_ = mp.Close()
		})
		if id == oldID {
			oldM = m
		} else {
			nextM = m
		}
		mt.Register(id+":9000", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgReplBatch {
				if id == oldID && blockAcks.Load() {
					select {
					case <-releaseAcks:
					case <-ctx.Done():
						return 0, nil, ctx.Err()
					}
				}
				if limit := maxCommit.Load(); id == newID && limit > 0 {
					if b, err := DecodeReplBatch(payload); err == nil && b.LeaderCommittedLSN > limit {
						b.LeaderCommittedLSN = limit
						payload = EncodeReplBatch(b)
					}
				}
			}
			return m.rep.HandleRPC(ctx, msgID, payload)
		})
	}

	grant := func(m kvMember) {
		r, _ := coord.Table().Shard(sid)
		m.rep.OnReportAckTagged(r.Term, r.Epoch, clk.MonoNow(), 5*time.Second, clk.NowMS())
	}

	tbl, err = coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         deadID,
	})
	require.NoError(t, err)
	require.NoError(t, nextM.rep.ApplyTable(ctx, tbl))
	require.NoError(t, oldM.rep.ApplyTable(ctx, tbl))
	require.Eventually(t, func() bool {
		grant(oldM)
		return oldM.rep.IsOpen() && nextM.store.CommittedLSN() > 0 && nextM.store.CommittedLSN() >= oldM.store.CommittedLSN()
	}, 5*time.Second, time.Millisecond)

	// Write a seed KV entry and let both replicas commit it.
	key := makeDirKey(t, byte(pid), kvstore.KindValue, "freeze", "d", "k-freeze")
	partOld, _, err := oldM.store.PartitionForAccess(pid, epoch, true)
	require.NoError(t, err)
	require.NoError(t, oldM.store.withPartitionMutation(ctx, partOld, epoch, func(wctx context.Context, tbl *kvengine.Table) error {
		_, setErr := tbl.Set(wctx, kvstore.SetReq{Key: key, Value: bytes.Repeat([]byte("v1-"), 512)})
		return setErr
	}))
	require.Eventually(t, func() bool {
		return nextM.store.CommittedLSN() >= oldM.store.CommittedLSN()
	}, 5*time.Second, time.Millisecond)

	// Hide further commit advances from nextM, then freeze pid on oldM.
	// kvPartOpFreeze is replicated to nextM's WAL above nextM.CommittedLSN(),
	// so nextM's in-memory partition is NOT yet marked frozen before commit.
	maxCommit.Store(nextM.store.CommittedLSN())
	freezeResp, err := oldM.store.FreezePartition(ctx, PartFreezeReq{
		PartitionID:   pid,
		ExpectedEpoch: epoch,
	})
	require.NoError(t, err)
	require.True(t, freezeResp.Committed)
	require.Greater(t, nextM.store.DurableLSN(), nextM.store.CommittedLSN())

	// Transfer primary to nextM; fail first promotion after CmdConfirmTermBarrier
	// via drain timeout.
	row, _ = coord.Table().Shard(sid)
	tbl, err = coord.Propose(ctx, Command{
		Type:            CmdTransferPrimary,
		ShardID:         sid,
		ExpectedEpoch:   row.Epoch,
		ExpectedTerm:    row.Term,
		ProposerNodeID:  row.Primary,
		ProposerBootID:  row.PrimaryBootID,
		FromNode:        oldID,
		ToNode:          newID,
		CandidateBootID: "b" + newID,
	})
	require.NoError(t, err)
	require.NoError(t, oldM.rep.ApplyTable(ctx, tbl))
	nextM.store.timeouts.Store(1)
	require.ErrorIs(t, nextM.rep.ApplyTable(ctx, tbl), context.DeadlineExceeded)
	row, _ = coord.Table().Shard(sid)
	require.Equal(t, row.Term, row.MinCommittedTerm)

	// Retry promotion at the same term while acks from oldM are blocked:
	// nextM MUST stay closed until the inherited kvPartOpFreeze commits.
	maxCommit.Store(0)
	blockAcks.Store(true)
	retried := make(chan error, 1)
	go func() { retried <- nextM.rep.ApplyTable(ctx, coord.Table()) }()
	opensWithin := func(d time.Duration) bool {
		for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			grant(nextM)
			if nextM.rep.IsOpen() {
				return true
			}
		}
		return false
	}
	require.False(t, opensWithin(60*time.Millisecond), "KV primary opened with uncommitted inherited freeze: commit=%d wal=%d", nextM.store.CommittedLSN(), nextM.store.DurableLSN())

	close(releaseAcks)
	require.NoError(t, <-retried)
	require.True(t, opensWithin(10*time.Second), "KV primary did not open after acks resumed")
	require.GreaterOrEqual(t, nextM.store.CommittedLSN(), nextM.store.DurableLSN())

	// Once open, both PartitionForAccess and withPartitionMutation must reject
	// writes to the frozen partition with ErrPartFrozen (A17 closed).
	_, _, accessErr := nextM.store.PartitionForAccess(pid, epoch, true)
	require.ErrorIs(t, accessErr, ErrPartFrozen)
	partNext := nextM.store.partition(pid)
	require.NotNil(t, partNext)
	mutErr := nextM.store.withPartitionMutation(ctx, partNext, epoch, func(wctx context.Context, tbl *kvengine.Table) error {
		_, setErr := tbl.Set(wctx, kvstore.SetReq{Key: key, Value: []byte("bypass-write-must-fail")})
		return setErr
	})
	require.ErrorIs(t, mutErr, ErrPartFrozen)
}

// TestStateStoreProtocolSameTermPromotionRetryConform executes a real 3-node
// RF=3 QueueGroup cluster through a planned transfer whose target fails its
// first promotion after CmdConfirmTermBarrier (drain timeout) and then retries
// promotion at the same term, and validates the resulting trace against
// cluster/spec/StateStoreProtocol.tla with OpenCoversInherited enabled and
// zero -stutter via `everystate conform`.
func TestStateStoreProtocolSameTermPromotionRetryConform(t *testing.T) {
	everystateBin, err := exec.LookPath("everystate")
	if err != nil {
		const brewPath = "/opt/homebrew/bin/everystate"
		if _, statErr := os.Stat(brewPath); statErr == nil {
			everystateBin = brewPath
		}
	}
	if everystateBin == "" {
		if os.Getenv("CI") != "" || os.Getenv("REQUIRE_EVERYSTATE") != "" {
			t.Fatal("everystate binary not found in PATH")
		}
		t.Skip("everystate binary not found in PATH")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	mt := NewMemTransport(clk)
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1:9000",
		LeaseTTL:   5 * time.Second,
		MaxDrift:   10 * time.Millisecond,
	})
	t.Cleanup(func() { _ = coord.Close() })

	nodeIDs := []string{"n1", "n2", "n3"}
	var nodes []NodeRow
	for _, id := range nodeIDs {
		nodes = append(nodes, NodeRow{
			ID:     id,
			Addr:   id + ":9000",
			AZ:     "az-" + id,
			BootID: "b" + id,
			Voter:  true,
		})
	}
	tbl, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          nodes,
		RF:             3,
		NumQueueShards: 1,
		LeaseTTLMS:     5_000,
		MaxDriftMS:     10,
	})
	require.NoError(t, err)

	sid := tbl.QueueShardIDs[0]
	pid := defaultQueuePartitionIDForGroup(sid)
	epoch := partition.OwnershipEpoch(1)
	row, ok := tbl.Shard(sid)
	require.True(t, ok)
	oldID := row.Primary
	var others []string
	for _, id := range nodeIDs {
		if id != oldID {
			others = append(others, id)
		}
	}
	newID, thirdID := others[0], others[1]

	type conformMember struct {
		store *timeoutDrainStore
		rep   *Replica
		wal   *wal.WAL
	}
	members := make(map[string]conformMember, len(nodeIDs))
	var (
		maxCommit atomic.Uint64
		oldDown   atomic.Bool
	)

	type traceLogRec struct {
		Term      int  `json:"term"`
		LSN       int  `json:"lsn"`
		IsBarrier bool `json:"isBarrier"`
	}
	type traceObs struct {
		Action string         `json:"action,omitempty"`
		Params any            `json:"params,omitempty"`
		State  map[string]any `json:"state"`
	}

	var (
		traceMu     sync.Mutex
		traceActive bool
		epochOffset uint64
		obs         []traceObs
		schedule    []string
	)
	readWAL := func(id string) []traceLogRec {
		m := members[id]
		st, ok := m.wal.ShardState(sid)
		require.True(t, ok)
		recs := make([]traceLogRec, 0, st.DurableLSN)
		if st.DurableLSN > 0 {
			err := m.wal.ReplayShardRange(sid, 1, st.DurableLSN, func(rec wal.Record) error {
				switch rec.Type {
				case wal.RecShardReset, wal.RecShardTruncate:
					return nil
				}
				recs = append(recs, traceLogRec{
					Term:      int(rec.Term),
					LSN:       int(rec.LSN),
					IsBarrier: rec.Type == wal.RecTermBarrier,
				})
				return nil
			})
			require.NoError(t, err)
		}
		return recs
	}
	buildState := func(curTbl *Table, includeReplicaViews bool) map[string]any {
		sr, ok := curTbl.Shard(sid)
		require.True(t, ok)
		specEpoch := 1
		if sr.Epoch > epochOffset {
			specEpoch = int(sr.Epoch - epochOffset)
		}
		nodeBoot := make(map[string]any, len(nodeIDs))
		localBoot := make(map[string]any, len(nodeIDs))
		partitioned := make(map[string]any, len(nodeIDs))
		commits := make(map[string]any, len(nodeIDs))
		logs := make(map[string]any, len(nodeIDs))
		for _, id := range nodeIDs {
			nodeBoot[id] = 1
			localBoot[id] = 1
			partitioned[id] = false
			commits[id] = int(members[id].store.CommittedLSN())
		}
		for _, id := range nodeIDs {
			logs[id] = readWAL(id)
		}
		nonNil := func(in []string) []string {
			if len(in) == 0 {
				return []string{}
			}
			return slices.Clone(in)
		}
		st := map[string]any{
			"epoch":               specEpoch,
			"term":                int(sr.Term),
			"minCommittedTerm":    int(sr.MinCommittedTerm),
			"primary":             sr.Primary,
			"primaryBoot":         1,
			"inSync":              nonNil(sr.InSync),
			"expanding":           nonNil(sr.Expanding),
			"preBarrierInSync":    nonNil(sr.PreBarrierInSync),
			"waitLeaseBeforeOpen": sr.WaitLeaseBeforeOpen,
			"nodeBoot":            nodeBoot,
			"localBoot":           localBoot,
			"partitioned":         partitioned,
			"durableLog":          logs,
			"commitLSN":           commits,
		}
		if includeReplicaViews {
			nowMono := clk.MonoNow()
			serving := make(map[string]any, len(nodeIDs))
			promoting := make(map[string]any, len(nodeIDs))
			recovering := make(map[string]any, len(nodeIDs))
			planned := make(map[string]any, len(nodeIDs))
			nodeTerm := make(map[string]any, len(nodeIDs))
			nodePrimary := make(map[string]any, len(nodeIDs))
			replCommit := make(map[string]any, len(nodeIDs))
			for _, id := range nodeIDs {
				rep := members[id].rep
				mode := rep.Mode()
				serving[id] = mode == ModePrimary && rep.IsOpen() && rep.Lease().Valid(nowMono) && !rep.HasPlannedTransfer(0)
				promoting[id] = rep.IsPromoting()
				recovering[id] = mode == ModeRecovering
				planned[id] = rep.HasPlannedTransfer(0)
				nodeTerm[id] = int(rep.CurrentTerm())
				if mode == ModePrimary || rep.IsPromoting() {
					if rp := rep.Replicator(); rp != nil {
						nodePrimary[id] = id
						replCommit[id] = int(rp.CommittedLSN())
					} else {
						nodePrimary[id] = "none"
						replCommit[id] = 0
					}
				} else {
					nodePrimary[id] = "none"
					replCommit[id] = 0
				}
			}
			st["serving"] = serving
			st["promoting"] = promoting
			st["recovering"] = recovering
			st["plannedTransfer"] = planned
			st["nodeTerm"] = nodeTerm
			st["nodePrimary"] = nodePrimary
			st["replCommit"] = replCommit
		}
		return st
	}
	recordObs := func(action string, params any, curTbl *Table, includeViews bool) {
		traceMu.Lock()
		defer traceMu.Unlock()
		if !traceActive {
			return
		}
		if action != "" {
			schedule = append(schedule, action)
		}
		obs = append(obs, traceObs{
			Action: action,
			Params: params,
			State:  buildState(curTbl, includeViews),
		})
	}

	for i, id := range nodeIDs {
		seed := uint64(9300 + i)
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
		require.NoError(t, err)
		openFS, removeFS := newSimColdLogFSFactory(seed + 100)
		qg, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:              sid,
			NodeID:               id,
			WALCoord:             wc,
			WAL:                  w,
			MemDB:                mp.DBForGroup(sid),
			Clock:                clk,
			StartFenced:          true,
			CommitTracking:       true,
			DeferEngineApply:     true,
			ColdLogFSFactory:     openFS,
			ColdLogRemoveFS:      removeFS,
			ColdLogSegmentSize:   64 << 10,
			DirectColdLeadMS:     60_000,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, err)
		qg.meta.RecordCPKnownEpoch(pid, epoch)
		qg.meta.RecordCPActivatedEpoch(pid, epoch)
		_, err = qg.ensurePartition(ctx, pid, epoch, true, epoch)
		require.NoError(t, err)
		m := conformMember{store: &timeoutDrainStore{QueueGroup: qg}, wal: w}
		nodeID := id
		m.rep, err = NewReplica(ReplicaConfig{
			NodeID:      id,
			BootID:      "b" + id,
			ShardID:     sid,
			Kind:        ShardKindQueue,
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Transport:   mt.Client(id),
			Store:       m.store,
			ResolveAddr: func(id string) string { return id + ":9000" },
			AckTimeout:  10 * time.Second,
			TraceSink: func(ev TraceEvent) {
				if ev.Action == "PrepareTransfer" && len(ev.Params) >= 1 {
					if to, ok := ev.Params[0].(string); ok {
						recordObs("PrepareTransfer", []any{nodeID, to}, coord.Table(), false)
					}
				}
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() {
			m.rep.Stop()
			_ = qg.Close()
			_ = wc.Close()
			_ = w.Close()
			_ = mp.Close()
		})
		members[id] = m
		mt.Register(id+":9000", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if id == oldID && oldDown.Load() {
				return 0, nil, errors.New("node is down")
			}
			if msgID == MsgReplBatch {
				if limit := maxCommit.Load(); id == newID && limit > 0 {
					if b, err := DecodeReplBatch(payload); err == nil && b.LeaderCommittedLSN > limit {
						b.LeaderCommittedLSN = limit
						payload = EncodeReplBatch(b)
					}
				}
			}
			return m.rep.HandleRPC(ctx, msgID, payload)
		})
	}

	grant := func(id string) {
		r, _ := coord.Table().Shard(sid)
		members[id].rep.OnReportAckTagged(r.Term, r.Epoch, clk.MonoNow(), 5*time.Second, clk.NowMS())
	}

	// Bring all 3 replicas to StateStoreProtocol!Init (term=1, minCommittedTerm=1,
	// all 3 nodes have barrier LSN 1 committed, oldID serving).
	for _, id := range []string{newID, thirdID, oldID} {
		require.NoError(t, members[id].rep.ApplyTable(ctx, tbl))
	}
	require.Eventually(t, func() bool {
		grant(oldID)
		sr, _ := coord.Table().Shard(sid)
		if sr.MinCommittedTerm != 1 || !members[oldID].rep.IsOpen() {
			return false
		}
		for _, id := range nodeIDs {
			if members[id].store.DurableLSN() != 1 || members[id].store.CommittedLSN() != 1 {
				return false
			}
		}
		return true
	}, 5*time.Second, time.Millisecond)

	// Start trace recording at Init.
	initTbl := coord.Table()
	initSR, _ := initTbl.Shard(sid)
	traceMu.Lock()
	if initSR.Epoch >= 1 {
		epochOffset = initSR.Epoch - 1
	}
	initState := buildState(initTbl, true)
	initState["now"] = 0
	obs = append(obs, traceObs{State: initState})
	traceActive = true
	traceMu.Unlock()

	coord.SetOnApply(func(cmd Command, prev, next *Table) {
		if cmd.ShardID != 0 && cmd.ShardID != sid {
			return
		}
		sr, _ := next.Shard(sid)
		prevSR, _ := prev.Shard(sid)
		switch cmd.Type {
		case CmdShrinkInSync:
			recordObs("ShrinkInSync", []any{prevSR.Primary, cmd.NodeID}, next, false)
		case CmdTransferPrimary:
			recordObs("CommitTransferPrimary", []any{cmd.FromNode, cmd.ToNode}, next, false)
		case CmdConfirmTermBarrier:
			recordObs("ConfirmTermBarrier", []any{sr.Primary}, next, false)
		}
	})

	// 1. Shrink thirdID out of InSync.
	sr, _ := coord.Table().Shard(sid)
	tbl, err = coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		NodeID:         thirdID,
	})
	require.NoError(t, err)
	require.NoError(t, members[oldID].rep.ApplyTable(ctx, tbl))
	require.NoError(t, members[newID].rep.ApplyTable(ctx, tbl))

	// 2. Cap newID's observed commit at LSN 1, enqueue one job on oldID, and
	// wait for newID to persist LSN 2 uncommitted.
	maxCommit.Store(1)
	req := stqueue.EnqueueReq{
		Pointer: makeTestPtr(3, 1),
		ItemID:  []byte("conform-job-1"),
		GroupID: testBytes16(0x55),
		AtMS:    clk.NowMS() - 1_000,
		Payload: bytes.Repeat([]byte("conform-"), 192),
	}
	_, err = members[oldID].store.Enqueue(ctx, pid, epoch, req)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return members[newID].store.DurableLSN() == 2 && members[oldID].store.CommittedLSN() == 2
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, uint64(1), members[newID].store.CommittedLSN())
	recordObs("", nil, coord.Table(), false)

	// 3. Real planned transfer oldID -> newID (term 2).
	require.NoError(t, members[oldID].rep.ExecuteTransferPrimary(ctx, newID, 1))
	tbl = coord.Table()
	require.NoError(t, members[oldID].rep.ApplyTable(ctx, tbl))
	require.NoError(t, members[thirdID].rep.ApplyTable(ctx, tbl))

	// 4. First promotion on newID confirms term 2 barrier then fails at drain.
	members[newID].store.timeouts.Store(1)
	require.ErrorIs(t, members[newID].rep.ApplyTable(ctx, tbl), context.DeadlineExceeded)
	require.False(t, members[newID].rep.IsOpen())
	require.Equal(t, uint64(1), members[newID].store.CommittedLSN())
	require.Equal(t, uint64(3), members[newID].store.DurableLSN())
	recordObs("", nil, coord.Table(), true)

	// 5. Same-term retry on newID while oldID is down: newID waits for
	// inherited LSN 2 + barrier LSN 3, shrinks dead oldID out of InSync,
	// commits & applies LSN 3, and only then opens — satisfying
	// OpenCoversInherited.
	maxCommit.Store(0)
	oldDown.Store(true)
	require.NoError(t, members[newID].rep.ApplyTable(ctx, coord.Table()))
	require.Eventually(t, func() bool {
		grant(newID)
		return members[newID].rep.IsOpen()
	}, 10*time.Second, time.Millisecond)
	require.Equal(t, uint64(3), members[newID].store.CommittedLSN())
	require.Equal(t, uint64(3), members[newID].store.AppliedLSN())
	_, dupErr := members[newID].store.Enqueue(ctx, pid, epoch, req)
	require.ErrorIs(t, dupErr, stqueue.ErrDuplicateItem)
	recordObs("", nil, coord.Table(), true)

	// Build temporary spec copy with OpenCoversInherited enabled and run
	// everystate conform WITHOUT -stutter.
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	specSrcDir := filepath.Join(filepath.Dir(thisFile), "spec")
	workDir := t.TempDir()

	baseSpec, err := os.ReadFile(filepath.Join(specSrcDir, "StateStoreProtocol.tla"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "StateStoreProtocol.tla"), baseSpec, 0o600))

	traceSpecBytes, err := os.ReadFile(filepath.Join(specSrcDir, "StateStoreProtocolTrace.tla"))
	require.NoError(t, err)
	traceSpec := strings.Replace(
		string(traceSpecBytes),
		"CommitOnEveryElectable == P!CommitOnEveryElectable",
		"CommitOnEveryElectable == P!CommitOnEveryElectable\nOpenCoversInherited == P!OpenCoversInherited",
		1,
	)
	traceSpecPath := filepath.Join(workDir, "StateStoreProtocolTrace.tla")
	require.NoError(t, os.WriteFile(traceSpecPath, []byte(traceSpec), 0o600))

	traceMu.Lock()
	quoted := make([]string, len(schedule))
	for i, a := range schedule {
		quoted[i] = fmt.Sprintf("%q", a)
	}
	var traceSB strings.Builder
	for _, o := range obs {
		b, mErr := json.Marshal(o)
		require.NoError(t, mErr)
		traceSB.Write(b)
		traceSB.WriteByte('\n')
	}
	traceMu.Unlock()

	sched := "---- MODULE ConformSchedule ----\nEnvSchedule == <<" + strings.Join(quoted, ", ") + ">>\n====\n"
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "ConformSchedule.tla"), []byte(sched), 0o600))

	baseCfg, err := os.ReadFile(filepath.Join(specSrcDir, "StateStoreProtocol_Conformance.cfg"))
	require.NoError(t, err)
	cfg := string(baseCfg) + "\n    OpenCoversInherited\n"
	cfgPath := filepath.Join(workDir, "StateStoreProtocol_Conformance.cfg")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))

	tracePath := filepath.Join(workDir, "same_term_promotion_retry.jsonl")
	require.NoError(t, os.WriteFile(tracePath, []byte(traceSB.String()), 0o600))

	// Zero -stutter conformance check!
	cmd := exec.Command(
		everystateBin,
		"conform",
		"-hidden", "6",
		"-limit", "2000000",
		"-trace", tracePath,
		"-config", cfgPath,
		traceSpecPath,
	)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("everystate conform (no -stutter) failed (%v):\n%s\ntrace:\n%s", runErr, string(out), traceSB.String())
	}
	t.Logf("everystate conform (no -stutter, OpenCoversInherited) PASS:\n%s", strings.TrimSpace(string(out)))
}
