package builtins

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// defaultGrepLimit is how many matching lines one search returns. It was
// 1000, which at up to 240 characters a line is a quarter of a megabyte of
// matches — more than any model reads, and enough to crowd out the rest of
// the conversation. Upstream stops at 100.
const defaultGrepLimit = 200

type GrepTool struct {
	resolver Resolver
}

func NewGrepTool(resolver Resolver) *GrepTool {
	return &GrepTool{resolver: resolver}
}

func (t *GrepTool) Name() string { return "grep" }

func (t *GrepTool) Description() string {
	return strings.Join([]string{
		"Search file contents with a regular expression (Go RE2 syntax). Returns matching lines grouped by file, with line numbers.",
		"",
		"Usage:",
		"- Use this instead of running grep or rg through bash.",
		"- Narrow the search with path (a directory or file) and include (a file glob such as \"*.go\" or \"*.{ts,tsx}\").",
		"- Literal special characters need escaping: \"interface\\{\\}\" finds interface{}. The pattern is matched line by line; it cannot span lines.",
		"- Prefix the pattern with (?i) for a case-insensitive search.",
		"- At most 200 matches are returned unless limit says otherwise; the result says when it was cut off. Refine the pattern rather than raising the limit.",
		"- To find files by name rather than content, use glob. For an open-ended investigation that will take many searches, delegate to the task tool.",
		"- Files excluded by .gitignore and dependency directories such as node_modules are skipped unless path or include names them.",
	}, "\n")
}

func (t *GrepTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{
				"type":        "string",
				"description": "Regex pattern to search for in file contents",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "Directory to search. Defaults to the working directory.",
			},
			"include": map[string]any{
				"type":        "string",
				"description": `File glob to include in the search (for example, "*.js" or "*.{ts,tsx}")`,
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "Maximum matches to return",
			},
		},
		"required": []string{"pattern"},
	}
}

func (t *GrepTool) Execute(ctx context.Context, input map[string]any) (string, error) {
	pattern := stringArg(input, "pattern")
	if pattern == "" {
		return "", fmt.Errorf("grep: pattern is required")
	}
	expr, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("grep: invalid pattern: %w", err)
	}
	include := stringArg(input, "include")
	limit := intArg(input, "limit", defaultGrepLimit)
	if limit < 1 {
		limit = defaultGrepLimit
	}
	base := t.resolver.Root
	if sub := stringArg(input, "path"); sub != "" {
		resolved, resolveErr := t.resolver.ResolveCtx(ctx, sub)
		if resolveErr != nil {
			return "", resolveErr
		}
		base = resolved
	}
	matches, err := grepFiles(ctx, t.resolver.Root, base, expr, include, limit)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("Unable to search for %s", pattern)
	}
	if len(matches) == 0 {
		return "No files found", nil
	}
	output := formatGrepOutput(matches)
	if len(matches) >= limit {
		output += fmt.Sprintf("\n\n(Results cut off at %d matches; there may be more. Use a more specific pattern, or path/include to search fewer files.)", limit)
	}
	return output, nil
}

type grepMatch struct {
	path string
	line int
	text string
}

// grepFiles searches the files under base. projectRoot is the working
// directory, where ignore files apply from.
func grepFiles(ctx context.Context, projectRoot, base string, expr *regexp.Regexp, include string, limit int) ([]grepMatch, error) {
	var matches []grepMatch
	err := walkSearchTree(ctx, projectRoot, base, []string{include}, func(path, relative string, entry fs.DirEntry) error {
		if len(matches) >= limit {
			return fs.SkipAll
		}
		if include != "" {
			name := filepath.ToSlash(entry.Name())
			nameMatch, nameErr := doublestar.Match(include, name)
			pathMatch, pathErr := doublestar.Match(include, relative)
			if (nameErr != nil || !nameMatch) && (pathErr != nil || !pathMatch) {
				return nil
			}
		}
		if !entry.Type().IsRegular() && entry.Type()&fs.ModeSymlink == 0 {
			// A FIFO or device has no end to read to; opening one would
			// block the walk for good.
			return nil
		}
		fileMatches, grepErr := grepFile(ctx, path, relative, expr, limit-len(matches))
		if grepErr != nil {
			// A cancelled search stops; any other failure is one unreadable
			// file and the search goes on without it.
			return ctx.Err()
		}
		matches = append(matches, fileMatches...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

// maxGrepLineBytes is how much of one line is held and matched. A longer line
// (a minified bundle, a data file on a single line) is matched on this much
// of it rather than costing the whole file its place in the results.
const maxGrepLineBytes = 4 * 1024 * 1024

func grepFile(ctx context.Context, path, relative string, expr *regexp.Regexp, limit int) ([]grepMatch, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	lines := newLineReader(file, maxGrepLineBytes)
	var matches []grepMatch
	line := 0
	for {
		text, _, err := lines.next()
		if err == io.EOF {
			return matches, nil
		}
		if err != nil {
			return nil, err
		}
		line++
		if line%1024 == 0 {
			// One file can be most of the search (a multi-gigabyte log), so
			// the walk's per-entry check alone would not make it stoppable.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
		}
		if bytes.IndexByte(text, 0) != -1 {
			return nil, nil
		}
		if expr.Match(text) {
			preview := string(text[:min(len(text), 240)])
			if len(text) > 240 {
				preview += "..."
			}
			matches = append(matches, grepMatch{path: relative, line: line, text: preview})
			if len(matches) >= limit {
				return matches, nil
			}
		}
	}
}

func formatGrepOutput(matches []grepMatch) string {
	lines := []string{fmt.Sprintf("Found %d matches", len(matches))}
	current := ""
	for _, match := range matches {
		if current != match.path {
			if current != "" {
				lines = append(lines, "")
			}
			current = match.path
			lines = append(lines, fmt.Sprintf("%s:", match.path))
		}
		lines = append(lines, fmt.Sprintf("  Line %d: %s", match.line, match.text))
	}
	return strings.Join(lines, "\n")
}
