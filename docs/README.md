# `quickshare-cli` Documentation

`quickshare-cli` (`quickshare`, `v1.1.0`) is a cross-platform Linux command-line client and interactive terminal UI (TUI) for Google **Quick Share** (Nearby Share), compatible with Android phones/tablets, Windows 11 Quick Share, and Linux peers over Wi-Fi LAN and off-LAN BLE + Wi-Fi Hotspot / Wi-Fi Direct. It is powered by the Rust [`open-quickshare`](https://github.com/ignotusbucius/open-quickshare) core engine (`rqs_lib` in [`core_lib/`](../core_lib/)).

## Documentation Index

| Document | Contents |
| --- | --- |
| [Architecture & How It Works](./architecture.md) | Dual-crate architecture (`cli` + `core_lib`), `RQS` supervisor lifecycle, discovery & transfer sequence flows, radio airtime arbitration (`BleScanSuppressor`), Bandwidth Upgrade Negotiation (`BWU`), `BwuRouter` port `45333` multiplexing, and `nmcli` hotspot/Direct bridging. |
| [Wire Protocol & BLE/mDNS Internals](./protocol-details.md) | Exact byte-by-byte layouts for mDNS TXT records, `0xFEF3` extended/fast/header advertisements, MurmurHash3 Bloom filters, BlueZ GATT Slot-0/Weave, LE L2CAP CoC dialects, UKEY2 + AES-256-CBC/HMAC-SHA256 cryptography, and `TransferState` transitions. |
| [Tools, Crates & Build/Packaging Stack](./tools-and-stack.md) | Complete toolchain (`rustc` edition `2024`, `protoc`, `prost-build`), all workspace crates and feature flags, Linux daemons/utilities (`bluez`, `dbus`, `nmcli`, `dnsmasq`, `iw`, `ufw`), and GitHub Actions packaging pipelines (`.deb`, APT `gh-pages`, `.rpm`, `.pkg.tar.zst`, AUR, `.AppImage`). |
| [Usage, Configuration & Troubleshooting](./usage-and-config.md) | Interactive TUI keyboard/mouse shortcuts, full CLI reference (`receive`, `discover`, `send`, `config`, `version`), `~/.config/quickshare/config.json` schema, `PACKET_*` / `RUST_LOG` environment variables, firewall rules, and live diagnostics. |

## Repository Structure

```text
quickshare-cli/
├── Cargo.toml                        # Workspace root (`core_lib`, `cli`; release LTO=true, opt-level=3)
├── cli/
│   ├── Cargo.toml                    # `quickshare` v1.1.0 binary crate
│   └── src/
│       ├── main.rs                   # `clap` CLI, interactive TUI state machine, env isolation, stdout progress
│       ├── tui.rs                    # `crossterm` raw-mode alternate-screen TUI (menus, file manager, device picker)
│       └── config.rs                 # Persistent JSON config loader/validator (`~/.config/quickshare/config.json`)
├── core_lib/
│   ├── Cargo.toml                    # `rqs_lib` v0.11.5 (`default = ["experimental"]` -> `bluer`, `btleplug`)
│   ├── build.rs                      # `prost-build` compiler for 6 Protobuf definitions
│   └── src/
│       ├── lib.rs                    # `RQS` supervisor, `TaskTracker`, `CancellationToken`, `ENDPOINT_IDENTITY` sync
│       ├── manager.rs                # `TcpServer`, `peek_bwu_intro`, `connect` (TCP), `connect_ble` (L2CAP CoC)
│       ├── channel.rs                # `ChannelMessage` / `TransferAction` / `TransferKind` broadcast bus
│       ├── errors.rs                 # `AppError::NotAnError` clean-teardown sentinel
│       ├── utils.rs                  # P-256/HKDF/PIN crypto helpers, interface filters (`docker0`/`br-*`), MIME/paths
│       ├── proto_src/                # Google Nearby Connections, Sharing, UKEY2, SecureMessage, SecureGCM `.proto`s
│       └── hdl/
│           ├── mod.rs                # `TransferState` enum, `InnerState`, feature-gated handler exports
│           ├── info.rs               # `TransferMetadata`, `TransferPayload`, `InternalFileInfo`
│           ├── mdns.rs / mdns_discovery.rs  # `_FC9F5ED42C8A._tcp.local.` advertiser & browser
│           ├── ble.rs                # `BleListener` (`0xFE2C` wakeup scanner) + `BleScanSuppressor`
│           ├── blea.rs               # `BleAdvertiser` (`0xFE2C`) & `ReceiverAdvertiser` (`0xFEF3` dual/header/full)
│           ├── gatt.rs               # BlueZ `ReceiverGattServer` (Slot-0 + Weave ToPeripheral/FromPeripheral)
│           ├── l2cap.rs              # `L2capServer` (LE CoC dynamic PSM listener + multi-dialect demuxer)
│           ├── ble_client.rs         # `ble_discovery` (`0xFEF3` LE scanner) + `dial_with_attempts` + `bridge`
│           ├── migratable.rs         # `MigratableStream` (`Ble` <-> `Tcp`), `BwuRouter`, `BwuWaiter`
│           ├── hotspot.rs            # `start_hotspot` (`HotspotGuard`) & `join_wifi` (`JoinGuard`) via `nmcli`
│           ├── inbound.rs            # Inbound Quick Share session handler + deferred Wi-Fi BWU
│           └── outbound.rs           # Outbound Quick Share session handler + BWU client / dynamic role host
├── packaging/                        # Distro build scripts, APT metadata generator, AUR generator, desktop + SVG icon
├── .github/workflows/                # `ci.yml` (test + validate) and `release.yml` (multi-arch packages + Release)
└── docs/                             # Detailed architecture, protocol, tooling, and usage docs
```

## Build from Source

```bash
# Ubuntu / Debian build deps: protobuf-compiler pkg-config libdbus-1-dev
# Arch Linux build deps:    rust protobuf pkgconf dbus
cargo test --workspace --locked
cargo build --release --locked --bin quickshare
./target/release/quickshare --help
```
