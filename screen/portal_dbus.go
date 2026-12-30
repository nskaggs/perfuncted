//go:build linux
// +build linux

package screen

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/capturepng"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"golang.org/x/sys/unix"
)

var _ Screenshotter = (*PortalDBusBackend)(nil)

// GrabFullHash returns a fast pixel hash of the entire screen.
func (b *PortalDBusBackend) GrabFullHash(ctx context.Context) (uint32, error) {
	return b.GrabRegionHash(ctx, image.Rectangle{})
}

// GrabRegionHash returns a fast pixel hash of rect.
func (b *PortalDBusBackend) GrabRegionHash(ctx context.Context, rect image.Rectangle) (uint32, error) {
	img, err := b.Grab(ctx, rect)
	if err != nil {
		return 0, err
	}
	return capturedPixelHash(ctx, img)
}

// PortalDBusBackend captures the screen via the xdg-desktop-portal Screenshot
// interface (org.freedesktop.portal.Screenshot). Each Grab call takes a full
// workspace screenshot and returns the cropped region. No PipeWire required.
//
// The compositor may show a one-time consent dialog on first use; once granted
// the permission is remembered. Sandboxed (Flatpak) environments may require
// additional portal permissions.
type PortalDBusBackend struct {
	conn *dbus.Conn

	captureOnce sync.Once
	captureGate chan struct{}
	healthMu    sync.RWMutex
	lastFailure string
	timeoutMu   sync.RWMutex
	policyLimit time.Duration
}

const (
	portalDest  = "org.freedesktop.portal.Desktop"
	portalPath  = "/org/freedesktop/portal/desktop"
	portalSsIf  = "org.freedesktop.portal.Screenshot"
	portalReqIf = "org.freedesktop.portal.Request"
	// portalProtocolTimeout bounds a response request because the portal
	// protocol provides no caller-configurable consent deadline.
	portalProtocolTimeout = 30 * time.Second
	portalCloseTimeout    = 100 * time.Millisecond
)

// portalCaptureTimeout returns the smaller of the caller policy and the
// portal protocol ceiling. A portal screenshot always captures and decodes a
// full workspace image, so it is deliberately unsuitable for tight polling.
func portalCaptureTimeout(policyLimit time.Duration) time.Duration {
	if policyLimit <= 0 || policyLimit > portalProtocolTimeout {
		return portalProtocolTimeout
	}
	return policyLimit
}

func (b *PortalDBusBackend) initCaptureGate() {
	b.captureOnce.Do(func() {
		b.captureGate = make(chan struct{}, 1)
		b.policyLimit = portalProtocolTimeout
	})
}

func (b *PortalDBusBackend) captureTimeoutPolicy() (policy, effective time.Duration) {
	b.initCaptureGate()
	b.timeoutMu.RLock()
	policy = b.policyLimit
	b.timeoutMu.RUnlock()
	return policy, portalCaptureTimeout(policy)
}

// SetCaptureTimeout sets the session policy limit for portal requests. The
// protocol ceiling remains authoritative even when the policy is larger.
func (b *PortalDBusBackend) SetCaptureTimeout(policyLimit time.Duration) {
	if b == nil {
		return
	}
	b.initCaptureGate()
	b.timeoutMu.Lock()
	b.policyLimit = policyLimit
	b.timeoutMu.Unlock()
}

// Diagnostics reports the bounded cost, serialization, timeout, and latest
// failure state of this portal backend.
func (b *PortalDBusBackend) Diagnostics() []string {
	if b == nil {
		return []string{"backend unavailable"}
	}
	policy, timeout := b.captureTimeoutPolicy()
	b.healthMu.RLock()
	lastFailure := b.lastFailure
	b.healthMu.RUnlock()
	diagnostics := []string{
		"capture cost: every request captures and decodes a full-screen PNG",
		"capture concurrency: requests are serialized per backend",
		"high-frequency waits: unsupported because each read is a full-screen capture",
		fmt.Sprintf("capture timeout: policy %s, protocol ceiling %s, effective %s", policy, portalProtocolTimeout, timeout),
	}
	if lastFailure != "" {
		diagnostics = append(diagnostics, "last failure: "+lastFailure)
	} else {
		diagnostics = append(diagnostics, "connection health: no recorded failures")
	}
	return diagnostics
}

func (b *PortalDBusBackend) recordFailure(err error) {
	if b == nil || err == nil {
		return
	}
	// Capture URIs are supplied by the portal and may include private file
	// names or access tokens. Diagnostics are retained independently of the
	// immediate operation, so never publish those paths or unbounded text.
	message := err.Error()
	switch {
	case strings.HasPrefix(message, "screen/portal: parse URI "):
		message = "screen/portal: invalid screenshot URI"
	case strings.HasPrefix(message, "screen/portal: open "):
		message = "screen/portal: unable to open screenshot file"
	case strings.HasPrefix(message, "screen/portal: close root for "):
		message = "screen/portal: unable to close screenshot directory"
	case strings.HasPrefix(message, "screen/portal: close "):
		message = "screen/portal: unable to close screenshot file"
	case strings.Contains(message, "file://"):
		message = "screen/portal: screenshot URI failure"
	}
	const maximumDiagnosticBytes = 256
	if len(message) > maximumDiagnosticBytes {
		message = message[:maximumDiagnosticBytes]
		for len(message) > 0 && !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	b.healthMu.Lock()
	b.lastFailure = message
	b.healthMu.Unlock()
}

func fileURIPath(fileURI string) (string, error) {
	const prefix = "file://"
	if !strings.HasPrefix(fileURI, prefix) {
		return "", fmt.Errorf("unsupported URI scheme")
	}
	path := strings.TrimPrefix(fileURI, prefix)
	// A file URI can encode literal question marks and hashes as %3F/%23,
	// but unescaped delimiters begin URI query or fragment components.
	if strings.ContainsAny(path, "?#") {
		return "", fmt.Errorf("screenshot file URI contains query or fragment")
	}
	switch {
	case strings.HasPrefix(path, "/"):
	case strings.HasPrefix(path, "localhost/"):
		path = "/" + strings.TrimPrefix(path, "localhost/")
	default:
		return "", fmt.Errorf("unsupported file URI host")
	}

	var b strings.Builder
	b.Grow(len(path))
	for i := 0; i < len(path); i++ {
		if path[i] != '%' {
			b.WriteByte(path[i])
			continue
		}
		if i+2 >= len(path) {
			return "", fmt.Errorf("truncated escape")
		}
		v, err := strconv.ParseUint(path[i+1:i+3], 16, 8)
		if err != nil {
			return "", fmt.Errorf("invalid escape %q", path[i:i+3])
		}
		b.WriteByte(byte(v))
		i += 2
	}
	decoded := b.String()
	if strings.IndexByte(decoded, 0) >= 0 || !utf8.ValidString(decoded) {
		return "", fmt.Errorf("screenshot URI path contains invalid UTF-8 or NUL")
	}
	return decoded, nil
}

func portalUniqueName(names []string) (string, error) {
	for _, name := range names {
		if strings.HasPrefix(name, ":") {
			return name, nil
		}
	}
	return "", fmt.Errorf("no unique bus name available")
}

func portalRequestPath(uniqueName, token string) dbus.ObjectPath {
	sender := strings.ReplaceAll(strings.TrimPrefix(uniqueName, ":"), ".", "_")
	return dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + sender + "/" + token)
}

func portalSignalMatches(sig *dbus.Signal, paths ...dbus.ObjectPath) bool {
	if sig == nil {
		return false
	}
	for _, path := range paths {
		if path != "" && sig.Path == path {
			return true
		}
	}
	return false
}

// NewPortalDBusBackendForBus verifies that the xdg-desktop-portal Screenshot
// interface is reachable on the session bus at addr.
func NewPortalDBusBackendForBus(addr string) (*PortalDBusBackend, error) {
	return NewPortalDBusBackendForBusContext(context.Background(), addr)
}

// NewPortalDBusBackendForBusContext verifies portal availability while
// honoring ctx during session-bus setup and service discovery.
func NewPortalDBusBackendForBusContext(ctx context.Context, addr string) (*PortalDBusBackend, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if contextutil.NoninteractiveStartup(ctx) {
		return nil, fmt.Errorf("screen/portal: explicit screen capability selection required for possible consent")
	}
	if addr == "" {
		return nil, fmt.Errorf("screen/portal: D-Bus session unset")
	}
	conn, err := dbusutil.SessionBusAddressContext(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("screen/portal: D-Bus session: %w", err)
	}
	if err := checkScreenshotPortal(ctx, conn); err != nil {
		return nil, errors.Join(fmt.Errorf("screen/portal: %w", err), conn.Close())
	}
	// This connection belongs to one backend. Keep its response match until
	// Close so capture completion never has to wait for a RemoveMatch reply.
	if matchErr := conn.AddMatchSignalContext(ctx,
		dbus.WithMatchSender(portalDest),
		dbus.WithMatchInterface(portalReqIf),
		dbus.WithMatchMember("Response"),
	); matchErr != nil {
		return nil, errors.Join(fmt.Errorf("screen/portal: subscribe to screenshot responses: %w", matchErr), conn.Close())
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, errors.Join(ctxErr, conn.Close())
	}
	backend := &PortalDBusBackend{conn: conn}
	backend.initCaptureGate()
	return backend, nil
}

// The desktop portal's owner may expose interfaces other than Screenshot.
// Read only the interface version here. Authorization belongs to each request.
func checkScreenshotPortal(ctx context.Context, conn *dbus.Conn) error {
	present, err := dbusutil.HasServiceContext(ctx, conn, portalDest)
	if err != nil {
		return fmt.Errorf("inspect session bus: %w", err)
	}
	if !present {
		return fmt.Errorf("%s not on session bus", portalDest)
	}
	var version dbus.Variant
	obj := conn.Object(portalDest, portalPath)
	if err := obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", dbus.FlagNoAutoStart, portalSsIf, "version").Store(&version); err != nil {
		return fmt.Errorf("Screenshot interface unavailable: %w", err)
	}
	if v, ok := version.Value().(uint32); !ok || v == 0 {
		return errors.New("Screenshot interface reported an invalid version")
	}
	return nil
}

// Grab takes a full workspace screenshot via the portal and returns the
// requested rectangle. The portal may show a consent dialog on first use.
func (b *PortalDBusBackend) Grab(ctx context.Context, rect image.Rectangle) (img image.Image, err error) { //nolint:gocyclo
	ctx = contextutil.Default(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("screen/portal: grab canceled: %w", ctxErr)
	}
	// Only the zero rectangle requests a full-workspace capture. Other
	// empty or inverted rectangles must never silently request full pixels.
	if rect != (image.Rectangle{}) && rect.Empty() {
		return nil, fmt.Errorf("screen/portal: invalid empty capture region %v", rect)
	}
	if b == nil || b.conn == nil {
		return nil, fmt.Errorf("screen/portal: backend not initialised")
	}
	requestPolicy, requestTimeout := b.captureTimeoutPolicy()
	requestCtx, requestCancel := context.WithTimeout(ctx, requestTimeout)
	defer requestCancel()
	requestError := func() error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("screen/portal: screenshot canceled: %w", ctxErr)
		}
		return portalScreenshotTimeoutError(requestPolicy, portalProtocolTimeout, requestTimeout)
	}
	defer func() {
		if err != nil {
			b.recordFailure(err)
		}
	}()
	// Admission and the portal request share one capture budget.
	select {
	case b.captureGate <- struct{}{}:
		defer func() { <-b.captureGate }()
	case <-requestCtx.Done():
		return nil, requestError()
	}
	if requestCtx.Err() != nil {
		return nil, requestError()
	}
	// Build a unique token; the portal embeds it in the request handle path.
	token := fmt.Sprintf("pf%d", time.Now().UnixNano())

	// Listen for all portal screenshot responses before making the request so we
	// do not miss a fast reply if the returned handle differs from the predicted
	// path.
	uniqueName, err := portalUniqueName(b.conn.Names())
	if err != nil {
		return nil, fmt.Errorf("screen/portal: %w", err)
	}
	expectedHandlePath := portalRequestPath(uniqueName, token)
	// Signal matching on a shared godbus connection is additive: another
	// subscriber can cause a forged or unrelated signal to reach this channel.
	// Resolve the current unique portal owner for this screenshot transaction.
	var portalOwner string
	if err := b.conn.BusObject().CallWithContext(requestCtx, "org.freedesktop.DBus.GetNameOwner", 0, portalDest).Store(&portalOwner); err != nil {
		return nil, fmt.Errorf("screen/portal: resolve screenshot signal owner: %w", err)
	}
	if portalOwner == "" {
		return nil, fmt.Errorf("screen/portal: screenshot signal owner is empty")
	}

	ch := make(chan *dbus.Signal, 4)
	b.conn.Signal(ch)
	defer b.conn.RemoveSignal(ch)

	obj := b.conn.Object(portalOwner, portalPath)
	opts := map[string]dbus.Variant{
		"handle_token": dbus.MakeVariant(token),
		"interactive":  dbus.MakeVariant(false),
	}
	gotHandle := expectedHandlePath
	var returnedHandle dbus.ObjectPath
	pending := true
	defer func() {
		if !pending {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), portalCloseTimeout)
		defer cancel()
		// End interaction even when the screenshot call was canceled before
		// it returned its handle. Waiting for the desktop to reply can stall
		// behind its pending consent dialog.
		_ = b.conn.Object(portalOwner, gotHandle).CallWithContext(cleanupCtx, portalReqIf+".Close", dbus.FlagNoReplyExpected).Err
	}()
	if err := obj.CallWithContext(requestCtx, portalSsIf+".Screenshot", 0, "", opts).Store(&returnedHandle); err != nil {
		pending = requestCtx.Err() != nil
		return nil, fmt.Errorf("screen/portal: Screenshot: %w", err)
	}
	if returnedHandle != "" {
		gotHandle = returnedHandle
	}

	// Wait for the portal response. The compositor may block for user consent,
	// but the effective session policy and protocol ceiling bound the wait.
	for {
		select {
		case <-requestCtx.Done():
			return nil, requestError()
		case sig, ok := <-ch:
			if !ok {
				return nil, fmt.Errorf("screen/portal: D-Bus signal channel closed")
			}
			if sig == nil || sig.Name != portalReqIf+".Response" || sig.Sender != portalOwner || !portalSignalMatches(sig, gotHandle, expectedHandlePath) || len(sig.Body) < 2 {
				continue
			}
			pending = false
			if requestCtx.Err() != nil {
				return nil, requestError()
			}
			code, ok := sig.Body[0].(uint32)
			if !ok {
				return nil, fmt.Errorf("screen/portal: malformed screenshot authorization response")
			}
			switch code {
			case 0:
			case 1:
				return nil, errors.New("screen/portal: screenshot cancelled by the user")
			case 2:
				return nil, errors.New("screen/portal: screenshot failed (portal response code 2). Check your desktop's screenshot permissions and portal logs")
			default:
				return nil, fmt.Errorf("screen/portal: screenshot failed (portal response code %d)", code)
			}
			results, _ := sig.Body[1].(map[string]dbus.Variant)
			uriVar, ok := results["uri"]
			if !ok {
				return nil, fmt.Errorf("screen/portal: no URI in response")
			}
			fileURI, _ := uriVar.Value().(string)
			path, err := fileURIPath(fileURI)
			if err != nil {
				return nil, fmt.Errorf("screen/portal: parse URI %q: %w", fileURI, err)
			}
			// A FIFO with no writer can stall in open itself, before the
			// decode cancellation callback owns a descriptor.
			f, root, err := openScreenshotFile(path, os.O_RDONLY|unix.O_NONBLOCK)
			if err != nil {
				return nil, fmt.Errorf("screen/portal: open %s: %w", path, err)
			}
			// A portal-provided file can be a FIFO with a writer that never
			// supplies PNG bytes. Interrupt the blocking decoder when the
			// operation ends; an after-the-fact cancellation check alone
			// leaves the caller indefinitely blocked in Read.
			interruptDone := make(chan struct{})
			stopInterrupt := context.AfterFunc(requestCtx, func() {
				defer close(interruptDone)
				_ = f.Close()
			})
			img, err := capturepng.Decode(requestCtx, f)
			if !stopInterrupt() {
				<-interruptDone
			}
			closeErr := f.Close()
			rootCloseErr := root.Close()
			if ctxErr := requestCtx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("screen/portal: screenshot canceled during decode: %w", ctxErr)
			}
			if err == nil && closeErr != nil {
				return nil, fmt.Errorf("screen/portal: close %s: %w", path, closeErr)
			}
			if err == nil && rootCloseErr != nil {
				return nil, fmt.Errorf("screen/portal: close root for %s: %w", path, rootCloseErr)
			}
			if err != nil {
				return nil, fmt.Errorf("screen/portal: decode PNG: %w", err)
			}
			// PNG decoding can outlive the portal consent reply. Never publish
			// private pixels after the caller has canceled the capture.
			if ctxErr := requestCtx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("screen/portal: screenshot canceled during decode: %w", ctxErr)
			}
			if rect.Empty() {
				return img, nil
			}
			// A successful region capture must contain only observed pixels.
			// Reject incomplete coverage before a crop can pad it with zeros.
			if !rect.In(img.Bounds()) {
				return nil, fmt.Errorf("screen/portal: requested region extends outside captured image")
			}
			return cropImage(img, rect), nil
		}
	}
}

// portalScreenshotTimeoutError explains a common consent-related stall without
// claiming that a pending permission dialog is necessarily the cause. Output
// discovery does not require access to private screen pixels.
func portalScreenshotTimeoutError(policy, protocol, effective time.Duration) error {
	return fmt.Errorf("screen/portal: timed out waiting for screenshot (policy/protocol %s/%s, effective %s); the desktop may be awaiting screenshot permission or the portal may be unresponsive. Check for a screenshot consent dialog; use `pf output list` to inspect display geometry without capturing pixels", policy, protocol, effective)
}

// Close releases the portal D-Bus connection.
func (b *PortalDBusBackend) Close() error {
	if b == nil || b.conn == nil {
		return nil
	}
	return b.conn.Close()
}
