package network_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/network"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
)

func TestNetworkL1_ManagedReadinessPreservesRetirementAndCurrentIntent(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"hard removal", "soft removal", "changed root intent"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			repo := network.NewRepository(testutil.NewInMemoryDB(t))
			intent := &model.NetworkItem{
				ID: "target", Name: "target", Subnet: "10.40.0.0/24", IPv4Gateway: "10.40.0.1",
				CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
			}
			require.NoError(t, repo.Upsert(ctx, intent))
			// Capture the request's intent before a later transaction commits.
			sent, err := repo.Get(ctx, intent.ID)
			require.NoError(t, err)
			require.NotNil(t, sent)
			switch tc {
			case "hard removal":
				require.NoError(t, repo.Delete(ctx, intent.ID))
			case "soft removal":
				require.NoError(t, repo.SoftDelete(ctx, intent.ID))
			case "changed root intent":
				intent.IPv4Gateway = "10.40.0.2"
				require.NoError(t, repo.Upsert(ctx, intent))
			}
			before, err := repo.Get(ctx, intent.ID, true)
			require.NoError(t, err)

			projected, err := repo.ProjectManagedNetworkReady(ctx, sent, "mvb-managed")
			require.NoError(t, err)
			require.Nil(t, projected)
			after, err := repo.Get(ctx, intent.ID, true)
			require.NoError(t, err)
			testutil.AssertDiff(t, before, after)
		})
	}
}

func TestNetworkL1_ManagedReadinessPreservesConcurrentDefaultSelection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := network.NewRepository(testutil.NewInMemoryDB(t))
	for _, id := range []string{"target", "other"} {
		require.NoError(t, repo.Upsert(ctx, &model.NetworkItem{
			ID: id, Name: id, Subnet: "10.40.0.0/24", IPv4Gateway: "10.40.0.1", IsPresent: true,
			CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		}))
	}
	require.NoError(t, repo.SetDefault(ctx, "target"))
	sent, err := repo.Get(ctx, "target")
	require.NoError(t, err)
	require.NotNil(t, sent)
	require.True(t, sent.IsDefault)
	require.NoError(t, repo.SetDefault(ctx, "other"))
	require.NoError(t, repo.UpdateManyIsPresent(ctx, []string{"target"}, false))
	want, err := repo.Get(ctx, "target")
	require.NoError(t, err)
	require.NotNil(t, want)
	want.Bridge, want.BridgeActive, want.IsPresent = "mvb-managed", true, true

	projected, err := repo.ProjectManagedNetworkReady(ctx, sent, "mvb-managed")
	require.NoError(t, err)
	testutil.AssertDiff(t, want, projected)
	stored, err := repo.Get(ctx, "target")
	require.NoError(t, err)
	testutil.AssertDiff(t, want, stored)
	selected, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, "other", selected.ID)
}
