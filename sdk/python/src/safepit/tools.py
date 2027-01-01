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
from typing import (
    TYPE_CHECKING,
    Any,
    Callable,
    Generator,
    List,
    Mapping,
    NamedTuple,
    Optional,
    Sequence,
    Tuple,
    Union,
    cast,
)

from .errors import ApiError, ConnectionError, SafepitError, TimeoutError
from .models import ExecResult, FileEntry, no_constant

if TYPE_CHECKING:
    from .client import AsyncSandbox, Sandbox

# The same limits as the MCP server has. What a tool answers goes into the
# context of a model, which pays for it again with every step after it.
_MAX_TEXT = 10_000  # bytes of UTF-8
_LINE_PART = 9000  # of a long line, with room for a character that is cut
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


def _property(kind: str, description: str = "") -> dict[str, str]:
    """An argument. One whose name says it all has no description."""
    return {"type": kind, "description": description} if description else {"type": kind}


def _definitions() -> List[ToolDefinition]:
    return [
        ToolDefinition(
            "exec",
            "Run a shell command, as root by default. Its cwd and variables are gone at the next call. "
            "Long output loses its middle. Network access may be limited.",
            _schema(
                {
                    "command": _property("string", "For /bin/sh -c"),
                    "cwd": _property("string", "Default: the workdir"),
                    "user": _property("string"),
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
                {"path": _property("string"), "content": _property("string")},
                "path",
                "content",
            ),
        ),
        ToolDefinition(
            "edit_file",
            "Replace text in a file. old_string must match exactly, and only once unless replace_all is set.",
            _schema(
                {
                    "path": _property("string"),
                    "old_string": _property("string"),
                    "new_string": _property("string"),
                    "replace_all": _property("boolean"),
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


def _utf8_size(text: str) -> int:
    return len(text.encode("utf-8", "replace"))


def _cut_before(data: bytes, at: int) -> int:
    """The last place up to at where UTF-8 can be cut between two characters."""
    for i in range(at, max(at - 4, 0), -1):
        if data[i] & 0xC0 != 0x80:
            return i
    return at


def _cut_after(data: bytes, at: int) -> int:
    """The first such place from at on."""
    for i in range(at, min(at + 4, len(data))):
        if data[i] & 0xC0 != 0x80:
            return i
    return at


def _until_cut(text: str) -> str:
    cut = _SERVER_CUT.search(text)
    return text if cut is None else text[: cut.start()]


def _clip(text: str, limit: int) -> Tuple[str, str]:
    """Keep the beginning and the end of a text that is longer than limit bytes.

    The end has more room: what went wrong stands there. The second value is
    what is there before the first gap.
    """
    data = text.encode("utf-8", "replace")
    if len(data) <= limit:
        return text, _until_cut(text)
    room = limit * 3 // 10
    start, end = _cut_before(data, room), _cut_after(data, len(data) - (limit - room))
    left = end - start
    cut = _SERVER_CUT.search(data[start:end].decode("utf-8", "replace"))
    if cut is not None:
        left += int(cut.group(1)) - len(cut.group())
    head, tail = data[:start].decode("utf-8", "replace"), data[end:].decode("utf-8", "replace")
    return f"{head}\n[... {left} bytes left out here ...]\n{tail}", _until_cut(head)


# A command that only shows files: no pipe, no other command after it, and
# nothing that the shell replaces with an output.
_READS_FILES = re.compile(
    r"(?:cd[ \t]+([^\s|;&<>()$`]+)[ \t]*&&[ \t]*)?(cat|head|tail|sed|nl)[ \t]+([^|;&<>()$`\n]+)", re.ASCII
)
# A path that means the same to the shell and to read_file.
_PLAIN_PATH = re.compile(r"[\w./+@%,:=][\w./+@%,:=-]*", re.ASCII)


def _below(directory: str, file: str) -> str:
    """Where file is for a command that runs in directory."""
    if not directory or file.startswith("/"):
        return file
    return f"{directory.rstrip('/')}/{file}" if file else directory


def _rest_of(args: Mapping[str, Any], head: str) -> str:
    """How to get what is missing from the output of a command, of which head is there before the gap."""
    reads = _READS_FILES.fullmatch(args["command"].strip())
    if reads is None:
        return "for the rest print less (grep, tail), or send it to a file (command > /tmp/out 2>&1) and use read_file"
    cd, program, file = reads.groups(default="")
    path = _below(_below(args.get("cwd") or "", cd), file)
    plain = all(_PLAIN_PATH.fullmatch(item) for item in (path, file, cd or "."))
    # A user's commands start in their home, read_file in the workdir.
    if program == "cat" and plain and (not args.get("user") or path.startswith("/")):
        line = head.count("\n") + 1
        return f"read_file with path={path} and offset={line} goes on from the gap, and grep -n finds a line"
    return "it comes from a file: read_file with offset and limit shows any part of it, and grep -n finds a line"


def _shell_path(path: str) -> str:
    """A path as an argument in a command."""
    file = f"./{path}" if path.startswith("-") else path
    quoted = file.replace("'", "'\\''")
    return file if _PLAIN_PATH.fullmatch(file) else f"'{quoted}'"


# What the server says of a command that exited with 0, while something that it
# started went on and held its output.
_LEFT_BEHIND = "exec: WaitDelay expired before I/O complete"


def _exec_result(args: Mapping[str, Any], res: ExecResult) -> ToolResult:
    background = args.get("background") is True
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
    else:
        if res.oom_kills > 0:
            out += (
                f"out of memory: {res.oom_kills} killed in the sandbox while this ran, by it or beside it; "
                "use less, or a sandbox with more memory\n"
            )
        if res.timed_out:
            out += (
                f"timed out: killed after {_seconds(res.duration_ms)}; "
                "give it a larger timeout_ms, or background=true\n"
            )
        elif error and not left_behind:
            out += f"error: {error}\n"
    # The shorter stream leaves the room that it doesn't need to the other.
    out_size, err_size = _utf8_size(res.stdout), _utf8_size(res.stderr)
    stdout, head = _clip(res.stdout, max(_MAX_TEXT // 2, _MAX_TEXT - err_size))
    stderr, _ = _clip(res.stderr, max(_MAX_TEXT // 2, _MAX_TEXT - out_size))
    if res.truncated and not _SERVER_CUT.search(res.stdout) and not _SERVER_CUT.search(res.stderr):
        # From an older server, which kept the beginning.
        out += f"output truncated: its end is lost; {_rest_of(args, res.stdout)}\n"
    elif res.truncated or out_size + err_size > _MAX_TEXT:
        out += f"output truncated: the beginning and the end are below; {_rest_of(args, head)}\n"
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


class _Window(NamedTuple):
    """Lines of a file, as many whole ones as fit, or the beginning of one that doesn't."""

    text: bytes
    last: int  # the last line in text
    lines: int  # of the whole file, as is size
    size: int
    full: bool  # there were more lines to show, but no room
    cut: int  # how long the only line in text is, if it isn't there whole


def _find_window(data: bytes, first: int, limit: Optional[int]) -> _Window:
    """The lines of a whole file from first on. limit is how many the caller asked for, if it did."""
    # Not splitlines, which knows more line breaks than the other tools do.
    pieces = data.split(b"\n")
    lines = [piece + b"\n" for piece in pieces[:-1]] + ([pieces[-1]] if pieces[-1] else [])
    last = first - 1
    most = min(len(lines), last + (_FILE_LINES if limit is None else limit))
    room = _MAX_TEXT
    while last < most and len(lines[last]) <= room:
        room -= len(lines[last])
        last += 1
    full = last < most
    if full and last < first:  # not even one line fits
        line = lines[last]
        return _Window(line[: _cut_before(line, _MAX_TEXT)], last + 1, len(lines), len(data), full, len(line))
    return _Window(b"".join(lines[first - 1 : last]), last, len(lines), len(data), full, 0)


def _sent_window(path: str, text: bytes, about: str) -> _Window:
    """The same of a file that the server looked into, so that it didn't have to send all of it."""
    try:
        got = json.loads(about)
        last, lines, size, cut = (int(got[name]) for name in ("last", "lines", "size", "cut"))
        full, binary = bool(got["full"]), bool(got["binary"])
    except (ValueError, KeyError, TypeError):
        raise _Refusal("the server's answer for a part of a file is not valid") from None
    if binary:
        raise _binary(path, size)
    return _Window(text[: _whole(text)] if cut else text, last, lines, size, full, cut)


def _whole(data: bytes) -> int:
    """How much of data is there without a character of UTF-8 that its end cuts."""
    for i in range(len(data) - 1, max(len(data) - 4, -1), -1):
        if data[i] & 0xC0 != 0x80:
            size = 4 if data[i] >= 0xF0 else 3 if data[i] >= 0xE0 else 2 if data[i] >= 0xC0 else 1
            return i if i + size > len(data) else len(data)
    return len(data)


def _binary(path: str, size: int) -> _Refusal:
    return _Refusal(
        f"{path} is a binary file ({_size(size)}), so its content isn't shown; "
        "use exec to look into it, for example with file, strings or xxd"
    )


def _show_window(path: str, window: _Window, first: int, limit: Optional[int]) -> str:
    """The lines, and when they aren't the whole file what it is and how to go on."""
    part, last, lines, size, full, cut = window
    if first > lines:
        raise _Refusal(f"{path} has only {lines} lines")
    notes: List[str] = []
    if cut:
        notes.append(
            f"line {last} of {lines} is {cut} bytes long, and only its first {len(part)} are here; "
            f"read on with exec: sed -n {last}p {_shell_path(path)} | tail -c +{len(part) + 1} | head -c {_LINE_PART}"
        )
    elif first > 1 or last < lines:
        notes.append(f"lines {first}-{last} of {lines}, {_size(size)} in all")
    if last < lines:
        grep = ", or find a line with grep -n" if not cut and (full or limit is None) else ""
        notes.append(f"go on with offset={last + 1}{grep}")
    if not _is_utf8(part):
        notes.append("not all of it is UTF-8: \ufffd stands for the other bytes")
    shown = part.decode("utf-8", "replace")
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
        size = _utf8_size(line)
        if size > room:
            break
        room -= size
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
    result: ExecResult = yield lambda sandbox: sandbox.exec(
        args["command"],
        cwd=args.get("cwd"),
        user=args.get("user"),
        timeout_ms=min(timeout_ms, _MAX_TIMEOUT_MS) or None,
        background=args.get("background", False),
    )
    return _exec_result(args, result)


def _read_steps(path: str, args: Mapping[str, Any]) -> Generator[_Request, Any, ToolResult]:
    first, limit = args.get("offset", 1), args.get("limit")
    if first < 1:
        raise _Refusal("offset is a line number, from 1 on")
    if limit is not None and limit < 1:
        raise _Refusal("limit must be at least 1")
    count = _FILE_LINES if limit is None else limit
    data, about = yield lambda sandbox: sandbox.files._lines(path, first, count, _MAX_TEXT)
    if about is not None:
        return ToolResult(_show_window(path, _sent_window(path, data, about), first, limit))
    # A file that fits as it is, or a server that sends all of it.
    if not data:
        return ToolResult(f"[{path} is empty]")
    if b"\0" in data[:8000]:  # like git: text has no NUL near its beginning
        raise _binary(path, len(data))
    return ToolResult(_show_window(path, _find_window(data, first, limit), first, limit))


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
