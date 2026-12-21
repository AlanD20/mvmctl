package jailer

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// RuntimeOwnerInventoryServer observes root-owned records without a user-database selection.
type RuntimeOwnerInventoryServer struct {
	authority *instanceAuthority
}

// NewRuntimeOwnerInventoryServer binds the existing runtime authority without opening it.
func NewRuntimeOwnerInventoryServer() *RuntimeOwnerInventoryServer {
	return &RuntimeOwnerInventoryServer{authority: newInstanceAuthority()}
}

// Observe validates the complete owner census before and after the live per-VM observations on each page.
// The running ID digest detects a changed projection between pages.
func (server *RuntimeOwnerInventoryServer) Observe(
	ctx context.Context,
	caller RuntimeStatusCaller,
	request RuntimeOwnerInventoryRequest,
) (RuntimeOwnerInventoryResult, error) {
	return server.observeWithDeps(ctx, caller, request, realProcessRecoveryDeps(), realProcessIdentityVerifierDeps())
}

func (server *RuntimeOwnerInventoryServer) observeWithDeps(
	ctx context.Context,
	caller RuntimeStatusCaller,
	request RuntimeOwnerInventoryRequest,
	recovery processRecoveryDeps,
	identity processIdentityVerifierDeps,
) (result RuntimeOwnerInventoryResult, returnErr error) {
	defer func() {
		if returnErr != nil {
			result = RuntimeOwnerInventoryResult{}
			slog.Error("runtime owner inventory failed", "caller_uid", caller.UID, "error", returnErr)
		}
	}()
	if ctx == nil {
		return result, instanceValidationError("runtime owner inventory context is required")
	}
	if err := ctx.Err(); err != nil {
		return result, runtimeStatusUnavailableError("", "runtime owner inventory context ended", err)
	}
	if err := request.Validate(); err != nil {
		return result, err
	}
	privateCaller := instanceCaller{uid: caller.UID, gid: caller.GID}
	if err := validateInstanceCaller(privateCaller); err != nil {
		return result, err
	}
	if server == nil || server.authority == nil || server.authority.authorityTree == nil {
		return result, runtimeStatusUnavailableError("", "runtime owner inventory server is not active", nil)
	}
	authority := server.authority
	bootID, err := identity.readBootID(ctx)
	if err != nil || !hostBootIDPattern.MatchString(bootID) {
		return result, runtimeStatusUnavailableError("", "read runtime owner inventory boot identity", err)
	}
	defer func() {
		if returnErr != nil {
			return
		}
		after, err := identity.readBootID(ctx)
		if err != nil || after != bootID {
			returnErr = runtimeStatusUnavailableError("", "runtime owner inventory boot identity changed", err)
		}
	}()
	tree, err := authority.authorityTree.openJailer(ctx)
	if err != nil {
		return result, err
	}
	defer func() {
		returnErr = appendInstanceOperationError(returnErr, "release runtime inventory authority",
			tree.Release(context.WithoutCancel(ctx)))
	}()
	index, err := tree.acquireIndex(ctx)
	if err != nil {
		return result, err
	}
	defer func() {
		if index != nil {
			returnErr = appendInstanceOperationError(returnErr, "release runtime inventory index",
				index.Release(context.WithoutCancel(ctx)))
		}
	}()
	roots, found, err := openRuntimeStatusState(ctx, authority.deps, authority.policy, tree)
	if err != nil {
		return result, err
	}
	defer func() {
		returnErr = appendInstanceOperationError(returnErr, "close runtime inventory state",
			closeInstanceFDs(context.WithoutCancel(ctx), roots.deps, roots.retained))
	}()
	if !found {
		return newRuntimeOwnerInventoryPage(request, []string{})
	}
	ownerNames, err := roots.deps.readDirNames(ctx, roots.stateFD)
	if err != nil {
		return result, instanceAtomicError("enumerate runtime inventory owners", err)
	}
	ownerFound := false
	for _, name := range ownerNames {
		uid, valid := validateCanonicalUIDName(name)
		if !valid {
			return result, instanceAtomicError("runtime inventory owner directory name is invalid", nil)
		}
		ownerFound = ownerFound || uid == caller.UID
	}
	if !ownerFound {
		return newRuntimeOwnerInventoryPage(request, []string{})
	}
	fd, err := openInstanceDirectory(ctx, roots.deps, roots.stateFD, strconv.FormatUint(uint64(caller.UID), 10),
		false, instancePrivateDirectory, roots.policy)
	if err != nil {
		return result, err
	}
	directories, err := roots.openAuthorityForLocation(ctx, &instanceLocation{uid: caller.UID, stateFD: fd})
	if err != nil {
		return result, err
	}
	defer func() {
		returnErr = appendInstanceOperationError(returnErr, "release runtime inventory owner",
			directories.Release(context.WithoutCancel(ctx)))
	}()
	ids, err := runtimeOwnerInventoryIDs(ctx, directories)
	if err != nil {
		return result, err
	}
	if len(ids) == 0 {
		return newRuntimeOwnerInventoryPage(request, ids)
	}
	if err := roots.requireRuntimeOwnerClaims(ctx, caller.UID, ids); err != nil {
		return result, err
	}
	err = index.Release(context.WithoutCancel(ctx))
	index = nil
	if err != nil {
		return result, err
	}
	running := make([]string, 0)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return result, runtimeStatusUnavailableError(id, "runtime owner inventory context ended", err)
		}
		status, err := observeLockedRuntimeStatus(ctx, privateCaller, directories, id, bootID, recovery, identity)
		if err != nil {
			return result, err
		}
		switch status {
		case runtimeStatusRunning:
			running = append(running, id)
		case runtimeStatusStopped, runtimeStatusCrashed:
		default:
			return result, runtimeStatusUnavailableError(id, "runtime owner inventory observation is unavailable", nil)
		}
	}
	index, err = tree.acquireIndex(ctx)
	if err != nil {
		return result, err
	}
	currentIDs, err := runtimeOwnerInventoryIDs(ctx, directories)
	if err != nil {
		return result, err
	}
	if !slices.Equal(ids, currentIDs) {
		return result, runtimeCensusChangedError("", "VM inventory changed during runtime owner observation; retry")
	}
	if err := roots.requireRuntimeOwnerClaims(ctx, caller.UID, currentIDs); err != nil {
		return result, err
	}
	return newRuntimeOwnerInventoryPage(request, running)
}

func runtimeOwnerInventoryIDs(ctx context.Context, directories *instanceUIDDirectories) ([]string, error) {
	names, err := directories.deps.readDirNames(ctx, directories.stateFD)
	if err != nil {
		return nil, instanceAtomicError("enumerate runtime owner inventory records", err)
	}
	sort.Strings(names)
	ids := make([]string, 0, len(names))
	for _, name := range names {
		if isInstanceTempName(name) {
			continue
		}
		id, valid := strings.CutSuffix(name, ".json")
		if !valid || !vmIDPattern.MatchString(id) {
			return nil, instanceAtomicError("unexpected runtime owner inventory entry", nil)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (roots *instanceAuthorityRoots) requireRuntimeOwnerClaims(ctx context.Context, uid uint32, ids []string) error {
	owners, err := roots.findRuntimeStatusOwners(ctx, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if owner, exists := owners[id]; !exists || owner != uid {
			return instanceAtomicError("runtime inventory ownership changed while locked", nil)
		}
	}
	return nil
}

func newRuntimeOwnerInventoryPage(
	request RuntimeOwnerInventoryRequest, running []string,
) (RuntimeOwnerInventoryResult, error) {
	digest := runtimeOwnerInventoryDigest(running)
	if request.Digest != "" && digest != request.Digest {
		return RuntimeOwnerInventoryResult{},
			runtimeStatusUnavailableError("", "running VM inventory changed during observation; retry", nil)
	}
	start := 0
	if request.AfterVMID != "" {
		index, found := slices.BinarySearch(running, request.AfterVMID)
		if !found || (index+1)%runtimeOwnerInventoryPageSize != 0 {
			return RuntimeOwnerInventoryResult{},
				runtimeStatusUnavailableError("", "runtime owner inventory cursor is not a page boundary", nil)
		}
		start = index + 1
	}
	end := min(start+runtimeOwnerInventoryPageSize, len(running))
	result := RuntimeOwnerInventoryResult{VMIDs: running[start:end], Digest: digest, More: end < len(running)}
	if err := result.Validate(request); err != nil {
		return RuntimeOwnerInventoryResult{}, err
	}
	return result, nil
}
