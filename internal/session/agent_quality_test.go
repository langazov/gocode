package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/langazov/gocode-go/internal/llm"
	"github.com/langazov/gocode-go/internal/permission"
	"github.com/langazov/gocode-go/internal/tool"
)

// scriptedTool returns a preset output and error, and counts its calls.
type scriptedTool struct {
	name   string
	output string
	err    error
	mu     sync.Mutex
	calls  int
}

func (t *scriptedTool) Name() string                { return t.name }
func (t *scriptedTool) Description() string         { return "scripted tool" }
func (t *scriptedTool) InputSchema() map[string]any { return map[string]any{"type": "object"} }
func (t *scriptedTool) Execute(context.Context, map[string]any) (string, error) {
	t.mu.Lock()
	t.calls++
	t.mu.Unlock()
	return t.output, t.err
}

// askLogGate allows everything, remembers what was asked, and reports a
// fixed set of actions as disabled.
type askLogGate struct {
	mu       sync.Mutex
	asked    []string
	disabled map[string]bool
}

func (g *askLogGate) Assert(_ context.Context, input ToolPermissionInput) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = append(g.asked, input.Action)
	return nil
}

func (g *askLogGate) Disabled(_, _ string, _ []string) map[string]bool { return g.disabled }

func toolCallTurn(callID, name string, input map[string]any) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.EventToolCall, ToolCall: &llm.ToolCall{ID: callID, Name: name, Input: input}},
		{Type: llm.EventFinish, Finish: "tool_use", Usage: llm.Usage{Input: 10, Output: 5}},
	}
}

func textTurnWith(text, finish string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.EventTextDelta, Text: text},
		{Type: llm.EventFinish, Finish: finish, Usage: llm.Usage{Input: 10, Output: 5}},
	}
}

// lastToolResult returns the newest tool result in a request.
func lastToolResult(t *testing.T, request llm.Request) llm.ContentPart {
	t.Helper()
	for i := len(request.Messages) - 1; i >= 0; i-- {
		for _, part := range request.Messages[i].Content {
			if part.Type == llm.PartToolResult {
				return part
			}
		}
	}
	t.Fatal("request carries no tool result")
	return llm.ContentPart{}
}

// A failing command's output is the reason it was run. It used to be dropped:
// the model was told the exit code and nothing else.
func TestFailedToolOutputReachesTheModel(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(&scriptedTool{
		name:   "bash",
		output: "--- FAIL: TestParse (0.00s)\n    parse_test.go:12: got 3, want 4",
		err:    errors.New("bash: command exited with code 1"),
	})
	provider := &fakeProvider{turns: [][]llm.StreamEvent{
		toolCallTurn("call_1", "bash", map[string]any{"command": "go test ./..."}),
		textTurnWith("I see the failure.", "end_turn"),
	}}
	runner, bus := newRunnerFixture(t, provider, registry)
	admitPrompt(t, bus, runner, "run the tests")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	result := lastToolResult(t, provider.requests[1])
	if !result.IsError {
		t.Error("a failed command must still be reported as an error")
	}
	for _, want := range []string{"parse_test.go:12: got 3, want 4", "exited with code 1"} {
		if !strings.Contains(result.Result, want) {
			t.Errorf("tool result is missing %q:\n%s", want, result.Result)
		}
	}
}

func TestOversizedToolOutputIsCutAndSaved(t *testing.T) {
	var full strings.Builder
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&full, "line %d of a very long build log\n", i)
	}
	registry := tool.NewRegistry()
	registry.Register(&scriptedTool{name: "bash", output: full.String()})
	provider := &fakeProvider{turns: [][]llm.StreamEvent{
		toolCallTurn("call_big", "bash", map[string]any{"command": "make"}),
		textTurnWith("done", "end_turn"),
	}}
	runner, bus := newRunnerFixture(t, provider, registry)
	runner.ToolOutputDir = t.TempDir()
	admitPrompt(t, bus, runner, "build it")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	result := lastToolResult(t, provider.requests[1]).Result
	if len(result) > maxToolOutputBytes+1024 {
		t.Fatalf("the model was sent %d bytes; the cap is %d", len(result), maxToolOutputBytes)
	}
	if !strings.HasPrefix(result, "line 0 of a very long build log\n") {
		t.Error("the head of the output must be kept")
	}
	saved := filepath.Join(runner.ToolOutputDir, "call_big.txt")
	if !strings.Contains(result, saved) {
		t.Errorf("the result must say where the full output is:\n%s", result[len(result)-400:])
	}
	data, err := os.ReadFile(saved)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != full.String() {
		t.Error("the saved file is not the complete output")
	}
}

func TestHeadOfOutput(t *testing.T) {
	if got, cut := headOfOutput("a\nb\n", 10, 100); cut || got != "a\nb\n" {
		t.Errorf("small output changed: %q cut=%v", got, cut)
	}
	if got, cut := headOfOutput("a\nb\nc\nd\n", 2, 100); !cut || got != "a\nb" {
		t.Errorf("line limit: %q cut=%v", got, cut)
	}
	// One line longer than the whole budget is cut inside, on a rune boundary.
	long := strings.Repeat("é", 100)
	got, cut := headOfOutput(long, 10, 51)
	if !cut || len(got) != 50 || !strings.HasPrefix(long, got) {
		t.Errorf("byte limit: %d bytes cut=%v", len(got), cut)
	}
}

// A step cut off by the output limit used to end the turn with half an answer.
func TestTruncatedStepIsContinued(t *testing.T) {
	provider := &fakeProvider{turns: [][]llm.StreamEvent{
		textTurnWith("The first half of the answer", "max_tokens"),
		textTurnWith(" and the second half.", "end_turn"),
	}}
	runner, bus := newRunnerFixture(t, provider, nil)
	admitPrompt(t, bus, runner, "explain at length")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	if provider.callCount() != 2 {
		t.Fatalf("expected the turn to continue, got %d provider calls", provider.callCount())
	}
	messages := provider.requests[1].Messages
	last := messages[len(messages)-1]
	if last.Role != llm.RoleUser || last.Content[0].Text != TruncationContinuePrompt {
		t.Errorf("the continuation must end with the nudge, got %+v", last)
	}
}

func TestTruncationContinuesAreBounded(t *testing.T) {
	var turns [][]llm.StreamEvent
	for i := 0; i < 10; i++ {
		turns = append(turns, textTurnWith("more", "length"))
	}
	provider := &fakeProvider{turns: turns}
	runner, bus := newRunnerFixture(t, provider, nil)
	admitPrompt(t, bus, runner, "write forever")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	if want := 1 + maxTruncationContinues; provider.callCount() != want {
		t.Fatalf("got %d provider calls, want %d", provider.callCount(), want)
	}
}

// The third identical call in a row stops to ask before it runs.
func TestRepeatedIdenticalCallAsksDoomLoop(t *testing.T) {
	scripted := &scriptedTool{name: "probe", output: "same answer"}
	registry := tool.NewRegistry()
	registry.Register(scripted)
	input := map[string]any{"target": "x"}
	provider := &fakeProvider{turns: [][]llm.StreamEvent{
		toolCallTurn("call_1", "probe", input),
		toolCallTurn("call_2", "probe", input),
		toolCallTurn("call_3", "probe", input),
		textTurnWith("giving up", "end_turn"),
	}}
	runner, bus := newRunnerFixture(t, provider, registry)
	gate := &askLogGate{}
	runner.Permissions = gate
	admitPrompt(t, bus, runner, "probe it")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"probe", "probe", permission.DoomLoopAction, "probe"}
	if strings.Join(gate.asked, ",") != strings.Join(want, ",") {
		t.Fatalf("asks = %v, want %v", gate.asked, want)
	}
}

func TestDifferentInputsAreNotADoomLoop(t *testing.T) {
	recent := []string{toolCallSignature("read", map[string]any{"path": "a"}), toolCallSignature("read", map[string]any{"path": "b"})}
	if repeatsRecentCalls(recent, toolCallSignature("read", map[string]any{"path": "b"})) {
		t.Error("two identical calls are not yet a loop")
	}
	// Key order must not matter.
	a := toolCallSignature("t", map[string]any{"x": 1, "y": 2})
	b := toolCallSignature("t", map[string]any{"y": 2, "x": 1})
	if a != b || !repeatsRecentCalls([]string{a, a}, b) {
		t.Error("equal inputs must compare equal")
	}
}

// A tool the agent's rules deny outright is not advertised at all.
func TestDeniedToolsAreNotAdvertised(t *testing.T) {
	registry := tool.NewRegistry()
	for _, name := range []string{"read", "edit", "write", "apply_patch"} {
		registry.Register(&scriptedTool{name: name})
	}
	provider := &fakeProvider{turns: [][]llm.StreamEvent{textTurnWith("ok", "end_turn")}}
	runner, bus := newRunnerFixture(t, provider, registry)
	// edit, write and apply_patch share the "edit" action.
	runner.Permissions = &askLogGate{disabled: map[string]bool{"edit": true}}
	admitPrompt(t, bus, runner, "look around")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, definition := range provider.requests[0].Tools {
		names = append(names, definition.Name)
	}
	if strings.Join(names, ",") != "read" {
		t.Fatalf("advertised %v, want only read", names)
	}
}

func TestSystemPromptDescribesTheEnvironment(t *testing.T) {
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "AGENTS.md"), []byte("Always run make check before finishing."), 0o644); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(workdir, "docs", "style.md")
	if err := os.MkdirAll(filepath.Dir(extra), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extra, []byte("Tabs, not spaces."), 0o644); err != nil {
		t.Fatal(err)
	}
	provider := &fakeProvider{turns: [][]llm.StreamEvent{textTurnWith("ok", "end_turn")}}
	runner, bus := newRunnerFixture(t, provider, nil)
	runner.System = ""
	runner.Prompt = &PromptContext{
		Workdir:         workdir,
		Instructions:    []string{"docs/*.md", "https://example.com/remote.md"},
		MCPInstructions: func() map[string]string { return map[string]string{"tracker": "Use issue keys."} },
	}
	if _, err := runner.DB.Exec(context.Background(), `UPDATE session SET directory = ? WHERE id = 'ses_1'`, workdir); err != nil {
		t.Fatal(err)
	}
	admitPrompt(t, bus, runner, "hello")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	system := provider.requests[0].System
	if len(system) == 0 || !strings.HasPrefix(system[0], "You are gocode") {
		t.Fatalf("an agent with no prompt of its own gets the base prompt, got %q", system)
	}
	joined := strings.Join(system, "\n---\n")
	for _, want := range []string{
		"Working directory: " + workdir,
		"Is directory a git repo: no",
		"Always run make check before finishing.",
		"Instructions from: " + filepath.Join(workdir, "AGENTS.md"),
		"Tabs, not spaces.",
		"## tracker\nUse issue keys.",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("system prompt is missing %q", want)
		}
	}

	// An agent's own prompt replaces the base one; the surroundings still apply.
	resolved := resolvedAgent{System: "You review code.", Model: runner.Model}
	custom := runner.systemPrompt(context.Background(), "ses_1", resolved)
	if custom[0] != "You review code." || strings.Contains(strings.Join(custom, "\n"), "You are gocode") {
		t.Errorf("custom agent prompt was not respected: %q", custom[0])
	}
	if !strings.Contains(strings.Join(custom, "\n"), "Always run make check") {
		t.Error("instruction files apply to custom agents too")
	}
}

// The system prompt must not change from one step to the next: it heads the
// prompt cache, and stored reasoning is bound to it.
func TestSystemPromptIsStable(t *testing.T) {
	runner, _ := newRunnerFixture(t, &fakeProvider{}, nil)
	runner.Prompt = &PromptContext{Workdir: t.TempDir()}
	resolved := resolvedAgent{Model: runner.Model}
	first := strings.Join(runner.systemPrompt(context.Background(), "ses_1", resolved), "\n")
	second := strings.Join(runner.systemPrompt(context.Background(), "ses_1", resolved), "\n")
	if first != second {
		t.Fatal("two renders of the same session's system prompt differ")
	}
}

// Reasoning blocks are stored one per block, with what the provider needs to
// accept them back, and sent back in order.
func TestReasoningBlocksKeepTheirSignatures(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(&scriptedTool{name: "probe", output: "ok"})
	provider := &fakeProvider{turns: [][]llm.StreamEvent{
		{
			{Type: llm.EventReasoningDelta, Text: "first thought"},
			{Type: llm.EventReasoningEnd, Signature: "sig-1"},
			{Type: llm.EventReasoningEnd, Redacted: "opaque-blob"},
			{Type: llm.EventReasoningEnd, Signature: "sig-empty"},
			{Type: llm.EventToolCall, ToolCall: &llm.ToolCall{ID: "call_1", Name: "probe", Input: map[string]any{}}},
			{Type: llm.EventFinish, Finish: "tool_use", Usage: llm.Usage{Input: 10, Output: 5}},
		},
		textTurnWith("done", "end_turn"),
	}}
	runner, bus := newRunnerFixture(t, provider, registry)
	admitPrompt(t, bus, runner, "think")
	if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	var reasoning []llm.ContentPart
	for _, message := range provider.requests[1].Messages {
		if message.Role != llm.RoleAssistant {
			continue
		}
		for _, part := range message.Content {
			if part.Type == llm.PartReasoning {
				reasoning = append(reasoning, part)
			}
		}
	}
	if len(reasoning) != 3 {
		t.Fatalf("expected 3 reasoning blocks sent back, got %d: %+v", len(reasoning), reasoning)
	}
	if reasoning[0].Text != "first thought" || reasoning[0].Signature != "sig-1" {
		t.Errorf("block 1 = %+v", reasoning[0])
	}
	if reasoning[1].Redacted != "opaque-blob" || reasoning[1].Text != "" {
		t.Errorf("block 2 = %+v", reasoning[1])
	}
	// A signed block with no visible text still goes back.
	if reasoning[2].Signature != "sig-empty" || reasoning[2].Text != "" {
		t.Errorf("block 3 = %+v", reasoning[2])
	}
}

func assistantWithUsage(t *testing.T, input, output int, completed int64, content []AssistantContent) StoredMessage {
	t.Helper()
	data, err := json.Marshal(AssistantMessage{
		Content: content,
		Tokens:  &AssistantTokens{Input: input, Output: output},
		Time:    AssistantTime{Created: completed - 1, Completed: completed},
	})
	if err != nil {
		t.Fatal(err)
	}
	return StoredMessage{ID: "msg_a", Type: TypeAssistant, Data: data}
}

func TestRequestEstimateStartsFromReportedUsage(t *testing.T) {
	user := StoredMessage{Type: TypeUser, Data: []byte(`{"text":"` + strings.Repeat("x", 4000) + `"}`)}
	history := []StoredMessage{
		user,
		assistantWithUsage(t, 50_000, 500, 100, []AssistantContent{{
			Type: "tool", ID: "c1", Name: "read",
			State: &ToolState{Status: ToolCompleted, Output: strings.Repeat("y", 8000)},
		}}),
		user,
	}
	got := estimateRequestTokens(history, []string{strings.Repeat("s", 400_000)}, nil)
	// 50,500 measured + ~2,000 of tool output + ~1,000 for the newer message.
	// The system prompt is inside the measurement, not added again.
	if got < 53_000 || got > 54_500 {
		t.Fatalf("estimate = %d, want about 53,500", got)
	}
}

func TestRequestEstimateDoesNotCountImagesAsText(t *testing.T) {
	uri := "data:image/png;base64," + strings.Repeat("A", 1_000_000)
	data, _ := json.Marshal(UserMessage{Text: "what is this?", Files: []FileAttachment{{URI: uri, Mime: "image/png"}}})
	got := estimateRequestTokens([]StoredMessage{{Type: TypeUser, Data: data}}, nil, nil)
	if got > 5_000 {
		t.Fatalf("a 1 MB screenshot was estimated at %d tokens", got)
	}
}

// Stale tool outputs are cleared before anything is summarized; the newest
// turns and the newest outputs are left alone.
func TestPruneClearsOldToolOutputs(t *testing.T) {
	registry := tool.NewRegistry()
	registry.Register(&scriptedTool{name: "read", output: strings.Repeat("z", 100_000)}) // ~25k tokens
	var turns [][]llm.StreamEvent
	for i := 1; i <= 4; i++ {
		turns = append(turns,
			toolCallTurn(fmt.Sprintf("call_%d", i), "read", map[string]any{"path": fmt.Sprintf("f%d", i)}),
			textTurnWith("read it", "end_turn"))
	}
	provider := &fakeProvider{turns: turns}
	runner, bus := newRunnerFixture(t, provider, registry)
	ctx := context.Background()
	for i := 1; i <= 4; i++ {
		if _, err := Admit(ctx, bus, runner.DB, AdmitInput{
			ID: fmt.Sprintf("msg_user_%d", i), SessionID: "ses_1",
			Prompt: Prompt{Text: "read the next file"}, Delivery: DeliverySteer,
		}); err != nil {
			t.Fatal(err)
		}
		if err := runner.Run(ctx, RunInput{SessionID: "ses_1"}); err != nil {
			t.Fatal(err)
		}
	}
	history, err := runner.Messages.ListForRunner(ctx, "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	// The scripted usage is a token or two, so the history is sized from its
	// messages here rather than from what the provider reported.
	size := func(history []StoredMessage) int {
		total := 0
		for _, message := range history {
			total += messageTokens(message)
		}
		return total
	}
	before := size(history)
	pruned, err := runner.pruneToolOutputs(ctx, "ses_1", history)
	if err != nil || !pruned {
		t.Fatalf("pruned=%v err=%v", pruned, err)
	}
	history, err = runner.Messages.ListForRunner(ctx, "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	cleared := map[string]bool{}
	messages, err := ToLLMMessages(history, runner.Model)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		for _, part := range message.Content {
			if part.Type == llm.PartToolResult {
				cleared[part.ToolCallID] = part.Result == PrunedToolOutput
			}
		}
	}
	if !cleared["call_1"] {
		t.Error("the oldest output should have been cleared")
	}
	for _, id := range []string{"call_2", "call_3", "call_4"} {
		if cleared[id] {
			t.Errorf("%s is inside the protected window and must be kept", id)
		}
	}
	if after := size(history); after > before-20_000 {
		t.Errorf("estimate went from %d to %d; the cleared output should no longer count", before, after)
	}
	// Nothing further to clear: a second pass is a no-op, not another event.
	if again, err := runner.pruneToolOutputs(ctx, "ses_1", history); err != nil || again {
		t.Errorf("second prune: pruned=%v err=%v", again, err)
	}
}

func TestSummaryInputIsBounded(t *testing.T) {
	head := "[User]: " + strings.Repeat("a", 5000) + "\n\n[Assistant]: " + strings.Repeat("b", 5000) + "\n\n[User]: the newest part"
	bounded := boundSummaryInput(head, 6000)
	if len(bounded) > 6200 {
		t.Fatalf("bounded input is %d chars", len(bounded))
	}
	if !strings.HasSuffix(bounded, "[User]: the newest part") {
		t.Error("the newest part of the conversation must survive")
	}
	if !strings.Contains(bounded, "omitted") {
		t.Error("the cut must be stated")
	}
	if boundSummaryInput("short", 6000) != "short" {
		t.Error("input within budget must not change")
	}
}

func TestOverflowDetectionIgnoresTimeouts(t *testing.T) {
	if isContextOverflow(errors.New("upstream request took too long to complete")) {
		t.Error("a timeout is not a context overflow")
	}
	for _, message := range []string{
		"prompt is too long: 250000 tokens > 200000 maximum",
		"This model's maximum context length is 128000 tokens",
		"input length and max_tokens exceed context limit: context window exceeded",
	} {
		if !isContextOverflow(errors.New(message)) {
			t.Errorf("not recognized as overflow: %q", message)
		}
	}
}
