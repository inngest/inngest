package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestQueueSnapshotVerifyCutRejectsMismatchBeforeReset(t *testing.T) {
	ctx := context.Background()

	leaderIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "leader-cut-coldidx",
		FS:  vfs.NewMem(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = leaderIdx.Close() })

	leader := openRealEnv(t, 2801, nil, func(o *ShardOptions) {
		o.ColdIndex = leaderIdx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := leader.sh.Table()
	now := leader.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Populate multiple pointers with cold items so the checkpoint records a
	// non-zero CutID and ColdIdxCommittedEpoch binding in PebbleColdIndex.
	for p := uint64(1); p <= 3; p++ {
		ptr := makePtr(1, 0, 2800+p)
		for i := range 3 {
			_, eErr := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("cut-p%d-j%d", p, i)),
				GroupID: gid,
				AtMS:    now + int64((i+1)*10),
				Payload: []byte(fmt.Sprintf("cut-payload-%d-%d", p, i)),
			})
			require.NoError(t, eErr)
		}
	}

	ckptLSN, err := leader.sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, ckptLSN, uint64(0))

	ckptData, ok := leader.cold.LatestCheckpoint(leader.sh.vshard)
	require.True(t, ok)
	snapDec, err := decodeCheckpointPayload(ckptData.Payload)
	require.NoError(t, err)
	require.NotZero(t, snapDec.ColdIdxCommittedEpoch)

	origBinding, found, err := leaderIdx.GetCheckpointCut(snapDec.ColdIdxCommittedEpoch)
	require.NoError(t, err)
	require.True(t, found)

	pinID, actualLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(ckptLSN)
	require.NoError(t, err)
	defer unpin()
	require.Equal(t, ckptLSN, actualLSN)

	installCorruptCut := func(t *testing.T, name string, mutateIdx func(t *testing.T, idx *PebbleColdIndex, binding ColdCheckpointCutBinding)) {
		t.Run(name, func(t *testing.T) {
			follIdxFS := vfs.NewMem()
			follIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir: "foll-cut-coldidx",
				FS:  follIdxFS,
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = follIdx.Close() })

			follower := openRealEnv(t, 2802, nil, func(o *ShardOptions) {
				o.ColdIndex = follIdx
				o.MaxKHot = 1
				o.MinKHot = 1
			})
			_, _, _, err = follower.sh.Fence()
			require.NoError(t, err)

			// Stage a mutated ColdIndex cut in a temporary PebbleColdIndex, pin it,
			// and transfer leader's block family + mutated ColdIndex family!
			mutIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
				Dir: "mut-coldidx",
				FS:  vfs.NewMem(),
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = mutIdx.Close() })

			// Copy leader's Aux files into mutIdx first.
			require.NoError(t, mutIdx.WipeForInstall())
			buf := make([]byte, 32<<10)
			for _, sf := range files {
				if sf.Family != SnapshotFamilyAux {
					continue
				}
				for off := int64(0); off < sf.Size; {
					n, rErr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, mutIdx.WriteSnapshotChunk(sf.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, mutIdx.FinalizeSnapshotFile(sf.Name, sf.Checksum))
			}
			require.NoError(t, mutIdx.CommitSnapshotInstall())

			mutateIdx(t, mutIdx, origBinding)
			require.NoError(t, mutIdx.Flush(ctx))

			mutPinID, mutAuxFiles, mutUnpin, err := mutIdx.PinSnapshotWithHandle()
			require.NoError(t, err)
			defer mutUnpin()

			require.NoError(t, follower.sh.WipeForInstall())
			// Transfer leader's block files.
			for _, sf := range files {
				if sf.Family != SnapshotFamilyBlock {
					continue
				}
				for off := int64(0); off < sf.Size; {
					n, rErr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
			}
			// Transfer mutated Aux files.
			for _, af := range mutAuxFiles {
				for off := int64(0); off < af.Size; {
					n, rErr := mutIdx.ReadSnapshotChunkForPin(mutPinID, af.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, follower.sh.WriteSnapshotChunk(SnapshotFamilyAux, af.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, follower.sh.FinalizeSnapshotFile(SnapshotFamilyAux, af.Name, af.Checksum))
			}

			// VerifyCut MUST reject BEFORE RecShardReset and BEFORE RemoveInstallMarker!
			err = follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0xCAFE)
			require.Error(t, err, "VerifyCut must reject mismatched cut")

			_, hasReset := follower.w.ShardResetAnchor(follower.sh.ShardID())
			require.False(t, hasReset, "RecShardReset must NOT be appended on VerifyCut failure")
			require.True(t, follower.cold.HasInstallMarker(), "install marker must stay on disk on VerifyCut failure")
			require.True(t, follower.sh.NeedsCatchup(), "NeedsCatchup must remain true on VerifyCut failure")
			require.True(t, follower.sh.IsFenced(), "IsFenced must remain true on VerifyCut failure")
		})
	}

	installCorruptCut(t, "MismatchedCutID", func(t *testing.T, idx *PebbleColdIndex, b ColdCheckpointCutBinding) {
		b.CutID[0] ^= 0xFF
		require.NoError(t, idx.RecordCheckpointCut(b))
	})

	installCorruptCut(t, "MismatchedEvictedRunDigest", func(t *testing.T, idx *PebbleColdIndex, b ColdCheckpointCutBinding) {
		b.EvictedRunCount = 1
		b.EvictedRunItemCount = 1
		b.EvictedRunDigest[0] ^= 0xAA
		require.NoError(t, idx.RecordCheckpointCut(b))
	})

	installCorruptCut(t, "MismatchedEvictedCounts", func(t *testing.T, idx *PebbleColdIndex, b ColdCheckpointCutBinding) {
		b.EvictedPtrCount = 1
		b.EvictedItemCount = 1
		require.NoError(t, idx.RecordCheckpointCut(b))
	})

	installCorruptCut(t, "MismatchedCheckpointLSNInCutBinding", func(t *testing.T, idx *PebbleColdIndex, b ColdCheckpointCutBinding) {
		b.CheckpointLSN += 5
		require.NoError(t, idx.RecordCheckpointCut(b))
	})

	t.Run("ZeroPrefixHashRejectedBeforeResetAndCleanInstallSucceeds", func(t *testing.T) {
		follIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir: "foll-clean-coldidx",
			FS:  vfs.NewMem(),
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = follIdx.Close() })

		follower := openRealEnv(t, 2803, nil, func(o *ShardOptions) {
			o.ColdIndex = follIdx
			o.MaxKHot = 1
			o.MinKHot = 1
		})
		_, _, _, err = follower.sh.Fence()
		require.NoError(t, err)

		require.NoError(t, follower.sh.WipeForInstall())
		buf := make([]byte, 32<<10)
		for _, sf := range files {
			for off := int64(0); off < sf.Size; {
				n, rErr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
		}

		err = follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0)
		require.ErrorIs(t, err, wal.ErrPrefixHashMismatch)
		_, hasReset := follower.w.ShardResetAnchor(follower.sh.ShardID())
		require.False(t, hasReset)
		require.True(t, follower.cold.HasInstallMarker())
		require.True(t, follower.sh.NeedsCatchup())

		// Clean ResetFromSnapshot with non-zero prefixHash succeeds.
		require.NoError(t, follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0xCAFE))
		anc, hasReset := follower.w.ShardResetAnchor(follower.sh.ShardID())
		require.True(t, hasReset)
		require.Equal(t, actualLSN, anc.LSN)
		require.False(t, follower.cold.HasInstallMarker())
		require.False(t, follower.sh.NeedsCatchup())
	})
}

func TestQueueWipeForInstallFastFailsConcurrentReads(t *testing.T) {
	ctx := context.Background()
	env := openRealEnv(t, 2810, nil, func(o *ShardOptions) {
		o.AutoPersist = true
	})

	ptr := makePtr(1, 0, 2810)
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	itemID := []byte("wipe-concurrent-item")
	_, err := env.sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  itemID,
		GroupID: gid,
		AtMS:    now + 10,
		Payload: []byte("payload"),
	})
	require.NoError(t, err)

	wipePaused := make(chan struct{})
	releaseWipe := make(chan struct{})
	var pauseOnce sync.Once
	sim.SetPointHook(func(point string) {
		if point == "shard.install.before_marker" {
			pauseOnce.Do(func() {
				close(wipePaused)
				<-releaseWipe
			})
		}
	})
	defer sim.SetPointHook(nil)

	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- env.sh.WipeForInstall()
	}()

	select {
	case <-wipePaused:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Queue WipeForInstall pause")
	}

	itemHash := queue.HashItemID(itemID)
	results := make(chan error, 6)
	go func() {
		_, gErr := env.sh.GetItem(ctx, itemHash)
		results <- gErr
	}()
	go func() {
		_, iErr := env.sh.InspectItem(ctx, itemHash)
		results <- iErr
	}()
	go func() {
		_, lErr := env.sh.ListPointersErr(ptr.Scope, 1)
		results <- lErr
	}()
	go func() {
		_, sErr := env.sh.ScopeStatsErr(ptr.Scope, 1)
		results <- sErr
	}()
	go func() {
		results <- env.sh.WithTable(func(*Table) error { return nil })
	}()
	go func() {
		_, ok := env.sh.InspectBucket(ptr)
		if ok {
			results <- errors.New("InspectBucket unexpectedly succeeded during wipe")
			return
		}
		results <- queue.ErrFenced
	}()

	for range 6 {
		select {
		case rErr := <-results:
			require.ErrorIs(t, rErr, queue.ErrFenced, "Queue read during WipeForInstall must fail fast with ErrFenced")
		case <-time.After(500 * time.Millisecond):
			close(releaseWipe)
			t.Fatal("Queue read blocked waiting for WipeForInstall")
		}
	}

	close(releaseWipe)
	require.NoError(t, <-wipeDone)
}

type failListFileStore struct {
	sys.FileStore
	listErr atomic.Pointer[error]
}

func (f *failListFileStore) List() ([]string, error) {
	if ep := f.listErr.Load(); ep != nil {
		return nil, *ep
	}
	return f.FileStore.List()
}

func TestShardEngineAdapterMarkerChecksSurfaceListErrors(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_769_500_000, 0))
	baseFS := sim.NewSimFS(sim.NewRand(2820))
	wrappedFS := &failListFileStore{FileStore: baseFS}

	coldStore, err := coldqueue.Open(coldqueue.Options{
		FS:     wrappedFS,
		Clock:  clk,
		SyncIO: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = coldStore.Close() })

	adapter := NewShardEngineAdapter(ShardEngineAdapterConfig{
		ShardID: 2820,
		VShard:  2820,
		Clock:   clk,
		Cold:    coldStore,
	})
	t.Cleanup(func() { _ = adapter.Close() })

	// Clean state reports (false, nil).
	marked, err := adapter.HasInstallMarker()
	require.NoError(t, err)
	require.False(t, marked)
	qMarked, err := adapter.HasQuarantineMarker()
	require.NoError(t, err)
	require.False(t, qMarked)

	// Inject List() I/O failure: BOTH HasInstallMarker and HasQuarantineMarker
	// MUST surface the error fail-closed instead of returning (false, nil).
	ioErr := errors.New("injected list io failure")
	wrappedFS.listErr.Store(&ioErr)

	marked, err = adapter.HasInstallMarker()
	require.ErrorIs(t, err, ioErr, "HasInstallMarker must surface fs.List() error")
	require.False(t, marked)

	qMarked, err = adapter.HasQuarantineMarker()
	require.ErrorIs(t, err, ioErr, "HasQuarantineMarker must surface fs.List() error")
	require.False(t, qMarked)

	// Clear fault, write both markers, verify true, then re-inject fault and confirm fail-closed.
	wrappedFS.listErr.Store(nil)
	require.NoError(t, adapter.WriteInstallMarker())
	require.NoError(t, adapter.WriteQuarantineMarker())

	marked, err = adapter.HasInstallMarker()
	require.NoError(t, err)
	require.True(t, marked)
	qMarked, err = adapter.HasQuarantineMarker()
	require.NoError(t, err)
	require.True(t, qMarked)

	wrappedFS.listErr.Store(&ioErr)
	_, err = adapter.HasInstallMarker()
	require.ErrorIs(t, err, ioErr)
	_, err = adapter.HasQuarantineMarker()
	require.ErrorIs(t, err, ioErr)
}

func TestQueueSnapshotVerifyCutFailureAndAbortCleanColdIndexAndPreserveBgErr(t *testing.T) {
	ctx := context.Background()

	type idxFactory struct {
		name string
		open func(t *testing.T, dir string) ColdIndex
	}
	factories := []idxFactory{
		{
			name: "PebbleColdIndex",
			open: func(t *testing.T, dir string) ColdIndex {
				idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir: dir,
					FS:  vfs.NewMem(),
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = idx.Close() })
				return idx
			},
		},
		{
			name: "MemColdIndex",
			open: func(t *testing.T, _ string) ColdIndex {
				idx := NewMemColdIndex()
				t.Cleanup(func() { _ = idx.Close() })
				return idx
			},
		},
	}

	for fIdx, fac := range factories {
		t.Run(fac.name, func(t *testing.T) {
			leaderIdx := fac.open(t, fmt.Sprintf("leader-bg-%d", fIdx))
			leader := openRealEnv(t, uint64(2830+fIdx*10), nil, func(o *ShardOptions) {
				o.ColdIndex = leaderIdx
				o.MaxKHot = 1
				o.MinKHot = 1
				o.AutoPersist = true
			})
			tbl := leader.sh.Table()
			now := leader.clk.NowMS()
			gid := makeGroupIDWithTS(now, 1)
			ptr := makePtr(1, 0, uint64(2830+fIdx))
			var itemIDs [][]byte
			for i := range 4 {
				id := []byte(fmt.Sprintf("retry-%s-j%d", fac.name, i))
				itemIDs = append(itemIDs, id)
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  id,
					GroupID: gid,
					AtMS:    now + int64((i+1)*10),
					Payload: []byte(fmt.Sprintf("payload-%d", i)),
				})
				require.NoError(t, err)
			}
			ckptLSN, err := leader.sh.FlushAndCheckpoint(ctx)
			require.NoError(t, err)
			require.Greater(t, ckptLSN, uint64(0))

			ckptData, ok := leader.cold.LatestCheckpoint(leader.sh.vshard)
			require.True(t, ok)
			snapDec, err := decodeCheckpointPayload(ckptData.Payload)
			require.NoError(t, err)
			require.NotZero(t, snapDec.ColdIdxCommittedEpoch)
			origBinding, found, err := leaderIdx.GetCheckpointCut(snapDec.ColdIdxCommittedEpoch)
			require.NoError(t, err)
			require.True(t, found)

			pinID, actualLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(ckptLSN)
			require.NoError(t, err)
			defer unpin()

			// Build a mutated ColdIndex snapshot with mismatched CutID.
			mutIdx := fac.open(t, fmt.Sprintf("mut-bg-%d", fIdx))
			require.NoError(t, mutIdx.WipeForInstall())
			buf := make([]byte, 32<<10)
			for _, sf := range files {
				if sf.Family != SnapshotFamilyAux {
					continue
				}
				for off := int64(0); off < sf.Size; {
					n, rErr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, mutIdx.WriteSnapshotChunk(sf.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, mutIdx.FinalizeSnapshotFile(sf.Name, sf.Checksum))
			}
			require.NoError(t, mutIdx.CommitSnapshotInstall())
			badBinding := origBinding
			badBinding.CutID[0] ^= 0xFF
			require.NoError(t, mutIdx.RecordCheckpointCut(badBinding))
			require.NoError(t, mutIdx.Flush(ctx))

			mutPinID, mutAuxFiles, mutUnpin, err := mutIdx.PinSnapshotWithHandle()
			require.NoError(t, err)
			defer mutUnpin()

			follIdx := fac.open(t, fmt.Sprintf("foll-bg-%d", fIdx))
			follower := openRealEnv(t, uint64(2831+fIdx*10), nil, func(o *ShardOptions) {
				o.ColdIndex = follIdx
				o.MaxKHot = 1
				o.MinKHot = 1
			})
			_, _, _, err = follower.sh.Fence()
			require.NoError(t, err)

			// Seed a fatal background error on PebbleColdIndex to confirm it is NOT
			// cleared inside CommitSnapshotInstall before VerifyCut + RemoveInstallMarker!
			injectedBgErr := fmt.Errorf("prior compaction corruption: %w", ErrColdIndexCorrupt)
			if pIdx, isPeb := follIdx.(*PebbleColdIndex); isPeb {
				pIdx.lastBgErr.Store(&injectedBgErr)
				require.ErrorIs(t, pIdx.BackgroundError(), ErrColdIndexCorrupt)
			}

			// Transfer leader block files + mutated Aux files.
			require.NoError(t, follower.sh.WipeForInstall())
			for _, sf := range files {
				if sf.Family != SnapshotFamilyBlock {
					continue
				}
				for off := int64(0); off < sf.Size; {
					n, rErr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
			}
			for _, af := range mutAuxFiles {
				for off := int64(0); off < af.Size; {
					n, rErr := mutIdx.ReadSnapshotChunkForPin(mutPinID, af.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, follower.sh.WriteSnapshotChunk(SnapshotFamilyAux, af.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, follower.sh.FinalizeSnapshotFile(SnapshotFamilyAux, af.Name, af.Checksum))
			}

			// 1. VerifyCut MUST fail, wipe follIdx clean (MaxWrittenEpoch == 0),
			//    and preserve PebbleColdIndex.BackgroundError()!
			err = follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0xCAFE)
			require.Error(t, err)
			require.Zero(t, follIdx.MaxWrittenEpoch(), "VerifyCut failure must wipe ColdIndex clean")
			if pIdx, isPeb := follIdx.(*PebbleColdIndex); isPeb {
				require.ErrorIs(t, pIdx.BackgroundError(), ErrColdIndexCorrupt,
					"VerifyCut failure must NOT clear PebbleColdIndex background error")
			}

			// 2. AbortSnapshotInstall must also leave follIdx clean and install marker intact.
			require.NoError(t, follower.sh.AbortSnapshotInstall())
			require.Zero(t, follIdx.MaxWrittenEpoch(), "AbortSnapshotInstall must leave ColdIndex clean")
			marked, mErr := follower.cold.HasInstallMarkerErr()
			require.NoError(t, mErr)
			require.True(t, marked)

			// 3. Clean retry with authentic block + aux files MUST succeed, clear
			//    PebbleColdIndex.BackgroundError() on RemoveInstallMarker, and restore all items!
			require.NoError(t, follower.sh.WipeForInstall())
			for _, sf := range files {
				for off := int64(0); off < sf.Size; {
					n, rErr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
			}
			require.NoError(t, follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0xCAFE))
			require.NoError(t, follIdx.BackgroundError(), "completed install must clear ColdIndex background error")
			require.False(t, follower.sh.NeedsCatchup())
			follower.sh.Unfence(2)
			for _, id := range itemIDs {
				_, gErr := follower.sh.GetItem(ctx, queue.HashItemID(id))
				require.NoError(t, gErr)
			}
		})
	}
}

func TestQueueSnapshotVerifyCutRejectsZeroCutIDAndNonEmptyColdIndexForZeroEpoch(t *testing.T) {
	ctx := context.Background()

	t.Run("NonEmptyColdIndexRejectedWhenColdIdxCommittedEpochIsZero", func(t *testing.T) {
		follIdx := NewMemColdIndex()
		t.Cleanup(func() { _ = follIdx.Close() })
		follower := openRealEnv(t, 2850, nil, func(o *ShardOptions) {
			o.ColdIndex = follIdx
		})
		_, _, _, err := follower.sh.Fence()
		require.NoError(t, err)

		// Build a non-empty MemColdIndex snapshot (MaxWrittenEpoch == 5) to pair
		// with an empty block snapshot (snapLSN == 0, ColdIdxCommittedEpoch == 0).
		srcIdx := NewMemColdIndex()
		t.Cleanup(func() { _ = srcIdx.Close() })
		require.NoError(t, srcIdx.PutBatch(5, []ColdIndexEntry{{
			ItemIDHash: queue.HashItemID([]byte("stale-cold-item")),
			GroupID:    makeGroupIDWithTS(follower.clk.NowMS(), 1),
			ItemID:     []byte("stale-cold-item"),
			SpillEpoch: 5,
		}}))
		require.Equal(t, uint64(5), srcIdx.MaxWrittenEpoch())
		pinID, auxFiles, unpin, err := srcIdx.PinSnapshotWithHandle()
		require.NoError(t, err)
		defer unpin()

		require.NoError(t, follower.sh.WipeForInstall())
		buf := make([]byte, 32<<10)
		for _, af := range auxFiles {
			for off := int64(0); off < af.Size; {
				n, rErr := srcIdx.ReadSnapshotChunkForPin(pinID, af.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, follower.sh.WriteSnapshotChunk(SnapshotFamilyAux, af.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, follower.sh.FinalizeSnapshotFile(SnapshotFamilyAux, af.Name, af.Checksum))
		}

		// ResetFromSnapshot at snapLSN=0 (ColdIdxCommittedEpoch == 0) MUST reject
		// the non-empty ColdIndex (MaxWrittenEpoch == 5) and wipe it clean!
		err = follower.sh.ResetFromSnapshot(ctx, 2, 0, 0)
		require.ErrorIs(t, err, errBadCheckpoint)
		require.Zero(t, follIdx.MaxWrittenEpoch(), "VerifyCut rejection must wipe non-empty ColdIndex")
		require.True(t, follower.sh.NeedsCatchup())
	})

	t.Run("ZeroCutIDRejectedWhenColdIdxCommittedEpochNonZero", func(t *testing.T) {
		leaderIdx := NewMemColdIndex()
		t.Cleanup(func() { _ = leaderIdx.Close() })
		leader := openRealEnv(t, 2851, nil, func(o *ShardOptions) {
			o.ColdIndex = leaderIdx
			o.MaxKHot = 100 // keep single item hot so needsAuxCut == false, ColdIdxCommittedEpoch > 0
			o.AutoPersist = true
		})
		now := leader.clk.NowMS()
		ptr := makePtr(1, 0, 2851)
		_, err := leader.sh.Table().Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("hot-only-item"),
			GroupID: makeGroupIDWithTS(now, 1),
			AtMS:    now + 10,
			Payload: []byte("hot"),
		})
		require.NoError(t, err)
		ckptLSN, err := leader.sh.FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		require.Greater(t, ckptLSN, uint64(0))

		ckptData, ok := leader.cold.LatestCheckpoint(leader.sh.vshard)
		require.True(t, ok)
		snapDec, err := decodeCheckpointPayload(ckptData.Payload)
		require.NoError(t, err)
		require.Greater(t, snapDec.ColdIdxCommittedEpoch, uint64(0))
		require.Equal(t, [16]byte{}, snapDec.ColdIdxCutID, "hot-only checkpoint exercises needsAuxCut == false branch")

		pinID, actualLSN, files, unpin, err := leader.sh.PinSnapshotWithHandle(ckptLSN)
		require.NoError(t, err)
		defer unpin()

		// Build mutated ColdIndex whose cut binding has CutID == 0!
		mutIdx := NewMemColdIndex()
		t.Cleanup(func() { _ = mutIdx.Close() })
		require.NoError(t, mutIdx.RecordCheckpointCut(ColdCheckpointCutBinding{
			CutEpoch:      snapDec.ColdIdxCommittedEpoch,
			CheckpointLSN: actualLSN,
			CutID:         [16]byte{}, // zero CutID must be rejected!
		}))
		mutPinID, mutAuxFiles, mutUnpin, err := mutIdx.PinSnapshotWithHandle()
		require.NoError(t, err)
		defer mutUnpin()

		follIdx := NewMemColdIndex()
		t.Cleanup(func() { _ = follIdx.Close() })
		follower := openRealEnv(t, 2852, nil, func(o *ShardOptions) {
			o.ColdIndex = follIdx
		})
		_, _, _, err = follower.sh.Fence()
		require.NoError(t, err)

		require.NoError(t, follower.sh.WipeForInstall())
		buf := make([]byte, 32<<10)
		for _, sf := range files {
			if sf.Family != SnapshotFamilyBlock {
				continue
			}
			for off := int64(0); off < sf.Size; {
				n, rErr := leader.sh.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
		}
		for _, af := range mutAuxFiles {
			for off := int64(0); off < af.Size; {
				n, rErr := mutIdx.ReadSnapshotChunkForPin(mutPinID, af.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, follower.sh.WriteSnapshotChunk(SnapshotFamilyAux, af.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, follower.sh.FinalizeSnapshotFile(SnapshotFamilyAux, af.Name, af.Checksum))
		}

		err = follower.sh.ResetFromSnapshot(ctx, 2, actualLSN, 0xCAFE)
		require.ErrorIs(t, err, errBadCheckpoint, "VerifyCut must reject binding.CutID == 0 when ColdIdxCommittedEpoch > 0")
		require.Zero(t, follIdx.MaxWrittenEpoch(), "VerifyCut failure must wipe ColdIndex clean")
	})
}

func TestQueueFinalizeSnapshotFileRejectsZeroChecksumOnNonEmpty(t *testing.T) {
	t.Run("ODirectColdQueueBlock", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_769_600_000, 0))
		fs := sim.NewSimFS(sim.NewRand(2860))
		cs, err := coldqueue.Open(coldqueue.Options{FS: fs, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cs.Close() })

		require.NoError(t, cs.WipeForInstall())
		require.NoError(t, cs.WriteSnapshotChunk("qblk-000001.dat", 0, []byte("non-empty-block-bytes")))
		err = cs.FinalizeSnapshotFile("qblk-000001.dat", 0)
		require.ErrorIs(t, err, coldqueue.ErrCorruptData, "expectedChecksum==0 must fail on non-empty cold block")

		names, listErr := fs.List()
		require.NoError(t, listErr)
		require.NotContains(t, names, "qblk-000001.dat", "corrupt cold block must be deleted on mismatch")

		// Zero-byte block file with expectedChecksum == 0 still succeeds.
		require.NoError(t, cs.FinalizeSnapshotFile("qblk-000002.dat", 0))
	})

	t.Run("MemColdIndex", func(t *testing.T) {
		idx := NewMemColdIndex()
		t.Cleanup(func() { _ = idx.Close() })
		require.NoError(t, idx.WipeForInstall())
		require.NoError(t, idx.WriteSnapshotChunk(memColdIndexSnapFilename, 0, []byte("non-empty-mem-idx")))
		err := idx.FinalizeSnapshotFile(memColdIndexSnapFilename, 0)
		require.ErrorIs(t, err, coldqueue.ErrCorruptData, "expectedChecksum==0 must fail on non-empty MemColdIndex file")
		require.Error(t, idx.CommitSnapshotInstall(), "corrupt MemColdIndex entry must be discarded")
	})

	t.Run("PebbleColdIndex", func(t *testing.T) {
		memFS := vfs.NewMem()
		idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/peb-zero-crc", FS: memFS})
		require.NoError(t, err)
		t.Cleanup(func() { _ = idx.Close() })
		require.NoError(t, idx.WipeForInstall())
		require.NoError(t, idx.WriteSnapshotChunk("000001.sst", 0, []byte("non-empty-sst")))
		err = idx.FinalizeSnapshotFile("000001.sst", 0)
		require.Error(t, err, "expectedChecksum==0 must fail on non-empty PebbleColdIndex file")
	})
}

// taking real checkpoint A (blocks A + cold index A), mutating/spilling again
// to take real checkpoint B (blocks B + cold index B), and installing blocks
// from A combined with the cold index from B (without editing any binding in
// place!) MUST be rejected by VerifyCut BEFORE RecShardReset and BEFORE
// RemoveInstallMarker, wiping the mismatched ColdIndex; installing consistent
// checkpoint B afterwards succeeds cleanly.
func TestQueueSnapshotVerifyCutRejectsRealTwoCheckpointMixedCut(t *testing.T) {
	ctx := context.Background()

	leaderIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "/leader-two-ckpt-idx",
		FS:  vfs.NewMem(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = leaderIdx.Close() })

	leader := openRealEnv(t, 2870, nil, func(o *ShardOptions) {
		o.ColdIndex = leaderIdx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := leader.sh.Table()
	now := leader.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// enqueue items across pointers and take real checkpoint A.
	for p := uint64(1); p <= 2; p++ {
		ptr := makePtr(1, 0, 2870+p)
		for i := range 3 {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("batchA-p%d-j%d", p, i)),
				GroupID: gid,
				AtMS:    now + int64((i+1)*10),
				Payload: []byte(fmt.Sprintf("payload-A-%d-%d", p, i)),
			})
			require.NoError(t, err)
		}
	}
	ckptA, err := leader.sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, ckptA, uint64(0))

	pinA, lsnA, filesA, unpinA, err := leader.sh.PinSnapshotWithHandle(ckptA)
	require.NoError(t, err)
	defer unpinA()
	require.Equal(t, ckptA, lsnA)

	// perform additional mutations/spills and take real checkpoint B.
	for p := uint64(3); p <= 4; p++ {
		ptr := makePtr(1, 0, 2870+p)
		for i := range 3 {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("batchB-p%d-j%d", p, i)),
				GroupID: gid,
				AtMS:    now + int64((i+10)*10),
				Payload: []byte(fmt.Sprintf("payload-B-%d-%d", p, i)),
			})
			require.NoError(t, err)
		}
	}
	ckptB, err := leader.sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.Greater(t, ckptB, ckptA)

	pinB, lsnB, filesB, unpinB, err := leader.sh.PinSnapshotWithHandle(ckptB)
	require.NoError(t, err)
	defer unpinB()
	require.Equal(t, ckptB, lsnB)

	// Verify checkpoint B's ColdIndex actually advanced CommittedEpoch past A
	// while still retaining A's historical binding key (the exact mixed-cut trap!).
	ckptAData, ok := leader.cold.LatestCheckpoint(leader.sh.vshard)
	require.True(t, ok)
	snapBDec, err := decodeCheckpointPayload(ckptAData.Payload)
	require.NoError(t, err)
	require.Greater(t, snapBDec.ColdIdxCommittedEpoch, uint64(1))

	follIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "/foll-two-ckpt-idx",
		FS:  vfs.NewMem(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = follIdx.Close() })

	follower := openRealEnv(t, 2871, nil, func(o *ShardOptions) {
		o.ColdIndex = follIdx
		o.MaxKHot = 1
		o.MinKHot = 1
	})
	_, _, _, err = follower.sh.Fence()
	require.NoError(t, err)

	copyFamily := func(pin uint64, files []SnapshotFile, fam SnapshotFileFamily) {
		buf := make([]byte, 32<<10)
		for _, sf := range files {
			if sf.Family != fam {
				continue
			}
			for off := int64(0); off < sf.Size; {
				n, rErr := leader.sh.ReadSnapshotChunkForPin(pin, sf.Family, sf.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, follower.sh.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, follower.sh.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
		}
	}

	// Install MIXED cut: real block files from checkpoint A + real cold index from checkpoint B!
	require.NoError(t, follower.sh.WipeForInstall())
	copyFamily(pinA, filesA, SnapshotFamilyBlock)
	copyFamily(pinB, filesB, SnapshotFamilyAux)

	err = follower.sh.ResetFromSnapshot(ctx, 2, lsnA, 0xCAFE)
	require.ErrorIs(t, err, errBadCheckpoint, "VerifyCut must reject mixed cut (blocks A + cold index B)")

	_, hasReset := follower.w.ShardResetAnchor(follower.sh.ShardID())
	require.False(t, hasReset, "RecShardReset must NOT be appended on mixed-cut rejection")
	require.True(t, follower.cold.HasInstallMarker(), "install marker must remain on disk on mixed-cut rejection")
	require.True(t, follower.sh.NeedsCatchup(), "NeedsCatchup must remain true on mixed-cut rejection")
	require.Zero(t, follIdx.CommittedEpoch(), "mismatched ColdIndex must be rolled back/wiped")

	// Installing consistent checkpoint B (blocks B + cold index B) afterwards MUST succeed!
	require.NoError(t, follower.sh.WipeForInstall())
	copyFamily(pinB, filesB, SnapshotFamilyBlock)
	copyFamily(pinB, filesB, SnapshotFamilyAux)

	require.NoError(t, follower.sh.ResetFromSnapshot(ctx, 2, lsnB, 0xBEEF))
	anc, hasReset := follower.w.ShardResetAnchor(follower.sh.ShardID())
	require.True(t, hasReset)
	require.Equal(t, lsnB, anc.LSN)
	require.False(t, follower.cold.HasInstallMarker())
	require.False(t, follower.sh.NeedsCatchup())

	// confirm item from checkpoint B is readable after restoring consistent checkpoint B.
	got, err := follower.sh.GetItem(ctx, queue.HashItemID([]byte("batchB-p4-j2")))
	require.NoError(t, err)
	require.Equal(t, []byte("payload-B-4-2"), got.Payload)
}

type pauseOnCkptReadVFS struct {
	reads atomic.Int32
	vfs.FS
	arm     atomic.Bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *pauseOnCkptReadVFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	f, err := p.FS.Open(name, opts...)
	if err != nil {
		return nil, err
	}
	return &pauseOnCkptReadFile{File: f, name: name, p: p}, nil
}

type pauseOnCkptReadFile struct {
	vfs.File
	name string
	p    *pauseOnCkptReadVFS
}

func (f *pauseOnCkptReadFile) ReadAt(b []byte, off int64) (int, error) {
	if f.p.arm.Load() && strings.Contains(f.name, ".ckpt-") {
		f.p.reads.Add(1)
		f.p.once.Do(func() {
			close(f.p.entered)
			<-f.p.release
		})
	}
	return f.File.ReadAt(b, off)
}

// TestQueueSnapshotPinChecksummingRunsOffLock checks that while
// Shard.PinSnapshotWithHandle is computing CRC32C checksums of hard-linked
// ColdIndex SST files in FinishPinSnapshot, coldGateMu and RuntimeReclaim have
// ALREADY been released so foreground Enqueue, ClaimBatch, and ReclaimWAL run
// without blocking.
func TestQueueSnapshotPinChecksummingRunsOffLock(t *testing.T) {
	ctx := context.Background()

	pfs := &pauseOnCkptReadVFS{
		FS:      vfs.NewMem(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir: "/offlock-pin-idx",
		FS:  pfs,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = idx.Close() })

	env := openRealEnv(t, 2875, nil, func(o *ShardOptions) {
		o.ColdIndex = idx
		o.MaxKHot = 1
		o.MinKHot = 1
		o.AutoPersist = true
	})
	tbl := env.sh.Table()
	now := env.clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	ptr := makePtr(1, 0, 2875)

	for i := range 5 {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("offlock-seed-%d", i)),
			GroupID: gid,
			AtMS:    now + int64((i+1)*10),
			Payload: bytes.Repeat([]byte("p"), 512),
		})
		require.NoError(t, err)
	}
	ckptLSN, err := env.sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)

	pfs.arm.Store(true)
	type pinOut struct {
		pinID uint64
		lsn   uint64
		files []SnapshotFile
		unpin func()
		err   error
	}
	pinDone := make(chan pinOut, 1)
	go func() {
		id, lsn, files, unpin, pErr := env.sh.PinSnapshotWithHandle(ckptLSN)
		pinDone <- pinOut{pinID: id, lsn: lsn, files: files, unpin: unpin, err: pErr}
	}()

	select {
	case <-pfs.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PinSnapshotWithHandle to enter off-lock ColdIndex checksumming")
	}

	// While PinSnapshotWithHandle is paused mid-CRC32C checksumming, foreground
	// writes (which spill under coldGateMu) AND ReclaimWAL (which acquires
	// RuntimeReclaim + coldGateMu) MUST complete immediately!
	fgDone := make(chan error, 1)
	go func() {
		for i := range 3 {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("offlock-fg-%d", i)),
				GroupID: gid,
				AtMS:    now + int64(100+i),
				Payload: []byte("concurrent-fg-ok"),
			}); err != nil {
				fgDone <- err
				return
			}
		}
		if err := env.sh.ReclaimWAL(ctx); err != nil {
			fgDone <- err
			return
		}
		fgDone <- nil
	}()

	select {
	case err := <-fgDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		close(pfs.release)
		t.Fatal("foreground Enqueue/ReclaimWAL blocked while PinSnapshotWithHandle was checksumming off-lock")
	}

	close(pfs.release)
	res := <-pinDone
	require.NoError(t, res.err)
	require.Equal(t, ckptLSN, res.lsn)
	require.NotEmpty(t, res.files)
	res.unpin()
}

func TestQueueSnapshotCancelDuringIndexChecksum(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fs := &pauseOnCkptReadVFS{FS: vfs.NewMem(), entered: make(chan struct{}), release: make(chan struct{})}
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/cancel-idx", FS: fs})
	require.NoError(t, err)
	t.Cleanup(func() { _ = idx.Close() })
	env := openRealEnv(t, 2876, nil, func(o *ShardOptions) {
		o.ColdIndex = idx
		o.AutoPersist = true
	})
	_, err = env.sh.Table().Enqueue(ctx, queue.EnqueueReq{
		Pointer: makePtr(1, 0, 2876), ItemID: []byte("cancel"), Payload: []byte("payload"),
		GroupID: makeGroupIDWithTS(env.clk.NowMS(), 1), AtMS: env.clk.NowMS(),
	})
	require.NoError(t, err)
	lsn, err := env.sh.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	fs.arm.Store(true)
	done := make(chan error, 1)
	go func() {
		_, _, _, unpin, err := env.sh.PinSnapshotWithHandleContext(ctx, lsn)
		if unpin != nil {
			unpin()
		}
		done <- err
	}()
	select {
	case <-fs.entered:
	case <-time.After(3 * time.Second):
		close(fs.release)
		t.Fatal("checkpoint read did not start")
	}
	pin := env.sh.Runtime().MinActivePinLSN()
	cancel()
	close(fs.release)
	err = <-done
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorAs(t, err, new(*shard.WALPinReleasedError))
	require.Equal(t, lsn+1, pin)
	require.Zero(t, env.sh.Runtime().MinActivePinLSN())
	require.Equal(t, int32(1), fs.reads.Load())
	names, err := fs.List("/")
	require.NoError(t, err)
	for _, name := range names {
		require.NotContains(t, name, ".ckpt-")
	}
}

type checkpointDropStore struct {
	coldqueue.ColdQueueStore
	afterDrop func()
}

func (s *checkpointDropStore) DropPointerFIFO(id coldqueue.VShardID, hash coldqueue.PointerHash, lsn uint64) (int, error) {
	n, err := s.ColdQueueStore.DropPointerFIFO(id, hash, lsn)
	if err == nil && s.afterDrop != nil {
		s.afterDrop()
	}
	return n, err
}

func TestQueueFollowerReclaimDrainsCancelsAfterCommitAdvances(t *testing.T) {
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/cancel-storm", FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = idx.Close() })
	cold := &checkpointDropStore{}
	env := openRealEnv(t, 9944, nil, func(o *ShardOptions) {
		o.AutoPersist = false
		o.CommitTracking = true
		o.DeferApply = true
		o.StartFenced = true
		o.ColdIndex = idx
		o.WALCoord = wal.NewNodeWALCoordinator(o.WAL, o.Clock)
		cold.ColdQueueStore = o.Cold
		o.Cold = cold
	})
	sh := env.sh
	ptr := makePtr(1, 0, 9944)
	sh.UnfenceFollower(1)
	var hash, lsn uint64
	appendRecord := func(m Mutation) {
		t.Helper()
		lsn++
		rec := makeReplicatedQueueRecord(sh.ShardID(), 1, lsn, hash, AppendMutations(nil, []Mutation{m}))
		hash = rec.PrefixHash
		done := make(chan error, 1)
		go func() { done <- sh.ApplyReplicatedWithCommit([]wal.Record{rec}, rec.LSN) }()
		require.NoError(t, <-done)
		require.Eventually(t, func() bool { return sh.AppliedLSN() == lsn }, time.Second, time.Millisecond)
		require.NoError(t, env.w.SealActiveSegment())
	}
	appendRecord(makeTestEnqueueMutation(ptr, "seed", env.clk.NowMS(), env.clk.NowMS(), 1, []byte("x")))
	appendCancel := func() { appendRecord(Mutation{Op: OpCancelPointer, Pointer: ptr}) }
	sim.SetPointHook(func(point string) {
		if point == "shard.reclaim.before_checkpoint" {
			appendCancel()
		}
	})
	defer sim.SetPointHook(nil)
	for _, mode := range []string{"single", "continuous", "canceled", "recovery"} {
		ctx, cancel := context.WithCancel(t.Context())
		paused := false
		if mode == "continuous" || mode == "canceled" {
			cold.afterDrop = func() {
				if sh.Table().applyQuiesceWaitersAtomic.Load() > 0 {
					paused = true
					if mode == "canceled" {
						cancel()
					}
					return
				}
				appendCancel()
			}
		}
		before := sh.rt.ReclaimFloor()
		err := sh.ReclaimWAL(ctx)
		cancel()
		cold.afterDrop = nil
		require.Zero(t, sh.Table().applyQuiesceWaitersAtomic.Load())
		require.Equal(t, mode == "continuous" || mode == "canceled", paused)
		if mode == "canceled" {
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, before, sh.rt.ReclaimFloor())
			require.NoError(t, sh.rt.UnhealthyError())
			continue
		}
		require.NoError(t, err)
		require.Equal(t, lsn, sh.rt.CheckpointLSN())
		require.Equal(t, lsn+1, sh.rt.ReclaimFloor())
		_, err = env.shOpts.WALCoord.Reclaim(0)
		require.NoError(t, err)
		require.Zero(t, env.w.Stats().SealedSegments)
	}
}

func TestQueueCheckpointCancelWaitingForColdGate(t *testing.T) {
	env := openRealEnv(t, 2878, nil, nil)
	_, err := env.sh.Table().Enqueue(t.Context(), queue.EnqueueReq{
		Pointer: makePtr(1, 0, 2878), ItemID: []byte("gate"), Payload: []byte("x"),
		GroupID: makeGroupIDWithTS(env.clk.NowMS(), 1), AtMS: env.clk.NowMS(),
	})
	require.NoError(t, err)
	for _, op := range []string{"reclaim", "snapshot"} {
		t.Run(op, func(t *testing.T) {
			tbl := env.sh.Table()
			tbl.coldGateMu.Lock()
			defer tbl.coldGateMu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if op == "reclaim" {
					done <- env.sh.ReclaimWAL(ctx)
					return
				}
				_, _, _, unpin, err := env.sh.PinSnapshotWithHandleContext(ctx, 0)
				if unpin != nil {
					unpin()
				}
				done <- err
			}()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(time.Second):
				t.Fatal("canceled request still waiting for cold storage")
			}
			require.Zero(t, env.sh.Runtime().MinActivePinLSN())
		})
	}
}

type pendingColdSnapshot struct {
	coldqueue.ColdQueueStore
	coldqueue.TwoPhaseSnapshotStore
	begun   chan struct{}
	aborted bool
}

func (s *pendingColdSnapshot) BeginPinSnapshot(lsn uint64) (uint64, uint64, error) {
	id, actual, err := s.TwoPhaseSnapshotStore.BeginPinSnapshot(lsn)
	close(s.begun)
	return id, actual, err
}

func (s *pendingColdSnapshot) AbortPendingPin(id uint64) {
	s.TwoPhaseSnapshotStore.AbortPendingPin(id)
	s.aborted = true
}

func TestQueueSnapshotCancelWaitingForIndexFlush(t *testing.T) {
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{Dir: "/cancel-flush", FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = idx.Close() })
	store := &pendingColdSnapshot{begun: make(chan struct{})}
	env := openRealEnv(t, 2877, nil, func(o *ShardOptions) {
		store.ColdQueueStore = o.Cold
		store.TwoPhaseSnapshotStore = o.Cold.(coldqueue.TwoPhaseSnapshotStore)
		o.Cold = store
		o.ColdIndex = idx
	})
	lsn, err := env.sh.FlushAndCheckpoint(t.Context())
	require.NoError(t, err)
	idx.flushSem <- struct{}{}
	defer func() { <-idx.flushSem }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, _, unpin, err := env.sh.PinSnapshotWithHandleContext(ctx, lsn)
		if unpin != nil {
			unpin()
		}
		done <- err
	}()
	select {
	case <-store.begun:
	case err := <-done:
		t.Fatalf("snapshot ended before pinning cold files, err %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("cold snapshot did not start")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorAs(t, err, new(*shard.WALPinReleasedError))
	case <-time.After(time.Second):
		t.Fatal("canceled snapshot kept waiting for the index flush")
	}
	require.True(t, store.aborted)
	require.Zero(t, env.sh.Runtime().MinActivePinLSN())
}
