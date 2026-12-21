package builtins

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/langazov/gocode-go/internal/tool"
)

func sessionCtx(sessionID string) context.Context {
	return tool.WithExec(context.Background(), tool.ExecContext{SessionID: sessionID})
}

// The model wrote the block flush left; the file has it one tab deep. The
// edit lands, at the file's depth.
func TestEditToleratesIndentationDifferences(t *testing.T) {
	const original = "func main() {\n\tif ready {\n\t\tstart()\n\t}\n}\n"
	edit, target := editFixture(t, "main.go", original)
	out, err := edit.Execute(context.Background(), map[string]any{
		"path":      target,
		"oldString": "if ready {\n    start()\n}",
		"newString": "if ready {\n    start()\n    log()\n}",
	})
	if err != nil {
		t.Fatal(err)
	}
	got := readRaw(t, target)
	// The outer indentation follows the file. Inner lines keep what the model
	// wrote relative to it.
	want := "func main() {\n\tif ready {\n\t    start()\n\t    log()\n\t}\n}\n"
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if !strings.Contains(out, "matched ignoring whitespace differences") {
		t.Error("an inexact match must be reported as one")
	}
}

func TestEditToleratesTrailingWhitespace(t *testing.T) {
	edit, target := editFixture(t, "a.txt", "alpha  \nbeta\ngamma\n")
	if _, err := edit.Execute(context.Background(), map[string]any{
		"path": target, "oldString": "alpha\nbeta\n", "newString": "ALPHA\nBETA\n",
	}); err != nil {
		t.Fatal(err)
	}
	if got := readRaw(t, target); got != "ALPHA\nBETA\ngamma\n" {
		t.Fatalf("got %q", got)
	}
}

// An exact match always wins, and is used untouched.
func TestEditPrefersTheExactMatch(t *testing.T) {
	edit, target := editFixture(t, "a.txt", "  x = 1\nx = 1\n")
	out, err := edit.Execute(context.Background(), map[string]any{
		"path": target, "oldString": "  x = 1\n", "newString": "  x = 2\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := readRaw(t, target); got != "  x = 2\nx = 1\n" {
		t.Fatalf("got %q", got)
	}
	if strings.Contains(out, "did not match exactly") {
		t.Error("an exact match is not an inexact one")
	}
}

// Tolerance does not mean guessing: two places that match loosely are still
// ambiguous.
func TestEditRefusesAmbiguousLooseMatch(t *testing.T) {
	const original = "\tdone()\n  done()\n"
	edit, target := editFixture(t, "a.txt", original)
	_, err := edit.Execute(context.Background(), map[string]any{
		"path": target, "oldString": "    done()", "newString": "finished()",
	})
	if err == nil || !strings.Contains(err.Error(), "Found 2 matches") {
		t.Fatalf("expected an ambiguity refusal, got %v", err)
	}
	if got := readRaw(t, target); got != original {
		t.Errorf("a refused edit changed the file: %q", got)
	}
}

func TestEditUnescapesLiteralEscapes(t *testing.T) {
	edit, target := editFixture(t, "a.txt", "first\nsecond\n")
	if _, err := edit.Execute(context.Background(), map[string]any{
		"path": target, "oldString": `first\nsecond`, "newString": `one\ntwo`,
	}); err != nil {
		t.Fatal(err)
	}
	if got := readRaw(t, target); got != "one\ntwo\n" {
		t.Fatalf("got %q", got)
	}
}

func TestEditStillFailsWhenNothingMatches(t *testing.T) {
	edit, target := editFixture(t, "a.txt", "alpha\n")
	_, err := edit.Execute(context.Background(), map[string]any{
		"path": target, "oldString": "omega", "newString": "x",
	})
	if err == nil || !strings.Contains(err.Error(), "Could not find oldString") {
		t.Fatalf("got %v", err)
	}
}

// A file that changed after the session read it is not edited from memory.
func TestEditRefusesAFileChangedSinceItWasRead(t *testing.T) {
	resolver, root := newRoot(t)
	target := filepath.Join(root, "a.txt")
	if err := os.WriteFile(target, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := sessionCtx("ses_stale_edit")
	if _, err := NewReadTool(resolver).Execute(ctx, map[string]any{"path": "a.txt"}); err != nil {
		t.Fatal(err)
	}
	// Someone else writes it, later.
	if err := os.WriteFile(target, []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(target, later, later); err != nil {
		t.Fatal(err)
	}
	edit := NewEditTool(resolver)
	_, err := edit.Execute(ctx, map[string]any{"path": "a.txt", "oldString": "one", "newString": "1"})
	if err == nil || !strings.Contains(err.Error(), "modified since it was last read") {
		t.Fatalf("expected a staleness refusal, got %v", err)
	}
	// Reading again clears it, and the session's own edit does not trip the
	// next one.
	if _, err := NewReadTool(resolver).Execute(ctx, map[string]any{"path": "a.txt"}); err != nil {
		t.Fatal(err)
	}
	for _, step := range [][2]string{{"one", "1"}, {"two", "2"}} {
		if _, err := edit.Execute(ctx, map[string]any{"path": "a.txt", "oldString": step[0], "newString": step[1]}); err != nil {
			t.Fatalf("edit %v after a fresh read: %v", step, err)
		}
	}
}

func TestWriteRefusesToOverwriteAnUnreadFile(t *testing.T) {
	resolver, root := newRoot(t)
	target := filepath.Join(root, "config.yml")
	if err := os.WriteFile(target, []byte("keep: me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := sessionCtx("ses_blind_write")
	write := NewWriteTool(resolver)
	_, err := write.Execute(ctx, map[string]any{"path": "config.yml", "content": "new: file\n"})
	if err == nil || !strings.Contains(err.Error(), "has not been read in this session") {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if data, _ := os.ReadFile(target); string(data) != "keep: me\n" {
		t.Fatalf("a refused write changed the file: %q", data)
	}
	if _, err := NewReadTool(resolver).Execute(ctx, map[string]any{"path": "config.yml"}); err != nil {
		t.Fatal(err)
	}
	if _, err := write.Execute(ctx, map[string]any{"path": "config.yml", "content": "new: file\n"}); err != nil {
		t.Fatalf("write after reading: %v", err)
	}
	// A new file needs no read, and a file the session wrote can be rewritten.
	for range 2 {
		if _, err := write.Execute(ctx, map[string]any{"path": "fresh.txt", "content": "x"}); err != nil {
			t.Fatalf("write of a file this session created: %v", err)
		}
	}
}

func TestGrepSaysWhenResultsAreCutOff(t *testing.T) {
	files := map[string]string{}
	for i := range 12 {
		files[filepath.Join("pkg", string(rune('a'+i))+".go")] = "needle\n"
	}
	resolver, _ := searchTree(t, files)
	out, err := NewGrepTool(resolver).Execute(context.Background(), map[string]any{"pattern": "needle", "limit": 5})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Results cut off at 5 matches") {
		t.Errorf("got:\n%s", out)
	}
	all, err := NewGrepTool(resolver).Execute(context.Background(), map[string]any{"pattern": "needle"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(all, "cut off") {
		t.Errorf("a complete result must not claim to be cut off:\n%s", all)
	}
}
