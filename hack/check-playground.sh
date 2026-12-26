#!/usr/bin/env bash
# Checks the public demo page /playground/ (D-015) through the front door:
#   - the page loads with no login, with its security headers;
#   - a question gets an answer, and the daily budget shows what it used;
#   - a bad question is refused before any model call;
#   - /budgets still needs the GitHub login.
# On kind (make e2e) KIND=1 reaches Envoy through a port-forward and trusts
# only the kind CA. On a real install: HOST=<public hostname> hack/check-playground.sh
# (that asks the real model once: a few hundred tokens).
set -uo pipefail # no -e: every check runs and reports, failures are counted
KUBECTL=${KUBECTL:-kubectl}
NS=${NS:-agent-budget}
fail=0
ok()  { echo "ok   $*"; }
bad() { echo "FAIL $*"; fail=1; }

pf=; ca=
trap '[ -n "$pf" ] && kill "$pf" 2>/dev/null; rm -f "$ca"' EXIT
if [ "${KIND:-0}" = 1 ]; then
  HOST=${HOST:-agent-budget.test}
  PORT=18446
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
  tls=()
fi
U="https://$HOST:$PORT"
c() { curl -sS -m 120 "${tls[@]}" "$@"; }
for _ in $(seq 40); do c -o /dev/null "$U/playground/" 2>/dev/null && break; sleep 0.5; done

headers=$(c -o /dev/null -D - "$U/playground/")
code=$(printf '%s' "$headers" | awk 'NR==1{print $2}')
[ "$code" = 200 ] && ok "page loads with no login (200)" || bad "page: HTTP $code, want 200"
printf '%s' "$headers" | grep -qi "content-security-policy: default-src 'none'" \
  && ok "page has a strict Content-Security-Policy" || bad "page has no Content-Security-Policy"

before=$(c "$U/playground/budget")
used_before=$(printf '%s' "$before" | sed -n 's/.*"used":\([0-9]*\).*/\1/p')
printf '%s' "$before" | grep -q '"resetsAt"' && [ -n "$used_before" ] \
  && ok "budget shows a daily limit ($(printf '%s' "$before" | sed -n 's/.*"limit":\([0-9]*\).*/\1/p') tokens) and when it refills" \
  || bad "budget: $before"

out=$(c -w '\n%{http_code}' -X POST "$U/playground/ask" -H 'Content-Type: application/json' -d '{"question":"Say hello in five words."}')
code=${out##*$'\n'}; body=${out%$'\n'*}
if [ "$code" = 200 ] && printf '%s' "$body" | grep -q '"outputTokens":[1-9]'; then ok "a question gets an answer (200)"
else bad "ask: HTTP $code $body"; fi

used_after=$(c "$U/playground/budget" | sed -n 's/.*"used":\([0-9]*\).*/\1/p')
[ -n "$used_after" ] && [ "$used_after" -gt "${used_before:-0}" ] \
  && ok "the answer was charged to the daily budget (used $used_before → $used_after)" \
  || bad "used did not go up: $used_before → $used_after"

code=$(c -o /dev/null -w '%{http_code}' -X POST "$U/playground/ask" -d '{"question":""}')
[ "$code" = 400 ] && ok "an empty question is refused (400)" || bad "empty question: HTTP $code, want 400"

code=$(c -o /dev/null -w '%{http_code}' "$U/budgets")
[ "$code" = 302 ] && ok "/budgets still needs the GitHub login (302)" || bad "/budgets: HTTP $code, want 302"

exit $fail
