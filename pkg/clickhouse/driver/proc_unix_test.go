//go:build unix

package driver

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testWatcherCommand(childPID int, ephemeralDir string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "-test.run=^TestParentDeathWatcherRunHelper$")
	cmd.Env = append(os.Environ(),
		"GOMAXPROCS=1",
		"INNGEST_TEST_WATCHER_RUN=1",
		"INNGEST_TEST_WATCHER_PID="+strconv.Itoa(childPID),
		"INNGEST_TEST_WATCHER_DIR="+ephemeralDir,
	)
	return cmd, nil
}

func TestParentDeathWatcherRunHelper(t *testing.T) {
	if os.Getenv("INNGEST_TEST_WATCHER_RUN") != "1" {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(os.Getenv("INNGEST_TEST_WATCHER_PID")))
	if err != nil {
		os.Exit(2)
	}
	RunParentDeathWatcher(pid, os.Getenv("INNGEST_TEST_WATCHER_DIR"))
	os.Exit(0)
}

func TestParentDeathWatcherParentHelper(t *testing.T) {
	if os.Getenv("INNGEST_TEST_WATCHER_PARENT") != "1" {
		return
	}

	setWatcherCommand(testWatcherCommand)

	ephemeralDir := os.Getenv("INNGEST_TEST_WATCHER_DIR")
	child := exec.Command("sleep", "60")
	configureSubprocessPlatform(child)
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "starting sleep child: %v\n", err)
		os.Exit(2)
	}

	_ = startParentDeathWatcher(child.Process.Pid, ephemeralDir)

	// Signal the parent test with the child PID, then block until SIGKILL.
	fmt.Printf("CHILD_PID=%d\n", child.Process.Pid)
	select {}
}

func TestDefaultCLIWatcherCommand(t *testing.T) {
	cmd, err := defaultCLIWatcherCommand(12345, "/tmp/inngest-clickhouse-abc")
	if err != nil {
		t.Fatalf("defaultCLIWatcherCommand: %v", err)
	}
	wantArgs := []string{"clickhouse", "watch", "--pid", "12345", "--ephemeral-dir", "/tmp/inngest-clickhouse-abc"}
	if got := cmd.Args[1:]; !reflect.DeepEqual(got, wantArgs) {
		t.Fatalf("args = %v, want %v", got, wantArgs)
	}

	cmdNoDir, err := defaultCLIWatcherCommand(12345, "")
	if err != nil {
		t.Fatalf("defaultCLIWatcherCommand(no dir): %v", err)
	}
	wantNoDir := []string{"clickhouse", "watch", "--pid", "12345"}
	if got := cmdNoDir.Args[1:]; !reflect.DeepEqual(got, wantNoDir) {
		t.Fatalf("args(no dir) = %v, want %v", got, wantNoDir)
	}
}

func TestParentDeathWatcher_KillsChildAndRemovesDirOnSIGKILL(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	ephemeralDir := filepath.Join(t.TempDir(), "inngest-clickhouse-watcher-test")
	if err := os.MkdirAll(ephemeralDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	parent := exec.Command(exe, "-test.run=^TestParentDeathWatcherParentHelper$")
	parent.Env = append(os.Environ(),
		"INNGEST_TEST_WATCHER_PARENT=1",
		"INNGEST_TEST_WATCHER_DIR="+ephemeralDir,
	)
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := parent.Start(); err != nil {
		t.Fatalf("parent.Start: %v", err)
	}

	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		_ = parent.Process.Kill()
		_ = parent.Wait()
		t.Fatalf("failed reading child PID from helper: %v", scanner.Err())
	}
	line := strings.TrimSpace(scanner.Text())
	rawPID, ok := strings.CutPrefix(line, "CHILD_PID=")
	if !ok {
		_ = parent.Process.Kill()
		_ = parent.Wait()
		t.Fatalf("unexpected helper output %q", line)
	}
	childPID, err := strconv.Atoi(rawPID)
	if err != nil || childPID <= 0 {
		_ = parent.Process.Kill()
		_ = parent.Wait()
		t.Fatalf("invalid child PID %q: %v", rawPID, err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-childPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	// Simulate an unclean crash (SIGKILL) of the parent process.
	if err := parent.Process.Kill(); err != nil {
		t.Fatalf("killing helper parent: %v", err)
	}
	_ = parent.Wait()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pidDead := syscall.Kill(childPID, 0) != nil
		_, statErr := os.Stat(ephemeralDir)
		dirGone := os.IsNotExist(statErr)
		if pidDead && dirGone {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("watcher did not clean up after parent SIGKILL: pidAlive=%v dirExists=%v",
		syscall.Kill(childPID, 0) == nil,
		func() bool { _, err := os.Stat(ephemeralDir); return err == nil }(),
	)
}

func TestParentDeathWatcher_DisarmLeavesChildAndDirIntact(t *testing.T) {
	setWatcherCommand(testWatcherCommand)
	t.Cleanup(func() { setWatcherCommand(nil) })

	ephemeralDir := filepath.Join(t.TempDir(), "inngest-clickhouse-disarm-test")
	if err := os.MkdirAll(ephemeralDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	child := exec.Command("sleep", "60")
	configureSubprocessPlatform(child)
	if err := child.Start(); err != nil {
		t.Fatalf("child.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
		_ = syscall.Kill(child.Process.Pid, syscall.SIGKILL)
		_ = child.Wait()
	})

	disarm := startParentDeathWatcher(child.Process.Pid, ephemeralDir)
	disarm()
	disarm() // idempotent

	// Give the watcher time to exit cleanly and confirm it did not touch child or dir.
	time.Sleep(250 * time.Millisecond)

	if err := syscall.Kill(child.Process.Pid, 0); err != nil {
		t.Fatalf("disarmed watcher killed child pid %d: %v", child.Process.Pid, err)
	}
	if _, err := os.Stat(ephemeralDir); err != nil {
		t.Fatalf("disarmed watcher removed dir %q: %v", ephemeralDir, err)
	}
}

func TestParentDeathWatcher_NonPipeStdinSafety(t *testing.T) {
	child := exec.Command("sleep", "60")
	configureSubprocessPlatform(child)
	if err := child.Start(); err != nil {
		t.Fatalf("child.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
		_ = syscall.Kill(child.Process.Pid, syscall.SIGKILL)
		_ = child.Wait()
	})

	watcher, err := testWatcherCommand(child.Process.Pid, "")
	if err != nil {
		t.Fatalf("testWatcherCommand: %v", err)
	}
	// Invoke watcher with /dev/null stdin (not a pipe); it must exit cleanly
	// without touching child.
	if err := watcher.Run(); err != nil {
		t.Fatalf("watcher with non-pipe stdin exited with error: %v", err)
	}

	if err := syscall.Kill(child.Process.Pid, 0); err != nil {
		t.Fatalf("watcher with non-pipe stdin killed child pid %d: %v", child.Process.Pid, err)
	}
}
