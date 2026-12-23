# Ideas backlog

Ideas from the cloud-native ecosystem that could become features. Added by `/research`. Best ideas move into `ROADMAP.md`.

## Idea format

```
## IDEA-<number>: <short name>
- Inspired by: <project + link>
- The idea in one line:
- How it works there (plain words + analogy):
- How it would work here:
- Impact / Effort / Learning (1–5 each): x / x / x
- Already solved elsewhere?: no | yes — <where; integrate instead?>
- Concept learned: <e.g. token bucket, reconciliation loop, consistent hashing>
- Status: new | spike | building | done | rejected (<reason>)
```

Scoring guide: **Impact** = how much it closes our gap (per-agent attribution, request-time enforcement, budgets as Kubernetes resources, agent ownership). **Effort** = 5 means hardest. **Learning** = how much system design / distributed systems it teaches.

## Research candidates (not yet studied)

Verify each one's current status before relying on it. Remove an entry once it has a log entry in `RESEARCH_LOG.md`.

- **kagent** — how agents, sessions and model calls flow; where a budget hook fits.
- **Kubernetes ResourceQuota / LimitRange** — Kubernetes already budgets CPU and memory per namespace; reuse that API design for tokens.
- **OpenCost** — cost allocation by namespace and label; allocate token cost the same way.
- **OpenTelemetry Collector + GenAI semantic conventions** — receivers → processors → exporters; a processor that turns tokens into cost.
- **Jaeger** — show per-agent token cost along a trace.
- **Prometheus** — counters, recording rules, burn-rate alerts (borrowed from SRE error budgets).
- **Envoy and Envoy AI Gateway** — token-based rate limiting at the proxy; learn the design, integrate rather than duplicate.
- **KEDA** — scale agents down as a budget runs out.
- **OPA / Kyverno** — policy as code: no agent runs without an owner and a budget.
- **Dapr** — state store and pub/sub building blocks for counters and budget events.
- **Cilium / eBPF** — wild idea: observe LLM traffic at the kernel level.
- **FinOps Foundation FOCUS spec / Tokenomics Foundation** — standard formats for AI cost data; make our exports compatible.

## Ideas

## IDEA-1: Count tokens in streaming answers
- Inspired by: M0 limitation; OpenAI-compatible APIs can send usage in the last stream chunk when `stream_options.include_usage` is set (Ollama lists it as supported: https://docs.ollama.com/api/openai-compatibility)
- The idea in one line: read the SSE stream as it flows, find the final chunk that carries `usage`, and count it — without delaying the stream.
- How it works there (plain words + analogy): the provider sends the answer word by word and, at the very end, a "bill" chunk with the token totals — like a waiter bringing the bill after the last dish.
- How it would work here: wrap the response body in a reader that copies bytes to the agent immediately and scans each `data:` line for `usage`; optionally add `include_usage` to the request if the agent did not.
- Impact / Effort / Learning (1–5 each): 5 / 3 / 4
- Already solved elsewhere?: yes — LLM gateways do this; we need it for our own counters anyway.
- Concept learned: streaming parsers, io.Reader wrapping, backpressure
- Status: done (2026-11-19, D-006) — `internal/proxy/stream.go`

## IDEA-2: Hard limits with token reservation
- Inspired by: M1 soft-limit overshoot (D-005); the same "authorize then capture" pattern card payments use. Raised again 2026-12-09: parallel retries all pass the check before any of them is counted.
- The idea in one line: before forwarding, reserve the request's worst case (`max_tokens` + estimated prompt tokens); after the answer, replace the reservation with the real count.
- How it works there (plain words + analogy): a hotel blocks ₹5000 on your card at check-in, then charges the real bill at check-out and releases the rest.
- How it would work here: `Allow` becomes `Reserve(agent, n)` that fails if `used + reserved + n > limit` for the agent **and** its team (both checked and reserved under one lock); `Record` becomes `Settle(reservation, actual)`, always called (defer), also on errors and broken streams. Open rules: what to reserve when `max_tokens` is missing (default per budget, or the proxy sets `max_tokens`); what to charge when a stream breaks before its usage chunk (the reservation — fail closed); show `reserved` in `/budgets` and TokenBudget status. In M5 the same must work in shared storage (atomic script + TTL for reservations of crashed pods).
- Impact / Effort / Learning (1–5 each): 4 / 3 / 5
- Already solved elsewhere?: **yes, for per-key budgets** — LiteLLM proxy has done an "optimistic per-request budget reservation" by default since v1.84.0 (`general_settings.disable_budget_reservation`, default false; its own warning says leaked reservations can cause "phantom BudgetExceededError" responses). Its per-session budgets still have the race (issue https://github.com/BerriAI/litellm/issues/34732 open; fix PR #34742 closed unmerged). ai-runtime-platform v2.5.0 reserves per tenant/key on Kubernetes with Redis + TTL (https://dev.to/justrunme/reserve-before-you-run-a-budget-guard-for-llm-inference-on-kubernetes-52fm). So reservation itself is **not** our differentiator; we need it for correctness. What could be ours: reserving against agent and team at once, with reservations visible in TokenBudget status.
- Concept learned: check-then-act race, reservations, two-phase accounting, leak handling
- Status: done (2026-12-19, D-010) — `Reserve`/`Settle` in `internal/meter`, cap rewriting in `internal/proxy/request.go`. Missing `max_tokens` → `DEFAULT_MAX_TOKENS`, shortened to what is left (the proxy writes the cap). `reserved` is shown in `/budgets`; TokenBudget status still shows `used` only (reservations last seconds; status is written every 15 s). Shared storage for reservations: done in M5 (2026-12-23, D-011) — Lua scripts in Valkey, holds that expire after `RESERVATION_TTL` and are charged in full.

## IDEA-3: Reload the agents file without a restart
- Inspired by: D-007 trade-off; Kubernetes controllers react to changes instead of restarting.
- The idea in one line: watch `AGENTS_FILE`; on change, validate the new file and swap the registry and limits atomically, keeping the counters.
- How it works there (plain words + analogy): like a restaurant changing the menu board during service — customers already eating are not thrown out.
- How it would work here: re-read on SIGHUP or file change; build a new Registry; if valid, swap it behind an `atomic.Pointer`; the meter keeps `used` and takes new limits under its mutex. In M3 the CRD controller does the same from Kubernetes.
- Impact / Effort / Learning (1–5 each): 4 / 2 / 4
- Already solved elsewhere?: yes — common pattern (nginx reload, Kubernetes ConfigMap reload); we need it for our own state.
- Concept learned: atomic pointer swap, copy-on-write, graceful config reload
- Status: new — probably folded into M3

## IDEA-4: Identify agents by Kubernetes service account
- Inspired by: Kubernetes ServiceAccount tokens and the TokenReview API (verify docs before building).
- The idea in one line: an agent pod sends its projected service-account token; the proxy verifies it with Kubernetes and gets namespace + service account = agent identity, with no keys to hand out.
- How it works there (plain words + analogy): Kubernetes gives every pod an ID card it signs itself; anyone can ask Kubernetes "is this card real?".
- How it would work here: a second `Identifier` implementation next to virtual keys; cache verified tokens so the hot path makes no network call per request.
- Impact / Effort / Learning (1–5 each): 5 / 4 / 5
- Already solved elsewhere?: partly — service meshes use pod identity; not tied to token budgets.
- Concept learned: workload identity, JWT, caching on the hot path
- Status: new — candidate for M7 (kagent)

## IDEA-5: Count and cap the Responses API
- Inspired by: OpenAI's `/v1/responses` API (`max_output_tokens`; usage as `input_tokens` / `output_tokens`) — check https://github.com/openai/openai-openapi before building.
- The idea in one line: treat `/v1/responses` like chat: estimate `input`, reserve and rewrite `max_output_tokens`, read its usage names.
- How it works there (plain words + analogy): the same meal on a new menu card — the dishes have other names, the bill too.
- How it would work here: one more entry in `limitFields` and `inputEstimate`, and a second usage shape in `ParseUsage` (stream events too). Until then a strict option: refuse (fail closed) paths whose usage the proxy cannot read, unless a budget allows it.
- Impact / Effort / Learning (1–5 each): 4 / 2 / 2
- Already solved elsewhere?: yes — LLM gateways support it; we need it for our own counters.
- Concept learned: adapters, fail closed for unknown input
- Status: new — found while building IDEA-2 (today such calls are forwarded but not counted)
