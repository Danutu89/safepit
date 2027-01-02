import {
  AbortError,
  ApiError,
  ConnectionError,
  ExecError,
  NotFoundError,
  RateLimitError,
  SafepitError,
  StreamError,
  TimeoutError,
  apiErrorFromStatus,
  parseRetryAfter,
} from "./errors.js";
import { AccessRequests, parseAccessRequest, parseBlockedHosts, parseMe, parseTemplates } from "./access.js";
import type { ApiErrorDetails, ErrorLimit } from "./errors.js";
import { SseParser } from "./sse.js";
import { Webhooks } from "./webhooks.js";
import { SandboxTools } from "./tools.js";
import { ManyFiles, writeQuery } from "./writemany.js";
import type { Job } from "./writemany.js";
import type {
  AgentAccount,
  SandboxAccount,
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
  FileWrite,
  FileWriteOptions,
  ForkManyOptions,
  ForkOptions,
  GuestStatus,
  ImportSnapshotOptions,
  ListSandboxesOptions,
  McpToken,
  Point,
  ProcessInfo,
  RebuildInfo,
  RequestOptions,
  RunCommand,
  SandboxQueue,
  CPULimit,
  SandboxRun,
  ResizeOptions,
  UpdateSandboxOptions,
  SandboxData,
  SandboxSize,
  SizeRevert,
  SandboxUsage,
  SaveSnapshotOptions,
  SecretInfo,
  Snapshot,
  ExecOutput,
  ExecBy,
  ExecRecord,
  Lease,
  MutationOptions,
  WriteResult,
  AccessRequest,
  BlockedHost,
  BlockedHostsOptions,
  KeyInfo,
  TemplateInfo,
} from "./types.js";
import { VERSION } from "./version.js";

const WINDOW = "X-Safepit-Window";
// Safepit Cloud. Who runs a server of their own gives its address.
const DEFAULT_URL = "https://api.safepit.dev";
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

export function asRecord(value: unknown, what: string): Record<string, unknown> {
  if (!isRecord(value)) {
    throw new SafepitError(`unexpected ${what} response`);
  }
  return value;
}

export function str(obj: Record<string, unknown>, key: string, fallback = ""): string {
  const value = obj[key];
  return typeof value === "string" ? value : fallback;
}

export function num(obj: Record<string, unknown>, key: string, fallback = 0): number {
  const value = obj[key];
  return typeof value === "number" ? value : fallback;
}

export function bool(obj: Record<string, unknown>, key: string, fallback = false): boolean {
  const value = obj[key];
  return typeof value === "boolean" ? value : fallback;
}

export function optStr(obj: Record<string, unknown>, key: string): string | null {
  const value = obj[key];
  return typeof value === "string" ? value : null;
}

export function optNum(obj: Record<string, unknown>, key: string): number | null {
  const value = obj[key];
  return typeof value === "number" ? value : null;
}

export function stringMap(value: unknown): Record<string, string> {
  if (!isRecord(value)) {
    return {};
  }
  // fromEntries also keeps a key named __proto__, which out[key] = would not.
  return Object.fromEntries(
    Object.entries(value).filter((entry): entry is [string, string] => typeof entry[1] === "string"),
  );
}

export function parseDate(value: unknown, what: string): Date {
  if (typeof value !== "string") {
    throw new SafepitError(`unexpected ${what} timestamp`);
  }
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    throw new SafepitError(`invalid ${what} timestamp`);
  }
  return date;
}

export function parseOptDate(value: unknown, what: string): Date | null {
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
    pauseReason: str(obj, "pause_reason"),
    createdAt: parseDate(obj["created_at"], "sandbox created_at"),
    updatedAt: parseDate(obj["updated_at"], "sandbox updated_at"),
    expiresAt: parseOptDate(obj["expires_at"], "sandbox expires_at"),
    previewAuth: str(obj, "preview_auth", "public"),
    agentAuth: strings(obj["agent_auth"]),
    agentAccounts: accountsOf(obj["agent_accounts"]),
    run: parseRun(obj["run"]),
    queue: parseQueue(obj["queue"]),
    metadata: stringMap(obj["metadata"]),
    idlePauseSec: num(obj, "idle_pause_sec"),
    idleDeleteSec: num(obj, "idle_delete_sec"),
    runEndsAt: parseOptDate(obj["run_ends_at"], "sandbox run_ends_at"),
    cpuLimit: parseCPULimit(obj["cpu_limit"]),
    size: parseSize(obj["size"]),
    nextSize: parseSize(obj["next_size"]),
    sizeRevert: parseSizeRevert(obj["size_revert"]),
    rebuild: parseRebuild(obj["rebuild"]),
    usage: parseUsage(obj["usage"]),
    keyId: str(obj, "key_id"),
    parentId: str(obj, "parent_id"),
    fromSnapshot: str(obj, "snapshot"),
    name: str(obj, "name"),
  };
}

function parseQueue(value: unknown): SandboxQueue | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "queue");
  return { position: num(obj, "position"), expiresAt: parseDate(obj["expires_at"], "queue expires_at") };
}

export function parseCPULimit(value: unknown): CPULimit | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "cpu_limit");
  return {
    vcpus: num(obj, "vcpus"),
    reason: str(obj, "reason"),
    since: parseDate(obj["since"], "cpu_limit since"),
    until: parseDate(obj["until"], "cpu_limit until"),
  };
}

export function parseRun(value: unknown): SandboxRun | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "run");
  const onExit = obj["on_exit"];
  return {
    state: str(obj, "state"),
    pid: num(obj, "pid"),
    startedAt: parseDate(obj["started_at"], "run started_at"),
    exitedAt: parseOptDate(obj["exited_at"], "run exited_at"),
    exitCode: optNum(obj, "exit_code"),
    oomKilled: bool(obj, "oom_killed"),
    timedOut: bool(obj, "timed_out"),
    error: str(obj, "error"),
    reason: str(obj, "reason"),
    deleteAfterSec: isRecord(onExit) ? num(onExit, "delete_after_sec") : null,
  };
}

function runBody(run: RunCommand): Record<string, unknown> {
  const { cmd, deleteAfterSec, ...options } = run;
  const body = execBody(cmd, options);
  if (deleteAfterSec !== undefined) body["on_exit"] = { delete_after_sec: deleteAfterSec };
  return body;
}

function accountsOf(value: unknown): SandboxAccount[] {
  return (Array.isArray(value) ? value : []).map((raw) => {
    const item = asRecord(raw, "agent account");
    return { agent: str(item, "agent"), account: str(item, "account") };
  });
}

function parseUsage(value: unknown): SandboxUsage | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "sandbox usage");
  return {
    activeMs: num(obj, "active_ms"),
    egressBytesIn: num(obj, "egress_bytes_in"),
    egressBytesOut: num(obj, "egress_bytes_out"),
    asOf: parseDate(obj["as_of"], "sandbox usage as_of"),
  };
}

export function parseSize(value: unknown): SandboxSize | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "sandbox size");
  return { vcpus: num(obj, "vcpus"), memoryMiB: num(obj, "memory_mib"), diskMiB: num(obj, "disk_mib") };
}

function parseSizeRevert(value: unknown): SizeRevert | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "size_revert");
  return {
    vcpus: num(obj, "vcpus"),
    memoryMiB: num(obj, "memory_mib"),
    at: parseDate(obj["at"], "size_revert at"),
    waitsFor: str(obj, "waits_for"),
  };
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
  if (options.revertAfterSec !== undefined) {
    body["revert_after_sec"] = options.revertAfterSec;
  }
  if (options.restart !== undefined) {
    body["restart"] = options.restart;
  }
  return body;
}

export function parseSnapshot(value: unknown): Snapshot {
  const obj = asRecord(value, "snapshot");
  const id = str(obj, "id");
  if (id === "") {
    throw new SafepitError("unexpected snapshot response: missing id");
  }
  return {
    id,
    name: str(obj, "name"),
    state: str(obj, "state"),
    error: str(obj, "error"),
    rootOnly: bool(obj, "root_only"),
    template: str(obj, "template"),
    runtime: str(obj, "runtime"),
    nodeId: str(obj, "node_id"),
    shared: bool(obj, "shared"),
    sandboxId: str(obj, "sandbox_id"),
    image: str(obj, "image"),
    vcpus: num(obj, "vcpus"),
    memoryMiB: num(obj, "memory_mib"),
    diskMiB: num(obj, "disk_mib"),
    sizeBytes: num(obj, "size_bytes"),
    createdAt: parseDate(obj["created_at"], "snapshot created_at"),
    updatedAt: parseDate(obj["updated_at"], "snapshot updated_at"),
  };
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
    oomKilled: bool(obj, "oom_killed"),
    oomKills: num(obj, "oom_kills"),
    running: bool(obj, "running"),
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
    oomKilled: bool(obj, "oom_killed"),
    oomKills: num(obj, "oom_kills"),
    timedOut: bool(obj, "timed_out"),
  };
}

function parseLease(value: unknown): Lease {
  const obj = asRecord(value, "lease");
  return {
    id: str(obj, "id"),
    sandboxId: str(obj, "sandbox_id"),
    ttlSec: num(obj, "ttl_sec"),
    expiresAt: parseDate(obj["expires_at"], "lease expires_at"),
  };
}

function parseExecRecord(value: unknown): ExecRecord {
  const obj = asRecord(value, "exec history");
  return {
    id: str(obj, "id"),
    cmd: strings(obj["cmd"]),
    shell: str(obj, "shell"),
    cwd: str(obj, "cwd"),
    user: str(obj, "user"),
    background: bool(obj, "background"),
    cmdTruncated: bool(obj, "cmd_truncated"),
    state: str(obj, "state"),
    exitCode: optNum(obj, "exit_code"),
    oomKilled: bool(obj, "oom_killed"),
    oomKills: num(obj, "oom_kills"),
    timedOut: bool(obj, "timed_out"),
    error: optStr(obj, "error"),
    pid: optNum(obj, "pid"),
    startedAt: parseDate(obj["started_at"], "exec started_at"),
    durationMs: num(obj, "duration_ms"),
    truncated: bool(obj, "truncated"),
    by: parseExecBy(obj["by"]),
  };
}

function parseExecBy(value: unknown): ExecBy | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "exec by");
  const client = obj["client"] === undefined ? null : asRecord(obj["client"], "exec client");
  return {
    keyId: str(obj, "key_id"),
    client: client && { kind: str(client, "kind"), name: str(client, "name"), version: str(client, "version") },
    actor: str(obj, "actor"),
  };
}

function parseExecOutput(value: unknown): ExecOutput {
  const obj = asRecord(value, "exec output");
  return { ...parseExecRecord(value), stdout: str(obj, "stdout"), stderr: str(obj, "stderr") };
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

export function strings(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((item): item is string => typeof item === "string") : [];
}

function parseCredentials(value: unknown, what: string): CredentialInfo[] {
  const list: unknown[] = Array.isArray(value) ? value : [];
  return list.map((raw) => {
    const item = asRecord(raw, what);
    return {
      domain: str(item, "domain"),
      header: str(item, "header"),
      allowHttp: bool(item, "allow_http"),
      ...(str(item, "secret") !== "" && { secret: str(item, "secret") }),
      ...(bool(item, "gone") && { gone: true }),
    };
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

export function parseEgressInfo(data: unknown): EgressInfo {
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
export function checkText(text: string): string {
  if (/\p{Surrogate}/u.test(text)) {
    throw new SafepitError("the request holds text that is not valid Unicode");
  }
  return text;
}

// encodeId refuses the ids that would change the path of the request.
export function encodeId(id: string, what = "sandbox"): string {
  if (id === "" || id === "." || id === ".." || /\p{Surrogate}/u.test(id)) {
    throw new SafepitError(`invalid ${what} id ${JSON.stringify(id)}`);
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
  if ("waitMs" in options && options.waitMs !== undefined) {
    body["wait_ms"] = options.waitMs;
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
    const exit = { type: "exit" as const, exitCode: (exitCode as number) + 0 };
    const kills = num(parsed, "oom_kills");
    return {
      ...exit,
      ...(parsed["oom_killed"] === true ? { oomKilled: true as const } : {}),
      ...(kills > 0 ? { oomKills: kills } : {}),
    };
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

function errorLimit(value: unknown): ErrorLimit | undefined {
  if (!isRecord(value) || typeof value["name"] !== "string") {
    return undefined;
  }
  return {
    name: value["name"],
    max: num(value, "max"),
    asked: optNum(value, "asked") ?? undefined,
    used: optNum(value, "used") ?? undefined,
  };
}

// errorFromText reads the body of an error: {"error": "message", …}, or all of
// it inside "error".
function errorFromText(text: string, status: number): { message: string; details: ApiErrorDetails } {
  const trimmed = text.trim();
  if (trimmed === "") {
    return { message: `HTTP ${status}`, details: {} };
  }
  try {
    const parsed: unknown = JSON.parse(trimmed);
    if (isRecord(parsed)) {
      const inner = parsed["error"];
      const fields = isRecord(inner) ? inner : parsed;
      const message = isRecord(inner) ? inner["message"] : inner;
      if (typeof message === "string" && message !== "") {
        const after = optNum(fields, "retry_after_sec");
        return {
          message,
          details: {
            code: str(fields, "code"),
            retryable: bool(fields, "retryable"),
            retryAfter: after !== null && after >= 0 ? after : undefined,
            limit: errorLimit(fields["limit"]),
            url: str(fields, "url"),
          },
        };
      }
    }
  } catch {
    // not JSON; use the raw text below
  }
  return { message: trimmed, details: {} };
}

type BodySpec =
  | { kind: "json"; value: unknown }
  | { kind: "bytes"; value: Uint8Array }
  | { kind: "none" };

interface RequestSpec {
  query?: Record<string, string | readonly string[] | undefined> | undefined;
  headers?: Record<string, string> | undefined;
  signal?: AbortSignal | undefined;
  timeoutMs?: number | undefined;
  maxBytes?: number | undefined;
  /** Gets the headers of the answer. */
  seen?: ((headers: Headers) => void) | undefined;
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

export class Transport {
  readonly url: string;
  /** The server doesn't take several files in one request, which files.writeMany found out. */
  noArchives = false;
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

  // error is what the server says, without the key if it was echoed. A key at
  // the cut is kept whole until then: a piece of it would not be found.
  private async error(response: Response): Promise<ApiError> {
    const { bytes } = await readBody(response, MAX_ERROR_BODY + this.#apiKey.length);
    let text = new TextDecoder("latin1").decode(bytes);
    const at = text.lastIndexOf(this.#apiKey, MAX_ERROR_BODY - 1);
    text = new TextDecoder("utf-8").decode(bytes.subarray(0, Math.max(MAX_ERROR_BODY, at + this.#apiKey.length)));
    const { message, details } = errorFromText(text, response.status);
    return apiErrorFromStatus(response.status, this.hideKey(message), {
      code: this.hideKey(details.code ?? ""),
      retryable: details.retryable,
      retryAfter: parseRetryAfter(response.headers.get("retry-after")) ?? details.retryAfter,
      limit: details.limit && { ...details.limit, name: this.hideKey(details.limit.name) },
      url: this.hideKey(details.url ?? ""),
    });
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

  private buildUrl(path: string, query?: Record<string, string | readonly string[] | undefined>): string {
    const url = new URL(`${this.url}${path}`);
    if (query !== undefined) {
      for (const [key, value] of Object.entries(query)) {
        for (const item of value === undefined ? [] : typeof value === "string" ? [value] : value) {
          url.searchParams.append(key, checkText(item));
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

  // retryDelayMs is how long to wait before the request is sent again, or
  // undefined when it isn't. A 429 did nothing yet. Neither did a call that waits
  // for the first one with its idempotency key.
  retryDelayMs(error: ApiError, attempt: number): number | undefined {
    const again = error.status === 429 || error.code === "idempotency_in_progress";
    if (!again || error.retryAfter === undefined || attempt >= this.#maxRetries) {
      return undefined;
    }
    const ms = error.retryAfter * 1000;
    return ms <= this.#maxRetryDelayMs ? ms : undefined;
  }

  private headersFor(body: BodySpec, extra?: Record<string, string>): Headers {
    const headers = new Headers();
    headers.set("Authorization", `Bearer ${this.#apiKey}`);
    headers.set("Accept", "application/json");
    headers.set("User-Agent", `safepit-sdk-ts/${VERSION}`);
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
    const idempotent = method === "GET" || spec.headers?.["Idempotency-Key"] !== undefined;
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
        if (!response.ok) {
          const error = await this.error(response);
          abort.dispose();
          const wait = this.retryDelayMs(error, attempt);
          if (wait === undefined) {
            throw error;
          }
          await this.delay(wait, spec.signal);
          continue;
        }
        const { bytes, whole } =
          spec.maxBytes === undefined
            ? { bytes: new Uint8Array(await response.arrayBuffer()), whole: true }
            : await readBody(response, spec.maxBytes);
        abort.dispose();
        if (!whole) {
          throw new SafepitError(`the answer is larger than ${MAX_JSON_BODY >> 20} MiB`);
        }
        spec.seen?.(response.headers);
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
        if (!response.ok) {
          const error = await this.error(response);
          abort.dispose();
          const wait = this.retryDelayMs(error, attempt);
          if (wait === undefined) {
            throw error;
          }
          await this.delay(wait, spec.signal);
          continue;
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

// mutation is what a call that changes a sandbox sends besides its body.
function mutation(options: MutationOptions): RequestSpec {
  const key = options.idempotencyKey;
  if (key === undefined) {
    return { signal: options.signal };
  }
  if (!/^[\x21-\x7e]{1,255}$/.test(key)) {
    throw new SafepitError("an idempotency key is 1 to 255 visible ASCII characters");
  }
  return { signal: options.signal, headers: { "Idempotency-Key": key } };
}

export class Client {
  readonly url: string;
  readonly webhooks: Webhooks;
  readonly snapshots: Snapshots;
  readonly accessRequests: AccessRequests;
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
    this.webhooks = new Webhooks(this.transport);
    this.snapshots = new Snapshots(this.transport);
    this.accessRequests = new AccessRequests(this.transport);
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
    if (options.snapshot !== undefined) {
      // A server from before snapshots would create a sandbox without it.
      await this.snapshots.get(options.snapshot, options);
      body["snapshot"] = options.snapshot;
    }
    if (options.env !== undefined) body["env"] = options.env;
    if (options.timeoutSec !== undefined) body["timeout_sec"] = options.timeoutSec;
    if (options.idlePauseSec !== undefined) body["idle_pause_sec"] = options.idlePauseSec;
    if (options.queueSec !== undefined) body["queue_sec"] = options.queueSec;
    if (options.placement !== undefined) body["placement"] = options.placement;
    if (options.name !== undefined) body["name"] = options.name;
    if (options.vcpus !== undefined) body["vcpus"] = options.vcpus;
    if (options.memoryMiB !== undefined) body["memory_mib"] = options.memoryMiB;
    if (options.diskMiB !== undefined) body["disk_mib"] = options.diskMiB;
    if (options.metadata !== undefined) body["metadata"] = options.metadata;
    if (options.previewAuth !== undefined) body["preview_auth"] = options.previewAuth;
    if (options.agentAuth !== undefined) body["agent_auth"] = options.agentAuth;
    if (options.egress !== undefined) body["egress"] = serializeEgress(options.egress);
    if (options.run !== undefined) body["run"] = runBody(options.run);
    const data = await this.transport.requestJson(
      "POST",
      "/v1/sandboxes",
      { kind: "json", value: body },
      mutation(options),
    );
    const sandbox = new Sandbox(this.transport, parseSandboxData(data));
    if (options.run !== undefined && sandbox.run === null && sandbox.queue === null) {
      await sandbox.kill(); // the server is from before `run` and left it out
      throw new SafepitError("this server is too old for run");
    }
    return sandbox;
  }

  async get(id: string, options: RequestOptions = {}): Promise<Sandbox> {
    const data = await this.transport.requestJson("GET", `/v1/sandboxes/${encodeId(id)}`, { kind: "none" }, {
      signal: options.signal,
    });
    return new Sandbox(this.transport, parseSandboxData(data));
  }

  async list(options: ListSandboxesOptions = {}): Promise<Sandbox[]> {
    const want = Object.entries(options.metadata ?? {});
    const data = await this.transport.requestJson("GET", "/v1/sandboxes", { kind: "none" }, {
      query: { meta: want.map(([key, value]) => `${key}=${value}`) },
      signal: options.signal,
    });
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected sandbox list response");
    }
    // An older server doesn't know the filter and answers with all of them.
    return data
      .map((item) => new Sandbox(this.transport, parseSandboxData(item)))
      .filter((sandbox) => want.every(([key, value]) => Object.hasOwn(sandbox.metadata, key) && sandbox.metadata[key] === value));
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

  /** The accounts for coding agents that this API key can name in `agentAuth`. Never their tokens. */
  async agentAccounts(options: RequestOptions = {}): Promise<AgentAccount[]> {
    const data = await this.transport.requestJson("GET", "/v1/agent-accounts", { kind: "none" }, {
      signal: options.signal,
    });
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected agent account list response");
    }
    return data.map((raw) => {
      const item = asRecord(raw, "agent account");
      return {
        agent: str(item, "agent"),
        name: str(item, "name"),
        default: bool(item, "default"),
        expiresAt: parseOptDate(item["expires_at"], "agent account expires_at"),
      };
    });
  }

  /** What a sandbox can be made from, with the size it gets by default. */
  async templates(options: RequestOptions = {}): Promise<TemplateInfo[]> {
    return parseTemplates(
      await this.transport.requestJson("GET", "/v1/templates", { kind: "none" }, { signal: options.signal }),
    );
  }

  /** The API key of this client and what it may do. */
  async me(options: RequestOptions = {}): Promise<KeyInfo> {
    return parseMe(await this.transport.requestJson("GET", "/v1/me", { kind: "none" }, { signal: options.signal }));
  }
}

/** The named snapshots of the owner of the API key. */
export class Snapshots {
  private readonly transport: Transport;

  constructor(transport: Transport) {
    this.transport = transport;
  }

  /** The oldest first. */
  async list(options: RequestOptions = {}): Promise<Snapshot[]> {
    const data = await this.transport.requestJson("GET", "/v1/snapshots", { kind: "none" }, {
      signal: options.signal,
    });
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected snapshot list response");
    }
    return data.map(parseSnapshot);
  }

  /** By name or id, as everywhere. */
  async get(snapshot: string, options: RequestOptions = {}): Promise<Snapshot> {
    const data = await this.transport.requestJson("GET", `/v1/snapshots/${encodeId(snapshot)}`, { kind: "none" }, {
      signal: options.signal,
    });
    return parseSnapshot(data);
  }

  /** Deletes a snapshot. The sandboxes made of it stay. */
  async delete(snapshot: string, options: RequestOptions = {}): Promise<void> {
    await this.transport.requestVoid("DELETE", `/v1/snapshots/${encodeId(snapshot)}`, { kind: "none" }, {
      signal: options.signal,
    });
  }

  /** Lists a directory of a snapshot, without starting a sandbox. */
  async files(snapshot: string, path = "/", options: RequestOptions = {}): Promise<FileEntry[]> {
    const data = await this.transport.requestJson("GET", `/v1/snapshots/${encodeId(snapshot)}/files`, { kind: "none" }, {
      query: { path },
      signal: options.signal,
    });
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected file list response");
    }
    return data.map(parseFileEntry);
  }

  /**
   * Starts to make a snapshot out of a public Docker or OCI image, and returns
   * while it is `creating`. `waitReady` waits for the end.
   */
  async importImage(image: string, options: ImportSnapshotOptions): Promise<Snapshot> {
    const body: Record<string, unknown> = { image, name: options.name };
    if (options.template !== undefined) body["template"] = options.template;
    if (options.vcpus !== undefined) body["vcpus"] = options.vcpus;
    if (options.memoryMiB !== undefined) body["memory_mib"] = options.memoryMiB;
    if (options.diskMiB !== undefined) body["disk_mib"] = options.diskMiB;
    const data = await this.transport.requestJson("POST", "/v1/snapshots/import", { kind: "json", value: body }, {
      signal: options.signal,
    });
    return parseSnapshot(data);
  }

  /** Waits until a snapshot is `ready`; throws when it could not be made. */
  async waitReady(snapshot: string, options: RequestOptions & { pollMs?: number } = {}): Promise<Snapshot> {
    for (;;) {
      const found = await this.get(snapshot, options);
      if (found.state === "ready") return found;
      if (found.state !== "creating") {
        throw new SafepitError(`the snapshot ${found.name} could not be made: ${found.error}`);
      }
      await this.transport.delay(options.pollMs ?? 1000, options.signal);
    }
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

  /**
   * What the server knows as a window: see tools.ts.
   * @internal
   */
  async lines(
    path: string,
    window: { from: number; count: number; limit: number },
    options: RequestOptions,
  ): Promise<{ data: Uint8Array; about: string | null }> {
    let about: string | null = null;
    const data = await this.transport.requestBytes(
      "GET",
      `/v1/sandboxes/${encodeId(this.sandboxId)}/files`,
      { kind: "none" },
      {
        query: { path },
        signal: options.signal,
        headers: {
          Accept: "application/octet-stream",
          [WINDOW]: `${window.from},${window.count},${window.limit}`,
        },
        seen: (headers) => {
          about = headers.get(WINDOW);
        },
      },
    );
    return { data, about };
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
    const result = await this.transport.requestJson(
      "PUT",
      `/v1/sandboxes/${encodeId(this.sandboxId)}/files`,
      { kind: "bytes", value: bytes },
      { query: writeQuery(path, options.mode), signal: options.signal },
    );
    return parseWriteResult(result);
  }

  /**
   * Write several files, in far fewer round trips than `write` one by one.
   *
   * Each ends up as `write` leaves it. They go side by side, in no order, and not
   * as one: a file that the server refuses doesn't stop the others. Then, and
   * when a connection breaks or `signal` aborts, a `WriteManyError` says what
   * became of each.
   */
  async writeMany(files: Iterable<FileWrite>, options: RequestOptions = {}): Promise<void> {
    const many = new ManyFiles(files, !this.transport.noArchives);
    const running = new Map<Promise<void>, Job>();
    const start = (job: Job): void => {
      const done = this.writeJob(many, job, options.signal).then((error) => {
        running.delete(done);
        many.ended(job, error);
      });
      running.set(done, job);
    };
    for (const jobs of [many.jobs(), many.jobsAgain()]) {
      while (!many.stopped) {
        const next = jobs.next();
        if (next.done === true) {
          break;
        }
        while (many.full(running.values(), next.value)) {
          await Promise.race(running.keys());
        }
        if (options.signal?.aborted === true) {
          many.stop(new AbortError("request aborted"));
        }
        if (!many.stopped) {
          start(next.value);
        }
      }
      await Promise.all(running.keys());
    }
    this.transport.noArchives ||= many.noArchives();
    many.check();
  }

  private async writeJob(many: ManyFiles, job: Job, signal: AbortSignal | undefined): Promise<SafepitError | undefined> {
    const path = `/v1/sandboxes/${encodeId(this.sandboxId)}/files${job.pack ? "/archive" : ""}`;
    try {
      const { query, body } = many.start(job);
      for (;;) {
        const progress = many.progress;
        try {
          const answer = await this.transport.requestJson("PUT", path, { kind: "bytes", value: body }, { query, signal });
          if (!job.pack) {
            parseWriteResult(answer);
          } else if (asRecord(answer, "file write")["files"] !== job.files.length) {
            throw new SafepitError("unexpected file write response");
          }
          return undefined;
        } catch (err) {
          const wait = err instanceof RateLimitError ? this.transport.retryDelayMs(err, 0) : undefined;
          if (wait === undefined || !many.goesOn(progress)) {
            throw err;
          }
          await this.transport.delay(wait, signal);
          if (many.stopped) {
            throw err;
          }
        }
      }
    } catch (err) {
      if (err instanceof SafepitError) {
        return err;
      }
      throw err;
    }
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

  /** Who paused it: `user`, `idle`, or empty (see SandboxData). */
  get pauseReason(): string {
    return this.data.pauseReason;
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

  get runEndsAt(): Date | null {
    return this.data.runEndsAt;
  }

  get cpuLimit(): CPULimit | null {
    return this.data.cpuLimit;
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

  get agentAccounts(): SandboxAccount[] {
    return this.data.agentAccounts;
  }

  /** The command that it was made to run, as of when this was read; null without one. */
  get run(): SandboxRun | null {
    return this.data.run;
  }

  /** Its place while its state is `queued`, as of when this was read; or else null. */
  get queue(): SandboxQueue | null {
    return this.data.queue;
  }

  get metadata(): Record<string, string> {
    return this.data.metadata;
  }

  get size(): SandboxSize | null {
    return this.data.size;
  }

  /** How long it ran and its traffic, as of when it was read; null when its node is too old to count. */
  get usage(): SandboxUsage | null {
    return this.data.usage;
  }

  /** The API key that made it; empty for a client with a restricted key. */
  get keyId(): string {
    return this.data.keyId;
  }

  /** The sandbox that it is a fork of; empty for a client with a restricted key. */
  get parentId(): string {
    return this.data.parentId;
  }

  /** Id of the snapshot that it started from; empty for a client with a restricted key. */
  get fromSnapshot(): string {
    return this.data.fromSnapshot;
  }

  /** What it is called, for people; empty when it has no name. */
  get name(): string {
    return this.data.name;
  }

  /** While it is larger for a while, see {@link resize}. */
  get sizeRevert(): SizeRevert | null {
    return this.data.sizeRevert;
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

  /**
   * The tools for an agent to work in this sandbox: exec, read_file,
   * write_file, edit_file and list_files, in the shapes that the APIs of
   * Anthropic and OpenAI take.
   */
  tools(): SandboxTools {
    return new SandboxTools(this);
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
    if (options.check === true && options.background !== true && !result.running && result.exitCode !== 0) {
      throw new ExecError(result.exitCode, undefined, result.oomKilled);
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
                throw new ExecError(event.exitCode, undefined, event.oomKilled);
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
              throw new ExecError(event.exitCode, undefined, event.oomKilled);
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

  /**
   * Pauses it until `resume`: any other call then fails with a ConflictError
   * whose code is `sandbox_paused`. One that was paused for being idle wakes on
   * the next call instead.
   */
  async pause(options: MutationOptions = {}): Promise<Sandbox> {
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/pause`,
      { kind: "none" },
      mutation(options),
    );
    this.replaceData(data);
    return this;
  }

  async resume(options: MutationOptions = {}): Promise<Sandbox> {
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/resume`,
      { kind: "none" },
      mutation(options),
    );
    this.replaceData(data);
    return this;
  }

  /**
   * Makes a lease, or renews the one with this id: until it ends (30 to 3600
   * seconds) the sandbox is not paused for being idle. For an agent that waits
   * for its model, or for a person. It wakes a sandbox that was paused for being
   * idle.
   */
  async putLease(id: string, ttlSec = 300, options: RequestOptions = {}): Promise<Lease> {
    const data = await this.transport.requestJson(
      "PUT",
      `/v1/sandboxes/${encodeId(this.id)}/leases/${encodeId(id, "lease")}`,
      { kind: "json", value: { ttl_sec: ttlSec } },
      { signal: options.signal },
    );
    return parseLease(data);
  }

  /** Ends a lease, if it is still there. */
  async deleteLease(id: string, options: RequestOptions = {}): Promise<void> {
    await this.transport.requestVoid(
      "DELETE",
      `/v1/sandboxes/${encodeId(this.id)}/leases/${encodeId(id, "lease")}`,
      { kind: "none" },
      { signal: options.signal },
    );
  }

  /**
   * What ran through exec, the newest first: the last 100 commands. It doesn't
   * wake a paused sandbox.
   */
  async history(options: RequestOptions = {}): Promise<ExecRecord[]> {
    const data = await this.transport.requestJson(
      "GET",
      `/v1/sandboxes/${encodeId(this.id)}/history`,
      { kind: "none" },
      { signal: options.signal },
    );
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected exec history response");
    }
    return data.map(parseExecRecord);
  }

  /**
   * One command of the history, with the end of what it printed (so far, if it
   * runs). It doesn't wake a paused sandbox.
   */
  async execOutput(execId: string, options: RequestOptions = {}): Promise<ExecOutput> {
    const data = await this.transport.requestJson(
      "GET",
      `/v1/sandboxes/${encodeId(this.id)}/history/${encodeId(execId, "exec")}/output`,
      { kind: "none" },
      { signal: options.signal },
    );
    return parseExecOutput(data);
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
      mutation(options),
    );
    return new Sandbox(this.transport, parseSandboxData(data));
  }

  /**
   * Replaces the agent accounts of the sandbox, each as in `agentAuth` of
   * `create`; an empty list takes them all away. Files and hosts change at once,
   * variables reach programs that start later.
   */
  async setAgentAuth(agentAuth: readonly string[], options: RequestOptions = {}): Promise<Sandbox> {
    this.replaceData(
      await this.transport.requestJson(
        "PUT",
        `/v1/sandboxes/${encodeId(this.id)}/agent-auth`,
        { kind: "json", value: { agent_auth: agentAuth } },
        { signal: options.signal },
      ),
    );
    return this;
  }

  /** Changes the name of the sandbox, when it is deleted and after how long it is paused. It doesn't wake it. */
  async update(options: UpdateSandboxOptions): Promise<Sandbox> {
    const body: Record<string, unknown> = {};
    if (options.name !== undefined) body["name"] = options.name;
    if (options.timeoutSec !== undefined) body["timeout_sec"] = options.timeoutSec;
    if (options.idlePauseSec !== undefined) body["idle_pause_sec"] = options.idlePauseSec;
    this.replaceData(
      await this.transport.requestJson(
        "PATCH",
        `/v1/sandboxes/${encodeId(this.id)}`,
        { kind: "json", value: body },
        { signal: options.signal },
      ),
    );
    return this;
  }

  /**
   * Changes the size of the sandbox and keeps its files. More disk is there at
   * once. CPUs, memory and a smaller disk wait in `nextSize` for a restart;
   * `restart: true` does it now, which ends the programs, and waits for its end.
   * A server may also change CPUs and memory at once; there `revertAfterSec`
   * makes the sandbox larger only for a while, such as for a build.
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

  /**
   * Makes several copies, up to 10, of one moment of the sandbox: all of them,
   * or none.
   */
  async forkMany(count: number, options: ForkManyOptions = {}): Promise<Sandbox[]> {
    if (!Number.isInteger(count) || count < 1) {
      throw new SafepitError("count must be a whole number, at least 1");
    }
    const body: Record<string, unknown> = { count };
    if (options.metadata !== undefined) body["metadata"] = options.metadata;
    if (options.elsewhere !== undefined) body["elsewhere"] = options.elsewhere;
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/fork`,
      { kind: "json", value: body },
      { signal: options.signal },
    );
    const forks = (Array.isArray(data) ? data : [data]).map((item) => new Sandbox(this.transport, parseSandboxData(item)));
    if (forks.length !== count) {
      // A server from before counts makes a single fork.
      const ids = forks.map((fork) => fork.id).join(", ");
      throw new SafepitError(`the server made ${forks.length} forks, not ${count} (is it older than this SDK?): ${ids}`);
    }
    return forks;
  }

  /**
   * Keeps the sandbox under a name: its files and, without `rootOnly`, its
   * memory with the running programs. The sandbox goes on.
   */
  async saveSnapshot(name: string, options: SaveSnapshotOptions = {}): Promise<Snapshot> {
    const body: Record<string, unknown> = { name };
    if (options.rootOnly !== undefined) body["root_only"] = options.rootOnly;
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/snapshots`,
      { kind: "json", value: body },
      { signal: options.signal },
    );
    return parseSnapshot(data);
  }

  /**
   * Puts a snapshot, by name or id, in the place of what the sandbox has now,
   * which is lost. Its id, settings and preview URLs stay.
   */
  async restore(snapshot: string, options: RequestOptions = {}): Promise<Sandbox> {
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/restore`,
      { kind: "json", value: { snapshot } },
      { signal: options.signal },
    );
    this.replaceData(data);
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
   * The hosts that the allowlist refused lately, the latest first: the last 50,
   * until the node of the sandbox restarts. One that no approval would open,
   * such as a private address, is not among them.
   */
  async blockedHosts(options: BlockedHostsOptions = {}): Promise<BlockedHost[]> {
    const within = options.withinMs;
    return parseBlockedHosts(
      await this.transport.requestJson(
        "GET",
        `/v1/sandboxes/${encodeId(this.id)}/egress/blocked`,
        { kind: "none" },
        { query: { within_ms: within === undefined ? undefined : String(within) }, signal: options.signal },
      ),
    );
  }

  /**
   * Asks for access to more hosts, at most 10 at once. It changes nothing until
   * a human approves it: see `client.accessRequests`. Hosts that are allowed
   * already are left out, and asking again for the same ones returns the request
   * that is pending. A ConflictError has the code `already_allowed` when there is
   * nothing left to ask for, and `too_many_access_requests` when 5 are pending.
   */
  async requestAccess(
    hosts: readonly string[],
    reason?: string,
    options: RequestOptions = {},
  ): Promise<AccessRequest> {
    const data = await this.transport.requestJson(
      "POST",
      `/v1/sandboxes/${encodeId(this.id)}/access-requests`,
      { kind: "json", value: { hosts, reason } },
      { signal: options.signal },
    );
    return parseAccessRequest(data);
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

  async kill(options: MutationOptions = {}): Promise<void> {
    await this.transport.requestVoid(
      "DELETE",
      `/v1/sandboxes/${encodeId(this.id)}`,
      { kind: "none" },
      mutation(options),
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
