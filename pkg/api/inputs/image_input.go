package inputs

import (
	"context"
	"fmt"
	"strings"

	"mvmctl/internal/core/image"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// ImageInput is the raw input for identifying existing images.
type ImageInput struct {
	ExactID        ExactResourceID `json:"-" yaml:"-"`
	Identifiers    []string        `json:"identifiers"`
	IncludeDeleted bool            `json:"include_deleted"`
}

// Validate checks that the image input has valid identifiers.
func (i *ImageInput) Validate() error {
	if i.ExactID != "" {
		return i.ExactID.validate(len(i.Identifiers) != 0)
	}
	if len(i.Identifiers) == 0 {
		return fmt.Errorf("at least one image identifier is required")
	}
	for _, identifier := range i.Identifiers {
		if strings.TrimSpace(identifier) == "" {
			return errs.New(errs.CodeValidationFailed, "image identifier must not be blank")
		}
	}
	return nil
}

// Resolve resolves all identifiers in the input to ImageItem objects.
// Delegates to image.Resolver.ResolveMany for batch resolution with
// deduplication and error collection.
func (i *ImageInput) Resolve(ctx context.Context, repo image.Repository) ([]*model.ImageItem, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	if i.ExactID != "" {
		item, err := readExact(ctx, i.ExactID, repo.Get, errs.CodeImageNotFound)
		if err != nil {
			return nil, err
		}
		if !i.IncludeDeleted && item.DeletedAt != nil {
			return nil, errs.NotFound(errs.CodeImageNotFound, string(i.ExactID))
		}
		return []*model.ImageItem{item}, nil
	}
	resolver := image.NewResolver(repo)
	result := resolver.ResolveMany(ctx, i.Identifiers, i.IncludeDeleted)
	if len(result.Items) == 0 {
		if len(result.Errors) > 0 {
			return nil, errs.NotFound(errs.CodeImageNotFound, result.Errors[0])
		}
		return nil, errs.NotFound(errs.CodeImageNotFound, "No images found matching identifiers")
	}
	if len(result.Errors) > 0 {
		return result.Items, fmt.Errorf("partial resolve failures: %s", strings.Join(result.Errors, "; "))
	}
	return result.Items, nil
}
