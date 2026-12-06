// Package api provides the public orchestration layer for all operations.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/disk"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/version"
	jailersvc "mvmctl/internal/service/jailer"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

// VolumeAPI defines the public interface for volume operations.
type VolumeAPI interface {
	VolumeListAll(ctx context.Context) []*model.VolumeItem
	VolumeCreate(ctx context.Context, input inputs.VolumeCreateInput) (*model.VolumeItem, error)
	VolumeRemove(ctx context.Context, input inputs.VolumeInput, force bool) *errs.BatchResult
	VolumeInspect(ctx context.Context, input inputs.VolumeInput) (*results.VolumeInspect, error)
	VolumeResize(ctx context.Context, input inputs.VolumeCreateInput) error
	VolumeGet(ctx context.Context, input inputs.VolumeInput) (*model.VolumeItem, error)
	VolumeAttach(ctx context.Context, input inputs.VolumeInput) error
	VolumeDetach(ctx context.Context, input inputs.VolumeInput) error
}

// VolumeListAll returns all volumes.
func (op *Operation) VolumeListAll(ctx context.Context) []*model.VolumeItem {
	volumes, _ := op.Repos.Volume.ListAll(ctx)
	if volumes == nil {
		return []*model.VolumeItem{}
	}
	return volumes
}

// VolumeCreate creates a new volume.
func (op *Operation) VolumeCreate(ctx context.Context, input inputs.VolumeCreateInput) (*model.VolumeItem, error) {
	resolved, err := input.Resolve(ctx, op.Repos.Volume)
	if err != nil {
		return nil, err
	}

	// Resolve cache type: explicit flag takes precedence, then config default.
	cacheType := resolved.CacheType
	if cacheType == "" {
		cacheType, _ = op.Services.Config.GetString(ctx, "defaults.volume", "cache_type")
	}

	timestamp := time.Now().Format(time.RFC3339)
	// A recreated same-name disk must not inherit a previous workflow's removal identity.
	volumeID := crypto.VolumeID(resolved.Name, crypto.UUIDV4())
	volumeItem := &model.VolumeItem{
		ID:          volumeID,
		Name:        resolved.Name,
		SizeBytes:   resolved.SizeBytes,
		Format:      model.VolumeFormatRaw,
		IsReadOnly:  resolved.IsReadOnly,
		IsShareable: resolved.IsShareable,
		CacheType:   cacheType,
		Path:        infra.GetVolumePath(volumeID),
		Status:      model.VolumeStatusAvailable,
		CreatedAt:   timestamp,
		UpdatedAt:   timestamp,
	}
	if _, volErr := op.Services.Volume.CreateDisk(ctx, volumeItem); volErr != nil {
		return nil, errs.WrapMsg(errs.CodeInternal, fmt.Sprintf("Failed to create volume: %v", volErr), volErr)
	}
	op.AuditLog.LogOperation("volume.create", map[string]any{"name": input.Name}, "")
	return volumeItem, nil
}

// VolumeRemove removes volumes by name or ID.
// Forced removal requires authoritative stopped observations for configured VM references.
func (op *Operation) VolumeRemove(ctx context.Context, input inputs.VolumeInput, force bool) *errs.BatchResult {
	if err := input.Validate(); err != nil {
		inputErr := errs.WrapMsg(errs.CodeVolumeNotFound, err.Error(), err, errs.WithClass(errs.ClassValidation))
		return &errs.BatchResult{
			Items: []errs.OperationResult{
				{
					Status:    "error",
					Code:      string(errs.CodeVolumeNotFound),
					Message:   inputErr.Error(),
					Exception: inputErr,
				},
			},
		}
	}
	selectorResults := make([]errs.OperationResult, len(input.Identifiers))
	selectorVolumeIndexes := make([]int, len(input.Identifiers))
	volumes := make([]*model.VolumeItem, 0, len(input.Identifiers))
	volumeIndexes := make(map[string]int, len(input.Identifiers))
	resolver := volume.NewResolver(op.Repos.Volume)
	for i, identifier := range input.Identifiers {
		vol, resolveErr := resolver.Resolve(ctx, identifier)
		if resolveErr != nil {
			slog.Warn("volume remove: failed to resolve selector", "identifier", identifier, "error", resolveErr)
			code := errs.CodeVolumeError
			var domainErr *errs.DomainError
			failureOptions := []errs.ErrorOption{errs.WithEntity(identifier), errs.WithClass(errs.ClassInternal)}
			if errors.As(resolveErr, &domainErr) {
				code = domainErr.Code
				failureOptions = []errs.ErrorOption{errs.WithEntity(identifier)}
			}
			failure := errs.WrapMsg(code,
				fmt.Sprintf("Failed to resolve volume '%s': %v", identifier, resolveErr), resolveErr, failureOptions...)
			selectorResults[i] = errs.OperationResult{
				Status:    "error",
				Code:      string(code),
				Message:   failure.Error(),
				Item:      identifier,
				Exception: failure,
			}
			continue
		}
		index, found := volumeIndexes[vol.ID]
		if !found {
			index = len(volumes)
			volumeIndexes[vol.ID] = index
			volumes = append(volumes, vol)
		}
		selectorVolumeIndexes[i] = index
	}
	results := make([]errs.OperationResult, 0, len(volumes))
	for _, vol := range volumes {
		if err := op.removeVolume(
			ctx,
			vol,
			force,
			op.refreshVMRuntimeStatus,
			volume.RemoveBacking,
		); err != nil {
			results = append(results, errs.OperationResult{
				Status:    "error",
				Code:      "volume.remove_failed",
				Message:   fmt.Sprintf("Failed to remove volume '%s': %v", vol.Name, err),
				Item:      vol,
				Exception: err,
			})
			continue
		}
		op.AuditLog.LogOperation("volume.remove", map[string]any{"name": vol.Name}, "")
		results = append(results, errs.OperationResult{
			Status:  "success",
			Code:    "volume.removed",
			Item:    vol,
			Message: fmt.Sprintf("Volume '%s' removed", vol.Name),
		})
	}
	for i := range selectorResults {
		if selectorResults[i].IsError() {
			continue
		}
		selectorResults[i] = results[selectorVolumeIndexes[i]]
	}
	return &errs.BatchResult{Items: selectorResults}
}

// removeVolume checks configured references before asking root to remove the exact backing.
func (op *Operation) removeVolume(
	ctx context.Context,
	vol *model.VolumeItem,
	force bool,
	observe func(context.Context, []*model.VMItem, bool) error,
	removeBacking func(context.Context, string) error,
) error {
	references, err := op.Repos.VM.FindByVolumeID(ctx, vol.ID)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "read configured volume references", err)
	}
	hasOwner := vol.VMID != nil && *vol.VMID != ""
	if !force && (len(references) > 0 || hasOwner) {
		return errs.New(errs.CodeVolumeError,
			"volume is attached to a VM. Stop the referencing VMs and retry with --force",
			errs.WithClass(errs.ClassConflict))
	}

	referenceIDs := make([]string, 0, len(references))
	for _, item := range references {
		referenceIDs = append(referenceIDs, item.ID)
	}
	slices.Sort(referenceIDs)
	if hasOwner && !slices.Contains(referenceIDs, *vol.VMID) {
		// The writable-volume marker can survive an interrupted attachment projection.
		owner, err := op.Repos.VM.Get(ctx, *vol.VMID)
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "read recorded volume owner", err)
		}
		if owner == nil {
			return errs.New(errs.CodeVolumeError, "recorded volume owner is missing",
				errs.WithClass(errs.ClassConflict))
		}
		references = append(references, owner)
	}
	if len(references) > 0 {
		if err := observe(ctx, references, false); err != nil {
			return errs.WrapMsg(errs.CodeVolumeError, "observe the runtime of referencing VMs", err)
		}
		for _, item := range references {
			if item.Status != model.VMStatusStopped {
				return errs.New(errs.CodeVolumeError,
					fmt.Sprintf("referencing VM '%s' must be stopped before removing the volume", item.Name),
					errs.WithClass(errs.ClassConflict))
			}
		}
	}

	if err := removeBacking(ctx, vol.ID); err != nil {
		return err
	}
	if err := op.Repos.Volume.RemoveProjection(ctx, vol.ID, vol.VMID, referenceIDs); err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError,
			"volume backing was removed. Retry the same removal to update the volume and VM records", err,
			errs.WithClass(errs.ClassRetryable), errs.WithEntity(vol.ID), errs.WithDetails(map[string]any{
				"backing_removed": true, "projection_failed": true,
			}))
	}
	return nil
}

// VolumeInspect returns detailed volume info as a raw dictionary.
// returns dict[str, Any]
// with volume metadata and disk information, not wrapped in OperationResult.
func (op *Operation) VolumeInspect(ctx context.Context, input inputs.VolumeInput) (*results.VolumeInspect, error) {
	vol, err := op.VolumeGet(ctx, input)
	if err != nil {
		return nil, err
	}
	diskInfo, err := op.Services.Volume.InspectDisk(ctx, vol)
	if err != nil {
		return nil, err
	}
	displayPath := vol.Path
	if diskInfo.Protected {
		displayPath = ""
	}
	vmName := ""
	if vol.VMID != nil && *vol.VMID != "" {
		vm, _ := op.Repos.VM.Get(ctx, *vol.VMID)
		if vm != nil {
			vmName = vm.Name
		}
	}
	return &results.VolumeInspect{
		Volume: results.VolumeItemInfo{
			ID: vol.ID, Name: vol.Name, SizeBytes: int64(diskInfo.LogicalBytes),
			Format: string(vol.Format), IsReadOnly: vol.IsReadOnly,
			CacheType: vol.CacheType, Path: displayPath, Status: string(vol.Status),
		},
		Attachment: results.VolumeAttachmentInfo{
			VMID: vol.VMID, VMName: vmName,
		},
		DiskInfo: diskInfo,
		Timestamps: results.VolumeTimestampsInfo{
			CreatedAt: vol.CreatedAt, UpdatedAt: vol.UpdatedAt,
		},
	}, nil
}

// VolumeResize grows an unattached volume or one attached to a stopped VM.
func (op *Operation) VolumeResize(ctx context.Context, input inputs.VolumeCreateInput) error {
	volInput := inputs.VolumeInput{Identifiers: []string{input.Name}}
	volumes, err := volInput.ResolveRaw(ctx, op.Repos.Volume)
	if err != nil {
		return err
	}
	vol := volumes[0]
	sizeBytes, err := disk.ParseDiskSizeToBytes(input.Size)
	if err != nil {
		return errs.New(errs.CodeValidationFailed, fmt.Sprintf("Invalid size: %v", err))
	}
	if vol.Status == model.VolumeStatusAttached {
		if vol.VMID == nil || *vol.VMID == "" {
			return errs.New(errs.CodeVolumeResizeFailed, "attached volume has no VM identity")
		}
		vmItem, err := op.Repos.VM.Get(ctx, *vol.VMID)
		if err != nil {
			return errs.WrapMsg(errs.CodeVolumeResizeFailed, "failed to resolve attached VM", err)
		}
		if vmItem == nil {
			return errs.New(errs.CodeVolumeResizeFailed, "attached VM is missing")
		}
		if err := op.reconcileVMRuntimeStatus(ctx, []*model.VMItem{vmItem}); err != nil {
			return errs.WrapMsg(errs.CodeVolumeResizeFailed, "failed to admit attached VM runtime", err)
		}
		if vmItem.Status != model.VMStatusStopped {
			return errs.New(
				errs.CodeVolumeResizeFailed,
				fmt.Sprintf(
					"volume '%s' is attached to a VM that is not stopped. Stop the VM before growing it.",
					vol.Name,
				),
				errs.WithClass(errs.ClassValidation),
			)
		}
	}
	_, err = op.Services.Volume.ResizeDisk(ctx, vol, sizeBytes)
	if err != nil {
		return errs.WrapMsg(errs.CodeVolumeResizeFailed, fmt.Sprintf("Failed to resize volume: %v", err), err)
	}
	op.AuditLog.LogOperation("volume.resize", map[string]any{"name": vol.Name}, "")
	return nil
}

// VolumeGet returns a single volume by identifier.
func (op *Operation) VolumeGet(ctx context.Context, input inputs.VolumeInput) (*model.VolumeItem, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	if len(input.Identifiers) != 1 {
		return nil, fmt.Errorf("Expected exactly one volume identifier")
	}
	// Single-resource lookups must preserve typed absence for identity-safe cleanup.
	return volume.NewResolver(op.Repos.Volume).Resolve(ctx, input.Identifiers[0])
}

// --- AttachVolume / DetachVolume ---
// VolumeAttach attaches a volume to a VM.
func (op *Operation) VolumeAttach(
	ctx context.Context,
	input inputs.VolumeInput,
) error {
	vmItem, err := input.ResolveVM(ctx, op.Repos.VM)
	if err != nil {
		return err
	}
	volumes, resolveErr := input.ResolveRaw(ctx, op.Repos.Volume)
	if resolveErr != nil {
		return resolveErr
	}
	if len(volumes) != 1 {
		return errs.NotFound(errs.CodeVolumeNotFound, "Expected exactly one volume identifier")
	}
	if err := op.reconcileVMRuntimeStatus(ctx, []*model.VMItem{vmItem}); err != nil {
		return err
	}
	vol := volumes[0]
	alreadyAttachedHere := vol.Status == model.VolumeStatusAttached && vol.VMID != nil && *vol.VMID == vmItem.ID
	if vol.Status == model.VolumeStatusAttached && !alreadyAttachedHere {
		return errs.New(
			errs.CodeVMCreateFailed,
			fmt.Sprintf("Volume '%s' is already attached", vol.Name),
			errs.WithClass(errs.ClassValidation),
		)
	}
	// Check volume status.
	// Shareable read-only volumes are always attachable regardless of status.
	if vol.Status != model.VolumeStatusAvailable && !alreadyAttachedHere && !(vol.IsShareable && vol.IsReadOnly) {
		return errs.New(
			errs.CodeVMCreateFailed,
			fmt.Sprintf("Volume '%s' is not available", vol.Name),
			errs.WithClass(errs.ClassValidation),
		)
	}
	// Hotplug on running VM
	if vmItem.Status == model.VMStatusRunning || vmItem.Status == model.VMStatusPaused {
		if !vmItem.PCIEnabled {
			return errs.New(
				errs.CodeVMCreateFailed,
				fmt.Sprintf(
					"PCI is not enabled for VM '%s' — volume hotplug requires PCI access in the guest",
					vmItem.Name,
				),
				errs.WithClass(errs.ClassValidation),
			)
		}
		// Version gate: hotplug requires Firecracker v1.16+
		if vmItem.BinaryID != "" {
			bin, _ := op.Repos.Binary.Get(ctx, vmItem.BinaryID)
			if bin != nil && bin.Version != "" {
				if !version.IsAtLeastFor(bin.Version, version.FeatureHotplug) {
					return errs.New(
						errs.CodeBinaryVersionGate,
						fmt.Sprintf(
							"Volume hotplug requires Firecracker >= 1.16, got %s. "+
								"Use a newer Firecracker binary or attach the volume while the VM is stopped.",
							bin.Version,
						),
					)
				}
			}
		}
	}
	var controller volumeAttachmentController
	var guest pciVolumeReadinessClient
	var guestErr error
	if vmItem.Status == model.VMStatusRunning || vmItem.Status == model.VMStatusPaused {
		controller = vm.NewController(vmItem, op.Repos.VM)
		if vmItem.Status == model.VMStatusRunning {
			client, err := op.vsockClient(ctx, vmItem)
			guestErr = err
			if client != nil {
				guest = client
			}
		}
	}
	if err := op.attachVolumeToVM(ctx, vmItem, vol, controller, guest, guestErr); err != nil {
		return err
	}
	op.AuditLog.LogOperation("vm.attach_volume", map[string]any{
		"vm": vmItem.Name, "volume": vol.Name,
	}, "")
	return nil
}

type volumeAttachmentController interface {
	AttachManagedVolume(context.Context, string, *model.VolumeItem) (jailersvc.VMVolumeResult, error)
	ObserveVolume(context.Context, string) (jailersvc.VMVolumeObservation, error)
}

type pciVolumeReadinessClient interface {
	EnsurePCIVolumeReady(context.Context, model.PCIVolumeIdentity) error
}

// attachVolumeToVM retains the configured binding separately from guest readiness.
func (op *Operation) attachVolumeToVM(
	ctx context.Context, vmItem *model.VMItem, vol *model.VolumeItem,
	controller volumeAttachmentController, guest pciVolumeReadinessClient, guestErr error,
) error {
	if vmItem.Status != model.VMStatusRunning && vmItem.Status != model.VMStatusPaused {
		return op.projectVolumeAttachment(ctx, vmItem, vol)
	}
	result, attachErr := controller.AttachManagedVolume(ctx, op.CacheDir, vol)
	if attachErr != nil {
		observed, observeErr := controller.ObserveVolume(ctx, vol.ID)
		if observeErr != nil || observed.Validate(vmItem.ID, vol.ID) != nil {
			return errs.WrapMsg(errs.CodeVolumeGuestNotReady,
				"VMM attachment outcome is unconfirmed; retry the same attach", errors.Join(attachErr, observeErr),
				errs.WithClass(errs.ClassRetryable), errs.WithEntity(vol.ID), errs.WithDetails(map[string]any{
					"vm_id": vmItem.ID, "vmm_outcome_unknown": true, "guest_ready": false,
				}))
		}
		if !observed.Attached {
			return attachErr
		}
	} else if err := result.Validate(vmItem.ID, vol.ID, true); err != nil {
		return errs.WrapMsg(errs.CodeVolumeGuestNotReady,
			"VMM attachment response is unconfirmed; retry the same attach", err,
			errs.WithClass(errs.ClassRetryable), errs.WithEntity(vol.ID), errs.WithDetails(map[string]any{
				"vm_id": vmItem.ID, "vmm_outcome_unknown": true, "guest_ready": false,
			}))
	}
	// Root completion is retained even if projection, guest discovery, or the caller's context fails.
	if err := op.projectVolumeAttachment(ctx, vmItem, vol); err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError,
			"VMM volume is attached but local projection failed; retry the same attach", errors.Join(attachErr, err),
			errs.WithEntity(vol.ID), errs.WithDetails(map[string]any{
				"vm_id": vmItem.ID, "vmm_attached": true, "guest_ready": false, "projection_failed": true,
			}))
	}
	if attachErr != nil {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"VMM volume is attached but attachment acknowledgment failed; retry the same attach", attachErr, false)
	}
	if vmItem.Status == model.VMStatusPaused {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"volume staged on paused VM; resume it and retry the same attach to verify guest readiness", nil, true)
	}
	observed, err := controller.ObserveVolume(ctx, vol.ID)
	if err != nil {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"VMM volume was attached but its readiness identity is unavailable; retry the same attach", err, false)
	}
	if err := observed.Validate(vmItem.ID, vol.ID); err != nil || !observed.Attached ||
		observed.LaunchGeneration != result.LaunchGeneration {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"VMM attachment changed before guest readiness; retry the same attach", err, false)
	}
	if guestErr != nil || guest == nil {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"VMM volume is attached but the guest agent is unavailable; retry the same attach", guestErr, false)
	}
	if err := guest.EnsurePCIVolumeReady(ctx, model.PCIVolumeIdentity{
		Serial: observed.Serial, ExpectedBytes: observed.ExpectedBytes,
	}); err != nil {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"VMM volume is attached but guest readiness failed; retry the same attach", err, false)
	}
	fresh, err := controller.ObserveVolume(ctx, vol.ID)
	if err != nil || fresh != observed {
		return volumeAttachPending(
			vmItem.ID,
			vol.ID,
			"guest readiness was acknowledged but VMM attachment identity is unconfirmed; retry the same attach",
			err,
			false,
		)
	}
	if err := ctx.Err(); err != nil {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"VMM volume is attached but completion was cancelled; retry the same attach", err, false)
	}
	return nil
}

func volumeAttachPending(vmID, volumeID, message string, cause error, deferred bool) error {
	return errs.WrapMsg(errs.CodeVolumeGuestNotReady, message, cause,
		errs.WithClass(errs.ClassRetryable), errs.WithEntity(volumeID), errs.WithDetails(map[string]any{
			"vm_id": vmID, "vmm_attached": true, "guest_ready": false, "readiness_deferred": deferred,
		}))
}

func (op *Operation) projectVolumeAttachment(ctx context.Context, vmItem *model.VMItem, vol *model.VolumeItem) error {
	volController := volume.NewController(vol, op.Repos.Volume)
	if err := volController.Attach(ctx, vmItem.ID); err != nil {
		slog.Warn("failed to attach volume to VM", "vm", vmItem.Name, "volume", vol.Name, "error", err)
		return err
	}
	// Update VM's volume_ids
	var vmVolumeIDs []string
	if len(vmItem.VolumeIDs) > 0 {
		vmVolumeIDs = append([]string(nil), vmItem.VolumeIDs...)
	}
	found := false
	for _, id := range vmVolumeIDs {
		if id == vol.ID {
			found = true
			break
		}
	}
	if !found {
		vmVolumeIDs = append(vmVolumeIDs, vol.ID)
	}
	updated := *vmItem
	updated.VolumeIDs = vmVolumeIDs
	if err := op.Repos.VM.Upsert(ctx, &updated); err != nil {
		slog.Warn("failed to update VM volume IDs", "vm", vmItem.Name, "error", err)
		return err
	}
	return nil
}

// VolumeDetach detaches a volume from a VM.
func (op *Operation) VolumeDetach(
	ctx context.Context,
	input inputs.VolumeInput,
) error {
	vmItem, err := input.ResolveVM(ctx, op.Repos.VM)
	if err != nil {
		return err
	}
	if err := op.reconcileVMRuntimeStatus(ctx, []*model.VMItem{vmItem}); err != nil {
		return err
	}
	// Resolve volume using VolumeInput.Resolve (uses ResolveMany).
	volumes, resolveErr := input.Resolve(ctx, op.Repos.Volume)
	if resolveErr != nil {
		return errs.NotFound(errs.CodeVolumeNotFound, fmt.Sprintf("Volume not found: %v", resolveErr))
	}
	if len(volumes) != 1 {
		return errs.NotFound(errs.CodeVolumeNotFound, "Expected exactly one volume identifier")
	}
	vol := volumes[0]
	if vol.VMID != nil && *vol.VMID != vmItem.ID {
		return errs.New(errs.CodeValidationFailed, "volume belongs to a different VM")
	}
	// Hot-unplug if running
	if vmItem.Status == model.VMStatusRunning || vmItem.Status == model.VMStatusPaused {
		// Version gate: hot-unplug requires Firecracker v1.16+
		if vmItem.BinaryID != "" {
			bin, _ := op.Repos.Binary.Get(ctx, vmItem.BinaryID)
			if bin != nil && bin.Version != "" {
				if !version.IsAtLeastFor(bin.Version, version.FeatureHotUnplug) {
					return errs.New(
						errs.CodeBinaryVersionGate,
						fmt.Sprintf(
							"Volume hot-unplug requires Firecracker >= 1.16, got %s. "+
								"Use a newer Firecracker binary or detach the volume while the VM is stopped.",
							bin.Version,
						),
					)
				}
			}
		}
		ctrl := vm.NewController(vmItem, op.Repos.VM)
		observed, err := ctrl.ObserveVolume(ctx, vol.ID)
		if err != nil {
			return err
		}
		if observed.Attached {
			if vmItem.Status == model.VMStatusPaused {
				return errs.New(
					errs.CodeVMStateInvalid,
					"live detach requires a responsive guest; resume the VM or stop it before detaching",
				)
			}
			client, err := op.vsockClient(ctx, vmItem)
			if err != nil {
				return errs.WrapMsg(
					errs.CodeVsockConnectionFailed,
					"guest unavailable; stop the VM before detaching",
					err,
				)
			}
			if err := client.RemovePCIVolume(
				ctx,
				model.PCIVolumeIdentity{Serial: observed.Serial, ExpectedBytes: observed.ExpectedBytes},
			); err != nil {
				return errs.WrapMsg(
					errs.CodeVMStateInvalid,
					"guest volume release failed; retry or stop the VM before detaching",
					err,
				)
			}
		}
		if err := ctrl.DetachVolume(ctx, observed); err != nil {
			slog.Warn("Hot-unplug failed for drive", "volume", vol.ID, "error", err)
			return err
		}
	}
	// VolumeController.Detach
	volController := volume.NewController(vol, op.Repos.Volume)
	if err := volController.Detach(ctx); err != nil {
		slog.Warn("failed to detach volume from VM", "vm", vmItem.Name, "volume", vol.Name, "error", err)
		return err
	}
	// Update VM's volume_ids
	var vmVolumeIDs []string
	if len(vmItem.VolumeIDs) > 0 {
		vmVolumeIDs = vmItem.VolumeIDs
	}
	newIDs := make([]string, 0, len(vmVolumeIDs))
	for _, id := range vmVolumeIDs {
		if id != vol.ID {
			newIDs = append(newIDs, id)
		}
	}
	vmItem.VolumeIDs = newIDs
	if err := op.Repos.VM.Upsert(ctx, vmItem); err != nil {
		slog.Warn("failed to update VM volume IDs", "vm", vmItem.Name, "error", err)
		return err
	}
	op.AuditLog.LogOperation("vm.detach_volume", map[string]any{
		"vm": vmItem.Name, "volume": vol.Name,
	}, "")
	return nil
}
