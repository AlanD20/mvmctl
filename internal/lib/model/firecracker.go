package model

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math"
	"os"

	"mvmctl/pkg/errs"
)

const (
	cgroupCPUPeriodMicros int64 = 100000
	cgroupMiBBytes        int64 = 1 << 20
)

// VMCgroupPolicyVersion identifies pressure-only VM memory control.
const VMCgroupPolicyVersion = 2

// VMCgroupPolicy contains configurable inputs used to derive a VM resource envelope.
type VMCgroupPolicy struct {
	VMMHeadroomMiB int64 `json:"vmm_headroom_mib" db:"vmm_headroom_mib"`
	CPUWeight      int64 `json:"cpu_weight"       db:"cpu_weight"`
	PIDsMax        int64 `json:"pids_max"         db:"pids_max"`
	SwapMaxBytes   int64 `json:"swap_max_bytes"   db:"swap_max_bytes"`
}

// VMCgroupLimits is the persisted, typed cgroup-v2 resource intent for one VM.
type VMCgroupLimits struct {
	PolicyVersion   int   `json:"policy_version"     db:"policy_version"`
	CPUQuotaMicros  int64 `json:"cpu_quota_micros"  db:"cpu_quota_micros"`
	CPUPeriodMicros int64 `json:"cpu_period_micros" db:"cpu_period_micros"`
	CPUWeight       int64 `json:"cpu_weight"        db:"cpu_weight"`
	MemoryHighBytes int64 `json:"memory_high_bytes" db:"memory_high_bytes"`
	MemoryMaxBytes  int64 `json:"memory_max_bytes"  db:"memory_max_bytes"`
	// MemoryMaxUnlimited distinguishes the kernel's max value from a zero-byte limit.
	// Policy v2 requires this flag and a canonical zero MemoryMaxBytes.
	MemoryMaxUnlimited bool  `json:"memory_max_unlimited" db:"memory_max_unlimited"`
	SwapMaxBytes       int64 `json:"swap_max_bytes"    db:"swap_max_bytes"`
	PIDsMax            int64 `json:"pids_max"          db:"pids_max"`
}

// VMCgroupMemoryHighBytes computes the pressure threshold without overflowing its signed byte field.
func VMCgroupMemoryHighBytes(memoryMiB int, headroomMiB int64) (int64, error) {
	if headroomMiB < 0 {
		return 0, errs.New(errs.CodeValidationFailed, "cgroup_vmm_headroom_mib must be non-negative")
	}
	const maxMiB = math.MaxInt64 / cgroupMiBBytes
	guestMiB := int64(memoryMiB)
	if guestMiB <= 0 || guestMiB > maxMiB || headroomMiB > maxMiB-guestMiB {
		return 0, errs.New(errs.CodeValidationFailed,
			"guest RAM plus cgroup_vmm_headroom_mib exceeds the supported memory.high byte range")
	}
	return (guestMiB + headroomMiB) * cgroupMiBBytes, nil
}

// ValidateVMCgroupSwapMax checks that Linux can read back the exact requested swap limit.
func ValidateVMCgroupSwapMax(bytes int64) error {
	return validateVMCgroupSwapMax(bytes, int64(os.Getpagesize()))
}

func validateVMCgroupSwapMax(bytes, pageSize int64) error {
	if bytes < 0 {
		return errs.New(errs.CodeValidationFailed, "cgroup_swap_max_bytes must be non-negative")
	}
	return validateVMCgroupMemoryPages(bytes, pageSize, "cgroup_swap_max_bytes")
}

func validateVMCgroupMemoryPages(bytes, pageSize int64, setting string) error {
	if bytes%pageSize != 0 {
		return errs.New(errs.CodeValidationFailed,
			fmt.Sprintf("%s must be a multiple of the host page size (%d bytes)", setting, pageSize))
	}
	// On the supported 64-bit Linux hosts the top page counter value is rendered as "max".
	maxFinite := (math.MaxInt64/pageSize - 1) * pageSize
	if bytes > maxFinite {
		return errs.New(errs.CodeValidationFailed,
			fmt.Sprintf("%s exceeds the largest finite host limit (%d bytes)", setting, maxFinite))
	}
	return nil
}

// Validate admits persisted or requested cgroup limits on the current host.
func (limits VMCgroupLimits) Validate() error {
	return limits.validate(int64(os.Getpagesize()))
}

func (limits VMCgroupLimits) validate(pageSize int64) error {
	if limits.PolicyVersion != VMCgroupPolicyVersion {
		return errs.New(errs.CodeValidationFailed,
			"managed VM cgroup policy requires a clean pressure-only policy-v2 VM")
	}
	if limits.CPUQuotaMicros <= 0 || limits.CPUPeriodMicros <= 0 {
		return errs.New(errs.CodeValidationFailed, "managed VM CPU cgroup limit is invalid")
	}
	if limits.CPUWeight < 1 || limits.CPUWeight > 10000 {
		return errs.New(errs.CodeValidationFailed, "cgroup_cpu_weight must be between 1 and 10000")
	}
	if limits.PIDsMax <= 0 {
		return errs.New(errs.CodeValidationFailed, "cgroup_pids_max must be positive")
	}
	if !limits.MemoryMaxUnlimited || limits.MemoryMaxBytes != 0 {
		return errs.New(errs.CodeValidationFailed, "managed VM cgroup policy requires unlimited memory.max")
	}
	if limits.MemoryHighBytes <= 0 {
		return errs.New(errs.CodeValidationFailed, "memory.high must be positive")
	}
	if err := validateVMCgroupMemoryPages(limits.MemoryHighBytes, pageSize, "memory.high"); err != nil {
		return err
	}
	return validateVMCgroupSwapMax(limits.SwapMaxBytes, pageSize)
}

// NewVMCgroupLimits derives one deterministic envelope from guest machine settings and policy.
func NewVMCgroupLimits(vcpuCount, memoryMiB int, policy VMCgroupPolicy) (VMCgroupLimits, error) {
	memoryHighBytes, err := VMCgroupMemoryHighBytes(memoryMiB, policy.VMMHeadroomMiB)
	if err != nil {
		return VMCgroupLimits{}, err
	}
	if vcpuCount <= 0 || int64(vcpuCount) > math.MaxInt64/cgroupCPUPeriodMicros {
		return VMCgroupLimits{}, errs.New(errs.CodeValidationFailed, "managed VM CPU cgroup limit is invalid")
	}
	limits := VMCgroupLimits{
		PolicyVersion:      VMCgroupPolicyVersion,
		CPUQuotaMicros:     int64(vcpuCount) * cgroupCPUPeriodMicros,
		CPUPeriodMicros:    cgroupCPUPeriodMicros,
		CPUWeight:          policy.CPUWeight,
		MemoryHighBytes:    memoryHighBytes,
		MemoryMaxUnlimited: true,
		SwapMaxBytes:       policy.SwapMaxBytes,
		PIDsMax:            policy.PIDsMax,
	}
	if err := limits.Validate(); err != nil {
		return VMCgroupLimits{}, err
	}
	return limits, nil
}

// Scan implements sql.Scanner for reading persisted cgroup limits.
func (c *VMCgroupLimits) Scan(src any) error {
	if src == nil {
		return nil
	}
	var value []byte
	switch v := src.(type) {
	case []byte:
		value = v
	case string:
		value = []byte(v)
	default:
		return fmt.Errorf("model.VMCgroupLimits: unsupported scan type %T", src)
	}
	return json.Unmarshal(value, c)
}

// Value implements driver.Valuer for persisting cgroup limits.
func (c VMCgroupLimits) Value() (driver.Value, error) {
	return json.Marshal(c)
}

// VMCgroupUsage contains current cgroup-v2 accounting values.
type VMCgroupUsage struct {
	CPUUsageMicros int64 `json:"cpu_usage_micros"  db:"cpu_usage_micros"`
	MemoryBytes    int64 `json:"memory_bytes"      db:"memory_bytes"`
	SwapBytes      int64 `json:"swap_bytes"        db:"swap_bytes"`
	PIDsCurrent    int64 `json:"pids_current"      db:"pids_current"`
}

// VMCgroupEnforcementStatus describes observed enforcement for a VM resource envelope.
type VMCgroupEnforcementStatus string

const (
	VMCgroupEnforcementInactive    VMCgroupEnforcementStatus = "inactive"
	VMCgroupEnforcementEnforced    VMCgroupEnforcementStatus = "enforced"
	VMCgroupEnforcementMismatch    VMCgroupEnforcementStatus = "mismatch"
	VMCgroupEnforcementUnavailable VMCgroupEnforcementStatus = "unavailable"
)

// VMCgroupState contains observed cgroup-v2 enforcement state.
type VMCgroupState struct {
	Path       string                    `json:"path"                 db:"-"`
	Requested  VMCgroupLimits            `json:"requested"            db:"-"`
	Actual     *VMCgroupLimits           `json:"actual,omitempty"     db:"-"`
	Usage      *VMCgroupUsage            `json:"usage,omitempty"      db:"-"`
	Status     VMCgroupEnforcementStatus `json:"status"               db:"-"`
	Mismatches []string                  `json:"mismatches,omitempty" db:"-"`
}

// --- CpuConfig ---

// CpuConfig defines CPU template configuration for Firecracker.
type CpuConfig struct {
	KvmCapabilities []string              `json:"kvm_capabilities"`
	CpuidModifiers  []CpuidLeafModifier   `json:"cpuid_modifiers,omitempty"`
	MsrModifiers    []MsrModifier         `json:"msr_modifiers,omitempty"`
	RegModifiers    []ArmRegisterModifier `json:"reg_modifiers,omitempty"`
	VcpuFeatures    []VcpuFeatures        `json:"vcpu_features,omitempty"`
}

// Scan implements sql.Scanner for reading JSON TEXT into CpuConfig.
func (c *CpuConfig) Scan(src any) error {
	if src == nil {
		return nil
	}
	var val string
	switch v := src.(type) {
	case []byte:
		val = string(v)
	case string:
		val = v
	default:
		return fmt.Errorf("model.CpuConfig: unsupported scan type %T", src)
	}
	return json.Unmarshal([]byte(val), c)
}

// Value implements driver.Valuer for writing CpuConfig as JSON TEXT.
func (c CpuConfig) Value() (driver.Value, error) {
	return json.Marshal(c)
}

// --- SnapshotExtraConfig ---

// SnapshotExtraConfig preserves the source VM's Firecracker boot configuration
// at snapshot time. Stored as JSON TEXT in the snapshots.extra_config column.
type SnapshotExtraConfig struct {
	BootArgs      string         `json:"boot_args,omitempty"`
	LSMFlags      string         `json:"lsm_flags,omitempty"`
	PCIEnabled    bool           `json:"pci_enabled,omitempty"`
	NestedVirt    bool           `json:"nested_virt,omitempty"`
	Console       bool           `json:"console,omitempty"`
	EnableLogging bool           `json:"enable_logging,omitempty"`
	EnableMetrics bool           `json:"enable_metrics,omitempty"`
	LogLevel      string         `json:"log_level,omitempty"`
	CPUConfig     *CpuConfig     `json:"cpu_config,omitempty"`
	VsockPort     int            `json:"vsock_port,omitempty"`
	VsockCID      int            `json:"vsock_cid,omitempty"`
	VsockToken    string         `json:"vsock_token,omitempty"`
	CgroupLimits  VMCgroupLimits `json:"cgroup_limits"`
}

// Scan implements sql.Scanner for reading JSON TEXT into SnapshotExtraConfig.
func (c *SnapshotExtraConfig) Scan(src any) error {
	if src == nil {
		return nil
	}
	var val string
	switch v := src.(type) {
	case []byte:
		val = string(v)
	case string:
		val = v
	default:
		return fmt.Errorf("model.SnapshotExtraConfig: unsupported scan type %T", src)
	}
	return json.Unmarshal([]byte(val), c)
}

// Value implements driver.Valuer for writing SnapshotExtraConfig as JSON TEXT.
func (c SnapshotExtraConfig) Value() (driver.Value, error) {
	return json.Marshal(c)
}

// --- CpuidRegisterModifier ---

type CpuidRegisterModifier struct {
	Register string `json:"register"`
	Bitmap   string `json:"bitmap"`
}

// --- CpuidLeafModifier ---

type CpuidLeafModifier struct {
	Leaf      string                  `json:"leaf"`
	Subleaf   string                  `json:"subleaf"`
	Flags     int                     `json:"flags"`
	Modifiers []CpuidRegisterModifier `json:"modifiers"`
}

// --- MsrModifier ---

type MsrModifier struct {
	Addr   string `json:"addr"`
	Bitmap string `json:"bitmap"`
}

// --- ArmRegisterModifier ---

type ArmRegisterModifier struct {
	Addr   string `json:"addr"`
	Bitmap string `json:"bitmap"`
}

// --- VcpuFeatures ---

type VcpuFeatures struct {
	Index  int    `json:"index"`
	Bitmap string `json:"bitmap"`
}

// --- DriveConfig ---

const (
	CacheTypeWriteback = "Writeback"
	CacheTypeUnsafe    = "Unsafe"
)

type DriveConfig struct {
	DriveID      string  `json:"drive_id"`
	PathOnHost   string  `json:"path_on_host"`
	IsRootDevice bool    `json:"is_root_device"`
	IsReadOnly   bool    `json:"is_read_only"`
	Partuuid     *string `json:"partuuid,omitempty"`
	CacheType    string  `json:"cache_type"`
	IOEngine     string  `json:"io_engine"`
	RateLimiter  any     `json:"rate_limiter,omitempty"` // RateLimiter is dynamically typed per Firecracker API spec — can be *TokenBucket, *RateLimiterConfig, or nil. Concrete type determined by Firecracker API response deserialization.
	Socket       *string `json:"socket,omitempty"`
}

// --- BootSourceConfig ---

type BootSourceConfig struct {
	BootArgs        string  `json:"boot_args"`
	KernelImagePath string  `json:"kernel_image_path"`
	InitrdPath      *string `json:"initrd_path,omitempty"`
}

// --- NetworkInterfaceConfig ---

type NetworkInterfaceConfig struct {
	IfaceID     string `json:"iface_id"`
	GuestMAC    string `json:"guest_mac"`
	HostDevName string `json:"host_dev_name"`
}

// --- MachineConfig ---

type MachineConfig struct {
	VCPUCount       int     `json:"vcpu_count"`
	MemSizeMiB      int     `json:"mem_size_mib"`
	SMT             bool    `json:"smt"`
	TrackDirtyPages bool    `json:"track_dirty_pages"`
	CPUTemplate     *string `json:"cpu_template,omitempty"`
}

// --- LoggerConfig ---

type LoggerConfig struct {
	LogPath       string `json:"log_path"`
	Level         string `json:"level"`
	ShowLevel     bool   `json:"show_level"`
	ShowLogOrigin bool   `json:"show_log_origin"`
}

// --- MetricsConfig ---

type MetricsConfig struct {
	MetricsPath string `json:"metrics_path"`
}

// --- FirecrackerVMConfig ---

// FirecrackerVMConfig is the JSON-serializable top-level Firecracker VM config.
// This struct is written to the --config-file JSON that Firecracker reads at boot.
// Optional sections use pointer fields with omitempty so they're omitted from JSON
// when nil.
type FirecrackerVMConfig struct {
	BootSource        BootSourceConfig         `json:"boot-source"`
	Drives            []DriveConfig            `json:"drives"`
	NetworkInterfaces []NetworkInterfaceConfig `json:"network-interfaces"`
	MachineConfig     MachineConfig            `json:"machine-config"`
	Logger            *LoggerConfig            `json:"logger,omitempty"`
	Metrics           *MetricsConfig           `json:"metrics,omitempty"`
	CPUConfig         *CpuConfig               `json:"cpu-config,omitempty"`
	Vsock             *VsockConfig             `json:"vsock,omitempty"`
}

// --- FirecrackerConfigDict ---

// FirecrackerConfigDict is a dynamic JSON map — Firecracker API has variable
// response shapes that can't be statically typed.
// Raw Firecracker JSON config; schema controlled by Firecracker API, not by us
type FirecrackerConfigDict map[string]any

// --- InstanceInfo ---

type InstanceInfo struct {
	ID         string  `json:"id"`
	State      string  `json:"state"`
	VCPUCount  int     `json:"vcpu_count"`
	MemSizeMiB int     `json:"mem_size_mib"`
	BootTime   *string `json:"boot_time,omitempty"`
}

// --- InstanceDescription ---

type InstanceDescription struct {
	ID               string            `json:"id"`
	State            string            `json:"state"`
	VCPUCount        int               `json:"vcpu_count"`
	MemSizeMiB       int               `json:"mem_size_mib"`
	Flags            []string          `json:"flags"`
	IfAddr           map[string]string `json:"if_addr"`
	UsedBlockDevices []string          `json:"used_block_devices"`
}

// --- FirecrackerConfig ---

// FirecrackerConfig holds all VM configuration for spawning Firecracker.
type FirecrackerConfig struct {
	InitialLabels VMLabels `json:"-"`
	// Canonical selections for the root-owned lifecycle receiver; paths are not authority.
	CacheRoot           string `json:"cache_root"`
	KernelID            string `json:"kernel_id"`
	NetworkID           string `json:"network_id"`
	ReleaseArchitecture string `json:"release_architecture"`
	// Paths
	VMDir      string `json:"vm_dir"`
	RootfsPath string `json:"rootfs_path"`

	// Binary / kernel
	BinaryPath    string `json:"binary_path"`
	JailerPath    string `json:"jailer_path"`
	BinaryVersion string `json:"binary_version"`
	KernelPath    string `json:"kernel_path"`

	// Machine
	VCPUCount    int            `json:"vcpu_count"`
	MemSizeMiB   int            `json:"mem_size_mib"`
	CgroupLimits VMCgroupLimits `json:"cgroup_limits"`

	// Network
	NetworkPlacement VMNetworkPlacement `json:"network_placement"`
	GuestIP          string             `json:"guest_ip"`
	GuestMAC         string             `json:"guest_mac"`
	TapName          string             `json:"tap_name"`
	NetworkGateway   string             `json:"network_gateway"`
	NetworkNetmask   string             `json:"network_netmask"`

	// Image metadata
	ImageFSUUID string `json:"image_fs_uuid,omitempty"`
	ImageFSType string `json:"image_fs_type"`

	// Boot
	BootArgs string `json:"boot_args"`
	LSMFlags string `json:"lsm_flags"`

	// Feature flags
	PCIEnabled    bool `json:"pci_enabled"`
	NestedVirt    bool `json:"nested_virt"`
	EnableConsole bool `json:"enable_console"`
	EnableLogging bool `json:"enable_logging"`
	EnableMetrics bool `json:"enable_metrics"`

	// File/path overrides (full paths, no VMDir joining)
	LogLevel         string `json:"log_level"`
	LogPath          string `json:"log_path"`
	SerialOutputPath string `json:"serial_output_path"`
	MetricsPath      string `json:"metrics_path"`
	PIDPath          string `json:"pid_path"`
	ConfigPath       string `json:"config_path"`

	// Cloud-init
	ColdBoot            bool           `json:"-"`
	CloudInitMode       *CloudInitMode `json:"cloud_init_mode,omitempty"`
	CloudInitISOPath    *string        `json:"cloud_init_iso_path,omitempty"`
	CloudInitNoCloudURL *string        `json:"cloud_init_nocloud_url,omitempty"`

	// CPU config
	CPUConfig       *CpuConfig `json:"cpu_config,omitempty"`
	CPUVendor       *string    `json:"cpu_vendor,omitempty"`
	CPUArchitecture *string    `json:"cpu_architecture,omitempty"`

	// Extra drives (volumes)
	ExtraDrives []DriveConfig `json:"extra_drives,omitempty"`

	// Spawn behavior
	RelayClientFD *int   `json:"relay_client_fd,omitempty"`
	SnapshotMode  bool   `json:"snapshot_mode"`
	SnapshotDir   string `json:"snapshot_dir,omitempty"`

	// Cache type
	// When true, rootfs + volumes use "Writeback" cache (safe, guest fsync honored).
	// When false, defaults to config value or "Unsafe" (fast, guest fsync ignored).
	Writeback bool `json:"writeback,omitempty"`

	// VsockGuestCID enables the device. The core VM package derives both host and jail socket paths.
	VsockGuestCID *int `json:"vsock_guest_cid,omitempty"`
}
