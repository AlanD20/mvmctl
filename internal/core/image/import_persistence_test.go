package image_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/image"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
)

func TestSaveImportedReportsOnlyInsertedIdentity(t *testing.T) {
	// Rationale: Ownership must come from the same transaction as publication, including replacement.
	ctx := t.Context()
	repo := image.NewRepository(testutil.NewInMemoryDB(t))
	item := &model.ImageItem{ID: "imported", Type: "fixture", Name: "first", IsPresent: true, IsImported: true}
	created, err := repo.SaveImported(ctx, item)
	require.NoError(t, err)
	assert.True(t, created)
	item.Name = "replacement"
	created, err = repo.SaveImported(ctx, item)
	require.NoError(t, err)
	assert.False(t, created)
	stored, err := repo.Get(ctx, item.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "replacement", stored.Name)
	assert.True(t, stored.IsImported)
	assert.True(t, stored.IsPresent)
}

func TestSaveResumedImportChecksCurrentRegistration(t *testing.T) {
	// Another acquisition can finish between staging admission and publication.
	for name, tc := range map[string]struct {
		prior string
		live  []string
		ok    bool
	}{
		"new":                {ok: true},
		"replacement":        {prior: "old", live: []string{"old"}, ok: true},
		"removed":            {prior: "old"},
		"changed":            {prior: "old", live: []string{"other"}},
		"ambiguous":          {prior: "old", live: []string{"other", "old"}},
		"new conflict":       {live: []string{"other"}},
		"already registered": {live: []string{"resume"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			repo := image.NewRepository(testutil.NewInMemoryDB(t))
			for _, id := range tc.live {
				require.NoError(
					t,
					repo.Upsert(ctx, &model.ImageItem{ID: id, Type: "fixture", Version: "1", Name: "original"}),
				)
			}
			item := &model.ImageItem{ID: "resume", Type: "fixture", Version: "1", Name: "changed"}
			err := repo.SaveResumedImport(ctx, item, tc.prior)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			items, err := repo.ListAll(ctx)
			require.NoError(t, err)
			want := len(tc.live)
			if tc.ok {
				want++
			}
			require.Len(t, items, want)
			for _, item := range items {
				if tc.ok && item.ID == "resume" {
					assert.Equal(t, "changed", item.Name)
				} else {
					assert.Equal(t, "original", item.Name)
				}
			}
		})
	}
}
