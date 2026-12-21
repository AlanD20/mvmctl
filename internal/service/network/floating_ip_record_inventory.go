package network

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

// floatingIPInventoryNames observes only published records. Read-only callers can recognize an
// unpublished stage but must retain all files. Recovery requires the host-global firewall mutation
// lock or exclusive host admission through the inventory scan.
func floatingIPInventoryNames(ctx context.Context, store *networkStoreUID, recoverStages bool) ([]string, error) {
	names, err := store.deps.readDirNames(ctx, store.stateFD)
	if err != nil {
		return nil, networkAuthorityEffectError("enumerate floating-IP inventory", err)
	}
	if recoverStages {
		return recoverManagedNetworkStages(ctx, store, names, maxNetworkAuthorityRecordBytes)
	}
	remaining := names[:0]
	for _, name := range names {
		if !networkStoreTempNamePattern.MatchString(name) {
			remaining = append(remaining, name)
			continue
		}
		fd, err := store.deps.openAt2(ctx, store.stateFD, name, unpublishedNetworkStageOpenHow())
		if errors.Is(err, unix.ENOENT) {
			continue // The writer published or aborted the stage after enumeration.
		}
		if err != nil {
			return nil, networkAuthorityEffectError("open unpublished floating-IP stage", err)
		}
		_, err = inspectUnpublishedNetworkStage(ctx, store, fd, maxNetworkAuthorityRecordBytes, true)
		if err := appendNetworkAuthorityError(err, "close unpublished floating-IP stage",
			store.deps.close(context.WithoutCancel(ctx), fd)); err != nil {
			return nil, err
		}
	}
	return remaining, nil
}
