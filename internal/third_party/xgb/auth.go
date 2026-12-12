package xgb

/*
auth.go contains functions to facilitate the parsing of .Xauthority files.
*/

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

const authorityFieldLimit = 256

// readAuthority reads the X authority file for the DISPLAY.
// If hostname == "" or hostname == "localhost",
// then use the system's hostname (as returned by os.Hostname) instead.
func readAuthority(hostname, display string) (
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
	// One field fits in the reader, including the largest permitted hostname.
	r := bufio.NewReaderSize(file, authorityFieldLimit)
	for {
		family, err := authorityWord(r)
		if err != nil {
			return "", nil, err
		}

		addr, err := peekAuthorityField(r)
		if err != nil {
			return "", nil, err
		}
		addrmatch := family == familyWild || (family == familyLocal && string(addr) == hostname)
		_, _ = r.Discard(len(addr))

		disp, err := peekAuthorityField(r)
		if err != nil {
			return "", nil, err
		}
		match := addrmatch && (len(disp) == 0 || string(disp) == display)
		_, _ = r.Discard(len(disp))

		protocol, err := peekAuthorityField(r)
		if err != nil {
			return "", nil, err
		}
		if match {
			name = string(protocol)
		}
		_, _ = r.Discard(len(protocol))

		cookie, err := peekAuthorityField(r)
		if err != nil {
			return "", nil, err
		}
		if match {
			return name, bytes.Clone(cookie), nil
		}
		_, _ = r.Discard(len(cookie))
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

	return "MIT-MAGIC-COOKIE-1", authData, nil
}

func authorityWord(r *bufio.Reader) (uint16, error) {
	b, err := peekAuthorityBytes(r, 2)
	if err != nil {
		return 0, err
	}
	n := binary.BigEndian.Uint16(b)
	_, _ = r.Discard(2)
	return n, nil
}

// peekAuthorityField consumes the length. The caller must discard the
// returned bytes after using them and before reading the next field.
// Successful peeks guarantee that Discard can consume the full field.
func peekAuthorityField(r *bufio.Reader) ([]byte, error) {
	n, err := authorityWord(r)
	if err != nil {
		return nil, err
	}
	if n > authorityFieldLimit {
		return nil, errors.New("bytes too long for buffer")
	}
	return peekAuthorityBytes(r, int(n))
}

func peekAuthorityBytes(r *bufio.Reader, n int) ([]byte, error) {
	b, err := r.Peek(n)
	if err == io.EOF && len(b) > 0 {
		err = io.ErrUnexpectedEOF
	}
	return b, err
}
