# Kernel Management

This guide covers how to obtain, build, import, and manage kernels for use with
mvmctl and Firecracker microVMs.

---

## Overview

Firecracker requires an **uncompressed ELF binary** (`vmlinux`) — not the compressed
`vmlinuz` used by traditional bootloaders. The kernel must be small and fast to boot.

`mvm` supports three workflows:

| Workflow | Command | Time | Use when |
|----------|---------|------|----------|
| **Firecracker CI kernel** | `mvm kernel pull --type firecracker` | ~30s (download only) | Production use, fastest start times |
| **Official upstream kernel** | `mvm kernel pull --type official` | 10-30 min (compile) | Custom configs, latest features, debugging |
| **Import custom kernel** | `mvm kernel import <name> <path>` | instant (file copy) | Pre-built or third-party vmlinux files |

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [Workflow A: Firecracker CI Kernel (Recommended)](#workflow-a-firecracker-ci-kernel-recommended)
- [Workflow B: Upstream Kernel Build](#workflow-b-upstream-kernel-build)
- [Verifying Required Settings](#verifying-required-settings)
- [Workflow C: Importing a Custom Kernel](#workflow-c-importing-a-custom-kernel)
- [Managing Multiple Kernels](#managing-multiple-kernels)
- [Using a Custom Kernel with a VM](#using-a-custom-kernel-with-a-vm)
- [Troubleshooting](#troubleshooting)
- [Reference](#reference)

---

## Prerequisites

### All builds

```bash
# Verify KVM access
ls -la /dev/kvm

# Verify mvm host is initialized
mvm host status
```

### Official kernel builds only

See [DEPENDENCIES.md#f-kernel-build-optional](DEPENDENCIES.md#f-kernel-build-optional) for the
required build packages per distribution.

---

## Workflow A: Firecracker CI Kernel (Recommended)

The Firecracker project publishes pre-built kernels for each Firecracker release, tested
against the exact Firecracker version.

```bash
# Download the Firecracker CI kernel matching the active binary version
mvm kernel pull --type firecracker

# Download for a specific CI version
mvm kernel pull --type firecracker --version 1.12

# Using the type:version shorthand (equivalent to --type firecracker --version 6.1)
mvm kernel pull firecracker:6.1

# Set as default kernel after download
mvm kernel pull --type firecracker --default
```

The kernel is saved to `~/.cache/mvmctl/kernels/` with a name derived from the CI version and architecture.

`mvm kernel pull` also accepts the shorthand `type:version` syntax (e.g. `firecracker:6.1`), which is equivalent to `--type firecracker --version 6.1`.

**Why use this?** These kernels are curated by the Firecracker team, are the smallest and
fastest to boot, and have guaranteed compatibility with the matching Firecracker release.

---

## Workflow B: Upstream Kernel Build

Build any Linux kernel version from source with Firecracker's recommended configuration.

### Basic build

```bash
# Build the default version (6.19.9) with Firecracker config
mvm kernel pull --type official

# Build a specific version
mvm kernel pull --type official --version 6.1.102

# Using type:version shorthand (equivalent to --type official --version 6.19.9)
mvm kernel pull official:6.19.9

# Build with parallel jobs (faster)
mvm kernel pull --type official --jobs 8

# Bypass the compiled-kernel cache
mvm kernel pull --type official --clean-build

# Keep the build directory after completion (useful for debugging)
mvm kernel pull --type official --keep-build-dir
```

An explicit `MVM_TEMP_DIR` places official-kernel build work in
`<MVM_TEMP_DIR>/kernel-build`, with compiled-cache artifacts beside that directory.
If the variable is unset or empty, the embedded spec's `build_dir` remains in use.
This override does not change the spec or the managed output location.

`--clean-build` bypasses the compiled-output cache; it does not remove an existing
source tree or tarball. For a fresh producer run, select a new task-specific scratch
directory. `--keep-build-dir` retains the build tree after successful compilation.

```bash
MVM_TEMP_DIR="$PWD/.tmp/kernel-build-run" \
  mvm kernel pull official:7.0.11 --jobs 1 --clean-build --keep-build-dir
```

### Build process

`mvm kernel pull --type official` runs the following steps automatically:

| Step | Description |
|------|-------------|
| 1. Download source | Fetches `linux-<version>.tar.xz` from kernel.org |
| 2. Verify checksum | SHA-256 verification (fetched from kernel.org) |
| 3. Extract | Extracts the tarball to a temporary build directory |
| 4. Download config | Fetches Firecracker's recommended `.config` for the kernel version |
| 5. `make olddefconfig` | Resolves any missing config options to defaults |
| 6. Apply overrides | Enables/disables specific configs from `kernels.yaml` |
| 7. Build | Compiles `vmlinux` using `make vmlinux -jN` |
| 8. Copy & metadata | Copies `vmlinux` to kernels cache and saves metadata JSON |
| 9. Cleanup | Removes the build directory (unless `--keep-build-dir`) |

For a producer receipt, use `--debug` and retain the build directory. The
`Kernel base config written` diagnostic identifies the fetched base-config URL,
SHA-256 of the bytes successfully written, byte length, and source directory
before `olddefconfig` or overlays change `.config`. Retain that event alongside
the source archive checksum, embedded spec, invocation, toolchain identities,
and final `.config`/`vmlinux` hashes. A later fetch of the same URL is not proof
of the bytes this invocation consumed. If the event is absent or the build falls
back to `defconfig`, do not claim Firecracker-base-config provenance.

### Kernel features

`mvm kernel pull` supports enabling feature groups via `--features`:

```bash
# Enable KVM paravirtualization features
mvm kernel pull --type official --features kvm

# Enable multiple features (comma-separated)
mvm kernel pull --type official --features kvm,nftables

# Enable every feature defined in kernels.yaml
mvm kernel pull --type official --features all
# or
mvm kernel pull --type official --features '*'
```

Feature names are defined per-kernel in `internal/assets/kernels.yaml` under the `features:` map. The available names depend on the selected kernel spec. Use `--features all` (or `--features '*'`) to enable every feature in the spec at once.

All kernel types (`firecracker` and `official`) automatically include the `kvm` feature in the input resolution layer when the VM has nested virtualization enabled, but features only affect `--type official` builds (pre-built `firecracker` kernels download ready-compiled binaries).

### Custom kernel config overlay

To apply your own kernel config on top of Firecracker's defaults:

```bash
# Prepare your config changes (e.g., enable a device driver)
cat > /tmp/my-overrides.config << 'EOF'
CONFIG_VIRTIO_NET=y
CONFIG_9P_FS=y
CONFIG_9P_FS_POSIX_ACL=y
EOF

# Build with your custom overlay applied last
mvm kernel pull --type official \
  --version 6.1.102 \
  --config /tmp/my-overrides.config

# The overlay is applied AFTER the Firecracker defaults — your settings win
```

**Warning:** Enabling configs that conflict with Firecracker's microVM architecture
(e.g., `CONFIG_ACPI`) may prevent VMs from booting.

---

## Verifying Required Settings

After building, `mvm` verifies that all kernel settings from `default_configs` are present. The
config entries are defined under `default_configs` in `internal/assets/kernels.yaml` for the `kernel-official` entry.

If a required setting is missing, a warning is logged and the build continues (the
`KernelConfigResult` has `success=False` but the pipeline does not abort). The missing
settings are collected and returned as warnings in the final result:

```
Required kernel settings missing: CONFIG_VIRTIO_BLK, CONFIG_VIRTIO_NET
```

---

## Workflow C: Importing a Custom Kernel

Register a pre-built vmlinux file you already have (from a custom build, third-party source, or another machine) into the kernel cache and database. This makes it visible in `mvm kernel ls` and usable with any VM — including across stop/restart cycles.

```bash
# Import a vmlinux file with auto-detected version and arch from filename
mvm kernel import my-custom-kernel ~/kernels/vmlinux-6.1-x86_64

# Override auto-detected values explicitly
mvm kernel import my-custom-kernel ~/kernels/vmlinux-6.1-arm64 \
  --version 6.1

# Set as default immediately
mvm kernel import my-custom-kernel ~/kernels/vmlinux-custom \
  --version 6.1 \
  --default

# Use the imported kernel with a VM
mvm kernel ls                           # Show ID prefix
mvm vm create myvm --image ubuntu:24.04 --kernel <id>
```

The kernel is copied to `~/.cache/mvmctl/kernels/`, registered in the database with `type: custom`, and a content-addressed SHA256 ID is generated from the file contents. You can stop and restart VMs using this kernel.

---

## Managing Multiple Kernels

```bash
# List all cached kernels (including imported ones)
mvm kernel ls

# List remote kernel versions available for download
mvm kernel ls --remote

# Set a kernel as default for vm create
mvm kernel default <id>    # Use the ID prefix from 'mvm kernel ls'

# Remove a kernel
mvm kernel rm <id>         # Use the ID prefix from 'mvm kernel ls'

# Import a pre-built vmlinux file
mvm kernel import my-custom ~/vmlinux-6.1-x86_64 --default
```

The `Def` column in `mvm kernel ls` shows the active default kernel. Imported kernels show `type: custom` in the listing.

If a pull, build, or import reports that a protected kernel committed but its local record could not be written,
you can retire that generation using the full ID and generation from the error. Run the command with the same
operator and cache. The original source file is optional. Retirement still checks for VM and snapshot dependencies.

```bash
mvm kernel rm <full-kernel-id> --exact-id --generation <generation>
```

An unknown publication outcome can report the ready generation observed after the failure. That observation
identifies the current kernel and can be used for exact retirement if you intend to remove it. Default selection
is a separate step, available through `mvm kernel default <id>` after the kernel has a local record.

---

## Using a Custom Kernel with a VM

```bash
# Use the default kernel (set via mvm kernel default)
mvm vm create myvm --image ubuntu:24.04

# Use a specific kernel by ID prefix
mvm kernel import my-custom ~/vmlinux-6.1-arm64
mvm vm create myvm --image ubuntu:24.04 --kernel <id>

# You can also pass a direct path to --kernel
# (but the kernel won't survive VM stop/restart — use import instead)
mvm vm create myvm --image ubuntu:24.04 --kernel /path/to/vmlinux
```

---

## Troubleshooting

### Build fails: "make: command not found"

Install the build tools as shown in [Prerequisites](#prerequisites).

### Build fails at "olddefconfig"

The config file may be incompatible with the kernel version. Try without a custom config:
```bash
mvm kernel pull --type official --version 6.1.102
```

### VM panics on boot

Check the boot log:
```bash
mvm logs myvm --follow
```

Common causes:
- Missing `CONFIG_VIRTIO_BLK` — VM cannot access the rootfs disk
- Missing `CONFIG_VIRTIO_NET` — VM has no network interface
- Missing `CONFIG_SERIAL_8250` — No serial console output (boot log empty)

---

## Reference

### Kernel version selection

| Kernel | Selection | Notes |
|--------|--------|-------|
| 6.1.x | Explicit version | Also the configured Firecracker CI kernel series |
| 6.6.x | Explicit version | Select the exact required patch release |
| 6.12.x | Explicit version | Select the exact required patch release |
| 6.19.9 | Official source-build default | Fixed embedded default |

The default source-build version is `6.19.9`. Use `--version latest` to resolve the most recent version from the
upstream directory listing, or pass an exact version for reproducible selection. These selections do not qualify
every patch release or custom configuration. The
[candidate-bound qualification checkpoint](../tests/system/COVERAGE_MATRIX.md#v030-release-security-qualification-overlay)
records accepted runtime evidence and its limits; qualify your selected artifact for its intended workload.

The v0.3.0 opt-in VM-to-VM source-session path additionally requires the source guest kernel's `SO_PEERPIDFD` socket
capability. Source-session admission fails closed when that capability is absent; it never falls back to authorizing a
numeric PID from `SO_PEERCRED` alone. The configured Firecracker CI kernel series is `6.1`; its cached `6.1.155`
selection cannot supply this capability from stock upstream Linux, whose
[socket implementation lacks `SO_PEERPIDFD`](https://github.com/gregkh/linux/blob/v6.1.155/net/core/sock.c).
Select a capable kernel explicitly with `vm create --kernel <kernel>` when using a VM as an exec source. Imported or
custom kernels must provide the actual capability; neither a version label nor successful ordinary host-to-VM exec
proves it. The QA fixture selects an exact capable artifact without changing the default kernel. The configured
official source-build version remains fixed at `6.19.9`; VM-to-VM exec does not select a moving `latest` version or
require the QA artifact's version. Accepted source-session journeys do not establish every peer, cancellation or
cleanup fault; those limits remain in the qualification checkpoint.

*See also: [RESOURCE_MANAGEMENTS.md](RESOURCE_MANAGEMENTS.md) for the kernel YAML config reference and [Firecracker official documentation](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md).*
