package window

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
)

// Most fields in GET_TREE describe rendering and layout. Validate those
// values without mapping their names to Go struct fields. Keep one inactive
// reader, with no reference to titles, app IDs, or the original frame.
type swayTreeReader struct {
	jsontext.Decoder
	buf     bytes.Buffer
	strings [32]string
	block   strings.Builder
}

var idleSwayTreeReader atomic.Pointer[swayTreeReader]

func readSwaySnapshot(data []byte, root *swayNode) bool {
	d := idleSwayTreeReader.Swap(nil)
	if d == nil {
		d = new(swayTreeReader)
	}
	d.buf = *bytes.NewBuffer(data)
	d.Reset(&d.buf, jsontext.AllowDuplicateNames(true))
	if !d.node(root) {
		return false
	}
	_, err := d.ReadToken()
	d.buf = bytes.Buffer{}
	clear(d.strings[:])
	d.block.Reset()
	d.Reset(&d.buf)
	idleSwayTreeReader.CompareAndSwap(nil, d)
	return errors.Is(err, io.EOF)
}

func (d *swayTreeReader) take(kind jsontext.Kind) bool {
	v, err := d.ReadToken()
	return err == nil && v.Kind() == kind
}

func (d *swayTreeReader) node(n *swayNode) bool {
	if !d.take('{') {
		return false
	}
	for d.PeekKind() == '"' {
		k, err := d.ReadValue()
		if err != nil || !d.field(n, k) {
			return false
		}
	}
	return d.take('}')
}

func (d *swayTreeReader) field(n *swayNode, key jsontext.Value) bool {
	switch string(key) {
	case `"id"`:
		return d.number(&n.ID)
	case `"pid"`:
		return d.number(&n.PID)
	case `"name"`:
		return d.text(&n.Name)
	case `"type"`:
		return d.text(&n.Type)
	case `"foreign_toplevel_identifier"`:
		return d.text(&n.Toplevel)
	case `"app_id"`:
		return d.text(&n.AppID)
	case `"nodes"`, `"floating_nodes"`:
		return d.children(n, key)
	case `"window_properties"`:
		return d.properties(n)
	case `"focused"`:
		return d.focus(n)
	case `"visible"`:
		return d.visibility(n)
	case `"window"`:
		return d.windowID(n)
	case `"fullscreen_mode"`:
		return d.integer(&n.Fullscreen)
	default:
		return d.geometryField(n, key)
	}
}

func (d *swayTreeReader) geometryField(n *swayNode, key jsontext.Value) bool {
	switch string(key) {
	case `"rect"`:
		return d.rectangle(&n.Rect)
	case `"deco_rect"`:
		return d.rectangle(&n.Decoration)
	case `"window_rect"`:
		return d.rectangle(&n.WindowRect)
	default:
		return d.unknown(key)
	}
}

func (d *swayTreeReader) visibility(n *swayNode) bool {
	token, err := d.ReadToken()
	if err != nil {
		return false
	}
	switch token.Kind() {
	case 't':
		n.Visible = swayVisible
	case 'f':
		n.Visible = swayHidden
	case 'n':
		n.Visible = ""
	default:
		return false
	}
	return true
}

// Legacy name matching also accepts case variants and escapes. Only skip
// names that cannot be an alternative spelling of a field we read.
func (d *swayTreeReader) unknown(key jsontext.Value) bool {
	for _, b := range key {
		if b == '\\' || b >= 128 || b >= 'A' && b <= 'Z' {
			return false
		}
	}
	_, err := d.ReadValue()
	return err == nil
}

func (d *swayTreeReader) number(dst *int64) bool {
	v, err := d.ReadValue()
	if err != nil {
		return false
	}
	if v.Kind() == 'n' {
		return true
	}
	*dst, err = strconv.ParseInt(string(v), 10, 64)
	return err == nil
}

func (d *swayTreeReader) integer(dst *int) bool {
	v, err := d.ReadValue()
	if err != nil {
		return false
	}
	if v.Kind() == 'n' {
		return true
	}
	*dst, err = strconv.Atoi(string(v))
	return err == nil
}

func (d *swayTreeReader) children(n *swayNode, key jsontext.Value) bool {
	children := &n.Nodes
	if string(key) == `"floating_nodes"` {
		children = &n.FloatingNodes
	}
	// Let encoding/json merge repeated nonempty arrays. A normal refresh
	// starts with cleared nodes and may retain their existing backing arrays.
	if len(*children) != 0 || !d.take('[') {
		return false
	}
	a := *children
	if a == nil {
		a = []swayNode{}
	}
	for d.PeekKind() == '{' {
		i := len(a)
		if i < cap(a) {
			a = a[:i+1]
		} else {
			a = append(a, swayNode{})
		}
		if !d.node(&a[i]) {
			return false
		}
	}
	*children = a
	return d.take(']')
}

func (d *swayTreeReader) rectangle(r *swayRect) bool {
	if !d.take('{') {
		return false
	}
	for d.PeekKind() == '"' {
		k, err := d.ReadValue()
		if err != nil {
			return false
		}
		var dst *int
		switch string(k) {
		case `"x"`:
			dst = &r.X
		case `"y"`:
			dst = &r.Y
		case `"width"`:
			dst = &r.W
		case `"height"`:
			dst = &r.H
		default:
			return false
		}
		if !d.integer(dst) {
			return false
		}
	}
	return d.take('}')
}

func (d *swayTreeReader) properties(n *swayNode) bool {
	if d.PeekKind() == 'n' {
		return d.take('n')
	}
	if !d.take('{') {
		return false
	}
	for d.PeekKind() == '"' {
		key, err := d.ReadValue()
		if err != nil {
			return false
		}
		if string(key) == `"class"` {
			if !d.text(&n.WindowProperties.Class) {
				return false
			}
		} else if !d.unknown(key) {
			return false
		}
	}
	return d.take('}')
}

func (d *swayTreeReader) focus(n *swayNode) bool {
	t, err := d.ReadToken()
	if err != nil {
		return false
	}
	switch t.Kind() {
	case 't', 'f':
		n.Focused = t.Bool()
	case 'n':
	default:
		return false
	}
	return true
}

func (d *swayTreeReader) windowID(n *swayNode) bool {
	v, err := d.ReadValue()
	if err != nil {
		return false
	}
	if v.Kind() == 'n' {
		return true
	}
	x, err := strconv.ParseUint(string(v), 10, 32)
	n.Window = uint32(x)
	return err == nil
}

// Reuse equal field values within one tree. Repeated app IDs, types and
// classes can otherwise require a separate copy on every node.
func (d *swayTreeReader) text(dst *string) bool {
	v, err := d.ReadValue()
	if err != nil {
		return false
	}
	if v.Kind() == 'n' {
		return true
	}
	if v.Kind() != '"' {
		return false
	}
	b := v[1 : len(v)-1]
	if bytes.IndexByte(b, '\\') >= 0 {
		var scratch [128]byte
		b, err = jsontext.AppendUnquote(scratch[:0], v)
		if err != nil {
			return false
		}
	}
	if len(b) < 2 || len(b) > 256 {
		*dst = string(b)
		return true
	}
	i := (len(b) + int(b[0])*3 + int(b[len(b)-1])) % len(d.strings)
	if d.strings[i] != string(b) {
		d.strings[i] = d.copyText(b)
	}
	*dst = d.strings[i]
	return true
}

// Pack short values into immutable blocks. A single name held by a
// caller can keep at most one small block alive, never the receive frame.
func (d *swayTreeReader) copyText(b []byte) string {
	const size = 128
	if len(b) > 48 {
		return string(b)
	}
	if d.block.Cap()-d.block.Len() < len(b) {
		d.block.Reset()
		d.block.Grow(size)
	}
	start := d.block.Len()
	_, _ = d.block.Write(b)
	return d.block.String()[start:]
}
