# Architecture

## The big picture

agent-budget will grow into four parts. Today the **proxy**, an in-memory **meter**, an **agent registry**, the **controller** and **telemetry** exist (M0 – M4).

```mermaid
flowchart TB
    subgraph K8s["Kubernetes cluster"]
        Agents["🤖 AI agents<br/>(kagent)"]
        Proxy["🛡️ Proxy — enforce<br/>M0 ✅ forward + log<br/>M1 ✅ block with 429<br/>M2 ✅ virtual key → agent"]
        Meter["🧮 Meter — account<br/>M2 ✅ per agent + per team<br/>M5 ⬜ durable"]
        Ctrl["⚙️ Controller — configure<br/>M3 ✅ TokenBudget CRD"]
        Tel["📈 Telemetry — explain<br/>M4 ✅ OTel → Jaeger / Prometheus"]
    end
    LLM["🧠 LLM provider"]

    Agents --> Proxy --> LLM
    Proxy --> Meter
    Ctrl -. "pushes limits" .-> Proxy
    Proxy -. "traces + metrics" .-> Tel
```

| Part | Job | Analogy |
|---|---|---|
| **Proxy** | Stands between agents and the LLM; allows or blocks each request | Canteen counter |
| **Meter** | Adds up tokens after each answer | The register book |
| **Controller** | Reads budgets written as Kubernetes YAML and tells the proxy | The manager who sets each student's monthly limit |
| **Telemetry** | Charts and traces that *explain* spending | The monthly report on the notice board |

One rule from [D-001](DECISIONS.md): **telemetry explains spend; it never enforces it.** Budgets are enforced only from counters on the request path, because traces can be sampled and arrive late.

---

## One request, layer by layer

### 1. The agent sends a request (network)

The agent sends an HTTP `POST` to `http://localhost:8080/v1/chat/completions`.
The operating system delivers it over a **TCP connection** to the process listening on port 8080 — our proxy.

### 2. Go gives it a worker (process)

`cmd/proxy/main.go` started an `http.Server`. For every incoming connection, Go's `net/http` starts a **goroutine** — a very cheap worker (a few KB of memory), so thousands of agents can be served at once.

The server's router (`http.ServeMux`) looks at the path:

- `GET /healthz` → answer `ok` (used by Kubernetes to check the proxy is alive)
- `GET /readyz` → `503` until a budget config is loaded, then `ok` (Kubernetes sends traffic only when ready)
- `GET /budgets` → live usage per team and per agent as JSON
- everything else → `proxy.ServeHTTP`

### 3. Who is calling? (M2)

The agent sends its **virtual key**: `Authorization: Bearer ab-demo-invoice-bot`.

`ServeHTTP` (`internal/proxy/proxy.go`) takes the token out of the header and asks the registry (`internal/agents`):

```go
agent, ok := p.agents.Lookup(bearerToken(r.Header.Get("Authorization")))
if !ok {
    writeError(w, 401, "invalid_api_key", "missing or unknown virtual key")
    return
}
```

`Lookup` does **not** compare keys. It computes `sha256(key)` and looks the hash up in a map built at start from the agents file:

```mermaid
flowchart LR
    K["ab-demo-invoice-bot"] -- "sha256" --> H["0349141c…"]
    H -- "map lookup" --> A["invoice-bot<br/>team payments<br/>owner payments-lead<br/>budget 50"]
```

The agents file holds only hashes, so reading it does not reveal any key. And because the agent is found **from the key**, an agent cannot claim to be someone else or charge another team — the problem the M1 `X-Budget-Team` header had.

### 3b. May they spend more?

```go
if err := p.budget.Allow(agent.Name); err != nil {
    p.reject(w, r, info, err) // 429 — the LLM is never called
    return
}
```

The meter checks **two** budgets — like pocket money and the family's monthly budget: if either is empty, no more spending.

```mermaid
flowchart TD
    Q["Allow(agent)"] --> K{"agent known?"}
    K -- no --> F["refuse<br/>(fail closed)"]
    K -- yes --> A{"agent has own budget<br/>and used ≥ it?"}
    A -- yes --> T1["429 — message names the agent"]
    A -- no --> T{"team used ≥ team budget?"}
    T -- yes --> T2["429 — message names the team"]
    T -- no --> G["✅ forward to the LLM"]
```

Blocking here, **before** forwarding, is the whole point: a blocked request costs zero tokens.

The proxy then puts a small `requestInfo{agent, team, start, stream}` into the request's **context** — a bag of values that travels with the request — so the response side knows whom to charge and how long the LLM took.

### 3c. Prepare the body

`prepareBody` reads the whole request body (max 32 MiB, else `413`) and calls `prepareRequest` (`internal/proxy/stream.go`):

- If the body is a JSON object, it is **re-encoded**, so the provider receives exactly what we inspected. (Example attack it stops: `{"stream":false,"stream":true}` — if we read the last key but the provider read the first, a stream could slip through uncounted. This class of bug is called a *parser differential*.)
- If `"stream": true`, it sets `stream_options.include_usage = true`. Without this, the provider sends **no** usage in a stream and we could not count it.

### 4. Rewrite and forward

Go's standard library `httputil.ReverseProxy` does the forwarding. Our `Rewrite` function:

1. `SetURL(upstream)` — changes scheme + host to the provider (e.g. `http://localhost:9090`), keeps the path `/v1/chat/completions`.
2. Deletes `Accept-Encoding` — so Go's HTTP client asks for gzip *itself* and unzips it for us. Otherwise the body could arrive compressed and we couldn't read the tokens.
3. **Swaps the key**: deletes the agent's `Authorization` (the virtual key) and, if `UPSTREAM_API_KEY` is set, adds `Authorization: Bearer <UPSTREAM_API_KEY>`.

The agent never sees the real provider key, and the provider never sees our virtual keys. If one agent's key leaks, you remove that one agent from the file — the provider key stays safe.

*Analogy:* every hostel student has their own ID card; only the warden holds the master key.

All other headers and the body go through unchanged. (In watch-only mode, without `AGENTS_FILE`, the agent's own `Authorization` is passed through.)

### 5. The provider answers

```json
{
  "model": "demo-model",
  "choices": [{ "message": { "content": "…the answer…" } }],
  "usage": { "prompt_tokens": 11, "completion_tokens": 11, "total_tokens": 22 }
}
```

Field names come from the `CompletionUsage` schema in the
[official OpenAI OpenAPI spec](https://github.com/openai/openai-openapi).

### 6. Read the usage (memory)

`ModifyResponse` → `recordUsage` runs **before** the answer is sent to the agent:

```mermaid
flowchart TD
    R["Response arrives"] --> S{"Content-Type is<br/>text/event-stream?"}
    S -- yes --> W1["Wrap body in usageStreamReader<br/>(see Streaming below)"]
    S -- no --> B["Read body into memory<br/>(max 10 MiB)"]
    B --> T{"Bigger than 10 MiB?"}
    T -- yes --> W2["WARN: too large<br/>glue bytes back, pass through"]
    T -- no --> C["Put the same bytes back<br/>into resp.Body"]
    C --> O{"Status 200?"}
    O -- no --> W3["WARN: failed upstream"]
    O -- yes --> P["ParseUsage(body)"]
    P --> R2["Record(team, input + output)"]
    R2 --> OK["INFO: team, model, input_tokens,<br/>output_tokens, duration_ms"]
```

Why "put the same bytes back"? An HTTP body is a **stream** — like water through a pipe, once you read it, it's gone. We read it all into a byte slice (`[]byte`) in RAM, look inside, then hand the agent a fresh reader over the same bytes.

`ParseUsage` (`internal/proxy/usage.go`) decodes **only** `model` and `usage`. The Go struct simply has no field for `choices`, so the answer text is never even stored in a variable we use — and never logged.

### 6b. Streaming answers (Server-Sent Events)

With `"stream": true`, the answer arrives in pieces over a few seconds:

```text
data: {"choices":[{"delta":{"content":"Hello "}}],"usage":null}

data: {"choices":[{"delta":{"content":"world"}}],"usage":null}

data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":11,"total_tokens":22}}

data: [DONE]
```

Per the [OpenAI spec](https://github.com/openai/openai-openapi) (`stream_options.include_usage`), every chunk has `"usage": null` **except one extra chunk just before `[DONE]`**, which holds the usage for the whole request.

We cannot read the whole stream first — the agent would wait seconds for the first word. Instead `recordUsage` swaps the body for a **`usageStreamReader`** that *peeks while passing through*:

```mermaid
sequenceDiagram
    participant LLM as LLM provider
    participant R as usageStreamReader
    participant RP as ReverseProxy
    participant A as Agent
    loop every piece
        LLM->>R: bytes
        R->>R: split into lines, look for "usage"
        R->>RP: same bytes, immediately
        RP->>A: flush
    end
    LLM->>R: end of stream (EOF)
    R->>R: onDone(last usage) → Record(team, tokens)
```

Details that matter:

- **Lines can be cut in half.** One `Read` may end in the middle of a line. The unfinished part waits in `pending` until its `\n` arrives. A test reads the stream **one byte at a time** to prove this works.
- **Memory is bounded.** A line longer than 1 MiB is passed through but not inspected.
- **Counted exactly once.** `onDone` runs on end-of-stream, on a read error or on `Close` — whichever comes first — guarded by `sync.Once`.
- **Broken streams.** If the agent hangs up or the connection breaks before the usage chunk, nothing is counted and the proxy logs `WARN stream ended without usage`. The spec warns about this case too.

### 7. Back to the agent

The proxy writes the identical status, headers and body back on the agent's TCP connection. The agent cannot tell the proxy was there.

### 8. Memory, not a database

The meter keeps Go maps in RAM: limits and used tokens per team and per agent. Nothing is written to disk, so **restarting the proxy resets every counter**. A database (Redis or Postgres) arrives in M5.

---

## The meter and the mutex

Go's `net/http` runs every request in its own goroutine. With 20 agents calling at once, 20 goroutines may run `teamUsed[team] += tokens` **at the same moment**.

`+=` is really three steps: *read* the old value, *add*, *write* it back. If two goroutines interleave:

| Time | Goroutine A | Goroutine B | `used` in memory |
|---|---|---|---|
| 1 | read 100 | | 100 |
| 2 | | read 100 | 100 |
| 3 | write 100 + 46 = 146 | | 146 |
| 4 | | write 100 + 46 = 146 | **146** ❌ (should be 192) |

B's tokens are **lost** — a *lost update*. With Go maps it is even worse: the runtime crashes with `fatal error: concurrent map read and map write`.

The fix is a **mutex** (`sync.Mutex`) — a lock that only one goroutine can hold at a time:

```go
func (m *Meter) Record(agent string, tokens int64) {
    m.mu.Lock()
    defer m.mu.Unlock()
    team := m.agentTeam[agent]
    m.agentUsed[agent] += tokens
    m.teamUsed[team] += tokens
}
```

Both counters change under **one** lock, so nobody can ever see the agent's tokens added but the team's not yet.

Every method that touches the maps (`Allow`, `Record`, `Snapshot`) takes the same lock.

**Proof:** `TestConcurrentRecord` runs 100 goroutines × 1000 updates. With the lock removed, `go test -race` reports 8 data races and the runtime crashes. With the lock, the total is exact every time.

## Why the limit is soft

The gate checks **before** the request; tokens are added **after** the answer. In between, the meter does not know how many tokens the request will use.

```text
limit 50 │ request 1: used 0  → allowed → +22 → used 22
         │ request 2: used 22 → allowed → +22 → used 44
         │ request 3: used 44 → allowed → +22 → used 66   ← over by 16
         │ request 4: used 66 → 429
```

Also, if 10 requests from one agent arrive at the same time, all 10 may pass the gate before any of them records tokens. So the overshoot is at most *(requests in flight) × (tokens per request)*.

This is the classic **check-then-act** problem. It is accepted for now (D-005). A fix — *reserve* tokens before the call using the request's `max_tokens`, then settle the real amount after — is [IDEA-2](../research/IDEAS.md).

---

## Budgets from Kubernetes (M3)

With `BUDGET_SOURCE=kubernetes` the proxy reads no file. A **controller** runs inside the same process and turns `TokenBudget` objects into the live config. Why inside, and not a separate pod: [D-008](DECISIONS.md).

```mermaid
sequenceDiagram
    autonumber
    participant You
    participant API as Kubernetes API server
    participant C as Controller (inside the proxy)
    participant S as State (inside the proxy)
    participant Agent
    You->>API: kubectl apply / patch TokenBudget
    Note over API: schema check, store in etcd, generation + 1
    API-->>C: watch event: spec changed
    C->>C: list all TokenBudgets (local cache)<br/>BuildPlan → one config + conflicts
    C->>S: Apply(config)
    Agent->>S: next request already sees the new limit
    C->>API: write status: used, remaining, Ready
```

Step by step (`internal/controller`, `internal/state`):

1. **You change the YAML.** The API server checks it against the CRD schema (owner required, limit ≥ 0, key = 64 hex characters), stores it in etcd and adds 1 to `metadata.generation`. A bad object stops here — the proxy never sees it.
2. **The controller hears it.** controller-runtime keeps a long-lived *watch* connection and a local cache of all TokenBudgets. Only **spec** changes wake the controller (`GenerationChangedPredicate`); its own status writes do not, so it cannot loop on itself.
3. **One work item for everything.** Every event, from any TokenBudget, becomes the same item: `all-token-budgets`. The work queue drops duplicates, so many edits at once collapse into very few reconciles.
4. **Build the whole config.** `BuildPlan` is a pure function: all TokenBudgets in → one config out. Team IDs are `namespace/name`. If two TokenBudgets claim the same agent name (in a namespace) or the same key, the loser is left out **completely**; the winner is the one already enforced, then the older one, then name order.
5. **Swap it in.** If the config differs from the last one, `State.Apply` validates it and changes two things, in this order:

   ```go
   s.meter.Update(MeterConfig(reg)) // 1. new limits; tokens already used are kept
   s.registry.Store(reg)            // 2. new keys, swapped in one step (atomic.Pointer)
   ```

   Limits go first so a **new** agent's key only starts working once the meter knows it. A **removed** agent may be refused a moment before its key disappears — the safe direction (fail closed). Requests never call Kubernetes: finding the agent and checking its budget both happen in the proxy's own memory.
6. **Write the status back.** For every TokenBudget the controller computes the status it should have (used, remaining, per-agent usage, `Ready`) and writes it **only if it changed**. Then it asks to run again in 15 s, so `kubectl get tb` keeps showing fresh usage.

**At start-up**, the state is empty: every key gets `401` and `/readyz` answers `503`, so Kubernetes sends no traffic yet. The controller sends itself one extra event at start, so even a cluster with no TokenBudgets yields an (empty) config and the proxy becomes ready.

**If the API server goes away** after start, the proxy keeps enforcing the last config it loaded; only new edits wait (by design, not yet tested on kind). This is the *control plane / data plane* split: the control plane being slow or down must not stop requests.

---

## Telemetry: metrics and traces (M4)

Telemetry answers *"who spent what, and what happened to this one call?"*. It never decides anything ([D-001](DECISIONS.md), [D-009](DECISIONS.md)).
All of it lives in `internal/telemetry`; the proxy calls it at three points of a request:

```mermaid
sequenceDiagram
    autonumber
    participant Agent
    participant Proxy as proxy (ServeHTTP)
    participant Tel as telemetry
    participant LLM as LLM provider
    Agent->>Proxy: request with virtual key
    alt over budget
        Proxy->>Tel: Blocked(agent, team)  → counter +1
        Proxy-->>Agent: 429 (no span: no LLM call)
    else allowed
        Proxy->>Tel: StartInference  → span "chat" opens
        Proxy->>LLM: forward
        LLM-->>Proxy: answer (or stream)
        Proxy->>Tel: Tokens(...) → counters; SpanUsage(...) → span attributes
        Proxy-->>Agent: answer, to the last streamed word
        Proxy->>Tel: span.End()
    end
```

### Metrics (pull)

`GET /metrics` shows counters in the Prometheus text format. **Prometheus pulls** them every 5 s (*scraping*); the proxy just keeps the numbers in memory.

| Metric (as Prometheus shows it) | Counts | Labels |
|---|---|---|
| `gen_ai_client_inference_usage_input_tokens_total` | prompt tokens | agent, team, operation, provider, response model, token modality |
| `gen_ai_client_inference_usage_output_tokens_total` | answer tokens | same |
| `agentbudget_requests_blocked_total` | requests refused with `429` | agent, team |
| `target_info` | which service this is (`service_name="agent-budget-proxy"`) | — |

The names come from the OpenTelemetry **GenAI semantic conventions** (`gen_ai.client.inference.usage.input_tokens`, …; dots become underscores and counters get `_total`). They are still marked "Development", so they are defined in one place (`metrics.go`).
`agentbudget.*` names are ours, for things the conventions do not cover.

**Labels are chosen with care.** Every new label value is a new time series in Prometheus' memory (*cardinality*). Agent and team names come from our config, so there are few. The URL path comes from the agent, so it is never a label: `operation()` maps it to `chat`, `text_completion`, `embeddings` or `other`.
A `401` is not counted as blocked: nobody's budget was involved, and an attacker could otherwise fill the page with made-up names.

### Traces (push)

Each allowed request gets one **span** (kind `CLIENT`: the proxy is the LLM's client), named after the operation, e.g. `chat`.

| Attribute | Example |
|---|---|
| `gen_ai.operation.name`, `gen_ai.provider.name` | `chat`, `openai` (the API format) |
| `gen_ai.agent.name`, `agentbudget.team` | `default/invoice-bot`, `default/payments` |
| `gen_ai.request.stream` | `true` |
| `gen_ai.response.model`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens` | `demo`, `3`, `11` |
| `error.type` (+ status Error) | `500` (provider's status), `upstream_unreachable`, `canceled` |

**When the span ends.** `httputil.ReverseProxy.ServeHTTP` returns only after the whole body — every streamed chunk — was copied to the agent. So `defer span.End()` right after it covers the full call. On kind a streamed call showed a 1.2 s span, the others ~1.5 ms.

**The proxy pushes** spans to an OTLP endpoint (`OTEL_EXPORTER_OTLP_ENDPOINT`). A *batcher* collects them in a queue and a background goroutine sends them every few seconds. A request only puts its span in the queue, so a slow or dead Jaeger never slows an agent down; if the queue is full, spans are dropped. On shutdown the proxy waits at most 5 s to send the rest.
Without the variable a *no-op* tracer is used: tracing costs nothing.

**What is never in telemetry:** prompts, answers, virtual keys, provider keys. `telemetry.Call` has no field for them, and tests (and a check of the real trace data) look for them.

### On Kubernetes

`config/observability` is a kustomize overlay: `config/default` + Prometheus + Jaeger + Grafana + a patch that sets `OTEL_EXPORTER_OTLP_ENDPOINT=http://jaeger:4318` on the proxy.

```mermaid
flowchart LR
    Agent["🤖 agent"] --> Proxy["🛡️ proxy :8080"]
    Prom["Prometheus :9090"] -- "GET /metrics every 5 s (pull)" --> Proxy
    Proxy -- "OTLP/HTTP spans (push)" --> Jaeger["Jaeger :4318 / UI :16686"]
    Grafana["Grafana :3000<br/>dashboard"] -- "PromQL" --> Prom
```

Grafana reads its data source and dashboard from files at start (*provisioning*), so `make demo-observe` gives everyone the same dashboard. Traces are viewed in Jaeger's own UI, not in Grafana: Jaeger 2.21 removed the v1 HTTP API that Grafana's Jaeger plugin still calls ([jaeger#9260](https://github.com/jaegertracing/jaeger/pull/9260)).
All three keep data only in memory or `emptyDir`: fine for a demo, lost on restart.

---

## Failure cases

| What goes wrong | What the agent sees | What the proxy logs |
|---|---|---|
| Provider is down | `502` with a JSON error | `ERROR upstream unreachable` |
| Provider returns 429 / 500 | the same status and body | `WARN failed upstream` |
| Agent disconnects mid-request | — | nothing (not an error) |
| Streaming answer | the stream, live and unchanged | `INFO llm request stream=true …` |
| Stream breaks before the usage chunk | whatever arrived | `WARN stream ended without usage` |
| Request body > 32 MiB | `413` | — |
| `stream_options` is not an object | `400` | — |
| Missing or unknown virtual key | `401` `invalid_api_key` | `WARN request rejected` (key not logged) |
| Agent or team over budget | `429` `budget_exceeded` | `WARN request blocked` |
| Agents file is broken | proxy does not start | every problem listed at once |
| Invalid TokenBudget YAML | — | nothing: `kubectl apply` refuses it, it never reaches the proxy |
| Two TokenBudgets claim the same agent or key | the loser's agents get `401` | `conflicts=1` in `applied TokenBudgets to the proxy`; `kubectl get tb` shows `READY False` |
| Proxy started, budgets not loaded yet | `401`; `/readyz` is `503`, so Kubernetes sends no traffic | `WARN request rejected` |
| Kubernetes API server unreachable after start | nothing changes; last budgets still enforced (by design, not yet tested on kind) | controller errors, retried |
| Controller stops unexpectedly | proxy shuts down; Kubernetes restarts the pod | an error starting with `controller:` |
| Jaeger (trace collector) down or slow | nothing: requests work and are counted as usual | `WARN telemetry export failed`; on shutdown `WARN could not send the last traces` after 5 s |
| Prometheus down | nothing | nothing: `/metrics` is only read when Prometheus asks |

## Shutdown

`signal.NotifyContext` turns **Ctrl+C** (`SIGINT`) or a Kubernetes pod stop (`SIGTERM`) into a cancelled context.
`srv.Shutdown` then stops accepting new connections and waits up to 15 s for running requests to finish — so no agent gets cut off mid-answer.
In Kubernetes mode the same signal also stops the controller, and the proxy waits for both before it exits.

## Testing strategy

`internal/proxy/proxy_test.go` starts **two in-process servers** with `httptest`:

```mermaid
flowchart LR
    T["Test<br/>(acts as agent)"] --> PX["Proxy<br/>httptest.Server"] --> FK["Fake provider<br/>httptest.Server"]
```

| Test | Checks |
|---|---|
| `TestProxyForwardsAndLogsUsage` | body unchanged, path + auth forwarded, tokens logged, **no secrets in logs** |
| `TestProxyHandlesGzipFromProvider` | tokens still counted when the provider gzips |
| `TestProxyUpstreamError` | a 429 from the provider passes through |
| `TestProxyStreamingIsPassedThrough` | stream without usage passes through, warning logged |
| `TestProxyStreamingIsLiveAndCounted` | provider got `include_usage`; first chunk reaches the agent **before** the provider sends the rest; tokens charged |
| `TestProxyStreamingCannotBypassBudget` | 200, 200, then 429 with streams only |
| `TestProxyRejectsBadRequests` | 400 and 413; provider never called |
| `TestPrepareRequest` (table) | include_usage added, other options kept, duplicate keys, non-JSON untouched |
| `TestUsageStreamReader` (table) | one-byte reads, CRLF, no usage, 1 MiB+ line, no trailing newline; `onDone` exactly once |
| `TestProxyUpstreamDown` | 502 returned, no secrets logged |
| `TestParseUsage` (table) | normal, zero tokens, missing usage, broken JSON, empty body |
| `TestVirtualKeyRequired` (table) | no key, wrong key, provider key, the hash itself, `Basic` auth → all 401, provider never called, nothing leaked to logs |
| `TestVirtualKeySwappedForUpstreamKey` (table) | provider sees `UPSTREAM_API_KEY` (or nothing), never the virtual key |
| `TestAgentBudgetBlocks` | agent's own budget: 200, 200, then 429; agent and team both charged |
| `TestTeamBudgetSharedByAgents` | two agents use up their team; a third agent in another team still works |
| `TestBudgetNotChargedOnUpstreamError` | a failed call costs nothing |
| `TestConcurrentRequestsCountedExactly` | 20 workers × 10 requests through the real proxy, exact agent and team totals |
| `TestAllow`, `TestSnapshot` (tables) | meter rules: own limit, team limit, unknown agent |
| `TestConcurrentRecord` | 100 goroutines × 1000 updates, no lost updates |
| `TestParse` (table), `TestLookup` | agents file validation (typos, missing owner, shared keys…) and key → agent |
| `TestExampleFileIsValid` | `examples/agents.json` loads and the demo keys in the docs really work |
| `TestEmptyStateFailsClosed` | before any config, every key is refused |
| `TestApply`, `TestApplyInvalidKeepsOldConfig`, `TestUpdateKeepsUsage` | a new config keeps the tokens used; a bad config changes nothing |
| `TestConcurrentApply`, `TestConcurrentUpdate` | config and limits change hundreds of times while workers count tokens: no race, no lost tokens |
| `TestBuildPlan` (table) | conflict rules: enforced wins, older wins, name order, all-or-nothing, objects being deleted are ignored |
| `TestControllerWithEnvtest` | a real API server: create → keys work, usage in status, lower the limit → blocked, conflict, invalid object rejected, delete → keys gone |
| `TestChooseMode` (table), `TestReadyHandler` | `BUDGET_SOURCE` / `AGENTS_FILE` combinations; `/readyz` 503 then 200 |
| `TestTokensPerAgentAndTeam`, `TestBlocked`, `TestConcurrentTokens` | counters per agent and team on the `/metrics` page; 20 goroutines × 100 calls lose no tokens |
| `TestMetricsCountTokensAndBlocks`, `TestMetricsCountStreams`, `TestMetricsIgnoreFailedCalls` | through the real proxy: tokens and one block counted, a `401` is not a block, streams counted, failed calls cost nothing, **no secrets on the page** |
| `TestTraceOfOneCall` | one `chat` span, kind client, agent, team, tokens and model; no secrets in it |
| `TestTraceCoversWholeStream` | the stream's tokens are on the span, so it ended after the stream |
| `TestTraceOnlyForCallsMade` | `401` and `429` make no span |
| `TestTraceMarksFailures` (table) | provider `500` and provider unreachable → status Error with `error.type` |
| `TestTracingOffWithoutEndpoint`, `TestTracingCollectorDown` | no endpoint → nothing recorded; dead collector → spans still made at once, shutdown stops at its deadline |

All tests run with Go's **race detector** (`go test -race`).

**Testing the tests.** For the two most important tests we checked that they fail when the code is broken on purpose (*mutation testing*): removing the meter's mutex makes `TestConcurrentRecord` report data races, and buffering the whole stream makes `TestProxyStreamingIsLiveAndCounted` fail with "the proxy is buffering the stream".
