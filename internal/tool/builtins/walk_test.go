package builtins

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runGlob(t *testing.T, resolver Resolver, input map[string]any) string {
	t.Helper()
	out, err := NewGlobTool(resolver).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func runGrep(t *testing.T, resolver Resolver, input map[string]any) string {
	t.Helper()
	out, err := NewGrepTool(resolver).Execute(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Cancelling the turn has to stop a search. Before the walk looked at its
// context, a glob or grep over a large tree ran to the end of the filesystem
// no matter what the user did.
func TestSearchStopsWhenTheContextIsCancelled(t *testing.T) {
	resolver, _ := searchTree(t, map[string]string{"a.go": "needle\n", "pkg/b.go": "needle\n"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := NewGlobTool(resolver).Execute(ctx, map[string]any{"pattern": "**/*.go"}); !errors.Is(err, context.Canceled) {
		t.Errorf("glob under a cancelled context returned %v, want context.Canceled", err)
	}
	if _, err := NewGrepTool(resolver).Execute(ctx, map[string]any{"pattern": "needle"}); !errors.Is(err, context.Canceled) {
		t.Errorf("grep under a cancelled context returned %v, want context.Canceled", err)
	}
}

// Dependency and version-control directories are skipped without being asked:
// they hold more files than the project and none of the answers. Naming one,
// in the pattern or the path, is the caller saying this search is the
// exception.
func TestSearchSkipsDependencyDirectoriesUnlessNamed(t *testing.T) {
	resolver, _ := searchTree(t, map[string]string{
		"src/app.js":                      "needle\n",
		"node_modules/dep/index.js":       "needle\n",
		"web/node_modules/other/index.js": "needle\n",
		".git/hooks/sample.js":            "needle\n",
		".hg/store/data.js":               "needle\n",
	})

	if out := runGlob(t, resolver, map[string]any{"pattern": "**/*.js"}); out != "src/app.js" {
		t.Errorf("an unqualified glob should find only project files, got:\n%s", out)
	}
	out := runGrep(t, resolver, map[string]any{"pattern": "needle"})
	if !strings.Contains(out, "Found 1 matches") || !strings.Contains(out, "src/app.js") {
		t.Errorf("an unqualified grep should find only project files, got:\n%s", out)
	}

	// Named in the pattern.
	out = runGlob(t, resolver, map[string]any{"pattern": "node_modules/**/*.js"})
	if out != "node_modules/dep/index.js" {
		t.Errorf("a glob naming node_modules must search it, got:\n%s", out)
	}
	out = runGlob(t, resolver, map[string]any{"pattern": "**/node_modules/*/index.js"})
	if !strings.Contains(out, "node_modules/dep/index.js") || !strings.Contains(out, "web/node_modules/other/index.js") {
		t.Errorf("a glob naming node_modules at depth must search every one, got:\n%s", out)
	}
	out = runGlob(t, resolver, map[string]any{"pattern": "{.git,src}/**/*.js"})
	if !strings.Contains(out, ".git/hooks/sample.js") || !strings.Contains(out, "src/app.js") {
		t.Errorf("a brace alternative names its directory too, got:\n%s", out)
	}
	out = runGrep(t, resolver, map[string]any{"pattern": "needle", "include": "node_modules/**"})
	if !strings.Contains(out, "node_modules/dep/index.js") {
		t.Errorf("a grep whose include names node_modules must search it, got:\n%s", out)
	}

	// Named in the path, including nested copies below it.
	out = runGlob(t, resolver, map[string]any{"pattern": "**/*.js", "path": "node_modules"})
	if out != "dep/index.js" {
		t.Errorf("a glob rooted at node_modules must search it, got:\n%s", out)
	}
	out = runGrep(t, resolver, map[string]any{"pattern": "needle", "path": "web/node_modules/other"})
	if !strings.Contains(out, "index.js") {
		t.Errorf("a grep rooted inside node_modules must search it, got:\n%s", out)
	}
}

// The project's own ignore files say what is build output. A search that
// reports dist/ and coverage/ buries the source the model was looking for.
func TestSearchHonoursGitignore(t *testing.T) {
	resolver, _ := searchTree(t, map[string]string{
		".gitignore":           "dist/\n*.log\n!keep.log\n/only-at-root.txt\n",
		"src/main.go":          "needle\n",
		"src/debug.log":        "needle\n",
		"src/keep.log":         "needle\n",
		"src/only-at-root.txt": "needle\n",
		"only-at-root.txt":     "needle\n",
		"dist/bundle.go":       "needle\n",
		"pkg/.gitignore":       "generated/\n",
		"pkg/generated/x.go":   "needle\n",
		"pkg/real.go":          "needle\n",
		"generated/y.go":       "needle\n",
	})

	want := []string{".gitignore", "generated/y.go", "pkg/.gitignore", "pkg/real.go", "src/keep.log", "src/main.go", "src/only-at-root.txt"}
	if out := runGlob(t, resolver, map[string]any{"pattern": "**/*"}); out != strings.Join(want, "\n") {
		t.Errorf("glob with ignore files:\n got: %s\nwant: %s", strings.ReplaceAll(out, "\n", " "), strings.Join(want, " "))
	}

	out := runGrep(t, resolver, map[string]any{"pattern": "needle"})
	for _, hidden := range []string{"debug.log", "bundle.go", "x.go", "\nonly-at-root.txt"} {
		if strings.Contains(out, hidden) {
			t.Errorf("grep searched ignored file %s:\n%s", strings.TrimSpace(hidden), out)
		}
	}
	for _, shown := range []string{"src/main.go", "src/keep.log", "pkg/real.go", "generated/y.go"} {
		if !strings.Contains(out, shown) {
			t.Errorf("grep lost %s:\n%s", shown, out)
		}
	}

	// A scoped search still answers to the ignore files above its root.
	if out := runGlob(t, resolver, map[string]any{"pattern": "*", "path": "src"}); out != "keep.log\nmain.go\nonly-at-root.txt" {
		t.Errorf("glob scoped to src ignored the root .gitignore: %q", out)
	}

	// Naming what is ignored overrides the ignore file.
	if out := runGlob(t, resolver, map[string]any{"pattern": "dist/*.go"}); out != "dist/bundle.go" {
		t.Errorf("a glob naming an ignored directory must search it, got %q", out)
	}
	if out := runGlob(t, resolver, map[string]any{"pattern": "*", "path": "pkg/generated"}); out != "x.go" {
		t.Errorf("a glob rooted in an ignored directory must search it, got %q", out)
	}
	if out := runGlob(t, resolver, map[string]any{"pattern": "src/debug.log"}); out != "src/debug.log" {
		t.Errorf("a glob naming an ignored file must find it, got %q", out)
	}
	if out := runGrep(t, resolver, map[string]any{"pattern": "needle", "path": "dist"}); !strings.Contains(out, "bundle.go") {
		t.Errorf("a grep rooted in an ignored directory must search it, got %q", out)
	}
}

// A line too long for a scanner buffer used to make grep drop the whole file
// without saying so: the match on the long line and every match after it
// simply were not in the results.
func TestGrepSurvivesAnOverlongLine(t *testing.T) {
	long := "needle-at-start " + strings.Repeat("x", maxGrepLineBytes+1024)
	resolver, _ := searchTree(t, map[string]string{
		"bundle.min.js": "first needle\n" + long + "\nlast needle\n",
	})

	out := runGrep(t, resolver, map[string]any{"pattern": "needle"})
	if !strings.Contains(out, "Found 3 matches") {
		t.Fatalf("expected all three lines, header was %q", strings.SplitN(out, "\n", 2)[0])
	}
	for _, want := range []string{"Line 1: first needle", "Line 2: needle-at-start xxx", "Line 3: last needle"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if len(out) > 2048 {
		t.Errorf("the long line was not cut for display: %d bytes of output", len(out))
	}
}

// The same file made read fail outright with "Unable to read".
func TestReadSurvivesAnOverlongLine(t *testing.T) {
	long := strings.Repeat("y", 5*1024*1024)
	read, _ := readFixture(t, "data.json", "before\n"+long+"\nafter\n")

	out := mustRead(t, read, map[string]any{"path": "data.json"})
	lines := strings.Split(out, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}
	if lines[0] != "1: before" || lines[2] != "3: after" {
		t.Errorf("neighbouring lines changed: %q, %q", lines[0], lines[2])
	}
	if want := "2: " + strings.Repeat("y", maxLineLength) + "... (line truncated)"; lines[1] != want {
		t.Errorf("the long line reads as %d bytes ending %q", len(lines[1]), lines[1][len(lines[1])-30:])
	}
}

// failingReader stands in for the rest of a file that must not be read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("read past the requested window")
}

// The first page of a large file must cost the first page. The output never
// states the total line count, so nothing justifies reading to EOF.
func TestReadStopsAtTheEndOfTheWindow(t *testing.T) {
	// The head is larger than the reader's buffer, so reaching the failing
	// tail takes deliberate reading on, not just one read-ahead.
	head := strings.Repeat("line\n", 256*1024/5)
	source := io.MultiReader(strings.NewReader(head), failingReader{})

	out, err := readLines(context.Background(), source, "big.log", 2, 3)
	if err != nil {
		t.Fatalf("a read of lines 2-4 went on past its window: %v", err)
	}
	if readBody(out) != "2: line\n3: line\n4: line" {
		t.Errorf("got %q", out)
	}

	// An offset past the end still has to be told apart from an empty page,
	// which does take reading the whole file.
	if _, err := readLines(context.Background(), strings.NewReader("a\nb\n"), "small", 50, 10); err == nil ||
		!strings.Contains(err.Error(), "Offset out of range") {
		t.Errorf("an offset past EOF returned %v", err)
	}
}

// Skipping to a far offset reads everything before it, so it has to be
// interruptible too.
func TestReadStopsWhenTheContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := strings.NewReader(strings.Repeat("line\n", 10000))
	if _, err := readLines(ctx, source, "big.log", 9000, 10); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want context.Canceled", err)
	}
}

// lineReader replaces bufio.Scanner, so for every input a scanner can handle
// the two must split identically: line numbers are what edits are addressed
// to, and an off-by-one here would misplace all of them.
func TestLineReaderSplitsLikeAScanner(t *testing.T) {
	inputs := []string{
		"", "\n", "\n\n", "a", "a\n", "a\nb", "a\n\nb\n", "a\r\nb\r\n", "a\r", "\r\n", "a\r\r\n",
		"no newline at end", strings.Repeat("z", 70*1024) + "\nshort\n",
		strings.Repeat("w", 64*1024) + "\n" + strings.Repeat("v", 64*1024-1) + "\r\n",
	}
	for _, input := range inputs {
		var want []string
		scanner := bufio.NewScanner(strings.NewReader(input))
		scanner.Buffer(nil, 1<<20)
		for scanner.Scan() {
			want = append(want, scanner.Text())
		}

		var got []string
		lines := newLineReader(strings.NewReader(input), 1<<20)
		for {
			line, truncated, err := lines.next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if truncated {
				t.Fatalf("a %d byte line was reported as cut", len(line))
			}
			got = append(got, string(line))
		}
		if len(got) != len(want) {
			t.Errorf("input %.20q: %d lines, scanner gives %d", input, len(got), len(want))
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("input %.20q line %d: %.20q, scanner gives %.20q", input, i+1, got[i], want[i])
			}
		}
	}

	lines := newLineReader(strings.NewReader("abcdefgh\nij\n"), 4)
	first, truncated, _ := lines.next()
	if string(first) != "abcd" || !truncated {
		t.Errorf("a long line came back as %q (cut: %v)", first, truncated)
	}
	second, truncated, _ := lines.next()
	if string(second) != "ij" || truncated {
		t.Errorf("the line after a long one came back as %q (cut: %v)", second, truncated)
	}
}

// The heavy-directory skip must not hide a project file that merely shares a
// prefix with one, and must leave a project with no ignore files alone.
func TestSearchKeepsLookalikeNames(t *testing.T) {
	resolver, root := searchTree(t, map[string]string{
		".github/workflows/ci.yml": "needle\n",
		".gitignore":               "",
		"node_modules.md":          "needle\n",
	})
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := ".github/workflows/ci.yml\n.gitignore\nnode_modules.md"
	if out := runGlob(t, resolver, map[string]any{"pattern": "**/*"}); out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}
