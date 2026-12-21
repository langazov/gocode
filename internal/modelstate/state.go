// Package modelstate persists the last-used model: after switching models in
// the interface, restarts resume with it instead of the config default.
//
// The choice is global. It used to be kept per directory, mirroring the
// original, which meant a switch made in one project was forgotten in the
// next: start gocode anywhere else and it was back on the model that
// directory had last seen, or on the default. A model switch is a statement
// about what the user wants to work with, not about a directory.
package modelstate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/langazov/gocode-go/internal/global"
)

type Ref struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
	// Variant is the selected reasoning variant, carried through so a
	// restart resumes the last-used model *and* its variant. Empty means
	// none — the API normalizes the "default" the TUI persists for
	// no-selection before it reaches here.
	Variant string `json:"variant,omitempty"`
}

var mu sync.Mutex

func file() string {
	return filepath.Join(global.Resolve().Data, "model-state.json")
}

// normalize resolves symlinks so the state key is stable regardless of how
// the directory was reached (/var vs /private/var on macOS, tmp symlinks).
func normalize(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

// globalKey holds the last-used model regardless of directory. It cannot
// collide with a directory entry: those are absolute paths.
const globalKey = "*"

// Load returns the last-used model, if any.
//
// dir is consulted only when no global choice has been recorded yet — a state
// file written before the choice became global holds per-directory entries
// alone, and the one for this directory is the best available answer until
// the next switch records a global one.
func Load(dir string) (Ref, bool) {
	dir = normalize(dir)
	mu.Lock()
	defer mu.Unlock()
	data, err := os.ReadFile(file())
	if err != nil {
		return Ref{}, false
	}
	var state map[string]Ref
	if err := json.Unmarshal(data, &state); err != nil {
		return Ref{}, false
	}
	if ref, ok := state[globalKey]; ok && ref.ProviderID != "" && ref.ModelID != "" {
		return ref, true
	}
	ref, ok := state[dir]
	return ref, ok
}

// Save records the last-used model (atomic write). It becomes the model every
// later start resumes with, in any directory; the directory's own entry is
// still written so an older binary reading the same file keeps working.
func Save(dir string, ref Ref) error {
	dir = normalize(dir)
	mu.Lock()
	defer mu.Unlock()
	var state map[string]Ref
	if data, err := os.ReadFile(file()); err == nil {
		json.Unmarshal(data, &state)
	}
	if state == nil {
		state = map[string]Ref{}
	}
	state[dir] = ref
	state[globalKey] = ref
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file()), 0o755); err != nil {
		return err
	}
	tmp := file() + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file())
}
