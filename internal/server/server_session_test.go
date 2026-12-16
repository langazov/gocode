package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/langazov/gocode-go/internal/db"
	"github.com/langazov/gocode-go/internal/event"
	"github.com/langazov/gocode-go/internal/llm"
	"github.com/langazov/gocode-go/internal/session"
	"github.com/langazov/gocode-go/internal/tool"
)

type scriptedProvider struct {
	turns [][]llm.StreamEvent
}

func (p *scriptedProvider) Stream(ctx context.Context, request llm.Request, emit func(llm.StreamEvent)) error {
	turn := p.turns[0]
	if len(p.turns) > 1 {
		p.turns = p.turns[1:]
	}
	for _, streamEvent := range turn {
		emit(streamEvent)
	}
	return nil
}

func newTestServer(t *testing.T) (*Server, *db.DB, *event.Bus) {
	t.Helper()
	database, err := db.OpenAndMigrate(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	bus := event.NewBus(database)
	session.RegisterProjectors(bus)
	session.RegisterRunnerProjectors(bus)

	provider := &scriptedProvider{turns: [][]llm.StreamEvent{{
		{Type: llm.EventTextDelta, Text: "Hello from the assistant"},
		{Type: llm.EventFinish, Finish: "end_turn", Usage: llm.Usage{Input: 5, Output: 7}},
	}}}
	runner := &session.Runner{
		DB:       database,
		Bus:      bus,
		Messages: session.NewMessageStore(database),
		Provider: provider,
		Tools:    tool.NewRegistry(),
		Agent:    "build",
		System:   "You are gocode.",
		Model:    session.ModelRef{ProviderID: "anthropic", ID: "claude-sonnet-4-5"},
	}
	execution := session.NewExecution(&session.DBSessionLookup{DB: database}, runner)
	service := session.NewService(database, bus)
	service.Execution = execution
	return &Server{Session: service, Bus: bus}, database, bus
}

func doJSON(t *testing.T, handler *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.Mux().ServeHTTP(rec, req)
	return rec
}

func TestSessionLifecycle(t *testing.T) {
	server, _, _ := newTestServer(t)

	rec := doJSON(t, server, "POST", "/api/session", map[string]string{"directory": t.TempDir()})
	if rec.Code != 200 {
		t.Fatalf("create: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var created session.Info
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" {
		t.Fatal("expected session ID")
	}

	rec = doJSON(t, server, "GET", "/api/session/"+created.ID, nil)
	if rec.Code != 200 {
		t.Fatalf("get: expected 200, got %d", rec.Code)
	}

	rec = doJSON(t, server, "GET", "/api/session", nil)
	if rec.Code != 200 {
		t.Fatalf("list: expected 200, got %d", rec.Code)
	}
	var listed []session.Info
	if err := json.NewDecoder(rec.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("expected 1 session, got %d", len(listed))
	}

	rec = doJSON(t, server, "POST", "/api/session/"+created.ID+"/prompt", map[string]string{"text": "say hello"})
	if rec.Code != 200 {
		t.Fatalf("prompt: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var promptResult struct {
		MessageID string `json:"messageID"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&promptResult); err != nil {
		t.Fatal(err)
	}
	if promptResult.MessageID == "" {
		t.Fatal("expected prompt message ID")
	}

	waitForAssistant(t, server, created.ID)
}

func waitForAssistant(t *testing.T, server *Server, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := doJSON(t, server, "GET", "/api/session/"+sessionID+"/message", nil)
		if rec.Code != 200 {
			t.Fatalf("messages: expected 200, got %d", rec.Code)
		}
		var messages []struct {
			Type string `json:"type"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&messages); err != nil {
			t.Fatal(err)
		}
		var hasUser, hasAssistant bool
		for _, message := range messages {
			if message.Type == "user" {
				hasUser = true
			}
			if message.Type == "assistant" {
				hasAssistant = true
			}
		}
		if hasUser && hasAssistant {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("assistant message was not projected in time")
}

func TestPromptMissingSession(t *testing.T) {
	server, _, _ := newTestServer(t)
	rec := doJSON(t, server, "POST", "/api/session/ses_missing/prompt", map[string]string{"text": "hi"})
	if rec.Code == 200 {
		t.Fatal("expected error for missing session")
	}
}

func TestEventStream(t *testing.T) {
	server, _, _ := newTestServer(t)
	httpServer := httptest.NewServer(server.Mux())
	defer httpServer.Close()

	rec := doJSON(t, server, "POST", "/api/session", map[string]string{"directory": t.TempDir()})
	var created session.Info
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", httpServer.URL+"/api/event?sessionID="+created.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", response.StatusCode)
	}
	if contentType := response.Header.Get("Content-Type"); contentType != "text/event-stream" {
		t.Fatalf("expected text/event-stream, got %s", contentType)
	}

	if _, err := doJSONConcurrent(httpServer.URL, created.ID); err != nil {
		t.Fatal(err)
	}

	scanner := bufio.NewScanner(response.Body)
	sawStep := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var wire struct {
			Type    string `json:"type"`
			Session string `json:"sessionID"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &wire); err != nil {
			continue
		}
		if wire.Session != created.ID {
			t.Fatalf("expected filtered session, got %s", wire.Session)
		}
		if wire.Type == "session.next.step.started" || wire.Type == "session.next.step.ended" {
			sawStep = true
			break
		}
	}
	if !sawStep {
		t.Fatal("expected a step event on the SSE stream")
	}
}

func doJSONConcurrent(baseURL, sessionID string) (*http.Response, error) {
	body := bytes.NewReader([]byte(`{"text":"say hello"}`))
	return http.Post(baseURL+"/api/session/"+sessionID+"/prompt", "application/json", body)
}

// The queue endpoint reports the prompts a client should render as waiting:
// admitted, not yet promoted, and so with no message row of their own.
func TestSessionQueueEndpoint(t *testing.T) {
	server, database, bus := newTestServer(t)

	rec := doJSON(t, server, "POST", "/api/session", map[string]string{"directory": t.TempDir()})
	if rec.Code != 200 {
		t.Fatalf("create: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var created session.Info
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}

	// Nothing waiting on a fresh session.
	rec = doJSON(t, server, "GET", "/api/session/"+created.ID+"/queue", nil)
	if rec.Code != 200 {
		t.Fatalf("queue: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var queued []session.QueuedPrompt
	if err := json.NewDecoder(rec.Body).Decode(&queued); err != nil {
		t.Fatal(err)
	}
	if len(queued) != 0 {
		t.Fatalf("expected an empty queue, got %+v", queued)
	}

	// Admit two prompts directly, so neither has been drained yet.
	for _, text := range []string{"first", "second"} {
		if _, err := session.Admit(context.Background(), bus, database, session.AdmitInput{
			ID:        "msg_" + text,
			SessionID: created.ID,
			Prompt:    session.Prompt{Text: text},
			Delivery:  session.DeliverySteer,
		}); err != nil {
			t.Fatal(err)
		}
	}

	rec = doJSON(t, server, "GET", "/api/session/"+created.ID+"/queue", nil)
	if err := json.NewDecoder(rec.Body).Decode(&queued); err != nil {
		t.Fatal(err)
	}
	if len(queued) != 2 {
		t.Fatalf("expected both prompts queued, got %+v", queued)
	}
	if queued[0].Text != "first" || queued[1].Text != "second" {
		t.Fatalf("expected admission order, got %+v", queued)
	}
	if queued[0].ID != "msg_first" {
		t.Fatalf("the queued entry carries the message ID it will be promoted under, got %q", queued[0].ID)
	}
}

// ?since= lists every message but carries data only for the ones updated at
// or after the cutoff, which is what lets an interface refresh a long
// timeline without rereading all of it.
func TestMessagesSinceOmitsUnchangedData(t *testing.T) {
	server, database, _ := newTestServer(t)
	rec := doJSON(t, server, "POST", "/api/session", map[string]string{"directory": t.TempDir()})
	var created session.Info
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for seq, updated := range []int64{1000, 2000, 3000} {
		if _, err := database.Exec(ctx, `
			INSERT INTO session_message (id, session_id, type, seq, data, time_created, time_updated)
			VALUES (?, ?, 'user', ?, ?, ?, ?)`,
			fmt.Sprintf("msg_%d", seq), created.ID, seq, fmt.Sprintf(`{"text":"m%d"}`, seq), updated, updated); err != nil {
			t.Fatal(err)
		}
	}
	type wire struct {
		ID          string          `json:"id"`
		TimeUpdated int64           `json:"timeUpdated"`
		Data        json.RawMessage `json:"data"`
		Unchanged   bool            `json:"unchanged"`
	}
	read := func(query string) []wire {
		t.Helper()
		rec := doJSON(t, server, "GET", "/api/session/"+created.ID+"/message"+query, nil)
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var out []wire
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	full := read("")
	if len(full) != 3 {
		t.Fatalf("full read returned %d messages", len(full))
	}
	for _, message := range full {
		if message.Unchanged || len(message.Data) == 0 || message.TimeUpdated == 0 {
			t.Fatalf("full read must carry data and timeUpdated for every message: %+v", message)
		}
	}

	partial := read("?since=2000")
	if len(partial) != 3 {
		t.Fatalf("incremental read must still list every message, got %d", len(partial))
	}
	if !partial[0].Unchanged || len(partial[0].Data) != 0 {
		t.Fatalf("message older than the cutoff was resent: %+v", partial[0])
	}
	for _, message := range partial[1:] {
		if message.Unchanged || len(message.Data) == 0 {
			t.Fatalf("message at or after the cutoff lost its data: %+v", message)
		}
	}
}
