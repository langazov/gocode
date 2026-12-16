package builtins

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/langazov/gocode-go/internal/rag/ignore"
)

// heavyDirs are directories a search essentially never wants: version-control
// stores and installed dependencies. They are skipped even in a project with
// no .gitignore, because one node_modules can hold more files than the rest
// of the repository put together and a walk through it turns a search that
// should take milliseconds into one that takes a minute.
var heavyDirs = map[string]bool{
	".git":         true,
	".hg":          true,
	".svn":         true,
	".jj":          true,
	".bzr":         true,
	"node_modules": true,
}

// searchWalk decides what a grep or glob walk descends into and reports.
//
// Two things are left out by default: heavyDirs, and whatever the project's
// own .gitignore/.ignore files exclude (the same matcher the semantic index
// uses, so the two agree on what "the project's files" means). Neither is a
// sandbox — both exist to keep a search fast and its results relevant — so a
// caller that spells an excluded name out, in the path argument or as a
// literal segment of the pattern, still gets it: `glob node_modules/foo/*.js`
// and `grep path=dist` must keep working.
type searchWalk struct {
	root string
	// named holds the names the caller wrote literally. An entry with one of
	// these names is never skipped.
	named map[string]bool
	// ignores is nil when ignore files are not consulted: the search root is
	// itself inside an ignored directory, so the caller has already said
	// they want ignored content.
	ignores *ignore.Stack
}

// newSearchWalk prepares a walk of base. projectRoot is where ignore files
// start applying from (the working directory); patterns are the caller's glob
// patterns, mined for literal names.
func newSearchWalk(projectRoot, base string, patterns ...string) *searchWalk {
	walk := &searchWalk{root: filepath.Clean(base), named: map[string]bool{}}
	for _, pattern := range patterns {
		for _, name := range literalSegments(pattern) {
			walk.named[name] = true
		}
	}

	projectRoot = filepath.Clean(projectRoot)
	if rel, err := filepath.Rel(projectRoot, walk.root); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		// An allowed directory outside the project: it is its own root for
		// ignore purposes, since nothing above it belongs to the project.
		projectRoot = walk.root
	}
	walk.ignores = ignore.New(walk.root, projectRoot)

	// A path argument at or below an excluded directory is the caller naming
	// it. Every directory from the project root down to the search root
	// counts as named, and ignore files stop applying altogether if one of
	// them is ignored — otherwise `path=dist` would descend into dist only to
	// have every file in it filtered by the rule that excludes dist/**.
	for dir := walk.root; dir != projectRoot; {
		walk.named[filepath.Base(dir)] = true
		if walk.ignores != nil && walk.ignores.Ignored(dir, true) {
			walk.ignores = nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return walk
}

// literalSegments returns the names a glob pattern spells out exactly: path
// segments, and brace alternatives within them, that contain no wildcard.
// "node_modules/**/*.js" names node_modules; "{dist,build}/*.map" names both;
// "**/*.js" names nothing.
func literalSegments(pattern string) []string {
	var names []string
	for _, segment := range strings.Split(filepath.ToSlash(pattern), "/") {
		for _, part := range strings.FieldsFunc(segment, func(r rune) bool {
			return r == '{' || r == '}' || r == ','
		}) {
			if part == "" || part == "." || strings.ContainsAny(part, "*?[]\\") {
				continue
			}
			names = append(names, part)
		}
	}
	return names
}

// skipDir reports whether the walk should not descend into the directory at
// path. It must be called for every directory in walk order, since it is also
// what keeps the ignore stack in step with the walk.
func (w *searchWalk) skipDir(path, name string) bool {
	if path == w.root {
		return false
	}
	named := w.named[name]
	if heavyDirs[name] && !named {
		return true
	}
	if w.ignores == nil {
		return false
	}
	if w.ignores.Descend(path, true) && !named {
		return true
	}
	w.ignores.Push(path)
	return false
}

// skipFile reports whether the file at path is excluded by an ignore file.
func (w *searchWalk) skipFile(path, name string) bool {
	if w.ignores == nil {
		return false
	}
	return w.ignores.Descend(path, false) && !w.named[name]
}

// walkSearchTree walks base for a search tool, calling visit with each file
// that survives the exclusions along with its slash-separated path relative
// to base. visit returns fs.SkipAll to end the walk early.
//
// The context is checked at every entry. A walk over a large tree used to be
// impossible to interrupt: cancelling the turn left the tool call running to
// the end of the filesystem.
func walkSearchTree(ctx context.Context, projectRoot, base string, patterns []string, visit func(path, relative string, entry fs.DirEntry) error) error {
	walk := newSearchWalk(projectRoot, base, patterns...)
	return filepath.WalkDir(walk.root, func(path string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			if walk.skipDir(path, entry.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if walk.skipFile(path, entry.Name()) {
			return nil
		}
		relative, relErr := filepath.Rel(walk.root, path)
		if relErr != nil {
			return nil
		}
		return visit(path, filepath.ToSlash(relative), entry)
	})
}

// lineReader yields a file's lines one at a time, holding at most max bytes
// of any single line.
//
// bufio.Scanner cannot do this job: a line longer than its buffer is an
// error, not a long line, so one minified bundle or a JSON document on a
// single line made `read` fail outright and made grep drop the file without
// a word. Here the excess of an overlong line is read and discarded, and the
// caller is told the line was cut.
type lineReader struct {
	reader *bufio.Reader
	max    int
	line   []byte
}

func newLineReader(source io.Reader, max int) *lineReader {
	return &lineReader{reader: bufio.NewReaderSize(source, 64*1024), max: max}
}

// next returns the next line without its terminator ("\n" or "\r\n", as
// bufio.ScanLines strips them), and whether it was cut to max bytes. The
// slice is only valid until the following call. It returns io.EOF after the
// last line; a final line with no terminator is still a line.
func (l *lineReader) next() ([]byte, bool, error) {
	l.line = l.line[:0]
	truncated := false
	read := false
	for {
		fragment, err := l.reader.ReadSlice('\n')
		if len(fragment) > 0 {
			read = true
		}
		complete := err == nil
		if complete {
			fragment = fragment[:len(fragment)-1]
		}
		if room := l.max - len(l.line); len(fragment) > room {
			fragment = fragment[:room]
			truncated = true
		}
		l.line = append(l.line, fragment...)
		switch {
		case complete:
			return l.finish(truncated), truncated, nil
		case err == bufio.ErrBufferFull:
			continue
		case err == io.EOF:
			if !read {
				return nil, false, io.EOF
			}
			return l.finish(truncated), truncated, nil
		default:
			return nil, false, err
		}
	}
}

// finish drops the carriage return of a CRLF terminator. A line that was cut
// did not keep its end, so there is nothing to drop.
func (l *lineReader) finish(truncated bool) []byte {
	if !truncated {
		return bytes.TrimSuffix(l.line, []byte("\r"))
	}
	return l.line
}
