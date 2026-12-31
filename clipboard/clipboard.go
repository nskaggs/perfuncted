// Package clipboard provides cross-platform clipboard access for Linux desktops.
// It supports native reads and external clipboard helpers on Wayland and X11.
package clipboard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/cliptext"
	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
	"github.com/nskaggs/perfuncted/v2/internal/shmutil"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	pollpkg "github.com/nskaggs/perfuncted/v2/poll"
	"golang.org/x/sys/unix"
)

// ErrNoClipboardTool reports that no supported clipboard executable is installed.
var ErrNoClipboardTool = errors.New("no supported clipboard tool found (install wl-clipboard or xclip)")

// ErrSelectionUnset indicates the platform confirmed that no selection is set.
var ErrSelectionUnset = errors.New("no selection is set")

// PrimaryReader is an optional backend capability for reading the primary selection.
// It must not substitute the regular clipboard for the primary selection.
type PrimaryReader interface {
	GetPrimary(context.Context) (string, error)
}

// ErrPrimaryUnsupported indicates that the primary selection cannot be read.
var ErrPrimaryUnsupported = errors.New("primary selection is not supported")

// Clipboard is the interface for system clipboard access.
type Clipboard interface {
	// Get returns the current clipboard text. External clipboard helpers
	// reject selections larger than 16 MiB.
	Get(ctx context.Context) (string, error)
	// Set replaces the clipboard text. External clipboard helpers reject
	// selections larger than 16 MiB before changing the selection.
	Set(ctx context.Context, text string) error
	// Close releases clipboard resources.
	Close() error
}

// Open returns a Clipboard for the current runtime environment.
func Open() (Clipboard, error) {
	return OpenRuntime(env.Current())
}

// OpenRuntime detects the environment represented by rt and returns the
// appropriate Clipboard backend.
func OpenRuntime(rt env.Runtime) (Clipboard, error) {
	return OpenRuntimeContext(context.Background(), rt)
}

// OpenRuntimeContext opens the clipboard backend for rt while honoring ctx
// during context-aware GNOME bridge setup.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func OpenRuntimeContext(ctx context.Context, rt env.Runtime) (Clipboard, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	display := rt.Display()
	sock := rt.SocketPath()

	inspect := compositor.InspectRuntimeContext
	commandStartup := contextutil.ClipboardCommandStartup(ctx)
	commandOwned := commandStartup && rt.Get("WAYLAND_SOCKET") == ""
	// Retain the discovery connection for native selection operations when
	// it belongs to this backend. Inherited Wayland sockets stay shared.
	owned := sock != "" && rt.Get("WAYLAND_SOCKET") == ""
	if owned {
		inspect = clipboardFilter.InspectOwnedRuntimeContext
	}
	var copyPath, pastePath string
	if sock != "" {
		copyPath, _ = executil.LookPath("wl-copy")
		pastePath, _ = executil.LookPath("wl-paste")
	}
	hasHelpers := copyPath != "" && pastePath != ""
	var pending chan *preparedClipboardOwner
	if text, ok := contextutil.ClipboardSetStartup(ctx); ok && commandOwned && hasHelpers &&
		contextutil.ClipboardOwnerExecutable(ctx) != "" && len(text) <= maxExternalClipboardBytes {
		ownerResult := make(chan *preparedClipboardOwner, 1)
		pending = ownerResult
		go func() {
			ownerResult <- prepareClipboardOwner(ctx, rt, sock, text)
		}()
		defer func() {
			if pending != nil {
				if owner := <-pending; owner != nil {
					owner.stop()
				}
			}
		}()
	}
	var socketInfo *wl.SocketIdentity
	if owned {
		socketInfo = wl.IdentifySocket(sock)
	}
	compositorKind, registry, err := inspect(ctx, rt)
	if registry != nil {
		defer func() {
			if registry != nil {
				_ = registry.Close()
			}
		}()
	}
	if err != nil {
		return nil, err
	}
	if compositorKind == compositor.GNOME {
		if clipboard, err := NewGnomeNativeClipboardForRuntimeContext(ctx, rt); err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = clipboard.Close()
				return nil, ctxErr
			}
			return clipboard, nil
		} else if errors.Is(err, gnomebridge.ErrSessionRestartRequired) {
			return nil, err
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}

	if sock != "" && wl.SocketReachable(sock) {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		var registryStorage [8]wl.GlobalEvent
		var globals []wl.GlobalEvent
		if registry != nil {
			globals = registry.AppendGlobalsSnapshot(registryStorage[:0])
		}
		var observer *waylandClipboard
		// Keep the existing X11 backend selection for library callers that
		// still have an X display and no Wayland helpers.
		if owned && registry != nil && (hasHelpers || commandStartup || display == "" || contextutil.ClipboardOwnerExecutable(ctx) != "") {
			observer = initWaylandClipboard(registry, globals)
		}
		if hasHelpers || (observer != nil && registry.Sock == sock && socketInfo.Matches(sock)) {
			helper := &extCmdClipboard{}
			if hasHelpers {
				helper.getCmd = []string{pastePath, "--no-newline"}
				helper.setCmd = []string{copyPath, "--foreground"}
				if waylandPrimaryAdvertised(globals) {
					helper.primaryCmd = []string{pastePath, "--primary", "--no-newline", "--type", "text"}
				}
			}
			if observer != nil {
				helper.wayland.Store(observer)
				// Without a helper to recover a failed one-shot read, retain
				// the socket-checked observer used by the library.
				helper.nativeWaylandReads = commandStartup && hasHelpers
				if hasHelpers || supportsVerifiedWaylandOwner(registry) {
					helper.nativeOwnerExecutable = contextutil.ClipboardOwnerExecutable(ctx)
				}
				helper.waylandSocket = registry.Sock
				if !helper.nativeWaylandReads {
					helper.observerSocketInfo = socketInfo
				} else if registry.Sock == sock {
					observer.socket = socketInfo
				}
				helper.reuseWaylandOwner = contextutil.ClipboardOwnerReuse(ctx)
				helper.verifyReusableOwner = compositorKind == compositor.Wlroots && rt.Get("SWAYSOCK") != ""
				// KWin benefits from keeping the bound data device alive
				// between library writes.
				helper.retainWriteObserver = compositorKind == compositor.KDE
				if pending != nil {
					owner := <-pending
					pending = nil
					if owner != nil {
						if registry.Sock != sock || !owner.allowConnection(ctx) {
							owner.stop()
						} else {
							helper.prepared.Store(owner)
						}
					}
				}
				registry = nil
			}
			helper.setHelperRuntime(rt, commandOwned || helper.observerSocketInfo != nil)
			return helper, nil
		}
	}

	if display != "" {
		if path, lookupErr := executil.LookPath("xclip"); lookupErr == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			var primary []string
			var nativeDisplay string
			if sock == "" && rt.Get("WAYLAND_DISPLAY") == "" && rt.Get("WAYLAND_SOCKET") == "" && !strings.EqualFold(rt.Get("XDG_SESSION_TYPE"), "wayland") {
				primary = []string{path, "-selection", "primary", "-o"}
				// XGB reads Xauthority and the home directory from the process
				// environment. Keep helpers for runtimes with a different identity.
				if rt.Get("XAUTHLOCALHOSTNAME") == "" {
					nativeDisplay = display
				}
			}
			helper := &extCmdClipboard{
				primaryCmd:   primary,
				getCmd:       []string{path, "-selection", "clipboard", "-o"},
				setCmd:       []string{path, "-selection", "clipboard"},
				x11Display:   nativeDisplay,
				x11Authority: rt.Get("XAUTHORITY"),
				x11Home:      rt.Get("HOME"),
			}
			helper.setHelperRuntime(rt, commandOwned)
			return helper, nil
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, ErrNoClipboardTool
}

// waylandPrimaryAdvertised checks the registry already collected at startup.
// Advertisement does not guarantee a selection exists or that access remains
// authorized; the requested read must still succeed.
func waylandPrimaryAdvertised(globals []wl.GlobalEvent) bool {
	for _, g := range globals {
		switch g.Interface {
		case "zwp_primary_selection_device_manager_v1", "ext_data_control_manager_v1":
			if g.Version >= 1 {
				return true
			}
		case "zwlr_data_control_manager_v1":
			if g.Version >= 2 {
				return true
			}
		}
	}
	return false
}

var clipboardFilter = compositor.RegistryFilter{Additional: clipboardGlobals.Interfaces}
var clipboardGlobals = wl.RegistryFilter{Interfaces: []string{
	"wl_seat", "zwp_primary_selection_device_manager_v1", "ext_data_control_manager_v1", "zwlr_data_control_manager_v1",
}}

type helperRuntime struct {
	once     sync.Once
	snapshot env.Runtime
}

type extCmdClipboard struct {
	getCmd                []string
	primaryCmd            []string
	setCmd                []string
	env                   []string
	lazyEnv               *helperRuntime
	x11Display            string
	x11Authority          string
	x11Home               string
	wayland               atomic.Pointer[waylandClipboard]
	nativeWaylandReads    bool
	nativeOwnerExecutable string
	waylandSocket         string
	prepared              atomic.Pointer[preparedClipboardOwner]
	observerSocketInfo    *wl.SocketIdentity
	boundObserver         atomic.Pointer[boundClipboardObserver]
	boundPrimaryObserver  atomic.Pointer[boundClipboardObserver]
	retainWriteObserver   bool
	reuseWaylandOwner     bool
	verifyReusableOwner   bool
	reusableOwner         atomic.Pointer[reusableWaylandOwner]
}

type boundClipboardObserver struct {
	session          *wl.Session
	device           *waylandClipboardDevice
	socket           *wl.SocketIdentity
	registryRevision uint64
}

func (o *boundClipboardObserver) valid() bool {
	if o.socket == nil || o.device.finished || o.device.invalid || o.session.GlobalsRevision() != o.registryRevision {
		return false
	}
	return o.socket.Matches(o.session.Sock)
}

func (c *extCmdClipboard) observerCache(primary bool) *atomic.Pointer[boundClipboardObserver] {
	if primary {
		return &c.boundPrimaryObserver
	}
	return &c.boundObserver
}

func (c *extCmdClipboard) putBoundObserver(observer *boundClipboardObserver, primary bool) {
	cache := c.observerCache(primary)
	// Retire the connection before its bounded offer table fills. An observer
	// never retains an unbounded queue of previous selections.
	if len(observer.device.offers) >= 16 || c.wayland.Load() == nil || !cache.CompareAndSwap(nil, observer) {
		_ = observer.session.Close()
		return
	}
	if c.wayland.Load() == nil && cache.CompareAndSwap(observer, nil) {
		_ = observer.session.Close()
	}
}

const maxExternalClipboardBytes = cliptext.MaxSelectionBytes

type preparedClipboardOwner struct {
	process *os.Process
	done    <-chan struct{}
	ready   *os.File
	text    string
}

func (o *preparedClipboardOwner) allowConnection(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	_, err := o.ready.Write([]byte{clipboardOwnerConnect})
	return err == nil
}

func (o *preparedClipboardOwner) stop() {
	_ = o.ready.Close()
	stopClipboardOwner(o.process, o.done)
}

func prepareClipboardOwner(ctx context.Context, rt env.Runtime, sock, text string) *preparedClipboardOwner {
	// Validate before staging or launching the owner, while the caller
	// discovers which clipboard protocol the compositor supports.
	if !validClipboardText(text) || ctx.Err() != nil {
		return nil
	}
	input, err := nativeWaylandInput(text)
	if err != nil {
		return nil
	}
	defer input.Close()
	if ctx.Err() != nil {
		return nil
	}
	helper := &extCmdClipboard{
		nativeOwnerExecutable: contextutil.ClipboardOwnerExecutable(ctx),
		waylandSocket:         sock,
	}
	helper.env = rt.ExecEnvWithDefault("GOMAXPROCS", "1")
	process, done, ready := helper.startNativeWaylandOwner(input, func() {}, "--prepare")
	if ready == nil {
		return nil
	}
	return &preparedClipboardOwner{process: process, done: done, ready: ready, text: text}
}

func (c *extCmdClipboard) setHelperRuntime(rt env.Runtime, nativeReads bool) {
	// Native reads normally need no subprocess. Retain the
	// immutable runtime snapshot and serialize it only if a helper runs.
	if nativeReads {
		c.lazyEnv = &helperRuntime{snapshot: rt}
		return
	}
	c.env = rt.ExecEnv()
}

func (c *extCmdClipboard) helperEnvironment() []string {
	if lazy := c.lazyEnv; lazy != nil {
		lazy.once.Do(func() {
			c.env = lazy.snapshot.ExecEnv()
			lazy.snapshot = env.Runtime{}
		})
	}
	return c.env
}

// foregroundCommand bounds pipe cleanup after the helper exits or its
// context expires. A descendant holding an inherited descriptor cannot
// keep a clipboard operation waiting indefinitely.
func (c *extCmdClipboard) foregroundCommand(ctx context.Context, args []string) *exec.Cmd {
	cmd := executil.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = c.helperEnvironment()
	cmd.WaitDelay = 250 * time.Millisecond
	return cmd
}

func (c *extCmdClipboard) Get(ctx context.Context) (string, error) {
	if c == nil {
		return "", fmt.Errorf("clipboard get: command is not configured")
	}
	return c.getSelection(ctx, c.getCmd, false)
}

func (c *extCmdClipboard) GetPrimary(ctx context.Context) (string, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !c.supportsPrimary() {
		return "", ErrPrimaryUnsupported
	}
	return c.getSelection(ctx, c.primaryCmd, true)
}

func (c *extCmdClipboard) supportsPrimary() bool {
	return c != nil && (len(c.primaryCmd) != 0 || c.wayland.Load() != nil)
}

//nolint:gocyclo // Selection routing preserves backend availability, bounded reads and fallback order.
func (c *extCmdClipboard) getSelection(ctx context.Context, args []string, primary bool) (string, error) {
	ctx = contextutil.Default(ctx)
	if observer := c.wayland.Load(); c.nativeWaylandReads && observer != nil && ctx.Err() == nil {
		value, handled, err := observer.read(ctx, primary, &waylandRead{})
		if ctx.Err() != nil {
			return "", fmt.Errorf("clipboard get: %w", ctx.Err())
		}
		if handled {
			return value, err
		}
	}
	if !c.nativeWaylandReads && c.observerSocketInfo != nil && ctx.Err() == nil {
		if value, handled, err := c.readBoundSelection(ctx, primary); handled {
			return value, err
		}
	}
	if ctx.Err() == nil && c.nativeX11SelectionAvailable() {
		value, accepted, err := readX11Selection(ctx, c.x11Display, primary)
		if ctx.Err() != nil {
			return "", fmt.Errorf("clipboard get: %w", ctx.Err())
		}
		if accepted {
			return value, err
		}
	}
	// wl-paste otherwise infers the format and can return non-text data.
	// Apply the restriction to reads only, not write verification.
	if !primary && len(args) != 0 && filepath.Base(args[0]) == "wl-paste" {
		args = slices.Concat(args, []string{"--type", "text"})
	}
	if len(args) == 0 && c.wayland.Load() != nil {
		return "", fmt.Errorf("clipboard get: native Wayland selection unavailable: %w", errors.Join(ctx.Err(), ErrNoClipboardTool))
	}
	return c.get(ctx, args)
}

func (c *extCmdClipboard) get(ctx context.Context, args []string) (string, error) {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("clipboard get: %w", err)
	}
	if len(args) == 0 || args[0] == "" {
		return "", fmt.Errorf("clipboard get: command is not configured")
	}
	commandCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := c.foregroundCommand(commandCtx, args)
	out := executil.BoundedBuffer{Limit: maxExternalClipboardBytes, OnOverflow: cancel}
	cmd.Stdout = &out
	// A failing clipboard reader can echo the current selection to stderr.
	// Unlike Set, Get does not know the selection and cannot redact it.
	// Preserve the subprocess exit error without capturing private output.
	cmd.Stderr = nil
	runErr := cmd.Run()
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("clipboard get: %w", err)
	}
	if out.Overflowed() {
		return "", fmt.Errorf("clipboard selection exceeds %d bytes: %w", maxExternalClipboardBytes, executil.ErrOutputLimit)
	}
	if runErr != nil {
		return "", fmt.Errorf("clipboard get: %w", runErr)
	}
	return string(out.Bytes()), nil
}

func (c *extCmdClipboard) SupportsClipboardOwnerRelease() bool {
	if c == nil || len(c.setCmd) == 0 {
		return false
	}
	tool := filepath.Base(c.setCmd[0])
	return tool == "wl-copy" || (tool == "xclip" && c.nativeX11SelectionAvailable())
}

func (c *extCmdClipboard) Set(ctx context.Context, text string) error {
	ctx = contextutil.Default(ctx)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clipboard set: %w", err)
	}
	if c == nil || (len(c.setCmd) == 0 && c.wayland.Load() == nil) {
		return fmt.Errorf("clipboard set: command is not configured")
	}
	if len(text) > maxExternalClipboardBytes {
		return fmt.Errorf("clipboard selection exceeds %d bytes", maxExternalClipboardBytes)
	}
	if len(c.setCmd) == 0 {
		return c.setNativeWayland(ctx, text)
	}
	if c.setCmd[0] == "" {
		return fmt.Errorf("clipboard set: command is not configured")
	}
	tool := filepath.Base(c.setCmd[0])
	if contextutil.ClipboardRequiresUnsetSelection(ctx) {
		register := contextutil.ClipboardOwnerRelease(ctx)
		if register == nil || !c.SupportsClipboardOwnerRelease() {
			return capability.ErrUnsupported
		}
		if tool == "xclip" {
			return setTemporaryX11(ctx, c.x11Display, text, register)
		}
	}
	if tool == "wl-copy" {
		return c.setWayland(ctx, text)
	}
	return c.setExternalClipboard(ctx, tool, text)
}

func (c *extCmdClipboard) supportsNativeWaylandWrite() bool {
	return c != nil && c.wayland.Load() != nil && c.nativeOwnerExecutable != "" && c.observerSocketInfo != nil
}

func (c *extCmdClipboard) setNativeWayland(ctx context.Context, text string) error {
	if !c.supportsNativeWaylandWrite() || contextutil.ClipboardOwnerRelease(ctx) != nil ||
		contextutil.ClipboardRequiresUnsetSelection(ctx) || contextutil.ClipboardPlainTextWrite(ctx) {
		return capability.ErrUnsupported
	}
	if !utf8.ValidString(text) {
		return fmt.Errorf("clipboard set: native Wayland clipboard requires UTF-8 text")
	}
	handled, err := tryVerifiedWaylandOwner(ctx, c.waylandSocket, c.observerSocketInfo, c.nativeOwnerExecutable, c.helperEnvironment(), text)
	if handled {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("clipboard set: unable to open a verified Wayland clipboard owner")
}

func (c *extCmdClipboard) setExternalClipboard(ctx context.Context, tool, text string) error {
	if tool == "xclip" && contextutil.ClipboardPlainTextWrite(ctx) {
		if !c.nativeX11SelectionAvailable() {
			return errors.New("clipboard X11: cannot verify selection formats for a temporary write")
		}
		if err := confirmX11ClipboardPlainText(ctx, c.x11Display); err != nil {
			return err
		}
	}
	if tool == "xclip" && c.nativeX11SelectionAvailable() {
		return c.publishX11(ctx, text)
	}
	return c.runClipboardWriter(ctx, text)
}

func (c *extCmdClipboard) runClipboardWriter(ctx context.Context, text string) error {
	cmd := c.foregroundCommand(ctx, c.setCmd)

	cmd.Stdin = strings.NewReader(text)
	// Even an empty write may cause a failed owner to echo the *previous*
	// selection to stderr. Never read or publish clipboard-owner stderr.
	// A nil Stderr connects the child directly to the null device, including
	// daemonized xclip descendants that keep the descriptor open.
	cmd.Stderr = nil
	if runErr := cmd.Run(); runErr != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("clipboard set: %w", ctx.Err())
		}
		return fmt.Errorf("clipboard set: %w", runErr)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clipboard set: %w", err)
	}
	return nil
}

// validClipboardText divides large values at rune boundaries. Each span
// must be valid on its own, including any stray continuation bytes.
func validClipboardText(text string) bool {
	const (
		minSpan    = 256 << 10
		maxWorkers = 4
	)
	// Go already scans ASCII a word at a time. Keep that path when
	// the prefix is entirely ASCII, even if later bytes are not.
	if len(text) < 2*minSpan || strings.IndexFunc(text[:1024], func(r rune) bool { return r >= utf8.RuneSelf }) < 0 {
		return utf8.ValidString(text)
	}
	workers := min(runtime.GOMAXPROCS(0), maxWorkers, len(text)/minSpan)
	if workers == 1 {
		return utf8.ValidString(text)
	}

	var group sync.WaitGroup
	var valid [maxWorkers]bool
	for i := range workers - 1 {
		end := len(text) / (workers - i)
		limit := min(len(text), end+utf8.UTFMax-1)
		for end < limit && !utf8.RuneStart(text[end]) {
			end++
		}
		part := text[:end]
		text = text[end:]
		group.Go(func() { valid[i] = utf8.ValidString(part) })
	}
	valid[workers-1] = utf8.ValidString(text)
	group.Wait()
	return !slices.Contains(valid[:workers], false)
}

// setWayland starts a foreground clipboard owner and returns after the
// compositor advertises the selection. wl-copy cannot exit until its selection
// is replaced or the process is stopped, while the caller cannot send the
// request until Set returns. The owner is bounded and reaped in the background
// so a failed paste cannot leave an unbounded child.
//
//nolint:gocyclo // This protocol boundary explicitly handles distinct safety and error cases.
func (c *extCmdClipboard) setWayland(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clipboard set: %w", err)
	}
	registerRelease := contextutil.ClipboardOwnerRelease(ctx)
	requirePlain := contextutil.ClipboardPlainTextWrite(ctx)
	// A temporary selection uses the foreground helper we can stop after
	// restoring the previous selection, even when the CLI is interrupted.
	useNativeOwner := registerRelease == nil && c.nativeOwnerExecutable != ""
	if useNativeOwner && !requirePlain && c.reuseWaylandOwner && c.observerSocketInfo != nil && validClipboardText(text) {
		if handled, err := c.setWithReusableWaylandOwner(ctx, text); handled {
			return err
		}
	}
	prepared := c.prepared.Swap(nil)
	if registerRelease != nil && prepared != nil {
		prepared.stop()
		prepared = nil
	}
	if prepared != nil {
		select {
		case <-prepared.done:
			prepared.stop()
			prepared = nil
		default:
			if prepared.text != text {
				prepared.stop()
				prepared = nil
			}
		}
	}
	defer func() {
		if prepared != nil {
			prepared.stop()
		}
	}()
	var input *os.File
	var err error
	if prepared == nil {
		if useNativeOwner {
			input, err = nativeWaylandInput(text)
		} else {
			input, err = waylandInput(text)
		}
		if err != nil {
			return err
		}
		defer input.Close()
	}
	// The owner outlives setup. Recheck cancellation before proceeding.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("clipboard set: %w", ctxErr)
	}
	// A live foreground owner alone does not prove we own the selection.
	if len(c.getCmd) == 0 || c.getCmd[0] == "" {
		return fmt.Errorf("clipboard set: Wayland readiness command is not configured")
	}
	// A reaped owner cannot establish the selection. Interrupt an in-flight
	// paste probe immediately, even when the caller has a long deadline.
	readyCtx, readyCancel := waylandReadinessContext(ctx)
	defer readyCancel()
	var mime string
	// Only a validated, byte-identical input can retain its prepared owner.
	if (prepared != nil || utf8.ValidString(text)) && filepath.Base(c.setCmd[0]) == "wl-copy" {
		// Set receives text, so wl-copy can skip content sniffing for UTF-8.
		mime = waylandClipboardUTF8
	}
	var process *os.Process
	var done <-chan struct{}
	var ownerReady *os.File
	retained, handedOff := false, false
	defer func() {
		if !retained && !handedOff {
			stopClipboardOwner(process, done)
		}
	}()
	if prepared != nil {
		process, done, ownerReady = prepared.process, prepared.done, prepared.ready
		prepared = nil
		go func() {
			select {
			case <-done:
				readyCancel()
			case <-readyCtx.Done():
			}
		}()
	} else if mime == waylandClipboardUTF8 && useNativeOwner {
		// Prepare the owner while the observer binds. The owner waits for
		// permission to publish so the observer cannot miss the update.
		process, done, ownerReady = c.startNativeWaylandOwner(input, readyCancel, "")
	}
	if ownerReady != nil {
		defer ownerReady.Close()
	}
	requireUnset := contextutil.ClipboardRequiresUnsetSelection(ctx)
	op, observer := c.borrowObserver(readyCtx, c.retainWriteObserver || requireUnset || requirePlain, false)
	var initial uint64
	var observed bool
	if observer != nil {
		initial = observer.device.updates
		defer func() { c.releaseObserver(op, observer, false, retained && observed) }()
	}
	if readyErr := readyCtx.Err(); readyErr != nil {
		return fmt.Errorf("clipboard set: %w", readyErr)
	}
	// The compositor does not offer an atomic conditional write. Use the
	// latest fenced snapshot before launching or releasing the owner.
	if requireUnset && (observer == nil || !observer.valid() || !observer.device.selectionUnset()) {
		return errors.New("clipboard set: the selection is no longer unset or its absence could not be confirmed")
	}
	if requirePlain && (observer == nil || !observer.valid() || !observer.device.plainTextOrUnset()) {
		return errors.New("clipboard set: temporary write requires a verified plain-text or unset selection")
	}
	if process == nil {
		var external *exec.Cmd
		external, done, err = c.startWaylandOwner(ctx, input, readyCancel, mime)
		if external != nil {
			process = external.Process
			if registerRelease != nil {
				// Publication can precede readiness. Let the caller restore
				// a published selection even when readiness is interrupted.
				handedOff = true
				registerRelease(func() { stopClipboardOwner(process, done) })
			}
		}
	}
	if input != nil {
		_ = input.Close()
	}
	if err != nil {
		return err
	}
	var stopReady func() bool
	if ownerReady != nil {
		stopReady = context.AfterFunc(readyCtx, func() { _ = ownerReady.Close() })
		if _, err := ownerReady.Write([]byte{clipboardOwnerPublish}); err != nil {
			stopReady()
			return fmt.Errorf("clipboard set: release native owner: %w", errors.Join(readyCtx.Err(), err))
		}
	}
	// Check the bytes while the independent owner confirms publication.
	observed = observer != nil && observer.verifyWrite(op, initial, text) //nolint:contextcheck // borrowObserver wraps readyCtx in the exclusive operation.
	if ownerReady != nil {
		var response [1]byte
		_, statusErr := io.ReadFull(ownerReady, response[:])
		stopReady()
		if statusErr != nil || response[0] != 1 {
			return fmt.Errorf("clipboard set: native owner did not confirm selection: %w", errors.Join(ctx.Err(), statusErr))
		}
	}

	var readyErr error
	if !observed {
		readyErr = c.waitWaylandContent(readyCtx, text)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("clipboard set: %w", err)
	}
	// The compositor may already be serving the requested bytes from an old
	// selection. A matching paste alone must not authorize success when the
	// foreground wl-copy process failed before acquiring this selection.
	select {
	case <-done:
		return fmt.Errorf("clipboard set: foreground owner exited before selection readiness")
	default:
	}

	if readyErr != nil {
		return fmt.Errorf("clipboard set: owner readiness: %w", readyErr)
	}

	if handedOff {
		retained = true
		return nil
	}
	// The owner must remain alive long enough for readers to consume the
	// selection, but its lifetime is bounded independently from the caller's
	// readiness operation. A session deadline still caps this duration.
	ownerTimeout := 5 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < ownerTimeout {
			ownerTimeout = remaining
		}
	}
	if ownerTimeout <= 0 {
		return fmt.Errorf("clipboard set: %w", context.DeadlineExceeded)
	}
	retained = true
	go func() {
		timer := time.NewTimer(ownerTimeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			stopClipboardOwner(process, done)
		}
	}()
	return nil
}

func (c *extCmdClipboard) readBoundSelection(ctx context.Context, primary bool) (string, bool, error) {
	ctx, cancel := contextutil.WithTimeoutFallback(ctx, 10*time.Second)
	defer cancel()
	op, observer := c.borrowObserver(ctx, true, primary)
	if observer == nil {
		return "", false, nil
	}
	retain := false
	defer func() { c.releaseObserver(op, observer, primary, retain) }()
	if observer.device.selectionUnset() && observer.valid() {
		return "", true, ErrSelectionUnset
	}
	offer := observer.device.selectedOffer()
	mime := offer.readMIME()
	if observer.socket == nil || mime == "" {
		return "", false, nil
	}
	updates := observer.device.updates
	transfer := waylandRead{observer: observer}
	value, err := transfer.readOffer(op, receiveClipboardOffer(observer.session), offer.ID(), mime) //nolint:contextcheck // borrowObserver preserves the caller's context and deadline.
	if err != nil {
		return "", true, err
	}
	if c.wayland.Load() == nil || observer.device.updates != updates || !observer.valid() {
		return "", false, nil
	}
	if err := ctx.Err(); err != nil {
		return "", true, fmt.Errorf("clipboard get: %w", err)
	}
	observer.device.active.recordSize(len(value))
	retain = true
	return value, true, nil
}

// One operation owns the private connection from the selection snapshot
// through the final byte and EOF. Stop its abort callback before another
// operation can borrow the same observer.
func (c *extCmdClipboard) borrowObserver(ctx context.Context, reusable, primary bool) (*wl.UnpublishedOperation, *boundClipboardObserver) {
	op := wl.BeginUnpublished(ctx)
	observer := c.openSelectionObserver(op, reusable, primary) //nolint:contextcheck // BeginUnpublished embeds the caller's context.
	if observer == nil {
		op.Stop()
		return nil, nil
	}
	return op, observer
}

func (c *extCmdClipboard) releaseObserver(op *wl.UnpublishedOperation, observer *boundClipboardObserver, primary, keep bool) {
	if op.Stop() && keep && observer.socket != nil {
		c.putBoundObserver(observer, primary)
	} else {
		_ = observer.session.Close()
	}
}

func (o *boundClipboardObserver) verifyWrite(ctx context.Context, initial uint64, text string) bool {
	return o.device.waitForWrite(ctx, o.session, initial, text) && (o.socket == nil || o.valid())
}

func (c *extCmdClipboard) openSelectionObserver(ctx context.Context, reusable, primary bool) *boundClipboardObserver {
	var socket *wl.SocketIdentity
	if reusable {
		socket = c.observerSocketInfo
	}
	if socket != nil {
		if cached := c.takeBoundObserver(ctx, primary); cached != nil {
			return cached
		}
	}
	observer, session := c.takeObserverSession(ctx, socket)
	if session == nil {
		return nil
	}
	var revision uint64
	if socket != nil {
		revision = session.GlobalsRevision()
	}
	device, err := observer.openDevice(ctx, session, primary)
	if err != nil || device.finished || device.invalid {
		_ = session.Close()
		return nil
	}
	bound := &boundClipboardObserver{session: session, device: device, socket: socket, registryRevision: revision}
	if !bound.valid() {
		bound.socket = nil
	}
	return bound
}

func (c *extCmdClipboard) takeBoundObserver(ctx context.Context, primary bool) *boundClipboardObserver {
	cached := c.observerCache(primary).Swap(nil)
	if cached == nil {
		cached = c.observerCache(!primary).Swap(nil)
	}
	if cached != nil {
		// The cache swap transfers exclusive ownership of this private connection.
		// Drain pending selection and registry events before taking the
		// snapshot for a read or establishing the baseline for a write.
		if cached.valid() && cached.device.refresh(ctx, cached.session) == nil && cached.valid() {
			cached.device.selectPrimary(primary)
			return cached
		}
		_ = cached.session.Close()
	}
	return nil
}

func (c *extCmdClipboard) takeObserverSession(ctx context.Context, socket *wl.SocketIdentity) (*waylandClipboard, *wl.Session) {
	observer := c.wayland.Load()
	if observer == nil {
		return nil, nil
	}
	if session := observer.session.Swap(nil); session != nil {
		return observer, session
	}
	if c.nativeWaylandReads {
		return nil, nil
	}
	// A replacement compositor cannot supply a reusable observer for the
	// original socket. Avoid waiting on its registry before using the helper.
	if socket != nil && !socket.Matches(c.waylandSocket) {
		return nil, nil
	}
	// A long-lived handle needs a fresh registry and selection snapshot
	// before observing the selection again. Close revokes access to it.
	session, err := clipboardGlobals.OpenContext(ctx, c.waylandSocket)
	if err != nil {
		return nil, nil
	}
	fresh := newWaylandClipboard(session)
	if fresh == nil || c.wayland.Load() != observer {
		_ = session.Close()
		return nil, nil
	}
	return fresh, session
}

func waylandReadinessContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx = contextutil.Default(ctx)
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Second)
}

const mappedOwnerMinimum = 64 << 10
const clipboardInputSeals = unix.F_SEAL_WRITE | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW

// Large native inputs can stay in the same pages for the lifetime of
// the owner. Only a sealed descriptor permits a read-only mapping.
func nativeWaylandInput(text string) (*os.File, error) {
	if len(text) < mappedOwnerMinimum {
		return waylandInput(text)
	}
	f, err := shmutil.CreateFile(0)
	if err != nil {
		return waylandInput(text)
	}
	if err = f.Chmod(0600); err != nil {
		_ = f.Close()
		return waylandInput(text)
	}
	input, err := stageWaylandInput(f, text)
	if err != nil {
		return waylandInput(text)
	}
	// A filesystem fallback may reject seals. The owner will copy from
	// that descriptor as usual unless it can independently prove immutability.
	_, _ = unix.FcntlInt(input.Fd(), unix.F_ADD_SEALS, clipboardInputSeals|unix.F_SEAL_SEAL)
	return input, nil
}

func waylandInput(text string) (*os.File, error) {
	input, err := shmutil.CreateUnlinkedTemp("", "perfuncted-clipboard-input-*")
	if err != nil {
		return nil, fmt.Errorf("clipboard set: create input: %w", err)
	}
	return stageWaylandInput(input, text)
}

func stageWaylandInput(input *os.File, text string) (*os.File, error) {
	if _, err := input.WriteString(text); err != nil {
		_ = input.Close()
		return nil, fmt.Errorf("clipboard set: write input: %w", err)
	}
	if _, err := input.Seek(0, 0); err != nil {
		_ = input.Close()
		return nil, fmt.Errorf("clipboard set: rewind input: %w", err)
	}
	return input, nil
}

func (c *extCmdClipboard) startWaylandOwner(ctx context.Context, input *os.File, cancelReadiness context.CancelFunc, mime string) (*exec.Cmd, <-chan struct{}, error) {
	args := c.setCmd[1:]
	if mime != "" {
		args = append(append([]string(nil), args...), "--type", mime)
	}
	cmd := executil.CommandContext(context.WithoutCancel(ctx), c.setCmd[0], args...)
	if contextutil.ClipboardOwnerRelease(ctx) != nil {
		// A terminal interrupt can reach the CLI's whole process group.
		// Keep this owner available for cleanup while the CLI is alive.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	}
	cmd.Env = c.helperEnvironment()
	cmd.Stdin = input
	// The foreground owner can outlive the caller. Discard its diagnostics
	// without creating a file whose cleanup depends on the caller surviving.
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("clipboard set: %w", err)
	}
	return cmd, reapClipboardOwner(cmd.Wait, cancelReadiness), nil
}

func (c *extCmdClipboard) startNativeWaylandOwner(input *os.File, cancelReadiness context.CancelFunc, mode string) (*os.Process, <-chan struct{}, *os.File) {
	args := []string{c.nativeOwnerExecutable, WaylandOwnerCommand, c.waylandSocket, mode}
	if mode == "" {
		args = args[:3]
	}
	process, ready := startNativeClipboardOwner(args, c.helperEnvironment(), input)
	if process == nil {
		return nil, nil, nil
	}
	return process, reapNativeOwner(process, cancelReadiness), ready
}

func startNativeClipboardOwner(args, environment []string, input *os.File) (*os.Process, *os.File) {
	executable := args[0]
	if !strings.ContainsRune(executable, os.PathSeparator) {
		path, lookupErr := exec.LookPath(executable)
		if lookupErr != nil {
			return nil, nil
		}
		executable = path
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, nil
	}
	parent := os.NewFile(uintptr(fds[0]), "clipboard-owner-parent")
	child := os.NewFile(uintptr(fds[1]), "clipboard-owner-child")
	defer child.Close()
	// Native owners run our own executable with a unique environment from
	// the runtime snapshot or os.Environ. They may outlive this command.
	if environment == nil {
		environment = os.Environ()
	}
	if !slices.ContainsFunc(environment, func(entry string) bool { return strings.HasPrefix(entry, "GOMAXPROCS=") }) {
		// Never append into a shared snapshot.
		snapshot := make([]string, len(environment)+1)
		copy(snapshot, environment)
		snapshot[len(environment)] = "GOMAXPROCS=1"
		environment = snapshot
	}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		_ = parent.Close()
		return nil, nil
	}
	defer null.Close()
	if input == nil {
		input = null
	}
	process, err := os.StartProcess(executable, args, &os.ProcAttr{
		Env:   environment,
		Files: []*os.File{input, null, null, child},
	})
	if err != nil {
		_ = parent.Close()
		return nil, nil
	}
	return process, parent
}

// Direct owners acknowledge publication over their control socket. Check
// for an early exit at that boundary without consuming the child status.
func directOwnerAlive(process *os.Process) bool {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, process.Pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return err == nil && info.Signo == 0
		}
	}
}

func finishDirectOwner(ctx context.Context, process *os.Process, keep bool) {
	if keep && contextutil.ProcessExit(ctx) {
		// The command exits immediately. The owner survives independently.
		_ = process.Release()
		return
	}
	done := reapNativeOwner(process, func() {})
	if !keep {
		stopClipboardOwner(process, done)
	}
}

func reapNativeOwner(process *os.Process, cancelReadiness context.CancelFunc) <-chan struct{} {
	return reapClipboardOwner(func() error {
		_, err := process.Wait()
		return err
	}, cancelReadiness)
}

func reapClipboardOwner(wait func() error, cancelReadiness context.CancelFunc) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		_ = wait()
		close(done)
		cancelReadiness()
	}()
	return done
}

func stopClipboardOwner(process *os.Process, done <-chan struct{}) {
	if process == nil {
		return
	}
	_ = process.Kill()
	// Reaping is best-effort cleanup after the caller has already requested a
	// stop; this short grace is deliberately independent of operation policy.
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

const (
	// waylandPollMinInterval and waylandPollMaxInterval bound how often the
	// compositor is asked for the new selection. Every read forks wl-paste, so
	// the interval is the fork rate: asking more often than the compositor can
	// answer only spends process creation.
	waylandPollMinInterval = 10 * time.Millisecond
	waylandPollMaxInterval = 250 * time.Millisecond
)

// clipboardContentMatcher compares a stream without buffering the previous
// selection. A mismatch settles the comparison even if the source stalls.
type clipboardContentMatcher struct {
	want       string
	offset     int
	mismatch   bool
	onMismatch func()
}

func (m *clipboardContentMatcher) Write(p []byte) (int, error) {
	if m.mismatch {
		return len(p), nil
	}
	remaining := m.want[m.offset:]
	if len(p) > len(remaining) || string(p) != remaining[:len(p)] {
		m.mismatch = true
		if m.onMismatch != nil {
			m.onMismatch()
		}
		return len(p), nil
	}
	m.offset += len(p)
	return len(p), nil
}

func (m *clipboardContentMatcher) matches() bool {
	return !m.mismatch && m.offset == len(m.want)
}

// waylandContentMatches reports whether the compositor already serves want.
func (c *extCmdClipboard) waylandContentMatches(ctx context.Context, want string) bool {
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := c.foregroundCommand(probeCtx, c.getCmd)
	matcher := &clipboardContentMatcher{want: want, onMismatch: cancel}
	cmd.Stdout = matcher
	return cmd.Run() == nil && matcher.matches()
}

// waitWaylandContent waits until the compositor serves want.
//
// Clipboard ownership has no readiness event in this external-tool protocol.
// The owner is started with --foreground precisely so it keeps running while it
// holds the selection, which means its exit is a death signal rather than
// evidence that the new content is being served. Observation of the compositor
// is therefore polled, and the interval backs off because each read forks
// wl-paste: the compositor needs the same order of time to answer no matter how
// often it is asked, so a fixed short interval converts a slow compositor into
// thousands of process creations inside one readiness budget.
func (c *extCmdClipboard) waitWaylandContent(ctx context.Context, want string) error {
	if c == nil || len(c.getCmd) == 0 || c.getCmd[0] == "" {
		return fmt.Errorf("clipboard set: Wayland readiness command is not configured")
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.waylandContentMatches(ctx, want) {
			// A subprocess can finish with a matching value as the caller
			// cancels. Completion does not override the canceled request.
			return ctx.Err()
		}
		timer := time.NewTimer(pollpkg.AdaptivePoll(attempt, waylandPollMinInterval, waylandPollMaxInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *extCmdClipboard) Close() error {
	if c != nil {
		observer := c.wayland.Swap(nil)
		if cached := c.boundObserver.Swap(nil); cached != nil {
			_ = cached.session.Close()
		}
		if cached := c.boundPrimaryObserver.Swap(nil); cached != nil {
			_ = cached.session.Close()
		}
		if owner := c.prepared.Swap(nil); owner != nil {
			owner.stop()
		}
		if owner := c.reusableOwner.Swap(nil); owner != nil {
			_ = owner.control.Close()
		}
		if observer != nil {
			if session := observer.session.Swap(nil); session != nil {
				return session.Close()
			}
		}
	}
	return nil
}

func (c *extCmdClipboard) SupportedOperations() []string {
	if c != nil && c.wayland.Load() != nil && len(c.setCmd) == 0 && !c.supportsNativeWaylandWrite() {
		return capability.Operations("clipboard", "set")
	}
	if !c.supportsPrimary() {
		return capability.Operations("clipboard", "get-primary")
	}
	return capability.Operations("clipboard")
}

// SupportedOperations reports the operations supported by the GNOME backend.
func (c *GnomeNativeClipboard) SupportedOperations() []string {
	return capability.Operations("clipboard")
}
