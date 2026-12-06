package jailer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
)

func TestStoppedVMDeviceArchiveRequiresExactReleaseForCurrentGeneration(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fd, err := unix.Open(root, instanceDirectoryFlags, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
	policy := testInstanceAuthorityPolicy(root)
	source := testManagedLaunchDeviceAuthority()
	for _, binding := range []*protectedBackingBinding{&source.Rootfs, &source.KernelBacking} {
		binding.cacheIdentity.inode = 11
		binding.identity = managedVMConfigStat{inode: 12, mode: unix.S_IFREG | 0400, nlink: 1, size: binding.bytes}
	}
	record := runtimeStatusCleanedRecord()
	record.vmID = source.VMID
	record.stoppedRelease = releaseIdentity{
		version: "1.16.1", architecture: "x86_64",
		firecrackerSHA256: strings.Repeat("d", 64), jailerSHA256: strings.Repeat("e", 64),
	}
	archive := stoppedVMLaunchDevices{
		Schema: 1, OwnerUID: record.ownerUID, VMID: record.vmID, LaunchGeneration: record.launchGeneration,
		Source: &source,
	}
	raw, err := json.Marshal(archive)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, record.vmID+".json"), raw, 0600))

	got, err := readStoppedVMDeviceRecord(t.Context(), fd, record, policy)
	require.NoError(t, err)
	require.NotNil(t, got.Source)
	assert.Equal(t, "1.16.1", got.Source.Release.Version)
	assert.Equal(t, strings.Repeat("e", 64), got.Source.JailerSHA256)

	record.stoppedRelease.jailerSHA256 = strings.Repeat("0", 64)
	_, err = readStoppedVMDeviceRecord(t.Context(), fd, record, policy)
	require.ErrorContains(t, err, "release differs from recorded Firecracker and Jailer pair")
}

func TestStoppedVMDeviceArchiveRemovalSyncsAdmittedParentAfterInterruptedUnlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fd, err := unix.Open(root, instanceDirectoryFlags, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
	policy := testInstanceAuthorityPolicy(root)
	record := runtimeStatusCleanedRecord()
	archive := stoppedVMLaunchDevices{
		Schema: 1, OwnerUID: record.ownerUID, VMID: record.vmID, LaunchGeneration: record.launchGeneration,
	}
	raw, err := json.Marshal(archive)
	require.NoError(t, err)
	path := filepath.Join(root, record.vmID+".json")
	require.NoError(t, os.WriteFile(path, raw, 0600))

	deps := realInstanceAuthorityDeps()
	fsync := deps.fsync
	syncErr := errors.New("archive parent sync interrupted")
	syncs := 0
	deps.fsync = func(ctx context.Context, target int) error {
		require.Equal(t, fd, target, "retirement must sync the admitted archive directory")
		require.NoFileExists(t, path, "archive unlink must precede directory sync")
		syncs++
		if syncs == 1 {
			return syncErr
		}
		return fsync(ctx, target)
	}
	directory := &instanceUIDDirectories{deps: deps, policy: policy, uid: record.ownerUID, stateFD: fd}

	require.ErrorIs(t, removeStoppedVMDeviceRecord(t.Context(), directory, record), syncErr)
	require.NoFileExists(t, path)
	require.NoError(t, removeStoppedVMDeviceRecord(t.Context(), directory, record))
	assert.Equal(t, 2, syncs, "retry must sync the directory even after the archive disappeared")
}

func TestStoppedVMDeviceArchiveRetryRequiresDurablePublication(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	fd, err := unix.Open(root, instanceDirectoryFlags, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
	policy := testInstanceAuthorityPolicy(root)
	record := runtimeStatusCleanedRecord()
	record.lifecycle = instanceLifecycleCleaning
	path := filepath.Join(root, record.vmID+".json")
	deps := realInstanceAuthorityDeps()
	fsync := deps.fsync
	syncErr := errors.New("archive publication sync interrupted")
	failSync := true
	deps.fsync = func(ctx context.Context, target int) error {
		if target == fd {
			require.FileExists(t, path, "archive rename must precede directory sync")
			if failSync {
				return syncErr
			}
		}
		return fsync(ctx, target)
	}
	directory := &instanceUIDDirectories{deps: deps, policy: policy, uid: record.ownerUID, stateFD: fd}

	// This launch has no active device authority, so it must retain an unavailable archive.
	require.ErrorIs(t, archiveStoppedVMDeviceRecord(t.Context(), directory, record, -1), syncErr)
	visible, err := os.Stat(path)
	require.NoError(t, err)
	require.ErrorIs(t, archiveStoppedVMDeviceRecord(t.Context(), directory, record, -1), syncErr)

	failSync = false
	require.NoError(t, archiveStoppedVMDeviceRecord(t.Context(), directory, record, -1))
	durable, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(visible, durable), "retry must seal the exact admitted archive")
	archive, err := readStoppedVMDeviceRecord(t.Context(), fd, record, policy)
	require.NoError(t, err)
	want := &stoppedVMLaunchDevices{
		Schema: 1, OwnerUID: record.ownerUID, VMID: record.vmID, LaunchGeneration: record.launchGeneration,
	}
	if diff := cmp.Diff(want, archive); diff != "" {
		t.Errorf("stopped device archive differs (-want +got):\n%s", diff)
	}
}

func TestStoppedSnapshotVolumeInventoryUsesSealedOrderAndCompletedHotplugState(t *testing.T) {
	t.Parallel()
	source, instance := testStoppedSnapshotSource()
	first := testStoppedSnapshotVolume(source, "f", "b", 20)
	second := testStoppedSnapshotVolume(source, "9", "2", 21)
	removed := testStoppedSnapshotVolume(source, "0", "7", 22)
	source.Volumes = []launchDeviceVolume{first, second, removed}
	require.NoError(t, updateSnapshotDeviceConfig(&source))

	earlier := testStoppedSnapshotVolume(source, "1", "1", 23)
	later := testStoppedSnapshotVolume(source, "8", "8", 24)
	record := func(volume launchDeviceVolume, state string) volumeHotplugRecord {
		result := newVolumeHotplugRecord(instance, volume.Selection)
		result.State, result.GuestDriveID = state, volume.GuestDriveID
		result.SourceMajor, result.SourceMinor, result.SourceInode = volume.DeviceMajor, volume.DeviceMinor, volume.Inode
		result.SourceUID, result.SourceGID, result.SourceMode = volume.UID, volume.GID, volume.Mode
		return result
	}
	detached := record(removed, "detached")
	detached.Initial = true
	reattached := record(first, "attached")
	reattached.Initial = true
	conflict := record(earlier, "attached")
	conflict.GuestDriveID = first.GuestDriveID
	// A temporary add and detach can leave a root journal directory with no effective changes.
	temporary := record(earlier, "detached")

	for _, tc := range []struct {
		name    string
		records []volumeHotplugRecord
		drives  []string
		err     string
	}{
		{
			name: "completed attach and detach",
			records: []volumeHotplugRecord{
				record(later, "attached"), detached, reattached, record(earlier, "attached"),
			},
			drives: []string{"rootfs", first.GuestDriveID, second.GuestDriveID, earlier.GuestDriveID, later.GuestDriveID},
		},
		{
			name:    "temporary hotplug ended",
			records: []volumeHotplugRecord{temporary},
			drives:  []string{"rootfs", first.GuestDriveID, second.GuestDriveID, removed.GuestDriveID},
		},
		{
			name:    "reserved launch alias",
			records: []volumeHotplugRecord{conflict},
			err:     "guest drive ID belongs to another launch volume",
		},
		{
			name:    "incomplete detach",
			records: []volumeHotplugRecord{record(removed, "detaching")},
			err:     "incomplete hotplug transition",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			merged, err := mergeSnapshotVolumeDevices(instance, source, tc.records)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			var drives []string
			for _, drive := range merged.Config.Drives {
				drives = append(drives, drive.DriveID)
			}
			if diff := cmp.Diff(tc.drives, drives); diff != "" {
				t.Errorf("archived config drives differ (-want +got):\n%s", diff)
			}
			require.NoError(t, merged.validate())
		})
	}
}

func TestStoppedSnapshotProjectsCurrentProtectedExtent(t *testing.T) {
	t.Parallel()
	source, _ := testStoppedSnapshotSource()
	volume := testStoppedSnapshotVolume(source, "c", "a", 20)
	source.Volumes = []launchDeviceVolume{volume}
	require.NoError(t, updateSnapshotDeviceConfig(&source))

	const grownBytes uint64 = 8192
	archived := volume.Backing
	lease := testStoppedSnapshotBackingLease(archived)
	lease.identity.size = grownBytes
	lease.record.Backing.Size = int64(grownBytes)
	require.Error(t, lease.requireBinding(archived), "live capture must retain exact launch extent")
	require.NoError(t, lease.requireStoppedSnapshotBinding(t.Context(), archived))

	admitted, err := lease.Binding(t.Context())
	require.NoError(t, err)
	backing := snapshotCapturedBacking{
		name: "volume-" + volume.GuestDriveID + ".raw", binding: admitted, volume: &source.Volumes[0],
	}
	backing.projectStoppedExtent(&source)
	capture := snapshotCaptureRecord{
		Schema: 1, SnapshotID: strings.Repeat("3", 64), OwnerUID: source.OwnerUID, Mode: "disks", Source: source,
		Artifacts: []snapshotArtifact{
			{Name: "rootfs.img", Bytes: source.Rootfs.bytes, Inode: 13, SHA256: strings.Repeat("1", 64)},
			{Name: "kernel", Bytes: source.KernelBacking.bytes, Inode: 14, SHA256: strings.Repeat("2", 64)},
			{Name: backing.name, Bytes: grownBytes, Inode: 15, SHA256: strings.Repeat("3", 64)},
		},
	}
	raw, err := json.Marshal(capture)
	require.NoError(t, err)
	var reopened snapshotCaptureRecord
	require.NoError(t, json.Unmarshal(raw, &reopened))
	require.NoError(t, reopened.validate())
	got := reopened.Source.Volumes[0]
	assert.Equal(t, grownBytes, got.Selection.ExpectedBytes)
	assert.Equal(t, grownBytes, got.Backing.bytes)
	assert.Equal(t, grownBytes, got.Backing.identity.size)
	assert.Equal(t, volume.Selection.ID, got.Selection.ID)
	assert.Equal(t, volume.GuestDriveID, got.GuestDriveID)
}

func TestStoppedSnapshotRefusesBackingChangesOutsideGrowth(t *testing.T) {
	t.Parallel()
	source, _ := testStoppedSnapshotSource()
	archive := testStoppedSnapshotVolume(source, "c", "a", 20).Backing
	for _, tc := range []struct {
		name string
		edit func(*protectedBackingLease)
		err  string
	}{
		{"replacement inode", func(lease *protectedBackingLease) { lease.identity.inode++ }, "archived disk identity"},
		{"new generation", func(lease *protectedBackingLease) { lease.record.Generation++ }, "archived disk identity"},
		{"different owner", func(lease *protectedBackingLease) { lease.ownerUID++ }, "archived disk identity"},
		{
			"different cache", func(lease *protectedBackingLease) { lease.cacheIdentity.inode++ },
			"archived disk identity",
		},
		{"different kind", func(lease *protectedBackingLease) { lease.record.Kind = "rootfs" }, "archived disk identity"},
		{"different ID", func(lease *protectedBackingLease) { lease.record.ID = source.VMID }, "archived disk identity"},
		{"shrink", func(lease *protectedBackingLease) {
			lease.identity.size /= 2
			lease.record.Backing.Size /= 2
		}, "extent differs"},
		{"unrecorded growth", func(lease *protectedBackingLease) { lease.identity.size *= 2 }, "extent differs"},
		{"non-ready backing", func(lease *protectedBackingLease) { lease.record.Phase = "growing" }, "not active"},
		{"writable grant", func(lease *protectedBackingLease) {
			lease.record.References = []protectedBackingReference{{VMID: source.VMID, Writable: true}}
		}, "writable VM grant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lease := testStoppedSnapshotBackingLease(archive)
			tc.edit(lease)
			require.ErrorContains(t, lease.requireStoppedSnapshotBinding(t.Context(), archive), tc.err)
		})
	}
}

func testStoppedSnapshotSource() (vmLaunchDeviceAuthority, instanceRecord) {
	source := testManagedLaunchDeviceAuthority()
	source.Release.Version = infra.QualifiedVMLaunchFirecrackerVersion
	source.PCIEnabled = true
	source.Config.MachineConfig.MemSizeMiB = 128
	cache := managedCacheIdentity{deviceMinor: 1, inode: 11}
	for _, binding := range []*protectedBackingBinding{&source.Rootfs, &source.KernelBacking} {
		binding.cacheIdentity = cache
		binding.identity = managedVMConfigStat{
			deviceMinor: 1, inode: 12, mode: unix.S_IFREG | 0400, nlink: 1, size: binding.bytes,
		}
	}
	instance := instanceRecord{vmID: source.VMID, ownerUID: source.OwnerUID, launchGeneration: source.LaunchGeneration,
		launch: &instanceLaunchRecord{cacheIdentity: cache, hostBootID: source.HostBootID}}
	return source, instance
}

func testStoppedSnapshotVolume(
	source vmLaunchDeviceAuthority, logical, guest string, inode uint64,
) launchDeviceVolume {
	logicalID, guestID := strings.Repeat(logical, 64), strings.Repeat(guest, 64)
	return launchDeviceVolume{
		GuestDriveID: guestID, Path: "/volumes/" + guestID + ".raw", DeviceMinor: 1, Inode: inode,
		Mode: unix.S_IFREG | 0600,
		Backing: protectedBackingBinding{
			kind:          protectedBackingVolume,
			logicalID:     logicalID,
			ownerUID:      source.OwnerUID,
			cacheIdentity: source.Rootfs.cacheIdentity,
			bytes:         4096,
			identity: managedVMConfigStat{
				deviceMinor: 1,
				inode:       inode,
				mode:        unix.S_IFREG | 0600,
				nlink:       1,
				size:        4096,
			},
		},
		Selection: VMLaunchVolume{
			ID: logicalID, Format: model.VolumeFormatRaw, CacheType: model.CacheTypeWriteback, ExpectedBytes: 4096,
		},
	}
}

func testStoppedSnapshotBackingLease(binding protectedBackingBinding) *protectedBackingLease {
	return &protectedBackingLease{
		fd: 1, lockFD: 1, ownerUID: binding.ownerUID, cacheIdentity: binding.cacheIdentity, identity: binding.identity,
		record: protectedBackingRecord{Kind: binding.kind, ID: binding.logicalID, Phase: "ready",
			Backing: protectedBackingIdentity{Size: int64(binding.bytes)}, Generation: binding.generation},
	}
}
