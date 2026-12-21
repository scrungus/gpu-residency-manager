# GPU residency manager rollout

Goal: make room for bounded batch work on one RTX 4070 while keeping existing
services responsive. Use one service, NVIDIA's driver and the existing k3s
cluster. No new scheduler, model runtime or external queue.

The [live admission and submission guide](../README.md) supersedes the original staging sequence below. Enforcement and all-user CUDA parking are live. See [measured performance, recovery and known gaps](validation.md). See [current operating notes](parking.md).

## 1. Observe without changing admission

- Map host CUDA PIDs to Pod UIDs using cgroups. Include GPU reservations
  even for services with no live CUDA process. Report unknown owners.
- Sample physical free memory separately from logical slots. A parked Pod
  still owns its slot. Track a continuous window of observed GPU inactivity.
  Missing data and gaps invalidate the window. No idle signal by itself
  establishes that an application is safe to stop.
- Preview one suspended Job at a time by priority then age. Default every
  existing Pod to protected. Prove the preview cannot change the cluster.
- Before continuous deployment, measure CPU, query load and request latency
  with and without monitoring. Establish a representative media transcode,
  image processing run and inference workload as the regression baseline.

## 2. Validate CUDA checkpoint storage

- First use only a child process of the benchmark. Compare default storage to
  one reusable pinned allocation on the same driver. Run competing work while
  the child is parked. Verify the child's memory after every restore, verify
  actual device bytes freed, and measure both directions independently.
- Next, test a disposable two-process replica of JEV using synthetic input,
  matching its driver, container isolation and process layout. Test timeouts,
  an in-flight request, process exit, controller failure, stale PIDs and
  partial group checkpoint failure. Measure cold load, warm latency, and
  restoration at full size. Do not infer these from a small transfer.
- Keep a pool owner alive independently of scheduling retries. Bind checkpoints
  to Pod UID, container ID and PID start time. Lock the whole group first,
  unwind on every failure, and keep reserved restore capacity. Losing the
  owner can lose the only copy. Until recovery is proven, restrict tests to
  disposable or explicitly restartable targets.
- Only then run a supervised JEV trial with a maintenance window, functional
  probes for both models, a recovery path and explicit approval. Never suspend
  Plex, Jellyfin, image protection, notebooks or unrecognised workloads.

## 3. Opt-in short Jobs

Keep existing Jobs unchanged. Start with a dedicated namespace and approved
single-Pod images. Validate GPU request, memory estimate, maximum runtime,
parallelism, retry and cleanup settings. A Job starts suspended. Reconcile
from Kubernetes on restart and allow one active managed Job. Acquire a lease
before changing residency. Recheck actual free VRAM immediately before
admission. Leave at least 1536 MiB free, increased if the baseline requires it.
If any check fails, leave the Job suspended. Estimates are not enforced limits.

A fifth logical device-plugin slot is needed with today's four reservations.
Restrict access before exposing that extra slot. Start in spare capacity only.
Add parking only when the previous phase passes. Allocate pinned memory in
reusable chunks on demand with a 16 GiB ceiling and 12 GiB host headroom.
Leave pinned allocation disabled in observe mode. Avoid permanent hugepage
reservations. Page-locked memory is unavailable to other host workloads.

Restore immediately after the competing Pod actually exits, including on
failure, deletion, cancellation and deadline. Handle a Job that never starts.
Never evict another workload to compensate for a failed restore. Alert, block
new work and retain the checkpoint. Start with a 60 s quiet interval and a
60 s minimum residence after restore. Waiting requests can still time out.
Do not enable parking for latency-sensitive deployments.

## 4. Enforcement and remaining hardening

Use Kubernetes admission policy and RBAC to restrict GPU Pods and Job updates,
including direct Pod creation, alternate controllers, runtime selection, device
mounts and privileged access. Exempt only audited workloads. Test bypasses and
fail-closed behaviour in an isolated namespace. A script checking a Job label
alone cannot enforce this. Keep the NVIDIA device plugin and default scheduler.

Stop rollout on regressions, loss of state or unbounded waiting. Disable
admission, restore parked workloads and confirm normal service before stopping
the pool owner or reverting any slot changes.
