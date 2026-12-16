package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/langazov/gocode-go/internal/llm"
)

// promptRecorder is a summary provider that records what it was asked and can
// be told to fail.
type promptRecorder struct {
	mu      sync.Mutex
	prompts []string
	fail    bool
}

func (p *promptRecorder) Stream(ctx context.Context, request llm.Request, emit func(llm.StreamEvent)) error {
	p.mu.Lock()
	p.prompts = append(p.prompts, request.Messages[0].Content[0].Text)
	fail := p.fail
	p.mu.Unlock()
	if fail {
		return errors.New("overloaded")
	}
	emit(llm.StreamEvent{Type: llm.EventTextDelta, Text: "## Objective\n- summary"})
	return nil
}

func (p *promptRecorder) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.prompts)
}

func plainUserMessage(text string) StoredMessage {
	return StoredMessage{Type: "user", Data: []byte(`{"text":"` + text + `"}`)}
}

// With a prior summary and nothing aged out of the recent window, there is
// nothing to fold in. Compacting anyway cost a model call per step on small
// context windows, where the threshold is crossed permanently.
func TestCompactSkipsWhenNothingNewToSummarize(t *testing.T) {
	bus, _ := setup(t)
	RegisterRunnerProjectors(bus)
	provider := &promptRecorder{}
	compactor := &Compactor{Bus: bus, Provider: provider, Settings: DefaultCompactionSettings()}

	history := []StoredMessage{
		{Type: "compaction", Data: []byte(`{"summary":"earlier summary","recent":"[User]: earlier tail"}`)},
		plainUserMessage("a short follow-up"),
	}
	compacted, err := compactor.Compact(context.Background(), "ses_1", history, ModelRef{ProviderID: "p", ID: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if compacted || provider.calls() != 0 {
		t.Fatalf("compacted=%v after %d model call(s); want no compaction and no call", compacted, provider.calls())
	}
}

// The previous compaction kept its newest messages verbatim rather than
// summarizing them. The next summary is the only place they can survive.
func TestCompactCarriesThePreviousRecentTailIntoTheSummary(t *testing.T) {
	bus, _ := setup(t)
	RegisterRunnerProjectors(bus)
	provider := &promptRecorder{}
	compactor := &Compactor{Bus: bus, Provider: provider, Settings: DefaultCompactionSettings()}

	history := []StoredMessage{
		{Type: "compaction", Data: []byte(`{"summary":"earlier summary","recent":"[User]: the DISTINCTIVE earlier tail"}`)},
		plainUserMessage(strings.Repeat("old ", 12000)), // ages out of the keep window
		plainUserMessage("newest question"),
	}
	compacted, err := compactor.Compact(context.Background(), "ses_1", history, ModelRef{ProviderID: "p", ID: "m"})
	if err != nil || !compacted {
		t.Fatalf("compacted=%v err=%v", compacted, err)
	}
	prompt := provider.prompts[0]
	if !strings.Contains(prompt, "DISTINCTIVE earlier tail") {
		t.Fatal("the previous compaction's verbatim tail was dropped from the new summary's input")
	}
	if strings.Contains(prompt, "newest question") {
		t.Fatal("the message still inside the keep window was summarized too")
	}
}

// A failed summary must not be retried on every step.
func TestFailedSummaryStartsACooldown(t *testing.T) {
	bus, _ := setup(t)
	RegisterRunnerProjectors(bus)
	provider := &promptRecorder{fail: true}
	compactor := &Compactor{Bus: bus, Provider: provider, Settings: DefaultCompactionSettings()}
	history := []StoredMessage{plainUserMessage(strings.Repeat("old ", 12000)), plainUserMessage("newest")}

	if compactor.coolingDown("ses_1") {
		t.Fatal("cooling down before anything failed")
	}
	if compacted, err := compactor.Compact(context.Background(), "ses_1", history, ModelRef{}); compacted || err != nil {
		t.Fatalf("compacted=%v err=%v", compacted, err)
	}
	if !compactor.coolingDown("ses_1") {
		t.Fatal("no cooldown after a failed summary")
	}
	if compactor.coolingDown("ses_other") {
		t.Fatal("one session's failure put another on cooldown")
	}

	// A success clears it.
	provider.mu.Lock()
	provider.fail = false
	provider.mu.Unlock()
	if compacted, _ := compactor.Compact(context.Background(), "ses_1", history, ModelRef{}); !compacted {
		t.Fatal("summary did not succeed")
	}
	if compactor.coolingDown("ses_1") {
		t.Fatal("cooldown survived a successful summary")
	}
}

// ListForRunner cuts at the latest compaction in SQL; the result has to match
// what slicing the full history produced.
func TestListForRunnerStartsAtTheLatestCompaction(t *testing.T) {
	_, database := setup(t)
	store := NewMessageStore(database)
	ctx := context.Background()
	types := []string{"user", "assistant", "compaction", "user", "compaction", "user", "assistant"}
	for seq, typ := range types {
		if err := store.Append(ctx, "ses_1", seq, "msg_"+string(rune('a'+seq)), typ, map[string]any{"text": typ}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.ListForRunner(ctx, "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Type != "compaction" || got[0].Seq != 4 || got[2].Seq != 6 {
		t.Fatalf("got %d messages starting at seq %d (%s); want 3 from the compaction at seq 4", len(got), got[0].Seq, got[0].Type)
	}

	// No compaction: the whole history.
	if _, err := database.Exec(ctx, `
		INSERT INTO session (id, project_id, slug, directory, title, version, time_created, time_updated)
		VALUES ('ses_2', 'prj_1', 'test', '/tmp/worktree', 'Test', '1', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, "ses_2", 0, "msg_x", "user", map[string]any{"text": "hi"}); err != nil {
		t.Fatal(err)
	}
	if all, err := store.ListForRunner(ctx, "ses_2"); err != nil || len(all) != 1 {
		t.Fatalf("history without a compaction: %d messages, err %v", len(all), err)
	}
}

// Only messages that can hold an unsettled tool call are loaded for the
// pre-drain cleanup.
func TestListUnsettledAssistantsFiltersInSQL(t *testing.T) {
	_, database := setup(t)
	store := NewMessageStore(database)
	ctx := context.Background()
	rows := []struct {
		id, typ string
		data    map[string]any
	}{
		{"msg_a", "assistant", map[string]any{"content": []any{map[string]any{"type": "tool", "state": map[string]any{"status": "completed"}}}}},
		{"msg_b", "assistant", map[string]any{"content": []any{map[string]any{"type": "tool", "state": map[string]any{"status": "running"}}}}},
		{"msg_c", "user", map[string]any{"text": "is it still \"running\"?"}},
		{"msg_d", "assistant", map[string]any{"content": []any{map[string]any{"type": "tool", "state": map[string]any{"status": "pending"}}}}},
	}
	for seq, row := range rows {
		if err := store.Append(ctx, "ses_1", seq, row.id, row.typ, row.data); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.ListUnsettledAssistants(ctx, "ses_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "msg_b" || got[1].ID != "msg_d" {
		t.Fatalf("got %d messages; want msg_b and msg_d", len(got))
	}
}
