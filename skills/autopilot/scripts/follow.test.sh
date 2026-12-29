#!/usr/bin/env bash
# Tests of follow.sh, remote.sh startup attach, and reattach.sh with fake agtermctl and ssh.
# Run: bash follow.test.sh
set -uo pipefail

here="$(cd "$(dirname "$0")" && pwd -P)"
base="${AUTOPILOT_TEST_TMPDIR:-$PWD/.scratch}"
mkdir -p "$base"
work="$(mktemp -d "$base/follow-test.XXXXXX")"
bg_pids=()
cleanup() {
  local p
  for p in ${bg_pids[@]+"${bg_pids[@]}"}; do
    kill "$p" 2>/dev/null || true
    kill -KILL "$p" 2>/dev/null || true
  done
  rm -rf "$work"
}
trap cleanup EXIT

fails=0
pass() { echo "ok   $1"; }
fail() { echo "FAIL $1: $2"; fails=1; }
run_follow() {
  if command -v timeout >/dev/null 2>&1; then timeout 6 bash "$here/follow.sh" "$@"
  else bash "$here/follow.sh" "$@"; fi
}

export GIT_CEILING_DIRECTORIES="$(cd "$work" && pwd -P)"
export HOME="$work/home" FAKE_FOLLOW="$work"
mkdir -p "$HOME/.ssh" "$HOME/.local/bin" "$HOME/.agents/skills/example/one" \
  "$HOME/.claude/skills/one" "$work/bin" "$work/state"
export PATH="$work/bin:$PATH" AGTERMCTL=agtermctl

cat > "$work/bin/agtermctl" <<'SH'
#!/bin/bash
set -uo pipefail
state="$FAKE_FOLLOW/state"
echo "$*" >> "$state/agtermctl.log"

sub1="${1:-}"
sub2="${2:-}"

win=""
ws_opt=""
args=("$@")
i=0
while [ "$i" -lt "${#args[@]}" ]; do
  case "${args[$i]}" in
    --window) win="${args[$((i + 1))]:-}" ;;
    --workspace) ws_opt="${args[$((i + 1))]:-}" ;;
  esac
  i=$((i + 1))
done

case "$sub1 $sub2" in
  'window list')
    cat "$state/windows.json"
    ;;
  'tree --json')
    if [ -n "$win" ]; then
      file="$state/tree-$win.json"
    else
      active="$(jq -r '[.result.windows[]? | select(.open? == true and .active? == true) | .id] | first // "win-other"' "$state/windows.json")"
      file="$state/tree-$active.json"
    fi
    if [ -f "$file" ]; then cat "$file"; else echo '{"result":{"tree":{"workspaces":[]}}}'; fi
    ;;
  'hooks list')
    echo '{"result":{"hooks":{"path":""}}}'
    ;;
  'zmx attach')
    rid="${4:-}"
    if [ -n "$ws_opt" ] && [ -f "$state/no-attach-workspace" ]; then
      echo '{"ok":false,"error":"zmx.attach --workspace is not supported on this platform"}'
      exit 1
    fi
    if [ -f "$state/fail-attach-$rid" ]; then
      cat "$state/fail-attach-$rid" >&2
      exit 1
    fi
    lid="loc-$rid"
    target_win="$win"
    if [ -z "$target_win" ]; then
      target_win="$(jq -r '[.result.windows[]? | select(.open? == true and .active? == true) | .id] | first // "win-other"' "$state/windows.json")"
    fi
    echo "$target_win|$ws_opt|$rid|$lid" >> "$state/attaches.log"
    tfile="$state/tree-$target_win.json"
    if [ -f "$tfile" ]; then
      jq --arg lid "$lid" --arg rid "$rid" --arg ws "$ws_opt" \
        --arg parent "$(jq -r --arg rid "$rid" '[.result.tree.workspaces[].sessions[] | select(.id == $rid) | .parent] | first // empty' "$state/box-tree.json")" \
        'if $ws != "" then
           (.result.tree.workspaces[] | select(.id == $ws) | .sessions) += [{id: $lid, remoteSessionID: $rid, remoteHost: "box", surfaces: []}]
         else
            (.result.tree.workspaces[0].sessions) += [{id: $lid, remoteSessionID: $rid, remoteHost: "box", surfaces: [], parent: (if $parent != "" then "loc-" + $parent else null end)}]
          end
          | (.result.tree.workspaces[] | select(any(.sessions[]?; .id == $lid)) | .collapsed) = false' "$tfile" > "$tfile.tmp" && mv "$tfile.tmp" "$tfile"
    fi
    echo "{\"result\":{\"id\":\"$lid\"}}"
    ;;
  'session move')
    target=""
    i=0
    while [ "$i" -lt "${#args[@]}" ]; do
      [ "${args[$i]}" = --target ] && target="${args[$((i + 1))]:-}"
      i=$((i + 1))
    done
    tfile="$state/tree-$win.json"
    jq --arg id "$target" --arg ws "${3:-}" \
      '([.result.tree.workspaces[].sessions[] | select(.id == $id)] | first) as $row
       | (.result.tree.workspaces[].sessions) |= map(select(.id != $id))
       | (.result.tree.workspaces[] | select(.id == $ws) | .sessions) += [$row]' \
      "$tfile" > "$tfile.tmp" && mv "$tfile.tmp" "$tfile"
    echo "{\"result\":{\"id\":\"$target\"}}"
    ;;
  'session close')
    target=""
    i=0
    while [ "$i" -lt "${#args[@]}" ]; do
      [ "${args[$i]}" = --target ] && target="${args[$((i + 1))]:-}"
      i=$((i + 1))
    done
    echo "$win|$target" >> "$state/closes.log"
    echo '{"result":{}}'
    ;;
  'session select')
    target=""
    i=0
    while [ "$i" -lt "${#args[@]}" ]; do
      [ "${args[$i]}" = --target ] && target="${args[$((i + 1))]:-}"
      i=$((i + 1))
    done
    echo "$win|$target" >> "$state/selects.log"
    echo '{"result":{}}'
    ;;
  'session new')
    echo '{"result":{"id":"box-sync"}}'
    ;;
  *)
    echo '{"result":{}}'
    ;;
esac
SH
chmod +x "$work/bin/agtermctl"
cp "$work/bin/agtermctl" "$HOME/.local/bin/agtermctl"

cat > "$work/bin/ssh" <<'SH'
#!/bin/bash
set -uo pipefail
state="$FAKE_FOLLOW/state"
cmd="${!#}"
case "$cmd" in
  true|'test -x '*) exit 0 ;;
  'printf %s "$HOME"') printf '%s' "$FAKE_FOLLOW/box-home" ;;
  'cat /etc/autopilot-remote-image'*) printf '%s\n' "${FAKE_IMAGE_HASH:-}" ;;
  'cat $HOME/.autopilot-remote-'*)
    if [ -f "$state/sent" ]; then echo done; else echo connected; fi ;;
  *'agtermctl tree --json'*)
    if [ -f "$state/after-tick-hook" ]; then
      bash "$state/after-tick-hook"
    fi
    cat "$state/box-tree.json" ;;
  *'agtermctl zmx list --json'*)
    jq --rawfile attached "$state/attaches.log" \
      '{result: {zmx: {inventoryComplete: true, entries: [.result.tree.workspaces[].sessions[] | select(.ended != true)
       | .id as $id | {sessionID: $id, clients: (if $attached | contains("|" + $id + "|") then 1 else 0 end)}]}}}' \
      "$state/box-tree.json" ;;
  'cat '*'/.workspace/autopilot/harness'*) echo "${FAKE_HARNESS:-claude}" ;;
  'cat '*'/.workspace/autopilot/provider'*) echo missing ;;
  'cat '*'/.workspace/autopilot/model'*) echo missing ;;
  'bash -s -- '*) bash -c "$cmd" ;;
  'tar -C '*)
    mkdir -p "$state/payload"
    tar -xf - -C "$state/payload"
    touch "$state/sent" ;;
  'rm -rf '*) exit 0 ;;
  *) echo "unexpected fake ssh command: $cmd" >&2; exit 1 ;;
esac
SH
chmod +x "$work/bin/ssh"

reset_state() {
  rm -rf "$work/state" "$work/ws"
  mkdir -p "$work/state" "$work/ws/.workspace/autopilot" "$work/ws/.workspace/projects"
  echo '{"agterm_workspace":"example"}' > "$work/ws/.workspace/settings.json"
  echo '{"repos":[]}' > "$work/ws/.workspace/projects/example.json"
  touch "$work/ws/.workspace/autopilot/secrets.env"
  printf 'service:\n  source_dir: "%s/service"\n' "$(cd "$here/.." && pwd -P)" > "$work/ws/.workspace/autopilot/config.yaml"
  : > "$work/state/agtermctl.log"
  : > "$work/state/attaches.log"
  : > "$work/state/closes.log"
  : > "$work/state/selects.log"
}

write_two_windows() {
  local main_collapsed="${1:-false}" other_collapsed="${2:-false}" include_main="${3:-true}"
  cat > "$work/state/windows.json" <<'JSON'
{"result":{"windows":[{"id":"win-main","name":"Main","open":true,"active":false},{"id":"win-other","name":"Other","open":true,"active":true}]}}
JSON
  if [ "$include_main" = true ]; then
    cat > "$work/state/tree-win-main.json" <<JSON
{"result":{"tree":{"workspaces":[{"id":"ws-ex","name":"example","collapsed":$main_collapsed,"sessions":[{"id":"caller","active":true,"foreground":["claude"],"surfaces":[]},{"id":"loc-box-main","remoteSessionID":"box-main","remoteHost":"box","surfaces":[]}]}]}}}
JSON
  else
    cat > "$work/state/tree-win-main.json" <<JSON
{"result":{"tree":{"workspaces":[{"id":"ws-ex","name":"example","collapsed":$main_collapsed,"sessions":[{"id":"caller","active":true,"foreground":["claude"],"surfaces":[]}]}]}}}
JSON
  fi
  cat > "$work/state/tree-win-other.json" <<JSON
{"result":{"tree":{"workspaces":[{"id":"ws-other","name":"example","collapsed":$other_collapsed,"sessions":[{"id":"other-sess","active":true,"surfaces":[]}]}]}}}
JSON
}

write_box_tree() {
  cat > "$work/state/box-tree.json" <<'JSON'
{"result":{"tree":{"workspaces":[
  {"name":"example","sessions":[
    {"id":"box-main","name":"auto main","ended":false},
    {"id":"box-comp1","name":"viewer-1","parent":"box-run1","ended":false},
    {"id":"box-run1","name":"RUN-1","ended":false},
    {"id":"box-report","name":"report.html","content":"page","ended":false},
    {"id":"box-report-comp","name":"proof-report.html","content":"page","parent":"box-run1","ended":false},
    {"id":"box-ended","name":"RUN-0","ended":true}
  ]},
  {"name":"other","sessions":[
    {"id":"box-other","name":"other-run","ended":false}
  ]}
]}}}
JSON
}

# --- Test 1: fails when another frontmost window hides auto main, writes closed: true, or attaches into the wrong window ---
reset_state
write_two_windows false false true
write_box_tree
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=3 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
closed="$(jq -r '.closed // false' "$work/ws/.workspace/autopilot/remote-session.json")"
attaches="$(cat "$work/state/attaches.log")"
selects="$(cat "$work/state/selects.log")"
if [ "$closed" = false ] \
  && [ "$(printf '%s\n' "$attaches" | sed -n '1p')" = "win-main|ws-ex|box-run1|loc-box-run1" ] \
  && [ "$(printf '%s\n' "$attaches" | sed -n '2p')" = "win-main||box-comp1|loc-box-comp1" ] \
  && [ "$(wc -l < "$work/state/attaches.log" | tr -d ' ')" = 2 ] \
  && ! grep -q 'box-report' "$work/state/attaches.log" \
  && grep -qx 'win-main|caller' <<<"$selects"; then
  pass "multi-window targeting keeps auto main open and attaches runs + companions into win-main"
else
  fail "multi-window targeting" "closed=$closed attaches=[$attaches] selects=[$selects] log=[$(cat "$work/state/follow.log")]"
fi

# --- Test 2: fails when remote-session.json lacks window_id and follow.sh misses auto main in a non-frontmost open window ---
reset_state
write_two_windows false false true
write_box_tree
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller"}
JSON
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=1 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
saved_win="$(jq -r '.window_id // empty' "$work/ws/.workspace/autopilot/remote-session.json")"
if [ "$saved_win" = win-main ] && grep -qx 'win-main|ws-ex|box-run1|loc-box-run1' "$work/state/attaches.log"; then
  pass "missing window_id discovers auto main in non-frontmost window and persists window_id"
else
  fail "missing window_id discovery" "saved_win=$saved_win attaches=[$(cat "$work/state/attaches.log")]"
fi

# --- Test 3: fails when closing auto main across all open windows does not write closed: true and close box rows ---
reset_state
write_two_windows false false true
write_box_tree
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
echo 0 > "$work/state/tick-count"
cat > "$work/state/after-tick-hook" <<'SH'
#!/bin/bash
state="$FAKE_FOLLOW/state"
n="$(cat "$state/tick-count")"
n=$((n + 1))
echo "$n" > "$state/tick-count"
if [ "$n" = 1 ]; then
  # After tick 1 sees auto main and attaches box-run1, simulate the owner closing auto main row in win-main
  jq '(.result.tree.workspaces[].sessions) |= map(select(.remoteSessionID != "box-main"))' \
    "$state/tree-win-main.json" > "$state/tree-win-main.json.tmp" \
    && mv "$state/tree-win-main.json.tmp" "$state/tree-win-main.json"
fi
SH
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=6 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
closed="$(jq -r '.closed // false' "$work/ws/.workspace/autopilot/remote-session.json")"
if [ "$closed" = true ] && grep -qx 'win-main|loc-box-run1' "$work/state/closes.log"; then
  pass "closing auto main across all open windows writes closed: true and closes box rows"
else
  fail "genuine auto main close" "closed=$closed closes=[$(cat "$work/state/closes.log")] log=[$(cat "$work/state/follow.log")]"
fi

# --- Test 4: fails when follow.sh discards zmx attach stderr or attaches an orphan companion after parent attach fails ---
reset_state
write_two_windows false false true
write_box_tree
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
echo "ssh: connect to host box port 2222: Connection refused" > "$work/state/fail-attach-box-run1"
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=1 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
if grep -q 'Connection refused' "$work/state/follow.log" \
  && ! grep -q 'box-comp1' "$work/state/attaches.log"; then
  pass "failed zmx attach logs stderr and skips orphan companion"
else
  fail "failed attach logging" "log=[$(cat "$work/state/follow.log")] attaches=[$(cat "$work/state/attaches.log")]"
fi

# --- Test 5: fails when a folded workspace on the target window blocks attaches (the owner wants every box session shown) ---
reset_state
write_two_windows true false true
write_box_tree
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=2 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
if grep -qx 'win-main|ws-ex|box-run1|loc-box-run1' "$work/state/attaches.log"; then
  pass "folded workspace on target window still attaches every live box session"
else
  fail "folded target workspace must not block attaches" "attaches=[$(cat "$work/state/attaches.log")]"
fi

reset_state
write_two_windows false true true
write_box_tree
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=1 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
if grep -qx 'win-main|ws-ex|box-run1|loc-box-run1' "$work/state/attaches.log"; then
  pass "folded same-named workspace on another frontmost window does not block target window"
else
  fail "other window folded should not block target" "attaches=[$(cat "$work/state/attaches.log")]"
fi

# fails when an owner-closed page restores or unfolds a workspace whose terminal rows already exist.
reset_state
write_two_windows true false true
write_box_tree
jq '(.result.tree.workspaces[] | select(.id == "ws-ex") | .sessions) += [
  {id: "loc-box-run1", remoteSessionID: "box-run1", remoteHost: "box", surfaces: [], collapsed: true},
  {id: "loc-box-comp1", remoteSessionID: "box-comp1", remoteHost: "box", parent: "loc-box-run1", surfaces: []}
]' "$work/state/tree-win-main.json" > "$work/state/tree-win-main.json.tmp" \
  && mv "$work/state/tree-win-main.json.tmp" "$work/state/tree-win-main.json"
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=2 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
if [ ! -s "$work/state/attaches.log" ] \
  && jq -e 'all(.result.tree.workspaces[] | select(.id == "ws-ex"); .collapsed == true)
    and any(.result.tree.workspaces[].sessions[]; .remoteSessionID == "box-run1" and .collapsed == true)' \
    "$work/state/tree-win-main.json" >/dev/null \
  && ! grep -Eq 'zmx attach|workspace expand|session expand' "$work/state/agtermctl.log"; then
  pass "missing remote pages neither restore nor unfold existing terminal rows"
else
  fail "closed report restoration" "attaches=[$(cat "$work/state/attaches.log")]"
fi

# --- Test 6: fails when remote.sh omits window_id, leaves a stale follow.sh running, or drops live run sessions on startup ---
for harness in claude opencode antigravity; do
reset_state
write_two_windows false false false
write_box_tree
touch "$work/state/no-attach-workspace"
cat > "$HOME/.ssh/config" <<'CONF'
# autopilot-remote box begin
Host box
  ProxyJump host
  Port 2222
# autopilot-remote box end
CONF
echo '---' > "$HOME/.claude/skills/one/SKILL.md"
echo '---' > "$HOME/.agents/skills/example/one/SKILL.md"
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
# Spawn a real stale follow.sh holding follow.lock/pid with an old socket
AGTERM_SOCKET="$work/old.sock" AUTOPILOT_FOLLOW_POLL=1 AUTOPILOT_FOLLOW_TICKS=0 \
  bash "$here/follow.sh" "$work/ws" > "$work/state/stale-follow.log" 2>&1 &
stale_pid=$!
bg_pids+=("$stale_pid")
for _ in $(seq 30); do
  [ -f "$work/ws/.workspace/autopilot/follow.lock/pid" ] && break
  sleep 0.1
done
# Mock nohup so remote.sh itself must attach live sessions before exiting (not the background follower)
cat > "$work/bin/nohup" <<'SH'
#!/bin/bash
echo "$*" >> "$FAKE_FOLLOW/state/nohup.log"
exit 0
SH
chmod +x "$work/bin/nohup"
export FAKE_IMAGE_HASH="$(bash -c 'source "$1/box-image.sh"; box_image_hash' sh "$here")"
if (cd "$work/ws" && AGTERM_SESSION_ID=caller AGTERM_WINDOW_ID=win-main AGTERM_SOCKET="$work/new.sock" \
  OPENCODE_SESSION_ID= FAKE_HARNESS="$harness" bash "$here/remote.sh" --harness "$harness") > "$work/state/remote.log" 2>&1; then
  saved_win="$(jq -r '.window_id // empty' "$work/ws/.workspace/autopilot/remote-session.json")"
  stale_alive=0
  kill -0 "$stale_pid" 2>/dev/null && stale_alive=1
  if [ "$saved_win" = win-main ] \
    && [ "$stale_alive" = 0 ] \
    && grep -qx 'win-main||box-run1|loc-box-run1' "$work/state/attaches.log" \
    && jq -e 'any(.result.tree.workspaces[] | select(.id == "ws-ex") | .sessions[]; .remoteSessionID == "box-run1")' "$work/state/tree-win-main.json" >/dev/null \
    && grep -qx 'win-main||box-comp1|loc-box-comp1' "$work/state/attaches.log" \
    && ! grep -q 'box-ended' "$work/state/attaches.log" \
    && ! grep -q 'box-report' "$work/state/attaches.log" \
    && [ "$(tail -n 1 "$work/state/selects.log")" = "win-main|loc-box-main" ]; then
    pass "$harness remote.sh records window_id, stops stale follow.sh, and attaches live runs + companions on startup"
  else
    fail "remote.sh startup attach" "saved_win=$saved_win stale_alive=$stale_alive attaches=[$(cat "$work/state/attaches.log")] selects=[$(cat "$work/state/selects.log")]"
  fi
else
  fail "remote.sh exited non-zero" "$(cat "$work/state/remote.log")"
fi
# Fails when remote startup reports success with live runs still missing on the Mac.
jq '(.result.tree.workspaces[].sessions) |= map(select(.remoteSessionID != "box-run1" and .remoteSessionID != "box-comp1"))' \
  "$work/state/tree-win-main.json" > "$work/state/tree-win-main.json.tmp" \
  && mv "$work/state/tree-win-main.json.tmp" "$work/state/tree-win-main.json"
echo "ssh: connection refused" > "$work/state/fail-attach-box-run1"
if (cd "$work/ws" && AGTERM_SESSION_ID=caller AGTERM_WINDOW_ID=win-main AGTERM_SOCKET="$work/new.sock" \
  OPENCODE_SESSION_ID= FAKE_HARNESS="$harness" bash "$here/remote.sh" --harness "$harness") > "$work/state/remote-missing.log" 2>&1; then
  fail "$harness missing run verification" "remote.sh reported success despite a missing run"
elif grep -q 'live box sessions remain unattached' "$work/state/remote-missing.log"; then
  pass "$harness remote startup refuses success when a live run cannot attach"
else
  fail "$harness missing run verification" "$(cat "$work/state/remote-missing.log")"
fi
rm -f "$work/bin/nohup"
done

# --- Test 7: fails when reattach.sh leaves a stale follow.sh holding follow.lock or restarts a closed workspace ---
reset_state
write_two_windows false false true
write_box_tree
mkdir -p "$work/ws-closed/.workspace/autopilot"
echo '{"agterm_workspace":"closed-ws"}' > "$work/ws-closed/.workspace/settings.json"
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
cat > "$work/ws-closed/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main","closed":true}
JSON
jq -n --arg a "$work/ws" --arg b "$work/ws-closed" '{example: $a, "closed-ws": $b}' > "$HOME/.agents/sadensmol-workspaces.json"

AGTERM_SOCKET="$work/old.sock" AUTOPILOT_FOLLOW_POLL=1 AUTOPILOT_FOLLOW_TICKS=0 \
  bash "$here/follow.sh" "$work/ws" > "$work/state/stale-reattach.log" 2>&1 &
stale_pid2=$!
bg_pids+=("$stale_pid2")
for _ in $(seq 30); do
  [ -f "$work/ws/.workspace/autopilot/follow.lock/pid" ] && break
  sleep 0.1
done
cat > "$work/bin/nohup" <<'SH'
#!/bin/bash
echo "$*" >> "$FAKE_FOLLOW/state/reattach-nohup.log"
state="$FAKE_FOLLOW/state"
jq '(.result.tree.workspaces[].sessions) |= map(select(.remoteSessionID != "box-run1" and .remoteSessionID != "box-comp1"))' \
  "$state/tree-win-main.json" > "$state/tree-win-main.json.tmp" \
  && mv "$state/tree-win-main.json.tmp" "$state/tree-win-main.json"
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=1 "$@"
rc=$?
touch "$state/reattach-finished"
exit "$rc"
SH
chmod +x "$work/bin/nohup"
bash "$here/reattach.sh" > "$work/state/reattach.log" 2>&1
for _ in $(seq 50); do
  [ -f "$work/state/reattach-finished" ] && break
  sleep 0.1
done
rm -f "$work/bin/nohup"
stale_alive2=0
kill -0 "$stale_pid2" 2>/dev/null && stale_alive2=1
if [ "$stale_alive2" = 0 ] \
  && grep -q "follow.sh $work/ws" "$work/state/reattach-nohup.log" \
  && ! grep -q "ws-closed" "$work/state/reattach-nohup.log" \
  && [ -f "$work/state/reattach-finished" ] \
  && ! grep -q 'box-report' "$work/state/attaches.log" \
  && jq -e 'any(.result.tree.workspaces[].sessions[]; .remoteSessionID == "box-run1")
    and any(.result.tree.workspaces[].sessions[]; .remoteSessionID == "box-comp1")' "$work/state/tree-win-main.json" >/dev/null; then
  pass "reattach.sh restores terminal rows without pages and skips closed workspaces"
else
  fail "reattach.sh behavior" "stale_alive=$stale_alive2 launched=[$(cat "$work/state/reattach-nohup.log" 2>/dev/null)]"
fi

# Fails when an older Mac rejects workspace-targeted attach and the follower leaves runs missing or in another workspace.
reset_state
write_two_windows false false true
write_box_tree
touch "$work/state/no-attach-workspace"
jq '.result.tree.workspaces = [{id: "ws-unrelated", name: "unrelated", sessions: []}] + .result.tree.workspaces' \
  "$work/state/tree-win-main.json" > "$work/state/tree-win-main.json.tmp" \
  && mv "$work/state/tree-win-main.json.tmp" "$work/state/tree-win-main.json"
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main","after":"caller","window_id":"win-main"}
JSON
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=1 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
if jq -e 'any(.result.tree.workspaces[] | select(.id == "ws-ex") | .sessions[]; .remoteSessionID == "box-run1")' \
  "$work/state/tree-win-main.json" >/dev/null \
  && ! jq -e 'any(.result.tree.workspaces[] | select(.id == "ws-unrelated") | .sessions[]; .remoteSessionID == "box-run1")' \
    "$work/state/tree-win-main.json" >/dev/null; then
  pass "older Macs attach runs and move them into the workspace of auto main"
else
  fail "older Mac workspace attach" "log=[$(cat "$work/state/follow.log")]"
fi

# Fails when a box-side auto main harness switch closes Mac run rows instead of re-targeting remote-session.json.
reset_state
write_two_windows false false true
cat > "$work/state/box-tree.json" <<'JSON'
{"ok":true,"result":{"tree":{"workspaces":[{"id":"bws-1","name":"example","sessions":[
  {"id":"box-main-new","name":"auto main","content":"terminal","ended":false},
  {"id":"box-run1","name":"auto ACM-1","content":"terminal","ended":false}
]}]}}}
JSON
cat > "$work/ws/.workspace/autopilot/remote-session.json" <<'JSON'
{"box_alias":"box","box_session_id":"box-main-old","after":"caller","window_id":"win-main"}
JSON
AUTOPILOT_FOLLOW_POLL=0 AUTOPILOT_FOLLOW_TICKS=1 run_follow "$work/ws" > "$work/state/follow.log" 2>&1
if [ "$(jq -r '.box_session_id' "$work/ws/.workspace/autopilot/remote-session.json")" = "box-main-new" ] \
  && grep -q "re-targeted auto main to box-main-new" "$work/state/follow.log" \
  && grep -q "box session box-run1 is shown" "$work/state/follow.log" \
  && ! grep -q "box session box-run1 ended" "$work/state/follow.log"; then
  pass "box-side auto main switch re-targets remote-session.json without closing Mac run rows"
else
  fail "box-side auto main switch retarget" "log=[$(cat "$work/state/follow.log")] json=[$(cat "$work/ws/.workspace/autopilot/remote-session.json")]"
fi

exit "$fails"
