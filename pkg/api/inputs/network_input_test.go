package inputs_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
)

func TestNetworkInputResolve(t *testing.T) {
	ctx := context.Background()
	repo := testutil.NewNetworkRepo()
	for _, network := range []*model.NetworkItem{
		{ID: "ab", Name: "short-id", IsPresent: true},
		{ID: "abc", Name: "long-id", IsPresent: true},
		{ID: "def", Name: "edge", IsPresent: true},
	} {
		require.NoError(t, repo.Upsert(ctx, network))
	}

	cases := map[string]struct {
		selectors []string
		wantID    string
		wantError string
	}{
		"exact_id":      {selectors: []string{"ab"}, wantID: "ab"},
		"exact_name":    {selectors: []string{"edge"}, wantID: "def"},
		"unique_prefix": {selectors: []string{"de"}, wantID: "def"},
		"ambiguous":     {selectors: []string{"a"}, wantError: "ID is ambiguous"},
		"empty":         {selectors: []string{""}, wantError: "network identifier must not be blank"},
		"whitespace":    {selectors: []string{"edge", " \t"}, wantError: "network identifier must not be blank"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			input := inputs.NetworkInput{Identifiers: tc.selectors, IncludeDeleted: true}
			items, err := input.Resolve(ctx, repo)
			if tc.wantError != "" {
				assert.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, tc.wantID, items[0].ID)
		})
	}
}
