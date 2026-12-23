# Validation on homelab, 21 December 2026

Tested on one RTX 4070 with 12,282 MiB visible VRAM, Ubuntu kernel
7.0.0-48-generic, NVIDIA 620.73.04, CUDA headers 13.5.76, Go 1.26.8 and
k3s v1.37.4+k3s1. The initial benchmarks below used disposable targets. See the final section for subsequent live trials.

## Live read-only check

The observer identified all four slot holders, including the three without
a CUDA worker at that instant. It mapped both CUDA PIDs to the same JEV Pod.
The installed CLI reported the following values in a 512 MiB preview.

| Measurement | Observed |
|---|---:|
| Device memory free | 2,975 MiB |
| Free after reserve | 1,439 MiB |
| JEV llama-server | 2,962 MiB |
| JEV Ollaya | 5,978 MiB |
| Slots reserved by JEV, Plex, Jellyfin and image protection | 4 of 4 |

The simulated Job waited for a slot. Two quiet samples five seconds apart
reported 0 s then 5 s. JSON mode also returned the expected reservation count.
This test did not create a Job or alter the device plugin.

## Checkpoint experiment

Five paired observations per configuration. Round trips include lock, checkpoint,
restore and unlock. They exclude one-time pool allocation, verification and the
intervening competing allocation. Each column is an independent median.

| Workers | Storage | Suspend ms | Restore ms | Total ms | Speedup |
|---|---|---:|---:|---:|---:|
| 1 × 512 MiB | Driver | 255.2 | 127.7 | 382.2 | 1.00× |
| 1 × 512 MiB | Reused pool | 55.8 | 92.5 | 147.8 | 2.59× |
| 170 + 342 MiB | Driver | 355.5 | 203.8 | 559.0 | 1.00× |
| 170 + 342 MiB | Reused pool | 108.8 | 156.6 | 265.5 | 2.11× |

- [One worker CSV](benchmark-512.csv). Pool setup took 260.7 ms for 768 MiB.
  Driver mappings occupied 664 MiB. Each suspension freed 669.1 MiB.
- [Two workers CSV](benchmark-pair-512.csv). Pool setup took 344.0 ms for
  1,024 MiB. Driver mappings occupied 816 MiB. Each suspension freed 826.2 MiB.
- Each trial wrote a competing 512 MiB allocation in the parent CUDA context.
  All 20 restores passed byte verification, 10 GiB checked in total.
- The single-worker run preceded the extension to two children. The pair run
  used the extended harness. Neither experiment used a Kubernetes batch Pod.

The pool needs space for driver state beyond the requested payload. The
256 MiB spare per worker in the harness is a fixture choice. The eventual
allocator must check the driver's actual returned lengths. This dataset
does not establish worst-case latency, full-size JEV timings, safe timeouts,
or safe handling of a lost checkpoint owner.

## Checks after the experiment

All four live GPU Pods were Ready with zero restarts. The two original CUDA
process IDs were unchanged. Synthetic requests returned 5 for 2 + 3 on
Qwen and yes for 5 greater than 2 on Winnow. No application data was read
for those probes. Inference under sustained load and live transcoding still
need matched baseline and comparison measurements.

## Automated coverage

Six Go tests passed with the race detector and go vet passed. The cases cover
malformed or missing telemetry, activity and sampling gaps, cgroup formats,
slot and VRAM boundaries, priority and age ordering, and invalid or running
Jobs. The observer cannot grant access, enforce a memory quota or preempt a Pod.

## Qwen replica and waiting request

The pinned JEV llama.cpp image was launched under rootless Podman on the
same node, with the mounted GGUF, four requested GPU layers and a smaller
context. Production JEV was left resident. Each run alternated three default
and three custom storage cycles with a 1 GiB reusable pinned pool and a
256 MiB competing allocation. Timings exclude the competing allocation and
the intentional pause.

| Run | Default median | Pool median | Pool setup | Inference checks |
|---|---:|---:|---:|---:|
| [After restoration](benchmark-replica.csv) | 402.3 ms | 152.7 ms | 348.9 ms | 7/7 |
| [Additional request while suspended](benchmark-parked-request.csv) | 399.8 ms | 152.2 ms | 349.2 ms | 8/8 |

Custom storage mapped 704 MiB and each pooled suspension released 709.1 MiB.
On the second run the extra request remained pending for the full second of
suspension and returned the correct answer after 1277 ms. Other requests took
152–182 ms. The next fresh request succeeded. The process exited cleanly.

Restoring only at batch completion can delay requests for the entire batch.
Keep production JEV protected until an acceptable maximum delay and recovery
behaviour are established. No full-size Winnow checkpoint or production
two-model checkpoint has been attempted. The tests do not establish safety
for real request timeouts, driver loss or checkpoint owner failure.

## Grafana and service verification

Grafana reported the provisioned dashboard with 12 panels. All 20 expressions
ran through its Prometheus data source. The first waiting Job metric was
absent as expected. The observer identified both JEV processes and all four
slot holders. Prometheus marked the target up. Kubernetes reported the four
live GPU Pods Ready with zero restarts and the live models answered synthetic
checks after the experiment. The Go suite now includes a seventh test covering
metric aggregation and units.

## Fault injection

[Recovery tests and measured limits](recovery.md) include ten synthetic
fault/control cases and a reduced Qwen server adopted after its CUDA helper
was killed. The original two-worker byte test and eight-probe replica
test also passed after the fixture refactor.

## Live GPU admission, 2026-12-21

The validating webhook admitted replacement Pods for JEV, Plex, Jellyfin
and image protection. All four were Ready with zero restarts after the test.
Qwen returned 5 for 2 + 3, Winnow selected yes for 5 > 2, Plex identity
and image protection readiness returned 200 and Jellyfin returned Healthy.
No representative concurrent transcode or sustained inference benchmark ran.

A CPU dry run passed. Direct GPU and explicit all-device Pods, unsuspended
submission and manual Job release were denied. The device plugin initially
failed to create its filesystem watcher. With the host inotify instance
limit raised from 128 to 512 it registered five logical slots. GRM held work
while capacity was zero. At 3003 MiB free with JEV using 8912 MiB, the
effective budget was 1163 MiB.

- gpu-check-rwj5g ran nvidia-smi on the 4070 in 3 seconds after release.
- gpu-check-pxtsk requested 8000 MiB and remained suspended for 84 seconds
  until deleted.
- Higher priority gpu-cuda-drgrh requested 512 MiB and verified all 67108864
  bytes after a device fill and readback in 3 seconds after release.
  Kubernetes removed the Job and Pod after the 45-second TTL.
- All 24 queries on the 14-panel Grafana dashboard returned success.
  The host passed go vet and uncached race tests.

These are functional checks. VRAM estimates and free-memory samples cannot
guarantee isolation under load. Automatic checkpointing remains disabled.

## Live offload, 21 December 2026

The in-container experiment encountered AppArmor denial and later CUDA
error 304 during checkpoint. The scorer restarted and both probes passed
after warm-up. We reverted those application changes. The node worker
below ran with JEV back on its stock security settings. It pinned 10240
MiB in 2531.3 ms once. Each JEV checkpoint saved 8908 MiB and freed
8918 MiB. Free GPU memory rose from 2826 to 11744 MiB.

| Run | Checkpoint ms | Restore ms | Result |
|---|---:|---:|---|
| Supervised JEV pair | 462.6 | 467.5 | Same two PIDs, both probes passed |
| Separate Python CUDA Pod | 67.0 | 74.2 | 216 MiB saved, 64 MiB verified |
| Automatic gpu-offload-hss74 | 527.7 | 471.1 | 6442450944 bytes verified |
| Controller restart during gpu-recovery-hlpg6 | 499.2 | 513.5 | Intentional exit 42, restored automatically |

For the successful Job the controller logged parking at 20:36:48 UTC,
release at 20:36:49 and restoration at 20:37:00. The Job ran for nine
seconds. For the failure test, deletion of the controller Pod occurred
while the competing Python process held 6298 MiB. The new controller
restored JEV at 20:38:24. Qwen returned 5 and Winnow chose yes after
both runs. These are single observations, not latency guarantees.
See [operating notes](parking.md) for known limitations.

## All-user parking, 21 December 2026

The live controller reported GRM_OFFLOAD=* with six logical allocations.
All 14 Go tests passed with the race detector. Synthetic selection cases
covered each resident, both ARC namespaces, JupyterHub and batch lending.
The live non-JEV test used examples/lender.yaml followed by
examples/borrower.yaml. The borrower requested 640 MiB when 444 MiB was
available above reserve. At 20:52:32 UTC GRM parked gpu-lender-h6lqx
(PID 653096), saved 536 MiB and freed 541 MiB in 104.2 ms. Both Pods held
their allocations, filling all six slots. The borrower verified 67108864
bytes. GRM restored the same lender PID in 81.6 ms at 20:52:42 and the
lender verified all 402653184 bytes. JEV retained both PIDs, answered
both probes, and all four resident Pods stayed Ready without restarts.
The remaining applications were tested for policy selection only. Their
individual CUDA, video and request-timeout behavior was not exercised.

## Matched workload checks, 21 December 2026

[Raw timings](workload-benchmark.jsonl) from [the synthetic
harness](../tests/live_bench.py). Each of 12 rounds on the homelab ran the
workloads separately, together, then together with one additional GRM
sample. The harness reversed the order every other round. A warm-up was
discarded. Values are median elapsed milliseconds. Lower is faster.

| Synthetic workload | Serial | Concurrent | Concurrent plus poll |
|---|---:|---:|---:|
| Qwen inference | 12.86 | 13.12 | 13.29 |
| Winnow adapter | 44.23 | 45.56 | 45.84 |
| Image preparation, fixture transform and validation | 121.17 | 123.69 | 126.59 |
| Plex NVENC | 422.91 | 606.46 | 606.29 |
| Jellyfin NVENC | 387.51 | 562.32 | 572.58 |

Both real transcoders encoded the same 120-frame 720p MJPEG clip to H.264.
Timings include kubectl streaming and encoder startup. Inference and image
times are in-container, using generated prompts and pixels. The image test
runs the application's input and output code with a deterministic one-level
pixel change. It does not measure the MIST model. No user media was read.

Two simultaneous transcodes alongside the other workloads took about 44–45%
longer than serial runs. The largest observed median difference after adding
one polling cycle to concurrent work was 2.4% for image handling. These short
runs cannot establish no regression. The live admission service stayed on
throughout. This is a marginal sampling-cost comparison, not a predeployment
baseline. The additional sample took 313 ms median. During an 85 s cgroup
measurement with no parking, the observer consumed 893059 microseconds of CPU
(10.51 millicores) and the idle keeper 28330 microseconds (0.33 millicores).
A routine cycle issues three Kubernetes reads and two NVIDIA queries. The
one-second parked interval increases this load. The idle keeper's CUDA context
continues to occupy VRAM even when the host pool is released.

## Recovery, admission and alerts

A disposable worker published a 248 MiB checkpoint and was killed with
SIGKILL. The fixture rejected a mismatched identity and a fresh worker
re-registered the same tmpfs pool in 164 ms, restored in 78 ms and verified
100663296 bytes. This exercise uses the production journal and CUDA transfer
functions with a 512 MiB pool and a synthetic child identity check. It does
not kill the production worker. Reproduce with `make checkpoint/keeper_test`
and `timeout 25 checkpoint/keeper_test` on a GPU host with sufficient space.

The first cancellation experiment found a missing-field error on ordinary Pod
updates. The device policy now matches Pod creation and debug-container
updates separately. The original test Pod drained after the fix. Its lender
verified all 384 MiB. No tracking finalizer was removed manually.
`bash tests/admission_checks.sh` tests server dry runs, including ordinary
updates and resident Deployments. Go tests check rejection on unavailable
telemetry and owner lookup, stale identities and service-account routes.
Both live webhooks had failurePolicy Fail and CA bundles. We did not take the
production webhook offline or attempt to gain unauthorized device access.

All six health rules passed synthetic healthy and fault cases in promtool
3.1.0. Prometheus loaded the rules and reported healthy evaluations. All 30
dashboard queries succeeded through Grafana. Alertmanager's only receiver
discards notifications. The dashboard and Prometheus show local alert state.

The clean retry used one disposable lender and two distinct borrowers via
`bash tests/live_recovery.sh`. A foreground cancellation restored the lender
in 87.1 ms after the borrowing Pod exited. Another borrower ran into its
15-second deadline. Kubernetes reported DeadlineExceeded and the keeper
restored the same lender in 118.2 ms. The lender verified all 402653184
bytes after both cycles. The initial 10 GiB registration on the new tmpfs
volume took 3867 ms, compared with 2531 ms in the earlier anonymous-memory
run. These are separate cold starts. The warm restores reused the pool.

### Live sampling overlap

[Six paired runs](aligned-benchmark.jsonl) with
`python3 tests/live_bench.py --aligned` used the controller cgroup's CPU
counter to distinguish quiet intervals from active sampling. Each pair ran
both encoders plus inference and image handling concurrently. The six overlap
windows include the start and tail of three controller polls. Treat these as
a small diagnostic sample. The counter includes all controller activity.
Median CPU time was 0 ms between polls and 121 ms in overlap windows.

| Workload | Between polls, ms | Overlapping, ms | Median change |
|---|---:|---:|---:|
| Qwen | 13.13 | 13.05 | −0.6% |
| Winnow | 46.25 | 48.99 | +5.9% |
| Image handling | 123.16 | 125.43 | +1.8% |
| Plex | 607.80 | 609.75 | +0.3% |
| Jellyfin | 574.02 | 586.67 | +2.2% |

Winnow showed the largest relative difference. The adapter launches a new
Python process for each request. This test cannot separate CPU scheduling,
interpreter startup and inference. It does not establish a causal effect or
a sustained slowdown. Requests to a parked model may wait for a complete
borrower run or time out, which is a much larger latency risk.

### Full synthetic image and unschedulable Job

One approved full image test used the installed MistRunner, a temporary
directory and a generated 768 × 512 RGB gradient. The prompt was
"a synthetic color gradient". A 9700 MiB managed Job held a timed reservation
during the call in the existing image-protection container. The normal
five-step low-VRAM configuration defaults to generating 50 class images.
The test did not change any model settings. No customer data, application
keys or persisted API Jobs were used.

GRM freed 8930 MiB in 540.9 ms, leaving 11744 MiB free. The model reached
100% sampled GPU utilization but exceeded the test's 80-second bound.
The runner reported PermissionError during process-group cleanup. This is
an incomplete full-model test, not a successful output verification. No
CUDA allocation failure was reported. The reservation was removed, the
temporary directory disappeared and the synthetic process exited. No
second run or security exception was made. JEV was parked from 21:43:19
to 21:44:45 UTC. Restoring both processes took 490.1 ms. The original PIDs
remained, both inference checks passed and the image readiness endpoint
returned 200. Use a disposable worker with reliable process cleanup before
attempting a longer test.

The separate gpu-no-start-wwv88 Job requested a deliberately absent
node label. The controller released it, the Pod remained Pending without
a node, and Kubernetes terminated the Job with DeadlineExceeded. The test
removed its own Job. The queue was empty and no checkpoint was outstanding.

### Full synthetic MIST retry with the normal runner timeout

The longer run on 21 December 2026 completed in 202.012 seconds. It used
the installed runner's unchanged 1800-second timeout, a 300-second GRM
reservation and the same synthetic gradient and prompt as the first attempt.
The first 80 seconds had been insufficient for reference generation alone.
All 50 reference images were present at 150 seconds. The fifth-step PNG
passed finalization, retained 768 × 512 dimensions and had a maximum
absolute channel difference of 5 against the allowed 16.

GRM parked JEV at 21:48:56 UTC and restored it at 21:52:24 UTC. Parking
freed 8930 MiB in 498.1 ms. Restoration took 479.2 ms. Both original model
PIDs survived and both inference probes passed. Image readiness returned
HTTP 200. The temporary image directory and reservation were removed.
This exercise used an explicit reservation and the installed runner inside
the image service. It did not test automatic reservation from an API request
or re-exercise the earlier timeout cleanup error.
