package jailer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"

	"mvmctl/internal/lib/authorityfs"
	"mvmctl/pkg/errs"
)

type instanceAdmission struct {
	vmID        string
	missingErr  error
	location    *instanceLocation
	directories *instanceUIDDirectories
	vmLock      *vmAuthorityLease
	record      instanceRecord
	found       bool
}

// lockInstanceAdmissions returns the global index and exact VM locks. New claims require the caller to retain the
// index through publication or the end of its absent-VM lease. Existing claims retain their own VM lock.
func (roots *instanceAuthorityRoots) lockInstanceAdmissions(
	ctx context.Context, caller instanceCaller, candidates ...*instanceAdmission,
) (*authorityLock, error) {
	sort.Slice(candidates, func(left, right int) bool { return candidates[left].vmID < candidates[right].vmID })
	for {
		index, busy, err := roots.tryLockInstanceAdmissions(ctx, caller, candidates)
		if err == nil && busy == nil {
			return index, nil
		}
		var waitDirectories *instanceUIDDirectories
		if busy != nil {
			waitDirectories, busy.directories = busy.directories, nil
		}
		err = roots.releaseInstanceAdmissions(ctx, err, index, candidates)
		if waitDirectories == nil {
			return nil, err
		}
		if err == nil {
			// Use the normal cancellable lock wait outside the index. Drop the wait lease before rescanning
			// ownership so retries preserve the index-before-VM order and never act on the earlier lookup.
			var waitLock *vmAuthorityLease
			waitLock, err = waitDirectories.acquireVMLock(ctx, busy.vmID)
			if err == nil {
				err = waitLock.Release(context.WithoutCancel(ctx))
			}
		}
		err = appendInstanceOperationError(err, "release contended instance directories", waitDirectories.Release(ctx))
		if err != nil {
			return nil, err
		}
	}
}

func (roots *instanceAuthorityRoots) tryLockInstanceAdmissions(
	ctx context.Context, caller instanceCaller, candidates []*instanceAdmission,
) (*authorityLock, *instanceAdmission, error) {
	index, err := roots.acquireIndexLock(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, candidate := range candidates {
		location, err := roots.findInstance(ctx, candidate.vmID)
		if err != nil {
			return index, nil, err
		}
		candidate.location = location
		candidate.found = location != nil
		if location == nil && candidate.missingErr != nil {
			return index, nil, candidate.missingErr
		}
		if location != nil && location.uid != caller.uid {
			return index, nil, unauthorizedInstanceError(candidate.vmID)
		}
	}
	for _, candidate := range candidates {
		if candidate.location == nil {
			candidate.directories, err = roots.openUIDDirectories(ctx, caller.uid)
		} else {
			candidate.directories, err = roots.openAuthorityForLocation(ctx, candidate.location)
			candidate.location = nil
		}
		if err != nil {
			return index, nil, err
		}
		candidate.vmLock, err = candidate.directories.acquireVMLockMode(ctx, candidate.vmID, false)
		if err != nil {
			return index, nil, err
		}
		if candidate.vmLock == nil {
			return index, candidate, nil
		}
	}
	for _, candidate := range candidates {
		record, found, err := candidate.directories.readRecord(ctx, candidate.vmID)
		if err != nil {
			return index, nil, err
		}
		if found != candidate.found {
			return index, nil, instanceAtomicError("instance authority claim changed while locked", nil)
		}
		if found {
			if err := authorizeInstanceRecord(caller, record); err != nil {
				return index, nil, err
			}
		}
		candidate.record = record
	}
	if err := ctx.Err(); err != nil {
		return index, nil, instanceLockContextError("VM", err)
	}
	return index, nil, nil
}

func (roots *instanceAuthorityRoots) releaseInstanceAdmissions(
	ctx context.Context, result error, indexLock *authorityLock, candidates []*instanceAdmission,
) error {
	cleanupCtx := context.WithoutCancel(ctx)
	for i := len(candidates) - 1; i >= 0; i-- {
		candidate := candidates[i]
		if candidate.vmLock != nil {
			result = appendInstanceOperationError(result, "release VM lock", candidate.vmLock.Release(cleanupCtx))
			candidate.vmLock = nil
		}
	}
	if indexLock != nil {
		result = appendInstanceOperationError(result, "release global index lock", indexLock.Release(cleanupCtx))
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		candidate := candidates[i]
		if candidate.location != nil {
			result = appendInstanceOperationError(result, "close located instance directory",
				roots.deps.close(cleanupCtx, candidate.location.stateFD))
			candidate.location = nil
		}
		if candidate.directories != nil {
			result = appendInstanceOperationError(result, "release instance directories",
				candidate.directories.Release(cleanupCtx))
			candidate.directories = nil
		}
	}
	return result
}

type authorityLock struct {
	// mu guards value and every lifecycle field below.
	mu         sync.Mutex
	value      instanceAuthorityLock
	active     bool
	released   bool
	releaseErr error
}

func (roots *instanceAuthorityRoots) acquireIndexLock(ctx context.Context) (*authorityLock, error) {
	value, err := roots.authority.acquireIndex(ctx)
	if err != nil {
		return nil, err
	}
	return &authorityLock{value: value, active: true}, nil
}

func (roots *instanceAuthorityRoots) acquireReleaseSlotLock(
	ctx context.Context,
	slot releaseSlot,
) (*authorityLock, error) {
	if err := validateReleaseSlotValue(slot); err != nil {
		return nil, instanceValidationError(err.Error())
	}
	key, err := authorityfs.NewReleaseKey(releaseSlotDigest(slot))
	if err != nil {
		return nil, instanceValidationError(err.Error())
	}
	value, err := roots.authority.acquireRelease(ctx, key)
	if err != nil {
		return nil, err
	}
	return &authorityLock{value: value, active: true}, nil
}

func (directories *instanceUIDDirectories) acquireVMLock(
	ctx context.Context,
	vmID string,
) (*vmAuthorityLease, error) {
	return directories.acquireVMLockMode(ctx, vmID, true)
}

func (directories *instanceUIDDirectories) acquireVMLockMode(
	ctx context.Context, vmID string, wait bool,
) (*vmAuthorityLease, error) {
	if !vmIDPattern.MatchString(vmID) {
		return nil, instanceValidationError("vm ID is invalid")
	}
	key, err := authorityfs.NewVMKey(vmID)
	if err != nil {
		return nil, instanceValidationError(err.Error())
	}
	value, err := directories.authority.acquireVM(ctx, key, wait)
	if err != nil || value == nil {
		return nil, err
	}
	return &vmAuthorityLease{state: &vmAuthorityLeaseState{
		accounts: directories.deps.accounts, policy: directories.policy,
		value: value, ownerUID: directories.uid, key: key, active: true,
	}}, nil
}

func (lock *authorityLock) Release(ctx context.Context) error {
	if lock == nil {
		return nil
	}
	lock.mu.Lock()
	defer lock.mu.Unlock()
	if lock.released {
		return lock.releaseErr
	}
	if !lock.active {
		return nil
	}
	if lock.value == nil {
		return instanceStateError("", "authority lock is not active")
	}
	err := lock.value.Release(context.WithoutCancel(ctx))
	lock.active = false
	lock.value = nil
	lock.released = true
	lock.releaseErr = err
	return lock.releaseErr
}

func (lock *authorityLock) isActive() bool {
	if lock == nil {
		return false
	}
	lock.mu.Lock()
	defer lock.mu.Unlock()
	return lock.active
}

func releaseLockName(slot releaseSlot) string {
	return releaseSlotDigest(slot) + ".lock"
}

func releaseSlotDigest(slot releaseSlot) string {
	canonical := slot.version + "\x00" + slot.architecture
	digest := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(digest[:])
}

func instanceLockError(message string, cause error) *errs.DomainError {
	return errs.WrapMsg(errs.CodeProcessError, message+": "+cause.Error(), cause)
}

func instanceLockContextError(description string, cause error) *errs.DomainError {
	return errs.WrapMsg(
		errs.CodeProcessError,
		fmt.Sprintf("wait for %s lock: %v", description, cause),
		cause,
		errs.WithClass(errs.ClassRetryable),
	)
}
