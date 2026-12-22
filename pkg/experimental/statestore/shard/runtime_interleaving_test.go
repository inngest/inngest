package shard

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type ackedWriteEntry struct {
	key string
	val string
	lsn uint64
}

// materializeCrashFS constructs a fresh SimFS containing the exact durable
// bytes captured at a crash hook, isolating recovery from any post-crash
// unwinding performed by the dead runtime instance.
func materializeCrashFS(t *testing.T, snap map[string][]byte, seed uint64) *sim.SimFS {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(seed))
	names := make([]string, 0, len(snap))
	for name := range snap {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f, err := fs.Open(name)
		require.NoError(t, err)
		data := snap[name]
		if len(data) > 0 {
			_, err = f.Pwrite(data, 0)
			require.NoError(t, err)
		}
		require.NoError(t, f.Fdatasync())
		require.NoError(t, f.Close())
	}
	require.NoError(t, fs.SyncDir())
	return fs
}

// 1. Independent-ground-truth crash recovery driven through real Stage -> Finish.
// Expected state is derived SOLELY from a caller-owned ledger of acknowledged
// writes — never from the recovered commit watermark — so any write lost from
// both the WAL and the commit watermark is caught immediately.
func TestRuntimeInterleaving_CrashRecoveryIndependentLedger(t *testing.T) {
	crashPoints := []string{
		"shard.finish.after_local_fsync",
		"shard.commit.after_publish",
		"shard.apply.complete",
	}

	for _, mode := range []VisibilityMode{VisibilityCommitOverlay, VisibilityApplied} {
		for _, withCheckpoint := range []bool{false, true} {
			ckptLabel := "no_ckpt"
			if withCheckpoint {
				ckptLabel = "with_ckpt"
			}
			for _, crashPoint := range crashPoints {
				name := fmt.Sprintf("%s/%s/%s", mode.String(), ckptLabel, crashPoint)
				t.Run(name, func(t *testing.T) {
					ctx := context.Background()
					const shardID uint32 = 3001

					clk := sim.NewSimClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
					walFS := sim.NewSimFS(sim.NewRand(301))
					engFS := sim.NewSimFS(sim.NewRand(302))

					w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
					require.NoError(t, err)
					coord := wal.NewNodeWALCoordinator(w, clk)
					eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: mode})

					localCommit := LocalCommitDeferred
					if mode == VisibilityCommitOverlay {
						localCommit = LocalCommitPersist
					} else if mode == VisibilityApplied {
						localCommit = LocalCommitInWAL
					}
					rt, err := OpenRuntime(ctx, RuntimeConfig{
						ShardID:                   shardID,
						RecordType:                wal.RecKVOp,
						VisibilityMode:            mode,
						ApplyNeedsPersistedCommit: mode == VisibilityCommitOverlay,
						LocalCommitPolicy:         localCommit,
						CommitTracking:            false,
						ApplyMode:                 ApplyModeManual,
						Engine:                    eng,
						WAL:                       w,
						WALCoord:                  coord,
						Clock:                     clk,
						Term:                      1,
					})
					require.NoError(t, err)

					var (
						ledgerMu      sync.Mutex
						ackedLedger   []ackedWriteEntry
						crashArmed    atomic.Bool
						crashed       atomic.Bool
						crashWALSnap  map[string][]byte
						crashEngSnap  map[string][]byte
						crashLedger   []ackedWriteEntry
						inFlightEntry ackedWriteEntry
					)

					recordAck := func(op mapOp, lsn uint64) {
						ledgerMu.Lock()
						ackedLedger = append(ackedLedger, ackedWriteEntry{
							key: op.Key,
							val: op.Val,
							lsn: lsn,
						})
						ledgerMu.Unlock()
					}

					putAndRecord := func(op mapOp) {
						st, putErr := eng.Put(ctx, rt, op)
						require.NoError(t, putErr)
						recordAck(op, st.ID.LSN)
					}

					// Drive real Stage -> Finish writes and record every acknowledged
					// write into the independent caller ledger.
					putAndRecord(mapOp{Key: "k1", Val: "v1"})
					putAndRecord(mapOp{Key: "k2", Val: "v2"})
					if withCheckpoint {
						require.NoError(t, rt.DrainApply(ctx))
						require.NoError(t, rt.ReclaimWAL(ctx))
						_, rErr := coord.Reclaim(0)
						require.NoError(t, rErr)
						require.Equal(t, uint64(2), rt.CheckpointLSN())
					}
					putAndRecord(mapOp{Key: "k1", Val: "v1_updated"})

					sim.SetPointHook(func(point string) {
						if !crashArmed.Load() || point != crashPoint {
							return
						}
						if crashed.CompareAndSwap(false, true) {
							ledgerMu.Lock()
							crashWALSnap = walFS.DurableSnapshot()
							crashEngSnap = engFS.DurableSnapshot()
							crashLedger = append([]ackedWriteEntry(nil), ackedLedger...)
							ledgerMu.Unlock()
						}
					})
					defer sim.SetPointHook(nil)

					// Arm crash for the next Stage -> Finish write (and DrainApply in
					// KV overlay mode where Apply runs asynchronously after Finish).
					inFlight := mapOp{Key: "k3", Val: "v3"}
					inFlightEntry = ackedWriteEntry{key: inFlight.Key, val: inFlight.Val}
					crashArmed.Store(true)

					st4, putErr := eng.Put(ctx, rt, inFlight)
					if putErr == nil && !crashed.Load() {
						recordAck(inFlight, st4.ID.LSN)
						inFlightEntry.lsn = st4.ID.LSN
					}
					if !crashed.Load() {
						_ = rt.DrainApply(ctx)
					}

					sim.SetPointHook(nil)
					_ = rt.Close()
					_ = w.Close()

					require.True(t, crashed.Load(), "expected crash point %q to fire", crashPoint)
					require.NotEmpty(t, crashLedger, "caller ledger must contain acknowledged writes before crash")

					// Reopen on isolated SimFS copies containing ONLY the durable bytes
					// present at the exact instant of the crash point. Open with
					// CommitTracking=true so recovery MUST recover C from durable
					// persisted evidence rather than blindly committing uncommitted WAL.
					reopenWALFS := materializeCrashFS(t, crashWALSnap, 303)
					reopenEngFS := materializeCrashFS(t, crashEngSnap, 304)

					w2, err := wal.Open(reopenWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
					require.NoError(t, err)
					defer w2.Close()
					coord2 := wal.NewNodeWALCoordinator(w2, clk)
					eng2 := newMapEngine(mapEngineConfig{FS: reopenEngFS, Mode: mode})

					rt2, err := OpenRuntime(ctx, RuntimeConfig{
						ShardID:                   shardID,
						RecordType:                wal.RecKVOp,
						VisibilityMode:            mode,
						ApplyNeedsPersistedCommit: mode == VisibilityCommitOverlay,
						CommitTracking:            true,
						ApplyMode:                 ApplyModeManual,
						Engine:                    eng2,
						WAL:                       w2,
						WALCoord:                  coord2,
						Clock:                     clk,
					})
					require.NoError(t, err)
					defer rt2.Close()

					require.False(t, rt2.NeedsCatchup(), "clean crash recovery must not force catchup")
					wm := rt2.Watermarks()
					require.NoError(t, wm.CheckLSNOrder(), "LSNOrder violated after crash at %s: %+v", crashPoint, wm)

					// Compute expected key->val and maxAckedLSN strictly from the
					// independent caller ledger.
					expected := make(map[string]string, len(crashLedger))
					var maxAckedLSN uint64
					for _, e := range crashLedger {
						expected[e.key] = e.val
						if e.lsn > maxAckedLSN {
							maxAckedLSN = e.lsn
						}
					}

					require.GreaterOrEqual(t, wm.C, maxAckedLSN,
						"recovered C=%d fell below independent ledger maxAckedLSN=%d at %s", wm.C, maxAckedLSN, crashPoint)
					require.GreaterOrEqual(t, wm.A, maxAckedLSN,
						"recovered A=%d fell below independent ledger maxAckedLSN=%d at %s", wm.A, maxAckedLSN, crashPoint)

					recoveredMap := eng2.SnapshotAppliedMap()
					for k, wantVal := range expected {
						gotVal, ok := eng2.Get(k)
						require.True(t, ok, "acknowledged key %q missing after crash at %s", k, crashPoint)
						require.Equal(t, wantVal, gotVal, "acknowledged key %q value mismatch after crash at %s", k, crashPoint)
						require.Equal(t, wantVal, recoveredMap[k], "applied state mismatch for key %q after crash at %s", k, crashPoint)
					}

					// Any extra key beyond the ledger may ONLY be the single in-flight write.
					for k, v := range recoveredMap {
						if _, inLedger := expected[k]; !inLedger {
							require.Equal(t, inFlightEntry.key, k, "unexpected uncommitted key %q in recovered state", k)
							require.Equal(t, inFlightEntry.val, v, "unexpected value for in-flight key %q", k)
						}
					}
				})
			}
		}
	}
}

type quarantineHookEngine struct {
	*mapEngine
	afterQuarantineLocal func()
}

func (e *quarantineHookEngine) QuarantineLocal(markerLSN, walLSN uint64) error {
	if err := e.mapEngine.QuarantineLocal(markerLSN, walLSN); err != nil {
		return err
	}
	if e.afterQuarantineLocal != nil {
		e.afterQuarantineLocal()
	}
	return nil
}

// quarantineOnlyEngine implements QuarantineMarkerStore without
// InstallMarkerStore so tests can verify quarantine marker retention when
// enterCatchupEmptyLocked fails before completion.
type quarantineOnlyEngine struct {
	inner                *mapEngine
	afterQuarantineLocal func()
}

var (
	_ Engine                  = (*quarantineOnlyEngine)(nil)
	_ QuarantineMarkerStore   = (*quarantineOnlyEngine)(nil)
	_ LocalDataChecker        = (*quarantineOnlyEngine)(nil)
	_ MaxPersistedLSNProvider = (*quarantineOnlyEngine)(nil)
)

func (e *quarantineOnlyEngine) Staging() Staging { return e.inner.Staging() }
func (e *quarantineOnlyEngine) Recover(ctx context.Context) (uint64, error) {
	return e.inner.Recover(ctx)
}
func (e *quarantineOnlyEngine) Checkpoint(ctx context.Context, upTo uint64, persistCommit func(uint64) (uint64, error)) CheckpointResult {
	return e.inner.Checkpoint(ctx, upTo, persistCommit)
}
func (e *quarantineOnlyEngine) SpillForHeadroom(ctx context.Context, persistedLSN uint64) error {
	return e.inner.SpillForHeadroom(ctx, persistedLSN)
}
func (e *quarantineOnlyEngine) WipeLocal() error { return e.inner.WipeLocal() }
func (e *quarantineOnlyEngine) ClassifyError(err error) (ErrorClass, bool) {
	return e.inner.ClassifyError(err)
}
func (e *quarantineOnlyEngine) Close() error { return e.inner.Close() }
func (e *quarantineOnlyEngine) HasQuarantineMarker() (bool, error) {
	return e.inner.HasQuarantineMarker()
}
func (e *quarantineOnlyEngine) WriteQuarantineMarker() error { return e.inner.WriteQuarantineMarker() }
func (e *quarantineOnlyEngine) RemoveQuarantineMarker() error {
	return e.inner.RemoveQuarantineMarker()
}
func (e *quarantineOnlyEngine) HasLocalData() (bool, error) { return e.inner.HasLocalData() }
func (e *quarantineOnlyEngine) MaxPersistedLSN() uint64     { return e.inner.MaxPersistedLSN() }
func (e *quarantineOnlyEngine) QuarantineLocal(markerLSN, walLSN uint64) error {
	if err := e.inner.QuarantineLocal(markerLSN, walLSN); err != nil {
		return err
	}
	if e.afterQuarantineLocal != nil {
		e.afterQuarantineLocal()
	}
	return nil
}

// 2. Inject failure after QuarantineLocal / before enterCatchupEmptyLocked
// completes and verify reopen stays fenced + NeedsCatchup (never empty +
// healthy + unfenced).
func TestRuntimeInterleaving_InterruptedQuarantineRetainsMarker(t *testing.T) {
	setupCheckpointedEngine := func(t *testing.T, shardID uint32, clk *sim.SimClock) *sim.SimFS {
		t.Helper()
		ctx := context.Background()
		walFS := sim.NewSimFS(sim.NewRand(401))
		engFS := sim.NewSimFS(sim.NewRand(402))

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:           shardID,
			RecordType:        wal.RecKVOp,
			VisibilityMode:    VisibilityApplied,
			LocalCommitPolicy: LocalCommitInWAL,
			CommitTracking:    false,
			ApplyMode:         ApplyModeManual,
			Engine:            eng,
			WAL:               w,
			WALCoord:          coord,
			Clock:             clk,
			Term:              1,
		})
		require.NoError(t, err)
		_, err = eng.Put(ctx, rt, mapOp{Key: "k1", Val: "durable_val"})
		require.NoError(t, err)
		require.NoError(t, rt.ReclaimWAL(ctx))
		require.Equal(t, uint64(1), rt.CheckpointLSN())
		require.NoError(t, rt.Close())
		require.NoError(t, w.Close())
		return engFS
	}

	t.Run("FailureAfterQuarantineLocalBeforeInstallMarkerPersists", func(t *testing.T) {
		ctx := context.Background()
		const shardID uint32 = 3010
		clk := sim.NewSimClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
		engFS := setupCheckpointedEngine(t, shardID, clk)

		// Empty WAL (D=0) while engine has durable checkpoint K=1 -> triggers quarantine.
		emptyWALFS := sim.NewSimFS(sim.NewRand(403))
		w1, err := wal.Open(emptyWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord1 := wal.NewNodeWALCoordinator(w1, clk)

		// Open #1 fails right after WriteQuarantineMarker (before WriteInstallMarker),
		// leaving ONLY the quarantine marker durable on disk.
		eng1 := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
		eng1.writeMarkerErr = sim.ErrInjectedIO
		_, err = OpenRuntime(ctx, RuntimeConfig{
			ShardID:        shardID,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
			Engine:         eng1,
			WAL:            w1,
			WALCoord:       coord1,
			Clock:          clk,
		})
		require.ErrorIs(t, err, sim.ErrInjectedIO)
		hasQM, qErr := eng1.HasQuarantineMarker()
		require.NoError(t, qErr)
		require.True(t, hasQM, "quarantine marker must be durable after Open #1")
		hasIM, iErr := eng1.HasInstallMarker()
		require.NoError(t, iErr)
		require.False(t, hasIM, "install marker must not exist yet after failed WriteInstallMarker")
		require.NoError(t, w1.Close())

		// Open #2 enters Step 0 (HasQuarantineMarker -> finishQuarantineStartupLocked),
		// runs QuarantineLocal (removing local checkpoint data), then fails before
		// enterCatchupEmptyLocked can persist the install marker.
		w2, err := wal.Open(emptyWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		baseEng2 := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
		eng2 := &quarantineHookEngine{
			mapEngine: baseEng2,
			afterQuarantineLocal: func() {
				baseEng2.mu.Lock()
				baseEng2.writeMarkerErr = sim.ErrInjectedIO
				baseEng2.mu.Unlock()
			},
		}
		_, err = OpenRuntime(ctx, RuntimeConfig{
			ShardID:        shardID,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
			Engine:         eng2,
			WAL:            w2,
			WALCoord:       coord2,
			Clock:          clk,
		})
		require.ErrorIs(t, err, sim.ErrInjectedIO)
		require.NoError(t, w2.Close())

		// Open #3 restarts cleanly with no faults: MUST stay fenced + NeedsCatchup,
		// NEVER empty + healthy + unfenced!
		w3, err := wal.Open(emptyWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w3.Close()
		coord3 := wal.NewNodeWALCoordinator(w3, clk)
		eng3 := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
		rt3, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:        shardID,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
			Engine:         eng3,
			WAL:            w3,
			WALCoord:       coord3,
			Clock:          clk,
		})
		require.NoError(t, err)
		defer rt3.Close()

		require.True(t, rt3.NeedsCatchup(), "reopen after interrupted quarantine must latch NeedsCatchup")
		require.True(t, rt3.Fenced(), "reopen after interrupted quarantine must remain fenced")
		require.ErrorIs(t, rt3.Unfence(2), ErrNeedsCatchup)
	})

	t.Run("QuarantineOnlyEngineRetainsMarkerOnWALResetFailure", func(t *testing.T) {
		ctx := context.Background()
		const shardID uint32 = 3011
		clk := sim.NewSimClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
		engFS := setupCheckpointedEngine(t, shardID, clk)

		emptyWALFS := sim.NewSimFS(sim.NewRand(404))
		w1, err := wal.Open(emptyWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord1 := wal.NewNodeWALCoordinator(w1, clk)

		base1 := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
		eng1 := &quarantineOnlyEngine{
			inner: base1,
			afterQuarantineLocal: func() {
				// Fail WAL AppendShardReset inside enterCatchupEmptyLocked.
				emptyWALFS.InjectWriteError(sim.ErrInjectedIO, 1)
			},
		}
		_, err = OpenRuntime(ctx, RuntimeConfig{
			ShardID:        shardID,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
			Engine:         eng1,
			WAL:            w1,
			WALCoord:       coord1,
			Clock:          clk,
		})
		require.Error(t, err)
		hasQM, qErr := eng1.HasQuarantineMarker()
		require.NoError(t, qErr)
		require.True(t, hasQM, "quarantine marker must remain durable until enterCatchupEmptyLocked completes")
		_ = w1.Close()

		// Clear WAL fault and reopen: MUST stay fenced + NeedsCatchup!
		emptyWALFS.ClearFaults()
		w2, err := wal.Open(emptyWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w2.Close()
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		eng2 := &quarantineOnlyEngine{inner: newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})}

		rt2, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:        shardID,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
			Engine:         eng2,
			WAL:            w2,
			WALCoord:       coord2,
			Clock:          clk,
		})
		require.NoError(t, err)
		defer rt2.Close()

		require.True(t, rt2.NeedsCatchup(), "reopen after interrupted quarantine must latch NeedsCatchup")
		require.True(t, rt2.Fenced(), "reopen after interrupted quarantine must remain fenced")
		require.ErrorIs(t, rt2.Unfence(2), ErrNeedsCatchup)
	})
}

// 3. Stale Finish racing with Fence + Truncate(0) + Unfence + replacement Stage
// at the same LSN MUST return ErrMutationOutcomeUnknown and MUST NOT commit
// the uncommitted replacement record.
func TestRuntimeInterleaving_StaleFinishAfterTruncateAndReplacement(t *testing.T) {
	pausePoints := []struct {
		name           string
		point          string
		optionalWindow bool
	}{
		{name: "BeforeCommit", point: "shard.finish.before_commit"},
		// If finishCommitPrimary publishes commit under its stageMu.RLock()
		// instead of calling AdvanceCommit after releasing stageMu, this
		// second post-unlock window no longer exists.
		{name: "BeforeCommitPublish", point: "shard.commit.before_publish", optionalWindow: true},
	}

	for _, tc := range pausePoints {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := newTestRuntimeEnv(t, 3020, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
				c.CommitTracking = false
				c.LocalCommitPolicy = LocalCommitPersist
				c.ApplyNeedsPersistedCommit = true
				c.ApplyMode = ApplyModeManual
			})

			st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k_old", Val: "v_old"})
			require.NoError(t, err)
			require.Equal(t, uint64(1), st1.ID.LSN)

			paused := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			sim.SetPointHook(func(point string) {
				if point == tc.point {
					once.Do(func() {
						close(paused)
						<-release
					})
				}
			})
			defer sim.SetPointHook(nil)

			fin1Done := make(chan error, 1)
			go func() {
				fin1Done <- env.rt.Finish(ctx, st1)
			}()

			if tc.optionalWindow {
				select {
				case <-paused:
				case err := <-fin1Done:
					require.NoError(t, err)
					return
				case <-time.After(2 * time.Second):
					t.Fatalf("timed out waiting for Writer 1 to pause at %s", tc.point)
				}
			} else {
				select {
				case <-paused:
				case <-time.After(2 * time.Second):
					t.Fatalf("timed out waiting for Writer 1 to pause at %s", tc.point)
				}
			}

			// Fence, truncate uncommitted LSN 1 back to 0, unfence in term 2, and
			// stage an UNCOMMITTED replacement Writer 2 at the SAME LSN 1.
			_, _, _, fErr := env.rt.Fence()
			require.NoError(t, fErr)
			require.NoError(t, env.rt.Truncate(2, 0, 0))
			require.NoError(t, env.rt.Unfence(2))

			st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "k_replacement", Val: "v_uncommitted"})
			require.NoError(t, err)
			require.Equal(t, uint64(1), st2.ID.LSN)
			require.Equal(t, uint64(2), st2.ID.Term)
			require.NoError(t, env.w.WaitDurable(st2.Append))
			require.Equal(t, uint64(0), env.rt.CommittedLSN(), "replacement record must start uncommitted")

			// Resume stale Writer 1.
			close(release)

			fin1Err := <-fin1Done
			require.ErrorIs(t, fin1Err, ErrMutationOutcomeUnknown,
				"stale Writer 1 must return ErrMutationOutcomeUnknown after truncate+replacement")
			require.Equal(t, uint64(0), env.rt.CommittedLSN(),
				"stale Writer 1 must NEVER commit uncommitted replacement record at reused LSN 1")
			_, visible := env.eng.Get("k_replacement")
			require.False(t, visible, "uncommitted replacement record must not become visible")
			require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
		})
	}
}

// 4. A mixed AppendReplicated batch containing [RecShardTruncate(0), RecData(1)]
// must NOT truncate or replace a committed record even when C > P.
func TestRuntimeInterleaving_MixedTruncateCannotReplaceCommitted(t *testing.T) {
	ctx := context.Background()

	t.Run("TruncateToZeroWhenC1P0", func(t *testing.T) {
		const shardID uint32 = 3030
		env := newTestRuntimeEnv(t, shardID, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.StartFenced = true
			c.ApplyMode = ApplyModeManual
			c.CommitTracking = true
		})
		require.NoError(t, env.rt.UnfenceFollower(1))

		pCommitted := encodeMapOps(mapOp{Key: "k1", Val: "committed_v1"})
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, pCommitted)
		rec1 := wal.Record{
			Type:       wal.RecKVOp,
			ShardID:    shardID,
			Term:       1,
			LSN:        1,
			PrefixHash: h1,
			Payload:    pCommitted,
		}

		require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec1}))
		env.rt.AdvanceCommit(1)
		require.Equal(t, uint64(1), env.rt.CommittedLSN())
		require.Equal(t, uint64(0), env.rt.PersistedCommittedLSN(), "precondition: C=1 > P=0")

		pEvil := encodeMapOps(mapOp{Key: "k1", Val: "evil_replacement"})
		hEvil := wal.NextPrefixHash(0, 2, 1, wal.RecKVOp, pEvil)
		mixedBatch := []wal.Record{
			{Type: wal.RecShardTruncate, ShardID: shardID, Term: 2, LSN: 0, PrefixHash: 0},
			{Type: wal.RecKVOp, ShardID: shardID, Term: 2, LSN: 1, PrefixHash: hEvil, Payload: pEvil},
		}

		coordResetBefore := env.coord.ShardResetGen(shardID)
		err := env.rt.AppendReplicated(mixedBatch)
		require.ErrorIs(t, err, wal.ErrTruncateBelowCommitted,
			"mixed AppendReplicated batch must reject RecShardTruncate below C even when C > P")
		require.Equal(t, coordResetBefore, env.coord.ShardResetGen(shardID),
			"rejected RecShardTruncate must fail before clamping WALCoord checkpoint")
		require.Equal(t, uint64(1), env.rt.CommittedLSN())

		require.NoError(t, env.rt.DrainApply(ctx))
		val, ok := env.eng.Get("k1")
		require.True(t, ok)
		require.Equal(t, "committed_v1", val, "committed record must remain intact after rejected truncate batch")
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})

	t.Run("TruncateToOneWhenC2P1", func(t *testing.T) {
		const shardID uint32 = 3031
		env := newTestRuntimeEnv(t, shardID, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.StartFenced = true
			c.ApplyMode = ApplyModeManual
			c.CommitTracking = true
		})
		require.NoError(t, env.rt.UnfenceFollower(1))

		p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
		p2 := encodeMapOps(mapOp{Key: "k2", Val: "committed_v2"})
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, p1)
		h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecKVOp, p2)

		require.NoError(t, env.rt.AppendReplicated([]wal.Record{
			{Type: wal.RecKVOp, ShardID: shardID, Term: 1, LSN: 1, PrefixHash: h1, Payload: p1},
			{Type: wal.RecKVOp, ShardID: shardID, Term: 1, LSN: 2, PrefixHash: h2, Payload: p2},
		}))
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.PersistCommit(1))
		env.rt.AdvanceCommit(2)
		require.Equal(t, uint64(2), env.rt.CommittedLSN())
		require.Equal(t, uint64(1), env.rt.PersistedCommittedLSN(), "precondition: C=2 > P=1")

		pEvil := encodeMapOps(mapOp{Key: "k2", Val: "evil_v2"})
		hEvil := wal.NextPrefixHash(h1, 2, 2, wal.RecKVOp, pEvil)
		mixedBatch := []wal.Record{
			{Type: wal.RecShardTruncate, ShardID: shardID, Term: 2, LSN: 1, PrefixHash: h1},
			{Type: wal.RecKVOp, ShardID: shardID, Term: 2, LSN: 2, PrefixHash: hEvil, Payload: pEvil},
		}

		err := env.rt.AppendReplicated(mixedBatch)
		require.ErrorIs(t, err, wal.ErrTruncateBelowCommitted)
		require.Equal(t, uint64(2), env.rt.CommittedLSN())

		require.NoError(t, env.rt.DrainApply(ctx))
		val, ok := env.eng.Get("k2")
		require.True(t, ok)
		require.Equal(t, "committed_v2", val)
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})

	t.Run("NoWALTruncateBelowCommittedRejected", func(t *testing.T) {
		const shardID uint32 = 3032
		eng := newMapEngine(mapEngineConfig{Mode: VisibilityApplied})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:        shardID,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         eng,
			StartFenced:    true,
			ApplyMode:      ApplyModeManual,
			CommitTracking: true,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()
		require.NoError(t, rt.UnfenceFollower(1))

		pCommitted := encodeMapOps(mapOp{Key: "k1", Val: "committed_v1"})
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, pCommitted)
		require.NoError(t, rt.AppendReplicated([]wal.Record{{
			Type:       wal.RecKVOp,
			ShardID:    shardID,
			Term:       1,
			LSN:        1,
			PrefixHash: h1,
			Payload:    pCommitted,
		}}))
		rt.AdvanceCommit(1)
		require.Equal(t, uint64(1), rt.CommittedLSN())

		pEvil := encodeMapOps(mapOp{Key: "k1", Val: "evil_replacement"})
		hEvil := wal.NextPrefixHash(0, 2, 1, wal.RecKVOp, pEvil)
		err = rt.AppendReplicated([]wal.Record{
			{Type: wal.RecShardTruncate, ShardID: shardID, Term: 2, LSN: 0, PrefixHash: 0},
			{Type: wal.RecKVOp, ShardID: shardID, Term: 2, LSN: 1, PrefixHash: hEvil, Payload: pEvil},
		})
		require.ErrorIs(t, err, wal.ErrTruncateBelowCommitted)
		require.NoError(t, rt.DrainApply(ctx))
		val, ok := eng.Get("k1")
		require.True(t, ok)
		require.Equal(t, "committed_v1", val)
	})
}

// 5. Pause inside shard.apply.before_spill, latch fatal error / close / release
// WAL, resume, and verify SpillForHeadroom and retry Apply do NOT run afterward.
func TestRuntimeInterleaving_ArenaRetryStopsOnFatalOrClose(t *testing.T) {
	setupBeforeSpill := func(t *testing.T, shardID uint32) (
		env *testRuntimeEnv,
		paused <-chan struct{},
		release chan struct{},
		stepDone <-chan error,
	) {
		t.Helper()
		ctx := context.Background()
		env = newTestRuntimeEnv(t, shardID, mapEngineConfig{
			Mode:        VisibilityApplied,
			ArenaMaxOps: 1,
		}, func(c *RuntimeConfig) {
			c.ApplyMode = ApplyModeManual
			c.CommitTracking = true
		})

		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "k2", Val: "v2"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st2.Append))
		_ = st1
		env.rt.AdvanceCommit(2)

		// Apply LSN 1 so arenaHotOps reaches ArenaMaxOps=1.
		progressed, needRetry, err := env.rt.StepApply(ctx)
		require.NoError(t, err)
		require.True(t, progressed)
		require.False(t, needRetry)
		require.Equal(t, uint64(1), env.rt.AppliedLSN())

		pausedCh := make(chan struct{})
		releaseCh := make(chan struct{})
		var once sync.Once
		sim.SetPointHook(func(point string) {
			if point == "shard.apply.before_spill" {
				once.Do(func() {
					close(pausedCh)
					<-releaseCh
				})
			}
		})
		t.Cleanup(func() { sim.SetPointHook(nil) })

		doneCh := make(chan error, 1)
		go func() {
			_, _, stepErr := env.rt.StepApply(ctx)
			doneCh <- stepErr
		}()

		select {
		case <-pausedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StepApply to pause at shard.apply.before_spill")
		}
		return env, pausedCh, releaseCh, doneCh
	}

	t.Run("FatalErrorLatched", func(t *testing.T) {
		env, _, release, stepDone := setupBeforeSpill(t, 3040)

		// Latch fatal storage error while StepApply is paused before SpillForHeadroom.
		require.Equal(t, ClassFatalStorage, env.rt.RecordReadError(errMapFatalStorage))
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)

		close(release)
		stepErr := <-stepDone
		require.ErrorIs(t, stepErr, errMapFatalStorage)

		env.eng.mu.Lock()
		spills := env.eng.spillCount
		env.eng.mu.Unlock()
		require.Equal(t, 0, spills, "SpillForHeadroom must NOT run after fatal error is latched")
		require.Equal(t, uint64(1), env.rt.AppliedLSN(), "retry Apply must NOT run after fatal error is latched")
	})

	t.Run("CloseStarted", func(t *testing.T) {
		env, _, release, stepDone := setupBeforeSpill(t, 3041)

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- env.rt.Close()
		}()
		require.Eventually(t, func() bool {
			return env.rt.closing.Load()
		}, 2*time.Second, time.Millisecond)

		close(release)
		<-stepDone
		require.NoError(t, <-closeDone)

		env.eng.mu.Lock()
		spills := env.eng.spillCount
		afterClose := env.eng.applyCallsAfterClose
		env.eng.mu.Unlock()
		require.Equal(t, 0, spills, "SpillForHeadroom must NOT run after Close has started")
		require.Equal(t, uint64(1), env.rt.AppliedLSN(), "retry Apply must NOT run after Close has started")
		require.Equal(t, 0, afterClose, "Apply must never run after Engine.Close()")
	})

	t.Run("WALReleasedViaEscalation", func(t *testing.T) {
		env, _, release, stepDone := setupBeforeSpill(t, 3042)

		_, _, _, fErr := env.rt.Fence()
		require.NoError(t, fErr)

		type escRes struct {
			ok  bool
			err error
		}
		escDone := make(chan escRes, 1)
		go func() {
			ok, err := env.rt.EscalateStuckFenced()
			escDone <- escRes{ok: ok, err: err}
		}()

		// Wait until EscalateStuckFenced either releases the WAL (needsCatchup +
		// !WALRegistered) or pauses apply via PauseAndDrainApply.
		var gotEsc *escRes
		require.Eventually(t, func() bool {
			select {
			case r := <-escDone:
				gotEsc = &r
				return true
			default:
				return env.rt.NeedsCatchup() || !env.rt.WALRegistered() || env.rt.applyPaused.Load() > 0
			}
		}, 2*time.Second, time.Millisecond)

		close(release)
		<-stepDone
		if gotEsc == nil {
			r := <-escDone
			gotEsc = &r
		}
		require.NoError(t, gotEsc.err)
		require.True(t, gotEsc.ok)
		require.True(t, env.rt.NeedsCatchup())
		require.False(t, env.rt.WALRegistered())

		env.eng.mu.Lock()
		spills := env.eng.spillCount
		env.eng.mu.Unlock()
		require.Equal(t, 0, spills, "SpillForHeadroom must NOT run after WAL is released / NeedsCatchup")
		require.Equal(t, uint64(1), env.rt.AppliedLSN(), "retry Apply must NOT run after WAL is released / NeedsCatchup")
	})
}

// 6. Verify WipeForInstall -> AbortSnapshotInstall preserves
// Watermarks().CheckLSNOrder() and keeps NeedsCatchup() == true and the
// durable install marker intact.
func TestRuntimeInterleaving_AbortInstallPreservesLSNOrder(t *testing.T) {
	ctx := context.Background()

	t.Run("UncheckpointedWithPersistedCommit", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 3050, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = false
			c.LocalCommitPolicy = LocalCommitPersist
			c.ApplyMode = ApplyModeManual
		})

		// Commit and persist LSN 1 without checkpointing (K=0, A=1, C=1, P=1, F=1).
		_, err := env.eng.Put(ctx, env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.Equal(t, uint64(0), env.rt.CheckpointLSN())
		require.Equal(t, uint64(1), env.rt.PersistedCommittedLSN())

		require.NoError(t, env.rt.WipeForInstall())
		require.True(t, env.rt.Installing())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

		require.NoError(t, env.rt.AbortSnapshotInstall())

		wm := env.rt.Watermarks()
		require.NoError(t, wm.CheckLSNOrder(),
			"WipeForInstall -> AbortSnapshotInstall must preserve LSNOrder: %+v", wm)
		require.False(t, env.rt.Installing())
		require.True(t, env.rt.NeedsCatchup(), "AbortSnapshotInstall must keep NeedsCatchup latched")
		require.True(t, env.rt.Fenced(), "AbortSnapshotInstall must keep shard fenced")
		hasMarker, err := env.eng.HasInstallMarker()
		require.NoError(t, err)
		require.True(t, hasMarker, "AbortSnapshotInstall must keep durable install marker intact")
		require.ErrorIs(t, env.rt.Unfence(2), ErrNeedsCatchup)
	})

	t.Run("CheckpointedShard", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 3051, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
			c.CommitTracking = false
			c.LocalCommitPolicy = LocalCommitPersist
			c.ApplyNeedsPersistedCommit = true
			c.ApplyMode = ApplyModeManual
		})

		// Write, apply, and checkpoint LSN 1 (K=1, A=1, C=1, P=1, R=2, F=2).
		_, err := env.eng.Put(ctx, env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.rt.DrainApply(ctx))
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.Equal(t, uint64(1), env.rt.CheckpointLSN())
		require.Equal(t, uint64(2), env.rt.ReclaimFloor())

		require.NoError(t, env.rt.WipeForInstall())
		require.True(t, env.rt.Installing())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

		require.NoError(t, env.rt.AbortSnapshotInstall())

		wm := env.rt.Watermarks()
		require.NoError(t, wm.CheckLSNOrder(),
			"WipeForInstall -> AbortSnapshotInstall must preserve LSNOrder on checkpointed shard: %+v", wm)
		require.False(t, env.rt.Installing())
		require.True(t, env.rt.NeedsCatchup(), "AbortSnapshotInstall must keep NeedsCatchup latched")
		require.True(t, env.rt.Fenced(), "AbortSnapshotInstall must keep shard fenced")
		hasMarker, err := env.eng.HasInstallMarker()
		require.NoError(t, err)
		require.True(t, hasMarker, "AbortSnapshotInstall must keep durable install marker intact")
		require.ErrorIs(t, env.rt.Unfence(2), ErrNeedsCatchup)
	})
}
