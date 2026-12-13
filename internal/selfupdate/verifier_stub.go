//go:build !pf_release_updater || !linux || (!amd64 && !arm64)

package selfupdate

var embeddedVerifier string
