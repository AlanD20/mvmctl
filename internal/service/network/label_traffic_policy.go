package network

import (
	"context"
	"os"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/firewall"
)

const (
	LabelTrafficPolicyApplyAction      = "traffic-policy-label-apply"
	LabelTrafficPolicyRemoveAction     = "traffic-policy-label-remove"
	LabelTrafficPolicyRemoveByIDAction = "traffic-policy-label-remove-by-id"
	LabelTrafficPolicyListAction       = firewall.LabelTrafficPolicyListAction
)

// LabelTrafficPolicyRequest accepts selectors and immutable VM identities.
type LabelTrafficPolicyRequest struct {
	Source      firewall.VMPolicyEndpoint `json:"source"`
	Destination firewall.VMPolicyEndpoint `json:"destination"`
	Protocol    model.TrafficProtocol     `json:"protocol"`
	PortStart   uint16                    `json:"port_start"`
	PortEnd     uint16                    `json:"port_end"`
	ClaimID     string                    `json:"claim_id,omitempty"`
	Incarnation string                    `json:"incarnation,omitempty"`
}

func (request LabelTrafficPolicyRequest) Validate() error {
	if (request.ClaimID != "" && !policyOwnershipToken.MatchString(request.ClaimID)) ||
		(request.Incarnation != "" && !policyOwnershipToken.MatchString(request.Incarnation)) {
		return networkAuthorityValidationError("invalid label traffic policy ownership tokens")
	}
	if request.Source.VMID != "" && request.Destination.VMID != "" {
		return networkAuthorityValidationError("traffic policy requires at least one label selector")
	}
	for _, endpoint := range []firewall.VMPolicyEndpoint{request.Source, request.Destination} {
		if endpoint.VMID == "" {
			if err := endpoint.Labels.Validate(); err != nil {
				return err
			}
		} else if endpoint.Labels != nil || !vmIDPattern.MatchString(endpoint.VMID) {
			return networkAuthorityValidationError("exact traffic endpoint requires a canonical VM ID")
		}
	}
	return validateTrafficPolicyPorts(request.Protocol, request.PortStart, request.PortEnd)
}

func (request LabelTrafficPolicyRequest) policyID(ownerUID uint32) (string, error) {
	return firewall.LabelTrafficPolicyID(
		ownerUID, request.Source, request.Destination, trafficFirewallProtocol(request.Protocol), request.ports(),
	)
}

func (request LabelTrafficPolicyRequest) ports() firewall.PortInterval {
	return firewall.PortInterval{First: request.PortStart, Last: request.PortEnd}
}

func (client *TrafficPolicyClient) ApplyLabelTrafficPolicy(
	ctx context.Context, request LabelTrafficPolicyRequest,
) (TrafficPolicyMutationResult, error) {
	if err := request.Validate(); err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	id, err := request.policyID(uint32(os.Getuid()))
	if err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	return exchangeTrafficPolicy(ctx, client, LabelTrafficPolicyApplyAction, request, id)
}

func (client *TrafficPolicyClient) RemoveLabelTrafficPolicy(
	ctx context.Context, request LabelTrafficPolicyRequest,
) (TrafficPolicyMutationResult, error) {
	if err := request.Validate(); err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	id, err := request.policyID(uint32(os.Getuid()))
	if err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	return exchangeTrafficPolicy(ctx, client, LabelTrafficPolicyRemoveAction, request, id)
}

func (server *TrafficPolicyServer) ApplyLabelTrafficPolicy(
	ctx context.Context, ownerUID uint32, request LabelTrafficPolicyRequest,
) (TrafficPolicyMutationResult, error) {
	if err := request.Validate(); err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	policy, receipt, err := firewall.EnsureLabelTrafficPolicy(
		ctx, ownerUID, request.Source, request.Destination, trafficFirewallProtocol(request.Protocol), request.ports(),
		request.ClaimID, request.Incarnation,
	)
	if err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	return TrafficPolicyMutationResult{
		PolicyID: policy.ID, ClaimID: receipt.ClaimID, Incarnation: receipt.Incarnation, WasCreated: receipt.WasCreated,
	}, nil
}

func (server *TrafficPolicyServer) RemoveLabelTrafficPolicy(
	ctx context.Context, ownerUID uint32, request LabelTrafficPolicyRequest,
) (TrafficPolicyMutationResult, error) {
	if err := request.Validate(); err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	id, err := request.policyID(ownerUID)
	if err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	if err := firewall.RemoveLabelTrafficPolicy(ctx, ownerUID, id, request.ClaimID, request.Incarnation); err != nil {
		return TrafficPolicyMutationResult{}, err
	}
	return TrafficPolicyMutationResult{PolicyID: id}, nil
}

func (client *TrafficPolicyClient) SelectLabelTrafficPolicy(
	ctx context.Context, request firewall.PolicyRemovalRequest,
) (firewall.PolicyRemovalResult, error) {
	if err := request.Validate(); err != nil {
		return firewall.PolicyRemovalResult{}, err
	}
	result, err := exchangeTrafficPolicyFrame[firewall.PolicyRemovalResult](
		ctx, client, LabelTrafficPolicyRemoveByIDAction, request,
	)
	if err != nil {
		return firewall.PolicyRemovalResult{}, err
	}
	if err := result.Validate(request); err != nil {
		return firewall.PolicyRemovalResult{}, trafficPolicyResponseError(true, err)
	}
	return result, nil
}

type LabelTrafficPolicyListRequest = firewall.PolicyInventoryRequest

type LabelTrafficPolicyListResult = firewall.PolicyInventoryPage[firewall.LabelTrafficPolicy]

func (client *TrafficPolicyClient) ListLabelTrafficPolicies(
	ctx context.Context,
) ([]firewall.LabelTrafficPolicy, error) {
	return firewall.ReadPolicyInventory(ctx, uint32(os.Getuid()),
		func(ctx context.Context, request LabelTrafficPolicyListRequest) (LabelTrafficPolicyListResult, error) {
			return exchangeTrafficPolicyFrame[LabelTrafficPolicyListResult](
				ctx,
				client,
				LabelTrafficPolicyListAction,
				request,
			)
		})
}

func (server *TrafficPolicyServer) ListLabelTrafficPolicies(
	ctx context.Context, ownerUID uint32, request LabelTrafficPolicyListRequest,
) (LabelTrafficPolicyListResult, error) {
	return firewall.ListLabelTrafficPolicies(ctx, ownerUID, request)
}
