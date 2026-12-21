package inputs

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"mvmctl/internal/core/binary"
	"mvmctl/internal/core/cloudinit"
	"mvmctl/internal/core/config"
	"mvmctl/internal/core/image"
	"mvmctl/internal/core/kernel"
	"mvmctl/internal/core/key"
	"mvmctl/internal/core/network"
	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/disk"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/lib/validators"
	"mvmctl/pkg/errs"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// VMCreateInput specifies v m create input.
type VMCreateInput struct {
	ExactImageID     ExactResourceID         `json:"-" yaml:"-"`
	ExactKernelID    ExactResourceID         `json:"-" yaml:"-"`
	ExactBinaryID    ExactResourceID         `json:"-" yaml:"-"`
	ExactNetworkID   ExactResourceID         `json:"-" yaml:"-"`
	SSHKeySelections []VMDependencySelection `json:"-" yaml:"-"`
	VolumeSelections []VMDependencySelection `json:"-" yaml:"-"`
	Labels           model.VMLabels          `json:"labels,omitempty" yaml:"labels,omitempty"`
	// Required fields (no defaults)
	Name    string   `json:"name"               yaml:"name"`
	SSHKeys []string `json:"ssh_keys,omitempty" yaml:"ssh_keys,omitempty"`
	// Optional fields with CLI-layer defaults resolved in Build()
	VCPUCount  *int    `json:"vcpu,omitempty"        yaml:"vcpu,omitempty"`
	MemSizeMib string  `json:"mem,omitempty"         yaml:"mem,omitempty"`
	User       *string `json:"user,omitempty"        yaml:"user,omitempty"`
	PCIEnabled *bool   `json:"pci_enabled,omitempty"      yaml:"pci_enabled,omitempty"`
	NestedVirt *bool   `json:"nested_virt,omitempty"      yaml:"nested_virt,omitempty"`
	// CPUTemplate is a file path to a CPU template JSON file.
	CPUTemplate         string         `json:"cpu_template,omitempty"   yaml:"cpu_template,omitempty"`
	CPUConfig           map[string]any `json:"cpu_config,omitempty"     yaml:"cpu_config,omitempty"`
	EnableConsole       *bool          `json:"console_enable,omitempty" yaml:"console_enable,omitempty"`
	EnableLogging       *bool          `json:"logging_enable,omitempty" yaml:"logging_enable,omitempty"`
	EnableMetrics       *bool          `json:"metrics_enable,omitempty" yaml:"metrics_enable,omitempty"`
	ImageID             *string        `json:"image,omitempty"          yaml:"image,omitempty"`
	KernelID            *string        `json:"kernel,omitempty"         yaml:"kernel,omitempty"`
	BinaryID            *string        `json:"binary,omitempty"         yaml:"binary,omitempty"`
	DiskSize            string         `json:"disk_size,omitempty"      yaml:"disk_size,omitempty"`
	RequestedGuestIP    *string        `json:"guest_ip,omitempty"       yaml:"guest_ip,omitempty"`
	SkipCINetworkConfig bool           `json:"skip_ci_network_config"   yaml:"skip_ci_network_config"`
	BootArgs            string         `json:"boot_args,omitempty"      yaml:"boot_args,omitempty"`
	LSMFlags            string         `json:"lsm_flags,omitempty"      yaml:"lsm_flags,omitempty"`
	NetworkID           *string        `json:"network,omitempty"        yaml:"network,omitempty"`
	NoNetwork           bool           `json:"no_network,omitempty"    yaml:"no_network,omitempty"`
	RequestedGuestMAC   *string        `json:"guest_mac,omitempty"      yaml:"guest_mac,omitempty"`
	// CustomCloudInitConfig is a file path to a custom cloud-init user-data config.
	CustomCloudInitConfig *string  `json:"custom_cloud_init_config,omitempty" yaml:"custom_cloud_init_config,omitempty"`
	CloudInitMode         *string  `json:"cloud_init_mode,omitempty"          yaml:"cloud_init_mode,omitempty"`
	CloudInitISOPath      *string  `json:"cloud_init_iso_path,omitempty"      yaml:"cloud_init_iso_path,omitempty"`
	KeepCloudInitISO      bool     `json:"keep_cloud_init_iso"                yaml:"keep_cloud_init_iso"`
	NocloudNetPort        *int     `json:"nocloud_net_port,omitempty"         yaml:"nocloud_net_port,omitempty"`
	SkipCleanup           bool     `json:"skip_cleanup"                       yaml:"skip_cleanup"`
	SkipDeblob            bool     `json:"skip_deblob"                        yaml:"skip_deblob"`
	Count                 *int     `json:"count,omitempty"                    yaml:"count,omitempty"`
	Atomic                bool     `json:"atomic"                             yaml:"atomic"`
	Volumes               []string `json:"volumes,omitempty"                  yaml:"volumes,omitempty"`
	VsockPort             *int     `json:"vsock_port,omitempty"               yaml:"vsock_port,omitempty"`
	Writeback             *bool    `json:"writeback,omitempty"                yaml:"writeback,omitempty"`
}

// VMDependencySelection preserves the order of mixed literal and exact dependency lists.
type VMDependencySelection struct {
	Selector string
	ExactID  ExactResourceID
}

// ResolvedVMCreateInput is the immutable output of VMCreateRequest.Resolve().
type ResolvedVMCreateInput struct {
	Labels              model.VMLabels
	Name                string
	VMID                string
	VMDir               string
	VCPUCount           int
	MemSizeMib          int
	User                string
	DNSServer           string
	RootUID             int
	RootGID             int
	UserUID             int
	UserGID             int
	GuestMACPrefix      string
	NetworkPlacement    model.VMNetworkPlacement
	Network             *model.NetworkItem
	Image               *model.ImageItem
	Kernel              *model.KernelItem
	Binary              *model.BinaryItem
	Jailer              *model.BinaryItem
	NetworkPrefixLen    int
	CloudInitMode       model.CloudInitMode
	SkipCINetworkConfig bool
	PCIEnabled          bool
	NestedVirt          bool
	EnableConsole       bool
	EnableLogging       bool
	EnableMetrics       bool
	KeepCloudInitISO    bool
	SkipCleanup         bool
	SkipDeblob          bool
	NetworkNetmask      string
	DiskSizeBytes       int64 // Zero selects the materialized extent for default LoopMount XFS sizing.
	DiskSizeMib         int
	LSMFlags            string
	// Firecracker
	LogLevel string
	// Cloud-init
	RequestedGuestIP      *string
	RequestedGuestMAC     *string
	NocloudNetPort        *int
	CustomCloudInitConfig *string
	CloudInitISOPath      *string
	// Pre-allocated nocloud server (shared across batch VMs).
	// Set by VMCreate() before the batch loop; flows through CloneVMInput to each VM.
	NoCloudURL       string
	NoCloudPort      int
	NoCloudPID       int
	NoCloudKillAfter time.Duration
	NoCloudSharedDir string // shared batch directory for nocloud files
	CPUConfig        *model.CpuConfig
	BootArgs         string
	SSHKeys          []*model.SSHKeyItem
	Provisioner      model.ProvisionerType
	ExtraDrives      []model.DriveConfig
	Volumes          []*model.VolumeItem
	VsockPort        int  // vsock port (0 = disabled / no vsock)
	Writeback        bool // cache type override: when true, use "Writeback" for rootfs + volumes
	CgroupLimits     model.VMCgroupLimits
}

// VMCreateRequest resolves all DB-backed defaults and validates VM creation inputs.
type VMCreateRequest struct {
	input       VMCreateInput
	vmID        string
	vmDir       string
	provisioner model.ProvisionerType
	cfg         *config.Service
	vmRepo      vm.Repository
	// Resolvers (created in constructor)
	imageRepo   image.Repository
	kernelRepo  kernel.Repository
	networkRepo network.Repository
	binaryRepo  binary.Repository
	keyRepo     key.Repository
	volumeRepo  volume.Repository
	leaseRepo   network.LeaseRepository
}

// NewVMCreateRequest creates a new VMCreateRequest with its own sub-resolvers.
func NewVMCreateRequest(
	vmID, vmDir string,
	input VMCreateInput,
	provisioner model.ProvisionerType,
	cfg *config.Service,
	vmRepo vm.Repository,
	networkRepo network.Repository,
	imageRepo image.Repository,
	kernelRepo kernel.Repository,
	binaryRepo binary.Repository,
	keyRepo key.Repository,
	volumeRepo volume.Repository,
	leaseRepo network.LeaseRepository,
) *VMCreateRequest {
	return &VMCreateRequest{
		input:       input,
		vmID:        vmID,
		vmDir:       vmDir,
		provisioner: provisioner,
		cfg:         cfg,
		vmRepo:      vmRepo,
		imageRepo:   imageRepo,
		kernelRepo:  kernelRepo,
		networkRepo: networkRepo,
		binaryRepo:  binaryRepo,
		keyRepo:     keyRepo,
		volumeRepo:  volumeRepo,
		leaseRepo:   leaseRepo,
	}
}

// CloneVMInput returns a copy of the resolved result with per-VM fields replaced.
func (r *VMCreateRequest) CloneVMInput(
	resolved *ResolvedVMCreateInput,
	name, vmID, vmDir string,
) *ResolvedVMCreateInput {
	if resolved == nil {
		return nil
	}
	cp := *resolved
	cp.Name = name
	cp.VMID = vmID
	cp.VMDir = vmDir
	return &cp
}

// resolveImage resolves the image from a selector or gets the default.
func (r *VMCreateRequest) resolveImage(ctx context.Context, input *VMCreateInput) (*model.ImageItem, error) {
	if input.ExactImageID != "" {
		item, err := readExact(ctx, input.ExactImageID, r.imageRepo.Get, errs.CodeVMImageNotFound)
		if item != nil && (item.DeletedAt != nil) {
			return nil, errs.NotFound(errs.CodeVMImageNotFound, string(input.ExactImageID))
		}
		return item, err
	}
	var img *model.ImageItem
	var err error
	if input.ImageID == nil {
		img, err = image.NewResolver(r.imageRepo).GetDefault(ctx)
	} else {
		img, err = image.NewResolver(r.imageRepo).Resolve(ctx, *input.ImageID)
	}
	if err != nil {
		return nil, errs.NotFound(errs.CodeVMImageNotFound, err.Error())
	}
	if img == nil {
		return nil, errs.NotFound(
			errs.CodeVMImageNotFound,
			"No image specified and no default image set. "+
				"Use 'mvm image pull <name>' then 'mvm image default <name>', or pass --image.",
		)
	}
	return img, nil
}

// resolveKernel resolves the kernel from a selector or gets the default.
func (r *VMCreateRequest) resolveKernel(ctx context.Context, input *VMCreateInput) (*model.KernelItem, error) {
	if input.ExactKernelID != "" {
		return readExact(ctx, input.ExactKernelID, func(ctx context.Context, id string) (*model.KernelItem, error) {
			return r.kernelRepo.Get(ctx, id)
		}, errs.CodeVMKernelNotFound)
	}
	var krnl *model.KernelItem
	var err error
	if input.KernelID == nil {
		krnl, err = kernel.NewResolver(r.kernelRepo).GetDefault(ctx)
	} else {
		krnl, err = kernel.NewResolver(r.kernelRepo).Resolve(ctx, *input.KernelID)
	}
	if err != nil {
		return nil, errs.NotFound(errs.CodeVMKernelNotFound, err.Error())
	}
	if krnl == nil {
		return nil, errs.NotFound(
			errs.CodeVMKernelNotFound,
			"No kernel specified and no default kernel set. "+
				"Use 'mvm kernel pull --type <firecracker|official>' "+
				"then 'mvm kernel default <id>', or pass --kernel.",
		)
	}
	return krnl, nil
}

// resolveNetwork resolves the network from a selector or gets the default.
func (r *VMCreateRequest) resolveNetwork(ctx context.Context, input *VMCreateInput) (*model.NetworkItem, error) {
	if input.ExactNetworkID != "" {
		return readExact(ctx, input.ExactNetworkID, func(ctx context.Context, id string) (*model.NetworkItem, error) {
			return r.networkRepo.Get(ctx, id)
		}, errs.CodeVMNetworkNotFound)
	}
	var netw *model.NetworkItem
	var err error
	if input.NetworkID == nil {
		netw, err = network.NewResolver(r.networkRepo).GetDefault(ctx)
	} else {
		netw, err = network.NewResolver(r.networkRepo).Resolve(ctx, *input.NetworkID)
	}
	if err != nil {
		return nil, errs.NotFound(errs.CodeVMNetworkNotFound, err.Error())
	}
	if netw == nil {
		return nil, errs.NotFound(
			errs.CodeVMNetworkNotFound,
			"No network specified and no default network set. "+
				"Use 'mvm network create' then 'mvm network default <id>', or pass --network.",
		)
	}
	return netw, nil
}

// resolveBinary resolves the firecracker binary by ID or gets default.
func (r *VMCreateRequest) resolveBinary(ctx context.Context, input *VMCreateInput) (*model.BinaryItem, error) {
	if input.ExactBinaryID != "" {
		item, err := readExact(
			ctx,
			input.ExactBinaryID,
			func(ctx context.Context, id string) (*model.BinaryItem, error) {
				return r.binaryRepo.Get(ctx, id)
			},
			errs.CodeVMBinaryNotFound,
		)
		if item != nil && (item.Architecture != system.RuntimeArch()) {
			return nil, errs.NotFound(errs.CodeVMBinaryNotFound, string(input.ExactBinaryID))
		}
		return item, err
	}
	var fcBinary *model.BinaryItem
	if input.BinaryID != nil && *input.BinaryID != "" {
		res, err := binary.NewResolver(r.binaryRepo, system.RuntimeArch()).Resolve(ctx, *input.BinaryID)
		if err != nil {
			return nil, errs.NotFound(errs.CodeVMBinaryNotFound, err.Error())
		}
		fcBinary = res
	} else {
		defaultBin, err := binary.NewResolver(r.binaryRepo, system.RuntimeArch()).GetDefault(ctx, "firecracker")
		if err != nil {
			return nil, errs.New(errs.CodeDatabaseError, fmt.Sprintf("Failed to get default binary: %s", err.Error()))
		}
		fcBinary = defaultBin
	}
	if fcBinary == nil {
		return nil, errs.NotFound(
			errs.CodeVMBinaryNotFound,
			"No binary specified and no default binary set. Use 'mvm bin pull <version>' then 'mvm bin default <id>'.",
		)
	}
	return fcBinary, nil
}

// resolveSSHKeys resolves SSH key names to key items.
func (r *VMCreateRequest) resolveSSHKeys(ctx context.Context, input *VMCreateInput) ([]*model.SSHKeyItem, error) {
	if len(input.SSHKeySelections) != 0 {
		return r.resolveSelectedSSHKeys(ctx, input.SSHKeySelections)
	}
	if len(input.SSHKeys) == 0 {
		defaults, err := key.NewResolver(r.keyRepo).GetDefaults(ctx)
		if err != nil {
			return nil, errs.New(errs.CodeDatabaseError, fmt.Sprintf("Failed to get default SSH keys: %s", err.Error()))
		}
		return defaults, nil
	}
	result, err := key.NewResolver(r.keyRepo).ResolveMany(ctx, input.SSHKeys)
	if err != nil {
		return nil, errs.NotFound(errs.CodeVMSSHKeyNotFound, err.Error())
	}
	if len(result.Errors) > 0 && len(result.Items) == 0 {
		return nil, errs.NotFound(errs.CodeVMSSHKeyNotFound, result.Errors[0])
	}
	return result.Items, nil
}

// resolveSelectedSSHKeys preserves the partial-match behavior for literal keys.
func (r *VMCreateRequest) resolveSelectedSSHKeys(
	ctx context.Context, selections []VMDependencySelection,
) ([]*model.SSHKeyItem, error) {
	resolver := key.NewResolver(r.keyRepo)
	keys := make([]*model.SSHKeyItem, 0, len(selections))
	seen := make(map[string]bool, len(selections))
	var missing error
	for _, selection := range selections {
		var item *model.SSHKeyItem
		var err error
		if selection.ExactID != "" {
			item, err = readExact(ctx, selection.ExactID, r.keyRepo.Get, errs.CodeVMSSHKeyNotFound)
		} else {
			item, err = resolver.Resolve(ctx, selection.Selector)
		}
		if err != nil {
			if selection.ExactID != "" || !errs.IsNotFound(err) {
				return nil, errs.Wrap(errs.CodeVMSSHKeyNotFound, err)
			}
			if missing == nil {
				missing = err
			}
			continue
		}
		if !seen[item.ID] {
			seen[item.ID] = true
			keys = append(keys, item)
		}
	}
	if len(keys) == 0 && missing != nil {
		return nil, errs.NotFound(errs.CodeVMSSHKeyNotFound, missing.Error())
	}
	return keys, nil
}

// resolveVolumes resolves volume names to VolumeItems.
func (r *VMCreateRequest) resolveVolumes(ctx context.Context, input *VMCreateInput) ([]*model.VolumeItem, error) {
	if len(input.VolumeSelections) != 0 {
		volumes := make([]*model.VolumeItem, 0, len(input.VolumeSelections))
		seen := make(map[string]bool, len(input.VolumeSelections))
		for _, selection := range input.VolumeSelections {
			volumeInput := VolumeInput{ExactID: selection.ExactID}
			if selection.ExactID == "" {
				volumeInput.Identifiers = []string{selection.Selector}
			}
			items, err := volumeInput.ResolveRaw(ctx, r.volumeRepo)
			if err != nil {
				return nil, err
			}
			if item := items[0]; !seen[item.ID] {
				seen[item.ID] = true
				volumes = append(volumes, item)
			}
		}
		return volumes, nil
	}
	if len(input.Volumes) == 0 {
		return nil, nil
	}
	volumeInput := VolumeInput{Identifiers: input.Volumes}
	return volumeInput.ResolveRaw(ctx, r.volumeRepo)
}

// resolveMemory resolves mem_size_mib from input or defaults to setting.
func (r *VMCreateRequest) resolveMemory(ctx context.Context, input *VMCreateInput) (int, error) {
	if input.MemSizeMib == "" {
		return r.cfg.GetInt(ctx, "defaults.vm", "mem_size_mib")
	}
	return parseVMMemory(input.MemSizeMib)
}

func (r *VMCreateRequest) resolveExecVsockPort(ctx context.Context) (int, error) {
	if r.input.VsockPort != nil && *r.input.VsockPort != 0 {
		return *r.input.VsockPort, nil // Explicit ports passed VMCreateInput.Validate.
	}
	port, err := r.cfg.GetInt(ctx, "defaults.vm", "vsock_port")
	if err != nil {
		return 0, errs.Wrap(errs.CodeConfigError, fmt.Errorf("resolve defaults.vm.vsock_port: %w", err))
	}
	if err := validators.VMExecVsockPort(port); err != nil {
		return 0, errs.Wrap(errs.CodeConfigError, err)
	}
	return port, nil
}

func validVMGuestMemory(memoryMiB int) bool {
	return memoryMiB >= infra.MemMinMB && memoryMiB <= infra.MemMaxMB
}

func parseVMMemory(value string) (int, error) {
	memStr := strings.TrimSpace(value)
	if mib, err := strconv.Atoi(memStr); err == nil {
		return mib, nil
	}
	bytes, err := disk.ParseDiskSizeToBytes(memStr)
	if err != nil {
		return 0, errs.New(errs.CodeValidationFailed, fmt.Sprintf("Invalid memory size: %s", memStr))
	}
	return int(bytes / disk.MebibyteBytes), nil
}

// Validate rejects conflicting raw create choices without resolving dependencies.
func (input VMCreateInput) Validate() error {
	for _, selection := range []struct {
		exact       ExactResourceID
		hasSelector bool
	}{
		{input.ExactImageID, input.ImageID != nil},
		{input.ExactKernelID, input.KernelID != nil},
		{input.ExactBinaryID, input.BinaryID != nil},
		{input.ExactNetworkID, input.NetworkID != nil},
	} {
		if err := selection.exact.validate(selection.hasSelector); err != nil {
			return err
		}
	}
	if len(input.SSHKeySelections) != 0 && len(input.SSHKeys) != 0 ||
		len(input.VolumeSelections) != 0 && len(input.Volumes) != 0 {
		return errs.New(errs.CodeValidationFailed, "provide either literal dependency lists or typed selections")
	}
	for _, selections := range [][]VMDependencySelection{input.SSHKeySelections, input.VolumeSelections} {
		for _, selection := range selections {
			if err := selection.ExactID.validate(selection.Selector != ""); err != nil {
				return err
			}
		}
	}
	if err := input.Labels.Validate(); err != nil {
		return err
	}
	if input.NocloudNetPort != nil {
		return errs.New(errs.CodeValidationFailed,
			"custom NoCloud ports are unsupported; omit nocloud_net_port to use reserved gateway TCP 8000")
	}
	if err := validators.VMName(input.Name); err != nil {
		return errs.New(errs.CodeValidationFailed, fmt.Sprintf("invalid VM name: %s", err.Error()))
	}
	if input.VCPUCount != nil && (*input.VCPUCount < infra.VCPUMin || *input.VCPUCount > infra.VCPUMax) {
		return errs.New(
			errs.CodeValidationFailed,
			fmt.Sprintf("vcpu must be between %d and %d", infra.VCPUMin, infra.VCPUMax),
		)
	}
	if input.MemSizeMib != "" {
		mib, err := parseVMMemory(input.MemSizeMib)
		if err != nil {
			return err
		}
		if !validVMGuestMemory(mib) {
			return errs.New(errs.CodeValidationFailed,
				fmt.Sprintf("memory must be between %d and %d MiB", infra.MemMinMB, infra.MemMaxMB))
		}
	}
	if input.VsockPort != nil {
		if err := validators.VMExecVsockPort(*input.VsockPort); err != nil {
			return err
		}
	}
	if input.DiskSize != "" {
		bytes, err := disk.ParseDiskSizeToBytes(input.DiskSize)
		if err != nil {
			return errs.New(errs.CodeValidationFailed, fmt.Sprintf("invalid disk size: %v", err))
		}
		if bytes < disk.MebibyteBytes {
			return errs.New(errs.CodeValidationFailed, "disk size must be at least 1 MiB")
		}
	}
	if input.Count != nil && *input.Count < 1 {
		return errs.New(errs.CodeValidationFailed, "count must be positive")
	}
	if input.RequestedGuestMAC != nil && *input.RequestedGuestMAC != "" {
		if err := validators.MAC(*input.RequestedGuestMAC); err != nil {
			return errs.New(errs.CodeValidationFailed, err.Error())
		}
	}
	if input.RequestedGuestIP != nil && *input.RequestedGuestIP != "" {
		if err := validators.IPv4Address(*input.RequestedGuestIP, "guest IP", true, "", ""); err != nil {
			return errs.New(errs.CodeValidationFailed, err.Error())
		}
	}
	if !input.NoNetwork {
		return nil
	}
	if input.NetworkID != nil || input.ExactNetworkID != "" ||
		input.RequestedGuestIP != nil || input.RequestedGuestMAC != nil {
		return errs.New(errs.CodeValidationFailed,
			"--no-network cannot be combined with --network, --ip, or --mac")
	}
	if input.CloudInitMode != nil && *input.CloudInitMode == string(model.CloudInitModeNET) {
		return errs.New(errs.CodeValidationFailed, "--no-network cannot use NoCloud NET mode")
	}
	for argument := range strings.FieldsSeq(input.BootArgs) {
		if strings.HasPrefix(argument, "ip=") || strings.HasPrefix(argument, "ds=") {
			return errs.New(errs.CodeValidationFailed,
				"--no-network cannot use network boot arguments")
		}
	}
	return nil
}

// Resolve resolves all inputs to explicit values and validates.
func (r *VMCreateRequest) Resolve(ctx context.Context) (*ResolvedVMCreateInput, error) {
	input := &r.input
	if err := input.Validate(); err != nil {
		return nil, err
	}
	// Resolve image, kernel, optional managed network, binary, keys, volumes.
	img, err := r.resolveImage(ctx, input)
	if err != nil {
		return nil, err
	}
	krnl, err := r.resolveKernel(ctx, input)
	if err != nil {
		return nil, err
	}
	placement := model.VMNetworkPlacementManaged
	var netw *model.NetworkItem
	if input.NoNetwork {
		placement = model.VMNetworkPlacementNetworkless
	} else {
		netw, err = r.resolveNetwork(ctx, input)
		if err != nil {
			return nil, err
		}
	}
	fcBinary, err := r.resolveBinary(ctx, input)
	if err != nil {
		return nil, err
	}
	sshKeys, err := r.resolveSSHKeys(ctx, input)
	if err != nil {
		return nil, err
	}
	vols, err := r.resolveVolumes(ctx, input)
	if err != nil {
		return nil, err
	}
	for _, vol := range vols {
		if err := model.ValidateRawVolumeCapacity(uint64(vol.SizeBytes)); err != nil {
			return nil, errs.WrapMsg(errs.CodeValidationFailed,
				fmt.Sprintf("volume %q has an unaligned capacity; grow it before launch", vol.Name), err)
		}
	}
	// Resolve writeback from config, CLI flag overrides
	writeback := false
	if cfgVal, cfgErr := r.cfg.GetString(ctx, "defaults.firecracker", "drive_cache_type"); cfgErr == nil {
		writeback = cfgVal == model.CacheTypeWriteback
	}
	if input.Writeback != nil {
		writeback = *input.Writeback
	}
	extraDrives := volume.VolumesToDrives(vols)
	// A networkless VM has no prefix or netmask to infer from defaults.
	var networkPrefixLen int
	var networkNetmask string
	if netw != nil {
		_, ipv4Net, parseErr := net.ParseCIDR(netw.Subnet)
		if parseErr != nil {
			return nil, errs.New(errs.CodeNetworkNotFound, fmt.Sprintf("Invalid network subnet: %s", netw.Subnet))
		}
		networkPrefixLen, _ = ipv4Net.Mask.Size()
		networkNetmask = net.IP(ipv4Net.Mask).String()
	}
	rootfsDiskSizeBytes, rootfsDiskSizeMib, err := r.resolveRootfsSize(img)
	if err != nil {
		return nil, err
	}
	memMib, err := r.resolveMemory(ctx, input)
	if err != nil {
		return nil, err
	}
	var vcpuCount int
	if input.VCPUCount != nil {
		vcpuCount = *input.VCPUCount
	} else {
		vcpuCount, err = r.cfg.GetInt(ctx, "defaults.vm", "vcpu_count")
		if err != nil {
			return nil, errs.Wrap(errs.CodeConfigError, fmt.Errorf("resolve defaults.vm.vcpu_count: %w", err))
		}
	}
	if err := validateVMResolvedMachine(vcpuCount, memMib); err != nil {
		return nil, err
	}
	cgroupLimits, err := r.resolveCgroupLimits(ctx, vcpuCount, memMib)
	if err != nil {
		return nil, err
	}
	vsockPort, err := r.resolveExecVsockPort(ctx)
	if err != nil {
		return nil, err
	}
	// Resolve cloud-init mode
	// Default to "off" when no explicit mode is set — the provisioner injects
	// SSH keys directly into the rootfs regardless of cloud-init mode.
	if input.CloudInitMode == nil && len(sshKeys) > 0 && input.CloudInitISOPath == nil {
		ciStr := string(model.CloudInitModeOFF)
		input.CloudInitMode = &ciStr
	}
	ciResult, err := cloudinit.ResolveMode(input.CloudInitMode, input.CloudInitISOPath)
	if err != nil {
		return nil, err
	}
	ciMode := ciResult.Mode
	if input.NoNetwork && ciMode == model.CloudInitModeNET {
		return nil, errs.New(errs.CodeValidationFailed, "--no-network cannot use NoCloud NET mode")
	}
	// Resolve nested_virt
	nestedVirt, _ := r.cfg.GetBool(ctx, "defaults.vm", "nested_virt")
	if input.NestedVirt != nil {
		nestedVirt = *input.NestedVirt
	}
	// Resolve CPU config
	var cpuConfig map[string]any
	if input.CPUConfig != nil {
		cpuConfig = input.CPUConfig
	}
	if input.CPUTemplate != "" {
		if cpuConfig != nil {
			return nil, errs.New(
				errs.CodeVMCreateFailed,
				"Cannot specify both --cpu-template and a pre-resolved cpu_config",
				errs.WithClass(errs.ClassValidation),
			)
		}
		data, readErr := os.ReadFile(input.CPUTemplate)
		if readErr != nil {
			return nil, errs.New(
				errs.CodeVMCreateFailed,
				fmt.Sprintf("Cannot read CPU template: %s", readErr.Error()),
				errs.WithClass(errs.ClassValidation),
			)
		}
		var parsed any
		if jsonErr := json.Unmarshal(data, &parsed); jsonErr != nil {
			return nil, errs.New(
				errs.CodeVMCreateFailed,
				fmt.Sprintf("Invalid CPU template JSON: %s", jsonErr.Error()),
				errs.WithClass(errs.ClassValidation),
			)
		}
		var ok bool
		cpuConfig, ok = parsed.(map[string]any)
		if !ok {
			return nil, errs.New(
				errs.CodeVMCreateFailed,
				"CPU template must be a JSON object",
				errs.WithClass(errs.ClassValidation),
			)
		}
	}
	pciEnabled, _ := r.cfg.GetBool(ctx, "defaults.vm", "pci_enabled")
	if input.PCIEnabled != nil {
		pciEnabled = *input.PCIEnabled
	}
	// Resolve boot_args
	bootArgs := input.BootArgs
	if bootArgs == "" {
		defaultBootArgs, _ := r.cfg.GetString(ctx, "defaults.vm", "boot_args")
		bootArgs = defaultBootArgs + " root=UUID=" + img.FSUUID
	}
	if input.NoNetwork {
		for argument := range strings.FieldsSeq(bootArgs) {
			if strings.HasPrefix(argument, "ip=") || strings.HasPrefix(argument, "ds=") {
				return nil, errs.New(errs.CodeValidationFailed,
					"--no-network cannot use network boot arguments from input or defaults")
			}
		}
	}
	// Resolve lsm_flags
	lsmFlags := input.LSMFlags
	if lsmFlags == "" {
		lsmFlags, _ = r.cfg.GetString(ctx, "defaults.vm", "lsm_flags")
	}
	// Resolve enable_console
	enableConsole, _ := r.cfg.GetBool(ctx, "defaults.vm", "enable_console")
	if input.EnableConsole != nil {
		enableConsole = *input.EnableConsole
	}
	// Resolve enable_logging
	enableLogging, _ := r.cfg.GetBool(ctx, "defaults.vm", "enable_logging")
	if input.EnableLogging != nil {
		enableLogging = *input.EnableLogging
	}
	// Resolve enable_metrics
	enableMetrics, _ := r.cfg.GetBool(ctx, "defaults.vm", "enable_metrics")
	if input.EnableMetrics != nil {
		enableMetrics = *input.EnableMetrics
	}
	// Resolve user
	user, _ := r.cfg.GetString(ctx, "defaults.vm", "ssh_user")
	if input.User != nil && *input.User != "" {
		user = *input.User
	}
	// Resolve config defaults
	dnsServer, _ := r.cfg.GetString(ctx, "defaults.vm", "dns_server")
	rootUID, _ := r.cfg.GetInt(ctx, "defaults.vm", "root_uid")
	rootGID, _ := r.cfg.GetInt(ctx, "defaults.vm", "root_gid")
	userUID, _ := r.cfg.GetInt(ctx, "defaults.vm", "user_uid")
	userGID, _ := r.cfg.GetInt(ctx, "defaults.vm", "user_gid")
	guestMACPrefix, _ := r.cfg.GetString(ctx, "defaults.vm", "guest_mac_prefix")
	logLevel, _ := r.cfg.GetString(ctx, "defaults.firecracker", "log_level")
	nocloudKillAfter, _ := r.cfg.GetDuration(ctx, "defaults.cloudinit", "nocloud_kill_after")
	// Build the resolved result
	result := &ResolvedVMCreateInput{
		Labels:                maps.Clone(input.Labels),
		Name:                  input.Name,
		VMID:                  r.vmID,
		VMDir:                 r.vmDir,
		VCPUCount:             vcpuCount,
		MemSizeMib:            memMib,
		User:                  user,
		DNSServer:             dnsServer,
		RootUID:               rootUID,
		RootGID:               rootGID,
		UserUID:               userUID,
		UserGID:               userGID,
		GuestMACPrefix:        guestMACPrefix,
		NetworkPlacement:      placement,
		Network:               netw,
		Image:                 img,
		Kernel:                krnl,
		Binary:                fcBinary,
		NetworkPrefixLen:      networkPrefixLen,
		CloudInitMode:         ciMode,
		SkipCINetworkConfig:   input.SkipCINetworkConfig || input.NoNetwork,
		PCIEnabled:            pciEnabled,
		NestedVirt:            nestedVirt,
		CPUConfig:             infra.MapToStruct[model.CpuConfig](cpuConfig),
		EnableConsole:         enableConsole,
		EnableLogging:         enableLogging,
		EnableMetrics:         enableMetrics,
		KeepCloudInitISO:      input.KeepCloudInitISO,
		SkipCleanup:           input.SkipCleanup,
		SkipDeblob:            input.SkipDeblob,
		NetworkNetmask:        networkNetmask,
		DiskSizeBytes:         rootfsDiskSizeBytes,
		DiskSizeMib:           rootfsDiskSizeMib,
		Provisioner:           r.provisioner,
		LSMFlags:              lsmFlags,
		RequestedGuestIP:      input.RequestedGuestIP,
		RequestedGuestMAC:     input.RequestedGuestMAC,
		NocloudNetPort:        input.NocloudNetPort,
		CustomCloudInitConfig: input.CustomCloudInitConfig,
		CloudInitISOPath:      ciResult.ISOPath,
		BootArgs:              bootArgs,
		SSHKeys:               sshKeys,
		Volumes:               vols,
		ExtraDrives:           extraDrives,
		// Firecracker defaults
		LogLevel: logLevel,
		// Cloud-init defaults
		NoCloudKillAfter: nocloudKillAfter,
		VsockPort:        vsockPort,
		Writeback:        writeback,
		CgroupLimits:     cgroupLimits,
	}
	// Validate
	if err := r.ensureValidate(ctx, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (r *VMCreateRequest) resolveCgroupLimits(
	ctx context.Context, vcpuCount, memoryMiB int,
) (model.VMCgroupLimits, error) {
	headroom, err := r.cfg.GetInt(ctx, "defaults.vm", "cgroup_vmm_headroom_mib")
	if err != nil {
		return model.VMCgroupLimits{}, errs.Wrap(errs.CodeConfigError,
			fmt.Errorf("resolve defaults.vm.cgroup_vmm_headroom_mib: %w", err))
	}
	weight, err := r.cfg.GetInt(ctx, "defaults.vm", "cgroup_cpu_weight")
	if err != nil {
		return model.VMCgroupLimits{}, errs.Wrap(errs.CodeConfigError,
			fmt.Errorf("resolve defaults.vm.cgroup_cpu_weight: %w", err))
	}
	pidsMax, err := r.cfg.GetInt(ctx, "defaults.vm", "cgroup_pids_max")
	if err != nil {
		return model.VMCgroupLimits{}, errs.Wrap(errs.CodeConfigError,
			fmt.Errorf("resolve defaults.vm.cgroup_pids_max: %w", err))
	}
	swapMax, err := r.cfg.GetInt(ctx, "defaults.vm", "cgroup_swap_max_bytes")
	if err != nil {
		return model.VMCgroupLimits{}, errs.Wrap(errs.CodeConfigError,
			fmt.Errorf("resolve defaults.vm.cgroup_swap_max_bytes: %w", err))
	}
	return model.NewVMCgroupLimits(vcpuCount, memoryMiB, model.VMCgroupPolicy{
		VMMHeadroomMiB: int64(headroom), CPUWeight: int64(weight),
		PIDsMax: int64(pidsMax), SwapMaxBytes: int64(swapMax),
	})
}

func validateVMResolvedMachine(vcpuCount, memoryMiB int) error {
	if vcpuCount < infra.VCPUMin || vcpuCount > infra.VCPUMax {
		return errs.New(errs.CodeVMCreateFailed,
			fmt.Sprintf("Invalid vcpu=%d: must be between %d and %d", vcpuCount, infra.VCPUMin, infra.VCPUMax),
			errs.WithClass(errs.ClassValidation),
		)
	}
	if !validVMGuestMemory(memoryMiB) {
		return errs.New(
			errs.CodeVMCreateFailed,
			fmt.Sprintf(
				"Invalid mem_size_mib=%d: must be between %d and %d",
				memoryMiB,
				infra.MemMinMB,
				infra.MemMaxMB,
			),
			errs.WithClass(errs.ClassValidation),
		)
	}
	return nil
}

// resolveRootfsSize preserves exact XFS targets for LoopMount. The materialized
// rootfs supplies the default because XFS cannot grow to the padded image minimum.
func (r *VMCreateRequest) resolveRootfsSize(img *model.ImageItem) (int64, int, error) {
	if img != nil && img.FSType == "xfs" && r.provisioner == model.ProvisionerLoopMount {
		if r.input.DiskSize == "" {
			return 0, 0, nil
		}
		bytes, err := disk.ParseExactDiskSize(r.input.DiskSize)
		return bytes, int(bytes / disk.MebibyteBytes), err
	}
	if img == nil || img.MinRootfsSizeMiB == 0 {
		imageRef := "<default>"
		if r.input.ImageID != nil {
			imageRef = *r.input.ImageID
		} else if r.input.ExactImageID != "" {
			imageRef = string(r.input.ExactImageID)
		}
		return 0, 0, errs.New(
			errs.CodeVMCreateFailed,
			fmt.Sprintf(
				"Image %s is missing minimum_rootfs_size_mib. "+
					"This image was created with an older version. "+
					"Re-import the image: mvm image pull <slug> --force",
				imageRef,
			),
			errs.WithClass(errs.ClassValidation),
		)
	}
	sizeMiB := img.MinRootfsSizeMiB
	if r.input.DiskSize != "" {
		bytes, err := disk.ParseDiskSizeToBytes(r.input.DiskSize)
		if err != nil {
			return 0, 0, errs.New(errs.CodeValidationFailed, fmt.Sprintf("Invalid disk size: %s", err.Error()))
		}
		sizeMiB = int(bytes / disk.MebibyteBytes)
	}
	if sizeMiB < img.MinRootfsSizeMiB {
		return 0, 0, errs.New(
			errs.CodeVMCreateFailed,
			fmt.Sprintf(
				"Requested disk size is smaller than minimum required (%d MiB). Use a larger size or choose a different image.",
				img.MinRootfsSizeMiB,
			),
			errs.WithClass(errs.ClassValidation),
		)
	}
	return int64(sizeMiB) * disk.MebibyteBytes, sizeMiB, nil
}

// ensureValidate validates resolved dependencies and batch constraints.
func (r *VMCreateRequest) ensureValidate(ctx context.Context, result *ResolvedVMCreateInput) error {
	if result == nil {
		return errs.New(errs.CodeVMCreateFailed, "Failed to resolve necessary dependencies to validate")
	}
	if result.RequestedGuestMAC != nil && *result.RequestedGuestMAC != "" {
		if err := validators.MAC(*result.RequestedGuestMAC); err != nil {
			return errs.New(errs.CodeValidationFailed, err.Error())
		}
	}
	if result.RequestedGuestIP != nil && *result.RequestedGuestIP != "" && result.Network != nil {
		if err := validators.IPv4Address(
			*result.RequestedGuestIP,
			"Guest IP",
			true,
			result.Network.Subnet,
			result.Network.IPv4Gateway,
		); err != nil {
			return errs.New(errs.CodeValidationFailed, err.Error())
		}
	}
	if err := validateVMResolvedMachine(result.VCPUCount, result.MemSizeMib); err != nil {
		return err
	}
	switch result.NetworkPlacement {
	case model.VMNetworkPlacementManaged:
		if result.Network == nil {
			return errs.New(errs.CodeValidationFailed, "managed VM creation requires a network")
		}
	case model.VMNetworkPlacementNetworkless:
		if result.Network != nil || result.NetworkPrefixLen != 0 || result.NetworkNetmask != "" ||
			!result.SkipCINetworkConfig || result.CloudInitMode == model.CloudInitModeNET {
			return errs.New(errs.CodeValidationFailed, "networkless VM creation contains managed network state")
		}
	default:
		return errs.New(errs.CodeValidationFailed, "VM creation network placement is invalid")
	}
	kernelPath := result.Kernel.Path
	if _, err := os.Stat(kernelPath); os.IsNotExist(err) {
		return errs.New(
			errs.CodeVMCreateFailed,
			fmt.Sprintf("Kernel not found: %s", kernelPath),
			errs.WithClass(errs.ClassValidation),
		)
	}
	// The selected Firecracker binary lives in a root-only release store. The
	// unprivileged caller cannot traverse that store; root launch admission pins
	// and verifies the installed release before executing it.
	if result.CustomCloudInitConfig != nil && *result.CustomCloudInitConfig != "" {
		if _, err := os.Stat(*result.CustomCloudInitConfig); os.IsNotExist(err) {
			return errs.New(
				errs.CodeVMCreateFailed,
				fmt.Sprintf("Cloud-init config file not found: %s", *result.CustomCloudInitConfig),
				errs.WithClass(errs.ClassValidation),
			)
		}
	}
	if result.BootArgs != "" {
		for component := range strings.FieldsSeq(result.BootArgs) {
			if err := validators.BootArgComponent(component, "boot_args"); err != nil {
				return errs.New(errs.CodeValidationFailed, fmt.Sprintf("Invalid boot_args: %s", err.Error()))
			}
		}
	}
	if result.LSMFlags != "" {
		if err := validators.BootArgComponent(result.LSMFlags, "lsm_flags"); err != nil {
			return errs.New(errs.CodeValidationFailed, fmt.Sprintf("Invalid lsm_flags: %s", err.Error()))
		}
	}
	// Batch validation
	count := 1
	if r.input.Count != nil {
		count = *r.input.Count
	}
	if count < 1 {
		return errs.New(errs.CodeVMCreateFailed, "--count must be at least 1", errs.WithClass(errs.ClassValidation))
	}
	// Check VM limit
	vmCount, err := r.vmRepo.Count(ctx)
	if err != nil {
		return errs.New(errs.CodeDatabaseError, fmt.Sprintf("Failed to count VMs: %s", err.Error()))
	}
	maxVMs, _ := r.cfg.GetInt(ctx, "settings.vm", "max_vms")
	if vmCount >= maxVMs {
		return errs.New(errs.CodeVMResourceExhausted,
			fmt.Sprintf("VM limit reached (%d). Remove existing VMs before creating new ones.", maxVMs),
		)
	}
	if count > 1 {
		if r.input.RequestedGuestIP != nil {
			return errs.New(
				errs.CodeVMCreateFailed,
				"Cannot specify --ip with --count > 1",
				errs.WithClass(errs.ClassValidation),
			)
		}
		if r.input.RequestedGuestMAC != nil {
			return errs.New(
				errs.CodeVMCreateFailed,
				"Cannot specify --mac with --count > 1",
				errs.WithClass(errs.ClassValidation),
			)
		}
		// Check subnet capacity
		if result.Network != nil {
			available, availErr := r.leaseRepo.CountAvailable(ctx, result.Network.ID)
			if availErr == nil && count > available {
				return errs.New(errs.CodeNetworkLeaseExhausted,
					fmt.Sprintf("Subnet has only %d IPs available, but %d VMs requested", available, count),
					errs.WithClass(errs.ClassValidation),
				)
			}
		}
		// Check global VM limit for batch
		if vmCount+count > maxVMs {
			return errs.New(
				errs.CodeVMResourceExhausted,
				fmt.Sprintf(
					"Creating %d VMs would exceed the limit (%d/%d). Remove existing VMs first.",
					count,
					vmCount,
					maxVMs,
				),
			)
		}
	}
	return nil
}
