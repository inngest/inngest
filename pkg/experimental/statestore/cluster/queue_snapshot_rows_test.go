package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// a queue deletes the index rows that are newer than its checkpoint when it
// opens, because WAL replay writes them again.  the receiver of a snapshot has
// no WAL before the snapshot, so a newer row in the snapshot is a lost job.
// writers and checkpoints run while each snapshot is taken.
func TestQueueSnapshotHasNoRowNewerThanItsCheckpoint(t *testing.T) {
	const (
		groupID uint32                   = 930
		partID  partition.PartitionID    = 7
		epoch   partition.OwnershipEpoch = 1
		writers                          = 3
		rounds                           = 6
	)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	opts := testQGroupOpts{
		usePebble:          true,
		requireAlignedIO:   true,
		coldLogSegmentSize: 1 << 20,
		directColdLeadMS:   60_000,
		hotHeadMaxItems:    4,
	}
	src := openTestQGroupNode(t, groupID, "src", clk, nil, opts)
	defer src.close()
	g := src.group
	require.NoError(t, g.InitPartition(ctx, partID, epoch))
	g.MarkCPActivated(partID, epoch)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		ids  [][]byte
		errs []error
		stop = make(chan struct{})
	)
	note := func(id []byte, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			errs = append(errs, err)
			return
		}
		ids = append(ids, id)
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(ids)
	}
	running := func() bool {
		select {
		case <-stop:
			return false
		default:
			return true
		}
	}
	for w := range writers {
		wg.Go(func() {
			ptr := makeTestPtr(7, byte(w+1))
			for i := 0; running(); i++ {
				// half of the jobs go to the index at once.  the others go
				// there when they no longer fit in memory.
				at := clk.NowMS() + int64(i%50)
				if i%2 == 0 {
					at += 10 * 60_000
				}
				id := fmt.Appendf(nil, "w%d-%06d", w, i)
				_, err := g.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, string(id), at, bytes.Repeat([]byte("p"), 200)))
				note(id, err)
				if err != nil {
					return
				}
			}
		})
	}
	wg.Go(func() {
		for running() {
			if _, err := g.Checkpoint(ctx); err != nil {
				note(nil, err)
				return
			}
		}
	})

	type pinned struct {
		lsn  uint64
		node *testQGroupNode
	}
	var pins []pinned
	rows, during := 0, 0
	for round := range rounds {
		before := count()
		require.Eventually(t, func() bool { return count() > before+40 }, 20*time.Second, time.Millisecond)

		before = count()
		for range 10 {
			ckptSeq := uint64(0)
			req := PartSnapReadReq{
				PartitionID:    partID,
				OwnershipEpoch: epoch,
				MaxBytes:       64 << 10,
			}
			for {
				resp, err := g.ReadPartitionSnapshotChunk(ctx, req)
				require.NoError(t, err)
				for _, e := range resp.Entries {
					if e.Key[0] == qSnapSecCheckpoint && ckptSeq == 0 {
						// the header is a magic, a version, a partition and an
						// epoch.  the checkpoint sequence is next.
						ckptSeq = binary.BigEndian.Uint64(e.Value[22:30])
						require.NotZero(t, ckptSeq)
						require.LessOrEqual(t, ckptSeq, uint64(resp.SnapSeq))
					}
					if e.Key[0] != qSnapSecPebbleKV || e.Key[1] != coldstore.FamilyOrder {
						continue
					}
					val, err := coldstore.DecodeOrderVal(e.Value[:len(e.Value)-4])
					require.NoError(t, err)
					require.LessOrEqual(t, val.EnqueueSeq, ckptSeq)
					rows++
				}
				req.SnapID, req.Cursor = resp.SnapID, resp.NextCursor
				if resp.Done {
					break
				}
			}
			g.ClosePartitionSnapshotSession(req.SnapID)
		}

		dst := openTestQGroupNode(t, groupID, fmt.Sprintf("dst%d", round), clk, nil, testQGroupOpts{
			usePebble:          true,
			requireAlignedIO:   true,
			coldLogSegmentSize: opts.coldLogSegmentSize,
			directColdLeadMS:   opts.directColdLeadMS,
			hotHeadMaxItems:    opts.hotHeadMaxItems,
			commitTracking:     true,
			initialRole:        queueengine.RoleFollower,
		})
		defer dst.close()
		pinID, lsn, files, release, err := g.PinSnapshotWithHandle(0)
		require.NoError(t, err)
		require.NoError(t, dst.group.WipeForInstall())
		for _, f := range files {
			buf := make([]byte, 64<<10)
			for off := int64(0); ; {
				n, err := g.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
				if n > 0 {
					require.NoError(t, dst.group.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if err != nil && !errors.Is(err, io.EOF) {
					require.NoError(t, err)
				}
				if err != nil || n == 0 {
					break
				}
			}
			require.NoError(t, dst.group.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}
		release()
		var last wal.Record
		require.NoError(t, src.wal.ReplayShardRange(g.ShardID(), lsn, lsn, func(rec wal.Record) error {
			last = rec
			return nil
		}))
		require.Equal(t, lsn, last.LSN)
		require.NoError(t, dst.group.ResetFromSnapshot(last.Term, lsn, last.PrefixHash))
		pins = append(pins, pinned{lsn: lsn, node: dst})
		during += count() - before
	}
	close(stop)
	wg.Wait()
	require.Empty(t, errs)
	require.Positive(t, rows)
	require.Positive(t, during, "no job was enqueued while the snapshots were taken")
	require.NoError(t, g.FlushPendingReplicatedContext(ctx))

	_, _, last, _ := g.WALState()
	for i, pin := range pins {
		var recs []wal.Record
		require.NoError(t, src.wal.ReplayShardRange(g.ShardID(), pin.lsn+1, last, func(rec wal.Record) error {
			rec.Payload = bytes.Clone(rec.Payload)
			recs = append(recs, rec)
			return nil
		}))
		require.NoError(t, pin.node.group.ApplyReplicatedWithCommit(recs, last))
		require.NoError(t, pin.node.group.FlushPendingReplicatedContext(ctx))
		p := pin.node.group.Partition(partID)
		require.NotNil(t, p)
		p.SetRole(queueengine.RolePrimary)
		for _, id := range ids {
			_, err := p.GetItem(ctx, stqueue.HashItemID(id))
			require.NoError(t, err, "snapshot %d at %d lost job %s", i, pin.lsn, id)
		}
	}
}
