package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/langazov/gocode-go/internal/event"
)

// Durable runner events, mirroring the Step and Tool namespaces in
// packages/schema/src/session-event.ts. All aggregate on sessionID.
var (
	StepStarted = event.Definition{
		Type:    "session.next.step.started",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	StepEnded = event.Definition{
		Type:    "session.next.step.ended",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 2},
	}
	StepFailed = event.Definition{
		Type:    "session.next.step.failed",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 2},
	}
	// StepDiscarded retracts a step that was cut off before it could do
	// anything irreversible — the connection dropped mid-answer, no tool had
	// been dispatched — so the runner can re-attempt it from a clean history.
	// Durable, and deliberately so: it deletes a message the durable events
	// before it created, and a replay that skipped it would resurrect a
	// half-sentence the user has already seen replaced.
	StepDiscarded = event.Definition{
		Type:    "session.next.step.discarded",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	// StepWaiting announces a turn held back by an unreachable network or a
	// provider-stated rate limit, and repeats before every retry. Live-only,
	// like the ask events: a past hold replayed into a reopened session would
	// describe a wait that finished long ago.
	StepWaiting = event.Definition{
		Type: "session.next.step.waiting",
	}
	ToolCalled = event.Definition{
		Type:    "session.next.tool.called",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	// ToolMetaUpdated carries a running tool's own update to its part: the
	// title it wants shown and arbitrary metadata. Today only the task tool
	// uses it — it publishes the child session ID the moment the subagent
	// exists, which is the link the TUI's click-to-open and live progress
	// rows key off (packages/opencode/src/tool/task.ts's ctx.metadata call).
	//
	// Durable so a task call replayed back still points at its child session.
	ToolMetaUpdated = event.Definition{
		Type:    "session.next.tool.metadata",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	ToolSuccess = event.Definition{
		Type:    "session.next.tool.success",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	ToolFailed = event.Definition{
		Type:    "session.next.tool.failed",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	// ToolsPruned clears old tool outputs from what the model is sent, without
	// removing them from the transcript. See context_budget.go.
	ToolsPruned = event.Definition{
		Type:    "session.next.tool.pruned",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	TextStarted = event.Definition{
		Type:    "session.next.text.started",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	// TextDelta is live-only; TextEnded is the replayable full-value boundary.
	// It has no projector: the stored message is brought up to date by
	// textCheckpoint, on a slower clock. See runner_deltas.go.
	TextDelta = event.Definition{
		Type: "session.next.text.delta",
	}
	// textCheckpoint and reasoningCheckpoint are never published. They exist
	// to key the projector that appends streamed text to the stored message
	// (event.Bus.Apply).
	textCheckpoint = event.Definition{
		Type: "session.next.text.checkpoint",
	}
	reasoningCheckpoint = event.Definition{
		Type: "session.next.reasoning.checkpoint",
	}
	TextEnded = event.Definition{
		Type:    "session.next.text.ended",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	ReasoningStarted = event.Definition{
		Type:    "session.next.reasoning.started",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	ReasoningDelta = event.Definition{
		Type: "session.next.reasoning.delta",
	}
	ReasoningEnded = event.Definition{
		Type:    "session.next.reasoning.ended",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	CompactionStarted = event.Definition{
		Type:    "session.next.compaction.started",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	CompactionEnded = event.Definition{
		Type:    "session.next.compaction.ended",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
	// AgentSwitched records a change of the session's agent in the timeline,
	// mirroring the event of the same name in packages/schema. Durable because
	// the switch is a fact about the conversation — reading back a session
	// should show where plan mode began and ended, not just its effects.
	AgentSwitched = event.Definition{
		Type:    "session.next.agent.switched",
		Durable: &event.DurableDef{Aggregate: "sessionID", Version: 1},
	}
)

// RegisterRunnerProjectors wires the assistant-message projections to the
// runner's durable events.
func RegisterRunnerProjectors(bus *event.Bus) {
	bus.Project(StepStarted, projectStepStarted)
	bus.Project(StepEnded, projectStepEnded)
	bus.Project(StepFailed, projectStepFailed)
	bus.Project(StepDiscarded, projectStepDiscarded)
	bus.Project(ToolCalled, projectToolCalled)
	bus.Project(ToolMetaUpdated, projectToolMetaUpdated)
	bus.Project(ToolSuccess, projectToolSettled)
	bus.Project(ToolFailed, projectToolSettled)
	bus.Project(ToolsPruned, projectToolsPruned)
	bus.Project(TextStarted, projectContentStarted)
	bus.Project(textCheckpoint, projectContentDelta)
	bus.Project(TextEnded, projectContentEnded)
	bus.Project(ReasoningStarted, projectContentStarted)
	bus.Project(reasoningCheckpoint, projectContentDelta)
	bus.Project(ReasoningEnded, projectContentEnded)
	bus.Project(CompactionEnded, projectCompactionEnded)
	bus.Project(AgentSwitched, projectAgentSwitched)
}

// projectAgentSwitched appends the agent-switched marker to the timeline.
// ToLLMMessages skips this type, so it is a record for readers only and never
// reaches the model.
func projectAgentSwitched(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	data := payload.Data
	messageID, _ := data["messageID"].(string)
	sessionID, _ := data["sessionID"].(string)
	agent, _ := data["agent"].(string)
	created := asInt64(data["timestamp"])

	encoded, err := json.Marshal(map[string]any{
		"agent": agent,
		"time":  map[string]any{"created": created},
	})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO session_message (id, session_id, type, seq, data, time_created, time_updated)
		VALUES (?, ?, 'agent-switched', ?, ?, ?, ?)`,
		messageID, sessionID, payload.Durable.Seq, string(encoded), created, created)
	return err
}

func projectStepStarted(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	data := payload.Data
	assistantMessageID, _ := data["assistantMessageID"].(string)
	sessionID, _ := data["sessionID"].(string)
	agent, _ := data["agent"].(string)
	modelRaw, _ := data["model"].(map[string]any)
	created := asInt64(data["timestamp"])

	messageData := map[string]any{
		"agent":   agent,
		"model":   modelRaw,
		"content": []any{},
		"time":    map[string]any{"created": created},
	}
	encoded, err := json.Marshal(messageData)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO session_message (id, session_id, type, seq, data, time_created, time_updated)
		VALUES (?, ?, 'assistant', ?, ?, ?, ?)`,
		assistantMessageID, sessionID, payload.Durable.Seq, string(encoded), time.Now().UnixMilli(), time.Now().UnixMilli())
	return err
}

// projectStepDiscarded removes a retracted step's assistant message. The one
// projector in this package that deletes rather than appends: the step it
// describes is being re-run, and leaving the abandoned attempt behind would
// both show the user a truncated answer next to its replacement and feed the
// model a dangling assistant turn it never finished.
func projectStepDiscarded(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	data := payload.Data
	assistantMessageID, _ := data["assistantMessageID"].(string)
	sessionID, _ := data["sessionID"].(string)
	if assistantMessageID == "" || sessionID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		DELETE FROM session_message WHERE id = ? AND session_id = ? AND type = 'assistant'`,
		assistantMessageID, sessionID)
	return err
}

func projectStepEnded(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	// The session row carries the running totals the stats endpoint reports
	// (and `session.cost`, which the sidebar shows as "spent"). Nothing used
	// to write these columns, so every session reported 0 tokens and $0.00
	// for its whole life.
	if err := accumulateSessionUsage(ctx, tx, payload); err != nil {
		return err
	}
	assistantMessageID, _ := payload.Data["assistantMessageID"].(string)
	return updateAssistant(ctx, tx, assistantMessageID, func(message map[string]any) {
		// Content parts are projected incrementally by the text, reasoning, and
		// tool events; the step settlement only records finish/cost/tokens.
		if finish, ok := payload.Data["finish"]; ok {
			message["finish"] = finish
		}
		if tokens, ok := payload.Data["tokens"]; ok {
			message["tokens"] = tokens
		}
		if cost, ok := payload.Data["cost"]; ok {
			message["cost"] = cost
		}
		setCompleted(message, asInt64(payload.Data["timestamp"]))
	})
}

func projectStepFailed(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	assistantMessageID, _ := payload.Data["assistantMessageID"].(string)
	return updateAssistant(ctx, tx, assistantMessageID, func(message map[string]any) {
		if errValue, ok := payload.Data["error"]; ok {
			message["error"] = errValue
		}
		setCompleted(message, asInt64(payload.Data["timestamp"]))
	})
}

func projectToolCalled(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	assistantMessageID, _ := payload.Data["assistantMessageID"].(string)
	callID, _ := payload.Data["callID"].(string)
	toolName, _ := payload.Data["tool"].(string)
	input, _ := payload.Data["input"].(map[string]any)
	created := asInt64(payload.Data["timestamp"])
	return updateAssistant(ctx, tx, assistantMessageID, func(message map[string]any) {
		content := contentSlice(message)
		content = append(content, map[string]any{
			"type": "tool",
			"id":   callID,
			"name": toolName,
			"state": map[string]any{
				// Running, not pending: the TS processor marks the part
				// running on tool-call (processor.ts's "status: running"
				// case), and the TUI's spinner path keys on exactly that
				// string. failInterruptedTools treats pending|running the
				// same, so the interrupt cleanup is unaffected.
				"status": ToolRunning,
				"input":  input,
			},
			"time": map[string]any{"created": created},
		})
		message["content"] = content
	})
}

// projectToolMetaUpdated merges a running tool's own metadata into its part:
// state.title when the event carries one, and each metadata key into
// state.metadata. Ports the ctx.metadata seam of the TS tool context — the
// task tool publishes { parentSessionID, sessionID, background } the moment
// its child session exists, long before the call settles.
func projectToolMetaUpdated(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	assistantMessageID, _ := payload.Data["assistantMessageID"].(string)
	callID, _ := payload.Data["callID"].(string)
	title, hasTitle := payload.Data["title"].(string)
	metadata, _ := payload.Data["metadata"].(map[string]any)
	if !hasTitle && len(metadata) == 0 {
		return nil
	}
	return updateAssistant(ctx, tx, assistantMessageID, func(message map[string]any) {
		content := contentSlice(message)
		for i := range content {
			part, ok := content[i].(map[string]any)
			if !ok || part["id"] != callID {
				continue
			}
			state, _ := part["state"].(map[string]any)
			if state == nil {
				state = map[string]any{}
			}
			if hasTitle && title != "" {
				state["title"] = title
			}
			if len(metadata) > 0 {
				existing, _ := state["metadata"].(map[string]any)
				if existing == nil {
					existing = map[string]any{}
				}
				for key, value := range metadata {
					existing[key] = value
				}
				state["metadata"] = existing
			}
			part["state"] = state
			content[i] = part
		}
		message["content"] = content
	})
}

// projectToolSettled handles both ToolSuccess and ToolFailed by reading the
// event type to choose the resulting state.
func projectToolSettled(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	assistantMessageID, _ := payload.Data["assistantMessageID"].(string)
	callID, _ := payload.Data["callID"].(string)
	completed := asInt64(payload.Data["timestamp"])
	isSuccess := payload.Type == ToolSuccess.Type
	return updateAssistant(ctx, tx, assistantMessageID, func(message map[string]any) {
		content := contentSlice(message)
		for i := range content {
			part, ok := content[i].(map[string]any)
			if !ok || part["id"] != callID {
				continue
			}
			state, _ := part["state"].(map[string]any)
			if state == nil {
				state = map[string]any{}
			}
			state["completed"] = completed
			if isSuccess {
				state["status"] = ToolCompleted
				if output, ok := payload.Data["output"]; ok {
					state["output"] = output
				}
			} else {
				state["status"] = ToolError
				if errValue, ok := payload.Data["error"].(map[string]any); ok {
					state["error"] = errValue["message"]
				}
			}
			part["state"] = state
			content[i] = part
		}
		message["content"] = content
	})
}

// projectToolsPruned stamps time.pruned on each named tool part. The output
// stays in the row — the interface still shows it — and ToLLMMessages sends a
// placeholder in its place from then on.
func projectToolsPruned(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	pruned := asInt64(payload.Data["timestamp"])
	parts, _ := payload.Data["parts"].([]any)
	byMessage := map[string]map[string]bool{}
	var order []string
	for _, raw := range parts {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		messageID, _ := entry["assistantMessageID"].(string)
		callID, _ := entry["callID"].(string)
		if messageID == "" || callID == "" {
			continue
		}
		if byMessage[messageID] == nil {
			byMessage[messageID] = map[string]bool{}
			order = append(order, messageID)
		}
		byMessage[messageID][callID] = true
	}
	for _, messageID := range order {
		calls := byMessage[messageID]
		err := updateAssistant(ctx, tx, messageID, func(message map[string]any) {
			content := contentSlice(message)
			for i := range content {
				part, ok := content[i].(map[string]any)
				if !ok || part["type"] != "tool" {
					continue
				}
				partID, _ := part["id"].(string)
				if !calls[partID] {
					continue
				}
				partTime, _ := part["time"].(map[string]any)
				if partTime == nil {
					partTime = map[string]any{}
				}
				partTime["pruned"] = pruned
				part["time"] = partTime
				content[i] = part
			}
			message["content"] = content
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func projectCompactionEnded(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	data := payload.Data
	messageID, _ := data["messageID"].(string)
	sessionID, _ := data["sessionID"].(string)
	reason, _ := data["reason"].(string)
	summary, _ := data["text"].(string)
	recent, _ := data["recent"].(string)
	created := asInt64(data["timestamp"])

	messageData := map[string]any{
		"reason":  reason,
		"summary": summary,
		"recent":  recent,
		"time":    map[string]any{"created": created},
	}
	encoded, err := json.Marshal(messageData)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO session_message (id, session_id, type, seq, data, time_created, time_updated)
		VALUES (?, ?, 'compaction', ?, ?, ?, ?)`,
		messageID, sessionID, payload.Durable.Seq, string(encoded), time.Now().UnixMilli(), time.Now().UnixMilli())
	return err
}

func contentSlice(message map[string]any) []any {
	if content, ok := message["content"].([]any); ok {
		return content
	}
	return []any{}
}

// contentMeta derives the content part type and ID field from the event type,
// shared by the text and reasoning projections.
func contentMeta(eventType string) (partType, idField string) {
	switch eventType {
	case TextStarted.Type, TextDelta.Type, textCheckpoint.Type, TextEnded.Type:
		return "text", "textID"
	default:
		return "reasoning", "reasoningID"
	}
}

func projectContentStarted(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	partType, idField := contentMeta(payload.Type)
	assistantMessageID, _ := payload.Data["assistantMessageID"].(string)
	partID, _ := payload.Data[idField].(string)
	created := asInt64(payload.Data["timestamp"])
	return updateAssistant(ctx, tx, assistantMessageID, func(message map[string]any) {
		content := contentSlice(message)
		content = append(content, map[string]any{
			"type": partType,
			"id":   partID,
			"text": "",
			// "created" here (not TS's "start") matches the ContentTime
			// field this port already had lying around unused; see
			// AssistantContent.Time in message.go.
			"time": map[string]any{"created": created},
		})
		message["content"] = content
	})
}

func projectContentDelta(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	_, idField := contentMeta(payload.Type)
	assistantMessageID, _ := payload.Data["assistantMessageID"].(string)
	partID, _ := payload.Data[idField].(string)
	delta, _ := payload.Data["delta"].(string)
	return updateAssistant(ctx, tx, assistantMessageID, func(message map[string]any) {
		content := contentSlice(message)
		for i := range content {
			part, ok := content[i].(map[string]any)
			if !ok || part["id"] != partID {
				continue
			}
			text, _ := part["text"].(string)
			part["text"] = text + delta
			content[i] = part
		}
		message["content"] = content
	})
}

func projectContentEnded(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	_, idField := contentMeta(payload.Type)
	assistantMessageID, _ := payload.Data["assistantMessageID"].(string)
	partID, _ := payload.Data[idField].(string)
	fullText, _ := payload.Data["text"].(string)
	completed := asInt64(payload.Data["timestamp"])
	return updateAssistant(ctx, tx, assistantMessageID, func(message map[string]any) {
		content := contentSlice(message)
		for i := range content {
			part, ok := content[i].(map[string]any)
			if !ok || part["id"] != partID {
				continue
			}
			part["text"] = fullText
			// What a provider needs to accept its own reasoning back: see
			// AssistantContent.Signature.
			if signature, _ := payload.Data["signature"].(string); signature != "" {
				part["signature"] = signature
			}
			if redacted, _ := payload.Data["redacted"].(string); redacted != "" {
				part["redacted"] = redacted
			}
			partTime, _ := part["time"].(map[string]any)
			if partTime == nil {
				partTime = map[string]any{}
			}
			partTime["completed"] = completed
			part["time"] = partTime
			content[i] = part
		}
		message["content"] = content
	})
}

func setCompleted(message map[string]any, completed int64) {
	timeMap, _ := message["time"].(map[string]any)
	if timeMap == nil {
		timeMap = map[string]any{}
	}
	timeMap["completed"] = completed
	message["time"] = timeMap
}

// updateAssistant loads the assistant message row, applies mutate to its data
// JSON, and writes it back inside the transaction.
func updateAssistant(ctx context.Context, tx *sql.Tx, assistantMessageID string, mutate func(map[string]any)) error {
	var dataText string
	err := tx.QueryRowContext(ctx,
		`SELECT data FROM session_message WHERE id = ?`, assistantMessageID).Scan(&dataText)
	if err != nil {
		return fmt.Errorf("%w: assistant message %s not found", ErrLifecycleConflict, assistantMessageID)
	}
	var message map[string]any
	if err := json.Unmarshal([]byte(dataText), &message); err != nil {
		return err
	}
	mutate(message)
	encoded, err := json.Marshal(message)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE session_message SET data = ?, time_updated = ? WHERE id = ?`,
		string(encoded), time.Now().UnixMilli(), assistantMessageID)
	return err
}

// accumulateSessionUsage adds one settled step's tokens and cost to the
// session's running totals, inside the same transaction that commits the step.
func accumulateSessionUsage(ctx context.Context, tx *sql.Tx, payload event.Payload) error {
	sessionID, _ := payload.Data["sessionID"].(string)
	if sessionID == "" {
		return nil
	}
	tokens, _ := payload.Data["tokens"].(map[string]any)
	cache, _ := tokens["cache"].(map[string]any)
	cost, _ := payload.Data["cost"].(float64)

	_, err := tx.ExecContext(ctx, `
		UPDATE session SET
			cost = cost + ?,
			tokens_input = tokens_input + ?,
			tokens_output = tokens_output + ?,
			tokens_reasoning = tokens_reasoning + ?,
			tokens_cache_read = tokens_cache_read + ?,
			tokens_cache_write = tokens_cache_write + ?
		WHERE id = ?`,
		cost,
		asInt64(tokens["input"]), asInt64(tokens["output"]), asInt64(tokens["reasoning"]),
		asInt64(cache["read"]), asInt64(cache["write"]),
		sessionID)
	return err
}
