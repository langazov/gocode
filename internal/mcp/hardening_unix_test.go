//go:build unix

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/langazov/gocode-go/internal/global"
)

// holdsOpen reports whether any of this process's descriptors refers to path.
func holdsOpen(t *testing.T, path string) bool {
	t.Helper()
	var want syscall.Stat_t
	if err := syscall.Stat(path, &want); err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	for fd := 3; fd < 4096; fd++ {
		var got syscall.Stat_t
		if err := syscall.Fstat(fd, &got); err != nil {
			continue
		}
		if got.Dev == want.Dev && got.Ino == want.Ino {
			return true
		}
	}
	return false
}

// Once a local server is running, this process must no longer hold its
// stderr log file open: the child has its own copy. The handle used to stay
// open for as long as the connection lived, released only when the garbage
// collector eventually finalized it.
func TestLocalServerLogHandleIsClosedAfterConnect(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(t.TempDir())
	defer svc.Close()

	const name = "log-handle-test"
	status := svc.Connect(context.Background(), name, ServerConfig{
		Type:        "local",
		Command:     []string{self},
		Environment: map[string]string{stdioServerEnv: "1"},
	})
	if status.Status != "connected" {
		t.Fatalf("connect: %+v", status)
	}
	log := filepath.Join(global.Resolve().Log, "mcp-"+sanitize(name)+".log")
	t.Cleanup(func() { os.Remove(log) })

	if holdsOpen(t, log) {
		t.Fatalf("%s is still open in this process while the server is connected", log)
	}
}
