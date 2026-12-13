// Package jsonutil appends JSON strings for command output and scripts.
package jsonutil

import (
	"encoding/json"
	"unicode/utf8"
)

// AppendString appends a string with the same escaping as json.Marshal.
func AppendString(dst []byte, value string) []byte {
	for _, ch := range value {
		if ch < ' ' || ch == utf8.RuneError || ch == 0x2028 || ch == 0x2029 || ch == '"' || ch == '\\' || ch == '<' || ch == '>' || ch == '&' {
			// Marshal handles escaping and invalid UTF-8 for plain strings.
			encoded, _ := json.Marshal(value)
			return append(dst, encoded...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, value...)
	return append(dst, '"')
}
