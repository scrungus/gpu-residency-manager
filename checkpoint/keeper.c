// Local GRM worker. Accept Pod UIDs only and resolve compute clients via NVML.
#define _GNU_SOURCE
#include <cuda.h>
#include <errno.h>
#include <fcntl.h>
#include <nvml.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>
#define M (1024UL * 1024)
#include <linux/magic.h>
#include <sys/file.h>
#include <sys/vfs.h>
#ifdef GRM_TEST_CHILD
#define CAP (512 * M)
#define STATE "."
#define MARK "active"
#else
#define CAP (10240 * M)
#define STATE "/checkpoint"
#define MARK "/run/grm/active"
#endif
#define DATA STATE "/data"
#define RECORD STATE "/record"
static const struct sockaddr_un addr = {.sun_family = AF_UNIX,
                                        .sun_path = "/run/grm/keeper.sock"};
static char *pool;
static char ticket[37] = "idle";
static double since, last;
static size_t need;
static int ready;
static struct worker {
  int pid, fd;
  size_t off, len;
  unsigned long long start;
  char container[65];
} w[32];
static int count;
static char target[37];
static volatile sig_atomic_t stopping;
static double now(void) {
  struct timespec ts;
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return ts.tv_sec + 1e-9 * ts.tv_nsec;
}
static void die(const char *why) {
  fprintf(stderr, "keeper fatal: %s\n", why);
  _exit(1);
}
static int ok(CUresult e, const char *op) {
  if (!e)
    return 1;
  fprintf(stderr, "keeper %s error %d\n", op, e);
  return 0;
}
#define OK(call) ok((call), #call)
static size_t avail(void) {
  size_t f, t;
  return OK(cuMemGetInfo(&f, &t)) ? f : 0;
}
static int allocate(int reuse) {
  if (pool)
    return 1;
  FILE *f = fopen("/proc/meminfo", "r");
  char line[160];
  unsigned long kb = 0;
  if (!f)
    return 0;
  while (fgets(line, sizeof line, f))
    if (sscanf(line, "MemAvailable: %lu", &kb) == 1)
      break;
  fclose(f);
  if (!reuse && kb < (CAP + 12288 * M) / 1024)
    return 0;
  double t = now();
  if (!ready) {
    CUcontext ctx;
    if (!OK(cuInit(0)) || !OK(cuDevicePrimaryCtxRetain(&ctx, 0)) ||
        !OK(cuCtxSetCurrent(ctx)))
      return 0;
    ready = 1;
  }
  struct statfs fs;
  if (statfs(STATE, &fs) || fs.f_type != TMPFS_MAGIC)
    die("checkpoint volume must be tmpfs");
  int fd = open(
      DATA, O_RDWR | O_NOFOLLOW | O_CLOEXEC | (reuse ? 0 : O_CREAT | O_TRUNC),
      0600);
  struct stat st;
  if (fd < 0 || (!reuse && ftruncate(fd, CAP)) || fstat(fd, &st) ||
      st.st_size != CAP)
    die("checkpoint backing unavailable");
  void *p = mmap(NULL, CAP, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
  close(fd);
  if (p == MAP_FAILED)
    return 0;
  madvise(p, CAP, MADV_DONTDUMP);
  if (!OK(cuMemHostRegister(p, CAP, 0))) {
    munmap(p, CAP);
    return 0;
  }
  pool = p;
  fprintf(stderr, "keeper pinned_mib=%lu setup_ms=%.1f\n", CAP / M,
          1000 * (now() - t));
  return 1;
}
static int alive(int i) {
  struct pollfd p = {w[i].fd, POLLIN, 0};
  return w[i].fd >= 0 && poll(&p, 1, 0) == 0;
}
static void clear(void) {
  for (int i = 0; i < count; i++) {
    if (w[i].fd >= 0)
      close(w[i].fd);
    w[i] = (struct worker){.fd = -1};
  }
}

static int uuid(const char *s) {
  return strlen(s) == 36 && strspn(s, "0123456789abcdef-") == 36 &&
         s[8] == '-' && s[13] == '-' && s[18] == '-' && s[23] == '-';
}
// Verify the process creation time as well as the Pod and container.
static unsigned long long started(int pid) {
  char path[64], buf[4096];
  snprintf(path, sizeof path, "/proc/%d/stat", pid);
  FILE *f = fopen(path, "r");
  if (!f)
    return 0;
  size_t n = fread(buf, 1, sizeof buf - 1, f);
  fclose(f);
  buf[n] = 0;
  char *end = strrchr(buf, ')');
  if (!end)
    return 0;
  char *save = NULL, *t = strtok_r(end + 1, " ", &save);
  for (int field = 3; field < 22 && t; field++)
    t = strtok_r(NULL, " ", &save);
  return t ? strtoull(t, NULL, 10) : 0;
}
#ifdef GRM_TEST_CHILD
static pid_t child_only;
#endif
static int member(int pid, const char *uid, char *container) {
#ifdef GRM_TEST_CHILD
  (void)uid;
  if (container)
    memset(container, 0, 65);
  return pid == child_only;
#else
  char path[80], line[1024], key[64];
  snprintf(path, sizeof path, "/proc/%d/cgroup", pid);
  snprintf(key, sizeof key, "-pod%s.slice/cri-containerd-", uid);
  for (char *p = key + 4; p < key + 40; p++)
    if (*p == '-')
      *p = '_';
  FILE *f = fopen(path, "r");
  if (!f)
    return 0;
  int match = fgets(line, sizeof line, f) && strstr(line, "kubepods") &&
              strstr(line, key);
  fclose(f);
  if (!match)
    return 0;
  char *id = strstr(line, key) + strlen(key);
  if (strspn(id, "0123456789abcdef") != 64 || strncmp(id + 64, ".scope", 6))
    return 0;
  if (container) {
    memcpy(container, id, 64);
    container[64] = 0;
  }
  return 1;
#endif
}
static int identify(const char *uid) {
  nvmlDevice_t dev;
  nvmlProcessInfo_t procs[128];
  unsigned n = 128;
  count = 0;
  if (nvmlDeviceGetHandleByIndex(0, &dev) != NVML_SUCCESS ||
      nvmlDeviceGetComputeRunningProcesses(dev, &n, procs) != NVML_SUCCESS)
    return 0;
  for (unsigned j = 0; j < n; j++) {
    int pid = procs[j].pid;
    if (pid <= 1 || pid == getpid() || !member(pid, uid, NULL))
      continue;
    if (count >= 32)
      return 0;
    int fd = syscall(SYS_pidfd_open, pid, 0);
    if (fd < 0)
      return 0;
    int i = count++;
    w[i] = (struct worker){.pid = pid, .fd = fd};
    CUprocessState state;
    if (!alive(i) || !member(pid, uid, w[i].container) ||
        !(w[i].start = started(pid)) ||
        !OK(cuCheckpointProcessGetState(pid, &state)) ||
        state != CU_PROCESS_STATE_RUNNING)
      return 0;
  }
  return count > 0;
}
// The journal is published only after every CUDA copy has completed.
// The memory volume survives a container restart within the same Pod.
struct journal {
  char ticket[37], target[37];
  double since;
  size_t need;
  int count;
  struct worker entries[32];
};
static void publish(void) {
  struct journal j = {.since = since, .need = need, .count = count};
  memcpy(j.ticket, ticket, 37);
  memcpy(j.target, target, 37);
  memcpy(j.entries, w, sizeof w);
  int fd = open(RECORD ".tmp", O_WRONLY | O_CREAT | O_TRUNC | O_NOFOLLOW, 0600);
  if (fd < 0 || write(fd, &j, sizeof j) != sizeof j || fsync(fd) || close(fd) ||
      rename(RECORD ".tmp", RECORD))
    die("checkpoint publication");
}
static void resume_checkpoint(void) {
  FILE *mark = fopen(MARK, "r");
  if (!mark) {
    if (errno != ENOENT)
      die("cannot inspect marker");
    unlink(RECORD);
    unlink(DATA);
    return;
  }
  char uid[37], job[37];
  if (fscanf(mark, "%36s %36s", uid, job) != 2 || !uuid(uid) || !uuid(job))
    die("invalid marker");
  fclose(mark);
  struct journal j;
  int fd = open(RECORD, O_RDONLY | O_NOFOLLOW);
  if (fd < 0 || read(fd, &j, sizeof j) != sizeof j || close(fd) ||
      memcmp(uid, j.target, 37) || memcmp(job, j.ticket, 37) || j.count < 1 ||
      j.count > 32 || !j.need || j.need > 16384 * M || j.since <= 0 ||
      j.since > now())
    die("incomplete checkpoint; preserve marker");
  size_t end = 0;
  for (int i = 0; i < j.count; i++) {
    struct worker *p = &j.entries[i];
    if (p->pid <= 1 || !p->start || !p->len || p->off != end ||
        p->len > CAP - end)
      die("invalid checkpoint entry");
    end += p->len;
    p->fd = syscall(SYS_pidfd_open, p->pid, 0);
    if (p->fd < 0) {
      if (errno == ESRCH)
        continue;
      die("pidfd unavailable");
    }
    char id[65];
    if (started(p->pid) != p->start || !member(p->pid, uid, id) ||
        memcmp(id, p->container, 65))
      die("stale process identity");
  }
  if (!allocate(1))
    die("could not re-register checkpoint");
  memcpy(w, j.entries, sizeof w);
  count = j.count;
  // Allow the observer to reconnect before an old lease expires.
  since = j.since;
  if (now() - since > 300)
    since = now() - 300;
  need = j.need;
  memcpy(ticket, j.ticket, 37);
  memcpy(target, j.target, 37);
  fprintf(stderr, "keeper reattached ticket=%s workers=%d\n", ticket, count);
}
static void transfer(int i, CUcheckpointCustomStorageInfo *info, int restore) {
  if (!info || info->deviceCount != 1)
    die("unexpected device count");
  CUcheckpointCustomStoragePerDeviceData x = info->perDeviceData[0];
  struct worker *p = &w[i];
  if (!x.size || x.size > CAP - p->off)
    die("checkpoint exceeds pool");
  if (restore) {
    if (x.size != p->len ||
        !OK(cuMemcpyHtoDAsync(x.devPtr, pool + p->off, x.size, x.stream)))
      die("restore copy");
  } else {
    p->len = x.size;
    if (!OK(cuMemcpyDtoHAsync(pool + p->off, x.devPtr, x.size, x.stream)))
      die("checkpoint copy");
  }
  if (!OK(cuCheckpointOperationComplete(info->handle)))
    die("copy completion");
}
static void recover(int locked) {
  double t = now();
  for (int i = locked - 1; i >= 0; i--) {
    CUprocessState state;
    if (!alive(i))
      continue;
    if (!OK(cuCheckpointProcessGetState(w[i].pid, &state)))
      die("worker lost");
    if (state == CU_PROCESS_STATE_RUNNING) {
      close(w[i].fd);
      w[i].fd = -1;
      continue;
    }
    if (state == CU_PROCESS_STATE_LOCKED)
      continue;
    if (state != CU_PROCESS_STATE_CHECKPOINTED || !w[i].len)
      die("incomplete checkpoint");
    CUcheckpointCustomStorageInfo *info = NULL;
    CUcheckpointRestoreArgs a = {.customStorageInfo_out = &info};
    if (!OK(cuCheckpointProcessRestore(w[i].pid, &a)))
      die("driver restore");
    transfer(i, info, 1);
  }
  for (int i = 0; i < locked; i++)
    if (alive(i) && !OK(cuCheckpointProcessUnlock(w[i].pid, NULL)))
      die("unlock");
  fprintf(stderr, "keeper restored=%s workers=%d restore_ms=%.1f\n", ticket,
          locked, 1000 * (now() - t));
  clear();
  strcpy(ticket, "idle");
  if (unlink(MARK) && errno != ENOENT)
    die("marker cleanup");
  unlink(RECORD);
  last = now();
}
static void park(const char *uid, const char *id) {
  last = now();
  if (!allocate(0))
    return;
  double t = now();
  size_t before = avail();
  int locked = 0;
  if (!before || !identify(uid))
    goto fail;
  int mark = open(MARK, O_CREAT | O_EXCL | O_WRONLY, 0600);
  if (mark < 0)
    die("stale checkpoint marker");
  if (dprintf(mark, "%s %s\n", uid, id) < 0 || fsync(mark))
    die("checkpoint marker");
  close(mark);
  CUcheckpointLockArgs lock = {.timeoutMs = 2000};
  for (int i = 0; i < count; i++) {
    if (!alive(i) || !OK(cuCheckpointProcessLock(w[i].pid, &lock)))
      goto fail;
    locked++;
  }
  for (int i = 0; i < count; i++) {
    CUcheckpointCustomStorageInfo *info = NULL;
    CUcheckpointCheckpointArgs a = {.customStorageInfo_out = &info};
    if (i)
      w[i].off = w[i - 1].off + w[i - 1].len;
    if (!alive(i) || !OK(cuCheckpointProcessCheckpoint(w[i].pid, &a)))
      goto fail;
    transfer(i, info, 0);
  }
  size_t after = avail();
  if (after <= before)
    goto fail;
  size_t total = w[count - 1].off + w[count - 1].len;
  need = (after - before > total ? after - before : total) + 256 * M;
  since = now();
  strcpy(ticket, id);
  strcpy(target, uid);
  publish();
  fprintf(stderr, "keeper parked=%s saved_mib=%zu freed_mib=%zu park_ms=%.1f\n",
          ticket, (w[count - 1].off + w[count - 1].len) / M,
          (after - before) / M, 1000 * (since - t));
  return;
fail:
  recover(locked);
}
static void handle(int fd) {
  struct ucred cred;
  socklen_t len = sizeof cred;
  if (getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &cred, &len) || cred.uid != 54321)
    return;
  struct timeval timeout = {1, 0};
  setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof timeout);
  char buf[160] = {0};
  ssize_t n = recv(fd, buf, sizeof buf - 1, 0);
  if (n <= 0)
    return;
  char uid[40], op[16], id[40];
  if (sscanf(buf, "%39s %15s %39s", uid, op, id) != 3 || !uuid(uid))
    return;
  if (!strcmp(op, "park") && !stopping && !strcmp(ticket, "idle") && uuid(id) &&
      now() - last > 60)
    park(uid, id);
  // A Pod can outlive the Job deadline. Only its current controller lease
  // extends the watchdog. Preserve the original checkpoint journal.
  if (!strcmp(op, "renew") && !stopping && strcmp(ticket, "idle") &&
      !strcmp(ticket, id) && !strcmp(target, uid))
    since = now();
  if (!strcmp(op, "restore") && strcmp(ticket, "idle") && !strcmp(ticket, id) &&
      !strcmp(target, uid) && avail() >= need)
    recover(count);
  dprintf(fd, "%s %d %s\n", ticket, pool != NULL,
          strcmp(ticket, "idle") ? target : "-");
}
static void stop(int sig) {
  (void)sig;
  stopping = 1;
}
int main(void) {
  int lease = open("/run/grm/lease", O_CREAT | O_RDWR | O_NOFOLLOW, 0600);
  if (lease < 0 || flock(lease, LOCK_EX | LOCK_NB))
    die("exclusive worker lease unavailable");
  if (nvmlInit() != NVML_SUCCESS)
    die("NVML unavailable");
  resume_checkpoint();
  signal(SIGTERM, stop);
  signal(SIGINT, stop);
  signal(SIGPIPE, SIG_IGN);
  int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
  unlink(addr.sun_path);
  if (fd < 0 || bind(fd, (const struct sockaddr *)&addr, sizeof addr) ||
      chmod(addr.sun_path, 0666) || listen(fd, 4))
    die("socket");
  while (1) {
    if (stopping && !strcmp(ticket, "idle"))
      return 0;
    if (strcmp(ticket, "idle")) {
      int live = 0;
      for (int i = 0; i < count; i++)
        live += alive(i);
      if (!live) {
        clear();
        if (unlink(MARK) && errno != ENOENT)
          die("marker cleanup");
        unlink(RECORD);
        strcpy(ticket, "idle");
        last = now();
        continue;
      }
      if (now() - since > 360 && avail() >= need) {
        fprintf(stderr, "keeper watchdog\n");
        recover(count);
      }
    } else if (pool && last && now() - last > 1800) {
      if (OK(cuMemHostUnregister(pool))) {
        munmap(pool, CAP);
        unlink(DATA);
        pool = NULL;
      }
    }
    struct pollfd f = {fd, POLLIN, 0};
    if (poll(&f, 1, 500) > 0) {
      int c = accept(fd, NULL, NULL);
      if (c >= 0) {
        handle(c);
        close(c);
      }
    }
  }
}
