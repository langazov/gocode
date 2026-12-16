package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// GOCODE_SERVER_PASSWORD used to change a startup warning and nothing else.
func TestBasicAuthGatesEveryRoute(t *testing.T) {
	handler := BasicAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), "", "s3cret")

	cases := []struct {
		name       string
		user, pass string
		send       bool
		want       int
	}{
		{name: "no credentials", want: http.StatusUnauthorized},
		{name: "wrong password", user: DefaultUsername, pass: "nope", send: true, want: http.StatusUnauthorized},
		{name: "wrong user", user: "root", pass: "s3cret", send: true, want: http.StatusUnauthorized},
		{name: "empty password", user: DefaultUsername, send: true, want: http.StatusUnauthorized},
		{name: "correct", user: DefaultUsername, pass: "s3cret", send: true, want: http.StatusNoContent},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/api/session", nil)
		if tc.send {
			req.SetBasicAuth(tc.user, tc.pass)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, rec.Code, tc.want)
		}
		if tc.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: no WWW-Authenticate challenge, so a browser never prompts", tc.name)
		}
	}
}

// An event stream never ends on its own, so shutdown has to end it: the
// request context is cancelled with the serve context, well inside the grace.
func TestServeUntilStopsDespiteOpenStream(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- ServeUntil(ctx, listener, handler) }()

	res, err := http.Get("http://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	<-started
	cancel()

	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("orderly stop reported %v", err)
		}
	case <-time.After(shutdownGrace - time.Second):
		t.Fatal("ServeUntil waited out the grace with a stream open instead of cancelling it")
	}
}
