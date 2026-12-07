package network

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	networkservice "mvmctl/internal/service/network"
	"mvmctl/pkg/errs"
)

type managedRetirementTestClient struct {
	create func(networkservice.ManagedNetworkCreateRequest) (networkservice.ManagedNetworkResult, error)
	remove func(networkservice.ManagedNetworkRemoveRequest) (networkservice.ManagedNetworkRemovalResult, error)
}

func (client managedRetirementTestClient) CreateManagedNetwork(
	_ context.Context, request networkservice.ManagedNetworkCreateRequest,
) (networkservice.ManagedNetworkResult, error) {
	return client.create(request)
}

func (client managedRetirementTestClient) RemoveManagedNetwork(
	_ context.Context, request networkservice.ManagedNetworkRemoveRequest,
) (networkservice.ManagedNetworkRemovalResult, error) {
	return client.remove(request)
}

type retirementTestTrafficRepo struct {
	TrafficPolicyRepository
	invalidateErr error
}

func (repo *retirementTestTrafficRepo) InvalidateByNetwork(ctx context.Context, networkID string) error {
	if repo.invalidateErr != nil {
		return repo.invalidateErr
	}
	return repo.TrafficPolicyRepository.InvalidateByNetwork(ctx, networkID)
}

func openRetirementTestDB(t *testing.T, path string) *db.Handle {
	t.Helper()
	handle := db.New(path)
	t.Cleanup(func() { require.NoError(t, handle.Close()) })
	_, err := handle.RunMigrationsCtx(t.Context())
	require.NoError(t, err)
	return handle
}

func TestManagedNetworkRetirementFencesLateReadinessAndSurvivesCleanupRetry(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "catalog.db")
	handle := openRetirementTestDB(t, path)
	repo := NewRepository(handle.DB())
	traffic := &retirementTestTrafficRepo{TrafficPolicyRepository: NewTrafficPolicyRepository(handle.DB())}
	target := model.NetworkItem{
		ID: strings.Repeat("a", 64), Name: "target", Subnet: "10.40.0.0/24", IPv4Gateway: "10.40.0.1",
		CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	require.NoError(t, repo.Upsert(ctx, &target))
	service := NewService(repo, traffic)
	removeCalls := 0
	createCalls := 0
	lostResponse := errors.New("root retired the network but its response was lost")
	preflightRefusal := errs.New(errs.CodeNetworkRemoveFailed, "receiver did not start",
		errs.WithDetails(map[string]any{"managed_network_request_not_started": true}))
	client := managedRetirementTestClient{
		remove: func(request networkservice.ManagedNetworkRemoveRequest) (networkservice.ManagedNetworkRemovalResult, error) {
			removeCalls++
			require.Equal(t, target.ID, request.NetworkID)
			require.Error(t, repo.RequireManagedNetworkAvailable(ctx, target.ID), "reservation must precede dispatch")
			switch removeCalls {
			case 1:
				return networkservice.ManagedNetworkRemovalResult{}, lostResponse
			case 2:
				return networkservice.ManagedNetworkRemovalResult{}, preflightRefusal
			default:
				return networkservice.ManagedNetworkRemovalResult{NetworkID: target.ID, AlreadyAbsent: true}, nil
			}
		},
		create: func(request networkservice.ManagedNetworkCreateRequest) (networkservice.ManagedNetworkResult, error) {
			createCalls++
			require.ErrorIs(t, service.Remove(ctx, &target, false), lostResponse)
			// This acknowledgement was obtained before root completed the concurrent retirement.
			return networkservice.ManagedNetworkResult{NetworkID: request.NetworkID, Bridge: "mvb-delayed"}, nil
		},
	}
	service.managed = client
	acknowledged, err := service.EnsureManagedNetworkWithResult(ctx, &target)
	require.Equal(t, target.ID, acknowledged.NetworkID)
	require.Error(t, err)
	require.ErrorIs(t, service.Remove(ctx, &target, false), preflightRefusal)
	require.NoError(t, handle.Close())

	// A new process must still see the unresolved first attempt.
	handle = openRetirementTestDB(t, path)
	repo = NewRepository(handle.DB())
	traffic.TrafficPolicyRepository = NewTrafficPolicyRepository(handle.DB())
	service = NewService(repo, traffic)
	service.managed = client
	projected, err := repo.Get(ctx, target.ID)
	require.NoError(t, err)
	require.NotNil(t, projected, "the exact network is still resolvable for removal")
	require.Empty(t, projected.Bridge)
	require.False(t, projected.IsPresent)
	require.False(t, projected.BridgeActive)
	require.Error(t, service.EnsureManagedNetwork(ctx, projected))
	require.Equal(t, 1, createCalls, "sync must refuse the retired identity before root dispatch")

	traffic.invalidateErr = errors.New("local policy cleanup failed")
	receipt, err := service.RemoveWithResult(ctx, projected, false)
	require.Equal(t, target.ID, receipt.NetworkID)
	require.True(t, receipt.AlreadyAbsent)
	require.ErrorIs(t, err, traffic.invalidateErr)
	require.Error(t, repo.Upsert(ctx, &target))
	projected, err = repo.Get(ctx, target.ID)
	require.NoError(t, err)
	require.NotNil(t, projected, "failed local cleanup must keep the exact row for retry")

	traffic.invalidateErr = nil
	_, err = handle.DB().ExecContext(ctx, `CREATE TRIGGER reject_terminal_delete BEFORE DELETE ON networks
		BEGIN SELECT RAISE(ABORT, 'network catalog delete failed'); END`)
	require.NoError(t, err)
	receipt, err = service.RemoveWithResult(ctx, projected, false)
	require.Equal(t, target.ID, receipt.NetworkID)
	domain := errs.AsDomainError(err)
	require.NotNil(t, domain)
	require.Equal(t, errs.CodeDatabaseError, domain.Code)
	require.ErrorContains(t, domain.Unwrap(), "network catalog delete failed")
	require.Error(t, repo.Upsert(ctx, &target))
	require.Error(t, service.EnsureManagedNetwork(ctx, projected))
	require.Equal(t, 1, createCalls, "failed terminal deletion must keep readiness fenced")

	_, err = handle.DB().ExecContext(ctx, `DROP TRIGGER reject_terminal_delete`)
	require.NoError(t, err)
	require.NoError(t, service.Remove(ctx, projected, false))
	projected, err = repo.Get(ctx, target.ID, true)
	require.NoError(t, err)
	require.Nil(t, projected)
	require.Error(t, repo.Upsert(ctx, &target), "a retired exact ID is never recreated locally")
	target.ID = strings.Repeat("b", 64)
	require.NoError(t, repo.Upsert(ctx, &target), "a fresh ID may reuse the retired network's name")
}

func TestManagedNetworkRetirementReleasesSoleProvedNoEffectAttempt(t *testing.T) {
	ctx := t.Context()
	handle := openRetirementTestDB(t, filepath.Join(t.TempDir(), "catalog.db"))
	repo := NewRepository(handle.DB())
	service := NewService(repo, nil)
	target := model.NetworkItem{
		ID: strings.Repeat("a", 64), Name: "target", Subnet: "10.40.0.0/24", IPv4Gateway: "10.40.0.1",
		CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	require.NoError(t, repo.Upsert(ctx, &target))
	rejected := errs.New(errs.CodeNetworkRemoveFailed, "root snapshot admission failed",
		errs.WithDetails(map[string]any{"managed_network_removal_unattempted": true}))
	service.managed = managedRetirementTestClient{
		remove: func(networkservice.ManagedNetworkRemoveRequest) (networkservice.ManagedNetworkRemovalResult, error) {
			return networkservice.ManagedNetworkRemovalResult{}, rejected
		},
		create: func(request networkservice.ManagedNetworkCreateRequest) (networkservice.ManagedNetworkResult, error) {
			return networkservice.ManagedNetworkResult{NetworkID: request.NetworkID, Bridge: "mvb-current"}, nil
		},
	}
	require.ErrorIs(t, service.Remove(ctx, &target, false), rejected)
	require.NoError(t, service.EnsureManagedNetwork(ctx, &target))
	stored, err := repo.Get(ctx, target.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, "mvb-current", stored.Bridge)
	require.True(t, stored.IsPresent)
	require.True(t, stored.BridgeActive)
}
