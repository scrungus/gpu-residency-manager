// No external PID input. Only our disposable child may be checkpointed.
#define GRM_TEST_CHILD
#define main keeper_entry
#include "keeper.c"
#undef main
#include <assert.h>
#include <sys/prctl.h>

int main(void) {
  char name[] = "/dev/shm/grm-keeper-XXXXXX";
  assert(mkdtemp(name) && chdir(name) == 0);
  int done[2], resume[2], status;
  assert(pipe(done) == 0 && pipe(resume) == 0);
  pid_t parent = getpid();
  child_only = fork();
  assert(child_only >= 0);
  if (child_only == 0) {
    assert(prctl(PR_SET_PDEATHSIG, SIGKILL) == 0 && getppid() == parent);
    assert(prctl(PR_SET_PTRACER, parent) == 0);
    CUcontext ctx;
    CUdeviceptr data;
    assert(OK(cuInit(0)) && OK(cuDevicePrimaryCtxRetain(&ctx, 0)) &&
           OK(cuCtxSetCurrent(ctx)));
    assert(avail() > 2100 * M);
    assert(OK(cuMemAlloc(&data, 96 * M)) &&
           OK(cuMemsetD8(data, 0x56, 96 * M)) && OK(cuCtxSynchronize()));
    char c;
    assert(write(done[1], "r", 1) == 1 && read(resume[0], &c, 1) == 1);
    unsigned char *buf = malloc(M);
    for (size_t j = 0; j < 96; j++) {
      assert(OK(cuMemcpyDtoH(buf, data + j * M, M)));
      for (size_t k = 0; k < M; k++)
        assert(buf[k] == 0x56);
    }
    _exit(0);
  }
  char c;
  assert(read(done[0], &c, 1) == 1);
  pid_t original = fork();
  assert(original >= 0);
  if (!original) {
    assert(nvmlInit() == NVML_SUCCESS);
    park("11111111-1111-1111-1111-111111111111",
         "22222222-2222-2222-2222-222222222222");
    assert(count == 1 && strcmp(ticket, "idle"));
    assert(write(done[1], "p", 1) == 1);
    pause();
    _exit(2);
  }
  assert(read(done[0], &c, 1) == 1 && c == 'p');
  assert(kill(original, SIGKILL) == 0 &&
         waitpid(original, &status, 0) == original && WIFSIGNALED(status));
  pid_t stale = fork();
  assert(stale >= 0);
  if (!stale) {
    child_only = 0;
    resume_checkpoint();
    _exit(0);
  }
  assert(waitpid(stale, &status, 0) == stale && WIFEXITED(status) &&
         WEXITSTATUS(status) == 1);
  pid_t replacement = fork();
  assert(replacement >= 0);
  if (!replacement) {
    resume_checkpoint();
    assert(count == 1 && w[0].pid == child_only && avail() >= need);
    recover(count);
    _exit(0);
  }
  assert(waitpid(replacement, &status, 0) == replacement && WIFEXITED(status) &&
         !WEXITSTATUS(status));
  assert(write(resume[1], "r", 1) == 1 &&
         waitpid(child_only, &status, 0) == child_only && WIFEXITED(status) &&
         !WEXITSTATUS(status));
  assert(access(MARK, F_OK) && access(RECORD, F_OK) && unlink(DATA) == 0 &&
         chdir("/") == 0 && rmdir(name) == 0);
  puts("stale target rejected; fresh worker restored 100663296 verified bytes");
}
