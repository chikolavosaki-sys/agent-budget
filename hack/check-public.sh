#!/usr/bin/env bash
# Proves a live install of config/cloud (or config/aws) over the real internet:
#   - HTTPS works for $HOST (INSECURE=1 accepts a Let's Encrypt staging certificate)
#   - plain HTTP is redirected to HTTPS
#   - an agent reaches /v1 with its virtual key, and gets 401 without one
#   - a call longer than Envoy's default 15 s timeout is not cut off (only with
#     SLOW_CALL=1: needs the fake LLM; check-edge.sh proves it on kind)
#   - /budgets, /metrics and Grafana redirect to the GitHub login
#   - the API route is rate limited (429 from Envoy)
# Like check-edge.sh it makes its own TokenBudget with a fresh key (deleted at
# the end) and needs `make build` first. With a real model it makes about two
# calls of at most 16 output tokens. Example, for config/aws:
#   HOST=13-126-187-196.sslip.io MODEL=openai.gpt-oss-20b \
#   KUBECTL="bin/kubectl --kubeconfig $HOME/.kube/agent-budget-aws.yaml" hack/check-public.sh
set -uo pipefail # no -e: every check runs and reports, failures are counted
KUBECTL=${KUBECTL:-kubectl}
HOST=${HOST:?set HOST to the public hostname}
MODEL=${MODEL:-demo} # the fake LLM takes any name; a real provider needs a real one
fail=0
ok()  { echo "ok   $*"; }
bad() { echo "FAIL $*"; fail=1; }
tls=()
[ "${INSECURE:-0}" = 1 ] && tls=(-k)
c() { curl -sS -m 40 "${tls[@]}" "$@"; }
trap '$KUBECTL -n default delete tokenbudget public-check --ignore-not-found >/dev/null' EXIT

H="https://$HOST"
CHAT="{\"model\":\"$MODEL\",\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}],\"max_completion_tokens\":16}"
chat() { c -o /dev/null -w '%{http_code}' "$H/v1/chat/completions" -H 'Content-Type: application/json' -d "$CHAT" "$@"; }

# Our own agent and budget, applied by the controller within a few seconds.
read -r KEY HASH < <(bin/proxy keygen | awk '/^key:/{k=$2} /^key_sha256:/{h=$2} END{print k, h}')
[ -n "$HASH" ] || { echo "FAIL bin/proxy keygen gave no key (run make build first)"; exit 1; }
$KUBECTL apply -f - >/dev/null <<EOF
apiVersion: budget.agentbudget.dev/v1alpha1
kind: TokenBudget
metadata: {name: public-check, namespace: default}
spec:
  limit: 100000
  agents: [{name: public-bot, owner: public-check, keySHA256: $HASH}]
EOF
for _ in $(seq 30); do [ "$(chat -H "Authorization: Bearer $KEY")" = 200 ] && break; sleep 1; done

# 1. TLS: without INSECURE=1, curl only connects if a trusted CA signed the certificate for $HOST.
issuer=$(c -v -o /dev/null "$H/" 2>&1 | sed -n 's/^\*  issuer: //p')
if [ -n "$issuer" ]; then ok "HTTPS for $HOST works (issuer: $issuer)"
else bad "HTTPS handshake to $HOST failed (certificate?)"; fi

# 2. HTTP -> HTTPS
read -r code loc < <(c -o /dev/null -w '%{http_code} %{redirect_url}' "http://$HOST/v1/models")
if [ "$code" = 301 ] && [[ $loc == https://$HOST/* ]]; then ok "http redirects to https ($code)"
else bad "http: want 301 to https://$HOST/..., got $code $loc"; fi

# 3. Agents
got=$(chat -H "Authorization: Bearer $KEY")
[ "$got" = 200 ] && ok "agent with its key: 200" || bad "agent with its key: want 200, got $got"
got=$(chat)
[ "$got" = 401 ] && ok "no key: 401" || bad "no key: want 401, got $got"

# 4. A slow answer (20 s; Envoy's default would cut it at 15 s). Only the fake LLM reads X-Fake-Delay.
if [ "${SLOW_CALL:-0}" = 1 ]; then
  got=$(chat -H "Authorization: Bearer $KEY" -H 'X-Fake-Delay: 20s')
  [ "$got" = 200 ] && ok "a 20 s call is not cut off: 200" || bad "a 20 s call: want 200, got $got"
else
  echo "skip a 20 s call (set SLOW_CALL=1 when the fake LLM is installed)"
fi

# 5. Behind the GitHub login
for path in /budgets /metrics /grafana/; do
  read -r code loc < <(c -o /dev/null -w '%{http_code} %{redirect_url}' "$H$path")
  if [ "$code" = 302 ] && [[ $loc == https://github.com/login/oauth/authorize* ]]; then ok "$path needs the GitHub login (302)"
  else bad "$path: want 302 to github.com, got $code $loc"; fi
done

# 6. Rate limit: 120 requests at once on the API route (no key: cheap 401s)
codes=$(seq 120 | xargs -P 30 -I{} curl -s -m 20 "${tls[@]}" -o /dev/null -w '%{http_code}\n' "$H/v1/models" | sort | uniq -c | tr '\n' ' ')
if [[ $codes == *" 429"* ]]; then ok "API rate limit: some requests got 429 ($codes)"
else bad "API rate limit: no 429 among 120 requests ($codes)"; fi

exit $fail
