package network_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/network"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/errs"
)

func TestSQLiteResolveLiteralIDPrefix(t *testing.T) {
	ctx := t.Context()
	repo := network.NewRepository(testutil.NewInMemoryDB(t))
	for id, name := range map[string]string{
		"ab%123":   "percent",
		"ab_123":   "underscore",
		"ab!123":   "escape",
		"abc123":   "ordinary",
		"other-id": "abc123",
	} {
		require.NoError(t, repo.Upsert(ctx, &model.NetworkItem{
			ID: id, Name: name, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		}))
	}
	resolver := network.NewResolver(repo)

	for name, tc := range map[string]struct {
		selector string
		wantID   string
	}{
		"literal percent":           {selector: "ab%", wantID: "ab%123"},
		"literal underscore":        {selector: "ab_", wantID: "ab_123"},
		"literal escape character":  {selector: "ab!", wantID: "ab!123"},
		"case insensitive prefix":   {selector: "ABC", wantID: "abc123"},
		"exact name takes priority": {selector: "abc123", wantID: "other-id"},
		"no literal match":          {selector: "abc%"},
	} {
		t.Run(name, func(t *testing.T) {
			item, err := resolver.Resolve(ctx, tc.selector)
			if tc.wantID == "" {
				require.Error(t, err)
				assert.True(t, errs.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			require.NotNil(t, item)
			assert.Equal(t, tc.wantID, item.ID)
		})
	}
}
