# Sandbox image that runs one job of GitHub Actions, for Firecracker only.
# Build context is the repository root; scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/github-runner/Dockerfile -t safepit-github-runner:$ARCH .
# `make build-guest ARCH=$ARCH` first makes bin/guest-agent-linux-$ARCH, and
# bin/safepit-init-linux-$ARCH, which is PID 1 on Firecracker.
FROM node:24-bookworm-slim AS node

FROM ubuntu:24.04

ARG GUEST_ARCH=amd64
ARG DEBIAN_FRONTEND=noninteractive

# libicu74, libkrb5-3 and zlib1g are for the runner, socat for dev-docker.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      autoconf \
      automake \
      bc \
      build-essential \
      bzip2 \
      ca-certificates \
      curl \
      dnsutils \
      file \
      gettext-base \
      git \
      git-lfs \
      gnupg \
      iproute2 \
      iptables \
      jq \
      less \
      libicu74 \
      libkrb5-3 \
      libssl-dev \
      libtool \
      locales \
      lsb-release \
      netcat-openbsd \
      openssh-client \
      patch \
      pipx \
      pkg-config \
      procps \
      python3 \
      python3-dev \
      python3-pip \
      python3-venv \
      rsync \
      shellcheck \
      socat \
      sudo \
      time \
      tzdata \
      unzip \
      wget \
      xz-utils \
      zip \
      zlib1g \
      zstd \
 && rm -rf /var/lib/apt/lists/* \
 && git lfs install --system

# Docker in the versions of templates/docker, and the GitHub CLI.
RUN install -d /etc/apt/keyrings \
 && curl -fsSL -o /etc/apt/keyrings/docker.asc https://download.docker.com/linux/ubuntu/gpg \
 && curl -fsSL -o /etc/apt/keyrings/githubcli.gpg https://cli.github.com/packages/githubcli-archive-keyring.gpg \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" \
      > /etc/apt/sources.list.d/docker.list \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/githubcli.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      'docker-ce=5:29.10.2-*' \
      'docker-ce-cli=5:29.10.2-*' \
      'containerd.io=2.4.3-*' \
      'docker-buildx-plugin=0.39.1-*' \
      'docker-compose-plugin=5.8.1-*' \
      gh \
 && rm -rf /var/lib/apt/lists/* \
 && update-alternatives --set iptables /usr/sbin/iptables-legacy \
 && update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy

COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
COPY --from=node /usr/local/include/node /usr/local/include/node
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx

# The user of GitHub's own machines, with the same number.
RUN userdel -r ubuntu 2>/dev/null; \
    useradd --create-home --uid 1001 --shell /bin/bash --groups docker,adm runner \
 && install -d -o runner -g runner /home/runner/actions-runner /home/runner/work /home/runner/.local/bin /opt/hostedtoolcache

# GitHub gives no jobs to a runner that is more than 63 days behind, and this one
# doesn't update itself. scripts/update-runner.sh writes these three lines.
ARG RUNNER_VERSION=2.339.1
ARG RUNNER_SHA256_AMD64=54f810059f43463d2caf9d57fec2fc04fab8f57fd207c6d77be57ff7f07ba11f
ARG RUNNER_SHA256_ARM64=e281e58381a03c67a5f4387b0323ac57c879e24872a46e14570b1ef0690f49d0
RUN set -eu; \
    case "$GUEST_ARCH" in \
      amd64) arch=x64; sum=$RUNNER_SHA256_AMD64 ;; \
      arm64) arch=arm64; sum=$RUNNER_SHA256_ARM64 ;; \
      *) echo "actions/runner: no build for $GUEST_ARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/runner.tar.gz \
      "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/actions-runner-linux-${arch}-${RUNNER_VERSION}.tar.gz"; \
    echo "$sum  /tmp/runner.tar.gz" | sha256sum -c -; \
    setpriv --reuid runner --regid runner --init-groups \
      tar -xzf /tmp/runner.tar.gz -C /home/runner/actions-runner; \
    rm /tmp/runner.tar.gz

# What actions/setup-* and scripts look at, for the jobs (the runner reads .env)
# and for whoever logs in.
RUN printf '%s\n' \
      LANG=C.UTF-8 \
      DEBIAN_FRONTEND=noninteractive \
      ImageOS=ubuntu24 \
      RUNNER_TOOL_CACHE=/opt/hostedtoolcache \
      AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache \
      XDG_CONFIG_HOME=/home/runner/.config \
      > /home/runner/actions-runner/.env \
 && chown runner:runner /home/runner/actions-runner/.env \
 && cat /home/runner/actions-runner/.env >> /etc/environment

# --chmod, here and below: COPY keeps the modes of the checkout, also for /usr and
# /etc. With those of umask 077 only root could run a program.
COPY --chmod=go+rX,go-w templates/docker/rootfs/ /
COPY --chmod=go+rX,go-w templates/github-runner/rootfs/ /
RUN chmod 0440 /etc/sudoers.d/runner \
 && visudo -cq \
 && : > /etc/machine-id \
 && setpriv --reuid runner --regid runner --init-groups env HOME=/home/runner \
      /home/runner/actions-runner/bin/Runner.Listener --version | grep -qx "$RUNNER_VERSION"

COPY bin/guest-agent-linux-${GUEST_ARCH} /sbin/guest-agent
COPY bin/safepit-init-linux-${GUEST_ARCH} /sbin/safepit-init
RUN chmod 0755 /sbin/guest-agent /sbin/safepit-init

WORKDIR /home/runner
USER root
