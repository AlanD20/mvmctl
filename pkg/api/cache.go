// Package api provides the public orchestration layer for all operations.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mvmctl/internal/infra"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/provisioner/guestfs"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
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
	staleProvisionCleaned, err := op.Services.Cache.CleanStaleProvisionMounts(ctx, dryRun)
	if err != nil {
		return nil, err
	}
	binDir := infra.GetBinDir()
	serviceBinariesCleaned := false
	if _, err := os.Stat(binDir); err == nil && !dryRun {
		if err := os.RemoveAll(binDir); err != nil {
			return nil, errs.WrapMsg(errs.CodeCacheCleanFailed, "remove cached service binaries", err)
		}
		serviceBinariesCleaned = true
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errs.WrapMsg(errs.CodeCacheCleanFailed, "inspect cached service binaries", err)
	}
	appliancePruned := guestfs.PruneAppliance(op.CacheDir, dryRun)
	warmPruned := op.Services.Cache.PruneWarmImages(ctx, dryRun)
	result := map[string]any{
		"service_binaries":       serviceBinariesCleaned,
		"appliance":              appliancePruned,
		"warm_images":            warmPruned,
		"guestfs_state":          false,
		"stale_provision_mounts": staleProvisionCleaned,
	}
	return result, nil
}

// CachePruneAll performs complete cache prune across all resource types.
// Returns *model.PruneAllResult
func (op *Operation) CachePruneAll(ctx context.Context, dryRun bool, includeAll bool) (*model.PruneAllResult, error) {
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
	vmIDs, err := op.VMPrune(ctx, dryRun, includeAll)
	collect("vm", vmIDs, err)
	if err != nil {
		result := &model.PruneAllResult{PrunedIDs: prunedIDs, FailedIDs: failedIDs, HadRunningVMs: hadRunningVMs}
		return result, errs.WrapMsg(errs.CodeCacheCleanFailed, "VM prune failed; later resources were not pruned",
			err, errs.WithDetails(map[string]any{"failures": failures}))
	}
	netIDs, err := op.CachePruneNetworks(ctx, dryRun, includeAll)
	collect("network", netIDs, err)
	imgIDs, err := op.CachePruneImages(ctx, dryRun, includeAll)
	collect("image", imgIDs, err)
	kernelIDs, err := op.CachePruneKernels(ctx, dryRun, includeAll)
	collect("kernel", kernelIDs, err)
	binIDs, err := op.CachePruneBinaries(ctx, dryRun, includeAll)
	collect("binary", binIDs, err)
	miscMap, miscErr := op.CachePruneMisc(ctx, dryRun)
	collect("misc", nil, miscErr)
	if miscErr == nil {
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
	// Use proper PruneAllResult struct
	result := &model.PruneAllResult{
		PrunedIDs:     prunedIDs,
		FailedIDs:     failedIDs,
		HadRunningVMs: hadRunningVMs,
	}
	if len(causes) > 0 {
		return result, errs.WrapMsg(errs.CodeCacheCleanFailed, "one or more cache resources failed to prune",
			errors.Join(causes...), errs.WithDetails(map[string]any{"failures": failures}))
	}
	return result, nil
}

// CacheClean performs complete cache clean.
// Returns *model.CleanResult
func (op *Operation) CacheClean(ctx context.Context, dryRun bool) (*model.CleanResult, error) {
	// Step 1: Prune all cached resources)
	pruneResult, pruneErr := op.CachePruneAll(ctx, dryRun, true)
	if pruneErr != nil {
		result := &model.CleanResult{CacheDir: op.CacheDir}
		if pruneResult != nil {
			result.PruneResult = *pruneResult
		}
		return result, pruneErr
	}
	// Step 2: Abort if any VMs failed to prune or orphan processes remain post-prune.
	//)
	if !dryRun && pruneErr == nil && pruneResult != nil {
		failedIDs := pruneResult.FailedIDs
		orphanProcesses := op.Services.Cache.ScanOrphanProcesses(ctx)
		if len(failedIDs) > 0 || len(orphanProcesses) > 0 {
			var messages []string
			if len(failedIDs) > 0 {
				messages = append(messages, fmt.Sprintf("Failed to remove %d VM(s): %s",
					len(failedIDs), strings.Join(failedIDs, ", ")))
			}
			if len(orphanProcesses) > 0 {
				pids := make([]string, 0, len(orphanProcesses))
				commSet := make(map[string]struct{})
				for _, p := range orphanProcesses {
					if pid, ok := p["pid"]; ok {
						pids = append(pids, fmt.Sprintf("%v", pid))
					}
					if comm, ok := p["comm"]; ok {
						commSet[fmt.Sprintf("%v", comm)] = struct{}{}
					}
				}
				names := make([]string, 0, len(commSet))
				for n := range commSet {
					names = append(names, n)
				}
				sort.Strings(names)
				messages = append(messages, fmt.Sprintf(
					"Orphan process(es) still running (PID(s) %s: %s). Kill them manually and re-run ``mvm clean``.",
					strings.Join(pids, ", "), strings.Join(names, ", ")))
			}
			return &model.CleanResult{
				PruneResult:     *pruneResult,
				CacheDirRemoved: false,
				CacheDir:        op.CacheDir,
			}, errs.New(errs.CodeCacheCleanFailed, strings.Join(messages, "; "))
		}
	}
	// Step 3: Clean host networking (while DB still exists in cache dir)
	if !dryRun {
		if _, err := op.HostClean(ctx); err != nil {
			result := &model.CleanResult{CacheDir: op.CacheDir}
			if pruneResult != nil {
				result.PruneResult = *pruneResult
			}
			return result, err
		}
	}
	return op.completeCacheClean(ctx, dryRun, pruneResult, jailer.NewProtectedCacheClient())
}

type protectedCacheCleaner interface {
	Clean(context.Context, jailer.ProtectedCacheCleanRequest) (jailer.ProtectedCacheCleanResult, error)
}

// completeCacheClean runs only after pruning and root host-clean admission. The named receiver
// owns protected-parent retirement; ordinary removal never runs after a refused acknowledgement.
func (op *Operation) completeCacheClean(
	ctx context.Context, dryRun bool, pruneResult *model.PruneAllResult, cleaner protectedCacheCleaner,
) (*model.CleanResult, error) {
	// Step 4: Remove the cache directory itself
	cacheDirRemoved := false
	if _, err := os.Stat(op.CacheDir); err == nil {
		if !dryRun {
			acknowledgement, err := cleaner.Clean(ctx,
				jailer.ProtectedCacheCleanRequest{CacheRoot: op.CacheDir})
			if err != nil {
				result := &model.CleanResult{CacheDir: op.CacheDir}
				if pruneResult != nil {
					result.PruneResult = *pruneResult
				}
				return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
			}
			if err := acknowledgement.Validate(); err != nil {
				result := &model.CleanResult{CacheDir: op.CacheDir}
				if pruneResult != nil {
					result.PruneResult = *pruneResult
				}
				return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
			}
			// Root leaves its empty private quarantine in the caller-owned namespace. Only
			// the ordinary caller removes this fixed suffix; never ask root to unlink it.
			quarantineErr := unix.Rmdir(filepath.Join(op.CacheDir, jailer.ProtectedCacheQuarantineDirectory))
			if errors.Is(quarantineErr, unix.ENOENT) {
				quarantineErr = nil
			}
			if err := quarantineErr; err != nil {
				result := &model.CleanResult{CacheDir: op.CacheDir}
				if pruneResult != nil {
					result.PruneResult = *pruneResult
				}
				return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
			}
			if err := os.RemoveAll(op.CacheDir); err != nil {
				result := &model.CleanResult{CacheDir: op.CacheDir}
				if pruneResult != nil {
					result.PruneResult = *pruneResult
				}
				return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
			}
		}
		cacheDirRemoved = true
	} else if !os.IsNotExist(err) {
		result := &model.CleanResult{CacheDir: op.CacheDir}
		if pruneResult != nil {
			result.PruneResult = *pruneResult
		}
		return result, errs.Wrap(errs.CodeCacheCleanFailed, err)
	}
	// Build CleanResult)
	if pruneResult == nil {
		pruneResult = &model.PruneAllResult{
			PrunedIDs:     []string{},
			FailedIDs:     []string{},
			HadRunningVMs: false,
		}
	}
	return &model.CleanResult{
		PruneResult:     *pruneResult,
		CacheDirRemoved: cacheDirRemoved,
		CacheDir:        op.CacheDir,
	}, nil
}
