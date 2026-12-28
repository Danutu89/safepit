---
name: safepit
description: Run code, builds, tests and servers in isolated Safepit sandboxes with the `sp` command. Use when a task needs a throwaway Linux machine, when code or dependencies are not trusted, when something should run away from the user's computer, or when the user mentions Safepit, `sp` or a sandbox id that starts with `sb`.
---

# Safepit sandboxes

`sp` creates Linux sandboxes on the user's own server. Commands read the saved login of `sp connect` or `sp login`, or `SAFEPIT_URL` and `SAFEPIT_API_KEY`. Never print the key. If `sp ls` says that there is no key, ask the user to run `sp connect <user@server>`.

What the server offers, with its templates: `curl "$SAFEPIT_URL/llms.txt"`, which needs no key. For the flags of a command: `sp <command> -h`.

## The usual way

```bash
id=$(sp create --template coding-agent --timeout 2h)   # stdout has only the id
sp cp -r ./project "$id":/workspace
sp exec --cwd /workspace/project "$id" -- npm test      # exits with the command's exit code
sp cp "$id":/workspace/project/report.xml .
sp rm "$id"                                            # files in it are gone for good
```

- Always pass `--timeout`, and remove what you created when you are done. Never remove a sandbox that you did not create without asking.
- Commands run as root in `/` unless `--user` or `--cwd` says otherwise. For pipes and variables: `sp exec --shell 'a | b' "$id"`.
- A sandbox pauses when idle and wakes with the next command.

## Prepare a sandbox while it is created

```bash
sp create --setup-file ./setup.sh             # waits for it; on a failure the sandbox is deleted
sp create --devcontainer --upload             # from .devcontainer/devcontainer.json, with the project's files
```

## Servers and long commands

```bash
job=$(sp exec --background --cwd /workspace/app "$id" -- npm run dev)
sp jobs ls "$id"
sp jobs logs -f "$id" "$job"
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

Do not put API keys in a sandbox with `-e`. `--secret NAME` lets it use a key of the server without seeing it; the user makes one with `sp secret set`.

## Size

```bash
sp resize "$id" --disk 20G                               # more disk, at once
sp resize "$id" --vcpus 4 --memory 8G --restart          # keeps the files, ends the programs
```

Only on servers with Firecracker.
