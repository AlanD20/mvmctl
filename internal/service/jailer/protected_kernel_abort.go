package jailer

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

// CALLER MUST HOLD: the global logical and destination object locks. Only unpublished, recorded
// candidates may be cancelled. Any visible disk publication retains pending recovery authority.
func (lease *protectedBackingLease) abortKernelImport(ctx context.Context) (returnErr error) {
	if lease.kernelGeneration == 0 {
		return nil
	}
	logical, err := readProtectedKernelLogical(ctx, lease.logicalFD, lease.ownerUID, lease.record.ID)
	if err != nil {
		return err
	}
	pending := logical.Kernel.Pending
	if pending == nil {
		return nil
	}
	var record protectedBackingRecord
	// The in-memory record can advance before its write succeeds. Reopen the authoritative
	// checkpoint so the next receiver can independently verify the same candidate.
	if err := readProtectedRecord(ctx, lease.metadataFD, "record.json", &record); err != nil {
		return err
	}
	if record.Version != 1 || record.Kind != protectedBackingKernel || record.Owner != lease.ownerUID ||
		record.ID != lease.record.ID || pending.Generation != lease.kernelGeneration ||
		pending.Generation != record.Generation ||
		pending.Cache != record.Cache || !sameProtectedNode(pending.Directory, record.Directory) ||
		len(record.References) != 0 || len(record.NextReferences) != 0 ||
		record.SnapshotSource != (pending.SnapshotSource != nil) ||
		pending.SnapshotSource != nil && record.Source.Inode != 0 && record.Source != *pending.SnapshotSource {
		return managedVMResourceValidationError("kernel abort differs from recorded pending generation")
	}
	var disk unix.Stat_t
	err = unix.Fstatat(lease.directoryFD, "disk", &disk, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return nil // Publication may already have applied; only explicit import can reconcile it.
	}
	if !errors.Is(err, unix.ENOENT) {
		return err
	}
	candidateFD, err := openProtectedFile(ctx, lease.directoryFD, "pending", unix.O_RDONLY)
	var candidate protectedBackingIdentity
	if err == nil {
		defer func() { returnErr = errors.Join(returnErr, unix.Close(candidateFD)) }()
		candidate, err = protectedIdentity(candidateFD)
		if err != nil {
			return err
		}
		if !validProtectedKernelAbortIdentity(candidate) {
			return managedVMResourceValidationError("kernel abort candidate is outside policy")
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return err
	}

	copying := record.Phase == "copying" || record.Phase == "kernel-reimport-copying"
	copied := record.Phase == "copied" || record.Phase == "kernel-reimport-copied"
	terminal := record.Phase == "kernel-aborted"
	if !validProtectedKernelAbortIdentity(record.Backing) ||
		!copying && !copied && !(terminal && pending.Phase == "aborting") {
		return managedVMResourceValidationError("kernel abort has no matching import checkpoint")
	}
	if pending.Phase == "copying" {
		if pending.Candidate != (protectedBackingIdentity{}) {
			return managedVMResourceValidationError("kernel copy retains unexpected abort authority")
		}
		if candidate.Inode == 0 && record.Backing.Inode != 0 {
			return managedVMResourceValidationError(
				"recorded kernel candidate is missing; absence is not abort authority",
			)
		}
		if candidate.Inode != 0 && record.Backing.Inode == 0 {
			if !copying || !validProtectedKernelSourceCheckpoint(record.Source) {
				return managedVMResourceValidationError("unrecorded kernel abort candidate differs from preparation")
			}
			if err := requireProtectedKernelPreparedCandidate(candidateFD, candidate); err != nil {
				return err
			}
			// The producer can still seal this prepared empty inode on retry. Do not write an
			// abort intent with an unknown inode or remove the unrecorded candidate.
			return nil
		}
		if candidate.Inode != 0 && !sameProtectedNode(record.Backing, candidate) ||
			copied && (candidate.Inode == 0 || candidate != record.Backing) {
			return managedVMResourceValidationError("kernel abort candidate differs from root authority")
		}
		if candidate.Inode != 0 {
			// Seal the observed extent before recording it in authority on another filesystem.
			if err := unix.Fsync(candidateFD); err != nil {
				return managedVMResourceAtomicError("sync kernel abort candidate", err)
			}
		}
		pending.Candidate = candidate
	} else if pending.Phase != "aborting" || !validProtectedKernelAbortIdentity(pending.Candidate) ||
		candidate.Inode != 0 && candidate != pending.Candidate ||
		terminal && candidate.Inode != 0 ||
		(copied || terminal) && record.Backing != pending.Candidate ||
		copying && record.Backing != pending.Candidate && !sameProtectedNode(record.Backing, pending.Candidate) {
		return managedVMResourceValidationError("kernel abort checkpoint differs from recorded candidate")
	}

	receipt := protectedKernelReceipt{Version: protectedKernelLogicalVersion, Owner: lease.ownerUID,
		ID: record.ID, Binding: protectedKernelIncarnation{Generation: pending.Generation,
			Cache: pending.Cache, Store: pending.Store, Backing: pending.Candidate, Phase: "aborted"}}
	var existing protectedKernelReceipt
	err = readProtectedRecord(ctx, lease.logicalFD, protectedKernelReceiptLeaf(pending.Generation), &existing)
	if err == nil && (!terminal || existing != receipt) {
		return managedVMResourceValidationError("kernel abort conflicts with an existing terminal receipt")
	}
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	if pending.Phase == "copying" {
		if err := syncProtectedCacheDirectory(ctx, lease.metadataFD); err != nil {
			return err
		}
		pending.Phase = "aborting"
		if err := writeProtectedRecord(ctx, lease.logicalFD, "logical.json", logical); err != nil {
			return err
		}
	} else if err := syncProtectedCacheDirectory(ctx, lease.logicalFD); err != nil {
		return err
	}
	if candidate.Inode != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := unix.Unlinkat(lease.directoryFD, "pending", 0); err != nil {
			return err
		}
	}
	if err := unix.Fsync(lease.directoryFD); err != nil {
		return err
	}
	if terminal {
		if err := syncProtectedCacheDirectory(ctx, lease.metadataFD); err != nil {
			return err
		}
	} else {
		record.Backing = pending.Candidate
		record.Phase = "kernel-aborted"
		if pending.SnapshotSource != nil && record.Source.Inode == 0 {
			// Preserve pre-copy provenance so only this initial trusted producer can retry its abort.
			record.Source = *pending.SnapshotSource
		}
		if err := writeProtectedRecord(ctx, lease.metadataFD, "record.json", record); err != nil {
			return err
		}
		lease.record = record
	}
	if err := retainProtectedKernelReceipt(ctx, lease.logicalFD, receipt); err != nil {
		return err
	}
	logical.Kernel.Pending = nil
	return writeProtectedRecord(ctx, lease.logicalFD, "logical.json", logical)
}

func validProtectedKernelAbortIdentity(identity protectedBackingIdentity) bool {
	return identity == (protectedBackingIdentity{}) ||
		identity.Inode != 0 && identity.Size >= 0 && uint64(identity.Size) <= managedVMKernelMaxBytes
}

func validProtectedKernelSourceCheckpoint(source protectedBackingIdentity) bool {
	return source.Inode != 0 && source.Size >= int64(managedVMKernelMinBytes) &&
		uint64(source.Size) <= managedVMKernelMaxBytes
}

// The uncheckpointed inode has the creation mode. ACLs and copying begin after its identity is recorded.
func requireProtectedKernelPreparedCandidate(fd int, identity protectedBackingIdentity) error {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return managedVMResourceAtomicError("inspect prepared kernel candidate", err)
	}
	if identity.Size != 0 || stat.Size != 0 || stat.Mode&07777 != 0600 {
		return managedVMResourceValidationError("unrecorded kernel candidate is not an empty private inode")
	}
	return nil
}
