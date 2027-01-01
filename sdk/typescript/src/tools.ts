// The tools that an agent works with in a sandbox, for the function calling of
// any model. Names, arguments and answers are those of the MCP server
// (internal/gateway/mcp*.go), and the same in the Python SDK: both run the
// cases of sdk/testdata/tools.json.
//
// There is no tool here to ask for more network access, on purpose. To ask is
// harmless (sandbox.requestAccess), but the answer has to come from a human: an
// agent that could approve its own request would have no limits at all. Offer it
// as a tool of your own, where your code shows the request to somebody.

import { ApiError, AbortError, ConnectionError, SafepitError, TimeoutError } from "./errors.js";
import type { Sandbox } from "./client.js";
import type { ExecOptions, ExecResult, FileEntry, RequestOptions } from "./types.js";

// The same limits as the MCP server has. What a tool answers goes into the
// context of a model, which pays for it again with every step after it.
const MAX_TEXT = 10_000; // bytes of UTF-8
const LINE_PART = 9000; // of a long line, with room for a character that is cut
const FILE_LINES = 2000;
const LIST_ENTRIES = 500;
const MAX_EDIT_SIZE = 8 << 20;

export type ToolProperty = { type: "string" | "integer" | "boolean"; description?: string };

export type ToolSchema = {
  type: "object";
  properties: Record<string, ToolProperty>;
  required: string[];
  additionalProperties: false;
};

export type ToolDefinition = { name: string; description: string; inputSchema: ToolSchema };

/** What a tool answers: `text` is for the model, also when `isError` is set. */
export interface ToolResult {
  text: string;
  isError: boolean;
}

export type AnthropicTool = { name: string; description: string; input_schema: ToolSchema };
export type AnthropicToolResult = { type: "tool_result"; tool_use_id: string; content: string; is_error: boolean };
export type OpenAITool = {
  type: "function";
  name: string;
  description: string;
  parameters: ToolSchema;
  strict: false;
};
export type OpenAIToolResult = { type: "function_call_output"; call_id: string; output: string };
export type OpenAIChatTool = {
  type: "function";
  function: { name: string; description: string; parameters: ToolSchema };
};
export type OpenAIChatToolResult = { role: "tool"; tool_call_id: string; content: string };

function schema(properties: Record<string, ToolProperty>, ...required: string[]): ToolSchema {
  return { type: "object", properties, required, additionalProperties: false };
}

// An argument whose name says it all has no description.
const property = (type: ToolProperty["type"], description?: string): ToolProperty =>
  description === undefined ? { type } : { type, description };
const text = (description?: string): ToolProperty => property("string", description);
const integer = (description?: string): ToolProperty => property("integer", description);
const yesNo = (description?: string): ToolProperty => property("boolean", description);

function definitions(): ToolDefinition[] {
  return [
    {
      name: "exec",
      description:
        "Run a shell command, as root by default. Its cwd and variables are gone at the next call. " +
        "Long output loses its middle. Network access may be limited.",
      inputSchema: schema(
        {
          command: text("For /bin/sh -c"),
          cwd: text("Default: the workdir"),
          user: text(),
          timeout_ms: integer("Kill it after this long (default 10 minutes)"),
          background: yesNo("Start it and return at once, as for a server; send its output to a file to read it"),
        },
        "command",
      ),
    },
    {
      name: "read_file",
      description: "Read a text file, or some of its lines.",
      inputSchema: schema(
        {
          path: text("Absolute, or from the workdir"),
          offset: integer("First line (default 1)"),
          limit: integer(`Lines (default ${FILE_LINES})`),
        },
        "path",
      ),
    },
    {
      name: "write_file",
      description: "Make a file, with its directories, or replace all of it.",
      inputSchema: schema({ path: text(), content: text() }, "path", "content"),
    },
    {
      name: "edit_file",
      description:
        "Replace text in a file. old_string must match exactly, and only once unless replace_all is set.",
      inputSchema: schema(
        {
          path: text(),
          old_string: text(),
          new_string: text(),
          replace_all: yesNo(),
        },
        "path",
        "old_string",
        "new_string",
      ),
    },
    {
      name: "list_files",
      description: "List a directory: d or f, size, path.",
      inputSchema: schema({ path: text("Default: the workdir") }),
    },
  ];
}

// Refusal is a mistake of the model, with the words that tell it what to do.
class Refusal extends Error {}

type Arguments = Record<string, string | number | boolean>;

const TYPE_NAMES = { string: "a string", integer: "an integer", boolean: "true or false" };

// readArguments checks what a model wrote against the schema of the tool. An
// argument that is ignored would do something else than what was asked for.
function readArguments(tool: ToolDefinition, input: unknown): Arguments {
  let value = input;
  if (typeof value === "string") {
    try {
      value = value.trim() === "" ? {} : (JSON.parse(value) as unknown);
    } catch {
      throw new Refusal(`the arguments of ${tool.name} are not valid JSON`);
    }
  }
  value ??= {};
  if (typeof value !== "object" || Array.isArray(value)) {
    throw new Refusal(`the arguments of ${tool.name} must be a JSON object`);
  }
  const given = value as Record<string, unknown>;
  const { properties, required } = tool.inputSchema;
  const out: Arguments = {};
  for (const key of Object.keys(given)) {
    if (!Object.hasOwn(properties, key)) {
      const name = key.length > 64 ? `${key.slice(0, 64)}...` : key;
      throw new Refusal(
        `unknown argument ${JSON.stringify(name)}. ${tool.name} takes ${Object.keys(properties).join(", ")}`,
      );
    }
  }
  for (const [key, { type }] of Object.entries(properties)) {
    const item = given[key];
    if (item === undefined || item === null) {
      if (required.includes(key)) {
        throw new Refusal(`${key} is required`);
      }
      continue;
    }
    if (type === "integer" ? !Number.isSafeInteger(item) : typeof item !== type) {
      throw new Refusal(`${key} must be ${TYPE_NAMES[type]}`);
    }
    out[key] = item as string | number | boolean;
  }
  return out;
}

const seconds = (ms: number): string => `${Math.round(ms / 100) / 10} s`;

function sizeText(bytes: number): string {
  if (bytes < 10_000) return `${bytes} bytes`;
  if (bytes < 1_000_000) return `${Math.floor(bytes / 1000)} KB`;
  return `${(bytes / 1e6).toFixed(1)} MB`;
}

const utf8 = new TextEncoder();

// cutBefore is the last place up to at where UTF-8 can be cut between two
// characters, cutAfter the first one from at on.
function cutBefore(data: Uint8Array, at: number): number {
  for (let i = at; i > 0 && i > at - 4; i--) {
    if (((data[i] ?? 0) & 0xc0) !== 0x80) return i;
  }
  return at;
}

function cutAfter(data: Uint8Array, at: number): number {
  for (let i = at; i < data.length && i < at + 4; i++) {
    if (((data[i] ?? 0) & 0xc0) !== 0x80) return i;
  }
  return at;
}

const decode = (data: Uint8Array): string => new TextDecoder("utf-8", { ignoreBOM: true }).decode(data);

// The line that the server puts where it left something out itself.
const SERVER_CUT = /\n\[safepit: (\d+) bytes of output left out here\]\n/;

// clip keeps the beginning and the end of a text that is longer than limit
// bytes. The end has more room: what went wrong stands there. head is what is
// there before the first gap.
function clip(value: string, limit: number): { text: string; head: string } {
  const data = utf8.encode(value);
  const until = (text: string): string => text.slice(0, SERVER_CUT.exec(text)?.index);
  if (data.length <= limit) {
    return { text: value, head: until(value) };
  }
  const room = Math.floor((limit * 3) / 10);
  const from = cutBefore(data, room);
  const to = cutAfter(data, data.length - (limit - room));
  const cut = SERVER_CUT.exec(decode(data.subarray(from, to)));
  const left = to - from + (cut === null ? 0 : Number(cut[1]) - cut[0].length);
  const head = decode(data.subarray(0, from));
  return { text: `${head}\n[... ${left} bytes left out here ...]\n${decode(data.subarray(to))}`, head: until(head) };
}

// A command that only shows files: no pipe, no other command after it, and
// nothing that the shell replaces with an output.
const READS_FILES = /^(?:cd[ \t]+([^\s|;&<>()$`]+)[ \t]*&&[ \t]*)?(cat|head|tail|sed|nl)[ \t]+([^|;&<>()$`\n]+)$/;
// A path that means the same to the shell and to read_file.
const PLAIN_PATH = /^[\w./+@%,:=][\w./+@%,:=-]*$/;

// below is where file is for a command that runs in dir.
function below(dir: string, file: string): string {
  if (dir === "" || file.startsWith("/")) return file;
  return file === "" ? dir : `${dir.replace(/\/+$/, "")}/${file}`;
}

// restOf says how to get what is missing from the output of a command, of which
// head is what is there before the gap.
function restOf(args: Arguments, head: string): string {
  const [, cd = "", program, file = ""] = READS_FILES.exec(String(args["command"]).trim()) ?? [];
  if (program === undefined) {
    return "for the rest print less (grep, tail), or send it to a file (command > /tmp/out 2>&1) and use read_file";
  }
  const path = below(below(String(args["cwd"] ?? ""), cd), file);
  const plain = [path, file, cd || "."].every((item) => PLAIN_PATH.test(item));
  // A user's commands start in their home, read_file in the workdir.
  if (program === "cat" && plain && ((args["user"] ?? "") === "" || path.startsWith("/"))) {
    return `read_file with path=${path} and offset=${head.split("\n").length} goes on from the gap, and grep -n finds a line`;
  }
  return "it comes from a file: read_file with offset and limit shows any part of it, and grep -n finds a line";
}

// shellPath is a path as an argument in a command.
function shellPath(path: string): string {
  const file = path.startsWith("-") ? `./${path}` : path;
  return PLAIN_PATH.test(file) ? file : `'${file.replaceAll("'", "'\\''")}'`;
}

// What the server says of a command that exited with 0, while something that it
// started went on and held its output.
const LEFT_BEHIND = "exec: WaitDelay expired before I/O complete";

function execResult(args: Arguments, res: ExecResult): ToolResult {
  const background = args["background"] === true;
  const error = res.error ?? "";
  const leftBehind = error === LEFT_BEHIND;
  // The server says that a command never ran only with the reason, where one
  // that a signal ended has one too.
  const notStarted =
    res.exitCode === -1 &&
    error !== "" &&
    !res.timedOut &&
    !res.oomKilled &&
    !leftBehind &&
    !error.startsWith("signal: ") &&
    !error.startsWith("some of the output was lost");
  if (notStarted || (background && error !== "")) {
    return { text: `could not start: ${error}`, isError: true };
  }
  if (background) {
    const stop = `kill -TERM -${res.pid ?? 0}`;
    return {
      text: `started in the background as process ${res.pid ?? 0}; the command ${stop} ends it with all that it started`,
      isError: false,
    };
  }
  let out = leftBehind
    ? "exit_code: 0\nnote: a process that it started is still running, but its output is closed now; start servers with background=true\n"
    : `exit_code: ${res.exitCode}\n`;
  if (res.oomKilled) {
    out += "killed: the sandbox ran out of memory; use less, or a sandbox with more memory\n";
  } else {
    if (res.oomKills > 0) {
      out += `out of memory: ${res.oomKills} killed in the sandbox while this ran, by it or beside it; use less, or a sandbox with more memory\n`;
    }
    if (res.timedOut) {
      out += `timed out: killed after ${seconds(res.durationMs)}; give it a larger timeout_ms, or background=true\n`;
    } else if (error !== "" && !leftBehind) {
      out += `error: ${error}\n`;
    }
  }
  // The shorter stream leaves the room that it doesn't need to the other.
  const [outSize, errSize] = [utf8.encode(res.stdout).length, utf8.encode(res.stderr).length];
  const room = (other: number): number => Math.max(MAX_TEXT / 2, MAX_TEXT - other);
  const { text: stdout, head } = clip(res.stdout, room(errSize));
  const { text: stderr } = clip(res.stderr, room(outSize));
  if (res.truncated && !SERVER_CUT.test(res.stdout) && !SERVER_CUT.test(res.stderr)) {
    // From an older server, which kept the beginning.
    out += `output truncated: its end is lost; ${restOf(args, res.stdout)}\n`;
  } else if (outSize + errSize > MAX_TEXT || res.truncated) {
    out += `output truncated: the beginning and the end are below; ${restOf(args, head)}\n`;
  }
  if (stdout !== "") {
    out += `--- stdout ---\n${stdout}${stdout.endsWith("\n") ? "" : "\n"}`;
  }
  if (stderr !== "") {
    out += `--- stderr ---\n${stderr}`;
  }
  return { text: out, isError: res.timedOut };
}

// Like git: text has no NUL near its beginning.
const isBinary = (data: Uint8Array): boolean => data.subarray(0, 8000).includes(0);

function isUtf8(data: Uint8Array): boolean {
  try {
    new TextDecoder("utf-8", { fatal: true }).decode(data);
    return true;
  } catch {
    return false;
  }
}

// Window is lines of a file, as many whole ones as fit, or the beginning of one
// that doesn't.
interface Window {
  text: Uint8Array;
  last: number; // the last line in text
  lines: number; // of the whole file, as is size
  size: number;
  full: boolean; // there were more lines to show, but no room
  cut: number; // how long the only line in text is, if it isn't there whole
}

// findWindow is the lines of a whole file. limit is how many the caller asked
// for, if it did.
function findWindow(data: Uint8Array, from: number, limit?: number): Window {
  const ends: number[] = []; // where each line ends
  for (let at = data.indexOf(10); at >= 0; at = data.indexOf(10, at + 1)) {
    ends.push(at + 1);
  }
  if (ends.at(-1) !== data.length) {
    ends.push(data.length); // the last line has no line break
  }
  const start = ends[from - 2] ?? 0;
  const most = Math.min(ends.length, from - 1 + (limit ?? FILE_LINES));
  let last = from - 1;
  while (last < most && (ends[last] ?? 0) - start <= MAX_TEXT) {
    last += 1;
  }
  const full = last < most;
  const about = { lines: ends.length, size: data.length, full };
  if (full && last < from) { // not even one line fits
    const text = data.subarray(start, cutBefore(data, start + MAX_TEXT));
    return { ...about, text, last: last + 1, cut: (ends[last] ?? 0) - start };
  }
  return { ...about, text: data.subarray(start, ends[last - 1] ?? 0), last, cut: 0 };
}

// sentWindow is the same of a file that the server looked into, so that it
// didn't have to send all of it.
function sentWindow(path: string, text: Uint8Array, about: string): Window {
  let got: Partial<Record<string, unknown>> = {};
  try {
    got = Object(JSON.parse(about));
  } catch {
    // refused below
  }
  const [last, lines, size, cut] = [got["last"], got["lines"], got["size"], got["cut"]].map(Number) as [
    number,
    number,
    number,
    number,
  ];
  if (![last, lines, size, cut].every(Number.isSafeInteger)) {
    throw new Refusal("the server's answer for a part of a file is not valid");
  }
  if (got["binary"] === true) {
    throw binary(path, size);
  }
  return { text: cut > 0 ? text.subarray(0, whole(text)) : text, last, lines, size, full: got["full"] === true, cut };
}

// whole is how much of data is there without a character of UTF-8 that its end
// cuts.
function whole(data: Uint8Array): number {
  for (let i = data.length - 1; i >= 0 && i > data.length - 5; i--) {
    const byte = data[i] ?? 0;
    if ((byte & 0xc0) !== 0x80) {
      const size = byte >= 0xf0 ? 4 : byte >= 0xe0 ? 3 : byte >= 0xc0 ? 2 : 1;
      return i + size > data.length ? i : data.length;
    }
  }
  return data.length;
}

const binary = (path: string, size: number): Refusal =>
  new Refusal(
    `${path} is a binary file (${sizeText(size)}), so its content isn't shown; use exec to look into it, for example with file, strings or xxd`,
  );

// showWindow is the lines, and when they aren't the whole file what it is and
// how to go on.
function showWindow(path: string, { text, last, lines, size, full, cut }: Window, from: number, limit?: number): string {
  if (from > lines) {
    throw new Refusal(`${path} has only ${lines} lines`);
  }
  const notes: string[] = [];
  if (cut > 0) {
    notes.push(
      `line ${last} of ${lines} is ${cut} bytes long, and only its first ${text.length} are here; ` +
        `read on with exec: sed -n ${last}p ${shellPath(path)} | tail -c +${text.length + 1} | head -c ${LINE_PART}`,
    );
  } else if (from > 1 || last < lines) {
    notes.push(`lines ${from}-${last} of ${lines}, ${sizeText(size)} in all`);
  }
  if (last < lines) {
    const grep = cut === 0 && (full || limit === undefined) ? ", or find a line with grep -n" : "";
    notes.push(`go on with offset=${last + 1}${grep}`);
  }
  const shown = decode(text);
  if (!isUtf8(text)) {
    notes.push("not all of it is UTF-8: \ufffd stands for the other bytes");
  }
  if (notes.length === 0) {
    return shown;
  }
  return `${shown}${shown.endsWith("\n") ? "" : "\n"}[${notes.join("; ")}]`;
}

// bytesAsText gives every byte a character of its own, so that a place in the
// text is the same place in the data. (It is windows-1252, which has one for each.)
const bytesAsText = (data: Uint8Array): string => new TextDecoder("latin1").decode(data);

function lineOf(data: Uint8Array, at: number): number {
  let line = 1;
  for (let i = data.indexOf(10); i >= 0 && i < at; i = data.indexOf(10, i + 1)) {
    line += 1;
  }
  return line;
}

// editBytes puts new bytes in the place of old ones and leaves all others as
// they are, also those that aren't UTF-8.
function editBytes(
  path: string,
  data: Uint8Array,
  oldString: string,
  newString: string,
  all: boolean,
): { data: Uint8Array; done: string } {
  const old = encode(oldString);
  const replacement = encode(newString);
  const haystack = bytesAsText(data);
  const needle = bytesAsText(old);
  const found: number[] = [];
  for (let at = haystack.indexOf(needle); at >= 0; at = haystack.indexOf(needle, at + needle.length)) {
    found.push(at);
  }
  const first = found[0];
  if (first === undefined) {
    throw new Refusal(`${path}: ${noMatch(data, haystack, oldString)}`);
  }
  // Two places that overlap are two as well.
  const times = found.length === 1 && haystack.includes(needle, first + 1) ? 2 : found.length;
  const line = lineOf(data, first);
  if (times > 1 && !all) {
    throw new Refusal(
      `${path}: old_string is there ${times} times, first on line ${line}; add lines around it until it is there once, or set replace_all=true`,
    );
  }
  const size = data.length + found.length * (replacement.length - old.length);
  if (size > MAX_EDIT_SIZE) {
    throw new Refusal(`${path} would be over ${MAX_EDIT_SIZE >> 20} MiB; use exec for that`);
  }
  const out = new Uint8Array(size);
  let from = 0;
  let to = 0;
  for (const at of found) {
    out.set(data.subarray(from, at), to);
    to += at - from;
    out.set(replacement, to);
    to += replacement.length;
    from = at + old.length;
  }
  out.set(data.subarray(from), to);
  return {
    data: out,
    done:
      found.length > 1
        ? `replaced ${found.length} times in ${path}, first on line ${line}`
        : `replaced once in ${path}, on line ${line}`,
  };
}

function encode(value: string): Uint8Array {
  if (/\p{Surrogate}/u.test(value)) {
    throw new Refusal("the arguments hold text that is not valid Unicode");
  }
  return utf8.encode(value);
}

// noMatch says why old_string may not be in the file: what a model can't see in
// what read_file showed it.
function noMatch(data: Uint8Array, haystack: string, old: string): string {
  const not = "old_string is not in the file";
  const has = (value: string): boolean => haystack.includes(bytesAsText(encode(value)));
  if (old.includes("\ufffd") && !isUtf8(data)) {
    return `${not}: its \ufffd stands for bytes that aren't UTF-8; leave them out of old_string`;
  }
  if (!old.includes("\r") && old.includes("\n") && has(old.replaceAll("\n", "\r\n"))) {
    return `${not} with these line breaks: the file has \\r\\n, so write them so in old_string and new_string`;
  }
  if (old.trim() !== "" && has(old.trim())) {
    return `${not}, but it is without the spaces and line breaks around it; give those as they are in the file`;
  }
  return `${not}; read_file shows what it has now, and every space and line break counts`;
}

function listText(list: readonly FileEntry[]): string {
  if (list.length === 0) {
    return "[the directory is empty]";
  }
  let out = "";
  let room = MAX_TEXT;
  let shown = 0;
  for (const entry of list.slice(0, LIST_ENTRIES)) {
    const line = `${entry.isDir ? "d" : "f"} ${String(entry.size).padStart(10)} ${entry.path}\n`;
    room -= utf8.encode(line).length;
    if (room < 0) {
      break;
    }
    out += line;
    shown += 1;
  }
  if (shown < list.length) {
    out += `[only the first ${shown} of ${list.length} entries; use exec for the rest, for example with ls or find]\n`;
  }
  return out;
}

// errorText is what a tool says of a call that failed, or undefined when no
// model can do anything about it.
function errorText(name: string, path: string, error: unknown): string | undefined {
  if (error instanceof Refusal) {
    return error.message;
  }
  if (error instanceof AbortError || error instanceof ConnectionError || !(error instanceof SafepitError)) {
    return undefined;
  }
  if (error instanceof TimeoutError) {
    return name === "exec"
      ? "no answer in time; the command may have run, in part or in full"
      : "no answer from the sandbox in time";
  }
  if (!(error instanceof ApiError)) {
    return error.message;
  }
  const said = error.message.replace("is a directory; use /v1/files/list", "is a directory; use list_files");
  if (error.status === 401) {
    return undefined;
  }
  if (error.code === "sandbox_paused") {
    return "the sandbox was paused by its owner, and stays paused until they resume it; no tool can do that";
  }
  if (name === "exec") {
    return said;
  }
  if (error.status === 413) {
    return `${path} is too large; use exec, for example with head, sed -n or grep`;
  }
  if (said.startsWith("is a directory") || said.startsWith("not a regular file")) {
    return `${path}: ${said}`;
  }
  return said.endsWith("no such file or directory") ? `${said}; list_files shows what is there` : said;
}

/** The tools of one sandbox: see `sandbox.tools()`. */
export class SandboxTools {
  readonly #sandbox: Sandbox;
  readonly #definitions = definitions();

  constructor(sandbox: Sandbox) {
    this.#sandbox = sandbox;
  }

  /** Name, description and JSON schema of each tool. */
  definitions(): ToolDefinition[] {
    return definitions();
  }

  /**
   * Runs the tool that a model called. input is an object or a JSON string; an
   * argument that is null counts as left out.
   *
   * A mistake of the model, or what the sandbox refuses, is an answer with
   * `isError`. It throws only for what no model can do anything about: the
   * signal was aborted, there is no connection, or the API key is refused.
   */
  async run(name: string, input: unknown, options: RequestOptions = {}): Promise<ToolResult> {
    const tool = this.#definitions.find((item) => item.name === name);
    if (tool === undefined) {
      const names = this.#definitions.map((item) => item.name).join(", ");
      return { text: `unknown tool ${JSON.stringify(String(name).slice(0, 64))}. There are ${names}`, isError: true };
    }
    let args: Arguments = {};
    try {
      args = readArguments(tool, input);
      return await this.#call(name, args, options);
    } catch (error) {
      const said = errorText(name, String(args["path"] ?? "."), error);
      if (said === undefined) {
        throw error;
      }
      return { text: said, isError: true };
    }
  }

  async #call(name: string, args: Arguments, options: RequestOptions): Promise<ToolResult> {
    const { files } = this.#sandbox;
    const request: RequestOptions = options.signal === undefined ? {} : { signal: options.signal };
    if (name === "exec") {
      const command = String(args["command"]);
      const timeoutMs = Number(args["timeout_ms"] ?? 0);
      const background = args["background"] === true;
      if (command === "") {
        throw new Refusal("command is required");
      }
      if (timeoutMs < 0) {
        throw new Refusal("timeout_ms must be positive");
      }
      const execOptions: ExecOptions = { ...request };
      if (args["cwd"] !== undefined) execOptions.cwd = String(args["cwd"]);
      if (args["user"] !== undefined) execOptions.user = String(args["user"]);
      if (timeoutMs > 0) execOptions.timeoutMs = timeoutMs;
      if (background) execOptions.background = true;
      const result = await this.#sandbox.exec(command, execOptions);
      return execResult(args, result);
    }
    const path = String(args["path"] ?? "") || (name === "list_files" ? "." : "");
    if (path === "") {
      throw new Refusal("path is required");
    }
    const ok = (said: string): ToolResult => ({ text: said, isError: false });
    if (name === "list_files") {
      return ok(listText(await files.list(path, request)));
    }
    if (name === "read_file") {
      const from = Number(args["offset"] ?? 1);
      const limit = args["limit"] === undefined ? undefined : Number(args["limit"]);
      if (from < 1) {
        throw new Refusal("offset is a line number, from 1 on");
      }
      if (limit !== undefined && limit < 1) {
        throw new Refusal("limit must be at least 1");
      }
      const window = { from, count: limit ?? FILE_LINES, limit: MAX_TEXT };
      const { data, about } = await files.lines(path, window, request);
      if (about !== null) {
        return ok(showWindow(path, sentWindow(path, data, about), from, limit));
      }
      // A file that fits as it is, or a server that sends all of it.
      if (data.length === 0) {
        return ok(`[${path} is empty]`);
      }
      if (isBinary(data)) {
        throw binary(path, data.length);
      }
      return ok(showWindow(path, findWindow(data, from, limit), from, limit));
    }
    if (name === "write_file") {
      const content = encode(String(args["content"]));
      await files.write(path, content, request);
      return ok(`wrote ${content.length} bytes to ${path}`);
    }
    const oldString = String(args["old_string"]);
    const newString = String(args["new_string"]);
    if (oldString === "") {
      throw new Refusal("old_string is empty; write_file makes a file or replaces all of it");
    }
    if (oldString === newString) {
      throw new Refusal("old_string and new_string are the same");
    }
    const data = await files.read(path, request);
    if (data.length > MAX_EDIT_SIZE) {
      throw new Refusal(
        `${path} is too large for edit_file (${sizeText(data.length)}, at most ${MAX_EDIT_SIZE >> 20} MiB); use exec, for example with sed`,
      );
    }
    const edited = editBytes(path, data, oldString, newString, args["replace_all"] === true);
    await files.write(path, edited.data, request);
    return ok(edited.done);
  }

  /** The `tools` of a request to Anthropic's Messages API. */
  forAnthropic(): AnthropicTool[] {
    return definitions().map(({ name, description, inputSchema }) => ({
      name,
      description,
      input_schema: inputSchema,
    }));
  }

  /** Runs a `tool_use` block. The answer goes in the next `user` message, before any text. */
  async answerAnthropic(
    call: { id: string; name: string; input: unknown },
    options: RequestOptions = {},
  ): Promise<AnthropicToolResult> {
    const { text: content, isError } = await this.run(call.name, call.input, options);
    return { type: "tool_result", tool_use_id: call.id, content, is_error: isError };
  }

  /** The `tools` of a request to OpenAI's Responses API. */
  forOpenAI(): OpenAITool[] {
    return definitions().map(({ name, description, inputSchema }) => ({
      type: "function",
      name,
      description,
      parameters: inputSchema,
      // Left out, it would mean strict, where every argument is required.
      strict: false,
    }));
  }

  /** Runs a `function_call` item. The answer goes in the next `input`. */
  async answerOpenAI(
    call: { call_id: string; name: string; arguments: string },
    options: RequestOptions = {},
  ): Promise<OpenAIToolResult> {
    const output = flat(await this.run(call.name, call.arguments, options));
    return { type: "function_call_output", call_id: call.call_id, output };
  }

  /** The `tools` of a request to OpenAI's Chat Completions API, which others speak too. */
  forOpenAIChat(): OpenAIChatTool[] {
    return definitions().map(({ name, description, inputSchema }) => ({
      type: "function",
      function: { name, description, parameters: inputSchema },
    }));
  }

  /** Runs one of the `tool_calls` of a message. The answer is the next message. */
  async answerOpenAIChat(
    call: { id: string; function: { name: string; arguments: string } },
    options: RequestOptions = {},
  ): Promise<OpenAIChatToolResult> {
    const content = flat(await this.run(call.function.name, call.function.arguments, options));
    return { role: "tool", tool_call_id: call.id, content };
  }
}

// flat is for an API that has no flag for errors.
function flat(result: ToolResult): string {
  return result.isError ? `Error: ${result.text}` : result.text;
}
