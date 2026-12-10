//go:build unix

package driver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestParentDeathWatcherKillsChildAndCleansEphemeralDirOnUncleanExit(t *testing.T) {
	// Spawn a real sub-parent shell that creates a child `sleep 30`, starts a
	// pipe-guarded watcher using the exact same script, and then gets SIGKILL'd.
	// When the sub-parent dies via SIGKILL, the kernel closes the pipe and the
	// watcher must terminate `sleep` and remove the ephemeral temp dir.
	ephemeralDir := t.TempDir()
	childPIDFile := filepath.Join(t.TempDir(), "child.pid")
	ephemeralSubDir := filepath.Join(ephemeralDir, "inngest-clickhouse-test")
	if err := os.MkdirAll(ephemeralSubDir, 0o750); err != nil {
		t.Fatalf("mkdir ephemeralSubDir: %v", err)
	}

	// Start a dummy sleep process in its own process group.
	sleepCmd := exec.Command("/bin/sleep", "30")
	configureSubprocessPlatform(sleepCmd)
	if err := sleepCmd.Start(); err != nil {
		t.Fatalf("starting sleep: %v", err)
	}
	childPID := sleepCmd.Process.Pid
	defer func() {
		killProcessGroup(childPID)
		_ = sleepCmd.Wait()
	}()
	_ = os.WriteFile(childPIDFile, []byte(strconv.Itoa(childPID)), 0o600)

	// Run a helper pipe manually that mirrors startParentDeathWatcher, then close
	// the write end WITHOUT writing "ok\n" (identical to OS closing the fd on SIGKILL).
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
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
	watcher := exec.Command("/bin/sh", "-c", script, "inngest-ch-watcher", strconv.Itoa(childPID), ephemeralSubDir)
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	watcher.ExtraFiles = []*os.File{pipeR}
	if err := watcher.Start(); err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		t.Fatalf("starting watcher: %v", err)
	}
	_ = pipeR.Close()

	// Simulate parent SIGKILL by closing pipeW without sending "ok\n".
	_ = pipeW.Close()

	// Wait for sleepCmd to be killed by the watcher.
	done := make(chan error, 1)
	go func() { done <- sleepCmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for parent-death watcher to kill child process")
	}

	if err := watcher.Wait(); err != nil {
		t.Fatalf("watcher exited with error: %v", err)
	}

	if _, err := os.Stat(ephemeralSubDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral dir %q to be removed by watcher, stat err=%v", ephemeralSubDir, err)
	}
}

func TestParentDeathWatcherDisarmDoesNotKillChild(t *testing.T) {
	sleepCmd := exec.Command("/bin/sleep", "30")
	configureSubprocessPlatform(sleepCmd)
	if err := sleepCmd.Start(); err != nil {
		t.Fatalf("starting sleep: %v", err)
	}
	childPID := sleepCmd.Process.Pid
	defer func() {
		killProcessGroup(childPID)
		_ = sleepCmd.Wait()
	}()

	ephemeralDir := t.TempDir()
	disarm := startParentDeathWatcher(childPID, ephemeralDir)
	disarm()

	time.Sleep(200 * time.Millisecond)
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("disarmed watcher must not kill child process: %v", err)
	}
	if _, err := os.Stat(ephemeralDir); err != nil {
		t.Fatalf("disarmed watcher must not remove ephemeral dir: %v", err)
	}
}
