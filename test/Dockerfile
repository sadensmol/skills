# Test image for the skills repository.
#
# Carries all four harness CLIs (Antigravity's `agy` from Google's own installer) and the tools this repository's own hooks need
# (git for the pre-commit hook, python3 for the secret scanner and the Codex
# agent generator, jq for the assertions). Nothing repository-specific is baked
# in: the repository under test is mounted at run time, so the image is rebuilt
# only when a version below changes.
FROM node:22-slim

ARG CLAUDE_CODE_VERSION=2.1.276
ARG OPENCODE_VERSION=2.5.1
ARG CODEX_VERSION=0.155.1
ARG SKILLS_CLI_VERSION=1.7.0

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates curl git jq python3 \
    && rm -rf /var/lib/apt/lists/*

RUN npm install -g \
        "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
        "@opencode/cli@${OPENCODE_VERSION}" \
        "@openai/codex@${CODEX_VERSION}" \
        "skills@${SKILLS_CLI_VERSION}"

# UID 1000 is the base image's `node` user, so the agent user takes 1001.
RUN useradd -m -u 1001 agent \
    && mkdir -p /home/agent/repo /home/agent/.claude /home/agent/.agents \
                /home/agent/.config/opencode /home/agent/.codex \
    && chown -R agent:agent /home/agent

USER agent
ENV HOME=/home/agent
WORKDIR /home/agent

# Antigravity ships no npm package: Google's installer puts `agy` in ~/.local/bin.
RUN curl -fsSL https://antigravity.google/cli/install.sh | bash -s -- --dir /home/agent/.local/bin \
    && /home/agent/.local/bin/agy --version
ENV PATH=/home/agent/.local/bin:$PATH

CMD ["/home/agent/test/run-tests.sh"]
