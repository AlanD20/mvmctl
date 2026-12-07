package network

import "context"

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
		fd, _, err := openUnpublishedNetworkStage(ctx, store, name, unpublishedNetworkStageOpenHow(),
			maxNetworkAuthorityRecordBytes)
		if err != nil {
			return nil, err
		}
		if err := store.deps.close(context.WithoutCancel(ctx), fd); err != nil {
			return nil, networkAuthorityEffectError("close unpublished floating-IP stage", err)
		}
	}
	return remaining, nil
}
