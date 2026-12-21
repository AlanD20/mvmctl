package network

import (
	"context"
	"fmt"
	"log/slog"

	"mvmctl/internal/lib/model"
	networkservice "mvmctl/internal/service/network"
	"mvmctl/pkg/errs"
)

// CreateFloatingIP reserves root authority before returning an operator-visible projection.
func (service *Service) CreateFloatingIP(
	ctx context.Context,
	id, networkID, name, address string,
) (*model.FloatingIPItem, error) {
	result, err := service.floating.CreateFloatingIP(ctx, networkservice.FloatingIPCreateRequest{
		ID: id, NetworkID: networkID, Name: name, IPv4: address,
	})
	if err != nil {
		slog.Error("failed to reserve floating IP", "network_id", networkID, "error", err)
		return nil, err
	}
	return floatingIPProjection(result), nil
}

// ListFloatingIPs follows bounded root inventory pages. Root data remains the authority.
func (service *Service) ListFloatingIPs(ctx context.Context, networkID string) ([]*model.FloatingIPItem, error) {
	items := make([]*model.FloatingIPItem, 0)
	request := networkservice.FloatingIPListRequest{NetworkID: networkID}
	names := make(map[string]struct{})
	addresses := make(map[string]struct{})
	for {
		page, err := service.floating.ListFloatingIPs(ctx, request)
		if err != nil {
			slog.Error("failed to read floating-IP inventory", "network_id", networkID, "error", err)
			return nil, err
		}
		for _, item := range page.Items {
			_, duplicateName := names[item.Name]
			_, duplicateAddress := addresses[item.IPv4]
			if duplicateName || duplicateAddress {
				err := errs.New(
					errs.CodeNetworkError,
					"floating-IP inventory changed during pagination; retry listing",
				)
				slog.Error("floating-IP inventory changed during pagination", "network_id", networkID, "error", err)
				return nil, err
			}
			names[item.Name], addresses[item.IPv4] = struct{}{}, struct{}{}
			items = append(items, floatingIPProjection(item))
		}
		if page.NextID == "" {
			return items, nil
		}
		request.AfterID = page.NextID
	}
}

// GetFloatingIPPolicyDestination resolves the exact live reservation named by a local policy.
func (service *Service) GetFloatingIPPolicyDestination(ctx context.Context, id string) (*model.FloatingIPItem, error) {
	result, err := service.floating.GetFloatingIPPolicyDestination(
		ctx,
		networkservice.FloatingIPPolicyDestinationRequest{
			ID: id,
		},
	)
	if err != nil {
		slog.Error("failed to read floating-IP policy destination", "id", id, "error", err)
		return nil, err
	}
	return floatingIPProjection(result), nil
}

// HasFloatingIPs reads only the first root inventory page when deciding whether a network is unused.
func (service *Service) HasFloatingIPs(ctx context.Context, networkID string) (bool, error) {
	page, err := service.floating.ListFloatingIPs(ctx, networkservice.FloatingIPListRequest{NetworkID: networkID})
	if err != nil {
		slog.Error("failed to inspect floating-IP references", "network_id", networkID, "error", err)
		return false, err
	}
	return len(page.Items) != 0, nil
}

// invalidateRetiredFloatingIPs uses only exact root-observed tombstones to repair local policy projection.
func (service *Service) invalidateRetiredFloatingIPs(ctx context.Context, networkID string) error {
	request := networkservice.FloatingIPListRequest{NetworkID: networkID, Retired: true}
	for {
		page, err := service.floating.ListFloatingIPs(ctx, request)
		if err != nil {
			return err
		}
		for _, record := range page.Items {
			if err := service.trafficRepo.InvalidateByFloatingIP(ctx, record.ID); err != nil {
				return err
			}
		}
		if page.NextID == "" {
			return nil
		}
		request.AfterID = page.NextID
	}
}

// RemoveFloatingIP retires the exact generation the caller observed.
func (service *Service) RemoveFloatingIP(
	ctx context.Context,
	item *model.FloatingIPItem,
) (*model.FloatingIPItem, error) {
	result, err := service.floating.RemoveFloatingIP(ctx, networkservice.FloatingIPRemoveRequest{
		ID: item.ID, NetworkID: item.NetworkID, ExpectedGeneration: item.Generation,
	})
	if err != nil {
		slog.Error("failed to retire floating IP", "id", item.ID, "network_id", item.NetworkID, "error", err)
		return nil, err
	}
	if err := service.trafficRepo.InvalidateByFloatingIP(ctx, item.ID); err != nil {
		slog.Error("failed to clean up retired floating-IP projections", "id", item.ID, "error", err)
		return nil, errs.WrapMsg(
			errs.CodeDatabaseError,
			fmt.Sprintf(
				"floating IP retirement committed and local policy cleanup failed. Retry removal using full ID %s",
				item.ID,
			),
			err,
			errs.WithDetails(map[string]any{
				"id": item.ID, "network_id": item.NetworkID, "generation": result.Generation,
				"root_resource_retired": true, "projection_failed": true,
			}),
		)
	}
	return floatingIPProjection(result), nil
}

func floatingIPProjection(result networkservice.FloatingIPResult) *model.FloatingIPItem {
	return &model.FloatingIPItem{
		ID: result.ID, NetworkID: result.NetworkID, Name: result.Name, IPv4: result.IPv4,
		Generation: result.Generation, Retired: result.Retired,
		Phase: result.Phase, OwnerVMID: result.OwnerVMID, OwnerOrigin: result.OwnerOrigin, Lifetime: result.Lifetime,
		OwnerBootID: result.OwnerBootID, OwnerLaunchGeneration: result.OwnerLaunchGeneration,
		AuthorityState: result.AuthorityState, LeaseRemainingMillis: result.LeaseRemainingMillis, AliasSynchronization: result.AliasSynchronization,
	}
}
