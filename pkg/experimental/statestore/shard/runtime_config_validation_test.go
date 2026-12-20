package shard

import (
	"context"
	"errors"
	"sync"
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

	// Canceling caller 1 leaves the shared flush running for caller 2.
	ctx1, cancel1 := context.WithCancel(context.Background())
	cancel1()
	select {
	case <-done1:
		t.Fatal("flush should still be running")
	case <-ctx1.Done():
	}

	close(release)
	<-done2
	require.Equal(t, int32(1), runs.Load())
	require.ErrorIs(t, err1(), sentinelErr)
	require.ErrorIs(t, err2(), sentinelErr)

	// After Close, StartOrJoinSharedFlush rejects new flushes.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = env.rt.Close()
	}()
	wg.Wait()
	_, _, _, ok3 := env.rt.StartOrJoinSharedFlush(func() error { return nil })
	require.False(t, ok3)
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
