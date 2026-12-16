package ignore

import (
	"os"
	"path/filepath"
	"testing"
)

func writeIgnore(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The matcher is exercised end to end through chunk.Walk and the search
// tools; what is pinned here is the contract those two rely on directly.
func TestStackFollowsAWalk(t *testing.T) {
	base := t.TempDir()
	writeIgnore(t, base, "build/\n*.log\n!keep.log\n/top.txt\n")
	writeIgnore(t, filepath.Join(base, "pkg"), "local.txt\n")

	stack := New(base, "")
	cases := []struct {
		path  string
		isDir bool
		want  bool
	}{
		{"build", true, true},
		{"build", false, false}, // "build/" names directories only
		{"a.log", false, true},
		{"keep.log", false, false},
		{"top.txt", false, true},
		{"local.txt", false, false}, // pkg's rule does not reach its parent
	}
	for _, tc := range cases {
		if got := stack.Descend(filepath.Join(base, tc.path), tc.isDir); got != tc.want {
			t.Errorf("%s (dir=%v): ignored=%v, want %v", tc.path, tc.isDir, got, tc.want)
		}
	}

	pkg := filepath.Join(base, "pkg")
	if stack.Descend(pkg, true) {
		t.Fatal("pkg is not ignored")
	}
	stack.Push(pkg)
	for path, want := range map[string]bool{"local.txt": true, "top.txt": false, "deep.log": true, "main.go": false} {
		if got := stack.Descend(filepath.Join(pkg, path), false); got != want {
			t.Errorf("pkg/%s: ignored=%v, want %v", path, got, want)
		}
	}

	// Leaving pkg drops its rules again.
	if stack.Descend(filepath.Join(base, "local.txt"), false) {
		t.Error("pkg's rule outlived the walk's stay in pkg")
	}
}

// A walk rooted in a subdirectory still answers to the ignore files above
// it, and can ask whether the root itself lies inside an ignored directory.
// That question passes a path the deeper levels do not contain; they must
// stay out of it rather than match on the ".." in the relative path.
func TestStackSeededFromAnAncestor(t *testing.T) {
	base := t.TempDir()
	writeIgnore(t, base, "dist/\n*.tmp\n")
	root := filepath.Join(base, "dist", "assets")
	writeIgnore(t, root, "assets\ndist\n")

	stack := New(root, base)
	if !stack.Descend(filepath.Join(root, "x.tmp"), false) {
		t.Error("the ancestor's *.tmp rule was not applied below the walk root")
	}
	if !stack.Ignored(filepath.Join(base, "dist"), true) {
		t.Error("dist is ignored by the base's own rule")
	}
	if stack.Ignored(filepath.Join(base, "src"), true) {
		t.Error("src is not ignored by anything")
	}

	writeIgnore(t, filepath.Join(base, "src", "assets"), "src\n")
	other := New(filepath.Join(base, "src", "assets"), base)
	if other.Ignored(filepath.Join(base, "src"), true) {
		t.Error("a rule inside src/assets was applied to its own ancestor src")
	}
}
