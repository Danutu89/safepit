# `android-apksim` template

Run unmodified Android APKs inside a Safepit sandbox without an Android emulator, nested virtualization inside the guest, or a GPU.

## Intended stack

- `debian:bookworm-slim` base with `/sbin/guest-agent`
- [`aglose/apksim`](https://github.com/aglose/apksim) (Apache 2.0) — lightweight Android runtime that executes APKs directly without booting a full Android emulator VM
- `adb` (Android platform-tools) for installing APKs, inspecting UI trees, sending input events, and reading logs
- `apksim serve` for browser-accessible interactive previews of running APKs

## Why `apksim` instead of an Android emulator

A standard Android emulator inside a sandbox requires nested KVM inside the guest, gigabytes of RAM per instance, and a long boot cycle. `apksim` runs with roughly **130–250 MB RAM** and targets **sub-second startup** with no GPU required, making it practical for AI agents to build, install, inspect, and test Android APKs on ordinary Linux VPS nodes.

## How it works with Safepit

- **Build + test loop:** an agent uploads or builds an APK inside the sandbox, runs it under `apksim`, drives flows and captures screenshots or logs via `adb` through `exec`.
- **Interactive preview URL:** start `apksim serve` in the background (`exec` with `background: true`, e.g. on port `8080`), then call `get_preview_url(port=8080)`. Safepit exposes it at `<port>-<id>.safepit.<domain>` (with `preview_auth: "token"` if you want access gated) so a reviewer can interact with the running app directly in a browser.
- **Network isolation:** the APK inherits the sandbox's NIC-less egress policy — deny-all by default, or allowlisted to a staging API domain only.

## Honest limitations

- **No Google Play Services.** Apps or flows that depend on GMS, Play Billing, Play Integrity, or Play-Services-backed Firebase features will not work.
- **Not a replacement for a real Android device.** Do not treat `apksim` as final release sign-off. It does not reproduce OEM-specific behavior, real mobile GPUs/shaders, camera/BLE/NFC/sensor hardware, or full Android kernel/HAL semantics. Use it for fast agent iteration, smoke checks, and UI/API testing; still test releases on real phones.
- **Architecture alignment:** check `aglose/apksim`'s supported Linux architectures and native library (ABI) constraints for the APKs you test (`arm64-v8a` vs `x86_64`).

## Verification status

- ⬜ **Starter spec only.** The `android-apksim` rootfs image has not yet been built or verified inside a Firecracker KVM or gVisor sandbox. The ~130–250 MB RAM and sub-second startup figures describe `apksim`'s footprint profile and have not been benchmarked inside Safepit on KVM yet.
