// Typed errors for the Safepit SDK. Messages include the HTTP status and the
// server's error text, never the API key.

export class SafepitError extends Error {
  constructor(message: string) {
    super(message);
    this.name = new.target.name;
  }
}

/** The limit that a request met: one of the owner, of its key or of the server. */
export interface ErrorLimit {
  /** Such as `max_sandboxes` or `max_vcpus_per_sandbox`. */
  name: string;
  max: number;
  /** What was asked for; undefined when it is only how many there may be. */
  asked: number | undefined;
  /** What is in use; undefined for the size of one sandbox. */
  used: number | undefined;
}

export interface ApiErrorDetails {
  code?: string | undefined;
  retryable?: boolean | undefined;
  retryAfter?: number | undefined;
  limit?: ErrorLimit | undefined;
  url?: string | undefined;
}

export class ApiError extends SafepitError {
  readonly status: number;
  /** What went wrong, such as `sandbox_paused`; empty from an older server. */
  readonly code: string;
  /** The same request may work later, and sending it again can't do anything twice. */
  readonly retryable: boolean;
  /** Seconds to wait before retrying, if the server said so. */
  readonly retryAfter: number | undefined;
  /** With `quota_exceeded` and `limit_exceeded`: which limit, and how far; undefined from an older server. */
  readonly limit: ErrorLimit | undefined;
  /** Where to do something about it, if whoever runs the server says so; else empty. */
  readonly url: string;

  constructor(status: number, message: string, details: ApiErrorDetails = {}) {
    super(message);
    this.status = status;
    this.code = details.code ?? "";
    this.retryable = details.retryable ?? false;
    this.retryAfter = details.retryAfter;
    this.limit = details.limit;
    this.url = details.url ?? "";
  }
}

export class AuthError extends ApiError {}

export class NotFoundError extends ApiError {}

export class ConflictError extends ApiError {}

export class RateLimitError extends ApiError {
  constructor(status: number, message: string, retryAfter?: number, details: ApiErrorDetails = {}) {
    super(status, message, { ...details, retryAfter });
  }
}

export class TimeoutError extends SafepitError {}

export class AbortError extends SafepitError {}

export class ConnectionError extends SafepitError {}

export class StreamError extends SafepitError {}

export class ExecError extends SafepitError {
  readonly exitCode: number;
  /** The sandbox ran out of memory and its kernel killed the command. */
  readonly oomKilled: boolean;

  constructor(exitCode: number, message?: string, oomKilled = false) {
    super(message ?? `command exited with code ${exitCode}${oomKilled ? ": the sandbox ran out of memory" : ""}`);
    this.exitCode = exitCode;
    this.oomKilled = oomKilled;
  }
}

/** A file of `files.writeMany` that is not known to be written, and why. */
export interface FileFailure {
  path: string;
  /** What `files.write` would have thrown for it. */
  error: SafepitError;
}

/** `files.writeMany` did not write every file. Each one is in exactly one of the lists. */
export class WriteManyError extends SafepitError {
  /** The first error. */
  override readonly cause: SafepitError;
  /** These files are there. */
  readonly written: string[];
  /** The server refused these: they are as they were before. */
  readonly failed: FileFailure[];
  /** These were sent, and no answer says what became of them. */
  readonly unknown: FileFailure[];
  /** These were not sent: they are as they were before. */
  readonly notSent: string[];

  constructor(
    path: string | undefined,
    cause: SafepitError,
    files: { written: string[]; failed: FileFailure[]; unknown: FileFailure[]; notSent: string[] },
  ) {
    const { written, failed, unknown, notSent } = files;
    const what = [
      [failed.length, "failed"],
      [unknown.length, "may be written or not"],
      [notSent.length, "not sent"],
    ].flatMap(([count, name]) => (count === 0 ? [] : [`${count} ${name}`]));
    const total = written.length + failed.length + unknown.length + notSent.length;
    const where = path === undefined ? "" : `${JSON.stringify(path.slice(0, 256))}: `;
    super(`${written.length} of ${total} files are written, ${what.join(", ")}; ${where}${cause.message}`);
    this.cause = cause;
    this.written = written;
    this.failed = failed;
    this.unknown = unknown;
    this.notSent = notSent;
  }
}

/** A request that says it is from a webhook, and isn't, or is too old. */
export class WebhookVerificationError extends SafepitError {}

const HTTP_DATE = /^(Mon|Tue|Wed|Thu|Fri|Sat|Sun), \d\d [A-Z][a-z]{2} \d{4} \d\d:\d\d:\d\d GMT$/;

/**
 * Parse a Retry-After header (whole seconds or an HTTP date) into seconds.
 * Anything else is undefined: read as 0 it would mean a retry at once.
 */
export function parseRetryAfter(value: string | null, now = Date.now()): number | undefined {
  const trimmed = value?.trim() ?? "";
  if (/^[0-9]+$/.test(trimmed)) {
    return Math.min(Number(trimmed), 2 ** 31 - 1);
  }
  const date = HTTP_DATE.test(trimmed) ? Date.parse(trimmed) : NaN;
  return Number.isNaN(date) ? undefined : Math.max(0, (date - now) / 1000);
}

export function apiErrorFromStatus(
  status: number,
  message: string,
  details: ApiErrorDetails,
): ApiError {
  if (status === 401 || status === 403) {
    return new AuthError(status, message, details);
  }
  if (status === 404) {
    return new NotFoundError(status, message, details);
  }
  if (status === 409) {
    return new ConflictError(status, message, details);
  }
  if (status === 429) {
    return new RateLimitError(status, message, details.retryAfter, details);
  }
  return new ApiError(status, message, details);
}
