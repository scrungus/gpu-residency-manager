// Only run inside the isolated llama-server test container.
#define _GNU_SOURCE
#include <string.h>
#include <fcntl.h>
#include <sys/mman.h>
#include "trial.h"

static pid_t launch_probe(int round, int notify) {
    char id[12], fd[12];
    snprintf(fd,sizeof(fd),"%d",notify);
    snprintf(id,sizeof(id),"%d",round);
    pid_t pid=fork();
    CHECK(pid>=0);
    if(!pid) {
        execl("/usr/bin/python3","python3","-I","/probe.py",id,fd,(char *)NULL);
        _exit(127);
    }
    return pid;
}

static void join_probe(pid_t pid) {
    int status;
    CHECK(waitpid(pid,&status,0)==pid && WIFEXITED(status) && WEXITSTATUS(status)==0);
}

static pid_t waiting;
static void request_while_parked(void) {
    int sent[2], status;
    CHECK(pipe(sent)==0);
    waiting=launch_probe(7,sent[1]);
    close(sent[1]);
    char c;
    CHECK(read(sent[0],&c,1)==1);
    close(sent[0]);
    struct timespec delay={.tv_sec=1};
    CHECK(nanosleep(&delay,NULL)==0);
    CHECK(waitpid(waiting,&status,WNOHANG)==0);
    fprintf(stderr,"probe 7 still pending after 1s parked\n");
}

static pid_t start_server(int tied_to_parent) {
    pid_t parent=getpid(), pid=fork();
    CHECK(pid>=0);
    if(!pid) {
        if(tied_to_parent) CHECK(prctl(PR_SET_PDEATHSIG,SIGKILL)==0 && getppid()==parent);
        execl("/app/llama-server","llama-server","-m","/qwen.gguf",
              "--host","127.0.0.1","--port","18129","--no-webui","-ngl","4",
              "-c","1024","-np","1","-t","3",(char *)NULL);
        _exit(127);
    }
    return pid;
}

static void stop_server(pid_t pid) {
    int status;
    CHECK(kill(pid,SIGTERM)==0);
    CHECK(waitpid(pid,&status,0)==pid);
    CHECK(WIFEXITED(status) && WEXITSTATUS(status)==0);
}

// Only a completed CUDA operation can publish a restore record. This
// experimental failover assumes the worker remains inside the same PID namespace.
struct record {
    pid_t pid;
    size_t saved;
    size_t freed;
    double save_ms;
};

static void checkpoint_and_wait(int fd, struct pool pool) {
    pid_t pid=start_server(0);
    join_probe(launch_probe(0,-1));
    init();
    CUDA(cuMemHostRegister(pool.base,pool.capacity,0));
    size_t before=available();
    CHECK(before >= RESERVE);
    CUcheckpointLockArgs lock={.timeoutMs=3000};
    CUcheckpointCustomStorageInfo *info=NULL;
    CUcheckpointCheckpointArgs args={.customStorageInfo_out=&info};
    double t=ms();
    CUDA(cuCheckpointProcessLock(pid,&lock));
    CUDA(cuCheckpointProcessCheckpoint(pid,&args));
    transfer(info,&pool,0);
    double saved_ms=ms()-t;
    size_t parked=available();
    CHECK(parked>=before+256*M);
    struct record r={pid,pool.saved,parked-before,saved_ms};
    CHECK(write(fd,&r,sizeof(r))==sizeof(r));
    for(;;) pause();
}

static void recover_server(int target_exit) {
    // The container's PID 1 adopts the server if its immediate parent dies.
    // No application-side ptrace opt-in, elevated capabilities or host PID access.
    CHECK(getpid()==1);
    CHECK(prctl(PR_SET_CHILD_SUBREAPER,1)==0);
    struct pool pool={.capacity=1024*M};
    pool.base=mmap(NULL,pool.capacity,PROT_READ|PROT_WRITE,MAP_ANONYMOUS|MAP_SHARED,-1,0);
    CHECK(pool.base!=MAP_FAILED);
    int fd[2];
    CHECK(pipe2(fd,O_CLOEXEC)==0);
    pid_t helper=fork();
    CHECK(helper>=0);
    if(!helper) {
        close(fd[0]);
        checkpoint_and_wait(fd[1],pool);
        _exit(2);
    }
    close(fd[1]);
    struct record r;
    CHECK(read(fd[0],&r,sizeof(r))==sizeof(r));
    close(fd[0]);
    CHECK(r.pid>1 && r.saved && r.saved<=pool.capacity);
    pool.saved=r.saved;
    int status;
    double start=ms();
    CHECK(kill(helper,SIGKILL)==0);
    CHECK(waitpid(helper,&status,0)==helper && WIFSIGNALED(status) && WTERMSIG(status)==SIGKILL);
    // A live, unreaped child pins the PID. Never act on a reused number.
    if(target_exit) {
        CHECK(kill(r.pid,SIGKILL)==0);
        siginfo_t event={0};
        CHECK(waitid(P_PID,r.pid,&event,WEXITED|WNOWAIT)==0);
        CHECK(event.si_code==CLD_KILLED && event.si_status==SIGKILL);
    }
    pid_t live=waitpid(r.pid,&status,WNOHANG);
    if(live==r.pid) {
        CHECK(munmap(pool.base,pool.capacity)==0);
        CHECK(target_exit);
        puts("target exited; discarded checkpoint without a restore attempt");
        return;
    }
    CHECK(live==0 && !target_exit);
    init();
    CUprocessState state;
    CUDA(cuCheckpointProcessGetState(r.pid,&state));
    CHECK(state==CU_PROCESS_STATE_CHECKPOINTED);
    CUDA(cuMemHostRegister(pool.base,pool.capacity,0));
    double takeover=ms()-start;
    CHECK(available()>=RESERVE+r.freed);
    CUdeviceptr competing;
    CUDA(cuMemAlloc(&competing,256*M));
    CUDA(cuMemsetD8(competing,211,256*M));
    CUDA(cuCtxSynchronize());
    request_while_parked();
    CUDA(cuMemFree(competing));
    CHECK(available()>=RESERVE+r.freed);
    CUcheckpointCustomStorageInfo *info=NULL;
    CUcheckpointRestoreArgs args={.customStorageInfo_out=&info};
    start=ms();
    CUDA(cuCheckpointProcessRestore(r.pid,&args));
    transfer(info,&pool,1);
    CUDA(cuCheckpointProcessUnlock(r.pid,NULL));
    double restore=ms()-start;
    CUDA(cuCheckpointProcessGetState(r.pid,&state));
    CHECK(state==CU_PROCESS_STATE_RUNNING);
    join_probe(waiting);
    join_probe(launch_probe(1,-1));
    stop_server(r.pid);
    CUDA(cuMemHostUnregister(pool.base));
    CHECK(munmap(pool.base,pool.capacity)==0);
    puts("mapped_mib,freed_mib,save_ms,takeover_ms,restore_ms");
    printf("%.1f,%.1f,%.1f,%.1f,%.1f\n",r.saved/(double)M,r.freed/(double)M,
           r.save_ms,takeover,restore);
}

int main(int argc,char **argv) {
    setbuf(stdout,NULL);
    if(argc==2 && (!strcmp(argv[1],"--recover") || !strcmp(argv[1],"--target-exit"))) {
        recover_server(!strcmp(argv[1],"--target-exit"));
        return 0;
    }
    CHECK(argc==1);
    pid_t pid=start_server(1);
    join_probe(launch_probe(0,-1));
    init();
    struct child child={.pid=pid,.slice={.capacity=1024*M}};
    double start=ms();
    CUDA(cuMemAllocHost(&child.slice.base,child.slice.capacity));
    fprintf(stderr,"pool_mib=1024 setup_ms=%.1f\n",ms()-start);
    puts("mode,competing_mib,mapped_mib,freed_mib,save_ms,restore_ms,total_ms");
    for(int i=1;i<=6;i++) {
        trial(&child,1,256,i%2==0,i==6 ? request_while_parked : NULL);
        if(i==6) join_probe(waiting);
        join_probe(launch_probe(i,-1));
    }
    CUDA(cuMemFreeHost(child.slice.base));
    stop_server(pid);
    fprintf(stderr,"passed 8 inference probes; server exited cleanly\n");
    return 0;
}
