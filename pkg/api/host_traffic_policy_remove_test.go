package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/network"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/logging"
	"mvmctl/internal/lib/model"
	networkservice "mvmctl/internal/service/network"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

type networkHostRemovalClient struct {
	trafficPolicyClient
	remove func(context.Context, networkservice.NetworkHostTrafficPolicyRequest) error
	apply  func(
		context.Context, networkservice.NetworkHostTrafficPolicyRequest,
	) (networkservice.TrafficPolicyMutationResult, error)
}

func (c networkHostRemovalClient) ApplyNetworkHostTrafficPolicy(
	ctx context.Context,
	request networkservice.NetworkHostTrafficPolicyRequest,
) (networkservice.TrafficPolicyMutationResult, error) {
	return c.apply(ctx, request)
}

func (c networkHostRemovalClient) RemoveNetworkHostTrafficPolicy(
	ctx context.Context,
	request networkservice.NetworkHostTrafficPolicyRequest,
) (networkservice.TrafficPolicyMutationResult, error) {
	return networkservice.TrafficPolicyMutationResult{PolicyID: request.PolicyID()}, c.remove(ctx, request)
}

func TestNetworkHostTrafficPolicyRemoveKeepsReplacementAndCompletesEarlierBatchTargets(t *testing.T) {
	database := testutil.NewInMemoryDB(t)
	ctx := t.Context()
	networkID := strings.Repeat("a", 64)
	_, err := database.ExecContext(ctx, `INSERT INTO networks
 (id,name,subnet,bridge,ipv4_gateway,bridge_active,nat_enabled,is_default,is_present)
 VALUES(?, 'blue', '10.0.0.0/24', 'mvm0', '10.0.0.1', 1, 1, 1, 1)`, networkID)
	require.NoError(t, err)
	repo := network.NewTrafficPolicyRepository(database)

	operatorGrant := model.NetworkToHostTrafficAllowIntent{
		SourceNetworkID: networkID, Protocol: model.TrafficProtocolTCP,
		DestinationPortStart: 443, DestinationPortEnd: 443,
		Incarnation: "11111111-1111-4111-8111-111111111111",
		CreatedAt:   "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	operatorGrant.ID = crypto.NetworkToHostTrafficPolicyDigest(operatorGrant)
	workflowGrant := operatorGrant
	workflowGrant.DestinationPortStart, workflowGrant.DestinationPortEnd = 8443, 8443
	workflowGrant.ClaimID = "22222222-2222-4222-8222-222222222222"
	workflowGrant.Incarnation = "33333333-3333-4333-8333-333333333333"
	workflowGrant.ID = crypto.NetworkToHostTrafficPolicyDigest(workflowGrant)
	completedGrant := operatorGrant
	completedGrant.DestinationPortStart, completedGrant.DestinationPortEnd = 6443, 6443
	completedGrant.ID = crypto.NetworkToHostTrafficPolicyDigest(completedGrant)
	legacyGrant := operatorGrant
	legacyGrant.DestinationPortStart, legacyGrant.DestinationPortEnd = 993, 993
	legacyGrant.Incarnation = ""
	legacyGrant.ID = crypto.NetworkToHostTrafficPolicyDigest(legacyGrant)

	for _, intent := range []*model.NetworkToHostTrafficAllowIntent{
		&operatorGrant, &completedGrant, &workflowGrant, &legacyGrant,
	} {
		require.NoError(t, repo.ProjectNetworkToHost(ctx, intent))
	}
	replacement := operatorGrant
	replacement.Incarnation = "44444444-4444-4444-8444-444444444444"
	query := func(id string) *model.NetworkToHostTrafficAllowIntent {
		t.Helper()
		current, err := repo.GetNetworkToHost(ctx, id)
		require.NoError(t, err)
		return current
	}

	rootFailure := errors.New("root refused")
	calls := make([]string, 0, 4)
	client := networkHostRemovalClient{
		remove: func(ctx context.Context, request networkservice.NetworkHostTrafficPolicyRequest) error {
			id := request.PolicyID()
			calls = append(calls, id)
			switch id {
			case operatorGrant.ID:
				require.Empty(t, request.ClaimID)
				require.Equal(t, operatorGrant.Incarnation, request.Incarnation)
				// A new projection can be written after root revokes the captured incarnation.
				return repo.ProjectNetworkToHost(ctx, &replacement)
			case completedGrant.ID:
				require.Empty(t, request.ClaimID)
				require.Equal(t, completedGrant.Incarnation, request.Incarnation)
				return nil
			case workflowGrant.ID:
				require.Equal(t, workflowGrant.ClaimID, request.ClaimID)
				require.Equal(t, workflowGrant.Incarnation, request.Incarnation)
				return rootFailure
			default:
				t.Fatalf("unexpected root request for %s", id)
				return nil
			}
		},
	}
	op := &Operation{
		CacheDir: t.TempDir(), Repos: Repos{TrafficPolicy: repo},
		trafficPolicyClient: client, AuditLog: &logging.AuditLog{},
	}

	// A successful earlier revocation must preserve a replacement even if a later target fails.
	input := inputs.NetworkToHostTrafficPolicyInput{Identifiers: []string{
		operatorGrant.ID[:12], completedGrant.ID, workflowGrant.ID,
	}}
	require.ErrorIs(t, op.NetworkToHostTrafficPolicyRemove(ctx, input), rootFailure)
	require.Equal(t, []string{operatorGrant.ID, completedGrant.ID, workflowGrant.ID}, calls)
	require.Equal(t, &replacement, query(operatorGrant.ID))
	require.Nil(t, query(completedGrant.ID))
	require.Equal(t, &workflowGrant, query(workflowGrant.ID))

	rootFailure = nil
	// An independent retry only targets the remaining failed projection.
	retry := inputs.NetworkToHostTrafficPolicyInput{Identifiers: []string{workflowGrant.ID}}
	require.NoError(t, op.NetworkToHostTrafficPolicyRemove(ctx, retry))
	require.Nil(t, query(workflowGrant.ID))
	require.Equal(t, &replacement, query(operatorGrant.ID))

	legacy := inputs.NetworkToHostTrafficPolicyInput{Identifiers: []string{legacyGrant.ID}}
	var domainErr *errs.DomainError
	require.ErrorAs(t, op.NetworkToHostTrafficPolicyRemove(ctx, legacy), &domainErr)
	require.Equal(t, errs.CodePolicyRemoveFailed, domainErr.Code)
	require.Equal(t, &legacyGrant, query(legacyGrant.ID))
	require.Equal(t, []string{operatorGrant.ID, completedGrant.ID, workflowGrant.ID, workflowGrant.ID}, calls)
}

func TestEnvironmentNetworkHostPolicyBindsSavedIDThroughEnsureAndRemoval(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	selectedID, shadowID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	_, err := database.ExecContext(ctx, `INSERT INTO networks
 (id,name,subnet,bridge,ipv4_gateway,bridge_active,nat_enabled,is_present)
 VALUES(?, 'cluster', '10.0.0.0/24', 'mvm0', '10.0.0.1', 1, 1, 1),
       (?, ?, '10.1.0.0/24', 'mvm1', '10.1.0.1', 1, 1, 1)`, selectedID, shadowID, selectedID)
	require.NoError(t, err)
	repo := network.NewTrafficPolicyRepository(database)
	const incarnation = "11111111-1111-4111-8111-111111111111"
	root := make(map[string]networkservice.NetworkHostTrafficPolicyRequest)
	client := networkHostRemovalClient{
		apply: func(
			_ context.Context, request networkservice.NetworkHostTrafficPolicyRequest,
		) (networkservice.TrafficPolicyMutationResult, error) {
			request.Incarnation = incarnation
			root[request.PolicyID()] = request
			return networkservice.TrafficPolicyMutationResult{
				PolicyID: request.PolicyID(), ClaimID: request.ClaimID, Incarnation: incarnation, WasCreated: true,
			}, nil
		},
		remove: func(_ context.Context, request networkservice.NetworkHostTrafficPolicyRequest) error {
			require.Equal(t, root[request.PolicyID()], request)
			delete(root, request.PolicyID())
			return nil
		},
	}
	op := &Operation{
		CacheDir:            t.TempDir(),
		Repos:               Repos{Network: network.NewRepository(database), TrafficPolicy: repo},
		trafficPolicyClient: client, AuditLog: &logging.AuditLog{},
	}
	input := inputs.NetworkToHostTrafficPolicyCreateInput{
		SourceNetwork: selectedID, Protocol: "tcp", DestinationPort: "8443",
	}
	literal, err := input.ResolveSourceNetwork(ctx, op.Repos.Network)
	require.NoError(t, err)
	require.Equal(t, shadowID, literal.ID, "an ordinary literal still selects the matching name")
	ownership := inputs.EnvironmentPolicyOwnershipInput{ClaimID: "22222222-2222-4222-8222-222222222222"}
	receipt, err := op.NetworkToHostTrafficPolicyEnsure(ctx, input, ownership)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	projection, err := repo.GetNetworkToHost(ctx, receipt.PolicyID)
	require.NoError(t, err)
	require.NotNil(t, projection)
	require.Equal(t, selectedID, projection.SourceNetworkID)
	require.Equal(t, selectedID, root[receipt.PolicyID].SourceNetworkID)

	ownership.Incarnation = receipt.Incarnation
	require.NoError(t, op.NetworkToHostTrafficPolicyRemoveOwned(ctx, input, ownership))
	require.Empty(t, root)
	projection, err = repo.GetNetworkToHost(ctx, receipt.PolicyID)
	require.NoError(t, err)
	require.Nil(t, projection)

	_, err = database.ExecContext(ctx, `DELETE FROM networks WHERE id = ?`, selectedID)
	require.NoError(t, err)
	ownership.Incarnation = ""
	receipt, err = op.NetworkToHostTrafficPolicyEnsure(ctx, input, ownership)
	require.True(t, errs.IsNotFound(err), "a missing saved ID must fail even when the name survives: %v", err)
	require.Nil(t, receipt)
	require.Empty(t, root)
	require.True(t, errs.IsNotFound(op.NetworkToHostTrafficPolicyRemoveOwned(ctx, input, ownership)))
}

type delayedHostPolicyProjection struct {
	network.TrafficPolicyRepository
	beforeProject func()
}

func (repo delayedHostPolicyProjection) ProjectNetworkToHost(
	ctx context.Context,
	intent *model.NetworkToHostTrafficAllowIntent,
) error {
	repo.beforeProject()
	return repo.TrafficPolicyRepository.ProjectNetworkToHost(ctx, intent)
}

func TestWorkflowHostPolicyProjectionSerializesOperatorRemoveAndRecreate(t *testing.T) {
	ctx := t.Context()
	database := testutil.NewInMemoryDB(t)
	networkID := strings.Repeat("a", 64)
	_, err := database.ExecContext(ctx, `INSERT INTO networks
 (id,name,subnet,bridge,ipv4_gateway,bridge_active,nat_enabled,is_present)
 VALUES(?, 'cluster', '10.0.0.0/24', 'mvm0', '10.0.0.1', 1, 1, 1)`, networkID)
	require.NoError(t, err)
	repo := network.NewTrafficPolicyRepository(database)

	const claim = "11111111-1111-4111-8111-111111111111"
	const oldIncarnation = "22222222-2222-4222-8222-222222222222"
	const newIncarnation = "33333333-3333-4333-8333-333333333333"
	oldGrant := model.NetworkToHostTrafficAllowIntent{
		SourceNetworkID: networkID, Protocol: model.TrafficProtocolTCP,
		DestinationPortStart: 443, DestinationPortEnd: 443,
		ClaimID: claim, Incarnation: oldIncarnation,
		CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	oldGrant.ID = crypto.NetworkToHostTrafficPolicyDigest(oldGrant)
	require.NoError(t, repo.ProjectNetworkToHost(ctx, &oldGrant))

	rootClaim, rootIncarnation := claim, oldIncarnation
	var revokedIncarnations []string
	client := networkHostRemovalClient{
		apply: func(
			_ context.Context, req networkservice.NetworkHostTrafficPolicyRequest,
		) (networkservice.TrafficPolicyMutationResult, error) {
			if rootIncarnation == "" {
				rootClaim, rootIncarnation = req.ClaimID, newIncarnation
			}
			return networkservice.TrafficPolicyMutationResult{
				PolicyID: req.PolicyID(), ClaimID: rootClaim, Incarnation: rootIncarnation,
			}, nil
		},
		remove: func(_ context.Context, req networkservice.NetworkHostTrafficPolicyRequest) error {
			require.Equal(t, rootClaim, req.ClaimID)
			require.Equal(t, rootIncarnation, req.Incarnation)
			revokedIncarnations = append(revokedIncarnations, req.Incarnation)
			rootClaim, rootIncarnation = "", ""
			return nil
		},
	}
	cacheDir := t.TempDir()
	operator := &Operation{
		CacheDir: cacheDir, Repos: Repos{Network: network.NewRepository(database), TrafficPolicy: repo},
		trafficPolicyClient: client, AuditLog: &logging.AuditLog{},
	}
	removeInput := inputs.NetworkToHostTrafficPolicyInput{Identifiers: []string{oldGrant.ID}}
	ensureInput := inputs.NetworkToHostTrafficPolicyCreateInput{
		SourceNetwork: networkID, Protocol: "tcp", DestinationPort: "443",
	}
	workflow := *operator
	workflow.Repos.TrafficPolicy = delayedHostPolicyProjection{
		TrafficPolicyRepository: repo,
		beforeProject: func() {
			// Root acknowledged the old grant. Removal must wait through its delayed SQLite write.
			waitCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer cancel()
			require.ErrorIs(
				t,
				operator.NetworkToHostTrafficPolicyRemove(waitCtx, removeInput),
				context.DeadlineExceeded,
			)
			require.Empty(t, revokedIncarnations)
		},
	}
	ownership := inputs.EnvironmentPolicyOwnershipInput{ClaimID: claim, Incarnation: oldIncarnation}
	receipt, err := workflow.NetworkToHostTrafficPolicyEnsure(ctx, ensureInput, ownership)
	require.NoError(t, err)
	require.Equal(t, oldIncarnation, receipt.Incarnation)

	require.NoError(t, operator.NetworkToHostTrafficPolicyRemove(ctx, removeInput))
	recreated, err := operator.NetworkToHostTrafficPolicyCreate(ctx, ensureInput)
	require.NoError(t, err)
	require.Equal(t, newIncarnation, recreated.Incarnation)
	require.NoError(t, operator.NetworkToHostTrafficPolicyRemove(ctx, removeInput))
	require.Equal(t, []string{oldIncarnation, newIncarnation}, revokedIncarnations)
	current, err := repo.GetNetworkToHost(ctx, oldGrant.ID)
	require.NoError(t, err)
	require.Nil(t, current)
}
