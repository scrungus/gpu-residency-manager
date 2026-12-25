# Automatic checkpointing on the homelab GPU

As of 21 December 2026 the admission controller delegates CUDA operations
to a single grm-keeper worker on the GPU node. Existing applications run
unchanged with their normal container security settings. The worker can
checkpoint a group of CUDA processes in one Kubernetes Pod without model
or executable names. It cannot move arbitrary graphics, NVENC or NVDEC
state. Application and driver compatibility still need testing.

## Submit work

Use `kubectl create -f examples/offload-check.yaml` for a full readback test.
It temporarily uses 6 GiB plus a CUDA context. The scheduler reserves an
estimate of 7000 MiB. The Job writes a known byte across the allocation and
checks every 64 MiB chunk. Queue ordinary jobs the same way, adjusting the
image digest, peak estimate, command and limits.

If the estimate fits in spare VRAM, this check never exercises the keeper.
To verify recovery during an agreed idle window, run
`bash tests/live_recovery.sh` on the GPU host. It checks the exact lender
Pod, both borrower UIDs, restoration and the complete 384 MiB readback.
Run `bash tests/live_no_start.sh` separately to verify the five-minute GRM
startup timeout. Both exercises require an empty queue and an idle worker
slot. They leave other users' retained Job records alone.

Small jobs use spare memory first. Managed gpu-batch Jobs and enrolled
interactive Pods can trigger parking. After at least 60 seconds of sampled inactivity, the controller
can choose one eligible GPU Pod if it would make the Job fit. It requires
four Ready resident allocations and a spare time slice. Sampling normally
runs every 20 seconds and can miss activity between observations. Application
requests during parking can stall for the full Job duration or time out.
The configured borrowing deadline excludes queue time. GRM renews the keeper lease for the active Job UID and its draining workers. The six-minute recovery watchdog still applies if the observer disappears. Stuck termination, loss
of telemetry or insufficient restore memory can extend the outage.

The live GitOps chart sets `offloadResidents: ["*"]` to consider every
Ready GPU allocation. This covers Plex, Jellyfin, image protection, JEV,
notebooks, ARC and managed Jobs. Selection uses the smallest sufficient
CUDA group, breaking ties by Pod UID. A Pod must be at least 60 seconds
old. GRM considers groups of 1–32 observed CUDA processes regardless of application. Pure video engines and processes
outside allocated Pods are excluded. There is one outstanding checkpoint.

A sixth logical slot allows an idle fifth user to retain its allocation.
When a managed Job is running, only that Job can lend to a higher-priority
queued Job, subject to the lender having the borrower's entire deadline
plus 30 seconds remaining. Kubernetes keeps charging the lender's clock.
Check the projected spare memory before a live test. A fifth allocation can
require parking even when both jobs fit in memory. Require a matching park
and restore record. Create examples/lender.yaml first. Once it is Running,
create examples/borrower.yaml. Check both Job logs and the worker log.

The worker verifies a Pod UID against NVML and Linux cgroups, opens pidfds,
locks the group, checkpoints into one 10 GiB pinned allocation and restores
in reverse order before unlocking. The worker retains the pool for 30 idle
minutes. The CUDA context itself consumes about 154 MiB on this driver.
The controller rechecks telemetry and the Job UID before release. Only the
selected Job gets temporary credit for parked capacity. The controller
polls every four seconds plus collection time while parked and restores once the borrower
is terminal or deleted and its Pods have exited.

## Build and trust boundary

Build the Go controller with `./build-image.sh`. Build the worker on Linux
with CUDA 13.5 headers and driver libraries. Validation used headers from
nvidia-cuda-runtime 13.5.76 and nvidia-nvml-dev 13.5.79.

```sh
make CUDA_INC=/path/to/nvidia/cu13/include checkpoint/keeper
podman build -f Keeperfile -t localhost/grm-keeper .
```

The separate worker has a read-only root filesystem, default seccomp,
no API token and deny-all networking. For cross-UID CUDA operations it
runs as UID 0 with host PID visibility, SYS_PTRACE, DAC_OVERRIDE and an
unconfined AppArmor profile. These are powerful node permissions. Keep
host mounts restricted to trusted administrators. Only UID 54321 can issue
requests over the local socket. There is no remote checkpoint endpoint.

Controller restarts preserve the worker and its pool. The worker has a
360-second fallback restore if enough GPU memory is available.
A completed checkpoint can survive a keeper container restart within the
same Pod. The controller and keeper have separate lifetimes. A tmpfs file
holds CUDA bytes and a journal identifies the original container and process
start time for every saved range. A nonblocking file lock serializes worker
ownership. Lost Pod storage or an incomplete journal requires manual recovery.
Never clear a live checkpoint. Follow
the homelab chart README for incident response. No forced worker death
or driver failure was tested against production.

## Direct GPU Pods

A trusted direct client can request a single GPU. The admission policy adds
`gpu.homelab/capacity` before scheduling. The validating webhook checks
the submitting identity, explicit slot and gate. The observer queues eligible
Pods alongside suspended Jobs by priority and age, excluding Pods with any
additional gate. Do not bind Pods directly. Only GRM may remove its gate.

Set GRM_POD_CLIENTS to comma-separated namespace:serviceaccount pairs. Provision
the matching mutation policy, update protection and namespace-scoped get/patch
permissions before enabling a client. Preserve the normal resident and
gpu-batch paths. ARC submits managed Jobs. Direct requests default to 1024 MiB. The gpu.homelab/vram-mib annotation can raise the estimate.
This is admission accounting, not a hard memory limit.

The Pod UID is the checkpoint ticket. Revalidate the UID, resource version,
estimate, pending state and gate before release. A still-gated or deleted
borrower cannot hold the lease after a failed release. After release, retain
the lease through scheduling, running and termination until the original UID
is terminal or absent. The keeper accepts renewal only for the current target
and ticket. If contact is lost the six-minute recovery watchdog still applies
when memory permits. A restarting keeper grants at least one minute for the
observer to reconnect. Unbounded requests cannot borrow from deadline-bound
Jobs. A notebook may pause a service for its lifetime. An interactive loan lasting
30 minutes triggers an operator warning. Stop unused notebooks
and monitor grm_gated_pods, grm_pod_lease and grm_restore_pending. Drain all
borrowers before changing the keeper or disabling a namespace.
