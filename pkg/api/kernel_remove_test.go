package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/kernel"
	"mvmctl/internal/core/snapshot"
	"mvmctl/internal/core/vm"
	"mvmctl/internal/lib/logging"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

type kernelRemovalVMRepo struct {
	vm.Repository
	byKernel map[string][]*model.VMItem
	err      error
}

func (repo kernelRemovalVMRepo) FindByKernelID(ctx context.Context, id string) ([]*model.VMItem, error) {
	return repo.byKernel[id], repo.err
}

type kernelRemovalSnapshotRepo struct {
	snapshot.Repository
	byKernel map[string][]*model.SnapshotItem
	err      error
}

func (repo kernelRemovalSnapshotRepo) FindByKernelID(ctx context.Context, id string) ([]*model.SnapshotItem, error) {
	return repo.byKernel[id], repo.err
}

func TestKernelRemovalReferenceLookupFailurePreventsRemoval(t *testing.T) {
	for _, failedLookup := range []string{"VM", "snapshot"} {
		t.Run(failedLookup, func(t *testing.T) {
			sqlite := testutil.NewInMemoryDB(t)
			repo := kernel.NewRepository(sqlite)
			id := strings.Repeat("a", 64)
			require.NoError(t, repo.Upsert(t.Context(), &model.KernelItem{ID: id, IsPresent: true}))
			lookupErr := errors.New("reference query failed")
			vms := kernelRemovalVMRepo{}
			snapshots := kernelRemovalSnapshotRepo{}
			if failedLookup == "VM" {
				vms.err = lookupErr
			} else {
				snapshots.err = lookupErr
			}
			op := &Operation{Repos: Repos{Kernel: repo, VM: vms, Snapshot: snapshots}}

			result := op.KernelRemove(t.Context(), inputs.KernelInput{Identifiers: []string{id}, Force: true})
			require.Len(t, result.Errors(), 1)
			assert.Equal(t, string(errs.CodeDatabaseError), result.Errors()[0].Code)
			assert.ErrorIs(t, result.Errors()[0].Exception, lookupErr)

			for _, dryRun := range []bool{false, true} {
				removed, err := op.KernelPrune(t.Context(), dryRun, true)
				assert.Empty(t, removed)
				assert.ErrorIs(t, err, lookupErr)
			}
			retained, err := repo.Get(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, retained)
			assert.True(t, retained.IsPresent)
		})
	}
}

func TestKernelRemovalUsesVMAndSnapshotReferences(t *testing.T) {
	for _, reference := range []string{"VM", "snapshot"} {
		t.Run(reference, func(t *testing.T) {
			repo := kernel.NewRepository(testutil.NewInMemoryDB(t))
			id := strings.Repeat("a", 64)
			require.NoError(t, repo.Upsert(t.Context(), &model.KernelItem{ID: id, IsPresent: true}))
			vms := kernelRemovalVMRepo{}
			snapshots := kernelRemovalSnapshotRepo{}
			if reference == "VM" {
				vms.byKernel = map[string][]*model.VMItem{id: {{ID: "referring-vm"}}}
			} else {
				snapshots.byKernel = map[string][]*model.SnapshotItem{id: {{ID: "referring-snapshot"}}}
			}
			op := &Operation{
				Repos:    Repos{Kernel: repo, VM: vms, Snapshot: snapshots},
				Services: Services{Kernel: kernel.NewService(repo, t.TempDir())},
				AuditLog: &logging.AuditLog{},
			}

			result := op.KernelRemove(t.Context(), inputs.KernelInput{Identifiers: []string{id}})
			require.Len(t, result.Errors(), 1)
			assert.Equal(t, "kernel.in_use", result.Errors()[0].Code)

			for _, dryRun := range []bool{false, true} {
				removed, err := op.KernelPrune(t.Context(), dryRun, false)
				require.NoError(t, err)
				assert.Empty(t, removed)
			}
			retained, err := repo.Get(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, retained)
			assert.True(t, retained.IsPresent)

			removed, err := op.KernelPrune(t.Context(), false, true)
			require.NoError(t, err)
			assert.Equal(t, []string{id}, removed)
			items, err := repo.FindByPrefix(t.Context(), id, true)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.NotNil(t, items[0].DeletedAt)
			assert.False(t, items[0].IsPresent)
		})
	}
}

func TestKernelPruneReportsFailedRemovalAndCompletedIDs(t *testing.T) {
	sqlite := testutil.NewInMemoryDB(t)
	repo := kernel.NewRepository(sqlite)
	firstID, secondID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	require.NoError(t, repo.Upsert(t.Context(), &model.KernelItem{
		ID: firstID, Name: "first", IsPresent: true, CreatedAt: time.Unix(1, 0).UTC().Format(time.RFC3339),
	}))
	require.NoError(t, repo.Upsert(t.Context(), &model.KernelItem{
		ID: secondID, Name: "second", IsPresent: true, CreatedAt: time.Unix(2, 0).UTC().Format(time.RFC3339),
	}))
	_, err := sqlite.ExecContext(t.Context(), `
		CREATE TRIGGER kernel_soft_delete_failure BEFORE UPDATE OF deleted_at ON kernels
		WHEN NEW.name = 'second' BEGIN SELECT RAISE(FAIL, 'test projection failure'); END
	`)
	require.NoError(t, err)
	op := &Operation{
		Repos: Repos{
			Kernel: repo,
			VM:     kernelRemovalVMRepo{},
			Snapshot: kernelRemovalSnapshotRepo{byKernel: map[string][]*model.SnapshotItem{
				firstID: {{ID: "first-snapshot"}}, secondID: {{ID: "second-snapshot"}},
			}},
		},
		Services: Services{Kernel: kernel.NewService(repo, t.TempDir())},
		AuditLog: &logging.AuditLog{},
	}

	removed, err := op.KernelPrune(t.Context(), false, true)
	require.ErrorContains(t, err, "test projection failure")
	assert.Equal(t, []string{firstID}, removed)
	var batch *results.MutationBatchError
	require.ErrorAs(t, err, &batch)
	require.Len(t, batch.Outcomes, 2)
	assert.Equal(t, results.MutationOutcome{ID: firstID, Effect: results.MutationAcknowledged}, batch.Outcomes[0])
	failure := batch.Outcomes[1]
	assert.Equal(t, secondID, failure.ID)
	assert.Equal(t, results.MutationUnknown, failure.Effect)
	assert.ErrorContains(t, failure.Err, "test projection failure")
	retained, err := repo.Get(t.Context(), secondID)
	require.NoError(t, err)
	require.NotNil(t, retained)
	assert.True(t, retained.IsPresent)
}
