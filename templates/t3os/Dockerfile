# Sandbox image after t3os (https://github.com/pingdotgg/t3os, MIT, LICENSE.t3os):
# Ubuntu 26.04 with the tools it gives agents, a screen that they can see and
# drive, Chrome, Claude Code, Codex, OpenCode and the server of T3 Code. What
# t3os does to a PC (disk, kernel, firewall, Wi-Fi, updates) is left out; see
# README.md. Build context is the repository root; scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/t3os/Dockerfile -t safepit-t3os:$ARCH .
# `make build-guest ARCH=$ARCH` first makes bin/guest-agent-linux-$ARCH, and
# bin/safepit-init-linux-$ARCH, which is PID 1 on Firecracker.
#
# ENV has no effect here: only the filesystem reaches the sandbox. What a
# command needs has to be on the default PATH.
FROM golang:1.27-trixie AS go
FROM node:24-trixie-slim AS node
FROM ghcr.io/astral-sh/uv:0.14.0 AS uv
FROM oven/bun:1.4.3-slim AS bun

# As in templates/desktop.
FROM ubuntu:26.04 AS novnc
ADD --checksum=sha256:b1003a11b6e6e8d8f7f5e5586daae7f8ca651d8aee0aa155ff9ac841c48f52c6 \
  https://github.com/novnc/noVNC/archive/refs/tags/v1.7.0.tar.gz /novnc.tgz
RUN mkdir /novnc /src && tar -xzf /novnc.tgz -C /src --strip-components=1 \
 && cd /src && cp -r app core vendor package.json mandatory.json LICENSE.txt /novnc/ \
 && cp vnc.html /novnc/index.html \
 && echo '{"autoconnect": true, "resize": "scale"}' > /novnc/defaults.json

# The files of this repository, readable by dev also from a checkout made with
# umask 077, whose modes COPY keeps.
FROM ubuntu:26.04 AS files
COPY templates/coding-agent/dev-ssh /files/usr/local/bin/dev-ssh
COPY templates/coding-agent/dev-sshd_config /files/etc/ssh/dev-sshd_config
COPY templates/coding-agent/codex.toml /files/etc/codex/config.toml
COPY templates/desktop/rootfs/usr/local/lib/desktop/web.py /files/usr/local/lib/desktop/web.py
COPY templates/desktop/rootfs/etc/sudoers.d/dev /files/etc/sudoers.d/dev
COPY templates/desktop/rootfs/etc/opt/chrome/policies/managed/safepit.json /files/etc/opt/chrome/policies/managed/safepit.json
COPY templates/t3os/rootfs/ /files/
COPY templates/t3os/LICENSE.t3os /files/usr/share/doc/t3os/copyright
COPY templates/t3os/codex-mcp.toml /tmp/codex-mcp.toml
RUN cat /tmp/codex-mcp.toml >> /files/etc/codex/config.toml \
 && chmod -R u=rwX,go=rX /files \
 && chmod 0755 /files/usr/local/bin/* /files/usr/local/lib/desktop/web.py /files/etc/safepit/start.d/* \
 && chmod 0440 /files/etc/sudoers.d/dev

FROM ubuntu:26.04

ARG GUEST_ARCH=amd64
ARG DEBIAN_FRONTEND=noninteractive

# The lists of t3os (stick/root/usr/local/lib/t3os/packages.sh and
# stick/install-linux-user.sh), from Ubuntu, without what a PC needs. In order:
# the tools, the screen, and the fonts that make a screenshot of any page readable.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      bc \
      bind9-dnsutils \
      bsdextrautils \
      btop \
      build-essential \
      ca-certificates \
      cargo \
      cloc \
      curl \
      fd-find \
      ffmpeg \
      file \
      git \
      git-delta \
      git-lfs \
      hyperfine \
      imagemagick \
      iproute2 \
      jq \
      just \
      lazygit \
      less \
      libatomic1 \
      libsecret-1-dev \
      nano \
      openssh-client \
      openssh-server \
      pkg-config \
      procps \
      python-is-python3 \
      python3 \
      python3-pil \
      python3-pip \
      python3-venv \
      ripgrep \
      rustc \
      sqlite3 \
      sudo \
      tig \
      time \
      tmux \
      tokei \
      unzip \
      wget \
      xz-utils \
      zip \
      \
      dbus-x11 \
      libglib2.0-bin \
      openbox \
      p11-kit-modules \
      tigervnc-standalone-server \
      tint2 \
      websockify \
      x11-utils \
      x11-xserver-utils \
      xauth \
      xclip \
      xdg-utils \
      xdotool \
      xprintidle \
      xterm \
      xvfb \
      \
      fonts-dejavu-core \
      fonts-freefont-ttf \
      fonts-ipafont-gothic \
      fonts-liberation \
      fonts-noto-color-emoji \
      fonts-noto-core \
      fonts-tlwg-loma-otf \
      fonts-wqy-zenhei \
 && rm -rf /var/lib/apt/lists/* \
 && rm -f /etc/ssh/ssh_host_* \
 && ln -s fdfind /usr/bin/fd \
 && git lfs install --system

# From their makers: Ubuntu's Chromium is a snap, and its GitHub CLI is old. Both
# are the version of the day, Chrome's repository keeps no older one.
RUN install -d /etc/apt/keyrings \
 && curl -fsSL -o /etc/apt/keyrings/google.asc https://dl.google.com/linux/linux_signing_key.pub \
 && curl -fsSL -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
      https://cli.github.com/packages/githubcli-archive-keyring.gpg \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/google.asc] https://dl.google.com/linux/chrome/deb/ stable main" \
      > /etc/apt/sources.list.d/google-chrome.list \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends gh google-chrome-stable \
 && rm -rf /var/lib/apt/lists/*

COPY --from=go /usr/local/go /usr/local/go
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
COPY --from=node /usr/local/include/node /usr/local/include/node
COPY --from=uv /uv /uvx /usr/local/bin/
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
RUN ln -s /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/ \
 && ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
 && ln -s bun /usr/local/bin/bunx

# The agents of t3os, in the versions of coding-agent, which scripts/agent-probe
# checks. t3os updates them each day; here a new version is a new image.
RUN npm install -g --no-fund --no-audit \
      @anthropic-ai/claude-code@2.1.357 \
      @openai/codex@0.180.0 \
      opencode-ai@1.19.6 \
      pnpm@12.31.0 \
 && npm cache clean --force

# NSS, which Electron apps and other Chromiums than Chrome use, reads the system
# trust store, where the guest agent puts the sandbox's CA; as in templates/desktop.
RUN lib="/usr/lib/$(uname -m)-linux-gnu" \
 && test -e "$lib/libnssckbi.so" \
 && dpkg-divert --local --rename --divert "$lib/libnssckbi.so.nss" --add "$lib/libnssckbi.so" \
 && ln -s pkcs11/p11-kit-trust.so "$lib/libnssckbi.so"

# dev, the user of SSH sessions, of the screen and of the agents, in place of
# the image's ubuntu (the same uid). Not locked: sshd runs without PAM. tty:
# sshd, as dev, gives the terminals of its sessions to that group.
RUN userdel -r ubuntu 2>/dev/null; useradd --create-home --uid 1000 --shell /bin/bash --groups tty dev \
 && usermod -p '*' dev

COPY --from=files /files/ /
COPY --from=novnc /novnc /usr/local/share/novnc

# Claude Code starts without its first-run screens and with the screen's MCP
# server. The settings are for root only.
COPY templates/t3os/claude.json /root/.claude.json
COPY templates/t3os/claude.json /home/dev/.claude.json
COPY templates/coding-agent/claude-settings.json /root/.claude/settings.json

# Codex without its background server and with the MCP server. The checks: it
# ignores a name that it doesn't know.
RUN home="$(mktemp -d)" && export CODEX_HOME="$home" \
 && codex features list | grep -Eq '^daemon_auto_start .* false$' \
 && codex mcp get desktop | grep -q t3os-desktop-mcp \
 && rm -rf "$home"

# As t3os-desktop-setup does it: what this machine is, for Claude Code as managed
# memory and for Codex as instructions; and openbox with the theme, one desktop
# and the menu.
RUN mkdir -p /etc/claude-code \
 && ln -s /etc/t3os/AGENTS.md /etc/claude-code/CLAUDE.md \
 && python3 -c 'import json; print("# From /etc/t3os/AGENTS.md, when the image was built.\ndeveloper_instructions =", json.dumps(open("/etc/t3os/AGENTS.md").read()))' \
      > /etc/codex/managed_config.toml \
 && sed -e 's|<name>Clearlooks</name>|<name>t3os</name>|' -e 's|<titleLayout>.*</titleLayout>|<titleLayout>LIMC</titleLayout>|' \
      -e 's|<animateIconify>yes|<animateIconify>no|' -e 's|<number>4</number>|<number>1</number>|' \
      -e 's|<file>menu.xml</file>|<file>/etc/xdg/t3os/openbox-menu.xml</file>|' \
      -e 's|</keyboard>|<keybind key="W-a"><action name="ShowMenu"><menu>root-menu</menu></action></keybind></keyboard>|' \
      /etc/xdg/openbox/rc.xml > /etc/xdg/t3os/openbox-rc.xml \
 && grep -q '<name>t3os</name>' /etc/xdg/t3os/openbox-rc.xml \
 && grep -q '/etc/xdg/t3os/openbox-menu.xml' /etc/xdg/t3os/openbox-rc.xml \
 && glib-compile-schemas /usr/share/glib-2.0/schemas

# The server of T3 Code, where T3 Code itself puts it over SSH, so that a T3 Code
# of the same version starts without a download. Another version downloads its own
# beside it. The launcher is the one that its installer writes.
ARG T3CODE_VERSION=0.1.18
RUN set -eu; \
    case "$GUEST_ARCH" in \
      amd64) arch=x64; sum=f0e117ca1fd9319a6161db432f99db7f51ef26d59e1efdb5dd3001eab97f75b2 ;; \
      arm64) arch=arm64; sum=2ca70437fa3e5ab01db0c9f97a8d4a8e9cd5f774815522816536f1ba6ed09bb5 ;; \
      *) echo "t3: no build for $GUEST_ARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 -o /tmp/t3.tar.gz \
      "https://github.com/pingdotgg/t3code/releases/download/v$T3CODE_VERSION/t3-$T3CODE_VERSION-linux-$arch.tar.gz"; \
    echo "$sum  /tmp/t3.tar.gz" | sha256sum -c -; \
    dir="/home/dev/.t3/runtime/versions/$T3CODE_VERSION"; \
    mkdir -p "$dir" /home/dev/.t3/userdata /home/dev/.local/bin; \
    tar --no-same-owner -xzf /tmp/t3.tar.gz -C "$dir" --strip-components=1; \
    echo "$T3CODE_VERSION" > "$dir/.install-complete"; \
    printf "#!/bin/sh\nexec '%s' \"\$@\"\n" "$dir/t3" > /home/dev/.local/bin/t3; \
    chmod 0755 /home/dev/.local/bin/t3; \
    echo '{"keepAwakeWhileAgentsWork":false}' > /home/dev/.t3/userdata/settings.json; \
    rm /tmp/t3.tar.gz

# /workspace is dev's, and `sp exec` runs as root; as in coding-agent. ~/Code is
# where t3os keeps repositories.
RUN mkdir -p /workspace /home/dev/.config/google-chrome \
 && touch "/home/dev/.config/google-chrome/First Run" \
 && ln -s /workspace /home/dev/Code \
 && chown -R dev:dev /home/dev /workspace \
 && chmod 0700 /home/dev/.t3/userdata && chmod 0600 /home/dev/.t3/userdata/settings.json \
 && git config --system --add safe.directory /workspace

# As in coding-agent: every tool for dev in a clean login shell, as T3 Code
# starts them, sudo without a password, and no host key of the build.
RUN setpriv --reuid dev --regid dev --init-groups env -i HOME=/home/dev USER=dev LOGNAME=dev \
      sh -lc 'for a in claude codex opencode t3 node pnpm bun uv go cargo python gh delta lazygit tig rg fd jq just tokei \
          cloc hyperfine ffmpeg sqlite3 btop tmux google-chrome xdotool desktop t3os-desktop-mcp; do \
        command -v "$a" >/dev/null || { echo "$a is not on dev'"'"'s PATH (sh -lc)" >&2; exit 1; }; done \
        && t3 --version && [ "$(sudo -n id -u)" = 0 ]' \
 && ! ls /etc/ssh/ssh_host_* /etc/ssh/dev-ssh 2>/dev/null

COPY bin/guest-agent-linux-${GUEST_ARCH} /sbin/guest-agent
COPY bin/safepit-init-linux-${GUEST_ARCH} /sbin/safepit-init
RUN chmod 0755 /sbin/guest-agent /sbin/safepit-init

WORKDIR /workspace
USER root
