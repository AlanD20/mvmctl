package jailer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSnapshotRemovalRetrySynchronizesAbsentEntry(t *testing.T) {
	t.Run("without_lock", func(t *testing.T) {
		checkSnapshotRemovalRetry(t, false)
	})
	t.Run("permanent_lock", func(t *testing.T) {
		if os.Geteuid() != 0 || os.Getegid() != 0 {
			t.Skip("requires root-owned snapshot lock admission")
		}
		checkSnapshotRemovalRetry(t, true)
	})
}

func checkSnapshotRemovalRetry(t *testing.T, permanentLock bool) {
	t.Helper()
	parent := t.TempDir()
	lockDirectory := t.TempDir()
	lockFD := openProtectedBranchTestFD(t, lockDirectory)
	t.Cleanup(func() { require.NoError(t, unix.Close(lockFD)) })
	parentFD := openProtectedBranchTestFD(t, parent)
	t.Cleanup(func() { require.NoError(t, unix.Close(parentFD)) })
	store := &protectedSnapshotStoreLease{fd: parentFD, lockAuthorityFD: lockFD}
	id := strings.Repeat("a", 64)
	path := filepath.Join(parent, id)
	lockPath := filepath.Join(lockDirectory, id+".lock")

	var entry *snapshotStoreEntry
	var originalLock os.FileInfo
	if permanentLock {
		var err error
		entry, err = lockSnapshotStoreEntry(t.Context(), store, id, true)
		require.NoError(t, err)
		originalLock, err = os.Stat(lockPath)
		require.NoError(t, err)
	} else {
		require.NoError(t, os.Mkdir(path, 0700))
		entry = &snapshotStoreEntry{
			store: store, lockFD: -1, directoryFD: openProtectedBranchTestFD(t, path), snapshotID: id,
		}
	}
	t.Cleanup(func() { require.NoError(t, entry.Release(t.Context())) })

	// O_PATH permits descriptor-relative removal and rejects fsync, including on retry.
	pathFD, err := unix.Open(parent, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(pathFD)) })
	store.fd = pathFD
	require.ErrorIs(t, entry.remove(t.Context()), unix.EBADF)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)

	if permanentLock {
		require.ErrorIs(t, removeSnapshotFromStore(t.Context(), store, id), unix.EAGAIN)
	}
	require.NoError(t, entry.Release(t.Context()))
	require.ErrorIs(t, removeSnapshotFromStore(t.Context(), store, id), unix.EBADF)

	store.fd = parentFD
	require.NoError(t, removeSnapshotFromStore(t.Context(), store, id))
	if permanentLock {
		retainedLock, err := os.Stat(lockPath)
		require.NoError(t, err)
		require.True(
			t,
			os.SameFile(originalLock, retainedLock),
			"snapshot removal must retain the permanent lock inode",
		)
	}
}
