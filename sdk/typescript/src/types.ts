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
  /** In the policy of a sandbox: the named secret that it is from, if the API key may use that. */
  secret?: string;
  /** In the policy of a sandbox: the secret was deleted, so requests to the domain are refused. */
  gone?: boolean;
}

/** A secret the server keeps, without its value: `{ secret: name }` uses it. */
export interface SecretInfo {
  name: string;
  /** Where its value goes. */
  bindings: CredentialInfo[];
  /** The variables that hold a placeholder in a sandbox that has it. */
  env: string[];
}

/** An account for a coding agent that whoever runs the server set up. */
export interface AgentAccount {
  agent: string;
  name: string;
  /** `agentAuth` can name only the agent. */
  default: boolean;
  /** null: nobody said. */
  expiresAt: Date | null;
}

/** An agent account that a sandbox uses. */
export interface SandboxAccount {
  agent: string;
  account: string;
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

/** What a sandbox can be made from. */
export interface TemplateInfo {
  id: string;
  description: string;
  /** The size of a sandbox that asks for none. */
  vcpus: number;
  memoryMiB: number;
  diskMiB: number;
  /** A sandbox made without a template starts from this one. */
  default: boolean;
  /** Whether a node of the server has its files: no sandbox can be made from it when it is false. null: not known. */
  installed: boolean | null;
}

/** An API key and what it may do. */
export interface KeyInfo {
  ownerId: string;
  keyId: string;
  keyName: string;
  /** null: a key without limits of its own. */
  limits: KeyLimits | null;
  /** How many live sandboxes the key sees. */
  sandboxes: number;
  /** Of the server. */
  version: string;
  /** What holds for all the keys of the owner; null from an older server. */
  owner: OwnerInfo | null;
}

/** What holds for all the keys of an owner. */
export interface OwnerInfo {
  limits: OwnerLimits;
  /** What a sandbox starts from when a create names neither; both empty: the default template of the server. */
  defaultTemplate: string;
  defaultSnapshot: string;
  /** What counts towards the limits; null for a restricted key. */
  inUse: { sandboxes: number; snapshotBytes: number; asleepBytes: number } | null;
  /** Not null: nothing but `me()` works until whoever runs the server ends it. */
  suspended: { reason: string; since: Date } | null;
}

/** null: that of the server. -1: no limit. */
export interface OwnerLimits {
  maxSandboxes: number | null;
  maxVcpusPerSandbox: number | null;
  maxMemoryMiBPerSandbox: number | null;
  maxDiskMiBPerSandbox: number | null;
  /** Snapshots and hibernated sandboxes together, as stored. */
  maxStorageMiB: number | null;
}

/** The limits of an API key. A number that is 0 limits nothing. */
export interface KeyLimits {
  /** The most a sandbox may ask for, and what it gets when it asks for nothing. null: as the server does by default. */
  egress: EgressInfo | null;
  /** Names of the secrets that its sandboxes may use. */
  secrets: string[];
  /** Agent accounts that its sandboxes may use, as `agent=name`. */
  agentAccounts: string[];
  maxConcurrent: number;
  idlePauseSec: number;
  idleDeleteSec: number;
  maxTtlSec: number;
}

/** A host that the egress policy of a sandbox refused. */
export interface BlockedHost {
  host: string;
  port: number | null;
  count: number;
  lastAt: Date;
}

export interface BlockedHostsOptions extends RequestOptions {
  /** Only those refused in the last so many milliseconds, by the clock of the server. */
  withinMs?: number;
}

/** What a sandbox asked for with `requestAccess`. */
export interface AccessRequest {
  id: string;
  sandboxId: string;
  hosts: string[];
  /** The words of the agent: don't trust them. */
  reason: string;
  /** `pending`, `approved` or `denied`. */
  state: string;
  createdAt: Date;
  decidedAt: Date | null;
}

export interface ListAccessRequestsOptions extends RequestOptions {
  state?: "pending" | "approved" | "denied";
  /** Id of a sandbox. */
  sandbox?: string;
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
  /** Base URL of the gateway. Defaults to SAFEPIT_URL, or to Safepit Cloud at https://api.safepit.dev. Set it for a server of your own. */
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

export interface CreateSandboxOptions extends MutationOptions {
  template?: string;
  /**
   * Starts from this snapshot, a name or an id, in the place of a template. Not
   * together with `template`, or with a login of `sp agent login`.
   */
  snapshot?: string;
  env?: Record<string, string>;
  timeoutSec?: number;
  /** Pause it after so many seconds without a call; 0: the time of the server, -1: never. */
  idlePauseSec?: number;
  /**
   * With as many sandboxes as allowed: wait up to so many seconds, 60 to 86400,
   * for a free place, instead of failing. The sandbox is then `queued` and starts
   * by itself: `get` of the client tells when, and until then nothing works on it
   * but `kill()`. Not together with `run.stdin`.
   */
  queueSec?: number;
  /**
   * For an owner with nodes of its own: `own` runs it on one of them, `shared` on
   * one of the server. Left out, it is `own` when one of them is ready.
   */
  placement?: "own" | "shared";
  /** For people: 1 to 100 characters on one line. It need not be unique. */
  name?: string;
  vcpus?: number;
  memoryMiB?: number;
  diskMiB?: number;
  metadata?: Record<string, string>;
  previewAuth?: "public" | "token";
  /**
   * Coding agents that start signed in: `claude=work` with that account of
   * `agentAccounts()`, `claude` with the default one, or else with your saved
   * login (`sp agent login`). They are in the `coding-agent` template.
   */
  agentAuth?: readonly string[];
  egress?: EgressPolicy;
  /**
   * Starts this command with the sandbox, as one operation: if it can't be
   * started, there is no sandbox and the error has the code `run_failed`.
   */
  run?: RunCommand;
}

/** The command that a sandbox is made for. */
export interface RunCommand {
  /** A string runs with `/bin/sh -c`. It is in the history: put no secret here. */
  cmd: ExecInput;
  cwd?: string;
  user?: string;
  /** For this command only. Not shown or stored. */
  env?: Record<string, string>;
  /** May be a secret: the server shows it nowhere and doesn't store it. */
  stdin?: string;
  /** Default: only the end of the sandbox ends it. */
  timeoutMs?: number;
  /**
   * Deletes the sandbox so many seconds after the command ended, 0 at once;
   * meanwhile it is paused. Left out: it stays.
   */
  deleteAfterSec?: number;
}

/** The place of a sandbox that waits to be started, see `queueSec`. */
export interface SandboxQueue {
  /** 1 for the next one. */
  position: number;
  /** When it is deleted if it hasn't started. */
  expiresAt: Date;
}

/** How the command that a sandbox was made for goes, or went. */
export interface SandboxRun {
  /** `running`, `exited`, or `interrupted`: nobody knows how far it came, see `error`. */
  state: string;
  /** Of a background process: `GET /v1/sandboxes/{id}/procs/{pid}/log` has its output. */
  pid: number;
  startedAt: Date;
  exitedAt: Date | null;
  /** null unless it `exited`. */
  exitCode: number | null;
  /** The kernel ended it because the sandbox had no memory left. */
  oomKilled: boolean;
  timedOut: boolean;
  error: string;
  /** `max_run` when it was `interrupted` because the sandbox ran for as long as its owner may have it run. */
  reason: string;
  /** null: the sandbox stays. */
  deleteAfterSec: number | null;
}

/** Why a sandbox has fewer vCPUs than its size says, and how many. */
export interface CPULimit {
  /** Can be a fraction, such as 1.5. */
  vcpus: number;
  /**
   * `busy_server` (its node had no CPU to spare) or `constant_use` (a sandbox of
   * the owner used all it had for an hour).
   */
  reason: string;
  since: Date;
  /** At the latest. */
  until: Date;
}

/** For `update`. What is left out stays. */
export interface UpdateSandboxOptions extends RequestOptions {
  /** `""` removes the name. */
  name?: string;
  /** Delete it so many seconds from now; 0: never. */
  timeoutSec?: number;
  /** Pause it after so many seconds without a call; 0: the time of the server, -1: never. */
  idlePauseSec?: number;
}

/** What a sandbox has, or gets at its next restart. */
export interface SandboxSize {
  vcpus: number;
  memoryMiB: number;
  diskMiB: number;
}

/** A rebuild of a sandbox, or its restart in another size, as `resize` with `restart` does it. */
export interface RebuildInfo {
  /** `resize` for a restart that keeps every file; empty for a rebuild from the template. */
  kind: string;
  /** `running`, `done` or `failed`; after `failed` the sandbox is as it was before. */
  state: string;
  /** What it does now, or where it failed. */
  step: string;
  /** Why it failed. */
  error: string;
}

/** The vCPUs and memory that a sandbox gets back: it is larger only for a while. */
export interface SizeRevert {
  vcpus: number;
  memoryMiB: number;
  /** Not before this. */
  at: Date;
  /** After `at`, what still needs the larger size: `cpu`, `memory` or `command`. Else empty. */
  waitsFor: string;
}

/** What to change in the size of a sandbox: a field left out stays as it is. */
export interface ResizeOptions extends RequestOptions {
  vcpus?: number;
  memoryMiB?: number;
  /** More is there at once; less waits for a restart, as do `vcpus` and `memoryMiB`. */
  diskMiB?: number;
  /**
   * The vCPUs and the memory are for a while, such as for a build: after so many
   * seconds, 60 to 86400, the sandbox gets its own back, once it needs no more
   * (`sizeRevert`). Only on a server that changes them without a restart.
   */
  revertAfterSec?: number;
  /** Ends the programs and starts the sandbox in its new size, with all of its files. */
  restart?: boolean;
  /** With `restart`: false returns once it has begun; `rebuild` then tells how far it is. Default true. */
  wait?: boolean;
}

export interface ForkOptions extends MutationOptions {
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
  /** This and the next two: the size of the sandboxes made of it that ask for none. */
  vcpus?: number;
  memoryMiB?: number;
  /** The files of the image have to fit in it. */
  diskMiB?: number;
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
  /**
   * How long to wait for the end of the command. One that still runs then goes
   * on in the background, and the result has `running` and its `pid`. A server
   * that doesn't know it waits for the end.
   */
  waitMs?: number;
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

/** A file for `files.writeMany`. */
export interface FileWrite {
  path: string;
  data: Uint8Array | string;
  /**
   * Octal permission bits, e.g. 0o755 or "0755". Without them an existing file
   * keeps its own, and a new one gets 0644.
   */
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
  /** The sandbox ran out of memory and its kernel killed the command. */
  oomKilled: boolean;
  /** How many processes the sandbox killed for memory while the command ran: itself, a child of it, or another. */
  oomKills: number;
  /** The command outlived `waitMs` and goes on as process `pid`: it has no exit code yet, whatever `exitCode` is. */
  running: boolean;
  pid: number | null;
  error: string | null;
}

export type ExecEvent =
  | { type: "stdout"; data: string }
  | { type: "stderr"; data: string }
  | { type: "error"; data: string }
  /** `oomKilled` is there only when true, and `oomKills` when it isn't 0. */
  | { type: "exit"; exitCode: number; oomKilled?: true; oomKills?: number };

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
  oomKilled: boolean;
  /** As in {@link ExecResult}; so far, while it runs. */
  oomKills: number;
  /** It was killed after the `timeoutMs` of its exec. */
  timedOut: boolean;
}

export interface GuestStatus {
  inFlight: number;
  background: number;
  uptimeMs: number;
  lastActivity: Date;
  version: string;
}

export interface DesktopStatus {
  /** The sandbox has a desktop to start. */
  installed: boolean;
  /** There is a screen: screenshots and actions work. */
  running: boolean;
  /** The web page of the desktop answers: links work. */
  viewer: boolean;
  /** The X display, such as `:1`; empty when it isn't running. */
  display: string;
  width: number;
  height: number;
}

/** A pixel of the screen, from its top left corner. */
export interface Point {
  x: number;
  y: number;
}

export type MouseButton = "left" | "right" | "middle";

export interface DesktopClickOptions extends RequestOptions {
  /** `left` by default. */
  button?: MouseButton;
  double?: boolean;
}

export interface DesktopDragOptions extends RequestOptions {
  /** `left` by default. */
  button?: MouseButton;
}

export interface DesktopScrollOptions extends RequestOptions {
  /** Steps of the wheel, 1 to 100; 3 by default. */
  amount?: number;
  /** Where to move the mouse first; by default it scrolls where it is. */
  at?: Point;
}

export interface DesktopStreamOptions extends RequestOptions {
  /** Who has the link sees the desktop and can't use it; true by default. */
  viewOnly?: boolean;
  /** How long the link works, 60 to 86400 seconds; an hour by default. */
  ttlSec?: number;
}

/** A link to the desktop. Who has it needs nothing else. */
export interface DesktopStream {
  url: string;
  expiresAt: Date;
  viewOnly: boolean;
}

/** What a sandbox used since it was made. */
export interface SandboxUsage {
  /** How long it ran; paused and hibernated don't count. */
  activeMs: number;
  egressBytesIn: number;
  egressBytesOut: number;
  /** When its node last counted. */
  asOf: Date;
}

export interface SandboxData {
  id: string;
  template: string;
  nodeId: string;
  runtime: string;
  /**
   * `queued` (see `queueSec`), `creating`, `running`, `paused`, `hibernated`, `lost` (its node restarted
   * without it, or it ended by itself; every use answers 410), `error` or
   * `destroyed`. A newer server may send others.
   */
  state: string;
  /** Why it is `lost`; empty when the server doesn't know. */
  stateReason: string;
  /**
   * Who paused it: `user` (it stays paused until `resume`), `idle` (the next
   * call wakes it), `exited` (its `run` has ended; a call wakes it too),
   * `max_run` (it ran for as long as its owner may have it run; a call wakes
   * it), `suspended` (whoever runs the server suspended its owner),
   * or empty when it runs or in the answers that don't say, such as those of
   * `list`.
   */
  pauseReason: string;
  createdAt: Date;
  updatedAt: Date;
  expiresAt: Date | null;
  previewAuth: string;
  /** The coding agents it was started signed in to with a saved login. */
  agentAuth: string[];
  /** The agent accounts that it uses. */
  agentAccounts: SandboxAccount[];
  /** The command that it was made to run, or null. */
  run: SandboxRun | null;
  /** Its place while its state is `queued`, or else null. */
  queue: SandboxQueue | null;
  metadata: Record<string, string>;
  /** Paused after this many seconds without a call; 0 = as its node does, -1 = never. */
  idlePauseSec: number;
  /**
   * When it is paused unless it is called before that, for an owner with a longest
   * run. null while it sleeps, and in the answers of `list`.
   */
  runEndsAt: Date | null;
  /** null while it has all of its vCPUs, and in the answers of `list`. */
  cpuLimit: CPULimit | null;
  /** Deleted for good after this many seconds without a call; 0 = never. */
  idleDeleteSec: number;
  /** null when the server doesn't know it, as in a list for older sandboxes. */
  size: SandboxSize | null;
  /** The size that it gets at its next restart; null when that changes nothing. */
  nextSize: SandboxSize | null;
  /** While it is larger for a while (`revertAfterSec`). null in the answers of `list`. */
  sizeRevert: SizeRevert | null;
  /** The last rebuild or restart in another size, while its node remembers it. */
  rebuild: RebuildInfo | null;
  /** How long it ran and its traffic. null in a list, and when its node is too old to count. */
  usage: SandboxUsage | null;
  /** The API key that made it. This and the next two are empty for a client with a restricted key. */
  keyId: string;
  /** The sandbox that it is a fork of. */
  parentId: string;
  /** Id of the snapshot that it started from. */
  fromSnapshot: string;
  /** What it is called, for people; empty when it has no name. */
  name: string;
}

/** For the calls that change a sandbox. */
export interface MutationOptions extends RequestOptions {
  /**
   * Names the request (1 to 255 visible ASCII characters), so that sending it
   * again changes nothing: for 24 hours the server answers with what it answered
   * the first time. With a key the client also tries again by itself after a
   * connection error. A server too old for keys ignores them, and may then do
   * the same thing twice.
   */
  idempotencyKey?: string;
}

/** Keeps a sandbox from being paused for being idle, until it ends. */
export interface Lease {
  id: string;
  sandboxId: string;
  ttlSec: number;
  expiresAt: Date;
}

/** One command that ran in a sandbox through exec. */
export interface ExecRecord {
  id: string;
  /** What ran: `cmd` or `shell`, as it was asked for; the other is empty. */
  cmd: string[];
  shell: string;
  cwd: string;
  user: string;
  background: boolean;
  /** The command was too long to keep whole. */
  cmdTruncated: boolean;
  /**
   * `running`, `exited`, `background` (it goes on by itself, see
   * `listProcesses`) or `interrupted` (its caller or the sandbox went away: it
   * may have run, in part or in full).
   */
  state: string;
  /** null unless it exited. */
  exitCode: number | null;
  oomKilled: boolean;
  /** As in {@link ExecResult}. */
  oomKills: number;
  timedOut: boolean;
  error: string | null;
  pid: number | null;
  startedAt: Date;
  durationMs: number;
  /** Some of the output, or all of it, isn't kept. */
  truncated: boolean;
  /** Who ran it; null when it ran before the server kept that, or its node is too old. */
  by: ExecBy | null;
}

/** Who ran a command. */
export interface ExecBy {
  /** The API key; empty for a request of the service that runs the server for others. */
  keyId: string;
  /** The program, by its own words: nobody checks them. */
  client: ClientInfo | null;
  /** The person behind it, as that service calls them. */
  actor: string;
}

/** A program that uses the API. */
export interface ClientInfo {
  /** `mcp`, `cli`, `sdk` or `other`. */
  kind: string;
  name: string;
  version: string;
}

/** A command with the end of what it printed, at most 32 KiB of each stream. */
export interface ExecOutput extends ExecRecord {
  stdout: string;
  stderr: string;
}

export interface CreateWebhookOptions extends RequestOptions {
  /** Which events it gets, such as `sandbox.paused`; none means all. */
  events?: readonly string[];
  description?: string;
  disabled?: boolean;
}

export interface UpdateWebhookOptions extends CreateWebhookOptions {
  url?: string;
}

export interface ListDeliveriesOptions extends RequestOptions {
  limit?: number;
}

export interface VerifyWebhookOptions {
  /** How far from now the timestamp may be. Default 300. */
  toleranceSec?: number;
}

export interface Webhook {
  id: string;
  url: string;
  /** Empty: all. */
  events: string[];
  description: string;
  disabled: boolean;
  /** Until when the secret from before the last rotation signs as well. */
  previousSecretExpiresAt: Date | null;
  createdAt: Date;
  updatedAt: Date;
}

export interface WebhookWithSecret extends Webhook {
  /** Checks what the webhook sends (`verifyWebhook`). It can't be read again. */
  secret: string;
}

export interface WebhookDelivery {
  id: string;
  /** `id` of the event, and the `webhook-id` header. */
  eventId: string;
  type: string;
  sandboxId: string;
  /** `pending`, `delivered` or `failed`. */
  state: string;
  attempts: number;
  /** HTTP status of the last attempt, if there was an answer. */
  status: number | null;
  error: string | null;
  nextAttemptAt: Date | null;
  createdAt: Date;
  doneAt: Date | null;
  /** The body, as it is sent. */
  payload: unknown;
}

export interface WebhookEvent {
  id: string;
  /** Such as `sandbox.paused`. A newer server may send others. */
  type: string;
  timestamp: Date;
  /** What doesn't apply is empty. */
  data: {
    sandboxId: string;
    template: string;
    /** The sandbox it was forked from. */
    parentId: string;
    /** After the event. */
    state: string;
    /** Why, such as `idle` or `user` for a pause. */
    reason: string;
    metadata: Record<string, string>;
    /** Of a `webhook.test`. */
    webhookId: string;
    /** Of the events `snapshot.*`, else null. */
    snapshot: Snapshot | null;
    /** Of `sandbox.exited`: how the command ended, else null. */
    run: SandboxRun | null;
    /** Of `sandbox.cpu_limited`: what holds. Of `sandbox.cpu_restored`: what has ended. Else null. */
    cpuLimit: CPULimit | null;
    /** Of `sandbox.resized`: what it has now, else null. */
    size: SandboxSize | null;
  };
}
