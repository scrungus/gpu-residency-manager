# Shared preflight for the live node exercises. Completed records may still
# be retained for their owners. Leave them untouched and skip on active work.
k() { kubectl -n gpu-batch "$@"; }
require_idle_gpu() {
  local metrics signal
  test -x /var/lib/grm-control || return 1
  test ! -e /var/lib/grm-control/active || return 1
  k get jobs -o json | jq -e '
    all(.items[]; any(.status.conditions[]?;
      (.type=="Complete" or .type=="Failed") and .status=="True"))' >/dev/null || return 1
  metrics=$(kubectl get --raw /api/v1/namespaces/monitoring/services/grm-status:9837/proxy/metrics) || return 1
  for signal in scheduler_ready sample_success keeper_up; do
    grep -qx "grm_$signal 1" <<<"$metrics" || return 1
  done
  for signal in batch_active queued_total parked restore_pending; do
    grep -qx "grm_$signal 0" <<<"$metrics" || return 1
  done
  awk -v now="$(date +%s)" '
    /^grm_sample_timestamp_seconds / { age=now-$2; fresh=age>=0 && age<45 }
    /^grm_vram_free_bytes / { free=$2 }
    /^grm_vram_reserve_bytes / { reserve=$2 }
    /^grm_ordinary_slots_free / { slots=$2 }
    END { exit !(fresh && slots==1 && reserve>0 && free-reserve>1024*1024*1024) }
  ' <<<"$metrics"
}

# Delete only the exact fixture we created, including its dependent Pods.
delete_fixture() {
  local ref=$1 uid=$2
  [[ $ref == job.batch/gpu-* && -n $uid ]] || return 1
  jq -nc --arg uid "$uid" '{apiVersion:"v1",kind:"DeleteOptions",propagationPolicy:"Background",preconditions:{uid:$uid}}' |
    k delete --raw "/apis/batch/v1/namespaces/gpu-batch/jobs/${ref#*/}" -f - >/dev/null
}
