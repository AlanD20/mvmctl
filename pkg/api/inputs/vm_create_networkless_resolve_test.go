package inputs_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/config"
	"mvmctl/internal/infra"
	"mvmctl/internal/infra/ptr"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func networklessResolveFixture(
	t *testing.T, input inputs.VMCreateInput, protectedBinary bool, keys ...*model.SSHKeyItem,
) (*inputs.VMCreateRequest, *testutil.ConfigRepo) {
	t.Helper()
	img := model.ImageItem{ID: "image", IsDefault: true, IsPresent: true, MinRootfsSizeMiB: 16, FSUUID: "image-fs"}
	return vmCreateResolveFixture(t, input, protectedBinary, img, model.ProvisionerLoopMount, keys...)
}

func vmCreateResolveFixture(
	t *testing.T, input inputs.VMCreateInput, protectedBinary bool, img model.ImageItem,
	provisioner model.ProvisionerType, keys ...*model.SSHKeyItem,
) (*inputs.VMCreateRequest, *testutil.ConfigRepo) {
	t.Helper()
	dir := t.TempDir()
	kernelPath := filepath.Join(dir, "vmlinux")
	binaryDir := filepath.Join(dir, "protected-release")
	require.NoError(t, os.Mkdir(binaryDir, 0700))
	binaryPath := filepath.Join(binaryDir, "firecracker")
	require.NoError(t, os.WriteFile(kernelPath, []byte("kernel"), 0600))
	require.NoError(t, os.WriteFile(binaryPath, []byte("binary"), 0700))
	if protectedBinary {
		require.NoError(t, os.Chmod(binaryDir, 0000))
		t.Cleanup(func() { require.NoError(t, os.Chmod(binaryDir, 0700)) })
		if os.Geteuid() != 0 {
			_, err := os.Stat(binaryPath)
			require.ErrorIs(t, err, os.ErrPermission)
		}
	}
	imageRepo := testutil.NewImageRepo()
	kernelRepo := testutil.NewKernelRepo()
	binaryRepo := testutil.NewBinaryRepo()
	require.NoError(t, imageRepo.Upsert(t.Context(), &img))
	require.NoError(t, kernelRepo.Upsert(t.Context(), &model.KernelItem{
		ID: "kernel", Path: kernelPath, IsDefault: true, IsPresent: true,
	}))
	require.NoError(t, binaryRepo.Upsert(t.Context(), &model.BinaryItem{
		ID: "binary", Type: "firecracker", Architecture: system.RuntimeArch(),
		Path: binaryPath, IsDefault: true, IsPresent: true,
	}))
	keyRepo := testutil.NewKeyRepo()
	for _, key := range keys {
		require.NoError(t, keyRepo.Upsert(t.Context(), key))
	}
	configRepo := testutil.NewConfigRepo()
	request := inputs.NewVMCreateRequest(
		strings.Repeat("a", 32), filepath.Join(dir, "vms", strings.Repeat("a", 32)),
		input, provisioner,
		config.NewService(configRepo, config.NewConstraintRegistry()),
		testutil.NewVMRepo(), testutil.NewNetworkRepo(), imageRepo, kernelRepo, binaryRepo,
		keyRepo, testutil.NewVolumeRepo(), testutil.NewLeaseRepo(),
	)
	return request, configRepo
}

// LoopMount XFS sizing takes the default from the materialized rootfs and
// forwards explicit byte counts intact to the receiver that admits that rootfs.
func TestVMCreateResolveLoopMountXFSDiskSize(t *testing.T) {
	tests := map[string]struct {
		filesystem  string
		provisioner model.ProvisionerType
		diskSize    string
		wantBytes   int64
		wantMiB     int
		wantError   string
	}{
		"XFS defaults to current extent": {
			filesystem: "xfs", provisioner: model.ProvisionerLoopMount,
		},
		"XFS retains exact bytes below padded minimum": {
			filesystem: "xfs", provisioner: model.ProvisionerLoopMount, diskSize: "268435968B",
			wantBytes: 268435968, wantMiB: 256,
		},
		"XFS rejects fractional bytes": {
			filesystem: "xfs", provisioner: model.ProvisionerLoopMount, diskSize: "268435968.5B",
			wantError: "whole, representable number of bytes",
		},
		"GuestFS retains padded minimum": {
			filesystem: "xfs", provisioner: model.ProvisionerGuestFS,
			wantBytes: 436207616, wantMiB: 416,
		},
		"ext4 retains padded minimum": {
			filesystem: "ext4", provisioner: model.ProvisionerLoopMount, diskSize: "256M",
			wantError: "smaller than minimum required",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			input := inputs.VMCreateInput{Name: "offline-qa", NoNetwork: true, DiskSize: tc.diskSize}
			img := model.ImageItem{
				ID: "image", FSType: tc.filesystem, FSUUID: "image-fs", IsDefault: true, IsPresent: true,
				OriginalSize: 268435968, MinRootfsSizeMiB: 416,
			}
			request, _ := vmCreateResolveFixture(t, input, false, img, tc.provisioner)
			resolved, err := request.Resolve(t.Context())
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantBytes, resolved.DiskSizeBytes)
			assert.Equal(t, tc.wantMiB, resolved.DiskSizeMib)
		})
	}
}

// Rationale: explicit absence bypasses default-network lookup while omission
// must retain the managed default requirement; neither may fabricate an endpoint.
func TestVMCreateRequestResolveNetworklessWithoutDefaultNetwork(t *testing.T) {
	request, _ := networklessResolveFixture(t, inputs.VMCreateInput{Name: "offline-qa", NoNetwork: true}, false)
	resolved, err := request.Resolve(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.VMNetworkPlacementNetworkless, resolved.NetworkPlacement)
	assert.Nil(t, resolved.Network)
	assert.Zero(t, resolved.NetworkPrefixLen)
	assert.Empty(t, resolved.NetworkNetmask)
	assert.True(t, resolved.SkipCINetworkConfig)

	managed, _ := networklessResolveFixture(t, inputs.VMCreateInput{Name: "offline-qa"}, false)
	_, err = managed.Resolve(t.Context())
	require.Error(t, err)
	assert.Equal(t, errs.CodeVMNetworkNotFound, errs.AsDomainError(err).Code)
}

// Rationale: the installed Firecracker release is root-only, so an operator
// must not have to traverse its directory before the root launch broker pins it.
func TestVMCreateRequestResolveWithRootOnlyBinary(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged operator")
	}
	request, _ := networklessResolveFixture(t, inputs.VMCreateInput{Name: "offline-qa", NoNetwork: true}, true)
	resolved, err := request.Resolve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, model.VMNetworkPlacementNetworkless, resolved.NetworkPlacement)
}

func TestVMCreateRequestRejectsNetworkBootArgumentFromDefault(t *testing.T) {
	input := inputs.VMCreateInput{Name: "offline-qa", NoNetwork: true}
	request, configRepo := networklessResolveFixture(t, input, false)
	require.NoError(t, configRepo.Set(t.Context(), "defaults.vm", "boot_args", "console=ttyS0 ip=dhcp"))
	resolved, err := request.Resolve(t.Context())
	require.Error(t, err)
	assert.Nil(t, resolved)
	assert.Equal(t, errs.CodeValidationFailed, errs.AsDomainError(err).Code)
	assert.ErrorContains(t, err, "from input or defaults")
}

func TestVMCreateResolvesOrdinaryExecPort(t *testing.T) {
	tests := map[string]struct {
		override *int
		setting  int
		want     int
		wantErr  string
	}{
		"omitted uses default":     {setting: 10789, want: 10789},
		"zero uses default":        {override: ptr.Ptr(0), setting: 10791, want: 10791},
		"configured zero disables": {},
		"explicit custom port":     {override: ptr.Ptr(10791), setting: infra.GuestControlVsockPort, want: 10791},
		"reserved flag": {
			override: ptr.Ptr(infra.GuestControlVsockPort), wantErr: "reserved for Guest Control",
		},
		"reserved stored default": {setting: infra.GuestControlVsockPort, wantErr: "reserved for Guest Control"},
		"negative flag":           {override: ptr.Ptr(-1), wantErr: "between 0 and 65535"},
		"overflowing default":     {setting: 65536, wantErr: "between 0 and 65535"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			input := inputs.VMCreateInput{Name: "offline-qa", NoNetwork: true, VsockPort: tc.override}
			request, repo := networklessResolveFixture(t, input, false)
			require.NoError(t, repo.Set(t.Context(), "defaults.vm", "vsock_port", tc.setting))
			resolved, err := request.Resolve(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, resolved)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, resolved.VsockPort)
		})
	}
}

func TestVMCreateYAMLRejectsReservedGuestControlPort(t *testing.T) {
	var input inputs.VMCreateInput
	require.NoError(t, yaml.Unmarshal([]byte("name: offline-qa\nvsock_port: 10790\n"), &input))
	require.ErrorContains(t, input.Validate(), "reserved for Guest Control")
	require.NoError(t, yaml.Unmarshal([]byte("name: offline-qa\nvsock_port: 10791\n"), &input))
	require.NoError(t, input.Validate())
}

func TestVMCreateRejectsInvalidEffectiveResourceSettings(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value any
		want  string
	}{
		{key: "cgroup_vmm_headroom_mib", value: int64(1 << 44), want: "exceeds the supported memory.high byte range"},
		{key: "cgroup_swap_max_bytes", value: os.Getpagesize() + 1, want: "host page size"},
		{key: "mem_size_mib", value: infra.MemMaxMB + 1, want: "Invalid mem_size_mib"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			input := inputs.VMCreateInput{Name: "offline-qa", NoNetwork: true}
			request, repo := networklessResolveFixture(t, input, false)
			require.NoError(t, repo.Set(t.Context(), "defaults.vm", tc.key, tc.value))
			resolved, err := request.Resolve(t.Context())
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, resolved)
		})
	}
}

// A resolvable literal key cannot mask a missing explicit dependency.
func TestVMCreateResolveExactKeyAmongLiteralKeys(t *testing.T) {
	input := inputs.VMCreateInput{
		Name: "offline-qa", NoNetwork: true,
		SSHKeySelections: []inputs.VMDependencySelection{
			{Selector: "literal-key"},
			{ExactID: "selected-id"},
			{Selector: "selected-key"},
		},
	}
	literal := &model.SSHKeyItem{ID: "literal-id", Name: "literal-key"}
	collision := &model.SSHKeyItem{ID: "other-id", Name: "selected-id"}
	request, _ := networklessResolveFixture(t, input, false, literal, collision)
	missing, err := request.Resolve(t.Context())
	require.Error(t, err)
	assert.Nil(t, missing)
	assert.Equal(t, errs.CodeVMSSHKeyNotFound, errs.AsDomainError(err).Code)

	selected := &model.SSHKeyItem{ID: "selected-id", Name: "selected-key"}
	request, _ = networklessResolveFixture(t, input, false, literal, collision, selected)
	resolved, err := request.Resolve(t.Context())
	require.NoError(t, err)
	require.Len(t, resolved.SSHKeys, 2)
	assert.Equal(t, "literal-id", resolved.SSHKeys[0].ID)
	assert.Equal(t, "selected-id", resolved.SSHKeys[1].ID)
}
