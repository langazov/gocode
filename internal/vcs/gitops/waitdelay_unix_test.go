//go:build !windows

package gitops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The timeout kills git, but git's children — ssh during a fetch, a
// credential helper — keep the output pipes open, and Run waits for the
// pipes. Here "git" backgrounds a long sleep and then hangs, which is a fetch
// from a host that stopped answering. Without WaitDelay both runners
// returned when the orphan exited, a minute after the deadline.
func TestTimeoutIsNotHeldOpenBySurvivingChildren(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nsleep 60 &\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()

	runners := map[string]func() error{
		"git": func() error {
			_, err := git(context.Background(), dir, runOpts{timeout: 100 * time.Millisecond}, "fetch")
			return err
		},
		"combined": func() error {
			_, err := combined(context.Background(), dir, 100*time.Millisecond, "fetch")
			return err
		},
	}
	for name, run := range runners {
		start := time.Now()
		err := run()
		elapsed := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Errorf("%s: want a timeout error, got %v", name, err)
		}
		if elapsed > 20*time.Second {
			t.Errorf("%s: returned %s after a 100ms timeout", name, elapsed)
		}
	}
}
