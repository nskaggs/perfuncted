import gi, os, json
gi.require_version('Gtk','3.0')
from gi.repository import Gtk, Gdk, GLib
w=Gtk.Window(title='PF Benchmark Fixture'); w.set_default_size(550,350)
box=Gtk.Box(orientation=Gtk.Orientation.VERTICAL); w.add(box)
e=Gtk.Entry(); box.pack_start(e,False,False,0)
area=Gtk.DrawingArea(); box.pack_start(area,True,True,0)
log=open(os.environ['BENCH_LOG'],'a',buffering=1)
def out(*a): log.write(json.dumps(a)+'\n')
if os.environ.get('BENCH_CLOSE_TIMESTAMP') == '1':
    from time import monotonic_ns
    w.connect('delete-event', lambda widget, event: (out('close-request', monotonic_ns()), False)[1])
if 'BENCH_CLOSE_READY_FD' in os.environ:
    close_ready = os.fdopen(int(os.environ['BENCH_CLOSE_READY_FD']), 'wb', buffering=0)

    def signal_close_ready(window, _):
        if window.is_active() and not close_ready.closed:
            with close_ready:
                close_ready.write(b'\x01')

    w.connect('notify::is-active', signal_close_ready)
e.connect('changed',lambda w: out('text',w.get_text()))
w.connect('key-press-event',lambda w,x: (out('key',x.keyval),False)[1])
area.add_events(Gdk.EventMask.BUTTON_PRESS_MASK|Gdk.EventMask.BUTTON_RELEASE_MASK|Gdk.EventMask.POINTER_MOTION_MASK|Gdk.EventMask.SCROLL_MASK)
area.connect('button-press-event',lambda w,x:(out('down',x.button),False)[1])
area.connect('button-release-event',lambda w,x:(out('up',x.button),False)[1])
area.connect('motion-notify-event',lambda w,x:(out('move',round(x.x_root),round(x.y_root)),False)[1])
area.connect('scroll-event',lambda w,x:(out('scroll',int(x.direction)),False)[1])
w.connect('configure-event',lambda w,x:(out('geometry',x.x,x.y,x.width,x.height),False)[1])
w.connect('destroy',Gtk.main_quit)
def poll_reset():
    path=os.environ['BENCH_LOG']+'.reset'
    if os.path.exists(path):
        os.unlink(path)
        e.set_text(''); e.grab_focus(); out('reset')
    return True
GLib.timeout_add(10,poll_reset)
w.show_all(); e.grab_focus(); Gtk.main()
