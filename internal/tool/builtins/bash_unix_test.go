//go:build !windows

package builtins

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A timeout used to kill only /bin/sh, leaving whatever the shell had started
// running. The whole process group goes now.
func TestBashTimeoutKillsGrandchildren(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("no sleep")
	}
	resolver, root := newRoot(t)
	pidFile := filepath.Join(root, "child.pid")
	// The inner shell is a grandchild of the tool: sh -c → sh → sleep.
	command := `sh -c 'echo $$ > child.pid; sleep 60'; true`
	_, err := NewBashTool(resolver).Execute(context.Background(),
		map[string]any{"command": command, "timeout": float64(400)})
	if err == nil {
		t.Fatal("expected a timeout")
	}
	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("grandchild never started: %v", readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil {
		t.Fatal(convErr)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		// Signal 0 probes for existence without delivering anything.
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("grandchild %d survived the timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
