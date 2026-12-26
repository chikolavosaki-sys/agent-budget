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

## IDEA-6: Sign Bedrock calls with the machine's IAM role instead of a stored key
- Inspired by: AWS Signature Version 4 and EC2 instance roles — check the AWS docs before building.
- The idea in one line: no long-lived provider key at all — the proxy signs each request with short-lived credentials that AWS gives the machine.
- How it works there (plain words + analogy): like a hotel key card that the front desk re-codes every few hours, instead of a metal key that works until someone changes the lock.
- How it would work here: an upstream adapter that signs the outgoing request (SigV4) with credentials from the instance metadata service; the Secret `agent-budget-upstream` goes away.
- Impact / Effort / Learning (1–5 each): 3 / 3 / 4
- Already solved elsewhere?: yes — AWS SDKs and LLM gateways sign for Bedrock; signing needs care (body hash, clock).
- Concept learned: request signing, short-lived credentials
- Status: new — found in M6 (D-013: the long-term key is a trade-off)

## IDEA-7: Reach the AWS machine through Session Manager instead of SSH
- Inspired by: AWS Systems Manager Session Manager — check the AWS docs (and the Free plan) before building.
- The idea in one line: close port 22; open a shell or a port forward through AWS's own API.
- How it works there (plain words + analogy): instead of a door with a lock on the street, you call the building's reception, which lets you in after checking who you are.
- How it would work here: an IAM role for the machine, the SSM agent, `aws ssm start-session` for the kubectl tunnel. No more "my home IP changed" timeouts.
- Impact / Effort / Learning (1–5 each): 2 / 2 / 3
- Already solved elsewhere?: yes — this is AWS's own tool; integrate, do not build.
- Concept learned: zero open inbound ports, identity-based access
- Status: new — found in M6 (the SSH rule had to be updated three times in one day)

## IDEA-8: Learn each model's hidden prompt overhead
- Inspired by: real Bedrock usage in M6 — 74 prompt tokens for a 6-word question.
- The idea in one line: add to the bytes ÷ 4 estimate what the provider really counted on top, learned from past `prompt_tokens`.
- How it works there (plain words + analogy): a shop that always adds the same service charge — after a few bills you know to add it when you check your wallet.
- How it would work here: per model, keep the smallest seen difference between `usage.prompt_tokens` and our estimate (in the store); `Reserve` adds it. Closes most of the overshoot of D-010 (a 1,500 budget ended at 1,560).
- Impact / Effort / Learning (1–5 each): 3 / 2 / 3
- Already solved elsewhere?: partly — gateways use a real tokenizer per model; we avoid that dependency.
- Concept learned: online estimation, calibrating with feedback
- Status: new — found in M6 (D-013)

## IDEA-9: Reasoning models — refuse instead of shortening when little is left
- Inspired by: gpt-oss on Bedrock in M6 — with a 300-token cap one call spent everything on reasoning and returned no answer.
- The idea in one line: below a per-budget threshold, return `429` instead of shortening the answer, because a short cap on a reasoning model buys thinking but no answer.
- How it works there (plain words + analogy): a taxi with too little fuel to reach your street should say so at the start, not drop you halfway.
- How it would work here: an optional `minAnswerTokens` on the TokenBudget; `Reserve` fails when less than that would be granted. Maybe pass `reasoning_effort` through unchanged and document it.
- Impact / Effort / Learning (1–5 each): 3 / 2 / 2
- Already solved elsewhere?: no
- Concept learned: correct vs useful, API design for edge cases
- Status: new — found in M6 (D-013)

## IDEA-10: Wait for Valkey at start instead of exiting
- Inspired by: the crash loop in M6 — on an overloaded machine the DNS lookup for Valkey timed out and the proxy exited (D-011), then Kubernetes waited longer and longer before each restart.
- The idea in one line: retry the first Valkey connection with backoff for a while, staying not-ready, instead of exiting at once.
- How it works there (plain words + analogy): ringing a friend again after a minute instead of leaving the moment nobody opens the door.
- How it would work here: in `cmd/proxy`, retry the initial ping until a deadline; `/readyz` stays 503 meanwhile (requests still fail closed). Fewer CrashLoopBackOff delays after a slow start.
- Impact / Effort / Learning (1–5 each): 2 / 1 / 2
- Already solved elsewhere?: yes — a common start-up pattern; small change.
- Concept learned: backoff, readiness vs liveness
- Status: new — found in M6 (D-013)
