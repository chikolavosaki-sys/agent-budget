# Getting started

This guide runs agent-budget four ways. Start with **Option A** — it needs nothing but Go. **Option D** runs it on Kubernetes.

## Prerequisites

| Tool | Why | Check |
|---|---|---|
| Go 1.26+ | build the code | `go version` |
| make | run the shortcuts | `make --version` |
| curl | pretend to be an agent | `curl --version` |
| golangci-lint 2.15+ *(optional)* | `make lint` | `golangci-lint --version` |

> **golangci-lint and Go 1.27:** older golangci-lint builds (for example 2.10) crash on Go 1.27 with
> `export data version 5 is greater than maximum supported version 2`. Install a newer one:
> `go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest`

Build once:

```bash
make build      # creates bin/proxy and bin/fakellm
```

---

## Option A — fake LLM (no key, no GPU, no internet)

`fakellm` is a tiny server that pretends to be an OpenAI-compatible LLM. It always gives the same answer and estimates tokens as *characters ÷ 4*.

```bash
# Terminal 1
make run-fake          # fake LLM on :9090

# Terminal 2
make run-proxy         # proxy on :8080 → forwards to :9090, agents from examples/agents.json
```

```bash
# Terminal 3 — you are the agent "search-bot"
curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer ab-demo-search-bot' \
  -d '{"model":"demo-model","messages":[{"role":"user","content":"Hello there!"}]}'
```

Terminal 2 shows:

```text
level=INFO msg="llm request" method=POST path=/v1/chat/completions status=200 stream=false agent=search-bot team=search duration_ms=1 model=demo-model input_tokens=3 output_tokens=11
```

Use your own agents file with `make run-proxy AGENTS_FILE=my-agents.json`.

Press **Ctrl+C** in Terminal 2 — the proxy finishes any running request, prints `shutting down`, and exits cleanly.

### Keep the counters in Valkey (optional)

By default the counters live in the proxy's memory and start at 0 again after a restart. To keep them — and to run two proxies that share one budget — put them in [Valkey](https://valkey.io):

```bash
make valkey-up        # a throwaway Valkey in Docker on 127.0.0.1:6379
make build
BUDGET_STORE=valkey VALKEY_ADDR=127.0.0.1:6379 UPSTREAM_URL=http://localhost:9090 \
  AGENTS_FILE=examples/agents.json ./bin/proxy
```

The log says `budget store kind=valkey addr=127.0.0.1:6379 reservation_ttl=15m0s`. Stop the proxy and start it again: `curl localhost:8080/budgets` still shows the old numbers. Start a second proxy with `LISTEN_ADDR=:8081` and the same Valkey: both show the same numbers, and together they cannot spend more than the budget. Stop Valkey (`make valkey-down`, which also deletes its data) and requests get `503 budget_unavailable`.

---

## Option B — a real model with Ollama (free, local)

[Ollama](https://ollama.com) runs open models on your own laptop and serves an
[OpenAI-compatible API](https://docs.ollama.com/api/openai-compatibility) on port `11434`.

```bash
ollama pull llama3.2                              # one-time download
AGENTS_FILE=examples/agents.json ./bin/proxy      # UPSTREAM_URL defaults to http://localhost:11434
```

```bash
curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer ab-demo-search-bot' \
  -d '{"model":"llama3.2","messages":[{"role":"user","content":"What is a proxy? One sentence."}]}'
```

Ollama needs no API key, so leave `UPSTREAM_API_KEY` empty.

---

## Option C — OpenAI (or any OpenAI-compatible cloud API)

The **proxy** holds the real key; agents only get virtual keys:

```bash
AGENTS_FILE=examples/agents.json \
UPSTREAM_URL=https://api.openai.com \
UPSTREAM_API_KEY="$OPENAI_API_KEY" \
./bin/proxy
```

```bash
curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer ab-demo-search-bot' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"Hi"}]}'
```

The proxy removes the virtual key and sends `Authorization: Bearer $UPSTREAM_API_KEY` to OpenAI.
Neither key is ever logged. Keep the real key in an environment variable (or a Kubernetes Secret) — never commit it.

> **Watch-only mode:** without `AGENTS_FILE`, no keys are checked, the agent's own `Authorization`
> header is passed through unchanged, and nothing is blocked — tokens are only logged.

---

## Option D — on Kubernetes with kind (budgets as YAML)

Here budgets are not a file: each team is a `TokenBudget` object in Kubernetes, and editing it changes the live limit — no restart.

**Needs:** [Docker](https://docs.docker.com/get-docker/) running. `make` downloads `kind` and `kubectl` into `bin/` itself.

```bash
make demo
```

This one command:

1. `kind-up` — creates a cluster called `agent-budget` (skipped if it exists)
2. `kind-load` — builds the image `agent-budget:dev` and copies it into the cluster
3. `kind-deploy` — creates a random Valkey password Secret (once), installs the CRD, RBAC, Valkey, **two** proxy replicas and the fake LLM in namespace `agent-budget`, and waits until they are ready. A proxy pod may restart once or twice at first: it exits until Valkey is up.
4. applies `config/samples/tokenbudgets.yaml` — the same teams and demo keys as Option A

```text
NAME       LIMIT   USED   REMAINING   READY   AGE
payments   100     0      100         True    2s
search     1000    0      1000        True    2s
```

Open a tunnel from your laptop to the proxy (keep this terminal open):

```bash
./bin/kubectl --context kind-agent-budget -n agent-budget port-forward svc/agent-budget-proxy 8080:8080
```

In another terminal, call it exactly like in Option A:

```bash
curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer ab-demo-invoice-bot' \
  -d '{"model":"demo","messages":[{"role":"user","content":"Explain Kubernetes in one line please, simply."}]}'
```

### Change the limit live

```bash
K="./bin/kubectl --context kind-agent-budget"
$K patch tb payments --type merge -p '{"spec":{"limit":20}}'   # below the 22 tokens just used
$K get tb                                                       # USED stays, READY stays True
```

The next request from `invoice-bot` or `refund-bot` gets `429`. Raise the limit again (`"limit":1000`) and they work again — same pod, no restart, usage kept. You can also edit the YAML file and run `$K apply -f config/samples/tokenbudgets.yaml`.

`USED` in `kubectl get tb` is refreshed every 15 seconds; `curl localhost:8080/budgets` is always live. In Kubernetes mode, names include the namespace: team `default/payments`, agent `default/invoice-bot`.

### Two replicas, one budget

The proxy runs as **two pods** that share their counters in Valkey, so a request may go to either one and the budget still holds. One prints the proof:

```bash
hack/prove-m5.sh
```

It checks that both pods apply a new TokenBudget, that 40 parallel calls split over both pods stay within the budget (and both pods, Valkey and `kubectl get tb` agree), and that the counts survive deleting the leader pod, stopping Valkey (requests get `503` meanwhile) and killing Valkey with `kill -9`. It restarts pods, so run it only on the demo cluster.

Three security checks (they only ask, dry-run or start throwaway pods; nothing else is changed):

```bash
hack/check-rbac.sh         # the proxy may do what it needs and nothing more
hack/check-netpol.sh       # only proxy pods can reach Valkey
hack/check-podsecurity.sh  # pods that could run as root are refused in agent-budget
hack/check-grafana.sh      # Grafana needs a login; admin/admin is refused (needs make demo-observe)
```

`make e2e` runs `make build` and `make demo` with observability, and then these checks and `hack/prove-m5.sh`, always on the kind cluster (about 3–4 minutes once the cluster exists). CI runs it on every push to `main` and every pull request.

Which pod writes the TokenBudget status (the *leader*):

```bash
$K -n agent-budget get lease agent-budget-proxy    # HOLDER = the leader pod
```

### What Kubernetes checks for you

The CRD has rules, so a bad TokenBudget is refused before the proxy ever sees it — for example a missing `owner`, a negative `limit` or a `keySHA256` that is not 64 hex characters. `kubectl apply` prints every problem.

If two TokenBudgets use the same agent name (in one namespace) or the same key, the newer one is **not applied** and shows `READY False`:

```bash
$K describe tb <name>     # Conditions: Ready False, reason Conflict, and which agent or key clashes
```

### Clean up

```bash
make kind-undeploy   # remove the proxy, Valkey, fake LLM and CRD (keeps the cluster)
make kind-down       # delete the whole cluster
```

`kind-undeploy` keeps Valkey's volume (`data-agent-budget-valkey-0`) and the password Secret, so the counts come back with the next `make demo`. To start from 0: `$K -n agent-budget delete pvc data-agent-budget-valkey-0`.

---

## Option E — see it (Prometheus, Jaeger and Grafana)

Same as Option D, plus three tools that **explain** the spend. They never block anything: budgets are enforced by the proxy alone ([D-001](DECISIONS.md)).

| Tool | What it shows | Where |
|---|---|---|
| **Prometheus** | numbers over time, read from the proxy's `GET /metrics` every 5 s | http://localhost:9091 |
| **Jaeger** | one trace per LLM call: agent, team, model, tokens, how long it took | http://localhost:16686 |
| **Grafana** | the dashboard *agent-budget: token spend* | http://localhost:3000 |

**Needs:** Docker running, and a few minutes the first time (the cluster downloads the three images).

```bash
make demo-observe   # like `make demo`, but installs config/observability
make kind-ports     # keep this terminal open; Ctrl+C closes all four tunnels
```

`kind-ports` opens the proxy on `localhost:8080` too. In another terminal, send a few requests as in Option A — run this 3 times:

```bash
curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer ab-demo-invoice-bot' \
  -d '{"model":"demo","messages":[{"role":"user","content":"Explain Kubernetes in one line please, simply."}]}'
```

The third is blocked (`429`). Now look:

- **Grafana** (http://localhost:3000) opens on the dashboard: tokens by team, tokens by agent, requests blocked (`429`) by agent, and two graphs (tokens per minute by agent, blocked requests per minute by team). It refreshes every 10 s. Log in as `admin`; the password is random, made by `make kind-secrets`, and shown by
  `./bin/kubectl --context kind-agent-budget -n agent-budget get secret grafana-admin -o jsonpath='{.data.password}' | base64 -d; echo`
  There is no anonymous access.
- **Jaeger** (http://localhost:16686): pick service **agent-budget-proxy** → *Find Traces*. Each call is one span named `chat` with `gen_ai.agent.name`, `agentbudget.team`, `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`. Calls refused with `401` or `429` have no span: the LLM was never called.
- **Raw metrics**: `curl -s localhost:8080/metrics | grep gen_ai`.

The bars count **since each proxy pod started**: Prometheus reads both pods and the dashboard adds them up, and a restarted pod starts again at 0. The budgets themselves live in Valkey and do not reset — `kubectl get tb` and `/budgets` show the real totals.

**Without Kubernetes:** `GET /metrics` always works. For traces, start the proxy with `OTEL_EXPORTER_OTLP_ENDPOINT` set to any OTLP/HTTP collector (for example a Jaeger you run yourself, port `4318`). If the collector is down, requests still work; the proxy logs a `WARN` and drops the traces.

Clean up as in Option D, but name the folder: `make kind-undeploy DEPLOY_DIR=config/observability`.

## Option F — the front door (HTTPS, GitHub login, rate limit)

Option E, plus what a public install needs in front of it ([D-012](DECISIONS.md)). Think of a building's main gate: one gate (the **Gateway**), a guard who checks ID cards (**oauth2-proxy**, with GitHub as the ID office), a lock on the doors (**HTTPS**, certificates from **cert-manager**) and a turnstile that lets only so many people in per second (the **rate limit**).

| Path | Goes to | Who may pass |
|---|---|---|
| `http://…` anything | `301` to `https://…` | — |
| `https://…/v1/…` | the proxy | agents with their virtual key (as before); at most 20 requests/s per Envoy pod |
| `https://…/budgets`, `/metrics`, `/grafana/` | oauth2-proxy, then the proxy or Grafana | GitHub users listed in the ConfigMap `oauth2-proxy-users` |

**Needs:** Docker, [Helm](https://helm.sh) 3 or newer, and a few minutes the first time.

```bash
make demo-edge          # cluster, Envoy Gateway, cert-manager, then config/edge
make build              # check-edge makes its own test agent with bin/proxy keygen
KUBECTL="./bin/kubectl --context kind-agent-budget" hack/check-edge.sh
```

`check-edge.sh` prints one line per check: the certificate is valid for `agent-budget.test`, http redirects, an agent gets `200` with its key and `401` without, a 20-second answer is not cut off, the three console paths redirect to GitHub's login page, and a burst of requests gets `429`.

To try it with curl yourself, open a tunnel to Envoy and point the name at it:

```bash
SVC=$(./bin/kubectl --context kind-agent-budget -n envoy-gateway-system get svc \
  -l gateway.envoyproxy.io/owning-gateway-name=agent-budget -o jsonpath='{.items[0].metadata.name}')
./bin/kubectl --context kind-agent-budget -n envoy-gateway-system port-forward svc/$SVC 8443:443 &
curl -k --resolve agent-budget.test:8443:127.0.0.1 https://agent-budget.test:8443/budgets -i | head -3
```

`-k` skips the certificate check: the kind certificate comes from a CA made inside the cluster, which your computer does not know. (`check-edge.sh` trusts that CA instead.)

**On kind the GitHub login cannot be finished**: the Secret `oauth2-proxy` holds placeholder values, so GitHub would reject the login. For a real login, create a GitHub OAuth app (GitHub → Settings → Developer settings → OAuth Apps), with callback URL `https://<your host>/oauth2/callback`, and put its client ID and secret in that Secret. Never commit them.

Clean up: `make kind-undeploy DEPLOY_DIR=config/edge` (Envoy Gateway and cert-manager stay; `make kind-down` removes everything).

**In the cloud:** `config/cloud` is `config/edge` changed for an AKS cluster: Let's Encrypt instead of the kind CA, a public hostname from Azure (`<label>.<region>.cloudapp.azure.com`, free, no domain to buy), the image from ghcr.io, a real provider instead of fakellm, and the two proxy replicas spread over nodes. Its `kustomization.yaml` lists every step, and every value to change is marked `change-me`. `make e2e` checks it with a server dry run; it has not run on a real cloud cluster yet.

---

## Agents, keys and budgets

### The agents file

All agents and teams live in one JSON file ([`examples/agents.json`](../examples/agents.json)):

```json
{
  "teams": [
    { "name": "payments", "budget": 100 },
    { "name": "search",   "budget": 1000 }
  ],
  "agents": [
    {
      "name": "invoice-bot",
      "team": "payments",
      "owner": "payments-lead",
      "budget": 50,
      "key_sha256": "0349141c…"
    }
  ]
}
```

| Field | Required | Meaning |
|---|---|---|
| `teams[].name` | yes | Lowercase letters, digits, `-`, `.`, `_` (Kubernetes style) |
| `teams[].budget` | yes | Tokens the whole team may use (input + output) |
| `teams[].period` | no | `"Day"` or `"Month"`: the team's budget and its agents' own budgets start again from zero every UTC day or month. Leave it out and the budget never refills |
| `agents[].name` | yes | Same naming rules as teams; must be unique |
| `agents[].team` | yes | Must be listed in `teams` |
| `agents[].owner` | yes | Who is responsible for this agent. **No owner, no start.** |
| `agents[].budget` | no | The agent's own limit. Leave it out to use only the team budget |
| `agents[].key_sha256` | yes | SHA-256 of the agent's virtual key (from `make keygen`) |

Budgets count **input + output tokens** — per day or month with `period`, otherwise for the lifetime of the proxy process, or across restarts with `BUDGET_STORE=valkey`. Changing the file needs a restart — on Kubernetes (Option D) edits are live.

If anything is wrong (typo in a field name, unknown team, missing owner, two agents with the same key), the proxy refuses to start and lists **every** problem at once:

```text
error: agents file bad.json: agent "x": team "nope" is not in the teams list
agent "x": owner is required — every agent needs someone responsible for it
agent "x": key_sha256 must be 64 lowercase hex characters (run: proxy keygen)
```

### Adding an agent

```bash
make keygen
```

```text
key:        ab-3OV6ZIKMVDHAE6FYBN6CIVDV6H
key_sha256: b47681de7e64503a007f9ad89dbbcec4198316a3e93f1b135a00aa30440f4820
```

1. Give the **key** to the agent (for example as its `OPENAI_API_KEY`). It is shown only once.
2. Put the **key_sha256** in the agents file, with a name, team and owner.
3. Restart the proxy.

Why only the hash? The file can be committed or put in a Kubernetes ConfigMap: someone who reads it still cannot call the proxy, because a SHA-256 hash cannot be turned back into the key.

### How the agent calls

The agent uses its virtual key exactly like a provider key:

```bash
-H 'Authorization: Bearer ab-demo-invoice-bot'
```

Most OpenAI SDKs only need two settings: base URL `http://<proxy>:8080/v1` and API key `ab-…`.

### What the agent gets back

| Situation | Status | `error.code` |
|---|---|---|
| Key is valid and budgets have tokens left | the provider's answer | — |
| No key, or a key the proxy does not know | `401 Unauthorized` | `invalid_api_key` |
| Less is left than the agent asked for | the provider's answer, **shortened** (`finish_reason: "length"`) | — |
| The agent's own budget cannot hold the prompt | `429 Too Many Requests` | `budget_exceeded` (message names the **agent**) |
| The agent's team budget cannot hold the prompt | `429 Too Many Requests` | `budget_exceeded` (message names the **team**) |
| `n` or `best_of` above 128, or a `max_tokens` that is not a whole number | `400 Bad Request` | `invalid_request` |

The error body uses the same shape as OpenAI errors, so agent SDKs show the message:

```json
{"error":{"code":"budget_exceeded","message":"agent \"refund-bot\": team \"payments\" has only 12 tokens left, the prompt needs about 13: over token budget","type":"budget_exceeded"}}
```

### Watching spend live

```bash
watch -n1 curl -s localhost:8080/budgets
```

```json
{
  "teams": [
    { "name": "payments", "used": 88, "reserved": 0, "limit": 100,  "remaining": 12 },
    { "name": "search",   "used": 22, "reserved": 0, "limit": 1000, "remaining": 978 }
  ],
  "agents": [
    { "name": "invoice-bot", "team": "payments", "used": 44, "reserved": 0, "limit": 50, "remaining": 6 },
    { "name": "refund-bot",  "team": "payments", "used": 44, "reserved": 0 },
    { "name": "search-bot",  "team": "search",   "used": 22, "reserved": 0 }
  ]
}
```

`reserved` is what calls **still running** hold right now; it goes back to 0 when they finish. `remaining` = limit − used − reserved. Agents without their own budget show no `limit` or `remaining`.

For charts over time, see [Option E](#option-e--see-it-prometheus-jaeger-and-grafana).

## Streaming

Add `"stream": true` and use `curl -N` (no buffering) to watch the words arrive one by one:

```bash
curl -sN localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer ab-demo-search-bot' \
  -d '{"model":"demo","stream":true,"messages":[{"role":"user","content":"Hello there!"}]}'
```

```text
data: {"choices":[{"delta":{"content":"Hello "},"index":0}], …}
data: {"choices":[{"delta":{"content":"from "},"index":0}], …}
…
data: {"choices":[],"usage":{"completion_tokens":11,"prompt_tokens":3,"total_tokens":14}, …}
data: [DONE]
```

Streams are counted against the budget like any other request. To do that, the proxy turns on
`stream_options.include_usage` in your request, so you will see **one extra chunk** with an empty
`choices` array and the `usage` just before `[DONE]`. Agent SDKs that follow the OpenAI format handle it.

## JSON logs

For log tools (Loki, Elasticsearch, `jq`):

```bash
LOG_FORMAT=json UPSTREAM_URL=http://localhost:9090 ./bin/proxy
```

```json
{"time":"…","level":"INFO","msg":"llm request","method":"POST","path":"/v1/chat/completions","status":200,"duration_ms":1,"model":"demo-model","input_tokens":3,"output_tokens":11}
```

## What the log messages mean

| Message | Level | Meaning |
|---|---|---|
| `agents loaded` | INFO | Startup: number of teams and agents, and whether `UPSTREAM_API_KEY` is set |
| `AGENTS_FILE is empty: watch-only mode…` | WARN | Startup: no keys checked, nothing blocked |
| `llm request` | INFO | Success; the real tokens are charged to the agent and its team, and the rest of the reservation is freed |
| `request rejected: missing or unknown virtual key` | WARN | 401; the key itself is never logged |
| `answer limited to fit the budget` | INFO | The answer cap was lowered from `asked` to `granted` tokens, so it fits what is left |
| `request blocked` | WARN | Not enough left in the agent's or team's budget for this prompt (429); provider not called |
| `llm request failed upstream` | WARN | Provider returned a non-200 status (passed back to the agent as-is) |
| `could not read token usage: charging the reservation` | WARN | 200 OK but no readable `usage` in the body; everything reserved is charged |
| `stream ended without usage: charging the reservation` | WARN | A stream finished (or broke) without a usage chunk; everything reserved is charged |
| `response too large to read usage: charging the reservation` | WARN | Body over 10 MiB — passed through; everything reserved is charged |
| `upstream unreachable` | ERROR | Provider is down; agent receives `502 Bad Gateway` |
| `budget store` | INFO | Startup: where the counters live (`kind=memory` or `valkey`), the Valkey address and `reservation_ttl` |
| `budget store unavailable: request refused` | ERROR | Valkey did not answer; the agent got `503 budget_unavailable` |
| `could not settle reservation: it stays held until it expires, then is charged in full` | WARN | Valkey was unreachable after the call |
| `call outlived its reservation: the whole reservation was charged` | WARN | The call ran longer than `RESERVATION_TTL` |
| `expired reservations charged in full` | WARN | The sweeper charged reservations that were never settled (a proxy died); `count` says how many |
| `could not sweep expired reservations` | WARN | The sweeper could not reach Valkey; it tries again in 30 s |

## Troubleshooting

| Symptom | Fix |
|---|---|
| `502 Bad Gateway` | The provider is not running. Is `fakellm` / Ollama up? Check `UPSTREAM_URL`. |
| `bind: address already in use` | Something else uses the port. Try `LISTEN_ADDR=:8081`. |
| `UPSTREAM_URL must look like http://host:port` | Add the scheme: `http://localhost:9090`, not `localhost:9090`. |
| Every request gets `401 invalid_api_key` | Send `Authorization: Bearer ab-…`, and check that `key_sha256` in the agents file is the hash of that exact key. |
| The provider answers `401` | `UPSTREAM_API_KEY` is missing or wrong (the agent's virtual key is never sent to the provider). |
| `413 request_too_large` | Request body over 32 MiB. |
| `408 request_timeout` | The request body did not arrive within 60 s. |
| `400 invalid_request` about `stream_options` | `stream_options` must be a JSON object, e.g. `{"include_usage":true}`. |
| Provider rejects `stream_options` | Some older OpenAI-compatible servers do not know this field. Use a newer version, or don't stream. |
| `GET /budgets` returns 404 `watch-only mode` | `AGENTS_FILE` is empty — there are no budgets to show. |
| `503 budget_unavailable` | Valkey is down or not answering within 2 s. Check `VALKEY_ADDR`, or on kind `$K -n agent-budget get pods`. |
| `error: connect to Valkey at …` at start | Valkey is not reachable. Locally: `make valkey-up`. On Kubernetes the pod restarts until Valkey is ready. |
| `BUDGET_STORE=valkey needs VALKEY_ADDR` | Set `VALKEY_ADDR=host:port`. |
| `docker: command not found` (WSL) | Docker Desktop is not running, or its WSL integration is off. Start Docker Desktop and open a new terminal. |
| `make demo-observe` times out waiting for `grafana` | The cluster is still downloading the Grafana image the first time. Check with `./bin/kubectl --context kind-agent-budget -n agent-budget get pods`, then run `make kind-deploy DEPLOY_DIR=config/observability` again. |
| No `agent-budget-proxy` service in Jaeger | Traces are off: the proxy log says `msg=tracing enabled=false` when `OTEL_EXPORTER_OTLP_ENDPOINT` is empty. Spans are sent in batches, so wait about 5 s after a request. |
| `WARN telemetry export failed` or `could not send the last traces` | The proxy cannot reach the collector. Requests are not affected; check the endpoint URL and that Jaeger is running. |
| A Grafana panel says *No data* | No request has been made since the proxy started, or Prometheus has not read `/metrics` yet (every 5 s). "Requests blocked" stays empty until a `429` happens. |
