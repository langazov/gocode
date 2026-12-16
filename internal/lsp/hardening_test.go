package lsp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// newModeService builds a service whose only server is the fake in the given
// mode, logging its starts and didClose notifications to the returned file.
func newModeService(t *testing.T, directory, mode string) (*Service, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "fake.log")
	service := &Service{
		directory: normalizePath(directory),
		clients:   map[string]*Client{},
		broken:    map[string]*brokenState{},
		spawning:  map[string]*sync.WaitGroup{},
		enabled:   true,
		servers: []Server{{
			ID:         "fake",
			Extensions: []string{".fake"},
			Command:    []string{os.Args[0]},
			Env:        map[string]string{fakeServerEnv: mode, fakeServerLogEnv: log},
		}},
	}
	t.Cleanup(service.Shutdown)
	return service, log
}

// logLines returns the fake's log lines that start with prefix.
func logLines(t *testing.T, log, prefix string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, prefix) {
			out = append(out, line)
		}
	}
	return out
}

// eventually polls until check passes, for effects that arrive from another
// process or goroutine.
func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *Service) brokenState(id string) (brokenState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.broken[id]
	if state == nil {
		return brokenState{}, false
	}
	return *state, true
}

// A start abandoned because the caller's context ended must not be remembered
// as a broken server: interrupting a turn during a slow initialize used to
// disable that language for the rest of the session.
func TestCancelledSpawnIsNotRememberedAsBroken(t *testing.T) {
	dir := t.TempDir()
	file := writeFile(t, dir, "main.fake", "text\n")
	service, log := newModeService(t, dir, "no-initialize")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	service.Touch(ctx, file, false)

	if len(logLines(t, log, "start")) != 1 {
		t.Fatalf("the server was not started; the test did not reach the initialize wait")
	}
	if state, ok := service.brokenState(key(normalizePath(dir), "fake")); ok {
		t.Fatalf("an interrupted start was recorded as broken: %+v", state)
	}
}

// A failed start bars the server for a while, not forever, and the wait grows
// with each consecutive failure.
func TestBrokenServerIsRetriedAfterItsDelay(t *testing.T) {
	dir := t.TempDir()
	file := writeFile(t, dir, "main.fake", "text\n")

	var offset time.Duration
	service := &Service{
		directory: normalizePath(dir),
		clients:   map[string]*Client{},
		broken:    map[string]*brokenState{},
		spawning:  map[string]*sync.WaitGroup{},
		enabled:   true,
		now:       func() time.Time { return time.Now().Add(offset) },
		servers: []Server{{
			ID:         "missing",
			Extensions: []string{".fake"},
			Command:    []string{"gocode-no-such-language-server"},
		}},
	}
	t.Cleanup(service.Shutdown)
	id := key(normalizePath(dir), "missing")
	ctx := context.Background()

	service.Touch(ctx, file, false)
	service.Touch(ctx, file, false)
	first, ok := service.brokenState(id)
	if !ok || first.failures != 1 {
		t.Fatalf("broken state = %+v, want one attempt while the server is barred", first)
	}
	if !service.Diagnose(file)[0].Broken {
		t.Error("Diagnose does not report a barred server as broken")
	}

	offset = brokenBaseDelay + time.Second
	if service.Diagnose(file)[0].Broken {
		t.Error("Diagnose still reports the server as broken after its retry time")
	}
	service.Touch(ctx, file, false)
	second, _ := service.brokenState(id)
	if second.failures != 2 {
		t.Fatalf("failures = %d after the delay passed, want a second attempt", second.failures)
	}
	if got := second.until.Sub(service.clock()); got <= brokenBaseDelay {
		t.Errorf("second delay = %s, want it longer than the first (%s)", got, brokenBaseDelay)
	}
}

// A server that dies after starting is dropped rather than reported as
// connected, and one that dies straight away is barred like a failed start
// instead of being respawned on every file touch.
func TestCrashedServerIsDroppedAndNotRespawnedInALoop(t *testing.T) {
	dir := t.TempDir()
	file := writeFile(t, dir, "main.fake", "text\n")
	service, log := newModeService(t, dir, "crash-on-open")
	var offset time.Duration
	service.now = func() time.Time { return time.Now().Add(offset) }
	id := key(normalizePath(dir), "fake")
	ctx := context.Background()

	// Starts, then exits on the didOpen this touch sends.
	service.Touch(ctx, file, false)
	eventually(t, "the crashed server to stop being listed", func() bool {
		return len(service.Status()) == 0
	})
	if state, ok := service.brokenState(id); !ok || state.failures != 1 {
		t.Fatalf("broken state = %+v, want the early crash counted as a failure", state)
	}

	for i := 0; i < 5; i++ {
		service.Touch(ctx, file, false)
	}
	if starts := len(logLines(t, log, "start")); starts != 1 {
		t.Fatalf("the server was started %d times, want 1 while it is barred", starts)
	}

	// Once the delay passes it gets another chance, and crashing again
	// costs it a longer wait.
	offset = brokenBaseDelay + time.Second
	service.Touch(ctx, file, false)
	eventually(t, "the second crash to be recorded", func() bool {
		service.Status()
		state, _ := service.brokenState(id)
		return state.failures == 2
	})
	if starts := len(logLines(t, log, "start")); starts != 2 {
		t.Fatalf("the server was started %d times, want 2 after the delay", starts)
	}
}

// A server that dies after running for a while is simply restarted by the
// next file that needs it.
func TestServerThatDiedAfterRunningIsRestarted(t *testing.T) {
	dir := t.TempDir()
	file := writeFile(t, dir, "main.fake", "a BUG\n")
	service, log := newModeService(t, dir, "normal")
	ctx := context.Background()

	service.Touch(ctx, file, true)
	service.mu.Lock()
	client := service.clients[key(normalizePath(dir), "fake")]
	service.mu.Unlock()
	if client == nil {
		t.Fatal("the server did not start")
	}
	// Backdate the start so the death counts as one after a healthy run.
	client.mu.Lock()
	client.started = client.started.Add(-2 * stableUptime)
	client.mu.Unlock()
	client.cmd.Process.Kill()
	eventually(t, "the killed server to be noticed", func() bool { return !client.Alive() })

	writeFile(t, dir, "main.fake", "a BUG\nanother BUG\n")
	service.Touch(ctx, file, true)
	if got := len(service.DiagnosticsFor(file)); got != 2 {
		t.Fatalf("got %d diagnostics after the restart, want 2 from the new server", got)
	}
	if starts := len(logLines(t, log, "start")); starts != 2 {
		t.Fatalf("the server was started %d times, want 2", starts)
	}
}

// The client keeps a bounded number of documents open, closing the least
// recently touched on the server. It used to hold the text of every file
// ever opened and never sent didClose.
func TestOpenDocumentsAreBounded(t *testing.T) {
	dir := t.TempDir()
	service, log := newModeService(t, dir, "normal")
	ctx := context.Background()

	first := writeFile(t, dir, "first.fake", "one\n")
	second := writeFile(t, dir, "second.fake", "two\n")
	third := writeFile(t, dir, "third.fake", "three\n")

	service.Touch(ctx, first, true)
	service.mu.Lock()
	client := service.clients[key(normalizePath(dir), "fake")]
	service.mu.Unlock()
	if client == nil {
		t.Fatal("the server did not start")
	}
	client.mu.Lock()
	client.maxOpen = 2
	client.mu.Unlock()

	service.Touch(ctx, second, true)
	// Touching the first again makes the second the least recently used.
	service.Touch(ctx, first, true)
	service.Touch(ctx, third, true)

	client.mu.Lock()
	open := len(client.files)
	_, secondOpen := client.files[normalizePath(second)]
	client.mu.Unlock()
	if open != 2 || secondOpen {
		t.Fatalf("%d documents open (second still open: %v), want 2 with the least recently used evicted", open, secondOpen)
	}
	eventually(t, "didClose for the evicted document", func() bool {
		closes := logLines(t, log, "close ")
		return len(closes) == 1 && strings.HasSuffix(closes[0], "second.fake")
	})

	// An evicted document is reopened from scratch when touched again.
	changed, err := client.Open(second)
	if err != nil || !changed {
		t.Fatalf("Open of an evicted document = (%v, %v), want it sent to the server again", changed, err)
	}
}

// A server that stops reading its stdin must not hold a file touch forever:
// the write times out, the connection is dropped and the server is treated
// as dead.
func TestWriteToStalledServerTimesOut(t *testing.T) {
	previous := writeTimeout
	writeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { writeTimeout = previous })

	dir := t.TempDir()
	file := writeFile(t, dir, "big.fake", strings.Repeat("x", 4<<20))
	service, _ := newModeService(t, dir, "stop-reading")

	done := make(chan struct{})
	go func() {
		defer close(done)
		service.Touch(context.Background(), file, true)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Touch stayed blocked writing to a server that stopped reading")
	}
	eventually(t, "the stalled server to be dropped", func() bool {
		return len(service.Status()) == 0
	})
}
