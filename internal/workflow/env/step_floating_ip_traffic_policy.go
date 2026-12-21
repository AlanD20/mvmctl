package env

import (
	"context"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func (s *TrafficPolicyStep) resolveFloatingIPDestination(ctx context.Context, state *workflow.SharedState,
	output *TrafficPolicyState) error {
	network, err := getPolicyNetwork(ctx, s.op, state, s.input.DestinationNetwork)
	if err != nil {
		return err
	}
	if network == nil {
		return resourceIdentityMismatch(s.Name())
	}
	item, err := getPolicyFloatingIP(ctx, s.op, state, network.ID, s.input.DestinationFloatingIP)
	if err != nil {
		return err
	}
	if item == nil || item.Retired {
		return resourceIdentityMismatch(s.Name())
	}
	output.DestinationNetworkID, output.DestinationFloatingIPID = item.NetworkID, item.ID
	return nil
}

func getPolicyFloatingIP(
	ctx context.Context, op api.FloatingIPAPI, state *workflow.SharedState, networkID, value string,
) (*model.FloatingIPItem, error) {
	id, err := exactReference(state, value, "floating_ip")
	if err != nil {
		return nil, err
	}
	input := inputs.FloatingIPInput{ExactNetworkID: inputs.ExactResourceID(networkID), ExactResourceID: id}
	if id == "" {
		input.Identifier = value
	}
	item, err := op.FloatingIPGet(ctx, input)
	if err == nil && item != nil && (item.NetworkID != networkID || (id != "" && item.ID != string(id))) {
		return nil, errs.New(errs.CodePolicyEndpointInvalid, "floating IP differs from the selected policy endpoint")
	}
	return item, err
}

func (output *TrafficPolicyState) vmFloatingIPInput() inputs.VMToFloatingIPTrafficPolicyCreateInput {
	return inputs.VMToFloatingIPTrafficPolicyCreateInput{SourceVM: output.SourceVMID,
		DestinationFloatingIP: output.DestinationFloatingIPID, DestinationNetwork: output.DestinationNetworkID,
		Protocol: output.Protocol, DestinationPort: output.Port}
}

func (output *TrafficPolicyState) networkFloatingIPInput() inputs.NetworkToFloatingIPTrafficPolicyCreateInput {
	return inputs.NetworkToFloatingIPTrafficPolicyCreateInput{SourceNetwork: output.SourceNetworkID,
		DestinationFloatingIP: output.DestinationFloatingIPID, DestinationNetwork: output.DestinationNetworkID,
		Protocol: output.Protocol, DestinationPort: output.Port}
}

func validateFloatingIPTrafficDeclaration(input trafficPolicyDeclaration) error {
	if input.SourceNetwork != "" {
		return (&inputs.NetworkToFloatingIPTrafficPolicyCreateInput{SourceNetwork: input.SourceNetwork,
			DestinationFloatingIP: input.DestinationFloatingIP, DestinationNetwork: input.DestinationNetwork,
			Protocol: input.Protocol, DestinationPort: input.Port}).Validate()
	}
	return (&inputs.VMToFloatingIPTrafficPolicyCreateInput{SourceVM: input.SourceVM,
		DestinationFloatingIP: input.DestinationFloatingIP, DestinationNetwork: input.DestinationNetwork,
		Protocol: input.Protocol, DestinationPort: input.Port}).Validate()
}

func (s *TrafficPolicyStep) ensureFloatingIPPolicy(ctx context.Context,
	output *TrafficPolicyState) (*results.EnvironmentPolicyReceipt, error) {
	ownership := inputs.EnvironmentPolicyOwnershipInput{ClaimID: output.ClaimID, Incarnation: output.Incarnation}
	if output.SourceNetworkID != "" {
		return s.op.NetworkToFloatingIPTrafficPolicyEnsure(ctx, output.networkFloatingIPInput(), ownership)
	}
	return s.op.VMToFloatingIPTrafficPolicyEnsure(ctx, output.vmFloatingIPInput(), ownership)
}

func (s *TrafficPolicyStep) removeOwnedFloatingIPPolicy(ctx context.Context, output *TrafficPolicyState) error {
	ownership := inputs.EnvironmentPolicyOwnershipInput{ClaimID: output.ClaimID, Incarnation: output.Incarnation}
	if output.SourceNetworkID != "" {
		return s.op.NetworkToFloatingIPTrafficPolicyRemoveOwned(ctx, output.networkFloatingIPInput(), ownership)
	}
	return s.op.VMToFloatingIPTrafficPolicyRemoveOwned(ctx, output.vmFloatingIPInput(), ownership)
}

func (s *TrafficPolicyStep) inspectExistingFloatingIPPolicy(ctx context.Context, output *TrafficPolicyState,
	protocol model.TrafficProtocol, first, last int) error {
	if output.SourceNetworkID != "" {
		item, err := s.op.NetworkToFloatingIPTrafficPolicyInspect(ctx,
			inputs.NetworkToFloatingIPTrafficPolicyInput{Identifiers: []string{s.input.Existing}})
		if err != nil {
			return err
		}
		if item == nil || item.ID != s.input.Existing || item.SourceNetworkID != output.SourceNetworkID ||
			item.DestinationFloatingIPID != output.DestinationFloatingIPID || item.DestinationNetworkID != output.DestinationNetworkID ||
			item.Protocol != protocol ||
			item.DestinationPortStart != first || item.DestinationPortEnd != last {
			return resourceIdentityMismatch(s.Name())
		}
		return nil
	}
	item, err := s.op.VMToFloatingIPTrafficPolicyInspect(ctx,
		inputs.VMToFloatingIPTrafficPolicyInput{Identifiers: []string{s.input.Existing}})
	if err != nil {
		return err
	}
	if item == nil || item.ID != s.input.Existing || item.SourceVMID != output.SourceVMID ||
		item.DestinationFloatingIPID != output.DestinationFloatingIPID || item.DestinationNetworkID != output.DestinationNetworkID ||
		item.Protocol != protocol ||
		item.DestinationPortStart != first || item.DestinationPortEnd != last {
		return resourceIdentityMismatch(s.Name())
	}
	return nil
}
