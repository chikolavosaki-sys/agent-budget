#!/usr/bin/env bash
# Proves that only proxy pods can reach Valkey (config/valkey/networkpolicy.yaml).
# Starts throwaway pods that try Valkey's port. We send no password, so a
# reachable Valkey answers NOAUTH; a blocked one never answers.
# Run against a cluster where config/default is applied (for example after `make kind-deploy`).
set -euo pipefail
KUBECTL=${KUBECTL:-kubectl} # make e2e passes the kind context; by hand it is your current cluster
NS=${NS:-agent-budget}
IMAGE=valkey/valkey:9.2.2 # already on the node (Valkey uses it): no download
HOST=agent-budget-valkey.$NS.svc.cluster.local
fail=0

probe() { # probe <open|blocked> <namespace> <app label for the test pod>
  local want=$1 ns=$2 label=$3 pod="netpol-probe-$RANDOM" phase="" out code got
  # Run, wait, then read the logs: `kubectl run -i` can miss the output of a
  # pod that ends before kubectl attaches.
  # The pod follows the "restricted" Pod Security rules of our namespace.
  $KUBECTL apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $pod, namespace: $ns, labels: {app.kubernetes.io/name: $label}}
spec:
  restartPolicy: Never
  securityContext: {runAsNonRoot: true, runAsUser: 999, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: probe
      image: $IMAGE
      command: [timeout, "5", valkey-cli, -h, $HOST, ping]
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
YAML
  for _ in $(seq 60); do
    phase=$($KUBECTL -n "$ns" get pod "$pod" -o jsonpath='{.status.phase}')
    case $phase in Succeeded|Failed) break ;; esac
    sleep 1
  done
  out=$($KUBECTL -n "$ns" logs "$pod" 2>&1 || true)
  code=$($KUBECTL -n "$ns" get pod "$pod" -o jsonpath='{.status.containerStatuses[0].state.terminated.exitCode}')
  $KUBECTL -n "$ns" delete pod "$pod" --wait=false >/dev/null
  # Blocked means no answer at all: `timeout` stopped valkey-cli (exit 124).
  # Anything else (no NOAUTH, other exit code) is a broken probe, not a pass.
  if [[ $out == *NOAUTH* ]]; then got=open
  elif [ "$code" = 124 ]; then got=blocked
  else got="error (exit '$code', output '$out')"; fi
  if [ "$got" = "$want" ]; then echo "ok   $want: pod labelled $label in $ns"
  else echo "FAIL want $want, got $got: pod labelled $label in $ns"; fail=1; fi
}

probe open    "$NS"   agent-budget-proxy # the proxy's label, in its own namespace
probe blocked "$NS"   some-other-app     # any other pod in the namespace
probe blocked default agent-budget-proxy # the proxy's label in another namespace

exit $fail
