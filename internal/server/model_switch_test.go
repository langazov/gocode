package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/langazov/gocode-go/internal/session"
)

// A model switch holds for every session created after it, not only the one
// it was made in: clearing the context must not bring the old model back.
func TestSwitchedModelCarriesIntoNewSessions(t *testing.T) {
	// setModel also records the choice on disk, per directory.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	server, _, _ := newTestServer(t)
	create := func() session.Info {
		t.Helper()
		res := doJSON(t, server, http.MethodPost, "/api/session", map[string]string{"directory": t.TempDir()})
		if res.Code != http.StatusOK {
			t.Fatalf("create: %d %s", res.Code, res.Body.String())
		}
		var info session.Info
		if err := json.Unmarshal(res.Body.Bytes(), &info); err != nil {
			t.Fatal(err)
		}
		return info
	}

	first := create()
	if first.Model != nil {
		t.Fatalf("before any switch a session pins no model, got %+v", first.Model)
	}
	res := doJSON(t, server, http.MethodPost, "/api/session/"+first.ID+"/model",
		map[string]string{"providerID": "openai", "id": "gpt-5", "variant": "high"})
	if res.Code != http.StatusOK {
		t.Fatalf("switch: %d %s", res.Code, res.Body.String())
	}

	second := create()
	want := session.ModelRef{ProviderID: "openai", ID: "gpt-5", Variant: "high"}
	if second.Model == nil || *second.Model != want {
		t.Fatalf("the new session's reported model = %+v, want %+v", second.Model, want)
	}
	// And it is what the runner will resolve, not just what was reported.
	stored, err := session.LoadSessionModel(context.Background(), server.Session.DB, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored == nil || *stored != want {
		t.Fatalf("the new session's stored model = %+v, want %+v", stored, want)
	}

	// Switching again replaces it.
	doJSON(t, server, http.MethodPost, "/api/session/"+second.ID+"/model",
		map[string]string{"providerID": "anthropic", "id": "claude-opus-5-5"})
	third := create()
	if third.Model == nil || third.Model.ID != "claude-opus-5-5" || third.Model.Variant != "" {
		t.Fatalf("after a second switch, got %+v", third.Model)
	}
}
