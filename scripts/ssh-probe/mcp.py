"""Runs in the sandbox: drives the screen of the t3os template through its desktop
MCP server, as an agent does. Usage: python3 mcp.py URL"""
import json
import subprocess
import sys
import time

server = subprocess.Popen(["t3os-desktop-mcp"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)


def ask(method, params):
    server.stdin.write(json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}) + "\n")
    server.stdin.flush()
    return json.loads(server.stdout.readline())["result"]


def call(name, **arguments):
    result = ask("tools/call", {"name": name, "arguments": arguments})
    if result.get("isError"):
        sys.exit(f"{name}: {result['content'][0]['text']}")
    return result["content"][0]


ask("initialize", {"protocolVersion": "2025-06-18"})
print("DISPLAY=:1" in call("screen_info")["text"])
call("open_url", url=sys.argv[1])
for _ in range(60):
    if "Chrome" in call("windows")["text"]:
        break
    time.sleep(0.5)
print("Chrome" in call("windows")["text"], call("screenshot")["type"])
