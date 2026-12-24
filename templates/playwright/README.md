# `playwright` template

Headless browser automation and screenshot capture for QA, UI verification, and web-testing agents.

## Intended stack

- `debian:bookworm-slim` base with `/sbin/guest-agent`
- Node.js (LTS) and/or Python 3
- Playwright with pre-installed Chromium (and its required Linux shared libraries: `libnss3`, `libatk1.0-0`, `libgbm1`, `libasound2`, fonts, etc.) so sandboxes do not download browser binaries at runtime

## How agents use it

1. **Test a local dev server inside the sandbox:** start the app with `exec` (`background: true`), run Playwright against `http://127.0.0.1:<port>`, capture screenshots or traces to disk, and inspect them via `read_file` or `sp cp`. Optionally call `get_preview_url` to let a human open the same running app in their browser.
2. **Test a remote staging environment:** keep egress locked to the staging domain(s) (see [examples/README.md](../../examples/README.md#3-playwright-qa)) and point Playwright at the sandbox's `HTTP_PROXY` / `HTTPS_PROXY` (`http://127.0.0.1:3128`).

## Resource and proxy notes

- **Memory:** Chromium needs more than the `512` MiB default. Start with `1024`–`2048` MiB RAM (`memory_mib`) depending on page complexity and tab count.
- **Shared memory (`/dev/shm`):** in small microVMs or containers where `/dev/shm` is tight, pass `--disable-dev-shm-usage` in Chromium launch args or size tmpfs accordingly.
- **TLS interception:** when a target host has a credential, the guest agent installs the per-sandbox CA into the system trust store and `/etc/safepit/ca.pem`. Chromium uses NSS (`certutil` / system trust) on Linux — verify CA trust or pass `ignoreHTTPSErrors` only for controlled test targets when testing intercepted hosts.

## Verification status

- ⬜ **Starter spec only.** The `playwright` rootfs image has not yet been built or verified on Firecracker KVM or gVisor (`runsc`).
