#!/usr/bin/env bash
# V14: the OpenCode 2 and Antigravity helpers of box-session.sh, with a fake opencode, agy, npm and autopilot.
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
  api) shift
       if [ "$1" = -H ]; then echo "$2" > "$FAKE/plugin-location"; shift 2; fi
       case "$1 $2" in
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
[ ! -e "$FAKE/runs-fail" ] || { echo 'the service does not answer' >&2; exit 1; }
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

# a service that cannot list its runs counts as running: the upgrade is refused
rm -f "$work/npm.log"; : > "$work/runs"; touch "$work/runs-fail"
runs_active || fail "a failing run list read as no run"
if (ensure_opencode) >/dev/null 2>&1; then fail "the upgrade ran while the run list failed"; fi
[ ! -e "$work/npm.log" ] || fail "npm ran while the run list failed"
rm -f "$work/runs-fail"
runs_active && fail "an empty run list read as a run"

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

# the plugin check needs the config entry and the server listing at the folder, and never reloads every location
export PLUGIN_POLLS=2
cfg="$work/opencode.json"
echo '{"plugins":["file:///x/harness/opencode/plugin/quote-question"]}' > "$cfg"
echo '{"data":[{"id":"quote-question","state":{"status":"active"}}]}' > "$work/plugins.json"
quote_question_ready "$work/a room" "$work/missing.jsonc" "$cfg" || fail "a configured and loaded plugin was refused"
[ "$(cat "$work/plugin-location")" = "x-opencode-directory:$(jq -rn --arg d "$work/a room" '$d | @uri')" ] \
  || fail "the plugin list was not read at the folder: $(cat "$work/plugin-location")"
echo '{"data":[{"id":"other","state":{"status":"active"}}]}' > "$work/plugins.json"
quote_question_ready "$work" "$cfg" && fail "an unloaded plugin was accepted"
echo '{"data":[{"id":"quote-question","state":{"status":"failed","error":"x"}}]}' > "$work/plugins.json"
quote_question_ready "$work" "$cfg" && fail "a plugin that failed to load was accepted"
echo '{"data":[{"id":"quote-question","state":{"status":"active"}}]}' > "$work/plugins.json"
echo '{"plugins":["file:///x/background-shell"]}' > "$cfg"
quote_question_ready "$work" "$cfg" && fail "a config without the plugin was accepted"
quote_question_ready "$work" "$work/missing.jsonc" && fail "no config at all was accepted"
# a control room off the owner's config needs provider-follow; the owner's config (none, openai) does not
provider_follow_needed "" && fail "no provider needed provider-follow"
provider_follow_needed openai && fail "openai needed provider-follow"
provider_follow_needed google-ai-plan || fail "google-ai-plan did not need provider-follow"
echo '{"plugin":["file:///x/harness/opencode/plugin/quote-question","file:///x/harness/opencode/plugin/provider-follow"]}' > "$cfg"
echo '{"data":[{"id":"provider-follow","state":{"status":"active"}}]}' > "$work/plugins.json"
plugin_ready provider-follow "$work" "$cfg" || fail "a configured and loaded provider-follow was refused"
echo '{"data":[{"id":"quote-question","state":{"status":"active"}}]}' > "$work/plugins.json"
plugin_ready provider-follow "$work" "$cfg" && fail "an unloaded provider-follow was accepted"
# the script checks provider-follow for an OpenCode box off the owner's config, before it records the provider
check_line="$(grep -n 'provider_follow_needed "$new_provider"' "$here/box-session.sh" | cut -d: -f1)"
record_line="$(grep -n 'write_provider_record "$provider_file"' "$here/box-session.sh" | cut -d: -f1)"
[ -n "$check_line" ] && [ "$check_line" -lt "$record_line" ] || fail "box-session.sh does not check provider-follow before the record"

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
# the control room line refuses an invalid provider or model, and quotes a model with #
if control_room_line "x'; touch pwned; '" >/dev/null 2>&1; then fail "control_room_line took an invalid provider"; fi
if control_room_line google-ai-plan "bad model" >/dev/null 2>&1; then fail "control_room_line took an invalid model"; fi
case "$(control_room_line google-ai-plan "google-ai-plan/gemini-4-hydrogen#high")" in
  *"--provider google-ai-plan --model 'google-ai-plan/gemini-4-hydrogen#high' --prompt /autopilot") ;;
  *) fail "control_room_line did not include model: $(control_room_line google-ai-plan "google-ai-plan/gemini-4-hydrogen#high")" ;;
esac

# the helpers are called where the box needs them (the call lines, not only the helpers)
grep -q '^if \[ "$harness" = opencode \]; then ensure_opencode; fi$' "$here/box-session.sh" || fail "ensure_opencode is not called"
grep -q '^  if ! opencode_signed_in "$provider"; then$' "$here/box-session.sh" || fail "the OpenCode sign-in is not checked"
grep -q '^  quote_question_ready "$dest" ' "$here/box-session.sh" || fail "the quote-question plugin is not checked"
! grep -q 'location/reload' "$here/box-session.sh" || fail "box-session.sh still reloads every location"

# the script no longer carries the v1 pieces
! grep -qE 'background-shell|auth login -p|auth\.json' "$here/box-session.sh" || fail "a v1 piece remains in box-session.sh"
# --- Antigravity: a fake agy and a fake ensure-agy.sh (exit code in $FAKE/ensure-rc, then 0 after a sign-in) ---
cat > "$work/bin/agy" <<'SH'
#!/bin/bash
echo "agy $*" >> "$FAKE/agy.log"
case "$1" in
  --version) echo 1.5.32 ;;
  login) [ "$2" = --no-browser ] && echo 0 > "$FAKE/ensure-rc" ;;
esac
SH
chmod +x "$work/bin/agy"
cat > "$work/ensure-agy.sh" <<'SH'
echo "ensure $*" >> "$FAKE/agy.log"
rc="$(cat "$FAKE/ensure-rc")"
[ "$rc" = 0 ] && command -v agy
exit "$rc"
SH
sed -n '/^# --- Antigravity helpers/,/^# --- end of the Antigravity helpers/p' "$here/box-session.sh" > "$work/agy-helpers.sh"
# shellcheck disable=SC1091
source "$work/agy-helpers.sh"

# ensure_agy: signed in, nothing more; signed out, the owner signs in with a code here; a failed install stops
echo 0 > "$work/ensure-rc"; : > "$work/agy.log"
ensure_agy "$work/ensure-agy.sh" || fail "a signed-in agy was refused"
[ "$(cat "$work/agy.log")" = "ensure --require-login" ] || fail "ensure_agy did more than the check: $(cat "$work/agy.log")"
echo 3 > "$work/ensure-rc"; : > "$work/agy.log"
out="$(ensure_agy "$work/ensure-agy.sh")" || fail "the sign-in did not go on: $out"
grep -qx 'agy login --no-browser' "$work/agy.log" || fail "agy login --no-browser did not run: $(cat "$work/agy.log")"
grep -qx 'ensure --no-update --require-login' "$work/agy.log" || fail "the sign-in was not checked again"
case "$out" in *"agy login --no-browser"*) ;; *) fail "no sign-in line for the owner: $out" ;; esac
echo 1 > "$work/ensure-rc"
if out="$( (ensure_agy "$work/ensure-agy.sh") 2>&1)"; then fail "a failed install went on"; fi
case "$out" in *"install failed"*) ;; *) fail "no line for a failed install: $out" ;; esac
if (ensure_agy "$work/missing.sh") >/dev/null 2>&1; then fail "a missing CLI script went on"; fi

# agy_trust: both paths of the workspace folder once, the owner's entries and keys kept, mode 600
st="$HOME/.gemini/antigravity-cli/settings.json"
agy_trust "$st" "$HOME/workspaces/ws" /secure/ws || fail "agy_trust failed on a new settings file"
mkdir -p "$(dirname "$st")"; echo '{"colorScheme":"dark","trustedWorkspaces":["/owner/dir"]}' > "$st"
agy_trust "$st" "$HOME/workspaces/ws" /secure/ws && agy_trust "$st" "$HOME/workspaces/ws" /secure/ws || fail "agy_trust failed"
[ "$(jq -c .trustedWorkspaces "$st")" = "$(jq -cn --arg a "$HOME/workspaces/ws" '["/owner/dir", $a, "/secure/ws"]')" ] \
  || fail "agy_trust wrote $(jq -c .trustedWorkspaces "$st")"
[ "$(jq -r .colorScheme "$st")" = dark ] || fail "agy_trust dropped a setting"
[ "$(stat -c %a "$st" 2>/dev/null || stat -f %Lp "$st")" = 600 ] || fail "the agy settings are not mode 600"

# agy_line: no permissions mode on the control room's model, the session file for hook.py, and a resume only of a
# conversation that agy still stores
dir="$HOME/workspaces/ws" file="$HOME/workspaces/ws/.workspace/autopilot/agy-session"
want="AUTOPILOT_HARNESS=antigravity AGY_SESSION_FILE=$file agy --dangerously-skip-permissions --model gemini-4-neon-high -i /autopilot"
[ "$(agy_line "$dir")" = "$want" ] || fail "agy_line without a session: $(agy_line "$dir")"
echo 0a1f5f1f-62c5-4dbe-a66e-e27c3f1f9842 > "$file"
[ "$(agy_line "$dir")" = "$want" ] || fail "agy_line resumed a conversation that agy does not store"
mkdir -p "$HOME/.gemini/antigravity-cli/conversations" && touch "$HOME/.gemini/antigravity-cli/conversations/0a1f5f1f-62c5-4dbe-a66e-e27c3f1f9842.db"
[ "$(agy_line "$dir")" = "${want/ agy / agy --conversation 0a1f5f1f-62c5-4dbe-a66e-e27c3f1f9842 }" ] \
  || fail "agy_line did not resume: $(agy_line "$dir")"
echo "x;touch pwned" > "$file"
[ "$(agy_line "$dir")" = "$want" ] || fail "agy_line took an invalid conversation id"
if agy_line "$HOME/it's here" >/dev/null 2>&1; then fail "agy_line took a folder with a quote"; fi

# the helpers are called where the box needs them
grep -q '^  ensure_agy "$(field ensure_agy)"$' "$here/box-session.sh" || fail "ensure_agy is not called"
grep -q '^  agy_trust "$HOME/.gemini/antigravity-cli/settings.json" "$dest" "$(readlink -f "$dest")"' "$here/box-session.sh" \
  || fail "the agy folder trust is not recorded"
grep -q '^    line="$(agy_line "$dest")"' "$here/box-session.sh" || fail "the Antigravity control room does not start from agy_line"
grep -q '^link_into_disk "$HOME/.gemini" /secure/home/.gemini$' "$here/box-session.sh" || fail "~/.gemini is not on the disk"
grep -q '^link_into_disk "$HOME/.claude" /secure/home/.claude$' "$here/box-session.sh" || fail "~/.claude is not unconditionally linked on the disk"
echo "gemini-4-carbon-high" > "$dir/.workspace/autopilot/model"
[ "$(agy_resolve_control_model "$dir")" = "gemini-4-carbon-high" ] || fail "agy_resolve_control_model ignored stored control model"
rm -f "$dir/.workspace/autopilot/model"
echo "box-session.test.sh: ok"
