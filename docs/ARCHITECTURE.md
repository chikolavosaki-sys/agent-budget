# Architecture

## The big picture

agent-budget will grow into four parts. Today the **proxy**, the **meter** (counters in memory or in Valkey), an **agent registry**, the **controller** and **telemetry** exist (M0 – M5), and a **front door** for the internet (M6, [below](#the-front-door-m6)).

```mermaid
flowchart TB
    subgraph K8s["Kubernetes cluster"]
        Agents["🤖 AI agents<br/>(kagent)"]
        Proxy["🛡️ Proxy — enforce<br/>M0 ✅ forward + log<br/>M1 ✅ block with 429<br/>M2 ✅ virtual key → agent"]
        Meter["🧮 Meter — account<br/>M2 ✅ per agent + per team<br/>M5 ✅ shared in Valkey"]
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

### 3b. Read the body

`readRequest` reads the whole request body (max 32 MiB, else `413`; within 60 s, else `408`) and `parseRequest` (`internal/proxy/request.go`) looks inside:

- If the body is a JSON object, it is **re-encoded**, so the provider receives exactly what we inspected. (Example attack it stops: `{"stream":false,"stream":true}` — if we read the last key but the provider read the first, a stream could slip through uncounted. This class of bug is called a *parser differential*.)
- If `"stream": true`, it sets `stream_options.include_usage = true`. Without this, the provider sends **no** usage in a stream and we could not count it.

The body is read **before** the budget check, because the check needs two things from it: how big the prompt is, and how long an answer the agent asks for.

### 3c. Reserve: may they spend this much? (IDEA-2)

Before the request leaves, the proxy **reserves** its worst case — like a hotel that blocks ₹5000 on your card at check-in and charges the real bill at check-out ([D-010](DECISIONS.md)):

```go
perChoice, choices, err := q.askedOutput(info.operation, p.defaultMax) // max_tokens, n
res, err := p.budget.Reserve(r.Context(), info.agent, q.inputEstimate(), perChoice*choices)
if err != nil {
    p.reject(w, r, info, err) // 429 (or 503 if the store is down) — the LLM is never called
    return
}
defer func() { p.settle(r.Context(), info, res, info.outcome.charge(res)) }() // runs on every path
q.setMaxOutput(info.operation, res.MaxOutput/choices)              // the answer must fit
```

1. **Prompt estimate.** `inputEstimate` counts the bytes of text in `messages`, `prompt` or `input` and divides by 4 (a rule of thumb for English). The provider's real count replaces it later.
2. **Answer size.** `max_completion_tokens`, else `max_tokens`, else `DEFAULT_MAX_TOKENS` (4096). Zero, negative or `null` count as "not set": some servers read 0 as "no limit". `n` (or `best_of`) answers multiply it; more than 128 is refused with `400`.
3. **One lock, two budgets.** The meter checks the agent's own budget **and** its team's, counting tokens already reserved by requests still running, and reserves in the same step.
4. **Shorten instead of refuse.** If less is left than the agent asked for, the answer cap is lowered to what is left, and the proxy writes it into the request (`max_completion_tokens` for chat, `max_tokens` for completions, or whichever fields the agent sent). The provider then stops at the cap and says `finish_reason: "length"`. The proxy logs `INFO answer limited to fit the budget asked=… granted=…`.

```mermaid
flowchart TD
    Q["Reserve(agent, prompt estimate, answer size)"] --> K{"agent known?"}
    K -- no --> F["refuse<br/>(fail closed)"]
    K -- yes --> L["left = the smaller of<br/>agent: limit − used − reserved<br/>team: limit − used − reserved"]
    L --> E{"left > 0 and<br/>prompt fits?"}
    E -- no --> T["429 — message names the budget that ran out"]
    E -- yes --> G["answer = min(asked, left − prompt)<br/>reserve prompt + answer<br/>✅ forward with the new cap"]
```

Blocking here, **before** forwarding, is the whole point: a blocked request costs zero tokens.

The proxy then puts a small `requestInfo{agent, team, start, stream, outcome}` into the request's **context** — a bag of values that travels with the request — so the response side knows how the call ended and how long the LLM took.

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
    P --> R2["outcome = input + output<br/>(charged by Settle)"]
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
    R->>R: onDone(last usage) → outcome = tokens
```

Details that matter:

- **Lines can be cut in half.** One `Read` may end in the middle of a line. The unfinished part waits in `pending` until its `\n` arrives. A test reads the stream **one byte at a time** to prove this works.
- **Memory is bounded.** A line longer than 1 MiB is passed through but not inspected.
- **Counted exactly once.** `onDone` runs on end-of-stream, on a read error or on `Close` — whichever comes first — guarded by `sync.Once`.
- **Broken streams.** If the agent hangs up or the connection breaks before the usage chunk, the real count is unknown. The proxy logs `WARN stream ended without usage` and charges **everything it reserved** (fail closed, D-010). The spec warns about this case too.

### 7. Back to the agent

The proxy writes the identical status, headers and body back on the agent's TCP connection. The agent cannot tell the proxy was there.

### 8. Memory or Valkey

The limits always live in the proxy's memory, so finding them costs nothing. The counters (`used`, `reserved`) live where `BUDGET_STORE` says:

- `memory` (default): Go maps in RAM. Fast, but **restarting the proxy resets every counter**, and each replica counts on its own.
- `valkey`: one Valkey server shared by every replica and kept on disk. Each request makes **exactly two calls** to it (reserve, settle), each an atomic Lua script — see [Two replicas, one Valkey](#two-replicas-one-valkey-m5).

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

Both counters change under **one** lock, so nobody can ever see the agent's tokens added but the team's not yet. (This is the in-memory store, `internal/meter/memory.go`; the Valkey store gets the same guarantee from Lua scripts — [below](#two-replicas-one-valkey-m5).)

Every method that touches the maps (`Reserve`, `Settle`, `Record`, `Snapshot`) takes the same lock.

**Proof:** `TestConcurrentRecord` runs 100 goroutines × 1000 updates. With the lock removed, `go test -race` reports 8 data races and the runtime crashes. With the lock, the total is exact every time.

## Reserve, then settle (the hard limit)

Until IDEA-2 the limit was **soft**: the gate only asked "is anything left?" before a request and added the tokens after the answer. Two problems came from that gap (*check-then-act*):

```text
soft limit 50 │ request 1: used 0  → allowed → +22 → used 22
              │ request 2: used 22 → allowed → +22 → used 44
              │ request 3: used 44 → allowed → +22 → used 66   ← over by 16
```

and 10 requests arriving together all passed the gate before any of them was counted.

Now every request holds its worst case **inside the same lock** that checks the budget, so the next request already sees it:

```text
hard limit 50 │ request 1: left 50 → reserve 13 + 37 → answer 22 → settle: used 22, reserved 0
              │ request 2: left 28 → reserve 13 + 15 → answer 22 → settle: used 44, reserved 0
              │ request 3: left 6  → prompt needs about 13 → 429 (nothing reserved)
```

**What `Settle` charges** (`outcome.charge`):

| How the call ended | Charged |
|---|---|
| `200` and the usage was read | the real tokens |
| provider answered `4xx` / `5xx`, or was unreachable | 0 — providers do not bill failed calls |
| usage unknown: stream broke, agent hung up, answer too big to read | **everything reserved** (fail closed) |

`Settle` runs in a `defer`, so it also runs after an error or a panic; a reservation can never stay behind (*leak*). It ignores a second call for the same reservation.

**What is still not exact:**

- The **prompt** is only estimated. If the real prompt is bigger than the estimate (other languages, unusual text), the real count is charged and the budget can go over by that difference. Images inside a request are counted as text (their base64 data), so they are over-estimated and blocked early: the safe direction.
- A request **without its own cap** reserves up to `DEFAULT_MAX_TOKENS`, shortened to what is left. Near the end of a budget, one such request can hold everything that is left until it finishes, so parallel requests of the same team get `429` meanwhile. Agents that send `max_tokens` avoid this.
- With several replicas the same rule runs as one Valkey script per call ([M5](#two-replicas-one-valkey-m5)).

**Proof:** `TestReservationsNeverOvershoot` (meter) and `TestHardLimitUnderParallelLoad` (through the real proxy) run many requests at once while a watcher checks `used + reserved ≤ limit` at every moment. Removing the meter's lock makes the first report an overshoot (122 of 100) and data races; removing the `defer Settle` makes the leak checks fail.

## Two replicas, one Valkey (M5)

With one proxy, the counters could live in its memory. With two, each would count on its own and a team could spend its budget twice. So with `BUDGET_STORE=valkey` the counters move to **[Valkey](https://valkey.io)** — an in-memory key-value server (the Linux Foundation fork of Redis) — and every replica asks it ([D-011](DECISIONS.md)).

```mermaid
flowchart LR
    Agent["🤖 agent"] --> Svc["Service<br/>agent-budget-proxy"]
    Svc --> A["proxy pod A"]
    Svc --> B["proxy pod B"]
    A -- "one Lua script per call" --> V[("Valkey pod<br/>own volume, AOF")]
    B -- "one Lua script per call" --> V
    API["Kubernetes API"] -. "TokenBudgets" .-> A
    API -. "TokenBudgets" .-> B
    A -- "status (leader only)" --> API
```

### The meter keeps limits, the store keeps counters

`meter.Meter` still holds the **limits** (they come from the agents file or the TokenBudgets, and every replica has its own copy). The **counters** — `used` and `reserved` per agent and per team — sit behind an interface, `meter.Store`, with two implementations: `memory.go` (default) and `valkey.go`. The meter passes the limits in with every call, so a store shared by several proxies always checks the newest config. The same test suite runs against both (`make test` and `make test-valkey`).

### One request, now with Valkey

1. The agent's request reaches **either** pod (the Service picks one).
2. `Reserve` sends **one Lua script** to Valkey: read the agent's and the team's `used` and `reserved`, compute what is left, and — if the request fits — add to `reserved` on both and record a *hold*. Valkey runs a script **without interruption**: no other command runs in between, so two pods can never both see "50 left" and both take it. That is the same "check and act in one step" rule as the mutex, now across processes (`TestReserveIsOneStep`: the non-atomic version granted 400 tokens of a 100-token budget).
3. The LLM answers; `Settle` sends one more script: free the hold, charge the real tokens.
4. If Valkey does not answer within **2 s**, the request gets `503 budget_unavailable` (fail closed). The deadline matters: valkey-go retries reads until the context ends, so without it `GET /budgets` waited forever while Valkey was down.

### Reservations that expire

A reservation that is never settled would hold tokens forever (a *leak*): the proxy pod crashed mid-call, the reply of the Reserve script got lost, or Valkey was unreachable at Settle time. So every reservation is a **hold** with an ID and an expiry (`RESERVATION_TTL`, default 15 min), kept in a Valkey *sorted set* ordered by expiry time.

- Every replica runs a **sweeper** every 30 s: holds past their expiry are removed and their **whole size is charged** — the real usage will never arrive (fail closed).
- Settle and the sweeper may race for the same hold. Both start with `ZREM` (remove from the sorted set), which returns 1 to exactly one of them; only that one charges. A late Settle gets `ErrReservationExpired` and changes nothing (`TestSweepRacesSettle`; without the check: 500 tokens charged for 200 calls).
- Like a hotel that releases a card hold by itself after a while — and here the hold is charged, not released, because the tokens were probably spent.

### Only the leader writes status

Every replica runs the controller and applies the TokenBudgets to its own limits — otherwise one replica would enforce old limits. But only one should write `status`, or both would write the same objects every 15 s and fight with `409 Conflict`. So the replicas hold an election with a Kubernetes **Lease** (`agent-budget-proxy`): its holder writes status; the others check again every 15 s in case they became the leader. A leader that stops gives the Lease up at once (`LeaderElectionReleaseOnCancel`); one that dies loses it when it expires (about 15 s). A replica that loses the Lease while running exits, and Kubernetes restarts it.

### On Kubernetes

- **Valkey**: a StatefulSet with one pod and its own 1 Gi volume (`/data`). AOF (`appendonly yes`, `appendfsync everysec`) writes every change to disk once per second, so a crash loses at most about 1 s of counts. `maxmemory-policy noeviction`: when memory is full Valkey refuses writes (→ `503`) instead of deleting keys, because a deleted counter would reset a budget. The password comes from the Secret `agent-budget-valkey` (`make kind-deploy` creates a random one). A NetworkPolicy lets only proxy pods of the same namespace open its port; any other pod gets no answer, so the password is a second lock, not the only one (`hack/check-netpol.sh` proves it).
- **Proxy**: 2 replicas, `RollingUpdate` with `maxUnavailable: 0` (start a new pod before stopping an old one).
- `/readyz` does **not** check Valkey: it is shared, so one Valkey outage would take every replica out of the Service at once. Instead every request gets a clear `503`.

**Proof:** `hack/prove-m5.sh` on kind — both replicas apply a new TokenBudget; 40 parallel calls split over both pods end at 88 of 100 with both pods, Valkey and the status agreeing; the counts survive deleting the leader pod, stopping Valkey (requests get `503` meanwhile) and `kill -9` of Valkey.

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
6. **Write the status back** (only the replica holding the Lease — [M5](#only-the-leader-writes-status)). For every TokenBudget the controller computes the status it should have (used, remaining, per-agent usage, `Ready`) and writes it **only if it changed**. Then it asks to run again in 15 s, so `kubectl get tb` keeps showing fresh usage.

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
    Prom["Prometheus :9090"] -- "GET /metrics of every proxy pod, every 5 s (pull)" --> Proxy
    Proxy -- "OTLP/HTTP spans (push)" --> Jaeger["Jaeger :4318 / UI :16686"]
    Grafana["Grafana :3000<br/>dashboard"] -- "PromQL" --> Prom
```

Grafana reads its data source and dashboard from files at start (*provisioning*), so `make demo-observe` gives everyone the same dashboard. Traces are viewed in Jaeger's own UI, not in Grafana: Jaeger 2.21 removed the v1 HTTP API that Grafana's Jaeger plugin still calls ([jaeger#9260](https://github.com/jaegertracing/jaeger/pull/9260)).
Each proxy replica has its own metric counters, so Prometheus must read every pod, not the Service (which picks one at random): it finds them through the headless Service `agent-budget-proxy-pods` (`dns_sd_configs`), and the dashboard sums them. The counters start at 0 when a pod starts; the budget numbers in Valkey do not.
All three keep data only in memory or `emptyDir`: fine for a demo, lost on restart.

---

## The front door (M6)

On the internet, agents and people do not talk to the proxy directly. They come through one hostname, run by **Envoy Gateway** (Gateway API), set up by `config/edge` ([D-012](DECISIONS.md)):

```mermaid
flowchart LR
    Agent["🤖 agent<br/>(virtual key)"] -- "https /v1/…" --> Envoy
    Human["🧑 browser"] -- "https /budgets, /metrics, /grafana/" --> Envoy
    Envoy["🚪 Envoy<br/>TLS, http→https,<br/>rate limit on /v1,<br/>10 min timeout on /v1"]
    Envoy -- "/v1" --> Proxy["🛡️ proxy"]
    Envoy -- "everything else" --> OAuth["🔑 oauth2-proxy<br/>GitHub login"]
    OAuth -- "/budgets, /metrics" --> Proxy
    OAuth -- "/grafana/" --> Grafana["📊 Grafana"]
    CM["📜 cert-manager"] -. "certificate in Secret agent-budget-tls" .-> Envoy
```

Layer by layer, for one agent request:

1. **Network**: the agent opens a TLS connection to the Envoy Service. Envoy shows the certificate cert-manager put in `agent-budget-tls`; the agent checks it against its CA. A plain-HTTP request only gets a `301` to `https://` — the key is never sent unencrypted by a client that follows it.
2. **Envoy**: the path starts with `/v1`, so the route `api` matches. The local rate limit counts it (over 20/s in this Envoy pod → `429` from Envoy). Envoy opens a connection to the `agent-budget-proxy` Service and waits up to 10 minutes for the answer.
3. **Proxy**: everything from "One request, layer by layer" above: key, reserve, forward, settle.

For a person opening `/budgets`: Envoy sends it to oauth2-proxy. Without a valid login cookie, oauth2-proxy answers `302` to `github.com/login/oauth/authorize`; after the login, GitHub sends the browser back to `/oauth2/callback`, oauth2-proxy checks the GitHub user name against `oauth2-proxy-users`, sets an encrypted cookie and forwards the request to the proxy's `/budgets`.

## Failure cases

| What goes wrong | What the agent sees | What the proxy logs |
|---|---|---|
| Provider is down | `502` with a JSON error | `ERROR upstream unreachable` |
| Provider returns 429 / 500 | the same status and body | `WARN failed upstream` |
| Agent disconnects mid-request | — | nothing (not an error) |
| Streaming answer | the stream, live and unchanged | `INFO llm request stream=true …` |
| Stream breaks before the usage chunk | whatever arrived | `WARN stream ended without usage`; everything reserved is charged |
| Agent hangs up mid-call | — | nothing logged; everything reserved is charged |
| Answer would not fit the budget | a shorter answer, `finish_reason: "length"` | `INFO answer limited to fit the budget` |
| Prompt alone does not fit, or nothing is left | `429` `budget_exceeded` naming the agent or team budget | `WARN request blocked` |
| `n` / `best_of` above 128, or a cap that is not a whole number | `400` | — |
| Request body > 32 MiB | `413` | — |
| Request body not received within 60 s (a slow or stuck client) | `408` | — |
| `stream_options` is not an object | `400` | — |
| Missing or unknown virtual key | `401` `invalid_api_key` | `WARN request rejected` (key not logged) |
| Agents file is broken | proxy does not start | every problem listed at once |
| Invalid TokenBudget YAML | — | nothing: `kubectl apply` refuses it, it never reaches the proxy |
| Two TokenBudgets claim the same agent or key | the loser's agents get `401` | `conflicts=1` in `applied TokenBudgets to the proxy`; `kubectl get tb` shows `READY False` |
| Proxy started, budgets not loaded yet | `401`; `/readyz` is `503`, so Kubernetes sends no traffic | `WARN request rejected` |
| Kubernetes API server unreachable after start | nothing changes; last budgets still enforced (by design, not yet tested on kind) | controller errors, retried |
| Controller stops unexpectedly | proxy shuts down; Kubernetes restarts the pod | an error starting with `controller:` |
| Valkey down or not answering (`BUDGET_STORE=valkey`) | `503` `budget_unavailable` within about 2 s; `GET /budgets` also `503` | `ERROR budget store unavailable: request refused` |
| Valkey unreachable when the proxy starts | proxy does not start (Kubernetes retries) | `error: connect to Valkey at …` |
| Settle cannot reach Valkey | nothing for the agent; the tokens stay held until the reservation expires, then are charged in full | `WARN could not settle reservation: it stays held until it expires, then is charged in full` |
| A call runs longer than `RESERVATION_TTL` | the answer arrives as usual; the whole reservation was charged | `WARN call outlived its reservation: the whole reservation was charged` |
| Reservations of a crashed proxy expire | nothing | `WARN expired reservations charged in full count=…` (from any replica) |
| The leader replica loses its Lease | that replica restarts; the other keeps serving | `leader election lost` |
| Jaeger (trace collector) down or slow | nothing: requests work and are counted as usual | `WARN telemetry export failed`; on shutdown `WARN could not send the last traces` after 5 s |
| Prometheus down | nothing | nothing: `/metrics` is only read when Prometheus asks |
| More than 20 requests per second on `/v1` through one Envoy pod (`config/edge`) | `429` from Envoy (`local_rate_limited`), not in the OpenAI error shape | nothing: the request never reaches the proxy |
| A call through the gateway runs longer than 10 minutes | `504` from Envoy; the proxy charges the whole reservation (the agent hung up) | nothing logged |
| oauth2-proxy down | `/budgets`, `/metrics`, `/grafana/` give `503`; agents on `/v1` are not affected | — |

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
| `TestProxyStreamingCannotBypassBudget` | 200, then 429 with streams only |
| `TestProxyRejectsBadRequests` | 400 and 413; provider never called |
| `TestSlowRequestBodyTimesOut`, `TestLongCallOutlivesBodyReadTimeout`, `TestNewHTTPServerLimitsSlowAndIdleClients` | a body that stops arriving gets `408` and the provider is never called; an LLM call longer than the body limit still works; the server closes slow-header and idle connections but never cuts off a long answer |
| `TestPrepareRequest` (table), `TestInputEstimate` | include_usage added, other options kept, duplicate keys, non-JSON untouched; prompt estimate from text only |
| `TestUsageStreamReader` (table) | one-byte reads, CRLF, no usage, 1 MiB+ line, no trailing newline; `onDone` exactly once |
| `TestProxyUpstreamDown` | 502 returned, no secrets logged |
| `TestParseUsage` (table) | normal, zero tokens, missing usage, broken JSON, empty body |
| `TestVirtualKeyRequired` (table) | no key, wrong key, provider key, the hash itself, `Basic` auth → all 401, provider never called, nothing leaked to logs |
| `TestVirtualKeySwappedForUpstreamKey` (table) | provider sees `UPSTREAM_API_KEY` (or nothing), never the virtual key |
| `TestAgentBudgetBlocks` | agent's own budget: 200, then 429 (the next prompt does not fit); agent and team both charged |
| `TestTeamBudgetSharedByAgents` | two agents use up their team; a third agent in another team still works |
| `TestBudgetNotChargedOnUpstreamError` | a failed call costs nothing |
| `TestConcurrentRequestsCountedExactly` | 20 workers × 10 requests through the real proxy, exact agent and team totals |
| `TestAllow`, `TestSnapshot` (tables) | meter rules: own limit, team limit, unknown agent |
| `TestReserve` (table), `TestReserveErrorNamesTheBudget` | answer shortened to the agent's or the team's budget, other running requests count, prompt too big, unknown agent; the error names the budget that ran out |
| `TestSettle` (table), `TestSettleAfterConfigChange` | real tokens charged, failed call free, second Settle ignored; settled against the team it was reserved from |
| `TestReservationsNeverOvershoot` | 100 goroutines; a watcher checks `used + reserved ≤ limit` at every moment; nothing stays reserved |
| `TestAnswerCapWritten` (table) | which cap field the provider gets: default, shortened, both fields, 0 / negative / null, huge number, `n`, completions, embeddings; `400` for bad values |
| `TestReserveIsOneStep` | 200 goroutines reserve at once: exactly the budget is granted (catches a check and a write in separate steps) |
| `TestSweepChargesExpiredHolds`, `TestSweepLeavesLiveHolds`, `TestSweepRacesSettle` | an expired hold is charged in full and a late Settle changes nothing; live holds are left alone; Settle racing the sweeper charges each hold exactly once |
| `TestValkeyStoreIsUsed`, `TestValkeyStoreFailsFastWhenDown` | with `VALKEY_ADDR`, the counters really are in Valkey; when Valkey goes down (a cut TCP forwarder), every call fails within 3 s |
| `TestStoreUnavailableFailsClosed`, `TestSettleSurvivesHangUp` | a broken store gives `503`, the provider is never called and the error detail stays in the log; Settle still runs after the agent hangs up |
| `TestNonLeaderAppliesConfigButLeavesStatus` | envtest: a replica that is not the leader applies a new TokenBudget but writes no status; once leader, it does |
| `TestParseStoreConfig`, `TestRunSweeper` | `BUDGET_STORE` / `VALKEY_ADDR` / `RESERVATION_TTL` checks; the sweeper charges an expired reservation and stops with its context |
| `TestHardLimitUnderParallelLoad` | 40 workers through the real proxy, provider uses every token allowed: team ≤ 100, agent ≤ 50 |
| `make e2e` (kind; also a CI job) | `hack/check-rbac.sh`: the proxy's ServiceAccount may do what it needs and nothing more; `hack/check-netpol.sh`: only proxy pods reach Valkey; `hack/check-podsecurity.sh`: the namespace refuses pods that could run as root; `hack/check-grafana.sh`: Grafana refuses no login and `admin/admin`; `hack/check-edge.sh`: HTTPS with cert-manager's certificate, http → https, a 20 s call passes the gateway, the console paths need the GitHub login, the API is rate limited; `hack/prove-m5.sh`: two replicas share one budget and survive restarts |
| `TestSettleOnEveryPath` (table) | usage → real tokens; provider error or unreachable → 0; broken stream or agent hang-up → everything reserved; no leak |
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

For M5 every new test was checked the same way, each failing in every run with its bug put in: reserving in two locked steps (`TestReserveIsOneStep`, also in Valkey with a read in Go and a separate write), a Settle that ignores `ZREM` (`TestSweepRacesSettle`), no deadline on Valkey calls (`TestValkeyStoreFailsFastWhenDown`), Settle using the agent's cancelled context (`TestSettleSurvivesHangUp`), no `503` path (`TestStoreUnavailableFailsClosed`) and every replica writing status (`TestNonLeaderAppliesConfigButLeavesStatus`).

`make test-valkey` runs the meter suite against a real Valkey in Docker; CI does the same with a Valkey service container and fails if any Valkey test is skipped.
