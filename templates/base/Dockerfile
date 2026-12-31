# Base sandbox image: Debian slim + the static guest-agent and init in /sbin.
# Build context is the repository root; scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/base/Dockerfile -t safepit-base:$ARCH .
# `make build-guest ARCH=$ARCH` first makes bin/guest-agent-linux-$ARCH, and
# bin/safepit-init-linux-$ARCH, which is PID 1 on Firecracker.
FROM debian:bookworm-slim

ARG GUEST_ARCH=amd64

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates \
      bash \
      coreutils \
      curl \
      git \
      procps \
      iproute2 \
 && rm -rf /var/lib/apt/lists/*

COPY bin/guest-agent-linux-${GUEST_ARCH} /sbin/guest-agent
COPY bin/safepit-init-linux-${GUEST_ARCH} /sbin/safepit-init
RUN chmod 0755 /sbin/guest-agent /sbin/safepit-init

WORKDIR /workspace
USER root
