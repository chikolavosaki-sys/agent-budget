# Roadmap

## Next

- [ ] **Next step:** after the Azure for Students verification — create a small AKS cluster on the student credit (one or two small nodes), install Envoy Gateway and cert-manager, fill in every `change-me` in `config/cloud`, create the Secrets and a GitHub OAuth app, `kubectl apply -k config/cloud`, then prove HTTPS, the GitHub login and a real model end to end. Check first what happens to the cluster and the public IP when the credit runs out.
- [x] IDEA-2: reserve tokens before the call, settle after, so parallel requests cannot overshoot the budget (hard limit). *(done 2026-12-19 — answers shortened to what is left, `DEFAULT_MAX_TOKENS`, `reserved` in `/budgets`; see D-010)*
- [x] M5 — durable counters and two replicas. *(done 2026-12-23 — see the milestone below)*
- [ ] M6 — deploy: a free cloud Kubernetes cluster (GitHub Student Developer Pack), a domain with HTTPS, a login in front of `/budgets`, `/metrics` and the dashboards, a real model; check zero downtime during a rolling update there. *(on kind so far, 2026-12-25: hardening — least-privilege RBAC, Valkey NetworkPolicy, restricted Pod Security, Grafana login, request timeouts, govulncheck; image on ghcr.io; front door with Envoy Gateway, cert-manager, oauth2-proxy and a rate limit, `make demo-edge`, see D-012. Next: the cloud cluster.)*

## Milestones

Each milestone must work end to end, with tests, before the next one starts.

- [x] **M0 — Hello proxy.** Go module, Makefile (`build`, `test`, `lint`), golangci-lint config. A proxy forwards one LLM request and logs `input_tokens` / `output_tokens` from the response. Unit test with a fake provider. *(done 2026-11-19 — also ships `fakellm` for demos and GitHub Actions CI)*
- [x] **M1 — Count and block.** In-memory per-team counter; return HTTP 429 when over the limit. Concurrency test with `-race`. *(done 2026-11-19 — `X-Budget-Team` header, `BUDGETS` env, `GET /budgets`, 403 for teams without a budget; see D-005. Streaming counted too — IDEA-1, D-006)*
- [x] **M2 — Know the agent.** Identify agent + team per request (header, virtual key, or Kubernetes service account — decide and record in DECISIONS). Per-agent counters. *(done 2026-11-20 — virtual key per agent, `AGENTS_FILE` with key hashes and required owners, per-agent + per-team budgets, `proxy keygen`; see D-007)*
- [x] **M3 — Budgets in Kubernetes.** `TokenBudget` CRD (`v1alpha1`) + controller on kind. Changing the YAML changes the live limit. envtest coverage. *(done 2026-12-17 — controller inside the proxy, `make demo` on kind; see D-008)*
- [x] **M4 — See it.** OTel GenAI traces into Jaeger, metrics into Prometheus, one Grafana dashboard: spend by team and by agent. *(done 2026-12-18 — `GET /metrics`, one span per LLM call over OTLP, `make demo-observe` on kind; see D-009)*
- [x] **M5 — Survive restarts and scale out.** Durable counters (Redis or Postgres — decide and record in DECISIONS); correct behaviour with two proxy replicas and concurrent requests. *(done 2026-12-23 — Valkey with Lua scripts, reservations that expire, leader election for status, Valkey StatefulSet + 2 replicas on kind, `hack/prove-m5.sh`; see D-011)*
- [ ] **M6 — Deploy.** Running for real on the internet with free tools (GitHub Student Developer Pack): a cloud Kubernetes cluster, a domain with HTTPS, a login in front of `/budgets`, `/metrics` and the dashboards, a real model behind the proxy.
- [ ] **M7 — kagent integration.** Real kagent agents run through the proxy end to end; e2e test on kind.
- [ ] **M8+ — From research.** Top-scored ideas from `research/IDEAS.md` (for example: downgrade model instead of block, burn-rate alerts, "no budget, no deploy" policy).

## Project hygiene

- [x] Apache-2.0 `LICENSE`
- [x] `README.md` with a quick start
- [x] GitHub Actions: lint, test, build on every push and PR
- [ ] Demo video / screenshots for the college submission
