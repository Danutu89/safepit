#!/usr/bin/env python3
"""Temporary check of the docs rewrite against main. Never committed.
usage: python3 .docs-check.py [file.md ...]   (no files: everything)"""
import json, os, re, subprocess, sys
BASE = "3691847"
git = lambda *a: subprocess.run(["git", *a], capture_output=True, text=True, check=True).stdout
ls = git("ls-files", "-co", "--exclude-standard").split("\n")
DOC = lambda f: (f.endswith(".md") or f == "llms.txt") and "testdata" not in f
docs = [f for f in ls if DOC(f) and os.path.exists(f)]
old = {f: git("show", f"{BASE}:{f}") for f in git("ls-tree", "-r", "--name-only", BASE).split("\n") if DOC(f)}
new = {f: open(f).read() for f in docs}
allold, allnew = "\n".join(old.values()), "\n".join(new.values())
want = sys.argv[1:] or sorted(set(old) | set(new))
src = "\n".join(open(f, errors="ignore").read() for f in ls
                if f and not DOC(f) and os.path.isfile(f) and os.path.getsize(f) < 2_000_000 and f != ".docs-check.py")
bad = 0
def say(kind, f, x):
    global bad; bad += 1; print(f"{kind:10} {f}: {x}")
nofence = lambda s: re.sub(r"^ *(```|~~~).*?^ *\1", "", s, flags=re.S | re.M)
def slug(h):
    h = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", h).replace("`", "").strip().lower()
    return re.sub(r"[^\w\- ]", "", h).replace(" ", "-")
def anchors(s):
    c, a = {}, set()
    for m in re.finditer(r"^#+ (.*)$", nofence(s), re.M):
        b = slug(m[1]); n = c.get(b, 0); c[b] = n + 1; a.add(b if n == 0 else f"{b}-{n}")
    return a | set(re.findall(r'(?:id|name)="([^"]+)"', s))
anc = {f: anchors(s) for f, s in new.items()}
def tokens(s):
    t = set(re.findall(r"(?<![\w-])--[a-z][a-z0-9-]+", s))
    t |= set(re.findall(r"\bSAFEPIT_[A-Z0-9_]+\b", s))
    t |= set(re.findall(r"(?<![\w.])/(?:v1|internal|mcp|healthz)[\w/{}.-]*", s))
    t |= set(re.findall(r"`([^`\n]{2,60})`", nofence(s)))
    return t
credential = re.compile(r"(?i)authorization|x-api-key|(?:api_key|token|secret)\s*[=:]\s*[\"'$<]")
oldcred = {l.strip() for l in allold.split("\n") if credential.search(l)}
slop = re.compile(r"(?i)\b(seamless\w*|effortless\w*|leverag\w+|robust|powerful|blazing\w*|cutting-edge|game.chang\w+|delve|unlock\w*|empower\w*|supercharg\w+|comprehensive|elevate|streamlin\w+|world-class|simply|under the hood|out of the box|it'?s worth noting|in today'?s)\b")
for f in want:
    if f not in new:
        say("DELETED", f, "file is gone"); continue
    s, o = new[f], old.get(f, "")
    for u in re.findall(r"\]\(([^)\s]+)\)", nofence(s)) + re.findall(r'(?:href|src)="([^"]+)"', s):
        if re.match(r"https?:|mailto:", u): continue
        p, _, h = u.partition("#")
        t = os.path.normpath(os.path.join(os.path.dirname(f), p)) if p else f
        if not os.path.exists(t): say("LINK", f, u)
        elif h and t in anc and h not in anc[t]: say("ANCHOR", f, u)
    if len(re.findall(r"^ *```", s, re.M)) % 2: say("FENCE", f, "unclosed code block")
    for m in re.finditer(r"^```json\n(.*?)^```", s, re.S | re.M):
        try: json.loads(m[1])
        except Exception as e:
            if m[1] not in o: say("JSON", f, f"{e}: {m[1][:60]!r}")
    for i, l in enumerate(s.split("\n"), 1):
        if credential.search(l) and l.strip() not in oldcred: say("CREDENTIAL", f, f"line {i} is not in the old docs as it is")
    for t in sorted(tokens(o)):
        if t not in allnew: say("LOST", f, t)
    for t in sorted(set(re.findall(r"(?<![\w-])--[a-z][a-z0-9-]+|\bSAFEPIT_[A-Z0-9_]+\b", s))):
        if t not in allold and t.lstrip("-") not in src: say("INVENTED", f, t)
    if f in ("docs/PERFORMANCE.md", "docs/COMPARISON.md"):
        cells = lambda x: {re.sub(r"\s+", " ", l).strip() for l in x.split("\n") if l.lstrip().startswith("|") and re.search(r"\d", l)}
        for l in sorted(cells(o) - cells(s)): say("TABLE", f, l[:150])
    for m in slop.finditer(s):
        if m[0].lower() not in o.lower(): say("SLOP", f, m[0])
print(f"\n{bad} findings; lines", allold.count("\n"), "->", allnew.count("\n"))
