# GPU residency manager

GPU admission and a suspended Job queue for one Linux k3s node, plus an
isolated CUDA checkpoint benchmark. [Rollout plan](docs/plan.md) ·
[Hardware test results](docs/validation.md)

## Submit GPU work

Use [the complete Job](examples/gpu-check.yaml) as a template. Replace the
image with a digest, command, resource limits and peak VRAM estimate. A
[CUDA readback example](examples/cuda-check.yaml) uses a digest-pinned PyTorch image.

```sh
kubectl create -f examples/gpu-check.yaml
kubectl -n gpu-batch get jobs,pods -w
# Use the generated Job name
kubectl -n gpu-batch logs job/<name>
```

Submit suspended, single-worker Jobs in gpu-batch. The live controller polls
about every 20 seconds. It checks the queue head against fresh telemetry,
the four Ready resident Pods and one free slot, then samples free VRAM again
before patching the Job. It rechecks capacity at Pod admission. Only GRM can
release these Jobs. Set zero retries and a 1–3600 second TTL for Kubernetes cleanup.
Omit activeDeadlineSeconds to use the runtime policy, or request a shorter
deadline. GRM sets any required deadline atomically when releasing the Job. Suspended time is unbounded. When the head lacks memory, an explicitly bounded job of up to 120 seconds can use spare capacity. After five minutes of waiting the head gets a full idle interval before another backfill. Workers that never start are given a five-minute startup limit. Cancel with
`kubectl -n gpu-batch delete job <name>`.

On spare VRAM, jobs default to no deadline. When GRM parks a GPU workload,
it caps the borrower using GRM_RUNTIME_LIMITS. For example,
`{"*":{"borrow":300},"example":{"borrow":1800}}` allows thirty minutes
of borrowing for the example submitter and five minutes otherwise. Set an
optional positive `max` in the same entry to cap ordinary jobs too. Values
are in seconds. A shorter requested runtime wins. The cluster must enforce
the gpu.homelab/submitter label for personal submissions. Existing running
jobs keep their release deadlines. Manual cancellation works in either mode.

The gate checks explicit GPU allocations, NVIDIA runtime, device paths and
visible-device environment requests. Utility pods in monitoring and
kube-system are exempt from the latter checks. Interactive clients require configured scheduling gates. ARC uses the managed batch queue. Treat host access,
privileged workloads and device access implicit in images or runtime defaults
as trusted. Estimates cannot prevent a process from consuming excess VRAM.

## Automatic offload

The controller considers parking for VRAM or ordinary slot pressure. With the ordinary slot occupied, only the extra workload can lend the standby slot. See [operating notes](docs/parking.md) and the
[6 GiB validation Job](examples/offload-check.yaml). Running this example
can pause a resident workload if parking is required.

## Check the node

Run on the GPU host as an ordinary user with access to its Kubernetes context,
host process cgroups and NVIDIA tools. The installed homelab command is
`~/.local/bin/grm`. To rebuild, use Go 1.23 or newer and Make.

```sh
make
./grm
./grm --request-mib 512
./grm --samples 0 --interval 15s
./grm --json
```

A one-shot run reads nodes, active Pods and labelled Jobs through kubectl,
then samples NVIDIA's CLI and resolves compute processes through /proc.
It writes nothing to Kubernetes. No probe, Job, pinned buffer or background
service is started. Watch mode polls until Ctrl+C. A failed sample resets
the quiet timer. Use finite samples for scripts that should fail on an error.

A slot is a Kubernetes device-plugin allocation. It does not represent a
fixed share of physical VRAM. Four residents share the card
with one ordinary slot and one checkpoint borrower slot.
Offloading a process does not return the Pod's slot. The preview deducts
a global 1536 MiB reserve from measured free memory. The controller reads
GRM_RESIDENTS as a JSON map of namespace/deployment to GPU container for
admission and readiness checks. No application has a growth reservation.
Additional allocations after admission can still exhaust shared VRAM.
Compute, encode and decode utilisation are sampled across the whole card.
Brief activity may go unseen. The CLI cannot initiate a checkpoint.

## Controller configuration and status

The chart sets GRM_DEVICE_MIB to the total memory reported by the driver
and GRM_RESERVE_MIB to the headroom required at release. The personal CLI
profile and both admission paths use the same ceiling. GRM_POD_CLIENTS
binds interactive namespaces to authorized submitter service accounts.
Update the profile when replacing the GPU.

The status service on port 9837 exposes GET /status for queue decisions
and observed worker usage by UID. GET /preview?mib=N checks a hypothetical
request against the same controller policy. Results expire after 45 seconds.
The webhook readiness endpoint reports admission availability. Check
grm_scheduler_ready, grm_keeper_up and the sample timestamp separately
before releasing work. Compare grm_job_request_bytes and grm_job_observed_bytes
for active jobs. A zero sample can miss brief peaks.

## Queue preview

Use `--request-mib` to test a single hypothetical job without creating it.
The live preview reads Jobs matching `gpu.homelab/managed=true` in
gpu-batch. For example, these fields describe a suspended Job.

```yaml
metadata:
  labels:
    gpu.homelab/managed: "true"
  annotations:
    gpu.homelab/vram-mib: "1024"
    gpu.homelab/priority: normal
spec:
  suspend: true
  parallelism: 1
  completions: 1
```

The template must request one GPU. GPU init containers are unsupported.
High priority comes first, then normal, then low. Ties use creation time
and name. The head gets first refusal. Only short, bounded work can backfill.
A running or draining Job normally blocks another release. An eligible
lower-priority lender can temporarily make room for a bounded borrower. Terminal Jobs are ignored. Estimates are caller
supplied. The CLI reads the controller decision via the Kubernetes API and never releases Jobs. The local process and Job list is a separate hardware sample. Use grm-batch for personal submissions and status.

## Reproduce the tests

```sh
make test
python3 tests/summarize.py docs/benchmark-512.csv
python3 tests/summarize.py docs/benchmark-pair-512.csv
```

The Go tests use fixtures and the race detector. To run the GPU benchmark
use Linux, a C compiler, CUDA 13.5 headers, a driver exporting
cuCheckpointOperationComplete, the CUDA driver linker library and one visible
GPU. Set CUDA_INC to the directory containing cuda.h if installed elsewhere.
This test consumes actual GPU resources. Only run with spare capacity and
no critical GPU work. For the defaults allow at least 3 GiB free VRAM and
several GiB of available RAM. Concurrent allocations can change headroom.

```sh
make checkpoint/bench
timeout 120 ./checkpoint/bench 512 1 > single.csv &&
  python3 tests/summarize.py single.csv
timeout 120 ./checkpoint/bench 512 2 > pair.csv &&
  python3 tests/summarize.py pair.csv
```

Use only data from a successful exit with the final verified_bytes message.
The CSV column worker_mib means total payload across the worker group. The
parent allocates one reusable pinned pool for the run. Its children have
different patterns and change them on every round. The parent locks the
group, checkpoints each child, measures free memory, writes a competing
allocation, releases it and restores the group in reverse order. Every child
checks every byte after each restore. This benchmark can target only its
own disposable children. It is not a production recovery mechanism.

## Live controller

[GPU Residency on Grafana](https://grafana.lab/d/gpu-residency/gpu-residency)
uses the homelab repository's `helm/grm-observer` chart. Argo CD reconciles
the dashboard ConfigMap, PodMonitor, controller and node worker.
The Prometheus endpoint serves cached measurements. The observer uses
kubectl and NVIDIA tools every 20 seconds. Failed samples clear the cache
and report grm_sample_success=0. The dashboard also checks sample freshness.
A missing next-job series is expected when no managed Job is waiting.

To run the same exporter locally on the node without deploying it:

```sh
./grm --listen=127.0.0.1:9837 --interval=20s
```

`./build-image.sh` builds the observer with rootless Podman. It includes only
the Go binary and a checksum-verified kubectl on a pinned Debian base.
The chart supplies its service account and projected token path. It grants
cluster-wide node and Pod listing, owner lookups and a gpu-batch Job patch role and uses host PID visibility to
attribute CUDA processes. This is a trusted monitor with direct NVIDIA device
visibility, outside slot accounting. The utility setting is not an isolation
boundary. There is no checkpoint code in the observer image. The application
does not call the CUDA compute or checkpoint APIs. The host and API addresses
in the chart are specific to this cluster.

## Disposable model test

On a host with NVIDIA CDI and rootless Podman, provide the same Qwen weights
used by JEV. The script mounts the GGUF read-only into an isolated container
using a pinned llama.cpp image, without a vault mount or external networking.
Run during a quiet period. The 2700 MiB preflight is specific to this test.
It cannot guarantee memory availability after launch.

```sh
export CUDA_INC=/usr/local/cuda/include
checkpoint/run-replica.sh /path/to/qwen.gguf > replica.csv &&
  python3 tests/summarize.py replica.csv
```

The server uses a 1024-token context, one slot and four requested GPU layers.
Each restore must answer a fresh arithmetic prompt. The final cycle sends an
extra request during suspension and holds a 256 MiB competing allocation for
one second. The harness only checkpoints its disposable child process.

## Recovery experiments

[Measured results and limits](docs/recovery.md) ·
[Two-worker data](docs/recovery-synthetic.csv) · [Qwen data](docs/recovery-qwen.csv)

These are fault-injection fixtures. They create and kill only their own test
processes. Use the same prerequisites and quiet GPU conditions as the other
benchmarks. Never run the replica executable outside its isolated container.

```sh
make recovery
checkpoint/run-replica.sh /path/to/qwen.gguf --recover
checkpoint/run-replica.sh /path/to/qwen.gguf --target-exit
```

The first command exercises independent scheduler, competing job, CUDA helper
and supervisor processes. The second kills the CUDA helper after checkpointing
a real llama-server child. The third also terminates the model server and
checks that the supervisor skips restoration. Only accept results from a
successful exit. None of these tests change the deployed observer or enable
Kubernetes admission.
