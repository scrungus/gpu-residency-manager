// Only run inside the isolated llama-server test container.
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

int main(void) {
    setbuf(stdout,NULL);
    pid_t parent=getpid(), pid=fork();
    CHECK(pid>=0);
    if(!pid) {
        CHECK(prctl(PR_SET_PDEATHSIG,SIGKILL)==0 && getppid()==parent);
        execl("/app/llama-server","llama-server","-m","/qwen.gguf",
              "--host","127.0.0.1","--port","18129","--no-webui","-ngl","4",
              "-c","1024","-np","1","-t","3",(char *)NULL);
        _exit(127);
    }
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
    CHECK(kill(pid,SIGTERM)==0);
    int status;
    CHECK(waitpid(pid,&status,0)==pid);
    fprintf(stderr,"passed 8 inference probes; server exit status %d\n",status);
    return 0;
}
