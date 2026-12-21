# Validation on homelab, 21 December 2026

Tested on one RTX 4070 with 12,282 MiB visible VRAM, Ubuntu kernel
7.0.0-48-generic, NVIDIA 620.73.04, CUDA headers 13.5.76, Go 1.26.8 and
k3s v1.37.4+k3s1. No live application was checkpointed.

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
