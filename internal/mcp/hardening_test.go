package mcp

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// crashStarts reads the start times the crashing stdio server logged.
func crashStarts(t *testing.T, log string) []time.Time {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []time.Time
	for _, line := range strings.Fields(string(data)) {
		nanos, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			continue
		}
		out = append(out, time.Unix(0, nanos))
	}
	return out
}

// A server that connects and then crashes must be retried with a growing
// delay. The backoff used to restart from its minimum after every successful
// connect, so such a server was respawned at the minimum interval forever.
func TestCrashLoopingServerBacksOff(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "starts.log")

	svc := NewService(t.TempDir())
	defer svc.Close()
	const minBackoff = 50 * time.Millisecond
	svc.setReconnectBackoff(minBackoff, time.Minute)

	svc.LoadAsync(map[string]ServerConfig{"crashy": {
		Type:        "local",
		Command:     []string{self},
		Environment: map[string]string{stdioServerEnv: stdioServerCrash, stdioServerLogEnv: log},
	}})

	// Four starts are the initial connect and three retries. Each retry
	// doubles the stored delay, and — this being the point — the connects
	// that succeed in between do not put it back.
	const want = 4
	deadline := time.Now().Add(30 * time.Second)
	for len(crashStarts(t, log)) < want {
		if time.Now().After(deadline) {
			t.Fatalf("saw %d starts, want %d", len(crashStarts(t, log)), want)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The stored delay is checked rather than the wall-clock gaps between
	// starts: each gap also holds a spawn and a handshake, whose cost on a
	// loaded machine swamps a backoff short enough to test with.
	svc.mu.RLock()
	delay := svc.reconnectDelay["crashy"]
	svc.mu.RUnlock()
	if delay < 8*minBackoff {
		t.Fatalf("next retry delay = %s after %d starts, want at least %s: the backoff must survive connects that do not last",
			delay, want, 8*minBackoff)
	}
}

// A connection that stayed up earns the minimum delay back; one that did not
// keeps the delay it had reached.
func TestReconnectDelayResetsOnlyAfterStableConnection(t *testing.T) {
	svc := NewService(t.TempDir())
	defer svc.Close()
	svc.setReconnectBackoff(time.Second, 8*time.Second)

	for _, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second} {
		if got := svc.nextReconnectDelay("srv"); got != want {
			t.Fatalf("nextReconnectDelay = %s, want %s", got, want)
		}
	}

	httpServer := newTestMCPServer(t)
	cfg := ServerConfig{Type: "remote", URL: httpServer.URL}
	drop := func() {
		t.Helper()
		if status := svc.Connect(context.Background(), "srv", cfg); status.Status != "connected" {
			t.Fatalf("connect: %+v", status)
		}
		svc.mu.RLock()
		session := svc.conns["srv"].session
		svc.mu.RUnlock()
		session.Close()
		waitForStatus(t, svc, "srv", "failed", 5*time.Second)
	}

	// awaitDelay waits for the reconnect loop a drop starts to take its
	// delay, which stores the doubled value for the attempt after.
	awaitDelay := func(want time.Duration, why string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			svc.mu.RLock()
			got := svc.reconnectDelay["srv"]
			svc.mu.RUnlock()
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("stored delay = %s, want %s: %s", got, want, why)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// Hour-long delays keep the loops parked for the rest of the test, so
	// each stored value is the product of exactly one step.
	svc.setReconnectBackoff(time.Hour, 10*time.Hour)

	// Dropped straight after connecting: the loop continues from the delay
	// already reached (90m, then 180m stored for the next attempt).
	svc.mu.Lock()
	svc.reconnectDelay["srv"] = 90 * time.Minute
	svc.mu.Unlock()
	drop()
	awaitDelay(180*time.Minute, "an immediate drop must keep the delay it had reached")

	// With any uptime counting as stable, the same drop starts over from the
	// minimum (1h, then 2h stored).
	svc.mu.Lock()
	svc.reconnectStableAfter = 0
	svc.reconnectDelay["srv"] = 90 * time.Minute
	svc.mu.Unlock()
	drop()
	awaitDelay(2*time.Hour, "a drop after a stable connection must restart from the minimum")
}

// writeFileAtomic replaces the file whole, keeps it private, and leaves no
// temporary file behind — on success or on failure.
func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.json")
	if err := os.WriteFile(path, []byte(`{"old":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := writeFileAtomic(path, []byte(`{"new":true}`), 0o600); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != `{"new":true}` {
		t.Fatalf("content = %q (%v), want the new document", data, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("mode = %o, want 600: the store holds OAuth tokens", perm)
		}
	}

	// A write that cannot land (the target is a directory) reports the error
	// and cleans up after itself.
	blocked := filepath.Join(dir, "blocked")
	if err := os.MkdirAll(filepath.Join(blocked, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(blocked, []byte("x"), 0o600); err == nil {
		t.Error("writeFileAtomic over a directory returned nil")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Errorf("temporary file %q was left behind", entry.Name())
		}
	}
}

// The credential store goes through the atomic writer: after a write there is
// exactly the store and its lock in the directory, never a stray temp file.
func TestStoreWriteLeavesNoTempFiles(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if err := StoreSet("srv", Entry{ServerURL: "https://example.test", AccessToken: "token"}); err != nil {
		t.Fatal(err)
	}
	if err := StoreSet("srv", Entry{ServerURL: "https://example.test", AccessToken: "rotated"}); err != nil {
		t.Fatal(err)
	}
	entry, ok := StoreGet("srv", "https://example.test")
	if !ok || entry.AccessToken != "rotated" {
		t.Fatalf("StoreGet = %+v, %v; want the rotated token", entry, ok)
	}
	entries, err := os.ReadDir(filepath.Dir(storePath()))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Errorf("temporary file %q was left behind", entry.Name())
		}
	}
}
