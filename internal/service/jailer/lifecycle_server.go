package jailer

import (
	"context"
	"errors"
	"net/netip"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/firewall"
	"mvmctl/internal/service/network"
	"mvmctl/pkg/errs"
)

// VMLifecycleServer owns the fixed schema-3 lifecycle transaction. Caller identity
// is supplied separately by the authenticated privileged receiver, never by JSON.
type VMLifecycleServer struct {
	releases  *releaseAuthority
	instances *instanceAuthority
}

// NewVMLifecycleServer constructs the production root authority without effect hooks.
func NewVMLifecycleServer() *VMLifecycleServer {
	releases := newReleaseAuthority()
	return &VMLifecycleServer{releases: releases, instances: releases.instances}
}

// Launch registers the blocked child before any mutable launch effect, then admits
// and commits the exact running instance before relinquishing descriptor ownership.
func (server *VMLifecycleServer) Launch(
	ctx context.Context,
	ownerUID, ownerGID uint32,
	request VMLaunchRequest,
) (_ VMLaunchResult, returnErr error) {
	return server.launch(ctx, instanceCaller{uid: ownerUID, gid: ownerGID}, request, nil)
}

func (server *VMLifecycleServer) launch(
	ctx context.Context,
	caller instanceCaller,
	request VMLaunchRequest,
	restore *preparedSnapshotRestore,
) (result VMLaunchResult, returnErr error) {
	spawnAttempted := false
	defer func() {
		if restore != nil && returnErr != nil && !spawnAttempted {
			// All paths before the fixed child spawn are read/admission only.
			restore.noCommit = true
		}
	}()
	if err := request.Validate(); err != nil {
		return VMLaunchResult{}, err
	}
	if err := validateInstanceCaller(caller); err != nil {
		return VMLaunchResult{}, err
	}
	locator, err := parseManagedCacheLocator(request.CacheRoot)
	if err != nil {
		return VMLaunchResult{}, err
	}
	cache, err := pinManagedCache(ctx, realManagedCacheDeps(), productionManagedCachePolicy(), caller, locator)
	if err != nil {
		return VMLaunchResult{}, err
	}
	defer func() {
		returnErr = appendInstanceOperationError(
			returnErr,
			"release launch cache",
			cache.Release(context.WithoutCancel(ctx)),
		)
	}()
	if restore != nil &&
		(restore.ownerUID != caller.uid || restore.targetVMID != request.VMID || restore.cacheIdentity != cache.identity || restore.released) {
		return VMLaunchResult{}, instanceValidationError("snapshot restore authority does not match launch")
	}
	prepared, err := server.releases.prepareInstalled(ctx, request.Release.private())
	if err != nil {
		return VMLaunchResult{}, err
	}
	if restore != nil {
		identity := prepared.snapshot().identity
		if identity.firecrackerSHA256 != restore.metadata.Source.FirecrackerSHA256 ||
			identity.jailerSHA256 != restore.metadata.Source.JailerSHA256 {
			return VMLaunchResult{}, errors.Join(
				instanceValidationError("restore release differs from captured binaries"),
				prepared.Release(context.WithoutCancel(ctx)),
			)
		}
	}
	defer func() {
		returnErr = appendInstanceOperationError(
			returnErr,
			"release prepared launch release",
			prepared.Release(context.WithoutCancel(ctx)),
		)
	}()
	var deviceProfile *vmFirecrackerDeviceProfile
	if len(request.Volumes) != 0 || request.PCIEnabled || request.NestedVirt {
		deviceProfile, err = prepared.deviceProfile()
		if err != nil {
			return VMLaunchResult{}, err
		}
		intent := request.launchIntent(vmFirecrackerTapIdentity{})
		intent.deviceProfile = deviceProfile
		if err := validateVMFirecrackerDeviceBudget(intent); err != nil {
			return VMLaunchResult{}, err
		}
	}
	bootID, err := readCurrentProcessBootID(ctx)
	if err != nil {
		return VMLaunchResult{}, err
	}
	spawnAttempted = true
	processes, session, err := spawnBlockedLaunchChild(ctx, request.VMID)
	var launching *launchLease
	var active *activeLease
	var console *launchConsoleSession
	var consoleSource *blockedLaunchProcessSource
	committed := false
	defer func() {
		cleanupCtx := context.WithoutCancel(ctx)
		cleanupSucceeded := true
		appendCleanup := func(message string, cause error) {
			if cause != nil {
				cleanupSucceeded = false
			}
			returnErr = appendInstanceOperationError(returnErr, message, cause)
		}
		appendCleanup(
			"release unconsumed console source",
			releaseUnconsumedConsoleSource(cleanupCtx, request.VMID, consoleSource),
		)
		if console != nil {
			appendCleanup("close parent console session", console.Release(cleanupCtx))
		}
		if session != nil {
			appendCleanup("close child setup channel", session.Release(cleanupCtx))
		}
		unregisteredReaped := false
		if !committed {
			// Capture the failed generation before its lease is consumed by cleanup.
			if active != nil {
				result = launchReceipt(active.state.record)
			} else if launching != nil {
				result = launchReceipt(launching.state.record)
			}
			var cleanup *cleanupLease
			var cleanupErr error
			if active != nil {
				cleanup, cleanupErr = active.BeginCleanup(cleanupCtx)
			} else if launching != nil {
				cleanup, cleanupErr = launching.Abort(cleanupCtx)
			}
			appendCleanup("enter failed launch cleanup", cleanupErr)
			if cleanup != nil && cleanupErr == nil {
				// Pending cleanup leaves the exact generation in cleaning. The short-lived root
				// receiver drops its operation-local descriptors on exit so another call can recover it.
				appendCleanup("clean failed launch", finishLifecycleCleanup(cleanupCtx, cleanup, false))
			}
			if launching == nil && active == nil && processes != nil {
				reapErr := processes.reapFailedLaunch(cleanupCtx)
				appendCleanup("terminate unregistered launch child", reapErr)
				unregisteredReaped = reapErr == nil
			}
		}
		if processes != nil && launching == nil && active == nil {
			appendCleanup("release unregistered launch child", processes.Release(cleanupCtx))
		}
		if restore != nil && unregisteredReaped && cleanupSucceeded && launching == nil && active == nil {
			// A nil launch lease means registration published no new authority.
			// The child and any console relay are now proved stopped and reaped.
			restore.noCommit = true
		}
	}()
	if err != nil {
		return VMLaunchResult{}, err
	}
	if request.Console {
		consoleSource, console, err = spawnBlockedLaunchConsole(ctx, request.VMID, caller)
		if err != nil {
			return VMLaunchResult{}, err
		}
		if err := processes.attachBlockedLaunchConsole(ctx, consoleSource); err != nil {
			return VMLaunchResult{}, err
		}
	}
	intent := launchIntent{
		coldBoot:         request.ColdBoot,
		coldLabels:       len(request.InitialLabels) != 0,
		captureTopology:  true,
		vmID:             request.VMID,
		networkPlacement: request.NetworkPlacement,
		hostBootID:       bootID,
		cacheIdentity:    cache.identity,
		cacheLocator:     cache.locator,
	}
	if restore != nil {
		intent.snapshotID = restore.snapshotID
	}
	launching, err = prepared.registerLaunching(
		ctx,
		caller,
		intent,
		processes,
	)
	// Publication can return both a live launch lease and a durability error.
	// In that case lifecycle cleanup, not the pre-registration path, owns the
	// snapshot reference until the target is proven stopped and cleaned.
	if restore != nil && launching != nil {
		restore.registered = true
	}
	if err != nil {
		return VMLaunchResult{}, err
	}
	if restore != nil {
		if err := restore.publishReference(ctx, cache, launching.state.record); err != nil {
			return VMLaunchResult{}, err
		}
	}
	if err := launching.prepareJailDestination(ctx, realJailDestinationDeps()); err != nil {
		return VMLaunchResult{}, err
	}
	if err := launching.reserveJailTree(ctx); err != nil {
		return VMLaunchResult{}, err
	}
	if err := launching.prepareManagedVMCgroup(ctx, request.CgroupLimits); err != nil {
		return VMLaunchResult{}, err
	}
	if err := launching.prepareRuntimeDirectory(
		ctx,
		realManagedVMRuntimeDeps(),
		productionManagedVMRuntimePolicy(),
	); err != nil {
		return VMLaunchResult{}, err
	}
	if err := launching.preparePrivateRuntimeDirectory(ctx); err != nil {
		return VMLaunchResult{}, err
	}
	outputCache, err := pinManagedCache(ctx, realManagedCacheDeps(), productionManagedCachePolicy(), caller, locator)
	if err != nil {
		return VMLaunchResult{}, err
	}
	defer func() {
		returnErr = appendInstanceOperationError(
			returnErr,
			"release output cache locator",
			outputCache.Release(context.WithoutCancel(ctx)),
		)
	}()
	metrics := managedPersistentMetricsDisabled
	if request.Metrics {
		metrics = managedPersistentMetricsEnabled
	}
	if err := launching.preparePersistentOutputs(ctx, outputCache, metrics); err != nil {
		return VMLaunchResult{}, err
	}
	if err := launching.grantExecutionOutputAccess(ctx); err != nil {
		return VMLaunchResult{}, err
	}
	if console != nil {
		if err := console.prepare(ctx, launching); err != nil {
			return VMLaunchResult{}, err
		}
	}
	if intent.coldLabels {
		// The retained launch lease owns the new VM identity before topology can expose it.
		if _, err := firewall.UpdateVMLabels(ctx, caller.uid, request.VMID, 0, request.InitialLabels); err != nil {
			return VMLaunchResult{}, err
		}
	}
	var topology network.JailerNetworkConfig
	switch request.NetworkPlacement {
	case model.VMNetworkPlacementManaged:
		guestIP, _ := netip.ParseAddr(request.GuestIPv4)
		topology, err = launching.prepareProductionTopology(
			ctx,
			network.VMIntent{NetworkID: request.NetworkID, GuestIPv4: guestIP, MAC: &request.GuestMAC},
		)
	case model.VMNetworkPlacementNetworkless:
		err = launching.prepareProductionNetworkless(ctx)
	default:
		return VMLaunchResult{}, instanceValidationError("VM launch network placement is invalid")
	}
	if err != nil {
		return VMLaunchResult{}, err
	}
	resourceIntent := request.launchIntent(vmFirecrackerTapIdentity{name: topology.TAPName})
	resourceIntent.deviceProfile = deviceProfile
	var spec vmLaunchResourceSpec
	if request.ColdBoot {
		spec = vmLaunchResourceSpec{
			vmID: vmResourceID(request.VMID), kernelID: kernelResourceID(request.KernelID),
			firecracker: cloneVMFirecrackerLaunchIntent(resourceIntent),
		}
		if err := validateVMFirecrackerLaunchIntent(spec.firecracker); err != nil {
			return VMLaunchResult{}, err
		}
	} else {
		spec, err = newVMLaunchResourceSpec(request.VMID, request.KernelID, request.RootfsBytes, resourceIntent)
		if err != nil {
			return VMLaunchResult{}, err
		}
	}
	var resources *vmLaunchResourceLease
	if restore != nil {
		defer func() { returnErr = errors.Join(returnErr, restore.releaseDescriptors(context.WithoutCancel(ctx))) }()
		resources, err = prepareRestoredVMLaunchResources(ctx, cache, spec, launching.state.record, restore)
	} else {
		var backings *isolatedLaunchBackings
		backings, err = prepareIsolatedLaunchBackings(ctx, cache, spec, launching.state.record,
			request.ColdBoot)
		if err != nil {
			return VMLaunchResult{}, err
		}
		defer func() { returnErr = errors.Join(returnErr, backings.Release(context.WithoutCancel(ctx))) }()
		if request.ColdBoot {
			binding, err := backings.rootfs.Binding(ctx)
			if err != nil {
				return VMLaunchResult{}, err
			}
			spec.expectedRootfsBytes = binding.bytes
		}
		resources, err = cache.pinIsolatedVMLaunchResources(ctx, spec, backings)
	}
	if err != nil {
		return VMLaunchResult{}, err
	}
	defer func() {
		returnErr = appendInstanceOperationError(
			returnErr,
			"release launch resource pins",
			resources.Release(context.WithoutCancel(ctx)),
		)
	}()
	if err := launching.sendChildSetup(ctx, session, resources, console); err != nil {
		return VMLaunchResult{}, err
	}
	if err := launching.releaseToJailer(ctx); err != nil {
		return VMLaunchResult{}, err
	}
	target, err := launching.childNamespaceTarget(ctx, session)
	if err != nil {
		return VMLaunchResult{}, err
	}
	var sendErr error
	switch request.NetworkPlacement {
	case model.VMNetworkPlacementManaged:
		if err := launching.state.topology.CompleteActivation(ctx); err != nil {
			return VMLaunchResult{}, errors.Join(err, target.Release(context.WithoutCancel(ctx)))
		}
		sendErr = launching.state.networkNamespace.production.SendToJailer(ctx, target)
	case model.VMNetworkPlacementNetworkless:
		sendErr = launching.state.networkNamespace.networkless.SendToJailer(ctx, target)
	}
	if err := errors.Join(sendErr, target.Release(context.WithoutCancel(ctx))); err != nil {
		return VMLaunchResult{}, err
	}
	if err := launching.commitChildJailTree(ctx, session); err != nil {
		return VMLaunchResult{}, err
	}
	if err := launching.awaitCopiedLaunchExecutable(ctx); err != nil {
		return VMLaunchResult{}, err
	}
	if console != nil {
		if err := console.waitReady(ctx); err != nil {
			return VMLaunchResult{}, err
		}
	}
	active, err = launching.activateVerifiedProcess(ctx)
	if err != nil {
		return VMLaunchResult{}, err
	}
	result = launchReceipt(active.state.record)
	var restoreErr error
	if restore != nil {
		receipt, err := encodeSnapshotRestoreReceipt(ctx, restore.result(result))
		if err != nil {
			return VMLaunchResult{}, err
		}
		loadErr := restore.loadIntoActive(ctx, active, topology)
		if !restore.completed {
			return VMLaunchResult{}, loadErr
		}
		restoreErr = errors.Join(loadErr, active.recordSnapshotRestoreReceipt(context.WithoutCancel(ctx), receipt))
	}
	// Once the guest has started, a receipt write or detach failure needs
	// reconciliation of this exact generation. It cannot undo the boot.
	committed = true
	if restoreErr == nil && restore != nil && restore.metadata.Mode == "disks" {
		restoreErr = removeSnapshotReference(ctx, active.state.record, true)
	}
	detachErr := active.detachCommittedLaunch(ctx)
	if restoreErr != nil {
		return result, errors.Join(restoreErr, detachErr)
	}
	return result, detachErr
}

// Abort cleans only the admitted generation, even if another launch has since become current.
func (server *VMLifecycleServer) Abort(
	ctx context.Context,
	ownerUID, ownerGID uint32,
	request VMLaunchResult,
) (VMCleanupResult, error) {
	if err := request.validateVM(request.VMID); err != nil {
		return VMCleanupResult{}, err
	}
	return server.cleanup(ctx, instanceCaller{uid: ownerUID, gid: ownerGID}, request.VMID, &request)
}

// Cleanup is idempotent for an existing cleaned authority record and never signals a numeric PID.
func (server *VMLifecycleServer) Cleanup(
	ctx context.Context,
	ownerUID, ownerGID uint32,
	request VMCleanupRequest,
) (VMCleanupResult, error) {
	if err := request.Validate(); err != nil {
		return VMCleanupResult{}, err
	}
	return server.cleanup(ctx, instanceCaller{uid: ownerUID, gid: ownerGID}, request.VMID, nil)
}

func (server *VMLifecycleServer) cleanup(
	ctx context.Context, caller instanceCaller, vmID string, launch *VMLaunchResult,
) (VMCleanupResult, error) {
	cleanup, err := server.instances.beginLifecycleCleanup(ctx, caller, vmID, launch)
	if err != nil {
		return VMCleanupResult{}, err
	}
	if cleanup != nil {
		if err := finishLifecycleCleanup(ctx, cleanup, true); err != nil {
			return VMCleanupResult{}, err
		}
	}
	return VMCleanupResult{VMID: vmID, Cleaned: true}, nil
}

func finishLifecycleCleanup(ctx context.Context, cleanup *cleanupLease, recoverTopology bool) error {
	if err := retireGuestControlWorkerForCleanup(ctx, cleanup); err != nil {
		return err
	}
	if recoverTopology {
		if err := cleanup.recoverProductionTopology(ctx); err != nil {
			return err
		}
	}
	if err := cleanup.removeLifecycleJailTree(ctx); err != nil {
		return err
	}
	if err := cleanup.Complete(ctx); err != nil {
		return err
	}
	return cleanup.Release(context.WithoutCancel(ctx))
}

// Remove fences the exact VM generation before shutdown, then retires its persistent authority.
func (server *VMLifecycleServer) Remove(
	ctx context.Context,
	ownerUID, ownerGID uint32,
	request VMRemoveRequest,
) (_ VMCleanupResult, returnErr error) {
	if err := request.Validate(); err != nil {
		return VMCleanupResult{}, err
	}
	if ctx == nil {
		return VMCleanupResult{}, instanceStateError(request.VMID, "VM removal context is required")
	}
	caller := instanceCaller{uid: ownerUID, gid: ownerGID}
	var missingErr error
	if request.Launch != nil {
		missingErr = missingInstanceError(request.VMID)
	}
	locked, err := server.instances.lockOwnedInstanceMode(ctx, caller, request.VMID, true, missingErr)
	if err != nil {
		return VMCleanupResult{}, err
	}
	defer func() {
		closeErr := locked.Release(context.WithoutCancel(ctx))
		if domain := errs.AsDomainError(
			returnErr,
		); domain != nil && domain.Code == errs.CodeVMPruneActive &&
			closeErr != nil {
			returnErr = errs.WrapMsg(errs.CodeVMCgroupCleanupFailed, "failed to release VM prune authority", closeErr)
			return
		}
		returnErr = appendInstanceOperationError(returnErr, "release final VM authority", closeErr)
	}()
	if locked.indexLock != nil {
		readDeps := managedVMCgroupReadDepsFrom(server.instances.cgroupDeps)
		if err := locked.retireUnregisteredVMExecution(ctx, caller, request.VMID, readDeps); err != nil {
			return VMCleanupResult{}, err
		}
		return VMCleanupResult{VMID: request.VMID, Cleaned: true}, nil
	}
	if request.Launch != nil {
		if err := requireLaunchReceipt(locked.record, *request.Launch); err != nil {
			return VMCleanupResult{}, err
		}
	}
	if request.InactiveOnly {
		if err := requireInactiveVMForRemoval(ctx, locked.record); err != nil {
			return VMCleanupResult{}, err
		}
	}
	generation := locked.record.launchGeneration
	if err := locked.beginRetirement(ctx, caller); err != nil {
		return VMCleanupResult{}, err
	}
	result := VMCleanupResult{VMID: request.VMID, Cleaned: true}
	if locked.record.retirement == instanceRetirementComplete {
		return result, nil
	}
	cleanup, err := server.instances.beginLockedLifecycleCleanup(ctx, caller, locked)
	if err != nil {
		return VMCleanupResult{}, err
	}
	if cleanup != nil {
		if err := finishLifecycleStop(ctx, cleanup, request.Force); err != nil {
			return VMCleanupResult{}, err
		}
		locked, err = server.instances.lockOwnedInstance(ctx, caller, request.VMID)
		if err != nil {
			return VMCleanupResult{}, err
		}
	}
	if locked.record.lifecycle != instanceLifecycleCleaned || locked.record.launchGeneration != generation ||
		locked.record.retirement == instanceRetirementNone {
		return VMCleanupResult{}, instanceStateError(request.VMID, "final VM removal requires its cleaned generation")
	}
	if locked.record.retirement == instanceRetirementComplete {
		// A concurrent removal may have replaced the record before reporting an fsync error.
		return result, locked.directories.writeRecord(ctx, locked.record)
	}
	if err := finishVMRetirement(ctx, locked, caller); err != nil {
		return VMCleanupResult{}, err
	}
	return result, nil
}

// The caller holds the VM lock from observation through publication of retirement intent.
func requireInactiveVMForRemoval(ctx context.Context, record instanceRecord) error {
	if record.retirement != instanceRetirementNone || record.lifecycle == instanceLifecycleCleaned {
		return nil
	}
	identity := realProcessIdentityVerifierDeps()
	boot, err := identity.readBootID(ctx)
	if err != nil || !hostBootIDPattern.MatchString(boot) {
		return runtimeStatusUnavailableError(record.vmID, "cannot read host boot identity for VM prune", err)
	}
	if record.launch.hostBootID != boot {
		return nil
	}
	if record.lifecycle == instanceLifecycleActive {
		status, err := observeRuntimeActive(ctx, record, realProcessRecoveryDeps(), identity)
		if err != nil {
			return err
		}
		if status == runtimeStatusCrashed {
			return nil
		}
	}
	return errs.New(errs.CodeVMPruneActive, "VM runtime is active or transitioning",
		errs.WithClass(errs.ClassConflict), errs.WithEntity(record.vmID))
}

func (locked *lockedInstance) beginRetirement(ctx context.Context, caller instanceCaller) error {
	record := locked.record
	if record.lifecycle != instanceLifecycleCleaned {
		var err error
		record, err = beginInstanceCleanup(caller, record)
		if err != nil {
			return err
		}
	}
	if record.retirement == instanceRetirementNone {
		record.retirement = instanceRetirementPending
	}
	// A previous rename may have succeeded before its directory fsync failed.
	// Re-publish even on retry so no effect depends on an uncertain intent.
	if err := locked.directories.writeRecord(ctx, record); err != nil {
		return err
	}
	locked.record = record
	return nil
}

func finishVMRetirement(ctx context.Context, locked *lockedInstance, caller instanceCaller) (returnErr error) {
	retained, err := locked.vmLock.retainTopologyAuthority(ctx)
	if err != nil {
		return err
	}
	hold, err := retained.transferProductionHold(ctx)
	if err != nil {
		return errors.Join(err, retained.Release(context.WithoutCancel(ctx)))
	}
	defer func() {
		returnErr = appendInstanceOperationError(
			returnErr,
			"release final VM topology hold",
			hold.Release(context.WithoutCancel(ctx)),
		)
	}()
	if locked.record.networkPlacement == model.VMNetworkPlacementManaged {
		if err := network.ForgetVMEndpoint(
			ctx, hold, locked.record.launchGeneration, locked.record.topologyCheckpoint,
		); err != nil {
			return err
		}
	} else if locked.record.topologyCheckpoint != nil {
		observed, err := network.ObserveVMTopology(ctx, hold, locked.record.networkPlacement)
		if err != nil {
			return err
		}
		if observed != *locked.record.topologyCheckpoint {
			return instanceStateError(locked.record.vmID, "final VM removal requires its cleaned topology checkpoint")
		}
		if err := network.VerifyUnusedVMTopology(ctx, hold); err != nil {
			return err
		}
	}
	if err := retireRemovedVMExecution(ctx, locked, caller); err != nil {
		return err
	}
	if err := removeStoppedVMLaunchDeviceAuthority(ctx, locked.record); err != nil {
		return err
	}
	if err := firewall.ForgetVMLabels(ctx, caller.uid, locked.record.vmID); err != nil {
		return err
	}
	record, err := completeInstanceRetirement(locked.record)
	if err != nil {
		return err
	}
	return locked.directories.writeRecord(ctx, record)
}
