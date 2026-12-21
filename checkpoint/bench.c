#include "fixture.h"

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
        trial(children,count,mib,i%2,NULL);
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
