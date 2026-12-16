package lsp

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/langazov/gocode-go/internal/config"
	"github.com/langazov/gocode-go/internal/global"
)

// Status is one connected server, as the status view and sidebar show it.
type Status struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Root   string `json:"root"`
	Status string `json:"status"`
}

// Service owns the running language servers for a working directory. It ports
// the LSP service in packages/opencode/src/lsp/lsp.ts.
//
// The zero value is not usable; construct with New. A nil *Service is safe to
// call every method on and does nothing, so callers that have LSP disabled do
// not need to branch.
type Service struct {
	directory string
	servers   []Server
	enabled   bool

	mu      sync.Mutex
	clients map[string]*Client // keyed by root + "\x00" + serverID
	// broken records servers that failed to start or died right after
	// starting, so a doomed spawn is not repeated on every file touch. An
	// entry bars the server only until its retry time: see brokenState.
	broken map[string]*brokenState
	// now is the clock, replaceable in tests; time.Now when nil.
	now func() time.Time
	// spawning deduplicates concurrent spawns of the same server: several
	// tools touching files at once must not race to start N copies.
	spawning map[string]*sync.WaitGroup
	closed   bool
}

// brokenState is one server's failure record. A failure used to bar the
// server for the life of the process, which was wrong twice over: the cause
// is often temporary (a toolchain mid-install, a project that did not build
// yet, a server that crashed once), and nothing short of restarting gocode
// brought diagnostics back. Each failure instead bars the server until a
// retry time that doubles with every consecutive failure, so a server that
// keeps failing — including one that starts and crashes straight away — is
// retried ever more rarely rather than never or constantly.
type brokenState struct {
	failures int
	until    time.Time
}

const (
	// brokenBaseDelay is the wait after a first failure; it doubles per
	// consecutive failure up to brokenMaxDelay.
	brokenBaseDelay = time.Minute
	brokenMaxDelay  = 15 * time.Minute
	// stableUptime is how long a server must have run for its death to count
	// as a one-off rather than as another failed start.
	stableUptime = time.Minute
)

func (s *Service) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// markBrokenLocked records one more consecutive failure for id and returns
// how long the server is barred for. The caller holds s.mu.
func (s *Service) markBrokenLocked(id string) time.Duration {
	state := s.broken[id]
	if state == nil {
		state = &brokenState{}
		s.broken[id] = state
	}
	state.failures++
	delay := brokenMaxDelay
	// The shift is bounded so a long run of failures cannot overflow it.
	if state.failures <= 5 {
		delay = min(brokenBaseDelay<<(state.failures-1), brokenMaxDelay)
	}
	state.until = s.clock().Add(delay)
	return delay
}

// brokenLocked reports whether id is currently barred from starting.
func (s *Service) brokenLocked(id string) bool {
	state := s.broken[id]
	return state != nil && s.clock().Before(state.until)
}

// dropDeadLocked removes a client whose server has gone away, so the next
// file that needs it starts a fresh one instead of talking to a corpse that
// still shows as connected. The caller holds s.mu.
//
// A server that died soon after starting goes through the same bar-and-retry
// path as one that failed to start: otherwise every file touch would respawn
// a server that crashes on its first request, as fast as tools can run.
func (s *Service) dropDeadLocked(id string, client *Client) {
	delete(s.clients, id)
	if uptime := client.uptime(); uptime < stableUptime {
		delay := s.markBrokenLocked(id)
		global.LogBackground("lsp: %s in %s exited %s after starting; not restarting it for %s",
			client.ServerID, client.Root, uptime.Round(time.Millisecond), delay)
		return
	}
	// It ran properly before dying, so earlier failures say nothing about
	// the next start.
	delete(s.broken, id)
	global.LogBackground("lsp: %s in %s exited; it restarts on the next file that needs it", client.ServerID, client.Root)
}

// reapDeadLocked drops every dead client. The read paths call it so a crashed
// server stops being listed as connected without waiting for a file touch.
func (s *Service) reapDeadLocked() {
	for id, client := range s.clients {
		if !client.Alive() {
			s.dropDeadLocked(id, client)
		}
	}
}

// New builds the service from config, porting the server assembly in
// LSP.state: all built-ins unless `lsp` is false, then per-server config
// overrides and disables.
func New(directory string, cfg *config.Config) *Service {
	service := &Service{
		directory: normalizePath(directory),
		clients:   map[string]*Client{},
		broken:    map[string]*brokenState{},
		spawning:  map[string]*sync.WaitGroup{},
		enabled:   true,
	}

	if cfg != nil && cfg.LSP.Disabled() {
		service.enabled = false
		global.LogBackground("lsp: all language servers are disabled by config")
		return service
	}

	byID := map[string]Server{}
	order := []string{}
	for _, server := range builtinServers {
		byID[server.ID] = server
		order = append(order, server.ID)
	}

	if cfg != nil {
		for id, entry := range cfg.LSP.Servers() {
			existing, known := byID[id]
			if entry.Disabled {
				delete(byID, id)
				continue
			}
			if !known {
				existing = Server{ID: id}
				order = append(order, id)
			}
			if len(entry.Command) > 0 {
				existing.Command = entry.Command
			}
			if len(entry.Extensions) > 0 {
				existing.Extensions = entry.Extensions
			}
			if len(entry.Env) > 0 {
				existing.Env = entry.Env
			}
			if len(entry.Initialization) > 0 {
				existing.Initialization = entry.Initialization
			}
			// A configured server names its own command, so it is not held to
			// the built-in root markers: the working directory is the root
			// unless it inherited markers from a built-in of the same name.
			byID[id] = existing
		}
	}

	for _, id := range order {
		if server, ok := byID[id]; ok {
			service.servers = append(service.servers, server)
		}
	}
	return service
}

// Enabled reports whether any server may run.
func (s *Service) Enabled() bool { return s != nil && s.enabled }

// key identifies a client by root and server.
func key(root, serverID string) string { return root + "\x00" + serverID }

// clientsFor returns the running servers that handle a file, starting any that
// are not running yet.
func (s *Service) clientsFor(ctx context.Context, file string) []*Client {
	if s == nil || !s.enabled {
		return nil
	}
	file = normalizePath(file)
	// A file outside the working directory is not this instance's business,
	// porting the containsPath guard in getClients.
	if !containsPath(s.directory, file) {
		return nil
	}

	var out []*Client
	for _, server := range s.servers {
		if !server.Handles(file) {
			continue
		}
		root, ok := server.Root(file, s.directory)
		if !ok {
			continue
		}
		if client := s.ensureClient(ctx, server, root); client != nil {
			out = append(out, client)
		}
	}
	return out
}

// ensureClient returns the running client for a server/root, spawning it if
// needed, replacing one that has died, and remembering failures for a while.
func (s *Service) ensureClient(ctx context.Context, server Server, root string) *Client {
	id := key(root, server.ID)

	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil
		}
		if client, ok := s.clients[id]; ok {
			if client.Alive() {
				s.mu.Unlock()
				return client
			}
			s.dropDeadLocked(id, client)
		}
		if s.brokenLocked(id) {
			s.mu.Unlock()
			return nil
		}
		if wait, ok := s.spawning[id]; ok {
			// Someone else is starting it; wait and re-check rather than
			// starting a second copy.
			s.mu.Unlock()
			wait.Wait()
			continue
		}
		wait := &sync.WaitGroup{}
		wait.Add(1)
		s.spawning[id] = wait
		s.mu.Unlock()

		client := s.spawn(ctx, server, root)

		s.mu.Lock()
		delete(s.spawning, id)
		if client == nil {
			// A start abandoned because the caller's context ended — the
			// user interrupting a turn during a slow initialize — is not a
			// verdict on the server, and remembering it as one disabled the
			// language for the rest of the session.
			if ctx.Err() == nil {
				s.markBrokenLocked(id)
			}
		} else if s.closed {
			s.mu.Unlock()
			wait.Done()
			client.Close()
			return nil
		} else {
			s.clients[id] = client
		}
		s.mu.Unlock()
		wait.Done()
		return client
	}
}

func (s *Service) spawn(ctx context.Context, server Server, root string) *Client {
	if !server.Available() {
		// Not an error worth surfacing: most projects have most servers
		// uninstalled, and the registry is deliberately broad.
		return nil
	}
	client, err := Spawn(ctx, server.ID, root, server.Command, server.Env, server.Initialization)
	if err != nil {
		global.LogBackground("lsp: %s failed to start in %s: %v", server.ID, root, err)
		return nil
	}
	global.LogBackground("lsp: %s started in %s", server.ID, root)
	return client
}

// Touch tells every server that handles the file to reload it. With wait set,
// it also waits for diagnostics — what the edit and write tools want, so the
// problems they caused are reported in the same turn.
func (s *Service) Touch(ctx context.Context, file string, wait bool) {
	clients := s.clientsFor(ctx, file)
	if len(clients) == 0 {
		return
	}
	var group sync.WaitGroup
	for _, client := range clients {
		client := client
		group.Add(1)
		go func() {
			defer group.Done()
			// Snapshot before notifying: a server can publish before Open even
			// returns, and that publish is the one being waited for.
			seq := client.PublishSeq(file)
			changed, err := client.Open(file)
			if err != nil {
				return
			}
			// Nothing was sent, so nothing new will be published and the
			// diagnostics already held are current.
			if wait && changed {
				client.WaitForDiagnostics(ctx, file, seq)
			}
		}()
	}
	group.Wait()
}

// DocumentSymbols asks every server that handles file for its symbol tree,
// opening the file first so a server that requires an open document before
// answering gets one (the same flow Touch uses). The first non-empty result
// wins: two servers rarely cover the same extension, and when they do
// (pyright + ruff on .py) only one implements documentSymbol meaningfully —
// there is no useful way to merge two servers' outlines of the same file.
//
// A nil *Service, LSP disabled, or no server installed for this file's
// language all return (nil, nil) rather than an error: "no symbols" is the
// normal case a caller falls back from, not a failure.
func (s *Service) DocumentSymbols(ctx context.Context, file string) ([]DocumentSymbol, error) {
	if s == nil {
		return nil, nil
	}
	clients := s.clientsFor(ctx, file)
	var lastErr error
	for _, client := range clients {
		if _, err := client.Open(file); err != nil {
			lastErr = err
			continue
		}
		symbols, err := client.DocumentSymbols(ctx, file)
		if err != nil {
			lastErr = err
			continue
		}
		if len(symbols) > 0 {
			return symbols, nil
		}
	}
	return nil, lastErr
}

// Diagnostics returns everything every running server has published, keyed by
// absolute path.
func (s *Service) Diagnostics() map[string][]Diagnostic {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.reapDeadLocked()
	clients := make([]*Client, 0, len(s.clients))
	for _, client := range s.clients {
		clients = append(clients, client)
	}
	s.mu.Unlock()

	out := map[string][]Diagnostic{}
	for _, client := range clients {
		for path, items := range client.Diagnostics() {
			out[path] = append(out[path], items...)
		}
	}
	return out
}

// DiagnosticsFor returns the diagnostics for one file across every server.
func (s *Service) DiagnosticsFor(file string) []Diagnostic {
	if s == nil {
		return nil
	}
	file = normalizePath(file)
	s.mu.Lock()
	s.reapDeadLocked()
	clients := make([]*Client, 0, len(s.clients))
	for _, client := range s.clients {
		clients = append(clients, client)
	}
	s.mu.Unlock()

	var out []Diagnostic
	for _, client := range clients {
		out = append(out, client.DiagnosticsFor(file)...)
	}
	return dedupe(out)
}

// dedupe drops repeats, which happen when two servers cover one language
// (pyright and ruff both on .py). Ported from dedupeDiagnostics in client.ts.
func dedupe(items []Diagnostic) []Diagnostic {
	seen := map[string]bool{}
	out := make([]Diagnostic, 0, len(items))
	for _, item := range items {
		id := item.Message + "\x00" + item.Source + "\x00" +
			itoa(item.Range.Start.Line) + ":" + itoa(item.Range.Start.Character) + "\x00" + itoa(item.Severity)
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, item)
	}
	return out
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	var digits []byte
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	if negative {
		return "-" + string(digits)
	}
	return string(digits)
}

// Status lists the connected servers, for the sidebar and status view.
func (s *Service) Status() []Status {
	if s == nil || !s.enabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reapDeadLocked()

	out := make([]Status, 0, len(s.clients))
	for _, client := range s.clients {
		root, err := filepath.Rel(s.directory, client.Root)
		if err != nil || root == "" {
			root = "."
		}
		out = append(out, Status{
			ID:     client.ServerID,
			Name:   client.ServerID,
			Root:   root,
			Status: "connected",
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Available lists the servers that could start here: installed, and matching
// something in the tree. Used to tell "no server is installed" apart from "no
// file has been read yet", which the sidebar needs to word its message.
func (s *Service) Available() []string {
	if s == nil || !s.enabled {
		return nil
	}
	var out []string
	for _, server := range s.servers {
		if server.Available() {
			out = append(out, server.ID)
		}
	}
	sort.Strings(out)
	return out
}

// Shutdown stops every running server.
func (s *Service) Shutdown() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	clients := make([]*Client, 0, len(s.clients))
	for _, client := range s.clients {
		clients = append(clients, client)
	}
	s.clients = map[string]*Client{}
	s.mu.Unlock()

	var group sync.WaitGroup
	for _, client := range clients {
		client := client
		group.Add(1)
		go func() {
			defer group.Done()
			client.Close()
		}()
	}
	group.Wait()
}

// containsPath reports whether file sits inside directory.
func containsPath(directory, file string) bool {
	rel, err := filepath.Rel(directory, file)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Explanation is why one server did or did not start for a file.
type Explanation struct {
	ServerID string
	// Handles is false when the server does not claim this file's extension.
	Handles bool
	// Installed is false when the command is not on PATH — the most common
	// reason nothing starts, and the one that is otherwise invisible.
	Installed bool
	// Command is the argv, so a PATH problem names the binary being looked for.
	Command string
	// Root is where it would run, empty when a strict server found no marker.
	Root string
	// Running is true when a client is connected for this server and root.
	Running bool
	// Broken is true when a start failed, or the server died right after
	// starting, and it is not due to be retried yet.
	Broken bool
}

// Diagnose explains, for one file, what each server would do. It answers the
// question the sidebar cannot: not "is a server running" but "why isn't one".
//
// Nothing here starts a server; it is pure inspection.
func (s *Service) Diagnose(file string) []Explanation {
	if s == nil || !s.enabled {
		return nil
	}
	file = normalizePath(file)

	s.mu.Lock()
	s.reapDeadLocked()
	running := make(map[string]bool, len(s.clients))
	for id := range s.clients {
		running[id] = true
	}
	broken := make(map[string]bool, len(s.broken))
	for id := range s.broken {
		broken[id] = s.brokenLocked(id)
	}
	s.mu.Unlock()

	out := make([]Explanation, 0, len(s.servers))
	for _, server := range s.servers {
		explanation := Explanation{
			ServerID:  server.ID,
			Handles:   server.Handles(file),
			Installed: server.Available(),
		}
		if len(server.Command) > 0 {
			explanation.Command = strings.Join(server.Command, " ")
		}
		if root, ok := server.Root(file, s.directory); ok {
			explanation.Root = root
			explanation.Running = running[key(root, server.ID)]
			explanation.Broken = broken[key(root, server.ID)]
		}
		out = append(out, explanation)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServerID < out[j].ServerID })
	return out
}
