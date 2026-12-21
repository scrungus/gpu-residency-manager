#pragma once
#include "trial.h"

static void worker(int ready, int resume, size_t mib, int index) {
    init();
    CHECK(available() >= RESERVE + (mib+256)*M);
    CUdeviceptr ptr;
    CUDA(cuMemAlloc(&ptr,mib*M));
    unsigned char *block = malloc(M);
    CHECK(block);
    for(int i=0;i<2*TRIALS;i++) {
        // Different pattern each round catches stale snapshots.
        for(size_t j=0;j<mib;j++)
            CUDA(cuMemsetD8(ptr+j*M,(j+17*i+97*index)%251,M));
        CUDA(cuCtxSynchronize());
        char c;
        CHECK(write(ready,"r",1)==1 && read(resume,&c,1)==1);
        for(size_t j=0;j<mib;j++) {
            CUDA(cuMemcpyDtoH(block,ptr+j*M,M));
            unsigned char expected = (j+17*i+97*index)%251;
            for(size_t k=0;k<M;k++) CHECK(block[k]==expected);
        }
    }
    CUDA(cuMemFree(ptr));
    free(block);
}

static struct child spawn(size_t mib, int index) {
    int a[2], b[2];
    CHECK(pipe(a)==0 && pipe(b)==0);
    pid_t parent=getpid(), pid=fork();
    CHECK(pid>=0);
    if(!pid) {
        CHECK(prctl(PR_SET_PDEATHSIG,SIGKILL)==0 && getppid()==parent);
#ifdef GRM_RECOVERY_FIXTURE
        // Permit this synthetic worker to be checkpointed by helpers in the supervisor process tree.
        CHECK(prctl(PR_SET_PTRACER,parent,0,0,0)==0);
#endif
        close(a[0]); close(b[1]);
        worker(a[1], b[0], mib, index);
        _exit(0);
    }
    close(a[1]); close(b[0]);
    return (struct child){.pid=pid,.ready=a[0],.resume=b[1],.mib=mib};
}
