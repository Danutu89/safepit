# @safepit/sdk

TypeScript SDK for [Safepit](https://github.com/Danutu89/safepit), a self-hosted sandbox server for AI agents. Zero runtime dependencies, ESM, full TypeScript types; works on Node 18+ and Bun.

## Install

Current builds are prereleases published under the `next` dist-tag:

```sh
npm install @safepit/sdk@next
```

## Quickstart

Set `SAFEPIT_URL` and `SAFEPIT_API_KEY` pointing at a running Safepit server, then run:

```ts
import { Client } from "@safepit/sdk";

const client = new Client(); // reads SAFEPIT_URL and SAFEPIT_API_KEY
const sandbox = await client.create({ template: "base", timeoutSec: 3600 });
try {
  const result = await sandbox.exec("echo hello");
  console.log(result.exitCode, result.stdout.trim());
} finally {
  await sandbox.kill();
}
```

Streaming exec, exec history, files, leases, webhooks and their signatures, idempotency keys, egress policies, named secrets, MCP tokens, forks, and error types: [docs/SDK.md](https://github.com/Danutu89/safepit/blob/main/docs/SDK.md).
Streaming exec, files, egress policies, named secrets, MCP tokens, forks, snapshots, and error types: [docs/SDK.md](https://github.com/Danutu89/safepit/blob/main/docs/SDK.md).

Apache-2.0
