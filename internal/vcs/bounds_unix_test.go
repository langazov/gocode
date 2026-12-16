//go:build !windows

package vcs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeGit puts a shell script named git first on PATH, so a test can make
// "git" misbehave in ways a real repository cannot be made to on demand.
func fakeGit(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A git that never finishes used to hold its HTTP request forever: nothing
// carried a deadline to the process. The script also leaves a child holding
// the output pipe, the way a credential helper or fsmonitor daemon does —
// killing git alone does not release Run, WaitDelay does.
func TestGitIsKilledAtItsDeadline(t *testing.T) {
	fakeGit(t, "sleep 60 &\nsleep 60")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, _, err := git(ctx, t.TempDir(), "", false, "status")
	elapsed := time.Since(start)

	if err == nil {
		t.Error("a git killed at its deadline reported success")
	}
	if elapsed > 20*time.Second {
		t.Fatalf("git outlived its 100ms deadline by %s", elapsed)
	}
}

// The byte cap has to stop git, not just stop listening to it. This git
// writes forever; before the cap was a write error the capture discarded the
// overflow and Run waited for an exit that never came.
func TestPatchCapStopsGit(t *testing.T) {
	fakeGit(t, "exec yes 'diff --git a/x b/x'")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	result := PatchAll(ctx, t.TempDir(), "HEAD", patchOptions{MaxOutputBytes: 4096})
	elapsed := time.Since(start)

	if !result.Truncated {
		t.Errorf("an endless patch was not reported as truncated: %d bytes", len(result.Text))
	}
	if ctx.Err() != nil || elapsed > 10*time.Second {
		t.Fatalf("git kept running after the cap for %s (only the deadline stopped it)", elapsed)
	}
}
