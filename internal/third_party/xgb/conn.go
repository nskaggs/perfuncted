package xgb

/*
conn.go contains a couple of functions that do some real dirty work related
to the initial connection handshake with X.

This code is largely unmodified from the original XGB package that I forked.
*/

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

type displayTransport interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

// connect connects to the X server given in the 'display' string,
// and does all the necessary setup handshaking.
// If 'display' is empty it will be taken from os.Getenv("DISPLAY").
// Note that you should read and understand the "Connection Setup" of the
// X Protocol Reference Manual before changing this function:
// http://goo.gl/4zGQg
func (c *Conn) connect(display string) error {
	err := c.dial(display)
	if err != nil {
		return err
	}

	return c.postConnect("")
}

// connectContext keeps the original authentication/setup implementation but
// interrupts the setup socket on cancellation or a fixed deadline.
func (c *Conn) connectContext(ctx context.Context, display string, check PeerCheck, bind AbortBinder, initBackend func(*Conn) error) error {
	// Keep the caller's setup bound when it is already at least as strict.
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	dialCtx := ctx
	if check != nil {
		// Bound the local identity probe independently of the setup deadline.
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > time.Second {
			var cancel context.CancelFunc
			dialCtx, cancel = context.WithTimeout(ctx, time.Second)
			defer cancel()
		}
	}
	if err := c.dialContext(dialCtx, display); err != nil {
		return err
	}
	// A peer check must run on this socket before sending X11 setup data.
	if check != nil {
		if err := check(c.conn); err != nil {
			_ = c.conn.Close()
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		_ = c.conn.Close()
		return err
	}
	return c.handshakeContext(ctx, bind, initBackend)
}

func (c *Conn) interruptSetup() {
	if c.backendReady.Load() {
		c.Abort()
	} else {
		_ = c.conn.Close()
	}
}

func (c *Conn) handshakeContext(ctx context.Context, bind AbortBinder, initBackend func(*Conn) error) error {
	// Before postNewConn publishes the queues only the socket can be closed.
	// Keep the same cancellation registration through backend initialization.
	var stop func() bool
	if bind == nil || !bind(ctx, c.interruptSetup) {
		stop = context.AfterFunc(ctx, c.interruptSetup)
	}
	err := c.handshake(ctx)
	if err == nil && initBackend != nil {
		if _, err = postNewConn(c); err == nil {
			c.backendReady.Store(true)
			if ctx.Err() == nil {
				err = initBackend(c)
			}
		}
	}
	if stop != nil {
		stop()
	}
	if canceled := ctx.Err(); canceled != nil {
		err = canceled
	}
	if err != nil {
		c.interruptSetup()
	}
	return err
}

func (c *Conn) handshake(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	if err := c.conn.SetDeadline(deadline); err != nil {
		return err
	}
	err := c.postConnect("")
	_ = c.conn.SetDeadline(time.Time{})
	if err != nil {
		var timedOut net.Error
		if errors.As(err, &timedOut) && timedOut.Timeout() {
			return context.DeadlineExceeded
		}
		return err
	}
	return ctx.Err()
}

// connect init from to the net.Conn,
func (c *Conn) connectNet(netConn net.Conn) error {
	c.conn = netConn
	return c.postConnect("")
}

// connectNetWithCookieHex initializes the X connection using an existing net.Conn and a hex-encoded
// authentication cookie. The cookieHex parameter should be a 32-character hex string representing
// the MIT-MAGIC-COOKIE-1 authentication data.
func (c *Conn) connectNetWithCookieHex(netConn net.Conn, cookieHex string) error {
	c.conn = netConn
	return c.postConnect(cookieHex)
}

// do the postConnect action after Conn get it's underly net.Conn
func (c *Conn) postConnect(cookieHex string) error {
	// Stage the selected cookie directly in its final slot. The only
	// supported setup messages are unauthenticated or MIT-MAGIC-COOKIE-1.
	const paddedNameSize = (len(magicCookieName) + 3) &^ 3
	const cookieOffset = 12 + paddedNameSize
	var request [cookieOffset + 16]byte
	var authName string
	var authData []byte
	var err error

	if cookieHex == "" {
		authName, authData, err = readAuthority(c.host, c.display, request[cookieOffset:])
	} else {
		authName, authData, err = readAuthorityFromCookieHex(cookieHex)
		if err != nil {
			// Early return with the magic cookie decoding error description.
			// Server using magic cookie is surely not allowing to connect without authentication.
			return fmt.Errorf("failed to use provided cookie: %w", err)
		}
	}

	noauth := false
	if err != nil {
		Logger.Printf("Could not get authority info: %v", err)
		Logger.Println("Trying connection without authority info...")
		authName = ""
		authData = []byte{}
		noauth = true
	}

	// Assume that the authentication protocol is "MIT-MAGIC-COOKIE-1".
	if !noauth && (authName != magicCookieName || len(authData) != 16) {
		return errors.New("unsupported auth protocol " + authName)
	}

	buf := request[:12+Pad(len(authName))+Pad(len(authData))]
	buf[0] = 0x6c
	buf[1] = 0
	Put16(buf[2:], 11)
	Put16(buf[4:], 0)
	Put16(buf[6:], uint16(len(authName)))
	Put16(buf[8:], uint16(len(authData)))
	Put16(buf[10:], 0)
	copy(buf[12:], []byte(authName))
	copy(buf[12+Pad(len(authName)):], authData)
	if err = c.writeBuffer(buf); err != nil {
		return err
	}

	var head []byte
	var input io.Reader = c.conn
	if c.RootHeader != nil {
		c.inlineReader = takeRootReader(c.conn)
		input = c.inlineReader
		head = c.RootHeader[:8]
	} else {
		head = make([]byte, 8)
	}
	if _, err = io.ReadFull(input, head); err != nil {
		return err
	}
	code := head[0]
	reasonLen := int(head[1])
	major := Get16(head[2:])
	minor := Get16(head[4:])
	dataLen := Get16(head[6:])

	if major != 11 || minor != 0 {
		return fmt.Errorf("x protocol version mismatch: %d.%d", major, minor)
	}

	if c.RootHeader != nil && code != 0 {
		if code != 1 {
			return errors.New("xgb: missing default screen")
		}
		return c.readRootSetup(int(dataLen) * 4)
	}
	reply := make([]byte, int(dataLen)*4+8)
	copy(reply, head)
	if _, err = io.ReadFull(input, reply[8:]); err != nil {
		return err
	}

	if code == 0 {
		if reasonLen > len(reply)-8 {
			return io.ErrUnexpectedEOF
		}
		reason := reply[8 : 8+reasonLen]
		return fmt.Errorf("x protocol authentication refused: %s",
			string(reason))
	}

	// Unfortunately, it isn't really feasible to read the setup bytes here,
	// since the code to do so is in a different package.
	// Users must call 'xproto.Setup(X)' to get the setup info.
	c.SetupBytes = reply

	// But also read stuff that we *need* to get started.
	c.setupResourceIdBase = Get32(reply[12:])
	c.setupResourceIdMask = Get32(reply[16:])

	return nil
}

// dial initializes the actual net connection with X.
func (c *Conn) dial(display string) error {
	return c.dialContext(context.Background(), display)
}

func (c *Conn) dialContext(ctx context.Context, display string) error {
	if len(display) == 0 {
		display = os.Getenv("DISPLAY")
	}

	display0 := display
	if len(display) == 0 {
		return errors.New("empty display string")
	}

	colonIdx := strings.LastIndex(display, ":")
	if colonIdx < 0 {
		return errors.New("bad display string: " + display0)
	}

	var protocol, socket string

	if display[0] == '/' {
		socket = display[0:colonIdx]
	} else {
		slashIdx := strings.LastIndex(display, "/")
		if slashIdx >= 0 {
			protocol = display[0:slashIdx]
			c.host = display[slashIdx+1 : colonIdx]
		} else {
			c.host = display[0:colonIdx]
		}
	}

	display = display[colonIdx+1 : len(display)]
	if len(display) == 0 {
		return errors.New("bad display string: " + display0)
	}

	var scr string
	dotIdx := strings.LastIndex(display, ".")
	if dotIdx < 0 {
		c.display = display[0:]
	} else {
		c.display = display[0:dotIdx]
		scr = display[dotIdx+1:]
	}

	var err error
	c.DisplayNumber, err = strconv.Atoi(c.display)
	if err != nil || c.DisplayNumber < 0 {
		return errors.New("bad display string: " + display0)
	}

	if len(scr) != 0 {
		c.DefaultScreen, err = strconv.Atoi(scr)
		if err != nil {
			return errors.New("bad display string: " + display0)
		}
	}

	// Connect to server
	if socket == "" && c.host != "" && c.host != "unix" {
		if protocol == "" {
			protocol = "tcp"
		}
		c.conn, err = (&net.Dialer{}).DialContext(ctx, protocol,
			c.host+":"+strconv.Itoa(6000+c.DisplayNumber))
	} else {
		if socket != "" {
			socket += ":" + c.display
		} else {
			c.host = ""
			socket = "/tmp/.X11-unix/X" + c.display
		}
		if c.inlineResponses && c.RootHeader != nil {
			c.conn, err = dialLocalRoot(ctx, socket)
		} else {
			c.conn, err = dialUnixDisplay(ctx, socket)
		}
	}

	if err != nil {
		return errors.New("cannot connect to " + display0 + ": " + err.Error())
	}
	return nil
}

func dialUnixDisplay(ctx context.Context, name string) (displayTransport, error) {
	local, err := (&net.Dialer{}).DialUnix(ctx, "unix", nil, &net.UnixAddr{Name: name, Net: "unix"})
	if err != nil {
		return nil, err
	}
	return local, nil
}

// readRootSetup uses the inline reply reader for the variable-length setup
// body. Keep keycode bounds before reading the selected screen header.
func (c *Conn) readRootSetup(remaining int) error {
	const screenSize = 40
	r := c.inlineReader
	take := func(n int, retain bool) error {
		if n > remaining {
			return io.ErrUnexpectedEOF
		}
		remaining -= n
		if retain {
			_, err := io.ReadFull(r, c.RootHeader[:n])
			return err
		}
		// Drain only the declared setup bytes. Once the reader is
		// empty, large visual lists can bypass its small buffer.
		if n-r.Buffered() >= r.Size() {
			switch c.conn.(type) {
			case *net.UnixConn, *os.File:
				drained, err := r.Discard(r.Buffered())
				if err != nil {
					return err
				}
				return skipLocalVisuals(c.conn, n-drained)
			}
		}
		_, err := r.Discard(n)
		return err
	}
	// The eight-byte setup prefix was consumed before selecting this path.
	h := c.RootHeader
	if err := take(32, true); err != nil {
		return err
	}
	c.setupResourceIdBase = Get32(h[4:])
	c.setupResourceIdMask = Get32(h[8:])
	c.RootKeycodes = [2]byte{h[26], h[27]}
	c.rootMaxRequest = Get16(h[18:])
	if c.DefaultScreen < 0 || c.DefaultScreen >= int(h[20]) {
		return errors.New("xgb: missing default screen")
	}
	if err := take(Pad(int(Get16(h[16:])))+8*int(h[21]), false); err != nil {
		return err
	}
	for i := 0; i < c.DefaultScreen; i++ {
		if err := take(screenSize, true); err != nil {
			return err
		}
		for range int(h[39]) {
			if err := take(8, true); err != nil {
				return err
			}
			if err := take(24*int(Get16(h[2:])), false); err != nil {
				return err
			}
		}
	}
	if err := take(screenSize, true); err != nil {
		return err
	}
	return take(remaining, false)
}

// MaximumRequestLength returns the setup limit in four-byte units.
func (c *Conn) MaximumRequestLength() uint16 {
	if c.RootHeader != nil {
		return c.rootMaxRequest
	}
	if len(c.SetupBytes) < 28 {
		return 0
	}
	return Get16(c.SetupBytes[26:])
}

// The concrete socket keeps this temporary storage on the caller's stack.
func skipLocalVisuals(transport displayTransport, n int) error {
	var buf [4096]byte
	for n > 0 {
		var read int
		var err error
		chunk := buf[:min(n, len(buf))]
		switch socket := transport.(type) {
		case *os.File:
			read, err = socket.Read(chunk)
		case *net.UnixConn:
			read, err = socket.Read(chunk)
		default:
			return errors.New("xgb: expected local setup transport")
		}
		n -= read
		if err != nil && n > 0 {
			return err
		}
	}
	return nil
}
