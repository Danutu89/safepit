#!/usr/bin/env bash
# E2B on arm64 needs Linux 6.10+ (userfaultfd write-protect); Ubuntu 24.04 ships
# 6.8. The newer Ubuntu kernel is used for every product. Restart the VM after it.
# A machine that already runs 6.10 or newer keeps its kernel (the x86-64 Azure VM
# runs its own linux-azure 7.0), and this script changes nothing there.
set -euo pipefail
if [ "$(printf '%s\n' 6.10 "$(uname -r | cut -d- -f1)" | sort -V | head -1)" = 6.10 ]; then
  echo "kernel $(uname -r) is new enough; nothing to do"
  exit 0
fi
sudo DEBIAN_FRONTEND=noninteractive apt-get install -yq linux-generic-hwe-24.04 iptables rsync iproute2
# no background updates in the middle of a measurement
sudo systemctl disable --now unattended-upgrades apt-daily.timer apt-daily-upgrade.timer
