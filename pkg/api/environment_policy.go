package api

import (
	"context"
	"os"
	"time"

	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/firewall"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

// EnvironmentPolicyAPI provides atomic receipt-based ownership for workflow policy steps.
// Concrete endpoints must be full resource IDs selected by the workflow.
type EnvironmentPolicyAPI interface {
	LabelTrafficPolicyEnsure(context.Context, inputs.LabelTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput) (*results.EnvironmentPolicyReceipt, error)
	LabelTrafficPolicyRemoveOwned(context.Context, inputs.LabelTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput) error

	VMToFloatingIPTrafficPolicyEnsure(
		context.Context,
		inputs.VMToFloatingIPTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) (*results.EnvironmentPolicyReceipt, error)
	VMToFloatingIPTrafficPolicyRemoveOwned(
		context.Context,
		inputs.VMToFloatingIPTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) error
	NetworkToFloatingIPTrafficPolicyEnsure(
		context.Context,
		inputs.NetworkToFloatingIPTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) (*results.EnvironmentPolicyReceipt, error)
	NetworkToFloatingIPTrafficPolicyRemoveOwned(
		context.Context,
		inputs.NetworkToFloatingIPTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) error
	VMToHostTrafficPolicyEnsure(
		context.Context,
		inputs.VMToHostTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) (*results.EnvironmentPolicyReceipt, error)
	VMToHostTrafficPolicyRemoveOwned(
		context.Context,
		inputs.VMToHostTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) error

	NetworkToHostTrafficPolicyEnsure(
		context.Context,
		inputs.NetworkToHostTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) (*results.EnvironmentPolicyReceipt, error)
	NetworkToHostTrafficPolicyRemoveOwned(
		context.Context,
		inputs.NetworkToHostTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) error
	NetworkToVMTrafficPolicyEnsure(
		context.Context,
		inputs.NetworkToVMTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) (*results.EnvironmentPolicyReceipt, error)
	NetworkToVMTrafficPolicyRemoveOwned(
		context.Context,
		inputs.NetworkToVMTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) error
	VMToVMTrafficPolicyEnsure(
		context.Context,
		inputs.VMToVMTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) (*results.EnvironmentPolicyReceipt, error)
	VMToVMTrafficPolicyRemoveOwned(
		context.Context,
		inputs.VMToVMTrafficPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) error
	ExecPolicyEnsure(
		context.Context,
		inputs.VMToVMExecPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) (*results.EnvironmentPolicyReceipt, error)
	ExecPolicyRemoveOwned(
		context.Context,
		inputs.VMToVMExecPolicyCreateInput,
		inputs.EnvironmentPolicyOwnershipInput,
	) error
}

// NetworkToVMTrafficPolicyEnsure returns ownership only after the root grant mutation is acknowledged.
func (op *Operation) NetworkToVMTrafficPolicyEnsure(
	ctx context.Context,
	input inputs.NetworkToVMTrafficPolicyCreateInput,
	ownership inputs.EnvironmentPolicyOwnershipInput,
) (*results.EnvironmentPolicyReceipt, error) {
	if err := ownership.Validate(); err != nil {
		return nil, err
	}
	intent, err := op.environmentNetworkToVMIntent(ctx, input)
	if err != nil {
		return nil, err
	}
	request := networkTrafficPolicyRequest(intent)
	request.ClaimID, request.Incarnation = ownership.ClaimID, ownership.Incarnation
	unlock, err := op.lockTrafficPolicyProjection(ctx, intent.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	root, err := op.trafficPolicyClient.ApplyNetworkTrafficPolicy(ctx, request)
	if err != nil {
		return nil, err
	}
	receipt := &results.EnvironmentPolicyReceipt{
		PolicyID:    root.PolicyID,
		Incarnation: root.Incarnation,
		WasCreated:  root.WasCreated,
	}
	intent.ClaimID, intent.Incarnation = root.ClaimID, root.Incarnation
	if err := op.Repos.TrafficPolicy.ProjectNetworkToVM(ctx, intent); err != nil {
		return receipt, trafficPolicyProjectionError(intent.ID, false, err)
	}
	op.AuditLog.LogOperation("policy.environment.ensure", map[string]any{"id": intent.ID}, "")
	return receipt, nil
}

// NetworkToVMTrafficPolicyRemoveOwned revokes only the durable workflow claim and recorded incarnation.
func (op *Operation) NetworkToVMTrafficPolicyRemoveOwned(
	ctx context.Context,
	input inputs.NetworkToVMTrafficPolicyCreateInput,
	ownership inputs.EnvironmentPolicyOwnershipInput,
) error {
	if err := ownership.Validate(); err != nil {
		return err
	}
	intent, err := op.environmentNetworkToVMIntent(ctx, input)
	if err != nil {
		return err
	}
	request := networkTrafficPolicyRequest(intent)
	request.ClaimID, request.Incarnation = ownership.ClaimID, ownership.Incarnation
	unlock, err := op.lockTrafficPolicyProjection(ctx, intent.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := op.trafficPolicyClient.RemoveNetworkTrafficPolicy(ctx, request); err != nil {
		return err
	}
	if err := op.Repos.TrafficPolicy.DeleteOwnedNetworkToVM(
		ctx,
		intent.ID,
		ownership.ClaimID,
		ownership.Incarnation,
	); err != nil {
		return trafficPolicyProjectionError(intent.ID, true, err)
	}
	op.AuditLog.LogOperation("policy.environment.remove", map[string]any{"id": intent.ID}, "")
	return nil
}

func (op *Operation) environmentNetworkToVMIntent(
	ctx context.Context,
	input inputs.NetworkToVMTrafficPolicyCreateInput,
) (*model.NetworkToVMTrafficAllowIntent, error) {
	protocol, start, end, err := input.ResolvedTraffic()
	if err != nil {
		return nil, err
	}
	source, err := op.trafficPolicyNetwork(ctx, input.SourceNetwork)
	if err != nil {
		return nil, err
	}
	destination, err := op.trafficPolicyVM(ctx, input.DestinationVM)
	if err != nil {
		return nil, err
	}
	if _, err := op.trafficPolicyNetwork(ctx, string(destination.NetworkID)); err != nil {
		return nil, err
	}
	timestamp := time.Now().UTC().Format(time.RFC3339)
	intent := &model.NetworkToVMTrafficAllowIntent{
		SourceNetworkID:      source.ID,
		DestinationVMID:      destination.ID,
		Protocol:             protocol,
		DestinationPortStart: start,
		DestinationPortEnd:   end,
		CreatedAt:            timestamp,
		UpdatedAt:            timestamp,
	}
	intent.ID = crypto.NetworkToVMTrafficPolicyDigest(*intent)
	return intent, nil
}

// VMToVMTrafficPolicyEnsure returns ownership only after the root grant mutation is acknowledged.
func (op *Operation) VMToVMTrafficPolicyEnsure(
	ctx context.Context,
	input inputs.VMToVMTrafficPolicyCreateInput,
	ownership inputs.EnvironmentPolicyOwnershipInput,
) (*results.EnvironmentPolicyReceipt, error) {
	if err := ownership.Validate(); err != nil {
		return nil, err
	}
	intent, err := op.environmentVMToVMIntent(ctx, input)
	if err != nil {
		return nil, err
	}
	request := vmTrafficPolicyRequest(intent)
	request.ClaimID, request.Incarnation = ownership.ClaimID, ownership.Incarnation
	unlock, err := op.lockTrafficPolicyProjection(ctx, intent.ID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	root, err := op.trafficPolicyClient.ApplyVMTrafficPolicy(ctx, request)
	if err != nil {
		return nil, err
	}
	receipt := &results.EnvironmentPolicyReceipt{
		PolicyID:    root.PolicyID,
		Incarnation: root.Incarnation,
		WasCreated:  root.WasCreated,
	}
	intent.ClaimID, intent.Incarnation = root.ClaimID, root.Incarnation
	if err := op.Repos.TrafficPolicy.ProjectVMToVM(ctx, intent); err != nil {
		return receipt, trafficPolicyProjectionError(intent.ID, false, err)
	}
	op.AuditLog.LogOperation("policy.environment.ensure", map[string]any{"id": intent.ID}, "")
	return receipt, nil
}

// VMToVMTrafficPolicyRemoveOwned revokes only the durable workflow claim and recorded incarnation.
func (op *Operation) VMToVMTrafficPolicyRemoveOwned(
	ctx context.Context,
	input inputs.VMToVMTrafficPolicyCreateInput,
	ownership inputs.EnvironmentPolicyOwnershipInput,
) error {
	if err := ownership.Validate(); err != nil {
		return err
	}
	intent, err := op.environmentVMToVMIntent(ctx, input)
	if err != nil {
		return err
	}
	request := vmTrafficPolicyRequest(intent)
	request.ClaimID, request.Incarnation = ownership.ClaimID, ownership.Incarnation
	unlock, err := op.lockTrafficPolicyProjection(ctx, intent.ID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := op.trafficPolicyClient.RemoveVMTrafficPolicy(ctx, request); err != nil {
		return err
	}
	if err := op.Repos.TrafficPolicy.DeleteOwnedVMToVM(
		ctx,
		intent.ID,
		ownership.ClaimID,
		ownership.Incarnation,
	); err != nil {
		return trafficPolicyProjectionError(intent.ID, true, err)
	}
	op.AuditLog.LogOperation("policy.environment.remove", map[string]any{"id": intent.ID}, "")
	return nil
}

func (op *Operation) environmentVMToVMIntent(
	ctx context.Context,
	input inputs.VMToVMTrafficPolicyCreateInput,
) (*model.VMToVMTrafficAllowIntent, error) {
	protocol, start, end, err := input.ResolvedTraffic()
	if err != nil {
		return nil, err
	}
	if input.SourceVM == input.DestinationVM {
		return nil, errs.New(errs.CodePolicyEndpointInvalid, "source and destination VM must differ")
	}
	source, err := op.trafficPolicyVM(ctx, input.SourceVM)
	if err != nil {
		return nil, err
	}
	destination, err := op.trafficPolicyVM(ctx, input.DestinationVM)
	if err != nil {
		return nil, err
	}
	if _, err := op.trafficPolicyNetwork(ctx, string(source.NetworkID)); err != nil {
		return nil, err
	}
	if _, err := op.trafficPolicyNetwork(ctx, string(destination.NetworkID)); err != nil {
		return nil, err
	}
	timestamp := time.Now().UTC().Format(time.RFC3339)
	intent := &model.VMToVMTrafficAllowIntent{
		SourceVMID:           source.ID,
		DestinationVMID:      destination.ID,
		Protocol:             protocol,
		DestinationPortStart: start,
		DestinationPortEnd:   end,
		CreatedAt:            timestamp,
		UpdatedAt:            timestamp,
	}
	intent.ID = crypto.VMToVMTrafficPolicyDigest(*intent)
	return intent, nil
}

// ExecPolicyEnsure atomically inserts or recovers the exact directional grant and claim.
func (op *Operation) ExecPolicyEnsure(
	ctx context.Context,
	input inputs.VMToVMExecPolicyCreateInput,
	ownership inputs.EnvironmentPolicyOwnershipInput,
) (*results.EnvironmentPolicyReceipt, error) {
	if err := ownership.Validate(); err != nil {
		return nil, err
	}
	request, err := op.environmentExecPolicyRequest(input)
	if err != nil {
		return nil, err
	}
	for _, endpoint := range []firewall.VMPolicyEndpoint{request.Source, request.Destination} {
		if endpoint.VMID == "" {
			continue
		}
		selection := inputs.VMInput{ExactID: inputs.ExactResourceID(endpoint.VMID)}
		if _, err := selection.ResolveOne(ctx, op.Repos.VM); err != nil {
			return nil, err
		}
	}
	request.ClaimID, request.Incarnation = ownership.ClaimID, ownership.Incarnation
	result, err := jailer.ApplyVMExecPolicy(ctx, request)
	if err != nil {
		return nil, err
	}
	op.AuditLog.LogOperation("policy.exec.environment.ensure", map[string]any{"id": result.Policy.ID}, "")
	return &results.EnvironmentPolicyReceipt{
		PolicyID: result.Policy.ID, Incarnation: result.Policy.Incarnation, WasCreated: result.WasCreated,
	}, nil
}

// ExecPolicyRemoveOwned removes only the exact directional workflow-owned grant.
func (op *Operation) ExecPolicyRemoveOwned(
	ctx context.Context,
	input inputs.VMToVMExecPolicyCreateInput,
	ownership inputs.EnvironmentPolicyOwnershipInput,
) error {
	if err := ownership.Validate(); err != nil {
		return err
	}
	request, err := op.environmentExecPolicyRequest(input)
	if err != nil {
		return err
	}
	id, err := firewall.VMExecPolicyID(uint32(os.Getuid()), request.Source, request.Destination, request.TargetUser)
	if err != nil {
		return err
	}
	if err := jailer.RemoveVMExecPolicy(ctx, jailer.VMExecPolicyRemoveRequest{
		PolicyID: id, ClaimID: ownership.ClaimID, Incarnation: ownership.Incarnation,
	}); err != nil {
		return err
	}
	op.AuditLog.LogOperation("policy.exec.environment.remove", map[string]any{"id": id}, "")
	return nil
}

func (op *Operation) environmentExecPolicyRequest(
	input inputs.VMToVMExecPolicyCreateInput,
) (jailer.VMExecPolicyApplyRequest, error) {
	if err := input.ValidateOwnedRemoval(); err != nil {
		return jailer.VMExecPolicyApplyRequest{}, err
	}
	return jailer.VMExecPolicyApplyRequest{
		CacheRoot: op.CacheDir, TargetUser: input.TargetUser,
		Source:      firewall.VMPolicyEndpoint{VMID: input.SourceVM, Labels: input.SourceLabels},
		Destination: firewall.VMPolicyEndpoint{VMID: input.DestinationVM, Labels: input.DestinationLabels},
	}, nil
}
