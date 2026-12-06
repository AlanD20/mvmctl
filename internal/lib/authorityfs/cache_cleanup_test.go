package authorityfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCacheCleanupMountPreflightChecksPathBoundaries(t *testing.T) {
	const cache = "/mnt/cache parent/cache"
	for _, tc := range []struct {
		name      string
		mount     string
		forbidden bool
	}{
		{name: "filesystem at ancestor", mount: `/mnt/cache\040parent`},
		{name: "sibling with matching prefix", mount: `/mnt/cache\040parent/cache-backup`},
		{name: "cache root", mount: `/mnt/cache\040parent/cache`, forbidden: true},
		{name: "same-device bind beneath protected data", mount: `/mnt/cache\040parent/cache/.mvm-protected/child`,
			forbidden: true},
		{name: "file mount with escaped path characters", mount: `/mnt/cache\040parent/cache/dat\134a\011\012`,
			forbidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Identical devices are possible for bind mounts and do not establish safe boundaries.
			mounts := "22 21 8:1 / / rw - ext4 /dev/sda1 rw\n23 22 8:1 /fixture " + tc.mount +
				" rw - ext4 /dev/sda1 rw\n"
			err := rejectCacheMounts(t.Context(), strings.NewReader(mounts), cache)
			if tc.forbidden {
				require.ErrorContains(t, err, "mounted data at")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCacheCleanupPruneArtifactsPreservesDryRunAndRetry(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	appliance := filepath.Join(root, "appliance")
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.Mkdir(bin, 0700))
	require.NoError(t, os.Mkdir(appliance, 0700))
	require.NoError(t, os.WriteFile(outside, []byte("outside data"), 0600))
	require.NoError(t, os.Symlink(outside, filepath.Join(bin, "artifact")))
	require.NoError(t, os.WriteFile(filepath.Join(appliance, "rootfs"), []byte("appliance data"), 0600))
	cache, err := OpenCacheCleanup(t.Context(), root)
	require.NoError(t, err)
	require.NotNil(t, cache)
	t.Cleanup(func() { require.NoError(t, cache.Close()) })

	binaries, applianceFound, err := cache.PruneArtifacts(t.Context(), true)
	require.NoError(t, err)
	require.False(t, binaries)
	require.True(t, applianceFound)
	require.DirExists(t, bin)
	require.DirExists(t, appliance)

	binaries, applianceFound, err = cache.PruneArtifacts(t.Context(), false)
	require.NoError(t, err)
	require.True(t, binaries)
	require.True(t, applianceFound)
	require.NoDirExists(t, bin)
	require.NoDirExists(t, appliance)
	require.FileExists(t, outside)

	binaries, applianceFound, err = cache.PruneArtifacts(t.Context(), false)
	require.NoError(t, err)
	require.True(t, binaries)
	require.False(t, applianceFound)
	require.NoDirExists(t, bin)
}
