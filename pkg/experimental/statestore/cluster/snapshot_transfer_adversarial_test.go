package cluster

import (
	"bytes"
	"context"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

var snapshotTestCRC32CTable = crc32.MakeTable(crc32.Castagnoli)

func snapshotTestHasInstallMarker(t *testing.T, n *snapMatrixNode) bool {
	t.Helper()
	switch n.factory.id {
	case snapFactoryRun, snapFactoryIdemMem, snapFactoryKVMem:
		marked, err := installmarker.Has(n.rawEngFS)
		require.NoError(t, err)
		return marked
	case snapFactoryIdemPebble:
		marked, err := n.idemSt.pebble.mgr.HasInstallMarker()
		require.NoError(t, err)
		return marked
	case snapFactoryKVPebble:
		marked, err := n.kvSnap.HasInstallMarker()
		require.NoError(t, err)
		return marked
	case snapFactoryQueueMem, snapFactoryQueuePeb:
		marked, err := n.coldQ.HasInstallMarkerErr()
		require.NoError(t, err)
		return marked
	default:
		t.Fatalf("unknown factory %s", n.factory.id)
		return false
	}
}

func snapshotTestReclaimWAL(t *testing.T, n *snapMatrixNode) (int, error) {
	t.Helper()
	var err error
	switch n.factory.id {
	case snapFactoryRun:
		_, err = n.runEng.ReclaimWAL(0)
	case snapFactoryIdemMem, snapFactoryIdemPebble:
		err = n.idemSt.ReclaimWAL()
	case snapFactoryKVMem, snapFactoryKVPebble:
		err = n.kvSh.ReclaimWAL()
	case snapFactoryQueueMem, snapFactoryQueuePeb:
		err = n.queueSh.ReclaimWAL()
	default:
		t.Fatalf("unknown factory %s", n.factory.id)
	}
	if err != nil {
		return 0, err
	}
	return n.walCoord.Reclaim(0)
}

func snapshotTestAssertStagedFileRemoved(t *testing.T, n *snapMatrixNode, family SnapshotFileFamily, name string) {
	t.Helper()
	switch n.factory.id {
	case snapFactoryRun:
		names, err := n.rawEngFS.List()
		require.NoError(t, err)
		require.NotContains(t, names, name, "corrupt run cold block %q must be removed from disk", name)
	case snapFactoryQueueMem:
		if family == SnapshotFamilyBlock {
			names, err := n.rawEngFS.List()
			require.NoError(t, err)
			require.NotContains(t, names, name, "corrupt queue cold block %q must be removed from disk", name)
		}
	case snapFactoryQueuePeb:
		if family == SnapshotFamilyBlock {
			names, err := n.rawEngFS.List()
			require.NoError(t, err)
			require.NotContains(t, names, name, "corrupt queue cold block %q must be removed from disk", name)
		} else if family == SnapshotFamilyAux {
			_, statErr := n.pebbleMem.Stat(n.pebbleMem.PathJoin(n.pebbleDir+".install", name))
			require.True(t, errors.Is(statErr, os.ErrNotExist), "corrupt queue pebble aux file %q must be removed from staging (err=%v)", name, statErr)
		}
	case snapFactoryKVPebble, snapFactoryIdemPebble:
		_, statErr := n.pebbleMem.Stat(n.pebbleMem.PathJoin(n.pebbleDir+".install", name))
		require.True(t, errors.Is(statErr, os.ErrNotExist), "corrupt pebble staged file %q must be removed from staging (err=%v)", name, statErr)
	}
}

func snapshotTestReadPinnedFile(t *testing.T, snap FileSnapshotStore, pinID uint64, sf SnapshotFile) ([]byte, error) {
	t.Helper()
	if sf.Size == 0 {
		return nil, nil
	}
	buf := make([]byte, 32<<10)
	out := make([]byte, 0, sf.Size)
	for off := int64(0); off < sf.Size; {
		n, err := snap.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if n > 0 {
			out = append(out, buf[:n]...)
			off += int64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return out, nil
}

//  1. Every pinned non-empty snapshot file carries an exact Castagnoli CRC32C checksum.
//  2. Flipping a single bit in a transferred chunk causes FinalizeSnapshotFile to fail
//     STRICTLY BEFORE ResetFromSnapshot across all 7 engine factories (run, idem mem/pebble,
//     kv mem/pebble, queue mem/pebble).
//  3. After rejection, no RecShardReset anchor exists, install.inprogress remains durable
//     on disk, NeedsCatchup() == true, and a subsequent clean retry succeeds completely.
//  4. End-to-end wire catchup over CatchupStartRespMsg + MsgCatchupBlockChunkResp catches
//     in-flight chunk bit corruption via the manifest checksum before ResetFromSnapshot.
func TestSnapshotCorruptedChunkFailsAtFinalizeBeforeReset(t *testing.T) {
	t.Run("DirectFinalizeAll7Factories", func(t *testing.T) {
		for idx, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				ctx := context.Background()
				clk := sim.NewSimClock(time.Unix(1_769_000_000, 0))
				seed := uint64(31000 + idx*100)

				sender := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
					shardID:        uint32(3100 + idx),
					seed:           seed,
					commitTracking: true,
					startFenced:    false,
				})
				defer sender.closeHandles()

				const numItems = 6
				for i := range numItems {
					require.NoError(t, sender.seedWrite(ctx, i))
				}
				require.NoError(t, sender.flushAndCheckpoint(ctx))
				snap := sender.captureSnapshot(t, ctx, 0)
				require.NotEmpty(t, snap.files)

				// Every non-empty file must expose its exact Castagnoli CRC32C.
				targetIdx := -1
				for i, fp := range snap.files {
					wantCRC := crc32.Checksum(fp.data, snapshotTestCRC32CTable)
					require.Equal(t, wantCRC, fp.file.Checksum, "file %s checksum mismatch", fp.file.Name)
					if len(fp.data) > 0 && targetIdx == -1 {
						targetIdx = i
					}
				}
				require.NotEqual(t, -1, targetIdx, "expected at least one non-empty snapshot file")

				recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
					shardID:        uint32(3100 + idx),
					seed:           seed + 50,
					commitTracking: true,
					startFenced:    true,
				})
				defer recv.closeHandles()

				require.NoError(t, recv.snap.WipeForInstall())
				require.True(t, recv.needsCatchup())
				require.True(t, snapshotTestHasInstallMarker(t, recv))

				corruptFile := snap.files[targetIdx]
				corruptData := bytes.Clone(corruptFile.data)
				corruptData[len(corruptData)/2] ^= 0x80

				require.NoError(t, recv.snap.WriteSnapshotChunk(corruptFile.file.Family, corruptFile.file.Name, 0, corruptData))
				finErr := recv.snap.FinalizeSnapshotFile(corruptFile.file.Family, corruptFile.file.Name, corruptFile.file.Checksum)
				require.Error(t, finErr, "FinalizeSnapshotFile must reject corrupted chunk via CRC32C")
				snapshotTestAssertStagedFileRemoved(t, recv, corruptFile.file.Family, corruptFile.file.Name)

				// marker, NeedsCatchup, and absence of RecShardReset must be verified before ResetFromSnapshot.
				_, hasReset := recv.wal.ShardResetAnchor(recv.opts.shardID)
				require.False(t, hasReset, "RecShardReset must never be appended after FinalizeSnapshotFile failure")
				require.True(t, snapshotTestHasInstallMarker(t, recv), "install marker must stay durable on disk")
				require.True(t, recv.needsCatchup(), "NeedsCatchup must remain true")

				recv.snap.AbortSnapshotInstall()
				require.True(t, snapshotTestHasInstallMarker(t, recv), "install marker must survive AbortSnapshotInstall")
				require.True(t, recv.needsCatchup())

				// Retry with clean snapshot must succeed and restore exact sender data.
				require.NoError(t, recv.installCapturedSnapshot(snap, 0))
				require.False(t, recv.needsCatchup())
				require.False(t, snapshotTestHasInstallMarker(t, recv))
				recv.store.Unfence(snap.term)
				recv.verifyCommittedPrefix(t, ctx, numItems)
			})
		}
	})

	t.Run("EndToEndWireCorruptChunkRejected", func(t *testing.T) {
		for idx, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				ctx := context.Background()
				clk := sys.NewRealClock()
				seed := uint64(32000 + idx*100)

				var corruptEnabled atomic.Bool
				corruptEnabled.Store(true)
				var corruptedOnce atomic.Bool

				wrapFollower := func(base RPCTransport) RPCTransport {
					return &matrixInterceptTransport{
						base: base,
						onResp: func(reqID, respID uint8, payload []byte) (uint8, []byte, error) {
							if corruptEnabled.Load() && reqID == MsgCatchupBlockChunkReq && respID == MsgCatchupBlockChunkResp {
								chunk, err := DecodeCatchupChunkResp(payload)
								if err == nil && chunk.OK && len(chunk.Data) > 0 && corruptedOnce.CompareAndSwap(false, true) {
									chunk.Data[len(chunk.Data)/2] ^= 0x40
									return respID, EncodeCatchupChunkResp(chunk), nil
								}
							}
							return respID, payload, nil
						},
					}
				}

				cl := newMatrixReplicaCluster(t, f, clk, seed, wrapFollower)
				const numItems = 4
				for i := range numItems {
					require.NoError(t, cl.primaryNode.write(ctx, i))
				}
				require.NoError(t, cl.primaryNode.flushAndCheckpoint(ctx))

				catchupErr := cl.followerRep.RunFullCatchup(ctx, cl.primaryAddr, sim.NewSimFS(sim.NewRand(seed+900)))
				require.True(t, corruptedOnce.Load(), "interceptor must have flipped a bit in a wire chunk")
				require.Error(t, catchupErr, "wire chunk bit-flip must fail catchup via manifest CRC32C")
				require.True(t, cl.followerNode.needsCatchup(), "follower must remain NeedsCatchup after corrupt wire chunk")
				require.True(t, snapshotTestHasInstallMarker(t, cl.followerNode), "install marker must stay on disk")

				row, _ := cl.coord.Table().Shard(cl.shardID)
				require.False(t, slices.Contains(row.InSync, cl.followerID), "corrupted follower must not enter InSync")

				// Disable corruption and verify clean retry succeeds and joins InSync.
				corruptEnabled.Store(false)
				require.NoError(t, cl.followerRep.RunFullCatchup(ctx, cl.primaryAddr, sim.NewSimFS(sim.NewRand(seed+901))))
				require.False(t, cl.followerNode.needsCatchup())
				require.False(t, snapshotTestHasInstallMarker(t, cl.followerNode))
				cl.followerNode.verifyCommittedPrefix(t, ctx, numItems)
			})
		}
	})
}

//  1. Overlapping pins (pinID 1 vs pinID 2) receive distinct pinIDs and return strictly
//     their own snapshot cut bytes via ReadSnapshotChunkForPin.
//  2. Releasing pinID 1 does NOT break reads from active pinID 2.
//  3. Reading from released pinID 1 fails immediately (never falls back to pinID 2).
//  4. Installing from active pinID 2 after pinID 1 is released restores batch 2 cleanly.
func TestSnapshotOverlappingPinsStrictPinIDIsolation(t *testing.T) {
	for idx, f := range allSnapMatrixFactories {
		t.Run(string(f.id), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_769_100_000, 0))
			seed := uint64(33000 + idx*100)

			primary := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        uint32(3300 + idx),
				seed:           seed,
				commitTracking: true,
				startFenced:    false,
			})
			defer primary.closeHandles()

			// items 0..2.
			for i := range 3 {
				require.NoError(t, primary.seedWrite(ctx, i))
			}
			require.NoError(t, primary.flushAndCheckpoint(ctx))
			_, lsn1, _, _ := primary.store.WALState()
			require.NoError(t, primary.snap.FlushForSnapshot(ctx, lsn1, 0))

			pinID1, actualLSN1, files1, unpin1, err := primary.snap.PinSnapshotWithHandle(lsn1)
			require.NoError(t, err)
			require.NotZero(t, pinID1)
			require.GreaterOrEqual(t, actualLSN1, lsn1)
			require.NotEmpty(t, files1)

			// Capture baseline bytes for every file in pinID 1.
			pin1Ref := make(map[string][]byte, len(files1))
			for _, sf := range files1 {
				data, rErr := snapshotTestReadPinnedFile(t, primary.snap, pinID1, sf)
				require.NoError(t, rErr)
				require.Equal(t, sf.Checksum, crc32.Checksum(data, snapshotTestCRC32CTable))
				pin1Ref[sf.Name] = data
			}

			// items 3..7 while pinID 1 is STILL ACTIVE.
			for i := 3; i < 8; i++ {
				require.NoError(t, primary.seedWrite(ctx, i))
			}
			require.NoError(t, primary.flushAndCheckpoint(ctx))
			_, lsn2, _, _ := primary.store.WALState()
			require.Greater(t, lsn2, actualLSN1)
			require.NoError(t, primary.snap.FlushForSnapshot(ctx, lsn2, 0))

			pinID2, actualLSN2, files2, unpin2, err := primary.snap.PinSnapshotWithHandle(lsn2)
			require.NoError(t, err)
			defer unpin2()
			require.NotEqual(t, pinID1, pinID2, "overlapping pins must have distinct pinIDs")
			require.Greater(t, actualLSN2, actualLSN1)
			require.NotEmpty(t, files2)

			// Re-read EVERY file from pinID 1 while pinID 2 is open: bytes MUST stay bit-identical.
			for _, sf := range files1 {
				got, rErr := snapshotTestReadPinnedFile(t, primary.snap, pinID1, sf)
				require.NoError(t, rErr)
				require.Equal(t, pin1Ref[sf.Name], got, "pinID 1 file %s mutated while pinID 2 active", sf.Name)
			}

			// Release pinID 1 while pinID 2 stays active.
			unpin1()

			// Reading from released pinID 1 MUST fail (no fallback to pinID 2).
			var nonEmptyPin1 SnapshotFile
			for _, sf := range files1 {
				if sf.Size > 0 {
					nonEmptyPin1 = sf
					break
				}
			}
			require.NotZero(t, nonEmptyPin1.Size)
			_, staleErr := primary.snap.ReadSnapshotChunkForPin(pinID1, nonEmptyPin1.Family, nonEmptyPin1.Name, 0, make([]byte, 64))
			require.Error(t, staleErr, "reading from released pinID 1 must fail")

			// Reading from active pinID 2 MUST still succeed and install cleanly onto a follower.
			term2, dur2, _, hash2 := primary.store.WALState()
			snapTerm2, snapHash2 := primary.lookupAnchor(t, actualLSN2, term2, hash2)
			_ = dur2

			payloads2 := make([]snapFilePayload, 0, len(files2))
			for _, sf := range files2 {
				data, rErr := snapshotTestReadPinnedFile(t, primary.snap, pinID2, sf)
				require.NoError(t, rErr)
				require.Equal(t, sf.Checksum, crc32.Checksum(data, snapshotTestCRC32CTable))
				payloads2 = append(payloads2, snapFilePayload{file: sf, data: data})
			}

			follower := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        uint32(3300 + idx),
				seed:           seed + 50,
				commitTracking: true,
				startFenced:    true,
			})
			defer follower.closeHandles()
			require.NoError(t, follower.installCapturedSnapshot(capturedSnapshot{
				term:       snapTerm2,
				snapLSN:    actualLSN2,
				prefixHash: snapHash2,
				files:      payloads2,
			}, 0))
			follower.store.Unfence(snapTerm2)
			follower.verifyCommittedPrefix(t, ctx, 8)

			// Releasing pinID 2 also invalidates reads against pinID 2.
			unpin2()
			var nonEmptyPin2 SnapshotFile
			for _, sf := range files2 {
				if sf.Size > 0 {
					nonEmptyPin2 = sf
					break
				}
			}
			require.NotZero(t, nonEmptyPin2.Size)
			_, staleErr2 := primary.snap.ReadSnapshotChunkForPin(pinID2, nonEmptyPin2.Family, nonEmptyPin2.Name, 0, make([]byte, 64))
			require.Error(t, staleErr2, "reading from released pinID 2 must fail")
		})
	}
}

//  1. Pinning a snapshot via PinSnapshotWithHandle pins the WAL at actualSnapLSN+1 so
//     concurrent ReclaimWAL() + NodeWALCoordinator.Reclaim(0) CANNOT drop WAL records
//     above actualSnapLSN even after newer writes flush and seal WAL segments.
//  2. Releasing the pin (both direct unpin and CatchupDoneReq{Abort: true} on a live
//     Replica catchup session) allows subsequent ReclaimWAL() to advance and reclaim.
func TestSnapshotWALPinProtectsTailDuringSnapshotSend(t *testing.T) {
	t.Run("DirectPinAndUnpinAll7Factories", func(t *testing.T) {
		for idx, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				ctx := context.Background()
				clk := sim.NewSimClock(time.Unix(1_769_200_000, 0))
				seed := uint64(34000 + idx*100)

				node := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
					shardID:        uint32(3400 + idx),
					seed:           seed,
					commitTracking: true,
					startFenced:    false,
				})
				defer node.closeHandles()

				// Batch 1: establish snap cut at actualSnapLSN > 0.
				for i := range 3 {
					require.NoError(t, node.seedWrite(ctx, i))
				}
				require.NoError(t, node.flushAndCheckpoint(ctx))
				_, lsn1, _, _ := node.store.WALState()
				require.Greater(t, lsn1, uint64(0))
				require.NoError(t, node.snap.FlushForSnapshot(ctx, lsn1, 0))

				_, actualSnapLSN, _, unpin, err := node.snap.PinSnapshotWithHandle(lsn1)
				require.NoError(t, err)
				require.GreaterOrEqual(t, actualSnapLSN, lsn1)

				// Batch 2: write many records AFTER actualSnapLSN, flush/checkpoint them,
				// and seal WAL segments while the snapshot pin is STILL HELD.
				for i := 3; i < 18; i++ {
					require.NoError(t, node.seedWrite(ctx, i))
				}
				require.NoError(t, node.flushAndCheckpoint(ctx))
				require.NoError(t, node.wal.SealActiveSegment())
				_, durableAfterBatch2, _, _ := node.store.WALState()
				require.Greater(t, durableAfterBatch2, actualSnapLSN)

				// Trigger WAL reclamation while snapshot pin is active.
				_, err = snapshotTestReclaimWAL(t, node)
				require.NoError(t, err)

				// EffectiveSafeLSN MUST be clamped at or below actualSnapLSN+1.
				safePinned, registered := node.walCoord.EffectiveSafeLSN(node.opts.shardID)
				require.True(t, registered)
				require.LessOrEqual(t, safePinned, actualSnapLSN+1,
					"WAL pin must clamp EffectiveSafeLSN <= actualSnapLSN+1 (%d) while snapshot is pinned", actualSnapLSN+1)

				// Every tail WAL record from actualSnapLSN+1..durableAfterBatch2 MUST remain readable!
				var replayed []uint64
				require.NoError(t, node.wal.ReplayShardRange(node.opts.shardID, actualSnapLSN+1, durableAfterBatch2, func(rec wal.Record) error {
					replayed = append(replayed, rec.LSN)
					return nil
				}))
				require.NotEmpty(t, replayed, "tail WAL records > actualSnapLSN must be retained while pinned")
				require.Equal(t, actualSnapLSN+1, replayed[0], "first tail WAL record actualSnapLSN+1 must not be dropped")
				require.Equal(t, durableAfterBatch2, replayed[len(replayed)-1], "latest tail WAL record must be present")

				// Release snapshot pin and verify ReclaimWAL now advances past actualSnapLSN+1!
				unpin()
				require.NoError(t, node.flushAndCheckpoint(ctx))
				require.NoError(t, node.wal.SealActiveSegment())
				reclaimed, err := snapshotTestReclaimWAL(t, node)
				require.NoError(t, err)

				safeAfterUnpin, registered := node.walCoord.EffectiveSafeLSN(node.opts.shardID)
				require.True(t, registered)
				require.Greater(t, safeAfterUnpin, actualSnapLSN+1,
					"EffectiveSafeLSN must advance past actualSnapLSN+1 after unpin (got %d, snap=%d)", safeAfterUnpin, actualSnapLSN)
				require.GreaterOrEqual(t, reclaimed, 0)
			})
		}
	})

	t.Run("CatchupSessionAbortReleasesWALPin", func(t *testing.T) {
		for idx, f := range allSnapMatrixFactories {
			t.Run(string(f.id), func(t *testing.T) {
				ctx := context.Background()
				clk := sys.NewRealClock()
				seed := uint64(35000 + idx*100)

				cl := newMatrixPrimaryCluster(t, f, clk, seed)
				for i := range 3 {
					require.NoError(t, cl.primaryNode.write(ctx, i))
				}
				require.NoError(t, cl.primaryNode.flushAndCheckpoint(ctx))

				row, _ := cl.coord.Table().Shard(cl.shardID)
				const sessionID uint64 = 777
				startResp := cl.primaryRep.HandleCatchupStart(ctx, CatchupStartReqMsg{
					ShardID:           cl.shardID,
					Epoch:             row.Epoch,
					Term:              row.Term,
					SessionID:         sessionID,
					FollowerID:        cl.followerID,
					FollowerAddr:      cl.followerAddr,
					NeedsFullSnapshot: true,
					SkipLiveStream:    true,
				})
				require.True(t, startResp.OK, "HandleCatchupStart failed: %s", startResp.ErrMsg)
				require.Greater(t, startResp.SnapLSN, uint64(0))
				require.Equal(t, 1, cl.primaryRep.ActiveCatchupSessions())

				// Write more records after snapshot cut and attempt WAL reclaim while session is active.
				for i := 3; i < 12; i++ {
					require.NoError(t, cl.primaryNode.write(ctx, i))
				}
				require.NoError(t, cl.primaryNode.flushAndCheckpoint(ctx))
				require.NoError(t, cl.primaryNode.wal.SealActiveSegment())
				_, err := snapshotTestReclaimWAL(t, cl.primaryNode)
				require.NoError(t, err)

				safePinned, ok := cl.primaryNode.walCoord.EffectiveSafeLSN(cl.shardID)
				require.True(t, ok)
				require.LessOrEqual(t, safePinned, startResp.SnapLSN+1,
					"active catchup session must keep WAL pinned <= SnapLSN+1")

				// Abort the catchup session -> WAL pin must be released with zero leaks!
				doneResp := cl.primaryRep.HandleCatchupDone(CatchupDoneReqMsg{
					ShardID:    cl.shardID,
					SessionID:  sessionID,
					FollowerID: cl.followerID,
					Abort:      true,
				})
				require.True(t, doneResp.OK)
				require.Zero(t, cl.primaryRep.ActiveCatchupSessions())

				require.NoError(t, cl.primaryNode.flushAndCheckpoint(ctx))
				require.NoError(t, cl.primaryNode.wal.SealActiveSegment())
				_, err = snapshotTestReclaimWAL(t, cl.primaryNode)
				require.NoError(t, err)

				safeAfterAbort, ok := cl.primaryNode.walCoord.EffectiveSafeLSN(cl.shardID)
				require.True(t, ok)
				require.Greater(t, safeAfterAbort, startResp.SnapLSN+1,
					"aborting catchup session must release WAL pin so ReclaimWAL advances")
			})
		}
	})
}

//  1. ResetFromSnapshot(term, snapLSN > 0, prefixHash == 0) is rejected with
//     wal.ErrPrefixHashMismatch STRICTLY BEFORE RecShardReset or install-marker removal
//     across all 7 engine factories.
//  2. For Idem (mem + pebble), a non-zero mismatched PrefixHash against the snapshot
//     header is also rejected with wal.ErrPrefixHashMismatch before RecShardReset.
//  3. After abort + clean retry with the real PrefixHash, install succeeds completely.
func TestSnapshotPrefixHashRejectedBeforeResetAndMarkerRemoval(t *testing.T) {
	for idx, f := range allSnapMatrixFactories {
		t.Run(string(f.id), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_769_300_000, 0))
			seed := uint64(36000 + idx*100)

			sender := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        uint32(3600 + idx),
				seed:           seed,
				commitTracking: true,
				startFenced:    false,
			})
			defer sender.closeHandles()

			const numItems = 4
			for i := range numItems {
				require.NoError(t, sender.seedWrite(ctx, i))
			}
			require.NoError(t, sender.flushAndCheckpoint(ctx))
			snap := sender.captureSnapshot(t, ctx, 0)
			require.Greater(t, snap.snapLSN, uint64(0))
			require.NotZero(t, snap.prefixHash)

			recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        uint32(3600 + idx),
				seed:           seed + 50,
				commitTracking: true,
				startFenced:    true,
			})
			defer recv.closeHandles()

			stageFiles := func() {
				require.NoError(t, recv.snap.WipeForInstall())
				for _, fp := range snap.files {
					if len(fp.data) > 0 {
						require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data))
					}
					require.NoError(t, recv.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name, fp.file.Checksum))
				}
			}

			// 1. Zero PrefixHash with snapLSN > 0 MUST fail BEFORE RecShardReset and marker removal.
			stageFiles()
			zeroErr := recv.snap.ResetFromSnapshot(snap.term, snap.snapLSN, 0)
			require.ErrorIs(t, zeroErr, wal.ErrPrefixHashMismatch)
			_, hasReset := recv.wal.ShardResetAnchor(recv.opts.shardID)
			require.False(t, hasReset, "RecShardReset must not be written when PrefixHash == 0")
			require.True(t, snapshotTestHasInstallMarker(t, recv), "install marker must stay on disk")
			require.True(t, recv.needsCatchup(), "NeedsCatchup must stay true")
			recv.snap.AbortSnapshotInstall()

			// 2. For Idem (mem + pebble), mismatched non-zero PrefixHash against the
			//    snapshot header MUST also fail before RecShardReset and marker removal.
			if f.id == snapFactoryIdemMem || f.id == snapFactoryIdemPebble {
				stageFiles()
				mismatchErr := recv.snap.ResetFromSnapshot(snap.term, snap.snapLSN, snap.prefixHash^0xdeadbeef)
				require.ErrorIs(t, mismatchErr, wal.ErrPrefixHashMismatch)
				_, hasReset = recv.wal.ShardResetAnchor(recv.opts.shardID)
				require.False(t, hasReset, "RecShardReset must not be written on PrefixHash mismatch")
				require.True(t, snapshotTestHasInstallMarker(t, recv), "install marker must stay on disk")
				require.True(t, recv.needsCatchup(), "NeedsCatchup must stay true")
				recv.snap.AbortSnapshotInstall()
			}

			// 3. Clean install with the true PrefixHash succeeds and restores exact data.
			require.NoError(t, recv.installCapturedSnapshot(snap, 0))
			require.False(t, recv.needsCatchup())
			require.False(t, snapshotTestHasInstallMarker(t, recv))
			anc, hasReset := recv.wal.ShardResetAnchor(recv.opts.shardID)
			require.True(t, hasReset)
			require.Equal(t, snap.snapLSN, anc.LSN)
			require.Equal(t, snap.prefixHash, anc.PrefixHash)
			recv.store.Unfence(snap.term)
			recv.verifyCommittedPrefix(t, ctx, numItems)
		})
	}
}

// passing expectedChecksum == 0 to FinalizeSnapshotFile MUST NEVER skip CRC32C
// verification on non-empty files across KV (mem/pebble), Queue (mem/pebble,
// both Block and Aux), and Run, and MUST remove the corrupt file from disk/staging.
func TestSnapshotZeroChecksumRejectedOnNonEmptyFile(t *testing.T) {
	factories := []snapMatrixFactory{}
	for _, f := range allSnapMatrixFactories {
		switch f.id {
		case snapFactoryRun, snapFactoryKVMem, snapFactoryKVPebble, snapFactoryQueueMem, snapFactoryQueuePeb:
			factories = append(factories, f)
		}
	}
	require.Len(t, factories, 5)

	for idx, f := range factories {
		t.Run(string(f.id), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_769_400_000, 0))
			seed := uint64(37000 + idx*100)

			sender := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        uint32(3700 + idx),
				seed:           seed,
				commitTracking: true,
				startFenced:    false,
			})
			defer sender.closeHandles()

			for i := range 6 {
				require.NoError(t, sender.seedWrite(ctx, i))
			}
			require.NoError(t, sender.flushAndCheckpoint(ctx))
			snap := sender.captureSnapshot(t, ctx, 0)
			require.NotEmpty(t, snap.files)

			recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        uint32(3700 + idx),
				seed:           seed + 50,
				commitTracking: true,
				startFenced:    true,
			})
			defer recv.closeHandles()

			require.NoError(t, recv.snap.WipeForInstall())

			testedFamilies := map[SnapshotFileFamily]bool{}
			for _, fp := range snap.files {
				if len(fp.data) == 0 || testedFamilies[fp.file.Family] {
					continue
				}
				testedFamilies[fp.file.Family] = true
				require.NoError(t, recv.snap.WriteSnapshotChunk(fp.file.Family, fp.file.Name, 0, fp.data))
				err := recv.snap.FinalizeSnapshotFile(fp.file.Family, fp.file.Name, 0)
				require.Error(t, err, "expectedChecksum==0 must fail on non-empty %v file %q", fp.file.Family, fp.file.Name)
				snapshotTestAssertStagedFileRemoved(t, recv, fp.file.Family, fp.file.Name)
			}
			require.True(t, testedFamilies[SnapshotFamilyBlock], "must have tested SnapshotFamilyBlock")
			if f.id == snapFactoryQueueMem || f.id == snapFactoryQueuePeb {
				require.True(t, testedFamilies[SnapshotFamilyAux], "must have tested SnapshotFamilyAux")
			}

			recv.snap.AbortSnapshotInstall()
		})
	}
}

// TestSnapshotCorruptAuxFileRejectedDirectAndWire verifies that
// corrupting a SnapshotFamilyAux file is caught at FinalizeSnapshotFile (direct)
// and over MsgCatchupAuxChunkReq/Resp (wire) strictly before ResetFromSnapshot,
// deleting the corrupt file from staging and allowing clean retry.
func TestSnapshotCorruptAuxFileRejectedDirectAndWire(t *testing.T) {
	queueFactories := []snapMatrixFactory{}
	for _, f := range allSnapMatrixFactories {
		if f.id == snapFactoryQueueMem || f.id == snapFactoryQueuePeb {
			queueFactories = append(queueFactories, f)
		}
	}
	require.Len(t, queueFactories, 2)

	t.Run("DirectFinalizeAux", func(t *testing.T) {
		for idx, f := range queueFactories {
			t.Run(string(f.id), func(t *testing.T) {
				ctx := context.Background()
				clk := sim.NewSimClock(time.Unix(1_769_450_000, 0))
				seed := uint64(37500 + idx*100)

				sender := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
					shardID:        uint32(3750 + idx),
					seed:           seed,
					commitTracking: true,
					startFenced:    false,
				})
				defer sender.closeHandles()

				const numItems = 6
				for i := range numItems {
					require.NoError(t, sender.seedWrite(ctx, i))
				}
				require.NoError(t, sender.flushAndCheckpoint(ctx))
				snap := sender.captureSnapshot(t, ctx, 0)

				var auxFile snapFilePayload
				foundAux := false
				for _, fp := range snap.files {
					if fp.file.Family == SnapshotFamilyAux && len(fp.data) > 0 {
						auxFile = fp
						foundAux = true
						break
					}
				}
				require.True(t, foundAux, "expected at least one non-empty SnapshotFamilyAux file")

				recv := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
					shardID:        uint32(3750 + idx),
					seed:           seed + 50,
					commitTracking: true,
					startFenced:    true,
				})
				defer recv.closeHandles()

				require.NoError(t, recv.snap.WipeForInstall())
				corruptData := bytes.Clone(auxFile.data)
				corruptData[len(corruptData)/2] ^= 0x55
				require.NoError(t, recv.snap.WriteSnapshotChunk(SnapshotFamilyAux, auxFile.file.Name, 0, corruptData))
				err := recv.snap.FinalizeSnapshotFile(SnapshotFamilyAux, auxFile.file.Name, auxFile.file.Checksum)
				require.Error(t, err, "FinalizeSnapshotFile must reject corrupted Aux file")
				snapshotTestAssertStagedFileRemoved(t, recv, SnapshotFamilyAux, auxFile.file.Name)

				_, hasReset := recv.wal.ShardResetAnchor(recv.opts.shardID)
				require.False(t, hasReset)
				require.True(t, snapshotTestHasInstallMarker(t, recv))
				require.True(t, recv.needsCatchup())
				recv.snap.AbortSnapshotInstall()

				require.NoError(t, recv.installCapturedSnapshot(snap, 0))
				require.False(t, recv.needsCatchup())
				require.False(t, snapshotTestHasInstallMarker(t, recv))
				recv.store.Unfence(snap.term)
				recv.verifyCommittedPrefix(t, ctx, numItems)
			})
		}
	})

	t.Run("WireMsgCatchupAuxChunkResp", func(t *testing.T) {
		for idx, f := range queueFactories {
			t.Run(string(f.id), func(t *testing.T) {
				ctx := context.Background()
				clk := sys.NewRealClock()
				seed := uint64(37700 + idx*100)

				var corruptEnabled atomic.Bool
				corruptEnabled.Store(true)
				var corruptedAuxOnce atomic.Bool

				wrapFollower := func(base RPCTransport) RPCTransport {
					return &matrixInterceptTransport{
						base: base,
						onResp: func(reqID, respID uint8, payload []byte) (uint8, []byte, error) {
							if corruptEnabled.Load() && reqID == MsgCatchupAuxChunkReq && respID == MsgCatchupAuxChunkResp {
								chunk, err := DecodeCatchupChunkResp(payload)
								if err == nil && chunk.OK && len(chunk.Data) > 0 && corruptedAuxOnce.CompareAndSwap(false, true) {
									chunk.Data[len(chunk.Data)/2] ^= 0x20
									return respID, EncodeCatchupChunkResp(chunk), nil
								}
							}
							return respID, payload, nil
						},
					}
				}

				cl := newMatrixReplicaCluster(t, f, clk, seed, wrapFollower)
				const numItems = 4
				for i := range numItems {
					require.NoError(t, cl.primaryNode.write(ctx, i))
				}
				require.NoError(t, cl.primaryNode.flushAndCheckpoint(ctx))

				catchupErr := cl.followerRep.RunFullCatchup(ctx, cl.primaryAddr, sim.NewSimFS(sim.NewRand(seed+900)))
				require.True(t, corruptedAuxOnce.Load(), "interceptor must have corrupted a wire Aux chunk")
				require.Error(t, catchupErr, "wire Aux chunk bit-flip must fail catchup via manifest CRC32C")
				require.True(t, cl.followerNode.needsCatchup())
				require.True(t, snapshotTestHasInstallMarker(t, cl.followerNode))

				row, _ := cl.coord.Table().Shard(cl.shardID)
				require.False(t, slices.Contains(row.InSync, cl.followerID))

				corruptEnabled.Store(false)
				require.NoError(t, cl.followerRep.RunFullCatchup(ctx, cl.primaryAddr, sim.NewSimFS(sim.NewRand(seed+901))))
				require.False(t, cl.followerNode.needsCatchup())
				require.False(t, snapshotTestHasInstallMarker(t, cl.followerNode))
				cl.followerNode.verifyCommittedPrefix(t, ctx, numItems)
			})
		}
	})
}

type fakeReusableSnapshotStore struct{}

func (fakeReusableSnapshotStore) SnapshotInstanceID() uint64 { return 42 }
func (fakeReusableSnapshotStore) IsImmutableSnapshotFile(_ SnapshotFileFamily, name string) bool {
	return name == "000001.sst"
}
func (fakeReusableSnapshotStore) PruneSnapshotInstall(_ map[string]struct{}) error { return nil }

// catchupReuseCache.canSkip MUST verify family, name, size, AND checksum so a
// file with identical size but different checksum or different family is NEVER skipped.
func TestSnapshotCatchupReuseCacheChecksFamilySizeAndChecksum(t *testing.T) {
	cache := &catchupReuseCache{
		store:      fakeReusableSnapshotStore{},
		instanceID: 42,
		finalized:  make(map[catchupReuseKey]catchupReuseEntry),
	}

	orig := catchupFileTask{
		family:   SnapshotFamilyBlock,
		filename: "000001.sst",
		size:     4096,
		checksum: 0x11223344,
	}
	require.False(t, cache.canSkip(orig))

	cache.recordFinalized(orig)
	require.True(t, cache.canSkip(orig), "exact (family, name, size, checksum) match must allow reuse")

	// Same family/name/size, DIFFERENT checksum -> MUST NOT skip!
	diffCRC := orig
	diffCRC.checksum = 0x55667788
	require.False(t, cache.canSkip(diffCRC), "checksum mismatch must force re-download")

	// Same family/name/checksum, DIFFERENT size -> MUST NOT skip!
	diffSize := orig
	diffSize.size = 4097
	require.False(t, cache.canSkip(diffSize), "size mismatch must force re-download")

	// Same name/size/checksum, DIFFERENT family -> MUST NOT skip!
	diffFamily := orig
	diffFamily.family = SnapshotFamilyAux
	require.False(t, cache.canSkip(diffFamily), "family mismatch must force re-download")
}

// pinning a snapshot whose actualSnapLSN == 0 MUST still pin the WAL at LSN 1
// across KV (mem/pebble), Queue (mem/pebble), and Run so concurrent ReclaimWAL
// cannot drop LSN 1 while the snapshot is active.
func TestSnapshotActualSnapLSNZeroPinsWALAtLSN1(t *testing.T) {
	factories := []snapMatrixFactory{}
	for _, f := range allSnapMatrixFactories {
		switch f.id {
		case snapFactoryRun, snapFactoryKVMem, snapFactoryKVPebble, snapFactoryQueueMem, snapFactoryQueuePeb:
			factories = append(factories, f)
		}
	}
	require.Len(t, factories, 5)

	for idx, f := range factories {
		t.Run(string(f.id), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_769_500_000, 0))
			seed := uint64(38000 + idx*100)

			node := newSnapMatrixNode(t, f, clk, snapMatrixNodeOpts{
				shardID:        uint32(3800 + idx),
				seed:           seed,
				commitTracking: true,
				startFenced:    false,
			})
			defer node.closeHandles()

			// Pin snapshot at LSN 0 BEFORE any writes so actualSnapLSN == 0!
			_, actualSnapLSN, _, unpin, err := node.snap.PinSnapshotWithHandle(0)
			require.NoError(t, err)
			require.Zero(t, actualSnapLSN, "empty shard must pin at actualSnapLSN == 0")

			// Write records at LSN >= 1, flush/checkpoint, seal WAL segments, and reclaim.
			for i := range 10 {
				require.NoError(t, node.seedWrite(ctx, i))
			}
			require.NoError(t, node.flushAndCheckpoint(ctx))
			require.NoError(t, node.wal.SealActiveSegment())
			_, durableTip, _, _ := node.store.WALState()
			require.Greater(t, durableTip, uint64(1))

			_, err = snapshotTestReclaimWAL(t, node)
			require.NoError(t, err)

			// EffectiveSafeLSN MUST be clamped <= 1 while the snapLSN == 0 pin is held!
			safePinned, registered := node.walCoord.EffectiveSafeLSN(node.opts.shardID)
			require.True(t, registered)
			require.LessOrEqual(t, safePinned, uint64(1),
				"actualSnapLSN == 0 pin must clamp EffectiveSafeLSN <= 1 while held")

			var replayed []uint64
			require.NoError(t, node.wal.ReplayShardRange(node.opts.shardID, 1, durableTip, func(rec wal.Record) error {
				replayed = append(replayed, rec.LSN)
				return nil
			}))
			require.NotEmpty(t, replayed)
			require.Equal(t, uint64(1), replayed[0], "LSN 1 must be retained while actualSnapLSN == 0 pin is active")

			// Release pin -> ReclaimWAL advances past LSN 1!
			unpin()
			require.NoError(t, node.flushAndCheckpoint(ctx))
			require.NoError(t, node.wal.SealActiveSegment())
			_, err = snapshotTestReclaimWAL(t, node)
			require.NoError(t, err)

			safeAfterUnpin, registered := node.walCoord.EffectiveSafeLSN(node.opts.shardID)
			require.True(t, registered)
			require.Greater(t, safeAfterUnpin, uint64(1),
				"EffectiveSafeLSN must advance past 1 after releasing actualSnapLSN == 0 pin")
		})
	}
}

type pausingPinSnapshotStore struct {
	FileSnapshotStore
	entered    chan struct{}
	release    chan struct{}
	enterOnce  sync.Once
	unpinCalls atomic.Int32
}

func (p *pausingPinSnapshotStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	p.enterOnce.Do(func() {
		close(p.entered)
		<-p.release
	})
	pinID, actualLSN, files, unpin, err := p.FileSnapshotStore.PinSnapshotWithHandle(minSnapLSN)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	var once sync.Once
	wrappedUnpin := func() {
		once.Do(func() {
			p.unpinCalls.Add(1)
			unpin()
		})
	}
	return pinID, actualLSN, files, wrappedUnpin, nil
}

// when a catchup session is aborted (via HandleCatchupDone{Abort: true} or
// Replica.Stop) WHILE HandleCatchupStart is paused inside PinSnapshotWithHandle,
// HandleCatchupStart MUST invoke unpin() on return so neither the snapshot pin
// nor the WAL pin leaks.
func TestSnapshotAbortDuringPinReleasesSnapshotAndWALPin(t *testing.T) {
	for _, mode := range []string{"abort_via_CatchupDone", "abort_via_ReplicaStop"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clk := sys.NewRealClock()
			seed := uint64(39001)
			if mode == "abort_via_ReplicaStop" {
				seed = 39101
			}

			cl := newMatrixPrimaryCluster(t, snapMatrixFactory{id: snapFactoryKVPebble, shardKind: ShardKindKV, hasFile: true}, clk, seed)
			for i := range 4 {
				require.NoError(t, cl.primaryNode.write(ctx, i))
			}
			require.NoError(t, cl.primaryNode.flushAndCheckpoint(ctx))
			_, baseLSN, _, _ := cl.primaryNode.store.WALState()
			require.Greater(t, baseLSN, uint64(0))

			pausing := &pausingPinSnapshotStore{
				FileSnapshotStore: cl.primaryRep.snap,
				entered:           make(chan struct{}),
				release:           make(chan struct{}),
			}
			cl.primaryRep.snap = pausing

			row, _ := cl.coord.Table().Shard(cl.shardID)
			const sessionID uint64 = 888
			startRespCh := make(chan CatchupStartRespMsg, 1)
			go func() {
				startRespCh <- cl.primaryRep.HandleCatchupStart(ctx, CatchupStartReqMsg{
					ShardID:           cl.shardID,
					Epoch:             row.Epoch,
					Term:              row.Term,
					SessionID:         sessionID,
					FollowerID:        cl.followerID,
					FollowerAddr:      cl.followerAddr,
					NeedsFullSnapshot: true,
					SkipLiveStream:    true,
				})
			}()

			select {
			case <-pausing.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for HandleCatchupStart to enter PinSnapshotWithHandle")
			}

			if mode == "abort_via_CatchupDone" {
				doneResp := cl.primaryRep.HandleCatchupDone(CatchupDoneReqMsg{
					ShardID:    cl.shardID,
					SessionID:  sessionID,
					FollowerID: cl.followerID,
					Abort:      true,
				})
				require.True(t, doneResp.OK)
			} else {
				cl.primaryRep.Stop()
			}

			// Release PinSnapshotWithHandle so it creates and returns the pin after
			// the session was already marked aborted/closed.
			close(pausing.release)

			var startResp CatchupStartRespMsg
			select {
			case startResp = <-startRespCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for HandleCatchupStart to finish after abort")
			}
			require.False(t, startResp.OK, "aborted catchup start must not return OK")
			require.Equal(t, int32(1), pausing.unpinCalls.Load(),
				"unpin() MUST be called exactly once when session aborts during PinSnapshotWithHandle")
			require.Zero(t, cl.primaryRep.ActiveCatchupSessions())

			if mode == "abort_via_CatchupDone" {
				// Prove no WAL pin leaked: subsequent writes + ReclaimWAL must advance
				// EffectiveSafeLSN strictly past baseLSN+1!
				for i := 4; i < 12; i++ {
					require.NoError(t, cl.primaryNode.write(ctx, i))
				}
				require.NoError(t, cl.primaryNode.flushAndCheckpoint(ctx))
				require.NoError(t, cl.primaryNode.wal.SealActiveSegment())
				_, err := snapshotTestReclaimWAL(t, cl.primaryNode)
				require.NoError(t, err)

				safeAfterAbort, ok := cl.primaryNode.walCoord.EffectiveSafeLSN(cl.shardID)
				require.True(t, ok)
				require.Greater(t, safeAfterAbort, baseLSN+1,
					"WAL pin leaked after abort during PinSnapshotWithHandle (safe=%d base=%d)", safeAfterAbort, baseLSN)
			}
		})
	}
}

func TestIdemStalledSnapshotReleasesWALDespiteLiveAcks(t *testing.T) {
	clk := sim.NewSimClock(time.Time{})
	f := snapMatrixFactory{id: snapFactoryIdemPebble, shardKind: ShardKindIdem, hasFile: true}
	cl := newMatrixPrimaryCluster(t, f, clk, 61023)
	n, r := cl.primaryNode, cl.primaryRep
	ctx := t.Context()
	require.NoError(t, n.write(ctx, 0))
	cl.mt.Register(cl.followerAddr, func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID != MsgCatchupLiveBatch {
			return 0, nil, ErrPeerUnavailable
		}
		batch, err := DecodeCatchupLiveBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		clk.Advance(time.Millisecond)
		return MsgCatchupLiveAck, EncodeCatchupLiveAck(CatchupLiveAckMsg{
			OK: true, ShardID: batch.ShardID, SessionID: batch.SessionID, LastLSN: batch.Records[len(batch.Records)-1].LSN,
		}), nil
	})
	start := r.HandleCatchupStart(ctx, CatchupStartReqMsg{
		ShardID: cl.shardID, Term: r.CurrentTerm(), FollowerID: cl.followerID, FollowerAddr: cl.followerAddr, NeedsFullSnapshot: true,
	})
	require.True(t, start.OK, start.ErrMsg)
	require.NotEmpty(t, start.ColdBlocks)
	r.catchupMu.Lock()
	sess := r.catchupSessions[start.SessionID]
	r.catchupMu.Unlock()
	require.NotNil(t, sess)
	clk.Advance(defaultCatchupStallTimeout / 2)
	require.NoError(t, n.write(ctx, 1))
	require.Eventually(t, func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		return sess.lastLiveInterval > 0
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, n.flushAndCheckpoint(ctx))
	require.NoError(t, n.wal.SealActiveSegment())
	require.NoError(t, n.write(ctx, 2))
	_, err := snapshotTestReclaimWAL(t, n)
	require.NoError(t, err)
	blocker := n.wal.Stats().ReclaimBlockedBy
	require.Equal(t, "floor", blocker.Reason)
	require.Equal(t, cl.shardID, blocker.ShardID)
	require.Equal(t, start.SnapLSN+1, blocker.SafeLSN)
	clk.Advance(defaultCatchupStallTimeout / 2)
	require.Eventually(t, func() bool {
		return r.ActiveCatchupSessions() == 0 && n.idemSt.Runtime().MinActivePinLSN() == 0
	}, 5*time.Second, time.Millisecond)
	reclaimed, err := snapshotTestReclaimWAL(t, n)
	require.NoError(t, err)
	require.Positive(t, reclaimed)
	require.Empty(t, n.wal.Stats().ReclaimBlockedBy)
}
