//go:build linux
// +build linux

package gnomebridge

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/executil"
	"golang.org/x/sys/unix"
)

const extensionDirectory = "gnome-shell/extensions/" + extensionUUID

const extensionUUID = "perfuncted@nskaggs.github.io"

// The extension is deliberately embedded in the executable so release
// binaries, go install, and Flatpak all carry the same privileged adapter.
//
//go:embed assets/perfuncted@nskaggs.github.io
var extensionAssets embed.FS

// Installer writes the bundled extension to one GNOME user-data directory.
// Run is injectable for provisioning tests; a nil Run invokes gsettings with
// the supplied runtime environment.
type Installer struct {
	DataHome string
	Run      func(context.Context, env.Runtime, ...string) ([]byte, error)
}

// NewInstallerForRuntime selects XDG_DATA_HOME, then HOME/.local/share, from
// the target runtime snapshot. It never uses a second host-local environment.
func NewInstallerForRuntime(rt env.Runtime) (Installer, error) {
	if rt.Get("FLATPAK_ID") != "" {
		return Installer{}, fmt.Errorf("%w: host GNOME extension provisioning from Flatpak is unavailable; install the native perfuncted package once", ErrUnavailable)
	}
	dataHome := rt.Get("XDG_DATA_HOME")
	if dataHome == "" {
		if home := rt.Get("HOME"); home != "" {
			dataHome = filepath.Join(home, ".local", "share")
		}
	}
	if dataHome == "" {
		return Installer{}, fmt.Errorf("gnome bridge: XDG_DATA_HOME or HOME is required to install the extension")
	}
	return Installer{DataHome: dataHome}, nil
}

// InstallRuntime installs the embedded extension and enables it for the next
// GNOME Shell session.
func InstallRuntime(ctx context.Context, rt env.Runtime) (string, error) {
	installer, err := NewInstallerForRuntime(rt)
	if err != nil {
		return "", err
	}
	return installer.Install(ctx, rt)
}

// ConnectForCapability dials the bridge and verifies capability is advertised.
func ConnectForCapability(ctx context.Context, rt env.Runtime, capability string) (*Client, error) {
	return connectForCapability(ctx, rt, capability, ConnectRuntime)
}

func connectForCapability(
	ctx context.Context,
	rt env.Runtime,
	capability string,
	connect func(context.Context, env.Runtime) (*Client, error),
) (*Client, error) {
	bridge, err := connect(ctx, rt)
	if err != nil {
		return nil, err
	}
	if !bridge.HasCapability(capability) {
		_ = bridge.Close()
		return nil, fmt.Errorf("gnome bridge does not advertise %s capability", capability)
	}
	return bridge, nil
}

// ConnectRuntime returns the running bridge, installing the bundled extension
// when GNOME has not loaded it yet. Installation deliberately returns a typed
// restart condition: a live Shell cannot be assumed to load a newly installed
// extension in the current session.
func ConnectRuntime(ctx context.Context, rt env.Runtime) (*Client, error) {
	return connectRuntime(ctx, rt, NewClientForBus, InstallRuntime)
}

func connectRuntime(
	ctx context.Context, //nolint:contextcheck // direct callers receive a finite fallback when no deadline is supplied.
	rt env.Runtime,
	connect func(context.Context, string) (*Client, error),
	install func(context.Context, env.Runtime) (string, error),
) (*Client, error) {
	// Session capability setup supplies its effective deadline. Keep this
	// direct-runtime fallback finite for callers that omit one.
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	address := rt.Get("DBUS_SESSION_BUS_ADDRESS")
	client, err := connect(ctx, address)
	if err == nil {
		minimum := minimumExtensionVersion
		if contextutil.VirtualDesktopStartup(ctx) {
			minimum = ExtensionVersion
		}
		if extensionVersionNeedsUpdate(client.ExtensionVersion(), minimum) {
			runningVersion := client.ExtensionVersion()
			if contextutil.NoninteractiveStartup(ctx) {
				_ = client.Close()
				return nil, fmt.Errorf("%w: GNOME bridge extension %q needs explicit capability setup before use", ErrUnavailable, runningVersion)
			}
			path, installErr := install(ctx, rt)
			_ = client.Close()
			if installErr != nil {
				return nil, fmt.Errorf("%w: running GNOME bridge extension %q is obsolete; refresh it before use: %w", ErrUnavailable, runningVersion, installErr)
			}
			return nil, &SessionRestartRequiredError{Path: path}
		}
		return client, nil
	}
	if !errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrProtocolMismatch) {
		return nil, err
	}
	if address == "" {
		return nil, err
	}
	if contextutil.NoninteractiveStartup(ctx) {
		return nil, fmt.Errorf("%w: %w; GNOME bridge setup requires explicit capability selection", ErrUnavailable, err)
	}
	path, installErr := install(ctx, rt)
	if installErr != nil {
		return nil, fmt.Errorf("%w: %w; install bundled extension: %w", ErrUnavailable, err, installErr)
	}
	restartErr := &SessionRestartRequiredError{Path: path}
	if errors.Is(err, ErrProtocolMismatch) {
		return nil, errors.Join(restartErr, err)
	}
	return nil, restartErr
}

// extensionVersionNeedsUpdate reports whether the running bridge is an older
// numeric version than the one bundled with this binary. Unknown versions are
// left untouched so an older or development binary cannot replace a newer
// bridge merely because its version string differs.
func extensionVersionNeedsUpdate(running, bundled string) bool {
	runningVersion, err := strconv.ParseUint(strings.TrimSpace(running), 10, 64)
	if err != nil {
		return false
	}
	bundledVersion, err := strconv.ParseUint(strings.TrimSpace(bundled), 10, 64)
	if err != nil {
		return false
	}
	return runningVersion < bundledVersion
}

// Install atomically replaces the exact bundled extension directory and then
// adds its UUID to GNOME's enabled-extensions setting without disturbing
// other extensions.
func (i Installer) Install(ctx context.Context, rt env.Runtime) (string, error) {
	if ctx == nil {
		return "", errors.New("gnome bridge: nil context")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if i.DataHome == "" {
		return "", fmt.Errorf("gnome bridge: empty data directory")
	}
	root := filepath.Join(i.DataHome, "gnome-shell", "extensions")
	dest := filepath.Join(root, extensionUUID)
	if !filepath.IsAbs(dest) {
		return "", fmt.Errorf("gnome bridge: extension path must be absolute")
	}
	// A user-data path may be replaced by a symlink to an unrelated tree.
	// Reject existing symlink ancestors before creating or replacing any
	// extension files; also recheck after creating missing directories.
	if err := rejectSymlinkDirectoryAncestors(root); err != nil {
		return "", err
	}
	if err := validateExtensionDestination(dest); err != nil {
		return "", err
	}
	if err := i.checkInstallPolicy(ctx, rt); err != nil {
		return "", err
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return "", err
	}
	if err := publishExtension(ctx, root, dest); err != nil {
		return "", err
	}
	if err := i.ensureEnabled(ctx, rt); err != nil {
		return dest, err
	}
	return dest, nil
}

func publishExtension(ctx context.Context, root, dest string) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("gnome bridge: create extension directory: %w", err)
	}
	if err := rejectSymlinkDirectoryAncestors(root); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, ".perfuncted-extension-")
	if err != nil {
		return fmt.Errorf("gnome bridge: create temporary extension directory: %w", err)
	}
	keepTemp := true
	defer func() {
		if keepTemp {
			_ = os.RemoveAll(tmp)
		}
	}()
	if err := writeEmbeddedExtension(tmp); err != nil {
		return err
	}
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	if err := atomicReplaceDirectory(tmp, dest); err != nil {
		return err
	}
	keepTemp = false
	return nil
}

// rejectSymlinkDirectoryAncestors refuses to provision through a symlink in
// the user-data tree. No existing symlink is followed before installation.
func rejectSymlinkDirectoryAncestors(path string) error {
	for path = filepath.Clean(path); path != string(filepath.Separator); path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("gnome bridge: inspect extension directory %q: %w", path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("gnome bridge: extension directory %q must not be a symlink", path)
		}
	}
	return nil
}

func writeEmbeddedExtension(dest string) error {
	entries, err := fs.ReadDir(extensionAssets, "assets/"+extensionUUID)
	if err != nil {
		return fmt.Errorf("gnome bridge: read embedded extension: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return fmt.Errorf("gnome bridge: embedded extension contains unexpected directory %q", entry.Name())
		}
		data, err := fs.ReadFile(extensionAssets, "assets/"+extensionUUID+"/"+entry.Name())
		if err != nil {
			return fmt.Errorf("gnome bridge: read embedded %s: %w", entry.Name(), err)
		}
		path := filepath.Join(dest, entry.Name())
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return fmt.Errorf("gnome bridge: write %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func validateExtensionDestination(dest string) error {
	info, err := os.Lstat(dest)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("gnome bridge: inspect existing extension: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("gnome bridge: existing extension target is not a directory")
	}
	return nil
}

func atomicReplaceDirectory(tmp, dest string) error {
	if filepath.Dir(tmp) != filepath.Dir(dest) {
		return fmt.Errorf("gnome bridge: atomic extension replacement requires a shared parent directory")
	}
	if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, dest, unix.RENAME_NOREPLACE); err == nil {
		return nil
	} else if !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("gnome bridge: atomically install extension: %w", err)
	}
	// RENAME_EXCHANGE can swap a directory with a regular file or symlink.
	// Reject those destinations rather than deleting the displaced file in
	// the staging directory after the exchange.
	if err := validateExtensionDestination(dest); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, dest, unix.RENAME_EXCHANGE); err != nil {
		return fmt.Errorf("gnome bridge: atomically replace extension: %w", err)
	}
	if err := os.RemoveAll(tmp); err != nil {
		return fmt.Errorf("gnome bridge: remove previous extension after atomic replacement: %w", err)
	}
	return nil
}

func (i Installer) settings(ctx context.Context, rt env.Runtime, args ...string) ([]byte, error) {
	if i.Run != nil {
		return i.Run(ctx, rt, args...)
	}
	return runGSettings(ctx, rt, args...)
}

func (i Installer) checkInstallPolicy(ctx context.Context, rt env.Runtime) error {
	allowInstallation, err := i.readPolicyBool(ctx, rt, "allow-extension-installation")
	if err != nil {
		return fmt.Errorf("gnome bridge: read extension-installation policy: %w", err)
	}
	if !allowInstallation {
		return fmt.Errorf("%w: GNOME extension installation is disabled by org.gnome.shell allow-extension-installation; set it to true or ask the system administrator", ErrUnavailable)
	}
	disabledUserExtensions, err := i.readPolicyBool(ctx, rt, "disable-user-extensions")
	if err != nil {
		return fmt.Errorf("gnome bridge: read user-extension policy: %w", err)
	}
	if disabledUserExtensions {
		return fmt.Errorf("%w: GNOME user extensions are disabled by org.gnome.shell disable-user-extensions; set it to false and retry", ErrUnavailable)
	}
	return nil
}

func (i Installer) ensureEnabled(ctx context.Context, rt env.Runtime) error {
	disabledOut, err := i.settings(ctx, rt, "get", "org.gnome.shell", "disabled-extensions")
	if err != nil {
		return fmt.Errorf("gnome bridge: read disabled extensions: %w", err)
	}
	out, err := i.settings(ctx, rt, "get", "org.gnome.shell", "enabled-extensions")
	if err != nil {
		return fmt.Errorf("gnome bridge: read enabled extensions: %w", err)
	}
	current, err := parseExtensionList(string(out))
	if err != nil {
		return fmt.Errorf("gnome bridge: parse enabled extensions: %w", err)
	}
	disabled, err := parseExtensionList(string(disabledOut))
	if err != nil {
		return fmt.Errorf("gnome bridge: parse disabled extensions: %w", err)
	}
	if !slices.Contains(current, extensionUUID) {
		current = append(current, extensionUUID)
		value := "[" + strings.Join(mapStrings(current, quoteGVariantString), ", ") + "]"
		if _, err := i.settings(ctx, rt, "set", "org.gnome.shell", "enabled-extensions", value); err != nil {
			return fmt.Errorf("gnome bridge: enable extension for next session: %w", err)
		}
	}
	// Clear the explicit disable only after the enabled list is confirmed.
	if filtered, changed := removeString(disabled, extensionUUID); changed {
		value := "[" + strings.Join(mapStrings(filtered, quoteGVariantString), ", ") + "]"
		if _, err := i.settings(ctx, rt, "set", "org.gnome.shell", "disabled-extensions", value); err != nil {
			return fmt.Errorf("gnome bridge: enable extension by clearing disabled state: %w", err)
		}
	}
	return nil
}

func (i Installer) readPolicyBool(ctx context.Context, rt env.Runtime, key string) (bool, error) {
	value, err := i.settings(ctx, rt, "get", "org.gnome.shell", key)
	if err != nil {
		return false, err
	}
	return parseGSettingsBool(string(value))
}

func parseGSettingsBool(value string) (bool, error) {
	switch strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), "@b ")) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, errors.New("expected a GVariant boolean")
	}
}

func removeString(values []string, target string) ([]string, bool) {
	filtered := make([]string, 0, len(values))
	changed := false
	for _, value := range values {
		if value == target {
			changed = true
			continue
		}
		filtered = append(filtered, value)
	}
	return filtered, changed
}

func runGSettings(ctx context.Context, rt env.Runtime, args ...string) ([]byte, error) {
	const stdoutLimit = 1 << 20
	const stderrLimit = 16 << 10
	commandCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stdout := executil.BoundedBuffer{Limit: stdoutLimit, OnOverflow: cancel}
	stderr := executil.BoundedBuffer{Limit: stderrLimit, OnOverflow: cancel}
	cmd := executil.CommandContext(commandCtx, "gsettings", args...)
	cmd.Env = rt.EnvList()
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 200 * time.Millisecond
	err := cmd.Run()
	if ctxErr := contextutil.ErrorWithCause(ctx); ctxErr != nil {
		return nil, ctxErr
	}
	if stdout.Overflowed() || stderr.Overflowed() {
		return nil, fmt.Errorf("gsettings: %w", executil.ErrOutputLimit)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		exit.Stderr = stderr.Bytes()
	}
	return stdout.Bytes(), err
}

var errMalformedExtensionList = errors.New("expected a complete GVariant string array")

func parseExtensionList(value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if typed, ok := strings.CutPrefix(value, "@as"); ok {
		value = strings.TrimSpace(typed)
		if value == typed {
			return nil, errMalformedExtensionList
		}
	}
	if !utf8.ValidString(value) || strings.IndexByte(value, 0) >= 0 || len(value) < 2 || value[0] != '[' || value[len(value)-1] != ']' {
		return nil, errMalformedExtensionList
	}
	value = strings.TrimSpace(value[1 : len(value)-1])
	var extensions []string
	for value != "" {
		extension, rest, err := parseExtensionString(value)
		if err != nil {
			return nil, err
		}
		extensions = append(extensions, extension)
		value = strings.TrimSpace(rest)
		if value == "" {
			break
		}
		if value[0] != ',' {
			return nil, errMalformedExtensionList
		}
		value = strings.TrimSpace(value[1:])
		if value == "" {
			return nil, errMalformedExtensionList
		}
	}
	return extensions, nil
}

func parseExtensionString(value string) (string, string, error) {
	quote := value[0]
	if quote != '\'' && quote != '"' {
		return "", "", errMalformedExtensionList
	}
	var decoded strings.Builder
	for i := 1; i < len(value); i++ {
		switch value[i] {
		case quote:
			return decoded.String(), value[i+1:], nil
		case '\\':
			consumed, err := decodeExtensionEscape(&decoded, value[i:])
			if err != nil {
				return "", "", err
			}
			i += consumed - 1
		default:
			decoded.WriteByte(value[i])
		}
	}
	return "", "", errMalformedExtensionList
}

func decodeExtensionEscape(decoded *strings.Builder, value string) (int, error) {
	if len(value) < 2 {
		return 0, errMalformedExtensionList
	}
	switch value[1] {
	case 'a', 'b', 'f', 'n', 'r', 't', 'v', 'u', 'U':
		char, _, rest, err := strconv.UnquoteChar(value, 0)
		if err != nil || char == 0 {
			return 0, errMalformedExtensionList
		}
		decoded.WriteRune(char)
		return len(value) - len(rest), nil
	case '\n':
		return 2, nil
	default:
		decoded.WriteByte(value[1])
		return 2, nil
	}
}

func quoteGVariantString(value string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(value, "\\", "\\\\"), "'", "\\'") + "'"
}

func mapStrings(values []string, fn func(string) string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = fn(value)
	}
	return out
}
