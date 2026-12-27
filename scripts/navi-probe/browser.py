#!/usr/bin/python3
"""Opens a page in Chrome the way the Navi runner does, and takes its picture:
browser.py URL TEXT. Run as dev in a navi sandbox, with the runner's DISPLAY.

The runner's Chrome has a window, off the screen, and is driven over a pipe
(--remote-debugging-pipe): messages end in a zero byte. Standard library only.
"""
import base64
import json
import os
import subprocess
import sys
import tempfile
import time

url, text = sys.argv[1], sys.argv[2]
to_chrome, ours_out = os.pipe()
ours_in, from_chrome = os.pipe()


def pipes():  # Chrome reads fd 3 and writes fd 4
    a, b = os.dup(to_chrome), os.dup(from_chrome)
    os.dup2(a, 3)
    os.dup2(b, 4)


profile = tempfile.mkdtemp(prefix="navi-probe-")
chrome = subprocess.Popen(
    ["/usr/bin/google-chrome", f"--user-data-dir={profile}", "--remote-debugging-pipe",
     "--disable-blink-features=AutomationControlled", "--no-first-run", "--no-default-browser-check",
     "--disable-features=Translate,MediaRouter", "--disable-backgrounding-occluded-windows",
     "--disable-renderer-backgrounding", "--disable-background-timer-throttling",
     "--window-position=-32000,-32000", "--window-size=1280,800", "about:blank"],
    preexec_fn=pipes, close_fds=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
os.close(to_chrome)
os.close(from_chrome)
os.set_blocking(ours_in, False)
deadline = time.monotonic() + 60
buf, last, events = b"", 0, []


def read():
    """The next message; fails when Chrome is gone or the time is up."""
    global buf
    while b"\0" not in buf:
        if time.monotonic() > deadline:
            sys.exit("no answer from Chrome in 60 s")
        try:
            chunk = os.read(ours_in, 1 << 16)
        except BlockingIOError:
            time.sleep(0.02)
            continue
        if not chunk:
            sys.exit(f"Chrome closed its pipe (exit {chrome.wait()})")
        buf += chunk
    raw, buf = buf.split(b"\0", 1)
    return json.loads(raw)


def call(method, params=None, session=None):
    global last
    last += 1
    msg = {"id": last, "method": method, "params": params or {}}
    if session:
        msg["sessionId"] = session
    os.write(ours_out, json.dumps(msg).encode() + b"\0")
    while True:
        got = read()
        if got.get("id") == last:
            if "error" in got:
                sys.exit(f"{method}: {got['error']}")
            return got["result"]
        events.append(got)


try:
    print(call("Browser.getVersion")["product"])
    target = call("Target.createTarget", {"url": url, "newWindow": True, "background": True, "left": -32000, "top": -32000,
                                          "width": 1280, "height": 800})["targetId"]
    page = call("Target.attachToTarget", {"targetId": target, "flatten": True})["sessionId"]
    while True:
        seen = call("Runtime.evaluate", {"returnByValue": True, "expression":
                    "document.readyState === 'complete' && [document.title, document.visibilityState, innerWidth]"}, page)
        value = seen["result"].get("value")
        if value and text in value[0]:
            break
        if time.monotonic() > deadline:
            sys.exit(f"the page did not load: {value}")
        time.sleep(0.2)
    print("page:", *value)
    if value[1] != "visible":
        sys.exit("the page is hidden: it would paint nothing")
    # A window that nobody sees must still paint: this waits forever if it doesn't.
    png = base64.b64decode(call("Page.captureScreenshot", {"format": "png"}, page)["data"])
    if png[:8] != b"\x89PNG\r\n\x1a\n" or len(png) < 10_000:
        sys.exit(f"not a picture of a page: {len(png)} bytes")
    print("picture:", len(png), "bytes")
    # What Navi shows live.
    events.clear()
    call("Page.startScreencast", {"format": "jpeg", "everyNthFrame": 1}, page)
    while not any(e.get("method") == "Page.screencastFrame" for e in events):
        events.append(read())
    print("live view: OK")
finally:
    chrome.terminate()
    chrome.wait(15)
