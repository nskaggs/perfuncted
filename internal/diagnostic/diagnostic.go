// Package diagnostic contains shared, privacy-aware diagnostic report helpers.
package diagnostic

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/input"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/probe"
	"github.com/nskaggs/perfuncted/v2/output"
	"github.com/nskaggs/perfuncted/v2/screen"
	"github.com/nskaggs/perfuncted/v2/window"
)

// Probes reports the availability of every diagnostic surface using the same
// runtime snapshot and redacts sensitive values from probe reasons.
func Probes(rt env.Runtime) map[string][]probe.Result {
	return ProbesContext(context.Background(), rt)
}

// ProbesContext returns the redacted surfaces that completed before ctx ended.
func ProbesContext(ctx context.Context, rt env.Runtime) map[string][]probe.Result {
	surfaces := []struct {
		name string
		run  func(context.Context, env.Runtime) []probe.Result
	}{
		{"screen", screen.ProbeRuntimeContext},
		{"input", input.ProbeRuntimeContext},
		{"window", window.ProbeRuntimeContext},
		{"output", output.ProbeRuntimeContext},
	}
	results := make(map[string][]probe.Result, len(surfaces))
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
	return results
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
	}
	return redacted
}

// RoutingRedactor hides configured socket paths and resolved D-Bus endpoints
// in human-readable diagnostic text.
func RoutingRedactor(environment []string) func(string) string {
	values := EnvironmentMap(environment)
	address := values["DBUS_SESSION_BUS_ADDRESS"]
	privateValues := append([]string{address, values["XDG_RUNTIME_DIR"]}, unixBusEndpoints(address)...)
	for _, key := range []string{"WAYLAND_DISPLAY", "SWAYSOCK"} {
		if path := values[key]; filepath.IsAbs(path) {
			privateValues = append(privateValues, path)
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

// Environment returns the allowlisted environment metadata suitable for a
// diagnostic report. Routing values are represented only by their presence.
func Environment(environment []string) map[string]string {
	all := EnvironmentMap(environment)
	values := make(map[string]string, 6)
	for _, key := range []string{"DISPLAY", "WAYLAND_DISPLAY", "XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE"} {
		if value := all[key]; value != "" {
			values[key] = value
		}
	}
	if filepath.IsAbs(values["WAYLAND_DISPLAY"]) {
		values["WAYLAND_DISPLAY"] = "<set>"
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
