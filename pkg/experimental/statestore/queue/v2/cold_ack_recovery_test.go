package queuev2

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/stretchr/testify/require"
)

type interruptedEligibilityRepair struct {
	coldstore.IndexBackend
	beforeIngest func()
	ingested     bool
	failure      error
}

func (b *interruptedEligibilityRepair) Apply(fn func(coldstore.IndexWriter) error, lsn uint64) error {
	if b.ingested {
		return b.failure
	}
	return b.IndexBackend.Apply(fn, lsn)
}

func (b *interruptedEligibilityRepair) IngestSortedSST(ctx context.Context, it pebblepool.EntryIterator, opts pebblepool.IngestOptions) (pebblepool.IngestStats, error) {
	b.beforeIngest()
	stats, err := b.IndexBackend.IngestSortedSST(ctx, it, opts)
	b.ingested = err == nil
	return stats, err
}

func TestColdAckRecoveryAfterSSTBeforeEligibilityRepair(t *testing.T) {
	ctx := context.Background()
	var replay []partition.MutationEnvelope
	r := newTestReplica(t, 200, nil, 1, 1, RolePrimary, func(c *Config) {
		c.OnEnvelope = func(env partition.MutationEnvelope) error {
			replay = append(replay, env)
			return nil
		}
	})
	ptr := makeTestPtr(1, 1, 1, 1, 1, 1)
	ids := []string{"a", "b", "c", "d"}
	slices.SortFunc(ids, func(a, b string) int {
		x, y := queue.HashItemID([]byte(a)), queue.HashItemID([]byte(b))
		return bytes.Compare(x[:], y[:])
	})
	enqueue := func(id string, at int64) {
		t.Helper()
		resp, err := r.part.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte(id), AtMS: at, Payload: []byte(id)})
		require.NoError(t, err)
		require.True(t, resp.DirectCold)
	}
	due := r.clk.NowMS() + 120000
	enqueue(ids[0], due)
	enqueue(ids[1], due)
	_, err := r.part.Checkpoint(ctx)
	require.NoError(t, err)
	replay = nil

	// the third item shares an eligibility key with the first two.
	// the fourth advances the queue's recovered sequence past the third,
	// so WAL replay alone cannot restore a missing count.
	enqueue(ids[2], due)
	enqueue(ids[3], due+1)
	require.NoError(t, r.cstore.FlushAndSeal(ctx))
	r.clk.Advance(3 * time.Minute)
	claim, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 2, LeaseTTLMS: 60000})
	require.NoError(t, err)
	require.Len(t, claim.Items, 2)
	req := queue.AckLeaseBatchReq{}
	for i, it := range claim.Items {
		require.Equal(t, queue.HashItemID([]byte(ids[i])), it.ItemKey)
		req.Items = append(req.Items, queue.AckLeaseReq{ItemIDHash: it.ItemKey, LeaseToken: it.Token.Token})
	}

	// persist the ACK after the SST build.  ingest then omits the stale
	// count and leaves the two new order keys on disk.
	stop := errors.New("stop before eligibility repair")
	r.idxSpy.inner = &interruptedEligibilityRepair{
		IndexBackend: r.idxSpy.inner,
		failure:      stop,
		beforeIngest: func() {
			ack, err := r.part.AckLeaseBatch(ctx, req)
			require.NoError(t, err)
			require.Len(t, ack.Results, len(req.Items))
			for _, result := range ack.Results {
				require.NoError(t, result.Err)
			}
			require.NoError(t, r.cstore.FlushIndex(ctx))
		},
	}
	_, err = r.cstore.FlushPendingSST(ctx)
	require.ErrorIs(t, err, stop)
	crashAndReopenWithSpies(t, r, 1, 1, RoleFollower, nil)
	for _, env := range replay {
		require.NoError(t, r.part.ApplyEnvelope(ctx, env))
	}
	r.part.SetRole(RolePrimary)
	got, err := r.part.ClaimBatch(ctx, ClaimBatchReq{Pointer: ptr, MaxItems: 32, LeaseTTLMS: 60000})
	require.NoError(t, err)
	require.Len(t, got.Items, 2)
	for i, it := range got.Items {
		want := []byte(ids[i+2])
		require.Equal(t, queue.HashItemID(want), it.ItemKey)
		require.Equal(t, want, it.ItemID)
		require.Equal(t, want, it.Payload)
	}
}
