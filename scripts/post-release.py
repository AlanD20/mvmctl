#!/usr/bin/env python3
"""Post-release tasks executed after a GitHub release is published.

Downloads release artifacts, updates distribution packaging files,
and prepares downstream packages.

Usage:
    python scripts/post-release.py --aur           # Update AUR PKGBUILD (uses latest git tag)
    python scripts/post-release.py --aur --dry-run # Preview changes
    python scripts/post-release.py --help          # Show all flags
"""

import argparse
import hashlib
import re
import shutil
import subprocess
import sys
import tempfile
import urllib.request
from pathlib import Path

from common import (
    PROJECT_ROOT,
    print_banner,
    print_fail,
    print_info,
    print_success,
    print_warn,
)


def validate_semver(version: str) -> bool:
    """Validate version follows strict semver format (X.Y.Z)."""
    return re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version) is not None


def get_latest_tag(root: Path) -> str:
    """Get the latest git tag matching v*.*.*, stripping the v prefix."""
    try:
        result = subprocess.run(
            [
                "git",
                "-C",
                str(root),
                "describe",
                "--tags",
                "--abbrev=0",
                "--match",
                "v*",
            ],
            capture_output=True,
            text=True,
            check=True,
        )
        tag = result.stdout.strip()
        version = tag.removeprefix("v")
        if not validate_semver(version):
            print_fail(
                f"Latest tag '{tag}' does not contain a valid semver version."
            )
            sys.exit(1)
        return version
    except subprocess.CalledProcessError:
        print_fail(
            "No git tags found. Run bump-version.py first and create a tag."
        )
        sys.exit(1)


def update_aur(version: str, root: Path, dry_run: bool) -> None:
    """Prepare matching PKGBUILD and .SRCINFO for both release architectures."""
    pkgbuild_dir = root / "packaging"
    pkgbuild_path = pkgbuild_dir / "PKGBUILD"
    if not pkgbuild_path.is_file():
        print_fail(f"packaging/PKGBUILD not found at {pkgbuild_path}")
        sys.exit(1)

    release_url = f"https://github.com/AlanD20/mvmctl/releases/download/v{version}"
    sources = {
        "_sha256_x86_64": f"{release_url}/mvm",
        "_sha256_aarch64": f"{release_url}/mvm-arm64",
        "_sha256_manpage": f"https://raw.githubusercontent.com/AlanD20/mvmctl/v{version}/docs/mvm.1",
    }

    print_banner(f"Updating AUR PKGBUILD for v{version}")
    if dry_run:
        for url in sources.values():
            print_info(f"Would download {url}")
        print_info("Would update pkgver and all source checksums in packaging/PKGBUILD")
        print_info("Would regenerate packaging/.SRCINFO")
        print_info("Would copy both files to ../mvmctl-bin/ if present")
        return

    if shutil.which("makepkg") is None:
        print_fail("makepkg is required to regenerate .SRCINFO")
        sys.exit(1)

    try:
        with tempfile.TemporaryDirectory() as tmpdir:
            stage = Path(tmpdir)
            content = pkgbuild_path.read_text()
            fields = {"pkgver": version, "pkgrel": "1"}

            for field, url in sources.items():
                filename = url.rsplit("/", 1)[-1]
                artifact = stage / filename
                print_info(f"Downloading {url}")
                urllib.request.urlretrieve(url, artifact)
                with artifact.open("rb") as source:
                    digest = hashlib.file_digest(source, "sha256").hexdigest()
                fields[field] = f"'{digest}'"

            for field, value in fields.items():
                content, count = re.subn(rf"^{field}=.*$", f"{field}={value}", content, flags=re.M)
                if count != 1:
                    raise ValueError(f"expected exactly one {field} assignment in PKGBUILD")

            staged_pkgbuild = stage / "PKGBUILD"
            staged_pkgbuild.write_text(content)
            result = subprocess.run(
                ["makepkg", "--printsrcinfo"],
                cwd=stage,
                capture_output=True,
                text=True,
                check=True,
            )
            if not result.stdout.strip():
                raise ValueError("makepkg did not generate .SRCINFO")
            staged_srcinfo = stage / ".SRCINFO"
            staged_srcinfo.write_text(result.stdout)

            shutil.copyfile(staged_pkgbuild, pkgbuild_path)
            shutil.copyfile(staged_srcinfo, pkgbuild_dir / ".SRCINFO")
            print_success("packaging/PKGBUILD and packaging/.SRCINFO updated")

            aur_repo_dir = root.parent / "mvmctl-bin"
            if aur_repo_dir.is_dir():
                shutil.copyfile(staged_pkgbuild, aur_repo_dir / "PKGBUILD")
                shutil.copyfile(staged_srcinfo, aur_repo_dir / ".SRCINFO")
                print_success("mvmctl-bin/: copied PKGBUILD and .SRCINFO")
            else:
                print_warn(f"mvmctl-bin/ not found at {aur_repo_dir}, skipping copy")
    except subprocess.CalledProcessError as e:
        print_fail(f"Failed to generate .SRCINFO: {e.stderr.strip()}")
        sys.exit(1)
    except (OSError, ValueError) as e:
        print_fail(f"Failed to update AUR recipe for v{version}: {e}")
        sys.exit(1)


def main() -> None:
    parser = argparse.ArgumentParser(
        description="Post-release tasks for mvmctl",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog="""Examples:
  %(prog)s --aur                        # Update AUR PKGBUILD (uses latest tag)
  %(prog)s --aur --dry-run              # Preview changes
        """,
    )
    parser.add_argument(
        "--aur",
        action="store_true",
        help="Update the AUR recipe and regenerate .SRCINFO",
    )
    parser.add_argument(
        "--version",
        help="Published release version (defaults to the latest Git tag)",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="Show what would change without modifying files",
    )
    args = parser.parse_args()

    root = PROJECT_ROOT

    if args.aur:
        version = args.version or get_latest_tag(root)
        if not validate_semver(version):
            parser.error("--version must be in X.Y.Z format")
        update_aur(version, root, args.dry_run)
    else:
        parser.print_help()
        print_fail("No task specified. Use --aur to update AUR checksums.")
        sys.exit(1)


if __name__ == "__main__":
    main()
