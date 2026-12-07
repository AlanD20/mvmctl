// Package api provides the public orchestration layer for all operations.
package api

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"mvmctl/internal/core/kernel"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/lib/version"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
	"slices"
	"strings"
	"time"
)

// KernelAPI defines the public interface for kernel operations.
type KernelAPI interface {
	KernelPrune(ctx context.Context, dryRun bool, includeAll bool) ([]string, error)
	KernelPull(
		ctx context.Context,
		input inputs.KernelPullInput,
		onProgress event.OnProgressCallback,
	) (*model.KernelItem, error)
	KernelImport(ctx context.Context, input inputs.KernelImportInput) (*model.KernelItem, error)
	KernelRemove(ctx context.Context, input inputs.KernelInput) *errs.BatchResult
	KernelList(
		ctx context.Context,
		remote bool,
		noCache bool,
		onProgress event.OnProgressCallback,
	) ([]*model.KernelItem, []model.VersionInfo, error)
	KernelGet(ctx context.Context, identifier string) (*model.KernelItem, error)
	KernelGetExact(ctx context.Context, id inputs.ExactResourceID) (*model.KernelItem, error)
	KernelInspect(ctx context.Context, identifier string) (*results.KernelInspect, error)
	KernelSetDefault(ctx context.Context, input inputs.KernelInput) error
}

// KernelPrune prunes unused kernels. With includeAll, referenced kernels are
// soft-deleted and keep their backing.
func (op *Operation) KernelPrune(ctx context.Context, dryRun bool, includeAll bool) ([]string, error) {
	return op.kernelPrune(ctx, dryRun, includeAll, nil)
}

func (op *Operation) kernelPrune(
	ctx context.Context, dryRun, includeAll bool, plannedSnapshots cacheSnapshotRetirements,
) ([]string, error) {
	allKernels, err := op.Repos.Kernel.ListAll(ctx)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeDatabaseError, fmt.Sprintf("Failed to list kernels: %v", err), err)
	}
	var defaultID string
	if !includeAll {
		defaultItem, err := op.Repos.Kernel.GetDefault(ctx)
		if err != nil {
			return nil, errs.WrapMsg(errs.CodeDatabaseError, fmt.Sprintf("Failed to read default kernel: %v", err), err)
		}
		if defaultItem != nil {
			defaultID = defaultItem.ID
		}
	}
	var removed []string
	var outcomes mutationOutcomes
	for _, item := range allKernels {
		if item.ID == defaultID {
			continue
		}
		if err := op.loadKernelRemovalReferences(ctx, item); err != nil {
			return removed, outcomes.failure(item.ID, results.MutationUnattempted, err)
		}
		retainedSnapshot := slices.ContainsFunc(item.Snapshots, func(snapshot *model.SnapshotItem) bool {
			return !plannedSnapshots.includes(snapshot)
		})
		if (len(item.VMs) > 0 || retainedSnapshot) && (!includeAll || item.DeletedAt != nil) {
			continue
		}
		if !dryRun {
			if err := ctx.Err(); err != nil {
				return removed, outcomes.failure(item.ID, results.MutationUnattempted, err)
			}
			result := op.removeKernel(ctx, item, includeAll)
			if result.IsError() {
				cause := operationFailure(result)
				effect := remoteMutationFailure(cause)
				if result.EffectAcknowledged {
					effect = results.MutationAcknowledged
				} else if result.Item == nil {
					effect = results.MutationUnattempted
				}
				return removed, outcomes.failure(item.ID, effect, cause)
			}
			outcomes.record(item.ID, results.MutationAcknowledged, nil)
		}
		removed = append(removed, item.ID)
	}
	return removed, nil
}

// KernelPull downloads or builds a kernel with full pipeline.
func (op *Operation) KernelPull(ctx context.Context, input inputs.KernelPullInput,
	onProgress event.OnProgressCallback) (*model.KernelItem, error) {
	kernelType := input.KernelType
	// Determine CI version:
	// For firecracker type, the user-specified version IS the CI version.
	// Otherwise, use the default binary's CI version.
	resolvedCIVersion := ""
	ciVersionFromInput := false
	if kernelType == "firecracker" && input.Version != "" {
		v := input.Version
		if !strings.HasPrefix(v, "v") && !strings.HasPrefix(v, "V") {
			v = "v" + v
		}
		resolvedCIVersion = v
		ciVersionFromInput = true
		slog.Debug("Using user-specified version as CI version for firecracker kernel", "ci_version", v)
	}
	if !ciVersionFromInput {
		var err error
		resolvedCIVersion, err = op.resolveCIVersion(ctx)
		if err != nil {
			return nil, errs.WrapMsg(errs.CodeKernelPullFailed, err.Error(), err)
		}
	}
	// Phase 1: Resolve version spec to concrete version.
	// Skip when CI version came from user input — kernel version is auto-discovered from S3.
	if !ciVersionFromInput {
		vs, err := version.ParseSpec(input.Version)
		if err == nil && vs.IsPartial() {
			arch := system.RuntimeArch()
			resolvedVersion, err := op.Services.Kernel.ResolveVersion(
				ctx,
				kernelType,
				input.Version,
				arch,
				resolvedCIVersion,
			)
			if err != nil {
				return nil, errs.WrapMsg(
					errs.CodeKernelPullFailed,
					fmt.Sprintf("Failed to resolve version '%s' for '%s': %v", input.Version, kernelType, err),
					err,
				)
			}
			input.Version = resolvedVersion
		}
	} else {
		// Clear the version so it doesn't get used as kernel version
		input.Version = ""
	}
	// Resolve through the Input pipeline
	resolved, err := input.Resolve(ctx, op.Services.Config)
	if err != nil {
		return nil, errs.WrapMsg(
			errs.CodeKernelPullFailed,
			fmt.Sprintf("Kernel pull input resolution failed: %v", err),
			err,
		)
	}
	// Resolve spec via KernelService
	specs, err := op.Services.Kernel.GetSpecsFor(nil, resolved.KernelType, resolved.Version)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeKernelPullFailed,
			fmt.Sprintf("Failed to get spec for '%s' version '%s': %v", resolved.KernelType, resolved.Version, err),
			err)
	}
	if len(specs) != 1 {
		return nil, errs.WrapMsg(
			errs.CodeKernelPullFailed,
			fmt.Sprintf(
				"Expected exactly one kernel spec for type='%s' version='%s', got %d",
				resolved.KernelType,
				resolved.Version,
				len(specs),
			),
			fmt.Errorf("unexpected spec count: %d", len(specs)),
		)
	}
	spec := specs[0]
	// Resolve features — expand wildcards, validate against spec
	resolvedFeatures, err := inputs.ResolveFeatures(resolved.Features, spec.Features)
	if err != nil {
		return nil, errs.WrapMsg(
			errs.CodeKernelPullFailed,
			fmt.Sprintf("Feature resolution failed: %v", err),
			err,
		)
	}
	resolved.Features = resolvedFeatures
	var fetchResult *model.KernelPullResult
	// --- Dispatch based on kernel type ---
	switch resolved.KernelType {
	case "firecracker":
		emitProgress(onProgress, "download", "running", "Downloading Firecracker kernel...")
		fetchResult, err = op.Services.Kernel.FetchFirecrackerKernel(
			ctx,
			spec,
			resolvedCIVersion,
			resolved.Arch,
			event.FormatProgress(onProgress),
		)
		if err != nil {
			return nil, errs.WrapMsg(
				errs.CodeKernelPullFailed,
				fmt.Sprintf("Firecracker kernel download failed: %v", err),
				err,
			)
		}
		emitProgress(onProgress, "download", "complete", "Firecracker kernel download complete.")
	case "official":
		emitProgress(onProgress, "build", "running", "Building kernel (this may take a while)...")
		var configPath *string
		if resolved.KernelConfig != nil && *resolved.KernelConfig != "" {
			configPath = resolved.KernelConfig
		}
		// Merge feature enforces from selected features.
		featureEnforces := make(map[string]string, len(resolved.Features))
		for _, name := range resolved.Features {
			if f, ok := spec.Features[name]; ok {
				maps.Copy(featureEnforces, f.Enforce)
			}
		}
		fetchResult, err = op.Services.Kernel.BuildOfficialKernel(ctx, spec, resolved.Arch,
			resolved.Jobs, resolved.KeepBuildDir, !resolved.CleanBuild, resolved.SkipChecksum,
			configPath, featureEnforces,
			event.FormatProgress(onProgress), onProgress)
		if err != nil {
			return nil, errs.WrapMsg(errs.CodeKernelPullFailed, fmt.Sprintf("Kernel build failed: %v", err), err)
		}
		emitProgress(onProgress, "build", "complete", "Kernel build complete.")
	default:
		return nil, errs.WrapMsg(
			errs.CodeKernelPullFailed,
			fmt.Sprintf("Unsupported kernel type: %s", resolved.KernelType),
			fmt.Errorf("unsupported kernel type: %s", resolved.KernelType),
		)
	}
	timestamp := time.Now().Format(time.RFC3339)
	// Preserve the established display metadata without allowing it to select a
	// managed filename. The on-disk basename is always the content-derived ID.
	displayName := fmt.Sprintf(kernel.KernelOutputPattern, spec.OutputName, fetchResult.Version, resolved.Arch)
	parsed := kernel.ParseFilename(displayName)
	// Create KernelItem
	kernelItem := &model.KernelItem{
		Name:      displayName,
		BaseName:  parsed.BaseName,
		Version:   fetchResult.Version,
		Arch:      resolved.Arch,
		Type:      resolved.KernelType,
		IsDefault: false,
		IsPresent: true,
		CreatedAt: timestamp,
		UpdatedAt: timestamp,
	}
	// Persist resolved feature list for official kernel builds only;
	// firecracker pulls and imports remain NULL.
	if resolved.KernelType == "official" && len(resolved.Features) > 0 {
		kernelItem.Features = db.StringSlice(resolved.Features)
	}
	kernelItem, err = op.Services.Kernel.PublishPulledKernel(ctx, fetchResult.Path, kernelItem, resolved.SetDefault)
	if err != nil {
		if domain := errs.AsDomainError(err); domain != nil && domain.Code == errs.CodeKernelImportFailed {
			return kernelItem, errs.WrapMsg(errs.CodeKernelPullFailed, domain.Message, err,
				errs.WithEntity(domain.Entity), errs.WithDetails(domain.Details))
		}
		return kernelItem, errs.WrapMsg(errs.CodeKernelPullFailed, "publish pulled kernel", err)
	}
	op.AuditLog.LogOperation("kernel.pull", map[string]any{
		"id": kernelItem.ID, "type": kernelItem.Type,
		"version": kernelItem.Version, "arch": kernelItem.Arch,
	}, "")
	return kernelItem, nil
}

// KernelImport imports a local vmlinux file as a kernel.
func (op *Operation) KernelImport(ctx context.Context, input inputs.KernelImportInput) (*model.KernelItem, error) {
	resolved, err := input.Resolve()
	if err != nil {
		return nil, errs.WrapMsg(
			errs.CodeKernelImportFailed,
			fmt.Sprintf("Kernel import input resolution failed: %v", err),
			err,
		)
	}
	kernelItem, err := op.Services.Kernel.ImportKernel(
		ctx,
		resolved.Name,
		resolved.Path,
		resolved.Version,
		resolved.Arch,
		resolved.SetDefault,
	)
	if err != nil {
		if domainErr := errs.AsDomainError(err); domainErr != nil && domainErr.Code == errs.CodeKernelImportFailed {
			return kernelItem, err
		}
		return kernelItem, errs.WrapMsg(errs.CodeKernelImportFailed, fmt.Sprintf("Kernel import failed: %v", err), err)
	}
	op.AuditLog.LogOperation("kernel.import", map[string]any{
		"name": kernelItem.Name, "version": kernelItem.Version, "arch": kernelItem.Arch,
	}, "")
	return kernelItem, nil
}

// KernelRemove removes kernels by identifiers.
func (op *Operation) KernelRemove(ctx context.Context, input inputs.KernelInput) *errs.BatchResult {
	kernels, err := input.Resolve(ctx, op.Repos.Kernel)
	if domain := errs.AsDomainError(err); input.Generation != 0 && domain != nil &&
		domain.Code == errs.CodeKernelNotFound {
		id := string(input.ExactID)
		kernels, err = []*model.KernelItem{{ID: id, Name: id}}, nil
	}
	if err != nil {
		return &errs.BatchResult{
			Items: []errs.OperationResult{
				{
					Status:    "error",
					Code:      string(errs.CodeKernelNotFound),
					Message:   fmt.Sprintf("Failed to resolve kernels: %v", err),
					Exception: err,
				},
			},
		}
	}
	items := make([]errs.OperationResult, 0, len(kernels))
	for _, item := range kernels {
		if err := op.loadKernelRemovalReferences(ctx, item); err != nil {
			items = append(items, errs.OperationResult{
				Status: "error", Code: string(errs.CodeDatabaseError), Message: err.Error(), Exception: err, Item: item,
			})
			continue
		}
		items = append(items, op.removeKernelGeneration(ctx, item, input.Force, input.Generation))
	}
	return &errs.BatchResult{Items: items}
}

func (op *Operation) loadKernelRemovalReferences(ctx context.Context, item *model.KernelItem) error {
	vms, err := op.Repos.VM.FindByKernelID(ctx, item.ID)
	if err != nil {
		return errs.WrapMsg(
			errs.CodeDatabaseError,
			fmt.Sprintf("Failed to read VM references for kernel %s: %v", item.Name, err),
			err,
			errs.WithEntity(item.ID),
		)
	}
	snapshots, err := op.Repos.Snapshot.FindByKernelID(ctx, item.ID)
	if err != nil {
		return errs.WrapMsg(
			errs.CodeDatabaseError,
			fmt.Sprintf("Failed to read snapshot references for kernel %s: %v", item.Name, err),
			err,
			errs.WithEntity(item.ID),
		)
	}
	item.VMs, item.Snapshots = vms, snapshots
	return nil
}

func (op *Operation) removeKernel(ctx context.Context, item *model.KernelItem, force bool) errs.OperationResult {
	return op.removeKernelGeneration(ctx, item, force, 0)
}

func (op *Operation) removeKernelGeneration(
	ctx context.Context, item *model.KernelItem, force bool, generation uint64,
) errs.OperationResult {
	if !force && (len(item.VMs) > 0 || len(item.Snapshots) > 0) {
		var refs []string
		if len(item.VMs) > 0 {
			refs = append(refs, fmt.Sprintf("%d VM(s)", len(item.VMs)))
		}
		if len(item.Snapshots) > 0 {
			refs = append(refs, fmt.Sprintf("%d snapshot(s)", len(item.Snapshots)))
		}
		return errs.OperationResult{
			Status:    "error",
			Code:      "kernel.in_use",
			Message:   fmt.Sprintf("Kernel '%s' is in use by %s", item.Name, strings.Join(refs, ", ")),
			Exception: fmt.Errorf("kernel in use by %s", strings.Join(refs, ", ")),
		}
	}
	var acknowledged bool
	var err error
	if generation == 0 {
		_, acknowledged, err = op.Services.Kernel.RemoveWithResult(ctx, item, force)
	} else {
		_, acknowledged, err = op.Services.Kernel.RemoveGeneration(ctx, item, generation)
	}
	if err != nil {
		return errs.OperationResult{
			Status:             "error",
			Code:               "kernel.remove_failed",
			Message:            fmt.Sprintf("Failed to remove kernel %s: %v", item.Name, err),
			Exception:          err,
			Item:               item,
			EffectAcknowledged: acknowledged,
		}
	}
	op.AuditLog.LogOperation("kernel.remove", map[string]any{
		"id": item.ID, "name": item.Name, "type": item.Type,
	}, "")
	return errs.OperationResult{
		Status:  "success",
		Code:    "kernel.removed",
		Message: fmt.Sprintf("Removed kernel %s", item.Name),
		Item:    item,
	}
}

// KernelList returns locally cached or remote kernel listing.
// When remote=false, returns ([]*model.KernelItem, nil, error).
// When remote=true, returns (nil, []model.VersionInfo, error).
func (op *Operation) KernelList(
	ctx context.Context,
	remote bool,
	noCache bool,
	onProgress event.OnProgressCallback,
) ([]*model.KernelItem, []model.VersionInfo, error) {
	if remote {
		emitProgress(onProgress, "listing", "running", "Fetching remote kernel versions...")
		specs, err := op.Services.Kernel.LoadSpecs()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load kernel specs: %w", err)
		}
		allSpecs := make([]*model.KernelSpec, 0, len(specs))
		for _, spec := range specs {
			allSpecs = append(allSpecs, spec)
		}
		cacheTTL := 0
		if !noCache {
			cacheTTL, _ = op.Services.Config.GetInt(ctx, "defaults.kernel", "remote_list_cache_ttl")
		}
		resolvedCIVersion, err := op.resolveCIVersion(ctx)
		if err != nil {
			return nil, nil, err
		}
		remoteListLimit, _ := op.Services.Config.GetInt(ctx, "defaults.kernel", "remote_list_limit")
		versionMap := op.Services.Kernel.ListRemoteVersions(
			ctx,
			allSpecs,
			system.RuntimeArch(),
			resolvedCIVersion,
			cacheTTL,
			remoteListLimit,
		)
		flattened := make([]model.VersionInfo, 0)
		for _, versions := range versionMap {
			flattened = append(flattened, versions...)
		}
		local, _ := op.Repos.Kernel.ListAll(ctx)
		localSet := make(map[string]bool, len(local))
		for _, l := range local {
			localSet[l.Version] = true
		}
		for i := range flattened {
			if localSet[flattened[i].Version] {
				flattened[i].IsPresent = true
			}
		}
		emitProgress(onProgress, "listing", "complete", fmt.Sprintf("Found %d remote kernel(s)", len(flattened)))
		return nil, flattened, nil
	}
	items, err := op.Services.Kernel.List(ctx)
	return items, nil, err
}

// KernelGet returns a single kernel by identifier.
func (op *Operation) KernelGet(ctx context.Context, identifier string) (*model.KernelItem, error) {
	kernelInput := inputs.KernelInput{
		Identifiers: []string{identifier},
	}
	kernels, err := kernelInput.Resolve(ctx, op.Repos.Kernel)
	if err != nil {
		return nil, fmt.Errorf("kernel not found %q: %w", identifier, err)
	}
	if len(kernels) != 1 {
		return nil, fmt.Errorf("expected exactly one kernel, got %d", len(kernels))
	}
	return kernels[0], nil
}

// KernelGetExact looks up a saved kernel by repository equality.
func (op *Operation) KernelGetExact(ctx context.Context, id inputs.ExactResourceID) (*model.KernelItem, error) {
	input := inputs.KernelInput{ExactID: id}
	items, err := input.Resolve(ctx, op.Repos.Kernel)
	if err != nil {
		return nil, err
	}
	return items[0], nil
}

// KernelInspect returns detailed kernel information.
func (op *Operation) KernelInspect(ctx context.Context, identifier string) (*results.KernelInspect, error) {
	k, err := op.KernelGet(ctx, identifier)
	if err != nil {
		return nil, err
	}
	return &results.KernelInspect{
		Kernel: results.KernelItemInfo{
			ID: k.ID, Name: k.Name, BaseName: k.BaseName,
			Version: k.Version, Arch: k.Arch, Type: k.Type,
			IsDefault: k.IsDefault, IsPresent: k.IsPresent,
			Features: k.Features,
		},
		Storage: results.KernelStorageInfo{Path: k.Path},
		Timestamps: results.KernelTimestampsInfo{
			CreatedAt: k.CreatedAt, UpdatedAt: k.UpdatedAt,
		},
	}, nil
}

// KernelSetDefault sets a kernel as default.
func (op *Operation) KernelSetDefault(ctx context.Context, input inputs.KernelInput) error {
	kernels, err := input.Resolve(ctx, op.Repos.Kernel)
	if err != nil {
		return err
	}
	if len(kernels) != 1 {
		return errs.New(errs.CodeValidationFailed, "default selection requires exactly one kernel")
	}
	kItem := kernels[0]
	ctrl := kernel.NewController(kItem, op.Repos.Kernel)
	if err := ctrl.SetDefault(ctx); err != nil {
		if errs.IsNotFound(err) {
			return err
		}
		return errs.WrapMsg(errs.CodeKernelDefaultSetFailed, fmt.Sprintf("Failed to set default kernel: %v", err), err)
	}
	op.AuditLog.LogOperation("kernel.set_default", map[string]any{"name": kItem.Name}, "")
	return nil
}
