package network

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/authorityfs"
	netlib "mvmctl/internal/lib/network"
	"mvmctl/internal/service/firewall"
	"mvmctl/pkg/errs"
)

// ManagedNetworkServer owns bridge creation and exact root network registry cleanup.
type ManagedNetworkServer struct {
	snapshots networkSnapshotDependencies
}

type networkSnapshotDependencies interface {
	RequireNoNetworkSnapshotReferences(context.Context, uint32, string) error
}

// NewManagedNetworkServer constructs the fixed root-side network service.
func NewManagedNetworkServer() *ManagedNetworkServer { return &ManagedNetworkServer{} }

// NewManagedNetworkRemovalServer supplies the root snapshot dependency census for forced removal.
func NewManagedNetworkRemovalServer(snapshots networkSnapshotDependencies) *ManagedNetworkServer {
	return &ManagedNetworkServer{snapshots: snapshots}
}

// managedNetworkTransaction is invocation-local and retains index -> network -> firewall authority.
type managedNetworkTransaction struct {
	key        networkKey
	root       *authorityfs.Network
	index      *authorityfs.Lock
	owner      *authorityfs.NetworkUID
	mutation   *authorityfs.NetworkMutation
	storeRoot  *networkStoreRoot
	store      *networkStoreUID
	host       *linkNamespaceLease
	uplink     *uplinkLease
	firewall   *firewall.MutationLease
	route      routeNetlink
	record     networkAuthorityRecord
	found      bool
	removed    bool
	cancelled  bool
	priorBoot  *networkAuthorityRecord
	retirement *managedNetworkRetirement
}

// CreateManagedNetwork creates down, records exact identity, applies firewall state, then raises the bridge.
// CRITICAL: ownerUID is the authenticated control peer; request fields grant no host device authority.
func (server *ManagedNetworkServer) CreateManagedNetwork(
	ctx context.Context, ownerUID uint32, request ManagedNetworkCreateRequest,
) (_ ManagedNetworkResult, returnErr error) {
	if err := request.Validate(); err != nil {
		return ManagedNetworkResult{}, err
	}
	tx, err := acquireManagedNetworkTransaction(ctx, ownerUID, NetworkID(request.NetworkID))
	if err != nil {
		return ManagedNetworkResult{}, err
	}
	defer func() { returnErr = tx.release(ctx, returnErr) }()
	if tx.retirement != nil {
		return ManagedNetworkResult{}, pendingManagedNetworkRetirement(tx.key.networkID)
	}
	if tx.removed || tx.cancelled {
		return ManagedNetworkResult{}, errs.New(
			errs.CodeNetworkAlreadyExists,
			"network identity has a durable removal receipt; create a new network identity",
		)
	}
	l3, err := request.configuration()
	if err != nil {
		return ManagedNetworkResult{}, err
	}
	if err := tx.rejectPrefixOverlap(ctx, l3); err != nil {
		return ManagedNetworkResult{}, err
	}
	gateway, _ := netlib.ParseUplinkGateway(request.UplinkGateway)
	if tx.found {
		if tx.record.configuration.l3 != l3 || tx.record.configuration.nat != request.NAT ||
			tx.record.configuration.uplink.requestedName().String() != request.Uplink ||
			tx.record.configuration.uplink.gatewayIntent() != gateway {
			return ManagedNetworkResult{}, errs.New(
				errs.CodeNetworkAlreadyExists,
				"managed network intent differs from root authority",
			)
		}
	}
	fd, host, err := tx.host.descriptor()
	if err != nil {
		return ManagedNetworkResult{}, err
	}
	if request.NAT {
		tx.uplink, err = retainUplink(ctx, host, linkName(request.Uplink), gateway, l3.prefix.value)
		if err != nil {
			return ManagedNetworkResult{}, err
		}
		if tx.found && tx.priorBoot == nil && tx.uplink.selected != *tx.record.configuration.uplink {
			return ManagedNetworkResult{}, networkAuthorityCorruptError("managed network NAT uplink changed", nil)
		}
	}
	if tx.priorBoot != nil {
		if err := verifyNamedRouting(ctx, fd, *tx.priorBoot, false); err != nil {
			return ManagedNetworkResult{}, err
		}
	}
	if !tx.found || tx.priorBoot != nil {
		name := deriveNetworkLinkName("mvb", tx.key, "managed-bridge")
		before, err := tx.route.inspectLink(ctx, fd, name)
		if err != nil {
			return ManagedNetworkResult{}, networkAuthorityEffectError("inspect new managed bridge", err)
		}
		if before != nil {
			return ManagedNetworkResult{}, networkAuthorityCorruptError(
				"derived bridge exists without root authority; clean installation is required",
				nil,
			)
		}
		if tx.priorBoot != nil {
			boot, err := readCurrentBootID(ctx)
			if err != nil {
				return ManagedNetworkResult{}, err
			}
			// CRITICAL: Prior-boot firewall retirement must prove both managed tables absent before creating new links.
			tx.firewall, err = firewall.BeginPolicyChange(ctx, tx.mutation, firewall.PolicyBinding{
				OwnerUID: ownerUID, NetworkID: request.NetworkID, BootID: boot,
				HostNamespace: firewall.NamespaceIdentity{Device: host.device, Inode: host.inode},
			})
			if err != nil {
				return ManagedNetworkResult{}, err
			}
			before, err = tx.route.inspectLink(ctx, fd, name)
			if err != nil || before != nil {
				return ManagedNetworkResult{}, networkAuthorityCorruptError(
					"prior-boot bridge absence changed before creation",
					err,
				)
			}
		}
		createErr := tx.route.createBridgeDown(ctx, fd, name, managedBridgeAlias(name))
		if errors.Is(createErr, unix.EEXIST) {
			return ManagedNetworkResult{}, networkAuthorityCorruptError(
				"derived managed bridge appeared during exclusive creation; refusing adoption", createErr)
		}
		observed, inspectErr := tx.route.inspectLink(context.WithoutCancel(ctx), fd, name)
		if inspectErr != nil || observed == nil {
			return ManagedNetworkResult{}, errs.WrapMsg(errs.CodeNetworkBridgeFailed,
				"managed bridge creation could not establish exact identity", errors.Join(createErr, inspectErr),
				errs.WithDetails(map[string]any{"outcome_unknown": inspectErr != nil, "network_id": request.NetworkID}))
		}
		bridge := linkIdentity{name: name, ifIndex: observed.ifIndex, namespace: host}
		alias := managedBridgeAlias(name)
		if observed.name != name || observed.kind != linkKindBridge || observed.master != 0 ||
			observed.flags&unix.IFF_UP != 0 || (observed.alias != "" && observed.alias != alias) {
			return ManagedNetworkResult{}, networkAuthorityCorruptError("created bridge identity differs", nil)
		}
		// Linux applies IFLA_IFALIAS through RTM_NEWLINK change, not link creation. Label only the
		// exact down bridge acknowledged by this transaction before publishing its root record.
		if observed.alias == "" {
			labelErr := tx.route.setLinkAlias(ctx, fd, observed.ifIndex, alias)
			observed, inspectErr = tx.route.inspectLink(context.WithoutCancel(ctx), fd, name)
			if inspectErr != nil || observed == nil {
				return ManagedNetworkResult{}, networkAuthorityCorruptError(
					"created bridge alias could not be verified", errors.Join(labelErr, inspectErr),
				)
			}
			if observed.alias == "" && createErr == nil {
				return ManagedNetworkResult{}, tx.removeUnpublishedUnlabeledBridge(ctx, bridge,
					errors.Join(labelErr, errors.New("created bridge alias was not applied")))
			}
			createErr = errors.Join(createErr, labelErr)
		}
		if err := validateExactManagedLink(
			*observed,
			bridge,
			linkKindBridge,
			alias,
			0,
			0,
		); err != nil {
			return ManagedNetworkResult{}, networkAuthorityCorruptError(
				"created bridge identity differs",
				errors.Join(createErr, err),
			)
		}
		if observed.flags&unix.IFF_UP != 0 {
			return ManagedNetworkResult{}, networkAuthorityCorruptError(
				"new managed bridge is unexpectedly up",
				createErr,
			)
		}
		boot, err := readCurrentBootID(ctx)
		if err != nil {
			return ManagedNetworkResult{}, tx.removeUnpublishedBridge(ctx, bridge, err)
		}
		tx.record = networkAuthorityRecord{schemaVersion: managedNetworkSchemaVersion, ownerUID: ownerUID,
			networkID: tx.key.networkID, bootID: boot, managedBridge: bridge,
			configuration: &managedNetworkConfiguration{l3: l3, nat: request.NAT}}
		if tx.uplink != nil {
			selected := tx.uplink.selected
			tx.record.configuration.uplink = &selected
		}
		if err := verifyNamedRouting(ctx, fd, tx.record, false); err != nil {
			return ManagedNetworkResult{}, tx.removeUnpublishedBridge(ctx, bridge, err)
		}
		// CRITICAL: Publish exact down-link ownership before addressing or exposure. A later failure is retryable by ID.
		var writeErr error
		if tx.priorBoot != nil {
			writeErr = tx.replacePriorBootRecord(context.WithoutCancel(ctx))
		} else {
			writeErr = tx.store.writeRecord(context.WithoutCancel(ctx), tx.record)
		}
		if writeErr != nil {
			if de := errs.AsDomainError(
				writeErr,
			); de != nil &&
				(de.Details["record_created"] == true || de.Details["record_replaced"] == true) {
				tx.found = true
				return ManagedNetworkResult{}, writeErr
			}
			return ManagedNetworkResult{}, tx.removeUnpublishedBridge(ctx, bridge, errors.Join(createErr, writeErr))
		}
		tx.found = true
		tx.priorBoot = nil
		if createErr != nil {
			return ManagedNetworkResult{}, networkAuthorityEffectError("create down managed bridge", createErr)
		}
	}
	if err := tx.configureBridge(ctx); err != nil {
		return ManagedNetworkResult{}, err
	}
	if tx.uplink != nil {
		if err := tx.uplink.revalidate(ctx); err != nil {
			return ManagedNetworkResult{}, err
		}
	}
	if err := tx.configureNamedRouting(ctx, fd); err != nil {
		return ManagedNetworkResult{}, err
	}
	if err := tx.beginFirewall(ctx); err != nil {
		return ManagedNetworkResult{}, err
	}
	if err := tx.firewall.ApplyNetwork(ctx, tx.firewallIntent()); err != nil {
		return ManagedNetworkResult{}, err
	}
	if err := tx.projectFloatingIPReservations(ctx); err != nil {
		return ManagedNetworkResult{}, err
	}
	if tx.uplink != nil {
		if err := tx.uplink.revalidate(ctx); err != nil {
			return ManagedNetworkResult{}, err
		}
	}
	if err := verifyNamedRouting(ctx, fd, tx.record, true); err != nil {
		return ManagedNetworkResult{}, err
	}
	if err := tx.setBridgeState(ctx, true); err != nil {
		return ManagedNetworkResult{}, err
	}
	if err := inspectManagedBridgeL3(ctx, tx.route, fd, tx.record); err != nil {
		return ManagedNetworkResult{}, appendNetworkAuthorityError(
			networkAuthorityEffectError("verify configured managed bridge", err),
			"lower rejected managed bridge",
			tx.setBridgeState(context.WithoutCancel(ctx), false),
		)
	}
	return ManagedNetworkResult{NetworkID: request.NetworkID, Bridge: tx.record.managedBridge.name.String(),
		Prefix: request.Prefix, Gateway: request.Gateway, NAT: request.NAT, Uplink: request.Uplink,
		UplinkGateway: request.UplinkGateway}, nil
}

// RemoveManagedNetwork checks durable references before lowering the exact childless bridge and removing its authority.
// CRITICAL: No prefix scan, SQLite row, or caller-selected interface grants deletion authority.
func (server *ManagedNetworkServer) RemoveManagedNetwork(
	ctx context.Context, ownerUID uint32, request ManagedNetworkRemoveRequest,
) (_ ManagedNetworkRemovalResult, returnErr error) {
	if err := request.Validate(); err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	tx, err := acquireManagedNetworkTransaction(ctx, ownerUID, NetworkID(request.NetworkID))
	if err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	defer func() { returnErr = tx.release(ctx, returnErr) }()
	if request.RetireFloatingIPs {
		return server.removeManagedNetworkCascade(ctx, tx)
	}
	if tx.retirement != nil {
		return ManagedNetworkRemovalResult{}, pendingManagedNetworkRetirement(tx.key.networkID)
	}
	if addresses, err := floatingIPv4Reservations(ctx, tx.store, tx.key.networkID); err != nil {
		return ManagedNetworkRemovalResult{}, err
	} else if len(addresses) != 0 {
		return ManagedNetworkRemovalResult{}, networkAuthorityValidationError(
			"remove this network's floating IPs before removing the network",
		)
	}
	if !tx.found || tx.removed {
		if err := tx.completeAbsentRemoval(ctx); err != nil {
			return ManagedNetworkRemovalResult{}, err
		}
		return ManagedNetworkRemovalResult{NetworkID: request.NetworkID, AlreadyAbsent: true}, nil
	}
	if tx.priorBoot != nil {
		if err := tx.removePriorBootNetwork(ctx); err != nil {
			return ManagedNetworkRemovalResult{}, err
		}
		return ManagedNetworkRemovalResult{NetworkID: request.NetworkID}, nil
	}
	if err := tx.removeCurrentNetwork(ctx); err != nil {
		return ManagedNetworkRemovalResult{}, err
	}
	return ManagedNetworkRemovalResult{NetworkID: request.NetworkID}, nil
}

func (tx *managedNetworkTransaction) removeCurrentNetwork(ctx context.Context) error {
	fd, _, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	if err := tx.beginFirewall(ctx); err != nil {
		return err
	}
	if err := tx.lowerBridgeAndRemoveFirewall(ctx, tx.firewall); err != nil {
		return err
	}
	if plan, named := namedRoutingFor(tx.record); named {
		if err := plan.reconcile(ctx, newDirectRouteNetlink(), fd, false); err != nil {
			return networkAuthorityEffectError("remove named-uplink routing", err)
		}
	}
	bridge, err := tx.inspectBridge(ctx, true)
	if err != nil {
		return err
	}
	if bridge != nil {
		if bridge.flags&unix.IFF_UP != 0 {
			return networkAuthorityCorruptError(
				"managed bridge rose during removal",
				nil,
			)
		}
		if err := tx.requireChildless(ctx, bridge.ifIndex); err != nil {
			return err
		}
		deleteErr := tx.route.deleteLink(ctx, fd, bridge.ifIndex)
		after, inspectErr := tx.route.inspectLink(context.WithoutCancel(ctx), fd, tx.record.managedBridge.name)
		if after != nil || deleteErr != nil || inspectErr != nil {
			return networkAuthorityEffectError(
				"remove exact managed bridge",
				errors.Join(deleteErr, inspectErr,
					managedBridgeStillPresent(after)),
			)
		}
	}
	return tx.removeRecord(ctx)
}

type networkFirewallRemoval interface {
	VerifyNetworkRemovable(context.Context, firewall.NetworkIntent) error
	RemoveNetwork(context.Context, firewall.NetworkIntent) error
}

func (tx *managedNetworkTransaction) lowerBridgeAndRemoveFirewall(
	ctx context.Context,
	lease networkFirewallRemoval,
) error {
	intent := tx.firewallIntent()
	if err := lease.VerifyNetworkRemovable(ctx, intent); err != nil {
		return err
	}
	bridge, err := tx.inspectBridge(ctx, true)
	if err != nil {
		return err
	}
	if bridge != nil {
		if err := tx.requireChildless(ctx, bridge.ifIndex); err != nil {
			return err
		}
		if err := tx.setBridgeState(ctx, false); err != nil {
			return err
		}
	}
	return lease.RemoveNetwork(ctx, intent)
}

// removePriorBootNetwork retires only logical authority. Old ifindices and namespace inodes
// are historical evidence, never current kernel deletion authority.
func (tx *managedNetworkTransaction) removePriorBootNetwork(ctx context.Context) error {
	boot, err := readCurrentBootID(ctx)
	if err != nil {
		return err
	}
	if tx.priorBoot == nil || boot == tx.record.bootID {
		return networkAuthorityCorruptError("prior-boot network removal authority is unavailable", nil)
	}
	if err := tx.requireAbsentBridge(ctx); err != nil {
		return err
	}
	if err := tx.requireNoLiveTopologyClaims(ctx); err != nil {
		return err
	}
	fd, host, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	if err := verifyNamedRouting(ctx, fd, tx.record, false); err != nil {
		return err
	}
	if tx.firewall == nil {
		tx.firewall, err = firewall.BeginPolicyChange(ctx, tx.mutation, firewall.PolicyBinding{
			OwnerUID: tx.record.ownerUID, NetworkID: string(tx.record.networkID), BootID: boot,
			HostNamespace: firewall.NamespaceIdentity{Device: host.device, Inode: host.inode},
		})
		if err != nil {
			return err
		}
	}
	// Firewall acquisition may reconcile prior-boot intent. Recheck current kernel and
	// topology absence while both network and firewall mutation locks are retained.
	if err := tx.requireAbsentBridge(ctx); err != nil {
		return err
	}
	if err := tx.requireNoLiveTopologyClaims(ctx); err != nil {
		return err
	}
	if err := tx.firewall.RemoveNetwork(ctx, tx.firewallIntent()); err != nil {
		return err
	}
	if err := tx.firewall.VerifyNetworkAbsent(ctx); err != nil {
		return err
	}
	if err := tx.requireNoLiveTopologyClaims(ctx); err != nil {
		return err
	}
	if err := tx.requireAbsentBridge(ctx); err != nil {
		return err
	}
	currentBoot, err := readCurrentBootID(ctx)
	if err != nil || currentBoot != boot {
		return networkAuthorityCorruptError("host boot changed during prior-boot network removal", err)
	}
	return tx.removeRecord(ctx)
}

func acquireManagedNetworkTransaction(
	ctx context.Context, ownerUID uint32, networkID NetworkID,
) (_ *managedNetworkTransaction, returnErr error) {
	if ctx == nil || ownerUID == 0 {
		return nil, networkAuthorityValidationError("authenticated non-root network owner and context are required")
	}
	tx := &managedNetworkTransaction{
		key:   networkKey{ownerUID: OwnerUID(ownerUID), networkID: networkID},
		route: newDirectRouteNetlink(),
	}
	if err := validateNetworkKey(tx.key); err != nil {
		return nil, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = tx.release(ctx, returnErr)
		}
	}()
	var err error
	tx.root, err = authorityfs.OpenNetwork(ctx)
	if err != nil {
		return nil, err
	}
	tx.index, err = tx.root.AcquireIndex(ctx)
	if err != nil {
		return nil, err
	}
	tx.storeRoot, err = openNetworkStoreRoot(ctx, realNetworkStoreDeps(), productionNetworkStorePolicy())
	if err != nil {
		return nil, err
	}
	claim, err := tx.storeRoot.findClaim(ctx, networkID)
	if err != nil {
		return nil, err
	}
	removed, err := tx.findRemovalClaim(ctx)
	if err != nil {
		return nil, err
	}
	if removed != nil {
		if claim != nil {
			return nil, networkAuthorityCorruptError("network has both live authority and a removal receipt", nil)
		}
		claim, tx.removed = removed, true
	}
	cancelledOwner, err := tx.findCancellationClaim(ctx)
	if err != nil {
		return nil, err
	}
	if cancelledOwner != 0 {
		if claim != nil {
			return nil, networkAuthorityCorruptError("network has conflicting cancellation and ownership records", nil)
		}
		if cancelledOwner != ownerUID {
			return nil, unavailableNetworkAuthorityError(networkID)
		}
		tx.cancelled = true
	}
	if claim != nil && claim.ownerUID != ownerUID {
		return nil, unavailableNetworkAuthorityError(networkID)
	}
	tx.store, err = tx.storeRoot.openUID(ctx, ownerUID, true)
	if err != nil {
		return nil, err
	}
	tx.owner, err = tx.root.OpenUID(ctx, ownerUID)
	if err != nil {
		return nil, err
	}
	key, err := authorityfs.NewNetworkKey(string(networkID))
	if err != nil {
		return nil, err
	}
	tx.mutation, err = tx.owner.AcquireMutation(ctx, key)
	if err != nil {
		return nil, err
	}
	tx.record, tx.found, err = tx.store.readRecord(ctx, networkID)
	if err != nil {
		return nil, err
	}
	if tx.removed {
		if tx.found {
			return nil, networkAuthorityCorruptError("removed network live record reappeared", nil)
		}
		tx.record, tx.found, err = readManagedRemovalReceipt(ctx, tx.store, networkID)
		if err != nil {
			return nil, err
		}
	}
	if (claim != nil) != tx.found {
		return nil, networkAuthorityCorruptError("network claim changed under ownership index", nil)
	}
	recordIdentity := tx.record
	if !tx.found {
		recordIdentity = networkAuthorityRecord{ownerUID: ownerUID, networkID: networkID}
	}
	tx.retirement, err = readManagedNetworkRetirement(ctx, tx.store, recordIdentity)
	if err != nil {
		return nil, err
	}
	if tx.found {
		if tx.record.schemaVersion != managedNetworkSchemaVersion || tx.record.configuration == nil {
			return nil, networkAuthorityCorruptError("legacy network authority requires a clean installation", nil)
		}
		boot, err := readCurrentBootID(ctx)
		if err != nil {
			return nil, err
		}
		if boot != tx.record.bootID {
			previous := tx.record
			tx.priorBoot = &previous
		}
	}
	ns := newNamespaceEffect()
	tx.host, err = retainHostLinkNamespace(ctx, ns.deps, ns.policy)
	if err != nil {
		return nil, err
	}
	_, identity, err := tx.host.descriptor()
	if err != nil {
		return nil, err
	}
	if tx.found && tx.priorBoot == nil && tx.record.managedBridge.namespace != identity {
		return nil, networkAuthorityCorruptError("managed bridge namespace changed", nil)
	}
	return tx, nil
}

func (tx *managedNetworkTransaction) inspectBridge(ctx context.Context, absentOK bool) (*routeLinkObservation, error) {
	fd, identity, err := tx.host.descriptor()
	if err != nil || identity != tx.record.managedBridge.namespace {
		return nil, networkAuthorityCorruptError("managed bridge namespace changed", err)
	}
	link, err := tx.route.inspectLink(ctx, fd, tx.record.managedBridge.name)
	if err != nil {
		return nil, networkAuthorityEffectError("inspect exact managed bridge", err)
	}
	if link == nil {
		if absentOK {
			return nil, nil
		}
		return nil, networkAuthorityCorruptError("managed bridge disappeared; explicit recovery is required", nil)
	}
	if err := validateExactManagedLink(*link, tx.record.managedBridge, linkKindBridge,
		managedBridgeAlias(tx.record.managedBridge.name), 0, 0); err != nil {
		return nil, networkAuthorityCorruptError("managed bridge was replaced", err)
	}
	return link, nil
}

func (tx *managedNetworkTransaction) configureBridge(ctx context.Context) error {
	link, err := tx.inspectBridge(ctx, false)
	if err != nil {
		return err
	}
	fd, _, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	if link.flags&unix.IFF_UP != 0 {
		return inspectManagedBridgeL3(ctx, tx.route, fd, tx.record)
	}
	if err := tx.requireChildless(ctx, link.ifIndex); err != nil {
		return err
	}
	addresses, addressErr := tx.route.listIPv4Addresses(ctx, fd, link.ifIndex)
	routes, routeErr := tx.route.listIPv4Routes(ctx, fd, link.ifIndex)
	if err := errors.Join(addressErr, routeErr); err != nil {
		return networkAuthorityEffectError("inspect down managed bridge addressing", err)
	}
	if len(addresses) == 0 && len(routes) == 0 {
		if _, err := tx.inspectBridge(ctx, false); err != nil {
			return err
		}
		if err := tx.route.addIPv4Address(ctx, fd, link.ifIndex, tx.record.configuration.l3.bridgeAddress); err != nil {
			return networkAuthorityEffectError("configure managed bridge gateway", err)
		}
		addresses, addressErr = tx.route.listIPv4Addresses(ctx, fd, link.ifIndex)
		routes, routeErr = tx.route.listIPv4Routes(ctx, fd, link.ifIndex)
		if err := errors.Join(addressErr, routeErr); err != nil {
			return networkAuthorityEffectError("verify down managed bridge addressing", err)
		}
	}
	l3 := tx.record.configuration.l3
	if len(addresses) != 1 || exactAddressObservation(addresses[0], l3.bridgeAddress, link.ifIndex) != nil {
		return networkAuthorityCorruptError("down managed bridge has unexpected IPv4 addresses", nil)
	}
	bookkeeping, err := deriveBridgeKernelBookkeeping(l3)
	if err != nil {
		return err
	}
	expected := []routeExpectation{l3.bridgeConnectedRoute, bookkeeping.local, bookkeeping.subnetBroadcast}
	seen := make(map[routeIPv4Observation]bool, len(routes))
	for _, observed := range routes {
		matched := false
		for _, entry := range expected {
			want, err := routeExpectationToObservation(entry, link.ifIndex)
			if err != nil {
				return err
			}
			if observed == want {
				matched = true
			}
		}
		if !matched || seen[observed] {
			return networkAuthorityCorruptError("down managed bridge has unexpected IPv4 routes", nil)
		}
		seen[observed] = true
	}
	return nil
}

func (tx *managedNetworkTransaction) setBridgeState(ctx context.Context, up bool) error {
	link, err := tx.inspectBridge(ctx, false)
	if err != nil {
		return err
	}
	fd, _, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	if (link.flags&unix.IFF_UP != 0) != up {
		mutationErr := tx.route.setLinkUp(ctx, fd, link.ifIndex, up)
		after, inspectErr := tx.inspectBridge(context.WithoutCancel(ctx), false)
		if mutationErr != nil || inspectErr != nil {
			return networkAuthorityEffectError("change managed bridge state", errors.Join(mutationErr, inspectErr))
		}
		if (after.flags&unix.IFF_UP != 0) != up {
			return networkAuthorityCorruptError("managed bridge state did not converge", nil)
		}
	}
	return nil
}

func (tx *managedNetworkTransaction) requireChildless(ctx context.Context, ifIndex int) error {
	fd, _, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	links, err := tx.route.listLinks(ctx, fd)
	if err != nil {
		return networkAuthorityEffectError("inspect managed bridge dependents", err)
	}
	for _, link := range links {
		if link.master == ifIndex {
			return errs.New(
				errs.CodeNetworkError,
				"managed bridge still has attached endpoints",
				errs.WithClass(errs.ClassConflict),
			)
		}
	}
	return nil
}

func (tx *managedNetworkTransaction) beginFirewall(ctx context.Context) error {
	if tx.firewall != nil {
		return nil
	}
	var err error
	tx.firewall, err = firewall.BeginPolicyChange(ctx, tx.mutation, firewall.PolicyBinding{
		OwnerUID:  tx.record.ownerUID,
		NetworkID: string(tx.record.networkID),
		BootID:    tx.record.bootID,
		HostNamespace: firewall.NamespaceIdentity{
			Device: tx.record.managedBridge.namespace.device,
			Inode:  tx.record.managedBridge.namespace.inode,
		},
	})
	return err
}

func (tx *managedNetworkTransaction) firewallIntent() firewall.NetworkIntent {
	record := tx.record
	intent := firewall.NetworkIntent{OwnerUID: record.ownerUID, NetworkID: string(record.networkID),
		HostBridge: record.managedBridge.name.String(), Subnet: record.configuration.l3.prefix.value,
		HostIPv4: record.configuration.l3.gateway.value, Masquerade: record.configuration.nat}
	if record.configuration.uplink != nil {
		intent.UplinkInterface = record.configuration.uplink.link.name.String()
	}
	return intent
}

func (tx *managedNetworkTransaction) rejectPrefixOverlap(ctx context.Context, l3 managedNetworkL3) error {
	owners, err := tx.storeRoot.deps.readDirNames(ctx, tx.storeRoot.stateFD)
	if err != nil {
		return networkAuthorityEffectError("enumerate managed network prefixes", err)
	}
	for _, owner := range owners {
		uid, err := strconv.ParseUint(owner, 10, 32)
		if err != nil || uid == 0 || strconv.FormatUint(uid, 10) != owner {
			return networkAuthorityCorruptError("network owner index is invalid", err)
		}
		store, err := tx.storeRoot.openUID(ctx, uint32(uid), false)
		if err != nil {
			return err
		}
		err = tx.checkOwnerPrefixes(ctx, store, l3)
		if err = appendNetworkAuthorityError(
			err,
			"close indexed network owner",
			store.Release(context.WithoutCancel(ctx)),
		); err != nil {
			return err
		}
	}
	return nil
}

func (tx *managedNetworkTransaction) checkOwnerPrefixes(
	ctx context.Context,
	store *networkStoreUID,
	l3 managedNetworkL3,
) error {
	names, err := store.deps.readDirNames(ctx, store.stateFD)
	if err != nil {
		return networkAuthorityEffectError("enumerate managed network records", err)
	}
	for _, name := range names {
		if name == "topologies" || name == "removed" || name == "cancelled" || name == "networkless" ||
			name == managedNetworkRetirementDirectory || name == floatingIPDirectory ||
			name == floatingIPDelegationDirectory {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if name != id+".json" || !networkIDPattern.MatchString(id) {
			return networkAuthorityCorruptError("managed network inventory contains incomplete or unknown state", nil)
		}
		record, found, err := store.readRecord(ctx, NetworkID(id))
		if err != nil {
			return err
		}
		if !found || record.schemaVersion != managedNetworkSchemaVersion || record.configuration == nil {
			return networkAuthorityCorruptError("network inventory contains incompatible authority", nil)
		}
		if record.networkID == tx.key.networkID {
			continue
		}
		if record.configuration.l3.prefix.value.Overlaps(l3.prefix.value) {
			return errs.New(
				errs.CodeNetworkSubnetOverlap,
				"managed network prefix overlaps root-owned network authority",
				errs.WithClass(errs.ClassConflict),
			)
		}
	}
	return nil
}

func (tx *managedNetworkTransaction) removeUnpublishedBridge(
	ctx context.Context,
	bridge linkIdentity,
	primary error,
) error {
	cleanup := context.WithoutCancel(ctx)
	tx.record.managedBridge = bridge
	link, err := tx.inspectBridge(cleanup, true)
	if err == nil && link != nil {
		err = tx.requireChildless(cleanup, bridge.ifIndex)
		if err == nil && link.flags&unix.IFF_UP != 0 {
			err = errors.New("unpublished bridge is unexpectedly up")
		}
		if err == nil {
			fd, _, descriptorErr := tx.host.descriptor()
			if descriptorErr != nil {
				err = descriptorErr
			} else {
				err = tx.route.deleteLink(cleanup, fd, bridge.ifIndex)
				after, inspectErr := tx.route.inspectLink(cleanup, fd, bridge.name)
				err = errors.Join(err, inspectErr, managedBridgeStillPresent(after))
			}
		}
	}
	return appendNetworkAuthorityError(primary, "remove unpublished managed bridge", err)
}

// removeUnpublishedUnlabeledBridge rolls back only the exact acknowledged, still-down
// bridge whose alias failed before any root record or L3 authority was published.
func (tx *managedNetworkTransaction) removeUnpublishedUnlabeledBridge(
	ctx context.Context,
	bridge linkIdentity,
	primary error,
) error {
	cleanup := context.WithoutCancel(ctx)
	fd, namespace, err := tx.host.descriptor()
	if err != nil || namespace != bridge.namespace {
		return appendNetworkAuthorityError(primary, "retain unpublished bridge rollback",
			errors.Join(err, errors.New("unpublished bridge namespace changed")))
	}
	link, err := tx.route.inspectLink(cleanup, fd, bridge.name)
	if err != nil || link == nil {
		return appendNetworkAuthorityError(primary, "inspect unpublished bridge rollback", err)
	}
	if err := validateExactManagedLink(*link, bridge, linkKindBridge, "", 0, 0); err != nil {
		return appendNetworkAuthorityError(primary, "admit unpublished bridge rollback", err)
	}
	if link.flags&unix.IFF_UP != 0 {
		return appendNetworkAuthorityError(primary, "admit unpublished bridge rollback",
			errors.New("unpublished bridge is unexpectedly up"))
	}
	if err := tx.requireChildless(cleanup, bridge.ifIndex); err != nil {
		return appendNetworkAuthorityError(primary, "admit unpublished bridge rollback", err)
	}
	addresses, addressErr := tx.route.listIPv4Addresses(cleanup, fd, bridge.ifIndex)
	routes, routeErr := tx.route.listIPv4Routes(cleanup, fd, bridge.ifIndex)
	if err := errors.Join(addressErr, routeErr); err != nil || len(addresses) != 0 || len(routes) != 0 {
		return appendNetworkAuthorityError(primary, "admit unpublished bridge rollback",
			errors.Join(err, errors.New("unpublished bridge has unexpected IPv4 authority")))
	}
	deleteErr := tx.route.deleteLink(cleanup, fd, bridge.ifIndex)
	after, inspectErr := tx.route.inspectLink(cleanup, fd, bridge.name)
	if inspectErr != nil || after != nil {
		return appendNetworkAuthorityError(primary, "remove unpublished bridge rollback",
			errors.Join(deleteErr, inspectErr, managedBridgeStillPresent(after)))
	}
	return primary
}

func managedBridgeStillPresent(link *routeLinkObservation) error {
	if link != nil {
		return errors.New("managed bridge remains present")
	}
	return nil
}

func (tx *managedNetworkTransaction) removeRecord(ctx context.Context) (returnErr error) {
	// CRITICAL: The exact record moves to a removal receipt only after kernel and firewall absence.
	// Keeping the owner and identity claim makes lost acknowledgements retryable without authorizing recreation.
	receiptsFD, err := openNetworkStoreDirectory(ctx, tx.store.deps, tx.store.stateFD, "removed", true, tx.store.policy)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"close network removal receipts",
			tx.store.deps.close(context.WithoutCancel(ctx), receiptsFD),
		)
	}()
	if tx.removed {
		return networkAuthorityEffectErrorIfPresent("sync retried network removal receipt",
			errors.Join(tx.store.deps.fsync(ctx, receiptsFD), tx.store.deps.fsync(ctx, tx.store.stateFD)))
	}
	name := string(tx.record.networkID) + ".json"
	fd, err := tx.store.deps.openAt2(
		ctx,
		tx.store.stateFD,
		name,
		&unix.OpenHow{Flags: networkStoreReadFlags, Resolve: networkStoreResolve},
	)
	if err != nil {
		return networkAuthorityEffectError("open managed network removal record", err)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"close removed network record",
			tx.store.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	before, err := inspectNetworkAuthorityRecordFile(ctx, tx.store.deps, fd, tx.store.policy)
	if err != nil {
		return err
	}
	raw, err := readAllNetworkAuthorityRecord(ctx, tx.store.deps, fd)
	if err != nil {
		return networkAuthorityEffectError("read managed network removal record", err)
	}
	want, err := encodeManagedNetworkRecord(tx.record)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, want) {
		return networkAuthorityCorruptError("managed network record changed before deletion", nil)
	}
	current, err := inspectNetworkAuthorityRecordFile(ctx, tx.store.deps, fd, tx.store.policy)
	if err != nil || !sameNetworkAuthorityRecordStat(before, current) {
		return networkAuthorityCorruptError("managed network removal record is unstable", err)
	}
	checkFD, err := tx.store.deps.openAt2(
		ctx,
		tx.store.stateFD,
		name,
		&unix.OpenHow{Flags: networkStoreReadFlags, Resolve: networkStoreResolve},
	)
	if err != nil {
		return networkAuthorityEffectError("readmit named network removal record", err)
	}
	named, statErr := inspectNetworkAuthorityRecordFile(ctx, tx.store.deps, checkFD, tx.store.policy)
	closeErr := tx.store.deps.close(context.WithoutCancel(ctx), checkFD)
	if err := errors.Join(statErr, closeErr); err != nil {
		return networkAuthorityEffectError("readmit network removal record", err)
	}
	if !sameNetworkAuthorityRecordStat(current, named) {
		return networkAuthorityCorruptError("managed network removal record was replaced", nil)
	}
	if err := tx.store.deps.renameNoReplace(ctx, tx.store.stateFD, name, receiptsFD, name); err != nil {
		return networkAuthorityEffectError("publish exact network removal receipt", err)
	}
	if err := errors.Join(tx.store.deps.fsync(context.WithoutCancel(ctx), receiptsFD),
		tx.store.deps.fsync(context.WithoutCancel(ctx), tx.store.stateFD)); err != nil {
		return errs.WrapMsg(errs.CodeNetworkRemoveFailed, "sync managed network removal", err,
			errs.WithDetails(map[string]any{"record_removed": true, "durability_uncertain": true}))
	}
	return nil
}

func networkAuthorityEffectErrorIfPresent(message string, cause error) error {
	if cause == nil {
		return nil
	}
	return networkAuthorityEffectError(message, cause)
}

func (tx *managedNetworkTransaction) replacePriorBootRecord(ctx context.Context) (returnErr error) {
	// CALLER MUST HOLD: ownership index, concrete network mutation and current-boot firewall authority.
	// Only exact prior-boot logical intent is replaced after fresh bridge absence and exclusive down-link creation.
	previous := tx.priorBoot
	if previous == nil || tx.firewall == nil || previous.bootID == tx.record.bootID ||
		previous.ownerUID != tx.record.ownerUID || previous.networkID != tx.record.networkID ||
		previous.configuration.l3 != tx.record.configuration.l3 || previous.configuration.nat != tx.record.configuration.nat {
		return networkAuthorityCorruptError("prior-boot network replacement authority is incomplete", nil)
	}
	raw, err := encodeNetworkAuthorityRecord(tx.record)
	if err != nil {
		return err
	}
	expected, err := encodeNetworkAuthorityRecord(*previous)
	if err != nil {
		return err
	}
	name := string(tx.record.networkID) + ".json"
	priorFD, err := tx.store.deps.openAt2(
		ctx,
		tx.store.stateFD,
		name,
		&unix.OpenHow{Flags: networkStoreReadFlags, Resolve: networkStoreResolve},
	)
	if err != nil {
		return networkAuthorityEffectError("pin prior-boot network record", err)
	}
	replaced := false
	defer func() {
		closeErr := tx.store.deps.close(context.WithoutCancel(ctx), priorFD)
		returnErr = appendNetworkAuthorityError(returnErr, "close prior-boot network record", closeErr)
		if returnErr != nil && replaced {
			if domain := errs.AsDomainError(returnErr); domain != nil {
				if domain.Details == nil {
					domain.Details = make(map[string]any)
				}
				domain.Details["record_replaced"] = true
			}
		}
	}()
	before, err := inspectNetworkAuthorityRecordFile(ctx, tx.store.deps, priorFD, tx.store.policy)
	if err != nil {
		return err
	}
	old, err := readAllNetworkAuthorityRecord(ctx, tx.store.deps, priorFD)
	if err != nil {
		return networkAuthorityEffectError("read prior-boot network record", err)
	}
	if !bytes.Equal(old, expected) {
		return networkAuthorityCorruptError("prior-boot network record changed", nil)
	}
	tempName, tempFD, err := createNetworkAuthorityTemp(ctx, tx.store)
	if err != nil {
		return err
	}
	tempOpen := true
	abort := func(cause error) error {
		return abortNetworkAuthorityWrite(ctx, tx.store, tempFD, tempName, tempOpen, cause)
	}
	if err := writeAllNetworkAuthorityRecord(ctx, tx.store.deps, tempFD, raw); err != nil {
		return abort(networkAuthorityEffectError("write rebooted network authority", err))
	}
	if err := tx.store.deps.fchown(
		ctx,
		tempFD,
		int(tx.store.policy.expectedUID),
		int(tx.store.policy.expectedGID),
	); err != nil {
		return abort(networkAuthorityEffectError("set rebooted network record owner", err))
	}
	if err := tx.store.deps.fchmod(ctx, tempFD, networkStoreRecordMode); err != nil {
		return abort(networkAuthorityEffectError("set rebooted network record mode", err))
	}
	if err := tx.store.deps.fsync(ctx, tempFD); err != nil {
		return abort(networkAuthorityEffectError("sync rebooted network record", err))
	}
	prepared, err := inspectNetworkAuthorityRecordFile(ctx, tx.store.deps, tempFD, tx.store.policy)
	if err != nil || prepared.Size != int64(len(raw)) {
		return abort(networkAuthorityCorruptError("rebooted network record is incomplete", err))
	}
	tempOpen = false
	if err := tx.store.deps.close(context.WithoutCancel(ctx), tempFD); err != nil {
		return abort(networkAuthorityEffectError("close rebooted network record", err))
	}
	after, err := inspectNetworkAuthorityRecordFile(ctx, tx.store.deps, priorFD, tx.store.policy)
	if err != nil || !sameNetworkAuthorityRecordStat(before, after) {
		return abort(networkAuthorityCorruptError("prior-boot network record changed before replacement", err))
	}
	checkFD, err := tx.store.deps.openAt2(
		ctx,
		tx.store.stateFD,
		name,
		&unix.OpenHow{Flags: networkStoreReadFlags, Resolve: networkStoreResolve},
	)
	if err != nil {
		return abort(networkAuthorityEffectError("readmit prior-boot network record", err))
	}
	named, statErr := inspectNetworkAuthorityRecordFile(ctx, tx.store.deps, checkFD, tx.store.policy)
	closeErr := tx.store.deps.close(context.WithoutCancel(ctx), checkFD)
	if err := errors.Join(statErr, closeErr); err != nil {
		return abort(networkAuthorityEffectError("inspect named prior-boot network record", err))
	}
	if !sameNetworkAuthorityRecordStat(after, named) {
		return abort(networkAuthorityCorruptError("prior-boot network record was replaced", nil))
	}
	if err := ctx.Err(); err != nil {
		return abort(networkAuthorityEffectError("publish rebooted network authority", err))
	}
	if err := unix.Renameat2(tx.store.stateFD, tempName, tx.store.stateFD, name, 0); err != nil {
		return abort(networkAuthorityEffectError("replace exact prior-boot network record", err))
	}
	replaced = true
	if err := tx.store.deps.fsync(context.WithoutCancel(ctx), tx.store.stateFD); err != nil {
		return errs.WrapMsg(errs.CodeNetworkError, "sync rebooted network authority directory", err,
			errs.WithDetails(map[string]any{"record_replaced": true, "durability_uncertain": true}))
	}
	current, found, err := tx.store.readRecord(ctx, tx.record.networkID)
	if err != nil {
		return err
	}
	actual, err := encodeNetworkAuthorityRecord(current)
	if err != nil || !found || !bytes.Equal(actual, raw) {
		return networkAuthorityCorruptError("rebooted network authority readback differs", err)
	}
	return nil
}

func readManagedRemovalReceipt(ctx context.Context, store *networkStoreUID, id NetworkID) (
	record networkAuthorityRecord, found bool, returnErr error,
) {
	fd, err := store.deps.openAt2(
		ctx,
		store.stateFD,
		"removed",
		&unix.OpenHow{Flags: networkStoreDirectoryFlags, Resolve: networkStoreResolve},
	)
	if errors.Is(err, unix.ENOENT) {
		return networkAuthorityRecord{}, false, nil
	}
	if err != nil {
		return networkAuthorityRecord{}, false, networkAuthorityEffectError("open network removal receipts", err)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"close network removal receipts",
			store.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	if err := verifyNetworkStoreDirectory(
		ctx,
		store.deps,
		fd,
		"removed",
		store.policy,
		networkStoreDirectoryMode,
		true,
	); err != nil {
		return networkAuthorityRecord{}, false, err
	}
	receipts := &networkStoreUID{deps: store.deps, policy: store.policy, uid: store.uid, stateFD: fd}
	return receipts.readRecord(ctx, id)
}

func (tx *managedNetworkTransaction) findRemovalClaim(ctx context.Context) (*networkAuthorityRecord, error) {
	owners, err := tx.storeRoot.deps.readDirNames(ctx, tx.storeRoot.stateFD)
	if err != nil {
		return nil, networkAuthorityEffectError("enumerate network removal owners", err)
	}
	var found *networkAuthorityRecord
	for _, owner := range owners {
		uid, err := strconv.ParseUint(owner, 10, 32)
		if err != nil || uid == 0 || strconv.FormatUint(uid, 10) != owner {
			return nil, networkAuthorityCorruptError("network removal owner index is invalid", err)
		}
		store, err := tx.storeRoot.openUID(ctx, uint32(uid), false)
		if err != nil {
			return nil, err
		}
		record, present, readErr := readManagedRemovalReceipt(ctx, store, tx.key.networkID)
		readErr = appendNetworkAuthorityError(
			readErr,
			"close network removal owner",
			store.Release(context.WithoutCancel(ctx)),
		)
		if readErr != nil {
			return nil, readErr
		}
		if present {
			if found != nil {
				return nil, networkAuthorityCorruptError("duplicate network removal identity", nil)
			}
			copy := record
			found = &copy
		}
	}
	return found, nil
}

// managedNetworkCancellationReceipt is an identity tombstone, not kernel deletion authority.
// It exists only after root proves no live network record, topology claim, bridge or firewall reference.
type managedNetworkCancellationReceipt struct {
	SchemaVersion uint32 `json:"schema_version"`
	OwnerUID      uint32 `json:"owner_uid"`
	NetworkID     string `json:"network_id"`
}

func (tx *managedNetworkTransaction) completeAbsentRemoval(ctx context.Context) error {
	return tx.completeNetworkAbsence(ctx, false)
}

func (tx *managedNetworkTransaction) completeNetworkAbsence(ctx context.Context, verifyExistingFirewall bool) error {
	// CRITICAL: Missing authority never grants cleanup. This path makes no link, route or firewall deletion.
	// An old removal receipt permits matching cleaned history; a cancellation claim permits no topology history.
	boot, err := readCurrentBootID(ctx)
	if err != nil {
		return err
	}
	_, host, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	if err := tx.requireAbsentBridge(ctx); err != nil {
		return err
	}
	if err := tx.requireNoLiveTopologyClaims(ctx); err != nil {
		return err
	}
	bind := firewall.PolicyBinding{
		OwnerUID: uint32(tx.key.ownerUID), NetworkID: string(tx.key.networkID), BootID: boot,
		HostNamespace: firewall.NamespaceIdentity{Device: host.device, Inode: host.inode},
	}
	if verifyExistingFirewall {
		tx.firewall, err = firewall.BeginHistoricalNetworkRemoval(ctx, tx.mutation, bind)
	} else {
		tx.firewall, err = firewall.BeginPolicyChange(ctx, tx.mutation, bind)
	}
	if err != nil {
		return err
	}
	if err := tx.firewall.VerifyNetworkAbsent(ctx); err != nil {
		return err
	}
	if err := tx.requireNoLiveTopologyClaims(ctx); err != nil {
		return err
	}
	if err := tx.requireAbsentBridge(ctx); err != nil {
		return err
	}
	if tx.removed {
		receipt, found, err := readManagedRemovalReceipt(ctx, tx.store, tx.key.networkID)
		if err != nil {
			return err
		}
		actual, encodeErr := encodeNetworkAuthorityRecord(receipt)
		expected, expectedErr := encodeNetworkAuthorityRecord(tx.record)
		if !found || encodeErr != nil || expectedErr != nil || !bytes.Equal(actual, expected) {
			return networkAuthorityCorruptError(
				"network removal receipt changed during retry",
				errors.Join(encodeErr, expectedErr),
			)
		}
		if err := tx.removeRecord(ctx); err != nil {
			return err
		}
	} else if err := tx.writeCancellationReceipt(ctx); err != nil {
		return err
	}
	if err := tx.requireAbsentBridge(ctx); err != nil {
		return err
	}
	if err := tx.firewall.VerifyNetworkAbsent(ctx); err != nil {
		return err
	}
	currentBoot, err := readCurrentBootID(ctx)
	if err != nil || currentBoot != boot {
		return networkAuthorityCorruptError("host boot changed during network absence acknowledgement", err)
	}
	return nil
}

func (tx *managedNetworkTransaction) requireAbsentBridge(ctx context.Context) error {
	fd, _, err := tx.host.descriptor()
	if err != nil {
		return err
	}
	name := deriveNetworkLinkName("mvb", tx.key, "managed-bridge")
	link, err := tx.route.inspectLink(ctx, fd, name)
	if err != nil {
		return networkAuthorityEffectError("observe cancelled network bridge absence", err)
	}
	if link != nil {
		return networkAuthorityCorruptError(
			"network bridge name remains occupied; absence grants no deletion authority",
			nil,
		)
	}
	return nil
}

func (tx *managedNetworkTransaction) requireNoLiveTopologyClaims(ctx context.Context) error {
	return tx.requireNoTopologyClaims(ctx, tx.removed || tx.priorBoot != nil)
}

func (tx *managedNetworkTransaction) requireNoTopologyClaims(ctx context.Context, allowCleaned bool) error {
	owners, err := tx.storeRoot.deps.readDirNames(ctx, tx.storeRoot.stateFD)
	if err != nil {
		return networkAuthorityEffectError("enumerate network topology claims", err)
	}
	for _, owner := range owners {
		uid, err := strconv.ParseUint(owner, 10, 32)
		if err != nil || uid == 0 || strconv.FormatUint(uid, 10) != owner {
			return networkAuthorityCorruptError("network topology owner index is invalid", err)
		}
		store, err := tx.storeRoot.openUID(ctx, uint32(uid), false)
		if err != nil {
			return err
		}
		claimErr := tx.checkNetworkTopologyClaims(ctx, store, allowCleaned)
		claimErr = appendNetworkAuthorityError(
			claimErr,
			"close network topology claim owner",
			store.Release(context.WithoutCancel(ctx)),
		)
		if claimErr != nil {
			return claimErr
		}
	}
	return nil
}

func (tx *managedNetworkTransaction) checkAbsentNetworkTopologyClaims(
	ctx context.Context,
	owner *networkStoreUID,
) error {
	return tx.checkNetworkTopologyClaims(ctx, owner, tx.removed || tx.priorBoot != nil)
}

func (tx *managedNetworkTransaction) checkNetworkTopologyClaims(
	ctx context.Context,
	owner *networkStoreUID,
	allowCleaned bool,
) (returnErr error) {
	fd, err := owner.deps.openAt2(
		ctx,
		owner.stateFD,
		"topologies",
		&unix.OpenHow{Flags: networkStoreDirectoryFlags, Resolve: networkStoreResolve},
	)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return networkAuthorityEffectError("open network topology claims", err)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"close network topology claim directory",
			owner.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	if err := verifyNetworkStoreDirectory(
		ctx,
		owner.deps,
		fd,
		"topologies",
		owner.policy,
		networkStoreDirectoryMode,
		true,
	); err != nil {
		return err
	}
	names, err := owner.deps.readDirNames(ctx, fd)
	if err != nil {
		return networkAuthorityEffectError("read network topology claim inventory", err)
	}
	store := &networkStoreUID{deps: owner.deps, policy: owner.policy, uid: owner.uid, stateFD: fd}
	for _, name := range names {
		id := strings.TrimSuffix(name, ".json")
		if name != id+".json" || !vmIDPattern.MatchString(id) {
			return networkAuthorityCorruptError(
				"network topology inventory contains incomplete or unknown authority",
				nil,
			)
		}
		journal := &topologyJournal{store: store, vmID: VMID(id)}
		record, found, err := journal.read(ctx)
		if err != nil {
			return err
		}
		if !found {
			return networkAuthorityCorruptError("network topology inventory changed while reading", nil)
		}
		if record.NetworkID != string(tx.key.networkID) {
			continue
		}
		if !allowCleaned || record.OwnerUID != tx.record.ownerUID ||
			record.Lifecycle != topologyCleaned ||
			record.Prefix != tx.record.configuration.l3.prefix.value.String() || record.Gateway != tx.record.configuration.l3.gateway.value.String() {
			return networkAuthorityCorruptError("network absence conflicts with root-owned topology authority", nil)
		}
		if tx.priorBoot != nil && !tx.removed {
			raw, err := encodeNetworkAuthorityRecord(tx.record)
			if err != nil {
				return err
			}
			digest := sha256.Sum256(raw)
			if record.BootID != tx.record.bootID || record.NetworkDigest != hex.EncodeToString(digest[:]) {
				return networkAuthorityCorruptError("cleaned topology differs from prior-boot network authority", nil)
			}
		}
	}
	return nil
}

func readManagedCancellationReceipt(
	ctx context.Context,
	owner *networkStoreUID,
	id NetworkID,
) (found bool, returnErr error) {
	fd, err := owner.deps.openAt2(
		ctx,
		owner.stateFD,
		"cancelled",
		&unix.OpenHow{Flags: networkStoreDirectoryFlags, Resolve: networkStoreResolve},
	)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, networkAuthorityEffectError("open network cancellation receipts", err)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"close network cancellation receipts",
			owner.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	if err := verifyNetworkStoreDirectory(
		ctx,
		owner.deps,
		fd,
		"cancelled",
		owner.policy,
		networkStoreDirectoryMode,
		true,
	); err != nil {
		return false, err
	}
	leaf, err := owner.deps.openAt2(
		ctx,
		fd,
		string(id)+".json",
		&unix.OpenHow{Flags: networkStoreReadFlags, Resolve: networkStoreResolve},
	)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, networkAuthorityEffectError("open network cancellation receipt", err)
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"close network cancellation receipt",
			owner.deps.close(context.WithoutCancel(ctx), leaf),
		)
	}()
	before, err := inspectNetworkAuthorityRecordFile(ctx, owner.deps, leaf, owner.policy)
	if err != nil {
		return false, err
	}
	raw, err := readAllNetworkAuthorityRecord(ctx, owner.deps, leaf)
	if err != nil {
		return false, networkAuthorityEffectError("read network cancellation receipt", err)
	}
	after, err := inspectNetworkAuthorityRecordFile(ctx, owner.deps, leaf, owner.policy)
	if err != nil || !sameNetworkAuthorityRecordStat(before, after) || after.Size != int64(len(raw)) {
		return false, networkAuthorityCorruptError("network cancellation receipt changed while reading", err)
	}
	// Exact canonical bytes reject unknown, missing, repeated, case-colliding and trailing JSON fields.
	expected, err := json.Marshal(
		managedNetworkCancellationReceipt{SchemaVersion: 1, OwnerUID: owner.uid, NetworkID: string(id)},
	)
	if err != nil {
		return false, networkAuthorityCorruptError("encode expected network cancellation receipt", err)
	}
	if !bytes.Equal(raw, expected) {
		return false, networkAuthorityCorruptError("network cancellation receipt identity or schema differs", nil)
	}
	return true, nil
}

func (tx *managedNetworkTransaction) findCancellationClaim(ctx context.Context) (uint32, error) {
	owners, err := tx.storeRoot.deps.readDirNames(ctx, tx.storeRoot.stateFD)
	if err != nil {
		return 0, networkAuthorityEffectError("enumerate network cancellation owners", err)
	}
	var found uint32
	for _, owner := range owners {
		uid, err := strconv.ParseUint(owner, 10, 32)
		if err != nil || uid == 0 || strconv.FormatUint(uid, 10) != owner {
			return 0, networkAuthorityCorruptError("network cancellation owner index is invalid", err)
		}
		store, err := tx.storeRoot.openUID(ctx, uint32(uid), false)
		if err != nil {
			return 0, err
		}
		present, receiptErr := readManagedCancellationReceipt(ctx, store, tx.key.networkID)
		receiptErr = appendNetworkAuthorityError(
			receiptErr,
			"close network cancellation owner",
			store.Release(context.WithoutCancel(ctx)),
		)
		if receiptErr != nil {
			return 0, receiptErr
		}
		if present {
			if found != 0 {
				return 0, networkAuthorityCorruptError("duplicate network cancellation identity", nil)
			}
			found = uint32(uid)
		}
	}
	return found, nil
}

func (tx *managedNetworkTransaction) writeCancellationReceipt(ctx context.Context) (returnErr error) {
	defer func() {
		if returnErr != nil && tx.cancelled {
			returnErr = errs.WrapMsg(
				errs.CodeNetworkRemoveFailed,
				"network cancellation receipt retained for retry",
				returnErr,
				errs.WithDetails(map[string]any{"cancellation_record_created": true, "cleanup_required": true}),
			)
		}
	}()
	_, found, err := tx.store.readRecord(ctx, tx.key.networkID)
	if err != nil {
		return err
	}
	if found {
		return networkAuthorityCorruptError("network ownership reappeared before cancellation receipt", nil)
	}
	_, found, err = readManagedRemovalReceipt(ctx, tx.store, tx.key.networkID)
	if err != nil {
		return err
	}
	if found {
		return networkAuthorityCorruptError("network removal receipt appeared during cancellation", nil)
	}
	found, err = readManagedCancellationReceipt(ctx, tx.store, tx.key.networkID)
	if err != nil {
		return err
	}
	if found != tx.cancelled {
		return networkAuthorityCorruptError("network cancellation receipt changed under ownership lock", nil)
	}
	fd, err := openNetworkStoreDirectory(ctx, tx.store.deps, tx.store.stateFD, "cancelled", true, tx.store.policy)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr,
			"close published network cancellation receipts",
			tx.store.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	store := &networkStoreUID{deps: tx.store.deps, policy: tx.store.policy, uid: tx.store.uid, stateFD: fd}
	if !found {
		raw, err := json.Marshal(
			managedNetworkCancellationReceipt{
				SchemaVersion: 1,
				OwnerUID:      store.uid,
				NetworkID:     string(tx.key.networkID),
			},
		)
		if err != nil {
			return networkAuthorityCorruptError("encode network cancellation receipt", err)
		}
		tempName, tempFD, err := createNetworkAuthorityTemp(ctx, store)
		if err != nil {
			return err
		}
		tempOpen := true
		abort := func(cause error) error {
			return abortNetworkAuthorityWrite(ctx, store, tempFD, tempName, tempOpen, cause)
		}
		if err := writeAllNetworkAuthorityRecord(ctx, store.deps, tempFD, raw); err != nil {
			return abort(networkAuthorityEffectError("write network cancellation receipt", err))
		}
		if err := store.deps.fchown(
			ctx,
			tempFD,
			int(store.policy.expectedUID),
			int(store.policy.expectedGID),
		); err != nil {
			return abort(networkAuthorityEffectError("set network cancellation receipt owner", err))
		}
		if err := store.deps.fchmod(ctx, tempFD, networkStoreRecordMode); err != nil {
			return abort(networkAuthorityEffectError("set network cancellation receipt mode", err))
		}
		before, err := inspectNetworkAuthorityRecordFile(ctx, store.deps, tempFD, store.policy)
		if err != nil || before.Size != int64(len(raw)) {
			return abort(networkAuthorityCorruptError("network cancellation receipt is incomplete", err))
		}
		if err := store.deps.fsync(ctx, tempFD); err != nil {
			return abort(networkAuthorityEffectError("sync network cancellation receipt", err))
		}
		after, err := inspectNetworkAuthorityRecordFile(ctx, store.deps, tempFD, store.policy)
		if err != nil || !sameNetworkAuthorityRecordStat(before, after) {
			return abort(networkAuthorityCorruptError("network cancellation receipt changed during sync", err))
		}
		tempOpen = false
		if err := store.deps.close(context.WithoutCancel(ctx), tempFD); err != nil {
			return abort(networkAuthorityEffectError("close prepared network cancellation receipt", err))
		}
		if err := store.deps.renameNoReplace(ctx, fd, tempName, fd, string(tx.key.networkID)+".json"); err != nil {
			return abort(networkAuthorityEffectError("publish exclusive network cancellation receipt", err))
		}
		tx.cancelled = true
	}
	if err := errors.Join(
		store.deps.fsync(context.WithoutCancel(ctx), fd),
		store.deps.fsync(context.WithoutCancel(ctx), tx.store.stateFD),
	); err != nil {
		return errs.WrapMsg(errs.CodeNetworkRemoveFailed, "sync network cancellation receipt directory", err,
			errs.WithDetails(map[string]any{"cancellation_record_created": true, "durability_uncertain": true}))
	}
	present, err := readManagedCancellationReceipt(ctx, tx.store, tx.key.networkID)
	if err != nil {
		return err
	}
	if !present {
		return networkAuthorityCorruptError("published network cancellation receipt is missing", nil)
	}
	return nil
}

func (tx *managedNetworkTransaction) release(ctx context.Context, primary error) error {
	cleanup := context.WithoutCancel(ctx)
	if tx.firewall != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network firewall", tx.firewall.Release(cleanup))
	}
	if tx.uplink != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network uplink", tx.uplink.close(cleanup))
	}
	if tx.host != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network namespace", tx.host.close(cleanup))
	}
	if tx.mutation != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network lock", tx.mutation.Release(cleanup))
	}
	if tx.owner != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network lock owner", tx.owner.Release(cleanup))
	}
	if tx.store != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network store owner", tx.store.Release(cleanup))
	}
	if tx.storeRoot != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network store", tx.storeRoot.Release(cleanup))
	}
	if tx.index != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network index", tx.index.Release(cleanup))
	}
	if tx.root != nil {
		primary = appendNetworkAuthorityError(primary, "release managed network root", tx.root.Release(cleanup))
	}
	return primary
}
