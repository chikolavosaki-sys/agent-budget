#!/usr/bin/env bash
# Proof for M5 on kind: two proxy replicas share one Valkey.
#
#   make demo          (or: make demo-observe)
#   hack/prove-m5.sh
#
# Each check prints "ok" or "FAIL"; the script stops at the first FAIL. It
# restarts pods (a proxy, Valkey) and kills Valkey once, so run it only on the
# demo cluster. The Valkey password is never printed: valkey-cli reads it from
# the env var inside the Valkey pod.
set -euo pipefail
cd "$(dirname "$0")/.."

KC="bin/kubectl --context kind-agent-budget"
K="$KC -n agent-budget"
PROMPT='{"model":"demo","messages":[{"role":"user","content":"Explain Kubernetes in one line please, simply."}]}'

ok()   { echo "ok:   $*"; }
fail() { echo "FAIL: $*"; exit 1; }

valkey()  { $K exec agent-budget-valkey-0 -- sh -c 'valkey-cli -a "$VALKEY_PASSWORD" --no-auth-warning "$@"' _ "$@"; }
proxies() { $K get pods -l app.kubernetes.io/name=agent-budget-proxy --field-selector=status.phase=Running -o name | sed 's|pod/||'; }
leader()  { $K get lease agent-budget-proxy -o jsonpath='{.spec.holderIdentity}' | cut -d_ -f1; }

# Talk to each proxy pod directly, not through the Service (which picks one).
PF=()
forward()   { $K port-forward "pod/$1" "$2:8080" >/dev/null 2>&1 & PF+=($!); sleep 2; }
unforward() { kill "${PF[@]}" 2>/dev/null || true; PF=(); }
cleanup()   { unforward; $KC -n default delete tokenbudget m5-proof --ignore-not-found >/dev/null; }
trap cleanup EXIT

ask() { curl -s -m 10 -o /dev/null -w '%{http_code}' "localhost:$1/v1/chat/completions" \
          -H "Authorization: Bearer $2" -H 'Content-Type: application/json' -d "$PROMPT"; }
# "used reserved" of a team, as the proxy on this port sees it.
team() { curl -s -m 10 "localhost:$1/budgets" | python3 -c \
  "import json,sys; t=[x for x in json.load(sys.stdin)['teams'] if x['name']=='default/$2'][0]; print(t['used'], t['reserved'])"; }
# answers <port> <key> <code>: does a request get this HTTP status?
answers() { [ "$(ask "$1" "$2")" = "$3" ]; }
# until_ok <seconds> <command...>: retry a check every 0.5 s. The check must
# be a function or command, so it runs anew each time.
until_ok() { local n=$(( $1 * 2 )); shift; for _ in $(seq "$n"); do "$@" && return 0; sleep 0.5; done; return 1; }

echo "--- 1. setup"
[ "$(proxies | wc -l)" -eq 2 ] || fail "want 2 running proxy pods, got: $(proxies | tr '\n' ' ')"
[ "$(valkey CONFIG GET maxmemory-policy | tail -1)" = noeviction ] || fail "maxmemory-policy is not noeviction"
[ "$(valkey CONFIG GET appendonly | tail -1)" = yes ] || fail "appendonly is not yes"
$K exec agent-budget-valkey-0 -- ls /data/appendonlydir >/dev/null || fail "Valkey wrote no AOF to /data"
ok "2 proxies; Valkey with noeviction and AOF on its own volume"

echo "--- 2. leader election"
L=$(leader); proxies | grep -qx "$L" || fail "lease holder '$L' is not a running proxy pod"
ok "lease agent-budget-proxy held by $L"

echo "--- 3. every replica applies a new TokenBudget"
read -r KEY HASH < <(bin/proxy keygen | awk '/^key:/{k=$2} /^key_sha256:/{h=$2} END{print k, h}')
[ -n "$HASH" ] || fail "bin/proxy keygen gave no key (run make build first)"
$KC apply -f - >/dev/null <<EOF
apiVersion: budget.agentbudget.dev/v1alpha1
kind: TokenBudget
metadata: {name: m5-proof, namespace: default}
spec:
  limit: 1000000 # counts stay in Valkey across runs: room for many
  agents: [{name: proof-bot, owner: m5-check, keySHA256: $HASH}]
EOF
A=$(proxies | sed -n 1p); B=$(proxies | sed -n 2p); forward "$A" 18081; forward "$B" 18082
for p in 18081 18082; do
  until_ok 10 answers $p "$KEY" 200 || fail "the new key does not work on the pod at port $p"
done
ok "the new key works on $A and on $B"

echo "--- 4. two replicas, one budget (team payments: limit 100)"
jobs_=()
for i in $(seq 40); do ask $(( i % 2 ? 18081 : 18082 )) ab-demo-refund-bot >/dev/null & jobs_+=($!); done
wait "${jobs_[@]}"; sleep 1 # settles run just after the answer is sent
read -r UA RA < <(team 18081 payments); read -r UB RB < <(team 18082 payments)
[ "$UA $RA" = "$UB $RB" ] || fail "replicas disagree: A used/reserved $UA/$RA, B $UB/$RB"
[ "$RA" -eq 0 ] || fail "$RA tokens still reserved after every call ended"
[ "$UA" -le 100 ] && [ "$UA" -gt 0 ] || fail "payments used $UA, want 1..100"
[ "$(valkey HGET agentbudget:team:default/payments used)" = "$UA" ] || fail "Valkey disagrees with the proxies"
status_used() { [ "$($KC -n default get tb payments -o jsonpath='{.status.used}')" = "$UA" ]; }
until_ok 30 status_used || fail "TokenBudget status does not show used $UA"
ok "40 parallel calls on 2 pods: both pods, Valkey and the status say used $UA of 100"

echo "--- 5. the leader dies: the lease moves, counts stay"
OLD=$(leader); unforward
$K delete pod "$OLD" >/dev/null
moved() { L=$(leader); [ -n "$L" ] && [ "$L" != "$OLD" ] && proxies | grep -qx "$L"; }
until_ok 30 moved || fail "the lease did not move away from $OLD"
$K rollout status deployment agent-budget-proxy --timeout=120s >/dev/null
A=$(proxies | sed -n 1p); B=$(proxies | sed -n 2p); forward "$A" 18081; forward "$B" 18082
[ "$(team 18081 payments)" = "$UA 0" ] && [ "$(team 18082 payments)" = "$UA 0" ] || fail "counts changed after a proxy restart"
ok "lease moved from $OLD to $L; both pods still say used $UA"

echo "--- 6. Valkey stops: requests get 503; it comes back with every count"
$K scale statefulset agent-budget-valkey --replicas=0 >/dev/null
$K wait --for=delete pod/agent-budget-valkey-0 --timeout=60s >/dev/null 2>&1 || true
[ "$(ask 18081 "$KEY")" = 503 ] || fail "with Valkey down a request did not get 503"
ok "Valkey down: 503 (fail closed)"
$K scale statefulset agent-budget-valkey --replicas=1 >/dev/null
$K rollout status statefulset agent-budget-valkey --timeout=120s >/dev/null
until_ok 20 answers 18081 "$KEY" 200 || fail "requests do not work again after Valkey came back"
[ "$(team 18082 payments)" = "$UA 0" ] || fail "payments lost its count across a Valkey restart"
ok "Valkey back: requests work, payments still used $UA (kept on its volume)"

echo "--- 7. Valkey crashes (kill -9): the AOF keeps what was written"
[ "$(ask 18081 "$KEY")" = 200 ] || fail "proof-bot request failed"
read -r S1 _ < <(team 18081 m5-proof)
sleep 2 # appendfsync everysec: give the AOF one second to reach the disk
RESTARTS=$($K get pod agent-budget-valkey-0 -o jsonpath='{.status.containerStatuses[0].restartCount}')
$K exec agent-budget-valkey-0 -- sh -c 'kill -9 $(pidof valkey-server)' || true
restarted() { [ "$($K get pod agent-budget-valkey-0 -o jsonpath='{.status.containerStatuses[0].restartCount}')" -gt "$RESTARTS" ]; }
until_ok 60 restarted || fail "Valkey did not restart after kill -9"
$K wait --for=condition=Ready pod/agent-budget-valkey-0 --timeout=60s >/dev/null
budgets_ok() { [ "$(curl -s -m 5 -o /dev/null -w '%{http_code}' localhost:18081/budgets)" = 200 ]; }
until_ok 20 budgets_ok || fail "/budgets does not work after the crash"
read -r S2 _ < <(team 18081 m5-proof)
[ "$S2" = "$S1" ] || fail "m5-proof used $S1 before the crash, $S2 after"
[ "$(team 18082 payments)" = "$UA 0" ] || fail "payments lost its count in the crash"
ok "after kill -9: m5-proof still used $S1, payments still used $UA"

echo "M5 proof: all checks passed"
