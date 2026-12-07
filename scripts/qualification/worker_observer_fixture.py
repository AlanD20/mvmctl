#!/usr/bin/python3
"""Explicit administrator install/remove for a named QA worker-stall fixture.

This tool never runs tests or the observer and never changes the normal mvm policy.
Run a reviewed root-owned copy with Python -I and explicit expected hashes.
"""

import argparse
import fcntl
import grp
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import socket
import stat
import subprocess
import uuid

HOST = "mvmctl-030-test"
DISPOSABLE_RUNNER = re.compile(r"t2-floating-ip-worker-fault-[0-9a-f]{8}")
EXECUTABLE = Path("/usr/local/libexec/mvmctl-qa-worker-stall")
STATE = Path("/var/lib/mvmctl-qa-worker-observer")
MANIFEST = STATE / "manifest.json"
POLICY = Path("/etc/sudoers.d/mvmctl-qa-worker-observer")
ENROLLMENT = Path("/etc/sudoers.d/mvm")
PREFIX = b"#!/usr/bin/python3 -I\n"
MAXIMUM = 128 * 1024
SHA256 = re.compile(r"[0-9a-f]{64}")
DIRECTORY_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC


def require(condition, message):
    if not condition:
        raise ValueError(message)


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def unique(pairs):
    value = {}
    for key, item in pairs:
        require(key not in value, "duplicate fixture manifest field")
        value[key] = item
    return value


def fingerprint(row):
    return (row.st_dev, row.st_ino, row.st_mode, row.st_uid, row.st_gid,
            row.st_nlink, row.st_size, row.st_mtime_ns, row.st_ctime_ns)


def directory(path, *, root_owned=True):
    """Inspect each component without following symlinks."""
    path = Path(path)
    require(path.is_absolute() and ".." not in path.parts, "absolute canonical directory required")
    fd = os.open("/", os.O_RDONLY | os.O_DIRECTORY | os.O_CLOEXEC)
    try:
        for component in path.parts[1:]:
            child = os.open(component, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC, dir_fd=fd)
            os.close(fd)
            fd = child
            row = os.fstat(fd)
            if root_owned:
                require(row.st_uid == row.st_gid == 0 and not row.st_mode & 0o022,
                        "fixture parent must be root-owned and not writable by operators")
        return os.fstat(fd)
    finally:
        os.close(fd)


def read(path, *, root_owned=False, mode=None, links=(1,), retain_identity=False):
    path = Path(path)
    directory(path.parent, root_owned=root_owned)
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_NONBLOCK)
    try:
        row = os.fstat(fd)
        require(stat.S_ISREG(row.st_mode) and row.st_nlink in links and row.st_size <= MAXIMUM,
                "expected bounded single-link regular file")
        if root_owned:
            require(row.st_uid == row.st_gid == 0 and not row.st_mode & 0o022, "unsafe root fixture file")
        if mode is not None:
            require(stat.S_IMODE(row.st_mode) == mode, "fixture mode differs")
        raw = os.read(fd, MAXIMUM + 1)
        require(len(raw) == row.st_size and fingerprint(row) == fingerprint(os.fstat(fd)), "file changed during read")
        require(fingerprint(row) == fingerprint(path.lstat()), "file replaced during read")
        return (raw, list(fingerprint(row))) if retain_identity else raw
    finally:
        os.close(fd)


def policy_bytes(uid, gid):
    require(type(uid) is int and type(gid) is int and uid > 0 and gid > 0, "non-root numeric operator required")
    # Sudo's anchored argument regex admits three exact fields, never an interpreter.
    return (f"#{uid} ALL=(root) NOPASSWD: {EXECUTABLE} ^[0-9a-f]{{32}} {uid} {gid}$\n").encode()


def removal_record():
    return STATE.with_name(STATE.name + ".removal.json")


def validate_namespace(args):
    require(os.getuid() == os.geteuid() == 0, "explicit root administrator invocation required")
    if args.disposable_runner is not None:
        require(DISPOSABLE_RUNNER.fullmatch(args.disposable_runner), "invalid disposable QA runner name")
        require((args.operator_user, args.operator_home) == ("runner", "/home/runner"),
                "disposable QA runner requires its fixed operator account")
    require(socket.gethostname() == args.hostname, "fixture is restricted to the named QA VM")
    require(str(uuid.UUID(args.boot_id)) == args.boot_id, "canonical expected boot UUID required")
    require(Path("/proc/sys/kernel/random/boot_id").read_text().strip() == args.boot_id, "QA boot changed")
    account = pwd.getpwnam(args.operator_user)
    require((account.pw_uid, account.pw_gid, account.pw_dir) ==
            (args.operator_uid, args.operator_gid, args.operator_home), "operator passwd identity differs")
    require(pwd.getpwuid(args.operator_uid).pw_name == args.operator_user, "operator reverse lookup differs")
    require(args.operator_uid > 0 and args.operator_gid > 0, "non-root enrolled operator required")
    home = directory(args.operator_home, root_owned=False)
    require(home.st_uid == args.operator_uid and home.st_gid == args.operator_gid and not home.st_mode & 0o022,
            "operator home identity or permissions differ")
    require(grp.getgrnam("mvm").gr_gid in os.getgrouplist(args.operator_user, args.operator_gid),
            "operator is not enrolled in mvm group")
    enrollment = read(ENROLLMENT, root_owned=True, mode=0o440)
    lines = [line.strip() for line in enrollment.decode().splitlines() if line.strip() and not line.startswith("#")]
    require(lines == ["%mvm ALL=(root) NOPASSWD: /usr/local/bin/mvm __mvm_privileged_v1 *"],
            "normal typed mvm enrollment differs")
    if args.installed_boot_id is not None:
        require(str(uuid.UUID(args.installed_boot_id)) == args.installed_boot_id,
                "canonical installed boot UUID required")
    hashes = [args.source_sha256, args.tool_sha256]
    if args.installed_tool_sha256 is not None:
        hashes.append(args.installed_tool_sha256)
    for value in hashes:
        require(SHA256.fullmatch(value), "explicit lowercase SHA256 required")
    require(digest(read(Path(__file__).absolute(), root_owned=True)) == args.tool_sha256,
            "reviewed root-owned administrator tool hash differs")
    return dict(user=args.operator_user, uid=args.operator_uid, gid=args.operator_gid, home=args.operator_home), enrollment


def create(path, raw, mode):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | os.O_CLOEXEC, mode)
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, "wb", closefd=False) as stream:
            stream.write(raw)
            stream.flush()
            os.fsync(fd)
    except BaseException:
        if os.path.samestat(os.fstat(fd), path.lstat()):
            path.unlink()
        raise
    finally:
        os.close(fd)


def visudo(path=None):
    command = ["/usr/sbin/visudo", "-c"]
    if path is not None:
        command += ["-f", str(path)]
    subprocess.run(command, check=True, capture_output=True, text=True,
                   env={"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"}, timeout=15)


def remove_exact(path, expected, mode, *, links=(1,), identity=None):
    observed = read(path, root_owned=True, mode=mode, links=links, retain_identity=identity is not None)
    require(observed == (expected if identity is None else (expected, identity)), "refusing changed/foreign fixture file")
    path.unlink()


def install(args, operator, enrollment):
    if args.disposable_runner is not None:
        # The minimal disposable image may not have a libexec directory yet.
        directory(EXECUTABLE.parent.parent)
        try:
            EXECUTABLE.parent.mkdir(mode=0o755)
        except FileExistsError:
            pass
        else:
            EXECUTABLE.parent.chmod(0o755)
    for parent in (EXECUTABLE.parent, STATE.parent, POLICY.parent):
        directory(parent)
    require(not any(os.path.lexists(path) for path in (EXECUTABLE, STATE, POLICY, removal_record())),
            "refusing existing/foreign fixture or unfinished removal")
    source = read(args.source)
    require(digest(source) == args.source_sha256, "observer source SHA256 differs")
    require(not source.startswith(b"#!"), "observer source must be the exact repository Python module")
    payload = PREFIX + source
    policy = policy_bytes(operator["uid"], operator["gid"])
    manifest = dict(schema_version=1, hostname=args.hostname, boot_id=args.boot_id, operator=operator,
                    source_sha256=args.source_sha256, payload_sha256=digest(payload), tool_sha256=args.tool_sha256,
                    enrollment_sha256=digest(enrollment), policy_sha256=digest(policy))
    raw_manifest = (json.dumps(manifest, sort_keys=True) + "\n").encode()
    owned = []
    made_directory = False
    try:
        STATE.mkdir(mode=0o755)
        made_directory = True
        os.chmod(STATE, 0o755)
        for path, raw, mode in ((EXECUTABLE, payload, 0o555), (MANIFEST, raw_manifest, 0o644),
                                (STATE / "sudoers.pending", policy, 0o440)):
            create(path, raw, mode)
            owned.append((path, raw, mode))
        visudo(STATE / "sudoers.pending")
        os.link(STATE / "sudoers.pending", POLICY, follow_symlinks=False)
        owned.append((POLICY, policy, 0o440))
        # Do not retain a second hard link to the admitted policy.
        (STATE / "sudoers.pending").unlink()
        owned.pop(-2)
        visudo()
        require(read(ENROLLMENT, root_owned=True, mode=0o440) == enrollment, "normal enrollment changed")
        require(read(EXECUTABLE, root_owned=True, mode=0o555) == payload, "installed payload differs")
    except BaseException:
        for path, raw, mode in reversed(owned):
            remove_exact(path, raw, mode, links=(1, 2))
        if made_directory:
            STATE.rmdir()
        raise
    return manifest


def sync_directory(path):
    fd = os.open(path, DIRECTORY_FLAGS)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def publish_removal(path, raw):
    # Publish only complete records. An interruption before the link leaves no
    # named partial file and cannot revoke the installed policy.
    parent = os.open(path.parent, DIRECTORY_FLAGS)
    try:
        fd = os.open(".", os.O_WRONLY | os.O_TMPFILE | os.O_CLOEXEC, 0o600, dir_fd=parent)
        try:
            os.fchmod(fd, 0o600)
            with os.fdopen(fd, "wb", closefd=False) as stream:
                stream.write(raw)
                stream.flush()
                os.fsync(fd)
            os.link(f"/proc/self/fd/{fd}", path.name, dst_dir_fd=parent, follow_symlinks=True)
        finally:
            os.close(fd)
    finally:
        os.close(parent)


def validate_manifest(manifest, args, operator, enrollment):
    hashes = {"source_sha256", "payload_sha256", "tool_sha256", "enrollment_sha256", "policy_sha256"}
    require(type(manifest) is dict and set(manifest) == {"schema_version", "hostname", "boot_id", "operator"} | hashes
            and type(manifest["schema_version"]) is int and manifest["schema_version"] == 1,
            "fixture manifest schema differs")
    require(all(type(manifest[key]) is str and SHA256.fullmatch(manifest[key]) for key in hashes),
            "fixture manifest hashes differ")
    require(manifest["hostname"] == args.hostname and manifest["boot_id"] == (args.installed_boot_id or args.boot_id) and
            manifest["operator"] == operator and all(type(manifest["operator"][key]) is int for key in ("uid", "gid")),
            "fixture namespace differs")
    require(manifest["source_sha256"] == args.source_sha256 and
            manifest["tool_sha256"] == (args.installed_tool_sha256 or args.tool_sha256) and
            manifest["enrollment_sha256"] == digest(enrollment), "fixture provenance/enrollment differs")


def state_identity():
    row = directory(STATE)
    require(stat.S_IMODE(row.st_mode) == 0o755, "fixture state mode differs")
    require(set(os.listdir(STATE)) <= {MANIFEST.name}, "foreign entries in fixture state")
    return [row.st_dev, row.st_ino]


def uninstall(args, operator, enrollment):
    for parent in (EXECUTABLE.parent, STATE.parent, POLICY.parent):
        directory(parent)
    record_path = removal_record()
    resuming = os.path.lexists(record_path)
    if not resuming and not any(os.path.lexists(path) for path in (POLICY, EXECUTABLE, STATE)):
        # A retry after the final record unlink can prove only that no fixture
        # paths remain. Sync the parent again without claiming removal authority.
        sync_directory(record_path.parent)
        return dict(removed=False, already_absent=True, boot_id=args.boot_id)
    files = {POLICY: 0o440, EXECUTABLE: 0o555, MANIFEST: 0o644}
    state = state_identity() if not resuming or os.path.lexists(STATE) else None
    present = {path: read(path, root_owned=True, mode=mode, retain_identity=True)
               for path, mode in files.items() if not resuming or os.path.lexists(path)}
    if resuming:
        record_raw, record_identity = read(record_path, root_owned=True, mode=0o600, retain_identity=True)
        record = json.loads(record_raw, object_pairs_hook=unique)
        require(type(record) is dict and set(record) == {"schema_version", "manifest", "state", "files"}
                and type(record["schema_version"]) is int and record["schema_version"] == 1,
                "fixture removal record differs")
        require(type(record["files"]) is dict and set(record["files"]) == {str(path) for path in files} and
                type(record["state"]) is list and len(record["state"]) == 2 and
                all(type(value) is int for value in record["state"]), "fixture removal identities differ")
        require(all(type(value) is list and len(value) == 9 and all(type(item) is int for item in value)
                    for value in record["files"].values()), "fixture removal file identities differ")
        require(state is None or state == record["state"], "refusing changed/foreign fixture state")
        require(all(identity == record["files"][str(path)] for path, (_, identity) in present.items()),
                "refusing changed/foreign fixture file during recovery")
        manifest = record["manifest"]
    else:
        manifest = json.loads(present[MANIFEST][0], object_pairs_hook=unique)
    validate_manifest(manifest, args, operator, enrollment)
    if MANIFEST in present:
        require(json.loads(present[MANIFEST][0], object_pairs_hook=unique) == manifest, "fixture manifest differs")
    if EXECUTABLE in present:
        payload = present[EXECUTABLE][0]
        require(digest(payload) == manifest["payload_sha256"] and payload.startswith(PREFIX) and
                digest(payload[len(PREFIX):]) == args.source_sha256, "fixture payload differs")
    policy = policy_bytes(operator["uid"], operator["gid"])
    require(digest(policy) == manifest["policy_sha256"] and (POLICY not in present or present[POLICY][0] == policy),
            "fixture policy differs")
    if not resuming:
        record = dict(schema_version=1, manifest=manifest, state=state,
                      files={str(path): identity for path, (_, identity) in present.items()})
        record_raw = (json.dumps(record, sort_keys=True) + "\n").encode()
        publish_removal(record_path, record_raw)
        observed, record_identity = read(record_path, root_owned=True, mode=0o600, retain_identity=True)
        require(observed == record_raw, "fixture removal record changed during publication")
    sync_directory(record_path.parent)

    # Revoke first, and sync even if an interrupted removal already unlinked
    # the policy. No recovery path publishes a sudo rule.
    if POLICY in present:
        raw, identity = present[POLICY]
        remove_exact(POLICY, raw, files[POLICY], identity=identity)
    sync_directory(POLICY.parent)
    require(not os.path.lexists(POLICY), "refusing replacement fixture policy")
    visudo()
    require(read(ENROLLMENT, root_owned=True, mode=0o440) == enrollment, "normal enrollment changed")
    if EXECUTABLE in present:
        raw, identity = present[EXECUTABLE]
        remove_exact(EXECUTABLE, raw, files[EXECUTABLE], identity=identity)
    sync_directory(EXECUTABLE.parent)
    if state is not None:
        require(state_identity() == state, "refusing changed/foreign fixture state")
        if MANIFEST in present:
            raw, identity = present[MANIFEST]
            remove_exact(MANIFEST, raw, files[MANIFEST], identity=identity)
        sync_directory(STATE)
        STATE.rmdir()
    sync_directory(STATE.parent)
    require(not any(os.path.lexists(path) for path in (POLICY, EXECUTABLE, STATE)),
            "refusing replacement fixture paths")
    remove_exact(record_path, record_raw, 0o600, identity=record_identity)
    sync_directory(record_path.parent)
    return dict(removed=True, boot_id=args.boot_id, installed_boot_id=manifest["boot_id"], source_sha256=args.source_sha256)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("install", "remove"))
    parser.add_argument("--disposable-runner", help="exact owned Tier 2 worker-stall runner name")
    parser.add_argument("--boot-id", required=True, help="current named runner boot UUID")
    parser.add_argument("--installed-boot-id", help="removal only: recorded fixture boot UUID, if different")
    parser.add_argument("--operator-user", required=True)
    parser.add_argument("--operator-uid", required=True, type=int)
    parser.add_argument("--operator-gid", required=True, type=int)
    parser.add_argument("--operator-home", required=True)
    parser.add_argument("--source", type=Path)
    parser.add_argument("--source-sha256", required=True)
    parser.add_argument("--tool-sha256", required=True, help="hash of this reviewed administrator tool")
    parser.add_argument("--installed-tool-sha256", help="removal only: recorded installer hash, if different")
    args = parser.parse_args()
    args.hostname = args.disposable_runner if args.disposable_runner is not None else HOST
    require(args.action != "install" or args.source is not None, "install requires exact observer source path")
    require(args.action != "remove" or args.source is None, "remove uses installed provenance, not caller source")
    require(args.action == "remove" or (args.installed_boot_id is None and args.installed_tool_sha256 is None),
            "installed provenance overrides are removal only")
    operator, enrollment = validate_namespace(args)
    # Serialize the two administrator actions without creating another durable
    # path. The shared parent is root-owned and validated before the lock.
    directory(STATE.parent)
    fd = os.open(STATE.parent, DIRECTORY_FLAGS)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        action = install if args.action == "install" else uninstall
        print(json.dumps(action(args, operator, enrollment), sort_keys=True))
    finally:
        os.close(fd)


if __name__ == "__main__":
    main()
