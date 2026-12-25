#!/usr/bin/env bash
# Proves that Grafana needs a login: no anonymous access, the default
# admin/admin is refused, and the password from the Secret grafana-admin works.
# The password is read into a variable and never printed.
# Run against a cluster where config/observability is applied (make demo-observe).
set -euo pipefail
KUBECTL=${KUBECTL:-kubectl} # make e2e passes the kind context; by hand it is your current cluster
NS=${NS:-agent-budget}
PORT=${PORT:-13000}
GRAFANA_PATH=${GRAFANA_PATH:-} # /grafana when Grafana is served under a sub path (config/edge)
fail=0

$KUBECTL -n "$NS" port-forward svc/grafana "$PORT:3000" >/dev/null 2>&1 &
pf=$!
trap 'kill $pf 2>/dev/null || true' EXIT
for _ in $(seq 20); do curl -s -o /dev/null "localhost:$PORT$GRAFANA_PATH/api/health" && break; sleep 0.5; done

# status <user:password or empty>: HTTP status of a dashboard search
status() {
  if [ -z "$1" ]; then curl -s -o /dev/null -w '%{http_code}' "localhost:$PORT$GRAFANA_PATH/api/search"
  else curl -s -o /dev/null -w '%{http_code}' -u "$1" "localhost:$PORT$GRAFANA_PATH/api/search"; fi
}
expect() { # expect <want> <got> <what>
  if [ "$1" = "$2" ]; then echo "ok   $1: $3"; else echo "FAIL want $1, got $2: $3"; fail=1; fi
}

password=$($KUBECTL -n "$NS" get secret grafana-admin -o jsonpath='{.data.password}' 2>/dev/null | base64 -d || true)
expect 401 "$(status '')"             "no login"
expect 401 "$(status 'admin:admin')"  "the default admin/admin"
if [ -n "$password" ]; then
  expect 200 "$(status "admin:$password")" "admin with the password from the Secret"
else
  echo "FAIL the Secret grafana-admin has no password"; fail=1
fi

exit $fail
