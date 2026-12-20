package key

import (
	"context"

	"mvmctl/internal/lib/model"
)

// Repository defines all database operations for SSH keys.
type Repository interface {
	Get(ctx context.Context, id string) (*model.SSHKeyItem, error)

	// GetByName returns an SSH key by name, or nil if not found.
	GetByName(ctx context.Context, name string) (*model.SSHKeyItem, error)

	// FindByPrefix returns all SSH keys whose ID starts with prefix.
	FindByPrefix(ctx context.Context, prefix string) ([]*model.SSHKeyItem, error)

	// Count returns the total count of all SSH keys.
	Count(ctx context.Context) (int, error)

	// List returns all SSH keys ordered by created_at.
	List(ctx context.Context) ([]*model.SSHKeyItem, error)

	// Upsert inserts a key or updates its existing fingerprint.
	Upsert(ctx context.Context, key *model.SSHKeyItem) error

	// Replace publishes a key only if the expected name and file owner still match.
	// A nil previous record requires an unused name and fingerprint.
	Replace(ctx context.Context, previous, next *model.SSHKeyItem) error

	// UpdateManyIsPresent bulk updates the is_present flag for multiple keys.
	UpdateManyIsPresent(ctx context.Context, ids []string, present bool) error

	// Retire removes an unchanged, unreferenced key. Before optional file
	// cleanup it commits the unavailable owner for retry. Cleanup runs under
	// the catalog writer and must not query the repository.
	Retire(ctx context.Context, expected *model.SSHKeyItem, removeFiles func(context.Context) error) error

	// SetDefault sets an SSH key as default (does NOT clear other defaults).
	SetDefault(ctx context.Context, id string) error

	// GetDefaults returns all SSH keys marked as default.
	GetDefaults(ctx context.Context) ([]*model.SSHKeyItem, error)

	// ClearDefaults clears all default SSH keys.
	ClearDefaults(ctx context.Context) error
}

func sameCatalogKeyOwner(first, second *model.SSHKeyItem) bool {
	if first == nil || second == nil {
		return first == second
	}
	return first.ID == second.ID && first.Name == second.Name && first.Fingerprint == second.Fingerprint &&
		first.PublicKeyPath == second.PublicKeyPath && first.ManagedKeyIdentity == second.ManagedKeyIdentity &&
		sameNullablePath(first.PrivateKeyPath, second.PrivateKeyPath)
}

func keyReplacementRetiresReference(current, next *model.SSHKeyItem) bool {
	return current.ID != next.ID || current.PublicKeyPath != next.PublicKeyPath ||
		!sameNullablePath(current.PrivateKeyPath, next.PrivateKeyPath)
}

func sameNullablePath(first, second *string) bool {
	if first == nil || second == nil {
		return first == second
	}
	return *first == *second
}
