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

func testSupervisorCommand(cfg SupervisorConfig) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "-test.run=^TestSupervisorRunHelper$")
	cmd.Env = append(os.Environ(),
		"GOMAXPROCS=1",
		"INNGEST_TEST_SUP_RUN=1",
		"INNGEST_TEST_SUP_BIN="+cfg.BinPath,
		"INNGEST_TEST_SUP_CFG="+cfg.ConfigPath,
		"INNGEST_TEST_SUP_PID="+cfg.PIDPath,
		"INNGEST_TEST_SUP_DIR="+cfg.DataDir,
		"INNGEST_TEST_SUP_EPHEM="+strconv.FormatBool(cfg.Ephemeral),
		"INNGEST_TEST_SUP_LOCKFD="+strconv.Itoa(cfg.LockFD),
	)
	return cmd, nil
}

func TestSupervisorRunHelper(t *testing.T) {
	if os.Getenv("INNGEST_TEST_SUP_RUN") != "1" {
		return
	}
	lockFD, _ := strconv.Atoi(os.Getenv("INNGEST_TEST_SUP_LOCKFD"))
	code := RunSubprocessSupervisor(SupervisorConfig{
		BinPath:    os.Getenv("INNGEST_TEST_SUP_BIN"),
		ConfigPath: os.Getenv("INNGEST_TEST_SUP_CFG"),
		PIDPath:    os.Getenv("INNGEST_TEST_SUP_PID"),
		DataDir:    os.Getenv("INNGEST_TEST_SUP_DIR"),
		Ephemeral:  os.Getenv("INNGEST_TEST_SUP_EPHEM") == "true",
		LockFD:     lockFD,
	})
	os.Exit(code)
}

func TestSupervisorParentHelper(t *testing.T) {
	if os.Getenv("INNGEST_TEST_SUP_PARENT") != "1" {
		return
	}
	dataDir := os.Getenv("INNGEST_TEST_SUP_DIR")
	binPath := os.Getenv("INNGEST_TEST_SUP_BIN")
	cfgPath := filepath.Join(dataDir, "config.xml")
	pidPath := filepath.Join(dataDir, "clickhouse.pid")

	lockFile, err := acquireDataDirLock(dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "acquireDataDirLock: %v\n", err)
		os.Exit(2)
	}
	supCmd, err := testSupervisorCommand(SupervisorConfig{
		BinPath:    binPath,
		ConfigPath: cfgPath,
		PIDPath:    pidPath,
		DataDir:    dataDir,
		Ephemeral:  true,
		LockFD:     3,
	})
	if err != nil {
		os.Exit(3)
	}
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		os.Exit(4)
	}
	configureSubprocessPlatform(supCmd)
	supCmd.Stdin = pipeR
	supCmd.ExtraFiles = []*os.File{lockFile}
	if err := supCmd.Start(); err != nil {
		os.Exit(5)
	}
	_ = pipeR.Close()
	// Close parent's duplicate FD without LOCK_UN so supervisor owns the flock.
	_ = lockFile.Close()

	// Wait until the fake server writes its pidfile.
	deadline := time.Now().Add(5 * time.Second)
	var childPID string
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(pidPath)
		if err == nil && strings.TrimSpace(string(b)) != "" {
			childPID = strings.TrimSpace(string(b))
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if childPID == "" {
		os.Exit(6)
	}

	fmt.Printf("CHILD_PID=%s\n", childPID)
	// Keep pipeW open and block until killed by SIGKILL.
	defer func() { _ = pipeW.Close() }()
	select {}
}

func writeFakeClickHouseServer(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "fake-clickhouse")
	// Writes its own PID to --pidfile=<path> and sleeps until signaled.
	script := `#!/bin/sh
pidfile=""
for arg in "$@"; do
  case "$arg" in
    --pidfile=*) pidfile="${arg#--pidfile=}" ;;
  esac
done
if [ -n "$pidfile" ]; then
  echo "$$" > "$pidfile"
fi
exec sleep 60
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake clickhouse: %v", err)
	}
	return p
}

func TestDefaultCLISupervisorCommand(t *testing.T) {
	cmd, err := defaultCLISupervisorCommand(SupervisorConfig{
		BinPath:    "/usr/local/bin/clickhouse",
		ConfigPath: "/tmp/inngest-clickhouse-abc/config.xml",
		PIDPath:    "/tmp/inngest-clickhouse-abc/clickhouse.pid",
		DataDir:    "/tmp/inngest-clickhouse-abc",
		Ephemeral:  true,
		LockFD:     3,
	})
	if err != nil {
		t.Fatalf("defaultCLISupervisorCommand: %v", err)
	}
	wantArgs := []string{
		"clickhouse", "watch",
		"--bin", "/usr/local/bin/clickhouse",
		"--config", "/tmp/inngest-clickhouse-abc/config.xml",
		"--pidfile", "/tmp/inngest-clickhouse-abc/clickhouse.pid",
		"--data-dir", "/tmp/inngest-clickhouse-abc",
		"--ephemeral",
		"--lock-fd", "3",
	}
	if got := cmd.Args[1:]; !reflect.DeepEqual(got, wantArgs) {
		t.Fatalf("args = %v, want %v", got, wantArgs)
	}
}

func TestSupervisor_KillsChildRemovesDirAndHoldsLockOnParentSIGKILL(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	binDir := t.TempDir()
	fakeBin := writeFakeClickHouseServer(t, binDir)

	ephemeralDir := filepath.Join(t.TempDir(), "inngest-clickhouse-sup-sigkill")
	if err := os.MkdirAll(ephemeralDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	parent := exec.Command(exe, "-test.run=^TestSupervisorParentHelper$")
	parent.Env = append(os.Environ(),
		"INNGEST_TEST_SUP_PARENT=1",
		"INNGEST_TEST_SUP_DIR="+ephemeralDir,
		"INNGEST_TEST_SUP_BIN="+fakeBin,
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
	rawPID, ok := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "CHILD_PID=")
	if !ok {
		_ = parent.Process.Kill()
		_ = parent.Wait()
		t.Fatalf("unexpected helper output %q", scanner.Text())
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

	// Even though the parent closed its copy of lockFile, the supervisor must
	// still hold the exclusive flock continuously.
	if lf, err := acquireDataDirLock(ephemeralDir); err == nil {
		releaseDataDirLock(lf)
		_ = parent.Process.Kill()
		_ = parent.Wait()
		t.Fatal("expected supervisor to hold data-dir flock after parent handoff")
	}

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

	t.Fatalf("supervisor did not clean up after parent SIGKILL: pidAlive=%v dirExists=%v",
		syscall.Kill(childPID, 0) == nil,
		func() bool { _, err := os.Stat(ephemeralDir); return err == nil }(),
	)
}

func TestSupervisor_GracefulStopTerminatesChildAndReleasesLock(t *testing.T) {
	binDir := t.TempDir()
	fakeBin := writeFakeClickHouseServer(t, binDir)

	persistDir := filepath.Join(t.TempDir(), "clickhouse")
	if err := os.MkdirAll(persistDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	pidPath := filepath.Join(persistDir, "clickhouse.pid")
	cfgPath := filepath.Join(persistDir, "config.xml")

	lockFile, err := acquireDataDirLock(persistDir)
	if err != nil {
		t.Fatalf("acquireDataDirLock: %v", err)
	}

	supCmd, err := testSupervisorCommand(SupervisorConfig{
		BinPath:    fakeBin,
		ConfigPath: cfgPath,
		PIDPath:    pidPath,
		DataDir:    persistDir,
		Ephemeral:  false,
		LockFD:     3,
	})
	if err != nil {
		releaseDataDirLock(lockFile)
		t.Fatalf("testSupervisorCommand: %v", err)
	}
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		releaseDataDirLock(lockFile)
		t.Fatalf("os.Pipe: %v", err)
	}
	configureSubprocessPlatform(supCmd)
	supCmd.Stdin = pipeR
	supCmd.ExtraFiles = []*os.File{lockFile}
	if err := supCmd.Start(); err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		releaseDataDirLock(lockFile)
		t.Fatalf("supCmd.Start: %v", err)
	}
	_ = pipeR.Close()
	_ = lockFile.Close()

	// Wait for child to write pidfile.
	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidPath); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if childPID == 0 {
		_ = pipeW.Close()
		_ = supCmd.Wait()
		t.Fatal("timed out waiting for supervised child pidfile")
	}

	// Send graceful stop and wait for supervisor exit.
	_, _ = pipeW.WriteString("stop\n")
	_ = pipeW.Close()
	if err := supCmd.Wait(); err != nil {
		t.Fatalf("supervisor exited with error on graceful stop: %v", err)
	}

	if err := syscall.Kill(childPID, 0); err == nil {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("child pid %d still alive after supervisor graceful stop", childPID)
	}
	if _, err := os.Stat(persistDir); err != nil {
		t.Fatalf("persistent dir %q was unexpectedly removed: %v", persistDir, err)
	}
	lf2, err := acquireDataDirLock(persistDir)
	if err != nil {
		t.Fatalf("expected flock to be released after supervisor exit: %v", err)
	}
	releaseDataDirLock(lf2)
}

func TestSupervisor_NonPipeStdinSafety(t *testing.T) {
	code := RunSubprocessSupervisor(SupervisorConfig{
		BinPath:    "/nonexistent/clickhouse",
		ConfigPath: "/nonexistent/config.xml",
	})
	if code == 0 {
		t.Fatal("expected non-zero exit when stdin is not a pipe")
	}
}
