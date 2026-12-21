# Checkpoint recovery experiments

Tested on the homelab RTX 4070, driver 620.73.04, on 21 December 2026.
The live observer remained read-only. The experiments used disposable targets.

## What survives a helper crash?

The supervisor owns anonymous shared RAM. A CUDA helper registers the
mapping with the driver, locks the target and copies its CUDA state into
the mapping. Only after cuCheckpointOperationComplete returns successfully
does the helper publish the saved length. A killed helper loses its CUDA
registration. The supervisor retains the bytes, so it or another helper can
register the mapping again and restore the same process.

The synthetic harness inspects each surviving process's CUDA state. It
restores checkpointed members in reverse order, leaves running members alone,
and unlocks locked members only after every member has usable state. The
tests inject faults between completed driver operations. There is no
validated recovery path for a crash inside a driver call, an in-progress
copy, the gap before publication, a failed CUDA state, a dead supervisor or
a lost Pod. The harness exits on unexpected failures. Its error handling
must not be used against production workloads.

## Two synthetic workers

[Raw results](recovery-synthetic.csv). Both workers lived through ten rounds,
with 96 and 160 MiB of changing test data. They checked every restored byte
after every round, totalling 2.5 GiB. The two saved mappings occupied 560 MiB
in one shared 768 MiB arena. The supervisor used a private socketpair to
coordinate a scheduler stand-in, a competing CUDA worker and a helper.
The local competing worker consumed 128 MiB. These were Linux processes,
not Kubernetes Jobs.

| Fault or control | Outcome | Recovery ms |
|---|---|---:|
| Normal completion | Group restored | 142.2 |
| Scheduler killed while job active | Detected disconnect, terminated and reaped job, restored group | 152.9 |
| Job failed | Confirmed exit then restored | 142.9 |
| Job exceeded test deadline | Killed and reaped job then restored | 147.1 |
| Helper killed after first lock | Replaced helper, released lock | 253.8 |
| Helper killed after first save | Restored one member and unlocked both | 329.9 |
| Helper killed after both saves | Restored both members | 398.6 |
| Helper killed after first restore | Restored remaining member | 321.9 |
| Helper killed after both restores | Released both locks | 249.6 |
| Subsequent normal completion | Reused same arena | 142.7 |

Times start after job cleanup, or immediately before killing the helper.
They exclude validation, scheduler disconnect detection and the competing
job's runtime. Only one measurement per fault was recorded.

The host rejected a sibling helper's first checkpoint with CUDA error 304.
Synthetic workers explicitly allow their parent process tree via
PR_SET_PTRACER in this fixture only. Host ptrace settings stayed unchanged.
A disconnected scheduler does not prove that a Kubernetes Pod has stopped.
The eventual admission controller must check the actual competing Pod UID,
termination and available VRAM before restoring.

## Disposable Qwen failover

[Three consecutive trials](recovery-qwen.csv). The container supervisor ran
as PID 1, adopted the unmodified llama-server when its parent helper was
killed and verified it was still a live child. No application ptrace opt-in
was used in this test. A read-only GGUF and the same image digest as JEV
were used with four requested GPU layers, a 1024-token context and one slot.
The container used no external network, host PID namespace or added
capabilities. All three trials recovered the original process, with fresh
synthetic requests before, during and after parking.

| Median measurement | Result |
|---|---:|
| Checkpoint after registration | 56.2 ms |
| Helper death through supervisor registration | 290.3 ms |
| CUDA restore and unlock | 91.6 ms |
| Request submitted during deliberate one-second suspension | 1294.3 ms |
| Fresh request after recovery | 154.9 ms |

Each checkpoint used 656 MiB of the 1 GiB mapping and freed 661.1 MiB of
device memory. The waiting request began after takeover and while 256 MiB
was allocated to competing work. The wait is not part of the restore time.
In a separate target-exit test, the supervisor killed its adopted child,
confirmed exit via waitid and waitpid, then discarded the checkpoint without
calling CUDA restore. This covers child exit, not arbitrary PID reuse across
Kubernetes containers.

## Deployment implications before the live rollout

See [current behavior](parking.md) and [later live results](validation.md) for the deployed node worker.

A small supervisor in the target's process tree is promising for opt-in
workloads. An independent cluster observer cannot assume the same access.
Keep all existing services protected. A full-size JEV pair, container
replacement, cross-Pod identity checks, concurrent activity and loss of
the RAM owner remain untested. The next deployment step should use spare
capacity only and leave checkpoint-based admission disabled.

Post-test verification found both original JEV CUDA process IDs unchanged,
all four GPU Pods Ready with zero restarts, both live inference probes
successful and the Grafana observer reporting successful samples.
