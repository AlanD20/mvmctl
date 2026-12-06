package cache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/pkg/errs"
)

const (
	warmDirectoryFlags = unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	warmResolvePath    = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS
	warmResolveEntry   = warmResolvePath | unix.RESOLVE_NO_XDEV
)

// Image IDs are lowercase SHA256 digests. The suffix is the filesystem type
// recorded by the producer, with a separate .tmp suffix during publication.
var warmImageName = regexp.MustCompile(`^[a-f0-9]{64}\.[A-Za-z0-9_+-]+$`)

// PruneWarmImages removes finalized and temporary warm images under the
// existing per-image lock. A preview never creates the pool or a lock.
func (s *Service) PruneWarmImages(ctx context.Context, dryRun bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, errs.WrapMsg(errs.CodeCacheCleanFailed, "inspect warm-image pool", err)
	}
	uid := os.Getuid()
	if callerUID, _, sudo := infra.GetRealUserIDs(); sudo {
		uid = callerUID
	}
	anchor, relative := infra.WarmImagesCleanupLocation(s.cacheDir, uid)
	pool, err := openWarmPool(ctx, anchor, relative)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errs.WrapMsg(errs.CodeCacheCleanFailed, "open warm-image pool", err)
	}
	defer pool.Close()

	var poolStat unix.Stat_t
	if err := unix.Fstat(int(pool.Fd()), &poolStat); err != nil {
		return false, errs.WrapMsg(errs.CodeCacheCleanFailed, "inspect warm-image pool", err)
	}
	if poolStat.Uid != uint32(uid) {
		return false, errs.New(errs.CodeCacheCleanFailed, "warm-image pool is owned by a different user")
	}
	names, err := pool.Readdirnames(-1)
	if err != nil {
		return false, errs.WrapMsg(errs.CodeCacheCleanFailed, "list warm-image pool", err)
	}
	slices.Sort(names)

	found := false
	seen := make(map[string]bool)
	for _, name := range names {
		base := strings.TrimSuffix(name, ".tmp")
		if strings.HasSuffix(base, ".lock") || !warmImageName.MatchString(base) || seen[base] {
			continue
		}
		seen[base] = true
		pruned, err := pruneWarmImage(ctx, int(pool.Fd()), base, uint32(uid), dryRun)
		found = found || pruned
		if err != nil {
			return found, errs.WrapMsg(errs.CodeCacheCleanFailed, fmt.Sprintf("prune warm image %q", base), err)
		}
	}
	return found, nil
}

func openWarmPool(ctx context.Context, anchor, relative string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(anchor)
	if err != nil {
		return nil, err
	}
	fsRoot, err := unix.Open("/", unix.O_PATH|warmDirectoryFlags, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fsRoot)
	anchorPath := strings.TrimPrefix(absolute, "/")
	if anchorPath == "" {
		anchorPath = "."
	}
	anchorFD, err := unix.Openat2(fsRoot, anchorPath, &unix.OpenHow{
		Flags: unix.O_PATH | warmDirectoryFlags, Resolve: warmResolvePath,
	})
	if err != nil {
		return nil, err
	}
	defer unix.Close(anchorFD)
	fd, err := unix.Openat2(anchorFD, relative, &unix.OpenHow{
		Flags: unix.O_RDONLY | warmDirectoryFlags, Resolve: warmResolveEntry,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(anchor, relative)), nil
}

func pruneWarmImage(ctx context.Context, poolFD int, base string, uid uint32, dryRun bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	lockName := base + ".lock"
	lockFD, err := openWarmFile(poolFD, lockName, unix.O_RDWR|unix.O_NONBLOCK|unix.O_NOCTTY)
	if err != nil {
		return false, fmt.Errorf("open existing lock: %w", err)
	}
	defer unix.Close(lockFD)
	lock, err := warmRegularFile(lockFD, uid)
	if err != nil {
		return false, fmt.Errorf("inspect existing lock: %w", err)
	}
	if err := unix.Flock(lockFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false, fmt.Errorf("acquire existing lock: %w", err)
	}
	found := false
	for _, name := range []string{base + ".tmp", base} {
		pruned, err := pruneWarmFile(ctx, poolFD, lockName, name, lock, uid, dryRun)
		found = found || pruned
		if err != nil {
			return found, fmt.Errorf("%s: %w", name, err)
		}
	}
	return found, nil
}

func pruneWarmFile(
	ctx context.Context,
	poolFD int,
	lockName, name string,
	lock unix.Stat_t,
	uid uint32,
	dryRun bool,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	fd, err := openWarmFile(poolFD, name, unix.O_PATH)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	if _, err := warmRegularFile(fd, uid); err != nil {
		return false, err
	}
	if dryRun {
		return true, nil
	}

	currentLockFD, err := openWarmFile(poolFD, lockName, unix.O_PATH)
	if err != nil {
		return false, fmt.Errorf("recheck existing lock: %w", err)
	}
	defer unix.Close(currentLockFD)
	currentLock, err := warmRegularFile(currentLockFD, uid)
	if err != nil {
		return false, err
	}
	if currentLock.Dev != lock.Dev || currentLock.Ino != lock.Ino {
		return false, fmt.Errorf("warm-image lock was replaced")
	}
	if err := unix.Unlinkat(poolFD, name, 0); err != nil {
		return false, err
	}
	return true, nil
}

func openWarmFile(parentFD int, name string, flags int) (int, error) {
	return unix.Openat2(parentFD, name, &unix.OpenHow{
		Flags: uint64(flags | unix.O_NOFOLLOW | unix.O_CLOEXEC), Resolve: warmResolveEntry,
	})
}

func warmRegularFile(fd int, uid uint32) (unix.Stat_t, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return stat, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Uid != uid || stat.Nlink != 1 {
		return stat, fmt.Errorf("expected a regular file owned by the operator with one link")
	}
	return stat, nil
}
