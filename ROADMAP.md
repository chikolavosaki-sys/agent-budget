# Roadmap

## Next

- [ ] **Next step:** M7 — run kagent on kind on the laptop and send its model calls through the proxy (locally, or to the AWS proxy's `/v1`, so the 2 GB machine carries nothing extra). Read IDEA-4 first.
- [x] **Playground** (D-014 daily budgets + D-015 page). *(live 2026-12-26 at https://13-126-187-196.sslip.io/playground/ — 20,000 tokens a day, `hack/check-playground.sh` 7/7 over the internet)*
- [ ] Playground follow-ups: test on a phone, add the link to the resume, count visitors (no IPs or questions stored), per-visitor limit so one person cannot use up the day.
- [ ] IDEA-10: wait for Valkey at start. On AWS every new proxy pod restarts once or twice with "connection refused" to Valkey before it works.
- [ ] Before 2027-01-25: replace the Bedrock API key (it expires after 30 days; same IAM user and policy, see D-013).
- [x] IDEA-2: reserve tokens before the call, settle after, so parallel requests cannot overshoot the budget (hard limit). *(done 2026-12-19 — answers shortened to what is left, `DEFAULT_MAX_TOKENS`, `reserved` in `/budgets`; see D-010)*
- [x] M5 — durable counters and two replicas. *(done 2026-12-23 — see the milestone below)*
- [x] M6 — deploy. *(done 2026-12-26 — see the milestone below)*

## Milestones

Each milestone must work end to end, with tests, before the next one starts.

- [x] **M0 — Hello proxy.** Go module, Makefile (`build`, `test`, `lint`), golangci-lint config. A proxy forwards one LLM request and logs `input_tokens` / `output_tokens` from the response. Unit test with a fake provider. *(done 2026-11-19 — also ships `fakellm` for demos and GitHub Actions CI)*
- [x] **M1 — Count and block.** In-memory per-team counter; return HTTP 429 when over the limit. Concurrency test with `-race`. *(done 2026-11-19 — `X-Budget-Team` header, `BUDGETS` env, `GET /budgets`, 403 for teams without a budget; see D-005. Streaming counted too — IDEA-1, D-006)*
- [x] **M2 — Know the agent.** Identify agent + team per request (header, virtual key, or Kubernetes service account — decide and record in DECISIONS). Per-agent counters. *(done 2026-11-20 — virtual key per agent, `AGENTS_FILE` with key hashes and required owners, per-agent + per-team budgets, `proxy keygen`; see D-007)*
- [x] **M3 — Budgets in Kubernetes.** `TokenBudget` CRD (`v1alpha1`) + controller on kind. Changing the YAML changes the live limit. envtest coverage. *(done 2026-12-17 — controller inside the proxy, `make demo` on kind; see D-008)*
- [x] **M4 — See it.** OTel GenAI traces into Jaeger, metrics into Prometheus, one Grafana dashboard: spend by team and by agent. *(done 2026-12-18 — `GET /metrics`, one span per LLM call over OTLP, `make demo-observe` on kind; see D-009)*
- [x] **M5 — Survive restarts and scale out.** Durable counters (Redis or Postgres — decide and record in DECISIONS); correct behaviour with two proxy replicas and concurrent requests. *(done 2026-12-23 — Valkey with Lua scripts, reservations that expire, leader election for status, Valkey StatefulSet + 2 replicas on kind, `hack/prove-m5.sh`; see D-011)*
- [x] **M6 — Deploy.** Running for real on the internet with free tools (GitHub Student Developer Pack): a cloud Kubernetes cluster, a domain with HTTPS, a login in front of `/budgets`, `/metrics` and the dashboards, a real model behind the proxy. *(done 2026-12-26 — hardening and the front door on kind first (D-012); then k3s on one AWS t3.small (`config/aws`), sslip.io with Let's Encrypt, GitHub login, Amazon Bedrock gpt-oss-20b with a key locked to that one model, zero downtime during a rolling update (`hack/check-rollout.sh`); see D-013)*
- [ ] **M7 — kagent integration.** Real kagent agents run through the proxy end to end; e2e test on kind.
- [ ] **M8+ — From research.** Top-scored ideas from `research/IDEAS.md` (for example: downgrade model instead of block, burn-rate alerts, "no budget, no deploy" policy).

## Project hygiene

- [x] Apache-2.0 `LICENSE`
- [x] `README.md` with a quick start
- [x] GitHub Actions: lint, test, build on every push and PR
- [ ] Demo video / screenshots for the college submission
