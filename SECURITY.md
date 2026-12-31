# Security

Report security vulnerabilities privately through GitHub's [private vulnerability reporting](https://github.com/Danutu89/safepit/security/advisories/new) (**Security** tab → **Report a vulnerability**). Do not open a public issue or pull request for a security bug.

This document defines Safepit's trust model, principals, security boundaries, and intended behavior. Read [docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md) and [docs/API.md](./docs/API.md) alongside the code before filing a report.

## Trust model

Safepit runs untrusted code inside isolated, NIC-less sandboxes (Firecracker microVMs in a jailer, or gVisor containers). A node daemon (`safepitd`) manages sandboxes on each host behind a control plane (`gateway`). Sandboxed code has no network card and cannot reach host or cluster networks. Its only way out is a host-side egress proxy that enforces a domain allowlist, blocks host, link-local, cloud metadata, and private addresses, and injects credentials outside the guest.

Security rests on four guarantees. Sandboxed code stays inside its isolation boundary. Credentials and internal networks stay unreachable from the guest. API key owners stay isolated from one another. Authentication and revocation hold across gateway, node, preview, and HA relay paths.

## Principals

| Principal | How it authenticates | Permissions |
| --- | --- | --- |
| **Operator** | Root or host account with access to `--data-dir`, `/etc/safepit/*.env`, the store, S3, and local CLI (`sp key`, `sp token`, `sp node`) | Trusted root of authority. Controls runtimes, secrets, quotas, TLS, and API keys. |
| **Holder of an admin token** | `Authorization: Bearer spa_…` on the address of `--admin-listen`, off by default | Everything the [admin API](./docs/ADMIN-API.md) has, for all owners: keys, secrets (write-only), nodes, and `/v1` in the place of any owner. No API key is one or becomes one, and none works on that address. Tokens are made only on the server. |
| **API key holder** | `Authorization: Bearer <key>` or `X-API-Key` on `/v1/...` and `/mcp/{id}` | Full control over sandboxes belonging to its owner (create, exec, files, fork, pause/resume, egress policy, preview URLs, destroy), within configured rate limits and per-owner quotas. Cannot view or act on another owner's sandboxes, and cannot use egress policies to reach node-host or metadata addresses. Approving an agent's [access request](./docs/API.md#blocked-hosts-and-access-requests) is a change of egress like any other: a key may approve exactly what it could add with `PATCH /v1/sandboxes/{id}/egress`. A key **with a policy** is narrower: it acts only on sandboxes it created, can't give them more egress than its policy allows, and is held to its own `max_concurrent`. |
| **Page in a browser** | A [browser token](./docs/ADMIN-API.md#browser-tokens) `spb_…`, as a WebSocket subprotocol or a bearer token, from an `Origin` in `--browser-origins` | One terminal, or one file to read or write, of one sandbox, once, within 30 seconds. The service with the admin token asks for it and takes it back, by an id of the person that Safepit only compares. |
| **Preview visitor** | HTTP or WebSocket request to `<port>-<id>.safepit.<domain>` | Reaches `127.0.0.1:<port>` inside that sandbox, except port 22. Public by URL unless `preview_auth: "token"` is set. |
| **Node (`safepitd`)** | Registers via `POST /internal/v1/nodes/register` and stores its random token in `<data-dir>/node-token` | Runs assigned sandboxes, sends heartbeats, and serves `/internal/v1/...` over direct HTTP or `safepit-tunnel`. Trusted for the sandboxes it hosts. |
| **Node of an owner** | The same, with a [join token of that owner](./docs/ADMIN-API.md#nodes-of-an-owner) | A machine of a customer, and as such not trusted beyond what that customer's own API keys allow. It gets only sandboxes of its owner, with the secrets they use in plain text, and is believed only about them. Nothing of another owner, no key of the server's snapshot store and no secret of the cluster reaches it. |
| **Code inside a sandbox** | Commands, processes, and files inside the guest | Untrusted. May use its own CPU, memory, and disk within runtime limits, listen on loopback for previews, and make outbound HTTP/HTTPS requests only as its egress policy allows. An agent over MCP may see which hosts its sandbox was refused and ask a human for access; no MCP tool, and no token bound to a sandbox, changes network access, credentials or limits, or shows the policy, a credential or a secret. |
| **Internet (unauthenticated)** | Connects to the gateway's public listener | Reaches `GET /healthz`, `GET /llms.txt` (how to use the server, with the names and sizes of its templates and its public URL), public preview URLs with a valid ID, and ACME HTTP-01 challenges when `--tls=acme`. Nothing else. |

Details on preview, node, and sandbox principals:

- Port 22 is blocked on previews because `sshd` would see every visitor as `127.0.0.1` and lock everyone out after failed logins. With `preview_auth: "public"` (default), the 80-bit random sandbox ID grants access. With `preview_auth: "token"`, visitors need a valid HMAC `?safepit_token=` or `safepit_preview` cookie tied to an active API key, and both are stripped before forwarding.
- An online node ID cannot be re-registered with a join token alone (`409`).
- Sandboxed code never sees proxy-injected egress credentials, other sandboxes, the host filesystem, or internal APIs. An [agent login](#intended-not-vulnerabilities) session is different and does enter the sandbox.

## What counts as a security finding

A valid vulnerability crosses one of these seven boundaries:

1. **Sandbox escape or cross-sandbox access.** Code inside a jailed Firecracker VM or gVisor container executes on the host or escapes its chroot, overlay, or root. Reading another sandbox's files or memory, or bypassing the NIC-less model to reach host or cluster networks, also counts.
2. **Egress policy or SSRF bypass.** Sandboxed code reaches a host outside `allow_domains` or defeats DNS pinning to reach a disallowed IP. Reaching loopback, link-local, cloud metadata, or the node's own interface addresses on Firecracker or gVisor also counts, even when `block_private` is `false`.
3. **Credential leakage or cleartext injection.** An egress credential enters the sandbox via env, filesystem, memory snapshot, or an error or response. Sending a credential over plain HTTP without `upgrade_https` or `allow_http: true`, or sending it to the wrong host (for example via redirect, `Host` header, or TLS SNI mismatch), also counts. So does reaching a credentialed host around injection (through an unintercepted tunnel, or with the sandbox's own key in stripped headers or query parameters). For `agent_auth` sessions: leaking the session to an unauthorized sandbox, another owner, an API response, or logs, intercepting its traffic, or persisting it outside the documented exceptions below.
4. **Authentication or tenant isolation bypass.** Reaching `/v1/...`, `/mcp/{id}`, `/internal/v1/...`, or the HA relay (Unix socket or `--relay-listen`) without valid credentials. An API key that opens anything of the admin API, or acting on another owner's sandbox, or a policy-restricted key acting on a sandbox it did not create, also counts. So do a node of an owner that gets anything of another owner, or changes what is recorded about them, hijacking an online node ID with a join token alone, accessing a `preview_auth: "token"` preview without a valid token or cookie, or forwarding `safepit_token` / `safepit_preview` into the sandbox.
5. **Revocation or limit bypass.** A revoked API key, admin token, join token, or node token authorizes new requests, including token previews or across HA replicas. Accepting an expired join token or a single-use one again, bypassing per-owner or per-key sandbox quotas or per-key rate limits, or letting a policy-restricted key widen egress or attach a disallowed named secret on create, fork, update, or the approval of an access request also counts. So does an access request taking effect without a human's approval: approved by an MCP tool or a token bound to a sandbox, or opening `*`, a private, loopback, link-local or metadata address.
6. **Secret exposure.** API keys, admin tokens, browser tokens, join tokens, node tokens, preview secrets, cluster secrets, S3 credentials, or egress credentials appear in logs, HTTP errors, or command-line arguments (`ps`). Storing them unencrypted or unhashed where encryption or hashing is documented also counts.
7. **Path traversal or client-side boundary crossing.** Guest file paths escape the sandbox root, or untrusted sandbox filenames escape the destination directory during `sp cp -r`. The CLI or SDKs sending an API key to another host or downgrading HTTPS to HTTP across a redirect also counts.

## Intended, not vulnerabilities

### Runtimes and host access

**The `local` runtime has no isolation.** It runs commands directly as host processes for macOS and Linux development and CI, and shares the host network (`EgressHostAccess` is enabled). On macOS, processes that start a new session or process group can survive destroy. On Linux, `--runtime=auto` refuses to select `local`.

**`--no-jailer` (`SAFEPIT_NO_JAILER=1`).** This flag turns off Firecracker's jailer (chroot, per-VM uid/gid, cgroup limits). A VMM breakout then runs as the node's user (root), and so do `e2fsck` and `resize2fs` when a sandbox's disk is made smaller: with the jailer they read that filesystem, which the sandbox wrote, as the jail's own user. Do not use it for untrusted code.

**Shared address layout across template snapshots.** Sandboxes restored from the same template snapshot share kernel KASLR and the guest-agent's address layout. Hostname, environment, tokens, and random state are unique per sandbox. The VM is the boundary, not guest KASLR (see [Template snapshots](./docs/ARCHITECTURE.md#template-snapshots)).

**Whoever has the key for template snapshots runs code in every sandbox.** With `--template-snapshots-trust` a node restores template snapshots from the S3 store if a listed key signed them. The holder of the private key (`--template-snapshots-sign`) can therefore put a program in every new sandbox of those nodes. Both flags are off by default; keep the key on one node. Getting a node to use a snapshot that no trusted key signed, with full access to the bucket, is a vulnerability. See [Shared template snapshots](./docs/ARCHITECTURE.md#shared-template-snapshots).

**Host, data directory, and log access.** `--data-dir` holds `cluster-secret`, `preview-secret`, `hibernate-key`, SQLite, encrypted hibernation records (`hibernated/*.rec`), encrypted exec histories (`history/*.rec`: commands and the end of their output) and records of running Firecracker sandboxes (`running/*.rec`, which also hold each sandbox's egress CA private key), the keys of snapshots in S3 (`snapshot-keys/*.key`, encrypted), and **unencrypted** VM/container snapshots (which hold guest memory and disk, never injected egress credentials). They rely on filesystem permissions (`0600`/`0700`). Snapshots of sandboxes in S3 are [encrypted and authenticated](./docs/CONFIGURATION.md#encrypted-snapshots): reading one with the whole bucket but no key, or getting a node to accept a changed one, is a vulnerability. Those written before this are not. The first `sp server` start logs an API key and every start logs the join command to stdout or journald. Anyone who can read `--data-dir`, `/etc/safepit/*.env`, the database, or service logs is outside the threat model.

### Network, previews, and egress

**Public preview URLs (`preview_auth: "public"`).** The default mode treats the 80-bit random sandbox ID as a capability URL. Anyone with the URL can access that port. Use `preview_auth: "token"` when URL secrecy is not enough.

**Links to a desktop.** A link from `POST /v1/sandboxes/{id}/desktop/stream` is a capability URL, and any site may show it in a frame: whoever has it watches the desktop, and controls it if it was made with `view_only: false`, until it expires or is revoked. A view-only viewer also receives the text copied on the desktop. Getting any input through a view-only link, or using a link after it was revoked, is a vulnerability.

**Browser tokens.** Who gets one is up to the service with the admin token, which has to check the person. `--browser-origins` keeps other pages out, not programs, which can send any `Origin`: against those there are only the secrecy of the token, its one use and its 30 seconds. While the database doesn't answer, terminals that are open stay open. Using a token twice, for another sandbox, action or file, from a page of another origin, or after its person was taken out, is a vulnerability, and so is a terminal that stays open more than a few seconds after that.

**`--tls-preview-acme` and Certificate Transparency logs.** This flag is off by default, logs a warning at startup, and applies only to live `preview_auth: "token"` sandboxes because CT logs publish hostnames containing sandbox IDs.

**Owner-chosen permissive policies.** An API key grants full shell access inside that owner's sandboxes. Several keys of one owner share its sandboxes and quota on purpose, except keys with a policy. Setting `allow_domains: ["*"]`, `block_private: false`, or `allow_http: true` on your own sandbox is allowed, while loopback, link-local, cloud metadata, and node interface addresses remain blocked on Firecracker and gVisor.

**Exfiltration to an allowed host.** `allow_domains` controls where a sandbox connects, not what it uploads. Allowing `github.com` or `api.github.com` lets code in the sandbox push readable data to any repository its token can access. Allow only needed hosts and keep sensitive data out of untrusted sandboxes.

**Cloud-NAT public IP of a node.** The egress proxy checks local network interfaces on each connection. A public IP mapped externally by cloud NAT does not appear on any local interface and must be blocked in the cloud firewall if sandboxes must not reach it.

**Credential masking limits.** The main defense for egress credentials is injecting them only on their configured hosts. Response masking is a second layer that scrubs raw, URL, JSON, HTML, and base64 forms from headers and bodies. Values shorter than 8 characters, or secrets transformed by a server (hex, reversed, hashed, split across fields), will pass through. Bind secrets only to hosts that do not echo them back.

**Cookies and request bodies on credentialed hosts.** The proxy strips common authentication headers and query parameters on credentialed hosts. It leaves cookies and request body fields alone.

### Agent logins (`agent_auth`), SSH, and git

**Sandboxed code can read an attached agent login.** This is `agent_auth` with a login of `sp agent login`; an [agent account](docs/API.md#agent-accounts) stays outside, and code in the sandbox can only use it. The vendor CLI needs its session file, so any process inside that sandbox can read, use, exfiltrate, or modify it. Modified sessions are saved back for the owner's future sandboxes. Any unrestricted key of the owner can start such a sandbox. Use a named secret instead for untrusted code.

**Memory traces of `agent_auth` in snapshots.** The node removes the session before hibernation and the guest-agent clears its own buffers. A memory snapshot can still retain traces from a running agent process, a `claude setup-token` in process environments, output printed via `exec` or a terminal (`cat ~/.codex/auth.json`), a write between removal and pause, or freed guest kernel pages. Replacing symlinks to `/run/safepit-auth` with regular files also writes the session to disk. Protect snapshots like `--data-dir`.

**`sp agent logout` does not revoke at the vendor.** It deletes the profile from the gateway and reachable sandboxes and lists unreachable ones. Copies taken earlier stay valid until revoked in the vendor account.

**SSH into a sandbox.** `sp tunnel` forwards only to `127.0.0.1:<port>` inside a sandbox the caller's API key may use. Nothing is published publicly and the sandbox stays NIC-less. The sandbox's `sshd` runs as `dev` and accepts key auth only for `dev`. Holding the `sp ssh-config` key and a valid API key grants shell access equivalent to `sp exec`. `~dev/.ssh/environment` mirrors `sp exec` env vars (proxy settings and secret placeholders, never `agent_auth` tokens) and is part of the sandbox disk in snapshots. `sp tunnel --listen` binds loopback only.

**Root's `git` trusts `/workspace` in `coding-agent`.** `/workspace` belongs to `dev` and is listed as a git `safe.directory` so `sp exec` (as root) can run git there. Because a repository can configure git commands (`core.fsmonitor`, hooks), code running as `dev` can trigger commands as root the next time root runs git directly in `/workspace` (reaching everything inside the sandbox, including `agent_auth`). The VM or gVisor boundary still holds, and subdirectories owned by `dev` below `/workspace` stay refused to root. When `dev` runs untrusted code, run git as `dev` (`sp exec --user dev`).

### Revocation, artifacts, and verification status

**In-flight streams after key revocation.** Revoking an API key immediately blocks new REST, MCP, and token-preview requests across all replicas. Already-open exec streams and WebSocket previews run until they close. Open TCP tunnels (`sp tunnel`, SSH) and viewers of a [desktop link](./docs/API.md#links-to-a-desktop) are the exception: they recheck the key every 30 s and close once revoked.

**S3 `UNSIGNED-PAYLOAD` and release checksums.** S3 uploads use `UNSIGNED-PAYLOAD`, so S3 endpoints must use `https://`. `SHA256SUMS` catches transfer corruption, not a compromised download server. Releases on GitHub also have build attestations (see [Verify a release](./docs/DEVELOPMENT.md#verify-a-release)).

**Signed releases.** The release workflow signs `SHA256SUMS` with an Ed25519 key, in `SHA256SUMS.sig` ([Signing releases](./docs/DEVELOPMENT.md#signing-releases)). `sp upgrade` and `sp server upgrade` know the public keys of their build (`internal/release/keys.go`). A build with keys refuses a release that is not signed, or that none of its keys signed. A build without keys checks only the checksums, and says so: ⬜ no key exists yet, so every build so far is one of those. Exceptions, on purpose:

- A release directory on this machine (`file://`, or `sp server upgrade --from DIR`) without `SHA256SUMS.sig` is taken as the operator's own build, with a note. A wrong signature is refused there too. Whoever can write such a directory and make root use it can replace `sp` itself.
- `install.sh`, `install-cli.sh` and `selfhost.sh` check checksums only. The first `sp` with a key on a machine is trusted as before; the upgrades after it are checked.
- `make release` and `make selfhost` don't sign: the key is only in the release workflow.

**Documented pre-production gaps.** Items marked `🟡` or `⬜` in [docs/ROADMAP.md](./docs/ROADMAP.md) (such as bare-metal KVM hosts, gVisor on a physical x86_64 machine, and k3s deployment) are known unverified gaps. Bugs found there are welcome, but the lack of prior testing is already documented.

## Where enforcement lives

| Area | Files |
| --- | --- |
| API key auth, owner isolation, public routes | [`internal/gateway/gateway.go`](./internal/gateway/gateway.go) |
| API key policies, egress ceiling, sealed credentials and secrets | [`internal/gateway/policy.go`](./internal/gateway/policy.go), [`internal/gateway/secrets.go`](./internal/gateway/secrets.go), [`internal/gateway/attach.go`](./internal/gateway/attach.go), [`internal/egress/covers.go`](./internal/egress/covers.go) |
| Agent logins (`agent_auth`), encryption, leases, pre-snapshot removal | [`internal/gateway/auth_profiles.go`](./internal/gateway/auth_profiles.go), [`internal/store/auth_profiles.go`](./internal/store/auth_profiles.go), [`internal/node/auth.go`](./internal/node/auth.go), [`internal/guest/auth.go`](./internal/guest/auth.go), [`internal/authbundle`](./internal/authbundle) |
| Preview HMAC tokens, cookies, stripping `safepit_token` and `safepit_preview` | [`internal/gateway/preview.go`](./internal/gateway/preview.go) |
| Browser tokens: origins, single use, what a page gets of a sandbox's answer, closing what is open | [`internal/gateway/browser_token.go`](./internal/gateway/browser_token.go), [`internal/store/browser_tokens.go`](./internal/store/browser_tokens.go) |
| Links to a desktop: tokens, revocation, and the filter of view-only viewers | [`internal/gateway/desktop_stream.go`](./internal/gateway/desktop_stream.go), [`internal/gateway/rfb.go`](./internal/gateway/rfb.go) |
| Rate limits and per-owner quotas | [`internal/gateway/ratelimit.go`](./internal/gateway/ratelimit.go), [`internal/gateway/quota.go`](./internal/gateway/quota.go), [`internal/store/sql_coordination.go`](./internal/store/sql_coordination.go) |
| MCP endpoints (`/mcp`, `/mcp/{id}`) | [`internal/gateway/mcp.go`](./internal/gateway/mcp.go) |
| Node registration, join/node tokens, rotation, revocation | [`internal/gateway/nodes.go`](./internal/gateway/nodes.go), [`internal/store/sql_joins.go`](./internal/store/sql_joins.go), [`internal/store/node_tokens.go`](./internal/store/node_tokens.go), [`internal/node/join.go`](./internal/node/join.go), [`internal/node/tokenfile.go`](./internal/node/tokenfile.go) |
| Nodes of an owner: which side a sandbox runs on, and triggers that refuse one on another's node | [`internal/gateway/own_nodes.go`](./internal/gateway/own_nodes.go), [`internal/gateway/scheduler.go`](./internal/gateway/scheduler.go), [`internal/store/own_nodes.go`](./internal/store/own_nodes.go) |
| HA replica relay auth and encrypted token storage | [`internal/gateway/cluster.go`](./internal/gateway/cluster.go), [`internal/gateway/relay.go`](./internal/gateway/relay.go), [`internal/cluster/relay.go`](./internal/cluster/relay.go), [`internal/cluster/codec.go`](./internal/cluster/codec.go) |
| TLS mode selection, ACME host policy, cert hot-reload | [`internal/app/tls.go`](./internal/app/tls.go) |
| Egress allowlist, injection, HTTPS enforcement, TLS interception, IP blocking, DNS pinning, masking | [`internal/egress/proxy.go`](./internal/egress/proxy.go), [`internal/egress/inject.go`](./internal/egress/inject.go), [`internal/egress/addr.go`](./internal/egress/addr.go), [`internal/egress/ca.go`](./internal/egress/ca.go), [`internal/egress/limit.go`](./internal/egress/limit.go), [`internal/egress/mask.go`](./internal/egress/mask.go) |
| Runtime selection (`auto` fail-closed on Linux, jailer), Firecracker, gVisor | [`internal/runtime/detect.go`](./internal/runtime/detect.go), [`internal/runtime/firecracker.go`](./internal/runtime/firecracker.go), [`internal/runtime/gvisor.go`](./internal/runtime/gvisor.go) |
| Hibernation record encryption (`AES-256-GCM`) | [`internal/node/hibernate_store.go`](./internal/node/hibernate_store.go) |
| Guest file root confinement and body limits | [`internal/guest/server.go`](./internal/guest/server.go) |
| CLI `sp cp` path validation (`os.Root`) and redirect credential stripping | [`cmd/sp/cmd_cp.go`](./cmd/sp/cmd_cp.go), [`internal/client/client.go`](./internal/client/client.go) |

## Auditing and triage notes

- State the precondition and the principal first (for example, "an unauthenticated caller on the gateway port" vs. "code inside a jailed Firecracker sandbox").
- Check against `main` and trace guards in callers before filing; gateway, store, or egress checks often block what an inner helper appears to accept.
- Prove a finding with a minimal failing test at the lowest reproducing layer against a temporary data directory, never against a live server.
- When a boundary in this document changes, update `SECURITY.md` and the matching doc in `docs/` in the same pull request.
