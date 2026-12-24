import { describe, expect, test } from "bun:test";
import { Client, SafepitError, StreamError } from "../src/index.js";
import type { ExecEvent, Sandbox } from "../src/index.js";
import { SseParser } from "../src/sse.js";
import { Random, forAll, recordedStreams } from "./random.js";

const SANDBOX = {
  id: "sb1",
  state: "running",
  created_at: "2026-12-21T19:03:19Z",
  updated_at: "2026-12-21T19:03:19Z",
};

async function sandboxStreaming(chunks: Uint8Array[]): Promise<Sandbox> {
  const impl = async (input: unknown): Promise<Response> => {
    if (!String(input).endsWith("/exec")) {
      return Response.json(SANDBOX);
    }
    let i = 0;
    const body = new ReadableStream<Uint8Array>({
      pull(controller) {
        const chunk = chunks[i];
        i += 1;
        if (chunk === undefined) {
          controller.close();
        } else {
          controller.enqueue(chunk);
        }
      },
    });
    return new Response(body, { headers: { "content-type": "text/event-stream" } });
  };
  return new Client({ url: "http://gateway.test", apiKey: "safepit_test", fetch: impl as typeof fetch }).get("sb1");
}

function wire(event: ExecEvent): object {
  if (event.type === "exit") {
    return event.exitCode === 0 ? { type: "exit" } : { type: "exit", exit_code: event.exitCode };
  }
  // One broken character may become one U+FFFD or several.
  const data = event.data.replace(/\ufffd+/g, "\ufffd");
  return data === "" ? { type: event.type } : { type: event.type, data };
}

describe("exec streams", () => {
  test("recorded streams are read as the Go client reads them", async () => {
    const wrong: unknown[] = [];
    for (const [i, want] of recordedStreams().entries()) {
      const bytes = Uint8Array.from(Buffer.from(want.stream, "base64"));
      const sandbox = await sandboxStreaming(new Random(i).split(bytes));
      const events: object[] = [];
      let exit: number | null = null;
      let error: unknown;
      try {
        for await (const event of sandbox.execStream("x")) {
          events.push(wire(event));
          if (event.type === "exit") {
            exit = event.exitCode;
          }
        }
      } catch (err) {
        error = err;
      }
      // The exit event itself carries no output.
      const expected = want.events.map((event) =>
        event.type === "exit" ? { type: "exit", ...(event.exit_code ? { exit_code: event.exit_code } : {}) } : { type: event.type, ...(event.data ? { data: event.data } : {}) },
      );
      const same = Bun.deepEquals({ events, exit, error: error !== undefined }, { events: expected, exit: want.exit, error: want.error });
      if (!same || (error !== undefined && !(error instanceof StreamError))) {
        wrong.push({ name: want.name, stream: Buffer.from(bytes).toString().slice(0, 300), got: { events, exit, error: String(error) }, want: { events: expected, exit: want.exit, error: want.error } });
      }
    }
    expect(wrong.length === 0 ? "" : `${wrong.length} wrong:\n${wrong.slice(0, 12).map((w) => JSON.stringify(w)).join("\n")}`).toBe("");
  });

  test("what the server writes comes back whole, and a cut stream is an error", async () => {
    await forAll(async (random) => {
      const want: ExecEvent[] = Array.from({ length: random.int(5) }, () => ({
        type: random.pick(["stdout", "stderr", "error"] as const),
        data: random.text(200),
      }));
      want.push({ type: "exit", exitCode: random.int(256) });
      const text = want
        .map((event) => {
          const body = event.type === "exit" ? { type: "exit", exit_code: event.exitCode } : event;
          return `event: ${event.type}\ndata: ${JSON.stringify(body)}\n\n`;
        })
        .join("");
      const bytes = new TextEncoder().encode(text);
      const got: ExecEvent[] = [];
      for await (const event of (await sandboxStreaming(random.split(bytes))).execStream("x")) {
        got.push(event);
      }
      expect(got).toEqual(want);

      const cut = await sandboxStreaming(random.split(bytes.slice(0, random.int(bytes.length - 1))));
      const partial: ExecEvent[] = [];
      let error: unknown;
      try {
        for await (const event of cut.execStream("x")) {
          partial.push(event);
        }
      } catch (err) {
        error = err;
      }
      expect(error).toBeInstanceOf(StreamError);
      expect(partial).toEqual(want.slice(0, partial.length));
      expect(partial.length).toBeLessThan(want.length);
    });
  });

  test("one event cannot fill the memory", () => {
    for (const piece of [`data: ${"x".repeat(1 << 20)}\n`, "x".repeat(1 << 20), `:${"x".repeat(1 << 20)}`]) {
      const parser = new SseParser();
      const chunk = new TextEncoder().encode(piece);
      let pushed = 0;
      let error: unknown;
      while (error === undefined && pushed < 64) {
        try {
          parser.push(chunk);
          pushed += 1;
        } catch (err) {
          error = err;
        }
      }
      expect(error).toBeInstanceOf(SafepitError);
      expect(String(error)).toContain("too large");
      expect(pushed).toBeGreaterThan(25);
      expect(pushed).toBeLessThan(40);
    }
  });

  test("many short lines in one chunk are read in linear time", () => {
    // Searching the whole chunk again from every line took over 2 s for each.
    const started = performance.now();
    new SseParser().push(":\n".repeat(1 << 18));
    new SseParser().push(":\r".repeat(1 << 18));
    expect(performance.now() - started).toBeLessThan(1000);
  });
});
