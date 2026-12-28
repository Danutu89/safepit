"""An agent that works in a sandbox: Claude calls the tools, Safepit runs them.

    pip install --pre safepit-sdk anthropic
    export SAFEPIT_URL=... SAFEPIT_API_KEY=... ANTHROPIC_API_KEY=...
    python agent.py "Write a script that prints the first 20 primes, and run it"
"""

import os
import sys
from typing import Any

from anthropic import Anthropic
from safepit import Client

MODEL = os.environ.get("ANTHROPIC_MODEL", "claude-opus-5-6")
MAX_STEPS = 30  # an agent that goes round in circles must end too


def main(task: str) -> None:
    claude = Anthropic()
    # The model's API key stays here. In the sandbox, any command could read it.
    with Client() as client, client.create(timeout_sec=1800) as sandbox:
        tools = sandbox.tools()
        messages: list[Any] = [{"role": "user", "content": task}]
        for _ in range(MAX_STEPS):
            answer = claude.messages.create(
                model=MODEL, max_tokens=8000, tools=tools.for_anthropic(), messages=messages
            )
            messages.append({"role": "assistant", "content": answer.content})
            for block in answer.content:
                if block.type == "text":
                    print(block.text)
                elif block.type == "tool_use":
                    print(f"> {block.name} {block.input}")
            if answer.stop_reason != "tool_use":
                return
            results = [tools.answer_anthropic(block) for block in answer.content if block.type == "tool_use"]
            messages.append({"role": "user", "content": results})
        print(f"stopped after {MAX_STEPS} steps", file=sys.stderr)


if __name__ == "__main__":
    main(" ".join(sys.argv[1:]) or "Which Linux is this? Write the answer to os.txt, then read it back.")
