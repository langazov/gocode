package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/langazov/gocode-go/internal/global"
)

// shutdownGrace bounds how long ServeUntil waits for in-flight requests once
// its context ends before closing their connections outright.
const shutdownGrace = 3 * time.Second

// newHTTPServer builds the http.Server every entry point serves through, so
// the limits below hold for the TUI's loopback server and a network-facing
// `gocode serve` alike.
//
// There is deliberately no ReadTimeout or WriteTimeout: the event stream is a
// response that lasts as long as the client, and a prompt upload may carry
// attachments over a slow link. ReadHeaderTimeout is the one that matters for
// a listener exposed with --hostname 0.0.0.0 — without it a peer can hold a
// connection open forever by never finishing its request line.
func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// net/http reports recovered handler panics and accept errors
		// through ErrorLog, which defaults to stderr — the terminal the TUI
		// is drawing on. See internal/global/diag.go.
		ErrorLog: log.New(backgroundLogWriter{}, "", 0),
	}
}

type backgroundLogWriter struct{}

func (backgroundLogWriter) Write(p []byte) (int, error) {
	global.LogBackground("http: %s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// ServeUntil serves handler on listener until ctx ends, then shuts the server
// down: in-flight requests are cancelled, get shutdownGrace to finish, and
// whatever is left is closed. It returns nil for that orderly
// stop and the serve error otherwise.
func ServeUntil(ctx context.Context, listener net.Listener, handler http.Handler) error {
	srv := newHTTPServer(handler)
	// Request contexts descend from ctx, so a handler parked on
	// r.Context().Done() — every event stream — returns as soon as the stop
	// is requested and Shutdown usually finishes at once. The grace and the
	// forced close remain for a handler that ignores its context.
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(listener) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	graceCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(graceCtx); err != nil {
		srv.Close()
	}
	if err := <-failed; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// DefaultUsername is the basic-auth user name when GOCODE_SERVER_USERNAME is
// not set, matching the client-side --username default.
const DefaultUsername = "gocode"

// BasicAuth requires HTTP basic credentials on every request. It mirrors the
// basicAuth middleware the TypeScript server installs when
// OPENCODE_SERVER_PASSWORD is set (packages/opencode/src/server/server.ts).
//
// The comparison is constant-time in the bytes compared, so a wrong guess
// takes as long as a nearly right one. It does reveal whether the lengths
// match, which is the usual trade for not transforming the secret at all.
func BasicAuth(handler http.Handler, username, password string) http.Handler {
	if username == "" {
		username = DefaultUsername
	}
	wantUser, wantPass := []byte(username), []byte(password)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		// Both comparisons always run, so a wrong user name is not
		// distinguishable from a wrong password by timing.
		userOK := subtle.ConstantTimeCompare([]byte(user), wantUser) == 1
		passOK := subtle.ConstantTimeCompare([]byte(pass), wantPass) == 1
		if !ok || !userOK || !passOK {
			w.Header().Set("WWW-Authenticate", `Basic realm="gocode", charset="UTF-8"`)
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		handler.ServeHTTP(w, r)
	})
}
