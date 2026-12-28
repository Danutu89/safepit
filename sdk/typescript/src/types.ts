// Public models and option types of the Safepit TypeScript SDK.

export interface Credential {
  domain: string;
  header: string;
  value: string;
  /** Lets the header travel in clear text: without it, plain http:// requests to the domain are refused. */
  allowHttp?: boolean;
  secret?: never;
}

/**
 * A credential the server keeps under a name (`sp secret set`), with its
 * domains, headers and value. It doesn't allow its domains.
 */
export interface SecretCredential {
  secret: string;
  /** As in `Credential`; the server refuses it from an API key with a policy. */
  allowHttp?: boolean;
  domain?: never;
  header?: never;
  value?: never;
}

export type CredentialInput = Credential | SecretCredential;

export interface EgressPolicy {
  allowDomains?: string[];
  credentials?: CredentialInput[];
  /**
   * Refuses private, loopback and link-local addresses. On by default: only an
   * explicit `false` lets the sandbox reach private ones. `setEgress` replaces
   * the whole policy, so leaving it out there turns the protection back on.
   */
  blockPrivate?: boolean;
  upgradeHttps?: string[];
  interceptTls?: boolean;
}

/** What to change in a policy: a field left out stays as it is, a list replaces the one there is. */
export interface EgressPatch {
  allowDomains?: string[];
  credentials?: CredentialInput[];
  blockPrivate?: boolean;
  upgradeHttps?: string[];
  interceptTls?: boolean;
}

/** A credential of a sandbox's policy. The server never gives its value back. */
export interface CredentialInfo {
  domain: string;
  header: string;
  allowHttp: boolean;
}

/** A secret the server keeps, without its value: `{ secret: name }` uses it. */
export interface SecretInfo {
  name: string;
  /** Where its value goes. */
  bindings: CredentialInfo[];
  /** The variables that hold a placeholder in a sandbox that has it. */
  env: string[];
}

/** The egress policy a sandbox has. */
export interface EgressInfo {
  allowDomains: string[];
  credentials: CredentialInfo[];
  /** null: as the node does by default. */
  blockPrivate: boolean | null;
  upgradeHttps: string[];
  interceptTls: boolean;
}

/** A token that opens `/mcp/{sandboxId}` and nothing else. */
export interface McpToken {
  /** What `sp key revoke` takes. */
  id: string;
  /** The server keeps only its hash: it can't be read again. */
  token: string;
  sandboxId: string;
}

export interface ClientOptions {
  /** Base URL of the gateway. Defaults to SAFEPIT_URL or http://localhost:8080. */
  url?: string;
  /** API key. Defaults to SAFEPIT_API_KEY. */
  apiKey?: string;
  /**
   * HTTP timeout per attempt in milliseconds; 0 disables it. Default 60000,
   * except for exec, which by default waits as long as the command may run.
   * A value set here covers exec too.
   */
  timeoutMs?: number;
  /** Extra attempts for retryable 429s and GET connection errors. Default 2. */
  maxRetries?: number;
  /** Upper bound for a Retry-After sleep in milliseconds. Default 30000. */
  maxRetryDelayMs?: number;
  /** Custom fetch implementation (mainly for tests). */
  fetch?: typeof fetch;
}

export interface RequestOptions {
  signal?: AbortSignal;
}

export interface CreateSandboxOptions extends RequestOptions {
  template?: string;
  /**
   * Starts from this snapshot, a name or an id, in the place of a template. Not
   * together with `template` or `agentAuth`.
   */
  snapshot?: string;
  env?: Record<string, string>;
  timeoutSec?: number;
  vcpus?: number;
  memoryMiB?: number;
  diskMiB?: number;
  metadata?: Record<string, string>;
  previewAuth?: "public" | "token";
  /**
   * Coding agents that start signed in with your saved login (`sp agent
   * login`): `claude`, `codex`, `opencode`, `agy`. They are in the
   * `coding-agent` template.
   */
  agentAuth?: readonly string[];
  egress?: EgressPolicy;
}

export interface ForkOptions extends RequestOptions {
  /** By default that of the source. `fork_of`, the id of the source, is always added. */
  metadata?: Record<string, string>;
}

export interface ForkManyOptions extends ForkOptions {
  /**
   * `"allow"` lets the copies that don't fit on the node of the source go to
   * others, which need the same shared snapshot store.
   */
  elsewhere?: "allow";
}

export interface ListSandboxesOptions extends RequestOptions {
  /** Only those that have all of this in their metadata, such as `{ fork_of: id }`. */
  metadata?: Record<string, string>;
}

export interface SaveSnapshotOptions extends RequestOptions {
  /**
   * Only the files, without the memory and the running programs: smaller, and
   * the sandboxes made of it may have another size.
   */
  rootOnly?: boolean;
}

export interface ImportSnapshotOptions extends RequestOptions {
  name: string;
  /** The template whose guest agent goes in it; by default the server's default one. */
  template?: string;
}

/** A sandbox or an image, kept under a name. */
export interface Snapshot {
  id: string;
  name: string;
  /** `creating`, `ready`, or `error`, with the reason in `error`. */
  state: string;
  error: string;
  rootOnly: boolean;
  template: string;
  runtime: string;
  nodeId: string;
  /** Every node with the same snapshot store can use it, not only `nodeId`. */
  shared: boolean;
  /** The sandbox it was made of; empty for an image. */
  sandboxId: string;
  /** The image it was made of; empty for a sandbox. */
  image: string;
  vcpus: number;
  memoryMiB: number;
  diskMiB: number;
  sizeBytes: number;
  createdAt: Date;
  updatedAt: Date;
}

export type ExecInput = string | readonly string[];

export interface ExecOptions extends RequestOptions {
  cwd?: string;
  /** User of the sandbox to run as (default root). */
  user?: string;
  env?: Record<string, string>;
  stdin?: string;
  /** Command timeout in milliseconds (server default 10 minutes). */
  timeoutMs?: number;
  background?: boolean;
  /** Throw ExecError when the exit code is non-zero. Default false. */
  check?: boolean;
}

export interface ExecStreamOptions extends RequestOptions {
  cwd?: string;
  /** User of the sandbox to run as (default root). */
  user?: string;
  env?: Record<string, string>;
  stdin?: string;
  timeoutMs?: number;
  check?: boolean;
}

export interface FileWriteOptions extends RequestOptions {
  /** Octal permission bits, e.g. 0o755 or "0755". */
  mode?: number | string;
}

export interface FileListOptions extends RequestOptions {
  signal?: AbortSignal;
}

export interface ExecResult {
  exitCode: number;
  stdout: string;
  stderr: string;
  durationMs: number;
  timedOut: boolean;
  /** The output went over the server's limit (8 MiB per stream) and was cut. */
  truncated: boolean;
  pid: number | null;
  error: string | null;
}

export type ExecEvent =
  | { type: "stdout"; data: string }
  | { type: "stderr"; data: string }
  | { type: "error"; data: string }
  | { type: "exit"; exitCode: number };

export interface WriteResult {
  path: string;
  size: number;
}

export interface FileEntry {
  name: string;
  path: string;
  size: number;
  mode: string;
  isDir: boolean;
  modTime: Date;
}

export interface ProcessInfo {
  pid: number;
  cmd: string[];
  startedAt: Date;
  running: boolean;
  exitCode: number;
}

export interface GuestStatus {
  inFlight: number;
  background: number;
  uptimeMs: number;
  lastActivity: Date;
  version: string;
}

export interface SandboxData {
  id: string;
  template: string;
  nodeId: string;
  runtime: string;
  /**
   * `creating`, `running`, `paused`, `hibernated`, `lost` (its node restarted
   * without it, or it ended by itself; every use answers 410), `error` or
   * `destroyed`. A newer server may send others.
   */
  state: string;
  /** Why it is `lost`; empty when the server doesn't know. */
  stateReason: string;
  createdAt: Date;
  updatedAt: Date;
  expiresAt: Date | null;
  previewAuth: string;
  /** The coding agents it was started signed in to. */
  agentAuth: string[];
  metadata: Record<string, string>;
  /** Paused after this many seconds without a call; 0 = as its node does. */
  idlePauseSec: number;
  /** Deleted for good after this many seconds without a call; 0 = never. */
  idleDeleteSec: number;
}
