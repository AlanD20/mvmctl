package jailer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/authorityfs"
)

func TestSelectedProtectedCacheRefusesReplacementAtEffectBoundary(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "selected")
	require.NoError(t, os.Mkdir(path, 0700))
	selected, err := authorityfs.OpenCacheCleanup(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, selected.Close()) })
	expected, err := selected.Identity(t.Context())
	require.NoError(t, err)
	require.NoError(t, os.Rename(path, filepath.Join(parent, "original")))
	require.NoError(t, os.Mkdir(path, 0700))
	protected := filepath.Join(path, protectedBackingDirectory)
	require.NoError(t, os.Mkdir(protected, 0700))
	fd, err := unix.Open(path, managedCacheOpenFlags, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })

	err = cleanSelectedProtectedCache(t.Context(), &managedCacheLease{cacheFD: fd}, expected)

	require.ErrorContains(t, err, "selected cache identity changed")
	require.DirExists(t, protected)
}
