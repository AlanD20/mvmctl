package jailer

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The lifecycle owner calls this before publishing launching. Thereafter a missing family is
// lost authority, never evidence that the VM has no grants.
func prepareProtectedVMGrantInventory(
	ctx context.Context,
	policy instanceAuthorityPolicy,
	ownerUID uint32,
) (returnErr error) {
	owner, retained, err := openProtectedInventoryOwner(ctx, policy, ownerUID, true)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, closeProtectedFDs(retained)) }()
	logical, err := openProtectedDirectory(ctx, owner, "logical", true, true)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(logical)) }()
	for _, kind := range protectedInventoryKinds() {
		fd, err := openProtectedDirectory(ctx, logical, kind, true, true)
		if err != nil {
			return err
		}
		if err := unix.Close(fd); err != nil {
			return managedVMResourceCleanupError("close protected inventory kind", err)
		}
	}
	return nil
}

func protectedInventoryKinds() []string {
	return []string{protectedBackingCloudInit, protectedBackingKernel, protectedBackingRootfs, protectedBackingVolume}
}

func openProtectedInventoryOwner(
	ctx context.Context,
	policy instanceAuthorityPolicy,
	ownerUID uint32,
	create bool,
) (_ int, _ []int, returnErr error) {
	if ownerUID == 0 || ownerUID == math.MaxUint32 {
		return -1, nil, managedVMResourceValidationError("protected inventory owner is invalid")
	}
	fd, err := unix.Open(policy.rootPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, nil, managedVMResourceAtomicError("open protected inventory root", err)
	}
	retained := []int{fd}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, closeProtectedFDs(retained))
		}
	}()
	uid := strconv.FormatUint(uint64(ownerUID), 10)
	for index, component := range []string{"var", "lib", "mvmctl", "protected-backing", uid} {
		fd, err = openProtectedDirectory(ctx, fd, component, create && index >= 3, index >= 3)
		if err != nil {
			return -1, nil, err
		}
		retained = append(retained, fd)
	}
	return fd, retained, nil
}

type protectedInventoryEntry struct {
	binding     protectedBackingBinding
	record      protectedBackingRecord
	preparation bool
}

func (entry protectedInventoryEntry) wantedByVM(vmID string, executionUID uint32) bool {
	if entry.binding.logicalID == vmID &&
		(entry.binding.kind == protectedBackingRootfs || entry.binding.kind == protectedBackingCloudInit) {
		return true
	}
	for _, references := range [][]protectedBackingReference{entry.record.References, entry.record.NextReferences} {
		for _, reference := range references {
			if reference.VMID == vmID || (executionUID != 0 && reference.ExecutionUID == executionUID) {
				return true
			}
		}
	}
	return false
}

// CALLER MUST HOLD: the lifecycle VM lock. This prevents new grants for the VM while stop or
// removal runs. The isolated execution UID is reserved to the same VM. Any later effect
// reopens and admits the current protected object under its locks.
func inventoryProtectedVMBackings(
	ctx context.Context,
	policy instanceAuthorityPolicy,
	ownerUID uint32,
	vmID string,
	executionUID uint32,
) ([]protectedInventoryEntry, error) {
	return inventoryProtectedVMBackingsMode(ctx, policy, ownerUID, vmID, executionUID, false)
}

// Only the unregistered lifecycle path can admit an absent inventory family. Its retained
// global index proves no instance was published, and launch prepares the family before effects.
func inventoryProtectedVMBackingsMode(
	ctx context.Context,
	policy instanceAuthorityPolicy,
	ownerUID uint32,
	vmID string,
	executionUID uint32,
	allowMissingFamilies bool,
) (_ []protectedInventoryEntry, returnErr error) {
	if !isCanonicalManagedResourceID(vmID, 32) {
		return nil, managedVMResourceValidationError("protected inventory VM identity is invalid")
	}
	owner, retained, err := openProtectedInventoryOwner(ctx, policy, ownerUID, false)
	if allowMissingFamilies && errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, closeProtectedFDs(retained)) }()
	logical, err := openProtectedDirectory(ctx, owner, "logical", false, true)
	if allowMissingFamilies && errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	retained = append(retained, logical)
	var entries []protectedInventoryEntry
	for _, kind := range protectedInventoryKinds() {
		found, err := inventoryProtectedVMKind(
			ctx, owner, logical, ownerUID, kind, vmID, executionUID, allowMissingFamilies,
		)
		if err != nil {
			return nil, err
		}
		entries = append(entries, found...)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].binding.kind != entries[j].binding.kind {
			return entries[i].binding.kind < entries[j].binding.kind
		}
		return entries[i].binding.logicalID < entries[j].binding.logicalID
	})
	return entries, nil
}

func inventoryProtectedVMKind(
	ctx context.Context,
	owner, logical int,
	ownerUID uint32,
	kind, vmID string,
	executionUID uint32,
	allowMissingFamilies bool,
) (_ []protectedInventoryEntry, returnErr error) {
	fd, err := openProtectedDirectory(ctx, logical, kind, false, true)
	if allowMissingFamilies && errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "protected-logical-inventory")
	defer func() { returnErr = errors.Join(returnErr, file.Close()) }()
	var matches []protectedInventoryEntry
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		names, readErr := file.Readdirnames(128)
		for _, id := range names {
			if !isCanonicalManagedResourceID(id, protectedKindIDLength(kind)) {
				return nil, managedVMResourceValidationError("protected logical inventory contains an unknown entry")
			}
			entry, wanted, err := inventoryProtectedVMObject(ctx, owner, fd, ownerUID, kind, id, vmID, executionUID)
			if err != nil {
				return nil, err
			}
			if wanted {
				matches = append(matches, entry)
			}
		}
		if readErr == io.EOF {
			return matches, nil
		}
		if readErr != nil {
			return nil, managedVMResourceAtomicError("enumerate protected logical inventory", readErr)
		}
	}
}

func inventoryProtectedVMObject(
	ctx context.Context,
	owner, kindFD int,
	ownerUID uint32,
	kind, id, vmID string,
	executionUID uint32,
) (_ protectedInventoryEntry, _ bool, returnErr error) {
	logical, err := openProtectedDirectory(ctx, kindFD, id, false, true)
	if err != nil {
		return protectedInventoryEntry{}, false, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(logical)) }()
	// Bound the retry even when lifecycle cleanup outlives its initiating caller. A newly
	// listed object may still be publishing its permanent lock or initial selector.
	const publicationWait = 250 * time.Millisecond
	var deadline time.Time
	for {
		entry, wanted, retry, err := tryInventoryProtectedVMObject(ctx, owner, logical, ownerUID, kind, id, vmID,
			executionUID)
		if !retry {
			return entry, wanted, err
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(publicationWait)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return entry, wanted, err
		}
		timer := time.NewTimer(min(remaining, 10*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return protectedInventoryEntry{}, false, ctx.Err()
		case <-timer.C:
		}
	}
}

func tryInventoryProtectedVMObject(
	ctx context.Context,
	owner, logical int,
	ownerUID uint32,
	kind, id, vmID string,
	executionUID uint32,
) (_ protectedInventoryEntry, _ bool, retry bool, returnErr error) {
	lock, lockErr := acquireProtectedLockMode(ctx, logical, false)
	if lockErr == nil {
		defer func() {
			closeErr := unix.Close(lock)
			retry = retry && closeErr == nil
			returnErr = errors.Join(returnErr, closeErr)
		}()
	} else if !restoreProtectedLockContention(lockErr) {
		return protectedInventoryEntry{}, false, errors.Is(lockErr, unix.ENOENT), lockErr
	}

	entry, initialized, err := readProtectedInventoryEntry(ctx, owner, logical, ownerUID, kind, id)
	wanted := initialized && entry.wantedByVM(vmID, executionUID)
	if lockErr == nil {
		return entry, wanted, errors.Is(err, unix.ENOENT), err
	}
	if err != nil {
		return protectedInventoryEntry{}, false, true,
			instanceLockContextError("protected backing inventory", errors.Join(lockErr, err))
	}
	if wanted {
		return protectedInventoryEntry{}, false, true, lockErr
	}
	// An admitted no-match observation is enough while the target VM is locked. Other
	// publishers cannot add a grant for this VM, and can only publish a fresh object with
	// empty references. Never infer absence from a missing or inconsistent record.
	return protectedInventoryEntry{}, false, false, nil
}

// The logical lock makes this observation stable. A contended census uses a successful
// read only if it can prove a no-match under the closed VM and execution identity.
func readProtectedInventoryEntry(
	ctx context.Context,
	owner, logical int,
	ownerUID uint32,
	kind, id string,
) (_ protectedInventoryEntry, _ bool, returnErr error) {
	var result protectedInventoryEntry
	var retained []int
	defer func() { returnErr = errors.Join(returnErr, closeProtectedFDs(retained)) }()
	var selector protectedLogicalRecord
	if err := readProtectedRecord(ctx, logical, "logical.json", &selector); err != nil {
		return result, false, err
	}
	if err := validateProtectedLogical(selector, ownerUID, kind, id); err != nil {
		return result, false, err
	}
	selectedCache := selector.Cache
	if kind == protectedBackingKernel {
		if selector.Kernel.Current == nil {
			return result, false, nil // Pending/aborted initial candidates cannot grant VM access.
		}
		selectedCache = selector.Kernel.Current.Cache
	}
	cache := managedCacheIdentity{
		deviceMajor: selectedCache.Major,
		deviceMinor: selectedCache.Minor,
		inode:       selectedCache.Inode,
	}
	if !selector.Initialized {
		if selector.Mutable == nil || (kind != protectedBackingRootfs && kind != protectedBackingCloudInit) {
			return result, false, nil
		}
		// Prepared objects cannot grant access. Retain the identity so only that VM's
		// final retirement can complete the reservation and retire it.
		return protectedInventoryEntry{
			binding:     protectedBackingBinding{kind: kind, logicalID: id, ownerUID: ownerUID, cacheIdentity: cache},
			preparation: true,
		}, true, nil
	}
	parent := owner
	cacheKey := protectedCacheKey(cache)
	var selectedStore protectedBackingIdentity
	for _, component := range []string{cacheKey, kind, id} {
		fd, err := openProtectedDirectory(ctx, parent, component, false, true)
		if err != nil {
			return result, false, err
		}
		retained = append(retained, fd)
		parent = fd
		if component == cacheKey {
			var anchor protectedBackingAnchor
			if err := readProtectedRecord(ctx, fd, "store.json", &anchor); err != nil {
				return result, false, err
			}
			if err := validateProtectedStoreLayout(ctx, fd, anchor); err != nil {
				return result, false, err
			}
			if anchor.Owner != ownerUID || anchor.Cache != selectedCache {
				return result, false, managedVMResourceValidationError("protected inventory store authority conflicts")
			}
			selectedStore = anchor.Store
		}
	}
	if err := readProtectedRecord(ctx, parent, "record.json", &result.record); err != nil {
		return result, false, err
	}
	record := result.record
	if err := validateInitialVolumeRemoval(record); err != nil {
		return result, false, err
	}
	if record.Version != 1 || record.Owner != ownerUID || record.Kind != kind || record.ID != id ||
		record.Cache != selectedCache {
		return result, false, managedVMResourceValidationError(
			"protected inventory record conflicts with logical identity",
		)
	}
	if kind == protectedBackingKernel && selector.Kernel.Pending != nil &&
		selector.Kernel.Pending.Cache == selectedCache && selector.Kernel.Current.Phase == "removed" &&
		record.Generation == selector.Kernel.Pending.Generation {
		if len(record.References) != 0 || len(record.NextReferences) != 0 {
			return result, false, managedVMResourceValidationError("pending kernel import retains unexpected VM grants")
		}
		return result, false, nil
	}
	if kind == protectedBackingKernel && record.Phase == "kernel-aborted" {
		if err := requireProtectedKernelAbortedProjection(ctx, logical, selector, record, selectedStore); err != nil {
			return result, false, err
		}
		return result, false, nil // Exact immutable aborted receipt, never a live VM grant.
	}
	if kind == protectedBackingKernel && (record.Generation != selector.Kernel.Current.Generation ||
		record.Backing != selector.Kernel.Current.Backing) {
		return result, false, managedVMResourceValidationError(
			"kernel inventory generation differs from logical authority",
		)
	}
	switch record.Phase {
	case "copying", "copied", "cancelling-copy", "cancelling-copied", "initial-removing", "removed", "removing",
		"kernel-unprotected-removed", "kernel-reimport-copying", "kernel-reimport-copied":
		if strings.HasPrefix(record.Phase, "kernel-") && kind != protectedBackingKernel {
			return result, false, managedVMResourceValidationError("non-kernel backing has a kernel recovery phase")
		}
		if (record.Phase == "cancelling-copy" || record.Phase == "cancelling-copied") &&
			kind != protectedBackingRootfs && kind != protectedBackingCloudInit {
			return result, false, managedVMResourceValidationError(
				"shared protected object has a VM import cancellation phase",
			)
		}
		if len(record.References) != 0 || len(record.NextReferences) != 0 {
			return result, false, managedVMResourceValidationError("inactive protected object retains grants")
		}
	case "ready", "growing", "acl":
		if record.Backing.Inode == 0 || record.Backing.Size <= 0 {
			return result, false, managedVMResourceValidationError("protected inventory backing identity is absent")
		}
		for _, references := range [][]protectedBackingReference{record.References, record.NextReferences} {
			if _, err := protectedACLBytes(references); err != nil {
				return result, false, err
			}
		}
	default:
		return result, false, managedVMResourceValidationError("protected inventory phase is unknown")
	}
	result.binding = protectedBackingBinding{
		kind: kind, logicalID: id, ownerUID: ownerUID, cacheIdentity: cache, bytes: uint64(record.Backing.Size),
		generation: record.Generation,
		identity: managedVMConfigStat{
			deviceMajor: unix.Major(record.Backing.Device),
			deviceMinor: unix.Minor(record.Backing.Device),
			inode:       record.Backing.Inode,
			uid:         0,
			gid:         0,
			mode:        unix.S_IFREG | 0600,
			nlink:       1,
			size:        uint64(record.Backing.Size),
		},
	}
	return result, true, nil
}

func requireProtectedVMGrantsAbsent(
	ctx context.Context,
	policy instanceAuthorityPolicy,
	ownerUID uint32,
	vmID string,
	executionUID uint32,
) error {
	entries, err := inventoryProtectedVMBackings(ctx, policy, ownerUID, vmID, executionUID)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		for _, references := range [][]protectedBackingReference{entry.record.References, entry.record.NextReferences} {
			for _, reference := range references {
				if reference.VMID == vmID || reference.ExecutionUID == executionUID {
					return managedVMResourceValidationError("VM execution identity still has protected backing grants")
				}
			}
		}
	}
	return nil
}

func revokeProtectedVMGrants(
	ctx context.Context,
	policy instanceAuthorityPolicy,
	ownerUID uint32,
	vmID string,
	executionUID uint32,
) error {
	entries, err := inventoryProtectedVMBackings(ctx, policy, ownerUID, vmID, executionUID)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		found := false
		for _, references := range [][]protectedBackingReference{entry.record.References, entry.record.NextReferences} {
			for _, reference := range references {
				if reference.ExecutionUID == executionUID && reference.VMID != vmID {
					return managedVMResourceValidationError("execution identity is referenced by a different VM")
				}
				if reference.VMID == vmID {
					if reference.ExecutionUID != executionUID {
						return managedVMResourceValidationError("protected VM grant execution identity conflicts")
					}
					found = true
				}
			}
		}
		if !found {
			continue
		}
		lease, err := reopenProtectedBacking(ctx, entry.binding)
		if err != nil {
			return err
		}
		if err := errors.Join(
			lease.Revoke(ctx, vmID, executionUID),
			lease.Release(context.WithoutCancel(ctx)),
		); err != nil {
			return err
		}
	}
	return requireProtectedVMGrantsAbsent(ctx, policy, ownerUID, vmID, executionUID)
}

func removeProtectedVMBackingArtifacts(ctx context.Context, retirement *protectedImportRetirement) error {
	if err := retirement.requireAuthority(ctx); err != nil {
		return err
	}
	state := retirement.locked.vmLock.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := retirement.requireLockedAuthority(state); err != nil {
		return err
	}
	if err := retirement.requireAbsence(ctx); err != nil {
		return err
	}
	ownerUID, vmID := retirement.ownerUID, retirement.vmID
	entries, err := inventoryProtectedVMBackings(ctx, state.policy, ownerUID, vmID, 0)
	if err != nil {
		return err
	}
	cachePolicy := managedCachePolicy{rootPath: state.policy.rootPath, trustedUID: state.policy.expectedUID}
	for _, entry := range entries {
		if entry.binding.logicalID != vmID || entry.record.Phase == "removed" ||
			(entry.binding.kind != protectedBackingRootfs && entry.binding.kind != protectedBackingCloudInit) {
			continue
		}
		cache, err := reopenProtectedCacheAt(ctx, cachePolicy, ownerUID, entry.binding.cacheIdentity)
		if err != nil {
			return err
		}
		if entry.preparation || entry.record.Phase == "copying" || entry.record.Phase == "copied" ||
			entry.record.Phase == "cancelling-copy" || entry.record.Phase == "cancelling-copied" {
			cancellation, openErr := openProtectedImportCancellation(ctx, cachePolicy, cache, entry.binding.kind, vmID)
			if openErr != nil {
				return errors.Join(openErr, cache.Release(context.WithoutCancel(ctx)))
			}
			cancelErr := cancellation.cancel(ctx, productionProtectedImportCancellationDeps())
			closeErr := errors.Join(closeProtectedFDs(cancellation.retained), cache.Release(context.WithoutCancel(ctx)))
			if err := errors.Join(cancelErr, closeErr); err != nil {
				return err
			}
			continue
		}
		lease, found, lookupErr := lookupProtectedBacking(ctx, cache, entry.binding.kind, vmID)
		closeErr := cache.Release(context.WithoutCancel(ctx))
		if lookupErr != nil || closeErr != nil {
			if lease != nil {
				closeErr = errors.Join(closeErr, lease.Release(context.WithoutCancel(ctx)))
			}
			return errors.Join(lookupErr, closeErr)
		}
		if !found {
			return errors.Join(
				managedVMResourceValidationError("initialized VM backing disappeared"),
				lease.Release(context.WithoutCancel(ctx)),
			)
		}
		if err := errors.Join(lease.Remove(ctx), lease.Release(context.WithoutCancel(ctx))); err != nil {
			return err
		}
	}
	return nil
}
