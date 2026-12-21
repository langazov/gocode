package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/langazov/gocode-go/internal/db"
	"github.com/langazov/gocode-go/internal/event"
	"github.com/langazov/gocode-go/internal/id"
	"github.com/langazov/gocode-go/internal/llm"
)

// errContextOverflow signals that a provider turn failed because the context
// exceeded the model window before producing any assistant content.
var errContextOverflow = errors.New("session: context overflow")

// contextOverflowError carries the provider's own overflow error up to the
// compaction wrapper, which either recovers or settles the step with it. It
// matches errContextOverflow under errors.Is.
type contextOverflowError struct{ cause error }

func (e *contextOverflowError) Error() string        { return e.cause.Error() }
func (e *contextOverflowError) Unwrap() error        { return e.cause }
func (e *contextOverflowError) Is(target error) bool { return target == errContextOverflow }

// overflowMarkers are substrings that indicate a provider rejected a request
// for exceeding its context window.
var overflowMarkers = []string{
	"context length",
	"context_length",
	"maximum context",
	"max context",
	// Not a bare "too long": that also matches "the request took too long",
	// and a timeout answered with a compaction summarizes a conversation that
	// had nothing wrong with it.
	"is too long",
	"input too long",
	"context window",
	"exceeds the limit of",
	"request entity too large",
	"too many tokens",
	"token limit",
	"request too large",
	"content too large",
	"prompt is too long",
	"reduce the length",
	"reduce your prompt",
	"input is too long",
	"exceeds the model",
}

// isContextOverflow reports whether an error indicates the request exceeded
// the model's context window.
func isContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, marker := range overflowMarkers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

const (
	defaultCompactionBuffer = 20_000
	defaultKeepTokens       = 8_000
	toolOutputMaxChars      = 2_000
	// recentToolOutputMaxChars is the cut for tool results in the part kept
	// verbatim. Those are the results the model is still working from — the
	// file it was editing, the test run it was fixing — so they keep more
	// than the ones only being summarized.
	recentToolOutputMaxChars = 6_000
	summaryOutputTokens      = 4_096
	// summaryInputReserve is the room a summary request leaves under the
	// model's window for the template, the prior summary, the reply, and the
	// error of a chars-over-four estimate.
	summaryInputReserve = 24_000
)

// SummaryTemplate mirrors the TypeScript compaction summary template.
const SummaryTemplate = `Output exactly the Markdown structure shown inside <template> and keep the section order unchanged. Do not include the <template> tags in your response.
<template>
## Objective
- [one or two brief sentences describing what the user is trying to accomplish]

## Important Details
- [constraints/preferences, decisions and why, important facts/assumptions, exact context needed to continue, or "(none)"]

## Work State
### Completed
- [finished work, verified facts, or changes made; otherwise "(none)"]

### Active
- [current work, partial changes, or investigation state; otherwise "(none)"]

### Blocked
- [blockers, failing commands, or unknowns; otherwise "(none)"]

## Next Move
1. [immediate concrete action, or "(none)"]
2. [next action if known, or "(none)"]

## Relevant Files
- [file or directory path: why it matters, or "(none)"]
</template>

Rules:
- Keep every section, even when empty.
- Use terse bullets, not prose paragraphs.
- Preserve exact file paths, symbols, commands, error strings, URLs, and identifiers when known.
- Do not mention the summary process or that context was compacted.`

type CompactionSettings struct {
	Auto       bool
	Buffer     int
	KeepTokens int
}

func DefaultCompactionSettings() CompactionSettings {
	return CompactionSettings{Auto: true, Buffer: defaultCompactionBuffer, KeepTokens: defaultKeepTokens}
}

// Compactor summarizes older history when a session approaches its context
// limit, porting the core of packages/core/src/session/compaction.ts.
type Compactor struct {
	Bus      *event.Bus
	Provider llm.StreamClient
	Settings CompactionSettings

	// ContextLimit resolves a model's context window, so the summary request
	// itself can be kept inside it. nil, or zero for an unknown model, falls
	// back to defaultSummaryContext.
	ContextLimit func(model ModelRef) int

	// State, when set, returns standing session state to carry across a
	// compaction verbatim — today the todo list. The summary is prose written
	// by a model under a length limit; a list of exactly what is done and
	// what is not is the one thing it must not paraphrase.
	State func(ctx context.Context, sessionID string) string

	// failed records when a session's summary last failed, for coolingDown.
	failedMu sync.Mutex
	failed   map[string]time.Time
}

// compactionRetryDelay is how long proactive compaction leaves a session
// alone after its summary failed.
const compactionRetryDelay = 2 * time.Minute

// coolingDown reports whether sessionID's last summary failed recently.
func (c *Compactor) coolingDown(sessionID string) bool {
	c.failedMu.Lock()
	defer c.failedMu.Unlock()
	at, ok := c.failed[sessionID]
	if !ok {
		return false
	}
	if time.Since(at) < compactionRetryDelay {
		return true
	}
	delete(c.failed, sessionID)
	return false
}

func (c *Compactor) noteOutcome(sessionID string, failed bool) {
	c.failedMu.Lock()
	defer c.failedMu.Unlock()
	if !failed {
		delete(c.failed, sessionID)
		return
	}
	if c.failed == nil {
		c.failed = map[string]time.Time{}
	}
	c.failed[sessionID] = time.Now()
}

// NeedsCompaction reports whether the projected history is close enough to the
// context limit to warrant compaction.
func (c *Compactor) NeedsCompaction(history []StoredMessage, contextLimit, requestTokens int) bool {
	if !c.Settings.Auto {
		return false
	}
	if contextLimit <= 0 {
		return false
	}
	return requestTokens > contextLimit-c.Settings.Buffer
}

// Compact summarizes the older history and projects a compaction message. It
// returns false when there is nothing to compact.
func (c *Compactor) Compact(ctx context.Context, sessionID string, history []StoredMessage, model ModelRef) (bool, error) {
	head, recent, ok := selectHistory(history, c.Settings.KeepTokens)
	if !ok {
		return false, nil
	}
	previousSummary, previousRecent := latestCompaction(history)
	// Nothing has aged out of the recent window since the last compaction,
	// so there is nothing new to fold in. Proceeding anyway — as this did
	// whenever a prior summary existed — spends a model call to re-summarize
	// the summary, and on a small context window, where summary plus recent
	// tail plus tool schemas already sit over the threshold, it did so on
	// every single step.
	if head == "" {
		return false, nil
	}
	// The previous compaction kept its newest messages verbatim in `recent`
	// instead of summarizing them. Those messages sit before that compaction
	// in the stored history, so they are not in `history` here; unless their
	// text is carried into this summary they silently leave the context.
	if previousRecent != "" {
		head = previousRecent + "\n\n" + head
	}
	// The summary is itself a request to the same model, and it is made
	// exactly when the conversation no longer fits. Sent whole, the text to
	// summarize overflowed too — the reactive path's one recovery attempt
	// failed with the error it was recovering from. The oldest part goes: a
	// prior summary already covers it, or it is furthest from the work.
	head = boundSummaryInput(head, c.summaryInputBudget(model))
	if c.State != nil {
		if state := strings.TrimSpace(c.State(ctx, sessionID)); state != "" {
			recent = state + "\n\n" + recent
		}
	}
	prompt := buildCompactionPrompt(previousSummary, head)
	// Only the summary stream observes cancellation, so an interrupt stops a
	// long summary; the events around it commit either way.
	publishCtx := context.WithoutCancel(ctx)

	messageID, err := id.Ascending(id.KindMessage)
	if err != nil {
		return false, err
	}
	if _, err := c.Bus.Publish(publishCtx, CompactionStarted, map[string]any{
		"sessionID": sessionID,
		"timestamp": nowMillis(),
		"messageID": messageID,
		"reason":    "auto",
	}, event.PublishOptions{}); err != nil {
		return false, err
	}

	var summary strings.Builder
	var failed bool
	streamErr := c.Provider.Stream(ctx, llm.Request{
		ProviderID: model.ProviderID,
		ModelID:    model.ID,
		MaxTokens:  summaryOutputTokens,
		Messages:   []llm.Message{llm.UserText("", prompt)},
	}, func(streamEvent llm.StreamEvent) {
		switch streamEvent.Type {
		case llm.EventTextDelta:
			summary.WriteString(streamEvent.Text)
		case llm.EventProviderError:
			failed = true
		}
	})
	if streamErr != nil {
		failed = true
	}
	text := strings.TrimSpace(summary.String())
	if failed || text == "" {
		// An interrupt is the user stopping the turn, not the provider
		// failing to summarize; it earns no cooldown.
		if ctx.Err() == nil {
			c.noteOutcome(sessionID, true)
		}
		return false, nil
	}
	c.noteOutcome(sessionID, false)

	if _, err := c.Bus.Publish(publishCtx, CompactionEnded, map[string]any{
		"sessionID": sessionID,
		"timestamp": nowMillis(),
		"messageID": messageID,
		"reason":    "auto",
		"text":      text,
		"recent":    recent,
	}, event.PublishOptions{}); err != nil {
		return false, err
	}
	return true, nil
}

// defaultSummaryContext is the window assumed for a model nothing describes.
const defaultSummaryContext = 128_000

// summaryInputBudget is how many characters of conversation one summary
// request may carry. Three characters per token rather than four: the text is
// mostly code and tool output, which tokenizes denser than prose, and being
// wrong in this direction costs a little history instead of the request.
func (c *Compactor) summaryInputBudget(model ModelRef) int {
	limit := 0
	if c.ContextLimit != nil {
		limit = c.ContextLimit(model)
	}
	if limit <= 0 {
		limit = defaultSummaryContext
	}
	tokens := limit - summaryInputReserve
	if tokens < limit/2 {
		tokens = limit / 2
	}
	return tokens * 3
}

// boundSummaryInput keeps the newest maxChars of the text to summarize,
// cutting at a message boundary where there is one.
func boundSummaryInput(head string, maxChars int) string {
	if maxChars <= 0 || len(head) <= maxChars {
		return head
	}
	tail := head[len(head)-maxChars:]
	if cut := strings.Index(tail, "\n\n["); cut >= 0 {
		tail = tail[cut+2:]
	} else {
		tail = strings.ToValidUTF8(tail, "")
	}
	return "[The earliest part of this conversation was omitted: it was too long to include.]\n\n" + tail
}

// latestCompaction returns the summary of the most recent compaction message.
func latestCompaction(history []StoredMessage) (string, string) {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Type != "compaction" {
			continue
		}
		var data struct {
			Summary string `json:"summary"`
			Recent  string `json:"recent"`
		}
		if err := json.Unmarshal(history[i].Data, &data); err != nil {
			return "", ""
		}
		return data.Summary, data.Recent
	}
	return "", ""
}

// selectHistory splits serializable history into an older head (to summarize)
// and a recent tail (to keep verbatim), keeping roughly keepTokens of recent
// context.
func selectHistory(history []StoredMessage, keepTokens int) (string, string, bool) {
	var parts []string
	for _, message := range history {
		if message.Type == "compaction" {
			continue
		}
		if text := serializeMessage(message); text != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		return "", "", false
	}
	total := 0
	split := len(parts)
	for index := len(parts) - 1; index >= 0; index-- {
		next := total + estimateTokens(parts[index])
		if next > keepTokens {
			break
		}
		total = next
		split = index
	}
	// The kept tail is re-serialized with the roomier tool-output cut. The
	// split above was sized on the tighter one, so the tail can come out
	// somewhat over keepTokens; it is bounded by the same number of messages.
	var recent []string
	kept := 0
	for i := len(history) - 1; i >= 0 && kept < len(parts)-split; i-- {
		if history[i].Type == "compaction" || serializeMessage(history[i]) == "" {
			continue
		}
		recent = append(recent, serializeMessageWith(history[i], recentToolOutputMaxChars))
		kept++
	}
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	return strings.Join(parts[:split], "\n\n"), strings.Join(recent, "\n\n"), true
}

func buildCompactionPrompt(previousSummary, head string) string {
	conversation := fmt.Sprintf("Here is the conversation so far:\n\n<conversation>\n%s\n</conversation>", head)
	if previousSummary == "" {
		return strings.Join([]string{
			conversation,
			"Create a new anchored summary from the conversation history in the <conversation> tags above so another coding agent can continue the work.",
			SummaryTemplate,
		}, "\n\n")
	}
	return strings.Join([]string{
		conversation,
		fmt.Sprintf("Here is the summary of the conversation before the <conversation> above:\n\n<prior-summary>\n%s\n</prior-summary>", previousSummary),
		"Construct a new summary that combines the prior summary and the conversation. Carry forward objectives, constraints, decisions, and work state; the conversation wins where they conflict.",
		SummaryTemplate,
	}, "\n\n")
}

func serializeMessage(message StoredMessage) string {
	return serializeMessageWith(message, toolOutputMaxChars)
}

// serializeMessageWith renders one message as transcript text, cutting tool
// and shell output at outputMax characters.
func serializeMessageWith(message StoredMessage, outputMax int) string {
	var data map[string]any
	if err := json.Unmarshal(message.Data, &data); err != nil {
		return ""
	}
	switch message.Type {
	case "user":
		text, _ := data["text"].(string)
		if text == "" {
			return ""
		}
		return "[User]: " + text
	case "system":
		text, _ := data["text"].(string)
		if text == "" {
			return ""
		}
		return "[System update]: " + text
	case "synthetic":
		text, _ := data["text"].(string)
		if text == "" {
			return ""
		}
		return "[Synthetic context]: " + text
	case "shell":
		command, _ := data["command"].(string)
		output, _ := data["output"].(string)
		return fmt.Sprintf("[Shell]: %s\n%s", command, truncateToolOutput(output, outputMax))
	case "assistant":
		return serializeAssistant(data, outputMax)
	}
	return ""
}

func serializeAssistant(data map[string]any, outputMax int) string {
	content, ok := data["content"].([]any)
	if !ok {
		return ""
	}
	var lines []string
	for _, rawPart := range content {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		partType, _ := part["type"].(string)
		switch partType {
		case "text":
			text, _ := part["text"].(string)
			if text != "" {
				lines = append(lines, "[Assistant]: "+text)
			}
		case "reasoning":
			text, _ := part["text"].(string)
			if text != "" {
				lines = append(lines, "[Assistant reasoning]: "+text)
			}
		case "tool":
			name, _ := part["name"].(string)
			state, _ := part["state"].(map[string]any)
			input := ""
			if state != nil {
				if inputString, ok := state["input"].(string); ok {
					input = inputString
				} else if encoded, err := json.Marshal(state["input"]); err == nil {
					input = string(encoded)
				}
			}
			lines = append(lines, fmt.Sprintf("[Assistant tool call]: %s(%s)", name, input))
			if state != nil {
				status, _ := state["status"].(string)
				if status == ToolCompleted {
					output, _ := state["output"].(string)
					if partTime, _ := part["time"].(map[string]any); partTime != nil && asInt64(partTime["pruned"]) > 0 {
						output = PrunedToolOutput
					}
					lines = append(lines, "[Tool result]: "+truncateToolOutput(output, outputMax))
				}
				if status == ToolError {
					errText, _ := state["error"].(string)
					lines = append(lines, "[Tool error]: "+errText)
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

func truncateToolOutput(value string, max int) string {
	if len(value) <= max {
		return value
	}
	return strings.ToValidUTF8(value[:max], "") + "\n[truncated]"
}

// TodoState returns a Compactor.State source that renders the session's todo
// list, or nothing when it has none.
func TodoState(database *db.DB) func(ctx context.Context, sessionID string) string {
	return func(ctx context.Context, sessionID string) string {
		rows, err := database.Query(context.WithoutCancel(ctx),
			`SELECT content, status FROM todo WHERE session_id = ? ORDER BY position ASC`, sessionID)
		if err != nil {
			return ""
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var content, status string
			if err := rows.Scan(&content, &status); err != nil {
				return ""
			}
			lines = append(lines, fmt.Sprintf("- [%s] %s", status, content))
		}
		if len(lines) == 0 {
			return ""
		}
		return "[Todo list at this point]:\n" + strings.Join(lines, "\n")
	}
}
