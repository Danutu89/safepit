// The webhooks of an account, and the check of what they send.

import {
  asRecord,
  bool,
  checkText,
  encodeId,
  num,
  optNum,
  optStr,
  parseDate,
  parseOptDate,
  parseCPULimit,
  parseSize,
  parseRun,
  str,
  stringMap,
  strings,
  parseSnapshot,
} from "./client.js";
import type { Transport } from "./client.js";
import { SafepitError, WebhookVerificationError } from "./errors.js";
import type {
  CreateWebhookOptions,
  ListDeliveriesOptions,
  RequestOptions,
  UpdateWebhookOptions,
  VerifyWebhookOptions,
  Webhook,
  WebhookDelivery,
  WebhookEvent,
  WebhookWithSecret,
} from "./types.js";

function parseWebhook(value: unknown): Webhook {
  const obj = asRecord(value, "webhook");
  const id = str(obj, "id");
  if (id === "") {
    throw new SafepitError("unexpected webhook response: missing id");
  }
  return {
    id,
    url: str(obj, "url"),
    events: strings(obj["events"]),
    description: str(obj, "description"),
    disabled: bool(obj, "disabled"),
    previousSecretExpiresAt: parseOptDate(obj["previous_secret_expires_at"], "webhook previous_secret_expires_at"),
    createdAt: parseDate(obj["created_at"], "webhook created_at"),
    updatedAt: parseDate(obj["updated_at"], "webhook updated_at"),
  };
}

function parseWithSecret(value: unknown): WebhookWithSecret {
  const secret = str(asRecord(value, "webhook"), "secret");
  if (secret === "") {
    throw new SafepitError("unexpected webhook response: missing secret");
  }
  return { ...parseWebhook(value), secret };
}

function parseEvent(value: unknown): WebhookEvent {
  const obj = asRecord(value, "webhook event");
  const data = asRecord(obj["data"], "webhook event");
  return {
    id: str(obj, "id"),
    type: str(obj, "type"),
    timestamp: parseDate(obj["timestamp"], "webhook event"),
    data: {
      sandboxId: str(data, "sandbox_id"),
      template: str(data, "template"),
      parentId: str(data, "parent_id"),
      state: str(data, "state"),
      reason: str(data, "reason"),
      metadata: stringMap(data["metadata"]),
      webhookId: str(data, "webhook_id"),
      snapshot: data["snapshot"] == null ? null : parseSnapshot(data["snapshot"]),
      run: parseRun(data["run"]),
      cpuLimit: parseCPULimit(data["cpu_limit"]),
      size: parseSize(data["size"]),
    },
  };
}

function parseDelivery(value: unknown): WebhookDelivery {
  const obj = asRecord(value, "webhook delivery");
  return {
    id: str(obj, "id"),
    eventId: str(obj, "event_id"),
    type: str(obj, "type"),
    sandboxId: str(obj, "sandbox_id"),
    state: str(obj, "state"),
    attempts: num(obj, "attempts"),
    status: optNum(obj, "status"),
    error: optStr(obj, "error"),
    nextAttemptAt: parseOptDate(obj["next_attempt_at"], "webhook delivery next_attempt_at"),
    createdAt: parseDate(obj["created_at"], "webhook delivery created_at"),
    doneAt: parseOptDate(obj["done_at"], "webhook delivery done_at"),
    payload: obj["payload"],
  };
}

/** The webhooks of the owner of the API key: `client.webhooks`. */
export class Webhooks {
  private readonly transport: Transport;

  constructor(transport: Transport) {
    this.transport = transport;
  }

  /** The answer has the secret, which can't be read again. */
  async create(url: string, options: CreateWebhookOptions = {}): Promise<WebhookWithSecret> {
    const body: Record<string, unknown> = { url };
    if (options.events !== undefined) body["events"] = options.events;
    if (options.description !== undefined) body["description"] = options.description;
    if (options.disabled !== undefined) body["disabled"] = options.disabled;
    return parseWithSecret(await this.call("POST", "", body, options));
  }

  async list(options: RequestOptions = {}): Promise<Webhook[]> {
    return this.array(await this.call("GET", "", undefined, options)).map(parseWebhook);
  }

  async get(id: string, options: RequestOptions = {}): Promise<Webhook> {
    return parseWebhook(await this.call("GET", `/${encodeId(id, "webhook")}`, undefined, options));
  }

  /** Changes only what is given. An empty list of events means all of them. */
  async update(id: string, options: UpdateWebhookOptions): Promise<Webhook> {
    const body: Record<string, unknown> = {};
    if (options.url !== undefined) body["url"] = options.url;
    if (options.events !== undefined) body["events"] = options.events;
    if (options.description !== undefined) body["description"] = options.description;
    if (options.disabled !== undefined) body["disabled"] = options.disabled;
    return parseWebhook(await this.call("PATCH", `/${encodeId(id, "webhook")}`, body, options));
  }

  async delete(id: string, options: RequestOptions = {}): Promise<void> {
    await this.transport.requestVoid(
      "DELETE",
      `/v1/webhooks/${encodeId(id, "webhook")}`,
      { kind: "none" },
      { signal: options.signal },
    );
  }

  /** Gives it a new secret. For 24 hours the old one signs as well. */
  async rotate(id: string, options: RequestOptions = {}): Promise<WebhookWithSecret> {
    return parseWithSecret(await this.call("POST", `/${encodeId(id, "webhook")}/rotate`, undefined, options));
  }

  /** Sends a `webhook.test` event. */
  async test(id: string, options: RequestOptions = {}): Promise<WebhookDelivery> {
    return parseDelivery(await this.call("POST", `/${encodeId(id, "webhook")}/test`, undefined, options));
  }

  /** The newest deliveries first. */
  async deliveries(id: string, options: ListDeliveriesOptions = {}): Promise<WebhookDelivery[]> {
    const data = await this.call("GET", `/${encodeId(id, "webhook")}/deliveries`, undefined, options, {
      limit: options.limit === undefined ? undefined : String(options.limit),
    });
    return this.array(data).map(parseDelivery);
  }

  /** Sends a delivery again, also one that arrived. */
  async retry(id: string, deliveryId: string, options: RequestOptions = {}): Promise<WebhookDelivery> {
    const path = `/${encodeId(id, "webhook")}/deliveries/${encodeId(deliveryId, "delivery")}/retry`;
    return parseDelivery(await this.call("POST", path, undefined, options));
  }

  private array(data: unknown): unknown[] {
    if (!Array.isArray(data)) {
      throw new SafepitError("unexpected webhook list response");
    }
    return data;
  }

  private call(
    method: string,
    path: string,
    body: Record<string, unknown> | undefined,
    options: RequestOptions,
    query?: Record<string, string | undefined>,
  ): Promise<unknown> {
    return this.transport.requestJson(
      method,
      `/v1/webhooks${path}`,
      body === undefined ? { kind: "none" } : { kind: "json", value: body },
      { signal: options.signal, query },
    );
  }
}

const DEFAULT_TOLERANCE_SEC = 300;

type HeaderSource = Headers | Record<string, string | readonly string[] | undefined>;

function header(headers: HeaderSource, name: string): string {
  if (headers instanceof Headers) {
    return headers.get(name) ?? "";
  }
  for (const [key, value] of Object.entries(headers)) {
    if (key.toLowerCase() === name && value !== undefined) {
      return typeof value === "string" ? value : value.join(" ");
    }
  }
  return "";
}

function fromBase64(text: string): Uint8Array<ArrayBuffer> | undefined {
  try {
    return Uint8Array.from(atob(text), (c) => c.charCodeAt(0));
  } catch {
    return undefined;
  }
}

async function subtle(): Promise<SubtleCrypto> {
  const crypto = (globalThis as { crypto?: Crypto }).crypto;
  if (crypto !== undefined) {
    return crypto.subtle;
  }
  // Node 18 has it only in a module, which bundlers for browsers need not see.
  const name = "node:crypto";
  return ((await import(name)) as { webcrypto: Crypto }).webcrypto.subtle;
}

/**
 * Checks that a request came from a webhook with this secret, and returns its
 * event. Give it the body as it arrived, not parsed and written again. It
 * throws WebhookVerificationError for a bad signature, and for a timestamp
 * more than five minutes away, which may be an old request sent again. The same
 * event can still come twice: skip an `id` you have seen.
 */
export async function verifyWebhook(
  body: string | Uint8Array,
  headers: HeaderSource,
  secret: string,
  options: VerifyWebhookOptions = {},
): Promise<WebhookEvent> {
  const id = header(headers, "webhook-id");
  const timestamp = header(headers, "webhook-timestamp");
  const signatures = header(headers, "webhook-signature");
  if (id === "" || signatures === "" || !/^[0-9]{1,15}$/.test(timestamp)) {
    throw new WebhookVerificationError("the webhook headers are missing or malformed");
  }
  const tolerance = options.toleranceSec ?? DEFAULT_TOLERANCE_SEC;
  if (Math.abs(Date.now() / 1000 - Number(timestamp)) > tolerance) {
    throw new WebhookVerificationError("the webhook timestamp is too far from now");
  }
  const raw = fromBase64(secret.trim().replace(/^whsec_/, ""));
  if (raw === undefined || raw.length === 0) {
    throw new SafepitError("the webhook secret is not whsec_ and base64");
  }
  const content = typeof body === "string" ? new TextEncoder().encode(checkText(body)) : body;
  const head = new TextEncoder().encode(`${id}.${timestamp}.`);
  const signed = new Uint8Array(head.length + content.length);
  signed.set(head);
  signed.set(content, head.length);

  const api = await subtle();
  const key = await api.importKey("raw", raw, { name: "HMAC", hash: "SHA-256" }, false, ["verify"]);
  for (const part of signatures.split(" ")) {
    const signature = part.startsWith("v1,") ? fromBase64(part.slice(3)) : undefined;
    if (signature !== undefined && (await api.verify("HMAC", key, signature, signed))) {
      let event: unknown;
      try {
        event = JSON.parse(new TextDecoder().decode(content));
      } catch {
        throw new SafepitError("unexpected webhook event: not JSON");
      }
      return parseEvent(event);
    }
  }
  throw new WebhookVerificationError("no signature of the webhook is good");
}
