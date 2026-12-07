package inputs

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"mvmctl/internal/core/kernel"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

var exactKernelRemovalID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// KernelInput is the raw input for identifying existing kernels.
type KernelInput struct {
	ExactID        ExactResourceID `json:"-" yaml:"-"`
	Identifiers    []string        `json:"identifiers"`
	Force          bool            `json:"force"`
	IncludeDeleted bool            `json:"include_deleted"`
	Generation     uint64          `json:"-" yaml:"-"`
}

// NewExactKernelRemovalInput selects one kernel by full ID and optional root generation.
func NewExactKernelRemovalInput(id string, force bool, generation uint64) (KernelInput, error) {
	if !exactKernelRemovalID.MatchString(id) {
		return KernelInput{}, errs.New(errs.CodeValidationFailed,
			"exact kernel removal requires one full 64-character lowercase hexadecimal kernel ID")
	}
	input := KernelInput{ExactID: ExactResourceID(id), Force: force, IncludeDeleted: true, Generation: generation}
	return input, input.Validate()
}

// Validate checks that the kernel input has valid identifiers.
func (i *KernelInput) Validate() error {
	if i.Generation != 0 && (!exactKernelRemovalID.MatchString(string(i.ExactID)) || i.Force) {
		return errs.New(errs.CodeValidationFailed, "kernel generation requires an exact full ID without force")
	}
	if i.ExactID != "" {
		return i.ExactID.validate(len(i.Identifiers) != 0)
	}
	if len(i.Identifiers) == 0 {
		return fmt.Errorf("at least one kernel identifier is required")
	}
	for _, ident := range i.Identifiers {
		if strings.TrimSpace(ident) == "" {
			return errs.New(errs.CodeValidationFailed, "kernel identifier must not be blank")
		}
		if len(ident) > 64 {
			return fmt.Errorf("kernel identifier too long: %q exceeds maximum length of 64 characters", ident)
		}
	}
	return nil
}

// Resolve resolves all identifiers in the input to KernelItem objects.
// Delegates to kernel.Resolver.ResolveMany for batch resolution with
// deduplication and error collection.
func (i *KernelInput) Resolve(ctx context.Context, repo kernel.Repository) ([]*model.KernelItem, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	if i.ExactID != "" {
		item, err := readExact(ctx, i.ExactID, func(ctx context.Context, id string) (*model.KernelItem, error) {
			return repo.Get(ctx, id, i.IncludeDeleted)
		}, errs.CodeKernelNotFound)
		if err != nil {
			return nil, err
		}
		return []*model.KernelItem{item}, nil
	}
	resolver := kernel.NewResolver(repo)
	result := resolver.ResolveMany(ctx, i.Identifiers, i.IncludeDeleted)
	if len(result.Items) == 0 {
		return nil, errs.NotFound(errs.CodeKernelNotFound, "No kernels found matching identifiers")
	}
	if len(result.Errors) > 0 {
		return result.Items, fmt.Errorf("partial resolve failures: %s", strings.Join(result.Errors, "; "))
	}
	return result.Items, nil
}
