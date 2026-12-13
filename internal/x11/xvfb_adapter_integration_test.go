//go:build linux

package x11

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nskaggs/perfuncted/v2/internal/third_party/xgb/xproto"
)

// The X11 adapter must be exercised against an actual X protocol peer, not
// only its MockConnection. Xvfb is a disposable, isolated, headless X server;
// no host DISPLAY, credentials, applications, or input devices are accessed.
func startAdapterXvfb(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("Xvfb"); err != nil {
		t.Skip("Xvfb is unavailable")
	}
	cmd := exec.Command("Xvfb", "-displayfd", "1", "-screen", "0", "640x480x24", "-nolisten", "tcp", "-ac", "-noreset")
	// A writable *os.File lets Xvfb emit diagnostics without an os/exec
	// copy goroutine mutating a bytes.Buffer while the test inspects it.
	stderrFile, err := os.CreateTemp(t.TempDir(), "xvfb-stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stderrFile.Close() })
	cmd.Stderr = stderrFile
	stderrText := func() string {
		data, _ := os.ReadFile(stderrFile.Name())
		return string(data)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	type out struct {
		line string
		err  error
	}
	ready := make(chan out, 1)
	go func() { line, err := bufio.NewReader(stdout).ReadString('\n'); ready <- out{line, err} }()
	var num string
	select {
	case result := <-ready:
		if result.err != nil {
			t.Fatalf("headless server failed: %v / %s", result.err, stderrText())
		}
		num = strings.TrimSpace(result.line)
	case <-time.After(20 * time.Second):
		t.Fatalf("Xvfb failed to allocate private display: %s", stderrText())
	}
	if _, err := strconv.Atoi(num); err != nil {
		t.Fatalf("Xvfb returned invalid display number %q", num)
	}
	return ":" + num
}

func TestXgbRealHeadlessDisplayReadAndMutationProtocol(t *testing.T) {
	// Never consult the user account's X11 authentication store.
	privateAuth := filepath.Join(t.TempDir(), "private-no-auth")
	if err := os.WriteFile(privateAuth, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XAUTHORITY", privateAuth)
	display := startAdapterXvfb(t)
	var c *XgbConnection
	var err error
	for i := 0; i < 100; i++ {
		c, err = OpenWithSetup(t.Context(), display, func(*XgbConnection) error { return nil })
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("unable to connect to dedicated Xvfb display: %v", err)
	}
	defer c.Close()
	checkInlineReplies(t, display, c)
	setup := c.Setup()
	screen := c.DefaultScreen()
	if setup == nil || screen == nil || screen.WidthInPixels != 640 || screen.HeightInPixels != 480 {
		t.Fatalf("invalid Xvfb root geometry %+v", screen)
	}
	if first, last, valid := c.KeyboardRange(); !valid || first != setup.MinKeycode || last != setup.MaxKeycode {
		t.Fatalf("keyboard range %d..%d differs from setup %d..%d", first, last, setup.MinKeycode, setup.MaxKeycode)
	}
	if root, valid := c.DefaultRootGeometry(); !valid || root.Root != screen.Root || root.Width != screen.WidthInPixels || root.Height != screen.HeightInPixels || root.Depth != screen.RootDepth {
		t.Fatalf("compact root differs from X11 setup: %+v", root)
	}
	c.Sync()
	if _, lintShadow88 := c.GetGeometry(xproto.Drawable(screen.Root)).Reply(); lintShadow88 != nil {
		t.Fatalf("root geometry: %v", lintShadow88)
	}
	if pointer, lintShadow91 := c.QueryPointer(screen.Root).Reply(); lintShadow91 != nil || pointer == nil {
		t.Fatalf("root pointer: %v %v", pointer, lintShadow91)
	}
	if translated, lintShadow94 := c.TranslateCoordinates(screen.Root, screen.Root, 15, 23).Reply(); lintShadow94 != nil || translated.DstX != 15 || translated.DstY != 23 {
		t.Fatalf("coordinate translation: %+v %v", translated, lintShadow94)
	}
	atom, err := c.InternAtom(false, uint16(len("PF_TEST_PROPERTY")), "PF_TEST_PROPERTY").Reply()
	if err != nil || atom.Atom == 0 {
		t.Fatalf("intern property atom: %+v %v", atom, err)
	}
	if _, lintShadow101 := c.GetProperty(false, screen.Root, atom.Atom, xproto.AtomAny, 0, 32).Reply(); lintShadow101 != nil {
		t.Fatalf("property read: %v", lintShadow101)
	}
	winID, err := c.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if lintShadow108 := xproto.CreateWindowChecked(c.conn, screen.RootDepth, xproto.Window(winID), screen.Root, 10, 10, 100, 75, 0, xproto.WindowClassInputOutput, screen.RootVisual, 0, nil).Check(); lintShadow108 != nil {
		t.Fatalf("create private test window: %v", lintShadow108)
	}
	if err := c.MapWindowChecked(0).Check(); err == nil {
		t.Fatal("MapWindow accepted a missing window")
	}
	if lintShadow111 := c.MapWindowChecked(xproto.Window(winID)).Check(); lintShadow111 != nil {
		t.Fatalf("map test window: %v", lintShadow111)
	}
	if lintShadow114 := c.ConfigureWindowChecked(xproto.Window(winID), xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowWidth, []uint32{23, 34, 125}).Check(); lintShadow114 != nil {
		t.Fatalf("configure test window: %v", lintShadow114)
	}
	geom, err := c.GetGeometry(xproto.Drawable(winID)).Reply()
	if err != nil || geom.Width != 125 || geom.X != 23 || geom.Y != 34 {
		t.Fatalf("applied window geometry %+v %v", geom, err)
	}
	if img, lintShadow121 := c.GetImage(xproto.ImageFormatZPixmap, xproto.Drawable(screen.Root), 0, 0, 2, 2, 0xffffffff).Reply(); lintShadow121 != nil || img == nil {
		t.Fatalf("read back synthetic display framebuffer: %+v %v", img, lintShadow121)
	}
	pixID, err := c.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if lintShadow128 := xproto.CreatePixmapChecked(c.conn, screen.RootDepth, xproto.Pixmap(pixID), xproto.Drawable(screen.Root), 4, 4).Check(); lintShadow128 != nil {
		t.Fatalf("create synthetic pixmap: %v", lintShadow128)
	}
	if lintShadow131 := c.FreePixmap(xproto.Pixmap(pixID)).Check(); lintShadow131 != nil {
		t.Fatalf("free owned pixmap: %v", lintShadow131)
	}
	mapping, err := c.GetKeyboardMapping(setup.MinKeycode, 1).Reply()
	if err != nil || mapping == nil {
		t.Fatalf("keyboard map query: %+v %v", mapping, err)
	}
	if err := c.InitXTest(); err == nil {
		key := byte(setup.MinKeycode)
		if lintShadow140 := c.FakeInputChecked(xproto.KeyPress, key, 0, screen.Root, 0, 0, 0).Check(); lintShadow140 != nil {
			t.Fatalf("XTEST key press: %v", lintShadow140)
		}
		if lintShadow143 := c.FakeInputChecked(xproto.KeyRelease, key, 0, screen.Root, 0, 0, 0).Check(); lintShadow143 != nil {
			t.Fatalf("XTEST key release: %v", lintShadow143)
		}
	} else {
		t.Logf("Xvfb did not advertise XTEST: %v", err)
	}
	if err := c.InitComposite(); err == nil {
		missing, lintShadow150 := c.NewID()
		if lintShadow150 != nil {
			t.Fatal(lintShadow150)
		}
		// An unredirected window is not a valid named pixmap. The checked
		// request must surface a protocol error rather than falsely succeed.
		bad := c.NameWindowPixmap(xproto.Window(0), xproto.Pixmap(missing)).Check()
		if bad == nil || strings.Contains(bad.Error(), "Cannot call 'Check'") {
			t.Fatalf("invalid compositor pixmap did not produce checked protocol error: %v", bad)
		}
	} else {
		t.Logf("Xvfb did not advertise Composite: %v", err)
	}
	// A checked SendEvent is allowed only within this headless server.
	event := make([]byte, 32)
	event[0] = 33 // X11 ClientMessage event type
	event[1] = 8  // data format
	binary.LittleEndian.PutUint32(event[4:8], winID)
	binary.LittleEndian.PutUint32(event[8:12], uint32(atom.Atom))
	if err := c.SendEventChecked(false, xproto.Window(winID), 0, string(event)).Check(); err != nil {
		t.Fatalf("headless client event: %v", err)
	}
	if err := c.InitRandR(); err == nil {
		resources, lintShadow173 := c.GetScreenResourcesCurrent(screen.Root).Reply()
		if lintShadow173 != nil {
			t.Fatalf("RandR resources: %v", lintShadow173)
		}
		if resources != nil {
			if _, lintShadow178 := c.GetOutputPrimary(screen.Root).Reply(); lintShadow178 != nil {
				t.Fatalf("Xvfb RandR primary lookup: %v", lintShadow178)
			}
			if _, lintShadow181 := c.GetOutputInfo(0, resources.ConfigTimestamp).Reply(); lintShadow181 == nil {
				t.Fatal("unknown RandR output returned valid information")
			}
			if _, lintShadow184 := c.GetCrtcInfo(0, resources.ConfigTimestamp).Reply(); lintShadow184 == nil {
				t.Fatal("unknown RandR CRTC returned valid information")
			}
			if len(resources.Outputs) > 0 {
				primary, lintShadow188 := c.GetOutputPrimary(screen.Root).Reply()
				if lintShadow188 != nil {
					t.Fatalf("RandR primary output: %v", lintShadow188)
				}
				_ = primary
				info, lintShadow188 := c.GetOutputInfo(resources.Outputs[0], resources.ConfigTimestamp).Reply()
				if lintShadow188 != nil {
					t.Fatalf("RandR output info: %v", lintShadow188)
				}
				if info != nil && info.Crtc != 0 {
					if _, crtcErr := c.GetCrtcInfo(info.Crtc, resources.ConfigTimestamp).Reply(); crtcErr != nil {
						t.Fatalf("RandR CRTC info: %v", crtcErr)
					}
				}
			}
		}
	} else {
		t.Logf("Xvfb did not advertise RandR: %v", err)
	}
	// The fake desktop is the only recipient of requests and is removed at
	// test cleanup. No host display is used or even consulted.
	if got := os.Getenv("DISPLAY"); got == display {
		t.Fatalf("test unexpectedly inherited its private display from the host: %q", got)
	}
}

// Exercise the six checked slots, the larger batch path, and subsequent
// slot reuse and image framing on an independent connection.
func checkInlineReplies(t *testing.T, display string, oracle *XgbConnection) {
	t.Helper()
	rootOnly, openErr := OpenInlineRootWithSetup(t.Context(), display, func(c *XgbConnection) error {
		got, ok := c.DefaultRootGeometry()
		want, valid := oracle.DefaultRootGeometry()
		if !ok || !valid || got != want || c.conn.SetupBytes != nil {
			t.Errorf("root-only setup = %+v, expected %+v", got, want)
		}
		_, err := c.GetGeometry(xproto.Drawable(got.Root)).Reply()
		return err
	})
	if openErr != nil {
		t.Fatal(openErr)
	}
	rootOnly.Close()
	inline, err := OpenInlineWithSetup(t.Context(), display, func(*XgbConnection) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer inline.Close()
	checkInlineConfigure(t, inline, oracle)
	checkInlinePointer(t, inline, oracle)
	names := [...]string{"_NET_CLIENT_LIST", "_NET_FRAME_EXTENTS", "_NET_WM_PID", "_MOTIF_WM_HINTS", "_NET_SUPPORTED", "_NET_MOVERESIZE_WINDOW", "_NET_WM_STATE"}
	for _, batch := range [][]string{names[:6], names[:], names[3:]} {
		var got [len(names)]xproto.Atom
		if resolveErr := inline.InternAtoms(batch, got[:len(batch)]); resolveErr != nil {
			t.Fatal(resolveErr)
		}
		for i, name := range batch {
			reply, readErr := oracle.InternAtom(true, uint16(len(name)), name).Reply()
			if readErr != nil || reply == nil || got[i] == 0 || reply.Atom != got[i] {
				t.Fatalf("atom %q in batch of %d = %d, server returned %+v (%v)", name, len(batch), got[i], reply, readErr)
			}
		}
	}

	// An early return from the image visitor must still drain the frame.
	root := xproto.Drawable(oracle.DefaultScreen().Root)
	rejected := errors.New("rejected image")
	for _, tc := range []struct {
		conn          *XgbConnection
		width, height uint16
	}{
		{inline, 128, 64},
		{oracle, 256, 128},
		{oracle, 511, 479},
	} {
		err = tc.conn.ReadImagePayload(root, 0, 0, tc.width, tc.height, func(_ byte, size int, payload io.Reader) error {
			if size != int(tc.width)*int(tc.height)*4 {
				t.Errorf("image payload size = %d", size)
			}
			var first [4]byte
			if _, readErr := io.ReadFull(payload, first[:]); readErr != nil {
				return readErr
			}
			return rejected
		})
		if !errors.Is(err, rejected) {
			t.Fatalf("image visitor error = %v", err)
		}
		if geo, readErr := tc.conn.GetGeometry(root).Reply(); readErr != nil || geo == nil || geo.Width != 640 || geo.Height != 480 {
			t.Fatalf("geometry after rejected image = %+v, %v", geo, readErr)
		}
	}
}

// A pending error must be consumed by its own cookie. The page after it
// and the subsequent direct page each retain their own payload.
func checkPropertyPages(t *testing.T, inline, oracle *XgbConnection, id xproto.Window) {
	t.Helper()
	data := []byte("abcdefghijklm")
	if err := xproto.ChangePropertyChecked(oracle.conn, xproto.PropModeReplace, id, xproto.AtomWmName, xproto.AtomString, 8, uint32(len(data)), data).Check(); err != nil {
		t.Fatal(err)
	}
	r := xproto.PropertyRead{Window: id, Property: xproto.AtomWmName, Type: xproto.AtomString, Length: 2}
	pending := xproto.MapWindowChecked(inline.conn, 0)
	first, err := inline.ReadPropertyPage(r, 1)
	if err != nil || first == nil || first.BytesAfter != 1 || string(first.Value) != "efghijkl" {
		t.Fatalf("queued property page = %+v (%v)", first, err)
	}
	if _, ok := errors.AsType[xproto.WindowError](pending.Check()); !ok {
		t.Fatal("lost pending window error")
	}
	for _, conn := range []*XgbConnection{inline, oracle} {
		if _, readErr := conn.ReadPropertyPage(r, 4); readErr == nil {
			t.Fatal("accepted offset past end")
		}
		last, readErr := conn.ReadPropertyPage(r, 3)
		if readErr != nil || last == nil || last.BytesAfter != 0 || string(last.Value) != "m" || string(first.Value) != "efghijkl" {
			t.Fatalf("final property page = %+v after %+v (%v)", last, first, readErr)
		}
	}
}

// Reuse the first checked slot for both void requests and ordinary replies.
func checkInlineConfigure(t *testing.T, inline, oracle *XgbConnection) {
	t.Helper()
	id, err := xproto.NewWindowId(oracle.conn)
	if err != nil {
		t.Fatal(err)
	}
	screen := oracle.DefaultScreen()
	if createErr := xproto.CreateWindowChecked(oracle.conn, screen.RootDepth, id, screen.Root,
		13, 17, 80, 70, 0, xproto.WindowClassInputOutput, screen.RootVisual, 0, nil).Check(); createErr != nil {
		t.Fatal(createErr)
	}
	const size = xproto.ConfigWindowWidth | xproto.ConfigWindowHeight
	rejected := inline.ConfigureWindowChecked(id, size, []uint32{0, 110})
	if checkErr := rejected.Check(); checkErr == nil {
		t.Fatal("zero width accepted")
	} else if _, ok := errors.AsType[xproto.ValueError](checkErr); !ok {
		t.Fatalf("invalid size returned %T, want BadValue", checkErr)
	}
	var geo xproto.CompletedGeometry
	if !inline.ReadInlineProperties(xproto.Drawable(id), nil, nil, &geo) {
		t.Fatal("missing inline geometry")
	}
	if got, readErr := geo.Reply(); readErr != nil || got == nil || got.Width != 80 || got.Height != 70 {
		t.Fatalf("geometry after rejected configuration = %+v, %v", got, readErr)
	}
	if resizeErr := inline.ConfigureWindowChecked(id, size, []uint32{140, 110}).Check(); resizeErr != nil {
		t.Fatal(resizeErr)
	}
	if got, readErr := oracle.GetGeometry(xproto.Drawable(id)).Reply(); readErr != nil || got == nil || got.Width != 140 || got.Height != 110 {
		t.Fatalf("independent geometry after checked resize = %+v, %v", got, readErr)
	}
	checkPropertyPages(t, inline, oracle, id)
	if destroyErr := xproto.DestroyWindowChecked(oracle.conn, id).Check(); destroyErr != nil {
		t.Fatal(destroyErr)
	}
	if checkErr := inline.ConfigureWindowChecked(id, size, []uint32{75, 60}).Check(); checkErr == nil {
		t.Fatal("destroyed window accepted")
	} else if _, ok := errors.AsType[xproto.WindowError](checkErr); !ok {
		t.Fatalf("destroyed window returned %T, want BadWindow", checkErr)
	}
}

func checkInlinePointer(t *testing.T, inline, oracle *XgbConnection) {
	t.Helper()
	root := oracle.DefaultScreen().Root
	if err := inline.SendInputChecked(root, xproto.MotionNotify, 0, 23, 37); err == nil {
		t.Fatal("motion succeeded before XTEST initialization")
	}
	if err := inline.InitXTest(); err != nil {
		return // This X server may lack XTEST.
	}
	if err := inline.SendInputChecked(^xproto.Window(0), xproto.MotionNotify, 0, 23, 37); err == nil {
		t.Fatal("missing XTEST error for invalid root")
	}
	if err := inline.SendInputChecked(root, xproto.MotionNotify, 0, 151, 19); err != nil {
		t.Fatal(err)
	}
	q, err := oracle.QueryPointer(root).Reply()
	if err != nil || q == nil || !q.SameScreen || q.Root != root || q.RootX != 151 || q.RootY != 19 {
		t.Fatalf("pointer after checked motion = %+v, %v", q, err)
	}
}
