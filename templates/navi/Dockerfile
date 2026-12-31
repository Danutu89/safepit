# Sandbox image for Navi runner sandboxes: coding agents, Node, Python, Go,
# Postgres, Redis, Docker (Firecracker only), Google Chrome, Bun, GitHub CLI,
# navi-runner and SSH as dev.
# Build context is the repository root; scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/navi/Dockerfile -t safepit-navi:$ARCH .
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
# Override for a mirror or a pinned release of the runner.
ARG NAVI_RUNNER_BASE=https://s3.navitech.cloud/navi-releases/runner/latest
ARG BUN_VERSION=1.4.3
ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      build-essential \
      ca-certificates \
      curl \
      ffmpeg \
      fonts-liberation \
      fonts-noto-color-emoji \
      git \
      gnupg \
      iproute2 \
      iptables \
      jq \
      less \
      libatomic1 \
      libglib2.0-bin \
      openssh-client \
      openssh-server \
      p11-kit-modules \
      pkg-config \
      postgresql \
      procps \
      python3 \
      python3-pip \
      python3-venv \
      redis-server \
      ripgrep \
      socat \
      sudo \
      tigervnc-standalone-server \
      unzip \
      xauth \
      xdg-utils \
      xvfb \
  && rm -rf /var/lib/apt/lists/* \
  && rm -f /etc/ssh/ssh_host_*

# Google Chrome, for Navi's browser tools. Its apt repository has both arches.
# Its window needs a screen: xvfb, which dev-navi starts. Xvnc, xauth and ffmpeg
# are for the runner itself: the screen on which you log in to a site from Navi.
RUN install -d /etc/apt/keyrings \
 && curl -fsSL -o /etc/apt/keyrings/google.asc https://dl.google.com/linux/linux_signing_key.pub \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/google.asc] https://dl.google.com/linux/chrome/deb/ stable main" \
      > /etc/apt/sources.list.d/google-chrome.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends google-chrome-stable \
 && rm -rf /var/lib/apt/lists/*

# GitHub CLI.
RUN install -d /etc/apt/keyrings \
 && curl -fsSL -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
      https://cli.github.com/packages/githubcli-archive-keyring.gpg \
 && chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends gh \
 && rm -rf /var/lib/apt/lists/*

# Docker Engine, Buildx and Compose, for Firecracker only; as in templates/docker
# and templates/desktop. The legacy tables are in every kernel Docker runs on.
RUN curl -fsSL -o /etc/apt/keyrings/docker.asc https://download.docker.com/linux/debian/gpg \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian trixie stable" \
      > /etc/apt/sources.list.d/docker.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      'docker-ce=5:29.10.2-*' \
      'docker-ce-cli=5:29.10.2-*' \
      'containerd.io=2.4.3-*' \
      'docker-buildx-plugin=0.39.1-*' \
      'docker-compose-plugin=5.8.1-*' \
 && rm -rf /var/lib/apt/lists/* \
 && update-alternatives --set iptables /usr/sbin/iptables-legacy \
 && update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy

COPY --from=go /usr/local/go /usr/local/go
RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/

# Pinned: a new version of an agent may use another host, header or variable.
# scripts/agent-probe checks these against the credential proxy.
RUN npm install -g --no-fund --no-audit \
      @openai/codex@0.180.0 \
      @google/gemini-cli@0.74.1 \
      opencode-ai@1.19.6 \
 && npm cache clean --force

# --chmod, here and below: COPY keeps the modes of the checkout, also for /usr and
# /etc. With those of umask 077 dev could not run a single program.
COPY --chmod=go+rX,go-w templates/coding-agent/agy /usr/local/bin/agy

# Bun, pinned with the checksum of its release archive.
RUN set -eu; \
    case "$GUEST_ARCH" in \
      amd64) bun_arch=x64; sum=3e730528d89775f03f87f05c06787c4df4099d0a37f3f252e7b829cb23816e18 ;; \
      arm64) bun_arch=aarch64; sum=efa9813da5ed72423bf847f916e8d2c47c0d776add972354026a75e10da9aa21 ;; \
      *) echo "bun: no build for $GUEST_ARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 -o /tmp/bun.zip \
      "https://github.com/oven-sh/bun/releases/download/bun-v${BUN_VERSION}/bun-linux-${bun_arch}.zip"; \
    echo "$sum  /tmp/bun.zip" | sha256sum -c -; \
    unzip -q -o /tmp/bun.zip -d /tmp/bun; \
    install -m 0755 "/tmp/bun/bun-linux-${bun_arch}/bun" /usr/local/bin/bun; \
    rm -rf /tmp/bun.zip /tmp/bun; \
    /usr/local/bin/bun --version

# NSS, which Chrome and other apps use, has its own list of authorities built
# in. This one reads the system trust store, where the guest agent puts the
# sandbox's CA.
RUN lib="/usr/lib/$(uname -m)-linux-gnu" \
 && dpkg-divert --local --rename --divert "$lib/libnssckbi.so.nss" --add "$lib/libnssckbi.so" \
 && ln -s pkcs11/p11-kit-trust.so "$lib/libnssckbi.so"

# dev, the user of SSH sessions and of the Navi runner, in place of the image's
# node (the same uid). Not locked: sshd runs without PAM. tty: sshd, as dev,
# gives the terminals of its sessions to that group. docker: dev-docker runs
# dockerd as root through sudo, as on the desktop.
RUN userdel -r node 2>/dev/null || true; \
    useradd --create-home --uid 1000 --shell /bin/bash --groups docker,tty dev \
 && usermod -p '*' dev

# navi-runner, pinned by the sha256 published beside it. In dev's home: it runs as
# dev and replaces its own file when Navi asks it to update.
RUN set -eu; \
    case "$GUEST_ARCH" in \
      amd64) arch=x64 ;; \
      arm64) arch=arm64 ;; \
      *) echo "navi-runner: no build for $GUEST_ARCH" >&2; exit 1 ;; \
    esac; \
    base="${NAVI_RUNNER_BASE%/}"; \
    url="$base/navi-runner-linux-$arch"; \
    curl -fsSL --retry 3 -o /tmp/navi-runner "$url"; \
    curl -fsSL --retry 3 -o /tmp/navi-runner.sha256 "$url.sha256"; \
    sum="$(awk 'NR == 1 { print $1 }' /tmp/navi-runner.sha256)"; \
    case "$sum" in *[!0-9a-f]*) echo "navi-runner: bad sha256 file" >&2; exit 1 ;; esac; \
    [ "${#sum}" -eq 64 ] || { echo "navi-runner: bad sha256 file" >&2; exit 1; }; \
    echo "$sum  /tmp/navi-runner" | sha256sum -c -; \
    install -d -o dev -g dev /home/dev/.local /home/dev/.local/bin; \
    install -m 0755 -o dev -g dev /tmp/navi-runner /home/dev/.local/bin/navi-runner; \
    ln -s /home/dev/.local/bin/navi-runner /usr/local/bin/navi-runner; \
    rm -f /tmp/navi-runner /tmp/navi-runner.sha256

# Claude Code starts without its first-run screens, and takes
# --dangerously-skip-permissions from root, the user of `sp exec`. The settings
# are for root only.
COPY --chmod=go+rX,go-w templates/coding-agent/claude.json /root/.claude.json
COPY --chmod=go+rX,go-w templates/coding-agent/claude.json /home/dev/.claude.json
COPY --chmod=go+rX,go-w templates/coding-agent/claude-settings.json /root/.claude/settings.json

# Codex without its background server. The check: an unknown name is ignored.
COPY --chmod=go+rX,go-w templates/coding-agent/codex.toml /etc/codex/config.toml
RUN home="$(mktemp -d)" \
 && CODEX_HOME="$home" codex features list | grep -Eq '^daemon_auto_start .* false$' \
 && rm -rf "$home"

COPY --chmod=go+rX,go-w templates/coding-agent/dev-services /usr/local/bin/dev-services
COPY --chmod=go+rX,go-w templates/coding-agent/dev-ssh /usr/local/bin/dev-ssh
COPY --chmod=go+rX,go-w templates/coding-agent/dev-sshd_config /etc/ssh/dev-sshd_config
COPY --chmod=go+rX,go-w templates/navi/dev-navi /usr/local/bin/dev-navi
COPY --chmod=go+rX,go-w templates/navi/10-navi /etc/safepit/start.d/10-navi
# While the runner is up the sandbox is never idle: paused, it is offline in Navi.
COPY --chmod=go+rX,go-w templates/navi/keep-awake /etc/safepit/keep-awake.d/navi

# Docker, Compose's NO_PROXY wrapper, and the proxy config for root and dev.
COPY --chmod=go+rX,go-w templates/docker/rootfs/ /
COPY --chmod=go+rX,go-w templates/docker/config.json /root/.docker/config.json
COPY --chmod=go+rX,go-w templates/docker/config.json /home/dev/.docker/config.json
COPY --chmod=go+rX,go-w templates/desktop/rootfs/etc/sudoers.d/dev /etc/sudoers.d/dev
COPY --chmod=go+rX,go-w templates/desktop/rootfs/etc/opt/chrome/policies/managed/safepit.json /etc/opt/chrome/policies/managed/safepit.json

# Development databases, reachable only from inside the sandbox: no password on
# loopback, the superusers dev and root and an empty database app. They are
# dev's, so that an SSH session can start them, as root still can.
RUN chmod 0755 /usr/local/bin/dev-services /usr/local/bin/agy /usr/local/bin/dev-ssh /usr/local/bin/dev-navi \
 && chmod 0755 /etc/safepit/start.d/10-navi \
 && chmod 0644 /etc/ssh/dev-sshd_config \
 && chmod 0440 /etc/sudoers.d/dev \
 && ver="$(ls /usr/lib/postgresql)" \
 && pg_dropcluster "$ver" main \
 && pg_createcluster --user dev --group dev "$ver" main -- --auth=trust \
 && chown -R dev:dev /var/lib/redis /var/log/redis /etc/redis \
 && setpriv --reuid dev --regid dev --init-groups sh -ec ' \
      dev-services start; createuser -h 127.0.0.1 --superuser root; createdb -h 127.0.0.1 app; dev-services stop'

# /workspace is dev's, and `sp exec` runs as root: git refuses a repository of
# another user's, so root's git is told that this one directory is safe. Only
# /workspace itself, not what is under it, and never '*'.
RUN mkdir -p /workspace /home/dev/.local/bin /home/dev/.config/google-chrome \
 && touch "/home/dev/.config/google-chrome/First Run" \
 && chown -R dev:dev /home/dev /workspace \
 && git config --system --add safe.directory /workspace

COPY --chmod=go+rX,go-w templates/coding-agent/vendor-agents /usr/local/lib/safepit/vendor-agents
RUN chmod 0755 /usr/local/lib/safepit/vendor-agents \
 && if [ "$VENDOR_AGENTS" != 0 ]; then /usr/local/lib/safepit/vendor-agents; fi

# Every tool, for dev in a login shell with nothing else set, and no host key
# of the build: dev-ssh makes one per sandbox at its first start.
RUN setpriv --reuid dev --regid dev --init-groups env -i HOME=/home/dev USER=dev LOGNAME=dev \
      sh -lc 'for a in codex gemini opencode bun gh navi-runner dev-navi docker google-chrome-stable Xvfb Xvnc xauth ffmpeg; do command -v "$a" >/dev/null || { echo "$a is not on dev PATH" >&2; exit 1; }; done' \
 && ! ls /etc/ssh/ssh_host_* /etc/ssh/dev-ssh 2>/dev/null

COPY bin/guest-agent-linux-${GUEST_ARCH} /sbin/guest-agent
COPY bin/safepit-init-linux-${GUEST_ARCH} /sbin/safepit-init
RUN chmod 0755 /sbin/guest-agent /sbin/safepit-init

WORKDIR /workspace
USER root
