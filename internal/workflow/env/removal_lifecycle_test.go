package env

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func TestExplicitRemovalKeepsEndpointWhenPolicyThroughRetainedStepFails(t *testing.T) {
	path := writeApplySpec(t, `version: "1"
vm:
  source:
    name: source
ready:
  gate:
    target: "@vm:source"
    cmd: "true"
    depends_on:
      - "@vm:source"
  cleanup:
    target: "@vm:source"
    cmd: "true"
    depends_on:
      - "@traffic_policy:grant"
    removes:
      - "@vm:source"
      - "@traffic_policy:grant"
traffic_policy:
  grant:
    source_vm: "@vm:source"
    destination_host: true
    protocol: tcp
    port: "5432"
    depends_on:
      - "@ready:gate"
`)
	t.Cleanup(func() { cleanupState(t, path) })
	op := &testutil.MockOperation{}
	vm := &model.VMItem{ID: "0123456789abcdef0123456789abcdef", Name: "source"}
	op.VMCreateFunc = func(context.Context, inputs.VMCreateInput, event.OnProgressCallback) ([]*model.VMItem, error) {
		return []*model.VMItem{vm}, nil
	}
	op.VMGetFunc = func(_ context.Context, input inputs.VMInput) (*model.VMItem, error) {
		if string(input.ExactID) == vm.ID {
			return vm, nil
		}
		return nil, nil
	}
	op.ExecReadyFunc = func(context.Context, inputs.ReadyInput) (*results.ExecResult, error) {
		return &results.ExecResult{}, nil
	}
	op.VMToHostTrafficPolicyEnsureFunc = func(context.Context, inputs.VMToHostTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput) (*results.EnvironmentPolicyReceipt, error) {
		return &results.EnvironmentPolicyReceipt{PolicyID: "grant", Incarnation: "current", WasCreated: true}, nil
	}
	policyErr := errors.New("policy cleanup has not completed")
	op.VMToHostTrafficPolicyRemoveOwnedFunc = func(context.Context, inputs.VMToHostTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput) error {
		return policyErr
	}
	var endpointRemoved atomic.Bool
	op.VMRemoveFunc = func(context.Context, inputs.VMInput) *errs.BatchResult {
		endpointRemoved.Store(true)
		return &errs.BatchResult{Items: []errs.OperationResult{{Status: "success"}}}
	}
	require.ErrorIs(t, Apply(t.Context(), op, path, nil, nil), policyErr)
	require.False(t, endpointRemoved.Load())
	require.Len(t, readStateFile(t, path).Resources, 4)
}
