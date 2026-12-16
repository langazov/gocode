package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func nextEvent(t *testing.T, events <-chan Event) Event {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatal("event channel closed")
		}
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an event")
	}
	return Event{}
}

// An event bigger than a Scanner's token limit used to end the read loop for
// good. A prompt with a pasted image is such an event.
func TestEventsReadsEventsLargerThanAnyLineBuffer(t *testing.T) {
	big := strings.Repeat("A", 6<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"big\",\"data\":{\"file\":%q}}\n\n", big)
		fmt.Fprint(w, ": ping\n\n")
		fmt.Fprint(w, "data: {\"type\":\"after\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, err := New(server.URL).Events(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	first := nextEvent(t, events)
	if got, _ := first.Data["file"].(string); len(got) != len(big) {
		t.Fatalf("large event arrived with %d bytes of payload, want %d", len(got), len(big))
	}
	if second := nextEvent(t, events); second.Type != "after" {
		t.Fatalf("stream did not continue past the large event: got %q", second.Type)
	}
}

// A dropped connection is reopened, and the consumer is told there was a gap.
func TestEventsReconnectsAndAnnouncesTheGap(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connections.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"conn-%d\"}\n\n", n)
		w.(http.Flusher).Flush()
		if n == 1 {
			return // the server hangs up
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	events, err := New(server.URL).Events(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"conn-1", EventLagged, "conn-2"}
	for _, typ := range want {
		if got := nextEvent(t, events); got.Type != typ {
			t.Fatalf("got event %q, want %q (sequence %v)", got.Type, typ, want)
		}
	}

	cancel()
	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("unexpected event after cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("channel not closed after the context ended")
	}
}
