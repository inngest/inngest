package queuev2

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/stretchr/testify/require"
)

// failOnceIndex fails one index write with err.
type failOnceIndex struct {
	coldstore.IndexBackend
	err error
}

func (b *failOnceIndex) Apply(fn func(coldstore.IndexWriter) error, lsn uint64) error {
	if b.err != nil {
		err := b.err
		b.err = nil
		return err
	}
	return b.IndexBackend.Apply(fn, lsn)
}

func TestPartitionStopsAfterIncompleteApply(t *testing.T) {
	for _, cause := range []error{
		errors.New("disk failed"),
		context.DeadlineExceeded,
	} {
		for _, crash := range []bool{false, true} {
			name := cause.Error()
			if crash {
				name += " and index flush"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				var envs []partition.MutationEnvelope
				pri := newTestReplica(t, 41, nil, 1, 1, RolePrimary, func(c *Config) {
					c.OnEnvelope = func(env partition.MutationEnvelope) error {
						envs = append(envs, env)
						return nil
					}
				})
				fol := newTestReplica(t, 42, pri.clk, 1, 1, RoleFollower, nil)
				ptr := makeTestPtr(1, 1, 1, 1, 1, 1)
				_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte("job"),
					AtMS:    pri.clk.NowMS() + 600_000,
					Payload: []byte("x"),
				})
				require.NoError(t, err)
				pri.clk.Advance(601 * time.Second)
				claim, err := pri.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   1,
					LeaseTTLMS: 60_000,
				})
				require.NoError(t, err)
				require.Len(t, claim.Items, 1)
				conf, err := pri.part.ConfirmLease(ctx, ConfirmLeaseReq{
					ItemKey:    claim.Items[0].ItemKey,
					Token:      claim.Items[0].Token,
					LeaseTTLMS: 60_000,
				})
				require.NoError(t, err)
				require.NoError(t, pri.part.Requeue(ctx, RequeueReq{
					ItemKey: claim.Items[0].ItemKey,
					Token:   conf.Token,
					NewAtMS: pri.clk.NowMS() + 600_000,
				}))

				last := len(envs) - 1
				for _, env := range envs[:last] {
					require.NoError(t, fol.part.ApplyEnvelope(ctx, env))
				}
				fol.idxSpy.inner = &failOnceIndex{
					IndexBackend: fol.idxSpy.inner,
					err:          cause,
				}
				require.ErrorIs(t, fol.part.ApplyEnvelope(ctx, envs[last]), cause)

				// the retry must not treat the missing lease as a reject.  the
				// cause stays hidden, else the shard retries a context error.
				err = fol.part.ApplyEnvelope(ctx, envs[last])
				require.ErrorIs(t, err, ErrApplyIncomplete)
				require.NotErrorIs(t, err, cause)
				_, err = fol.part.Checkpoint(ctx)
				require.ErrorIs(t, err, ErrApplyIncomplete)

				if crash {
					require.NoError(t, fol.cstore.FlushAndSync(ctx))
					_, err = fol.cstore.FlushPendingSST(ctx)
					require.NoError(t, err)
					require.NoError(t, fol.cstore.FlushIndex(ctx))
				}
				fol.crashAndReopen(t, 1, 1, RoleFollower, nil)
				for _, env := range envs {
					require.NoError(t, fol.part.ApplyEnvelope(ctx, env))
				}
				got, want := fol.part.Stats(), pri.part.Stats()
				require.Equal(t, int64(1), got.HotItems+got.ColdItems)
				require.Zero(t, got.InProgItems)
				require.Equal(t, want.AppliedSeq, got.AppliedSeq)
				_, err = fol.part.Checkpoint(ctx)
				require.NoError(t, err)
			})
		}
	}
}

func TestLogicalRejectKeepsCheckpoint(t *testing.T) {
	ctx := context.Background()
	r := newTestReplica(t, 43, nil, 1, 1, RoleFollower, nil)
	env, err := EncodeEnvelope(1, 1, 1, []WALOp{
		{
			Kind: OpAckLease,
		},
		{
			Kind:           OpRequeue,
			ReplacePayload: true,
		},
	})
	require.NoError(t, err)
	require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	require.ErrorIs(t, r.part.ApplyEnvelope(ctx, partition.MutationEnvelope{
		PartitionID:    2,
		OwnershipEpoch: 1,
		FirstSeq:       3,
		BatchCount:     1,
		Payload:        env.Payload,
	}), partition.ErrWrongPartition)
	info, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(2), info.CheckpointSeq)
}
