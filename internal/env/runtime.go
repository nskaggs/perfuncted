package env

import (
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/nskaggs/perfuncted/v2/internal/wl"
)

type hostSnapshot struct {
	display, wayland, bus, dir string
	entries                    []string
	once                       sync.Once
	sorted                     []string
}

func (h *hostSnapshot) prepare() {
	// Compare keys only. Sorting complete entries would put A- before A.
	type item struct{ key, entry string }
	items := make([]item, 0, len(h.entries))
	for _, entry := range h.entries {
		if key, _, ok := strings.Cut(entry, "="); ok {
			items = append(items, item{key, entry})
		}
	}
	slices.SortFunc(items, func(a, b item) int { return strings.Compare(a.key, b.key) })
	h.sorted = make([]string, len(items))
	for i, kv := range items {
		h.sorted[i] = kv.entry
	}
}

// Runtime is a snapshot of the environment used to route automation requests
// to a specific desktop session.
type Runtime struct {
	vars map[string]string
	host *hostSnapshot
}

// Current captures the current process environment.
func Current() Runtime {
	// os.Environ returns a private snapshot with unique keys. Avoid building
	// a map for the few routing lookups needed by most desktop commands.
	// Decode the four public session properties from the same snapshot.
	// Other backend settings are normally read only during startup.
	host := &hostSnapshot{entries: os.Environ()}
	for _, kv := range host.entries {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch key {
		case "DISPLAY":
			host.display = value
		case "WAYLAND_DISPLAY":
			host.wayland = value
		case "DBUS_SESSION_BUS_ADDRESS":
			host.bus = value
		case "XDG_RUNTIME_DIR":
			host.dir = value
		}
	}
	return Runtime{host: host}
}

// CurrentFor captures only the host variables needed by a read-only backend.
func CurrentFor(keys ...string) Runtime {
	vars := make(map[string]string, len(keys))
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			vars[key] = value
		}
	}
	return Runtime{vars: vars}
}

// FromEnviron parses env vars in KEY=VALUE form into a Runtime snapshot.
func FromEnviron(values []string) Runtime {
	vars := make(map[string]string, len(values))
	for _, kv := range values {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			vars[kv[:i]] = kv[i+1:]
		}
	}
	return Runtime{vars: vars}
}

// Get returns the value for key, or the empty string when unset.
func (r Runtime) Get(key string) string {
	if r.host == nil {
		return r.vars[key]
	}
	switch key {
	case "DISPLAY":
		return r.host.display
	case "WAYLAND_DISPLAY":
		return r.host.wayland
	case "DBUS_SESSION_BUS_ADDRESS":
		return r.host.bus
	case "XDG_RUNTIME_DIR":
		return r.host.dir
	}
	value, _ := r.Lookup(key)
	return value
}

// Lookup returns the value for key and whether it was present in the snapshot.
func (r Runtime) Lookup(key string) (string, bool) {
	if r.host == nil {
		v, ok := r.vars[key]
		return v, ok
	}
	if !strings.Contains(key, "=") {
		for _, entry := range r.host.entries {
			if len(entry) > len(key) && entry[len(key)] == '=' && entry[:len(key)] == key {
				return entry[len(key)+1:], true
			}
		}
	}
	return "", false
}

// Has reports whether key is present in the runtime snapshot.
func (r Runtime) Has(key string) bool {
	_, ok := r.Lookup(key)
	return ok
}

// With returns a copy of r with key set to value.
func (r Runtime) With(key, value string) Runtime {
	out := r.clone()
	out.vars[key] = value
	return out
}

// Without returns a copy of r with the provided keys removed.
func (r Runtime) Without(keys ...string) Runtime {
	out := r.clone()
	for _, key := range keys {
		delete(out.vars, key)
	}
	return out
}

// WithSession returns a snapshot for the managed session.
func (r Runtime) WithSession(xdgRuntimeDir, waylandDisplay, dbusAddr string) Runtime {
	out := r.clone()
	out.vars["XDG_RUNTIME_DIR"] = xdgRuntimeDir
	out.vars["WAYLAND_DISPLAY"] = waylandDisplay
	out.vars["DBUS_SESSION_BUS_ADDRESS"] = dbusAddr
	for _, key := range []string{
		"AT_SPI_BUS",
		"ATSPI_BUS_ADDRESS",
		"AT_SPI_BUS_ADDRESS",
		"GTK_MODULES",
		"GTK_A11Y",
		"GNOME_ACCESSIBILITY",
		"QT_ACCESSIBILITY",
		"QT_LINUX_ACCESSIBILITY_ALWAYS_ON",
	} {
		delete(out.vars, key)
	}
	out.vars["XDG_SESSION_TYPE"] = "wayland"
	for _, key := range []string{"DISPLAY", "WAYLAND_SOCKET", "SWAYSOCK", "HYPRLAND_INSTANCE_SIGNATURE"} {
		delete(out.vars, key)
	}
	return out
}

// WithAccessibilityBus returns a snapshot for the accessibility bus.
func (r Runtime) WithAccessibilityBus(addr string) Runtime {
	out := r.clone()
	delete(out.vars, "AT_SPI_BUS")
	delete(out.vars, "AT_SPI_BUS_ADDRESS")
	if strings.TrimSpace(addr) == "" {
		delete(out.vars, "ATSPI_BUS_ADDRESS")
	} else {
		out.vars["ATSPI_BUS_ADDRESS"] = strings.TrimSpace(addr)
	}
	return out
}

// ExecEnv returns an independent environment for a child process. Keep
// the captured host order when the launcher does not need sorted keys.
func (r Runtime) ExecEnv() []string {
	if r.host != nil {
		return slices.Clone(r.host.entries)
	}
	return r.EnvList()
}

// EnvList returns the runtime as a deterministic env slice suitable for
// exec.Cmd.Env.
func (r Runtime) EnvList() []string {
	if r.host != nil {
		r.host.once.Do(r.host.prepare)
		return slices.Clone(r.host.sorted)
	}
	return r.appendVars(make([]string, 0, len(r.vars)))
}

// RoutedEnv preserves the caller's non-routing variables in key order,
// followed by the session's routing variables in the supplied order.
// A key absent from the session must also be absent from the child.
func (r Runtime) RoutedEnv(base, routing []string) []string {
	child := FromEnviron(base)
	for _, key := range routing {
		delete(child.vars, key)
	}
	out := child.appendVars(make([]string, 0, len(child.vars)+len(routing)))
	for _, key := range routing {
		if val, ok := r.Lookup(key); ok {
			out = append(out, key+"="+val)
		}
	}
	return out
}

func (r Runtime) appendVars(out []string) []string {
	keys := make([]string, 0, len(r.vars))
	for key := range r.vars {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		out = append(out, key+"="+r.vars[key])
	}
	return out
}

// Display returns the DISPLAY value from the runtime snapshot.
func (r Runtime) Display() string {
	return r.Get("DISPLAY")
}

// SocketPath resolves the Wayland socket path for the runtime snapshot, or
// returns the empty string when the socket cannot be resolved.
func (r Runtime) SocketPath() string {
	return wl.ResolveSocketPath(r.Get("WAYLAND_DISPLAY"), r.Get("XDG_RUNTIME_DIR"))
}

func (r Runtime) clone() Runtime {
	if r.host != nil {
		return FromEnviron(r.host.entries)
	}
	out := Runtime{vars: make(map[string]string, len(r.vars))}
	for key, value := range r.vars {
		out.vars[key] = value
	}
	return out
}
