# Native Linux releases

Stable tags use the existing GoReleaser workflow to publish the Linux archives,
DEB, RPM and Arch packages for amd64 and arm64, and a versioned source archive.
The source archive supplies the generated AUR PKGBUILD and .SRCINFO for
`perfuncted` (initially x86_64).

## One-time AUR setup

1. Register or sign in at https://aur.archlinux.org and add the dedicated
   release SSH public key to the AUR account. Verify SSH access against
   `.github/aur_known_hosts`.
2. Set the corresponding private key as the repository Actions secret
   `AUR_KEY` using an authorized repository administrator session. Never
   commit or print the private key. For example, from the machine that holds it:
   `gh secret set AUR_KEY --repo nskaggs/perfuncted < ~/.ssh/perfuncted_aur`.
3. Before the first public AUR update, validate the generated recipe with
   Arch's `makepkg --printsrcinfo` and a clean Arch build. The release
   workflow generates and uploads the recipe after the release source
   archive is available. Without the secret, GoReleaser skips AUR publication
   while still building the other packages.

The pinned SSH host key was verified against the Ed25519 fingerprint on
https://aur.archlinux.org/ (2026-12-10). If that host key changes, verify
the new key against the official site before changing the pin.

No separate binary build, repository server, or manual version/checksum
editing is required for normal stable releases.

## Standalone Arch packages

Arch Linux (x86_64) and compatible Arch Linux ARM (aarch64) packages
are generated alongside the DEB and RPM packages. Download the matching
`.pkg.tar.zst` release asset, verify its SHA-256 against `checksums.txt`,
and install it with `sudo pacman -U /path/to/package.pkg.tar.zst`.
AUR registration is not required. These are standalone release packages,
not an additional pacman repository; download the next release to upgrade.
