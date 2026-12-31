# Sandbox image with a desktop seen in a browser: XFCE, Chrome and VS Code,
# beside everything in coding-agent. Build context is the repository root;
# scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/desktop/Dockerfile -t safepit-desktop:$ARCH .
# `make build-guest ARCH=$ARCH` first makes bin/guest-agent-linux-$ARCH, and
# bin/safepit-init-linux-$ARCH, which is PID 1 on Firecracker.
#
# ENV has no effect here: only the filesystem reaches the sandbox. What a
# command needs has to be on the default PATH.
FROM golang:1.27-bookworm AS go
FROM node:24-bookworm-slim AS node

FROM ubuntu:24.04 AS novnc
ADD --checksum=sha256:b1003a11b6e6e8d8f7f5e5586daae7f8ca651d8aee0aa155ff9ac841c48f52c6 \
  https://github.com/novnc/noVNC/archive/refs/tags/v1.7.0.tar.gz /novnc.tgz
RUN mkdir /novnc /src && tar -xzf /novnc.tgz -C /src --strip-components=1 \
 && cd /src && cp -r app core vendor package.json mandatory.json LICENSE.txt /novnc/ \
 && cp vnc.html /novnc/index.html \
 && echo '{"autoconnect": true, "resize": "remote"}' > /novnc/defaults.json

FROM ubuntu:24.04

ARG GUEST_ARCH=amd64
ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      adwaita-icon-theme-full \
      build-essential \
      ca-certificates \
      curl \
      dbus-x11 \
      fonts-dejavu-core \
      fonts-liberation \
      fonts-noto-color-emoji \
      fonts-noto-core \
      git \
      iproute2 \
      iptables \
      jq \
      less \
      libatomic1 \
      libglib2.0-bin \
      nano \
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
      thunar \
      tigervnc-standalone-server \
      tmux \
      unzip \
      vim-tiny \
      websockify \
      x11-xserver-utils \
      xauth \
      xclip \
      xdg-utils \
      xdotool \
      xfce4-panel \
      xfce4-session \
      xfce4-settings \
      xfce4-terminal \
      xfdesktop4 \
      xfwm4 \
      xprintidle \
 && rm -rf /var/lib/apt/lists/* \
 && rm -f /etc/ssh/ssh_host_*

# From their makers: Ubuntu has no VS Code, and its Chromium is a snap. Chrome is
# the stable version of the day, its repository keeps no older one.
RUN install -d /etc/apt/keyrings \
 && curl -fsSL -o /etc/apt/keyrings/google.asc https://dl.google.com/linux/linux_signing_key.pub \
 && curl -fsSL -o /etc/apt/keyrings/microsoft.asc https://packages.microsoft.com/keys/microsoft.asc \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/google.asc] https://dl.google.com/linux/chrome/deb/ stable main" \
      > /etc/apt/sources.list.d/google-chrome.list \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/microsoft.asc] https://packages.microsoft.com/repos/code stable main" \
      > /etc/apt/sources.list.d/vscode.list \
 && echo "code code/add-microsoft-repo boolean false" | debconf-set-selections \
 && apt-get update \
 && apt-get install -y --no-install-recommends google-chrome-stable 'code=1.151.1-*' \
 && rm -rf /var/lib/apt/lists/*

# Docker, for Firecracker only; as in templates/docker.
RUN curl -fsSL -o /etc/apt/keyrings/docker.asc https://download.docker.com/linux/ubuntu/gpg \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" \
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
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
COPY --from=node /usr/local/include/node /usr/local/include/node
RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/ \
 && ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx

# The versions of coding-agent, which scripts/agent-probe checks.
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
# --chmod, here and below: COPY keeps the modes of the checkout, also for /usr and
# /etc. With those of umask 077 dev could not run a single program.
COPY --chmod=0755 templates/coding-agent/agy /usr/local/bin/agy

# NSS, which VS Code's windows use, has its own list of authorities built in. This
# one reads the system trust store, where the guest agent puts the sandbox's CA.
RUN lib="/usr/lib/$(uname -m)-linux-gnu" \
 && dpkg-divert --local --rename --divert "$lib/libnssckbi.so.nss" --add "$lib/libnssckbi.so" \
 && ln -s pkcs11/p11-kit-trust.so "$lib/libnssckbi.so"

# Codex without its background server. The check: an unknown name is ignored.
COPY --chmod=go+rX,go-w templates/coding-agent/codex.toml /etc/codex/config.toml
RUN home="$(mktemp -d)" \
 && CODEX_HOME="$home" codex features list | grep -Eq '^daemon_auto_start .* false$' \
 && rm -rf "$home"

COPY --chmod=go+rX,go-w templates/coding-agent/dev-services /usr/local/bin/dev-services
COPY --chmod=go+rX,go-w templates/coding-agent/dev-ssh /usr/local/bin/dev-ssh
COPY --chmod=go+rX,go-w templates/coding-agent/dev-sshd_config /etc/ssh/dev-sshd_config

# Agents run as dev, the user of the desktop and of SSH sessions. Not locked:
# sshd runs without PAM. tty: sshd, as dev, gives its terminals to that group.
# The databases are dev's too, since sudo doesn't work on gVisor. They are
# reachable only from inside the sandbox: no password on loopback, the
# superusers dev and root and an empty database app.
RUN userdel -r ubuntu 2>/dev/null; useradd --create-home --uid 1000 --shell /bin/bash --groups docker,tty dev \
 && usermod -p '*' dev \
 && chmod 0755 /usr/local/bin/dev-services /usr/local/bin/dev-ssh \
 && chmod 0644 /etc/ssh/dev-sshd_config \
 && pg_dropcluster 16 main \
 && pg_createcluster --user dev --group dev 16 main -- --auth=trust \
 && chown -R dev:dev /var/lib/redis /var/log/redis /etc/redis \
 && setpriv --reuid dev --regid dev --init-groups sh -ec ' \
      dev-services start; createuser -h 127.0.0.1 --superuser root; createdb -h 127.0.0.1 app; dev-services stop'

COPY --chmod=go+rX,go-w templates/docker/rootfs/ /
COPY --chmod=go+rX,go-w templates/docker/config.json /root/.docker/config.json
COPY --chmod=go+rX,go-w templates/docker/config.json /home/dev/.docker/config.json
COPY --chmod=go+rX,go-w templates/desktop/rootfs/ /
# Claude Code starts without its first-run screens. The settings are for root only.
COPY --chmod=go+rX,go-w templates/coding-agent/claude.json /home/dev/.claude.json
COPY --chmod=go+rX,go-w templates/coding-agent/claude.json /root/.claude.json
COPY --chmod=go+rX,go-w templates/coding-agent/claude-settings.json /root/.claude/settings.json
COPY --from=novnc /novnc /usr/local/share/novnc
RUN mkdir -p /workspace /home/dev/.local/bin /home/dev/.config/google-chrome \
 && touch "/home/dev/.config/google-chrome/First Run" \
 && chown -R dev:dev /home/dev /workspace \
 && chmod 0440 /etc/sudoers.d/dev

# As in coding-agent: every agent for dev in a clean login shell, no host key.
RUN for a in claude codex gemini opencode agy; do \
      setpriv --reuid dev --regid dev --init-groups env -i HOME=/home/dev USER=dev LOGNAME=dev \
        sh -lc "command -v $a" >/dev/null || { echo "$a is not on dev's PATH (sh -lc)" >&2; exit 1; }; \
    done \
 && ! ls /etc/ssh/ssh_host_* /etc/ssh/dev-ssh 2>/dev/null

COPY bin/guest-agent-linux-${GUEST_ARCH} /sbin/guest-agent
COPY bin/safepit-init-linux-${GUEST_ARCH} /sbin/safepit-init
RUN chmod 0755 /sbin/guest-agent /sbin/safepit-init

WORKDIR /workspace
USER root
