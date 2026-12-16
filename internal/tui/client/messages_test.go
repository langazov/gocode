package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// fakeTimeline serves /message the way the server does, including ?since=.
type fakeTimeline struct {
	mu       sync.Mutex
	messages []Message
	since    []string // the ?since= of each request, "" for a full read
	sentData int      // messages that went out with their data
}

func (f *fakeTimeline) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	since := r.URL.Query().Get("since")
	f.since = append(f.since, since)
	var cutoff int64
	if since != "" {
		_ = json.Unmarshal([]byte(since), &cutoff)
	}
	out := make([]Message, len(f.messages))
	for i, message := range f.messages {
		out[i] = message
		if cutoff > 0 && message.TimeUpdated < cutoff {
			out[i].Data, out[i].Unchanged = nil, true
		} else {
			f.sentData++
		}
	}
	// The server omits data for unchanged rows; json.RawMessage(nil) would
	// encode as null, so mirror its omitempty with a map.
	wire := make([]map[string]any, len(out))
	for i, message := range out {
		wire[i] = map[string]any{"id": message.ID, "type": message.Type, "seq": message.Seq, "timeUpdated": message.TimeUpdated}
		if message.Unchanged {
			wire[i]["unchanged"] = true
		} else {
			wire[i]["data"] = message.Data
		}
	}
	_ = json.NewEncoder(w).Encode(wire)
}

func (f *fakeTimeline) set(messages ...Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = messages
}

func message(id string, seq int, updated int64, data string) Message {
	return Message{ID: id, Type: "assistant", Seq: seq, TimeUpdated: updated, Data: json.RawMessage(data)}
}

func dataOf(t *testing.T, messages []Message) []string {
	t.Helper()
	out := make([]string, len(messages))
	for i, m := range messages {
		if m.Unchanged || m.Data == nil {
			t.Fatalf("message %s was returned without its data", m.ID)
		}
		out[i] = m.ID + "=" + string(m.Data)
	}
	return out
}

func TestMessagesReadsIncrementallyAndStaysComplete(t *testing.T) {
	timeline := &fakeTimeline{}
	server := httptest.NewServer(timeline)
	defer server.Close()
	c := New(server.URL)
	ctx := context.Background()

	timeline.set(message("a", 0, 100, `"A1"`), message("b", 1, 110, `"B1"`))
	first, err := c.Messages(ctx, "ses")
	if err != nil {
		t.Fatal(err)
	}
	if got := dataOf(t, first); len(got) != 2 || got[1] != `b="B1"` {
		t.Fatalf("first read: %v", got)
	}

	// b is updated, c is added, a is untouched.
	timeline.set(message("a", 0, 100, `"A1"`), message("b", 1, 120, `"B2"`), message("c", 2, 125, `"C1"`))
	second, err := c.Messages(ctx, "ses")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`a="A1"`, `b="B2"`, `c="C1"`}
	got := dataOf(t, second)
	for i := range want {
		if len(got) != len(want) || got[i] != want[i] {
			t.Fatalf("second read: got %v, want %v", got, want)
		}
	}
	if timeline.since[1] != "110" {
		t.Fatalf("second request asked since=%q, want the newest update seen (110)", timeline.since[1])
	}
	if timeline.sentData != 2+2 {
		t.Fatalf("server sent data for %d messages over two reads, want 4 (a was not resent)", timeline.sentData)
	}

	// A discarded step: b is gone. The list must shrink, not keep a ghost.
	timeline.set(message("a", 0, 100, `"A1"`), message("c", 2, 125, `"C1"`))
	third, err := c.Messages(ctx, "ses")
	if err != nil {
		t.Fatal(err)
	}
	if got := dataOf(t, third); len(got) != 2 || got[0] != `a="A1"` || got[1] != `c="C1"` {
		t.Fatalf("after a deletion: %v", got)
	}

	// The caller owns what it was given: mutating it must not corrupt the
	// next read.
	third[0].Data = json.RawMessage(`"clobbered"`)
	fourth, err := c.Messages(ctx, "ses")
	if err != nil {
		t.Fatal(err)
	}
	if got := dataOf(t, fourth); got[0] != `a="A1"` {
		t.Fatalf("caller's edit leaked into the cache: %v", got)
	}
}

// If the cache cannot supply a message the server called unchanged, the read
// is repeated in full rather than returned with a hole.
func TestMessagesFallsBackToAFullRead(t *testing.T) {
	timeline := &fakeTimeline{}
	server := httptest.NewServer(timeline)
	defer server.Close()
	c := New(server.URL)
	ctx := context.Background()

	timeline.set(message("a", 0, 100, `"A1"`))
	if _, err := c.Messages(ctx, "ses"); err != nil {
		t.Fatal(err)
	}
	// An older message appears that the client never saw (an import, say).
	timeline.set(message("z", 0, 50, `"Z1"`), message("a", 1, 100, `"A1"`))
	got, err := c.Messages(ctx, "ses")
	if err != nil {
		t.Fatal(err)
	}
	if data := dataOf(t, got); len(data) != 2 || data[0] != `z="Z1"` {
		t.Fatalf("got %v", data)
	}
	if last := timeline.since[len(timeline.since)-1]; last != "" {
		t.Fatalf("expected the final request to be a full read, got since=%q", last)
	}
}
