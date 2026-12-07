package api

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/infra"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/validators"
	jailersvc "mvmctl/internal/service/jailer"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

// SnapshotAPI defines the public interface for snapshot operations.
type SnapshotAPI interface {
	SnapshotCreate(
		ctx context.Context,
		input inputs.SnapshotCreateInput,
		onProgress event.OnProgressCallback,
	) (*model.SnapshotItem, error)
	SnapshotList(ctx context.Context) []*model.SnapshotItem
	SnapshotInspect(ctx context.Context, input inputs.SnapshotInput) (*results.SnapshotInspect, error)
	SnapshotRestore(ctx context.Context, input inputs.SnapshotRestoreInput) ([]*model.VMItem, error)
	SnapshotRemove(ctx context.Context, input inputs.SnapshotInput) *errs.BatchResult
}

// --- SnapshotCreate ---

// SnapshotCreate creates a snapshot from a running VM.
func (op *Operation) SnapshotCreate(
	ctx context.Context,
	input inputs.SnapshotCreateInput,
	onProgress event.OnProgressCallback,
) (*model.SnapshotItem, error) {
	if err := input.Validate(); err != nil {
		return nil, errs.WrapMsg(errs.CodeSnapshotCreateFailed, "invalid snapshot create request", err)
	}
	vmItem, err := input.Resolve(ctx, op.Repos.VM)
	if err != nil {
		return nil, err
	}
	sourceVsock, err := op.Repos.Vsock.GetByVMID(ctx, vmItem.ID)
	if err != nil {
		return nil, err
	}
	if sourceVsock != nil {
		if err := validators.VMExecVsockPort(sourceVsock.Port); err != nil {
			return nil, errs.Wrap(errs.CodeSnapshotCreateFailed,
				fmt.Errorf("snapshot source ordinary exec port: %w", err))
		}
	}
	createdAt := infra.Now()
	snapshotID := crypto.SnapshotID(vmItem.ID, createdAt)
	// The root capture can outlive an interrupted caller. Publish its full lookup
	// identity before the root effect so the operator can inspect or remove it.
	emitProgress(onProgress, "snapshot_intent", "running", "Snapshot request ID: "+snapshotID)
	emitProgress(onProgress, "snapshot", "running", "Capturing trusted VM state and protected disks...")
	capture, err := vm.NewController(vmItem, op.Repos.VM).SnapshotCreate(ctx, model.SnapshotCreateConfig{
		CacheRoot: op.CacheDir, SnapshotID: snapshotID, PauseOnly: input.Pause,
	})
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeSnapshotCreateFailed, "trusted snapshot capture failed", err)
	}
	name := vmItem.Name + "-" + createdAt
	if input.Name != nil && *input.Name != "" {
		name = *input.Name
	}
	directory := filepath.Join(op.CacheDir, ".mvm-protected", "snapshots", snapshotID)
	item := &model.SnapshotItem{
		ID:           snapshotID,
		Name:         name,
		SourceVMID:   capture.SourceVMID,
		SourceVMName: vmItem.Name,
		SnapshotDir:  directory,
		RootfsFile:   filepath.Join(directory, "rootfs.img"),
		KernelID:     capture.KernelID,
		ImageID:      vmItem.ImageID,
		BinaryID: crypto.BinaryReleaseID(
			"firecracker",
			capture.ReleaseArchitecture,
			capture.ReleaseVersion,
			capture.FirecrackerSHA256,
		),
		NetworkID:   capture.NetworkID,
		VCPUCount:   capture.VCPUCount,
		MemSizeMiB:  capture.MemSizeMiB,
		DiskSizeMiB: int(capture.RootfsBytes >> 20),
		SSHKeys:     vmItem.SSHKeys,
		SSHUser:     vmItem.SSHUser,
		CreatedAt:   createdAt,
		UpdatedAt:   createdAt,
	}
	if capture.Mode == "full" {
		item.MemoryFile = filepath.Join(directory, "memory")
		item.StateFile = filepath.Join(directory, "vmstate")
	}
	item.ExtraConfig = &model.SnapshotExtraConfig{PCIEnabled: capture.PCIEnabled, NestedVirt: capture.NestedVirt,
		BootArgs: capture.BootArgs, CPUConfig: capture.CPUConfig, CgroupLimits: capture.CgroupLimits,
		EnableLogging: capture.Logging, EnableMetrics: capture.Metrics, LogLevel: capture.LogLevel}
	if sourceVsock != nil && capture.VsockCID != nil && sourceVsock.GuestCID == int(*capture.VsockCID) {
		item.ExtraConfig.VsockCID = sourceVsock.GuestCID
		item.ExtraConfig.VsockPort = sourceVsock.Port
		item.ExtraConfig.VsockToken = sourceVsock.Token
	}
	// Root publication is already committed. A local database failure must not destroy
	// the only durable capture; the exact snapshot ID remains available for recovery.
	if err := op.Repos.Snapshot.Upsert(ctx, item); err != nil {
		return item, errs.WrapMsg(errs.CodeSnapshotCreateFailed,
			"snapshot "+snapshotID+" was captured but its local projection could not be stored", err)
	}
	op.AuditLog.LogOperation("snapshot.create", map[string]any{
		"snapshot_id": snapshotID, "source_vm": vmItem.Name, "name": name,
	}, "")
	emitProgress(onProgress, "complete", "complete", "Snapshot created: "+snapshotID)
	return item, nil
}

// --- SnapshotRestore ---

// SnapshotRestore restores one or more VMs from a snapshot.
func (op *Operation) SnapshotRestore(
	ctx context.Context,
	input inputs.SnapshotRestoreInput,
) (items []*model.VMItem, restoreErr error) {
	if err := input.Validate(); err != nil {
		return nil, errs.WrapMsg(errs.CodeSnapshotRestoreFailed, "invalid snapshot restore request", err)
	}
	if input.Count != 1 {
		return nil, errs.New(
			errs.CodeSnapshotRestoreFailed,
			"snapshot restore currently accepts exactly one target VM per invocation",
		)
	}
	snapshot, snapshotErr := input.ResolveSnapshot(ctx, op.Repos.Snapshot)
	if snapshotErr != nil &&
		(!errs.IsNotFound(snapshotErr) || inputs.ValidateManagedSnapshotID(input.SnapshotID) != nil) {
		return nil, snapshotErr
	}
	snapshotID := input.SnapshotID
	if snapshot != nil {
		snapshotID = snapshot.ID
		if snapshot.ExtraConfig != nil {
			if err := validators.VMExecVsockPort(snapshot.ExtraConfig.VsockPort); err != nil {
				return nil, errs.Wrap(
					errs.CodeSnapshotRestoreFailed,
					fmt.Errorf("captured ordinary exec port: %w", err),
				)
			}
		}
	}
	existing, err := op.Repos.VM.GetByName(ctx, input.Name)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.PID != 0 || existing.ProcessStartTime != nil || len(existing.VolumeIDs) != 0 ||
			(existing.Status != model.VMStatusStarting && existing.Status != model.VMStatusRunning) {
			return nil, errs.AlreadyExists(errs.CodeVMAlreadyExists, input.Name)
		}
		return op.recoverSnapshotRestore(ctx, input, existing, snapshotID)
	}
	if snapshotErr != nil {
		return nil, snapshotErr
	}
	projection, err := jailersvc.NewVMSnapshotClient().
		InspectForRestore(ctx, jailersvc.VMSnapshotRequest{CacheRoot: op.CacheDir, SnapshotID: snapshot.ID})
	if err != nil {
		return nil, err
	}
	if err := projection.CgroupLimits.Validate(); err != nil {
		return nil, errs.Wrap(errs.CodeSnapshotRestoreFailed, err)
	}
	if err := op.checkSnapshotRestoreNetwork(
		ctx,
		input,
		projection.NetworkPlacement,
		projection.NetworkID,
	); err != nil {
		return nil, err
	}
	created := infra.Now()
	// A fresh attempt must never share an ID with a restore that may already
	// have committed at root, even when both start within the same second.
	vmID := crypto.VMID(input.Name, created+":"+crypto.UUIDV4())
	directory := filepath.Join(op.CacheDir, "vms", vmID)
	leaseAcquired := false
	if projection.NetworkPlacement == model.VMNetworkPlacementManaged {
		// CRITICAL: A managed guest keeps its captured endpoint. Reserve that exact
		// address before publishing a VM record or asking root to restore it.
		lease, err := op.Repos.Lease.Acquire(ctx, projection.NetworkID, projection.GuestIPv4, &vmID)
		if err != nil {
			// Acquire may have inserted the row before its readback failed. Root has
			// not been called, so releasing only this new VM's lease is safe.
			cleanupErr := op.Repos.Lease.ReleaseByVM(context.WithoutCancel(ctx), vmID)
			return nil, errs.WrapMsg(errs.CodeSnapshotRestoreFailed,
				"reserve captured IP for restored VM "+vmID, errors.Join(err, cleanupErr))
		}
		if lease == nil || lease.VMID == nil || *lease.VMID != vmID {
			return nil, errs.New(errs.CodeSnapshotRestoreFailed,
				"captured IP "+projection.GuestIPv4+" is already leased on network "+projection.NetworkID)
		}
		leaseAcquired = true
	}
	var item *model.VMItem
	var directoryCreated, vmRecordAttempted, vsockRecordAttempted, rootAttempted, rootNoCommit bool
	defer func() {
		if restoreErr == nil || (rootAttempted && !rootNoCommit) {
			return
		}
		// CRITICAL: Once root restore is attempted its outcome can be unknown.
		// This cleanup runs only while root cannot own the captured endpoint.
		cleanupCtx := context.WithoutCancel(ctx)
		var cleanupErr error
		if vsockRecordAttempted {
			cleanupErr = op.Repos.Vsock.DeleteByVMID(cleanupCtx, vmID)
		}
		if cleanupErr == nil && leaseAcquired {
			cleanupErr = op.Repos.Lease.ReleaseByVM(cleanupCtx, vmID)
		}
		if cleanupErr == nil && directoryCreated {
			cleanupErr = os.Remove(directory)
		}
		if cleanupErr == nil && vmRecordAttempted {
			cleanupErr = op.Repos.VM.Delete(cleanupCtx, vmID)
		}
		if cleanupErr != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("clean up restored VM %s: %w", vmID, cleanupErr))
			if vmRecordAttempted {
				items = []*model.VMItem{item}
			}
			return
		}
		items = nil
	}()
	if err := os.Mkdir(directory, 0755); err != nil {
		return nil, errs.WrapMsg(errs.CodeSnapshotRestoreFailed, "create restored VM bookkeeping directory", err)
	}
	directoryCreated = true
	item = &model.VMItem{
		ID:               vmID,
		Name:             input.Name,
		Status:           model.VMStatusStarting,
		IPv4:             projection.GuestIPv4,
		MAC:              projection.GuestMAC,
		NetworkPlacement: projection.NetworkPlacement,
		NetworkID:        model.VMNetworkID(projection.NetworkID),
		KernelID:         projection.KernelID,
		ImageID:          snapshot.ImageID,
		BinaryID: crypto.BinaryReleaseID(
			"firecracker",
			projection.ReleaseArchitecture,
			projection.ReleaseVersion,
			projection.FirecrackerSHA256,
		),
		JailerBinaryID: crypto.BinaryReleaseID(
			"jailer",
			projection.ReleaseArchitecture,
			projection.ReleaseVersion,
			projection.JailerSHA256,
		),
		VCPUCount:  projection.VCPUCount,
		MemSizeMiB: projection.MemSizeMiB,
		DiskSizeMiB: int(
			projection.RootfsBytes >> 20,
		),
		RootfsPath:   filepath.Join(directory, "rootfs.img"),
		RootfsSuffix: ".img",
		ConfigPath: filepath.Join(
			directory,
			infra.VMFirecrackerConfigFilename,
		),
		PCIEnabled:    projection.PCIEnabled,
		NestedVirt:    projection.NestedVirt,
		CgroupLimits:  projection.CgroupLimits,
		CPUConfig:     projection.CPUConfig,
		BootArgs:      projection.BootArgs,
		EnableLogging: projection.Logging,
		EnableMetrics: projection.Metrics,
		LogLevel:      projection.LogLevel,
		SSHKeys:       snapshot.SSHKeys,
		SSHUser:       snapshot.SSHUser,
		CreatedAt:     created,
		UpdatedAt:     created,
	}
	if projection.CloudInit {
		item.CloudInitMode = string(model.CloudInitModeISO)
	}
	if err := op.Repos.VM.Create(ctx, item); err != nil {
		return nil, err
	}
	vmRecordAttempted = true
	if projection.VsockCID != nil && snapshot.ExtraConfig != nil &&
		snapshot.ExtraConfig.VsockCID == int(*projection.VsockCID) {
		vsockRecordAttempted = true
		if err := op.Repos.Vsock.Upsert(
			ctx,
			&model.VsockConfigItem{ID: crypto.UUIDV4(), VmID: vmID, GuestCID: int(*projection.VsockCID),
				Port: snapshot.ExtraConfig.VsockPort, Token: snapshot.ExtraConfig.VsockToken},
		); err != nil {
			return nil, err
		}
	}
	rootAttempted = true
	completed := *item
	restored, err := vm.NewController(&completed, op.Repos.VM).SnapshotRestore(ctx, model.SnapshotRestoreConfig{
		CacheRoot: op.CacheDir, SnapshotID: snapshot.ID, Resume: input.Resume,
	})
	if err != nil {
		// Only a fully decoded root response can prove this attempt did not
		// publish VM authority. Transport failures and incomplete cleanup keep
		// the local identity for explicit recovery.
		domainErr := errs.AsDomainError(err)
		if domainErr != nil && domainErr.Entity == vmID &&
			domainErr.Details[jailersvc.SnapshotRestoreNoCommitDetail] == true {
			rootNoCommit = true
			return nil, errs.WrapMsg(errs.CodeSnapshotRestoreFailed,
				"restore did not launch VM "+vmID, err)
		}
		if domainErr != nil && domainErr.Entity == vmID &&
			domainErr.Details[jailersvc.SnapshotRestoreConfirmedDetail] == true {
			return []*model.VMItem{item}, err
		}
		// Preserve both local identity and root recovery evidence. A failed transport
		// does not authorize deleting a VM that may already have consumed memory.
		failure := errs.WrapMsg(errs.CodeSnapshotRestoreFailed,
			"restore outcome requires inspection of VM "+vmID, err)
		receipt := jailersvc.LaunchReceiptFromError(err, vmID)
		return []*model.VMItem{item}, jailersvc.WithLaunchFailureReceipt(failure, receipt)
	}
	return op.completeSnapshotRestore(ctx, item, &completed, restored)
}

func (op *Operation) checkSnapshotRestoreNetwork(
	ctx context.Context,
	input inputs.SnapshotRestoreInput,
	placement model.VMNetworkPlacement,
	networkID string,
) error {
	if input.Network == nil || *input.Network == "" {
		return nil
	}
	if placement != model.VMNetworkPlacementManaged {
		return errs.New(errs.CodeSnapshotRestoreFailed, "a networkless snapshot cannot restore onto a managed network")
	}
	selected, err := input.ResolveNetwork(ctx, op.Repos.Network)
	if err != nil {
		return err
	}
	if selected == nil || selected.ID != networkID {
		return errs.New(
			errs.CodeSnapshotRestoreFailed,
			"snapshot restore cannot replace the captured network, IP, or MAC",
		)
	}
	return nil
}

func (op *Operation) recoverSnapshotRestore(
	ctx context.Context,
	input inputs.SnapshotRestoreInput,
	item *model.VMItem,
	snapshotID string,
) ([]*model.VMItem, error) {
	// A disk-only capture may have been removed after root finished the restore.
	// Its full ID can still select the exact completed result from target authority.
	if err := op.checkSnapshotRestoreNetwork(ctx, input, item.NetworkPlacement, string(item.NetworkID)); err != nil {
		return nil, err
	}
	completed := *item
	restored, err := vm.NewController(&completed, op.Repos.VM).RecoverSnapshotRestore(
		ctx, model.SnapshotRestoreConfig{CacheRoot: op.CacheDir, SnapshotID: snapshotID, Resume: input.Resume},
	)
	if err != nil {
		return []*model.VMItem{item}, errs.WrapMsg(errs.CodeSnapshotRestoreFailed,
			"could not complete the requested restore projection for VM "+item.ID, err, errs.WithEntity(item.ID))
	}
	return op.completeSnapshotRestore(ctx, item, &completed, restored)
}

func (op *Operation) completeSnapshotRestore(
	ctx context.Context,
	staged, completed *model.VMItem,
	restored model.SnapshotRestoreResult,
) ([]*model.VMItem, error) {
	receipt := jailersvc.VMLaunchResult{VMID: restored.VMID, LaunchGeneration: restored.LaunchGeneration,
		PID: restored.PID, StartTimeTicks: restored.StartTimeTicks}
	projectionFailure := func(err error) ([]*model.VMItem, error) {
		failure := errs.WrapMsg(
			errs.CodeSnapshotRestoreFailed,
			"snapshot restored at root. Local projection failed for VM "+staged.ID+". Retry the same restore to recover",
			err,
			errs.WithEntity(staged.ID),
			errs.WithDetails(map[string]any{jailersvc.SnapshotRestoreConfirmedDetail: true, "projection_failed": true}),
		)
		return []*model.VMItem{staged}, jailersvc.WithLaunchFailureReceipt(failure, receipt)
	}
	if staged.NetworkPlacement != completed.NetworkPlacement || staged.NetworkID != completed.NetworkID ||
		staged.IPv4 != completed.IPv4 || staged.MAC != completed.MAC {
		return projectionFailure(
			errs.New(errs.CodeSnapshotRestoreFailed, "captured endpoint differs from the staged lease"),
		)
	}
	clones := make([]model.VolumeItem, 0, len(restored.Volumes))
	for _, volume := range restored.Volumes {
		name, err := snapshotRestoreCloneName(volume.ID)
		if err != nil {
			return projectionFailure(err)
		}
		clones = append(clones, model.VolumeItem{
			ID:         volume.ID,
			Name:       name,
			SizeBytes:  int64(volume.Bytes),
			Format:     model.VolumeFormatRaw,
			Path:       filepath.Join(op.CacheDir, "volumes", volume.ID+".raw"),
			Status:     model.VolumeStatusAttached,
			VMID:       &completed.ID,
			IsReadOnly: volume.ReadOnly,
			CacheType:  volume.CacheType,
			CreatedAt:  staged.CreatedAt,
			UpdatedAt:  staged.CreatedAt,
		})
	}
	if err := op.Repos.VM.RecordSnapshotRestore(ctx, completed, clones, verifyVMLaunchProjection(receipt)); err != nil {
		return projectionFailure(err)
	}
	op.AuditLog.LogOperation("snapshot.restore", map[string]any{
		"snapshot_id": restored.Configuration.SnapshotID, "vm_id": staged.ID,
	}, "")
	return []*model.VMItem{completed}, nil
}

// The backing ID already includes the exact restore target, capture and guest
// drive identity. Encode every bit while staying within the volume-name limit.
func snapshotRestoreCloneName(id string) (string, error) {
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != 32 {
		return "", errs.WrapMsg(errs.CodeSnapshotRestoreFailed, "restored clone identity is invalid", err)
	}
	return "restored-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)), nil
}

// --- SnapshotList ---

// SnapshotList returns all snapshots.
// Never returns an error (matches VMList pattern) — empty slice on failure.
func (op *Operation) SnapshotList(ctx context.Context) []*model.SnapshotItem {
	items, err := op.Repos.Snapshot.ListAll(ctx)
	if err != nil {
		slog.Error("failed to list snapshots", "error", err)
		return []*model.SnapshotItem{}
	}
	if len(items) > 0 {
		// best-effort enrichment for display purposes
		_ = op.Enr.EnrichSnapshot(ctx, items, "image", "kernel", "network", "binary")
	}
	return items
}

// --- SnapshotInspect ---

// SnapshotInspect returns detailed information about a single snapshot.
func (op *Operation) SnapshotInspect(
	ctx context.Context,
	input inputs.SnapshotInput,
) (*results.SnapshotInspect, error) {
	snaps, err := input.Resolve(ctx, op.Repos.Snapshot)
	if err != nil {
		if len(input.Identifiers) != 1 {
			return nil, err
		}
		if identityErr := inputs.ValidateManagedSnapshotID(input.Identifiers[0]); identityErr != nil {
			return nil, err
		}
		projection, rootErr := jailersvc.NewVMSnapshotClient().Inspect(ctx, jailersvc.VMSnapshotRequest{
			CacheRoot: op.CacheDir, SnapshotID: input.Identifiers[0],
		})
		if rootErr != nil {
			return nil, rootErr
		}
		snaps = []*model.SnapshotItem{{ID: projection.SnapshotID, Name: projection.SnapshotID,
			SourceVMID: projection.SourceVMID, VCPUCount: projection.VCPUCount, MemSizeMiB: projection.MemSizeMiB,
			DiskSizeMiB: int(projection.RootfsBytes >> 20), NetworkID: projection.NetworkID}}
	}
	if len(snaps) != 1 {
		return nil, fmt.Errorf("expected exactly one snapshot identifier")
	}
	snap := snaps[0]
	// best-effort enrichment for display purposes
	_ = op.Enr.EnrichSnapshot(ctx, []*model.SnapshotItem{snap}, "image", "kernel", "network", "binary")

	return &results.SnapshotInspect{
		Snapshot: results.SnapshotItemInfo{
			ID:           snap.ID,
			Name:         snap.Name,
			SourceVMID:   snap.SourceVMID,
			SourceVMName: snap.SourceVMName,
			BaseDir:      snap.SnapshotDir,
			CreatedAt:    snap.CreatedAt,
		},
		Assets: results.SnapshotAssetsInfo{
			Image:   snap.Image,
			Kernel:  snap.Kernel,
			Network: snap.Network,
			Binary:  snap.Binary,
		},
		Resources: results.SnapshotResourcesInfo{
			VCPU: snap.VCPUCount,
			Mem:  snap.MemSizeMiB,
			Disk: snap.DiskSizeMiB,
		},
	}, nil
}

// --- SnapshotRemove ---

// SnapshotRemove resolves the complete scope before removing any protected snapshot.
func (op *Operation) SnapshotRemove(ctx context.Context, input inputs.SnapshotInput) *errs.BatchResult {
	snapshots, err := input.ResolveForRemove(ctx, op.Repos.Snapshot)
	if err != nil {
		return &errs.BatchResult{
			Items: []errs.OperationResult{
				{Status: "error", Code: string(errs.CodeSnapshotRemoveFailed), Message: err.Error()},
			},
		}
	}

	results := make([]errs.OperationResult, 0, len(snapshots))

	for _, snap := range snapshots {
		if err := op.removeResolvedSnapshot(ctx, snap); err != nil {
			results = append(results, errs.OperationResult{
				Status:    "error",
				Code:      string(errs.CodeSnapshotRemoveFailed),
				Item:      snap,
				Message:   err.Error(),
				Exception: err,
			})
			continue
		}
		results = append(results, errs.OperationResult{
			Status: "success", Code: "snapshot.removed",
			Item: snap, Message: fmt.Sprintf("removed snapshot: %s", snap.Name),
		})
	}
	return &errs.BatchResult{Items: results}
}

func (op *Operation) removeResolvedSnapshot(ctx context.Context, snap *model.SnapshotItem) error {
	if _, err := jailersvc.NewVMSnapshotClient().Remove(ctx, jailersvc.VMSnapshotRequest{
		CacheRoot: op.CacheDir, SnapshotID: snap.ID,
	}); err != nil {
		return errs.WrapMsg(errs.CodeSnapshotRemoveFailed, "protected snapshot removal failed", err)
	}
	if err := op.Repos.Snapshot.Delete(ctx, snap.ID); err != nil {
		return errs.WrapMsg(errs.CodeSnapshotRemoveFailed, "failed to delete snapshot record", err)
	}
	op.AuditLog.LogOperation("snapshot.remove", map[string]any{"snapshot_id": snap.ID, "name": snap.Name}, "")
	return nil
}
