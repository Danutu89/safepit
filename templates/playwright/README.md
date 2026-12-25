# `playwright` template

Starter spec for headless Chromium and Playwright QA sandboxes. No `Dockerfile` exists yet; build and register a custom image before using it.

## Intended stack

| Component | Details |
| --- | --- |
| Base image | `debian:bookworm-slim` with static `/sbin/guest-agent` |
| Runtimes | Node.js (LTS) and/or Python 3 |
| Browser | Playwright with pre-installed Chromium and Linux shared libraries (`libnss3`, `libatk1.0-0`, `libgbm1`, `libasound2`, fonts) |
| Recommended size | `1024`–`2048` MiB RAM (`memory_mib`); the `512` MiB default is too small for Chromium |

Pre-installing Chromium avoids downloading browser binaries at runtime.

## Intended usage

1. To test a local app inside the sandbox, start the dev server via `exec` (`background: true`) and point Playwright at `http://127.0.0.1:<port>`. Fetch screenshots or traces with `read_file` or `sp cp`, or call `get_preview_url` to view the app in your browser.
2. To test a remote staging environment, lock egress to your staging domains ([examples/README.md](../../examples/README.md#playwright-against-staging)). Point Playwright at `HTTP_PROXY` and `HTTPS_PROXY` (`http://127.0.0.1:3128`).

## Limits and proxy notes

- `templates/playwright/Dockerfile` does not exist yet, and `playwright` is not seeded in the gateway `templates` table.
- In small microVMs or containers where `/dev/shm` is tight, pass `--disable-dev-shm-usage` to Chromium or increase `tmpfs` size.
- For hosts with proxy-injected credentials, the guest agent writes the per-sandbox CA to `/etc/safepit/ca.pem` and the system trust store. Chromium reads NSS (`certutil` / system trust) on Linux, so configure NSS trust or pass `ignoreHTTPSErrors` only for controlled test targets.

## How to build it

Add `templates/playwright/Dockerfile` installing `/sbin/guest-agent` and Playwright Chromium, then build it with `make rootfs ARCH=amd64 TEMPLATE=playwright` (or `FORMAT=tar` for gVisor). Copy the output to each node and insert a row in the gateway `templates` table ([templates/README.md](../README.md#building-a-rootfs)).

## Status

⬜ Starter spec only. Not built or verified on Firecracker KVM or gVisor (`runsc`).
