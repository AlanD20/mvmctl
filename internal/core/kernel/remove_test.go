package kernel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
)

func TestRemoveKeepsSQLiteRowForRetryAfterCallerFileFailure(t *testing.T) {
	for _, fault := range []struct {
		name string
		err  error
	}{
		{name: "unexpected directory type", err: unix.ENOTDIR},
		{name: "unlink denied", err: unix.EACCES},
	} {
		t.Run(fault.name, func(t *testing.T) {
			if fault.err == unix.EACCES && os.Geteuid() == 0 {
				t.Skip("root bypasses directory write permissions")
			}
			root := t.TempDir()
			database := db.New(filepath.Join(root, "test.db"))
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			_, err := database.RunMigrationsCtx(t.Context())
			require.NoError(t, err)
			repo := NewRepository(database.DB())

			kernelsDir := filepath.Join(root, "kernels")
			service := NewService(repo, kernelsDir)
			storage := &managedOutputKernelStorage{}
			service.protectedKernels = storage
			id := strings.Repeat("a", 64)
			item := &model.KernelItem{ID: id, Path: filepath.Join(kernelsDir, id), IsPresent: true}
			require.NoError(t, repo.Upsert(t.Context(), item))
			if fault.err == unix.ENOTDIR {
				require.NoError(t, os.WriteFile(kernelsDir, []byte("obstructed directory"), 0600))
			} else {
				require.NoError(t, os.Mkdir(kernelsDir, 0700))
				require.NoError(t, os.WriteFile(item.Path, []byte("managed kernel"), 0600))
				require.NoError(t, os.Chmod(kernelsDir, 0500))
				t.Cleanup(func() { require.NoError(t, os.Chmod(kernelsDir, 0700)) })
			}

			_, acknowledged, err := service.RemoveWithResult(t.Context(), item, false)
			require.ErrorIs(t, err, fault.err)
			assert.True(t, acknowledged, "protected retirement was acknowledged before caller cleanup failed")
			retained, err := repo.Get(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, retained)
			assert.Equal(t, item.Path, retained.Path)
			assert.True(t, retained.IsPresent)

			if fault.err == unix.ENOTDIR {
				require.NoError(t, os.Remove(kernelsDir))
				require.NoError(t, os.Mkdir(kernelsDir, 0700))
				require.NoError(t, os.WriteFile(item.Path, []byte("managed kernel"), 0600))
			} else {
				require.NoError(t, os.Chmod(kernelsDir, 0700))
			}
			_, err = service.Remove(t.Context(), retained, false)
			require.NoError(t, err)
			assert.NoFileExists(t, item.Path)
			retained, err = repo.Get(t.Context(), id)
			require.NoError(t, err)
			assert.Nil(t, retained)
			request := jailer.ProtectedKernelRemoveRequest{CacheRoot: root, KernelID: id}
			assert.Equal(t, []jailer.ProtectedKernelRemoveRequest{request, request}, storage.removeRequests)
		})
	}
}

func TestRemovePreservesUnmanagedKernelPaths(t *testing.T) {
	for _, path := range []string{"external", "nested", "different ID", "symlink leaf", "symlink directory"} {
		t.Run(path, func(t *testing.T) {
			root := t.TempDir()
			kernelsDir := filepath.Join(root, "kernels")
			outside := filepath.Join(root, "outside")
			require.NoError(t, os.Mkdir(outside, 0700))
			id := strings.Repeat("a", 64)
			item := &model.KernelItem{ID: id, Path: filepath.Join(kernelsDir, id)}
			target := item.Path
			switch path {
			case "external":
				target = filepath.Join(outside, id)
				item.Path = target
			case "nested":
				target = filepath.Join(kernelsDir, "unmanaged", id)
				item.Path = target
			case "different ID":
				target = filepath.Join(kernelsDir, strings.Repeat("b", 64))
				item.Path = target
			case "symlink leaf":
				target = filepath.Join(outside, id)
				require.NoError(t, os.Mkdir(kernelsDir, 0700))
				require.NoError(t, os.Symlink(target, item.Path))
			case "symlink directory":
				target = filepath.Join(outside, id)
				require.NoError(t, os.Symlink(outside, kernelsDir))
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(target), 0700))
			require.NoError(t, os.WriteFile(target, []byte("unmanaged kernel"), 0600))
			repo := &managedOutputRepository{}
			service := NewService(repo, kernelsDir)
			service.protectedKernels = &managedOutputKernelStorage{}

			_, err := service.Remove(t.Context(), item, false)
			if path == "symlink leaf" || path == "symlink directory" {
				require.Error(t, err)
				assert.Empty(t, repo.deleted)
			} else {
				require.NoError(t, err)
				assert.Equal(t, id, repo.deleted)
			}
			content, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, "unmanaged kernel", string(content))
		})
	}
}
