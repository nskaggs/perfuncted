package accessibility

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
)

type eventSubscriber struct {
	out     chan Event
	done    chan struct{}
	dropped uint64
}

type eventStart struct {
	done           chan struct{}
	err            error
	callerCanceled bool
}

const (
	observationHistoryLimit = 8192
	eventObjectIface        = "org.a11y.atspi.Event.Object"
	eventWindowIface        = "org.a11y.atspi.Event.Window"
)

type objectIdentity struct {
	busName    string
	objectPath string
}

func (id objectIdentity) valid() bool {
	return id.busName != "" && id.objectPath != ""
}

type observationChange struct {
	revision       uint64
	kind           string
	node           objectIdentity
	parent         objectIdentity
	removedChild   objectIdentity
	cacheAdd       bool
	cacheItem      cacheItem
	cacheRemove    bool
	childrenRemove bool
	unknown        bool
}

func (b *dbusBackend) Events(ctx context.Context, opts EventOptions) (<-chan Event, error) {
	if ctx == nil {
		return nil, errors.New("accessibility: nil context")
	}
	if b == nil {
		return nil, ErrDisconnected
	}
	opts = opts.normalized()
	out := make(chan Event, opts.Buffer)
	for {
		if err := ctx.Err(); err != nil {
			close(out)
			return nil, err
		}
		if err := b.connected(); err != nil {
			close(out)
			return nil, err
		}
		id, _, wait, err := b.reserveEventSubscriber(out)
		if err != nil {
			close(out)
			return nil, err
		}
		if wait != nil {
			if err := waitForEventRun(ctx, wait); err != nil {
				close(out)
				return nil, err
			}
			continue
		}
		if err := b.startEvents(ctx, opts.RequireSemanticCoverage); err != nil {
			b.eventsMu.Lock()
			if subscriber, ok := b.subscribers[id]; ok {
				delete(b.subscribers, id)
				closeEventSubscriber(subscriber)
			}
			b.eventsMu.Unlock()
			return nil, err
		}
		go b.watchSubscriber(ctx, id)
		return out, nil
	}
}

// reserveEventSubscriber admits a subscriber only when no zero-subscriber
// dispatcher run is still being torn down. The caller waits on the returned
// run completion channel without holding eventsMu, then retries admission.
func (b *dbusBackend) reserveEventSubscriber(out chan Event) (id uint64, start bool, wait <-chan struct{}, err error) {
	b.eventsMu.Lock()
	defer b.eventsMu.Unlock()
	if b.eventsRetired {
		return 0, false, nil, ErrDisconnected
	}
	if len(b.subscribers) == 0 {
		switch {
		case b.eventCancel != nil:
			if b.eventDone == nil {
				return 0, false, nil, errors.New("accessibility: event dispatcher has no completion signal")
			}
			return 0, false, b.eventDone, nil
		case b.eventStarting != nil:
			if b.eventStarting.done == nil {
				return 0, false, nil, errors.New("accessibility: event setup has no completion signal")
			}
			return 0, false, b.eventStarting.done, nil
		}
	}
	if b.subscribers == nil {
		b.subscribers = make(map[uint64]*eventSubscriber)
	}
	b.nextSubscriber++
	id = b.nextSubscriber
	b.subscribers[id] = &eventSubscriber{out: out, done: make(chan struct{})}
	return id, b.eventCancel == nil, nil, nil
}

func waitForEventRun(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *dbusBackend) beginEventDispatcherCleanup(done chan struct{}) {
	b.eventsMu.Lock()
	if b.eventDone == done {
		for id, subscriber := range b.subscribers {
			closeEventSubscriber(subscriber)
			delete(b.subscribers, id)
		}
	}
	b.eventsMu.Unlock()
}

func closeEventSubscriber(subscriber *eventSubscriber) {
	if subscriber.done != nil {
		close(subscriber.done)
	}
	close(subscriber.out)
}

func (b *dbusBackend) finishEventDispatcher(done chan struct{}) {
	b.eventsMu.Lock()
	if b.eventDone == done {
		b.eventCancel, b.eventDone = nil, nil
		b.eventAccess = nil
		b.eventRegistered = nil
	}
	// Wake admission waiters only after the old run is no longer published.
	close(done)
	b.eventsMu.Unlock()
}

func registerEvents(ctx context.Context, access *dbus.Conn, requireSemanticCoverage bool) (dbus.BusObject, []string, error) {
	registered := []string{
		"object:property-change",
		"object:state-changed",
		"object:children-changed",
		"object:text-changed",
		"object:visible-data-changed",
		"focus:focus",
		"window:activate",
		"window:deactivate",
		"window:create",
		"window:destroy",
	}
	registry := access.Object(registryName, registryPath)
	unique := ""
	if names := access.Names(); len(names) > 0 {
		unique = names[0]
	}
	registered, err := registerEventFamilies(ctx, registry, unique, registered)
	if err != nil {
		return registry, registered, err
	}
	if requireSemanticCoverage {
		if err := validateSemanticEventCoverage(registered); err != nil {
			return registry, registered, err
		}
	}
	return registry, registered, nil
}

var semanticObservationEventFamilies = [...]string{
	"object:property-change",
	"object:state-changed",
	"object:children-changed",
	"object:text-changed",
	"object:visible-data-changed",
	"focus:focus",
	"window:create",
	"window:destroy",
}

func validateSemanticEventCoverage(registered []string) error {
	have := make(map[string]struct{}, len(registered))
	for _, family := range registered {
		have[family] = struct{}{}
	}
	for _, required := range semanticObservationEventFamilies {
		if _, ok := have[required]; !ok {
			return fmt.Errorf("accessibility: semantic event coverage missing %s: %w", required, ErrUnsupported)
		}
	}
	return nil
}

// registerEventFamilies tolerates providers that do not expose every AT-SPI
// event family for general notifications. Semantic observation applies an
// additional coverage check before accepting the stream. The returned slice
// contains successful registrations and canceled attempts with an ambiguous
// remote result so setup cleanup can compensate for both.
func registerEventFamilies(ctx context.Context, registry eventRegistrar, unique string, eventTypes []string) ([]string, error) {
	registered := make([]string, 0, len(eventTypes))
	for _, eventType := range eventTypes {
		if err := ctx.Err(); err != nil {
			return registered, err
		}
		if err := registry.CallWithContext(ctx, registryName+".RegisterEvent", 0, eventType, []string{}, unique).Err; err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				// The provider may finish registration after the caller stops waiting
				// for its reply. Include this family so setup cleanup compensates for
				// that ambiguous remote outcome.
				registered = append(registered, eventType)
				return registered, ctxErr
			}
			continue
		}
		registered = append(registered, eventType)
		// The provider may acknowledge a successful registration after the
		// caller cancels. Track that family for compensation but never
		// proceed to register additional families or publish success.
		if err := ctx.Err(); err != nil {
			return registered, err
		}
	}
	if err := ctx.Err(); err != nil {
		return registered, err
	}
	if len(registered) == 0 {
		return nil, fmt.Errorf("accessibility: no AT-SPI event family registered: %w", ErrUnsupported)
	}
	return registered, nil
}

func subscribeEventMatches(ctx context.Context, access *dbus.Conn) ([][]dbus.MatchOption, error) {
	matches := [][]dbus.MatchOption{
		{dbus.WithMatchInterface(eventObjectIface)},
		{dbus.WithMatchInterface("org.a11y.atspi.Event.Focus")},
		{dbus.WithMatchInterface(eventWindowIface)},
		{dbus.WithMatchInterface(cacheIface)},
	}
	for i, match := range matches {
		if err := access.AddMatchSignalContext(ctx, match...); err != nil {
			return matches[:i], fmt.Errorf("accessibility: subscribe events: %w", err)
		}
	}
	return matches, nil
}

func removeEventMatches(ctx context.Context, access *dbus.Conn, matches [][]dbus.MatchOption) {
	if access == nil {
		return
	}
	for _, match := range matches {
		_ = access.RemoveMatchSignalContext(ctx, match...)
	}
}

type eventRegistrar interface {
	CallWithContext(context.Context, string, dbus.Flags, ...any) *dbus.Call
}

func deregisterEvents(ctx context.Context, registry eventRegistrar, registered []string) {
	if registry == nil {
		return
	}
	for _, eventType := range registered {
		_ = registry.CallWithContext(ctx, registryName+".DeregisterEvent", 0, eventType).Err
	}
}

type eventDeliveryKey struct {
	kind, property, value string
	node                  NodeID
	subject               cacheObjectRef
}

type eventCoalesceKey struct {
	delivery eventDeliveryKey
	addition cacheItem
}

func coalesceEvent(lastKey *eventCoalesceKey, lastAt *time.Time, sig *dbus.Signal, event Event) bool {
	if lastKey == nil || lastAt == nil {
		return false
	}
	key, identifiable := deliveryKeyForSignal(sig, event)
	if !identifiable {
		*lastKey, *lastAt = eventCoalesceKey{}, event.Timestamp
		return false
	}
	// Out-of-order timestamps must not be treated as duplicates: negative
	// durations are also less than the coalescing window but indicate that
	// the earlier reference is no longer authoritative.
	elapsed := event.Timestamp.Sub(*lastAt)
	if key.delivery == lastKey.delivery && !lastAt.IsZero() && elapsed >= 0 && elapsed <= eventCoalesceWindow &&
		(key.addition.Object.BusName == "" || reflect.DeepEqual(key.addition, lastKey.addition)) {
		return true
	}
	*lastKey, *lastAt = key, event.Timestamp
	return false
}

func deliveryKeyForSignal(sig *dbus.Signal, event Event) (eventCoalesceKey, bool) {
	// Protected values and text changes omit the changed content. Matching
	// metadata, including the same text offset, cannot prove a duplicate.
	if sensitiveEventProperty(event.Property) || textChangeEvent(event.Kind) {
		return eventCoalesceKey{}, false
	}
	// A non-sensitive property can change multiple times inside one window.
	// A reused path in a new generation or incarnation is a different node.
	key := eventCoalesceKey{delivery: eventDeliveryKey{kind: event.Kind, node: event.Node, property: event.Property, value: event.Value}}
	identifiable := true
	if sig != nil {
		switch {
		case atspiSignal(sig.Name, eventObjectIface, "ChildrenChanged"):
			// Two children can occupy the same index in consecutive signals.
			key.delivery.subject, identifiable = childrenChangedObject(sig.Body)
		case atspiSignal(sig.Name, cacheIface, "RemoveAccessible"):
			// Removals for an entire application are emitted at one cache path.
			key.delivery.subject, identifiable = cacheObjectRefFromSignal(sig.Body)
			identifiable = identifiable && key.delivery.subject.BusName == sig.Sender
		case atspiSignal(sig.Name, cacheIface, "AddAccessible"):
			// An existing object can be announced with new metadata or ancestry.
			key.addition, identifiable = cacheItemFromSignal(sig.Body)
			identifiable = identifiable && key.addition.Object.BusName == sig.Sender
			key.delivery.subject = key.addition.Object
		}
	}
	return key, identifiable
}

func signalEvent(sig *dbus.Signal) Event {
	event := Event{Timestamp: time.Now()}
	if sig == nil {
		return event
	}
	event.Kind = sig.Name
	event.Node = NodeID{BusName: sig.Sender, ObjectPath: string(sig.Path)}
	if len(sig.Body) > 0 {
		if property, ok := sig.Body[0].(string); ok {
			event.Property = property
		}
	}
	if len(sig.Body) > 1 && !sensitiveEventProperty(event.Property) {
		if textChangeEvent(event.Kind) {
			if offset, ok := sig.Body[1].(int32); ok {
				event.Value = strconv.FormatInt(int64(offset), 10)
			}
		} else {
			event.Value = fmt.Sprint(sig.Body[1])
		}
	}
	return event
}

func textChangeEvent(kind string) bool {
	member := kind[strings.LastIndexAny(kind, ".:")+1:]
	return member == "TextChanged" || member == "text-changed"
}

func sensitiveEventProperty(property string) bool {
	lower := strings.ToLower(strings.TrimSpace(property))
	return strings.Contains(lower, "value") || strings.Contains(lower, "text") || strings.Contains(lower, "password") || strings.Contains(lower, "secret") || strings.Contains(lower, "protected")
}

func (b *dbusBackend) startEvents(ctx context.Context, requireSemanticCoverage bool) error { //nolint:contextcheck,gocyclo // setup owns a bounded context derived from the caller.
	if ctx == nil {
		return errors.New("accessibility: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.connected(); err != nil {
		return err
	}
	// The physical stream belongs to the backend, not to the first caller's
	// subscription. Setup remains caller-cancellable; after setup, the
	// dispatcher is owned by the backend and is stopped by the last subscriber
	// or Close.
	retries := 0
	for {
		b.eventsMu.Lock()
		// A caller may cancel while connected() waits on the backend lock.
		// Never reuse a live dispatcher on behalf of that canceled caller.
		if err := ctx.Err(); err != nil {
			b.eventsMu.Unlock()
			return err
		}
		if b.eventsRetired {
			b.eventsMu.Unlock()
			return ErrDisconnected
		}
		if b.eventCancel != nil {
			if requireSemanticCoverage {
				if err := validateSemanticEventCoverage(b.eventRegistered); err != nil {
					b.eventsMu.Unlock()
					return err
				}
			}
			b.eventsMu.Unlock()
			return nil
		}
		if b.eventStarting != nil {
			state := b.eventStarting
			b.eventsMu.Unlock()
			connectedErr := b.connected()
			retry, err := waitForEventStart(ctx, state, connectedErr, retries)
			if retry {
				retries++
				continue
			}
			if err != nil {
				return err
			}
			continue
		}
		state := &eventStart{done: make(chan struct{})}
		setupCtx, setupCancel := eventSetupContext(ctx)
		access := b.eventConnection()
		if access == nil {
			b.eventsMu.Unlock()
			setupCancel()
			return ErrDisconnected
		}
		b.eventStarting = state
		b.eventStartStop = setupCancel
		b.eventAccess = access
		b.eventsMu.Unlock()

		registry, registered, err := registerEvents(setupCtx, access, requireSemanticCoverage)
		var matches [][]dbus.MatchOption
		if err == nil {
			matches, err = subscribeEventMatches(setupCtx, access)
		}
		setupCancel()
		if err != nil {
			cleanupCtx, cancel := eventCleanupContext()        //nolint:contextcheck // cleanup is an independent bounded shutdown operation.
			removeEventMatches(cleanupCtx, access, matches)    //nolint:contextcheck // cleanup is an independent bounded shutdown operation.
			deregisterEvents(cleanupCtx, registry, registered) //nolint:contextcheck // cleanup is an independent bounded shutdown operation.
			cancel()
			callerCanceled := ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
			b.finishEventStart(state, err, callerCanceled)
			return err
		}

		signals := make(chan *dbus.Signal, 256)
		access.Signal(signals)
		eventCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		b.eventsMu.Lock()
		live := !b.eventsRetired && b.connectedAccess(access) && len(b.subscribers) > 0
		if live {
			b.eventCancel, b.eventDone = cancel, done
			b.eventAccess = access
			b.eventRegistered = append(b.eventRegistered[:0], registered...)
		}
		if b.eventStarting == state {
			if !live {
				state.err = ErrDisconnected
			} else {
				b.eventStarting = nil
				b.eventStartStop = nil
				close(state.done)
			}
		}
		b.eventsMu.Unlock()
		if !live {
			cancel()
			access.RemoveSignal(signals)
			cleanupCtx, cleanupCancel := eventCleanupContext() //nolint:contextcheck // cleanup is an independent bounded shutdown operation.
			removeEventMatches(cleanupCtx, access, matches)    //nolint:contextcheck // cleanup is an independent bounded shutdown operation.
			deregisterEvents(cleanupCtx, registry, registered) //nolint:contextcheck // cleanup is an independent bounded shutdown operation.
			cleanupCancel()
			b.finishEventStart(state, ErrDisconnected, ctx.Err() != nil)
			return state.err
		}
		go func() {
			defer cancel()
			b.runEventDispatcher(eventCtx, access, signals, matches, registry, registered, done)
		}()
		return nil
	}
}

func eventSetupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return contextutil.WithTimeoutFallback(ctx, eventSetupTimeout)
}

// waitForEventStart isolates a setup attempt's caller-owned cancellation from
// other subscribers. A healthy waiter may retry one canceled attempt, while a
// real provider failure is returned unchanged and retries stay bounded.
func waitForEventStart(ctx context.Context, state *eventStart, connectedErr error, retries int) (retry bool, err error) {
	// A canceled subscriber cannot inherit another subscriber's completed
	// dispatcher setup. Both channels can become ready in the same select.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	select {
	case <-state.done:
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if state.err == nil {
			return false, nil
		}
		if state.callerCanceled && ctx.Err() == nil && connectedErr == nil && retries < eventStartRetryLimit {
			return true, nil
		}
		if state.callerCanceled && connectedErr != nil {
			return false, connectedErr
		}
		return false, state.err
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (b *dbusBackend) eventConnection() *dbus.Conn {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	access := b.access
	b.mu.RUnlock()
	return access
}

func (b *dbusBackend) connectedAccess(access *dbus.Conn) bool {
	if b == nil || access == nil {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return !b.closed && !b.disconnected && b.access == access
}

func (b *dbusBackend) finishEventStart(state *eventStart, err error, callerCanceled bool) {
	b.eventsMu.Lock()
	if b.eventStarting == state {
		state.err = err
		state.callerCanceled = callerCanceled
		b.eventStarting = nil
		b.eventStartStop = nil
		b.eventAccess = nil
		b.eventRegistered = nil
		close(state.done)
	}
	b.eventsMu.Unlock()
}

func (b *dbusBackend) watchSubscriber(ctx context.Context, id uint64) {
	if ctx == nil || ctx.Done() == nil {
		// A non-cancelable context has no caller-owned lifetime to watch. The
		// dispatcher and backend Close still close this subscriber, so do not
		// strand a goroutine waiting forever on context.Background().
		return
	}
	b.eventsMu.Lock()
	subscriber, ok := b.subscribers[id]
	if !ok {
		b.eventsMu.Unlock()
		return
	}
	done := subscriber.done
	b.eventsMu.Unlock()
	select {
	case <-ctx.Done():
	case <-done:
		return
	}
	b.eventsMu.Lock()
	removed := false
	if subscriber, ok := b.subscribers[id]; ok {
		delete(b.subscribers, id)
		closeEventSubscriber(subscriber)
		removed = true
	}
	last := removed && len(b.subscribers) == 0
	cancel := b.eventCancel
	var startCancel context.CancelFunc
	if last && cancel == nil {
		startCancel = b.eventStartStop
	}
	b.eventsMu.Unlock()
	if last && cancel != nil {
		cancel()
	} else if last && startCancel != nil {
		startCancel()
	}
}

func (b *dbusBackend) runEventDispatcher(ctx context.Context, access *dbus.Conn, signals chan *dbus.Signal, matches [][]dbus.MatchOption, registry dbus.BusObject, registered []string, done chan struct{}) {
	defer func() { //nolint:contextcheck // dispatcher cleanup deliberately uses a bounded shutdown context.
		// When both the dispatcher cancellation and D-Bus connection close,
		// select can choose the caller cancellation branch first. Never close
		// subscriber streams while leaving handles from a dead bus valid.
		if !access.Connected() || access.Context().Err() != nil {
			b.invalidateDisconnectedEventConnection()
		}
		// Close admission before cleanup can block on remote deregistration. A
		// zero-subscriber run remains identifiable by its non-nil cancel/done
		// pair, so newcomers wait until the old physical stream is fully retired.
		b.beginEventDispatcherCleanup(done)

		cleanupCtx, cancel := eventCleanupContext()
		defer cancel()
		access.RemoveSignal(signals)
		removeEventMatches(cleanupCtx, access, matches)
		deregisterEvents(cleanupCtx, registry, registered)
		b.finishEventDispatcher(done)
	}()
	var lastKey eventCoalesceKey
	var lastAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-access.Context().Done():
			b.invalidateDisconnectedEventConnection()
			return
		case sig, ok := <-signals:
			if !ok {
				// godbus terminates the signal channel before canceling the
				// connection context. During that interval Connected() can still
				// report true. A closed event source can no longer prove handle
				// freshness, so invalidate unconditionally before retiring it.
				b.invalidateDisconnectedEventConnection()
				return
			}
			event := signalEvent(sig)
			// Every physical signal owns exactly one backend transition. Delivery
			// coalescing is deliberately evaluated only after invalidation/cache
			// handling so a dropped notification can never leave a fresh snapshot
			// looking current after a second signal.
			var active bool
			event, active = b.prepareEventTransition(sig, event)
			if !active {
				continue
			}
			if coalesceEvent(&lastKey, &lastAt, sig, event) {
				b.eventsMu.Lock()
				for _, subscriber := range b.subscribers {
					subscriber.dropped++
				}
				b.eventsMu.Unlock()
				continue
			}
			b.deliverEvent(event)
		}
	}
}

// invalidateDisconnectedEventConnection marks the old handle generation as
// unusable without waiting on this dispatcher's own cleanup signal.
func (b *dbusBackend) invalidateDisconnectedEventConnection() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.disconnected {
		return
	}
	b.disconnected = true
	b.generation++
	b.observationRevision++
	b.cacheRevision++
	b.cache, b.cacheItems, b.cacheApps = nil, nil, nil
	b.cacheChildrenIndex = nil
	b.toolkits = nil
}

// prepareEvent applies the state transition associated with one physical
// signal before delivery coalescing, then stamps the event with the current
// object-handle epoch.
func (b *dbusBackend) prepareEvent(sig *dbus.Signal, event Event) Event {
	prepared, _ := b.prepareEventTransition(sig, event)
	return prepared
}

func (b *dbusBackend) prepareEventTransition(sig *dbus.Signal, event Event) (Event, bool) {
	if b == nil {
		return event, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.disconnected {
		event.Node.Generation = b.generation
		return event, false
	}

	cacheSignal := sig != nil && cacheSignalName(sig.Name)
	b.cacheRevision++
	b.observationRevision++
	b.recordObservationLocked(sig, event, b.observationRevision)
	b.transitionObjectHandlesLocked(sig)
	b.cache, b.toolkits = nil, nil
	b.cacheChildrenIndex = nil
	if cacheSignal && !atspiSignal(sig.Name, cacheIface, "RemoveAccessible") {
		b.applyCacheSignalLocked(sig)
	} else if !cacheSignal {
		b.cacheItems, b.cacheApps = nil, nil
	}
	// RemoveAccessible is already complete: the handle transition either
	// retired every matching cache key or cleared the cache with the epoch.
	event.Node = b.nodeIDLocked(objectRef{BusName: event.Node.BusName, ObjectPath: dbus.ObjectPath(event.Node.ObjectPath)})
	return event, true
}

func (b *dbusBackend) transitionObjectHandlesLocked(sig *dbus.Signal) {
	if sig == nil {
		return
	}
	name := sig.Name
	switch {
	case atspiSignal(name, eventWindowIface, "Destroy"):
		b.revokeOrInvalidateLocked(objectIdentity{busName: sig.Sender, objectPath: string(sig.Path)})
	case atspiSignal(name, cacheIface, "RemoveAccessible"):
		b.transitionCacheRemovalLocked(sig)
	case atspiSignal(name, eventObjectIface, "ChildrenChanged"):
		b.transitionChildrenRemovalLocked(sig)
	case atspiSignal(name, eventObjectIface, "StateChanged"):
		b.transitionDefunctLocked(sig)
	}
}

func (b *dbusBackend) transitionCacheRemovalLocked(sig *dbus.Signal) {
	ref, ok := cacheObjectRefFromSignal(sig.Body)
	if !ok || ref.BusName != sig.Sender {
		b.invalidateAllHandlesLocked()
		return
	}
	b.revokeOrInvalidateLocked(objectIdentity{busName: ref.BusName, objectPath: string(ref.ObjectPath)})
}

func (b *dbusBackend) transitionChildrenRemovalLocked(sig *dbus.Signal) {
	if len(sig.Body) == 0 || sig.Body[0] != "remove" {
		return
	}
	ref, ok := childrenChangedObject(sig.Body)
	if !ok || ref.BusName != sig.Sender {
		b.invalidateAllHandlesLocked()
		return
	}
	b.revokeOrInvalidateLocked(objectIdentity{busName: ref.BusName, objectPath: string(ref.ObjectPath)})
}

func (b *dbusBackend) transitionDefunctLocked(sig *dbus.Signal) {
	if len(sig.Body) == 0 || sig.Body[0] != "defunct" {
		return
	}
	defunct, known := stateEnabled(sig.Body)
	if !known {
		b.invalidateAllHandlesLocked()
		return
	}
	if defunct {
		b.revokeOrInvalidateLocked(objectIdentity{busName: sig.Sender, objectPath: string(sig.Path)})
	}
}

func (b *dbusBackend) revokeOrInvalidateLocked(identity objectIdentity) {
	if !identity.valid() {
		b.invalidateAllHandlesLocked()
		return
	}
	if !b.revokeObjectLocked(identity) {
		b.invalidateAllHandlesLocked()
	}
}

func (b *dbusBackend) invalidateAllHandlesLocked() {
	b.generation++
	b.cache, b.cacheItems, b.cacheApps, b.toolkits = nil, nil, nil, nil
	b.cacheChildrenIndex = nil
	b.incarnations, b.parents = nil, nil
	b.parentCount = 0
	b.parentTrackingIncomplete = false
}

func childrenChangedObject(body []any) (cacheObjectRef, bool) {
	if len(body) != 5 {
		return cacheObjectRef{}, false
	}
	if _, ok := body[1].(int32); !ok {
		return cacheObjectRef{}, false
	}
	if _, ok := body[2].(int32); !ok {
		return cacheObjectRef{}, false
	}
	if _, ok := body[4].(map[string]dbus.Variant); !ok {
		return cacheObjectRef{}, false
	}
	return cacheObjectRefFromValue(body[3])
}

func stateEnabled(body []any) (bool, bool) {
	if len(body) != 5 {
		return false, false
	}
	if _, ok := body[2].(int32); !ok {
		return false, false
	}
	if _, ok := body[3].(dbus.Variant); !ok {
		return false, false
	}
	if _, ok := body[4].(map[string]dbus.Variant); !ok {
		return false, false
	}
	switch enabled := body[1].(type) {
	case int32:
		return enabled != 0, true
	case uint32:
		return enabled != 0, true
	case bool:
		return enabled, true
	default:
		return false, false
	}
}

func (b *dbusBackend) recordObservationLocked(sig *dbus.Signal, event Event, revision uint64) {
	change := observationChange{
		revision: revision,
		kind:     event.Kind,
		node:     objectIdentity{busName: event.Node.BusName, objectPath: event.Node.ObjectPath},
	}
	if sig == nil {
		change.unknown = true
	} else {
		switch {
		case atspiSignal(sig.Name, cacheIface, "AddAccessible"):
			change.cacheAdd = true
			item, ok := cacheItemFromSignal(sig.Body)
			if !ok || item.Object.BusName != sig.Sender || item.Application.BusName != item.Object.BusName {
				change.unknown = true
			} else {
				change.cacheItem = item
				change.node = objectIdentity{busName: item.Object.BusName, objectPath: string(item.Object.ObjectPath)}
				change.parent = cacheParentIdentity(item.Parent)
				if !change.node.valid() {
					change.unknown = true
				}
			}
		case atspiSignal(sig.Name, cacheIface, "RemoveAccessible"):
			b.recordCacheRemovalObservationLocked(&change, sig)
		case atspiSignal(sig.Name, eventObjectIface, "ChildrenChanged") && len(sig.Body) > 0 && sig.Body[0] == "remove":
			b.recordChildrenRemovalObservationLocked(&change, sig)
		default:
			if !change.node.valid() {
				change.unknown = true
			}
		}
	}
	if len(b.observationHistory) < observationHistoryLimit {
		b.observationHistory = append(b.observationHistory, change)
		return
	}
	b.observationFloor = b.observationHistory[b.observationHead].revision
	b.observationHistory[b.observationHead] = change
	b.observationHead = (b.observationHead + 1) % observationHistoryLimit
}

// observationChangesAfterLocked visits newer changes in revision order.
// The caller holds b.mu for the lifetime of the iteration.
func (b *dbusBackend) observationChangesAfterLocked(expected uint64) iter.Seq[observationChange] {
	return func(yield func(observationChange) bool) {
		for _, segment := range [...][]observationChange{b.observationHistory[b.observationHead:], b.observationHistory[:b.observationHead]} {
			if len(segment) == 0 || segment[len(segment)-1].revision <= expected {
				continue
			}
			first := 0
			if segment[0].revision <= expected {
				first = sort.Search(len(segment), func(i int) bool { return segment[i].revision > expected })
			}
			for _, change := range segment[first:] {
				if !yield(change) {
					return
				}
			}
		}
	}
}

func (b *dbusBackend) recordCacheRemovalObservationLocked(change *observationChange, sig *dbus.Signal) {
	change.cacheRemove = true
	ref, ok := cacheObjectRefFromSignal(sig.Body)
	if !ok || ref.BusName != sig.Sender {
		change.unknown = true
		return
	}
	change.node = objectIdentity{busName: ref.BusName, objectPath: string(ref.ObjectPath)}
	id := b.nodeIDLocked(objectRef(ref))
	if item, exists := b.cacheItems.get(id); exists {
		change.parent = cacheParentIdentity(item.Parent)
	}
}

func (b *dbusBackend) recordChildrenRemovalObservationLocked(change *observationChange, sig *dbus.Signal) {
	change.childrenRemove = true
	ref, ok := childrenChangedObject(sig.Body)
	if !ok || ref.BusName != sig.Sender {
		change.unknown = true
		return
	}
	change.removedChild = objectIdentity{busName: ref.BusName, objectPath: string(ref.ObjectPath)}
}

func cacheItemFromSignal(body []any) (cacheItem, bool) { //nolint:gocyclo // every AT-SPI wire field is checked before cache state is published.
	if len(body) == 0 {
		return cacheItem{}, false
	}
	var item cacheItem
	switch value := body[0].(type) {
	case cacheItem:
		item = value
	case *cacheItem:
		if value == nil {
			return cacheItem{}, false
		}
		item = *value
	case []any:
		if len(value) != 10 {
			return cacheItem{}, false
		}
		object, objectOK := cacheObjectRefFromValue(value[0])
		application, applicationOK := cacheObjectRefFromValue(value[1])
		parent, parentOK := cacheParentRefFromValue(value[2])
		index, indexOK := value[3].(int32)
		childCount, childCountOK := value[4].(int32)
		interfaces, interfacesOK := value[5].([]string)
		name, nameOK := value[6].(string)
		role, roleOK := value[7].(uint32)
		description, descriptionOK := value[8].(string)
		states, statesOK := value[9].([]uint32)
		if !objectOK || !applicationOK || !parentOK || !indexOK || !childCountOK || !interfacesOK || !nameOK || !roleOK || !descriptionOK || !statesOK {
			return cacheItem{}, false
		}
		item = cacheItem{
			Object: object, Application: application, Parent: parent,
			Index: index, ChildCount: childCount, Interfaces: interfaces,
			Name: name, Role: role, Description: description, States: states,
		}
	default:
		return cacheItem{}, false
	}
	if !validCacheObjectRef(item.Object) || !validCacheObjectRef(item.Application) || !validCacheParentRef(item.Parent) || item.Object.BusName != item.Application.BusName {
		return cacheItem{}, false
	}
	return item, true
}

func cacheObjectRefFromSignal(body []any) (cacheObjectRef, bool) {
	if len(body) == 0 {
		return cacheObjectRef{}, false
	}
	return cacheObjectRefFromValue(body[0])
}

func cacheObjectRefFromValue(value any) (cacheObjectRef, bool) {
	return cacheRefFromValue(value, validCacheObjectRef)
}

func cacheParentRefFromValue(value any) (cacheObjectRef, bool) {
	return cacheRefFromValue(value, validCacheParentRef)
}

func cacheRefFromValue(value any, valid func(cacheObjectRef) bool) (cacheObjectRef, bool) {
	switch ref := value.(type) {
	case dbus.Variant:
		return cacheRefFromValue(ref.Value(), valid)
	case objectRef:
		converted := cacheObjectRef(ref)
		return converted, valid(converted)
	case cacheObjectRef:
		return ref, valid(ref)
	case []any:
		if len(ref) != 2 {
			return cacheObjectRef{}, false
		}
		busName, busOK := ref[0].(string)
		objectPath, pathOK := ref[1].(dbus.ObjectPath)
		if !pathOK {
			if path, ok := ref[1].(string); ok {
				objectPath = dbus.ObjectPath(path)
				pathOK = true
			}
		}
		decoded := cacheObjectRef{BusName: busName, ObjectPath: objectPath}
		if !busOK || !pathOK || !valid(decoded) {
			return cacheObjectRef{}, false
		}
		return decoded, true
	default:
		return cacheObjectRef{}, false
	}
}

func validCacheObjectRef(ref cacheObjectRef) bool {
	return ref.BusName != "" && strings.TrimSpace(ref.BusName) == ref.BusName && !strings.ContainsAny(ref.BusName, " \t\r\n") && ref.ObjectPath.IsValid()
}

func validCacheParentRef(ref cacheObjectRef) bool {
	if ref.BusName == "" {
		return ref.ObjectPath == nullObjectPath
	}
	return validCacheObjectRef(ref)
}

func cacheParentIdentity(ref cacheObjectRef) objectIdentity {
	if ref.BusName == "" && ref.ObjectPath == nullObjectPath {
		return objectIdentity{}
	}
	return objectIdentity{busName: ref.BusName, objectPath: string(ref.ObjectPath)}
}

// deliverEvent is the single fan-out point. Holding eventsMu while sending
// keeps cancellation and close ordering race-free; bounded channels make the
// stream intentionally lossy for slow subscribers.
func (b *dbusBackend) deliverEvent(event Event) {
	if b == nil {
		return
	}
	b.eventsMu.Lock()
	defer b.eventsMu.Unlock()
	for _, subscriber := range b.subscribers {
		event.Dropped = subscriber.dropped
		select {
		case subscriber.out <- event:
			subscriber.dropped = 0
		default:
			subscriber.dropped++
		}
	}
}

func atspiSignal(name, iface, member string) bool {
	return name == iface+"."+member || name == iface+":"+member
}

func cacheSignalName(name string) bool {
	return strings.HasPrefix(name, cacheIface+".") || strings.HasPrefix(name, cacheIface+":")
}

func eventCleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), eventCleanupTimeout)
}

func (b *dbusBackend) stopEvents(access *dbus.Conn) {
	if b == nil {
		return
	}
	b.eventsMu.Lock()
	start, startCancel := b.eventStarting, b.eventStartStop
	cancel, done := b.eventCancel, b.eventDone
	if access == nil {
		access = b.eventAccess
	}
	b.eventsMu.Unlock()
	if startCancel != nil {
		startCancel()
	}
	if cancel != nil {
		cancel()
	}
	// Closing the private connection is the hard stop for a wedged D-Bus
	// reply. It also makes Close independent of remote deregistration health.
	if access != nil {
		_ = access.Close()
	}
	deadline := time.NewTimer(eventCleanupTimeout)
	defer deadline.Stop()
	if start != nil {
		select {
		case <-start.done:
		case <-deadline.C:
			return
		}
	}
	if done != nil {
		select {
		case <-done:
		case <-deadline.C:
		}
	}
}
