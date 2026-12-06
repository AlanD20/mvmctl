package kernel

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
)

func TestKernelPublicationWaitsUntilRemovalFinishesCallerCleanup(t *testing.T) {
	for _, operation := range []string{"pull", "import"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			database := db.New(filepath.Join(root, "test.db"))
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			_, err := database.RunMigrationsCtx(t.Context())
			require.NoError(t, err)
			repo := NewRepository(database.DB())
			source := filepath.Join(root, "source")
			content := []byte("identical immutable kernel bytes")
			require.NoError(t, os.WriteFile(source, content, 0600))
			id, err := crypto.KernelID(source, "6.1", "x86_64")
			require.NoError(t, err)
			kernelsDir := filepath.Join(root, "kernels")
			require.NoError(t, os.Mkdir(kernelsDir, 0700))
			old := &model.KernelItem{
				ID: id, Name: "existing", Path: filepath.Join(kernelsDir, id), IsPresent: true,
			}
			require.NoError(t, os.WriteFile(old.Path, content, 0600))
			require.NoError(t, repo.Upsert(t.Context(), old))

			blocked := &blockedKernelDeletion{
				Repository: repo, deleting: make(chan struct{}), proceed: make(chan struct{}),
			}
			remover, publisher := NewService(blocked, kernelsDir), NewService(repo, kernelsDir)
			storage := &managedOutputKernelStorage{}
			remover.protectedKernels, publisher.protectedKernels = storage, storage
			done := make(chan error, 1)
			go func() {
				_, err := remover.Remove(t.Context(), old, false)
				done <- err
			}()
			defer close(blocked.proceed)
			select {
			case <-blocked.deleting:
			case err := <-done:
				t.Fatalf("removal exited before caller cleanup: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("removal did not reach SQLite deletion")
			}

			publish := func(ctx context.Context) (*model.KernelItem, error) {
				if operation == "import" {
					return publisher.ImportKernel(ctx, "replacement", source, "6.1", "x86_64", false)
				}
				staging, err := publisher.createKernelStagingPath(ctx)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(staging, content, 0600))
				return publisher.PublishPulledKernel(ctx, staging, &model.KernelItem{
					Name: "replacement 6.1", Version: "6.1", Arch: "x86_64", IsPresent: true,
				}, false)
			}
			waiting, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			_, err = publish(waiting)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.NoFileExists(t, old.Path, "publication recreated the caller file during retirement")
			require.Len(t, storage.removeRequests, 1, "protected retirement must have completed")
			retained, err := repo.Get(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, retained)
			assert.Equal(t, old.Name, retained.Name)

			blocked.proceed <- struct{}{}
			require.NoError(t, <-done)
			published, err := publish(t.Context())
			require.NoError(t, err)
			assert.Equal(t, id, published.ID)
			assert.Equal(t, "replacement 6.1", published.Name)
			retained, err = repo.Get(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, retained)
			assert.Equal(t, published.Name, retained.Name)
			got, err := os.ReadFile(published.Path)
			require.NoError(t, err)
			assert.Equal(t, content, got)
		})
	}
}

type blockedKernelDeletion struct {
	Repository
	deleting chan struct{}
	proceed  chan struct{}
}

func (repo *blockedKernelDeletion) Delete(ctx context.Context, id string) error {
	close(repo.deleting)
	<-repo.proceed
	return repo.Repository.Delete(ctx, id)
}

func TestImportKernelReportsPublishedIdentityWhenDefaultWriteFails(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	database := db.New(filepath.Join(root, "test.db"))
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	_, err := database.RunMigrationsCtx(ctx)
	require.NoError(t, err)
	sqlite := database.DB()
	repo := NewRepository(sqlite)
	previous := &model.KernelItem{ID: "previous", IsPresent: true}
	require.NoError(t, repo.Upsert(ctx, previous))
	require.NoError(t, repo.SetDefault(ctx, previous.ID))

	source := filepath.Join(root, "source")
	require.NoError(t, os.WriteFile(source, []byte("installed kernel bytes"), 0600))
	const version, arch = "6.1", "x86_64"
	targetID, err := crypto.KernelID(source, version, arch)
	require.NoError(t, err)
	_, err = sqlite.ExecContext(ctx, `CREATE TRIGGER reject_kernel_default BEFORE UPDATE OF is_default ON kernels
		WHEN NEW.is_default = 1 BEGIN SELECT RAISE(ABORT, 'default write rejected'); END`)
	require.NoError(t, err)

	service := NewService(repo, filepath.Join(root, "kernels"))
	service.protectedKernels = &managedOutputKernelStorage{}
	target, err := service.ImportKernel(ctx, "local", source, version, arch, true)
	require.Error(t, err)
	require.NotNil(t, target)
	assert.Equal(t, targetID, target.ID)
	assert.False(t, target.IsDefault)
	assert.FileExists(t, target.Path)
	stored, err := repo.Get(ctx, targetID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.False(t, stored.IsDefault)
	current, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, previous.ID, current.ID)

	_, err = sqlite.ExecContext(ctx, `DROP TRIGGER reject_kernel_default`)
	require.NoError(t, err)
	selected, err := service.ImportKernel(ctx, "local", source, version, arch, true)
	require.NoError(t, err)
	require.NotNil(t, selected)
	assert.Equal(t, targetID, selected.ID)
	assert.True(t, selected.IsDefault)

	reimported, err := service.ImportKernel(ctx, "local", source, version, arch, false)
	require.NoError(t, err)
	require.NotNil(t, reimported)
	assert.Equal(t, targetID, reimported.ID)
	assert.True(t, reimported.IsDefault)
	current, err = repo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, targetID, current.ID)
}
