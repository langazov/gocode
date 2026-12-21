package builtins

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/langazov/gocode-go/internal/db"
	"github.com/langazov/gocode-go/internal/tool"
)

type TodoTool struct {
	db *db.DB
}

func NewTodoTool(database *db.DB) *TodoTool {
	return &TodoTool{db: database}
}

func (t *TodoTool) Name() string { return "todowrite" }

func (t *TodoTool) Description() string {
	return strings.Join([]string{
		"Create and maintain the task list for this session. The user sees it, so it also shows them your progress.",
		"",
		"Usage:",
		"- Use it for work with three or more distinct steps, or when the user gives several tasks. Skip it for a single straightforward change or a question.",
		"- Each call replaces the whole list: send every item, with its current status (pending, in_progress, completed, cancelled).",
		"- Keep exactly one item in_progress. Mark an item completed as soon as it is done, not in a batch at the end, and only when it is actually finished and verified.",
		"- Add items you discover along the way; cancel ones that turn out not to be needed.",
	}, "\n")
}

func (t *TodoTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"todos": map[string]any{
				"type":        "array",
				"description": "The updated todo list",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"content":  map[string]any{"type": "string", "description": "Brief description of the task"},
						"status":   map[string]any{"type": "string", "description": "pending, in_progress, completed, or cancelled"},
						"priority": map[string]any{"type": "string", "description": "high, medium, or low"},
					},
					"required": []string{"content", "status", "priority"},
				},
			},
		},
		"required": []string{"todos"},
	}
}

type todoItem struct {
	Content  string `json:"content"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
}

// Execute without a session context cannot persist todos; the registry routes
// this tool through ExecuteWithContext instead.
func (t *TodoTool) Execute(ctx context.Context, input map[string]any) (string, error) {
	return "", fmt.Errorf("todowrite: missing session context")
}

func (t *TodoTool) ExecuteWithContext(ctx context.Context, input map[string]any, exec tool.ExecContext) (string, error) {
	if exec.SessionID == "" {
		return "", fmt.Errorf("todowrite: missing session context")
	}
	rawTodos, ok := input["todos"].([]any)
	if !ok {
		return "", fmt.Errorf("todowrite: todos must be an array")
	}
	todos := make([]todoItem, 0, len(rawTodos))
	for _, raw := range rawTodos {
		itemMap, ok := raw.(map[string]any)
		if !ok {
			return "", fmt.Errorf("todowrite: invalid todo entry")
		}
		todos = append(todos, todoItem{
			Content:  stringField(itemMap, "content"),
			Status:   stringField(itemMap, "status"),
			Priority: stringField(itemMap, "priority"),
		})
	}
	if err := t.replaceAll(ctx, exec.SessionID, todos); err != nil {
		return "", fmt.Errorf("Unable to update todos")
	}
	encoded, err := json.MarshalIndent(todos, "", "  ")
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func (t *TodoTool) replaceAll(ctx context.Context, sessionID string, todos []todoItem) error {
	return t.db.Transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM todo WHERE session_id = ?`, sessionID); err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		for position, item := range todos {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO todo (session_id, content, status, priority, position, time_created, time_updated)
				VALUES (?, ?, ?, ?, ?, ?, ?)`,
				sessionID, item.Content, item.Status, item.Priority, position, now, now); err != nil {
				return err
			}
		}
		return nil
	})
}

func stringField(input map[string]any, key string) string {
	value, _ := input[key].(string)
	return value
}
