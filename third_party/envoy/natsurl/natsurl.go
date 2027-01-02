package natsurl

import (
	"net/url"
	"slices"
	"strings"
)

const (
	UnparsedReason         = `it does not parse as a URL; write a credential in it percent-encoded (a "/" as %2F, a comma as %2C)`
	UserinfoPastHostReason = `an "@" stands after its host, as it does where a credential in its userinfo holds a "/", "?" or "#"; write such a credential percent-encoded`
	HandshakeReason        = `its path does not parse once decoded, as the NATS client's websocket handshake decodes it; write a "%" in its path as %2525`
	HandshakeHostReason    = `its host does not parse once decoded, as the NATS client's websocket handshake decodes it; write the host as it is read, with no percent-encoding`
	CommaReason            = `it holds a comma, which the NATS client reads as a list of servers: list each server as its own nats_urls entry, and write a comma in a credential percent-encoded (%2C)`
	TailReason             = `it carries a user name or password and names none of the schemes nats, tls, ws and wss, as the part after a comma in a credential does once the list is split on its commas; in a nats or tls list such a URL connected before, but a credential split there has its head dialled and printed as a host: name the URL's scheme, and write a comma in a credential percent-encoded (%2C)`
	MixedReason            = `the list mixes websocket (ws, wss) and other (nats, tls) schemes, which the NATS client refuses; list servers of one kind`
)

var schemes = []string{"nats", "tls", "ws", "wss"}

func Refusal(server string) string { return refusal(server, "nats") }

func refusal(server, scheme string) string {
	if !strings.Contains(server, "://") {
		server = scheme + "://" + server
	}
	parsed, err := url.Parse(server)
	switch {
	case err != nil:
		return UnparsedReason
	case UserinfoPastHost(parsed):
		return UserinfoPastHostReason
	}
	return handshakeRefusal(parsed)
}

func EntryRefusal(server string) string {
	if strings.Contains(server, ",") {
		return CommaReason
	}
	return Refusal(server)
}

func Check(urls []string) (dialled []string, position int, reason string) { return check(urls, true) }

func CheckEntries(urls []string) (dialled []string, position int, reason string) {
	return check(urls, false)
}

func check(urls []string, tail bool) (dialled []string, position int, reason string) {
	pool := "nats"
	for index, raw := range urls {
		server := strings.TrimSpace(raw)
		if server == "" {
			continue
		}
		first := len(dialled) == 0
		dialled = append(dialled, server)
		if first {
			pool = poolScheme(server)
		}
		scheme, _, named := strings.Cut(server, "://")
		scheme = strings.ToLower(scheme)
		if tail && !first && strings.Contains(server, "@") && (!named || !slices.Contains(schemes, scheme)) {
			return dialled, index + 1, TailReason
		}
		if why := refusal(server, pool); why != "" {
			return dialled, index + 1, why
		}
		if named && websocket(poolScheme(server)) != websocket(pool) {
			return dialled, index + 1, MixedReason
		}
	}
	return dialled, 0, ""
}

func websocket(scheme string) bool { return scheme == "ws" || scheme == "wss" }

func poolScheme(first string) string {
	if !strings.Contains(first, "://") {
		first = "nats://" + first
	}
	if parsed, err := url.Parse(first); err == nil {
		if scheme := strings.ToLower(parsed.Scheme); websocket(scheme) {
			return scheme
		}
	}
	return "nats"
}

// Named is dialled, the servers that Check returned, each with the scheme that nats.go reads it with in
// the whole list: one written without a scheme takes the first one's kind. So each can be dialled alone.
func Named(dialled []string) []string {
	named := slices.Clone(dialled)
	for at, server := range named {
		if !strings.Contains(server, "://") {
			named[at] = poolScheme(dialled[0]) + "://" + server
		}
	}
	return named
}

// AsksForTLS reports whether server is written with the scheme that makes nats.go ask every server of
// its list for TLS.
func AsksForTLS(server string) bool {
	parsed, err := url.Parse(server)
	return err == nil && strings.Contains(server, "://") && (parsed.Scheme == "tls" || parsed.Scheme == "wss")
}

func UserinfoPastHost(parsed *url.URL) bool {
	return strings.Contains(parsed.Path, "@") || strings.Contains(parsed.RawQuery, "@") || strings.Contains(parsed.Fragment, "@")
}

func handshakeRefusal(parsed *url.URL) string {
	if !strings.EqualFold(parsed.Scheme, "ws") && !strings.EqualFold(parsed.Scheme, "wss") {
		return ""
	}
	if _, err := url.Parse("http://" + parsed.Host); err != nil {
		return HandshakeHostReason
	}
	rebuilt := "http://" + parsed.Host + parsed.Path
	if parsed.RawQuery != "" {
		rebuilt += "?" + parsed.RawQuery
	}
	if _, err := url.Parse(rebuilt); err != nil {
		return HandshakeReason
	}
	return ""
}
