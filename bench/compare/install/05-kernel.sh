#!/usr/bin/env bash
# E2B on arm64 needs Linux 6.10+ (userfaultfd write-protect); Ubuntu 24.04 ships
# 6.8. The newer Ubuntu kernel is used for every product. Restart the VM after it.
set -euo pipefail
sudo DEBIAN_FRONTEND=noninteractive apt-get install -yq linux-generic-hwe-24.04 iptables rsync iproute2
# no background updates in the middle of a measurement
sudo systemctl disable --now unattended-upgrades apt-daily.timer apt-daily-upgrade.timer
