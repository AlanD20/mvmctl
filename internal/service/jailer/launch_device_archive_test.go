package jailer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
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
