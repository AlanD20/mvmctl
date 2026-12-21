package firewall

import (
	"context"
	"slices"

	"mvmctl/internal/lib/authorityfs"
	"mvmctl/internal/lib/crypto"
)

// PolicyBinding is root-observed network authority for a closed traffic-policy mutation.
type PolicyBinding struct {
	OwnerUID      uint32
	NetworkID     string
	BootID        string
	HostNamespace NamespaceIdentity
}

// BeginPolicyChange acquires the firewall suffix after the owned source-network mutation lock.
// CRITICAL: The root network service resolves this binding; unprivileged requests contain only IDs.
func BeginPolicyChange(
	ctx context.Context, mutation *authorityfs.NetworkMutation, binding PolicyBinding,
) (*MutationLease, error) {
	return beginPolicyChange(ctx, mutation, binding, generationAdmission{})
}

// BeginEndpointAbsenceCheck retains committed, current firewall authority without replaying kernel mutations.
func BeginEndpointAbsenceCheck(
	ctx context.Context, mutation *authorityfs.NetworkMutation, binding PolicyBinding,
) (*MutationLease, error) {
	return beginPolicyChange(ctx, mutation, binding, generationAdmission{committedOnly: true})
}

// BeginNetworkRemoval retains exact committed or proved pristine firewall authority without
// bootstrapping, rebinding or replaying a generation during removal admission.
func BeginNetworkRemoval(
	ctx context.Context, mutation *authorityfs.NetworkMutation, binding PolicyBinding, allowPristine bool,
) (*MutationLease, error) {
	return beginPolicyChange(ctx, mutation, binding, generationAdmission{
		committedOnly: true, allowPristine: allowPristine,
	})
}

// BeginHistoricalNetworkRemoval also admits a verified dormant firewall projection without publishing it.
func BeginHistoricalNetworkRemoval(
	ctx context.Context, mutation *authorityfs.NetworkMutation, binding PolicyBinding, allowPristine bool,
) (*MutationLease, error) {
	return beginPolicyChange(ctx, mutation, binding, generationAdmission{
		committedOnly: true, inspectPriorBoot: true, allowPristine: allowPristine,
	})
}

func beginPolicyChange(
	ctx context.Context, mutation *authorityfs.NetworkMutation, binding PolicyBinding, mode generationAdmission,
) (*MutationLease, error) {
	if ctx == nil || !generationBootIDPattern.MatchString(binding.BootID) || binding.HostNamespace.Device == 0 ||
		binding.HostNamespace.Inode == 0 {
		return nil, generationAuthorityError("firewall policy authority binding is incomplete", nil, nil)
	}
	return beginMutationWithAdmission(ctx, mutation, EndpointBinding{
		OwnerUID:      binding.OwnerUID,
		NetworkID:     binding.NetworkID,
		BootID:        binding.BootID,
		HostNamespace: binding.HostNamespace,
	}, mode)
}

// ActivateNetworkRemoval performs only the historical reconciliation or replay admitted by preflight.
func (lease *MutationLease) ActivateNetworkRemoval(ctx context.Context) error {
	if lease == nil || lease.state == nil {
		return generationAuthorityError("firewall network lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := state.ready(ctx); err != nil {
		return err
	}
	if !state.removalAdmitted {
		return generationAuthorityError("network removal has not admitted firewall effects", nil, nil)
	}
	if state.pendingRemoval != nil {
		return state.replayPendingNetworkRemoval(ctx)
	}
	return state.retirePendingPriorBoot(ctx)
}

// CALLER MUST HOLD: state.mu and admit the exact retirement before publishing the reset.
func (state *mutationLeaseState) retirePendingPriorBoot(ctx context.Context) error {
	if !state.pendingPriorBoot {
		return nil
	}
	persistent := state.persistent.state
	persistent.mu.Lock()
	binding := generationRecordBinding{bootID: state.binding.BootID, namespace: state.network.identity}
	current, evidence, err := state.network.retirePriorBootRecord(
		ctx, state.store, binding, persistent.record, persistent.evidence,
	)
	if err == nil {
		persistent.record, persistent.evidence = current, evidence
	}
	persistent.mu.Unlock()
	if err != nil {
		state.uncertain = true
		return err
	}
	state.pendingPriorBoot = false
	return state.loadIntent(ctx, true)
}

// ApplyVMTrafficGrant installs one exact directional owned-VM grant and freshly verifies the full generation.
func (lease *MutationLease) ApplyVMTrafficGrant(ctx context.Context, grant VMTrafficGrant) error {
	_, err := lease.EnsureVMTrafficGrant(ctx, grant, "", "")
	return err
}

// EnsureVMTrafficGrant compares ownership while retaining the existing mutation lease.
func (lease *MutationLease) EnsureVMTrafficGrant(
	ctx context.Context,
	grant VMTrafficGrant,
	claim, expected string,
) (PolicyReceipt, error) {
	if lease == nil || lease.state == nil {
		return PolicyReceipt{}, generationAuthorityError("firewall policy lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := state.ready(ctx); err != nil {
		return PolicyReceipt{}, err
	}
	source, err := state.ownedEndpoint(grant.SourceVMID)
	if err != nil {
		return PolicyReceipt{}, err
	}
	if _, err := state.ownedEndpoint(grant.DestinationVMID); err != nil {
		return PolicyReceipt{}, err
	}
	if source.NetworkID != state.binding.NetworkID {
		return PolicyReceipt{}, generationAuthorityError(
			"VM policy source differs from retained network lock",
			nil,
			nil,
		)
	}
	target := cloneIntent(state.intent)
	for index, existing := range target.VMGrants {
		if existing.ID == grant.ID {
			grant.ClaimID, grant.Incarnation = existing.ClaimID, existing.Incarnation
			if existing != grant {
				return PolicyReceipt{}, generationAuthorityError("existing VM policy intent differs", nil, nil)
			}
			if expected != "" && existing.Incarnation != expected {
				return PolicyReceipt{}, policyOwnershipConflict()
			}
			if existing.Incarnation == "" {
				existing.Incarnation = crypto.UUIDV4()
				target.VMGrants[index] = existing
			}
			return PolicyReceipt{
				Incarnation: existing.Incarnation,
				ClaimID:     existing.ClaimID,
				WasCreated:  claim != "" && existing.ClaimID == claim,
			}, state.applyIntent(ctx, target)
		}
	}
	if expected != "" {
		return PolicyReceipt{}, policyOwnershipConflict()
	}
	grant.Incarnation, grant.ClaimID = crypto.UUIDV4(), claim
	target.VMGrants = append(target.VMGrants, grant)
	if err := state.applyIntent(ctx, target); err != nil {
		return PolicyReceipt{}, err
	}
	return PolicyReceipt{Incarnation: grant.Incarnation, ClaimID: claim, WasCreated: claim != ""}, nil
}

// ApplyNetworkTrafficGrant installs one owned-network to owned-VM grant, including same-network traffic.
func (lease *MutationLease) ApplyNetworkTrafficGrant(ctx context.Context, grant NetworkTrafficGrant) error {
	_, err := lease.EnsureNetworkTrafficGrant(ctx, grant, "", "")
	return err
}

// EnsureNetworkTrafficGrant compares ownership while retaining the existing mutation lease.
func (lease *MutationLease) EnsureNetworkTrafficGrant(
	ctx context.Context,
	grant NetworkTrafficGrant,
	claim, expected string,
) (PolicyReceipt, error) {
	if lease == nil || lease.state == nil {
		return PolicyReceipt{}, generationAuthorityError("firewall policy lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := state.ready(ctx); err != nil {
		return PolicyReceipt{}, err
	}
	if err := state.ownedNetwork(grant.SourceNetworkID); err != nil {
		return PolicyReceipt{}, err
	}
	if _, err := state.ownedEndpoint(grant.DestinationVMID); err != nil {
		return PolicyReceipt{}, err
	}
	target := cloneIntent(state.intent)
	for index, existing := range target.NetworkGrants {
		if existing.ID == grant.ID {
			grant.ClaimID, grant.Incarnation = existing.ClaimID, existing.Incarnation
			if existing != grant {
				return PolicyReceipt{}, generationAuthorityError("existing network policy intent differs", nil, nil)
			}
			if expected != "" && existing.Incarnation != expected {
				return PolicyReceipt{}, policyOwnershipConflict()
			}
			if existing.Incarnation == "" {
				existing.Incarnation = crypto.UUIDV4()
				target.NetworkGrants[index] = existing
			}
			return PolicyReceipt{
				Incarnation: existing.Incarnation,
				ClaimID:     existing.ClaimID,
				WasCreated:  claim != "" && existing.ClaimID == claim,
			}, state.applyIntent(ctx, target)
		}
	}
	if expected != "" {
		return PolicyReceipt{}, policyOwnershipConflict()
	}
	grant.Incarnation, grant.ClaimID = crypto.UUIDV4(), claim
	target.NetworkGrants = append(target.NetworkGrants, grant)
	if err := state.applyIntent(ctx, target); err != nil {
		return PolicyReceipt{}, err
	}
	return PolicyReceipt{Incarnation: grant.Incarnation, ClaimID: claim, WasCreated: claim != ""}, nil
}

// RemoveVMTrafficGrant revokes a root-stored owned VM grant before desired-state deletion.
func (lease *MutationLease) RemoveVMTrafficGrant(ctx context.Context, policyID string) error {
	return lease.RemoveOwnedVMTrafficGrant(ctx, policyID, "", "")
}

// RemoveOwnedVMTrafficGrant conditionally removes only the recorded incarnation and claim.
func (lease *MutationLease) RemoveOwnedVMTrafficGrant(ctx context.Context, policyID, claim, expected string) error {
	if lease == nil || lease.state == nil {
		return generationAuthorityError("firewall policy lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := state.ready(ctx); err != nil {
		return err
	}
	target := cloneIntent(state.intent)
	for _, existing := range target.VMGrants {
		if existing.ID != policyID {
			continue
		}
		if !matchesTrafficPolicyRemoval(existing.ClaimID, existing.Incarnation, claim, expected) {
			return policyOwnershipConflict()
		}
		source, err := state.ownedEndpoint(existing.SourceVMID)
		if err != nil {
			return err
		}
		if _, err := state.ownedEndpoint(existing.DestinationVMID); err != nil {
			return err
		}
		if source.NetworkID != state.binding.NetworkID {
			return generationAuthorityError("VM revocation source differs from retained network lock", nil, nil)
		}
	}
	target.VMGrants = slices.DeleteFunc(
		target.VMGrants,
		func(grant VMTrafficGrant) bool { return grant.ID == policyID },
	)
	return state.applyIntent(ctx, target)
}

// RemoveNetworkTrafficGrant revokes a root-stored owned network grant before desired-state deletion.
func (lease *MutationLease) RemoveNetworkTrafficGrant(ctx context.Context, policyID string) error {
	return lease.RemoveOwnedNetworkTrafficGrant(ctx, policyID, "", "")
}

// RemoveOwnedNetworkTrafficGrant conditionally removes only the recorded incarnation and claim.
func (lease *MutationLease) RemoveOwnedNetworkTrafficGrant(
	ctx context.Context,
	policyID, claim, expected string,
) error {
	if lease == nil || lease.state == nil {
		return generationAuthorityError("firewall policy lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := state.ready(ctx); err != nil {
		return err
	}
	target := cloneIntent(state.intent)
	for _, existing := range target.NetworkGrants {
		if existing.ID != policyID {
			continue
		}
		if !matchesTrafficPolicyRemoval(existing.ClaimID, existing.Incarnation, claim, expected) {
			return policyOwnershipConflict()
		}
		if err := state.ownedNetwork(existing.SourceNetworkID); err != nil {
			return err
		}
		if _, err := state.ownedEndpoint(existing.DestinationVMID); err != nil {
			return err
		}
	}
	target.NetworkGrants = slices.DeleteFunc(
		target.NetworkGrants,
		func(grant NetworkTrafficGrant) bool { return grant.ID == policyID },
	)
	return state.applyIntent(ctx, target)
}

// ApplyHostService grants a fixed root service on the retained managed network.
func (lease *MutationLease) ApplyHostService(ctx context.Context, service HostServiceIntent) error {
	if lease == nil || lease.state == nil {
		return generationAuthorityError("firewall policy lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := state.ready(ctx); err != nil {
		return err
	}
	if err := state.ownedNetwork(service.SourceNetworkID); err != nil {
		return err
	}
	target := cloneIntent(state.intent)
	for _, existing := range target.HostServices {
		if existing.ID == service.ID {
			if existing != service {
				return generationAuthorityError("existing host service intent differs", nil, nil)
			}
			return state.applyIntent(ctx, target)
		}
	}
	target.HostServices = append(target.HostServices, service)
	return state.applyIntent(ctx, target)
}

// VerifyNetworkRemovable checks durable network removal blockers before the caller changes any links.
func (lease *MutationLease) VerifyNetworkRemovable(ctx context.Context, network NetworkIntent) error {
	if lease == nil || lease.state == nil {
		return generationAuthorityError("firewall network lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.uncertain {
		return generationAuthorityError("firewall network removal requires reconciled generation authority", nil, nil)
	}
	if err := state.ready(ctx); err != nil {
		return err
	}
	return state.requireRemovableNetwork(network)
}

// VerifyNetworkRemovalCascade admits only the unowned floating bindings selected by retained root records.
// An already absent binding may represent a prior effect; an unknown or changed binding always refuses.
func (lease *MutationLease) VerifyNetworkRemovalCascade(
	ctx context.Context, network NetworkIntent, bindings []FloatingIPBinding,
) error {
	if lease == nil || lease.state == nil {
		return generationAuthorityError("firewall network lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	state.removalAdmitted = false
	if state.uncertain {
		return generationAuthorityError("firewall network removal requires reconciled generation authority", nil, nil)
	}
	if err := state.ready(ctx); err != nil {
		return err
	}
	if err := state.requireNetworkRemovalDependencies(network); err != nil {
		return err
	}
	if err := state.verifyCascadeFloatingIPBindings(network, bindings); err != nil {
		return err
	}
	if !state.removalHistorical {
		for _, binding := range bindings {
			// A current-boot retry may have to restore an ownerless fence before verifying exact flows.
			if _, err := state.floatingIPOwnershipIntent(binding, false); err != nil {
				return err
			}
		}
	}
	if err := state.verifyPendingNetworkRemoval(network, bindings); err != nil {
		return err
	}
	if err := verifyExactCommittedGeneration(ctx, state.network.kernel, state.compiled); err != nil {
		return err
	}
	state.removalAdmitted = true
	return nil
}

func (state *mutationLeaseState) verifyCascadeFloatingIPBindings(
	network NetworkIntent, bindings []FloatingIPBinding,
) error {
	selected := make(map[string]FloatingIPBinding, len(bindings))
	for _, binding := range bindings {
		if binding.NetworkID != network.NetworkID || binding.OwnerUID != network.OwnerUID ||
			binding.OwnerVMID != "" || binding.OwnerLaunchGeneration != 0 || binding.Lifetime != "" ||
			binding.LeaseDuration != 0 || binding.Generation == 0 || !validResourceID(binding.ID) ||
			!binding.IPv4.Is4() || !binding.IPv4.IsPrivate() {
			return generationAuthorityError(
				"network removal floating-IP plan is not exact ownerless authority",
				nil,
				nil,
			)
		}
		if _, exists := selected[binding.ID]; exists {
			return generationAuthorityError("network removal floating-IP plan contains a duplicate identity", nil, nil)
		}
		selected[binding.ID] = binding
	}
	for _, current := range state.intent.FloatingIPs {
		if current.NetworkID == network.NetworkID && current != selected[current.ID] {
			return generationAuthorityError("network removal contains an unadmitted firewall floating IP", nil, nil)
		}
	}
	return nil
}

// RemoveNetwork removes exact network firewall intent after the network removal blockers are cleared.
func (lease *MutationLease) RemoveNetwork(ctx context.Context, network NetworkIntent) error {
	if lease == nil || lease.state == nil {
		return generationAuthorityError("firewall network lease is unavailable", nil, nil)
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if err := state.ready(ctx); err != nil {
		return err
	}
	if err := state.requireRemovableNetwork(network); err != nil {
		return err
	}
	if state.persistent.state.pristine != nil {
		if !state.removalAdmitted {
			return generationAuthorityError("pristine firewall removal has not admitted effects", nil, nil)
		}
		return verifyExactCommittedGeneration(ctx, state.network.kernel, state.compiled)
	}
	return state.applyIntent(ctx, networkRemovalTarget(state.intent, network.NetworkID))
}

func networkRemovalTarget(intent Intent, networkID string) Intent {
	target := cloneIntent(intent)
	target.Networks = slices.DeleteFunc(
		target.Networks,
		func(existing NetworkIntent) bool { return existing.NetworkID == networkID },
	)
	target.ActiveNetworks = slices.DeleteFunc(
		target.ActiveNetworks,
		func(id string) bool { return id == networkID },
	)
	target.NetworkGrants = slices.DeleteFunc(
		target.NetworkGrants,
		func(grant NetworkTrafficGrant) bool { return grant.SourceNetworkID == networkID },
	)
	target.HostServices = slices.DeleteFunc(
		target.HostServices,
		func(service HostServiceIntent) bool { return service.SourceNetworkID == networkID },
	)
	target.NetworkHostGrants = slices.DeleteFunc(target.NetworkHostGrants,
		func(grant NetworkHostTrafficGrant) bool { return grant.SourceNetworkID == networkID })
	removeFloatingIPNetworkSourcePolicies(&target, networkID)
	return target
}

// CALLER MUST HOLD: state.mu.
func (state *mutationLeaseState) requireRemovableNetwork(network NetworkIntent) error {
	if network.OwnerUID != state.binding.OwnerUID || network.NetworkID != state.binding.NetworkID {
		return generationAuthorityError("firewall network removal binding differs", nil, nil)
	}
	if err := requireFloatingIPNetworkAbsent(state.intent, network.NetworkID); err != nil {
		return err
	}
	return state.requireNetworkRemovalDependencies(network)
}

// CALLER MUST HOLD: state.mu.
func (state *mutationLeaseState) requireNetworkRemovalDependencies(network NetworkIntent) error {
	if network.OwnerUID != state.binding.OwnerUID || network.NetworkID != state.binding.NetworkID {
		return generationAuthorityError("firewall network removal binding differs", nil, nil)
	}
	for _, endpoint := range state.intent.Endpoints {
		if endpoint.NetworkID == network.NetworkID {
			return generationAuthorityError("firewall network still has VM endpoints", nil, nil)
		}
	}
	for _, reservation := range state.intent.Reservations {
		if reservation.NetworkID == network.NetworkID {
			return generationAuthorityError("firewall network still has durable VM reservations", nil, nil)
		}
	}
	for _, existing := range state.intent.Networks {
		if existing.NetworkID == network.NetworkID && existing != network {
			return generationAuthorityError("firewall network intent was replaced", nil, nil)
		}
	}
	return nil
}

// CALLER MUST HOLD: state.mu.
func (state *mutationLeaseState) ownedEndpoint(vmID string) (EndpointReservation, error) {
	for _, endpoint := range state.intent.Reservations {
		if endpoint.VMID != vmID {
			continue
		}
		if endpoint.OwnerUID != state.binding.OwnerUID {
			return EndpointReservation{}, generationAuthorityError(
				"traffic policy endpoint authority differs",
				nil,
				nil,
			)
		}
		return endpoint, nil
	}
	return EndpointReservation{}, generationAuthorityError(
		"traffic policy endpoint has no root-owned durable reservation",
		nil,
		nil,
	)
}

// CALLER MUST HOLD: state.mu.
func (state *mutationLeaseState) ownedNetwork(networkID string) error {
	if networkID != state.binding.NetworkID {
		return generationAuthorityError("traffic policy source differs from retained network lock", nil, nil)
	}
	for _, network := range state.intent.Networks {
		if network.NetworkID == networkID && network.OwnerUID == state.binding.OwnerUID {
			return nil
		}
	}
	return generationAuthorityError("traffic policy network is not registered in the root generation", nil, nil)
}
