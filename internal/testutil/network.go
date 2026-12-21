package testutil

import (
	"context"
	"sort"
	"sync"
	"time"

	"mvmctl/internal/core/network"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// NetworkRepo is an in-memory network repository for testing.
// Includes soft-delete filtering (deleted_at IS NULL, is_present = 1).
type NetworkRepo struct {
	mu          sync.RWMutex
	networks    map[string]*model.NetworkItem
	retirements map[string]map[string]bool
}

func NewNetworkRepo() *NetworkRepo {
	return &NetworkRepo{
		networks:    make(map[string]*model.NetworkItem),
		retirements: make(map[string]map[string]bool),
	}
}

// isNotDeleted returns true if the network is NOT soft-deleted.
func (r *NetworkRepo) isNotDeleted(n *model.NetworkItem) bool {
	return n.DeletedAt == nil && n.IsPresent
}

// Get returns a network by ID. Returns nil if soft-deleted.
func (r *NetworkRepo) Get(_ context.Context, id string, includeDeleted ...bool) (*model.NetworkItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n, ok := r.networks[id]
	if !ok || ((len(includeDeleted) == 0 || !includeDeleted[0]) && !r.isNotDeleted(n)) {
		return nil, nil
	}
	return n, nil
}

// GetByName returns a network by name. When includeDeleted is true, soft-deleted
// networks are also returned.
func (r *NetworkRepo) GetByName(_ context.Context, name string, includeDeleted ...bool) (*model.NetworkItem, error) {
	checkDeleted := len(includeDeleted) == 0 || !includeDeleted[0]
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, n := range r.networks {
		if n.Name == name && (!checkDeleted || r.isNotDeleted(n)) {
			return n, nil
		}
	}
	return nil, nil
}

// FindByPrefix returns networks whose ID starts with prefix.
// When includeDeleted is true, soft-deleted networks are also returned.
func (r *NetworkRepo) FindByPrefix(
	_ context.Context,
	prefix string,
	includeDeleted ...bool,
) ([]*model.NetworkItem, error) {
	checkDeleted := len(includeDeleted) == 0 || !includeDeleted[0]
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []*model.NetworkItem
	for _, n := range r.networks {
		if (!checkDeleted || r.isNotDeleted(n)) && len(n.ID) >= len(prefix) && n.ID[:len(prefix)] == prefix {
			result = append(result, n)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt < result[j].CreatedAt
	})
	return result, nil
}

// Count returns total count of all non-deleted networks.
func (r *NetworkRepo) Count(_ context.Context) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	count := 0
	for _, n := range r.networks {
		if n.DeletedAt == nil {
			count++
		}
	}
	return count, nil
}

// ListAll returns all networks ordered by created_at.
func (r *NetworkRepo) ListAll(_ context.Context) ([]*model.NetworkItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []*model.NetworkItem
	for _, n := range r.networks {
		result = append(result, n)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt < result[j].CreatedAt
	})
	return result, nil
}

func (r *NetworkRepo) Upsert(_ context.Context, n *model.NetworkItem) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.retirements[n.ID]) != 0 {
		return errs.New(errs.CodeNetworkCreateFailed, "network retirement is pending or complete")
	}
	r.networks[n.ID] = n
	return nil
}

func (r *NetworkRepo) RequireManagedNetworkAvailable(_ context.Context, id string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.retirements[id]) != 0 {
		return errs.New(errs.CodeNetworkCreateFailed, "network retirement is pending or complete")
	}
	return nil
}

func (r *NetworkRepo) ReserveManagedNetworkRemoval(_ context.Context, id, attemptID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.retirements[id] == nil {
		r.retirements[id] = make(map[string]bool)
	}
	r.retirements[id][attemptID] = true
	return nil
}

func (r *NetworkRepo) ReleaseManagedNetworkRemoval(_ context.Context, id, attemptID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if attemptID != "" {
		delete(r.retirements[id], attemptID)
	}
	return nil
}

func (r *NetworkRepo) CompleteManagedNetworkRemoval(_ context.Context, id string, retainReferences bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.retirements[id] = map[string]bool{"": true}
	if !retainReferences {
		delete(r.networks, id)
	} else if n := r.networks[id]; n != nil {
		now := time.Now().UTC().Format(time.RFC3339)
		n.DeletedAt = &now
		n.IsPresent, n.BridgeActive, n.IsDefault = false, false, false
	}
	return nil
}

func (r *NetworkRepo) ProjectManagedNetworkReady(
	_ context.Context, expected *model.NetworkItem, bridge string,
) (*model.NetworkItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.networks[expected.ID]
	if n == nil || n.DeletedAt != nil || len(r.retirements[expected.ID]) != 0 ||
		n.Subnet != expected.Subnet || n.IPv4Gateway != expected.IPv4Gateway ||
		n.NATEnabled != expected.NATEnabled || n.NATUplink != expected.NATUplink ||
		n.NATUplinkGateway != expected.NATUplinkGateway {
		return nil, nil
	}
	current := *n
	current.Bridge, current.BridgeActive, current.IsPresent = bridge, true, true
	stored := current
	r.networks[expected.ID] = &stored
	return &current, nil
}

func (r *NetworkRepo) UpdateBridgeActive(_ context.Context, networkID string, active bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n, ok := r.networks[networkID]; ok {
		n.BridgeActive = active
	}
	return nil
}

// SetDefault sets one network as default, clearing all others atomically.
func (r *NetworkRepo) SetDefault(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.retirements[id]) != 0 {
		return errs.NotFound(errs.CodeNetworkNotFound, "default network target unavailable: "+id)
	}
	// Clear existing defaults
	for _, n := range r.networks {
		if n.DeletedAt == nil {
			n.IsDefault = false
		}
	}
	// Set new default
	if n, ok := r.networks[id]; ok && n.DeletedAt == nil {
		n.IsDefault = true
	}
	return nil
}

// GetDefault returns the default network entry, or nil if not set.
func (r *NetworkRepo) GetDefault(_ context.Context) (*model.NetworkItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, n := range r.networks {
		if n.IsDefault && r.isNotDeleted(n) && len(r.retirements[n.ID]) == 0 {
			return n, nil
		}
	}
	return nil, nil
}

func (r *NetworkRepo) UpdateManyIsPresent(_ context.Context, networkIDs []string, isPresent bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range networkIDs {
		if n, ok := r.networks[id]; ok {
			n.IsPresent = isPresent
		}
	}
	return nil
}

// SoftDelete marks a network as deleted with timestamp.
func (r *NetworkRepo) SoftDelete(_ context.Context, networkID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n, ok := r.networks[networkID]; ok {
		// Use RFC3339 timestamp
		now := time.Now().UTC().Format(time.RFC3339)
		n.IsPresent = false
		n.DeletedAt = &now
	}
	return nil
}

// Delete hard-deletes a network by ID.
func (r *NetworkRepo) Delete(_ context.Context, networkID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.networks, networkID)
	return nil
}

// Ensure NetworkRepo implements network.Repository.
var _ network.Repository = (*NetworkRepo)(nil)
