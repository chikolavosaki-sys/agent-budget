#!/usr/bin/env bash
# Turn Grafana and Prometheus on or off on the AWS machine, to save memory.
# The proxy never needs them: budgets are enforced from Valkey (D-001), so
# turning them off never breaks a request; only the dashboards pause.
#
# Usage: SSH_TARGET=ubuntu@<ip> hack/aws-switch.sh status|on|off [grafana|prometheus|all]
# Runs kubectl on the machine over plain SSH, so it works even when the
# laptop's kubectl tunnel is slow or down.
# `kubectl apply -k config/aws` turns both back on: their manifests set replicas: 1.
set -euo pipefail

: "${SSH_TARGET:?set SSH_TARGET, for example ubuntu@203.0.113.10}"
SSH_KEY=${SSH_KEY:-$HOME/.ssh/agentbudget.pem}
action=${1:-status}
what=${2:-all}

case $what in
  grafana)    apps=(grafana) ;;
  prometheus) apps=(prometheus) ;;
  all)        apps=(grafana prometheus) ;;
  *) echo "unknown: $what (use grafana, prometheus or all)" >&2; exit 2 ;;
esac

remote() { ssh -i "$SSH_KEY" -o ConnectTimeout=15 "$SSH_TARGET" "$@"; }
kc="sudo k3s kubectl -n agent-budget"

case $action in
  status)
    remote "$kc get deployment grafana prometheus; free -h" ;;
  off)
    for a in "${apps[@]}"; do remote "$kc scale deployment/$a --replicas=0"; done ;;
  on)
    for a in "${apps[@]}"; do
      remote "$kc scale deployment/$a --replicas=1 && $kc rollout status deployment/$a --timeout=5m"
    done ;;
  *) echo "usage: $0 status|on|off [grafana|prometheus|all]" >&2; exit 2 ;;
esac
