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
