//go:build unix

package proc

import (
	"os/exec"
	"syscall"
)

// Isolate puts the command in its own process group and makes cancellation
// kill the whole group, so descendants do not outlive a timeout.
func Isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}

// KillGroup kills what is left of the command's process group once the command
// itself has ended. The group ID stays reserved while any member lives; with
// none left the signal finds no group and does nothing.
func KillGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
