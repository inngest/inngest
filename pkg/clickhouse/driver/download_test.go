package driver

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAssetNameForPlatform(t *testing.T) {
	cases := []struct {
		goos, goarch string
		want         string
		wantErrSub   string
	}{
		{"darwin", "arm64", "clickhouse-macos-aarch64.zip", ""},
		{"darwin", "amd64", "clickhouse-macos.zip", ""},
		{"linux", "amd64", "clickhouse-common-static-26.10.4.207-amd64.tgz", ""},
		{"linux", "arm64", "clickhouse-common-static-26.10.4.207-arm64.tgz", ""},
		{"windows", "amd64", "", "--clickhouse-dsn"},
		{"windows", "arm64", "", "--clickhouse-dsn"},
		{"freebsd", "amd64", "", "no known release asset"},
	}

	for _, tc := range cases {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			got, err := assetNameFor(tc.goos, tc.goarch)
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got %q", tc.wantErrSub, got)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPinnedChecksumsPopulated(t *testing.T) {
	platforms := [][2]string{
		{"darwin", "arm64"},
		{"darwin", "amd64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
	}
	for _, p := range platforms {
		asset, err := assetNameFor(p[0], p[1])
		if err != nil {
			t.Fatalf("assetNameFor(%s, %s): %v", p[0], p[1], err)
		}
		sum := pinnedChecksums[asset]
		if len(sum) != 64 {
			t.Fatalf("pinnedChecksums[%q] = %q (len %d), want 64-char SHA-256 hex digest", asset, sum, len(sum))
		}
		if _, err := hex.DecodeString(sum); err != nil {
			t.Fatalf("pinnedChecksums[%q] is not valid hex: %v", asset, err)
		}
	}
}

func TestDefaultCacheDir(t *testing.T) {
	got, err := DefaultCacheDir()
	if userCache, uerr := os.UserCacheDir(); uerr == nil && userCache != "" {
		if err != nil {
			t.Fatalf("DefaultCacheDir() unexpected error: %v", err)
		}
		want := filepath.Join(userCache, "inngest", "clickhouse")
		if got != want {
			t.Fatalf("DefaultCacheDir() = %q, want %q", got, want)
		}
	}

	// Must fail closed instead of falling back to a shared /tmp path when
	// os.UserCacheDir cannot locate a private per-user cache directory.
	got, err = defaultCacheDir(func() (string, error) {
		return "", errors.New("neither $XDG_CACHE_HOME nor $HOME are defined")
	})
	if err == nil {
		t.Fatalf("expected error when UserCacheDir fails, got %q", got)
	}
	if got != "" {
		t.Fatalf("expected empty path on error, got %q", got)
	}
	if strings.Contains(err.Error(), os.TempDir()) {
		t.Fatalf("error should not suggest shared temp dir: %v", err)
	}
}

func TestCachedBinarySafetyRejectsUntrustedPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission/symlink checks only")
	}

	t.Run("rejects group/world-writable cached binary", func(t *testing.T) {
		cacheDir := t.TempDir()
		binPath := BinaryPath(cacheDir)
		if err := os.MkdirAll(filepath.Dir(binPath), 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(binPath, []byte("#!/bin/sh\necho bad\n"), 0o777); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chmod(binPath, 0o777); err != nil {
			t.Fatalf("Chmod: %v", err)
		}

		_, err := resolveBinary(context.Background(), "", cacheDir, func(context.Context, string) (string, error) {
			t.Fatal("ensureFn should not run when unsafe cached binary is present")
			return "", nil
		})
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("expected writable error, got: %v", err)
		}
	})

	t.Run("rejects symlinked cached binary", func(t *testing.T) {
		cacheDir := t.TempDir()
		target := filepath.Join(t.TempDir(), "evil")
		if err := os.WriteFile(target, []byte("#!/bin/sh\necho bad\n"), 0o755); err != nil {
			t.Fatalf("WriteFile target: %v", err)
		}
		binPath := BinaryPath(cacheDir)
		if err := os.MkdirAll(filepath.Dir(binPath), 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.Symlink(target, binPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		_, err := ensureBinary(context.Background(), cacheDir, false, "http://127.0.0.1:0/", pinnedChecksums, nil)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got: %v", err)
		}
	})

	t.Run("rejects group/world-writable cache parent dir", func(t *testing.T) {
		cacheDir := t.TempDir()
		binPath := BinaryPath(cacheDir)
		if err := os.MkdirAll(filepath.Dir(binPath), 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(binPath, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chmod(filepath.Dir(binPath), 0o775); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Dir(binPath), 0o700) })

		_, err := resolveBinary(context.Background(), "", cacheDir, func(context.Context, string) (string, error) {
			return "", nil
		})
		if err == nil || !strings.Contains(err.Error(), "writable") {
			t.Fatalf("expected writable cache directory error, got: %v", err)
		}
	})
}

func buildFakeZip(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("creating zip entry %q: %v", name, err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatalf("writing zip entry %q: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("closing zip writer: %v", err)
	}
	return buf.Bytes()
}

func buildFakeTGZ(t *testing.T, entries []tar.Header, bodies map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, hdr := range entries {
		body := bodies[hdr.Name]
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(body))
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatalf("writing tar header %q: %v", hdr.Name, err)
		}
		if len(body) > 0 {
			if _, err := tw.Write(body); err != nil {
				t.Fatalf("writing tar body %q: %v", hdr.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("closing tar writer: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("closing gzip writer: %v", err)
	}
	return buf.Bytes()
}

func TestExtractBinaryFromZip(t *testing.T) {
	want := []byte("#!/bin/sh\necho fake clickhouse zip\n")
	raw := buildFakeZip(t, map[string][]byte{
		"README.txt": []byte("hello"),
		"clickhouse": want,
	})
	var out bytes.Buffer
	if err := extractBinaryFromZip(bytes.NewReader(raw), int64(len(raw)), &out); err != nil {
		t.Fatalf("extractBinaryFromZip: %v", err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("got %q, want %q", out.Bytes(), want)
	}

	// Also supports clickhouse-macos-aarch64 naming inside zip.
	raw2 := buildFakeZip(t, map[string][]byte{
		"clickhouse-macos-aarch64": want,
	})
	out.Reset()
	if err := extractBinaryFromZip(bytes.NewReader(raw2), int64(len(raw2)), &out); err != nil {
		t.Fatalf("extractBinaryFromZip macos name: %v", err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("got %q, want %q", out.Bytes(), want)
	}

	// Missing entry fails.
	raw3 := buildFakeZip(t, map[string][]byte{"README.md": []byte("nope")})
	out.Reset()
	if err := extractBinaryFromZip(bytes.NewReader(raw3), int64(len(raw3)), &out); err == nil {
		t.Fatal("expected error for zip missing clickhouse")
	}
}

func TestExtractBinaryFromTGZ(t *testing.T) {
	want := []byte("#!/bin/sh\necho fake clickhouse tgz\n")
	raw := buildFakeTGZ(t, []tar.Header{
		{Name: "usr/bin/clickhouse-server", Typeflag: tar.TypeSymlink, Linkname: "clickhouse"},
		{Name: "./usr/bin/clickhouse", Typeflag: tar.TypeReg, Mode: 0o755},
	}, map[string][]byte{
		"./usr/bin/clickhouse": want,
	})

	var out bytes.Buffer
	if err := extractBinaryFromTGZ(bytes.NewReader(raw), &out); err != nil {
		t.Fatalf("extractBinaryFromTGZ: %v", err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("got %q, want %q", out.Bytes(), want)
	}

	// Real ClickHouse static tarballs contain bash-completion script named
	// "clickhouse" BEFORE usr/bin/clickhouse; extraction must ignore it and
	// pick only usr/bin/clickhouse.
	completion := []byte("# bash completion script for clickhouse\n")
	realBinary := []byte("\x7fELF-fake-clickhouse-binary")
	rawWithCompletion := buildFakeTGZ(t, []tar.Header{
		{Name: "clickhouse-common-static-26.10.4.207/usr/share/bash-completion/completions/clickhouse", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "clickhouse-common-static-26.10.4.207/usr/bin/clickhouse-server", Typeflag: tar.TypeSymlink, Linkname: "clickhouse"},
		{Name: "clickhouse-common-static-26.10.4.207/usr/bin/clickhouse", Typeflag: tar.TypeReg, Mode: 0o755},
	}, map[string][]byte{
		"clickhouse-common-static-26.10.4.207/usr/share/bash-completion/completions/clickhouse": completion,
		"clickhouse-common-static-26.10.4.207/usr/bin/clickhouse":                               realBinary,
	})
	out.Reset()
	if err := extractBinaryFromTGZ(bytes.NewReader(rawWithCompletion), &out); err != nil {
		t.Fatalf("extractBinaryFromTGZ with bash completion: %v", err)
	}
	if !bytes.Equal(out.Bytes(), realBinary) {
		t.Fatalf("extracted wrong file: got %q, want %q", out.Bytes(), realBinary)
	}

	// Archive containing ONLY bash-completion named "clickhouse" must fail.
	rawOnlyCompletion := buildFakeTGZ(t, []tar.Header{
		{Name: "clickhouse-common-static-26.10.4.207/usr/share/bash-completion/completions/clickhouse", Typeflag: tar.TypeReg, Mode: 0o644},
	}, map[string][]byte{
		"clickhouse-common-static-26.10.4.207/usr/share/bash-completion/completions/clickhouse": completion,
	})
	out.Reset()
	if err := extractBinaryFromTGZ(bytes.NewReader(rawOnlyCompletion), &out); err == nil {
		t.Fatal("expected error when tgz only contains bash-completion clickhouse script")
	}

	rawMissing := buildFakeTGZ(t, []tar.Header{
		{Name: "usr/share/doc/README", Typeflag: tar.TypeReg, Mode: 0o644},
	}, map[string][]byte{
		"usr/share/doc/README": []byte("doc"),
	})
	out.Reset()
	if err := extractBinaryFromTGZ(bytes.NewReader(rawMissing), &out); err == nil {
		t.Fatal("expected error for tgz missing clickhouse")
	}
}

func buildFakeArchiveForCurrentPlatform(t *testing.T, assetName string, contents []byte) []byte {
	t.Helper()
	if strings.HasSuffix(assetName, ".zip") {
		return buildFakeZip(t, map[string][]byte{"clickhouse": contents})
	}
	return buildFakeTGZ(t, []tar.Header{
		{Name: "clickhouse-common-static-26.10.4.207/usr/bin/clickhouse", Typeflag: tar.TypeReg, Mode: 0o755},
	}, map[string][]byte{
		"clickhouse-common-static-26.10.4.207/usr/bin/clickhouse": contents,
	})
}

func testDownloadServer(t *testing.T, assetName string, archive []byte) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/"+assetName, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/"
}

func TestEnsureBinaryDownloadsVerifiesAndCaches(t *testing.T) {
	assetName, err := assetNameFor(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("unsupported platform: %v", err)
	}

	want := []byte("#!/bin/sh\necho 'ClickHouse local version 26.10.4.207.'\n")
	archive := buildFakeArchiveForCurrentPlatform(t, assetName, want)
	sum := sha256.Sum256(archive)
	checksums := map[string]string{assetName: hex.EncodeToString(sum[:])}

	baseURL := testDownloadServer(t, assetName, archive)
	stateDir := t.TempDir()

	path, err := ensureBinary(context.Background(), stateDir, false, baseURL, checksums, verifyExtractedBinary)
	if err != nil {
		t.Fatalf("ensureBinary: %v", err)
	}
	if path != BinaryPath(stateDir) {
		t.Fatalf("path = %q, want %q", path, BinaryPath(stateDir))
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading installed binary: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("installed binary = %q, want %q", got, want)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat installed binary: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("installed binary not executable: %v", info.Mode())
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Dir(path))
		if err != nil {
			t.Fatalf("stat bin dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("bin dir perm = %o, want 0700", dirInfo.Mode().Perm())
		}
	}

	// Second call hits cache with zero network access.
	path2, err := ensureBinary(context.Background(), stateDir, false, "http://127.0.0.1:1/", checksums, verifyExtractedBinary)
	if err != nil {
		t.Fatalf("cached ensureBinary: %v", err)
	}
	if path2 != path {
		t.Fatalf("cached path = %q, want %q", path2, path)
	}
}

func TestEnsureBinaryFailsClosedOnMissingAndMismatchedChecksum(t *testing.T) {
	assetName, err := assetNameFor(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("unsupported platform: %v", err)
	}

	want := []byte("#!/bin/sh\necho 'ClickHouse local version 26.10.4.207.'\n")
	archive := buildFakeArchiveForCurrentPlatform(t, assetName, want)
	baseURL := testDownloadServer(t, assetName, archive)

	// Empty checksum MUST fail closed and install nothing.
	stateDir1 := t.TempDir()
	_, err = ensureBinary(context.Background(), stateDir1, false, baseURL, map[string]string{assetName: ""}, nil)
	if err == nil {
		t.Fatal("expected error when checksum is empty")
	}
	if _, statErr := os.Stat(BinaryPath(stateDir1)); !os.IsNotExist(statErr) {
		t.Fatalf("expected no binary installed on empty checksum, statErr=%v", statErr)
	}

	// Missing checksum map entry MUST fail closed and install nothing.
	stateDirMissing := t.TempDir()
	_, err = ensureBinary(context.Background(), stateDirMissing, false, baseURL, map[string]string{}, nil)
	if err == nil {
		t.Fatal("expected error when checksum is missing")
	}
	if _, statErr := os.Stat(BinaryPath(stateDirMissing)); !os.IsNotExist(statErr) {
		t.Fatalf("expected no binary installed on missing checksum, statErr=%v", statErr)
	}

	// Mismatched non-empty checksum fails closed and installs nothing.
	stateDir2 := t.TempDir()
	_, err = ensureBinary(context.Background(), stateDir2, false, baseURL, map[string]string{
		assetName: "0000000000000000000000000000000000000000000000000000000000000000",
	}, nil)
	if err == nil {
		t.Fatal("expected checksum mismatch error")
	}
	if _, statErr := os.Stat(BinaryPath(stateDir2)); !os.IsNotExist(statErr) {
		t.Fatalf("expected no binary installed on checksum mismatch, statErr=%v", statErr)
	}

	// Pre-install sanity check failure leaves nothing installed.
	sum := sha256.Sum256(archive)
	stateDir3 := t.TempDir()
	_, err = ensureBinary(context.Background(), stateDir3, false, baseURL, map[string]string{
		assetName: hex.EncodeToString(sum[:]),
	}, func(context.Context, string) error {
		return errors.New("corrupt binary")
	})
	if err == nil {
		t.Fatal("expected verify failure")
	}
	if _, statErr := os.Stat(BinaryPath(stateDir3)); !os.IsNotExist(statErr) {
		t.Fatalf("expected no binary installed when verify fails, statErr=%v", statErr)
	}
}

func TestParseClickHouseVersion(t *testing.T) {
	cases := []struct {
		out       string
		wantVer   string
		wantMajor int
		wantErr   bool
	}{
		{"ClickHouse local version 26.10.4.207.\n", "26.10.4.207", 26, false},
		{"ClickHouse client version 25.8.1.2.", "25.8.1.2", 25, false},
		{"ClickHouse server version 27.1.0.1 (official build).", "27.1.0.1", 27, false},
		{"not a clickhouse binary", "", 0, true},
	}
	for _, tc := range cases {
		ver, major, err := parseClickHouseVersion(tc.out)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseClickHouseVersion(%q): expected error, got %q (%d)", tc.out, ver, major)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseClickHouseVersion(%q): unexpected error: %v", tc.out, err)
			continue
		}
		if ver != tc.wantVer || major != tc.wantMajor {
			t.Errorf("parseClickHouseVersion(%q) = (%q, %d), want (%q, %d)", tc.out, ver, major, tc.wantVer, tc.wantMajor)
		}
	}
}

func TestResolveBinaryPrecedenceAndPATHVersionCheck(t *testing.T) {
	stateDir := t.TempDir()
	explicit := filepath.Join(t.TempDir(), "custom-clickhouse")
	if err := os.WriteFile(explicit, []byte("#!/bin/sh\necho 'ClickHouse local version 26.10.4.207.'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldExplicit := filepath.Join(t.TempDir(), "old-clickhouse")
	if err := os.WriteFile(oldExplicit, []byte("#!/bin/sh\necho 'ClickHouse local version 25.8.1.1.'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cached := BinaryPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, []byte("cached"), 0o755); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		// Explicit wins over cached (when version >= 26).
		got, err := ResolveBinary(context.Background(), explicit, stateDir)
		if err != nil || got != explicit {
			t.Fatalf("ResolveBinary(explicit) = %q, %v; want %q", got, err, explicit)
		}

		// Explicit binary older than ClickHouse 26 fails loudly.
		if _, err := ResolveBinary(context.Background(), oldExplicit, stateDir); err == nil {
			t.Fatal("expected error for explicit binary older than ClickHouse 26")
		}
	}

	// Missing explicit fails loudly instead of silently falling back.
	if _, err := ResolveBinary(context.Background(), filepath.Join(stateDir, "does-not-exist"), stateDir); err == nil {
		t.Fatal("expected error for missing explicit binary path")
	}

	// Cached wins over PATH.
	got, err := ResolveBinary(context.Background(), "", stateDir)
	if err != nil || got != cached {
		t.Fatalf("ResolveBinary(cached) = %q, %v; want %q", got, err, cached)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// PATH binary with version >= 26 is accepted when no cached binary exists.
	t.Run("accepts PATH binary major >= 26", func(t *testing.T) {
		fakeBinDir := t.TempDir()
		fakeBin := filepath.Join(fakeBinDir, "clickhouse")
		if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho 'ClickHouse local version 26.10.4.207.'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeBinDir)

		got, err := ResolveBinary(context.Background(), "", t.TempDir())
		if err != nil {
			t.Fatalf("ResolveBinary(PATH 26.x): %v", err)
		}
		if got != fakeBin {
			t.Fatalf("ResolveBinary(PATH 26.x) = %q, want %q", got, fakeBin)
		}
	})

	// PATH binary with version < 26 is rejected and falls back to EnsureBinary.
	t.Run("rejects PATH binary major < 26", func(t *testing.T) {
		fakeBinDir := t.TempDir()
		fakeBin := filepath.Join(fakeBinDir, "clickhouse")
		if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho 'ClickHouse local version 25.8.1.1.'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeBinDir)

		fallbackCalled := false
		got, err := resolveBinary(context.Background(), "", t.TempDir(), func(_ context.Context, dir string) (string, error) {
			fallbackCalled = true
			return BinaryPath(dir), nil
		})
		if err != nil {
			t.Fatalf("resolveBinary fallback failed: %v", err)
		}
		if !fallbackCalled {
			t.Fatalf("expected old PATH binary %q to be rejected and fall back to EnsureBinary, got %q", fakeBin, got)
		}
	})
}

func TestWriteBinaryAtomicallyConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clickhouse")
	data := bytes.Repeat([]byte("clickhouse-bin-"), 1<<18)

	const writers = 8
	errs := make(chan error, writers)
	start := make(chan struct{})
	for range writers {
		go func() {
			<-start
			errs <- writeBinaryAtomically(path, data)
		}()
	}
	close(start)
	for range writers {
		if err := <-errs; err != nil {
			t.Errorf("writeBinaryAtomically: %v", err)
		}
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("corrupt binary: len=%d want=%d", len(got), len(data))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("unexpected leftover files: %v", entries)
	}
}

func TestDownloadHTTPClientHonorsProxyEnv(t *testing.T) {
	tr, ok := downloadHTTPClient.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatal("downloadHTTPClient.Transport must configure Proxy (http.ProxyFromEnvironment)")
	}
	if reflect.ValueOf(tr.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
		t.Fatal("downloadHTTPClient.Transport.Proxy must be http.ProxyFromEnvironment")
	}

	proxied := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = true
		_, _ = w.Write([]byte("proxied-body"))
	}))
	defer proxySrv.Close()

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	// Swap in an explicit ProxyURL on a cloned client so the test does not
	// depend on net/http's process-wide sync.Once cache for HTTP_PROXY.
	origClient := downloadHTTPClient
	cloned := tr.Clone()
	cloned.Proxy = http.ProxyURL(proxyURL)
	downloadHTTPClient = &http.Client{
		Timeout:   origClient.Timeout,
		Transport: cloned,
	}
	t.Cleanup(func() { downloadHTTPClient = origClient })

	dst, err := os.CreateTemp(t.TempDir(), "proxy-download-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	defer func() { _ = dst.Close() }()

	n, _, err := downloadToFile(context.Background(), "http://clickhouse-proxy-test.invalid/archive.tgz", dst)
	if err != nil {
		t.Fatalf("downloadToFile through proxy: %v", err)
	}
	if !proxied {
		t.Fatal("expected downloadToFile to route through configured proxy")
	}
	if n != int64(len("proxied-body")) {
		t.Fatalf("unexpected byte count: %d", n)
	}
}

func TestBinaryVersionCheckTimeout(t *testing.T) {
	if binaryVersionCheckTimeout < 30*time.Second {
		t.Fatalf("binaryVersionCheckTimeout = %s, want >= 30s to allow first-run macOS Gatekeeper/XProtect scan", binaryVersionCheckTimeout)
	}
	if runtime.GOOS == "windows" {
		return
	}

	slowBin := filepath.Join(t.TempDir(), "slow-clickhouse")
	// Spawn a background descendant that inherits stdout/stderr pipes to verify
	// timeout cancellation does not hang waiting for grandchildren.
	if err := os.WriteFile(slowBin, []byte("#!/bin/sh\nsleep 5 &\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	orig := binaryVersionCheckTimeout
	binaryVersionCheckTimeout = 100 * time.Millisecond
	t.Cleanup(func() { binaryVersionCheckTimeout = orig })

	start := time.Now()
	_, _, err := checkClickHouseBinaryVersion(context.Background(), slowBin)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout message, got: %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("checkClickHouseBinaryVersion hung past timeout: elapsed=%s", elapsed)
	}
}

func TestEnsureBinaryForceSafetyAndAtomicReplace(t *testing.T) {
	assetName, err := assetNameFor(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skipf("unsupported platform: %v", err)
	}

	t.Run("rejects symlinked bin dir without deleting target", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix symlink test")
		}
		stateDir := t.TempDir()
		victimDir := t.TempDir()
		victimBin := filepath.Join(victimDir, "clickhouse")
		if err := os.WriteFile(victimBin, []byte("precious"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victimDir, filepath.Join(stateDir, "bin")); err != nil {
			t.Fatal(err)
		}

		_, err := ensureBinary(context.Background(), stateDir, true, "http://127.0.0.1:0/", pinnedChecksums, nil)
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink rejection error, got: %v", err)
		}
		got, err := os.ReadFile(victimBin)
		if err != nil || string(got) != "precious" {
			t.Fatalf("victim file was modified or deleted: got=%q err=%v", got, err)
		}
	})

	t.Run("preserves working binary on failure and replaces atomically on success", func(t *testing.T) {
		stateDir := t.TempDir()
		path := BinaryPath(stateDir)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		oldContent := []byte("#!/bin/sh\necho 'ClickHouse local version 26.10.4.207.'\n# old\n")
		if err := os.WriteFile(path, oldContent, 0o700); err != nil {
			t.Fatal(err)
		}

		// Failed forced download must leave existing binary intact.
		newContent := []byte("#!/bin/sh\necho 'ClickHouse local version 26.10.4.207.'\n# new\n")
		archive := buildFakeArchiveForCurrentPlatform(t, assetName, newContent)
		sum := sha256.Sum256(archive)
		checksums := map[string]string{assetName: hex.EncodeToString(sum[:])}
		baseURL := testDownloadServer(t, assetName, archive)

		_, err := ensureBinary(context.Background(), stateDir, true, baseURL, checksums, func(context.Context, string) error {
			return errors.New("verification failed")
		})
		if err == nil {
			t.Fatal("expected forced ensureBinary to fail when verify fails")
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, oldContent) {
			t.Fatalf("expected old cached binary to remain intact after failed force download, got=%q err=%v", got, err)
		}

		// Successful forced download replaces the cached binary atomically.
		resolved, err := ensureBinary(context.Background(), stateDir, true, baseURL, checksums, verifyExtractedBinary)
		if err != nil {
			t.Fatalf("forced ensureBinary: %v", err)
		}
		if resolved != path {
			t.Fatalf("resolved = %q, want %q", resolved, path)
		}
		got, err = os.ReadFile(path)
		if err != nil || !bytes.Equal(got, newContent) {
			t.Fatalf("expected replaced binary %q, got %q (err=%v)", newContent, got, err)
		}
	})
}
