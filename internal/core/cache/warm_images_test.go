package cache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/pkg/errs"
)

func TestPruneWarmImagesPreservesUnrelatedFilesAndExistingLock(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MVM_WARM_POOL", "disk")
	t.Setenv("MVM_TEMP_DIR", filepath.Join(root, "unused-temp"))
	ready := filepath.Join(root, "images", "ready")
	require.NoError(t, os.MkdirAll(ready, 0700))
	base := filepath.Join(ready, strings.Repeat("a", 64)+".ext4")
	managed := []string{base, base + ".tmp"}
	untouched := []string{
		base + ".lock",
		base + ".tmp.backup",
		filepath.Join(ready, "preview-sentinel"),
		filepath.Join(ready, strings.Repeat("B", 64)+".ext4"),
		filepath.Join(ready, strings.Repeat("c", 64)+".ext4.lock"),
		filepath.Join(ready, strings.Repeat("d", 64)+".lock"),
	}
	for _, path := range append(managed, untouched...) {
		require.NoError(t, os.WriteFile(path, []byte("fixture"), 0600))
	}
	unrelatedDir := filepath.Join(ready, "unrelated-directory")
	require.NoError(t, os.Mkdir(unrelatedDir, 0700))
	lock, err := os.Stat(base + ".lock")
	require.NoError(t, err)
	service := NewService(root, "")

	preview, err := service.PruneWarmImages(t.Context(), true)
	require.NoError(t, err)
	assert.True(t, preview)
	for _, path := range managed {
		assert.FileExists(t, path)
	}

	pruned, err := service.PruneWarmImages(t.Context(), false)
	require.NoError(t, err)
	assert.True(t, pruned)
	for _, path := range managed {
		assert.NoFileExists(t, path)
	}
	for _, path := range untouched {
		bytes, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "fixture", string(bytes))
	}
	assert.DirExists(t, unrelatedDir)
	after, err := os.Stat(base + ".lock")
	require.NoError(t, err)
	assert.True(t, os.SameFile(lock, after))

	pruned, err = service.PruneWarmImages(t.Context(), false)
	require.NoError(t, err)
	assert.False(t, pruned)
}

func TestPruneWarmImagesPreviewDoesNotCreateConfiguredPool(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MVM_WARM_POOL", "")
	override := filepath.Join(root, "missing-temp")
	t.Setenv("MVM_TEMP_DIR", override)

	pruned, err := NewService(root, "").PruneWarmImages(t.Context(), true)
	require.NoError(t, err)
	assert.False(t, pruned)
	_, err = os.Lstat(override)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestPruneWarmImagesRefusesUnsafeOrBusyEntries(t *testing.T) {
	for _, name := range []string{"symlink ancestor", "symlink artifact", "missing lock", "held lock"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("MVM_WARM_POOL", "")
			t.Setenv("MVM_TEMP_DIR", filepath.Join(root, "pool"))
			ready := filepath.Join(root, "pool", "ready")
			if name == "symlink ancestor" {
				outside := t.TempDir()
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "pool")))
			}
			require.NoError(t, os.MkdirAll(ready, 0700))
			base := filepath.Join(ready, strings.Repeat("a", 64)+".ext4")
			target := filepath.Join(root, "unrelated")
			require.NoError(t, os.WriteFile(target, []byte("keep"), 0600))
			if name == "symlink artifact" {
				require.NoError(t, os.Symlink(target, base))
			} else {
				require.NoError(t, os.WriteFile(base, []byte("keep"), 0600))
			}
			switch name {
			case "held lock":
				release, err := infra.AcquireExclusiveFileLock(base + ".lock")
				require.NoError(t, err)
				t.Cleanup(release)
			case "symlink artifact", "symlink ancestor":
				require.NoError(t, os.WriteFile(base+".lock", nil, 0600))
			}

			pruned, err := NewService(root, "").PruneWarmImages(t.Context(), false)
			require.Error(t, err)
			var domain *errs.DomainError
			require.ErrorAs(t, err, &domain)
			assert.Equal(t, errs.CodeCacheCleanFailed, domain.Code)
			assert.False(t, pruned)
			actual, err := os.ReadFile(base)
			require.NoError(t, err)
			assert.Equal(t, "keep", string(actual))
			if name == "missing lock" {
				assert.NoFileExists(t, base+".lock")
			}
			if name == "held lock" {
				assert.ErrorIs(t, domain, unix.EWOULDBLOCK)
			}
		})
	}
}
