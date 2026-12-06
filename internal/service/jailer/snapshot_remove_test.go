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
	parent := t.TempDir()
	lockFD := openProtectedBranchTestFD(t, t.TempDir())
	t.Cleanup(func() { require.NoError(t, unix.Close(lockFD)) })
	id := strings.Repeat("a", 64)
	path := filepath.Join(parent, id)
	require.NoError(t, os.Mkdir(path, 0700))
	directoryFD := openProtectedBranchTestFD(t, path)
	t.Cleanup(func() { require.NoError(t, unix.Close(directoryFD)) })

	// O_PATH permits descriptor-relative removal and rejects fsync, including on retry.
	pathFD, err := unix.Open(parent, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(pathFD)) })
	store := &protectedSnapshotStoreLease{fd: pathFD, lockAuthorityFD: lockFD}
	entry := &snapshotStoreEntry{store: store, lockFD: -1, directoryFD: directoryFD, snapshotID: id}
	require.ErrorIs(t, entry.remove(t.Context()), unix.EBADF)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.ErrorIs(t, removeSnapshotFromStore(t.Context(), store, id), unix.EBADF)

	parentFD := openProtectedBranchTestFD(t, parent)
	t.Cleanup(func() { require.NoError(t, unix.Close(parentFD)) })
	store.fd = parentFD
	require.NoError(t, removeSnapshotFromStore(t.Context(), store, id))
}
