package builtins

import (
	"context"
	"runtime"
	"strings"
	"testing"
)

// The limit is the model's argument. A negative one used to reach
// matches[:limit] and panic the process.
func TestSearchToolsTolerateNonPositiveLimit(t *testing.T) {
	resolver, _ := searchTree(t, map[string]string{"a.go": "package main\n", "b.go": "package main\n"})
	for _, limit := range []float64{-1, 0} {
		out, err := NewGlobTool(resolver).Execute(context.Background(), map[string]any{"pattern": "*.go", "limit": limit})
		if err != nil {
			t.Fatalf("glob limit %v: %v", limit, err)
		}
		if !strings.Contains(out, "a.go") {
			t.Fatalf("glob limit %v fell back to no results: %q", limit, out)
		}
		out, err = NewGrepTool(resolver).Execute(context.Background(), map[string]any{"pattern": "package", "limit": limit})
		if err != nil {
			t.Fatalf("grep limit %v: %v", limit, err)
		}
		if !strings.Contains(out, "a.go") {
			t.Fatalf("grep limit %v fell back to no results: %q", limit, out)
		}
	}
}

func TestCappedBufferKeepsHeadAndReportsFullWrites(t *testing.T) {
	buf := &cappedBuffer{limit: 5}
	for _, chunk := range []string{"abc", "defg", "hij"} {
		n, err := buf.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v; a short write would stall the child", chunk, n, err)
		}
	}
	if buf.String() != "abcde" || !buf.truncated {
		t.Fatalf("got %q truncated=%v", buf.String(), buf.truncated)
	}
}

// A command that prints without end must not be buffered whole: the cap is
// applied while the output streams, so the result is bounded however much the
// command wrote.
func TestBashCapsRunawayOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no /bin/sh")
	}
	resolver, _ := newRoot(t)
	out, err := NewBashTool(resolver).Execute(context.Background(),
		map[string]any{"command": "head -c 8000000 /dev/zero | tr '\\0' 'x'"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > maxOutputBytes+1024 {
		t.Fatalf("output is %d bytes, want it capped near %d", len(out), maxOutputBytes)
	}
	if !strings.Contains(out, "(output truncated)") {
		t.Fatal("truncated output is not marked as such")
	}
}
