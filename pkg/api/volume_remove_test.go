package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func TestVolumeRemoveChecksEverySharedReferenceBeforeEffects(t *testing.T) {
	op, _, vol := volumeRemovalFixture(t)
	batch := op.VolumeRemove(t.Context(), inputs.VolumeInput{Identifiers: []string{vol.Name, vol.ID}}, false)
	require.Len(t, batch.Items, 2)
	for _, result := range batch.Items {
		assert.True(t, result.IsError())
		assert.Contains(t, result.Message, "--force")
	}

	for _, status := range []model.VMStatus{model.VMStatusRunning, model.VMStatusPaused, model.VMStatusStarting} {
		t.Run(string(status), func(t *testing.T) {
			observe := func(_ context.Context, vms []*model.VMItem, persist bool) error {
				assert.False(t, persist)
				var ids []string
				for _, item := range vms {
					ids = append(ids, item.ID)
					item.Status = model.VMStatusStopped
					if item.ID == "vm-b" {
						item.Status = status
					}
				}
				assert.ElementsMatch(t, []string{"vm-a", "vm-b"}, ids)
				return nil
			}
			err := op.removeVolume(t.Context(), vol, true, observe, func(context.Context, string) error {
				t.Fatal("root removal attempted while a referencing VM was not stopped")
				return nil
			})
			require.ErrorContains(t, err, "referencing VM 'vm-b' must be stopped")
			assertVolumeRemovalProjection(t, op, vol, true,
				db.StringSlice{"before", vol.ID, "after", vol.ID}, db.StringSlice{vol.ID})
		})
	}
}

func TestVolumeRemoveRootAcknowledgmentAndAtomicProjection(t *testing.T) {
	ctx := t.Context()
	op, database, vol := volumeRemovalFixture(t)
	originalA, originalB := db.StringSlice{"before", vol.ID, "after", vol.ID}, db.StringSlice{vol.ID}
	rootFailure := errors.New("root denied backing removal")
	rootRequests := 0
	removeBacking := func(_ context.Context, id string) error {
		rootRequests++
		assert.Equal(t, vol.ID, id)
		assertVolumeRemovalProjection(t, op, vol, true, originalA, originalB)
		if rootRequests == 1 {
			return rootFailure
		}
		return nil
	}
	err := op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, removeBacking)
	require.ErrorIs(t, err, rootFailure)
	assertVolumeRemovalProjection(t, op, vol, true, originalA, originalB)

	// Fail one VM update after the volume delete has already executed in the transaction.
	_, err = database.ExecContext(ctx, `CREATE TRIGGER reject_volume_reference_update
		BEFORE UPDATE OF volume_ids ON vm_instances WHEN OLD.id = 'vm-b'
		BEGIN SELECT RAISE(FAIL, 'reference projection rejected'); END`)
	require.NoError(t, err)
	err = op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, removeBacking)
	require.ErrorContains(t, err, "volume backing was removed")
	domain := errs.AsDomainError(err)
	require.NotNil(t, domain)
	assert.Equal(t, errs.ClassRetryable, domain.Class)
	assert.Equal(t, true, domain.Details["backing_removed"])
	assertVolumeRemovalProjection(t, op, vol, true, originalA, originalB)
	stored, err := op.VolumeGet(ctx, inputs.VolumeInput{Identifiers: []string{vol.Name}})
	require.NoError(t, err)
	assert.Equal(t, vol.ID, stored.ID)

	_, err = database.ExecContext(ctx, `DROP TRIGGER reject_volume_reference_update`)
	require.NoError(t, err)
	require.NoError(t, op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, removeBacking))
	assert.Equal(t, 3, rootRequests)
	assertVolumeRemovalProjection(t, op, vol, false, db.StringSlice{"before", "after"}, db.StringSlice{})
}

func TestVolumeRemoveRefusesToProjectAnUnobservedNewReference(t *testing.T) {
	ctx := t.Context()
	op, database, vol := volumeRemovalFixture(t)
	err := op.removeVolume(ctx, vol, true, observeVolumeRemovalStopped, func(_ context.Context, id string) error {
		// Simulate a separate caller publishing a different configured binding before root replies.
		_, err := database.ExecContext(
			ctx,
			"UPDATE vm_instances SET volume_ids = ? WHERE id = 'vm-c'",
			db.StringSlice{id},
		)
		require.NoError(t, err)
		return nil
	})
	require.ErrorContains(t, errors.Unwrap(err), "configured VM references changed")
	assertVolumeRemovalProjection(t, op, vol, true,
		db.StringSlice{"before", vol.ID, "after", vol.ID}, db.StringSlice{vol.ID})
	added, err := op.Repos.VM.Get(ctx, "vm-c")
	require.NoError(t, err)
	require.NotNil(t, added)
	assert.Equal(t, db.StringSlice{vol.ID}, added.VolumeIDs)
}

func observeVolumeRemovalStopped(_ context.Context, items []*model.VMItem, _ bool) error {
	for _, item := range items {
		item.Status = model.VMStatusStopped
	}
	return nil
}

func volumeRemovalFixture(t *testing.T) (*Operation, *sqlx.DB, *model.VolumeItem) {
	t.Helper()
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	volumeRepo, vmRepo := volume.NewRepository(database), vm.NewRepository(database)
	vol := &model.VolumeItem{
		ID: strings.Repeat("a", 64), Name: "shared-volume", SizeBytes: 512, Format: model.VolumeFormatRaw,
		IsReadOnly: true, IsShareable: true, Status: model.VolumeStatusAvailable,
	}
	require.NoError(t, volumeRepo.Upsert(ctx, vol))
	for id, volumeIDs := range map[string]db.StringSlice{
		"vm-a": {"before", vol.ID, "after", vol.ID},
		"vm-b": {vol.ID},
		"vm-c": {strings.ToUpper(vol.ID), "prefix" + vol.ID},
	} {
		require.NoError(t, vmRepo.Upsert(ctx, &model.VMItem{
			ID: id, Name: id, Status: model.VMStatusRunning, NetworkPlacement: model.VMNetworkPlacementNetworkless,
			VolumeIDs: volumeIDs, ImageID: "image", KernelID: "kernel", BinaryID: "firecracker", CloudInitMode: "off",
			VCPUCount: 1, MemSizeMiB: 128, DiskSizeMiB: 64,
		}))
	}
	return &Operation{
			Repos:    Repos{Volume: volumeRepo, VM: vmRepo},
			Services: Services{Volume: volume.NewService(volumeRepo)},
		},
		database, vol
}

func assertVolumeRemovalProjection(
	t *testing.T, op *Operation, vol *model.VolumeItem, retained bool, volumeIDsA, volumeIDsB db.StringSlice,
) {
	t.Helper()
	current, err := op.Repos.Volume.Get(t.Context(), vol.ID)
	require.NoError(t, err)
	assert.Equal(t, retained, current != nil, "volume row retained")
	for id, volumeIDs := range map[string]db.StringSlice{"vm-a": volumeIDsA, "vm-b": volumeIDsB} {
		item, err := op.Repos.VM.Get(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, item)
		assert.Equal(t, volumeIDs, item.VolumeIDs, "volume IDs for %s", id)
		assert.Equal(t, model.VMStatusRunning, item.Status, "persisted runtime status for %s", id)
	}
}
