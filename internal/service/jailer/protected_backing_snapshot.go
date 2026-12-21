package jailer

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync"

	"golang.org/x/sys/unix"
)

type protectedSnapshotStoreLease struct {
	// mu guards descriptor ownership and checked close across copied references.
	mu              sync.Mutex
	fd              int
	lockAuthorityFD int
	cacheIdentity   managedCacheIdentity
	ownerUID        uint32
	branch          string
	retained        []int
	released        bool
	releaseErr      error
}

func openProtectedSnapshotStore(
	ctx context.Context, cache *managedCacheLease, create bool,
) (*protectedSnapshotStoreLease, error) {
	return openProtectedStoreBranch(ctx, cache, "snapshots", create)
}

func openProtectedStoreBranch(
	ctx context.Context, cache *managedCacheLease, branch string, create bool,
) (_ *protectedSnapshotStoreLease, returnErr error) {
	store, _, err := tryOpenProtectedStoreBranch(ctx, cache, branch, create)
	return store, err
}

func tryOpenProtectedStoreBranch(
	ctx context.Context, cache *managedCacheLease, branch string, create bool,
) (*protectedSnapshotStoreLease, bool, error) {
	return tryOpenProtectedStoreBranchAt(ctx, productionManagedCachePolicy(), cache, branch, create)
}

var errProtectedSnapshotBranchAbsent = errors.New("protected snapshot branch is absent")

func tryOpenProtectedStoreBranchAt(
	ctx context.Context, policy managedCachePolicy, cache *managedCacheLease, branch string, create bool,
) (_ *protectedSnapshotStoreLease, contended bool, returnErr error) {
	return tryOpenProtectedStoreBranchMode(ctx, policy, cache, branch, create, true)
}

func tryOpenProtectedStoreBranchMode(
	ctx context.Context, policy managedCachePolicy, cache *managedCacheLease, branch string, create, seal bool,
) (_ *protectedSnapshotStoreLease, contended bool, returnErr error) {
	if branch != "snapshots" && branch != "volume-removals" {
		return nil, false, managedVMResourceValidationError("protected store branch is outside closed policy")
	}
	if err := validateActiveManagedCacheLease(cache); err != nil {
		return nil, false, err
	}
	anchor, retained, err := openProtectedAnchorAt(ctx, policy, cache.ownerUID, cache.identity, create)
	if err != nil {
		return nil, false, err
	}
	branchAbsent := false
	defer func() {
		if returnErr != nil {
			closeErr := closeProtectedFDs(retained)
			contended = contended && closeErr == nil
			returnErr = errors.Join(returnErr, closeErr)
			if branchAbsent && closeErr == nil {
				returnErr = errors.Join(returnErr, errProtectedSnapshotBranchAbsent)
			}
		}
	}()
	use, err := acquireProtectedStoreUseMode(ctx, anchor, false, seal)
	if err != nil {
		return nil, restoreProtectedLockContention(err), err
	}
	retained = append(retained, use)
	lock, err := acquireProtectedLockMode(ctx, anchor, seal)
	if err != nil {
		return nil, restoreProtectedLockContention(err), err
	}
	store, storeErr := pinProtectedStoreMode(ctx, cache, anchor, create, seal)
	closeErr := unix.Close(lock)
	if store >= 0 {
		retained = append(retained, store)
	}
	if storeErr != nil || closeErr != nil {
		return nil, false, errors.Join(storeErr, closeErr)
	}
	lockAuthority := -1
	if branch == "snapshots" {
		lockAuthority, err = openProtectedSnapshotLockAuthority(ctx, cache, anchor)
		if err != nil {
			return nil, false, err
		}
		retained = append(retained, lockAuthority)
	}
	fd, err := openProtectedDirectory(ctx, store, branch, create, true)
	if err != nil {
		if branch == "snapshots" && !create && errors.Is(err, unix.ENOENT) {
			// Permanent locks are created only after opening the branch and survive normal removal.
			// Their presence makes a missing branch lost authority rather than an unused branch.
			names, readErr := protectedCleanupNames(ctx, lockAuthority)
			if readErr != nil {
				return nil, false, readErr
			}
			if len(names) != 0 {
				return nil, false, managedVMResourceValidationError("protected snapshot branch is missing after use")
			}
			branchAbsent = true
		}
		return nil, false, err
	}
	return &protectedSnapshotStoreLease{fd: fd, lockAuthorityFD: lockAuthority, retained: append(retained, fd),
		cacheIdentity: cache.identity, ownerUID: cache.ownerUID, branch: branch}, false, nil
}

func (lease *protectedSnapshotStoreLease) Release(ctx context.Context) error {
	if lease == nil {
		return nil
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.released {
		return lease.releaseErr
	}
	lease.releaseErr = closeProtectedFDs(lease.retained)
	lease.retained = nil
	lease.fd = -1
	lease.lockAuthorityFD = -1
	lease.released = true
	return lease.releaseErr
}

func reopenProtectedSnapshotStore(
	ctx context.Context, ownerUID uint32, cacheIdentity managedCacheIdentity,
) (_ *protectedSnapshotStoreLease, returnErr error) {
	cache, err := reopenProtectedCache(ctx, ownerUID, cacheIdentity)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, cache.Release(context.WithoutCancel(ctx))) }()
	return openProtectedSnapshotStore(ctx, cache, false)
}

func reopenProtectedCache(
	ctx context.Context, ownerUID uint32, expected managedCacheIdentity,
) (*managedCacheLease, error) {
	return reopenProtectedCacheAt(ctx, productionManagedCachePolicy(), ownerUID, expected)
}

func reopenProtectedCacheAt(
	ctx context.Context, policy managedCachePolicy, ownerUID uint32, expected managedCacheIdentity,
) (result *managedCacheLease, returnErr error) {
	anchor, retained, err := openProtectedAnchorAt(ctx, policy, ownerUID, expected, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := closeProtectedFDs(retained); closeErr != nil {
			returnErr = errors.Join(returnErr, closeErr)
			if result != nil {
				returnErr = errors.Join(returnErr, result.Release(context.WithoutCancel(ctx)))
				result = nil
			}
		}
	}()
	var record protectedBackingAnchor
	if err := readProtectedRecord(ctx, anchor, "store.json", &record); err != nil {
		return nil, err
	}
	if err := validateProtectedStoreLayout(ctx, anchor, record); err != nil {
		return nil, err
	}
	if record.Retirement != nil || record.Owner != ownerUID || record.OwnerGID == 0 ||
		record.Cache != protectedCacheIdentity(expected) {
		return nil, managedVMResourceValidationError("protected store anchor differs from recorded ownership")
	}
	locator, err := parseManagedCacheLocator(record.Locator)
	if err != nil {
		return nil, err
	}
	cache, err := pinManagedCache(ctx, realManagedCacheDeps(), policy,
		instanceCaller{uid: ownerUID, gid: record.OwnerGID}, locator)
	if err != nil {
		return nil, err
	}
	if protectedCacheIdentity(cache.identity) != record.Cache {
		return nil, errors.Join(
			managedVMResourceValidationError("protected store cache identity changed"),
			cache.Release(context.WithoutCancel(ctx)),
		)
	}
	return cache, nil
}

func (lease *protectedBackingLease) openInitialVolumeQuarantine(
	ctx context.Context, cache *managedCacheLease, store *protectedSnapshotStoreLease,
) (_ int, returnErr error) {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.released || lease.lockFD < 0 || lease.record.Kind != protectedBackingVolume ||
		lease.record.Phase != "initial-removing" || cache.ownerUID != lease.ownerUID ||
		protectedCacheIdentity(cache.identity) != protectedCacheIdentity(lease.cacheIdentity) ||
		lease.record.InitialRemoval == nil || store == nil || store.fd < 0 || store.released ||
		store.branch != "volume-removals" || store.ownerUID != cache.ownerUID || store.cacheIdentity != cache.identity {
		return -1, managedVMResourceValidationError("initial volume quarantine requires the matching removal lease")
	}
	progress := lease.record.InitialRemoval
	fd, err := openProtectedDirectory(ctx, store.fd, lease.record.ID, false, true)
	if errors.Is(err, unix.ENOENT) && progress.Phase == "preparing" && progress.Quarantine.Inode == 0 {
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		if err := unix.Mkdirat(store.fd, lease.record.ID, 0700); err != nil {
			return -1, err
		}
		fd, err = openProtectedDirectory(ctx, store.fd, lease.record.ID, false, true)
	}
	if err != nil {
		return -1, err
	}
	identity, admissionErr := protectedIdentity(fd)
	if admissionErr == nil && progress.Quarantine.Inode == 0 {
		var entries map[string]bool
		entries, admissionErr = initialVolumeRemovalEntries(ctx, fd)
		if admissionErr == nil && len(entries) != 0 {
			admissionErr = managedVMResourceValidationError("unrecorded initial volume quarantine is not empty")
		}
		if admissionErr == nil {
			admissionErr = unix.Fsync(store.fd)
		}
		if admissionErr == nil {
			progress.Quarantine = identity
			admissionErr = writeProtectedRecord(ctx, lease.metadataFD, "record.json", lease.record)
		}
	} else if admissionErr == nil && !sameProtectedNode(progress.Quarantine, identity) {
		admissionErr = managedVMResourceValidationError("initial volume quarantine identity changed")
	}
	if admissionErr != nil {
		return -1, errors.Join(admissionErr, unix.Close(fd))
	}
	lease.retained = append(lease.retained, store.retained...)
	lease.retained = append(lease.retained, fd)
	store.retained = nil
	store.fd = -1
	return fd, nil
}

func restoreProtectedBacking(
	ctx context.Context, cache *managedCacheLease, kind, id string, sourceFD int, size uint64,
) (*protectedBackingLease, error) {
	if err := validateRestoredBackingSource(ctx, sourceFD, size); err != nil {
		return nil, err
	}
	lease, err := protectBackingFromSource(ctx, cache, kind, id, size, true, sourceFD)
	if err != nil {
		return nil, err
	}
	return finishRestoredBacking(ctx, lease, sourceFD, size)
}

func validateRestoredBackingSource(ctx context.Context, sourceFD int, size uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if size == 0 || size > math.MaxInt64 || sourceFD < 0 {
		return managedVMResourceValidationError("snapshot backing source is incomplete")
	}
	var stat unix.Stat_t
	if err := unix.Fstat(sourceFD, &stat); err != nil || stat.Uid != 0 || stat.Gid != 0 || stat.Nlink != 1 ||
		stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&07777 != 0400 || stat.Size != int64(size) {
		return managedVMResourceAtomicError("snapshot backing source is not root-owned immutable data", err)
	}
	flags, err := unix.FcntlInt(uintptr(sourceFD), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY {
		return managedVMResourceAtomicError("snapshot backing source descriptor is not read-only", err)
	}
	return nil
}

func restoreAdmittedBacking(
	ctx context.Context, admission *protectedBackingAdmission, sourceFD int, size uint64,
) (*protectedBackingLease, error) {
	if err := validateRestoredBackingSource(ctx, sourceFD, size); err != nil {
		return nil, err
	}
	lease, err := admission.protect(ctx, size, true, sourceFD, false)
	if err != nil {
		return nil, err
	}
	return finishRestoredBacking(ctx, lease, sourceFD, size)
}

func finishRestoredBacking(
	ctx context.Context, lease *protectedBackingLease, sourceFD int, size uint64,
) (*protectedBackingLease, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(sourceFD, &stat); err != nil {
		return nil, errors.Join(err, lease.Release(context.WithoutCancel(ctx)))
	}
	sourceIdentity := protectedBackingIdentity{Device: uint64(stat.Dev), Inode: stat.Ino, Size: stat.Size}
	if lease.record.SnapshotSource && lease.record.Source == sourceIdentity {
		return lease, nil
	}
	if lease.record.Kind == protectedBackingKernel {
		if err := compareProtectedKernel(ctx, sourceFD, lease.fd, int64(size)); err == nil {
			return lease, nil
		} else {
			return nil, errors.Join(err, lease.Release(context.WithoutCancel(ctx)))
		}
	}
	return nil, errors.Join(
		managedVMResourceValidationError("restore cannot replace an unrelated existing protected backing"),
		lease.Release(context.WithoutCancel(ctx)),
	)
}

func compareProtectedKernel(ctx context.Context, source, existing int, size int64) error {
	left, right := make([]byte, 1<<20), make([]byte, 1<<20)
	for offset := int64(0); offset < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		length := min(int64(len(left)), size-offset)
		n, leftErr := unix.Pread(source, left[:length], offset)
		m, rightErr := unix.Pread(existing, right[:length], offset)
		if leftErr != nil || rightErr != nil || n != int(length) || m != n || !bytes.Equal(left[:n], right[:m]) {
			return managedVMResourceAtomicError(
				"existing protected kernel differs from captured snapshot",
				errors.Join(leftErr, rightErr),
			)
		}
		offset += length
	}
	return nil
}
