package image

import (
	"context"
	"errors"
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
	warmDir, err := infra.GetWarmImagesDir(ctx)
	if err != nil {
		return errs.WrapMsg(errs.CodeImageError, "resolve warm-image pool", err)
	}
	warmPath := warmImagePath(warmDir, image.ID, image.FSType)
	release, err := infra.AcquireExclusiveFileLock(warmPath + ".lock")
	if err != nil {
		return errs.WrapMsg(errs.CodeImageError, "lock warm image for removal", err)
	}
	// Keep the lock file so all waiters continue to share the same inode.
	defer release()

	imagesDir := filepath.Join(cacheDir, "images")
	paths := []string{warmPath + ".tmp", warmPath, filepath.Join(imagesDir, image.ID+"."+CompressionFormat)}
	for _, ext := range infra.SupportedImageExtensions {
		paths = append(paths, filepath.Join(imagesDir, image.ID+ext))
	}
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := unix.Unlink(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return errs.Wrap(errs.CodeImageError, &os.PathError{Op: "unlink", Path: path, Err: err})
		}
		slog.Info("Removed image file", "path", path)
	}
	return nil
}
