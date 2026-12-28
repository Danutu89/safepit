# A gVisor node with one small template, for run.py. Context: a directory with
# the sp and guest-agent binaries of the version under test, and entry.sh.
FROM python:3.13-slim-bookworm AS sandbox
RUN apt-get update && apt-get install -y --no-install-recommends curl git procps \
    && rm -rf /var/lib/apt/lists/* && mkdir -p /workspace
COPY guest-agent /sbin/guest-agent

FROM debian:bookworm-slim AS node
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl bzip2 uidmap util-linux \
    && rm -rf /var/lib/apt/lists/* && echo root:0:65536 | tee /etc/subuid > /etc/subgid
RUN set -eu; arch="$(uname -m)"; base="https://storage.googleapis.com/gvisor/releases/release/latest/$arch"; \
    mkdir -p /opt/gvisor && cd /opt/gvisor; \
    curl -fsSO "$base/gvisor.tar.bz2"; curl -fsSO "$base/gvisor.tar.bz2.sha512"; \
    sha512sum -c gvisor.tar.bz2.sha512; tar -xjf gvisor.tar.bz2; rm gvisor.tar.bz2; \
    ln -s "$(find /opt/gvisor -name runsc -type f | head -1)" /usr/local/bin/runsc

FROM node
COPY --from=sandbox / /var/lib/safepit/templates/base/rootfs/
RUN r=/var/lib/safepit/templates/base/rootfs; \
    printf '127.0.0.1 localhost\n::1 localhost\n' > /tmp/h; cp --remove-destination /tmp/h $r/etc/hosts; \
    : > /tmp/e; cp --remove-destination /tmp/e $r/etc/resolv.conf
COPY sp /usr/local/bin/
COPY entry.sh /entry.sh
CMD ["bash", "/entry.sh"]
