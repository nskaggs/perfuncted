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
    logfile=d/(mode.replace('/', '-')+'.events'); env['BENCH_LOG']=str(logfile)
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
    add('window list',{'pf':p('window','list','--output','json'),**({'wmctrl':[wm,'-l'],'xdotool':x('search','--onlyvisible','--name','.*')} if mode=='X11' else {'swaymsg':sw('-t','get_tree')})},verify=lambda b:None)
    add('active window title',{'pf':p('window','active'),**({'xdotool':x('getactivewindow','getwindowname')} if mode=='X11' else {})})
    if mode=='X11':
        add('pointer query',{'pf':p('input','location'),'xdotool':x('getmouselocation')})
    add('move pointer',{'pf':p('input','move','--x','200','--y','230'),**({'xdotool':x('mousemove','200','230')} if mode=='X11' else {'swaymsg':sw('seat seat0 cursor set 200 230')})},prep=lambda:checked(p('input','move','--x','300','--y','250'),env),verify=lambda b: wait_for(lambda: pointer()==(200,230),1) if mode=='X11' else verify_event(b,'move'))
    add('move + click',{'pf':p('input','click','--x','200','--y','230'),**({'xdotool':x('mousemove','200','230','click','--delay','0','1')} if mode=='X11' else {'swaymsg':sw('seat seat0 cursor set 200 230; seat seat0 cursor press button1; seat seat0 cursor release button1')})},prep=lambda:checked(p('input','move','--x','300','--y','250'),env),verify=lambda b:verify_event(b,'up'))
    def focus_entry():
        checked(p('input','click','--x','200','--y','140'),env); time.sleep(.025)
    focus_entry()
    add('literal text 35 chars',{'pf':p('input','type','--preserve-clipboard',payload),**({'xdotool fast':x('type','--delay','0',payload),'xdotool default':x('type',payload)} if mode=='X11' else {'wtype':w(payload)})},prep=lambda:(focus_entry(),reset_text()),verify=lambda b:wait_for(lambda:textnow()==payload,1),reps=10)
    add('single key',{'pf':p('input','sendkeys','a'),**({'xdotool':x('key','--delay','0','a')} if mode=='X11' else {'wtype':w('-k','a')})},prep=lambda:(focus_entry(),reset_text()),verify=lambda b:wait_for(lambda:textnow()=='a',1))
    add('full PNG 1280x720',{'pf':p('screen','grab','--out',str(d/'pf.png')),**({'ImageMagick':['import','-window','root',str(d/'native.png')]} if mode=='X11' else {'grim':['grim',str(d/'native.png')]})},reps=8)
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
try:
    env=clear_env(); runtime=tempfile.mkdtemp(dir=d);os.chmod(runtime,0o700)
    env.update(XDG_RUNTIME_DIR=runtime,XDG_SESSION_TYPE='wayland',XDG_CURRENT_DESKTOP='sway',GDK_BACKEND='wayland',WLR_BACKENDS='headless',WLR_HEADLESS_OUTPUTS='1',WLR_RENDERER='pixman',WLR_LIBINPUT_NO_DEVICES='1')
    conf=d/'sway.conf';conf.write_text('output * resolution 1280x720\noutput * bg #223344 solid_color\nxwayland disable\nseat seat0 fallback true\ndefault_border none\n')
    spawn(['sway','--unsupported-gpu','-c',str(conf)],env,'sway.log')
    env['SWAYSOCK']=str(wait_for(lambda:next(pathlib.Path(runtime).glob('sway-ipc.*.sock'),None)))
    env['WAYLAND_DISPLAY']=wait_for(lambda:next((p.name for p in pathlib.Path(runtime).glob('wayland-*') if not p.name.endswith('.lock')),None))
    results('Wayland/Sway',env | {'BENCH_LOG':str(d/'Wayland.events')})
except Exception as ex: print('WAYLAND BLOCKER',repr(ex),flush=True)
finally: cleanup()
