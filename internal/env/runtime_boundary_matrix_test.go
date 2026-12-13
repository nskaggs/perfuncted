package env

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRuntimeSnapshotsDoNotLeakHostOrMutateOriginals(t *testing.T) {
	original := FromEnviron([]string{
		"DISPLAY=:19", "WAYLAND_DISPLAY=wayland-host", "WAYLAND_SOCKET=71", "XDG_RUNTIME_DIR=/run/user/19",
		"AT_SPI_BUS=host-accessibility", "ATSPI_BUS_ADDRESS=host-a11y",
		"AT_SPI_BUS_ADDRESS=host-legacy-a11y", "HYPRLAND_INSTANCE_SIGNATURE=host-signature",
		"SWAYSOCK=host-sway", "KEY=first=second", "INVALID", "=empty-key", "KEY=overridden=third",
	})
	if value, ok := original.Lookup("KEY"); !ok || value != "overridden=third" {
		t.Fatalf("duplicate key or embedded '=' parsed incorrectly: %q %t", value, ok)
	}
	if original.Has("INVALID") {
		t.Fatal("non-environment value unexpectedly included")
	}
	if value, ok := original.Lookup(""); !ok || value != "empty-key" {
		t.Fatalf("empty key was not parsed verbatim %q %v", value, ok)
	}
	moved := original.WithSession("/run/user/42", "wayland-42", "unix:path=/run/user/42/bus")
	if moved.Has("DISPLAY") || moved.Has("WAYLAND_SOCKET") || moved.Has("SWAYSOCK") || moved.Has("HYPRLAND_INSTANCE_SIGNATURE") || moved.Has("ATSPI_BUS_ADDRESS") {
		t.Fatalf("managed session leaked host desktop routing: %v", moved.EnvList())
	}
	if got := moved.Get("WAYLAND_DISPLAY"); got != "wayland-42" {
		t.Fatalf("managed session display = %q", got)
	}
	if original.Get("DISPLAY") != ":19" || original.Get("WAYLAND_SOCKET") != "71" {
		t.Fatal("source changed after managed-session clone")
	}
	isolated := moved.With("KEY", "child").Without("DBUS_SESSION_BUS_ADDRESS", "KEY")
	if isolated.Has("DBUS_SESSION_BUS_ADDRESS") || isolated.Has("KEY") {
		t.Fatalf("Without did not remove keys: %v", isolated.EnvList())
	}
	if moved.Get("KEY") != "overridden=third" || moved.Get("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Fatalf("With/Without mutated source runtime: %v", moved.EnvList())
	}
	if got := original.WithAccessibilityBus("   ").Get("ATSPI_BUS_ADDRESS"); got != "" {
		t.Fatalf("empty bus did not clear host address: %q", got)
	}
	if got := original.WithAccessibilityBus(" unix:path=/secure ").Get("ATSPI_BUS_ADDRESS"); got != "unix:path=/secure" {
		t.Fatalf("bus address not normalized: %q", got)
	}
}

func TestRuntimeEnvListIsDeterministicAndNeverInheritsParent(t *testing.T) {
	var empty Runtime
	if got := empty.EnvList(); got == nil || len(got) != 0 {
		t.Fatalf("empty runtime inherited process env: %#v", got)
	}
	if got := empty.Get("HOME"); got != "" {
		t.Fatalf("zero runtime leaked HOME: %q", got)
	}
	if got := empty.Display(); got != "" {
		t.Fatalf("zero runtime leaked display: %q", got)
	}
	src := FromEnviron([]string{"Z=3", "A=one=two", "M=5"})
	want := []string{"A=one=two", "M=5", "Z=3"}
	if got := src.EnvList(); !reflect.DeepEqual(got, want) {
		t.Fatalf("non-deterministic env ordering: %v want %v", got, want)
	}
	out := src.EnvList()
	out[0] = "EVIL=1"
	if got := src.EnvList(); !reflect.DeepEqual(got, want) {
		t.Fatalf("caller mutated source snapshot: %v", got)
	}
}

func TestRuntimeSocketPathResolvesAbsoluteAndRelativeWithoutFallback(t *testing.T) {
	dir := t.TempDir()
	expected := filepath.Join(dir, "wayland-synthetic")
	relative := FromEnviron([]string{"XDG_RUNTIME_DIR=" + dir, "WAYLAND_DISPLAY=wayland-synthetic"})
	if got := relative.SocketPath(); got != expected {
		t.Fatalf("relative socket resolved to %q instead of %q", got, expected)
	}
	absolute := relative.With("WAYLAND_DISPLAY", expected)
	if got := absolute.SocketPath(); got != expected {
		t.Fatalf("absolute socket resolved to %q", got)
	}
	if got := relative.Without("WAYLAND_DISPLAY").SocketPath(); got != "" {
		t.Fatalf("missing socket accepted: %q", got)
	}
	if got := FromEnviron([]string{"WAYLAND_DISPLAY=wayland-synthetic"}).SocketPath(); got != "" {
		t.Fatalf("relative socket without runtime directory accepted: %q", got)
	}
}

func TestRuntimeCurrentAndManagedEnvironOnlyExposeExpectedSession(t *testing.T) {
	t.Setenv("PF_ENV_RUNTIME_MARKER", "visible")
	current := Current()
	if current.Get("PF_ENV_RUNTIME_MARKER") != "visible" {
		t.Fatal("Current failed to capture environment")
	}
	os.Setenv("PF_ENV_RUNTIME_MARKER", "mutated")
	t.Cleanup(func() { _ = os.Setenv("PF_ENV_RUNTIME_MARKER", "visible") })
	if current.Get("PF_ENV_RUNTIME_MARKER") != "visible" {
		t.Fatal("Current snapshot changed after host mutation")
	}
	envList := Environ("/run/user/77", "wayland-77", "unix:path=/run/user/77/bus")
	envEntries := strings.Join(envList, "\n")
	for _, want := range []string{"XDG_RUNTIME_DIR=/run/user/77", "WAYLAND_DISPLAY=wayland-77", "DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/77/bus", "XDG_SESSION_TYPE=wayland"} {
		if !strings.Contains(envEntries, want) {
			t.Fatalf("managed environment missing %q: %s", want, envEntries)
		}
	}
}

func TestHostSnapshotKeepsRoutingAndOrderedChildEnvironment(t *testing.T) {
	for k, v := range map[string]string{
		"DISPLAY":                  ":24",
		"WAYLAND_DISPLAY":          "wayland-2",
		"WAYLAND_SOCKET":           "21",
		"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/session-test",
		"XDG_RUNTIME_DIR":          "/run/session-test",
		"PF_SNAPSHOT":              "one=two",
		"PF_SNAPSHOT0":             "other",
		"PF_SNAPSHOT-":             "",
	} {
		t.Setenv(k, v)
	}
	t.Setenv("DISPLAY_OVERRIDE", ":99")
	t.Setenv("WAYLAND_DISPLAY_EXTRA", "other")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS_SUFFIX", "other")
	t.Setenv("XDG_RUNTIME_DIRECTORY", "other")
	current := Current()
	want := FromEnviron(os.Environ())
	for _, key := range []string{"DISPLAY", "WAYLAND_DISPLAY", "WAYLAND_SOCKET", "DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR", "PF_SNAPSHOT"} {
		t.Setenv(key, "changed")
		if current.Get(key) != want.Get(key) {
			t.Fatalf("%s changed after capture", key)
		}
	}
	if !current.Has("PF_SNAPSHOT-") || current.Has("PF_SNAPSHOT=one") {
		t.Fatal("empty value or embedded equals misinterpreted")
	}
	child := current.With("PF_SNAPSHOT", "child").Without("PF_SNAPSHOT0")
	if child.Get("PF_SNAPSHOT") != "child" || child.Has("PF_SNAPSHOT0") {
		t.Fatal("child overlay failed")
	}
	out := current.EnvList()
	if !reflect.DeepEqual(out, want.EnvList()) {
		t.Fatal("host export differs from the sorted capture")
	}
	out[0] = "changed"
	if !reflect.DeepEqual(current.EnvList(), want.EnvList()) {
		t.Fatal("export altered the snapshot")
	}
}

func TestRoutedEnvOverridesOnlyAuthoritativeKeys(t *testing.T) {
	base := []string{"X=first", "MALFORMED", "DISPLAY=:7", "STALE=1", "A=", "X=last=2", "BUS=wrong"}
	saved := append([]string(nil), base...)
	captured := FromEnviron([]string{"BUS=", "DISPLAY=:3", "KEEP=private"})
	keys := []string{"DISPLAY", "STALE", "BUS"}
	got := captured.RoutedEnv(base, keys)
	want := []string{"A=", "X=last=2", "DISPLAY=:3", "BUS="}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(base, saved) {
		t.Fatalf("routed environment = %q, base = %q", got, base)
	}
	if empty := (Runtime{}).RoutedEnv([]string{}, keys); empty == nil || len(empty) != 0 {
		t.Fatal("empty environment must not inherit parent variables")
	}
}

func TestExecEnvIsAnIndependentSnapshot(t *testing.T) {
	if (Runtime{}).ExecEnv() == nil {
		t.Fatal("an empty child environment would inherit the host")
	}
	want := []string{"Z=", "A=one=two"}
	host := Runtime{host: &hostSnapshot{entries: []string{"Z=", "A=one=two"}}}
	child := host.ExecEnv()
	if !reflect.DeepEqual(child, want) {
		t.Fatalf("child environment changed captured entries: %v", child)
	}
	child[0] = "Z=changed"
	if !reflect.DeepEqual(host.ExecEnv(), want) {
		t.Fatal("child modified the host snapshot")
	}
	routed := host.Without("Z")
	if got := routed.ExecEnv(); !reflect.DeepEqual(got, want[1:]) {
		t.Fatalf("child inherited a removed key: %v", got)
	}
}

func TestExecEnvWithDefaultPreservesSnapshot(t *testing.T) {
	entries := []string{"Z=", "A=one=two"}
	for _, rt := range []Runtime{{host: &hostSnapshot{entries: entries}}, FromEnviron(entries)} {
		original := rt.ExecEnv()
		for _, key := range []string{"Z", "A"} {
			if got := rt.ExecEnvWithDefault(key, "other"); !reflect.DeepEqual(got, original) {
				t.Fatalf("default replaced %q in %v", key, got)
			}
		}
		child := rt.ExecEnvWithDefault("B", "three")
		want := append([]string(nil), original...)
		want = append(want, "B=three")
		if !reflect.DeepEqual(child, want) {
			t.Fatalf("child got %v, want %v", child, want)
		}
		child[0] = "Z=changed"
		if !reflect.DeepEqual(rt.ExecEnv(), original) {
			t.Fatal("child changed snapshot")
		}
	}
}

func TestCurrentDisplayKeepsOnlyCapturedRouting(t *testing.T) {
	t.Setenv("DISPLAY", ":9")
	t.Setenv("WAYLAND_DISPLAY", "wayland-7")
	t.Setenv("WAYLAND_SOCKET", "")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/19")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "other")
	rt := CurrentDisplay()
	t.Setenv("WAYLAND_SOCKET", "33")
	want := []string{"DISPLAY=:9", "WAYLAND_DISPLAY=wayland-7", "WAYLAND_SOCKET=", "XDG_RUNTIME_DIR=/run/user/19"}
	if v, ok := rt.Lookup("WAYLAND_SOCKET"); !ok || v != "" || rt.Has("DBUS_SESSION_BUS_ADDRESS") {
		t.Fatal("display snapshot lost its scope or an explicitly empty value")
	}
	child := rt.ExecEnvWithDefault("WAYLAND_SOCKET", "12")
	if !reflect.DeepEqual(child, want) {
		t.Fatalf("child environment = %v, want %v", child, want)
	}
	child[0] = "DISPLAY=:99"
	if rt.Without("WAYLAND_SOCKET").Has("WAYLAND_SOCKET") || !reflect.DeepEqual(rt.EnvList(), want) {
		t.Fatal("child or derived environment mutated the snapshot")
	}
}
