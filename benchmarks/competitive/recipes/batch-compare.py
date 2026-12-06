import os, subprocess as s, time, tempfile, json, statistics as st, random, sys, pathlib, struct
d=pathlib.Path.cwd(); pf=str(d/'pf'); wm=str(d/'deps/usr/bin/wmctrl')
base=os.environ.copy(); processes=[]; files=[]
def spawn(cmd, env, name):
    f=open(d/name,'wb'); files.append(f)
    p=s.Popen(cmd,env=env,stdout=f,stderr=f); processes.append(p); return p
def run(cmd,env,**kw): return s.run(cmd,env=env,stdout=s.PIPE,stderr=s.PIPE,timeout=5,**kw)
def checked(cmd,env):
    r=run(cmd,env)
    if r.returncode: raise RuntimeError(f'{cmd}: {r.stderr.decode(errors="replace")[:300]}')
    return r.stdout
def wait_for(fn,seconds=4):
    end=time.monotonic()+seconds
    while time.monotonic()<end:
        try:
            v=fn()
            if v: return v
        except Exception: pass
        time.sleep(.015)
    raise RuntimeError('condition timed out')
def clear_env():
    e=base.copy()
    for k in ['DISPLAY','WAYLAND_DISPLAY','SWAYSOCK','XAUTHORITY','WAYLAND_SOCKET','KDE_FULL_SESSION','KDE_SESSION_VERSION','GNOME_DESKTOP_SESSION_ID','DBUS_SESSION_BUS_ADDRESS']: e.pop(k,None)
    return e
def results(mode,env):
    def p(*a): return [pf,*a]
    def x(*a): return ['xdotool',*a]
    def sw(*a): return ['swaymsg',*a]
    def w(*a): return ['wtype',*a]
    logfile=d/'batch.events'; env['BENCH_LOG']=str(logfile)
    spawn(['python3',str(d/'fixture.py')],env,mode.replace('/', '-')+'.app.log')
    wait_for(lambda: logfile.exists() and 'geometry' in logfile.read_text())
    print('BACKEND',mode,checked(p('info'),env).decode().replace('\n',' ')[:900],flush=True)
    def ev(): return [json.loads(line) for line in logfile.read_text().splitlines() if line.startswith('[')]
    if mode=='X11':
        wid=wait_for(lambda: checked(x('search','--onlyvisible','--name','^PF Benchmark Fixture$'),env).decode().splitlines()[0])
        checked(x('windowactivate','--sync',wid),env)
        checked(x('windowmove',wid,'100','100'),env)
    else:
        checked(sw('[title="PF Benchmark Fixture"] floating enable, move position 100 100, focus'),env)
    time.sleep(.15)
    def textnow():
        return next((a[1] for a in reversed(ev()) if a[0]=='text'),'')
    def reset_text():
        cmd=x('key','--delay','0','ctrl+a','BackSpace') if mode=='X11' else w('-M','ctrl','-k','a','-m','ctrl','-k','BackSpace')
        checked(cmd,env); wait_for(lambda: textnow()=='')
    def verify_event(before,kind,n=1):
        wait_for(lambda: sum(a[0]==kind for a in ev()[before:])>=n,1)
    def pointer():
        r=checked(x('getmouselocation','--shell'),env).decode().splitlines()
        return tuple(int(a.split('=')[1]) for a in r[:2])
    def prep_click():
        checked(p('input','move','--x','200','--y','230'),env); time.sleep(.025)
    payload='the quick brown fox jumps over 12345'
    cases=[]
    def add(name,tools,prep=lambda:None,verify=lambda b:None, reps=12):
        cases.append((name,tools,prep,verify,reps))
    if mode!='X11': return
    payload='the quick brown fox jumps over 12345'
    f=d/'moves.pf'
    f.write_text(''.join(f'input move --x {200+i%2*100} --y 230\n' for i in range(100)))
    xc=['xdotool']+sum([['mousemove',str(200+i%2*100),'230'] for i in range(100)],[])
    add('100 moves single process',{'pf run':p('run',str(f)),'xdotool chain':xc},verify=lambda b:wait_for(lambda:pointer()==(300,230),1),reps=12)
    f=d/'queries.pf';f.write_text('input location\n'*100)
    add('100 pointer queries single process',{'pf run':p('run',str(f)),'xdotool chain':x(*(['getmouselocation']*100))},reps=12)
    f=d/'windows.pf';f.write_text('window list --output json\n'*100)
    add('100 window lists single process',{'pf run':p('run',str(f)),'xdotool chain':x(*(['search','--onlyvisible','--name','^PF Benchmark Fixture$']*100))},reps=8)
    add('window geometry',{'pf':p('window','get-geometry','--id',wid),'xdotool':x('getwindowgeometry',wid)},reps=12)
    add('window move',{'pf':p('window','move','--id',wid,'--x','160','--y','180'),'xdotool':x('windowmove',wid,'160','180'),'wmctrl':[wm,'-ir',hex(int(wid)),'-e','0,160,180,-1,-1']},prep=lambda:(checked(x('windowmove',wid,'100','100'),env),time.sleep(.025)),verify=lambda b:verify_event(b,'geometry'),reps=10)
    checked(['xclip','-selection','clipboard','-i'],env) if False else None
    r=s.Popen(['xclip','-selection','clipboard','-i'],env=env,stdin=s.PIPE,stdout=s.DEVNULL,stderr=s.DEVNULL);r.communicate(b'Perfuncted fixture clipboard 123')
    add('clipboard read',{'pf':p('clipboard','get'),'xclip':['xclip','-selection','clipboard','-o']},reps=12)
    rng=random.Random(42)
    for name,tools,prep,verify,reps in cases:
        samples={k:[] for k in tools}; errors={k:[] for k in tools}
        for i in range(reps+1):
            order=list(tools);rng.shuffle(order)
            for tool in order:
                try:
                    prep(); before=len(ev()); t=time.perf_counter_ns(); r=run(tools[tool],env); elapsed=(time.perf_counter_ns()-t)/1e6
                    if r.returncode: raise RuntimeError(r.stderr.decode(errors='replace')[:180])
                    verify(before)
                    if name.startswith('full PNG'):
                        path=d/('pf.png' if tool=='pf' else 'native.png'); h=path.read_bytes()[:24]
                        assert h[:8]==b'\x89PNG\r\n\x1a\n' and struct.unpack('>II',h[16:24])==(1280,720)
                    if name=='active window title': assert b'PF Benchmark Fixture' in r.stdout
                    if name=='window list' and tool!='xdotool': assert b'PF Benchmark Fixture' in r.stdout
                    if name=='clipboard read': assert r.stdout.rstrip(b'\n')==b'Perfuncted fixture clipboard 123'
                    if name=='100 pointer queries single process': assert len(r.stdout.splitlines())>=100
                    if i: samples[tool].append(round(elapsed,3))
                except Exception as ex: errors[tool].append(str(ex)[:200])
        for k,vs in samples.items():
            print(json.dumps(dict(mode=mode,test=name,tool=k,n=len(vs),median=round(st.median(vs),3) if vs else None,p95=sorted(vs)[max(0,__import__('math').ceil(.95*len(vs))-1)] if vs else None,errors=len(errors[k]),example=errors[k][:1],samples=vs)),flush=True)
def cleanup():
    for p in reversed(processes):
        if p.poll() is None: p.terminate()
    for p in reversed(processes):
        try:p.wait(timeout=2)
        except s.TimeoutExpired:p.kill();p.wait()
    processes.clear()
try:
    env=clear_env();env.update(XDG_SESSION_TYPE='x11',XDG_CURRENT_DESKTOP='Openbox',GDK_BACKEND='x11')
    xv=s.Popen(['Xvfb','-displayfd','1','-screen','0','1280x720x24','-nolisten','tcp'],stdout=s.PIPE,stderr=s.DEVNULL);processes.append(xv)
    env['DISPLAY']=':'+xv.stdout.readline().decode().strip()
    spawn(['openbox'],env,'openbox.log');time.sleep(.3)
    results('X11',env)
except Exception as ex: print('X11 BLOCKER',repr(ex),flush=True)
finally: cleanup()
