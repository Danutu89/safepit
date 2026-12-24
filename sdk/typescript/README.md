# @safepit/sdk

TypeScript SDK for [Safepit](https://github.com/Danutu89/safepit): isolated Linux
sandboxes for AI agents, on your own server. No runtime dependencies, ESM, typed.
Node 18+ and Bun.

```sh
npm install @safepit/sdk
```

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

It needs a running Safepit server. Files, streaming, previews, snapshots and
errors: [docs/SDK.md](https://github.com/Danutu89/safepit/blob/main/docs/SDK.md).

Apache-2.0
