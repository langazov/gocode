package builtins

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/langazov/gocode-go/internal/tool"
)

// fileTimes remembers, per session, the modification time each file had when
// the session last read or wrote it. Ports the idea of FileTime in
// packages/opencode/src/file/time.ts.
//
// It exists to stop two kinds of silent damage. A write over a file the model
// never looked at replaces contents it knew nothing about; an edit of a file
// that changed underneath it — the user saved in their editor, a formatter
// ran, another agent got there first — is computed against a version that no
// longer exists. Both used to succeed and report success.
//
// The record is per process. After a restart a session's history may show a
// read this map has forgotten, which is why only the checks that cannot
// misfire on a forgotten read are enforced: see checkFileFresh.
var fileTimes = struct {
	sync.Mutex
	bySession map[string]map[string]time.Time
}{bySession: map[string]map[string]time.Time{}}

// trackedSession returns the session a call belongs to, or "" when the call
// should not be tracked: no session (a bare registry in a test), or a client
// that serves the file itself, where the bytes on disk are not what the tool
// reads or writes and their timestamp says nothing.
func trackedSession(ctx context.Context) string {
	exec, ok := tool.ExecFrom(ctx)
	if !ok || exec.SessionID == "" {
		return ""
	}
	if env := tool.EnvFor(ctx); env != nil && env.FS != nil && (env.FS.CanRead() || env.FS.CanWrite()) {
		return ""
	}
	return exec.SessionID
}

// noteFileSeen records the file's current modification time as known to the
// session. Called after a read, and after the session's own write or edit.
func noteFileSeen(ctx context.Context, path string) {
	sessionID := trackedSession(ctx)
	if sessionID == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	fileTimes.Lock()
	defer fileTimes.Unlock()
	seen := fileTimes.bySession[sessionID]
	if seen == nil {
		seen = map[string]time.Time{}
		fileTimes.bySession[sessionID] = seen
	}
	seen[path] = info.ModTime()
}

// checkFileFresh refuses to change a file the session's picture of is out of
// date. With requireRead, an existing file the session has never read or
// written is refused too — that is the rule for a whole-file overwrite, where
// nothing else ties the new contents to the old. An edit does not need it:
// its oldString has to match the file as it is, which is its own proof.
func checkFileFresh(ctx context.Context, path, display string, requireRead bool) error {
	sessionID := trackedSession(ctx)
	if sessionID == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		// Not there yet: nothing to be stale about.
		return nil
	}
	fileTimes.Lock()
	seenAt, seen := fileTimes.bySession[sessionID][path]
	fileTimes.Unlock()
	if !seen {
		if requireRead {
			return fmt.Errorf("%s already exists and has not been read in this session. Read it first, so its current contents are not overwritten unseen.", display)
		}
		return nil
	}
	if info.ModTime().After(seenAt) {
		return fmt.Errorf("%s has been modified since it was last read (by the user, a formatter, or another command). Read it again before changing it.", display)
	}
	return nil
}
