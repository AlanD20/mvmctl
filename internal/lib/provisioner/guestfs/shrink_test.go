package guestfs_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/provisioner/guestfs"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/testutil"
)

func TestPartitionedShrinkRejectsBeforeGrowthOrCleanup(t *testing.T) {
	image := filepath.Join(t.TempDir(), "rootfs.img")
	require.NoError(t, os.WriteFile(image, []byte("original"), 0600))
	runner := &testutil.FakeRunner{StubRunResult: &system.RunResult{Stdout: "/dev/sda1: ext4\n"}}
	old := system.DefaultRunner
	system.DefaultRunner = runner
	t.Cleanup(func() { system.DefaultRunner = old })
	err := guestfs.RunDeferred(t.Context(), guestfs.ProvisioningConfig{
		RootfsPath: image, TargetSize: 4096, Shrink: true, Deblob: true,
	})
	require.ErrorContains(t, err, "extracted raw filesystem")
	data, err := os.ReadFile(image)
	require.NoError(t, err)
	require.Equal(t, "original", string(data))
	for _, call := range runner.Calls {
		if call.Args[0] == "guestfish" {
			require.Contains(t, call.Args, "--ro")
		}
	}
}
