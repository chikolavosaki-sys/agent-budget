#!/usr/bin/env bash
# Proves that Pod Security Admission guards the agent-budget namespace: a pod
# that could run as root is refused, and our own pods all run. Uses a server
# dry run: nothing is created.
# Run against a cluster where config/default is applied (for example after `make kind-deploy`).
set -euo pipefail
KUBECTL=${KUBECTL:-kubectl} # make e2e passes the kind context; by hand it is your current cluster
NS=${NS:-agent-budget}
fail=0

# A pod with no security settings at all: allowed to run as root.
out=$($KUBECTL -n "$NS" run psa-probe --image=valkey/valkey:9.2.2 --restart=Never \
        --dry-run=server -o name 2>&1 || true)
if [[ $out == *"violates PodSecurity"* ]]; then
  echo "ok   refused: a pod that may run as root"
else
  echo "FAIL want refused, got: $out"; fail=1
fi

# Every pod we deploy must still be running and ready.
notready=$($KUBECTL -n "$NS" get pods --no-headers \
  -o custom-columns=NAME:.metadata.name,READY:.status.containerStatuses[*].ready | grep -v 'true$' || true)
if [ -z "$notready" ]; then
  echo "ok   all pods in $NS are ready"
else
  echo "FAIL pods not ready: $notready"; fail=1
fi

exit $fail
