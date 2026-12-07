// Package api provides the public orchestration layer for all operations.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mvmctl/internal/core/cloudinit"
	"mvmctl/internal/core/image"
	"mvmctl/internal/core/key"
	"mvmctl/internal/core/network"
	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/core/vsock"
	"mvmctl/internal/infra"
	"mvmctl/internal/infra/event"
	"mvmctl/internal/infra/timinglog"
	"mvmctl/internal/lib/authorityfs"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/disk"
	"mvmctl/internal/lib/guestcontrolauth"
	"mvmctl/internal/lib/model"
	libnet "mvmctl/internal/lib/network"
	"mvmctl/internal/lib/provisioner"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/lib/validators"
	"mvmctl/internal/service/jailer"
	networkservice "mvmctl/internal/service/network"
	nocloudnetsvc "mvmctl/internal/service/nocloudnet"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

// VMAPI defines the public interface for VM operations.
type VMAPI interface {
	VMCreate(
		ctx context.Context,
		input inputs.VMCreateInput,
		onProgress event.OnProgressCallback,
	) ([]*model.VMItem, error)
	VMRemove(ctx context.Context, input inputs.VMInput) *errs.BatchResult
	VMPrune(ctx context.Context, dryRun bool, includeAll bool) ([]string, error)
	VMList(ctx context.Context, statuses ...string) ([]*model.VMItem, error)
	VMGet(ctx context.Context, input inputs.VMInput) (*model.VMItem, error)
	VMInspect(ctx context.Context, input inputs.VMInput) (*results.VMInspect, error)
	VMStart(ctx context.Context, input inputs.VMInput) *errs.BatchResult
	VMStop(ctx context.Context, input inputs.VMInput) *errs.BatchResult
	VMReboot(ctx context.Context, input inputs.VMInput) *errs.BatchResult
	VMPause(ctx context.Context, input inputs.VMInput) *errs.BatchResult
	VMResume(ctx context.Context, input inputs.VMInput) *errs.BatchResult
}

// --- Create ---
// Create creates one or more VMs.
func (op *Operation) VMCreate(
	ctx context.Context,
	input inputs.VMCreateInput,
	onProgress event.OnProgressCallback,
) ([]*model.VMItem, error) {
	count := 1
	if input.Count != nil && *input.Count > 1 {
		count = *input.Count
	}
	names := vm.GenerateBatchNames(input.Name, count)
	// Pre-allocate: check name collisions (single query)
	existing, err := op.Repos.VM.NamesExist(ctx, names)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeDatabaseError, fmt.Sprintf("Failed to check name collisions: %v", err), err)
	}
	if len(existing) > 0 {
		return nil, errs.New(
			errs.CodeVMNameCollision,
			fmt.Sprintf("VM name(s) already exist: %s", strings.Join(existing, ", ")),
		)
	}
	if err := op.refreshKnownReleases(ctx, system.RuntimeArch()); err != nil {
		return nil, err
	}
	// Resolve shared state ONCE before the loop.
	vmID := crypto.VMID(input.Name, time.Now().Format(time.RFC3339))
	vmDir := infra.GetVMDirByID(vmID)
	request := inputs.NewVMCreateRequest(
		vmID, vmDir, input, model.ProvisionerType(op.ProvisionerType),
		op.Services.Config,
		op.Repos.VM,
		op.Repos.Network,
		op.Repos.Image,
		op.Repos.Kernel,
		op.Repos.Binary,
		op.Repos.Key,
		op.Repos.Volume,
		op.Repos.Lease,
	)
	sharedResolved, err := request.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	pair, err := op.Services.Binary.ResolvePair(ctx, sharedResolved.Binary)
	if err != nil {
		return nil, err
	}
	sharedResolved.Binary = pair.Firecracker
	sharedResolved.Jailer = pair.Jailer
	if sharedResolved.NetworkPlacement == model.VMNetworkPlacementManaged {
		if err := op.Services.Network.EnsureManagedNetwork(ctx, sharedResolved.Network); err != nil {
			return nil, fmt.Errorf("ensure managed network before VM creation: %w", err)
		}
	}
	// Retain the exact NET listener until every VM launch and any atomic rollback has settled.
	var listener *nocloudnetsvc.SpawnResult
	if sharedResolved.CloudInitMode == model.CloudInitModeNET {
		// Create shared batch directory.
		batchID := crypto.BatchID(input.Name, time.Now().Format(time.RFC3339))
		nocloudDir := infra.GetNoCloudNetBatchDir(batchID)
		if err := os.MkdirAll(nocloudDir, 0755); err != nil {
			return nil, fmt.Errorf("create nocloud batch directory: %w", err)
		}
		// Spawn ONE nocloud server for the entire batch.
		nocloudLog := infra.GetNoCloudNetLogPath(batchID)
		listener, err = nocloudnetsvc.Spawn(ctx, nocloudnetsvc.Config{
			BaseDir:   nocloudDir,
			NetworkID: sharedResolved.Network.ID,
			LogFile:   nocloudLog,
			KillAfter: sharedResolved.NoCloudKillAfter,
		})
		if err != nil {
			return nil, fmt.Errorf("spawn nocloud server: %w", err)
		}
		sharedResolved.NoCloudURL = listener.URL
		sharedResolved.NoCloudPort = listener.Port
		sharedResolved.NoCloudPID = listener.PID
		sharedResolved.NoCloudSharedDir = nocloudDir
	}
	// Parallel VM creation: one goroutine per VM.
	batchCtx, batchCancel := context.WithCancel(ctx)
	defer batchCancel()
	resultCh := make(chan vmCreateResult, len(names))
	for idx, name := range names {
		go func(idx int, name string) {
			createdAt := time.Now()
			vmID := crypto.VMID(name, createdAt.Format(time.RFC3339))
			vmDir := infra.GetVMDirByID(vmID)
			resolved := request.CloneVMInput(sharedResolved, name, vmID, vmDir)
			// Progress wrapper (idx, name captured by value via closure param).
			progress := onProgress
			if count > 1 {
				progress = func(e event.Progress) {
					if onProgress != nil {
						onProgress(event.Progress{
							Phase:   e.Phase,
							Status:  e.Status,
							Message: fmt.Sprintf("[%d/%d] %s: %s", idx+1, count, name, e.Message),
						})
					}
				}
			}
			result := op.vmBuilderCreate(batchCtx, resolved, progress)
			result.idx = idx
			result.vmID = vmID
			if result.err == nil {
				op.AuditLog.LogOperation("vm.create", nil, fmt.Sprintf("name=%s", name))
			}
			resultCh <- result
		}(idx, name)
	}
	// Collect results. On first error in atomic mode, cancel remaining goroutines.
	outcome := collectVMCreateResults(names, resultCh, input.Atomic, batchCancel)
	createdVMs := outcome.createdVMs
	if len(outcome.failures) == 0 {
		return createdVMs, nil
	}
	code := errs.CodeVMCreateFailure
	// Atomic rollback: remove all successfully created VMs.
	if input.Atomic && len(createdVMs) > 0 {
		for _, created := range createdVMs {
			// Give each exact launch an independent cleanup budget.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), vmCreateCleanupTimeout)
			rollback := op.vmRemoveResolved(cleanupCtx, []*model.VMItem{created}, true, outcome.receipts, false)
			cancel()
			outcome.recordRollback(created, rollback.Items[0])
		}
		code = errs.CodeVMAtomicFailed
		createdVMs = nil
	}
	if listener != nil {
		outcome.finishNoCloudFailure(ctx, listener.Shutdown)
	}
	return createdVMs, outcome.failure(code)
}
func (op *Operation) vmBuilderCreate(
	ctx context.Context,
	resolved *inputs.ResolvedVMCreateInput,
	onProgress event.OnProgressCallback,
) vmCreateResult {
	if resolved == nil {
		return vmCreateResult{err: fmt.Errorf("failed to resolve necessary dependencies")}
	}
	if resolved.VMDir == "" {
		return vmCreateResult{err: fmt.Errorf("vm directory not set")}
	}
	// Create data holder for creation state
	builder := &VMCreateBuilder{
		cacheRoot:        op.CacheDir,
		name:             resolved.Name,
		vmID:             resolved.VMID,
		vmDir:            resolved.VMDir,
		onProgress:       onProgress,
		resolved:         resolved,
		resourcesCreated: make(map[string]bool),
	}
	// Cleanup begins only after execution returns so it cannot race a launch.
	var vmInstance *model.VMItem
	execErr := op.vmBuilderExecute(ctx, builder, resolved)
	if execErr == nil {
		emitProgress(builder.onProgress, "firecracker", "running", "Starting Firecracker microVM...")
		launch := func(ctx context.Context, configured []*model.VolumeItem) (*model.VMItem, error) {
			if err := builder.launch(ctx, configured); err != nil {
				return nil, err
			}
			vmInstance = builder.toVMModel()
			if vmInstance == nil {
				return nil, fmt.Errorf("failed to create VM instance model")
			}
			return vmInstance, nil
		}
		if len(resolved.Volumes) == 0 {
			vmInstance, execErr = launch(ctx, nil)
			if execErr == nil {
				execErr = op.Repos.VM.CreateLaunched(ctx, vmInstance, verifyVMLaunchProjection(builder.launchReceipt))
			}
		} else {
			ids := make([]string, 0, len(resolved.Volumes))
			for _, vol := range resolved.Volumes {
				ids = append(ids, vol.ID)
			}
			execErr = op.Repos.VM.CreateLaunchedWithVolumes(
				ctx,
				builder.vmID,
				ids,
				launch,
				func(ctx context.Context) error {
					return verifyVMLaunchProjection(builder.launchReceipt)(ctx)
				},
			)
		}
		if execErr == nil {
			builder.markCreated("vm_record")
			if builder.vsockCID > 0 && builder.vsockToken != "" {
				if err := op.Services.Vsock.PersistConfig(ctx, builder.vsockCID, builder.vmID, builder.name,
					builder.vsockUDSPath, builder.vsockPort, builder.vsockToken); err != nil {
					execErr = fmt.Errorf("persist vsock config: %w", err)
				}
			}
		}
	}
	if execErr != nil {
		mayUseNoCloud := builder.wasCreated("launch_attempted")
		cleanup := vmCreateCleaned
		if !resolved.SkipCleanup {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), vmCreateCleanupTimeout)
			consumerFree, cleanupErr := op.vmBuilderCleanup(cleanupCtx, builder)
			cancel()
			mayUseNoCloud = !consumerFree
			if cleanupErr != nil {
				cleanup = vmCreateFailedCleanupStatus(consumerFree)
			}
			execErr = errors.Join(execErr, cleanupErr)
		} else if len(builder.resourcesCreated) > 0 {
			cleanup = vmCreateCleanupSkipped
		}
		if builder.launchReceipt.LaunchGeneration != 0 {
			execErr = jailer.WithLaunchFailureReceipt(execErr, builder.launchReceipt)
		}
		return vmCreateResult{cleanup: cleanup, mayUseNoCloud: mayUseNoCloud, err: execErr}
	}
	emitProgress(builder.onProgress, "complete", "complete", "VM created successfully")
	return vmCreateResult{vm: vmInstance, receipt: builder.launchReceipt}
}

// vmBuilderExecute performs the actual VM creation steps.
// Moved from VMCreateBuilder.execute() to Operation to use services/repos directly.
func (op *Operation) vmBuilderExecute(
	ctx context.Context,
	builder *VMCreateBuilder,
	resolved *inputs.ResolvedVMCreateInput,
) error {
	if resolved == nil {
		return fmt.Errorf("failed to resolve necessary dependencies")
	}
	tl := timinglog.Start("vm_create", "vm_name", builder.name, "vm_id", builder.vmID)
	defer tl.Complete()

	pubkeys, err := key.ReadSelectedPublicKeys(ctx, resolved.SSHKeys)
	if err != nil {
		return fmt.Errorf("read selected SSH keys: %w", err)
	}

	if err := builder.selectNetworkIdentity(uint32(os.Geteuid())); err != nil {
		return err
	}
	// The receiver admits only private caller-owned managed directories.
	if err := os.MkdirAll(filepath.Dir(builder.vmDir), 0700); err != nil {
		return fmt.Errorf("create managed VM parent directory: %w", err)
	}
	// Create VM directory
	if err := os.MkdirAll(builder.vmDir, 0700); err != nil {
		return fmt.Errorf("create vm directory: %w", err)
	}
	builder.markCreated("vm_dir")
	if resolved.NetworkPlacement == model.VMNetworkPlacementManaged {
		emitProgress(builder.onProgress, "network", "running", "Configuring network...")
		var networkErr error
		tl.StageFunc("network", func() {
			floatingIPs, err := op.Services.Network.ListFloatingIPs(ctx, resolved.Network.ID)
			if err != nil {
				networkErr = fmt.Errorf("read floating-IP reservations: %w", err)
				return
			}
			var excluded []string
			for _, item := range floatingIPs {
				if resolved.RequestedGuestIP != nil && item.IPv4 == *resolved.RequestedGuestIP {
					networkErr = errs.New(
						errs.CodeNetworkError,
						"guest IP is reserved by a floating IP",
						errs.WithClass(errs.ClassConflict),
					)
					return
				}
				excluded = append(excluded, item.IPv4)
			}
			leaseCtrl, err := network.NewLeaseController(ctx, resolved.Network, op.Repos.Lease, nil)
			if err != nil {
				networkErr = fmt.Errorf("create lease controller: %w", err)
				return
			}
			if resolved.RequestedGuestIP != nil {
				ip, leaseErr := leaseCtrl.LeaseSpecific(ctx, *resolved.RequestedGuestIP, builder.vmID)
				if leaseErr != nil {
					networkErr = fmt.Errorf("lease specific ip: %w", leaseErr)
					return
				}
				builder.guestIP = ip
			} else {
				ip, leaseErr := leaseCtrl.LeaseExcluding(ctx, builder.vmID, excluded)
				if leaseErr != nil {
					networkErr = fmt.Errorf("lease ip: %w", leaseErr)
					return
				}
				builder.guestIP = ip
			}
		})
		if networkErr != nil {
			return networkErr
		}
		builder.markCreated("network_lease")
	}
	// Progress: rootfs
	emitProgress(builder.onProgress, "rootfs", "running", "Copying root filesystem...")
	// Clone rootfs (timed)
	var cloneErr error
	tl.StageFunc("clone_rootfs", func() {
		if err := builder.cloneImage(ctx, op.Services.Image, resolved); err != nil {
			cloneErr = err
		}
	})
	if cloneErr != nil {
		return cloneErr
	}
	builder.markCreated("rootfs")
	emitProgress(builder.onProgress, "rootfs", "running", "Preparing VM filesystem...")
	// Guest filesystem preparation includes off-mode configuration and optional cloud-init seed generation.
	var (
		provisionErr    error
		cloudInitMarker string
		ciResultOut     *cloudInitResult
		networkID       string
		networkName     string
		networkGateway  string
	)
	if resolved.Network != nil {
		networkID = resolved.Network.ID
		networkName = resolved.Network.Name
		networkGateway = resolved.Network.IPv4Gateway
	}
	tl.StageFunc("provision_rootfs", func() {
		provisionTiming := timinglog.Start("vm_provision", "vm_id", builder.vmID,
			"cloud_init_mode", resolved.CloudInitMode)
		defer provisionTiming.Complete()
		backend, backendErr := provisioner.NewBackend(ctx, provisioner.BackendOpts{
			RootfsPath:      builder.rootfsPath,
			FsType:          resolved.Image.FSType,
			CacheDir:        op.CacheDir,
			ProvisionerType: provisioner.ProvisionerType(resolved.Provisioner),
			RootUID:         resolved.RootUID,
			RootGID:         resolved.RootGID,
			UserUID:         resolved.UserUID,
			UserGID:         resolved.UserGID,
		})
		if backendErr != nil {
			provisionErr = fmt.Errorf("failed to create VM provisioner: %w", backendErr)
			return
		}
		// Resize rootfs
		if resizeErr := backend.Resize(ctx, resolved.DiskSizeBytes); resizeErr != nil {
			provisionErr = fmt.Errorf("resize rootfs: %w", resizeErr)
			return
		}
		// Resolve user password from config defaults
		userPassword, _ := op.Services.Config.GetString(ctx, "defaults.vm", "user_password")
		// Common operations for OFF and INJECT modes
		if resolved.CloudInitMode == model.CloudInitModeOFF || resolved.CloudInitMode == model.CloudInitModeINJECT {
			if err := backend.SetHostname(ctx, resolved.Name); err != nil {
				provisionErr = fmt.Errorf("set hostname: %w", err)
				return
			}
			if err := backend.InjectDNS(ctx, resolved.DNSServer); err != nil {
				provisionErr = fmt.Errorf("inject DNS: %w", err)
				return
			}
			if err := backend.SetupSSH(ctx, resolved.User, pubkeys); err != nil {
				provisionErr = fmt.Errorf("setup SSH: %w", err)
				return
			}
			if err := backend.SetupSudo(ctx, resolved.User); err != nil {
				provisionErr = fmt.Errorf("setup sudo: %w", err)
				return
			}
		}
		if resolved.CloudInitMode == model.CloudInitModeOFF {
			if err := backend.DisableCloudInit(ctx); err != nil {
				provisionErr = fmt.Errorf("disable cloud-init: %w", err)
				return
			}
			cloudInitMarker = "cloud-init-off"
		} else if resolved.CloudInitMode == model.CloudInitModeINJECT {
			emitProgress(builder.onProgress, "cloud-init", "running", "Preparing cloud-init configuration...")
			ciConfig := &cloudinit.Config{
				Mode:                  resolved.CloudInitMode,
				VMName:                resolved.Name,
				VMID:                  builder.vmID,
				VMDir:                 builder.vmDir,
				CloudInitDir:          filepath.Join(builder.vmDir, "cloud-init"),
				GuestIP:               builder.guestIP,
				TapName:               builder.tapName,
				User:                  resolved.User,
				NetworkID:             networkID,
				NetworkName:           networkName,
				IPv4Gateway:           networkGateway,
				NetworkPrefixLen:      resolved.NetworkPrefixLen,
				SkipNetworkConfig:     resolved.SkipCINetworkConfig,
				SSHPubkeys:            pubkeys,
				UserPassword:          userPassword,
				CustomCloudInitConfig: resolved.CustomCloudInitConfig,
				NocloudNetPort:        resolved.NocloudNetPort,
				CloudInitISOPath:      resolved.CloudInitISOPath,
				KeepCloudInitISO:      resolved.KeepCloudInitISO,
			}
			ciProvisioner := cloudinit.NewProvisioner(ciConfig)
			ciResult, ciErr := ciProvisioner.Provision(ctx)
			if ciErr != nil {
				provisionErr = fmt.Errorf("cloud-init inject provisioning failed: %w", ciErr)
				return
			}
			ciResultOut = &cloudInitResult{
				mode: ciResult.Mode,
			}
			if err := backend.InjectCloudInit(ctx, ciConfig.CloudInitDir); err != nil {
				provisionErr = fmt.Errorf("inject cloud-init: %w", err)
				return
			}
			cloudInitMarker = "cloud-init-inject"
		} else if resolved.CloudInitMode == model.CloudInitModeISO || resolved.CloudInitMode == model.CloudInitModeNET {
			emitProgress(builder.onProgress, "cloud-init", "running", "Preparing cloud-init configuration...")
			// Determine the cloud-init directory. For NET mode with a shared batch
			// nocloud server, use a per-VM subdirectory under the shared batch dir.
			cloudInitDir := filepath.Join(builder.vmDir, "cloud-init")
			nocloudURL := resolved.NoCloudURL
			if resolved.CloudInitMode == model.CloudInitModeNET && resolved.NoCloudSharedDir != "" {
				cloudInitDir = filepath.Join(resolved.NoCloudSharedDir, builder.guestIP)
				nocloudURL = resolved.NoCloudURL + builder.guestIP + "/"
			}
			ciConfig := &cloudinit.Config{
				Mode:                  resolved.CloudInitMode,
				VMName:                resolved.Name,
				VMID:                  builder.vmID,
				VMDir:                 builder.vmDir,
				CloudInitDir:          cloudInitDir,
				GuestIP:               builder.guestIP,
				TapName:               builder.tapName,
				User:                  resolved.User,
				NetworkID:             networkID,
				NetworkName:           networkName,
				IPv4Gateway:           networkGateway,
				NetworkPrefixLen:      resolved.NetworkPrefixLen,
				SkipNetworkConfig:     resolved.SkipCINetworkConfig,
				SSHPubkeys:            pubkeys,
				UserPassword:          userPassword,
				CustomCloudInitConfig: resolved.CustomCloudInitConfig,
				NocloudNetPort:        resolved.NocloudNetPort,
				CloudInitISOPath:      resolved.CloudInitISOPath,
				KeepCloudInitISO:      resolved.KeepCloudInitISO,
				// Pre-allocated server (shared port, per-VM URL)
				NoCloudURL:  nocloudURL,
				NoCloudPort: resolved.NoCloudPort,
				NoCloudPID:  resolved.NoCloudPID,
				KillAfter:   resolved.NoCloudKillAfter,
			}
			ciProvisioner := cloudinit.NewProvisioner(ciConfig)
			ciResult, ciErr := ciProvisioner.Provision(ctx)
			if ciErr != nil {
				provisionErr = fmt.Errorf("cloud-init provisioning failed: %w", ciErr)
				return
			}
			ciResultOut = &cloudInitResult{
				mode:       ciResult.Mode,
				isoPath:    ciResult.ISOPath,
				nocloudURL: ciResult.NocloudURL,
			}
			if ciResult.Mode == model.CloudInitModeNET {
				ciResultOut.nocloudPort = &ciResult.NocloudPort
				ciResultOut.nocloudPID = ciResult.NocloudPID
			}
			if resolved.CloudInitMode == model.CloudInitModeISO {
				cloudInitMarker = "cloud-init-iso"
			} else {
				cloudInitMarker = "cloud-init-net"
			}
		}
		// Deblob (OS cache cleanup) unless explicitly skipped
		if !resolved.SkipDeblob {
			if err := backend.Deblob(ctx, &resolved.Image.Distro); err != nil {
				provisionErr = fmt.Errorf("deblob rootfs: %w", err)
				return
			}
		}
		// Fix fstab for Firecracker (superfloppy /dev/vda layout)
		if err := backend.FixFstab(ctx); err != nil {
			provisionErr = fmt.Errorf("fix fstab: %w", err)
			return
		}
		// --- Vsock agent injection ---
		// Queue guest agent binary, token, and init system integration into the rootfs.
		if resolved.VsockPort > 0 {
			builder.vsockPort = resolved.VsockPort
			builder.vsockToken = crypto.UUIDV4()
			builder.vsockUDSPath = vm.RuntimePath(os.Geteuid(), builder.vmID, infra.VMVsockSocketFilename)
			if agentBin := vsock.AgentBinary(); len(agentBin) > 0 {
				if err := backend.InjectAgent(ctx, agentBin, builder.vsockPort, builder.vsockToken); err != nil {
					provisionErr = fmt.Errorf("inject agent: %w", err)
					return
				}
				request := jailer.GuestControlPrepareRequest{VMID: builder.vmID, CacheRoot: op.CacheDir}
				prepared, err := jailer.NewGuestControlCredentialClient().Prepare(ctx, request)
				if err != nil {
					provisionErr = fmt.Errorf("prepare Guest Control credentials: %w", err)
					return
				}
				if prepared.NeedsProvision {
					agentMaterial, err := guestcontrolauth.DecodeAgentMaterial(prepared.AgentMaterial)
					if err != nil {
						provisionErr = errs.New(
							errs.CodeValidationFailed,
							"invalid Guest Control agent provisioning material",
						)
						return
					}
					if err := backend.InjectGuestControl(ctx, agentMaterial); err != nil {
						provisionErr = fmt.Errorf("queue Guest Control agent material: %w", err)
						return
					}
				}
			} else {
				slog.Warn("agent binary not available, skipping agent injection",
					"vm", resolved.Name)
			}
		}
		// Execute all queued provisioning operations
		emitProgress(builder.onProgress, "rootfs", "running", "Configuring VM filesystem...")
		provisionTiming.Stage("prepare_plan")
		var runErr error
		provisionTiming.StageFunc("apply_plan", func() { runErr = backend.Run(ctx) })
		if runErr != nil {
			provisionErr = fmt.Errorf("provision VM rootfs: %w", runErr)
			return
		}
	})
	if provisionErr != nil {
		return provisionErr
	}
	if cloudInitMarker != "" {
		builder.markCreated(cloudInitMarker)
	}
	if ciResultOut != nil {
		builder.cloudInitResult = ciResultOut
	}
	// --- Vsock CID allocation ---
	// Allocate a random guest CID if vsock is enabled. The CID is used in the
	// Firecracker JSON config (vsock section) and persisted to the DB after spawn.
	if builder.vsockPort > 0 {
		cid, err := op.Services.Vsock.AllocateCID()
		if err != nil {
			return err
		}
		builder.vsockCID = cid
	}
	return nil
}

func (builder *VMCreateBuilder) selectNetworkIdentity(ownerUID uint32) error {
	resolved := builder.resolved
	if resolved.NetworkPlacement != model.VMNetworkPlacementManaged {
		return nil
	}
	tapName, err := networkservice.VMTAPName(ownerUID, resolved.Network.ID, builder.vmID)
	if err != nil {
		return err
	}
	builder.tapName = tapName
	if resolved.RequestedGuestMAC != nil {
		builder.guestMAC = *resolved.RequestedGuestMAC
	} else {
		builder.guestMAC = libnet.VMGenerateMAC(ownerUID, builder.vmID, resolved.GuestMACPrefix)
	}
	return nil
}

func (builder *VMCreateBuilder) launch(ctx context.Context, configured []*model.VolumeItem) error {
	config := builder.buildFirecrackerConfig()
	if config == nil {
		return fmt.Errorf("firecracker config is nil")
	}
	config.ExtraDrives = volume.VolumesToDrives(configured)
	spawner := vm.NewFirecrackerSpawner(config)
	if err := spawner.WriteToFile(); err != nil {
		return fmt.Errorf("write firecracker config: %w", err)
	}
	receipt, err := spawner.Spawn(ctx, configured)
	builder.launchReceipt = receipt
	if spawner.LaunchMayHaveDispatched() {
		builder.markCreated("launch_attempted")
	}
	if err != nil {
		return fmt.Errorf("failed to spawn Firecracker: %w", err)
	}
	builder.spawner = spawner
	return nil
}

// vmBuilderCleanup reports when the VM can no longer consume NoCloud, independently of local cleanup.
// It preserves VM artifacts whenever root cannot prove cleanup complete.
func (op *Operation) vmBuilderCleanup(ctx context.Context, builder *VMCreateBuilder) (consumerFree bool, err error) {
	if builder.wasCreated("launch_attempted") {
		if builder.launchReceipt.LaunchGeneration == 0 {
			return false, errs.New(
				errs.CodeVMStateInvalid,
				"VM launch was not confirmed. Inspect this VM before cleanup",
				errs.WithEntity(builder.vmID),
			)
		}
		if _, err := jailer.NewVMLifecycleClient().Remove(ctx, jailer.VMRemoveRequest{
			VMID: builder.vmID, Force: true, Launch: &builder.launchReceipt,
		}); err != nil {
			return false, fmt.Errorf("remove partial VM authority: %w", err)
		}
	}
	if err := op.Repos.Lease.ReleaseByVM(ctx, builder.vmID); err != nil {
		return true, fmt.Errorf("release partial VM lease: %w", err)
	}
	if builder.wasCreated("vm_dir") {
		if err := authorityfs.RemoveVMCacheDirectory(ctx, op.CacheDir, builder.vmID); err != nil {
			return true, fmt.Errorf("remove partial VM directory: %w", err)
		}
	}
	if builder.wasCreated("vm_record") {
		if err := op.Repos.VM.Delete(ctx, builder.vmID); err != nil {
			return true, fmt.Errorf("delete partial VM record: %w", err)
		}
	}
	return true, nil
}

// --- Remove ---
// Remove removes one or more VMs.
func (op *Operation) VMRemove(ctx context.Context, input inputs.VMInput) *errs.BatchResult {
	if result := op.vmRemoveUnrecorded(ctx, input); result != nil {
		return result
	}
	vms, err := input.Resolve(ctx, op.Repos.VM)
	if err != nil {
		return &errs.BatchResult{
			Items: []errs.OperationResult{
				{Status: "error", Code: string(errs.CodeVMNotFound),
					Message: fmt.Sprintf("No VMs found matching the given identifiers: %v", err), Exception: err},
			},
		}
	}
	if op.Enr != nil && len(vms) > 0 {
		_ = op.Enr.EnrichVM(ctx, vms, "kernel", "image", "binary", "network", "network.leases", "volumes")
		// Enrichment is best-effort: enriched data improves inspect output but is not
		// required for the operation to succeed. A failed enrichment should not fail
		// the operation itself.
	}
	if len(vms) == 0 {
		return &errs.BatchResult{
			Items: []errs.OperationResult{
				{Status: "error", Code: string(errs.CodeVMNotFound),
					Message: "No VMs found matching the given identifiers"},
			},
		}
	}
	return op.vmRemoveResolved(ctx, vms, input.Force, nil, false)
}

func (op *Operation) vmRemoveResolved(
	ctx context.Context, vms []*model.VMItem, force bool, receipts map[string]jailer.VMLaunchResult, inactiveOnly bool,
) *errs.BatchResult {
	results := make([]errs.OperationResult, 0, len(vms))
	repo := op.Repos.VM
	for _, vmLocal := range vms {
		// Root removes the exact process set and persistent endpoint authority before
		// any caller-owned record or artifact can disappear.
		request := jailer.VMRemoveRequest{VMID: vmLocal.ID, Force: force, InactiveOnly: inactiveOnly}
		if receipts != nil {
			receipt := receipts[vmLocal.ID]
			request.Launch = &receipt
		}
		if _, err := jailer.NewVMLifecycleClient().Remove(ctx, request); err != nil {
			domain := errs.AsDomainError(err)
			if inactiveOnly && domain != nil && domain.Code == errs.CodeVMPruneActive {
				results = append(results, errs.OperationResult{
					Status: string(
						errs.StatusSkipped,
					),
					Code:    string(domain.Code),
					Item:    vmLocal,
					Message: domain.Message,
				})
				continue
			}
			results = append(results, errs.OperationResult{
				Status: "error", Code: string(errs.CodeVMCgroupCleanupFailed),
				Item: vmLocal, Message: fmt.Sprintf("remove '%s': %v", vmLocal.Name, err), Exception: err,
			})
			continue
		}
		if err := repo.UpdateStatus(ctx, vmLocal.ID, model.VMStatusStopped); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", EffectAcknowledged: true, Code: string(errs.CodeDatabaseError), Item: vmLocal,
				Message: fmt.Sprintf("record stopped state for '%s': %v", vmLocal.Name, err), Exception: err,
			})
			continue
		}
		vmLocal.Status = model.VMStatusStopped
		if err := op.Repos.Lease.ReleaseByVM(ctx, vmLocal.ID); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", EffectAcknowledged: true, Code: string(errs.CodeDatabaseError), Item: vmLocal,
				Message: fmt.Sprintf("release lease for '%s': %v", vmLocal.Name, err), Exception: err,
			})
			continue
		}
		if err := op.Repos.TrafficPolicy.InvalidateByVM(ctx, vmLocal.ID); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", EffectAcknowledged: true, Code: string(errs.CodeDatabaseError), Item: vmLocal,
				Message: fmt.Sprintf("invalidate traffic policies for '%s': %v", vmLocal.Name, err), Exception: err,
			})
			continue
		}
		if err := authorityfs.RemoveVMCacheDirectory(ctx, op.CacheDir, vmLocal.ID); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", EffectAcknowledged: true, Code: "vm.remove_failed", Item: vmLocal,
				Message: fmt.Sprintf("remove files for '%s': %v", vmLocal.Name, err), Exception: err,
			})
			continue
		}
		// The database clears exact volume ownership in the same delete.
		if err := repo.Delete(ctx, vmLocal.ID); err != nil {
			slog.Warn("failed to delete VM from DB", "vm", vmLocal.Name, "error", err)
			results = append(results, errs.OperationResult{
				Status: "error", EffectAcknowledged: true, Code: string(errs.CodeDatabaseError), Item: vmLocal,
				Message: fmt.Sprintf("failed to delete VM '%s': %v", vmLocal.Name, err), Exception: err,
			})
			continue
		}
		op.AuditLog.LogOperation("vm.remove", map[string]any{"name": vmLocal.Name}, "")
		results = append(results, errs.OperationResult{
			Status: "success", Code: "vm.removed",
			Item: vmLocal, Message: fmt.Sprintf("VM '%s' removed", vmLocal.Name),
		})
	}
	return &errs.BatchResult{Items: results}
}

// --- Prune ---
// Prune prunes VMs.
func (op *Operation) VMPrune(ctx context.Context, dryRun bool, includeAll bool) ([]string, error) {
	removed, outcomes, err := op.pruneVMs(ctx, dryRun, includeAll)
	return removed, outcomes.wrap(err)
}

// --- List / ToJSON ---
// List returns all VMs, optionally filtered by status.
func (op *Operation) VMList(ctx context.Context, statuses ...string) ([]*model.VMItem, error) {
	vms, err := op.Repos.VM.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	if err := op.reconcileVMRuntimeStatus(ctx, vms); err != nil {
		return nil, err
	}
	if len(statuses) > 0 {
		filtered := make([]*model.VMItem, 0, len(vms))
		for _, item := range vms {
			for _, status := range statuses {
				if string(item.Status) == status {
					filtered = append(filtered, item)
					break
				}
			}
		}
		vms = filtered
	}
	if len(vms) > 0 {
		// Relations enrich display only; root observations own the runtime status.
		_ = op.Enr.EnrichVM(ctx, vms, "kernel", "image", "binary", "network", "network.leases", "volumes")
	}
	return vms, nil
}

// VMGet returns a single VM by identifier with enriched relations.
func (op *Operation) VMGet(ctx context.Context, input inputs.VMInput) (*model.VMItem, error) {
	vm, err := input.ResolveOne(ctx, op.Repos.VM)
	if err != nil {
		return nil, err
	}
	if err := op.reconcileVMRuntimeStatus(ctx, []*model.VMItem{vm}); err != nil {
		return nil, err
	}
	// Enrich VM with relations
	op.Enr.EnrichVM(ctx, []*model.VMItem{vm}, "kernel", "image", "binary", "network", "volumes")
	return vm, nil
}

// Inspect returns detailed VM info with enriched data.
func (op *Operation) VMInspect(ctx context.Context, input inputs.VMInput) (*results.VMInspect, error) {
	vmItem, err := op.VMGet(ctx, input)
	if err != nil {
		return nil, err
	}
	// Enrich all relations at once instead of manual repo calls.
	if err := op.Enr.EnrichVM(ctx, []*model.VMItem{vmItem},
		"kernel", "image", "binary", "network", "volumes", "vsock",
	); err != nil {
		return nil, err
	}
	consoleState, err := op.consoleAuthority().Observe(ctx, jailer.ConsoleObserveRequest{VMID: vmItem.ID})
	if err != nil {
		return nil, err
	}
	var consoleSocket *string
	if consoleState.SocketPath != "" {
		consoleSocket = &consoleState.SocketPath
	}
	vmDir := infra.GetVMDirByID(vmItem.ID)
	// Volumes (enriched vm.Volumes or fallback to manual lookup).
	volumes := make([]results.VMVolume, 0)
	srcVols := vmItem.Volumes
	if len(srcVols) == 0 && len(vmItem.VolumeIDs) > 0 {
		vols, err := op.Repos.Volume.FindByIDs(ctx, vmItem.VolumeIDs)
		if err == nil {
			srcVols = vols
		}
	}
	for _, v := range srcVols {
		volumes = append(volumes, results.VMVolume{
			ID: v.ID, Name: v.Name, Size: v.SizeBytes,
			Format: string(v.Format), Status: string(v.Status),
		})
	}
	configPath := &vmItem.ConfigPath
	if vmItem.ConfigPath == "" {
		configPath = nil
	}
	cgroupState := model.VMCgroupState{
		Path: vm.CgroupPath(vmItem.ID), Requested: vmItem.CgroupLimits, Status: model.VMCgroupEnforcementInactive,
	}
	if vmItem.PID > 0 && system.IsProcessAlive(vmItem.PID, vmItem.ProcessStartTime) {
		observed, inspectErr := jailer.NewVMCgroupObserveClient().Observe(
			ctx, jailer.VMCgroupObserveRequest{
				VMID: vmItem.ID, PID: vmItem.PID, Requested: vmItem.CgroupLimits,
			},
		)
		if inspectErr != nil {
			cgroupState.Status = model.VMCgroupEnforcementUnavailable
			cgroupState.Mismatches = []string{inspectErr.Error()}
		} else {
			cgroupState = observed.State
		}
	}
	return &results.VMInspect{
		VM: results.VMItemInfo{
			Name: vmItem.Name, ID: vmItem.ID, Status: string(vmItem.Status),
			PID: vmItem.PID, ExitCode: vmItem.ExitCode,
			SSHKeys: vmItem.SSHKeys, SSHUser: vmItem.SSHUser,
			CloudInitMode:  vmItem.CloudInitMode,
			NocloudNetPort: vmItem.NocloudNetPort, NocloudNetPID: vmItem.NocloudNetPID,
			PCIEnabled: vmItem.PCIEnabled, NestedVirt: vmItem.NestedVirt,
			EnableConsole: vmItem.EnableConsole,
			EnableLogging: vmItem.EnableLogging, EnableMetrics: vmItem.EnableMetrics,
			CreatedAt: vmItem.CreatedAt, UpdatedAt: vmItem.UpdatedAt,
		},
		Resources: results.VMResourcesInfo{
			VCPU: vmItem.VCPUCount, Mem: vmItem.MemSizeMiB, Disk: vmItem.DiskSizeMiB, Cgroup: cgroupState,
		},
		Networking: results.VMNetworkingInfo{
			IPv4: vmItem.IPv4, MAC: vmItem.MAC,
			Network: vmItem.Network, TapDevice: vmItem.TapDevice,
		},
		Assets: results.VMAssetsInfo{
			Image:  vmItem.Image,
			Kernel: vmItem.Kernel,
			Binary: vmItem.Binary,
		},
		Filesystem: results.VMFilesystemInfo{
			VMDir: vmDir, RootfsPath: vmItem.RootfsPath,
			ConfigPath:       configPath,
			LogPath:          vmItem.LogPath,
			SerialOutputPath: vmItem.SerialOutputPath,
		},
		Console: results.VMConsoleInfo{
			RelayRunning: consoleState.State == jailer.ConsoleRunning, RelayPID: consoleState.PID,
			RelaySocketPath: consoleSocket,
		},
		Volumes: volumes,
		Vsock:   vsockToInspectInfo(vmItem.Vsock),
	}, nil
}

// vsockToInspectInfo converts a model.VsockConfigItem to a results.VMVsockInfo,
// intentionally dropping the Token field to avoid leaking the auth secret.
func vsockToInspectInfo(v *model.VsockConfigItem) *results.VMVsockInfo {
	if v == nil {
		return nil
	}
	return &results.VMVsockInfo{
		ID:               v.ID,
		GuestCID:         v.GuestCID,
		UDSPath:          v.UDSPath,
		Port:             v.Port,
		AgentVersion:     v.AgentVersion,
		Upgrading:        v.Upgrading,
		UpgradeStartedAt: v.UpgradeStartedAt,
	}
}

// --- Start / Stop / Reboot / Pause / Resume ---

type vmRelaunchState struct {
	vm      *model.VMItem
	vsock   *model.VsockConfigItem
	volumes []*model.VolumeItem
}

func (op *Operation) resolveVMVolumes(ctx context.Context, vmItem *model.VMItem) ([]*model.VolumeItem, error) {
	if len(vmItem.VolumeIDs) == 0 {
		return nil, nil
	}
	input := inputs.VolumeInput{Identifiers: vmItem.VolumeIDs}
	volumes, err := input.ResolveRaw(ctx, op.Repos.Volume)
	if err != nil {
		return nil, err
	}
	// Persisted IDs are exact references, unlike user-facing names and ID prefixes.
	resolvedIDs := make(map[string]bool, len(volumes))
	for _, vol := range volumes {
		resolvedIDs[vol.ID] = true
	}
	for _, id := range vmItem.VolumeIDs {
		if !resolvedIDs[id] {
			return nil, errs.NotFound(errs.CodeVolumeNotFound,
				fmt.Sprintf("persisted volume ID %q was not resolved exactly", id))
		}
	}
	return volumes, nil
}

func (op *Operation) loadVMRelaunchState(ctx context.Context, vmItem *model.VMItem) (*vmRelaunchState, error) {
	volumes, err := op.resolveVMVolumes(ctx, vmItem)
	if err != nil {
		return nil, err
	}
	for _, vol := range volumes {
		if err := model.ValidateRawVolumeCapacity(uint64(vol.SizeBytes)); err != nil {
			return nil, errs.WrapMsg(errs.CodeValidationFailed,
				fmt.Sprintf("volume %q has an unaligned capacity; detach it or grow it before launch", vol.Name), err)
		}
	}
	row, err := op.Repos.Vsock.GetByVMID(ctx, vmItem.ID)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "failed to load VM vsock relaunch state", err)
	}
	state := &vmRelaunchState{vm: vmItem, volumes: volumes}
	if row == nil {
		return state, nil
	}
	if row.VmID != vmItem.ID {
		return nil, errs.New(errs.CodeDatabaseError, "persisted vsock configuration has a mismatched VM identity")
	}
	if !model.IsValidVsockGuestCID(row.GuestCID) {
		return nil, errs.New(errs.CodeDatabaseError, "persisted vsock configuration has an invalid guest CID")
	}
	if err := validators.VMExecVsockPort(row.Port); err != nil {
		return nil, errs.Wrap(errs.CodeValidationFailed, fmt.Errorf("persisted ordinary exec port: %w", err))
	}
	cloned := *row
	if row.UpgradeStartedAt != nil {
		started := *row.UpgradeStartedAt
		cloned.UpgradeStartedAt = &started
	}
	cloned.UDSPath = vm.RuntimePath(os.Geteuid(), vmItem.ID, infra.VMVsockSocketFilename)
	state.vsock = &cloned
	return state, nil
}

func (op *Operation) relaunchVM(
	ctx context.Context,
	state *vmRelaunchState,
	snapshotMode bool,
	snapshotDir string,
) error {
	state.vm.Vsock = state.vsock
	state.vm.Volumes = state.volumes
	return op.vmRespawnFirecracker(ctx, state, snapshotMode, snapshotDir)
}

func validateVMRelaunch(v *model.VMItem) error {
	switch v.NetworkPlacement {
	case model.VMNetworkPlacementManaged:
		if v.Network == nil {
			return fmt.Errorf("network info is required for managed VM respawn")
		}
	case model.VMNetworkPlacementNetworkless:
		if v.Network != nil || v.NetworkID != "" || v.IPv4 != "" || v.MAC != "" || v.TapDevice != "" ||
			v.CloudInitMode == string(model.CloudInitModeNET) || v.NocloudNetPort != nil || v.NocloudNetPID != nil {
			return errs.New(errs.CodeValidationFailed, "networkless VM respawn contains managed network state")
		}
	default:
		return errs.New(errs.CodeValidationFailed, "VM respawn network placement is invalid")
	}
	if v.CgroupLimits.PolicyVersion != model.VMCgroupPolicyVersion {
		return errs.New(errs.CodeVMCgroupVerificationFailed,
			"VM cgroup policy requires a clean pressure-only policy-v2 VM; existing limits are not migrated",
			errs.WithClass(errs.ClassConflict), errs.WithEntity(v.ID))
	}
	if err := v.CgroupLimits.Validate(); err != nil {
		return errs.Wrap(errs.CodeVMCgroupVerificationFailed, err)
	}
	return nil
}

// Start starts one or more VMs.
func (op *Operation) VMStart(ctx context.Context, input inputs.VMInput) *errs.BatchResult {
	repo := op.Repos.VM
	results := make([]errs.OperationResult, 0)
	vms, resolveErr := input.Resolve(ctx, repo)
	if resolveErr != nil {
		for _, ident := range input.Identifiers {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.start_failed",
				Message: fmt.Sprintf("VM not found: %s (%v)", ident, resolveErr),
			})
		}
		return &errs.BatchResult{Items: results}
	}
	if err := op.refreshVMRuntimeStatus(ctx, vms, false); err != nil {
		return &errs.BatchResult{Items: []errs.OperationResult{{
			Status: "error", Code: "vm.start_failed", Message: err.Error(), Exception: err,
		}}}
	}
	if op.Enr != nil && len(vms) > 0 {
		_ = op.Enr.EnrichVM(ctx, vms, "kernel", "image", "binary", "network", "network.leases")
		// Enrichment is best-effort: enriched data improves inspect output but is not
		// required for the operation to succeed. A failed enrichment should not fail
		// the operation itself.
	}
	for _, vmLocal := range vms {
		// If VM is stopped, respawn Firecracker process
		if vmLocal.Status == model.VMStatusStopped || vmLocal.Status == model.VMStatusCrashed {
			state, err := op.loadVMRelaunchState(ctx, vmLocal)
			if err == nil {
				err = op.relaunchVM(ctx, state, false, "")
			}
			if err != nil {
				results = append(results, errs.OperationResult{
					Status: "error", Code: "vm.start_failed",
					Message:   fmt.Sprintf("start '%s': %v", vmLocal.Name, err),
					Exception: err,
				})
				continue
			}
		} else {
			if _, err := op.resolveVMVolumes(ctx, vmLocal); err != nil {
				results = append(results, errs.OperationResult{
					Status: "error", Code: "vm.start_failed",
					Message:   fmt.Sprintf("start '%s': %v", vmLocal.Name, err),
					Exception: err,
				})
				continue
			}
			controller := vm.NewController(vmLocal, repo)
			if err := controller.Start(ctx); err != nil {
				results = append(results, errs.OperationResult{
					Status: "error", Code: "vm.start_failed",
					Message:   fmt.Sprintf("start '%s': %v", vmLocal.Name, err),
					Exception: err,
				})
				continue
			}
		}
		op.AuditLog.LogOperation("vm.start", nil, fmt.Sprintf("name=%s", vmLocal.Name))
		results = append(results, errs.OperationResult{
			Status: "success", Code: "vm.started",
			Item:    vmLocal,
			Message: fmt.Sprintf("VM '%s' started", vmLocal.Name),
		})
	}
	return &errs.BatchResult{Items: results}
}

// Stop stops one or more VMs.
func (op *Operation) VMStop(ctx context.Context, input inputs.VMInput) *errs.BatchResult {
	repo := op.Repos.VM
	results := make([]errs.OperationResult, 0)
	// Batch resolve all VMs first.
	vms, resolveErr := input.Resolve(ctx, op.Repos.VM)
	if resolveErr != nil {
		for _, ident := range input.Identifiers {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.stop_failed",
				Message: fmt.Sprintf("VM not found: %s (%v)", ident, resolveErr),
			})
		}
		return &errs.BatchResult{Items: results}
	}
	if op.Enr != nil && len(vms) > 0 {
		_ = op.Enr.EnrichVM(ctx, vms, "kernel", "image", "binary", "network", "network.leases", "volumes")
		// Enrichment is best-effort: enriched data improves inspect output but is not
		// required for the operation to succeed. A failed enrichment should not fail
		// the operation itself.
	}
	for _, vmLocal := range vms {
		controller := vm.NewController(vmLocal, repo)
		if err := controller.Stop(ctx, input.Force); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.stop_failed",
				Item: vmLocal, Message: fmt.Sprintf("stop '%s': %v", vmLocal.Name, err), Exception: err,
			})
			continue
		}
		op.AuditLog.LogOperation("vm.stop", nil, fmt.Sprintf("name=%s", vmLocal.Name))
		results = append(results, errs.OperationResult{
			Status: "success", Code: "vm.stopped",
			Item:    vmLocal,
			Message: fmt.Sprintf("VM '%s' stopped", vmLocal.Name),
		})
	}
	return &errs.BatchResult{Items: results}
}
func (op *Operation) vmRespawnFirecracker(
	ctx context.Context,
	state *vmRelaunchState,
	snapshotMode bool,
	snapshotDir string,
) error {
	if snapshotMode || snapshotDir != "" {
		return errs.New(errs.CodeSnapshotRestoreFailed,
			"snapshot restore requires root-owned capture and backing authority")
	}
	v := state.vm
	if err := validateVMRelaunch(v); err != nil {
		return err
	}
	vmDir := infra.GetVMDirByID(v.ID)
	if v.Binary == nil || v.Binary.Path == "" {
		return fmt.Errorf("binary info is required for VM respawn")
	}
	pair, err := op.Services.Binary.ResolvePair(ctx, v.Binary)
	if err != nil {
		return err
	}
	if v.JailerBinaryID != "" && pair.Jailer.ID != v.JailerBinaryID {
		return errs.New(errs.CodeBinaryPairInvalid,
			fmt.Sprintf("persisted Jailer does not match Firecracker version %s", v.Binary.Version))
	}
	if v.KernelID == "" || v.Kernel == nil || v.Kernel.Path == "" {
		return fmt.Errorf("kernel info is required for VM respawn")
	}
	if v.ImageID != "" && v.Image == nil {
		return fmt.Errorf("image info is required for VM respawn")
	}
	// Managed network projection uses the SQLite connection before launch takes its writer.
	if v.NetworkPlacement == model.VMNetworkPlacementManaged {
		if err := op.Services.Network.EnsureManagedNetwork(ctx, v.Network); err != nil {
			return fmt.Errorf("ensure managed network before VM respawn: %w", err)
		}
	}
	logLevel, _ := op.Services.Config.GetString(ctx, "defaults.firecracker", "log_level")
	fcConfig := buildRespawnFirecrackerConfig(state, pair, vmDir, snapshotMode, snapshotDir, logLevel)
	fcConfig.CacheRoot = op.CacheDir
	if v.NetworkPlacement == model.VMNetworkPlacementManaged {
		tapName, err := networkservice.VMTAPName(uint32(os.Geteuid()), string(v.NetworkID), v.ID)
		if err != nil {
			return err
		}
		fcConfig.TapName = tapName
	}
	var receipt jailer.VMLaunchResult
	var needsAbort bool
	err = op.Repos.Volume.RelaunchConfiguredVM(ctx, v.ID, func(
		ctx context.Context, status model.VMStatus, volumes []*model.VolumeItem,
	) (*model.VMItem, error) {
		v.Status = status
		if err := observeVMRuntimeStatusUnderWriter(ctx, []*model.VMItem{v}); err != nil {
			return nil, err
		}
		switch v.Status {
		case model.VMStatusRunning:
			// A later start already won; leave its authoritative projection alone.
			return nil, nil
		case model.VMStatusStopped, model.VMStatusCrashed:
		default:
			return nil, errs.New(errs.CodeVMStateInvalid, "VM runtime changed before cold launch",
				errs.WithClass(errs.ClassConflict), errs.WithEntity(v.ID))
		}
		if err := vm.CleanupJail(ctx, v.ID); err != nil {
			return nil, fmt.Errorf("clean VM before respawn: %w", err)
		}
		v.Volumes = volumes
		v.VolumeIDs = make([]string, 0, len(volumes))
		for _, volume := range volumes {
			v.VolumeIDs = append(v.VolumeIDs, volume.ID)
		}
		fcConfig.ExtraDrives = volume.VolumesToDrives(volumes)
		// Select drives only from the configuration read under this writer.
		spawner := vm.NewFirecrackerSpawner(fcConfig)
		if err := spawner.WriteToFile(); err != nil {
			return nil, fmt.Errorf("write firecracker config: %w", err)
		}
		receipt, err = spawner.Relaunch(ctx, volumes)
		if err != nil {
			slog.Warn("Failed to respawn Firecracker", "vm", v.Name, "error", err)
			return nil, err
		}
		v.PID = *spawner.PID
		v.ProcessStartTime = spawner.ProcessStartTime
		v.Status = model.VMStatusRunning
		v.TapDevice = fcConfig.TapName
		if v.EnableConsole {
			socketPath := vm.RuntimePath(os.Geteuid(), v.ID, infra.VMConsoleSocketFilename)
			v.RelaySocketPath = &socketPath
		}

		needsAbort = true
		return v, nil
	}, func(ctx context.Context) error {
		return verifyVMLaunchProjection(receipt)(ctx)
	})
	if err != nil && needsAbort {
		_, cleanupErr := jailer.NewVMLifecycleClient().Abort(context.WithoutCancel(ctx), receipt)
		return jailer.WithLaunchFailureReceipt(
			errs.WrapMsg(errs.CodeDatabaseError, "persist relaunched VM", errors.Join(err, cleanupErr)), receipt,
		)
	}
	return err
}

// buildRespawnFirecrackerConfig reconstructs launch paths from the managed VM
// directory. Persisted path columns are descriptive metadata, never authority.
func buildRespawnFirecrackerConfig(
	state *vmRelaunchState,
	pair *model.BinaryPair,
	vmDir string,
	snapshotMode bool,
	snapshotDir string,
	logLevel string,
) *model.FirecrackerConfig {
	v := state.vm
	config := &model.FirecrackerConfig{
		ColdBoot:            true,
		NetworkPlacement:    v.NetworkPlacement,
		CacheRoot:           filepath.Dir(filepath.Dir(vmDir)),
		KernelID:            v.KernelID,
		NetworkID:           string(v.NetworkID),
		ReleaseArchitecture: pair.Firecracker.Architecture,
		VMDir:               vmDir,
		RootfsPath:          filepath.Join(vmDir, infra.VMRootfsFilename),
		BinaryPath:          v.Binary.Path,
		JailerPath:          pair.Jailer.Path,
		BinaryVersion:       pair.Firecracker.Version,
		KernelPath:          v.Kernel.Path,
		VCPUCount:           v.VCPUCount,
		MemSizeMiB:          v.MemSizeMiB,
		CgroupLimits:        v.CgroupLimits,
		GuestIP:             v.IPv4,
		GuestMAC:            v.MAC,
		TapName:             v.TapDevice,
		PCIEnabled:          v.PCIEnabled,
		NestedVirt:          v.NestedVirt,
		EnableConsole:       v.EnableConsole,
		EnableLogging:       v.EnableLogging,
		EnableMetrics:       v.EnableMetrics,
		BootArgs:            v.BootArgs,
		LSMFlags:            v.LSMFlags,
		SnapshotMode:        snapshotMode,
		SnapshotDir:         snapshotDir,
		ConfigPath:          filepath.Join(vmDir, infra.VMFirecrackerConfigFilename),
		LogPath:             filepath.Join(vmDir, infra.VMFirecrackerLogFilename),
		SerialOutputPath:    filepath.Join(vmDir, infra.VMFirecrackerConsoleLogFilename),
		MetricsPath:         filepath.Join(vmDir, infra.VMFirecrackerMetricsFilename),
		LogLevel:            logLevel,
		PIDPath:             vm.RuntimePath(os.Geteuid(), v.ID, infra.VMFirecrackerPIDFilename),
	}
	if v.Network != nil {
		config.NetworkGateway = v.Network.IPv4Gateway
		if _, subnet, err := net.ParseCIDR(v.Network.Subnet); err == nil {
			config.NetworkNetmask = net.IP(subnet.Mask).String()
		}
	}
	if v.Image != nil {
		config.ImageFSUUID = v.Image.FSUUID
		config.ImageFSType = v.Image.FSType
	}
	cloudInitMode := model.CloudInitMode(v.CloudInitMode)
	config.CloudInitMode = &cloudInitMode
	if cloudInitMode == model.CloudInitModeISO {
		isoPath := filepath.Join(vmDir, infra.VMCloudInitISOFilename)
		config.CloudInitISOPath = &isoPath
	}
	config.CPUConfig = v.CPUConfig
	if state.vsock != nil {
		cid := state.vsock.GuestCID
		config.VsockGuestCID = &cid
	}
	if len(state.volumes) > 0 {
		config.ExtraDrives = volume.VolumesToDrives(state.volumes)
	}
	return config
}

// --- Reboot / Pause / Resume ---
// Reboot reboots one or more VMs.
func (op *Operation) VMReboot(ctx context.Context, input inputs.VMInput) *errs.BatchResult {
	repo := op.Repos.VM
	results := make([]errs.OperationResult, 0)
	// Batch resolve all VMs first.
	vms, resolveErr := input.Resolve(ctx, op.Repos.VM)
	if resolveErr != nil {
		for _, ident := range input.Identifiers {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.reboot_failed",
				Message: fmt.Sprintf("VM not found: %s (%v)", ident, resolveErr),
			})
		}
		return &errs.BatchResult{Items: results}
	}
	if op.Enr != nil && len(vms) > 0 {
		_ = op.Enr.EnrichVM(ctx, vms, "kernel", "image", "binary", "network", "network.leases")
		// Enrichment is best-effort: enriched data improves inspect output but is not
		// required for the operation to succeed. A failed enrichment should not fail
		// the operation itself.
	}
	for _, vmLocal := range vms {
		state, err := op.loadVMRelaunchState(ctx, vmLocal)
		if err == nil {
			err = validateVMRelaunch(state.vm)
		}
		if err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.reboot_failed",
				Message:   fmt.Sprintf("reboot '%s': %v", vmLocal.Name, err),
				Exception: err,
			})
			continue
		}
		// Stop the VM first (kills the firecracker process)
		controller := vm.NewController(vmLocal, repo)
		if err := controller.Stop(ctx, input.Force); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.reboot_failed",
				Message: fmt.Sprintf("stop before reboot '%s': %v", vmLocal.Name, err), Exception: err,
			})
			continue
		}
		// After stop, respawn a fresh firecracker process
		if err := op.relaunchVM(ctx, state, false, ""); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.reboot_failed",
				Message:   fmt.Sprintf("reboot '%s': %v", vmLocal.Name, err),
				Exception: err,
			})
			continue
		}
		op.AuditLog.LogOperation("vm.reboot", nil, fmt.Sprintf("name=%s", vmLocal.Name))
		results = append(results, errs.OperationResult{
			Status: "success", Code: "vm.rebooted",
			Item:    vmLocal,
			Message: fmt.Sprintf("VM '%s' rebooted", vmLocal.Name),
		})
	}
	return &errs.BatchResult{Items: results}
}

// Pause pauses one or more VMs.
func (op *Operation) VMPause(ctx context.Context, input inputs.VMInput) *errs.BatchResult {
	repo := op.Repos.VM
	results := make([]errs.OperationResult, 0)
	// Batch resolve all VMs first.
	vms, resolveErr := input.Resolve(ctx, op.Repos.VM)
	if resolveErr != nil {
		for _, ident := range input.Identifiers {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.pause_failed",
				Message: fmt.Sprintf("VM not found: %s (%v)", ident, resolveErr),
			})
		}
		return &errs.BatchResult{Items: results}
	}
	if op.Enr != nil && len(vms) > 0 {
		_ = op.Enr.EnrichVM(ctx, vms, "kernel", "image", "binary", "network", "network.leases", "volumes")
		// Enrichment is best-effort: enriched data improves inspect output but is not
		// required for the operation to succeed. A failed enrichment should not fail
		// the operation itself.
	}
	for _, vmLocal := range vms {
		controller := vm.NewController(vmLocal, repo)
		if err := controller.Pause(ctx); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.pause_failed",
				Message:   fmt.Sprintf("pause '%s': %v", vmLocal.Name, err),
				Exception: err,
			})
			continue
		}
		op.AuditLog.LogOperation("vm.pause", nil, fmt.Sprintf("name=%s", vmLocal.Name))
		results = append(results, errs.OperationResult{
			Status: "success", Code: "vm.paused",
			Item:    vmLocal,
			Message: fmt.Sprintf("VM '%s' paused", vmLocal.Name),
		})
	}
	return &errs.BatchResult{Items: results}
}

// Resume resumes one or more VMs.
func (op *Operation) VMResume(ctx context.Context, input inputs.VMInput) *errs.BatchResult {
	repo := op.Repos.VM
	results := make([]errs.OperationResult, 0)
	// Batch resolve all VMs first.
	vms, resolveErr := input.Resolve(ctx, op.Repos.VM)
	if resolveErr != nil {
		for _, ident := range input.Identifiers {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.resume_failed",
				Message: fmt.Sprintf("VM not found: %s (%v)", ident, resolveErr),
			})
		}
		return &errs.BatchResult{Items: results}
	}
	if op.Enr != nil && len(vms) > 0 {
		_ = op.Enr.EnrichVM(ctx, vms, "kernel", "image", "binary", "network", "network.leases", "volumes")
		// Enrichment is best-effort: enriched data improves inspect output but is not
		// required for the operation to succeed. A failed enrichment should not fail
		// the operation itself.
	}
	for _, vmLocal := range vms {
		controller := vm.NewController(vmLocal, repo)
		if err := controller.Resume(ctx); err != nil {
			results = append(results, errs.OperationResult{
				Status: "error", Code: "vm.resume_failed",
				Message:   fmt.Sprintf("resume '%s': %v", vmLocal.Name, err),
				Exception: err,
			})
			continue
		}
		op.AuditLog.LogOperation("vm.resume", nil, fmt.Sprintf("name=%s", vmLocal.Name))
		results = append(results, errs.OperationResult{
			Status: "success", Code: "vm.resumed",
			Item:    vmLocal,
			Message: fmt.Sprintf("VM '%s' resumed", vmLocal.Name),
		})
	}
	return &errs.BatchResult{Items: results}
}

// --- Builder ---
type VMCreateBuilder struct {
	launchReceipt jailer.VMLaunchResult
	cacheRoot     string
	name          string
	vmID          string
	vmDir         string
	guestIP       string
	guestMAC      string
	tapName       string
	rootfsPath    string
	onProgress    event.OnProgressCallback
	resolved      *inputs.ResolvedVMCreateInput

	spawner          *vm.FirecrackerSpawner
	cloudInitResult  *cloudInitResult
	resourcesCreated map[string]bool
	// Vsock state (set during vmBuilderExecute, used in buildFirecrackerConfig and post-spawn)
	vsockCID     int
	vsockPort    int
	vsockUDSPath string
	vsockToken   string
}
type cloudInitResult struct {
	mode        model.CloudInitMode
	isoPath     *string
	nocloudURL  *string
	nocloudPort *int
	nocloudPID  *int
}

func (c *VMCreateBuilder) cloneImage(
	ctx context.Context,
	imageSvc *image.Service,
	resolved *inputs.ResolvedVMCreateInput,
) error {
	fsType := resolved.Image.FSType
	if fsType == "" {
		return fmt.Errorf("fsType is required")
	}
	vmRootfsPath := filepath.Join(c.vmDir, infra.VMRootfsFilename)
	if _, err := imageSvc.EnsureCached(ctx, []*model.ImageItem{resolved.Image}); err != nil {
		return fmt.Errorf("ensure cached image: %w", err)
	}
	if err := imageSvc.MaterializeTo(ctx, resolved.Image.ID, fsType, vmRootfsPath); err != nil {
		return fmt.Errorf("materialize image: %w", err)
	}
	if err := os.Chmod(vmRootfsPath, 0600); err != nil {
		return fmt.Errorf("set private VM rootfs permissions: %w", err)
	}
	if resolved.DiskSizeBytes == 0 && resolved.Provisioner == model.ProvisionerLoopMount && fsType == "xfs" {
		info, err := os.Stat(vmRootfsPath)
		if err != nil {
			return errs.WrapMsg(errs.CodeVMCreateFailed, "inspect materialized XFS rootfs size", err)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			return errs.New(errs.CodeVMCreateFailed, "materialized XFS rootfs must be a nonempty regular file")
		}
		resolved.DiskSizeBytes = info.Size()
		resolved.DiskSizeMib = int(info.Size() / disk.MebibyteBytes)
	}
	c.rootfsPath = vmRootfsPath
	return nil
}
func (c *VMCreateBuilder) markCreated(resource string) {
	c.resourcesCreated[resource] = true
}
func (c *VMCreateBuilder) wasCreated(resource string) bool {
	return c.resourcesCreated[resource]
}

// buildFirecrackerConfig builds a FirecrackerConfig from the resolved create context.
func (c *VMCreateBuilder) buildFirecrackerConfig() *model.FirecrackerConfig {
	if c.resolved == nil {
		return nil
	}
	var cpuVendor *string
	var cpuArchitecture *string
	ciMode := model.CloudInitModeOFF
	if c.cloudInitResult != nil {
		switch c.cloudInitResult.mode {
		case model.CloudInitModeINJECT:
			ciMode = model.CloudInitModeINJECT
		case model.CloudInitModeNET:
			ciMode = model.CloudInitModeNET
		case model.CloudInitModeISO:
			ciMode = model.CloudInitModeISO
		}
	}
	fcConfig := &model.FirecrackerConfig{
		InitialLabels:       c.resolved.Labels,
		NetworkPlacement:    c.resolved.NetworkPlacement,
		CacheRoot:           c.cacheRoot,
		KernelID:            c.resolved.Kernel.ID,
		ReleaseArchitecture: c.resolved.Binary.Architecture,
		VMDir:               c.vmDir,
		RootfsPath:          c.rootfsPath,
		BinaryPath:          c.resolved.Binary.Path,
		JailerPath:          c.resolved.Jailer.Path,
		BinaryVersion:       c.resolved.Binary.Version,
		KernelPath:          c.resolved.Kernel.Path,
		VCPUCount:           c.resolved.VCPUCount,
		MemSizeMiB:          c.resolved.MemSizeMib,
		CgroupLimits:        c.resolved.CgroupLimits,
		GuestIP:             c.guestIP,
		GuestMAC:            c.guestMAC,
		TapName:             c.tapName,
		NetworkNetmask:      c.resolved.NetworkNetmask,
		ImageFSUUID:         c.resolved.Image.FSUUID,
		ImageFSType:         c.resolved.Image.FSType,
		BootArgs:            c.resolved.BootArgs,
		LSMFlags:            c.resolved.LSMFlags,
		PCIEnabled:          c.resolved.PCIEnabled,
		NestedVirt:          c.resolved.NestedVirt,
		CPUVendor:           cpuVendor,
		CPUArchitecture:     cpuArchitecture,
		CloudInitMode:       &ciMode,
		EnableConsole:       c.resolved.EnableConsole,
		EnableLogging:       c.resolved.EnableLogging,
		EnableMetrics:       c.resolved.EnableMetrics,
		LogLevel:            c.resolved.LogLevel,
		ExtraDrives:         c.resolved.ExtraDrives,
		Writeback:           c.resolved.Writeback,
		// Fixed managed paths; field names match DB columns used during respawn.
		ConfigPath:       filepath.Join(c.vmDir, infra.VMFirecrackerConfigFilename),
		LogPath:          filepath.Join(c.vmDir, infra.VMFirecrackerLogFilename),
		SerialOutputPath: filepath.Join(c.vmDir, infra.VMFirecrackerConsoleLogFilename),
		MetricsPath:      filepath.Join(c.vmDir, infra.VMFirecrackerMetricsFilename),
		PIDPath:          vm.RuntimePath(os.Geteuid(), c.vmID, infra.VMFirecrackerPIDFilename),
	}
	if c.resolved.Network != nil {
		fcConfig.NetworkID = c.resolved.Network.ID
		fcConfig.NetworkGateway = c.resolved.Network.IPv4Gateway
	}
	// Cloud-init info from result (isoPath, nocloudURL)
	if c.cloudInitResult != nil {
		if c.cloudInitResult.isoPath != nil {
			isoPath := *c.cloudInitResult.isoPath
			fcConfig.CloudInitISOPath = &isoPath
		}
		if c.cloudInitResult.nocloudURL != nil {
			nocloudURL := *c.cloudInitResult.nocloudURL
			fcConfig.CloudInitNoCloudURL = &nocloudURL
		}
	}
	// CPU config
	if c.resolved.CPUConfig != nil {
		fcConfig.CPUConfig = c.resolved.CPUConfig
	}
	// Vsock device config
	if model.IsValidVsockGuestCID(c.vsockCID) {
		cid := c.vsockCID
		fcConfig.VsockGuestCID = &cid
	}
	return fcConfig
}
func (c *VMCreateBuilder) toVMModel() *model.VMItem {
	if c.resolved == nil || c.spawner == nil || c.spawner.PID == nil {
		return nil
	}
	now := time.Now().Format(time.RFC3339)
	logPath := filepath.Join(c.vmDir, infra.VMFirecrackerLogFilename)
	serialPath := filepath.Join(c.vmDir, infra.VMFirecrackerConsoleLogFilename)
	item := &model.VMItem{
		ID:               c.vmID,
		Name:             c.resolved.Name,
		PID:              *c.spawner.PID,
		ProcessStartTime: c.spawner.ProcessStartTime,
		Status:           model.VMStatusRunning,
		IPv4:             c.guestIP,
		MAC:              c.guestMAC,
		NetworkPlacement: c.resolved.NetworkPlacement,
		TapDevice:        c.tapName,
		ImageID:          c.resolved.Image.ID,
		KernelID:         c.resolved.Kernel.ID,
		BinaryID:         c.resolved.Binary.ID,
		JailerBinaryID:   c.resolved.Jailer.ID,
		VCPUCount:        c.resolved.VCPUCount,
		MemSizeMiB:       c.resolved.MemSizeMib,
		CgroupLimits:     c.resolved.CgroupLimits,
		DiskSizeMiB:      c.resolved.DiskSizeMib,
		ConfigPath:       filepath.Join(c.vmDir, infra.VMFirecrackerConfigFilename),
		CloudInitMode:    string(c.resolved.CloudInitMode),
		RootfsPath:       c.rootfsPath,
		RootfsSuffix:     c.resolved.Image.FSType,
		PCIEnabled:       c.resolved.PCIEnabled,
		NestedVirt:       c.resolved.NestedVirt,
		EnableLogging:    c.resolved.EnableLogging,
		EnableMetrics:    c.resolved.EnableMetrics,
		EnableConsole:    c.resolved.EnableConsole,
		CreatedAt:        now,
		UpdatedAt:        now,
		SSHUser:          &c.resolved.User,
		LogPath:          &logPath,
		SerialOutputPath: &serialPath,
	}
	if c.resolved.Network != nil {
		item.NetworkID = model.VMNetworkID(c.resolved.Network.ID)
	}
	// Persist the exact keys whose public bytes were provisioned.
	for _, k := range c.resolved.SSHKeys {
		if k != nil {
			item.SSHKeys = append(item.SSHKeys, k.ID)
		}
	}
	if c.resolved.CPUConfig != nil {
		item.CPUConfig = c.resolved.CPUConfig
	}
	if c.resolved.BootArgs != "" {
		item.BootArgs = c.resolved.BootArgs
	}
	if c.resolved.LSMFlags != "" {
		item.LSMFlags = c.resolved.LSMFlags
	}
	// Nocloud port/pid from cloud_init_result (prefer runtime values over resolved)
	if c.cloudInitResult != nil && c.cloudInitResult.nocloudPort != nil {
		item.NocloudNetPort = c.cloudInitResult.nocloudPort
		if c.cloudInitResult.nocloudPID != nil {
			item.NocloudNetPID = c.cloudInitResult.nocloudPID
		}
	} else if c.resolved.NocloudNetPort != nil {
		item.NocloudNetPort = c.resolved.NocloudNetPort
	}
	if c.resolved.EnableConsole {
		socketPath := vm.RuntimePath(os.Geteuid(), c.vmID, infra.VMConsoleSocketFilename)
		item.RelaySocketPath = &socketPath
	}
	return item
}
