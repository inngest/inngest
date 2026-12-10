//go:build unix

package driver

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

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

// startParentDeathWatcher spawns a tiny detached POSIX shell watcher holding
// the read end of a pipe whose write end is owned by this process. On normal
// shutdown, calling the returned disarm func writes "ok\n" and closes the pipe
// so the watcher exits cleanly without touching childPID. If this process dies
// uncleanly (e.g. SIGKILL on macOS or Linux), the kernel closes the pipe,
// causing the watcher to receive EOF, terminate childPID (SIGTERM then
// SIGKILL to its process group), and remove ephemeralDir when non-empty.
//
// Unlike Linux's PR_SET_PDEATHSIG (which is tied to the spawning OS thread and
// can fire prematurely when the Go runtime exits an OS thread), a pipe FD is
// process-scoped and works identically on macOS and Linux.
func startParentDeathWatcher(childPID int, ephemeralDir string) func() {
	if childPID <= 0 {
		return func() {}
	}
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return func() {}
	}

	const script = `read line <&3
if [ "$line" != "ok" ]; then
  kill -TERM "$1" 2>/dev/null
  i=0
  while [ "$i" -lt 20 ] && kill -0 "$1" 2>/dev/null; do
    sleep 0.1
    i=$((i+1))
  done
  kill -KILL -"$1" "$1" 2>/dev/null
  if [ -n "$2" ]; then
    rm -rf "$2" 2>/dev/null
  fi
fi`

	watcher := exec.Command("/bin/sh", "-c", script, "inngest-ch-watcher", strconv.Itoa(childPID), ephemeralDir)
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	watcher.ExtraFiles = []*os.File{pipeR}

	if err := watcher.Start(); err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		return func() {}
	}
	// Close our copy of the read end immediately so only the watcher holds it.
	_ = pipeR.Close()

	// Reap the watcher when it exits on clean shutdown so it never lingers as a zombie.
	go func() {
		_ = watcher.Wait()
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			_, _ = pipeW.WriteString("ok\n")
			_ = pipeW.Close()
		})
	}
}

const staleEphemeralDirMinAge = 2 * time.Minute

// sweepStaleEphemeralDirs removes leftover inngest-clickhouse-* temp dirs from
// prior hard crashes whose .lock can be acquired non-blockingly (guaranteeing
// no live devserver owns them).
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
			// Locked by a live ClickHouse process; leave untouched.
			continue
		}
		reapStalePIDFile(filepath.Join(dir, "clickhouse.pid"))
		releaseDataDirLock(lockFile)
		_ = os.RemoveAll(dir)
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
// process left behind after a prior crash (for example, SIGKILL of the parent)
// and terminates it cleanly before removing the stale pidfile.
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

	_ = syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(3 * time.Second)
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
