# Release Process

This document covers how to release a new version of mvmctl from start to finish.

## Table of Contents

- [Prerequisites](#prerequisites)
- [Step 1: Verify Locally](#step-1-verify-locally)
- [Step 2: Bump the Version](#step-2-bump-the-version)
- [Step 3: Build and Verify After Bump](#step-3-build-and-verify-after-bump)
- [Step 4: Commit and Push](#step-4-commit-and-push)
- [Step 5: Tag and Push the Tag](#step-5-tag-and-push-the-tag)
- [Step 6: CI Pipeline](#step-6-ci-pipeline)
- [Step 7: Verify the Release](#step-7-verify-the-release)
- [Step 8: Update AUR Package](#step-8-update-aur-package)
- [Local Package Builds](#local-package-builds)
- [Cross-Compilation](#cross-compilation)
- [Issuing a Hotfix](#issuing-a-hotfix)
- [Yanking a Bad Release](#yanking-a-bad-release)

---

## Prerequisites

- **Go 1.26.3+** — local development and building (check with `go version`)
- **Linux (KVM-capable host)** — tests and valid binary
- **git** — tagging and pushing
---

## Step 1: Verify Locally

Run the full CI gate:

```bash
# Exact CI gates
go mod tidy && git diff --exit-code
test -z "$(gofmt -l .)"
test -z "$(golines --max-len=120 --no-reformat-tags --list-files \
  ./internal/ ./pkg/ ./cmd/)"
go generate ./internal/service/agent/...
git diff --exit-code
go vet ./...
bash scripts/run-go-ci-tests.sh

# Separately run the complete Jailer Go test binary as root inside an approved
# disposable local VM and retain its result before creating the release tag.

# Build the release candidate with an explicit identity
./scripts/build.sh release --version X.Y.Z --output dist/mvm

# The remaining commands mutate the outer host. Run them only on a dedicated
# clean qualification host or disposable outer VM.
sudo ./dist/mvm host install-system
sudo /usr/local/bin/mvm host init

MVM_ASSET_MIRROR=~/.cache/mvm-asset-mirror \
MVM_BINARY=/usr/local/bin/mvm MVM_CANDIDATE_BINARY=./dist/mvm \
  python3 scripts/run-system-tests.py \
  --release-qualification --host-direct --rebuild \
  --candidate-version X.Y.Z --all \
  --host-reboot-task /absolute/path/to/closed-host-reboot-task
```

Complete the [named-runner reboot journey](development/HOW_TO_RUN_SYSTEM_TESTS.md#47-explicit-named-runner-host-reboot-journey)
first and supply its closed task directory for strict POST evidence.

Every gate and every collected test must pass with zero skips/xfails/xpasses. If
system tests fail or omit a required case, investigate before proceeding. Do not
run the host-direct Tier 3 suite on a workstation with pre-existing mvmctl state.
`--host-direct` is explicit consent, not proof that cleanup is ownership-safe.

See [RC_QA.md](RC_QA.md) for test environment setup, the orchestrator script
reference, and tier execution details.

---

## Step 2: Bump the Version

```bash
# Bump version across all project files (requires version argument)
python3 scripts/bump-version.py X.Y.Z

# Preview changes first
python3 scripts/bump-version.py X.Y.Z --dry-run

# Bump and auto-commit
python3 scripts/bump-version.py X.Y.Z --commit
```

The script updates version strings in:
- `internal/lib/version/info.go` — Go source version defaults
- `packaging/mvmctl.spec` — RPM spec Version + `%changelog` entry
- `packaging/debian/changelog` — Debian changelog entry (created by bump-version.py if packaging/debian/ exists)
- `docs/mvm.1` — Man page `.TH` header version
- `CHANGELOG.md` — Moves `[Unreleased]` content to new version section

---

## Step 3: Build and Verify After Bump

```bash
# Build release binary (stripped, PIE, static, netgo/osusergo)
./scripts/build.sh release --version X.Y.Z

# Verify version output
./dist/mvm version
```

The build script (`scripts/build.sh`) is the canonical way to build. It supports:

| Mode | Command | Output | Use case |
|------|---------|--------|----------|
| Dev | `./scripts/build.sh dev` | `./mvm` | Local development (debuggable) |
| Release | `./scripts/build.sh release` | `./dist/mvm` | Production release (stripped, PIE) |
| Version | `./scripts/build.sh version` | stdout | Print resolved version |

Options:
- `--version X.Y.Z` — Explicit version (overrides auto-detection)
- `--output ./path` — Custom output path
- `--arch ARCH` — Target architecture: `amd64`, `arm64`, or `all` (default: host arch)

Version detection priority:
1. `--version X.Y.Z` flag
2. `GITHUB_REF_NAME` environment variable (CI — strips leading "v")
3. `git describe --tags --dirty --always`
4. Fallback: `"0.0.0-dev"`

---

## Step 4: Commit and Push

```bash
git add -A
git commit -m "release: vX.Y.Z"
git push origin main
```

---

## Step 5: Tag and Push the Tag

```bash
git tag vX.Y.Z
git push origin vX.Y.Z
```

---

## Step 6: CI Pipeline

The `release.yml` workflow runs on tag push (`v*.*.*`). It's a single pipeline:

1. **Test** — `go mod tidy`, `go vet ./...`, and the unprivileged Go selection in `scripts/run-go-ci-tests.sh` with coverage. The complete Jailer root-test result is a local pre-tag release gate, not a CI job.
2. **Build all packages** — runs `scripts/build-packages.sh --build-binaries --version X.Y.Z`
3. **Publish** — checks that the tagged changelog has exactly one nonempty `## [X.Y.Z]` section, then verifies
   the expected artifacts and their checksums before uploading them with the generated release notes.

The `build-packages.sh` script produces everything in `dist/packages/`:

```
dist/packages/
├── mvmctl_X.Y.Z-1_amd64.deb        # Debian/Ubuntu amd64
├── mvmctl_X.Y.Z-1_arm64.deb        # Debian/Ubuntu arm64
├── mvmctl-X.Y.Z-1.x86_64.rpm       # Fedora/RHEL x86_64
├── mvmctl-X.Y.Z-1.aarch64.rpm      # Fedora/RHEL aarch64
├── mvmctl-bin-X.Y.Z-1-x86_64.pkg.tar.zst  # Arch Linux x86_64
├── mvm                              # Standalone amd64 binary
├── mvm-arm64                        # Standalone arm64 binary
└── checksums.sha256                 # SHA256 for all artifacts
```

The workflow uploads these artifacts to the GitHub Release. Its CI smoke test checks the standalone binary's
version. Package-managed host initialization remains unqualified. The release body directs operators to the
standalone installer.

---

## Step 7: Verify the Release

Check the tag and the published release.

```bash
git tag -l 'vX.Y.Z'
gh release view vX.Y.Z
```

On a clean disposable runner, verify the supported installation route with the installer pinned to the published
version.

```bash
curl -fsSL https://mvmctl.aland20.com/install.sh | bash -s -- --version X.Y.Z
sudo /usr/local/bin/mvm host init
/usr/local/bin/mvm --version
```

---

## Step 8: Update AUR Package

After the GitHub release is published, update the AUR recipe with the published version and SHA-256 checksums
for both standalone binaries and the tagged man page. Run the updater on a machine with `makepkg` to generate
the matching `.SRCINFO`. This step maintains downstream package metadata. Use the standalone installer in
[Step 7](#step-7-verify-the-release) for the supported release installation.

```bash
# Preview changes
python3 scripts/post-release.py --aur --version X.Y.Z --dry-run

# Update the recipe and copy both files to ../mvmctl-bin/ if present
python3 scripts/post-release.py --aur --version X.Y.Z
```

Then commit and push the AUR repo:

```bash
cd ../mvmctl-bin
git commit -am 'aur: update to vX.Y.Z'
git push aur master
```

---

## Local Package Builds

### Option A: Self-hosted (recommended — mvmctl + Firecracker VMs)

Uses mvmctl's own Firecracker VMs to build everything in an isolated Ubuntu 24.04
environment — identical to what CI runs. No host build tools required.

```bash
# One command: provisions VM, builds binaries, builds all packages, retrieves artifacts
mvm env apply packaging/builder.yaml

# Output lands in dist/packages/
ls dist/packages/
```

The [`packaging/builder.yaml`](../packaging/builder.yaml) spec creates a single
Ubuntu 24.04 Firecracker VM, installs Go 1.26 + `debhelper` + `rpm` + Docker,
copies the project source, runs `build-packages.sh --build-binaries` inside it,
then retrieves the artifacts. The Arch `.pkg.tar.zst` is built in a Docker
`archlinux:latest` container within the VM (same approach as CI).

This is useful for:
- Testing the exact CI environment locally
- Building packages without installing build tools on the host
- Reproducing release artifacts in an isolated VM

### Option B: Direct (any Linux)

Requires build tools installed on the host.

```bash
# Full build from source (cross-compiles both arches)
./scripts/build-packages.sh --build-binaries --version X.Y.Z

# Or build packages from existing binaries (skip Go build)
./scripts/build-packages.sh --version X.Y.Z

# Output goes to dist/packages/
```

Requirements:
- **Debian packages**: `sudo apt-get install debhelper build-essential`
- **RPM packages**: `sudo apt-get install rpm` (Ubuntu) or `sudo dnf install rpm-build` (Fedora)
- **Arch packages** require native Arch Linux with `makepkg` and `base-devel`, or an x86_64 host with Docker.

---

## Cross-Compilation

Go cross-compilation is supported out of the box (`CGO_ENABLED=0`):

```bash
# Build for both architectures (one command)
./scripts/build.sh release --arch all

# Build for arm64 only
./scripts/build.sh release --arch arm64

# Build for amd64 only (default)
./scripts/build.sh release --arch amd64
```

The guest agent (vsock) is automatically cross-compiled and embedded for the target architecture.

**Limitations:**
- `makepkg` builds the package for its native architecture. Building the aarch64 Arch package requires native makepkg on an aarch64 host.
- `dpkg-buildpackage` uses `dh_strip` which can't strip cross-arch binaries — the `build-packages.sh` script handles this with `DEB_BUILD_OPTIONS=nostrip` for arm64

---

## Issuing a Hotfix

1. Create a branch from the release tag: `git checkout -b hotfix/vX.Y.Z+1 vX.Y.Z`
2. Apply the fix
3. Run the full CI gate (Step 1)
4. Bump the patch version (Step 2)
5. Commit, tag, push (Steps 4-5)

---

## Yanking a Bad Release

```bash
# Delete the remote tag
git push --delete origin vX.Y.Z

# Delete the local tag
git tag -d vX.Y.Z
```

Document the reason in the changelog or a GitHub release note.
