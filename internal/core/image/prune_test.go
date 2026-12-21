package image_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/image"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
)

func TestPruneClaimExcludesNewUsersAndSurvivesInterruptedRetirement(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	images := image.NewRepository(database)
	selected := &model.ImageItem{ID: "selected", IsPresent: true, IsDefault: true}
	require.NoError(t, images.Upsert(ctx, selected))
	require.NoError(t, images.Upsert(ctx, &model.ImageItem{ID: "other", IsPresent: true}))

	interrupted := errors.New("retirement interrupted")
	addReference := func(ctx context.Context) error {
		_, err := database.ExecContext(ctx, `INSERT INTO snapshots(
            id, name, source_vm_id, source_vm_name, snapshot_dir, memory_file, state_file, rootfs_file,
            kernel_id, network_id, binary_id, vcpu_count, mem_size_mib, disk_size_mib, image_id
        ) VALUES ('late', '', '', '', '', '', '', '', '', '', '', 1, 128, 512, ?)`, selected.ID)
		return err
	}
	hard, retired, err := images.RetireForPrune(ctx, selected, true,
		func(ctx context.Context, current *model.ImageItem) error {
			// The one-connection pool must be available even inside file retirement.
			write, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			require.NoError(t, images.SetDefault(write, "other"))
			require.Error(t, images.SetDefault(write, current.ID))
			require.Error(t, addReference(write))
			require.Error(t, images.Upsert(write, &model.ImageItem{ID: current.ID, Path: "replacement"}))
			_, _, err := images.RetireForPrune(write, current, true, func(context.Context, *model.ImageItem) error {
				t.Fatal("second prune resumed a live claim")
				return nil
			})
			require.Error(t, err)
			return interrupted
		})
	require.ErrorIs(t, err, interrupted)
	require.False(t, hard)
	require.False(t, retired)
	require.Error(t, addReference(ctx))
	other, err := images.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, other)
	require.Equal(t, "other", other.ID)

	hard, retired, err = images.RetireForPrune(ctx, selected, false,
		func(context.Context, *model.ImageItem) error { return nil })
	require.NoError(t, err)
	require.True(t, hard)
	require.True(t, retired)
	stored, err := images.Get(ctx, selected.ID)
	require.NoError(t, err)
	require.Nil(t, stored)
	require.NoError(t, images.Upsert(ctx, &model.ImageItem{ID: selected.ID}))
	require.NoError(t, addReference(ctx))
}
