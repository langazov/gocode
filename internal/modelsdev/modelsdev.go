package modelsdev

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/langazov/gocode-go/internal/flag"
	"github.com/langazov/gocode-go/internal/flock"
	"github.com/langazov/gocode-go/internal/global"
)

const (
	defaultSource = "https://models.opencode.ai"
	ttl           = 5 * time.Minute
	// maxCatalogBytes bounds the fetched body. The real catalog is a few
	// megabytes; a source that keeps sending is not one, and the whole body
	// is held in memory before it can be judged.
	maxCatalogBytes = 64 << 20
)

var ErrDisabled = errors.New("modelsdev: fetch disabled")

// cacheEntry is the in-memory catalog cache's state. It travels between
// goroutines by value over Service.cache rather than being shared and
// locked, per Go's "share memory by communicating" idiom — see the field
// comment on cache for how that works.
type cacheEntry struct {
	catalog Catalog
	loaded  bool
}

type Service struct {
	Source    string
	Filepath  string
	UserAgent string

	client *http.Client

	// cache holds exactly one cacheEntry at rest (it is created with that
	// one value already sent). Get, Refresh/invalidate and the background
	// refresher coordinate by receiving the entry — taking exclusive
	// ownership of it — acting on it, and sending it back; there is no
	// mutex. A goroutine that is mid-populate() simply hasn't sent the
	// entry back yet, so a concurrent Get on the same Service blocks on the
	// receive until the first one finishes, which gives concurrent
	// first-load callers single-flight behavior for free.
	cache chan cacheEntry
}

// NewWithCatalog returns a service pre-populated with a fixed catalog and no
// source to fetch from, for callers (and tests) that already have one.
func NewWithCatalog(catalog Catalog) *Service {
	s := &Service{cache: make(chan cacheEntry, 1)}
	s.cache <- cacheEntry{catalog: catalog, loaded: true}
	return s
}

func New() *Service {
	source := flag.ModelsUrl()
	if source == "" {
		source = defaultSource
	}
	name := "models.json"
	if source != defaultSource {
		sum := sha1.Sum([]byte(source))
		name = "models-" + hex.EncodeToString(sum[:]) + ".json"
	}
	path := flag.ModelsPath()
	if path == "" {
		path = filepath.Join(global.Resolve().Cache, name)
	}
	s := &Service{
		Source:    source,
		Filepath:  path,
		UserAgent: "gocode/dev/" + flag.Client(),
		client:    &http.Client{Timeout: 10 * time.Second},
		cache:     make(chan cacheEntry, 1),
	}
	s.cache <- cacheEntry{}
	return s
}

// Get returns the catalog, populating it on first call. The result is cached
// for the process lifetime, matching cachedGet in the TypeScript service.
func (s *Service) Get(ctx context.Context) (Catalog, error) {
	entry := <-s.cache
	if entry.loaded {
		s.cache <- entry
		return entry.catalog, nil
	}

	catalog, err := s.populate(ctx)
	if err != nil {
		s.cache <- entry // hand back the same (still-unloaded) entry
		return nil, err
	}
	catalog = s.withSavedContextLimits(catalog)
	s.cache <- cacheEntry{catalog: catalog, loaded: true}
	return catalog, nil
}

// populate resolves the catalog in the same order as populate() in
// packages/core/src/models-dev.ts: disk cache, then the build-time snapshot
// compiled into the binary, then a live fetch.
func (s *Service) populate(ctx context.Context) (Catalog, error) {
	if catalog, ok := s.loadFromDisk(); ok {
		return catalog, nil
	}
	if flag.DisableModelsFetch() {
		// Explicitly offline still means "stale catalog", not "no catalog":
		// without the snapshot there would be no model list at all.
		return snapshotOrEmpty(), nil
	}
	if err := os.MkdirAll(filepath.Dir(s.Filepath), 0o755); err != nil {
		return nil, err
	}
	lock, err := flock.Lock(s.Filepath + ".lock")
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	// Re-check under the lock: another process may have populated the cache.
	if catalog, ok := s.loadFromDisk(); ok {
		return catalog, nil
	}
	catalog, err := s.fetchAndWrite(ctx)
	if err != nil {
		// Offline or unreachable source, or one that answered with something
		// that is not a catalog: fall back to the embedded snapshot so the
		// app still boots with a usable model list, matching the resilience
		// of the TypeScript background refresh.
		//
		// Not stderr: Get() is reached from HTTP handlers, so this can fire
		// while the TUI owns the terminal, where a stray write is painted on
		// top of the rendered frame. See internal/global/diag.go.
		global.LogBackground("modelsdev: fetch failed, using embedded snapshot: %v", err)
		return snapshotOrEmpty(), nil
	}
	return catalog, nil
}

// snapshotOrEmpty degrades to an empty catalog if even the embedded snapshot
// fails to decode — a corrupt build artifact must not stop the app booting,
// since keys still resolve via env vars and auth.json without a catalog.
func snapshotOrEmpty() Catalog {
	catalog, err := Snapshot()
	if err != nil {
		global.LogBackground("modelsdev: embedded snapshot unusable: %v", err)
		return Catalog{}
	}
	return catalog
}

func (s *Service) loadFromDisk() (Catalog, bool) {
	data, err := os.ReadFile(s.Filepath)
	if err != nil {
		return nil, false
	}
	catalog, err := decode(string(data))
	if err != nil {
		// Corrupt cache: drop the file unless the path was explicitly provided.
		if flag.ModelsPath() == "" {
			os.Remove(s.Filepath)
		}
		return nil, false
	}
	return catalog, true
}

// fetchAndWrite fetches the catalog and replaces the disk cache with it. The
// body is decoded before anything is written: a 200 is not proof of a
// catalog. A captive portal's sign-in page, a proxy's error page or a
// truncated download all arrive with a success status, and writing one of
// those over the cache destroyed a good catalog — the next start found the
// file undecodable, deleted it, fetched the same page again and failed with
// a decode error instead of a model list.
func (s *Service) fetchAndWrite(ctx context.Context) (Catalog, error) {
	text, err := s.fetch(ctx)
	if err != nil {
		return nil, err
	}
	catalog, err := decode(text)
	if err != nil {
		return nil, fmt.Errorf("modelsdev: %s/api.json is not a catalog: %w", s.Source, err)
	}
	if len(catalog) == 0 {
		// `{}` and `null` decode cleanly into a catalog of nothing. Keeping
		// whatever is cached beats replacing it with no providers at all.
		return nil, fmt.Errorf("modelsdev: %s/api.json is an empty catalog", s.Source)
	}
	temp := fmt.Sprintf("%s.%d.%d.tmp", s.Filepath, os.Getpid(), time.Now().UnixNano())
	if err := os.MkdirAll(filepath.Dir(s.Filepath), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(temp, []byte(text), 0o644); err != nil {
		os.Remove(temp)
		return nil, err
	}
	if err := os.Rename(temp, s.Filepath); err != nil {
		os.Remove(temp)
		return nil, err
	}
	return catalog, nil
}

func (s *Service) fetch(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.Source+"/api.json", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", s.UserAgent)
	res, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fmt.Errorf("modelsdev: fetch %s/api.json: status %d", s.Source, res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxCatalogBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxCatalogBytes {
		return "", fmt.Errorf("modelsdev: fetch %s/api.json: body exceeds %d bytes", s.Source, maxCatalogBytes)
	}
	return string(body), nil
}

// Refresh re-fetches the catalog when the cache file is older than the TTL.
func (s *Service) Refresh(ctx context.Context, force bool) error {
	if !force && s.fresh() {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.Filepath), 0o755); err != nil {
		return err
	}
	lock, err := flock.Lock(s.Filepath + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	if !force && s.fresh() {
		return nil
	}
	if _, err := s.fetchAndWrite(ctx); err != nil {
		return err
	}
	s.invalidate()
	return nil
}

// invalidate marks the in-memory cache stale after a successful on-disk
// refresh, via the same channel handoff Get uses: take the entry, send back
// an empty (unloaded) one. The next Get then re-populates from the file
// Refresh just wrote instead of serving what it had cached before.
func (s *Service) invalidate() {
	<-s.cache
	s.cache <- cacheEntry{}
}

func (s *Service) fresh() bool {
	info, err := os.Stat(s.Filepath)
	if err != nil {
		return false
	}
	return time.Since(info.ModTime()) < ttl
}

// StartBackgroundRefresh mirrors packages/core/src/models-dev.ts's
// `refresh().pipe(Effect.repeat(Schedule.spaced("60 minutes")))`: Effect's
// `repeat` runs the effect once immediately and only then starts spacing
// further runs, so the very first refresh happens at process start, not an
// hour into it. A time.Ticker has no equivalent first tick, so without this
// every gocode start used whatever was already on disk — even days-stale —
// until a session happened to stay open for 60 minutes.
//
// Refresh itself still no-ops when the on-disk cache is within the 5-minute
// TTL (see fresh()), so this costs a network round trip only when the
// catalog actually needs it.
func (s *Service) StartBackgroundRefresh(ctx context.Context) {
	if flag.DisableModelsFetch() {
		return
	}
	go func() {
		if err := s.Refresh(ctx, false); err != nil && !errors.Is(err, context.Canceled) {
			global.LogBackground("modelsdev: startup refresh failed: %v", err)
		}
		ticker := time.NewTicker(60 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.Refresh(ctx, false); err != nil && !errors.Is(err, context.Canceled) {
					global.LogBackground("modelsdev: background refresh failed: %v", err)
				}
			}
		}
	}()
}

func decode(text string) (Catalog, error) {
	var catalog Catalog
	if err := json.Unmarshal([]byte(text), &catalog); err != nil {
		return nil, fmt.Errorf("modelsdev: decode: %w", err)
	}
	return catalog, nil
}
