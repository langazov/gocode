package builtins

import (
	"context"
	"fmt"
	"os"
	"strings"
)

type WriteTool struct {
	resolver Resolver
	// diagnoser, when set, appends the language servers' verdict on the
	// written file to the tool output.
	diagnoser Diagnoser
}

func NewWriteTool(resolver Resolver) *WriteTool {
	return &WriteTool{resolver: resolver}
}

// NewWriteToolWith adds LSP diagnostics reporting to the write tool.
func NewWriteToolWith(resolver Resolver, diagnoser Diagnoser) *WriteTool {
	return &WriteTool{resolver: resolver, diagnoser: diagnoser}
}

func (t *WriteTool) Name() string { return "write" }

func (t *WriteTool) Description() string {
	return strings.Join([]string{
		"Write a file, creating it (and its parent directories) or replacing its entire contents.",
		"",
		"Usage:",
		"- Use this for new files. To change part of an existing file use edit or apply_patch instead: they send only the change and cannot drop the rest of the file by accident.",
		"- Overwriting an existing file requires having read it in this session; the write fails otherwise, and also if the file changed on disk since you read it.",
		"- content is the complete file. Do not abbreviate with placeholders such as \"rest unchanged\".",
		"- Do not create documentation or README files unless asked.",
		"- The result includes any diagnostics the language server reports for the file.",
		"Relative paths resolve from the working directory.",
	}, "\n")
}

func (t *WriteTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "File path to write",
			},
			"content": map[string]any{
				"type":        "string",
				"description": "Content to write to the file",
			},
		},
		"required": []string{"path", "content"},
	}
}

func (t *WriteTool) Execute(ctx context.Context, input map[string]any) (string, error) {
	path := stringArg(input, "path")
	content := stringArg(input, "content")
	if path == "" {
		return "", fmt.Errorf("write: path is required")
	}
	target, err := t.resolver.ResolveCtx(ctx, path)
	if err != nil {
		return "", err
	}
	_, statErr := os.Stat(target)
	existed := statErr == nil
	if err := checkFileFresh(ctx, target, path, true); err != nil {
		return "", err
	}
	if err := writeText(ctx, target, []byte(content)); err != nil {
		return "", fmt.Errorf("Unable to write %s", path)
	}
	noteFileSeen(ctx, target)
	verb := "Created"
	if existed {
		verb = "Wrote"
	}
	return fmt.Sprintf("%s file successfully: %s", verb, target) + diagnosticsFooter(ctx, t.diagnoser, target), nil
}
