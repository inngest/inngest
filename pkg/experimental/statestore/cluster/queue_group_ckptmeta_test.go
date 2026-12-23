package cluster

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type ckptMetaReadCounter struct {
	sys.FileStore
	lists atomic.Int64
	opens atomic.Int64
}

func (c *ckptMetaReadCounter) List() ([]string, error) {
	c.lists.Add(1)
	return c.FileStore.List()
}

func (c *ckptMetaReadCounter) Open(name string) (sys.File, error) {
	if name == qGroupCkptMetaFileName {
		c.opens.Add(1)
	}
	return c.FileStore.Open(name)
}

// TestQueueGroupCkptMetaReadOnce applies many records while qgroup_ckpt.bin has
// LSN zero.  the apply path must not read the directory for each record.  a new
// partition in an empty directory must write the file again.
func TestQueueGroupCkptMetaReadOnce(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()
	qg, partIDs := openTestPipelinedQueueGroup(t, 4801, clk, queueengine.RolePrimary, false, 1)
	pid := partIDs[0]
	hook := &delayedQueueRepHook{primary: qg}
	qg.SetReplicationHook(hook)

	scope := makeQueueV2Scope16(0xCA48, 1)
	enqueue := func(epoch partition.OwnershipEpoch, tag string, n int) {
		for i := range n {
			_, err := qg.Enqueue(ctx, pid, epoch, stqueue.EnqueueReq{
				Pointer: makeQueuePointerForGroup(scope, 1, 1),
				ItemID:  fmt.Appendf(nil, "%s-%03d", tag, i),
				AtMS:    clk.NowMS(),
			})
			require.NoError(t, err)
			require.NoError(t, qg.FlushPendingReplicated())
		}
	}
	replace := func(epoch partition.OwnershipEpoch) *queueGroupPartition {
		if old := qg.partition(pid); old != nil {
			qg.meta.Mu.Lock()
			delete(qg.meta.Partitions, pid)
			qg.meta.Mu.Unlock()
			old.closeHandles()
			require.NoError(t, qg.removePartColdLogDir(pid))
		}
		qg.meta.RecordCPKnownEpoch(pid, epoch)
		qg.meta.RecordCPActivatedEpoch(pid, epoch)
		part, err := qg.ensurePartition(ctx, pid, epoch, true, epoch)
		require.NoError(t, err)
		return part
	}

	part := qg.partition(pid)
	written, err := part.writeCkptMeta(0, 0, 0, false, false)
	require.NoError(t, err)
	require.True(t, written)
	part.ckptFileMu.Lock()
	part.ckptMetaExists = false
	part.ckptFileMu.Unlock()
	fs := &ckptMetaReadCounter{FileStore: part.partFS}
	part.partFS = fs

	enqueue(1, "a", 40)
	require.Equal(t, uint64(0), part.ckptGroupLSN)
	require.LessOrEqual(t, fs.lists.Load(), int64(1))
	require.LessOrEqual(t, fs.opens.Load(), int64(1))

	part = replace(1)
	_, _, _, ok, err := readQGroupCkptMeta(part.partFS)
	require.NoError(t, err)
	require.False(t, ok)
	enqueue(1, "b", 1)
	lsn, _, _, ok, err := readQGroupCkptMeta(part.partFS)
	require.NoError(t, err)
	require.True(t, ok, "a new directory has no qgroup_ckpt.bin")
	require.NotZero(t, lsn)
}
