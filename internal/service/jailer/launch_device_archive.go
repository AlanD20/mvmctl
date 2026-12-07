package jailer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"golang.org/x/sys/unix"

	"mvmctl/internal/service/network"
)

// A stopped archive is indexed by the retained instance authority, never by a
// caller cache or SQLite row. Unavailable is durable: uncertain hotplug state
// must prevent capture without preventing termination and jail cleanup.
type stoppedVMLaunchDevices struct {
	Schema           uint32                   `json:"schema"`
	OwnerUID         uint32                   `json:"owner_uid"`
	VMID             string                   `json:"vm_id"`
	LaunchGeneration uint64                   `json:"launch_generation"`
	Source           *vmLaunchDeviceAuthority `json:"source"`
}

func openStoppedVMDeviceDirectory(ctx context.Context, ownerUID uint32, create bool) (_ int, returnErr error) {
	if ownerUID == 0 {
		return -1, instanceValidationError("stopped device owner is invalid")
	}
	deps, policy := realInstanceAuthorityDeps(), productionInstanceAuthorityPolicy()
	fd, err := unix.Open("/", instanceDirectoryFlags, 0)
	if err != nil {
		return -1, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, unix.Close(fd))
		}
	}()
	if err := verifyInstanceDirectory(ctx, deps, fd, "root", policy, instanceAncestorDirectory); err != nil {
		return -1, err
	}
	for index, name := range []string{"var", "lib", "mvmctl", "launch-devices", strconv.FormatUint(uint64(ownerUID), 10)} {
		class := instanceAncestorDirectory
		if index == 2 {
			class = instanceStateBaseDirectory
		} else if index > 2 {
			class = instancePrivateDirectory
		}
		next, err := openInstanceDirectory(ctx, deps, fd, name, create && index >= 2, class, policy)
		if err != nil {
			return -1, err
		}
		old := fd
		fd = next
		if create && index >= 2 {
			// A prior mkdir may be visible without a durable link in this parent.
			if err := deps.fsync(ctx, old); err != nil {
				return -1, errors.Join(err, unix.Close(old))
			}
		}
		if err := unix.Close(old); err != nil {
			return -1, err
		}
	}
	return fd, nil
}

func readStoppedVMDeviceRecord(
	ctx context.Context,
	directory int,
	record instanceRecord,
	policy instanceAuthorityPolicy,
) (_ *stoppedVMLaunchDevices, returnErr error) {
	if !vmIDPattern.MatchString(record.vmID) {
		return nil, instanceValidationError("stopped device VM is invalid")
	}
	fd, err := unix.Openat2(
		directory,
		record.vmID+".json",
		&unix.OpenHow{Flags: instanceReadFlags | unix.O_NONBLOCK, Resolve: managedVMResourceResolveFlags},
	)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	deps := realManagedFirecrackerConfigDeps()
	before, err := stableManagedVMConfigStat(ctx, deps, fd)
	if err != nil {
		return nil, err
	}
	if before.mode != unix.S_IFREG|0600 || before.uid != policy.expectedUID || before.gid != policy.expectedGID ||
		before.nlink != 1 ||
		before.size == 0 ||
		before.size > uint64(launchDeviceAuthorityMaxBytes+1024) {
		return nil, instanceStateError(record.vmID, "stopped device archive metadata is not admitted")
	}
	raw, err := readLaunchDeviceBytes(ctx, fd, int(before.size))
	if err != nil {
		return nil, err
	}
	after, err := stableManagedVMConfigStat(ctx, deps, fd)
	if err != nil {
		return nil, err
	}
	if before != after {
		return nil, instanceStateError(record.vmID, "stopped device archive changed during read")
	}
	var archive stoppedVMLaunchDevices
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&archive); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(archive)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(raw, canonical) || archive.Schema != 1 || archive.OwnerUID != record.ownerUID ||
		archive.VMID != record.vmID ||
		archive.LaunchGeneration == 0 ||
		archive.LaunchGeneration > record.launchGeneration {
		return nil, instanceStateError(record.vmID, "stopped device archive binding is not admitted")
	}
	if archive.Source != nil {
		if err := archive.Source.validate(); err != nil {
			return nil, err
		}
		if archive.Source.OwnerUID != archive.OwnerUID || archive.Source.VMID != archive.VMID ||
			archive.Source.LaunchGeneration != archive.LaunchGeneration {
			return nil, instanceStateError(record.vmID, "stopped device source differs from archive binding")
		}
		if archive.LaunchGeneration == record.launchGeneration {
			if err := record.requireRelease(archive.Source.releaseIdentity()); err != nil {
				return nil, err
			}
		}
	}
	return &archive, nil
}

func readStoppedVMLaunchDeviceAuthority(
	ctx context.Context,
	vmLock *vmAuthorityLease,
	record instanceRecord,
) (_ vmLaunchDeviceAuthority, returnErr error) {
	if record.lifecycle != instanceLifecycleCleaned {
		return vmLaunchDeviceAuthority{}, instanceStateError(
			record.vmID,
			"stopped capture requires cleaned instance authority",
		)
	}
	fd, err := openStoppedVMDeviceDirectory(ctx, record.ownerUID, false)
	if err != nil {
		return vmLaunchDeviceAuthority{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	archive, err := readStoppedVMDeviceRecord(ctx, fd, record, productionInstanceAuthorityPolicy())
	if err != nil {
		return vmLaunchDeviceAuthority{}, err
	}
	if archive == nil || archive.Source == nil {
		return vmLaunchDeviceAuthority{}, instanceStateError(
			record.vmID,
			"stopped device inventory is unavailable for this launch",
		)
	}
	if archive.LaunchGeneration != record.launchGeneration {
		if record.topologyCheckpoint == nil || record.topologyCheckpoint.Generation != archive.LaunchGeneration {
			return vmLaunchDeviceAuthority{}, instanceStateError(
				record.vmID, "stopped device inventory is unavailable for this launch",
			)
		}
		hold, err := retainLifecyclePriorBootHold(ctx, vmLock)
		if err != nil {
			return vmLaunchDeviceAuthority{}, err
		}
		defer func() { returnErr = errors.Join(returnErr, hold.Release(context.WithoutCancel(ctx))) }()
		observed, err := network.ObserveVMTopology(ctx, hold, record.networkPlacement)
		if err != nil {
			return vmLaunchDeviceAuthority{}, err
		}
		if !record.hasUntouchedTopology(observed) {
			return vmLaunchDeviceAuthority{}, instanceStateError(
				record.vmID, "stopped device inventory no longer matches the retained topology",
			)
		}
		if err := network.VerifyUnusedVMTopology(ctx, hold); err != nil {
			return vmLaunchDeviceAuthority{}, err
		}
		if err := record.requireRelease(archive.Source.releaseIdentity()); err != nil {
			return vmLaunchDeviceAuthority{}, err
		}
	}
	return *archive.Source, nil
}

// Called with the VM lock and a root descriptor after all VM processes exited,
// before either the hotplug journal or immutable child manifest is removed.
func archiveStoppedVMLaunchDevices(ctx context.Context, record instanceRecord, rootFD int) (returnErr error) {
	if record.lifecycle != instanceLifecycleCleaning {
		return instanceStateError(record.vmID, "device archival requires cleaning authority")
	}
	directory, err := openStoppedVMDeviceDirectory(ctx, record.ownerUID, true)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(directory)) }()
	dirs := &instanceUIDDirectories{
		deps:    realInstanceAuthorityDeps(),
		policy:  productionInstanceAuthorityPolicy(),
		uid:     record.ownerUID,
		stateFD: directory,
	}
	return archiveStoppedVMDeviceRecord(ctx, dirs, record, rootFD)
}

func archiveStoppedVMDeviceRecord(
	ctx context.Context,
	dirs *instanceUIDDirectories,
	record instanceRecord,
	rootFD int,
) (returnErr error) {
	directory := dirs.stateFD
	existing, err := readStoppedVMDeviceRecord(ctx, directory, record, dirs.policy)
	if err != nil {
		return err
	}
	if existing != nil && existing.LaunchGeneration == record.launchGeneration {
		// The exact file was synced before rename, but its directory may not have been.
		return dirs.deps.fsync(ctx, directory)
	}
	archive := stoppedVMLaunchDevices{
		Schema:           1,
		OwnerUID:         record.ownerUID,
		VMID:             record.vmID,
		LaunchGeneration: record.launchGeneration,
	}
	metadata, sourceErr := readSnapshotVMLaunchDevices(ctx, record, rootFD)
	if sourceErr == nil {
		archive.Source = &metadata
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(archive)
	if err != nil {
		return err
	}
	if len(raw) > launchDeviceAuthorityMaxBytes+1024 {
		return instanceValidationError("stopped device archive exceeds its record bound")
	}
	name, temp, err := createInstanceRecordTemp(ctx, dirs)
	if err != nil {
		return err
	}
	open, published := true, false
	cleanupCtx := context.WithoutCancel(ctx)
	defer func() {
		if open {
			returnErr = errors.Join(returnErr, dirs.deps.close(cleanupCtx, temp))
		}
		if !published {
			returnErr = errors.Join(returnErr, dirs.deps.unlinkAt(cleanupCtx, directory, name, 0))
		}
	}()
	if err := writeAllInstanceRecord(ctx, dirs.deps, temp, raw); err != nil {
		return err
	}
	if err := errors.Join(
		dirs.deps.fchown(ctx, temp, int(dirs.policy.expectedUID), int(dirs.policy.expectedGID)),
		dirs.deps.fchmod(ctx, temp, 0600),
		dirs.deps.fsync(ctx, temp),
	); err != nil {
		return err
	}
	open = false
	if err := dirs.deps.close(cleanupCtx, temp); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := dirs.inspectRecordTarget(ctx, record.vmID); err != nil {
		return err
	}
	if err := dirs.deps.renameAt(ctx, directory, name, directory, record.vmID+".json"); err != nil {
		return err
	}
	published = true
	return dirs.deps.fsync(ctx, directory)
}

func removeStoppedVMLaunchDeviceAuthority(ctx context.Context, record instanceRecord) (returnErr error) {
	if record.lifecycle != instanceLifecycleCleaned {
		return instanceStateError(record.vmID, "device archive removal requires cleaned authority")
	}
	fd, err := openStoppedVMDeviceDirectory(ctx, record.ownerUID, false)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	directory := &instanceUIDDirectories{
		deps: realInstanceAuthorityDeps(), policy: productionInstanceAuthorityPolicy(),
		uid: record.ownerUID, stateFD: fd,
	}
	return removeStoppedVMDeviceRecord(ctx, directory, record)
}

func removeStoppedVMDeviceRecord(ctx context.Context, directory *instanceUIDDirectories, record instanceRecord) error {
	if directory.uid != record.ownerUID {
		return instanceStateError(record.vmID, "device archive removal owner differs from admitted directory")
	}
	archive, err := readStoppedVMDeviceRecord(ctx, directory.stateFD, record, directory.policy)
	if err != nil {
		return err
	}
	if archive != nil {
		if err := directory.deps.unlinkAt(ctx, directory.stateFD, record.vmID+".json", 0); err != nil {
			return err
		}
	}
	// A prior unlink may have succeeded before its parent sync failed. The
	// same admitted directory must be synced before retirement can complete.
	return directory.deps.fsync(ctx, directory.stateFD)
}
