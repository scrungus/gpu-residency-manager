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
