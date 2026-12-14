package cluster

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestIdemAdversarialConcurrentSameKeyClaimCancelKeepsKeyGate proves the core
// Stage 4.1 per-key gate invariant under sim.SetPointHook:
//  1. When caller 1 cancels its ctx AFTER WAL stage before commit, the per-key
//     gate MUST remain held until the staged record is applied OR truncated.
//     A concurrent caller 2 on the same key must wait on the gate (never staging
//     a conflicting WAL record) and observe caller 1's committed runID once
//     LSN k commits.
//  2. If instead the shard fences and truncates LSN k after caller 1 cancels,
//     OnTruncate releases the per-key gate cleanly so caller 2 wakes with
//     ErrFenced and a subsequent claim after unfence cleanly creates run2.
func TestIdemAdversarialConcurrentSameKeyClaimCancelKeepsKeyGate(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("cancel_after_stage_then_commit", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_768_000_000, 0))
				walFS := sim.NewSimFS(sim.NewRand(4601))
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				coord := wal.NewNodeWALCoordinator(w, clk)
				defer func() { _ = coord.Close() }()

				s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, true, 64)
				defer func() { _ = s.Close() }()
				_, err = s.AppendTermBarrier(1)
				require.NoError(t, err)
				s.Unfence(1)

				var stagedCount atomic.Int32
				var stagedLSN atomic.Uint64
				hookEntered := make(chan struct{})
				allowHookReturn := make(chan struct{})
				s.SetReplicationHook(idemRecordHook(func(ctx context.Context, rec wal.Record) error {
					stagedCount.Add(1)
					stagedLSN.Store(rec.LSN)
					select {
					case <-hookEntered:
					default:
						close(hookEntered)
					}
					select {
					case <-allowHookReturn:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}))

				// Pause caller 1 at shard.finish.before_durability (after Stage + key
				// gate bind) to verify sim.SetPointHook determinism, then let it reach
				// ReplicationHook and cancel ctx1 BEFORE commit.
				atBeforeDur := make(chan struct{})
				releaseBeforeDur := make(chan struct{})
				adversarialPointHookMu.Lock()
				sim.SetPointHook(func(point string) {
					if point == "shard.finish.before_durability" {
						select {
						case <-atBeforeDur:
						default:
							close(atBeforeDur)
						}
						<-releaseBeforeDur
					}
				})
				defer func() {
					sim.SetPointHook(nil)
					adversarialPointHookMu.Unlock()
				}()

				run1 := idemTestRun(101)
				run2 := idemTestRun(102)

				ctx1, cancel1 := context.WithCancel(context.Background())
				c1Done := make(chan error, 1)
				go func() {
					_, _, cErr := s.Claim(ctx1, "acct", "hot-key", run1, time.Hour)
					c1Done <- cErr
				}()

				<-atBeforeDur
				close(releaseBeforeDur)
				<-hookEntered
				close(allowHookReturn)

				// Cancel caller 1 AFTER LSN 2 is staged and durable, BEFORE commit!
				cancel1()
				c1Err := <-c1Done
				require.Error(t, c1Err, "caller 1 canceled before commit must receive an error")
				require.Equal(t, uint64(2), stagedLSN.Load())
				require.Equal(t, int32(1), stagedCount.Load())

				// Caller 2 races on the same key while LSN 2 is still uncommitted.
				// The per-key gate MUST still be held; caller 2 MUST block and MUST NOT
				// stage a second conflicting WAL record.
				type claimRes struct {
					id  ulidBytes
					st  IdemClaimStatus
					err error
				}
				c2Done := make(chan claimRes, 1)
				go func() {
					id, st, cErr := s.Claim(context.Background(), "acct", "hot-key", run2, time.Hour)
					c2Done <- claimRes{id: ulidBytes(id), st: st, err: cErr}
				}()

				select {
				case res := <-c2Done:
					t.Fatalf("caller 2 must wait on per-key gate while LSN 2 is uncommitted, got status=%v err=%v", res.st, res.err)
				case <-time.After(40 * time.Millisecond):
				}
				require.Equal(t, int32(1), stagedCount.Load(), "caller 2 must not stage a second conflicting Claim while LSN 2 is pending")

				// Now LSN 2 commits. Caller 2 must wake up, observe caller 1's committed
				// run1 with IdemClaimExists, and never stage a second record.
				s.SetCommittedLSN(2)
				select {
				case res := <-c2Done:
					require.NoError(t, res.err)
					require.Equal(t, IdemClaimExists, res.st)
					require.Equal(t, ulidBytes(run1), res.id)
				case <-time.After(3 * time.Second):
					t.Fatal("caller 2 did not unblock after LSN 2 committed")
				}
				require.Equal(t, int32(1), stagedCount.Load(), "only caller 1's Claim should ever be staged in WAL")
			})

			t.Run("cancel_after_stage_then_fence_truncate_reclaim", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_768_000_000, 0))
				walFS := sim.NewSimFS(sim.NewRand(4602))
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				coord := wal.NewNodeWALCoordinator(w, clk)
				defer func() { _ = coord.Close() }()

				s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, true, 64)
				defer func() { _ = s.Close() }()
				barrierLSN, err := s.AppendTermBarrier(1)
				require.NoError(t, err)
				require.NoError(t, s.FlushWAL())
				_, _, _, barrierHash := s.WALState()
				s.SetCommittedLSN(barrierLSN)
				require.NoError(t, s.FlushPendingReplicated())
				s.Unfence(1)

				stagedCh := make(chan struct{})
				s.SetReplicationHook(idemRecordHook(func(ctx context.Context, _ wal.Record) error {
					select {
					case <-stagedCh:
					default:
						close(stagedCh)
					}
					<-ctx.Done()
					return ctx.Err()
				}))

				run1 := idemTestRun(201)
				run2 := idemTestRun(202)
				ctx1, cancel1 := context.WithCancel(context.Background())
				c1Done := make(chan error, 1)
				go func() {
					_, _, cErr := s.Claim(ctx1, "acct", "trunc-key", run1, time.Hour)
					c1Done <- cErr
				}()
				<-stagedCh
				cancel1()
				require.Error(t, <-c1Done)

				// Caller 2 blocks on the still-held per-key gate for uncommitted LSN 2.
				c2Done := make(chan error, 1)
				go func() {
					_, _, cErr := s.Claim(context.Background(), "acct", "trunc-key", run2, time.Hour)
					c2Done <- cErr
				}()
				select {
				case err := <-c2Done:
					t.Fatalf("caller 2 must wait on per-key gate before fence/truncate, got %v", err)
				case <-time.After(30 * time.Millisecond):
				}

				// Fence + truncate uncommitted LSN 2 -> caller 2 wakes with ErrFenced
				// and OnTruncate cleanly releases the per-key gate.
				_, _, _, err = s.Fence()
				require.NoError(t, err)
				select {
				case err := <-c2Done:
					require.ErrorIs(t, err, engine.ErrFenced)
				case <-time.After(3 * time.Second):
					t.Fatal("caller 2 did not wake on Fence")
				}
				require.NoError(t, s.TruncateWAL(1, barrierLSN, barrierHash))
				require.NoError(t, s.RebuildFromWAL(barrierLSN))

				// Unfence in term 2 with a committing hook and claim run2: must succeed
				// cleanly with IdemClaimCreated (no leaked key gate).
				s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
					s.SetCommittedLSN(rec.LSN)
					return nil
				}))
				_, err = s.AppendTermBarrier(2)
				require.NoError(t, err)
				s.Unfence(2)

				gotID, st, err := s.Claim(context.Background(), "acct", "trunc-key", run2, time.Hour)
				require.NoError(t, err)
				require.Equal(t, IdemClaimCreated, st)
				require.Equal(t, run2, gotID)
			})
		})
	}
}

type ulidBytes [16]byte

// TestIdemAdversarialTombstoneNeverExtendsExpiryAndRejectsWrongOwner proves
// Stage 4.6 tombstone invariants across both in-memory and Pebble backends:
//   - Wrong owner TombstoneWithRunID is a pure no-op (stages 0 WAL records,
//     preserves active claim and original expiry).
//   - Matching owner TombstoneWithRunID NEVER extends an existing entry's
//     expiry, even when origExpiresAtMS is far in the future.
//   - Matching owner TombstoneWithRunID may shorten expiry, and a redundant
//     tombstone with >= current expiry is a pure no-op (stages 0 WAL records).
func TestIdemAdversarialTombstoneNeverExtendsExpiryAndRejectsWrongOwner(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_768_100_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4611))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, false, false, 64)
			defer func() { _ = s.Close() }()

			owner := idemTestRun(301)
			wrongOwner := idemTestRun(302)
			reclaimRun := idemTestRun(303)

			// 1. Create active claim with 1h TTL.
			got, st, err := s.Claim(ctx, "acct", "k-tomb", owner, time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.Equal(t, owner, got)
			_, lsnAfterClaim, _, _ := s.WALState()

			// 2. Wrong owner tombstone must be rejected as a pure no-op (0 WAL records).
			err = s.TombstoneWithRunID(ctx, "acct", "k-tomb", wrongOwner, clk.NowMS()+(24*time.Hour).Milliseconds())
			require.NoError(t, err)
			_, lsnAfterWrong, _, _ := s.WALState()
			require.Equal(t, lsnAfterClaim, lsnAfterWrong, "wrong-owner tombstone must not stage a WAL record")
			got, st, err = s.LookupContext(ctx, "acct", "k-tomb")
			require.NoError(t, err)
			require.Equal(t, IdemClaimExists, st)
			require.Equal(t, owner, got)

			// 3. Zero runID must return ErrInvalidArg without staging.
			err = s.TombstoneWithRunID(ctx, "acct", "k-tomb", [16]byte{}, clk.NowMS()+time.Hour.Milliseconds())
			require.ErrorIs(t, err, statestore.ErrInvalidArg)
			_, lsnAfterZero, _, _ := s.WALState()
			require.Equal(t, lsnAfterClaim, lsnAfterZero)

			// 4. Right owner tombstone requesting +10h MUST NOT extend expiry past +1h.
			err = s.TombstoneWithRunID(ctx, "acct", "k-tomb", owner, clk.NowMS()+(10*time.Hour).Milliseconds())
			require.NoError(t, err)
			_, lsnAfterTomb, _, _ := s.WALState()
			require.Equal(t, lsnAfterClaim+1, lsnAfterTomb)

			// Redundant tombstone requesting +5h (>= existing +1h) must be a no-op.
			err = s.TombstoneWithRunID(ctx, "acct", "k-tomb", owner, clk.NowMS()+(5*time.Hour).Milliseconds())
			require.NoError(t, err)
			_, lsnAfterDup, _, _ := s.WALState()
			require.Equal(t, lsnAfterTomb, lsnAfterDup, "redundant tombstone must not stage a WAL record")

			// Before +1h, key is tombstoned with owner.
			clk.Advance(59 * time.Minute)
			got, st, err = s.LookupContext(ctx, "acct", "k-tomb")
			require.NoError(t, err)
			require.Equal(t, IdemClaimTombstone, st)
			require.Equal(t, owner, got)

			// At +1h+1s, tombstone MUST be expired (proving expiry was NOT extended to +10h).
			clk.Advance(61 * time.Second)
			_, st, err = s.LookupContext(ctx, "acct", "k-tomb")
			require.NoError(t, err)
			require.Equal(t, IdemClaimNotFound, st, "tombstone must expire at original 1h TTL, never extended to 10h")

			// Key is cleanly claimable again by a new run.
			got, st, err = s.Claim(ctx, "acct", "k-tomb", reclaimRun, time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.Equal(t, reclaimRun, got)

			// 5. Right owner tombstone MAY shorten expiry (from +1h down to +10m).
			err = s.TombstoneWithRunID(ctx, "acct", "k-tomb", reclaimRun, clk.NowMS()+(10*time.Minute).Milliseconds())
			require.NoError(t, err)
			clk.Advance(11 * time.Minute)
			_, st, err = s.LookupContext(ctx, "acct", "k-tomb")
			require.NoError(t, err)
			require.Equal(t, IdemClaimNotFound, st, "shortened tombstone expiry must be honored")
		})
	}
}

// TestIdemAdversarialTruncateLSNReuseNeverDeliversStaleOutcome proves that when
// LSN k is staged with RecordID{Term: 1, LSN: k, StageGen: g1}, truncated, and
// reused by a new Claim at RecordID{Term: 2, LSN: k, StageGen: g2}, the old
// RecordID NEVER receives the new record's outcome and caller 2 receives its
// own exact outcome.
func TestIdemAdversarialTruncateLSNReuseNeverDeliversStaleOutcome(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_768_200_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4621))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, true, 64)
			defer func() { _ = s.Close() }()
			barrierLSN, err := s.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, s.FlushWAL())
			_, _, _, barrierHash := s.WALState()
			s.SetCommittedLSN(barrierLSN)
			require.NoError(t, s.FlushPendingReplicated())
			s.Unfence(1)

			// Stage record 1 at (Term=1, LSN=2, StageGen=gen1) and hold before commit.
			gen1 := s.rt.StageGen()
			staged1 := make(chan wal.Record, 1)
			s.SetReplicationHook(idemRecordHook(func(ctx context.Context, rec wal.Record) error {
				staged1 <- rec
				<-ctx.Done()
				return ctx.Err()
			}))

			run1 := idemTestRun(401)
			run2 := idemTestRun(402)
			ctx1, cancel1 := context.WithCancel(context.Background())
			c1Done := make(chan error, 1)
			go func() {
				_, _, cErr := s.Claim(ctx1, "acct", "reuse-k", run1, time.Hour)
				c1Done <- cErr
			}()
			rec1 := <-staged1
			require.Equal(t, uint64(1), rec1.Term)
			require.Equal(t, uint64(2), rec1.LSN)
			oldID := shard.RecordID{Term: rec1.Term, LSN: rec1.LSN, StageGen: gen1}

			cancel1()
			require.Error(t, <-c1Done)

			// Fence and truncate back to barrierLSN (LSN 1), advancing StageGen.
			_, _, _, err = s.Fence()
			require.NoError(t, err)
			require.NoError(t, s.TruncateWAL(1, barrierLSN, barrierHash))
			require.NoError(t, s.RebuildFromWAL(barrierLSN))
			gen2 := s.rt.StageGen()
			require.Greater(t, gen2, gen1, "Truncate must advance StageGen")

			// Unfence in Term 2 WITHOUT appending a barrier so LSN 2 is directly reused!
			var reusedRec wal.Record
			s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				reusedRec = rec
				s.SetCommittedLSN(rec.LSN)
				return nil
			}))
			s.Unfence(2)

			gotID, st, err := s.Claim(context.Background(), "acct", "reuse-k", run2, time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.Equal(t, run2, gotID)
			require.Equal(t, uint64(2), reusedRec.Term)
			require.Equal(t, uint64(2), reusedRec.LSN, "expected LSN 2 to be reused after truncate")

			// Stale RecordID from Term 1 / StageGen gen1 MUST NOT receive any outcome.
			val, outErr, delivered := s.engAdapter.staging.TakeOutcome(oldID)
			require.False(t, delivered, "stale RecordID %s must never receive outcome for reused LSN %d (got val=%v err=%v)", oldID, reusedRec.LSN, val, outErr)
		})
	}
}

// TestIdemAdversarialWipeForInstallFastFailsReadsAndClaims proves that while
// WipeForInstall is paused mid-disk-wipe, concurrent LookupContext and Claim
// calls fail immediately with a transient ErrFenced without waiting for the
// wipe to finish (across both in-memory and Pebble backends).
func TestIdemAdversarialWipeForInstallFastFailsReadsAndClaims(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_768_300_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4631))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			rawSnapFS := sim.NewSimFS(sim.NewRand(4632))
			snapHook := newMatrixHookFS(rawSnapFS)
			pebMem := vfs.NewCrashableMem()
			pebHook := newMatrixHookVFS(pebMem)

			cfg := IdemStoreConfig{
				ShardID:    idemTestShard,
				Clock:      clk,
				WALCoord:   coord,
				DefaultTTL: 24 * time.Hour,
			}
			if mode.pebble {
				cfg.PebbleDir = "adv-wipe-peb"
				cfg.PebbleFS = pebHook
			} else {
				cfg.SnapFS = snapHook
			}
			s, err := NewIdemStore(cfg)
			require.NoError(t, err)
			defer func() { _ = s.Close() }()

			_, st, err := s.Claim(ctx, "acct", "k-live", idemTestRun(501), time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.NoError(t, s.ReclaimWAL())

			wipeEntered := make(chan struct{})
			releaseWipe := make(chan struct{})
			var once sync.Once
			pauseWipe := func() {
				once.Do(func() {
					close(wipeEntered)
					<-releaseWipe
				})
			}

			var sawMarker atomic.Bool
			if mode.pebble {
				pebHook.setHooks(matrixVFSHooks{
					onCreate: func(name string) error {
						if isInstallMarkerName(name) {
							sawMarker.Store(true)
						}
						return nil
					},
					onRemoveAll: func(_ string) error {
						if sawMarker.Load() {
							pauseWipe()
						}
						return nil
					},
				})
			} else {
				snapHook.setHooks(matrixSimFSHooks{
					onOpen: func(name string) error {
						if isInstallMarkerName(name) {
							sawMarker.Store(true)
						}
						return nil
					},
					onSyncDir: func() error {
						if sawMarker.Load() {
							pauseWipe()
						}
						return nil
					},
				})
			}

			fss := s.FileSnapshotStore()
			require.NotNil(t, fss)
			wipeDone := make(chan error, 1)
			go func() {
				wipeDone <- fss.WipeForInstall()
			}()

			select {
			case <-wipeEntered:
			case wErr := <-wipeDone:
				t.Fatalf("WipeForInstall exited before pause hook: %v", wErr)
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for WipeForInstall to enter disk wipe")
			}

			// Concurrent LookupContext and Claim MUST fast-fail immediately without
			// blocking on releaseWipe!
			lookupDone := make(chan error, 1)
			go func() {
				_, _, lErr := s.LookupContext(ctx, "acct", "k-live")
				lookupDone <- lErr
			}()
			claimDone := make(chan error, 1)
			go func() {
				_, _, cErr := s.Claim(ctx, "acct", "k-new", idemTestRun(502), time.Hour)
				claimDone <- cErr
			}()

			select {
			case lErr := <-lookupDone:
				require.ErrorIs(t, lErr, engine.ErrFenced, "LookupContext during WipeForInstall must fast-fail with ErrFenced")
			case <-time.After(100 * time.Millisecond):
				close(releaseWipe)
				t.Fatal("LookupContext blocked waiting on WipeForInstall instead of fast-failing")
			}
			select {
			case cErr := <-claimDone:
				require.ErrorIs(t, cErr, engine.ErrFenced, "Claim during WipeForInstall must fast-fail with ErrFenced")
			case <-time.After(100 * time.Millisecond):
				close(releaseWipe)
				t.Fatal("Claim blocked waiting on WipeForInstall instead of fast-failing")
			}

			close(releaseWipe)
			select {
			case wErr := <-wipeDone:
				require.NoError(t, wErr)
			case <-time.After(3 * time.Second):
				t.Fatal("WipeForInstall did not finish after release")
			}
		})
	}
}

// advFaultPebbleVFS injects deterministic syscall.EIO faults on SST reads or
// SST/MANIFEST writes for Pebble adversarial tests.
type advFaultPebbleVFS struct {
	vfs.FS
	readErr  atomic.Pointer[error]
	writeErr atomic.Pointer[error]
	readHits atomic.Int64
	wrHits   atomic.Int64
}

func (f *advFaultPebbleVFS) setReadErr(err error) {
	if err == nil {
		f.readErr.Store(nil)
		return
	}
	f.readErr.Store(&err)
}

func (f *advFaultPebbleVFS) setWriteErr(err error) {
	if err == nil {
		f.writeErr.Store(nil)
		return
	}
	f.writeErr.Store(&err)
}

func (f *advFaultPebbleVFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	if ep := f.readErr.Load(); ep != nil && strings.HasSuffix(name, ".sst") {
		f.readHits.Add(1)
		return nil, *ep
	}
	file, err := f.FS.Open(name, opts...)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(name, ".sst") {
		return &advFaultVFSFile{File: file, parent: f}, nil
	}
	return file, nil
}

func (f *advFaultPebbleVFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if ep := f.writeErr.Load(); ep != nil && strings.HasSuffix(name, ".sst") {
		f.wrHits.Add(1)
		return nil, *ep
	}
	return f.FS.Create(name, category)
}

type advFaultVFSFile struct {
	vfs.File
	parent *advFaultPebbleVFS
}

func (f *advFaultVFSFile) ReadAt(p []byte, off int64) (int, error) {
	if ep := f.parent.readErr.Load(); ep != nil {
		f.parent.readHits.Add(1)
		return 0, *ep
	}
	return f.File.ReadAt(p, off)
}

func installPebbleSnapshotBetween(t *testing.T, src, dst *IdemStore) {
	t.Helper()
	ctx := context.Background()
	srcTerm, srcDur, _, srcHash := src.WALState()
	srcFSS := src.FileSnapshotStore()
	dstFSS := dst.FileSnapshotStore()
	require.NotNil(t, srcFSS)
	require.NotNil(t, dstFSS)
	require.NoError(t, srcFSS.FlushForSnapshot(ctx, srcDur, 0))
	pinID, actualLSN, files, unpin, err := srcFSS.PinSnapshotWithHandle(srcDur)
	require.NoError(t, err)
	defer unpin()

	require.NoError(t, dstFSS.WipeForInstall())
	buf := make([]byte, 64<<10)
	for _, sf := range files {
		for off := int64(0); off < sf.Size; {
			n, rErr := srcFSS.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("read chunk %s: %v", sf.Name, rErr)
			}
			if n > 0 {
				require.NoError(t, dstFSS.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, dstFSS.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
	}
	require.NoError(t, dstFSS.ResetFromSnapshot(srcTerm, actualLSN, srcHash))
}

// TestIdemAdversarialFatalPebbleLatchAndInstallClear proves Stage 4.6 fatal
// health-latch invariants:
//  1. Fatal Pebble read or checkpoint error latches UnhealthyError() and stops
//     apply, checkpoint, and reclaim permanently — ReclaimWAL NEVER clears it.
//  2. Only a completed snapshot install clears a shard-local Pebble health latch.
//  3. A shared-WAL halt is NEVER cleared even if snapshot install is attempted.
func TestIdemAdversarialFatalPebbleLatchAndInstallClear(t *testing.T) {
	t.Run("fatal_read_latches_stops_progress_clears_only_on_install", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_768_400_000, 0))

		// Healthy sender for snapshot recovery.
		srcWALFS := sim.NewSimFS(sim.NewRand(4640))
		srcW, err := wal.Open(srcWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		srcCoord := wal.NewNodeWALCoordinator(srcW, clk)
		defer func() { _ = srcCoord.Close() }()
		src, err := NewIdemStore(IdemStoreConfig{
			ShardID:    idemTestShard,
			Clock:      clk,
			WALCoord:   srcCoord,
			PebbleDir:  "src-peb",
			PebbleFS:   vfs.NewCrashableMem(),
			DefaultTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = src.Close() }()
		_, err = src.AppendTermBarrier(1)
		require.NoError(t, err)
		srcRun := idemTestRun(601)
		_, st, err := src.Claim(ctx, "acct", "k-src", srcRun, time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		require.NoError(t, src.ReclaimWAL())

		// Victim store with faultable Pebble VFS and tiny cache so SST reads hit VFS.
		walFS := sim.NewSimFS(sim.NewRand(4641))
		pebMem := vfs.NewCrashableMem()
		pebVFS := &advFaultPebbleVFS{FS: pebMem}
		const pebDir = "victim-read-peb"

		openVictim := func() (*IdemStore, *wal.NodeWALCoordinator) {
			w, wErr := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, wErr)
			c := wal.NewNodeWALCoordinator(w, clk)
			stStore, sErr := NewIdemStore(IdemStoreConfig{
				ShardID:          idemTestShard,
				Clock:            clk,
				WALCoord:         c,
				PebbleDir:        pebDir,
				PebbleFS:         pebVFS,
				PebbleCacheBytes: 4 << 10,
				DefaultTTL:       24 * time.Hour,
			})
			require.NoError(t, sErr)
			return stStore, c
		}

		v, vCoord := openVictim()
		_, err = v.AppendTermBarrier(1)
		require.NoError(t, err)
		_, _, err = v.Claim(ctx, "acct", "k-disk", idemTestRun(602), time.Hour)
		require.NoError(t, err)
		require.NoError(t, v.ReclaimWAL())
		require.NoError(t, v.Close())
		require.NoError(t, vCoord.Close())

		// Reopen with cold block cache and inject fatal syscall.EIO on SST reads.
		v, vCoord = openVictim()
		defer func() {
			_ = v.Close()
			_ = vCoord.Close()
		}()
		pebVFS.setReadErr(syscall.EIO)
		_, _, readErr := v.LookupContext(ctx, "acct", "k-disk")
		require.ErrorIs(t, readErr, syscall.EIO)
		require.ErrorIs(t, v.UnhealthyError(), syscall.EIO, "fatal Pebble read must latch UnhealthyError")

		// Clear the transient VFS fault; latch MUST persist and block all progress!
		pebVFS.setReadErr(nil)
		beforeApplied := v.AppliedLSN()
		beforeSafe, _ := vCoord.EffectiveSafeLSN(idemTestShard)

		_, _, claimErr := v.Claim(ctx, "acct", "k-after-fatal", idemTestRun(603), time.Hour)
		require.ErrorIs(t, claimErr, syscall.EIO)
		require.ErrorIs(t, v.ReclaimWAL(), syscall.EIO, "ReclaimWAL must fail and NEVER clear UnhealthyError")
		require.ErrorIs(t, v.PersistCommitted(), syscall.EIO)
		require.ErrorIs(t, v.UnhealthyError(), syscall.EIO, "ReclaimWAL must NEVER clear UnhealthyError")
		require.Equal(t, beforeApplied, v.AppliedLSN(), "AppliedLSN must not advance while unhealthy")
		afterSafe, _ := vCoord.EffectiveSafeLSN(idemTestShard)
		require.Equal(t, beforeSafe, afterSafe, "WAL safe floor must not advance while unhealthy")

		// Completed snapshot install clears the shard-local fatal latch.
		installPebbleSnapshotBetween(t, src, v)
		require.NoError(t, v.UnhealthyError(), "completed snapshot install must clear shard-local UnhealthyError")
		v.Unfence(1)

		gotID, gotSt, err := v.LookupContext(ctx, "acct", "k-src")
		require.NoError(t, err)
		require.Equal(t, IdemClaimExists, gotSt)
		require.Equal(t, srcRun, gotID)
		_, gotSt, err = v.Claim(ctx, "acct", "k-recovered", idemTestRun(604), time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, gotSt)
	})

	t.Run("fatal_checkpoint_flush_latches_and_does_not_retry", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_768_410_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(4642))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		pebVFS := &advFaultPebbleVFS{FS: vfs.NewCrashableMem()}
		s, err := NewIdemStore(IdemStoreConfig{
			ShardID:               idemTestShard,
			Clock:                 clk,
			WALCoord:              coord,
			PebbleDir:             "victim-flush-peb",
			PebbleFS:              pebVFS,
			PebbleOverlayMaxItems: 1000,
			DefaultTTL:            24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = s.Close() }()
		_, err = s.AppendTermBarrier(1)
		require.NoError(t, err)
		_, _, err = s.Claim(ctx, "acct", "k1", idemTestRun(611), time.Hour)
		require.NoError(t, err)

		// One-shot SST write fault triggers Pebble EventListener BackgroundError/FlushEnd.
		pebVFS.setWriteErr(syscall.EIO)
		go func() {
			for pebVFS.wrHits.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			pebVFS.setWriteErr(nil)
		}()
		reclaimErr := s.ReclaimWAL()
		require.ErrorIs(t, reclaimErr, syscall.EIO)
		require.ErrorIs(t, s.UnhealthyError(), syscall.EIO)

		// Post-fatal ReclaimWAL must short-circuit without touching Pebble VFS again.
		hitsAfterFirst := pebVFS.wrHits.Load()
		pebVFS.setWriteErr(syscall.EIO)
		require.ErrorIs(t, s.ReclaimWAL(), syscall.EIO)
		require.Equal(t, hitsAfterFirst, pebVFS.wrHits.Load(), "post-fatal ReclaimWAL must not retry Pebble I/O")
		pebVFS.setWriteErr(nil)
	})

	t.Run("shared_wal_halt_never_cleared_by_snapshot_install", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_768_420_000, 0))

		// Healthy sender for snapshot source.
		srcWALFS := sim.NewSimFS(sim.NewRand(4643))
		srcW, err := wal.Open(srcWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		srcCoord := wal.NewNodeWALCoordinator(srcW, clk)
		defer func() { _ = srcCoord.Close() }()
		src, err := NewIdemStore(IdemStoreConfig{
			ShardID:    idemTestShard,
			Clock:      clk,
			WALCoord:   srcCoord,
			PebbleDir:  "src-walhalt-peb",
			PebbleFS:   vfs.NewCrashableMem(),
			DefaultTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = src.Close() }()
		_, err = src.AppendTermBarrier(1)
		require.NoError(t, err)
		_, _, err = src.Claim(ctx, "acct", "k-src", idemTestRun(621), time.Hour)
		require.NoError(t, err)
		require.NoError(t, src.ReclaimWAL())

		// Victim with faultable WAL FS.
		walFS := sim.NewSimFS(sim.NewRand(4644))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()
		v, err := NewIdemStore(IdemStoreConfig{
			ShardID:    idemTestShard,
			Clock:      clk,
			WALCoord:   coord,
			PebbleDir:  "victim-walhalt-peb",
			PebbleFS:   vfs.NewCrashableMem(),
			DefaultTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = v.Close() }()

		// Permanently halt the shared WAL with a durability I/O error.
		walFS.InjectWriteError(syscall.EIO, 1)
		_, _, claimErr := v.Claim(ctx, "acct", "k-halt", idemTestRun(622), time.Hour)
		require.Error(t, claimErr)
		require.NotNil(t, v.UnhealthyError(), "WAL halt must surface via UnhealthyError")

		// Attempt snapshot install: ResetFromSnapshot must fail on halted WAL and
		// UnhealthyError MUST remain latched (never clearing a shared-WAL halt!).
		srcTerm, srcDur, _, srcHash := src.WALState()
		srcFSS := src.FileSnapshotStore()
		dstFSS := v.FileSnapshotStore()
		require.NoError(t, srcFSS.FlushForSnapshot(ctx, srcDur, 0))
		pinID, actualLSN, files, unpin, err := srcFSS.PinSnapshotWithHandle(srcDur)
		require.NoError(t, err)
		defer unpin()

		require.NoError(t, dstFSS.WipeForInstall())
		buf := make([]byte, 64<<10)
		for _, sf := range files {
			for off := int64(0); off < sf.Size; {
				n, rErr := srcFSS.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					t.Fatalf("read chunk %s: %v", sf.Name, rErr)
				}
				if n > 0 {
					require.NoError(t, dstFSS.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, dstFSS.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
		}
		resetErr := dstFSS.ResetFromSnapshot(srcTerm, actualLSN, srcHash)
		require.ErrorIs(t, resetErr, wal.ErrWALHalted, "snapshot install must fail against halted shared WAL")
		require.NotNil(t, v.UnhealthyError(), "shared-WAL halt must NEVER be cleared by snapshot install")
	})
}

// BenchmarkIdemClaimSingleKeyContention measures claim throughput, allocations,
// and WAL bytes per claim under single-key contention (Stage 4.5).
func BenchmarkIdemClaimSingleKeyContention(b *testing.B) {
	for _, mode := range []struct {
		name   string
		pebble bool
	}{
		{name: "mem", pebble: false},
		{name: "pebble", pebble: true},
	} {
		b.Run(mode.name, func(b *testing.B) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_768_500_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4651))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				b.Fatalf("open wal: %v", err)
			}
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			cfg := IdemStoreConfig{
				ShardID:    idemTestShard,
				Clock:      clk,
				WALCoord:   coord,
				DefaultTTL: 24 * time.Hour,
			}
			if mode.pebble {
				cfg.PebbleDir = filepath.Join(b.TempDir(), "bench-single-key")
			}
			s, err := NewIdemStore(cfg)
			if err != nil {
				b.Fatalf("open idem store: %v", err)
			}
			defer func() { _ = s.Close() }()

			// Seed the hot contended key once.
			hotRun := idemTestRun(1)
			if _, st, err := s.Claim(ctx, "acct", "hot-contended-key", hotRun, 24*time.Hour); err != nil || st != IdemClaimCreated {
				b.Fatalf("seed hot claim: st=%v err=%v", st, err)
			}

			walBytesBefore := totalDirBytes(walFS)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 2
				for pb.Next() {
					got, st, cErr := s.Claim(ctx, "acct", "hot-contended-key", idemTestRun(i), 24*time.Hour)
					if cErr != nil {
						b.Errorf("Claim: %v", cErr)
						return
					}
					if st != IdemClaimExists || got != hotRun {
						b.Errorf("unexpected Claim result: st=%v got=%s want=%s", st, got, hotRun)
						return
					}
					i++
				}
			})
			b.StopTimer()
			walDelta := totalDirBytes(walFS) - walBytesBefore
			b.ReportMetric(float64(walDelta)/float64(max(b.N, 1)), "wal-bytes/op")
		})
	}
}

func totalDirBytes(fs sys.FileStore) int64 {
	names, err := fs.List()
	if err != nil {
		return 0
	}
	var total int64
	for _, name := range names {
		f, err := fs.Open(name)
		if err != nil {
			continue
		}
		if sz, err := f.Size(); err == nil {
			total += sz
		}
		_ = f.Close()
	}
	return total
}

// BenchmarkIdemClaimDistinctKeys measures unique-key claim allocations and WAL
// bytes per claim across mem and pebble backends (Stage 4.5).
func BenchmarkIdemClaimDistinctKeys(b *testing.B) {
	for _, mode := range []struct {
		name   string
		pebble bool
	}{
		{name: "mem", pebble: false},
		{name: "pebble", pebble: true},
	} {
		b.Run(mode.name, func(b *testing.B) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_768_600_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4651))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			if err != nil {
				b.Fatalf("open wal: %v", err)
			}
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			cfg := IdemStoreConfig{
				ShardID:               idemTestShard,
				Clock:                 clk,
				WALCoord:              coord,
				DefaultTTL:            24 * time.Hour,
				PebbleOverlayMaxItems: 100_000,
			}
			if mode.pebble {
				cfg.PebbleDir = filepath.Join(b.TempDir(), "bench-distinct-keys")
			}
			s, err := NewIdemStore(cfg)
			if err != nil {
				b.Fatalf("open idem store: %v", err)
			}
			defer func() { _ = s.Close() }()

			keys := make([]string, b.N)
			for i := range b.N {
				keys[i] = fmt.Sprintf("k-%09d", i)
			}

			walBytesBefore := totalDirBytes(walFS)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				if _, st, cErr := s.Claim(ctx, "acct", keys[i], idemTestRun(i+1), 24*time.Hour); cErr != nil || st != IdemClaimCreated {
					b.Fatalf("Claim(%d): st=%v err=%v", i, st, cErr)
				}
			}
			b.StopTimer()
			walDelta := totalDirBytes(walFS) - walBytesBefore
			b.ReportMetric(float64(walDelta)/float64(max(b.N, 1)), "wal-bytes/op")
		})
	}
}

// TestIdemAdversarialStandaloneCancelNeverDeadlocksKeyGate proves 4-P0 #1:
// in standalone (CommitTracking == false) mode, canceling caller 1's context
// after local WAL Stage (before Finish commits) MUST still advance CommittedLSN
// and apply the durable record so caller 2 on the same key wakes cleanly and
// observes caller 1's claim instead of deadlocking forever on the per-key gate.
func TestIdemAdversarialStandaloneCancelNeverDeadlocksKeyGate(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_768_700_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4701))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, false, false, 64)
			defer func() { _ = s.Close() }()

			atBeforeDur := make(chan struct{})
			releaseBeforeDur := make(chan struct{})
			adversarialPointHookMu.Lock()
			sim.SetPointHook(func(point string) {
				if point == "shard.finish.before_durability" {
					select {
					case <-atBeforeDur:
					default:
						close(atBeforeDur)
					}
					<-releaseBeforeDur
				}
			})
			defer func() {
				sim.SetPointHook(nil)
				adversarialPointHookMu.Unlock()
			}()

			run1 := idemTestRun(701)
			run2 := idemTestRun(702)
			ctx1, cancel1 := context.WithCancel(context.Background())
			c1Done := make(chan error, 1)
			go func() {
				_, _, cErr := s.Claim(ctx1, "acct", "standalone-k", run1, time.Hour)
				c1Done <- cErr
			}()

			<-atBeforeDur
			cancel1()
			close(releaseBeforeDur)

			c1Err := <-c1Done
			require.ErrorIs(t, c1Err, engine.ErrMutationOutcomeUnknown)
			require.ErrorIs(t, c1Err, context.Canceled)
			require.GreaterOrEqual(t, s.CommittedLSN(), uint64(1), "standalone canceled write must advance CommittedLSN once durable")

			type claimRes struct {
				id  ulidBytes
				st  IdemClaimStatus
				err error
			}
			c2Done := make(chan claimRes, 1)
			ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
			defer cancel2()
			go func() {
				id, st, cErr := s.Claim(ctx2, "acct", "standalone-k", run2, time.Hour)
				c2Done <- claimRes{id: ulidBytes(id), st: st, err: cErr}
			}()

			select {
			case res := <-c2Done:
				require.NoError(t, res.err, "caller 2 must not deadlock on per-key gate after standalone cancel")
				require.Equal(t, IdemClaimExists, res.st)
				require.Equal(t, ulidBytes(run1), res.id)
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("caller 2 deadlocked on per-key gate after standalone cancel")
			}
		})
	}
}

// TestIdemAdversarialFatalHealthWakesParkedKeyGateWaiter proves 4-P0 #3:
// when caller 2 is parked in acquirePrimaryKeyGate waiting for caller 1's
// staged mutation and a fatal storage error latches on the shard, caller 2
// MUST wake immediately via HealthCh() and return the fatal error.
func TestIdemAdversarialFatalHealthWakesParkedKeyGateWaiter(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("bound_lsn_waiter", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_768_710_000, 0))
				walFS := sim.NewSimFS(sim.NewRand(4702))
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				coord := wal.NewNodeWALCoordinator(w, clk)
				defer func() { _ = coord.Close() }()

				s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, true, 64)
				defer func() { _ = s.Close() }()
				_, err = s.AppendTermBarrier(1)
				require.NoError(t, err)
				s.Unfence(1)

				hookEntered := make(chan struct{})
				s.SetReplicationHook(idemRecordHook(func(ctx context.Context, _ wal.Record) error {
					select {
					case <-hookEntered:
					default:
						close(hookEntered)
					}
					<-ctx.Done()
					return ctx.Err()
				}))

				ctx1, cancel1 := context.WithCancel(context.Background())
				c1Done := make(chan error, 1)
				go func() {
					_, _, cErr := s.Claim(ctx1, "acct", "health-wake-k", idemTestRun(711), time.Hour)
					c1Done <- cErr
				}()
				<-hookEntered
				cancel1()
				require.Error(t, <-c1Done)

				// Caller 2 blocks on the per-key gate for uncommitted LSN 2.
				ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel2()
				c2Done := make(chan error, 1)
				go func() {
					_, _, cErr := s.Claim(ctx2, "acct", "health-wake-k", idemTestRun(712), time.Hour)
					c2Done <- cErr
				}()

				select {
				case err := <-c2Done:
					t.Fatalf("caller 2 should block on per-key gate before fatal error, got %v", err)
				case <-time.After(30 * time.Millisecond):
				}

				if s.pebble != nil {
					s.pebble.onBackgroundError(syscall.EIO)
				} else {
					s.rt.RecordEngineOpError(syscall.EIO)
				}

				select {
				case err := <-c2Done:
					require.ErrorIs(t, err, syscall.EIO, "parked per-key gate waiter must wake with latched fatal error")
				case <-time.After(time.Second):
					t.Fatal("parked per-key gate waiter hung after fatal storage error latched")
				}
			})

			t.Run("primary_gate_waiter", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_768_715_000, 0))
				walFS := sim.NewSimFS(sim.NewRand(4712))
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				coord := wal.NewNodeWALCoordinator(w, clk)
				defer func() { _ = coord.Close() }()

				s, _ := newTestIdemStoreForMode(t, mode, clk, coord, false, false, 64)
				defer func() { _ = s.Close() }()

				// Pause caller 1 while holding the primary per-key gate (before bind).
				atBeforeWAL := make(chan struct{})
				releaseBeforeWAL := make(chan struct{})
				adversarialPointHookMu.Lock()
				sim.SetPointHook(func(point string) {
					if point == "shard.stage.before_wal" {
						select {
						case <-atBeforeWAL:
						default:
							close(atBeforeWAL)
						}
						<-releaseBeforeWAL
					}
				})
				defer func() {
					sim.SetPointHook(nil)
					adversarialPointHookMu.Unlock()
				}()

				c1Done := make(chan error, 1)
				go func() {
					_, _, cErr := s.Claim(context.Background(), "acct", "health-primary-k", idemTestRun(713), time.Hour)
					c1Done <- cErr
				}()
				<-atBeforeWAL

				// Caller 2 parks in acquirePrimaryKeyGate's primary select waiting on healthCh.
				ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel2()
				c2Done := make(chan error, 1)
				go func() {
					_, _, cErr := s.Claim(ctx2, "acct", "health-primary-k", idemTestRun(714), time.Hour)
					c2Done <- cErr
				}()

				select {
				case err := <-c2Done:
					close(releaseBeforeWAL)
					<-c1Done
					t.Fatalf("caller 2 should block on primary key gate before fatal error, got %v", err)
				case <-time.After(30 * time.Millisecond):
				}

				if s.pebble != nil {
					s.pebble.onBackgroundError(syscall.EIO)
				} else {
					s.rt.RecordEngineOpError(syscall.EIO)
				}

				select {
				case err := <-c2Done:
					close(releaseBeforeWAL)
					<-c1Done
					require.ErrorIs(t, err, syscall.EIO, "parked primary gate waiter must wake via HealthCh on fatal error")
				case <-time.After(time.Second):
					close(releaseBeforeWAL)
					<-c1Done
					t.Fatal("parked primary gate waiter hung after fatal storage error latched")
				}
			})
		})
	}
}

// TestIdemAdversarialRollbackVolatileCommitReleasesKeyGate proves 4-P0 #2:
// RebuildFromWAL(maxLSN) drops volatile committed-but-unapplied/unpersisted
// staged entries in ListStaging, invokes OnTruncate to release their per-key
// gates, and lets subsequent mutations reuse maxLSN+1 cleanly.
func TestIdemAdversarialRollbackVolatileCommitReleasesKeyGate(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_720_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(4703))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, _ := newTestIdemStoreForMode(t, idemBackendModes[0], clk, coord, true, true, 64)
	defer func() { _ = s.Close() }()
	barrierLSN, err := s.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, s.FlushWAL())
	_, _, _, barrierHash := s.WALState()
	s.SetCommittedLSN(barrierLSN)
	require.NoError(t, s.FlushPendingReplicated())
	s.Unfence(1)

	// Pause background applier so LSN 2 can be staged and marked volatile-committed
	// without being applied or persisted.
	s.rt.PauseAndDrainApply()
	hookEntered := make(chan struct{})
	s.SetReplicationHook(idemRecordHook(func(ctx context.Context, rec wal.Record) error {
		s.SetCommittedLSN(rec.LSN)
		select {
		case <-hookEntered:
		default:
			close(hookEntered)
		}
		<-ctx.Done()
		return ctx.Err()
	}))

	ctx1, cancel1 := context.WithCancel(ctx)
	c1Done := make(chan error, 1)
	go func() {
		_, _, cErr := s.Claim(ctx1, "acct", "vol-k", idemTestRun(721), time.Hour)
		c1Done <- cErr
	}()
	<-hookEntered
	cancel1()
	require.Error(t, <-c1Done)
	require.Equal(t, uint64(2), s.CommittedLSN())
	require.Equal(t, uint64(1), s.AppliedLSN())

	// RebuildFromWAL(1) rolls back volatile commit at LSN 2, releases the key gate,
	// and drops LSN 2 from ListStaging!
	require.NoError(t, s.RebuildFromWAL(barrierLSN))
	require.Equal(t, barrierLSN, s.CommittedLSN())
	require.Equal(t, barrierLSN, s.engAdapter.staging.CommittedLSN())
	require.Equal(t, barrierLSN, s.engAdapter.staging.LastLSN())
	require.Equal(t, 0, s.engAdapter.staging.Len())
	s.rt.ResumeApply()

	// Verify the key gate for "vol-k" was released by OnTruncate(1) and a new
	// Claim on "vol-k" succeeds cleanly without blocking on rolled-back LSN 2.
	_ = barrierHash
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		s.SetCommittedLSN(rec.LSN)
		return nil
	}))
	run2 := idemTestRun(722)
	claimCtx, claimCancel := context.WithTimeout(ctx, time.Second)
	defer claimCancel()
	got, st, err := s.Claim(claimCtx, "acct", "vol-k", run2, time.Hour)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)
	require.Equal(t, run2, got)
}

// TestIdemAdversarialBgFatalPreservedAcrossFailedInstallAndCutVerifiedBeforeCommit
// proves 4-P1 #1 and 4-P2 #10:
//  1. Pebble bgFatalErr is NOT cleared by openDB() during failed VerifyCut or
//     AbortSnapshotInstall; it clears ONLY when a verified snapshot install completes.
//  2. VerifyCut inspects the staged Pebble snapshot directory read-only BEFORE
//     CommitInstall so a mismatched snapshot never replaces live p.dir.
func TestIdemAdversarialBgFatalPreservedAcrossFailedInstallAndCutVerifiedBeforeCommit(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_730_000, 0))

	// Healthy snapshot source at LSN 2.
	srcWALFS := sim.NewSimFS(sim.NewRand(4704))
	srcW, err := wal.Open(srcWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	srcCoord := wal.NewNodeWALCoordinator(srcW, clk)
	defer func() { _ = srcCoord.Close() }()
	src, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		WALCoord:   srcCoord,
		PebbleDir:  "src-bgfatal-peb",
		PebbleFS:   vfs.NewCrashableMem(),
		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = src.Close() }()
	_, err = src.AppendTermBarrier(1)
	require.NoError(t, err)
	_, _, err = src.Claim(ctx, "acct", "k-src", idemTestRun(731), time.Hour)
	require.NoError(t, err)
	require.NoError(t, src.ReclaimWAL())

	// Victim Pebble store.
	dstWALFS := sim.NewSimFS(sim.NewRand(4705))
	dstW, err := wal.Open(dstWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	dstCoord := wal.NewNodeWALCoordinator(dstW, clk)
	defer func() { _ = dstCoord.Close() }()
	dstFS := vfs.NewCrashableMem()
	dst, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		WALCoord:   dstCoord,
		PebbleDir:  "dst-bgfatal-peb",
		PebbleFS:   dstFS,
		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = dst.Close() }()

	// Inject Pebble background fatal error directly on the backend.
	dst.pebble.onBackgroundError(syscall.EIO)
	require.ErrorIs(t, dst.pebble.backgroundError(), syscall.EIO)
	require.ErrorIs(t, dst.UnhealthyError(), syscall.EIO)

	// Transfer valid files from src (at actualLSN == 2), then call
	// ResetFromSnapshot with a WRONG expected snapLSN (actualLSN+1) so VerifyCut fails.
	srcTerm, srcDur, _, srcHash := src.WALState()
	srcFSS := src.FileSnapshotStore()
	dstFSS := dst.FileSnapshotStore()
	require.NoError(t, srcFSS.FlushForSnapshot(ctx, srcDur, 0))
	pinID, actualLSN, files, unpin, err := srcFSS.PinSnapshotWithHandle(srcDur)
	require.NoError(t, err)
	defer unpin()

	require.NoError(t, dstFSS.WipeForInstall())
	buf := make([]byte, 64<<10)
	for _, sf := range files {
		for off := int64(0); off < sf.Size; {
			n, rErr := srcFSS.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				t.Fatalf("read chunk %s: %v", sf.Name, rErr)
			}
			if n > 0 {
				require.NoError(t, dstFSS.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
		}
		require.NoError(t, dstFSS.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
	}

	// Mismatched SnapLSN must fail VerifyCut BEFORE CommitInstall replaces live p.dir!
	badErr := dstFSS.ResetFromSnapshot(srcTerm, actualLSN+1, srcHash)
	require.Error(t, badErr)
	_, statErr := dstFS.Stat(dst.pebble.dir)
	require.True(t, errors.Is(statErr, os.ErrNotExist), "failed VerifyCut must NOT commit staged snapshot into live p.dir (statErr=%v)", statErr)
	require.ErrorIs(t, dst.pebble.backgroundError(), syscall.EIO, "failed VerifyCut must preserve p.bgFatalErr")
	require.ErrorIs(t, dst.UnhealthyError(), syscall.EIO)

	// AbortSnapshotInstall reopens an empty DB via openDB(false): p.bgFatalErr
	// MUST STILL be preserved!
	dstFSS.AbortSnapshotInstall()
	require.ErrorIs(t, dst.pebble.backgroundError(), syscall.EIO, "AbortSnapshotInstall/openDB must NOT clear p.bgFatalErr")
	require.ErrorIs(t, dst.UnhealthyError(), syscall.EIO)

	// Now perform a valid snapshot install: both bgFatalErr and UnhealthyError clear!
	installPebbleSnapshotBetween(t, src, dst)
	require.NoError(t, dst.pebble.backgroundError(), "completed install must clear p.bgFatalErr")
	require.NoError(t, dst.UnhealthyError(), "completed install must clear UnhealthyError")
}

// TestIdemAdversarialPrefixHashRejectsZeroMetaHash proves 4-P1 #2 / 3-P1 #10:
// when manifest.SnapLSN > 0, manifest.PrefixHash != 0, and s.wal != nil, an
// installed snapshot whose embedded metaHash is 0 MUST be rejected with
// wal.ErrPrefixHashMismatch (for both in-memory and Pebble backends).
func TestIdemAdversarialPrefixHashRejectsZeroMetaHash(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_768_740_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4706))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, true, 64)
			defer func() { _ = s.Close() }()

			fss := s.FileSnapshotStore()
			require.NoError(t, fss.WipeForInstall())

			if mode.pebble {
				require.NoError(t, s.stagePebbleRestoreLocked(nil, 1, 2, 0))
			} else {
				require.NoError(t, s.stageMemSnapshotRestoreLocked(1, 2, 0, nil))
			}

			err = fss.ResetFromSnapshot(1, 2, 0xdeadbeef)
			require.ErrorIs(t, err, wal.ErrPrefixHashMismatch, "zero snapshot metaHash must be rejected when manifest PrefixHash != 0 and WAL is present")
		})
	}
}

// TestIdemAdversarialMemSnapCRCAndZeroLSNPin proves 3-P0 #1, 3-P0 #3, 3-P1 #5,
// and 3-P2 #14:
//  1. FinalizeSnapshotFile rejects expectedChecksum == 0 when file CRC != 0 and
//     resets wroteAny/finalized so a retry succeeds cleanly.
//  2. PinSnapshotWithHandle(0) at LSN 0 still pins the WAL at LSN 1 for both
//     in-memory and Pebble backends.
func TestIdemAdversarialMemSnapCRCAndZeroLSNPin(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_768_750_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4707))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, false, false, 64)
			defer func() { _ = s.Close() }()

			fss := s.FileSnapshotStore()
			_, actualLSN, _, unpin, err := fss.PinSnapshotWithHandle(0)
			require.NoError(t, err)
			require.Equal(t, uint64(0), actualLSN)
			require.Equal(t, uint64(1), s.rt.MinActivePinLSN(), "PinSnapshotWithHandle at LSN 0 must still pin WAL from LSN 1")
			unpin()
			require.Equal(t, uint64(0), s.rt.MinActivePinLSN())

			if !mode.pebble {
				require.NoError(t, fss.WipeForInstall())
				blob := encodeIdemDiskSnapshot(1, 0, 0, nil)
				goodCRC := crc32.Checksum(blob, idemSnapCRC32Table)
				require.NotEqual(t, uint32(0), goodCRC)

				// Zero checksum MUST be rejected (no expectedChecksum != 0 bypass).
				require.NoError(t, fss.WriteSnapshotChunk(SnapshotFamilyBlock, idemSnapFilename, 0, blob))
				err := fss.FinalizeSnapshotFile(SnapshotFamilyBlock, idemSnapFilename, 0)
				require.ErrorIs(t, err, ErrInvalidMessage, "FinalizeSnapshotFile must reject expectedChecksum == 0 when CRC != 0")

				// Retry after rejected finalize must cleanly rewrite and succeed.
				require.NoError(t, fss.WriteSnapshotChunk(SnapshotFamilyBlock, idemSnapFilename, 0, blob))
				require.NoError(t, fss.FinalizeSnapshotFile(SnapshotFamilyBlock, idemSnapFilename, goodCRC))
				require.NoError(t, fss.ResetFromSnapshot(1, 0, 0))
			}
		})
	}
}

// TestIdemAdversarialStandaloneLookupDuringWipePauseFastFails proves 4-P1 #3 /
// 3-P1 #6: on a standalone (CommitTracking == false) IdemStore, when
// WipeForInstall has latched NeedsCatchup + Wiping and is paused waiting for an
// active op before Installing becomes true, LookupContext MUST fast-fail with
// engine.ErrFenced rather than falling through to readFn().
func TestIdemAdversarialStandaloneLookupDuringWipePauseFastFails(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_768_760_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4708))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, false, false, 64)
			defer func() { _ = s.Close() }()

			_, st, err := s.Claim(ctx, "acct", "k-wipe", idemTestRun(761), time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)

			// Hold an active WithEngine op so WipeForInstall finishes WriteInstallMarker,
			// sets needsCatchup=true + wiping=true, and pauses in PauseAndDrainOps
			// BEFORE installing becomes true.
			opStarted := make(chan struct{})
			releaseOp := make(chan struct{})
			opDone := make(chan error, 1)
			go func() {
				opDone <- s.rt.WithEngine(func(shard.Engine) error {
					close(opStarted)
					<-releaseOp
					return nil
				})
			}()
			<-opStarted

			wipeDone := make(chan error, 1)
			go func() {
				wipeDone <- s.FileSnapshotStore().WipeForInstall()
			}()

			deadline := time.Now().Add(2 * time.Second)
			for !s.rt.NeedsCatchup() || !s.rt.Wiping() {
				if time.Now().After(deadline) {
					close(releaseOp)
					t.Fatal("timed out waiting for WipeForInstall to latch NeedsCatchup + Wiping")
				}
				time.Sleep(time.Millisecond)
			}
			require.False(t, s.rt.Installing(), "expected WipeForInstall to be paused before Installing")

			// LookupContext MUST fail fast with ErrFenced (not fall through to readFn!).
			_, gotSt, lookupErr := s.LookupContext(ctx, "acct", "k-wipe")
			close(releaseOp)
			require.NoError(t, <-opDone)
			require.NoError(t, <-wipeDone)

			require.ErrorIs(t, lookupErr, engine.ErrFenced, "standalone LookupContext during WipeForInstall must fast-fail with ErrFenced (got status=%v)", gotSt)
		})
	}
}

// TestIdemAdversarialSweepClearsHasDataAndReadFastPathChecksWaiter proves
// 4-P2 #9 and 4-P2 #11:
//  1. SweepExpired clears HasSweepableData() once all overlay + Pebble entries
//     expire and are swept.
//  2. In CommitTracking mode, read-only fast paths in Claim (Exists/Tombstone)
//     and TombstoneWithRunID (wrong-owner / redundant no-op) consult
//     ReadCommitWaiter so a partitioned old primary cannot serve stale replies
//     after leadership loss.
func TestIdemAdversarialSweepClearsHasDataAndReadFastPathChecksWaiter(t *testing.T) {
	for _, mode := range idemBackendModes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_768_770_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4709))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			defer func() { _ = coord.Close() }()

			s, _ := newTestIdemStoreForMode(t, mode, clk, coord, true, true, 64)
			defer func() { _ = s.Close() }()
			_, err = s.AppendTermBarrier(1)
			require.NoError(t, err)
			s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				s.SetCommittedLSN(rec.LSN)
				return nil
			}))
			s.Unfence(1)

			run1 := idemTestRun(771)
			run2 := idemTestRun(772)
			got, st, err := s.Claim(ctx, "acct", "k-fast", run1, time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
			require.Equal(t, run1, got)
			require.True(t, s.HasSweepableData())
			if mode.pebble {
				require.NoError(t, s.PersistCommitted())
			}

			// Simulate leadership loss in ReadCommitWaiter: read-only fast paths in
			// Claim and TombstoneWithRunID MUST fail with ErrFenced instead of serving
			// stale Exists / nil!
			var waiterCalls atomic.Int32
			s.SetReadCommitWaiter(func(_ context.Context, _ uint64) error {
				waiterCalls.Add(1)
				return ErrNotPrimary
			})

			_, _, claimErr := s.Claim(ctx, "acct", "k-fast", run2, time.Hour)
			require.ErrorIs(t, claimErr, engine.ErrFenced, "Claim fast path must reject when ReadCommitWaiter reports leadership loss")
			tombErr := s.TombstoneWithRunID(ctx, "acct", "k-fast", run2, clk.NowMS()+time.Hour.Milliseconds())
			require.ErrorIs(t, tombErr, engine.ErrFenced, "TombstoneWithRunID no-op fast path must reject when ReadCommitWaiter reports leadership loss")
			require.GreaterOrEqual(t, waiterCalls.Load(), int32(2))

			// Clear waiter, advance clock past TTL, sweep -> HasSweepableData clears!
			s.SetReadCommitWaiter(nil)
			clk.Advance(2 * time.Hour)
			removed := s.SweepExpired()
			require.Equal(t, 1, removed)
			require.False(t, s.HasSweepableData(), "HasSweepableData must clear to false once all entries are swept")
		})
	}
}

// TestIdemAdversarialRejectsOverlayMaxGreaterThanHardMax verifies U26:
// NewIdemStore validates PebbleOverlayMaxItems <= PebbleHardOverlayMaxItems
// when both are > 0, returning statestore.ErrInvalidArg.
func TestIdemAdversarialRejectsOverlayMaxGreaterThanHardMax(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_768_780_000, 0))
	_, err := NewIdemStore(IdemStoreConfig{
		ShardID:                   901,
		Clock:                     clk,
		DefaultTTL:                time.Hour,
		PebbleDir:                 "idem-invalid-overlay-limits",
		PebbleFS:                  vfs.NewMem(),
		PebbleOverlayMaxItems:     32,
		PebbleHardOverlayMaxItems: 24,
	})
	require.ErrorIs(t, err, statestore.ErrInvalidArg, "PebbleOverlayMaxItems > PebbleHardOverlayMaxItems must fail with ErrInvalidArg")

	validStore, err := NewIdemStore(IdemStoreConfig{
		ShardID:                   902,
		Clock:                     clk,
		DefaultTTL:                time.Hour,
		PebbleDir:                 "idem-valid-overlay-limits",
		PebbleFS:                  vfs.NewMem(),
		PebbleOverlayMaxItems:     24,
		PebbleHardOverlayMaxItems: 24,
	})
	require.NoError(t, err)
	require.NoError(t, validStore.Close())
}

// TestIdemAdversarialTruncateRejectsBelowCommitted verifies that
// TruncateUnappliedSuffix rejects any anchor LSN below committed/applied LSN
// with wal.ErrTruncateBelowCommitted (Go counterpart to IdemPipeline
// BugTruncateBelowCommitted).
func TestIdemAdversarialTruncateRejectsBelowCommitted(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_790_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(90301))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, _ := newTestIdemStoreForMode(t, idemBackendModes[0], clk, coord, true, false, 64)
	defer func() { _ = s.Close() }()
	s.SetTerm(1)
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		s.SetCommittedLSN(rec.LSN)
		return nil
	}))

	_, st, err := s.Claim(ctx, "acct-t", "k1", idemTestRun(1), time.Hour)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)
	_, _, _, hashAt1 := s.WALState()

	_, st, err = s.Claim(ctx, "acct-t", "k2", idemTestRun(2), time.Hour)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)
	require.Equal(t, uint64(2), s.CommittedLSN())

	_, _, _, err = s.Fence()
	require.NoError(t, err)

	err = s.TruncateUnappliedSuffix(1, 1, hashAt1)
	require.ErrorIs(t, err, wal.ErrTruncateBelowCommitted,
		"TruncateUnappliedSuffix must reject truncating below committed LSN 2")
}

// TestIdemAdversarialU0FenceAndBarrierDuringStageNeverDropsClaim reproduces the
// exact 5-step U0 (P0) race sequence via sim.SetPointHook:
//  1. Primary Claim calls StageWithHook and appends LSN 2 to the WAL, pausing
//     at "shard.stage.before_hook" BEFORE AddStaged / key-gate bind.
//  2. Concurrently, Fence() + AppendTermBarrier(2) (LSN 3) + SetCommittedLSN(3)
//     + FlushPendingReplicated() fire.
//  3. Because StageWithHook holds Runtime.stageMu.RLock() across the onStaged
//     hook, Fence() and AppendTermBarrier(2) MUST wait until LSN 2 is already
//     in ListStaging and bound on the key gate.
//  4. After releasing the hook, LSN 2 MUST be applied on the primary (matching
//     WAL replay / followers), and a subsequent Claim on that key MUST return
//     (run1, IdemClaimExists, nil) immediately instead of hanging forever.
func TestIdemAdversarialU0FenceAndBarrierDuringStageNeverDropsClaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_800_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(90401))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, _ := newTestIdemStoreForMode(t, idemBackendModes[0], clk, coord, true, true, 64)
	defer func() { _ = s.Close() }()

	// Term 1 barrier at LSN 1, committed & applied.
	b1, err := s.AppendTermBarrier(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), b1)
	require.NoError(t, s.FlushWAL())
	s.SetCommittedLSN(b1)
	require.NoError(t, s.FlushPendingReplicated())
	s.Unfence(1)

	s.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error {
		return nil
	}))

	atBeforeHook := make(chan struct{})
	releaseBeforeHook := make(chan struct{})
	var hookOnce sync.Once

	adversarialPointHookMu.Lock()
	sim.SetPointHook(func(point string) {
		if point == "shard.stage.before_hook" {
			hookOnce.Do(func() {
				close(atBeforeHook)
				<-releaseBeforeHook
			})
		}
	})
	defer func() {
		sim.SetPointHook(nil)
		adversarialPointHookMu.Unlock()
	}()

	run1 := idemTestRun(901)
	run2 := idemTestRun(902)

	// Step 1: Launch Claim (assigns LSN 2 in WAL and pauses at shard.stage.before_hook).
	c1Done := make(chan error, 1)
	go func() {
		_, _, cErr := s.Claim(ctx, "acct-u0", "u0-key", run1, time.Hour)
		c1Done <- cErr
	}()
	select {
	case <-atBeforeHook:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Claim to reach shard.stage.before_hook")
	}

	// Step 2: Launch Fence + AppendTermBarrier(2) + SetCommittedLSN(3) + Apply.
	fenceDone := make(chan error, 1)
	var b2LSN atomic.Uint64
	go func() {
		if _, _, _, fErr := s.Fence(); fErr != nil {
			fenceDone <- fErr
			return
		}
		b2, bErr := s.AppendTermBarrier(2)
		if bErr != nil {
			fenceDone <- bErr
			return
		}
		b2LSN.Store(b2)
		s.SetCommittedLSN(b2)
		if flErr := s.FlushPendingReplicated(); flErr != nil {
			fenceDone <- flErr
			return
		}
		fenceDone <- nil
	}()

	// Step 3: Fence MUST NOT finish while Claim is paused inside StageWithHook!
	select {
	case fErr := <-fenceDone:
		close(releaseBeforeHook)
		<-c1Done
		t.Fatalf("U0 regression: Fence+AppendTermBarrier+Apply completed BEFORE StageWithHook finished (fErr=%v, b2=%d, applied=%d)",
			fErr, b2LSN.Load(), s.AppliedLSN())
	case <-time.After(40 * time.Millisecond):
	}

	// Step 4: Release Claim's onStaged hook -> AddStaged + key-gate bind complete
	// BEFORE stageMu.RUnlock(), then Fence + AppendTermBarrier(2) + Apply finish.
	close(releaseBeforeHook)
	select {
	case fErr := <-fenceDone:
		require.NoError(t, fErr)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Fence+AppendTermBarrier+Apply after releasing hook")
	}
	select {
	case <-c1Done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Claim 1 to return")
	}

	require.Equal(t, uint64(3), b2LSN.Load(), "term 2 barrier must land at LSN 3 after Claim at LSN 2")
	require.Equal(t, uint64(3), s.AppliedLSN())

	// Step 5: Unfence in term 2 and verify LSN 2 WAS applied on primary (no
	// replica divergence!) and a subsequent Claim on "u0-key" returns
	// IdemClaimExists immediately instead of hanging on a leaked key gate.
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		s.SetCommittedLSN(rec.LSN)
		return nil
	}))
	s.Unfence(2)

	gotID, gotSt, err := s.LookupContext(ctx, "acct-u0", "u0-key")
	require.NoError(t, err)
	require.Equal(t, IdemClaimExists, gotSt, "committed LSN 2 must be applied on primary, never silently dropped")
	require.Equal(t, run1, gotID)

	claimCtx, claimCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer claimCancel()
	gotID2, gotSt2, err := s.Claim(claimCtx, "acct-u0", "u0-key", run2, time.Hour)
	require.NoError(t, err, "subsequent Claim on u0-key must not time out on a leaked key gate")
	require.Equal(t, IdemClaimExists, gotSt2)
	require.Equal(t, run1, gotID2)

	// Close primary + WAL before reopening walFS for replay so wal.lock is released.
	require.NoError(t, s.Close())
	require.NoError(t, coord.Close())

	// Verify fresh WAL replay matches primary state identically.
	wReplay, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	cReplay := wal.NewNodeWALCoordinator(wReplay, clk)
	defer func() { _ = cReplay.Close() }()
	sReplay, _ := newTestIdemStoreForMode(t, idemBackendModes[0], clk, cReplay, true, false, 64)
	defer func() { _ = sReplay.Close() }()
	sReplay.SetCommittedLSN(3)
	require.NoError(t, sReplay.FlushPendingReplicated())
	repID, repSt, err := sReplay.LookupContext(ctx, "acct-u0", "u0-key")
	require.NoError(t, err)
	require.Equal(t, gotSt, repSt)
	require.Equal(t, gotID, repID)
}

// TestIdemAdversarial5000ConcurrentClaimsOneBatchNeverDropOutcomes verifies U33:
// 5,000 concurrent Claims staged and committed in a single batch MUST ALL
// receive their exact IdemClaimCreated outcome with 0 ErrMutationOutcomeUnknown
// errors, and OutcomeCount() MUST return to 0 once all 5,000 callers exit.
func TestIdemAdversarial5000ConcurrentClaimsOneBatchNeverDropOutcomes(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_810_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(90402))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, _ := newTestIdemStoreForMode(t, idemBackendModes[0], clk, coord, true, true, 64)
	defer func() { _ = s.Close() }()
	_, err = s.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, s.FlushWAL())
	s.SetCommittedLSN(1)
	require.NoError(t, s.FlushPendingReplicated())
	s.Unfence(1)

	const totalClaims = 5000
	var (
		stagedCount atomic.Int32
		maxLSN      atomic.Uint64
		allStaged   = make(chan struct{})
		release     = make(chan struct{})
	)
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		for {
			cur := maxLSN.Load()
			if rec.LSN <= cur || maxLSN.CompareAndSwap(cur, rec.LSN) {
				break
			}
		}
		if stagedCount.Add(1) == totalClaims {
			close(allStaged)
		}
		<-release
		return nil
	}))

	var (
		wg          sync.WaitGroup
		errCount    atomic.Int64
		unknownErrs atomic.Int64
	)
	for i := range totalClaims {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runID := idemTestRun(idx + 1)
			got, st, cErr := s.Claim(ctx, "acct-5k", fmt.Sprintf("k-%05d", idx), runID, time.Hour)
			if cErr != nil {
				errCount.Add(1)
				if errors.Is(cErr, engine.ErrMutationOutcomeUnknown) {
					unknownErrs.Add(1)
				}
				return
			}
			if st != IdemClaimCreated || got != runID {
				errCount.Add(1)
			}
		}(i)
	}

	select {
	case <-allStaged:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatalf("timed out waiting for %d concurrent Claims to stage (got %d)", totalClaims, stagedCount.Load())
	}

	// Commit all 5,000 staged Claims in one batch!
	s.SetCommittedLSN(maxLSN.Load())
	close(release)
	wg.Wait()

	require.Zero(t, unknownErrs.Load(), "zero concurrent Claims may fail with ErrMutationOutcomeUnknown")
	require.Zero(t, errCount.Load(), "all 5,000 concurrent Claims must succeed with exact IdemClaimCreated outcomes")
	require.Equal(t, 0, s.engAdapter.staging.OutcomeCount(), "OutcomeCount must be 0 after all 5,000 callers return")
}

// TestIdemAdversarialReplicatedKeyGatePreventsConflictingClaim verifies U36 #1:
// an uncommitted replicated WAL record MUST bind the per-key gate so a promoted
// primary cannot stage a conflicting Claim for the same key before the
// replicated record commits and applies. Bounded to 2s so any mutant fails fast.
func TestIdemAdversarialReplicatedKeyGatePreventsConflictingClaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_820_000, 0))

	// Generate a genuine replicated Claim record at LSN 2 (after term-1 barrier at LSN 1).
	run1 := idemTestRun(801)
	run2 := idemTestRun(802)
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "repl-gate-k", run: run1},
	}, nil)
	require.Len(t, recs, 1)
	require.Equal(t, uint64(2), recs[0].LSN)

	walFS := sim.NewSimFS(sim.NewRand(90403))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, _ := newTestIdemStoreForMode(t, idemBackendModes[0], clk, coord, true, true, 64)
	defer func() { _ = s.Close() }()
	b1, err := s.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, s.FlushWAL())
	s.SetCommittedLSN(b1)
	require.NoError(t, s.FlushPendingReplicated())

	// Append LSN 2 as an uncommitted replicated record (commit stays at LSN 1).
	require.NoError(t, s.ApplyReplicatedWithCommit(recs, 0))
	require.Equal(t, uint64(1), s.CommittedLSN())
	require.Equal(t, uint64(1), s.AppliedLSN())

	// Promote to primary in term 1; hook counts any newly staged Claims.
	var stagedCount atomic.Int32
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		stagedCount.Add(1)
		s.SetCommittedLSN(rec.LSN)
		return nil
	}))
	s.Unfence(1)

	type claimRes struct {
		id  ulidBytes
		st  IdemClaimStatus
		err error
	}
	c2Done := make(chan claimRes, 1)
	claimCtx, claimCancel := context.WithTimeout(ctx, 2*time.Second)
	defer claimCancel()
	go func() {
		id, st, cErr := s.Claim(claimCtx, "acct", "repl-gate-k", run2, time.Hour)
		c2Done <- claimRes{id: ulidBytes(id), st: st, err: cErr}
	}()

	// Caller 2 MUST block on the replicated key gate and MUST NOT stage LSN 3.
	select {
	case res := <-c2Done:
		t.Fatalf("primary Claim bypassed replicated key gate before LSN 2 committed: status=%v err=%v staged=%d",
			res.st, res.err, stagedCount.Load())
	case <-time.After(40 * time.Millisecond):
	}
	require.Zero(t, stagedCount.Load(), "primary must not stage a conflicting Claim while replicated LSN 2 is uncommitted")

	// Commit LSN 2 -> caller 2 wakes cleanly and observes run1 (IdemClaimExists).
	s.SetCommittedLSN(2)
	select {
	case res := <-c2Done:
		require.NoError(t, res.err)
		require.Equal(t, IdemClaimExists, res.st)
		require.Equal(t, ulidBytes(run1), res.id)
	case <-time.After(2 * time.Second):
		t.Fatal("caller 2 did not unblock after replicated LSN 2 committed")
	}
	require.Zero(t, stagedCount.Load(), "no conflicting primary Claim should be staged")
}

// TestIdemAdversarialTruncateReleasesKeyGate verifies U36 #2:
// TruncateWAL MUST release per-key gates for truncated uncommitted LSNs so a
// subsequent Claim on that key succeeds immediately (bounded 500ms timeout so
// removing gate release on Truncate fails cleanly instead of hanging).
func TestIdemAdversarialTruncateReleasesKeyGate(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_768_830_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(90404))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	s, _ := newTestIdemStoreForMode(t, idemBackendModes[0], clk, coord, true, true, 64)
	defer func() { _ = s.Close() }()
	b1, err := s.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, s.FlushWAL())
	_, _, _, hashAt1 := s.WALState()
	s.SetCommittedLSN(b1)
	require.NoError(t, s.FlushPendingReplicated())
	s.Unfence(1)

	stagedCh := make(chan struct{})
	s.SetReplicationHook(idemRecordHook(func(hookCtx context.Context, _ wal.Record) error {
		select {
		case <-stagedCh:
		default:
			close(stagedCh)
		}
		<-hookCtx.Done()
		return hookCtx.Err()
	}))

	ctx1, cancel1 := context.WithCancel(ctx)
	c1Done := make(chan error, 1)
	go func() {
		_, _, cErr := s.Claim(ctx1, "acct", "trunc-gate-k", idemTestRun(811), time.Hour)
		c1Done <- cErr
	}()
	<-stagedCh
	cancel1()
	require.Error(t, <-c1Done)

	// Fence and truncate uncommitted LSN 2 back to barrier LSN 1.
	_, _, _, err = s.Fence()
	require.NoError(t, err)
	require.NoError(t, s.TruncateWAL(1, b1, hashAt1))

	// Unfence in term 2 with an auto-committing hook; subsequent Claim MUST
	// succeed immediately within 500ms (never hanging on truncated LSN 2's gate).
	s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		s.SetCommittedLSN(rec.LSN)
		return nil
	}))
	s.Unfence(2)

	run2 := idemTestRun(812)
	claimCtx, claimCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer claimCancel()
	got, st, err := s.Claim(claimCtx, "acct", "trunc-gate-k", run2, time.Hour)
	require.NoError(t, err, "Claim after Truncate must not hang on stale truncated key gate")
	require.Equal(t, IdemClaimCreated, st)
	require.Equal(t, run2, got)
}

// TestIdemAdversarialFollowerStagingBudgetOverload verifies U37:
// IdemStore configures bounded default ListStaging budgets and returns
// *shard.OverloadError when a follower's uncommitted staging cap (StagingMaxItems
// or StagingMaxBytes) is exceeded, leaving the WAL intact so retries succeed
// after committed entries drain.
func TestIdemAdversarialFollowerStagingBudgetOverload(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_768_840_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "cap-k1", run: idemTestRun(821)},
		{key: "cap-k2", run: idemTestRun(822)},
		{key: "cap-k3", run: idemTestRun(823)},
	}, nil)
	require.Len(t, recs, 3)

	t.Run("item_cap_overload", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(90405))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		f, err := NewIdemStore(IdemStoreConfig{
			ShardID:         idemTestShard,
			Clock:           clk,
			WALCoord:        coord,
			DefaultTTL:      24 * time.Hour,
			CommitTracking:  true,
			StartFenced:     true,
			StagingMaxItems: 2,
		})
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		_, err = f.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, f.FlushWAL())
		f.SetCommittedLSN(1)
		require.NoError(t, f.FlushPendingReplicated())

		// Sending 3 uncommitted records exceeds StagingMaxItems=2 -> OverloadError, WAL untouched.
		err = f.ApplyReplicatedWithCommit(recs, 0)
		ov, isOv := shard.IsOverload(err)
		require.True(t, isOv, "exceeding StagingMaxItems must return *shard.OverloadError, got: %v", err)
		require.Equal(t, shard.OverloadOverlayBudget, ov.Reason)
		require.Equal(t, uint64(1), f.DurableLSN(), "rejected batch must leave follower WAL intact")

		// First 2 records fit, commit & drain, then 3rd record fits cleanly!
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[:2], recs[1].LSN))
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[2:], recs[2].LSN))
		require.Equal(t, recs[2].LSN, f.AppliedLSN())
	})

	t.Run("byte_cap_overload", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(90406))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		// Allow 1 record's payload bytes, reject 2 records together.
		onePayloadBytes := int64(len(recs[0].Payload))
		f, err := NewIdemStore(IdemStoreConfig{
			ShardID:         idemTestShard,
			Clock:           clk,
			WALCoord:        coord,
			DefaultTTL:      24 * time.Hour,
			CommitTracking:  true,
			StartFenced:     true,
			StagingMaxBytes: onePayloadBytes + 1,
		})
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		_, err = f.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, f.FlushWAL())
		f.SetCommittedLSN(1)
		require.NoError(t, f.FlushPendingReplicated())

		err = f.ApplyReplicatedWithCommit(recs[:2], 0)
		ov, isOv := shard.IsOverload(err)
		require.True(t, isOv, "exceeding StagingMaxBytes must return *shard.OverloadError, got: %v", err)
		require.Equal(t, shard.OverloadOverlayBudget, ov.Reason)
		require.Equal(t, uint64(1), f.DurableLSN())
	})
}
