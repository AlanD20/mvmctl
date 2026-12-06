package inputs

import (
	"context"
	"strings"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// ExactResourceID identifies a selected record by repository equality.
type ExactResourceID string

func (id ExactResourceID) validate(hasSelector bool) error {
	if id == "" {
		return nil
	}
	if strings.TrimSpace(string(id)) == "" || hasSelector {
		return errs.New(errs.CodeValidationFailed, "provide either a selector or an exact resource ID")
	}
	return nil
}

func readExact[T any](ctx context.Context, id ExactResourceID,
	get func(context.Context, string) (*T, error), notFound errs.Code,
) (*T, error) {
	item, err := get(ctx, string(id))
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, errs.NotFound(notFound, string(id))
	}
	return item, nil
}

func resolveVMTarget(
	ctx context.Context, repo vm.Repository, selector string, exactID ExactResourceID,
) (*model.VMItem, error) {
	if exactID != "" {
		return readExact(ctx, exactID, repo.Get, errs.CodeVMNotFound)
	}
	return vm.NewResolver(repo).Resolve(ctx, selector)
}
