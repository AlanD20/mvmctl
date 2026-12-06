package jailer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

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
