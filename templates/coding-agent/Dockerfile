# Sandbox image with coding agents, toolchains, Postgres and Redis.
# Build context is the repository root; scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/coding-agent/Dockerfile -t safepit-coding-agent:$ARCH .
# `make build-guest ARCH=$ARCH` first makes bin/guest-agent-linux-$ARCH, and
# bin/safepit-init-linux-$ARCH, which is PID 1 on Firecracker.
#
# ENV has no effect here: only the filesystem reaches the sandbox. What a
# command needs has to be on the default PATH.
FROM golang:1.27-trixie AS go

FROM node:24-trixie-slim

ARG GUEST_ARCH=amd64
# 0: without the agents that only their makers may distribute (vendor-agents).
ARG VENDOR_AGENTS=1

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      build-essential \
      ca-certificates \
      curl \
      git \
      iproute2 \
      jq \
      less \
      libatomic1 \
      openssh-client \
      openssh-server \
      pkg-config \
      postgresql \
      procps \
      python3 \
      python3-pip \
      python3-venv \
      redis-server \
      ripgrep \
      unzip \
 && rm -rf /var/lib/apt/lists/* \
 && rm -f /etc/ssh/ssh_host_*

COPY --from=go /usr/local/go /usr/local/go
RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/

# Pinned: a new version of an agent may use another host, header or variable.
# scripts/agent-probe checks these against the credential proxy.
RUN npm install -g --no-fund --no-audit \
      @openai/codex@0.180.0 \
      @google/gemini-cli@0.74.1 \
      opencode-ai@1.19.6 \
 && npm cache clean --force

# --chmod, here and below: COPY keeps the modes of the checkout. With those of
# umask 077 dev could not read the configuration of Codex, which then did not start.
COPY --chmod=go+rX,go-w templates/coding-agent/agy /usr/local/bin/agy

# dev, the user of SSH sessions, in place of the image's node (the same uid).
# Not locked: sshd runs without PAM. tty: sshd, as dev, gives the terminals of
# its sessions to that group.
RUN userdel -r node \
 && useradd --create-home --uid 1000 --shell /bin/bash --groups tty dev \
 && usermod -p '*' dev

# Claude Code starts without its first-run screens, and takes
# --dangerously-skip-permissions from root, the user of `sp exec`. The settings
# are for root only.
COPY --chmod=go+rX,go-w templates/coding-agent/claude.json /root/.claude.json
COPY --chmod=go+rX,go-w templates/coding-agent/claude.json /home/dev/.claude.json
COPY --chmod=go+rX,go-w templates/coding-agent/claude-settings.json /root/.claude/settings.json

# What the agents have to know about the sandbox that they are in: how to ask for
# more memory, for one. Claude Code reads the first place, the others the second.
# The home of dev is made dev's below.
COPY --chmod=go+rX,go-w cmd/sp/skill/SKILL.md /root/.claude/skills/safepit/SKILL.md
COPY --chmod=go+rX,go-w cmd/sp/skill/SKILL.md /root/.agents/skills/safepit/SKILL.md
COPY --chmod=go+rX,go-w cmd/sp/skill/SKILL.md /home/dev/.claude/skills/safepit/SKILL.md
COPY --chmod=go+rX,go-w cmd/sp/skill/SKILL.md /home/dev/.agents/skills/safepit/SKILL.md

# Codex without its background server. The check: an unknown name is ignored.
COPY --chmod=go+rX,go-w templates/coding-agent/codex.toml /etc/codex/config.toml
RUN home="$(mktemp -d)" \
 && CODEX_HOME="$home" codex features list | grep -Eq '^daemon_auto_start .* false$' \
 && rm -rf "$home"

COPY --chmod=go+rX,go-w templates/coding-agent/dev-services /usr/local/bin/dev-services
COPY --chmod=go+rX,go-w templates/coding-agent/dev-ssh /usr/local/bin/dev-ssh
COPY --chmod=go+rX,go-w templates/coding-agent/dev-sshd_config /etc/ssh/dev-sshd_config

# Development databases, reachable only from inside the sandbox: no password on
# loopback, the superusers dev and root and an empty database app. They are
# dev's, so that an SSH session can start them, as root still can.
RUN chmod 0755 /usr/local/bin/dev-services /usr/local/bin/agy /usr/local/bin/dev-ssh \
 && chmod 0644 /etc/ssh/dev-sshd_config \
 && ver="$(ls /usr/lib/postgresql)" \
 && pg_dropcluster "$ver" main \
 && pg_createcluster --user dev --group dev "$ver" main -- --auth=trust \
 && chown -R dev:dev /var/lib/redis /var/log/redis /etc/redis \
 && setpriv --reuid dev --regid dev --init-groups sh -ec ' \
      dev-services start; createuser -h 127.0.0.1 --superuser root; createdb -h 127.0.0.1 app; dev-services stop'

# /workspace is dev's, and `sp exec` runs as root: git refuses a repository of
# another user's, so root's git is told that this one directory is safe. Only
# /workspace itself, not what is under it, and never '*'.
RUN mkdir -p /workspace \
 && chown -R dev:dev /home/dev /workspace \
 && git config --system --add safe.directory /workspace

COPY --chmod=go+rX,go-w templates/coding-agent/vendor-agents /usr/local/lib/safepit/vendor-agents
RUN chmod 0755 /usr/local/lib/safepit/vendor-agents \
 && if [ "$VENDOR_AGENTS" != 0 ]; then /usr/local/lib/safepit/vendor-agents; fi

# Every agent, for dev in a login shell with nothing else set, as an editor's
# terminal or T3 Code starts them (vendor-agents checks its own). And no host key
# of the build: dev-ssh makes one per sandbox at its first start.
RUN for a in codex gemini opencode; do \
      setpriv --reuid dev --regid dev --init-groups env -i HOME=/home/dev USER=dev LOGNAME=dev \
        sh -lc "command -v $a" >/dev/null || { echo "$a is not on dev's PATH (sh -lc)" >&2; exit 1; }; \
    done \
 && ! ls /etc/ssh/ssh_host_* /etc/ssh/dev-ssh 2>/dev/null

COPY bin/guest-agent-linux-${GUEST_ARCH} /sbin/guest-agent
COPY bin/safepit-init-linux-${GUEST_ARCH} /sbin/safepit-init
RUN chmod 0755 /sbin/guest-agent /sbin/safepit-init

WORKDIR /workspace
USER root
