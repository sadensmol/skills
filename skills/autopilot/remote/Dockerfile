# The autopilot remote box: agterm-server, Claude Code, OpenCode, Antigravity, gh and the project toolchains under systemd,
# reached over ssh. It holds no secret: logins and workspaces live on the encrypted disk that the  # pragma: allowlist secret
# `/autopilot remote` session opens after each start; its steps come from the skill, never from this image.
FROM ubuntu:24.04

ARG GO_VERSION=1.27.4
ARG GH_VERSION=2.104.0
# 25 or later: the node:test junit reporter names the test file only from Node 25 (the gate probes it)
ARG NODE_MAJOR=26
ARG NVIDIA_CTK_VERSION=1.19.1-1
ARG BOX_USER=agent

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update -qq \
 && apt-get install -y -qq --no-install-recommends \
      systemd systemd-sysv dbus dbus-user-session openssh-server sudo \
      zsh bash procps less vim-tiny jq git make gcc libc6-dev sqlite3 curl ca-certificates gnupg \
      cryptsetup dmsetup e2fsprogs util-linux psmisc python3 python3-venv docker.io docker-compose-v2 \
 && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_*

RUN arch="$(dpkg --print-architecture)" \
 && curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${arch}.tar.gz" | tar -xz -C /usr/local \
 && curl -fsSL "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_${arch}.tar.gz" \
    | tar -xz -C /tmp \
 && install -m 0755 "/tmp/gh_${GH_VERSION}_linux_${arch}/bin/gh" /usr/local/bin/gh \
 && rm -rf /tmp/gh_* \
 && curl -fsSL "https://deb.nodesource.com/setup_${NODE_MAJOR}.x" | bash - >/dev/null \
 && apt-get install -y -qq --no-install-recommends nodejs \
 && rm -rf /var/lib/apt/lists/* \
 && curl -fsSL https://astral.sh/uv/install.sh | env UV_INSTALL_DIR=/usr/local/bin INSTALLER_NO_MODIFY_PATH=1 sh \
 && npm install -g --silent @anthropic-ai/claude-code @opencode/cli \
 && npm cache clean --force
ENV PATH=/usr/local/go/bin:$PATH

# The GPU runtime for the box's own Docker. It gives a GPU only when setup mounts the host's GPU
# files and the host's toolkit config into the box; on a host without them it stays unused.
RUN curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey \
    | gpg --dearmor -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg \
 && echo 'deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://nvidia.github.io/libnvidia-container/stable/deb/$(ARCH) /' \
    > /etc/apt/sources.list.d/nvidia-container-toolkit.list \
 && apt-get update -qq \
 && apt-get install -y -qq --no-install-recommends \
      "nvidia-container-toolkit=${NVIDIA_CTK_VERSION}" "nvidia-container-toolkit-base=${NVIDIA_CTK_VERSION}" \
      "libnvidia-container-tools=${NVIDIA_CTK_VERSION}" "libnvidia-container1=${NVIDIA_CTK_VERSION}" \
 && rm -rf /var/lib/apt/lists/*

# cloudflared: the service's quick tunnels (`test_page.tunnel: cloudflared`), so the test page and the test app
# open from a browser that does not reach the host on its network.
RUN curl -fsSL https://pkg.cloudflare.com/cloudflare-main.gpg -o /usr/share/keyrings/cloudflare-main.gpg \
 && echo 'deb [signed-by=/usr/share/keyrings/cloudflare-main.gpg] https://pkg.cloudflare.com/cloudflared noble main' \
    > /etc/apt/sources.list.d/cloudflared.list \
 && apt-get update -qq \
 && apt-get install -y -qq --no-install-recommends cloudflared \
 && rm -rf /var/lib/apt/lists/*

# Claude Code and agy never update themselves while a run works: Claude Code comes with the image, and agy is updated
# at most once a day when a box session starts (skills/antigravity/scripts/ensure-agy.sh, from scripts/box-session.sh).
RUN printf 'export PATH="/usr/local/go/bin:$HOME/go/bin:$HOME/.local/bin:$PATH"\nexport DISABLE_AUTOUPDATER=1\nexport AGY_CLI_DISABLE_AUTO_UPDATE=1\nexport CLAUDE_CONFIG_DIR="$HOME/.claude"\n' \
    | tee /etc/profile.d/autopilot.sh >> /etc/zsh/zshenv

# The box user: lingering for its systemd user manager (agterm-server), docker access for its own engine,
# and root only for opening and closing the disk.
RUN useradd -m -s /bin/zsh "$BOX_USER" \
 && usermod -aG docker "$BOX_USER" \
 && mkdir -p /var/lib/systemd/linger && touch "/var/lib/systemd/linger/$BOX_USER" \
 && printf '%s ALL=(root) NOPASSWD: /usr/local/sbin/autopilot-disk\n' "$BOX_USER" > /etc/sudoers.d/autopilot \
 && chmod 0440 /etc/sudoers.d/autopilot \
 && touch "/home/$BOX_USER/.zshrc" && chown "$BOX_USER:$BOX_USER" "/home/$BOX_USER/.zshrc"

# Antigravity (`agy`): Google's official installer puts the binary in the box user's ~/.local/bin. The home volume
# keeps the copy of its first start, so the box session also installs or updates it (ensure-agy.sh).
USER $BOX_USER
RUN curl -fsSL https://antigravity.google/cli/install.sh -o /tmp/agy-install.sh \
 && bash /tmp/agy-install.sh \
 && rm -f /tmp/agy-install.sh
USER root

# sshd: key login only; the host key and the authorized key live in the state volume.
RUN printf '%s\n' \
      'HostKey /var/lib/autopilot-remote/ssh/ssh_host_ed25519_key' \
      'AuthorizedKeysFile /var/lib/autopilot-remote/ssh/authorized_keys' \
      'PasswordAuthentication no' 'KbdInteractiveAuthentication no' 'PermitRootLogin no' \
      "AllowUsers $BOX_USER" > /etc/ssh/sshd_config.d/autopilot.conf

# Docker in the box starts only after the disk is open, with its data on the disk. The containerd image
# store is off: it keeps layers in /var/lib/containerd on the box's overlay root, where overlay mounts fail.
RUN mkdir -p /etc/docker \
 && printf '{"data-root": "/secure/docker", "features": {"containerd-snapshotter": false}, "runtimes": {"nvidia": {"path": "nvidia-container-runtime", "runtimeArgs": []}}}\n' \
    > /etc/docker/daemon.json \
 && systemctl disable docker.service docker.socket containerd.service >/dev/null 2>&1 || true
RUN mkdir -p /etc/systemd/system/docker.service.d \
 && printf '[Service]\nExecStartPre=/sbin/ldconfig\n' > /etc/systemd/system/docker.service.d/ldconfig.conf

COPY autopilot-disk /usr/local/sbin/autopilot-disk
COPY autopilot-lock /usr/local/bin/
COPY autopilot-ssh-keys.service autopilot-disk-close.service /etc/systemd/system/
RUN chmod 0755 /usr/local/sbin/autopilot-disk /usr/local/bin/autopilot-lock \
 && systemctl enable autopilot-ssh-keys.service autopilot-disk-close.service ssh.service >/dev/null 2>&1

# Out of memory, the kernel ends a task, never a control room: the guard keeps `auto main` and the service at
# oom_score_adj -1000, and a killed process takes only itself down, not the rest of its agterm session.
COPY autopilot-oom-guard /usr/local/sbin/autopilot-oom-guard
COPY autopilot-oom-guard.service /etc/systemd/system/
COPY autopilot-oom.conf /etc/systemd/user.conf.d/autopilot-oom.conf
RUN chmod 0755 /usr/local/sbin/autopilot-oom-guard \
 && systemctl enable autopilot-oom-guard.service >/dev/null 2>&1

# The fingerprint of the build context (scripts/box-image.sh): `remote` rebuilds a box whose image is older.
ARG IMAGE_HASH=unknown
RUN printf '%s\n' "$IMAGE_HASH" > /etc/autopilot-remote-image

STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
