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
