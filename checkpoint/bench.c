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

static struct child spawn(size_t mib, int index) {
    int a[2], b[2];
    CHECK(pipe(a)==0 && pipe(b)==0);
    pid_t parent=getpid(), pid=fork();
    CHECK(pid>=0);
    if(!pid) {
        CHECK(prctl(PR_SET_PDEATHSIG,SIGKILL)==0 && getppid()==parent);
        close(a[0]); close(b[1]);
        worker(a[1], b[0], mib, index);
        _exit(0);
    }
    close(a[1]); close(b[0]);
    return (struct child){.pid=pid,.ready=a[0],.resume=b[1],.mib=mib};
}

// All targets are synthetic. Any error exits the parent and kills its workers.
// This failure policy would be unsafe for a production checkpoint owner.
static void trial(struct child *children, int count, size_t mib, int custom) {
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

int main(int argc,char **argv) {
    setbuf(stdout,NULL);
    size_t mib=argc>=2 ? strtoul(argv[1],NULL,10) : 512;
    int count=argc>=3 ? atoi(argv[2]) : 1;
    CHECK(argc<=3 && mib>=64 && mib<=2048 && (count==1 || count==2));
    struct child children[2];
    // Fork before any CUDA initialization. Use unequal sizes for the pair.
    size_t first=count==1 ? mib : mib/3;
    children[0]=spawn(first,0);
    if(count==2) children[1]=spawn(mib-first,1);
    init();
    size_t capacity=(mib+256*count)*M;
    void *buffer;
    double start=ms();
    CUDA(cuMemAllocHost(&buffer,capacity));
    fprintf(stderr,"workers=%d pool_mib=%zu setup_ms=%.1f\n",count,capacity/M,ms()-start);
    size_t offset=0;
    for(int i=0;i<count;i++) {
        size_t length=(children[i].mib+256)*M;
        CHECK(offset+length<=capacity);
        children[i].slice=(struct pool){.base=(unsigned char *)buffer+offset,.capacity=length};
        offset+=length;
    }
    puts("mode,worker_mib,mapped_mib,freed_mib,save_ms,restore_ms,total_ms");
    for(int i=0;i<2*TRIALS;i++) {
        char c;
        for(int j=0;j<count;j++) CHECK(read(children[j].ready,&c,1)==1);
        trial(children,count,mib,i%2);
        for(int j=0;j<count;j++) CHECK(write(children[j].resume,"g",1)==1);
    }
    for(int i=0;i<count;i++) {
        int status;
        pid_t pid=children[i].pid;
        CHECK(waitpid(pid,&status,0)==pid && WIFEXITED(status) && WEXITSTATUS(status)==0);
    }
    CUDA(cuMemFreeHost(buffer));
    fprintf(stderr,"verified_bytes=%zu rounds=%d\n",mib*M*2*TRIALS,2*TRIALS);
    return 0;
}
