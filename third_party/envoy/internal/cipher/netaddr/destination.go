package netaddr

import "net/netip"

var metadataServers = []netip.Addr{netip.MustParseAddr("fd20:ce::254"), netip.MustParseAddr("fd00:ec2::254")}

var ipv4Broadcast = netip.AddrFrom4([4]byte{255, 255, 255, 255})

const outsideTheRanges = "an address outside the private ranges and BROKER_AIRLOCK_CLUSTER_RANGES, which this proxy would also tunnel to: list its range in BROKER_AIRLOCK_CLUSTER_RANGES"

func DestinationNever(addr netip.Addr) string {
	addr = Canonical(addr)
	switch {
	case !addr.IsValid():
		return "no IP address, which the airlock never dials"
	case addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast():
		return "a loopback or link-local address, which the airlock never dials"
	case addr.IsUnspecified() || addr.IsMulticast():
		return "an unspecified or multicast address, which the airlock never dials"
	case addr == ipv4Broadcast:
		return "the IPv4 broadcast address, which the airlock never dials"
	case thisNetworkRange.Contains(addr):
		return "an address of 0.0.0.0/8, which is reserved for this network and which the airlock never dials"
	case LocalUseTranslation.Contains(addr):
		return "a local-use translation IPv6 address (64:ff9b:1::/48), which is never the private destination's"
	}
	for _, server := range metadataServers {
		if addr == server {
			return "a cloud metadata server's address, which the airlock never dials"
		}
	}
	if _, n := CarriedIPv4(addr); n > 0 {
		return "an IPv6 address that carries an IPv4 address (a NAT64, 6to4, Teredo, IPv4-compatible, IPv4-translated or ISATAP form), which is never the private destination's"
	}
	return ""
}

func DestinationPrivate(addr netip.Addr) bool {
	addr = Canonical(addr)
	return addr.IsPrivate() || clusterRange.Contains(addr)
}

func DestinationRefusal(addr netip.Addr, clusterRanges []netip.Prefix) string {
	if why := DestinationNever(addr); why != "" {
		return why
	}
	if DestinationPrivate(addr) {
		return ""
	}
	addr = Canonical(addr)
	for _, own := range clusterRanges {
		if own.Contains(addr) {
			return ""
		}
	}
	return outsideTheRanges
}
