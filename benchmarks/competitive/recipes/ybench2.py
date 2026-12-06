import os, pathlib, subprocess as s, time, fcntl, select, struct, statistics as st, json, math
d=pathlib.Path.cwd(); yd=d/'deps/usr/bin/ydotool'; daemon=d/'deps/usr/bin/ydotoold'; sock=d/'ydotool.sock'
env=os.environ|{'YDOTOOL_SOCKET':str(sock)}
def nodes():return set(pathlib.Path('/sys/class/input').glob('event*'))
old=nodes(); fds=[]; log=open(d/'ydotoold.log','wb')
p=s.Popen([str(daemon),'-p',str(sock)],stdout=log,stderr=log)
try:
    end=time.monotonic()+4
    while time.monotonic()<end:
        new=nodes()-old
        if new and sock.exists():break
        if p.poll() is not None:raise RuntimeError('daemon exited')
        time.sleep(.03)
    assert new and sock.exists(), 'no private virtual device/socket'
    for node in sorted(new):
        name=(node/'device/name').read_text().strip()
        assert 'ydotool' in name.lower(),f'unexpected device {name}'
        fd=os.open('/dev/input/'+node.name,os.O_RDONLY|os.O_NONBLOCK)
        fcntl.ioctl(fd,0x40044590,1);fds.append(fd)
        print('Exclusive event grab',node.name,name,flush=True)
    assert len(fds)==len(new)
    time.sleep(1)
    def drain():
        events=[]
        for fd in fds:
            while True:
                try:
                    data=os.read(fd,24*1024)
                    if not data:break
                    events.extend(struct.iter_unpack('llHHi',data))
                except BlockingIOError:break
        return events
    for cmd in ['mousemove','click','key','type']:
        r=s.run([str(yd),cmd,'--help'],env=env,capture_output=True)
        print(cmd,(r.stdout+r.stderr).decode()[:1600],flush=True)
    cases=[
        ('relative pointer movement',['mousemove','-x','10','-y','10'],lambda e: any(a[2]==2 for a in e),20),
        ('left click default',['click','0xC0'],lambda e: sum(a[2]==1 and a[3]==272 for a in e)>=2,20),
        ('left click zero delay',['click','-D','0','0xC0'],lambda e:sum(a[2]==1 and a[3]==272 for a in e)>=2,20),
        ('single key default',['key','30:1','30:0'],lambda e:sum(a[2]==1 and a[3]==30 for a in e)>=2,20),
        ('single key zero delay',['key','-d','0','30:1','30:0'],lambda e:sum(a[2]==1 and a[3]==30 for a in e)>=2,20),
        ('literal text default 35 chars',['type','the quick brown fox jumps over 12345'],lambda e:sum(a[2]==1 and a[4]==1 for a in e)>=35,10),
        ('literal text zero delay 35 chars',['type','-d','0','-H','0','the quick brown fox jumps over 12345'],lambda e:sum(a[2]==1 and a[4]==1 for a in e)>=35,10)]
    for name,args,validate,n in cases:
        values=[]; err=[]
        for i in range(n+1):
            drain(); t=time.perf_counter_ns()
            r=s.Popen([str(yd),*args],env=env,stdout=s.PIPE,stderr=s.PIPE)
            events=[]
            while r.poll() is None:
                select.select(fds,[],[],.001); events.extend(drain())
            t_exit=time.perf_counter_ns(); events.extend(drain())
            end=time.monotonic()+.5
            while not validate(events) and time.monotonic()<end:
                select.select(fds,[],[],.005);events.extend(drain())
            stdout,stderr=r.communicate()
            if r.returncode or not validate(events):
                err.append((r.returncode,(stderr+stdout).decode()[:180],len(events)));continue
            if i: values.append(round((t_exit-t)/1e6,3))
        print(json.dumps(dict(mode='kernel-uinput exclusive grab',test=name,tool='ydotool',n=len(values),median=round(st.median(values),3) if values else None,p95=sorted(values)[math.ceil(.95*len(values))-1] if values else None,errors=len(err),example=err[:1],samples=values)),flush=True)
finally:
    p.terminate()
    try:p.wait(timeout=2)
    except s.TimeoutExpired:p.kill();p.wait()
    for fd in fds:os.close(fd)
