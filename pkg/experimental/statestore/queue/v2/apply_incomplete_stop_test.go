package queuev2

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

var errIndexWrite = errors.New("index write failed")

// renameHookFS runs onRename after each rename.  a checkpoint file is complete
// at that point.
type renameHookFS struct {
	sys.FileStore
	onRename func()
}

func (f *renameHookFS) Rename(oldName, newName string) error {
	if err := f.FileStore.Rename(oldName, newName); err != nil {
		return err
	}
	if f.onRename != nil {
		f.onRename()
	}
	return nil
}

// flushHookIndex runs onFlush once, before the next index flush.
type flushHookIndex struct {
	coldstore.IndexBackend
	onFlush func()
}

func (b *flushHookIndex) Flush(ctx context.Context) error {
	if fn := b.onFlush; fn != nil {
		b.onFlush = nil
		fn()
	}
	return b.IndexBackend.Flush(ctx)
}

// leaseTestJob enqueues a direct-to-cold job, advances the clock so it is due,
// and leases it.  Requeuing it to a different AtMS deletes the post-cut cold
// row synchronously via IndexBackend.Apply.
func leaseTestJob(t *testing.T, r *testReplica, ptr queue.PointerKey, id string) ConfirmLeaseReq {
	t.Helper()
	ctx := context.Background()
	_, err := r.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(id),
		AtMS:    r.clk.NowMS() + 600_000,
		Payload: []byte(id),
	})
	require.NoError(t, err)
	r.clk.Advance(601 * time.Second)
	claim, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 60_000,
	})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	conf, err := r.part.ConfirmLease(ctx, ConfirmLeaseReq{
		ItemKey:    claim.Items[0].ItemKey,
		Token:      claim.Items[0].Token,
		LeaseTTLMS: 60_000,
	})
	require.NoError(t, err)
	return ConfirmLeaseReq{
		ItemKey: claim.Items[0].ItemKey,
		Token:   conf.Token,
	}
}

func (r *testReplica) failNextIndexWrite() {
	r.idxSpy.inner = &failOnceIndex{
		IndexBackend: r.idxSpy.inner,
		err:          errIndexWrite,
	}
}

// canceledJobAndRequeue returns records that cancel a cold job (prefix envs[:ckptPrefix])
// and then enqueue, lease, and requeue a post-cut cold job (envs[ckptPrefix:]).
// A failed index write on envs[last] stops the requeue after it removes the lease.
func canceledJobAndRequeue(t *testing.T, seed int64) (*testReplica, []partition.MutationEnvelope, int, queue.ItemKey) {
	t.Helper()
	ctx := context.Background()
	var envs []partition.MutationEnvelope
	pri := newTestReplica(t, seed, nil, 1, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			envs = append(envs, env)
			return nil
		}
	})
	_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
		Pointer: makeTestPtr(1, 1, 1, 1, 1, 2),
		ItemID:  []byte("canceled"),
		AtMS:    pri.clk.NowMS() + 600_000,
		Payload: []byte("canceled"),
	})
	require.NoError(t, err)
	canceled := queue.HashItemID([]byte("canceled"))
	require.NoError(t, pri.part.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    makeTestPtr(1, 1, 1, 1, 1, 2),
		ItemIDHash: canceled,
	}))
	ckptPrefix := len(envs)
	lease := leaseTestJob(t, pri, makeTestPtr(1, 1, 1, 1, 1, 1), "job")
	require.NoError(t, pri.part.Requeue(ctx, RequeueReq{
		ItemKey: lease.ItemKey,
		Token:   lease.Token,
		NewAtMS: pri.clk.NowMS() + 600_000,
	}))
	return pri, envs, ckptPrefix, canceled
}

func requireOnlyJobClaimable(t *testing.T, r *testReplica) {
	t.Helper()
	ctx := context.Background()
	r.part.SetRole(RolePrimary)
	r.clk.Advance(601 * time.Second)
	got, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    makeTestPtr(1, 1, 1, 1, 1, 1),
		MaxItems:   4,
		LeaseTTLMS: 60_000,
	})
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	require.Equal(t, "job", string(got.Items[0].Payload))
	got, err = r.part.ClaimBatch(ctx, ClaimBatchReq{
		Pointer:    makeTestPtr(1, 1, 1, 1, 1, 2),
		MaxItems:   4,
		LeaseTTLMS: 60_000,
	})
	require.NoError(t, err)
	require.Empty(t, got.Items)
}

func TestPrimaryStagesNothingAfterIncompleteApply(t *testing.T) {
	ctx := context.Background()
	for _, hook := range []string{"none", "envelope", "stage"} {
		t.Run(hook, func(t *testing.T) {
			var staged []partition.MutationEnvelope
			r := newTestReplica(t, 51, nil, 1, 1, RolePrimary, func(c *Config) {
				switch hook {
				case "envelope":
					c.OnEnvelope = func(env partition.MutationEnvelope) error {
						staged = append(staged, env)
						return nil
					}
				case "stage":
					c.OnStageEnvelope = func(_ context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
						staged = append(staged, env)
						return nil, false, nil
					}
				}
			})
			ptr := makeTestPtr(1, 1, 1, 1, 1, 1)
			lease := leaseTestJob(t, r, ptr, "job")
			r.failNextIndexWrite()
			require.ErrorIs(t, r.part.Requeue(ctx, RequeueReq{
				ItemKey: lease.ItemKey,
				Token:   lease.Token,
				NewAtMS: r.clk.NowMS() + 600_000,
			}), errIndexWrite)

			records, seq := len(staged), r.part.seq.Last()
			for _, id := range []string{"other", "job"} {
				req := queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(id),
					AtMS:    r.clk.NowMS(),
					Payload: []byte(id),
				}
				_, err := r.part.PrevalidateEnqueue(ctx, req)
				require.ErrorIs(t, err, ErrApplyIncomplete)
				_, err = r.part.Enqueue(ctx, req)
				require.ErrorIs(t, err, ErrApplyIncomplete)
				require.ErrorIs(t, err, ErrNotPrimary)
				require.NotErrorIs(t, err, errIndexWrite)
			}
			require.Len(t, staged, records)
			require.Equal(t, seq, r.part.seq.Last())
		})
	}
}

// both records are in the WAL before the first one fails.
func TestStagedMutationFailsWhenEarlierApplyIsIncomplete(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var envs []partition.MutationEnvelope
	block := make(chan struct{})
	staged := make(chan struct{}, 8)
	blocking := false
	r := newTestReplica(t, 52, nil, 1, 1, RolePrimary, func(c *Config) {
		c.OnStageEnvelope = func(_ context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
			envs = append(envs, env)
			if !blocking {
				return nil, false, nil
			}
			staged <- struct{}{}
			return func(context.Context) error {
				<-block
				return nil
			}, false, nil
		}
	})
	ptr := makeTestPtr(1, 1, 1, 1, 1, 1)
	lease := leaseTestJob(t, r, ptr, "job")
	blocking = true
	r.failNextIndexWrite()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		first <- r.part.Requeue(ctx, RequeueReq{
			ItemKey: lease.ItemKey,
			Token:   lease.Token,
			NewAtMS: r.clk.NowMS() + 600_000,
		})
	}()
	<-staged
	go func() {
		_, err := r.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("second"),
			AtMS:    r.clk.NowMS(),
			Payload: []byte("second"),
		})
		second <- err
	}()
	<-staged
	close(block)
	require.Error(t, <-first)
	require.Error(t, <-second)
	require.NoError(t, ctx.Err())

	r.crashAndReopen(t, 1, 1, RoleFollower, nil)
	for _, env := range envs {
		require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	}
	st := r.part.Stats()
	require.Equal(t, int64(2), st.HotItems+st.ColdItems)
	require.Zero(t, st.InProgItems)
	_, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)
}

func TestCheckpointStopsWhenApplyFailsDuringIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		// afterPrune fails the apply while the checkpoint flushes the deleted
		// tombstones.  otherwise it fails when the checkpoint file is written.
		afterPrune bool
		flush      bool
	}{
		{
			name: "after file write",
		},
		{
			name:  "after file write then index flush",
			flush: true,
		},
		{
			name:       "after tombstone prune",
			afterPrune: true,
		},
		{
			name:       "after tombstone prune then index flush",
			afterPrune: true,
			flush:      true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pri, envs, ckptPrefix, canceled := canceledJobAndRequeue(t, 53)
			hook := &renameHookFS{}
			r := newTestReplica(t, 54, pri.clk, 1, 1, RoleFollower, func(c *Config) {
				hook.FileStore = c.FS
				c.FS = hook
			})
			last := len(envs) - 1
			for _, env := range envs[:ckptPrefix] {
				require.NoError(t, r.part.ApplyEnvelope(ctx, env))
			}
			require.True(t, r.part.tracker.hasItemCancel(canceled))

			failed := false
			fail := func() {
				for _, env := range envs[ckptPrefix:last] {
					require.NoError(t, r.part.ApplyEnvelope(ctx, env))
				}
				r.failNextIndexWrite()
				require.ErrorIs(t, r.part.ApplyEnvelope(ctx, envs[last]), errIndexWrite)
				failed = true
			}
			hook.onRename = func() {
				hook.onRename = nil
				if !tc.afterPrune {
					fail()
					return
				}
				r.idxSpy.inner = &flushHookIndex{
					IndexBackend: r.idxSpy.inner,
					onFlush:      fail,
				}
			}
			_, err := r.part.Checkpoint(ctx)
			require.True(t, failed)
			require.ErrorIs(t, err, ErrApplyIncomplete)
			require.Zero(t, r.part.CheckpointSeq())
			require.NotZero(t, r.part.WALReclaimFloor())
			require.False(t, r.part.ckptInFlight)
			if !tc.afterPrune {
				require.True(t, r.part.tracker.hasItemCancel(canceled))
			}

			// the file from the refused checkpoint has only complete records.  the
			// WAL replays from its start because no checkpoint was reported.
			if tc.flush {
				require.NoError(t, r.cstore.FlushAndSync(ctx))
				_, err = r.cstore.FlushPendingSST(ctx)
				require.NoError(t, err)
				require.NoError(t, r.cstore.FlushIndex(ctx))
			}
			r.crashAndReopen(t, 1, 1, RoleFollower, nil)
			require.Equal(t, partition.PartitionSeq(ckptPrefix), r.part.CheckpointSeq())
			for _, env := range envs {
				require.NoError(t, r.part.ApplyEnvelope(ctx, env))
			}
			require.Equal(t, pri.part.AppliedSeq(), r.part.AppliedSeq())
			_, err = r.part.Checkpoint(ctx)
			require.NoError(t, err)
			requireOnlyJobClaimable(t, r)
		})
	}
}

func TestCheckpointAckIgnoredAfterIncompleteApply(t *testing.T) {
	ctx := context.Background()
	pri, envs, ckptPrefix, canceled := canceledJobAndRequeue(t, 55)
	r := newTestReplica(t, 56, pri.clk, 1, 1, RoleFollower, func(c *Config) {
		c.FS = nil
	})
	last := len(envs) - 1
	for _, env := range envs[:ckptPrefix] {
		require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	}
	info, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)
	for _, env := range envs[ckptPrefix:last] {
		require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	}
	r.failNextIndexWrite()
	require.ErrorIs(t, r.part.ApplyEnvelope(ctx, envs[last]), errIndexWrite)

	require.ErrorIs(t, r.part.AckCheckpointPersisted(info.CheckpointSeq, info.CheckpointWALSeq), ErrApplyIncomplete)
	require.Zero(t, r.part.CheckpointSeq())
	require.True(t, r.part.tracker.hasItemCancel(canceled))
	require.NotZero(t, r.part.WALReclaimFloor())
}

// a restore replaces only the state in RAM.  the index keeps the rows of the
// failed mutation, and only Open repairs them.
func TestRestoreRefusedAfterIncompleteApply(t *testing.T) {
	ctx := context.Background()
	pri, envs, ckptPrefix, _ := canceledJobAndRequeue(t, 57)
	r := newTestReplica(t, 58, pri.clk, 1, 1, RoleFollower, nil)
	last := len(envs) - 1
	for _, env := range envs[:ckptPrefix] {
		require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	}
	info, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, info.Data)
	for _, env := range envs[ckptPrefix:last] {
		require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	}
	r.failNextIndexWrite()
	require.ErrorIs(t, r.part.ApplyEnvelope(ctx, envs[last]), errIndexWrite)
	require.ErrorIs(t, r.part.RestoreFromCheckpoint(ctx, info.Data), ErrApplyIncomplete)

	r.crashAndReopen(t, 1, 1, RoleFollower, nil)
	for _, env := range envs[ckptPrefix:] {
		require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	}
	requireOnlyJobClaimable(t, r)
}
