#!/usr/bin/env bash
set -euo pipefail
apt_root="${1:-/etc/apt}"
mapfile -t packages < <(printf '%s\n' "$PACKAGES" | sed '/^[[:space:]]*$/d')
# Bound acquisition separately from dpkg: never interrupt package
# configuration to switch mirrors. Keep apt's signature verification.
download_packages() {
  sudo timeout --kill-after=10s 210s bash -euc '
    options=(-o Acquire::Retries=1 -o Acquire::http::Timeout=20 -o Acquire::https::Timeout=20)
    apt-get "${options[@]}" -o APT::Update::Error-Mode=any update
    apt-get "${options[@]}" install -y --no-install-recommends --download-only "$@"
  ' bash "${packages[@]}"
}
if ! download_packages; then
  echo "::warning::Desktop dependency acquisition failed or stalled; retrying once"
  # Hosted Ubuntu runners also select Azure through mirror+file:
  # /etc/apt/apt-mirrors.txt. Switch the mirror in both layouts, preserving
  # suites, components, signing keys and mirror priority directives.
  for source in "$apt_root"/apt-mirrors.txt "$apt_root"/sources.list "$apt_root"/sources.list.d/*.list "$apt_root"/sources.list.d/*.sources; do
    if [[ -f "$source" ]] && grep -Eq 'https?://azure\.archive\.ubuntu\.com/ubuntu([/[:space:]]|$)' "$source"; then
      sudo sed -E -i 's#https?://azure\.archive\.ubuntu\.com/ubuntu([/[:space:]]|$)#https://archive.ubuntu.com/ubuntu\1#g' "$source"
      echo "::notice::Switched Azure archive to archive.ubuntu.com in $source"
    fi
  done
  download_packages
fi
# Install the verified cached packages without another network fetch.
sudo apt-get install -y --no-install-recommends --no-download "${packages[@]}"
