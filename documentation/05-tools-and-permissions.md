# 5. Tools & permissions

[← Providers](04-providers.md) · [Index](README.md) · [Next: The TUI →](06-tui.md)

---

Tools are how the agent touches the world. Permissions are what stop it.

> How permissions **should behave** — precedence, save granularity, the prompt
> surface, revocation — is specified normatively in the
> [permissions recommendations](recomendations/PERMISSIONS_RECOMENDATIONS.md).
> This chapter explains how they are built; that document is the contract.

## The tool contract

Four methods (`internal/tool/registry.go`):

```go
type Tool interface {
    Name() string
    Description() string
    InputSchema() map[string]any     // JSON Schema, sent to the model
    Execute(ctx context.Context, input map[string]any) (string, error)
}
```

`Description` and `InputSchema` are **prompt engineering**, not documentation —
they are literally what the model reads to decide whether and how to call the
tool. A vague description produces a misused tool.

Tools needing to know which session called them implement an optional second
interface:

```go
type SessionAware interface {
    ExecuteWithContext(ctx context.Context, input map[string]any, exec ExecContext) (string, error)
}
```

`todowrite` uses this — a todo list belongs to a session, and the base
interface deliberately doesn't leak session identity to tools that don't need
it.

The registry advertises tools in **sorted order** (`Names()`), so the prompt
sent to the model is byte-identical across runs. That matters for provider-side
prompt caching: unstable ordering would miss the cache on every request.

## The built-ins

15 built-in tools: 14 registered by `builtins.RegisterWith` (some
conditional, below) plus `task`, which registers during `bootStack()` once
the sub-agent spawner exists:

```mermaid
mindmap
  root((tools))
    Read
      read
      glob
      grep
    Write
      write
      edit
      apply_patch
    Execute
      bash
    Reach out
      webfetch
      websearch
    Coordinate
      task
      todowrite
      skill
      question
    Plan
      plan_enter
      plan_exit
```

| Tool | Does | Notes |
|---|---|---|
| `read` | read a file | line-numbered; 2000 lines or 50 KB a page; ends with a note saying whether more follows |
| `write` | create/overwrite | refuses to overwrite a file the session has not read; diagnostics after |
| `edit` | string replacement | fails if the target isn't unique or the file changed since it was read; see below |
| `apply_patch` | multi-hunk structured patch | for larger coordinated edits |
| `glob` | find files by pattern | `doublestar`, honours ignore rules; 500 paths unless `limit` says otherwise |
| `grep` | search file contents | 200 matches unless `limit` says otherwise |
| `bash` | run a command | permission-gated, see below |
| `webfetch` | fetch a URL | |
| `websearch` | search the web | |
| `task` | spawn a sub-agent | its own session; optional `model` arg (`provider/model`) overrides the child's model; see [runner](03-session-runner.md) |
| `todowrite` | maintain a task list | session-scoped |
| `skill` | load a skill's instructions | |
| `question` | ask you a question | blocks the turn on your answer |

Registration is conditional — `todowrite` needs a database, `skill` needs a
skill registry, `question` needs an asker, and the plan tools need an agent
switcher. A headless run without a UI simply doesn't advertise `question`,
rather than advertising a tool that would hang.

The same reasoning applies per agent. A tool the agent's rules deny for
**every** resource is left out of the request (`Runner.advertisedTools`,
`permission.Disabled`): the `explore` sub-agent is not shown `edit`, and only
`build` is shown `question`. A tool denied for some resources stays — plan
mode's `edit`, which is allowed under the plans directory.

### How `edit` finds its target

`oldString` is matched exactly first. When that finds nothing, two forgiving
matchers are tried in order (`edit_match.go`):

1. **Whitespace-tolerant** — line by line, ignoring indentation, trailing
   spaces and runs of inner whitespace. When the model's indentation was off
   by a constant prefix, `newString` is shifted to the file's depth.
2. **Escape-tolerant** — `oldString` with literal `\n`, `\t`, `\"` written
   out as two characters is unescaped and matched exactly.

Either way the result says the match was inexact, and more than one match is
still an error unless `replaceAll` is set. Upstream's fuzzier block-anchor
matchers are not ported: they can pick the wrong block.

### Stale files

`read`, `write` and `edit` record each file's modification time per session
(`filestate.go`). `edit` refuses a file that changed on disk after the session
last read it; `write` additionally refuses to overwrite an existing file the
session never read. The record is per process, and is skipped when an ACP
client serves the file system.

### What a result may cost

Every result passes through the runner before it is stored
(`internal/session/tool_output.go`):

- Over **2000 lines or 50 KB**, the model gets the head, and the complete
  output is written to `<data>/tool-output/<callID>.txt` with the path stated
  in the result. The file tools may read that directory. Files are deleted
  after seven days. `read` is exempt — it pages itself and says where to
  continue.
- A tool that **fails with output** — a build or test run that exits non-zero
  — keeps it: the stored error is the output followed by the failure.
- 512 KiB remains the hard cap on what is persisted at all.

## The permission engine

Three effects, and a default that matters:

```go
Allow  Effect = "allow"
Deny   Effect = "deny"
Ask    Effect = "ask"
```

Evaluation (`permission.Evaluate`) walks every ruleset and returns the **last**
match — later rules override earlier ones — falling back to **`Ask`** when
nothing matches:

```go
if match == nil {
    return Rule{Action: action, Resource: "*", Effect: Ask}
}
```

Unknown means ask. A tool nobody wrote a rule for prompts rather than silently
proceeding.

```mermaid
flowchart TD
  A["tool call"] --> B["Evaluate(action, resource)"]
  B --> C{"effect"}
  C -->|allow| D["execute"]
  C -->|deny| E["refuse, tell the model why"]
  C -->|ask| F["publish permission request"]
  F --> G["client shows dialog"]
  G --> H{"your answer"}
  H -->|once| D
  H -->|always| I["persist rule"] --> D
  H -->|reject| E

  style D fill:#065f46,stroke:#047857,color:#ecfdf5
  style E fill:#7f1d1d,stroke:#dc2626,color:#fee2e2
```

A denial fails *the tool call*, not *the turn*. `Engine.Assert` returns an
error, `executeTool` propagates it, and the runner publishes `tool.failed`
carrying the reason. The model reads that as a failed tool and can try another
approach — the session does not abort.

### Defaults

```go
{Action: "*",                  Resource: "*",             Effect: Allow},
{Action: ExternalDirectoryAction, Resource: "*",          Effect: Ask},
{Action: DoomLoopAction,       Resource: "*",             Effect: Ask},
{Action: "read",               Resource: "*.env",         Effect: Ask},
{Action: "read",               Resource: "*.env.*",       Effect: Ask},
{Action: "read",               Resource: "*.env.example", Effect: Allow},
```

Read as a sequence: permissive by default, then carve out the dangerous cases.
Leaving the working directory asks. Reading `.env` asks — but `.env.example`,
which is committed and contains no secrets, doesn't.

`doom_loop` is raised by the runner, not by a tool: when a call repeats the
two before it exactly — same tool, same input — the third stops to ask before
it runs. Its resource is the tool's name. Set `"doom_loop": "allow"` to turn
the guard off, or `"deny"` to make a loop fail instead of asking.

An agent with no permission configuration at all gets
`MissingAgentPermissions` — deny everything. A misconfigured agent is inert,
not omnipotent.

### `external_directory`

This is the guard that took real work to get right. A tool reaching outside the
working directory must ask — but "outside" is harder than it looks:

```sh
cat > /tmp/x.go        # obviously outside
cd /tmp && cat > x.go  # the cd hides it
cat > ../../etc/hosts  # relative escape
```

`internal/tool/builtins/shellscan.go` parses the command with
[`mvdan.cc/sh/v3/syntax`](https://pkg.go.dev/mvdan.cc/sh/v3/syntax) — a real
shell parser, not a regex — and walks the AST for path arguments to commands in
`pathCommands`.

Both the root and the candidate path are **canonicalised** before comparison,
which on macOS matters more than you'd expect: `/var` is a symlink to
`/private/var`, so a naive prefix check lets `/var/...` escape a
`/private/var/...` root.

> This was a real reported bug: bash wrote outside the working directory
> without prompting. Regexes cannot fix it, because the shell grammar decides
> what a path even is.

#### The grant is a subtree, not a file

The scan reports **directories**, and the permission resource is a glob over
one — `/srv/data/*`, never `/srv/data/one.txt`. Since `*` compiles to `.*`,
which crosses `/`, approving `/srv/data/*` also covers `/srv/data/sub/deeper/`
and everything in it. A sibling like `/srv/other/` is not covered: the grant
widens down, never sideways.

> A second reported bug lived here: the prompt reappeared on almost every
> command, because "allow always" was doing nothing. Two independent defects,
> either one sufficient to cause it — the runner never set `Save` on the
> permission input, so `Engine.Reply`'s `len(Save) > 0` guard skipped the
> write; and `main.go` passed a `nil` `SavedStore`, so there was nowhere to
> write to. `TestExternalDirectoryAlwaysIsAskedOnce` fails if either is
> reverted.

### Rules from config

```jsonc
{
  "permission": {
    "bash": "ask",
    "external_directory": "ask",
    "read": { "*.env": "ask", "*.env.example": "allow" },
    "webfetch": "allow"
  }
}
```

### Rules saved at runtime

Answering **"allow always"** writes to the `permission` table
(`internal/session/permission_saved.go`), scoped to the **project**, not the
session — so a directory approved once stays approved in every later session in
the same worktree, across restarts.

What gets saved is the request's `Save` list, which is deliberately not the
same as the resources being asked about. Both columns match what the
TypeScript tool passes to `permission.assert`:

| Action | Resource (asked about) | Saved by "always" |
|---|---|---|
| `read` · `edit` · `write` | the path | `*` |
| `apply_patch` | **every file the patch touches** | `*` |
| `bash` | the command | **command prefix + `" *"` (arity)** |
| `external_directory` | `dir/*` | `dir/*` |
| `doom_loop` | the tool's name | that tool |
| `glob` · `grep` | the pattern | `*` |
| `webfetch` | the URL | `*` |
| `websearch` | the query | `*` |
| `skill` | the skill's name | that skill |
| `task` | the subagent type | `*` |
| `todowrite` | `*` | `*` |

The asymmetry is the point. For the file tools the question a person answers is
"may you read files", not "may you read this one path" — saving the path would
re-ask for the next file. For `bash` and `skill` it inverts: one approval must
not become "run anything" or "load any skill".

> Getting the **resource** column wrong is not cosmetic. An unmapped field
> falls through to `"*"`, and `"*"` on the *input* side of a match is a
> literal, not a wildcard: `Evaluate("edit", "*", rules)` matches neither an
> allow nor a deny written against a path pattern. Four tools were reading
> `input["path"]`, a field they do not have — `webfetch`, `websearch`, `skill`
> and `apply_patch` — so every URL-, query- and path-scoped rule silently
> stopped applying to them. For `apply_patch` that was a bypass: `"edit":
> {"*.env": "deny"}` stopped the edit tool while the identical change went
> through as a patch.

`apply_patch` is the one tool whose resources are not one input field away —
its targets are inside the patch text — so it implements
`tool.PermissionResourced` and parses them out. A move reports both paths;
the destination is as much a write as the source.

`permission.Rule`s built from the table are merged in after the agent's
configured rules, and `Evaluate` takes the **last** match, so a saved allow
beats a configured ask — but never a configured `deny`, which is checked first
and on its own.

## The permission round trip

Permissions are asynchronous. The runner publishes a request and waits; some
client answers over HTTP:

```mermaid
sequenceDiagram
  participant R as Runner
  participant DB as SQLite
  participant S as Server
  participant T as TUI
  participant U as You

  R->>DB: permission request
  R->>R: block this tool call
  DB-->>S: event
  S-->>T: SSE
  T->>U: dialog
  U->>T: "allow once"
  T->>S: POST /api/permission/{id}/reply
  S->>DB: record reply
  DB-->>R: unblock
  R->>R: execute the tool
```

Because it round-trips through the store, **any** client can answer — the TUI,
a script hitting the API, a web UI. And the request survives a client
disconnect: reconnect and the dialog is still there.

`--auto` answers asks automatically — no one is interrupted — while
configured denies keep being enforced (the `AutoAnswerGate` wrapping the same
engine; it never writes a grant). `--yolo` / `--dangerously-skip-permissions`
drop the gate entirely by setting `stack.Runner.Permissions = nil`, denies
included, and print a warning saying so. The second tier is exactly as
dangerous as it sounds and is meant for throwaway containers.

## Writing a tool

```go
type MyTool struct{}

func (t *MyTool) Name() string        { return "my_tool" }
func (t *MyTool) Description() string { return "Does the thing. Use when..." }

func (t *MyTool) InputSchema() map[string]any {
    return map[string]any{
        "type": "object",
        "properties": map[string]any{
            "target": map[string]any{
                "type": "string",
                "description": "What to operate on",
            },
        },
        "required": []string{"target"},
    }
}

func (t *MyTool) Execute(ctx context.Context, input map[string]any) (string, error) {
    target, _ := input["target"].(string)
    return "did the thing to " + target, nil
}
```

Then `registry.Register(&MyTool{})` in `builtins.go`.

Three things to get right:

1. **Return errors as errors.** The runner turns them into `tool.failed` events
   and shows the model the message — so write messages *for the model*.
2. **Respect `ctx`.** Cancellation is how interrupt works; a tool ignoring it
   blocks Ctrl-C.
3. **Go through `Resolver`** for filesystem access, so path restrictions and
   the `external_directory` gate apply. Bypassing it bypasses permissions.

### …without recompiling

A tool can also come from a **plugin**, which does not have to be Go and does
not have to be in this repo. A plugin declares its tools in its handshake
manifest and `plugin.RegisterTools` bridges each one into this same registry,
so from the runner's side it is a `tool.Tool` like any other — same
advertisement, same permission gate, same `ExecContext`.

The bridge drops the `title` and `metadata` a plugin returns, because the
registry's contract is a plain string; they stay available to the
`tool.execute.after` hook. See [Plugins](09-integrations.md#plugins).

## Plugin hooks on this path

Three hooks sit on the tool path, and one on the permission path:

| Hook | Where | Can |
|---|---|---|
| `tool.definition` | advertisement | rewrite the description and JSON Schema the model sees |
| `tool.execute.before` | before the permission checks | rewrite the call's arguments |
| `tool.execute.after` | after settlement | rewrite the output the model sees |
| `permission.ask` | before the user is interrupted | answer `allow` / `deny`, or defer with `ask` |

The ordering of `tool.execute.before` is deliberate: it runs **before** the
permission checks, not after. What a call is allowed to touch is read off its
arguments, so a plugin that rewrites a path must have that path be the one
asked about — otherwise a rule like `"edit": {"*.env": "deny"}` could be
sidestepped by rewriting the target after the check.

`permission.ask` only short-circuits on an explicit decision; the default
status leaves the engine's own evaluation in charge.

---

[← Providers](04-providers.md) · [Index](README.md) · [Next: The TUI →](06-tui.md)
tui.md)
