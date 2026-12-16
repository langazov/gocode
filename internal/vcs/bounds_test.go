package vcs

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// numstatFromGit is what StatUntracked used to do: ask git. It is the oracle
// for the in-process count.
func numstatFromGit(t *testing.T, dir, file string) (Stat, bool) {
	t.Helper()
	out, code, _ := git(context.Background(), dir, "", false, "diff", "--no-index", "--numstat", "--", "/dev/null", file)
	if code > 1 {
		return Stat{}, false
	}
	stats := parseNumstat(out)
	if len(stats) == 0 {
		return Stat{}, false
	}
	return stats[0], true
}

// The stat of an untracked file is now counted here rather than by a git
// process per file, so it has to agree with git on every shape of file git
// would have been asked about — these numbers are shown next to the patch git
// itself renders.
func TestStatUntrackedAgreesWithGit(t *testing.T) {
	dir := repo(t)
	files := map[string]string{
		"text.txt":        "a\nb\nc\n",
		"no-newline.txt":  "a\nb",
		"one-line.txt":    "only",
		"empty.txt":       "",
		"blank-lines.txt": "\n\n\n",
		"crlf.txt":        "a\r\nb\r\n",
		"binary.bin":      "a\x00b\nc\n",
		"late-nul.txt":    strings.Repeat("line\n", 4000) + "\x00\n",
		"big.txt":         strings.Repeat("0123456789abcdef\n", 20000),
		"nested/deep.txt": "x\ny\n",
		"spaced name.txt": "x\n",
	}
	names := []string{"missing.txt", "nested"}
	for name, content := range files {
		write(t, dir, name, content)
		names = append(names, name)
	}
	if runtime.GOOS != "windows" {
		for link, target := range map[string]string{"link": "text.txt", "dir-link": "nested", "broken-link": "nowhere"} {
			if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
			names = append(names, link)
		}
	}

	for _, name := range names {
		want, wantOK := numstatFromGit(t, dir, name)
		got, gotOK := StatUntracked(dir, name)
		if gotOK != wantOK || got.Additions != want.Additions || got.Deletions != want.Deletions {
			t.Errorf("%s: counted +%d -%d (ok=%v), git reports +%d -%d (ok=%v)",
				name, got.Additions, got.Deletions, gotOK, want.Additions, want.Deletions, wantOK)
		}
	}
}

// A directory of untracked files — an unpacked archive, build output nobody
// ignored — used to cost two git processes per file with no upper bound.
// Past the cap a file is still listed, the way a file past the byte cap is,
// but nothing is read or forked for it.
func TestDiffCapsPerFileWorkOnUntrackedFiles(t *testing.T) {
	maxUntrackedFiles = 3
	t.Cleanup(func() { maxUntrackedFiles = defaultMaxUntrackedFiles })

	dir := repo(t)
	write(t, dir, "committed.txt", "line one\nline two\nline three\n")
	for _, name := range []string{"u1.txt", "u2.txt", "u3.txt", "u4.txt", "u5.txt"} {
		write(t, dir, name, "fresh\n")
	}

	files := Diff(dir, ModeGit, 0)
	if len(files) != 6 {
		t.Fatalf("every changed file must be listed, got %d: %+v", len(files), files)
	}
	for _, file := range files {
		switch file.File {
		case "committed.txt":
			if file.Additions != 1 || !strings.Contains(file.Patch, "+line three") {
				t.Errorf("the tracked change lost its diff to the untracked cap: %+v", file)
			}
		case "u1.txt", "u2.txt", "u3.txt":
			if file.Additions != 1 || !strings.Contains(file.Patch, "+fresh") {
				t.Errorf("%s is within the cap and must carry its patch: %+v", file.File, file)
			}
		default:
			if file.Patch != emptyPatch(file.File) || file.Additions != 0 || file.Status != StatusAdded {
				t.Errorf("%s is past the cap and must be listed without a patch: %+v", file.File, file)
			}
		}
	}
}

// Once the total-patch budget is spent no later file can show a patch, so
// nothing more is worth doing per file. The untracked files here do not exist
// on disk: any attempt to stat or diff them would come back empty-handed with
// ok=false, which is indistinguishable from not trying — so the test checks
// the budget itself by making the first patch exceed it and asserting that a
// real untracked file after it was left alone.
func TestDiffStopsPerFileWorkOnceTheTotalCapTrips(t *testing.T) {
	dir := repo(t)
	write(t, dir, "z-untracked.txt", "one\ntwo\n")

	list := []Item{
		{File: "a-huge.txt", Code: "M", Status: StatusModified},
		{File: "z-untracked.txt", Code: "??", Status: StatusAdded},
	}
	stats := map[string]Stat{"a-huge.txt": {File: "a-huge.txt", Additions: 1}}
	batch := patchBatch{patches: map[string]string{"a-huge.txt": strings.Repeat("+", MaxTotalPatchBytes+1)}}

	files := buildFiles(context.Background(), dir, "HEAD", list, stats, batch, patchOptions{})
	if len(files) != 2 {
		t.Fatalf("got %d files", len(files))
	}
	if files[0].Patch != emptyPatch("a-huge.txt") {
		t.Fatalf("the oversized patch was not replaced by a header-only one")
	}
	after := files[1]
	if after.Patch != emptyPatch("z-untracked.txt") {
		t.Errorf("a file after the cap carries a patch: %q", after.Patch)
	}
	if after.Additions != 0 {
		t.Errorf("a file after the cap was still read for its stat: %+v", after)
	}
}

// A request whose context is already done must not start git at all, and
// must not report half an answer as a whole one.
func TestDiffUnderADoneContextDoesNoWork(t *testing.T) {
	dir := repo(t)
	write(t, dir, "new.txt", "brand new\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, _, err := git(ctx, dir, "", false, "status"); err == nil {
		t.Error("git under a cancelled context reported success")
	}
	if result := PatchUntracked(ctx, dir, "new.txt", patchOptions{}); !result.Truncated || result.Text != "" {
		t.Errorf("a patch cut short by its context must be discarded, got %+v", result)
	}
	list := []Item{{File: "new.txt", Code: "??", Status: StatusAdded}}
	files := buildFiles(ctx, dir, "HEAD", list, map[string]Stat{}, patchBatch{patches: map[string]string{}}, patchOptions{})
	if len(files) != 1 || files[0].Patch != emptyPatch("new.txt") || files[0].Additions != 0 {
		t.Errorf("per-file work ran under a done context: %+v", files)
	}
}

func TestLimitedBufferFailsTheWriteThatOverflows(t *testing.T) {
	capped := &limitedBuffer{buf: new(bytes.Buffer), limit: 4}
	if n, err := capped.Write([]byte("ab")); n != 2 || err != nil {
		t.Fatalf("a write within the limit: n=%d err=%v", n, err)
	}
	if n, err := capped.Write([]byte("cdef")); n != 2 || err == nil {
		t.Fatalf("the overflowing write must fail after filling the room: n=%d err=%v", n, err)
	}
	if !capped.truncated || capped.buf.String() != "abcd" {
		t.Fatalf("truncated=%v buf=%q", capped.truncated, capped.buf.String())
	}
	if n, err := capped.Write([]byte("g")); n != 0 || err == nil {
		t.Fatalf("a write past the limit must fail outright: n=%d err=%v", n, err)
	}
}
