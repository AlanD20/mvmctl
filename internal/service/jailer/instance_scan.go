package jailer

import (
	"context"
	"sort"
	"strings"
)

type instanceLocation struct {
	uid     uint32
	stateFD int
}

// findRuntimeStatusOwners resolves the requested global claims in one owner-directory scan under the index lock.
// A published claim persists through terminal retirement. Its result binds an owner, without admitting any generation.
func (roots *instanceAuthorityRoots) findRuntimeStatusOwners(
	ctx context.Context,
	vmIDs []string,
) (owners map[string]uint32, returnErr error) {
	names, err := roots.deps.readDirNames(ctx, roots.stateFD)
	if err != nil {
		return nil, instanceAtomicError("enumerate runtime status authority owners", err)
	}
	sort.Strings(names)
	owners = make(map[string]uint32)
	for _, name := range names {
		uid, valid := validateCanonicalUIDName(name)
		if !valid {
			return nil, instanceAtomicError("runtime status owner directory name is invalid", nil)
		}
		fd, err := openInstanceDirectory(
			ctx,
			roots.deps,
			roots.stateFD,
			name,
			false,
			instancePrivateDirectory,
			roots.policy,
		)
		if err != nil {
			return nil, err
		}
		directories := &instanceUIDDirectories{deps: roots.deps, policy: roots.policy, uid: uid, stateFD: fd}
		for _, id := range vmIDs {
			_, found, readErr := directories.readRecord(ctx, id)
			if readErr != nil {
				return nil, appendInstanceOperationError(
					readErr,
					"close rejected runtime status owner",
					directories.Release(ctx),
				)
			}
			if found {
				if _, duplicate := owners[id]; duplicate {
					return nil, appendInstanceOperationError(
						instanceAtomicError("duplicate global VM authority claim", nil),
						"close duplicate runtime status owner",
						directories.Release(ctx),
					)
				}
				owners[id] = uid
			}
		}
		if err := directories.Release(ctx); err != nil {
			return nil, err
		}
	}
	return owners, nil
}

func (roots *instanceAuthorityRoots) findInstance(
	ctx context.Context,
	vmID string,
) (_ *instanceLocation, returnErr error) {
	names, err := roots.deps.readDirNames(ctx, roots.stateFD)
	if err != nil {
		return nil, instanceAtomicError("enumerate instance authority owners", err)
	}
	sort.Strings(names)
	var found *instanceLocation
	defer func() {
		if returnErr == nil || found == nil {
			return
		}
		if err := roots.deps.close(context.WithoutCancel(ctx), found.stateFD); err != nil {
			returnErr = appendInstanceOperationError(
				returnErr,
				"close matched instance authority directory",
				err,
			)
		}
	}()
	for _, name := range names {
		uid, ok := validateCanonicalUIDName(name)
		if !ok {
			return nil, instanceAtomicError("instance authority owner directory name is invalid", nil)
		}
		stateFD, err := openInstanceDirectory(
			ctx,
			roots.deps,
			roots.stateFD,
			name,
			false,
			instancePrivateDirectory,
			roots.policy,
		)
		if err != nil {
			return nil, err
		}
		directories := &instanceUIDDirectories{
			deps: roots.deps, policy: roots.policy, uid: uid, stateFD: stateFD,
		}
		_, exists, readErr := directories.readRecord(ctx, vmID)
		if readErr != nil {
			return nil, appendInstanceOperationError(
				readErr,
				"close rejected instance authority owner directory",
				roots.deps.close(context.WithoutCancel(ctx), stateFD),
			)
		}
		if !exists {
			if closeErr := roots.deps.close(context.WithoutCancel(ctx), stateFD); closeErr != nil {
				return nil, instanceAtomicError("close scanned instance authority directory", closeErr)
			}
			continue
		}
		if found != nil {
			closeErr := roots.deps.close(context.WithoutCancel(ctx), stateFD)
			if closeErr != nil {
				return nil, instanceAtomicError("close duplicate instance authority directory", closeErr)
			}
			return nil, instanceAtomicError("duplicate global VM authority claim", nil)
		}
		found = &instanceLocation{uid: uid, stateFD: stateFD}
	}
	return found, nil
}

func (roots *instanceAuthorityRoots) openAuthorityForLocation(
	ctx context.Context,
	location *instanceLocation,
) (*instanceUIDDirectories, error) {
	authority, err := roots.authority.openUID(ctx, location.uid)
	if err != nil {
		if closeErr := roots.deps.close(context.WithoutCancel(ctx), location.stateFD); closeErr != nil {
			err = appendInstanceOperationError(err, "close located instance authority directory", closeErr)
		}
		return nil, err
	}
	return &instanceUIDDirectories{
		deps:      roots.deps,
		policy:    roots.policy,
		uid:       location.uid,
		stateFD:   location.stateFD,
		authority: authority,
	}, nil
}

// CALLER MUST HOLD: the selected release slot and global instance index. The slot excludes new references to this
// release, while the index protects the ownership census against new instance names.
func (roots *instanceAuthorityRoots) releaseIsReferenced(
	ctx context.Context,
	release releaseIdentity,
	sealRetirements bool,
) (bool, error) {
	if roots.stateFD < 0 {
		return false, nil
	}
	ownerNames, err := roots.deps.readDirNames(ctx, roots.stateFD)
	if err != nil {
		return false, instanceAtomicError("enumerate release authority owners", err)
	}
	sort.Strings(ownerNames)
	seenVMs := make(map[string]struct{})
	for _, ownerName := range ownerNames {
		uid, ok := validateCanonicalUIDName(ownerName)
		if !ok {
			return false, instanceAtomicError("instance authority owner directory name is invalid", nil)
		}
		stateFD, err := openInstanceDirectory(
			ctx,
			roots.deps,
			roots.stateFD,
			ownerName,
			false,
			instancePrivateDirectory,
			roots.policy,
		)
		if err != nil {
			return false, err
		}
		referenced, scanErr := roots.releaseReferencedByOwner(ctx, release, uid, stateFD, seenVMs, sealRetirements)
		closeErr := roots.deps.close(context.WithoutCancel(ctx), stateFD)
		if scanErr != nil {
			return false, appendInstanceOperationError(
				scanErr,
				"close release-scan instance directory",
				closeErr,
			)
		}
		if closeErr != nil {
			return false, instanceAtomicError("close release-scan instance directory", closeErr)
		}
		if referenced {
			return true, nil
		}
	}
	return false, nil
}

func (roots *instanceAuthorityRoots) releaseReferencedByOwner(
	ctx context.Context,
	release releaseIdentity,
	uid uint32,
	stateFD int,
	seenVMs map[string]struct{},
	sealRetirements bool,
) (bool, error) {
	names, err := roots.deps.readDirNames(ctx, stateFD)
	if err != nil {
		return false, instanceAtomicError("enumerate instance authority records", err)
	}
	sort.Strings(names)
	for _, name := range names {
		if isInstanceTempName(name) {
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			return false, instanceAtomicError("unexpected instance authority entry", nil)
		}
		vmID := strings.TrimSuffix(name, ".json")
		if !vmIDPattern.MatchString(vmID) {
			return false, instanceAtomicError("instance authority record name is invalid", nil)
		}
		if _, exists := seenVMs[vmID]; exists {
			return false, instanceAtomicError("duplicate global VM authority claim", nil)
		}
		seenVMs[vmID] = struct{}{}
		// With the release slot held, no launch can add a reference to this release. The record is atomically
		// replaced, and its only transition that clears the release claim is permanent terminal retirement.
		// Seal that publication before treating a visible terminal record as proof of absence.
		directories := &instanceUIDDirectories{deps: roots.deps, policy: roots.policy, uid: uid, stateFD: stateFD}
		record, found, err := directories.readRecord(ctx, vmID)
		if err != nil {
			return false, err
		}
		if !found {
			return false, instanceAtomicError("instance authority record disappeared during release scan", nil)
		}
		if sealRetirements && record.retirement == instanceRetirementComplete {
			if err := roots.deps.fsync(ctx, stateFD); err != nil {
				return false, instanceAtomicError("seal completed VM retirement", err)
			}
		}
		if record.releaseIdentity() == release {
			return true, nil
		}
	}
	return false, nil
}

func isInstanceTempName(name string) bool {
	const prefix = ".mvm-instance-"
	const suffix = ".tmp"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
		return false
	}
	hexValue := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
	if len(hexValue) != 32 {
		return false
	}
	for _, char := range hexValue {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}
