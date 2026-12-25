# TLS

Use this page to configure HTTPS on `sp server` with certificate files or Let's Encrypt ACME, serve preview host certificates, or run plain HTTP behind a TLS-terminating proxy.

**Certificate files:**

```bash
sp server --tls=files --tls-cert /etc/safepit/api.crt --tls-key /etc/safepit/api.key \
  --listen :8443 --public-url https://safepit.example.com --domain example.com
```

**Let's Encrypt (ACME):**

```bash
sp server --tls=acme --domain example.com --acme-email ops@example.com
```

## Modes and flags

`--tls` defaults to `auto` (`app.ResolveTLSMode`):

| Condition | Resolved mode |
| --- | --- |
| `--tls-cert` or `--tls-key` is set | `files` (both flags are required) |
| `--domain` is a real DNS domain and neither `--listen` nor `--public-url` is set explicitly | `acme` |
| Otherwise (`make dev`, `localhost`, explicit `--listen`/`--public-url`, k3s behind Traefik, systemd units) | `off` (plain HTTP) |

`--domain` is lowercased with surrounding spaces and trailing dots stripped. It counts as a real DNS domain when it is not an IP address, `localhost`, or under `.localhost`, `.local`, or `.internal`, and has at least two labels of letters, digits, and hyphens.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--tls` | `auto` | `auto`, `acme`, `files`, or `off` |
| `--tls-cert`, `--tls-key` | empty | API certificate and private key PEM files (`files` mode, hot-reloaded) |
| `--tls-preview-cert`, `--tls-preview-key` | empty | Wildcard certificate and key PEM for `<port>-<id>.safepit.<domain>` previews (hot-reloaded) |
| `--tls-preview-acme` | off | Issue per-host ACME preview certificates (`acme` mode; opt-in, see below) |
| `--acme-email` | empty | ACME account registration email |
| `--acme-directory` | empty (Let's Encrypt prod) | Alternate ACME directory URL (such as Let's Encrypt staging) |

Protocol and process behavior:

- **TLS 1.2 minimum, HTTP/1.1 only:** The listener advertises `http/1.1` only (plus `acme-tls/1` in `acme` mode for TLS-ALPN-01). HTTP/2 is disabled because worker tunnels and WebSocket previews use HTTP/1.1 `Upgrade`; REST, SSE, and MCP work over HTTP/1.1.
- **HA and shutdown:** `--reuse-port` applies to the TLS listener; graceful shutdown drains both the HTTPS server and the ACME `:80` HTTP listener.
- **Combined `--role=all`:** The embedded node calls its gateway over an in-process connection rather than the TLS listener, so certificate reloads and ACME startup do not interrupt it.

## Files mode

`sp server` loads `--tls-cert` and `--tls-key` at startup and reloads them automatically whenever either file's modification time or size changes. If the new pair fails to load, the previous valid certificate stays active, a warning is logged, and reload retries on the next handshake.

When `--tls-preview-cert` and `--tls-preview-key` (a wildcard for `*.safepit.<domain>`) are set, SNI selects the preview certificate for `<port>-<id>.safepit.<domain>` hosts and the API certificate for all other hosts. Without a preview certificate, the API certificate is served for preview hosts too (for example, a single wildcard covering both).

## ACME mode

- Listens on `:443` and `:80`. Port `80` serves HTTP-01 challenges and redirects all other requests to `https://<host><path>` (`301`).
- Uses the host of `--public-url` if set, otherwise `safepit.<domain>` (setting the public URL to `https://<that host>`). Certificates are obtained and renewed via `golang.org/x/crypto/acme/autocert`.
- Caches certificates in `<data-dir>/acme` (`0700`). HA replicas sharing `--data-dir` share the cache without duplicate issuance.

### Preview hosts and certificates

Because HTTP-01 and TLS-ALPN-01 cannot issue wildcard certificates for `*.safepit.<domain>`, choose one of two options:

1. **Wildcard certificate file (recommended):** Obtain a wildcard certificate via DNS-01 (from your DNS provider or `certbot --dns-…`) and pass `--tls-preview-cert` and `--tls-preview-key`. It hot-reloads and serves preview hosts alongside the ACME API certificate.
2. **Per-host ACME certificates (`--tls-preview-acme`, default off):** Issues one certificate per preview host. Because Certificate Transparency logs are public, this exposes sandbox ids — and for `public` previews, the sandbox id is the only secret in the URL. The ACME host policy therefore permits a preview host only if the sandbox exists, is live (`creating`, `running`, `paused`, or `hibernated`), and uses `preview_auth: "token"`. Public previews and unknown or deleted sandboxes fail the TLS handshake.

In `acme` mode without a preview certificate, `sp server` logs a warning at startup that previews will not get a certificate. With `--tls-preview-acme`, it logs a warning that sandbox ids are published in CT logs.

### Let's Encrypt rate limits

Check current limits at <https://letsencrypt.org/docs/rate-limits/>. Key limits to watch:

- 50 new certificates per registered domain per 7 days (per-host `--tls-preview-acme` certificates count toward this limit), 5 duplicate certificates per week, 300 new orders per 3 hours per account, and 5 failed validations per account per hostname per hour.

Test with Let's Encrypt staging via `--acme-directory`, and use a wildcard preview certificate in production so preview sandboxes do not exhaust ACME quota.

## Node join over plain HTTP

`sp join` (and `--role=node`) warns when the gateway URL uses `http://` on a non-loopback host (`localhost`, `*.localhost`, or loopback IPs) because join and node tokens travel in clear text. Always use `https://` for remote gateways. `sp join` trusts the host's system certificate store; supply a private CA with `SSL_CERT_FILE` or `SSL_CERT_DIR`.

## Limitations

- No built-in DNS-01 wildcard issuance (supply a wildcard PEM file via `--tls-preview-cert`/`--tls-preview-key`).
- HTTP/2 is not offered on the gateway listener due to HTTP/1.1 `Upgrade` tunnels and WebSockets.
- 🟡 ACME has not been run against a live ACME CA; automated tests cover mode resolution, host policy, redirect handling, file reload, cache permissions, and TLS with a self-signed CA.
