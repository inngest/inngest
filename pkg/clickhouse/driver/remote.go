package driver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

var (
	dsnUserInfoPassRe = regexp.MustCompile(`(://[^/@:\s]+):([^/@\s]*)@`)
	dsnQueryPassRe    = regexp.MustCompile(`(?i)([?&]password=)([^&\s]*)`)
)

func openRemote(ctx context.Context, opts Options, mode Mode) (*Handle, error) {
	if strings.TrimSpace(opts.DSN) == "" {
		return nil, fmt.Errorf("clickhouse: DSN is required for mode %s", mode)
	}

	isCloud := mode == ModeCloud
	baseOpts, err := parseDSN(opts.DSN, opts.Database, opts.TLSCACert, opts.TLSSkipVerify, mode)
	if err != nil {
		return nil, err
	}

	writeOpts := cloneClickHouseOptions(baseOpts)
	writeOpts.MaxOpenConns = opts.WriteMaxConns
	writeOpts.MaxIdleConns = min(opts.WriteMaxConns, 4)
	writeOpts.ConnMaxLifetime = time.Hour

	readOpts := cloneClickHouseOptions(baseOpts)
	readOpts.MaxOpenConns = opts.ReadMaxConns
	readOpts.MaxIdleConns = min(opts.ReadMaxConns, 4)
	readOpts.ConnMaxLifetime = time.Hour
	readOpts.Settings["json_type_escape_dots_in_keys"] = 1

	sqlOpts := cloneClickHouseOptions(baseOpts)
	sqlOpts.MaxOpenConns = 4
	sqlOpts.MaxIdleConns = 2

	var roOpts *clickhouse.Options
	if strings.TrimSpace(opts.ReadOnlyDSN) != "" {
		roOpts, err = parseDSN(opts.ReadOnlyDSN, baseOpts.Auth.Database, opts.TLSCACert, opts.TLSSkipVerify, mode)
		if err != nil {
			return nil, fmt.Errorf("clickhouse: parsing ReadOnlyDSN: %w", err)
		}
		applyReadOnlySettings(roOpts, opts.ResourceLimits)
		roOpts.MaxOpenConns = opts.ReadOnlyMaxConns
		roOpts.MaxIdleConns = min(opts.ReadOnlyMaxConns, 4)
		roOpts.ConnMaxLifetime = time.Hour
		roOpts.Settings["json_type_escape_dots_in_keys"] = 1
	}

	writeConn, err := clickhouse.Open(writeOpts)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: opening write connection: %s", redactError(err, opts.DSN))
	}

	readConn, err := clickhouse.Open(readOpts)
	if err != nil {
		_ = writeConn.Close()
		return nil, fmt.Errorf("clickhouse: opening read connection: %s", redactError(err, opts.DSN))
	}

	var roConn clickhouse.Conn
	if roOpts != nil {
		roConn, err = clickhouse.Open(roOpts)
		if err != nil {
			_ = readConn.Close()
			_ = writeConn.Close()
			return nil, fmt.Errorf("clickhouse: opening readonly connection: %s", redactError(err, opts.DSN, opts.ReadOnlyDSN))
		}
	}

	sqlDB := clickhouse.OpenDB(sqlOpts)

	closeAll := func() {
		if roConn != nil {
			_ = roConn.Close()
		}
		_ = readConn.Close()
		_ = writeConn.Close()
		_ = sqlDB.Close()
	}

	if isCloud {
		if err := pingWithWakeupRetry(ctx, writeConn.Ping, opts.StartupTimeout, defaultCloudInitialDelay); err != nil {
			closeAll()
			return nil, fmt.Errorf("clickhouse: write connection ping failed: %s", redactError(err, opts.DSN))
		}
		if roConn != nil {
			if err := pingWithWakeupRetry(ctx, roConn.Ping, opts.StartupTimeout, defaultCloudInitialDelay); err != nil {
				closeAll()
				return nil, fmt.Errorf("clickhouse: readonly connection ping failed: %s", redactError(err, opts.DSN, opts.ReadOnlyDSN))
			}
		}
	} else {
		pingCtx, cancel := context.WithTimeout(ctx, opts.StartupTimeout)
		err := writeConn.Ping(pingCtx)
		cancel()
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("clickhouse: ping failed: %s", redactError(err, opts.DSN))
		}

		if roConn != nil {
			roPingCtx, roCancel := context.WithTimeout(ctx, opts.StartupTimeout)
			err = roConn.Ping(roPingCtx)
			roCancel()
			if err != nil {
				closeAll()
				return nil, fmt.Errorf("clickhouse: readonly ping failed: %s", redactError(err, opts.DSN, opts.ReadOnlyDSN))
			}
		}
	}

	caps := Capabilities{
		UseAsyncInsert: isCloud,
		FlushInterval:  500 * time.Millisecond,
		IsLocal:        false,
	}
	if isCloud {
		caps.FlushInterval = 2 * time.Second
	}

	h := &Handle{
		Write:    writeConn,
		Read:     readConn,
		ReadOnly: roConn,
		SQLDB:    sqlDB,
		Database: baseOpts.Auth.Database,
		Mode:     mode,
		Caps:     caps,
	}
	if len(baseOpts.Addr) > 0 {
		if baseOpts.Protocol == clickhouse.HTTP {
			h.HTTPAddr = baseOpts.Addr[0]
		} else {
			h.TCPAddr = baseOpts.Addr[0]
		}
	}
	return h, nil
}

// parseDSN parses clickhouse://, clickhouses://, http://, and https:// DSNs
// via clickhouse.ParseDSN, normalizing TLS schemes and default ports according
// to mode and applying database and custom TLS overrides.
func parseDSN(rawDSN, dbOverride, tlsCACert string, tlsSkipVerify bool, mode Mode) (*clickhouse.Options, error) {
	normalized, err := normalizeDSN(rawDSN, mode)
	if err != nil {
		return nil, err
	}

	chOpts, err := clickhouse.ParseDSN(normalized)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: parsing DSN %q: %s", redactDSN(rawDSN), redactError(err, rawDSN, normalized))
	}

	if dbOverride != "" {
		chOpts.Auth.Database = dbOverride
	} else if chOpts.Auth.Database == "" {
		chOpts.Auth.Database = defaultDatabase
	}

	if err := configureTLS(chOpts, tlsCACert, tlsSkipVerify); err != nil {
		return nil, err
	}

	if mode == ModeCloud {
		applyCloudOptions(chOpts)
	}

	if chOpts.Settings == nil {
		chOpts.Settings = make(clickhouse.Settings)
	}
	return chOpts, nil
}

func normalizeDSN(rawDSN string, mode Mode) (string, error) {
	trimmed := strings.TrimSpace(rawDSN)
	u, err := url.Parse(trimmed)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			return "", fmt.Errorf("clickhouse: invalid DSN %q: %s", redactDSN(trimmed), redactError(urlErr.Err, trimmed))
		}
		return "", fmt.Errorf("clickhouse: invalid DSN %q: %s", redactDSN(trimmed), redactError(err, trimmed))
	}
	if u.Host == "" {
		return "", fmt.Errorf("clickhouse: DSN %q must include a host", redactDSN(trimmed))
	}

	isCloud := mode == ModeCloud
	scheme := strings.ToLower(u.Scheme)
	var defaultPort string
	var forceSecure bool
	switch scheme {
	case "clickhouse":
		if isCloud {
			defaultPort = "9440"
			forceSecure = true
		} else {
			defaultPort = "9000"
		}
	case "clickhouses":
		u.Scheme = "clickhouse"
		defaultPort = "9440"
		forceSecure = true
	case "http":
		if isCloud {
			u.Scheme = "https"
			defaultPort = "8443"
			forceSecure = true
		} else {
			defaultPort = "8123"
		}
	case "https":
		defaultPort = "8443"
		forceSecure = true
	default:
		return "", fmt.Errorf("clickhouse: unsupported DSN scheme %q in %q (expected clickhouse, clickhouses, http, or https)", u.Scheme, redactDSN(trimmed))
	}

	// Ensure every comma-separated host has a port so clickhouse-go dials
	// cleanly even when callers omit the default port.
	hosts := strings.Split(u.Host, ",")
	for i, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(h); err != nil {
			hosts[i] = net.JoinHostPort(strings.Trim(h, "[]"), defaultPort)
		}
	}
	u.Host = strings.Join(hosts, ",")

	if forceSecure {
		q := u.Query()
		q.Set("secure", "true")
		u.RawQuery = q.Encode()
	}

	return u.String(), nil
}

// redactDSN strips passwords from both userinfo and query parameters so DSNs
// can safely appear in error messages and logs even when url.Parse fails.
func redactDSN(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil {
		if u.RawQuery != "" {
			q := u.Query()
			changed := false
			for k := range q {
				if strings.EqualFold(k, "password") {
					q.Set(k, "REDACTED")
					changed = true
				}
			}
			if changed {
				u.RawQuery = q.Encode()
			}
		}
		if u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				u.User = url.UserPassword(u.User.Username(), "REDACTED")
			}
		}
		return u.String()
	}
	s := dsnUserInfoPassRe.ReplaceAllString(trimmed, "${1}:REDACTED@")
	s = dsnQueryPassRe.ReplaceAllString(s, "${1}REDACTED")
	return s
}

// redactError ensures credentials from any provided DSN strings never leak into
// formatted error text (including errors returned by url.Parse or dialers).
func redactError(err error, rawDSNs ...string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		msg = strings.ReplaceAll(msg, urlErr.URL, redactDSN(urlErr.URL))
	}
	for _, raw := range rawDSNs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, trimmed, redactDSN(trimmed))
		for _, m := range dsnUserInfoPassRe.FindAllStringSubmatch(trimmed, -1) {
			if len(m) >= 3 && m[2] != "" {
				msg = strings.ReplaceAll(msg, m[2], "REDACTED")
				if unescaped, decErr := url.QueryUnescape(m[2]); decErr == nil && unescaped != "" {
					msg = strings.ReplaceAll(msg, unescaped, "REDACTED")
				}
			}
		}
		for _, m := range dsnQueryPassRe.FindAllStringSubmatch(trimmed, -1) {
			if len(m) >= 3 && m[2] != "" {
				msg = strings.ReplaceAll(msg, m[2], "REDACTED")
				if unescaped, decErr := url.QueryUnescape(m[2]); decErr == nil && unescaped != "" {
					msg = strings.ReplaceAll(msg, unescaped, "REDACTED")
				}
			}
		}
	}
	msg = dsnUserInfoPassRe.ReplaceAllString(msg, "${1}:REDACTED@")
	msg = dsnQueryPassRe.ReplaceAllString(msg, "${1}REDACTED")
	return msg
}

func configureTLS(chOpts *clickhouse.Options, tlsCACert string, tlsSkipVerify bool) error {
	if tlsCACert == "" && !tlsSkipVerify {
		return nil
	}
	if chOpts.TLS == nil {
		chOpts.TLS = &tls.Config{}
	}
	if tlsSkipVerify {
		chOpts.TLS.InsecureSkipVerify = true
	}
	if tlsCACert != "" {
		var pemBytes []byte
		if strings.Contains(tlsCACert, "-----BEGIN") {
			pemBytes = []byte(tlsCACert)
		} else {
			var err error
			pemBytes, err = os.ReadFile(tlsCACert)
			if err != nil {
				return fmt.Errorf("clickhouse: reading TLS CA cert %q: %w", tlsCACert, err)
			}
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return errors.New("clickhouse: failed to parse TLS CA certificate PEM")
		}
		chOpts.TLS.RootCAs = pool
	}
	return nil
}

// applyReadOnlySettings attaches defense-in-depth connection-level read-only
// and resource-limit defaults. In remote/cloud deployments, operators should
// still bind the read-only ClickHouse user to a server-side settings profile
// with CONSTRAINTS ... MAX so per-query SETTINGS cannot raise these bounds
// (the Insights SQL transpiler also rejects SETTINGS clauses).
func applyReadOnlySettings(chOpts *clickhouse.Options, limits ResourceLimits) {
	limits = limits.withDefaults()
	if chOpts.Settings == nil {
		chOpts.Settings = make(clickhouse.Settings)
	}
	chOpts.Settings["readonly"] = 2
	chOpts.Settings["max_execution_time"] = limits.MaxExecutionTimeSec
	chOpts.Settings["max_memory_usage"] = limits.MaxMemoryUsageBytes
	chOpts.Settings["max_result_rows"] = limits.MaxResultRows
	chOpts.Settings["max_result_bytes"] = limits.MaxResultBytes
	chOpts.Settings["max_rows_to_read"] = limits.MaxRowsToRead
	chOpts.Settings["max_bytes_to_read"] = limits.MaxBytesToRead
	chOpts.Settings["max_threads"] = limits.MaxThreads
}

func cloneClickHouseOptions(src *clickhouse.Options) *clickhouse.Options {
	cp := *src
	if src.Addr != nil {
		cp.Addr = append([]string(nil), src.Addr...)
	}
	if src.TLS != nil {
		cp.TLS = src.TLS.Clone()
	}
	if src.Compression != nil {
		comp := *src.Compression
		cp.Compression = &comp
	}
	cp.Settings = make(clickhouse.Settings, len(src.Settings))
	for k, v := range src.Settings {
		cp.Settings[k] = v
	}
	if src.HttpHeaders != nil {
		cp.HttpHeaders = make(map[string]string, len(src.HttpHeaders))
		for k, v := range src.HttpHeaders {
			cp.HttpHeaders[k] = v
		}
	}
	return &cp
}
