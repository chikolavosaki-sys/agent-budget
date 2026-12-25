#!/usr/bin/env bash
# Proves the proxy's ServiceAccount has only the rights it needs (least privilege).
# Run against a cluster where config/default is applied (for example after `make kind-deploy`).
set -euo pipefail
KUBECTL=${KUBECTL:-kubectl} # make e2e passes the kind context; by hand it is your current cluster
NS=${NS:-agent-budget}
SA="system:serviceaccount:$NS:agent-budget-proxy"
TB=tokenbudgets.budget.agentbudget.dev
LEASE=leases.coordination.k8s.io
fail=0

expect() { # expect <yes|no> <kubectl auth can-i arguments...>
  local want=$1; shift
  local got
  got=$($KUBECTL auth can-i "$@" --as="$SA" 2>/dev/null | head -n1 || true)
  if [ "$got" = "$want" ]; then echo "ok   $want: $*"; else echo "FAIL want $want, got '$got': $*"; fail=1; fi
}

# What it needs
expect yes list   "$TB" --all-namespaces
expect yes patch  "$TB" --subresource=status -n default
expect yes create "$LEASE" -n "$NS"
expect yes update "$LEASE" -n "$NS"
expect yes create events -n "$NS"
# What it must not have
expect no  create "$LEASE" -n default
expect no  update "$LEASE" -n kube-system
expect no  create events -n default
expect no  get    secrets -n "$NS"
expect no  delete "$TB" -n default
expect no  create pods -n "$NS"

exit $fail
