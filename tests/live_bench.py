"""Synthetic matched homelab checks. No user content or permanent output in the Pods."""
import concurrent.futures as cf
import json
import pathlib
import sys
import subprocess
import tempfile
import time

def run(*args, data=b''):
    return subprocess.run(args, input=data, stdout=subprocess.PIPE, check=True, timeout=45).stdout

def execute(ns, deploy, container, code):
    return json.loads(run('kubectl', '-n', ns, 'exec', '-i', 'deploy/'+deploy, '-c', container, '--', 'python3', '-', data=code.encode()))

INFER = """
import json,urllib.request,subprocess,sys,time
data=dict(messages=[dict(role='user',content='What is 2 + 3? Reply only with the digit.')],temperature=0,max_tokens=32)
p=dict(schema='choice-v1',model='dd4bf88aa50bebb02e7a26fbebed14682befd037e3e89789ee22b9793f82d226',left='5',predicate='is greater than',right='2',context=None)
a=time.perf_counter()
with urllib.request.urlopen(urllib.request.Request('http://127.0.0.1:11436/v1/chat/completions',json.dumps(data).encode(),{'Content-Type':'application/json'}),timeout=15) as resp:
 assert '5' in json.load(resp)['choices'][0]['message']['content']
b=time.perf_counter()
out=json.loads(subprocess.check_output([sys.executable,'engine_adapter.py'],input=json.dumps(p).encode(),timeout=15))
assert out['answer']['choice']=='yes'
print(json.dumps(dict(qwen=(b-a)*1000,winnow=(time.perf_counter()-b)*1000)))
"""
IMAGE = """
import io,tempfile,pathlib,json,time
from images import prepare_image,finalize_image
from PIL import Image
buf=io.BytesIO()
Image.linear_gradient('L').resize((1536,1024)).convert('RGB').save(buf,'PNG')
with tempfile.TemporaryDirectory() as d:
 a,b,c=[pathlib.Path(d)/n for n in ('a.png','b.png','c.png')]
 start=time.perf_counter()
 assert prepare_image(buf.getvalue(),a)==(1536,1024)
 Image.open(a).point(lambda x:min(x+1,255)).save(b)
 finalize_image(a,b,c)
 assert Image.open(c).size==(1536,1024)
 print(json.dumps(dict(image_io=1000*(time.perf_counter()-start))))
"""

def video(ns, deploy, binary):
    start=time.perf_counter()
    out=run('kubectl','-n',ns,'exec','-i','deploy/'+deploy,'--',binary,'-hide_banner','-v','error','-i','pipe:0','-c:v','h264_nvenc','-pix_fmt','yuv420p','-f','h264','pipe:1',data=clip)
    elapsed=time.perf_counter()-start
    assert len(out)>10000
    return {ns:elapsed*1000}

def sample():
    t=time.perf_counter()
    status=json.loads(run(str(pathlib.Path.home()/'.local/bin/grm'),'--json'))
    if status['Busy'] or status['Queue'] or status['FreeMiB']<1700:
        raise RuntimeError('insufficient idle capacity')
    return {'poll':1000*(time.perf_counter()-t)}

def measure(mode):
    tasks=[(execute,'knowledge','jev','index',INFER),(execute,'mamas-image-protection','image-protection','api',IMAGE),
           (video,'plex','plex-plex','/usr/lib/plexmediaserver/Plex Transcoder'),
           (video,'jellyfin','jellyfin','/usr/lib/jellyfin-ffmpeg/ffmpeg')]
    if mode=='extra_poll':
        tasks.append((sample,))
    with cf.ThreadPoolExecutor(max_workers=1 if mode=='serial' else len(tasks)) as ex:
        futures=[ex.submit(*t) for t in tasks]
        return {k:round(v,2) for f in futures for k,v in f.result().items()}

with tempfile.TemporaryDirectory() as tmp:
    path=pathlib.Path(tmp)/'clip.avi'
    run('ffmpeg','-v','error','-f','lavfi','-i','testsrc2=size=1280x720:rate=30','-frames:v','120','-threads','2','-c:v','mjpeg','-q:v','5',str(path))
    clip=path.read_bytes()
    sample()
    measure('serial')
    if '--aligned' in sys.argv:
        # Compare normal application work coincident with a real sampling
        # cycle to the interval between cycles. Admission remains online.
        pod=json.loads(run("kubectl","-n","monitoring","get","pods","-l","app=grm-observer","-o","json"))["items"]
        assert len(pod)==1
        uid=pod[0]["metadata"]["uid"].replace("-","_")
        cpu,=pathlib.Path("/sys/fs/cgroup/kubepods.slice").glob("*/*"+uid+"*/cpu.stat")
        def usage():
            return int(cpu.read_text().splitlines()[0].split()[1])
        def next_cycle():
            end=time.monotonic()+32
            while time.monotonic()<end:
                a=usage()
                time.sleep(.02)
                if usage()-a>3500:
                    return a
            raise TimeoutError("no sampling cycle observed")
        time.sleep(1)
        for i in range(6):
            for mode in (["between","sampling"] if i%2==0 else ["sampling","between"]):
                if mode=="between":
                    time.sleep(2)
                    before=usage()
                else:
                    before=next_cycle()
                stats=measure("parallel")
                cpu_ms=(usage()-before)/1000
                print(json.dumps(dict(round=i,mode=mode,cpu_ms=cpu_ms,**stats)),flush=True)
        sys.exit()
    for i in range(12):
        for mode in (['serial','parallel','extra_poll'] if i%2==0 else ['extra_poll','parallel','serial']):
            print(json.dumps(dict(round=i,mode=mode,**measure(mode))),flush=True)
        time.sleep(1)
