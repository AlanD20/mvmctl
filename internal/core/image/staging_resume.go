package image

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"mvmctl/internal/infra"
	"mvmctl/pkg/errs"
)

func (s *Service) openRetainedLocalImport(
	ctx context.Context, imageID string, requested *LocalImport,
) (_ *stagedImage, returnErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cacheDir, err := infra.GetCacheDir()
	if err != nil {
		return nil, err
	}
	cache, err := os.OpenRoot(cacheDir)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, "open retained import cache", err)
	}
	retained, err := cache.OpenRoot(filepath.Join("images", "staging", imageID))
	cacheErr := cache.Close()
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, "no retained optimization exists for this image ID",
			errors.Join(err, cacheErr))
	}
	if cacheErr != nil {
		return nil, errors.Join(cacheErr, retained.Close())
	}
	record, _, readErr := readStagedRecovery(ctx, retained)
	closeErr := retained.Close()
	if readErr != nil || closeErr != nil {
		return nil, errs.WrapMsg(errs.CodeImageImportFailed, "retained optimization manifest is unavailable or unsafe",
			errors.Join(readErr, closeErr))
	}
	if err := record.SourceFilesystem.Validate(); err != nil {
		return nil, err
	}
	path := record.SourcePath
	base := filepath.Join(cacheDir, "images", imageID)
	if path != base+".img" && path != base+"."+string(record.SourceFilesystem) {
		return nil, errs.New(errs.CodeImageImportFailed, "retained source is not this image's managed extracted file")
	}
	filesystem, err := s.resolveFSType(ctx, path)
	if err != nil {
		return nil, err
	}
	stage, err := openStagedImage(ctx, path, imageID, filesystem, stagingRequireRecovery)
	if err != nil {
		return nil, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, stage.close(false))
		}
	}()
	// The initial read locates the extracted file. Only the record re-read under the
	// staging lock can authorize reuse of that file for the exact local declaration.
	local := stage.recovery.LocalImport
	if local == nil || local.Timestamp == "" || !requested.intent.matches(local.Intent) {
		return nil, errs.New(errs.CodeImageImportFailed, "retained optimization belongs to a different local import")
	}
	if !local.StandaloneSource || !requested.standaloneSource {
		return nil, errs.New(errs.CodeImageImportFailed, "resume requires a standalone local image source")
	}
	if err := requested.intent.checkSource(); err != nil {
		return nil, err
	}
	return stage, nil
}
