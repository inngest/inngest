package driver

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// defaultInstallBaseURL is the GitHub releases base URL for PinnedVersion.
const defaultInstallBaseURL = "https://github.com/ClickHouse/ClickHouse/releases/download/" + PinnedVersion + "/"

// maxDownloadSize caps downloaded release archives (1 GiB).
const maxDownloadSize = 1 << 30

// maxExtractSize caps the extracted clickhouse binary size (2 GiB).
const maxExtractSize = 2 << 30

// minClickHouseMajorVersion is the minimum ClickHouse major version required
// for trace v3 JSON/Dynamic types and SQL SECURITY DEFINER views.
const minClickHouseMajorVersion = 26

// binaryVersionCheckTimeout bounds `<bin> --version` checks. On macOS, the
// first execution of a freshly downloaded ~600-800 MB ClickHouse Mach-O binary
// triggers Gatekeeper/XProtect/syspolicyd verification and routinely takes
// 10-30s before subsequent runs become instantaneous.
var binaryVersionCheckTimeout = 60 * time.Second

var clickHouseVersionRe = regexp.MustCompile(`(?i)clickhouse[^\n]*\bversion\s+(\d+(?:\.\d+)*)`)

// DefaultCacheDir returns the per-user cache directory for downloaded
// ClickHouse binaries from os.UserCacheDir(). It fails closed rather than
// falling back to a shared, predictable /tmp path when no private per-user
// cache directory can be determined.
func DefaultCacheDir() (string, error) {
	return defaultCacheDir(os.UserCacheDir)
}

func defaultCacheDir(userCacheDirFn func() (string, error)) (string, error) {
	cacheDir, err := userCacheDirFn()
	if err != nil || strings.TrimSpace(cacheDir) == "" {
		if err == nil {
			err = errors.New("empty user cache directory")
		}
		return "", fmt.Errorf("clickhouse: cannot determine private per-user cache directory (set XDG_CACHE_HOME or HOME, or pass --state-dir / --clickhouse-bin): %w", err)
	}
	return filepath.Join(cacheDir, "inngest", "clickhouse"), nil
}

// BinaryPath returns the versioned cache path where EnsureBinary installs the
// pinned ClickHouse binary under stateDir.
func BinaryPath(stateDir string) string {
	return filepath.Join(stateDir, "bin", "clickhouse", PinnedVersion, "clickhouse")
}

// ResolveBinary locates a ClickHouse binary using the precedence order:
//  1. explicitPath (if non-empty)
//  2. cached BinaryPath(cacheDir) (where cacheDir is stateDir or DefaultCacheDir())
//  3. `clickhouse` found via exec.LookPath (requiring ClickHouse major >= 26)
//  4. EnsureBinary(ctx, cacheDir) download and atomic install
func ResolveBinary(ctx context.Context, explicitPath, stateDir string) (string, error) {
	return resolveBinary(ctx, explicitPath, stateDir, EnsureBinary)
}

func resolveBinary(
	ctx context.Context,
	explicitPath, stateDir string,
	ensureFn func(context.Context, string) (string, error),
) (string, error) {
	if explicitPath != "" {
		info, err := os.Stat(explicitPath)
		if err != nil {
			return "", fmt.Errorf("clickhouse: checking explicit binary %q: %w", explicitPath, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("clickhouse: explicit binary path %q is a directory", explicitPath)
		}
		ver, major, verErr := checkClickHouseBinaryVersion(ctx, explicitPath)
		if verErr != nil {
			return "", fmt.Errorf("clickhouse: verifying explicit binary %q: %w", explicitPath, verErr)
		}
		if major < minClickHouseMajorVersion {
			return "", fmt.Errorf("clickhouse: explicit binary %q has version %s; ClickHouse >= %d is required", explicitPath, ver, minClickHouseMajorVersion)
		}
		return explicitPath, nil
	}

	cacheDir := stateDir
	var cacheDirErr error
	if cacheDir == "" {
		cacheDir, cacheDirErr = DefaultCacheDir()
	}

	if cacheDir != "" {
		cached := BinaryPath(cacheDir)
		if info, err := os.Lstat(cached); err == nil {
			if err := verifyCachedBinarySafety(cacheDir, cached); err != nil {
				return "", err
			}
			if !info.IsDir() {
				return cached, nil
			}
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("clickhouse: checking cached binary at %q: %w", cached, err)
		}
	}

	if found, err := exec.LookPath("clickhouse"); err == nil {
		ver, major, verErr := checkClickHouseBinaryVersion(ctx, found)
		if verErr == nil && major >= minClickHouseMajorVersion {
			return found, nil
		}
		slog.WarnContext(ctx, "ignoring PATH clickhouse binary; falling back to pinned version",
			"path", found,
			"version", ver,
			"min_major", minClickHouseMajorVersion,
			"error", verErr,
		)
	}

	if runtime.GOOS == "windows" {
		_, err := assetNameFor(runtime.GOOS, runtime.GOARCH)
		return "", err
	}

	if cacheDirErr != nil {
		return "", cacheDirErr
	}

	return ensureFn(ctx, cacheDir)
}

// EnsureBinary ensures the pinned ClickHouse binary is present at
// BinaryPath(stateDir), downloading and atomically installing it on first use.
func EnsureBinary(ctx context.Context, stateDir string) (string, error) {
	return ensureBinary(ctx, stateDir, false, defaultInstallBaseURL, pinnedChecksums, verifyExtractedBinary)
}

// EnsureBinaryForce validates cache-directory safety, downloads and verifies
// the pinned ClickHouse binary even if one is already cached, and atomically
// replaces the cached binary only after verification succeeds.
func EnsureBinaryForce(ctx context.Context, stateDir string) (string, error) {
	return ensureBinary(ctx, stateDir, true, defaultInstallBaseURL, pinnedChecksums, verifyExtractedBinary)
}

type binaryVerifyFunc func(ctx context.Context, path string) error

// ensureBinary is EnsureBinary with injectable force flag, baseURL, checksum
// table, and pre-install verification hook for unit testing without hitting
// the network.
func ensureBinary(
	ctx context.Context,
	stateDir string,
	force bool,
	baseURL string,
	checksums map[string]string,
	verifyFn binaryVerifyFunc,
) (string, error) {
	if stateDir == "" {
		return "", errors.New("clickhouse: StateDir is required to install cached binary")
	}

	path := BinaryPath(stateDir)
	binDir := filepath.Dir(path)
	if err := verifyExistingCacheHierarchy(stateDir, binDir); err != nil {
		return "", err
	}
	if !force {
		if info, err := os.Lstat(path); err == nil {
			if err := verifyCachedBinarySafety(stateDir, path); err != nil {
				return "", err
			}
			if !info.IsDir() {
				return path, nil
			}
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("clickhouse: checking cached binary at %q: %w", path, err)
		}
	}

	assetName, err := assetNameFor(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}

	wantSum := strings.TrimSpace(checksums[assetName])
	if wantSum == "" {
		return "", fmt.Errorf("clickhouse: refusing to download %s without a pinned SHA-256 checksum", assetName)
	}

	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return "", fmt.Errorf("clickhouse: creating bin directory: %w", err)
	}
	if err := verifyCacheDirSafety(stateDir, binDir); err != nil {
		return "", err
	}

	slog.InfoContext(ctx, "downloading ClickHouse binary (~250 MB); pre-fetch anytime with `inngest clickhouse download`",
		"version", PinnedVersion,
		"asset", assetName,
		"dest", path,
	)

	// Stream archive to a temporary file so large ClickHouse archives never
	// buffer hundreds of megabytes in memory.
	archiveFile, err := os.CreateTemp(filepath.Dir(path), "clickhouse-archive-*.tmp")
	if err != nil {
		return "", fmt.Errorf("clickhouse: creating temp archive file: %w", err)
	}
	archivePath := archiveFile.Name()
	defer func() {
		_ = archiveFile.Close()
		_ = os.Remove(archivePath)
	}()

	size, gotSum, err := downloadToFile(ctx, baseURL+assetName, archiveFile)
	if err != nil {
		return "", fmt.Errorf("clickhouse: downloading %s: %w", assetName, err)
	}

	if err := verifyChecksumHex(gotSum, wantSum); err != nil {
		return "", err
	}

	if err := installFromArchive(ctx, archiveFile, size, assetName, path, verifyFn); err != nil {
		return "", err
	}

	return path, nil
}

// checkClickHouseBinaryVersion runs `<binPath> --version` and extracts the
// ClickHouse version string and major version number.
func checkClickHouseBinaryVersion(ctx context.Context, binPath string) (string, int, error) {
	vctx, cancel := context.WithTimeout(ctx, binaryVersionCheckTimeout)
	defer cancel()

	cmd := exec.CommandContext(vctx, binPath, "--version")
	configureVersionCheckCmd(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(vctx.Err(), context.DeadlineExceeded) {
			return "", 0, fmt.Errorf("running %q --version timed out after %s: %w", binPath, binaryVersionCheckTimeout, vctx.Err())
		}
		return "", 0, fmt.Errorf("running %q --version: %w (output: %s)", binPath, err, strings.TrimSpace(string(out)))
	}
	ver, major, err := parseClickHouseVersion(string(out))
	if err != nil {
		return "", 0, fmt.Errorf("parsing version from %q: %w", binPath, err)
	}
	return ver, major, nil
}

func parseClickHouseVersion(output string) (string, int, error) {
	m := clickHouseVersionRe.FindStringSubmatch(output)
	if len(m) < 2 {
		return "", 0, fmt.Errorf("unrecognized ClickHouse version output %q", strings.TrimSpace(output))
	}
	ver := m[1]
	majorStr := ver
	if dot := strings.IndexByte(ver, '.'); dot >= 0 {
		majorStr = ver[:dot]
	}
	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return ver, 0, fmt.Errorf("invalid ClickHouse major version %q: %w", majorStr, err)
	}
	return ver, major, nil
}

func verifyExtractedBinary(ctx context.Context, binPath string) error {
	slog.InfoContext(ctx, "verifying downloaded ClickHouse binary (first run on macOS may take 10-30s while OS security scan completes)",
		"path", binPath,
	)
	ver, major, err := checkClickHouseBinaryVersion(ctx, binPath)
	if err != nil {
		return fmt.Errorf("clickhouse: extracted binary failed sanity check: %w", err)
	}
	if major < minClickHouseMajorVersion {
		return fmt.Errorf("clickhouse: extracted binary version %s is below minimum required major version %d", ver, minClickHouseMajorVersion)
	}
	return nil
}

// assetNameFor maps GOOS/GOARCH to the ClickHouse release asset filename.
func assetNameFor(goos, goarch string) (string, error) {
	switch goos {
	case "darwin":
		switch goarch {
		case "arm64":
			return "clickhouse-macos-aarch64.zip", nil
		case "amd64":
			return "clickhouse-macos.zip", nil
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "clickhouse-common-static-" + pinnedVersionNum + "-amd64.tgz", nil
		case "arm64":
			return "clickhouse-common-static-" + pinnedVersionNum + "-arm64.tgz", nil
		}
	case "windows":
		return "", errors.New("clickhouse: native clickhouse server is unavailable on Windows; use --clickhouse-dsn to connect to ClickHouse running in Docker, WSL2, or ClickHouse Cloud")
	}
	return "", fmt.Errorf("clickhouse: no known release asset for GOOS=%s GOARCH=%s", goos, goarch)
}

var downloadHTTPClient = &http.Client{
	Timeout: 15 * time.Minute,
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	},
}

func downloadToFile(ctx context.Context, url string, dst *os.File) (int64, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := downloadHTTPClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("unexpected HTTP status %d from %s", resp.StatusCode, url)
	}

	h := sha256.New()
	limited := io.LimitReader(resp.Body, maxDownloadSize+1)
	n, err := io.Copy(dst, io.TeeReader(limited, h))
	if err != nil {
		return 0, "", err
	}
	if n > maxDownloadSize {
		return 0, "", fmt.Errorf("archive exceeds maximum allowed download size (%d bytes)", maxDownloadSize)
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func verifyChecksumHex(got, want string) error {
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("clickhouse: checksum mismatch: got %s, want %s", got, want)
	}
	return nil
}

// installFromArchive extracts the clickhouse binary from archiveFile (either
// .zip or .tgz/.tar.gz) into a unique temp file beside dstPath, optionally
// runs verifyFn before install, and atomically renames it into place with 0755
// permissions.
func installFromArchive(
	ctx context.Context,
	archiveFile *os.File,
	archiveSize int64,
	assetName, dstPath string,
	verifyFn binaryVerifyFunc,
) (err error) {
	tmpFile, err := os.CreateTemp(filepath.Dir(dstPath), filepath.Base(dstPath)+".*.tmp")
	if err != nil {
		return fmt.Errorf("clickhouse: creating temporary binary: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		if err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	switch {
	case strings.HasSuffix(assetName, ".zip"):
		if err := extractBinaryFromZip(archiveFile, archiveSize, tmpFile); err != nil {
			return err
		}
	case strings.HasSuffix(assetName, ".tgz"), strings.HasSuffix(assetName, ".tar.gz"):
		if _, err := archiveFile.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("clickhouse: seeking archive: %w", err)
		}
		if err := extractBinaryFromTGZ(archiveFile, tmpFile); err != nil {
			return err
		}
	default:
		return fmt.Errorf("clickhouse: unsupported archive format for %q", assetName)
	}

	if err := tmpFile.Chmod(0o755); err != nil {
		return fmt.Errorf("clickhouse: setting executable mode: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("clickhouse: closing temporary binary: %w", err)
	}
	if verifyFn != nil {
		if err := verifyFn(ctx, tmpPath); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("clickhouse: installing binary at %q: %w", dstPath, err)
	}
	return nil
}

func extractBinaryFromZip(r io.ReaderAt, size int64, dst io.Writer) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("clickhouse: opening zip archive: %w", err)
	}

	var candidate *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		base := filepath.Base(f.Name)
		if base == "clickhouse" {
			candidate = f
			break
		}
		if candidate == nil && isClickHouseMacBinaryName(base) {
			candidate = f
		}
	}
	if candidate == nil {
		return errors.New("clickhouse: no clickhouse binary found in zip archive")
	}

	rc, err := candidate.Open()
	if err != nil {
		return fmt.Errorf("clickhouse: opening zip entry %q: %w", candidate.Name, err)
	}
	defer rc.Close()

	n, err := io.Copy(dst, io.LimitReader(rc, maxExtractSize+1))
	if err != nil {
		return fmt.Errorf("clickhouse: extracting zip entry %q: %w", candidate.Name, err)
	}
	if n > maxExtractSize {
		return fmt.Errorf("clickhouse: extracted binary %q exceeds max size", candidate.Name)
	}
	return nil
}

func isClickHouseMacBinaryName(base string) bool {
	return base == "clickhouse-macos" || base == "clickhouse-macos-aarch64"
}

func extractBinaryFromTGZ(r io.Reader, dst io.Writer) error {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("clickhouse: opening tgz archive: %w", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("clickhouse: reading tgz archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(hdr.Name)), "./")
		if clean == "usr/bin/clickhouse" || strings.HasSuffix(clean, "/usr/bin/clickhouse") {
			n, err := io.Copy(dst, io.LimitReader(tr, maxExtractSize+1))
			if err != nil {
				return fmt.Errorf("clickhouse: extracting tgz entry %q: %w", hdr.Name, err)
			}
			if n > maxExtractSize {
				return fmt.Errorf("clickhouse: extracted binary %q exceeds max size", hdr.Name)
			}
			return nil
		}
	}
	return errors.New("clickhouse: no clickhouse binary found in tgz archive")
}

// writeBinaryAtomically writes data to path with 0755 permissions via temp file
// + rename so concurrent readers or installers never observe a partial file.
func writeBinaryAtomically(path string, data []byte) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("clickhouse: creating binary directory: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("clickhouse: creating temporary binary: %w", err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("clickhouse: writing temporary binary: %w", err)
	}
	if err := f.Chmod(0o755); err != nil {
		_ = f.Close()
		return fmt.Errorf("clickhouse: chmod temporary binary: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("clickhouse: closing temporary binary: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("clickhouse: installing binary at %q: %w", path, err)
	}
	return nil
}
