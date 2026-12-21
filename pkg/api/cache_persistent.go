package api

import (
	"context"

	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

// cachePersistentData is selected only by complete cache cleanup.
// Normal pruning retains snapshots and data volumes.
type cachePersistentData struct {
	snapshots []*model.SnapshotItem
	volumes   []*model.VolumeItem
}

type cacheSnapshotRetirements map[string]struct{}

func (retirements cacheSnapshotRetirements) includes(snapshot *model.SnapshotItem) bool {
	_, selected := retirements[snapshot.ID]
	return selected
}

func (op *Operation) cachePersistentInventory(ctx context.Context) (*cachePersistentData, error) {
	snapshots, err := op.Repos.Snapshot.ListAll(ctx)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeCacheCleanFailed, "read snapshots before cache cleanup", err)
	}
	volumes, err := op.Repos.Volume.ListAll(ctx)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeCacheCleanFailed, "read volumes before cache cleanup", err)
	}
	for _, snapshot := range snapshots {
		if err := inputs.ValidateManagedSnapshotID(snapshot.ID); err != nil {
			return nil, errs.WrapMsg(errs.CodeCacheCleanFailed, "invalid snapshot record", err)
		}
	}
	for _, item := range volumes {
		request := jailer.ProtectedVolumeRemoveRequest{CacheRoot: op.CacheDir, VolumeID: item.ID}
		if err := request.Validate(); err != nil {
			return nil, errs.WrapMsg(errs.CodeCacheCleanFailed, "invalid volume record", err)
		}
	}
	return &cachePersistentData{snapshots: snapshots, volumes: volumes}, nil
}

func (op *Operation) retireCachePersistentData(
	ctx context.Context,
	data *cachePersistentData,
	dryRun bool,
) ([]string, error) {
	retired := make([]string, 0, len(data.snapshots)+len(data.volumes))
	for _, snapshot := range data.snapshots {
		if !dryRun {
			if err := op.removeResolvedSnapshot(ctx, snapshot); err != nil {
				return retired, errs.WrapMsg(errs.CodeCacheCleanFailed, "retire snapshot during cache cleanup", err,
					errs.WithEntity(snapshot.ID))
			}
		}
		retired = append(retired, snapshot.ID)
	}
	for _, item := range data.volumes {
		if !dryRun {
			if err := op.removeVolume(ctx, item, false, observeVMRuntimeStatusUnderWriter, volume.RemoveBacking); err != nil {
				return retired, errs.WrapMsg(errs.CodeCacheCleanFailed, "retire volume during cache cleanup", err,
					errs.WithEntity(item.ID))
			}
		}
		retired = append(retired, item.ID)
	}
	return retired, nil
}
