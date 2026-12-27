#!/bin/sh
# A sandbox without memory left still answers. Many programs read more than fits
# in what is left, so the kernel drops the code of all programs again and again:
# without guest.WatchMemory the guest-agent does not get to run, and nothing
# answers for as long as this goes on.
#
# Usage: sh scripts/test-server-memory.sh     (sp is connected to a Firecracker server)

set -eu

sp="$HOME/.safepit/bin/sp"
fail() { echo "FAIL: $*" >&2; exit 1; }

# <programs> <MiB each of them reads> <MiB left> <whose memory it is>
# "theirs": the readers share it, so the end of one gives nothing back, like that
# of a program next to a full tmpfs. "its own": the end of the largest gives it back.
load='
import mmap, os, random, sys, time
readers, size, left, whose = int(sys.argv[1]), int(sys.argv[2]) << 20, int(sys.argv[3]), sys.argv[4]
f = open("/var/tmp/big", "rb")
m = mmap.mmap(f.fileno(), size, mmap.MAP_SHARED, mmap.PROT_READ)
def read():
    for _ in range(readers):
        if os.fork() == 0:
            random.seed(os.getpid())
            while True: m[random.randrange(0, size)]
def free():
    for l in open("/proc/meminfo"):
        if l.startswith("MemAvailable"): return int(l.split()[1]) >> 10
if whose == "its own":
    if os.fork() == 0:
        time.sleep(15)
        read()
        time.sleep(1e6)
kept = []
while free() > left: kept.append(b"x" * ((8 if free() > left + 100 else 1) << 20))
if whose == "theirs": read()
time.sleep(1e6)'

try() {
  id=$("$sp" create --template coding-agent --timeout 10m) || fail "sp create"
  trap '"$sp" rm "$id" >/dev/null 2>&1 || true' EXIT
  # shellcheck disable=SC2016 # for the shell of the sandbox
  "$sp" exec "$id" -- sh -c 'head -c 900M /dev/zero | tr "\0" x > /var/tmp/big; sync
    nohup python3 -c "$@" > /dev/null 2>&1 &' sh "$load" "$@"
  sleep 20
  end=$(($(date +%s) + 40)) answers=0 silent=0
  while [ "$(date +%s)" -lt "$end" ]; do
    if [ "$(timeout 5 "$sp" exec "$id" -- echo here 2>/dev/null)" = here ]; then
      answers=$((answers + 1))
      sleep 2
    else
      silent=$((silent + 1))
    fi
  done
  echo "memory full, $3 MiB left, $4: $answers answers, $silent times none in 5 s"
}

try 64 700 40 theirs
[ "$answers" -gt "$silent" ] || fail "a sandbox without memory left does not answer"
"$sp" rm "$id" > /dev/null
trap - EXIT
