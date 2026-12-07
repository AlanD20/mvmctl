package api

import (
	"context"
	"slices"

	"mvmctl/internal/core/binary"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

func (op *Operation) observeReleaseSlots(
	ctx context.Context,
	slots []jailer.ReleaseSlot,
) ([]jailer.TrustedReleaseObservation, error) {
	request := jailer.TrustedReleaseObserveRequest{Slots: slots}
	return op.observeTrustedReleases(ctx, request)
}

func (op *Operation) observeTrustedReleases(
	ctx context.Context, request jailer.TrustedReleaseObserveRequest,
) ([]jailer.TrustedReleaseObservation, error) {
	if op.trustedReleaseClient == nil {
		return nil, errs.New(errs.CodeInternal, "trusted release client is not configured")
	}
	result, err := op.trustedReleaseClient.Observe(ctx, request)
	if err != nil {
		return nil, err
	}
	if err := result.Validate(request); err != nil {
		return nil, err
	}
	return result.Releases, nil
}

func (op *Operation) reconcileMutatedRelease(
	ctx context.Context,
	slot jailer.ReleaseSlot,
	pull *jailer.TrustedReleaseInstallResult,
	setDefault bool,
) (pair *model.BinaryPair, matchesPull bool, returnErr error) {
	returnErr = op.Repos.Binary.WriteReleaseProjection(ctx, func(writer binary.ReleaseProjectionWriter) error {
		var err error
		pair, matchesPull, err = op.writeMutatedReleaseProjection(ctx, writer, slot, pull, setDefault)
		return err
	})
	return pair, matchesPull, returnErr
}

func (op *Operation) writeMutatedReleaseProjection(
	ctx context.Context, writer binary.ReleaseProjectionWriter, slot jailer.ReleaseSlot,
	pull *jailer.TrustedReleaseInstallResult, setDefault bool,
) (*model.BinaryPair, bool, error) {
	releases, err := op.observeReleaseSlots(ctx, []jailer.ReleaseSlot{slot})
	if err != nil {
		return nil, false, err
	}
	manifest := releases[0].Manifest
	if manifest == nil {
		return nil, false, writer.RemoveReleaseProjection(ctx, slot.Architecture, slot.Version)
	}
	matchesPull := pull != nil && manifest.ArchiveSHA256 == pull.ArchiveSHA256 &&
		manifest.Firecracker == pull.Firecracker && manifest.Jailer == pull.Jailer
	pair := binaryPairFromTrustedRelease(jailer.TrustedReleaseInstallResult{
		Slot: slot, Firecracker: manifest.Firecracker, Jailer: manifest.Jailer,
	})
	if matchesPull {
		defaultBinary, err := writer.GetDefault(ctx, "firecracker", slot.Architecture)
		if err != nil {
			return pair, matchesPull, err
		}
		setDefault = setDefault || defaultBinary == nil || defaultBinary.Version == slot.Version
	}
	pair.Firecracker.IsDefault = matchesPull && setDefault
	pair.Jailer.IsDefault = pair.Firecracker.IsDefault
	return pair, matchesPull, writer.ReplaceReleaseProjection(ctx, slot.Architecture, slot.Version, pair,
		pair.Firecracker.IsDefault)
}

func supersededReleasePull(slot jailer.ReleaseSlot) *errs.DomainError {
	return errs.New(errs.CodeBinaryPullFailed, "the release slot changed after the root install completed",
		errs.WithClass(errs.ClassConflict), errs.WithEntity(slot.Version))
}

// refreshKnownReleases retains local membership when another cache removes the host release.
// Its next observation can revive the same row if that release is installed again.
func (op *Operation) refreshKnownReleases(ctx context.Context, architecture string) error {
	if op.trustedReleaseClient == nil {
		return nil
	}
	initial, err := op.Repos.Binary.ListAll(ctx, architecture)
	if err != nil || len(initial) == 0 {
		return err
	}
	return op.Repos.Binary.WriteReleaseProjection(ctx, func(writer binary.ReleaseProjectionWriter) error {
		items, err := writer.ListAll(ctx, architecture)
		if err != nil {
			return err
		}
		known := make(map[string]model.BinaryPair)
		slots := make([]jailer.ReleaseSlot, 0)
		for _, item := range items {
			pair, exists := known[item.Version]
			if !exists {
				slots = append(slots, jailer.ReleaseSlot{Version: item.Version, Architecture: architecture})
			}
			switch item.Type {
			case "firecracker":
				pair.Firecracker = item
			case "jailer":
				pair.Jailer = item
			}
			known[item.Version] = pair
		}
		for batch := range slices.Chunk(slots, jailer.TrustedReleaseObserveLimit) {
			releases, err := op.observeReleaseSlots(ctx, batch)
			if err != nil {
				return err
			}
			for _, release := range releases {
				if err := reconcileKnownRelease(ctx, writer, known[release.Slot.Version], release); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func reconcileKnownRelease(
	ctx context.Context,
	writer binary.ReleaseProjectionWriter,
	known model.BinaryPair,
	release jailer.TrustedReleaseObservation,
) error {
	slot := release.Slot
	if release.Manifest == nil {
		return writer.MarkReleaseProjectionAbsent(ctx, slot.Architecture, slot.Version)
	}
	pair := binaryPairFromTrustedRelease(jailer.TrustedReleaseInstallResult{
		Slot: slot, Firecracker: release.Manifest.Firecracker, Jailer: release.Manifest.Jailer,
	})
	if known.Firecracker != nil && known.Firecracker.IsPresent && known.Firecracker.ID == pair.Firecracker.ID &&
		known.Jailer != nil && known.Jailer.IsPresent && known.Jailer.ID == pair.Jailer.ID {
		return nil
	}
	return writer.ReplaceReleaseProjection(ctx, slot.Architecture, slot.Version, pair, false)
}
