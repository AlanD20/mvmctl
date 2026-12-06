// Package api provides the public orchestration layer for all operations.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mvmctl/internal/infra"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/authorityfs"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/provisioner/guestfs"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

// CacheAPI defines the public interface for cache operations.
type CacheAPI interface {
	CacheCheckPrivileges(binary, operation string) error
	CacheSessionHasGroup() bool
	CacheInitAll(ctx context.Context, onProgress event.OnProgressCallback) (*results.CacheInitResult, error)
	CachePruneVMs(ctx context.Context, dryRun bool, includeAll bool) *errs.OperationResult
	CachePruneNetworks(ctx context.Context, dryRun bool, includeAll bool) ([]string, error)
	CachePruneImages(ctx context.Context, dryRun bool, includeAll bool) ([]string, error)
	CachePruneKernels(ctx context.Context, dryRun bool, includeAll bool) ([]string, error)
	CachePruneBinaries(ctx context.Context, dryRun bool, includeAll bool) ([]string, error)
	CachePruneMisc(ctx context.Context, dryRun bool) (map[string]any, error)
	CachePruneAll(ctx context.Context, dryRun bool, includeAll bool) (*model.PruneAllResult, error)
	CacheClean(ctx context.Context, dryRun bool) (*model.CleanResult, error)
}

// CacheCheckPrivileges checks if the current process has the required system privileges
// for destructive cache operations. Returns nil if OK, or an error describing what's missing.
func (op *Operation) CacheCheckPrivileges(binary, operation string) error {
	return system.CheckPrivileges(binary, operation)
}

// CacheSessionHasGroup returns true if the current process has the mvm group active.
func (op *Operation) CacheSessionHasGroup() bool {
	return system.SessionHasGroup()
}

// CacheInitAll initializes all cache directories.
func (op *Operation) CacheInitAll(
	ctx context.Context,
	onProgress event.OnProgressCallback,
) (*results.CacheInitResult, error) {
	cacheDir := op.CacheDir
	var created []string
	// Ensure DB schema exists before any DB writes (run migrations).
	if op.Connection != nil {
		if _, err := op.Connection.RunMigrationsCtx(ctx); err != nil {
			slog.Warn("Failed to run DB migrations during cache init", "error", err)
		}
	}
	// Core directories.
	// Use infra.Get*Dir() functions which create and return the canonical paths.
	dirFuncs := []func() string{
		infra.GetVmsDir,
		infra.GetImagesDir,
		infra.GetKernelsDir,
		infra.GetBinDir,
		infra.GetLogsDir,
		infra.GetKeysDir,
	}
	for _, fn := range dirFuncs {
		dir := fn()
		created = append(created, dir)
	}
	// Check whether guestfs was enabled by the user
	guestfsEnabled := false
	raw, err := op.ConfigGet(ctx, "settings", "guestfs_enabled")
	if err == nil {
		if b, ok := raw.(bool); ok {
			guestfsEnabled = b
		}
	}
	// libguestfs fixed appliance (heavy operation) — only when enabled
	var appliancePath string
	if guestfsEnabled {
		if onProgress != nil {
			onProgress(event.Progress{
				Phase:   "appliance",
				Status:  "running",
				Message: "Building libguestfs appliance...",
			})
		}
		appliancePath, _ = guestfs.BuildAppliance(ctx, cacheDir)
	}
	// Detected guestfs kernel)
	kernelPath, _, _ := guestfs.FindBestKernel(ctx)
	return &results.CacheInitResult{
		CacheDir:         cacheDir,
		Directories:      created,
		GuestfsAppliance: appliancePath,
		GuestfsKernel:    kernelPath,
	}, nil
}

// CachePruneVMs prunes VMs via VMOperation.Prune.
func (op *Operation) CachePruneVMs(ctx context.Context, dryRun bool, includeAll bool) *errs.OperationResult {
	ids, err := op.VMPrune(ctx, dryRun, includeAll)
	if err != nil {
		return &errs.OperationResult{
			Status:    "error",
			Code:      "cache.prune_failed",
			Message:   fmt.Sprintf("Failed to prune VMs: %v", err),
			Item:      ids,
			Exception: err,
		}
	}
	return &errs.OperationResult{
		Status: "success",
		Code:   "cache.pruned",
		Item:   ids,
	}
}

// CachePruneNetworks prunes networks via NetworkOperation.Prune.
func (op *Operation) CachePruneNetworks(ctx context.Context, dryRun bool, includeAll bool) ([]string, error) {
	return op.NetworkPrune(ctx, dryRun, includeAll)
}

// CachePruneImages prunes images via ImageOperation.Prune.
func (op *Operation) CachePruneImages(ctx context.Context, dryRun bool, includeAll bool) ([]string, error) {
	return op.ImagePrune(ctx, dryRun, includeAll)
}

// CachePruneKernels prunes kernels via KernelOperation.Prune.
func (op *Operation) CachePruneKernels(ctx context.Context, dryRun bool, includeAll bool) ([]string, error) {
	return op.KernelPrune(ctx, dryRun, includeAll)
}

// CachePruneBinaries prunes binaries via BinaryOperation.Prune.
func (op *Operation) CachePruneBinaries(ctx context.Context, dryRun bool, includeAll bool) ([]string, error) {
	return op.BinaryPrune(ctx, dryRun, includeAll)
}

// CachePruneMisc prunes miscellaneous cache items.
func (op *Operation) CachePruneMisc(ctx context.Context, dryRun bool) (map[string]any, error) {
	cache, err := authorityfs.OpenCacheCleanup(ctx, op.CacheDir)
	if err != nil {
		return nil, errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	if cache != nil {
		defer cache.Close()
	}
	return op.cachePruneMisc(ctx, dryRun, cache, true)
}

func (op *Operation) cachePruneMisc(
	ctx context.Context, dryRun bool, cache *authorityfs.CacheCleanup, pruneWarmPool bool,
) (map[string]any, error) {
	staleProvisionCleaned, err := op.Services.Cache.CleanStaleProvisionMounts(ctx, dryRun)
	if err != nil {
		return nil, err
	}
	var serviceBinariesCleaned, appliancePruned bool
	if cache != nil {
		serviceBinariesCleaned, appliancePruned, err = cache.PruneArtifacts(ctx, dryRun)
	}
	var warmPruned bool
	if err == nil && pruneWarmPool {
		warmPruned, err = op.Services.Cache.PruneWarmImages(ctx, dryRun)
	}
	result := map[string]any{
		"service_binaries":       serviceBinariesCleaned,
		"appliance":              appliancePruned,
		"warm_images":            warmPruned,
		"guestfs_state":          false,
		"stale_provision_mounts": staleProvisionCleaned,
	}
	if err != nil {
		return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	return result, nil
}

// CachePruneAll performs complete cache prune across all resource types.
// Returns *model.PruneAllResult
func (op *Operation) CachePruneAll(ctx context.Context, dryRun bool, includeAll bool) (*model.PruneAllResult, error) {
	return op.cachePruneAll(ctx, dryRun, includeAll, nil, nil)
}

func (op *Operation) cachePruneAll(
	ctx context.Context,
	dryRun bool,
	includeAll bool,
	cache *authorityfs.CacheCleanup,
	persistent *cachePersistentData,
) (*model.PruneAllResult, error) {
	// Detect running VMs (list all then check status)
	hadRunningVMs := false
	if op.Repos.VM != nil {
		vms, err := op.Repos.VM.ListAll(ctx)
		if err != nil {
			return nil, err
		}
		if err == nil {
			for _, v := range vms {
				if v.Status == model.VMStatusRunning || v.Status == model.VMStatusStarting {
					hadRunningVMs = true
					break
				}
			}
		}
	}
	// Prune each resource type — collect IDs from results.
	var prunedIDs []string
	var failedIDs []string
	var failures []results.CachePruneFailure
	var causes []error
	collect := func(resource string, ids []string, err error) {
		prunedIDs = append(prunedIDs, ids...)
		if err == nil {
			return
		}
		failure := results.CachePruneFailure{Resource: resource, Code: "cache.prune_failed",
			Class: errs.ClassInternal, Message: err.Error()}
		var de *errs.DomainError
		if errors.As(err, &de) {
			failure.Code, failure.Class, failure.Message = de.Code, de.Class, de.Message
			failure.Op, failure.Entity, failure.Details = de.Op, de.Entity, de.Details
			if de.Entity != "" {
				failedIDs = append(failedIDs, de.Entity)
			}
		}
		failures = append(failures, failure)
		causes = append(causes, err)
	}
	result := func() *model.PruneAllResult {
		return &model.PruneAllResult{PrunedIDs: prunedIDs, FailedIDs: failedIDs, HadRunningVMs: hadRunningVMs}
	}
	failed := func(message string) (*model.PruneAllResult, error) {
		return result(), errs.WrapMsg(errs.CodeCacheCleanFailed, message, errors.Join(causes...),
			errs.WithDetails(map[string]any{"failures": failures}))
	}
	vmIDs, err := op.VMPrune(ctx, dryRun, includeAll)
	collect("vm", vmIDs, err)
	if err != nil {
		return failed("VM prune failed before later cleanup")
	}
	var plannedSnapshots cacheSnapshotRetirements
	if persistent != nil {
		ids, err := op.retireCachePersistentData(ctx, persistent, dryRun)
		collect("persistent data", ids, err)
		if err != nil {
			return failed("snapshot or volume retirement failed before later cleanup")
		}
		if dryRun {
			// Project retirement of the exact snapshots selected before pruning. Later
			// reference lookups still see snapshots outside this inventory.
			plannedSnapshots = make(cacheSnapshotRetirements, len(persistent.snapshots))
			for _, snapshot := range persistent.snapshots {
				plannedSnapshots[snapshot.ID] = struct{}{}
			}
		}
	}
	for _, stage := range []struct {
		resource string
		prune    func(context.Context, bool, bool) ([]string, error)
	}{
		{"network", op.CachePruneNetworks},
		{"image", func(ctx context.Context, dryRun, includeAll bool) ([]string, error) {
			return op.imagePrune(ctx, dryRun, includeAll, plannedSnapshots)
		}},
		{"kernel", func(ctx context.Context, dryRun, includeAll bool) ([]string, error) {
			return op.kernelPrune(ctx, dryRun, includeAll, plannedSnapshots)
		}},
		{"binary", op.CachePruneBinaries},
	} {
		ids, err := stage.prune(ctx, dryRun, includeAll)
		collect(stage.resource, ids, err)
		if persistent != nil && err != nil {
			return failed("cache cleanup stopped after failed " + stage.resource + " removal")
		}
	}
	var miscMap map[string]any
	var miscErr error
	if cache == nil {
		miscMap, miscErr = op.CachePruneMisc(ctx, dryRun)
	} else {
		// Exact image retirement already cleaned the selected cache's warm files.
		miscMap, miscErr = op.cachePruneMisc(ctx, dryRun, cache, persistent == nil)
	}
	collect("misc", nil, miscErr)
	if miscMap != nil {
		if infra.IsTrue(miscMap["appliance"]) {
			prunedIDs = append(prunedIDs, "appliance")
		}
		if infra.IsTrue(miscMap["warm_images"]) {
			prunedIDs = append(prunedIDs, "warm_images")
		}
		if infra.IsTrue(miscMap["guestfs_state"]) {
			prunedIDs = append(prunedIDs, "guestfs_state")
		}
		if infra.IsTrue(miscMap["stale_provision_mounts"]) {
			prunedIDs = append(prunedIDs, "stale_provision_mounts")
		}
	}
	if len(causes) > 0 {
		return failed("one or more cache resources failed to prune")
	}
	return result(), nil
}

// CacheClean performs complete cache clean.
// Returns *model.CleanResult
func (op *Operation) CacheClean(ctx context.Context, dryRun bool) (*model.CleanResult, error) {
	cache, err := authorityfs.OpenCacheCleanup(ctx, op.CacheDir)
	if err != nil {
		return op.cacheCleanResult(nil), errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	if cache == nil {
		return op.cacheCleanResult(nil), nil
	}
	defer cache.Close()
	if err := cache.Preflight(ctx); err != nil {
		return op.cacheCleanResult(nil), errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	persistent, err := op.cachePersistentInventory(ctx)
	if err != nil {
		return op.cacheCleanResult(nil), err
	}
	pruneResult, err := op.cachePruneAll(ctx, dryRun, true, cache, persistent)
	if err != nil {
		return op.cacheCleanResult(pruneResult), err
	}
	return op.completeCacheClean(ctx, dryRun, pruneResult, cache, jailer.NewProtectedCacheClient())
}

type protectedCacheCleaner interface {
	Clean(context.Context, jailer.ProtectedCacheCleanRequest) (jailer.ProtectedCacheCleanResult, error)
}

// completeCacheClean runs after exact resource and network removal. The named receiver
// owns protected-parent retirement; ordinary removal never runs after a refused acknowledgement.
func (op *Operation) completeCacheClean(
	ctx context.Context,
	dryRun bool,
	pruneResult *model.PruneAllResult,
	cache *authorityfs.CacheCleanup,
	cleaner protectedCacheCleaner,
) (*model.CleanResult, error) {
	result := op.cacheCleanResult(pruneResult)
	if cache == nil {
		return result, nil
	}
	if dryRun {
		result.CacheDirPlanned = true
		return result, nil
	}
	if err := cache.Preflight(ctx); err != nil {
		return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	acknowledgement, err := cleaner.Clean(ctx, jailer.ProtectedCacheCleanRequest{CacheRoot: op.CacheDir})
	if err != nil {
		return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	if err := acknowledgement.Validate(); err != nil {
		return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	if err := cache.Remove(ctx, jailer.ProtectedCacheQuarantineDirectory); err != nil {
		return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	result.CacheDirRemoved = true
	return result, nil
}

func (op *Operation) cacheCleanResult(pruned *model.PruneAllResult) *model.CleanResult {
	result := &model.CleanResult{
		CacheDir: op.CacheDir,
		PruneResult: model.PruneAllResult{
			PrunedIDs: []string{},
			FailedIDs: []string{},
		},
	}
	if pruned != nil {
		result.PruneResult = *pruned
	}
	return result
}
