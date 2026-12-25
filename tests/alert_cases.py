"""Generate promtool cases from the rendered GRM PrometheusRule."""
import pathlib
import yaml

spec = yaml.safe_load(pathlib.Path('alerts.yaml').read_text())['spec']
rules = spec['groups'][0]['rules']
cases = {
 'GRMTelemetryMissing': ('grm_sample_success', '0x40'),
 'GRMKeeperUnavailable': ('grm_keeper_up', '0x40'),
 'GRMRestoreBlocked': ('grm_restore_pending', '1x40'),
 'GRMParkedTooLong': ('grm_parked', '1x40'),
 'GRMLongInteractiveLoan': ('grm_pod_lease', '1x100'),
 'GRMReleaseRetry': ('grm_release_retry', '1x40'),
 'GRMQueueStalled': ('grm_oldest_wait_seconds', '700x40'),
 'GRMParkingDeferred': ('grm_park_deferred_total', '0+1x40')
}
tests=[]
for rule in rules:
    name=rule['alert']
    metric, values = cases[name]
    healthy={'grm_sample_success':'1x40','grm_keeper_up':'1x40','grm_sample_timestamp_seconds':'0+20x40','grm_park_deferred_total':'0x40','grm_parked':'0x40','grm_restore_pending':'0x40','grm_oldest_wait_seconds':'0x40'}
    for fault in (False, True):
        data=healthy.copy()
        if fault:
            data[metric]=values
            if name=="GRMParkedTooLong": data["grm_loan_remaining_seconds"]="-31x40"
        expected=[dict(exp_labels=rule['labels'],exp_annotations=rule['annotations'])] if fault else []
        tests.append(dict(interval='20s',input_series=[dict(series=k,values=v) for k,v in data.items()],
                          alert_rule_test=[dict(eval_time='31m' if name=='GRMLongInteractiveLoan' else '8m',alertname=name,exp_alerts=expected)]))
pathlib.Path('rules.yml').write_text(yaml.safe_dump(spec))
pathlib.Path('alerts.test.yml').write_text(yaml.safe_dump(dict(rule_files=['rules.yml'], evaluation_interval='20s', tests=tests)))
