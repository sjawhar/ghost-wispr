package netaddr

import (
	"errors"
	"net/netip"
	"strings"
)

func Canonical(addr netip.Addr) netip.Addr {
	return addr.Unmap().WithZone("")
}

func Host(host string) string {
	if addr, err := netip.ParseAddr(host); err == nil {
		return Canonical(addr).String()
	}
	return host
}

var (
	nat64Prefix          = netip.MustParsePrefix("64:ff9b::/96")
	sixToFourPrefix      = netip.MustParsePrefix("2002::/16")
	teredoPrefix         = netip.MustParsePrefix("2001::/32")
	ipv4CompatiblePrefix = netip.MustParsePrefix("::/96")
	ipv4TranslatedPrefix = netip.MustParsePrefix("::ffff:0:0:0/96")
)

var LocalUseTranslation = netip.MustParsePrefix("64:ff9b:1::/48")

type Carried struct {
	Addr netip.Addr
	Form string
}

func CarriedIPv4(addr netip.Addr) (held [3]Carried, n int) {
	addr = Canonical(addr)
	if !addr.Is6() {
		return held, 0
	}
	a := addr.As16()
	at := func(i int) netip.Addr { return netip.AddrFrom4([4]byte(a[i : i+4])) }
	switch {
	case nat64Prefix.Contains(addr):
		held[0] = Carried{at(12), "the NAT64 form (64:ff9b::/96) of"}
		n = 1
	case sixToFourPrefix.Contains(addr):
		held[0] = Carried{at(2), "the 6to4 form (2002::/16) of"}
		n = 1
	case teredoPrefix.Contains(addr):
		held[0] = Carried{at(4), "a Teredo address (2001::/32) whose server is"}
		held[1] = Carried{netip.AddrFrom4([4]byte{^a[12], ^a[13], ^a[14], ^a[15]}), "a Teredo address (2001::/32) whose client is"}
		n = 2
	case ipv4CompatiblePrefix.Contains(addr):
		held[0] = Carried{at(12), "the IPv4-compatible form (::/96) of"}
		n = 1
	case ipv4TranslatedPrefix.Contains(addr):
		held[0] = Carried{at(12), "the IPv4-translated form (::ffff:0:0:0/96) of"}
		n = 1
	}
	if a[8]&^0x02 == 0 && a[9] == 0 && a[10] == 0x5e && a[11] == 0xfe {
		held[n] = Carried{at(12), "the ISATAP form (interface identifier 0:5efe or 200:5efe) of"}
		n++
	}
	return held, n
}

var (
	ErrForwardedLines   = errors.New("the request carries other than one X-Forwarded-For line")
	ErrForwardedEntries = errors.New("its X-Forwarded-For line holds fewer than two entries")
	ErrForwardedAddress = errors.New("the second-to-last entry of its X-Forwarded-For line is no IP address")
)

// ForwardedClient is the client address that lines, the values of a request's X-Forwarded-For
// header, name when a load balancer that writes `<what the client sent>,<client>,<itself>` as one
// line sent it, as Google's external Application Load Balancer does, and it is the address as a
// bucket's key: the second-to-last entry of the one line, an IPv4 address (one written as IPv6
// included, Canonical), or for IPv6 the /64 holding it, since one host or one site holds a whole
// /64 and could take a fresh bucket from each of its addresses.
//
// The last entry is the balancer's own address, the same for every caller, and every entry before
// the second-to-last is the client's own text, which it could change to choose a bucket. So other
// than one line is ErrForwardedLines: Google documents one, and which of several lines a balancer
// appends to is not documented, so a line the client sent could be the one read. A line of fewer
// than two entries is ErrForwardedEntries, and a second-to-last entry that is no IP address
// ErrForwardedAddress: no such balancer wrote either. Whether the request came through the balancer
// at all is the caller's to know (its connection's address), since any client can write the header.
func ForwardedClient(lines []string) (string, error) {
	if len(lines) != 1 {
		return "", ErrForwardedLines
	}
	hops := strings.Split(lines[0], ",")
	if len(hops) < 2 {
		return "", ErrForwardedEntries
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(hops[len(hops)-2]))
	if err != nil {
		return "", ErrForwardedAddress
	}
	addr = Canonical(addr)
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String(), nil
	}
	return addr.String(), nil
}

var (
	ErrRangeNotCIDR    = errors.New("not a CIDR")
	ErrRangeMapped     = errors.New("an IPv4-mapped IPv6 prefix")
	ErrRangeNotNetwork = errors.New("not written as the network it names")
	ErrRangeEveryPeer  = errors.New("a range of length 0")
)

func TrustedRange(text string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(text)
	switch {
	case err != nil:
		return netip.Prefix{}, ErrRangeNotCIDR
	case prefix.Addr().Is4In6():
		return prefix, ErrRangeMapped
	case prefix != prefix.Masked():
		return prefix, ErrRangeNotNetwork
	case prefix.Bits() == 0:
		return prefix, ErrRangeEveryPeer
	}
	return prefix, nil
}
