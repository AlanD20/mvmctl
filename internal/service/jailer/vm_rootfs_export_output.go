package jailer

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

// Anonymous incomplete bytes are destroyed when the receiver's last FD closes.
type vmRootfsExportOutput struct {
	entry    *vmRootfsExportStoreEntry
	fd       int
	identity unix.Stat_t
}

func prepareVMRootfsExportOutput(
	ctx context.Context,
	dirs *instanceUIDDirectories,
	progress vmRootfsExportProgress,
) (_ *vmRootfsExportOutput, returnErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry, err := lockVMRootfsExportStoreEntry(ctx, dirs, progress.ImageID)
	if err != nil {
		return nil, err
	}
	output := &vmRootfsExportOutput{entry: entry, fd: -1}
	ownsAllocation := false
	defer func() {
		if returnErr != nil {
			if ownsAllocation {
				returnErr = errors.Join(returnErr, entry.releaseData(context.WithoutCancel(ctx)))
			}
			returnErr = errors.Join(returnErr, output.close(context.WithoutCancel(ctx)))
		}
	}()
	if entry.record != nil {
		return nil, instanceStateError(progress.VMID, "VM export image ID is already allocated or retired")
	}
	if err := entry.openDataParents(ctx, true); err != nil {
		return nil, err
	}
	// Serialize export writers through their shared, pinned data root. Closing
	// the output releases this lock after the candidate has settled or closed.
	if err := unix.Flock(entry.dataRoot, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, instanceLockContextError("VM export data", err)
	}
	// Under the ImageID lock, reserve only two proven-empty names in the
	// caller's root-write-only namespace. An older or unexplained object stays untouched.
	stage := entry.imageID + vmRootfsExportStagingSuffix
	for _, name := range []string{entry.imageID, stage} {
		var stat unix.Stat_t
		if err := unix.Fstatat(entry.uidDirectory, name, &stat, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(
			err,
			unix.ENOENT,
		) {
			return nil, instanceAtomicError("VM export allocation name is not absent", err)
		}
	}
	root, err := exportNode(entry.dataRoot)
	if err != nil {
		return nil, err
	}
	uid, err := exportNode(entry.uidDirectory)
	if err != nil {
		return nil, err
	}
	entry.record = &vmRootfsExportCopyRecord{
		Schema:       1,
		Source:       progress,
		Phase:        "staging",
		DataRoot:     root,
		UIDDirectory: uid,
	}
	ownsAllocation = true
	if err := entry.writeRecord(ctx); err != nil {
		return nil, err
	}
	if err := entry.createPresenceMarker(ctx); err != nil {
		return nil, err
	}
	if err := unix.Mkdirat(entry.uidDirectory, stage, 0700); err != nil {
		return nil, err
	}
	entry.directory, err = entry.openStagingDirectory(ctx)
	if err != nil {
		return nil, err
	}
	entry.record.Directory, err = exportNode(entry.directory)
	if err != nil {
		return nil, err
	}
	// Seal the empty staging entry and its receipt before the final name can appear.
	if err := errors.Join(unix.Fsync(entry.directory), unix.Fsync(entry.uidDirectory)); err != nil {
		return nil, err
	}
	if err := entry.writeRecord(ctx); err != nil {
		return nil, err
	}
	err = unix.Renameat2(entry.uidDirectory, stage, entry.uidDirectory, entry.imageID, unix.RENAME_NOREPLACE)
	if err != nil {
		return nil, err
	}
	if err := unix.Fsync(entry.uidDirectory); err != nil {
		return nil, err
	}
	output.fd, err = unix.Openat(entry.directory, ".", unix.O_TMPFILE|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	// Both read ACL policies must be supported before source pause can be sent.
	if err := setVMRootfsExportReadACL(ctx, output.fd, dirs.uid, false); err != nil {
		return nil, err
	}
	if err := setVMRootfsExportReadACL(ctx, entry.directory, dirs.uid, true); err != nil {
		return nil, err
	}
	if err := errors.Join(unix.Fchmod(output.fd, 0600), unix.Fchmod(entry.directory, 0700)); err != nil {
		return nil, err
	}
	if err := unix.Fstat(output.fd, &output.identity); err != nil {
		return nil, err
	}
	if output.identity.Mode != unix.S_IFREG|0600 || output.identity.Uid != 0 || output.identity.Gid != 0 ||
		output.identity.Nlink != 0 ||
		output.identity.Size != 0 {
		return nil, instanceValidationError("VM export anonymous candidate is not private")
	}
	entry.record.File = vmRootfsExportNode{Device: uint64(output.identity.Dev), Inode: output.identity.Ino}
	entry.record.Phase = "allocated"
	if err := entry.writeRecord(ctx); err != nil {
		return nil, err
	}
	return output, nil
}

func (output *vmRootfsExportOutput) publish(ctx context.Context, length uint64) (VMRootfsExportResult, error) {
	if err := ctx.Err(); err != nil {
		return VMRootfsExportResult{}, err
	}
	output.entry.record.Phase = "publishing"
	if err := output.entry.writeRecord(ctx); err != nil {
		return VMRootfsExportResult{}, err
	}
	if err := errors.Join(unix.Fchmod(output.fd, 0400), unix.Fsync(output.fd)); err != nil {
		return VMRootfsExportResult{}, err
	}
	if err := unix.Fstat(output.fd, &output.identity); err != nil {
		return VMRootfsExportResult{}, err
	}
	if output.identity.Size != int64(length) || output.identity.Nlink != 0 ||
		output.identity.Mode != unix.S_IFREG|0400 ||
		output.identity.Uid != 0 ||
		output.identity.Gid != 0 {
		return VMRootfsExportResult{}, instanceValidationError("VM export output metadata changed")
	}
	if err := unix.Linkat(output.fd, "", output.entry.directory, "disk.raw", unix.AT_EMPTY_PATH); err != nil {
		return VMRootfsExportResult{}, err
	}
	if err := unix.Fsync(output.entry.directory); err != nil {
		return VMRootfsExportResult{}, err
	}
	var named unix.Stat_t
	if err := unix.Fstatat(output.entry.directory, "disk.raw", &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return VMRootfsExportResult{}, err
	}
	if named.Dev != output.identity.Dev || named.Ino != output.identity.Ino || named.Nlink != 1 ||
		named.Mode != unix.S_IFREG|0400 ||
		named.Size != int64(length) ||
		named.Uid != 0 ||
		named.Gid != 0 {
		return VMRootfsExportResult{}, instanceValidationError("VM export publication identity changed")
	}
	if err := setVMRootfsExportReadACL(ctx, output.fd, output.entry.dirs.uid, false); err != nil {
		return VMRootfsExportResult{}, err
	}
	if err := setVMRootfsExportReadACL(ctx, output.entry.directory, output.entry.dirs.uid, true); err != nil {
		return VMRootfsExportResult{}, err
	}
	output.entry.record.Phase = "ready"
	if err := output.entry.writeRecord(ctx); err != nil {
		return VMRootfsExportResult{}, err
	}
	return VMRootfsExportResult{
		OwnerUID: output.entry.dirs.uid,
		ImageID:  output.entry.imageID,
		Bytes:    length,
		Device:   uint64(output.identity.Dev),
		Inode:    output.identity.Ino,
	}, nil
}

func (output *vmRootfsExportOutput) discard(ctx context.Context) error {
	return output.entry.releaseData(ctx)
}

func (output *vmRootfsExportOutput) close(ctx context.Context) error {
	var result error
	if output.fd >= 0 {
		result = unix.Close(output.fd)
		output.fd = -1
	}
	return errors.Join(result, output.entry.close(context.WithoutCancel(ctx)))
}
