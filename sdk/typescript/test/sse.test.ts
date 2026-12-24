import { describe, expect, test } from "bun:test";
import { SseParser, parseSse } from "../src/sse.js";
import type { SseEvent } from "../src/sse.js";

const encoder = new TextEncoder();

function parseAll(bytes: Uint8Array, chunkSize: number): SseEvent[] {
  const parser = new SseParser();
  const events: SseEvent[] = [];
  for (let offset = 0; offset < bytes.length; offset += chunkSize) {
    events.push(...parser.push(bytes.subarray(offset, offset + chunkSize)));
  }
  events.push(...parser.end());
  return events;
}

const SAMPLE = [
  "event: stdout",
  'data: {"type":"stdout","data":"héllo 🚀"}',
  "",
  ": a comment is ignored",
  "event: exit",
  'data: {"type":"exit","exit_code":7}',
  "id: 42",
  "retry: 250",
  "",
  "data: first line",
  "data:second line",
  "",
  "",
].join("\n");

const SAMPLE_EVENTS: SseEvent[] = [
  { event: "stdout", data: '{"type":"stdout","data":"héllo 🚀"}' },
  { event: "exit", data: '{"type":"exit","exit_code":7}', id: "42", retry: 250 },
  { data: "first line\nsecond line", id: "42", retry: 250 },
];

describe("SseParser", () => {
  test("parses events split at every byte boundary", () => {
    const bytes = encoder.encode(SAMPLE);
    for (let split = 1; split <= bytes.length; split += 1) {
      expect(parseAll(bytes, split)).toEqual(SAMPLE_EVENTS);
    }
  });

  test("decodes UTF-8 characters split across chunks", () => {
    const bytes = encoder.encode(SAMPLE);
    for (let split = 1; split <= 4; split += 1) {
      expect(parseAll(bytes, split)).toEqual(SAMPLE_EVENTS);
    }
  });

  test("handles CRLF and lone CR line endings, including CRLF split at chunk edges", () => {
    const raw = "event: stdout\r\ndata: a\r\n\r\ndata: b\r\rdata: d\rdata: c\r\r";
    const expected: SseEvent[] = [{ event: "stdout", data: "a" }, { data: "b" }, { data: "d\nc" }];
    const bytes = encoder.encode(raw);
    for (let split = 1; split <= 5; split += 1) {
      expect(parseAll(bytes, split)).toEqual(expected);
    }
  });

  test("keeps very long lines without chunking them away", () => {
    const long = "x".repeat(200_000);
    const bytes = encoder.encode(`data: ${long}\n\n`);
    const events = parseAll(bytes, 13);
    expect(events).toHaveLength(1);
    expect(events[0]?.data).toBe(long);
  });

  test("discards an incomplete event at end of stream", () => {
    const parser = new SseParser();
    expect(parser.push("data: partial\n")).toEqual([]);
    expect(parser.end()).toEqual([]);
  });

  test("handles a field without colon and empty data", () => {
    const parser = new SseParser();
    expect(parser.push("data\n\n")).toEqual([{ data: "" }]);
  });

  test("parseSse consumes an async chunk iterable", async () => {
    const bytes = encoder.encode(SAMPLE);
    async function* chunks(): AsyncGenerator<Uint8Array> {
      for (let i = 0; i < bytes.length; i += 7) {
        await Promise.resolve();
        yield bytes.subarray(i, i + 7);
      }
    }
    const events: SseEvent[] = [];
    for await (const event of parseSse(chunks())) {
      events.push(event);
    }
    expect(events).toEqual(SAMPLE_EVENTS);
  });
});
