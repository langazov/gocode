# 10. Development

[← LSP & MCP](09-integrations.md) · [Index](README.md) · [Next: Gocode Desktop →](11-desktop.md)

---

## Setup

Go 1.27+ and nothing else. No code generation, no protobuf, no C toolchain.

```sh
git clone https://github.com/langazov/gocode
cd gocode
make build && ./gocode --version
```

## Make targets

| Target | Does |
|---|---|
| `build` | `./gocode`, version from `git describe` |
| `run` | build and run |
| `install` | into `$GOPATH/bin` |
| `test` | the full suite |
| `cover` | coverage profile + per-function report |
| `fmt` | `go fmt ./...` |
| `fmt-check` | fail if anything isn't gofmt-clean |
| `vet` | `go vet ./...` |
| **`check`** | **fmt-check + vet + test — exactly what CI runs** |
| `release` | optimised build into `dist/` |
| `wasm` / `wasm-run` | experimental WebAssembly build |
| `clean` | remove artifacts |

Run `make check` before pushing. It is the same trio CI runs, so a green local
run means a green CI run.

## Version stamping

Version and channel are injected into `internal/installation`:

```make
VERSION_PKG := github.com/langazov/gocode-go/internal/installation
LDFLAGS := -s -w -X $(VERSION_PKG).Version=$(VERSION)
```

> The Makefile comment records a bug worth not repeating: this used to be
> `-X main.version=...`, naming a symbol that does not exist. `-X` against a
> missing symbol **fails silently**, so every build — releases included —
> reported `local`. The release workflow now asserts the built binary does not
> report `local`, so this cannot regress unnoticed.

## Testing

~1,490 test functions, ~42,000 lines. `go test ./...` runs in a few minutes,
the TUI package accounting for most of it.

```sh
go test ./...                                   # everything
go test ./internal/session/...                  # one package
go test -run TestRunnerInterrupt ./internal/session/   # one test
go test -race ./...                             # what CI runs
```

### Conventions

- **Tests are named for the bug or behaviour**, not the function.
  `TestPasteNormalizesLineEndings` beats `TestPaste2`.
- **Regression tests cite the symptom.** From `paste_test.go`:
  ```go
  // TestPasteInsertsText is the regression for "paste into prompt is not
  // working": tea.PasteMsg fell through App.update's switch, so bracketed
  // paste was dropped and nothing appeared in the prompt.
  ```
  A year later that comment is what tells you whether the test still matters.
- **Fixtures are pinned.** `testCatalog(t)` pins a models.dev fixture via
  `GOCODE_MODELS_PATH` — a real bug hid here, where a test passed only
  because the catalog was empty, and a populated one let a developer's real
  `GITHUB_TOKEN` become a fallback candidate.

### Two hard-won lessons

**Verify a fix is load-bearing.** After a test passes, revert the fix and
confirm the test fails. A test that passes both ways proves nothing, and
several in this codebase were caught doing exactly that.

**Drive the real path.** The prompt-sizing tests passed exhaustively while the
bug was fully present, because they used `SetValue` to construct state —
skipping `input.Update()`, and therefore skipping the viewport scroll that
*was* the bug. If a test builds state directly instead of driving the input
path a user drives, it can be thorough and still worthless.

## Porting conventions

This is a port. Two rules follow.

**Cite the origin.** Non-obvious behaviour names its TypeScript source:

```go
// MaxStepsPrompt matches packages/core/src/session/runner/max-steps.ts.
// Runner drains eligible durable work for a session, porting the core loop
// of session/runner/llm.ts: ...
```

When behaviour looks wrong, check the cited file before "fixing" it. It is
usually faithful.

**Document divergences as divergences.** Where the Go port differs
deliberately, say so and say why:

```go
// MCP prompts are a source upstream and are not one here: this port's MCP
// client does not implement prompts/list.
```

Known deliberate divergences:

| Divergence | Why |
|---|---|
| No runtime `npm install` for language servers | executing downloaded code at runtime is a different security posture |
| `.well-known` provider config asks for confirmation | it is remote configuration |
| Unmatched `/command` falls through to a report | silently swallowing input is worse than saying "unknown" |
| MCP prompts not exposed as commands | `prompts/list` not implemented |
| External plugins are subprocesses, not imported modules | a linked Go binary cannot load unknown code in-process; see [Plugins](09-integrations.md#plugins) |
| No runtime install for plugins either | same posture as language servers: a configured plugin is compiled in or already on disk |
| A failing plugin hook is reported and skipped, not fatal | upstream's `Effect.promise` makes a rejected hook a defect that aborts the turn — one broken third-party plugin should not take down the agent |
| Plugin auth/provider registrations are built-in only | an OAuth flow is a conversation, not a request/response, and modelling it over stdio would add a callback channel with no user yet |
| `/api/vcs` and `/api/vcs/diff` take no `directory` parameter | this server is one project per process (`bootStack`); the TS server is multi-project and resolves the worktree per request. The desktop client's `/api/vcs/git/*` routes (no TS counterpart) do take one, since the client groups sessions by project folder |
| Narrow-terminal sidebar drawer starts closed and reserves no chat columns | TS opens it by default with its 42 columns reserved; on an 80-column terminal that left the chat about 35 columns and, at 40, no visible prompt. `ctrl+x b` opens it, `esc` closes it |
| `ctrl+o` expands / collapses all tool output; the collapsed hint names the key | TS output is click-only, which leaves it unreachable from the keyboard |
| One base system prompt, written for this port | upstream ships a prompt per provider family; those name tools and behaviours this port does not have |
| `instructions` URLs are not fetched | a system prompt that depends on the network changes, or fails, on its own schedule |
| The environment block gives the session's start date, not today's | a prompt that changes at midnight breaks the prompt cache and invalidates stored reasoning bound to it |
| Doom-loop detection compares across steps | upstream only compares calls within one assistant message, which misses the usual loop of one call per step |
| A step cut off by the output limit is continued (up to three times) | upstream settles it as a normal finish, which ends the turn mid-answer |
| A failed tool's output is kept alongside its error | the output of a failing build or test is the reason it was run |
| `edit` falls back to whitespace- and escape-tolerant matching only | upstream's block-anchor and context-aware replacers can select the wrong block |
| `edit` checks staleness only for files the session has read; `write` requires a read before overwriting | the read record is per process, so a hard "must read first" on `edit` would misfire after a restart, and `oldString` already has to match |
| `/help` is a keyboard sheet | TS shows one sentence pointing at the palette, which does not list scroll, edit or interrupt keys |
| `/` popup ranks name matches above description matches | TS fuzzy-scores; this port's substring filter was unranked, so `/mod` + enter ran a command that merely mentions models |
| `NO_COLOR` is rewritten rather than merely stripped | selection becomes reverse video, muted text faint, dialogs sit on a cleared screen, terminal default colors are left alone; see TUI_RECOMENDATIONS §17 |
| The question prompt is a numbered vertical list with every description shown, a free-text row and back/forward between questions | the row-of-buttons port showed one description at a time, overflowed at four options, and had no "Type your own answer" although the tool's description promises the model one; see TUI_RECOMENDATIONS §8.4 |
| Diff viewer has no "last turn" source | TS derives it from snapshot hashes (`snapshot.diffFull`); this port records no snapshots — `AssistantSnapshot` exists in the wire schema but nothing populates it, and rebuilding the snapshot system for one viewer is out of scope. The viewer offers working-tree and main-branch sources only |
| Diff viewer does not read `diff_style: "stacked"` | the Go config schema has no such key; the viewer's split/unified toggle persists in its own state file like every other viewer preference |
| Dialogs run on charm.land/huh/v2, not hand-rolled rendering | the port's dialogs keep the TS layout and keyboard contract exactly (see the recommendations' §9) but the engine is a huh form embedded in the `dialog.Shell` wrapper; stock huh fields are used where the contract allows and two custom fields supply the DialogSelect/readonly rendering huh cannot express |
| MCP tool-call default timeout is 300s, not the TS SDK's 60s | remote MCP servers regularly host slow tools (monorepo code search, batch queries); a 60s ceiling fails them mid-run |
| An empty completion is retried, then settled as a failed step | upstream's `SessionRetry.policy` only sees streams that *fail*; a clean HTTP 200 whose stream ends with no text, reasoning, tool call or output token (free-tier OpenRouter upstreams do this) settles there as a normal finish and the session silently stops. Here it is retried 3× (500ms apart; safe because nothing was dispatched), then settled as `step.failed` so the user sees why the turn ended |
| MCP connect default timeout is 60s, not TS's 30s | a remote connect hosts the whole OAuth bootstrap (discovery, dynamic client registration, token exchange) — 30s cut real flows short (`mcp auth` dying mid-browser-flow); `mcp.<name>.timeout` (ms) overrides both defaults |
| ACP serves v1 and v2, not v1 only | upstream's `acp` speaks v1 through the TypeScript SDK; the v2 migration guide asks agents to serve both versions side by side, negotiated per connection, so this port does |
| ACP drives sessions in-process, one runtime per `cwd` | upstream's ACP agent is an HTTP client of a local server rooted at one directory; here each session's `cwd` gets its own runtime over a shared database, so sessions in different projects run against their own config and tools |
| ACP session forking is `_gocode/session/fork` | forking is an RFD, not part of stable v1 or v2; upstream advertises it as `sessionCapabilities.fork`, which neither stable schema defines |
| Copilot device-flow URL carries the user code | upstream's `authorize()` opens the bare `verification_uri` and asks the user to type the code; GitHub's device page pre-fills the entry form from a `user_code` query param, so the opened browser is a confirmation away with no typing |

## CI

`.github/workflows/ci.yml` — on push and PR:

```mermaid
flowchart LR
  A["ubuntu · macos · windows"] --> B["gofmt<br/><i>ubuntu only</i>"]
  B --> C["go vet"] --> D["go test -race"] --> E["go build"]
```

gofmt runs on Ubuntu only — formatting is platform-independent, and running it
three times just triples the failure noise.

## Releasing

```sh
git tag v0.1.0
git push origin v0.1.0
```

```mermaid
flowchart TD
  T["push tag v*"] --> B["<b>build</b> · 6 targets<br/><i>cross-compiled on one ubuntu runner</i>"]
  B --> S["<b>smoke</b> · 3 native runners<br/><i>run the real artifact</i>"]
  S --> R["<b>release</b><br/><i>publish + SHA256SUMS</i>"]
  R --> H["<b>homebrew</b><br/><i>formula → langazov/homebrew-tap</i>"]
  R --> P["<b>pages</b><br/><i>site picks up new downloads</i>"]

  style S fill:#78350f,stroke:#d97706,color:#fef3c7
  style R fill:#065f46,stroke:#047857,color:#ecfdf5
```

Six targets: macOS/Linux/Windows × arm64/x64. Each ships **twice** — a bare
executable and an archive of the same build.

The **smoke job** is the important one. Cross-compiled binaries that don't
start are worse than no release, so each artifact is downloaded onto its native
runner, checksum-verified, and actually run — both the bare binary and the copy
from the archive. It fails the release if either reports `local`.

`workflow_dispatch` builds everything without tagging, for a dry run.

The **homebrew** job renders the tap formula (`script/brew-formula.sh`) with
GitHub release URLs, so `brew install` downloads straight from the release.
The URL shape is also what Homebrew reads the formula version from — keep it
`github.com/.../releases/download/vX.Y.Z/` or brew falls back to guessing from
the filename. The tap push needs the `HOMEBREW_TAP_DEPLOY_KEY` secret (a
write-enabled deploy key on `langazov/homebrew-tap`, that repo only); without
it the job is skipped with a warning and the release still publishes.

### Action pinning

Every action is pinned to a **commit SHA**, not a tag:

```yaml
uses: actions/checkout@34e114876b0b11c390a56381ad16ebd13914f8d5 # v4.3.1
```

Tags are mutable. A compromised action tag would run arbitrary code with the
release token; a SHA cannot be moved.

## The website

`docs/` holds the GitHub Pages site — one self-contained `index.html`, no build
step, no external resources beyond the GitHub API call that lists downloads.
`pages.yml` deploys it on push to `main`, after a release, or manually.

The engineering docs you are reading live in `documentation/` precisely so they
don't collide with the published site. Within it,
[`recomendations/`](recomendations/README.md) holds the design recommendations —
normative specs for how each surface should look and behave, one file per
surface. **Every design recommendation goes there**, not beside the code it
governs and not in `docs/`; a change that alters a documented rule updates the
document in the same commit.

## Adding things

| To add | Start at |
|---|---|
| A tool | `internal/tool/builtins/` — copy `glob.go`, register in `builtins.go` |
| A provider | config first; a transform only if it needs structure ([Providers](04-providers.md)) |
| An LSP server | `internal/lsp/servers.go`, or config |
| An API route | `internal/server/server.go` `Mux()` |
| A slash command | `.gocode/command/*.md` — no Go needed |
| A durable event | define it, register a projector, **then** publish it |
| A TUI view, dialog or control | [TUI recommendations](recomendations/TUI_RECOMENDATIONS.md) — layouts, controls and checklists |
| A design recommendation | `documentation/recomendations/<SURFACE>_RECOMENDATIONS.md`, listed in its [index](recomendations/README.md) |

That last one has an order that matters: an event published with no registered
projector commits successfully and updates nothing. The divergence check won't
catch it, because it only detects projections that *disagree* — not ones that
never ran.

---

[← LSP & MCP](09-integrations.md) · [Index](README.md) · [Next: Gocode Desktop →](11-desktop.md)
