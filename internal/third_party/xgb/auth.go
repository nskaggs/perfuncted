package xgb

/*
auth.go contains functions to facilitate the parsing of .Xauthority files.
*/

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

const authorityFieldLimit = 256
const magicCookieName = "MIT-MAGIC-COOKIE-1"

// readAuthority reads the X authority file for the DISPLAY.
// If hostname == "" or hostname == "localhost",
// then use the system's hostname (as returned by os.Hostname) instead.
func readAuthority(hostname, display string, dst []byte) (
	name string, data []byte, err error) {

	// As per /usr/include/X11/Xauth.h.
	const familyLocal = 256
	const familyWild = 65535

	if len(hostname) == 0 || hostname == "localhost" {
		hostname, err = os.Hostname()
		if err != nil {
			return "", nil, err
		}
	}

	fname := os.Getenv("XAUTHORITY")
	if len(fname) == 0 {
		home := os.Getenv("HOME")
		if len(home) == 0 {
			err = errors.New("Xauthority not found: $XAUTHORITY, $HOME not set")
			return "", nil, err
		}
		fname = home + "/.Xauthority"
	}

	file, err := os.Open(fname)
	if err != nil {
		return "", nil, err
	}
	defer file.Close()
	r := authorityReader{file: file}
	for {
		family, err := r.word()
		if err != nil {
			return "", nil, err
		}

		addr, err := r.field()
		if err != nil {
			return "", nil, err
		}
		addrmatch := family == familyWild || (family == familyLocal && string(addr) == hostname)

		disp, err := r.field()
		if err != nil {
			return "", nil, err
		}
		match := addrmatch && (len(disp) == 0 || string(disp) == display)

		protocol, err := r.field()
		if err != nil {
			return "", nil, err
		}
		if match {
			if string(protocol) == magicCookieName {
				name = magicCookieName
			} else {
				name = string(protocol)
			}
		}

		cookie, err := r.field()
		if err != nil {
			return "", nil, err
		}
		if match {
			return name, append(dst[:0], cookie...), nil
		}
	}
}

// readAuthorityFromCookieHex decodes a hexadecimal MIT-MAGIC-COOKIE-1 string.
// It expects a 32-character hex string (16 bytes) and returns the decoded cookie data.
// Returns an error if the hex string is empty, invalid, or not exactly 16 bytes.
func readAuthorityFromCookieHex(cookieHex string) (name string, data []byte, err error) {
	if cookieHex == "" {
		return "", nil, errors.New("cookie hex string is required")
	}

	authData, err := hex.DecodeString(cookieHex)
	if err != nil {
		return "", nil, fmt.Errorf("invalid cookie hex: %v", err)
	}

	if len(authData) != 16 {
		return "", nil, errors.New("cookie must be 16 bytes (32 hex chars)")
	}

	return magicCookieName, authData, nil
}

// authorityReader borrows one field at a time from a bounded read buffer.
// Only matching records need to copy their protocol name and cookie.
type authorityReader struct {
	file       *os.File
	buf        [4 * authorityFieldLimit]byte
	start, end int
	err        error
}

// take returns a field valid until the next read. Preserve short-field EOF
// errors even when the length word spans two reads.
func (r *authorityReader) take(n int) ([]byte, error) {
	if r.end-r.start < n {
		if err := r.fill(n); err != nil {
			return nil, err
		}
	}
	pos := r.start
	r.start += n
	return r.buf[pos:r.start], nil
}

func (r *authorityReader) fill(n int) error {
	r.end = copy(r.buf[:], r.buf[r.start:r.end])
	r.start = 0
	for r.end < n {
		if r.err != nil {
			if r.err == io.EOF && r.end != 0 {
				return io.ErrUnexpectedEOF
			}
			return r.err
		}
		read, err := r.file.Read(r.buf[r.end:])
		if read == 0 && err == nil {
			return io.ErrNoProgress
		}
		r.end += read
		r.err = err
	}
	return nil
}

func (r *authorityReader) word() (uint16, error) {
	b, err := r.take(2)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(b), nil
}

func (r *authorityReader) field() ([]byte, error) {
	n, err := r.word()
	if err != nil {
		return nil, err
	}
	if n > authorityFieldLimit {
		return nil, errors.New("bytes too long for buffer")
	}
	return r.take(int(n))
}
