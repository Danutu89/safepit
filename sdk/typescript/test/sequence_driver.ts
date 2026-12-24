// Runs the operations of cmd/sp/sequence_test.go with this SDK: one JSON
// object per line in, one JSON answer per line out. The Python SDK has the same
// driver (tests/sequence_driver.py) and the test compares the answers.
import { createInterface } from "node:readline";
import { ApiError, Client } from "../src/index.js";
import type { ExecInput, ExecStreamOptions, Sandbox } from "../src/index.js";

interface Op {
  op: string;
  id?: string;
  path?: string;
  data?: string;
  mode?: number;
  cmd?: string[];
  shell?: string;
  cwd?: string;
  env?: Record<string, string>;
  stdin?: string;
  timeout_ms?: number;
  metadata?: Record<string, string>;
}

const client = new Client();

function describe(sandbox: Sandbox): unknown {
  return {
    id: sandbox.id,
    template: sandbox.template,
    state: sandbox.state,
    metadata: sandbox.metadata,
    created: sandbox.createdAt.getTime(),
    expires: sandbox.expiresAt?.getTime() ?? null,
  };
}

function execArgs(op: Op): [ExecInput, ExecStreamOptions] {
  const options: ExecStreamOptions = {};
  if (op.cwd !== undefined) options.cwd = op.cwd;
  if (op.env !== undefined) options.env = op.env;
  if (op.stdin !== undefined) options.stdin = op.stdin;
  if (op.timeout_ms !== undefined) options.timeoutMs = op.timeout_ms;
  return [op.shell ?? op.cmd ?? [], options];
}

async function run(op: Op): Promise<unknown> {
  if (op.op === "create") {
    const sandbox = await client.create({ env: op.env ?? {}, metadata: op.metadata ?? {} });
    return describe(sandbox);
  }
  if (op.op === "ids") {
    return (await client.list()).map((sandbox) => sandbox.id).sort();
  }
  const sandbox = await client.get(op.id ?? "");
  const path = op.path ?? "";
  switch (op.op) {
    case "get":
      return describe(sandbox);
    case "exec": {
      const result = await sandbox.exec(...execArgs(op));
      return { exit: result.exitCode, stdout: result.stdout, stderr: result.stderr, error: result.error ?? "" };
    }
    case "stream": {
      const out = { exit: null as number | null, stdout: "", stderr: "", error: "" };
      for await (const event of sandbox.execStream(...execArgs(op))) {
        if (event.type === "exit") {
          out.exit = event.exitCode;
        } else {
          out[event.type] += event.data;
        }
      }
      return out;
    }
    case "read":
      return Buffer.from(await sandbox.files.read(path)).toString("base64");
    case "write": {
      const data = new Uint8Array(Buffer.from(op.data ?? "", "base64"));
      return sandbox.files.write(path, data, op.mode === undefined ? {} : { mode: op.mode });
    }
    case "list":
      return (await sandbox.files.list(path)).map((entry) => ({
        name: entry.name,
        path: entry.path,
        size: entry.size,
        mode: entry.mode,
        is_dir: entry.isDir,
        modified: entry.modTime.getTime(),
      }));
    case "delete":
      await sandbox.files.delete(path);
      return null;
    case "fork":
      return describe(await sandbox.fork({ metadata: op.metadata ?? {} }));
    case "kill":
      await sandbox.kill();
      return null;
    default:
      throw new Error(`unknown operation ${op.op}`);
  }
}

for await (const line of createInterface({ input: process.stdin })) {
  let answer: unknown;
  try {
    answer = { value: await run(JSON.parse(line) as Op) };
  } catch (error) {
    answer =
      error instanceof ApiError
        ? { status: error.status, error: error.message }
        : { fail: error instanceof Error ? `${error.name}: ${error.message}` : String(error) };
  }
  process.stdout.write(`${JSON.stringify(answer)}\n`);
}
