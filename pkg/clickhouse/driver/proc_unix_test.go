//go:build unix

package driver

import (
	"bufio"
	"context"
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

func TestParseSupervisorStopGrace(t *testing.T) {
	if got := parseSupervisorStopGrace("stop", true); got != subprocessShutdownTimeout {
		t.Fatalf("stop = %v, want %v", got, subprocessShutdownTimeout)
	}
	if got := parseSupervisorStopGrace("stop 2000", true); got != 2*time.Second {
		t.Fatalf("stop 2000 = %v, want 2s", got)
	}
	if got := parseSupervisorStopGrace("stop 999999", true); got != subprocessShutdownTimeout {
		t.Fatalf("stop 999999 = %v, want clamped %v", got, subprocessShutdownTimeout)
	}
	if got := parseSupervisorStopGrace("stop 0", true); got != 0 {
		t.Fatalf("stop 0 = %v, want 0", got)
	}
	if got := parseSupervisorStopGrace("", true); got != subprocessCancelledShutdownTimeout {
		t.Fatalf("ephemeral empty = %v, want %v", got, subprocessCancelledShutdownTimeout)
	}
	if got := parseSupervisorStopGrace("", false); got != subprocessShutdownTimeout {
		t.Fatalf("persistent empty = %v, want %v", got, subprocessShutdownTimeout)
	}
}

func TestSupervisor_CancelledShutdownKillsStubbornChildWithoutHanging(t *testing.T) {
	binDir := t.TempDir()
	stubbornBin := filepath.Join(binDir, "stubborn-clickhouse")
	// Ignores SIGTERM and keeps running until SIGKILL, holding stderr open.
	script := `#!/bin/sh
trap '' TERM
pidfile=""
for arg in "$@"; do
  case "$arg" in
    --pidfile=*) pidfile="${arg#--pidfile=}" ;;
  esac
done
if [ -n "$pidfile" ]; then
  echo "$$" > "$pidfile"
fi
while true; do sleep 1; done
`
	if err := os.WriteFile(stubbornBin, []byte(script), 0o755); err != nil {
		t.Fatalf("writing stubborn script: %v", err)
	}

	ephemeralDir := filepath.Join(t.TempDir(), "inngest-clickhouse-stubborn")
	if err := os.MkdirAll(ephemeralDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := writeManagedDirMarker(ephemeralDir); err != nil {
		t.Fatalf("writeManagedDirMarker: %v", err)
	}
	cfgPath := filepath.Join(ephemeralDir, "config.xml")
	pidPath := filepath.Join(ephemeralDir, "clickhouse.pid")

	lockFile, err := acquireDataDirLock(ephemeralDir)
	if err != nil {
		t.Fatalf("acquireDataDirLock: %v", err)
	}

	supCmd, err := testSupervisorCommand(SupervisorConfig{
		BinPath:    stubbornBin,
		ConfigPath: cfgPath,
		PIDPath:    pidPath,
		DataDir:    ephemeralDir,
		Ephemeral:  true,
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
	stderr := newTailBuffer(subprocessStderrTailBytes)
	configureSubprocessPlatform(supCmd)
	supCmd.Stdin = pipeR
	supCmd.Stderr = stderr
	supCmd.ExtraFiles = []*os.File{lockFile}
	if err := supCmd.Start(); err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		releaseDataDirLock(lockFile)
		t.Fatalf("supCmd.Start: %v", err)
	}
	_ = pipeR.Close()
	_ = lockFile.Close()

	mp := &managedProcess{
		cmd:      supCmd,
		stderr:   stderr,
		exitCh:   make(chan struct{}),
		ctrlPipe: pipeW,
		cfgPath:  cfgPath,
		pidPath:  pidPath,
	}
	go func() {
		err := supCmd.Wait()
		mp.exitMu.Lock()
		mp.exitErr = err
		mp.exitMu.Unlock()
		mp.stopOnce.Do(func() { _ = mp.ctrlPipe.Close() })
		close(mp.exitCh)
	}()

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
		_ = mp.stop(context.Background())
		t.Fatal("timed out waiting for stubborn child pidfile")
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-childPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	// Cancel ctx before calling stop(): supervisor must receive the 2s grace
	// budget, escalate to SIGKILL on the stubborn child before parent's timer,
	// and stop() must return promptly without hanging or leaking childPID.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_ = mp.stop(cancelledCtx)
	elapsed := time.Since(start)
	if elapsed > 8*time.Second {
		t.Fatalf("stop(cancelledCtx) took too long: %v", elapsed)
	}
	if err := syscall.Kill(childPID, 0); err == nil {
		t.Fatalf("stubborn child pid %d survived cancelled stop", childPID)
	}
	if _, err := os.Stat(ephemeralDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral dir %q to be removed, stat err=%v", ephemeralDir, err)
	}
}

func TestSweepStaleEphemeralDirsRequiresManagedMarker(t *testing.T) {
	base := t.TempDir()
	oldTime := time.Now().Add(-10 * time.Minute)

	unmarked := filepath.Join(base, "inngest-clickhouse-unmarked")
	if err := os.MkdirAll(unmarked, 0o700); err != nil {
		t.Fatalf("MkdirAll unmarked: %v", err)
	}
	if err := os.Chtimes(unmarked, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes unmarked: %v", err)
	}

	marked := filepath.Join(base, "inngest-clickhouse-marked")
	if err := os.MkdirAll(marked, 0o700); err != nil {
		t.Fatalf("MkdirAll marked: %v", err)
	}
	if err := writeManagedDirMarker(marked); err != nil {
		t.Fatalf("writeManagedDirMarker: %v", err)
	}
	if err := os.Chtimes(marked, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes marked: %v", err)
	}

	sweepStaleEphemeralDirsIn(base, 2*time.Minute)

	if _, err := os.Stat(unmarked); err != nil {
		t.Fatalf("unmarked dir should not have been deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unmarked, ".lock")); !os.IsNotExist(err) {
		t.Fatalf("sweep should not create .lock inside unmarked dir")
	}
	if _, err := os.Stat(marked); !os.IsNotExist(err) {
		t.Fatalf("marked stale dir should have been removed, stat err=%v", err)
	}

	// Group/world-writable dir (e.g. crafted by another local user) must be skipped
	// even if it carries the marker file and is older than minAge.
	writable := filepath.Join(base, "inngest-clickhouse-writable")
	if err := os.MkdirAll(writable, 0o700); err != nil {
		t.Fatalf("MkdirAll writable: %v", err)
	}
	if err := writeManagedDirMarker(writable); err != nil {
		t.Fatalf("writeManagedDirMarker writable: %v", err)
	}
	if err := os.Chmod(writable, 0o777); err != nil {
		t.Fatalf("Chmod writable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(writable, 0o700) })
	if err := os.Chtimes(writable, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes writable: %v", err)
	}

	sweepStaleEphemeralDirsIn(base, 2*time.Minute)

	if _, err := os.Stat(writable); err != nil {
		t.Fatalf("world-writable dir should not have been removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(writable, ".lock")); !os.IsNotExist(err) {
		t.Fatalf("sweep should not create .lock inside world-writable dir")
	}
}

func TestReapStalePIDFileVerifiesCommandLine(t *testing.T) {
	t.Run("does not kill unrelated live process", func(t *testing.T) {
		dir := t.TempDir()
		pidPath := filepath.Join(dir, "clickhouse.pid")
		cfgPath := filepath.Join(dir, "config.xml")

		unrelated := exec.Command("sleep", "60")
		if err := unrelated.Start(); err != nil {
			t.Fatalf("starting unrelated sleep: %v", err)
		}
		t.Cleanup(func() {
			_ = unrelated.Process.Kill()
			_ = unrelated.Wait()
		})

		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(unrelated.Process.Pid)+"\n"), 0o600); err != nil {
			t.Fatalf("writing pidfile: %v", err)
		}

		reapStalePIDFile(pidPath, cfgPath)

		if err := syscall.Kill(unrelated.Process.Pid, 0); err != nil {
			t.Fatalf("unrelated process was unexpectedly killed: %v", err)
		}
		if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
			t.Fatalf("expected stale pidfile to be removed")
		}
	})

	t.Run("terminates orphaned server with matching config and pidfile args", func(t *testing.T) {
		dir := t.TempDir()
		pidPath := filepath.Join(dir, "clickhouse.pid")
		cfgPath := filepath.Join(dir, "config.xml")

		// Keep the sh process (with --config-file and --pidfile in its argv)
		// alive instead of exec'ing sleep so ps -o args= carries our flags.
		script := filepath.Join(dir, "fake-ch")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 60 &\nwait\n"), 0o755); err != nil {
			t.Fatalf("writing script: %v", err)
		}
		orphan := exec.Command("/bin/sh", script, "server", "--config-file="+cfgPath, "--pidfile="+pidPath)
		configureSubprocessPlatform(orphan)
		if err := orphan.Start(); err != nil {
			t.Fatalf("starting orphan: %v", err)
		}
		done := make(chan struct{})
		go func() {
			_ = orphan.Wait()
			close(done)
		}()
		t.Cleanup(func() {
			_ = syscall.Kill(-orphan.Process.Pid, syscall.SIGKILL)
			_ = orphan.Process.Kill()
			<-done
		})

		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(orphan.Process.Pid)+"\n"), 0o600); err != nil {
			t.Fatalf("writing pidfile: %v", err)
		}

		reapStalePIDFile(pidPath, cfgPath)

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("expected matching orphan process %d to be terminated", orphan.Process.Pid)
		}
	})
}

func TestCmdlineMatchesManagedPaths(t *testing.T) {
	cfg := "/tmp/inngest-clickhouse-123/config.xml"
	pid := "/tmp/inngest-clickhouse-123/clickhouse.pid"

	if !cmdlineMatchesManagedPaths("/usr/bin/clickhouse server --config-file="+cfg+" --pidfile="+pid, cfg, pid) {
		t.Fatal("expected exact match")
	}
	if cmdlineMatchesManagedPaths("/usr/bin/clickhouse server --config-file="+cfg+"2", cfg, pid) {
		t.Fatal("prefix suffix should not match")
	}
	if cmdlineMatchesManagedPaths("/usr/bin/clickhouse server --config-file=/etc/clickhouse-server/config.xml", cfg, pid) {
		t.Fatal("unrelated clickhouse installation should not match")
	}
}

func TestParseAndMatchProcCmdlineArgv(t *testing.T) {
	cfg := "/tmp/dir with spaces/config.xml"
	pid := "/tmp/dir with spaces/clickhouse.pid"

	raw := []byte("/usr/bin/clickhouse\x00server\x00--config-file=" + cfg + "\x00--pidfile=" + pid + "\x00")
	argv := parseProcCmdline(raw)
	if !argvMatchesManagedPaths(argv, cfg, pid) {
		t.Fatalf("expected /proc cmdline argv %q to match", argv)
	}

	if argvMatchesManagedPaths([]string{"/usr/bin/clickhouse", "server", "--config-file=" + cfg + "2"}, cfg, pid) {
		t.Fatal("prefix suffix should not match argv")
	}
	if argvMatchesManagedPaths([]string{"/usr/bin/clickhouse"}, cfg, pid) {
		t.Fatal("single-element argv should not match")
	}
	if got := parseProcCmdline(nil); got != nil {
		t.Fatalf("expected nil for empty cmdline, got %v", got)
	}
}

func TestSupervisorSIGTERMStopsChildAndRemovesEphemeralDir(t *testing.T) {
	ephemeralDir, err := os.MkdirTemp("", "inngest-clickhouse-sigterm-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ephemeralDir) })

	cfgPath := filepath.Join(ephemeralDir, "config.xml")
	pidPath := filepath.Join(ephemeralDir, "clickhouse.pid")

	fakeBin := filepath.Join(t.TempDir(), "fake-clickhouse")
	script := "#!/bin/sh\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    --pidfile=*) echo \"$$\" > \"${arg#--pidfile=}\" ;;\n" +
		"  esac\n" +
		"done\n" +
		"trap 'exit 0' TERM\n" +
		"while :; do sleep 1; done\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake clickhouse: %v", err)
	}

	lockFile, err := acquireDataDirLock(ephemeralDir)
	if err != nil {
		t.Fatalf("acquireDataDirLock: %v", err)
	}

	supCmd, err := testSupervisorCommand(SupervisorConfig{
		BinPath:    fakeBin,
		ConfigPath: cfgPath,
		PIDPath:    pidPath,
		DataDir:    ephemeralDir,
		Ephemeral:  true,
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
	defer func() { _ = pipeW.Close() }()

	configureSubprocessPlatform(supCmd)
	supCmd.Stdin = pipeR
	supCmd.ExtraFiles = []*os.File{lockFile}
	if err := supCmd.Start(); err != nil {
		_ = pipeR.Close()
		releaseDataDirLock(lockFile)
		t.Fatalf("supCmd.Start: %v", err)
	}
	_ = pipeR.Close()
	_ = lockFile.Close()

	supDone := make(chan error, 1)
	go func() { supDone <- supCmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-supCmd.Process.Pid, syscall.SIGKILL)
	})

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
		t.Fatal("timed out waiting for child pidfile")
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-childPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	// Send SIGTERM directly to the supervisor (simulating pkill/killall inngest).
	if err := supCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signaling supervisor SIGTERM: %v", err)
	}

	select {
	case err := <-supDone:
		if err != nil {
			t.Fatalf("supervisor exited with error on SIGTERM: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not exit after SIGTERM")
	}

	if err := syscall.Kill(childPID, 0); err == nil {
		t.Fatalf("child pid %d survived supervisor SIGTERM", childPID)
	}
	if _, err := os.Stat(ephemeralDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral dir %q to be removed, stat err=%v", ephemeralDir, err)
	}
}

func TestSupervisorLockFDCloseOnExecAllowsReapAfterSIGKILL(t *testing.T) {
	dataDir := t.TempDir()
	cfgPath := filepath.Join(dataDir, "config.xml")
	pidPath := filepath.Join(dataDir, "clickhouse.pid")

	fakeBin := filepath.Join(t.TempDir(), "fake-clickhouse")
	// Ignore SIGTERM before publishing the pidfile so Linux Pdeathsig=SIGTERM
	// cannot kill the child when the supervisor is SIGKILL'd; this proves that
	// .lock is released while the orphaned child is still live and that
	// reapStalePIDFile escalates to SIGKILL and kills its process group.
	script := "#!/bin/sh\n" +
		"trap '' TERM\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$arg\" in\n" +
		"    --pidfile=*) echo \"$$\" > \"${arg#--pidfile=}\" ;;\n" +
		"  esac\n" +
		"done\n" +
		"sleep 60 &\n" +
		"wait\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("writing fake clickhouse: %v", err)
	}

	lockFile, err := acquireDataDirLock(dataDir)
	if err != nil {
		t.Fatalf("acquireDataDirLock: %v", err)
	}

	supCmd, err := testSupervisorCommand(SupervisorConfig{
		BinPath:    fakeBin,
		ConfigPath: cfgPath,
		PIDPath:    pidPath,
		DataDir:    dataDir,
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
	defer func() { _ = pipeW.Close() }()

	configureSubprocessPlatform(supCmd)
	supCmd.Stdin = pipeR
	supCmd.ExtraFiles = []*os.File{lockFile}
	if err := supCmd.Start(); err != nil {
		_ = pipeR.Close()
		releaseDataDirLock(lockFile)
		t.Fatalf("supCmd.Start: %v", err)
	}
	_ = pipeR.Close()
	_ = lockFile.Close()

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
		_ = supCmd.Process.Kill()
		_ = supCmd.Wait()
		t.Fatal("timed out waiting for child pidfile")
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-childPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	// Hard-kill the supervisor (simulating OOM kill). Because LockFD is marked
	// close-on-exec, the child never inherited .lock, so .lock must be released
	// immediately even while the orphaned child remains alive.
	if err := supCmd.Process.Kill(); err != nil {
		t.Fatalf("killing supervisor: %v", err)
	}
	_ = supCmd.Wait()

	newLock, err := acquireDataDirLock(dataDir)
	if err != nil {
		t.Fatalf("acquireDataDirLock after supervisor SIGKILL failed (child leaked flock FD): %v", err)
	}
	defer releaseDataDirLock(newLock)

	if !isPIDAlive(childPID) {
		t.Fatalf("expected orphaned child pid %d to still be alive after supervisor SIGKILL (trap '' TERM)", childPID)
	}
	if got := checkManagedClickHousePID(childPID, cfgPath, pidPath); got != pidMatchManaged {
		t.Fatalf("expected orphaned child pid %d to match managed paths, got %v", childPID, got)
	}

	if !reapStalePIDFile(pidPath, cfgPath) {
		t.Fatalf("expected reapStalePIDFile to confirm termination of orphaned child pid %d", childPID)
	}
	reapDeadline := time.Now().Add(1 * time.Second)
	for isPIDAlive(childPID) && time.Now().Before(reapDeadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if isPIDAlive(childPID) {
		t.Fatalf("expected orphaned child pid %d to be reaped after supervisor SIGKILL", childPID)
	}
}

func TestSweepStaleEphemeralDirsPreservesDirOnUnreadablePIDFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0000 file mode")
	}
	tmpRoot := t.TempDir()
	staleDir := filepath.Join(tmpRoot, "inngest-clickhouse-unreadable-pid")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := writeManagedDirMarker(staleDir); err != nil {
		t.Fatalf("writeManagedDirMarker: %v", err)
	}
	pidPath := filepath.Join(staleDir, "clickhouse.pid")
	if err := os.WriteFile(pidPath, []byte("99999\n"), 0o000); err != nil {
		t.Fatalf("WriteFile pid: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(pidPath, 0o600) })

	old := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(staleDir, old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	sweepStaleEphemeralDirsIn(tmpRoot, 2*time.Minute)

	if _, err := os.Stat(staleDir); err != nil {
		t.Fatalf("expected sweeper to preserve dir when pidfile cannot be read/verified, stat err=%v", err)
	}
	if _, err := os.Stat(pidPath); err != nil {
		t.Fatalf("expected sweeper to preserve unreadable pidfile, stat err=%v", err)
	}
}

func TestWriteFileNoFollowAtomicAndEnsureDirNoSymlink(t *testing.T) {
	base := t.TempDir()
	victim := filepath.Join(base, "victim.txt")
	if err := os.WriteFile(victim, []byte("original-secret"), 0o600); err != nil {
		t.Fatalf("writing victim: %v", err)
	}

	// 1. Symlinked dataDir must be rejected.
	realDir := filepath.Join(base, "real-dir")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	linkDir := filepath.Join(base, "link-dir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("Symlink dir: %v", err)
	}
	if err := ensureDirNoSymlink(linkDir, 0o750); err == nil {
		t.Fatal("expected ensureDirNoSymlink to reject symlinked directory")
	}

	// 2. Symlinked users.xml / config.xml must be rejected without modifying victim.
	dataDir := filepath.Join(base, "clickhouse")
	if err := ensureDirNoSymlink(dataDir, 0o750); err != nil {
		t.Fatalf("ensureDirNoSymlink real dir: %v", err)
	}
	for _, name := range []string{"users.xml", "config.xml"} {
		if err := os.Symlink(victim, filepath.Join(dataDir, name)); err != nil {
			t.Fatalf("Symlink %s: %v", name, err)
		}
		if err := writeFileNoFollowAtomic(dataDir, name, []byte("<injected/>"), 0o600); err == nil {
			t.Fatalf("expected writeFileNoFollowAtomic to reject symlinked %s", name)
		}
	}
	gotVictim, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("reading victim: %v", err)
	}
	if string(gotVictim) != "original-secret" {
		t.Fatalf("victim file was overwritten through symlink: got %q", string(gotVictim))
	}

	// 3. Symlinked .lock must be rejected by acquireDataDirLock (O_NOFOLLOW).
	if err := os.Symlink(victim, filepath.Join(dataDir, ".lock")); err != nil {
		t.Fatalf("Symlink .lock: %v", err)
	}
	if lf, err := acquireDataDirLock(dataDir); err == nil {
		releaseDataDirLock(lf)
		t.Fatal("expected acquireDataDirLock to reject symlinked .lock")
	}

	// 4. Dangling symlink at clickhouse.pid must be removed unconditionally.
	danglingPID := filepath.Join(dataDir, "clickhouse.pid")
	if err := os.Symlink(filepath.Join(base, "does-not-exist"), danglingPID); err != nil {
		t.Fatalf("Symlink dangling pid: %v", err)
	}
	reapStalePIDFile(danglingPID, "")
	if _, err := os.Lstat(danglingPID); !os.IsNotExist(err) {
		t.Fatalf("expected dangling symlink pidfile to be removed, lstat err=%v", err)
	}

	// 5. Normal atomic write succeeds and sets permissions.
	if err := writeFileNoFollowAtomic(dataDir, "ok.xml", []byte("<ok/>"), 0o600); err != nil {
		t.Fatalf("writeFileNoFollowAtomic normal file: %v", err)
	}
	gotOK, err := os.ReadFile(filepath.Join(dataDir, "ok.xml"))
	if err != nil || string(gotOK) != "<ok/>" {
		t.Fatalf("reading ok.xml: %q, %v", string(gotOK), err)
	}
}
