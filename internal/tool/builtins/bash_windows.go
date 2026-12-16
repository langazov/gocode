//go:build windows

package builtins

import (
	"os/exec"
	"strconv"
)

// isolateProcessTree makes cancellation kill cmd.exe's whole process tree.
// Windows has no process groups in the Unix sense; taskkill /T walks the
// parent-child links instead. If it fails for any reason the shell itself is
// still killed, which is what happened before.
func isolateProcessTree(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		pid := strconv.Itoa(cmd.Process.Pid)
		if err := exec.Command("taskkill", "/T", "/F", "/PID", pid).Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}
