# System Test Architecture — Three-Tier, Domain-Isolated VM Execution

**Status:** Active — primary reference for system test patterns  
**See also:** [ADR-0012: Unified Test Architecture](adr/0012-unified-test-architecture.md) (L0/L1/L2 language-boundary decision), [HOW_AGENTS_WRITE_SYSTEM_TESTS.md](development/HOW_AGENTS_WRITE_SYSTEM_TESTS.md) (how-to writing guide), [COVERAGE_MATRIX.md](../tests/system/COVERAGE_MATRIX.md) (coverage tracking).

---

## Table of Contents

1. [Architecture Overview](#1-architecture-overview)
2. [Custom Base Image](#2-custom-base-image)
3. [Three Tiers](#3-three-tiers)
4. [The Shared Read-Only Asset Volume](#4-the-shared-read-only-asset-volume)
5. [Tier 1: Host-Level CLI Operations](#5-tier-1-host-level-cli-operations)
6. [Tier 2: VM Creation/Interaction](#6-tier-2-vm-creationinteraction)
7. [Tier 3: Host-Level Domains (No Runner VM)](#7-tier-3-host-level-domains-no-runner-vm)
8. [How Tests Call `mvm`](#8-how-tests-call-mvm)
9. [Python Orchestrator (`scripts/run-system-tests.py`)](#9-python-orchestrator)
   - [Explicit Existing Qualification VM](#explicit-existing-qualification-vm)
10. [File Layout](#10-file-layout)
11. [Per-Domain Tier Classification](#11-per-domain-tier-classification)
12. [Fixture Scoping Strategy](#12-fixture-scoping-strategy)
13. [Known-Limitation Patterns (xfail)](#13-known-limitation-patterns-xfail)
14. [Guest-Side Test Patterns](#14-guest-side-test-patterns)
15. [Per-File Compliance Checklist](#15-per-file-compliance-checklist)
16. [Parallelism Model](#16-parallelism-model)

---

## 1. Architecture Overview

```
Host (your machine)
│
├── scripts/run-system-tests.py   ← orchestrator (creates VMs, runs tests, destroys)
│
├── TIER 1 — One VM per domain from custom base image + shared volume
│   ├── mvm vm create --image mvm-test-runner:<version> --volume asset-mirror
│   ├── mount /dev/vdb /mnt && MVM_ASSET_MIRROR=/mnt /usr/local/bin/mvm init \
│   │   --non-interactive --binary-version 1.17.0
│   ├── pytest tests/system/<domain>/        ← runs INSIDE the VM
│   └── mvm vm rm --force
│
├── TIER 2 — Same as T1 + nested-virt + kernel for Firecracker-in-VM tests
│   ├── mvm vm create --image mvm-test-runner:<version> --nested-virt --volume asset-mirror
│   ├── mount /dev/vdb /mnt && MVM_ASSET_MIRROR=/mnt /usr/local/bin/mvm init \
│   │   --non-interactive --binary-version 1.17.0
│   ├── MVM_ASSET_MIRROR=/mnt /usr/local/bin/mvm kernel pull / image pull / bin pull (cache hits)
│   ├── pytest tests/system/<domain>/        ← runs INSIDE the VM
│   └── mvm vm rm --force
│
└── TIER 3 — Tests run directly on host (no runner VM)
    └── pytest tests/system/<domain>/
```

### Key Decisions

| Decision | Rationale |
|----------|-----------|
| **Custom base image** | A single `mvm-test-runner:<candidate-version>` image is built during `--prepare`. The release candidate is installed through `host install-system`; the image also contains the system tests and OS dependencies. Built once, cached by candidate version. |
| **Tests run inside the VM** | The orchestrator runs `mvm exec -- python3 -m pytest ...` inside the test VM. Tests invoke the exact installed `/usr/local/bin/mvm` via `subprocess.run` — no PATH substitution or vsock proxy. |
| **Machine-checked outcomes** | Each T1/T2/T3 pytest process writes one strict, bounded, schema-versioned report. The orchestrator requires non-empty collection, matching exit status, every selected item passed, and zero failure/error/collection-error/deselection/skip/XFAIL/XPASS counts. |
| **`conftest.py` is runner-local** | `_run_mvm` stays a thin wrapper around exact `/usr/local/bin/mvm`; fixtures operate inside the runner, and an opt-in hook emits the bounded outcome report requested by the orchestrator. |
| **Shared RO volume on all tiers** | The `asset-mirror` volume is attached to every VM (T1 and T2). Mounting is cheap — `--shareable --read-only` means no per-VM state. |
| **`--push` flag** | Overrides baked-in tests by copying `tests/system/` fresh into the VM. Useful during test development without rebuilding the base image. |
| **Controller/candidate qualification** | T1/T2 use a separate installed outer controller and candidate installed only inside disposable runners. Tier 3 is host-direct; release mode therefore requires exact content/version identity between the candidate and root-owned `/usr/local/bin/mvm` before resource preparation. |
| **`--rebuild` flag** | Builds only `MVM_CANDIDATE_BINARY`, then rebuilds the shared volume and candidate-versioned custom base image. It never replaces `MVM_BINARY`. |

The outer controller must support exact-ID VM removal. Before creating a disposable VM, the orchestrator
records a private intent under `.tmp/mvm-runner-intent-*/`. If creation or removal cannot be reconciled,
it retains that directory and stops scheduling further domains and tiers. The intent and any observed
identity are available for diagnosis.

---

## 2. Custom Base Image

### Building (`--prepare`)

The custom base image `mvm-test-runner:<mvm-version>` is built once and cached:

```
1. Create builder VM from ubuntu-minimal:noble
2. Stage the release candidate outside `/usr/local/bin` and run `sudo <candidate> host install-system`
3. mvm cp tests/system/ → /tests/
4. apt-get install python3-pytest python3-pytest-timeout qemu-utils fakeroot nftables iptables zstd htop build-essential bc bison flex libncurses-dev libssl-dev libelf-dev pkg-config git curl dwarves cloud-image-utils util-linux
5. Add runner to mvm, kvm groups
6. Initialize through exact `sudo /usr/local/bin/mvm host init`; chown `/tests` to runner
7. Mount the shared volume, run unprivileged `/usr/local/bin/mvm init --binary-version 1.17.0`, then pull remaining
   images and kernels through the same exact installed binary
8. apt-get clean
9. mvm vm stop (graceful stop)
10. mvm image import mvm-test-runner:<version> <builder-vm> --default --skip-optimization
11. Destroy builder VM
```

### Contents

| Item | Location in image | Purpose |
|------|-------------------|---------|
| installed mvm binary | `/usr/local/bin/mvm` | The release candidate installed through the administrator bootstrap route |
| staged release candidate | `/opt/mvmctl-test/mvm-candidate` | Root-owned source used only to exercise `host install-system`; tests do not use it as the CLI |
| System tests | `/tests/system/<domain>/` | All `tests/system/` files |
| python3-pytest, python3-pytest-timeout | System packages | Test runner and timeout plugin, installed through the checked apt command |
| qemu-utils | System package | Volume/disk operations in T2 tests |
| fakeroot | System package | Preserving tarball ownership when pulling tar-rootfs images inside the runner VM |
| nftables, iptables | System packages | Installed by the current runner-image builder for diagnostics and older test tooling; the 0.3.0 candidate applies nftables through the Go library and does not use either CLI as its firewall backend. |
| build-essential, bc, bison, flex, libncurses-dev, libssl-dev, libelf-dev, pkg-config, git, curl, dwarves | System packages | Kernel compilation in Tier 3 `kernel_build` tests |
| cloud-image-utils | System package | Cloud-init ISO generation for `--cloud-init-mode iso` tests |
| util-linux | System package | Provides `script` so interactive exec tests run with a real PTY |

### Caching

- Rebuilt only when the candidate version changes (an isolated version probe executes `MVM_CANDIDATE_BINARY`, never
  the outer controller).
- `--rebuild` forces rebuild (removes image first, then recreates).
- Image is versioned as `mvm-test-runner:<mvm-version>` — multiple versions can coexist.

### Imported Runner-Kernel Binding

The optional paired inputs `MVM_RUNNER_KERNEL_ID` and `MVM_RUNNER_KERNEL_SHA256` bind an already imported
custom Linux 7.0.11/x86_64 ELF in the controller's managed cache. The orchestrator checks typed inspection,
canonical no-follow file identity, content SHA and the derived kernel ID before preparation effects and before
each runner creation. It selects that full ID explicitly in builder, prep T1, prep T2 and normal T1/T2 creation;
there is no official pull/default fallback on this path.

The imported path uses `mvm-test-runner-kernel-<full-id>:<candidate-version>`, leaving the stock image key
separate. A closed build-input receipt at `/opt/mvmctl-test/base-inputs.json` binds candidate version/content
SHA and kernel ID/ELF SHA/version/architecture/build ID. Reused runners must match it before candidate
initialization. The receipt records inputs, not a qualification verdict.

Explicit `--prepare` or `--rebuild` first creates and qualifies the reusable imported-kernel base. Ordinary T1/T2
execution may reuse one present cached image with the exact imported-kernel key and candidate version without either
flag. Missing or stale backing and ambiguous image identity are refused rather than automatically built.
`--skip-volume-check` remains rejected. Combining `--image` or `--volume` with imported T1/T2 execution still
requires `--prepare` or `--rebuild`; `--image` alone is not a qualification gate.

Every spawned imported T1/T2 runner validates its closed baked receipt before candidate initialization, then checks
the selected kernel, live Linux version/GNU build ID against the hash-bound ELF and installed-candidate nftables
readiness before tests. Explicit preparation retains its two sequential smoke journeys and explicit local-mirror
reads. Cached execution does not repeat the full preparation workflow or qualify the complete matrix.
Administrator installation, user initialization, mirror checks and owned cleanup remain required. The binding
does not replace physical resource admission or complete system-test outcomes. Omission retains the stock
official-kernel workflow. See [the run guide](development/HOW_TO_RUN_SYSTEM_TESTS.md#using-an-already-imported-runner-kernel)
for the scoped invocation.

---

## 3. Three Tiers

T1/T2 runner VMs use the installed outer controller's selected Firecracker/Jailer pair and the
**`official:7.0.11`** kernel built by mvmctl. The candidate inside each runner pins the approved **1.17.0** pair;
this does not upgrade the outer controller or qualify the new pair. The asset advertises `nftables`, `tuntap`, `kvm`,
and `btrfs`, but that feature list does not prove the bridge-family nftables capability required by the 0.3.0 firewall.

| Tier | Runs inside VM | Shared volume | Nested KVM | Runner VM kernel | What's tested |
|------|---------------|---------------|------------|-----------------|---------------|
| **1** | Yes — `mvm exec -- pytest ...` | Yes (mounted at `/mnt`) | Not needed | `official:7.0.11`; verify bridge capability on the exact image | Host-level CLI: help, config, init, cache, keys, invariants, bin, images, kernel, network, host, run |
| **2** | Yes — `mvm exec -- pytest ...` | Yes (mounted at `/mnt`) | Yes | `official:7.0.11`; verify bridge capability on the exact image | VM lifecycle: volume, vm_lifecycle, vm_data_persistence, Jailer/cgroups, routed policies, ssh, console, exec, logs, full_journeys, nftables |
| **3** | No — runs directly on host | Host mirror | Yes (host KVM) | N/A (host-direct) | fresh_env, nested_isolated, snapshot_load, snapshot_rootfs, volume_hotplug, cp, kernel_build, env |

**0.3.0 runner-kernel gate:** The cached image used on 2026-09-26 rejected bridge-family nftables despite accepting
inet tables; its network and policy results cannot qualify the release. On 2026-09-27, the named `mvmctl-030-test`
runner was replaced with a rebuilt bridge-capable 7.0.11 kernel. Its installed candidate reports
`data.dependencies.nftables_available: true` through `mvm host info --json`, and a bridge-table create/list/delete probe passed. The orchestrator
must still prove that capability on every newly provisioned runner image before network, firewall, or policy results
count as release evidence; the feature list alone is insufficient.

---

## 4. The Shared Read-Only Asset Volume

### Creating the Volume (`--prepare` or `ensure_shared_volume`)

The host asset mirror (`~/.cache/mvm-asset-mirror/`) is the source of truth. A shareable read-only volume is created
once and reused across test runs. For a 0.3.0 controller, its fresh source must be the exact canonical
`${MVM_CACHE_DIR:-~/.cache/mvmctl}/volumes/<volume-id>.raw` path, bound to the inspected 64-character volume ID.
The older outer controller's bare JSON response and `volumes/asset-mirror.raw` source remain supported by the QA
orchestrator; this does not add a product-state migration path.

After protection, inspection deliberately hides the source path. The orchestrator reuses backing only when the
versioned response binds the volume ID to explicit protected accounting; an empty path is not a stale-volume signal.
It never formats or reseeds that protected backing or the old caller-owned staging file. An explicit `--volume` or
`--rebuild` requests removal through the controller using the exact inspected volume ID, then creates and seeds a new
volume only after removal succeeds. Retained root references or uncertain source identity can refuse removal; the
orchestrator must stop rather than bypass that refusal. Stop and remove test VMs that retain the volume before
rebuilding. Unprotected stale records can be recreated only after successful cleanup leaves their exact source path
absent. Unexpected paths and leftover files, directories or symlinks fail closed.

This volume is a point-in-time copy, not a writable cache. The product downloader can fall back to the fixed upstream
URL after a checksum mismatch, but the system-test runner treats that fallback and HTTP-downloaded mirror
auto-population as qualification failures. Every builder artifact pull must emit explicit local-mirror-read evidence;
its bounded captured output is retained for diagnosis. Repair the writable host mirror, then use `--volume` to recreate
the shared copy. Checksum/version metadata may still be fetched upstream even when the large artifact is served locally.

```bash
mvm volume create asset-mirror 6G --shareable --read-only --writeback
# Populated without sudo or a host mount. The runner pins the canonical regular
# file with component-by-component O_NOFOLLOW traversal and passes that fd:
mkfs.ext4 -F -d ~/.cache/mvm-asset-mirror /proc/self/fd/<pinned-volume-fd>
```

### Volume Semantics

Because `asset-mirror` has `IsShareable=true` and `IsReadOnly=true`:
- **Attach**: mvmctl leaves `Status = VolumeStatusAvailable` (no `VMID` set).
- **Detach**: no-op at the DB level.
- **Firecracker**: receives the drive config with `is_read_only: true`.
- **Multiple VMs**: each VM opens the same file with `O_RDONLY` — Linux allows this, Firecracker has no locking.
- **Removal**: only with `--force` (no attachment tracking).

### Contents

| Asset | Size | Purpose |
|-------|------|---------|
| `vmlinux-*` (firecracker kernels) | ~30 MB | Default kernel for test VMs |
| `alpine:3.23` image | ~8 MB | Fast VM creation |
| `ubuntu:noble` image | ~600 MB | Heavier tests (SSH, nested virt) |
| `firecracker-v1.17.0` tarball | ~7.5 MB compressed | Approved Firecracker/Jailer launch pair; runtime qualification required |
| `firecracker-v1.16.0` tarball | ~20 MB | Audited archive-management tests only; not a VM-launch fallback |

---

## 5. Tier 1: Host-Level CLI Operations

### Domains
- `cli/test_cli.py`
- `config/test_config.py`
- `init/test_init.py`
- `cache/test_cache.py`
- `keys/test_keys.py`
- `invariants/test_invariants.py`
- `bin/test_bin.py`
- `images/test_images.py`
- `kernel/test_kernel_import.py`
- `network/test_network.py`
- `host/test_host.py`
- `run/test_run.py`

### Runner VM Spec

All T1 runner VMs use the same Firecracker/kernel as T2 (for consistency — they are built from the same base image and created by the same orchestrator):

- **Hypervisor:** The installed outer controller's selected Firecracker/Jailer pair
- **Kernel:** `official:7.0.11` (features: `nftables`, `tuntap`, `kvm`, `btrfs`)
- **Resources:** 2 vCPU, 1024 MB RAM, 9 GB disk
- **Network:** `sys-test-net` (the outer controller's runner network; do not infer inner-candidate namespace isolation from this attachment)
- **Volume:** `asset-mirror` (shared RO, mounted at `/dev/vdb`)

The `kvm` feature is unused for T1 tests (they never create nested VMs), but it has no negative effect. Using a single kernel for both tiers avoids an extra build.

### Provisioning Flow

```bash
mvm vm create <vm-name> --image mvm-test-runner:<version> \
  --kernel official:7.0.11 \
  --user runner --vcpu 2 --mem 1024 --disk-size 9G \
  --network sys-test-net --nested-virt --volume asset-mirror

mvm exec <vm-name> --user runner --timeout 60 -- \
  "sudo mkdir -p /mnt && sudo mount /dev/vdb /mnt && \
   MVM_ASSET_MIRROR=/mnt /usr/local/bin/mvm init --non-interactive \
   --binary-version 1.17.0"
```

### Test Execution

```bash
mvm exec <vm-name> --user runner --timeout 600 -- \
  "cd / && MVM_ASSET_MIRROR=/mnt python3 -m pytest \
   /tests/system/cli/test_cli.py --tb=short -q"
```

---

## 6. Tier 2: VM Creation/Interaction

### Domains
- `volume/test_volume.py`
- `vm/test_vm_lifecycle.py`
- `vm/test_vm_data_persistence.py`
- `vm/test_jailer.py`
- `vm/test_cgroup.py`
- `ssh/test_ssh.py`
- `console/test_console.py`
- `exec/test_exec.py`
- `logs/test_logs.py`
- `full_journeys/test_full_journeys.py` (Tier 2)
- `network/test_nftables.py`
- `network/test_policies.py`

### Runner VM Spec

Same as T1, but with nested virt enabled (requires `kvm` in the kernel — the `official:7.0.11` kernel has it):

The feature names in the runner specification do not prove bridge-family nftables support. The named
`mvmctl-030-test` runner now has a rebuilt bridge-capable kernel, but orchestrator-created runners require their own
capability check before network and policy Tier 2 results can qualify the 0.3.0 firewall.

- **Hypervisor:** The installed outer controller's selected Firecracker/Jailer pair
- **Kernel:** `official:7.0.11` (features: `nftables`, `tuntap`, `kvm`, `btrfs`)
- **Resources:** 4 vCPU, 4096 MB RAM, 9 GB disk (more resources for running nested Firecracker VMs).
- **Network:** `sys-test-net` (the outer controller's runner network; inner-candidate network isolation requires separate Tier 2 evidence).
- **Nested virt:** Enabled (`--nested-virt`).
- **Volume:** `asset-mirror` (shared RO, mounted at `/dev/vdb`).

### Provisioning Flow

```bash
mvm vm create <vm-name> --image mvm-test-runner:<version> \
  --kernel official:7.0.11 \
  --user runner --vcpu 4 --mem 4096 --disk-size 9G \
  --network sys-test-net --nested-virt --volume asset-mirror
```

### Asset Registration (Cache Hits)

After init, asset pulls are cache hits against the shared volume:

```bash
mvm exec <vm-name> --user runner --timeout 120 -- \
  "MVM_ASSET_MIRROR=/mnt /usr/local/bin/mvm kernel pull --type firecracker --version v1.15 --default"
mvm exec <vm-name> --user runner --timeout 120 -- \
  "MVM_ASSET_MIRROR=/mnt /usr/local/bin/mvm image pull alpine:3.23"
mvm exec <vm-name> --user runner --timeout 120 -- \
  "MVM_ASSET_MIRROR=/mnt /usr/local/bin/mvm image pull ubuntu:noble"
mvm exec <vm-name> --user runner --timeout 120 -- \
  "MVM_ASSET_MIRROR=/mnt /usr/local/bin/mvm bin pull firecracker:1.17.0 --default --force"
```

---

## 7. Tier 3: Host-Level Domains (No Runner VM)

### Domains
- `vm/test_vm_fresh_env.py` — full fresh-environment pipeline + nested virt negative case (consolidated from former `test_vm_nested_virt.py`).
- `vm/test_vm_nested_isolated.py` — triple-nested VM tests.
- `vm/test_vm_snapshot_load.py` — snapshot lifecycle.
- `vm/test_vm_snapshot_rootfs_independence.py` — restored VM rootfs is independent of source VM.
- `volume/test_volume_hotplug.py` — PCI hotplug (requires Firecracker dev-preview, does not work reliably nested).
- `kernel/test_kernel.py` — kernel build tests (need full KVM host access).
- `cp/test_cp.py` — vsock agent file copy (some paths reject nested virt).
- `env/test_env.py` — env workflow apply/destroy/diff (creates resources via spec; running inside a runner VM would add unnecessary nesting for orchestration tests).

### Why These Run on the Host

These tests **create VMs as part of their own logic**. Running them inside a runner VM adds:
- Unnecessary nesting (VM → VM → VM for nested virt).
- Extra resource overhead.
- No benefit — these tests manage their own environments. Some (like hotplug and kernel build) need direct KVM/device access that nested virt cannot provide.

### Execution

In ordinary mode, Tier 3 runs on the outer host and may create or destroy host VMs, kernels,
images, networks, and volumes. The orchestrator rejects Tier 3 before work
unless `--host-direct` acknowledges outer-host mutation. Release mode also
requires an unfiltered full matrix, explicit-version rebuild, safe canonical
system-binary metadata, and candidate/controller content and version identity.
Run it only on a dedicated clean qualification host or disposable outer VM
after `host install-system`. The remaining Task 17 inventory/cleanup work still
blocks safe evidence on a workstation with pre-existing mvmctl resources.

```bash
# Run directly on the host
cd tests/system
MVM_ASSET_MIRROR=~/.cache/mvm-asset-mirror \
  python3 -m pytest volume/test_volume_hotplug.py --tb=short -q
```

---

## 8. How Tests Call `mvm`

Since tests run inside the VM (Tier 1/2), they invoke the exact installed system binary directly. PATH lookup is not
release evidence because it could select a developer or stale binary.

### Inside the test VM

```python
import subprocess

def test_help():
    result = subprocess.run(
        ["/usr/local/bin/mvm", "help"], capture_output=True, text=True
    )
    assert result.returncode == 0
    assert "Usage:" in result.stdout
```

### conftest.py helpers

The conftest provides `_run_mvm` as a convenience wrapper:

```python
def _run_mvm(
    vm_name: str, *args: str, check: bool = True, timeout: int = 60
) -> subprocess.CompletedProcess[str]:
    """Run the installed mvm CLI. vm_name is ignored inside the test VM."""
    cmd = ["/usr/local/bin/mvm", *args]
    return subprocess.run(
        cmd, capture_output=True, text=True,
        timeout=timeout + 30,
        env={**os.environ, "NO_COLOR": "1"},
    )
```

The `vm_name` parameter is retained by the shared helper but is not used because commands already run inside the target
VM. The orchestrator sets `MVM_TEST_VM` to the VM name for test introspection if needed. The outer orchestrator may use
the requested release-candidate artifact, but every T1/T2 assertion runs the artifact installed at
`/usr/local/bin/mvm`.

T1/T2 remote pytest commands also set `MVM_TEST_QUALIFICATION_HOST` to that exact provisioned runner name.
Administrator bridge, import-receiver and Firecracker fault helpers require this explicit value to match
`MVM_TEST_VM`; the bridge helper additionally matches its fixture's runner. This is a test-safety opt-in,
not a substitute for root-authority, boot, namespace, process and resource-identity checks. Host-direct
execution receives no automatic opt-in. Direct disposable-runner qualification must explicitly bind both
variables to the approved runner name; a literal `mvmctl-030-test` restriction is no longer baked into tests.

---

## 9. Python Orchestrator (`scripts/run-system-tests.py`)

### Usage

```bash
# Build base image + smoke test
MVM_ASSET_MIRROR=~/.cache/mvm-asset-mirror \
  MVM_BINARY=/usr/local/bin/mvm MVM_CANDIDATE_BINARY=./dist/mvm \
  python3 scripts/run-system-tests.py --prepare

# Run all domains only on a dedicated clean qualification host/outer VM
MVM_ASSET_MIRROR=~/.cache/mvm-asset-mirror \
  MVM_BINARY=/usr/local/bin/mvm MVM_CANDIDATE_BINARY=./dist/mvm \
  python3 scripts/run-system-tests.py --host-direct --all

# Release qualification on a dedicated clean qualification host or outer VM.
# Complete the named-runner reboot journey and use its closed task directory.
MVM_BINARY=/usr/local/bin/mvm \
  MVM_CANDIDATE_BINARY=./dist/mvm \
  MVM_ASSET_MIRROR=~/.cache/mvm-asset-mirror \
  python3 scripts/run-system-tests.py \
  --release-qualification --host-direct --rebuild \
  --candidate-version 0.3.0-rc.1 --all \
  --host-reboot-task /absolute/path/to/closed-host-reboot-task

# Run specific domains
python3 scripts/run-system-tests.py cli network
python3 scripts/run-system-tests.py --host-direct fresh_env

# Push fresh test files (no rebuild needed)
python3 scripts/run-system-tests.py cli --push

# Run only specific tiers
python3 scripts/run-system-tests.py --tier 1
python3 scripts/run-system-tests.py --tier 2
python3 scripts/run-system-tests.py --host-direct --tier 3
python3 scripts/run-system-tests.py --tier 2,1
```

### Explicit Existing Qualification VM

[ADR-0012](adr/0012-unified-test-architecture.md#explicit-existing-qualification-vm) permits an opt-in retained
qualification VM. `--qualification-vm mvmctl-030-test` and `--qualification-namespace` select an exact existing VM,
boot, non-root operator and preseeded cache/config/mirror. The installed root-owned candidate and approved
Firecracker/Jailer pair must already be present; the outer controller remains separate. This mode stages and
binds test source, but does not provision, install, prepare a shared volume or destroy the target.

Domains execute serially and stop on the first failure. Their registered tiers do not change: a Tier 3 scenario
may execute remotely only when nesting represents its required behavior. This is not bare-metal qualification
and does not use `--host-direct`. No fixture privilege, root-fault admission or reboot requirement is waived.
Supported domains are `floating_ip`, `env` and `floating_ip_worker_fault`. Only the worker-fault domain requires
the separately installed fixed root-owned observer fixture. Mode implementation and live qualification are separate gates.

Full-registry collection uses `--collect-release-nodes`; execution requires positional domains and
`--record-evidence`, with the existing exact-remainder flags when selecting nodes. The same strict native/JSON/
JUnit/node checks and full selected-remainder accounting apply. Retained-target proof binds identity before and
after execution and records retention separately from destruction. A failed or unexecuted remainder stays
incomplete; retaining a VM is neither cleanup proof nor permission to reuse uncertain state.

The [run guide](development/HOW_TO_RUN_SYSTEM_TESTS.md#48-reuse-an-explicit-qualification-vm) specifies the
namespace contract and invocation. Ordinary per-domain provisioning and destruction remain the default.

### Script Flow

```
1. Parse args and reject Tier 3 without `--host-direct` before any work
2. In `--release-qualification`, require the unfiltered full-matrix flags, rebuild the explicit-version candidate, and
   verify exact candidate/controller metadata, descriptors, SHA-256, and strict version before resource preparation
3. --prepare mode:
     a. Probe the candidate version in isolated cache/config/temp directories
     b. Ensure shared volume + network
     c. Install the staged candidate through `host install-system`, then build the custom base image (or skip if cached)
     d. Create T1 smoke VM → mount volume → mvm init → destroy
     e. Create T2 smoke VM → mount volume → mvm init → pull cache hit → destroy
4. Normal run mode:
     a. Detect the candidate version without invoking the outer controller
     b. Ensure shared volume + network
     c. Select domains based on args/tier flags
     d. T1 + T2 in parallel (ThreadPoolExecutor):
          Create VM from the candidate-qualified base image → mount volume → pinned mvm init →
          [--push: mvm cp tests/system] →
          mvm exec -- python3 -m pytest ... → retrieve/strictly validate bounded outcome report →
          checked report cleanup →
          destroy VM
     e. T3 sequentially on the dedicated clean qualification host:
          pytest tests/system/<domain>/ → strictly validate private local outcome report → checked cleanup
5. Print summary: X passed, Y failed, Z total
```

Parallel scheduling waits up to 900 seconds for the next completed T1 domain, or 6,000 seconds for T2.
The T2 allowance budgets 4,200 seconds for provisioning/setup, 960 seconds for the remote pytest caller,
and 840 seconds for pushes, reporting and cleanup. Each wait restarts after a completion: this is a
completion-gap limit, not an absolute deadline for each worker or the whole batch. On expiry, queued
work is canceled and active workers are joined before continuing; affected domains remain failed even
if a worker later returns success. Joining active workers can extend the elapsed time beyond the gap limit.

The pytest hook is inactive outside orchestrated runs. When enabled, it records selected items separately from collection
errors and deselections and classifies setup/teardown failures as errors. T1/T2 retrieve at most 4,097 bytes from the
fixed per-runner report path before checked deletion. T3 uses a private temporary directory and no-follow bounded local
read. A missing, malformed, duplicate/case-colliding, unknown-field, oversized, inconsistent, or uncleared report fails
the domain even if pytest returned zero; the failure output retains pytest stdout/stderr and the exact validation reason.

See [RC_QA.md](RC_QA.md) for the full flags reference, setup workflow, and
execution examples used during release qualification.

---

## 10. File Layout

```
tests/system/
├── conftest.py              ← _run_mvm helper plus opt-in exact outcome report
├── pytest.ini               ← Markers
├── __init__.py
│
├── cli/test_cli.py          ← TIER 1
├── config/test_config.py    ← TIER 1
├── init/test_init.py        ← TIER 1
├── cache/test_cache.py      ← TIER 1 (destructive prune/clean classes TIER 2)
├── keys/test_keys.py        ← TIER 1
├── invariants/test_invariants.py  ← TIER 1
│
├── network/test_network.py  ← TIER 1 (TestNetworkEdgeCases class TIER 2)
├── network/test_nftables.py ← TIER 2
├── bin/test_bin.py          ← TIER 1
├── images/test_images.py    ← TIER 1 (advanced-flag / import classes TIER 2)
├── kernel/test_kernel.py    ← TIER 1/2/3 mixed (basic ops TIER 1, pull-advanced-class TIER 2, kernel build classes TIER 3)
├── kernel/test_kernel_import.py   ← TIER 1
├── host/test_host.py        ← TIER 1
├── host/test_system_install.py ← TIER 1 (installed release-candidate contract)
├── run/test_run.py          ← TIER 1
│
├── volume/test_volume.py    ← TIER 2 (needs nested virt)
├── volume/test_volume_hotplug.py  ← TIER 3 (FC PCI hotplug dev-preview)
├── vm/test_vm_lifecycle.py  ← TIER 2
├── ssh/test_ssh.py          ← TIER 2
├── cp/test_cp.py            ← TIER 3 (vsock agent path rejection nested)
├── console/test_console.py  ← TIER 2
├── exec/test_exec.py        ← TIER 2 (requires nested virt, module-scoped VM)
├── logs/test_logs.py        ← TIER 2
├── full_journeys/test_full_journeys.py  ← TIER 2
├── env/test_env.py          ← TIER 3
│
├── vm/test_vm_data_persistence.py  ← TIER 2 (data persistence after snapshot/restore)
├── vm/test_vm_nested_isolated.py  ← TIER 3
├── vm/test_vm_fresh_env.py        ← TIER 3
├── vm/test_vm_snapshot_load.py    ← TIER 3
├── vm/test_vm_snapshot_rootfs_independence.py  ← TIER 3
│
├── COVERAGE_MATRIX.md       ← Coverage tracking
```

---

## 11. Per-Domain Tier Classification

| Domain | Tier | Test Files | Notes |
|--------|------|-----------|-------|
| cli | 1 | `test_cli.py` | Host-level CLI tests |
| config | 1 | `test_config.py` | Config file I/O |
| init | 1 | `test_init.py` | Init lifecycle |
| cache | 1 | `test_cache.py` | Cache operations; destructive prune/clean test classes marked `tier2` |
| keys | 1 | `test_keys.py` | SSH key management |
| invariants | 1 | `test_invariants.py` | State invariants |
| bin | 1 | `test_bin.py` | Binary pull/management |
| images | 1 | `test_images.py` | Image pull/import; advanced-flag and import-disable-detector classes marked `tier2` |
| kernel | 1 | `test_kernel_import.py` | Kernel import — Tier 1 |
| network | 1 | `test_network.py` | Network creation (TestNetworkEdgeCases class marked `tier2`) |
| nftables | 2 | `test_nftables.py` | Nftables firewall backend and atomic rule sync — needs nested virt |
| policies | 2 | `test_policies.py` | Typed same-/cross-network TCP network-source grants and directional source-VM UDP grants, with exact allow/revoke behavior — needs nested KVM and bridge-family nftables |
| host | 1 | `test_host.py` | Host info/status |
| system_install | 1 | `test_system_install.py` | Root-owned system install path, metadata, routing, and failure safety |
| run | 1 | `test_run.py` | Service subprocesses |
| volume | 2 | `test_volume.py` | Volume lifecycle |
| vm_lifecycle | 2 | `test_vm_lifecycle.py` | VM create/start/stop/pause |
| jailer | 2 | `test_jailer.py`, `test_cgroup.py` | Canonical Jailer containment and cgroup-v2 enforcement — needs nested virt |
| ssh | 2 | `test_ssh.py` | SSH into VMs |
| console | 2 | `test_console.py` | Root-observed relay lifecycle, live PTY attachment, caller PID-mirror isolation and preexisting counterfeit socket-peer rejection |
| exec | 2 | `test_exec.py`, `test_vm_to_vm_exec.py` | Host-to-VM vsock commands and directional VM-to-VM grants, including endpoint renewal, interruption cleanup and redacted audit — needs nested virt |
| logs | 2 | `test_logs.py` | Log retrieval |
| full_journeys | 2 | `test_full_journeys.py` | Multi-step scenarios |
| env | 3 | `test_env.py` | Environment workflow (apply/destroy/diff) — runs host-direct because creating VMs via env spec adds unnecessary nesting |
| volume_hotplug | 3 | `test_volume_hotplug.py` | PCI hotplug (needs host KVM — FC dev-preview, broken nested) |
| cp | 3 | `test_cp.py` | File copy to/from VMs (vsock agent path rejection nested) |
| vm_data_persistence | 2 | `test_vm_data_persistence.py` | Data persistence after snapshot/restore — uses runner VM + nested KVM |
| nested_isolated | 3 | `test_vm_nested_isolated.py` | Host-only, triple-nested |
| fresh_env | 3 | `test_vm_fresh_env.py` | Host-only. Includes the negative case from former `test_vm_nested_virt.py`. |
| snapshot_load | 3 | `test_vm_snapshot_load.py` | Host-only |
| snapshot_rootfs | 3 | `test_vm_snapshot_rootfs_independence.py` | Host-only — verifies restored VM rootfs is independent of source and other restored VMs |
| kernel_build | 3 | `test_kernel.py` | Kernel build tests — needs full KVM host access (Tier 3 only) |

---

## 12. Fixture Scoping Strategy

Image cases use a private function-scoped workspace for raw imports and warm-image scratch. After the fixture's
image-record and backing-preservation assertions succeed, the outcome hook removes that exact workspace only if
setup, call and the complete teardown all passed. A failure, skip, XFAIL or XPASS retains the scratch for diagnosis;
another finalizer's failure also prevents removal. Cleanup pins directory identities, refuses a replaced root and
does not follow symlinks into external directories. A cleanup error fails teardown and appears in native, JSON and
JUnit outcomes. Successful scratch reclamation does not remove test reports or establish sufficient capacity for
transient copies; admit the selected workload against actual available storage separately.

Fixture scoping determines trade-offs between test speed and isolation. The following rules govern fixture scope decisions:

| Scope | Use Case | Examples |
|-------|----------|----------|
| **module** | Read-only state, no side effects across tests | Cache, keys, config tests |
| **function** | Tests that mutate shared state (VM state, PCI state, volumes) | Volume hotplug, snapshot, destructive tests |

### Rule: Mutating tests MUST use function-scoped fixtures

Any test that modifies Firecracker or kernel state (hotplug, snapshot, nested virt, PCI operations) **must** use a function-scoped fixture. Module-scoped VMs leak state across tests because:

- Firecracker is Developer Preview — hotplug/unplug does not fully reset PCI BARs.
- Nested VMs can leave orphaned managed namespaces, links, or firewall state after a failed teardown.
- Volume attachment state persists in Firecracker even after CLI-level detach.

**Exception:** If a domain's tests are read-only or create-zero-state resources (keys, config, images, kernels), module-scoped is acceptable to save ~60-120s per test instance.

---

## 13. Known-Limitation Patterns (xfail)

Firecracker itself has limitations (especially in Developer Preview features). When a test exercises a code path that Firecracker does not support, **do not silently skip**. Use `pytest.mark.xfail` with an explicit reason:

```python
@pytest.mark.xfail(
    reason="Firecracker v1.16 dev-preview hot-unplug does not fully reset PCI BARs; "
           "re-attaching the same volume to the same running VM fails virtio-blk probe."
)
def test_hotplug_re_attach_after_hot_unplug(self, ...):
    ...
```

### xfail rules

1. **Only xfail when the limitation is in a downstream dependency** (Firecracker, kernel, guest OS). Never xfail for bugs in mvmctl's own code.
2. **Always document the exact failure reason** so the marker can be removed when the dependency is fixed.
3. **An `xfail` is not silent** — the test still runs and collects result data. However, both XFAIL and XPASS block RC
   sign-off until the limitation is resolved or removed from the release requirements.
4. **No `pytest.skip()`** — conditional skipping is banned because it hides regressions. Use `xfail` to document known failures or restructure the test to expect the known error.

---

## 14. Guest-Side Test Patterns

When testing features that require interaction with the guest OS (PCI hotplug, block device discovery, virtio drivers), follow these patterns:

### Device discovery — use sysfs, not lspci

Minimal guest images (Alpine) may not have `lspci`. Use kernel-provided sysfs paths instead:

```python
# Instead of:
result = _run_mvm(..., "lspci -D | grep 'Virtio.*block'")

# Use:
result = _run_mvm(..., "readlink /sys/block/vdb/device/driver")
```

### Block device counting — use /sys/block

```python
def _count_virtio_block_devices(runner_vm, vm_name):
    result = _run_mvm(..., "ls /sys/block | grep '^vd[b-z]' | wc -l")
    ...
```

### Device-polling helpers

When waiting for a block device to appear, poll `/proc/partitions` (always available, no extra tools needed):

```python
def _wait_for_vdb(runner_vm, vm_name, timeout=10.0):
    """Poll guest /proc/partitions via vsock exec until vdb appears."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = _run_mvm(runner_vm, "vm", "exec", vm_name, ...,
                          "cat /proc/partitions", check=False, timeout=15)
        if result.returncode == 0 and "vdb" in result.stdout:
            return True
        time.sleep(0.5)
    return False
```

### Hardened device-name matching

Block device names (`vdb`, `vdc`) are not guaranteed across PCI remove/re-add cycles. Tests that must locate the hotplugged device should iterate `/sys/block/vd*` and identify the device by matching properties (size, serial, etc.) rather than hardcoding the name.

### Manual investigation pattern

When a hotplug or PCI device operation fails, the recommended investigation flow is:

1. **Reproduce manually** — create the VM, attach/detach, collect `/proc/partitions`, guest `dmesg`, and Firecracker logs.
2. **Isolate the layer** — does the failure happen at the Firecracker API level (HTTP 400/500) or the guest kernel level (driver probe fails)?
3. **Document the finding** — add an xfail marker with the precise error signature, or file a GitHub issue.
4. **Fix or work around** — either fix the product code, or document the limitation and xfail the test.

---

## 15. Per-File Compliance Checklist

Every test file in `tests/system/` MUST:

1. **Tests call the installed CLI directly** — Use `_run_mvm(...)` or exact
   `subprocess.run(["/usr/local/bin/mvm", ...])`. No PATH lookup, vsock proxy, or `mvm exec` nesting.

2. **Tier 3: Direct qualification-host calls only** — Tests that create VMs or check host state run directly on a
   dedicated clean qualification host or disposable outer VM, never a developer workstation with pre-existing state.

3. **No `os.path.exists` on VM filesystem paths** — Those paths are inside the VM (Tier 1/2). Tier 3 tests may check host paths.

4. **No direct SQLite connections** — Use `mvm` commands to query state.

5. **No `zzz_destructive/`** — Destructive tests go in their domain file with `@pytest.mark.destructive`.

6. **Clean up in `finally`** — Every resource created (VM, network, volume, key) must have a `try/finally` cleanup.

7. **Unique names** — Use `uuid` for resource names to avoid collisions across parallel domains.

8. **`pytestmark`** — Each file must have `pytestmark = [pytest.mark.system, pytest.mark.domain_xxx]`. A `pytest.mark.tier<N>` marker at module level is optional — the tier is determined by domain assignment in `scripts/run-system-tests.py`. Files containing test classes at a different tier MAY add class-level `pytestmark` entries (e.g., `pytest.mark.tier2`) to enable targeted filtering via `pytest -m "tier2"`.

9. **No `pytest.skip()`** — Conditional skipping is banned. Use `xfail` for known downstream limitations.

10. **Device discovery via sysfs, not lspci** — Guest-side device paths use `/sys/block`, `/proc/partitions`, or `readlink` on device symlinks. Avoid tools that may not be present in minimal guest images.

11. **Function-scoped fixture for state-mutating tests** — Tests that modify Firecracker/guest PCI state must use `@pytest.fixture` (function scope). Module-scoped is only acceptable for read-only or zero-state domains.

---

## 16. Parallelism Model

| Dimension | How it works |
|-----------|-------------|
| **T1 domains** | Parallel via `ThreadPoolExecutor`. Each domain gets its own VM. No shared state beyond the RO volume. |
| **T2 domains** | Parallel via `ThreadPoolExecutor`. Each domain gets its own VM with nested virt. Shared RO volume. |
| **T3 domains** | Sequential on host. Destructive tests need ordering. |
| **Within a domain** | Sequential within each VM. Test ordering matters (create → read → update → delete). |
| **Limits** | `--workers N` flag controls max parallel VMs. Default: 4. |

---
