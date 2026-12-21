// Linux-only fault injection using only unreaped, disposable child processes.
// The supervisor owns the mapping, but never initializes CUDA before fork.
#define _GNU_SOURCE
#include <poll.h>
#include <sys/mman.h>
#include <sys/socket.h>
#define GRM_RECOVERY_FIXTURE
#include "fixture.h"

#define PAYLOAD (128*M)
#define SLICE (384*M)
#define CAPACITY (2*SLICE)
enum scenario {
    NORMAL, SCHEDULER_DIED, BATCH_FAILED, BATCH_TIMEOUT, AFTER_LOCK,
    AFTER_SAVE, BOTH_PARKED, AFTER_RESTORE, BOTH_RESTORED, LAST_NORMAL, CASES
};
_Static_assert(CASES == 2*TRIALS, "worker round count must match");

struct arena {
    size_t size[2];
    unsigned char bytes[];
};

struct peer {pid_t pid; int fd;};

static int receive(int fd, int timeout) {
    struct pollfd p={.fd=fd,.events=POLLIN};
    int n=poll(&p,1,timeout);
    CHECK(n>=0);
    if(!n) return -1;
    unsigned char b;
    return read(fd,&b,1)==1 ? (int)b : 0;
}

static void send_byte(int fd, char b) {
    CHECK(send(fd,&b,1,MSG_NOSIGNAL)==1);
}

static CUprocessState state(pid_t pid) {
    CUprocessState s;
    CUDA(cuCheckpointProcessGetState(pid,&s));
    return s;
}

static void save(pid_t pid, struct arena *arena, int i) {
    CHECK(state(pid)==CU_PROCESS_STATE_LOCKED);
    CUcheckpointCustomStorageInfo *info=NULL;
    CUcheckpointCheckpointArgs args={.customStorageInfo_out=&info};
    struct pool p={.base=arena->bytes+i*SLICE,.capacity=SLICE};
    CUDA(cuCheckpointProcessCheckpoint(pid,&args));
    transfer(info,&p,0);
    // Publish the length only after the driver confirms the completed copy.
    arena->size[i]=p.saved;
    CHECK(state(pid)==CU_PROCESS_STATE_CHECKPOINTED);
}

static void restore(pid_t pid, struct arena *arena, int i) {
    CHECK(state(pid)==CU_PROCESS_STATE_CHECKPOINTED);
    CHECK(arena->size[i]>0 && arena->size[i]<=SLICE);
    CUcheckpointCustomStorageInfo *info=NULL;
    CUcheckpointRestoreArgs args={.customStorageInfo_out=&info};
    struct pool p={arena->bytes+i*SLICE,SLICE,arena->size[i]};
    CUDA(cuCheckpointProcessRestore(pid,&args));
    transfer(info,&p,1);
    CHECK(state(pid)==CU_PROCESS_STATE_LOCKED);
}

// Inspect the driver rather than replaying the last command. Never unlock a
// member until all its peers have working CUDA state again.
static void recover(const struct child *group, struct arena *arena) {
    for(int i=1;i>=0;i--) {
        pid_t pid=group[i].pid;
        CUprocessState s=state(pid);
        if(s==CU_PROCESS_STATE_CHECKPOINTED) restore(pid,arena,i);
        else CHECK(s==CU_PROCESS_STATE_RUNNING || s==CU_PROCESS_STATE_LOCKED);
    }
    for(int i=0;i<2;i++) {
        pid_t pid=group[i].pid;
        if(state(pid)==CU_PROCESS_STATE_LOCKED) CUDA(cuCheckpointProcessUnlock(pid,NULL));
        CHECK(state(pid)==CU_PROCESS_STATE_RUNNING);
    }
}

static void helper(int fd,const struct child *group,struct arena *arena) {
    init();
    CUDA(cuMemHostRegister(arena,CAPACITY+sizeof(*arena),0));
    send_byte(fd,'+');
    for(;;) {
        int cmd=receive(fd,15000);
        if(cmd=='q') break;
        switch(cmd) {
        case 'a': case 'b': {
            CUcheckpointLockArgs lock={.timeoutMs=3000};
            CUDA(cuCheckpointProcessLock(group[cmd-'a'].pid,&lock));
            break;
        }
        case 'A': case 'B':
            save(group[cmd-'A'].pid,arena,cmd-'A');
            break;
        case 'X': case 'Y':
            restore(group[cmd-'X'].pid,arena,cmd-'X');
            break;
        case 'r':
            recover(group,arena);
            break;
        case 'v':
            CHECK(available()>=RESERVE);
            for(int i=0;i<2;i++) CHECK(state(group[i].pid)==CU_PROCESS_STATE_RUNNING);
            break;
        default: _exit(3);
        }
        send_byte(fd,'+');
    }
    CUDA(cuMemHostUnregister(arena));
}

// Private socketpairs are the only command channel. No PID input or listener.
static struct peer start_peer(char type,const struct child *group,struct arena *arena) {
    int fd[2];
    CHECK(socketpair(AF_UNIX,SOCK_STREAM,0,fd)==0);
    pid_t parent=getpid(),pid=fork();
    CHECK(pid>=0);
    if(!pid) {
        CHECK(prctl(PR_SET_PDEATHSIG,SIGKILL)==0 && getppid()==parent);
        close(fd[0]);
        if(type=='h') helper(fd[1],group,arena);
        else {
            CHECK(munmap(arena,CAPACITY+sizeof(*arena))==0);
            if(type=='s') {
                send_byte(fd[1],'+');
                CHECK(receive(fd[1],10000)=='p'); // owner reports parked
                send_byte(fd[1],'j');             // request batch execution
                CHECK(receive(fd[1],10000)=='e'); // owner observed exit
                send_byte(fd[1],'r');             // request release
                _exit(0);
            }
            if(type=='j') {
                init();
                CHECK(available()>=RESERVE+PAYLOAD);
                CUdeviceptr ptr;
                CUDA(cuMemAlloc(&ptr,PAYLOAD));
                CUDA(cuMemsetD8(ptr,211,PAYLOAD));
                CUDA(cuCtxSynchronize());
            }
            send_byte(fd[1],'+');
            int end=receive(fd[1],10000);
            if(end=='f') _exit(42);
            CHECK(end=='q');
        }
        _exit(0);
    }
    close(fd[1]);
    CHECK(receive(fd[0],10000)=='+');
    return (struct peer){pid,fd[0]};
}

static void command(struct peer h,char op) {
    send_byte(h.fd,op);
    CHECK(receive(h.fd,10000)=='+');
}

static void finish(struct peer p,char how) {
    if(how=='k') CHECK(kill(p.pid,SIGKILL)==0);
    else send_byte(p.fd,how);
    int status;
    CHECK(waitpid(p.pid,&status,0)==p.pid);
    if(how=='k') CHECK(WIFSIGNALED(status)&&WTERMSIG(status)==SIGKILL);
    else CHECK(WIFEXITED(status)&&WEXITSTATUS(status)==(how=='f'?42:0));
    close(p.fd);
}

static void batch(enum scenario scenario,struct arena *arena) {
    // The scheduler and competing worker are independent. A lost scheduler
    // connection is never taken as evidence that GPU capacity is free.
    struct peer scheduler=start_peer('s',NULL,arena);
    send_byte(scheduler.fd,'p');
    CHECK(receive(scheduler.fd,1000)=='j');
    struct peer job=start_peer('j',NULL,arena);
    if(scenario==SCHEDULER_DIED) CHECK(kill(scheduler.pid,SIGKILL)==0);
    // An unexpected disconnect shortens the lease, but still requires a
    // positive job exit before the supervisor may release the checkpoint.
    int event=receive(scheduler.fd,scenario==SCHEDULER_DIED?1000:10);
    CHECK(event==0 || event==-1);
    int lost=(event==0);
    CHECK(lost==(scenario==SCHEDULER_DIED));
    if(lost || scenario==BATCH_TIMEOUT) {
        CHECK(receive(job.fd,lost?100:200)==-1);
        finish(job,'k');
    } else finish(job,scenario==BATCH_FAILED?'f':'q');
    if(!lost) {
        send_byte(scheduler.fd,'e');
        CHECK(receive(scheduler.fd,1000)=='r');
    }
    int status;
    CHECK(waitpid(scheduler.pid,&status,0)==scheduler.pid);
    if(lost) CHECK(WIFSIGNALED(status) && WTERMSIG(status)==SIGKILL);
    else CHECK(WIFEXITED(status) && WEXITSTATUS(status)==0);
    close(scheduler.fd);
}

int main(void) {
    setbuf(stdout,NULL);
    const char *names[]={"normal","scheduler_killed","job_failed","job_timeout",
        "helper_after_first_lock","helper_after_first_save","helper_after_group_save",
        "helper_after_first_restore","helper_after_group_restore","reuse"};
    struct child group[2];
    group[0]=spawn(96,0);
    group[1]=spawn(160,1);
    struct arena *arena=mmap(NULL,CAPACITY+sizeof(*arena),PROT_READ|PROT_WRITE,
                             MAP_SHARED|MAP_ANONYMOUS,-1,0);
    CHECK(arena!=MAP_FAILED);
    struct peer h=start_peer('h',group,arena);
    puts("scenario,saved_mib,recovery_ms");
    for(int n=0;n<CASES;n++) {
        for(int i=0;i<2;i++) {
            char c;
            CHECK(read(group[i].ready,&c,1)==1);
            arena->size[i]=0;
        }
        command(h,'v');
        command(h,'a');
        if(n!=AFTER_LOCK) {
            command(h,'b');
            command(h,'A');
            if(n!=AFTER_SAVE) {
                command(h,'B');
                if(n==AFTER_RESTORE||n==BOTH_RESTORED) {
                    command(h,'Y');
                    if(n==BOTH_RESTORED) command(h,'X');
                } else if(n!=BOTH_PARKED) batch(n,arena);
            }
        }
        double t=ms();
        if(n>=AFTER_LOCK && n<=BOTH_RESTORED) {
            finish(h,'k');
            h=start_peer('h',group,arena);
        }
        command(h,'r');
        double elapsed=ms()-t;
        command(h,'v');
        for(int i=0;i<2;i++) CHECK(write(group[i].resume,"g",1)==1);
        printf("%s,%.1f,%.1f\n",names[n],(arena->size[0]+arena->size[1])/(double)M,elapsed);
    }
    for(int i=0;i<2;i++){
        int status;
        CHECK(waitpid(group[i].pid,&status,0)==group[i].pid);
        CHECK(WIFEXITED(status)&&WEXITSTATUS(status)==0);
    }
    finish(h,'q');
    CHECK(munmap(arena,CAPACITY+sizeof(*arena))==0);
    fprintf(stderr,"verified_bytes=%zu cases=%d\n",256*M*CASES,CASES);
    return 0;
}
