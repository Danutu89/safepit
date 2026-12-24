// Small, dependency-free Server-Sent Events parser.
//
// It accepts arbitrary chunk boundaries (including inside CRLF pairs and
// multi-byte UTF-8 sequences), supports LF/CRLF/CR line endings, multi-line
// data fields, comments and fields other than data/event. One event, or one
// line, is limited to MAX_EVENT_LENGTH so that a broken server cannot fill the
// memory.

import { StreamError } from "./errors.js";

// The limit of the Go client: 32 MiB, here counted in characters.
const MAX_EVENT_LENGTH = 32 * 1024 * 1024;

export interface SseEvent {
  event?: string;
  data: string;
  id?: string;
  retry?: number;
}

export class SseParser {
  private readonly decoder = new TextDecoder("utf-8");
  private readonly lineParts: string[] = [];
  private lineLength = 0;
  private skipLeadingLf = false;
  private eventName: string | undefined;
  private dataParts: string[] = [];
  private dataLength = 0;
  private lastId: string | undefined;
  private retry: number | undefined;

  /** Feed one chunk of bytes or text and return the events completed by it. */
  push(chunk: Uint8Array | string): SseEvent[] {
    return Array.from(this.read(chunk));
  }

  /** Like push, but hands out the events before an error in the same chunk. */
  read(chunk: Uint8Array | string): Generator<SseEvent> {
    const text = typeof chunk === "string" ? chunk : this.decoder.decode(chunk, { stream: true });
    return this.readText(text);
  }

  /** Flush the decoder. Incomplete trailing events are discarded per spec. */
  end(): SseEvent[] {
    const rest = this.decoder.decode();
    const events = Array.from(this.readText(rest));
    // Per the SSE spec, an event without its terminating blank line is dropped.
    this.lineParts.length = 0;
    this.lineLength = 0;
    this.resetEvent();
    return events;
  }

  private *readText(text: string): Generator<SseEvent> {
    let i = 0;
    if (this.skipLeadingLf && text.length > 0) {
      if (text[0] === "\n") {
        i = 1;
      }
      this.skipLeadingLf = false;
    }
    // The next \n and \r at or after i, text.length if there is none.
    let lf = -1;
    let cr = -1;
    while (i < text.length) {
      if (lf < i) {
        lf = indexFrom(text, "\n", i);
      }
      if (cr < i) {
        cr = indexFrom(text, "\r", i);
      }
      const next = Math.min(lf, cr);
      this.lineLength += next - i;
      if (this.lineLength + this.dataLength > MAX_EVENT_LENGTH) {
        throw new StreamError("exec stream event is too large");
      }
      if (next > i) {
        this.lineParts.push(text.slice(i, next));
      }
      if (next === text.length) {
        return;
      }
      const line = this.lineParts.join("");
      this.lineParts.length = 0;
      this.lineLength = 0;
      i = next + 1;
      if (next === cr) {
        if (i < text.length && text[i] === "\n") {
          i += 1;
        } else if (i === text.length) {
          this.skipLeadingLf = true;
        }
      }
      const event = this.processLine(line);
      if (event !== undefined) {
        yield event;
      }
    }
  }

  private processLine(line: string): SseEvent | undefined {
    if (line === "") {
      const event = this.dispatch();
      this.resetEvent();
      return event;
    }
    if (line.startsWith(":")) {
      return undefined;
    }
    const colon = line.indexOf(":");
    let field: string;
    let value: string;
    if (colon === -1) {
      field = line;
      value = "";
    } else {
      field = line.slice(0, colon);
      value = line.slice(colon + 1);
      if (value.startsWith(" ")) {
        value = value.slice(1);
      }
    }
    if (field === "event") {
      this.eventName = value;
    } else if (field === "data") {
      this.dataParts.push(value);
      this.dataLength += value.length + 1;
    } else if (field === "id") {
      if (!value.includes("\0")) {
        this.lastId = value;
      }
    } else if (field === "retry") {
      if (/^\d+$/.test(value)) {
        this.retry = Number(value);
      }
    }
    return undefined;
  }

  private dispatch(): SseEvent | undefined {
    if (this.dataParts.length === 0) {
      return undefined;
    }
    const event: SseEvent = { data: this.dataParts.join("\n") };
    if (this.eventName !== undefined) {
      event.event = this.eventName;
    }
    if (this.lastId !== undefined) {
      event.id = this.lastId;
    }
    if (this.retry !== undefined) {
      event.retry = this.retry;
    }
    return event;
  }

  private resetEvent(): void {
    this.eventName = undefined;
    this.dataParts = [];
    this.dataLength = 0;
  }
}

function indexFrom(text: string, char: string, from: number): number {
  const at = text.indexOf(char, from);
  return at === -1 ? text.length : at;
}

export async function* parseSse(chunks: AsyncIterable<Uint8Array>): AsyncGenerator<SseEvent> {
  const parser = new SseParser();
  for await (const chunk of chunks) {
    for (const event of parser.read(chunk)) {
      yield event;
    }
  }
  for (const event of parser.end()) {
    yield event;
  }
}
