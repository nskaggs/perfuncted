package window

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/compositor"
)

// Match describes a window selection predicate.
//
// Zero-value fields mean "do not care". Text matches are case-insensitive.
type Match struct {
	invalidTitle bool
	// TitleContains matches a case-insensitive title substring.
	TitleContains string
	// TitleExact matches a case-insensitive complete title.
	TitleExact string
	// AppID matches the application identifier.
	AppID string
	// Class matches the window class.
	Class string
	// PID matches the owning process ID.
	PID *int32
	// ID matches the backend numeric identifier.
	ID       *uint64
	NativeID string `json:",omitempty"`
	// Active matches the focused state when non-nil.
	Active *bool
	// Minimized matches the minimized state when non-nil.
	Minimized *bool
	// Maximized matches the maximized state when non-nil.
	Maximized *bool
	// Fullscreen matches the fullscreen state when non-nil.
	Fullscreen *bool
	// Visibility requires a reported "visible" or "hidden" state when set.
	// Windows from backends without visibility data do not match.
	Visibility string
	// VisibleOnly excludes minimized windows and windows reported as hidden.
	VisibleOnly bool
}

// Matcher is a compiled Match with cached normalized fields for repeated use.
//
// Compile a Match once when you expect to apply it to many windows, such as in
// polling loops or full-window scans.
type Matcher struct {
	Match

	compiledTitle      string
	titleContainsLower string
}

type matchCacheKey struct {
	InvalidTitle  bool
	TitleContains string
	TitleExact    string
	AppID         string
	Class         string
	PID           int32
	HasPID        bool
	ID            uint64
	HasID         bool
	NativeID      string
	Active        bool
	HasActive     bool
	Minimized     bool
	HasMinimized  bool
	Maximized     bool
	HasMaximized  bool
	Fullscreen    bool
	HasFullscreen bool
	Visibility    string
	VisibleOnly   bool
}

const compiledMatchCacheLimit = 1024

var (
	compiledMatchCacheMu sync.RWMutex
	compiledMatchCache   = make(map[matchCacheKey]Matcher)
)

// CompileMatch returns a reusable matcher with cached normalized text fields.
func CompileMatch(m Match) Matcher {
	key := matchCacheKeyFromMatch(m)
	compiledMatchCacheMu.RLock()
	if cached, ok := compiledMatchCache[key]; ok {
		compiledMatchCacheMu.RUnlock()
		return cloneMatcher(cached)
	}
	compiledMatchCacheMu.RUnlock()

	compiled := Matcher{
		Match:              cloneMatch(m),
		compiledTitle:      m.TitleContains,
		titleContainsLower: strings.ToLower(m.TitleContains),
	}

	compiledMatchCacheMu.Lock()
	if cached, ok := compiledMatchCache[key]; ok {
		compiledMatchCacheMu.Unlock()
		return cloneMatcher(cached)
	}
	if len(compiledMatchCache) < compiledMatchCacheLimit {
		compiledMatchCache[key] = compiled
	}
	compiledMatchCacheMu.Unlock()
	return cloneMatcher(compiled)
}

// A cached matcher must not retain caller-owned pointer fields, and callers
// must not be able to mutate the global cache through returned matchers.
func cloneMatcher(m Matcher) Matcher {
	m.Match = cloneMatch(m.Match)
	return m
}

func cloneMatch(m Match) Match {
	if m.PID != nil {
		m.PID = new(*m.PID)
	}
	if m.ID != nil {
		m.ID = new(*m.ID)
	}
	if m.Active != nil {
		m.Active = new(*m.Active)
	}
	if m.Minimized != nil {
		m.Minimized = new(*m.Minimized)
	}
	if m.Maximized != nil {
		m.Maximized = new(*m.Maximized)
	}
	if m.Fullscreen != nil {
		m.Fullscreen = new(*m.Fullscreen)
	}
	return m
}

// Matches reports whether info satisfies m.
func (m Match) Matches(info Info) bool {
	return m.matches(info, strings.ToLower(m.TitleContains))
}

// Matches reports whether info satisfies m.
func (m Matcher) Matches(info Info) bool {
	lower := m.titleContainsLower
	if m.TitleContains != m.compiledTitle {
		lower = strings.ToLower(m.TitleContains)
	}
	return m.matches(info, lower)
}

func (m Match) matches(info Info, titleContainsLower string) bool { //nolint:gocyclo
	if m.invalidTitle {
		return false
	}
	if m.TitleContains != "" && !containsFoldLower(info.Title, titleContainsLower) {
		return false
	}
	if m.TitleExact != "" && !strings.EqualFold(info.Title, m.TitleExact) {
		return false
	}
	if m.AppID != "" && !strings.EqualFold(info.AppID, m.AppID) {
		return false
	}
	if m.Class != "" && !strings.EqualFold(info.Class, m.Class) {
		return false
	}
	if m.PID != nil && info.PID != *m.PID {
		return false
	}
	if m.ID != nil && (m.NativeID != "" || info.ID == 0 || info.ID != *m.ID) {
		return false
	}
	if m.NativeID != "" && info.NativeID != m.NativeID {
		return false
	}
	if m.Active != nil && info.Active != *m.Active {
		return false
	}
	if m.Minimized != nil && info.Minimized != *m.Minimized {
		return false
	}
	if m.Maximized != nil && info.Maximized != *m.Maximized {
		return false
	}
	if m.Fullscreen != nil && info.Fullscreen != *m.Fullscreen {
		return false
	}
	if m.Visibility != "" && info.Visibility != m.Visibility {
		return false
	}
	if m.VisibleOnly && (info.Minimized || info.Visibility == "hidden") {
		return false
	}
	return true
}

func matchCacheKeyFromMatch(m Match) matchCacheKey {
	key := matchCacheKey{
		InvalidTitle:  m.invalidTitle,
		TitleContains: m.TitleContains,
		TitleExact:    m.TitleExact,
		AppID:         m.AppID,
		Class:         m.Class,
		NativeID:      m.NativeID,
		Visibility:    m.Visibility,
		VisibleOnly:   m.VisibleOnly,
	}
	if m.PID != nil {
		key.HasPID = true
		key.PID = *m.PID
	}
	if m.ID != nil {
		key.HasID = true
		key.ID = *m.ID
	}
	if m.Active != nil {
		key.HasActive = true
		key.Active = *m.Active
	}
	if m.Minimized != nil {
		key.HasMinimized = true
		key.Minimized = *m.Minimized
	}
	if m.Maximized != nil {
		key.HasMaximized = true
		key.Maximized = *m.Maximized
	}
	if m.Fullscreen != nil {
		key.HasFullscreen = true
		key.Fullscreen = *m.Fullscreen
	}
	return key
}

// String returns a compact human-readable representation of m.
func (m Match) String() string {
	if m.invalidTitle {
		return "<invalid empty title>"
	}
	var parts []string
	if m.TitleExact != "" {
		parts = append(parts, "title="+strconv.Quote(m.TitleExact))
	}
	if m.TitleContains != "" {
		parts = append(parts, "title~="+strconv.Quote(m.TitleContains))
	}
	if m.AppID != "" {
		parts = append(parts, "app_id="+strconv.Quote(m.AppID))
	}
	if m.Class != "" {
		parts = append(parts, "class="+strconv.Quote(m.Class))
	}
	if m.PID != nil {
		parts = append(parts, fmt.Sprintf("pid=%d", *m.PID))
	}
	if m.ID != nil {
		parts = append(parts, fmt.Sprintf("id=%d", *m.ID))
	}
	if m.NativeID != "" {
		parts = append(parts, "id="+m.NativeID)
	}
	for _, state := range []struct {
		name  string
		value *bool
	}{
		{"active", m.Active},
		{"minimized", m.Minimized},
		{"maximized", m.Maximized},
		{"fullscreen", m.Fullscreen},
	} {
		if state.value != nil {
			parts = append(parts, state.name+"="+strconv.FormatBool(*state.value))
		}
	}
	if m.Visibility != "" {
		parts = append(parts, "visibility="+m.Visibility)
	}
	if m.VisibleOnly {
		parts = append(parts, "visible-only")
	}
	if len(parts) == 0 {
		return "<any window>"
	}
	return strings.Join(parts, " ")
}

// ParseMatchSpec parses a small match specification language.
//
// Supported forms:
//   - bare token: title substring shorthand
//   - title=<exact>
//   - title~=<substring>
//   - app_id=..., class=..., pid=..., id=...
//   - visibility=visible or visibility=hidden (requires a backend report)
//   - active, minimized, maximized, fullscreen, visible-only
//
// Conflicting values for a title, application, class, PID, window ID, or state
// selector are rejected.
func ParseMatchSpec(spec string) (Match, error) { //nolint:gocyclo
	tokens, err := tokenizeMatchSpec(spec)
	if err != nil {
		return Match{}, err
	}
	if len(tokens) == 0 && strings.TrimSpace(spec) != "" {
		return Match{}, fmt.Errorf("window: match spec has no selectors: %w", ErrInvalidArgument)
	}
	var m Match
	var visible *bool
	for _, tok := range tokens {
		separator := strings.IndexAny(tok, "=:")
		if separator < 0 {
			if strings.TrimSpace(tok) == "" {
				return Match{}, fmt.Errorf("window: empty title selector: %w", ErrInvalidArgument)
			}
			field, name := matchStateField(&m, &visible, strings.ToLower(tok))
			if field != nil {
				if err := assignMatchValue(field, true, name); err != nil {
					return Match{}, err
				}
				continue
			}
			if m.TitleContains != "" {
				return Match{}, fmt.Errorf("window: multiple title substring terms: %w", ErrInvalidArgument)
			}
			m.TitleContains = tok
			continue
		}

		key, val := tok[:separator], tok[separator+1:]
		normalizedKey := strings.ToLower(key)
		switch normalizedKey {
		case "title", "title~":
			if strings.TrimSpace(val) == "" {
				return Match{}, fmt.Errorf("window: empty title selector: %w", ErrInvalidArgument)
			}
			field, name := &m.TitleExact, "title"
			if normalizedKey == "title~" {
				field, name = &m.TitleContains, "title substring"
			}
			if err := assignMatchText(field, val, name); err != nil {
				return Match{}, err
			}
		case "app", "app_id", "appid":
			if strings.TrimSpace(val) == "" {
				return Match{}, fmt.Errorf("window: empty application selector: %w", ErrInvalidArgument)
			}
			if err := assignMatchText(&m.AppID, val, "application"); err != nil {
				return Match{}, err
			}
		case "class":
			if strings.TrimSpace(val) == "" {
				return Match{}, fmt.Errorf("window: empty class selector: %w", ErrInvalidArgument)
			}
			if err := assignMatchText(&m.Class, val, "class"); err != nil {
				return Match{}, err
			}
		case "pid":
			v, err := strconv.ParseInt(val, 10, 32)
			if err != nil {
				return Match{}, fmt.Errorf("window: parse pid %q: %w", val, err)
			}
			if err := assignMatchValue(&m.PID, int32(v), "PID"); err != nil {
				return Match{}, err
			}
		case "id":
			if len(val) == 38 && compositor.ValidKWinWindowUUID(val) {
				if m.NativeID != "" && m.NativeID != val {
					return Match{}, fmt.Errorf("window: conflicting window ID selectors: %w", ErrInvalidArgument)
				}
				m.NativeID = val
				continue
			}
			digits, base := val, 10
			if strings.HasPrefix(val, "0x") || strings.HasPrefix(val, "0X") {
				digits, base = val[2:], 16
			}
			v, err := strconv.ParseUint(digits, base, 64)
			if err != nil {
				return Match{}, fmt.Errorf("window: parse id %q: %w", val, err)
			}
			if err := assignMatchValue(&m.ID, v, "window ID"); err != nil {
				return Match{}, err
			}
		case "visibility":
			if val == "" {
				return Match{}, fmt.Errorf("window: empty visibility selector: %w", ErrInvalidArgument)
			}
			if err := assignMatchText(&m.Visibility, strings.ToLower(val), "visibility"); err != nil {
				return Match{}, err
			}
		case "state":
			if err := applyMatchState(&m, &visible, val); err != nil {
				return Match{}, err
			}
		default:
			field, name := matchStateField(&m, &visible, normalizedKey)
			if field == nil {
				return Match{}, fmt.Errorf("window: unknown match key %q", key)
			}
			b, err := parseMatchBool(val)
			if err != nil {
				return Match{}, fmt.Errorf("window: parse %s %q: %w", name, val, err)
			}
			if err := assignMatchValue(field, b, name); err != nil {
				return Match{}, err
			}
		}
	}
	m.VisibleOnly = visible != nil && *visible
	if err := m.Validate(); err != nil {
		return Match{}, err
	}
	return m, nil
}

func assignMatchText(field *string, value, name string) error {
	if *field != "" && !strings.EqualFold(*field, value) {
		return fmt.Errorf("window: conflicting %s selectors: %w", name, ErrInvalidArgument)
	}
	*field = value
	return nil
}

func assignMatchValue[T bool | int32 | uint64](field **T, value T, name string) error {
	if *field != nil && **field != value {
		return fmt.Errorf("window: conflicting %s selectors: %w", name, ErrInvalidArgument)
	}
	*field = &value
	return nil
}

func applyMatchState(m *Match, visible **bool, raw string) error {
	state, negated := strings.CutPrefix(raw, "-")
	field, name := matchStateField(m, visible, strings.ToLower(state))
	if field == nil {
		return fmt.Errorf("window: unknown state %q", raw)
	}
	return assignMatchValue(field, !negated, name)
}

func matchStateField(m *Match, visible **bool, name string) (**bool, string) {
	switch name {
	case "active":
		return &m.Active, name
	case "minimized":
		return &m.Minimized, name
	case "maximized":
		return &m.Maximized, name
	case "fullscreen":
		return &m.Fullscreen, name
	case "visible", "visible-only":
		return visible, "visible-only"
	default:
		return nil, ""
	}
}

func boolPtr(v bool) *bool {
	return new(v)
}

func tokenizeMatchSpec(spec string) ([]string, error) {
	var tokens []string
	var buf strings.Builder
	var quoted strings.Builder
	var quote rune
	escaped := false
	tokenStarted := false
	flush := func() {
		if !tokenStarted {
			return
		}
		tokens = append(tokens, buf.String())
		buf.Reset()
		tokenStarted = false
	}
	for _, r := range spec {
		switch {
		case quote != 0:
			switch {
			case escaped:
				quoted.WriteRune(r)
				escaped = false
			case r == '\\':
				quoted.WriteRune(r)
				escaped = true
			case r == quote:
				// Match.String uses strconv.Quote, including escapes for control
				// bytes. Decode quoted strings as Go string literals; retain
				// the prior permissive backslash handling for legacy specs.
				content := quoted.String()
				decoded, err := strconv.Unquote(string(quote) + content + string(quote))
				if err != nil {
					var legacy strings.Builder
					escape := false
					for _, ch := range content {
						switch {
						case escape:
							legacy.WriteRune(ch)
							escape = false
						case ch == '\\':
							escape = true
						default:
							legacy.WriteRune(ch)
						}
					}
					if escape {
						legacy.WriteRune('\\')
					}
					decoded = legacy.String()
				}
				buf.WriteString(decoded)
				quoted.Reset()
				quote = 0
			default:
				quoted.WriteRune(r)
			}
		default:
			switch r {
			case '"', '\'':
				quote = r
				tokenStarted = true
			case ' ', '\t', '\n', '\r', ',':
				flush()
			default:
				tokenStarted = true
				buf.WriteRune(r)
			}
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("window: unterminated quote in match spec %q", spec)
	}
	flush()
	return tokens, nil
}

func parseMatchBool(v string) (bool, error) {
	if v == "" {
		return true, nil
	}
	switch strings.ToLower(v) {
	case "1", "t", "true", "yes", "on":
		return true, nil
	case "0", "f", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", v)
	}
}

// containsFoldLower reports whether s contains the already-lowercased substr
// using the exact semantics of strings.Contains(strings.ToLower(s), substr),
// without allocating a lowercased copy of s. Folding is applied per rune with
// the same simple mapping strings.ToLower uses, so the two forms are
// equivalent for every UTF-8 input, including runes whose lowercase form has
// a different byte length.
func containsFoldLower(s, lowerSub string) bool {
	if lowerSub == "" {
		return true
	}
	if len(s) == 0 {
		return false
	}
	if isASCII(s) && isASCII(lowerSub) {
		return containsFoldASCIILower(s, lowerSub)
	}
	for i := 0; i < len(s); {
		if foldMatches(s[i:], lowerSub) {
			return true
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return false
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func containsFoldASCIILower(s, lowerSub string) bool {
	if len(s) < len(lowerSub) {
		return false
	}
	for i := 0; i <= len(s)-len(lowerSub); i++ {
		for j := 0; j < len(lowerSub); j++ {
			c := s[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerSub[j] {
				break
			}
			if j == len(lowerSub)-1 {
				return true
			}
		}
	}
	return false
}

// foldMatches reports whether the runes of segment, folded via the same
// simple case mapping strings.ToLower applies, equal the runes of lowerSub.
func foldMatches(segment, lowerSub string) bool {
	for _, want := range lowerSub {
		if len(segment) == 0 {
			return false
		}
		r, size := utf8.DecodeRuneInString(segment)
		if unicode.ToLower(r) != want {
			return false
		}
		segment = segment[size:]
	}
	return true
}

// Title matches a window's exact title, ignoring case.
func Title(title string) Match {
	if strings.TrimSpace(title) == "" {
		return Match{invalidTitle: true}
	}
	return Match{TitleExact: title}
}

// Validate reports invalid selector construction. A zero Match is valid and
// matches every window; a blank title passed to Title is not a selector.
func (m Match) Validate() error {
	if m.ID != nil && (*m.ID == 0 || m.NativeID != "") {
		return fmt.Errorf("window: expected one nonzero window ID: %w", ErrInvalidArgument)
	}
	if m.invalidTitle {
		return fmt.Errorf("window: empty title selector: %w", ErrInvalidArgument)
	}
	switch m.Visibility {
	case "", "visible":
	case "hidden":
		if m.VisibleOnly {
			return fmt.Errorf("window: visibility=hidden conflicts with visible-only: %w", ErrInvalidArgument)
		}
	default:
		return fmt.Errorf("window: expected visibility=visible or visibility=hidden: %w", ErrInvalidArgument)
	}
	return nil
}
