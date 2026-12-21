package jailer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

type snapshotRestoreReference struct {
	Schema     uint32 `json:"schema"`
	SnapshotID string `json:"snapshot_id"`
	VMID       string `json:"vm_id"`
	OwnerUID   uint32 `json:"owner_uid"`
	Generation uint64 `json:"launch_generation"`
}

func snapshotReference(record instanceRecord) snapshotRestoreReference {
	return snapshotRestoreReference{
		Schema: 2, SnapshotID: record.launch.snapshotID, VMID: record.vmID,
		OwnerUID: record.ownerUID, Generation: record.launchGeneration,
	}
}

func (entry *snapshotStoreEntry) openReferences(ctx context.Context) (_ int, returnErr error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	fd, err := unix.Openat2(entry.directoryFD, "refs", &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: managedVMResourceResolveFlags,
	})
	if err != nil {
		return -1, err
	}
	var stat unix.Stat_t
	err = unix.Fstat(fd, &stat)
	if err == nil && (stat.Mode != unix.S_IFDIR|0700 || stat.Uid != 0 || stat.Gid != 0) {
		err = instanceValidationError("snapshot reference directory is not root protected")
	}
	if err != nil {
		return -1, errors.Join(err, unix.Close(fd))
	}
	return fd, nil
}

// CALLER MUST HOLD: the durably registered target VM lock. Reopen under the
// VM-to-snapshot lock order and prove this is the pinned immutable capture.
func (prepared *preparedSnapshotRestore) publishReference(
	ctx context.Context,
	cache *managedCacheLease,
	record instanceRecord,
) (returnErr error) {
	if prepared.sourceDirectory == nil || !prepared.registered ||
		record.lifecycle != instanceLifecycleLaunching || record.launch == nil ||
		record.launch.snapshotID != prepared.snapshotID || record.vmID != prepared.targetVMID ||
		record.ownerUID != prepared.ownerUID || record.launch.cacheIdentity != prepared.cacheIdentity {
		return instanceValidationError("snapshot reference requires its registered target")
	}
	store, entry, err := openRestoreSnapshotEntry(ctx, cache, prepared.snapshotID)
	if err != nil {
		return err
	}
	defer func() {
		cleanupCtx := context.WithoutCancel(ctx)
		returnErr = errors.Join(returnErr, entry.Release(cleanupCtx), store.Release(cleanupCtx))
	}()
	var pinned, reopened unix.Stat_t
	if err := errors.Join(unix.Fstat(int(prepared.sourceDirectory.Fd()), &pinned),
		unix.Fstat(entry.directoryFD, &reopened)); err != nil {
		return err
	}
	if pinned.Dev != reopened.Dev || pinned.Ino != reopened.Ino {
		return instanceValidationError("restore capture changed before reference publication")
	}
	// A partially removed capture can retain its directory inode. Re-admit the
	// published manifest before linking a reference to it.
	if _, err := entry.readRecord(ctx, prepared.ownerUID); err != nil {
		return err
	}
	for _, artifact := range prepared.metadata.Artifacts {
		fd, err := entry.openArtifact(ctx, artifact)
		if err != nil {
			return err
		}
		if err := unix.Close(fd); err != nil {
			return err
		}
	}
	return entry.addRestoreReference(ctx, snapshotReference(record))
}

// The anonymous file has no on-disk leaf until its complete contents are synced.
func (entry *snapshotStoreEntry) addRestoreReference(
	ctx context.Context,
	reference snapshotRestoreReference,
) (returnErr error) {
	refs, err := entry.openReferences(ctx)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(refs)) }()
	fd, err := unix.Openat(refs, ".", unix.O_WRONLY|unix.O_TMPFILE|unix.O_CLOEXEC, 0400)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	raw, err := json.Marshal(reference)
	if err != nil {
		return err
	}
	if err := writeSnapshotBytes(ctx, fd, raw); err != nil {
		return err
	}
	if err := errors.Join(unix.Fchmod(fd, 0400), unix.Fsync(fd)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Linkat(fd, "", refs, reference.VMID+".json", unix.AT_EMPTY_PATH); err != nil {
		return err
	}
	return unix.Fsync(refs)
}

// CALLER MUST HOLD: exact cleaning authority after verified process absence.
func releaseRestoredSnapshotReference(ctx context.Context, record instanceRecord) error {
	if record.launch == nil || record.launch.snapshotID == "" {
		return nil
	}
	if record.lifecycle != instanceLifecycleCleaning {
		return instanceStateError(record.vmID, "snapshot reference release requires stopped cleaning authority")
	}
	return removeSnapshotReference(ctx, record, false)
}

func removeSnapshotReference(ctx context.Context, record instanceRecord, wait bool) (returnErr error) {
	reference := snapshotReference(record)
	if !isCanonicalManagedResourceID(reference.SnapshotID, 64) || !vmIDPattern.MatchString(reference.VMID) ||
		reference.OwnerUID == 0 || reference.Generation == 0 {
		return instanceValidationError("snapshot cleanup reference identity is invalid")
	}
	var store *protectedSnapshotStoreLease
	var err error
	for {
		store, err = reopenProtectedSnapshotStore(ctx, reference.OwnerUID, record.launch.cacheIdentity)
		if !wait || !restoreProtectedLockContention(err) {
			break
		}
		if err := waitRestoreAuthority(ctx); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, store.Release(context.WithoutCancel(ctx))) }()
	var entry *snapshotStoreEntry
	for {
		var busy bool
		entry, busy, err = tryLockSnapshotStoreEntry(ctx, store, reference.SnapshotID, false)
		if !wait || !busy {
			break
		}
		if err := waitRestoreAuthority(ctx); err != nil {
			return err
		}
	}
	if snapshotReferenceAbsent(err) {
		// A competing snapshot removal may have unlinked the entry after our
		// earlier attempt. Seal its parent before forgetting lifecycle ownership.
		return unix.Fsync(store.fd)
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, entry.Release(context.WithoutCancel(ctx))) }()
	refs, err := entry.openReferences(ctx)
	if snapshotReferenceAbsent(err) {
		// Snapshot removal can leave an empty directory after removing refs.
		// A live manifest with missing refs is corruption, not absence.
		fd, err := unix.Openat2(entry.directoryFD, ".", &unix.OpenHow{
			Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: managedVMResourceResolveFlags,
		})
		if err != nil {
			return err
		}
		directory := os.NewFile(uintptr(fd), "snapshot-retirement")
		names, readErr := directory.Readdirnames(1)
		if readErr == io.EOF {
			readErr = nil
		}
		if err := errors.Join(readErr, directory.Close()); err != nil {
			return err
		}
		if len(names) != 0 {
			return instanceValidationError("snapshot reference directory is missing from a populated capture")
		}
		return errors.Join(unix.Fsync(entry.directoryFD), unix.Fsync(store.fd))
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(refs)) }()
	name := reference.VMID + ".json"
	fd, err := unix.Openat2(refs, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: managedVMResourceResolveFlags,
	})
	if snapshotReferenceAbsent(err) {
		return unix.Fsync(refs)
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Mode != unix.S_IFREG|0400 || stat.Uid != 0 || stat.Gid != 0 || stat.Nlink != 1 || stat.Size < 1 ||
		stat.Size > 4096 {
		return instanceValidationError("snapshot restore reference metadata is unsafe")
	}
	data, err := readLaunchDeviceBytes(ctx, fd, int(stat.Size))
	if err != nil {
		return err
	}
	expected, err := json.Marshal(reference)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, expected) {
		return instanceValidationError("snapshot restore reference differs from lifecycle authority")
	}
	if err := unix.Unlinkat(refs, name, 0); err != nil {
		return err
	}
	return unix.Fsync(refs)
}

// Only unambiguous exact absence can acknowledge a durable cleanup suffix.
func snapshotReferenceAbsent(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		return len(causes) == 1 && snapshotReferenceAbsent(causes[0])
	}
	return err == unix.ENOENT
}
