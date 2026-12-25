# `android-apksim` template

Starter spec for running unmodified Android APKs inside a Safepit sandbox without an Android emulator, nested KVM inside the guest, or a GPU. No `Dockerfile` exists yet; build and register a custom image before using it.

## Intended stack

| Component | Details |
| --- | --- |
| Base image | `debian:bookworm-slim` with static `/sbin/guest-agent` |
| Android runtime | [`aglose/apksim`](https://github.com/aglose/apksim) (Apache 2.0) — executes APKs directly without booting a full Android emulator VM |
| Tooling | `adb` (Android platform-tools) to install APKs, inspect UI trees, send input, and read logs; `apksim serve` for browser-accessible interactive previews |
| Footprint | `apksim` targets ~130–250 MB RAM and sub-second startup with no GPU (not yet benchmarked inside Safepit) |

## Intended usage

1. **Build and test loop:** upload or build an APK in the sandbox, run it under `apksim`, and drive UI checks or collect screenshots and logs with `adb` through `exec`.
2. **Interactive browser preview:** start `apksim serve` with `exec` (`background: true`, for example on port `8080`), then call `get_preview_url(port=8080)` to open `<port>-<id>.safepit.<domain>` (set `preview_auth: "token"` to gate access).
3. **Network isolation:** the APK follows the sandbox's NIC-less egress policy — deny-all by default, or allowlisted to a staging API domain.

## Limits

- **Not built yet:** `templates/android-apksim/Dockerfile` does not exist yet, and `android-apksim` is not seeded in the gateway `templates` table.
- **No Google Play Services:** apps or flows requiring GMS, Play Billing, Play Integrity, or GMS-backed Firebase features will not work.
- **Not a replacement for a real device:** `apksim` does not reproduce OEM behavior, mobile GPUs or shaders, camera/BLE/NFC/sensor hardware, or full Android kernel/HAL semantics. Use it for smoke checks and UI iteration, and test releases on real phones.
- **Architecture and ABI match:** verify `aglose/apksim`'s supported Linux architectures and your APK's native libraries (`arm64-v8a` vs `x86_64`).

## How to build it

Add `templates/android-apksim/Dockerfile` installing `/sbin/guest-agent`, `apksim`, and `adb`, build it with `make rootfs ARCH=amd64 TEMPLATE=android-apksim` (or `FORMAT=tar` for gVisor), copy it to each node, and insert a row in the gateway `templates` table ([templates/README.md](../README.md#building-a-rootfs)).

## Verification status

- ⬜ **Starter spec only.** Not built or verified inside a Firecracker KVM or gVisor sandbox. The ~130–250 MB RAM and sub-second startup numbers come from `apksim`'s own profile and have not been measured inside Safepit on KVM.
