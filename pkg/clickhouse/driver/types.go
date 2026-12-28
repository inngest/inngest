package driver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// Mode controls how the ClickHouse driver obtains a server connection.
type Mode int

const (
	// ModeAuto selects ModeSubprocess when Options.DSN is empty, ModeCloud when
	// Options.DSN targets ClickHouse Cloud (*.clickhouse.cloud), and ModeRemote
	// for any other DSN.
	ModeAuto Mode = iota
	// ModeSubprocess runs a managed local `clickhouse server` child process.
	ModeSubprocess
	// ModeRemote connects to a self-hosted or Docker ClickHouse server via DSN.
	ModeRemote
	// ModeCloud connects to ClickHouse Cloud via DSN with TLS 1.2+, LZ4
	// compression, async inserts, and scale-to-zero wakeup retries.
	ModeCloud
)

// String returns the canonical lowercase name for m.
func (m Mode) String() string {
	switch m {
	case ModeAuto:
		return "auto"
	case ModeSubprocess:
		return "subprocess"
	case ModeRemote:
		return "remote"
	case ModeCloud:
		return "cloud"
	default:
		return fmt.Sprintf("unknown(%d)", int(m))
	}
}

// ParseMode parses a mode name ("", "auto", "subprocess", "remote", "cloud").
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return ModeAuto, nil
	case "subprocess":
		return ModeSubprocess, nil
	case "remote":
		return ModeRemote, nil
	case "cloud":
		return ModeCloud, nil
	default:
		return ModeAuto, fmt.Errorf("clickhouse: invalid mode %q (expected auto, subprocess, remote, or cloud)", s)
	}
}

// ResourceLimits bounds read-only / Insights query execution.
type ResourceLimits struct {
	MaxExecutionTimeSec int
	MaxMemoryUsageBytes uint64
	MaxResultRows       uint64
	MaxResultBytes      uint64
	MaxRowsToRead       uint64
	MaxBytesToRead      uint64
	MaxThreads          uint64
}

// DefaultResourceLimits returns conservative defaults for read-only queries.
func DefaultResourceLimits() ResourceLimits {
	return ResourceLimits{
		MaxExecutionTimeSec: 30,
		MaxMemoryUsageBytes: 2 << 30,    // 2 GiB
		MaxResultRows:       100_000,    // 100k rows
		MaxResultBytes:      128 << 20,  // 128 MiB
		MaxRowsToRead:       10_000_000, // 10M rows
		MaxBytesToRead:      1 << 30,    // 1 GiB
		MaxThreads:          4,
	}
}

func (r ResourceLimits) withDefaults() ResourceLimits {
	def := DefaultResourceLimits()
	if r.MaxExecutionTimeSec <= 0 {
		r.MaxExecutionTimeSec = def.MaxExecutionTimeSec
	}
	if r.MaxMemoryUsageBytes == 0 {
		r.MaxMemoryUsageBytes = def.MaxMemoryUsageBytes
	}
	if r.MaxResultRows == 0 {
		r.MaxResultRows = def.MaxResultRows
	}
	if r.MaxResultBytes == 0 {
		r.MaxResultBytes = def.MaxResultBytes
	}
	if r.MaxRowsToRead == 0 {
		r.MaxRowsToRead = def.MaxRowsToRead
	}
	if r.MaxBytesToRead == 0 {
		r.MaxBytesToRead = def.MaxBytesToRead
	}
	if r.MaxThreads == 0 {
		r.MaxThreads = def.MaxThreads
	}
	return r
}

const (
	defaultDatabase         = "inngest"
	defaultWriteMaxConns    = 16
	defaultReadMaxConns     = 8
	defaultReadOnlyMaxConns = 8
	defaultStartupTimeout   = 30 * time.Second
)

// Options configures Open.
type Options struct {
	Mode             Mode
	BinaryPath       string
	StateDir         string
	Persist          bool
	DSN              string
	ReadOnlyDSN      string
	Database         string
	TLSCACert        string
	TLSSkipVerify    bool
	WriteMaxConns        int
	ReadMaxConns         int
	ReadOnlyMaxConns     int
	ResourceLimits       ResourceLimits
	StartupTimeout       time.Duration
	MaxServerMemoryBytes uint64
	MaxServerMemoryRatio float64
}

func (o Options) withDefaults() Options {
	if o.WriteMaxConns <= 0 {
		o.WriteMaxConns = defaultWriteMaxConns
	}
	if o.ReadMaxConns <= 0 {
		o.ReadMaxConns = defaultReadMaxConns
	}
	if o.ReadOnlyMaxConns <= 0 {
		o.ReadOnlyMaxConns = defaultReadOnlyMaxConns
	}
	if o.StartupTimeout <= 0 {
		o.StartupTimeout = defaultStartupTimeout
	}
	o.ResourceLimits = o.ResourceLimits.withDefaults()
	return o
}

// Capabilities describes operational characteristics of an opened Handle.
type Capabilities struct {
	UseAsyncInsert bool
	FlushInterval  time.Duration
	IsLocal        bool
}

// Handle bundles the ClickHouse connections, metadata, and lifecycle controls
// for an active driver session.
//
// ReadOnly is always populated in ModeSubprocess (bound to the restricted
// `inngest_insights` user). In ModeRemote / ModeCloud it is populated only
// when Options.ReadOnlyDSN is provided; when nil, callers must treat Insights
// SQL execution as disabled rather than falling back to Write or Read.
type Handle struct {
	Write    clickhouse.Conn
	Read     clickhouse.Conn
	ReadOnly clickhouse.Conn
	SQLDB    *sql.DB
	Database string
	Mode     Mode
	Caps     Capabilities
	TCPAddr   string
	HTTPAddr  string
	DataDir   string
	ConfigDir string

	closeOnce sync.Once
	closed    atomic.Bool
	closeErr  error
	closeFn   func(context.Context) error
	aliveFn   func() bool
}

// Alive reports whether the handle's underlying ClickHouse backend is still
// running. For managed subprocesses this returns false once the subprocess
// exits; for remote/cloud handles it returns true until Close is called.
func (h *Handle) Alive() bool {
	if h == nil || h.Write == nil || h.closed.Load() {
		return false
	}
	if h.aliveFn != nil {
		return h.aliveFn()
	}
	return true
}

// CancelQuery cancels a running query by query_id on the Write connection.
func (h *Handle) CancelQuery(ctx context.Context, queryID string) error {
	if h == nil || h.Write == nil {
		return errors.New("clickhouse: handle is not initialized")
	}
	if strings.TrimSpace(queryID) == "" {
		return errors.New("clickhouse: query_id must not be empty")
	}
	pctx := clickhouse.Context(ctx, clickhouse.WithParameters(clickhouse.Parameters{
		"id": queryID,
	}))
	if err := h.Write.Exec(pctx, "KILL QUERY WHERE query_id = {id:String} SYNC"); err != nil {
		return fmt.Errorf("clickhouse: cancelling query %q: %w", queryID, err)
	}
	return nil
}

// Close closes all connections and shuts down any managed subprocess.
// Close is safe to call multiple times.
func (h *Handle) Close(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.closeOnce.Do(func() {
		h.closed.Store(true)
		var errs []error
		if h.ReadOnly != nil {
			if err := h.ReadOnly.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close readonly conn: %w", err))
			}
		}
		if h.Read != nil {
			if err := h.Read.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close read conn: %w", err))
			}
		}
		if h.Write != nil {
			if err := h.Write.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close write conn: %w", err))
			}
		}
		if h.SQLDB != nil {
			if err := h.SQLDB.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close sql db: %w", err))
			}
		}
		if h.closeFn != nil {
			if err := h.closeFn(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		h.closeErr = errors.Join(errs...)
	})
	return h.closeErr
}

// validateIdentifier ensures a ClickHouse database identifier contains only
// safe ASCII identifier characters before interpolating it into DDL.
func validateIdentifier(name string) error {
	if name == "" {
		return errors.New("clickhouse: database name must not be empty")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return fmt.Errorf("clickhouse: invalid database identifier %q", name)
		}
		if !isLetter && !isDigit {
			return fmt.Errorf("clickhouse: invalid database identifier %q", name)
		}
	}
	return nil
}
