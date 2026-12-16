package engine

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
)

type lockedWALLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedWALLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedWALLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newTestWALLogger() (*slog.Logger, *lockedWALLogBuffer) {
	buf := &lockedWALLogBuffer{}
	return slog.New(slog.NewTextHandler(buf, nil)), buf
}

func TestStandaloneEngineWALLogger(t *testing.T) {
	t.Parallel()

	t.Run("inherits_engine_logger", func(t *testing.T) {
		t.Parallel()

		rng := sim.NewRand(9201)
		clk := sim.NewSimClock(time.UnixMilli(1700000000000))
		walFS := sim.NewSimFS(rng)
		customLogger, buf := newTestWALLogger()

		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(64),
			WithNumSprigs(4),
			WithKeyTTL(time.Hour),
			WithWALStore(walFS),
			WithLogger(customLogger),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		if got := eng.rt.WAL().Logger(); got != customLogger {
			t.Fatalf("standalone WAL logger = %p, want engine logger %p", got, customLogger)
		}

		walFS.InjectPermanentSyncError(errors.New("injected wal fsync failure"))
		acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
		id := makeTieredID(rng, clk, acct, env, app, fn)
		if _, err := tieredCreate(context.Background(), eng, id, 1, "wal-log-run", []byte(`{"name":"wal-log"}`)); err == nil {
			t.Fatalf("expected CreateRecord error after permanent WAL sync error")
		}

		if !strings.Contains(buf.String(), "wal: permanently halted on I/O error") {
			t.Fatalf("expected WAL halt log in engine logger, got %q", buf.String())
		}
	})

	t.Run("explicit_wal_opt_overrides_engine_logger", func(t *testing.T) {
		t.Parallel()

		rng := sim.NewRand(9202)
		clk := sim.NewSimClock(time.UnixMilli(1700000000000))
		walFS := sim.NewSimFS(rng)
		baseLogger, baseBuf := newTestWALLogger()
		overrideLogger, overrideBuf := newTestWALLogger()

		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(64),
			WithNumSprigs(4),
			WithKeyTTL(time.Hour),
			WithWALStore(walFS, wal.WithLogger(overrideLogger)),
			WithLogger(baseLogger),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		if got := eng.rt.WAL().Logger(); got != overrideLogger {
			t.Fatalf("standalone WAL logger = %p, want override logger %p", got, overrideLogger)
		}

		walFS.InjectPermanentSyncError(errors.New("injected wal fsync failure"))
		acct, env, app, fn := rng.NewUUID(), rng.NewUUID(), rng.NewUUID(), rng.NewUUID()
		id := makeTieredID(rng, clk, acct, env, app, fn)
		if _, err := tieredCreate(context.Background(), eng, id, 1, "wal-override-run", []byte(`{"name":"wal-override"}`)); err == nil {
			t.Fatalf("expected CreateRecord error after permanent WAL sync error")
		}

		if !strings.Contains(overrideBuf.String(), "wal: permanently halted on I/O error") {
			t.Fatalf("expected WAL halt log in override logger, got %q", overrideBuf.String())
		}
		if strings.Contains(baseBuf.String(), "wal: permanently halted on I/O error") {
			t.Fatalf("unexpected WAL halt log in base engine logger: %q", baseBuf.String())
		}
	})

	t.Run("nil_engine_logger_respects_wal_opt", func(t *testing.T) {
		t.Parallel()

		rng := sim.NewRand(9203)
		clk := sim.NewSimClock(time.UnixMilli(1700000000000))
		walFS := sim.NewSimFS(rng)
		overrideLogger, _ := newTestWALLogger()

		eng, err := New(
			WithClock(clk),
			WithArenaBytes(4<<20),
			WithMaxRuns(64),
			WithNumSprigs(4),
			WithKeyTTL(time.Hour),
			WithWALStore(walFS, wal.WithLogger(overrideLogger)),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		if got := eng.rt.WAL().Logger(); got != overrideLogger {
			t.Fatalf("standalone WAL logger = %p, want override logger %p", got, overrideLogger)
		}
	})
}
