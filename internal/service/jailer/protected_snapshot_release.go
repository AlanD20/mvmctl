package jailer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"

	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

// CALLER MUST HOLD: the selected release slot through the census and retirement effect.
// Snapshot publication must hold that slot until its immutable capture record is durable.
func requireReleaseSnapshotReferencesAbsent(
	ctx context.Context, policy instanceAuthorityPolicy, release releaseIdentity,
) error {
	return checkReleaseSnapshotReferences(ctx, policy, release, true)
}

func checkReleaseSnapshotReferences(
	ctx context.Context, policy instanceAuthorityPolicy, release releaseIdentity, sealRetirements bool,
) error {
	if err := validateReleaseIdentityValue(release); err != nil {
		return instanceValidationError(err.Error())
	}
	return requireProtectedSnapshotReferencesAbsent(ctx, policy, protectedSnapshotDependency{
		release: release, readOnly: !sealRetirements,
	})
}

// RequireNoNetworkSnapshotReferences proves absence of the authenticated owner's exact network
// across protected snapshot stores. The caller retains network admission against stopped capture
// publication and has ruled out live VM topology and endpoint dependencies.
func (server *VMSnapshotServer) RequireNoNetworkSnapshotReferences(
	ctx context.Context, ownerUID uint32, networkID string,
) error {
	return requireNetworkSnapshotReferencesAbsent(ctx, server.instances.policy, ownerUID, networkID)
}

func requireNetworkSnapshotReferencesAbsent(
	ctx context.Context, policy instanceAuthorityPolicy, ownerUID uint32, networkID string,
) error {
	if ownerUID == 0 || ownerUID == math.MaxUint32 || !isCanonicalManagedResourceID(networkID, 64) {
		return instanceValidationError(
			"protected snapshot network dependency requires exact owner and network identity",
		)
	}
	return requireProtectedSnapshotReferencesAbsent(ctx, policy, protectedSnapshotDependency{
		ownerUID: ownerUID, networkID: networkID,
	})
}

type protectedSnapshotDependency struct {
	ownerUID  uint32
	networkID string
	release   releaseIdentity
	readOnly  bool
}

func requireProtectedSnapshotReferencesAbsent(
	ctx context.Context, policy instanceAuthorityPolicy, dependency protectedSnapshotDependency,
) (returnErr error) {
	root, err := unix.Open(policy.rootPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return managedVMResourceAtomicError("open protected snapshot inventory root", err)
	}
	retained := []int{root}
	defer func() { returnErr = errors.Join(returnErr, closeProtectedFDs(retained)) }()
	deps := realInstanceAuthorityDeps()
	if err := verifyInstanceDirectory(
		ctx,
		deps,
		root,
		"snapshot inventory root",
		policy,
		instanceAncestorDirectory,
	); err != nil {
		return err
	}
	parent := root
	for _, component := range []string{"var", "lib", "mvmctl"} {
		class := instanceAncestorDirectory
		if component == "mvmctl" {
			class = instanceStateBaseDirectory
		}
		parent, err = openInstanceDirectory(ctx, deps, parent, component, false, class, policy)
		if dependency.readOnly && component == "mvmctl" && errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return err
		}
		retained = append(retained, parent)
	}
	inventory, err := openProtectedDirectory(ctx, parent, "protected-backing", false, true)
	if errors.Is(err, unix.ENOENT) {
		return nil // No protected backing anchor has been initialized.
	}
	if err != nil {
		return err
	}
	retained = append(retained, inventory)
	var owners []string
	if dependency.ownerUID == 0 {
		owners, err = protectedCleanupNames(ctx, inventory)
		if err != nil {
			return err
		}
	} else {
		owners = []string{strconv.FormatUint(uint64(dependency.ownerUID), 10)}
	}
	cachePolicy := managedCachePolicy{rootPath: policy.rootPath, trustedUID: policy.expectedUID}
	for _, name := range owners {
		uid, err := strconv.ParseUint(name, 10, 32)
		if err != nil || uid == 0 || uid == math.MaxUint32 || strconv.FormatUint(uid, 10) != name {
			return managedVMResourceValidationError("protected snapshot inventory contains an unknown owner")
		}
		owner, err := openProtectedDirectory(ctx, inventory, name, false, true)
		if dependency.ownerUID != 0 && errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return err
		}
		inventoryErr := requireOwnerProtectedSnapshotReferencesAbsent(ctx, cachePolicy, owner, uint32(uid), dependency)
		if err := errors.Join(inventoryErr, unix.Close(owner)); err != nil {
			return err
		}
	}
	return nil
}

func requireOwnerProtectedSnapshotReferencesAbsent(
	ctx context.Context, policy managedCachePolicy, owner int, ownerUID uint32, dependency protectedSnapshotDependency,
) error {
	names, err := protectedCleanupNames(ctx, owner)
	if err != nil {
		return err
	}
	for _, name := range names {
		if name == "logical" {
			continue // This fixed sibling indexes backings, while snapshot stores are keyed by cache identity.
		}
		var cache managedCacheIdentity
		_, err := fmt.Sscanf(name, "%d-%d-%d", &cache.deviceMajor, &cache.deviceMinor, &cache.inode)
		if err != nil || cache.inode == 0 || protectedCacheKey(cache) != name {
			return managedVMResourceValidationError("protected snapshot inventory contains an unknown cache anchor")
		}
		anchor, err := openProtectedDirectory(ctx, owner, name, false, true)
		if err != nil {
			return err
		}
		inventoryErr := requireCacheProtectedSnapshotReferencesAbsent(ctx, policy, anchor, ownerUID, cache, dependency)
		if err := errors.Join(inventoryErr, unix.Close(anchor)); err != nil {
			return err
		}
	}
	return nil
}

func requireCacheProtectedSnapshotReferencesAbsent(
	ctx context.Context, policy managedCachePolicy, anchor int, ownerUID uint32, identity managedCacheIdentity,
	dependency protectedSnapshotDependency,
) (returnErr error) {
	var record protectedBackingAnchor
	err := readProtectedRecord(ctx, anchor, "store.json", &record)
	if errors.Is(err, unix.ENOENT) {
		return requireUninitializedSnapshotAnchor(ctx, anchor)
	}
	if err != nil {
		return err
	}
	if record.Owner != ownerUID || record.OwnerGID == 0 || record.OwnerGID == math.MaxUint32 ||
		record.Cache != protectedCacheIdentity(identity) {
		return managedVMResourceValidationError("protected snapshot inventory anchor conflicts with recorded identity")
	}
	if record.Retirement != nil {
		if record.Retirement.Phase != "removed" {
			return managedVMResourceValidationError("protected snapshot inventory cache retirement is incomplete")
		}
		if _, err := parseManagedCacheLocator(record.Locator); err != nil {
			return err
		}
		if err := validateProtectedCacheRetirement(record.Retirement); err != nil {
			return err
		}
		if err := validateProtectedStoreLayout(ctx, anchor, record); err != nil {
			return err
		}
		if dependency.readOnly {
			return nil
		}
		// Seal a visible terminal publication before using its proof that the branch was empty.
		return syncProtectedCacheDirectory(ctx, anchor)
	}

	cache, err := reopenProtectedCacheAt(ctx, policy, ownerUID, identity)
	if err != nil {
		return err // An offline or changed cache may still contain protected snapshots.
	}
	defer func() { returnErr = errors.Join(returnErr, cache.Release(context.WithoutCancel(ctx))) }()
	store, _, err := tryOpenProtectedStoreBranchMode(ctx, policy, cache, "snapshots", false, !dependency.readOnly)
	if errors.Is(err, errProtectedSnapshotBranchAbsent) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, store.Release(context.WithoutCancel(ctx))) }()
	return requireProtectedSnapshotStoreReferencesAbsent(ctx, store, ownerUID, dependency)
}

func requireUninitializedSnapshotAnchor(ctx context.Context, anchor int) error {
	names, err := protectedCleanupNames(ctx, anchor)
	if err != nil {
		return err
	}
	for _, name := range names {
		switch {
		case name == "lock" || name == "store-use.lock":
			if err := validateUninitializedSnapshotLock(ctx, anchor, name); err != nil {
				return err
			}
		case protectedKindIDLength(name) != 0:
			// Initial-file lookups may create lock-only backing stubs before publishing a store.
			kind, err := openProtectedDirectory(ctx, anchor, name, false, true)
			if err != nil {
				return err
			}
			readErr := requireUninitializedSnapshotBackingKind(ctx, kind, protectedKindIDLength(name))
			if err := errors.Join(readErr, unix.Close(kind)); err != nil {
				return err
			}
		default:
			// In particular, store.json.next and snapshot-locks may indicate interrupted publication.
			return managedVMResourceValidationError("uninitialized protected snapshot anchor retains authority state")
		}
	}
	return nil
}

func requireUninitializedSnapshotBackingKind(ctx context.Context, kind, idLength int) error {
	ids, err := protectedCleanupNames(ctx, kind)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !isCanonicalManagedResourceID(id, idLength) {
			return managedVMResourceValidationError(
				"uninitialized protected snapshot anchor has unknown backing metadata",
			)
		}
		metadata, err := openProtectedDirectory(ctx, kind, id, false, true)
		if err != nil {
			return err
		}
		names, readErr := protectedCleanupNames(ctx, metadata)
		if readErr == nil && len(names) != 0 {
			if len(names) == 1 && names[0] == "lock" {
				readErr = validateUninitializedSnapshotLock(ctx, metadata, "lock")
			} else {
				readErr = managedVMResourceValidationError(
					"uninitialized protected snapshot anchor retains backing authority",
				)
			}
		}
		if err := errors.Join(readErr, unix.Close(metadata)); err != nil {
			return err
		}
	}
	return nil
}

func validateUninitializedSnapshotLock(ctx context.Context, directory int, name string) error {
	fd, err := openProtectedFile(ctx, directory, name, unix.O_RDONLY)
	if err != nil {
		return err
	}
	var stat unix.Stat_t
	if err := errors.Join(unix.Fstat(fd, &stat), unix.Close(fd)); err != nil {
		return err
	}
	if stat.Mode != unix.S_IFREG|0600 || stat.Size != 0 {
		return managedVMResourceValidationError("uninitialized protected snapshot anchor lock is invalid")
	}
	return nil
}

func requireProtectedSnapshotStoreReferencesAbsent(
	ctx context.Context, store *protectedSnapshotStoreLease, ownerUID uint32, dependency protectedSnapshotDependency,
) error {
	names, err := protectedCleanupNames(ctx, store.fd)
	if err != nil {
		return err
	}
	for _, name := range names {
		if !isCanonicalManagedResourceID(name, 64) {
			return managedVMResourceValidationError("protected snapshot inventory contains an unknown entry")
		}
		entry, err := lockSnapshotStoreEntry(ctx, store, name, false)
		if errors.Is(err, unix.ENOENT) {
			continue // The entry can disappear while an unrelated removal completes.
		}
		if err != nil {
			return err
		}
		record, recordErr := entry.readRecord(ctx, ownerUID)
		if err := errors.Join(recordErr, entry.Release(context.WithoutCancel(ctx))); err != nil {
			return err
		}
		if dependency.networkID != "" {
			if record.Source.NetworkID == dependency.networkID {
				return errs.New(
					errs.CodeNetworkRemoveFailed,
					"network is referenced by root snapshot authority",
					errs.WithClass(errs.ClassConflict),
				)
			}
			continue
		}
		if record.Source.releaseIdentity() == dependency.release {
			return referencedReleaseError("release is referenced by root snapshot authority")
		}
	}
	if dependency.readOnly {
		return nil
	}
	// Seal any completed entry removal whose directory sync failed after unlink.
	return syncProtectedCacheDirectory(ctx, store.fd)
}
