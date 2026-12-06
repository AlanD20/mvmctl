# Uninstall mvmctl

The administrator uninstaller removes an initialized v0.3.0 installation and every enrolled operator's managed
data. This includes running VMs, snapshots, volumes, images, kernels, cached SSH keys and configuration. Export
anything you want to keep before continuing. Other operators must stop using mvmctl during the uninstall.

Run the hosted v0.3.0 uninstaller with Python 3.10 or later and administrator access:

```bash
curl -fsSL https://mvmctl.aland20.com/uninstall.sh | bash
```

Type `UNINSTALL MVMCTL` when prompted. To preview the selected paths, add `--dry-run`:

```bash
curl -fsSL https://mvmctl.aland20.com/uninstall.sh | bash -s -- --dry-run
```

The dry run reads installation records without invoking mvm or creating a database. For unattended deletion,
pass `--yes`. From a matching source checkout, you can also run `sudo python3 scripts/uninstall.py` with
`uninstall_files.py` beside it in `scripts/`.

## What it removes

- Every enrolled operator's default cache, plus existing active caches identified by protected-storage records.
- Default `~/.config/mvmctl` directories, including managed SSH-key copies, and `/tmp/mvmctl-UID` warm-image pools.
- Recognized personal `mvm` binaries or launchers in `~/.local/bin` and `~/bin`.
- Recorded host-init changes: mvm's sysctl and sudoers changes, enrolled memberships, and the group if mvm created it.
- The managed runtime directory, empty mvm cgroup, root authority under `/var/lib/mvmctl`, and installed binary.
  A recognized packaged `/usr/bin/mvm` is removed through its package manager.

External asset mirrors, original SSH files outside managed directories, and shared dependencies such as
Firecracker prerequisites remain installed. Preexisting group memberships and host settings are restored from
the administrator journal rather than guessed.

Custom paths that are not recorded cannot be discovered automatically. Add an operator's custom cache or
configuration directory explicitly; options may be repeated:

```bash
curl -fsSL https://mvmctl.aland20.com/uninstall.sh | bash -s -- --dry-run \
  --cache alice=/srv/alice/mvm-cache --config alice=/srv/alice/mvm-config
```

Use the same options for the actual uninstall. Custom temporary directories outside these selected paths are
preserved. Paths must belong to the enrolled operator; symlinks, nested mounts, overlapping selections and
paths that would include the external default asset mirror are refused.

## If cleanup stops

The script uses `mvm cache clean --force` for each selected cache. It retires VMs, snapshots, and volumes before
their dependencies, then runs `mvm host reset` before deleting root authority. A cleanup or ownership error stops
the operation. Completed deletions are not rolled back; remaining
files and the error identify what needs attention. Do not replace the refusal with `rm -rf` or flush host firewall
rules. Unknown files, incompatible legacy layouts, changed administrator state and unresolved runtime ownership
need diagnosis with a compatible installation.

If ordinary cache deletion stops after protected retirement, a retry requires the original cache and its retained
quarantine to match the root record. Once host reset completes, a retry can finish removing installation files.
If the final directory removal is
interrupted, the retained root-only `/var/lib/.mvmctl-uninstall` may require administrator inspection; a retry
requires its reset records to remain intact.

After success, follow the [installation instructions](../README.md#installation) and enroll the operator again.
Managed VMs and artifacts start from an empty cache; preserved external mirrors can be reused.
