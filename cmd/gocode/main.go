package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/langazov/gocode-go/internal/agent"
	"github.com/langazov/gocode-go/internal/auth"
	"github.com/langazov/gocode-go/internal/background"
	"github.com/langazov/gocode-go/internal/command"
	"github.com/langazov/gocode-go/internal/config"
	"github.com/langazov/gocode-go/internal/db"
	"github.com/langazov/gocode-go/internal/event"
	"github.com/langazov/gocode-go/internal/flag"
	"github.com/langazov/gocode-go/internal/global"
	"github.com/langazov/gocode-go/internal/installation"
	"github.com/langazov/gocode-go/internal/llm"
	"github.com/langazov/gocode-go/internal/lsp"
	"github.com/langazov/gocode-go/internal/mcp"
	"github.com/langazov/gocode-go/internal/memory"
	// Registers the memory plugin with the native tier. Imported for effect:
	// the plugin registry is populated from init, so the boot wiring's job is
	// only to make sure the package is linked in. See internal/plugin/native.go.
	"github.com/langazov/gocode-go/internal/gocoder"
	_ "github.com/langazov/gocode-go/internal/memoryplugin"
	"github.com/langazov/gocode-go/internal/modelsdev"
	"github.com/langazov/gocode-go/internal/modelstate"
	"github.com/langazov/gocode-go/internal/permission"
	"github.com/langazov/gocode-go/internal/plugin"
	"github.com/langazov/gocode-go/internal/provider"
	"github.com/langazov/gocode-go/internal/question"
	"github.com/langazov/gocode-go/internal/server"
	"github.com/langazov/gocode-go/internal/session"
	"github.com/langazov/gocode-go/internal/skill"
	gocodesync "github.com/langazov/gocode-go/internal/sync"
	"github.com/langazov/gocode-go/internal/tool"
	"github.com/langazov/gocode-go/internal/tool/builtins"
)

func main() {
	os.Exit(runMain(os.Args[1:]))
}

// defaultContextLimit budgets compaction for models the catalog does not
// describe. Known models resolve their real limit through
// ContextLimitResolver instead.
const defaultContextLimit = 200000

// lazyProvider resolves the stream client per request's provider, so model
// switches (session model, dialog picks) always hit the right endpoint with
// the right credentials. Resolution is lazy and cached per provider — but
// only for as long as the credential it was built from is still the one to
// use; see fresh.
type lazyProvider struct {
	config *config.Config

	mu       sync.Mutex
	resolved map[string]resolvedProvider
}

// resolvedProvider is one provider's cached client, or the error resolving it
// produced.
type resolvedProvider struct {
	client llm.StreamClient
	err    error
	at     time.Time
	// credential identifies the stored credential the client was built
	// from. An OAuth access token is baked into the client at resolve time,
	// so when the stored one changes the client is holding a dead token.
	credential string
}

const (
	// providerErrorTTL is how long a failed resolution is remembered. Long
	// enough that a turn's retries do not each repeat it, short enough that
	// a transient failure — or signing in — is picked up without a restart.
	providerErrorTTL = 15 * time.Second
	// providerResolveTimeout bounds one resolution. It runs under the lock
	// every session's request passes through, and its network calls (a token
	// refresh, a model listing) carry no timeout of their own.
	providerResolveTimeout = 45 * time.Second
	// providerRefreshRetry spaces out re-resolutions while a token is inside
	// its refresh window but the refresh keeps failing.
	providerRefreshRetry = 30 * time.Second
)

func newLazyProvider(cfg *config.Config) *lazyProvider {
	return &lazyProvider{
		config:   cfg,
		resolved: map[string]resolvedProvider{},
	}
}

// credentialIdentity reads the provider's stored credential and returns a
// value that changes whenever the credential does, plus whether it is an
// OAuth token due for renewal.
func credentialIdentity(providerID string) (identity string, needsRefresh bool) {
	info, err := auth.Get(providerID)
	if err != nil || info == nil {
		return "", false
	}
	return strings.Join([]string{info.Type, info.Access, info.Key, info.Token}, "\x00"), auth.NeedsRefresh(*info)
}

// fresh reports whether a cached resolution can still be used.
//
// It used to be unconditional: the first resolution, error included, was kept
// for the life of the process. A long-running server therefore answered 401
// to every request once its OAuth token expired, and a provider that failed
// to resolve once — a network blip at startup, or simply not being signed in
// yet — stayed broken until restart.
func (cached resolvedProvider) fresh(identity string, needsRefresh bool) bool {
	if cached.credential != identity {
		// Signed in, signed out, or renewed by another gocode process.
		return false
	}
	if cached.err != nil {
		return time.Since(cached.at) < providerErrorTTL
	}
	if needsRefresh {
		// Resolving renews the token. If that keeps failing the stored
		// credential does not change, so pace the attempts.
		return time.Since(cached.at) < providerRefreshRetry
	}
	return true
}

func (l *lazyProvider) Stream(ctx context.Context, request llm.Request, emit func(llm.StreamEvent)) error {
	client, err := l.forProvider(request.ProviderID)
	if err != nil {
		err = fmt.Errorf("provider %q unavailable: %w (set provider.%q.options.apiKey in gocode.json, or the provider's API key env var)",
			request.ProviderID, err, request.ProviderID)
		emit(llm.StreamEvent{Type: llm.EventProviderError, Error: err})
		return err
	}
	return client.Stream(ctx, request, emit)
}

func (l *lazyProvider) forProvider(providerID string) (llm.StreamClient, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	identity, needsRefresh := credentialIdentity(providerID)
	if cached, ok := l.resolved[providerID]; ok && cached.fresh(identity, needsRefresh) {
		return cached.client, cached.err
	}
	ctx, cancel := context.WithTimeout(context.Background(), providerResolveTimeout)
	defer cancel()
	client, err := resolveProvider(ctx, providerID, l.config)
	// Read again: resolving may itself have renewed and stored the token.
	identity, _ = credentialIdentity(providerID)
	l.resolved[providerID] = resolvedProvider{client: client, err: err, at: time.Now(), credential: identity}
	return client, err
}

type stack struct {
	Service     *session.Service
	Bus         *event.Bus
	Permissions *permission.Engine
	Models      *modelsdev.Service
	Agents      *agent.Registry
	Config      *config.Config
	ProviderID  string
	ModelID     string
	// Runner is the shared runner backing Service.Execution. Exposed so CLI
	// flags like --auto/--yolo/--dangerously-skip-permissions can bypass the
	// permission gate for a single invocation.
	Runner *session.Runner
	// PermissionEngine is the engine behind the runner's gate. Exposed so
	// --auto can swap in the AutoAnswerGate (which answers asks while the
	// engine keeps enforcing denies) instead of removing the gate outright.
	PermissionEngine *permission.Engine
	// MCP holds the connected MCP servers backing this stack's tool
	// registry; exposed so CLI commands (mcp list/auth/logout) and the TUI
	// status dialog can query live status.
	MCP *mcp.Service
	// Jobs tracks detached background subagents. nil unless background
	// subagents are enabled.
	Jobs *background.Registry
	// Skills holds the discovered skills backing the skill tool and the
	// available-skills prompt block.
	Skills *skill.Registry
	// Questions owns the pending ask/reply rounds from the question tool and
	// plan mode.
	Questions *question.Service
	// LSP owns the running language servers backing edit/write diagnostics and
	// the status view. Servers start lazily on the first file that needs one.
	LSP *lsp.Service
	// Commands holds the slash commands: built-ins, config entries, markdown
	// definitions and skills.
	Commands *command.Registry
	// Database is the connection bootStack opened. The running CLI leaves it
	// open for the process lifetime, but tests that boot multiple stacks
	// must close it themselves — on Windows an open sqlite handle blocks
	// t.TempDir's cleanup from deleting the file.
	Database *db.DB
	// Plugins holds the loaded plugin host backing the runner's hook seams
	// and any tools plugins contributed.
	Plugins *plugin.Host
	// Memory holds durable memories, backing the interface's /memory manager.
	// The agent reaches the same store through the memory plugin's tools.
	Memory *memory.Store
	// ProjectID is the project this stack booted in, resolved once so the
	// memory routes and the memory plugin agree on what "this project" means.
	ProjectID string
	// workdir is the directory the runtime booted in: the VCS routes diff
	// against it, and anything else that means "the project" rather than
	// "a project" should read it from here too.
	workdir string
	// borrowedDB is set when the database handle belongs to the caller
	// (bootOptions.Database), which then owns closing it.
	borrowedDB bool
}

// Workdir is the directory the runtime booted in.
func (s *stack) Workdir() string { return s.workdir }

// newServer builds the HTTP server this stack backs.
//
// Every subcommand that serves the API — tui, serve, run, web — needs the
// identical field list, and it had been copied four times. That is a quiet
// hazard rather than a style problem: a service wired at three of the four
// sites yields a feature that works under `gocode tui` and 404s under
// `gocode serve`, with nothing failing to compile to say so.
func (s *stack) newServer() *server.Server {
	srv := &server.Server{
		Session:     s.Service,
		Bus:         s.Bus,
		Permissions: s.Permissions,
		Models:      s.Models,
		Agents:      s.Agents,
		Config:      s.Config,
		MCP:         s.MCP,
		Jobs:        s.Jobs,
		Questions:   s.Questions,
		Skills:      s.Skills,
		LSP:         s.LSP,
		Commands:    s.Commands,
		Plugins:     s.Plugins,
		Memory:      s.Memory,
		ProjectID:   s.ProjectID,
		VCSWorkdir:  s.workdir,
		Runner:      s.Runner,
	}
	// Lets connected interfaces notice sign-ins made in other processes. It
	// runs for the life of the process, as the server does.
	srv.WatchAccount(context.Background())
	return srv
}

// Close releases the resources bootStack opened. Only tests need this: a
// running command exits the process instead, which reclaims everything —
// except a process plugin, which is a child the OS does not reap for us, so
// the host is shut down here regardless.
func (s *stack) Close() error {
	if s.Plugins != nil {
		_ = s.Plugins.Close(context.Background())
	}
	if s.MCP != nil && s.borrowedDB {
		// A borrowed-database stack is one of several in a long-lived process
		// (gocode acp), so its MCP children must go with it rather than wait
		// for the process exit that reclaims them for every other command.
		s.MCP.Close()
	}
	if s.borrowedDB {
		return nil
	}
	return s.Database.Close()
}

// shutdownGrace bounds Shutdown. Teardown talks to child processes, and a
// wedged one must not turn quitting into a hang.
const shutdownGrace = 5 * time.Second

// Shutdown is the exit path of a long-running command (the TUI, serve, web):
// it stops everything Close does plus the children Close leaves to process
// exit. That exit does not actually reclaim them — a language server or a
// stdio MCP server whose parent dies is re-parented, not killed, and some
// keep running — so they are stopped here, and the database is closed so its
// WAL is checkpointed rather than left for the next start to replay.
func (s *stack) Shutdown() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if s.Plugins != nil {
			_ = s.Plugins.Close(context.Background())
		}
		if s.MCP != nil {
			s.MCP.Close()
		}
		if s.LSP != nil {
			s.LSP.Shutdown()
		}
		if !s.borrowedDB && s.Database != nil {
			_ = s.Database.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(shutdownGrace):
		global.LogBackground("shutdown: teardown still running after %s; exiting anyway", shutdownGrace)
	}
}

// signalContext returns a context cancelled by SIGINT or SIGTERM, for the
// headless commands. The TUI does not use it: Bubble Tea owns the terminal's
// signals while it runs.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// serverHandler wraps a network-facing route tree with basic auth when
// GOCODE_SERVER_PASSWORD is set. Only serve and web use it; the TUI's own
// loopback server is reached by an in-process client that sends none.
func serverHandler(handler http.Handler) http.Handler {
	password := flag.ServerPassword()
	if password == "" {
		return handler
	}
	return server.BasicAuth(handler, flag.ServerUsername(), password)
}

// resolveModelFlag applies precedence: explicit flag wins, then config,
// then the built-in default.
// resolveModelFlag applies the model precedence: explicit flag > last-used
// model (persisted per directory) > config "model" > built-in default.
func resolveModelFlag(modelFlag string, lastUsed modelstate.Ref, configModel string) string {
	if modelFlag != "" {
		return modelFlag
	}
	if lastUsed.ProviderID != "" && lastUsed.ModelID != "" {
		return lastUsed.ProviderID + "/" + lastUsed.ModelID
	}
	if configModel != "" {
		return configModel
	}
	return "anthropic/claude-sonnet-4-5"
}

// startSyncLoops starts the settings-sync background loops (watch local
// files, poll gocoder.org) when there is an account and sync is enabled.
// Failures are logged, never fatal: sync is a convenience layered over a
// local-first tool. The returned cancel stops the loops (callers wire it to
// process exit or the TUI's lifetime).
func startSyncLoops(ctx context.Context) (context.CancelFunc, bool) {
	state, err := gocodesync.LoadState(global.Resolve().State)
	if err != nil || !state.IsEnabled() {
		return nil, false
	}
	account, err := gocoder.LoadAccount()
	if err != nil || account == nil {
		return nil, false
	}
	paths := syncPaths()
	manager := gocodesync.NewManager(gocoder.NewClient(account.URL), paths, global.Resolve().State,
		func() string { return account.Key }, deviceIDFunc(paths, account.Email))
	loopCtx, cancel := context.WithCancel(ctx)
	go manager.WatchLocal(loopCtx)
	go manager.PollRemote(loopCtx)
	return cancel, true
}

// bootStack builds the full runtime (database, event bus, runner, tools,
// agents, permissions), shared by serve and tui. Precedence for the default
// model: explicit flag > config "model" > built-in default.
func bootStack(ctx context.Context, modelFlag string) (*stack, error) {
	return bootStackFor(ctx, modelFlag, "")
}

// bootStackServing is bootStack for a command that serves the HTTP API on
// listener. The listener is bound before boot so its URL can go into the
// plugin handshake (plugin.Input.ServerURL): plugins are spawned during
// boot, long before the server starts accepting, and a process plugin has
// no other way to reach the API — library-plugin uses it to trigger
// POST /api/skill/rescan after writing a skill to disk. Connections that
// arrive before the server starts simply wait in the listen backlog.
func bootStackServing(ctx context.Context, modelFlag string, listener net.Listener) (*stack, error) {
	return bootStackFor(ctx, modelFlag, loopbackURL(listener))
}

// loopbackURL is the URL a process on this machine uses to reach listener:
// a wildcard bind (0.0.0.0, ::) is dialed on loopback.
func loopbackURL(listener net.Listener) string {
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		return "http://" + listener.Addr().String()
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func bootStackFor(ctx context.Context, modelFlag, serverURL string) (*stack, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return bootStackWith(ctx, bootOptions{Directory: cwd, ModelFlag: modelFlag, ServerURL: serverURL})
}

// bootOptions parameterises bootStackWith. The zero value of every optional
// field reproduces what the single-directory commands have always done.
type bootOptions struct {
	// Directory is the project the runtime serves: config discovery, tools,
	// skills, commands, LSP and MCP are all rooted here. Required.
	Directory string
	ModelFlag string
	ServerURL string
	// Database, when set, is shared rather than opened: a process serving
	// several directories at once (gocode acp) boots one stack per directory
	// over a single handle, so the single-writer semaphore (db.DB.write)
	// stays process-wide. The caller owns closing it.
	Database *db.DB
	// Catalog, when set, is shared the same way, so a second stack does not
	// start a second background refresh of the same models.dev snapshot.
	Catalog *modelsdev.Service
}

// bootStackWith builds the runtime for opts.Directory without consulting the
// process working directory, which is what lets one process boot several.
func bootStackWith(ctx context.Context, opts bootOptions) (*stack, error) {
	modelFlag, serverURL := opts.ModelFlag, opts.ServerURL
	cwd, err := filepath.Abs(opts.Directory)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadFor(cwd)
	if err != nil {
		return nil, err
	}
	database := opts.Database
	if database == nil {
		database, err = db.OpenDefault(ctx)
		if err != nil {
			return nil, err
		}
	}
	// One line per boot, so a later failure can be read against who else was
	// running. Instances only contend when they share a database file, and
	// the file depends on the release channel — a dev build and an installed
	// one do not collide, which is exactly the question a "the other window
	// stopped" report has to answer.
	global.LogBackground("boot: pid %d, version %s, channel %s, db %s, cwd %s",
		os.Getpid(), installation.Version, installation.Channel, db.Path(), cwd)

	// The project row has to exist before the plugins load: a native plugin
	// scoped to the project (memory, for one) is handed the id in Services and
	// has no way to create it itself. A failure here is not fatal — the
	// plugins that want it opt out, and everything else boots normally.
	projectID, err := session.EnsureProject(ctx, database, cwd)
	if err != nil {
		global.LogBackground("resolving project for %s: %v", cwd, err)
	}

	// Settings sync's project half: record that this worktree belongs to its
	// git remote (so received bundles can find it), and apply any config
	// staged for a project opened here for the first time. Best-effort.
	if os.Getenv("GOCODE_DISABLE_PROJECT_CONFIG") != "true" {
		if err := gocodesync.RegisterProject(syncPaths(), cwd); err != nil {
			global.LogBackground("sync: register project %s: %v", cwd, err)
		}
		if err := gocodesync.ApplyStaged(syncPaths(), cwd); err != nil {
			global.LogBackground("sync: apply staged config for %s: %v", cwd, err)
		}
	}

	// Plugins load before anything is built from the config, because the
	// config hook lets them change what gets built — including the default
	// model resolved just below. Ports the ordering in
	// packages/opencode/src/plugin/index.ts, where the host is constructed
	// from the config and then immediately hands it back for mutation.
	plugins, err := plugin.Load(ctx, plugin.LoadInput{
		Input: plugin.Input{
			Directory: cwd,
			Worktree:  cwd,
			ServerURL: serverURL,
			Version:   installation.Version,
			// Native plugins run on this heap, so they get the live handles
			// rather than a second connection to the same database. Never
			// serialized; see plugin.Input.Services.
			Services: plugin.Services{DB: database, ProjectID: projectID},
		},
		Specs: plugin.Specs(cfg.Plugin),
		Pure:  flag.Pure(),
		Report: &plugin.Report{
			Error: func(spec plugin.Spec, stage plugin.Stage, err error) {
				global.LogBackground("plugin %s failed at %s: %v", spec.Ref, stage, err)
			},
		},
		Log: func(message string) { global.LogBackground("%s", message) },
	})
	if err != nil {
		return nil, err
	}
	if err := plugin.ApplyConfig(ctx, plugins, cfg); err != nil {
		global.LogBackground("plugin config hook failed: %v", err)
	}

	var lastUsed modelstate.Ref
	if ref, ok := modelstate.Load(cwd); ok {
		lastUsed = ref
	}
	modelFlag = resolveModelFlag(modelFlag, lastUsed, cfg.Model)
	if err != nil {
		return nil, err
	}
	bus := event.NewBus(database)
	session.RegisterProjectors(bus)
	session.RegisterRunnerProjectors(bus)
	// Plugins see every committed event, porting the bus listener the
	// TypeScript host installs. Delivery is fire-and-forget on purpose: a
	// listener runs after the commit, and a slow plugin must not hold up the
	// next one.
	if len(plugins.Instances()) > 0 {
		bus.Listen(func(payload event.Payload) {
			plugin.Notify(ctx, plugins, plugin.Event{
				ID:         payload.ID,
				Type:       payload.Type,
				Properties: payload.Data,
			})
		})
	}

	providerID, modelID, ok := strings.Cut(modelFlag, "/")
	if !ok {
		return nil, fmt.Errorf("invalid model %q: expected provider/model", modelFlag)
	}
	// Mirror the original's autoload semantics: when the configured provider
	// has no credentials, fall back to one that does (auth entries first,
	// preferring the same provider family).
	if _, err := provider.FromConfig(ctx, providerID, cfg); err != nil {
		if fbProvider, fbModel, ok := provider.Fallback(ctx, providerID, modelID, cfg); ok {
			fmt.Fprintf(os.Stderr,
				"notice: model %s unavailable (no credentials), using %s/%s\n",
				providerID+"/"+modelID, fbProvider, fbModel)
			providerID, modelID = fbProvider, fbModel
		}
	}
	streamClient := newLazyProvider(cfg)
	catalog := opts.Catalog
	sharedCatalog := catalog != nil
	if catalog == nil {
		catalog = modelsdev.New()
	}

	workdir := cwd
	// Skills are discovered from the project and the user's global config,
	// project first so a local skill overrides a global one of the same
	// name. .agents is a cross-tool convention other agent CLIs also write
	// skills into (see packages/opencode/src/skill/index.ts's external-dirs
	// scan); gocode's own dir is listed first at each scope so a same-named
	// gocode-specific skill still wins over a shared one.
	skills := skill.Discover(
		filepath.Join(workdir, ".gocode"),
		filepath.Join(workdir, ".agents"),
		filepath.Join(global.Resolve().Config, "gocode"),
		filepath.Join(global.Resolve().Home, ".agents"),
	)
	// A question parks the whole turn on the user, so clients have to hear
	// about it now rather than on their next reconciliation tick. The settled
	// hooks matter too: they retract a prompt this client did not answer
	// itself — another client did, or the run was interrupted.
	questions := question.NewService(question.Hooks{
		OnAsked: func(request question.Request) {
			publishAsk(ctx, bus, session.QuestionAsked, request.SessionID, request.ID)
		},
		OnReplied: func(sessionID, requestID string, _ []question.Answer) {
			publishAsk(ctx, bus, session.QuestionSettled, sessionID, requestID)
		},
		OnRejected: func(sessionID, requestID string) {
			publishAsk(ctx, bus, session.QuestionSettled, sessionID, requestID)
		},
	}, nil)

	// Language servers are started lazily, on the first file that needs one, so
	// boot stays fast and a project with none pays nothing.
	lspService := lsp.New(workdir, cfg)

	// plansDir is the one directory outside the working tree the file tools
	// may reach. Plan mode writes plans there and nowhere else, so a planning
	// session leaves the repository untouched. See global.PlansDir and
	// planReadOnlyRules.
	plansDir := global.PlansDir(global.Resolve())
	// Where an oversized tool result is kept in full while the model is shown
	// its head (session.Runner.ToolOutputDir). The file tools may reach it,
	// since being told where the rest of the output is only helps if it can
	// be read.
	toolOutputDir := filepath.Join(global.Resolve().Data, "tool-output")
	pruneToolOutputs(toolOutputDir)

	tools := tool.NewRegistry()
	// The agent switcher is bound after the session service exists; plan mode
	// is registered below once it does.
	builtins.RegisterWith(tools, workdir, builtins.Options{
		Database:   database,
		Skills:     skills,
		Asker:      questions,
		Diagnoser:  lspService,
		AllowPaths: []string{plansDir, toolOutputDir},
	})
	// Plugin tools register after the built-ins so a plugin can replace one
	// by name, matching the record merge on the TypeScript side.
	plugin.RegisterTools(tools, plugins, workdir, workdir)

	// Slash commands are assembled after skills are discovered, since a skill
	// is one of their sources.
	commands := command.Load(cfg, workdir, skills, []string{
		filepath.Join(workdir, ".gocode"),
		filepath.Join(global.Resolve().Config, "gocode"),
	})

	mcpServers, _ := mcp.ParseServers(cfg.MCP)
	mcpService := mcp.NewService(workdir)
	mcpService.SetRegistry(tools)
	mcpService.LoadAsync(mcpServers)

	// Markdown-defined agents (.gocode/agent/*.md) merge into the config's
	// agent map before the registry is built, so both definition styles flow
	// through one code path. JSON config wins on a name collision.
	cfg.DiscoverAgents(
		filepath.Join(workdir, ".gocode"),
		filepath.Join(global.Resolve().Config, "gocode"),
	)

	agents := agent.NewRegistry()
	// defaultPermissions mirrors agent.ts's `defaults` object, merged into
	// every agent below via permission.Merge(defaultPermissions, explicit) —
	// last-match-wins, so an agent's own explicit rules still override the
	// "*": allow baseline, exactly like TS's Permission.merge(defaults, user).
	defaultPermissions := permission.Defaults()
	var userRules permission.Ruleset
	// The "tools" map translates to denies merged under the explicit
	// permission block (Config.ToolRuleset), so `tools: {"bash": false}`
	// works while `permission: {bash: ask}` still wins. Before this the
	// setting was parsed and advertised in the tips but read by nothing.
	toolRules := cfg.ToolRuleset()
	if cfg.Permission.Raw != nil || cfg.Permission.IsFlat {
		if configured, err := cfg.Permission.Ruleset(); err == nil && len(configured) > 0 {
			userRules = permission.Merge(toolRules, configured)
		}
	} else {
		userRules = toolRules
	}
	agents.Update(agent.Info{
		ID:   "build",
		Mode: "primary",
		// plan_enter is denied by default (permission.Defaults) and re-allowed
		// only here, so the suggestion to plan comes from the implementation
		// agent and nowhere else — a subagent, or the plan agent itself,
		// proposing the switch is noise at best and a loop at worst.
		// question is denied by default for the same reason: only the agent
		// the user is talking to may interrupt them with a dialog.
		Permissions: permission.Merge(defaultPermissions, permission.Ruleset{
			{Action: "plan_enter", Resource: "*", Effect: permission.Allow},
			{Action: "question", Resource: "*", Effect: permission.Allow},
		}, userRules),
	})
	registerPlanAgent(agents, defaultPermissions, userRules, plansDir)
	registerBuiltinSubagents(agents, defaultPermissions)
	if cfg.DefaultAgent != "" {
		agents.SetDefault(cfg.DefaultAgent)
	}
	for agentID, agentConfig := range cfg.Agent {
		info := agent.Info{
			ID:          agentID,
			System:      agentConfig.Prompt,
			Description: agentConfig.Description,
			Mode:        agentConfig.Mode,
			Hidden:      agentConfig.Hidden,
			Color:       agentConfig.Color,
			Steps:       agentConfig.EffectiveSteps(),
			Permissions: defaultPermissions,
		}
		if providerID, modelID, ok := config.ParseModelRef(agentConfig.Model); ok {
			info.Model = &agent.ModelRef{ProviderID: providerID, ID: modelID, Variant: agentConfig.Variant}
		}
		if agentConfig.Permission.Raw != nil || agentConfig.Permission.IsFlat {
			if rules, err := agentConfig.AgentRuleset(); err == nil {
				info.Permissions = permission.Merge(defaultPermissions, rules)
			}
		}
		agents.Update(info)
	}
	// Bound late: the rules provider needs the session service, which is not
	// constructed until below. Subagent sessions store a derived ruleset that
	// must override their agent's stock one.
	agentRules := &session.AgentRulesProvider{Agents: agents}
	// "Allow always" is only meaningful with somewhere to put the grant.
	// Scoped to the project, so approving a directory survives the session
	// and every later one in the same worktree.
	savedPermissions := session.NewSavedPermissions(database, workdir)
	// Same nudge for permissions, which had the same tick-latency problem: an
	// approval raised mid-turn sat invisible for up to 10 seconds.
	permissionEngine := permission.NewEngine(agentRules, savedPermissions, permission.Hooks{
		OnAsked: func(request permission.Request) {
			publishAsk(ctx, bus, session.PermissionAsked, request.SessionID, request.ID)
		},
	}, nil)

	runner := &session.Runner{
		DB:       database,
		Bus:      bus,
		Messages: session.NewMessageStore(database),
		Provider: streamClient,
		Tools:    tools,
		Agents:   agents,
		Agent:    "build",
		// Skills reach the model through the available-skills prompt block;
		// without this the registry backs the tool and the slash commands but
		// the model never learns a skill's name, so none can be loaded on
		// demand (the built-in configure-gocode one included).
		Skills: skills,
		// What the model is told about where it is and how to behave: the
		// base prompt for agents that bring none, the environment block, and
		// the AGENTS.md-style instruction files. See session/system.go.
		Prompt: &session.PromptContext{
			Workdir:         workdir,
			ConfigDir:       global.Make().Config,
			Home:            global.Resolve().Home,
			Instructions:    cfg.Instructions,
			MCPInstructions: mcpService.Instructions,
		},
		ToolOutputDir:        toolOutputDir,
		Model:                session.ModelRef{ProviderID: providerID, ID: modelID, Variant: lastUsed.Variant},
		Permissions:          &session.EnginePermissionGate{Engine: permissionEngine},
		Plugins:              plugins,
		ContextLimit:         defaultContextLimit,
		ContextLimitResolver: contextLimitResolver(catalog),
		ReasoningVariants:    reasoningVariantsResolver(catalog),
		Pricing:              pricingResolver(catalog),
		OutputLimit:          outputLimitResolver(catalog),
		// The same service the question tool asks through, so a runner-issued
		// question (currently only "the network is down, keep waiting?")
		// reaches the interface on the path that already exists for one.
		Asker:     questions,
		Compactor: newCompactor(bus, streamClient, catalog, database),
	}
	execution := session.NewExecution(&session.DBSessionLookup{DB: database}, runner)
	// A drain failure is reported twice, on purpose. The background log takes
	// the detail; the bus takes the fact, so the interface can tell the user
	// the turn stopped instead of leaving them with a session that quietly
	// went idle mid-task. See session.RunFailed.
	reportRunFailure := session.PublishRunFailure(ctx, bus)
	execution.ErrorLogger = func(sessionID string, err error) {
		logDrainError(sessionID, err)
		if reportableDrainError(err) {
			reportRunFailure(sessionID, err)
		}
	}
	// Turn-level busy/idle for clients. See session/run_events.go for why the
	// step events are not enough.
	execution.OnStatus = session.PublishRunStatus(ctx, bus)
	if !sharedCatalog {
		catalog.StartBackgroundRefresh(ctx)
		// The per-account provider overlay (an opencode/Zen org's own model
		// list) renews on the same terms as the public catalog: in the
		// background, after boot. provider.Resolve above answered it from the
		// cache this writes, so the fetch must not be waited on here — see
		// provider.StartOverlayRefresh. A shared catalog means another stack
		// in this process already started both.
		provider.StartOverlayRefresh(ctx)
	}
	service := session.NewService(database, bus)
	// Plan mode needs both the question service and the session service, so it
	// is registered here rather than in the builtins block above.
	tools.Register(builtins.NewPlanEnterTool(questions, service))
	tools.Register(builtins.NewPlanExitTool(questions, service))
	agentRules.Sessions = service
	service.Execution = execution
	service.Compactor = newCompactor(bus, streamClient, catalog, database)
	service.DefaultModel = session.ModelRef{ProviderID: providerID, ID: modelID, Variant: lastUsed.Variant}
	// The task tool closes the loop between the tool layer and the session
	// layer through the tool.Spawner seam: builtins cannot import session
	// (session imports tool), so the concrete spawner is injected here.
	var jobs *background.Registry
	subagentDepth := session.DefaultSubagentDepth
	if cfg.SubagentDepth != nil {
		subagentDepth = *cfg.SubagentDepth
	}
	if subagentDepth > 0 {
		spawner := session.NewSpawner(service, execution, agents, subagentDepth)
		// Background subagents stay opt-in, matching the TypeScript gate.
		if os.Getenv("GOCODE_EXPERIMENTAL_BACKGROUND_SUBAGENTS") == "true" ||
			os.Getenv("GOCODE_EXPERIMENTAL") == "true" {
			jobs = background.NewRegistry()
			tools.Register(builtins.NewBackgroundTaskTool(spawner, jobs))
		} else {
			tools.Register(builtins.NewTaskTool(spawner))
		}
	}
	return &stack{
		Service:          service,
		Bus:              bus,
		Permissions:      permissionEngine,
		PermissionEngine: permissionEngine,
		Models:           catalog,
		Agents:           agents,
		Config:           cfg,
		ProviderID:       providerID,
		ModelID:          modelID,
		Runner:           runner,
		MCP:              mcpService,
		Jobs:             jobs,
		Skills:           skills,
		Questions:        questions,
		LSP:              lspService,
		Commands:         commands,
		Database:         database,
		Plugins:          plugins,
		Memory:           memory.New(database),
		ProjectID:        projectID,
		workdir:          workdir,
		borrowedDB:       opts.Database != nil,
	}, nil
}

// listenAddr binds addr, exiting the process on failure. Shared by every
// command that starts an HTTP server (serve, web, acp, tui).
func listenAddr(addr string) net.Listener {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	return listener
}

func resolveProvider(ctx context.Context, providerID string, cfg *config.Config) (llm.StreamClient, error) {
	return provider.FromConfig(ctx, providerID, cfg)
}

// logDrainError reports an advisory drain failure.
//
// Two things it deliberately does not do. It does not report a cancellation:
// an interrupted turn returns the very context error the user's own escape
// produced, and calling that a failure is wrong. And it never writes to the
// terminal — this runs on a background goroutine, and while the TUI is up it
// owns the alternate screen, so a stray write is painted straight over the
// rendered frame (it is how "drain failed: context canceled" ended up on top
// of the footer). See internal/global/diag.go.
func logDrainError(sessionID string, err error) {
	if !reportableDrainError(err) {
		return
	}
	// The pid pairs the failure with the boot line, which is what identifies
	// a failure caused by another instance rather than by this one.
	global.LogBackground("session %s drain failed (pid %d): %v", sessionID, os.Getpid(), err)
}

// reportableDrainError separates a real failure from the user's own
// interrupt: an interrupted turn returns the context error the escape key
// produced, and neither the log nor the interface should call that a failure.
func reportableDrainError(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}
