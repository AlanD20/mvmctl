package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
)

func TestLaunchClaimsReleaseWriterAndProtectDrivesThroughReadiness(t *testing.T) {
	for _, initial := range []bool{true, false} {
		name := "relaunch"
		if initial {
			name = "create"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			op, item, vol, _, database := volumeAttachFixture(t, model.VMStatusStopped)
			peer := volumeRemovalPeer(t, database)
			target := *item
			target.ID, target.Name = "target", "target"
			target.VolumeIDs = []string{vol.ID}
			if !initial {
				require.NoError(t, op.Repos.VM.Create(ctx, &target))
			}
			check := func(ctx context.Context) error {
				require.NoError(t, peer.Repos.VM.UpdateStatus(ctx, item.ID, model.VMStatusCrashed))
				err := peer.Repos.Volume.GrowConfiguredVolume(ctx, vol.ID,
					func(context.Context, []*model.VMItem) (int64, error) {
						t.Error("claimed drive reached growth")
						return 8192, nil
					})
				require.ErrorContains(t, err, "launch is in progress")
				return nil
			}
			target.Status, target.PID = model.VMStatusRunning, 123
			if initial {
				require.NoError(t, op.Repos.VM.CreateLaunchedWithVolumes(ctx, target.ID, target.VolumeIDs,
					func(ctx context.Context, _ []*model.VolumeItem) (*model.VMItem, error) {
						return &target, check(ctx)
					}, func(context.Context) error { return nil }))
			} else {
				require.NoError(t, op.Repos.Volume.RelaunchConfiguredVM(ctx, target.ID,
					func(ctx context.Context, _ model.VMStatus, _ []*model.VolumeItem) (*model.VMItem, error) {
						return &target, check(ctx)
					}, func(context.Context) error { return nil }))
			}
			stored, err := op.Repos.VM.Get(ctx, target.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, 123, stored.PID)
			release, err := peer.Repos.Volume.ClaimLiveMutation(ctx, target.ID, vol.ID)
			require.NoError(t, err)
			release()
		})
	}
}

func TestLaunchRefusesExclusiveDriveInAnotherVMList(t *testing.T) {
	ctx := t.Context()
	op, item, vol, _, _ := volumeAttachFixture(t, model.VMStatusStopped)
	item.VolumeIDs = []string{vol.ID}
	require.NoError(t, op.Repos.VM.Upsert(ctx, item))
	err := op.Repos.VM.CreateLaunchedWithVolumes(ctx, "another", item.VolumeIDs,
		func(context.Context, []*model.VolumeItem) (*model.VMItem, error) {
			t.Fatal("configured drive reached launch")
			return nil, nil
		}, func(context.Context) error { return nil })
	require.ErrorContains(t, err, "belongs to a different VM")
}

func TestLaunchRejectsChangedDriveAtPublication(t *testing.T) {
	ctx := t.Context()
	op, item, vol, _, database := volumeAttachFixture(t, model.VMStatusStopped)
	peer := volumeRemovalPeer(t, database)
	item.VolumeIDs = []string{vol.ID}
	require.NoError(t, op.Repos.VM.Upsert(ctx, item))
	err := op.Repos.Volume.RelaunchConfiguredVM(ctx, item.ID,
		func(context.Context, model.VMStatus, []*model.VolumeItem) (*model.VMItem, error) {
			item.PID = 123
			return item, peer.Repos.Volume.UpdateSize(ctx, vol.ID, 8192)
		}, func(context.Context) error { return nil })
	require.ErrorContains(t, err, "drive changed")
	stored, err := op.Repos.VM.Get(ctx, item.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Zero(t, stored.PID)
}

func TestSharedReadOnlyLaunchAllowsAnotherReaderButExcludesResize(t *testing.T) {
	ctx := t.Context()
	op, item, vol, _, database := volumeAttachFixture(t, model.VMStatusStopped)
	peer := volumeRemovalPeer(t, database)
	vol.IsReadOnly, vol.IsShareable = true, true
	require.NoError(t, op.Repos.Volume.Upsert(ctx, vol))
	first, second := *item, *item
	first.ID, first.Name = "first", "first"
	second.ID, second.Name = "second", "second"
	verify := func(context.Context) error { return nil }
	ids := []string{vol.ID}
	err := op.Repos.VM.CreateLaunchedWithVolumes(ctx, first.ID, ids,
		func(ctx context.Context, _ []*model.VolumeItem) (*model.VMItem, error) {
			err := peer.Repos.Volume.GrowConfiguredVolume(ctx, vol.ID,
				func(context.Context, []*model.VMItem) (int64, error) {
					t.Fatal("resize admitted during a shared launch")
					return 0, nil
				})
			require.ErrorContains(t, err, "launch is in progress")
			err = op.Repos.VM.CreateLaunchedWithVolumes(ctx, second.ID, ids,
				func(context.Context, []*model.VolumeItem) (*model.VMItem, error) { return &second, nil }, verify)
			return &first, err
		}, verify)
	require.NoError(t, err)
}
