# TLS

Use this page to turn on HTTPS in `sp server` with certificate files or Let's Encrypt. It also covers preview certificates and running plain HTTP behind a reverse proxy.

**Use your own certificate files:**

```bash
sp server --tls=files --tls-cert /etc/safepit/api.crt --tls-key /etc/safepit/api.key \
  --listen :8443 --public-url https://safepit.example.com --domain example.com
```

**Use Let's Encrypt (ACME):**

```bash
sp server --tls=acme --domain example.com --acme-email ops@example.com
```

## Modes and flags

By default, `--tls` is `auto`. The server picks the mode using this table:

| Condition | Mode chosen |
| --- | --- |
| `--tls-cert` or `--tls-key` is set | `files` (both flags are required) |
| `--domain` is a public domain and you did not set `--listen` or `--public-url` | `acme` |
| Everything else (`make dev`, `localhost`, systemd units, behind a reverse proxy) | `off` (plain HTTP) |

A `--domain` counts as a public domain when it has at least two labels of letters, digits, and hyphens. It cannot be an IP address, `localhost`, or a name under `.localhost`, `.local`, or `.internal`. Spaces around it and a trailing dot are ignored.

| Flag | Default | Meaning |
| --- | --- | --- |
| `--tls` | `auto` | `auto`, `acme`, `files`, or `off` |
| `--tls-cert`, `--tls-key` | empty | API certificate and private key PEM files (`files` mode) |
| `--tls-preview-cert`, `--tls-preview-key` | empty | Wildcard certificate and key PEM for `<port>-<id>.safepit.<domain>` previews |
| `--tls-preview-acme` | off | Issue one ACME certificate per preview host (`acme` mode; opt-in) |
| `--acme-email` | empty | Email address for ACME account registration |
| `--acme-directory` | empty (Let's Encrypt prod) | Custom ACME directory URL, such as Let's Encrypt staging |

Good to know:

- The server requires TLS 1.2 or newer and speaks HTTP/1.1 only. HTTP/2 is off because worker tunnels and WebSocket previews use HTTP/1.1 `Upgrade`.
- `--reuse-port` works with TLS, and graceful shutdown drains both the HTTPS listener and the ACME port 80 listener.
- In combined mode (`--role=all`), the local node talks to the gateway in process, so certificate reloads do not interrupt it.

## Certificate files (`--tls=files`)

`sp server` loads `--tls-cert` and `--tls-key` at startup and reloads them automatically when either file changes. If a replacement file is invalid, the server logs a warning, keeps using the last valid certificate, and tries again on the next connection.

If you also pass `--tls-preview-cert` and `--tls-preview-key` (a wildcard for `*.safepit.<domain>`), the server serves that pair for `<port>-<id>.safepit.<domain>` preview hosts and the API pair for everything else. Without a preview pair, the API certificate is used for previews too.

## Let's Encrypt (`--tls=acme`)

In ACME mode, the gateway listens on `:443` and `:80`. Port `80` answers Let's Encrypt HTTP-01 challenges and redirects all other requests to `https://<host><path>` (`301`).

The API hostname comes from `--public-url` if set, or defaults to `safepit.<domain>` (with public URL `https://safepit.<domain>`). Certificates are cached in `<data-dir>/acme` (`0700`). HA replicas sharing `--data-dir` share that cache without requesting duplicate certificates.

### Preview certificates

Standard ACME HTTP-01 challenges cannot issue a wildcard certificate for `*.safepit.<domain>`. You have two options:

1. **Wildcard certificate file (recommended):** Get a wildcard certificate from your DNS provider or with `certbot --dns-…`, and pass `--tls-preview-cert` and `--tls-preview-key`. It hot-reloads alongside the ACME API certificate.
2. **One ACME certificate per preview (`--tls-preview-acme`):** Off by default. Issuing a certificate per preview publishes the sandbox id in public Certificate Transparency logs. For `public` previews, that id is the only secret in the URL. Because of that, the server allows per-host ACME certificates only for live sandboxes (`creating`, `running`, `paused`, or `hibernated`) with `preview_auth: "token"`. Public previews and unknown or deleted sandboxes fail the TLS handshake.

If you run `acme` mode without a preview certificate, the server logs a startup warning that previews will not get HTTPS certificates. With `--tls-preview-acme`, it logs a warning that sandbox ids appear in public Certificate Transparency logs.

### Let's Encrypt rate limits

Check current limits at <https://letsencrypt.org/docs/rate-limits/>. The main limits to keep in mind are:

- 50 new certificates per registered domain per 7 days (per-host `--tls-preview-acme` certificates count toward this limit)
- 5 duplicate certificates per week
- 300 new orders per 3 hours per account
- 5 failed validations per account per hostname per hour

Use `--acme-directory` with Let's Encrypt staging while testing. Use a wildcard preview certificate in production so previews do not burn through your ACME quota.

## Worker nodes over plain HTTP

`sp join` (and `--role=node`) logs a warning if the gateway URL uses `http://` on a non-loopback host (`localhost`, `*.localhost`, or loopback IPs). Over plain HTTP, join and node tokens travel in clear text, so always use `https://` for remote gateways.

`sp join` uses your host's system certificate store. To trust a private CA, set `SSL_CERT_FILE` or `SSL_CERT_DIR`.

## Limitations

- Automatic DNS-01 issuance for wildcard preview certificates is not built in. Use a certificate file with `--tls-preview-cert` and `--tls-preview-key`.
- HTTP/2 is intentionally disabled on the gateway listener so HTTP/1.1 `Upgrade` works for node tunnels and WebSocket previews.
- 🟡 ACME has been tested against Pebble, the test server of Let's Encrypt (`scripts/test-acme.sh`), not yet against Let's Encrypt itself. Automated tests cover mode selection, host policy, port 80 redirects, file reloads, cache permissions, and TLS with a self-signed CA.

## Details

- Mode selection is implemented in `app.ResolveTLSMode`.
- ACME certificates are managed with `golang.org/x/crypto/acme/autocert`, advertising `http/1.1` and `acme-tls/1` (for TLS-ALPN-01).
- File reloads check file modification time and size before reading the PEM files again.
