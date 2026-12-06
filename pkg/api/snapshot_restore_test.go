package api

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/validators"
	"mvmctl/internal/testutil"
)

func TestSnapshotRestoreCloneNamesSurviveVMNameReuse(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	require.NoError(t, err)
	vmRepo, volumeRepo := vm.NewRepository(database), volume.NewRepository(database)
	snapshotID, guestDriveID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	var clonedIDs []string
	for _, vmID := range []string{strings.Repeat("c", 32), strings.Repeat("d", 32)} {
		item := &model.VMItem{
			ID: vmID, Name: "restored", Status: model.VMStatusStarting,
			NetworkPlacement: model.VMNetworkPlacementNetworkless, ImageID: "image", KernelID: "kernel",
			BinaryID: "binary", CreatedAt: "2026-12-06T15:00:00+01:00", UpdatedAt: "2026-12-06T15:00:00+01:00",
		}
		require.NoError(t, vmRepo.Create(ctx, item))
		id := crypto.VolumeID(vmID+"-"+guestDriveID, snapshotID)
		name, err := snapshotRestoreCloneName(id)
		require.NoError(t, err)
		require.NoError(t, validators.VolumeName(name))
		started := int64(2345)
		item.PID, item.ProcessStartTime, item.Status = 1234, &started, model.VMStatusRunning
		item.VolumeIDs = db.StringSlice{id}
		clone := model.VolumeItem{
			ID: id, Name: name, Format: model.VolumeFormatRaw, SizeBytes: 4096, CacheType: model.CacheTypeWriteback,
			Status: model.VolumeStatusAttached, VMID: &vmID, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
		}
		require.NoError(
			t,
			vmRepo.RecordSnapshotRestore(
				ctx,
				item,
				[]model.VolumeItem{clone},
				func(context.Context) error { return nil },
			),
		)
		clonedIDs = append(clonedIDs, id)
		if len(clonedIDs) == 1 {
			require.NoError(t, vmRepo.Delete(ctx, vmID))
		}
	}
	detached, err := volumeRepo.Get(ctx, clonedIDs[0])
	require.NoError(t, err)
	require.NotNil(t, detached)
	attached, err := volumeRepo.Get(ctx, clonedIDs[1])
	require.NoError(t, err)
	require.NotNil(t, attached)
	assert.Nil(t, detached.VMID)
	assert.Equal(t, model.VolumeStatusAvailable, detached.Status)
	assert.NotNil(t, attached.VMID)
	assert.Equal(t, model.VolumeStatusAttached, attached.Status)
	assert.NotEqual(t, detached.Name, attached.Name)
}
