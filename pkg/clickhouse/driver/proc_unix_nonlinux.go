//go:build unix && !linux

package driver

import (
	"os/exec"
	"syscall"
)

func configureSupervisorChildPlatform(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}
