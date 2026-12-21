package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
)

// Cold launch must use the configured raw selection even when an existing
// backing has no staging file or its old source has a smaller extent.
func TestLifecycleRequestColdBootUsesConfiguredRawVolume(t *testing.T) {
	for _, tc := range []struct {
		name      string
		oldSource bool
	}{
		{name: "restored clone"},
		{name: "grown ordinary volume", oldSource: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := t.TempDir()
			vmDir := filepath.Join(cache, "vms", strings.Repeat("a", 32))
			rootfs := filepath.Join(vmDir, infra.VMRootfsFilename)
			seed := filepath.Join(vmDir, infra.VMCloudInitISOFilename)
			volumeID := strings.Repeat("b", 64)
			volumePath := filepath.Join(cache, "volumes", volumeID+".raw")
			if tc.oldSource {
				require.NoError(t, os.Mkdir(filepath.Dir(volumePath), 0700))
				require.NoError(t, os.WriteFile(volumePath, []byte("old"), 0600))
			}
			mode := model.CloudInitModeISO
			config := &model.FirecrackerConfig{
				ColdBoot: true, VMDir: vmDir, CacheRoot: cache, RootfsPath: rootfs,
				KernelID: strings.Repeat("c", 64), BinaryVersion: infra.QualifiedVMLaunchFirecrackerVersion,
				ReleaseArchitecture: "x86_64", NetworkPlacement: model.VMNetworkPlacementNetworkless,
				BootArgs: "console=ttyS0", VCPUCount: 1, MemSizeMiB: 256,
				CgroupLimits: model.VMCgroupLimits{
					PolicyVersion: 2, CPUQuotaMicros: 100000, CPUPeriodMicros: 100000, CPUWeight: 100,
					MemoryHighBytes: 384 << 20, MemoryMaxUnlimited: true, PIDsMax: 64,
				},
				CloudInitMode: &mode, CloudInitISOPath: &seed,
				ExtraDrives: []model.DriveConfig{{
					DriveID: volumeID, PathOnHost: volumePath, CacheType: model.CacheTypeWriteback, IOEngine: "Sync",
				}},
			}
			volume := &model.VolumeItem{
				ID: volumeID, Format: model.VolumeFormatRaw, SizeBytes: 8 << 20, CacheType: model.CacheTypeWriteback,
			}
			request, err := NewFirecrackerSpawner(config).lifecycleRequest([]*model.VolumeItem{volume})
			require.NoError(t, err)
			assert.True(t, request.ColdBoot)
			assert.Zero(t, request.RootfsBytes)
			assert.True(t, request.CloudInit)
			require.Len(t, request.Volumes, 1)
			assert.Equal(t, volumeID, request.Volumes[0].ID)
			assert.Equal(t, uint64(8<<20), request.Volumes[0].ExpectedBytes)

			config.ColdBoot = false
			_, err = NewFirecrackerSpawner(config).lifecycleRequest(nil)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}
