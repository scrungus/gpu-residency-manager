#!/usr/bin/env bash
# All submitted objects are synthetic server dry runs. No workload is created.
set -eu
check() {
  local label="$1" expected="$2" spec="$3" output
  if output=$(kubectl create --dry-run=server -f - 2>&1 <<YAML
apiVersion: v1
kind: Pod
metadata: {name: grm-policy-test, namespace: default}
spec:
  restartPolicy: Never
  containers:
    - {name: test, image: busybox}
  $spec
YAML
); then
    test "$expected" = allow || { echo "$label unexpectedly accepted"; exit 1; }
  else
    test "$expected" != allow && grep -Fq "$expected" <<<"$output" || { echo "$output"; exit 1; }
  fi
  echo "$label OK"
}
check cpu allow ''
check runtime 'GRM:' 'runtimeClassName: nvidia'
check device 'GRM:' 'volumes: [{name: device, hostPath: {path: /dev/nvidia0}}]'
check control 'grm-device-boundary' 'volumes: [{name: control, hostPath: {path: /var/lib/grm-control}}]'
check init 'GRM:' 'initContainers: [{name: init, image: busybox, resources: {limits: {nvidia.com/gpu: 1}}}]'
kubectl get validatingwebhookconfiguration grm-admission -o json | jq -e '.webhooks|length==2 and all(.[];.failurePolicy=="Fail" and (.clientConfig.caBundle|length)>0)' >/dev/null
echo 'Both webhooks configured to fail closed'
# An ordinary update has no subResource field. It must still be allowed
# while the validating admission policy and webhook are installed.
pod=$(kubectl -n monitoring get pods -l app=grm-observer -o jsonpath='{.items[0].metadata.name}')
kubectl -n monitoring annotate pod "$pod" gpu.homelab/validation=synthetic --overwrite --dry-run=server
kubectl get validatingadmissionpolicy grm-device-boundary -o json | jq -e '
  (.status.observedGeneration==.metadata.generation) and
  ((.status.typeChecking.expressionWarnings // [])|length==0) and
  (.spec.matchConstraints.resourceRules|all(.[]; if (.operations|index("UPDATE")) then .resources==["pods/ephemeralcontainers"] else true end))' >/dev/null
residents=$(kubectl -n monitoring get deployment grm-observer -o json | jq -er '
    .spec.template.spec.containers[] |select(.name=="observer") |.env[] |
    select(.name=="GRM_RESIDENTS") |.value |fromjson |keys[]')
for app in $residents; do
  kubectl -n "${app%/*}" annotate deployment "${app#*/}" gpu.homelab/validation=synthetic --overwrite --dry-run=server
done
if output=$(sed 's/suspend: true/suspend: false/' examples/gpu-check.yaml | kubectl create --dry-run=server -f - 2>&1); then
  echo "Unexpected unsuspended Job admission"; exit 1
fi
grep -Fq 'spec.suspend=true' <<<"$output"
echo 'Unsuspended Job rejected'
