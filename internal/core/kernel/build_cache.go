package kernel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"mvmctl/internal/infra"
)

func tryCacheHit(ctx context.Context, outputPath, cacheMarker, cachedKernelPath, cacheKey string) bool {
	markerInfo, err := os.Lstat(cacheMarker)
	if err != nil || !markerInfo.Mode().IsRegular() || markerInfo.Size() != int64(len(cacheKey)) {
		return false
	}
	marker, err := os.ReadFile(cacheMarker)
	if err != nil || string(marker) != cacheKey {
		return false
	}
	if err := copyKernelBuildArtifact(ctx, cachedKernelPath, outputPath); err != nil {
		slog.Debug("Failed to restore cached kernel build", "error", err)
		return false
	}
	slog.Info("Using cached kernel build (config hash match)", "path", outputPath)
	return true
}

func publishKernelBuildCache(ctx context.Context, outputPath, cacheMarker, cachedKernelPath, cacheKey string) error {
	cacheDir := filepath.Dir(cachedKernelPath)
	stagingDir, err := os.MkdirTemp(cacheDir, ".kernel-cache-*")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(stagingDir); err != nil {
			slog.Debug("Failed to remove kernel cache staging directory", "path", stagingDir, "error", err)
		}
	}()

	stagedArtifact := filepath.Join(stagingDir, "vmlinux")
	if err := copyKernelBuildArtifact(ctx, outputPath, stagedArtifact); err != nil {
		return err
	}
	artifact, err := os.Open(stagedArtifact)
	if err != nil {
		return err
	}
	if err := errors.Join(artifact.Sync(), artifact.Close()); err != nil {
		return err
	}
	stagedMarker := filepath.Join(stagingDir, "marker")
	if err := os.WriteFile(stagedMarker, []byte(cacheKey), 0644); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// An interrupted copy leaves the final cache path untouched, even when an old marker remains.
	if err := os.Rename(stagedArtifact, cachedKernelPath); err != nil {
		return err
	}
	return os.Rename(stagedMarker, cacheMarker)
}

func copyKernelBuildArtifact(ctx context.Context, sourcePath, destinationPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source, err := os.Lstat(sourcePath)
	if err != nil {
		return err
	}
	if !source.Mode().IsRegular() || source.Size() == 0 {
		return fmt.Errorf("kernel build artifact at %s must be a nonempty regular file", sourcePath)
	}
	if err := infra.CopyPreservingMetadata(sourcePath, destinationPath); err != nil {
		return err
	}
	destination, err := os.Lstat(destinationPath)
	if err != nil {
		return err
	}
	if !destination.Mode().IsRegular() || destination.Size() != source.Size() {
		return fmt.Errorf("copied kernel build artifact at %s does not match the source size", destinationPath)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Chmod(destinationPath, 0755)
}
