package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/image"
	"mvmctl/internal/core/snapshot"
	"mvmctl/internal/core/vm"
	"mvmctl/internal/lib/logging"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func TestImageRemoveWithoutExportPreservesLocalAbsence(t *testing.T) {
	// A supported full-ID orphan selector must not enroll the host just to
	// return ordinary not-found. No privileged service or installed candidate
	// is supplied; the per-test ID has no read-only root export presence hint.
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(t.TempDir())))
	present, err := hasVMImageExportData(t.Context(), id)
	require.NoError(t, err)
	require.False(t, present)
	require.NoError(t, releasePresentVMImageExport(t.Context(), id))
	op := &Operation{Repos: Repos{Image: testutil.NewImageRepo()}}
	result := op.ImageRemove(t.Context(), inputs.ImageInput{Identifiers: []string{id}}, true)
	require.Len(t, result.Items, 1)
	assert.Equal(t, "error", result.Items[0].Status)
	assert.Equal(t, string(errs.CodeImageNotFound), result.Items[0].Code)
}

type failedSnapshotImageLookup struct {
	snapshot.Repository
	err error
}

func (r failedSnapshotImageLookup) ListAll(context.Context) ([]*model.SnapshotItem, error) {
	return nil, r.err
}

func TestImageRemoveRetainsSnapshotImageAndRetriesUnlinkFailure(t *testing.T) {
	if os.Getenv("MVM_IMAGE_REMOVE_TEST_CHILD") != "1" {
		// Isolate the once-cached directory and use a disposable disk warm pool.
		command := exec.CommandContext(t.Context(), os.Args[0],
			"-test.run=^TestImageRemoveRetainsSnapshotImageAndRetriesUnlinkFailure$")
		command.Env = append(os.Environ(),
			"MVM_IMAGE_REMOVE_TEST_CHILD=1", "MVM_CACHE_DIR="+t.TempDir(), "MVM_WARM_POOL=disk")
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		return
	}

	ctx := t.Context()
	cache := os.Getenv("MVM_CACHE_DIR")
	imagesDir := filepath.Join(cache, "images")
	warmDir := filepath.Join(imagesDir, "ready")
	require.NoError(t, os.MkdirAll(warmDir, 0700))

	id := strings.Repeat("a", 64)
	otherID := strings.Repeat("b", 64)
	archive := filepath.Join(imagesDir, id+".zst")
	raw := filepath.Join(imagesDir, id+".img")
	warm := filepath.Join(warmDir, id+".ext4")
	warmTmp := warm + ".tmp"
	warmLock := warm + ".lock"
	callerFile := filepath.Join(t.TempDir(), id+".zst")
	untouched := []string{
		warmLock,
		filepath.Join(imagesDir, id+"-unrelated.zst"),
		filepath.Join(warmDir, otherID+".ext4"),
		filepath.Join(warmDir, otherID+".ext4.tmp"),
		filepath.Join(warmDir, otherID+".ext4.lock"),
		callerFile,
	}
	present := append([]string{archive, raw, warm}, untouched...)
	for _, path := range present {
		require.NoError(t, os.WriteFile(path, []byte(path), 0600))
	}
	before, err := os.Stat(warmLock)
	require.NoError(t, err)
	checkFiles := func(t *testing.T, paths []string) {
		t.Helper()
		for _, path := range paths {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, path, string(data))
		}
	}

	db := testutil.NewInMemoryDB(t)
	imageRepo := image.NewRepository(db)
	snapshotRepo := snapshot.NewRepository(db)
	op := &Operation{
		Repos:    Repos{Image: imageRepo, VM: vm.NewRepository(db), Snapshot: snapshotRepo},
		Services: Services{Image: image.NewService(imageRepo)},
		AuditLog: &logging.AuditLog{},
	}
	require.NoError(t, imageRepo.Upsert(ctx, &model.ImageItem{
		ID: id, Name: "snapshot base", Path: callerFile, FSType: "ext4", IsPresent: true,
	}))
	beforeImage, err := imageRepo.Get(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, beforeImage)
	require.NoError(t, snapshotRepo.Upsert(ctx, &model.SnapshotItem{
		ID: "retained-snapshot", ImageID: id, SourceVMID: "removed-source",
	}))
	input := inputs.ImageInput{Identifiers: []string{id}}
	remove := func(t *testing.T, force bool) errs.OperationResult {
		t.Helper()
		result := op.ImageRemove(ctx, input, force)
		require.Len(t, result.Items, 1)
		return result.Items[0]
	}
	checkImage := func(t *testing.T) {
		t.Helper()
		stored, err := imageRepo.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, beforeImage, stored)
	}

	for _, force := range []bool{false, true} {
		result := remove(t, force)
		assert.Equal(t, "error", result.Status)
		assert.Equal(t, "image.in_use", result.Code)
		assert.Contains(t, result.Message, "1 snapshot(s)")
	}
	checkImage(t)
	checkFiles(t, present)

	lookupErr := errors.New("snapshot lookup failed")
	op.Repos.Snapshot = failedSnapshotImageLookup{err: lookupErr}
	result := remove(t, true)
	assert.Equal(t, "error", result.Status)
	assert.Equal(t, string(errs.CodeDatabaseError), result.Code)
	assert.ErrorIs(t, result.Exception, lookupErr)
	checkImage(t)
	checkFiles(t, present)
	op.Repos.Snapshot = snapshotRepo

	require.NoError(t, snapshotRepo.Delete(ctx, "retained-snapshot"))
	t.Run("symlinked cold directory", func(t *testing.T) {
		redirected := filepath.Join(cache, "redirected-images")
		require.NoError(t, os.Rename(imagesDir, redirected))
		require.NoError(t, os.Symlink(redirected, imagesDir))
		t.Cleanup(func() {
			require.NoError(t, os.Remove(imagesDir))
			require.NoError(t, os.Rename(redirected, imagesDir))
		})

		result := remove(t, true)
		assert.Equal(t, "error", result.Status)
		assert.Equal(t, string(errs.CodeImageError), result.Code)
		assert.ErrorIs(t, result.Exception, syscall.ENOTDIR)
		checkImage(t)
		checkFiles(t, present)
	})
	t.Run("symlink ancestor of configured warm directory", func(t *testing.T) {
		outside := t.TempDir()
		redirect := filepath.Join(cache, "redirected-temp")
		require.NoError(t, os.Symlink(outside, redirect))
		t.Setenv("MVM_WARM_POOL", "")
		t.Setenv("MVM_TEMP_DIR", filepath.Join(redirect, "nested"))
		outsideWarm := filepath.Join(outside, "nested", "ready", id+".ext4")
		require.NoError(t, os.MkdirAll(filepath.Dir(outsideWarm), 0700))
		require.NoError(t, os.WriteFile(outsideWarm, []byte(outsideWarm), 0600))

		result := remove(t, true)
		assert.Equal(t, "error", result.Status)
		assert.Equal(t, string(errs.CodeImageError), result.Code)
		assert.ErrorIs(t, result.Exception, syscall.ENOTDIR)
		checkImage(t)
		checkFiles(t, append(present, outsideWarm))
		_, err := os.Lstat(outsideWarm + ".lock")
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
	require.NoError(t, os.Mkdir(warmTmp, 0700))
	result = remove(t, true)
	assert.Equal(t, "error", result.Status)
	assert.Equal(t, string(errs.CodeImageError), result.Code)
	var unlinkErr *os.PathError
	require.ErrorAs(t, result.Exception, &unlinkErr)
	assert.Equal(t, "unlink", unlinkErr.Op)
	assert.Equal(t, warmTmp, unlinkErr.Path)
	checkImage(t)
	checkFiles(t, present)

	require.NoError(t, os.Remove(warmTmp))
	require.NoError(t, os.WriteFile(warmTmp, []byte("interrupted warm copy"), 0600))
	result = remove(t, true)
	assert.Equal(t, "success", result.Status)
	assert.Equal(t, "image.removed", result.Code)
	stored, err := imageRepo.Get(ctx, id)
	require.NoError(t, err)
	assert.Nil(t, stored)
	for _, path := range []string{archive, raw, warm, warmTmp} {
		_, err := os.Lstat(path)
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	checkFiles(t, untouched)
	after, err := os.Stat(warmLock)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after))
}
