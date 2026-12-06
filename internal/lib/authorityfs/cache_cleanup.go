package authorityfs

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const cachePathFlags = unix.O_PATH | unix.O_CLOEXEC | unix.O_NOFOLLOW
const cacheDirectoryPathFlags = cachePathFlags | unix.O_DIRECTORY

// CacheCleanup pins the ordinary caller's selected cache and its parent for removal.
type CacheCleanup struct {
	path   string
	name   string
	parent int
	root   int
}

// OpenCacheCleanup resolves an absolute cache without following symlinks. The
// parent may be on a separate filesystem; the cache itself must be removable
// from that parent. An absent cache returns nil.
func OpenCacheCleanup(ctx context.Context, path string) (*CacheCleanup, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return nil, fmt.Errorf("invalid cache directory %q", path)
	}
	fsRoot, err := unix.Open("/", cacheDirectoryPathFlags, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fsRoot)
	parentPath := strings.TrimPrefix(filepath.Dir(path), "/")
	if parentPath == "" {
		parentPath = "."
	}
	parent, err := unix.Openat2(fsRoot, parentPath, &unix.OpenHow{
		Flags: cacheDirectoryPathFlags, Resolve: resolveBeneath,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open cache parent %q: %w", filepath.Dir(path), err)
	}
	name := filepath.Base(path)
	root, err := unix.Openat2(parent, name, &unix.OpenHow{
		Flags: cacheDirectoryPathFlags, Resolve: resolveManaged,
	})
	if err != nil {
		unix.Close(parent)
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, fmt.Errorf("open cache directory %q without crossing mounts: %w", path, err)
	}
	return &CacheCleanup{path: path, name: name, parent: parent, root: root}, nil
}

// Close releases both retained descriptors. The cleanup capability has one owner.
func (cache *CacheCleanup) Close() error {
	if cache.path == "" || cache.root < 0 {
		return nil
	}
	err := errors.Join(unix.Close(cache.root), unix.Close(cache.parent))
	cache.root, cache.parent = -1, -1
	return err
}

// Preflight rejects mounts at or below the selected cache, even when an ordinary
// caller cannot inspect a root-owned subtree. It also checks the fixed directories
// used by existing cache-prune stages as pathname ancestors.
func (cache *CacheCleanup) Preflight(ctx context.Context) error {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("inspect cache mount boundaries: %w", err)
	}
	defer file.Close()
	if err := rejectCacheMounts(ctx, file, cache.path); err != nil {
		return err
	}
	if err := cache.checkBinding(ctx); err != nil {
		return err
	}
	for _, path := range []string{"vms", "images", "images/ready", "kernels", "bin", "appliance", "tmp", "tmp/ready"} {
		fd, err := unix.Openat2(cache.root, path, &unix.OpenHow{
			Flags: cacheDirectoryPathFlags, Resolve: resolveManaged,
		})
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect cache prune directory %q: %w", path, err)
		}
		if err := unix.Close(fd); err != nil {
			return err
		}
	}
	return nil
}

func rejectCacheMounts(ctx context.Context, mountInfo io.Reader, path string) error {
	// mountinfo encodes characters that could otherwise be field separators.
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	lines := bufio.NewScanner(mountInfo)
	reported := false
	for lines.Scan() {
		reported = true
		if err := ctx.Err(); err != nil {
			return err
		}
		fields := strings.FieldsFunc(lines.Text(), func(r rune) bool { return r == ' ' })
		if len(fields) < 10 || !strings.HasPrefix(fields[4], "/") {
			return fmt.Errorf("invalid mountinfo while inspecting cache %q", path)
		}
		mount := unescape.Replace(fields[4])
		if mount == path || strings.HasPrefix(mount, path+"/") {
			return fmt.Errorf("mounted data at %q must be handled before cache cleanup", mount)
		}
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("read cache mount boundaries: %w", err)
	}
	if !reported {
		return fmt.Errorf("kernel did not report cache mount boundaries")
	}
	return nil
}

func (cache *CacheCleanup) checkBinding(ctx context.Context) error {
	if cache.path == "" || cache.root < 0 {
		return fmt.Errorf("cache cleanup capability is closed")
	}
	current, err := OpenCacheCleanup(ctx, cache.path)
	if err != nil {
		return err
	}
	if current == nil {
		return fmt.Errorf("cache directory %q disappeared during cleanup", cache.path)
	}
	defer current.Close()
	matches, err := sameCacheEntry(cache.parent, current.parent)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("cache parent %q was replaced during cleanup", filepath.Dir(cache.path))
	}
	matches, err = sameCacheEntry(cache.root, current.root)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("cache directory %q was replaced during cleanup", cache.path)
	}
	return nil
}

func sameCacheEntry(first, second int) (bool, error) {
	const mask = unix.STATX_INO | unix.STATX_MNT_ID
	var a, b unix.Statx_t
	if err := unix.Statx(first, "", unix.AT_EMPTY_PATH, mask, &a); err != nil {
		return false, err
	}
	if err := unix.Statx(second, "", unix.AT_EMPTY_PATH, mask, &b); err != nil {
		return false, err
	}
	if a.Mask&mask != mask || b.Mask&mask != mask {
		return false, fmt.Errorf("kernel did not report cache entry identity")
	}
	return a.Ino == b.Ino && a.Mnt_id == b.Mnt_id, nil
}

// PruneArtifacts handles the fixed service binary and appliance directories.
// The appliance is projected in dry-run output. A real retry still reports the
// service binary directory as cleared when it is already absent.
func (cache *CacheCleanup) PruneArtifacts(ctx context.Context, dryRun bool) (bool, bool, error) {
	if err := cache.Preflight(ctx); err != nil {
		return false, false, err
	}
	_, err := cache.pruneArtifactDirectory(ctx, "bin", dryRun)
	if err != nil {
		return false, false, err
	}
	appliance, err := cache.pruneArtifactDirectory(ctx, "appliance", dryRun)
	return !dryRun, appliance, err
}

func (cache *CacheCleanup) pruneArtifactDirectory(ctx context.Context, name string, dryRun bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	fd, err := unix.Openat2(cache.root, name, &unix.OpenHow{
		Flags: cacheDirectoryPathFlags, Resolve: resolveManaged,
	})
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	if dryRun {
		return true, nil
	}
	if err := removeOpenedCacheEntry(ctx, cache.root, name, fd, true); err != nil {
		return false, fmt.Errorf("prune cache directory %q: %w", name, err)
	}
	return true, nil
}

// Remove removes the cache after protected cleanup acknowledges retirement.
// The fixed quarantine may only be removed as an empty directory.
func (cache *CacheCleanup) Remove(ctx context.Context, quarantine string) error {
	if !filepath.IsLocal(quarantine) || filepath.Base(quarantine) != quarantine || quarantine == "." {
		return fmt.Errorf("invalid protected cache quarantine %q", quarantine)
	}
	if err := cache.Preflight(ctx); err != nil {
		return err
	}
	quarantineFD, err := unix.Openat2(cache.root, quarantine, &unix.OpenHow{
		Flags: cacheDirectoryPathFlags, Resolve: resolveManaged,
	})
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("open protected cache quarantine: %w", err)
	}
	if err == nil {
		defer unix.Close(quarantineFD)
		if err := checkCacheQuarantine(ctx, quarantineFD); err != nil {
			return err
		}
	} else {
		quarantineFD = -1
	}
	// The root-recorded directory lets an interrupted uninstall distinguish the
	// original cache from a reused locator. Keep it through ordinary removal.
	if err := removeCacheContents(ctx, cache.root, quarantine); err != nil {
		return err
	}
	if err := cache.checkBinding(ctx); err != nil {
		return err
	}
	if quarantineFD >= 0 {
		if err := unlinkCheckedCacheEntry(ctx, cache.root, quarantine, quarantineFD, unix.AT_REMOVEDIR); err != nil {
			return fmt.Errorf("remove empty protected cache quarantine: %w", err)
		}
	}
	return unlinkCheckedCacheEntry(ctx, cache.parent, cache.name, cache.root, unix.AT_REMOVEDIR)
}

func checkCacheQuarantine(ctx context.Context, fd int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	readFD, err := unix.Openat2(fd, ".", &unix.OpenHow{Flags: directoryFlags, Resolve: resolveManaged})
	if errors.Is(err, unix.EACCES) {
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			return err
		}
		// Root verifies its private quarantine before acknowledging retirement.
		// The ordinary caller can pin it, and can only rmdir it when empty.
		if stat.Uid == 0 && stat.Gid == 0 && stat.Mode&07777 == 0700 {
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("inspect protected cache quarantine: %w", err)
	}
	dir := os.NewFile(uintptr(readFD), "protected cache quarantine")
	defer dir.Close()
	names, err := dir.Readdirnames(1)
	if len(names) != 0 {
		return fmt.Errorf("protected cache quarantine is not empty")
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("inspect protected cache quarantine: %w", err)
	}
	return nil
}

func removeCacheContents(ctx context.Context, parent int, quarantine string) error {
	fd, err := unix.Openat2(parent, ".", &unix.OpenHow{Flags: directoryFlags, Resolve: resolveManaged})
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), "cache cleanup")
	defer dir.Close()
	for {
		names, err := dir.Readdirnames(128)
		for _, name := range names {
			if name == quarantine {
				continue
			}
			if err := removeCacheEntry(ctx, parent, name); err != nil {
				return fmt.Errorf("remove cache entry %q: %w", name, err)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func removeCacheEntry(ctx context.Context, parent int, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entry, err := unix.Openat2(parent, name, &unix.OpenHow{Flags: cachePathFlags, Resolve: resolveManaged})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(entry)
	var stat unix.Stat_t
	if err := unix.Fstat(entry, &stat); err != nil {
		return err
	}
	return removeOpenedCacheEntry(ctx, parent, name, entry, stat.Mode&unix.S_IFMT == unix.S_IFDIR)
}

func removeOpenedCacheEntry(ctx context.Context, parent int, name string, entry int, directory bool) error {
	flags := 0
	if directory {
		if err := removeCacheContents(ctx, entry, ""); err != nil {
			return err
		}
		flags = unix.AT_REMOVEDIR
	}
	return unlinkCheckedCacheEntry(ctx, parent, name, entry, flags)
}

func unlinkCheckedCacheEntry(ctx context.Context, parent int, name string, entry int, flags int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := unix.Openat2(parent, name, &unix.OpenHow{Flags: cachePathFlags, Resolve: resolveManaged})
	if err != nil {
		return err
	}
	defer unix.Close(current)
	matches, err := sameCacheEntry(entry, current)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("cache entry was replaced during cleanup")
	}
	return unix.Unlinkat(parent, name, flags)
}
