package jailer

import (
	"context"
	"errors"
	"math"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
)

type protectedBackingGrowthDeps struct {
	writeRecord func(context.Context, int, string, protectedBackingRecord) error
	sealRecord  func(context.Context, int) error
	syncBacking func(context.Context, int) error
}

func realProtectedBackingGrowthDeps() protectedBackingGrowthDeps {
	return protectedBackingGrowthDeps{
		writeRecord: writeProtectedRecord[protectedBackingRecord],
		sealRecord:  syncProtectedCacheDirectory,
		syncBacking: syncGrownBacking,
	}
}

func syncGrownBacking(ctx context.Context, fd int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Fsync(fd); err != nil {
		return managedVMResourceAtomicError("sync grown backing", err)
	}
	return nil
}

// Grow changes the protected inode only while no VM retains access. The named provisioning
// operation owns filesystem-level growth independently of this backing-file transaction.
func (lease *protectedBackingLease) Grow(ctx context.Context, targetBytes uint64) error {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	return lease.grow(ctx, targetBytes, realProtectedBackingGrowthDeps())
}

func (lease *protectedBackingLease) canGrow() bool {
	return lease.record.Kind == protectedBackingRootfs || lease.record.Kind == protectedBackingVolume
}

func (lease *protectedBackingLease) validateGrow(target uint64) error {
	before := lease.record.Backing.Size
	if !lease.canGrow() || len(lease.record.References) != 0 || len(lease.record.NextReferences) != 0 ||
		before <= 0 || target < uint64(before) || target > math.MaxInt64 ||
		(lease.record.Kind == protectedBackingRootfs &&
			(uint64(before) < managedVMRootfsMinBytes || target > managedVMRootfsMaxBytes)) {
		return managedVMResourceValidationError("protected backing growth requires unreferenced valid grow-only intent")
	}
	return nil
}

func (lease *protectedBackingLease) grow(ctx context.Context, target uint64, deps protectedBackingGrowthDeps) error {
	if err := lease.active(ctx); err != nil {
		return err
	}
	if err := lease.validateGrow(target); err != nil {
		return err
	}
	before := lease.record.Backing.Size
	if _, err := lease.inspectGrowDisk(ctx, before, before); err != nil {
		return err
	}
	if target == uint64(before) {
		// Ready admission already proved the exact extent. Seal before acknowledging a retry.
		return deps.sealRecord(ctx, lease.metadataFD)
	}
	if lease.record.Kind == protectedBackingVolume {
		if err := model.ValidateRawVolumeCapacity(target); err != nil {
			return err
		}
	}
	lease.record.Phase = "growing"
	lease.record.GrowBytes = target
	if err := deps.writeRecord(ctx, lease.metadataFD, "record.json", lease.record); err != nil {
		return err
	}
	return lease.finishGrow(ctx, deps)
}

func (lease *protectedBackingLease) finishGrow(ctx context.Context, deps protectedBackingGrowthDeps) error {
	if err := lease.validateGrow(lease.record.GrowBytes); err != nil {
		return err
	}
	before, target := lease.record.Backing.Size, int64(lease.record.GrowBytes)
	current, err := lease.inspectGrowDisk(ctx, before, target)
	if err != nil {
		return err
	}
	// The intent may be visible after a failed rename sync. Its exact record must survive
	// a restart before the pinned inode can change.
	if err := deps.sealRecord(ctx, lease.metadataFD); err != nil {
		return err
	}
	if current.Size != target {
		if err := unix.Ftruncate(lease.fd, target); err != nil {
			return managedVMResourceAtomicError("grow protected backing inode", err)
		}
	}
	if err := deps.syncBacking(ctx, lease.fd); err != nil {
		return err
	}
	if _, err := lease.inspectGrowDisk(ctx, target, target); err != nil {
		return err
	}
	identity, err := stableManagedVMConfigStat(ctx, realManagedFirecrackerConfigDeps(), lease.fd)
	if err != nil {
		return err
	}
	ready := lease.record
	ready.Backing.Size = target
	ready.GrowBytes = 0
	ready.Phase = "ready"
	if err := deps.writeRecord(ctx, lease.metadataFD, "record.json", ready); err != nil {
		return err
	}
	lease.record = ready
	lease.identity = identity
	return nil
}

func (lease *protectedBackingLease) inspectGrowDisk(
	ctx context.Context, before, target int64,
) (_ protectedBackingIdentity, returnErr error) {
	fd, err := openProtectedFile(ctx, lease.directoryFD, "disk", unix.O_RDONLY)
	if err != nil {
		return protectedBackingIdentity{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	named, err := protectedIdentity(fd)
	if err != nil {
		return protectedBackingIdentity{}, err
	}
	pinned, err := protectedIdentity(lease.fd)
	if err != nil {
		return protectedBackingIdentity{}, err
	}
	if pinned != named || !sameProtectedNode(pinned, lease.record.Backing) ||
		(pinned.Size != before && pinned.Size != target) {
		return protectedBackingIdentity{}, managedVMResourceValidationError(
			"protected backing identity or length differs from growth authority",
		)
	}
	return pinned, verifyProtectedACL(ctx, lease.fd, nil)
}
