package network

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"golang.org/x/sys/unix"
)

// recoverManagedNetworkStages requires a verified inventory directory and the authority serializing all
// writers in that directory. Only a rename to a canonical record name publishes authority. A stage may
// contain partial bytes.
func recoverManagedNetworkStages(
	ctx context.Context,
	store *networkStoreUID,
	names []string,
	maxBytes int64,
) (_ []string, returnErr error) {
	var attempted bool
	defer func() {
		if attempted {
			returnErr = appendNetworkAuthorityError(returnErr, "sync managed network stage directory",
				store.deps.fsync(context.WithoutCancel(ctx), store.stateFD))
		}
	}()
	remaining := make([]string, 0, len(names))
	for _, name := range names {
		if !networkStoreTempNamePattern.MatchString(name) {
			remaining = append(remaining, name)
			continue
		}
		unlinkAttempted, err := removeUnpublishedManagedNetworkStage(ctx, store, name, maxBytes)
		attempted = attempted || unlinkAttempted
		if err != nil {
			return nil, err
		}
	}
	return remaining, nil
}

func recoverManagedCancellationInventory(ctx context.Context, owner *networkStoreUID) (returnErr error) {
	store, err := openManagedCancellationStore(ctx, owner)
	if err != nil {
		return err
	}
	if store == nil {
		return networkAuthorityCorruptError("network cancellation directory disappeared during inventory", nil)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(returnErr, "close network cancellation stage directory",
			store.Release(context.WithoutCancel(ctx)))
	}()
	names, err := store.deps.readDirNames(ctx, store.stateFD)
	if err != nil {
		return networkAuthorityEffectError("enumerate network cancellation stages", err)
	}
	names, err = recoverManagedCancellationRecordStages(ctx, store, names)
	if err != nil {
		return err
	}
	for _, name := range names {
		if id, ok := strings.CutSuffix(name, ".json"); !ok || !networkIDPattern.MatchString(id) {
			return networkAuthorityCorruptError(
				"network cancellation inventory contains incomplete or unknown state",
				nil,
			)
		}
	}
	return nil
}

func recoverManagedCancellationRecordStages(
	ctx context.Context,
	store *networkStoreUID,
	names []string,
) ([]string, error) {
	// All valid network IDs have the same encoded length. Using the actual owner bounds even a partial write.
	record, err := encodeManagedNetworkCancellationReceipt(store.uid, NetworkID(strings.Repeat("0", 64)))
	if err != nil {
		return nil, err
	}
	return recoverManagedNetworkStages(ctx, store, names, int64(len(record)))
}

func removeUnpublishedManagedNetworkStage(
	ctx context.Context,
	store *networkStoreUID,
	name string,
	maxBytes int64,
) (attempted bool, returnErr error) {
	if err := ctx.Err(); err != nil {
		return false, networkAuthorityEffectError("admit unpublished managed network stage", err)
	}
	how := unpublishedNetworkStageOpenHow()
	fd, pinned, err := openUnpublishedNetworkStage(ctx, store, name, how, maxBytes)
	if err != nil {
		return false, err
	}
	cleanup := context.WithoutCancel(ctx)
	defer func() {
		returnErr = appendNetworkAuthorityError(returnErr, "close unpublished managed network stage",
			store.deps.close(cleanup, fd))
	}()
	currentFD, err := store.deps.openAt2(ctx, store.stateFD, name, how)
	if err != nil {
		return false, networkAuthorityEffectError("readmit unpublished managed network stage", err)
	}
	var current unix.Stat_t
	statErr := store.deps.fstat(ctx, currentFD, &current)
	closeErr := store.deps.close(cleanup, currentFD)
	if err := errors.Join(statErr, closeErr); err != nil {
		return false, networkAuthorityEffectError("inspect named unpublished managed network stage", err)
	}
	if !sameNetworkAuthorityRecordStat(pinned, current) {
		return false, networkAuthorityCorruptError("unpublished managed network stage changed before cleanup", nil)
	}
	if err := ctx.Err(); err != nil {
		return false, networkAuthorityEffectError("remove unpublished managed network stage", err)
	}
	if err := store.deps.unlinkAt(cleanup, store.stateFD, name, 0); err != nil {
		return true, networkAuthorityEffectError("remove unpublished managed network stage", err)
	}
	return true, nil
}

func unpublishedNetworkStageOpenHow() *unix.OpenHow {
	return &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: networkStoreResolve | unix.RESOLVE_NO_XDEV,
	}
}

func openUnpublishedNetworkStage(
	ctx context.Context,
	store *networkStoreUID,
	name string,
	how *unix.OpenHow,
	maxBytes int64,
) (int, unix.Stat_t, error) {
	fd, err := store.deps.openAt2(ctx, store.stateFD, name, how)
	if err != nil {
		return -1, unix.Stat_t{}, networkAuthorityEffectError("open unpublished managed network stage", err)
	}
	pinned, err := inspectUnpublishedNetworkStage(ctx, store, fd, maxBytes, false)
	if err != nil {
		return -1, unix.Stat_t{}, closeRejectedNetworkStoreFD(ctx, store.deps, fd, err)
	}
	return fd, pinned, nil
}

func inspectUnpublishedNetworkStage(
	ctx context.Context,
	store *networkStoreUID,
	fd int,
	maxBytes int64,
	allowUnlinked bool,
) (unix.Stat_t, error) {
	var pinned unix.Stat_t
	if err := store.deps.fstat(ctx, fd, &pinned); err != nil {
		return unix.Stat_t{}, networkAuthorityEffectError("inspect unpublished managed network stage", err)
	}
	// A crash can leave an empty file with permissions restricted by the writer's umask.
	if pinned.Mode&unix.S_IFMT != unix.S_IFREG || pinned.Mode&07777&^networkStoreRecordMode != 0 ||
		pinned.Uid != store.policy.expectedUID || pinned.Gid != store.policy.expectedGID ||
		(pinned.Nlink != 1 && !(allowUnlinked && pinned.Nlink == 0)) ||
		pinned.Ino == 0 || pinned.Size < 0 || pinned.Size > maxBytes {
		return unix.Stat_t{}, networkAuthorityCorruptError("unsafe unpublished managed network stage", nil)
	}
	return pinned, nil
}

// The network ID and both digests have a fixed width. Bound even interrupted writes to this owner's plan size.
func recoverManagedRetirementStages(ctx context.Context, store *networkStoreUID, names []string) error {
	fixed := strings.Repeat("0", 64)
	raw, err := json.Marshal(managedNetworkRetirement{
		Schema: 1, OwnerUID: store.uid, NetworkID: NetworkID(fixed), NetworkDigest: fixed, FloatingIPDigest: fixed,
	})
	if err != nil {
		return networkAuthorityCorruptError("encode network removal plan size bound", err)
	}
	_, err = recoverManagedNetworkStages(ctx, store, names, int64(len(raw)))
	return err
}
