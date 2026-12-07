package network

import (
	"context"
	"errors"

	"mvmctl/internal/service/firewall"
)

// projectNetworkAndFloatingIPReservations drains retired bindings before applying the network and
// projecting stable ownerless reservations. Current owned metadata is observed without reactivating it.
func (tx *managedNetworkTransaction) projectNetworkAndFloatingIPReservations(ctx context.Context) (returnErr error) {
	store, err := openFloatingIPStore(ctx, tx.store, false)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, store.release(context.WithoutCancel(ctx))) }()
	records, err := store.listRecoveringStages(ctx)
	if err != nil {
		return err
	}
	// A prior rename can be visible even when the publication-directory sync failed.
	for _, record := range records {
		if record.NetworkID == string(tx.key.networkID) && (record.Retired || record.Phase == floatingIPUnassociated) {
			if err := store.seal(ctx, record); err != nil {
				return err
			}
		}
	}
	if err := tx.reconcileRetiredFloatingIPs(ctx, records); err != nil {
		return err
	}
	if err := tx.firewall.ApplyNetwork(ctx, tx.firewallIntent()); err != nil {
		return err
	}
	for _, record := range records {
		if record.NetworkID != string(tx.key.networkID) || record.Retired {
			continue
		}
		if record.OwnerUID != uint32(tx.key.ownerUID) {
			return networkAuthorityCorruptError("floating-IP projection owner differs", nil)
		}
		if record.Phase != floatingIPUnassociated && record.Owner.BootID != tx.record.bootID {
			history, fenced, err := priorBootFloatingIPBindings(record, tx.record.bootID)
			if err != nil {
				return err
			}
			if err := tx.firewall.VerifyDormantFloatingIP(ctx, history, fenced); err != nil {
				return err
			}
			continue
		}
		binding, project, err := floatingIPReservationProjection(
			record, uint32(tx.key.ownerUID), string(tx.key.networkID), tx.record.bootID,
		)
		if err != nil {
			return err
		}
		if project {
			if err := tx.firewall.FenceFloatingIP(ctx, binding); err != nil {
				return err
			}
		} else {
			observed, err := tx.firewall.ObserveFloatingIPLease(ctx, record.ID, record.Generation)
			if err != nil {
				return err
			}
			if observed.Binding != binding {
				return networkAuthorityCorruptError("owned floating-IP projection differs", nil)
			}
		}
	}
	return nil
}

func (tx *managedNetworkTransaction) reconcileRetiredFloatingIPs(
	ctx context.Context, records []floatingIPRecord,
) error {
	var bindings []firewall.FloatingIPBinding
	for _, record := range records {
		if !record.Retired || record.NetworkID != string(tx.key.networkID) {
			continue
		}
		if record.OwnerUID != uint32(tx.key.ownerUID) || record.Generation <= 1 {
			return networkAuthorityCorruptError("floating-IP retirement predecessor differs", nil)
		}
		bindings = append(bindings, retiredFloatingIPPredecessor(record))
	}
	if len(bindings) == 0 {
		return nil
	}
	return tx.firewall.ReconcileRetiredFloatingIPs(ctx, bindings)
}

func retiredFloatingIPPredecessor(record floatingIPRecord) firewall.FloatingIPBinding {
	binding := floatingIPFirewallBinding(record, floatingIPOwner{})
	binding.Generation--
	return binding
}

func floatingIPReservationProjection(
	record floatingIPRecord, ownerUID uint32, networkID, bootID string,
) (firewall.FloatingIPBinding, bool, error) {
	if err := validateFloatingIPRecord(record); err != nil {
		return firewall.FloatingIPBinding{}, false, err
	}
	if record.OwnerUID != ownerUID || record.NetworkID != networkID {
		return firewall.FloatingIPBinding{}, false, networkAuthorityCorruptError(
			"floating-IP projection scope differs",
			nil,
		)
	}
	if record.Retired {
		return firewall.FloatingIPBinding{}, false, nil
	}
	if record.Phase == floatingIPUnassociated {
		return floatingIPFirewallBinding(record, floatingIPOwner{}), true, nil
	}
	if record.Phase == floatingIPOwned && record.Owner.BootID == bootID {
		return floatingIPFirewallBinding(record, record.Owner), false, nil
	}
	return firewall.FloatingIPBinding{}, false, networkAuthorityCorruptError(
		"floating-IP projection requires ownership recovery", nil)
}
