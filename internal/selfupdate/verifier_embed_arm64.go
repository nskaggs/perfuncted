//go:build pf_release_updater && linux

package selfupdate

import _ "embed"

//go:embed build/pf-attest-linux-arm64.gz
var embeddedVerifier string
