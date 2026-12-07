package network

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/authorityfs"
	"mvmctl/internal/lib/instancerecord"
	"mvmctl/internal/lib/model"
)

// ObserveVMTopology reads the journal under the caller's held VM lock.
// A present journal has a digest only after its cleaned publication is durable.
func ObserveVMTopology(
	ctx context.Context, hold *authorityfs.TopologyHold, placement model.VMNetworkPlacement,
) (_ instancerecord.TopologyCheckpoint, returnErr error) {
	owner, vm, err := hold.Binding()
	if err != nil {
		return instancerecord.TopologyCheckpoint{}, err
	}
	root, err := openNetworkStoreRootMode(ctx, realNetworkStoreDeps(), productionNetworkStorePolicy(), false)
	if errors.Is(err, unix.ENOENT) {
		return instancerecord.TopologyCheckpoint{}, nil
	}
	if err != nil {
		return instancerecord.TopologyCheckpoint{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, root.Release(context.WithoutCancel(ctx))) }()
	uid, err := root.openUID(ctx, owner, false)
	if errors.Is(err, unix.ENOENT) {
		return instancerecord.TopologyCheckpoint{}, nil
	}
	if err != nil {
		return instancerecord.TopologyCheckpoint{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, uid.Release(context.WithoutCancel(ctx))) }()
	switch placement {
	case model.VMNetworkPlacementManaged:
		journal, err := openTopologyJournalMode(ctx, uid, VMID(vm.String()), false)
		if errors.Is(err, unix.ENOENT) {
			return instancerecord.TopologyCheckpoint{}, nil
		}
		if err != nil {
			return instancerecord.TopologyCheckpoint{}, err
		}
		defer func() { returnErr = errors.Join(returnErr, journal.store.Release(context.WithoutCancel(ctx))) }()
		record, found, err := journal.read(ctx)
		if err != nil || !found {
			return instancerecord.TopologyCheckpoint{}, err
		}
		return readTopologyCheckpoint(ctx, journal.store, record.LaunchGeneration, record.Lifecycle == topologyCleaned,
			journal.raw)
	case model.VMNetworkPlacementNetworkless:
		journal, err := openNetworklessJournal(ctx, uid, VMID(vm.String()), false)
		if errors.Is(err, unix.ENOENT) {
			return instancerecord.TopologyCheckpoint{}, nil
		}
		if err != nil {
			return instancerecord.TopologyCheckpoint{}, err
		}
		defer func() { returnErr = errors.Join(returnErr, journal.store.Release(context.WithoutCancel(ctx))) }()
		record, found, err := journal.read(ctx)
		if err != nil || !found {
			return instancerecord.TopologyCheckpoint{}, err
		}
		return readTopologyCheckpoint(
			ctx,
			journal.store,
			record.LaunchGeneration,
			record.Lifecycle == networklessCleaned,
			journal.raw,
		)
	default:
		return instancerecord.TopologyCheckpoint{}, networkAuthorityValidationError("invalid VM topology placement")
	}
}

func readTopologyCheckpoint(
	ctx context.Context, store *networkStoreUID, generation uint64, cleaned bool, raw []byte,
) (instancerecord.TopologyCheckpoint, error) {
	if cleaned {
		// A terminal rename may have succeeded before the old receiver finished syncing its directory.
		if err := store.deps.fsync(ctx, store.stateFD); err != nil {
			return instancerecord.TopologyCheckpoint{}, networkAuthorityEffectError(
				"sync cleaned topology journal",
				err,
			)
		}
	}
	return topologyCheckpoint(generation, cleaned, raw), nil
}

func topologyCheckpoint(generation uint64, cleaned bool, raw []byte) instancerecord.TopologyCheckpoint {
	checkpoint := instancerecord.TopologyCheckpoint{Generation: generation}
	if cleaned {
		digest := sha256.Sum256(raw)
		checkpoint.Digest = hex.EncodeToString(digest[:])
	}
	return checkpoint
}

// VerifyUnusedVMTopology confirms that no namespace or link is present for a launch that never replaced its journal.
func VerifyUnusedVMTopology(ctx context.Context, hold *authorityfs.TopologyHold) error {
	owner, vm, err := hold.Binding()
	if err != nil {
		return err
	}
	key, err := newNamespaceKey(owner, vm.String())
	if err != nil {
		return err
	}
	if err := requireNetworklessNamespaceAbsent(ctx, hold); err != nil {
		return err
	}
	return requireVMHostLinksAbsent(ctx, key, newNamespaceEffect())
}
