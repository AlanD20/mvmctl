package api_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/snapshot"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func TestSnapshotRemoveResolvesEachSelectorOnce(t *testing.T) {
	shadowedID := strings.Repeat("a", 64)
	namedID := strings.Repeat("b", 64)
	orphanID := strings.Repeat("e", 64)
	repo := testutil.NewSnapshotRepo()
	shadowed := &model.SnapshotItem{ID: shadowedID, Name: "shadowed"}
	named := &model.SnapshotItem{ID: namedID, Name: shadowedID}
	require.NoError(t, repo.Upsert(t.Context(), shadowed))
	require.NoError(t, repo.Upsert(t.Context(), named))

	// The empty cache locator makes the fixed client reject each attempted request before dispatch.
	operation := &api.Operation{Repos: api.Repos{Snapshot: repo}}
	result := operation.SnapshotRemove(t.Context(), inputs.SnapshotInput{
		Identifiers: []string{shadowedID, namedID[:12], orphanID, namedID, orphanID},
	})
	var IDs []string
	for _, item := range result.Items {
		target, ok := item.Item.(*model.SnapshotItem)
		require.True(t, ok, "expected a removal target, got %v", item)
		IDs = append(IDs, target.ID)
	}
	if diff := cmp.Diff([]string{namedID, orphanID}, IDs); diff != "" {
		t.Errorf("removal targets (-want +got):\n%s", diff)
	}
}

func TestSnapshotRemoveRejectsInvalidScopeBeforeEffects(t *testing.T) {
	goodID := strings.Repeat("a", 64)
	orphanID := strings.Repeat("e", 64)
	repo := testutil.NewSnapshotRepo()
	for _, item := range []*model.SnapshotItem{
		{ID: goodID, Name: "good"},
		{ID: "ab" + strings.Repeat("b", 62), Name: "second"},
		{ID: "ab" + strings.Repeat("c", 62), Name: "third"},
		{ID: "legacy", Name: "invalid identity"},
	} {
		require.NoError(t, repo.Upsert(t.Context(), item))
	}
	for _, test := range []struct{ name, selector, message string }{
		{"ambiguous", "ab", `resolve snapshot "ab" for removal: ID prefix matches multiple snapshots`},
		{"unresolved", "missing", `resolve snapshot "missing" for removal: snapshot not found`},
		{"empty", "", `resolve snapshot "" for removal: snapshot identifier is required`},
		{"invalid_record", "invalid identity", `resolve snapshot "invalid identity" for removal: invalid snapshot identity`},
		{"noncanonical_exact", strings.ToUpper(orphanID), "snapshot not found"},
	} {
		t.Run(test.name, func(t *testing.T) {
			operation := &api.Operation{Repos: api.Repos{Snapshot: repo}}
			result := operation.SnapshotRemove(t.Context(), inputs.SnapshotInput{
				Identifiers: []string{"good", orphanID, test.selector},
			})
			require.Len(t, result.Items, 1)
			item := result.Items[0]
			require.Equal(t, string(errs.CodeSnapshotRemoveFailed), item.Code)
			require.Nil(t, item.Item)
			require.Contains(t, item.Message, test.message)
		})
	}
}

type unavailableSnapshotRemovalRepo struct {
	snapshot.Repository
	failure error
}

func (repo unavailableSnapshotRemovalRepo) FindByPrefix(context.Context, string) ([]*model.SnapshotItem, error) {
	return nil, repo.failure
}

func TestSnapshotRemovalLookupFailureDoesNotAuthorizeRecovery(t *testing.T) {
	id := strings.Repeat("a", 64)
	input := inputs.SnapshotInput{Identifiers: []string{id}}
	failure := errors.New("snapshot repository unavailable")
	targets, err := input.ResolveForRemove(t.Context(), unavailableSnapshotRemovalRepo{
		Repository: testutil.NewSnapshotRepo(), failure: failure,
	})
	require.ErrorIs(t, err, failure)
	require.Nil(t, targets)
}
