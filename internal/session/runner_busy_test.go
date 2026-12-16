package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/langazov/gocode-go/internal/llm"
	"github.com/langazov/gocode-go/internal/tool"
)

// statusError is a provider API error as the runner sees one: typed, with a
// status, like each client's own APIError.
type statusError struct{ status int }

func (e *statusError) Error() string   { return "provider: upstream failure" }
func (e *statusError) HTTPStatus() int { return e.status }

// failThenAnswerProvider fails its first attempts with a status, then answers.
type failThenAnswerProvider struct {
	mu       sync.Mutex
	attempts int
	failures int
	status   int
	// callTool makes each failing attempt dispatch a tool call first.
	callTool bool
}

func (p *failThenAnswerProvider) Stream(ctx context.Context, request llm.Request, emit func(llm.StreamEvent)) error {
	p.mu.Lock()
	p.attempts++
	failing := p.attempts <= p.failures
	p.mu.Unlock()
	if failing {
		if p.callTool {
			emit(llm.StreamEvent{Type: llm.EventToolCall, ToolCall: &llm.ToolCall{ID: "call_1", Name: "probe", Input: map[string]any{}}})
		}
		return &statusError{status: p.status}
	}
	emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: "answered"})
	emit(llm.StreamEvent{Type: llm.EventFinish, Finish: "stop", Usage: llm.Usage{Output: 8}})
	return nil
}

func (p *failThenAnswerProvider) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.attempts
}

func shortBusyRetries(t *testing.T) {
	t.Helper()
	attempts, first, max := busyRetryAttempts, busyRetryFirstDelay, busyRetryMaxDelay
	busyRetryFirstDelay, busyRetryMaxDelay = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { busyRetryAttempts, busyRetryFirstDelay, busyRetryMaxDelay = attempts, first, max })
}

// An overloaded provider usually recovers within seconds. The step is re-run
// instead of failing the turn on the first 529.
func TestProviderOverloadIsRetried(t *testing.T) {
	shortBusyRetries(t)
	for _, status := range []int{500, 502, 503, 504, 529} {
		provider := &failThenAnswerProvider{failures: 2, status: status}
		runner, bus := newRunnerFixture(t, nil, tool.NewRegistry())
		runner.Provider = provider
		admitPrompt(t, bus, runner, "hello")
		if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err != nil {
			t.Fatalf("status %d: %v", status, err)
		}
		if provider.calls() != 3 {
			t.Fatalf("status %d: %d attempts, want the two failures and the answer", status, provider.calls())
		}
		assertLastAssistantText(t, runner, "answered")
	}
}

// The retries are bounded, and when they run out the turn fails with the
// provider's own error.
func TestProviderOverloadGivesUpAfterItsAttempts(t *testing.T) {
	shortBusyRetries(t)
	provider := &failThenAnswerProvider{failures: 1000, status: 503}
	runner, bus := newRunnerFixture(t, nil, tool.NewRegistry())
	runner.Provider = provider
	admitPrompt(t, bus, runner, "hello")
	err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"})
	var status *statusError
	if !errors.As(err, &status) {
		t.Fatalf("want the provider's error once retries are spent, got %v", err)
	}
	if provider.calls() != busyRetryAttempts+1 {
		t.Fatalf("%d attempts, want %d", provider.calls(), busyRetryAttempts+1)
	}
}

// Errors that retrying cannot fix are not retried, and neither is a step that
// already ran a tool: re-running it could repeat a side effect.
func TestOnlyRetryableProviderErrorsAreRetried(t *testing.T) {
	shortBusyRetries(t)
	for _, status := range []int{400, 401, 403, 404, 422} {
		provider := &failThenAnswerProvider{failures: 1, status: status}
		runner, bus := newRunnerFixture(t, nil, tool.NewRegistry())
		runner.Provider = provider
		admitPrompt(t, bus, runner, "hello")
		if err := runner.Run(context.Background(), RunInput{SessionID: "ses_1"}); err == nil {
			t.Fatalf("status %d: expected the turn to fail", status)
		}
		if provider.calls() != 1 {
			t.Fatalf("status %d was retried (%d attempts)", status, provider.calls())
		}
	}

	registry := tool.NewRegistry()
	probe := &fakeTool{name: "probe", output: "ok"}
	registry.Register(probe)
	provider := &failThenAnswerProvider{failures: 1, status: 503, callTool: true}
	runner, bus := newRunnerFixture(t, nil, registry)
	runner.Provider = provider
	admitPrompt(t, bus, runner, "hello")
	_ = runner.Run(context.Background(), RunInput{SessionID: "ses_1"})
	if provider.calls() != 1 {
		t.Fatalf("a step that dispatched a tool was re-run (%d attempts)", provider.calls())
	}
}
