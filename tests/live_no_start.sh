#!/usr/bin/env bash
# Validate GRM startup expiry using an unschedulable job with no supplied deadline.
# Reserve an idle maintenance window. This occupies the queue for five minutes.
set -euo pipefail
k() { kubectl -n gpu-batch "$@"; }
test -z "$(k get jobs -o name)"
test ! -e /var/lib/grm-control/active
test "$("$HOME/.local/bin/grm" --json | jq -r '.FreeMiB')" -gt 2000
test -z "$(kubectl get nodes -l gpu.homelab/fixture=absent -o name)"
j=$(sed -e 's/gpu-check-/gpu-no-start-/' -e '/activeDeadlineSeconds:/d' \
 -e '/restartPolicy: Never/a\      nodeSelector: {gpu.homelab/fixture: absent}' examples/gpu-check.yaml | k create -f - -o name)
echo "$j"
trap 'k delete "$j" --ignore-not-found --wait=false' EXIT
k wait --for=jsonpath='{.status.active}'=1 "$j" --timeout=65s
k get pods -l "job-name=${j#*/}" -o json | jq -e '.items|length==1 and .[0].status.phase=="Pending" and (.[0].spec.nodeName==null)'
k wait --for=condition=failed "$j" --timeout=390s
k get "$j" -o json | jq -e '.spec.activeDeadlineSeconds==300 and (.metadata.annotations["gpu.homelab/startup-failure"] | contains("5m"))'
k get "$j" -o json | jq -e '.status.conditions|any(.reason=="DeadlineExceeded")'
