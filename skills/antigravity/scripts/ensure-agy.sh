#!/bin/sh
# Make sure the Antigravity CLI (`agy`) is installed and current.
#
#   usage: ensure-agy.sh [--no-update] [--force-update] [--require-login] [--quiet]
#
# - Missing: installs it with Google's official installer
#   (https://antigravity.google/cli/install.sh) into $AGY_INSTALL_DIR
#   (default $HOME/.local/bin).
# - Present: runs `agy update` at most once per $AGY_UPDATE_INTERVAL seconds
#   (default 86400). --force-update ignores the interval; --no-update or
#   AGY_SKIP_UPDATE=1 skips it. A failed update is reported and never fatal: the
#   installed binary still works.
# - --require-login: exit 3 when `agy login --status` says it is not signed in.
#   Sign-in is the user's own step (`agy login`); this script never starts it.
#
# On success it prints the absolute path of the binary on stdout, so a caller can
# do AGY="$(ensure-agy.sh)". Everything else goes to stderr.
#
# Exit codes: 0 ready, 1 install failed, 2 usage error, 3 not signed in.
set -u

UPDATE=1 FORCE=0 LOGIN=0 QUIET=0
for a in "$@"; do
  case "$a" in
    --no-update) UPDATE=0 ;;
    --force-update) FORCE=1 ;;
    --require-login) LOGIN=1 ;;
    --quiet) QUIET=1 ;;
    -h|--help) sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "ensure-agy: unknown argument: $a" >&2; exit 2 ;;
  esac
done
[ "${AGY_SKIP_UPDATE:-0}" = 1 ] && UPDATE=0

say() { [ "$QUIET" = 1 ] || echo "ensure-agy: $*" >&2; }

INSTALL_DIR="${AGY_INSTALL_DIR:-$HOME/.local/bin}"
INSTALL_URL="${AGY_INSTALL_URL:-https://antigravity.google/cli/install.sh}"
INTERVAL="${AGY_UPDATE_INTERVAL:-86400}"
STATE="${XDG_STATE_HOME:-$HOME/.local/state}/sadensmol"
STAMP="$STATE/agy-update.stamp"

find_agy() {
  if [ -n "${AGY:-}" ] && [ -x "$AGY" ]; then echo "$AGY"; return 0; fi
  p="$(command -v agy 2>/dev/null || true)"
  [ -n "$p" ] && [ -x "$p" ] && { echo "$p"; return 0; }
  [ -x "$INSTALL_DIR/agy" ] && { echo "$INSTALL_DIR/agy"; return 0; }
  return 1
}

install_agy() {
  say "agy not found — installing it from $INSTALL_URL into $INSTALL_DIR"
  command -v curl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1 || {
    echo "ensure-agy: curl or wget is required to install agy" >&2; return 1; }
  mkdir -p "$INSTALL_DIR" || return 1
  tmp="$(mktemp "${TMPDIR:-/tmp}/agy-install.XXXXXX")" || return 1
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$INSTALL_URL" -o "$tmp" || { rm -f "$tmp"; return 1; }
  else
    wget -q -O "$tmp" "$INSTALL_URL" || { rm -f "$tmp"; return 1; }
  fi
  # The official installer refuses to overwrite and edits the shell profile only
  # through `agy install`; --dir keeps the binary where this script looks for it.
  bash "$tmp" --dir "$INSTALL_DIR" >&2
  rc=$?
  rm -f "$tmp"
  return $rc
}

stamp_age() {
  [ -f "$STAMP" ] || { echo 999999999; return; }
  now="$(date +%s)"
  last="$(cat "$STAMP" 2>/dev/null || echo 0)"
  case "$last" in ''|*[!0-9]*) last=0 ;; esac
  echo $((now - last))
}

AGY_BIN="$(find_agy || true)"
if [ -z "$AGY_BIN" ]; then
  install_agy || { echo "ensure-agy: installing agy failed" >&2; exit 1; }
  AGY_BIN="$(find_agy || true)"
  [ -n "$AGY_BIN" ] || { echo "ensure-agy: agy is still missing after the install" >&2; exit 1; }
  mkdir -p "$STATE" && date +%s > "$STAMP"
  say "installed $("$AGY_BIN" --version 2>/dev/null | head -1)"
elif [ "$UPDATE" = 1 ]; then
  if [ "$FORCE" = 1 ] || [ "$(stamp_age)" -ge "$INTERVAL" ]; then
    if out="$("$AGY_BIN" update 2>&1)"; then
      mkdir -p "$STATE" && date +%s > "$STAMP"
      say "$(printf '%s\n' "$out" | tail -1)"
    else
      say "agy update failed (kept $("$AGY_BIN" --version 2>/dev/null | head -1)): $(printf '%s\n' "$out" | tail -1)"
    fi
  fi
fi

if [ "$LOGIN" = 1 ] && ! "$AGY_BIN" login --status >/dev/null 2>&1; then
  echo "ensure-agy: agy is not signed in. Run: agy login" >&2
  exit 3
fi

echo "$AGY_BIN"
