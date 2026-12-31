# Sandbox image with Docker Engine, Buildx and Compose, for Firecracker only.
# Build context is the repository root; scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/docker/Dockerfile -t safepit-docker:$ARCH .
# `make build-guest ARCH=$ARCH` first makes bin/guest-agent-linux-$ARCH, and
# bin/safepit-init-linux-$ARCH, which is PID 1 on Firecracker.
FROM debian:bookworm-slim

ARG GUEST_ARCH=amd64
ARG DEBIAN_FRONTEND=noninteractive

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates \
      curl \
      git \
      iproute2 \
      iptables \
      jq \
      procps \
      socat \
 && rm -rf /var/lib/apt/lists/*

# The versions of templates/desktop. The legacy tables are in every kernel
# Docker runs on; nft's are missing from Firecracker's own on arm64.
RUN curl -fsSL -o /etc/apt/keyrings/docker.asc https://download.docker.com/linux/debian/gpg \
 && echo "deb [arch=${GUEST_ARCH} signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian bookworm stable" \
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

# --chmod, here and below: COPY keeps the modes of the checkout, also for /usr and
# /etc. With those of umask 077 only root could run a program.
COPY --chmod=go+rX,go-w templates/docker/rootfs/ /
COPY --chmod=go+rX,go-w templates/docker/config.json /root/.docker/config.json

COPY bin/guest-agent-linux-${GUEST_ARCH} /sbin/guest-agent
COPY bin/safepit-init-linux-${GUEST_ARCH} /sbin/safepit-init
RUN chmod 0755 /sbin/guest-agent /sbin/safepit-init

WORKDIR /workspace
USER root
