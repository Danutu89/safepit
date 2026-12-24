#!/usr/bin/python3
"""Serves noVNC and connects it to the desktop: web.py PORT VNC_SOCKET."""
import subprocess
import sys

from websockify.websocketproxy import ProxyRequestHandler, WebSocketProxy

# An open page keeps the sandbox awake, so one that nobody uses is disconnected.
IDLE_SECONDS = 30 * 60


class Handler(ProxyRequestHandler):
    def validate_connection(self):
        # Any page in a browser may open a WebSocket to 127.0.0.1, also one in
        # the browser of this desktop. Only our own page gets the screen.
        origin = self.headers.get("Origin", "")
        if origin.partition("://")[2] != self.headers.get("Host"):
            self.send_error(403, "not from this page")
            raise self.server.EClose("origin %r" % origin)

    def end_headers(self):
        self.send_header("Content-Security-Policy", "frame-ancestors 'self'")
        self.send_header("Cache-Control", "no-cache")
        super().end_headers()

    def send_ping(self, data=b""):
        """Runs once a minute while a page is connected (heartbeat below)."""
        idle = subprocess.run(["xprintidle"], capture_output=True, text=True, check=False).stdout
        if idle.strip().isdigit() and int(idle) >= IDLE_SECONDS * 1000:
            raise self.CClose(1000, "idle")
        super().send_ping(data)


if __name__ == "__main__":
    WebSocketProxy(
        RequestHandlerClass=Handler,
        listen_host="127.0.0.1",
        listen_port=int(sys.argv[1]),
        unix_target=sys.argv[2],
        web="/usr/local/share/novnc",
        file_only=True,
        heartbeat=60,
    ).start_server()
