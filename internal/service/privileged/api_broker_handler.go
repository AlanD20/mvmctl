package privileged

import (
	"context"

	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

// The fixed dispatch switch selects readiness for a receipt or a named owner control.
func handleVMAPIBroker(
	ctx context.Context,
	endpoint controlEndpoint,
	caller callerIdentity,
	action string,
	deps controlDeps,
) error {
	switch action {
	case jailer.VMAPIReadyAction, jailer.VMPauseAction, jailer.VMResumeAction, jailer.VMStartInstanceAction:
	default:
		return deliverOperationError(ctx, endpoint, action,
			errs.New(errs.CodeInternal, "unsupported named VM API action"), deps)
	}
	deadline := boundedReadDeadline(ctx, deps.now(), requestHeaderReadTimeout)
	reader := newRequestReader(ctx, int(endpoint.Fd()), deadline, deps)
	server := jailer.NewVMAPIBrokerServer()
	if action == jailer.VMAPIReadyAction {
		request, err := privilegedwire.DecodeRequest[jailer.VMLaunchResult](ctx, reader, action, 0)
		if err != nil {
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
		if err := requireRequestEOF(ctx, reader); err != nil {
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
		result, err := server.WaitReady(ctx, caller.uid, caller.gid, request.Body)
		if err != nil {
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
		if err := result.Validate(request.Body); err != nil {
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
		return deliverOperationSuccess(ctx, endpoint, action, result, deps)
	}
	request, err := privilegedwire.DecodeRequest[jailer.VMAPIRequest](ctx, reader, action, 0)
	if err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := request.Body.Validate(); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := requireRequestEOF(ctx, reader); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	var result jailer.VMAPIResult
	switch action {
	case jailer.VMPauseAction:
		result, err = server.Pause(ctx, caller.uid, caller.gid, request.Body)
	case jailer.VMResumeAction:
		result, err = server.Resume(ctx, caller.uid, caller.gid, request.Body)
	case jailer.VMStartInstanceAction:
		result, err = server.StartInstance(ctx, caller.uid, caller.gid, request.Body)
	}
	if err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if err := result.Validate(request.Body); err != nil {
		return deliverOperationError(ctx, endpoint, action, err, deps)
	}
	if action == jailer.VMResumeAction || action == jailer.VMStartInstanceAction {
		if err := reconcileGuestControlWorker(ctx, caller.uid, caller.gid, request.Body.VMID); err != nil {
			if action == jailer.VMResumeAction {
				details := map[string]any{"vm_state": "running"}
				if cause := errs.AsDomainError(err); cause != nil {
					details["guest_control_code"] = string(cause.Code)
					details["guest_control_message"] = cause.Message
				}
				err = errs.WrapMsg(errs.CodeVMResumeGuestControlFailed,
					"VM resumed. Guest Control reconciliation failed", err,
					errs.WithEntity(result.VMID), errs.WithDetails(details))
			}
			return deliverOperationError(ctx, endpoint, action, err, deps)
		}
	}
	return deliverOperationSuccess(ctx, endpoint, action, result, deps)
}
