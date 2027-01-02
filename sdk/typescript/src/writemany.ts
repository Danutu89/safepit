// What files.writeMany sends, and what it knows about each file afterwards.
//
// Small files share a request, as a tar. Larger ones, and all of them on a server
// that doesn't take archives, have one each, like files.write. The requests
// themselves are made by Files.

import { checkText } from "./client.js";
import { ApiError, SafepitError, WriteManyError } from "./errors.js";
import type { FileFailure } from "./errors.js";
import type { FileWrite } from "./types.js";

/** How many requests are under way at once. */
const MAX_REQUESTS = 16;
/**
 * How much of the files is in memory, and on its way, at once: a slow line has to
 * get it through within the timeout. A larger file goes alone.
 */
const MAX_BYTES = 16 << 20;
/**
 * The most that one tar has. A new connection begins slowly, so several small
 * ones side by side are there before a large one. And a server that doesn't take
 * them may close the connection on a body that is over 256 KiB.
 */
const PACK_BYTES = 64 << 10;
/** Larger files go alone. */
const PACK_FILE_BYTES = 32 << 10;
const MAX_PACK_NAME = 4096;

const BLOCK = 512;
const END = 2 * BLOCK;

const encoder = new TextEncoder();

export function writeQuery(path: string, mode: number | string | undefined): Record<string, string> {
  return mode === undefined ? { path } : { path, mode: typeof mode === "number" ? mode.toString(8) : mode };
}

function octal(value: number, digits: number): string {
  return `${value.toString(8).padStart(digits, "0")}\0`;
}

// header puts a tar header at the start of block. name is ASCII.
function header(block: Uint8Array, name: string, mode: number, size: number, kind: string): void {
  const put = (text: string, at: number): void => {
    block.set(encoder.encode(text), at);
  };
  put(name, 0);
  put(octal(mode, 7), 100);
  put(octal(0, 7), 108);
  put(octal(0, 7), 116);
  put(octal(size, 11), 124);
  put(octal(0, 11), 136);
  put(" ".repeat(8), 148); // the checksum counts as blanks
  put(kind, 156);
  put("ustar\x0000", 257);
  put(`${octal(block.subarray(0, BLOCK).reduce((sum, byte) => sum + byte, 0), 6)} `, 148);
}

function padded(size: number): number {
  return Math.ceil(size / BLOCK) * BLOCK;
}

/** What a tar has before the content of a regular file. */
export function tarHead(path: string, mode: number, size: number): Uint8Array {
  // eslint-disable-next-line no-control-regex
  if (path.length <= 100 && /^[\x00-\x7f]*$/.test(path)) {
    const head = new Uint8Array(BLOCK);
    header(head, path, mode, size, "0");
    return head;
  }
  const rest = encoder.encode(` path=${path}\n`);
  let length = rest.length + 1;
  while (String(length).length + rest.length !== length) {
    length = String(length).length + rest.length;
  }
  const head = new Uint8Array(BLOCK + padded(length) + BLOCK);
  header(head, "PaxHeader", 0o644, length, "x");
  head.set(encoder.encode(String(length)), BLOCK);
  head.set(rest, BLOCK + length - rest.length);
  header(head.subarray(BLOCK + padded(length)), "file", mode, size, "0");
  return head;
}

// packMode is the mode of a file in a tar, where 0 stands for none; undefined
// when only a request of its own can say it.
function packMode(mode: number | string | undefined): number | undefined {
  if (mode === undefined) {
    return 0;
  }
  const text = writeQuery("", mode)["mode"] ?? "";
  const value = /^[0-7]{1,8}$/.test(text) ? parseInt(text, 8) : 0;
  return value > 0 && value <= 0o777 ? value : undefined;
}

// samePath is path without what doesn't change it: only "a//b" and "./a", as
// ".." may cross a link.
function samePath(path: string): string {
  const parts = path.split("/").filter((part) => part !== "" && part !== ".");
  return (path.startsWith("/") ? "/" : "") + parts.join("/");
}

function shown(path: string): string {
  return JSON.stringify(path.slice(0, 256));
}

interface File {
  path: string;
  data: Uint8Array | string;
  query: Record<string, string>;
  size: number;
  /** What a tar has before the content; undefined when it goes alone. */
  head: Uint8Array | undefined;
}

/** One request: a file, or a tar of several. */
export interface Job {
  files: number[];
  pack: boolean;
  size: number;
}

function readFile(file: FileWrite): File {
  // Not everybody has a type checker.
  if (typeof file !== "object" || file === null || typeof file.path !== "string") {
    throw new SafepitError("writeMany takes a list of { path, data }");
  }
  const { path, data } = file;
  const mode = file.mode ?? undefined;
  if (typeof data !== "string" && !ArrayBuffer.isView(data)) {
    throw new SafepitError(`${shown(path)}: data has to be a Uint8Array or a string`);
  }
  if (mode !== undefined && typeof mode !== "string" && typeof mode !== "number") {
    throw new SafepitError(`${shown(path)}: mode has to be a number or a string`);
  }
  const name = encoder.encode(checkText(path)).length;
  const size = typeof data === "string" ? encoder.encode(checkText(data)).length : data.byteLength;
  const query = writeQuery(path, mode);
  checkText(query["mode"] ?? "");
  const tarMode = packMode(mode);
  const packs =
    tarMode !== undefined &&
    size <= PACK_FILE_BYTES &&
    name > 0 &&
    name <= MAX_PACK_NAME &&
    !path.includes("\0") &&
    !path.endsWith("/");
  return { path, data, query, size, head: packs ? tarHead(path, tarMode, size) : undefined };
}

function content(file: File): Uint8Array {
  const { data } = file;
  const bytes =
    typeof data === "string" ? encoder.encode(data) : new Uint8Array(data.buffer, data.byteOffset, data.byteLength);
  if (bytes.length !== file.size) {
    throw new SafepitError(`${shown(file.path)} changed while it was sent`);
  }
  return bytes;
}

/** The files of one call. */
export class ManyFiles {
  private archives: boolean;
  /** How many tars the server took. */
  private packs = 0;
  /** Nothing more is sent. */
  stopped = false;
  /** How many requests ended well: with a rate limit, whether waiting helps. */
  progress = 0;

  private readonly files: File[] = [];
  /** Files of a tar that was refused, to go alone. */
  private readonly again: number[] = [];
  private readonly written = new Set<number>();
  private readonly sent = new Set<number>();
  private readonly packed = new Set<number>();
  private readonly failed = new Map<number, SafepitError>();
  private readonly unknown = new Map<number, SafepitError>();
  private firstError: SafepitError | undefined;
  private firstPath: string | undefined;

  constructor(files: Iterable<FileWrite>, archives: boolean) {
    this.archives = archives;
    const seen = new Map<string, string>();
    for (const file of files) {
      const entry = readFile(file);
      const same = samePath(entry.path);
      const other = seen.get(same);
      if (other !== undefined) {
        throw new SafepitError(`two files have the same path: ${shown(other)} and ${shown(entry.path)}`);
      }
      seen.set(same, entry.path);
      this.files.push(entry);
    }
  }

  /** All files. */
  *jobs(): Generator<Job, void> {
    let pack: number[] = [];
    let size = 0;
    for (const [index, file] of this.files.entries()) {
      if (file.head === undefined || !this.archives) {
        yield { files: [index], pack: false, size: file.size };
        continue;
      }
      const cost = file.head.length + padded(file.size);
      if (pack.length > 0 && size + cost + END > PACK_BYTES) {
        yield* this.job(pack, size);
        pack = [];
        size = 0;
      }
      pack.push(index);
      size += cost;
    }
    yield* this.job(pack, size);
  }

  private *job(pack: number[], size: number): Generator<Job, void> {
    if (pack.length > 1 && this.archives) {
      yield { files: pack, pack: true, size: size + END };
    } else {
      yield* this.alone(pack);
    }
  }

  private *alone(files: number[]): Generator<Job, void> {
    for (const index of files) {
      yield { files: [index], pack: false, size: this.files[index]!.size };
    }
  }

  /** The files of refused tars, once all of jobs() ended. */
  *jobsAgain(): Generator<Job, void> {
    yield* this.alone(this.again);
  }

  /** Whether job has to wait for one of those that are under way. */
  full(running: Iterable<Job>, job: Job): boolean {
    let count = 0;
    let size = job.size;
    for (const other of running) {
      count += 1;
      size += other.size;
    }
    return count > 0 && !this.stopped && (count >= MAX_REQUESTS || size > MAX_BYTES);
  }

  /** The query and the body of a job, which is sent now. */
  start(job: Job): { query: Record<string, string>; body: Uint8Array } {
    for (const index of job.files) {
      this.sent.add(index);
    }
    if (!job.pack) {
      const file = this.files[job.files[0]!]!;
      return { query: file.query, body: content(file) };
    }
    const body = new Uint8Array(job.size);
    let at = 0;
    for (const index of job.files) {
      this.packed.add(index);
      const file = this.files[index]!;
      body.set(file.head!, at);
      body.set(content(file), at + file.head!.length);
      at += file.head!.length + padded(file.size);
    }
    return { query: {}, body };
  }

  /** What the answer to a job says about its files. */
  ended(job: Job, error: SafepitError | undefined): void {
    if (error === undefined) {
      this.progress += 1;
      this.packs += job.pack ? 1 : 0;
      for (const index of job.files) {
        this.written.add(index);
        this.unknown.delete(index);
      }
      return;
    }
    const status = error instanceof ApiError ? error.status : 0;
    if (job.pack && [400, 403, 404, 405, 413].includes(status)) {
      // Which file it was, and what about the others: that they say alone.
      if ((status === 404 || status === 405) && this.packs === 0) {
        this.archives = false;
      }
      for (const index of job.files) {
        this.again.push(index);
        this.unknown.set(index, error);
      }
      return;
    }
    if (this.firstError === undefined) {
      this.firstError = error;
      // Of a tar only the server knows which file it was, and says so.
      this.firstPath = job.pack ? undefined : this.files[job.files[0]!]!.path;
    }
    for (const index of job.files) {
      // A 500 is the sandbox's own, such as a full disk: a file that never went
      // in a tar is as it was.
      const refused = (status >= 400 && status < 500) || (status === 500 && !this.packed.has(index));
      this.unknown.delete(index);
      (refused ? this.failed : this.unknown).set(index, error);
    }
    // These are about the file, and the next one may be fine.
    if (![400, 403, 413, 414].includes(status) || (error as ApiError).code === "owner_suspended") {
      this.stopped = true;
    }
  }

  /** Sends nothing more, because of error. */
  stop(error: SafepitError): void {
    this.firstError ??= error;
    this.stopped = true;
  }

  /**
   * Whether a request that the rate limit refused, after all of its retries, is
   * worth another wait. Side by side the files use up in a second what one after
   * the other had minutes for, so it is as long as any of them gets through.
   */
  goesOn(progress: number): boolean {
    return this.progress > progress && !this.stopped;
  }

  /** Whether that 404 was about the archive, and not about the sandbox or a file. */
  noArchives(): boolean {
    const missing = [...this.failed.values()].some((error) => error instanceof ApiError && error.status === 404);
    return !this.archives && this.packs === 0 && this.written.size > 0 && !missing;
  }

  /** Throws WriteManyError unless every file is written. */
  check(): void {
    if (this.written.size === this.files.length) {
      return;
    }
    const first = this.firstError!;
    if (first instanceof ApiError && first.status === 404) {
      // The sandbox is gone, which is also why its tars were refused.
      for (const [index, error] of [...this.unknown].filter(([, error]) => error.message === first.message)) {
        this.unknown.delete(index);
        this.failed.set(index, error);
      }
    }
    const failures = (errors: Map<number, SafepitError>): FileFailure[] =>
      [...errors].sort(([a], [b]) => a - b).map(([index, error]) => ({ path: this.files[index]!.path, error }));
    const paths = (which: (index: number) => boolean): string[] =>
      this.files.filter((_, index) => which(index)).map((file) => file.path);
    throw new WriteManyError(this.firstPath, first, {
      written: paths((index) => this.written.has(index)),
      failed: failures(this.failed),
      unknown: failures(this.unknown),
      notSent: paths((index) => !this.sent.has(index)),
    });
  }
}
