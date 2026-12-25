# `android-apksim` template

Starter spec for running unmodified Android APKs inside a Safepit sandbox without an Android emulator, nested KVM inside the guest, or a GPU. No `Dockerfile` exists yet; build and register a custom image before using it.

## Intended stack

| Component | Details |
| --- | --- |
| Base image | `debian:bookworm-slim` with static `/sbin/guest-agent` |
| Android runtime | [`aglose/apksim`](https://github.com/aglose/apksim) (Apache 2.0), runs APKs directly without an emulator VM |
| Tooling | `adb` (Android platform-tools) and `apksim serve` for browser previews |
| Footprint | ~130–250 MB RAM and sub-second startup target, no GPU needed |

## Intended usage

1. Upload or build an APK inside the sandbox, run it under `apksim`, and use `adb` via `exec` to inspect UI trees, send input, and collect screenshots or logs.
2. Start `apksim serve` via `exec` (`background: true`, for example on port `8080`) and call `get_preview_url(port=8080)`. Open `<port>-<id>.safepit.<domain>` in a browser (set `preview_auth: "token"` to gate access).
3. Network traffic follows the sandbox's NIC-less egress policy (deny-all by default, or allowlisted to a staging API).

## Limits

- `templates/android-apksim/Dockerfile` does not exist yet, and `android-apksim` is not seeded in the gateway `templates` table.
- No Google Play Services. Apps or flows depending on GMS, Play Billing, Play Integrity, or GMS-backed Firebase will not work.
- Not a replacement for a real device. `apksim` does not reproduce OEM behavior, mobile GPUs or shaders, camera/BLE/NFC/sensors, or full Android kernel/HAL semantics; test releases on real phones.
- Check `aglose/apksim`'s supported Linux architectures and your APK's native ABIs (`arm64-v8a` vs `x86_64`).

## How to build it

Add `templates/android-apksim/Dockerfile` installing `/sbin/guest-agent`, `apksim`, and `adb`, then build it with `make rootfs ARCH=amd64 TEMPLATE=android-apksim` (or `FORMAT=tar` for gVisor). Copy the output to each node and insert a row in the gateway `templates` table ([templates/README.md](../README.md#building-a-rootfs)).

## Status

⬜ Starter spec only. Not built or verified on Firecracker KVM or gVisor; the ~130–250 MB RAM and sub-second startup figures are `apksim`'s own profile and have not been measured inside Safepit on KVM.
