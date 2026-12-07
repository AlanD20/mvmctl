package network

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"

	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
	networkservice "mvmctl/internal/service/network"
	"mvmctl/pkg/errs"
)

// Service coordinates logical network projections with the root-owned managed-network service.
type Service struct {
	repo        Repository
	trafficRepo TrafficPolicyRepository
	managed     managedNetworkClient
	floating    *networkservice.FloatingIPClient
}

type managedNetworkClient interface {
	CreateManagedNetwork(
		context.Context, networkservice.ManagedNetworkCreateRequest,
	) (networkservice.ManagedNetworkResult, error)
	RemoveManagedNetwork(
		context.Context, networkservice.ManagedNetworkRemoveRequest,
	) (networkservice.ManagedNetworkRemovalResult, error)
}

// NewService binds desired-state repositories to the fixed privileged network client.
func NewService(
	repo Repository,
	trafficRepo TrafficPolicyRepository,
) *Service {
	return &Service{
		repo:        repo,
		trafficRepo: trafficRepo,
		managed:     networkservice.NewManagedNetworkClient(),
		floating:    networkservice.NewFloatingIPClient(),
	}
}

// EnsureManagedNetwork applies canonical intent and updates observed state only after root acknowledgement.
func (service *Service) EnsureManagedNetwork(ctx context.Context, network *model.NetworkItem) error {
	_, err := service.EnsureManagedNetworkWithResult(ctx, network)
	return err
}

// EnsureManagedNetworkWithResult retains the root acknowledgement across a local projection failure.
func (service *Service) EnsureManagedNetworkWithResult(
	ctx context.Context, network *model.NetworkItem,
) (networkservice.ManagedNetworkResult, error) {
	expected := *network
	if err := service.repo.RequireManagedNetworkAvailable(ctx, expected.ID); err != nil {
		return networkservice.ManagedNetworkResult{}, err
	}
	result, err := service.managed.CreateManagedNetwork(ctx, networkservice.ManagedNetworkCreateRequest{
		NetworkID: expected.ID, Prefix: expected.Subnet, Gateway: expected.IPv4Gateway, NAT: expected.NATEnabled,
		Uplink: expected.NATUplink, UplinkGateway: expected.NATUplinkGateway,
	})
	if err != nil {
		slog.Error("failed to configure root-owned managed network", "network_id", expected.ID, "error", err)
		return result, err
	}
	current, err := service.repo.ProjectManagedNetworkReady(ctx, &expected, result.Bridge)
	if err != nil {
		slog.Error("failed to project configured managed network", "network_id", expected.ID, "error", err)
		return result, errs.WrapMsg(
			errs.CodeDatabaseError,
			"root network is configured but local projection failed; retry network sync",
			err,
			errs.WithDetails(map[string]any{"network_id": expected.ID, "root_applied": true}),
		)
	}
	if current == nil {
		return result, errs.New(
			errs.CodeNetworkCreateFailed,
			"root acknowledged network readiness but local network intent changed or retirement began",
			errs.WithClass(errs.ClassConflict),
			errs.WithDetails(map[string]any{"network_id": expected.ID, "root_applied": true}),
		)
	}
	current.Leases, current.VMs, current.Snapshots = network.Leases, network.VMs, network.Snapshots
	*network = *current
	return result, nil
}

// ListAll reads desired networks and optionally observes interface presence without granting mutation authority.
func (service *Service) ListAll(ctx context.Context, verify bool) ([]*model.NetworkItem, error) {
	networks, err := service.repo.ListAll(ctx)
	if err != nil || !verify {
		return networks, err
	}
	if err := ctx.Err(); err != nil {
		return nil, errs.Wrap(errs.CodeNetworkError, err)
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeNetworkError, "observe local network interfaces", err)
	}
	byName := make(map[string]net.Interface, len(interfaces))
	for _, iface := range interfaces {
		byName[iface.Name] = iface
	}
	for _, network := range networks {
		iface, present := byName[network.Bridge]
		network.BridgeActive = present && iface.Flags&net.FlagUp != 0
		// Presence is display-only. Root admits exact ifindex, namespace, alias and L3 state for every mutation.
		network.IsPresent = present
	}
	return networks, nil
}

// Remove revokes root network state before invalidating desired policies and deleting the local projection.
func (service *Service) Remove(ctx context.Context, network *model.NetworkItem, force bool) error {
	_, err := service.RemoveWithResult(ctx, network, force)
	return err
}

// RemoveWithResult retains the exact root acknowledgement through local cleanup.
func (service *Service) RemoveWithResult(
	ctx context.Context, network *model.NetworkItem, force bool,
) (networkservice.ManagedNetworkRemovalResult, error) {
	hasReferences := len(network.VMs) > 0 || len(network.Snapshots) > 0
	if hasReferences && !force {
		return networkservice.ManagedNetworkRemovalResult{}, errs.New(
			errs.CodeNetworkRemoveFailed,
			"network is referenced by VMs or snapshots",
			errs.WithClass(errs.ClassConflict),
			errs.WithDetails(map[string]any{"process_started": false}),
		)
	}
	request := networkservice.ManagedNetworkRemoveRequest{NetworkID: network.ID, RetireFloatingIPs: force}
	if err := request.Validate(); err != nil {
		return networkservice.ManagedNetworkRemovalResult{}, err
	}
	attemptID := crypto.UUIDV4()
	if err := service.repo.ReserveManagedNetworkRemoval(ctx, network.ID, attemptID); err != nil {
		slog.Error("failed to reserve managed network retirement", "network_id", network.ID, "error", err)
		return networkservice.ManagedNetworkRemovalResult{}, errs.WrapMsg(
			errs.CodeDatabaseError, "reserve managed network retirement", err,
			errs.WithDetails(map[string]any{"process_started": false}),
		)
	}
	result, err := service.managed.RemoveManagedNetwork(ctx, request)
	if err != nil {
		slog.Error("failed to remove root-owned network", "network_id", network.ID, "error", err)
		if networkservice.ManagedNetworkRemovalUnattempted(err) {
			releaseErr := service.repo.ReleaseManagedNetworkRemoval(context.WithoutCancel(ctx), network.ID, attemptID)
			if releaseErr != nil {
				slog.Error(
					"failed to clear unattempted network retirement",
					"network_id",
					network.ID,
					"error",
					releaseErr,
				)
				err = errors.Join(err, errs.WrapMsg(errs.CodeDatabaseError,
					"clear unattempted network retirement; retry removal to reconcile", releaseErr))
			}
		}
		return result, err
	}
	if result.RetiredInventory {
		if err := service.invalidateRetiredFloatingIPs(ctx, network.ID); err != nil {
			slog.Error(
				"failed to invalidate retired network floating-IP policy projections",
				"network_id", network.ID, "error", err,
			)
			return result, errs.WrapMsg(
				errs.CodePolicyRemoveFailed,
				"root network removed but floating-IP projection cleanup failed",
				err,
			)
		}
	}
	if err := service.trafficRepo.InvalidateByNetwork(ctx, network.ID); err != nil {
		slog.Error("failed to invalidate removed network policy projection", "network_id", network.ID, "error", err)
		return result, errs.WrapMsg(
			errs.CodePolicyRemoveFailed,
			"root network removed but policy projection cleanup failed",
			err,
		)
	}
	if err := service.repo.CompleteManagedNetworkRemoval(ctx, network.ID, hasReferences); err != nil {
		slog.Error("failed to finalize retired network projection", "network_id", network.ID, "error", err)
		return result, errs.WrapMsg(errs.CodeDatabaseError, "finalize retired network projection; retry removal", err)
	}
	return result, nil
}

// RemoveMany stops at the first failed exact network transaction.
func (service *Service) RemoveMany(ctx context.Context, networks []*model.NetworkItem, force bool) error {
	for _, network := range networks {
		if err := service.Remove(ctx, network, force); err != nil {
			return err
		}
	}
	return nil
}

// EnrichWithLeases batch-loads desired guest allocations for display.
func (service *Service) EnrichWithLeases(
	ctx context.Context,
	networks []*model.NetworkItem,
	leaseRepo LeaseRepository,
) error {
	ids := make([]string, len(networks))
	for index, network := range networks {
		ids[index] = network.ID
	}
	leases, err := leaseRepo.ListAllBatch(ctx, ids)
	if err != nil {
		return errs.Wrap(errs.CodeDatabaseError, fmt.Errorf("batch load leases: %w", err))
	}
	byNetwork := make(map[string][]*model.NetworkLeaseItem)
	for _, lease := range leases {
		byNetwork[lease.NetworkID] = append(byNetwork[lease.NetworkID], lease)
	}
	for _, network := range networks {
		network.Leases = byNetwork[network.ID]
		if network.Leases == nil {
			network.Leases = []*model.NetworkLeaseItem{}
		}
	}
	return nil
}
