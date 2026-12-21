package builtins

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/langazov/gocode-go/internal/tool"
)

const (
	defaultReadLimit = 2000
	maxLineLength    = 2000
	// maxReadBytes caps one page of a file. The line limit alone does not
	// bound it — two thousand lines of two thousand characters is four
	// megabytes — and the read tool is exempt from the runner's own cap on
	// tool results (session.selfBoundedTools) because it can say exactly how
	// to get the next page. Matches MAX_BYTES in upstream's read.ts.
	maxReadBytes = 50 * 1024
)

type ReadTool struct {
	resolver Resolver
	// diagnoser, when set, warms the language servers for files that are read,
	// so a later edit does not pay for server startup.
	diagnoser Diagnoser
}

func NewReadTool(resolver Resolver) *ReadTool {
	return &ReadTool{resolver: resolver}
}

// NewReadToolWith warms LSP servers on read.
func NewReadToolWith(resolver Resolver, diagnoser Diagnoser) *ReadTool {
	return &ReadTool{resolver: resolver, diagnoser: diagnoser}
}

func (t *ReadTool) Name() string { return "read" }

func (t *ReadTool) Description() string {
	return strings.Join([]string{
		"Read a text file, or list a directory.",
		"",
		"Usage:",
		"- By default the first 2000 lines are returned. For a larger file pass offset (1-based line number) and limit to read a specific range; the result ends with a note saying whether more lines follow and where to continue.",
		"- Each line is prefixed with its line number and a colon (\"42: text\"). The prefix is not part of the file: leave it out when you quote the text in an edit.",
		"- Lines longer than 2000 characters are cut, and a page is capped at 50 KB.",
		"- When you already know which part you need (from a grep result, an error's line number), read that range rather than the whole file.",
		"- Read several files at once by making the calls in the same response.",
		"- A directory path returns its entries, one per line, directories marked with a trailing slash.",
		"- Read a file before you edit or overwrite it.",
		"Relative paths resolve from the working directory.",
	}, "\n")
}

func (t *ReadTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "The absolute or relative path to the file or directory",
			},
			"offset": map[string]any{
				"type":        "integer",
				"description": "The 1-based line or directory entry offset to start reading from",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "The maximum number of directory entries or text lines to read",
			},
		},
		"required": []string{"path"},
	}
}

func (t *ReadTool) Execute(ctx context.Context, input map[string]any) (string, error) {
	path, _ := input["path"].(string)
	if path == "" {
		return "", fmt.Errorf("read: path is required")
	}
	offset := intArg(input, "offset", 1)
	limit := intArg(input, "limit", defaultReadLimit)
	if offset < 1 {
		offset = 1
	}
	if limit < 1 {
		limit = defaultReadLimit
	}
	target, err := t.resolver.ResolveCtx(ctx, path)
	if err != nil {
		return "", err
	}
	if isDir(target) {
		return listDirectory(target, offset, limit)
	}
	warmDiagnostics(ctx, t.diagnoser, target)
	if env := tool.EnvFor(ctx); env != nil && env.FS != nil && env.FS.CanRead() {
		content, err := env.FS.ReadTextFile(ctx, target)
		if err != nil {
			return "", fmt.Errorf("Unable to read %s", path)
		}
		return readLines(ctx, strings.NewReader(content), target, offset, limit)
	}
	output, err := readFile(ctx, target, offset, limit)
	if err == nil {
		noteFileSeen(ctx, target)
	}
	return output, err
}

func listDirectory(dir string, offset, limit int) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("Unable to read %s", dir)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		names = append(names, name)
	}
	sort.Strings(names)
	start := offset - 1
	if start > len(names) {
		return "", fmt.Errorf("Offset out of range for %s", dir)
	}
	end := start + limit
	if end > len(names) {
		end = len(names)
	}
	return strings.Join(names[start:end], "\n"), nil
}

func readFile(ctx context.Context, path string, offset, limit int) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("Unable to read %s", path)
	}
	defer file.Close()
	return readLines(ctx, file, path, offset, limit)
}

// readLines renders the numbered window of lines the read tool returns.
//
// It stops at the end of the window. The output never reports the file's
// total line count, so reading on to EOF only made the first page of a
// multi-gigabyte log cost a scan of the whole log.
func readLines(ctx context.Context, source io.Reader, path string, offset, limit int) (string, error) {
	// One byte past the display cap is enough to know a line was cut; the
	// rest of an overlong line is discarded as it is read, so a file that is
	// a single enormous line costs a few kilobytes rather than its own size.
	lines := newLineReader(source, maxLineLength+1)
	var out strings.Builder
	line := 1
	// Why the loop stopped, for the note that ends the page. The model cannot
	// tell a complete file from the first page of one unless it is told, and
	// a model that assumes "complete" edits a file it has seen a tenth of.
	reachedEOF := false
	hitByteCap := false
	for line < offset+limit {
		if out.Len() >= maxReadBytes {
			hitByteCap = true
			break
		}
		text, _, err := lines.next()
		if err == io.EOF {
			reachedEOF = true
			break
		}
		if err != nil {
			return "", fmt.Errorf("Unable to read %s", path)
		}
		if line%1024 == 0 {
			// Skipping to a large offset reads everything before it.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
		}
		if line >= offset {
			suffix := ""
			if len(text) > maxLineLength {
				text = text[:maxLineLength]
				suffix = "... (line truncated)"
			}
			fmt.Fprintf(&out, "%d: %s%s\n", line, text, suffix)
		}
		line++
	}
	if out.Len() == 0 && offset > 1 && line <= offset {
		return "", fmt.Errorf("Offset out of range for %s", path)
	}
	if !reachedEOF && !hitByteCap {
		// Stopped on the line limit: one more read says whether that was
		// also the end of the file.
		if _, _, err := lines.next(); err == io.EOF {
			reachedEOF = true
		}
	}
	body := strings.TrimRight(out.String(), "\n")
	last := line - 1
	switch {
	case body == "":
		return body, nil
	case reachedEOF:
		return body + fmt.Sprintf("\n\n(End of file - %d lines total)", last), nil
	case hitByteCap:
		return body + fmt.Sprintf("\n\n(Output capped at %d KB. Showing lines %d-%d; use offset=%d to continue.)", maxReadBytes/1024, offset, last, last+1), nil
	default:
		return body + fmt.Sprintf("\n\n(Showing lines %d-%d; the file has more. Use offset=%d to continue.)", offset, last, last+1), nil
	}
}

func intArg(input map[string]any, key string, fallback int) int {
	switch value := input[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	case int64:
		return int(value)
	}
	return fallback
}

func stringArg(input map[string]any, key string) string {
	value, _ := input[key].(string)
	return value
}

func boolArg(input map[string]any, key string) bool {
	value, _ := input[key].(bool)
	return value
}
