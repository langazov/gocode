package rag

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/langazov/gocode-go/internal/rag/embed"
	"github.com/langazov/gocode-go/internal/rag/store"
)

// An index that dies part-way must keep what it already embedded. Everything
// used to be embedded first and stored in one Put at the end, so a single
// batch failing — after its retries, an hour into a large repository — left
// the store exactly as it was and the retry paid for every chunk again.
func TestIndexKeepsEmbeddedChunksWhenALaterBatchFails(t *testing.T) {
	ctx := context.Background()
	const files, failFrom = 6, 4

	var requests, embedded atomic.Int64
	var failing atomic.Bool
	failing.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if requests.Add(1) >= failFrom && failing.Load() {
			// 400 is not retried, so the failure is immediate.
			http.Error(w, `{"error":{"message":"quota exhausted"}}`, http.StatusBadRequest)
			return
		}
		embedded.Add(int64(len(req.Input)))
		type item struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		}
		var resp struct {
			Data []item `json:"data"`
		}
		for i, text := range req.Input {
			resp.Data = append(resp.Data, item{Embedding: fakeEmbed(text), Index: i})
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "rag.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root := t.TempDir()
	for i := range files {
		writeFile(t, root, fmt.Sprintf("f%d.md", i), fmt.Sprintf("apple number %d\n", i))
	}

	// One chunk per request, one request at a time: the fourth request is
	// the fourth chunk, and three are already embedded when it fails.
	embedder := embed.New(server.URL, "test-key", "fake-model")
	embedder.BatchSize = 1
	embedder.Concurrency = 1
	idx := &Indexer{Store: s, Embedder: embedder, ProjectID: "p1"}
	opts := IndexOptions{Root: root, ChunkLines: 60, ChunkOverlap: 5}

	_, err = idx.Index(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "quota exhausted") {
		t.Fatalf("expected the embedding failure, got %v", err)
	}
	hashes, err := s.Hashes(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if len(hashes) != failFrom-1 {
		t.Fatalf("%d chunks stored after the failure, want the %d embedded before it", len(hashes), failFrom-1)
	}

	// The retry embeds only what is missing.
	failing.Store(false)
	before := embedded.Load()
	summary, err := idx.Index(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := embedded.Load() - before; got != files-(failFrom-1) {
		t.Errorf("the retry embedded %d chunks, want only the %d still missing", got, files-(failFrom-1))
	}
	if summary.ChunksAdded != files-(failFrom-1) {
		t.Errorf("summary reports %d added, want %d", summary.ChunksAdded, files-(failFrom-1))
	}
	if hashes, _ = s.Hashes(ctx, "p1"); len(hashes) != files {
		t.Errorf("%d chunks stored after the retry, want %d", len(hashes), files)
	}

	// And everything stored is searchable, whichever run stored it.
	search := &Searcher{Store: s, Embedder: embedder, ProjectID: "p1"}
	hits, err := search.Search(ctx, SearchOptions{Query: "apple", K: files})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != files {
		t.Errorf("search returned %d chunks, want %d", len(hits), files)
	}
}
