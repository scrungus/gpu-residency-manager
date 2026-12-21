#pragma once
// Destructive operations are restricted to direct children created here.
// Never attach this benchmark to a live service.
#include <cuda.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/prctl.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define M (1024UL * 1024)
#define TRIALS 5
#define RESERVE (1536*M)
#define CHECK(test) do { if (!(test)) { fprintf(stderr, "failed: %s at %d\n", #test,__LINE__); exit(1); } } while (0)
#define CUDA(call) do { CUresult err = (call); if(err != CUDA_SUCCESS) { \
    const char *name = "unknown"; cuGetErrorName(err, &name); \
    fprintf(stderr,"%s: %s (%d)\n", #call, name, err); exit(2); } } while (0)

static double ms(void) {
    struct timespec t;
    CHECK(clock_gettime(CLOCK_MONOTONIC, &t)==0);
    return t.tv_sec*1000. + t.tv_nsec/1e6;
}

static void init(void) {
    CUcontext ctx;
    int count;
    CUDA(cuInit(0));
    CUDA(cuDeviceGetCount(&count));
    CHECK(count == 1);
    CUDA(cuDevicePrimaryCtxRetain(&ctx,0));
    CUDA(cuCtxSetCurrent(ctx));
}

static size_t available(void) {
    size_t free_bytes, total;
    CUDA(cuMemGetInfo(&free_bytes,&total));
    return free_bytes;
}

struct pool {
    void *base;
    size_t capacity, saved;
};

static void transfer(CUcheckpointCustomStorageInfo *info, struct pool *pool, int restore) {
    CHECK(info && info->deviceCount==1);
    CUcheckpointCustomStoragePerDeviceData x=info->perDeviceData[0];
    CHECK(x.size && x.size<=pool->capacity);
    if(restore) {
        CHECK(pool->saved==x.size);
        CUDA(cuMemcpyHtoDAsync(x.devPtr,pool->base,x.size,x.stream));
    } else {
        pool->saved=x.size;
        CUDA(cuMemcpyDtoHAsync(pool->base,x.devPtr,x.size,x.stream));
    }
    CUDA(cuCheckpointOperationComplete(info->handle));
}

struct child {
    pid_t pid;
    int ready, resume;
    size_t mib;
    struct pool slice;
};

// All targets are synthetic. Any error exits the parent and kills its workers.
// This failure policy would be unsafe for a production checkpoint owner.
static inline void trial(struct child *children, int count, size_t mib, int custom,
                  void (*while_parked)(void)) {
    CUcheckpointLockArgs lock={.timeoutMs=3000};
    size_t initial=available(), mapped=0;
    CHECK(initial >= RESERVE);
    double start=ms();
    for(int i=0;i<count;i++)
        CUDA(cuCheckpointProcessLock(children[i].pid,&lock));
    for(int i=0;i<count;i++) {
        CUcheckpointCustomStorageInfo *info=NULL;
        CUcheckpointCheckpointArgs save={.customStorageInfo_out=custom ? &info : NULL};
        CUDA(cuCheckpointProcessCheckpoint(children[i].pid,&save));
        if(custom) {
            transfer(info,&children[i].slice,0);
            mapped+=children[i].slice.saved;
        }
    }
    double offload=ms()-start;
    size_t parked=available();
    CHECK(parked>=initial+mib*M && parked>=RESERVE+mib*M);

    // Borrow the released capacity in the parent, then relinquish it.
    CUdeviceptr competing;
    CUDA(cuMemAlloc(&competing,mib*M));
    CUDA(cuMemsetD8(competing,0xff,mib*M));
    CUDA(cuCtxSynchronize());
    if(while_parked) while_parked();
    CUDA(cuMemFree(competing));
    CHECK(available()>=RESERVE+(parked-initial));

    start=ms();
    for(int i=count-1;i>=0;i--) {
        CUcheckpointCustomStorageInfo *info=NULL;
        CUcheckpointRestoreArgs restore={.customStorageInfo_out=custom ? &info : NULL};
        CUDA(cuCheckpointProcessRestore(children[i].pid,&restore));
        if(custom) transfer(info,&children[i].slice,1);
    }
    for(int i=0;i<count;i++)
        CUDA(cuCheckpointProcessUnlock(children[i].pid,NULL));
    double reload=ms()-start;
    printf("%s,%zu,%.1f,%.1f,%.1f,%.1f,%.1f\n",custom?"pool":"driver",mib,
        mapped/(double)M,(parked-initial)/(double)M,offload,reload,offload+reload);
}
