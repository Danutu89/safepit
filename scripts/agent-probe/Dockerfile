# Image of the coding-agent probe (see probe.sh): a node with runsc and the
# coding-agent template. Context: this directory plus the binaries probe.sh puts
# in ./bin. The node stage alone is also the node of desktop-probe.
ARG TEMPLATE_IMAGE=safepit-coding-agent:arm64
FROM ${TEMPLATE_IMAGE} AS sandbox

FROM debian:bookworm-slim AS node
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl bzip2 jq openssl uidmap util-linux \
    && rm -rf /var/lib/apt/lists/* && echo root:0:65536 | tee /etc/subuid > /etc/subgid
RUN set -eu; arch="$(uname -m)"; base="https://storage.googleapis.com/gvisor/releases/release/latest/$arch"; \
    mkdir -p /opt/gvisor && cd /opt/gvisor; \
    curl -fsSO "$base/gvisor.tar.bz2"; curl -fsSO "$base/gvisor.tar.bz2.sha512"; \
    sha512sum -c gvisor.tar.bz2.sha512; tar -xjf gvisor.tar.bz2; rm gvisor.tar.bz2; \
    ln -s "$(find /opt/gvisor -name runsc -type f | head -1)" /usr/local/bin/runsc

FROM node
COPY --from=sandbox / /var/lib/safepit/templates/coding-agent/rootfs/
RUN r=/var/lib/safepit/templates/coding-agent/rootfs; \
    printf '127.0.0.1 localhost\n::1 localhost\n' > /tmp/h; cp --remove-destination /tmp/h $r/etc/hosts; \
    : > /tmp/e; cp --remove-destination /tmp/e $r/etc/resolv.conf
COPY bin/sp bin/upstream /usr/local/bin/
COPY run.sh /run.sh
