// Package selfupdate implements explicit, provenance-verified standalone updates.
package selfupdate

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"
	"golang.org/x/sys/unix"
)

const repository = "nskaggs/perfuncted"
const repoURL = "https://github.com/" + repository
const releaseAPI = "https://api.github.com/repos/" + repository + "/releases/latest"
const commitAPI = "https://api.github.com/repos/" + repository + "/commits/"
const attestationName = "perfuncted-attestation.json"
const maxBinary = 100 << 20
const maxArchiveContents = maxBinary + (4 << 20)
const maxBundle = 4 << 20

type release struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name  string `json:"name"`
		State string `json:"state"`
	} `json:"assets"`
}

func (r release) updateAsset(arch string) (string, error) {
	asset, err := assetName(r.Tag, arch)
	if err != nil {
		return "", err
	}
	var archive, bundle int
	for _, a := range r.Assets {
		if a.State != "uploaded" {
			continue
		}
		switch a.Name {
		case asset:
			archive++
		case attestationName:
			bundle++
		}
	}
	if archive != 1 || bundle != 1 {
		return "", fmt.Errorf("release %s does not contain the required uploaded archive and attestation", r.Tag)
	}
	return asset, nil
}

func stableVersion(v string) bool {
	return semver.IsValid(v) && semver.Canonical(v) == v && semver.Prerelease(v) == ""
}

func versionTag(v string) string {
	if !strings.HasPrefix(v, "v") {
		return "v" + v
	}
	return v
}

func assetName(tag, arch string) (string, error) {
	if !stableVersion(tag) {
		return "", errors.New("invalid stable release tag")
	}
	switch arch {
	case "amd64", "arm64":
		return "perfuncted_" + strings.TrimPrefix(tag, "v") + "_linux_" + arch + ".tar.gz", nil
	default:
		return "", fmt.Errorf("unsupported architecture %q", arch)
	}
}

func allowedHost(host string) bool {
	switch host {
	case "api.github.com", "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com":
		return true
	default:
		return false
	}
}

func httpClient() *http.Client {
	return &http.Client{
		Timeout: 90 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 || req.URL.Scheme != "https" || !allowedHost(req.URL.Host) || req.URL.User != nil {
				return errors.New("untrusted update redirect")
			}
			return nil
		},
	}
}

func get(ctx context.Context, client *http.Client, url string, dst io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")
	if req.URL.Host == "api.github.com" {
		req.Header.Set("Accept", "application/vnd.github+json")
		if strings.HasPrefix(req.URL.String(), commitAPI) {
			req.Header.Set("Accept", "application/vnd.github.sha")
		}
	}
	req.Header.Set("User-Agent", "perfuncted-updater")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("update download: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return errors.New("update download exceeds size limit")
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return errors.New("update download exceeds size limit")
	}
	return nil
}

func latest(ctx context.Context, client *http.Client) (release, error) {
	var b strings.Builder
	if err := get(ctx, client, releaseAPI, &b, 1<<20); err != nil {
		return release{}, err
	}
	var r release
	if err := json.Unmarshal([]byte(b.String()), &r); err != nil {
		return release{}, err
	}
	if r.Draft || r.Prerelease || !stableVersion(r.Tag) {
		return release{}, errors.New("latest release is not a stable version")
	}
	return r, nil
}

// Target restricts replacement to a user-owned official standalone installation.
// System-wide, package-managed, source-built and symlinked installs are excluded.
func Target(builtBy string) (string, error) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 || builtBy != "goreleaser" || embeddedVerifier == "" {
		return "", errors.New("self-update is only available for standalone user-installed GitHub release binaries; use your original installation method")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	target := filepath.Join(home, ".local", "bin", "pf")
	if !filepath.IsAbs(target) {
		return "", errors.New("invalid installation path")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe != target {
		return "", fmt.Errorf("self-update supports %s only; use the original installation method", target)
	}
	if err := safeTarget(target); err != nil {
		return "", err
	}
	return target, nil
}

func openInstallDir(target string) (*os.File, error) {
	dir := filepath.Dir(target)
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, errors.New("invalid installation directory")
	}
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return nil, err
	}
	uid := uint32(os.Geteuid())
	// Walk from the root using no-follow opens. Each parent must be trusted;
	// sticky root/user-owned directories protect trusted children from renames.
	for _, component := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		next, openErr := unix.Openat(fd, component, flags, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return nil, openErr
		}
		fd = next
		var st unix.Stat_t
		if statErr := unix.Fstat(fd, &st); statErr != nil {
			_ = unix.Close(fd)
			return nil, statErr
		}
		if (st.Uid != 0 && st.Uid != uid) || (st.Mode&0022 != 0 && st.Mode&unix.S_ISVTX == 0) {
			_ = unix.Close(fd)
			return nil, fmt.Errorf("refusing unsafe installation ancestor %s", component)
		}
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil || st.Uid != uid || st.Mode&0022 != 0 {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("refusing unsafe installation directory %s", dir)
	}
	return os.NewFile(uintptr(fd), dir), nil
}

func safeTargetAt(dir *os.File, target string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), filepath.Base(target), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Uid != uint32(os.Geteuid()) || st.Mode&unix.S_IFMT != unix.S_IFREG ||
		st.Mode&06022 != 0 || st.Nlink != 1 {
		return fmt.Errorf("refusing unsafe installation executable %s", target)
	}
	return nil
}

func safeTarget(target string) error {
	dir, err := openInstallDir(target)
	if err != nil {
		return err
	}
	defer dir.Close()
	return safeTargetAt(dir, target)
}

func lockAt(dir *os.File, target string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(target)+".update.lock", unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "update lock")
	var info unix.Stat_t
	if err = unix.Fstat(fd, &info); err != nil || info.Mode&unix.S_IFMT != unix.S_IFREG || info.Uid != uint32(os.Geteuid()) || info.Mode&0077 != 0 || info.Nlink != 1 {
		_ = f.Close()
		return nil, errors.New("unsafe update lock")
	}
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another update is running: %w", err)
	}
	return f, nil
}

// Run checks for the latest stable version and, unless check is true, replaces
// the existing executable only after authenticating the official release archive.
func Run(ctx context.Context, out io.Writer, current, builtBy string, check bool) error {
	current = versionTag(current)
	if !stableVersion(current) {
		return errors.New("updates require a stable release version")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	target, err := Target(builtBy)
	if check {
		return checkLatest(ctx, out, httpClient(), current, err == nil)
	}
	if err != nil {
		return err
	}
	dir, err := openInstallDir(target)
	if err != nil {
		return err
	}
	defer dir.Close()
	l, err := lockAt(dir, target)
	if err != nil {
		return err
	}
	defer l.Close()
	if targetErr := runningTargetAt(dir, target); targetErr != nil {
		return targetErr
	}
	return updateLatest(ctx, out, httpClient(), current, target, dir)
}

func availableRelease(ctx context.Context, client *http.Client, current string) (tag string, newer bool, err error) {
	r, err := latest(ctx, client)
	if err != nil || semver.Compare(r.Tag, current) <= 0 {
		return r.Tag, false, err
	}
	_, err = r.updateAsset(runtime.GOARCH)
	return r.Tag, err == nil, err
}

func checkLatest(ctx context.Context, out io.Writer, client *http.Client, current string, canUpdate bool) error {
	tag, newer, err := availableRelease(ctx, client, current)
	if err != nil {
		return err
	}
	if newer {
		hint := ""
		if canUpdate {
			hint = ". Run 'pf update' to upgrade."
		}
		_, err = fmt.Fprintf(out, "pf %s is available (installed %s)%s\n", tag, current, hint)
	} else {
		_, err = fmt.Fprintf(out, "pf %s is up to date (latest %s)\n", current, tag)
	}
	return err
}

// Resolve the stable tag independently of the downloaded release assets.
func sourceCommit(ctx context.Context, client *http.Client, tag string) (string, error) {
	if !stableVersion(tag) {
		return "", errors.New("invalid release tag")
	}
	var body strings.Builder
	if err := get(ctx, client, commitAPI+tag, &body, 128); err != nil {
		return "", err
	}
	sha := strings.TrimSpace(body.String())
	decoded, err := hex.DecodeString(sha)
	if err != nil || len(decoded) != 20 || strings.ToLower(sha) != sha {
		return "", errors.New("invalid release source commit")
	}
	return sha, nil
}

func updateLatest(ctx context.Context, out io.Writer, client *http.Client, current, target string, dir *os.File) error {
	r, err := latest(ctx, client)
	if err != nil {
		return err
	}
	if semver.Compare(r.Tag, current) <= 0 {
		_, err = fmt.Fprintf(out, "pf %s is up to date (latest %s)\n", current, r.Tag)
		return err
	}
	asset, err := r.updateAsset(runtime.GOARCH)
	if err != nil {
		return err
	}
	source, err := sourceCommit(ctx, client, r.Tag)
	if err != nil {
		return fmt.Errorf("resolve release source commit: %w", err)
	}
	if installErr := install(ctx, client, dir, target, r.Tag, source, asset, verifyProvenance, runningTargetAt); installErr != nil {
		return installErr
	}
	_, err = fmt.Fprintf(out, "Updated pf from %s to %s (verified provenance)\n", current, r.Tag)
	return err
}

func runningTargetAt(dir *os.File, target string) error {
	if err := safeTargetAt(dir, target); err != nil {
		return err
	}
	var current, installed unix.Stat_t
	if err := unix.Stat("/proc/self/exe", &current); err != nil {
		return err
	}
	if err := unix.Fstatat(int(dir.Fd()), filepath.Base(target), &installed, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if current.Dev != installed.Dev || current.Ino != installed.Ino {
		return errors.New("installed executable changed; rerun pf update")
	}
	return nil
}

type provenanceVerifier func(context.Context, string, string, string, string, []byte) error

type downloadedAsset struct {
	file   *os.File
	digest [sha256.Size]byte
}

func download(ctx context.Context, client *http.Client, url, dir string, limit int64) (downloadedAsset, error) {
	f, err := os.CreateTemp(dir, ".pf-download-*")
	if err != nil {
		return downloadedAsset{}, err
	}
	digest := sha256.New()
	if err = get(ctx, client, url, io.MultiWriter(f, digest), limit); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return downloadedAsset{}, err
	}
	result := downloadedAsset{file: f}
	copy(result.digest[:], digest.Sum(nil))
	return result, nil
}

// The entire archive must be authenticated before this is called. Never
// unpack paths or links; only copy the one bounded regular pf member.
func extractBinary(ctx context.Context, src io.Reader, dst io.Writer) error {
	gz, err := gzip.NewReader(contextReader(ctx, src))
	if err != nil {
		return err
	}
	defer gz.Close()
	bounded := &io.LimitedReader{R: contextReader(ctx, gz), N: maxArchiveContents + 1}
	reader := tar.NewReader(bounded)
	found := false
	for {
		h, nextErr := reader.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return nextErr
		}
		if h.Name != "pf" {
			continue
		}
		if found || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > maxBinary {
			return errors.New("invalid or duplicate pf member in release archive")
		}
		if _, err = io.CopyN(dst, reader, h.Size); err != nil {
			return err
		}
		found = true
	}
	// Consume the rest of the gzip stream to check its trailer and enforce
	// the total decompression bound, including any non-executable members.
	if _, err = io.Copy(io.Discard, bounded); err != nil {
		return err
	}
	if !found || bounded.N <= 0 {
		return errors.New("missing pf executable or oversized release archive")
	}
	return nil
}

func prepareExecutable(ctx context.Context, src io.Reader, dir, tag string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	stage, err := os.CreateTemp(dir, ".pf-update-*")
	if err != nil {
		return "", err
	}
	ready := false
	defer func() {
		_ = stage.Close()
		if !ready {
			_ = os.Remove(stage.Name())
		}
	}()
	if extractErr := extractBinary(ctx, src, stage); extractErr != nil {
		return "", extractErr
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		return "", cancelErr
	}
	if chmodErr := stage.Chmod(0755); chmodErr != nil {
		return "", chmodErr
	}
	if syncErr := stage.Sync(); syncErr != nil {
		return "", syncErr
	}
	if closeErr := stage.Close(); closeErr != nil {
		return "", closeErr
	}
	output, err := runProbe(ctx, stage.Name(), "version")
	if err != nil {
		return "", fmt.Errorf("verified release cannot run: %w", err)
	}
	if strings.SplitN(string(output), "\n", 2)[0] != "pf "+strings.TrimPrefix(tag, "v") {
		return "", errors.New("verified release reports unexpected version")
	}
	ready = true
	return stage.Name(), nil
}

func install(ctx context.Context, client *http.Client, dir *os.File, target, tag, source, asset string, verify provenanceVerifier, validateTarget func(*os.File, string) error) error {
	base := repoURL + "/releases/download/" + tag + "/"
	if targetErr := safeTargetAt(dir, target); targetErr != nil {
		return targetErr
	}
	// Use the held directory, not a path that could be renamed. The child
	// verifier/version probe can access this same private directory through
	// our live Linux proc descriptor. No untrusted user can write inside it.
	pinned := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), dir.Fd())
	work, err := os.MkdirTemp(pinned, ".pf-update-work-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	archive, err := download(ctx, client, base+asset, work, maxBinary)
	if err != nil {
		return err
	}
	defer archive.file.Close()
	bundle, err := download(ctx, client, base+attestationName, work, maxBundle)
	if err != nil {
		return err
	}
	defer bundle.file.Close()
	// Extract from the exact open file whose bytes were hashed, never reopen
	// the archive pathname after signature verification.
	if err = verify(ctx, bundle.file.Name(), tag, source, asset, archive.digest[:]); err != nil {
		return fmt.Errorf("attestation verification failed: %w", err)
	}
	if _, err = archive.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	stage, err := prepareExecutable(ctx, archive.file, work, tag)
	if err != nil {
		return err
	}
	return publishExecutable(ctx, dir, pinned, stage, target, validateTarget)
}

// Revalidate the pinned directory and executable immediately before replacement.
func publishExecutable(ctx context.Context, dir *os.File, pinned, stage, target string, validateTarget func(*os.File, string) error) error {
	if targetErr := validateTarget(dir, target); targetErr != nil {
		return targetErr
	}
	currentDir, err := openInstallDir(target)
	if err != nil {
		return err
	}
	oldInfo, oldErr := dir.Stat()
	newInfo, newErr := currentDir.Stat()
	_ = currentDir.Close()
	if oldErr != nil || newErr != nil || !os.SameFile(oldInfo, newInfo) {
		return errors.New("installation directory changed; rerun pf update")
	}
	if targetErr := safeTargetAt(dir, target); targetErr != nil {
		return targetErr
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		return cancelErr
	}
	relative, err := filepath.Rel(pinned, stage)
	if err != nil {
		return err
	}
	if renameErr := unix.Renameat(int(dir.Fd()), relative, int(dir.Fd()), filepath.Base(target)); renameErr != nil {
		return renameErr
	}
	if err = dir.Sync(); err != nil {
		return fmt.Errorf("updated but could not sync installation directory: %w", err)
	}
	return nil
}
