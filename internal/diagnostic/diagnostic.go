// Package diagnostic contains shared, privacy-aware diagnostic report helpers.
package diagnostic

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/compositor"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/internal/wl"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

// ProbeDesktop identifies the compositor and reports the redacted surfaces
// that completed before ctx ended. Keep the initial registry connection while
// probing so every surface can reuse it.
func ProbeDesktop(ctx context.Context, rt env.Runtime) (compositor.Session, map[string][]probe.Result, error) {
	kind, registry, err := compositor.InspectRuntimeContext(ctx, rt)
	if registry != nil {
		defer registry.Close()
	}
	results := make(map[string][]probe.Result, 4)
	if err != nil {
		return kind, results, err
	}
	screenProbe, windowProbe := screen.ProbeRuntimeContext, window.ProbeRuntimeContext
	if display := kind.DirectX11Display(rt); display != "" {
		// These probes run serially and require the same authenticated root check.
		var shared []probe.Result
		windowProbe = func(ctx context.Context, _ env.Runtime) []probe.Result {
			if shared == nil {
				shared = []probe.Result{x11.ProbeDisplay(ctx, display)}
			}
			return shared
		}
		if rt.Get("PF_SCREEN_BACKEND") == "" {
			screenProbe = windowProbe
		}
	}
	surfaces := []struct {
		name string
		run  func(context.Context, env.Runtime) []probe.Result
	}{
		{"screen", screenProbe},
		{"input", input.ProbeRuntimeContext},
		{"window", windowProbe},
		{"output", output.ProbeRuntimeContext},
	}
	environment := rt.EnvList()
	for _, surface := range surfaces {
		if ctx.Err() != nil {
			break
		}
		found := surface.run(ctx, rt)
		if ctx.Err() != nil {
			break
		}
		results[surface.name] = RedactProbeResults(found, environment)
	}
	return kind, results, ctx.Err()
}

// RedactProbeResults returns a copy of results with routing values removed
// from human-readable reasons.
func RedactProbeResults(results []probe.Result, environment []string) []probe.Result {
	if len(results) == 0 {
		return nil
	}
	redacted := append([]probe.Result(nil), results...)
	redact := RoutingRedactor(environment)
	for i := range redacted {
		redacted[i].Reason = redact(redacted[i].Reason)
		redacted[i].Limitation = redact(redacted[i].Limitation)
	}
	return redacted
}

// RoutingRedactor hides configured socket paths and resolved D-Bus endpoints
// in human-readable diagnostic text.
func RoutingRedactor(environment []string) func(string) string {
	values := EnvironmentMap(environment)
	address := values["DBUS_SESSION_BUS_ADDRESS"]
	privateValues := append([]string{address, values["XDG_RUNTIME_DIR"]}, unixBusEndpoints(address)...)
	privateValues = append(privateValues, x11RoutingValues(values["DISPLAY"])...)
	socket := wl.ResolveSocketPath(values["WAYLAND_DISPLAY"], values["XDG_RUNTIME_DIR"])
	for _, path := range []string{socket, values["SWAYSOCK"]} {
		if filepath.IsAbs(path) {
			privateValues = append(privateValues, path)
		}
	}
	// Errors formatted with %q can escape part of a private path.
	for _, value := range privateValues {
		quoted := strconv.Quote(value)
		if escaped := quoted[1 : len(quoted)-1]; escaped != value {
			privateValues = append(privateValues, escaped)
		}
	}
	// Match the complete address or endpoint before a shorter runtime path.
	slices.SortFunc(privateValues, func(a, b string) int { return len(b) - len(a) })
	var replacements []string
	for _, value := range privateValues {
		if value != "" {
			replacements = append(replacements, value, "<set>")
		}
	}
	replacer := strings.NewReplacer(replacements...)
	return replacer.Replace
}

func localX11Display(display string) bool {
	route, number, ok := strings.Cut(display, ":")
	if !ok || (route != "" && route != "unix" && route != "unix/") {
		return false
	}
	index, screen, hasScreen := strings.Cut(number, ".")
	if _, err := strconv.ParseUint(index, 10, 32); err != nil {
		return false
	}
	if hasScreen {
		_, err := strconv.ParseUint(screen, 10, 32)
		return err == nil
	}
	return true
}

func x11RoutingValues(display string) []string {
	if display == "" || localX11Display(display) {
		return nil
	}
	values := []string{display}
	colon := strings.LastIndexByte(display, ':')
	if colon < 0 {
		return values
	}
	route := display[:colon]
	if filepath.IsAbs(route) {
		if route != "/" {
			values = append(values, route)
		}
		return values
	}
	host := route[strings.LastIndexByte(route, '/')+1:]
	if host == "" {
		return values
	}
	values = append(values, "lookup "+host)
	number, _, _ := strings.Cut(display[colon+1:], ".")
	if index, err := strconv.ParseUint(number, 10, 16); err == nil {
		values = append(values, host+":"+strconv.FormatUint(6000+index, 10))
	}
	return values
}

// Unix dial errors contain the decoded endpoint without its D-Bus address syntax.
func unixBusEndpoints(address string) []string {
	var endpoints []string
	for candidate := range strings.SplitSeq(address, ";") {
		fields, ok := strings.CutPrefix(candidate, "unix:")
		if !ok {
			continue
		}
		for field := range strings.SplitSeq(fields, ",") {
			key, encoded, _ := strings.Cut(field, "=")
			if key != "path" && key != "abstract" {
				continue
			}
			decoded, err := dbus.UnescapeBusAddressValue(encoded)
			if err != nil || decoded == "" {
				continue
			}
			if key == "abstract" {
				decoded = "@" + decoded
			}
			endpoints = append(endpoints, decoded)
		}
	}
	return endpoints
}

// WaylandDisplay preserves short display names and hides socket paths.
func WaylandDisplay(display string) string {
	if strings.ContainsRune(display, filepath.Separator) {
		return "<set>"
	}
	return display
}

// Environment returns the allowlisted environment metadata suitable for a
// diagnostic report. Routing values are represented only by their presence.
func Environment(environment []string) map[string]string {
	all := EnvironmentMap(environment)
	values := make(map[string]string, 6)
	for _, key := range []string{"DISPLAY", "XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE"} {
		if value := all[key]; value != "" {
			values[key] = value
		}
	}
	if display := WaylandDisplay(all["WAYLAND_DISPLAY"]); display != "" {
		values["WAYLAND_DISPLAY"] = display
	}
	if display := values["DISPLAY"]; display != "" && !localX11Display(display) {
		values["DISPLAY"] = "<set>"
	}
	for _, key := range []string{"DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR"} {
		if all[key] != "" {
			values[key] = "<set>"
		}
	}
	return values
}

// EnvironmentMap parses KEY=VALUE entries into a map.
func EnvironmentMap(environment []string) map[string]string {
	values := make(map[string]string, len(environment))
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			values[key] = value
		}
	}
	return values
}
