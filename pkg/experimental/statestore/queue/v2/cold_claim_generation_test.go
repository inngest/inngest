package queuev2

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func TestConfirmedColdClaimRejectsOldSelectionBeforeStage(t *testing.T) {
	for _, transition := range []string{"epoch", "role"} {
		t.Run(transition, func(t *testing.T) {
			ctx := context.Background()
			r := newTestReplica(t, 5843, nil, 1, 1, RolePrimary, nil)
			p := r.part
			ptr := makePtr(1, 1, 1)
			now := r.clk.NowMS()
			item, err := p.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("read-before-role-change"),
				GroupID: makeGroupID(now, 1), Payload: []byte("payload"),
				AtMS: now + DefaultDirectColdLeadMS + 1000,
			})
			require.NoError(t, err)
			require.True(t, item.DirectCold)
			r.clk.Advance(time.Duration(DefaultDirectColdLeadMS+2000) * time.Millisecond)

			staged := false
			p.cfg.OnEnvelope = func(partition.MutationEnvelope) error {
				staged = true
				return nil
			}
			p.cfg.BeforeStage = func(context.Context) error {
				if transition == "epoch" {
					return p.SetOwnershipEpoch(2)
				}
				p.SetRole(RoleFollower)
				p.SetRole(RolePrimary)
				return nil
			}
			seq := p.StagedSeq()
			req := ClaimBatchReq{Pointer: ptr, MaxItems: 1}
			got, err := p.ClaimBatch(ctx, req)
			require.ErrorIs(t, err, queue.ErrFenced)
			require.Empty(t, got.Items)
			require.False(t, staged)
			require.Equal(t, seq, p.StagedSeq())
			require.Zero(t, p.inProg.Len())

			p.cfg.BeforeStage = nil
			got, err = p.ClaimBatch(ctx, req)
			require.NoError(t, err)
			require.Len(t, got.Items, 1)
			require.Equal(t, item.ItemKey, got.Items[0].ItemKey)
			require.True(t, staged)
		})
	}
}

func TestConfirmedColdClaimWaitsForSequentialEnqueue(t *testing.T) {
	for _, kind := range []string{"enqueue", "batch", "envelope", "external"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			r := newTestReplica(t, 5844, nil, 1, 1, RolePrimary, nil)
			p := r.part
			ptr := makePtr(1, 1, 1)
			first, err := p.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("head"), Payload: []byte("body"),
				AtMS: r.clk.NowMS() + 120000,
			})
			require.NoError(t, err)
			require.True(t, first.DirectCold)
			r.clk.Advance(3 * time.Minute)
			next := queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte("tail"), Payload: []byte("body"),
				AtMS: r.clk.NowMS() + 120000, Sequential: true,
			}
			p.cfg.DeferEngineApply = kind != "external"
			switch kind {
			case "enqueue":
				_, err = p.Enqueue(ctx, next)
			case "batch":
				_, err = p.EnqueueBatch(ctx, []queue.EnqueueReq{next})
			case "envelope":
				key, kerr := validateEnqueueReq(&next)
				require.NoError(t, kerr)
				env, perr := p.PrepareEnvelope([]WALOp{makeEnqueueWALOp(next, key, r.clk.NowMS())})
				require.NoError(t, perr)
				err = p.StageEnvelope(env)
			case "external":
				p.cfg.HasPendingSequentialEnqueue = func(key queue.PointerKey) bool {
					return key == ptr
				}
			}
			require.NoError(t, err)
			seq := p.StagedSeq()
			req := ClaimBatchReq{Pointer: ptr, MaxItems: 2}
			got, err := p.ClaimBatch(ctx, req)
			require.NoError(t, err)
			require.True(t, got.RetrySelection)
			require.Empty(t, got.Items)
			require.Equal(t, seq, p.StagedSeq())
			require.Zero(t, p.inProg.Len())

			p.cfg.HasPendingSequentialEnqueue = nil
			p.cfg.DeferEngineApply = false
			if kind == "external" {
				_, err := p.Enqueue(ctx, next)
				require.NoError(t, err)
			} else {
				p.CommitUpTo(seq)
				n, err := p.ApplyAllCommitted(ctx)
				require.NoError(t, err)
				require.Equal(t, 1, n)
			}
			got, err = p.ClaimBatch(ctx, req)
			require.NoError(t, err)
			require.False(t, got.RetrySelection)
			require.Len(t, got.Items, 1)
			require.Equal(t, first.ItemKey, got.Items[0].ItemKey)
		})
	}
}
