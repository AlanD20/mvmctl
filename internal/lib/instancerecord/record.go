// Package instancerecord defines the persistent wire contract shared by the Jailer and prior-boot absence admission.
package instancerecord

import (
	"regexp"

	"mvmctl/internal/lib/model"
)

const (
	SchemaVersion                  = uint32(7)
	MaxRecordBytes                 = 16 * 1024
	SnapshotRestoreReceiptMaxBytes = 1 << 16
	MaxSnapshotRecordBytes         = MaxRecordBytes + (4*SnapshotRestoreReceiptMaxBytes+2)/3
)

// SizeLimit permits the larger record bound only for a snapshot restore receipt.
func SizeLimit(snapshotRestoreReceipt string) int {
	if snapshotRestoreReceipt != "" {
		return MaxSnapshotRecordBytes
	}
	return MaxRecordBytes
}

type Lifecycle string

const (
	Launching Lifecycle = "launching"
	Active    Lifecycle = "active"
	Cleaning  Lifecycle = "cleaning"
	Cleaned   Lifecycle = "cleaned"
)

type Retirement string

const (
	RetirementNone     Retirement = "none"
	RetirementPending  Retirement = "pending"
	RetirementComplete Retirement = "complete"
)

type RelayKind string

const (
	RelayAbsent  RelayKind = "absent"
	RelayPresent RelayKind = "present"
)

type RelayLifecycle string

const (
	RelayRunning  RelayLifecycle = "running"
	RelayStopping RelayLifecycle = "stopping"
	RelayStopped  RelayLifecycle = "stopped"
)

// TopologyCheckpoint records the exact cleaned journal admitted by the instance.
// A zero generation and empty digest represent observed absence.
type TopologyCheckpoint struct {
	Generation uint64 `json:"generation"`
	Digest     string `json:"sha256"`
}

var topologyDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// ValidFor admits a predecessor during launch/cleanup or a terminal binding after cleanup.
func (checkpoint TopologyCheckpoint) ValidFor(generation uint64, lifecycle Lifecycle) bool {
	if checkpoint.Generation == 0 {
		return checkpoint.Digest == ""
	}
	return (checkpoint.Generation < generation || (checkpoint.Generation == generation && lifecycle == Cleaned)) &&
		topologyDigestPattern.MatchString(checkpoint.Digest)
}

type Record struct {
	SchemaVersion      uint32                   `json:"schema_version"`
	OwnerUID           uint32                   `json:"owner_uid"`
	VMID               string                   `json:"vm_id"`
	NetworkPlacement   model.VMNetworkPlacement `json:"network_placement"`
	Lifecycle          Lifecycle                `json:"lifecycle"`
	Retirement         Retirement               `json:"retirement"`
	LaunchGeneration   uint64                   `json:"launch_generation"`
	CleanupGeneration  uint64                   `json:"cleanup_generation"`
	TopologyCheckpoint *TopologyCheckpoint      `json:"topology_checkpoint,omitempty"`
	StoppedRelease     *ReleaseIdentity         `json:"stopped_release,omitempty"`
	Launch             *Launch                  `json:"launch,omitempty"`
	Active             *ActiveIdentity          `json:"active,omitempty"`
}

type Launch struct {
	OwnerGID          uint32                   `json:"owner_gid"`
	NetworkPlacement  model.VMNetworkPlacement `json:"network_placement"`
	ExecutionIdentity ExecutionIdentity        `json:"execution_identity"`
	SnapshotID        string                   `json:"snapshot_id"`
	CacheLocator      string                   `json:"cache_locator"`
	OutputIdentity    *OutputIdentities        `json:"output_identity,omitempty"`
	HostBootID        string                   `json:"host_boot_id"`
	PID               int                      `json:"pid"`
	StartTimeTicks    uint64                   `json:"start_time_ticks"`
	Relay             LaunchRelay              `json:"relay"`
	ManagedCache      ManagedCacheIdentity     `json:"managed_cache"`
	Release           ReleaseIdentity          `json:"release"`

	StartupRelay           *ActiveRelay `json:"startup_relay,omitempty"`
	JailTree               *JailTree    `json:"jail_tree,omitempty"`
	SnapshotRestoreReceipt string       `json:"snapshot_restore_receipt,omitempty"`
}

// JailTree reserves a private staging name and binds the exact directory before publication.
type JailTree struct {
	Token     string          `json:"token"`
	Parent    ObjectIdentity  `json:"parent"`
	Directory *ObjectIdentity `json:"directory,omitempty"`
}

// Valid checks the generation-local reservation and optional descriptor identity.
func (tree JailTree) Valid() bool {
	if !ValidJailTreeToken(tree.Token) || tree.Parent.Device == 0 || tree.Parent.Inode == 0 {
		return false
	}
	return tree.Directory == nil || (tree.Directory.Device == tree.Parent.Device && tree.Directory.Inode != 0 &&
		tree.Directory.Inode != tree.Parent.Inode)
}

// ValidJailTreeToken admits only a fixed lowercase hexadecimal staging token.
func ValidJailTreeToken(token string) bool {
	return topologyDigestPattern.MatchString(token)
}

type ExecutionIdentity struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

type OutputIdentities struct {
	Log     ObjectIdentity  `json:"log"`
	Metrics *ObjectIdentity `json:"metrics,omitempty"`
}

type LaunchRelay struct {
	Kind           RelayKind `json:"kind"`
	PID            *int      `json:"pid,omitempty"`
	StartTimeTicks *uint64   `json:"start_time_ticks,omitempty"`
}

type ReleaseIdentity struct {
	Version           string `json:"version"`
	Architecture      string `json:"architecture"`
	FirecrackerSHA256 string `json:"firecracker_sha256"`
	JailerSHA256      string `json:"jailer_sha256"`
}

type ManagedCacheIdentity struct {
	DeviceMajor   uint32                    `json:"device_major"`
	DeviceMinor   uint32                    `json:"device_minor"`
	Inode         uint64                    `json:"inode"`
	MountIdentity ManagedCacheMountIdentity `json:"mount_identity"`
}

type ManagedCacheMountIdentity struct {
	Kind ManagedCacheMountIdentityKind `json:"kind"`
	ID   uint64                        `json:"id"`
}

type ManagedCacheMountIdentityKind string

const (
	ManagedCacheMountIdentityUnavailable ManagedCacheMountIdentityKind = "unavailable"
	ManagedCacheMountIdentityLegacy      ManagedCacheMountIdentityKind = "legacy"
	ManagedCacheMountIdentityUnique      ManagedCacheMountIdentityKind = "unique"
)

type ActiveIdentity struct {
	UserIDs             ProcessCredentialIdentity     `json:"user_ids"`
	GroupIDs            ProcessCredentialIdentity     `json:"group_ids"`
	SupplementaryGroups []uint32                      `json:"supplementary_groups"`
	MountNamespace      ObjectIdentity                `json:"mount_namespace"`
	JailRoot            ObjectIdentity                `json:"jail_root"`
	Executable          FirecrackerExecutableIdentity `json:"executable"`
	Relay               ActiveRelay                   `json:"relay"`
}

type ProcessCredentialIdentity struct {
	Real       uint32 `json:"real"`
	Effective  uint32 `json:"effective"`
	Saved      uint32 `json:"saved"`
	Filesystem uint32 `json:"filesystem"`
}

type ObjectIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

type FirecrackerExecutableIdentity struct {
	Device         uint64 `json:"device"`
	Inode          uint64 `json:"inode"`
	SizeBytes      uint64 `json:"size_bytes"`
	Mode           uint32 `json:"mode"`
	UID            uint32 `json:"uid"`
	GID            uint32 `json:"gid"`
	Links          uint64 `json:"links"`
	ManifestSHA256 string `json:"manifest_sha256"`
}

type ActiveRelay struct {
	Kind                RelayKind                  `json:"kind"`
	Lifecycle           *RelayLifecycle            `json:"lifecycle,omitempty"`
	UserIDs             *ProcessCredentialIdentity `json:"user_ids,omitempty"`
	GroupIDs            *ProcessCredentialIdentity `json:"group_ids,omitempty"`
	SupplementaryGroups *[]uint32                  `json:"supplementary_groups,omitempty"`
	MountNamespace      *ObjectIdentity            `json:"mount_namespace,omitempty"`
	Root                *ObjectIdentity            `json:"root,omitempty"`
	Executable          *RelayExecutableIdentity   `json:"executable,omitempty"`
}

type RelayExecutableIdentity struct {
	Device    uint64 `json:"device"`
	Inode     uint64 `json:"inode"`
	SizeBytes uint64 `json:"size_bytes"`
	Mode      uint32 `json:"mode"`
	UID       uint32 `json:"uid"`
	GID       uint32 `json:"gid"`
	Links     uint64 `json:"links"`
	SHA256    string `json:"sha256"`
}
