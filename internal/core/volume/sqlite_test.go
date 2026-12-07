package volume_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
)

func TestVolumeL1_ListAll_Empty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testutil.NewInMemoryDB(t)
	repo := volume.NewRepository(db)

	// List all from an empty table — should return empty slice, not nil.
	items, err := repo.ListAll(ctx)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestVolumeSizeUpdateCannotRestoreDeletedRow(t *testing.T) {
	ctx := t.Context()
	repo := volume.NewRepository(testutil.NewInMemoryDB(t))
	owner := "vm"
	vol := &model.VolumeItem{ID: "volume", Name: "data", SizeBytes: 512, VMID: &owner,
		Status: model.VolumeStatusAttached}
	require.NoError(t, repo.Create(ctx, vol))
	require.NoError(t, repo.UpdateSize(ctx, vol.ID, 4096))
	require.NoError(t, repo.UpdateSize(ctx, vol.ID, 2048))
	stored, err := repo.Get(ctx, vol.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, &owner, stored.VMID)
	assert.Equal(t, int64(4096), stored.SizeBytes)

	require.NoError(t, repo.Delete(ctx, vol.ID))
	require.Error(t, repo.UpdateSize(ctx, vol.ID, 8192))
	stored, err = repo.Get(ctx, vol.ID)
	require.NoError(t, err)
	assert.Nil(t, stored)
}

func TestConfiguredVolumeGrowthRetriesFailedSizePublication(t *testing.T) {
	// Rationale: Root capacity can advance before SQLite accepts its projection.
	ctx := t.Context()
	db := testutil.NewInMemoryDB(t)
	repo := volume.NewRepository(db)
	vol := &model.VolumeItem{ID: "volume", Name: "data", SizeBytes: 512, Status: model.VolumeStatusAvailable}
	require.NoError(t, repo.Create(ctx, vol))
	_, err := db.ExecContext(ctx, `CREATE TRIGGER reject_growth BEFORE UPDATE OF size_bytes ON volumes
		BEGIN SELECT RAISE(ABORT, 'reject capacity update'); END`)
	require.NoError(t, err)

	const target int64 = 4096
	rootSize := vol.SizeBytes
	grow := func(context.Context, []*model.VMItem) (int64, error) {
		rootSize = target
		return rootSize, nil
	}
	require.Error(t, repo.GrowConfiguredVolume(ctx, vol.ID, grow))
	stored, err := repo.Get(ctx, vol.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, vol.SizeBytes, stored.SizeBytes)
	assert.Equal(t, target, rootSize)

	_, err = db.ExecContext(ctx, `DROP TRIGGER reject_growth`)
	require.NoError(t, err)
	require.NoError(t, repo.GrowConfiguredVolume(ctx, vol.ID, func(context.Context, []*model.VMItem) (int64, error) {
		require.Equal(t, target, rootSize, "root still reports the exact previously confirmed capacity")
		return rootSize, nil
	}))
	stored, err = repo.Get(ctx, vol.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, target, stored.SizeBytes)
}
