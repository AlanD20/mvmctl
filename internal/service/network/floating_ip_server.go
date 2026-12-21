package network

import (
	"context"
	"net/netip"

	"mvmctl/internal/service/firewall"
	"mvmctl/pkg/errs"
)

// FloatingIPServer owns durable address reservations under managed-network mutation authority.
// It is not a guest RPC endpoint; ownerUID comes from the authenticated privileged-dispatch peer.
type FloatingIPServer struct{}

// NewFloatingIPServer constructs the root-side resource service.
func NewFloatingIPServer() *FloatingIPServer { return &FloatingIPServer{} }

// CreateFloatingIP reserves an address before projecting any operator-owned metadata.
func (server *FloatingIPServer) CreateFloatingIP(
	ctx context.Context, ownerUID uint32, request FloatingIPCreateRequest,
) (_ FloatingIPResult, returnErr error) {
	if err := request.Validate(); err != nil {
		return FloatingIPResult{}, err
	}
	tx, err := acquireManagedNetworkTransaction(ctx, ownerUID, NetworkID(request.NetworkID))
	if err != nil {
		return FloatingIPResult{}, err
	}
	defer func() { returnErr = tx.release(ctx, returnErr) }()
	if err := admitFloatingIPNetwork(ctx, tx); err != nil {
		return FloatingIPResult{}, err
	}
	store, err := openFloatingIPStore(ctx, tx.store, true)
	if err != nil {
		return FloatingIPResult{}, err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"release floating-IP store",
			store.release(context.WithoutCancel(ctx)),
		)
	}()
	records, err := store.list(ctx)
	if err != nil {
		return FloatingIPResult{}, err
	}
	reserved, err := primaryIPv4Reservations(ctx, tx.store, tx.key.networkID)
	if err != nil {
		return FloatingIPResult{}, err
	}
	stopped, err := tx.firewall.ReservedNetworkIPv4(ctx)
	if err != nil {
		return FloatingIPResult{}, err
	}
	reserved = append(reserved, stopped...)
	var existing *floatingIPRecord
	for _, record := range records {
		if record.ID == request.ID {
			if record.Retired || record.NetworkID != request.NetworkID || record.Name != request.Name ||
				(request.IPv4 != "" && record.IPv4 != request.IPv4) {
				return FloatingIPResult{}, errs.New(
					errs.CodeNetworkAlreadyExists,
					"floating-IP identity is retired or has different intent",
				)
			}
			existing = &record
			continue
		}
		if record.Retired {
			continue
		}
		if record.NetworkID == request.NetworkID && record.Name == request.Name {
			return FloatingIPResult{}, errs.New(errs.CodeNetworkAlreadyExists, "floating-IP name is already reserved")
		}
		if record.NetworkID == request.NetworkID {
			reserved = append(reserved, netip.MustParseAddr(record.IPv4))
		}
	}
	if existing != nil {
		if _, err := selectFloatingIPv4(tx.record.configuration.l3, existing.IPv4, reserved); err != nil {
			return FloatingIPResult{}, err
		}
		return tx.finishFloatingIPCreation(ctx, store, *existing)
	}
	address, err := selectFloatingIPv4(tx.record.configuration.l3, request.IPv4, reserved)
	if err != nil {
		return FloatingIPResult{}, err
	}
	record := floatingIPRecord{
		Schema: floatingIPRecordSchema, OwnerUID: ownerUID, ID: request.ID, NetworkID: request.NetworkID,
		Name: request.Name, IPv4: address.value.String(), Generation: 1, Revision: 1, Phase: floatingIPUnassociated,
	}
	if err := store.persist(ctx, record, nil); err != nil {
		return FloatingIPResult{}, err
	}
	return tx.finishFloatingIPCreation(ctx, store, record)
}

func (tx *managedNetworkTransaction) finishFloatingIPCreation(
	ctx context.Context, store *floatingIPStore, record floatingIPRecord,
) (FloatingIPResult, error) {
	if record.Phase != floatingIPUnassociated && record.Phase != floatingIPOwned {
		return FloatingIPResult{}, networkAuthorityCorruptError(
			"floating-IP creation retry requires root recovery",
			nil,
		)
	}
	if err := store.seal(ctx, record); err != nil {
		return FloatingIPResult{}, err
	}
	if record.Phase == floatingIPUnassociated {
		if err := tx.firewall.FenceFloatingIP(ctx, floatingIPFirewallBinding(record, floatingIPOwner{})); err != nil {
			return FloatingIPResult{}, err
		}
	}
	return record.result(), nil
}

// RemoveFloatingIP retires a reservation. A retained tombstone prevents stale create replay.
func (server *FloatingIPServer) RemoveFloatingIP(
	ctx context.Context, ownerUID uint32, request FloatingIPRemoveRequest,
) (_ FloatingIPResult, returnErr error) {
	if err := request.Validate(); err != nil {
		return FloatingIPResult{}, err
	}
	tx, err := acquireManagedNetworkTransaction(ctx, ownerUID, NetworkID(request.NetworkID))
	if err != nil {
		return FloatingIPResult{}, err
	}
	defer func() { returnErr = tx.release(ctx, returnErr) }()
	return retireFloatingIP(ctx, tx, request)
}

func retireFloatingIP(
	ctx context.Context, tx *managedNetworkTransaction, request FloatingIPRemoveRequest,
) (_ FloatingIPResult, returnErr error) {
	store, err := openFloatingIPStore(ctx, tx.store, false)
	if err != nil {
		return FloatingIPResult{}, err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"release floating-IP store",
			store.release(context.WithoutCancel(ctx)),
		)
	}()
	if store == nil {
		return FloatingIPResult{}, errs.NotFound(errs.CodeNetworkNotFound, request.ID)
	}
	record, _, _, found, err := store.read(ctx, request.ID)
	if err != nil {
		return FloatingIPResult{}, err
	}
	if !found || record.NetworkID != request.NetworkID {
		return FloatingIPResult{}, errs.NotFound(errs.CodeNetworkNotFound, request.ID)
	}
	if record.Retired {
		if request.ExpectedGeneration != record.Generation &&
			(request.ExpectedGeneration == ^uint64(0) || request.ExpectedGeneration+1 != record.Generation) {
			return FloatingIPResult{}, networkAuthorityValidationError("floating-IP removal generation is stale")
		}
		if err := store.seal(ctx, record); err != nil {
			return FloatingIPResult{}, err
		}
		return record.result(), nil
	}
	if record.Generation != request.ExpectedGeneration || record.Generation == ^uint64(0) {
		return FloatingIPResult{}, networkAuthorityValidationError(
			"floating-IP removal generation is stale or exhausted",
		)
	}
	next, err := floatingIPRetirementRecord(record)
	if err != nil {
		return FloatingIPResult{}, err
	}
	if err := admitFloatingIPRetirement(ctx, tx, record); err != nil {
		return FloatingIPResult{}, err
	}
	if tx.priorBoot != nil {
		binding := floatingIPFirewallBinding(record, floatingIPOwner{})
		if err := tx.firewall.RetireUnassociatedFloatingIPAfterReboot(ctx, binding); err != nil {
			return FloatingIPResult{}, err
		}
	}
	if err := retireAdmittedFloatingIP(ctx, tx, store, record, next); err != nil {
		return FloatingIPResult{}, err
	}
	return next.result(), nil
}

func retireAdmittedFloatingIP(
	ctx context.Context, tx *managedNetworkTransaction, store *floatingIPStore, record, next floatingIPRecord,
) error {
	if err := retireFloatingIPResourceDelegations(ctx, tx, record); err != nil {
		return err
	}
	if tx.priorBoot == nil {
		if _, err := recoverFloatingIPOwnership(ctx, tx, store, record); err != nil {
			return err
		}
		if err := tx.firewall.RemoveFloatingIP(ctx, floatingIPFirewallBinding(record, floatingIPOwner{})); err != nil {
			return err
		}
	}
	return store.persist(ctx, next, &record)
}

func admitFloatingIPRetirement(ctx context.Context, tx *managedNetworkTransaction, record floatingIPRecord) error {
	if tx.retirement != nil {
		return pendingManagedNetworkRetirement(tx.key.networkID)
	}
	if tx.found && tx.priorBoot != nil && !tx.removed && !tx.cancelled {
		// Inspect the dormant journal before admitting any rebind. Retirement needs no bridge.
		if err := tx.requireAbsentBridge(ctx); err != nil {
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
		tx.firewall, err = firewall.BeginHistoricalNetworkRemoval(ctx, tx.mutation, firewall.PolicyBinding{
			OwnerUID: record.OwnerUID, NetworkID: record.NetworkID, BootID: boot,
			HostNamespace: firewall.NamespaceIdentity{Device: host.device, Inode: host.inode},
		}, true)
		return err
	}
	return admitFloatingIPNetwork(ctx, tx)
}

func admitFloatingIPNetwork(ctx context.Context, tx *managedNetworkTransaction) error {
	if tx.retirement != nil {
		return pendingManagedNetworkRetirement(tx.key.networkID)
	}
	if !tx.found || tx.removed || tx.cancelled {
		return errs.NotFound(errs.CodeNetworkNotFound, string(tx.key.networkID))
	}
	if tx.priorBoot != nil {
		return staleNetworkAuthorityError(tx.key.networkID)
	}
	if tx.preparation != nil {
		return networkAuthorityCorruptError(
			"managed bridge preparation requires completion before floating-IP effects",
			nil,
		)
	}
	if _, err := tx.inspectBridge(ctx, false); err != nil {
		return err
	}
	return tx.beginFirewall(ctx)
}
