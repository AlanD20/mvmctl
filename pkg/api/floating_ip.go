package api

import (
	"context"
	"strings"

	"mvmctl/internal/core/network"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	networkservice "mvmctl/internal/service/network"
	"mvmctl/pkg/api/inputs"
)

// FloatingIPAPI exposes root-backed resource management separately from VM lifecycle commands.
type FloatingIPAPI interface {
	FloatingIPDelegationAPI
	FloatingIPOwnershipAPI
	FloatingIPCreate(context.Context, inputs.FloatingIPCreateInput) (*model.FloatingIPItem, error)
	FloatingIPList(context.Context, inputs.FloatingIPNetworkInput) ([]*model.FloatingIPItem, error)
	FloatingIPGet(context.Context, inputs.FloatingIPInput) (*model.FloatingIPItem, error)
	FloatingIPInspect(context.Context, inputs.FloatingIPInput) (*model.FloatingIPItem, error)
	FloatingIPRemove(context.Context, inputs.FloatingIPInput) (*model.FloatingIPItem, error)
}

func (op *Operation) FloatingIPCreate(
	ctx context.Context,
	input inputs.FloatingIPCreateInput,
) (*model.FloatingIPItem, error) {
	item, err := input.Resolve(ctx, op.Repos.Network)
	if err != nil {
		return nil, err
	}
	id := strings.ReplaceAll(crypto.UUIDV4(), "-", "")
	created, err := op.Services.Network.CreateFloatingIP(ctx, id, item.ID, input.Name, input.IPv4)
	if err != nil {
		return nil, err
	}
	op.AuditLog.LogOperation(
		"floating_ip.create",
		map[string]any{"id": created.ID, "network_id": created.NetworkID, "ipv4": created.IPv4},
		"",
	)
	return created, nil
}

func (op *Operation) FloatingIPList(
	ctx context.Context,
	input inputs.FloatingIPNetworkInput,
) ([]*model.FloatingIPItem, error) {
	item, err := input.Resolve(ctx, op.Repos.Network)
	if err != nil {
		return nil, err
	}
	return op.Services.Network.ListFloatingIPs(ctx, item.ID)
}

func (op *Operation) FloatingIPGet(ctx context.Context, input inputs.FloatingIPInput) (*model.FloatingIPItem, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	networkID, err := op.floatingIPInputNetworkID(ctx, input.Network, input.ExactNetworkID)
	if err != nil {
		return nil, err
	}
	if input.ExactResourceID != "" {
		return op.inspectFloatingIPID(ctx, networkID, string(input.ExactResourceID))
	}
	return network.NewFloatingIPResolver(op.floatingIPAuthority).Resolve(ctx, networkID, input.Identifier)
}

func (op *Operation) FloatingIPRemove(
	ctx context.Context,
	input inputs.FloatingIPInput,
) (*model.FloatingIPItem, error) {
	if err := input.Validate(); err != nil {
		return nil, err
	}
	networkID, err := op.floatingIPInputNetworkID(ctx, input.Network, input.ExactNetworkID)
	if err != nil {
		return nil, err
	}
	var item *model.FloatingIPItem
	if input.ExactResourceID != "" {
		item, err = op.inspectFloatingIPID(ctx, networkID, string(input.ExactResourceID))
	} else {
		item, err = op.resolveFloatingIPMutation(ctx, networkID, input.Identifier)
	}
	if err != nil {
		return nil, err
	}
	removed, err := op.floatingIPAuthority.RemoveFloatingIP(ctx, item)
	if err != nil {
		return nil, err
	}
	op.AuditLog.LogOperation(
		"floating_ip.remove",
		map[string]any{"id": removed.ID, "network_id": removed.NetworkID, "generation": removed.Generation},
		"",
	)
	return removed, nil
}

func (op *Operation) resolveFloatingIPMutation(
	ctx context.Context,
	networkID, selector string,
) (*model.FloatingIPItem, error) {
	request := networkservice.FloatingIPGetRequest{ID: selector, NetworkID: networkID}
	if request.Validate() == nil {
		// Exact inspection includes retirement records and keeps a same-name live resource out of this retry.
		return op.inspectFloatingIPID(ctx, networkID, selector)
	}
	return network.NewFloatingIPResolver(op.floatingIPAuthority).Resolve(ctx, networkID, selector)
}

func (op *Operation) inspectFloatingIPID(
	ctx context.Context, networkID, resourceID string,
) (*model.FloatingIPItem, error) {
	return op.floatingIPAuthority.InspectFloatingIP(ctx, &model.FloatingIPItem{ID: resourceID, NetworkID: networkID})
}

func (op *Operation) floatingIPInputNetworkID(
	ctx context.Context, selector string, exactID inputs.ExactResourceID,
) (string, error) {
	if exactID != "" {
		return string(exactID), nil
	}
	item, err := (inputs.FloatingIPNetworkInput{Network: selector}).Resolve(ctx, op.Repos.Network)
	if err != nil {
		return "", err
	}
	return item.ID, nil
}
