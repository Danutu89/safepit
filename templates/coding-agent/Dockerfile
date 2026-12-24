# Sandbox image with coding agents, toolchains, Postgres and Redis.
# Build context is the repository root; scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/coding-agent/Dockerfile -t safepit-coding-agent:$ARCH .
# bin/guest-agent-linux-$ARCH is produced first by `make build-guest ARCH=$ARCH`.
#
# ENV has no effect here: only the filesystem reaches the sandbox. What a
# command needs has to be on the default PATH.
FROM golang:1.27-trixie AS go

FROM node:24-trixie-slim

ARG GUEST_ARCH=amd64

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
      @anthropic-ai/claude-code@2.1.357 \
      @openai/codex@0.180.0 \
      @google/gemini-cli@0.74.1 \
      opencode-ai@1.19.6 \
 && npm cache clean --force

# agy (Antigravity CLI) is not on npm. URLs and hashes are those of its installer.
RUN set -eu; \
    base=https://storage.googleapis.com/antigravity-public/antigravity-cli/1.6.3-6436761342181376; \
    case "$GUEST_ARCH" in \
      amd64) path=linux-x64/cli_linux_x64.tar.gz; sum=1896de6a1430d1d3d2441dacba76750fa1c525186acb7bdba4fd1a17d727417d ;; \
      arm64) path=linux-arm/cli_linux_arm64.tar.gz; sum=5706f8bdf8214035790e93fd4c334a330c139fe1b1812ec56eb41c0d322e6fac ;; \
      *) echo "agy: no build for $GUEST_ARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/agy.tar.gz "$base/$path"; \
    echo "$sum  /tmp/agy.tar.gz" | sha256sum -c -; \
    mkdir -p /usr/local/lib/agy; \
    tar -xzf /tmp/agy.tar.gz -C /usr/local/lib/agy antigravity; \
    mv /usr/local/lib/agy/antigravity /usr/local/lib/agy/agy; \
    rm /tmp/agy.tar.gz
COPY templates/coding-agent/agy /usr/local/bin/agy

# dev, the user of SSH sessions, in place of the image's node (the same uid).
# Not locked: sshd runs without PAM. tty: sshd, as dev, gives the terminals of
# its sessions to that group.
RUN userdel -r node \
 && useradd --create-home --uid 1000 --shell /bin/bash --groups tty dev \
 && usermod -p '*' dev

# Claude Code starts without its first-run screens, and takes
# --dangerously-skip-permissions from root, the user of `sp exec`. The settings
# are for root only.
COPY templates/coding-agent/claude.json /root/.claude.json
COPY templates/coding-agent/claude.json /home/dev/.claude.json
COPY templates/coding-agent/claude-settings.json /root/.claude/settings.json

# Codex without its background server. The check: an unknown name is ignored.
COPY templates/coding-agent/codex.toml /etc/codex/config.toml
RUN home="$(mktemp -d)" \
 && CODEX_HOME="$home" codex features list | grep -Eq '^daemon_auto_start .* false$' \
 && rm -rf "$home"

COPY templates/coding-agent/dev-services /usr/local/bin/dev-services
COPY templates/coding-agent/dev-ssh /usr/local/bin/dev-ssh
COPY templates/coding-agent/dev-sshd_config /etc/ssh/dev-sshd_config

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

# Every agent, for dev in a login shell with nothing else set, as an editor's
# terminal or T3 Code starts them. And no host key of the build: dev-ssh makes
# one per sandbox at its first start.
RUN for a in claude codex gemini opencode agy; do \
      setpriv --reuid dev --regid dev --init-groups env -i HOME=/home/dev USER=dev LOGNAME=dev \
        sh -lc "command -v $a" >/dev/null || { echo "$a is not on dev's PATH (sh -lc)" >&2; exit 1; }; \
    done \
 && ! ls /etc/ssh/ssh_host_* /etc/ssh/dev-ssh 2>/dev/null

COPY bin/guest-agent-linux-${GUEST_ARCH} /sbin/guest-agent
RUN chmod 0755 /sbin/guest-agent

WORKDIR /workspace
USER root
