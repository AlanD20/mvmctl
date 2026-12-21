package jailer

import (
	"bytes"
	"context"
	"errors"

	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/internal/lib/system"
)

// RuntimeOwnerInventoryClient requests one complete inventory through the fixed privileged transport.
type RuntimeOwnerInventoryClient struct {
	transport system.PrivilegedControlTransport
}

// NewRuntimeOwnerInventoryClient binds caller-owned inventory discovery to the system transport.
func NewRuntimeOwnerInventoryClient() *RuntimeOwnerInventoryClient {
	return &RuntimeOwnerInventoryClient{transport: system.PrivilegedControlTransport{}}
}

// Observe returns the complete, ordered set of caller-owned running VM IDs or an error.
// A continuation is valid only while complete observations have the same running membership.
func (client *RuntimeOwnerInventoryClient) Observe(ctx context.Context) ([]string, error) {
	if ctx == nil {
		return nil, instanceValidationError("runtime owner inventory context is required")
	}
	if client == nil {
		return nil, runtimeStatusUnavailableError("", "runtime inventory client is inactive", nil)
	}
	return readRuntimeOwnerInventory(ctx, client.observePage)
}

func readRuntimeOwnerInventory(
	ctx context.Context,
	observePage func(context.Context, RuntimeOwnerInventoryRequest) (RuntimeOwnerInventoryResult, error),
) ([]string, error) {
	running := make([]string, 0)
	request := RuntimeOwnerInventoryRequest{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, runtimeStatusUnavailableError("", "runtime inventory context ended", err)
		}
		page, err := observePage(ctx, request)
		if err != nil {
			return nil, err
		}
		if err := page.Validate(request); err != nil {
			return nil, err
		}
		running = append(running, page.VMIDs...)
		if !page.More {
			if runtimeOwnerInventoryDigest(running) != page.Digest {
				return nil, runtimeStatusUnavailableError("", "runtime owner inventory response is incomplete", nil)
			}
			return running, nil
		}
		request = RuntimeOwnerInventoryRequest{AfterVMID: page.VMIDs[len(page.VMIDs)-1], Digest: page.Digest}
	}
}

func (client *RuntimeOwnerInventoryClient) observePage(
	ctx context.Context, pageRequest RuntimeOwnerInventoryRequest,
) (RuntimeOwnerInventoryResult, error) {
	var frame bytes.Buffer
	if err := privilegedwire.EncodeRequest(ctx, &frame, RuntimeOwnerInventoryAction,
		pageRequest, 0); err != nil {
		return RuntimeOwnerInventoryResult{}, err
	}
	request, err := system.NewPrivilegedControlRequest(RuntimeOwnerInventoryAction, frame.Bytes(), 0, nil)
	if err != nil {
		return RuntimeOwnerInventoryResult{}, err
	}
	outcome := client.transport.Exchange(ctx, request)
	if !outcome.ProcessStarted() || !outcome.ResponseEOF() {
		return RuntimeOwnerInventoryResult{}, runtimeStatusUnavailableError(
			"", "runtime inventory response did not reach authoritative EOF", outcome.Diagnostic())
	}
	response, err := privilegedwire.DecodeResponse[RuntimeOwnerInventoryResult](
		context.WithoutCancel(ctx), bytes.NewReader(outcome.Response()), RuntimeOwnerInventoryAction)
	if err != nil {
		return RuntimeOwnerInventoryResult{}, runtimeStatusUnavailableError(
			"", "runtime inventory response is not authoritative", errors.Join(err, outcome.Diagnostic()))
	}
	if err := response.OperationError(); err != nil {
		return RuntimeOwnerInventoryResult{}, err
	}
	return response.Result(), nil
}
