package authorityfs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// RemoveVMCacheDirectory removes one exact VM bookkeeping tree under the selected cache.
func RemoveVMCacheDirectory(ctx context.Context, cachePath, vmID string) error {
	if !filepath.IsAbs(cachePath) || filepath.Clean(cachePath) != cachePath || cachePath == "/" ||
		!filepath.IsLocal(vmID) || filepath.Base(vmID) != vmID || vmID == "." {
		return fmt.Errorf("invalid managed VM directory selection")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The selected cache may be its own filesystem. Its fixed vms child and all
	// VM files must stay on that filesystem.
	root, err := unix.Openat2(unix.AT_FDCWD, cachePath, &unix.OpenHow{
		Flags:   cacheDirectoryPathFlags,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open selected cache: %w", err)
	}
	defer unix.Close(root)
	parent, err := unix.Openat2(root, "vms", &unix.OpenHow{
		Flags: cacheDirectoryPathFlags, Resolve: resolveManaged,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open managed VM directory parent: %w", err)
	}
	defer unix.Close(parent)
	target, err := unix.Openat2(parent, vmID, &unix.OpenHow{
		Flags: cacheDirectoryPathFlags, Resolve: resolveManaged,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open exact managed VM directory: %w", err)
	}
	defer unix.Close(target)
	return removeOpenedCacheEntry(ctx, parent, vmID, target, true)
}
