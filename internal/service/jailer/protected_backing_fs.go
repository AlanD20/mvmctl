package jailer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"golang.org/x/sys/unix"
)

const protectedBackingResolve = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS |
	unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV

func openProtectedDirectory(ctx context.Context, parent int, name string, create, private bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, managedVMResourceAtomicError("open protected backing directory", err)
	}
	resolve := uint64(protectedBackingResolve)
	if !private {
		resolve &^= unix.RESOLVE_NO_XDEV
	}
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW, Resolve: resolve,
	})
	if errors.Is(err, unix.ENOENT) && create {
		if err := unix.Mkdirat(parent, name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, managedVMResourceAtomicError("create protected backing directory", err)
		}
		if err := unix.Fsync(parent); err != nil {
			return -1, managedVMResourceAtomicError("sync protected backing directory parent", err)
		}
		fd, err = unix.Openat2(parent, name, &unix.OpenHow{
			Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW, Resolve: resolve,
		})
	}
	if err != nil {
		return -1, managedVMResourceAtomicError("pin protected backing directory", err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return -1, errors.Join(managedVMResourceAtomicError("inspect protected backing directory", err), unix.Close(fd))
	}
	if stat.Uid != 0 || stat.Gid != 0 || stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&07022 != 0 ||
		(private && stat.Mode&07777 != 0700) {
		return -1, errors.Join(
			managedVMResourceValidationError("protected backing directory has unsafe ownership or mode"),
			unix.Close(fd),
		)
	}
	return fd, nil
}

func openProtectedFile(ctx context.Context, directory int, name string, flags int) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, managedVMResourceAtomicError("open protected backing file", err)
	}
	mode := uint64(0)
	if flags&unix.O_CREAT != 0 {
		mode = 0600
	}
	fd, err := unix.Openat2(directory, name, &unix.OpenHow{
		Flags: uint64(flags | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK), Mode: mode,
		Resolve: protectedBackingResolve,
	})
	if err != nil {
		return -1, managedVMResourceAtomicError("open protected backing file", err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return -1, errors.Join(managedVMResourceAtomicError("inspect protected backing file", err), unix.Close(fd))
	}
	if stat.Uid != 0 || stat.Gid != 0 || stat.Nlink != 1 || stat.Mode&unix.S_IFMT != unix.S_IFREG ||
		stat.Mode&07007 != 0 || stat.Mode&0600 != 0600 {
		return -1, errors.Join(
			managedVMResourceValidationError("protected backing file has unsafe metadata"),
			unix.Close(fd),
		)
	}
	return fd, nil
}

func acquireProtectedLock(ctx context.Context, directory int) (int, error) {
	return acquireProtectedLockMode(ctx, directory, true)
}

func acquireProtectedLockMode(ctx context.Context, directory int, create bool) (int, error) {
	flags := unix.O_RDWR
	if create {
		flags |= unix.O_CREAT
	}
	fd, err := openProtectedFile(ctx, directory, "lock", flags)
	if err != nil {
		return -1, err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Size != 0 || stat.Mode&07777 != 0600 {
		return -1, errors.Join(managedVMResourceAtomicError("inspect protected backing lock", err), unix.Close(fd))
	}
	// Never wait while another object's lock may be held. The orchestrator orders complete sets
	// by kind/ID and retries contention without a cross-VM lock-order cycle.
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return -1, errors.Join(instanceLockContextError("protected backing object", err), unix.Close(fd))
	}
	return fd, nil
}

func protectedIdentity(fd int) (protectedBackingIdentity, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return protectedBackingIdentity{}, managedVMResourceAtomicError("inspect protected backing identity", err)
	}
	return protectedBackingIdentity{Device: uint64(stat.Dev), Inode: stat.Ino, Size: stat.Size}, nil
}

func sameProtectedNode(left, right protectedBackingIdentity) bool {
	return left.Device == right.Device && left.Inode == right.Inode && left.Inode != 0
}

func readProtectedRecord[
	T protectedBackingAnchor | protectedBackingRecord | protectedLogicalRecord | protectedKernelReceipt | guestControlCredentialRecord | guestControlBackingReceipt,
](
	ctx context.Context, directory int, name string, record *T,
) (returnErr error) {
	fd, err := openProtectedFile(ctx, directory, name, unix.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || before.Size <= 0 || before.Size > protectedBackingRecordLimit ||
		before.Mode&07777 != 0600 {
		return managedVMResourceAtomicError("protected backing record is not bounded root-only metadata", err)
	}
	data := make([]byte, int(before.Size))
	for offset := 0; offset < len(data); {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := unix.Pread(fd, data[offset:], int64(offset))
		if err != nil || n == 0 {
			return managedVMResourceAtomicError("read protected backing record", errors.Join(err, io.ErrNoProgress))
		}
		offset += n
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameProtectedReadStat(before, after) {
		return managedVMResourceAtomicError("protected backing record changed during read", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(record); err != nil {
		return managedVMResourceAtomicError("decode protected backing record", err)
	}
	canonical, err := json.Marshal(record)
	if err != nil || !bytes.Equal(data, append(canonical, '\n')) {
		return managedVMResourceAtomicError("protected backing record is not canonical", err)
	}
	return nil
}

func sameProtectedReadStat(before, after unix.Stat_t) bool {
	// Reading may advance atime; changes to content, ownership, linkage or identity may not.
	before.Atim = after.Atim
	return before == after
}

// The caller holds the exact publication lock for the selected record in a pinned,
// root-private metadata directory. Only the canonical name publishes authority.
func writeProtectedRecord[
	T protectedBackingAnchor | protectedBackingRecord | protectedLogicalRecord | protectedKernelReceipt | guestControlCredentialRecord | guestControlBackingReceipt,
](
	ctx context.Context, directory int, name string, record T,
) (returnErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil || len(data)+1 > protectedBackingRecordLimit {
		return managedVMResourceAtomicError("encode bounded protected backing record", err)
	}
	next := name + ".next"
	if err := discardProtectedRecordStage(ctx, directory, next); err != nil {
		return err
	}
	fd, err := openProtectedFile(ctx, directory, next, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	data = append(data, '\n')
	for offset := 0; offset < len(data); {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := unix.Pwrite(fd, data[offset:], int64(offset))
		if err != nil || n == 0 {
			return managedVMResourceAtomicError("write protected backing record", errors.Join(err, io.ErrNoProgress))
		}
		offset += n
	}
	if err := unix.Fsync(fd); err != nil {
		return managedVMResourceAtomicError("sync protected backing record", err)
	}
	if err := unix.Renameat(directory, next, directory, name); err != nil {
		return managedVMResourceAtomicError("publish protected backing record", err)
	}
	if err := unix.Fsync(directory); err != nil {
		return managedVMResourceAtomicError("sync protected backing record directory", err)
	}
	return nil
}

// Only writeProtectedRecord's fixed staging leaf is eligible. Its bytes may be
// incomplete, and are never decoded or used to select any other object.
func discardProtectedRecordStage(ctx context.Context, directory int, name string) (returnErr error) {
	fd, err := unix.Openat2(directory, name, &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: protectedBackingResolve,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return managedVMResourceAtomicError("pin unpublished backing record", err)
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	var pinned, named unix.Stat_t
	if err := unix.Fstat(fd, &pinned); err != nil {
		return managedVMResourceAtomicError("inspect unpublished backing record", err)
	}
	// An interrupted creation may retain permissions restricted by the process umask.
	if pinned.Mode&unix.S_IFMT != unix.S_IFREG || pinned.Mode&07777&^0600 != 0 ||
		pinned.Uid != 0 || pinned.Gid != 0 || pinned.Nlink != 1 || pinned.Ino == 0 ||
		pinned.Size < 0 || pinned.Size > protectedBackingRecordLimit {
		return managedVMResourceValidationError("unpublished backing record has unsafe metadata")
	}
	if err := unix.Fstatat(directory, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
		!sameProtectedReadStat(pinned, named) {
		return managedVMResourceAtomicError("unpublished backing record changed before cleanup", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(directory, name, 0); err != nil {
		return managedVMResourceAtomicError("remove unpublished backing record", err)
	}
	return nil
}

func closeProtectedFDs(fds []int) error {
	var err error
	for index := len(fds) - 1; index >= 0; index-- {
		err = errors.Join(err, unix.Close(fds[index]))
	}
	return err
}
