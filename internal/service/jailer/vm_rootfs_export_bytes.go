package jailer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"golang.org/x/sys/unix"
)

func admitVMRootfsExportSpace(ctx context.Context, source, target int, length uint64, sourceRunning bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if length == 0 || length > math.MaxInt64 {
		return instanceValidationError("VM export copy extent is invalid")
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(target, &fs); err != nil {
		return instanceAtomicError("inspect available space on VM export filesystem", err)
	}
	return requireVMRootfsExportBlocks(ctx, source, length, sourceRunning, fs)
}

func requireVMRootfsExportBlocks(
	ctx context.Context,
	source int,
	length uint64,
	sourceRunning bool,
	fs unix.Statfs_t,
) error {
	blockSize := fs.Frsize
	if blockSize == 0 {
		blockSize = fs.Bsize
	}
	if blockSize <= 0 {
		return instanceValidationError("VM export filesystem accounting block size is invalid")
	}
	unit := uint64(blockSize)
	// Compare in blocks to avoid overflowing the reported capacity in bytes.
	needed := 1 + (length-1)/unit
	if needed <= fs.Bavail {
		return nil
	}
	// A running guest can fill holes before pause. The logical extent is the
	// bound for that case. A quiesced source can use the copy's sparse extents.
	if !sourceRunning {
		var err error
		needed, err = countVMRootfsExportBlocks(ctx, source, length, unit)
		if err != nil {
			return err
		}
		if needed <= fs.Bavail {
			return nil
		}
	}
	return instanceAtomicError(fmt.Sprintf(
		"insufficient space on VM export filesystem (need %d blocks of %d bytes, have %d)",
		needed, unit, fs.Bavail,
	), unix.ENOSPC)
}

func countVMRootfsExportBlocks(ctx context.Context, source int, length, unit uint64) (uint64, error) {
	before, err := statVMRootfsExportSource(source, length)
	if err != nil {
		return 0, err
	}
	var blocks, lastBlockEnd uint64
	err = walkVMRootfsExportData(ctx, source, length, func(start, end uint64) error {
		// Different source extents can occupy the same destination block.
		blockEnd := 1 + (end-1)/unit
		blocks += blockEnd - max(start/unit, lastBlockEnd)
		lastBlockEnd = blockEnd
		return nil
	})
	if err != nil {
		return 0, err
	}
	var after unix.Stat_t
	if err := unix.Fstat(source, &after); err != nil || !sameProtectedReadStat(before, after) {
		return 0, instanceAtomicError("VM export source changed during space admission", err)
	}
	return blocks, nil
}

func copyVMRootfsExportBytes(ctx context.Context, source, target int, length uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	before, err := statVMRootfsExportSource(source, length)
	if err != nil {
		return err
	}
	if err := unix.Ftruncate(target, 0); err != nil {
		return err
	}
	buffer := make([]byte, 1<<20)
	err = walkVMRootfsExportData(ctx, source, length, func(offset, end uint64) error {
		for offset < end {
			if err := ctx.Err(); err != nil {
				return err
			}
			part := buffer[:min(uint64(len(buffer)), end-offset)]
			n, err := unix.Pread(source, part, int64(offset))
			if err != nil || n == 0 {
				return errors.Join(err, io.ErrUnexpectedEOF)
			}
			for written := 0; written < n; {
				if err := ctx.Err(); err != nil {
					return err
				}
				count, err := unix.Pwrite(target, part[written:n], int64(offset)+int64(written))
				if err != nil || count == 0 {
					return errors.Join(err, io.ErrNoProgress)
				}
				written += count
			}
			offset += uint64(n)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Trailing holes still require the exact logical extent, including RLIMIT_FSIZE enforcement.
	if err := unix.Ftruncate(target, int64(length)); err != nil {
		return err
	}
	var probe [1]byte
	n, err := unix.Pread(source, probe[:], int64(length))
	if err != nil || n != 0 {
		return instanceAtomicError("VM export source extent changed", err)
	}
	var after unix.Stat_t
	if err := unix.Fstat(source, &after); err != nil || !sameProtectedReadStat(before, after) {
		return instanceAtomicError("VM export source changed during copy", err)
	}
	return unix.Fsync(target)
}

func statVMRootfsExportSource(source int, length uint64) (unix.Stat_t, error) {
	var stat unix.Stat_t
	if length == 0 || length > math.MaxInt64 {
		return stat, instanceValidationError("VM export copy extent is invalid")
	}
	if err := unix.Fstat(source, &stat); err != nil {
		return stat, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Size != int64(length) || stat.Nlink != 1 {
		return stat, instanceValidationError("VM export protected source extent is invalid")
	}
	return stat, nil
}

// Use the same data ranges for space accounting and copy, including the dense
// fallback on filesystems that lack sparse extent queries.
func walkVMRootfsExportData(
	ctx context.Context,
	source int,
	length uint64,
	visit func(uint64, uint64) error,
) (returnErr error) {
	sourceOffset, err := unix.Seek(source, 0, unix.SEEK_CUR)
	if err != nil {
		return err
	}
	defer func() {
		_, restoreErr := unix.Seek(source, sourceOffset, unix.SEEK_SET)
		returnErr = errors.Join(returnErr, restoreErr)
	}()
	for offset := int64(0); offset < int64(length); {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := unix.Seek(source, offset, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			return nil
		}
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) {
			return visit(uint64(offset), length)
		}
		if err != nil {
			return err
		}
		if data < offset || data >= int64(length) {
			return instanceValidationError("VM export source data extent changed")
		}
		hole, err := unix.Seek(source, data, unix.SEEK_HOLE)
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTSUP) {
			return visit(uint64(data), length)
		}
		if err != nil {
			return err
		}
		if hole <= data || hole > int64(length) {
			return instanceValidationError("VM export source hole extent changed")
		}
		if err := visit(uint64(data), uint64(hole)); err != nil {
			return err
		}
		offset = hole
	}
	return nil
}
