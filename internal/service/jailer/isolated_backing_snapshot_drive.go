package jailer

import (
	"context"

	"golang.org/x/sys/unix"
)

// A snapshot clone's logical ID differs from its guest drive ID. Retain the
// alias for its restore target without changing the identity it uses elsewhere.
type protectedSnapshotDrive struct {
	VMID    string `json:"vm_id"`
	GuestID string `json:"guest_id"`
}

func (backing *protectedBackingLease) recordSnapshotDrive(ctx context.Context, vmID, guestID string) error {
	backing.mu.Lock()
	defer backing.mu.Unlock()
	if err := backing.active(ctx); err != nil {
		return err
	}
	if !isCanonicalManagedResourceID(vmID, 32) || !isCanonicalManagedResourceID(guestID, 64) ||
		backing.record.Kind != protectedBackingVolume || !backing.record.SnapshotSource {
		return managedVMResourceValidationError("snapshot drive identity is invalid")
	}
	drive := protectedSnapshotDrive{VMID: vmID, GuestID: guestID}
	if current := backing.record.SnapshotDrive; current != nil {
		if *current != drive {
			return managedVMResourceValidationError("snapshot drive identity conflicts with retained clone")
		}
		if err := unix.Fsync(backing.metadataFD); err != nil {
			return managedVMResourceAtomicError("seal retained snapshot drive identity", err)
		}
		return nil
	}
	next := backing.record
	next.SnapshotDrive = &drive
	if err := writeProtectedRecord(ctx, backing.metadataFD, "record.json", next); err != nil {
		return err
	}
	backing.record = next
	return nil
}

func (backing *protectedBackingLease) snapshotDriveID(ctx context.Context, vmID string) (string, error) {
	backing.mu.Lock()
	defer backing.mu.Unlock()
	if err := backing.active(ctx); err != nil {
		return "", err
	}
	drive := backing.record.SnapshotDrive
	if drive == nil || !isCanonicalManagedResourceID(drive.VMID, 32) ||
		!isCanonicalManagedResourceID(drive.GuestID, 64) {
		return "", managedVMResourceValidationError("retained snapshot drive identity is missing or invalid")
	}
	if drive.VMID == vmID {
		return drive.GuestID, nil
	}
	return backing.record.ID, nil
}
