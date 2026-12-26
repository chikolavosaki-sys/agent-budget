# Architecture decisions

Newest first. One entry per real decision. Keep each entry short; link to a proposal for detail.

Format:

```
## D-<number>: <title> (<YYYY-MM-DD>)
- Context: what problem forced a choice
- Options considered: A / B / C
- Decision: the option chosen
- Why: the deciding reasons and the trade-off we accept
- Status: accepted | superseded by D-<n>
```

## D-015: Playground — a public demo page that spends a shared daily budget (2026-12-27)
- Context: the project needs a link anyone can open (a resume, a demo) to see enforcement work, without a key, a cluster or the GitHub login. Opening `/v1` to the public would hand out a model; showing it needs a page.
- Options considered:
  - Where the page lives: a separate web app calling the proxy over HTTP / **inside the proxy** (`internal/playground`, files embedded in the binary).
  - How it calls the model: straight to the provider / **through the proxy's own handler, as an agent with a virtual key** (in-process, no network hop), so every question takes the real path: key check, reserve, provider, settle, metrics.
  - What limits visitors: a login / per-IP counters / **a TokenBudget with `period: Day`** (D-014), plus a rate limit at Envoy and at most 4 questions at once per pod.
  - What the visitor controls: the request body / **only the question** (500 characters at most); model, answer cap and system prompt are set on the server.
- Decision: with `PLAYGROUND_KEY` (from the Secret `agent-budget-playground`) the proxy serves `/playground/` (page), `POST /playground/ask` and `GET /playground/budget`. `hack/playground-setup.sh` (`make playground`) makes the key once (never printed) and applies `TokenBudget default/playground` with `period: Day`. Envoy routes `/playground` with no login, a 2 min timeout and 10 requests per second per Envoy pod. The page sets text only with `textContent` and a strict Content-Security-Policy (only its own script and style); a test fails if `app.js` uses `innerHTML`. Questions, answers and visitor addresses are never logged or stored. An answer with no text and `finish_reason: length` gets a note: the reasoning used the whole cap (IDEA-9). `hack/check-playground.sh` proves it on kind in `make e2e`.
- Why: going through the proxy's own handler means the demo shows the real enforcement, not a copy of it; a daily budget caps the cost on our AWS credit to a known number of tokens per day and refills by itself. Trade-offs we accept: one visitor can use up the whole day's budget for everyone (the rate limit is per Envoy pod, not per visitor; per-visitor limits need the client's real address, not checked yet); `PLAYGROUND_KEY` is read at start, so a new key needs a proxy restart (the script does it); the page is English only.
- Status: accepted

## D-014: Budget periods — a TokenBudget can refill every day or every month (2026-12-27)
- Context: a budget never refills. The Playground (a public demo with a shared daily budget) needs one that does, and real teams think in monthly budgets.
- Options considered:
  - How to reset: a job that zeroes the counters at midnight (needs a leader, races with running requests, a missed run means no reset) / a sliding window over the last 24 h (fairer, but sums many buckets on every request) / **the period in the counter's name** (a new name starts at 0; nothing to run).
  - Calendar: **UTC days and months** (like a bill), not the server's local time.
  - Where it is set: per agent / **per TokenBudget (team)**; the agents' own limits follow it.
- Decision: an optional `spec.period: Day | Month` on TokenBudget (empty = never refills, as before). The Meter adds the period to the counter names (`…@2026-12-27`, `…@2026-12`). A reservation remembers its names, so Settle and Sweep charge the period it was reserved in. In Valkey, `reserve` sets an expiry on the period's keys (end of the period + 1 day). `status` and `/budgets` show the current period's numbers and `resetsAt`. `period` works in the agents file (`AGENTS_FILE`) too: both reach the meter as the same team config.
- Why: no background job and no extra call on the hot path; replicas agree on the period without talking to each other. Trade-offs we accept: the proxies' clocks decide the period, so replicas a few milliseconds apart can disagree right at midnight; changing `period` on an existing budget starts from 0; the in-memory store keeps one small entry per old period until restart; Valkey Cluster is still not supported (D-011).
- Status: accepted

## D-013: M6 on AWS — one t3.small with k3s, Bedrock gpt-oss-20b behind a locked API key (2026-12-26)
- Context: D-012 planned AKS on Azure for Students; AWS credit came instead ($100 on the Free plan, no card charge, the account closes on 2027-06-25). M6 needs a public cluster, HTTPS, a login and a real model on that credit.
- Options considered:
  - Cluster: EKS (about $73/month for the control plane alone) / **k3s on one EC2 t3.small** (2 vCPU, 2 GB, Free-plan eligible).
  - Load balancer: an AWS load balancer (paid per hour) / **k3s ServiceLB** (Envoy on the machine's own ports 80/443).
  - Hostname: a bought domain / **sslip.io** (the name resolves to the Elastic IP written in it; no sign-up).
  - Model: Bedrock models sold through AWS Marketplace (not paid by the credit) / **OpenAI gpt-oss-20b** (in ap-south-1, OpenAI-compatible).
  - Provider key: short-term API key (12 h at most) / IAM role + SigV4 signing in the proxy (IDEA-6) / **a 30-day long-term key locked down with IAM**.
- Decision: `config/aws` builds on `config/cloud`: sslip.io hostname, no fakellm, no Jaeger, `UPSTREAM_URL=https://bedrock-mantle.ap-south-1.api.aws` (host only: the proxy appends the agent's `/v1/…`). k3s runs with `disable: [traefik, gateway-api-crd]` and a 2 GB swap file. The key's IAM user has one inline policy: `bedrock-mantle:CallWithBearerToken`; `bedrock-mantle:CreateInference` only when `bedrock-mantle:Model` is `openai.gpt-oss-20b`; deny `aws-marketplace:*`. `hack/aws-switch.sh` turns Grafana and Prometheus off and on over SSH. `hack/check-public.sh` (9 checks) and `hack/check-rollout.sh` (35 calls during a rolling restart, all answered by the proxy) prove it from the internet.
- Why, and what we found:
  - The cheapest setup that is still real Kubernetes, with the same manifests as kind. k3s v1.37 bundles Gateway API CRDs v1.7.0, while Envoy Gateway v1.10 is tested with v1.6.1, so k3s's chart is disabled and its CRDs were deleted by hand (k3s leaves them behind).
  - 2 GB is tight. k3s-server alone used 570–890 MB. With Grafana, Prometheus and Jaeger the machine swap-thrashed (vmstat: steal 0, I/O wait up to 92 %), CoreDNS timed out, and the proxies crash-looped because they exit when Valkey cannot be reached at start (D-011). Jaeger is removed; the dashboards can be switched off. After a reboot everything fits, with about 540 MB free and 700 MB in swap: little headroom.
  - The console's long-term key works only on the Mantle endpoint (bedrock-runtime answered "Operation not allowed"). The default policy `AmazonBedrockLimitedAccess` allows every model and Marketplace subscriptions, so it was replaced. Tested: gpt-oss-120b gets `access_denied`. Mantle accepts `max_completion_tokens`, returns `usage`, and ends a stream with `include_usage` with a `choices: []` chunk carrying it (D-006).
  - Real-model findings: Bedrock adds a hidden system prompt (74 prompt tokens for a 6-word question), so the bytes ÷ 4 estimate is low and a 1,500-token budget ended at 1,560 — the D-010 trade-off, now measured (IDEA-8). gpt-oss's reasoning tokens count as output; with a 300-token cap one call spent everything on reasoning and returned no answer (IDEA-9).
  - Trade-offs we accept: a long-lived key in a Secret (30 days, rotated by hand); SSH open to one home IP that changes often (IDEA-7); one machine, no high availability; the rollout check makes about one call per second, so a gap shorter than that could go unseen.
- Status: accepted

## D-012: M6 front door — Gateway API with Envoy Gateway, cert-manager, oauth2-proxy with GitHub login (2026-12-25)
- Context: M6 puts the proxy on the internet. Agents need HTTPS; `/budgets`, `/metrics` and Grafana need a login (open since D-007 and D-009); a flood of requests must not reach the proxy and Valkey. Everything must be free, and testable on kind first.
- Options considered:
  - Entry point: Ingress with ingress-nginx / **Gateway API with Envoy Gateway**. ingress-nginx was retired in March 2026: no more releases or security fixes (https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/). Gateway API is the Kubernetes successor to Ingress; Envoy Gateway v1.10 implements it and is a CNCF project.
  - Certificates: by hand / **cert-manager** (renews by itself; reads the Gateway's listeners, so no separate Certificate object). On kind: a self-signed certificate / **a small CA made by cert-manager** (a self-signed server certificate is not a CA, so clients cannot be told to trust it properly).
  - Login: Grafana's own users only / basic auth in Envoy (one shared password) / **oauth2-proxy with GitHub** (people log in with their GitHub account; only the listed GitHub users pass; free).
  - Which paths need the login: everything / **all but `/v1/…`** (agents already prove who they are with their virtual key, D-007, and cannot do a browser login).
  - Hostname: a bought domain / **one hostname with paths** (`/v1`, `/budgets`, `/metrics`, `/grafana/`) — works with a free cloud DNS name; the Go code does not change.
  - Rate limit: none / global (needs Redis) / **local in each Envoy pod**: 20 requests per second on `/v1`.
- Decision: `config/edge` adds a Gateway (http → 301 to https; https with the certificate in `agent-budget-tls`), three HTTPRoutes, an oauth2-proxy (v7.15.6, `--provider=github`, `--github-user` from the ConfigMap `oauth2-proxy-users`, client ID/secret and cookie secret from the Secret `oauth2-proxy`) and a `BackendTrafficPolicy` rate limit. Grafana is served under `/grafana/`. `/v1` gets `timeouts.request: 10m`: Envoy cuts a request after **15 s** by default (https://gateway.envoyproxy.io/docs/tasks/traffic/http-timeouts/), which would break long LLM calls; 10 min stays below `RESERVATION_TTL`. Jaeger and Prometheus are not exposed. `make demo-edge` installs Envoy Gateway v1.10.1 and cert-manager v1.21.4 with Helm; `hack/check-edge.sh` proves it in `make e2e`. `config/cloud` changes it for AKS: Let's Encrypt with HTTP-01 on the Gateway, an Azure DNS label on Envoy's LoadBalancer, the image from ghcr.io pinned by commit, no fakellm.
- Why: a retired controller gets no security fixes, which matters most for the one component facing the internet. Leaving `/v1` without the GitHub login keeps agents working with any OpenAI SDK. `check-edge.sh` was run against broken versions: without the timeout a 20 s call got `504`; without the policy no request got `429`. Trade-offs we accept: Grafana asks for two logins (GitHub, then its `admin` password); the rate limit is per Envoy pod and per route, not per agent or per client; on kind the GitHub login cannot be finished (placeholder OAuth app) — only the redirect to GitHub is tested; Helm becomes a dev requirement; oauth2-proxy has one replica.
- Status: accepted; `config/cloud` (AKS) was not deployed: M6 runs on AWS with `config/aws`, see D-013

## D-011: M5 shared counters — Valkey, one call per request, leader writes status (2026-12-23)
- Context: counters lived in each proxy's memory: lost on restart, and two replicas would each count separately, so D-008 pinned one replica. The hard limit (D-010) must hold across replicas too.
- Options considered:
  - Store: Redis / Postgres / **Valkey**. Redis 8 is tri-licensed RSALv2/SSPLv1/AGPLv3 (https://redis.io/legal/licenses/); Valkey is BSD-3 under the Linux Foundation (https://github.com/valkey-io/valkey); Postgres can do it with row locks, but we need counters, not queries.
  - Hot path: local counts synced now and then (fast, but replicas overshoot by the sync window) / **one Valkey call per request** (exact).
  - Atomic check-and-reserve: WATCH/MULTI (retries under contention) / **Lua scripts** (Valkey runs a script without interruption).
  - Go client: go-redis / **valkey-go** (Apache-2.0).
  - Reservations of a crashed proxy: held forever / **expire after `RESERVATION_TTL` and are charged in full**.
  - Who writes TokenBudget status: every replica / **only the leader** (a Kubernetes Lease).
  - `/readyz` checks Valkey: yes / **no** (Valkey is shared: one outage would take every replica out of the Service; requests get a clear `503` instead).
- Decision: counters sit behind `meter.Store`, in memory (default) or in Valkey (`BUDGET_STORE=valkey`). Reserve, Settle, Charge and Sweep are Lua scripts. Every reservation is a hold with an expiry in a sorted set; Settle and Sweep both remove it with `ZREM`, and only the one that removed it charges it. Every replica sweeps every 30 s. Every Valkey call has a 2 s deadline (valkey-go retries reads until the context ends). A store error gives `503 budget_unavailable` (fail closed); an unreachable Valkey at start stops the proxy. Every replica applies the TokenBudgets (the controller runs without leader election); only the holder of the Lease `agent-budget-proxy` writes status. On Kubernetes: a one-pod Valkey StatefulSet (own volume, AOF `appendfsync everysec`, `maxmemory-policy noeviction`, password from a Secret) and two proxy replicas with RollingUpdate; Prometheus scrapes every replica through a headless Service. `hack/prove-m5.sh` proves it on kind.
- Why: a budget is only worth something if two replicas cannot overshoot it together, so exactness wins over saving one round trip. A script makes check-and-reserve one step: the non-atomic version granted 400 tokens of a 100-token budget in `TestReserveIsOneStep`. `noeviction` because an evicted counter would reset a budget (fail open). Trade-offs we accept: Valkey is a single point of failure: while it is down every request gets `503` (no replica or Sentinel yet); AOF `everysec` can lose about 1 s of counts in a crash; the sweep script reads keys it cannot name in advance, so Valkey Cluster is not supported; a call longer than `RESERVATION_TTL` (default 15 min) is charged in full; the Valkey password is visible in its process arguments to anyone who can exec into that pod; at start a proxy restarts until Valkey is ready; a replica that loses the Lease restarts; Prometheus counters are still per pod since it started (they explain, Valkey enforces). The CLAUDE.md hot-path rule is changed to match.
- Status: accepted

## D-010: Hard limit — reserve before the call, settle after, shorten the answer to fit (2026-12-19)
- Context: the soft limit (D-005) checked "is anything left?" before a call and counted after it. Parallel requests all passed before any was counted, so a budget could be overshot by (requests in flight × tokens per request); the demo ended at 66 of 50.
- Options considered:
  - When less is left than the agent asks for: refuse the call / **shorten the answer to what is left** (lower `max_completion_tokens`).
  - Request without its own cap: refuse / reserve a fixed default and write it into the request. → **default `DEFAULT_MAX_TOKENS` = 4096**, shortened like any cap.
  - Usage never arrives (stream breaks, agent hangs up, unreadable body): charge 0 / **charge the whole reservation**.
  - Prompt size: real tokenizer (new dependency, per model) / **estimate: text bytes ÷ 4**.
- Decision: `Meter.Reserve(agent, input, maxOutput)` checks the agent's own budget and its team's, counting other calls' reservations, and reserves `input + min(maxOutput, left − input)` on both under one lock; it fails when nothing is left or the prompt alone does not fit, and the message names the budget that ran out. The proxy writes the granted cap into the request (`max_completion_tokens` for chat, `max_tokens` for completions, or every cap field the agent sent; divided by `n` / `best_of`, at most 128). `Settle` runs in a `defer` and charges the real usage, 0 when the provider answered with an error or was unreachable, or the whole reservation when the usage is unknown. `/budgets` shows `reserved`; `Allow` is removed.
- Why: `used + reserved ≤ limit` now holds at every moment, proven by tests with a watcher goroutine and 100 parallel workers. Shortening instead of refusing lets an agent use its last tokens (the answer ends with `finish_reason: "length"`). Fail closed for unknown usage follows CLAUDE.md. The OpenAI spec says `max_completion_tokens` includes reasoning tokens, and that chat `max_tokens` is deprecated and does not work with o-series models (https://github.com/openai/openai-openapi), so we add `max_completion_tokens` when the agent sent no cap; Ollama reads both, a positive `max_completion_tokens` first (https://docs.ollama.com/api/openai-compatibility). Trade-offs we accept: the prompt is an estimate, so a prompt bigger than estimated can still overshoot by the difference; near the end of a budget, one request without its own cap holds everything left until it finishes, so parallel calls get `429` meanwhile; an agent's call shorter than it asked for may surprise it; images count as their base64 text (blocked early); `/v1/responses` is not counted or capped yet (IDEA-5). LiteLLM also reserves per request (since v1.84.0) — reservation is correctness, not our differentiator; ours is reserving on agent and team at once. In-memory only: shared reservations are M5.
- Status: accepted; "in-memory only" superseded by D-011 (reservations live in Valkey)

## D-009: M4 observability — OpenTelemetry GenAI metrics on /metrics, traces over OTLP, Grafana for metrics only (2026-12-18)
- Context: M4 must show who spent what (per team and per agent) and what happened to a single LLM call, without weakening enforcement or leaking prompts and keys.
- Options considered:
  - Metric names: our own (`agentbudget_tokens_total`) / the OpenTelemetry GenAI semantic conventions. → **conventions**, plus `agentbudget.*` only for what they lack (team, blocked requests).
  - Metrics library: Prometheus client only / OpenTelemetry SDK with its Prometheus exporter. → **OTel SDK + exporter** (one API for metrics and traces).
  - How metrics leave the proxy: Prometheus pulls `GET /metrics` / proxy pushes OTLP metrics. → **pull**: no collector needed, nothing to lose when Prometheus is down.
  - Traces: always on / only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set. → **only when set** (no-op tracer otherwise).
  - Viewing traces: Grafana's Jaeger data source / Jaeger's own UI. → **Jaeger UI**: Jaeger 2.21 removed the v1 HTTP API that Grafana 13's Jaeger plugin calls (https://github.com/jaegertracing/jaeger/pull/9260); pinning an older Jaeger only for that was not worth it.
- Decision: the proxy counts input and output tokens per agent and team (`gen_ai.client.inference.usage.*_tokens`) and budget blocks (`agentbudget.requests.blocked`) and serves them at `GET /metrics`. Each allowed LLM call gets one CLIENT span that ends after the whole answer (stream included) reached the agent, with agent, team, model, tokens and `error.type`. Spans are batched and sent over OTLP/HTTP in the background; the service name is `agent-budget-proxy`. `config/observability` adds Prometheus, Jaeger and a provisioned Grafana dashboard on kind (`make demo-observe`).
- Why: standard names work with any OTel tool and match where the ecosystem is going; batching keeps tracing off the hot path, so a dead collector never slows or fails a request. Labels come only from our config (agent, team) or a fixed list (`operation`), never from raw request data, to keep cardinality bounded. Trade-offs we accept: the GenAI conventions are still "Development" and may rename things (names live in one file); counters reset with the proxy, like the budgets (M5); spans can be dropped when the queue is full — so telemetry stays explanation only (D-001); `/metrics` has no login (M6); the observability stack is demo-grade (in-memory storage, Grafana default admin login).
- Status: accepted; "Grafana default admin login" changed 2026-12-25: no anonymous access, admin password from the Secret `grafana-admin`

## D-008: M3 budgets in Kubernetes — TokenBudget CRD, controller inside the proxy (2026-12-17)
- Context: M2 read budgets from a JSON file and needed a restart to change them. M3 must make a budget a Kubernetes object, so that editing the YAML changes the live limit.
- Options considered:
  - Where the controller runs: a separate manager pod that pushes limits to the proxy over HTTP / inside the proxy process, sharing memory. → **inside the proxy**.
  - What one object holds: one object per agent / one `TokenBudget` per team that lists its agents. → **one per team**.
  - How to reconcile: one reconcile per object / one reconcile that rebuilds the whole config from all objects. → **whole config, one key**.
  - Two objects claim the same agent name or key: merge / reject the newer one. → **reject, all-or-nothing**.
- Decision: a namespaced `TokenBudget` CRD (`budget.agentbudget.dev/v1alpha1`, short name `tb`) holds a team limit and its agents (name, required owner, optional own limit, `keySHA256`). With `BUDGET_SOURCE=kubernetes` the proxy runs a controller-runtime manager. Every change to any TokenBudget rebuilds the whole config with `BuildPlan` and swaps it in atomically; usage counters are kept when limits change. Team and agent IDs are `namespace/name`. A TokenBudget that conflicts with another is not applied at all (its agents get 401) and gets `Ready=False, reason Conflict`; the winner is the one already enforced, then the older one, then name order. Usage is written back to `status` every 15 s. `/readyz` returns 503 until the first config is loaded. Deployed with 1 replica and the `Recreate` strategy.
- Why: one process means no network hop and no second copy of the config to keep in sync — the hot path stays a map lookup. A full rebuild is simple, idempotent and makes cross-object conflicts easy to detect; it is cheap: one loop over objects in memory. All-or-nothing plus "enforced wins" means a bad new object can never break a working budget. Trade-offs we accept: the controller and the proxy scale together; counters still reset on restart (M5); two replicas would each count separately and both write status, so we pin 1 replica until M5; the API group `agentbudget.dev` is a placeholder domain we do not own.
- Status: accepted; "1 replica, Recreate" and "counters reset on restart" superseded by D-011

## D-007: M2 identity — a virtual key per agent, agents file with key hashes (2026-11-20)
- Context: with M1's `X-Budget-Team` header any agent could claim any team. M2 must know *which agent* calls, its team and its owner, and enforce per-agent budgets.
- Options considered: trusted header (`X-Agent-Id`) / virtual key per agent / Kubernetes service account token.
- Decision: **virtual key per agent**. Agents send `Authorization: Bearer ab-…`; the proxy looks up `sha256(key)` in a JSON agents file (`AGENTS_FILE`) that lists teams (with budgets) and agents (team, required owner, optional own budget, `key_sha256`). Unknown key → `401 invalid_api_key`. The proxy replaces the virtual key with `UPSTREAM_API_KEY` before forwarding. A request is blocked (`429`) when the agent's own budget or its team's budget is used up. `X-Budget-Team` and `BUDGETS` are removed. Without `AGENTS_FILE` the proxy stays in watch-only mode.
- Why: identity comes from a secret the agent holds, so it cannot be faked; the provider key never leaves the proxy; works with any OpenAI SDK (it is just an API key) and needs no cluster. Only hashes are stored, so the file is safe to commit or put in a ConfigMap; SHA-256 (not bcrypt) is enough because keys are 128+ random bits. Trade-offs we accept: changing the file needs a restart (IDEA-3); key rotation is manual; virtual keys are a feature LLM gateways also have — our difference is per-agent ownership and budgets, and later budgets as Kubernetes resources (M3) and service-account identity (IDEA-4). `GET /budgets` has no authentication (shows names and numbers only).
- Status: accepted

## D-006: Count streaming responses by turning on include_usage (2026-11-19)
- Context: with M1 enforcement, `"stream": true` requests were not counted, so a team could bypass its budget by streaming.
- Options considered: block streaming when budgets are on / estimate tokens from the streamed text / ask the provider for usage with `stream_options.include_usage` and read the final chunk.
- Decision: the proxy sets `stream_options.include_usage = true` on streamed requests and wraps the SSE response in a reader that passes bytes through immediately and records the usage chunk at the end. Every JSON-object request body is re-encoded so the provider sees exactly what the proxy inspected. Request bodies are capped at 32 MiB (`413`).
- Why: exact provider numbers, no added latency, agents keep streaming. Trade-offs we accept: the agent receives one extra chunk it did not ask for (empty `choices`, per the OpenAI spec: https://github.com/openai/openai-openapi); providers that reject `stream_options` will fail streamed requests; a stream that breaks before the usage chunk is not counted (logged as WARN); key order of the request JSON may change.
- Status: accepted; "a stream that breaks before the usage chunk is not counted" changed by D-010 (the reservation is charged)

## D-005: M1 budget enforcement — team header, in-memory soft limit, fail closed (2026-11-19)
- Context: M1 must block a team that has used its token budget, before M2 (real agent identity) and M5 (durable storage) exist.
- Options considered:
  - Team identity: `X-Budget-Team` header / API key per team / Kubernetes service account. → **header** (M2 decides the real one).
  - Limit type: soft (check before, count after) / hard (reserve `max_tokens` before, settle after). → **soft**.
  - Unknown team: fail open (allow) / fail closed (block). → **fail closed, `403 no_budget`**.
  - `BUDGETS` empty: refuse to start / watch-only. → **watch-only**, with a startup WARN.
  - Storage: Go map + `sync.Mutex` / `sync.Map` / atomics per team. → **map + mutex**.
- Decision: as marked above. Over budget → `429 budget_exceeded` in the OpenAI error shape.
- Why: smallest design that blocks real overspending and is easy to reason about. Trade-offs we accept: overshoot up to (in-flight requests × tokens per request); any agent can claim any team; counters reset on restart; streaming requests are not counted (IDEA-1). Mutex chosen over `sync.Map` because `Allow` must read the limit and the usage together, consistently.
- Status: accepted; team identity via `X-Budget-Team` superseded by D-007; soft limit superseded by D-010

## D-004: Pin `go 1.26` in go.mod and require golangci-lint ≥ 2.15 (2026-11-19)
- Context: the dev machine has Go 1.27.4; golangci-lint 2.10.1 panics on Go 1.27 standard-library export data.
- Options considered: downgrade Go / upgrade golangci-lint / skip lint.
- Decision: keep the `go 1.26.0` directive (works on any Go ≥ 1.26), upgrade golangci-lint to 2.15.0; CI pins the same version.
- Why: no feature from 1.27 is needed; upgrading the linter is cheap. Makefile accepts `GOLANGCI_LINT=path` for a non-default binary.
- Status: accepted; since 2026-12-25 CI and the Docker image build with the newest Go 1.27 patch (`1.27.x`, `golang:1.27-trixie`): govulncheck found 42 standard-library vulnerabilities in code we call with Go 1.26.0, all fixed in later patches. `go 1.26.0` stays as the minimum.

## D-003: College project scope — drop CNCF-style process (2026-11-19)
- Context: the project was first set up to CNCF standards (DCO sign-off, mandatory design proposals, community files).
- Options considered: keep CNCF process / college-project process.
- Decision: college project. Keep code quality (tests, lint, CI, docs); drop DCO sign-off, mandatory proposals, CONTRIBUTING / CODE_OF_CONDUCT / SECURITY.
- Why: the goal is learning and a working demo, not donation to a foundation; the process overhead does not pay off.
- Status: accepted

## D-002: Support the OpenAI-compatible response format first (2026-11-19)
- Context: each provider names token usage differently; M0 must pick one to parse.
- Options considered: OpenAI-compatible (`usage.prompt_tokens` / `usage.completion_tokens`) / Anthropic (`usage.input_tokens` / `usage.output_tokens`) / several at once.
- Decision: OpenAI-compatible only. Field names verified against the `CompletionUsage` schema in https://github.com/openai/openai-openapi.
- Why: many providers speak it, including free local ones like Ollama (https://docs.ollama.com/api/openai-compatibility), so it can be tested at zero cost. Other formats can be added later as adapters.
- Status: accepted

## D-001: Telemetry explains spend; it never enforces it (2026-11-13)
- Context: Traces (Jaeger) and metrics carry token counts, so they are tempting as the source of truth for budgets.
- Options considered: enforce from traces / enforce from our own counters on the request path.
- Decision: budgets are enforced only from counters updated on the request path; OpenTelemetry data is for explanation and dashboards.
- Why: traces are often sampled and arrive after the request; a budget must see every token before the next request.
- Status: accepted
