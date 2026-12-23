package driver

import (
	"context"
	"fmt"
	"strings"
)

// ResolveMode resolves ModeAuto based on whether DSN is set and whether it
// targets ClickHouse Cloud.
func ResolveMode(mode Mode, dsn string) Mode {
	if mode != ModeAuto {
		return mode
	}
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return ModeSubprocess
	}
	if isCloudDSN(trimmed) {
		return ModeCloud
	}
	return ModeRemote
}

// Open opens a ClickHouse Handle according to opts.Mode (defaulting to
// ModeAuto).
func Open(ctx context.Context, opts Options) (*Handle, error) {
	opts = opts.withDefaults()
	opts.DSN = strings.TrimSpace(opts.DSN)
	opts.ReadOnlyDSN = strings.TrimSpace(opts.ReadOnlyDSN)
	resolved := ResolveMode(opts.Mode, opts.DSN)

	switch resolved {
	case ModeSubprocess:
		return openSubprocess(ctx, opts)
	case ModeRemote, ModeCloud:
		return openRemote(ctx, opts, resolved)
	default:
		return nil, fmt.Errorf("clickhouse: unsupported mode %v", resolved)
	}
}
