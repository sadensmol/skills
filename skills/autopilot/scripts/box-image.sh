# box-image.sh — sourced by remote-setup.sh and remote.sh: the build context of the box image and its
# fingerprint. The image keeps the fingerprint it was built from in /etc/autopilot-remote-image, so
# `remote` sees a box whose image is older than this skill's remote/ folder and rebuilds it.
box_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../remote" && pwd -P)"
box_files=(Dockerfile autopilot-disk autopilot-lock autopilot-ssh-keys.service autopilot-disk-close.service
  autopilot-oom-guard autopilot-oom-guard.service autopilot-oom.conf)
box_image_file=/etc/autopilot-remote-image

# box_image_hash prints the sha256 of the names and contents of the build context, in a fixed order.
box_image_hash() {
  local f
  for f in "${box_files[@]}"; do
    printf '%s\n' "$f"
    cat "$box_dir/$f"
  done | if command -v sha256sum >/dev/null; then sha256sum; else shasum -a 256; fi | cut -d' ' -f1
}
