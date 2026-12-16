//go:build !windows

package builtins

import (
	"os/exec"
	"syscall"
)

// isolateProcessTree puts the shell in its own process group and makes
// cancellation kill the group rather than the shell alone.
//
// exec.CommandContext's default kill reaches only /bin/sh. Whatever the shell
// started — `npm test`'s workers, `make -j`'s compilers, a dev server — is
// re-parented and keeps running after a timeout or an interrupt, holding its
// port and its CPU. A negative pid addresses the whole group.
//
// A command that deliberately daemonizes into a new session (setsid, nohup
// with a double fork) leaves the group and survives, which is the behavior
// such a command asks for.
func isolateProcessTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			// The group is already gone, or was never created; fall back to
			// the process itself so Cancel keeps its contract.
			return cmd.Process.Kill()
		}
		return nil
	}
}
