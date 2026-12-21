package api

import (
	"context"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
)

func inspectVMCgroup(
	ctx context.Context,
	item *model.VMItem,
	observe func(context.Context, jailer.VMCgroupObserveRequest) (jailer.VMCgroupObserveResult, error),
) model.VMCgroupState {
	state := model.VMCgroupState{
		Path: vm.CgroupPath(item.ID), Requested: item.CgroupLimits, Status: model.VMCgroupEnforcementInactive,
	}
	// VMGet has already reconciled status from root authority. A paused Firecracker still owns its cgroup.
	if item.Status != model.VMStatusRunning && item.Status != model.VMStatusPaused {
		return state
	}
	observed, err := observe(ctx, jailer.VMCgroupObserveRequest{VMID: item.ID, Requested: item.CgroupLimits})
	if err != nil {
		state.Status = model.VMCgroupEnforcementUnavailable
		state.Mismatches = []string{err.Error()}
		return state
	}
	return observed.State
}
