#!/usr/bin/env bash
# ─── Build all distribution packages: .deb, .rpm, .pkg.tar.zst ──────────────
#
# Builds both amd64 and arm64 Debian/RPM packages and a native Arch package.
# Requires: Go 1.26+, debhelper, rpm-build (on Fedora), and the mvm binary
# already cross-compiled (or use --build-binaries to do it here).
#
# Usage:
#   ./scripts/build-packages.sh                    # uses existing dist/mvm*
#   ./scripts/build-packages.sh --build-binaries   # also builds from source
#   ./scripts/build-packages.sh --version X.Y.Z    # explicit version
#
# Output directory: ./dist/packages/
#
# =============================================================================

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
OUTPUT_DIR="${PROJECT_DIR}/dist/packages"
VERSION=""
artifacts=()

# ─── Parse flags ────────────────────────────────────────────────────────────

BUILD_BINARIES=false

while [[ $# -gt 0 ]]; do
  case "$1" in
    --build-binaries) BUILD_BINARIES=true; shift ;;
    --version)
      if [[ -z "${2:-}" ]]; then echo "ERROR: --version requires a value" >&2; exit 1; fi
      VERSION="$2"; shift 2 ;;
    --help|-h)
      sed -n '2,12p' "$0" | sed 's/^# \?//'; exit 0 ;;
    *) echo "ERROR: unknown argument: $1" >&2; exit 1 ;;
  esac
done

# ─── Resolve version ────────────────────────────────────────────────────────

if [[ -z "${VERSION}" ]]; then
  VERSION="$(cd "$PROJECT_DIR" && git describe --tags --dirty --always 2>/dev/null || echo "0.0.0-dev")"
  VERSION="${VERSION#v}"
fi

if [[ ! "${VERSION}" =~ ^[[:alnum:]][[:alnum:].+-]*$ ]]; then
  echo "ERROR: invalid package version: ${VERSION}" >&2
  exit 1
fi

echo "==> Building packages for mvmctl v${VERSION}"
echo "    output: ${OUTPUT_DIR}"
mkdir -p "${OUTPUT_DIR}"

# ─── Build binaries ─────────────────────────────────────────────────────────

if [[ "$BUILD_BINARIES" == "true" ]]; then
  echo ""
  echo "==> Building binaries..."
  "${SCRIPT_DIR}/build.sh" release --arch all --version "${VERSION}"
fi

# Verify binaries exist
if [[ ! -f "${PROJECT_DIR}/dist/mvm" ]]; then
  echo "ERROR: dist/mvm not found. Build it first with: ./scripts/build.sh release --arch all" >&2
  exit 1
fi
if [[ ! -f "${PROJECT_DIR}/dist/mvm-arm64" ]]; then
  echo "ERROR: dist/mvm-arm64 not found. Build it first with: ./scripts/build.sh release --arch all" >&2
  exit 1
fi

# ─── Debian .deb packages ───────────────────────────────────────────────────

build_deb() {
  local arch="$1"     # amd64 or arm64
  local binary="$2"   # path to mvm binary
  local pkgarch="$3"  # debian arch name

  echo ""
  echo "==> Building .deb (${arch})..."

  local builddir="${OUTPUT_DIR}/deb-build-${arch}"
  rm -rf "${builddir}"
  mkdir -p "${builddir}/debian" "${builddir}/dist" "${builddir}/docs"
  cp -r "${PROJECT_DIR}/packaging/debian/"* "${builddir}/debian/"
  sed -i "s/Architecture:.*/Architecture: ${pkgarch}/" "${builddir}/debian/control"
  cp "${binary}" "${builddir}/dist/mvm"
  cp "${PROJECT_DIR}/docs/mvm.1" "${builddir}/docs/"

  # Stage files for dpkg-deb. Using dpkg-deb instead of dpkg-buildpackage
  # avoids cross-architecture issues when packaging an arm64 binary on an
  # amd64 host (the usual case for the arm64 .deb build).
  local staging="${builddir}/staging"
  mkdir -p "${staging}/DEBIAN" "${staging}/usr/bin" "${staging}/usr/share/man/man1"
  cp "${binary}" "${staging}/usr/bin/mvm"
  chmod 755 "${staging}/usr/bin/mvm"
  cp "${PROJECT_DIR}/docs/mvm.1" "${staging}/usr/share/man/man1/"
  gzip -9 "${staging}/usr/share/man/man1/mvm.1"

  # Generate a minimal DEBIAN/control. We use dpkg-deb instead of
  # dpkg-buildpackage so the same amd64 host can package an arm64 binary
  # without needing a full cross-build toolchain.
  cat > "${staging}/DEBIAN/control" <<EOF
Package: mvmctl
Version: ${VERSION}-1
Section: utils
Priority: optional
Architecture: ${pkgarch}
Maintainer: AlanD20 <aland20@pm.me>
Depends: iproute2, qemu-utils, openssh-client, e2fsprogs, util-linux, passwd, sudo, procps, kmod, tar, fakeroot
Recommends: cloud-image-utils, libguestfs-tools | guestfs-tools
Description: MicroVM Manager - Container speed, VM isolation
 mvmctl is a production-grade CLI for managing microVMs on Linux.
 It handles VM lifecycle: downloading kernels/images, networking, VM creation,
 SSH access, log streaming, snapshots, and cleanup.
 .
 Features:
  - Firecracker microVM orchestration
  - Bridge/TAP networking with NAT
  - SSH key management
  - VM snapshots and state management
  - Cloud-init integration
  - Multiple kernel and image support
EOF

  local package="mvmctl_${VERSION}-1_${pkgarch}.deb"
  dpkg-deb --root-owner-group --build "${staging}" "${OUTPUT_DIR}/${package}"
  artifacts+=("${package}")

  rm -rf "${builddir}"
  echo "    done: ${package}"
}

build_deb "amd64" "${PROJECT_DIR}/dist/mvm" "amd64"
build_deb "arm64" "${PROJECT_DIR}/dist/mvm-arm64" "arm64"

# ─── RPM packages ───────────────────────────────────────────────────────────

build_rpm() {
  local arch="$1"      # x86_64 or aarch64
  local binary="$2"    # path to mvm binary
  local target="$3"    # rpmbuild --target value

  echo ""
  echo "==> Building .rpm (${arch})..."

  # Debian/Ubuntu hosts: rpmbuild is in the 'rpm' package
  if ! command -v rpmbuild &>/dev/null; then
    echo "    WARNING: rpmbuild not found, skipping .rpm build"
    echo "    Install with: sudo apt-get install rpm  (or dnf install rpm-build)"
    return
  fi

  local builddir="${OUTPUT_DIR}/rpmbuild-${arch}"
  rm -rf "${builddir}"
  mkdir -p "${builddir}"/{SPECS,SOURCES,BUILD,RPMS,SRPMS}
  cp "${PROJECT_DIR}/packaging/mvmctl.spec" "${builddir}/SPECS/"
  cp "${binary}" "${builddir}/SOURCES/mvm"
  cp "${PROJECT_DIR}/docs/mvm.1" "${builddir}/SOURCES/"
  cp "${PROJECT_DIR}/packaging/LICENSE" "${builddir}/SOURCES/"

  rpmbuild -bb --target "${target}" \
    --define "_topdir ${builddir}" \
    --define "version ${VERSION}" \
    "${builddir}/SPECS/mvmctl.spec" 2>&1 | tail -3
  local packages=("${builddir}/RPMS/${arch}/mvmctl-${VERSION}-1"*".${arch}.rpm")
  if [[ ${#packages[@]} -ne 1 || ! -f "${packages[0]}" ]]; then
    echo "ERROR: expected one mvmctl RPM for ${VERSION} (${arch})" >&2
    return 1
  fi
  cp "${packages[0]}" "${OUTPUT_DIR}/"
  artifacts+=("${packages[0]##*/}")
  rm -rf "${builddir}"
  echo "    done: ${packages[0]##*/}"
}

build_rpm "x86_64" "${PROJECT_DIR}/dist/mvm" "x86_64"
build_rpm "aarch64" "${PROJECT_DIR}/dist/mvm-arm64" "aarch64"

# ─── Arch Linux .pkg.tar.zst ─────────────────────────────────────────────────

build_arch() (
  local arch="$1" package="$2"
  local stage
  stage="$(mktemp -d "${OUTPUT_DIR}/.arch-build.XXXXXXXX")"
  trap 'rm -rf -- "${stage}"' EXIT

  cp "${PROJECT_DIR}/dist/mvm" "${stage}/mvm-${VERSION}-x86_64"
  cp "${PROJECT_DIR}/dist/mvm-arm64" "${stage}/mvm-${VERSION}-aarch64"
  cp "${PROJECT_DIR}/docs/mvm.1" "${stage}/mvm.1-${VERSION}"

  local manpage_hash amd64_hash arm64_hash
  manpage_hash="$(sha256sum < "${stage}/mvm.1-${VERSION}")"
  amd64_hash="$(sha256sum < "${stage}/mvm-${VERSION}-x86_64")"
  arm64_hash="$(sha256sum < "${stage}/mvm-${VERSION}-aarch64")"

  # Both builders consume the same recipe and verify exactly the staged sources.
  sed -e "s/^pkgver=.*/pkgver=${VERSION}/" \
      -e "s/^_sha256_manpage=.*/_sha256_manpage='${manpage_hash%% *}'/" \
      -e "s/^_sha256_x86_64=.*/_sha256_x86_64='${amd64_hash%% *}'/" \
      -e "s/^_sha256_aarch64=.*/_sha256_aarch64='${arm64_hash%% *}'/" \
      -e 's|::https://[^"]*||' \
      "${PROJECT_DIR}/packaging/PKGBUILD" > "${stage}/PKGBUILD"

  if command -v makepkg &>/dev/null; then
    cd "${stage}"
    makepkg --noconfirm --nodeps \
      "BUILDDIR=${stage}" "SRCDEST=${stage}" "PKGDEST=${stage}" "LOGDEST=${stage}" \
      PKGEXT=.pkg.tar.zst
  else
    # Keep the host stage read-only in the container and write the result as the caller.
    docker run -i --rm --platform linux/amd64 -v "${stage}:/sources:ro,Z" \
      archlinux:latest bash -s -- "${package}" > "${stage}/${package}" <<'DOCKEREOF'
set -euo pipefail
exec 3>&1 >&2
pacman -Syu --noconfirm base-devel
useradd -m build
build_dir="$(mktemp -d)"
cp /sources/PKGBUILD /sources/mvm-* /sources/mvm.1-* "${build_dir}/"
chown -R build:build "${build_dir}"
cd "${build_dir}"
runuser -u build -- makepkg --noconfirm --nodeps PKGEXT=.pkg.tar.zst
cat -- "$1" >&3
DOCKEREOF
  fi
  if [[ ! -s "${stage}/${package}" ]]; then
    echo "ERROR: expected Arch package ${package} for ${arch}" >&2
    exit 1
  fi
  mv "${stage}/${package}" "${OUTPUT_DIR}/${package}"
)

arch="$(uname -m)"
if { [[ "${arch}" == x86_64 || "${arch}" == aarch64 ]] && command -v makepkg &>/dev/null; } ||
   { [[ "${arch}" == x86_64 ]] && command -v docker &>/dev/null; }; then
  echo ""
  echo "==> Building Arch .pkg.tar.zst (${arch})..."
  package="mvmctl-bin-${VERSION}-1-${arch}.pkg.tar.zst"
  build_arch "${arch}" "${package}"
  artifacts+=("${package}")
else
  echo "    WARNING: no Arch builder for ${arch}, skipping .pkg.tar.zst"
fi

for binary in mvm mvm-arm64; do
  cp "${PROJECT_DIR}/dist/${binary}" "${OUTPUT_DIR}/"
  artifacts+=("${binary}")
done

# ─── Checksums ──────────────────────────────────────────────────────────────

echo ""
echo "==> Generating checksums..."
cd "${OUTPUT_DIR}"
sha256sum "${artifacts[@]}" > checksums.sha256
cat checksums.sha256

# ─── Summary ────────────────────────────────────────────────────────────────

echo ""
echo "=========================================="
echo " All packages built in ${OUTPUT_DIR}"
echo "=========================================="
ls -lh "${OUTPUT_DIR}/"
