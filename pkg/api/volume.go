// Package api provides the public orchestration layer for all operations.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/crypto"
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
	identifiers := input.Identifiers
	if input.ExactID != "" {
		identifiers = []string{string(input.ExactID)}
	}
	selectorResults := make([]errs.OperationResult, len(identifiers))
	selectorVolumeIndexes := make([]int, len(identifiers))
	volumes := make([]*model.VolumeItem, 0, len(identifiers))
	volumeIndexes := make(map[string]int, len(identifiers))
	for i, identifier := range identifiers {
		selection := inputs.VolumeInput{Identifiers: []string{identifier}}
		if input.ExactID != "" {
			selection = input
		}
		vol, resolveErr := selection.ResolveOne(ctx, op.Repos.Volume)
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
			observeVMRuntimeStatusUnderWriter,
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
	observe func(context.Context, []*model.VMItem) error,
	removeBacking func(context.Context, string) error,
) error {
	var rootDispatched, rootAcknowledged bool
	err := op.Repos.Volume.RemoveConfiguredVolume(ctx, vol.ID,
		func(ctx context.Context, current *model.VolumeItem, references []*model.VMItem, pending bool) error {
			if current.CreatedAt != vol.CreatedAt {
				return errs.New(
					errs.CodeVolumeError,
					"selected volume was replaced",
					errs.WithClass(errs.ClassConflict),
				)
			}
			hasOwner := current.VMID != nil && *current.VMID != ""
			if !force && (len(references) > 0 || hasOwner) {
				return errs.New(errs.CodeVolumeError,
					"volume is attached to a VM. Stop the referencing VMs and retry with --force",
					errs.WithClass(errs.ClassConflict))
			}
			if hasOwner {
				ownerObserved := false
				for _, item := range references {
					ownerObserved = ownerObserved || item.ID == *current.VMID
				}
				if !ownerObserved && !pending {
					return errs.New(errs.CodeVolumeError, "recorded volume owner is missing",
						errs.WithClass(errs.ClassConflict))
				}
			}
			if len(references) > 0 {
				if err := observe(ctx, references); err != nil {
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
			return nil
		}, func(ctx context.Context, id string) error {
			rootDispatched = true
			if err := removeBacking(ctx, id); err != nil {
				return err
			}
			rootAcknowledged = true
			return nil
		})
	if err != nil && rootAcknowledged {
		return errs.WrapMsg(errs.CodeDatabaseError,
			"volume backing was removed. Retry the same removal to update the volume and VM records", err,
			errs.WithClass(errs.ClassRetryable), errs.WithEntity(vol.ID), errs.WithDetails(map[string]any{
				"backing_removed": true, "projection_failed": true,
			}))
	}
	if err != nil && rootDispatched {
		return errs.WrapMsg(errs.CodeVolumeError, "volume removal is pending. Retry removal for the same volume", err,
			errs.WithClass(errs.ClassRetryable), errs.WithEntity(vol.ID))
	}
	return err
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
	sizeBytes, err := input.ResolveSize()
	if err != nil {
		return err
	}
	volInput := inputs.VolumeInput{Identifiers: []string{input.Name}}
	volumes, err := volInput.ResolveRaw(ctx, op.Repos.Volume)
	if err != nil {
		return err
	}
	vol := volumes[0]
	_, err = op.Services.Volume.ResizeDisk(ctx, vol, sizeBytes, func(
		ctx context.Context, references []*model.VMItem,
	) error {
		if err := observeVMRuntimeStatusUnderWriter(ctx, references); err != nil {
			return errs.WrapMsg(errs.CodeVolumeResizeFailed, "failed to admit attached VM runtime", err)
		}
		for _, vmItem := range references {
			if vmItem.Status != model.VMStatusStopped {
				return errs.New(errs.CodeVolumeResizeFailed,
					fmt.Sprintf("stop referencing VM '%s' before growing volume '%s'", vmItem.Name, vol.Name),
					errs.WithClass(errs.ClassConflict))
			}
		}
		return nil
	})
	if err != nil {
		return errs.WrapMsg(errs.CodeVolumeResizeFailed, fmt.Sprintf("Failed to resize volume: %v", err), err)
	}
	op.AuditLog.LogOperation("volume.resize", map[string]any{"name": vol.Name}, "")
	return nil
}

// VolumeGet returns a single volume by identifier.
func (op *Operation) VolumeGet(ctx context.Context, input inputs.VolumeInput) (*model.VolumeItem, error) {
	return input.ResolveOne(ctx, op.Repos.Volume)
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
	if err := op.refreshVMRuntimeStatus(ctx, []*model.VMItem{vmItem}, false); err != nil {
		return err
	}
	vol := volumes[0]
	if err := op.Repos.Volume.RequireNoPendingRemoval(ctx, vol.ID); err != nil {
		return err
	}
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
		release, err := op.Repos.Volume.ClaimLiveMutation(ctx, vmItem.ID, vol.ID)
		if err != nil {
			return err
		}
		defer release()
		controller = vm.NewController(vmItem, op.Repos.VM)
		if vmItem.Status == model.VMStatusRunning {
			client, err := op.vsockClient(ctx, vmItem)
			guestErr = err
			if client != nil {
				guest = client
			}
		}
	}
	if controller == nil {
		err = op.Repos.Volume.AttachConfiguredVolumes(ctx, vmItem.ID, []string{vol.ID},
			func(ctx context.Context, current *model.VolumeItem) error {
				if err := op.requireStoppedVolumeConfiguration(ctx, vmItem.ID); err != nil {
					return err
				}
				info, err := op.Services.Volume.InspectDisk(ctx, current)
				if err != nil {
					return err
				}
				return model.ValidateRawVolumeCapacity(info.LogicalBytes)
			})
	} else {
		err = op.attachVolumeToVM(ctx, vmItem, vol, controller, guest, guestErr, op.admitVolumeBacking)
	}
	if err != nil {
		return err
	}
	op.AuditLog.LogOperation("vm.attach_volume", map[string]any{
		"vm": vmItem.Name, "volume": vol.Name,
	}, "")
	return nil
}

const liveVolumeProjectionTimeout = 5 * time.Second

type volumeAttachmentObserver interface {
	ObserveVolume(context.Context, string) (jailersvc.VMVolumeObservation, error)
}

type volumeAttachmentController interface {
	volumeAttachmentObserver
	AttachManagedVolume(context.Context, string, *model.VolumeItem, uint64) (jailersvc.VMVolumeResult, error)
}

type volumeDetachmentController interface {
	volumeAttachmentObserver
	DetachVolume(context.Context, jailersvc.VMVolumeObservation) error
}

type pciVolumeReadinessClient interface {
	EnsurePCIVolumeReady(context.Context, model.PCIVolumeIdentity) error
}

// attachVolumeToVM retains the configured binding separately from guest readiness.
func (op *Operation) attachVolumeToVM(
	ctx context.Context, vmItem *model.VMItem, vol *model.VolumeItem,
	controller volumeAttachmentController, guest pciVolumeReadinessClient, guestErr error,
	admit func(context.Context, *model.VolumeItem) error,
) error {
	if vmItem.Status != model.VMStatusRunning && vmItem.Status != model.VMStatusPaused {
		return op.Repos.Volume.AttachConfiguredVolumes(ctx, vmItem.ID, []string{vol.ID}, admit)
	}
	// A read before dispatch provides a generation anchor if the acknowledgment is lost.
	// An incomplete mounting journal may be unreadable until the exact attach retry repairs it.
	before, beforeErr := controller.ObserveVolume(ctx, vol.ID)
	if beforeErr == nil {
		beforeErr = before.Validate(vmItem.ID, vol.ID)
	}
	var requestedGeneration uint64
	if beforeErr == nil {
		requestedGeneration = before.LaunchGeneration
	}
	result, attachErr := controller.AttachManagedVolume(ctx, op.CacheDir, vol, requestedGeneration)
	if attachErr == nil {
		attachErr = result.Validate(vmItem.ID, vol.ID, true)
	}
	generation := result.LaunchGeneration
	if attachErr != nil {
		if beforeErr != nil {
			return volumeAttachUnconfirmed(vmItem.ID, vol.ID, errors.Join(attachErr, beforeErr))
		}
		generation = before.LaunchGeneration
	}
	var observed jailersvc.VMVolumeObservation
	var confirmationErr error
	projectionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveVolumeProjectionTimeout)
	err := op.Repos.Volume.AttachConfiguredVolumes(projectionCtx, vmItem.ID, []string{vol.ID},
		func(ctx context.Context, current *model.VolumeItem) error {
			// Check current root state after the writer and removal fence have been acquired.
			var err error
			observed, err = observeVolumeGeneration(ctx, controller, vmItem.ID, vol.ID, generation)
			switch {
			case err != nil:
				confirmationErr = volumeAttachUnconfirmed(vmItem.ID, vol.ID, errors.Join(attachErr, err))
			case !observed.Attached && attachErr != nil:
				confirmationErr = attachErr
			case !observed.Attached:
				confirmationErr = errs.New(errs.CodeVolumeGuestNotReady,
					"VMM volume was detached before attachment could be recorded; retry the same attach",
					errs.WithClass(errs.ClassRetryable), errs.WithEntity(vol.ID))
			}
			if confirmationErr != nil {
				return confirmationErr
			}
			return admit(ctx, current)
		})
	cancel()
	if confirmationErr != nil {
		return err
	}
	if err != nil {
		if attachErr != nil && !observed.Attached {
			return volumeAttachUnconfirmed(vmItem.ID, vol.ID, errors.Join(attachErr, err))
		}
		return errs.WrapMsg(errs.CodeDatabaseError,
			"VMM volume was attached but local projection failed; retry the same attach", errors.Join(attachErr, err),
			errs.WithClass(errs.ClassRetryable), errs.WithEntity(vol.ID), errs.WithDetails(map[string]any{
				"vm_id": vmItem.ID, "vmm_attached": true, "guest_ready": false, "projection_failed": true,
			}))
	}
	if err := model.ValidateRawVolumeCapacity(observed.ExpectedBytes); err != nil {
		return legacyLiveVolumeCapacityConflict(observed, err)
	}
	if attachErr != nil {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"VMM volume is attached but attachment acknowledgment failed; retry the same attach", attachErr, false)
	}
	if vmItem.Status == model.VMStatusPaused {
		return volumeAttachPending(vmItem.ID, vol.ID,
			"volume staged on paused VM; resume it and retry the same attach to verify guest readiness", nil, true)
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

func observeVolumeGeneration(
	ctx context.Context, observer volumeAttachmentObserver, vmID, volumeID string, generation uint64,
) (jailersvc.VMVolumeObservation, error) {
	observed, err := observer.ObserveVolume(ctx, volumeID)
	if err != nil {
		return jailersvc.VMVolumeObservation{}, err
	}
	if err := observed.Validate(vmID, volumeID); err != nil {
		return jailersvc.VMVolumeObservation{}, err
	}
	if observed.LaunchGeneration != generation {
		return jailersvc.VMVolumeObservation{}, errs.New(errs.CodeVMStateInvalid,
			"VM launch generation changed before the volume operation could be recorded",
			errs.WithClass(errs.ClassRetryable), errs.WithEntity(vmID))
	}
	return observed, nil
}

func volumeAttachUnconfirmed(vmID, volumeID string, cause error) error {
	return errs.WrapMsg(errs.CodeVolumeGuestNotReady,
		"VMM attachment outcome is unconfirmed; retry the same attach", cause,
		errs.WithClass(errs.ClassRetryable), errs.WithEntity(volumeID), errs.WithDetails(map[string]any{
			"vm_id": vmID, "vmm_outcome_unknown": true, "guest_ready": false,
		}))
}

func legacyLiveVolumeCapacityConflict(observed jailersvc.VMVolumeObservation, cause error) error {
	return errs.WrapMsg(errs.CodeVMStateInvalid,
		"attached volume has an unaligned capacity; stop the VM before detaching or growing the volume",
		cause, errs.WithClass(errs.ClassConflict), errs.WithEntity(observed.VolumeID),
		errs.WithDetails(map[string]any{"vm_id": observed.VMID, "vmm_attached": true, "guest_ready": false}))
}

func volumeAttachPending(vmID, volumeID, message string, cause error, deferred bool) error {
	return errs.WrapMsg(errs.CodeVolumeGuestNotReady, message, cause,
		errs.WithClass(errs.ClassRetryable), errs.WithEntity(volumeID), errs.WithDetails(map[string]any{
			"vm_id": vmID, "vmm_attached": true, "guest_ready": false, "readiness_deferred": deferred,
		}))
}

// A stopped configuration projection is valid only after root is observed under the writer.
func (op *Operation) requireStoppedVolumeConfiguration(ctx context.Context, vmID string) error {
	item := &model.VMItem{ID: vmID}
	if err := observeVMRuntimeStatusUnderWriter(ctx, []*model.VMItem{item}); err != nil {
		return err
	}
	if item.Status != model.VMStatusStopped && item.Status != model.VMStatusCrashed {
		return errs.New(
			errs.CodeVMStateInvalid,
			"VM started before the drive configuration changed; retry the volume operation",
			errs.WithClass(errs.ClassConflict),
			errs.WithEntity(vmID),
		)
	}
	return nil
}

func (op *Operation) admitVolumeBacking(ctx context.Context, current *model.VolumeItem) error {
	_, err := op.Services.Volume.InspectDisk(ctx, current)
	return err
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
	if err := op.refreshVMRuntimeStatus(ctx, []*model.VMItem{vmItem}, false); err != nil {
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
	if err := op.Repos.Volume.RequireNoPendingRemoval(ctx, vol.ID); err != nil {
		return err
	}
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
		release, claimErr := op.Repos.Volume.ClaimLiveMutation(ctx, vmItem.ID, vol.ID)
		if claimErr != nil {
			return claimErr
		}
		defer release()
		ctrl := vm.NewController(vmItem, op.Repos.VM)
		observed, err := ctrl.ObserveVolume(ctx, vol.ID)
		if err != nil {
			return err
		}
		if observed.Attached {
			if err := model.ValidateRawVolumeCapacity(observed.ExpectedBytes); err != nil {
				return legacyLiveVolumeCapacityConflict(observed, err)
			}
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
		err = op.completeLiveVolumeDetach(ctx, ctrl, observed)
	} else {
		err = op.Repos.Volume.DetachConfiguredVolume(ctx, vmItem.ID, vol.ID, func(ctx context.Context) error {
			return op.requireStoppedVolumeConfiguration(ctx, vmItem.ID)
		})
	}
	if err != nil {
		slog.Warn("failed to detach volume from VM", "vm", vmItem.Name, "volume", vol.Name, "error", err)
		return err
	}
	op.AuditLog.LogOperation("vm.detach_volume", map[string]any{
		"vm": vmItem.Name, "volume": vol.Name,
	}, "")
	return nil
}

func (op *Operation) completeLiveVolumeDetach(
	ctx context.Context, controller volumeDetachmentController, observed jailersvc.VMVolumeObservation,
) error {
	detachErr := controller.DetachVolume(ctx, observed)
	projectionCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveVolumeProjectionTimeout)
	defer cancel()
	err := op.Repos.Volume.DetachConfiguredVolume(projectionCtx, observed.VMID, observed.VolumeID,
		func(ctx context.Context) error {
			fresh, err := observeVolumeGeneration(
				ctx, controller, observed.VMID, observed.VolumeID, observed.LaunchGeneration,
			)
			if err != nil {
				return errs.WrapMsg(errs.CodeVolumeError,
					"VMM detach outcome is unconfirmed; retry the same detach", err,
					errs.WithClass(errs.ClassRetryable), errs.WithEntity(observed.VolumeID))
			}
			if fresh.Attached {
				return errs.New(errs.CodeVolumeError,
					"VMM volume is attached; retry the same detach",
					errs.WithClass(errs.ClassRetryable), errs.WithEntity(observed.VolumeID))
			}
			return nil
		})
	if err != nil {
		return errors.Join(err, detachErr)
	}
	if detachErr != nil {
		return errs.WrapMsg(errs.CodeVolumeError,
			"VMM volume is detached but detach acknowledgment failed; retry the same detach", detachErr,
			errs.WithClass(errs.ClassRetryable), errs.WithEntity(observed.VolumeID))
	}
	return nil
}
