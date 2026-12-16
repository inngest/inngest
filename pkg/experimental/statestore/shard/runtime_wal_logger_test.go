package shard

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newTestLogger() (*slog.Logger, *lockedLogBuffer) {
	buf := &lockedLogBuffer{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

func TestOpenRuntimeStandaloneWALLogger(t *testing.T) {
	t.Parallel()

	t.Run("inherits_runtime_logger", func(t *testing.T) {
		t.Parallel()

		fs := sim.NewSimFS(sim.NewRand(701))
		customLogger, buf := newTestLogger()
		eng := newListTestEngine(1<<20, 100)

		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:           701,
			RecordType:        wal.RecUpdateMeta,
			VisibilityMode:    VisibilityApplied,
			Engine:            eng,
			WALFS:             fs,
			WALOpts:           []wal.Option{wal.WithPerShardLSN(true)},
			Logger:            customLogger,
			Term:              1,
			ApplierMinBackoff: time.Millisecond,
			ApplierMaxBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rt.Close() })

		require.Same(t, customLogger, rt.WAL().Logger())

		fs.InjectPermanentSyncError(errors.New("injected wal fsync failure"))
		st, err := eng.StageOnly(rt, listTestOp{Key: "k", Val: "v"})
		require.NoError(t, err)
		require.Error(t, rt.WAL().WaitDurable(st.Append))

		require.True(t, strings.Contains(buf.String(), "wal: permanently halted on I/O error"),
			"expected WAL halt log in custom logger, got %q", buf.String())
	})

	t.Run("explicit_wal_opt_overrides_runtime_logger", func(t *testing.T) {
		t.Parallel()

		fs := sim.NewSimFS(sim.NewRand(702))
		baseLogger, baseBuf := newTestLogger()
		overrideLogger, overrideBuf := newTestLogger()
		eng := newListTestEngine(1<<20, 100)

		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:           702,
			RecordType:        wal.RecUpdateMeta,
			VisibilityMode:    VisibilityApplied,
			Engine:            eng,
			WALFS:             fs,
			WALOpts:           []wal.Option{wal.WithPerShardLSN(true), wal.WithLogger(overrideLogger)},
			Logger:            baseLogger,
			Term:              1,
			ApplierMinBackoff: time.Millisecond,
			ApplierMaxBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rt.Close() })

		require.Same(t, overrideLogger, rt.WAL().Logger())

		fs.InjectPermanentSyncError(errors.New("injected wal fsync failure"))
		st, err := eng.StageOnly(rt, listTestOp{Key: "k", Val: "v"})
		require.NoError(t, err)
		require.Error(t, rt.WAL().WaitDurable(st.Append))

		require.True(t, strings.Contains(overrideBuf.String(), "wal: permanently halted on I/O error"),
			"expected WAL halt log in override logger, got %q", overrideBuf.String())
		require.Empty(t, baseBuf.String())
	})

	t.Run("nil_runtime_logger_respects_wal_opt_and_default", func(t *testing.T) {
		t.Parallel()

		fs1 := sim.NewSimFS(sim.NewRand(703))
		rt1, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:           703,
			RecordType:        wal.RecUpdateMeta,
			VisibilityMode:    VisibilityApplied,
			Engine:            newListTestEngine(1<<20, 100),
			WALFS:             fs1,
			Term:              1,
			ApplierMinBackoff: time.Millisecond,
			ApplierMaxBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rt1.Close() })
		require.Same(t, slog.Default(), rt1.WAL().Logger())

		fs2 := sim.NewSimFS(sim.NewRand(704))
		overrideLogger, _ := newTestLogger()
		rt2, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:           704,
			RecordType:        wal.RecUpdateMeta,
			VisibilityMode:    VisibilityApplied,
			Engine:            newListTestEngine(1<<20, 100),
			WALFS:             fs2,
			WALOpts:           []wal.Option{wal.WithLogger(overrideLogger)},
			Term:              1,
			ApplierMinBackoff: time.Millisecond,
			ApplierMaxBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = rt2.Close() })
		require.Same(t, overrideLogger, rt2.WAL().Logger())
	})
}
