package builtins

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
)

// defaultGlobLimit is how many paths one search returns. It was 10000: a
// "**/*" in a large repository came back as hundreds of kilobytes of paths.
const defaultGlobLimit = 500

type GlobTool struct {
	resolver Resolver
}

func NewGlobTool(resolver Resolver) *GlobTool {
	return &GlobTool{resolver: resolver}
}

func (t *GlobTool) Name() string { return "glob" }

func (t *GlobTool) Description() string {
	return strings.Join([]string{
		"Find files by name with a glob pattern such as \"**/*.go\" or \"src/**/*_test.ts\". Returns paths relative to the searched directory, sorted.",
		"",
		"Usage:",
		"- Use this instead of find or ls through bash.",
		"- ** matches any number of directories; * matches within one path segment; {a,b} matches alternatives.",
		"- At most 500 paths are returned unless limit says otherwise; the result says when it was cut off.",
		"- To search inside files use grep.",
		"- Files excluded by .gitignore and dependency directories such as node_modules are skipped unless the pattern or path names them.",
	}, "\n")
}

func (t *GlobTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{
				"type":        "string",
				"description": "Glob pattern to match files against (supports **)",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "Directory to search. Defaults to the working directory.",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "Maximum results to return",
			},
		},
		"required": []string{"pattern"},
	}
}

func (t *GlobTool) Execute(ctx context.Context, input map[string]any) (string, error) {
	pattern := stringArg(input, "pattern")
	if pattern == "" {
		return "", fmt.Errorf("glob: pattern is required")
	}
	limit := intArg(input, "limit", defaultGlobLimit)
	if limit < 1 {
		// The value is the model's. A negative one reached matches[:limit]
		// in globFiles and panicked.
		limit = defaultGlobLimit
	}
	base := t.resolver.Root
	if sub := stringArg(input, "path"); sub != "" {
		resolved, err := t.resolver.ResolveCtx(ctx, sub)
		if err != nil {
			return "", err
		}
		base = resolved
	}
	matches, err := globFiles(ctx, t.resolver.Root, base, pattern, limit)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("Unable to find files matching %s", pattern)
	}
	if len(matches) == 0 {
		return "No files found", nil
	}
	output := strings.Join(matches, "\n")
	if len(matches) >= limit {
		output += fmt.Sprintf("\n\n(Results cut off at %d files; there may be more. Use a more specific pattern or path.)", limit)
	}
	return output, nil
}

// globFiles lists the files under base matching pattern, relative to base.
// projectRoot is the working directory, where ignore files apply from.
func globFiles(ctx context.Context, projectRoot, base, pattern string, limit int) ([]string, error) {
	var matches []string
	pattern = filepath.ToSlash(pattern)
	err := walkSearchTree(ctx, projectRoot, base, []string{pattern}, func(_, relative string, _ fs.DirEntry) error {
		if len(matches) >= limit {
			return fs.SkipAll
		}
		if matched, matchErr := doublestar.Match(pattern, relative); matchErr == nil && matched {
			matches = append(matches, relative)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}
