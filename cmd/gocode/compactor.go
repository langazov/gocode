package main

import (
	"os"
	"path/filepath"
	"time"

	"github.com/langazov/gocode-go/internal/db"
	"github.com/langazov/gocode-go/internal/event"
	"github.com/langazov/gocode-go/internal/llm"
	"github.com/langazov/gocode-go/internal/modelsdev"
	"github.com/langazov/gocode-go/internal/session"
)

// newCompactor builds the compactor both the runner (automatic) and the
// session service (/compact) use, so the two cannot drift: the same window
// lookup for sizing the summary request, the same carried-over state.
func newCompactor(bus *event.Bus, provider llm.StreamClient, catalog *modelsdev.Service, database *db.DB) *session.Compactor {
	limits := contextLimitResolver(catalog)
	return &session.Compactor{
		Bus:      bus,
		Provider: provider,
		Settings: session.DefaultCompactionSettings(),
		ContextLimit: func(model session.ModelRef) int {
			if limit, ok := limits(model.ProviderID, model.ID); ok {
				return limit
			}
			return defaultContextLimit
		},
		State: session.TodoState(database),
	}
}

// toolOutputRetention is how long a saved tool output is kept. The model is
// pointed at the file by the result that produced it, so it only has to
// outlive the conversations that might still go back to it. Upstream keeps
// them seven days too.
const toolOutputRetention = 7 * 24 * time.Hour

// pruneToolOutputs deletes saved tool outputs past their retention. It runs
// once at boot, synchronously: it is a directory listing, and a goroutine
// here would be one more thing that may not write to stderr.
func pruneToolOutputs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-toolOutputRetention)
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || info.IsDir() || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}
