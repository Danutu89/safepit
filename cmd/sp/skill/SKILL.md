---
name: safepit
description: Run code, builds, tests and servers in isolated Safepit sandboxes with the `sp` command. Use when a task needs a throwaway Linux machine, when code or dependencies are not trusted, when something should run away from the user's computer, or when the user mentions Safepit, `sp` or a sandbox id that starts with `sb`.
---

# Safepit sandboxes

`sp` creates Linux sandboxes on the user's own server. Commands read the saved login of `sp connect` or `sp login`, or `SAFEPIT_URL` and `SAFEPIT_API_KEY`. Never print the key. If `sp ls` says that there is no key, ask the user to run `sp connect <user@server>`.

`sp whoami` shows the server and what your key may do, `sp templates` what a sandbox can start from. `curl "$SAFEPIT_URL/llms.txt"` is the server's own guide and needs no key. For the flags of a command: `sp help <command>`.

## The usual way

```bash
id=$(sp create --template coding-agent --timeout 2h)   # stdout has only the id
sp cp -r ./project "$id":/workspace
sp exec --cwd /workspace/project "$id" npm test         # exits with the command's exit code
sp cp "$id":/workspace/project/report.xml .
sp rm "$id"                                            # files in it are gone for good
```

- Always pass `--timeout`, and remove what you created when you are done. Never remove a sandbox that you did not create without asking.
- Commands run as root in `/` unless `--user` or `--cwd` says otherwise. For pipes and variables: `sp exec --shell 'a | b' "$id"`.
- The flags of `sp exec` go before the id; all that follows the id is the command.
- Exit codes that are not the command's: `124` timed out, `125` trouble of `sp` itself (the message says what to do), `126` can't be run, `127` not found, `137` killed (also when out of memory).
- `sp exec --json "$id" <cmd>` prints one object with `exit_code`, `stdout`, `stderr`, `timed_out`, `truncated` and `error`.
- `sp status "$id"` shows its state, size, expiry and running jobs, without waking it.
- A sandbox pauses when idle and wakes with the next command.

## Prepare a sandbox while it is created

```bash
sp create --setup-file ./setup.sh             # waits for it; on a failure the sandbox is deleted
sp create --devcontainer --upload             # from .devcontainer/devcontainer.json, with the project's files
```

## Servers and long commands

```bash
job=$(sp exec --background --cwd /workspace/app "$id" npm run dev)
sp logs "$id" "$job"          # what it wrote; -f follows until it ends
sp logs --all "$id"           # what every service printed, also after the sandbox crashed
sp preview "$id" 3000         # the URL of the server on port 3000
sp jobs ls "$id"
sp jobs wait "$id" "$job"     # exits with the job's exit code
sp jobs kill "$id" "$job"
```

A command without `--background` ends after 10 minutes, or `--timeout`.

## Network

Outbound traffic is denied unless the server or the key says otherwise. A blocked request answers `403`. Allow only the hosts that the task needs, when creating or later:

```bash
sp create --preset coding-agent --allow registry.npmjs.org
sp firewall set --add pypi.org,files.pythonhosted.org "$id"
```

After a failed command `sp exec` names the hosts that Safepit blocked. Do not look for a way around a block. Say which host you need and why, and let the user decide: requests are approved by a human, with `sp access` or in another way of theirs. Never approve or answer one yourself, also not your own.

Do not put API keys in a sandbox with `-e`. `--secret NAME` lets it use a key of the server without seeing it; the user makes one with `sp secret set`.

## Size

```bash
sp resize "$id" --disk 20G                               # more disk, at once
sp resize "$id" --vcpus 4 --memory 8G --restart          # keeps the files, ends the programs
```

Only on servers with Firecracker.

## With the MCP server

If you have the MCP tools of Safepit (`sp mcp install claude|codex|cursor` adds them), they do the same without `sp`:

- `exec` answers after `wait_ms` at the latest. What still runs goes on as a job: follow it with `job` (list, logs, wait, kill).
- `edit_file` changes a part of a file, `write_file` replaces all of it.
- `request_access` asks the user to let the sandbox reach a blocked host, with your reason. It changes nothing by itself: go on with something else or stop, until the user has decided.
