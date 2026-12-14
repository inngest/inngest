//go:build unix

package driver

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

	cmd := exec.Command(cfg.BinPath, "server", "--config-file="+cfg.ConfigPath, "--pidfile="+cfg.PIDPath)
	configureSubprocessPlatform(cmd)
	cmd.Env = withEnvOverride(os.Environ(), "CLICKHOUSE_WATCHDOG_ENABLE", "0")
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "clickhouse supervisor: starting server: %v\n", err)
		return 1
	}

	childDone := make(chan error, 1)
	go func() {
		childDone <- cmd.Wait()
	}()

	parentCtrl := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(io.LimitReader(os.Stdin, 16))
		parentCtrl <- strings.TrimSpace(string(data))
	}()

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
		grace := subprocessCancelledShutdownTimeout
		if msg == "stop" {
			grace = subprocessShutdownTimeout
		}

		_ = cmd.Process.Signal(syscall.SIGTERM)
		timer := time.NewTimer(grace)
		select {
		case <-childDone:
			timer.Stop()
		case <-timer.C:
			killProcessGroup(cmd.Process.Pid)
			_ = cmd.Process.Signal(syscall.SIGKILL)
			<-childDone
		}

		if cfg.Ephemeral && cfg.DataDir != "" && strings.HasPrefix(filepath.Base(cfg.DataDir), "inngest-clickhouse-") {
			_ = os.RemoveAll(cfg.DataDir)
		}
		return 0
	}
}

const staleEphemeralDirMinAge = 2 * time.Minute

// sweepStaleEphemeralDirs removes leftover inngest-clickhouse-* temp dirs from
// prior hard crashes whose .lock can be acquired non-blockingly (guaranteeing
// no live devserver or supervisor owns them).
func sweepStaleEphemeralDirs() {
	tmpDir := os.TempDir()
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-staleEphemeralDirMinAge)
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "inngest-clickhouse-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		dir := filepath.Join(tmpDir, entry.Name())
		lockFile, err := acquireDataDirLock(dir)
		if err != nil {
			// Locked by a live ClickHouse process or supervisor; leave untouched.
			continue
		}
		reapStalePIDFile(filepath.Join(dir, "clickhouse.pid"))
		_ = os.RemoveAll(dir)
		releaseDataDirLock(lockFile)
	}
}

func acquireDataDirLock(dataDir string) (*os.File, error) {
	lockPath := filepath.Join(dataDir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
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
// process left behind after a prior crash and terminates it cleanly before
// removing the stale pidfile.
func reapStalePIDFile(pidPath string) {
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return
	}
	defer func() { _ = os.Remove(pidPath) }()

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return
	}

	if err := syscall.Kill(pid, 0); err != nil {
		return
	}
	if !isClickHousePID(pid) {
		return
	}

	terminatePID(pid, 3*time.Second)
}

func terminatePID(pid int, grace time.Duration) {
	if pid <= 0 || pid == os.Getpid() {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}

	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
	killDeadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(killDeadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func isClickHousePID(pid int) bool {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return false
	}
	base := strings.ToLower(filepath.Base(strings.TrimSpace(string(out))))
	return base == "clickhouse" || base == "clickhouse-server" || strings.HasPrefix(base, "clickhouse-")
}
