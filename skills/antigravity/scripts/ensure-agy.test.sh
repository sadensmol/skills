#!/bin/sh
# Hermetic checks for ensure-agy.sh: a fake `agy`, a fake official installer
# (served as a file:// URL) and a private HOME. No network, no real agy.
set -u
HERE="$(cd "$(dirname "$0")" && pwd -P)"
SCRIPT="$HERE/ensure-agy.sh"
pass=0 fail=0
ok()  { pass=$((pass+1)); echo "  ok   $1"; }
bad() { fail=$((fail+1)); echo "  FAIL $1${2:+ — $2}"; }

T="$(cd "$(mktemp -d "${TMPDIR:-/tmp}/ensure-agy-test.XXXXXX")" && pwd -P)"
trap 'rm -rf "$T"' EXIT
export HOME="$T/home" XDG_STATE_HOME="$T/state"
mkdir -p "$HOME" "$T/bin"
LOG="$T/calls.log"; : > "$LOG"

# The fake agy records every call; `login --status` follows $FAKE_LOGIN.
fake_agy() {
  cat > "$1" <<FAKE
#!/bin/sh
echo "agy \$*" >> "$LOG"
case "\$1" in
  --version) echo "1.0.0" ;;
  update) [ "\${FAKE_UPDATE_FAIL:-0}" = 1 ] && { echo "network down"; exit 1; }; echo "✓ You are already on the latest version." ;;
  login) [ "\${FAKE_LOGIN:-1}" = 1 ] ;;
esac
FAKE
  chmod +x "$1"
}

# The fake official installer: honours --dir like the real one.
cat > "$T/install.sh" <<FAKE
#!/bin/bash
echo "installer \$*" >> "$LOG"
dir="\$HOME/.local/bin"; [ "\$1" = --dir ] && dir="\$2"
mkdir -p "\$dir"
FAKE
printf 'cat > "$dir/agy" <<'"'"'X'"'"'\n' >> "$T/install.sh"
printf '#!/bin/sh\necho "agy $*" >> %s\ncase "$1" in --version) echo 9.9.9 ;; login) exit 0 ;; esac\nX\nchmod +x "$dir/agy"\n' "$LOG" >> "$T/install.sh"
export AGY_INSTALL_URL="file://$T/install.sh"
# The real agy on this machine must not be found.
PATH="$T/bin:/usr/bin:/bin"; export PATH
unset AGY

echo "ensure-agy.sh"

# 1. missing -> installs into $HOME/.local/bin and prints the path
out="$(sh "$SCRIPT" --quiet 2>/dev/null)"; rc=$?
[ $rc -eq 0 ] && [ "$out" = "$HOME/.local/bin/agy" ] && [ -x "$HOME/.local/bin/agy" ] \
  && ok "installs a missing agy and prints its path" || bad "installs a missing agy" "rc=$rc out=$out"
grep -q "^installer --dir $HOME/.local/bin" "$LOG" && ok "passes --dir to the official installer" || bad "passes --dir" "$(cat "$LOG")"
[ -f "$XDG_STATE_HOME/sadensmol/agy-update.stamp" ] && ok "a fresh install counts as an update" || bad "stamp after install"

# 2. present and fresh stamp -> no update call
: > "$LOG"
sh "$SCRIPT" --quiet >/dev/null 2>&1
grep -q "agy update" "$LOG" && bad "no update inside the interval" || ok "no update inside the interval"

# 3. old stamp -> update
: > "$LOG"; echo 0 > "$XDG_STATE_HOME/sadensmol/agy-update.stamp"
sh "$SCRIPT" --quiet >/dev/null 2>&1
grep -q "agy update" "$LOG" && ok "updates after the interval" || bad "updates after the interval"

# 4. --force-update ignores the interval; --no-update and AGY_SKIP_UPDATE skip it
: > "$LOG"; sh "$SCRIPT" --quiet --force-update >/dev/null 2>&1
grep -q "agy update" "$LOG" && ok "--force-update updates" || bad "--force-update updates"
: > "$LOG"; echo 0 > "$XDG_STATE_HOME/sadensmol/agy-update.stamp"; sh "$SCRIPT" --quiet --no-update >/dev/null 2>&1
grep -q "agy update" "$LOG" && bad "--no-update skips" || ok "--no-update skips"
: > "$LOG"; AGY_SKIP_UPDATE=1 sh "$SCRIPT" --quiet >/dev/null 2>&1
grep -q "agy update" "$LOG" && bad "AGY_SKIP_UPDATE skips" || ok "AGY_SKIP_UPDATE skips"

# 5. a failed update is not fatal and leaves the stamp old
rm -f "$HOME/.local/bin/agy"; fake_agy "$T/bin/agy"
echo 0 > "$XDG_STATE_HOME/sadensmol/agy-update.stamp"
out="$(FAKE_UPDATE_FAIL=1 sh "$SCRIPT" 2>"$T/err")"; rc=$?
[ $rc -eq 0 ] && [ "$out" = "$T/bin/agy" ] && ok "a failed update keeps the installed agy" || bad "failed update not fatal" "rc=$rc out=$out"
grep -q "update failed" "$T/err" && ok "reports the failed update on stderr" || bad "reports the failed update"
[ "$(cat "$XDG_STATE_HOME/sadensmol/agy-update.stamp")" = 0 ] && ok "a failed update retries next time" || bad "stamp moved after a failed update"

# 6. PATH wins over the install dir; $AGY wins over PATH
out="$(sh "$SCRIPT" --quiet --no-update)"; [ "$out" = "$T/bin/agy" ] && ok "finds agy on PATH" || bad "finds agy on PATH" "$out"
fake_agy "$T/own-agy"; out="$(AGY="$T/own-agy" sh "$SCRIPT" --quiet --no-update)"
[ "$out" = "$T/own-agy" ] && ok "\$AGY overrides PATH" || bad "\$AGY overrides PATH" "$out"

# 7. --require-login
FAKE_LOGIN=0 sh "$SCRIPT" --quiet --no-update --require-login >/dev/null 2>&1; rc=$?
[ $rc -eq 3 ] && ok "--require-login exits 3 when signed out" || bad "--require-login signed out" "rc=$rc"
FAKE_LOGIN=1 sh "$SCRIPT" --quiet --no-update --require-login >/dev/null 2>&1; rc=$?
[ $rc -eq 0 ] && ok "--require-login passes when signed in" || bad "--require-login signed in" "rc=$rc"

# 8. usage error, and an install that leaves no binary fails
sh "$SCRIPT" --bogus >/dev/null 2>&1; [ $? -eq 2 ] && ok "unknown argument exits 2" || bad "unknown argument exits 2"
rm -f "$T/bin/agy"; printf '#!/bin/bash\nexit 0\n' > "$T/install.sh"
sh "$SCRIPT" --quiet >/dev/null 2>&1; [ $? -eq 1 ] && ok "fails when the installer leaves no agy" || bad "fails when the installer leaves no agy"

echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
