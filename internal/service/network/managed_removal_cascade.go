package network

import (
	"context"
	"errors"
	"maps"

	"golang.org/x/sys/unix"

	"mvmctl/internal/service/firewall"
	"mvmctl/pkg/errs"
)

func (server *ManagedNetworkServer) removeManagedNetworkCascade(
	ctx context.Context, tx *managedNetworkTransaction,
) (_ ManagedNetworkRemovalResult, returnErr error) {
	attempted := false
	defer func() {
		if !attempted && returnErr != nil {
			returnErr = managedNetworkRemovalUnattemptedError(returnErr)
		}
	}()
	result := ManagedNetworkRemovalResult{NetworkID: string(tx.key.networkID), RetiredInventory: tx.found}
	if !tx.found || tx.removed {
		attempted = true
		result.AlreadyAbsent = true
		if err := tx.completeNetworkAbsence(ctx); err != nil {
			return ManagedNetworkRemovalResult{}, err
		}
		return result, tx.clearManagedNetworkRetirement(ctx)
	}
	store, err := openFloatingIPStore(ctx, tx.store, false)
	if err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, store.release(context.WithoutCancel(ctx))) }()
	records, err := store.list(ctx)
	if err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	plan, err := newManagedNetworkRetirement(tx.record, records)
	if err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	if tx.retirement != nil && *tx.retirement != plan {
		return ManagedNetworkRemovalResult{}, networkAuthorityCorruptError("network removal inventory changed", nil)
	}
	if err := tx.verifyRemovalCascadeDelegations(ctx, records); err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	bindings, liveFloatingIPs := tx.removalCascadeBindings(records)
	if err := server.admitLiveNetworkRemoval(ctx, tx, bindings, liveFloatingIPs, tx.retirement != nil); err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	if err := tx.sealRemovalCascadeHistory(ctx, store); err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	attempted = true
	if err := publishManagedNetworkRetirement(ctx, tx.store, tx.record, plan); err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	tx.retirement = &plan
	if err := tx.firewall.ActivateNetworkRemoval(ctx); err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	if tx.priorBoot != nil {
		// Old namespace identities grant no deletion authority. Retire only exact dormant intent.
		for _, binding := range bindings {
			if err := tx.firewall.RemoveDormantNetworkFloatingIP(ctx, binding); err != nil {
				return ManagedNetworkRemovalResult{}, err
			}
		}
	}
	for _, record := range records {
		if record.NetworkID != result.NetworkID || record.Retired {
			continue
		}
		next, err := floatingIPRetirementRecord(record)
		if err != nil {
			return ManagedNetworkRemovalResult{}, err
		}
		if err := retireAdmittedFloatingIP(ctx, tx, store, record, next); err != nil {
			return ManagedNetworkRemovalResult{}, err
		}
	}
	if tx.priorBoot != nil {
		err = tx.removePriorBootNetwork(ctx)
	} else {
		err = tx.removeCurrentNetwork(ctx)
	}
	if err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	return result, tx.clearManagedNetworkRetirement(ctx)
}

// Seal retained child publications before accepting visible terminal records as durable.
func (tx *managedNetworkTransaction) sealRemovalCascadeHistory(
	ctx context.Context, resources *floatingIPStore,
) (returnErr error) {
	if resources != nil {
		if err := resources.owner.deps.fsync(ctx, resources.owner.stateFD); err != nil {
			return networkAuthorityEffectError("sync floating-IP retirement history", err)
		}
	}
	delegations, err := openFloatingIPDelegationStore(ctx, tx.store, false)
	if err != nil || delegations == nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, delegations.release(context.WithoutCancel(ctx))) }()
	return networkAuthorityEffectErrorIfPresent(
		"sync floating-IP delegation revocation history",
		delegations.owner.deps.fsync(ctx, delegations.owner.stateFD),
	)
}

// CALLER MUST HOLD: the ownership index and exact network mutation lock through retirement.
func (server *ManagedNetworkServer) admitLiveNetworkRemoval(
	ctx context.Context, tx *managedNetworkTransaction, bindings []firewall.FloatingIPBinding,
	liveFloatingIPs, inspectApplying bool,
) error {
	if server.snapshots == nil {
		return networkAuthorityCorruptError("snapshot dependency census is unavailable", nil)
	}
	if err := tx.requireNoTopologyClaims(ctx, true); err != nil {
		return err
	}
	bridgeAbsentOrDown, err := tx.observeNetworkRemovalLinks(ctx, liveFloatingIPs)
	if err != nil {
		return err
	}
	_, host, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	boot, err := readCurrentBootID(ctx)
	if err != nil {
		return err
	}
	bind := firewall.PolicyBinding{
		OwnerUID: uint32(tx.key.ownerUID), NetworkID: string(tx.key.networkID), BootID: boot,
		HostNamespace: firewall.NamespaceIdentity{Device: host.device, Inode: host.inode},
	}
	allowPristine := bridgeAbsentOrDown && len(bindings) == 0
	if inspectApplying {
		tx.firewall, err = firewall.BeginNetworkRemovalRetry(ctx, tx.mutation, bind, tx.priorBoot != nil, allowPristine)
	} else if tx.priorBoot != nil {
		tx.firewall, err = firewall.BeginHistoricalNetworkRemoval(ctx, tx.mutation, bind, allowPristine)
	} else {
		tx.firewall, err = firewall.BeginNetworkRemoval(ctx, tx.mutation, bind, allowPristine)
	}
	if err != nil {
		return err
	}
	if err := tx.firewall.VerifyNetworkRemovalCascade(ctx, tx.firewallIntent(), bindings); err != nil {
		return err
	}
	// Active sources require a retained topology. Stopped captures retain this same
	// network lock through publication, so they cannot pass a census in progress.
	return server.snapshots.RequireNoNetworkSnapshotReferences(ctx, bind.OwnerUID, bind.NetworkID)
}

func (tx *managedNetworkTransaction) removalCascadeBindings(
	records []floatingIPRecord,
) ([]firewall.FloatingIPBinding, bool) {
	var bindings []firewall.FloatingIPBinding
	live := false
	for _, record := range records {
		if record.NetworkID != string(tx.key.networkID) {
			continue
		}
		if record.Retired {
			if tx.priorBoot == nil || record.Generation <= 1 {
				continue
			}
			// Standalone historical retirement may leave its previous ownerless firewall projection.
			bindings = append(bindings, retiredFloatingIPPredecessor(record))
			continue
		}
		live = true
		bindings = append(bindings, floatingIPFirewallBinding(record, floatingIPOwner{}))
	}
	return bindings, live
}

func (tx *managedNetworkTransaction) observeNetworkRemovalLinks(
	ctx context.Context, liveFloatingIPs bool,
) (bridgeAbsentOrDown bool, err error) {
	fd, host, err := tx.host.descriptor()
	if err != nil {
		return false, err
	}
	if tx.priorBoot != nil {
		boot, err := readCurrentBootID(ctx)
		if err != nil {
			return false, err
		}
		if err := tx.observePreparedRemoval(ctx, fd, host, boot); err != nil {
			return false, err
		}
		return true, verifyNamedRouting(ctx, fd, tx.record, false)
	}
	bridge, err := tx.inspectBridge(ctx, !liveFloatingIPs)
	if err != nil {
		return false, err
	}
	if bridge != nil {
		if err := tx.requireChildless(ctx, bridge.ifIndex); err != nil {
			return false, err
		}
	}
	if liveFloatingIPs {
		if err := inspectManagedBridgeL3(ctx, tx.route, fd, tx.record); err != nil {
			return false, err
		}
	}
	if plan, named := namedRoutingFor(tx.record); named {
		if _, err := plan.inspect(ctx, newDirectRouteNetlink(), fd); err != nil {
			return false, networkAuthorityEffectError("admit named-uplink route removal", err)
		}
	}
	return bridge == nil || bridge.flags&unix.IFF_UP == 0, nil
}

func (tx *managedNetworkTransaction) verifyRemovalCascadeDelegations(
	ctx context.Context, records []floatingIPRecord,
) (returnErr error) {
	store, err := openFloatingIPDelegationStore(ctx, tx.store, false)
	if err != nil || store == nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, store.release(context.WithoutCancel(ctx))) }()
	grants, err := store.list(ctx)
	if err != nil {
		return err
	}
	reservations := make(map[string]floatingIPRecord, len(records))
	for _, record := range records {
		reservations[record.ID] = record
	}
	for _, grant := range grants {
		if grant.NetworkID != string(tx.key.networkID) || grant.State == floatingIPDelegationRevoked {
			continue
		}
		resource, found := reservations[grant.ResourceID]
		if !found || resource.NetworkID != grant.NetworkID || resource.OwnerUID != grant.OwnerUID || resource.Retired {
			return networkAuthorityCorruptError("network removal delegation differs from its live reservation", nil)
		}
	}
	return nil
}

func (tx *managedNetworkTransaction) clearManagedNetworkRetirement(ctx context.Context) (returnErr error) {
	fd, err := tx.store.deps.openAt2(
		ctx, tx.store.stateFD, managedNetworkRetirementDirectory,
		&unix.OpenHow{Flags: networkStoreDirectoryFlags, Resolve: networkStoreResolve},
	)
	if errors.Is(err, unix.ENOENT) && ctx.Err() == nil {
		return nil
	}
	if err != nil {
		return networkAuthorityEffectError("open network removal plans", err)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "close network removal plans", tx.store.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	if err := verifyNetworkStoreDirectory(
		ctx, tx.store.deps, fd, managedNetworkRetirementDirectory, tx.store.policy, networkStoreDirectoryMode, true,
	); err != nil {
		return err
	}
	if tx.retirement != nil {
		current, err := readManagedNetworkRetirement(ctx, tx.store, tx.record)
		if err != nil {
			return err
		}
		if current == nil || *current != *tx.retirement {
			return networkAuthorityCorruptError("completed network removal plan changed", nil)
		}
		if err := tx.store.deps.unlinkAt(ctx, fd, string(tx.key.networkID)+".json", 0); err != nil {
			return networkAuthorityEffectError("clear completed network removal plan", err)
		}
	}
	return networkAuthorityEffectErrorIfPresent("sync completed network removal plan", tx.store.deps.fsync(ctx, fd))
}

const managedNetworkRemovalUnattemptedDetail = "managed_network_removal_unattempted"

// Call only before the transaction can publish retirement or change network effects.
func managedNetworkRemovalUnattemptedError(cause error) error {
	domain := errs.AsDomainError(cause)
	if domain == nil {
		domain = errs.WrapMsg(errs.CodeNetworkRemoveFailed, "managed network removal preflight failed", cause)
	}
	result := *domain
	result.Err = cause
	result.Details = maps.Clone(domain.Details)
	if result.Details == nil {
		result.Details = make(map[string]any, 1)
	}
	result.Details[managedNetworkRemovalUnattemptedDetail] = true
	return &result
}
