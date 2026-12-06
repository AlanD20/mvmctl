package api

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

func TestVMLabelUpdatePinsResolvedVMBeforePrivilegedUpdate(t *testing.T) {
	ctx := t.Context()
	repo := testutil.NewVMRepo()
	observedID := strings.Repeat("a", 32)
	require.NoError(t, repo.Upsert(ctx, &model.VMItem{ID: observedID, Name: "original"}))
	require.NoError(t, repo.Upsert(ctx, &model.VMItem{ID: strings.Repeat("b", 32), Name: "replacement"}))
	require.NoError(t, repo.Upsert(ctx, &model.VMItem{ID: strings.Repeat("c", 32), Name: observedID}))

	// Force request validation to stop any update before the privileged transport.
	op := Operation{Repos: Repos{VM: repo}, CacheDir: "relative-cache"}
	input := inputs.VMLabelUpdateInput{
		VMLabelInput:     inputs.VMLabelInput{VM: "replacement"},
		ExpectedVMID:     observedID,
		ExpectedRevision: 7,
		Labels:           model.VMLabels{"role": "worker"},
	}

	_, err := op.VMLabelUpdate(ctx, input)
	var conflict *errs.DomainError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, errs.CodeVMStateInvalid, conflict.Code)
	require.Equal(t, errs.ClassConflict, conflict.Class)

	// A VM named after the pinned ID must not turn a matching original selector into a conflict.
	input.VM = "original"
	_, err = op.VMLabelUpdate(ctx, input)
	require.ErrorContains(t, err, "managed cache locator must be absolute")
}
