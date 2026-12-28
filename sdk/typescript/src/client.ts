import {
  AbortError,
  ApiError,
  ConnectionError,
  ExecError,
  NotFoundError,
  SafepitError,
  StreamError,
  TimeoutError,
  apiErrorFromStatus,
  parseRetryAfter,
} from "./errors.js";
import { SseParser } from "./sse.js";
import type {
  ClientOptions,
  CreateSandboxOptions,
  CredentialInfo,
  CredentialInput,
  DesktopClickOptions,
  DesktopDragOptions,
  DesktopScrollOptions,
  DesktopStatus,
  DesktopStream,
  DesktopStreamOptions,
  EgressInfo,
  EgressPatch,
  EgressPolicy,
  ExecEvent,
  ExecInput,
  ExecOptions,
  ExecResult,
  ExecStreamOptions,
  FileEntry,
  FileListOptions,
  FileWriteOptions,
  ForkOptions,
  GuestStatus,
  McpToken,
  Point,
  ProcessInfo,
  RebuildInfo,
  RequestOptions,
  ResizeOptions,
  SandboxData,
  SandboxSize,
  SecretInfo,
  WriteResult,
} from "./types.js";

const DEFAULT_URL = "http://localhost:8080";
const DEFAULT_TIMEOUT_MS = 60_000;
// The server ends a command after 10 minutes when the request names no timeout.
const SERVER_EXEC_TIMEOUT_MS = 600_000;
const EXEC_TIMEOUT_MARGIN_MS = 30_000;
// Starting the desktop, or typing a long text, may take the server this long.
const SERVER_DESKTOP_TIMEOUT_MS = 60_000;
const DEFAULT_MAX_RETRIES = 2;
const DEFAULT_MAX_RETRY_DELAY_MS = 30_000;
const MAX_REDIRECTS = 5;
// What is read of an answer: enough for any error message, and for an exec
// with the largest output the server keeps.
const MAX_ERROR_BODY = 64 << 10;
const MAX_JSON_BODY = 128 << 20;

interface ProcessLike {
  env?: Record<string, string | undefined>;
}

function processEnv(): Record<string, string | undefined> {
  const proc = (globalThis as { process?: ProcessLike }).process;
  return proc?.env ?? {};
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function asRecord(value: unknown, what: string): Record<string, unknown> {
  if (!isRecord(value)) {
    throw new SafepitError(`unexpected ${what} response`);
  }
  return value;
}

function str(obj: Record<string, unknown>, key: string, fallback = ""): string {
  const value = obj[key];
  return typeof value === "string" ? value : fallback;
}

function num(obj: Record<string, unknown>, key: string, fallback = 0): number {
  const value = obj[key];
  return typeof value === "number" ? value : fallback;
}

function bool(obj: Record<string, unknown>, key: string, fallback = false): boolean {
  const value = obj[key];
  return typeof value === "boolean" ? value : fallback;
}

function optStr(obj: Record<string, unknown>, key: string): string | null {
  const value = obj[key];
  return typeof value === "string" ? value : null;
}

function optNum(obj: Record<string, unknown>, key: string): number | null {
  const value = obj[key];
  return typeof value === "number" ? value : null;
}

function stringMap(value: unknown): Record<string, string> {
  if (!isRecord(value)) {
    return {};
  }
  // fromEntries also keeps a key named __proto__, which out[key] = would not.
  return Object.fromEntries(
    Object.entries(value).filter((entry): entry is [string, string] => typeof entry[1] === "string"),
  );
}

function parseDate(value: unknown, what: string): Date {
  if (typeof value !== "string") {
    throw new SafepitError(`unexpected ${what} timestamp`);
  }
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    throw new SafepitError(`invalid ${what} timestamp`);
  }
  return date;
}

function parseOptDate(value: unknown, what: string): Date | null {
  if (value === undefined || value === null || value === "") {
    return null;
  }
  return parseDate(value, what);
}

function parseSandboxData(value: unknown): SandboxData {
  const obj = asRecord(value, "sandbox");
  const id = str(obj, "id");
  if (id === "") {
    throw new SafepitError("unexpected sandbox response: missing id");
  }
  return {
    id,
    template: str(obj, "template"),
    nodeId: str(obj, "node_id"),
    runtime: str(obj, "runtime"),
    state: str(obj, "state"),
    stateReason: str(obj, "state_reason"),
    createdAt: parseDate(obj["created_at"], "sandbox created_at"),
    updatedAt: parseDate(obj["updated_at"], "sandbox updated_at"),
    expiresAt: parseOptDate(obj["expires_at"], "sandbox expires_at"),
    previewAuth: str(obj, "preview_auth", "public"),
    agentAuth: strings(obj["agent_auth"]),
    metadata: stringMap(obj["metadata"]),
    idlePauseSec: num(obj, "idle_pause_sec"),
    idleDeleteSec: num(obj, "idle_delete_sec"),
    size: parseSize(obj["size"]),
    nextSize: parseSize(obj["next_size"]),
    rebuild: parseRebuild(obj["rebuild"]),
  };
}

function parseSize(value: unknown): SandboxSize | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "sandbox size");
  return { vcpus: num(obj, "vcpus"), memoryMiB: num(obj, "memory_mib"), diskMiB: num(obj, "disk_mib") };
}

function parseRebuild(value: unknown): RebuildInfo | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "rebuild");
  return { kind: str(obj, "kind"), state: str(obj, "state"), step: str(obj, "step"), error: str(obj, "error") };
}

function resizeBody(options: ResizeOptions): Record<string, unknown> {
  const body: Record<string, unknown> = {};
  if (options.vcpus !== undefined) {
    body["vcpus"] = options.vcpus;
  }
  if (options.memoryMiB !== undefined) {
    body["memory_mib"] = options.memoryMiB;
  }
  if (options.diskMiB !== undefined) {
    body["disk_mib"] = options.diskMiB;
  }
  if (options.restart !== undefined) {
    body["restart"] = options.restart;
  }
  return body;
}

function parseExecResult(value: unknown): ExecResult {
  const obj = asRecord(value, "exec");
  const exitCode = obj["exit_code"];
  // Read as 0, an answer that was cut or came from a proxy would be a success.
  if (!Number.isSafeInteger(exitCode)) {
    throw new SafepitError("unexpected exec response: missing exit_code");
  }
  return {
    exitCode: (exitCode as number) + 0,
    stdout: str(obj, "stdout"),
    stderr: str(obj, "stderr"),
    durationMs: num(obj, "duration_ms"),
    timedOut: bool(obj, "timed_out"),
    truncated: bool(obj, "truncated"),
    pid: optNum(obj, "pid"),
    error: optStr(obj, "error"),
  };
}

function parseWriteResult(value: unknown): WriteResult {
  const obj = asRecord(value, "file write");
  return { path: str(obj, "path"), size: num(obj, "size") };
}

function parseFileEntry(value: unknown): FileEntry {
  const obj = asRecord(value, "file entry");
  return {
    name: str(obj, "name"),
    path: str(obj, "path"),
    size: num(obj, "size"),
    mode: str(obj, "mode"),
    isDir: bool(obj, "is_dir"),
    modTime: parseDate(obj["mod_time"], "file mod_time"),
  };
}

function parseProcess(value: unknown): ProcessInfo {
  const obj = asRecord(value, "process");
  const rawCmd = obj["cmd"];
  const cmd = Array.isArray(rawCmd) ? rawCmd.filter((item): item is string => typeof item === "string") : [];
  return {
    pid: num(obj, "pid"),
    cmd,
    startedAt: parseDate(obj["started_at"], "process started_at"),
    running: bool(obj, "running"),
    exitCode: num(obj, "exit_code"),
  };
}

function parseGuestStatus(value: unknown): GuestStatus {
  const obj = asRecord(value, "status");
  return {
    inFlight: num(obj, "in_flight"),
    background: num(obj, "background"),
    uptimeMs: num(obj, "uptime_ms"),
    lastActivity: parseDate(obj["last_activity"], "status last_activity"),
    version: str(obj, "version"),
  };
}

function parseDesktopStatus(value: unknown): DesktopStatus {
  const obj = asRecord(value, "desktop status");
  return {
    installed: bool(obj, "installed"),
    running: bool(obj, "running"),
    viewer: bool(obj, "viewer"),
    display: str(obj, "display"),
    width: num(obj, "width"),
    height: num(obj, "height"),
  };
}

function parsePoint(value: unknown): Point {
  const obj = asRecord(value, "desktop action");
  return { x: num(obj, "x"), y: num(obj, "y") };
}

function parseDesktopStream(value: unknown): DesktopStream {
  const obj = asRecord(value, "desktop link");
  const url = str(obj, "url");
  if (url === "") {
    throw new SafepitError("unexpected desktop link response");
  }
  return {
    url,
    expiresAt: parseDate(obj["expires_at"], "desktop link expires_at"),
    viewOnly: bool(obj, "view_only"),
  };
}

function serializeCredential(credential: CredentialInput): Record<string, string | boolean> {
  const out: Record<string, string | boolean> =
    credential.secret !== undefined
      ? { secret: credential.secret }
      : { domain: credential.domain, header: credential.header, value: credential.value };
  if (credential.allowHttp !== undefined) {
    out["allow_http"] = credential.allowHttp;
  }
  return out;
}

function serializeEgress(policy: EgressPolicy): Record<string, unknown> {
  return serializeEgressPatch({ ...policy, allowDomains: policy.allowDomains ?? [] });
}

function serializeEgressPatch(policy: EgressPatch): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  if (policy.allowDomains !== undefined) {
    out["allow_domains"] = policy.allowDomains;
  }
  if (policy.credentials !== undefined) {
    out["credentials"] = policy.credentials.map(serializeCredential);
  }
  if (policy.blockPrivate !== undefined) {
    out["block_private"] = policy.blockPrivate;
  }
  if (policy.upgradeHttps !== undefined) {
    out["upgrade_https"] = policy.upgradeHttps;
  }
  if (policy.interceptTls !== undefined) {
    out["intercept_tls"] = policy.interceptTls;
  }
  return out;
}

function parseMcpToken(data: unknown): McpToken {
  const obj = asRecord(data, "MCP token");
  for (const key of ["id", "token", "sandbox_id"]) {
    if (str(obj, key) === "") {
      throw new SafepitError(`unexpected MCP token response: missing ${key}`);
    }
  }
  return { id: str(obj, "id"), token: str(obj, "token"), sandboxId: str(obj, "sandbox_id") };
}

function strings(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((item): item is string => typeof item === "string") : [];
}

function parseCredentials(value: unknown, what: string): CredentialInfo[] {
  const list: unknown[] = Array.isArray(value) ? value : [];
  return list.map((raw) => {
    const item = asRecord(raw, what);
    return { domain: str(item, "domain"), header: str(item, "header"), allowHttp: bool(item, "allow_http") };
  });
}

function parseSecretInfo(data: unknown): SecretInfo {
  const obj = asRecord(data, "secret");
  return {
    name: str(obj, "name"),
    bindings: parseCredentials(obj["bindings"], "secret"),
    env: strings(obj["env"]),
  };
}

function parseEgressInfo(data: unknown): EgressInfo {
  const obj = asRecord(data, "egress");
  // A missing list must not read as "nothing is allowed".
  if (!Array.isArray(obj["allow_domains"])) {
    throw new SafepitError("unexpected egress response: missing allow_domains");
  }
  const blockPrivate = obj["block_private"];
  return {
    allowDomains: strings(obj["allow_domains"]),
    credentials: parseCredentials(obj["credentials"], "egress"),
    blockPrivate: typeof blockPrivate === "boolean" ? blockPrivate : null,
    upgradeHttps: strings(obj["upgrade_https"]),
    interceptTls: bool(obj, "intercept_tls"),
  };
}

// checkText refuses half of a surrogate pair. fetch and TextEncoder would turn
// it into U+FFFD, so another command would run or another file be written.
function checkText(text: string): string {
  if (/\p{Surrogate}/u.test(text)) {
    throw new SafepitError("the request holds text that is not valid Unicode");
  }
  return text;
}

// encodeId refuses the ids that would change the path of the request.
function encodeId(id: string): string {
  if (id === "" || id === "." || id === ".." || /\p{Surrogate}/u.test(id)) {
    throw new SafepitError(`invalid sandbox id ${JSON.stringify(id)}`);
  }
  return encodeURIComponent(id);
}

function execBody(input: ExecInput, options: ExecOptions | ExecStreamOptions): Record<string, unknown> {
  const body: Record<string, unknown> = {};
  if (typeof input === "string") {
    body["shell"] = input;
  } else {
    body["cmd"] = Array.from(input);
  }
  if (options.cwd !== undefined) {
    body["cwd"] = options.cwd;
  }
  if (options.user !== undefined) {
    body["user"] = options.user;
  }
  if (options.env !== undefined) {
    body["env"] = options.env;
  }
  if (options.stdin !== undefined) {
    body["stdin"] = options.stdin;
  }
  if (options.timeoutMs !== undefined) {
    body["timeout_ms"] = options.timeoutMs;
  }
  if ("background" in options && options.background !== undefined) {
    body["background"] = options.background;
  }
  return body;
}

// decodeExecEvent reads one event's data, a JSON object; the type falls back to
// the SSE event name. The errors never quote the data: it may hold the key.
function decodeExecEvent(eventName: string | undefined, data: string): ExecEvent {
  let parsed: unknown;
  try {
    parsed = JSON.parse(data) as unknown;
  } catch {
    throw new StreamError("invalid exec event: not JSON");
  }
  if (!isRecord(parsed)) {
    throw new StreamError("invalid exec event: not an object");
  }
  const type = parsed["type"] ?? "";
  const output = parsed["data"] ?? "";
  const exitCode = parsed["exit_code"] ?? 0;
  if (typeof type !== "string" || typeof output !== "string" || !Number.isSafeInteger(exitCode)) {
    throw new StreamError("invalid exec event: a field has the wrong type");
  }
  const name = type || eventName;
  if (name === "stdout" || name === "stderr" || name === "error") {
    // JSON can spell half of a character, which is not text.
    return { type: name, data: output.replace(/\p{Surrogate}/gu, "\ufffd") };
  }
  if (name === "exit") {
    // + 0 turns -0 into 0.
    return { type: "exit", exitCode: (exitCode as number) + 0 };
  }
  throw new StreamError("unknown exec event type");
}

// readBody reads at most limit bytes and stops the transfer there.
async function readBody(response: Response, limit: number): Promise<{ bytes: Uint8Array; whole: boolean }> {
  const reader = response.body?.getReader();
  const chunks: Uint8Array[] = [];
  let size = 0;
  while (reader !== undefined && size <= limit) {
    const chunk = await reader.read();
    if (chunk.done) {
      break;
    }
    chunks.push(chunk.value);
    size += chunk.value.byteLength;
  }
  const whole = size <= limit;
  if (!whole) {
    await reader?.cancel().catch(() => undefined);
  }
  const bytes = new Uint8Array(Math.min(size, limit));
  let at = 0;
  for (const chunk of chunks) {
    const piece = chunk.subarray(0, bytes.length - at);
    bytes.set(piece, at);
    at += piece.length;
  }
  return { bytes, whole };
}

function errorMessageFromText(text: string, status: number): string {
  const trimmed = text.trim();
  if (trimmed !== "") {
    try {
      const parsed: unknown = JSON.parse(trimmed);
      if (isRecord(parsed)) {
        const message = parsed["error"];
        if (typeof message === "string" && message !== "") {
          return message;
        }
      }
    } catch {
      // not JSON; use the raw text below
    }
    return trimmed;
  }
  return `HTTP ${status}`;
}

type BodySpec =
  | { kind: "json"; value: unknown }
  | { kind: "bytes"; value: Uint8Array }
  | { kind: "none" };

interface RequestSpec {
  query?: Record<string, string | undefined> | undefined;
  headers?: Record<string, string> | undefined;
  signal?: AbortSignal | undefined;
  timeoutMs?: number | undefined;
  maxBytes?: number | undefined;
}

interface StreamResponse {
  response: Response;
  abortState: AbortState;
  dispose: () => void;
}

interface AbortState {
  timedOut: boolean;
  abortedByCaller: boolean;
}

interface AbortHandle {
  controller: AbortController;
  state: AbortState;
  clearTimer: () => void;
  dispose: () => void;
}

function toArrayBuffer(bytes: Uint8Array): ArrayBuffer {
  const copy = new Uint8Array(bytes.byteLength);
  copy.set(bytes);
  return copy.buffer;
}

function bodyInitFor(body: BodySpec): BodyInit | undefined {
  if (body.kind === "json") {
    return JSON.stringify(body.value, (key, value: unknown) => {
      checkText(key);
      return typeof value === "string" ? checkText(value) : value;
    });
  }
  if (body.kind === "bytes") {
    return toArrayBuffer(body.value);
  }
  return undefined;
}

// Longest delay setTimeout takes; anything above it fires at once.
const MAX_TIMER_MS = 2 ** 31 - 1;

// execHttpTimeoutMs is how long a buffered exec may take over HTTP: the time
// the command itself has, plus a margin, so the server ends it first.
function execHttpTimeoutMs(commandTimeoutMs: number | undefined): number {
  const command =
    commandTimeoutMs !== undefined && commandTimeoutMs > 0 ? commandTimeoutMs : SERVER_EXEC_TIMEOUT_MS;
  return command + EXEC_TIMEOUT_MARGIN_MS;
}

// cleanApiKey drops surrounding whitespace (a key read from a file ends in a
// newline) and refuses what a header cannot carry, without printing the key:
// the error fetch throws for it would.
function cleanApiKey(value: string): string {
  const key = value.trim();
  if (/[^\x21-\x7e]/.test(key)) {
    throw new SafepitError("the api key contains whitespace or characters an HTTP header cannot carry");
  }
  return key;
}

// cleanUrl checks the gateway's address when the client is made. The error does
// not show it: a password in it would end up in a log.
function cleanUrl(value: string): string {
  const url = value.trim() || DEFAULT_URL;
  if (/^https?:\/\/[^\s\p{Cc}\p{Surrogate}\\/?#@]+(\/[^\s\p{Cc}\p{Surrogate}\\?#]*)?$/iu.test(url)) {
    try {
      new URL(url);
      return url.replace(/\/+$/, "");
    } catch {
      // refused below
    }
  }
  throw new SafepitError(
    "the url must be http://host or https://host, without credentials, query or fragment",
  );
}

class Transport {
  readonly url: string;
  readonly #apiKey: string;
  readonly #timeoutMs: number;
  readonly #hasExplicitTimeout: boolean;
  readonly #maxRetries: number;
  readonly #maxRetryDelayMs: number;
  readonly #fetch: typeof fetch;

  constructor(options: {
    url: string;
    apiKey: string;
    timeoutMs: number | undefined;
    maxRetries: number;
    maxRetryDelayMs: number;
    fetchImpl: typeof fetch;
  }) {
    this.url = options.url;
    this.#apiKey = options.apiKey;
    this.#timeoutMs = options.timeoutMs ?? DEFAULT_TIMEOUT_MS;
    this.#hasExplicitTimeout = options.timeoutMs !== undefined;
    this.#maxRetries = options.maxRetries;
    this.#maxRetryDelayMs = options.maxRetryDelayMs;
    this.#fetch = options.fetchImpl;
  }

  // hideKey takes the key out of text from outside. Case is ignored, because a
  // URL lowercases its host.
  private hideKey(text: string): string {
    const key = this.#apiKey.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    return text.replace(new RegExp(key, "gi"), "[redacted]");
  }

  // errorMessage is the server's message, without the key if it was echoed. A
  // key at the cut is kept whole until then: a piece of it would not be found.
  private async errorMessage(response: Response): Promise<string> {
    const { bytes } = await readBody(response, MAX_ERROR_BODY + this.#apiKey.length);
    let text = new TextDecoder("latin1").decode(bytes);
    const at = text.lastIndexOf(this.#apiKey, MAX_ERROR_BODY - 1);
    text = new TextDecoder("utf-8").decode(bytes.subarray(0, Math.max(MAX_ERROR_BODY, at + this.#apiKey.length)));
    return this.hideKey(errorMessageFromText(text, response.status));
  }

  // execTimeoutMs is the HTTP timeout of a buffered exec; undefined means the
  // client's own, which wins when the user set it.
  execTimeoutMs(options: ExecOptions): number | undefined {
    if (this.#hasExplicitTimeout || options.background === true) {
      return undefined;
    }
    return execHttpTimeoutMs(options.timeoutMs);
  }

  async requestJson(method: string, path: string, body: BodySpec, spec: RequestSpec = {}): Promise<unknown> {
    const bytes = await this.request(method, path, body, { ...spec, maxBytes: MAX_JSON_BODY });
    try {
      return JSON.parse(new TextDecoder("utf-8").decode(bytes)) as unknown;
    } catch {
      // The parser's own message quotes the answer, which may hold the key.
      throw new SafepitError("invalid JSON response");
    }
  }

  async requestBytes(method: string, path: string, body: BodySpec, spec: RequestSpec = {}): Promise<Uint8Array> {
    return this.request(method, path, body, spec);
  }

  async requestVoid(method: string, path: string, body: BodySpec, spec: RequestSpec = {}): Promise<void> {
    await this.request(method, path, body, spec);
  }

  private buildUrl(path: string, query?: Record<string, string | undefined>): string {
    const url = new URL(`${this.url}${path}`);
    if (query !== undefined) {
      for (const [key, value] of Object.entries(query)) {
        if (value !== undefined) {
          url.searchParams.set(key, checkText(value));
        }
      }
    }
    return url.toString();
  }

  private makeAbort(signal: AbortSignal | undefined, timeoutMs: number): AbortHandle {
    const controller = new AbortController();
    const state: AbortState = { timedOut: false, abortedByCaller: false };
    const onAbort = (): void => {
      state.abortedByCaller = true;
      controller.abort();
    };
    let timer: ReturnType<typeof setTimeout> | undefined;
    if (signal !== undefined) {
      if (signal.aborted) {
        onAbort();
      } else {
        signal.addEventListener("abort", onAbort, { once: true });
      }
    }
    if (timeoutMs > 0) {
      timer = setTimeout(() => {
        state.timedOut = true;
        controller.abort();
      }, Math.min(timeoutMs, MAX_TIMER_MS));
    }
    const clearTimer = (): void => {
      if (timer !== undefined) {
        clearTimeout(timer);
        timer = undefined;
      }
    };
    const dispose = (): void => {
      clearTimer();
      if (signal !== undefined) {
        signal.removeEventListener("abort", onAbort);
      }
    };
    return { controller, state, clearTimer, dispose };
  }

  mapFetchError(
    err: unknown,
    state: AbortState,
    signal: AbortSignal | undefined,
    what = "request failed",
  ): Error {
    if (err instanceof SafepitError) {
      return err;
    }
    if (state.timedOut || (err instanceof Error && err.name === "TimeoutError")) {
      return new TimeoutError("request timed out");
    }
    if (state.abortedByCaller || signal?.aborted === true || (err instanceof Error && err.name === "AbortError")) {
      return new AbortError("request aborted");
    }
    const message = err instanceof Error ? err.message : String(err);
    return new ConnectionError(`${what}: ${this.hideKey(message)}`);
  }

  async delay(ms: number, signal?: AbortSignal): Promise<void> {
    if (ms <= 0) {
      if (signal?.aborted === true) {
        throw new AbortError("request aborted");
      }
      return;
    }
    await new Promise<void>((resolve, reject) => {
      if (signal?.aborted === true) {
        reject(new AbortError("request aborted"));
        return;
      }
      const onAbort = (): void => {
        clearTimeout(timer);
        reject(new AbortError("request aborted"));
      };
      const timer = setTimeout(() => {
        signal?.removeEventListener("abort", onAbort);
        resolve();
      }, Math.min(ms, MAX_TIMER_MS));
      signal?.addEventListener("abort", onAbort, { once: true });
    });
  }

  private backoffMs(attempt: number): number {
    return Math.min(100 * 2 ** attempt, 2000);
  }

  private async fetchWithRedirects(
    method: string,
    url: string,
    headers: Headers,
    body: BodyInit | undefined,
    signal: AbortSignal,
  ): Promise<Response> {
    let currentUrl = url;
    for (let redirects = 0; redirects <= MAX_REDIRECTS; redirects += 1) {
      const response = await this.#fetch(currentUrl, {
        method,
        headers,
        body: body ?? null,
        redirect: "manual",
        signal,
      });
      const status = response.status;
      if (response.type === "opaqueredirect") {
        // Browsers hide the target of a manual redirect.
        throw new ConnectionError("the gateway answered with a redirect; set url to its final address");
      }
      if (status === 301 || status === 302 || status === 303 || status === 307 || status === 308) {
        const location = response.headers.get("location");
        if (location === null || location === "") {
          return response;
        }
        try {
          await response.body?.cancel();
        } catch {
          // ignore body cancel errors
        }
        let next: URL;
        try {
          next = new URL(location, currentUrl);
        } catch {
          throw new ConnectionError("the gateway answered with a redirect to an invalid address");
        }
        const origin = this.hideKey(next.origin);
        if (next.origin !== new URL(currentUrl).origin) {
          throw new ConnectionError(`refused to follow redirect to another origin: ${origin}`);
        }
        if (next.username !== "" || next.password !== "") {
          throw new ConnectionError("refused to follow redirect to an address with credentials");
        }
        // Only 307 and 308 keep the method. Turning a DELETE or a PUT into a
        // GET would report a success for a request the gateway never saw.
        if (status !== 307 && status !== 308 && method !== "GET") {
          throw new ConnectionError(
            `refused to follow a ${status} redirect of ${method} to ${origin}: it would become a GET`,
          );
        }
        currentUrl = next.toString();
        continue;
      }
      return response;
    }
    throw new ConnectionError("too many redirects");
  }

  private headersFor(body: BodySpec, extra?: Record<string, string>): Headers {
    const headers = new Headers();
    headers.set("Authorization", `Bearer ${this.#apiKey}`);
    headers.set("Accept", "application/json");
    if (body.kind === "json") {
      headers.set("Content-Type", "application/json");
    } else if (body.kind === "bytes") {
      headers.set("Content-Type", "application/octet-stream");
    }
    if (extra !== undefined) {
      for (const [key, value] of Object.entries(extra)) {
        headers.set(key, value);
      }
    }
    return headers;
  }

  async request(
    method: string,
    path: string,
    body: BodySpec = { kind: "none" },
    spec: RequestSpec = {},
  ): Promise<Uint8Array> {
    const url = this.buildUrl(path, spec.query);
    const payload = bodyInitFor(body);
    const timeoutMs = spec.timeoutMs ?? this.#timeoutMs;
    const idempotent = method === "GET";
    for (let attempt = 0; ; attempt += 1) {
      const abort = this.makeAbort(spec.signal, timeoutMs);
      let response: Response;
      try {
        response = await this.fetchWithRedirects(
          method,
          url,
          this.headersFor(body, spec.headers),
          payload,
          abort.controller.signal,
        );
      } catch (err) {
        abort.dispose();
        const mapped = this.mapFetchError(err, abort.state, spec.signal);
        if (mapped instanceof ConnectionError && idempotent && attempt < this.#maxRetries) {
          await this.delay(this.backoffMs(attempt), spec.signal);
          continue;
        }
        throw mapped;
      }
      try {
        if (response.status === 429) {
          const retryAfter = parseRetryAfter(response.headers.get("retry-after"));
          const message = await this.errorMessage(response).catch(() => "HTTP 429");
          abort.dispose();
          if (
            retryAfter !== undefined &&
            attempt < this.#maxRetries &&
            retryAfter * 1000 <= this.#maxRetryDelayMs
          ) {
            await this.delay(retryAfter * 1000, spec.signal);
            continue;
          }
          throw apiErrorFromStatus(429, message, retryAfter);
        }
        if (!response.ok) {
          const message = await this.errorMessage(response);
          abort.dispose();
          throw apiErrorFromStatus(
            response.status,
            message,
            parseRetryAfter(response.headers.get("retry-after")),
          );
        }
        const { bytes, whole } =
          spec.maxBytes === undefined
            ? { bytes: new Uint8Array(await response.arrayBuffer()), whole: true }
            : await readBody(response, spec.maxBytes);
        abort.dispose();
        if (!whole) {
          throw new SafepitError(`the answer is larger than ${MAX_JSON_BODY >> 20} MiB`);
        }
        return bytes;
      } catch (err) {
        abort.dispose();
        if (err instanceof ApiError) {
          throw err;
        }
        const mapped = this.mapFetchError(err, abort.state, spec.signal);
        if (mapped instanceof ConnectionError && idempotent && attempt < this.#maxRetries) {
          await this.delay(this.backoffMs(attempt), spec.signal);
          continue;
        }
        throw mapped;
      }
    }
  }

  async openStream(
    method: string,
    path: string,
    body: BodySpec,
    spec: RequestSpec = {},
  ): Promise<StreamResponse> {
    const url = this.buildUrl(path, spec.query);
    const payload = bodyInitFor(body);
    const timeoutMs = spec.timeoutMs ?? this.#timeoutMs;
    for (let attempt = 0; ; attempt += 1) {
      const abort = this.makeAbort(spec.signal, timeoutMs);
      let response: Response;
      try {
        response = await this.fetchWithRedirects(
          method,
          url,
          this.headersFor(body, spec.headers),
          payload,
          abort.controller.signal,
        );
      } catch (err) {
        abort.dispose();
        throw this.mapFetchError(err, abort.state, spec.signal);
      }
      try {
        if (response.status === 429) {
          const retryAfter = parseRetryAfter(response.headers.get("retry-after"));
          const message = await this.errorMessage(response).catch(() => "HTTP 429");
          abort.dispose();
          if (
            retryAfter !== undefined &&
            attempt < this.#maxRetries &&
            retryAfter * 1000 <= this.#maxRetryDelayMs
          ) {
            await this.delay(retryAfter * 1000, spec.signal);
            continue;
          }
          throw apiErrorFromStatus(429, message, retryAfter);
        }
        if (!response.ok) {
          const message = await this.errorMessage(response);
          abort.dispose();
          throw apiErrorFromStatus(
            response.status,
            message,
            parseRetryAfter(response.headers.get("retry-after")),
          );
        }
        abort.clearTimer();
        return {
          response,
          abortState: abort.state,
          dispose: () => abort.dispose(),
        };
      } catch (err) {
        abort.dispose();
        if (err instanceof ApiError) {
          throw err;
        }
        throw this.mapFetchError(err, abort.state, spec.signal);
      }
    }
  }
}

export class Client {
  readonly url: string;
  private readonly transport: Transport;

  constructor(options: ClientOptions = {}) {
    const env = processEnv();
    this.url = cleanUrl(options.url ?? env["SAFEPIT_URL"] ?? "");
    const apiKey = cleanApiKey(options.apiKey ?? env["SAFEPIT_API_KEY"] ?? "");
    if (apiKey === "") {
      throw new SafepitError("api key is required: pass apiKey or set SAFEPIT_API_KEY");
    }
    if (typeof fetch !== "function" && options.fetch === undefined) {
      throw new SafepitError("global fetch is not available; Node 18+ or Bun is required");
    }
    const fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.transport = new Transport({
      url: this.url,
      apiKey,
      timeoutMs: options.timeoutMs,
      maxRetries: options.maxRetries ?? DEFAULT_MAX_RETRIES,
      maxRetryDelayMs: options.maxRetryDelayMs ?? DEFAULT_MAX_RETRY_DELAY_MS,
      fetchImpl,
    });
  }

  toJSON(): { url: string } {
    return { url: this.url };
  }

  toString(): string {
    return `Client(url=${this.url})`;
  }

  async create(options: CreateSandboxOptions = {}): Promise<Sandbox> {
    const body: Record<string, unknown> = {};
    if (options.template !== undefined) body["template"] = options.template;
    if (options.env !== undefined) body["env"] = options.env;
    if (options.timeoutSec !== undefined) body["timeout_sec"] = options.timeoutSec;
    if (options.vcpus !== undefined) body["vcpus"] = options.vcpus;
    if (options.memoryMiB !== undefined) body["memory_mib"] = options.memoryMiB;
    if (options.diskMiB !== undefined) body["disk_mib"] = options.diskMiB;
    if (options.metadata !== undefined) body["metadata"] = options.metadata;
    if (options.previewAuth !== undefined) body["preview_auth"] = options.previewAuth;
    if (options.agentAuth !== undefined) body["agent_auth"] = options.agentAuth;
    if (options.egress !== undefined) body["egress"] = serializeEgress(options.egress);
    const data = await this.transport.requestJson("POST", "/v1/sandboxes", { kind: "json", value: body }, {
      signal: options.signal,
    });
    return new Sandbox(this.transport, parseSandboxData(data));
  }

  async get(id: string, options: RequestOptions = {}): Promise<Sandbox> {
    const data = await this.transport.requestJson("GET", `/v1/sandboxes/${encodeId(id)}`, { kind: "none" }, {
      signal: options.signal,
    });
    return new Sandbox(this.transport, parseSandboxData(data));
  }

  async list(options: RequestOptions = {}): Promise<Sandbox[]> {
    const data = await this.transport.requestJson("GET", "/v1/sandboxes", { kind: "none" }, {
      signal: options.signal,
    });
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected sandbox list response");
    }
    return data.map((item) => new Sandbox(this.transport, parseSandboxData(item)));
  }

  /** The secrets a policy of this API key can name, without their values. */
  async listSecrets(options: RequestOptions = {}): Promise<SecretInfo[]> {
    const data = await this.transport.requestJson("GET", "/v1/secrets", { kind: "none" }, {
      signal: options.signal,
    });
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected secret list response");
    }
    return data.map(parseSecretInfo);
  }
}

export class Files {
  private readonly transport: Transport;
  private readonly sandboxId: string;

  constructor(transport: Transport, sandboxId: string) {
    this.transport = transport;
    this.sandboxId = sandboxId;
  }

  async read(path: string, options: RequestOptions = {}): Promise<Uint8Array> {
    return this.transport.requestBytes(
      "GET",
      `/v1/sandboxes/${encodeId(this.sandboxId)}/files`,
      { kind: "none" },
      { query: { path }, signal: options.signal, headers: { Accept: "application/octet-stream" } },
    );
  }

  async readText(path: string, options: RequestOptions = {}): Promise<string> {
    const bytes = await this.read(path, options);
    // ignoreBOM keeps a byte order mark: it is a part of the file.
    return new TextDecoder("utf-8", { ignoreBOM: true }).decode(bytes);
  }

  async write(
    path: string,
    data: Uint8Array | string,
    options: FileWriteOptions = {},
  ): Promise<WriteResult> {
    const bytes = typeof data === "string" ? new TextEncoder().encode(checkText(data)) : data;
    const query: Record<string, string | undefined> = { path };
    if (options.mode !== undefined) {
      query["mode"] = typeof options.mode === "number" ? options.mode.toString(8) : options.mode;
    }
    const result = await this.transport.requestJson(
      "PUT",
      `/v1/sandboxes/${encodeId(this.sandboxId)}/files`,
      { kind: "bytes", value: bytes },
      { query, signal: options.signal },
    );
    return parseWriteResult(result);
  }

  async list(path = ".", options: FileListOptions = {}): Promise<FileEntry[]> {
    const data = await this.transport.requestJson(
      "GET",
      `/v1/sandboxes/${encodeId(this.sandboxId)}/files/list`,
      { kind: "none" },
      { query: { path }, signal: options.signal },
    );
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected file list response");
    }
    return data.map(parseFileEntry);
  }

  async delete(path: string, options: RequestOptions = {}): Promise<void> {
    await this.transport.requestVoid(
      "DELETE",
      `/v1/sandboxes/${encodeId(this.sandboxId)}/files`,
      { kind: "none" },
      { query: { path }, signal: options.signal },
    );
  }
}

/**
 * The screen, mouse and keyboard of a sandbox made from a template with a
 * desktop (`desktop`, `t3os`). Each action answers with where the mouse is
 * after it, and fails with a `ConflictError` while the desktop isn't running.
 */
export class Desktop {
  private readonly transport: Transport;
  private readonly sandboxId: string;

  constructor(transport: Transport, sandboxId: string) {
    this.transport = transport;
    this.sandboxId = sandboxId;
  }

  private path(name: string): string {
    return `/v1/sandboxes/${encodeId(this.sandboxId)}/desktop/${name}`;
  }

  private spec(options: RequestOptions): RequestSpec {
    return {
      signal: options.signal,
      timeoutMs: this.transport.execTimeoutMs({ timeoutMs: SERVER_DESKTOP_TIMEOUT_MS }),
    };
  }

  private async act(action: Record<string, unknown>, options: RequestOptions): Promise<Point> {
    return parsePoint(
      await this.transport.requestJson(
        "POST",
        this.path("action"),
        { kind: "json", value: action },
        this.spec(options),
      ),
    );
  }

  async status(options: RequestOptions = {}): Promise<DesktopStatus> {
    return parseDesktopStatus(
      await this.transport.requestJson("GET", this.path("status"), { kind: "none" }, this.spec(options)),
    );
  }

  /** Starts the desktop and waits until it is ready. */
  async start(options: RequestOptions = {}): Promise<DesktopStatus> {
    return parseDesktopStatus(
      await this.transport.requestJson("POST", this.path("start"), { kind: "none" }, this.spec(options)),
    );
  }

  /** Stops the desktop and the programs open on it. */
  async stop(options: RequestOptions = {}): Promise<DesktopStatus> {
    return parseDesktopStatus(
      await this.transport.requestJson("POST", this.path("stop"), { kind: "none" }, this.spec(options)),
    );
  }

  /** The screen as a PNG image. */
  async screenshot(options: RequestOptions = {}): Promise<Uint8Array> {
    return this.transport.requestBytes("GET", this.path("screenshot"), { kind: "none" }, {
      ...this.spec(options),
      headers: { Accept: "image/png" },
    });
  }

  async click(x: number, y: number, options: DesktopClickOptions = {}): Promise<Point> {
    return this.act({ action: "click", x, y, button: options.button, double: options.double }, options);
  }

  async move(x: number, y: number, options: RequestOptions = {}): Promise<Point> {
    return this.act({ action: "move", x, y }, options);
  }

  async drag(from: Point, to: Point, options: DesktopDragOptions = {}): Promise<Point> {
    return this.act(
      {
        action: "drag",
        from: { x: from.x, y: from.y },
        to: { x: to.x, y: to.y },
        button: options.button,
      },
      options,
    );
  }

  async scroll(
    direction: "up" | "down" | "left" | "right",
    options: DesktopScrollOptions = {},
  ): Promise<Point> {
    return this.act(
      { action: "scroll", direction, amount: options.amount, x: options.at?.x, y: options.at?.y },
      options,
    );
  }

  /** Types a text of at most 5000 characters, in any language. */
  async type(text: string, options: RequestOptions = {}): Promise<Point> {
    return this.act({ action: "type", text }, options);
  }

  /** Presses a key, `"Return"`, or several together, `["ctrl", "l"]`. */
  async press(keys: string | readonly string[], options: RequestOptions = {}): Promise<Point> {
    return this.act({ action: "press", keys: typeof keys === "string" ? [keys] : keys }, options);
  }

  /** Opens an http or https address in the browser of the desktop. */
  async open(url: string, options: RequestOptions = {}): Promise<Point> {
    return this.act({ action: "open", url }, options);
  }

  async cursorPosition(options: RequestOptions = {}): Promise<Point> {
    return this.act({ action: "cursor_position" }, options);
  }

  /**
   * Makes a link that shows the desktop in a browser or an `<iframe>`. The
   * sandbox needs `previewAuth: "token"`, as the desktop templates have.
   */
  async createStream(options: DesktopStreamOptions = {}): Promise<DesktopStream> {
    return parseDesktopStream(
      await this.transport.requestJson(
        "POST",
        this.path("stream"),
        { kind: "json", value: { view_only: options.viewOnly ?? true, ttl_sec: options.ttlSec } },
        { signal: options.signal },
      ),
    );
  }

  /** Ends every link of the sandbox and disconnects who uses one. */
  async revokeStreams(options: RequestOptions = {}): Promise<void> {
    await this.transport.requestVoid("DELETE", this.path("stream"), { kind: "none" }, {
      signal: options.signal,
    });
  }
}

// Node 18 does not define Symbol.asyncDispose; install a shared symbol so
// both `await using` (downlevelled by TypeScript) and manual disposal work.
if (typeof (Symbol as { asyncDispose?: symbol }).asyncDispose !== "symbol") {
  try {
    Object.defineProperty(Symbol, "asyncDispose", {
      value: Symbol.for("Symbol.asyncDispose"),
      configurable: true,
    });
  } catch {
    // an existing non-configurable property is used by await using as is
  }
}

// How often resize asks whether the restart is over.
const RESIZE_POLL_MS = 500;

export class Sandbox {
  private readonly transport: Transport;
  private data: SandboxData;
  readonly files: Files;
  readonly desktop: Desktop;

  constructor(transport: Transport, data: SandboxData) {
    this.transport = transport;
    this.data = data;
    this.files = new Files(transport, data.id);
    this.desktop = new Desktop(transport, data.id);
  }

  get info(): SandboxData {
    return this.data;
  }

  get id(): string {
    return this.data.id;
  }

  get template(): string {
    return this.data.template;
  }

  get nodeId(): string {
    return this.data.nodeId;
  }

  get runtime(): string {
    return this.data.runtime;
  }

  get state(): string {
    return this.data.state;
  }

  /** Why it is `lost`, if the server knows; otherwise empty. */
  get stateReason(): string {
    return this.data.stateReason;
  }

  get createdAt(): Date {
    return this.data.createdAt;
  }

  get updatedAt(): Date {
    return this.data.updatedAt;
  }

  get expiresAt(): Date | null {
    return this.data.expiresAt;
  }

  get idlePauseSec(): number {
    return this.data.idlePauseSec;
  }

  get idleDeleteSec(): number {
    return this.data.idleDeleteSec;
  }

  get previewAuth(): string {
    return this.data.previewAuth;
  }

  get agentAuth(): string[] {
    return this.data.agentAuth;
  }

  get metadata(): Record<string, string> {
    return this.data.metadata;
  }

  get size(): SandboxSize | null {
    return this.data.size;
  }

  get nextSize(): SandboxSize | null {
    return this.data.nextSize;
  }

  get rebuild(): RebuildInfo | null {
    return this.data.rebuild;
  }

  private replaceData(data: unknown): void {
    this.data = parseSandboxData(data);
  }

  async exec(input: ExecInput, options: ExecOptions = {}): Promise<ExecResult> {
    const body = execBody(input, options);
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/exec`,
      { kind: "json", value: body },
      { signal: options.signal, timeoutMs: this.transport.execTimeoutMs(options) },
    );
    const result = parseExecResult(data);
    if (options.check === true && options.background !== true && result.exitCode !== 0) {
      throw new ExecError(result.exitCode);
    }
    return result;
  }

  async *execStream(input: ExecInput, options: ExecStreamOptions = {}): AsyncGenerator<ExecEvent> {
    const body = execBody(input, options);
    const stream = await this.transport.openStream(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/exec`,
      { kind: "json", value: body },
      {
        headers: { Accept: "text/event-stream" },
        signal: options.signal,
      },
    );
    const parser = new SseParser();
    const reader = stream.response.body?.getReader();
    try {
      if (reader === undefined) {
        throw new StreamError("exec stream response has no body");
      }
      try {
        let sawExit = false;
        for (;;) {
          let chunk: Awaited<ReturnType<typeof reader.read>>;
          try {
            chunk = await reader.read();
          } catch (err) {
            throw this.transport.mapFetchError(err, stream.abortState, options.signal, "exec stream failed");
          }
          if (chunk.done) {
            break;
          }
          for (const sseEvent of parser.read(chunk.value)) {
            const event = decodeExecEvent(sseEvent.event, sseEvent.data);
            yield event;
            if (event.type === "exit") {
              sawExit = true;
              if (options.check === true && event.exitCode !== 0) {
                throw new ExecError(event.exitCode);
              }
              return;
            }
          }
        }
        for (const sseEvent of parser.end()) {
          const event = decodeExecEvent(sseEvent.event, sseEvent.data);
          yield event;
          if (event.type === "exit") {
            sawExit = true;
            if (options.check === true && event.exitCode !== 0) {
              throw new ExecError(event.exitCode);
            }
            return;
          }
        }
        if (!sawExit) {
          throw new StreamError("exec stream ended without an exit event");
        }
      } finally {
        try {
          await reader.cancel();
        } catch {
          // ignore stream cancel errors
        }
        reader.releaseLock();
      }
    } finally {
      stream.dispose();
    }
  }

  async listProcesses(options: RequestOptions = {}): Promise<ProcessInfo[]> {
    const data = await this.transport.requestJson(
      "GET",
      `/v1/sandboxes/${encodeId(this.id)}/procs`,
      { kind: "none" },
      { signal: options.signal },
    );
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected process list response");
    }
    return data.map(parseProcess);
  }

  async killProcess(pid: number, options: RequestOptions = {}): Promise<ProcessInfo> {
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/procs/${encodeURIComponent(String(pid))}/kill`,
      { kind: "none" },
      { signal: options.signal },
    );
    return parseProcess(data);
  }

  async status(options: RequestOptions = {}): Promise<GuestStatus> {
    const data = await this.transport.requestJson(
      "GET",
      `/v1/sandboxes/${encodeId(this.id)}/status`,
      { kind: "none" },
      { signal: options.signal },
    );
    return parseGuestStatus(data);
  }

  async pause(options: RequestOptions = {}): Promise<Sandbox> {
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/pause`,
      { kind: "none" },
      { signal: options.signal },
    );
    this.replaceData(data);
    return this;
  }

  async resume(options: RequestOptions = {}): Promise<Sandbox> {
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/resume`,
      { kind: "none" },
      { signal: options.signal },
    );
    this.replaceData(data);
    return this;
  }

  /**
   * Asks a paused or hibernated sandbox to start waking and returns before it
   * is awake. Call it when a command for it is likely to come, for example as
   * the model starts writing a tool call: the wake then overlaps the model.
   * It is not activity: without a call after it, the sandbox pauses again
   * after its usual idle time, and it is not woken this way again until a call
   * comes.
   */
  async wake(options: RequestOptions = {}): Promise<void> {
    await this.transport.requestVoid(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/wake`,
      { kind: "none" },
      { signal: options.signal },
    );
  }

  async fork(options: ForkOptions = {}): Promise<Sandbox> {
    const body: Record<string, unknown> = {};
    if (options.metadata !== undefined) {
      body["metadata"] = options.metadata;
    }
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/fork`,
      { kind: "json", value: body },
      { signal: options.signal },
    );
    return new Sandbox(this.transport, parseSandboxData(data));
  }

  /**
   * Changes the size of the sandbox and keeps its files. More disk is there at
   * once. CPUs, memory and a smaller disk wait in `nextSize` for a restart;
   * `restart: true` does it now, which ends the programs, and waits for its end.
   * Throws a SafepitError when the restart fails: the sandbox then has its old
   * size and all of its files. Only servers with Firecracker can do it; others
   * answer 409.
   */
  async resize(options: ResizeOptions): Promise<Sandbox> {
    const path = `/v1/sandboxes/${encodeId(this.id)}`;
    this.replaceData(
      await this.transport.requestJson(
        "PATCH",
        path,
        { kind: "json", value: resizeBody(options) },
        { signal: options.signal },
      ),
    );
    if (options.restart !== true || options.wait === false) {
      return this;
    }
    while (this.data.rebuild?.state === "running") {
      await this.transport.delay(RESIZE_POLL_MS, options.signal);
      this.replaceData(await this.transport.requestJson("GET", path, { kind: "none" }, { signal: options.signal }));
    }
    const { rebuild } = this.data;
    if (rebuild === null) {
      throw new SafepitError("the server no longer knows of the restart: did its node restart?");
    }
    if (rebuild.state !== "done") {
      throw new SafepitError(`the restart failed while ${rebuild.step}: ${rebuild.error}`);
    }
    return this;
  }

  async setEgress(policy: EgressPolicy, options: RequestOptions = {}): Promise<void> {
    await this.transport.requestVoid(
      "PUT",
      `/v1/sandboxes/${encodeId(this.id)}/egress`,
      { kind: "json", value: serializeEgress(policy) },
      { signal: options.signal },
    );
  }

  async getEgress(options: RequestOptions = {}): Promise<EgressInfo> {
    const data = await this.transport.requestJson(
      "GET",
      `/v1/sandboxes/${encodeId(this.id)}/egress`,
      { kind: "none" },
      { signal: options.signal },
    );
    return parseEgressInfo(data);
  }

  /** Changes only the given fields and returns the policy after the change. */
  async patchEgress(patch: EgressPatch, options: RequestOptions = {}): Promise<EgressInfo> {
    const data = await this.transport.requestJson(
      "PATCH",
      `/v1/sandboxes/${encodeId(this.id)}/egress`,
      { kind: "json", value: serializeEgressPatch(patch) },
      { signal: options.signal },
    );
    return parseEgressInfo(data);
  }

  /**
   * Makes a token that opens the MCP endpoint of this sandbox only. Every call
   * makes another one. It works until the sandbox is deleted, the API key of
   * this client is revoked, or it is revoked itself.
   */
  async createMcpToken(options: RequestOptions = {}): Promise<McpToken> {
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/mcp-token`,
      { kind: "none" },
      { signal: options.signal },
    );
    return parseMcpToken(data);
  }

  async previewUrl(port: number, options: RequestOptions = {}): Promise<string> {
    const data = await this.transport.requestJson(
      "GET",
      `/v1/sandboxes/${encodeId(this.id)}/preview/${encodeURIComponent(String(port))}`,
      { kind: "none" },
      { signal: options.signal },
    );
    const obj = asRecord(data, "preview URL");
    const url = str(obj, "url");
    if (url === "") {
      throw new SafepitError("unexpected preview URL response");
    }
    return url;
  }

  async kill(options: RequestOptions = {}): Promise<void> {
    await this.transport.requestVoid(
      "DELETE",
      `/v1/sandboxes/${encodeId(this.id)}`,
      { kind: "none" },
      { signal: options.signal },
    );
  }

  async [Symbol.asyncDispose](): Promise<void> {
    try {
      await this.kill();
    } catch (err) {
      if (!(err instanceof NotFoundError)) {
        throw err;
      }
    }
  }
}

export function createClient(options?: ClientOptions): Client {
  return new Client(options);
}
