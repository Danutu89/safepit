# Images of the docker probe (see probe.sh). `vm` is the root filesystem of an
# emulated arm64 machine with /dev/kvm and Firecracker; the last stage is QEMU,
# which runs it.
FROM debian:trixie-slim AS vm
ARG FC=v1.19.0
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      btrfs-progs ca-certificates curl e2fsprogs initramfs-tools iproute2 jq kmod linux-image-arm64 openssh-client procps \
 && rm -rf /var/lib/apt/lists/*
RUN set -e; cd /tmp; url=https://github.com/firecracker-microvm/firecracker/releases/download/$FC; \
    curl -fsSLO "$url/firecracker-$FC-aarch64.tgz"; curl -fsSLO "$url/firecracker-$FC-aarch64.tgz.sha256.txt"; \
    sha256sum -c "firecracker-$FC-aarch64.tgz.sha256.txt"; tar -xzf "firecracker-$FC-aarch64.tgz"; \
    install -m 0755 "release-$FC-aarch64/firecracker-$FC-aarch64" /usr/local/bin/firecracker; \
    install -m 0755 "release-$FC-aarch64/jailer-$FC-aarch64" /usr/local/bin/jailer; \
    mkdir -p /var/lib/safepit/templates; rm -rf /tmp/*
# The kernel of Firecracker's own CI, the one docs and benchmarks use.
ADD --chmod=0644 http://spec.ccfc.min.s3.amazonaws.com/firecracker-ci/v1.15/aarch64/vmlinux-6.1.155 /var/lib/safepit/vmlinux

FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends btrfs-progs e2fsprogs qemu-system-arm && rm -rf /var/lib/apt/lists/*
COPY --from=vm / /vm/
