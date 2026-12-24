# Base sandbox image: Debian slim + the static guest-agent at /sbin/guest-agent.
# Build context is the repository root; scripts/build-rootfs.sh runs:
#   docker build --platform linux/$ARCH --build-arg GUEST_ARCH=$ARCH \
#     -f templates/base/Dockerfile -t safepit-base:$ARCH .
# bin/guest-agent-linux-$ARCH is produced first by `make build-guest ARCH=$ARCH`.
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
RUN chmod 0755 /sbin/guest-agent

WORKDIR /workspace
USER root
