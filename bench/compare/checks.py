#!/usr/bin/env python3
"""What a sandbox of default settings can see and reach; not timed.

    checks.py VARIANT HOST_ADDRESS      in the product's virtualenv, with the product started
"""
import os
import sys

from run import load_adapter

INSIDE = r'''
import os, socket
def reach(host, port):
    try:
        socket.create_connection((host, port), 5).close()
        return "yes"
    except OSError as e:
        return "no (%s)" % (e.strerror or e)
nics = [n for n in os.listdir("/sys/class/net") if n != "lo"] if os.path.isdir("/sys/class/net") else "?"
print("kernel", os.uname().release, "| uid", os.getuid(), "| interfaces", nics,
      "| outbound 1.1.1.1:443", reach("1.1.1.1", 443), "| the machine's ssh", reach("HOST", 22))
'''


def main():
    a = load_adapter(sys.argv[1])
    if hasattr(a, "settle"):
        a.settle()
    s = a.create()
    try:
        got = a.exec(s, ["python3", "-c", INSIDE.replace("HOST", sys.argv[2])]).strip()
        print(sys.argv[1], "| host kernel", os.uname().release, "|", got)
    finally:
        a.kill(s)
        if hasattr(a, "close"):
            a.close()
    sys.stdout.flush()
    os._exit(0)


if __name__ == "__main__":
    main()
