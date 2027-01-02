package natscred

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

const SOCKS5ProxyEnvVar = "ENVOY_NATS_SOCKS5_PROXY"

func CheckSOCKS5Proxy(value string) error {
	if value == "" {
		return errors.New("is empty; want host:port")
	}
	if HoldsSeed(value) {
		return errors.New("holds an nkey seed, which is never a proxy address")
	}
	if strings.TrimSpace(value) != value {
		return errors.New("has whitespace around it; want host:port")
	}
	if strings.Contains(value, "://") {
		return errors.New("is a URL; want host:port, with no scheme")
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return errors.New("is not host:port (an IPv6 host goes in brackets)")
	}
	if host == "" {
		return errors.New("names no host; want host:port")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return errors.New("names an IPv6 address with a zone; want host:port with no zone")
		}
	} else if !dnsName(host) {
		return errors.New("names a host that is neither an IP address nor a DNS name; want host:port")
	}
	if port == "" || strings.Trim(port, "0123456789") != "" {
		return errors.New("has no port number; want host:port")
	}
	if number, err := strconv.ParseUint(port, 10, 64); err != nil || number == 0 || number > 65535 {
		return errors.New("has a port out of range 1-65535")
	}
	return nil
}

func dnsName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, b := range []byte(label) {
			if (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') && (b < '0' || b > '9') && b != '-' && b != '_' {
				return false
			}
		}
	}
	return true
}
