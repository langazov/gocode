package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/langazov/gocode-go/internal/gocoder"
)

// flakyRemote fails PutSettings while failing is set, then passes through.
type flakyRemote struct {
	Remote
	failing bool
	puts    int
}

func (f *flakyRemote) PutSettings(ctx context.Context, bearer, deviceID, envelope string, baseRevision int64, device string) (*gocoder.SettingsDoc, error) {
	f.puts++
	if f.failing {
		return nil, errors.New("network unreachable")
	}
	return f.Remote.PutSettings(ctx, bearer, deviceID, envelope, baseRevision, device)
}

func watchFixture(t *testing.T) (*env, *flakyRemote, *localWatcher, *[]string) {
	t.Helper()
	e := newEnv(t)
	e.prime(t, "pw")
	e.writeGlobal(t, `{"model":"a"}`)
	remote := &flakyRemote{Remote: e.manager.Remote}
	e.manager.Remote = remote
	watcher := newLocalWatcher(e.manager)
	var logs []string
	watcher.logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	return e, remote, watcher, &logs
}

// An edit whose push failed has to be pushed once the push can succeed. The
// loop used to record the new file state before pushing and drop the error,
// so the edit stayed local until the file was edited again.
func TestWatchRetriesAFailedPush(t *testing.T) {
	e, remote, watcher, _ := watchFixture(t)
	ctx := context.Background()
	now := time.Now()

	watcher.tick(ctx, now)
	if remote.puts != 0 {
		t.Fatalf("an unchanged file was pushed %d times", remote.puts)
	}

	e.writeGlobal(t, `{"model":"b"}`)
	remote.failing = true
	watcher.tick(ctx, now)
	if remote.puts != 1 {
		t.Fatalf("the edit was not pushed: %d puts", remote.puts)
	}
	if e.server.doc(e.deviceID) != nil {
		t.Fatal("the failing push reached the server")
	}

	// The network comes back. No further edit happens.
	remote.failing = false
	now = now.Add(watchBackoff(1))
	watcher.tick(ctx, now)
	if remote.puts != 2 {
		t.Fatalf("the failed push was not retried: %d puts", remote.puts)
	}
	if doc := e.server.doc(e.deviceID); doc == nil || doc.revision != 1 {
		t.Fatalf("the edit never reached the server: %+v", doc)
	}

	// Once pushed, it is not pushed again.
	watcher.tick(ctx, now.Add(time.Hour))
	if remote.puts != 2 {
		t.Fatalf("a pushed edit was pushed again: %d puts", remote.puts)
	}
}

// A machine that is offline for hours must not send a request every tick or
// write a log line for each one.
func TestWatchBacksOffAndLogsSparingly(t *testing.T) {
	e, remote, watcher, logs := watchFixture(t)
	ctx := context.Background()
	start := time.Now()

	e.writeGlobal(t, `{"model":"b"}`)
	remote.failing = true
	ticks := 0
	for now := start; now.Sub(start) < 2*time.Hour; now = now.Add(WatchInterval) {
		watcher.tick(ctx, now)
		ticks++
	}

	// Steady state is one attempt per watchMaxBackoff, plus the few quick
	// ones while the delay was still doubling.
	if most := int(2*time.Hour/watchMaxBackoff) + 10; remote.puts > most {
		t.Errorf("%d push attempts over %d ticks, want at most %d", remote.puts, ticks, most)
	}
	if remote.puts < 30 {
		t.Errorf("only %d attempts in two hours: the retry has all but stopped", remote.puts)
	}
	if most := int(2*time.Hour/watchLogInterval) + 1; len(*logs) == 0 || len(*logs) > most {
		t.Errorf("%d log lines for %d failures, want between 1 and %d", len(*logs), remote.puts, most)
	}
	if len(*logs) > 0 && !strings.Contains((*logs)[0], "network unreachable") {
		t.Errorf("the log line does not carry the cause: %q", (*logs)[0])
	}

	remote.failing = false
	watcher.tick(ctx, start.Add(3*time.Hour))
	if doc := e.server.doc(e.deviceID); doc == nil {
		t.Fatal("the edit was not pushed once the failure cleared")
	}
	if last := (*logs)[len(*logs)-1]; !strings.Contains(last, "succeeded after") {
		t.Errorf("recovery was not logged: %q", last)
	}
}

func TestWatchBackoffIsCapped(t *testing.T) {
	if got := watchBackoff(1); got != WatchInterval {
		t.Errorf("first retry after %s, want %s", got, WatchInterval)
	}
	if got := watchBackoff(3); got != 4*WatchInterval {
		t.Errorf("third retry after %s, want %s", got, 4*WatchInterval)
	}
	for _, failures := range []int{10, 64, 100000} {
		if got := watchBackoff(failures); got != watchMaxBackoff {
			t.Errorf("retry %d after %s, want the cap %s", failures, got, watchMaxBackoff)
		}
	}
}
