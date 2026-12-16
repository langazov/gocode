// Package vcs ports the TypeScript VCS layer: git plumbing wrappers
// (packages/opencode/src/git/index.ts) and the working-tree/branch diff
// service built on them (packages/opencode/src/project/vcs.ts).
//
// git is a system tool invoked over exec, the same posture as the bash
// builtin; the "no runtime installs" rule in documentation/10-development.md
// is about downloading code, not about calling binaries already on PATH.
package vcs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// StatusKind is the coarse change classification every surface agrees on
// (git/index.ts's `kind` and the VcsFileDiff schema's status literals).
type StatusKind string

const (
	StatusAdded    StatusKind = "added"
	StatusDeleted  StatusKind = "deleted"
	StatusModified StatusKind = "modified"
)

// statusKind maps a porcelain XY code to the coarse classification, porting
// git/index.ts's `kind`:
//
//	const kind = (code: string): Kind => {
//	  if (code === "??") return "added"
//	  if (code.includes("U")) return "modified"
//	  if (code.includes("A") && !code.includes("D")) return "added"
//	  if (code.includes("D") && !code.includes("A")) return "deleted"
//	  return "modified"
//	}
func statusKind(code string) StatusKind {
	if code == "??" {
		return StatusAdded
	}
	if strings.Contains(code, "U") {
		return StatusModified
	}
	if strings.Contains(code, "A") && !strings.Contains(code, "D") {
		return StatusAdded
	}
	if strings.Contains(code, "D") && !strings.Contains(code, "A") {
		return StatusDeleted
	}
	return StatusModified
}

// Item is one changed path with its porcelain classification
// (git/index.ts's Git.Item).
type Item struct {
	File   string
	Code   string
	Status StatusKind
}

// Stat counts the lines a change adds and removes (Git.Stat).
type Stat struct {
	File      string
	Additions int
	Deletions int
}

// Base is a default-branch candidate: its short name plus the ref to diff
// against (Git.Base).
type Base struct {
	Name string
	Ref  string
}

// PatchResult is a bounded git patch: the text when it fit, or a truncated
// flag when maxOutputBytes cut it short (Git.Patch). Callers discard the
// text of a truncated patch rather than render half a diff.
type PatchResult struct {
	Text      string
	Truncated bool
}

// patchOptions carries the context-line count and byte cap shared by every
// patch producer (git/index.ts's PatchOptions).
type patchOptions struct {
	Context        int
	MaxOutputBytes int64
}

// gitWaitDelay bounds how long Run waits for git's output pipes after the
// context has killed it. Without it a child that inherited the pipe (a
// credential helper, an fsmonitor daemon git just spawned) keeps Run blocked
// for as long as that child lives, so the timeout would stop git and still
// not return.
const gitWaitDelay = 2 * time.Second

// command builds a git invocation that dies with ctx. Every producer in this
// package answers an HTTP request, and a git that hangs — a lock held by
// another process, a network filesystem that stopped answering — would
// otherwise hold that request's goroutine forever.
func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = gitWaitDelay
	return cmd
}

// git runs one git command in dir and returns its combined stdout. A
// non-zero exit is not always an error: the TS wrappers translate specific
// failures into "absent" (no HEAD, no default branch), so callers pass
// wantExit=false for those probes and receive ("", exitCode, nil).
func git(ctx context.Context, dir string, stdin string, wantExit bool, args ...string) (string, int, error) {
	cmd := command(ctx, dir, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	// exec.ExitError is the expected "git said no"; surface its code without
	// wrapping so probes can branch on it.
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return "", -1, err
	}
	if ctxErr := ctx.Err(); err != nil && ctxErr != nil {
		// Killed by the deadline. Whatever reached stdout before the kill
		// is a prefix of the answer, and a prefix of a status or numstat
		// listing parses cleanly into a wrong one.
		return "", -1, ctxErr
	}
	code := 0
	if err != nil {
		code = exitErr.ExitCode()
	}
	if code != 0 && wantExit {
		return "", code, errors.New(strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), code, nil
}

// gitOut runs git and returns trimmed stdout, ignoring a non-zero exit.
func gitOut(ctx context.Context, dir string, args ...string) string {
	out, _, _ := git(ctx, dir, "", false, args...)
	return strings.TrimSpace(out)
}

// gitCheck runs git and reports whether it exited zero.
func gitCheck(ctx context.Context, dir string, args ...string) bool {
	_, code, _ := git(ctx, dir, "", false, args...)
	return code == 0
}

// gitText runs git and returns trimmed stdout, or "" on a non-zero exit
// (git/index.ts's `text`+`out` pair).
func gitText(ctx context.Context, dir string, args ...string) string {
	out, code, _ := git(ctx, dir, "", false, args...)
	if code != 0 {
		return ""
	}
	return strings.TrimSpace(out)
}

// gitRaw runs git and returns stdout verbatim (no trim) for NUL-delimited
// record streams, where porcelain's first record legitimately begins with a
// space (" M file") and a whole-output TrimSpace would corrupt it.
func gitRaw(ctx context.Context, dir string, args ...string) string {
	out, code, _ := git(ctx, dir, "", false, args...)
	if code != 0 {
		return ""
	}
	return out
}

// gitLines runs git and returns its trimmed, non-empty stdout lines
// (git/index.ts's `lines`).
func gitLines(ctx context.Context, dir string, args ...string) []string {
	out := gitText(ctx, dir, args...)
	if out == "" {
		return nil
	}
	parts := strings.Split(out, "\n")
	lines := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// nuls splits a NUL-terminated record stream (git/index.ts's `nuls`).
func nuls(out string) []string {
	return strings.Split(strings.TrimRight(out, "\x00"), "\x00")
}

// Branch returns the checked-out branch, or "" when detached or outside a
// repository (Git.branch: `symbolic-ref --quiet --short HEAD`).
func Branch(ctx context.Context, dir string) string {
	return gitText(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
}

// HasHead reports whether the repository has any commit (Git.hasHead:
// `rev-parse --verify HEAD`). A fresh `git init` has none, and "diff against
// HEAD" must degrade to "untracked files only" there.
func HasHead(ctx context.Context, dir string) bool {
	return gitCheck(ctx, dir, "rev-parse", "--verify", "HEAD")
}

// MergeBase returns the merge base of base and HEAD, or "" when the two
// histories are unrelated or the ref is absent (Git.mergeBase).
func MergeBase(ctx context.Context, dir, base string) string {
	return gitText(ctx, dir, "merge-base", base, "HEAD")
}

// DefaultBranch resolves the branch "main branch" diffs compare against,
// porting Git.defaultBranch's precedence exactly:
//
//	remote HEAD of the primary remote  →  init.defaultBranch if local
//	→  "main" if local  →  "master" if local  →  none
//
// The primary remote is origin when present, otherwise the only remote,
// otherwise upstream, otherwise the first (git/index.ts's `primary`).
func DefaultBranch(ctx context.Context, dir string) (Base, bool) {
	remote := primaryRemote(ctx, dir)
	if remote != "" {
		head := gitText(ctx, dir, "symbolic-ref", "refs/remotes/"+remote+"/HEAD")
		if head != "" {
			ref := strings.TrimPrefix(head, "refs/remotes/")
			if name, ok := strings.CutPrefix(ref, remote+"/"); ok && name != "" {
				return Base{Name: name, Ref: ref}, true
			}
		}
	}

	list := localBranches(ctx, dir)
	if name := gitText(ctx, dir, "config", "init.defaultBranch"); name != "" {
		for _, branch := range list {
			if branch == name {
				return Base{Name: name, Ref: name}, true
			}
		}
	}
	for _, fallback := range []string{"main", "master"} {
		for _, branch := range list {
			if branch == fallback {
				return Base{Name: fallback, Ref: fallback}, true
			}
		}
	}
	return Base{}, false
}

// primaryRemote picks the remote whose HEAD names the default branch
// (git/index.ts's `primary`): origin, else the sole remote, else upstream,
// else the first listed.
func primaryRemote(ctx context.Context, dir string) string {
	list := gitLines(ctx, dir, "remote")
	for _, name := range []string{"origin", "upstream"} {
		for _, remote := range list {
			if remote == name {
				return name
			}
		}
	}
	if len(list) == 1 {
		return list[0]
	}
	if len(list) > 0 {
		return list[0]
	}
	return ""
}

// localBranches lists refs/heads short names (git/index.ts's `refs`).
func localBranches(ctx context.Context, dir string) []string {
	return gitLines(ctx, dir, "for-each-ref", "--format=%(refname:short)", "refs/heads")
}

// Status lists every change including untracked files, unquoted and
// classified (Git.status: porcelain v1, -z, no renames).
func Status(ctx context.Context, dir string) []Item {
	out := gitRaw(ctx, dir, "status", "--porcelain=v1", "--untracked-files=all", "--no-renames", "-z", "--", ".")
	if out == "" {
		return nil
	}
	items := make([]Item, 0, 8)
	for _, record := range nuls(out) {
		// TS reads item.slice(3) for the path and item.slice(0, 2) for the
		// code; the split record is "<XY> <path>" and a shorter record is
		// not a path-bearing one.
		if len(record) < 4 {
			continue
		}
		file := unquoteGitPath(record[3:])
		if file == "" {
			continue
		}
		code := record[:2]
		items = append(items, Item{File: file, Code: code, Status: statusKind(code)})
	}
	return items
}

// NameStatus lists tracked changes between ref and the working tree, porting
// Git.diff (`diff --name-status -z <ref> -- .`). The -z form emits
// "status\0path\0" pairs (plus an origin path after renames, which
// --no-renames never produces).
func NameStatus(ctx context.Context, dir, ref string) []Item {
	out := gitRaw(ctx, dir, "diff", "--no-ext-diff", "--no-renames", "--name-status", "-z", ref, "--", ".")
	if out == "" {
		return nil
	}
	records := nuls(out)
	items := make([]Item, 0, len(records)/2)
	for i := 0; i+1 < len(records); i += 2 {
		code, file := records[i], records[i+1]
		if code == "" || file == "" {
			continue
		}
		items = append(items, Item{File: unquoteGitPath(file), Code: code, Status: statusKind(code)})
	}
	return items
}

// Numstat lists per-file add/delete counts against ref (Git.stats:
// `diff --numstat -z`), with binary files reporting 0/0 the way the TS
// producer treats a "-" pair.
func Numstat(ctx context.Context, dir, ref string) []Stat {
	out := gitRaw(ctx, dir, "diff", "--no-ext-diff", "--no-renames", "--numstat", "-z", ref, "--", ".")
	return parseNumstat(out)
}

// parseNumstat reads "-z" numstat output: "adds\tdels\tpath\0" records.
func parseNumstat(out string) []Stat {
	if out == "" {
		return nil
	}
	stats := make([]Stat, 0, 8)
	for _, record := range nuls(out) {
		first := strings.IndexByte(record, '\t')
		if first == -1 {
			continue
		}
		second := strings.IndexByte(record[first+1:], '\t')
		if second == -1 {
			continue
		}
		second += first + 1
		file := record[second+1:]
		if file == "" {
			continue
		}
		stats = append(stats, Stat{
			File:      unquoteGitPath(file),
			Additions: parseNumField(record[:first]),
			Deletions: parseNumField(record[first+1 : second]),
		})
	}
	return stats
}

// parseNumField reads a numstat count, mapping "-" (binary) and garbage to 0
// (TS's Number.isFinite guards).
func parseNumField(field string) int {
	if field == "-" || field == "" {
		return 0
	}
	value, err := strconv.Atoi(field)
	if err != nil {
		return 0
	}
	return value
}

// PatchAll renders one combined patch for every tracked change against ref
// (Git.patchAll). maxOutputBytes bounds the capture; a truncation means the
// caller must fall back rather than show a partial diff.
func PatchAll(ctx context.Context, dir, ref string, opts patchOptions) PatchResult {
	args := []string{
		"diff", "--patch", "--no-ext-diff", "--no-renames",
		"--unified=" + strconv.Itoa(contextLines(opts)),
		ref, "--", ".",
	}
	return gitPatched(ctx, dir, args, opts)
}

// Patch renders the patch for one tracked file (Git.patch).
func Patch(ctx context.Context, dir, ref, file string, opts patchOptions) PatchResult {
	args := []string{
		"diff", "--patch", "--no-ext-diff", "--no-renames",
		"--unified=" + strconv.Itoa(contextLines(opts)),
		ref, "--", file,
	}
	return gitPatched(ctx, dir, args, opts)
}

// PatchUntracked renders the patch for a file git has never seen, diffing
// against /dev/null (Git.patchUntracked).
func PatchUntracked(ctx context.Context, dir, file string, opts patchOptions) PatchResult {
	args := []string{
		"diff", "--no-index", "--patch", "--no-ext-diff", "--no-renames",
		"--unified=" + strconv.Itoa(contextLines(opts)),
		"--", "/dev/null", file,
	}
	return gitPatched(ctx, dir, args, opts)
}

// StatUntracked counts an untracked file's lines without rendering a patch
// (Git.statUntracked). Absent yields ok=false; binary yields a zero stat.
//
// TS asks git (`diff --no-index --numstat -- /dev/null <file>`), one process
// per untracked file. A fresh checkout with a few thousand untracked files
// turned one diff request into a few thousand forks for numbers that are a
// line count, so this reads the file instead and reproduces what numstat
// reports: every line counted including an unterminated last one, 0/0 for an
// empty file and for a binary one (git's own test: a NUL in the first 8000
// bytes), one line for a symlink (git diffs its target path as the content),
// and no stat for a directory or anything else that is not a file. A test
// holds each of these against git's own answer.
func StatUntracked(dir, file string) (Stat, bool) {
	path := filepath.Join(dir, filepath.FromSlash(file))
	info, err := os.Lstat(path)
	if err != nil {
		return Stat{}, false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if target, statErr := os.Stat(path); statErr == nil && target.IsDir() {
			// --no-index takes a link to a directory for a directory
			// comparison and fails, so git reports nothing for it.
			return Stat{}, false
		}
		return Stat{File: file, Additions: 1}, true
	}
	if !info.Mode().IsRegular() {
		// Opening a FIFO would block until something wrote to it.
		return Stat{}, false
	}
	handle, err := os.Open(path)
	if err != nil {
		return Stat{}, false
	}
	defer handle.Close()

	reader := bufio.NewReaderSize(handle, 64*1024)
	head, _ := reader.Peek(binarySniffBytes)
	if bytes.IndexByte(head, 0) != -1 {
		return Stat{File: file}, true
	}
	lines := 0
	var last byte = '\n'
	buffer := make([]byte, 64*1024)
	for {
		n, readErr := reader.Read(buffer)
		if n > 0 {
			lines += bytes.Count(buffer[:n], []byte{'\n'})
			last = buffer[n-1]
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return Stat{}, false
		}
	}
	if last != '\n' {
		lines++
	}
	return Stat{File: file, Additions: lines}, true
}

// binarySniffBytes is how much of a file git inspects for a NUL before
// calling it binary (FIRST_FEW_BYTES in git's xdiff-interface.c).
const binarySniffBytes = 8000

// contextLines defaults to git's own 3 when unset, mirroring
// git/index.ts's `options?.context ?? 3`.
func contextLines(opts patchOptions) int {
	if opts.Context > 0 {
		return opts.Context
	}
	return 3
}

// gitPatched runs a patch command with a bounded capture. --no-index always
// exits 1 on a difference, so exit codes are advisory here; the truncation
// flag is what callers branch on.
func gitPatched(ctx context.Context, dir string, args []string, opts patchOptions) PatchResult {
	cmd := command(ctx, dir, args...)
	var stdout bytes.Buffer
	limit := opts.MaxOutputBytes
	if limit <= 0 {
		limit = defaultPatchBytes
	}
	capped := &limitedBuffer{buf: &stdout, limit: limit}
	cmd.Stdout = capped
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		// Killed by the deadline mid-render: what was captured is half a
		// diff, which is exactly what a truncated result exists to discard.
		return PatchResult{Truncated: true}
	}
	if err != nil && capped.truncated {
		// The cap killed the pipe before git could finish: that is the
		// bounded capture working, not a failure to run.
		return PatchResult{Truncated: true}
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return PatchResult{Truncated: true}
	}
	if capped.truncated {
		return PatchResult{Truncated: true}
	}
	return PatchResult{Text: stdout.String()}
}

// limitedBuffer accepts up to limit bytes and reports truncation instead of
// growing past it, standing in for Bun's maxOutputBytes child-process option.
//
// Going over the limit is a write error, not a silent discard. The error is
// what stops git: os/exec stops copying and closes its end of the pipe, and
// git dies on its next write. Swallowing the overflow instead left git
// rendering the rest of a multi-gigabyte patch into a buffer that was
// throwing every byte away.
type limitedBuffer struct {
	buf       *bytes.Buffer
	limit     int64
	truncated bool
}

// errPatchCapped is the write error that ends a capture at its byte cap.
var errPatchCapped = errors.New("vcs: patch exceeds the output cap")

func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := b.limit - int64(b.buf.Len())
	if int64(len(p)) <= room {
		return b.buf.Write(p)
	}
	b.truncated = true
	if room <= 0 {
		return 0, errPatchCapped
	}
	n, _ := b.buf.Write(p[:room])
	return n, errPatchCapped
}

// unquoteGitPath decodes git's C-style quoted paths. git quotes any path
// with non-ASCII or control bytes as "i\303\251n.txt", and the TS layer
// decodes both here (git/index.ts's parseQuotedPath) and again on the API
// surface (session/summary.ts's unquoteGitPath, which this mirrors more
// closely because it carries the full escape set including octal).
func unquoteGitPath(input string) string {
	if !strings.HasPrefix(input, `"`) {
		return input
	}
	if !strings.HasSuffix(input, `"`) || len(input) < 2 {
		return input
	}
	var out []byte
	body := input[1 : len(input)-1]
	for i := 0; i < len(body); i++ {
		char := body[i]
		if char != '\\' {
			out = append(out, char)
			continue
		}
		i++
		if i >= len(body) {
			out = append(out, '\\')
			break
		}
		next := body[i]
		switch {
		case next >= '0' && next <= '7':
			// Up to three octal digits name one byte.
			end := min(i+3, len(body))
			chunk := body[i:end]
			digits := 0
			for digits < len(chunk) && chunk[digits] >= '0' && chunk[digits] <= '7' {
				digits++
			}
			if digits > 0 {
				value, err := strconv.ParseUint(chunk[:digits], 8, 8)
				if err == nil {
					out = append(out, byte(value))
					i += digits - 1
					continue
				}
			}
			out = append(out, next)
		case next == 'n':
			out = append(out, '\n')
		case next == 'r':
			out = append(out, '\r')
		case next == 't':
			out = append(out, '\t')
		case next == 'b':
			out = append(out, '\b')
		case next == 'f':
			out = append(out, '\f')
		case next == 'v':
			out = append(out, '\v')
		default:
			// \", \\ and anything unrecognized keep the escaped character,
			// matching the TS parser's fallthrough.
			out = append(out, next)
		}
	}
	return string(out)
}
