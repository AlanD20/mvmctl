package network

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// selectedUplink holds root-observed link and default-route evidence.
type selectedUplink struct {
	requestedGateway netip.Addr
	named            bool
	link             linkIdentity
	kind             string
	deviceType       uint16
	alias            string
	master           int
	route            routeIPv4Observation
}

type uplinkLease struct {
	// mu prevents a retained namespace from closing during observation or use.
	mu          sync.Mutex
	host        *linkNamespaceLease
	route       *directRouteNetlink
	selected    selectedUplink
	guestPrefix netip.Prefix
	closed      bool
	closeErr    error
}

func retainUplink(
	ctx context.Context, expected namespaceIdentity, name linkName, gateway netip.Addr, guestPrefix netip.Prefix,
) (_ *uplinkLease, returnErr error) {
	namespace := newNamespaceEffect()
	host, err := retainHostLinkNamespace(ctx, namespace.deps, namespace.policy)
	if err != nil {
		return nil, networkAuthorityEffectError("retain NAT uplink host namespace", err)
	}
	defer func() {
		if returnErr != nil {
			returnErr = appendNetworkAuthorityError(returnErr, "release NAT uplink namespace", host.close(ctx))
		}
	}()
	fd, identity, err := host.descriptor()
	if err != nil || identity != expected {
		return nil, networkAuthorityCorruptError("NAT uplink host namespace does not match network authority", err)
	}
	route := newDirectRouteNetlink()
	selected, err := observeUplink(ctx, route, fd, identity, name, gateway, guestPrefix)
	if err != nil {
		return nil, networkAuthorityEffectError("select NAT uplink", err)
	}
	lease := &uplinkLease{host: host, route: route, selected: selected, guestPrefix: guestPrefix}
	if err := lease.revalidate(ctx); err != nil {
		return nil, err
	}
	return lease, nil
}

func (lease *uplinkLease) revalidate(ctx context.Context) error {
	if lease == nil {
		return networkAuthorityCorruptError("NAT uplink authority is unavailable", nil)
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.closed || lease.host == nil {
		return networkAuthorityCorruptError("NAT uplink authority is released", nil)
	}
	fd, identity, err := lease.host.descriptor()
	if err != nil || identity != lease.selected.link.namespace {
		return networkAuthorityCorruptError("NAT uplink namespace identity changed", err)
	}
	var name linkName
	if lease.selected.named {
		name = lease.selected.link.name
	}
	observed, err := observeUplink(
		ctx,
		lease.route,
		fd,
		identity,
		name,
		lease.selected.requestedGateway,
		lease.guestPrefix,
	)
	if err != nil {
		return networkAuthorityEffectError("revalidate NAT uplink", err)
	}
	if observed != lease.selected {
		return networkAuthorityCorruptError("NAT uplink route or link identity changed", nil)
	}
	return nil
}

func (lease *uplinkLease) close(ctx context.Context) error {
	if lease == nil {
		return nil
	}
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if !lease.closed {
		lease.closeErr = lease.host.close(ctx)
		lease.host = nil
		lease.closed = true
	}
	return lease.closeErr
}

func observeUplink(
	ctx context.Context,
	adapter *directRouteNetlink,
	fd int,
	namespace namespaceIdentity,
	name linkName,
	gateway netip.Addr,
	guestPrefix netip.Prefix,
) (selectedUplink, error) {
	if name == "" {
		return observeSelectedUplink(ctx, adapter, fd, namespace)
	}
	link, err := adapter.inspectLink(ctx, fd, name)
	if err != nil {
		return selectedUplink{}, err
	}
	if link == nil || link.name != name || link.ifIndex <= 0 || link.master != 0 ||
		link.flags&unix.IFF_LOOPBACK != 0 || link.deviceType == unix.ARPHRD_LOOPBACK ||
		link.flags&unix.IFF_UP == 0 || isManagedUplinkLink(*link) {
		return selectedUplink{}, fmt.Errorf("NAT uplink %q must be an up, independent host interface", name)
	}
	pointToPoint := link.flags&unix.IFF_POINTOPOINT != 0
	addresses, err := adapter.readIPv4Addresses(ctx, fd, link.ifIndex, pointToPoint)
	if err != nil {
		return selectedUplink{}, err
	}
	if !slices.ContainsFunc(addresses, func(address routeAddressObservation) bool {
		ip := address.prefix.Addr()
		return address.scope == unix.RT_SCOPE_UNIVERSE && ip.IsGlobalUnicast() &&
			address.flags&(unix.IFA_F_TENTATIVE|unix.IFA_F_DADFAILED) == 0
	}) {
		return selectedUplink{}, fmt.Errorf("NAT uplink %q has no usable IPv4 address", name)
	}
	if slices.ContainsFunc(addresses, func(address routeAddressObservation) bool {
		if address.peer.IsValid() {
			// In a point-to-point address the prefix describes the peer.
			peerPrefix := netip.PrefixFrom(address.peer, address.prefix.Bits())
			return guestPrefix.Contains(address.prefix.Addr()) || peerPrefix.Overlaps(guestPrefix)
		}
		return address.prefix.Overlaps(guestPrefix)
	}) {
		return selectedUplink{}, fmt.Errorf("NAT uplink %q overlaps the managed guest subnet", name)
	}
	selected := selectedUplink{named: true, requestedGateway: gateway,
		link: linkIdentity{name: name, ifIndex: link.ifIndex, namespace: namespace},
		kind: link.kind, deviceType: link.deviceType, alias: link.alias, master: link.master}
	if gateway.IsValid() {
		if !slices.ContainsFunc(addresses, func(address routeAddressObservation) bool {
			if address.scope != unix.RT_SCOPE_UNIVERSE ||
				address.flags&(unix.IFA_F_TENTATIVE|unix.IFA_F_DADFAILED) != 0 {
				return false
			}
			if address.peer.IsValid() {
				return gateway == address.peer
			}
			return usableOnLinkGateway(address.prefix, gateway)
		}) {
			return selectedUplink{}, fmt.Errorf("NAT gateway %s is not on-link for %q", gateway, name)
		}
		selected.route = routeIPv4Observation{
			destination: netip.MustParsePrefix("0.0.0.0/0"), ifIndex: link.ifIndex,
			table: unix.RT_TABLE_MAIN, protocol: unix.RTPROT_STATIC, scope: unix.RT_SCOPE_UNIVERSE,
			kind: unix.RTN_UNICAST, hasGateway: true, gateway: gateway,
		}
		return selected, nil
	}
	routes, err := adapter.listDefaultIPv4Routes(ctx, fd, link.ifIndex)
	if err != nil {
		return selectedUplink{}, err
	}
	for _, route := range routes {
		if !selected.route.destination.IsValid() || route.metric < selected.route.metric ||
			(route.metric == selected.route.metric && defaultUplinkRouteLess(route, selected.route)) {
			selected.route = route
		}
	}
	return selected, nil
}

func usableOnLinkGateway(prefix netip.Prefix, gateway netip.Addr) bool {
	if gateway == prefix.Addr() || !prefix.Contains(gateway) {
		return false
	}
	// Both addresses of a /31 are usable on a point-to-point link.
	if prefix.Bits() >= 31 {
		return true
	}
	first := prefix.Masked().Addr().As4()
	last := binary.BigEndian.Uint32(first[:]) | (uint32(1)<<(32-prefix.Bits()) - 1)
	var broadcast [4]byte
	binary.BigEndian.PutUint32(broadcast[:], last)
	return gateway != netip.AddrFrom4(first) && gateway != netip.AddrFrom4(broadcast)
}

func (uplink *selectedUplink) gatewayIntent() netip.Addr {
	if uplink == nil {
		return netip.Addr{}
	}
	return uplink.requestedGateway
}

func (uplink *selectedUplink) requestedName() linkName {
	if uplink == nil || !uplink.named {
		return ""
	}
	return uplink.link.name
}

func observeSelectedUplink(
	ctx context.Context,
	adapter *directRouteNetlink,
	fd int,
	namespace namespaceIdentity,
) (selectedUplink, error) {
	routes, err := adapter.listDefaultIPv4Routes(ctx, fd, 0)
	if err != nil {
		return selectedUplink{}, err
	}
	links, err := adapter.listLinks(ctx, fd)
	if err != nil {
		return selectedUplink{}, err
	}
	byIndex := make(map[int]routeLinkObservation, len(links))
	for _, link := range links {
		if _, exists := byIndex[link.ifIndex]; exists {
			return selectedUplink{}, errors.New("uplink link dump repeats an ifindex")
		}
		byIndex[link.ifIndex] = link
	}
	var selected selectedUplink
	uplinks := make(map[int]struct{})
	for _, route := range routes {
		link, found := byIndex[route.ifIndex]
		if !found {
			return selectedUplink{}, errors.New("default route output link is missing")
		}
		if link.flags&unix.IFF_LOOPBACK != 0 || link.deviceType == unix.ARPHRD_LOOPBACK ||
			isManagedUplinkLink(link) {
			continue
		}
		uplinks[link.ifIndex] = struct{}{}
		if selected.link.ifIndex == 0 || defaultUplinkRouteLess(route, selected.route) {
			selected = selectedUplink{
				link: linkIdentity{name: link.name, ifIndex: link.ifIndex, namespace: namespace},
				kind: link.kind, deviceType: link.deviceType, alias: link.alias, master: link.master, route: route,
			}
		}
	}
	// CRITICAL: Metrics never choose between uplinks; multiple routes are safe only on the same output link.
	if len(uplinks) != 1 {
		return selectedUplink{}, fmt.Errorf(
			"NAT requires exactly one eligible IPv4 default-route uplink, found %d", len(uplinks),
		)
	}
	return selected, nil
}

func defaultUplinkRouteLess(left, right routeIPv4Observation) bool {
	// Canonical route evidence keeps exact revalidation independent of netlink dump order.
	// The default-route dump fixes destination/table/kind; decoding binds gateway/source presence to validity.
	order := cmp.Or(
		left.gateway.Compare(right.gateway),
		left.source.Compare(right.source),
		cmp.Compare(left.protocol, right.protocol),
		cmp.Compare(left.scope, right.scope),
		cmp.Compare(left.metric, right.metric),
	)
	if order != 0 {
		return order < 0
	}
	return !left.hasMetric && right.hasMetric
}

func isManagedUplinkLink(link routeLinkObservation) bool {
	if strings.HasPrefix(link.alias, "mvmctl:") {
		return true
	}
	if len(link.name) != linuxInterfaceNameMax {
		return false
	}
	prefix := link.name.String()[:3]
	switch prefix {
	case "mvb", "mvh", "mvn", "mvl", "mvt":
		return validateDerivedEffectLinkName(link.name, prefix) == nil
	default:
		return false
	}
}

func (adapter *directRouteNetlink) listDefaultIPv4Routes(
	ctx context.Context,
	fd int,
	ifIndex int,
) ([]routeIPv4Observation, error) {
	data, err := marshalRouteMessage(
		0,
		unix.RT_TABLE_MAIN,
		unix.RTPROT_UNSPEC,
		unix.RT_SCOPE_UNIVERSE,
		unix.RTN_UNICAST,
	)
	if err != nil {
		return nil, err
	}
	replies, err := adapter.execute(ctx, fd, netlink.Message{
		Header: netlink.Header{Type: netlink.HeaderType(unix.RTM_GETROUTE), Flags: netlink.Request | netlink.Dump},
		Data:   data,
	})
	if err != nil {
		return nil, err
	}
	var defaults []routeIPv4Observation
	for _, reply := range replies {
		if len(reply.Data) < unix.SizeofRtMsg {
			return nil, errors.New("default-route dump contains a truncated route")
		}
		if reply.Data[0] != unix.AF_INET || reply.Data[1] != 0 || reply.Data[7] != unix.RTN_UNICAST {
			continue
		}
		table, err := ipv4RouteTable(reply.Data)
		if err != nil {
			return nil, err
		}
		if table != unix.RT_TABLE_MAIN {
			continue
		}
		if ifIndex != 0 {
			index, err := ipv4RouteOutputIndex(reply.Data)
			if err != nil {
				return nil, err
			}
			if index != uint32(ifIndex) {
				continue
			}
		}
		observation, err := decodeRouteIPv4Message(reply)
		if err != nil {
			return nil, err
		}
		defaults = append(defaults, observation)
	}
	return defaults, nil
}
