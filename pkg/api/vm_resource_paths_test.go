package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/image"
	corevm "mvmctl/internal/core/vm"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
)

const resourcePathsTestVMID = "22222222222222222222222222222222"

// Rationale: the managed rootfs leaf is part of the privileged resource
// contract. The producer must not derive it from the image filesystem type.
func TestVMCreateBuilderCloneImageUsesFixedRootfsLeaf(t *testing.T) {
	t.Setenv(infra.EnvKey("TEMP_DIR"), t.TempDir())

	sourcePath := filepath.Join(t.TempDir(), "source.ext4")
	require.NoError(t, os.WriteFile(sourcePath, []byte("rootfs"), 0600))

	resolved := &inputs.ResolvedVMCreateInput{Image: &model.ImageItem{
		ID:     "fixed-rootfs-test",
		Path:   sourcePath,
		FSType: "ext4",
	}}
	vmDir := t.TempDir()
	builder := &VMCreateBuilder{vmDir: vmDir}

	err := builder.cloneImage(t.Context(), image.NewService(nil), resolved)
	require.NoError(t, err)

	wantPath := filepath.Join(vmDir, infra.VMRootfsFilename)
	assert.Equal(t, wantPath, builder.rootfsPath)
	data, err := os.ReadFile(wantPath)
	require.NoError(t, err)
	assert.Equal(t, []byte("rootfs"), data)
	assert.NoFileExists(t, filepath.Join(vmDir, "rootfs.ext4"))
}

// The clone supplies the default extent in exact bytes. Its MiB projection
// follows the existing VM record format, and the explicit target stays intact.
func TestVMCreateBuilderCloneImageUsesExactDefaultXFSExtent(t *testing.T) {
	t.Setenv(infra.EnvKey("TEMP_DIR"), t.TempDir())

	const existingBytes int64 = 2097664
	const requestedBytes int64 = 3146240
	sourcePath := filepath.Join(t.TempDir(), "source.xfs")
	require.NoError(t, os.WriteFile(sourcePath, nil, 0600))
	require.NoError(t, os.Truncate(sourcePath, existingBytes))

	img := &model.ImageItem{
		ID: "exact-xfs-test", Path: sourcePath, FSType: "xfs", MinRootfsSizeMiB: 162,
	}
	tests := map[string]struct {
		requestedBytes int64
		requestedMiB   int
		wantBytes      int64
		wantMiB        int
	}{
		"default exact extent": {wantBytes: existingBytes, wantMiB: 2},
		"explicit grow intent": {
			requestedBytes: requestedBytes, requestedMiB: 3, wantBytes: requestedBytes, wantMiB: 3,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			resolved := &inputs.ResolvedVMCreateInput{
				Image: img, Provisioner: model.ProvisionerLoopMount,
				DiskSizeBytes: tc.requestedBytes, DiskSizeMib: tc.requestedMiB,
			}
			builder := &VMCreateBuilder{vmDir: t.TempDir()}

			require.NoError(t, builder.cloneImage(t.Context(), image.NewService(nil), resolved))

			info, err := os.Stat(builder.rootfsPath)
			require.NoError(t, err)
			assert.Equal(t, existingBytes, info.Size())
			assert.Equal(t, tc.wantBytes, resolved.DiskSizeBytes)
			assert.Equal(t, tc.wantMiB, resolved.DiskSizeMib)
		})
	}
}

// Rationale: every Firecracker artifact path passed into the launch boundary
// must be derived from the VM directory and the closed filename vocabulary.
func TestVMCreateBuilderUsesFixedFirecrackerLeaves(t *testing.T) {
	vmDir := t.TempDir()
	builder := &VMCreateBuilder{
		vmDir: vmDir,
		vmID:  resourcePathsTestVMID,
		resolved: &inputs.ResolvedVMCreateInput{
			NetworkPlacement: model.VMNetworkPlacementManaged,
			Binary:           &model.BinaryItem{},
			Jailer:           &model.BinaryItem{},
			Kernel:           &model.KernelItem{},
			Image:            &model.ImageItem{},
			Network:          &model.NetworkItem{},
		},
	}

	config := builder.buildFirecrackerConfig()
	require.NotNil(t, config)

	assert.Equal(t, filepath.Join(vmDir, infra.VMFirecrackerConfigFilename), config.ConfigPath)
	assert.Equal(t, filepath.Join(vmDir, infra.VMFirecrackerLogFilename), config.LogPath)
	assert.Equal(t, filepath.Join(vmDir, infra.VMFirecrackerConsoleLogFilename), config.SerialOutputPath)
	assert.Equal(t, filepath.Join(vmDir, infra.VMFirecrackerMetricsFilename), config.MetricsPath)
	assert.Equal(t, filepath.Join("/run/mvmctl/runtime", strconv.Itoa(os.Geteuid()),
		resourcePathsTestVMID, infra.VMFirecrackerPIDFilename), config.PIDPath)
}

func TestVMCreateBuilderCarriesSelectedGuestMAC(t *testing.T) {
	const ownerUID = 1000
	const vmID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const networkID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	explicit := "0a:00:00:00:00:01"
	// ADR-0017's v1 digest for this owner and VM starts with 1c9739ee.
	for name, tc := range map[string]struct {
		prefix    string
		requested *string
		want      string
	}{
		"default":           {prefix: "02:FC", want: "02:fc:1c:97:39:ee"},
		"configured prefix": {prefix: "06:AB", want: "06:ab:1c:97:39:ee"},
		"explicit override": {prefix: "06:AB", requested: &explicit, want: explicit},
	} {
		t.Run(name, func(t *testing.T) {
			builder := &VMCreateBuilder{
				vmID: vmID, vmDir: filepath.Join(t.TempDir(), vmID),
				resolved: &inputs.ResolvedVMCreateInput{
					NetworkPlacement:  model.VMNetworkPlacementManaged,
					GuestMACPrefix:    tc.prefix,
					RequestedGuestMAC: tc.requested,
					Network:           &model.NetworkItem{ID: networkID},
					Binary:            &model.BinaryItem{}, Jailer: &model.BinaryItem{},
					Kernel: &model.KernelItem{}, Image: &model.ImageItem{},
				},
			}
			require.NoError(t, builder.selectNetworkIdentity(ownerUID))
			config := builder.buildFirecrackerConfig()
			require.NotNil(t, config)
			assert.Equal(t, tc.want, config.GuestMAC)

			pid := 1234
			builder.spawner = corevm.NewFirecrackerSpawner(config)
			builder.spawner.PID = &pid
			item := builder.toVMModel()
			require.NotNil(t, item)
			assert.Equal(t, tc.want, item.MAC)
		})
	}
}

// Rationale: public create must carry explicit absence through generated
// Firecracker devices and the persisted VM row without inventing a network ID.
func TestVMCreateBuilderRetainsNetworklessPlacement(t *testing.T) {
	vmDir := filepath.Join(t.TempDir(), resourcePathsTestVMID)
	builder := &VMCreateBuilder{
		vmDir: vmDir, vmID: resourcePathsTestVMID, vsockCID: 42,
		resolved: &inputs.ResolvedVMCreateInput{
			Name: "offline-vm", NetworkPlacement: model.VMNetworkPlacementNetworkless,
			Binary: &model.BinaryItem{Version: "1.16.1"}, Jailer: &model.BinaryItem{},
			Kernel: &model.KernelItem{}, Image: &model.ImageItem{},
		},
	}
	require.NoError(t, builder.selectNetworkIdentity(1000))
	config := builder.buildFirecrackerConfig()
	require.NotNil(t, config)
	assert.Equal(t, model.VMNetworkPlacementNetworkless, config.NetworkPlacement)
	assert.Empty(t, config.NetworkID)
	assert.Empty(t, config.GuestIP)
	assert.Empty(t, config.GuestMAC)
	assert.Empty(t, config.TapName)
	require.NotNil(t, config.VsockGuestCID)
	generated, err := corevm.NewFirecrackerSpawner(config).Generate()
	require.NoError(t, err)
	assert.Empty(t, generated.NetworkInterfaces)

	spawner := corevm.NewFirecrackerSpawner(config)
	pid := 1234
	spawner.PID = &pid
	builder.spawner = spawner
	builder.cloudInitResult = &cloudInitResult{mode: model.CloudInitModeISO}
	item := builder.toVMModel()
	require.NotNil(t, item)
	assert.Equal(t, model.VMNetworkPlacementNetworkless, item.NetworkPlacement)
	assert.Empty(t, item.NetworkID)
	assert.Empty(t, item.IPv4)
	assert.Empty(t, item.MAC)
	assert.Empty(t, item.TapDevice)
	assert.Nil(t, item.NocloudNetPort)
	assert.Nil(t, item.NocloudNetPID)
}

// Rationale: persisted path columns are display metadata, not launch
// authority. Relaunch must reconstruct every managed path from the VM ID.
func TestBuildRespawnFirecrackerConfigIgnoresPersistedPaths(t *testing.T) {
	vmDir := t.TempDir()
	logPath := "/user-selected/firecracker.log"
	serialPath := "/user-selected/console.log"
	vmItem := &model.VMItem{
		ID:               resourcePathsTestVMID,
		NetworkPlacement: model.VMNetworkPlacementManaged,
		MAC:              "06:00:00:00:00:01",
		RootfsPath:       "/user-selected/rootfs.img",
		ConfigPath:       "/user-selected/config.json",
		LogPath:          &logPath,
		SerialOutputPath: &serialPath,
		EnableMetrics:    true,
		Image:            &model.ImageItem{},
		Binary:           &model.BinaryItem{},
		Kernel:           &model.KernelItem{},
		Network:          &model.NetworkItem{},
		Vsock: &model.VsockConfigItem{
			GuestCID: 42,
			UDSPath:  "/user-selected/vsock.socket",
		},
	}
	pair := &model.BinaryPair{
		Firecracker: &model.BinaryItem{Version: "1.16.0"},
		Jailer:      &model.BinaryItem{},
	}

	state := &vmRelaunchState{vm: vmItem, vsock: vmItem.Vsock}
	config := buildRespawnFirecrackerConfig(state, pair, vmDir, false, "", "Info")
	require.NotNil(t, config)

	assert.Equal(t, filepath.Join(vmDir, infra.VMRootfsFilename), config.RootfsPath)
	assert.Equal(t, filepath.Join(vmDir, infra.VMFirecrackerConfigFilename), config.ConfigPath)
	assert.Equal(t, filepath.Join(vmDir, infra.VMFirecrackerLogFilename), config.LogPath)
	assert.Equal(t, filepath.Join(vmDir, infra.VMFirecrackerConsoleLogFilename), config.SerialOutputPath)
	assert.Equal(t, filepath.Join(vmDir, infra.VMFirecrackerMetricsFilename), config.MetricsPath)
	assert.Equal(t, vmItem.MAC, config.GuestMAC)
	assert.Equal(t, filepath.Join("/run/mvmctl/runtime", strconv.Itoa(os.Geteuid()),
		resourcePathsTestVMID, infra.VMFirecrackerPIDFilename), config.PIDPath)
	require.NotNil(t, config.VsockGuestCID)
	assert.Equal(t, 42, *config.VsockGuestCID)
}

// Rationale: a successful database load must carry the exact typed CID across
// API relaunch config construction into the jailed Firecracker config.
func TestLoadedRelaunchStateProducesJailedVsockConfig(t *testing.T) {
	cacheDir := t.TempDir()
	networkID := "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	vmItem := &model.VMItem{
		ID:               resourcePathsTestVMID,
		NetworkPlacement: model.VMNetworkPlacementManaged,
		Image:            &model.ImageItem{},
		Binary:           &model.BinaryItem{},
		Kernel:           &model.KernelItem{},
		NetworkID:        model.VMNetworkID(networkID),
		Network:          &model.NetworkItem{ID: networkID},
	}
	repo := testutil.NewVsockRepo()
	require.NoError(t, repo.Upsert(t.Context(), &model.VsockConfigItem{
		ID: "vsock-relaunch", VmID: vmItem.ID, GuestCID: 42,
		UDSPath: "/persisted/selected.sock", Port: 1024, Token: "secret",
	}))
	state, err := (&Operation{CacheDir: cacheDir, Repos: Repos{Vsock: repo}}).
		loadVMRelaunchState(t.Context(), vmItem)
	require.NoError(t, err)

	vmDir := filepath.Join(cacheDir, "vms", vmItem.ID)
	config := buildRespawnFirecrackerConfig(state, &model.BinaryPair{
		Firecracker: &model.BinaryItem{Version: "1.16.0"}, Jailer: &model.BinaryItem{},
	}, vmDir, false, "", "Info")
	require.NoError(t, corevm.NewFirecrackerSpawner(config).WriteToFile())

	data, err := os.ReadFile(filepath.Join(vmDir, infra.VMFirecrackerConfigFilename))
	require.NoError(t, err)
	var firecrackerConfig model.FirecrackerVMConfig
	require.NoError(t, json.Unmarshal(data, &firecrackerConfig))
	require.NotNil(t, firecrackerConfig.Vsock)
	assert.Equal(t, 42, firecrackerConfig.Vsock.GuestCID)
	assert.Equal(t, "/vmm-runtime/vsock.sock", firecrackerConfig.Vsock.UDSPath)
}

// Root fallback operations require a canonical identity rather than a caller path.
func TestValidateManagedSnapshotID(t *testing.T) {
	require.NoError(
		t,
		inputs.ValidateManagedSnapshotID("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
	)
}

func TestValidateManagedSnapshotIDRejectsInvalidIdentity(t *testing.T) {
	for name, snapshotID := range map[string]string{
		"path traversal": "../selected-by-database",
		"uppercase hex":  "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		t.Run(name, func(t *testing.T) {
			err := inputs.ValidateManagedSnapshotID(snapshotID)
			require.ErrorContains(t, err, "invalid snapshot identity")
		})
	}
}
