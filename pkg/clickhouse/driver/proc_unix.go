//go:build unix

package driver

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	watcherSubcommand    = "clickhouse"
	watcherWatchAction   = "watch"
	watcherBinFlag       = "--bin"
	watcherConfigFlag    = "--config"
	watcherPIDFileFlag   = "--pidfile"
	watcherDataDirFlag   = "--data-dir"
	watcherEphemeralFlag = "--ephemeral"
	watcherLockFDFlag    = "--lock-fd"
)

// SupervisorConfig configures the detached `inngest clickhouse watch`
// supervisor process that owns the data-directory lock, spawns and waits on
// ClickHouse directly, and cleans up on graceful stop or parent death.
type SupervisorConfig struct {
	BinPath    string
	ConfigPath string
	PIDPath    string
	DataDir    string
	Ephemeral  bool
	LockFD     int
}

var (
	supervisorCmdMu sync.RWMutex
	supervisorCmdFn func(cfg SupervisorConfig) (*exec.Cmd, error)
)

// EnableCLIWatcher configures the subprocess driver to run ClickHouse under a
// detached `<self> clickhouse watch` supervisor process that owns the data-dir
// lock, launches and waits on ClickHouse directly, and terminates ClickHouse
// (plus removes ephemeral data directories after confirmed exit) if the parent
// exits cleanly or uncleanly (e.g. SIGKILL).
//
// Called by the `inngest` CLI entrypoint; omitted by default so library and
// `go test` callers whose executable does not implement `clickhouse watch`
// never spawn a mismatched self re-exec.
func EnableCLIWatcher() {
	setSupervisorCommand(defaultCLISupervisorCommand)
}

func setSupervisorCommand(fn func(cfg SupervisorConfig) (*exec.Cmd, error)) {
	supervisorCmdMu.Lock()
	supervisorCmdFn = fn
	supervisorCmdMu.Unlock()
}

func getSupervisorCommand() func(cfg SupervisorConfig) (*exec.Cmd, error) {
	supervisorCmdMu.RLock()
	defer supervisorCmdMu.RUnlock()
	return supervisorCmdFn
}

func defaultCLISupervisorCommand(cfg SupervisorConfig) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	args := []string{
		watcherSubcommand,
		watcherWatchAction,
		watcherBinFlag, cfg.BinPath,
		watcherConfigFlag, cfg.ConfigPath,
		watcherPIDFileFlag, cfg.PIDPath,
		watcherDataDirFlag, cfg.DataDir,
	}
	if cfg.Ephemeral {
		args = append(args, watcherEphemeralFlag)
	}
	if cfg.LockFD > 0 {
		args = append(args, watcherLockFDFlag, strconv.Itoa(cfg.LockFD))
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = []string{"GOMAXPROCS=1"}
	return cmd, nil
}

func configureSubprocessPlatform(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func killProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// RunSubprocessSupervisor runs the detached supervisor lifecycle:
//   - Holds the inherited data-dir flock (when cfg.LockFD > 0) across the full
//     child lifetime and ephemeral directory cleanup.
//   - Verifies stdin is a parent control pipe (os.ModeNamedPipe).
//   - Launches ClickHouse in its own process group, forwarding stderr to parent.
//   - On parent "stop\n" (graceful) or EOF (parent SIGKILL), terminates
//     ClickHouse (SIGTERM -> grace -> SIGKILL process group), waits for child
//     exit confirmation, then removes cfg.DataDir when cfg.Ephemeral is set.
//   - If ClickHouse exits on its own, returns ClickHouse's exit code directly.
func RunSubprocessSupervisor(cfg SupervisorConfig) int {
	if cfg.LockFD > 0 {
		// Prevent ClickHouse from inheriting the flock FD so that if this
		// supervisor is SIGKILL'd or OOM-killed, the kernel immediately
		// releases .lock and the next startup can acquire it and reap the
		// orphaned ClickHouse PID instead of failing with EWOULDBLOCK.
		syscall.CloseOnExec(cfg.LockFD)
		if lf := os.NewFile(uintptr(cfg.LockFD), "data-dir-lock"); lf != nil {
			defer func() { _ = lf.Close() }()
		}
	}
	if cfg.BinPath == "" || cfg.ConfigPath == "" {
		return 1
	}
	fi, err := os.Stdin.Stat()
	if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		return 1
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	cmd := exec.Command(cfg.BinPath, "server", "--config-file="+cfg.ConfigPath, "--pidfile="+cfg.PIDPath)
	configureSupervisorChildPlatform(cmd)
	cmd.Env = withEnvOverride(os.Environ(), "CLICKHOUSE_WATCHDOG_ENABLE", "0")
	cmd.Stderr = os.Stderr

	startErrCh := make(chan error, 1)
	childDone := make(chan error, 1)
	go func() {
		// Pin the OS thread that forks ClickHouse until ClickHouse exits so
		// Linux Pdeathsig only triggers if this supervisor process actually dies.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if err := cmd.Start(); err != nil {
			startErrCh <- err
			return
		}
		startErrCh <- nil
		childDone <- cmd.Wait()
	}()

	if err := <-startErrCh; err != nil {
		fmt.Fprintf(os.Stderr, "clickhouse supervisor: starting server: %v\n", err)
		return 1
	}

	parentCtrl := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(io.LimitReader(os.Stdin, 64))
		parentCtrl <- strings.TrimSpace(string(data))
	}()

	var grace time.Duration
	select {
	case waitErr := <-childDone:
		if waitErr == nil {
			return 0
		}
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() > 0 {
			return exitErr.ExitCode()
		}
		return 1

	case msg := <-parentCtrl:
		grace = parseSupervisorStopGrace(msg, cfg.Ephemeral)

	case <-sigCh:
		grace = subprocessShutdownTimeout
	}

	childExited := false
	_ = cmd.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(grace)
	select {
	case <-childDone:
		timer.Stop()
		childExited = true
	case <-timer.C:
		killProcessGroup(cmd.Process.Pid)
		_ = cmd.Process.Signal(syscall.SIGKILL)
		killTimer := time.NewTimer(subprocessKillWaitTimeout)
		select {
		case <-childDone:
			killTimer.Stop()
			childExited = true
		case <-killTimer.C:
		}
	}

	if !childExited {
		// Child termination was not confirmed; preserve runtime/data dirs and
		// report failure so the parent does not delete files under a live process.
		return supervisorExitChildNotStopped
	}

	if cfgDir := filepath.Dir(cfg.ConfigPath); cfgDir != "" && strings.HasPrefix(filepath.Base(cfgDir), "inngest-clickhouse-cfg-") {
		_ = os.RemoveAll(cfgDir)
	}
	if cfg.Ephemeral && cfg.DataDir != "" && strings.HasPrefix(filepath.Base(cfg.DataDir), "inngest-clickhouse-") {
		_ = os.RemoveAll(cfg.DataDir)
	}
	return 0
}

func parseSupervisorStopGrace(msg string, ephemeral bool) time.Duration {
	if msg == "stop" {
		return subprocessShutdownTimeout
	}
	if rest, ok := strings.CutPrefix(msg, "stop "); ok {
		if ms, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil {
			if ms <= 0 {
				return 0
			}
			d := time.Duration(ms) * time.Millisecond
			if d > subprocessShutdownTimeout {
				return subprocessShutdownTimeout
			}
			return d
		}
	}
	// On parent death (stdin EOF -> empty msg), give persistent servers the
	// full graceful shutdown budget so data flushes cleanly before SIGKILL.
	if !ephemeral {
		return subprocessShutdownTimeout
	}
	return subprocessCancelledShutdownTimeout
}

const staleEphemeralDirMinAge = 2 * time.Minute

// sweepStaleEphemeralDirs removes leftover inngest-clickhouse-* temp dirs from
// prior hard crashes that carry the driver's managed-dir marker and whose
// .lock can be acquired non-blockingly (guaranteeing no live devserver or
// supervisor owns them).
func sweepStaleEphemeralDirs() {
	sweepStaleEphemeralDirsIn(os.TempDir(), staleEphemeralDirMinAge)
}

func isOwnedByCurrentUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}

func hasManagedDirMarker(dataDir string) bool {
	fi, err := os.Lstat(filepath.Join(dataDir, managedDirMarker))
	return err == nil && fi.Mode().IsRegular() && isOwnedByCurrentUser(fi) && fi.Mode().Perm()&0o022 == 0
}

// verifyExistingCacheHierarchy walks from cacheDir down toward targetDir and
// validates every component that already exists on disk before MkdirAll runs,
// preventing symlink traversal through an intermediate component such as
// <cacheDir>/bin.
func verifyExistingCacheHierarchy(cacheDir, targetDir string) error {
	root := filepath.Clean(cacheDir)
	target := filepath.Clean(targetDir)
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("clickhouse: target cache dir %q escapes cache root %q", targetDir, cacheDir)
	}
	cur := root
	parts := []string{""}
	if rel != "." {
		parts = append(parts, strings.Split(rel, string(filepath.Separator))...)
	}
	for _, p := range parts {
		if p != "" {
			cur = filepath.Join(cur, p)
		}
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("clickhouse: inspecting cache directory %q: %w", cur, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("clickhouse: refusing to use symlinked cache directory %q", cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("clickhouse: cache path %q is not a directory", cur)
		}
		if !isOwnedByCurrentUser(fi) {
			return fmt.Errorf("clickhouse: refusing to use cache directory %q not owned by current user", cur)
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("clickhouse: refusing to use group/world-writable cache directory %q (mode %04o)", cur, fi.Mode().Perm())
		}
	}
	return nil
}

// verifyCacheDirSafety walks from targetDir up through cacheDir and ensures
// every directory in the cache hierarchy is a real directory (not a symlink),
// owned by the current effective UID, and not group- or world-writable.
func verifyCacheDirSafety(cacheDir, targetDir string) error {
	root := filepath.Clean(cacheDir)
	cur := filepath.Clean(targetDir)
	for {
		fi, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("clickhouse: inspecting cache directory %q: %w", cur, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("clickhouse: refusing to use symlinked cache directory %q", cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("clickhouse: cache path %q is not a directory", cur)
		}
		if !isOwnedByCurrentUser(fi) {
			return fmt.Errorf("clickhouse: refusing to use cache directory %q not owned by current user", cur)
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("clickhouse: refusing to use group/world-writable cache directory %q (mode %04o)", cur, fi.Mode().Perm())
		}
		if cur == root {
			return nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

// verifyCachedBinarySafety verifies that a cached binary and its enclosing
// cache hierarchy under cacheDir are regular files/dirs (no symlinks), owned
// by the current effective UID, and not group- or world-writable.
func verifyCachedBinarySafety(cacheDir, binPath string) error {
	fi, err := os.Lstat(binPath)
	if err != nil {
		return fmt.Errorf("clickhouse: inspecting cached binary %q: %w", binPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("clickhouse: refusing to execute symlinked cached binary %q", binPath)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("clickhouse: cached binary %q is not a regular file", binPath)
	}
	if !isOwnedByCurrentUser(fi) {
		return fmt.Errorf("clickhouse: refusing to execute cached binary %q not owned by current user", binPath)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("clickhouse: refusing to execute group/world-writable cached binary %q (mode %04o)", binPath, fi.Mode().Perm())
	}
	return verifyCacheDirSafety(cacheDir, filepath.Dir(binPath))
}

func sweepStaleEphemeralDirsIn(tmpDir string, minAge time.Duration) {
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-minAge)
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() || !strings.HasPrefix(entry.Name(), "inngest-clickhouse-") {
			continue
		}
		dir := filepath.Join(tmpDir, entry.Name())
		info, err := os.Lstat(dir)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.ModTime().After(cutoff) {
			continue
		}
		if !isOwnedByCurrentUser(info) || info.Mode().Perm()&0o022 != 0 {
			// Owned by another local user or writable by others; never touch it.
			continue
		}
		if !hasManagedDirMarker(dir) {
			// Not created by this driver; never create .lock or remove it.
			continue
		}
		lockFile, err := acquireDataDirLock(dir)
		if err != nil {
			// Locked by a live ClickHouse process or supervisor; leave untouched.
			continue
		}
		if reapStalePIDFile(filepath.Join(dir, "clickhouse.pid"), filepath.Join(dir, "config.xml")) {
			_ = os.RemoveAll(dir)
		}
		releaseDataDirLock(lockFile)
	}
}

func acquireDataDirLock(dataDir string) (*os.File, error) {
	lockPath := filepath.Join(dataDir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("clickhouse: opening data dir lock %q: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("clickhouse: data dir %q is already locked by another ClickHouse process", dataDir)
		}
		return nil, fmt.Errorf("clickhouse: acquiring data dir lock %q: %w", lockPath, err)
	}
	return f, nil
}

func releaseDataDirLock(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// reapStalePIDFile checks whether pidPath references an orphaned ClickHouse
// process owned by this driver's config/pidfile and terminates it cleanly
// before removing the stale pidfile. It returns true only when no potentially
// live managed process remains (or no pidfile exists), and false when identity
// verification or termination fails (leaving pidPath intact).
func reapStalePIDFile(pidPath, cfgPath string) bool {
	if fi, err := os.Lstat(pidPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		// Unconditionally remove any symlinked pidfile (including dangling
		// symlinks where ReadFile would fail) so ClickHouse never writes its
		// PID through a planted symlink.
		_ = os.Remove(pidPath)
		return true
	}
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return os.IsNotExist(err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 || pid == os.Getpid() {
		_ = os.Remove(pidPath)
		return true
	}

	if err := syscall.Kill(pid, 0); err != nil {
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
			// ESRCH: process does not exist. EPERM: owned by another user, so
			// it cannot be our ClickHouse child (PID recycled).
			_ = os.Remove(pidPath)
			return true
		}
		return false
	}
	if !isPIDAlive(pid) {
		_ = os.Remove(pidPath)
		return true
	}

	switch checkManagedClickHousePID(pid, cfgPath, pidPath) {
	case pidMatchManaged:
		if !terminatePID(pid, 3*time.Second) {
			return false
		}
		_ = os.Remove(pidPath)
		return true
	case pidMatchUnrelated:
		// Confirmed PID was recycled to an unrelated process.
		_ = os.Remove(pidPath)
		return true
	default:
		// Identity could not be verified (e.g. unreadable /proc/<pid>/cmdline);
		// preserve the pidfile and refuse to treat the directory as safe.
		return false
	}
}

// isPIDAlive reports whether pid refers to a live (non-zombie) process.
func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return errors.Is(err, syscall.EPERM)
	}
	// On Linux, a killed/exited orphan remains a zombie until PID 1 reaps it;
	// kill(pid, 0) still succeeds on zombies, so check /proc/<pid>/status.
	if status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
		for _, line := range strings.Split(string(status), "\n") {
			if rest, ok := strings.CutPrefix(line, "State:"); ok {
				state := strings.TrimSpace(rest)
				if strings.HasPrefix(state, "Z") || strings.HasPrefix(state, "X") {
					return false
				}
				break
			}
		}
	}
	return true
}

// forceKillManagedPIDFile immediately SIGKILLs the process group of the PID
// recorded in pidPath if it is verified to be our ClickHouse child for
// cfgPath/pidPath. Used as a last-resort fallback when supervisor shutdown
// times out.
func forceKillManagedPIDFile(pidPath, cfgPath string) {
	if pidPath == "" {
		return
	}
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return
	}
	if !isPIDAlive(pid) {
		return
	}
	if !isManagedClickHousePID(pid, cfgPath, pidPath) {
		return
	}
	killProcessGroup(pid)
	_ = syscall.Kill(pid, syscall.SIGKILL)
	killDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(killDeadline) {
		if !isPIDAlive(pid) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func terminatePID(pid int, grace time.Duration) bool {
	if pid <= 0 || pid == os.Getpid() {
		return true
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !isPIDAlive(pid) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}

	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
	killDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(killDeadline) {
		if !isPIDAlive(pid) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return !isPIDAlive(pid)
}

type pidMatchResult int

const (
	pidMatchUnknown pidMatchResult = iota
	pidMatchManaged
	pidMatchUnrelated
)

// isManagedClickHousePID checks that pid's full command line carries this
// driver instance's exact --config-file or --pidfile argument so stale PID
// cleanup can never signal an unrelated process or ClickHouse installation.
func isManagedClickHousePID(pid int, cfgPath, pidPath string) bool {
	return checkManagedClickHousePID(pid, cfgPath, pidPath) == pidMatchManaged
}

// checkManagedClickHousePID distinguishes between a confirmed managed
// ClickHouse process, a confirmed unrelated (recycled) process, and an
// unverifiable PID (e.g. empty/unreadable /proc/<pid>/cmdline).
//
// Prefers /proc/<pid>/cmdline on Linux (works in minimal container images such
// as debian:stable-slim and Alpine/busybox that lack procps `ps -p`), falling
// back to `ps -p <pid> -o args=` on systems without procfs (e.g. macOS).
func checkManagedClickHousePID(pid int, cfgPath, pidPath string) pidMatchResult {
	if cfgPath == "" && pidPath == "" {
		return pidMatchUnknown
	}
	if argv, ok := readProcCmdlineArgv(pid); ok {
		if len(argv) == 0 {
			return pidMatchUnknown
		}
		if argvMatchesManagedPaths(argv, cfgPath, pidPath) {
			return pidMatchManaged
		}
		return pidMatchUnrelated
	}
	if hasProcSelfCmdline() {
		return pidMatchUnknown
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "args=").Output()
	if err != nil {
		return pidMatchUnknown
	}
	cmdline := strings.TrimSpace(string(out))
	if cmdline == "" {
		return pidMatchUnknown
	}
	if cmdlineMatchesManagedPaths(cmdline, cfgPath, pidPath) {
		return pidMatchManaged
	}
	return pidMatchUnrelated
}

func configureVersionCheckCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			killProcessGroup(cmd.Process.Pid)
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 500 * time.Millisecond
}

func hasProcSelfCmdline() bool {
	_, err := os.Stat("/proc/self/cmdline")
	return err == nil
}

func readProcCmdlineArgv(pid int) ([]string, bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, false
	}
	return parseProcCmdline(raw), true
}

func parseProcCmdline(raw []byte) []string {
	raw = bytes.TrimRight(raw, "\x00")
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	argv := make([]string, 0, len(parts))
	for _, p := range parts {
		argv = append(argv, string(p))
	}
	return argv
}

func managedPathTokens(cfgPath, pidPath string) []string {
	var tokens []string
	addPathTokens := func(flag, p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		tokens = append(tokens, flag+clean)
		if dir, err := filepath.EvalSymlinks(filepath.Dir(clean)); err == nil {
			resolved := filepath.Join(dir, filepath.Base(clean))
			if resolved != clean {
				tokens = append(tokens, flag+resolved)
			}
		}
	}
	addPathTokens("--config-file=", cfgPath)
	addPathTokens("--pidfile=", pidPath)
	return tokens
}

func argvMatchesManagedPaths(argv []string, cfgPath, pidPath string) bool {
	if len(argv) < 2 {
		return false
	}
	tokens := managedPathTokens(cfgPath, pidPath)
	for _, arg := range argv[1:] {
		for _, tok := range tokens {
			if arg == tok {
				return true
			}
		}
	}
	return false
}

func cmdlineMatchesManagedPaths(cmdline, cfgPath, pidPath string) bool {
	for _, tok := range managedPathTokens(cfgPath, pidPath) {
		if cmdlineHasArgToken(cmdline, tok) {
			return true
		}
	}
	return false
}

// cmdlineHasArgToken checks whether tok appears as a complete argument in a
// ps args= line (preceded by whitespace and followed by whitespace or end of
// line), handling paths that may contain spaces.
func cmdlineHasArgToken(cmdline, tok string) bool {
	if tok == "" {
		return false
	}
	search := cmdline
	for {
		idx := strings.Index(search, tok)
		if idx < 0 {
			return false
		}
		leftOK := idx > 0 && isASCIIWhitespace(search[idx-1])
		end := idx + len(tok)
		rightOK := end == len(search) || isASCIIWhitespace(search[end])
		if leftOK && rightOK {
			return true
		}
		search = search[idx+1:]
	}
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}
