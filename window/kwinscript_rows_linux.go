package window

import (
	"encoding/json/jsontext"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// A bounded snapshot can lend its unescaped strings to the result without
// keeping an arbitrarily large inventory alive through a single field.
const kwinSnapshotViewLimit = 32 << 10
const kwinInlineRows = 8

// Keep at most one workspace for larger inventories.
type kwinSnapshotReader struct {
	rows []kwinWindowRow
	seen map[string]struct{}
}

var idleKWinSnapshotReader atomic.Pointer[kwinSnapshotReader]

// Handle the fields emitted by the script. Leave other representations
// and errors to encoding/json, including its handling of names and nulls.
func decodeKWinRows(data string, capacity int, dst []Info) ([]Info, error) {
	if capacity < kwinInlineRows {
		var inline [kwinInlineRows]kwinWindowRow
		rows, ok := readKWinRows(data, inline[:0])
		if !ok {
			return parseKWinJSON(data, nil)
		}
		return validateKWinWindowRows(rows, nil, dst)
	}
	reader := idleKWinSnapshotReader.Swap(nil)
	if reader == nil {
		reader = new(kwinSnapshotReader)
	}
	if cap(reader.rows) < capacity {
		reader.rows = make([]kwinWindowRow, 0, capacity)
	}
	rows, ok := readKWinRows(data, reader.rows[:0])
	if !ok {
		// The scalar reader may have written partial rows before it
		// encountered an extension. Reuse only cleared storage.
		clear(reader.rows[:cap(reader.rows)])
		return parseKWinJSON(data, reader.rows[:0])
	}
	if len(rows) > 8 && reader.seen == nil {
		reader.seen = make(map[string]struct{}, len(rows))
	}
	infos, err := validateKWinWindowRows(rows, reader.seen, dst)
	if cap(rows) <= 192 {
		// Drop all references to snapshots before publishing the reader.
		clear(rows)
		clear(reader.seen)
		reader.rows = rows[:0]
	} else {
		reader.rows = nil
		reader.seen = nil
	}
	idleKWinSnapshotReader.CompareAndSwap(nil, reader)
	return infos, err
}

// Accept just the arrays of scalar properties emitted by the script.
// Any other spelling or shape restarts with encoding/json on the original input.
func readKWinRows(data string, rows []kwinWindowRow) ([]kwinWindowRow, bool) {
	data = trimKWinSpace(data)
	if len(data) < 2 || data[0] != '[' || data[len(data)-1] != ']' {
		return nil, false
	}
	data = trimKWinSpace(data[1 : len(data)-1])
	if data == "" {
		return rows, true
	}
	for {
		if len(data) == 0 || data[0] != '{' {
			return nil, false
		}
		var row kwinWindowRow
		tail, ok := row.readObject(data[1:])
		if !ok {
			return nil, false
		}
		rows = append(rows, row)
		tail = trimKWinSpace(tail)
		if len(tail) == 0 {
			return rows, true
		}
		if tail[0] != ',' {
			return nil, false
		}
		data = trimKWinSpace(tail[1:])
	}
}

// KWin sends compact JSON. Skip only JSON whitespace around separators
// when another producer adds indentation.
func trimKWinSpace(s string) string {
	if len(s) > 0 && (s[0] <= ' ' || s[len(s)-1] <= ' ') {
		return strings.Trim(s, " \t\r\n")
	}
	return s
}

func (w *kwinWindowRow) readObject(data string) (string, bool) {
	for {
		key, tail, ok := strings.Cut(data, ":")
		if !ok {
			return "", false
		}
		key = trimKWinSpace(key)
		tail = trimKWinSpace(tail)
		var value, rest string
		if key == `"client_geometry"` {
			value, rest = kwinClientTuple(tail)
		} else {
			value, rest = kwinScalar(tail)
		}
		if len(rest) == 0 || !w.readField(key, value) {
			return "", false
		}
		switch rest[0] {
		case '}':
			return rest[1:], true
		case ',':
			data = rest[1:]
		default:
			return "", false
		}
	}
}

func kwinClientTuple(s string) (string, string) {
	end := strings.IndexByte(s, ']')
	if end < 0 || s[0] != '[' {
		return "", ""
	}
	return s[1:end], trimKWinSpace(s[end+1:])
}

func readKWinClientTuple(tuple string, dst *kwinClientGeometry) bool {
	for i := range dst {
		value, rest, more := strings.Cut(tuple, ",")
		number, ok := kwinNumber(trimKWinSpace(value))
		if !ok || more != (i < len(dst)-1) {
			return false
		}
		dst[i], tuple = number, rest
	}
	return true
}

// kwinScalar separates a single value from its delimiter. The field
// decoder validates the entire value, including escapes and UTF-8.
func kwinScalar(s string) (string, string) {
	if len(s) == 0 {
		return "", ""
	}
	if s[0] != '"' {
		for i := 0; i < len(s); i++ {
			if s[i] == ',' || s[i] == '}' {
				return trimKWinSpace(s[:i]), s[i:]
			}
		}
		return "", ""
	}
	for i := 1; i < len(s); i++ {
		if s[i] < 0x20 {
			return "", ""
		}
		switch s[i] {
		case '"':
			return s[:i+1], trimKWinSpace(s[i+1:])
		case '\\':
			i++
		}
	}
	return "", ""
}

func kwinText(value string) (string, bool) {
	if len(value) < 2 || value[0] != '"' {
		return "", false
	}
	if strings.IndexByte(value, '\\') < 0 {
		return value[1 : len(value)-1], utf8.ValidString(value)
	}
	var scratch [128]byte
	raw, err := jsontext.AppendUnquote(scratch[:0], value)
	return string(raw), err == nil
}

func kwinFlag(s string) (bool, bool) { return s == "true", s == "true" || s == "false" }

// KWin reports pixel bounds as integers or fixed point decimals.
func kwinNumber(s string) (float64, bool) {
	magnitude, _ := strings.CutPrefix(s, "-")
	whole, fraction, decimal := strings.Cut(magnitude, ".")
	if !kwinDigits(whole) || len(whole) > 1 && whole[0] == '0' || decimal && !kwinDigits(fraction) {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	return v, err == nil
}

func kwinDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func kwinPID(s string) (int32, bool) {
	if len(s) > 1 && s[0] == '0' {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 31)
	return int32(v), err == nil
}

//nolint:gocyclo // Each property selects one scalar destination.
func (w *kwinWindowRow) readField(key, value string) bool {
	var ok bool
	switch key {
	case `"id"`:
		w.ID, ok = kwinText(value)
	case `"title"`:
		w.Title, ok = kwinText(value)
	case `"app_id"`:
		w.AppID, ok = kwinText(value)
	case `"class"`:
		w.Class, ok = kwinText(value)
	case `"pid"`:
		w.PID, ok = kwinPID(value)
	case `"x"`:
		w.X, ok = kwinNumber(value)
		w.observedX = ok
	case `"y"`:
		w.Y, ok = kwinNumber(value)
		w.observedY = ok
	case `"width"`:
		w.Width, ok = kwinNumber(value)
	case `"height"`:
		w.Height, ok = kwinNumber(value)
	case `"client_geometry"`:
		ok = readKWinClientTuple(value, &w.Client)
	case `"active"`:
		w.Active, ok = kwinFlag(value)
	case `"minimized"`:
		w.Minimized, ok = kwinFlag(value)
	case `"maximized"`:
		w.Maximized, ok = kwinFlag(value)
	case `"fullscreen"`:
		w.Fullscreen, ok = kwinFlag(value)
	case `"keep_above"`:
		w.KeepAbove, ok = kwinFlag(value)
	case `"keep_below"`:
		w.KeepBelow, ok = kwinFlag(value)
	case `"shaded"`:
		w.Shaded, ok = kwinFlag(value)
	case `"shadeable"`:
		w.Shadeable, ok = kwinFlag(value)
	case `"on_all_desktops"`:
		w.OnAllDesktops, ok = kwinFlag(value)
	case `"desktop_ids"`:
		w.DesktopIDs, ok = kwinText(value)
	case `"tiled"`:
		w.Tiled, ok = kwinFlag(value)
	case `"visibility"`:
		w.Visibility, ok = kwinText(value)
	case `"frame_capture_eligible"`:
		w.KWinFrameCaptureEligible, ok = kwinFlag(value)
	}
	return ok
}
