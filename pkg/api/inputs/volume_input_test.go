package inputs_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func TestVolumeInputResolveRaw(t *testing.T) {
	for name, tc := range map[string]struct {
		identifiers []string
		code        errs.Code
	}{
		"qcow2":            {[]string{"qcow"}, errs.CodeValidationFailed},
		"unknown":          {[]string{"unknown"}, errs.CodeValidationFailed},
		"empty format":     {[]string{"empty"}, errs.CodeValidationFailed},
		"missing":          {[]string{"missing"}, errs.CodeVolumeNotFound},
		"blank":            {[]string{"raw", " \t"}, errs.CodeValidationFailed},
		"partial":          {[]string{"raw", "missing"}, errs.CodeVolumeNotFound},
		"mixed formats":    {[]string{"raw", "qcow"}, errs.CodeValidationFailed},
		"raw deduplicated": {[]string{"raw", "raw-id"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			repo := testutil.NewVolumeRepo()
			raw := &model.VolumeItem{
				ID: "raw-id", Name: "raw", Format: model.VolumeFormatRaw,
				IsReadOnly: true, IsShareable: true, CacheType: model.CacheTypeWriteback,
			}
			for _, vol := range []*model.VolumeItem{
				raw,
				{ID: "qcow-id", Name: "qcow", Format: model.VolumeFormatQCOW2},
				{ID: "unknown-id", Name: "unknown", Format: "unknown"},
				{ID: "empty-id", Name: "empty"},
			} {
				require.NoError(t, repo.Upsert(t.Context(), vol))
			}
			input := inputs.VolumeInput{Identifiers: tc.identifiers}
			wantRaw := *raw
			got, err := input.ResolveRaw(t.Context(), repo)
			if tc.code != "" {
				require.Error(t, err)
				assert.Equal(t, tc.code, errs.AsDomainError(err).Code)
				assert.Nil(t, got, "failed resolution must not return usable partial volumes")
				return
			}
			require.NoError(t, err)
			testutil.AssertDiff(t, []*model.VolumeItem{&wantRaw}, got)
		})
	}
}

func TestVolumeCreateInputRequiresWholeSectors(t *testing.T) {
	for name, tc := range map[string]struct {
		size string
		want int64
	}{
		"zero":                          {size: "0M"},
		"sub_byte":                      {size: "0.1B"},
		"sub_sector":                    {size: "511B"},
		"unaligned":                     {size: "513B"},
		"fraction_above_sector":         {size: "512.5B"},
		"large_unaligned":               {size: "9007199254740993B"},
		"outside_signed_file_extent":    {size: "9223372036854775808B"},
		"one_sector":                    {size: "512B", want: 512},
		"fractional_unit_three_sectors": {size: "1.5KB", want: 1536},
		"largest_whole_sector":          {size: "9223372036854775296B", want: 9223372036854775296},
	} {
		t.Run(name, func(t *testing.T) {
			input := inputs.VolumeCreateInput{Name: "test-volume", Size: tc.size}
			resolved, err := input.Resolve(t.Context(), testutil.NewVolumeRepo())
			if tc.want == 0 {
				require.Error(t, err)
				assert.Equal(t, errs.CodeValidationFailed, errs.AsDomainError(err).Code)
				assert.Nil(t, resolved)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, resolved)
			assert.Equal(t, tc.want, resolved.SizeBytes)
		})
	}
}
