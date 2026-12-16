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
	return "Read a text file by line offset or list a directory page. Relative paths resolve from the working directory."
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
	return readFile(ctx, target, offset, limit)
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
	for line < offset+limit {
		text, _, err := lines.next()
		if err == io.EOF {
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
	return strings.TrimRight(out.String(), "\n"), nil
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
