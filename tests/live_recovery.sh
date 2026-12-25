#!/usr/bin/env bash
# Run on the node from the repository root with no real queued work.
set -euo pipefail
source tests/idle_node.sh
require_idle_gpu
lender=$(sed 's/time.sleep(110)/time.sleep(214)/' examples/lender.yaml | k create -f - -o name)
lender_uid=$(k get "$lender" -o jsonpath='{.metadata.uid}')
borrower=""
uid=""
cleanup() {
  if [[ -n $borrower && -n $uid ]]; then
    delete_fixture "$borrower" "$uid" || true
  fi
  # Never discard a live checkpoint. Running fixtures have a finite deadline.
  if [[ ! -e /var/lib/grm-control/active ]] && [[ $(k get "$lender" -o jsonpath='{.spec.suspend}') == true ]]; then
    delete_fixture "$lender" "$lender_uid"
  fi
}
trap cleanup EXIT
echo "$lender"
k wait --for=jsonpath='{.status.active}'=1 "$lender" --timeout=65s
lender_pod=$(k get pods -l "job-name=${lender#*/}" -o jsonpath='{.items[0].metadata.name}')
k wait --for=condition=Ready "pod/$lender_pod" --timeout=45s
test -n "$lender_pod"
for scenario in cancel deadline;do
  test "$(k get "$lender" -o jsonpath='{.status.active}')" = 1
  borrower=$(sed "s/gpu-borrower-/gpu-$scenario-/;s/time.sleep(4)/time.sleep(40)/;s/restartPolicy: Never/restartPolicy: Never\\n      terminationGracePeriodSeconds: 2/;s/activeDeadlineSeconds: 35/activeDeadlineSeconds: 15/;s/\"640\"/\"710\"/" examples/borrower.yaml | k create -f - -o name)
  uid=$(k get "$borrower" -o jsonpath='{.metadata.uid}')
  echo "$borrower"
  k wait --for=jsonpath='{.status.active}'=1 "$borrower" --timeout=105s
  sleep 2
  test -f /var/lib/grm-control/active
  kubectl -n monitoring logs deploy/grm-observer --tail=20 | grep -F "job=$uid" |grep -F "parked gpu-batch/$lender_pod "
  if test "$scenario" = cancel; then
    delete_fixture "$borrower" "$uid"
  else
    k wait --for=condition=failed "$borrower" --timeout=60s
    k get "$borrower" -o json | jq -e '.status.conditions|any(.reason=="DeadlineExceeded")'
  fi
  borrower=""
  for i in {1..40};do test -e /var/lib/grm-control/active || break; sleep 1;done
  test ! -e /var/lib/grm-control/active
  kubectl -n monitoring logs deploy/grm-keeper --tail=8 | grep -F "restored=$uid"
done
k wait --for=condition=complete "$lender" --timeout=140s
k logs "$lender" | grep -Fx 'Verified 402653184 bytes'
trap - EXIT
