# Research log

Newest first. One entry per research session.

Format:

```
## <YYYY-MM-DD> — <project studied>
- Read: <links actually read>
- Core mechanism (plain words):
- Ideas added: IDEA-<n>, IDEA-<n>
- Spike proposed: <one line> (accepted / not yet / rejected)
```

## 2026-12-25 — The front door for M6: Envoy Gateway, cert-manager, oauth2-proxy
- Read: Envoy Gateway v1.10 docs (quickstart, TLS with cert-manager, local rate limit, HTTP timeouts — https://gateway.envoyproxy.io/docs/tasks/traffic/http-timeouts/); https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/; the cert-manager v1.21.4 Helm chart values (`helm show values`); oauth2-proxy source `providers/github.go` (user restriction); search-result summaries of https://cert-manager.io/docs/configuration/acme/http01/ and https://learn.microsoft.com/azure/aks/static-ip (pages not opened).
- Core mechanism (plain words): Gateway API splits "the entrance" (Gateway: ports, certificates) from "the routing rules" (HTTPRoute: path → Service); a controller (Envoy Gateway) turns them into a running Envoy. cert-manager watches Gateway listeners and fills their certificate Secret, proving the hostname to Let's Encrypt through a temporary route on port 80. oauth2-proxy sends a browser to GitHub and lets back only listed users. Envoy's defaults matter: 15 s request timeout, and a rate limit that counts per pod.
- Ideas added: none (all of it went into D-012 and `config/edge`, `config/cloud`).
- Spike proposed: none — built directly as part of M6.

## 2026-12-09 — Curvine (CNCF Sandbox)
- Read: https://github.com/CurvineIO/curvine (README); https://curvineio.github.io/
- Core mechanism (plain words): a POSIX file system (FUSE, S3 gateway, CSI) on top of object storage, with a memory/SSD/HDD cache and a Raft-replicated metadata master. Built for AI training data, model distribution and per-agent file workspaces.
- Ideas added: none. Evaluated as a store for IDEA-2 reservations and rejected: reservations need an atomic "check and add" on a few numbers plus expiry (TTL), on the hot path; Curvine offers file operations, not atomic counters, and each call would be a network round trip. In-memory mutex is enough for one proxy; M5 needs Redis or Postgres.
- Spike proposed: none (rejected — wrong kind of storage)

## 2026-12-09 — Budget reservation in LLM gateways (LiteLLM, ai-runtime-platform)
- Read: LiteLLM source via GitHub code search (`litellm/proxy/_types.py` field `disable_budget_reservation`, `litellm/proxy/auth/auth_utils.py`, `litellm/rust/crates/config/src/settings.rs`); https://github.com/BerriAI/litellm/issues/34732; https://github.com/BerriAI/litellm/pull/34742; https://dev.to/justrunme/reserve-before-you-run-a-budget-guard-for-llm-inference-on-kubernetes-52fm; https://dev.to/robat_das_3c6e956212f6408/llm-api-spending-limits-why-20-agents-under-budget-still-blow-the-cap-with-python-fix-121i
- Core mechanism (plain words): check-then-count lets N parallel requests all pass the same check. The fix is to reserve the worst-case cost atomically at admission and settle to the real cost afterwards. LiteLLM does this by default (since v1.84.0) for key budgets; its session budgets still race. The hard part is leaks: a reservation that is never settled blocks good requests, so every exit path must settle, and shared stores need a TTL.
- Ideas added: none new; IDEA-2 updated with prior art (reservation is not a differentiator by itself).
- Spike proposed: in-memory Reserve/Settle in `internal/meter` after M3 (not yet)

## 2026-11-19 — OpenAI chat completions API (+ Ollama compatibility)
- Read: https://github.com/openai/openai-openapi (`CompletionUsage`, `CreateChatCompletionStreamResponse`, `stream_options.include_usage`); https://docs.ollama.com/api/openai-compatibility
- Core mechanism (plain words): a normal answer carries `usage.prompt_tokens` / `usage.completion_tokens`. A streamed answer carries usage only if the request sets `stream_options.include_usage`; then every chunk has `"usage": null` except one extra chunk with empty `choices` just before `[DONE]`. If the stream is interrupted, that chunk may never arrive. Ollama serves the same API on port 11434 and lists `include_usage` as supported.
- Ideas added: IDEA-1 (done, D-006), IDEA-2 (token reservation for hard limits)
- Spike proposed: none — IDEA-1 was built directly.
