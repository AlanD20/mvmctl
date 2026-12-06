// Package kernelprojection coordinates caller-owned kernel files and SQLite rows.
package kernelprojection

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// Lock serializes the same cache and ID through both root and caller effects.
// Closing the returned file releases the lock. Keep its name linked across operations.
func Lock(ctx context.Context, cacheRoot, id string) (_ *os.File, returnErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cacheFD, err := unix.Openat2(unix.AT_FDCWD, cacheRoot, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, fmt.Errorf("open kernel projection cache: %w", err)
	}
	defer unix.Close(cacheFD)
	fd, err := openLock(
		ctx, cacheFD, id, uint32(os.Geteuid()), unix.O_RDWR|unix.O_CREAT|unix.O_NOCTTY|unix.O_NONBLOCK, 0600,
	)
	if err != nil {
		return nil, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, unix.Close(fd))
		}
	}()

	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return nil, fmt.Errorf("lock kernel projection: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var marker [4]byte
	binary.LittleEndian.PutUint32(marker[:], uint32(os.Getpid()))
	n, err := unix.Pwrite(fd, marker[:], 0)
	if err != nil {
		return nil, fmt.Errorf("register kernel projection lock owner: %w", err)
	}
	if n != len(marker) {
		return nil, fmt.Errorf("register kernel projection lock owner: %w", io.ErrShortWrite)
	}
	return os.NewFile(uintptr(fd), lockName(id)), nil
}

// RequireOwner fences a delayed receiver against a replacement caller. It must
// run under root's logical kernel lock, with the connected peer's kernel PID.
// The marker coordinates caller effects and confers no root authority.
func RequireOwner(ctx context.Context, cacheFD int, id string, uid uint32, pid int32) error {
	pathFD, err := openLock(ctx, cacheFD, id, uid, unix.O_PATH, 0)
	if err != nil {
		return err
	}
	defer unix.Close(pathFD)
	// Reopen only the pinned regular file. Opening a caller-controlled leaf
	// directly for reads could activate a substituted device or FIFO as root.
	fd, err := unix.Open("/proc/self/fd/"+strconv.Itoa(pathFD), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("read pinned kernel projection lock: %w", err)
	}
	defer unix.Close(fd)
	// A linked marker can outlive a caller. A separate open description must
	// be excluded by the exclusive projection lock before its PID is useful.
	if err := unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		return errors.Join(errors.New("kernel projection is not exclusively locked"), err)
	}
	var marker [4]byte
	n, err := unix.Pread(fd, marker[:], 0)
	if err != nil {
		return fmt.Errorf("read kernel projection lock owner: %w", err)
	}
	if n != len(marker) || pid <= 0 || binary.LittleEndian.Uint32(marker[:]) != uint32(pid) {
		return errors.New("kernel projection lock owner changed")
	}
	return nil
}

func openLock(ctx context.Context, cacheFD int, id string, uid uint32, flags int, mode uint64) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	fd, err := unix.Openat2(cacheFD, lockName(id), &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Mode:    mode,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return -1, fmt.Errorf("open kernel projection lock: %w", err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return -1, errors.Join(err, unix.Close(fd))
	}
	if stat.Uid != uid || stat.Mode != unix.S_IFREG|0600 || stat.Nlink != 1 {
		return -1, errors.Join(errors.New("unexpected kernel projection lock file metadata"), unix.Close(fd))
	}
	return fd, nil
}

func lockName(id string) string {
	return fmt.Sprintf(".kernel-operation-%x", sha256.Sum256([]byte(id)))
}
