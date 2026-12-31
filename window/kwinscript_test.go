package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/godbus/dbus/v5"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/dbusutil"
	"github.com/nskaggs/perfuncted/v2/internal/testutil"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWaitForKWinResultUsesBoundedFallbackTimeout(t *testing.T) {
	_, err := waitForKWinResult(context.Background(), &pfReceiver{ch: make(chan string)}, 31)
	if err == nil || !strings.Contains(err.Error(), "timeout") || !strings.Contains(err.Error(), "script 31 did not call back") {
		t.Fatalf("waitForKWinResult error = %v, want bounded callback timeout for script 31", err)
	}
}

// KWin's cursor script promises a JSON object with both numeric coordinates.
// A valid position may be (0,0), but absent/null fields are not evidence for it.
func TestKWinCursorRejectsMissingOrNullCompositorCoordinates(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	for _, tc := range []struct{ name, payload string }{
		{"null-object", "null"},
		{"empty-object", "{}"},
		{"missing-x", `{"y":13}`},
		{"missing-y", `{"x":-4}`},
		{"null-x", `{"x":null,"y":13}`},
		{"null-y", `{"x":-4,"y":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider.mu.Lock()
			provider.listOverride = tc.payload
			provider.mu.Unlock()
			x, y, err := manager.CursorPosition(context.Background())
			if err == nil {
				t.Fatalf("accepted malformed cursor payload %q as %d,%d", tc.payload, x, y)
			}
		})
	}
}
func TestKWinCursorAcceptsValidZeroAndNegativeCoordinates(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	for _, tc := range []struct {
		payload string
		x, y    int
	}{
		{`{"x":0,"y":0}`, 0, 0},
		{`{"x":-23,"y":107}`, -23, 107},
	} {
		provider.mu.Lock()
		provider.listOverride = tc.payload
		provider.mu.Unlock()
		x, y, err := manager.CursorPosition(context.Background())
		if err != nil || x != tc.x || y != tc.y {
			t.Fatalf("payload=%q got=(%d,%d) err=%v", tc.payload, x, y, err)
		}
	}
}

// Cursor coordinates originate with the compositor, and must not be silently
// rounded, overflowed, or accepted from the wrong JSON type. On any invalid
// coordinate the public readback must return neither stale nor partial data.
func TestKWinCursorPrivateBusRejectsMalformedOrOutOfRangeCoordinates(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, tc := range []struct{ name, reply, fragment string }{
		{"invalid JSON", `{"x":0,`, "cursor position"},
		{"string x", `{"x":"2","y":1}`, "unmarshal"},
		{"boolean y", `{"x":2,"y":true}`, "unmarshal"},
		{"array result", `[2,3]`, "unmarshal"},
		{"x outside platform int", `{"x":1e30,"y":1}`, "cursor x"},
		{"y outside platform int", `{"x":2,"y":-1e30}`, "cursor y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider.mu.Lock()
			provider.listOverride = tc.reply
			provider.mu.Unlock()
			x, y, err := manager.CursorPosition(ctx)
			if err == nil || x != 0 || y != 0 || !strings.Contains(err.Error(), tc.fragment) {
				t.Fatalf("cursor payload=%q returned %d,%d err=%v", tc.reply, x, y, err)
			}
		})
	}
	for _, tc := range []struct {
		payload string
		x, y    int
	}{
		{`{"x":-2147483648,"y":2147483647}`, -2147483648, 2147483647},
		{`{"x":2.5,"y":-1.25}`, 2, -1},
		{`{"x":2147483648,"y":-2147483649}`, 2147483648, -2147483649},
	} {
		provider.mu.Lock()
		provider.listOverride = tc.payload
		provider.mu.Unlock()
		x, y, err := manager.CursorPosition(ctx)
		if err != nil || x != tc.x || y != tc.y {
			t.Fatalf("valid cursor position %q = %d,%d err=%v", tc.payload, x, y, err)
		}
	}
	provider.mu.Lock()
	loads, starts, unloads := provider.loadCount, provider.startCount, provider.unloadCount
	provider.mu.Unlock()
	if loads != 9 || starts != 9 || unloads != 9 {
		t.Fatalf("cursor scripts leaked: %d loads %d starts %d unloads", loads, starts, unloads)
	}
}

func TestKWinFindByIDScriptUsesQuotedLiteral(t *testing.T) {
	id := "Line\\Path\nQuote'\r"
	literal := strconv.Quote(id)
	script := kwinFindByIDScript(id, ":1.42", "org.kde.pflist1", "w.closeWindow();")

	want := "var targetId = " + literal
	if !strings.Contains(script, want) {
		t.Fatalf("kwinFindByIDScript missing %q in script:\n%s", want, script)
	}

	legacy := "var targetId = '" + strings.ReplaceAll(id, "'", "\\'") + "'"
	if strings.Contains(script, legacy) {
		t.Fatalf("kwinFindByIDScript regressed to legacy single-quoted literal: %q", legacy)
	}
	if !strings.Contains(script, kwinScriptErrorPrefix) {
		t.Fatalf("kwinFindByIDScript missing error prefix in script:\n%s", script)
	}
}

// A window with an empty caption is still found: the script must report the
// located handle, never the caption, or an untitled window looks missing after
// its action already ran.
func TestKWinActionResultByIDReportsUntitledWindowAsFound(t *testing.T) {
	if err := kwinActionResultByID("opaque", kwinScriptFoundResult); err != nil {
		t.Fatalf("kwinActionResultByID untitled window = %v, want success", err)
	}
	if err := kwinActionResultByID("opaque", ""); !errors.Is(err, ErrWindowNotFound) {
		t.Fatalf("kwinActionResultByID missing window = %v, want ErrWindowNotFound", err)
	}
}

func TestKWinFindByIDScriptReportsFoundWithoutReadingCaption(t *testing.T) {
	script := kwinFindByIDScript("opaque", ":1.42", "org.kde.pflist1", "w.closeWindow();")

	if strings.Contains(script, "w.caption") {
		t.Fatalf("kwinFindByIDScript still reads the caption, which is empty for untitled windows:\n%s", script)
	}
	if !strings.Contains(script, "found = "+strconv.Quote(kwinScriptFoundResult)) {
		t.Fatalf("kwinFindByIDScript does not report the found marker:\n%s", script)
	}
	// runScript resolves the result from a single callDBus callback, so the
	// snippet must keep exactly one.
	if got := strings.Count(script, "callDBus("); got != 1 {
		t.Fatalf("kwinFindByIDScript has %d callDBus calls, want exactly 1:\n%s", got, script)
	}
}

// The action runs after the found marker is set, so a throwing action must
// still surface as a script error rather than as success.
func TestKWinFindByIDScriptReportsActionFailureOverFoundMarker(t *testing.T) {
	script := kwinFindByIDScript("opaque", ":1.42", "org.kde.pflist1", "w.closeWindow();")

	marker := strings.Index(script, "found = "+strconv.Quote(kwinScriptFoundResult))
	action := strings.Index(script, "w.closeWindow();")
	catch := strings.Index(script, "} catch(e) {")
	if marker < 0 || action < 0 || catch < 0 {
		t.Fatalf("kwinFindByIDScript missing expected statements:\n%s", script)
	}
	if marker >= action || action >= catch {
		t.Fatalf("kwinFindByIDScript must set the found marker, then run the action, then catch:\n%s", script)
	}
}

func TestKWinActionResultByID(t *testing.T) {
	if err := kwinActionResultByID("opaque", kwinScriptFoundResult); err != nil {
		t.Fatalf("kwinActionResultByID success: %v", err)
	}
	if err := kwinActionResultByID("opaque", ""); !errors.Is(err, ErrWindowNotFound) {
		t.Fatalf("kwinActionResultByID not found = %v", err)
	}
	if err := kwinActionResultByID("opaque", kwinScriptErrorPrefix+"boom"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("kwinActionResultByID script error = %v", err)
	}
}

// KWin JSON cannot express NaN or infinity directly, but a decoded or
// adapter-supplied row can. Never turn such compositor geometry into a
// plausible screen coordinate or disclose a partially parsed window.
func TestKWinWindowRowRejectsNonFiniteCoordinatesWithFieldContext(t *testing.T) {
	for _, tc := range []struct {
		name   string
		value  float64
		change func(*kwinWindowRow, float64)
	}{
		{"x nan", math.NaN(), func(r *kwinWindowRow, v float64) { r.X = v }},
		{"y negative infinity", math.Inf(-1), func(r *kwinWindowRow, v float64) { r.Y = v }},
		{"width positive infinity", math.Inf(1), func(r *kwinWindowRow, v float64) { r.Width = v }},
		{"height nan", math.NaN(), func(r *kwinWindowRow, v float64) { r.Height = v }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := kwinWindowRow{ID: "private-window-27", X: 12, Y: 14, Width: 640, Height: 480}
			tc.change(&row, tc.value)
			got, err := parseKWinWindowRow(row)
			field := strings.Split(tc.name, " ")[0]
			if err == nil || got != (Info{}) || !strings.Contains(err.Error(), row.ID) || !strings.Contains(err.Error(), "geometry "+field+" is not finite") {
				t.Fatalf("invalid KWin coordinate accepted: row=%+v window=%+v err=%v", row, got, err)
			}
		})
	}
}

func TestKWinWindowRowRejectsOutOfRangeOffsetsAndDimensions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*kwinWindowRow)
	}{
		{"x overflow", func(r *kwinWindowRow) { r.X = math.MaxFloat64 }},
		{"y underflow", func(r *kwinWindowRow) { r.Y = -math.MaxFloat64 }},
		{"width overflow", func(r *kwinWindowRow) { r.Width = math.MaxFloat64 }},
		{"height underflow", func(r *kwinWindowRow) { r.Height = -math.MaxFloat64 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := kwinWindowRow{ID: "private-window-27", X: 12, Y: 14, Width: 640, Height: 480}
			tc.change(&row)
			got, err := parseKWinWindowRow(row)
			if err == nil || got != (Info{}) || !strings.Contains(err.Error(), row.ID) || !strings.Contains(err.Error(), "exceeds int range") {
				t.Fatalf("out-of-range KWin geometry accepted: row=%+v window=%+v err=%v", row, got, err)
			}
		})
	}
}

func TestKWinInfoMatchesOnlyIntegralFrameComponents(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	for _, tc := range []struct {
		name                      string
		payload                   string
		exactX, exactY, exactSize bool
	}{
		{"fractional X", `[{"id":"7","x":-12.25,"y":14,"width":470,"height":260}]`, false, true, true},
		{"fractional Y", `[{"id":"7","x":-12,"y":14.75,"width":470,"height":260}]`, true, false, true},
		{"fractional size", `[{"id":"7","x":-12,"y":14,"width":470.75,"height":260}]`, true, true, false},
		{"integral frame", `[{"id":"7","x":-12,"y":14,"width":470,"height":260}]`, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider.mu.Lock()
			provider.listOverride = tc.payload
			provider.mu.Unlock()
			for range 2 {
				info, err := manager.InfoByID(t.Context(), "7")
				if err != nil || info.X != -12 || info.Y != 14 || info.W != 470 || info.H != 260 {
					t.Fatalf("unexpected inventory geometry: %+v, %v", info, err)
				}
				x, y, exactX, exactY := info.ExactFramePosition()
				if x != -12 || y != 14 || exactX != tc.exactX || exactY != tc.exactY || info.MatchesFrameSize(470, 260) != tc.exactSize {
					t.Fatalf("unexpected frame match: %+v", info)
				}
			}
		})
	}
}

func TestKWinMissingFrameCoordinatesAreNotExactZero(t *testing.T) {
	for _, tc := range []struct {
		name, payload  string
		exactX, exactY bool
	}{
		{"missing x", "[{\"id\":\"7\",\"y\":0,\"width\":470,\"height\":260}]", false, true},
		{"missing y", "[{\"id\":\"7\",\"x\":0,\"width\":470,\"height\":260}]", true, false},
		{"genuine zero", "[{\"id\":\"7\",\"x\":0,\"y\":0,\"width\":470,\"height\":260}]", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseKWinWindowList(tc.payload)
			if err != nil || len(got) != 1 {
				t.Fatalf("window list %+v: %v", got, err)
			}
			x, y, exactX, exactY := got[0].ExactFramePosition()
			if x != 0 || y != 0 || exactX != tc.exactX || exactY != tc.exactY {
				t.Fatalf("unexpected observed position: %+v", got[0])
			}
		})
	}
}

// A revoked request must never reach KWin scripting, regardless of which
// window operation the caller selected. Each operation has a distinct
// wrapper around the script callback and must propagate cancellation.
func TestKWinMutationsDoNotStageScriptsAfterRequestCancellation(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name      string
		operation func(context.Context) error
	}{
		{"activate", func(ctx context.Context) error { return manager.ActivateByID(ctx, "42") }},
		{"move", func(ctx context.Context) error { return manager.MoveByID(ctx, "42", 13, 14) }},
		{"resize", func(ctx context.Context) error { return manager.ResizeByID(ctx, "42", 300, 200) }},
		{"close", func(ctx context.Context) error { return manager.CloseWindowByID(ctx, "42") }},
		{"minimize", func(ctx context.Context) error { return manager.MinimizeByID(ctx, "42") }},
		{"maximize", func(ctx context.Context) error { return manager.MaximizeByID(ctx, "42") }},
		{"fullscreen", func(ctx context.Context) error { return manager.FullscreenByID(ctx, "42") }},
		{"unfullscreen", func(ctx context.Context) error { return manager.UnfullscreenByID(ctx, "42") }},
		{"restore", func(ctx context.Context) error { return manager.RestoreByID(ctx, "42") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.operation(canceled); !errors.Is(err, context.Canceled) {
				t.Fatalf("revoked request was acknowledged: %v", err)
			}
			provider.mu.Lock()
			loads, starts, unloads := provider.loadCount, provider.startCount, provider.unloadCount
			provider.mu.Unlock()
			if loads != 0 || starts != 0 || unloads != 0 {
				t.Fatalf("revoked request reached compositor scripting: loads=%d starts=%d unloads=%d", loads, starts, unloads)
			}
		})
	}
}

func TestKWinSnapshotStringsSurviveLaterReplies(t *testing.T) {
	first := `[{"id":"{first}","title":"editor \u03c0\n\uD83D\uDE03","class":"東京","x":-1.5,"width":300,"pid":7,"active":true,"desktop_ids":"one,two"}]`
	want := kwinWindowRow{
		ID: "{first}", Title: "editor π\n😃", Class: "東京", X: -1.5, Width: 300,
		PID: 7, Active: true, DesktopIDs: "one,two",
	}
	for _, size := range []int{len(first), kwinSnapshotViewLimit, kwinSnapshotViewLimit + 1} {
		data := first + strings.Repeat(" ", size-len(first))
		rows, err := parseKWinWindowList(data)
		if err != nil || len(rows) != 1 {
			t.Fatalf("reply of size %d returned %d rows, %v", size, len(rows), err)
		}
		if _, err := parseKWinWindowList(`[{"id":"{second}","title":"updated","class":"browser"}]`); err != nil {
			t.Fatal(err)
		}
		expected, err := parseKWinWindowRow(want)
		if err != nil || rows[0] != expected {
			t.Fatalf("reply of size %d produced %+v, want %+v (%v)", size, rows[0], expected, err)
		}
	}
}

func TestKWinSnapshotStorageAfterDenseReply(t *testing.T) {
	var rows [24]string
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":"{%d}","pid":%d,"title":"%s","x":%d}`, i, i+1, strings.Repeat("a", 96), i)
	}
	data := "[" + strings.Join(rows[:], ",") + "]"
	first, err := parseKWinWindowList(data)
	if err != nil || len(first) != len(rows) {
		t.Fatalf("first inventory: %d rows, %v", len(first), err)
	}
	duplicate := strings.TrimSuffix(data, "]") + "," + rows[0] + "]"
	if got, err := parseKWinWindowList(duplicate); err == nil || got != nil {
		t.Fatalf("repeated ID returned %+v, %v", got, err)
	}
	rows[0] = `{"id":"{0}","title":"updated"}`
	next, err := parseKWinWindowList("[" + strings.Join(rows[:], ",") + "]")
	if err != nil || len(next) != len(rows) || next[0].PID != 0 || next[0].Title != "updated" {
		t.Fatalf("next inventory: %+v, %v", next, err)
	}
	if first[0].Title != strings.Repeat("a", 96) || first[0].PID != 1 {
		t.Fatalf("previous row changed: %+v", first[0])
	}
}

func TestKWinSnapshotScalarSyntax(t *testing.T) {
	// Compare with the full decoder even when a field could be converted
	// by strconv but is not valid JSON.
	for _, member := range []string{
		`"x":-0.125`, `"x":1e2`, `"x":+1`, `"x":01`, `"x":0x20`, `"x":.5`, `"x":5.`,
		`"pid":00`, `"pid":-0`, `"pid":2147483648`, `"active":true,`,
		`"title":" },:]\"\\, "`, `"title":"bad\q"`, `"title":"truncated\"`,
		"\"title\":\"line\nbreak\"", "\"class\":\"\xff\"", `"\u0078":17`,
		`"active":false,"active":true`, `"x":0,"x":null`, `"x":1 "y":2`,
	} {
		data := "[\n { \"id\" : \"one\", " + member + " }\n]"
		want, wantErr := parseKWinJSON(data, nil)
		got, err := parseKWinWindowList(data)
		if (err == nil) != (wantErr == nil) || !slices.Equal(got, want) {
			t.Errorf("snapshot %q returned %+v (%v), want %+v (%v)", data, got, err, want, wantErr)
		}
	}
}

func TestKWinSnapshotRequiresCompleteReply(t *testing.T) {
	row := `{"id":"one","pid":5,"active":true}`
	for _, data := range []string{"[" + row, "[" + row + "] []", "[" + row + `,{"id":"two","x":null}]`} {
		if got, err := parseKWinWindowList(data); err == nil || got != nil {
			t.Fatalf("partial or invalid inventory returned %+v, error %v", got, err)
		}
	}
	// An unknown field on a later row requires the standard decoder.
	data := "[" + row + `,{"id":"two","extra":{},"title":"` + strings.Repeat("a", 2048) + `"}]`
	got, err := parseKWinWindowList(data)
	if err != nil || len(got) != 2 || !got[0].Active || got[1].NativeID != "two" || got[1].Active || got[1].PID != 0 {
		t.Fatalf("unexpected extended inventory %+v, %v", got, err)
	}
}

func TestKWinWindowParserRejectsExplicitNullGeometry(t *testing.T) {
	for _, field := range []string{"x", "y", "width", "height"} {
		t.Run(field, func(t *testing.T) {
			data := `[{"id":"first","x":9,"y":7,"width":12,"height":15},{"id":"second","` + field + `":null}]`
			windows, err := parseKWinWindowList(data)
			if err == nil {
				t.Fatalf("accepted JSON null %s as coordinate zero: %+v", field, windows)
			}
			if !strings.Contains(err.Error(), field) {
				t.Fatalf("error does not identify malformed %s: %v", field, err)
			}
		})
	}
}

func TestKWinWindowParserAllowsOmittedGeometryAndExplicitZero(t *testing.T) {
	windows, err := parseKWinWindowList(`[{"id":"omitted"},{"id":"origin","x":0,"y":0,"width":0,"height":0}]`)
	if err != nil || len(windows) != 2 || windows[0].X != 0 || windows[1].W != 0 {
		t.Fatalf("valid zero geometry failed: %+v err=%v", windows, err)
	}
}

func TestKWinWindowParserKeepsClientGeometryOptional(t *testing.T) {
	for _, shape := range []string{`[-12.25,0,60,40]`, `[null,0,60,40]`, `[-12.25,0,60]`, `[-12.25,0,60,40,1]`} {
		wire := `[{"id":"editor","x":-15.5,"y":-3,"width":64,"height":43,"client_geometry":` + shape + `}]`
		for _, decode := range []func(string) ([]Info, error){parseKWinWindowList, func(data string) ([]Info, error) { return parseKWinJSON(data, nil) }} {
			infos, err := decode(wire)
			if err != nil || len(infos) != 1 {
				t.Fatalf("decode %s: %v, %v", wire, infos, err)
			}
			want := Geometry{}
			if shape == `[-12.25,0,60,40]` {
				want = Geometry{X: -12.25, Y: 0, W: 60, H: 40}
			}
			got := infos[0]
			if got.X != -15 || got.FrameGeometry.X != -15.5 || got.ClientGeometry != want {
				t.Fatalf("decode %s: %+v, want client %+v", wire, got, want)
			}
		}
	}
}

func TestKWinWindowParserRequiresObservedFrameOrigin(t *testing.T) {
	for _, origin := range []string{"", `,"x":0`, `,"y":0`, `,"x":0,"y":0`} {
		wire := `[{"id":"editor","width":60,"height":40` + origin + `}]`
		for _, decode := range []func(string) ([]Info, error){parseKWinWindowList, func(data string) ([]Info, error) { return parseKWinJSON(data, nil) }} {
			infos, err := decode(wire)
			if err != nil || len(infos) != 1 {
				t.Fatalf("decode %s: %v, %v", wire, infos, err)
			}
			got := infos[0]
			if got.X != 0 || got.Y != 0 || got.W != 60 || got.H != 40 ||
				got.FrameGeometry.Available() != (origin == `,"x":0,"y":0`) {
				t.Fatalf("decode %s: %+v", wire, got)
			}
		}
	}
}

// KWin's script explicitly serializes arrays, including [] when none exist.
// JSON null has no corresponding successful compositor list response and must
// not be silently treated as an empty desktop or window inventory.
func TestKWinListParsersRejectNullCompositorPayloads(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parse func(string) error
	}{
		{"desktops", func(data string) error { _, err := parseKWinDesktops(data); return err }},
		{"windows", func(data string) error { _, err := parseKWinWindowList(data); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.parse("null"); err == nil {
				t.Fatal("accepted null KWin response as an authoritative empty list")
			}
		})
	}
}

func TestKWinWindowListRejectsExplicitNullState(t *testing.T) {
	for _, field := range []string{
		"pid", "active", "minimized", "maximized", "fullscreen", "keep_above", "keep_below",
		"shaded", "shadeable", "on_all_desktops", "desktop_ids", "tiled", "visibility",
	} {
		t.Run(field, func(t *testing.T) {
			data := `[{"id":"good","active":true},{"id":"bad","` + field + `":null}]`
			list, err := parseKWinWindowList(data)
			if err == nil {
				t.Fatalf("accepted null compositor state %s: %+v", field, list)
			}
			if !strings.Contains(err.Error(), field) {
				t.Fatalf("error must identify %s: %v", field, err)
			}
		})
	}
}

func TestKWinSnapshotVisibility(t *testing.T) {
	const raw = `[{"id":"front","visibility":"visible"},{"id":"away","visibility":"hidden"},{"id":"older"}]`
	for _, size := range []int{len(raw), kwinSnapshotViewLimit + 1} {
		data := raw + strings.Repeat(" ", size-len(raw))
		rows, err := parseKWinWindowList(data)
		if err != nil || len(rows) != 3 {
			t.Fatalf("parse visibility at size %d: %+v, %v", size, rows, err)
		}
		visible := Match{Visibility: "visible"}
		hidden := Match{Visibility: "hidden"}
		if !visible.Matches(rows[0]) || !hidden.Matches(rows[1]) || rows[2].Visibility != "" {
			t.Fatalf("unexpected visibility at size %d: %+v", size, rows)
		}
		invalid := strings.Replace(data, `"hidden"`, `"covered"`, 1)
		if _, err := parseKWinWindowList(invalid); err == nil || !strings.Contains(err.Error(), "visibility") {
			t.Fatalf("invalid compositor visibility: %v", err)
		}
	}
}

func TestKWinSnapshotShowDesktop(t *testing.T) {
	manager, service := newSyntheticKWinManager(t)
	service.mu.Lock()
	service.listOverride = `[{"id":"7","visibility":"visible"},{"id":"8","visibility":"hidden"}]`
	service.mu.Unlock()
	for _, tc := range []struct {
		name  string
		state any
		want  string
	}{
		{name: "missing property"},
		{name: "normal desktop", state: false, want: "visible"},
		{name: "show desktop", state: true},
		{name: "malformed property", state: "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.state != nil {
				methods := map[string]any{"Get": func(iface, name string) (dbus.Variant, *dbus.Error) {
					if iface != kwinScriptSvc || name != "showingDesktop" {
						return dbus.Variant{}, dbus.MakeFailedError(fmt.Errorf("unexpected property %s.%s", iface, name))
					}
					return dbus.MakeVariant(tc.state), nil
				}}
				if err := service.conn.ExportMethodTable(methods, "/KWin", "org.freedesktop.DBus.Properties"); err != nil {
					t.Fatal(err)
				}
			}
			infos, err := manager.List(context.Background())
			if err != nil || len(infos) != 2 || infos[0].Visibility != tc.want || infos[1].Visibility != "hidden" ||
				infos[0].KWinShowingDesktop != (tc.state == true) {
				t.Fatalf("visibility = %+v, %v", infos, err)
			}
		})
	}
}

func TestKWinExactActivationDoesNotQueryShowDesktop(t *testing.T) {
	manager, service := newSyntheticKWinManager(t)
	methods := map[string]any{"Get": func(iface, name string) (dbus.Variant, *dbus.Error) {
		t.Errorf("activation queried %s.%s after dispatch", iface, name)
		return dbus.MakeVariant(true), nil
	}}
	if err := service.conn.ExportMethodTable(methods, "/KWin", "org.freedesktop.DBus.Properties"); err != nil {
		t.Fatal(err)
	}
	info, err := manager.ActivateWindowByID(t.Context(), "7")
	if err != nil || info.NativeID != "7" || !info.Active || info.KWinOwner == "" {
		t.Fatalf("activation observation = %+v, %v", info, err)
	}
}

func TestKWinWindowSnapshotSharesOutputMembershipForVisibilityAndCapture(t *testing.T) {
	manager, service := newSyntheticKWinManager(t)
	if _, err := manager.InfoByID(t.Context(), "7"); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	source := service.loadedScript
	service.mu.Unlock()
	for _, check := range []string{
		"w.output ? workspace.currentDesktopForScreen(w.output) : null) : desktop",
		"onDesktop && onActivity",
		"w.excludeFromCapture !== true && desktopKnown && onDesktop && onActivity",
	} {
		if !strings.Contains(source, check) {
			t.Errorf("window snapshot lacks %q", check)
		}
	}
}

func TestKWinDesktopListRejectsExplicitNullCurrent(t *testing.T) {
	data := `[{"id":"first","position":1,"current":true},{"id":"second","position":2,"current":null}]`
	ds, err := parseKWinDesktops(data)
	if err == nil {
		t.Fatalf("accepted null desktop current flag: %+v", ds)
	}
}

func TestKWinStateAllowsOmittedFields(t *testing.T) {
	list, err := parseKWinWindowList(`[{"id":"first","active":true},{"id":"second"}]`)
	if err != nil || len(list) != 2 || !list[0].Active {
		t.Fatalf("omitted fields rejected: %+v err=%v", list, err)
	}
	ds, err := parseKWinDesktops(`[{"id":"first","position":1,"current":true},{"id":"second","position":2}]`)
	if err != nil || len(ds) != 2 {
		t.Fatalf("omitted current rejected: %+v err=%v", ds, err)
	}
}

func TestKWinWindowListRejectsContradictoryCompositorIdentity(t *testing.T) {
	for _, tc := range []struct{ name, payload string }{
		{"two active windows", `[{"id":"one","active":true},{"id":"two","active":true}]`},
		{"negative process id", `[{"id":"one","pid":-1}]`},
		{"negative second process id", `[{"id":"one","pid":0},{"id":"two","pid":-54}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseKWinWindowList(tc.payload)
			if err == nil {
				t.Fatalf("accepted contradictory compositor window snapshot: %+v", got)
			}
		})
	}
}
func TestKWinWindowListAllowsNoActiveWindowAndUnknownPID(t *testing.T) {
	got, err := parseKWinWindowList(`[{"id":"one","pid":0},{"id":"two","pid":17}]`)
	if err != nil || len(got) != 2 || got[0].Active || got[1].Active {
		t.Fatalf("rejected valid unfocused snapshot: %+v err=%v", got, err)
	}
}

// Temporary KWin scripts carry an authenticated callback bus name. Refuse
// creation when private storage is unavailable instead of running the builder
// or publishing a script at an unintended location.
func TestKWinScriptTransportRejectsUnusableTemporaryDirectory(t *testing.T) {
	root := t.TempDir()
	notDirectory := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(notDirectory, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", notDirectory)
	called := false
	path, err := writeKWinScript(func(f *os.File) (int, error) {
		called = true
		return f.WriteString("callDBus('untrusted');")
	})
	if err == nil || !strings.Contains(err.Error(), "temp file") || path != "" {
		t.Fatalf("unusable temp storage returned path %q, err %v", path, err)
	}
	if called {
		t.Fatal("script builder ran without private temporary storage")
	}
	data, err := os.ReadFile(notDirectory)
	if err != nil || string(data) != "unchanged" {
		t.Fatalf("unusable storage altered: contents %q, error %v", data, err)
	}
}

// The written file must contain only the generated JS and remain private; it
// is later loaded by the privileged KWin scripting D-Bus interface.
func TestKWinScriptTransportWritesPrivateExactContent(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	want := `callDBus(':1.42', '/', 'org.kde.pflist123_456', 'ReportWindows', 'sample');`
	path, err := writeKWinScript(func(f *os.File) (int, error) { return f.WriteString(want) })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("script permissions = %o, want 0600", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("script bytes = %q err=%v, want %q", data, err, want)
	}
}

func TestParseKWinWindowListPreservesWindowIDs(t *testing.T) {
	data := `[ {"id":"42","title":"Window One\twith tab","app_id":"org.app.one","class":"AppOne","pid":101,"x":10,"y":20,"width":300.5,"height":400},
{"id":"0x2b","title":"Window Two","app_id":"org.app.two","class":"AppTwo","pid":202,"x":30.9,"y":40,"width":500,"height":600.1},
{"id":"{bfe19e8e-18f4-4d48}","title":"Window Three","app_id":"org.app.three","class":"AppThree","pid":303,"x":1,"y":2,"width":3,"height":4} ]`

	got, err := parseKWinWindowList(data)
	if err != nil {
		t.Fatalf("parseKWinWindowList: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("parseKWinWindowList len = %d, want 3", len(got))
	}
	if got[0].ID != 42 {
		t.Fatalf("first ID = %d, want 42", got[0].ID)
	}
	if got[0].Title != "Window One\twith tab" || got[0].AppID != "org.app.one" || got[0].Class != "AppOne" || got[0].PID != 101 {
		t.Fatalf("first window = %+v", got[0])
	}
	if got[0].W != 300 || got[0].H != 400 {
		t.Fatalf("first geometry = %dx%d, want 300x400", got[0].W, got[0].H)
	}
	if got[1].ID != 0x2b {
		t.Fatalf("second ID = %d, want %d", got[1].ID, 0x2b)
	}
	if got[1].X != 30 || got[1].H != 600 {
		t.Fatalf("second geometry = %+v", got[1])
	}
	if got[2].NativeID != "{bfe19e8e-18f4-4d48}" ||
		got[2].StableID() != "{bfe19e8e-18f4-4d48}" {
		t.Fatalf("third stable ID = %q", got[2].StableID())
	}
}

func TestParseKWinWindowListRejectsMalformedJSON(t *testing.T) {
	if _, err := parseKWinWindowList("not-json"); err == nil {
		t.Fatal("parseKWinWindowList accepted malformed JSON")
	}
}

func TestParseKWinWindowListRejectsInvalidGeometry(t *testing.T) {
	for _, data := range []string{
		`[{"id":"1","width":1e20,"height":10}]`,
		`[{"id":"1","width":-1,"height":10}]`,
	} {
		if _, err := parseKWinWindowList(data); err == nil {
			t.Fatalf("parseKWinWindowList accepted invalid geometry %s", data)
		}
	}
}

func TestParseKWinWindowListUsesJSONEscaping(t *testing.T) {
	data, err := json.Marshal([]kwinWindowRow{{ID: "17", Title: "line 1\nline 2", AppID: "org.example"}})
	if err != nil {
		t.Fatalf("marshal test row: %v", err)
	}
	got, err := parseKWinWindowList(string(data))
	if err != nil {
		t.Fatalf("parseKWinWindowList: %v", err)
	}
	if len(got) != 1 || got[0].Title != "line 1\nline 2" {
		t.Fatalf("parsed windows = %#v, want preserved title", got)
	}
}

func TestKWinRunScriptCanceledContextShortCircuits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	called := false
	_, err := (&KWinScriptManager{}).runScript(ctx, func(string, string) string {
		called = true
		return ""
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runScript error = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("runScript called buildJS after context cancellation")
	}
}

func TestKWinRunScriptRequiresInitializedBackend(t *testing.T) {
	_, err := (&KWinScriptManager{}).runScript(context.Background(), func(string, string) string { return "" })
	if err == nil || err.Error() != "window/kwinscript: backend not initialised" {
		t.Fatalf("runScript error = %v, want backend not initialised", err)
	}
}

func TestKWinResultContextPreservesPolicyDeadline(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	waitCtx, waitCancel := kwinResultContext(ctx)
	defer waitCancel()
	got, ok := waitCtx.Deadline()
	if !ok || !got.Equal(deadline) {
		t.Fatalf("KWin callback deadline = %v, present=%v, want caller policy deadline %v", got, ok, deadline)
	}
}

func TestWaitForKWinResultPreservesCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := waitForKWinResult(ctx, &pfReceiver{ch: make(chan string)}, 7)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForKWinResult error = %v, want context.Canceled", err)
	}
}

type syntheticKWinScriptService struct {
	busAddress              string // private D-Bus used by synthetic runtime acceptance tests
	conn                    *dbus.Conn
	mu                      sync.Mutex
	callbackDestination     string
	callbackInterface       string
	plugin                  string
	response                string
	listOverride            string // test-only synthetic provider reply for multi-window iteration
	refreshSelection        func(string) string
	actionOverride          string // test-only script action reply
	loadCount               int
	startCount              int
	unloadCount             int
	unloadedPlugin          string
	loadedPath              string
	loadedScript            string
	noCallback              bool
	failLoad                bool
	afterLoad               func()
	failStart               bool
	replaceLoadedScriptPath bool
	closeClientConnOnStart  *dbus.Conn
}

var syntheticKWinCallback = regexp.MustCompile(`callDBus\(['"](:[0-9]+\.[0-9]+)['"],\s*'/',\s*['"](org\.kde\.pflist[0-9]+_[0-9]+)['"]`)

func (s *syntheticKWinScriptService) Introspect() (string, *dbus.Error) {
	return "<node><interface name=\"" + kwinScriptIface + "\" /></node>", nil
}
func (s *syntheticKWinScriptService) LoadScript(path, plugin string) (int32, *dbus.Error) {
	s.mu.Lock()
	failLoad := s.failLoad
	s.mu.Unlock()
	if failLoad {
		return 0, dbus.MakeFailedError(errors.New("synthetic script registration denied"))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, dbus.MakeFailedError(err)
	}
	s.mu.Lock()
	replaceLoadedScriptPath := s.replaceLoadedScriptPath
	s.mu.Unlock()
	if replaceLoadedScriptPath {
		if err := os.Remove(path); err != nil {
			return 0, dbus.MakeFailedError(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			return 0, dbus.MakeFailedError(err)
		}
		if err := os.WriteFile(filepath.Join(path, "held"), nil, 0o600); err != nil {
			return 0, dbus.MakeFailedError(err)
		}
	}
	callback := syntheticKWinCallback.FindStringSubmatch(string(data))
	if callback == nil {
		return 0, dbus.MakeFailedError(errors.New("missing callback service in script"))
	}
	var response string
	switch {
	case strings.Contains(string(data), "JSON.stringify(rows)"):
		response = `[{"id":"7","title":"Editor","app_id":"editor","class":"Editor","pid":33,"x":-100,"y":20,"width":700,"height":480,"active":true}]`
		if s.listOverride != "" {
			response = s.listOverride
		}
	case strings.Contains(string(data), "JSON.stringify(items)"):
		response = `[{"id":"desktop-1","name":"Work","position":1,"current":true},{"id":"desktop-2","name":"Personal","position":2,"current":false}]`
		if s.listOverride != "" {
			response = s.listOverride
		}
	case strings.Contains(string(data), "JSON.stringify({x:Number(p.x)"):
		response = `{"x":0,"y":0}`
		if s.listOverride != "" {
			response = s.listOverride
		}
	case strings.Contains(string(data), "w ? w.caption"):
		response = "Editor"
	default:
		response = kwinScriptFoundResult
		if s.actionOverride != "" {
			response = s.actionOverride
		}
	}
	s.mu.Lock()
	s.callbackDestination, s.callbackInterface = callback[1], callback[2]
	s.plugin = plugin
	s.response = response
	s.loadCount++
	s.loadedPath = path
	s.loadedScript = string(data)
	afterLoad := s.afterLoad
	s.mu.Unlock()
	if afterLoad != nil {
		afterLoad()
	}
	return 12, nil
}
func (s *syntheticKWinScriptService) Start() *dbus.Error {
	s.mu.Lock()
	destination, iface := s.callbackDestination, s.callbackInterface
	response, skip, failStart := s.response, s.noCallback, s.failStart
	refreshSelection := s.refreshSelection
	closeClientConn := s.closeClientConnOnStart
	s.startCount++
	s.mu.Unlock()
	if failStart {
		return dbus.MakeFailedError(errors.New("synthetic script execution denied"))
	}
	if closeClientConn != nil {
		_ = closeClientConn.Close()
		return nil
	}
	if !skip {
		go func() {
			callback := s.conn.Object(destination, "/")
			if refreshSelection != nil {
				var ids string
				if err := callback.Call(iface+".SelectWindows", 0, response).Store(&ids); err != nil {
					return
				}
				response = refreshSelection(ids)
			}
			_ = callback.Call(iface+".ReportWindows", 0, response).Err
		}()
	}
	return nil
}
func (s *syntheticKWinScriptService) UnloadScript(plugin string) *dbus.Error {
	s.mu.Lock()
	s.unloadCount++
	s.unloadedPlugin = plugin
	s.mu.Unlock()
	return nil
}
func newSyntheticKWinManager(t *testing.T) (*KWinScriptManager, *syntheticKWinScriptService) {
	t.Helper()
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("dbus-daemon missing")
	}
	dir := testutil.ShortSocketDir(t)
	addr := "unix:path=" + filepath.Join(dir, "bus")
	daemon := exec.Command("dbus-daemon", "--session", "--nofork", "--address="+addr)
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _ = daemon.Wait() })
	var service *dbus.Conn
	var err error
	for i := 0; i < 100; i++ {
		service, err = dbusutil.SessionBusAddressContext(context.Background(), addr)
		if err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	reply, err := service.RequestName(kwinScriptSvc, dbus.NameFlagDoNotQueue)
	if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("own fake KWin service: %v %v", reply, err)
	}
	provider := &syntheticKWinScriptService{conn: service, busAddress: addr}
	if lintShadow111 := service.ExportWithMap(provider, map[string]string{
		"LoadScript":   "loadScript",
		"Start":        "start",
		"UnloadScript": "unloadScript",
	}, kwinScriptPath, kwinScriptIface); lintShadow111 != nil {
		t.Fatal(lintShadow111)
	}
	if lintShadow118 := service.Export(provider, kwinScriptPath, "org.freedesktop.DBus.Introspectable"); lintShadow118 != nil {
		t.Fatal(lintShadow118)
	}
	manager, err := NewKWinScriptManagerForBusContext(context.Background(), addr)
	if err != nil {
		t.Fatalf("KWin script manager constructor: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager, provider
}

func TestSyntheticKWinScriptRefreshWindowSelection(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	provider.mu.Lock()
	provider.refreshSelection = func(ids string) string {
		if ids != `{"#7":true}` {
			return `[{"id":"unexpected"}]`
		}
		return `[{"id":"7","title":"Updated","app_id":"editor","class":"Editor","pid":33}]`
	}
	provider.mu.Unlock()
	wins, err := manager.RefreshWindowSelection(t.Context(), false, func(infos []Info) ([]string, error) {
		if len(infos) != 1 || infos[0].Title != "Editor" || infos[0].KWinOwner != provider.conn.Names()[0] {
			return nil, fmt.Errorf("unexpected discovery: %+v", infos)
		}
		return []string{infos[0].NativeID}, nil
	})
	if err != nil || len(wins) != 1 || wins[0].Title != "Updated" || wins[0].KWinOwner != provider.conn.Names()[0] {
		t.Fatalf("unexpected refreshed windows: %+v, error: %v", wins, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.loadCount != 1 || provider.startCount != 1 || provider.unloadCount != 1 {
		t.Fatalf("expected one script lifetime, got load=%d start=%d unload=%d", provider.loadCount, provider.startCount, provider.unloadCount)
	}
}

func TestKWinScriptSelectionChecksSenderAndPhase(t *testing.T) {
	receiver := &pfReceiver{
		ch:    make(chan string, 1),
		owner: ":1.1",
		selection: &kwinScriptSelection{choose: func(_, _ string) (string, error) {
			return `{"#7":true}`, nil
		}},
	}
	if _, err := receiver.SelectWindows(":1.2", "[]"); err == nil {
		t.Fatal("discovery accepted a different D-Bus sender")
	}
	if err := receiver.ReportWindows(":1.1", "[]"); err == nil {
		t.Fatal("refresh was accepted before discovery")
	}
	if _, err := receiver.SelectWindows(":1.1", "[]"); err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.SelectWindows(":1.1", "[]"); err == nil {
		t.Fatal("duplicate discovery was accepted")
	}
	if err := receiver.ReportWindows(":1.2", "[]"); err == nil {
		t.Fatal("refresh accepted a different D-Bus sender")
	}
	if err := receiver.ReportWindows(":1.1", "[]"); err != nil {
		t.Fatal(err)
	}
}

func TestSyntheticKWinScriptCanceledSelectionUnloads(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	provider.mu.Lock()
	provider.refreshSelection = func(string) string { return "[]" }
	provider.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	wins, err := manager.RefreshWindowSelection(ctx, false, func([]Info) ([]string, error) {
		cancel()
		return []string{"7"}, nil
	})
	if !errors.Is(err, context.Canceled) || wins != nil {
		t.Fatalf("canceled selection returned %+v, %v", wins, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.loadCount != 1 || provider.unloadCount != 1 || provider.plugin != provider.unloadedPlugin {
		t.Fatalf("canceled selection did not unload its script: %d loads, %d unloads", provider.loadCount, provider.unloadCount)
	}
}

func TestSyntheticKWinScriptListTitleAndCleanup(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wins, err := manager.List(ctx)
	if err != nil || len(wins) != 1 || wins[0].NativeID != "7" || wins[0].Title != "Editor" || wins[0].X != -100 {
		t.Fatalf("KWin window listing %v err=%v", wins, err)
	}
	name, err := manager.ActiveTitle(ctx)
	if err != nil || name != "Editor" {
		t.Fatalf("active title=%q, %v", name, err)
	}
	provider.mu.Lock()
	loads, starts, unloads, path := provider.loadCount, provider.startCount, provider.unloadCount, provider.loadedPath
	provider.mu.Unlock()
	if loads != 2 || starts != 2 || unloads != 2 {
		t.Fatalf("leaked scripts: load=%d start=%d unload=%d", loads, starts, unloads)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary compositor script not removed: %v", err)
	}
}

func TestSyntheticKWinScriptListByIDsUsesOneAuthenticatedRead(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	provider.mu.Lock()
	provider.listOverride = `[{"id":"17","pid":123},{"id":"7","pid":456}]`
	provider.mu.Unlock()

	wins, err := manager.ListByIDs(t.Context(), []string{"7", "17", "missing"})
	if err != nil || len(wins) != 2 || wins[0].NativeID != "17" || wins[1].NativeID != "7" ||
		wins[0].KWinOwner == "" || wins[0].KWinOwner != wins[1].KWinOwner {
		t.Fatalf("selected snapshot = %v, %v", wins, err)
	}
	provider.mu.Lock()
	loads, starts, unloads, script := provider.loadCount, provider.startCount, provider.unloadCount, provider.loadedScript
	provider.mu.Unlock()
	if loads != 1 || starts != 1 || unloads != 1 ||
		!strings.Contains(script, `var target = {"#17":true,"#7":true,"#missing":true};`) {
		t.Fatalf("expected one selected snapshot, got %d/%d/%d", loads, starts, unloads)
	}
	if wins, err := manager.ListByIDs(t.Context(), []string{"7"}); err == nil || wins != nil {
		t.Fatalf("accepted an unrequested window: %v, %v", wins, err)
	}
}

func TestSyntheticKWinScriptActionsUseStableID(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	actions := []struct {
		name string
		run  func() error
	}{
		{"activate", func() error { return manager.ActivateByID(ctx, "7") }},
		{"move", func() error { return manager.MoveByID(ctx, "7", -500, 25) }},
		{"resize", func() error { return manager.ResizeByID(ctx, "7", 800, 600) }},
		{"close", func() error { return manager.CloseWindowByID(ctx, "7") }},
		{"minimize", func() error { return manager.MinimizeByID(ctx, "7") }},
		{"maximize", func() error { return manager.MaximizeByID(ctx, "7") }},
		{"restore", func() error { return manager.RestoreByID(ctx, "7") }},
	}
	for _, a := range actions {
		if err := a.run(); err != nil {
			t.Fatalf("KWin %s: %v", a.name, err)
		}
	}
	provider.mu.Lock()
	count, unloaded := provider.loadCount, provider.unloadCount
	provider.mu.Unlock()
	if count != len(actions) || unloaded != len(actions) {
		t.Fatalf("script lifecycle %d loaded, %d unloaded", count, unloaded)
	}
}

func TestSyntheticKWinScriptCancelledCallbackCleansLoadedScripts(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	provider.mu.Lock()
	provider.noCallback = true
	provider.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := manager.ActiveTitle(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing callback should time out: %v", err)
	}
	provider.mu.Lock()
	loaded, unloaded := provider.loadCount, provider.unloadCount
	provider.mu.Unlock()
	if loaded != 1 || unloaded != 1 {
		t.Fatalf("canceled script leaked: load=%d unload=%d", loaded, unloaded)
	}
}

func TestKWinGeometryRejectsInvalidSizeBeforeLoadingScripts(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	if err := manager.ResizeByID(context.Background(), "42", 600, -1); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("negative-height resize = %v", err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.loadCount != 0 {
		t.Errorf("invalid geometry loaded %d KWin scripts", provider.loadCount)
	}
}

func TestKWinCloseRejectsUnrecognizedActionReply(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	provider.mu.Lock()
	provider.actionOverride = "unexpected callback"
	provider.mu.Unlock()
	err := manager.CloseWindowByID(context.Background(), "7")
	if err == nil || errors.Is(err, ErrWindowNotFound) || !strings.Contains(err.Error(), "unexpected action result") {
		t.Fatalf("invalid KWin close reply = %v, want a protocol error", err)
	}
}

func TestKWinSyncReportsMissingScriptingService(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := manager.Sync(ctx); err != nil {
		t.Fatalf("available KWin Scripting: %v", err)
	}
	if _, err := provider.conn.ReleaseName(kwinScriptSvc); err != nil {
		t.Fatal(err)
	}
	if err := manager.Sync(ctx); err == nil || !strings.Contains(err.Error(), "KWin Scripting") {
		t.Fatalf("sync after KWin release = %v", err)
	}
}

func TestSyntheticKWinCloseReturnsAuthenticatedOwner(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const id = "{a0123456-1234-5678-9abc-0123456789ab}"
	const row = `[{"id":"{a0123456-1234-5678-9abc-0123456789ab}","title":"Editor","app_id":"editor","class":"Editor","pid":33,"x":10,"y":20,"width":700,"height":480,"active":true}]`
	provider.listOverride = row
	closed, err := manager.RequestCloseByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	current, err := manager.InfoByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if closed.StableID() != id || closed.KWinOwner == "" || closed.KWinOwner != current.KWinOwner {
		t.Fatalf("close returned incomplete identity: close=%+v current=%+v", closed, current)
	}
	// A compositor restart must produce a different authenticated owner,
	// even if it reports the same UUID, process and application identity.
	if _, err := provider.conn.ReleaseName(kwinScriptSvc); err != nil {
		t.Fatal(err)
	}
	replacement, err := dbusutil.SessionBusAddressContext(ctx, provider.busAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if reply, err := replacement.RequestName(kwinScriptSvc, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("own replacement service: %v %v", reply, err)
	}
	next := &syntheticKWinScriptService{conn: replacement, listOverride: row}
	if err := replacement.ExportWithMap(next, map[string]string{
		"LoadScript": "loadScript", "Start": "start", "UnloadScript": "unloadScript",
	}, kwinScriptPath, kwinScriptIface); err != nil {
		t.Fatal(err)
	}
	refreshed, err := manager.InfoByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.StableID() != closed.StableID() || refreshed.KWinOwner == "" || refreshed.KWinOwner == closed.KWinOwner {
		t.Fatalf("replacement identity not distinguished: close=%+v replacement=%+v", closed, refreshed)
	}
	next.mu.Lock()
	beforeLoads := next.loadCount
	next.mu.Unlock()
	for _, op := range []struct {
		name string
		run  func(context.Context, Info) (bool, error)
	}{
		{"activate", manager.ActivateMatchingWindow},
		{"close", manager.CloseMatchingWindow},
		{"move", func(ctx context.Context, expected Info) (bool, error) {
			return manager.MoveMatchingWindow(ctx, expected, 120, 180)
		}},
		{"resize", func(ctx context.Context, expected Info) (bool, error) {
			return manager.ResizeMatchingWindow(ctx, expected, 400, 300)
		}},
	} {
		matched, err := op.run(ctx, closed)
		if matched || err != nil {
			t.Errorf("%s stale compositor identity: matched=%v err=%v", op.name, matched, err)
		}
	}
	next.mu.Lock()
	afterLoads := next.loadCount
	next.mu.Unlock()
	if afterLoads != beforeLoads {
		t.Fatalf("stale handles loaded %d mutation scripts on replacement compositor", afterLoads-beforeLoads)
	}
}

func TestSyntheticKWinGeometryChecksIdentityBeforeMutation(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	expected := Info{NativeID: "7", PID: 33, AppID: "editor", Class: "Editor", KWinOwner: provider.conn.Names()[0]}
	provider.mu.Lock()
	provider.actionOverride = kwinScriptIdentityChangedResult
	provider.mu.Unlock()
	for _, tc := range []struct {
		name, action string
		run          func() (bool, error)
	}{
		{"move", "w.frameGeometry = {x: 120, y: 180,", func() (bool, error) {
			return manager.MoveMatchingWindow(t.Context(), expected, 120, 180)
		}},
		{"resize", "width: 400, height: 300", func() (bool, error) {
			return manager.ResizeMatchingWindow(t.Context(), expected, 400, 300)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if matched, err := tc.run(); matched || err != nil {
				t.Fatalf("changed identity acknowledged: matched=%v err=%v", matched, err)
			}
			provider.mu.Lock()
			script := provider.loadedScript
			provider.mu.Unlock()
			check := strings.Index(script, `(Number(w.pid) || 0) !== 33 || String(w.resourceName || '') !== "editor"`)
			class := strings.Index(script, `String(w.resourceClass || '') !== "Editor"`)
			mutation := strings.Index(script, tc.action)
			if check < 0 || class <= check || mutation <= class {
				t.Fatal("the stable identity validation must precede the frame change")
			}
		})
	}
}

func TestObservedKWinCloseAfterInitialGrace(t *testing.T) {
	const id = "{79b0315b-113d-4666-91cb-416fcaac5c9c}"
	manager, provider := newSyntheticKWinManager(t)
	manager.desktopOwner = provider.conn.Names()[0]
	provider.mu.Lock()
	provider.listOverride = kwinObservingClose + `[{"id":"` + id + `","pid":33}]`
	provider.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	// Deliver removal during the first live lookup. The original script must
	// still be listening and the reply itself must describe the correct ID.
	err := provider.conn.ExportMethodTable(map[string]any{
		"getWindowInfo": func(requested string) (map[string]dbus.Variant, *dbus.Error) {
			provider.mu.Lock()
			dest, iface := provider.callbackDestination, provider.callbackInterface
			provider.mu.Unlock()
			callback := provider.conn.Object(dest, "/")
			if callErr := callback.CallWithContext(ctx, iface+".ReportWindowClosed", 0, requested).Err; callErr != nil {
				return nil, dbus.MakeFailedError(callErr)
			}
			return map[string]dbus.Variant{"uuid": dbus.MakeVariant(requested), "type": dbus.MakeVariant(int32(0))}, nil
		},
	}, "/KWin", "org.kde.KWin")
	if err != nil {
		t.Fatal(err)
	}
	observed := contextutil.WithKWinCloseVerificationStart(ctx, func() time.Time { return time.Now().Add(time.Second) })
	info, verified, err := manager.RequestAndObserveCloseByID(observed, id)
	if err != nil || !verified || info.StableID() != id || info.PID != 33 {
		t.Fatalf("late removal = %+v, %t, %v", info, verified, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.loadCount != 1 || provider.unloadCount != 1 {
		t.Fatalf("close loaded %d scripts and unloaded %d", provider.loadCount, provider.unloadCount)
	}
}

func TestObservedKWinCloseKeepsIdentityAndVerification(t *testing.T) {
	manager, provider := newSyntheticKWinManager(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	observed := contextutil.WithKWinCloseVerificationStart(ctx, time.Now)
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		compact   bool
		observing bool
	}{
		{"library", observed, false, true},
		{"request only", contextutil.WithProcessExit(ctx), false, false},
		{"identity without exit", contextutil.WithKWinMutationIdentity(ctx), false, false},
		{"CLI request", contextutil.WithKWinMutationIdentity(contextutil.WithProcessExit(ctx)), true, false},
		{"verified CLI", contextutil.WithProcessExit(observed), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, verified, err := manager.RequestAndObserveCloseByID(tc.ctx, "7")
			if err != nil || verified || info.StableID() != "7" || info.PID != 33 || info.KWinOwner == "" {
				t.Fatalf("close without removal event = %+v, %t, %v", info, verified, err)
			}
			provider.mu.Lock()
			script := provider.loadedScript
			provider.mu.Unlock()
			if !strings.Contains(script, kwinWindowIdentity) || !strings.Contains(script, kwinSelectedWindowChecks) || !strings.Contains(script, kwinCloseAction) {
				t.Fatal("missing target identity, validation or close request")
			}
			if strings.Contains(script, kwinWindowLoop) == tc.compact || strings.Contains(script, kwinWindowMembership) == tc.compact ||
				strings.Contains(script, kwinWindowState) == tc.compact {
				t.Fatal("incorrect inventory fields for close")
			}
			if strings.Contains(script, "ReportWindowClosed") != tc.observing || strings.Contains(script, "workspace.windowRemoved") != tc.observing {
				t.Fatal("incorrect observation hooks for close")
			}
		})
	}
}

func TestKWinGeometryRequestsPreserveUnchangedFrameComponents(t *testing.T) {
	for _, tc := range []struct{ name, got, want string }{
		{"move", kwinMoveAction(23, -10), "x: 23, y: -10, width: g.width, height: g.height"},
		{"resize", kwinResizeAction(300, 200), "x: g.x, y: g.y, width: 300, height: 200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.got, tc.want) || strings.Contains(tc.got, "Math.round") {
				t.Fatalf("geometry mutation does not preserve unchanged components: %s", tc.got)
			}
		})
	}
}
