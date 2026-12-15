# 9. LSP, MCP, plugins & ACP

[← HTTP API](08-http-api.md) · [Index](README.md) · [Next: Development →](10-development.md)

---

Four ways the outside world reaches in. LSP makes the agent's edits *correct*;
MCP adds tools it can call; plugins change how the agent itself behaves; ACP
lets an editor drive the whole agent.

## LSP

The agent edits code. Without a language server it finds out an edit was wrong
when the build fails — several steps later. With one, it finds out immediately.

```mermaid
sequenceDiagram
  participant T as edit tool
  participant S as lsp.Service
  participant C as lsp.Client
  participant G as gopls

  T->>T: write the file
  T->>S: Touch(path, wait=true)
  S->>C: Open(path)
  C->>G: textDocument/didOpen (or didChange)
  G-->>C: textDocument/publishDiagnostics
  C-->>S: diagnostics
  S-->>T: []Diagnostic
  T-->>T: append to the tool result
```

The model sees `internal/x.go:42:5: undefined: foo` in the same tool result as
"wrote the file". It fixes it on the next step rather than three steps later.

### Wire protocol

`jsonrpc.go` implements JSON-RPC 2.0 over `Content-Length`-framed stdio — the
same framing an editor uses. Servers are ordinary subprocesses.

`client.go` handles the `initialize` handshake, document sync, and
`publishDiagnostics` notifications.

### Two races, and their fixes

Both were real, both cost real debugging time, and both are still guarded by
tests.

**1. Waiting on a file that didn't change.** `Open` now reports whether it
actually sent anything:

```go
func (c *Client) Open(path string) (changed bool, err error)
```

If the document is unchanged, no notification goes out — so no diagnostics are
published — so a waiter blocks until timeout. The LSP test suite took 21
seconds because of exactly this: a 5-second stall per unchanged file. The
caller now skips the wait when nothing was sent.

**2. Diagnostics arriving before the waiter registered.** A fast server can
publish before `WaitForDiagnostics` is called, and the waiter then waits for an
event that already happened. Fixed with a sequence snapshot:

```go
seq := client.PublishSeq(path)      // snapshot BEFORE the edit
// ... make the change ...
client.WaitForDiagnostics(ctx, path, seq)   // "anything newer than seq"
```

Asking for "a publish newer than `seq`" is immune to ordering; asking for "the
next publish" is not.

### Server registry

`servers.go` declares 28 servers with the extensions they handle and how to
find them:

```
gopls · typescript · rust · pyright · ruff · clangd · zls · lua-ls · bash
terraform · dart · ocaml-lsp · gleam · nixd · clojure-lsp · elixir-ls
haskell-language-server · yaml-ls · json-ls · texlab · svelte · astro
prisma · dockerfile · csharp · kotlin-ls · sourcekit-lsp · mdlsp
```

Clients spawn **lazily**, on first touch of a matching file, and are keyed by
`root + serverID` — a monorepo with several Go modules gets one `gopls` per
root, not one shared instance with the wrong workspace.

> **Deliberate divergence from upstream.** The TypeScript version can `npm
> install` a missing language server at runtime. This port does not: it uses
> servers already on your `PATH`. Downloading and executing code at runtime is
> a different security posture, and a single static binary that silently grows
> an `npm` dependency isn't one.

Add your own in config:

```jsonc
"lsp": {
  "my-server": { "command": ["my-lsp", "--stdio"], "extensions": [".mylang"] }
}
```

Status shows in the TUI footer and at `GET /api/lsp`.

### mdlsp: the markdown language server

The repo also ships the other side of the protocol: `mdlsp`, a standalone LSP
*server* for markdown documents (`cmd/mdlsp`, actor core in `internal/mdlsp`).
It is a general editor tool, built from the same parts as the client — and, as
of the registry entry above, one the agent connects to as well: touch a `.md`
file and gocode starts it like any other server, provided it is on `PATH`.

| Package | Role |
|---|---|
| `internal/jsonrpc` | The Content-Length-framed JSON-RPC connection, shared by client and server. Originally client-only in `internal/lsp`. |
| `internal/lspprotocol` | Wire types both sides speak. `internal/lsp` aliases them. |
| `internal/mddoc` | The markdown model: goldmark AST walk producing headings, slugs, link spans, code blocks, frontmatter, plus byte↔UTF-16 position mapping. |
| `internal/mdlsp` | The server. All state lives on one actor goroutine — handlers post closures over a channel and wait on reply channels; no mutexes. |

Features: heading outline (`documentSymbol`), folding ranges, go-to-definition
for `#anchor`, `file.md#anchor` and `[[Wiki]]` links, find-references,
heading rename (rewrites every inbound anchor), completion (anchors, wiki
names, file paths), clickable document links, diagnostics for broken links,
formatting (whitespace only), and workspace-wide symbol search.

```sh
make mdlsp          # builds cmd/mdlsp/mdlsp
make install-mdlsp  # installs it to $GOPATH/bin, where gocode finds it
```

A Homebrew install ships it too: the formula puts `mdlsp` on `PATH` next to
`gocode` and registers it in the global config, pinned to the `opt` path so an
upgrade does not leave the entry dangling. See [Install](../README.md#install).

Point any editor at the binary over stdio, e.g. Neovim:

```lua
vim.lsp.config("mdlsp", {
  cmd = { vim.fn.getcwd() .. "/cmd/mdlsp/mdlsp" },
  filetypes = { "markdown" },
})
```

## MCP

[Model Context Protocol](https://modelcontextprotocol.io) servers add tools
from outside the binary — a GitHub client, a database browser, an internal
service.

`internal/mcp` uses the official
[`modelcontextprotocol/go-sdk`](https://github.com/modelcontextprotocol/go-sdk)
for the wire protocol and OAuth. Only the persistence, status machine and CLI
surface are hand-ported — matching how the TypeScript version uses the
official TS SDK.

### Transports

```mermaid
flowchart LR
  S["mcp.Service"] -->|stdio| L["local server<br/><i>subprocess</i>"]
  S -->|HTTP / SSE| R["remote server<br/><i>OAuth if required</i>"]
  S --> REG["tool.Registry"]
  REG --> RUN["Runner"]

  style REG fill:#065f46,stroke:#047857,color:#ecfdf5
```

```jsonc
"mcp": {
  "github": {
    "type": "local",
    "command": ["gh-mcp"],
    "env": { "GITHUB_TOKEN": "{env:GH_TOKEN}" }
  },
  "internal": {
    "type": "remote",
    "url": "https://mcp.corp.example/sse"
  }
}
```

### Tool namespacing

`ToolName(clientName, name)` prefixes every tool with its server
(`naming.go`), so two servers can both expose `search` without colliding. Names
are sanitised to what providers accept as tool identifiers.

Once registered, an MCP tool is a `tool.Tool` like any other — same registry,
same permission gate, same `tool.called` events. The runner cannot tell the
difference, which is the point.

### Remote auth

Remote servers may require OAuth. The SDK provides authorization-code flow with
PKCE, discovery and dynamic client registration; this package adds a
**persisting token source** so a refreshed token is written back rather than
being refreshed again on every start.

### Connection lifecycle

Servers are connected at boot and **reconnected with backoff** on failure. A
dead MCP server degrades the tool set; it does not stop gocode from starting.
`GET /api/mcp` and `gocode mcp` report status.

### Managing servers at runtime

The `/mcp` dialog in the TUI (command palette → "MCP servers", or `/mcp`)
lists every configured server — enabled or not — and can enable, disable and
delete them. Every action applies **live**: enabling connects immediately,
disabling disconnects and unregisters the server's tools from the model's
tool set, so no restart is needed. The same operations exist as
`gocode mcp enable|disable|remove <name>`, which edit the config only (a
running process picks them up at its next start).

Edits land in the **winning config file** for that server — the last file in
the merge order (global, then `GOCODE_CONFIG`, then project files) that
defines it — so a disable cannot be silently overridden by a project config
on the next load. A config file carrying comments or trailing commas is
refused rather than rewritten. Deleting a server keeps its stored OAuth
credentials; `gocode mcp logout <name>` drops those.

Every row also shows the server's **context cost** — how many tools it
contributes and the estimated tokens their names, descriptions and schemas
consume (chars/4, the same heuristic compaction budgets against). Connected
servers show the live figure; disabled ones show the last measurement,
prefixed "+", so the dialog always answers "what would enabling this cost
back?". Measurements persist in `data/mcp-usage.json` keyed by server name
and endpoint, and a disabled server with no stored measurement is probed
once in the background at boot: gocode connects it far enough to count its
tools, persists the figure and closes the connection again — the probe
never registers anything, so the tool descriptions are measured, not added
to any model's context, and the server ends exactly as disabled as it
started.

## Plugins

MCP adds tools. Plugins change *behavior*: what the model is told, what a tool
call runs with, what its result looks like, whether a permission is even asked.

### The shape, and why it survived the port

A TypeScript opencode plugin is a factory returning an object of optional
callbacks, and almost every callback looks the same:

```ts
"chat.params"?: (input, output) => Promise<void>
```

Read the input, **mutate the output in place**, return nothing. The host walks
its loaded plugins in load order and threads one output through all of them, so
a later plugin sees — and can override — an earlier one's edit.

That contract ports directly. Go has no in-place mutation of a value
parameter, so the output arrives as a pointer:

```go
plugin.On(hooks, plugin.ChatParams,
    func(ctx context.Context, in plugin.ChatInput, out *plugin.ChatParamsOutput) error {
        out.Temperature = plugin.Float(0.3)
        return nil
    })
```

Hooks are registered through `plugin.On` rather than as struct fields because
Go cannot express a field whose type varies per hook name. A `Definition[I, O]`
binds a wire name to its input and output types, which is what keeps a
subprocess's JSON and a Go closure describing the same hook.

### Two tiers

What could **not** port is `import()`. A Go binary is linked once; there is no
way to pull unknown code into the process. So the two loading paths TypeScript
has — a built-in array and a dynamic import — become two tiers:

| Tier | What it is | Ports |
|---|---|---|
| **Native** | A Go factory registered at init and compiled in | `internalPlugins()` |
| **Process** | A separate executable spoken to over stdio JSON-RPC | the dynamic `import()` |

One native plugin ships in the binary: **memory** (`internal/memoryplugin`),
which injects the project's durable memories into every system prompt and
registers the `memory_write` / `memory_delete` tools. Storage and rendering
live in `internal/memory`; the plugin tier is only the seam between that store
and a turn, so memory appears in `/plugins` and `GET /api/plugin` like any
other extension.

```mermaid
flowchart LR
  subgraph Binary
    R[session.Runner] --> T[plugin.Trigger]
    T --> H[plugin.Host]
    H --> N["native hook<br/>(Go closure)"]
    H --> P[Process]
  end
  P <-->|"JSON-RPC over stdio"| X["plugin executable<br/>(any language)"]
```

Both tiers produce the same `plugin.Hooks` value, so `Trigger` — and every call
site in the runtime — cannot tell them apart. A process plugin's manifest names
the hooks it implements at handshake time, so the host pays a round trip only
for hooks that exist.

The handshake's `input` carries `serverURL` (plus any `headers` to send with
it) when the command serves the HTTP API — `gocode`, `serve`, `web`. That
is a process plugin's only way back into the runtime: those commands bind
their listener before boot so the URL exists when plugins are spawned. It is
empty for commands that run without a server (non-interactive `run`,
`attach`). library-plugin uses it to register its gocoder.org Library skills
(`PUT /api/skill/external/library-plugin`) and to call
`POST /api/skill/rescan` after writing a skill to disk.

Auth and provider registrations are **native-only**. Every field on them is a
function the host calls back into, and an OAuth flow is a conversation, not a
request/response; modelling that across stdio would mean a callback channel
with no user yet.

### Loading

`plugin.Load` runs the native tier first, then the configured specs in config
order — deliberately, since built-ins establish defaults a user's plugin
overrides. A plugin that fails is reported and skipped; one bad plugin never
stops the others.

```json
{ "plugin": ["./tools/lint", ["review", { "strict": true }]] }
```

Both config forms from the TypeScript schema parse: a bare reference, or a
`[ref, options]` tuple whose options reach the factory.

Resolution looks in three places — the native registry, the filesystem
(relative to the session directory), then `$XDG_CONFIG_HOME/gocode/plugin/<name>`
(`~/.config/gocode/plugin/<name>`). There is no fourth. TypeScript's would be
npm, and **this port installs nothing at runtime** (see
[Development](10-development.md)); a name that is nowhere fails with "not
installed" rather than being fetched. A plugin directory declares how it runs
in `gocode-plugin.json`:

```json
{ "command": ["./plugin-echo"], "env": { "MODE": "ci" } }
```

### Installing and enabling

These are two different things, and conflating them is the most likely way to
be confused by a plugin that does nothing. **Copying a plugin does not enable
it** — it runs only when the config's `plugin` array names it, matching
upstream. An installed-but-unlisted plugin is inert.

The Makefile does both:

```sh
make plugin-root                        # print where plugins live
make install-plugin PLUGIN=./my-plugin  # copy + enable; NAME= overrides the id
make install-example-plugin             # build + install + enable plugin-echo
make uninstall-plugin NAME=my-plugin    # disable + remove
```

Enabling writes the entry into the **global** config
(`~/.config/gocode/gocode.json`), so plain `gocode` picks the plugin up in any
directory, with no per-project config and no flags. Pass `CONFIGURE=0` to
install the files and leave the config alone, or manage the entry separately:

```sh
make enable-plugin  NAME=plugin-echo OPTIONS='{"banner":"hi"}'
make disable-plugin NAME=plugin-echo    # leaves it installed
```

The config edit is done by `tools/pluginconfig.go` rather than by shell, so it
preserves every other key, is idempotent, writes atomically, and **refuses to
rewrite a file containing comments** rather than silently stripping them — it
prints what to add by hand instead.

An installed plugin is referred to by bare name, with no path:

```json
{ "plugin": [["plugin-echo", { "banner": "hi" }]] }
```

`make clean` deliberately leaves installed plugins alone — they are user state,
not build output. The install path is pinned by `TestInstallDir` so the
Makefile and `plugin.InstallRoot()` cannot drift apart.

### The hook catalog

Defined in `internal/plugin/hooks.go`, triggered where the decision is made:

| Hook | Fires at | Mutates |
|---|---|---|
| `config` | after config merge, before anything is built from it | the whole config |
| `event` | after every committed event (notification) | — |
| `chat.params` | request assembly | temperature, topP, max tokens, options |
| `chat.headers` | request assembly | request headers |
| `tool.definition` | tool advertisement | description, JSON Schema |
| `tool.execute.before` | before a tool runs | the call's arguments |
| `tool.execute.after` | after a tool settles | the result the model sees |
| `permission.ask` | before the user is interrupted | `ask` / `allow` / `deny` |
| `experimental.chat.system.transform` | system prompt assembly | the prompt blocks |
| `experimental.session.compacting` | before compaction | the compaction prompt |

`tool.execute.before` runs *before* the permission checks, not after: what a
call is allowed to touch is read off its arguments, so a rewritten path has to
be the one asked about.

### One deliberate divergence

TypeScript wraps each hook in `Effect.promise`, which turns a rejected hook
into a defect that aborts the turn — one broken third-party plugin can take
down the agent. `plugin.Trigger` reports the failure through the host's error
sink and continues; the output keeps every successful hook's edits. Callers
that need the strict behavior check the returned error, which the tool and
permission seams do.

### Writing one

[`examples/plugin-echo`](../examples/plugin-echo) is a complete process plugin
in ~150 lines, with the protocol written out. Nothing in it is Go-specific — a
plugin is an executable, not a library.

## ACP: editors driving gocode

`gocode acp` runs gocode as an [Agent Client Protocol](https://agentclientprotocol.com)
agent: an editor (Zed, JetBrains, Neovim plugins, …) launches it as a
subprocess and speaks newline-delimited JSON-RPC over its stdin/stdout. Both
stable protocol versions are served — **v1** and **v2** — picked per connection
in `initialize`, which is how the v2 migration guide asks agents to support
both. The implementation is `internal/acp`; the command is `cmd/gocode/cmd_acp.go`.

```json
// Zed settings.json
{
  "agent_servers": {
    "gocode": { "command": "gocode", "args": ["acp"] }
  }
}
```

```mermaid
flowchart LR
  E[editor] -- "stdin/stdout NDJSON" --> C[jsonrpc.Conn<br/>ordered dispatch]
  C --> A[acp.Agent]
  A -- "one per cwd, lazily" --> R1[runtime /repo-a]
  A --> R2[runtime /repo-b]
  R1 & R2 --> DB[(shared SQLite handle)]
  R1 -. "bus events" .-> A
  A -. "session/update" .-> E
```

### In-process, one runtime per directory

The agent drives the session service directly, as `gocode run` does, rather
than going through the HTTP server: the stdio process is the client. Every
session's `cwd` gets its own runtime (`bootStackWith` with an explicit
`Directory`), booted on first use and kept for the process: config, tools,
skills, commands, LSP and MCP are all rooted in the session's project, never
in the process working directory. The runtimes share one database handle, so
the single-writer semaphore stays process-wide. `session/list` reads the
database directly and boots nothing.

### What maps to what

| gocode | v1 | v2 |
|---|---|---|
| `session.next.text.delta` / `reasoning.delta` | `agent_message_chunk` / `agent_thought_chunk` | same, `messageId` required |
| `tool.called` | `tool_call` (pending) | first `tool_call_update` for the id |
| permission granted (gate wrapper) | `tool_call_update` `in_progress` | same |
| `tool.success` / `tool.failed` | `completed` / `failed`, output, `{path, oldText, newText}` diff | same, structured `changes` + `git_patch` diff; `cancelled` for interrupted |
| bash output | client terminal (if offered), else text | agent-owned display terminal: `terminal_update` + base64 `terminal_output_chunk` |
| `todowrite` | `plan` | `plan_update` (`planId: "todo"`) |
| primary agents | `modes` + `current_mode_update` + `mode` config option | `mode` config option |
| model / variants | `model` / `thought_level` config options | same, `configId`/`groupId` |
| turn end | `session/prompt` response `stopReason` | `state_update` `idle` + `stopReason` |
| permission ask | `session/request_permission` with a tool-call patch | same method, `title` + `command`/`tool_call` subject; `requires_action` while waiting |
| question tool | form `elicitation/create`, else permission options | same |

The v2 prompt response only acknowledges insertion (`{messageId}`); the turn
is reported through `state_update` (`running` → `requires_action` → `idle`).
An unrecognised or cancelled permission outcome is always a refusal.

### Client capabilities

A v1 client that advertises `fs.readTextFile`/`writeTextFile` gets the file
tools' reads and writes served through `fs/*`, so the agent sees and edits the
editor's unsaved buffers; one that advertises `terminal` gets the shell tool
run in its own terminal (`terminal/create` → `wait_for_exit` with timeout →
`output` → `release`). Both go through `tool.SessionEnv`, a per-session seam the
builtins consult — as do `additionalDirectories`, which widen the file tools'
sandbox for that session. v2 removed the client execution surface; there the
tools always run locally.

### Transport details

- stdout carries protocol messages only. `cmd_acp.go` duplicates the real stdout
  for the connection and points descriptor 1 at stderr, so no child process
  can write into the stream.
- Messages are handled in arrival order. A request that has to wait (a v1
  prompt lasts a whole turn; close and delete wait for it to stop) returns a
  `jsonrpc.Deferred`, which frees the queue at once, so `session/cancel`
  is never stuck behind the prompt it cancels.
- `$/cancel_request` cancels an in-flight request (answered `-32800`); JSON-RPC
  batch arrays are accepted; unknown `_`-prefixed methods are `-32601`, unknown
  notifications are ignored.
- Closing stdin cancels running turns, still answers every request already
  received, then exits.

### Authentication

`initialize` advertises every way to sign in, and `authenticate` /
`auth/login` runs the chosen one to completion. Secrets never cross the
protocol: form elicitation must not carry a password or key
(`protocol/v1/elicitation` "Form mode"), so anything secret is typed into a
one-time page gocode serves on `127.0.0.1` at an unguessable path
(`internal/loginpage`), which the client opens through **URL-mode
elicitation**. Login elicitations are request-scoped (`requestId` is the
`authenticate` request's id — no session exists yet), and
`elicitation/complete` follows once the page or provider flow finishes. A
client without URL elicitation gets the page opened in the user's browser by
the agent itself.

| Method id | Kind | What it does |
|---|---|---|
| `gocode-login` | agent | Succeeds when credentials already exist (stored, env var, or gocoder.org); `auth_required` (`-32000`) otherwise |
| `gocoder-login` · `gocoder-register` | agent | Log in to gocoder.org on the loopback page (`gocoder-register` first links to the website's signup page, where accounts are created): the same exchange as `gocode login` (session → named API key → `gocoder.json`), settings-sync restore included; a replaced account's key is revoked |
| `oauth:<provider>:<n>` | agent | A provider's OAuth flow (ChatGPT, GitHub Copilot, OpenCode, …): its consent or device page is handed to the client, the device code goes in the elicitation message. Non-secret prompts (Copilot deployment type) use form elicitation; without it, each prompt's default |
| `provider-api-key` | agent | Pick any catalog provider and paste its API key on the loopback page (default model's provider preselected) |
| `gocoder-terminal-login` · `gocoder-terminal-register` | terminal | `gocode acp --login --login-target=gocoder[-register]`: the interactive gocoder.org sign-in (`-register` opens the website's signup page in the browser first) |
| `gocode-terminal-login` | terminal | `gocode acp --login`: the interactive `gocode auth login` flow |

Terminal methods are only offered to clients advertising `auth.terminal`, and
`authenticate` refuses them by name. An interactive login answers through a
deferred reply, so the connection keeps serving other requests meanwhile;
cancelling the request (or 15 minutes passing) abandons it. A declined URL
or failed login is `auth_required` with the reason as its message.
`logout` / `auth/logout` remove the default provider's stored credential —
for the `gocoder` provider, that signs out of gocoder.org and revokes the key.

### Beyond the stable versions

Session forking is an RFD, not part of either version: it is offered as the
extension method `_gocode/session/fork`, advertised under
`capabilities._meta.gocode.fork`.

**Edit predictions** (inline completion and next-edit suggestions) follow
the Next Edit Suggestions RFD under extension names, advertised under
`_meta.gocode.nes` (UTF-16 positions): `_gocode/nes/start` and
`_gocode/nes/close`, the `_gocode/document/didOpen|didChange|didClose|didSave|didFocus`
notifications, `_gocode/nes/suggest` (returns `edit` suggestions), and
`_gocode/nes/accept|reject`. The model rewrites a small region around the
cursor, given the recent edits and nearby diagnostics. The rewrite is
reduced to minimal edits: a lone insertion at the cursor is a completion;
anything else is a next edit. Predictions use `small_model` when it is
configured (pick a fast, non-reasoning model), otherwise the default model,
at the model's lowest reasoning variant.

Fill-in-the-middle models complete at the cursor directly: with
`small_model` set to a Codestral model (`mistral/codestral-latest`),
completions go to the provider's `/fim/completions` endpoint with the text
before and after the cursor (sub-second, no rewrite to reconcile). The
completion is cut at the first blank line and must stay on the line when
code follows the cursor. When it has nothing to insert, the chat rewrite
looks for a next edit instead.

## Skills

Adjacent to all three: **skills** are markdown files describing a capability, loaded
on demand by the `skill` tool rather than sitting in the system prompt.

```
.gocode/skill/deploy.md
```

Discovered by `skill.Discover` and also exposed as slash commands — a skill
without a name collision becomes `/deploy`, which asks the model to load the
skill through the `skill` tool rather than pasting its body as the prompt, so
the timeline shows the compact skill-tool row. Keeping them out of the system
prompt is what makes many skills affordable: they cost tokens only when used.

What happens after the load depends on how the skill was invoked. A skill the
user asked for by name — `/deploy` — is loaded and nothing more: the command's
template tells the model to stop after loading and wait for the user's next
prompt before executing the skill's workflow. A skill the model loads itself,
because the task matched one in the `<available_skills>` block, has the
opposite rule, stated in that block's footer: continue inference and follow
the skill as part of the current task.

A small set of skills is **compiled into the binary** (embedded under
`internal/skill/builtin/`, loaded by `skill.Builtins`), so they are available
by default in every install — archive, bare binary, `go install` or Homebrew —
with no installer wiring. `configure-gocode` is one: the agent's own
configuration reference, loadable with the `skill` tool or as
`/configure-gocode`. They sit at the **bottom of the precedence order**: a
user skill of the same name — project or global — replaces the built-in
outright. `gocode debug skill` lists every skill the session would see and
where each came from.

---

[← HTTP API](08-http-api.md) · [Index](README.md) · [Next: Development →](10-development.md)
