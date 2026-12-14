//go:build !unix

package driver

import (
	"os"
	"os/exec"
)

func configureSubprocessPlatform(_ *exec.Cmd) {}

func killProcessGroup(_ int) {}

// EnableCLIWatcher is a no-op on non-Unix platforms.
func EnableCLIWatcher() {}

// RunParentDeathWatcher is a no-op on non-Unix platforms.
func RunParentDeathWatcher(_ int, _ string) {}

func startParentDeathWatcher(_ int, _ string) func() {
	return func() {}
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

func reapStalePIDFile(pidPath string) {
	_ = os.Remove(pidPath)
}
