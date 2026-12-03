//go:build !windows

package tools

import (
	"errors"
	"os/exec"
	"syscall"
)

// configureBashProcess puts the bash child in its own process group so timeout
// or context cancellation terminates background descendants too, preventing
// orphaned processes from lingering or holding output files open.
func configureBashProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err == nil || errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return cmd.Process.Kill()
	}
}
