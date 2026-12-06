# mvmctl (mvm)

> **Container speed, VM isolation.**

[![CI](https://github.com/AlanD20/mvmctl/actions/workflows/ci.yml/badge.svg)](https://github.com/AlanD20/mvmctl/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Go 1.26.3](https://img.shields.io/badge/go-1.26.3-blue)](https://go.dev/)

**mvmctl** is a CLI tool for running lightweight VMs — fast enough to replace containers for development, isolated enough to trust with real workloads. Built on [Firecracker](https://github.com/firecracker-microvm/firecracker), the same microVM technology that powers AWS Lambda and Fargate.

Think "Docker for VMs" — one command to create, start, and connect.

- ⚡ **Fast boot times** — lightweight Firecracker guests keep development feedback fast; the older timing benchmarks are not a v0.3.0 performance guarantee
- 🔥 **Powered by Firecracker** — AWS's battle-tested microVM technology, the engine behind Lambda and Fargate
- 🛡️ **Secure by default** — hardware-level isolation with KVM
- 📦 **Single installed binary** — the root-owned `mvm` executable serves both the unprivileged CLI and its narrowly typed privileged operations; host packages are still needed for VM setup and provisioning
- 🖼️ **Image support** — ready-to-use images for Ubuntu, Debian, Arch, Alpine, and more. Import your own base images
- 💾 **Volumes & persistence** — create, attach, resize, and detach persistent data disks that survive VM lifecycles
- ⚙️ **Custom kernels** — download pre-built Firecracker kernels or build official kernels with custom features (KVM, nftables)
- 🎯 **Simple CLI** — one command to create, start, and SSH into a VM
- 🖥️ **Console access** — interactive serial console without SSH via `mvm console`
- 📋 **Environment as code** — provision full VM topologies from a YAML spec: networks, keys, images, kernels, VMs, and post-boot provisioning via `mvm env apply`
- 🔌 **Vsock agent** — run commands inside VMs instantly via a lightweight embedded guest agent (`mvm exec`), no SSH daemon required
- 📁 **File transfer** — copy files between host and VM over vsock with `mvm cp`, no guest dependencies needed
- 🧩 **Atomic batch creation** — use `--count N --atomic` to request rollback if creation fails; reported cleanup failures require follow-up
- 🐳 **Container-like ergonomics** — `mvm vm create myvm --image ubuntu:24.04 && mvm ssh myvm` works like `docker run -it ubuntu bash`, but with real VM isolation

---

## Table of Contents

- [Prerequisites](#prerequisites)
- [Installation](#installation)
- [Uninstall](#uninstall)
- [Quick Start](#quick-start)
- [Common Tasks](#common-tasks)
- [Documentation](#documentation)
- [Troubleshooting](#troubleshooting)
- [Contributing](#contributing)
- [License](#license)

---

## Prerequisites

- **Linux** with KVM access (`/dev/kvm`). The v0.3.0 runtime qualification is on x86_64; aarch64 is not yet runtime-qualified:
  ```bash
  sudo usermod -aG kvm $USER
  # Log out and back in
  ```
- **System packages:**

  Ubuntu/Debian:
  ```bash
  sudo apt-get install -y iproute2 qemu-utils e2fsprogs util-linux procps kmod openssh-client tar sudo passwd fakeroot
  ```
  Arch Linux:
  ```bash
  sudo pacman -S --needed iproute2 qemu-img e2fsprogs util-linux procps-ng kmod openssh tar sudo shadow fakeroot
  ```
  Optional (for ISO cloud-init mode only): `cloud-image-utils` (Ubuntu/Debian) or `cloud-utils` (Arch)
- **Administrator access for installation and host setup:** install the trusted artifact at `/usr/local/bin/mvm`, then run `host init`; normal commands run without `sudo` after setup. Later system-binary upgrades also require an administrator.
- **Firecracker/Jailer 1.17.0:** the v0.3.0 launch contract requires this exact matching release pair. See the [candidate-bound qualification checkpoint](tests/system/COVERAGE_MATRIX.md#v030-release-security-qualification-overlay) for tested behavior and remaining limits. Managed networking also requires kernel nftables support for both `inet` and `bridge` families; installing the `nft` CLI does not add missing kernel support.
- **Fresh snapshots after upgrade:** create fresh 1.17.0 snapshots and qualify restore with the same pair. Older snapshot state is neither converted nor relabeled. The historical 1.16.2 format is incompatible with 1.16.0/1.16.1 in both directions. See [runtime guidance](docs/RUNTIME.md#vm-launch-and-resource-control).
- **Environment variables:** Configure runtime behavior via `MVM_*` variables. See [docs/REFERENCES.md](docs/REFERENCES.md#environment-variables) for the full list.

---

## Installation

v0.3.0 requires a clean installation and fresh managed state; it does not migrate legacy databases, runtime,
or protected-storage layouts. Before replacing an older installation, stop/remove its VMs and preserve desired
artifacts separately. Review the [administrator installation constraints](docs/REFERENCES.md#mvm-host) before
cleanup: `host clean` and `host reset` are not a supported legacy-state removal procedure.

### 1. Download a published v0.3.0 binary

v0.3.0 is not released yet. Once published, obtain the `v0.3.0` artifact from [Releases](https://github.com/AlanD20/mvmctl/releases); do not use `releases/latest` while it may still point to an older installation contract. For current development, use the source-build path below in a disposable environment.

```bash
curl -fL -o ./mvm https://github.com/AlanD20/mvmctl/releases/download/v0.3.0/mvm
chmod +x ./mvm
sudo ./mvm host install-system
sudo /usr/local/bin/mvm host init
/usr/local/bin/mvm --help
```

> `/usr/local/bin/mvm` is the single installed executable. It is root-owned; normal use is unprivileged. Keep a
> downloaded candidate user-owned and use its `host install-system` command for future administrator-approved upgrades.

### 2. Build from source

```bash
git clone --branch 0.3.0-release https://github.com/AlanD20/mvmctl
cd mvmctl
./scripts/build.sh release --version 0.3.0-rc.1
sudo ./dist/mvm host install-system
sudo /usr/local/bin/mvm host init
/usr/local/bin/mvm --help
```

See [docs/REFERENCES.md](docs/REFERENCES.md) for the complete command reference with all flags, options, and selectors.

---

## Uninstall

To remove an initialized v0.3.0 installation and all enrolled operators' managed data, preview the administrator
script before confirming deletion:

```bash
sudo python3 scripts/uninstall.py --dry-run
sudo python3 scripts/uninstall.py
```

This removes VMs, artifacts, managed keys and installation state. External asset mirrors, original external SSH
files and shared system packages are preserved. See [uninstall and reinstall](docs/UNINSTALL.md) for custom paths,
confirmation options and cleanup failures. It is not a legacy-state migration tool.

## Quick Start

```bash
# 1. One-time system setup after installing the root-owned binary
sudo /usr/local/bin/mvm host init

# 2. Log out and back in, then initialize the operator cache and the exact required binary pair
mvm init --skip-host --non-interactive --binary-version 1.17.0

# 3. Download a kernel and image
mvm kernel pull --type firecracker --default
mvm image pull ubuntu:24.04 --default

# 4. Create and connect to a VM
mvm vm create myvm --image ubuntu:24.04 --vcpu 2 --mem 2G --disk-size 20G
mvm exec myvm                    # vsock agent — no SSH needed
```

`--binary-version` is used by `mvm init` only when no local pair is selected. If a different pair is already the
default, run `mvm bin pull firecracker:1.17.0 --default` before creating a VM. When you're done: `mvm vm rm myvm`.

---

## Common Tasks

| Task | Command | Learn more |
|------|---------|-----------|
| Create a VM | `mvm vm create myvm --image ubuntu:24.04` | [REFERENCES.md](docs/REFERENCES.md#mvm-vm) |
| Create without an IP network | `mvm vm create offline-worker --no-network` | [REFERENCES.md](docs/REFERENCES.md#mvm-vm) |
| Run a command inside a VM | `mvm exec myvm -- ls -la` | [REFERENCES.md](docs/REFERENCES.md#mvm-exec) |
| Copy files to/from a VM | `mvm cp ./file.txt myvm:/root/` | [REFERENCES.md](docs/REFERENCES.md#mvm-cp) |
| SSH into a VM | `mvm ssh myvm` | [REFERENCES.md](docs/REFERENCES.md#mvm-ssh) |
| List running VMs | `mvm vm ps` | [REFERENCES.md](docs/REFERENCES.md#mvm-vm) |
| Download an image | `mvm image pull ubuntu:24.04` | [REFERENCES.md](docs/REFERENCES.md#mvm-image) |
| Create a network | `mvm network create mynet --subnet 10.0.0.0/24` | [REFERENCES.md](docs/REFERENCES.md#mvm-network) |
| Create a snapshot | `mvm snapshot create myvm --name daily` | [REFERENCES.md](docs/REFERENCES.md#mvm-snapshot-alias-ss) |
| Provision from YAML | `mvm env apply my-env.yaml` | [ENV_SPEC_REFERENCE.md](docs/ENV_SPEC_REFERENCE.md) |
| Configure settings | `mvm config set defaults.vm vcpu_count 4` | [REFERENCES.md](docs/REFERENCES.md#mvm-config) |

> **Aliases:** `net` for `network`, `img` for `image`, `vol` for `volume`, `ss` for `snapshot`, `mvm bin` for `mvm binary`. Every `list` accepts `ls`; every `remove` accepts `rm`, `delete`, `del`.

---

## Documentation

Start with the [website documentation](https://mvmctl.aland20.com/docs/). For AI assistants and other plain-text
readers, use the [versioned documentation index](https://mvmctl.aland20.com/llms.txt) and choose the version that
matches `mvm --version`.

- [0.3 behavior guide](https://mvmctl.aland20.com/docs/0.3/behavior.txt) explains defaults, ownership, failure modes,
  and lifecycle effects. Each topic links to the relevant repository docs.
- [0.3 command and blueprint reference](https://mvmctl.aland20.com/docs/0.3/llm.txt) covers CLI syntax, flags,
  and environment spec directives.

| Document | What you'll find |
|----------|-----------------|
| [docs/REFERENCES.md](docs/REFERENCES.md) | Complete command reference, selectors, config, env vars, cloud-init |
| [docs/GUEST_CONTROL.md](docs/GUEST_CONTROL.md) | Floating-IP reservations, exact guest delegations, finite leases and service access |
| [docs/ENV_SPEC_REFERENCE.md](docs/ENV_SPEC_REFERENCE.md) | Full YAML spec for `mvm env` — all fields, types, examples |
| [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) | Common issues, firewall problems, nocloud-net failures |
| [docs/DEPENDENCIES.md](docs/DEPENDENCIES.md) | System dependencies by distro package names |
| [docs/KERNEL.md](docs/KERNEL.md) | Building kernels for Firecracker |
| [docs/RUNTIME.md](docs/RUNTIME.md) | Runtime internals: provisioning backends, firewall |

---

## Troubleshooting

| Issue | Solution |
|-------|----------|
| **Permission denied: /dev/kvm** | Missing: `sudo modprobe kvm && sudo modprobe kvm_intel` (or `kvm_amd`). Unreadable: `sudo usermod -aG kvm $USER`, log out/back in |
| **VM won't boot / SSH times out** | Cloud-init takes 30-60s. Watch with `mvm logs myvm --follow` |
| **nocloud-net server failed** | NoCloud uses fixed TCP port `8000` on the managed network gateway; check that listener and the network's service grant. |

See [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) for the full guide.

---

## Contributing

See [.github/CONTRIBUTING.md](.github/CONTRIBUTING.md) for the full guide: development setup, project structure, running tests, commit conventions, and the PR process.

---

## License

MIT -- see [LICENSE](LICENSE).
