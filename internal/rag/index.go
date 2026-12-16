// Package rag orchestrates chunking, embedding, and storage into the two
// operations the plugin's tools expose: (re)indexing a directory and
// searching it. The three lower-level packages (chunk, embed, store) stay
// independently testable; this package is the thin glue between them.
package rag

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/langazov/gocode-go/internal/rag/chunk"
	"github.com/langazov/gocode-go/internal/rag/embed"
	"github.com/langazov/gocode-go/internal/rag/store"
)

// IndexOptions configures one indexing pass.
type IndexOptions struct {
	// Root is the absolute directory to walk.
	Root string
	// Scope is Root's project-root-relative path (slash-separated, no
	// leading/trailing slash). Empty means Root is the project root itself,
	// i.e. a whole-project index. Set it when Root is a subdirectory being
	// indexed on its own, so chunk paths/IDs come out identical to what a
	// whole-project walk would produce, and so the stale-chunk diff only
	// considers chunks already stored under that subtree — otherwise every
	// chunk from the rest of the project would look stale and get deleted.
	Scope string
	// Base is the project root, for loading ancestor .gitignore/.ignore
	// files down through Root when Root is a scoped subdirectory — otherwise
	// a scoped reindex would miss exclusions declared above it. Empty means
	// "same as Root," the right default for a whole-project index.
	Base string
	// DisableGitignore turns off .gitignore/.ignore handling entirely.
	DisableGitignore bool
	// Force re-embeds every chunk even if its content hash matches what is
	// already stored — useful after switching embedding models.
	Force        bool
	Include      []string
	Exclude      []string
	ChunkLines   int
	ChunkOverlap int
	// Progress, when set, is called as indexing moves through its stages:
	// "walking" (done=total=0 — the walk itself isn't incremental), then
	// "embedding" (done/total updating live as batches complete — see
	// embed.Client.EmbedWithProgress) interleaved with "storing" (done =
	// records written so far) each time a group of batches is persisted, and
	// a final "storing" with done=total=records written. Nil is the
	// zero-cost default; a caller driving a background
	// job's status (see cmd/rag-plugin's job registry) is the intended user,
	// not routine indexing.
	Progress func(stage string, done, total int)
}

// reportProgress is a nil-safe call to opts.Progress, so every call site
// below doesn't need its own nil check.
func (o IndexOptions) reportProgress(stage string, done, total int) {
	if o.Progress != nil {
		o.Progress(stage, done, total)
	}
}

// IndexSummary reports what one Index call changed.
type IndexSummary struct {
	FilesScanned  int `json:"filesScanned"`
	ChunksAdded   int `json:"chunksAdded"`
	ChunksUpdated int `json:"chunksUpdated"`
	ChunksRemoved int `json:"chunksRemoved"`
}

// String renders the summary as the tool's JSON output text. Marshal cannot
// fail on this all-int struct, so there is no fallback path to keep in sync.
func (s IndexSummary) String() string {
	data, _ := json.Marshal(s)
	return string(data)
}

// Indexer ties chunking, embedding, and storage together for one project.
type Indexer struct {
	Store     *store.Store
	Embedder  *embed.Client
	ProjectID string
	// LSP, when set, is passed through to chunk.Walk for syntax-aware
	// splitting; nil (the zero value) means every file uses the
	// language-agnostic sliding window, unchanged from before this field
	// existed.
	LSP chunk.SymbolResolver
}

// flushSize is how many chunks are embedded between writes to the store: one
// full round of the embedder's concurrent batches. Smaller would idle some
// of that concurrency on every round; larger only raises what a failure
// costs.
func (idx *Indexer) flushSize() int {
	batch := idx.Embedder.BatchSize
	if batch <= 0 {
		batch = embed.DefaultBatchSize
	}
	concurrency := idx.Embedder.Concurrency
	if concurrency <= 0 {
		concurrency = embed.DefaultConcurrency
	}
	return batch * concurrency
}

// Index (re)indexes opts.Root: walks and chunks the tree, embeds only chunks
// whose content changed since the last index (or every chunk if opts.Force),
// and removes chunks that no longer exist — whether their file was deleted,
// no longer matches the include/exclude filters, or its line count shifted
// enough to change which chunk IDs its windows produce.
//
// Diffing is entirely ID-based (existing chunk IDs vs. the fresh walk's IDs)
// rather than path-based: a chunk ID already encodes (path, start, end), so
// this one comparison naturally covers "file deleted," "file excluded," and
// "file shrank/grew enough to shift window boundaries" without three separate
// code paths. When opts.Scope is set, both sides of that comparison are
// restricted to the scoped subtree, so indexing one subdirectory never marks
// the rest of the project's chunks stale.
func (idx *Indexer) Index(ctx context.Context, opts IndexOptions) (IndexSummary, error) {
	opts.reportProgress("walking", 0, 0)
	chunks, err := chunk.Walk(ctx, opts.Root, chunk.Options{
		Include:          opts.Include,
		Exclude:          opts.Exclude,
		Lines:            opts.ChunkLines,
		Overlap:          opts.ChunkOverlap,
		LSP:              idx.LSP,
		PathPrefix:       opts.Scope,
		DisableGitignore: opts.DisableGitignore,
		IgnoreBase:       opts.Base,
	})
	if err != nil {
		return IndexSummary{}, fmt.Errorf("rag: walk %s: %w", opts.Root, err)
	}

	existingHashes, err := idx.Store.HashesUnderPath(ctx, idx.ProjectID, opts.Scope)
	if err != nil {
		return IndexSummary{}, fmt.Errorf("rag: load existing hashes: %w", err)
	}

	var summary IndexSummary
	seenPaths := map[string]bool{}
	seenIDs := map[string]bool{}
	var toEmbed []chunk.Chunk
	for _, c := range chunks {
		seenPaths[c.Path] = true
		seenIDs[c.ID] = true
		oldHash, existed := existingHashes[c.ID]
		if opts.Force || !existed || oldHash != c.ContentHash {
			toEmbed = append(toEmbed, c)
			if existed {
				summary.ChunksUpdated++
			} else {
				summary.ChunksAdded++
			}
		}
	}
	summary.FilesScanned = len(seenPaths)

	var staleIDs []string
	for id := range existingHashes {
		if !seenIDs[id] {
			staleIDs = append(staleIDs, id)
		}
	}
	summary.ChunksRemoved = len(staleIDs)

	// Embed and store one group at a time rather than everything and then
	// everything. Embedding is the slow, metered half of an index, and with
	// a single Put at the very end one batch failing after its retries — a
	// rate limit that outlasted the backoff, the network dropping an hour
	// in — threw away every vector already paid for: nothing had reached
	// the store, so the retry started again from the first chunk. A stored
	// chunk's hash is in the manifest, which is exactly what the diff above
	// reads, so now a retry embeds only what the failed run did not get to.
	group := idx.flushSize()
	stored := 0
	now := time.Now().Unix()
	for start := 0; start < len(toEmbed); start += group {
		part := toEmbed[start:min(start+group, len(toEmbed))]
		if start == 0 {
			opts.reportProgress("embedding", 0, len(toEmbed))
		}
		texts := make([]string, len(part))
		for i, c := range part {
			texts[i] = c.Content
		}
		vectors, err := idx.Embedder.EmbedWithProgress(ctx, texts, func(done, _ int) {
			opts.reportProgress("embedding", start+done, len(toEmbed))
		})
		if err != nil {
			return IndexSummary{}, fmt.Errorf("rag: embed %d chunks (%d stored before the failure and kept): %w", len(toEmbed), stored, err)
		}
		// The embedder counts only what it sent, so a group holding a blank
		// chunk would otherwise finish one short of its own size.
		opts.reportProgress("embedding", start+len(part), len(toEmbed))
		records := make([]store.Record, 0, len(part))
		for i, c := range part {
			if vectors[i] == nil {
				// Nothing embeddable in this chunk (blank content — the
				// chunker filters those out, so this is a backstop): storing
				// it vector-less would leave a row no query can ever rank.
				if _, existed := existingHashes[c.ID]; existed {
					summary.ChunksUpdated--
				} else {
					summary.ChunksAdded--
				}
				continue
			}
			records = append(records, store.Record{
				ID:          c.ID,
				ProjectID:   idx.ProjectID,
				Path:        c.Path,
				StartLine:   c.StartLine,
				EndLine:     c.EndLine,
				Content:     c.Content,
				ContentHash: c.ContentHash,
				Embedding:   vectors[i],
				UpdatedAt:   now,
			})
		}
		if len(records) > 0 {
			opts.reportProgress("storing", stored, len(toEmbed))
			if err := idx.Store.Put(ctx, records); err != nil {
				return IndexSummary{}, fmt.Errorf("rag: store %d chunks: %w", len(records), err)
			}
			stored += len(records)
		}
	}
	if stored > 0 {
		opts.reportProgress("storing", stored, stored)
	}

	if len(staleIDs) > 0 {
		if err := idx.Store.DeleteIDs(ctx, idx.ProjectID, staleIDs); err != nil {
			return IndexSummary{}, fmt.Errorf("rag: remove %d stale chunks: %w", len(staleIDs), err)
		}
	}

	return summary, nil
}
