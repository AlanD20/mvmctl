package jailer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/instancerecord"
)

type jailCleanupDirectory uint8

const (
	jailCleanupVM jailCleanupDirectory = iota + 1
	jailCleanupRoot
	jailCleanupRun
	jailCleanupMVM
	jailCleanupRuntime
	jailCleanupDevices
	jailCleanupDeviceNet
	jailCleanupVolumes
	jailCleanupSnapshot
)

// removeStoppedJailTree runs only after the retained process authorities have proved exit.
// It opens only receiver-derived names and never traverses an unexpected directory or mount.
func removeStoppedJailTree(ctx context.Context, record instanceRecord) error {
	return resolveStoppedJailTree(ctx, record, true)
}

// A pre-activation record from an earlier boot cannot establish who created a visible tree.
func requireStoppedJailTreeAbsent(ctx context.Context, record instanceRecord) error {
	return resolveStoppedJailTree(ctx, record, false)
}

func resolveStoppedJailTree(ctx context.Context, record instanceRecord, remove bool) (returnErr error) {
	if record.lifecycle != instanceLifecycleCleaning || record.launch == nil || !vmIDPattern.MatchString(record.vmID) {
		return instanceStateError(record.vmID, "cleaning authority is required to reconcile the stopped jail tree")
	}
	deps := realJailDestinationDeps()
	syncParent := realInstanceAuthorityDeps().fsync
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	if err := inspectTrustedJailAncestor(ctx, deps, fd, "/"); err != nil {
		return err
	}
	for _, name := range []string{"var", "lib", "mvmctl", "jailer", "firecracker"} {
		if err := ctx.Err(); err != nil {
			return err
		}
		resolve := uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS)
		if (!remove || record.launch.jailTree != nil) && (name == "jailer" || name == "firecracker") {
			resolve |= unix.RESOLVE_NO_XDEV
		}
		next, err := unix.Openat2(fd, name, &unix.OpenHow{
			Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
			Resolve: resolve,
		})
		if errors.Is(err, unix.ENOENT) {
			if !remove || record.launch.jailTree != nil {
				return requireAbsentStoppedJailEntry(ctx, fd, name, record.vmID, syncParent)
			}
			return syncParent(ctx, fd)
		}
		if err != nil {
			return err
		}
		var inspectErr error
		if name == "var" || name == "lib" {
			inspectErr = inspectTrustedJailAncestor(ctx, deps, next, name)
		} else if name == "mvmctl" {
			inspectErr = inspectSharedJailStateBase(ctx, deps, next)
		} else {
			inspectErr = inspectExactJailAncestor(ctx, deps, next, name)
		}
		if inspectErr != nil {
			return errors.Join(inspectErr, unix.Close(next))
		}
		closeErr := unix.Close(fd)
		fd = next
		if closeErr != nil {
			return closeErr
		}
	}
	if !remove {
		return requireAbsentStoppedJailEntry(ctx, fd, record.vmID, record.vmID, syncParent)
	}
	if record.launch.jailTree != nil {
		return resolveRecordedLaunchJailTree(ctx, fd, record, syncParent)
	}
	return removeJailDirectory(ctx, fd, record.vmID, jailCleanupVM, record, syncParent)
}

func resolveRecordedLaunchJailTree(
	ctx context.Context,
	parent int,
	record instanceRecord,
	syncParent func(context.Context, int) error,
) error {
	tree := record.launch.jailTree
	var stat unix.Stat_t
	if err := unix.Fstat(parent, &stat); err != nil {
		return err
	}
	if tree.Parent != (instancerecord.ObjectIdentity{Device: uint64(stat.Dev), Inode: stat.Ino}) {
		return processAuthorityError(record.vmID, "jail tree reservation parent differs from the admitted parent", nil)
	}
	stage := jailTreeStagePrefix + tree.Token
	stageErr := unix.Fstatat(parent, stage, &stat, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT)
	fixedErr := unix.Fstatat(parent, record.vmID, &stat, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT)
	switch {
	case stageErr == nil && errors.Is(fixedErr, unix.ENOENT):
		if err := removeJailDirectory(ctx, parent, stage, jailCleanupVM, record, syncParent); err != nil {
			return err
		}
		return requireAbsentStoppedJailEntry(ctx, parent, record.vmID, record.vmID, syncParent)
	case fixedErr == nil && errors.Is(stageErr, unix.ENOENT):
		if tree.Directory == nil {
			return processAuthorityError(
				record.vmID,
				"published jail tree has no committed child creation receipt",
				nil,
			)
		}
		if err := removeJailDirectory(ctx, parent, record.vmID, jailCleanupVM, record, syncParent); err != nil {
			return err
		}
		return requireAbsentStoppedJailEntry(ctx, parent, stage, record.vmID, syncParent)
	case errors.Is(stageErr, unix.ENOENT) && errors.Is(fixedErr, unix.ENOENT):
		if err := requireAbsentStoppedJailEntry(ctx, parent, stage, record.vmID, syncParent); err != nil {
			return err
		}
		return requireAbsentStoppedJailEntry(ctx, parent, record.vmID, record.vmID, syncParent)
	default:
		return processAuthorityError(record.vmID, "jail tree stage or publication is ambiguous",
			errors.Join(stageErr, fixedErr))
	}
}

func requireAbsentStoppedJailEntry(
	ctx context.Context,
	parent int,
	name string,
	vmID string,
	syncParent func(context.Context, int) error,
) error {
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var stat unix.Stat_t
		err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return processAuthorityError(vmID, "inspect prior-boot jail absence", err)
		}
		return processAuthorityError(vmID, "prior-boot jail tree needs exact creation evidence before recovery", nil)
	}
	if err := check(); err != nil {
		return err
	}
	if err := syncParent(ctx, parent); err != nil {
		return err
	}
	return check()
}

func removeJailDirectory(
	ctx context.Context,
	parent int,
	name string,
	kind jailCleanupDirectory,
	record instanceRecord,
	syncParent func(context.Context, int) error,
) (returnErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
	if errors.Is(err, unix.ENOENT) {
		// The prior unlink may be visible even though syncing this parent failed.
		return syncParent(ctx, parent)
	}
	if err != nil {
		return processAuthorityError(record.vmID, "open stopped jail directory "+name, err)
	}
	file := os.NewFile(uintptr(fd), "stopped-jail-directory")
	defer func() { returnErr = errors.Join(returnErr, file.Close()) }()
	var original unix.Stat_t
	if err := unix.Fstat(fd, &original); err != nil {
		return err
	}
	if !stoppedJailDirectoryAdmitted(kind, original, record) {
		return processAuthorityError(record.vmID, "stopped jail directory metadata is not admitted", nil)
	}
	staged := false
	if kind == jailCleanupVM && record.launch.jailTree != nil {
		tree := record.launch.jailTree
		staged = name == jailTreeStagePrefix+tree.Token
		identity := instancerecord.ObjectIdentity{Device: uint64(original.Dev), Inode: original.Ino}
		if (tree.Directory != nil && identity != *tree.Directory) || (tree.Directory == nil && !staged) {
			return processAuthorityError(record.vmID, "stopped jail tree differs from the child creation receipt", nil)
		}
	}
	if kind == jailCleanupRoot && record.active != nil &&
		(uint64(original.Dev) != record.active.jailRoot.device || original.Ino != record.active.jailRoot.inode) {
		return processAuthorityError(record.vmID, "stopped jail root differs from committed identity", nil)
	}
	if kind == jailCleanupRoot {
		if err := removeStoppedSnapshotProducerDirectories(ctx, fd, record); err != nil {
			return err
		}
		if err := archiveStoppedVMLaunchDevices(ctx, record, fd); err != nil {
			return err
		}
		if err := removeStoppedVolumeHotplugJournal(ctx, fd, record); err != nil {
			return err
		}
	}
	entryLimit := 64
	if kind == jailCleanupVolumes {
		entryLimit = managedMMIOMaxInterruptSlots + 1
	}
	names, err := file.Readdirnames(entryLimit)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if staged && len(names) != 0 {
		return processAuthorityError(record.vmID, "unpublished jail tree stage must be empty", nil)
	}
	if len(names) >= entryLimit {
		return processAuthorityError(record.vmID, "stopped jail directory has unexpected entries", nil)
	}
	for _, child := range names {
		childKind, leaf, err := allowedJailCleanupEntry(kind, child)
		if err != nil {
			return processAuthorityError(record.vmID, "stopped jail tree contains an unexpected entry", err)
		}
		if leaf {
			if err := removeJailFixedLeaf(ctx, fd, child, kind, record); err != nil {
				return err
			}
		} else if err := removeJailDirectory(ctx, fd, child, childKind, record, syncParent); err != nil {
			return err
		}
	}
	var current unix.Stat_t
	if err := unix.Fstatat(parent, name, &current, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT); err != nil {
		return err
	}
	if current.Dev != original.Dev || current.Ino != original.Ino || current.Mode != original.Mode ||
		current.Uid != original.Uid || current.Gid != original.Gid {
		return processAuthorityError(record.vmID, "stopped jail directory changed before removal", nil)
	}
	if err := unix.Unlinkat(parent, name, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return syncParent(ctx, parent)
}

func stoppedJailDirectoryAdmitted(kind jailCleanupDirectory, stat unix.Stat_t, record instanceRecord) bool {
	rootOwned := stat.Uid == 0 && stat.Gid == 0
	isolatedOwned := record.launch != nil && stat.Uid == record.launch.executionIdentity.uid &&
		stat.Gid == record.launch.executionIdentity.gid
	mode := uint32(0755)
	if kind == jailCleanupVM || kind == jailCleanupRuntime {
		mode = 0700
	}
	if stat.Mode == unix.S_IFDIR|mode && rootOwned {
		return true
	}
	// CRITICAL: Sealing may change mode before ownership and fail before committing active.
	// Admit that intermediate root only for the recorded isolated launch identity.
	if kind == jailCleanupRoot && record.active == nil && isolatedOwned && stat.Mode == unix.S_IFDIR|0755 {
		return true
	}
	// Jailer 1.16.1 owns these private directories at 0700 before the
	// controller seals the jail root. The VM root itself may retain that
	// shape only when no active identity was committed.
	if stat.Mode != unix.S_IFDIR|0700 || !isolatedOwned {
		return false
	}
	switch kind {
	case jailCleanupRoot:
		return record.active == nil
	case jailCleanupRun, jailCleanupDevices, jailCleanupDeviceNet:
		return true
	default:
		return false
	}
}

func allowedJailCleanupEntry(kind jailCleanupDirectory, name string) (jailCleanupDirectory, bool, error) {
	switch kind {
	case jailCleanupVM:
		if name == "root" {
			return jailCleanupRoot, false, nil
		}
	case jailCleanupRoot:
		switch name {
		case "snapshot":
			return jailCleanupSnapshot, false, nil
		case "vmm-runtime":
			return jailCleanupRuntime, false, nil
		case "run":
			return jailCleanupRun, false, nil
		case "dev":
			return jailCleanupDevices, false, nil
		case "volumes":
			return jailCleanupVolumes, false, nil
		case "firecracker", "rootfs", "kernel", infra.VMFirecrackerPIDFilename,
			infra.VMCloudInitISOFilename, launchDeviceAuthorityLeaf:
			return 0, true, nil
		}
	case jailCleanupRun:
		if name == "mvm" {
			return jailCleanupMVM, false, nil
		}
	case jailCleanupMVM:
		switch name {
		case "runtime":
			return jailCleanupRuntime, false, nil
		case infra.VMFirecrackerConfigFilename, infra.VMFirecrackerLogFilename, infra.VMFirecrackerMetricsFilename:
			return 0, true, nil
		}
	case jailCleanupDevices:
		switch name {
		case "net":
			return jailCleanupDeviceNet, false, nil
		case "kvm", "urandom", "userfaultfd":
			return 0, true, nil
		}
	case jailCleanupDeviceNet:
		if name == "tun" {
			return 0, true, nil
		}
	case jailCleanupVolumes:
		if strings.HasSuffix(name, ".raw") && isCanonicalManagedResourceID(strings.TrimSuffix(name, ".raw"), 64) {
			return 0, true, nil
		}
	case jailCleanupSnapshot:
		if name == "vmstate" || name == "memory" {
			return 0, true, nil
		}
	}
	return 0, false, fmt.Errorf("unexpected fixed jail entry %q", name)
}

func removeJailFixedLeaf(
	ctx context.Context,
	parent int,
	name string,
	kind jailCleanupDirectory,
	record instanceRecord,
) (returnErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	var original unix.Stat_t
	if err := unix.Fstat(fd, &original); err != nil {
		return err
	}
	ownerAllowed := original.Uid == 0 && original.Gid == 0 ||
		original.Uid == record.launch.executionIdentity.uid && original.Gid == record.launch.executionIdentity.gid
	if !ownerAllowed || original.Nlink != 1 || original.Mode&0022 != 0 {
		return processAuthorityError(record.vmID, "stopped jail leaf metadata is not admitted", nil)
	}
	// A failed publication may leave the exclusive root-owned staging mode. Only this
	// fixed bounded metadata leaf, never an arbitrary caller file, is removed after exit.
	if kind == jailCleanupRoot && name == launchDeviceAuthorityLeaf &&
		(original.Uid != 0 || original.Gid != 0 || original.Size < 0 ||
			original.Size > int64(launchDeviceAuthorityMaxBytes) ||
			(original.Mode != unix.S_IFREG|0400 && original.Mode != unix.S_IFREG|0600)) {
		return processAuthorityError(record.vmID, "stopped launch device authority metadata is not admitted", nil)
	}
	// Jailer's fixed PID leaf is display-only. Never read it as process authority.
	if kind == jailCleanupRoot && name == infra.VMFirecrackerPIDFilename &&
		(original.Mode != unix.S_IFREG|0600 || original.Uid != 0 || original.Gid != 0 ||
			original.Size < 0 || original.Size > 20) {
		return processAuthorityError(record.vmID, "stopped Jailer PID leaf metadata is not admitted", nil)
	}
	// Volume sources lived only in the departed private mount namespace. Cleanup may remove
	// only the empty root-owned attachment placeholders, never caller data or a surviving mount.
	if (kind == jailCleanupVolumes || kind == jailCleanupSnapshot) && (original.Uid != 0 || original.Gid != 0 ||
		original.Mode != unix.S_IFREG|0600 || original.Size != 0) {
		return processAuthorityError(record.vmID, "stopped jail volume is not an empty mount placeholder", nil)
	}
	if kind == jailCleanupDevices || kind == jailCleanupDeviceNet {
		major, minor := uint32(10), uint32(232)
		if name == "tun" {
			minor = 200
		}
		if name == "userfaultfd" {
			minor = 257
		}
		if name == "urandom" {
			major, minor = 1, 9
		}
		if original.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Major(uint64(original.Rdev)) != major ||
			unix.Minor(uint64(original.Rdev)) != minor {
			return processAuthorityError(record.vmID, "stopped jail device is not admitted", nil)
		}
	} else if original.Mode&unix.S_IFMT != unix.S_IFREG {
		return processAuthorityError(record.vmID, "stopped jail leaf is not a regular file", nil)
	}
	if kind == jailCleanupRoot && name == "firecracker" && record.active != nil &&
		(uint64(original.Dev) != record.active.executable.device || original.Ino != record.active.executable.inode) {
		return processAuthorityError(record.vmID, "stopped jail executable differs from committed identity", nil)
	}
	var current unix.Stat_t
	if err := unix.Fstatat(parent, name, &current, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT); err != nil {
		return err
	}
	if current.Dev != original.Dev || current.Ino != original.Ino || current.Mode != original.Mode ||
		current.Uid != original.Uid || current.Gid != original.Gid || current.Nlink != original.Nlink {
		return processAuthorityError(record.vmID, "stopped jail leaf changed before removal", nil)
	}
	return unix.Unlinkat(parent, name, 0)
}
