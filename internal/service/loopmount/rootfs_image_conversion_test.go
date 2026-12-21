package loopmount

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestReopenedImageTransactionRequiresSuccessfulPublicationSync(t *testing.T) {
	t.Parallel()

	path := t.TempDir()
	const leaf = "image.json"
	const checkpoint = `{"phase":"ready"}`
	require.NoError(t, os.WriteFile(filepath.Join(path, leaf), []byte(checkpoint), 0600))
	directory, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, directory.Close()) })
	record, err := os.Open(filepath.Join(path, leaf))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, record.Close()) })
	var identity unix.Stat_t
	require.NoError(t, unix.Fstat(int(record.Fd()), &identity))

	// O_PATH can resolve the same visible record but its descriptor cannot sync publication.
	unsyncable, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, unix.Close(unsyncable)) })
	var visible unix.Stat_t
	require.NoError(t, unix.Fstatat(unsyncable, leaf, &visible, unix.AT_SYMLINK_NOFOLLOW))
	require.Equal(t, identity.Ino, visible.Ino)
	err = sealImageTransactionRecord(t.Context(), unsyncable, leaf, int(record.Fd()), identity)
	require.ErrorIs(t, err, unix.EBADF)
	retained, err := os.ReadFile(filepath.Join(path, leaf))
	require.NoError(t, err)
	assert.Equal(t, checkpoint, string(retained))

	require.NoError(t, sealImageTransactionRecord(t.Context(), int(directory.Fd()), leaf, int(record.Fd()), identity))
	replacement := filepath.Join(path, "replacement.json")
	require.NoError(t, os.WriteFile(replacement, []byte(checkpoint), 0600))
	require.NoError(t, os.Rename(replacement, filepath.Join(path, leaf)))
	err = sealImageTransactionRecord(t.Context(), int(directory.Fd()), leaf, int(record.Fd()), identity)
	require.Error(t, err, "an identical record at a different inode cannot seal the admitted checkpoint")
}

// The immutable Btrfs snapshot must not replay its tree log even on a read-only mount.
// If the kernel refuses that mount, its source capabilities must still be released.
func TestImageConversionSnapshotMountPreservesReadOnlyAuthorityOnFailure(t *testing.T) {
	t.Parallel()

	fixture := newTestRootfsImageInspectFixture(t)
	fixture.source.state.filesystem = FilesystemBtrfs
	inspect := fixture.deps()
	mountErr := errors.New("snapshot mount refused")
	var mountOptions string
	deps := rootfsVMProvisionDeps{
		lockOSThread: inspect.lockOSThread, unlockOSThread: inspect.unlockOSThread,
		unshare: inspect.unshare, unmount: inspect.unmount,
		open: inspect.open, openAt2: inspect.openAt2, mkdirAt: inspect.mkdirAt,
		fstat: inspect.fstat, close: inspect.close,
		discoverPartitions: inspect.discoverPartitions, probeFilesystem: inspect.probeFilesystem,
		attachLoop: func(ctx context.Context, lease *rootfsLease) (*rootfsLoopDevice, error) {
			assert.Equal(t, fixture.lease.rootfsFD, lease.rootfsFD)
			assert.Equal(t, rootfsReadOnly, lease.access)
			return inspect.attachLoop(ctx, lease)
		},
		mount: func(ctx context.Context, source, target, filesystem string, flags uintptr, data string) error {
			if target == "/" {
				return inspect.mount(ctx, source, target, filesystem, flags, data)
			}
			assert.Equal(t, "/dev/loop3p1", source)
			assert.Equal(t, rootfsInspectMountPath, target)
			assert.Equal(t, "btrfs", filesystem)
			assert.Equal(t, uintptr(unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC), flags)
			mountOptions = data
			return mountErr
		},
	}

	err := constructImageConversionCandidate(t.Context(), deps, &imageConversionTransaction{
		snapshotFD: fixture.lease.rootfsFD,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, mountErr)
	assert.Equal(t, "rescue=nologreplay", mountOptions)
	assert.True(t, fixture.source.state.released)
	assert.True(t, fixture.partitions.state.released)
	assert.True(t, fixture.loop.state.released)
	assert.NotContains(t, fixture.events, "unmount", "a rejected mount must not be unmounted")
	assert.False(t, fixture.unlocked, "a thread with a private mount namespace cannot rejoin the runtime pool")
}
