#!/usr/bin/env bash
# V14: the OpenCode 2 helpers of box-session.sh, with a fake opencode, npm and autopilot.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd -P)"
base="${AUTOPILOT_TEST_TMPDIR:-$PWD/.scratch}"
mkdir -p "$base"
work="$(mktemp -d "$base/box-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

export HOME="$work/home" FAKE="$work"
mkdir -p "$HOME/.local/bin" "$HOME/workspaces/ws/.workspace/autopilot" "$work/bin"
touch "$HOME/workspaces/ws/.workspace/autopilot/config.yaml"
export PATH="$work/bin:$HOME/.local/bin:/usr/bin:/bin:$(dirname "$(command -v jq)")"

# opencode prints the version in $FAKE/version; npm install writes a v2 binary under the prefix
cat > "$work/bin/opencode" <<'SH'
#!/bin/bash
case "$1" in
  --version) cat "$FAKE/version" ;;
  auth) [ "$2" = list ] && cat "$FAKE/auth.json" ;;
  api) case "$2 $3" in
         'GET /api/plugin') cat "$FAKE/plugins.json" ;;
         *) echo '{}' ;;
       esac ;;
esac
SH
cat > "$work/bin/npm" <<'SH'
#!/bin/bash
echo "$*" >> "$FAKE/npm.log"
case "$1" in
  install)
    while [ "$1" != --prefix ]; do shift; done; prefix="$2"
    mkdir -p "$prefix/bin"
    printf '#!/bin/bash\n[ "$1" = --version ] && echo "opencode v2.5.1"\n' > "$prefix/bin/opencode"
    chmod +x "$prefix/bin/opencode" ;;
esac
SH
cat > "$work/bin/autopilot" <<'SH'
#!/bin/bash
[ "$1" = runs ] && cat "$FAKE/runs"
exit 0
SH
chmod +x "$work/bin/"*

die() { echo "box: $*"; exit 1; }
# shellcheck disable=SC1090
sed -n '/^# --- OpenCode 2 helpers/,/^# --- end of the OpenCode 2 helpers/p' "$here/box-session.sh" > "$work/helpers.sh"
# shellcheck disable=SC1091
source "$work/helpers.sh"

# v1 installed, no run: v2 replaces it
echo "opencode v1.14.3" > "$work/version"; : > "$work/runs"
ensure_opencode >/dev/null
grep -q '^install -g --silent --prefix .* @opencode/cli$' "$work/npm.log" || fail "v2 was not installed: $(cat "$work/npm.log")"
grep -q 'uninstall .* opencode-ai' "$work/npm.log" || fail "v1 package was not removed"
[ "$(opencode_major)" = 2 ] || fail "the major version after the install is not 2"

# a v2 binary installed: nothing is installed
rm "$work/npm.log"; echo "opencode v2.5.1" > "$work/version"
ensure_opencode
[ ! -e "$work/npm.log" ] || fail "npm ran for an installed v2"

# v1 installed during a run: the upgrade is refused and nothing is installed
rm -f "$HOME/.local/bin/opencode"; echo "opencode v1.14.3" > "$work/version"
echo "ABC-1  qa  project  normal" > "$work/runs"
if out="$( (ensure_opencode) 2>&1)"; then fail "the upgrade ran during a run"; fi
case "$out" in *"a run is active"*) ;; *) fail "no refusal message: $out" ;; esac
[ ! -e "$work/npm.log" ] || fail "npm ran during a run"

# the stored logins of both providers are accepted; a missing one is not; the shape is the real one
cat > "$work/auth.json" <<'JSON'
[{"id":"google-ai-plan","name":"Google AI Ultra plan","connections":[{"type":"credential","id":"cred_1","label":"","method":"oauth"}]},
 {"id":"openai","name":"OpenAI","connections":[{"type":"credential","id":"cred_2","label":"","method":"oauth"}]},
 {"id":"other","name":"Other","connections":[]}]
JSON
opencode_signed_in google-ai-plan || fail "google-ai-plan sign-in not accepted"
opencode_signed_in openai || fail "openai sign-in not accepted"
opencode_signed_in || fail "no provider given: a stored login is not accepted"
opencode_signed_in anthropic && fail "a provider without a login was accepted"
opencode_signed_in other && fail "a provider with no connections was accepted"
echo '[]' > "$work/auth.json"
opencode_signed_in && fail "an empty login list was accepted"

# the plugin check needs the config entry and the server listing, and never reloads every location
export QUOTE_QUESTION_POLLS=2
cfg="$work/opencode.json"
echo '{"plugins":["file:///x/harness/opencode/plugin/quote-question"]}' > "$cfg"
echo '{"data":[{"id":"quote-question"}]}' > "$work/plugins.json"
quote_question_ready "$work" "$cfg" || fail "a configured and loaded plugin was refused"
echo '{"data":[{"id":"other"}]}' > "$work/plugins.json"
quote_question_ready "$work" "$cfg" && fail "an unloaded plugin was accepted"
echo '{"data":[{"id":"quote-question"}]}' > "$work/plugins.json"
echo '{"plugins":["file:///x/background-shell"]}' > "$cfg"
quote_question_ready "$work" "$cfg" && fail "a config without the plugin was accepted"

# the provider record: missing is the owner's config; empty or invalid fails closed; a write replaces it at once
rec="$work/provider"
[ -z "$(provider_record "$rec")" ] || fail "a missing record gave a provider"
provider_record "$rec" >/dev/null || fail "a missing record failed"
: > "$rec"
if provider_record "$rec" >/dev/null 2>&1; then fail "an empty record was read as the owner's config"; fi
case "$(provider_record "$rec" 2>&1)" in *"is empty or invalid"*) ;; *) fail "no clear line for an empty record" ;; esac
printf '%s\n' "x'; touch pwned; '" > "$rec"
if provider_record "$rec" >/dev/null 2>&1; then fail "an invalid record was accepted"; fi
write_provider_record "$rec" google-ai-plan || fail "the record was not written"
[ "$(provider_record "$rec")" = google-ai-plan ] || fail "the written record reads back as $(cat "$rec")"
ls "$work" | grep -q 'provider.tmp' && fail "the write left a temp file"
# a switch: none and openai are the owner's config
provider_switches "" openai && fail "a box from before the record switched for an OpenAI caller"
provider_switches openai openai && fail "the same provider switched"
provider_switches "" google-ai-plan || fail "a Google caller did not switch a box on the owner's config"
provider_switches google-ai-plan openai || fail "an OpenAI caller did not switch a Google box"
provider_switches broken google-ai-plan || fail "a broken record did not switch"
# the sign-in: the default of the owner's config, or the provider of a control room on another one
[ "$(signin_provider openai "")" = openai ] || fail "no record: not the config default"
[ "$(signin_provider openai openai)" = openai ] || fail "openai record: not the config default"
[ "$(signin_provider openai google-ai-plan)" = google-ai-plan ] || fail "Google record: not Google"
[ -z "$(signin_provider "" "")" ] || fail "no default and no record gave a provider"
# the control room line refuses an invalid provider
if control_room_line "x'; touch pwned; '" >/dev/null 2>&1; then fail "control_room_line took an invalid provider"; fi

! grep -q 'location/reload' "$here/box-session.sh" || fail "box-session.sh still reloads every location"

# the script no longer carries the v1 pieces
! grep -qE 'background-shell|auth login -p|auth\.json' "$here/box-session.sh" || fail "a v1 piece remains in box-session.sh"
echo "box-session.test.sh: ok"
