"""sandbox.tools(). The cases of sdk/testdata/tools.json are run by both SDKs."""

from __future__ import annotations

import base64
import json
from pathlib import Path
from types import SimpleNamespace
from typing import Any, Dict, List, Optional
from urllib.parse import unquote

import pytest

from conftest import FakeResponse, json_response
from safepit import AuthError, Client, ConnectionError
from safepit.tools import ToolResult
from test_agents import SANDBOX, Both, both  # noqa: F401  (both is a fixture)

SHARED: Dict[str, List[Dict[str, Any]]] = json.loads(
    (Path(__file__).resolve().parents[2] / "testdata" / "tools.json").read_text(encoding="utf-8")
)
AT = "2026-01-02T03:04:05Z"


def reply(status: int = 200, **what: Any) -> FakeResponse:
    if "json" in what:
        return json_response(json.dumps(what["json"]), status)
    body = base64.b64decode(what["base64"]) if "base64" in what else what["text"].encode("utf-8")
    return FakeResponse(status=status, body=body)


def ran(stdout: str, **more: object) -> FakeResponse:
    return reply(json={"exit_code": 0, "stdout": stdout, "stderr": "", **more})


def with_tools(both: Both, call: Any, *replies: FakeResponse) -> Any:  # noqa: F811
    """What call(tools) returns, waited for; the request for the sandbox itself is forgotten."""

    def calls(client: Any, wait: Any) -> Any:
        tools = wait(client.get("sb1")).tools()
        both.server.requests.clear()
        return wait(call(tools))

    return both.run(calls, json_response(json.dumps(SANDBOX)), *(replies or [reply(500, text="no reply left")]))


def run(both: Both, name: str, input: object, *replies: FakeResponse) -> ToolResult:  # noqa: F811
    result = with_tools(both, lambda tools: tools.run(name, input), *replies)
    assert isinstance(result, ToolResult)
    return result


def test_the_definitions(both: Both) -> None:  # noqa: F811
    tools = with_tools(both, lambda tools: tools.definitions())
    got = [{"name": t.name, "description": t.description, "schema": t.input_schema} for t in tools]
    assert got == SHARED["definitions"]


@pytest.mark.parametrize("case", SHARED["cases"], ids=[case["name"] for case in SHARED["cases"]])
def test_shared_cases(both: Both, case: Dict[str, Any]) -> None:  # noqa: F811
    got = run(both, case["tool"], case["input"], *(reply(**answer) for answer in case["answers"]))
    assert got == ToolResult(case["text"], case["is_error"])
    requests = both.server.requests
    assert [f"{r.method} {r.path}" + unquote(f"?{r.raw_query}" if r.raw_query else "") for r in requests] == [
        want["call"] for want in case["requests"]
    ]
    for request, want in zip(requests, case["requests"]):
        if "json" in want:
            assert json.loads(request.body) == want["json"]
        if "text" in want:
            assert request.body.decode("utf-8") == want["text"]
        if "base64" in want:
            assert request.body == base64.b64decode(want["base64"])


def test_a_long_output_loses_its_middle_and_says_how_much(both: Both) -> None:  # noqa: F811
    text = run(both, "exec", {"command": "x"}, ran("start" + "x" * 50_000 + "end")).text
    assert len(text) < 30_400
    assert "output truncated: the beginning and the end are below" in text
    assert "\n[... 20008 characters left out here ...]\n" in text
    assert "--- stdout ---\nstartx" in text
    assert text.endswith("xend\n")


def test_the_shorter_stream_leaves_its_room_to_the_other(both: Both) -> None:  # noqa: F811
    text = run(both, "exec", {"command": "x"}, ran("x" * 50_000, stderr="why")).text
    assert "[... 20003 characters left out here ...]" in text
    assert text.endswith("--- stderr ---\nwhy")


def test_what_the_server_left_out_counts_too(both: Both) -> None:  # noqa: F811
    out = "x" * 20_000 + "\n[safepit: 1000000 bytes of output left out here]\n" + "y" * 20_000
    text = run(both, "exec", {"command": "x"}, ran(out, truncated=True)).text
    assert "[... about 1010000 characters left out here ...]" in text


def test_a_long_file_is_shown_up_to_a_whole_line(both: Both) -> None:  # noqa: F811
    line = "x" * 99 + "\n"
    text = run(both, "read_file", {"path": "f"}, reply(text=line * 1000)).text
    assert text == line * 300 + "[lines 1-300 of 1000, 100 KB in all; go on with offset=301]"
    text = run(both, "read_file", {"path": "f"}, reply(text="a\n" * 3000)).text
    assert text.endswith("[lines 1-2000 of 3000, 6000 bytes in all; go on with offset=2001]")


def test_a_line_that_is_too_long_is_cut(both: Both) -> None:  # noqa: F811
    got = run(both, "read_file", {"path": "f"}, reply(text="x" * 40_000 + "\nb\n"))
    assert got == ToolResult(
        "x" * 30_000 + "\n[line 1 of 2 is 40001 characters long and only its beginning is here; "
        "exec can cut out the rest, for example with cut -c; go on with offset=2]"
    )


def test_a_file_that_is_too_large_to_edit_stays_as_it_is(both: Both) -> None:  # noqa: F811
    data = "x" * ((8 << 20) - 1)
    got = run(both, "edit_file", {"path": "f", "old_string": "ab", "new_string": "c"}, reply(text=data + "ab"))
    assert got == ToolResult(
        "f is too large for edit_file (8.4 MB, at most 8 MiB); use exec, for example with sed", True
    )
    assert [r.method for r in both.server.requests] == ["GET"]
    got = run(both, "edit_file", {"path": "f", "old_string": "a", "new_string": "bc"}, reply(text=data + "a"))
    assert got == ToolResult("f would be over 8 MiB; use exec for that", True)
    assert [r.method for r in both.server.requests] == ["GET"]


def test_a_long_directory_is_cut(both: Both) -> None:  # noqa: F811
    entries = [{"path": f"f{i}", "size": i, "is_dir": False, "mod_time": AT} for i in range(600)]
    assert run(both, "list_files", {}, reply(json=entries)).text.endswith(
        "f499\n[only the first 500 of 600 entries; use exec for the rest, for example with ls or find]\n"
    )


def test_a_very_long_timeout_still_runs(both: Both) -> None:  # noqa: F811
    got = run(both, "exec", {"command": "x", "timeout_ms": 2**53 - 1}, ran("ok"))
    assert got == ToolResult("exit_code: 0\n--- stdout ---\nok\n")


def test_deep_or_odd_json_is_a_mistake_like_any_other(both: Both) -> None:  # noqa: F811
    for text in ("[" * 200_000, '{"command": NaN}', '{"command": 1' + "0" * 5000 + "}"):
        got = run(both, "exec", text)
        assert got.is_error and got.text in ("the arguments of exec are not valid JSON", "command must be a string")


def test_what_no_model_can_do_anything_about_is_raised(both: Both) -> None:  # noqa: F811
    with pytest.raises(AuthError):
        run(both, "exec", {"command": "ls"}, reply(401, json={"error": "invalid API key"}))
    both.server.reset(lambda request: json_response(json.dumps(SANDBOX)))
    if not both.asynchronous:
        with Client(url=both.server.url, api_key="sp_test_key_123", max_retries=0) as client:
            tools = client.get("sb1").tools()
            client._url = "http://127.0.0.1:1"
            with pytest.raises(ConnectionError):
                tools.run("exec", {"command": "ls"})


def test_no_answer_in_time_is_an_answer(both: Both) -> None:  # noqa: F811
    def calls(client: Any, wait: Any) -> Any:
        tools = wait(client.get("sb1")).tools()
        client._timeout, client._timeout_option = 0.2, 0.2
        return wait(tools.run("exec", {"command": "ls"}))

    late = FakeResponse(chunks=[(b"{}", 1.0)])
    got = both.run(calls, json_response(json.dumps(SANDBOX)), late)
    assert got == ToolResult("no answer in time; the command may have run, in part or in full", True)


@pytest.mark.parametrize("as_object", [False, True], ids=["dict", "object"])
def test_the_shapes_of_each_api(both: Both, as_object: bool) -> None:  # noqa: F811
    def call(**fields: Any) -> Any:
        return SimpleNamespace(**fields) if as_object else fields

    def answered(kind: str, asked: Any, answer: Optional[FakeResponse] = None) -> Any:
        return with_tools(both, lambda tools: getattr(tools, f"answer_{kind}")(asked), *([answer] if answer else []))

    said = "exit_code: 0\n--- stdout ---\nhi\n"
    exec_ = SHARED["definitions"][0]
    first = {kind: with_tools(both, lambda tools, k=kind: getattr(tools, f"for_{k}")())[0]
             for kind in ("anthropic", "openai", "openai_chat")}

    assert first["anthropic"] == {
        "name": "exec",
        "description": exec_["description"],
        "input_schema": exec_["schema"],
    }
    block = call(type="tool_use", id="toolu_1", name="exec", input={"command": "ls"})
    assert answered("anthropic", block, ran("hi\n")) == {
        "type": "tool_result",
        "tool_use_id": "toolu_1",
        "content": said,
        "is_error": False,
    }
    assert answered("anthropic", call(id="toolu_2", name="exec", input={}))["is_error"] is True

    assert first["openai"] == {
        "type": "function",
        "name": "exec",
        "description": exec_["description"],
        "parameters": exec_["schema"],
        "strict": False,
    }
    item = call(type="function_call", call_id="call_1", name="exec", arguments='{"command":"ls"}')
    assert answered("openai", item, ran("hi\n")) == {
        "type": "function_call_output",
        "call_id": "call_1",
        "output": said,
    }
    broken = call(call_id="call_2", name="exec", arguments="{")
    assert answered("openai", broken)["output"] == "Error: the arguments of exec are not valid JSON"

    assert first["openai_chat"] == {
        "type": "function",
        "function": {"name": "exec", "description": exec_["description"], "parameters": exec_["schema"]},
    }
    asked = call(id="call_1", function=call(name="exec", arguments='{"command":"ls"}'))
    assert answered("openai_chat", asked, ran("hi\n")) == {"role": "tool", "tool_call_id": "call_1", "content": said}
    nothing = call(id="call_2", function=call(name="exec", arguments="{}"))
    assert answered("openai_chat", nothing)["content"] == "Error: command is required"
