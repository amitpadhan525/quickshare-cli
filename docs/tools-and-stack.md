# Tools, Libraries & Packaging Stack

This reference documents every compiler tool, Rust dependency, Protobuf schema, Linux runtime daemon/utility, and GitHub Actions packaging pipeline used by `quickshare-cli`.

---

## 1. Compiler, Build Profile & Code Generation

- **Rust Toolchain:** Stable `rustc` / `cargo`, Edition **`2024`** ([`cli/Cargo.toml`](../cli/Cargo.toml), [`core_lib/Cargo.toml`](../core_lib/Cargo.toml)).
- **Workspace Profile ([`Cargo.toml`](../Cargo.toml)):**
  - Members: `core_lib` (`rqs_lib` `0.11.5`) and `cli` (`quickshare` `1.1.0`)
  - Release optimization: `lto = true`, `opt-level = 3`, `codegen-units = 1`
- **Protobuf Codegen ([`core_lib/build.rs`](../core_lib/build.rs)):**
  - Requires system **`protoc`** (`protobuf-compiler` on Debian/Ubuntu, `protobuf` on Arch) and **`pkg-config`** + D-Bus headers (`libdbus-1-dev` on Debian/Ubuntu, `dbus` on Arch).
  - Invokes `prost_build::compile_protos` at build time across 6 schemas in [`core_lib/src/proto_src/`](../core_lib/src/proto_src/):
    1. `offline_wire_formats.proto` — Nearby Connections (`OfflineFrame`, `ConnectionRequestFrame`, `ConnectionResponseFrame`, `BandwidthUpgradeNegotiationFrame`, `PayloadTransferFrame`, `KeepAliveFrame`, `OsInfo`, `MediumMetadata`, `MediumRole`)
    2. `wire_format.proto` — Nearby Sharing (`Frame`, `IntroductionFrame`, `FileMetadata`, `TextMetadata`, `WifiCredentialsMetadata`, `PairedKeyEncryptionFrame`, `PairedKeyResultFrame`)
    3. `ukey.proto` — `Ukey2Message`, `Ukey2ClientInit`, `Ukey2ServerInit`, `Ukey2ClientFinished`, `Ukey2Alert`
    4. `securemessage.proto` — `SecureMessage`, `HeaderAndBody`, `Header`, `GenericPublicKey`, `EcP256PublicKey`
    5. `securegcm.proto` — `GcmMetadata`, `Type`
    6. `device_to_device_messages.proto` — `DeviceToDeviceMessage`
- **Cargo Feature Flags (`core_lib/Cargo.toml`):**
  - `default = ["experimental"]`
  - `experimental = ["bluer", "btleplug"]` — Enables all Linux BLE/GATT/L2CAP/Hotspot off-LAN transport code (`#[cfg(all(feature = "experimental", target_os = "linux"))]`).

---

## 2. Rust Crates Inventory

### `cli` Binary Dependencies ([`cli/Cargo.toml`](../cli/Cargo.toml))

| Crate | Version | Usage in `cli` |
| --- | --- | --- |
| `clap` | `4.5` (`derive`) | Command & subcommand parsing (`receive`, `discover`, `send`, `config`, `version`) |
| `crossterm` | `0.29` | Terminal raw mode, alternate screen, mouse clicks/hover/scroll, keyboard input (`tui.rs`) |
| `serde` / `serde_json` | `1.0` (`derive`) | Serialization/deserialization of `~/.config/quickshare/config.json` |
| `dirs-next` (`directories`) | `6.0` | Cross-platform user config (`ConfigDirs`) & Home/Downloads discovery (`UserDirs`) |
| `tokio` | `1.43` | Multi-threaded async runtime (`macros`, `rt-multi-thread`, `sync`, `time`, `signal`, `io-std`, `io-util`) |
| `tracing` / `tracing-subscriber` | `0.1` / `0.3` (`env-filter`) | Log formatting, `-v` verbose mode, `RUST_LOG` filtering (`bluer=INFO`, `mdns_sd=ERROR`, etc.) |
| `anyhow` | `1.0` | Contextual `Result` error reporting |

### `rqs_lib` Engine Dependencies ([`core_lib/Cargo.toml`](../core_lib/Cargo.toml))

| Domain | Crate | Version / Source | Usage in `core_lib` |
| --- | --- | --- | --- |
| **Protobuf** | `prost` / `prost-build` | `0.14` | Schema compilation & zero-copy/fast protobuf encode/decode |
| **Async / Sync** | `tokio`, `tokio-util`, `futures` | `1.43`, `0.7`, `0.3` | Async TCP listeners/streams, subprocess execution (`nmcli`/`iw`), `TaskTracker`, `CancellationToken`, `io::duplex` |
| **mDNS** | `mdns-sd` | `Martichou/mdns-sd` (`branch = "unsolicited"`) | `_FC9F5ED42C8A._tcp.local.` service registration, unsolicited resends, and browsing |
| **Interfaces & Kernel** | `get_if_addrs` | `0.5` | Enumerating host IPv4 addresses/netmasks for `local_ipv4`, `same_subnet`, `is_not_self_ip` |
| | `libc` (`linux`) | `0.2` | `ioctl(..., TIOCOUTQ, ...)` in `tcp_unsent_bytes()` to confirm TCP buffer drain before closing |
| **Bluetooth / BLE** | `bluer` (`linux`, optional) | `0.17` (`bluetoothd`, `l2cap`) | BlueZ D-Bus adapter management, LE advertisements (`0xFEF3`/`0xFE2C`), GATT server, LE scan, L2CAP CoC sockets |
| | `btleplug` (optional) | `0.13` | `BleListener` adapter event stream watching `0xFE2C` service data |
| | `dbus` (`aarch64` `linux`) | `0.9` (`vendored`) | Static libdbus linkage for ARM64 builds |
| | `uuid` | `1.15` | `0xFEF3` & Weave / Slot-0 UUID conversion |
| **Cryptography** | `p256` | `0.14` (`ecdh`, `getrandom`) | NIST P-256 ephemeral keypair generation (`gen_ecdsa_keypair`) and UKEY2 ECDH |
| | `hkdf` | `0.13` | `HKDF-SHA256` session & PIN key derivation |
| | `hmac` | `0.13` | `HMAC-SHA256` authentication tag generation & verification on `SecureMessage` |
| | `sha2` | `0.11` | `SHA-512` UKEY2 commitment, `SHA-256` ECDH secret & advertisement/service hashes |
| | `libaes` | `0.7` | `AES-256-CBC` encryption/decryption (PKCS7 auto-padding) of `DeviceToDeviceMessage` |
| | `num-bigint` | `0.5` | Signed big-endian coordinate encoding for `EcP256PublicKey` |
| **Data & System** | `bytes`, `base64`, `hex`, `rand` | `1.10`, `0.23`, `0.4`, `0.10` | Buffers, URL-safe base64 mDNS TXT encoding, hex logs, cryptographic RNG |
| | `mime_guess`, `sys_metrics`, `once_cell`, `log`, `serde`, `anyhow` | crates.io / git | MIME extension recovery (`dest_file_name`), hostname (`sys_metrics`), lazy statics, logging |

---

## 3. Linux Runtime System Tools & Services

| Binary / Daemon | Package (Arch / Debian) | Purpose at Runtime |
| --- | --- | --- |
| **`bluetoothd`** | `bluez` / `bluez` | D-Bus service controlling `/org/bluez/hci0`, LE advertisements, GATT `0xFEF3`, and LE CoC permissions. |
| **`dbus-daemon` / `dbus-broker`** | `dbus` | System bus used by `bluer`, `btleplug`, and `NetworkManager`. |
| **`nmcli` (`NetworkManager`)** | `networkmanager` / `network-manager` | Invoked by [`core_lib/src/hdl/hotspot.rs`](../core_lib/src/hdl/hotspot.rs): `nmcli device wifi hotspot` (hosts `packet-qs-hotspot`), `nmcli device wifi connect` (joins phone AP as `packet-qs-join`), and `nmcli connection delete/up` (tears down temporary profiles and restores prior Wi-Fi). |
| **`dnsmasq`** | `dnsmasq` (optional/recommended) | Verified by `has_dnsmasq()` (`/usr/bin/dnsmasq`, `/usr/sbin/dnsmasq`, or `PATH`). Provides DHCP/DNS for NetworkManager `ipv4.method=shared` hotspots. |
| **`iw`** | `iw` | Queried via `iw dev <ifname> info` to report exact hotspot channel frequency (MHz) to peers. |
| **`ufw`** | `ufw` (optional firewall) | Needs `45333/tcp` (incoming Quick Share + BWU) and `67/udp` on Wi-Fi (hotspot DHCP). |

---

## 4. Packaging Scripts & GitHub Actions CI/CD

### Workflows (`.github/workflows/`)
- **[`ci.yml`](../.github/workflows/ci.yml):** Runs on push/PR to `main` and `v*` tags across **`ubuntu-latest` (`amd64`)** and **`ubuntu-24.04-arm` (`arm64`)**:
  - Installs `protobuf-compiler`, `pkg-config`, `libdbus-1-dev` (plus `desktop-file-utils`, `rpm` on `amd64`)
  - Runs `cargo test --workspace --locked`, `cargo build --release --locked --bin quickshare`
  - Validates desktop file (`desktop-file-validate`), shell syntax (`bash -n`), AUR rendering, and `.deb` / `.rpm` smoke builds (`dpkg-deb -I/-c`, `rpm -qip`).
- **[`release.yml`](../.github/workflows/release.yml):** Triggered on `main` push (when `cli/Cargo.toml` version creates a new tag `v<VER>`), `v*` tags, or `workflow_dispatch`:
  1. `meta`: Resolves release version from input, tag, or `cli/Cargo.toml`.
  2. `build-amd64` & `build-arm64`: Builds & tests native release binaries.
  3. `release`: Produces 13 assets (plus `SHA256SUMS.txt`) and publishes via `softprops/action-gh-release@v2`.
  4. `apt`: Updates and GPG-signs the `gh-pages` APT repository (`APT_GPG_PRIVATE_KEY` secret) and ensures GitHub Pages is active.
  5. `aur`: Renders `.SRCINFO` + `PKGBUILD` with source tarball SHA-256 and pushes to `aur@aur.archlinux.org` (`AUR_SSH_PRIVATE_KEY` secret).

### Packaging Artifacts & Installed Layout

| Format | Build Script & Tooling | Installed Files | Runtime Dependencies Declared |
| --- | --- | --- | --- |
| **Debian / Ubuntu (`.deb`)** | [`packaging/deb/build-deb.sh`](../packaging/deb/build-deb.sh) (`dpkg-deb` or `tar`+`ar` fallback) | `/usr/bin/quickshare`, `/usr/share/doc/quickshare-cli/README.md`, `/usr/share/licenses/quickshare-cli/LICENSE`, `/usr/share/applications/quickshare-cli.desktop`, `/usr/share/icons/hicolor/scalable/apps/quickshare-cli.svg` | `Depends: libc6, libdbus-1-3, bluez, network-manager`<br>`Recommends: dnsmasq` |
| **APT Repository** | [`packaging/apt/build-apt-repo.sh`](../packaging/apt/build-apt-repo.sh) (`dpkg-scanpackages`, `apt-ftparchive`, `gpg`) | `dists/stable/main/binary-{amd64,arm64}/Packages(.gz)`, `Release`, `Release.gpg`, `InRelease`, `quickshare-cli.gpg`, `quickshare-cli.asc`, `index.html` | Serves `pool/main/q/quickshare-cli/*.deb` on `gh-pages` |
| **Fedora / RHEL (`.rpm`)** | [`packaging/rpm/build-rpm.sh`](../packaging/rpm/build-rpm.sh) (`rpmbuild -bb`, `w2.xzdio`) | Same paths under `%{_bindir}`, `%{_docdir}`, `%{_licensedir}`, `%{_datadir}` | `Requires: dbus-libs, bluez, NetworkManager`<br>`Recommends: dnsmasq` |
| **Arch Linux (`.pkg.tar.zst`)** | [`packaging/arch/build-arch.sh`](../packaging/arch/build-arch.sh) (`archlinux:latest` Docker + `makepkg` + `zstd`) | `/usr/bin/quickshare`, `/usr/share/licenses/quickshare-cli/LICENSE`, `/usr/share/doc/quickshare-cli/README.md`, desktop + SVG icon | `depends=('glibc' 'dbus' 'bluez' 'networkmanager')`<br>`optdepends=('dnsmasq')` |
| **AUR (`quickshare-cli`)** | [`packaging/aur/render.sh`](../packaging/aur/render.sh) (generates source-built `PKGBUILD` & `.SRCINFO`) | Built from tag tarball with `cargo build --frozen --release --bin quickshare` + `cargo test --frozen --workspace` | `makedepends=('cargo' 'protobuf' 'pkgconf')` + runtime deps above |
| **AppImage (`.AppImage`)** | [`packaging/appimage/build-appimage.sh`](../packaging/appimage/build-appimage.sh) (`appimagetool` + `type2-runtime`) | `AppDir/AppRun` executing bundled `usr/bin/quickshare` | Relies on host `bluez` / `dbus` / `NetworkManager` |
