package privileged

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/hostadmission"
	"mvmctl/internal/lib/vmexecsessionwire"
	"mvmctl/internal/service/agent"
	"mvmctl/internal/service/firewall"
	"mvmctl/internal/service/hostpolicy"
	"mvmctl/internal/service/jailer"
	"mvmctl/internal/service/loopmount"
	"mvmctl/internal/service/network"
	"mvmctl/pkg/errs"
)

type runtimeDeps struct {
	identity               identityDeps
	environment            environmentDeps
	executable             executableDeps
	admission              admissionDeps
	authorization          authorizationDeps
	control                controlDeps
	trustedRelease         trustedReleaseHandlerEffects
	runtimeStatus          runtimeStatusObserve
	consoleObserve         consoleObserve
	consoleStop            consoleStop
	cgroupObservation      cgroupObservationObserve
	runtimeOwnerInventory  runtimeOwnerInventoryObserve
	hostPolicy             hostPolicyObserve
	floatingIP             floatingIPHandlerEffects
	floatingIPOperator     floatingIPOperatorEffects
	floatingIPDelegation   floatingIPDelegationHandlerEffects
	loopMount              loopMountHandlerEffects
	vmExecSession          vmExecSessionHandlerEffects
	vmExecConnectionReader vmExecConnectionReaderDeps
}

type operationAdmissionLease interface {
	Release(context.Context) error
}

type admissionDeps struct {
	acquire func(context.Context) (operationAdmissionLease, error)
}

func realAdmissionDeps() admissionDeps {
	return admissionDeps{acquire: func(ctx context.Context) (operationAdmissionLease, error) {
		lease, err := hostadmission.AcquireOperation(ctx)
		if err != nil {
			return nil, err
		}
		if lease == nil {
			return nil, errs.New(errs.CodeInternal, "host admission lease is missing")
		}
		return lease, nil
	}}
}

func acquireOperationAdmission(ctx context.Context, deps admissionDeps) (operationAdmissionLease, error) {
	if deps.acquire == nil {
		return nil, errs.New(errs.CodeInternal, "host admission acquisition is unavailable")
	}
	lease, err := deps.acquire(ctx)
	if err != nil {
		if lease != nil {
			err = appendHostAdmissionReleaseError(err, lease.Release(context.WithoutCancel(ctx)))
		}
		return nil, err
	}
	if lease == nil {
		return nil, errs.New(errs.CodeInternal, "host admission lease is missing")
	}
	return lease, nil
}

type dispatchDisposition uint8

const (
	dispatchUnhandled dispatchDisposition = iota
	dispatchHandled
)

// Run validates and routes one privileged protocol invocation.
// CRITICAL: This entry point accepts only the reserved versioned marker and fixed action switch.
func Run(ctx context.Context, args []string) error {
	trustedRelease := jailer.NewTrustedReleaseServer()
	runtimeStatus := jailer.NewRuntimeStatusServer()
	console := jailer.NewConsoleServer()
	cgroupObservation := jailer.NewVMCgroupObserveServer()
	runtimeOwnerInventory := jailer.NewRuntimeOwnerInventoryServer()
	hostPolicy := hostpolicy.NewObserver()
	loopMount := loopmount.NewProvisionInspectServer(systemLoopMountAgentBinary)
	imageShrink := loopmount.NewImageShrinkServer()
	floatingIP := network.NewFloatingIPServer()
	vmExecSession, err := jailer.NewVMExecSessionServer()
	if err != nil {
		return err
	}
	return run(ctx, args, newStdinControlEndpoint(os.Stdin), runtimeDeps{
		identity:               realIdentityDeps(),
		environment:            realEnvironmentDeps(),
		executable:             realExecutableDeps(),
		admission:              realAdmissionDeps(),
		authorization:          realAuthorizationDeps(),
		control:                realControlDeps(),
		vmExecSession:          newVMExecSessionHandlerEffects(vmExecSession),
		vmExecConnectionReader: realVMExecConnectionReaderDeps(),
		runtimeStatus:          runtimeStatus.Observe,
		consoleObserve:         console.Observe,
		consoleStop:            console.Stop,
		cgroupObservation:      cgroupObservation.Observe,
		runtimeOwnerInventory:  runtimeOwnerInventory.Observe,
		hostPolicy:             hostPolicy.Observe,
		trustedRelease: trustedReleaseHandlerEffects{
			install: trustedRelease.Install,
			remove:  trustedRelease.Remove,
			observe: trustedRelease.Observe,
		},
		floatingIPDelegation: floatingIPDelegationHandlerEffects{
			grant:          grantFloatingIPDelegation,
			reconcileGrant: reconcileGuestControlWorkerForGrant,
			removeOwned:    floatingIP.RemoveOwnedFloatingIPDelegation,
			revoke:         floatingIP.RevokeFloatingIPDelegation,
			list:           floatingIP.ListFloatingIPDelegations,
			get:            floatingIP.GetFloatingIPDelegation,
		},
		floatingIPOperator: floatingIPOperatorEffects{
			associate: associateOperatorFloatingIP,
			transfer:  transferOperatorFloatingIP,
			release:   releaseOperatorFloatingIP,
		},
		floatingIP: floatingIPHandlerEffects{
			create:            floatingIP.CreateFloatingIP,
			remove:            floatingIP.RemoveFloatingIP,
			list:              floatingIP.ListFloatingIPs,
			get:               floatingIP.GetFloatingIP,
			policyDestination: floatingIP.GetFloatingIPPolicyDestination,
		},
		loopMount: loopMountHandlerEffects{
			provisionVM:   loopMount.ProvisionVM,
			inspectImage:  loopMount.InspectImage,
			optimizeImage: imageShrink.OptimizeImage,
		},
	})
}

func systemLoopMountAgentBinary(ctx context.Context) ([]byte, error) {
	if err := validateLoopMountAgentBinaryContext(ctx); err != nil {
		return nil, err
	}
	return copyEmbeddedLoopMountAgentBinary(ctx, agent.AgentBinary())
}

func copyEmbeddedLoopMountAgentBinary(ctx context.Context, embedded []byte) ([]byte, error) {
	if err := validateLoopMountAgentBinaryContext(ctx); err != nil {
		return nil, err
	}
	if len(embedded) == 0 {
		return nil, errs.New(
			errs.CodeLoopMountError,
			"embedded managed VM agent binary is unavailable",
			errs.WithClass(errs.ClassInternal),
		)
	}
	return bytes.Clone(embedded), nil
}

func validateLoopMountAgentBinaryContext(ctx context.Context) error {
	if ctx == nil {
		return errs.New(errs.CodeInternal, "loopmount agent binary context is required")
	}
	if err := ctx.Err(); err != nil {
		return errs.WrapMsg(
			errs.CodeLoopMountError,
			"load embedded managed VM agent binary",
			err,
			errs.WithClass(errs.ClassInternal),
		)
	}
	return nil
}

func run(
	ctx context.Context,
	args []string,
	endpoint controlEndpoint,
	deps runtimeDeps,
) (returnErr error) {
	if ctx == nil {
		return errs.New(errs.CodeInternal, "privileged request context is required")
	}
	if err := ctx.Err(); err != nil {
		return errs.WrapMsg(errs.CodeInternal, "privileged request context ended", err)
	}
	request, err := parseInvocation(args)
	if err != nil {
		return err
	}
	peer, err := admitControlEndpoint(ctx, endpoint, deps.control)
	if err != nil {
		return err
	}
	caller, err := invokingIdentity(deps.identity)
	if err != nil {
		return deliverPreDispatchError(ctx, endpoint, request.action, err, deps.control)
	}
	if err := authenticateControlPeer(caller, peer); err != nil {
		return deliverPreDispatchError(ctx, endpoint, request.action, err, deps.control)
	}
	if err := sanitizeEnvironment(deps.environment); err != nil {
		return deliverPreDispatchError(ctx, endpoint, request.action, err, deps.control)
	}
	pinnedExecutable, err := verifySystemExecutable(ctx, deps.executable)
	if err != nil {
		return deliverPreDispatchError(ctx, endpoint, request.action, err, deps.control)
	}
	defer func() {
		returnErr = appendPrivilegedExecutableReleaseError(
			returnErr,
			deps.executable.release(context.WithoutCancel(ctx), pinnedExecutable),
		)
	}()
	admission, err := acquireOperationAdmission(ctx, deps.admission)
	if err != nil {
		return deliverPreDispatchError(ctx, endpoint, request.action, err, deps.control)
	}
	defer func() {
		returnErr = appendHostAdmissionReleaseError(
			returnErr, admission.Release(context.WithoutCancel(ctx)),
		)
	}()
	// CRITICAL: queued requests must re-authorize after the admission lock.
	// Reset retains exclusive admission and leaves its durable state disabled.
	if err := authorizeCaller(caller, deps.authorization); err != nil {
		return deliverPreDispatchError(ctx, endpoint, request.action, err, deps.control)
	}
	caller.peerPID = peer.Pid
	disposition, err := dispatch(ctx, request, endpoint, caller, deps)
	if err != nil && disposition == dispatchUnhandled {
		return deliverOperationError(ctx, endpoint, request.action, err, deps.control)
	}
	return err
}

func deliverPreDispatchError(
	ctx context.Context,
	endpoint controlEndpoint,
	action string,
	operationErr error,
	deps controlDeps,
) error {
	if action == vmexecsessionwire.Action {
		return deliverVMExecFailure(ctx, endpoint, operationErr, deps)
	}
	return deliverOperationError(ctx, endpoint, action, operationErr, deps)
}

func appendPrivilegedExecutableReleaseError(primary error, cleanup error) error {
	if cleanup == nil {
		return primary
	}
	if primary == nil {
		return cleanup
	}
	domain := errs.AsDomainError(primary)
	if domain == nil {
		return errs.WrapMsg(
			errs.CodeInternal,
			primary.Error(),
			errors.Join(primary, cleanup),
			errs.WithClass(errs.ClassInternal),
			errs.WithEntity(infra.SystemBinaryPath),
			errs.WithDetails(map[string]any{"pinned_executable_cleanup_failed": true}),
		)
	}
	result := *domain
	result.Details = maps.Clone(domain.Details)
	if result.Details == nil {
		result.Details = make(map[string]any)
	}
	result.Details["pinned_executable_cleanup_failed"] = true
	result.Err = errors.Join(primary, cleanup)
	return &result
}

func dispatch(
	ctx context.Context,
	request invocation,
	endpoint controlEndpoint,
	caller callerIdentity,
	deps runtimeDeps,
) (dispatchDisposition, error) {
	switch request.action {
	case hostpolicy.ObserveAction:
		return dispatchHandled, handleHostPolicyObserve(ctx, endpoint, deps.hostPolicy, deps.control)
	case firewall.ReadinessAction:
		return dispatchHandled, handleFirewallReadiness(ctx, endpoint, deps.control)
	case network.HostServiceInspectAction:
		return dispatchHandled, handleInspectHostService(ctx, endpoint, caller, deps.control)
	case network.HostServiceApplyAction:
		return dispatchHandled, handleApplyHostService(ctx, endpoint, caller, deps.control)
	case network.HostServiceRemoveAction:
		return dispatchHandled, handleRemoveHostService(ctx, endpoint, caller, deps.control)
	case network.ManagedNetworkCreateAction:
		return dispatchHandled, handleCreateManagedNetwork(ctx, endpoint, caller, deps.control)
	case network.ManagedNetworkRemoveAction:
		return dispatchHandled, handleRemoveManagedNetwork(ctx, endpoint, caller, deps.control)
	case network.FloatingIPAssociateAction:
		return dispatchHandled, handleAssociateFloatingIP(ctx, endpoint, caller, deps.floatingIPOperator, deps.control)
	case network.FloatingIPTransferAction:
		return dispatchHandled, handleTransferFloatingIP(ctx, endpoint, caller, deps.floatingIPOperator, deps.control)
	case network.FloatingIPReleaseAction:
		return dispatchHandled, handleReleaseFloatingIP(ctx, endpoint, caller, deps.floatingIPOperator, deps.control)
	case network.FloatingIPCreateAction:
		return dispatchHandled, handleCreateFloatingIP(ctx, endpoint, caller, deps.floatingIP, deps.control)
	case network.FloatingIPRemoveAction:
		return dispatchHandled, handleRemoveFloatingIP(ctx, endpoint, caller, deps.floatingIP, deps.control)
	case network.FloatingIPListAction:
		return dispatchHandled, handleListFloatingIPs(ctx, endpoint, caller, deps.floatingIP, deps.control)
	case network.FloatingIPGetAction:
		return dispatchHandled, handleGetFloatingIP(ctx, endpoint, caller, deps.floatingIP, deps.control)
	case network.FloatingIPPolicyDestinationAction:
		return dispatchHandled, handleGetFloatingIPPolicyDestination(
			ctx, endpoint, caller, deps.floatingIP, deps.control,
		)
	case network.FloatingIPDelegationRemoveOwnedAction:
		return dispatchHandled, handleRemoveOwnedFloatingIPDelegation(
			ctx, endpoint, caller, deps.floatingIPDelegation, deps.control,
		)
	case network.FloatingIPDelegationGrantAction:
		return dispatchHandled, handleGrantFloatingIPDelegation(
			ctx, endpoint, caller, deps.floatingIPDelegation, deps.control,
		)
	case network.FloatingIPDelegationListAction:
		return dispatchHandled, handleListFloatingIPDelegation(
			ctx,
			endpoint,
			caller,
			deps.floatingIPDelegation,
			deps.control,
		)
	case network.FloatingIPDelegationGetAction:
		return dispatchHandled, handleGetFloatingIPDelegation(
			ctx,
			endpoint,
			caller,
			deps.floatingIPDelegation,
			deps.control,
		)
	case network.FloatingIPDelegationRevokeAction:
		return dispatchHandled, handleRevokeFloatingIPDelegation(
			ctx, endpoint, caller, deps.floatingIPDelegation, deps.control,
		)
	case jailer.VMExecPolicyApplyAction:
		return dispatchHandled, handleApplyExecPolicy(ctx, endpoint, caller, deps.control)
	case jailer.VMExecPolicyRemoveAction:
		return dispatchHandled, handleRemoveExecPolicy(ctx, endpoint, caller, deps.control)
	case jailer.VMExecPolicySelectAction:
		return dispatchHandled, handleSelectPolicyRemoval(
			ctx, endpoint, caller, deps.control, request.action, firewall.SelectVMExecPolicy,
		)
	case jailer.VMExecPolicyListAction:
		return dispatchHandled, handleListExecPolicies(ctx, endpoint, caller, deps.control)
	case jailer.VMLabelInspectAction:
		return dispatchHandled, handleVMLabelInspect(ctx, endpoint, caller, deps.control)
	case jailer.VMLabelUpdateAction:
		return dispatchHandled, handleVMLabelUpdate(ctx, endpoint, caller, deps.control)
	case jailer.GuestControlPrepareAction:
		return dispatchHandled, handleGuestControlPrepare(ctx, endpoint, caller, deps.control)
	case jailer.VMLaunchAction:
		return dispatchHandled, handleVMLaunch(ctx, endpoint, caller, deps.control)
	case jailer.VMStopAction:
		return dispatchHandled, handleVMStop(ctx, endpoint, caller, deps.control)
	case jailer.VMVolumeAttachAction:
		return dispatchHandled, handleVMVolumeAttach(ctx, endpoint, caller, deps.control)
	case jailer.VMVolumeDetachAction:
		return dispatchHandled, handleVMVolumeDetach(ctx, endpoint, caller, deps.control)
	case jailer.VMVolumeObserveAction:
		return dispatchHandled, handleVMVolumeObserve(ctx, endpoint, caller, deps.control)
	case jailer.ProtectedVolumeInspectAction:
		return dispatchHandled, handleProtectedVolumeInspect(ctx, endpoint, caller, deps.control)
	case jailer.ProtectedVolumeGrowAction:
		return dispatchHandled, handleProtectedVolumeGrow(ctx, endpoint, caller, deps.control)
	case jailer.ProtectedVolumeRemoveAction:
		return dispatchHandled, handleProtectedVolumeRemove(ctx, endpoint, caller, deps.control)
	case jailer.ProtectedKernelImportAction:
		return dispatchHandled, handleProtectedKernelImport(ctx, endpoint, caller, deps.control)
	case jailer.ProtectedKernelObserveAction:
		return dispatchHandled, handleProtectedKernelObserve(ctx, endpoint, caller, deps.control)
	case jailer.ProtectedKernelRemoveAction:
		return dispatchHandled, handleProtectedKernelRemove(ctx, endpoint, caller, deps.control)
	case jailer.ProtectedCacheCleanAction:
		return dispatchHandled, handleProtectedCacheClean(ctx, endpoint, caller, deps.control)
	case jailer.VMSnapshotCaptureAction:
		return dispatchHandled, handleVMSnapshotCapture(ctx, endpoint, caller, deps.control)
	case jailer.VMRootfsExportAction:
		return dispatchHandled, handleVMRootfsExport(ctx, endpoint, caller, deps.control)
	case jailer.VMRootfsExportReleaseAction:
		return dispatchHandled, handleVMRootfsExportRelease(ctx, endpoint, caller, deps.control)
	case jailer.VMSnapshotInspectAction:
		return dispatchHandled, handleVMSnapshotInspect(ctx, endpoint, caller, deps.control)
	case jailer.VMSnapshotInspectForRestoreAction:
		return dispatchHandled, handleVMSnapshotInspectForRestore(ctx, endpoint, caller, deps.control)
	case jailer.VMSnapshotRemoveAction:
		return dispatchHandled, handleVMSnapshotRemove(ctx, endpoint, caller, deps.control)
	case jailer.VMSnapshotRestoreAction:
		return dispatchHandled, handleVMSnapshotRestore(ctx, endpoint, caller, deps.control)
	case jailer.VMAPIReadyAction, jailer.VMPauseAction, jailer.VMResumeAction, jailer.VMStartInstanceAction:
		return dispatchHandled, handleVMAPIBroker(ctx, endpoint, caller, request.action, deps.control)
	case jailer.HostVsockOpenAction:
		return dispatchHandled, handleHostVsockOpen(ctx, endpoint, caller, deps.control)
	case jailer.VMAbortAction, jailer.VMCleanupAction:
		return dispatchHandled, handleVMCleanup(ctx, endpoint, caller, request.action, deps.control)
	case jailer.VMRemoveAction:
		return dispatchHandled, handleVMRemove(ctx, endpoint, caller, deps.control)
	case network.NetworkTrafficPolicyApplyAction:
		return dispatchHandled, handleApplyNetworkTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.VMTrafficPolicyApplyAction:
		return dispatchHandled, handleApplyVMTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.NetworkTrafficPolicyRemoveAction:
		return dispatchHandled, handleRemoveNetworkTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.VMTrafficPolicyRemoveAction:
		return dispatchHandled, handleRemoveVMTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.VMHostTrafficPolicyApplyAction:
		return dispatchHandled, handleApplyVMHostTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.VMHostTrafficPolicyRemoveAction:
		return dispatchHandled, handleRemoveVMHostTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.NetworkHostTrafficPolicyApplyAction:
		return dispatchHandled, handleApplyNetworkHostTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.NetworkHostTrafficPolicyRemoveAction:
		return dispatchHandled, handleRemoveNetworkHostTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.LabelTrafficPolicyRemoveByIDAction:
		return dispatchHandled, handleSelectPolicyRemoval(
			ctx, endpoint, caller, deps.control, request.action, firewall.SelectLabelTrafficPolicy,
		)
	case network.LabelTrafficPolicyListAction:
		return dispatchHandled, handleListLabelTrafficPolicies(ctx, endpoint, caller, deps.control)
	case network.LabelTrafficPolicyApplyAction, network.LabelTrafficPolicyRemoveAction:
		return dispatchHandled, handleLabelTrafficPolicy(ctx, endpoint, caller, deps.control, request.action)
	case network.VMFloatingIPTrafficPolicyApplyAction:
		return dispatchHandled, handleApplyVMFloatingIPTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.VMFloatingIPTrafficPolicyRemoveAction:
		return dispatchHandled, handleRemoveVMFloatingIPTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.NetworkFloatingIPTrafficPolicyApplyAction:
		return dispatchHandled, handleApplyNetworkFloatingIPTrafficPolicy(ctx, endpoint, caller, deps.control)
	case network.NetworkFloatingIPTrafficPolicyRemoveAction:
		return dispatchHandled, handleRemoveNetworkFloatingIPTrafficPolicy(ctx, endpoint, caller, deps.control)
	case jailer.RuntimeStatusAction:
		return dispatchHandled, handleRuntimeStatus(ctx, endpoint, caller, deps.runtimeStatus, deps.control)
	case jailer.ConsoleObserveAction:
		return dispatchHandled, handleConsoleObserve(ctx, endpoint, caller, deps.consoleObserve, deps.control)
	case jailer.ConsoleStopAction:
		return dispatchHandled, handleConsoleStop(ctx, endpoint, caller, deps.consoleStop, deps.control)
	case jailer.VMCgroupObserveAction:
		return dispatchHandled, handleVMCgroupObserve(ctx, endpoint, caller, deps.cgroupObservation, deps.control)
	case jailer.RuntimeOwnerInventoryAction:
		return dispatchHandled, handleRuntimeOwnerInventory(
			ctx,
			endpoint,
			caller,
			deps.runtimeOwnerInventory,
			deps.control,
		)
	case jailer.TrustedReleaseInstallAction:
		return dispatchHandled, handleTrustedReleaseInstall(ctx, endpoint, deps.trustedRelease, deps.control)
	case jailer.TrustedReleaseObserveAction:
		return dispatchHandled, handleTrustedReleaseObserve(ctx, endpoint, deps.trustedRelease, deps.control)
	case jailer.TrustedReleaseRemoveAction:
		return dispatchHandled, handleTrustedReleaseRemove(ctx, endpoint, deps.trustedRelease, deps.control)
	case loopmount.VMProvisionAction:
		return dispatchHandled, handleLoopMountProvisionVM(
			ctx,
			endpoint,
			loopmount.Caller{UID: caller.uid, GID: caller.gid},
			deps.loopMount,
			deps.control,
		)
	case loopmount.ImageInspectAction:
		return dispatchHandled, handleLoopMountInspectImage(
			ctx,
			endpoint,
			loopmount.Caller{UID: caller.uid, GID: caller.gid},
			deps.loopMount,
			deps.control,
		)
	case loopmount.ImageOptimizeAction:
		return dispatchHandled, handleLoopMountOptimizeImage(
			ctx,
			endpoint,
			loopmount.Caller{UID: caller.uid, GID: caller.gid},
			deps.loopMount,
			deps.control,
		)
	case vmexecsessionwire.Action:
		return dispatchHandled, handleVMExecSession(
			ctx,
			endpoint,
			caller,
			deps.vmExecSession,
			vmExecSessionHandlerDeps{
				control:          deps.control,
				connectionReader: deps.vmExecConnectionReader,
			},
		)
	default:
		return dispatchUnhandled, errs.New(
			errs.CodeValidationFailed,
			fmt.Sprintf("unknown privileged action %q", request.action),
		)
	}
}
