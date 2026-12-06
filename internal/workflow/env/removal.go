package env

import (
	"context"
	"fmt"

	"mvmctl/internal/infra/event"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/workflow"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/errs"
)

// assetRemovalStep implements explicit removes for assets normally retained by Destroy.
type assetRemovalStep struct {
	workflow.Step
	op api.API
}

func (s *assetRemovalStep) Destroy(
	ctx context.Context,
	saved model.ResourceState,
	write workflow.StateWriter,
	progress event.OnProgressCallback,
) error {
	if !saved.Meta.WasCreated {
		return write(ctx, saved)
	}
	if s.Type() != "image" && s.Type() != "image_import" {
		return fmt.Errorf("%s does not support explicit removal", s.Name())
	}
	id := saved.Output.GetString("image_id")
	if id == "" {
		return fmt.Errorf("%s: saved image identity is missing", s.Name())
	}
	selection := inputs.ImageInput{ExactID: inputs.ExactResourceID(id), IncludeDeleted: true}
	result := s.op.ImageRemove(ctx, selection, true)
	if result == nil || len(result.Items) != 1 {
		return errs.New(errs.CodeInternal, "exact image removal returned no result")
	}
	receipt := result.Items[0]
	if err := receipt.ToError(); err != nil {
		if err.Code == errs.CodeImageNotFound {
			return write(ctx, saved)
		}
		return err
	}
	if !receipt.IsOK() {
		return errs.New(errs.CodeInternal, "exact image removal returned no completion status")
	}
	// A referenced image can be soft-deleted; keep reconciliation state until
	// the exact catalog record has been retired.
	_, err := s.op.ImageGet(ctx, selection)
	if err == nil {
		return errs.New(errs.CodeImageError, "exact image removal did not confirm absence")
	}
	if !errs.IsNotFound(err) {
		return err
	}
	return write(ctx, saved)
}
