# AGENTS.md — gocode

A Go port of the [opencode](https://github.com/anomalyco/opencode) coding agent. One statically linked binary, zero runtime deps.

## Quick commands

| Command | What it does |
|---|---|
| `make build` | Build `./gocode` binary |
| `make test` | Run full test suite |
| `make check` | fmt-check + vet + test — **what CI runs** |
| `make fmt` | Format with `go fmt ./...` |
| `make vet` | Static analysis |
| `make release` | Optimized build into `dist/` |

Run `make check` before pushing. It mirrors CI exactly.

## Single test/package

```sh
go test ./internal/session/...                      # one package
go test -run TestRunnerInterrupt ./internal/session/  # one test
go test -race ./...                                  # CI mode (with -race)
```

## Architecture

### The HTTP server split

The TUI is always an HTTP client — even locally. `bootStack()` starts an ephemeral loopback server, then the TUI connects to it over HTTP+SSE. `gocode attach http://host:port` runs the same code path pointed elsewhere. **If a feature isn't in the HTTP API, the TUI can't use it.**

Entry point: `cmd/gocode/main.go` → `bootStack()` assembles DB, event bus, tools, providers, agents, permissions, LSP, MCP, skills, commands in dependency order.

### Event-sourced core

Everything the agent does becomes a durable event in SQLite before visible state. A turn is a sequence of `step.started → text.delta* → tool.called → tool.success → step.ended` events committed atomically with projections. The event bus (`internal/event/`) is the source of truth — projections run inside the commit transaction.

`text.delta` and `reasoning.delta` are the exception: live-only, never stored as events, and batched on the way out (`internal/session/runner_deltas.go`) — published about every 40 ms, written into the stored message about twice a second. The `*.ended` event is the durable, full-text boundary. Publishing per provider token made a long answer quadratic in SQLite write time; do not reintroduce a projector on the delta definitions.

Goroutines that run foreign or model-driven code (a tool, a provider stream, a session drain, a background job, a JSON-RPC handler) recover at their root with `global.PanicError`, so a panic fails that unit of work instead of the process. A new goroutine of that kind needs the same.

**Adding a durable event has an ordering requirement**: define the event → register a projector → publish it. A published event with no registered projector commits successfully and updates nothing. The divergence check only detects projections that disagree, not ones that never ran.

### Package boundaries

| Package | Owns |
|---|---|
| `cmd/gocode/` | CLI entrypoint, subcommands, `bootStack()` |
| `internal/session/` | Agent loop: runner, coordinator, compaction, event definitions |
| `internal/vcs/` | Git plumbing wrappers + the working-tree/branch diff service behind `/api/vcs` |
| `internal/vcs/gitops/` | Mutating git operations (stage, commit, branches, remotes, history, stash, conflicts) behind `/api/vcs/git/*` for the desktop client, plus the pending-changes summary the AI commit message is written from; ported from goide |
| `internal/llm/` | Provider clients (anthropic, openai, gemini, openairesponses) |
| `internal/tool/` | Tool registry + 15 builtins in `builtins/` (`task` registers in `bootStack`) |
| `internal/permission/` | Allow/deny/ask rules engine |
| `internal/event/` | Event store, bus, replay, projections |
| `internal/db/` | SQLite schema, migrations, connection pool |
| `internal/server/` | HTTP API routes |
| `internal/tui/` | Bubble Tea interface (dialogs via `internal/tui/dialog` on charm.land/huh/v2) |
| `internal/tui/dialog/` | Dialog engine: `Shell` + custom huh fields (`listField`, `noteField`, `inputField`) |
| `internal/lsp/` | 28 built-in language servers, lazy-started |
| `internal/mdlsp/` | Markdown language server (`cmd/mdlsp`): actor-based, goldmark-backed |
| `internal/rag/` | Semantic search: chunking, embeddings, vector store (powers `rag-plugin`) |
| `internal/memory/` · `internal/memoryplugin/` | Durable agent memories: store + the native plugin that injects them into every system prompt |
| `internal/background/` | Detached background jobs (subagents launched with `task(background: true)`) |
| `internal/jsonrpc/` | Shared JSON-RPC connection (client + server): Content-Length framing for LSP, newline-delimited + batches + `$/cancel_request` for ACP |
| `internal/lspprotocol/` | Shared LSP wire types |
| `internal/mddoc/` | Markdown document model: headings, links, UTF-16 positions |
| `internal/mcp/` | MCP server connections, reconnect, tool import |
| `internal/acp/` | Agent Client Protocol agent (`gocode acp`): v1 + v2 over stdio, one runtime per session `cwd` |
| `internal/loginpage/` | One-shot loopback sign-in form: how ACP logins collect passwords and API keys without sending them over the protocol |
| `internal/plugin/` | Plugin host: hook catalog, native + subprocess tiers, loader |
| `internal/configedit/` | Surgical global-config edits for installers (`gocode plugin enable`, `gocode lsp enable`) |
| `internal/skill/` | Skill discovery from markdown files |
| `internal/agent/` | Agent registry, default selection |
| `internal/config/` | JSONC config merge, agent markdown parsing |
| `internal/provider/` | Catalog, auth, transforms |
| `internal/modelsdev/` | models.dev catalog (snapshot baked in at build) |

### Runner loop

`Runner.Run()` in `internal/session/runner.go` drains eligible durable work for one session. `Coordinator[string]` serializes execution per session ID while allowing different sessions to run concurrently. `Execution` routes session-ID keyed execution to a process-local runner. The runner also assembles each turn's system prompt (`internal/session/system.go`): the agent's own prompt or `prompt/base.txt`, the environment block, the instruction files (`AGENTS.md` and friends), the `<available_skills>` block (`Runner.Skills` — without it the model cannot discover a skill by name), MCP server instructions, then the plugin `system.transform` hook.

**Keep requests append-only.** The system prompt, the tool list and earlier messages should not change between the steps of a conversation: they head the prompt cache, and Anthropic's newer models bind stored thinking blocks to everything before them and reject a request whose prefix changed (`internal/llm/anthropic/prefix.go` recovers, at a cost). Do not put the clock or working-tree state in the system prompt; say new things in a new message at the end.

Tool results are bounded in `executeTool` (`tool_output.go`): over 2000 lines or 50 KB, the model gets the head and a path under `<data>/tool-output/`. A full context is answered first by pruning old tool outputs (`context_budget.go`), then by summarizing.

### SQLite and concurrency

- Uses `modernc.org/sqlite` (pure Go, no CGO). Database runs in WAL mode.
- `DB.write` is a buffered channel acting as a write semaphore — only one writer at a time. `Query`/`QueryRow` never acquire it; `Exec`/`Transaction` always do.
- Tests use `db.OpenAndMigrate(ctx, filepath.Join(t.TempDir(), "test.db"))` — never `:memory:` with a pool.
- On Windows, an open SQLite handle blocks `t.TempDir` cleanup; tests that open DB handles must call `database.Close()` in `t.Cleanup`.

### Permission system

Last-match-wins evaluation across merged rulesets. `permission.Defaults()` returns the `"*": allow` baseline every agent gets. `.env` files ask; `.env.example` is allowed. `external_directory` action gates any tool reaching outside the working directory.

### LSP integration

28 built-in language servers, started lazily on the first file that needs one. Only starts servers already on PATH — no runtime `npm install`. `StrictRoot` servers (like ruff) decline to run without a marker file. All server configs are in `internal/lsp/servers.go`.

### Skills and commands

Skills are markdown files with frontmatter discovered from `.gocode/` (project) and `~/.config/gocode/` (global). A skill marked `slash: true` also appears as a slash command. Commands are assembled from: config entries, markdown definitions, and skills. The registry is shared by pointer and layered: skills on disk, then external skills a plugin registers (`PUT /api/skill/external/{source}` — library-plugin's gocoder.org Library skills, which have no local directory), then built-ins; first writer wins by name. `POST /api/skill/rescan` (`Registry.Rescan`) re-runs disk discovery in place. Slash commands read skills live from the registry, so every change reaches `<available_skills>`, the skill tool and slash commands without a restart. A few skills are compiled into the binary (`internal/skill/builtin/`) and available by default in every install; user skills override them by name, and `gocode debug skill` lists all of them with their origin.

Skill loading has a two-part contract. A skill loaded via an explicit user command (`/configure-gocode`) is loaded and nothing more: the slash command's template tells the model to stop after loading and wait for the user's next prompt before executing the skill's workflow. A skill loaded automatically — the model pulling one in because the task matched — has the opposite rule, stated in the `<available_skills>` footer: continue inference and follow the skill as part of the current task.

### Agent definitions

Agents can be defined two ways (JSON config wins on name collision):
1. In `gocode.json`'s `agent` map
2. As `.gocode/agent/<name>.md` — YAML frontmatter for settings, body for system prompt

### Model catalog

`internal/modelsdev/catalog.json.gz` is a snapshot of models.dev baked into the binary. Run `script/generate-catalog.sh` to refresh. The service refreshes in the background after boot.

## Testing patterns

- Tests use `fakeProvider` (scripted `[][]llm.StreamEvent`) and `fakeTool` (record inputs, return preset output).
- The test helper `setup(t)` opens a temp SQLite DB, creates an event bus, and registers projectors. It seeds a session `ses_1` in project `prj_1`.
- `newRunnerFixture(t, provider, tools)` builds a fully wired `Runner` from the setup.
- `admitPrompt(t, bus, runner, text)` is the standard way to queue work before calling `runner.Run()`.
- E2E tests create real files in `t.TempDir()` and use `builtins.Register(registry, workdir, nil)` for real tool execution.
- Server tests use `newTestServer(t)` → `doJSON(t, server, method, path, body)`.
- TUI tests are the slowest package — expect ~30s for `internal/tui/...`.

## Porting conventions

This is a port from TypeScript. Non-obvious behavior should cite its TypeScript source in comments. When behavior looks wrong, check the cited file before "fixing" — it is usually faithful.

Deliberate divergences are documented in `documentation/10-development.md` (no runtime npm install, no MCP prompts, unmatched commands report instead of swallow).

## Design recommendations

`documentation/recomendations/` holds the normative design specs — how each surface should look and behave, as opposed to how it is built. **All design recommendations go there**, one file per surface, named `<SURFACE>_RECOMENDATIONS.md` and listed in that directory's `README.md`. Never beside the code they govern, never at the repo root, never in `docs/` (the published site).

- [`TUI_RECOMENDATIONS.md`](documentation/recomendations/TUI_RECOMENDATIONS.md) — theme tokens, geometry, every view and dialog layout, controls, keyboard/mouse models, anti-patterns, checklists. Read it before adding a TUI view, dialog or control.

A change that alters a documented rule updates the document in the same commit.

## CI

`.github/workflows/ci.yml` runs on push to `main`/`dev` and on PRs: gofmt (Ubuntu only) → `go vet` → `go test -race` → `go build`, across Ubuntu/macOS/Windows. Actions are pinned to commit SHAs, not tags.

## Releasing

```sh
git tag v0.1.0 && git push origin v0.1.0
```

Cross-compiles 6 targets (macOS/Linux/Windows × arm64/x64), smoke-tests each on its native runner (asserts binary doesn't report `local`), then publishes. `workflow_dispatch` builds everything without tagging for dry runs.

The Homebrew formula (`script/brew-formula.sh`, pushed to `langazov/homebrew-tap`) downloads from the GitHub release URLs — Homebrew derives the formula version from that URL shape, so keep it `github.com/.../releases/download/vX.Y.Z/` (a mirror host makes brew sniff "64" out of `...-arm64.tar.gz`). Needs `HOMEBREW_TAP_DEPLOY_KEY`; without it the tap job is skipped.

## Gotchas

- **Version ldflags target `internal/installation`**, not `main`. The Makefile has a comment about a bug where `-X main.version` silently failed because the symbol doesn't exist.
- **Background goroutines must never write to stderr** when the TUI is up — it owns the alternate screen. Use `global.LogBackground()` which appends to a log file instead.
- **`bootStack()` must be called before any global init** — `global.Init()` creates XDG directories first, then `bootStack()` builds the runtime.
- **Model resolution precedence**: explicit flag > last-used model (persisted globally, in any directory) > config `"model"` > built-in default `anthropic/claude-sonnet-4-5`.
- **`GOCODE_PURE=1`** and `AGENT=1`/`GOCODE=1` are set in `runMain()`. Background subagents require `GOCODE_EXPERIMENTAL_BACKGROUND_SUBAGENTS=true` or `GOCODE_EXPERIMENTAL=true`.
