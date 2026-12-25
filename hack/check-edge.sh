#!/usr/bin/env bash
# Proves the front door of config/edge on kind:
#   - HTTPS with the certificate cert-manager made (curl checks it against its CA)
#   - plain HTTP is redirected to HTTPS
#   - an agent reaches /v1 with its virtual key, and gets 401 without one
#   - a call longer than Envoy's default 15 s timeout is not cut off
#   - /budgets, /metrics and Grafana redirect to the GitHub login
#   - the API route is rate limited (429 from Envoy)
# Run after `make demo-edge` and `make build`. It makes its own TokenBudget with
# a fresh key (deleted at the end), so used-up sample budgets do not matter.
# Talks to the Envoy Service through port-forward,
# with the hostname agent-budget.test pointed at 127.0.0.1 (curl --resolve).
set -uo pipefail # no -e: every check runs and reports, failures are counted
KUBECTL=${KUBECTL:-kubectl} # make e2e passes the kind context; by hand it is your current cluster
NS=${NS:-agent-budget}
HOST=${HOST:-agent-budget.test}
HTTP_PORT=18080
HTTPS_PORT=18443
fail=0
ok()  { echo "ok   $*"; }
bad() { echo "FAIL $*"; fail=1; }

svc=$($KUBECTL -n envoy-gateway-system get svc \
  -l "gateway.envoyproxy.io/owning-gateway-name=agent-budget,gateway.envoyproxy.io/owning-gateway-namespace=$NS" \
  -o jsonpath='{.items[0].metadata.name}')
[ -n "$svc" ] || { echo "FAIL no Envoy Service for Gateway $NS/agent-budget"; exit 1; }
$KUBECTL -n envoy-gateway-system port-forward "svc/$svc" "$HTTP_PORT:80" "$HTTPS_PORT:443" >/dev/null 2>&1 &
pf=$!
ca=$(mktemp)
trap 'kill $pf 2>/dev/null || true; rm -f "$ca"; $KUBECTL -n default delete tokenbudget edge-check --ignore-not-found >/dev/null' EXIT
# ca.crt: the CA that signed the Gateway's certificate (our kind CA).
$KUBECTL -n "$NS" get secret agent-budget-tls -o jsonpath='{.data.ca\.crt}' | base64 -d > "$ca"

# c <curl args...>: curl that resolves $HOST to the port-forward and trusts only that CA.
c() { curl -sS -m 40 --resolve "$HOST:$HTTP_PORT:127.0.0.1" --resolve "$HOST:$HTTPS_PORT:127.0.0.1" --cacert "$ca" "$@"; }
for _ in $(seq 40); do c -o /dev/null "https://$HOST:$HTTPS_PORT/v1/models" 2>/dev/null && break; sleep 0.5; done

H="https://$HOST:$HTTPS_PORT"
CHAT='{"model":"demo","messages":[{"role":"user","content":"hello"}]}'
chat() { c -o /dev/null -w '%{http_code}' "$H/v1/chat/completions" -H 'Content-Type: application/json' -d "$CHAT" "$@"; }

# Our own agent and budget, applied by the controller within a few seconds.
read -r KEY HASH < <(bin/proxy keygen | awk '/^key:/{k=$2} /^key_sha256:/{h=$2} END{print k, h}')
[ -n "$HASH" ] || { echo "FAIL bin/proxy keygen gave no key (run make build first)"; exit 1; }
$KUBECTL apply -f - >/dev/null <<EOF
apiVersion: budget.agentbudget.dev/v1alpha1
kind: TokenBudget
metadata: {name: edge-check, namespace: default}
spec:
  limit: 100000
  agents: [{name: edge-bot, owner: edge-check, keySHA256: $HASH}]
EOF
for _ in $(seq 30); do [ "$(chat -H "Authorization: Bearer $KEY")" = 200 ] && break; sleep 1; done

# 1. TLS: the handshake only works if the certificate matches $HOST and the CA.
if c -o /dev/null "$H/v1/models" 2>/dev/null; then ok "HTTPS certificate for $HOST is valid (cert-manager)"
else bad "HTTPS handshake to $HOST failed (certificate?)"; fi

# 2. HTTP -> HTTPS. Sent like a browser on port 80 ("Host: $HOST", no port):
# Envoy keeps any other port of the Host header in the redirect.
read -r code loc < <(c -o /dev/null -w '%{http_code} %{redirect_url}' -H "Host: $HOST" "http://$HOST:$HTTP_PORT/v1/models")
if [ "$code" = 301 ] && [[ $loc == https://$HOST/* ]]; then ok "http redirects to https ($code)"
else bad "http: want 301 to https://$HOST/..., got $code $loc"; fi

# 3. Agents
got=$(chat -H "Authorization: Bearer $KEY")
[ "$got" = 200 ] && ok "agent with its key: 200" || bad "agent with its key: want 200, got $got"
got=$(chat)
[ "$got" = 401 ] && ok "no key: 401" || bad "no key: want 401, got $got"

# 4. A slow answer (20 s, Envoy's default would cut it at 15 s)
got=$(chat -H "Authorization: Bearer $KEY" -H 'X-Fake-Delay: 20s')
[ "$got" = 200 ] && ok "a 20 s call is not cut off: 200" || bad "a 20 s call: want 200, got $got"

# 5. Behind the GitHub login
for path in /budgets /metrics /grafana/; do
  read -r code loc < <(c -o /dev/null -w '%{http_code} %{redirect_url}' "$H$path")
  if [ "$code" = 302 ] && [[ $loc == https://github.com/login/oauth/authorize* ]]; then ok "$path needs the GitHub login (302)"
  else bad "$path: want 302 to github.com, got $code $loc"; fi
done

# 6. Rate limit: 120 requests at once on the API route (no key: cheap 401s)
codes=$(seq 120 | xargs -P 30 -I{} curl -s -m 20 -o /dev/null -w '%{http_code}\n' \
  --resolve "$HOST:$HTTPS_PORT:127.0.0.1" --cacert "$ca" "$H/v1/models" | sort | uniq -c | tr '\n' ' ')
if [[ $codes == *" 429"* ]]; then ok "API rate limit: some requests got 429 ($codes)"
else bad "API rate limit: no 429 among 120 requests ($codes)"; fi

exit $fail
