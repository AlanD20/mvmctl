package image

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// RemoveImage removes managed files before retiring the image record.
// The caller supplies the image's current VM references.
func (s *Service) RemoveImage(ctx context.Context, image *model.ImageItem, force bool) error {
	hasVMs := len(image.VMs) > 0
	if hasVMs && !force {
		return errs.New(errs.CodeImageError, "Image is referenced by VMs")
	}
	if err := s.RemoveImageFiles(ctx, image); err != nil {
		return err
	}
	if hasVMs {
		return s.repo.SoftDelete(ctx, image.ID)
	}
	return s.repo.Delete(ctx, image.ID)
}

func warmImagePath(dir, imageID, fsType string) string {
	return filepath.Join(dir, imageID+"."+fsType)
}

// RemoveImageFiles unlinks the image's managed files without changing database state.
func (s *Service) RemoveImageFiles(ctx context.Context, image *model.ImageItem) error {
	if image.ID == "" || image.ID == "." || image.ID == ".." ||
		filepath.Base(image.ID) != image.ID || strings.ContainsAny(image.FSType, "./") {
		return errs.New(errs.CodeImageError, "Invalid managed image filename")
	}
	cacheDir, err := infra.GetCacheDir()
	if err != nil {
		return errs.WrapMsg(errs.CodeImageError, "resolve managed image directory", err)
	}
	imagesDir := filepath.Join(cacheDir, "images")
	imagesFD, err := openImageRemovalDirectory(ctx, imagesDir)
	if err != nil {
		return errs.WrapMsg(errs.CodeImageError, "open managed image directory", err)
	}
	defer unix.Close(imagesFD)

	warmDir, configured := infra.ConfiguredWarmImagesDir(imagesDir)
	if !configured {
		warmDir, err = infra.GetWarmImagesDir(ctx)
		if err != nil {
			return errs.WrapMsg(errs.CodeImageError, "resolve private warm-image pool", err)
		}
	}
	var warmFD int
	if filepath.Dir(warmDir) == imagesDir {
		warmFD, err = openImageRemovalChild(ctx, imagesFD, filepath.Base(warmDir))
	} else {
		warmFD, err = openImageRemovalDirectory(ctx, warmDir)
	}
	if err != nil {
		return errs.WrapMsg(errs.CodeImageError, "open warm-image pool", err)
	}
	defer unix.Close(warmFD)

	warmName := filepath.Base(warmImagePath(warmDir, image.ID, image.FSType))
	lockName := warmName + ".lock"
	const lockFlags = unix.O_RDWR | unix.O_CREAT | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	lockFD, err := unix.Openat(warmFD, lockName, lockFlags, 0644)
	if err != nil {
		return errs.WrapMsg(errs.CodeImageError, "open warm-image lock", err)
	}
	// Closing releases the flock. Keep its file so waiters share the same inode.
	defer unix.Close(lockFD)
	var lockStat unix.Stat_t
	if err := unix.Fstat(lockFD, &lockStat); err != nil {
		return errs.WrapMsg(errs.CodeImageError, "inspect warm-image lock", err)
	}
	if lockStat.Mode&unix.S_IFMT != unix.S_IFREG {
		return errs.New(errs.CodeImageError, "Warm-image lock must be a regular file")
	}
	if err := unix.Flock(lockFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return errs.New(errs.CodeImageError, "warm image is busy. Retry removal after use",
				errs.WithClass(errs.ClassRetryable), errs.WithEntity(image.ID))
		}
		return errs.WrapMsg(errs.CodeImageError, "lock warm image for removal", err)
	}

	if err := removeImageLeaves(ctx, warmFD, warmDir, []string{warmName + ".tmp", warmName}); err != nil {
		return err
	}
	names := []string{image.ID + "." + CompressionFormat}
	for _, ext := range infra.SupportedImageExtensions {
		names = append(names, image.ID+ext)
	}
	return removeImageLeaves(ctx, imagesFD, imagesDir, names)
}

// Walk from the filesystem root and resolve each component without following links.
func openImageRemovalDirectory(ctx context.Context, path string) (int, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return -1, err
	}
	fd, err := unix.Open("/", imageDirectoryFlags, 0)
	if err != nil {
		return -1, err
	}
	for _, name := range strings.Split(strings.TrimPrefix(absolute, "/"), "/") {
		next, err := openImageRemovalChild(ctx, fd, name)
		unix.Close(fd)
		if err != nil {
			return -1, fmt.Errorf("open directory %q at %q: %w", name, absolute, err)
		}
		fd = next
	}
	return fd, nil
}

const imageDirectoryFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW

func openImageRemovalChild(ctx context.Context, parent int, name string) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	child, err := unix.Openat(parent, name, imageDirectoryFlags, 0)
	if !errors.Is(err, unix.ENOENT) {
		return child, err
	}
	err = unix.Mkdirat(parent, name, uint32(infra.CacheDirPerm))
	created := err == nil
	if !created && !errors.Is(err, unix.EEXIST) {
		return -1, err
	}
	child, err = unix.Openat(parent, name, imageDirectoryFlags, 0)
	if err != nil {
		return -1, err
	}
	uid, gid, sudo := infra.GetRealUserIDs()
	if created && sudo {
		if err := unix.Fchownat(child, "", uid, gid, unix.AT_EMPTY_PATH); err != nil {
			unix.Close(child)
			return -1, err
		}
	}
	return child, nil
}

func removeImageLeaves(ctx context.Context, fd int, directory string, names []string) error {
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(directory, name)
		if err := unix.Unlinkat(fd, name, 0); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return errs.Wrap(errs.CodeImageError, &os.PathError{Op: "unlink", Path: path, Err: err})
		}
		slog.Info("Removed image file", "path", path)
	}
	return nil
}
