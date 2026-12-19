#!/usr/bin/env bash
# Tests of sync-skills.sh this Mac -> box, with the box as a local folder behind a fake ssh. Run: bash sync-skills.test.sh
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd -P)"
t="$(cd "$(mktemp -d)" && pwd -P)"; trap 'rm -rf "$t"' EXIT
fails=0
eq() { if [ "$1" = "$2" ]; then echo "ok   $3"; else echo "FAIL $3: got '$1', want '$2'"; fails=1; fi; }
g() { git -C "$1" -c user.name=t -c user.email=t@example.com "${@:2}"; }

export HOME="$t/home" AUTOPILOT_HARNESS=claude
mkdir -p "$t/bin" "$HOME/.claude/skills" "$t/ws/.workspace/autopilot" "$t/box"
# the fake ssh drops its options and the alias, and runs the command here
cat > "$t/bin/ssh" <<'SH'
#!/usr/bin/env bash
while [ "${1:-}" = -o ]; do shift 2; done; shift; HOME="$BOX_HOME" exec bash -c "$*"
SH
chmod +x "$t/bin/ssh"; export PATH="$t/bin:$PATH" BOX_HOME="$t/boxhome"; mkdir -p "$BOX_HOME"
printf 'box_alias: "box"\nbox_folder: "%s"\n' "$t/box" > "$t/ws/.workspace/autopilot/remote.yaml"

mac="$t/ws/repo"; mkdir -p "$mac/demo"; echo v1 > "$mac/demo/SKILL.md"
g "$mac" init -q -b main; g "$mac" remote add origin https://github.com/acme/repo.git
g "$mac" add -A; g "$mac" commit -qm one
ln -s "$mac/demo" "$HOME/.claude/skills/demo"
box="$t/box/repo"; git clone -q "$mac" "$box"

sync() { (cd "$t/ws" && bash "$here/sync-skills.sh" --to-box 2>&1); }

echo v22 > "$mac/demo/SKILL.md"
out="$(sync)"
eq "$(cat "$box/demo/SKILL.md")" v22 "a box at this Mac's commit gets this Mac's files"

echo box-newer > "$box/demo/SKILL.md"; g "$box" commit -qam newer
echo v333 > "$mac/demo/SKILL.md"
out="$(sync)"
eq "$(cat "$box/demo/SKILL.md")" box-newer "a box with newer commits keeps its files"
eq "$(grep -c 'the box has commits this Mac lacks' <<<"$out")" 1 "it says why it sent nothing"

g "$mac" checkout -q -- demo/SKILL.md; g "$mac" pull -q --ff-only "$box" main; echo v4444 > "$mac/demo/SKILL.md"
out="$(sync)"
eq "$(cat "$box/demo/SKILL.md")" v4444 "after the pull this Mac's files go to the box again"

exit "$fails"
