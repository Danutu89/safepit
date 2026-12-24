// Seeded random values for the property tests. SAFEPIT_FUZZ_SEED repeats a run,
// SAFEPIT_FUZZ_RUNS makes it longer.

import { readFileSync } from "node:fs";

export const RUNS = Number(process.env["SAFEPIT_FUZZ_RUNS"] ?? 60);
const SEED = Number(process.env["SAFEPIT_FUZZ_SEED"] ?? 1);

export class Random {
  #state: number;

  constructor(seed: number) {
    this.#state = seed >>> 0;
  }

  /** A whole number from 0 to n-1 (mulberry32). */
  int(n: number): number {
    this.#state = (this.#state + 0x6d2b79f5) >>> 0;
    let t = this.#state;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) % n;
  }

  chance(oneIn: number): boolean {
    return this.int(oneIn) === 0;
  }

  pick<T>(from: readonly T[]): T {
    return from[this.int(from.length)] as T;
  }

  bytes(max: number): Uint8Array {
    return Uint8Array.from({ length: this.int(max + 1) }, () => this.int(256));
  }

  /** Text without lone surrogates. */
  text(max: number): string {
    const pieces = ["a", "Z", "0", " ", "/", ".", "\n", "\r", "\t", "\0", "\x1b", '"', "\\", "%", "?", "#", "&", "é", "€", "😀", "\u2028", "\ufeff", "\ufffd"];
    return Array.from({ length: this.int(max + 1) }, () => this.pick(pieces)).join("");
  }

  /** Cut bytes into chunks of random sizes, sometimes empty. */
  split(data: Uint8Array): Uint8Array[] {
    const chunks: Uint8Array[] = [];
    const largest = this.pick([1, 3, 50, 5000]);
    for (let i = 0; i < data.length; ) {
      const n = this.chance(20) ? 0 : 1 + this.int(largest);
      chunks.push(data.slice(i, i + n));
      i += n;
    }
    return chunks;
  }
}

/** Run a property RUNS times; a failure names the seed that repeats it. */
export async function forAll(property: (random: Random) => Promise<void> | void, runs = RUNS): Promise<void> {
  for (let i = 0; i < runs; i += 1) {
    const seed = SEED + i;
    try {
      await property(new Random(seed));
    } catch (err) {
      throw new Error(`failed with SAFEPIT_FUZZ_SEED=${seed} SAFEPIT_FUZZ_RUNS=1`, { cause: err });
    }
  }
}

export interface StreamCase {
  name: string;
  stream: string;
  events: { type: string; data?: string; exit_code?: number }[];
  exit: number | null;
  error: boolean;
}

/** The recorded exec streams all three clients must read the same way. */
export function recordedStreams(): StreamCase[] {
  const files = ["exec-streams.json", "exec-streams-random.json"].map(
    (name) => new URL(`../../testdata/${name}`, import.meta.url).pathname,
  );
  const more = process.env["SAFEPIT_STREAMS"];
  if (more !== undefined) {
    files.push(more);
  }
  return files.flatMap((file) => JSON.parse(readFileSync(file, "utf8")) as StreamCase[]);
}
