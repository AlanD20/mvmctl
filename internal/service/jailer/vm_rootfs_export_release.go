package jailer

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

// Release retires this caller's root-recorded copy or allocation. It never
// needs a live source or changes a pending original-state recovery decision.
func (server *VMRootfsExportServer) Release(
	ctx context.Context,
	ownerUID, ownerGID uint32,
	request VMRootfsExportReleaseRequest,
) (_ VMRootfsExportReleaseResult, returnErr error) {
	defer func() {
		if returnErr != nil {
			returnErr = errs.WrapMsg(
				errs.CodeImageImportFailed,
				"VM export copy release did not complete",
				returnErr,
				errs.WithDetails(map[string]any{"image_id": request.ImageID, "rootfs_export_copy_pending": true}),
			)
		}
	}()
	if err := request.Validate(); err != nil {
		return VMRootfsExportReleaseResult{}, err
	}
	if ctx == nil {
		return VMRootfsExportReleaseResult{}, instanceValidationError("VM export release context is required")
	}
	if err := validateInstanceCaller(instanceCaller{uid: ownerUID, gid: ownerGID}); err != nil {
		return VMRootfsExportReleaseResult{}, err
	}
	dirs := &instanceUIDDirectories{deps: server.instances.deps, policy: server.instances.policy, uid: ownerUID}
	entry, err := lockVMRootfsExportStoreEntry(ctx, dirs, request.ImageID)
	if err != nil {
		return VMRootfsExportReleaseResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, entry.close(context.WithoutCancel(ctx))) }()
	result := VMRootfsExportReleaseResult{ImageID: request.ImageID, Released: true, Found: entry.record != nil}
	if err := entry.releaseData(ctx); err != nil {
		return VMRootfsExportReleaseResult{}, err
	}
	if entry.record != nil {
		result.SourceVMID = entry.record.Source.VMID
		result.SourceRecoveryPending = entry.sourceRecoveryPending(ctx)
		if !result.SourceRecoveryPending {
			if err := entry.retirePresenceMarker(ctx); err != nil {
				return VMRootfsExportReleaseResult{}, err
			}
		}
	}
	return result, nil
}

// While the ImageID lock is held, no new export for that image can publish source
// intent. Source recovery may still update its journal under the separate VM lock.
func (entry *vmRootfsExportStoreEntry) sourceRecoveryPending(ctx context.Context) bool {
	source := entry.record.Source
	journal, err := openVMRootfsExportJournal(ctx, entry.dirs, source.VMID, false)
	if err != nil {
		return true
	}
	progress, err := journal.read(ctx)
	pending := err != nil
	if !pending && progress != nil {
		pending = progress.OwnerUID != source.OwnerUID
		if !pending && progress.ImageID == source.ImageID {
			pending = progress.Stage != "complete" || progress.Generation != source.Generation ||
				progress.BootID != source.BootID || progress.Rootfs != source.Rootfs
		}
	}
	if !pending {
		// A complete record or missing journal may be visible before a prior
		// rename or unlink is durable. Seal the observed namespace before retiring the hint.
		pending = unix.Fsync(journal.directory) != nil
	}
	return journal.close(context.WithoutCancel(ctx)) != nil || pending
}

func (entry *vmRootfsExportStoreEntry) releaseData(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.dataRoot < 0 {
		if err := entry.openDataParents(ctx, false); err != nil {
			if errors.Is(err, unix.ENOENT) {
				if entry.record == nil {
					return nil
				}
				if entry.record.Phase == "released" {
					return unix.Fsync(entry.metadata)
				}
			}
			return err
		}
	}
	if entry.record != nil && entry.record.Phase == "staging" {
		if err := unix.Fsync(entry.metadata); err != nil {
			return err
		}
	}
	if err := entry.releaseStagingDirectory(ctx); err != nil {
		return err
	}
	var named unix.Stat_t
	err := unix.Fstatat(entry.uidDirectory, entry.imageID, &named, unix.AT_SYMLINK_NOFOLLOW)
	if entry.record == nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return instanceAtomicError("unrecorded VM export data cannot be adopted for release", err)
	}
	if entry.record.Phase == "released" {
		if errors.Is(err, unix.ENOENT) {
			// A previous rename of copy.json may have become visible before its directory sync.
			return unix.Fsync(entry.metadata)
		}
		return instanceAtomicError("retired VM export data reappeared; retained for inspection", err)
	}
	// Keep staging authority until the parent is synced. A crash can restore
	// an already-unlinked staging name before that sync has completed.
	if entry.record.Phase != "staging" {
		entry.record.Phase = "releasing"
		if err := entry.writeRecord(ctx); err != nil {
			return err
		}
	}
	if errors.Is(err, unix.ENOENT) {
		// The prior attempt may have removed the directory before parent sync.
		if err := unix.Fsync(entry.uidDirectory); err != nil {
			return err
		}
		entry.record.Phase = "released"
		return entry.writeRecord(ctx)
	}
	if err != nil {
		return err
	}
	if named.Uid != 0 || named.Gid != 0 || named.Mode&unix.S_IFMT != unix.S_IFDIR || named.Mode&07022 != 0 {
		return instanceValidationError("VM export release directory is not root controlled")
	}
	// Final names always require the exact durable directory receipt.
	if entry.record.Directory.Inode == 0 ||
		uint64(named.Dev) != entry.record.Directory.Device || named.Ino != entry.record.Directory.Inode {
		return instanceValidationError("VM export release directory identity changed")
	}
	if entry.directory < 0 {
		entry.directory, err = openVMRootfsExportDataDirectory(ctx, entry.uidDirectory, entry.imageID, false)
		if err != nil {
			return err
		}
	}
	identity, err := exportNode(entry.directory)
	if err != nil || identity.Device != uint64(named.Dev) || identity.Inode != named.Ino {
		return instanceAtomicError("VM export release directory was replaced", err)
	}
	err = unix.Fstatat(entry.directory, "disk.raw", &named, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		if uint64(named.Dev) != entry.record.File.Device || named.Ino != entry.record.File.Inode || named.Uid != 0 ||
			named.Gid != 0 ||
			named.Mode&unix.S_IFMT != unix.S_IFREG ||
			named.Nlink != 1 ||
			named.Mode&07007 != 0 ||
			named.Size != int64(entry.record.Source.Rootfs.bytes) {
			return instanceValidationError("VM export release leaf differs from exact root copy")
		}
		// No operator has directory-write authority. All root export operations
		// retain this same never-unlinked ImageID lock, closing the former race.
		if err := unix.Unlinkat(entry.directory, "disk.raw", 0); err != nil {
			return err
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}
	if err := unix.Fsync(entry.directory); err != nil {
		return err
	}
	if err := unix.Unlinkat(entry.uidDirectory, entry.imageID, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	if err := unix.Fsync(entry.uidDirectory); err != nil {
		return err
	}
	entry.record.Phase = "released"
	return entry.writeRecord(ctx)
}

// A pre-receipt staging slot is reserved by the durable staging record, the
// pinned root-write-only parent and the ImageID lock. Only its empty directory
// is eligible for retirement. Anything at the final name requires a receipt.
func (entry *vmRootfsExportStoreEntry) releaseStagingDirectory(ctx context.Context) (returnErr error) {
	stage := entry.imageID + vmRootfsExportStagingSuffix
	var staged, final unix.Stat_t
	err := unix.Fstatat(entry.uidDirectory, stage, &staged, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if entry.record == nil || entry.record.Phase != "staging" || entry.record.Marker.Inode == 0 {
		return instanceValidationError("VM export staging directory has no allocation authority")
	}
	err = unix.Fstatat(entry.uidDirectory, entry.imageID, &final, unix.AT_SYMLINK_NOFOLLOW)
	if !errors.Is(err, unix.ENOENT) {
		return instanceAtomicError("VM export allocation staging and final names conflict", err)
	}
	fd, err := entry.openStagingDirectory(ctx)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	identity, err := exportNode(fd)
	if err != nil || identity != (vmRootfsExportNode{Device: uint64(staged.Dev), Inode: staged.Ino}) {
		return instanceAtomicError("VM export staging directory was replaced", err)
	}
	if entry.record.Directory.Inode != 0 && identity != entry.record.Directory {
		return instanceValidationError("VM export staging directory differs from recorded identity")
	}
	// AT_REMOVEDIR rejects unexpected contents without opening or deleting any leaf.
	return unix.Unlinkat(entry.uidDirectory, stage, unix.AT_REMOVEDIR)
}

// Called only after releaseData has durably retired the copy or allocation.
func (entry *vmRootfsExportStoreEntry) retirePresenceMarker(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	record := entry.record
	if entry.uidDirectory < 0 || record.Marker.Inode == 0 {
		return nil
	}
	name := entry.imageID + ".copy"
	var marker unix.Stat_t
	err := unix.Fstatat(entry.uidDirectory, name, &marker, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		// Retry a previous marker unlink whose directory sync may have failed.
		return unix.Fsync(entry.uidDirectory)
	}
	if err != nil {
		return err
	}
	if uint64(marker.Dev) != record.Marker.Device || marker.Ino != record.Marker.Inode ||
		marker.Uid != 0 || marker.Gid != 0 || marker.Mode != unix.S_IFREG|0440 ||
		marker.Nlink != 1 || marker.Size != int64(len(entry.imageID)) {
		return instanceValidationError("VM export presence marker differs from its recorded identity")
	}
	if err := unix.Unlinkat(entry.uidDirectory, name, 0); err != nil {
		return err
	}
	return unix.Fsync(entry.uidDirectory)
}
