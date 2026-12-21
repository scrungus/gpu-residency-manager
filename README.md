# GPU residency manager

A read-only GPU monitor and Job preview for a single Linux k3s node, plus an
isolated CUDA checkpoint benchmark. [Rollout plan](docs/plan.md) ·
[Hardware test results](docs/validation.md)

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
fixed share of physical VRAM. At four of four slots, even a tiny Job waits.
Offloading a process does not return the Pod's slot. The preview deducts
1536 MiB of VRAM headroom. This is an initial policy, not an isolation boundary.
Compute, encode and decode utilisation are sampled across the whole card.
Brief activity may go unseen. All current Pods stay protected.

## Queue preview

Use `--request-mib` to test a single hypothetical job without creating it.
The live preview reads Jobs matching `gpu.homelab/managed=true` in any
namespace. For example, these fields describe a suspended Job.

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
and name. Only the first Job is assessed. A running or draining managed
Job blocks another preview. Terminal Jobs are ignored. Estimates are caller
supplied. This is not admission enforcement. No Job is unsuspended.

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

## Live observer

[GPU Residency on Grafana](https://grafana.lab/d/gpu-residency/gpu-residency)
uses the homelab repository's `helm/grm-observer` chart. Argo CD reconciles
the dashboard ConfigMap, PodMonitor and single observer Deployment.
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
cluster-wide list on nodes, Pods and Jobs and uses host PID visibility to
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
