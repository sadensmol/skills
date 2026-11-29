#!/usr/bin/env bash
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd -P)"
base="${AUTOPILOT_TEST_TMPDIR:-$PWD/.scratch}"
mkdir -p "$base"
work="$(mktemp -d "$base/autopilot-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT
export HOME="$work/home" FAKE_AUTOPILOT_TEST="$work"
mkdir -p "$HOME/.ssh" "$HOME/.local/bin" "$HOME/.agents/skills/example/one" \
  "$HOME/.config/opencode/agents" "$HOME/.config/opencode/command" "$work/bin" \
  "$work/ws/.workspace/autopilot" "$work/ws/.workspace/projects"
export PATH="$work/bin:$PATH" AGTERMCTL=agtermctl AGTERM_SESSION_ID=caller \
  AGTERM_WINDOW_ID=window AGTERM_SOCKET="$work/socket" AGTERM_PANE=left
unset AUTOPILOT_HARNESS AGTERM_PANE_ID
cat > "$work/bin/agtermctl" <<'SH'
#!/bin/bash
case "$1 $2" in
  'tree --json') cat "$FAKE_AUTOPILOT_TEST/tree.json" ;;
  'hooks list') echo '{"result":{"hooks":{"path":""}}}' ;;
  'zmx attach') echo '{"result":{"id":"local-box"}}' ;;
  'session new')
    while [ "$1" != --command ]; do shift; done
    printf '%s' "$2" > "$FAKE_AUTOPILOT_TEST/remote-command"
    echo '{"result":{"id":"box-main"}}' ;;
  *) echo '{"result":{}}' ;;
esac
SH
chmod +x "$work/bin/agtermctl"
cp "$work/bin/agtermctl" "$HOME/.local/bin/agtermctl"
cat > "$work/tree.json" <<'JSON'
{"result":{"tree":{"workspaces":[{"sessions":[{"id":"selected","active":true,"foreground":["claude"]},{"id":"caller","active":false,"foreground":["/bin/opencode"],"splitForeground":["claude"],"surfaces":[{"paneID":"left-id","kind":"left"},{"paneID":"right-id","kind":"right"}]}]}]}}}
JSON
[ "$(bash "$here/harness.sh")" = opencode ]
[ "$(AGTERM_PANE=right bash "$here/harness.sh")" = claude ]
[ "$(AGTERM_PANE_ID=right-id bash "$here/harness.sh")" = claude ]
cp "$work/tree.json" "$work/known-tree.json"
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["node","/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"]}]}]}}}' > "$work/tree.json"
[ "$(bash "$here/harness.sh")" = claude ]
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller","foreground":["vim"]}]}]}}}' > "$work/tree.json"
if bash "$here/harness.sh" >/dev/null 2>&1; then echo 'unsupported caller accepted' >&2; exit 1; fi
echo '{"result":{"tree":{"workspaces":[{"sessions":[{"id":"caller"}]}]}}}' > "$work/tree.json"
[ "$(AUTOPILOT_HARNESS=opencode bash "$here/harness.sh")" = opencode ]
cp "$work/known-tree.json" "$work/tree.json"
echo 'caller and pane detection: PASS'

cat > "$work/bin/ssh" <<'SH'
#!/bin/bash
cmd="${!#}"
case "$cmd" in
  true|'test -x '*) exit 0 ;;
  'printf %s "$HOME"') printf '%s' "$FAKE_AUTOPILOT_TEST/box-home" ;;
  'cat /etc/autopilot-remote-image'*) printf '%s\n' "$FAKE_IMAGE_HASH" ;;
  'cat $HOME/.autopilot-remote-'*)
    if [ -f "$FAKE_AUTOPILOT_TEST/sent" ]; then echo done; else echo connected; fi ;;
  *'agtermctl tree --json'*) echo '{"result":{"tree":{"workspaces":[]}}}' ;;
  'bash -s -- '*) bash -c "$cmd" ;;
  'tar -C '*)
    mkdir -p "$FAKE_AUTOPILOT_TEST/payload"
    tar -xf - -C "$FAKE_AUTOPILOT_TEST/payload"
    touch "$FAKE_AUTOPILOT_TEST/sent" ;;
  'rm -rf '*) exit 0 ;;
  *) echo "unexpected fake ssh command: $cmd" >&2; exit 1 ;;
esac
SH
cat > "$work/bin/nohup" <<'SH'
#!/bin/sh
exit 0
SH
chmod +x "$work/bin/ssh" "$work/bin/nohup"
cat > "$HOME/.ssh/config" <<'CONF'
# autopilot-remote box begin
Host box
  ProxyJump host
  Port 2222
# autopilot-remote box end
CONF
echo '{"agterm_workspace":"example"}' > "$work/ws/.workspace/settings.json"
echo '{"repos":[]}' > "$work/ws/.workspace/projects/example.json"
printf 'service:\n  source_dir: "%s/service"\n' "$(cd "$here/.." && pwd -P)" > "$work/ws/.workspace/autopilot/config.yaml"
touch "$work/ws/.workspace/autopilot/secrets.env"
echo '{"model":"provider/model"}' > "$HOME/.config/opencode/opencode.json"
echo '---' > "$HOME/.config/opencode/agents/custom.md"
echo 'Load the autopilot skill.' > "$HOME/.config/opencode/command/autopilot.md"
echo '---' > "$HOME/.agents/skills/example/one/SKILL.md"
export FAKE_IMAGE_HASH="$(bash -c 'source "$1/box-image.sh"; box_image_hash' sh "$here")"
if ! (cd "$work/ws" && bash "$here/remote.sh") > "$work/remote.log" 2>&1; then
  cat "$work/remote.log" >&2
  exit 1
fi
payload="$work/payload"
[ "$(jq -r .model "$payload/home/.config/opencode/opencode.json")" = provider/model ]
[ -f "$payload/home/.config/opencode/agents/custom.md" ]
[ -f "$payload/home/.config/opencode/commands/autopilot.md" ]
[ ! -e "$payload/home/.claude" ]
tar -tf "$payload/copies.tar" | grep -q 'example/one/SKILL.md'
grep -q '/harness/opencode/install.sh' "$payload/manifest"
if grep -q '/harness/claude-code/install.sh' "$payload/manifest"; then exit 1; fi
grep -q '^harness: "opencode"$' "$work/ws/.workspace/autopilot/remote.yaml"
grep -q opencode "$work/remote-command"
grep -q 'AUTO_MAIN=local-box' "$work/remote.log"
echo 'remote OpenCode transfer and launch: PASS'
