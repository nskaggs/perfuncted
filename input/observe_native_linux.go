package input

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// validateNativeX11Display accepts only canonical local X11 display names.
func validateNativeX11Display(display string) error {
	if !strings.HasPrefix(display, ":") {
		return ErrObservationUnsupported
	}
	number, screenText, hasScreen := strings.Cut(display[1:], ".")
	if hasScreen {
		screen, err := strconv.Atoi(screenText)
		if err != nil || screen < 0 || strconv.Itoa(screen) != screenText {
			return ErrObservationUnsupported
		}
	}
	n, err := strconv.Atoi(number)
	if err != nil || n < 0 || n > 65535 || strconv.Itoa(n) != number {
		return ErrObservationUnsupported
	}
	return nil
}

// XWayland may inherit a misleading environment. Require a known Xorg-family
// peer on the actual query socket. This does not establish event provenance.
func checkNativeX11Peer(conn io.ReadWriteCloser) error {
	return verifyNativeX11PeerConn(conn, os.Readlink)
}

// verifyNativeX11PeerConn isolates Unix-only socket authority from the
// display parser and permits deterministic non-Unix test inputs.
func verifyNativeX11PeerConn(conn io.ReadWriteCloser, readlink func(string) (string, error)) error {
	switch socket := conn.(type) {
	case *os.File:
		return verifyNativeX11PeerSocket(socket, readlink)
	case *net.UnixConn:
		return verifyNativeX11PeerSocket(socket, readlink)
	default:
		return ErrObservationUnsupported
	}
}

type x11RawSocket interface {
	SyscallConn() (syscall.RawConn, error)
}

func verifyNativeX11PeerSocket(conn x11RawSocket, readlink func(string) (string, error)) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("%w: X11 peer credentials: %w", ErrObservationUnavailable, err)
	}
	return verifyNativeX11PeerRaw(raw, readlink)
}

func verifyNativeX11PeerRaw(raw syscall.RawConn, readlink func(string) (string, error)) error {
	var cred *syscall.Ucred
	var syscallErr error
	if controlErr := raw.Control(func(fd uintptr) {
		cred, syscallErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); controlErr != nil {
		return fmt.Errorf("%w: X11 peer control: %w", ErrObservationUnavailable, controlErr)
	}
	if credErr := checkNativeX11Cred(cred, syscallErr); credErr != nil {
		return credErr
	}
	exe, err := readlink("/proc/" + strconv.Itoa(int(cred.Pid)) + "/exe")
	if err != nil {
		return ErrObservationUnsupported
	}
	switch filepath.Base(exe) {
	case "Xorg", "X", "Xvfb", "Xephyr":
		return nil
	default:
		return ErrObservationUnsupported
	}
}

func checkNativeX11Cred(cred *syscall.Ucred, err error) error {
	if err != nil || cred == nil || cred.Pid <= 0 {
		return ErrObservationUnsupported
	}
	return nil
}
