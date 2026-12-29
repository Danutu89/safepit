// What an agent can find out about itself and ask for: the templates, its API
// key, the hosts it was refused, and access to more of them.

import { asRecord, bool, encodeId, num, optNum, parseDate, parseEgressInfo, parseOptDate, str, strings } from "./client.js";
import type { Transport } from "./client.js";
import { SafepitError } from "./errors.js";
import type {
  AccessRequest,
  BlockedHost,
  KeyInfo,
  KeyLimits,
  ListAccessRequestsOptions,
  OwnerInfo,
  RequestOptions,
  TemplateInfo,
} from "./types.js";

export function parseTemplates(data: unknown): TemplateInfo[] {
  if (!Array.isArray(data)) {
    throw new SafepitError("unexpected template list response");
  }
  return data.map((value) => {
    const obj = asRecord(value, "template");
    return {
      id: str(obj, "id"),
      description: str(obj, "description"),
      vcpus: num(obj, "vcpus"),
      memoryMiB: num(obj, "memory_mib"),
      diskMiB: num(obj, "disk_mib"),
      default: bool(obj, "default"),
      installed: typeof obj["installed"] === "boolean" ? obj["installed"] : null,
    };
  });
}

export function parseMe(data: unknown): KeyInfo {
  const obj = asRecord(data, "key");
  if (str(obj, "key_id") === "") {
    // It could also be read as a key that has no limits.
    throw new SafepitError("unexpected key response: missing key_id");
  }
  return {
    ownerId: str(obj, "owner_id"),
    keyId: str(obj, "key_id"),
    keyName: str(obj, "key_name"),
    limits: parseLimits(obj["limits"]),
    sandboxes: num(obj, "sandboxes"),
    version: str(obj, "version"),
    owner: parseOwner(obj["owner"]),
  };
}

function parseOwner(value: unknown): OwnerInfo | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "owner");
  const limits = asRecord(obj["limits"] ?? {}, "owner limits");
  const start = asRecord(obj["default"] ?? {}, "owner default");
  const used = obj["in_use"] === undefined ? null : asRecord(obj["in_use"], "owner use");
  const suspended = obj["suspended"] === undefined ? null : asRecord(obj["suspended"], "owner suspension");
  return {
    limits: {
      maxSandboxes: optNum(limits, "max_sandboxes"),
      maxVcpusPerSandbox: optNum(limits, "max_vcpus_per_sandbox"),
      maxMemoryMiBPerSandbox: optNum(limits, "max_memory_mib_per_sandbox"),
      maxDiskMiBPerSandbox: optNum(limits, "max_disk_mib_per_sandbox"),
      maxStorageMiB: optNum(limits, "max_storage_mib"),
    },
    defaultTemplate: str(start, "template"),
    defaultSnapshot: str(start, "snapshot"),
    inUse: used && {
      sandboxes: num(used, "sandboxes"),
      snapshotBytes: num(used, "snapshot_bytes"),
      asleepBytes: num(used, "asleep_bytes"),
    },
    suspended: suspended && {
      reason: str(suspended, "reason"),
      since: parseDate(suspended["since"], "owner suspended since"),
    },
  };
}

function parseLimits(value: unknown): KeyLimits | null {
  if (value === undefined || value === null) {
    return null;
  }
  const obj = asRecord(value, "key limits");
  const egress = obj["egress"];
  return {
    egress: egress === undefined || egress === null ? null : parseEgressInfo(egress),
    secrets: strings(obj["secrets"]),
    agentAccounts: strings(obj["agent_accounts"]),
    maxConcurrent: num(obj, "max_concurrent"),
    idlePauseSec: num(obj, "idle_pause_sec"),
    idleDeleteSec: num(obj, "idle_delete_sec"),
    maxTtlSec: num(obj, "max_ttl_sec"),
  };
}

export function parseBlockedHosts(data: unknown): BlockedHost[] {
  if (!Array.isArray(data)) {
    throw new SafepitError("unexpected blocked host list response");
  }
  return data.map((value) => {
    const obj = asRecord(value, "blocked host");
    return {
      host: str(obj, "host"),
      port: optNum(obj, "port"),
      count: num(obj, "count"),
      lastAt: parseDate(obj["last_at"], "blocked host last_at"),
    };
  });
}

export function parseAccessRequest(data: unknown): AccessRequest {
  const obj = asRecord(data, "access request");
  return {
    id: str(obj, "id"),
    sandboxId: str(obj, "sandbox_id"),
    hosts: strings(obj["hosts"]),
    reason: str(obj, "reason"),
    state: str(obj, "state"),
    createdAt: parseDate(obj["created_at"], "access request created_at"),
    decidedAt: parseOptDate(obj["decided_at"], "access request decided_at"),
  };
}

/**
 * What the sandboxes of the account asked for with `sandbox.requestAccess`.
 * Deciding is for a human, or for code that acts for one: never give an agent a
 * way to call `approve`.
 */
export class AccessRequests {
  private readonly transport: Transport;

  constructor(transport: Transport) {
    this.transport = transport;
  }

  async list(options: ListAccessRequestsOptions = {}): Promise<AccessRequest[]> {
    const data = await this.transport.requestJson("GET", "/v1/access-requests", { kind: "none" }, {
      query: { state: options.state, sandbox: options.sandbox },
      signal: options.signal,
    });
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected access request list response");
    }
    return data.map(parseAccessRequest);
  }

  /** Lets the sandbox reach the hosts it asked for. */
  async approve(id: string, options: RequestOptions = {}): Promise<AccessRequest> {
    return this.decide(id, "approve", options);
  }

  async deny(id: string, options: RequestOptions = {}): Promise<AccessRequest> {
    return this.decide(id, "deny", options);
  }

  private async decide(id: string, decision: "approve" | "deny", options: RequestOptions): Promise<AccessRequest> {
    const path = `/v1/access-requests/${encodeId(id, "access request")}/${decision}`;
    return parseAccessRequest(
      await this.transport.requestJson("POST", path, { kind: "none" }, { signal: options.signal }),
    );
  }
}
