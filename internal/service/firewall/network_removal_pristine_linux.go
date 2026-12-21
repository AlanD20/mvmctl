package firewall

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// Pin absent storage without creating any durable firewall state.
func openPristineNetworkRemovalStore(
	ctx context.Context, deps generationRecordStoreDeps, policy generationRecordStorePolicy,
) (*generationRecordStore, error) {
	store, absence, err := openHostResetRecordStoreWithDeps(ctx, deps, policy)
	if err != nil || absence == nil {
		return store, err
	}
	return &generationRecordStore{
		absence: absence,
		state: &generationRecordStoreState{
			deps: absence.deps, retained: absence.retained, directory: -1, active: true,
		},
	}, nil
}

// CALLER MUST HOLD: the global firewall lock. Unexpected entries may be incomplete
// authority publication, even when both canonical filenames are missing.
func inspectPristineNetworkRemoval(
	ctx context.Context, kernel generationKernelApplication, store *generationRecordStore,
) (compiledGeneration, error) {
	empty, err := compileGeneration(generationIntent{})
	if err != nil {
		return compiledGeneration{}, err
	}
	if err := verifyExactCommittedGeneration(ctx, kernel, empty); err != nil {
		return compiledGeneration{}, err
	}
	return empty, store.verifyPristineForNetworkRemoval(ctx)
}

func (store *generationRecordStore) verifyPristineForNetworkRemoval(ctx context.Context) error {
	if store.absence != nil {
		return store.absence.recheck(ctx)
	}
	if err := store.requireEmptyForNetworkRemoval(ctx); err != nil {
		return err
	}
	return recheckHostResetStore(ctx, store)
}

func (store *generationRecordStore) requireEmptyForNetworkRemoval(ctx context.Context) (returnErr error) {
	state := store.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active || state.released {
		return generationAuthorityError("pristine firewall removal store is released", nil, nil)
	}
	// Open a fresh stream so repetition cannot inherit a previous directory offset.
	fd, err := state.deps.openAt2(ctx, state.directory, ".", &unix.OpenHow{
		Flags: generationRecordDirectoryFlags, Resolve: generationRecordManagedResolve,
	})
	if err != nil {
		return preserveGenerationAuthorityError("open pristine firewall removal inventory", err)
	}
	file := os.NewFile(uintptr(fd), "pristine firewall removal inventory")
	defer func() {
		returnErr = appendGenerationCleanupError(returnErr, "close pristine firewall removal inventory", file.Close())
	}()
	names, err := file.Readdirnames(1)
	if len(names) != 0 {
		return generationAuthorityError("pristine firewall removal found existing authority metadata", nil, nil)
	}
	if !errors.Is(err, io.EOF) {
		return generationAuthorityError("read pristine firewall removal inventory", err, nil)
	}
	return nil
}
