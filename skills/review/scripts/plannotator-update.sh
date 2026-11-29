#!/usr/bin/env bash
# Check for a newer plannotator release, and install it on request.
#
# Usage: bash plannotator-update.sh check     # before every plannotator launch
#        bash plannotator-update.sh install   # only after the user said yes
#
# check prints `CURRENT <v>` and `LATEST <v>`, then one status line:
#   UP_TO_DATE              exit 0
#   UPDATE_AVAILABLE        exit 10
#   CHECK_FAILED: <reason>  exit 2  (offline, rate limit, unknown version format)
# install runs the official installer non-interactively (it reuses the answers saved
# by the first install, and opens no browser page), then prints `INSTALLED <v>`.
# The installer swaps the binary with an atomic rename, so live instances keep running.
set -u

RELEASES_URL="https://github.com/backnotprop/plannotator/releases/latest"
INSTALL_URL="https://plannotator.ai/install.sh"

PLANNOTATOR="${PLANNOTATOR:-$(command -v plannotator || echo "$HOME/.local/bin/plannotator")}"
[ -x "$PLANNOTATOR" ] || { echo "PLANNOTATOR_NOT_FOUND"; exit 127; }

current_version() {
  "$PLANNOTATOR" --version 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1
}

# latest_version: the tag the releases/latest redirect points to, without the leading v.
latest_version() {
  url="$(curl -fsSIL --max-time 10 -o /dev/null -w '%{url_effective}' "$RELEASES_URL" 2>/dev/null)" || return 1
  printf '%s' "${url##*/}" | sed 's/^v//' | grep -E '^[0-9]+\.[0-9]+\.[0-9]+$'
}

# newer A B: 0 when version A is newer than version B.
newer() {
  [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | sort -t. -k1,1n -k2,2n -k3,3n | tail -1)" = "$1" ]
}

case "${1:-}" in
  check)
    cur="$(current_version)"
    [ -n "$cur" ] || { echo "CHECK_FAILED: cannot read the installed version"; exit 2; }
    echo "CURRENT $cur"
    lat="$(latest_version)" || { echo "CHECK_FAILED: cannot read the latest release"; exit 2; }
    echo "LATEST $lat"
    if newer "$lat" "$cur"; then echo "UPDATE_AVAILABLE"; exit 10; fi
    echo "UP_TO_DATE"
    ;;
  install)
    tmp="$(mktemp -d "${TMPDIR:-/tmp}/plannotator-update.XXXXXX")" || exit 1
    trap 'rm -rf "$tmp"' EXIT
    curl -fsSL --max-time 60 -o "$tmp/install.sh" "$INSTALL_URL" || { echo "INSTALL_FAILED: download"; exit 1; }
    PLANNOTATOR_INSTALL_NOTIFY=0 bash "$tmp/install.sh" --non-interactive || { echo "INSTALL_FAILED: installer exit $?"; exit 1; }
    echo "INSTALLED $(current_version)"
    ;;
  *)
    echo "usage: $0 check | install" >&2
    exit 2
    ;;
esac
