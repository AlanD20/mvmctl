package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/logging"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func (authority *floatingIPIdentityAuthority) InspectFloatingIP(
	_ context.Context, identity *model.FloatingIPItem,
) (*model.FloatingIPItem, error) {
	for _, resources := range [][]*model.FloatingIPItem{authority.resources, authority.retired} {
		for _, resource := range resources {
			if resource.ID == identity.ID && resource.NetworkID == identity.NetworkID {
				copy := *resource
				return &copy, nil
			}
		}
	}
	return nil, errs.NotFound(errs.CodeNetworkNotFound, identity.ID)
}

func (authority *floatingIPIdentityAuthority) RemoveFloatingIP(
	ctx context.Context, observed *model.FloatingIPItem,
) (*model.FloatingIPItem, error) {
	resource, err := authority.InspectFloatingIP(ctx, observed)
	if err != nil {
		return nil, err
	}
	if resource.Generation != observed.Generation {
		return nil, errors.New("retirement did not use the observed generation")
	}
	if resource.Retired {
		return resource, nil
	}
	for i, live := range authority.resources {
		if live.ID == resource.ID && live.NetworkID == resource.NetworkID {
			authority.resources = append(authority.resources[:i], authority.resources[i+1:]...)
			break
		}
	}
	resource.Retired = true
	resource.Generation++
	authority.retired = append(authority.retired, resource)
	return resource, nil
}

func TestFloatingIPRemoveRetriesRetiredIdentityWithoutRemovingReplacement(t *testing.T) {
	ctx := t.Context()
	networkID, retiredID, replacementID := strings.Repeat("a", 64), strings.Repeat("b", 32), strings.Repeat("c", 32)
	networks := testutil.NewNetworkRepo()
	require.NoError(t, networks.Upsert(ctx, &model.NetworkItem{ID: networkID, Name: "cluster", IsPresent: true}))
	retired := &model.FloatingIPItem{
		ID: retiredID, NetworkID: networkID, Name: "api", IPv4: "10.0.0.15", Generation: 7, Retired: true,
	}
	replacement := &model.FloatingIPItem{
		ID: replacementID, NetworkID: networkID, Name: retiredID, IPv4: "10.0.0.15", Generation: 1,
	}
	authority := &floatingIPIdentityAuthority{
		resources: []*model.FloatingIPItem{replacement},
		retired:   []*model.FloatingIPItem{retired},
	}
	op := &Operation{Repos: Repos{Network: networks}, floatingIPAuthority: authority, AuditLog: &logging.AuditLog{}}
	selector := inputs.FloatingIPInput{Network: "cluster", Identifier: retiredID}
	got, err := op.FloatingIPRemove(ctx, selector)
	require.NoError(t, err)
	require.Equal(t, retired, got)
	require.Equal(t, []*model.FloatingIPItem{replacement}, authority.resources)

	authority.retired = nil
	_, err = op.FloatingIPRemove(ctx, selector)
	require.True(t, errs.IsNotFound(err), "missing exact ID must not resolve the shadowing name: %v", err)
	require.Equal(t, []*model.FloatingIPItem{replacement}, authority.resources)

	t.Run("unambiguous live address", func(t *testing.T) {
		removed, err := op.FloatingIPRemove(
			ctx,
			inputs.FloatingIPInput{Network: "cluster", Identifier: replacement.IPv4},
		)
		require.NoError(t, err)
		require.Equal(t, replacement.ID, removed.ID)
		require.Equal(t, uint64(2), removed.Generation)
		require.True(t, removed.Retired)
	})
}
