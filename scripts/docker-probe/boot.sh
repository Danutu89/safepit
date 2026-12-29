#!/bin/bash
# Runs in the container of probe.sh: makes the disk of the emulated machine,
# boots it with run.sh as its init, and is the API its sandbox talks to.
set -euo pipefail
d=/vm/var/lib/safepit
image="$d/templates/$TEMPLATE/rootfs.ext4"
mkdir -p "$d/templates/$TEMPLATE" /vm/probe
[ ! -f /vmlinux ] || install -m 0644 /vmlinux "$d/vmlinux"
cp /probe/run.sh /probe/bin/* /vm/probe/
printf 'CASES="%s"\nTEMPLATE="%s"\nTESTS="%s"\n' "$CASES" "$TEMPLATE" "$TESTS" > /vm/probe/settings

/probe/bin/upstream -hosts api.anthropic.com,api.openai.com,generativelanguage.googleapis.com -ca-out /vm/probe/ca.pem > /requests.log 2>&1 &
# The template as scripts/build-rootfs.sh makes it: no names but loopback's.
truncate -s "${ROOTFS_SIZE:-12G}" "$image"
mkfs.ext4 -q -F -d /template "$image"
printf '127.0.0.1 localhost\n::1 localhost\n' > /hosts
debugfs -w -f - "$image" >/dev/null 2>&1 <<< $'rm /etc/hosts\nwrite /hosts /etc/hosts\nrm /etc/resolv.conf\nwrite /dev/null /etc/resolv.conf'
# btrfs, so that a sandbox's disk shares its blocks with the template's.
truncate -s 60G /disk
mkfs.btrfs -q --compress zstd:1 --rootdir /vm /disk
rm "$image"
qemu-system-aarch64 -M virt,virtualization=on,gic-version=3 -cpu max,pauth-impdef=on -accel tcg,thread=multi \
  -smp "${CPUS%%.*}" -m "$MEM" -nographic -no-reboot -netdev user,id=n -device virtio-net-pci,netdev=n,romfile= \
  -kernel "$(ls /vm/boot/vmlinuz-*)" -initrd "$(ls /vm/boot/initrd.img-*)" \
  -drive file=/disk,format=raw,if=virtio,cache=unsafe \
  -append "root=/dev/vda rootfstype=btrfs rw console=ttyAMA0 quiet panic=1 init=/probe/run.sh"
sed 's/^/the API saw: /' /requests.log | cut -c1-300 | sort | uniq -c
