# The image every product runs: Safepit's own base template (templates/base) without
# its guest agent, plus python3 for the CPU and file system jobs.
FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates bash coreutils curl git procps iproute2 python3 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /workspace
