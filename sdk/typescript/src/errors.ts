// Typed errors for the Safepit SDK. Messages include the HTTP status and the
// server's error text, never the API key.

export class SafepitError extends Error {
  constructor(message: string) {
    super(message);
    this.name = new.target.name;
  }
}

export class ApiError extends SafepitError {
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

export class AuthError extends ApiError {}

export class NotFoundError extends ApiError {}

export class ConflictError extends ApiError {}

export class RateLimitError extends ApiError {
  /** Seconds to wait before retrying, from the Retry-After header. */
  readonly retryAfter: number | undefined;

  constructor(status: number, message: string, retryAfter?: number) {
    super(status, message);
    this.retryAfter = retryAfter;
  }
}

export class TimeoutError extends SafepitError {}

export class AbortError extends SafepitError {}

export class ConnectionError extends SafepitError {}

export class StreamError extends SafepitError {}

export class ExecError extends SafepitError {
  readonly exitCode: number;

  constructor(exitCode: number, message?: string) {
    super(message ?? `command exited with code ${exitCode}`);
    this.exitCode = exitCode;
  }
}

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
  retryAfter: number | undefined,
): ApiError {
  if (status === 401 || status === 403) {
    return new AuthError(status, message);
  }
  if (status === 404) {
    return new NotFoundError(status, message);
  }
  if (status === 409) {
    return new ConflictError(status, message);
  }
  if (status === 429) {
    return new RateLimitError(status, message, retryAfter);
  }
  return new ApiError(status, message);
}
