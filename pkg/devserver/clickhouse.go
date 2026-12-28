package devserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	chtracing "github.com/inngest/inngest/pkg/clickhouse/tracing"
	dbclickhouse "github.com/inngest/inngest/pkg/db/clickhouse"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/logger"
	v3listener "github.com/inngest/inngest/pkg/tracing/v3/listener"
	"github.com/inngest/inngest/pkg/util"
)

const (
	clickHouseWriteConns    = 16
	clickHouseReadConns     = 8
	clickHouseReadOnlyConns = 8

	clickHouseWriteConnsEnv      = "INNGEST_CLICKHOUSE_WRITE_CONNS"
	clickHouseReadConnsEnv       = "INNGEST_CLICKHOUSE_READ_CONNS"
	clickHouseReadOnlyConnsEnv   = "INNGEST_CLICKHOUSE_READONLY_CONNS"
	clickHouseMaxMemoryBytesEnv  = "INNGEST_CLICKHOUSE_MAX_MEMORY_BYTES"
	clickHouseMaxMemoryRatioEnv  = "INNGEST_CLICKHOUSE_MAX_MEMORY_RATIO"
)

// clickHouseConnLimit reads a positive connection cap from env, falling back
// to def (with a warning) when unset, not an integer, or below 1.
func clickHouseConnLimit(ctx context.Context, env string, def int) int {
	raw := os.Getenv(env)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		logger.StdlibLogger(ctx).Warn("ignoring invalid clickhouse connection limit", "env", env, "value", raw, "default", def)
		return def
	}
	return n
}

func clickHouseMaxMemoryBytes(ctx context.Context, env string) uint64 {
	raw := strings.TrimSpace(os.Getenv(env))
	if raw == "" {
		return 0
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 {
		logger.StdlibLogger(ctx).Warn("ignoring invalid clickhouse max memory bytes", "env", env, "value", raw)
		return 0
	}
	return n
}

func clickHouseMaxMemoryRatio(ctx context.Context, env string) float64 {
	raw := strings.TrimSpace(os.Getenv(env))
	if raw == "" {
		return 0
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(f > 0 && f <= 1) {
		logger.StdlibLogger(ctx).Warn("ignoring invalid clickhouse max memory ratio", "env", env, "value", raw)
		return 0
	}
	return f
}

// validateClickHouseFlags checks ClickHouse CLI/StartOpts combinations at
// startup so misconfigurations fail fast before bringing up services.
func validateClickHouseFlags(opts StartOpts) error {
	if opts.EnableDuckDB && opts.EnableClickHouse {
		return fmt.Errorf("--duckdb and --clickhouse cannot be enabled at the same time")
	}
	if opts.EnableClickHouseReads && !opts.EnableClickHouse {
		return fmt.Errorf("--clickhouse-reads requires --clickhouse")
	}
	mode, err := chdriver.ParseMode(opts.ClickHouseMode)
	if err != nil {
		return err
	}
	hasDSN := strings.TrimSpace(opts.ClickHouseDSN) != ""
	if (mode == chdriver.ModeRemote || mode == chdriver.ModeCloud) && !hasDSN {
		return fmt.Errorf("--clickhouse-mode=%s requires --clickhouse-dsn", mode.String())
	}
	if mode == chdriver.ModeSubprocess && hasDSN {
		return fmt.Errorf("--clickhouse-mode=subprocess cannot be combined with --clickhouse-dsn")
	}
	if strings.TrimSpace(opts.ClickHouseReadOnlyDSN) != "" {
		if mode == chdriver.ModeSubprocess {
			return fmt.Errorf("--clickhouse-mode=subprocess cannot be combined with --clickhouse-readonly-dsn")
		}
		if chdriver.ResolveMode(mode, opts.ClickHouseDSN) == chdriver.ModeSubprocess {
			return fmt.Errorf("--clickhouse-readonly-dsn requires --clickhouse-dsn")
		}
	}
	return nil
}

// setupClickHouseDualWrite opens the ClickHouse driver handle (managed local
// subprocess, remote server, or ClickHouse Cloud), applies embedded migrations
// unless skipped, and returns the tracing v3 dual-write listener together with
// the driver handle.
//
// Like setupDualWrite for DuckDB, this is additive and best-effort: on any
// failure it logs a warning and returns (nil, nil) so devserver startup is
// never blocked or crashed.
func setupClickHouseDualWrite(ctx context.Context, opts StartOpts) (execution.SyncLifecycleListener, *chdriver.Handle) {
	if !opts.EnableClickHouse {
		return nil, nil
	}

	l := logger.StdlibLogger(ctx)

	mode, err := chdriver.ParseMode(opts.ClickHouseMode)
	if err != nil {
		l.Warn("invalid clickhouse mode; ClickHouse dual-write disabled", "mode", opts.ClickHouseMode, "error", err)
		return nil, nil
	}

	stateDir := opts.SQLiteDir
	var resolvedStateDir string
	if stateDir != "" || opts.Persist {
		resolvedStateDir, err = util.ResolveStateDir(stateDir)
		if err != nil {
			l.Warn("failed to resolve state directory; ClickHouse dual-write disabled", "dir", stateDir, "error", err)
			return nil, nil
		}
	}

	driverOpts := chdriver.Options{
		Mode:             mode,
		BinaryPath:       opts.ClickHouseBinaryPath,
		StateDir:         resolvedStateDir,
		Persist:          opts.Persist,
		DSN:              opts.ClickHouseDSN,
		ReadOnlyDSN:      opts.ClickHouseReadOnlyDSN,
		Database:         opts.ClickHouseDatabase,
		WriteMaxConns:        clickHouseConnLimit(ctx, clickHouseWriteConnsEnv, clickHouseWriteConns),
		ReadMaxConns:         clickHouseConnLimit(ctx, clickHouseReadConnsEnv, clickHouseReadConns),
		ReadOnlyMaxConns:     clickHouseConnLimit(ctx, clickHouseReadOnlyConnsEnv, clickHouseReadOnlyConns),
		MaxServerMemoryBytes: clickHouseMaxMemoryBytes(ctx, clickHouseMaxMemoryBytesEnv),
		MaxServerMemoryRatio: clickHouseMaxMemoryRatio(ctx, clickHouseMaxMemoryRatioEnv),
		ResourceLimits:       chdriver.DefaultResourceLimits(),
	}

	h, err := chdriver.Open(ctx, driverOpts)
	if err != nil {
		l.Warn("failed to initialize ClickHouse; ClickHouse dual-write disabled",
			"mode", mode.String(),
			"persist", opts.Persist,
			"dsn_configured", opts.ClickHouseDSN != "",
			"binary_path", opts.ClickHouseBinaryPath,
			"error", err,
		)
		return nil, nil
	}

	if h.ReadOnly == nil {
		l.Warn("ClickHouse remote/cloud mode running without --clickhouse-readonly-dsn; Insights queries are disabled until a dedicated read-only DSN (e.g. inngest_insights) is configured",
			"mode", h.Mode.String(),
		)
	}

	if !opts.ClickHouseSkipMigrations {
		if err := dbclickhouse.Migrate(ctx, h, dbclickhouse.MigrateOptions{}); err != nil {
			l.Warn("failed to migrate ClickHouse schema; ClickHouse dual-write disabled",
				"mode", h.Mode.String(),
				"database", h.Database,
				"error", err,
			)
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_ = h.Close(closeCtx)
			cancel()
			return nil, nil
		}
	}

	ins := chtracing.NewClickHouseInserter(
		h.Write,
		chtracing.WithAsyncInsert(h.Caps.UseAsyncInsert),
		chtracing.WithAliveCheck(h.Alive),
	)
	listenerOpts := []v3listener.Option{v3listener.WithBackendName("clickhouse")}
	if h.Caps.FlushInterval > 0 {
		listenerOpts = append(listenerOpts, v3listener.WithBatchInterval(h.Caps.FlushInterval))
	}
	baseListener := v3listener.NewWithInserter(ins, listenerOpts...)

	return &clickHouseListener{
		SyncLifecycleListener: baseListener,
		handle:                h,
	}, h
}

var _ v3listener.Closer = (*clickHouseListener)(nil)

// clickHouseListener wraps the tracing v3 batching listener so Close flushes
// pending batches and closes the ClickHouse driver handle (including stopping
// any managed subprocess).
type clickHouseListener struct {
	execution.SyncLifecycleListener
	handle *chdriver.Handle
}

func (l *clickHouseListener) Close(ctx context.Context) error {
	var err error
	if c, ok := l.SyncLifecycleListener.(v3listener.Closer); ok {
		err = c.Close(ctx)
	}
	return errors.Join(err, l.handle.Close(ctx))
}
