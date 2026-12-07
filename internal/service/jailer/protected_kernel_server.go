package jailer

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"

	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

// ProtectedKernelServer owns root kernel retirement and explicit reimport authority.
type ProtectedKernelServer struct {
	peer kernelProjectionPeer
}

// NewProtectedKernelServer binds operator ordering to the admitted control socket.
func NewProtectedKernelServer(fd int, pid int32) *ProtectedKernelServer {
	return &ProtectedKernelServer{peer: kernelProjectionPeer{fd: fd, pid: pid}}
}

// Import admits initial content or identical bytes under a completed root retirement record.
func (server *ProtectedKernelServer) Import(
	ctx context.Context, uid, gid uint32, request ProtectedKernelImportRequest,
) (_ ProtectedKernelImportResult, returnErr error) {
	defer func() { returnErr = protectedKernelOperationError("import", request.KernelID, returnErr) }()
	if err := request.Validate(); err != nil {
		return ProtectedKernelImportResult{}, err
	}
	cache, err := pinSnapshotCache(ctx, instanceCaller{uid: uid, gid: gid}, request.CacheRoot)
	if err != nil {
		return ProtectedKernelImportResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, cache.Release(context.WithoutCancel(ctx))) }()
	peer := server.peer.bind(cache)
	if err := peer.requireCurrent(ctx, request.KernelID); err != nil {
		return ProtectedKernelImportResult{}, err
	}
	lease, err := protectBackingWithKernelImport(
		ctx,
		cache,
		protectedBackingKernel,
		request.KernelID,
		0,
		true,
		-1,
		true,
		peer,
	)
	if err != nil {
		return ProtectedKernelImportResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, lease.Release(context.WithoutCancel(ctx))) }()
	if err := lease.active(ctx); err != nil {
		return ProtectedKernelImportResult{}, err
	}
	return ProtectedKernelImportResult{
		KernelID: request.KernelID, Generation: lease.kernelGeneration, Imported: true,
	}, nil
}

// Observe seals an existing ready receipt without resuming import or retirement.
func (server *ProtectedKernelServer) Observe(
	ctx context.Context, uid, gid uint32, request ProtectedKernelImportRequest,
) (_ ProtectedKernelImportResult, returnErr error) {
	defer func() { returnErr = protectedKernelOperationError("observe", request.KernelID, returnErr) }()
	if err := request.Validate(); err != nil {
		return ProtectedKernelImportResult{}, err
	}
	cache, err := pinSnapshotCache(ctx, instanceCaller{uid: uid, gid: gid}, request.CacheRoot)
	if err != nil {
		return ProtectedKernelImportResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, cache.Release(context.WithoutCancel(ctx))) }()
	lease, err := lookupProtectedKernelForRecovery(
		ctx, cache, request.KernelID, server.peer.bind(cache), protectedKernelLookup{observe: true},
	)
	if err != nil {
		return ProtectedKernelImportResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, lease.Release(context.WithoutCancel(ctx))) }()
	return ProtectedKernelImportResult{
		KernelID: request.KernelID, Generation: lease.kernelGeneration, Imported: true,
	}, nil
}

// Remove pins and hashes actual protected bytes before committing durable unlink intent.
func (server *ProtectedKernelServer) Remove(
	ctx context.Context, uid, gid uint32, request ProtectedKernelRemoveRequest,
) (_ ProtectedKernelRemoveResult, returnErr error) {
	defer func() { returnErr = protectedKernelOperationError("remove", request.KernelID, returnErr) }()
	if err := request.Validate(); err != nil {
		return ProtectedKernelRemoveResult{}, err
	}
	cache, err := pinSnapshotCache(ctx, instanceCaller{uid: uid, gid: gid}, request.CacheRoot)
	if err != nil {
		return ProtectedKernelRemoveResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, cache.Release(context.WithoutCancel(ctx))) }()
	peer := server.peer.bind(cache)
	if err := peer.requireCurrent(ctx, request.KernelID); err != nil {
		return ProtectedKernelRemoveResult{}, err
	}
	var lease *protectedBackingLease
	if request.Generation == 0 {
		lease, _, err = lookupProtectedBackingWithKernelPeer(ctx, cache, protectedBackingKernel, request.KernelID, peer)
	} else {
		lease, err = lookupProtectedKernelForRecovery(
			ctx, cache, request.KernelID, peer, protectedKernelLookup{generation: request.Generation},
		)
	}
	if err != nil {
		return ProtectedKernelRemoveResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, lease.Release(context.WithoutCancel(ctx))) }()
	if len(lease.record.References) != 0 || len(lease.record.NextReferences) != 0 {
		return ProtectedKernelRemoveResult{}, managedVMResourceValidationError("kernel retains root VM references")
	}
	if request.Generation == 0 {
		if err := requireKernelSnapshotReferencesAbsent(ctx, cache, request.KernelID); err != nil {
			return ProtectedKernelRemoveResult{}, err
		}
	}
	if lease.record.Phase == "absent" || lease.record.Phase == "kernel-unprotected-removed" {
		if err := lease.retireUnprotectedKernel(ctx, realProtectedKernelPublicationDeps()); err != nil {
			return ProtectedKernelRemoveResult{}, err
		}
	} else if err := lease.Remove(ctx); err != nil {
		return ProtectedKernelRemoveResult{}, err
	}
	return ProtectedKernelRemoveResult{
		KernelID: request.KernelID, Generation: request.Generation, Removed: true,
	}, nil
}

// CALLER MUST HOLD: the kernel logical and backing object locks.
func (lease *protectedBackingLease) retireUnprotectedKernel(
	ctx context.Context, deps protectedKernelPublicationDeps,
) error {
	backing := lease.record
	logical, err := readProtectedKernelLogical(ctx, lease.logicalFD, lease.ownerUID, backing.ID)
	if err != nil {
		return err
	}
	if backing.Version != 1 || backing.Kind != protectedBackingKernel || backing.Owner != lease.ownerUID ||
		backing.Cache != protectedCacheIdentity(lease.cacheIdentity) || logical.Cache != backing.Cache ||
		logical.Kernel.Current != nil || logical.Kernel.Pending != nil || logical.Kernel.LastGeneration != 0 ||
		backing.Backing != (protectedBackingIdentity{}) || backing.Directory != (protectedBackingIdentity{}) ||
		backing.Generation != 0 || backing.KernelDigest != "" ||
		len(backing.References) != 0 || len(backing.NextReferences) != 0 {
		return managedVMResourceValidationError("never-protected kernel retirement authority conflicts")
	}
	if backing.Phase == "absent" && !logical.Initialized {
		// There are no historical protected bytes to hash. Only explicit import may leave this state.
		backing.Phase = "kernel-unprotected-removed"
		if err := writeProtectedRecord(ctx, lease.metadataFD, "record.json", backing); err != nil {
			return err
		}
		lease.record = backing
	} else if backing.Phase != "kernel-unprotected-removed" {
		return managedVMResourceValidationError("never-protected kernel retirement phase conflicts")
	}
	if err := deps.syncBackingMetadata(ctx, lease.metadataFD); err != nil {
		return err
	}
	if logical.Initialized {
		return deps.syncLogicalAuthority(ctx, lease.logicalFD)
	}
	logical.Initialized = true
	return writeProtectedRecord(ctx, lease.logicalFD, "logical.json", logical)
}

// CALLER MUST HOLD: the kernel logical-object lock. Capture retains that lock until publication,
// so no new snapshot can gain this kernel while the authoritative store is being inspected.
func requireKernelSnapshotReferencesAbsent(
	ctx context.Context,
	cache *managedCacheLease,
	kernelID string,
) (returnErr error) {
	return requireKernelSnapshotReferencesAbsentMode(ctx, cache, kernelID, true)
}

func requireKernelSnapshotReferencesAbsentMode(
	ctx context.Context, cache *managedCacheLease, kernelID string, create bool,
) (returnErr error) {
	store, err := openProtectedSnapshotStore(ctx, cache, create)
	if errors.Is(err, errProtectedSnapshotBranchAbsent) {
		return nil // An unused branch has no retained snapshot lock entries or references.
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, store.Release(context.WithoutCancel(ctx))) }()
	return requireKernelSnapshotStoreReferencesAbsent(ctx, store, cache.ownerUID, kernelID)
}

func requireKernelSnapshotStoreReferencesAbsent(
	ctx context.Context, store *protectedSnapshotStoreLease, ownerUID uint32, kernelID string,
) (returnErr error) {
	reader, err := unix.Openat(store.fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(reader), "kernel-snapshot-inventory")
	defer func() { returnErr = errors.Join(returnErr, file.Close()) }()
	for {
		names, readErr := file.Readdirnames(128)
		for _, name := range names {
			if !isCanonicalManagedResourceID(name, 64) {
				return managedVMResourceValidationError("snapshot inventory contains an unknown entry")
			}
			entry, err := lockSnapshotStoreEntry(ctx, store, name, false)
			if errors.Is(err, unix.ENOENT) {
				continue // A concurrent completed snapshot removal cannot add a reference.
			}
			if err != nil {
				return err
			}
			record, recordErr := entry.readRecord(ctx, ownerUID)
			closeErr := entry.Release(context.WithoutCancel(ctx))
			if err := errors.Join(recordErr, closeErr); err != nil {
				return err // An interrupted capture is unknown authority, never an empty reference set.
			}
			if record.Source.KernelID == kernelID {
				return managedVMResourceValidationError("kernel retains a root snapshot reference")
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func protectedKernelOperationError(operation, id string, cause error) error {
	if cause == nil {
		return nil
	}
	slog.Error("authoritative kernel operation failed", "operation", operation, "kernel_id", id, "error", cause)
	if domainErr := errs.AsDomainError(cause); domainErr != nil && domainErr.Code == errs.CodeKernelImportFailed {
		return cause
	}
	return errs.WrapMsg(
		errs.CodeKernelBuildFailed,
		operation+" authoritative kernel backing",
		cause,
		errs.WithEntity(id),
	)
}
