package netaddr

import "net/netip"

var clusterRange = netip.MustParsePrefix("100.64.0.0/10")

var thisNetworkRange = netip.MustParsePrefix("0.0.0.0/8")

func DialRefusal(addr netip.Addr, clusterRanges []netip.Prefix) string {
	addr = Canonical(addr)
	family := "IPv6"
	if addr.Is4() {
		family = "IPv4"
	}
	switch {
	case addr.IsLoopback():
		return "a loopback " + family + " address"
	case clusterRange.Contains(addr):
		return "a cluster " + family + " address"
	case addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast():
		return "a link-local " + family + " address"
	case addr.IsPrivate():
		if family == "IPv6" {
			return "a unique-local IPv6 address"
		}
		return "a private IPv4 address"
	case LocalUseTranslation.Contains(addr):
		return "a local-use translation IPv6 address (64:ff9b:1::/48), whose IPv4 address the address alone does not say"
	case !addr.IsGlobalUnicast():
		return "not a global unicast " + family + " address"
	case thisNetworkRange.Contains(addr):
		return "an IPv4 address of 0.0.0.0/8, which is reserved for this network"
	}
	for _, own := range clusterRanges {
		if own.Contains(addr) {
			return "an " + family + " address inside BROKER_AIRLOCK_CLUSTER_RANGES, the broker cluster's own addresses"
		}
	}
	held, n := CarriedIPv4(addr)
	for _, c := range held[:n] {
		if rule := DialRefusal(c.Addr, clusterRanges); rule != "" {
			return c.Form + " " + c.Addr.String() + ", " + rule
		}
	}
	return ""
}
