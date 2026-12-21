package inputs

import (
	"context"
	"fmt"
	"strings"

	"mvmctl/internal/core/vm"
	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// VolumeInput specifies volume input.
type VolumeInput struct {
	ExactID           ExactResourceID `json:"-" yaml:"-"`
	Identifiers       []string        `json:"identifiers,omitempty"`
	VMIdentifier      string          `json:"vm_identifier,omitempty"`
	ExpectedCreatedAt *string         `json:"-" yaml:"-"`
}

// Validate checks that the volume input has valid identifiers.
func (i *VolumeInput) Validate() error {
	if i.ExpectedCreatedAt != nil && i.ExactID == "" {
		return errs.New(errs.CodeValidationFailed, "expected creation time requires an exact volume ID")
	}
	if i.ExactID != "" {
		return i.ExactID.validate(len(i.Identifiers) != 0)
	}
	if len(i.Identifiers) == 0 {
		return fmt.Errorf("at least one volume identifier is required")
	}
	for _, identifier := range i.Identifiers {
		if strings.TrimSpace(identifier) == "" {
			return errs.New(errs.CodeValidationFailed, "volume identifier must not be blank")
		}
	}
	return nil
}

// Resolve resolves all identifiers in the input to VolumeItem objects.
// Delegates to volume.Resolver.ResolveMany for batch resolution with
// deduplication and error collection.
func (i *VolumeInput) Resolve(ctx context.Context, repo volume.Repository) ([]*model.VolumeItem, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	if i.ExactID != "" {
		item, err := i.ResolveOne(ctx, repo)
		if err != nil {
			return nil, err
		}
		return []*model.VolumeItem{item}, nil
	}
	resolver := volume.NewResolver(repo)
	result := resolver.ResolveMany(ctx, i.Identifiers)
	if len(result.Errors) > 0 && len(result.Volumes) == 0 {
		return nil, fmt.Errorf("failed to resolve volumes: %s", strings.Join(result.Errors, "; "))
	}
	if len(result.Errors) > 0 {
		return result.Volumes, fmt.Errorf("partial resolve failures: %s", strings.Join(result.Errors, "; "))
	}
	return result.Volumes, nil
}

// ResolveRaw resolves the complete input and rejects unsupported data-volume formats.
// Partial resolution must not allow a VM to launch with missing drives.
func (i *VolumeInput) ResolveRaw(ctx context.Context, repo volume.Repository) ([]*model.VolumeItem, error) {
	volumes, err := i.Resolve(ctx, repo)
	if err != nil {
		if domainErr := errs.AsDomainError(err); domainErr != nil && domainErr.Code == errs.CodeValidationFailed {
			return nil, err
		}
		return nil, errs.WrapMsg(errs.CodeVolumeNotFound, "failed to resolve data volumes", err)
	}
	for _, vol := range volumes {
		if vol.Format != model.VolumeFormatRaw {
			return nil, errs.New(errs.CodeValidationFailed,
				fmt.Sprintf("volume '%s' has unsupported data-volume format %q; only raw is supported",
					vol.Name, vol.Format),
				errs.WithClass(errs.ClassValidation))
		}
	}
	return volumes, nil
}

// ResolveVM resolves the VMIdentifier to a single VMItem.
// Delegates to vm.Resolver.Resolve which tries name, IP, MAC, or ID prefix.
func (i *VolumeInput) ResolveVM(ctx context.Context, repo vm.Repository) (*model.VMItem, error) {
	if i.VMIdentifier == "" {
		return nil, fmt.Errorf("VM identifier is required")
	}
	resolver := vm.NewResolver(repo)
	vmItem, err := resolver.Resolve(ctx, i.VMIdentifier)
	if err != nil {
		return nil, errs.NotFound(errs.CodeVMNotFound, fmt.Sprintf("VM not found: %v", err))
	}
	return vmItem, nil
}

// ResolveOne preserves typed absence for single-resource lookups.
func (i VolumeInput) ResolveOne(ctx context.Context, repo volume.Repository) (*model.VolumeItem, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	if i.ExactID != "" {
		item, err := readExact(ctx, i.ExactID, repo.Get, errs.CodeVolumeNotFound)
		if err == nil && i.ExpectedCreatedAt != nil && item.CreatedAt != *i.ExpectedCreatedAt {
			return nil, errs.New(
				errs.CodeVolumeError,
				"selected volume was replaced",
				errs.WithClass(errs.ClassConflict),
			)
		}
		return item, err
	}
	if len(i.Identifiers) != 1 {
		return nil, fmt.Errorf("expected exactly one volume identifier")
	}
	return volume.NewResolver(repo).Resolve(ctx, i.Identifiers[0])
}
