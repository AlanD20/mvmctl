package vm_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
)

func TestSnapshotRestoreProjectionCommitsOrRollsBackVMAndClonesTogether(t *testing.T) {
	ctx := t.Context()
	vmRepo, volumeRepo, staged, restored, clones := snapshotRestoreProjectionFixture(t)
	otherOwner := "other-vm"
	conflict := clones[1]
	conflict.VMID = &otherOwner
	require.NoError(t, volumeRepo.Create(ctx, &conflict))

	err := vmRepo.RecordSnapshotRestore(ctx, restored, clones, acceptLaunchProjection)
	require.ErrorContains(t, err, "insert restored volume clone")
	got, err := vmRepo.Get(ctx, staged.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Zero(t, got.PID)
	assert.Nil(t, got.ProcessStartTime)
	assert.Empty(t, got.VolumeIDs)
	assert.Equal(t, model.VMStatusStarting, got.Status)
	first, err := volumeRepo.Get(ctx, clones[0].ID)
	require.NoError(t, err)
	assert.Nil(t, first)
	preserved, err := volumeRepo.Get(ctx, conflict.ID)
	require.NoError(t, err)
	require.NotNil(t, preserved)
	assert.Equal(t, &otherOwner, preserved.VMID)

	// Runtime observation may project Running before root's precise paused state is received.
	require.NoError(t, vmRepo.UpdateStatus(ctx, staged.ID, model.VMStatusRunning))
	require.NoError(t, volumeRepo.Delete(ctx, conflict.ID))
	// Retry from a freshly loaded staging row, as the public recovery command does.
	reopened, err := vmRepo.Get(ctx, staged.ID)
	require.NoError(t, err)
	require.NotNil(t, reopened)
	reopened.PID, reopened.ProcessStartTime, reopened.Status = restored.PID, restored.ProcessStartTime, restored.Status
	reopened.VolumeIDs, reopened.VCPUCount = restored.VolumeIDs, restored.VCPUCount
	require.NoError(t, vmRepo.RecordSnapshotRestore(ctx, reopened, clones, acceptLaunchProjection))
	got, err = vmRepo.Get(ctx, staged.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, restored.PID, got.PID)
	assert.Equal(t, restored.ProcessStartTime, got.ProcessStartTime)
	assert.Equal(t, model.VMStatusPaused, got.Status)
	assert.Equal(t, restored.VolumeIDs, got.VolumeIDs)
	assert.Equal(t, restored.VCPUCount, got.VCPUCount)
	for _, clone := range clones {
		stored, err := volumeRepo.Get(ctx, clone.ID)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, &staged.ID, stored.VMID)
		assert.Equal(t, clone.SizeBytes, stored.SizeBytes)
		assert.Equal(t, clone.IsReadOnly, stored.IsReadOnly)
		assert.False(t, stored.IsShareable)
	}
}

func TestSnapshotRestoreProjectionCannotRepublishRetiredVMOrItsClones(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "stopped"
		if deleted {
			name = "deleted"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			vmRepo, volumeRepo, staged, restored, clones := snapshotRestoreProjectionFixture(t)
			if deleted {
				require.NoError(t, vmRepo.Delete(ctx, staged.ID))
			} else {
				require.NoError(t, vmRepo.UpdateStatus(ctx, staged.ID, model.VMStatusStopped))
			}

			require.Error(t, vmRepo.RecordSnapshotRestore(ctx, restored, clones, acceptLaunchProjection))
			for _, clone := range clones {
				got, err := volumeRepo.Get(ctx, clone.ID)
				require.NoError(t, err)
				assert.Nil(t, got, "clone %s", clone.ID)
			}
			current, err := vmRepo.Get(ctx, staged.ID)
			require.NoError(t, err)
			if deleted {
				assert.Nil(t, current)
			} else {
				require.NotNil(t, current)
				assert.Equal(t, model.VMStatusStopped, current.Status)
				assert.Empty(t, current.VolumeIDs)
				assert.Zero(t, current.PID)
			}
		})
	}
}

func TestSnapshotRestoreProjectionRollsBackWhenReceiptIsStale(t *testing.T) {
	ctx := t.Context()
	vmRepo, volumeRepo, staged, restored, clones := snapshotRestoreProjectionFixture(t)
	staleReceipt := errors.New("the restore receipt has been replaced at root")
	err := vmRepo.RecordSnapshotRestore(ctx, restored, clones, func(context.Context) error { return staleReceipt })
	require.ErrorIs(t, err, staleReceipt)
	current, err := vmRepo.Get(ctx, staged.ID)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, model.VMStatusStarting, current.Status)
	assert.Zero(t, current.PID)
	for _, clone := range clones {
		stored, err := volumeRepo.Get(ctx, clone.ID)
		require.NoError(t, err)
		assert.Nil(t, stored)
	}
}

func snapshotRestoreProjectionFixture(t *testing.T) (
	vm.Repository, volume.Repository, *model.VMItem, *model.VMItem, []model.VolumeItem,
) {
	t.Helper()
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	vmRepo, volumeRepo := vm.NewRepository(database), volume.NewRepository(database)
	staged := &model.VMItem{
		ID: "restore-vm", Name: "restored", Status: model.VMStatusStarting,
		NetworkPlacement: model.VMNetworkPlacementNetworkless,
		ImageID:          "image", KernelID: "kernel", BinaryID: "binary",
		CreatedAt: "2026-12-06T15:00:00+01:00", UpdatedAt: "2026-12-06T15:00:00+01:00",
	}
	require.NoError(t, vmRepo.Create(ctx, staged))

	started := int64(2345)
	restored := *staged
	restored.PID = 1234
	restored.ProcessStartTime = &started
	restored.Status = model.VMStatusPaused
	restored.VCPUCount = 2
	restored.VolumeIDs = db.StringSlice{"first-clone", "second-clone"}
	clones := []model.VolumeItem{
		{ID: "first-clone", Name: "first", SizeBytes: 512, Format: model.VolumeFormatRaw,
			Status: model.VolumeStatusAttached, VMID: &staged.ID, IsReadOnly: true},
		{ID: "second-clone", Name: "second", SizeBytes: 8192, Format: model.VolumeFormatRaw,
			Status: model.VolumeStatusAttached, VMID: &staged.ID},
	}
	return vmRepo, volumeRepo, staged, &restored, clones
}
