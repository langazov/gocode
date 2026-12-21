# 3. The session runner

[← Data model](02-data-model.md) · [Index](README.md) · [Next: Providers →](04-providers.md)

---

`internal/session/runner.go` is the agent. Everything else exists to serve this
loop.

Its contract, from the source:

> promote inbox rows, translate projected history, stream exactly one provider
> turn per attempt, settle local tool calls durably, and continue while work
> remains.

## The loop

```mermaid
flowchart TD
  START(["Run(sessionID)"]) --> PEND{"pending input?"}
  PEND -->|no, and not forced| DONE(["return"])
  PEND -->|yes| FAIL["failInterruptedTools<br/><i>close out orphans from a crash</i>"]
  FAIL --> OUTER["outer loop: queued work"]
  OUTER --> INNER["inner loop: continuation steps"]
  INNER --> TURN["runTurn(step)"]
  TURN --> CONT{"needs<br/>continuation?"}
  CONT -->|yes — model called tools| INNER
  CONT -->|no| STEER{"new steer<br/>input arrived?"}
  STEER -->|yes| INNER
  STEER -->|no| QUEUE{"queued input<br/>waiting?"}
  QUEUE -->|yes| OUTER
  QUEUE -->|no| DONE

  style TURN fill:#065f46,stroke:#047857,color:#ecfdf5
  style DONE fill:#1e3a5f,stroke:#2563eb,color:#dbeafe
```

Two nested loops, doing different jobs:

- The **inner loop** continues one logical request. The model called a tool, so
  it needs another turn to see the result. `step` increments here, and stops at
  `MaxSteps`.
- The **outer loop** picks up the *next* request. You asked two things while it
  was busy; the second runs after the first completes.

### Steer vs. queue

Input arrives with a delivery mode (`internal/session/prompt.go`):

| Mode | Behaviour |
|---|---|
| `steer` | joins the **current** request — checked after every step, so it interrupts mid-task |
| `queue` | waits for the current request to finish entirely |

Steering is what makes "no, use the other API" work while the agent is three
tool calls deep. It's checked at every continuation point, so it lands at the
next step boundary rather than corrupting a turn in flight.

## One turn

```mermaid
sequenceDiagram
  autonumber
  participant R as runTurnAttempt
  participant DB as SQLite
  participant P as Provider
  participant T as Tools

  R->>DB: promote pending input → prompted
  R->>DB: read projected history
  R->>R: translate to llm.Request (to_llm.go)
  R->>DB: publish step.started
  R->>P: Stream(request, emit)

  loop streaming
    P-->>R: text.delta / reasoning.delta
    R->>DB: publish (batched)
    P-->>R: tool.called
    R->>DB: publish tool.called
    R->>T: dispatch (≤8 concurrent)
  end

  P-->>R: finish
  T-->>R: settlements
  R->>DB: publish tool.success / tool.failed
  R->>DB: publish step.ended (usage, cost)
```

### Where plugins get a say

Four points in that sequence are plugin seams, all in `runner_plugins.go`:

| Step | Hook |
|---|---|
| advertising tools | `tool.definition` |
| assembling the system prompt | `experimental.chat.system.transform` |
| after the request is built (last, so it can override the reasoning variant too) | `chat.params` |
| dispatching and settling a tool | `tool.execute.before` / `after`, `permission.ask` |

Each helper returns immediately when no plugin registered that hook, so a build
with none runs exactly the code it ran before the seams existed. A hook that
fails is reported and skipped rather than failing the turn — see the
[divergence note](09-integrations.md#one-deliberate-divergence).

### The cancellation subtlety

This line in `runTurnAttempt` is load-bearing:

```go
// Publishes and DB writes settle durably and must survive interruption of
// the provider stream; only the stream itself observes cancellation.
ctx := context.WithoutCancel(runCtx)
```

When you press Ctrl-C, the *provider stream* must stop immediately — that's
what you asked for. But the events already produced must still commit. If the
whole context were cancelled, an interrupt would leave the database describing
a turn that started and never ended, and the next run would find torn state.

So the runner splits them: `runCtx` cancels the stream, `ctx` (uncancellable)
carries every write. Interruption is a clean stop, not an abort.

`failInterruptedTools` handles the other side — a process killed mid-tool
leaves `tool.called` with no outcome, and the next run closes those out as
failures before doing anything else.

### Holds: outages and rate limits

Two failure classes are *held* rather than settled (`netretry.go`). The step
is re-attempted, not failed, because re-issuing it costs nothing and succeeds
a minute later:

| Hold | Cause | Wait |
|---|---|---|
| network outage | the request never reached the provider (`isTransportFailure`: DNS, refused, reset, mid-body EOF, stall) | backoff, doubling 2s→30s, cut short when the link comes back |
| rate limit | a 429 that *states* a retry time (`llm.RateLimitError` with a known hint) | **exactly** the provider's number — no doubling, no jitter, no early exit |

Both share one budget per turn (`transportRetryBudget`, 5 minutes). When it
runs out the user is asked whether to keep waiting; declining settles the
turn with the real error. A headless runner (subagent, no asker) never asks.

The rate-limit wait is served verbatim for a reason: the provider scheduled
the retry, so backing off against its number both risks another 429 (too
early) and wastes an open window (too late). A hint that outlasts the budget
asks *before* waiting — its length is known, so the user decides up front.
A 429 with no stated time settles as the failure it always was; a hint past
`rateLimitRetryCap` (10 minutes) reads as a quota, not a window, and settles
too.

Inbox promotion happens once per turn, before the first attempt, so a held
step re-attempts the same request rather than pulling the next queued one in.

The guard on both is *dispatch, not silence*: a step that already called a
tool may have written a file or run a command, and is never re-run whatever
stopped it. A partial message from the held attempt is retracted
(`step.discarded`) so the re-issue starts from the history the first one saw.

## The system prompt

`Runner.systemPrompt` (`internal/session/system.go`) builds it on every step,
most stable block first:

1. **The charter** — the agent's own prompt, or `prompt/base.txt` for an agent
   that defines none (every built-in one except `explore`).
2. **The environment** — working directory, whether it is a git repository,
   platform, the session's start date, and the model.
3. **Instruction files** — the global `AGENTS.md` (or `~/.claude/CLAUDE.md`),
   then the project's `AGENTS.md` / `CLAUDE.md` from the repository root down
   to the working directory, then the config's `instructions` entries. Each is
   its own block, headed `Instructions from: <path>`.
4. **`<available_skills>`**, then the **MCP servers' own instructions**.

The plugin `system.transform` hook runs over the result.

Nothing in it reads the clock or the working tree, on purpose. The system
prompt heads the provider's prompt cache, and on Anthropic models with
preserved thinking a stored thinking block is bound to everything before it —
a prompt that changed at midnight would invalidate the reasoning already in
the conversation. Hence a start date rather than today's.

Tools the agent's rules deny for every resource are left out of the request
(`Runner.advertisedTools`, porting `PermissionNext.disabled`): `explore` is not
shown `edit`. A tool denied only for some resources stays.

## Continuation and MaxSteps

A turn "needs continuation" when the model called tools: it hasn't finished, it
just wants results. `MaxSteps` bounds this so a confused model can't loop
forever.

Hitting the cap doesn't error out. The runner sets `tool_choice: none` and
appends `MaxStepsPrompt` as a user message — a directive that demands a text
summary. Tools stay declared on that request, because history already holds
tool calls and providers reject those in a request with no tools; and the
directive is a user turn, because a trailing assistant message is a prefill.
A provider that ignores `tool_choice` anyway has its call recorded as refused:
nothing runs, and the turn does not continue.

```
CRITICAL - MAXIMUM STEPS REACHED
...
1. Do NOT make any tool calls
2. MUST provide a text response summarizing work done so far
3. This constraint overrides ALL other instructions
```

You get a report of what happened instead of a truncated transcript.

Two more things keep a turn from ending, or running, in the wrong place:

- **Truncation.** A step that ends with finish `length` / `max_tokens` and no
  tool call was cut off by the output limit. The runner admits
  `TruncationContinuePrompt` as a steer and runs another step, at most three
  times in a row. The nudge is a durable message, not something appended to
  one request, so later requests replay the conversation the model really had.
- **Doom loop.** A tool call identical — same tool, same input — to the two
  before it stops to ask under the `doom_loop` permission before it runs
  (`doomloop.go`). The comparison runs across steps, back to the newest user
  message.

## Tool results

A tool's result passes through `executeTool` on its way to the transcript:

- A tool that fails **with output** (a command that printed errors and exited
  non-zero) has that output kept: the model reads the output, then the error.
- A result over 2000 lines or 50 KB is cut to its head and written in full to
  `<data>/tool-output/<callID>.txt`; the model is told the path and can `grep`
  or `read` it. `read` is exempt — it pages itself. Files are removed after
  seven days.

## Compaction

The proactive check budgets against the turn model's own context window,
resolved from the models.dev catalog through `Runner.ContextLimitResolver`
(the static `Runner.ContextLimit`, 200k, is only the fallback for models the
catalog does not know). When history approaches that boundary, `compactIfNeeded`
runs before the turn is built. When history outgrows the window anyway, the
provider rejects the request and `runTurn` catches exactly this case to recover:

```mermaid
flowchart TD
  A["runTurnAttempt"] --> B{"errContextOverflow?"}
  B -->|no| Z["return result"]
  B -->|yes| C["resolve agent + model"]
  C --> D["Compactor.Compact(history)"]
  D --> E{"compacted?"}
  E -->|no| F["settle step.failed<br/>with the provider's error"]
  E -->|yes| G["runTurnAttempt — retry once"]

  style G fill:#065f46,stroke:#047857,color:#ecfdf5
  style F fill:#7f1d1d,stroke:#dc2626,color:#fee2e2
```

The check sizes the request from the last settled step's reported usage — an
exact count of everything up to it — plus an estimate of what was added since
(`estimateRequestTokens`). Only a session with no usage on record is estimated
whole.

Before anything is summarised, `pruneToolOutputs` tries the cheap fix: tool
outputs older than the newest 40k tokens of output, outside the last two user
turns, are marked `time.pruned` by a `session.next.tool.pruned` event and sent
from then on as `[Old tool result content cleared]`. The transcript keeps them.
If that frees at least 20k tokens and brings the request back under the
threshold, no summary is made.

Detection is by error-string matching (`overflowMarkers` in `compaction.go` —
`"context length"` and friends), because providers signal this inconsistently
and none of them use a distinguishable status code.

`Compact` itself:

1. `selectHistory` splits the conversation at `KeepTokens` — an older **head**
   to summarise, and **recent** messages to keep verbatim.
2. `latestCompaction` finds any previous summary, so repeated compactions
   summarise the summary rather than losing the early conversation entirely.
3. It publishes `compaction.started`, then runs a **separate provider stream**
   with the summarisation prompt — this is an extra model call, not free. The
   text to summarise is cut from the front to fit the model's window, so the
   summary request cannot itself overflow.
4. The todo list, when there is one, is prepended to the verbatim tail.
5. The summary is stored as a message and `compaction.ended` is published.

The boundary is the compaction message itself: `latestCompaction` scanning
history is what makes later turns start from the summary. (The schema also
declares `session_context_epoch`, carried over from the TypeScript port — the
Go compaction path does not currently write it.)

Failure is soft. If the summarisation stream errors or returns empty, `Compact`
returns `false` and the step is settled as failed with the provider's own
overflow error, so the transcript says why the turn stopped.

The retry happens **once**. If the compacted history still overflows, that
error is settled the same way — the alternative is an infinite compaction loop.

The summary stream observes the run context, so an interrupt stops a
compaction in progress; the compaction events around it still commit.

## The coordinator

`Coordinator[Key]` (`coordinator.go`) guarantees one drain per session at a
time:

```mermaid
stateDiagram-v2
  [*] --> Idle
  Idle --> Running: Wake()
  Running --> Running: Wake() sets pendingWake
  Running --> Draining: drain returns
  Draining --> Running: pendingWake was set
  Draining --> Idle: nothing pending
  Running --> Stopping: Stop()
  Stopping --> Idle
```

The `pendingWake` flag is the interesting part. A wake-up arriving mid-drain
does **not** queue a second drain — it marks that one more pass is needed after
the current one finishes. Ten rapid wake-ups collapse into at most one extra
pass, so a burst of typing can't stack up drains.

## Sub-agents

The `task` tool spawns a child session (`spawn.go`):

```mermaid
flowchart LR
  P["Parent session"] -->|task tool| C1["Child session"]
  P -->|task tool| C2["Child session"]
  C1 --> R1["own Runner<br/>own coordinator entry"]
  C2 --> R2["own Runner<br/>own coordinator entry"]
  R1 -.->|result as tool output| P
  R2 -.->|result as tool output| P
```

Children are real sessions: their own row, own event stream, own history. They
appear under `/api/session/{id}/children` and the TUI can open them.

`subagent_depth` caps nesting so an agent cannot recursively spawn without
bound — it defaults to `1` (`DefaultSubagentDepth`), meaning sub-agents cannot
themselves spawn sub-agents until you raise it. Exceeding the cap returns a
message telling the model to stop, not an error.

Permissions are **inherited and narrowed** by `subagent_permissions.go` — a
child can never hold rights its parent lacked.

**Model inheritance** (`spawn.go` `resolveChildModel`): a fresh child resolves
its model as (1) an explicit `model` argument on the task call
(`provider/model`), then (2) the subagent's own configured model, then (3) the
parent session's current model — the pinned column a mid-session
`POST /api/session/{id}/model` switch wrote, else the parent agent's
configured model — with the parent's reasoning variant travelling along. With
no winner the child resolves through the runner default, which is what the
parent itself runs. A `task_id` resume re-pins only when the call carries an
explicit `model` argument; a plain resume keeps the child's own state so the
parent's later switches cannot reach back into it.

## Cost accounting

`stepCost` prices each step from the models.dev catalog, distinguishing four
token classes:

| Class | Note |
|---|---|
| input | fresh prompt tokens |
| output | generated tokens |
| `cache_read` | replayed context — typically ~10% of input price |
| `cache_write` | establishing a cache entry — typically more than input |

Costs accumulate onto the session and surface in the TUI footer and
`gocode stats`. Cache classes are tracked separately because with prompt
caching they dominate the bill, and conflating them into "input" makes the
number wrong by an order of magnitude.

---

[← Data model](02-data-model.md) · [Index](README.md) · [Next: Providers →](04-providers.md)
