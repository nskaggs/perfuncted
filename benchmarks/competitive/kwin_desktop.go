//go:build ignore

// Benchmarks desktop inventory against the same private KWin D-Bus snapshot.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nskaggs/perfuncted/v2/window"
	"golang.org/x/sys/unix"
)

var getDesktops = []string{"busctl", "--user", "--json=short", "call", "org.kde.KWin",
	"/VirtualDesktopManager", "org.freedesktop.DBus.Properties", "GetAll", "s", "org.kde.KWin.VirtualDesktopManager"}

func setDesktop(id string) []string {
	return []string{"busctl", "--user", "set-property", "org.kde.KWin", "/VirtualDesktopManager",
		"org.kde.KWin.VirtualDesktopManager", "current", "s", id}
}

func trialOrder() *rand.Rand {
	seed := int64(42)
	if value := os.Getenv("PF_BENCH_ORDER_SEED"); value != "" {
		var err error
		seed, err = strconv.ParseInt(value, 10, 64)
		if err != nil {
			log.Fatalf("invalid trial order seed: %v", err)
		}
	}
	return rand.New(rand.NewSource(seed))
}

func run(argv []string) ([]byte, error) {
	output, _, err := runMeasured(argv)
	return output, err
}

type commandUsage struct {
	CPUMS               float64 `json:"cpu_ms"`
	UserCPUMS           float64 `json:"user_cpu_ms"`
	SystemCPUMS         float64 `json:"system_cpu_ms"`
	PeakRSSKiB          int64   `json:"peak_rss_kib"`
	MajorFaults         int64   `json:"major_faults"`
	InvoluntarySwitches int64   `json:"involuntary_switches"`
}

func runMeasured(argv []string) ([]byte, commandUsage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	var usage commandUsage
	if state := cmd.ProcessState; state != nil {
		usage.UserCPUMS = float64(state.UserTime()) / float64(time.Millisecond)
		usage.SystemCPUMS = float64(state.SystemTime()) / float64(time.Millisecond)
		usage.CPUMS = usage.UserCPUMS + usage.SystemCPUMS
		if raw, ok := state.SysUsage().(*syscall.Rusage); ok {
			usage.PeakRSSKiB = int64(raw.Maxrss)
			usage.MajorFaults = int64(raw.Majflt)
			usage.InvoluntarySwitches = int64(raw.Nivcsw)
		}
	}
	if err != nil {
		return nil, usage, fmt.Errorf("%s: %w (%s)", argv[0], err, stderr.String())
	}
	return output, usage, nil
}

func peerSnapshot(output []byte) ([]window.DesktopInfo, error) {
	var reply struct {
		Data []map[string]struct{ Data json.RawMessage }
	}
	if err := json.Unmarshal(output, &reply); err != nil || len(reply.Data) != 1 {
		return nil, fmt.Errorf("invalid GetAll response: %v", err)
	}
	var active string
	if err := json.Unmarshal(reply.Data[0]["current"].Data, &active); err != nil || active == "" {
		return nil, fmt.Errorf("invalid GetAll current desktop: %v", err)
	}
	var rows [][]json.RawMessage
	if err := json.Unmarshal(reply.Data[0]["desktops"].Data, &rows); err != nil || len(rows) != 3 {
		return nil, fmt.Errorf("expected three fixture desktops: %v", err)
	}
	desktops := make([]window.DesktopInfo, 0, len(rows))
	for i, row := range rows {
		var desktop window.DesktopInfo
		if len(row) != 3 || json.Unmarshal(row[0], &desktop.Position) != nil ||
			json.Unmarshal(row[1], &desktop.ID) != nil || json.Unmarshal(row[2], &desktop.Name) != nil ||
			desktop.Position != i || desktop.ID == "" {
			return nil, fmt.Errorf("invalid desktop row %d", i)
		}
		desktop.Position++
		desktop.Current = desktop.ID == active
		desktops = append(desktops, desktop)
	}
	return desktops, nil
}

func main() {
	switching := len(os.Args) == 6 && os.Args[5] == "switch"
	activeWindow := len(os.Args) == 6 && slices.Contains([]string{"active-window", "active-title", "window-geometry", "window-bounds", "window-list", "window-focus", "window-close", "window-close-dispatch"}, os.Args[5])
	if len(os.Args) != 5 && !switching && !activeWindow {
		log.Fatal("usage: kwin-desktop CANDIDATE REFERENCE REPS OUT [switch|active-window|active-title|window-geometry|window-bounds|window-list|window-focus|window-close|window-close-dispatch]")
	}
	reps, err := strconv.Atoi(os.Args[3])
	if err != nil || reps < 1 {
		log.Fatal("expected a positive repetition count")
	}
	if activeWindow {
		benchmarkWindow(os.Args[1], os.Args[2], os.Args[4], reps, os.Args[5])
		return
	}
	workload := "inventory"
	if switching {
		workload = "switch"
	}
	file, err := os.Create(filepath.Join(os.Args[4], "desktop-"+workload+"-attempts.jsonl"))
	if err != nil {
		log.Fatal(err)
	}
	defer file.Close()
	encode := json.NewEncoder(file)
	tools := []struct {
		name     string
		argv     []string
		decode   func([]byte) ([]window.DesktopInfo, error)
		samples  []float64
		verified []float64
		errors   int
	}{
		{name: "pf", argv: []string{os.Args[1], "desktop", "list", "--output", "json"}, decode: cliSnapshot},
		{name: "reference", argv: []string{os.Args[2], "desktop", "list", "--output", "json"}, decode: cliSnapshot},
		{name: "busctl", argv: getDesktops, decode: peerSnapshot},
	}
	if os.Args[2] == "-" || os.Getenv("PF_KWIN_BENCH_SINGLE_BUILD") == "true" {
		tools = slices.Delete(tools, 1, 2)
	}
	output, err := run(getDesktops)
	if err != nil {
		log.Fatal(err)
	}
	fixture, err := peerSnapshot(output)
	if err != nil {
		log.Fatal(err)
	}
	if switching {
		for _, tool := range tools {
			if tool.name == "busctl" {
				continue
			}
			_, err := run([]string{tool.argv[0], "desktop", "switch", "missing-benchmark-desktop"})
			if err == nil || !strings.Contains(err.Error(), "virtual desktop not found") {
				log.Fatalf("%s failed to reject a missing desktop: %v", tool.name, err)
			}
			output, err = run(getDesktops)
			if err != nil {
				log.Fatal(err)
			}
			state, err := peerSnapshot(output)
			if err != nil || !slices.Equal(state, fixture) {
				log.Fatalf("%s changed the desktop while rejecting a missing ID: %v", tool.name, err)
			}
		}
	}
	rng := trialOrder()
	order := benchmarkToolOrder(len(tools))
	for repetition := 0; repetition <= reps; repetition++ {
		active := fixture[repetition%len(fixture)].ID
		if !switching {
			if _, err := run(setDesktop(active)); err != nil {
				log.Fatal(err)
			}
		}
		for i := range fixture {
			fixture[i].Current = fixture[i].ID == active
		}
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		for _, index := range order {
			tool := &tools[index]
			argv := tool.argv
			if switching {
				previous := fixture[(repetition+1)%len(fixture)].ID
				if _, err := run(setDesktop(previous)); err != nil {
					log.Fatal(err)
				}
				reset, err := run(getDesktops)
				if err != nil {
					log.Fatal(err)
				}
				state, err := peerSnapshot(reset)
				if err != nil || !slices.ContainsFunc(state, func(d window.DesktopInfo) bool {
					return d.ID == previous && d.Current
				}) {
					log.Fatalf("desktop fixture did not switch to %s: %v", previous, err)
				}
				if tool.name == "busctl" {
					argv = setDesktop(active)
				} else {
					argv = []string{argv[0], "desktop", "switch", active}
				}
			}
			beforePressure := captureHostPressure()
			start := time.Now()
			output, usage, err := runMeasured(argv)
			elapsed := float64(time.Since(start)) / float64(time.Millisecond)
			decode := tool.decode
			if err == nil && switching {
				if tool.name != "busctl" && string(output) != "switched to desktop "+active+"\n" {
					err = fmt.Errorf("incorrect switch receipt: %q", output)
				} else {
					output, err = run(getDesktops)
					decode = peerSnapshot
				}
			}
			if err == nil {
				var seen []window.DesktopInfo
				seen, err = decode(output)
				if err == nil && !slices.Equal(seen, fixture) {
					err = fmt.Errorf("desktop state differs: got %+v, want %+v", seen, fixture)
				}
			}
			attempt := struct {
				commandUsage
				HostBefore map[string]hostPressureReading `json:"host_before,omitempty"`
				HostAfter  map[string]hostPressureReading `json:"host_after,omitempty"`
				Tool       string                         `json:"tool"`
				Iteration  int                            `json:"iteration"`
				Warmup     bool                           `json:"warmup"`
				MS         float64                        `json:"command_ms"`
				Verified   float64                        `json:"verified_ms,omitempty"`
				Error      string                         `json:"error,omitempty"`
			}{commandUsage: usage, Tool: tool.name, Iteration: repetition, Warmup: repetition == 0, MS: elapsed}
			if err == nil {
				attempt.Verified = float64(time.Since(start)) / float64(time.Millisecond)
			}
			attempt.HostBefore, attempt.HostAfter = beforePressure, captureHostPressure()
			switch {
			case err != nil:
				attempt.Error = err.Error()
				tool.errors++
			case repetition != 0:
				tool.samples = append(tool.samples, elapsed)
				tool.verified = append(tool.verified, attempt.Verified)
			}
			if err := encode.Encode(attempt); err != nil {
				log.Fatal(err)
			}
		}
	}
	fmt.Print("KWin desktop ", workload)
	for _, tool := range tools {
		slices.Sort(tool.samples)
		samples, n := tool.samples, len(tool.samples)
		if n == 0 {
			fmt.Printf(" | %s unavailable, %d errors", tool.name, tool.errors)
			continue
		}
		median := (samples[(n-1)/2] + samples[n/2]) / 2
		fmt.Printf(" | %s %.3f/%.3f ms median/p95, %d verified, %d errors",
			tool.name, median, samples[(95*n+99)/100-1], n, tool.errors)
		if switching {
			slices.Sort(tool.verified)
			fmt.Printf(", %.3f ms verified median", (tool.verified[(n-1)/2]+tool.verified[n/2])/2)
		}
	}
	fmt.Printf(" | evidence %s\n", os.Args[4])
	for _, tool := range tools {
		if tool.errors != 0 {
			log.Fatalf("%s: %d trials failed verification", tool.name, tool.errors)
		}
	}
}

func benchmarkWindow(candidate, reference, out string, reps int, workload string) {
	if workload == "window-close" || workload == "window-close-dispatch" {
		benchmarkWindowClose(candidate, reference, out, reps, workload)
		return
	}
	fixture, err := os.ReadFile(filepath.Join(out, "expected-window.json"))
	if err != nil {
		log.Fatal(err)
	}
	var expected window.Info
	if err := json.Unmarshal(fixture, &expected); err != nil || !expected.Active || expected.NativeID == "" {
		log.Fatalf("invalid expected active window: %v", err)
	}
	if workload == "window-focus" {
		benchmarkWindowFocus(candidate, reference, out, reps, expected.NativeID)
		return
	}
	command := []string{"window", "active-info"}
	peerName := "busctl"
	var peerCommand []string
	var verifyPeer func([]byte) error
	verify := func(output []byte) error {
		var actual window.Info
		if err := json.Unmarshal(output, &actual); err != nil {
			return err
		}
		if actual != expected {
			return fmt.Errorf("active window differs: %+v", actual)
		}
		return nil
	}
	if peer := os.Getenv("PF_KWIN_BENCH_KDOTOOL"); peer != "" && workload == "active-window" {
		script := os.Getenv("PF_KWIN_BENCH_INVENTORY_SCRIPT")
		if !filepath.IsAbs(peer) || !filepath.IsAbs(script) {
			log.Fatal("set absolute paths for PF_KWIN_BENCH_KDOTOOL and PF_KWIN_BENCH_INVENTORY_SCRIPT")
		}
		inventoryScript, err := os.ReadFile(script)
		if err != nil {
			log.Fatal(err)
		}
		activeScript := filepath.Join(out, "kwin-active-window.js")
		if err := os.WriteFile(activeScript, append([]byte("const pfActiveOnly = true;\n"), inventoryScript...), 0600); err != nil {
			log.Fatal(err)
		}
		peerName = "kdotool"
		peerCommand = []string{peer, "kwinscript", "--file", activeScript}
		verifyPeer = verify
	}
	if workload == "active-title" {
		peer := os.Getenv("PF_KWIN_BENCH_KDOTOOL")
		if !filepath.IsAbs(peer) {
			log.Fatal("set PF_KWIN_BENCH_KDOTOOL to the absolute path of a pinned kdotool executable")
		}
		command = []string{"window", "active"}
		peerName = "kdotool"
		peerCommand = []string{peer, "getactivewindow", "getwindowname"}
		verify = func(output []byte) error {
			if string(output) != expected.Title+"\n" {
				return fmt.Errorf("active title differs: got %q, want %q", output, expected.Title)
			}
			return nil
		}
		verifyPeer = verify
	}
	if workload == "window-list" {
		fixture, err := os.ReadFile(filepath.Join(out, "expected-windows.json"))
		if err != nil {
			log.Fatal(err)
		}
		var windows []window.Info
		if err := json.Unmarshal(fixture, &windows); err != nil || len(windows) == 0 {
			log.Fatalf("invalid expected window inventory: %v", err)
		}
		byID := func(a, b window.Info) int { return strings.Compare(a.NativeID, b.NativeID) }
		slices.SortFunc(windows, byID)
		command = []string{"window", "list", "--output", "json"}
		verify = func(output []byte) error {
			var actual []window.Info
			if err := json.Unmarshal(output, &actual); err != nil {
				return err
			}
			slices.SortFunc(actual, byID)
			if !slices.Equal(actual, windows) {
				return fmt.Errorf("window inventory differs (got %d entries, want %d)", len(actual), len(windows))
			}
			return nil
		}
		if peer := os.Getenv("PF_KWIN_BENCH_KDOTOOL"); peer != "" {
			script := os.Getenv("PF_KWIN_BENCH_INVENTORY_SCRIPT")
			if !filepath.IsAbs(peer) || !filepath.IsAbs(script) {
				log.Fatal("set absolute paths for PF_KWIN_BENCH_KDOTOOL and PF_KWIN_BENCH_INVENTORY_SCRIPT")
			}
			peerName = "kdotool"
			peerCommand = []string{peer, "kwinscript", "--file", script}
			verifyPeer = verify
		}
	}
	if workload == "window-geometry" || workload == "window-bounds" {
		command = []string{"window", "get-geometry", "--id", expected.NativeID, "--output", "json"}
		for _, binary := range []string{candidate, reference} {
			_, err := run([]string{binary, "window", "get-geometry", "--id", "{00000000-0000-4000-8000-000000000001}"})
			if err == nil || !strings.Contains(err.Error(), window.ErrWindowNotFound.Error()) {
				log.Fatalf("%s failed to reject a missing window: %v", binary, err)
			}
		}
		type geometry struct{ X, Y, W, H int }
		expectedGeometry := geometry{X: expected.X, Y: expected.Y, W: expected.W, H: expected.H}
		verify = func(output []byte) error {
			var actual struct {
				Title    string
				Geometry geometry
			}
			if err := json.Unmarshal(output, &actual); err != nil {
				return err
			}
			if actual.Title != expected.Title || actual.Geometry != expectedGeometry {
				return fmt.Errorf("window geometry differs: %+v", actual)
			}
			return nil
		}
		peerCommand = []string{"busctl", "--user", "--json=short", "call", "org.kde.KWin", "/KWin", "org.kde.KWin", "getWindowInfo", "s", expected.NativeID}
		if workload == "window-bounds" {
			command = command[:4]
			bounds := fmt.Sprintf("%d,%d,%d,%d\n", expected.X, expected.Y, expected.X+expected.W, expected.Y+expected.H)
			verify = func(output []byte) error {
				if string(output) != bounds {
					return fmt.Errorf("window bounds differ: got %q, want %q", output, bounds)
				}
				return nil
			}
		}
		verifyPeer = func(output []byte) error {
			var reply struct {
				Data []map[string]struct{ Data json.RawMessage }
			}
			if err := json.Unmarshal(output, &reply); err != nil || len(reply.Data) != 1 {
				return fmt.Errorf("invalid getWindowInfo response: %v", err)
			}
			fields := reply.Data[0]
			type field struct {
				name string
				want any
			}
			required := []field{
				{"uuid", expected.NativeID},
				{"x", expected.X}, {"y", expected.Y}, {"width", expected.W}, {"height", expected.H},
			}
			if workload == "window-geometry" {
				required = append(required, field{"caption", expected.Title})
			}
			for _, field := range required {
				switch want := field.want.(type) {
				case string:
					var value string
					if err := json.Unmarshal(fields[field.name].Data, &value); err != nil || value != want {
						return fmt.Errorf("unexpected KWin %s: %q (%v)", field.name, value, err)
					}
				case int:
					var value *float64
					if err := json.Unmarshal(fields[field.name].Data, &value); err != nil || value == nil || math.Trunc(*value) != float64(want) {
						return fmt.Errorf("unexpected KWin %s: %s (%v)", field.name, fields[field.name].Data, err)
					}
				}
			}
			return nil
		}
	}
	file, err := os.Create(filepath.Join(out, workload+"-attempts.jsonl"))
	if err != nil {
		log.Fatal(err)
	}
	defer file.Close()
	encode := json.NewEncoder(file)
	type comparison struct {
		name    string
		argv    []string
		verify  func([]byte) error
		samples []float64
		errors  int
	}
	tools := []comparison{
		{name: "pf", argv: append([]string{candidate}, command...), verify: verify},
		{name: "reference", argv: append([]string{reference}, command...), verify: verify},
	}
	if os.Getenv("PF_KWIN_BENCH_SINGLE_BUILD") == "true" {
		tools = slices.Delete(tools, 1, 2)
	}
	rng := trialOrder()
	if peerCommand != nil {
		tools = append(tools, comparison{name: peerName, argv: peerCommand, verify: verifyPeer})
	}
	if peer := os.Getenv("PF_KWIN_BENCH_KDOTOOL"); peer != "" && workload == "window-bounds" {
		if !filepath.IsAbs(peer) {
			log.Fatal("set PF_KWIN_BENCH_KDOTOOL to the absolute path of a pinned kdotool executable")
		}
		tools = append(tools, comparison{
			name: "kdotool",
			argv: []string{peer, "getwindowgeometry", expected.NativeID},
			verify: func(output []byte) error {
				return verifyKdotoolGeometry(string(output), expected)
			},
		})
	}
	order := benchmarkToolOrder(len(tools))
	for i := 0; i <= reps; i++ {
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		for _, index := range order {
			tool := &tools[index]
			beforePressure := captureHostPressure()
			start := time.Now()
			output, usage, err := runMeasured(tool.argv)
			ms := float64(time.Since(start)) / float64(time.Millisecond)
			if err == nil {
				err = tool.verify(output)
			}
			verifiedMS := float64(time.Since(start)) / float64(time.Millisecond)
			attempt := map[string]any{"tool": tool.name, "iteration": i, "warmup": i == 0, "command_ms": ms, "usage": usage, "host_before": beforePressure, "host_after": captureHostPressure()}
			if err != nil {
				attempt["error"] = err.Error()
				tool.errors++
			} else {
				attempt["verified_ms"] = verifiedMS
				if i != 0 {
					tool.samples = append(tool.samples, ms)
				}
			}
			if err := encode.Encode(attempt); err != nil {
				log.Fatal(err)
			}
		}
	}
	fmt.Print("KWin ", strings.ReplaceAll(workload, "-", " "))
	failures := 0
	for _, tool := range tools {
		durations := tool.samples
		failures += tool.errors
		slices.Sort(durations)
		n := len(durations)
		if n == 0 {
			fmt.Printf(" | %s unavailable, %d errors", tool.name, tool.errors)
			continue
		}
		fmt.Printf(" | %s %.3f/%.3f ms median/p95, %d verified, %d errors",
			tool.name, (durations[(n-1)/2]+durations[n/2])/2, durations[(95*n+99)/100-1], n, tool.errors)
	}
	fmt.Printf(" | evidence %s\n", out)
	if failures > 0 {
		log.Fatalf("%s verification failed", workload)
	}
}

func verifyKdotoolGeometry(output string, expected window.Info) error {
	lines := strings.Split(output, "\n")
	if len(lines) != 4 || lines[0] != "Window "+expected.NativeID || lines[3] != "" {
		return fmt.Errorf("unexpected kdotool geometry output: %q", output)
	}
	position, positionOK := strings.CutPrefix(lines[1], "  Position: ")
	geometry, geometryOK := strings.CutPrefix(lines[2], "  Geometry: ")
	x, y, hasCoordinates := strings.Cut(position, ",")
	w, h, hasDimensions := strings.Cut(geometry, "x")
	if !positionOK || !geometryOK || !hasCoordinates || !hasDimensions {
		return fmt.Errorf("unexpected kdotool position or geometry: %q", output)
	}
	wanted := [4]int{expected.X, expected.Y, expected.W, expected.H}
	for i, raw := range [4]string{x, y, w, h} {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.Trunc(value) != float64(wanted[i]) {
			return fmt.Errorf("kdotool geometry differs: got %q, want integer coordinates and dimensions %v", output, wanted)
		}
	}
	return nil
}

func waitGTKFocus(path string, active bool, since int64) (int64, error) {
	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		for _, line := range bytes.Split(data, []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var event struct {
				Active bool
				NS     int64
			}
			if json.Unmarshal(line, &event) == nil && event.NS >= since && event.Active == active {
				return event.NS, nil
			}
		}
		time.Sleep(time.Millisecond)
	}
	return 0, fmt.Errorf("GTK did not observe active=%v after %d", active, since)
}

func monotonicNS() int64 {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		log.Fatal(err)
	}
	return now.Nano()
}

func benchmarkWindowFocus(candidate, reference, out string, reps int, id string) {
	peer := os.Getenv("PF_KWIN_BENCH_KDOTOOL")
	if !filepath.IsAbs(peer) {
		log.Fatal("set PF_KWIN_BENCH_KDOTOOL to the absolute path of a pinned kdotool executable")
	}
	background, err := os.ReadFile(filepath.Join(out, "background-windows.json"))
	if err != nil {
		log.Fatal(err)
	}
	var windows []window.Info
	if json.Unmarshal(background, &windows) != nil || len(windows) == 0 || windows[0].NativeID == "" {
		log.Fatal("missing background window for resetting focus")
	}
	resetID := windows[0].NativeID
	logPath := filepath.Join(out, "gtk-focus.jsonl")
	attempts, err := os.Create(filepath.Join(out, "window-focus-attempts.jsonl"))
	if err != nil {
		log.Fatal(err)
	}
	defer attempts.Close()
	encode := json.NewEncoder(attempts)
	tools := []struct {
		name, receipt string
		argv          []string
		finish, focus []float64
	}{
		{name: "pf", receipt: "activation verified: " + id + "\n", argv: []string{candidate, "window", "activate-id", id}},
		{name: "reference", receipt: "activation verified: " + id + "\n", argv: []string{reference, "window", "activate-id", id}},
		{name: "kdotool", argv: []string{peer, "windowactivate", id}},
	}
	if os.Getenv("PF_KWIN_BENCH_SINGLE_BUILD") == "true" {
		tools = slices.Delete(tools, 1, 2)
	}
	rng := trialOrder()
	order := benchmarkToolOrder(len(tools))
	for i := 0; i <= reps; i++ {
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		for _, index := range order {
			tool := &tools[index]
			resetStart := monotonicNS()
			if _, err := run([]string{peer, "windowactivate", resetID}); err != nil {
				log.Fatal(err)
			}
			if _, err := waitGTKFocus(logPath, false, resetStart); err != nil {
				log.Fatal(err)
			}
			if active, err := run([]string{peer, "getactivewindow"}); string(active) != resetID+"\n" || err != nil {
				log.Fatalf("could not reset focus to %s: %q (%v)", resetID, active, err)
			}
			beforePressure := captureHostPressure()
			start := monotonicNS()
			receipt, usage, err := runMeasured(tool.argv)
			returned := monotonicNS()
			if err == nil && string(receipt) != tool.receipt {
				err = fmt.Errorf("unexpected command output %q", receipt)
			}
			focused, focusErr := waitGTKFocus(logPath, true, start)
			if focusErr == nil {
				if active, checkErr := run([]string{peer, "getactivewindow"}); string(active) != id+"\n" || checkErr != nil {
					focusErr = fmt.Errorf("target did not retain focus: %q (%v)", active, checkErr)
				}
			}
			commandMS := float64(returned-start) / 1e6
			attempt := map[string]any{"tool": tool.name, "iteration": i, "warmup": i == 0, "command_ms": commandMS, "usage": usage}
			if err == nil {
				err = focusErr
			}
			if err != nil {
				attempt["error"] = err.Error()
			} else {
				focusMS := float64(focused-start) / 1e6
				verifiedMS := max(commandMS, focusMS)
				attempt["gtk_focus_ms"] = focusMS
				attempt["verified_ms"] = verifiedMS
				if i != 0 {
					tool.finish = append(tool.finish, verifiedMS)
					tool.focus = append(tool.focus, focusMS)
				}
			}
			attempt["host_before"], attempt["host_after"] = beforePressure, captureHostPressure()
			if writeErr := encode.Encode(attempt); writeErr != nil {
				log.Fatal(writeErr)
			}
			if err != nil {
				log.Fatalf("%s trial %d: %v", tool.name, i, err)
			}
		}
	}
	fmt.Print("KWin window focus")
	for _, tool := range tools {
		slices.Sort(tool.finish)
		slices.Sort(tool.focus)
		n := len(tool.finish)
		mid, high := n/2, (95*n+99)/100-1
		fmt.Printf(" | %s verified %.3f/%.3f ms, GTK %.3f/%.3f ms median/p95, %d verified",
			tool.name, (tool.finish[(n-1)/2]+tool.finish[mid])/2, tool.finish[high],
			(tool.focus[(n-1)/2]+tool.focus[mid])/2, tool.focus[high], n)
	}
	fmt.Println(" | evidence", out)
}

func benchmarkToolOrder(count int) []int {
	order := make([]int, count)
	for i := range order {
		order[i] = i
	}
	return order
}

func benchmarkWindowClose(candidate, reference, out string, reps int, workload string) {
	peer, fixture := os.Getenv("PF_KWIN_BENCH_KDOTOOL"), os.Getenv("PF_KWIN_BENCH_CLOSE_FIXTURE")
	if !filepath.IsAbs(peer) || !filepath.IsAbs(fixture) {
		log.Fatal("window-close requires absolute kdotool and fixture paths")
	}
	file, err := os.Create(filepath.Join(out, workload+"-attempts.jsonl"))
	if err != nil {
		log.Fatal(err)
	}
	defer file.Close()
	encode := json.NewEncoder(file)
	tools := []struct{ name, binary string }{{"pf", candidate}, {"reference", reference}, {"kdotool", peer}}
	if os.Getenv("PF_KWIN_BENCH_SINGLE_BUILD") == "true" {
		tools = slices.Delete(tools, 1, 2)
	}
	rng := trialOrder()
	order := benchmarkToolOrder(len(tools))
	failures := 0
	for i := 0; i <= reps; i++ {
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		for _, index := range order {
			tool := tools[index]
			path := filepath.Join(out, fmt.Sprintf("close-%03d-%s", i, tool.name))
			row := map[string]any{"tool": tool.name, "iteration": i, "warmup": i == 0}
			if err := runWindowClose(tool.binary, peer, fixture, path, row, workload == "window-close"); err != nil {
				row["error"] = err.Error()
				failures++
			}
			if err := encode.Encode(row); err != nil {
				log.Fatal(err)
			}
		}
	}
	if failures > 0 {
		log.Fatalf("%d KWin close attempts failed verification; see %s", failures, out)
	}
}

func runWindowClose(binary, peer, fixture, path string, row map[string]any, verify bool) error {
	row["failure_phase"] = "setup"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	readyReader, readyWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer readyReader.Close()
	defer readyWriter.Close()
	events := path + ".jsonl"
	app := exec.CommandContext(ctx, "/usr/bin/python3", fixture)
	app.Env = append(os.Environ(), "GDK_BACKEND=wayland", "NO_AT_BRIDGE=1",
		"BENCH_CLOSE_TIMESTAMP=1", "BENCH_CLOSE_READY_FD=3", "BENCH_LOG="+events)
	app.ExtraFiles = []*os.File{readyWriter}
	stderr, err := os.Create(path + ".log")
	if err != nil {
		return err
	}
	defer stderr.Close()
	app.Stdout, app.Stderr = stderr, stderr
	if err := app.Start(); err != nil {
		return err
	}
	_ = readyWriter.Close()
	type completion struct {
		when   time.Time
		whenNS int64
		err    error
	}
	done := make(chan completion, 1)
	go func() {
		err := app.Wait()
		done <- completion{when: time.Now(), whenNS: monotonicNS(), err: err}
	}()
	waited := false
	defer func() {
		cancel()
		if !waited {
			<-done
		}
	}()
	// Geometry events can precede focus. Wait until GTK reports the new
	// window active before paying for a compositor script to get its ID.
	deadline := time.Now().Add(2 * time.Second)
	if err := readyReader.SetReadDeadline(deadline); err != nil {
		return err
	}
	var ready [1]byte
	if _, err := io.ReadFull(readyReader, ready[:]); err != nil {
		return fmt.Errorf("GTK fixture did not report focus readiness: %w", err)
	}
	if ready[0] != 1 {
		return fmt.Errorf("GTK fixture sent an invalid focus readiness signal: %d", ready[0])
	}
	var id string
	probes := 0
	for ; time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		probes++
		query, err := run([]string{peer, "getactivewindow"})
		if err != nil || len(strings.Fields(string(query))) != 1 {
			continue
		}
		value := strings.TrimSpace(string(query))
		info, err := kwinCloseWindowInfo(value)
		if err == nil && info["pid"] == strconv.Itoa(app.Process.Pid) && info["uuid"] == strconv.Quote(value) &&
			info["caption"] == `"PF Benchmark Fixture"` {
			id = value
			break
		}
	}
	row["setup_probes"] = probes
	if id == "" {
		return fmt.Errorf("KWin did not expose the fresh GTK window with PID %d", app.Process.Pid)
	}
	argv, receipt := []string{binary, "window", "close-id", id}, "close requested: "+id+"\n"
	if binary == peer {
		argv, receipt = []string{peer, "--quiet", "windowclose", id}, ""
	} else if verify {
		argv, receipt = append(argv, "--verify"), "close verified: "+id+"\n"
	}
	row["window_id"], row["argv"], row["failure_phase"] = id, argv, "operation"
	row["host_before"] = captureHostPressure()
	defer func() { row["host_after"] = captureHostPressure() }()
	requestStart := monotonicNS()
	start := time.Now()
	output, usage, err := runMeasured(argv)
	row["command_ms"], row["usage"] = float64(time.Since(start))/float64(time.Millisecond), usage
	if err != nil || string(output) != receipt {
		return fmt.Errorf("incorrect close result %q: %v", output, err)
	}
	result := <-done
	waited = true
	if result.err != nil || result.when.Before(start) {
		return fmt.Errorf("GTK did not exit gracefully after the request: %v", result.err)
	}
	row["observed_ms"] = float64(result.when.Sub(start)) / float64(time.Millisecond)
	info, err := kwinCloseWindowInfo(id)
	if err != nil {
		row["failure_phase"] = "setup" // The independent KWin observation could not run.
		return err
	}
	if len(info) != 0 {
		return fmt.Errorf("KWin still reports the closed window %s", id)
	}
	row["verified_ms"] = float64(time.Since(start)) / float64(time.Millisecond)
	received, err := closeRequestTime(events)
	if err != nil {
		return err
	}
	if received <= requestStart || received > result.whenNS {
		return fmt.Errorf("GTK received the close request outside the measured lifecycle")
	}
	row["received_ms"] = float64(received-requestStart) / 1e6
	delete(row, "failure_phase")
	return nil
}

func closeRequestTime(path string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	var received int64
	decoder := json.NewDecoder(file)
	for {
		var event []json.RawMessage
		if err := decoder.Decode(&event); err != nil {
			if err == io.EOF {
				break
			}
			return 0, fmt.Errorf("decode GTK fixture event: %w", err)
		}
		if len(event) == 0 || string(event[0]) != `"close-request"` {
			continue
		}
		if len(event) != 2 || received != 0 || json.Unmarshal(event[1], &received) != nil || received <= 0 {
			return 0, fmt.Errorf("invalid or duplicate GTK close-request timestamp")
		}
	}
	if received == 0 {
		return 0, fmt.Errorf("GTK did not record receiving a close request")
	}
	return received, nil
}

func kwinCloseWindowInfo(id string) (map[string]string, error) {
	out, err := run([]string{"busctl", "--user", "--json=short", "call", "org.kde.KWin", "/KWin", "org.kde.KWin", "getWindowInfo", "s", id})
	if err != nil {
		return nil, err
	}
	var reply struct {
		Data []map[string]struct{ Data json.RawMessage }
	}
	if err := json.Unmarshal(out, &reply); err != nil || len(reply.Data) != 1 || reply.Data[0] == nil {
		return nil, fmt.Errorf("malformed getWindowInfo reply: %s (%v)", out, err)
	}
	info := make(map[string]string, len(reply.Data[0]))
	for key, value := range reply.Data[0] {
		info[key] = string(value.Data)
	}
	return info, nil
}

func cliSnapshot(output []byte) ([]window.DesktopInfo, error) {
	var result []window.DesktopInfo
	err := json.Unmarshal(output, &result)
	return result, err
}

// Host context is observational. Sampling stays outside command timing.
type hostPressureReading struct {
	Avg10   float64 `json:"avg10_pct"`
	TotalUS uint64  `json:"total_us"`
}

func captureHostPressure() map[string]hostPressureReading {
	if os.Getenv("PF_BENCH_SHARED_HOST") != "true" {
		return nil
	}
	out := make(map[string]hostPressureReading)
	for _, name := range []string{"cpu", "memory", "io"} {
		raw, err := os.ReadFile("/proc/pressure/" + name)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || fields[0] != "some" {
				continue
			}
			var p hostPressureReading
			var avg, total bool
			for _, field := range fields[1:] {
				key, val, ok := strings.Cut(field, "=")
				if !ok {
					continue
				}
				if key == "avg10" {
					n, e := strconv.ParseFloat(val, 64)
					if e == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 0 && n <= 100 {
						p.Avg10 = n
						avg = true
					}
				}
				if key == "total" {
					n, e := strconv.ParseUint(val, 10, 64)
					if e == nil {
						p.TotalUS = n
						total = true
					}
				}
			}
			if avg && total {
				out[name] = p
			}
			break
		}
	}
	return out
}
