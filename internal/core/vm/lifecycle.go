package vm

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mvmctl/internal/lib/model"
	jailersvc "mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

// RuntimePath is a display/client connection path, never process or filesystem authority.
func RuntimePath(ownerUID int, vmID, leaf string) string {
	return filepath.Join("/run/mvmctl/runtime", strconv.Itoa(ownerUID), vmID, leaf)
}

// Spawn executes only the typed root lifecycle. The normal process never inherits
// root descriptors, installs mounts, or treats a PID projection as signaling authority.
func (s *FirecrackerSpawner) Spawn(ctx context.Context) (jailersvc.VMLaunchResult, error) {
	return s.spawn(ctx, nil)
}

// Relaunch boots retained VM backing and exact configured raw volume selections.
func (s *FirecrackerSpawner) Relaunch(
	ctx context.Context,
	volumes []*model.VolumeItem,
) (jailersvc.VMLaunchResult, error) {
	if !s.config.ColdBoot {
		return jailersvc.VMLaunchResult{}, errs.New(errs.CodeFirecrackerSpawnError, "cold launch configuration is required")
	}
	return s.spawn(ctx, volumes)
}

func (s *FirecrackerSpawner) spawn(
	ctx context.Context,
	configuredVolumes []*model.VolumeItem,
) (receipt jailersvc.VMLaunchResult, returnErr error) {
	request, err := s.lifecycleRequest(configuredVolumes)
	if err != nil {
		return jailersvc.VMLaunchResult{}, err
	}
	client := jailersvc.NewVMLifecycleClient()
	receipt, err = client.Launch(ctx, request)
	if err != nil {
		return receipt, err
	}
	pid := receipt.PID
	s.PID = &pid
	start := int64(receipt.StartTimeTicks)
	s.ProcessStartTime = &start
	defer func() {
		if returnErr != nil {
			_, abortErr := client.Abort(context.WithoutCancel(ctx), receipt)
			returnErr = errors.Join(returnErr, abortErr)
		}
	}()
	if _, err := jailersvc.NewVMAPIBrokerClient().WaitReady(ctx, receipt); err != nil {
		return receipt, jailersvc.WithLaunchFailureReceipt(
			errs.WrapMsg(errs.CodeFirecrackerSpawnError, "committed Firecracker API did not become ready", err), receipt,
		)
	}
	return receipt, nil
}

func (s *FirecrackerSpawner) lifecycleRequest(
	configuredVolumes []*model.VolumeItem,
) (jailersvc.VMLaunchRequest, error) {
	if s.config.SnapshotMode || s.config.SnapshotDir != "" {
		return jailersvc.VMLaunchRequest{}, errs.New(
			errs.CodeFirecrackerSpawnError,
			"snapshot launch requires admitted snapshot capture authority",
		)
	}
	config, err := s.Generate()
	if err != nil {
		return jailersvc.VMLaunchRequest{}, err
	}
	var rootfsBytes uint64
	if !s.config.ColdBoot {
		rootfs, err := os.Stat(s.config.RootfsPath)
		if err != nil {
			return jailersvc.VMLaunchRequest{}, err
		}
		if rootfs.Size() <= 0 {
			return jailersvc.VMLaunchRequest{}, fmt.Errorf("managed rootfs is empty")
		}
		rootfsBytes = uint64(rootfs.Size())
	}
	volumes, err := s.lifecycleVolumes(configuredVolumes)
	if err != nil {
		return jailersvc.VMLaunchRequest{}, err
	}
	request := jailersvc.VMLaunchRequest{
		InitialLabels: s.config.InitialLabels,
		VMID:          s.vmID(),
		CacheRoot:     s.config.CacheRoot,
		KernelID:      s.config.KernelID,
		RootfsBytes:   rootfsBytes,
		ColdBoot:      s.config.ColdBoot,
		Release: jailersvc.ReleaseSlot{
			Version:      s.config.BinaryVersion,
			Architecture: s.config.ReleaseArchitecture,
		},
		NetworkPlacement: s.config.NetworkPlacement,
		NetworkID:        s.config.NetworkID,
		GuestIPv4:        s.config.GuestIP,
		GuestMAC:         s.config.GuestMAC,
		BootArgs:         config.BootSource.BootArgs,
		VCPUs:            config.MachineConfig.VCPUCount,
		MemoryMiB:        config.MachineConfig.MemSizeMiB,
		SMT:              config.MachineConfig.SMT,
		TrackDirtyPages:  config.MachineConfig.TrackDirtyPages,
		RootfsCacheType:  config.Drives[0].CacheType,
		CloudInit:        s.config.CloudInitISOPath != nil && *s.config.CloudInitISOPath != "",
		Logging:          s.config.EnableLogging,
		Metrics:          s.config.EnableMetrics,
		Console:          s.config.EnableConsole,
		CPUConfig:        config.CPUConfig,
		CgroupLimits:     s.config.CgroupLimits,
		Volumes:          volumes,
		PCIEnabled:       s.config.PCIEnabled,
		NestedVirt:       s.config.NestedVirt,
	}
	// Preserve configured defaults locally; the wire carries only active logger intent.
	if config.Logger != nil {
		request.LogLevel = config.Logger.Level
	}
	if s.config.VsockGuestCID != nil {
		cid := uint32(*s.config.VsockGuestCID)
		request.VsockCID = &cid
	}
	return request, request.Validate()
}

func (s *FirecrackerSpawner) lifecycleVolumes(
	configuredVolumes []*model.VolumeItem,
) ([]jailersvc.VMLaunchVolume, error) {
	if s.config.ColdBoot && len(configuredVolumes) != len(s.config.ExtraDrives) {
		return nil, errs.New(errs.CodeFirecrackerSpawnError, "configured cold launch volumes differ from the drive selection")
	}
	volumes := make([]jailersvc.VMLaunchVolume, 0, len(s.config.ExtraDrives))
	for index, drive := range s.config.ExtraDrives {
		if len(drive.DriveID) != 64 || strings.ToLower(drive.DriveID) != drive.DriveID {
			return nil, errs.New(errs.CodeFirecrackerSpawnError, "volume launch requires a canonical volume ID")
		}
		if _, err := hex.DecodeString(drive.DriveID); err != nil {
			return nil, errs.WrapMsg(
				errs.CodeFirecrackerSpawnError,
				"volume launch requires a canonical volume ID",
				err,
			)
		}
		selection := jailersvc.VMLaunchVolume{
			ID: drive.DriveID, Format: model.VolumeFormatRaw,
			ReadOnly: drive.IsReadOnly, CacheType: drive.CacheType,
		}
		canonical := filepath.Join(s.config.CacheRoot, "volumes", drive.DriveID+".raw")
		if filepath.Clean(drive.PathOnHost) != canonical || drive.IsRootDevice ||
			drive.Partuuid != nil || drive.IOEngine != "Sync" || drive.RateLimiter != nil || drive.Socket != nil {
			return nil, errs.New(errs.CodeFirecrackerSpawnError, "volume launch requires a canonical raw data drive")
		}
		if s.config.ColdBoot {
			volume := configuredVolumes[index]
			if volume == nil || volume.ID != selection.ID || volume.Format != selection.Format || volume.SizeBytes <= 0 {
				return nil, errs.New(errs.CodeFirecrackerSpawnError, "configured cold launch volume selection is invalid")
			}
			selection.ExpectedBytes = uint64(volume.SizeBytes)
		} else {
			info, err := os.Lstat(canonical)
			if err != nil {
				return nil, errs.WrapMsg(errs.CodeFirecrackerSpawnError, "inspect canonical raw launch volume", err)
			}
			if !info.Mode().IsRegular() || info.Size() <= 0 {
				return nil, errs.New(errs.CodeFirecrackerSpawnError, "volume launch requires a nonempty regular raw file")
			}
			selection.ExpectedBytes = uint64(info.Size())
		}
		if err := selection.Validate(); err != nil {
			return nil, err
		}
		volumes = append(volumes, selection)
	}
	return volumes, nil
}
