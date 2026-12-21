package api

import (
	"context"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
)

// reconcileVMRuntimeStatus refreshes the complete selection before any status filtering or rendering.
func (op *Operation) reconcileVMRuntimeStatus(ctx context.Context, vms []*model.VMItem) error {
	return op.refreshVMRuntimeStatus(ctx, vms, true)
}

func (op *Operation) refreshVMRuntimeStatus(ctx context.Context, vms []*model.VMItem, persist bool) error {
	return refreshVMRuntimeStatus(ctx, op.Repos.VM, vms, persist, jailer.NewRuntimeStatusClient().Observe)
}

type vmRuntimeObserve func(context.Context, jailer.RuntimeStatusRequest) (jailer.RuntimeStatusResult, error)

func refreshVMRuntimeStatus(
	ctx context.Context,
	repo vm.Repository,
	vms []*model.VMItem,
	persist bool,
	observe vmRuntimeObserve,
) error {
	if len(vms) == 0 {
		return nil
	}
	updates, err := sampleVMRuntimeStatuses(ctx, vms, observe)
	if err != nil {
		return err
	}
	if err := repo.ReconcileRuntimeStatuses(ctx, updates, persist); err != nil {
		return err
	}
	applyVMRuntimeStatuses(vms, updates)
	return nil
}

// observeVMRuntimeStatusUnderWriter is for callers that already hold SQLite's writer
// and read the VM state in that transaction. They need no separate revision check.
func observeVMRuntimeStatusUnderWriter(ctx context.Context, vms []*model.VMItem) error {
	updates, err := sampleVMRuntimeStatuses(ctx, vms, jailer.NewRuntimeStatusClient().Observe)
	if err != nil {
		return err
	}
	applyVMRuntimeStatuses(vms, updates)
	return nil
}

func sampleVMRuntimeStatuses(
	ctx context.Context, vms []*model.VMItem, observe vmRuntimeObserve,
) ([]model.VMRuntimeStatusUpdate, error) {
	updates := make([]model.VMRuntimeStatusUpdate, len(vms))
	for index, item := range vms {
		updates[index] = model.VMRuntimeStatusUpdate{
			VMID: item.ID, Revision: item.RuntimeRevision, PreviousStatus: item.Status,
		}
	}
	for offset := 0; offset < len(updates); offset += jailer.RuntimeStatusMaxVMs {
		end := min(offset+jailer.RuntimeStatusMaxVMs, len(updates))
		batch := updates[offset:end]
		ids := make([]string, 0, len(batch))
		for _, update := range batch {
			ids = append(ids, update.VMID)
		}
		result, err := observe(ctx, jailer.RuntimeStatusRequest{VMIDs: ids})
		if err != nil {
			return nil, err
		}
		for index, observed := range result.VMs {
			status := model.VMStatus(observed.Status)
			// Firecracker process liveness alone cannot establish that the guest CPUs are running.
			if status == model.VMStatusRunning && batch[index].PreviousStatus == model.VMStatusPaused {
				status = model.VMStatusPaused
			}
			batch[index].Status = status
		}
	}
	return updates, nil
}

func applyVMRuntimeStatuses(vms []*model.VMItem, updates []model.VMRuntimeStatusUpdate) {
	for index, update := range updates {
		vms[index].Status = update.Status
	}
}
