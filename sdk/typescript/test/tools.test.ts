// sandbox.tools(). The cases of sdk/testdata/tools.json are run by both SDKs.
import { afterAll, beforeAll, expect, test } from "bun:test";
import { AbortError, AuthError, Client, ConnectionError } from "../src/index.js";
import type { SandboxTools } from "../src/index.js";
import testdata from "../../testdata/tools.json" with { type: "json" };

// {{x*3}} in the file stands for xxx.
const shared = JSON.parse(
  JSON.stringify(testdata).replace(/\{\{(.+?)\*(\d+)\}\}/g, (_, unit: string, times: string) => unit.repeat(Number(times))),
) as typeof testdata;

interface Reply {
  status: number;
  json?: unknown;
  text?: string;
  base64?: string;
  window?: string;
}
interface Call {
  call: string;
  window: string | null;
  body: Uint8Array;
}

let server: ReturnType<typeof Bun.serve>;
let calls: Call[] = [];
let replies: Reply[] = [];

beforeAll(() => {
  server = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    async fetch(req) {
      const url = new URL(req.url);
      calls.push({
        call: `${req.method} ${url.pathname}${decodeURIComponent(url.search)}`,
        window: req.headers.get("x-safepit-window"),
        body: new Uint8Array(await req.arrayBuffer()),
      });
      const reply = replies.shift() ?? { status: 500, text: "no reply left" };
      const body =
        reply.base64 !== undefined ? Buffer.from(reply.base64, "base64") : (reply.text ?? JSON.stringify(reply.json));
      const headers = reply.window === undefined ? {} : { "X-Safepit-Window": reply.window };
      return new Response(body, { status: reply.status, headers });
    },
  });
});

afterAll(() => server.stop(true));

const AT = "2026-01-02T03:04:05Z";

async function tools(...list: Reply[]): Promise<SandboxTools> {
  replies = [{ status: 200, json: { id: "sb1", state: "running", created_at: AT, updated_at: AT } }, ...list];
  const client = new Client({ url: `http://127.0.0.1:${server.port}`, apiKey: "sp_test_key_123", maxRetries: 0 });
  const sandbox = await client.get("sb1");
  calls = [];
  return sandbox.tools();
}

const ran = (stdout: string, more: object = {}): Reply => ({
  status: 200,
  json: { exit_code: 0, stdout, stderr: "", ...more },
});

test("the definitions", async () => {
  const kit = await tools();
  expect(kit.definitions().map(({ inputSchema, ...rest }) => ({ ...rest, schema: inputSchema }))).toEqual(
    shared.definitions as never,
  );
});

for (const item of shared.cases) {
  test(item.name, async () => {
    const kit = await tools(...(item.answers as Reply[]));
    const got = await kit.run(item.tool, item.input);
    expect(got).toEqual({ text: item.text, isError: item.is_error });
    const want = item.requests as { call: string; window?: string; json?: unknown; text?: string; base64?: string }[];
    expect(calls.map((c) => c.call)).toEqual(want.map((w) => w.call));
    for (const [i, { window, json, text, base64 }] of want.entries()) {
      if (window !== undefined) expect(calls[i]?.window).toBe(window);
      const body = Buffer.from(calls[i]?.body ?? []);
      if (json !== undefined) expect(JSON.parse(body.toString())).toEqual(json as never);
      if (text !== undefined) expect(body.toString()).toBe(text);
      if (base64 !== undefined) expect(body.toString("base64")).toBe(base64);
    }
  });
}

test("how to get the rest of an output", async () => {
  const stdout = "one\ntwo\nth\n[safepit: 99 bytes of output left out here]\nend\n";
  for (const { input, text } of shared.rest) {
    const got = await (await tools(ran(stdout, { truncated: true }))).run("exec", input);
    expect(got.text.split("\n")[1]).toBe(`output truncated: the beginning and the end are below; ${text}`);
  }
});

test("a cut leaves characters whole", async () => {
  const wide = "\u{1f600}".repeat(20_000);
  const kit = await tools(ran(`a${wide}`), { status: 200, text: `a${wide}` });
  expect((await kit.run("exec", { command: "x" })).text).not.toMatch(/\p{Surrogate}/u);
  expect((await kit.run("read_file", { path: "f" })).text).not.toMatch(/\p{Surrogate}/u);
});

test("a file that is too large to edit stays as it is", async () => {
  const data = "x".repeat((8 << 20) - 1);
  const kit = await tools({ status: 200, text: `${data}ab` }, { status: 200, text: `${data}a` });
  const over = await kit.run("edit_file", { path: "f", old_string: "ab", new_string: "c" });
  expect(over).toEqual({
    text: "f is too large for edit_file (8.4 MB, at most 8 MiB); use exec, for example with sed",
    isError: true,
  });
  const grown = await kit.run("edit_file", { path: "f", old_string: "a", new_string: "bc" });
  expect(grown).toEqual({ text: "f would be over 8 MiB; use exec for that", isError: true });
  expect(calls.map((c) => c.call.split(" ")[0])).toEqual(["GET", "GET"]);
});

test("a long directory is cut", async () => {
  const list = Array.from({ length: 600 }, (_, i) => ({ path: `f${i}`, size: i, is_dir: false, mod_time: AT }));
  const { text } = await (await tools({ status: 200, json: list })).run("list_files", {});
  expect(text).toEndWith(
    "f499\n[only the first 500 of 600 entries; use exec for the rest, for example with ls or find]\n",
  );
});

test("a very long timeout still runs", async () => {
  const kit = await tools(ran("ok"));
  expect(await kit.run("exec", { command: "x", timeout_ms: Number.MAX_SAFE_INTEGER })).toEqual({
    text: "exit_code: 0\n--- stdout ---\nok\n",
    isError: false,
  });
});

test("what no model can do anything about is thrown", async () => {
  const kit = await tools({ status: 401, json: { error: "invalid API key" } });
  await expect(kit.run("exec", { command: "ls" })).rejects.toBeInstanceOf(AuthError);
  await expect(kit.run("exec", { command: "ls" }, { signal: AbortSignal.abort() })).rejects.toBeInstanceOf(AbortError);

  const gone = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: () => Response.json({ id: "sb1", state: "running", created_at: AT, updated_at: AT }),
  });
  const client = new Client({ url: `http://127.0.0.1:${gone.port}`, apiKey: "sp_test_key_123", maxRetries: 0 });
  const sandbox = await client.get("sb1");
  await gone.stop(true);
  await expect(sandbox.tools().run("exec", { command: "ls" })).rejects.toBeInstanceOf(ConnectionError);
});

test("no answer in time is an answer", async () => {
  const slow = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: (req) =>
      req.method === "GET"
        ? Response.json({ id: "sb1", state: "running", created_at: AT, updated_at: AT })
        : new Promise<Response>(() => {}),
  });
  try {
    const url = `http://127.0.0.1:${slow.port}`;
    const sandbox = await new Client({ url, apiKey: "sp_test_key_123", timeoutMs: 300 }).get("sb1");
    expect(await sandbox.tools().run("exec", { command: "ls" })).toEqual({
      text: "no answer in time; the command may have run, in part or in full",
      isError: true,
    });
  } finally {
    await slow.stop(true);
  }
});

test("Anthropic", async () => {
  const kit = await tools(ran("hi\n"));
  const first = kit.forAnthropic()[0];
  expect(Object.keys(first ?? {})).toEqual(["name", "description", "input_schema"]);
  expect(await kit.answerAnthropic({ id: "toolu_1", name: "exec", input: { command: "ls" } })).toEqual({
    type: "tool_result",
    tool_use_id: "toolu_1",
    content: "exit_code: 0\n--- stdout ---\nhi\n",
    is_error: false,
  });
  expect((await kit.answerAnthropic({ id: "toolu_2", name: "exec", input: {} })).is_error).toBe(true);
});

test("OpenAI Responses", async () => {
  const kit = await tools(ran("hi\n"));
  const first = kit.forOpenAI()[0];
  expect(Object.keys(first ?? {})).toEqual(["type", "name", "description", "parameters", "strict"]);
  expect([first?.type, first?.name, first?.strict]).toEqual(["function", "exec", false]);
  expect(await kit.answerOpenAI({ call_id: "call_1", name: "exec", arguments: '{"command":"ls"}' })).toEqual({
    type: "function_call_output",
    call_id: "call_1",
    output: "exit_code: 0\n--- stdout ---\nhi\n",
  });
  const failed = await kit.answerOpenAI({ call_id: "call_2", name: "exec", arguments: "{" });
  expect(failed.output).toBe("Error: the arguments of exec are not valid JSON");
});

test("OpenAI Chat Completions", async () => {
  const kit = await tools(ran("hi\n"));
  const first = kit.forOpenAIChat()[0];
  expect(Object.keys(first ?? {})).toEqual(["type", "function"]);
  expect(Object.keys(first?.function ?? {})).toEqual(["name", "description", "parameters"]);
  const call = { id: "call_1", function: { name: "exec", arguments: '{"command":"ls"}' } };
  expect(await kit.answerOpenAIChat(call)).toEqual({
    role: "tool",
    tool_call_id: "call_1",
    content: "exit_code: 0\n--- stdout ---\nhi\n",
  });
  const failed = await kit.answerOpenAIChat({ id: "c", function: { name: "exec", arguments: "{}" } });
  expect(failed.content).toBe("Error: command is required");
});
