package inputs

import (
	"context"
	"fmt"
	"strings"

	"mvmctl/internal/core/network"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// NetworkInput is the raw input for identifying existing networks.
type NetworkInput struct {
	ExactID        ExactResourceID `json:"-" yaml:"-"`
	Identifiers    []string        `json:"identifiers"`
	Force          bool            `json:"force"`
	IncludeDeleted bool            `json:"include_deleted"`
}

// Validate checks that the network input has valid identifiers.
func (i *NetworkInput) Validate() error {
	if i.ExactID != "" {
		return i.ExactID.validate(len(i.Identifiers) != 0)
	}
	if len(i.Identifiers) == 0 {
		return fmt.Errorf("at least one network identifier is required")
	}
	for _, identifier := range i.Identifiers {
		if strings.TrimSpace(identifier) == "" {
			return errs.New(errs.CodeValidationFailed, "network identifier must not be blank")
		}
	}
	return nil
}

// Resolve resolves all identifiers in the input to NetworkItem objects.
// Delegates to network.Resolver.ResolveMany for batch resolution with
// deduplication and error collection.
func (i *NetworkInput) Resolve(ctx context.Context, repo network.Repository) ([]*model.NetworkItem, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	if i.ExactID != "" {
		item, err := readExact(ctx, i.ExactID, func(ctx context.Context, id string) (*model.NetworkItem, error) {
			return repo.Get(ctx, id, i.IncludeDeleted)
		}, errs.CodeNetworkNotFound)
		if err != nil {
			return nil, err
		}
		return []*model.NetworkItem{item}, nil
	}
	resolver := network.NewResolver(repo)
	result, err := resolver.ResolveMany(ctx, i.Identifiers, i.IncludeDeleted)
	if err != nil {
		return nil, errs.New(errs.CodeNetworkNotFound, err.Error())
	}
	if len(result.Items) == 0 {
		return nil, errs.NotFound(errs.CodeNetworkNotFound,
			fmt.Sprintf("no networks found matching identifiers: %s", strings.Join(result.Errors, "; ")))
	}
	if len(result.Errors) > 0 {
		return result.Items, fmt.Errorf("partial resolve failures: %s", strings.Join(result.Errors, "; "))
	}
	return result.Items, nil
}
