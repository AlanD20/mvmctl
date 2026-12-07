package privileged

import (
	"context"

	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

func handleVMLaunch(ctx context.Context, endpoint controlEndpoint, caller callerIdentity, deps controlDeps) error {
	deadline := boundedReadDeadline(ctx, deps.now(), requestHeaderReadTimeout)
	reader := newRequestReader(ctx, int(endpoint.Fd()), deadline, deps)
	request, err := privilegedwire.DecodeRequest[jailer.VMLaunchRequest](ctx, reader, jailer.VMLaunchAction, 0)
	if err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMLaunchAction, err, deps)
	}
	if err := request.Body.Validate(); err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMLaunchAction, err, deps)
	}
	if err := requireRequestEOF(ctx, reader); err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMLaunchAction, err, deps)
	}
	result, err := jailer.NewVMLifecycleServer().Launch(ctx, caller.uid, caller.gid, request.Body)
	if err != nil {
		return deliverOperationError(
			ctx,
			endpoint,
			jailer.VMLaunchAction,
			jailer.WithLaunchFailureReceipt(err, result),
			deps,
		)
	}
	if err := result.Validate(request.Body); err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMLaunchAction, err, deps)
	}
	return deliverOperationSuccess(ctx, endpoint, jailer.VMLaunchAction, result, deps)
}

func handleVMStop(ctx context.Context, endpoint controlEndpoint, caller callerIdentity, deps controlDeps) error {
	deadline := boundedReadDeadline(ctx, deps.now(), requestHeaderReadTimeout)
	reader := newRequestReader(ctx, int(endpoint.Fd()), deadline, deps)
	request, err := privilegedwire.DecodeRequest[jailer.VMStopRequest](ctx, reader, jailer.VMStopAction, 0)
	if err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMStopAction, err, deps)
	}
	if err := request.Body.Validate(); err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMStopAction, err, deps)
	}
	if err := requireRequestEOF(ctx, reader); err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMStopAction, err, deps)
	}
	result, err := jailer.NewVMLifecycleServer().Stop(ctx, caller.uid, caller.gid, request.Body)
	if err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMStopAction, err, deps)
	}
	if err := result.Validate(jailer.VMCleanupRequest{VMID: request.Body.VMID}); err != nil {
		return deliverOperationError(ctx, endpoint, jailer.VMStopAction, err, deps)
	}
	return deliverOperationSuccess(ctx, endpoint, jailer.VMStopAction, result, deps)
}

// handleVMCleanup accepts a launch receipt for abort and VM selection for owner cleanup.
func handleVMCleanup(
	ctx context.Context,
	endpoint controlEndpoint,
	caller callerIdentity,
	action string,
	deps controlDeps,
) error {
	switch action {
	case jailer.VMAbortAction, jailer.VMCleanupAction:
	default:
		return deliverOperationError(ctx, endpoint, action,
			errs.New(errs.CodeInternal, "unsupported VM cleanup action"), deps)
	}
	deadline := boundedReadDeadline(ctx, deps.now(), requestHeaderReadTimeout)
	reader := newRequestReader(ctx, int(endpoint.Fd()), deadline, deps)
	server := jailer.NewVMLifecycleServer()
	if action == jailer.VMAbortAction {
		request, err := privilegedwire.DecodeRequest[jailer.VMLaunchResult](ctx, reader, action, 0)
		if err != nil {
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
		if err := requireRequestEOF(ctx, reader); err != nil {
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
		result, err := server.Abort(ctx, caller.uid, caller.gid, request.Body)
		if err != nil {
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
		if err := result.Validate(jailer.VMCleanupRequest{VMID: request.Body.VMID}); err != nil {
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
		return deliverOperationSuccess(ctx, endpoint, action, result, deps)
	}
	request, err := privilegedwire.DecodeRequest[jailer.VMCleanupRequest](ctx, reader, action, 0)
	if err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := request.Body.Validate(); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := requireRequestEOF(ctx, reader); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	result, err := server.Cleanup(ctx, caller.uid, caller.gid, request.Body)
	if err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := result.Validate(request.Body); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	return deliverOperationSuccess(ctx, endpoint, action, result, deps)
}

func handleVMRemove(ctx context.Context, endpoint controlEndpoint, caller callerIdentity, deps controlDeps) error {
	action := jailer.VMRemoveAction
	deadline := boundedReadDeadline(ctx, deps.now(), requestHeaderReadTimeout)
	reader := newRequestReader(ctx, int(endpoint.Fd()), deadline, deps)
	request, err := privilegedwire.DecodeRequest[jailer.VMRemoveRequest](ctx, reader, action, 0)
	if err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := request.Body.Validate(); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := requireRequestEOF(ctx, reader); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	result, err := jailer.NewVMLifecycleServer().Remove(ctx, caller.uid, caller.gid, request.Body)
	if err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := result.Validate(jailer.VMCleanupRequest{VMID: request.Body.VMID}); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	return deliverOperationSuccess(ctx, endpoint, action, result, deps)
}
