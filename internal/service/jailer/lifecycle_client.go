package jailer

import (
	"context"

	"mvmctl/pkg/errs"
)

// VMLifecycleClient exposes only named lifecycle operations over the authenticated receiver.
type VMLifecycleClient struct{ transport *TrustedReleaseClient }

// NewVMLifecycleClient constructs the production privileged transport.
func NewVMLifecycleClient() *VMLifecycleClient {
	return &VMLifecycleClient{transport: NewTrustedReleaseClient()}
}

// Launch returns the exact receipt when root confirms admission, including on failure.
func (client *VMLifecycleClient) Launch(ctx context.Context, request VMLaunchRequest) (VMLaunchResult, error) {
	if err := request.Validate(); err != nil {
		return VMLaunchResult{}, err
	}
	result, err := exchangeTrustedRelease(ctx, client.transport, VMLaunchAction, request, nil, 0,
		func(result VMLaunchResult) error { return result.Validate(request) })
	if err != nil {
		result = LaunchReceiptFromError(err, request.VMID)
	}
	return result, err
}

// VMLaunchUndispatched reports the transport's positive proof that the receiver
// process never started. Missing a launch receipt alone does not establish this.
func VMLaunchUndispatched(err error) bool {
	failure := errs.AsDomainError(err)
	if failure == nil || failure.Code != errs.CodeProcessError {
		return false
	}
	started, hasStarted := failure.Details["process_started"].(bool)
	unknown, hasUnknown := failure.Details["outcome_unknown"].(bool)
	return hasStarted && !started && hasUnknown && !unknown
}

// Abort terminates only processes admitted from the exact root-owned instance authority.
func (client *VMLifecycleClient) Abort(ctx context.Context, request VMLaunchResult) (VMCleanupResult, error) {
	if err := request.validateVM(request.VMID); err != nil {
		return VMCleanupResult{}, err
	}
	return exchangeTrustedRelease(ctx, client.transport, VMAbortAction, request, nil, 0,
		func(result VMCleanupResult) error { return result.Validate(VMCleanupRequest{VMID: request.VMID}) })
}

// Cleanup recovers and completes the fixed cleanup transaction for one owner-bound VM.
func (client *VMLifecycleClient) Cleanup(ctx context.Context, request VMCleanupRequest) (VMCleanupResult, error) {
	if err := request.Validate(); err != nil {
		return VMCleanupResult{}, err
	}
	return exchangeTrustedRelease(ctx, client.transport, VMCleanupAction, request, nil, 0,
		func(result VMCleanupResult) error { return result.Validate(request) })
}

// Remove also invalidates persistent root-owned endpoint reservations and traffic grants.
func (client *VMLifecycleClient) Remove(ctx context.Context, request VMRemoveRequest) (VMCleanupResult, error) {
	if err := request.Validate(); err != nil {
		return VMCleanupResult{}, err
	}
	return exchangeTrustedRelease(ctx, client.transport, VMRemoveAction, request, nil, 0,
		func(result VMCleanupResult) error { return result.Validate(VMCleanupRequest{VMID: request.VMID}) })
}
