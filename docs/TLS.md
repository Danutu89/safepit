# TLS

The gateway serves HTTPS itself by default when it can, and stays on plain
HTTP behind a TLS-terminating proxy or in `make dev`.

## Modes: `--tls=auto|acme|files|off`

`--tls` defaults to `auto`:

| Condition | Mode |
| --------- | ---- |
| `--tls-cert` and/or `--tls-key` is set | `files` (both are then required) |
| `--domain` is a real DNS domain and neither `--listen` nor `--public-url` was given explicitly | `acme` |
| otherwise (dev, `localhost`, explicit `--listen`/`--public-url`, k3s behind Traefik) | `off` |

The decision is a pure function (`app.ResolveTLSMode`) with a table test.
Existing installs that pass `--listen`/`--public-url` (README production
example, k3s manifests) and `make dev` keep working on plain HTTP exactly as
before.

`--domain` is read without spaces around it, without a final dot and in lower
case. It counts as a real DNS domain when it is not an IP address, `localhost`
or a name under `.localhost`, `.local` or `.internal`, and has at least two
labels of letters, digits and hyphens.

Flags (all on `sp server`):

| Flag | Default | Meaning |
| ---- | ------- | ------- |
| `--tls` | `auto` | `auto`, `acme`, `files` or `off` |
| `--tls-cert`, `--tls-key` | empty | `files`: certificate and private key PEM, hot-reloaded |
| `--tls-preview-cert`, `--tls-preview-key` | empty | wildcard certificate for `<port>-<id>.safepit.<domain>` previews, hot-reloaded |
| `--tls-preview-acme` | off | `acme`: issue per-host preview certificates (opt-in, see below) |
| `--acme-email` | empty | ACME account email |
| `--acme-directory` | empty (Let's Encrypt production) | e.g. the Let's Encrypt staging directory URL |

TLS 1.2 is the minimum. The server negotiates **HTTP/1.1 only** (plus
`acme-tls/1` for TLS-ALPN-01 challenges in `acme` mode): the node tunnel and
WebSocket previews use HTTP/1.1 `Upgrade`, which an HTTP/2 connection does not
carry. SSE, REST and MCP work unchanged over HTTP/1.1. `--reuse-port` applies
to the TLS listener as before; graceful shutdown drains both the HTTPS server
and the ACME HTTP listener.

Role `all`: the node in the same process reaches its gateway over a private
in-process connection, not over the listener. It needs no certificate, so any
certificate works, `acme` mode works before the first one is issued, and a
reload does not disturb the node.

## Files mode

```bash
sp server --tls=files --tls-cert /etc/safepit/api.crt --tls-key /etc/safepit/api.key \
  --listen :8443 --public-url https://safepit.example.com --domain example.com
```

The certificate pair is loaded at startup and reloaded when either file's
mtime/size changes. If the new pair is invalid, the last valid certificate
stays in service and a warning is logged; the reload is retried on the next
handshake.

`--tls-preview-cert`/`--tls-preview-key` (a wildcard for
`*.safepit.<domain>`) select the preview certificate by SNI for
`<port>-<id>.safepit.<domain>` hosts; every other host uses the API certificate.
With no preview certificate the API certificate is used for preview hosts too
(for example one wildcard certificate covering both).

## ACME mode

```bash
sp server --tls=acme --domain example.com --acme-email ops@example.com
```

- The gateway listens on `:443` and on `:80`. Port 80 answers HTTP-01
  challenges and redirects every other request to `https://<host><path>`
  (301).
- The API host is the host of `--public-url` when set, otherwise
  `safepit.<domain>`; the public URL becomes `https://<that host>`. The module
  `golang.org/x/crypto/acme/autocert` obtains and renews the API certificate.
- Certificates are cached in `<data-dir>/acme` (mode `0700`). HA replicas
  sharing `--data-dir` share the cache, so a certificate issued by one replica
  is used by the others (Let's Encrypt rate limits count issuance, not cache
  reads).
- `--acme-directory` points the client at staging (useful for trying the
  setup without hitting production limits); `--acme-email` is passed to the
  ACME account registration.

### Preview hosts and certificates

Preview hosts are `<port>-<id>.safepit.<domain>`. A wildcard `*.safepit.<domain>`
cannot be issued with HTTP-01 (or TLS-ALPN-01), so there are two options:

1. **Wildcard file** (recommended): mount a wildcard certificate (from your
   DNS provider or `certbot --dns-…`) and pass
   `--tls-preview-cert`/`--tls-preview-key`. It is hot-reloaded like the API
   certificate and served for preview hosts next to the ACME API certificate.
2. **Per-host ACME certificates** (`--tls-preview-acme`, default **off**):
   autocert issues one certificate per preview host. This publishes the
   sandbox id in public Certificate Transparency logs, and for `public`
   previews that id is the only secret in the URL. Therefore it is opt-in,
   and the ACME host policy allows a preview host only when the sandbox
   exists, is live (`creating`, `running`, `paused` or `hibernated`) and has
   `preview_auth: "token"`. Public previews and unknown/deleted sandboxes are
   refused at handshake time.

Without a preview certificate configured, `acme` mode logs one clear warning
at startup (previews will not get a certificate). With `--tls-preview-acme`
it logs a warning that sandbox ids are published in CT logs instead.

### Let's Encrypt rate limits

Check the current limits at <https://letsencrypt.org/docs/rate-limits/>;
the ones that matter here are (at the time of writing):

- 50 new certificates per registered domain per 7 days (preview per-host
  certificates count against this and can hit it quickly if many token
  previews are created); the 5 duplicate certificates per week limit;
  300 new orders per 3 hours per account; 5 failed validations per account
  per hostname per hour.

Use the Let's Encrypt staging directory via `--acme-directory` when testing,
and prefer the wildcard preview certificate in production so preview
sandboxes do not consume ACME issuance quota.

## Node join over plain HTTP

`sp join` (and the node role) logs a warning when the gateway URL is
`http://` and the host is not loopback (`localhost`, `*.localhost`, loopback
IPs): the join token and node token travel in clear. Use `https://` for every
non-local gateway. `sp join` verifies the gateway certificate with the host's
trust store, so a private CA can be supplied with `SSL_CERT_FILE` /
`SSL_CERT_DIR`.

## What is not done

- No automatic DNS-01 issuance for the wildcard preview certificate (use a
  file certificate).
- HTTP/2 is intentionally not offered on the gateway listener because of
  the Upgrade-based tunnel/WebSocket previews.
- ACME issuance has not been exercised against a real ACME server in the
  test suite; tests cover the mode decision, host policy, redirect handler,
  file reload, cache permissions and TLS with a self-signed CA.
