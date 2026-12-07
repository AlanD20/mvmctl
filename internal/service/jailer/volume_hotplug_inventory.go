package jailer

import (
	"context"
	"errors"
	"slices"
	"sort"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
)

func (authority *volumeHotplugAuthority) openVolumeTransaction(
	ctx context.Context,
	volumeID string,
	attach *VMLaunchVolume,
) (_ *volumeHotplugTransaction, _ []volumeHotplugRecord, _ vmLaunchDeviceAuthority, returnErr error) {
	instance := authority.locked.record
	inventory, err := readVMLaunchDeviceAuthority(ctx, instance, authority.root)
	if err != nil {
		return nil, nil, vmLaunchDeviceAuthority{}, err
	}
	if err := inventory.admitVolumeCount(0); err != nil {
		return nil, nil, vmLaunchDeviceAuthority{}, err
	}
	// An unaligned capacity is admitted only as an exact retry of a launch or journaled attach.
	var capacityErr error
	var initialRetry bool
	if attach != nil {
		capacityErr = model.ValidateRawVolumeCapacity(attach.ExpectedBytes)
		if capacityErr != nil {
			initialRetry = slices.ContainsFunc(inventory.Volumes, func(volume launchDeviceVolume) bool {
				return volume.Selection == *attach
			})
		}
	}
	create := capacityErr == nil || initialRetry
	volumes, err := openVolumeHotplugDirectory(ctx, authority.root, "volumes", 0755, create)
	if errors.Is(err, unix.ENOENT) && !create {
		return nil, nil, vmLaunchDeviceAuthority{}, capacityErr
	}
	if err != nil {
		return nil, nil, vmLaunchDeviceAuthority{}, err
	}
	journal, err := openVolumeHotplugDirectory(ctx, volumes, volumeHotplugJournalDirectory, 0700, create)
	if errors.Is(err, unix.ENOENT) && !create {
		err = capacityErr
	}
	if err != nil {
		return nil, nil, vmLaunchDeviceAuthority{}, errors.Join(err, unix.Close(volumes))
	}
	transaction := &volumeHotplugTransaction{directory: volumes, journal: journal, source: -1,
		record: volumeHotplugRecord{GuestDriveID: volumeID, Volume: VMLaunchVolume{ID: volumeID}}}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, transaction.close())
		}
	}()
	if capacityErr != nil {
		prior, found, err := readVolumeHotplugRecord(ctx, journal, volumeID+".json")
		if err != nil {
			return nil, nil, vmLaunchDeviceAuthority{}, err
		}
		if (found && (prior.Volume != *attach || (prior.State != "mounting" && prior.State != "attached"))) ||
			(!found && !initialRetry) {
			return nil, nil, vmLaunchDeviceAuthority{}, capacityErr
		}
	}
	records, err := listVolumeHotplugRecords(ctx, journal, instance)
	if err != nil {
		return nil, nil, vmLaunchDeviceAuthority{}, err
	}
	for _, record := range records {
		if record.Volume.ID == volumeID {
			transaction.record = record
			return transaction, records, inventory, nil
		}
	}
	for _, initial := range inventory.Volumes {
		if initial.Selection.ID != volumeID {
			continue
		}
		record := newVolumeHotplugRecord(instance, initial.Selection)
		record.GuestDriveID = initial.GuestDriveID
		record.SourceMajor, record.SourceMinor, record.SourceInode = initial.DeviceMajor, initial.DeviceMinor, initial.Inode
		record.SourceUID, record.SourceGID, record.SourceMode = initial.UID, initial.GID, initial.Mode
		record.Initial, record.State = true, "attached"
		record.TargetDevice, record.TargetInode = initial.TargetDevice, initial.TargetInode
		transaction.record = record
		target, mounted, err := transaction.inspectTarget(ctx)
		if err != nil {
			return nil, nil, vmLaunchDeviceAuthority{}, err
		}
		closeErr := unix.Close(target)
		parent, err := volumeHotplugMountIdentity(ctx, volumes)
		if err != nil {
			return nil, nil, vmLaunchDeviceAuthority{}, errors.Join(err, closeErr)
		}
		if !record.matchesSource(mounted) || mounted.Mnt_id == parent.Mnt_id {
			return nil, nil, vmLaunchDeviceAuthority{}, errors.Join(
				instanceStateError(instance.vmID, "initial volume mount differs from root launch inventory"), closeErr)
		}
		if closeErr != nil {
			return nil, nil, vmLaunchDeviceAuthority{}, closeErr
		}
		transaction.record.MountID = mounted.Mnt_id
	}
	return transaction, records, inventory, nil
}

// Sealed aliases and retained journal aliases remain reserved after detach.
func admitVolumeGuestDriveID(
	selected volumeHotplugRecord,
	inventory vmLaunchDeviceAuthority,
	records []volumeHotplugRecord,
) error {
	for _, initial := range inventory.Volumes {
		if initial.GuestDriveID == selected.GuestDriveID && initial.Selection.ID != selected.Volume.ID {
			return managedVMResourceValidationError("guest drive ID belongs to another launch volume")
		}
	}
	for _, existing := range records {
		if existing.GuestDriveID == selected.GuestDriveID && existing.Volume.ID != selected.Volume.ID {
			return managedVMResourceValidationError("guest drive ID belongs to another hotplug volume")
		}
	}
	return nil
}

func volumeHotplugDesiredCount(
	inventory vmLaunchDeviceAuthority,
	records []volumeHotplugRecord,
	volumeID string,
	attach bool,
) int {
	present := make(map[string]bool, len(inventory.Volumes)+len(records))
	for _, volume := range inventory.Volumes {
		present[volume.Selection.ID] = true
	}
	for _, record := range records {
		present[record.Volume.ID] = record.State != "detached"
	}
	present[volumeID] = attach
	count := 0
	for _, attached := range present {
		if attached {
			count++
		}
	}
	return count
}

// readSnapshotVMLaunchDevices rebuilds the config from the sealed launch and
// completed hotplug records. The caller retains the VM lock and verified jail root.
func readSnapshotVMLaunchDevices(
	ctx context.Context,
	instance instanceRecord,
	rootFD int,
) (vmLaunchDeviceAuthority, error) {
	initial, err := readVMLaunchDeviceAuthority(ctx, instance, rootFD)
	if err != nil {
		return vmLaunchDeviceAuthority{}, err
	}
	records, err := readSnapshotHotplugRecords(ctx, instance, rootFD)
	if err != nil {
		return vmLaunchDeviceAuthority{}, err
	}
	return mergeSnapshotVolumeDevices(instance, initial, records)
}

func readSnapshotHotplugRecords(
	ctx context.Context,
	instance instanceRecord,
	rootFD int,
) (_ []volumeHotplugRecord, returnErr error) {
	volumes, err := openVolumeHotplugDirectory(ctx, rootFD, "volumes", 0755, false)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(volumes)) }()
	journal, err := openVolumeHotplugDirectory(ctx, volumes, volumeHotplugJournalDirectory, 0700, false)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(journal)) }()
	return listVolumeHotplugRecords(ctx, journal, instance)
}

func mergeSnapshotVolumeDevices(
	instance instanceRecord,
	initial vmLaunchDeviceAuthority,
	records []volumeHotplugRecord,
) (vmLaunchDeviceAuthority, error) {
	byID := make(map[string]launchDeviceVolume, len(initial.Volumes)+len(records))
	for _, volume := range initial.Volumes {
		byID[volume.Selection.ID] = volume
	}
	for _, record := range records {
		sealed, inherited := byID[record.Volume.ID]
		if inherited && (sealed.GuestDriveID != record.GuestDriveID || sealed.DeviceMajor != record.SourceMajor ||
			sealed.DeviceMinor != record.SourceMinor || sealed.Inode != record.SourceInode) {
			return vmLaunchDeviceAuthority{}, instanceStateError(
				instance.vmID, "volume journal differs from sealed launch device identity",
			)
		}
		if err := admitVolumeGuestDriveID(record, initial, records); err != nil {
			return vmLaunchDeviceAuthority{}, err
		}
		switch record.State {
		case "detached":
			delete(byID, record.Volume.ID)
		case "attached":
			binding := record.backingBinding(instance)
			if inherited {
				binding.generation = sealed.Backing.generation
			}
			byID[record.Volume.ID] = launchDeviceVolume{
				GuestDriveID: record.GuestDriveID, Path: "/volumes/" + record.GuestDriveID + ".raw",
				Backing:   binding,
				Selection: record.Volume, DeviceMajor: record.SourceMajor, DeviceMinor: record.SourceMinor,
				Inode: record.SourceInode, UID: record.SourceUID, GID: record.SourceGID, Mode: record.SourceMode,
				TargetDevice: record.TargetDevice, TargetInode: record.TargetInode,
			}
		default:
			return vmLaunchDeviceAuthority{}, instanceStateError(
				instance.vmID,
				"volume inventory has an incomplete hotplug transition",
			)
		}
	}
	// Preserve the launch order of inherited drives. The journal binds later
	// additions by identity, so append those in deterministic logical-ID order.
	result := make([]launchDeviceVolume, 0, len(byID))
	for _, launchVolume := range initial.Volumes {
		id := launchVolume.Selection.ID
		if volume, present := byID[id]; present {
			result = append(result, volume)
			delete(byID, id)
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		result = append(result, byID[id])
	}
	initial.Volumes = result
	if err := updateSnapshotDeviceConfig(&initial); err != nil {
		return vmLaunchDeviceAuthority{}, err
	}
	return initial, nil
}
