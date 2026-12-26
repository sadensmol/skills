#!/usr/bin/env bash
# Tests of watch.sh with fake programs. Run: bash watch.test.sh
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd -P)"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
fails=0
eq() { if [ "$1" = "$2" ]; then echo "ok   $3"; else echo "FAIL $3: got '$1', want '$2'"; fails=1; fi; }

s="$t/ws/acme/.workspace/autopilot"; mkdir -p "$s"; touch "$s/config.yaml"; echo claude > "$s/harness"
echo '{"agterm_workspace":"acme"}' > "$t/ws/acme/.workspace/settings.json"
AUTOPILOT_WATCH_ROOT="$t/ws" AUTOPILOT_WATCH_CLEANUP="$t/none"; XDG_STATE_HOME="$t/state"; . "$here/watch.sh" source
calls="$t/calls"; : > "$calls"
ping=0 tree_sessions='{"id":"S1","name":"auto main"}' process=""
agtermctl() { if [ "$1" = tree ]; then echo "{\"result\":{\"tree\":{\"workspaces\":[{\"name\":\"acme\",\"sessions\":[$tree_sessions]}]}}}"; else echo "agtermctl $*" >> "$calls"; fi; }
timeout() { shift; "$@"; }
autopilot() { return "$ping"; }
ps() { echo "$process"; }
pgrep() { [ "$1" = -P ] && echo 999; }
kill() { echo "kill $*" >> "$calls"; }
systemd-run() { echo "systemd-run $*" >> "$calls"; }
looks() { local n; for n in $(seq "$1"); do look >/dev/null; done; }
count() { grep -c "$1" "$calls"; }
reset() { : > "$calls"; misses=() grace=(); rm -f "$s/stopped" "$s/supervise.pid"; }

looks 12; eq "$(wc -l < "$calls" | tr -d ' ')" 0 "a healthy autopilot is left alone"

touch "$t/cleanup.sh"; cleanup="$t/cleanup.sh"; looks 3
eq "$(count "systemd-run .*autopilot-cleanup-.* $t/cleanup.sh daily")" 1 "the daily cleanup starts once a day"
touch -d '25 hours ago' "$t/state/sadensmol-cleanup/last"; looks 1
eq "$(count 'autopilot-cleanup-')" 2 "the cleanup starts again after a day"
cleanup="$t/none"

reset; tree_sessions=""; looks 2; eq "$(count 'session new')" 0 "a short absence of auto main is not a fault"
looks 1; eq "$(count 'session new')" 1 "a missing auto main is started"
reset; tree_sessions='{"id":"S0","name":"auto main","ended":true}'; looks 3
eq "$(count 'session close') $(count 'session new')" "1 1" "an ended auto main is closed and started"
reset; tree_sessions=""; touch "$s/stopped"; looks 9; eq "$(wc -l < "$calls" | tr -d ' ')" 0 "a stopped autopilot stays stopped"

tree_sessions='{"id":"S1","name":"auto main"}' ping=3
reset; looks 2; eq "$(count 'systemd-run')" 0 "a short absence of the supervisor is not a fault"
looks 1; eq "$(count 'unit autopilot-supervise-acme')" 1 "a dead supervisor is started"
# without the flag systemd turns $$ into $, so supervise.pid holds no pid
eq "$(count 'expand-environment=no')" 1 "systemd leaves the supervisor's \$\$ to the shell"
reset; echo 42 > "$s/supervise.pid"; process="autopilot supervise --settings x"; looks 9
eq "$(count kill)" 0 "a service that starts gets time"
looks 1; eq "$(count 'kill -KILL 999')" 1 "a service that hangs is ended for its supervisor"
reset; process="some other program"; echo 42 > "$s/supervise.pid"; looks 3
eq "$(count systemd-run)" 1 "a reused pid is not the supervisor"

# a restart builds an old binary first, and never starts it when the build fails
src="$t/src"; mkdir -p "$src/bin"; printf '#!/bin/sh\necho "$version"\n' > "$src/bin/autopilot"; chmod +x "$src/bin/autopilot"
printf 'service:\n  source_dir: "%s"\n' "$src" > "$s/config.yaml"
export version=abc1234; changed="" build=0
git() { case "$*" in *rev-parse*) echo abc1234 ;; *status*) [ -z "$changed" ] || echo "$changed" ;; esac; }
make() { echo "make $*" >> "$calls"; return "$build"; }
reset; process=""; looks 3
eq "$(count make) $(count systemd-run)" "0 1" "a current binary starts with no build"
version=0ld0000; reset; looks 3
eq "$(count "make -C $src build") $(count systemd-run)" "1 1" "an old binary is built before the supervisor starts"
version=abc1234 changed=" M x.go"; reset; looks 3
eq "$(count make)" 1 "a changed source is built"
changed="" version=0ld0000 build=1; reset; looks 3
eq "$(count make) $(count systemd-run)" "1 0" "a failed build starts no old binary"
build=0; reset; echo 42 > "$s/supervise.pid"; process="autopilot supervise --settings x"; looks 10
eq "$(count make) $(count 'kill -KILL 999')" "1 1" "a hung service is ended after the binary is built"
touch "$s/config.yaml"; : > "$s/config.yaml"; version=abc1234; unset -f git make

# Antigravity: the control room starts as scripts/box-session.sh starts it, and resumes the recorded conversation
# only while agy stores it
echo antigravity > "$s/harness"; ping=0; HOME="$t/home"
line="AUTOPILOT_HARNESS=antigravity AGY_SESSION_FILE=[^ ]*/ws/acme/.workspace/autopilot/agy-session agy"
reset; tree_sessions=""; looks 3
eq "$(count 'session new')" 1 "a missing Antigravity auto main is started"
eq "$(count "$line --dangerously-skip-permissions --model gemini-4-neon-high -i /autopilot'")" 1 "it starts agy in no permissions mode"
echo 0a1f5f1f-62c5-4dbe-a66e-e27c3f1f9842 > "$s/agy-session"
reset; looks 3
eq "$(count "$line --dangerously-skip-permissions")" 1 "a conversation that agy does not store is not resumed"
mkdir -p "$HOME/.gemini/antigravity-cli/conversations"; touch "$HOME/.gemini/antigravity-cli/conversations/0a1f5f1f-62c5-4dbe-a66e-e27c3f1f9842.db"
reset; looks 3
eq "$(count "$line --conversation 0a1f5f1f-62c5-4dbe-a66e-e27c3f1f9842 --dangerously-skip-permissions")" 1 "the recorded conversation resumes"
echo 'x;y' > "$s/agy-session"; reset; looks 3
eq "$(count "$line --dangerously-skip-permissions")" 1 "an invalid conversation id is not used"
reset; tree_sessions='{"id":"S1","name":"auto main"}' ping=3; looks 3
eq "$(count 'systemd-run .* antigravity S1$')" 1 "the supervisor gets the Antigravity harness"
exit $fails
