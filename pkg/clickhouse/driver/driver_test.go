package driver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

func TestParseModeAndString(t *testing.T) {
	cases := []struct {
		in      string
		want    Mode
		wantStr string
		wantErr bool
	}{
		{"", ModeAuto, "auto", false},
		{"auto", ModeAuto, "auto", false},
		{"  AUTO ", ModeAuto, "auto", false},
		{"subprocess", ModeSubprocess, "subprocess", false},
		{"remote", ModeRemote, "remote", false},
		{"cloud", ModeCloud, "cloud", false},
		{"CLOUD", ModeCloud, "cloud", false},
		{"invalid", ModeAuto, "", true},
	}

	for _, tc := range cases {
		got, err := ParseMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseMode(%q): expected error, got %v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseMode(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseMode(%q) = %v, want %v", tc.in, got, tc.want)
		}
		if got.String() != tc.wantStr {
			t.Errorf("Mode(%v).String() = %q, want %q", got, got.String(), tc.wantStr)
		}
	}
}

func TestResolveMode(t *testing.T) {
	cases := []struct {
		name string
		mode Mode
		dsn  string
		want Mode
	}{
		{"auto empty dsn", ModeAuto, "", ModeSubprocess},
		{"auto whitespace dsn", ModeAuto, "   ", ModeSubprocess},
		{"auto localhost native", ModeAuto, "clickhouse://localhost:9000/inngest", ModeRemote},
		{"auto self-hosted http", ModeAuto, "http://ch.internal:8123/inngest", ModeRemote},
		{"auto cloud native", ModeAuto, "clickhouses://default:secret@abc123.us-east-1.aws.clickhouse.cloud:9440/inngest", ModeCloud},
		{"auto cloud https", ModeAuto, "https://default:secret@abc123.eu-west-1.aws.clickhouse.cloud:8443/inngest", ModeCloud},
		{"auto cloud trailing newline", ModeAuto, "  clickhouse://default:secret@abc123.us-east-1.aws.clickhouse.cloud/inngest\n", ModeCloud},
		{"explicit subprocess wins", ModeSubprocess, "clickhouse://localhost:9000/inngest", ModeSubprocess},
		{"explicit remote overrides cloud host", ModeRemote, "https://abc.clickhouse.cloud:8443/inngest", ModeRemote},
		{"explicit cloud overrides custom host", ModeCloud, "clickhouses://ch.custom.dev:9440/inngest", ModeCloud},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveMode(tc.mode, tc.dsn); got != tc.want {
				t.Fatalf("ResolveMode(%v, %q) = %v, want %v", tc.mode, tc.dsn, got, tc.want)
			}
		})
	}
}

func TestIsCloudDSN(t *testing.T) {
	yes := []string{
		"clickhouses://u:p@svc.us-east-1.aws.clickhouse.cloud:9440/db",
		"https://u:p@SVC.US-WEST-2.AWS.CLICKHOUSE.CLOUD/db",
		"clickhouse://a.clickhouse.cloud.:9440/db?secure=true",
		"clickhouses://host1.local:9440,svc.clickhouse.cloud:9440/db",
		"  clickhouse://u:p@svc.us-east-1.aws.clickhouse.cloud/db\n",
		"\thttp://u:p@svc.us-east-1.aws.clickhouse.cloud/db\r\n",
	}
	for _, dsn := range yes {
		if !isCloudDSN(dsn) {
			t.Errorf("isCloudDSN(%q) = false, want true", dsn)
		}
	}

	no := []string{
		"",
		"clickhouse://localhost:9000/inngest",
		"https://clickhouse.cloud.evil.com:8443/inngest",
		"http://myclickhouse.cloud:8123/inngest",
	}
	for _, dsn := range no {
		if isCloudDSN(dsn) {
			t.Errorf("isCloudDSN(%q) = true, want false", dsn)
		}
	}
}

func generateSelfSignedCertPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-ca"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
		KeyUsage:     x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("creating cert: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestParseDSN(t *testing.T) {
	t.Run("native clickhouse with default port and default db", func(t *testing.T) {
		opts, err := parseDSN("clickhouse://alice:pw@db.local", "", "", false, ModeRemote)
		if err != nil {
			t.Fatalf("parseDSN: %v", err)
		}
		if opts.Protocol != clickhouse.Native {
			t.Fatalf("Protocol = %v, want Native", opts.Protocol)
		}
		if len(opts.Addr) != 1 || opts.Addr[0] != "db.local:9000" {
			t.Fatalf("Addr = %v, want [db.local:9000]", opts.Addr)
		}
		if opts.Auth.Username != "alice" || opts.Auth.Password != "pw" {
			t.Fatalf("unexpected auth: %+v", opts.Auth)
		}
		if opts.Auth.Database != "inngest" {
			t.Fatalf("Database = %q, want inngest", opts.Auth.Database)
		}
		if opts.TLS != nil {
			t.Fatalf("expected nil TLS for plain clickhouse://")
		}
	})

	t.Run("clickhouses enables TLS and default port 9440", func(t *testing.T) {
		opts, err := parseDSN("clickhouses://alice:pw@db.local/custom", "", "", false, ModeRemote)
		if err != nil {
			t.Fatalf("parseDSN: %v", err)
		}
		if opts.Protocol != clickhouse.Native {
			t.Fatalf("Protocol = %v, want Native", opts.Protocol)
		}
		if len(opts.Addr) != 1 || opts.Addr[0] != "db.local:9440" {
			t.Fatalf("Addr = %v, want [db.local:9440]", opts.Addr)
		}
		if opts.Auth.Database != "custom" {
			t.Fatalf("Database = %q, want custom", opts.Auth.Database)
		}
		if opts.TLS == nil {
			t.Fatal("expected non-nil TLS for clickhouses://")
		}
	})

	t.Run("http and https schemes", func(t *testing.T) {
		httpOpts, err := parseDSN("http://u:p@ch.local/app", "override_db", "", false, ModeRemote)
		if err != nil {
			t.Fatalf("parseDSN http: %v", err)
		}
		if httpOpts.Protocol != clickhouse.HTTP {
			t.Fatalf("Protocol = %v, want HTTP", httpOpts.Protocol)
		}
		if httpOpts.Addr[0] != "ch.local:8123" {
			t.Fatalf("Addr = %v, want [ch.local:8123]", httpOpts.Addr)
		}
		if httpOpts.Auth.Database != "override_db" {
			t.Fatalf("Database = %q, want override_db", httpOpts.Auth.Database)
		}

		httpsOpts, err := parseDSN("https://u:p@ch.local/app", "", "", false, ModeRemote)
		if err != nil {
			t.Fatalf("parseDSN https: %v", err)
		}
		if httpsOpts.Protocol != clickhouse.HTTP {
			t.Fatalf("Protocol = %v, want HTTP", httpsOpts.Protocol)
		}
		if httpsOpts.Addr[0] != "ch.local:8443" {
			t.Fatalf("Addr = %v, want [ch.local:8443]", httpsOpts.Addr)
		}
		if httpsOpts.TLS == nil {
			t.Fatal("expected non-nil TLS for https://")
		}

		// clickhouses:// and https:// must ignore explicit secure=false downgrade.
		for _, raw := range []string{
			"clickhouses://default:pw@ch.example.com/inngest?secure=false",
			"https://default:pw@ch.example.com/inngest?secure=false",
		} {
			o, err := parseDSN(raw, "", "", false, ModeRemote)
			if err != nil {
				t.Fatalf("parseDSN(%q): %v", raw, err)
			}
			if o.TLS == nil {
				t.Fatalf("expected non-nil TLS for %q even with secure=false", raw)
			}
		}
	})

	t.Run("cloud enforces secure ports 9440/8443, TLS 1.2+, and LZ4 compression", func(t *testing.T) {
		nativeOpts, err := parseDSN("clickhouse://default:pw@svc.us-east-1.aws.clickhouse.cloud/inngest?secure=false", "", "", false, ModeCloud)
		if err != nil {
			t.Fatalf("parseDSN cloud native: %v", err)
		}
		if nativeOpts.Protocol != clickhouse.Native {
			t.Fatalf("Protocol = %v, want Native", nativeOpts.Protocol)
		}
		if len(nativeOpts.Addr) != 1 || nativeOpts.Addr[0] != "svc.us-east-1.aws.clickhouse.cloud:9440" {
			t.Fatalf("Addr = %v, want [svc.us-east-1.aws.clickhouse.cloud:9440]", nativeOpts.Addr)
		}
		if nativeOpts.TLS == nil || nativeOpts.TLS.MinVersion != tls.VersionTLS12 {
			t.Fatalf("expected TLS MinVersion 1.2, got %+v", nativeOpts.TLS)
		}
		if nativeOpts.Compression == nil || nativeOpts.Compression.Method != clickhouse.CompressionLZ4 {
			t.Fatalf("expected LZ4 compression, got %+v", nativeOpts.Compression)
		}

		httpOpts, err := parseDSN("http://default:pw@svc.us-east-1.aws.clickhouse.cloud/inngest", "", "", false, ModeCloud)
		if err != nil {
			t.Fatalf("parseDSN cloud http: %v", err)
		}
		if httpOpts.Protocol != clickhouse.HTTP {
			t.Fatalf("Protocol = %v, want HTTP", httpOpts.Protocol)
		}
		if len(httpOpts.Addr) != 1 || httpOpts.Addr[0] != "svc.us-east-1.aws.clickhouse.cloud:8443" {
			t.Fatalf("Addr = %v, want [svc.us-east-1.aws.clickhouse.cloud:8443]", httpOpts.Addr)
		}
		if httpOpts.TLS == nil || httpOpts.TLS.MinVersion != tls.VersionTLS12 {
			t.Fatalf("expected TLS MinVersion 1.2 for cloud HTTP, got %+v", httpOpts.TLS)
		}
	})

	t.Run("custom TLS CA cert inline and file + skip verify", func(t *testing.T) {
		certPEM := generateSelfSignedCertPEM(t)
		opts, err := parseDSN("clickhouses://u:p@ch.local:9440/inngest", "", certPEM, true, ModeRemote)
		if err != nil {
			t.Fatalf("parseDSN inline cert: %v", err)
		}
		if opts.TLS == nil || opts.TLS.RootCAs == nil || !opts.TLS.InsecureSkipVerify {
			t.Fatalf("expected RootCAs and InsecureSkipVerify, got %+v", opts.TLS)
		}

		certPath := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(certPath, []byte(certPEM), 0o600); err != nil {
			t.Fatal(err)
		}
		opts2, err := parseDSN("clickhouses://u:p@ch.local:9440/inngest", "", certPath, false, ModeRemote)
		if err != nil {
			t.Fatalf("parseDSN cert file: %v", err)
		}
		if opts2.TLS == nil || opts2.TLS.RootCAs == nil || opts2.TLS.InsecureSkipVerify {
			t.Fatalf("unexpected TLS config from cert file: %+v", opts2.TLS)
		}

		if _, err := parseDSN("clickhouses://u:p@ch.local:9440/inngest", "", "-----BEGIN CERTIFICATE-----\ninvalid\n-----END CERTIFICATE-----", false, ModeRemote); err == nil {
			t.Fatal("expected error for invalid PEM")
		}
	})

	t.Run("unsupported scheme and parse errors never leak passwords", func(t *testing.T) {
		const secret = "s3cr3t-P@ssw0rd-999"
		badDSNs := []string{
			"postgres://alice:" + secret + "@localhost:5432/db",
			"clickhouse://alice:" + secret + "@host:badport/db",
			"clickhouse://alice:" + secret + "@host\x7f/db",
			"clickhouse://alice:prefix@" + secret + "%zz@host:9000/db",
			"clickhouse://alice@host:9000/db?password=" + secret + "&dial_timeout=notaduration",
		}
		for _, dsn := range badDSNs {
			_, err := parseDSN(dsn, "", "", false, ModeRemote)
			if err == nil {
				t.Errorf("parseDSN(%q): expected error", dsn)
				continue
			}
			for _, forbidden := range []string{secret, "prefix", "alice"} {
				if strings.Contains(err.Error(), forbidden) {
					t.Errorf("error leaked %q for %q: %v", forbidden, dsn, err)
				}
			}
		}
	})
}

func TestApplyReadOnlySettings(t *testing.T) {
	chOpts := &clickhouse.Options{}
	limits := ResourceLimits{
		MaxExecutionTimeSec: 15,
		MaxMemoryUsageBytes: 512 << 20,
		MaxResultRows:       5000,
		MaxResultBytes:      16 << 20,
	}
	applyReadOnlySettings(chOpts, limits)

	if chOpts.Settings["readonly"] != 2 {
		t.Fatalf("readonly = %v, want 2", chOpts.Settings["readonly"])
	}
	if chOpts.Settings["max_execution_time"] != 15 {
		t.Fatalf("max_execution_time = %v, want 15", chOpts.Settings["max_execution_time"])
	}
	if chOpts.Settings["max_memory_usage"] != uint64(512<<20) {
		t.Fatalf("max_memory_usage = %v", chOpts.Settings["max_memory_usage"])
	}
	if chOpts.Settings["max_result_rows"] != uint64(5000) {
		t.Fatalf("max_result_rows = %v", chOpts.Settings["max_result_rows"])
	}
	if chOpts.Settings["max_result_bytes"] != uint64(16<<20) {
		t.Fatalf("max_result_bytes = %v", chOpts.Settings["max_result_bytes"])
	}
}

func TestPingWithWakeupRetry(t *testing.T) {
	t.Run("succeeds after transient failures", func(t *testing.T) {
		attempts := 0
		err := pingWithWakeupRetry(context.Background(), func(ctx context.Context) error {
			attempts++
			if attempts < 3 {
				return errors.New("service waking up")
			}
			return nil
		}, 2*time.Second, 5*time.Millisecond)
		if err != nil {
			t.Fatalf("expected wakeup success, got %v", err)
		}
		if attempts != 3 {
			t.Fatalf("attempts = %d, want 3", attempts)
		}
	})

	t.Run("fails fast on ClickHouse server Exception", func(t *testing.T) {
		attempts := 0
		start := time.Now()
		authErr := &clickhouse.Exception{Code: 516, Name: "AUTHENTICATION_FAILED", Message: "bad password"}
		err := pingWithWakeupRetry(context.Background(), func(ctx context.Context) error {
			attempts++
			return fmt.Errorf("wrapped: %w", authErr)
		}, 5*time.Second, 100*time.Millisecond)
		if err == nil {
			t.Fatal("expected auth error")
		}
		if attempts != 1 {
			t.Fatalf("expected fail-fast in 1 attempt, got %d", attempts)
		}
		if time.Since(start) > 500*time.Millisecond {
			t.Fatalf("expected fail-fast, took %s", time.Since(start))
		}
	})

	t.Run("fails when timeout expires", func(t *testing.T) {
		err := pingWithWakeupRetry(context.Background(), func(ctx context.Context) error {
			return errors.New("still asleep")
		}, 40*time.Millisecond, 10*time.Millisecond)
		if err == nil {
			t.Fatal("expected timeout error")
		}
	})
}

func TestRenderConfigAndUsersXML(t *testing.T) {
	cfgXML, err := renderServerConfigXML(serverConfigParams{
		HTTPPort:        18123,
		TCPPort:         19000,
		DataPath:        "/tmp/ch/data/",
		TmpPath:         "/tmp/ch/tmp/",
		UserFilesPath:   "/tmp/ch/user_files/",
		FormatSchemas:   "/tmp/ch/format_schemas/",
		LogPath:         "/tmp/ch/logs/clickhouse-server.log",
		ErrorLogPath:    "/tmp/ch/logs/clickhouse-server.err.log",
		UsersXMLPath:    "/tmp/ch/users.xml",
		LocalAccessPath: "/tmp/ch/access/",
	})
	if err != nil {
		t.Fatalf("renderServerConfigXML: %v", err)
	}
	var parsed any
	if err := xml.Unmarshal([]byte(cfgXML), &parsed); err != nil {
		t.Fatalf("generated config.xml is not valid XML: %v\n%s", err, cfgXML)
	}
	if strings.Contains(cfgXML, "<max_server_memory_usage>") {
		t.Errorf("default config.xml should scale from RAM ratio instead of hardcoding max_server_memory_usage")
	}
	for _, want := range []string{
		"<listen_host>127.0.0.1</listen_host>",
		"<http_port>18123</http_port>",
		"<tcp_port>19000</tcp_port>",
		"<mark_cache_size>67108864</mark_cache_size>",
		"<max_server_memory_usage_to_ram_ratio>0.5</max_server_memory_usage_to_ram_ratio>",
		`<query_log remove="remove"/>`,
		`<trace_log remove="remove"/>`,
		`<metric_log remove="remove"/>`,
		`<asynchronous_metric_log remove="remove"/>`,
		`<part_log remove="remove"/>`,
		`<opentelemetry_span_log remove="remove"/>`,
		"<local_directory>",
	} {
		if !strings.Contains(cfgXML, want) {
			t.Errorf("config.xml missing %q", want)
		}
	}

	customRatioXML, err := renderServerConfigXML(serverConfigParams{
		HTTPPort:             18123,
		TCPPort:              19000,
		MaxServerMemoryRatio: 0.25,
	})
	if err != nil {
		t.Fatalf("renderServerConfigXML(custom ratio): %v", err)
	}
	if !strings.Contains(customRatioXML, "<max_server_memory_usage_to_ram_ratio>0.25</max_server_memory_usage_to_ram_ratio>") {
		t.Errorf("custom ratio config.xml missing 0.25 ratio:\n%s", customRatioXML)
	}

	explicitBytesXML, err := renderServerConfigXML(serverConfigParams{
		HTTPPort:             18123,
		TCPPort:              19000,
		MaxServerMemoryBytes: 2 << 30,
		MaxServerMemoryRatio: 0.25,
	})
	if err != nil {
		t.Fatalf("renderServerConfigXML(explicit bytes): %v", err)
	}
	if !strings.Contains(explicitBytesXML, "<max_server_memory_usage>2147483648</max_server_memory_usage>") {
		t.Errorf("explicit bytes config.xml missing 2 GiB cap:\n%s", explicitBytesXML)
	}
	if strings.Contains(explicitBytesXML, "max_server_memory_usage_to_ram_ratio") {
		t.Errorf("explicit bytes config.xml should omit ram ratio")
	}

	if !strings.Contains(cfgXML, "<timezone>UTC</timezone>") {
		t.Errorf("config.xml missing <timezone>UTC</timezone>")
	}

	usersXML, err := renderUsersXML(usersConfigParams{
		AdminPassword: "secret&<pass>",
		Limits:        DefaultResourceLimits(),
	})
	if err != nil {
		t.Fatalf("renderUsersXML: %v", err)
	}
	if err := xml.Unmarshal([]byte(usersXML), &parsed); err != nil {
		t.Fatalf("generated users.xml is not valid XML: %v\n%s", err, usersXML)
	}
	if got := strings.Count(usersXML, "<json_type_escape_dots_in_keys>1</json_type_escape_dots_in_keys>"); got != 2 {
		t.Errorf("expected <json_type_escape_dots_in_keys>1</json_type_escape_dots_in_keys> in both default and readonly profiles, found %d", got)
	}
	if got := strings.Count(usersXML, "<min>1</min>"); got != 8 {
		t.Errorf("expected <min>1</min> on readonly and all 7 resource limit constraints (8 total), found %d", got)
	}
	for _, want := range []string{
		"<readonly>2</readonly>",
		"<max_execution_time>30</max_execution_time>",
		"<max_rows_to_read>10000000</max_rows_to_read>",
		"<max_bytes_to_read>1073741824</max_bytes_to_read>",
		"<max_threads>4</max_threads>",
		"<access_management>1</access_management>",
		"<password>secret&amp;&lt;pass&gt;</password>",
		"<ip>127.0.0.1</ip>",
	} {
		if !strings.Contains(usersXML, want) {
			t.Errorf("users.xml missing %q", want)
		}
	}
}

func TestSubprocessHelpers(t *testing.T) {
	t.Run("isPortBindError recognizes exit code 210", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("sh -c exit 210 is unix-only")
		}
		err := exec.Command("sh", "-c", "exit 210").Run()
		if err == nil {
			t.Fatal("expected exit error")
		}
		wrapped := fmt.Errorf("clickhouse: server exited before becoming ready (%w)", err)
		if !isPortBindError(wrapped) {
			t.Fatalf("expected isPortBindError to match wrapped exit code 210: %v", wrapped)
		}
	})

	t.Run("shutdownWaitDuration uses short 2s grace when ctx is already cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := shutdownWaitDuration(ctx); got != subprocessCancelledShutdownTimeout {
			t.Fatalf("shutdownWaitDuration(cancelled) = %s, want %s", got, subprocessCancelledShutdownTimeout)
		}
		if got := shutdownWaitDuration(context.Background()); got != subprocessShutdownTimeout {
			t.Fatalf("shutdownWaitDuration(bg) = %s, want %s", got, subprocessShutdownTimeout)
		}
	})

	t.Run("readTailFile returns at most last N bytes", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "err.log")
		content := strings.Repeat("a", 5000) + "TAIL_MARKER"
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		got := readTailFile(p, 4096)
		if len(got) != 4096 || !strings.HasSuffix(got, "TAIL_MARKER") {
			t.Fatalf("unexpected tail: len=%d suffix=%q", len(got), got[max(0, len(got)-20):])
		}
	})

	t.Run("withEnvOverride replaces existing key cleanly", func(t *testing.T) {
		env := withEnvOverride([]string{"FOO=1", "CLICKHOUSE_WATCHDOG_ENABLE=1", "BAR=2"}, "CLICKHOUSE_WATCHDOG_ENABLE", "0")
		joined := strings.Join(env, "\n")
		if strings.Contains(joined, "CLICKHOUSE_WATCHDOG_ENABLE=1") {
			t.Fatalf("old env entry not removed: %v", env)
		}
		if !strings.Contains(joined, "CLICKHOUSE_WATCHDOG_ENABLE=0") {
			t.Fatalf("new env entry missing: %v", env)
		}
	})

	t.Run("acquireDataDirLock prevents concurrent lock holders", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("flock is unix-only")
		}
		dir := t.TempDir()
		f1, err := acquireDataDirLock(dir)
		if err != nil {
			t.Fatalf("first lock failed: %v", err)
		}
		defer releaseDataDirLock(f1)

		if f2, err := acquireDataDirLock(dir); err == nil {
			releaseDataDirLock(f2)
			t.Fatal("expected second lock acquisition to fail while held")
		}
	})
}
