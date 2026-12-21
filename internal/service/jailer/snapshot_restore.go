package jailer

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// preparedSnapshotRestore is constructed only from a locked immutable root capture.
// No caller-supplied paths, device configuration, or network overrides enter this capability.
type preparedSnapshotRestore struct {
	snapshotID       string
	ownerUID         uint32
	cacheIdentity    managedCacheIdentity
	targetVMID       string
	metadata         snapshotCaptureRecord
	memoryFD         int
	stateFD          int
	rootfs           *protectedBackingLease
	kernel           *protectedBackingLease
	cloudInit        *protectedBackingLease
	volumes          []preparedSnapshotVolume
	artifacts        map[string]int
	backings         []*protectedBackingLease
	backingsPrepared bool
	resume           bool
	registered       bool
	completed        bool
	noCommit         bool
	sourceDirectory  *os.File
	released         bool
	releaseErr       error
}

type preparedSnapshotVolume struct {
	guestDriveID string
	path         string
	selection    VMLaunchVolume
	backing      *protectedBackingLease
}

func prepareSnapshotRestore(
	ctx context.Context,
	cache *managedCacheLease,
	request VMSnapshotRestoreRequest,
) (prepared *preparedSnapshotRestore, returnErr error) {
	store, entry, err := openRestoreSnapshotEntry(ctx, cache, request.SnapshotID)
	if err != nil {
		return nil, err
	}
	var candidate *preparedSnapshotRestore
	defer func() {
		cleanupCtx := context.WithoutCancel(ctx)
		returnErr = errors.Join(returnErr, entry.Release(cleanupCtx), store.Release(cleanupCtx))
		if returnErr != nil {
			returnErr = errors.Join(returnErr, candidate.Release(cleanupCtx))
			prepared = nil
		}
	}()
	metadata, err := entry.readRecord(ctx, cache.ownerUID)
	if err != nil {
		return nil, err
	}
	if err := validateManagedVMCgroupLimits(metadata.Source.CgroupLimits); err != nil {
		return nil, err
	}
	if protectedCacheIdentity(metadata.Source.Rootfs.cacheIdentity) != protectedCacheIdentity(cache.identity) {
		return nil, instanceValidationError("restore cache differs from immutable capture identity")
	}
	if metadata.GuestControl != nil {
		if _, err := readBoundGuestControlCredential(ctx, cache, *metadata.GuestControl); err != nil {
			return nil, err
		}
	}
	candidate = &preparedSnapshotRestore{
		snapshotID:    request.SnapshotID,
		ownerUID:      cache.ownerUID,
		cacheIdentity: cache.identity,
		targetVMID:    request.VMID,
		metadata:      metadata,
		memoryFD:      -1,
		stateFD:       -1,
		artifacts:     make(map[string]int),
		resume:        request.Resume,
	}
	for _, artifact := range metadata.Artifacts {
		fd, err := entry.openArtifact(ctx, artifact)
		if err != nil {
			return nil, err
		}
		candidate.artifacts[artifact.Name] = fd
		if artifact.Name == "memory" {
			candidate.memoryFD = fd
		}
		if artifact.Name == "vmstate" {
			candidate.stateFD = fd
		}
	}
	for _, source := range metadata.Source.Volumes {
		selection := VMLaunchVolume{
			ID:            crypto.VolumeID(request.VMID+"-"+source.GuestDriveID, request.SnapshotID),
			Format:        model.VolumeFormatRaw,
			ExpectedBytes: source.Selection.ExpectedBytes,
			CacheType:     source.Selection.CacheType,
			ReadOnly:      source.Selection.ReadOnly,
		}
		candidate.volumes = append(candidate.volumes, preparedSnapshotVolume{
			guestDriveID: source.GuestDriveID, path: source.Path, selection: selection,
		})
	}
	// Keep the admitted inode pinned across the handoff without holding the snapshot lock.
	sourceDirectory, err := unix.FcntlInt(uintptr(entry.directoryFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	candidate.sourceDirectory = os.NewFile(uintptr(sourceDirectory), "restore-source")
	return candidate, nil
}

func snapshotArtifactMode(name string) uint32 {
	if name == "memory" || name == "vmstate" {
		return 0444
	}
	return 0400
}

func (entry *snapshotStoreEntry) openArtifact(ctx context.Context, artifact snapshotArtifact) (_ int, returnErr error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	fd, err := unix.Openat2(entry.directoryFD, artifact.Name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: managedVMResourceResolveFlags,
	})
	if err != nil {
		return -1, err
	}
	var stat unix.Stat_t
	err = unix.Fstat(fd, &stat)
	if err == nil && (stat.Mode != unix.S_IFREG|snapshotArtifactMode(artifact.Name) || stat.Uid != 0 || stat.Gid != 0 ||
		stat.Nlink != 1 || stat.Size < 1 || uint64(stat.Size) != artifact.Bytes || uint64(stat.Dev) != artifact.Device || stat.Ino != artifact.Inode) {
		err = instanceValidationError("immutable snapshot artifact differs from captured identity")
	}
	if err != nil {
		return -1, errors.Join(err, unix.Close(fd))
	}
	return fd, nil
}

// CALLER MUST HOLD: the newly registered target VM authority, before child release.
func (prepared *preparedSnapshotRestore) prepareBackings(
	ctx context.Context,
	cache *managedCacheLease,
) (returnErr error) {
	if prepared.released || !prepared.registered || cache.ownerUID != prepared.ownerUID ||
		cache.identity != prepared.cacheIdentity ||
		prepared.backingsPrepared {
		return instanceValidationError("restore backing preparation is outside the registered transaction")
	}
	prepared.backingsPrepared = true
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, prepared.releaseBackings(context.WithoutCancel(ctx)))
		}
	}()
	items := []restoreBackingSelection{
		{kind: protectedBackingRootfs, id: prepared.targetVMID, artifact: "rootfs.img"},
		{kind: protectedBackingKernel, id: prepared.metadata.Source.KernelID, artifact: "kernel"},
	}
	if prepared.metadata.Source.CloudInit {
		items = append(
			items,
			restoreBackingSelection{
				kind:     protectedBackingCloudInit,
				id:       prepared.targetVMID,
				artifact: "cloud-init.iso",
			},
		)
	}
	for index, volume := range prepared.volumes {
		if err := validateVMVolumeResourceSpec(volume.selection.private()); err != nil {
			return err
		}
		items = append(
			items,
			restoreBackingSelection{
				kind:        protectedBackingVolume,
				id:          volume.selection.ID,
				artifact:    "volume-" + volume.guestDriveID + ".raw",
				volumeIndex: index,
			},
		)
	}
	slices.SortFunc(
		items,
		func(a, b restoreBackingSelection) int { return strings.Compare(a.kind+"/"+a.id, b.kind+"/"+b.id) },
	)
	for index := range items {
		item := &items[index]
		source, found := prepared.artifacts[item.artifact]
		if !found {
			return instanceValidationError("restore backing artifact is absent")
		}
		item.sourceFD = source
		for _, artifact := range prepared.metadata.Artifacts {
			if artifact.Name == item.artifact {
				item.bytes = artifact.Bytes
				break
			}
		}
		minimum, maximum := managedVMRootfsMinBytes, managedVMRootfsMaxBytes
		switch item.kind {
		case protectedBackingKernel:
			minimum, maximum = managedVMKernelMinBytes, managedVMKernelMaxBytes
		case protectedBackingCloudInit:
			minimum, maximum = managedVMCloudInitMinBytes, managedVMCloudInitMaxBytes
		case protectedBackingVolume:
			minimum, maximum = item.bytes, item.bytes
		}
		if !isCanonicalManagedResourceID(item.id, protectedKindIDLength(item.kind)) ||
			item.bytes < minimum || item.bytes > maximum {
			return managedVMResourceValidationError("restored backing selection is outside policy")
		}
		if err := validateRestoredBackingSource(ctx, source, item.bytes); err != nil {
			return err
		}
	}
	admissions, err := acquireRestoredBackingSet(ctx, cache, items)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, releaseRestoredBackingAdmissions(context.WithoutCancel(ctx), admissions))
	}()
	for index, item := range items {
		lease, err := restoreAdmittedBacking(ctx, admissions[index], item.sourceFD, item.bytes)
		switch item.kind {
		case protectedBackingRootfs:
			prepared.rootfs = lease
			if lease != nil && err == nil && prepared.metadata.GuestControl != nil {
				receipt := *prepared.metadata.GuestControl
				next := lease.record
				next.GuestControl = &receipt
				if writeErr := writeProtectedRecord(ctx, lease.metadataFD, "record.json", next); writeErr != nil {
					err = writeErr
				} else {
					lease.record = next
				}
			}
		case protectedBackingKernel:
			prepared.kernel = lease
		case protectedBackingCloudInit:
			prepared.cloudInit = lease
		case protectedBackingVolume:
			volume := &prepared.volumes[item.volumeIndex]
			volume.backing = lease
			if err == nil {
				err = lease.recordSnapshotDrive(ctx, prepared.targetVMID, volume.guestDriveID)
			}
		}
		if lease != nil {
			prepared.backings = append(prepared.backings, lease)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (prepared *preparedSnapshotRestore) launchRequest(cacheRoot string) VMLaunchRequest {
	source := prepared.metadata.Source
	config := source.Config
	request := VMLaunchRequest{
		VMID:             prepared.targetVMID,
		CacheRoot:        cacheRoot,
		KernelID:         source.KernelID,
		RootfsBytes:      source.Rootfs.bytes,
		Release:          source.Release,
		NetworkPlacement: source.NetworkPlacement,
		NetworkID:        source.NetworkID,
		GuestIPv4:        source.GuestIPv4,
		GuestMAC:         source.GuestMAC,
		BootArgs:         config.BootSource.BootArgs,
		VCPUs:            config.MachineConfig.VCPUCount,
		MemoryMiB:        config.MachineConfig.MemSizeMiB,
		SMT:              config.MachineConfig.SMT,
		TrackDirtyPages:  config.MachineConfig.TrackDirtyPages,
		RootfsCacheType:  config.Drives[0].CacheType,
		CloudInit:        source.CloudInit,
		Logging:          config.Logger != nil,
		Metrics:          config.Metrics != nil,
		CPUConfig:        config.CPUConfig,
		CgroupLimits:     source.CgroupLimits,
		PCIEnabled:       source.PCIEnabled,
		NestedVirt:       source.NestedVirt,
	}
	if config.Logger != nil {
		request.LogLevel = config.Logger.Level
	}
	if config.Vsock != nil {
		cid := config.Vsock.GuestCID
		request.VsockCID = &cid
	}
	for _, volume := range prepared.volumes {
		request.Volumes = append(request.Volumes, volume.selection)
	}
	return request
}

func (prepared *preparedSnapshotRestore) releaseDescriptors(ctx context.Context) error {
	result := prepared.releaseBackings(ctx)
	for name, fd := range prepared.artifacts {
		result = errors.Join(result, unix.Close(fd))
		delete(prepared.artifacts, name)
	}
	prepared.memoryFD, prepared.stateFD = -1, -1
	if prepared.sourceDirectory != nil {
		result = errors.Join(result, prepared.sourceDirectory.Close())
		prepared.sourceDirectory = nil
	}
	return result
}

func (prepared *preparedSnapshotRestore) releaseBackings(ctx context.Context) error {
	var result error
	for i := len(prepared.backings) - 1; i >= 0; i-- {
		result = errors.Join(result, prepared.backings[i].Release(ctx))
	}
	prepared.backings = nil
	return result
}

func (prepared *preparedSnapshotRestore) Release(ctx context.Context) error {
	if prepared == nil {
		return nil
	}
	if prepared.released {
		return prepared.releaseErr
	}
	prepared.releaseErr = prepared.releaseDescriptors(context.WithoutCancel(ctx))
	prepared.released = true
	return prepared.releaseErr
}

// Restore consumes only root-captured configuration and independent target backing.
func (server *VMSnapshotServer) Restore(
	ctx context.Context,
	ownerUID, ownerGID uint32,
	request VMSnapshotRestoreRequest,
) (result model.SnapshotRestoreResult, returnErr error) {
	if err := request.Validate(); err != nil {
		return model.SnapshotRestoreResult{}, err
	}
	defer func() {
		if returnErr != nil && result.VMID == request.VMID {
			returnErr = errs.WrapMsg(errs.CodeSnapshotRestoreFailed, "VM restored; restore finalization is pending",
				returnErr, errs.WithEntity(request.VMID),
				errs.WithDetails(map[string]any{SnapshotRestoreConfirmedDetail: true}))
		}
	}()
	if request.RecoverOnly {
		return server.recoverSnapshotRestore(ctx, instanceCaller{uid: ownerUID, gid: ownerGID}, request)
	}
	caller := instanceCaller{uid: ownerUID, gid: ownerGID}
	cache, err := pinSnapshotCache(ctx, caller, request.CacheRoot)
	if err != nil {
		return model.SnapshotRestoreResult{}, snapshotRestoreNoCommit(request.VMID, err)
	}
	defer func() { returnErr = errors.Join(returnErr, cache.Release(context.WithoutCancel(ctx))) }()
	prepared, err := prepareSnapshotRestore(ctx, cache, request)
	if err != nil {
		return model.SnapshotRestoreResult{}, snapshotRestoreNoCommit(request.VMID, err)
	}
	defer func() {
		releaseErr := prepared.Release(context.WithoutCancel(ctx))
		if returnErr != nil && prepared.noCommit && releaseErr == nil {
			returnErr = snapshotRestoreNoCommit(request.VMID, returnErr)
		}
		returnErr = errors.Join(returnErr, releaseErr)
	}()
	launch, err := NewVMLifecycleServer().launchSnapshot(ctx, caller, prepared.launchRequest(request.CacheRoot), prepared)
	if err != nil && !prepared.completed {
		return model.SnapshotRestoreResult{}, WithLaunchFailureReceipt(err, launch)
	}
	return prepared.result(launch), err
}

func (prepared *preparedSnapshotRestore) result(launch VMLaunchResult) model.SnapshotRestoreResult {
	result := model.SnapshotRestoreResult{VMID: launch.VMID, PID: launch.PID, StartTimeTicks: launch.StartTimeTicks,
		LaunchGeneration: launch.LaunchGeneration, Configuration: prepared.metadata.projection(!prepared.resume),
		Volumes: make([]model.SnapshotRestoredVolume, 0, len(prepared.volumes))}
	for _, volume := range prepared.volumes {
		result.Volumes = append(result.Volumes, model.SnapshotRestoredVolume{
			ID: volume.selection.ID, GuestDriveID: volume.guestDriveID, Bytes: volume.selection.ExpectedBytes,
			ReadOnly: volume.selection.ReadOnly, CacheType: volume.selection.CacheType})
	}
	return result
}

func snapshotRestoreNoCommit(vmID string, err error) error {
	return errs.WrapMsg(errs.CodeSnapshotRestoreFailed, "snapshot restore did not register the target", err,
		errs.WithEntity(vmID), errs.WithDetails(map[string]any{SnapshotRestoreNoCommitDetail: true}))
}
