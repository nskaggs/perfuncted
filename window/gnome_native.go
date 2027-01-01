//go:build linux
// +build linux

package window

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"sync"

	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/gnomebridge"
)

var _ IDManager = (*GnomeNativeManager)(nil)

// GnomeNativeManager uses Mutter's typed window API exposed by the bundled
// bridge; it never sends JavaScript or otherwise evaluates Shell code.
type GnomeNativeManager struct {
	bridge       *gnomebridge.Client
	events       chan Event
	stopEvents   chan struct{}
	eventsDone   chan struct{}
	stopEventsMu sync.Once
}

// NewGnomeNativeManagerForRuntime connects to the native GNOME bridge.
func NewGnomeNativeManagerForRuntime(rt env.Runtime) (*GnomeNativeManager, error) {
	return NewGnomeNativeManagerForRuntimeContext(context.Background(), rt)
}

// NewGnomeNativeManagerForRuntimeContext connects to the native GNOME bridge
// and registers its window event subscription while honoring ctx.
//
// ctx bounds connection and event-registration setup only. The event stream
// deliberately outlives it: session capability setup cancels its startup
// context as soon as this constructor returns, so a stream governed by ctx
// would report a closed stream for the whole session. Close owns the stream's
// end.
func NewGnomeNativeManagerForRuntimeContext(ctx context.Context, rt env.Runtime) (*GnomeNativeManager, error) {
	ctx = contextutil.Default(ctx)
	bridge, err := gnomebridge.ConnectForCapability(ctx, rt, gnomebridge.CapabilityWindows)
	if err != nil {
		return nil, fmt.Errorf("window/gnome-native: %w", err)
	}
	bridgeEvents, cancelEvents, err := bridge.SubscribeWindowEvents(ctx)
	if err != nil {
		_ = bridge.Close()
		return nil, fmt.Errorf("window/gnome-native: subscribe to window events: %w", err)
	}
	m := &GnomeNativeManager{
		bridge:     bridge,
		events:     make(chan Event, 64),
		stopEvents: make(chan struct{}),
		eventsDone: make(chan struct{}),
	}
	go m.forwardWindowEvents(bridgeEvents, cancelEvents)
	return m, nil
}

func (m *GnomeNativeManager) forwardWindowEvents(events <-chan gnomebridge.WindowEvent, cancel func()) {
	defer close(m.eventsDone)
	defer close(m.events)
	defer cancel()
	for {
		select {
		case <-m.stopEvents:
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			converted := Event{ID: event.ID}
			switch event.Kind {
			case gnomebridge.WindowAddedEvent:
				converted.Kind = WindowAddedEvent
				converted.Window = toWindowInfo(event.Window)
				if converted.ID == "" {
					converted.ID = event.Window.ID
				}
			case gnomebridge.WindowRemovedEvent:
				converted.Kind = WindowRemovedEvent
			case gnomebridge.WindowChangedEvent:
				converted.Kind = WindowChangedEvent
				converted.Window = toWindowInfo(event.Window)
				if converted.ID == "" {
					converted.ID = event.Window.ID
				}
			case gnomebridge.FocusChangedEvent:
				converted.Kind = FocusChangedEvent
			default:
				continue
			}
			select {
			case <-m.stopEvents:
				return
			default:
			}
			select {
			case m.events <- converted:
			case <-m.stopEvents:
				return
			default:
				// Delivery is intentionally lossy here. The bridge has already
				// coalesced pending changes, and a slow or unused optional event
				// consumer must never block D-Bus dispatch.
			}
		}
	}
}

// WindowEvents returns native GNOME window lifecycle and focus events. The
// bounded stream is lossy for slow consumers, including for lifecycle and
// focus events, but it cannot block D-Bus dispatch.
func (m *GnomeNativeManager) WindowEvents() <-chan Event {
	if m == nil {
		return nil
	}
	return m.events
}

func toWindowInfo(window gnomebridge.WindowInfo) Info {
	var id uint64
	if parsed, err := strconv.ParseUint(window.ID, 10, 64); err == nil {
		id = parsed
	}
	frame := observedGeometry(float64(window.X), float64(window.Y), float64(window.Width), float64(window.Height))
	var units string
	if frame.Available() {
		units = "logical"
	}
	return Info{
		CoordinateUnits: units,
		FrameGeometry:   frame,
		ID:              id,
		NativeID:        window.ID,
		Title:           window.Title,
		AppID:           window.AppID,
		Class:           window.Class,
		PID:             window.PID,
		X:               int(window.X),
		Y:               int(window.Y),
		W:               int(window.Width),
		H:               int(window.Height),
		Active:          window.Active,
		Minimized:       window.Minimized,
		Maximized:       window.Maximized,
		Fullscreen:      window.Fullscreen,
	}
}

func toWindowSnapshot(snapshot gnomebridge.WindowSnapshot) Info {
	info := toWindowInfo(snapshot.Window)
	info.ClientGeometry = observedGeometry(float64(snapshot.ClientX), float64(snapshot.ClientY),
		float64(snapshot.ClientWidth), float64(snapshot.ClientHeight))
	if info.ClientGeometry.Available() {
		info.CoordinateUnits = "logical"
	}
	return info
}

func (m *GnomeNativeManager) checkBridge() error {
	if m == nil || m.bridge == nil {
		return fmt.Errorf("window/gnome-native: manager is not initialised")
	}
	return nil
}

// List returns the visible GNOME windows.
func (m *GnomeNativeManager) List(ctx context.Context) ([]Info, error) {
	if err := m.checkBridge(); err != nil {
		return nil, err
	}
	if m.bridge.HasCapability(gnomebridge.CapabilityWindowGeometry) {
		snapshots, err := m.bridge.WindowSnapshots(ctx, "")
		if err != nil {
			return nil, err
		}
		out := make([]Info, 0, len(snapshots))
		for _, snapshot := range snapshots {
			out = append(out, toWindowSnapshot(snapshot))
		}
		return out, nil
	}
	windows, err := m.bridge.ListWindows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(windows))
	for _, window := range windows {
		out = append(out, toWindowInfo(window))
	}
	return out, nil
}

// IterateWindows returns an iterator over visible GNOME windows.
func (m *GnomeNativeManager) IterateWindows(ctx context.Context) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		ctx = contextutil.Default(ctx)
		windows, err := m.List(ctx)
		if err != nil {
			yield(Info{}, err)
			return
		}
		for _, window := range windows {
			if err := ctx.Err(); err != nil {
				yield(Info{}, err)
				return
			}
			if !yield(window, nil) {
				return
			}
		}
	}
}

// ActiveTitle returns the title of the focused GNOME window.
func (m *GnomeNativeManager) ActiveTitle(ctx context.Context) (string, error) {
	if err := m.checkBridge(); err != nil {
		return "", err
	}
	window, err := m.bridge.GetActiveWindow(ctx)
	if err != nil {
		return "", err
	}
	return window.Title, nil
}

// Sync verifies that the GNOME bridge is responsive.
func (m *GnomeNativeManager) Sync(ctx context.Context) error {
	ctx = contextutil.Default(ctx)
	if err := m.checkBridge(); err != nil {
		return err
	}
	return m.bridge.Ping(ctx)
}

func (m *GnomeNativeManager) action(ctx context.Context, action func(context.Context) error) error {
	if err := m.checkBridge(); err != nil {
		return err
	}
	err := action(contextutil.Default(ctx))
	if errors.Is(err, gnomebridge.ErrObjectNotFound) {
		return ErrWindowNotFound
	}
	return err
}

// ActivateByID activates the GNOME window identified by id.
func (m *GnomeNativeManager) ActivateByID(ctx context.Context, id string) error {
	return m.action(ctx, func(ctx context.Context) error { return m.bridge.Activate(ctx, id) })
}

// MoveByID moves the GNOME window identified by id.
func (m *GnomeNativeManager) MoveByID(ctx context.Context, id string, x, y int) error {
	return m.action(ctx, func(ctx context.Context) error {
		if err := ValidatePosition(x, y); err != nil {
			return err
		}
		return m.bridge.Move(ctx, id, int32(x), int32(y))
	})
}

// ResizeByID resizes the GNOME window identified by id.
func (m *GnomeNativeManager) ResizeByID(ctx context.Context, id string, width, height int) error {
	return m.action(ctx, func(ctx context.Context) error {
		if err := ValidateSize(width, height); err != nil {
			return err
		}
		return m.bridge.Resize(ctx, id, int32(width), int32(height))
	})
}

// CloseWindowByID closes the GNOME window identified by id.
func (m *GnomeNativeManager) CloseWindowByID(ctx context.Context, id string) error {
	return m.action(ctx, func(ctx context.Context) error { return m.bridge.CloseWindow(ctx, id) })
}

// MinimizeByID minimizes the GNOME window identified by id.
func (m *GnomeNativeManager) MinimizeByID(ctx context.Context, id string) error {
	return m.action(ctx, func(ctx context.Context) error { return m.bridge.Minimize(ctx, id) })
}

// MaximizeByID maximizes the GNOME window identified by id.
func (m *GnomeNativeManager) MaximizeByID(ctx context.Context, id string) error {
	return m.action(ctx, func(ctx context.Context) error { return m.bridge.Maximize(ctx, id) })
}

// FullscreenByID makes the GNOME window identified by id fullscreen.
func (m *GnomeNativeManager) FullscreenByID(ctx context.Context, id string) error {
	return m.action(ctx, func(ctx context.Context) error { return m.bridge.Fullscreen(ctx, id) })
}

// UnfullscreenByID exits fullscreen for the GNOME window identified by id.
func (m *GnomeNativeManager) UnfullscreenByID(ctx context.Context, id string) error {
	return m.action(ctx, func(ctx context.Context) error { return m.bridge.Unfullscreen(ctx, id) })
}

// RestoreByID restores the GNOME window identified by id.
func (m *GnomeNativeManager) RestoreByID(ctx context.Context, id string) error {
	return m.action(ctx, func(ctx context.Context) error { return m.bridge.Restore(ctx, id) })
}

// InfoByID returns fresh information for a GNOME window.
func (m *GnomeNativeManager) InfoByID(ctx context.Context, id string) (Info, error) {
	if err := m.checkBridge(); err != nil {
		return Info{}, err
	}
	if strings.TrimSpace(id) == "" {
		return Info{}, ErrWindowNotFound
	}
	if m.bridge.HasCapability(gnomebridge.CapabilityWindowGeometry) {
		snapshots, err := m.bridge.WindowSnapshots(ctx, id)
		if errors.Is(err, gnomebridge.ErrObjectNotFound) {
			return Info{}, ErrWindowNotFound
		}
		if err != nil {
			return Info{}, err
		}
		return toWindowSnapshot(snapshots[0]), nil
	}
	window, err := m.bridge.GetWindow(ctx, id)
	if errors.Is(err, gnomebridge.ErrObjectNotFound) {
		return Info{}, ErrWindowNotFound
	}
	if err != nil {
		return Info{}, err
	}
	return toWindowInfo(window), nil
}

func (m *GnomeNativeManager) checkDesktopCapability() error {
	if err := m.checkBridge(); err != nil {
		return err
	}
	if !m.bridge.HasCapability(gnomebridge.CapabilityVirtualDesktops) {
		return ErrNotSupported
	}
	return nil
}

// ListDesktops returns GNOME workspaces in compositor order.
func (m *GnomeNativeManager) ListDesktops(ctx context.Context) ([]DesktopInfo, error) {
	if err := m.checkDesktopCapability(); err != nil {
		return nil, err
	}
	rows, err := m.bridge.ListDesktops(ctx)
	if err != nil {
		return nil, err
	}
	desktops := make([]DesktopInfo, len(rows))
	for i, row := range rows {
		desktops[i] = DesktopInfo{ID: row.ID, Name: row.Name, Position: int(row.Position), Current: row.Current}
	}
	return desktops, nil
}

// SwitchDesktop selects an existing GNOME workspace.
func (m *GnomeNativeManager) SwitchDesktop(ctx context.Context, id string) error {
	if err := m.checkDesktopCapability(); err != nil {
		return err
	}
	current, err := m.bridge.SwitchDesktop(ctx, id)
	if errors.Is(err, gnomebridge.ErrDesktopNotFound) {
		return ErrDesktopNotFound
	}
	if err != nil {
		return err
	}
	if !current {
		return fmt.Errorf("window/gnome-native: compositor did not select desktop %q", id)
	}
	contextutil.RecordDesktopSwitchObservation(ctx)
	return nil
}

// SetWindowDesktopByID moves a GNOME window to an existing workspace.
func (m *GnomeNativeManager) SetWindowDesktopByID(ctx context.Context, windowID, desktopID string) error {
	if err := m.checkDesktopCapability(); err != nil {
		return err
	}
	err := m.action(ctx, func(ctx context.Context) error { return m.bridge.SetWindowDesktop(ctx, windowID, desktopID) })
	if errors.Is(err, gnomebridge.ErrDesktopNotFound) {
		return ErrDesktopNotFound
	}
	if errors.Is(err, gnomebridge.ErrDesktopAssignmentUnsupported) {
		return fmt.Errorf("window/gnome-native: window is visible on all workspaces: %w", ErrNotSupported)
	}
	return err
}

// DesktopAssignmentInfoByID returns the identity and workspace of one GNOME window.
func (m *GnomeNativeManager) DesktopAssignmentInfoByID(ctx context.Context, id string) (Info, error) {
	if err := m.checkDesktopCapability(); err != nil {
		return Info{}, err
	}
	row, desktopID, sticky, err := m.bridge.GetWindowDesktop(ctx, id)
	if errors.Is(err, gnomebridge.ErrObjectNotFound) {
		return Info{}, ErrWindowNotFound
	}
	if err != nil {
		return Info{}, err
	}
	info := toWindowInfo(row)
	info.DesktopIDs = desktopID
	info.OnAllDesktops = sticky
	return info, nil
}

// SupportedOperations reports the operations supported by the GNOME backend.
func (m *GnomeNativeManager) SupportedOperations() []string {
	operations := append(capability.Operations("windows"), "events")
	if m != nil && m.bridge.HasCapability(gnomebridge.CapabilityVirtualDesktops) {
		operations = append(operations, "list-desktops", "switch-desktop", "set-window-desktop")
	}
	return operations
}

// Close releases the GNOME bridge connection.
func (m *GnomeNativeManager) Close() error {
	if m == nil || m.bridge == nil {
		return nil
	}
	if m.stopEvents != nil {
		m.stopEventsMu.Do(func() { close(m.stopEvents) })
	}
	if m.eventsDone != nil {
		<-m.eventsDone
	}
	return m.bridge.Close()
}
