"""The tools that an agent works with in a sandbox, for the function calling of
any model. Names, arguments and answers are those of the MCP server
(internal/gateway/mcp*.go), and the same in the TypeScript SDK: both run the
cases of sdk/testdata/tools.json.

There is no tool here to ask for more network access, on purpose. To ask is
harmless (``sandbox.request_access``), but the answer has to come from a human:
an agent that could approve its own request would have no limits at all. Offer
it as a tool of your own, where your code shows the request to somebody.
"""

from __future__ import annotations

import json
import re
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any, Callable, Generator, List, Mapping, Sequence, Tuple, Union, cast

from .errors import ApiError, ConnectionError, SafepitError, TimeoutError
from .models import ExecResult, FileEntry, no_constant

if TYPE_CHECKING:
    from .client import AsyncSandbox, Sandbox

# The same limits as the MCP server has. What a tool answers goes into the
# context of a model, which pays for it again with every step after it.
_MAX_TEXT = 30_000
_FILE_LINES = 2000
_LIST_ENTRIES = 500
_MAX_EDIT_SIZE = 8 << 20
# A whole number that every JSON parser reads as the same one.
_MAX_INTEGER = 2**53 - 1
# A longer wait than this is more than the clocks of an HTTP client take.
_MAX_TIMEOUT_MS = 2**31 - 1


@dataclass(frozen=True)
class ToolDefinition:
    name: str
    description: str
    #: A JSON schema.
    input_schema: dict[str, Any]


@dataclass(frozen=True)
class ToolResult:
    """What a tool answers: text is for the model, also when is_error is set."""

    text: str
    is_error: bool = False


def _schema(properties: dict[str, Any], *required: str) -> dict[str, Any]:
    return {"type": "object", "properties": properties, "required": list(required), "additionalProperties": False}


def _property(kind: str, description: str) -> dict[str, str]:
    return {"type": kind, "description": description}


def _definitions() -> List[ToolDefinition]:
    return [
        ToolDefinition(
            "exec",
            "Run a shell command, as root by default. Files stay between calls; the cwd and variables of a command "
            "do not. A long output loses its middle. Network access may be limited.",
            _schema(
                {
                    "command": _property("string", "For /bin/sh -c"),
                    "cwd": _property("string", "Default: the workdir"),
                    "user": _property("string", "User to run as"),
                    "timeout_ms": _property("integer", "Kill it after this long (default 10 minutes)"),
                    "background": _property(
                        "boolean", "Start it and return at once, as for a server; send its output to a file to read it"
                    ),
                },
                "command",
            ),
        ),
        ToolDefinition(
            "read_file",
            "Read a text file, or some of its lines.",
            _schema(
                {
                    "path": _property("string", "Absolute, or from the workdir"),
                    "offset": _property("integer", "First line (default 1)"),
                    "limit": _property("integer", f"Lines (default {_FILE_LINES})"),
                },
                "path",
            ),
        ),
        ToolDefinition(
            "write_file",
            "Make a file, with its directories, or replace all of it.",
            _schema(
                {"path": _property("string", "File path"), "content": _property("string", "Full file content")},
                "path",
                "content",
            ),
        ),
        ToolDefinition(
            "edit_file",
            "Replace text in a file. old_string must match exactly, and only once unless replace_all is set.",
            _schema(
                {
                    "path": _property("string", "File path"),
                    "old_string": _property("string", "Text to replace"),
                    "new_string": _property("string", "What takes its place"),
                    "replace_all": _property("boolean", "Replace every occurrence"),
                },
                "path",
                "old_string",
                "new_string",
            ),
        ),
        ToolDefinition(
            "list_files",
            "List a directory: d or f, size, path.",
            _schema({"path": _property("string", "Default: the workdir")}),
        ),
    ]


class _Refusal(Exception):
    """A mistake of the model, with the words that tell it what to do."""


_TYPE_NAMES = {"string": "a string", "integer": "an integer", "boolean": "true or false"}


def _quoted(name: str) -> str:
    # Half of a surrogate pair would make the answer something that can't be sent.
    return json.dumps(name.encode("utf-8", "backslashreplace").decode("utf-8"), ensure_ascii=False)


def _typed(value: object, kind: str) -> object:
    """value as the type that a schema names, or None."""
    if kind == "string":
        return value if isinstance(value, str) else None
    if kind == "boolean":
        return value if isinstance(value, bool) else None
    if isinstance(value, float) and value.is_integer():
        value = int(value)  # JSON has only one kind of numbers
    if isinstance(value, int) and not isinstance(value, bool) and abs(value) <= _MAX_INTEGER:
        return value
    return None


def _read_arguments(tool: ToolDefinition, value: object) -> dict[str, Any]:
    """Check what a model wrote against the schema of the tool.

    An argument that is ignored would do something else than what was asked for.
    """
    if isinstance(value, str):
        try:
            value = json.loads(value, parse_constant=no_constant) if value.strip() else {}
        except (ValueError, RecursionError):
            raise _Refusal(f"the arguments of {tool.name} are not valid JSON") from None
    if value is None:
        value = {}
    if not isinstance(value, Mapping):
        raise _Refusal(f"the arguments of {tool.name} must be a JSON object")
    given = cast(Mapping[object, object], value)
    properties = tool.input_schema["properties"]
    for key in given:
        if key not in properties:
            name = str(key)
            name = name[:64] + "..." if len(name) > 64 else name
            raise _Refusal(f"unknown argument {_quoted(name)}. {tool.name} takes {', '.join(properties)}")
    out: dict[str, Any] = {}
    for key, wanted in properties.items():
        item = given.get(key)
        if item is None:
            if key in tool.input_schema["required"]:
                raise _Refusal(f"{key} is required")
            continue
        out[key] = _typed(item, wanted["type"])
        if out[key] is None:
            raise _Refusal(f"{key} must be {_TYPE_NAMES[wanted['type']]}")
    return out


def _seconds(ms: int) -> str:
    return f"{int(ms / 100 + 0.5) / 10:g} s"


def _size(count: int) -> str:
    if count < 10_000:
        return f"{count} bytes"
    if count < 1_000_000:
        return f"{count // 1000} KB"
    return f"{count / 1e6:.1f} MB"


# The line that the server puts where it left something out itself.
_SERVER_CUT = re.compile(r"\n\[safepit: ([0-9]+) bytes of output left out here\]\n")


def _clip(text: str, limit: int) -> str:
    """Keep the beginning and the end of a text that is longer than limit."""
    if len(text) <= limit:
        return text
    head, middle, tail = text[: limit // 2], text[limit // 2 : -(limit - limit // 2)], text[-(limit - limit // 2) :]
    cut = _SERVER_CUT.search(middle)
    left, about = len(middle), ""
    if cut is not None:
        left, about = left - len(cut.group()) + int(cut.group(1)), "about "
    return f"{head}\n[... {about}{left} characters left out here ...]\n{tail}"


# What the server says of a command that exited with 0, while something that it
# started went on and held its output.
_LEFT_BEHIND = "exec: WaitDelay expired before I/O complete"


def _exec_result(background: bool, res: ExecResult) -> ToolResult:
    error = res.error or ""
    left_behind = error == _LEFT_BEHIND
    # The server says that a command never ran only with the reason, where one
    # that a signal ended has one too.
    not_started = (
        res.exit_code == -1
        and error != ""
        and not res.timed_out
        and not res.oom_killed
        and not left_behind
        and not error.startswith(("signal: ", "some of the output was lost"))
    )
    if not_started or (background and error):
        return ToolResult(f"could not start: {error}", True)
    if background:
        pid = res.pid or 0
        return ToolResult(
            f"started in the background as process {pid}; "
            f"the command kill -TERM -{pid} ends it with all that it started"
        )
    out = f"exit_code: {res.exit_code}\n"
    if left_behind:
        out = (
            "exit_code: 0\nnote: a process that it started is still running, but its output is closed now; "
            "start servers with background=true\n"
        )
    if res.oom_killed:
        out += "killed: the sandbox ran out of memory; use less, or a sandbox with more memory\n"
    elif res.timed_out:
        out += (
            f"timed out: killed after {_seconds(res.duration_ms)}; "
            "give it a larger timeout_ms, or background=true\n"
        )
    elif error and not left_behind:
        out += f"error: {error}\n"
    # The shorter stream leaves the room that it doesn't need to the other.
    whole = len(res.stdout) + len(res.stderr) <= _MAX_TEXT
    half = _MAX_TEXT // 2
    stdout = res.stdout if whole else _clip(res.stdout, max(half, _MAX_TEXT - len(res.stderr)))
    stderr = res.stderr if whole else _clip(res.stderr, max(half, _MAX_TEXT - len(res.stdout)))
    if res.truncated and not _SERVER_CUT.search(res.stdout) and not _SERVER_CUT.search(res.stderr):
        # From an older server, which kept the beginning.
        out += (
            "output truncated: its end is lost; send the output to a file (command > /tmp/out 2>&1) "
            "to read it with read_file or grep\n"
        )
    elif res.truncated or not whole:
        out += (
            "output truncated: the beginning and the end are below; for the rest send the output to a file "
            "(command > /tmp/out 2>&1) and use read_file or grep on it\n"
        )
    if stdout:
        out += f"--- stdout ---\n{stdout}" + ("" if stdout.endswith("\n") else "\n")
    if stderr:
        out += f"--- stderr ---\n{stderr}"
    return ToolResult(out, res.timed_out)


def _is_utf8(data: bytes) -> bool:
    try:
        data.decode("utf-8")
        return True
    except UnicodeDecodeError:
        return False


def _file_window(path: str, data: bytes, first: int, limit: int) -> str:
    """Lines of a file, as many whole ones as fit.

    When that isn't the whole file, it also says what it is and how to go on.
    """
    if not data:
        return f"[{path} is empty]"
    # Not splitlines, which knows more line breaks than the other tools do.
    pieces = data.decode("utf-8", "replace").split("\n")
    lines = [piece + "\n" for piece in pieces[:-1]] + ([pieces[-1]] if pieces[-1] else [])
    if first > len(lines):
        raise _Refusal(f"{path} has only {len(lines)} lines")
    last = first - 1
    room = _MAX_TEXT
    while last < len(lines) and last - first + 1 < limit and len(lines[last]) <= room:
        room -= len(lines[last])
        last += 1
    shown = "".join(lines[first - 1 : last])
    notes: List[str] = []
    if last < first:  # not even one line fits
        shown = lines[last][:_MAX_TEXT]
        last += 1
        notes.append(
            f"line {last} of {len(lines)} is {len(lines[last - 1])} characters long and only its beginning is here; "
            "exec can cut out the rest, for example with cut -c"
        )
    elif first > 1 or last < len(lines):
        notes.append(f"lines {first}-{last} of {len(lines)}, {_size(len(data))} in all")
    if last < len(lines):
        notes.append(f"go on with offset={last + 1}")
    if "\ufffd" in shown and not _is_utf8(data):
        notes.append("not all of it is UTF-8: \ufffd stands for the other bytes")
    if not notes:
        return shown
    return shown + ("" if shown.endswith("\n") else "\n") + f"[{'; '.join(notes)}]"


def _encode(text: str) -> bytes:
    try:
        return text.encode("utf-8")
    except UnicodeEncodeError:
        raise _Refusal("the arguments hold text that is not valid Unicode") from None


def _edit(path: str, data: bytes, old_string: str, new_string: str, replace_all: bool) -> Tuple[bytes, str]:
    """Put new bytes in the place of old ones and leave all others as they are, also those that aren't UTF-8."""
    old, new = _encode(old_string), _encode(new_string)
    found = data.count(old)
    if found == 0:
        raise _Refusal(f"{path}: {_no_match(data, old_string)}")
    first = data.index(old)
    # Two places that overlap are two as well.
    times = 2 if found == 1 and data.find(old, first + 1) >= 0 else found
    line = data.count(b"\n", 0, first) + 1
    if times > 1 and not replace_all:
        raise _Refusal(
            f"{path}: old_string is there {times} times, first on line {line}; "
            "add lines around it until it is there once, or set replace_all=true"
        )
    if len(data) + found * (len(new) - len(old)) > _MAX_EDIT_SIZE:
        raise _Refusal(f"{path} would be over {_MAX_EDIT_SIZE >> 20} MiB; use exec for that")
    done = f"replaced once in {path}, on line {line}"
    if found > 1:
        done = f"replaced {found} times in {path}, first on line {line}"
    return data.replace(old, new), done


def _no_match(data: bytes, old: str) -> str:
    """Why old may not be in data: what a model can't see in what read_file showed it."""
    missing = "old_string is not in the file"
    if "\ufffd" in old and not _is_utf8(data):
        return f"{missing}: its \ufffd stands for bytes that aren't UTF-8; leave them out of old_string"
    if "\r" not in old and "\n" in old and old.replace("\n", "\r\n").encode("utf-8") in data:
        return (
            f"{missing} with these line breaks: the file has \\r\\n, so write them so in old_string and new_string"
        )
    if old.strip() and old.strip().encode("utf-8") in data:
        return f"{missing}, but it is without the spaces and line breaks around it; give those as they are in the file"
    return f"{missing}; read_file shows what it has now, and every space and line break counts"


def _list_text(entries: Sequence[FileEntry]) -> str:
    if not entries:
        return "[the directory is empty]"
    out: List[str] = []
    room = _MAX_TEXT
    for entry in entries[:_LIST_ENTRIES]:
        line = f"{'d' if entry.is_dir else 'f'} {entry.size:10d} {entry.path}\n"
        if len(line) > room:
            break
        room -= len(line)
        out.append(line)
    if len(out) < len(entries):
        out.append(
            f"[only the first {len(out)} of {len(entries)} entries; "
            "use exec for the rest, for example with ls or find]\n"
        )
    return "".join(out)


def _error_text(name: str, path: str, error: SafepitError) -> str:
    """What a tool says of a call that failed; raises what no model can do anything about."""
    if isinstance(error, ConnectionError) or (isinstance(error, ApiError) and error.status == 401):
        raise error
    if isinstance(error, TimeoutError):
        if name == "exec":
            return "no answer in time; the command may have run, in part or in full"
        return "no answer from the sandbox in time"
    if not isinstance(error, ApiError):
        return str(error)
    said = error.message.replace("is a directory; use /v1/files/list", "is a directory; use list_files")
    if error.code == "sandbox_paused":
        return "the sandbox was paused by its owner, and stays paused until they resume it; no tool can do that"
    if name == "exec":
        return said
    if error.status == 413:
        return f"{path} is too large; use exec, for example with head, sed -n or grep"
    if said.startswith(("is a directory", "not a regular file")):
        return f"{path}: {said}"
    if said.endswith("no such file or directory"):
        return f"{said}; list_files shows what is there"
    return said


# One request of a tool, to a Sandbox or an AsyncSandbox: what it returns is
# sent back into the generator, with the latter after it is awaited.
_Request = Callable[[Any], Any]


def _exec_steps(args: Mapping[str, Any]) -> Generator[_Request, Any, ToolResult]:
    if args["command"] == "":
        raise _Refusal("command is required")
    timeout_ms = args.get("timeout_ms", 0)
    if timeout_ms < 0:
        raise _Refusal("timeout_ms must be positive")
    background = args.get("background", False)
    result: ExecResult = yield lambda sandbox: sandbox.exec(
        args["command"],
        cwd=args.get("cwd"),
        user=args.get("user"),
        timeout_ms=min(timeout_ms, _MAX_TIMEOUT_MS) or None,
        background=background,
    )
    return _exec_result(background, result)


def _read_steps(path: str, args: Mapping[str, Any]) -> Generator[_Request, Any, ToolResult]:
    first, limit = args.get("offset", 1), args.get("limit", _FILE_LINES)
    if first < 1:
        raise _Refusal("offset is a line number, from 1 on")
    if limit < 1:
        raise _Refusal("limit must be at least 1")
    data: bytes = yield lambda sandbox: sandbox.files.read(path)
    if b"\0" in data[:8000]:  # like git: text has no NUL near its beginning
        raise _Refusal(
            f"{path} is a binary file ({_size(len(data))}), so its content isn't shown; "
            "use exec to look into it, for example with file, strings or xxd"
        )
    return ToolResult(_file_window(path, data, first, limit))


def _edit_steps(path: str, args: Mapping[str, Any]) -> Generator[_Request, Any, ToolResult]:
    old, new = args["old_string"], args["new_string"]
    if old == "":
        raise _Refusal("old_string is empty; write_file makes a file or replaces all of it")
    if old == new:
        raise _Refusal("old_string and new_string are the same")
    data: bytes = yield lambda sandbox: sandbox.files.read(path)
    if len(data) > _MAX_EDIT_SIZE:
        raise _Refusal(
            f"{path} is too large for edit_file ({_size(len(data))}, at most {_MAX_EDIT_SIZE >> 20} MiB); "
            "use exec, for example with sed"
        )
    edited, done = _edit(path, data, old, new, args.get("replace_all", False))
    yield lambda sandbox: sandbox.files.write(path, edited)
    return ToolResult(done)


def _steps(name: str, args: Mapping[str, Any]) -> Generator[_Request, Any, ToolResult]:
    if name == "exec":
        return (yield from _exec_steps(args))
    path: str = args.get("path", "") or ("." if name == "list_files" else "")
    if path == "":
        raise _Refusal("path is required")
    if name == "read_file":
        return (yield from _read_steps(path, args))
    if name == "edit_file":
        return (yield from _edit_steps(path, args))
    if name == "write_file":
        content = _encode(args["content"])
        yield lambda sandbox: sandbox.files.write(path, content)
        return ToolResult(f"wrote {len(content)} bytes to {path}")
    entries: List[FileEntry] = yield lambda sandbox: sandbox.files.list(path)
    return ToolResult(_list_text(entries))


class _Call:
    """A call of a tool by a model, without how its requests are sent."""

    def __init__(self, name: str, value: object) -> None:
        self._name = name
        self._args: Mapping[str, Any] = {}
        self._run = self._begin(value)

    def _begin(self, value: object) -> Generator[_Request, Any, ToolResult]:
        tools = _definitions()
        tool = next((tool for tool in tools if tool.name == self._name), None)
        if tool is None:
            names = ", ".join(tool.name for tool in tools)
            raise _Refusal(f"unknown tool {_quoted(str(self._name)[:64])}. There are {names}")
        self._args = _read_arguments(tool, value)
        return (yield from _steps(tool.name, self._args))

    def next(self, answer: object) -> Union[_Request, ToolResult]:
        """The next request, after the answer to the one before it, or the result."""
        try:
            return self._run.send(answer)
        except StopIteration as done:
            return cast(ToolResult, done.value)
        except _Refusal as refusal:
            return ToolResult(str(refusal), True)

    def failed(self, error: SafepitError) -> ToolResult:
        return ToolResult(_error_text(self._name, self._args.get("path") or ".", error), True)


def _field(call: object, name: str) -> Any:
    """A field of what a model asked for: a dict, or an object of the model's SDK."""
    return call[name] if isinstance(call, Mapping) else getattr(call, name)


def _flat(result: ToolResult) -> str:
    """For an API that has no flag for errors."""
    return f"Error: {result.text}" if result.is_error else result.text


def _anthropic_result(call: object, result: ToolResult) -> dict[str, Any]:
    return {
        "type": "tool_result",
        "tool_use_id": _field(call, "id"),
        "content": result.text,
        "is_error": result.is_error,
    }


def _openai_result(call: object, result: ToolResult) -> dict[str, Any]:
    return {"type": "function_call_output", "call_id": _field(call, "call_id"), "output": _flat(result)}


def _openai_chat_result(call: object, result: ToolResult) -> dict[str, Any]:
    return {"role": "tool", "tool_call_id": _field(call, "id"), "content": _flat(result)}


# What is for the API of a model is a dict typed as Any, which fits the types of
# every SDK, each with its own TypedDicts.
class _Definitions:
    def definitions(self) -> List[ToolDefinition]:
        """Name, description and JSON schema of each tool."""
        return _definitions()

    def for_anthropic(self) -> List[Any]:
        """The ``tools`` of a request to Anthropic's Messages API."""
        return [
            {"name": tool.name, "description": tool.description, "input_schema": tool.input_schema}
            for tool in _definitions()
        ]

    def for_openai(self) -> List[Any]:
        """The ``tools`` of a request to OpenAI's Responses API."""
        return [
            {
                "type": "function",
                "name": tool.name,
                "description": tool.description,
                "parameters": tool.input_schema,
                # Left out, it would mean strict, where every argument is required.
                "strict": False,
            }
            for tool in _definitions()
        ]

    def for_openai_chat(self) -> List[Any]:
        """The ``tools`` of a request to OpenAI's Chat Completions API, which others speak too."""
        return [
            {
                "type": "function",
                "function": {"name": tool.name, "description": tool.description, "parameters": tool.input_schema},
            }
            for tool in _definitions()
        ]


class SandboxTools(_Definitions):
    """The tools of one sandbox: see ``sandbox.tools()``."""

    def __init__(self, sandbox: "Sandbox") -> None:
        self._sandbox = sandbox

    def run(self, name: str, input: object) -> ToolResult:
        """Run the tool that a model called.

        input is a dict or a JSON string; an argument that is None counts as
        left out. A mistake of the model, or what the sandbox refuses, is an
        answer with ``is_error``. It raises only what no model can do anything
        about: there is no connection, or the API key is refused.
        """
        call = _Call(name, input)
        step = call.next(None)
        while not isinstance(step, ToolResult):
            try:
                answer = step(self._sandbox)
            except SafepitError as error:
                return call.failed(error)
            step = call.next(answer)
        return step

    def answer_anthropic(self, call: object) -> Any:
        """Run a ``tool_use`` block. The answer goes in the next ``user`` message, before any text."""
        return _anthropic_result(call, self.run(_field(call, "name"), _field(call, "input")))

    def answer_openai(self, call: object) -> Any:
        """Run a ``function_call`` item. The answer goes in the next ``input``."""
        return _openai_result(call, self.run(_field(call, "name"), _field(call, "arguments")))

    def answer_openai_chat(self, call: object) -> Any:
        """Run one of the ``tool_calls`` of a message. The answer is the next message."""
        function = _field(call, "function")
        return _openai_chat_result(call, self.run(_field(function, "name"), _field(function, "arguments")))


class AsyncSandboxTools(_Definitions):
    """The tools of one sandbox: see ``sandbox.tools()``."""

    def __init__(self, sandbox: "AsyncSandbox") -> None:
        self._sandbox = sandbox

    async def run(self, name: str, input: object) -> ToolResult:
        """Run the tool that a model called.

        input is a dict or a JSON string; an argument that is None counts as
        left out. A mistake of the model, or what the sandbox refuses, is an
        answer with ``is_error``. It raises only what no model can do anything
        about: there is no connection, or the API key is refused.
        """
        call = _Call(name, input)
        step = call.next(None)
        while not isinstance(step, ToolResult):
            try:
                answer = await step(self._sandbox)
            except SafepitError as error:
                return call.failed(error)
            step = call.next(answer)
        return step

    async def answer_anthropic(self, call: object) -> Any:
        """Run a ``tool_use`` block. The answer goes in the next ``user`` message, before any text."""
        return _anthropic_result(call, await self.run(_field(call, "name"), _field(call, "input")))

    async def answer_openai(self, call: object) -> Any:
        """Run a ``function_call`` item. The answer goes in the next ``input``."""
        return _openai_result(call, await self.run(_field(call, "name"), _field(call, "arguments")))

    async def answer_openai_chat(self, call: object) -> Any:
        """Run one of the ``tool_calls`` of a message. The answer is the next message."""
        function = _field(call, "function")
        return _openai_chat_result(call, await self.run(_field(function, "name"), _field(function, "arguments")))
