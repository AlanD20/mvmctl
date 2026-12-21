package network

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

const managedPreparationSuffix = ".prepare"

// managedNetworkPreparation reserves logical intent and a kernel creation marker before the bridge can exist.
// A preparation has no ifindex and cannot authorize bridge addressing, raising, or attachment.
type managedNetworkPreparation struct {
	record  networkAuthorityRecord
	address [6]byte
}

func (preparation managedNetworkPreparation) encode() ([]byte, error) {
	record := preparation.record
	if record.schemaVersion != managedNetworkSchemaVersion || record.managedBridge.ifIndex != 0 ||
		preparation.address[0]&3 != 2 {
		return nil, networkAuthorityCorruptError("invalid managed bridge preparation", nil)
	}
	if err := validateNetworkAuthorityBinding(record); err != nil {
		return nil, err
	}
	if err := validateManagedNetworkConfiguration(record); err != nil {
		return nil, err
	}
	return encodeManagedNetworkWire(preparation.record, net.HardwareAddr(preparation.address[:]).String())
}

func decodeManagedNetworkPreparation(raw []byte) (*managedNetworkPreparation, error) {
	wire, err := decodeManagedNetworkWire(raw, true)
	if err != nil {
		return nil, err
	}
	record, err := parseManagedNetworkWire(wire)
	if err != nil {
		return nil, err
	}
	address, err := net.ParseMAC(wire.CreationMAC)
	if err != nil || len(address) != 6 || address.String() != wire.CreationMAC {
		return nil, networkAuthorityCorruptError("invalid managed bridge creation MAC", err)
	}
	preparation := &managedNetworkPreparation{record: record, address: [6]byte(address)}
	if _, err := preparation.encode(); err != nil {
		return nil, err
	}
	return preparation, nil
}

func (uid *networkStoreUID) readPreparation(ctx context.Context, id NetworkID) (
	_ *managedNetworkPreparation, returnErr error,
) {
	if !networkIDPattern.MatchString(string(id)) {
		return nil, networkAuthorityValidationError("network ID is invalid")
	}
	fd, found, err := uid.openNamedAuthorityFile(ctx, string(id)+managedPreparationSuffix)
	if err != nil || !found {
		return nil, err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(returnErr, "close managed bridge preparation",
			uid.deps.close(context.WithoutCancel(ctx), fd))
	}()
	raw, _, err := uid.readAuthorityRecordFD(ctx, fd)
	if err != nil {
		return nil, err
	}
	preparation, err := decodeManagedNetworkPreparation(raw)
	if err != nil {
		return nil, err
	}
	if preparation.record.ownerUID != uid.uid || preparation.record.networkID != id {
		return nil, networkAuthorityCorruptError("managed bridge preparation identity differs from its path", nil)
	}
	return preparation, nil
}

func (tx *managedNetworkTransaction) sealPreparation(ctx context.Context) error {
	want, err := tx.preparation.encode()
	if err != nil {
		return err
	}
	name := string(tx.key.networkID) + managedPreparationSuffix
	return tx.storeRoot.sealAuthorityFile(ctx, tx.store, name, want, func(raw []byte) ([]byte, error) {
		current, err := decodeManagedNetworkPreparation(raw)
		if err != nil {
			return nil, err
		}
		return current.encode()
	})
}

func (tx *managedNetworkTransaction) clearPreparation(ctx context.Context) error {
	if tx.preparation == nil {
		return nil
	}
	if err := tx.sealPreparation(ctx); err != nil {
		return err
	}
	name := string(tx.key.networkID) + managedPreparationSuffix
	if err := tx.store.deps.unlinkAt(ctx, tx.store.stateFD, name, 0); err != nil {
		return networkAuthorityEffectError("retire managed bridge preparation", err)
	}
	if err := tx.store.deps.fsync(ctx, tx.store.stateFD); err != nil {
		return networkAuthorityEffectError("sync managed bridge preparation retirement", err)
	}
	tx.preparation = nil
	return nil
}

func (tx *managedNetworkTransaction) publishPreparation(ctx context.Context, intent networkAuthorityRecord) error {
	preparation := &managedNetworkPreparation{record: intent}
	if _, err := rand.Read(preparation.address[:]); err != nil {
		return networkAuthorityEffectError("generate managed bridge creation MAC", err)
	}
	preparation.address[0] = preparation.address[0]&0xfc | 2
	raw, err := preparation.encode()
	if err != nil {
		return err
	}
	if err := tx.store.createNamedAuthorityFile(ctx, string(tx.key.networkID)+managedPreparationSuffix, raw); err != nil {
		return err
	}
	tx.preparation = preparation
	return nil
}

func sameNetworkCreationIntent(left, right networkAuthorityRecord) bool {
	a, b := left.configuration, right.configuration
	return left.ownerUID == right.ownerUID && left.networkID == right.networkID && a != nil && b != nil &&
		a.l3 == b.l3 && a.nat == b.nat && a.uplink.requestedName() == b.uplink.requestedName() &&
		a.uplink.gatewayIntent() == b.uplink.gatewayIntent()
}

func (preparation *managedNetworkPreparation) matches(intent networkAuthorityRecord) bool {
	if !sameNetworkCreationIntent(preparation.record, intent) || preparation.record.bootID != intent.bootID ||
		preparation.record.managedBridge.namespace != intent.managedBridge.namespace {
		return false
	}
	a, b := preparation.record.configuration.uplink, intent.configuration.uplink
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func (tx *managedNetworkTransaction) inspectPreparedBridge(
	ctx context.Context, fd int, intent networkAuthorityRecord,
) (*routeLinkObservation, error) {
	name := intent.managedBridge.name
	link, err := tx.route.inspectLink(ctx, fd, name)
	if err != nil {
		return nil, networkAuthorityEffectError("inspect prepared managed bridge", err)
	}
	if link == nil {
		return nil, nil
	}
	if tx.preparation == nil || !tx.preparation.matches(intent) || link.address != tx.preparation.address {
		return nil, networkAuthorityCorruptError(
			"managed bridge name is occupied without matching creation authority",
			nil,
		)
	}
	identity := intent.managedBridge
	identity.ifIndex = link.ifIndex
	alias := managedBridgeAlias(name)
	if (link.alias != "" && link.alias != alias) || link.flags&unix.IFF_UP != 0 {
		return nil, networkAuthorityCorruptError("prepared managed bridge alias or link state changed", nil)
	}
	if err := validateExactManagedLink(*link, identity, linkKindBridge, link.alias, 0, 0); err != nil {
		return nil, networkAuthorityCorruptError("prepared managed bridge identity changed", err)
	}
	if err := tx.requireChildless(ctx, link.ifIndex); err != nil {
		return nil, err
	}
	addresses, addressErr := tx.route.listIPv4Addresses(ctx, fd, link.ifIndex)
	routes, routeErr := tx.route.listIPv4Routes(ctx, fd, link.ifIndex)
	if err := errors.Join(addressErr, routeErr); err != nil || len(addresses) != 0 || len(routes) != 0 {
		return nil, networkAuthorityCorruptError("prepared managed bridge has unexpected IPv4 state", err)
	}
	return link, nil
}

// prepareManagedBridge requires the network index and mutation locks. If a link operation has an uncertain outcome,
// the sealed preparation remains the only authority for a later exact replay.
func (tx *managedNetworkTransaction) prepareManagedBridge(
	ctx context.Context, fd int, intent networkAuthorityRecord,
) (networkAuthorityRecord, error) {
	if tx.preparation != nil && !sameNetworkCreationIntent(tx.preparation.record, intent) {
		return networkAuthorityRecord{}, networkAuthorityCorruptError("managed bridge preparation intent changed", nil)
	}
	if _, err := tx.inspectPreparedBridge(ctx, fd, intent); err != nil {
		return networkAuthorityRecord{}, err
	}
	if tx.preparation != nil && !tx.preparation.matches(intent) {
		// inspectPreparedBridge rejects every occupied name when the binding differs. On the same
		// boot only resolved uplink evidence can change, never the pinned host namespace.
		previous := tx.preparation.record
		if previous.bootID == intent.bootID {
			if previous.managedBridge.namespace != intent.managedBridge.namespace {
				return networkAuthorityRecord{}, networkAuthorityCorruptError("managed bridge namespace changed", nil)
			}
			if err := tx.requireNoLiveTopologyClaims(ctx); err != nil {
				return networkAuthorityRecord{}, err
			}
			if err := verifyNamedRouting(ctx, fd, previous, false); err != nil {
				return networkAuthorityRecord{}, err
			}
			if err := tx.requireAbsentBridge(ctx); err != nil {
				return networkAuthorityRecord{}, err
			}
		}
		if err := tx.clearPreparation(ctx); err != nil {
			return networkAuthorityRecord{}, err
		}
	}
	if tx.preparation == nil {
		if err := tx.publishPreparation(ctx, intent); err != nil {
			return networkAuthorityRecord{}, err
		}
	}
	if !tx.preparation.matches(intent) {
		return networkAuthorityRecord{}, networkAuthorityCorruptError("managed bridge preparation binding changed", nil)
	}
	if err := tx.sealPreparation(ctx); err != nil {
		return networkAuthorityRecord{}, err
	}
	name := intent.managedBridge.name
	link, err := tx.inspectPreparedBridge(ctx, fd, intent)
	if err != nil {
		return networkAuthorityRecord{}, err
	}
	if link == nil {
		if err := tx.route.createPreparedBridgeDown(ctx, fd, name, tx.preparation.address); err != nil {
			// Even a reported failure can have created a link. Retry with fresh inspection; EEXIST grants no authority.
			return networkAuthorityRecord{}, networkAuthorityEffectError("create prepared managed bridge", err)
		}
		link, err = tx.inspectPreparedBridge(ctx, fd, intent)
		if err != nil || link == nil {
			return networkAuthorityRecord{}, networkAuthorityCorruptError(
				"verify prepared managed bridge creation",
				err,
			)
		}
	}
	if link.alias == "" {
		if err := tx.route.setLinkAlias(ctx, fd, link.ifIndex, managedBridgeAlias(name)); err != nil {
			return networkAuthorityRecord{}, networkAuthorityEffectError("label prepared managed bridge", err)
		}
	}
	verified, err := tx.inspectPreparedBridge(ctx, fd, intent)
	if err != nil || verified == nil || verified.ifIndex != link.ifIndex || verified.alias != managedBridgeAlias(name) {
		return networkAuthorityRecord{}, networkAuthorityCorruptError("verify exact labeled managed bridge", err)
	}
	intent.managedBridge.ifIndex = verified.ifIndex
	return intent, nil
}

// finishPreparation retires the handoff only after the canonical authority is durable.
func (tx *managedNetworkTransaction) finishPreparation(ctx context.Context) error {
	if tx.preparation == nil {
		return nil
	}
	if !tx.preparation.matches(tx.record) {
		return networkAuthorityCorruptError("managed network record differs from its preparation", nil)
	}
	fd, _, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	link, err := tx.inspectPreparedBridge(ctx, fd, tx.record)
	if err != nil {
		return err
	}
	if link != nil && (link.ifIndex != tx.record.managedBridge.ifIndex ||
		link.alias != managedBridgeAlias(tx.record.managedBridge.name)) {
		return networkAuthorityCorruptError("published managed bridge differs from its preparation", nil)
	}
	if err := tx.storeRoot.sealRecord(ctx, tx.store, tx.record); err != nil {
		return err
	}
	return tx.clearPreparation(ctx)
}

func (tx *managedNetworkTransaction) observePreparedRemoval(
	ctx context.Context, fd int, host namespaceIdentity, boot string,
) error {
	if tx.preparation == nil || tx.removed || tx.cancelled {
		return tx.requireAbsentBridge(ctx)
	}
	intent := tx.preparation.record
	intent.bootID, intent.managedBridge.namespace = boot, host
	_, err := tx.inspectPreparedBridge(ctx, fd, intent)
	return err
}

// discardPreparedBridge is only used after removal has proved there is no competing topology or firewall authority.
func (tx *managedNetworkTransaction) discardPreparedBridge(
	ctx context.Context, fd int, host namespaceIdentity, boot string,
) error {
	if tx.preparation == nil || tx.removed || tx.cancelled {
		return tx.requireAbsentBridge(ctx)
	}
	intent := tx.preparation.record
	intent.bootID, intent.managedBridge.namespace = boot, host
	if err := tx.sealPreparation(ctx); err != nil {
		return err
	}
	link, err := tx.inspectPreparedBridge(ctx, fd, intent)
	if err != nil || link == nil {
		return err
	}
	if err := verifyNamedRouting(ctx, fd, tx.preparation.record, false); err != nil {
		return err
	}
	current, err := tx.inspectPreparedBridge(ctx, fd, intent)
	if err != nil || current == nil {
		return err
	}
	if current.ifIndex != link.ifIndex {
		return networkAuthorityCorruptError("prepared managed bridge changed before removal", nil)
	}
	if err := tx.route.deleteLink(ctx, fd, current.ifIndex); err != nil {
		return networkAuthorityEffectError("remove exact prepared managed bridge", err)
	}
	return tx.requireAbsentBridge(ctx)
}

func matchingPreparationClaim(a, b *managedNetworkPreparation) bool {
	if a == nil || b == nil {
		return a == b
	}
	before, beforeErr := a.encode()
	after, afterErr := b.encode()
	return beforeErr == nil && afterErr == nil && bytes.Equal(before, after)
}
