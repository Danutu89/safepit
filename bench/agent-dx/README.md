# Agent experience benchmark

Lets a real agent (Claude Code) do everyday tasks through Safepit's MCP server, and checks the result in the sandbox. It answers one question: did a change to the tools make agents solve more, with fewer calls and tokens?

```sh
bench/agent-dx/run.py --ref origin/main --label before --reps 3
bench/agent-dx/run.py --ref HEAD --label after --reps 3
bench/agent-dx/run.py --report before after
```

Each run builds `sp` from the given commit and starts it on gVisor in a Docker container that is not privileged and listens only on `127.0.0.1`. The agent runs on your computer with your Claude Code login, which it pays with, but has no tools except those of the server under test, and none of your settings.

You need Docker 28 or newer, Go, git, Python 3.11 or newer, and Claude Code logged in.

| File | What it has |
| --- | --- |
| `tasks.py` | The tasks: files, prompt, check |
| `test_tasks.py` | Shows that every check fails for an agent that did nothing (`python3 -m unittest`) |
| `run.py` | Runs them, and prints the comparison |
| `results/` | One JSON file per label: each trial with its calls, tokens, time, cost and answer |

## Reading the numbers

- Models vary between runs. With 3 repetitions, a difference of one solved task or of a fifth of the tokens means little.
- `run.py --report` says so when two results had different tasks or models: change a task, and the old results no longer compare.
- `tool_errors` counts what the server flags as an error, so a version that flags less has fewer.
- The client gives up on a tool call after 60 seconds, the default of the official TypeScript MCP SDK. Claude Code alone waits much longer: `--tool-timeout 0` measures that.
- Claude Code itself cuts long tool answers. Other clients may not, so the cost of a huge answer is understated here.
