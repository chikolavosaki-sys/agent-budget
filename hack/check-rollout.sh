#!/usr/bin/env bash
# Proves a rolling update of the proxy drops no request: while
# `kubectl rollout restart` replaces every proxy pod, an agent keeps calling
# /v1/chat/completions through the front door. Its budget is 1 token, so every
# answer is the proxy's own 429 (key lookup + one Valkey call) and no call
# reaches the provider (free with a real model). Any other answer, or none, is
# a dropped request. Calls stay under the 20/s rate limit, so Envoy adds no 429.
# Needs `make build` first. Example, for config/aws:
#   HOST=13-126-187-196.sslip.io \
#   KUBECTL="bin/kubectl --kubeconfig $HOME/.kube/agent-budget-aws.yaml" hack/check-rollout.sh
# On kind (make e2e), KIND=1 reaches Envoy through a port-forward, like
# check-edge.sh, and trusts only the kind CA.
set -uo pipefail
KUBECTL=${KUBECTL:-kubectl}
NS=${NS:-agent-budget}
log=$(mktemp)
pf=; ca=
trap '[ -n "$pf" ] && kill "$pf" 2>/dev/null; rm -f "$log" "$ca"; $KUBECTL -n default delete tokenbudget rollout-check --ignore-not-found >/dev/null' EXIT
if [ "${KIND:-0}" = 1 ]; then
  HOST=${HOST:-agent-budget.test}
  PORT=18444
  svc=$($KUBECTL -n envoy-gateway-system get svc \
    -l "gateway.envoyproxy.io/owning-gateway-name=agent-budget,gateway.envoyproxy.io/owning-gateway-namespace=$NS" \
    -o jsonpath='{.items[0].metadata.name}')
  [ -n "$svc" ] || { echo "FAIL no Envoy Service for Gateway $NS/agent-budget"; exit 1; }
  $KUBECTL -n envoy-gateway-system port-forward "svc/$svc" "$PORT:443" >/dev/null 2>&1 & pf=$!
  ca=$(mktemp)
  $KUBECTL -n "$NS" get secret agent-budget-tls -o jsonpath='{.data.ca\.crt}' | base64 -d > "$ca"
  tls=(--resolve "$HOST:$PORT:127.0.0.1" --cacert "$ca")
else
  HOST=${HOST:?set HOST to the public hostname}
  PORT=443
  tls=(); [ "${INSECURE:-0}" = 1 ] && tls=(-k)
fi

read -r KEY HASH < <(bin/proxy keygen | awk '/^key:/{k=$2} /^key_sha256:/{h=$2} END{print k, h}')
[ -n "$HASH" ] || { echo "FAIL bin/proxy keygen gave no key (run make build first)"; exit 1; }
printf '%s\n' 'apiVersion: budget.agentbudget.dev/v1alpha1' 'kind: TokenBudget' \
  'metadata: {name: rollout-check, namespace: default}' 'spec:' '  limit: 1' \
  "  agents: [{name: rollout-bot, owner: rollout-check, keySHA256: $HASH}]" | $KUBECTL apply -f - >/dev/null || exit 1

call() { curl -s -m 10 "${tls[@]}" -o /dev/null -w '%{http_code}\n' "https://$HOST:$PORT/v1/chat/completions" \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"any","messages":[{"role":"user","content":"hello"}]}'; }
for _ in $(seq 30); do [ "$(call)" = 429 ] && break; sleep 1; done # until the budget is loaded

( while :; do call >>"$log"; sleep 0.2; done ) & caller=$!
$KUBECTL -n "$NS" rollout restart deployment/agent-budget-proxy >/dev/null
$KUBECTL -n "$NS" rollout status deployment/agent-budget-proxy --timeout=5m
sleep 10
kill "$caller"; wait "$caller" 2>/dev/null

summary=$(sort "$log" | uniq -c | tr '\n' ' ')
total=$(wc -l <"$log")
bad=$(grep -cv '^429$' "$log")
if [ "$bad" = 0 ]; then echo "ok   $total calls during the rollout, all 429 from the proxy ($summary)"
else echo "FAIL $bad of $total calls were not answered by the proxy ($summary)"; exit 1; fi
