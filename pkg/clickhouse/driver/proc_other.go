//go:build !unix

package driver

import (
	"os"
	"os/exec"
	"time"
)

// SupervisorConfig configures the detached ClickHouse supervisor (Unix only).
type SupervisorConfig struct {
	BinPath    string
	ConfigPath string
	PIDPath    string
	DataDir    string
	Ephemeral  bool
	LockFD     int
}

func configureSubprocessPlatform(_ *exec.Cmd) {}

func killProcessGroup(_ int) {}

// EnableCLIWatcher is a no-op on non-Unix platforms.
func EnableCLIWatcher() {}

// RunSubprocessSupervisor is a no-op on non-Unix platforms.
func RunSubprocessSupervisor(_ SupervisorConfig) int { return 1 }

func getSupervisorCommand() func(cfg SupervisorConfig) (*exec.Cmd, error) {
	return nil
}

func sweepStaleEphemeralDirs() {}

func acquireDataDirLock(_ string) (*os.File, error) {
	return nil, nil
}

func releaseDataDirLock(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

func reapStalePIDFile(pidPath, _ string) bool {
	_ = os.Remove(pidPath)
	return true
}

func forceKillManagedPIDFile(_, _ string) {}

func verifyExistingCacheHierarchy(_, _ string) error { return nil }

func verifyCacheDirSafety(_, _ string) error { return nil }

func verifyCachedBinarySafety(_, _ string) error { return nil }

func configureVersionCheckCmd(cmd *exec.Cmd) {
	cmd.WaitDelay = 500 * time.Millisecond
}
