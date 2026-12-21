# 4. Providers & models

[← Session runner](03-session-runner.md) · [Index](README.md) · [Next: Tools →](05-tools-and-permissions.md)

---

Three concerns, deliberately kept separate:

```mermaid
flowchart LR
  A["<b>Catalog</b><br/>internal/modelsdev<br/><i>what models exist</i>"]
  B["<b>Transforms</b><br/>internal/provider<br/><i>how to reach one</i>"]
  C["<b>Clients</b><br/>internal/llm<br/><i>how to speak to it</i>"]
  A --> B --> C
```

A model you can *name* (catalog), *authenticate to* (transform), and *stream
from* (client) are three different problems. Conflating them is why provider
support usually rots.

## The catalog

Model metadata — context limits, pricing, capabilities — comes from
[models.dev](https://models.dev). Fetching it at startup would make the tool
unusable offline, so there are three sources in strict order:

```mermaid
flowchart TD
  A["Get()"] --> B{"cache file on disk?"}
  B -->|yes| C["use it"]
  B -->|no| D["decode embedded snapshot<br/><i>catalog.json.gz</i>"]
  D --> E["try live fetch"]
  E -->|ok| F["write cache, use fresh"]
  E -->|fails| G["keep the snapshot<br/><i>log, don't fail</i>"]

  style D fill:#1e3a5f,stroke:#2563eb,color:#dbeafe
  style G fill:#78350f,stroke:#d97706,color:#fef3c7
```

The **embedded snapshot** is `catalog.json.gz`, compiled into the binary with
`//go:embed` — 4.2 MB of JSON compressed to about 431 KB. A brand-new install
on an air-gapped machine still knows every model's context window and price.

`Refresh` re-fetches when the cache is older than the TTL, and
`StartBackgroundRefresh` does it off the startup path so a slow network never
delays the first prompt.

> **Failure is never fatal here.** A fetch error logs and falls back. The
> catalog is metadata; being slightly stale is vastly better than not starting.

## Transforms

A **transform** adapts one provider's quirks onto the generic client. The
registry lives in `internal/provider/transform.go`, and each provider
implements only the interfaces it needs:

| Interface | Answers |
|---|---|
| `Transform` | how do I build a request for this provider? |
| `AuthProvider` | how does a user log in? |
| `ModelSource` | what models does this account actually have? |
| `Refresher` | how do I renew an expiring token? |
| `CatalogOverlay` | what does this provider change about catalog entries? |

Implemented transforms:

| File | Handles |
|---|---|
| `transform_anthropic.go` | Anthropic direct + OAuth |
| `transform_openai.go` | OpenAI and OpenAI-compatible endpoints; routes ChatGPT subscriptions to the codex backend |
| `transform_azure.go` | Azure deployment-name URL shape |
| `transform_copilot.go` | GitHub Copilot — device flow, live model list |
| `transform_snowflake.go` | Snowflake Cortex |
| `transform_opencode.go` | the opencode Zen hosted gateway |

`ApplyOverlays` composes them: a provider can rewrite base URLs, inject
headers, add models, or hide models it can't serve — without the generic client
knowing any provider names.

### The ChatGPT subscription path

A ChatGPT Pro/Plus login is **not** an API-key-equivalent credential. Its
token authorizes only `chatgpt.com/backend-api/codex` — posted to
`api.openai.com` as a plain bearer it fails with
`401 Missing scopes: api.responses.write`, indistinguishable from a bad key.
`transform_openai.go` therefore does three things when (and only when) the
stored OAuth credential is the one in use — an env or configured API key is
an explicit API-billing choice and wins the resolution untouched:

1. rewrites the endpoint to the codex backend and switches the wire protocol
   to Responses (`internal/llm/openairesponses`; the backend requires
   `store:false`, which that client already sends);
2. adds the `chatgpt-account-id` header from the credential — captured at
   login, or recovered from the access token's JWT claims for logins stored
   by older builds, so nobody has to re-login;
3. sets `Options.DropMaxOutputTokens`, because the codex backend rejects the
   Responses-API `max_output_tokens` parameter outright — every request
   carrying it fails `400 {"detail":"Unsupported parameter:
   max_output_tokens"}` while api.openai.com accepts it, so the client-side
   cap the runner derives from the catalog goes unsent and the backend
   enforces its own limit;
4. gates the model list (`ModelSource`) to the families the plan can run,
   and strips per-model endpoint overrides that would route around the
   rewrite.

The upstream bug this mirrors: opencode V2 issue #34765, fixed in PR #34843.

### A caching lesson worth keeping

`transform_copilot.go` carries a comment about a real regression. Copilot needs
a live model list, and the naive placement of that call — inside `Apply`, which
`Fallback` invokes in a loop — added ~140 ms to *every request*.

The fix was a TTL cache keyed on **base URL and token together**:

```go
key := baseURL + "\x00" + token
```

Keying on the URL alone would serve one account's model list to another. The
cache also stores *failures* deliberately: without that, an unreachable Copilot
endpoint would be retried on every single request.

## Authentication

Three method types (`authmethods.go`):

| Type | Flow | Stored |
|---|---|---|
| `env` | read an environment variable | nothing |
| `key` | paste an API key | the key, in `auth.json` |
| `oauth` | browser or device-code flow | access + refresh + expiry |

```mermaid
sequenceDiagram
  participant U as You
  participant C as gocode
  participant P as Provider

  U->>C: gocode providers login
  C->>U: pick a provider, pick a method
  alt OAuth device flow (RFC 8628)
    C->>P: POST /device/code
    P-->>C: user_code + verification_uri
    C->>U: "open this URL, enter ABCD-1234"
    loop until authorised
      C->>P: poll /token
    end
    P-->>C: access + refresh token
  else API key
    U->>C: paste key
  end
  C->>C: store in auth.json (0600)
```

OAuth implementations use **PKCE** (RFC 7636) where the provider supports it,
so the flow is safe on a shared machine.

### Token refresh

`ResolveCredential` refreshes inside a **five-minute window** before expiry
rather than on expiry. A token that passes the check at request-build time but
dies mid-stream produces a confusing mid-turn failure; the window makes that
essentially impossible.

### Login prompts

`WithLoginPrompt(ctx, fn)` puts the "open this URL / enter this code" callback
in the context. The CLI prints it; the TUI renders it in a dialog. The OAuth
code itself doesn't know which is attached, so one implementation serves both
front ends.

## Clients

`internal/llm` holds one package per **wire format**, not per vendor:

```mermaid
flowchart TD
  R["Runner"] --> SC["llm.StreamClient<br/><i>Stream(req, emit) error</i>"]
  SC --> A["anthropic/"]
  SC --> O["openai/"]
  SC --> G["gemini/"]
  O -.->|same wire format| AZ["Azure"]
  O -.->|same wire format| CP["Copilot"]
  O -.->|same wire format| CM["…compatible endpoints"]

  style SC fill:#065f46,stroke:#047857,color:#ecfdf5
```

The interface is deliberately tiny:

```go
type StreamClient interface {
    Stream(ctx context.Context, request Request, emit func(StreamEvent)) error
}
```

One turn, events out through `emit`, error on failure. Everything
provider-specific — retries, header shapes, reasoning-block encoding — lives
behind it. This is why the runner has no provider branches.

`StreamEvent` carries text deltas, reasoning deltas, tool calls, usage, cost
and errors through a single channel, in the order the provider produced them.

A provider whose reasoning comes in delimited blocks also emits
`reasoning-end` when one closes, carrying what the block needs to be sent
back. Only the Anthropic adapter does today.

### Thinking blocks on Anthropic

Anthropic signs each thinking block and requires it — signature included — on
the request that returns that step's tool results. The adapter reads the
`signature_delta`, the runner stores one reasoning part per block, and
`convertMessage` sends each back as it came: `thinking` with its signature
(even when its text is empty), or `redacted_thinking` with its data. A block
with no signature is left out for Anthropic, Bedrock and Vertex, and sent
unchanged to other services that only borrow the wire format.

Newer models also bind a thinking block to everything before it — system
prompt, tools, earlier messages — and answer 400 "bound to a different
conversation" when that prefix changed. The runner keeps requests append-only
where it can, but compaction, pruning, plan mode's reminder and an MCP server
connecting mid-session all change the prefix deliberately. `prefix.go`
recovers: the request is re-sent once with
`thinking.block_binding.prefix_mismatch_behavior: "drop_block"` (or, with
thinking off, with the thinking blocks removed), and the conversation is
remembered so later requests do the same without a failed first attempt.

### Rate limits

A 429 from any wire format is lowered to `llm.RateLimitError`
(`rate_limit.go`), carrying the provider's own answer to "how long?" wherever
it stated one — the standard `Retry-After` header, Gemini's typed
`retryDelay` in its error details, or the "Please try again in 1.728s" prose
OpenAI writes into the body. The session runner waits out exactly that time
and re-runs the step; see [the session runner's
holds](03-session-runner.md#holds-outages-and-rate-limits).
A 429 that states no time carries no hint and settles as a failure, as it
always did.

### Provider-executed tools

Some providers run tools server-side (web search, most commonly). Those arrive
with `ProviderExecuted: true` and `Output` already filled:

```go
// ProviderExecuted marks a tool the provider ran server-side.
// The runner must not dispatch it locally; Output already carries the result.
```

Missing this flag would mean re-running a search locally and disagreeing with
what the model already saw.

## Adding a provider

If it speaks an existing wire format, you usually need no Go code — just
config:

```jsonc
{
  "provider": {
    "my-gateway": {
      "npm": "@ai-sdk/openai-compatible",
      "options": { "baseURL": "https://gateway.internal/v1" },
      "models": { "my-model": { "name": "My Model" } }
    }
  }
}
```

Write a transform only when the provider needs something structural — a
different auth dance, a URL shape the generic client can't express, or a live
model list. Start from `transform_openai.go`, which is the thinnest one.

---

[← Session runner](03-session-runner.md) · [Index](README.md) · [Next: Tools →](05-tools-and-permissions.md)
