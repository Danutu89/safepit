# `playwright` template

Starter spec for headless Chromium and Playwright QA sandboxes. No `Dockerfile` exists yet; build and register a custom image before using it.

## Intended stack

| Component | Details |
| --- | --- |
| Base image | `debian:bookworm-slim` with static `/sbin/guest-agent` |
| Runtimes | Node.js (LTS) and/or Python 3 |
| Browser | Playwright with pre-installed Chromium and Linux shared libraries (`libnss3`, `libatk1.0-0`, `libgbm1`, `libasound2`, fonts) so sandboxes do not download browsers at runtime |
| Recommended size | `1024`–`2048` MiB RAM (`memory_mib`); the `512` MiB default is too small for Chromium |

## Intended usage

1. **Test a local app inside the sandbox:** start the dev server via `exec` with `background: true`, run Playwright against `http://127.0.0.1:<port>`, and inspect screenshots or traces with `read_file` or `sp cp`. Call `get_preview_url` to view the running app in your own browser.
2. **Test a remote staging environment:** lock egress to your staging domains ([examples/README.md](../../examples/README.md#playwright-against-staging)) and point Playwright at the sandbox's `HTTP_PROXY` and `HTTPS_PROXY` (`http://127.0.0.1:3128`).

## Limits and proxy notes

- **Not built yet:** `templates/playwright/Dockerfile` does not exist yet, and `playwright` is not seeded in the gateway `templates` table.
- **Shared memory (`/dev/shm`):** in small microVMs or containers, pass `--disable-dev-shm-usage` to Chromium or size `tmpfs` accordingly.
- **TLS interception:** for hosts with proxy-injected credentials, the guest agent writes the per-sandbox CA to `/etc/safepit/ca.pem` and the system trust store. Chromium reads NSS (`certutil` / system trust) on Linux — configure NSS trust or pass `ignoreHTTPSErrors` only for controlled test targets.

## How to build it

Add `templates/playwright/Dockerfile` installing `/sbin/guest-agent` and Playwright Chromium, build it with `make rootfs ARCH=amd64 TEMPLATE=playwright` (or `FORMAT=tar` for gVisor), copy it to each node, and add a row to the gateway `templates` table ([templates/README.md](../README.md#building-a-rootfs)).

## Verification status

- ⬜ **Starter spec only.** Not built or verified on Firecracker KVM or gVisor (`runsc`).
