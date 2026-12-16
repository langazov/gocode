package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/langazov/gocode-go/internal/event"
	"github.com/langazov/gocode-go/internal/llm"
	"github.com/langazov/gocode-go/internal/tool"
)

// deltaRecorder collects the live delta events a run publishes.
type deltaRecorder struct {
	mu        sync.Mutex
	text      strings.Builder
	reasoning strings.Builder
	events    int
	order     []string
}

func (d *deltaRecorder) listen(payload event.Payload) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delta, _ := payload.Data["delta"].(string)
	switch payload.Type {
	case TextDelta.Type:
		d.text.WriteString(delta)
		d.events++
	case ReasoningDelta.Type:
		d.reasoning.WriteString(delta)
		d.events++
	}
	d.order = append(d.order, payload.Type)
}

func storedAssistant(t *testing.T, runner *Runner) AssistantMessage {
	t.Helper()
	messages, err := runner.Messages.List(context.Background(), "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Type != "assistant" {
			continue
		}
		var assistant AssistantMessage
		if err := json.Unmarshal(messages[i].Data, &assistant); err != nil {
			t.Fatal(err)
		}
		return assistant
	}
	t.Fatal("no assistant message stored")
	return AssistantMessage{}
}

func partText(assistant AssistantMessage, partType string) string {
	for _, part := range assistant.Content {
		if part.Type == partType {
			return part.Text
		}
	}
	return ""
}

// A response arrives as thousands of deltas. They must reach listeners and the
// stored message complete and in order, but not one event — and one write
// transaction rewriting the whole message — apiece.
func TestStreamedDeltasAreCoalescedWithoutLoss(t *testing.T) {
	const count = 3000
	var events []llm.StreamEvent
	var wantText, wantReasoning strings.Builder
	for i := 0; i < count; i++ {
		events = append(events, llm.StreamEvent{Type: llm.EventReasoningDelta, Text: "r "})
		wantReasoning.WriteString("r ")
	}
	for i := 0; i < count; i++ {
		events = append(events, llm.StreamEvent{Type: llm.EventTextDelta, Text: "word "})
		wantText.WriteString("word ")
	}
	events = append(events, llm.StreamEvent{Type: llm.EventFinish, Finish: "end_turn", Usage: llm.Usage{Input: 1, Output: 1}})

	runner, bus := newRunnerFixture(t, &fakeProvider{turns: [][]llm.StreamEvent{events}}, tool.NewRegistry())
	recorder := &deltaRecorder{}
	bus.Listen(recorder.listen)
	admitPrompt(t, bus, runner, "hi")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}

	if got := recorder.text.String(); got != wantText.String() {
		t.Fatalf("live text deltas lost or reordered content: %d bytes, want %d", len(got), wantText.Len())
	}
	if got := recorder.reasoning.String(); got != wantReasoning.String() {
		t.Fatalf("live reasoning deltas lost or reordered content: %d bytes, want %d", len(got), wantReasoning.Len())
	}
	if recorder.events >= count {
		t.Fatalf("%d delta events for %d provider deltas: nothing was coalesced", recorder.events, 2*count)
	}
	assistant := storedAssistant(t, runner)
	if got := partText(assistant, "text"); got != wantText.String() {
		t.Fatalf("stored text is %d bytes, want %d", len(got), wantText.Len())
	}
	if got := partText(assistant, "reasoning"); got != wantReasoning.String() {
		t.Fatalf("stored reasoning is %d bytes, want %d", len(got), wantReasoning.Len())
	}
}

// A step that fails publishes no ended event, so the batched tail of its text
// has nothing else to carry it into the stored message.
func TestFailedStepKeepsItsBatchedText(t *testing.T) {
	events := []llm.StreamEvent{
		{Type: llm.EventTextDelta, Text: "one "},
		{Type: llm.EventTextDelta, Text: "two "},
		{Type: llm.EventTextDelta, Text: "three"},
		{Type: llm.EventProviderError, Error: errors.New("upstream exploded")},
	}
	runner, bus := newRunnerFixture(t, &fakeProvider{turns: [][]llm.StreamEvent{events}}, tool.NewRegistry())
	recorder := &deltaRecorder{}
	bus.Listen(recorder.listen)
	admitPrompt(t, bus, runner, "hi")
	_ = runner.Run(context.Background(), RunInput{SessionID: "ses_1"})

	if got := recorder.text.String(); got != "one two three" {
		t.Fatalf("live deltas = %q", got)
	}
	if got := partText(storedAssistant(t, runner), "text"); got != "one two three" {
		t.Fatalf("stored text of the failed step = %q, want the whole partial answer", got)
	}
}

// Text written before a tool call has to be published before the call: a
// client rendering the stream in order would otherwise put the end of the
// sentence after the tool it introduces.
func TestBatchedTextIsPublishedBeforeTheToolCall(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(&fakeTool{name: "probe", output: "ok"})
	turns := [][]llm.StreamEvent{
		{
			{Type: llm.EventTextDelta, Text: "Let me "},
			{Type: llm.EventTextDelta, Text: "check."},
			{Type: llm.EventToolCall, ToolCall: &llm.ToolCall{ID: "call_1", Name: "probe", Input: map[string]any{}}},
			{Type: llm.EventFinish, Finish: "tool_use"},
		},
		{
			{Type: llm.EventTextDelta, Text: "done"},
			{Type: llm.EventFinish, Finish: "end_turn"},
		},
	}
	runner, bus := newRunnerFixture(t, &fakeProvider{turns: turns}, registry)
	recorder := &deltaRecorder{}
	bus.Listen(recorder.listen)
	admitPrompt(t, bus, runner, "hi")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}

	called, lastDeltaBeforeCall := -1, -1
	for i, typ := range recorder.order {
		if typ == ToolCalled.Type {
			called = i
			break
		}
		if typ == TextDelta.Type {
			lastDeltaBeforeCall = i
		}
	}
	if called < 0 || lastDeltaBeforeCall < 0 {
		t.Fatalf("missing events in %v", recorder.order)
	}
	// Everything the model said before the call is in the deltas that
	// precede it; the next text delta belongs to the second step.
	deltasAfterCall := 0
	for _, typ := range recorder.order[called:] {
		if typ == StepEnded.Type {
			break
		}
		if typ == TextDelta.Type {
			deltasAfterCall++
		}
	}
	if deltasAfterCall != 0 {
		t.Fatalf("%d text delta(s) of the first step were published after its tool call: %v", deltasAfterCall, recorder.order)
	}
}
