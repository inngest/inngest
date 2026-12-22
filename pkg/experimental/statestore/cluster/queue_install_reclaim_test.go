package cluster

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

const installReclaimPart partition.PartitionID = 41

// installReclaimGroup is a group that owned a partition at epoch 1.  the chunks
// bring that partition back at epoch 2.
type installReclaimGroup struct {
	group   *QueueGroup
	coldDir string
	chunks  []PartSnapInstallReq
	pins    int64
}

func newInstallReclaimGroup(t *testing.T, chunkBytes uint32) *installReclaimGroup {
	t.Helper()
	ctx := t.Context()
	clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))
	src := openTestQGroupNode(t, 931, "src", clk, nil, testQGroupOpts{directColdLeadMS: 60_000})
	t.Cleanup(src.close)
	require.NoError(t, src.group.InitPartition(ctx, installReclaimPart, 2))
	src.group.MarkCPActivated(installReclaimPart, 2)
	for i := range 6 {
		req := makeTestEnqueueReq(makeTestPtr(41, 1), fmt.Sprintf("job-%d", i), clk.NowMS()+600_000, []byte(strings.Repeat("p", 512)))
		_, err := src.group.Enqueue(ctx, installReclaimPart, 2, req)
		require.NoError(t, err)
	}

	dst := openTestQGroupNode(t, 932, "dst", clk, nil, testQGroupOpts{deferEngineApply: true})
	t.Cleanup(dst.close)
	out := &installReclaimGroup{
		group:   dst.group,
		coldDir: t.TempDir(),
	}
	out.group.cfg.ColdLogFSFactory = nil
	out.group.cfg.ColdLogDir = out.coldDir
	require.NoError(t, out.group.InitPartition(ctx, installReclaimPart, 1))
	require.NoError(t, out.group.PersistAndApplyCommitted())
	out.pins = out.group.memDB.PinnedCount()

	read := PartSnapReadReq{
		PartitionID:    installReclaimPart,
		OwnershipEpoch: 2,
		MaxBytes:       chunkBytes,
	}
	for {
		resp, err := src.group.ReadPartitionSnapshotChunk(ctx, read)
		require.NoError(t, err)
		read.SnapID = resp.SnapID
		out.chunks = append(out.chunks, PartSnapInstallReq{
			PartitionID:   installReclaimPart,
			ExpectedEpoch: 2,
			TargetGen:     5,
			SnapID:        resp.SnapID,
			SnapSeq:       resp.SnapSeq,
			ChunkIndex:    uint64(len(out.chunks)),
			Entries:       resp.Entries,
			Final:         resp.Done,
		})
		if resp.Done {
			return out
		}
		read.Cursor = resp.NextCursor
	}
}

func (f *installReclaimGroup) reclaim(t *testing.T) {
	t.Helper()
	resp, err := f.group.ReclaimPartition(t.Context(), PartReclaimReq{
		PartitionID:       installReclaimPart,
		ReclaimBelowEpoch: 2,
	})
	require.NoError(t, err)
	require.True(t, resp.Reclaimed)
}

func (f *installReclaimGroup) requireInstalled(t *testing.T) {
	t.Helper()
	p := f.group.partition(installReclaimPart)
	require.NotNil(t, p)
	require.Equal(t, uint64(2), p.poolMeta().OwnershipEpoch)
	require.Equal(t, uint64(f.chunks[0].SnapSeq), p.poolMeta().AppliedPartitionSeq)
	f.requireNoStaging(t)
}

func (f *installReclaimGroup) requireNoStaging(t *testing.T) {
	t.Helper()
	f.group.partMigMu.Lock()
	require.Empty(t, f.group.partSnapInstalls)
	f.group.partMigMu.Unlock()
	require.Equal(t, f.pins, f.group.memDB.PinnedCount(), "the importer pin must be released")
	entries, err := os.ReadDir(f.coldDir)
	require.NoError(t, err)
	for _, e := range entries {
		require.NotContains(t, e.Name(), ".stage-")
	}
}

// TestReclaimKeepsInstallOfNextMove moves a partition back into a group before
// the group applies the reclaim of its earlier copy.
func TestReclaimKeepsInstallOfNextMove(t *testing.T) {
	t.Run("applied_during_final_chunk", func(t *testing.T) {
		f := newInstallReclaimGroup(t, 1<<20)
		require.Len(t, f.chunks, 1)
		f.reclaim(t)
		require.True(t, f.group.hasPendingApplyForPartition(installReclaimPart))
		_, err := f.group.StagePartitionSnapshotChunk(t.Context(), f.chunks[0])
		require.NoError(t, err)
		f.requireInstalled(t)
	})

	t.Run("applied_between_chunks", func(t *testing.T) {
		f := newInstallReclaimGroup(t, 512)
		require.Greater(t, len(f.chunks), 2)
		f.reclaim(t)
		for i, c := range f.chunks {
			_, err := f.group.StagePartitionSnapshotChunk(t.Context(), c)
			require.NoError(t, err)
			if i == 0 {
				require.NoError(t, f.group.PersistAndApplyCommitted())
				require.False(t, f.group.hasPendingApplyForPartition(installReclaimPart))
			}
		}
		f.requireInstalled(t)
	})

	t.Run("request_repeated_between_chunks", func(t *testing.T) {
		f := newInstallReclaimGroup(t, 512)
		f.reclaim(t)
		require.NoError(t, f.group.PersistAndApplyCommitted())
		for i, c := range f.chunks {
			_, err := f.group.StagePartitionSnapshotChunk(t.Context(), c)
			require.NoError(t, err)
			if i == 0 {
				f.reclaim(t)
			}
		}
		f.requireInstalled(t)
	})
}

// TestInstallRemovedWhileInUseIsNotCommitted removes the buffer of an install
// just before the install commits.
func TestInstallRemovedWhileInUseIsNotCommitted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(g *QueueGroup)
	}{
		{"reclaim_of_same_epoch", func(g *QueueGroup) {
			g.partMigMu.Lock()
			aborted := g.clearPartSnapInstallsBelowEpochLocked(installReclaimPart, 3)
			g.partMigMu.Unlock()
			abortQPartSnapInstallBuffers(aborted)
		}},
		{"group_reset", func(g *QueueGroup) {
			g.closeAllMigrationSessions()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInstallReclaimGroup(t, 1<<20)
			f.reclaim(t)
			require.NoError(t, f.group.PersistAndApplyCommitted())
			calls := 0
			_, err := f.group.StagePartitionSnapshotChunkWithVerify(context.Background(), f.chunks[0], func() error {
				calls++
				if calls == 2 {
					tc.remove(f.group)
				}
				return nil
			})
			require.Equal(t, 2, calls)
			require.ErrorIs(t, err, ErrNeedCatchup)
			require.Nil(t, f.group.partition(installReclaimPart))
			f.requireNoStaging(t)
		})
	}
}

// TestReclaimAbortsStaleInstall checks that a reclaim still removes an install
// of an older epoch.
func TestReclaimAbortsStaleInstall(t *testing.T) {
	f := newInstallReclaimGroup(t, 512)
	f.reclaim(t)
	require.NoError(t, f.group.PersistAndApplyCommitted())
	_, err := f.group.StagePartitionSnapshotChunk(t.Context(), f.chunks[0])
	require.NoError(t, err)
	_, err = f.group.ReclaimPartition(t.Context(), PartReclaimReq{
		PartitionID:       installReclaimPart,
		ReclaimBelowEpoch: 3,
	})
	require.NoError(t, err)
	f.requireNoStaging(t)
	_, err = f.group.StagePartitionSnapshotChunk(t.Context(), f.chunks[1])
	require.ErrorIs(t, err, ErrPartReclaimed)
}
