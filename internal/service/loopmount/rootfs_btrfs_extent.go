package loopmount

import (
	"bytes"
	"context"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux Btrfs ioctl ABI, from linux/btrfs.h. Both supported Linux architectures
// (amd64 and arm64) use these ioctl encodings and layouts.
const (
	rootfsBtrfsFSInfoIoctl  = 0x8400941f // BTRFS_IOC_FS_INFO
	rootfsBtrfsDevInfoIoctl = 0xd000941e // BTRFS_IOC_DEV_INFO
)

type rootfsBtrfsFSInfoArgs struct {
	maxID       uint64
	deviceCount uint64
	_           [16]byte // filesystem UUID
	_           uint32   // node size
	sectorBytes uint32
	_           [984]byte
}

type rootfsBtrfsDevInfoArgs struct {
	id         uint64
	_          [16]byte // device UUID
	_          uint64   // allocated bytes
	totalBytes uint64
	_          [3032]byte
	path       [1024]byte
}

type rootfsBtrfsDeviceInfo struct {
	id          uint64
	path        string
	bytes       uint64
	sectorBytes uint64
}

// readRootfsBtrfsDeviceInfo measures the single device's filesystem extent on
// the pinned mount. statfs reports profile-adjusted data space on Btrfs.
func readRootfsBtrfsDeviceInfo(ctx context.Context, fd int) (rootfsBtrfsDeviceInfo, error) {
	if err := ctx.Err(); err != nil {
		return rootfsBtrfsDeviceInfo{}, rootfsAtomicError("probe mounted Btrfs device extent", err)
	}
	var fsInfo rootfsBtrfsFSInfoArgs
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), rootfsBtrfsFSInfoIoctl,
		uintptr(unsafe.Pointer(&fsInfo))); errno != 0 {
		return rootfsBtrfsDeviceInfo{}, rootfsAtomicError("inspect mounted Btrfs filesystem", errno)
	}
	if fsInfo.deviceCount != 1 || fsInfo.maxID == 0 {
		return rootfsBtrfsDeviceInfo{}, rootfsAtomicError("mounted Btrfs filesystem must use one device", nil)
	}
	if err := ctx.Err(); err != nil {
		return rootfsBtrfsDeviceInfo{}, rootfsAtomicError("probe mounted Btrfs device extent", err)
	}
	device := rootfsBtrfsDevInfoArgs{id: fsInfo.maxID}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), rootfsBtrfsDevInfoIoctl,
		uintptr(unsafe.Pointer(&device))); errno != 0 {
		return rootfsBtrfsDeviceInfo{}, rootfsAtomicError("inspect mounted Btrfs device extent", errno)
	}
	pathEnd := bytes.IndexByte(device.path[:], 0)
	if device.id != fsInfo.maxID || pathEnd <= 0 {
		return rootfsBtrfsDeviceInfo{}, rootfsAtomicError("mounted Btrfs device identity is invalid", nil)
	}
	return rootfsBtrfsDeviceInfo{
		id:          device.id,
		path:        string(device.path[:pathEnd]),
		bytes:       device.totalBytes,
		sectorBytes: uint64(fsInfo.sectorBytes),
	}, nil
}
