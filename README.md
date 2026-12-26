<div align="center">

# agent-budget

**Token budgets for AI agents — see who spent what, and stop them before they overspend.**

[![CI](https://github.com/chikolavosaki-sys/agent-budget/actions/workflows/ci.yml/badge.svg)](https://github.com/chikolavosaki-sys/agent-budget/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)
![Milestone](https://img.shields.io/badge/milestone-M7%20kagent-blueviolet)
[![License](https://img.shields.io/badge/license-Apache--2.0-green)](LICENSE)

### ▶️ [Try it live: ask the AI and watch the budget go down](https://13-126-187-196.sslip.io/playground/)

No sign-up, no key. A real model (gpt-oss-20b on Amazon Bedrock) behind agent-budget, with one budget shared by every visitor (1,000 tokens, about 4 questions) that refills every day at 00:00 UTC.

*(This demo shows only one part of the project: a budget that blocks calls once it is used up. The full system (one budget per agent and per team, an owner for every agent, budgets as Kubernetes `TokenBudget` objects, a hard limit under parallel calls, and Grafana dashboards of who spent what) runs with the [Quick start](#-quick-start).)*

[Quick start](#-quick-start) · [How it works](#-how-it-works) · [Docs](#-documentation) · [Roadmap](#-roadmap)

</div>

---

## 💡 The problem

AI agents call large language models (LLMs) in loops. Every call costs **tokens**, and tokens cost money.
One buggy agent stuck in a loop can burn a whole month's budget overnight — and usually nobody knows *which* agent did it until the bill arrives.

**agent-budget** is a small proxy that sits between your agents and the LLM provider. Every agent gets its own **virtual key**. The proxy knows from the key *which agent* is calling, who **owns** it and which **team** pays, counts the tokens of every request, and blocks the agent with HTTP `429` once its own budget — or its team's — is used up.

> Think of it like the **canteen counter**: you don't walk into the kitchen; you order at the counter. The counter person passes your order on, brings the food back, and writes in a register who ate what. agent-budget is that counter for LLM calls.

## 🎨 In pictures

**The problem, in one look:**

```mermaid
flowchart LR
    subgraph WITHOUT["😱 Without agent-budget"]
        direction LR
        A1["🤖 Agent stuck<br/>in a loop"] -->|"call after call,<br/>all night"| L1["🧠 AI model"]
        L1 --> B1["💸 Huge bill next month<br/>Which agent? Nobody knows 🤷"]
    end
    subgraph WITH["😌 With agent-budget"]
        direction LR
        A2["🤖 Same agent"] --> P2["🛡️ agent-budget<br/>checks the budget<br/>before every call"]
        P2 -->|"budget left ✅"| L2["🧠 AI model"]
        P2 -->|"budget used up"| S2["🛑 Stopped: HTTP 429<br/>and you know which agent"]
    end
    classDef bad fill:#ffd6d6,stroke:#d33,color:#000
    classDef us fill:#dbe9ff,stroke:#3366cc,color:#000
    classDef stop fill:#fff3bf,stroke:#e67700,color:#000
    classDef model fill:#f3e8ff,stroke:#8e44ad,color:#000
    class A1,B1 bad
    class A2,P2 us
    class S2 stop
    class L1,L2 model
```

**A prepaid card for each agent:**

```mermaid
flowchart LR
    S["💳 demo-team gets<br/>1,500 tokens"] --> A["✅ 5 questions answered<br/>about 300 tokens each"]
    A --> B["🛑 Question 6<br/>429: budget used up<br/>the AI is never called, costs $0"]
    B --> C["🔧 The owner raises the limit<br/>to 3,000 in Kubernetes"]
    C --> D["✅ Answers again<br/>at once, no restart"]
    classDef card fill:#dbe9ff,stroke:#3366cc,color:#000
    classDef ok fill:#d4f7dc,stroke:#2a9d4b,color:#000
    classDef stop fill:#fff3bf,stroke:#e67700,color:#000
    class S,C card
    class A,D ok
    class B stop
```

This happened for real on the live AWS install on 26 Dec 2026, with gpt-oss-20b on Amazon Bedrock.

**Who pays?** Every agent belongs to a team and has an owner:

```mermaid
flowchart TB
    T["👥 Team: payments<br/>shared budget 10,000 tokens"]
    T --> I["🤖 invoice-bot<br/>own limit 5,000<br/>owner: payments-lead"]
    T --> R["🤖 refund-bot<br/>uses the team budget<br/>owner: payments-lead"]
    I -.->|"stopped when its own 5,000<br/>OR the team's 10,000 runs out"| X["🛑 429"]
    classDef team fill:#dbe9ff,stroke:#3366cc,color:#000
    classDef agent fill:#d4f7dc,stroke:#2a9d4b,color:#000
    classDef stop fill:#fff3bf,stroke:#e67700,color:#000
    class T team
    class I,R agent
    class X stop
```

## ✨ What works today (M0 – M6)

- ✅ **A public playground** ([open it](https://13-126-187-196.sslip.io/playground/)): `/playground/` is a web page where anyone can ask the real model a question and watch one shared **daily** budget go down, then see the proxy block calls with `429` when it is used up. No key or login needed; questions are never stored (D-015)
- ✅ **Live on the internet**: on one small AWS machine (k3s), with HTTPS from Let's Encrypt, the GitHub login, and a real model — **gpt-oss-20b on Amazon Bedrock** — behind the proxy. An agent's calls are counted and blocked there exactly as on kind (`config/aws`, D-013)
- ✅ Forwards any **OpenAI-compatible** request (`/v1/chat/completions`) to a provider — OpenAI, Amazon Bedrock, Ollama, or anything that speaks the same API
- ✅ Reads `usage.prompt_tokens` / `usage.completion_tokens` from each response and logs them
- ✅ The agent gets the **exact same bytes** back — the proxy is invisible
- ✅ Never logs prompts, answers, virtual keys or API keys (tests check this)
- ✅ **Streaming** (`"stream": true`): words reach the agent live, and the tokens are still counted
- ✅ Handles gzip, upstream errors (502), and graceful shutdown
- ✅ **Virtual keys per agent**: the agent sends `Authorization: Bearer ab-…`; unknown key → `401`. The agents file stores only a **hash** of each key
- ✅ **The real provider key stays in the proxy**: it swaps the virtual key for `UPSTREAM_API_KEY` before forwarding
- ✅ **Budgets per agent and per team**: an agent is blocked (`429`) when its own budget *or* its team's shared budget is used up
- ✅ **Hard limit**: tokens are *reserved* before each call and settled after, so parallel requests cannot overshoot. An answer that would not fit is **shortened** to what is left (`max_completion_tokens` is lowered) instead of refused
- ✅ **Every agent has an owner** — the proxy refuses to start otherwise
- ✅ **Live usage** per team and per agent at `GET /budgets`
- ✅ **Budgets as Kubernetes objects**: one `TokenBudget` per team; change the YAML and the live limit changes, with no restart and usage kept
- ✅ **Usage in `kubectl get tb`**: used, remaining and Ready, refreshed every 15 s
- ✅ **Budgets that refill**: `period: Day` or `period: Month` on a `TokenBudget` (or `"period"` in the agents file) starts the team's budget, and its agents' own limits, again from zero every UTC day or month. `kubectl get tb` shows the period and `status.resetsAt` the next refill. Without it a budget never refills (D-014)
- ✅ **Survives restarts and scales out**: with `BUDGET_STORE=valkey` the counters live in [Valkey](https://valkey.io), shared by every proxy replica and kept across restarts. Two replicas on kind cannot overshoot a budget together (`hack/prove-m5.sh`)
- ✅ **Fails closed**: if Valkey is down, requests get `503 budget_unavailable` within about 2 s instead of being let through; reservations of a crashed proxy expire and are charged in full
- ✅ **Metrics for Prometheus** at `GET /metrics`: input/output tokens per agent and team, and requests blocked by a budget, named after the OpenTelemetry GenAI conventions
- ✅ **One trace per LLM call** in Jaeger (OpenTelemetry): agent, team, model, tokens, duration — the span stays open until the last streamed word
- ✅ **Grafana dashboard** "token spend" on kind with `make demo-observe`: tokens by team and by agent, spend rate, blocked requests
- ✅ **A front door for the internet** (`make demo-edge`): HTTPS with certificates from cert-manager, a **GitHub login** (oauth2-proxy) in front of `/budgets`, `/metrics` and Grafana, a rate limit on the API, and timeouts long enough for slow LLM answers — on [Envoy Gateway](https://gateway.envoyproxy.io) (Gateway API)
- ✅ **Hardened for the internet**: least-privilege RBAC, only proxy pods can reach Valkey (NetworkPolicy), the namespace refuses pods that could run as root (Pod Security `restricted`), Grafana needs a login, and slow or idle clients are cut off (`408`, idle timeout)
- ✅ **Supply chain**: `govulncheck` in CI, Dependabot, GitHub secret scanning with push protection; the image is built and pushed to `ghcr.io` only after every check passed
- ✅ Thread-safe counters (mutex), proven with Go's race detector and a concurrency test
- ✅ **Tested on every push**: 87 Go tests (race detector, envtest, a real Valkey) and 37 end-to-end checks on a kind cluster in GitHub Actions
- ✅ Ships with **`fakellm`**, a fake LLM server, so you can demo everything with no API key and no GPU

```text
level=WARN msg="request rejected: missing or unknown virtual key" path=/v1/chat/completions
level=INFO msg="llm request" status=200 agent=invoice-bot team=payments model=demo input_tokens=11 output_tokens=11
level=INFO msg="answer limited to fit the budget" agent=invoice-bot team=payments asked=4096 granted=15
level=WARN msg="request blocked" agent=invoice-bot team=payments status=429 reason="agent \"invoice-bot\" has only 6 tokens left, the prompt needs about 13: over token budget"
level=WARN msg="request blocked" agent=refund-bot team=payments status=429 reason="agent \"refund-bot\": team \"payments\" has only 12 tokens left, the prompt needs about 13: over token budget"
```

## 🚀 Quick start

**Needs:** Go 1.26 or newer, `make`, `curl`.

```bash
git clone https://github.com/chikolavosaki-sys/agent-budget.git
cd agent-budget
make build
```

Open **two terminals**:

```bash
# Terminal 1 — a fake LLM on :9090
make run-fake

# Terminal 2 — the proxy on :8080 with the demo agents from examples/agents.json
make run-proxy
```

The demo has two teams and three agents:

| Agent | Team (budget) | Own budget | Demo key |
|---|---|---|---|
| `invoice-bot` | payments (100) | 50 | `ab-demo-invoice-bot` |
| `refund-bot` | payments (100) | — | `ab-demo-refund-bot` |
| `search-bot` | search (1000) | — | `ab-demo-search-bot` |

> The demo keys are deliberately simple so the commands below work. Make real keys with `make keygen`.

Act like **invoice-bot** and send a request **to the proxy** — run it 3 times:

```bash
curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer ab-demo-invoice-bot' \
  -d '{"model":"demo","messages":[{"role":"user","content":"Explain Kubernetes in one line please, simply."}]}'
```

The first two get an answer (22 tokens each). The third is blocked by the agent's own budget — 6 tokens are left, and the prompt alone needs about 13: 🎉

```json
{"error":{"code":"budget_exceeded","message":"agent \"invoice-bot\" has only 6 tokens left, the prompt needs about 13: over token budget","type":"budget_exceeded"}}
```

The budget is a **hard limit**: invoice-bot ends at 44 of 50, never above. Before each call the proxy reserves the prompt plus the longest answer that still fits, and tells the model that length (watch the log: `answer limited to fit the budget asked=4096 granted=37`).

Now try `ab-demo-refund-bot`: it has no budget of its own, but after two calls the **team** `payments` is nearly used up (88 of 100), so it is blocked too. `search-bot` keeps working — it is in another team. A wrong key gets `401`.

See everyone's spend:

```bash
curl -s localhost:8080/budgets
```

Want a real model instead? Install [Ollama](https://ollama.com) (free, runs locally), then:

```bash
ollama pull llama3.2
AGENTS_FILE=examples/agents.json UPSTREAM_URL=http://localhost:11434 ./bin/proxy
```

### On Kubernetes

With Docker running, `make demo` creates a local [kind](https://kind.sigs.k8s.io) cluster with two proxy replicas, Valkey for the shared counters, a fake LLM and two sample budgets. `hack/prove-m5.sh` then checks that the replicas share one budget and survive restarts.
Next steps: [Option D](docs/GETTING_STARTED.md#option-d--on-kubernetes-with-kind-budgets-as-yaml).

`make demo-observe` does the same plus Prometheus, Jaeger and a Grafana dashboard; `make kind-ports` then opens them on localhost.
Next steps: [Option E](docs/GETTING_STARTED.md#option-e--see-it-prometheus-jaeger-and-grafana).

`make demo-edge` (needs [Helm](https://helm.sh)) adds the front door: HTTPS, a GitHub login and a rate limit, all through one hostname, and the public playground page at `https://agent-budget.test/playground/` (point `agent-budget.test` at the Envoy port-forward, as `hack/check-edge.sh` does).
Next steps: [Option F](docs/GETTING_STARTED.md#option-f--the-front-door-https-github-login-rate-limit).

More options: [docs/GETTING_STARTED.md](docs/GETTING_STARTED.md).

### On AWS (one small machine)

`config/aws` runs everything on one EC2 t3.small (2 GB) with [k3s](https://k3s.io), a free [sslip.io](https://sslip.io) hostname, Let's Encrypt and gpt-oss-20b on Amazon Bedrock. Its header lists what to set up by hand first; [D-013](docs/DECISIONS.md) explains every choice and what 2 GB can and cannot hold. Three scripts prove and run it from the laptop:

- `hack/check-public.sh` — HTTPS, redirect, keys, GitHub login, rate limit, over the real internet
- `hack/check-rollout.sh` — an agent keeps calling while every proxy pod is replaced: no request may be dropped
- `hack/aws-switch.sh` — turn Grafana and Prometheus off when the machine is short of memory, and on again for a demo
- `hack/playground-setup.sh` — the public demo page: makes its key once and a daily TokenBudget (`LIMIT`, default 20,000 tokens); `hack/check-playground.sh` tests it

**Container image:** after every green CI run on `main`, CI pushes the image to `ghcr.io/chikolavosaki-sys/agent-budget` with two tags: `sha-<first 12 characters of the commit>` (never changes: use this one in a cluster) and `main` (the newest). It holds both `/proxy` and `/fakellm`. The package is public, like the repository: anyone can pull it, no login or image pull secret needed.

## 🔍 How it works

```mermaid
flowchart LR
    subgraph K["Kubernetes"]
        P["🛡️ agent-budget proxy<br/>2 replicas<br/>key → agent → reserve → forward → settle"]
        V[("🧮 Valkey<br/>shared counters<br/>Lua scripts")]
        C["⚙️ controller<br/>TokenBudget CRD"]
    end
    A["🤖 AI agent<br/>(virtual key)"] -- "HTTPS /v1/…" --> E
    H["🧑 person<br/>(browser)"] -- "HTTPS /budgets, /grafana/" --> E
    E["🚪 Envoy Gateway<br/>TLS · rate limit · timeouts"]
    E -- "/v1" --> P
    E -- "console" --> O["🔑 oauth2-proxy<br/>GitHub login"]
    O --> P
    O --> G["📊 Grafana"]
    P <-->|"one atomic call per request"| V
    C -. "live limits" .-> P
    P -- "request, answer capped to what is left" --> LLM["🧠 LLM provider<br/>OpenAI-compatible"]
    P -. "metrics + traces" .-> T["📈 Prometheus · Jaeger"]
    T -.-> G
    classDef ours fill:#dbe9ff,stroke:#3366cc,color:#000
    classDef door fill:#ffe8cc,stroke:#e67700,color:#000
    classDef outside fill:#f3e8ff,stroke:#8e44ad,color:#000
    classDef see fill:#d4f7dc,stroke:#2a9d4b,color:#000
    class P,V,C ours
    class E,O door
    class A,H,LLM outside
    class G,T see
```

🟦 agent-budget · 🟧 front door · 🟪 outside world · 🟩 dashboards

Envoy and oauth2-proxy are the front door (`config/edge`, M6); without them, agents talk to the proxy directly.

The life of one request:

```mermaid
sequenceDiagram
    autonumber
    participant Agent
    participant Proxy as agent-budget proxy
    participant Meter as Meter (memory or Valkey)
    participant LLM as LLM provider
    Agent->>Proxy: POST /v1/chat/completions<br/>Authorization: Bearer ab-demo-invoice-bot
    Note over Proxy: sha256(key) → agent invoice-bot, team payments
    alt unknown key
        Proxy-->>Agent: 401 invalid_api_key
    else known agent
        Proxy->>Meter: Reserve("invoice-bot", prompt estimate, max answer)
        alt nothing left, or the prompt does not fit
            Meter-->>Proxy: ErrOverBudget
            Proxy-->>Agent: 429 (LLM never called)
        else reserved
            Meter-->>Proxy: reservation (answer shortened to what is left)
            Proxy->>LLM: request with max_completion_tokens set,<br/>Authorization: Bearer UPSTREAM_API_KEY
            LLM-->>Proxy: 200 OK {choices, usage}
            Proxy->>Meter: Settle(reservation, input + output)
            Proxy-->>Agent: identical response
        end
    end
```

The full walkthrough — network → process → memory — is in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## ⚙️ Configuration

| Variable | Default | Meaning |
|---|---|---|
| `LISTEN_ADDR` | `:8080` | Where the proxy listens |
| `UPSTREAM_URL` | `http://localhost:11434` | Base URL of the LLM provider (default is Ollama) |
| `BUDGET_SOURCE` | *(empty)* | `kubernetes` = read budgets from `TokenBudget` objects. Do not set `AGENTS_FILE` too |
| `AGENTS_FILE` | *(empty)* | JSON file with teams, agents, owners, budgets and key hashes ([example](examples/agents.json)). Empty (and no `BUDGET_SOURCE`) = watch-only: no keys checked, nothing blocked |
| `UPSTREAM_API_KEY` | *(empty)* | The real provider key, sent instead of the agent's virtual key. Empty = no `Authorization` sent (fine for Ollama) |
| `BUDGET_STORE` | `memory` | `memory`: counters live in this process, lost on restart. `valkey`: counters live in Valkey, shared by every replica and kept across restarts |
| `VALKEY_ADDR` | *(empty)* | Valkey `host:port`; needed with `BUDGET_STORE=valkey`. One Valkey server, not a cluster |
| `VALKEY_PASSWORD` | *(empty)* | Valkey password (from a Secret on Kubernetes). Never logged |
| `RESERVATION_TTL` | `15m` | How long a reservation is held if it is never settled (its proxy died); then it is charged in full |
| `LOG_FORMAT` | `text` | `text` for humans, `json` for log tools |
| `DEFAULT_MAX_TOKENS` | `4096` | Answer length reserved for a request that sets no `max_completion_tokens` / `max_tokens`. Like any cap, it is shortened to what is left in the budget |
| `PLAYGROUND_KEY` | *(empty)* | Virtual key of the agent that answers the public page `/playground/` (from the Secret `agent-budget-playground`). Empty = no playground. Needs budgets (`AGENTS_FILE` or `BUDGET_SOURCE`) |
| `PLAYGROUND_MODEL` | `demo` | Model the playground asks; visitors cannot change it |
| `PLAYGROUND_MAX_ANSWER_TOKENS` | `800` | Answer cap per playground question, reasoning included |
| `PLAYGROUND_REASONING_EFFORT` | *(empty)* | Sent as `reasoning_effort` when set, for example `low` |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | *(empty)* | Where to send traces over OTLP/HTTP, for example `http://jaeger:4318`. Empty = no traces. Other standard `OTEL_*` variables work too |

| Endpoint | What it does |
|---|---|
| `GET /healthz` | `ok` — is the proxy alive? |
| `GET /readyz` | `503` until a budget config is loaded, then `ok` |
| `GET /budgets` | Live usage per team and per agent as JSON: `used`, `reserved` (held by calls still running), `limit`, `remaining`, and `resetsAt` for a budget with a period |
| `GET /metrics` | Token and blocked-request counters in Prometheus format |
| `GET /playground/` | The public demo page, only with `PLAYGROUND_KEY` set; also `POST /playground/ask` and `GET /playground/budget` |
| anything else | Forwarded to the LLM provider (after the key and budget checks) |

| Command | What it does |
|---|---|
| `proxy keygen` (or `make keygen`) | Prints a new random virtual key and the `key_sha256` to put in the agents file (or `keySHA256` in a `TokenBudget`) |

## 🗂️ Project structure

```text
agent-budget/
├── api/v1alpha1/     # Go types of the TokenBudget CRD
├── cmd/
│   ├── proxy/        # the proxy program (main.go, kubernetes.go, store.go)
│   └── fakellm/      # fake OpenAI-compatible LLM for demos
├── config/           # Kubernetes YAML: CRD, RBAC, proxy, Valkey, fakellm, samples
│   ├── observability/ # + Prometheus, Jaeger, Grafana and its dashboard
│   ├── edge/         # + front door: Envoy Gateway, cert-manager, oauth2-proxy, rate limit
│   ├── cloud/        # edge, changed for a cloud cluster (Let's Encrypt, ghcr image, real model)
│   └── aws/          # cloud, changed for one AWS machine with k3s (sslip.io, Bedrock, no Jaeger)
├── examples/
│   └── agents.json   # demo teams, agents and key hashes
├── internal/
│   ├── proxy/
│   │   ├── proxy.go        # key check, reserve, forward, read usage, settle
│   │   ├── request.go      # read the request: prompt estimate, answer cap, include_usage
│   │   ├── usage.go        # parse "usage" from the response JSON
│   │   ├── stream.go       # reader that counts SSE streams
│   │   └── *_test.go       # tests with a fake provider (incl. concurrency)
│   ├── agents/
│   │   ├── agents.go       # load + validate agents file, virtual key → agent
│   │   └── agents_test.go
│   ├── meter/
│   │   ├── meter.go        # per-agent + per-team limits and reservations
│   │   ├── store.go        # Store interface: where the counters live
│   │   ├── memory.go       # in-memory store (default)
│   │   ├── valkey.go       # Valkey store: Lua scripts for reserve, settle, sweep
│   │   └── *_test.go       # one test suite run against both stores, with -race
│   ├── playground/         # the public demo page: questions go through the proxy as playground-bot
│   ├── state/              # live config: swap agents and limits while running
│   ├── telemetry/          # OpenTelemetry metrics (/metrics) and traces (OTLP)
│   └── controller/         # TokenBudgets → live config, usage → status
├── docs/             # architecture, getting started, concepts, decisions
├── hack/             # e2e scripts on kind: prove-m5.sh (two replicas), check-rbac.sh, check-netpol.sh,
│                     #   check-podsecurity.sh, check-grafana.sh, check-edge.sh (front door), check-playground.sh;
│                     #   on kind and live: check-rollout.sh, playground-setup.sh; live only: check-public.sh, aws-switch.sh
├── Dockerfile        # image with proxy + fakellm
├── Makefile          # build / test / lint / run / demo
└── ROADMAP.md
```

## 🧪 Development

```bash
make help       # list all commands
make build      # build bin/proxy and bin/fakellm
make test       # unit + controller tests with the Go race detector
make test-valkey # the meter tests again, against a real Valkey in Docker
make cover      # test coverage report
make lint       # golangci-lint
make vulncheck  # known vulnerabilities in code we really call (govulncheck)
make demo       # everything on a local kind cluster (needs Docker)
make demo-observe  # the same + Prometheus, Jaeger, Grafana
make demo-edge  # the same + HTTPS, GitHub login, rate limit (needs Helm)
make e2e       # make demo-edge + about 45 checks: RBAC, NetworkPolicy, Pod Security, Grafana, front door, playground, rollout, two replicas (also in CI)
make kind-ports # open proxy, Grafana, Jaeger and Prometheus on localhost
make kind-down  # delete that cluster
```

Tests use `httptest` to start a **fake provider** inside the test, so they need no API key. The controller test runs against a real Kubernetes API server (envtest); `make test` downloads it the first time.

## 🗺️ Roadmap

| | Milestone | What it adds |
|---|---|---|
| ✅ | **M0 — Hello proxy** | Forward requests, log token usage |
| ✅ | **M1 — Count and block** | Per-team counter in memory; HTTP `429` when over budget |
| ✅ | **M2 — Know the agent** | Virtual key per agent; owner + per-agent and per-team budgets |
| ✅ | **M3 — Budgets in Kubernetes** | A `TokenBudget` custom resource; change YAML → change the live limit |
| ✅ | **M4 — See it** | OpenTelemetry traces + Prometheus metrics + a Grafana dashboard |
| ✅ | **IDEA-2 — Hard limit** | Reserve tokens before a call, so parallel requests cannot overshoot |
| ✅ | **M5 — Survive restarts** | Counters in Valkey, two proxy replicas, leader election, reservations that expire |
| ✅ | **M6 — Deploy** | Running on the internet: k3s on AWS, HTTPS, GitHub login, gpt-oss-20b on Bedrock, zero-downtime rolling updates |
| ⬜ | **M7 — kagent** | Real Kubernetes AI agents running through the proxy |

Details: [ROADMAP.md](ROADMAP.md).

## ⚠️ Known limits

- The **prompt size is estimated** (text bytes ÷ 4) before the call. If the real prompt is bigger than the estimate, the budget can go over by that difference. See [Architecture → reserve, then settle](docs/ARCHITECTURE.md#reserve-then-settle-the-hard-limit). Providers can add a hidden system prompt: on Bedrock a 6-word question counted as 74 prompt tokens, and a 1,500-token budget ended at 1,560 (IDEA-8).
- With a **reasoning model** (gpt-oss), thinking counts as output tokens. A shortened answer near the end of a budget can be all thinking and no answer (IDEA-9).
- A request **without its own `max_tokens`** reserves up to `DEFAULT_MAX_TOKENS`. Near the end of a budget it can hold everything that is left until it finishes, so parallel calls of the same team get `429` meanwhile.
- A stream that **breaks before its last chunk**, or a call the agent hangs up on, is charged **everything reserved** — the real count never arrives (fail closed).
- OpenAI's newer `/v1/responses` API is forwarded but **not counted or capped** yet (its usage fields have other names) — see IDEA-5 in [research/IDEAS.md](research/IDEAS.md).
- With the default `BUDGET_STORE=memory`, counters reset when the proxy restarts and each replica counts on its own: use `BUDGET_STORE=valkey` for more than one replica (the Kubernetes setup does).
- **Valkey is a single point of failure**: while it is down, every request gets `503` (fail closed). There is one Valkey pod, with no replica or Sentinel. Its AOF is written every second, so a Valkey crash can lose about 1 s of counts.
- One Valkey **server** only: Valkey Cluster is not supported (the sweep script reads keys it cannot name in advance).
- A call that runs longer than `RESERVATION_TTL` (15 min) is charged its whole reservation.
- **Budget periods** follow each proxy's clock: replicas a few milliseconds apart can disagree right at midnight UTC. A call reserved before midnight is charged to the old day. Changing `period` on an existing budget starts it from zero. With `BUDGET_STORE=memory` each old day keeps a small entry until the proxy restarts (Valkey deletes them a day after the period ends).
- Changing the agents file needs a **proxy restart**; `TokenBudget` edits on Kubernetes are live.
- `GET /budgets` and `GET /metrics` have **no login on the proxy itself** — anyone who can reach the proxy can see names and spend (no keys or prompts). Through the front door (`config/edge`) they need the GitHub login; inside the cluster they stay open.
- The **playground's daily budget is shared**: one visitor can use it up for everyone until 00:00 UTC (its rate limit is per Envoy pod, not per visitor).
- The front door's **rate limit** counts per Envoy pod and per route, not per agent. Grafana asks for two logins there (GitHub, then its own `admin`).
- The observability setup is a **demo**: Prometheus and Jaeger keep data only until their pod restarts, the token graphs count since each proxy pod started (the budget numbers in Valkey do not reset), and Grafana has a single `admin` user (random password in a Secret, no anonymous access). Traces are viewed in Jaeger's own UI: Jaeger 2.21+ dropped the API that Grafana's Jaeger plugin uses.
- Only the **OpenAI-compatible** response format is understood.

## 📚 Documentation

- [Getting started](docs/GETTING_STARTED.md) — run it with fakellm, Ollama or OpenAI
- [Architecture](docs/ARCHITECTURE.md) — how a request flows, layer by layer
- [Concepts](docs/CONCEPTS.md) — every term explained with an everyday analogy
- [Decisions](docs/DECISIONS.md) — why things are built the way they are

## 📄 License

[Apache-2.0](LICENSE). Built as a college project to learn Go, Kubernetes and distributed systems.
