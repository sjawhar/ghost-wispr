package natsurl

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

const AllowRemoteEnvVar = "ENVOY_ALLOW_REMOTE_NATS"

var ErrRemoteNATS = errors.New("bus: refusing a NATS server that is not this machine's")

func LocalNATSURL(raw string) bool {
	_, ok := LoopbackNATSServer(raw)
	return ok
}

func LoopbackNATSServer(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, "://") {
		trimmed = "nats://" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	host := strings.TrimSuffix(parsed.Hostname(), ".")
	if ip := net.ParseIP(host); strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback()) {
		return parsed.Host, true
	}
	return "", false
}
