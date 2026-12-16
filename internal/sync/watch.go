package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"time"

	"github.com/langazov/gocode-go/internal/global"
)

// The local half of the loops: notice that a synced file changed on disk
// and push it. Polling mtime+size every couple of seconds rather than
// fsnotify keeps this dependency-free and immune to editor atomic-save
// rename dances (the new file's mtime is what we compare).

// WatchInterval is how often the watcher looks at the files.
const WatchInterval = 2 * time.Second

const (
	// watchMaxBackoff caps how long a failing push waits before its next
	// attempt. Retrying on every tick would send a request every two seconds
	// for as long as the machine is offline.
	watchMaxBackoff = 2 * time.Minute
	// watchLogInterval is the least time between two log lines about the
	// same run of failures: a laptop offline overnight should leave a
	// handful of lines in the log, not thousands.
	watchLogInterval = 15 * time.Minute
)

// snapshot is one observation of the watched files.
type snapshot map[string]string

// watchTargets returns the file paths the watcher cares about, keyed by
// bundle key for the change comparison.
func (m *Manager) watchTargets() map[string]string {
	targets := map[string]string{}
	if path, found := m.Paths.GlobalConfigPath(); found {
		targets[KeyGlobal] = path
	} else {
		// Watch the default path too: creating it is a change worth pushing.
		targets[KeyGlobal] = path
	}
	targets[KeyTheme] = m.Paths.ThemePath()
	return targets
}

// observe hashes the watched files ("" for missing ones).
func (m *Manager) observe() snapshot {
	targets := m.watchTargets()
	out := make(snapshot, len(targets))
	for key, path := range targets {
		data, err := os.ReadFile(path)
		if err != nil {
			out[key] = ""
			continue
		}
		sum := sha256.Sum256(data)
		out[key] = hex.EncodeToString(sum[:])
	}
	return out
}

// localWatcher is WatchLocal's state between ticks, split from the loop so
// the retry behaviour can be driven by a test without waiting on a ticker.
type localWatcher struct {
	manager *Manager
	// pushed is the last observation known to be on the server (or, at
	// start, the files as the watcher found them). It only advances when a
	// push succeeds, which is what makes a failed push come round again.
	pushed snapshot
	// failures counts consecutive failed pushes; retryAt is when the next
	// attempt is due and loggedAt when a failure was last written to the log.
	failures int
	retryAt  time.Time
	loggedAt time.Time
	// logf is global.LogBackground outside tests. Never stderr: this runs
	// while the TUI owns the terminal.
	logf func(format string, args ...any)
}

func newLocalWatcher(m *Manager) *localWatcher {
	return &localWatcher{manager: m, pushed: m.observe(), logf: global.LogBackground}
}

// tick is one look at the files: push if they differ from what was last
// pushed and no backoff is in force.
func (w *localWatcher) tick(ctx context.Context, now time.Time) {
	if state, err := LoadState(w.manager.StateDir); err != nil || !state.IsEnabled() {
		return
	}
	current := w.manager.observe()
	changed := len(current) != len(w.pushed)
	for key, hash := range current {
		if w.pushed[key] != hash {
			changed = true
			break
		}
	}
	if !changed {
		// Covers an edit that was reverted while its push was failing:
		// there is nothing left to send, so nothing left to retry.
		w.failures = 0
		w.retryAt = time.Time{}
		return
	}
	if now.Before(w.retryAt) {
		return
	}
	// A pull just wrote these files; the state hashes match the new
	// content, so this push is a no-op by design (Push compares
	// content hashes before sealing). Pushing anyway is harmless —
	// the optimistic lock keeps the revision honest.
	pushCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err := w.manager.Push(pushCtx)
	cancel()
	if err != nil {
		// The observation is deliberately not recorded. Recording it before
		// the push, as this loop once did, meant a push that failed — the
		// network down for a moment, a revision conflict the poll loop had
		// not yet pulled — was never tried again: the edit stayed on this
		// machine until the user happened to edit the file a second time.
		w.failures++
		w.retryAt = now.Add(watchBackoff(w.failures))
		if ctx.Err() == nil && (w.failures == 1 || now.Sub(w.loggedAt) >= watchLogInterval) {
			w.loggedAt = now
			w.logf("sync: push failed (attempt %d, will retry): %v", w.failures, err)
		}
		return
	}
	if w.failures > 0 {
		w.logf("sync: push succeeded after %d failed attempts", w.failures)
	}
	w.pushed = current
	w.failures = 0
	w.retryAt = time.Time{}
}

// watchBackoff is the wait after the nth consecutive failure: one interval,
// doubling, capped.
func watchBackoff(failures int) time.Duration {
	delay := WatchInterval
	for i := 1; i < failures && delay < watchMaxBackoff; i++ {
		delay *= 2
	}
	return min(delay, watchMaxBackoff)
}

// WatchLocal runs the push loop until ctx is done. It is the caller's job
// to start it only when sync is enabled and an account exists.
func (m *Manager) WatchLocal(ctx context.Context) {
	watcher := newLocalWatcher(m)
	ticker := time.NewTicker(WatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			watcher.tick(ctx, now)
		}
	}
}
