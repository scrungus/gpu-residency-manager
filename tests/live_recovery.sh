#!/usr/bin/env bash
# Run on the node from the repository root with no real queued work.
set -euo pipefail
k() { kubectl -n gpu-batch "$@"; }
test ! -e /var/lib/grm-control/active
test -z "$(k get jobs -o name)"
# With plentiful spare memory a 710 MiB borrower no longer proves memory
# pressure. The standby slot requires an eligible, idle fifth workload.
test "$("$HOME/.local/bin/grm" --json | jq -r '.Reserved')" = 4
lender=$(sed 's/time.sleep(110)/time.sleep(214)/' examples/lender.yaml | k create -f - -o name)
echo "$lender"
k wait --for=jsonpath='{.status.active}'=1 "$lender" --timeout=65s
sleep 3
for scenario in cancel deadline;do
  borrower=$(sed "s/gpu-borrower-/gpu-$scenario-/;s/time.sleep(4)/time.sleep(40)/;s/restartPolicy: Never/restartPolicy: Never\\n      terminationGracePeriodSeconds: 2/;s/activeDeadlineSeconds: 35/activeDeadlineSeconds: 15/;s/\"640\"/\"710\"/" examples/borrower.yaml | k create -f - -o name)
  echo "$borrower"
  k wait --for=jsonpath='{.status.active}'=1 "$borrower" --timeout=105s
  sleep 2
  test -f /var/lib/grm-control/active
  uid=$(k get "$borrower" -o jsonpath='{.metadata.uid}')
  kubectl -n monitoring logs deploy/grm-observer --tail=20 | grep -F "job=$uid" |grep -F "parked gpu-batch/"
  if test "$scenario" = cancel; then
    k delete "$borrower" --cascade=foreground --timeout=75s
  else
    k wait --for=condition=failed "$borrower" --timeout=60s
    k get "$borrower" -o json | jq -e '.status.conditions|any(.reason=="DeadlineExceeded")'
  fi
  for i in {1..40};do test -e /var/lib/grm-control/active || break; sleep 1;done
  test ! -e /var/lib/grm-control/active
  kubectl -n monitoring logs deploy/grm-keeper --tail=8 | grep -F "restored=$uid"
done
k wait --for=condition=complete "$lender" --timeout=140s
k logs "$lender"
