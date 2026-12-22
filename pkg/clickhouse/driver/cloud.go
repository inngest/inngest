package driver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

const (
	cloudHostSuffix          = ".clickhouse.cloud"
	defaultCloudInitialDelay = 250 * time.Millisecond
	maxCloudBackoff          = 5 * time.Second
)

// isCloudHost reports whether host (with or without port) targets ClickHouse Cloud.
func isCloudHost(hostport string) bool {
	host := strings.TrimSpace(hostport)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return strings.HasSuffix(host, cloudHostSuffix)
}

// isCloudDSN inspects the host(s) of a ClickHouse DSN and returns true when
// any host ends in .clickhouse.cloud.
func isCloudDSN(rawDSN string) bool {
	trimmed := strings.TrimSpace(rawDSN)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return false
	}
	for _, h := range strings.Split(u.Host, ",") {
		if isCloudHost(h) {
			return true
		}
	}
	return false
}

// applyCloudOptions enforces ClickHouse Cloud transport defaults: TLS 1.2+ and
// LZ4 compression.
func applyCloudOptions(chOpts *clickhouse.Options) {
	if chOpts.TLS == nil {
		chOpts.TLS = &tls.Config{}
	}
	if chOpts.TLS.MinVersion < tls.VersionTLS12 {
		chOpts.TLS.MinVersion = tls.VersionTLS12
	}
	if chOpts.Compression == nil || chOpts.Compression.Method == clickhouse.CompressionNone {
		chOpts.Compression = &clickhouse.Compression{
			Method: clickhouse.CompressionLZ4,
		}
	}
}

// pingWithWakeupRetry retries pingFn with exponential backoff up to timeout to
// tolerate ClickHouse Cloud scale-to-zero cold wakeups. Server-side ClickHouse
// exceptions (e.g., authentication failure 516, unknown database 81, syntax or
// permission errors) fail fast immediately without waiting for timeout.
func pingWithWakeupRetry(
	ctx context.Context,
	pingFn func(context.Context) error,
	timeout time.Duration,
	initialBackoff time.Duration,
) error {
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	if initialBackoff <= 0 {
		initialBackoff = defaultCloudInitialDelay
	}

	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	backoff := initialBackoff
	var lastErr error
	for attempt := 0; ; attempt++ {
		err := pingFn(deadlineCtx)
		if err == nil {
			return nil
		}
		lastErr = err

		// ClickHouse server exceptions mean the cluster is already awake and
		// rejected the request (bad credentials, unknown DB, permissions, etc.).
		var chErr *clickhouse.Exception
		if errors.As(err, &chErr) {
			return fmt.Errorf("clickhouse cloud ping failed: %w", err)
		}

		if ctx.Err() != nil || deadlineCtx.Err() != nil {
			return fmt.Errorf("clickhouse cloud wakeup failed after %d attempt(s): %w", attempt+1, lastErr)
		}

		timer := time.NewTimer(backoff)
		select {
		case <-deadlineCtx.Done():
			timer.Stop()
			return fmt.Errorf("clickhouse cloud wakeup timed out after %d attempt(s): %w", attempt+1, lastErr)
		case <-timer.C:
		}

		backoff *= 2
		if backoff > maxCloudBackoff {
			backoff = maxCloudBackoff
		}
	}
}
