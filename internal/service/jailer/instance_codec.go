package jailer

import (
	"encoding/json"
	"strings"

	"mvmctl/internal/lib/instancerecord"
)

func encodeInstanceRecord(record instanceRecord) ([]byte, error) {
	if err := validateInstanceRecord(record); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(instanceRecordToWire(record))
	if err != nil {
		return nil, instanceAtomicError("encode instance authority record", err)
	}
	if len(raw) > instanceRecordSizeLimit(record.launch) {
		return nil, instanceAtomicError("encoded instance authority record exceeds size limit", nil)
	}
	return raw, nil
}

func decodeInstanceRecord(raw []byte) (instanceRecord, error) {
	wire, err := instancerecord.Decode(raw)
	if err != nil {
		return instanceRecord{}, instanceAtomicError("admit instance authority record", err)
	}
	record, err := instanceRecordFromWire(wire)
	if err != nil {
		return instanceRecord{}, err
	}
	if err := validateInstanceRecord(record); err != nil {
		return instanceRecord{}, err
	}
	return record, nil
}

func instanceRecordSizeLimit(launch *instanceLaunchRecord) int {
	if launch == nil {
		return maxInstanceRecordBytes
	}
	return instancerecord.SizeLimit(launch.snapshotRestoreReceipt)
}

func instanceRecordToWire(record instanceRecord) instancerecord.Record {
	wire := instancerecord.Record{
		SchemaVersion:      record.schemaVersion,
		OwnerUID:           record.ownerUID,
		VMID:               record.vmID,
		NetworkPlacement:   record.networkPlacement,
		Lifecycle:          record.lifecycle,
		Retirement:         record.retirement,
		LaunchGeneration:   record.launchGeneration,
		CleanupGeneration:  record.cleanupGeneration,
		TopologyCheckpoint: record.topologyCheckpoint,
	}
	if record.stoppedRelease != (releaseIdentity{}) {
		release := instanceReleaseToWire(record.stoppedRelease)
		wire.StoppedRelease = &release
	}
	if record.launch != nil {
		wire.Launch = instanceLaunchToWire(*record.launch)
	}
	if record.active != nil {
		wire.Active = instanceActiveToWire(*record.active)
	}
	return wire
}

func instanceReleaseToWire(release releaseIdentity) instancerecord.ReleaseIdentity {
	return instancerecord.ReleaseIdentity{
		Version: release.version, Architecture: release.architecture,
		FirecrackerSHA256: release.firecrackerSHA256, JailerSHA256: release.jailerSHA256,
	}
}

func instanceReleaseFromWire(release instancerecord.ReleaseIdentity) releaseIdentity {
	return releaseIdentity{
		version: release.Version, architecture: release.Architecture,
		firecrackerSHA256: release.FirecrackerSHA256, jailerSHA256: release.JailerSHA256,
	}
}

func instanceLaunchToWire(launch instanceLaunchRecord) *instancerecord.Launch {
	wire := &instancerecord.Launch{
		OwnerGID:         launch.ownerGID,
		NetworkPlacement: launch.networkPlacement,
		ExecutionIdentity: instancerecord.ExecutionIdentity{
			UID: launch.executionIdentity.uid,
			GID: launch.executionIdentity.gid,
		},
		SnapshotID:     launch.snapshotID,
		CacheLocator:   "/" + strings.Join(launch.cacheLocator.components, "/"),
		HostBootID:     launch.hostBootID,
		PID:            launch.process.pid,
		StartTimeTicks: launch.process.startTimeTicks,
		Relay:          instanceLaunchRelayToWire(launch.relay),
		ManagedCache: instancerecord.ManagedCacheIdentity{
			DeviceMajor: launch.cacheIdentity.deviceMajor,
			DeviceMinor: launch.cacheIdentity.deviceMinor,
			Inode:       launch.cacheIdentity.inode,
			MountIdentity: instancerecord.ManagedCacheMountIdentity{
				Kind: managedCacheMountIdentityKindToWire(launch.cacheIdentity.mountIDKind),
				ID:   launch.cacheIdentity.mountID,
			},
		},
		Release: instanceReleaseToWire(launch.release),
	}
	wire.SnapshotRestoreReceipt = launch.snapshotRestoreReceipt
	wire.JailTree = launch.jailTree
	if launch.startupRelay != nil {
		relay := instanceActiveRelayToWire(*launch.startupRelay)
		wire.StartupRelay = &relay
	}
	if launch.outputIdentity != nil {
		wire.OutputIdentity = &instancerecord.OutputIdentities{
			Log: instancerecord.ObjectIdentity{
				Device: launch.outputIdentity.log.device,
				Inode:  launch.outputIdentity.log.inode,
			},
		}
		if launch.outputIdentity.metrics != nil {
			wire.OutputIdentity.Metrics = &instancerecord.ObjectIdentity{
				Device: launch.outputIdentity.metrics.device,
				Inode:  launch.outputIdentity.metrics.inode,
			}
		}
	}
	return wire
}

func instanceLaunchRelayToWire(relay instanceLaunchRelay) instancerecord.LaunchRelay {
	wire := instancerecord.LaunchRelay{Kind: relay.kind}
	if relay.kind == instanceRelayPresent {
		pid := relay.locator.pid
		startTimeTicks := relay.locator.startTimeTicks
		wire.PID = &pid
		wire.StartTimeTicks = &startTimeTicks
	}
	return wire
}

func instanceActiveToWire(active instanceActiveIdentity) *instancerecord.ActiveIdentity {
	return &instancerecord.ActiveIdentity{
		UserIDs:             processCredentialIdentityToWire(active.userIDs),
		GroupIDs:            processCredentialIdentityToWire(active.groupIDs),
		SupplementaryGroups: append([]uint32{}, active.supplementaryGroups...),
		MountNamespace:      instanceObjectIdentityToWire(active.mountNamespace),
		JailRoot:            instanceObjectIdentityToWire(active.jailRoot),
		Executable: instancerecord.FirecrackerExecutableIdentity{
			Device:         active.executable.device,
			Inode:          active.executable.inode,
			SizeBytes:      active.executable.sizeBytes,
			Mode:           active.executable.mode,
			UID:            active.executable.uid,
			GID:            active.executable.gid,
			Links:          active.executable.links,
			ManifestSHA256: active.executable.manifestSHA256,
		},
		Relay: instanceActiveRelayToWire(active.relay),
	}
}

func instanceActiveRelayToWire(relay instanceActiveRelay) instancerecord.ActiveRelay {
	wire := instancerecord.ActiveRelay{Kind: relay.kind}
	if relay.kind != instanceRelayPresent {
		return wire
	}
	lifecycle := relay.lifecycle
	wire.Lifecycle = &lifecycle
	userIDs := processCredentialIdentityToWire(relay.userIDs)
	groupIDs := processCredentialIdentityToWire(relay.groupIDs)
	mountNamespace := instanceObjectIdentityToWire(relay.mountNamespace)
	root := instanceObjectIdentityToWire(relay.root)
	executable := instancerecord.RelayExecutableIdentity{
		Device:    relay.executable.device,
		Inode:     relay.executable.inode,
		SizeBytes: relay.executable.sizeBytes,
		Mode:      relay.executable.mode,
		UID:       relay.executable.uid,
		GID:       relay.executable.gid,
		Links:     relay.executable.links,
		SHA256:    relay.executable.sha256,
	}
	wire.UserIDs = &userIDs
	wire.GroupIDs = &groupIDs
	supplementaryGroups := append([]uint32{}, relay.supplementaryGroups...)
	wire.SupplementaryGroups = &supplementaryGroups
	wire.MountNamespace = &mountNamespace
	wire.Root = &root
	wire.Executable = &executable
	return wire
}

func instanceRecordFromWire(wire instancerecord.Record) (instanceRecord, error) {
	record := instanceRecord{
		schemaVersion:      wire.SchemaVersion,
		ownerUID:           wire.OwnerUID,
		vmID:               wire.VMID,
		networkPlacement:   wire.NetworkPlacement,
		lifecycle:          wire.Lifecycle,
		retirement:         wire.Retirement,
		launchGeneration:   wire.LaunchGeneration,
		cleanupGeneration:  wire.CleanupGeneration,
		topologyCheckpoint: wire.TopologyCheckpoint,
	}
	if wire.StoppedRelease != nil {
		record.stoppedRelease = instanceReleaseFromWire(*wire.StoppedRelease)
	}
	if wire.Launch != nil {
		launch, err := instanceLaunchFromWire(*wire.Launch)
		if err != nil {
			return instanceRecord{}, err
		}
		record.launch = &launch
	}
	if wire.Active != nil {
		active, err := instanceActiveFromWire(*wire.Active)
		if err != nil {
			return instanceRecord{}, err
		}
		record.active = &active
	}
	return record, nil
}

func instanceLaunchFromWire(wire instancerecord.Launch) (instanceLaunchRecord, error) {
	locator, err := parseManagedCacheLocator(wire.CacheLocator)
	if err != nil {
		return instanceLaunchRecord{}, err
	}
	cacheIdentity, err := managedCacheIdentityFromWire(wire.ManagedCache)
	if err != nil {
		return instanceLaunchRecord{}, err
	}
	relay := instanceLaunchRelay{kind: wire.Relay.Kind}
	if wire.Relay.PID != nil {
		relay.locator.pid = *wire.Relay.PID
	}
	if wire.Relay.StartTimeTicks != nil {
		relay.locator.startTimeTicks = *wire.Relay.StartTimeTicks
	}
	launch := instanceLaunchRecord{
		ownerGID:          wire.OwnerGID,
		networkPlacement:  wire.NetworkPlacement,
		executionIdentity: vmExecutionIdentity{uid: wire.ExecutionIdentity.UID, gid: wire.ExecutionIdentity.GID},
		snapshotID:        wire.SnapshotID,
		cacheLocator:      locator,
		hostBootID:        wire.HostBootID,
		process:           instanceProcessLocator{pid: wire.PID, startTimeTicks: wire.StartTimeTicks},
		relay:             relay,
		cacheIdentity:     cacheIdentity,
		release:           instanceReleaseFromWire(wire.Release),
	}
	launch.snapshotRestoreReceipt = wire.SnapshotRestoreReceipt
	launch.jailTree = wire.JailTree
	if wire.StartupRelay != nil {
		relay, err := instanceActiveRelayFromWire(*wire.StartupRelay)
		if err != nil {
			return instanceLaunchRecord{}, err
		}
		launch.startupRelay = &relay
	}
	if wire.OutputIdentity != nil {
		launch.outputIdentity = &instanceOutputIdentities{
			log: instanceObjectIdentity{device: wire.OutputIdentity.Log.Device, inode: wire.OutputIdentity.Log.Inode},
		}
		if wire.OutputIdentity.Metrics != nil {
			launch.outputIdentity.metrics = &instanceObjectIdentity{
				device: wire.OutputIdentity.Metrics.Device,
				inode:  wire.OutputIdentity.Metrics.Inode,
			}
		}
	}
	return launch, nil
}

func instanceActiveFromWire(wire instancerecord.ActiveIdentity) (instanceActiveIdentity, error) {
	relay, err := instanceActiveRelayFromWire(wire.Relay)
	if err != nil {
		return instanceActiveIdentity{}, err
	}
	return instanceActiveIdentity{
		userIDs:             processCredentialIdentityFromWire(wire.UserIDs),
		groupIDs:            processCredentialIdentityFromWire(wire.GroupIDs),
		supplementaryGroups: append([]uint32{}, wire.SupplementaryGroups...),
		mountNamespace:      instanceObjectIdentityFromWire(wire.MountNamespace),
		jailRoot:            instanceObjectIdentityFromWire(wire.JailRoot),
		executable: instanceFirecrackerExecutableIdentity{
			device:         wire.Executable.Device,
			inode:          wire.Executable.Inode,
			sizeBytes:      wire.Executable.SizeBytes,
			mode:           wire.Executable.Mode,
			uid:            wire.Executable.UID,
			gid:            wire.Executable.GID,
			links:          wire.Executable.Links,
			manifestSHA256: wire.Executable.ManifestSHA256,
		},
		relay: relay,
	}, nil
}

func instanceActiveRelayFromWire(wire instancerecord.ActiveRelay) (instanceActiveRelay, error) {
	relay := instanceActiveRelay{kind: wire.Kind}
	if wire.Kind != instanceRelayPresent {
		return relay, nil
	}
	if wire.Lifecycle == nil || wire.UserIDs == nil || wire.GroupIDs == nil || wire.SupplementaryGroups == nil ||
		wire.MountNamespace == nil ||
		wire.Root == nil || wire.Executable == nil {
		return instanceActiveRelay{}, instanceAtomicError("active instance relay identity is incomplete", nil)
	}
	relay.lifecycle = *wire.Lifecycle
	relay.userIDs = processCredentialIdentityFromWire(*wire.UserIDs)
	relay.groupIDs = processCredentialIdentityFromWire(*wire.GroupIDs)
	relay.supplementaryGroups = append([]uint32{}, (*wire.SupplementaryGroups)...)
	relay.mountNamespace = instanceObjectIdentityFromWire(*wire.MountNamespace)
	relay.root = instanceObjectIdentityFromWire(*wire.Root)
	relay.executable = instanceRelayExecutableIdentity{
		device:    wire.Executable.Device,
		inode:     wire.Executable.Inode,
		sizeBytes: wire.Executable.SizeBytes,
		mode:      wire.Executable.Mode,
		uid:       wire.Executable.UID,
		gid:       wire.Executable.GID,
		links:     wire.Executable.Links,
		sha256:    wire.Executable.SHA256,
	}
	return relay, nil
}

func processCredentialIdentityToWire(identity processCredentialIdentity) instancerecord.ProcessCredentialIdentity {
	return instancerecord.ProcessCredentialIdentity{
		Real:       identity.real,
		Effective:  identity.effective,
		Saved:      identity.saved,
		Filesystem: identity.filesystem,
	}
}

func processCredentialIdentityFromWire(wire instancerecord.ProcessCredentialIdentity) processCredentialIdentity {
	return processCredentialIdentity{
		real:       wire.Real,
		effective:  wire.Effective,
		saved:      wire.Saved,
		filesystem: wire.Filesystem,
	}
}

func instanceObjectIdentityToWire(identity instanceObjectIdentity) instancerecord.ObjectIdentity {
	return instancerecord.ObjectIdentity{Device: identity.device, Inode: identity.inode}
}

func instanceObjectIdentityFromWire(wire instancerecord.ObjectIdentity) instanceObjectIdentity {
	return instanceObjectIdentity{device: wire.Device, inode: wire.Inode}
}

func managedCacheMountIdentityKindToWire(
	kind managedCacheMountIdentityKind,
) instancerecord.ManagedCacheMountIdentityKind {
	switch kind {
	case managedCacheMountIdentityUnavailable:
		return instancerecord.ManagedCacheMountIdentityUnavailable
	case managedCacheMountIdentityLegacy:
		return instancerecord.ManagedCacheMountIdentityLegacy
	case managedCacheMountIdentityUnique:
		return instancerecord.ManagedCacheMountIdentityUnique
	default:
		return ""
	}
}

func managedCacheIdentityFromWire(wire instancerecord.ManagedCacheIdentity) (managedCacheIdentity, error) {
	var kind managedCacheMountIdentityKind
	switch wire.MountIdentity.Kind {
	case instancerecord.ManagedCacheMountIdentityUnavailable:
		kind = managedCacheMountIdentityUnavailable
	case instancerecord.ManagedCacheMountIdentityLegacy:
		kind = managedCacheMountIdentityLegacy
	case instancerecord.ManagedCacheMountIdentityUnique:
		kind = managedCacheMountIdentityUnique
	default:
		return managedCacheIdentity{}, instanceAtomicError(
			"instance authority managed cache mount identity kind is invalid",
			nil,
		)
	}
	return managedCacheIdentity{
		deviceMajor: wire.DeviceMajor,
		deviceMinor: wire.DeviceMinor,
		inode:       wire.Inode,
		mountID:     wire.MountIdentity.ID,
		mountIDKind: kind,
	}, nil
}
