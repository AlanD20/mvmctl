package jailer

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
)

type protectedMutablePreparation struct {
	Store          protectedBackingIdentity `json:"store"`
	Source         protectedBackingIdentity `json:"source"`
	SnapshotSource bool                     `json:"snapshot_source"`
}

func validMutablePreparation(kind string, preparation protectedMutablePreparation) bool {
	if preparation.Store.Inode == 0 || preparation.Store.Size != 0 ||
		preparation.Source.Inode == 0 || preparation.Source.Size <= 0 {
		return false
	}
	size := uint64(preparation.Source.Size)
	switch kind {
	case protectedBackingRootfs:
		return size >= managedVMRootfsMinBytes && size <= managedVMRootfsMaxBytes
	case protectedBackingCloudInit:
		return size >= managedVMCloudInitMinBytes && size <= managedVMCloudInitMaxBytes
	case protectedBackingVolume:
		return model.ValidateRawVolumeCapacity(size) == nil
	default:
		return false
	}
}

func readProtectedMutableLogical(
	ctx context.Context,
	logical int,
	cache *managedCacheLease,
	kind, id string,
) (protectedLogicalRecord, error) {
	var selector protectedLogicalRecord
	if err := readProtectedRecord(ctx, logical, "logical.json", &selector); err != nil {
		return selector, err
	}
	if err := validateProtectedLogical(selector, cache.ownerUID, kind, id); err != nil {
		return selector, err
	}
	if selector.Cache != protectedCacheIdentity(cache.identity) {
		return selector, managedVMResourceValidationError("mutable backing logical cache conflicts")
	}
	return selector, nil
}

// CALLER MUST HOLD: the logical and object locks and the admitted protected store.
func (admission *protectedBackingAdmission) reserveMutableBacking(
	ctx context.Context,
	selector protectedLogicalRecord,
	expectedBytes uint64,
	snapshotFD int,
) (_ protectedLogicalRecord, returnErr error) {
	source := snapshotFD
	if source < 0 {
		fd, retained, err := openProtectedImportSource(ctx, admission.cache, selector.Kind, selector.ID, expectedBytes)
		if err != nil {
			return selector, err
		}
		defer func() { returnErr = errors.Join(returnErr, closeProtectedFDs(retained)) }()
		source = fd
	}
	identity, err := protectedIdentity(source)
	if err != nil {
		return selector, err
	}
	store, err := protectedIdentity(admission.storeFD)
	if err != nil {
		return selector, err
	}
	store.Size = 0 // Other objects can change the store's directory extent.
	preparation := protectedMutablePreparation{Store: store, Source: identity, SnapshotSource: snapshotFD >= 0}
	if !validMutablePreparation(selector.Kind, preparation) ||
		(expectedBytes != 0 && uint64(identity.Size) != expectedBytes) {
		return selector, managedVMResourceValidationError("mutable backing preparation source conflicts")
	}
	if selector.Mutable != nil {
		if *selector.Mutable != preparation {
			return selector, managedVMResourceValidationError("mutable backing preparation source changed")
		}
		return selector, nil
	}
	if selector.Initialized {
		return selector, managedVMResourceValidationError("initialized protected backing record is missing")
	}
	parent, err := openProtectedDirectory(ctx, admission.storeFD, selector.Kind, true, true)
	if err != nil {
		return selector, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(parent)) }()
	if err := protectedCacheNameAbsent(ctx, parent, selector.ID); err != nil {
		return selector, err
	}
	if err := syncProtectedCacheDirectory(ctx, admission.storeFD); err != nil {
		return selector, err
	}
	// A prior mkdir may be visible after its parent's sync failed.
	for _, directory := range admission.publicationParents {
		if err := syncProtectedCacheDirectory(ctx, directory); err != nil {
			return selector, err
		}
	}
	selector.Mutable = &preparation
	return selector, writeProtectedRecord(ctx, admission.logicalFD, "logical.json", selector)
}

// CALLER MUST HOLD: the logical and object locks. Only a durable preparation in
// the private store can authorize completing the directory reservation.
func materializeMutableBacking(
	ctx context.Context,
	storeFD, logical, metadata int,
	selector protectedLogicalRecord,
	recordExists bool,
	record protectedBackingRecord,
) (_ protectedBackingRecord, returnErr error) {
	if selector.Mutable == nil || selector.Initialized {
		return record, managedVMResourceValidationError("mutable backing preparation is absent")
	}
	store, err := protectedIdentity(storeFD)
	if err != nil {
		return record, err
	}
	if !sameProtectedNode(store, selector.Mutable.Store) {
		return record, managedVMResourceValidationError("mutable backing preparation store changed")
	}
	if err := syncProtectedCacheDirectory(ctx, logical); err != nil {
		return record, err
	}
	parent, err := openProtectedDirectory(ctx, storeFD, selector.Kind, false, true)
	if err != nil {
		return record, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(parent)) }()
	directory, err := openProtectedDirectory(ctx, parent, selector.ID, !recordExists, true)
	if err != nil {
		return record, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(directory)) }()
	node, err := protectedIdentity(directory)
	if err != nil {
		return record, err
	}
	want := protectedBackingRecord{
		Version: 1, Kind: selector.Kind, ID: selector.ID, Owner: selector.Owner, Cache: selector.Cache,
		Directory: node, Phase: "copying", References: []protectedBackingReference{},
		Source: selector.Mutable.Source, SnapshotSource: selector.Mutable.SnapshotSource,
	}
	if recordExists && !matchesMutablePreparationRecord(record, want) {
		return record, managedVMResourceValidationError("mutable backing record differs from preparation")
	}
	names, err := protectedCleanupNames(ctx, directory)
	if err != nil {
		return record, err
	}
	if len(names) != 0 {
		return record, managedVMResourceValidationError("mutable backing preparation directory is not empty")
	}
	if err := errors.Join(
		syncProtectedCacheDirectory(ctx, directory), syncProtectedCacheDirectory(ctx, parent),
	); err != nil {
		return record, err
	}
	if recordExists {
		if err := syncProtectedCacheDirectory(ctx, metadata); err != nil {
			return record, err
		}
	} else {
		if err := writeProtectedRecord(ctx, metadata, "record.json", want); err != nil {
			return record, err
		}
		record = want
	}
	selector.Initialized = true
	selector.Mutable = nil
	return record, writeProtectedRecord(ctx, logical, "logical.json", selector)
}

func matchesMutablePreparationRecord(record, want protectedBackingRecord) bool {
	return record.Version == want.Version && record.Kind == want.Kind && record.ID == want.ID &&
		record.Owner == want.Owner && record.Cache == want.Cache && record.Phase == want.Phase &&
		record.Source == want.Source && record.SnapshotSource == want.SnapshotSource &&
		sameProtectedNode(record.Directory, want.Directory) && record.Backing == (protectedBackingIdentity{}) &&
		record.SourceCTimeSec == 0 && record.SourceCTimeNsec == 0 && record.GrowBytes == 0 &&
		len(record.References) == 0 && len(record.NextReferences) == 0 && record.VolumeAccess == nil &&
		record.SnapshotDrive == nil && record.KernelDigest == "" && record.Generation == 0 &&
		record.InitialRemoval == nil && record.GuestControl == nil
}
