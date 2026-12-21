package authorityfs

import (
	"context"
	"fmt"

	"golang.org/x/sys/unix"
)

// CacheCleanupIdentity identifies the selected directory in the caller's mount namespace.
type CacheCleanupIdentity struct {
	Major   uint32 `json:"major"`
	Minor   uint32 `json:"minor"`
	Inode   uint64 `json:"inode"`
	MountID uint64 `json:"mount_id"`
}

func (identity CacheCleanupIdentity) Valid() bool {
	return identity.Inode != 0 && identity.MountID != 0
}

func readCacheCleanupIdentity(fd int) (CacheCleanupIdentity, error) {
	const mask = unix.STATX_INO | unix.STATX_MNT_ID
	var stat unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, mask, &stat); err != nil {
		return CacheCleanupIdentity{}, err
	}
	identity := CacheCleanupIdentity{
		Major:   stat.Dev_major,
		Minor:   stat.Dev_minor,
		Inode:   stat.Ino,
		MountID: stat.Mnt_id,
	}
	if stat.Mask&mask != mask || !identity.Valid() {
		return CacheCleanupIdentity{}, fmt.Errorf("kernel did not report cache entry identity")
	}
	return identity, nil
}

// Identity reports the identity of the pinned cleanup directory.
func (cache *CacheCleanup) Identity(ctx context.Context) (CacheCleanupIdentity, error) {
	if err := ctx.Err(); err != nil {
		return CacheCleanupIdentity{}, err
	}
	if cache.path == "" || cache.root < 0 {
		return CacheCleanupIdentity{}, fmt.Errorf("cache cleanup capability is closed")
	}
	return readCacheCleanupIdentity(cache.root)
}

// CheckCacheCleanupIdentity compares the descriptor used for effects with the expected selection.
func CheckCacheCleanupIdentity(ctx context.Context, fd int, expected CacheCleanupIdentity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := readCacheCleanupIdentity(fd)
	if err != nil {
		return err
	}
	if current != expected {
		return fmt.Errorf("selected cache identity changed")
	}
	return nil
}
