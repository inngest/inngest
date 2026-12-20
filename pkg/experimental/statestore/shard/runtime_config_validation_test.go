package shard

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type recoverCountingEngine struct {
	*mapEngine
	recoverCalls atomic.Int32
}

func (e *recoverCountingEngine) Recover(ctx context.Context) (uint64, error) {
	e.recoverCalls.Add(1)
	return e.mapEngine.Recover(ctx)
}

func TestOpenRuntimeConfigValidationBeforeRecovery(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	w1, err := wal.Open(sim.NewSimFS(sim.NewRand(8801)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w1.Close() }()
	coord1 := wal.NewNodeWALCoordinator(w1, clk)
	defer func() { _ = coord1.Close() }()

	w2, err := wal.Open(sim.NewSimFS(sim.NewRand(8802)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w2.Close() }()

	cases := []struct {
		name    string
		cfg     func(eng Engine) RuntimeConfig
		wantSub string
	}{
		{
			name: "InvalidVisibilityMode",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:        1,
					Engine:         eng,
					WAL:            w1,
					Clock:          clk,
					VisibilityMode: VisibilityMode(99),
				}
			},
			wantSub: "invalid VisibilityMode",
		},
		{
			name: "InvalidLocalCommitPolicy",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:           1,
					Engine:            eng,
					WAL:               w1,
					Clock:             clk,
					LocalCommitPolicy: LocalCommitPolicy(99),
				}
			},
			wantSub: "invalid LocalCommitPolicy",
		},
		{
			name: "InvalidApplyMode",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:   1,
					Engine:    eng,
					WAL:       w1,
					Clock:     clk,
					ApplyMode: ApplyMode(99),
				}
			},
			wantSub: "invalid ApplyMode",
		},
		{
			name: "MismatchedWALAndWALCoord",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:  1,
					Engine:   eng,
					WAL:      w2,
					WALCoord: coord1,
					Clock:    clk,
				}
			},
			wantSub: "WAL does not match WALCoord.WAL()",
		},
		{
			name: "WALFSCombinedWithWAL",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID: 1,
					Engine:  eng,
					WAL:     w1,
					WALFS:   sim.NewSimFS(sim.NewRand(8803)),
					Clock:   clk,
				}
			},
			wantSub: "WALFS cannot be combined",
		},
		{
			name: "WALFSCombinedWithWALCoord",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:  1,
					Engine:   eng,
					WALCoord: coord1,
					WALFS:    sim.NewSimFS(sim.NewRand(8804)),
					Clock:    clk,
				}
			},
			wantSub: "WALFS cannot be combined",
		},
		{
			name: "ExternalPersistWithoutApplyNeedsPersistedCommit",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:                   1,
					Engine:                    eng,
					WAL:                       w1,
					Clock:                     clk,
					ApplyNeedsPersistedCommit: false,
					ApplyMode:                 ApplyModeExternalPersist,
				}
			},
			wantSub: "ApplyModeExternalPersist requires ApplyNeedsPersistedCommit",
		},
		{
			name: "ExternalPersistWithoutWAL",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:                   1,
					Engine:                    eng,
					Clock:                     clk,
					ApplyNeedsPersistedCommit: true,
					ApplyMode:                 ApplyModeExternalPersist,
				}
			},
			wantSub: "ApplyModeExternalPersist requires a WAL",
		},
		{
			name: "ExternalPersistConflictsWithLocalCommitPersist",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:                   1,
					Engine:                    eng,
					WAL:                       w1,
					Clock:                     clk,
					ApplyNeedsPersistedCommit: true,
					ApplyMode:                 ApplyModeExternalPersist,
					LocalCommitPolicy:         LocalCommitPersist,
				}
			},
			wantSub: "ApplyModeExternalPersist conflicts with LocalCommitPolicy",
		},
		{
			name: "ExternalPersistConflictsWithLocalCommitInWAL",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:                   1,
					Engine:                    eng,
					WAL:                       w1,
					Clock:                     clk,
					ApplyNeedsPersistedCommit: true,
					ApplyMode:                 ApplyModeExternalPersist,
					LocalCommitPolicy:         LocalCommitInWAL,
				}
			},
			wantSub: "ApplyModeExternalPersist conflicts with LocalCommitPolicy",
		},
		{
			name: "PrimaryPreCommitConflictsWithApplyNeedsPersistedCommit",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:                   1,
					Engine:                    eng,
					WAL:                       w1,
					Clock:                     clk,
					VisibilityMode:            VisibilityPrimaryPreCommit,
					ApplyNeedsPersistedCommit: true,
				}
			},
			wantSub: "AllowPrimaryApplyBeforeCommit cannot be combined with ApplyNeedsPersistedCommit",
		},
		{
			name: "PrimaryPreCommitConflictsWithExternalPersist",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:                   1,
					Engine:                    eng,
					WAL:                       w1,
					Clock:                     clk,
					VisibilityMode:            VisibilityPrimaryPreCommit,
					ApplyNeedsPersistedCommit: true,
					ApplyMode:                 ApplyModeExternalPersist,
				}
			},
			wantSub: "AllowPrimaryApplyBeforeCommit cannot be combined with ApplyNeedsPersistedCommit",
		},
		{
			name: "AllowPrimaryApplyBeforeCommitConflictsWithApplyNeedsPersistedCommit",
			cfg: func(eng Engine) RuntimeConfig {
				return RuntimeConfig{
					ShardID:                       1,
					Engine:                        eng,
					WAL:                           w1,
					Clock:                         clk,
					VisibilityMode:                VisibilityApplied,
					AllowPrimaryApplyBeforeCommit: true,
					ApplyNeedsPersistedCommit:     true,
				}
			},
			wantSub: "AllowPrimaryApplyBeforeCommit cannot be combined with ApplyNeedsPersistedCommit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := &recoverCountingEngine{mapEngine: newMapEngine(mapEngineConfig{Mode: VisibilityCommitOverlay})}
			rt, err := OpenRuntime(ctx, tc.cfg(eng))
			require.Nil(t, rt)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantSub)
			require.Zero(t, eng.recoverCalls.Load(), "validation must fail strictly before recovery")
		})
	}

	t.Run("ConsistentWALAndWALCoordOpensCleanly", func(t *testing.T) {
		eng := newMapEngine(mapEngineConfig{Mode: VisibilityCommitOverlay})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                   42,
			Engine:                    eng,
			WAL:                       w1,
			WALCoord:                  coord1,
			Clock:                     clk,
			ApplyNeedsPersistedCommit: true,
			ApplyMode:                 ApplyModeExternalPersist,
		})
		require.NoError(t, err)
		require.Equal(t, w1, rt.WAL())
		require.NoError(t, rt.Close())
	})

	t.Run("VisibilityPrimaryPreCommitDerivesAllowPrimaryApplyBeforeCommit", func(t *testing.T) {
		eng := newMapEngine(mapEngineConfig{Mode: VisibilityPrimaryPreCommit})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:        43,
			RecordType:     wal.RecRunOp,
			VisibilityMode: VisibilityPrimaryPreCommit,
			Engine:         eng,
			WAL:            w1,
			Clock:          clk,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		require.True(t, rt.AllowPrimaryApplyBeforeCommit(), "VisibilityPrimaryPreCommit must derive AllowPrimaryApplyBeforeCommit=true")
		require.NoError(t, rt.Close())
	})
}

func TestRuntimeUnknownRecordTypeFailsClosedOnFollowerAndRecovery(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	unknownTypes := []struct {
		name    string
		recType wal.RecordType
	}{
		{name: "RecPartitionBatch", recType: wal.RecPartitionBatch},
		{name: "UnknownCustomType", recType: wal.RecordType(0xfe)},
	}

	for _, tc := range unknownTypes {
		t.Run("Follower_"+tc.name, func(t *testing.T) {
			env := newTestRuntimeEnv(t, 8820, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
				c.RecordType = wal.RecQueueOp
				c.ApplyMode = ApplyModeManual
			})
			require.NoError(t, env.rt.UnfenceFollower(1))

			badRec := wal.Record{
				ShardID:    8820,
				Term:       1,
				LSN:        1,
				Type:       tc.recType,
				Payload:    []byte("unexpected-payload"),
				PrefixHash: 0xdeadbeef,
			}

			// 1. AppendReplicated must fail closed with wal.ErrInvalidRecord and NOT advance durable/applied LSN.
			err := env.rt.AppendReplicated([]wal.Record{badRec})
			require.ErrorIs(t, err, wal.ErrInvalidRecord)
			require.Zero(t, env.rt.DurableLSN(), "AppendReplicated must not persist unknown record type")
			require.Zero(t, env.rt.AppliedLSN(), "AppendReplicated must not apply unknown record type")

			// 2. StageReplicated must also fail closed with wal.ErrInvalidRecord and NOT advance durable/applied LSN.
			_, err = env.rt.StageReplicated([]wal.Record{badRec})
			require.ErrorIs(t, err, wal.ErrInvalidRecord)
			require.Zero(t, env.rt.DurableLSN(), "StageReplicated must not persist unknown record type")
			require.Zero(t, env.rt.AppliedLSN(), "StageReplicated must not apply unknown record type")
		})

		t.Run("Recovery_"+tc.name, func(t *testing.T) {
			walFS := sim.NewSimFS(sim.NewRand(8821))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			_, err = w.Append(wal.Record{
				ShardID: 8822,
				Term:    1,
				Type:    tc.recType,
				Payload: []byte("unexpected-on-disk"),
			})
			require.NoError(t, err)
			require.NoError(t, w.Close())

			w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			defer func() { _ = w2.Close() }()

			eng := newMapEngine(mapEngineConfig{Mode: VisibilityApplied})
			rt, err := OpenRuntime(ctx, RuntimeConfig{
				ShardID:        8822,
				RecordType:     wal.RecQueueOp,
				VisibilityMode: VisibilityApplied,
				Engine:         eng,
				WAL:            w2,
				Clock:          clk,
				ApplyMode:      ApplyModeManual,
			})
			require.Nil(t, rt)
			require.ErrorIs(t, err, wal.ErrInvalidRecord, "WAL recovery must fail closed on unknown record type")
		})
	}
}

func TestRuntimeStartOrJoinSharedFlush(t *testing.T) {
	env := newTestRuntimeEnv(t, 8810, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.ApplyMode = ApplyModeManual
	})

	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	sentinelErr := errors.New("flush-err")

	done1, err1, joined1, ok1 := env.rt.StartOrJoinSharedFlush(func() error {
		runs.Add(1)
		close(started)
		<-release
		return sentinelErr
	})
	require.True(t, ok1)
	require.False(t, joined1)
	<-started

	// Second caller joins the same in-flight flush without starting another worker.
	done2, err2, joined2, ok2 := env.rt.StartOrJoinSharedFlush(func() error {
		runs.Add(1)
		return nil
	})
	require.True(t, ok2)
	require.True(t, joined2)
	require.Equal(t, done1, done2)

	// Canceling caller 1's wait leaves the shared flush running until release so
	// caller 2 observes completion and the exact propagated error.
	ctx1, cancel1 := context.WithCancel(context.Background())
	waiter1Exited := make(chan error, 1)
	go func() {
		select {
		case <-done1:
			waiter1Exited <- err1()
		case <-ctx1.Done():
			waiter1Exited <- ctx1.Err()
		}
	}()
	cancel1()
	require.ErrorIs(t, <-waiter1Exited, context.Canceled)
	select {
	case <-done2:
		t.Fatal("shared flush must remain running after caller 1 cancels")
	default:
	}

	close(release)
	<-done2
	require.Equal(t, int32(1), runs.Load(), "coalesced callers must run runOnce exactly once")
	require.ErrorIs(t, err1(), sentinelErr)
	require.ErrorIs(t, err2(), sentinelErr)

	// A subsequent flush after completion starts a fresh worker (joined == false)
	// and Close must wait for that in-flight worker before returning.
	started2 := make(chan struct{})
	release2 := make(chan struct{})
	done3, err3, joined3, ok3 := env.rt.StartOrJoinSharedFlush(func() error {
		runs.Add(1)
		close(started2)
		<-release2
		return nil
	})
	require.True(t, ok3)
	require.False(t, joined3, "new flush after completion must not report joined")
	<-started2

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- env.rt.Close()
	}()
	// Wait until Close has entered closing state so it is actively waiting on flushWG.
	require.Eventually(t, func() bool {
		return env.rt.closing.Load()
	}, time.Second, time.Millisecond)
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned (%v) while shared flush worker was still in flight", err)
	case <-time.After(15 * time.Millisecond):
	}
	// New flushes are rejected once Close begins.
	_, _, _, okDuringClose := env.rt.StartOrJoinSharedFlush(func() error { return nil })
	require.False(t, okDuringClose)

	close(release2)
	<-done3
	require.NoError(t, err3())
	require.NoError(t, <-closeDone)
	require.Equal(t, int32(2), runs.Load())

	_, _, _, okAfterClose := env.rt.StartOrJoinSharedFlush(func() error { return nil })
	require.False(t, okAfterClose)
}

func TestRuntimeWithEnginePinnedClosedBeatsPaused(t *testing.T) {
	env := newTestRuntimeEnv(t, 8811, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.ApplyMode = ApplyModeManual
	})
	env.rt.PauseAndDrainOps()
	// Simulate concurrent close while ops are paused: non-waiting pin must
	// return ErrClosed rather than transient ErrFenced.
	env.rt.closing.Store(true)
	err := env.rt.WithEnginePinned(false, func(Engine) error { return nil })
	require.ErrorIs(t, err, ErrClosed)
	env.rt.closing.Store(false)
	env.rt.ResumeOps()
}
