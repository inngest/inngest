package cluster

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

// TestSnapMatrixN13CrashBeforeResetRecord cuts power on the first write of
// the reset record to a WAL segment inside ResetFromSnapshot.  the snapshot
// files are installed and wal.ckpt can already be written, but the reset
// record is not durable.  the receiver must reopen with NeedsCatchup set.  if
// it reopens complete, it replays its own WAL records over the snapshot.
func TestSnapMatrixN13CrashBeforeResetRecord(t *testing.T) {
	const senderItems = 8
	for i, f := range allSnapMatrixFactories {
		t.Run(string(f.id), func(t *testing.T) {
			ctx := context.Background()
			clk := sys.NewRealClock()
			cl := newMatrixPrimaryCluster(t, f, clk, uint64(91000+i*100))
			cl.matrixPrimaryWriteSender(t, senderItems)
			snap := cl.primaryNode.captureSnapshot(t, ctx, 0)
			require.Greater(t, snap.snapLSN, uint64(0))

			recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        cl.shardID,
				seed:           uint64(91050 + i*100),
				commitTracking: true,
			})
			defer recv.closeHandles()
			receiverOnly := seedReceiverState(t, ctx, recv)
			_, recvDur, _, _ := recv.store.WALState()
			require.Greater(t, recvDur, snap.snapLSN, "receiver WAL must extend above the snapshot LSN")

			require.NoError(t, recv.snap.WipeForInstall())
			for _, fp := range snap.files {
				if len(fp.data) > 0 {
					require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data))
				}
				require.NoError(t, recv.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name, fp.file.Checksum))
			}
			var froze atomic.Bool
			recv.walHook.setHooks(matrixSimFSHooks{
				onPwrite: func(name string, _ int64, _ []byte) error {
					if strings.HasSuffix(name, ".seg") && froze.CompareAndSwap(false, true) {
						recv.freezeDiskForAbruptCrash()
						return errMatrixSimulatedCrash
					}
					return nil
				},
			})
			err := recv.snap.ResetFromSnapshot(snap.term, snap.snapLSN, snap.prefixHash)
			require.ErrorContains(t, err, errMatrixSimulatedCrash.Error())
			require.True(t, froze.Load(), "ResetFromSnapshot wrote no WAL segment")

			recv.crashAndReopen(t)
			require.True(t, recv.needsCatchup(),
				"factory=%s reopened without NeedsCatchup before the reset record was durable", f.id)
			recv.store.Unfence(snap.term)
			require.True(t, recv.store.IsFenced(), "a latched shard must stay fenced after Unfence")
			cl.installViaCatchupAndCrash(t, recv, senderItems, receiverOnly)
		})
	}
}
