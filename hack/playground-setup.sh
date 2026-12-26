#!/usr/bin/env bash
# Sets up the public demo page /playground/ (D-015) on a cluster:
#   1. a virtual key for the agent playground-bot, in the Secret
#      agent-budget-playground (made once, never printed);
#   2. its TokenBudget default/playground, refilled every day (period: Day);
#   3. a restart of the proxies when the key is new, since they read it at start.
# Safe to run again: it keeps the key and only updates the budget.
# Needs `make build` first (bin/proxy keygen). Examples:
#   make playground                                   # kind
#   KUBECTL="bin/kubectl --kubeconfig $HOME/.kube/agent-budget-aws.yaml" \
#     LIMIT=20000 hack/playground-setup.sh            # AWS
set -euo pipefail
KUBECTL=${KUBECTL:-kubectl}
NS=${NS:-agent-budget}            # where the proxies run
LIMIT=${LIMIT:-20000}             # tokens per day, shared by every visitor

new_key=0
if ! $KUBECTL -n "$NS" get secret agent-budget-playground >/dev/null 2>&1; then
  key=$(bin/proxy keygen | awk '/^key:/{print $2}')
  [ -n "$key" ] || { echo "FAIL bin/proxy keygen gave no key (run make build first)"; exit 1; }
  # The key goes to kubectl on stdin, so it never shows in a process list.
  printf '%s' "$key" | $KUBECTL -n "$NS" create secret generic agent-budget-playground --from-file=key=/dev/stdin >/dev/null
  unset key
  new_key=1
  echo "ok   made a new playground key in Secret $NS/agent-budget-playground"
fi

hash=$($KUBECTL -n "$NS" get secret agent-budget-playground -o jsonpath='{.data.key}' | base64 -d | sha256sum | cut -d' ' -f1)
$KUBECTL apply -f - >/dev/null <<EOF
apiVersion: budget.agentbudget.dev/v1alpha1
kind: TokenBudget
metadata:
  name: playground
  namespace: default
spec:
  limit: $LIMIT
  period: Day
  agents:
    - name: playground-bot
      owner: playground
      keySHA256: $hash
EOF
echo "ok   TokenBudget default/playground: $LIMIT tokens per day"

if [ "$new_key" = 1 ]; then
  $KUBECTL -n "$NS" rollout restart deployment/agent-budget-proxy >/dev/null
  $KUBECTL -n "$NS" rollout status deployment/agent-budget-proxy --timeout=5m >/dev/null
  echo "ok   proxies restarted with the new key"
fi
